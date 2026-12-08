package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/peterbourgon/ff/v4"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/registry"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

func TestRootCommand_stop_brokenAlphasfile(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, home)
	alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

	mustWrite(t, afPath, `service "go" "api" { unclosed`)
	chdirWithPWD(t, root)

	stderr, err := execZordonStop(t, home)
	if err != nil {
		t.Fatalf("zordon stop with broken Alphasfile: %v (stderr=%q)", err, stderr)
	}
	ops := alpha.receivedOps()
	if len(ops) != 1 || ops[0] != protocol.OpShutdown {
		t.Fatalf("alpha received ops = %v, want [%s] (sock=%s, stderr=%q)", ops, protocol.OpShutdown, inv.SocketPath(), stderr)
	}
	if !strings.Contains(stderr, "shutdown requested (workspace=main)") {
		t.Errorf("stderr = %q, want shutdown requested (workspace=main)", stderr)
	}
}

func TestRootCommand_stop_deletedAlphasfile(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, home)
	alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

	if err := zfs.RemoveIfPresent(afPath); err != nil {
		t.Fatalf("RemoveIfPresent(%s): %v", afPath, err)
	}
	chdirWithPWD(t, root)

	stderr, err := execZordonStop(t, home)
	if err != nil {
		t.Fatalf("zordon stop with deleted Alphasfile: %v (stderr=%q)", err, stderr)
	}
	ops := alpha.receivedOps()
	if len(ops) != 1 || ops[0] != protocol.OpShutdown {
		t.Fatalf("alpha received ops = %v, want [%s] (sock=%s, stderr=%q)", ops, protocol.OpShutdown, inv.SocketPath(), stderr)
	}
	if !strings.Contains(stderr, "shutdown requested (workspace=main)") {
		t.Errorf("stderr = %q, want shutdown requested (workspace=main)", stderr)
	}
}

func TestRootCommand_stop_notRunningWithBrokenAlphasfile(t *testing.T) {
	cases := map[string]struct {
		manifest string
		lockfile string
	}{
		"syntax error": {
			manifest: `service "go" "api" { unclosed`,
		},
		"missing local import": {
			manifest: `import "./does-not-exist" {}`,
		},
		"corrupt lockfile": {
			manifest: `import "./sub" {}`,
			lockfile: "<<<corrupt-lockfile-garbage>>>\x00{{{",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			mustWrite(t, filepath.Join(root, invocation.AlphasfileName), c.manifest)
			if c.lockfile != "" {
				mustWrite(t, filepath.Join(root, alphasfile.LockFileName), c.lockfile)
			}
			chdirWithPWD(t, root)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop when not running (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if !strings.Contains(stderr, "alpha is not running") {
				t.Errorf("stderr = %q, want %q", stderr, "alpha is not running")
			}
		})
	}
}

func TestRootCommand_stop_brokenManifestImportsAndLockfile(t *testing.T) {
	cases := map[string]struct {
		manifest string
		lockfile string
		modfile  string
	}{
		"syntax error": {
			manifest: `service "go" "api" { unclosed`,
		},
		"missing local import": {
			manifest: `import "./does-not-exist" {}`,
		},
		"unresolvable remote import": {
			manifest: `import "github.com/nonexistent-org/nonexistent-repo" {}`,
		},
		"corrupt lockfile with import": {
			manifest: `import "./missing-pkg" {}`,
			lockfile: "NOT VALID LOCKFILE {{{ \x00\xff",
		},
		"corrupt lockfile with valid manifest": {
			manifest: "sysenv = []\n",
			lockfile: "NOT VALID LOCKFILE {{{ \x00\xff",
		},
		"corrupt zordon.mod": {
			manifest: "sysenv = []\n",
			modfile:  `require { broken {{{`,
		},
		"eval error on unset env": {
			manifest: "sysenv = []\nservice \"go\" \"api\" {\n  vars = { x = os::env(\"ZORDON_STOP_TEST_UNSET_VAR\") }\n}\n",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			afPath := filepath.Join(root, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			inv := startLeafInvocation(t, root, home)
			alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

			mustWrite(t, afPath, c.manifest)
			if c.lockfile != "" {
				mustWrite(t, filepath.Join(root, alphasfile.LockFileName), c.lockfile)
			}
			if c.modfile != "" {
				mustWrite(t, filepath.Join(root, "zordon.mod"), c.modfile)
			}
			chdirWithPWD(t, root)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			ops := alpha.receivedOps()
			if len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("alpha received ops = %v, want [%s]", ops, protocol.OpShutdown)
			}
			if !strings.Contains(stderr, "shutdown requested (workspace=main)") {
				t.Errorf("stderr = %q, want shutdown requested (workspace=main)", stderr)
			}
		})
	}
}

