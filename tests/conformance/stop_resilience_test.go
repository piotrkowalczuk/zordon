//go:build conformance_go

package conformance_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/registry"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zordontest"
)

func TestStop_brokenAlphasfile_realDaemon(t *testing.T) {
	cases := map[string]struct {
		stopDir string
	}{
		"root":   {stopDir: ""},
		"subdir": {stopDir: filepath.Join("sub", "deep")},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := zordontest.NewProject(t)
			p.CopyTree("golden/go/echo", "src/svc1")
			p.MkdirAll(filepath.Join("sub", "deep"))
			p.WriteFile("Alphasfile", echoAlphasfileWithDotenv("svc1"))

			start := p.Zordon("start",
				"--timeout", "120s",
				"--alpha-log", p.AlphaLogPath(),
			).WithTimeout(125 * time.Second).Run(t)
			if start.ExitCode != 0 {
				t.Fatalf("zordon start: exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
			}

			inv := mustInvocationState(t, p.Dir())
			port := p.Get(t, "service.go.svc1.vars.port").Int()
			alphaPID, groupPID := servicePIDsFromAlphaLog(t, p.AlphaLogPath(), "svc1")
			sock := parseSocketPath(t, p.AlphaLogPath())
			envPath := filepath.Join(p.Dir(), "src", "svc1", ".env")

			if !portServing(port, 2*time.Second) {
				t.Fatalf("svc1 not serving on :%d after start", port)
			}
			if !zfs.Exists(envPath) {
				t.Fatalf("generated %s missing after start", envPath)
			}

			p.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)

			cmd := p.Zordon("stop").WithTimeout(15 * time.Second)
			if c.stopDir != "" {
				cmd = cmd.WithDir(c.stopDir)
			}
			stop := cmd.Run(t)
			if stop.ExitCode != 0 {
				t.Fatalf("zordon stop (broken Alphasfile, dir=%q): exit %d\nstdout: %s\nstderr: %s",
					c.stopDir, stop.ExitCode, stop.Stdout, stop.Stderr)
			}
			if stop.Stdout != "" {
				t.Errorf("zordon stop stdout = %q, want empty", stop.Stdout)
			}

			assertDaemonStopped(t, alphaPID, groupPID, port, sock)
			if err := waitGone(func() bool { return zfs.Missing(envPath) }, 5*time.Second); err != nil {
				t.Fatalf("generated file %s still exists after stop: %v", envPath, err)
			}
			assertRegistryEmpty(t, p.Home(), inv.FsHash)
			p.AssertNoLeftovers(t)
		})
	}
}