func TestRootCommand_stop_fromSubdirAndWorkspace(t *testing.T) {
	cases := map[string]struct {
		workspace  string
		startRel   string
		stopRel    string
		afterStart string // "valid", "broken", "deleted"
		wantWS     string
	}{
		"project subdir normal manifest": {
			startRel:   ".",
			stopRel:    filepath.Join("sub", "deep"),
			afterStart: "valid",
			wantWS:     invocation.MainWorkspace,
		},
		"project subdir broken manifest": {
			startRel:   ".",
			stopRel:    filepath.Join("sub", "deep"),
			afterStart: "broken",
			wantWS:     invocation.MainWorkspace,
		},
		"project subdir named workspaces/foo broken manifest": {
			startRel:   ".",
			stopRel:    filepath.Join("src", invocation.WorkspacesDirName, "foo"),
			afterStart: "broken",
			wantWS:     invocation.MainWorkspace,
		},
		"project subdir deleted manifest": {
			startRel:   ".",
			stopRel:    filepath.Join("sub", "deep"),
			afterStart: "deleted",
			wantWS:     invocation.MainWorkspace,
		},
		"named workspace root broken manifest": {
			workspace:  "feat",
			startRel:   filepath.Join(invocation.WorkspacesDirName, "feat"),
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat"),
			afterStart: "broken",
			wantWS:     "feat",
		},
		"named workspace root deleted manifest": {
			workspace:  "feat",
			startRel:   filepath.Join(invocation.WorkspacesDirName, "feat"),
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat"),
			afterStart: "deleted",
			wantWS:     "feat",
		},
		"named workspace subdir broken manifest": {
			workspace:  "feat",
			startRel:   filepath.Join(invocation.WorkspacesDirName, "feat"),
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat", "src", "api"),
			afterStart: "broken",
			wantWS:     "feat",
		},
		"named workspace subdir deleted manifest": {
			workspace:  "feat",
			startRel:   filepath.Join(invocation.WorkspacesDirName, "feat"),
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat", "src", "api"),
			afterStart: "deleted",
			wantWS:     "feat",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			afPath := filepath.Join(root, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			if c.workspace != "" {
				ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, c.workspace))
				if err := ws.Create(); err != nil {
					t.Fatalf("Create workspace: %v", err)
				}
			}
			stopDir := filepath.Join(root, c.stopRel)
			mustDir(t, stopDir)

			inv := startLeafInvocation(t, filepath.Join(root, c.startRel), home)
			alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

			switch c.afterStart {
			case "broken":
				mustWrite(t, afPath, `service "go" "api" { broken`)
			case "deleted":
				if err := zfs.RemoveIfPresent(afPath); err != nil {
					t.Fatalf("RemoveIfPresent: %v", err)
				}
			}
			chdirWithPWD(t, stopDir)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop(%s): %v (stderr=%q)", stopDir, err, stderr)
			}
			ops := alpha.receivedOps()
			if len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("alpha received ops = %v, want [%s] (sock=%s, stderr=%q)", ops, protocol.OpShutdown, inv.SocketPath(), stderr)
			}
			wantLog := "shutdown requested (workspace=" + c.wantWS + ")"
			if !strings.Contains(stderr, wantLog) {
				t.Errorf("stderr = %q, want %q", stderr, wantLog)
			}
		})
	}
}

func TestRootCommand_stop_symlinkCwdVsRealpath(t *testing.T) {
	cases := map[string]struct {
		startViaLink bool
		stopVia      string // "real", "link", "ext-sublink", "link-ws-sub"
		workspace    string
		afterStart   string // "valid", "broken", "deleted"
		wantWS       string
	}{
		"start realpath, stop symlink root (valid)": {
			startViaLink: false,
			stopVia:      "link",
			afterStart:   "valid",
			wantWS:       invocation.MainWorkspace,
		},
		"start realpath, stop symlink root (broken)": {
			startViaLink: false,
			stopVia:      "link",
			afterStart:   "broken",
			wantWS:       invocation.MainWorkspace,
		},
		"start realpath, stop symlink root (deleted)": {
			startViaLink: false,
			stopVia:      "link",
			afterStart:   "deleted",
			wantWS:       invocation.MainWorkspace,
		},
		"start symlink root, stop realpath (broken)": {
			startViaLink: true,
			stopVia:      "real",
			afterStart:   "broken",
			wantWS:       invocation.MainWorkspace,
		},
		"start symlink root, stop realpath (deleted)": {
			startViaLink: true,
			stopVia:      "real",
			afterStart:   "deleted",
			wantWS:       invocation.MainWorkspace,
		},
		"start realpath, stop external symlink to subdir (broken)": {
			startViaLink: false,
			stopVia:      "ext-sublink",
			afterStart:   "broken",
			wantWS:       invocation.MainWorkspace,
		},
		"start realpath, stop external symlink to subdir (deleted)": {
			startViaLink: false,
			stopVia:      "ext-sublink",
			afterStart:   "deleted",
			wantWS:       invocation.MainWorkspace,
		},
		"start realpath workspace, stop symlink workspace subdir (broken)": {
			startViaLink: false,
			stopVia:      "link-ws-sub",
			workspace:    "feat",
			afterStart:   "broken",
			wantWS:       "feat",
		},
		"start realpath workspace, stop symlink workspace subdir (deleted)": {
			startViaLink: false,
			stopVia:      "link-ws-sub",
			workspace:    "feat",
			afterStart:   "deleted",
			wantWS:       "feat",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			base, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(base, "home")
			mustDir(t, home)

			realRoot := filepath.Join(base, "real-proj")
			realSub := filepath.Join(realRoot, "sub", "deep")
			mustDir(t, realSub)
			afPath := filepath.Join(realRoot, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			if c.workspace != "" {
				ws := invocation.NewProject(realRoot).Workspace(mustWorkspaceName(t, c.workspace))
				if err := ws.Create(); err != nil {
					t.Fatalf("Create workspace: %v", err)
				}
				mustDir(t, filepath.Join(realRoot, invocation.WorkspacesDirName, c.workspace, "src", "api"))
			}

			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
			}
			extSubLink := filepath.Join(base, "ext-sublink")
			if err := zfs.Symlink(realSub, extSubLink); err != nil {
				t.Fatalf("Symlink(%s, %s): %v", realSub, extSubLink, err)
			}

			startDir := realRoot
			if c.startViaLink {
				startDir = linkRoot
			}
			if c.workspace != "" {
				startDir = filepath.Join(startDir, invocation.WorkspacesDirName, c.workspace)
			}

			inv := startLeafInvocationWithPWD(t, startDir, home)
			alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

			switch c.afterStart {
			case "broken":
				mustWrite(t, afPath, `service "go" "api" { broken`)
			case "deleted":
				if err := zfs.RemoveIfPresent(afPath); err != nil {
					t.Fatalf("RemoveIfPresent: %v", err)
				}
			}

			var stopDir string
			switch c.stopVia {
			case "real":
				stopDir = realRoot
			case "link":
				stopDir = linkRoot
			case "ext-sublink":
				stopDir = extSubLink
			case "link-ws-sub":
				stopDir = filepath.Join(linkRoot, invocation.WorkspacesDirName, c.workspace, "src", "api")
			}
			chdirWithPWD(t, stopDir)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop(%s): %v (stderr=%q)", stopDir, err, stderr)
			}
			ops := alpha.receivedOps()
			if len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("alpha received ops = %v, want [%s] (sock=%s, stderr=%q)", ops, protocol.OpShutdown, inv.SocketPath(), stderr)
			}
			wantLog := "shutdown requested (workspace=" + c.wantWS + ")"
			if !strings.Contains(stderr, wantLog) {
				t.Errorf("stderr = %q, want %q", stderr, wantLog)
			}
		})
	}
}

func TestRootCommand_stop_legacySymlinkSocketUpgradePath(t *testing.T) {
	cases := map[string]struct {
		afterStart string // "broken" or "deleted"
	}{
		"broken Alphasfile":  {afterStart: "broken"},
		"deleted Alphasfile": {afterStart: "deleted"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			base, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(base, "home")
			mustDir(t, home)

			realRoot := filepath.Join(base, "real-proj")
			mustDir(t, realRoot)
			afPath := filepath.Join(realRoot, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			invLink, err := invocation.NewInvocationState(linkRoot)
			if err != nil {
				t.Fatalf("NewInvocationState(linkRoot): %v", err)
			}
			legacySock := invLink.LegacySocketPath()
			if legacySock == "" {
				t.Fatal("expected non-empty LegacySocketPath for symlinked root")
			}
			alpha := startMockAlpha(t, legacySock, protocol.Response{OK: true})

			switch c.afterStart {
			case "broken":
				mustWrite(t, afPath, `broken {{{`)
			case "deleted":
				if err := zfs.RemoveIfPresent(afPath); err != nil {
					t.Fatalf("RemoveIfPresent: %v", err)
				}
			}
			chdirWithPWD(t, linkRoot)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop on legacy symlink socket (%s): %v (stderr=%q)", hint, err, stderr)
			}
			ops := alpha.receivedOps()
			if len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("legacy alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
			}
		})
	}
}