func TestStop_deletedAlphasfile_realDaemon(t *testing.T) {
	p := zordontest.NewProject(t)
	p.CopyTree("golden/go/echo", "src/svc1")
	p.MkdirAll(filepath.Join("sub", "deep"))
	p.MkdirAll(filepath.Join("src", "workspaces", "foo"))
	p.WriteFile("Alphasfile", echoAlphasfile("svc1"))

	start := p.Zordon("start",
		"--timeout", "120s",
		"--alpha-log", p.AlphaLogPath(),
	).WithTimeout(125 * time.Second).Run(t)
	if start.ExitCode != 0 {
		t.Fatalf("zordon start: exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
	}

	inv := mustInvocationState(t, p.Dir())
	port := p.Get(t, "service.go.svc1.vars.port").Int()
	alphaPID, groupPID := servicePIDsFromAlphaLog(t, p.AlphaLogPath(), "svc1")
	sock := parseSocketPath(t, p.AlphaLogPath())
	if !portServing(port, 2*time.Second) {
		t.Fatalf("svc1 not serving on :%d after start", port)
	}

	if err := zfs.RemoveIfPresent(filepath.Join(p.Dir(), invocation.AlphasfileName)); err != nil {
		t.Fatalf("remove Alphasfile: %v", err)
	}

	// Fail-closed boundary: with Alphasfile deleted, stop inside src/workspaces/foo
	// must halt at the workspaces/<name> boundary and never climb to stop root.
	boundaryStop := p.Zordon("stop").
		WithDir(filepath.Join("src", "workspaces", "foo")).
		WithTimeout(15 * time.Second).
		Run(t)
	if boundaryStop.ExitCode != 0 {
		t.Fatalf("zordon stop in src/workspaces/foo: exit %d\nstdout: %s\nstderr: %s",
			boundaryStop.ExitCode, boundaryStop.Stdout, boundaryStop.Stderr)
	}
	if boundaryStop.Stdout != "" {
		t.Errorf("boundary stop stdout = %q, want empty", boundaryStop.Stdout)
	}
	if !strings.Contains(boundaryStop.Stderr, "alpha is not running") {
		t.Errorf("boundary stop stderr = %q, want %q", boundaryStop.Stderr, "alpha is not running")
	}
	if !pidAlive(alphaPID) || !portServing(port, 1*time.Second) {
		t.Fatalf("stop in src/workspaces/foo unexpectedly stopped root alpha pid=%d (alive=%v) on :%d",
			alphaPID, pidAlive(alphaPID), port)
	}

	// Stop from a plain deep subdir climbs to root and shuts down the real daemon.
	stop := p.Zordon("stop").
		WithDir(filepath.Join("sub", "deep")).
		WithTimeout(15 * time.Second).
		Run(t)
	if stop.ExitCode != 0 {
		t.Fatalf("zordon stop from sub/deep (deleted Alphasfile): exit %d\nstdout: %s\nstderr: %s",
			stop.ExitCode, stop.Stdout, stop.Stderr)
	}
	if stop.Stdout != "" {
		t.Errorf("zordon stop stdout = %q, want empty", stop.Stdout)
	}

	assertDaemonStopped(t, alphaPID, groupPID, port, sock)
	assertRegistryEmpty(t, p.Home(), inv.FsHash)

	// Idempotent 2nd stop exits 0 because workspaces/main marks the deleted instance.
	stop2 := p.Zordon("stop").
		WithDir(filepath.Join("sub", "deep")).
		WithTimeout(15 * time.Second).
		Run(t)
	if stop2.ExitCode != 0 {
		t.Fatalf("second zordon stop (deleted Alphasfile): exit %d\nstdout: %s\nstderr: %s",
			stop2.ExitCode, stop2.Stdout, stop2.Stderr)
	}
	if stop2.Stdout != "" {
		t.Errorf("second zordon stop stdout = %q, want empty", stop2.Stdout)
	}
	if !strings.Contains(stop2.Stderr, "alpha is not running") {
		t.Errorf("second zordon stop stderr = %q, want %q", stop2.Stderr, "alpha is not running")
	}
}

func TestStop_namedWorkspace_brokenAndDeletedAlphasfile(t *testing.T) {
	cases := map[string]struct {
		deleteManifest bool
	}{
		"broken_alphasfile":  {deleteManifest: false},
		"deleted_alphasfile": {deleteManifest: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := zordontest.NewProject(t)
			p.CopyTree("golden/go/echo", "src/svc1")
			p.GitInit("src/svc1")
			p.WriteFile("Alphasfile", echoAlphasfile("svc1"))

			mainLog := filepath.Join(p.Dir(), "main-alpha.log")
			startMain := p.Zordon("start",
				"--timeout", "120s",
				"--alpha-log", mainLog,
			).WithTimeout(125 * time.Second).Run(t)
			if startMain.ExitCode != 0 {
				t.Fatalf("start main: exit %d\nstdout: %s\nstderr: %s", startMain.ExitCode, startMain.Stdout, startMain.Stderr)
			}
			t.Cleanup(func() { _ = p.StopFrom("") })

			mainInv := mustInvocationState(t, p.Dir())
			mainPort := p.Get(t, "service.go.svc1.vars.port").Int()
			mainAlphaPID, mainGroupPID := servicePIDsFromAlphaLog(t, mainLog, "svc1")
			mainSock := parseSocketPath(t, mainLog)

			mustZordonOK(t, p, "workspace", "create", "wt1", "svc1")
			wtRel := filepath.Join("workspaces", "wt1")
			wtLog := filepath.Join(p.Dir(), "wt1-alpha.log")
			startWT := p.Zordon("start",
				"--timeout", "120s",
				"--alpha-log", wtLog,
			).WithDir(wtRel).WithTimeout(125 * time.Second).Run(t)
			if startWT.ExitCode != 0 {
				t.Fatalf("start wt1: exit %d\nstdout: %s\nstderr: %s", startWT.ExitCode, startWT.Stdout, startWT.Stderr)
			}
			t.Cleanup(func() { _ = p.StopFrom(wtRel) })

			wtInv := mustInvocationState(t, filepath.Join(p.Dir(), wtRel))
			wtPort := p.GetIn(t, wtRel, "service.go.svc1.vars.port").Int()
			wtAlphaPID, wtGroupPID := servicePIDsFromAlphaLog(t, wtLog, "svc1")
			wtSock := parseSocketPath(t, wtLog)

			if !portServing(mainPort, 2*time.Second) || !portServing(wtPort, 2*time.Second) {
				t.Fatalf("services not serving before mutation (main=:%d wt1=:%d)", mainPort, wtPort)
			}

			if c.deleteManifest {
				if err := zfs.RemoveIfPresent(filepath.Join(p.Dir(), invocation.AlphasfileName)); err != nil {
					t.Fatalf("remove Alphasfile: %v", err)
				}
			} else {
				p.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)
			}

			stopWT := p.Zordon("stop").WithDir(wtRel).WithTimeout(15 * time.Second).Run(t)
			if stopWT.ExitCode != 0 {
				t.Fatalf("stop wt1: exit %d\nstdout: %s\nstderr: %s", stopWT.ExitCode, stopWT.Stdout, stopWT.Stderr)
			}
			if stopWT.Stdout != "" {
				t.Errorf("stop wt1 stdout = %q, want empty", stopWT.Stdout)
			}

			assertDaemonStopped(t, wtAlphaPID, wtGroupPID, wtPort, wtSock)
			assertRegistryEmpty(t, p.Home(), wtInv.FsHash)

			if !pidAlive(mainAlphaPID) || !portServing(mainPort, 1*time.Second) {
				t.Fatalf("stopping wt1 killed main alpha pid=%d (alive=%v) on :%d", mainAlphaPID, pidAlive(mainAlphaPID), mainPort)
			}

			// 2nd stop inside wt1 must NOT climb past the workspace boundary to stop main.
			stopWT2 := p.Zordon("stop").WithDir(wtRel).WithTimeout(15 * time.Second).Run(t)
			if stopWT2.ExitCode != 0 {
				t.Fatalf("second stop wt1: exit %d\nstdout: %s\nstderr: %s", stopWT2.ExitCode, stopWT2.Stdout, stopWT2.Stderr)
			}
			if stopWT2.Stdout != "" {
				t.Errorf("second stop wt1 stdout = %q, want empty", stopWT2.Stdout)
			}
			if !strings.Contains(stopWT2.Stderr, "alpha is not running") {
				t.Errorf("second stop wt1 stderr = %q, want %q", stopWT2.Stderr, "alpha is not running")
			}
			if !pidAlive(mainAlphaPID) || !portServing(mainPort, 1*time.Second) {
				t.Fatalf("second stop inside wt1 killed main alpha pid=%d (alive=%v) on :%d", mainAlphaPID, pidAlive(mainAlphaPID), mainPort)
			}

			stopMain := p.Zordon("stop").WithTimeout(15 * time.Second).Run(t)
			if stopMain.ExitCode != 0 {
				t.Fatalf("stop main: exit %d\nstdout: %s\nstderr: %s", stopMain.ExitCode, stopMain.Stdout, stopMain.Stderr)
			}
			assertDaemonStopped(t, mainAlphaPID, mainGroupPID, mainPort, mainSock)
			assertRegistryEmpty(t, p.Home(), mainInv.FsHash)
		})
	}
}