func TestRootCommand_stop_federatedLeafOnly(t *testing.T) {
	cases := map[string]struct {
		parentState string // "valid", "broken", "deleted"
		leafState   string // "broken", "deleted"
		stopRel     string
	}{
		"both manifests broken from leaf root": {
			parentState: "broken",
			leafState:   "broken",
			stopRel:     ".",
		},
		"both manifests broken from leaf subdir": {
			parentState: "broken",
			leafState:   "broken",
			stopRel:     filepath.Join("sub", "deep"),
		},
		"parent valid and leaf deleted from leaf root": {
			parentState: "valid",
			leafState:   "deleted",
			stopRel:     ".",
		},
		"parent broken and leaf deleted from leaf subdir": {
			parentState: "broken",
			leafState:   "deleted",
			stopRel:     filepath.Join("sub", "deep"),
		},
		"both manifests deleted from leaf subdir": {
			parentState: "deleted",
			leafState:   "deleted",
			stopRel:     filepath.Join("sub", "deep"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			bound, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(bound, ".zordon")
			parentDir := filepath.Join(bound, "parent")
			leafDir := filepath.Join(parentDir, "leaf")
			stopDir := filepath.Join(leafDir, c.stopRel)
			mustDir(t, home)
			mustDir(t, stopDir)

			parentAF := filepath.Join(parentDir, invocation.AlphasfileName)
			leafAF := filepath.Join(leafDir, invocation.AlphasfileName)
			mustWrite(t, parentAF, "sysenv = []\n")
			mustWrite(t, leafAF, "sysenv = []\n")

			chdirWithPWD(t, leafDir)
			fed, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
			if err != nil {
				t.Fatalf("NewFederationState: %v", err)
			}
			if len(fed.Levels()) != 2 {
				t.Fatalf("levels = %d, want 2 (parent + leaf)", len(fed.Levels()))
			}
			parentAlpha := startMockAlpha(t, fed.Levels()[0].Invocation().SocketPath(), protocol.Response{OK: true})
			leafAlpha := startMockAlpha(t, fed.Levels()[1].Invocation().SocketPath(), protocol.Response{OK: true})

			switch c.parentState {
			case "broken":
				mustWrite(t, parentAF, `broken parent {{{`)
			case "deleted":
				if err := zfs.RemoveIfPresent(parentAF); err != nil {
					t.Fatalf("RemoveIfPresent(parent): %v", err)
				}
			}
			switch c.leafState {
			case "broken":
				mustWrite(t, leafAF, `broken leaf {{{`)
			case "deleted":
				if err := zfs.RemoveIfPresent(leafAF); err != nil {
					t.Fatalf("RemoveIfPresent(leaf): %v", err)
				}
			}

			chdirWithPWD(t, stopDir)
			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if ops := leafAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Errorf("leaf alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
			}
			if ops := parentAlpha.receivedOps(); len(ops) != 0 {
				t.Errorf("parent alpha ops = %v, want none", ops)
			}
		})
	}
}

func TestRootCommand_stop_federatedExternalSymlinkDeletedLeafLegacySocket(t *testing.T) {
	withShortTmpDir(t)
	bound, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting: %v", err)
	}
	home := filepath.Join(bound, ".zordon")
	parentDir := filepath.Join(bound, "parent")
	leafDir := filepath.Join(parentDir, "leaf")
	leafSub := filepath.Join(leafDir, "sub")
	mustDir(t, home)
	mustDir(t, leafSub)

	parentAF := filepath.Join(parentDir, invocation.AlphasfileName)
	leafAF := filepath.Join(leafDir, invocation.AlphasfileName)
	mustWrite(t, parentAF, "sysenv = []\n")
	mustWrite(t, leafAF, "sysenv = []\n")

	extLeafLink := filepath.Join(bound, "elsewhere", "leaf-link")
	mustDir(t, filepath.Dir(extLeafLink))
	if err := zfs.Symlink(leafDir, extLeafLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	parentInv, err := invocation.NewInvocationState(parentDir)
	if err != nil {
		t.Fatalf("NewInvocationState(parentDir): %v", err)
	}
	leafLinkInv, err := invocation.NewInvocationState(extLeafLink)
	if err != nil {
		t.Fatalf("NewInvocationState(extLeafLink): %v", err)
	}
	legacyLeafSock := leafLinkInv.LegacySocketPath()
	if legacyLeafSock == "" {
		t.Fatal("expected non-empty LegacySocketPath for extLeafLink")
	}

	parentAlpha := startMockAlpha(t, parentInv.SocketPath(), protocol.Response{OK: true})
	leafAlpha := startMockAlpha(t, legacyLeafSock, protocol.Response{OK: true})

	// Delete leaf Alphasfile and invoke stop from a subdir of the external symlink.
	if err := zfs.RemoveIfPresent(leafAF); err != nil {
		t.Fatalf("RemoveIfPresent(leafAF): %v", err)
	}
	chdirWithPWD(t, filepath.Join(extLeafLink, "sub"))

	stderr, err := execZordonStop(t, home)
	if err != nil {
		t.Fatalf("zordon stop: %v (stderr=%q)", err, stderr)
	}
	if ops := leafAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
		t.Errorf("leaf legacy alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
	}
	if ops := parentAlpha.receivedOps(); len(ops) != 0 {
		t.Errorf("parent alpha ops = %v, want none (must not stop parent when leaf legacy alpha is running)", ops)
	}
}

func TestRootCommand_stop_noAlphasfileNotRunning(t *testing.T) {
	withShortTmpDir(t)
	dir := t.TempDir()
	home := t.TempDir()
	chdirWithPWD(t, dir)

	_, err := execZordonStop(t, home)
	if !errors.Is(err, invocation.ErrNoAlphasfile) {
		t.Fatalf("zordon stop error = %v, want %v", err, invocation.ErrNoAlphasfile)
	}
}