func TestStop_symlinkCwdAndCanonicalization_realDaemon(t *testing.T) {
	cases := map[string]struct {
		deleteManifest bool
	}{
		"broken_alphasfile":  {deleteManifest: false},
		"deleted_alphasfile": {deleteManifest: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			linkTmp := withSymlinkedShortTmpDir(t)
			realBase := mustEvalTempDir(t)
			realRoot := filepath.Join(realBase, "real")
			linkRoot := filepath.Join(realBase, "link")
			if err := zfs.EnsureDir(realRoot); err != nil {
				t.Fatalf("EnsureDir realRoot: %v", err)
			}
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
			}

			home := zordontest.DefaultHome(t)
			pReal := zordontest.NewProject(t,
				zordontest.WithExistingRoot(realRoot),
				zordontest.WithIsolatedHome(home),
			)
			pLink := zordontest.NewProject(t,
				zordontest.WithExistingRoot(linkRoot),
				zordontest.WithIsolatedHome(home),
			)
			pReal.CopyTree("golden/go/echo", "src/svc1")
			pReal.WriteFile("Alphasfile", echoAlphasfile("svc1"))

			start := pReal.Zordon("start",
				"--timeout", "120s",
				"--alpha-log", pReal.AlphaLogPath(),
			).WithEnv("PWD", realRoot).WithEnv("TMPDIR", linkTmp).WithTimeout(125 * time.Second).Run(t)
			if start.ExitCode != 0 {
				t.Fatalf("zordon start (realRoot): exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
			}

			inv := mustInvocationState(t, realRoot)
			alphaPID, groupPID := servicePIDsFromAlphaLog(t, pReal.AlphaLogPath(), "svc1")
			sock := parseSocketPath(t, pReal.AlphaLogPath())

			getPort := pLink.Zordon("get", "service.go.svc1.vars.port").
				WithEnv("PWD", linkRoot).WithEnv("TMPDIR", linkTmp).Run(t)
			if getPort.ExitCode != 0 {
				t.Fatalf("zordon get via linkRoot: exit %d\nstdout: %s\nstderr: %s", getPort.ExitCode, getPort.Stdout, getPort.Stderr)
			}
			port, err := strconv.Atoi(strings.TrimSpace(getPort.Stdout))
			if err != nil {
				t.Fatalf("parse port %q: %v", getPort.Stdout, err)
			}

			status := pLink.Zordon("status").
				WithEnv("PWD", linkRoot).WithEnv("TMPDIR", linkTmp).WithTimeout(15 * time.Second).Run(t)
			if status.ExitCode != 0 {
				t.Fatalf("zordon status via linkRoot: exit %d\nstdout: %s\nstderr: %s", status.ExitCode, status.Stdout, status.Stderr)
			}
			wantPID := fmt.Sprintf("alpha: running pid=%d", alphaPID)
			if !strings.Contains(status.Stdout, wantPID) {
				t.Errorf("zordon status via linkRoot missing %q:\n%s", wantPID, status.Stdout)
			}

			if c.deleteManifest {
				if err := zfs.RemoveIfPresent(filepath.Join(realRoot, invocation.AlphasfileName)); err != nil {
					t.Fatalf("remove Alphasfile: %v", err)
				}
			} else {
				pReal.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)
			}

			stop := pLink.Zordon("stop").
				WithEnv("PWD", linkRoot).WithEnv("TMPDIR", linkTmp).WithTimeout(15 * time.Second).Run(t)
			if stop.ExitCode != 0 {
				t.Fatalf("zordon stop via linkRoot: exit %d\nstdout: %s\nstderr: %s", stop.ExitCode, stop.Stdout, stop.Stderr)
			}
			if stop.Stdout != "" {
				t.Errorf("zordon stop stdout = %q, want empty", stop.Stdout)
			}

			assertDaemonStopped(t, alphaPID, groupPID, port, sock)
			assertRegistryEmpty(t, home, inv.FsHash)
		})
	}
}

func TestStop_federatedLeafOnly_realDaemons(t *testing.T) {
	cases := map[string]struct {
		deleteManifest bool
		stopDir        string
	}{
		"broken_from_root":    {deleteManifest: false, stopDir: ""},
		"broken_from_subdir":  {deleteManifest: false, stopDir: filepath.Join("sub", "deep")},
		"deleted_from_root":   {deleteManifest: true, stopDir: ""},
		"deleted_from_subdir": {deleteManifest: true, stopDir: filepath.Join("sub", "deep")},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			base := mustEvalTempDir(t)
			childDir := filepath.Join(base, "child")
			if err := zfs.EnsureDir(filepath.Join(childDir, "sub", "deep")); err != nil {
				t.Fatalf("EnsureDir child subdir: %v", err)
			}
			home := filepath.Join(base, ".zordon")
			if err := zfs.EnsureDir(home); err != nil {
				t.Fatalf("EnsureDir home: %v", err)
			}

			pParent := zordontest.NewProject(t,
				zordontest.WithExistingRoot(base),
				zordontest.WithIsolatedHome(home),
			)
			pChild := zordontest.NewProject(t,
				zordontest.WithExistingRoot(childDir),
				zordontest.WithIsolatedHome(home),
			)

			pParent.CopyTree("golden/go/echo", "src/parent")
			pParent.WriteFile("Alphasfile", echoAlphasfileSystemGo("parent", "./src/parent", ""))

			pChild.CopyTree("golden/go/echo", "src/child")
			pChild.WriteFile("Alphasfile", echoAlphasfileSystemGo(
				"child",
				"./src/child",
				`parent_addr = "127.0.0.1:${service.go.parent.vars.port}"`,
			))

			start := pChild.Zordon("start",
				"--timeout", "120s",
				"--alpha-log", pChild.AlphaLogPath(),
			).WithTimeout(125 * time.Second).Run(t)
			if start.ExitCode != 0 {
				t.Fatalf("federated zordon start: exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
			}
			t.Cleanup(func() {
				_ = pChild.StopFrom("")
				_ = pParent.StopFrom("")
			})

			parentInv := mustInvocationState(t, base)
			childInv := mustInvocationState(t, childDir)
			parentLog := parentInv.AlphaLogPath()

			parentPort := pParent.Get(t, "service.go.parent.vars.port").Int()
			childPort := pChild.Get(t, "service.go.child.vars.port").Int()
			parentAlphaPID, parentGroupPID := servicePIDsFromAlphaLog(t, parentLog, "parent")
			childAlphaPID, childGroupPID := servicePIDsFromAlphaLog(t, pChild.AlphaLogPath(), "child")
			parentSock := parseSocketPath(t, parentLog)
			childSock := parseSocketPath(t, pChild.AlphaLogPath())

			if !portServing(parentPort, 2*time.Second) || !portServing(childPort, 2*time.Second) {
				t.Fatalf("federated services not serving (parent=:%d child=:%d)", parentPort, childPort)
			}

			if c.deleteManifest {
				if err := zfs.RemoveIfPresent(filepath.Join(childDir, invocation.AlphasfileName)); err != nil {
					t.Fatalf("remove child Alphasfile: %v", err)
				}
			} else {
				pChild.WriteFile("Alphasfile", `service "go" "child" { unclosed`)
			}

			stopCmd := pChild.Zordon("stop").WithTimeout(15 * time.Second)
			if c.stopDir != "" {
				stopCmd = stopCmd.WithDir(c.stopDir)
			}
			stop := stopCmd.Run(t)
			if stop.ExitCode != 0 {
				t.Fatalf("child zordon stop: exit %d\nstdout: %s\nstderr: %s", stop.ExitCode, stop.Stdout, stop.Stderr)
			}
			if stop.Stdout != "" {
				t.Errorf("child zordon stop stdout = %q, want empty", stop.Stdout)
			}

			assertDaemonStopped(t, childAlphaPID, childGroupPID, childPort, childSock)
			assertRegistryEmpty(t, home, childInv.FsHash)

			if !pidAlive(parentAlphaPID) || !portServing(parentPort, 1*time.Second) {
				t.Fatalf("stopping child killed parent alpha pid=%d (alive=%v) on :%d",
					parentAlphaPID, pidAlive(parentAlphaPID), parentPort)
			}

			// 2nd stop from child must NOT climb to stop parent.
			stop2Cmd := pChild.Zordon("stop").WithTimeout(15 * time.Second)
			if c.stopDir != "" {
				stop2Cmd = stop2Cmd.WithDir(c.stopDir)
			}
			stop2 := stop2Cmd.Run(t)
			if stop2.ExitCode != 0 {
				t.Fatalf("second child zordon stop: exit %d\nstdout: %s\nstderr: %s", stop2.ExitCode, stop2.Stdout, stop2.Stderr)
			}
			if stop2.Stdout != "" {
				t.Errorf("second child zordon stop stdout = %q, want empty", stop2.Stdout)
			}
			if !strings.Contains(stop2.Stderr, "alpha is not running") {
				t.Errorf("second child zordon stop stderr = %q, want %q", stop2.Stderr, "alpha is not running")
			}
			if !pidAlive(parentAlphaPID) || !portServing(parentPort, 1*time.Second) {
				t.Fatalf("second child stop killed parent alpha pid=%d (alive=%v) on :%d",
					parentAlphaPID, pidAlive(parentAlphaPID), parentPort)
			}

			stopParent := pParent.Zordon("stop").WithTimeout(15 * time.Second).Run(t)
			if stopParent.ExitCode != 0 {
				t.Fatalf("parent zordon stop: exit %d\nstdout: %s\nstderr: %s", stopParent.ExitCode, stopParent.Stdout, stopParent.Stderr)
			}
			assertDaemonStopped(t, parentAlphaPID, parentGroupPID, parentPort, parentSock)
			assertRegistryEmpty(t, home, parentInv.FsHash)
		})
	}
}

func TestStop_concurrentStops_realDaemon(t *testing.T) {
	p := zordontest.NewProject(t)
	p.CopyTree("golden/go/echo", "src/svc1")
	p.WriteFile("Alphasfile", echoAlphasfile("svc1"))

	start := p.Zordon("start",
		"--timeout", "120s",
		"--alpha-log", p.AlphaLogPath(),
	).WithTimeout(125 * time.Second).Run(t)
	if start.ExitCode != 0 {
		t.Fatalf("zordon start: exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
	}

	inv := mustInvocationState(t, p.Dir())
	port := p.Get(t, "service.go.svc1.vars.port").Int()
	alphaPID, groupPID := servicePIDsFromAlphaLog(t, p.AlphaLogPath(), "svc1")
	sock := parseSocketPath(t, p.AlphaLogPath())

	p.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)

	const callers = 3
	results := make([]zordontest.ZordonResult, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			results[idx] = p.Zordon("stop").WithTimeout(15 * time.Second).Run(t)
		}(i)
	}
	wg.Wait()

	for i, res := range results {
		if res.ExitCode != 0 {
			t.Errorf("concurrent stop #%d: exit %d, want 0\nstdout: %s\nstderr: %s", i, res.ExitCode, res.Stdout, res.Stderr)
		}
		if res.Stdout != "" {
			t.Errorf("concurrent stop #%d: stdout = %q, want empty", i, res.Stdout)
		}
	}

	assertDaemonStopped(t, alphaPID, groupPID, port, sock)
	assertRegistryEmpty(t, p.Home(), inv.FsHash)
	p.AssertNoLeftovers(t)
}