func TestRootCommand_stop_deletedAlphasfileWorkspaceNotRunningDoesNotStopMain(t *testing.T) {
	cases := map[string]struct {
		stopRel    string
		withMarker bool
	}{
		"marked workspace root": {
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat"),
			withMarker: true,
		},
		"marked workspace subdir": {
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat", "src", "api"),
			withMarker: true,
		},
		"conventional workspace subdir without marker": {
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat", "src", "api"),
			withMarker: false,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			afPath := filepath.Join(root, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			if c.withMarker {
				ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
				if err := ws.Create(); err != nil {
					t.Fatalf("Create workspace: %v", err)
				}
			}
			stopDir := filepath.Join(root, c.stopRel)
			mustDir(t, stopDir)

			mainInv := startLeafInvocation(t, root, home)
			mustDir(t, mainInv.StateDir)
			mainAlpha := startMockAlpha(t, mainInv.SocketPath(), protocol.Response{OK: true})

			if err := zfs.RemoveIfPresent(afPath); err != nil {
				t.Fatalf("RemoveIfPresent: %v", err)
			}
			chdirWithPWD(t, stopDir)

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if !strings.Contains(stderr, "alpha is not running") {
				t.Errorf("stderr = %q, want %q", stderr, "alpha is not running")
			}
			if ops := mainAlpha.receivedOps(); len(ops) != 0 {
				t.Fatalf("main alpha ops = %v, want none (stop ran from stopped workspace feat)", ops)
			}
		})
	}
}

func TestRootCommand_stop_federatedLeafDeletedNotRunningDoesNotStopParent(t *testing.T) {
	cases := map[string]struct {
		parentState string // "valid", "broken", "deleted"
		stopRel     string
	}{
		"parent valid, leaf deleted, from leaf root": {
			parentState: "valid",
			stopRel:     ".",
		},
		"parent valid, leaf deleted, from leaf subdir": {
			parentState: "valid",
			stopRel:     filepath.Join("sub", "deep"),
		},
		"parent broken, leaf deleted, from leaf subdir": {
			parentState: "broken",
			stopRel:     filepath.Join("sub", "deep"),
		},
		"both deleted, from leaf root": {
			parentState: "deleted",
			stopRel:     ".",
		},
		"both deleted, from leaf subdir": {
			parentState: "deleted",
			stopRel:     filepath.Join("sub", "deep"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			bound, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(bound, ".zordon")
			parentDir := filepath.Join(bound, "parent")
			leafDir := filepath.Join(parentDir, "leaf")
			stopDir := filepath.Join(leafDir, c.stopRel)
			mustDir(t, home)
			mustDir(t, stopDir)

			parentAF := filepath.Join(parentDir, invocation.AlphasfileName)
			leafAF := filepath.Join(leafDir, invocation.AlphasfileName)
			mustWrite(t, parentAF, "sysenv = []\n")
			mustWrite(t, leafAF, "sysenv = []\n")

			chdirWithPWD(t, leafDir)
			fed, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
			if err != nil {
				t.Fatalf("NewFederationState: %v", err)
			}
			if len(fed.Levels()) != 2 {
				t.Fatalf("levels = %d, want 2 (parent + leaf)", len(fed.Levels()))
			}
			parentInv := fed.Levels()[0].Invocation()
			leafInv := fed.Levels()[1].Invocation()
			mustDir(t, parentInv.StateDir)
			// Simulate a prior leaf start leaving behind workspaces/main, while leaf alpha is currently stopped.
			mustDir(t, leafInv.StateDir)
			parentAlpha := startMockAlpha(t, parentInv.SocketPath(), protocol.Response{OK: true})

			switch c.parentState {
			case "broken":
				mustWrite(t, parentAF, `broken parent {{{`)
			case "deleted":
				if err := zfs.RemoveIfPresent(parentAF); err != nil {
					t.Fatalf("RemoveIfPresent(parent): %v", err)
				}
			}
			if err := zfs.RemoveIfPresent(leafAF); err != nil {
				t.Fatalf("RemoveIfPresent(leaf): %v", err)
			}

			chdirWithPWD(t, stopDir)
			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if !strings.Contains(stderr, "alpha is not running") {
				t.Errorf("stderr = %q, want %q", stderr, "alpha is not running")
			}
			if ops := parentAlpha.receivedOps(); len(ops) != 0 {
				t.Fatalf("parent alpha ops = %v, want none (leaf is not running; parent is shared infra)", ops)
			}
		})
	}
}

func TestRootCommand_stop_alphaError(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, home)
	startMockAlpha(t, inv.SocketPath(), protocol.Response{Error: "busy"})

	mustWrite(t, afPath, `broken {{{`)
	chdirWithPWD(t, root)

	_, err := execZordonStop(t, home)
	if err == nil || !strings.Contains(err.Error(), "alpha: busy") {
		t.Fatalf("zordon stop error = %v, want %q", err, "alpha: busy")
	}
}

func TestRootCommand_stop_invalidWorkspace(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `broken {{{`)
	mainState := filepath.Join(root, invocation.WorkspacesDirName, invocation.MainWorkspace)
	mustDir(t, mainState)
	chdirWithPWD(t, mainState)

	_, err := execZordonStop(t, home)
	if !errors.Is(err, invocation.ErrMainWorkspace) {
		t.Fatalf("zordon stop in workspaces/main error = %v, want %v", err, invocation.ErrMainWorkspace)
	}
}