func TestUpgrade_legacySymlinkSocket_realDaemon(t *testing.T) {
	t.Run("status_start_and_orphan_reap", func(t *testing.T) {
		shortTmp := withShortTestTmpDir(t)
		realBase := mustEvalTempDir(t)
		realRoot := filepath.Join(realBase, "real")
		linkRoot := filepath.Join(realBase, "link")
		home := filepath.Join(realBase, ".zordon")
		if err := zfs.EnsureDir(realRoot); err != nil {
			t.Fatalf("EnsureDir realRoot: %v", err)
		}
		if err := zfs.EnsureDir(home); err != nil {
			t.Fatalf("EnsureDir home: %v", err)
		}
		if err := zfs.Symlink(realRoot, linkRoot); err != nil {
			t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
		}

		pReal := zordontest.NewProject(t,
			zordontest.WithExistingRoot(realRoot),
			zordontest.WithIsolatedHome(home),
		)
		pLink := zordontest.NewProject(t,
			zordontest.WithExistingRoot(linkRoot),
			zordontest.WithIsolatedHome(home),
		)
		pReal.CopyTree("golden/go/echo", "src/svc1")
		pReal.WriteFile("Alphasfile", echoAlphasfileSystemGo("svc1", "./src/svc1", ""))

		invLink := mustInvocationState(t, linkRoot)
		legacyHash := invLink.LegacyFsHash()
		legacySock := invLink.LegacySocketPath()
		if legacyHash == "" || legacySock == "" {
			t.Fatalf("expected non-empty legacy hash/socket for symlinked root %s", linkRoot)
		}

		legacyLog := filepath.Join(realBase, "legacy-alpha.log")
		legacyPort := spawnConfiguredLegacyAlpha(t, pLink, invLink, legacyLog, shortTmp, "svc1")
		legacyAlphaPID, legacyGroupPID := servicePIDsFromAlphaLog(t, legacyLog, "svc1")
		if !portServing(legacyPort, 2*time.Second) {
			t.Fatalf("legacy svc1 not serving on :%d", legacyPort)
		}

		// 1. zordon status (text, --agent, --format=json) all observe the running legacy alpha.
		statusText := pLink.Zordon("status").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if statusText.ExitCode != 0 {
			t.Fatalf("zordon status (text): exit %d\nstdout: %s\nstderr: %s", statusText.ExitCode, statusText.Stdout, statusText.Stderr)
		}
		wantTextPID := fmt.Sprintf("alpha: running pid=%d", legacyAlphaPID)
		if !strings.Contains(statusText.Stdout, wantTextPID) {
			t.Errorf("zordon status (text) missing %q:\n%s", wantTextPID, statusText.Stdout)
		}

		statusAgent := pLink.Zordon("--agent", "status").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if statusAgent.ExitCode != 0 {
			t.Fatalf("zordon --agent status: exit %d\nstdout: %s\nstderr: %s", statusAgent.ExitCode, statusAgent.Stdout, statusAgent.Stderr)
		}
		if !strings.Contains(statusAgent.Stdout, "state=running") || !strings.Contains(statusAgent.Stdout, "service=svc1 state=ready") {
			t.Errorf("zordon --agent status unexpected output:\n%s", statusAgent.Stdout)
		}

		statusJSON := pLink.Zordon("status", "--format=json").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if statusJSON.ExitCode != 0 {
			t.Fatalf("zordon status --format=json: exit %d\nstdout: %s\nstderr: %s", statusJSON.ExitCode, statusJSON.Stdout, statusJSON.Stderr)
		}
		var report struct {
			State    string `json:"state"`
			Services []struct {
				Name  string `json:"name"`
				State string `json:"state"`
			} `json:"services"`
		}
		if err := json.Unmarshal([]byte(statusJSON.Stdout), &report); err != nil {
			t.Fatalf("unmarshal status --format=json: %v\nraw: %s", err, statusJSON.Stdout)
		}
		if report.State != "running" {
			t.Errorf("status JSON state = %q, want %q", report.State, "running")
		}
		if len(report.Services) != 1 || report.Services[0].Name != "svc1" || report.Services[0].State != "ready" {
			t.Errorf("status JSON services = %+v, want [svc1 ready]", report.Services)
		}

		// 2. Plant a real orphan under LegacyFsHash and run zordon start to migrate.
		kc := zlock.NewGlobalKeychain(home)
		orphanPGID, orphanDone := spawnSleeperGroup(t)
		if err := registry.Register(kc, home, registry.Entry{
			Port:    zordontest.FreePort(t),
			FsHash:  legacyHash,
			Service: "legacy-orphan",
			PGID:    orphanPGID,
		}); err != nil {
			t.Fatalf("register legacy orphan: %v", err)
		}

		newLog := filepath.Join(realBase, "canonical-alpha.log")
		start := pLink.Zordon("start",
			"--timeout", "120s",
			"--alpha-log", newLog,
		).WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(125 * time.Second).Run(t)
		if start.ExitCode != 0 {
			t.Fatalf("zordon start (migration from legacy): exit %d\nstdout: %s\nstderr: %s", start.ExitCode, start.Stdout, start.Stderr)
		}

		assertDaemonStopped(t, legacyAlphaPID, legacyGroupPID, legacyPort, legacySock)
		select {
		case <-orphanDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("legacy orphan pgid=%d still alive after migration start", orphanPGID)
		}
		assertRegistryEmpty(t, home, legacyHash)

		newAlphaPID, newGroupPID := servicePIDsFromAlphaLog(t, newLog, "svc1")
		if newAlphaPID == legacyAlphaPID || !pidAlive(newAlphaPID) {
			t.Fatalf("replacement alpha pid=%d (legacy=%d, alive=%v)", newAlphaPID, legacyAlphaPID, pidAlive(newAlphaPID))
		}
		canonSock := invLink.SocketPath()
		if gotSock := parseSocketPath(t, newLog); gotSock != canonSock {
			t.Errorf("replacement alpha socket = %q, want canonical %q", gotSock, canonSock)
		}
		if !zfs.Exists(canonSock) {
			t.Errorf("canonical socket %s missing after migration start", canonSock)
		}
		newPortRes := pLink.Zordon("get", "service.go.svc1.vars.port").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).Run(t)
		if newPortRes.ExitCode != 0 {
			t.Fatalf("zordon get after migration: exit %d\nstderr: %s", newPortRes.ExitCode, newPortRes.Stderr)
		}
		newPort, err := strconv.Atoi(strings.TrimSpace(newPortRes.Stdout))
		if err != nil {
			t.Fatalf("parse replacement port %q: %v", newPortRes.Stdout, err)
		}
		if !portServing(newPort, 2*time.Second) {
			t.Fatalf("replacement svc1 not serving on :%d", newPort)
		}

		stopNew := pLink.Zordon("stop").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if stopNew.ExitCode != 0 {
			t.Fatalf("stop replacement alpha: exit %d\nstderr: %s", stopNew.ExitCode, stopNew.Stderr)
		}
		assertDaemonStopped(t, newAlphaPID, newGroupPID, newPort, canonSock)
		assertRegistryEmpty(t, home, invLink.FsHash)
	})

	t.Run("workspace_rm_refuses_running_legacy_alpha", func(t *testing.T) {
		shortTmp := withShortTestTmpDir(t)
		realBase := mustEvalTempDir(t)
		realRoot := filepath.Join(realBase, "real")
		linkRoot := filepath.Join(realBase, "link")
		home := filepath.Join(realBase, ".zordon")
		if err := zfs.EnsureDir(realRoot); err != nil {
			t.Fatalf("EnsureDir realRoot: %v", err)
		}
		if err := zfs.EnsureDir(home); err != nil {
			t.Fatalf("EnsureDir home: %v", err)
		}
		if err := zfs.Symlink(realRoot, linkRoot); err != nil {
			t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
		}

		pReal := zordontest.NewProject(t,
			zordontest.WithExistingRoot(realRoot),
			zordontest.WithIsolatedHome(home),
		)
		pLink := zordontest.NewProject(t,
			zordontest.WithExistingRoot(linkRoot),
			zordontest.WithIsolatedHome(home),
		)
		pReal.CopyTree("golden/go/echo", "src/svc1")
		pReal.GitInit("src/svc1")
		pReal.WriteFile("Alphasfile", echoAlphasfileSystemGo("svc1", "./src/svc1", ""))

		createRes := pLink.Zordon("workspace", "create", "wt1", "svc1").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(2 * time.Minute).Run(t)
		if createRes.ExitCode != 0 {
			t.Fatalf("workspace create wt1: exit %d\nstdout: %s\nstderr: %s", createRes.ExitCode, createRes.Stdout, createRes.Stderr)
		}

		wtLinkDir := filepath.Join(linkRoot, "workspaces", "wt1")
		invWS := mustInvocationState(t, wtLinkDir)
		legacyLog := filepath.Join(realBase, "wt1-legacy-alpha.log")
		wtPort := spawnConfiguredLegacyAlpha(t, pLink, invWS, legacyLog, shortTmp, "svc1")
		wtAlphaPID, wtGroupPID := servicePIDsFromAlphaLog(t, legacyLog, "svc1")
		if !portServing(wtPort, 2*time.Second) {
			t.Fatalf("legacy wt1 svc1 not serving on :%d", wtPort)
		}

		rmRes := pLink.Zordon("workspace", "rm", "wt1").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if rmRes.ExitCode == 0 {
			t.Fatalf("zordon workspace rm wt1 unexpectedly succeeded while legacy alpha pid=%d was running\nstdout: %s\nstderr: %s",
				wtAlphaPID, rmRes.Stdout, rmRes.Stderr)
		}
		if !strings.Contains(rmRes.Stderr, "running") {
			t.Errorf("workspace rm stderr = %q, want mention of running alpha", rmRes.Stderr)
		}
		if !pidAlive(wtAlphaPID) {
			t.Fatalf("legacy wt1 alpha pid=%d died during refused workspace rm", wtAlphaPID)
		}

		stopWT := pLink.Zordon("stop").
			WithDir(filepath.Join("workspaces", "wt1")).
			WithEnv("PWD", wtLinkDir).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
		if stopWT.ExitCode != 0 {
			t.Fatalf("stop legacy wt1: exit %d\nstderr: %s", stopWT.ExitCode, stopWT.Stderr)
		}
		assertDaemonStopped(t, wtAlphaPID, wtGroupPID, wtPort, invWS.LegacySocketPath())
		assertRegistryEmpty(t, home, invWS.LegacyFsHash())

		rmAfter := pLink.Zordon("workspace", "rm", "wt1").
			WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(30 * time.Second).Run(t)
		if rmAfter.ExitCode != 0 {
			t.Fatalf("workspace rm wt1 after stop: exit %d\nstdout: %s\nstderr: %s", rmAfter.ExitCode, rmAfter.Stdout, rmAfter.Stderr)
		}
	})

	t.Run("stop_broken_and_deleted_alphasfile", func(t *testing.T) {
		cases := map[string]struct {
			deleteManifest bool
		}{
			"broken_alphasfile":  {deleteManifest: false},
			"deleted_alphasfile": {deleteManifest: true},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				shortTmp := withShortTestTmpDir(t)
				realBase := mustEvalTempDir(t)
				realRoot := filepath.Join(realBase, "real")
				linkRoot := filepath.Join(realBase, "link")
				home := filepath.Join(realBase, ".zordon")
				if err := zfs.EnsureDir(realRoot); err != nil {
					t.Fatalf("EnsureDir realRoot: %v", err)
				}
				if err := zfs.EnsureDir(home); err != nil {
					t.Fatalf("EnsureDir home: %v", err)
				}
				if err := zfs.Symlink(realRoot, linkRoot); err != nil {
					t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
				}

				pReal := zordontest.NewProject(t,
					zordontest.WithExistingRoot(realRoot),
					zordontest.WithIsolatedHome(home),
				)
				pLink := zordontest.NewProject(t,
					zordontest.WithExistingRoot(linkRoot),
					zordontest.WithIsolatedHome(home),
				)
				pReal.CopyTree("golden/go/echo", "src/svc1")
				pReal.WriteFile("Alphasfile", echoAlphasfileSystemGo("svc1", "./src/svc1", ""))

				invLink := mustInvocationState(t, linkRoot)
				legacyLog := filepath.Join(realBase, "legacy-stop-alpha.log")
				legacyPort := spawnConfiguredLegacyAlpha(t, pLink, invLink, legacyLog, shortTmp, "svc1")
				legacyAlphaPID, legacyGroupPID := servicePIDsFromAlphaLog(t, legacyLog, "svc1")
				if !portServing(legacyPort, 2*time.Second) {
					t.Fatalf("legacy svc1 not serving on :%d", legacyPort)
				}

				if c.deleteManifest {
					if err := zfs.RemoveIfPresent(filepath.Join(realRoot, invocation.AlphasfileName)); err != nil {
						t.Fatalf("remove Alphasfile: %v", err)
					}
				} else {
					pReal.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)
				}

				stop := pLink.Zordon("stop").
					WithEnv("PWD", linkRoot).WithEnv("TMPDIR", shortTmp).WithTimeout(15 * time.Second).Run(t)
				if stop.ExitCode != 0 {
					t.Fatalf("zordon stop on legacy socket: exit %d\nstdout: %s\nstderr: %s", stop.ExitCode, stop.Stdout, stop.Stderr)
				}
				if stop.Stdout != "" {
					t.Errorf("zordon stop stdout = %q, want empty", stop.Stdout)
				}

				assertDaemonStopped(t, legacyAlphaPID, legacyGroupPID, legacyPort, invLink.LegacySocketPath())
				assertRegistryEmpty(t, home, invLink.LegacyFsHash())
			})
		}
	})
}

func echoAlphasfile(svc string) string {
	return fmt.Sprintf(`
sysenv = ["HOME", "USER", "PATH", "LANG", "TMPDIR"]
toolchain {
  go {
    version = "1.26.2"
  }
}

service "go" %q {
  src {
    path = "./src/%s"
    exe = "."
  }

  vars = { port = net::pickport() }

  runtime {
    cmd = ["${fs::bin()}/%s", "-addr", "127.0.0.1:${self.vars.port}"]
  }

  readiness {
    http {
      path = "/"
      port = self.vars.port
    }
    period            = "200ms"
    failure_threshold = 100
  }
}
`, svc, svc, svc)
}

func echoAlphasfileWithDotenv(svc string) string {
	return fmt.Sprintf(`
sysenv = ["HOME", "USER", "PATH", "LANG", "TMPDIR"]
toolchain {
  go {
    version = "1.26.2"
  }
}

service "go" %q {
  src {
    path = "./src/%s"
    exe = "."
  }

  vars = { port = net::pickport() }

  file "dotenv" {
    path = "${fs::src()}/.env"
    body = "PORT=${self.vars.port}\n"
  }

  runtime {
    cmd = ["${fs::bin()}/%s", "-addr", "127.0.0.1:${self.vars.port}"]
  }

  readiness {
    http {
      path = "/"
      port = self.vars.port
    }
    period            = "200ms"
    failure_threshold = 100
  }
}
`, svc, svc, svc)
}