func TestRootCommand_stop_customHomeAndUnsetHome(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	customHome := filepath.Join(t.TempDir(), "custom-home")
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, customHome)
	alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

	mustWrite(t, afPath, `service "go" "api" { broken`)
	chdirWithPWD(t, root)

	stderr, err := execZordonStop(t, customHome)
	if err != nil {
		t.Fatalf("zordon --home %s stop: %v (stderr=%q)", customHome, err, stderr)
	}
	if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
		t.Fatalf("alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
	}

	// Plain `zordon stop` (without --clean) does not require HOME or ZORDON_HOME.
	t.Setenv("HOME", "")
	t.Setenv("ZORDON_HOME", "")
	stderr, err = execZordonStop(t, "")
	if err != nil {
		t.Fatalf("zordon stop with unset HOME: %v (stderr=%q)", err, stderr)
	}
	if ops := alpha.receivedOps(); len(ops) != 2 {
		t.Fatalf("alpha ops = %v, want 2 shutdowns", ops)
	}
}

func TestRootCommand_stop_cleanStopsBeforeCleanPhase(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, home)
	alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

	// Break Alphasfile: `zordon stop --clean` must still stop the running alpha
	// first before failing when the clean phase tries to load Alphasfile.
	mustWrite(t, afPath, `service "go" "api" { unclosed`)
	chdirWithPWD(t, root)

	stderr, err := execZordonStop(t, home, "--clean")
	if err == nil {
		t.Fatalf("zordon stop --clean with broken Alphasfile succeeded, want parse error from clean phase (stderr=%q)", stderr)
	}
	if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
		t.Fatalf("alpha ops = %v, want [%s] before clean phase failed", ops, protocol.OpShutdown)
	}
}

func TestRunCommandTool_stop_brokenAndDeletedAlphasfile(t *testing.T) {
	cases := map[string]struct {
		running    bool
		afterStart string // "broken", "deleted"
		wantText   string
	}{
		"running with broken Alphasfile": {
			running:    true,
			afterStart: "broken",
			wantText:   "shutdown requested (workspace=main)",
		},
		"running with deleted Alphasfile": {
			running:    true,
			afterStart: "deleted",
			wantText:   "shutdown requested (workspace=main)",
		},
		"not running with broken Alphasfile": {
			running:    false,
			afterStart: "broken",
			wantText:   "alpha is not running",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := filepath.Join(t.TempDir(), "mcp-home")
			afPath := filepath.Join(root, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			var alpha *mockAlpha
			if c.running {
				inv := startLeafInvocation(t, root, home)
				alpha = startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})
			}

			switch c.afterStart {
			case "broken":
				mustWrite(t, afPath, `service "go" "api" { broken`)
			case "deleted":
				if err := zfs.RemoveIfPresent(afPath); err != nil {
					t.Fatalf("RemoveIfPresent: %v", err)
				}
			}
			chdirWithPWD(t, root)

			res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "stop", nil)
			if err != nil {
				t.Fatalf("runCommandTool(stop) protocol error = %v", err)
			}
			text := mcpResultText(res)
			if res.IsError {
				t.Fatalf("runCommandTool(stop) IsError = true, want false; text=%q", text)
			}
			if !strings.Contains(text, c.wantText) {
				t.Errorf("tool output = %q, want substring %q", text, c.wantText)
			}
			if alpha != nil {
				if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
					t.Fatalf("alpha received ops = %v, want [%s]", ops, protocol.OpShutdown)
				}
			}
		})
	}
}

func TestRunStatus_symlinkAndLegacySocket(t *testing.T) {
	cases := map[string]struct {
		useLegacy bool
	}{
		"canonical socket via symlink cwd": {useLegacy: false},
		"legacy socket via symlink cwd":    {useLegacy: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			base, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(base, "home")
			mustDir(t, home)

			realRoot := filepath.Join(base, "real-proj")
			mustDir(t, realRoot)
			mustWrite(t, filepath.Join(realRoot, invocation.AlphasfileName), "sysenv = []\n")

			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			invLink, err := invocation.NewInvocationState(linkRoot)
			if err != nil {
				t.Fatalf("NewInvocationState: %v", err)
			}
			sock := invLink.SocketPath()
			if c.useLegacy {
				sock = invLink.LegacySocketPath()
			}
			startMockAlphaState(t, sock, &protocol.StateInfo{
				PID: 4242,
			})

			chdirWithPWD(t, linkRoot)
			var stdout, stderr bytes.Buffer
			cmd, _ := buildRootCommand(commandIO{Stdin: nil, Stdout: &stdout, Stderr: &stderr})
			if err := cmd.ParseAndRun(t.Context(), []string{"--home", home, "status"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
				t.Fatalf("zordon status (%s): %v (stderr=%q)", hint, err, stderr.String())
			}
			if !strings.Contains(stdout.String(), "4242") {
				t.Errorf("status stdout = %q, want alpha pid 4242", stdout.String())
			}
		})
	}
}