func echoAlphasfileSystemGo(svc, srcPath, extraVar string) string {
	varsBlock := "  vars = {\n    port = net::pickport()\n"
	if extraVar != "" {
		varsBlock += "    " + extraVar + "\n"
	}
	varsBlock += "  }\n"
	return fmt.Sprintf(`
sysenv = ["HOME", "USER", "PATH", "LANG", "TMPDIR"]

service "go" %q {
  src {
    path = %q
    exe = "."
  }

%s
  runtime {
    cmd = ["${fs::bin()}/%s", "-addr", "127.0.0.1:${self.vars.port}"]
  }

  readiness {
    http {
      path = "/"
      port = self.vars.port
    }
    period            = "200ms"
    failure_threshold = 100
  }
}
`, svc, srcPath, varsBlock, svc)
}

func mustEvalTempDir(t *testing.T) string {
	t.Helper()
	realDir, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting(t.TempDir()): %v", err)
	}
	return realDir
}

func mustInvocationState(t *testing.T, dir string) *invocation.InvocationState {
	t.Helper()
	inv, err := invocation.NewInvocationState(dir)
	if err != nil {
		t.Fatalf("NewInvocationState(%s): %v", dir, err)
	}
	return inv
}

func withShortTestTmpDir(t *testing.T) string {
	t.Helper()
	sum := sha256.Sum256([]byte(t.TempDir()))
	shortTmp := filepath.Join("/tmp", "zct-"+hex.EncodeToString(sum[:5]))
	if err := zfs.EnsurePrivateDir(shortTmp); err != nil {
		t.Fatalf("EnsurePrivateDir(%s): %v", shortTmp, err)
	}
	t.Cleanup(func() { _ = zfs.RemoveTree(shortTmp) })
	t.Setenv("TMPDIR", shortTmp)
	return shortTmp
}

func withSymlinkedShortTmpDir(t *testing.T) string {
	t.Helper()
	sum := sha256.Sum256([]byte(t.TempDir()))
	tag := hex.EncodeToString(sum[:5])
	realTmp := filepath.Join("/tmp", "zcr-"+tag)
	linkTmp := filepath.Join("/tmp", "zcl-"+tag)
	if err := zfs.EnsurePrivateDir(realTmp); err != nil {
		t.Fatalf("EnsurePrivateDir(%s): %v", realTmp, err)
	}
	if err := zfs.Symlink(realTmp, linkTmp); err != nil {
		_ = zfs.RemoveTree(realTmp)
		t.Fatalf("Symlink(%s, %s): %v", realTmp, linkTmp, err)
	}
	t.Cleanup(func() {
		_ = zfs.RemoveIfPresent(linkTmp)
		_ = zfs.RemoveTree(realTmp)
	})
	t.Setenv("TMPDIR", linkTmp)
	return linkTmp
}

func servicePIDsFromAlphaLog(t *testing.T, logPath, svc string) (alphaPID, groupPID int) {
	t.Helper()
	reSvc := regexp.MustCompile(`started ` + regexp.QuoteMeta(svc) + ` pid=(\d+)`)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		b, err := zfs.Read(logPath)
		if err == nil {
			if m := reAlphaStartAll.FindAllSubmatch(b, -1); len(m) > 0 {
				alphaPID, _ = strconv.Atoi(string(m[len(m)-1][1]))
			}
			if m := reSvc.FindAllSubmatch(b, -1); len(m) > 0 {
				groupPID, _ = strconv.Atoi(string(m[len(m)-1][1]))
			}
			if alphaPID > 0 && groupPID > 0 {
				return alphaPID, groupPID
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("could not parse alpha pid / %s pid from %s", svc, logPath)
	return 0, 0
}

func assertDaemonStopped(t *testing.T, alphaPID, groupPID, port int, sock string) {
	t.Helper()
	if err := waitGone(func() bool { return !pidAlive(alphaPID) }, 8*time.Second); err != nil {
		t.Fatalf("alpha pid %d still alive after stop: %v", alphaPID, err)
	}
	if err := waitGone(func() bool { return groupGone(groupPID) }, 8*time.Second); err != nil {
		t.Fatalf("service group %d still alive after stop: %v", groupPID, err)
	}
	if portServing(port, 200*time.Millisecond) {
		t.Fatalf("port :%d still serving after stop", port)
	}
	if err := waitGone(func() bool { return zfs.Missing(sock) }, 5*time.Second); err != nil {
		t.Fatalf("socket %s still present after stop: %v", sock, err)
	}
}

func assertRegistryEmpty(t *testing.T, home, fsHash string) {
	t.Helper()
	kc := zlock.NewGlobalKeychain(home)
	var entries []registry.Entry
	deadline := time.Now().Add(8 * time.Second)
	for {
		var err error
		entries, err = registry.ListByFsHash(kc, home, fsHash)
		if err != nil {
			t.Fatalf("ListByFsHash(%s): %v", fsHash, err)
		}
		if len(entries) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(entries) != 0 {
		t.Fatalf("registry still holds %d entries for fs_hash=%s: %+v", len(entries), fsHash, entries)
	}
}

func spawnSleeperGroup(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}
	pgid := cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	})
	return pgid, done
}