func TestResolveLevel_symlinkAndLegacySocketReuse(t *testing.T) {
	cases := map[string]struct {
		useLegacy bool
	}{
		"canonical socket": {useLegacy: false},
		"legacy socket":    {useLegacy: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			base, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			home := filepath.Join(base, "home")
			mustDir(t, home)

			realRoot := filepath.Join(base, "real-proj")
			mustDir(t, realRoot)
			mustWrite(t, filepath.Join(realRoot, invocation.AlphasfileName), "sysenv = []\n")

			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			chdirWithPWD(t, linkRoot)
			kc := zlock.NewGlobalKeychain(home)
			fed, err := NewFederationState(home, kc)
			if err != nil {
				t.Fatalf("NewFederationState: %v", err)
			}
			if len(fed.Levels()) != 1 {
				t.Fatalf("levels = %d, want 1", len(fed.Levels()))
			}
			lvl := fed.Levels()[0]
			lvl.isLeaf = false // test parent reuse path as well as oldSock detection

			wantSock := lvl.Invocation().SocketPath()
			if c.useLegacy {
				wantSock = lvl.Invocation().LegacySocketPath()
			}
			cfgHash := lvl.ConfigHash([]byte("null"))
			startMockAlphaState(t, wantSock, &protocol.StateInfo{
				PID:     5151,
				CfgHash: cfgHash,
			})

			_, _, old, oldSock, reused, err := resolveLevel(t.Context(), lvl, cfgHash, nil, alphasfile.TestConfig{}, zlock.GlobalKeychain{})
			if err != nil {
				t.Fatalf("resolveLevel(%s): %v", hint, err)
			}
			if !reused {
				t.Errorf("reused = false, want true")
			}
			if old == nil || old.PID != 5151 {
				t.Errorf("old = %+v, want PID 5151", old)
			}
			if oldSock != wantSock {
				t.Errorf("oldSock = %q, want %q", oldSock, wantSock)
			}
		})
	}
}

func TestWorkspaceAlphaRunning_symlinkAndLegacySocket(t *testing.T) {
	cases := map[string]struct {
		useLegacy bool
	}{
		"canonical socket": {useLegacy: false},
		"legacy socket":    {useLegacy: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			base, err := zfs.EvalExisting(t.TempDir())
			if err != nil {
				t.Fatalf("EvalExisting: %v", err)
			}
			realRoot := filepath.Join(base, "real-proj")
			mustDir(t, realRoot)
			mustWrite(t, filepath.Join(realRoot, invocation.AlphasfileName), "sysenv = []\n")

			ws := invocation.NewProject(realRoot).Workspace(mustWorkspaceName(t, "feat"))
			if err := ws.Create(); err != nil {
				t.Fatalf("Create workspace: %v", err)
			}
			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink: %v", err)
			}
			inv, err := invocation.NewInvocationState(filepath.Join(linkRoot, invocation.WorkspacesDirName, "feat"))
			if err != nil {
				t.Fatalf("NewInvocationState: %v", err)
			}

			running, err := workspaceAlphaRunning(inv, zlock.GlobalKeychain{})
			if err != nil || running {
				t.Fatalf("before listen: running=%v err=%v, want false, nil", running, err)
			}

			sock := inv.SocketPath()
			if c.useLegacy {
				sock = inv.LegacySocketPath()
			}
			startMockAlpha(t, sock, protocol.Response{OK: true})

			running, err = workspaceAlphaRunning(inv, zlock.GlobalKeychain{})
			if err != nil || !running {
				t.Fatalf("after listen (%s): running=%v err=%v, want true, nil", hint, running, err)
			}
		})
	}
}

func TestReconcileAlpha_reapsLegacySymlinkOrphanAndSparesCanonical(t *testing.T) {
	withShortTmpDir(t)
	base, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting: %v", err)
	}
	home := filepath.Join(base, "home")
	mustDir(t, home)

	realRoot := filepath.Join(base, "real-proj")
	mustDir(t, realRoot)
	mustWrite(t, filepath.Join(realRoot, invocation.AlphasfileName), "sysenv = []\n")

	linkRoot := filepath.Join(base, "link-proj")
	if err := zfs.Symlink(realRoot, linkRoot); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	chdirWithPWD(t, linkRoot)
	kc := zlock.NewGlobalKeychain(home)
	fed, err := NewFederationState(home, kc)
	if err != nil {
		t.Fatalf("NewFederationState: %v", err)
	}
	if len(fed.Levels()) != 1 {
		t.Fatalf("levels = %d, want 1", len(fed.Levels()))
	}
	lvl := fed.Levels()[0]
	inv := lvl.Invocation()
	legacyHash := inv.LegacyFsHash()
	if legacyHash == "" || legacyHash == inv.FsHash {
		t.Fatalf("expected distinct LegacyFsHash for symlinked root; got canonical=%q legacy=%q", inv.FsHash, legacyHash)
	}

	legacyPGID, legacyDone := spawnTestSleeper(t)
	canonicalPGID, _ := spawnTestSleeper(t)

	if err := registry.Register(kc, home, registry.Entry{
		Port:    49101,
		FsHash:  legacyHash,
		Service: "legacy-svc",
		PGID:    legacyPGID,
	}); err != nil {
		t.Fatalf("Register legacy entry: %v", err)
	}
	if err := registry.Register(kc, home, registry.Entry{
		Port:    49102,
		FsHash:  inv.FsHash,
		Service: "canonical-svc",
		PGID:    canonicalPGID,
	}); err != nil {
		t.Fatalf("Register canonical entry: %v", err)
	}

	var logBuf bytes.Buffer
	cfg := startConfig{
		alphaBin:   filepath.Join(base, "nonexistent-alpha-bin"),
		zordonHome: home,
		kc:         kc,
		timeout:    2 * time.Second,
	}
	// reconcileAlpha runs legacy registry reap before spawning alpha, so a
	// missing alpha binary still exercises the full reap path cleanly.
	_, err = reconcileAlpha(t.Context(), lvl, &alphasfile.Alphasfile{}, nil, nil, "", nil, nil, cfg, zlog.New(&logBuf, false))
	if err == nil {
		t.Fatal("reconcileAlpha with nonexistent alpha binary succeeded, want spawn error")
	}

	legacyEntries, err := registry.ListByFsHash(kc, home, legacyHash)
	if err != nil {
		t.Fatalf("ListByFsHash(legacy): %v", err)
	}
	if len(legacyEntries) != 0 {
		t.Fatalf("legacy registry entries = %+v, want empty after reap", legacyEntries)
	}
	select {
	case <-legacyDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("legacy orphan pgid %d still alive after reconcileAlpha reap", legacyPGID)
	}

	canonicalEntries, err := registry.ListByFsHash(kc, home, inv.FsHash)
	if err != nil {
		t.Fatalf("ListByFsHash(canonical): %v", err)
	}
	if len(canonicalEntries) != 1 || canonicalEntries[0].Service != "canonical-svc" {
		t.Fatalf("canonical registry entries = %+v, want [canonical-svc]", canonicalEntries)
	}
	if err := syscall.Kill(-canonicalPGID, 0); err != nil {
		t.Errorf("canonical pgid %d should still be alive, got %v", canonicalPGID, err)
	}
}

func spawnTestSleeper(t *testing.T) (int, <-chan struct{}) {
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

func execZordonStop(t *testing.T, home string, extraArgs ...string) (string, error) {
	t.Helper()
	var stderr bytes.Buffer
	cmd, _ := buildRootCommand(commandIO{Stdin: nil, Stdout: io.Discard, Stderr: &stderr})
	args := make([]string, 0, len(extraArgs)+3)
	if home != "" {
		args = append(args, "--home", home)
	}
	args = append(args, "stop")
	args = append(args, extraArgs...)
	err := cmd.ParseAndRun(t.Context(), args, ff.WithEnvVarPrefix("ZORDON"))
	return stderr.String(), err
}

func chdirWithPWD(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("PWD", dir)
}

func withShortTmpDir(t *testing.T) string {
	t.Helper()
	sum := sha256.Sum256([]byte(t.TempDir()))
	shortTmp := filepath.Join("/tmp", "zstop-"+hex.EncodeToString(sum[:6]))
	if err := zfs.EnsurePrivateDir(shortTmp); err != nil {
		t.Fatalf("EnsurePrivateDir(%s): %v", shortTmp, err)
	}
	t.Cleanup(func() { _ = zfs.RemoveTree(shortTmp) })
	t.Setenv("TMPDIR", shortTmp)
	return shortTmp
}

func startLeafInvocation(t *testing.T, dir, home string) *invocation.InvocationState {
	t.Helper()
	return startLeafInvocationWithPWD(t, dir, home)
}

func startLeafInvocationWithPWD(t *testing.T, dir, home string) *invocation.InvocationState {
	t.Helper()
	chdirWithPWD(t, dir)
	fed, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
	if err != nil {
		t.Fatalf("NewFederationState(%s): %v", dir, err)
	}
	for _, lv := range fed.Levels() {
		if lv.IsLeaf() {
			return lv.Invocation()
		}
	}
	t.Fatalf("no leaf level in federation state for %s", dir)
	return nil
}

type mockAlpha struct {
	mu  sync.Mutex
	ops []protocol.Op
}

func (m *mockAlpha) receivedOps() []protocol.Op {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.Op(nil), m.ops...)
}

func startMockAlpha(t *testing.T, sock string, resp protocol.Response) *mockAlpha {
	t.Helper()
	return startMockAlphaHandler(t, sock, func(req protocol.Request) protocol.Response {
		return resp
	})
}

func startMockAlphaState(t *testing.T, sock string, state *protocol.StateInfo) *mockAlpha {
	t.Helper()
	return startMockAlphaHandler(t, sock, func(req protocol.Request) protocol.Response {
		if req.Op == protocol.OpState {
			return protocol.Response{OK: true, State: state}
		}
		return protocol.Response{OK: true}
	})
}

func startMockAlphaHandler(t *testing.T, sock string, handle func(protocol.Request) protocol.Response) *mockAlpha {
	t.Helper()
	ln, err := control.Listen(sock)
	if err != nil {
		t.Fatalf("control.Listen(%s): %v", sock, err)
	}
	m := &mockAlpha{}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req protocol.Request
			if err := protocol.NewDecoder(c).Read(&req); err == nil {
				m.mu.Lock()
				m.ops = append(m.ops, req.Op)
				m.mu.Unlock()
				resp := handle(req)
				_ = protocol.NewEncoder(c).Write(&resp)
			}
			_ = c.Close()
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return m
}