// spawnConfiguredLegacyAlpha starts a real bin/alpha bound to invLink.LegacySocketPath()
// and configures it over the control socket with LegacyFsHash, reproducing a running
// pre-canonicalization alpha daemon for upgrade-path conformance tests.
func spawnConfiguredLegacyAlpha(t *testing.T, p *zordontest.Project, invLink *invocation.InvocationState, logPath, tmpDir, svcName string) int {
	t.Helper()
	binDir := filepath.Dir(p.ZordonBin())
	alphaBin := filepath.Join(binDir, "alpha")
	if !zfs.IsExecutableFile(alphaBin) {
		t.Fatalf("alpha binary not executable at %s (run make build.race)", alphaBin)
	}

	legacyHash := invLink.LegacyFsHash()
	legacySock := invLink.LegacySocketPath()
	legacyTmp := filepath.Dir(legacySock)
	if err := zfs.EnsurePrivateDir(legacyTmp); err != nil {
		t.Fatalf("EnsurePrivateDir(%s): %v", legacyTmp, err)
	}
	if err := zfs.EnsureSharedDir(filepath.Dir(logPath)); err != nil {
		t.Fatalf("EnsureSharedDir(%s): %v", filepath.Dir(logPath), err)
	}

	afPath := filepath.Join(invLink.ProjectRoot(), invocation.AlphasfileName)
	tree, err := alphasfile.LoadTree(afPath)
	if err != nil {
		t.Fatalf("LoadTree(%s): %v", afPath, err)
	}
	legacyInv := &invocation.InvocationState{
		Dir:           invLink.Dir,
		Workspace:     invLink.Workspace,
		StateDir:      invLink.StateDir,
		FsHash:        legacyHash,
		TmpDir:        legacyTmp,
		OwnedServices: invLink.OwnedServices,
		Env: map[string]string{
			"ZORDON_WORKSPACE": invLink.Workspace,
			"ZORDON_STATE_DIR": invLink.StateDir,
			"ZORDON_FS_HASH":   legacyHash,
		},
	}
	cfgHash := invocation.ConfigHash(tree.Bytes(), nil)
	plan, err := alphasfile.NewManifestStateFromTree(tree, legacyInv).Plan(nil, cfgHash, alphasfile.TestConfig{})
	if err != nil {
		t.Fatalf("Plan legacy Alphasfile: %v", err)
	}
	af, err := plan.Compute()
	if err != nil {
		t.Fatalf("Compute legacy Alphasfile: %v", err)
	}

	cmd := exec.Command(alphaBin,
		"run",
		"--socket", legacySock,
		"--log-file", logPath,
		"--home", p.Home(),
		"--state-dir", invLink.StateDir,
		"--workspace", invLink.Workspace,
	)
	cmd.Dir = invLink.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	env := append([]string{}, os.Environ()...)
	env = replaceEnvVar(env, "PATH", binDir+string(zfs.PathListSeparator)+os.Getenv("PATH"))
	env = replaceEnvVar(env, "TMPDIR", tmpDir)
	env = replaceEnvVar(env, "ZORDON_HOME", p.Home())
	env = replaceEnvVar(env, "ZORDON_STATE_DIR", invLink.StateDir)
	env = replaceEnvVar(env, "ZORDON_WORKSPACE", invLink.Workspace)
	env = replaceEnvVar(env, "ZORDON_FS_HASH", legacyHash)
	cmd.Env = env

	if err := cmd.Start(); err != nil {
		t.Fatalf("start legacy alpha: %v", err)
	}
	alphaDone := make(chan error, 1)
	go func() { alphaDone <- cmd.Wait() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = control.Roundtrip(ctx, legacySock, &protocol.Request{Op: protocol.OpShutdown})
		select {
		case <-alphaDone:
		case <-time.After(3 * time.Second):
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			<-alphaDone
		}
	})

	waitCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := control.WaitListening(waitCtx, legacySock); err != nil {
		t.Fatalf("legacy alpha failed to listen on %s: %v", legacySock, err)
	}

	conn, err := control.Dial(legacySock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial legacy alpha %s: %v", legacySock, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(120 * time.Second))

	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)
	if err := enc.Write(&protocol.Request{
		Op: protocol.OpConfigure,
		Configure: &protocol.ConfigureArgs{
			AlphasfilePath: afPath,
			Alphasfile:     af,
			Failfast:       true,
			FsHash:         legacyHash,
			CfgHash:        cfgHash,
		},
	}); err != nil {
		t.Fatalf("send legacy OpConfigure: %v", err)
	}

	for {
		var ev protocol.Event
		if err := dec.Read(&ev); err != nil {
			t.Fatalf("recv legacy configure event: %v", err)
		}
		switch ev.Kind {
		case protocol.EventServiceFail:
			t.Fatalf("legacy alpha service %s failed: %s", ev.Service, ev.Error)
		case protocol.EventError:
			t.Fatalf("legacy alpha configure error: %s", ev.Error)
		case protocol.EventDone:
			return servicePortFromAlphasfile(t, af, svcName)
		}
	}
}

func servicePortFromAlphasfile(t *testing.T, af *alphasfile.Alphasfile, svcName string) int {
	t.Helper()
	for _, s := range af.All() {
		if s.Name() == svcName {
			if s.Runtime == nil {
				t.Fatalf("service %s has nil Runtime", svcName)
			}
			raw, ok := s.Runtime.Vars["port"]
			if !ok {
				t.Fatalf("service %s missing port var", svcName)
			}
			port, err := strconv.Atoi(fmt.Sprint(raw))
			if err != nil {
				t.Fatalf("parse port %v for %s: %v", raw, svcName, err)
			}
			return port
		}
	}
	t.Fatalf("service %s not found in Alphasfile", svcName)
	return 0
}

func replaceEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}
