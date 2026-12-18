package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

func TestRootCommand_stopBrokenAlphasfile(t *testing.T) {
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

func TestRootCommand_stopDeletedAlphasfile(t *testing.T) {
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

func TestRootCommand_stopNotRunningWithBrokenAlphasfile(t *testing.T) {
	cases := map[string]struct {
		manifest        string
		lockfile        string
		extraFiles      map[string]string
		parentExtraFile map[string]string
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
		"corrupt zordon.work": {
			manifest:   "sysenv = []\n",
			extraFiles: map[string]string{"zordon.work": "use { broken {{{"},
		},
		"duplicate ancestor zordon.work": {
			manifest:        "sysenv = []\n",
			extraFiles:      map[string]string{"zordon.work": "use \"./a\"\n"},
			parentExtraFile: map[string]string{"zordon.work": "use \"./proj\"\n"},
		},
		"corrupt Alphasfile fragment": {
			manifest:   "sysenv = []\n",
			extraFiles: map[string]string{"Alphasfile.db": `service "go" "db" { unclosed`},
		},
		"broken local package import": {
			manifest: "sysenv = []\nimport \"./pkg\" {}\n",
			extraFiles: map[string]string{
				filepath.Join("pkg", invocation.AlphasfileName): `package "pkg" { unclosed`,
			},
		},
		"cyclic local package imports": {
			manifest: "sysenv = []\nimport \"./a\" {}\n",
			extraFiles: map[string]string{
				filepath.Join("a", invocation.AlphasfileName): "package \"a\" {\n  import \"../b\" {}\n}\n",
				filepath.Join("b", invocation.AlphasfileName): "package \"b\" {\n  import \"../a\" {}\n}\n",
			},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			parent := t.TempDir()
			root := filepath.Join(parent, "proj")
			mustDir(t, root)
			home := t.TempDir()
			mustWrite(t, filepath.Join(root, invocation.AlphasfileName), c.manifest)
			if c.lockfile != "" {
				mustWrite(t, filepath.Join(root, alphasfile.LockFileName), c.lockfile)
			}
			for rel, body := range c.extraFiles {
				mustWrite(t, filepath.Join(root, rel), body)
			}
			for rel, body := range c.parentExtraFile {
				mustWrite(t, filepath.Join(parent, rel), body)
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

func TestRootCommand_stopBrokenManifestImportsAndLockfile(t *testing.T) {
	cases := map[string]struct {
		manifest        string
		lockfile        string
		modfile         string
		extraFiles      map[string]string
		parentExtraFile map[string]string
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
		"corrupt zordon.work": {
			manifest:   "sysenv = []\n",
			extraFiles: map[string]string{"zordon.work": "use { broken {{{"},
		},
		"duplicate ancestor zordon.work": {
			manifest:        "sysenv = []\n",
			extraFiles:      map[string]string{"zordon.work": "use \"./a\"\n"},
			parentExtraFile: map[string]string{"zordon.work": "use \"./proj\"\n"},
		},
		"corrupt Alphasfile fragment": {
			manifest:   "sysenv = []\n",
			extraFiles: map[string]string{"Alphasfile.db": `service "go" "db" { unclosed`},
		},
		"broken local package import": {
			manifest: "sysenv = []\nimport \"./pkg\" {}\n",
			extraFiles: map[string]string{
				filepath.Join("pkg", invocation.AlphasfileName): `package "pkg" { unclosed`,
			},
		},
		"cyclic local package imports": {
			manifest: "sysenv = []\nimport \"./a\" {}\n",
			extraFiles: map[string]string{
				filepath.Join("a", invocation.AlphasfileName): "package \"a\" {\n  import \"../b\" {}\n}\n",
				filepath.Join("b", invocation.AlphasfileName): "package \"b\" {\n  import \"../a\" {}\n}\n",
			},
		},
		"eval error on unset env": {
			manifest: "sysenv = []\nservice \"go\" \"api\" {\n  vars = { x = os::env(\"ZORDON_STOP_TEST_UNSET_VAR\") }\n}\n",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			parent := t.TempDir()
			root := filepath.Join(parent, "proj")
			mustDir(t, root)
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
			for rel, body := range c.extraFiles {
				mustWrite(t, filepath.Join(root, rel), body)
			}
			for rel, body := range c.parentExtraFile {
				mustWrite(t, filepath.Join(parent, rel), body)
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

func TestRootCommand_stopFromSubdirAndWorkspace(t *testing.T) {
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

func TestRootCommand_stopSymlinkCwdVsRealpath(t *testing.T) {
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

func TestRootCommand_stopLegacySymlinkSocketUpgradePath(t *testing.T) {
	cases := map[string]struct {
		workspace  string
		stopRel    string
		afterStart string // "broken" or "deleted"
		wantWS     string
	}{
		"link root broken Alphasfile": {
			stopRel:    ".",
			afterStart: "broken",
			wantWS:     invocation.MainWorkspace,
		},
		"link root deleted Alphasfile": {
			stopRel:    ".",
			afterStart: "deleted",
			wantWS:     invocation.MainWorkspace,
		},
		"link subdir broken Alphasfile": {
			stopRel:    filepath.Join("sub", "deep"),
			afterStart: "broken",
			wantWS:     invocation.MainWorkspace,
		},
		"link subdir deleted Alphasfile": {
			stopRel:    filepath.Join("sub", "deep"),
			afterStart: "deleted",
			wantWS:     invocation.MainWorkspace,
		},
		"link named workspace broken Alphasfile": {
			workspace:  "feat",
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat"),
			afterStart: "broken",
			wantWS:     "feat",
		},
		"link named workspace deleted Alphasfile": {
			workspace:  "feat",
			stopRel:    filepath.Join(invocation.WorkspacesDirName, "feat"),
			afterStart: "deleted",
			wantWS:     "feat",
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
			mustDir(t, filepath.Join(realRoot, "sub", "deep"))
			afPath := filepath.Join(realRoot, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			if c.workspace != "" {
				ws := invocation.NewProject(realRoot).Workspace(mustWorkspaceName(t, c.workspace))
				if err := ws.Create(); err != nil {
					t.Fatalf("Create workspace: %v", err)
				}
			}

			linkRoot := filepath.Join(base, "link-proj")
			if err := zfs.Symlink(realRoot, linkRoot); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			startDir := linkRoot
			if c.workspace != "" {
				startDir = filepath.Join(linkRoot, invocation.WorkspacesDirName, c.workspace)
			}
			invLink, err := invocation.NewInvocationState(startDir)
			if err != nil {
				t.Fatalf("NewInvocationState(%s): %v", startDir, err)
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
			chdirWithPWD(t, filepath.Join(linkRoot, c.stopRel))

			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop on legacy symlink socket (%s): %v (stderr=%q)", hint, err, stderr)
			}
			ops := alpha.receivedOps()
			if len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("legacy alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
			}
			wantLog := "shutdown requested (workspace=" + c.wantWS + ")"
			if !strings.Contains(stderr, wantLog) {
				t.Errorf("stderr = %q, want %q", stderr, wantLog)
			}
		})
	}
}

func TestRootCommand_stopFederatedLeafOnly(t *testing.T) {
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

func TestRootCommand_stopFederatedExternalSymlinkDeletedLeafLegacySocket(t *testing.T) {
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

func TestRootCommand_stopNoAlphasfileNotRunning(t *testing.T) {
	withShortTmpDir(t)
	dir := t.TempDir()
	home := t.TempDir()
	chdirWithPWD(t, dir)

	_, err := execZordonStop(t, home)
	if !errors.Is(err, invocation.ErrNoAlphasfile) {
		t.Fatalf("zordon stop error = %v, want %v", err, invocation.ErrNoAlphasfile)
	}
}

func TestRootCommand_stopDeletedAlphasfileWorkspaceNotRunningDoesNotStopMain(t *testing.T) {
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

func TestRootCommand_stopFederatedLeafDeletedNotRunningDoesNotStopParent(t *testing.T) {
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

func TestRootCommand_stopAlphaError(t *testing.T) {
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

func TestRootCommand_stopInvalidWorkspace(t *testing.T) {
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

func TestRootCommand_stopCustomHomeAndUnsetHome(t *testing.T) {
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

func TestRootCommand_stopCleanStopsBeforeCleanPhase(t *testing.T) {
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

func TestRunCommandTool_stopBrokenAndDeletedAlphasfile(t *testing.T) {
	cases := map[string]struct {
		running    bool
		alphaErr   string
		afterStart string // "broken", "deleted", "absent"
		wantErr    bool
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
		"no Alphasfile returns IsError": {
			running:    false,
			afterStart: "absent",
			wantErr:    true,
			wantText:   invocation.ErrNoAlphasfile.Error(),
		},
		"alpha busy returns IsError": {
			running:    true,
			alphaErr:   "busy",
			afterStart: "broken",
			wantErr:    true,
			wantText:   "alpha: busy",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := filepath.Join(t.TempDir(), "mcp-home")
			afPath := filepath.Join(root, invocation.AlphasfileName)
			if c.afterStart != "absent" {
				mustWrite(t, afPath, "sysenv = []\n")
			}

			var alpha *mockAlpha
			if c.running {
				inv := startLeafInvocation(t, root, home)
				resp := protocol.Response{OK: true}
				if c.alphaErr != "" {
					resp = protocol.Response{Error: c.alphaErr}
				}
				alpha = startMockAlpha(t, inv.SocketPath(), resp)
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
			if res.IsError != c.wantErr {
				t.Fatalf("runCommandTool(stop) IsError = %v, want %v; text=%q", res.IsError, c.wantErr, text)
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

func TestRunCommandTool_stopNamedWorkspaceAndFederatedLeaf(t *testing.T) {
	t.Run("named workspace stops only workspace", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := filepath.Join(t.TempDir(), "mcp-home")
		afPath := filepath.Join(root, invocation.AlphasfileName)
		mustWrite(t, afPath, "sysenv = []\n")

		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create workspace: %v", err)
		}
		wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")

		mainInv := startLeafInvocation(t, root, home)
		wsInv := startLeafInvocation(t, wsDir, home)
		mainAlpha := startMockAlpha(t, mainInv.SocketPath(), protocol.Response{OK: true})
		wsAlpha := startMockAlpha(t, wsInv.SocketPath(), protocol.Response{OK: true})

		if err := zfs.RemoveIfPresent(afPath); err != nil {
			t.Fatalf("RemoveIfPresent: %v", err)
		}
		chdirWithPWD(t, wsDir)

		res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "stop", nil)
		if err != nil {
			t.Fatalf("runCommandTool(stop) protocol error = %v", err)
		}
		text := mcpResultText(res)
		if res.IsError {
			t.Fatalf("IsError = true, want false; text=%q", text)
		}
		if !strings.Contains(text, "shutdown requested (workspace=feat)") {
			t.Errorf("tool output = %q, want workspace=feat", text)
		}
		if ops := wsAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Errorf("workspace alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
		}
		if ops := mainAlpha.receivedOps(); len(ops) != 0 {
			t.Errorf("main alpha ops = %v, want none", ops)
		}
	})

	t.Run("federated leaf stops only leaf", func(t *testing.T) {
		withShortTmpDir(t)
		bound, err := zfs.EvalExisting(t.TempDir())
		if err != nil {
			t.Fatalf("EvalExisting: %v", err)
		}
		home := filepath.Join(bound, ".zordon")
		parentDir := filepath.Join(bound, "parent")
		leafDir := filepath.Join(parentDir, "leaf")
		mustDir(t, home)
		mustDir(t, leafDir)
		mustWrite(t, filepath.Join(parentDir, invocation.AlphasfileName), "sysenv = []\n")
		leafAF := filepath.Join(leafDir, invocation.AlphasfileName)
		mustWrite(t, leafAF, "sysenv = []\n")

		chdirWithPWD(t, leafDir)
		fed, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
		if err != nil {
			t.Fatalf("NewFederationState: %v", err)
		}
		parentAlpha := startMockAlpha(t, fed.Levels()[0].Invocation().SocketPath(), protocol.Response{OK: true})
		leafAlpha := startMockAlpha(t, fed.Levels()[1].Invocation().SocketPath(), protocol.Response{OK: true})

		mustWrite(t, leafAF, `broken leaf {{{`)
		chdirWithPWD(t, leafDir)

		res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "stop", nil)
		if err != nil {
			t.Fatalf("runCommandTool(stop) protocol error = %v", err)
		}
		text := mcpResultText(res)
		if res.IsError {
			t.Fatalf("IsError = true, want false; text=%q", text)
		}
		if !strings.Contains(text, "shutdown requested (workspace=main)") {
			t.Errorf("tool output = %q, want shutdown requested", text)
		}
		if ops := leafAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Errorf("leaf alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
		}
		if ops := parentAlpha.receivedOps(); len(ops) != 0 {
			t.Errorf("parent alpha ops = %v, want none", ops)
		}
	})
}

func TestRunStatus_symlinkAndLegacySocket(t *testing.T) {
	cases := map[string]struct {
		useLegacy bool
		args      []string
		wantJSON  bool
		wantAgent bool
	}{
		"canonical socket default text": {
			useLegacy: false,
			args:      []string{"status"},
		},
		"legacy socket default text": {
			useLegacy: true,
			args:      []string{"status"},
		},
		"canonical socket --agent": {
			useLegacy: false,
			args:      []string{"--agent", "status"},
			wantAgent: true,
		},
		"legacy socket --agent": {
			useLegacy: true,
			args:      []string{"--agent", "status"},
			wantAgent: true,
		},
		"canonical socket --format=json": {
			useLegacy: false,
			args:      []string{"status", "--format=json"},
			wantJSON:  true,
		},
		"legacy socket --format=json": {
			useLegacy: true,
			args:      []string{"status", "--format=json"},
			wantJSON:  true,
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
			wantHash := invLink.FsHash
			if c.useLegacy {
				sock = invLink.LegacySocketPath()
				wantHash = invLink.LegacyFsHash()
			}
			startMockAlphaState(t, sock, &protocol.StateInfo{
				PID:    4242,
				FsHash: wantHash,
			})

			chdirWithPWD(t, linkRoot)
			var stdout, stderr bytes.Buffer
			cmd, _ := buildRootCommand(commandIO{Stdin: nil, Stdout: &stdout, Stderr: &stderr})
			argv := append([]string{"--home", home}, c.args...)
			if err := cmd.ParseAndRun(t.Context(), argv, ff.WithEnvVarPrefix("ZORDON")); err != nil {
				t.Fatalf("zordon %v (%s): %v (stderr=%q)", c.args, hint, err, stderr.String())
			}
			out := stdout.String()
			switch {
			case c.wantJSON:
				var parsed map[string]any
				if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
					t.Fatalf("status --format=json output is not valid JSON: %v (out=%q)", err, out)
				}
				if got := parsed["state"]; got != "running" {
					t.Errorf("status --format=json state = %v, want running (out=%q)", got, out)
				}
				if got := parsed["workspace"]; got != invocation.MainWorkspace {
					t.Errorf("status --format=json workspace = %v, want %s (out=%q)", got, invocation.MainWorkspace, out)
				}
			case c.wantAgent:
				if !strings.Contains(out, "workspace=main") || !strings.Contains(out, "state=running") {
					t.Errorf("status --agent stdout = %q, want workspace=main and state=running", out)
				}
			default:
				if !strings.Contains(out, "4242") {
					t.Errorf("status stdout = %q, want alpha pid 4242", out)
				}
				if !strings.Contains(out, "["+wantHash+"]") {
					t.Errorf("status stdout = %q, want live FsHash [%s]", out, wantHash)
				}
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

func TestRootCommand_stopCleanDeletedAlphasfile(t *testing.T) {
	t.Run("running alpha stopped before ErrNoAlphasfile", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := t.TempDir()
		afPath := filepath.Join(root, invocation.AlphasfileName)
		mustWrite(t, afPath, "sysenv = []\n")

		inv := startLeafInvocation(t, root, home)
		alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

		if err := zfs.RemoveIfPresent(afPath); err != nil {
			t.Fatalf("RemoveIfPresent: %v", err)
		}
		chdirWithPWD(t, root)

		stderr, err := execZordonStop(t, home, "--clean")
		if !errors.Is(err, invocation.ErrNoAlphasfile) {
			t.Fatalf("zordon stop --clean error = %v, want %v (stderr=%q)", err, invocation.ErrNoAlphasfile, stderr)
		}
		if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Fatalf("alpha ops = %v, want [%s] before clean phase failed", ops, protocol.OpShutdown)
		}
	})

	cases := map[string]struct {
		withMainState bool
	}{
		"not running without workspaces/main": {withMainState: false},
		"not running with workspaces/main":    {withMainState: true},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			if c.withMainState {
				mustDir(t, filepath.Join(root, invocation.WorkspacesDirName, invocation.MainWorkspace))
			}
			chdirWithPWD(t, root)

			stderr, err := execZordonStop(t, home, "--clean")
			if !errors.Is(err, invocation.ErrNoAlphasfile) {
				t.Fatalf("zordon stop --clean (%s) error = %v, want %v (stderr=%q)", hint, err, invocation.ErrNoAlphasfile, stderr)
			}
		})
	}
}

func TestRootCommand_stopStaleSocketFile(t *testing.T) {
	withShortTmpDir(t)
	root := t.TempDir()
	home := t.TempDir()
	afPath := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, afPath, "sysenv = []\n")

	inv := startLeafInvocation(t, root, home)
	createStaleSocket(t, inv.SocketPath())

	mustWrite(t, afPath, `broken {{{`)
	chdirWithPWD(t, root)

	stderr, err := execZordonStop(t, home)
	if err != nil {
		t.Fatalf("zordon stop on stale socket: %v (stderr=%q)", err, stderr)
	}
	if !strings.Contains(stderr, "alpha is not running") {
		t.Errorf("stderr = %q, want %q", stderr, "alpha is not running")
	}
}

func TestRootCommand_staleCanonicalSocketFallsBackToLiveLegacySocket(t *testing.T) {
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

	chdirWithPWD(t, linkRoot)
	kc := zlock.NewGlobalKeychain(home)
	fed, err := NewFederationState(home, kc)
	if err != nil {
		t.Fatalf("NewFederationState: %v", err)
	}
	lvl := fed.Levels()[0]
	lvl.isLeaf = false
	inv := lvl.Invocation()
	legacySock := inv.LegacySocketPath()
	if legacySock == "" {
		t.Fatal("expected non-empty LegacySocketPath")
	}

	createStaleSocket(t, inv.SocketPath())
	cfgHash := lvl.ConfigHash([]byte("null"))
	legacyAlpha := startMockAlphaState(t, legacySock, &protocol.StateInfo{
		PID:     6161,
		FsHash:  inv.LegacyFsHash(),
		CfgHash: cfgHash,
	})

	running, err := workspaceAlphaRunning(inv, zlock.GlobalKeychain{})
	if err != nil || !running {
		t.Fatalf("workspaceAlphaRunning = (%v, %v), want (true, nil)", running, err)
	}

	_, _, old, oldSock, reused, err := resolveLevel(t.Context(), lvl, cfgHash, nil, alphasfile.TestConfig{}, zlock.GlobalKeychain{})
	if err != nil {
		t.Fatalf("resolveLevel: %v", err)
	}
	if !reused || old == nil || old.PID != 6161 || oldSock != legacySock {
		t.Fatalf("resolveLevel = (reused=%v, old=%+v, oldSock=%q), want reused=true PID=6161 oldSock=%q", reused, old, oldSock, legacySock)
	}

	var stdout, stderr bytes.Buffer
	cmd, _ := buildRootCommand(commandIO{Stdin: nil, Stdout: &stdout, Stderr: &stderr})
	if err := cmd.ParseAndRun(t.Context(), []string{"--home", home, "status"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
		t.Fatalf("zordon status: %v (stderr=%q)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "6161") {
		t.Errorf("status stdout = %q, want PID 6161", stdout.String())
	}

	mustWrite(t, afPath, `broken {{{`)
	stopStderr, err := execZordonStop(t, home)
	if err != nil {
		t.Fatalf("zordon stop: %v (stderr=%q)", err, stopStderr)
	}
	ops := legacyAlpha.receivedOps()
	if len(ops) == 0 || ops[len(ops)-1] != protocol.OpShutdown {
		t.Fatalf("legacy alpha ops = %v, want trailing %s", ops, protocol.OpShutdown)
	}
}

func TestRootCommand_stopSocketSecurityAndTimeoutErrors(t *testing.T) {
	t.Run("regular file at alpha.sock fails closed", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		inv := startLeafInvocation(t, root, home)
		if err := zfs.EnsurePrivateDir(filepath.Dir(inv.SocketPath())); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		mustWrite(t, inv.SocketPath(), "not-a-socket")
		chdirWithPWD(t, root)

		stderr, err := execZordonStop(t, home)
		if err == nil {
			t.Fatalf("zordon stop on regular file succeeded, want error (stderr=%q)", stderr)
		}
		if strings.Contains(stderr, "alpha is not running") {
			t.Errorf("stderr = %q, must not report alpha is not running", stderr)
		}
	})

	t.Run("symlink at alpha.sock fails closed", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		inv := startLeafInvocation(t, root, home)
		sockDir := filepath.Dir(inv.SocketPath())
		if err := zfs.EnsurePrivateDir(sockDir); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		target := filepath.Join(sockDir, "other.sock")
		mustWrite(t, target, "target")
		if err := zfs.Symlink(target, inv.SocketPath()); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		chdirWithPWD(t, root)

		stderr, err := execZordonStop(t, home)
		if err == nil {
			t.Fatalf("zordon stop on symlink socket succeeded, want error (stderr=%q)", stderr)
		}
		if strings.Contains(stderr, "alpha is not running") {
			t.Errorf("stderr = %q, must not report alpha is not running", stderr)
		}
	})

	t.Run("wedged alpha past ctx deadline returns timeout error", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		inv := startLeafInvocation(t, root, home)
		startWedgedMockAlpha(t, inv.SocketPath())
		chdirWithPWD(t, root)

		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		stderr, err := execZordonStopWith(ctx, t, []string{"--home", home}, nil)
		if err == nil {
			t.Fatalf("zordon stop on wedged alpha succeeded, want timeout error (stderr=%q)", stderr)
		}
		if control.IsNotRunning(err) {
			t.Fatalf("IsNotRunning(%v) = true, want false for wedged alpha", err)
		}
		netErr, isNetErr := errors.AsType[net.Error](err)
		if !errors.Is(err, context.DeadlineExceeded) && (!isNetErr || !netErr.Timeout()) {
			t.Fatalf("zordon stop on wedged alpha error = %v, want timeout or %v (stderr=%q)", err, context.DeadlineExceeded, stderr)
		}
		if strings.Contains(stderr, "alpha is not running") {
			t.Errorf("stderr = %q, must not report alpha is not running", stderr)
		}
	})
}

func TestRootCommand_stopDeletedAlphasfileBoundaryCases(t *testing.T) {
	t.Run("fail-closed src/workspaces/foo with deleted root Alphasfile does not stop root", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		home := t.TempDir()
		afPath := filepath.Join(root, invocation.AlphasfileName)
		mustWrite(t, afPath, "sysenv = []\n")

		mainInv := startLeafInvocation(t, root, home)
		mainAlpha := startMockAlpha(t, mainInv.SocketPath(), protocol.Response{OK: true})

		if err := zfs.RemoveIfPresent(afPath); err != nil {
			t.Fatalf("RemoveIfPresent: %v", err)
		}
		stopDir := filepath.Join(root, "src", invocation.WorkspacesDirName, "foo")
		mustDir(t, stopDir)
		chdirWithPWD(t, stopDir)

		stderr, err := execZordonStop(t, home)
		if err != nil {
			t.Fatalf("zordon stop: %v (stderr=%q)", err, stderr)
		}
		if !strings.Contains(stderr, "alpha is not running") {
			t.Errorf("stderr = %q, want %q", stderr, "alpha is not running")
		}
		if ops := mainAlpha.receivedOps(); len(ops) != 0 {
			t.Fatalf("root main alpha ops = %v, want none (must halt fail-closed at src/workspaces/foo)", ops)
		}
	})

	t.Run("deleted Alphasfile from sub/deep with workspaces/main present vs absent", func(t *testing.T) {
		cases := map[string]struct {
			withMainDir bool
			running     bool
			wantErr     error
			wantLog     string
		}{
			"workspaces/main present and stopped": {
				withMainDir: true,
				running:     false,
				wantLog:     "alpha is not running",
			},
			"workspaces/main absent and stopped": {
				withMainDir: false,
				running:     false,
				wantErr:     invocation.ErrNoAlphasfile,
			},
			"workspaces/main present and running": {
				withMainDir: true,
				running:     true,
				wantLog:     "shutdown requested (workspace=main)",
			},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				withShortTmpDir(t)
				root := t.TempDir()
				home := t.TempDir()
				afPath := filepath.Join(root, invocation.AlphasfileName)
				mustWrite(t, afPath, "sysenv = []\n")

				var alpha *mockAlpha
				if c.running {
					inv := startLeafInvocation(t, root, home)
					alpha = startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})
				}
				if c.withMainDir {
					mustDir(t, filepath.Join(root, invocation.WorkspacesDirName, invocation.MainWorkspace))
				}
				if err := zfs.RemoveIfPresent(afPath); err != nil {
					t.Fatalf("RemoveIfPresent: %v", err)
				}
				deep := filepath.Join(root, "sub", "deep")
				mustDir(t, deep)
				chdirWithPWD(t, deep)

				stderr, err := execZordonStop(t, home)
				if c.wantErr != nil {
					if !errors.Is(err, c.wantErr) {
						t.Fatalf("zordon stop error = %v, want %v", err, c.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("zordon stop: %v (stderr=%q)", err, stderr)
				}
				if !strings.Contains(stderr, c.wantLog) {
					t.Errorf("stderr = %q, want %q", stderr, c.wantLog)
				}
				if alpha != nil {
					if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
						t.Fatalf("alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
					}
				}
			})
		}
	})

	t.Run("enclosed in valid main Alphasfile, child workspaces/feat explicit markers halt without stopping parent", func(t *testing.T) {
		cases := map[string]struct {
			markerKind string // "alpha.log", "alpha.lock", "sibling-main"
		}{
			"alpha.log marker":        {markerKind: "alpha.log"},
			"alpha.lock marker":       {markerKind: "alpha.lock"},
			"sibling workspaces/main": {markerKind: "sibling-main"},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				withShortTmpDir(t)
				parent := t.TempDir()
				home := t.TempDir()
				mustWrite(t, filepath.Join(parent, invocation.AlphasfileName), "sysenv = []\n")

				parentInv := startLeafInvocation(t, parent, home)
				parentAlpha := startMockAlpha(t, parentInv.SocketPath(), protocol.Response{OK: true})

				child := filepath.Join(parent, "child")
				feat := filepath.Join(child, invocation.WorkspacesDirName, "feat")
				stopDir := filepath.Join(feat, "src", "api")
				mustDir(t, stopDir)

				switch c.markerKind {
				case "alpha.log":
					mustWrite(t, filepath.Join(feat, "alpha.log"), "")
				case "alpha.lock":
					mustWrite(t, filepath.Join(feat, "alpha.lock"), "")
				case "sibling-main":
					mustDir(t, filepath.Join(child, invocation.WorkspacesDirName, invocation.MainWorkspace))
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
					t.Fatalf("parent alpha ops = %v, want none", ops)
				}
			})
		}
	})
}

func TestRootCommand_stopSymlinkPermutations(t *testing.T) {
	t.Run("explicit symlinked TMPDIR, symlinked parent, chained symlinks, and unset PWD", func(t *testing.T) {
		cases := map[string]struct {
			mode       string // "symlink-tmpdir", "symlink-parent", "chained-links", "unset-pwd", "symlink-workspaces"
			afterStart string // "broken", "deleted"
			wantWS     string
		}{
			"symlinked TMPDIR broken": {
				mode:       "symlink-tmpdir",
				afterStart: "broken",
				wantWS:     invocation.MainWorkspace,
			},
			"symlinked TMPDIR deleted": {
				mode:       "symlink-tmpdir",
				afterStart: "deleted",
				wantWS:     invocation.MainWorkspace,
			},
			"symlinked parent dir broken": {
				mode:       "symlink-parent",
				afterStart: "broken",
				wantWS:     invocation.MainWorkspace,
			},
			"symlinked parent dir deleted": {
				mode:       "symlink-parent",
				afterStart: "deleted",
				wantWS:     invocation.MainWorkspace,
			},
			"chained symlinks broken": {
				mode:       "chained-links",
				afterStart: "broken",
				wantWS:     invocation.MainWorkspace,
			},
			"chained symlinks deleted": {
				mode:       "chained-links",
				afterStart: "deleted",
				wantWS:     invocation.MainWorkspace,
			},
			"unset PWD from symlink broken": {
				mode:       "unset-pwd",
				afterStart: "broken",
				wantWS:     invocation.MainWorkspace,
			},
			"unset PWD from symlink deleted": {
				mode:       "unset-pwd",
				afterStart: "deleted",
				wantWS:     invocation.MainWorkspace,
			},
			"symlinked workspaces dir broken": {
				mode:       "symlink-workspaces",
				afterStart: "broken",
				wantWS:     "feat",
			},
			"symlinked workspaces dir deleted": {
				mode:       "symlink-workspaces",
				afterStart: "deleted",
				wantWS:     "feat",
			},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				shortTmp := withShortTmpDir(t)
				if c.mode == "symlink-tmpdir" {
					realTmp := filepath.Join(shortTmp, "r")
					linkTmp := filepath.Join(shortTmp, "l")
					if err := zfs.EnsurePrivateDir(realTmp); err != nil {
						t.Fatalf("EnsurePrivateDir: %v", err)
					}
					if err := zfs.Symlink(realTmp, linkTmp); err != nil {
						t.Fatalf("Symlink(TMPDIR): %v", err)
					}
					t.Setenv("TMPDIR", linkTmp)
				}

				base, err := zfs.EvalExisting(t.TempDir())
				if err != nil {
					t.Fatalf("EvalExisting: %v", err)
				}
				home := filepath.Join(base, "home")
				mustDir(t, home)

				realParent := filepath.Join(base, "real-parent")
				realRoot := filepath.Join(realParent, "proj")
				mustDir(t, realRoot)
				afPath := filepath.Join(realRoot, invocation.AlphasfileName)
				mustWrite(t, afPath, "sysenv = []\n")

				startDir := realRoot
				stopDir := realRoot
				unsetPWD := false

				switch c.mode {
				case "symlink-tmpdir":
					linkRoot := filepath.Join(base, "link-proj")
					if err := zfs.Symlink(realRoot, linkRoot); err != nil {
						t.Fatalf("Symlink: %v", err)
					}
					stopDir = linkRoot
				case "symlink-parent":
					linkParent := filepath.Join(base, "link-parent")
					if err := zfs.Symlink(realParent, linkParent); err != nil {
						t.Fatalf("Symlink: %v", err)
					}
					stopDir = filepath.Join(linkParent, "proj")
				case "chained-links":
					link1 := filepath.Join(base, "link1")
					link2 := filepath.Join(base, "link2")
					if err := zfs.Symlink(realRoot, link1); err != nil {
						t.Fatalf("Symlink(link1): %v", err)
					}
					if err := zfs.Symlink(link1, link2); err != nil {
						t.Fatalf("Symlink(link2): %v", err)
					}
					stopDir = link2
				case "unset-pwd":
					linkRoot := filepath.Join(base, "link-proj")
					if err := zfs.Symlink(realRoot, linkRoot); err != nil {
						t.Fatalf("Symlink: %v", err)
					}
					stopDir = linkRoot
					unsetPWD = true
				case "symlink-workspaces":
					fastDisk := filepath.Join(base, "fast-disk")
					mustDir(t, fastDisk)
					if err := zfs.Symlink(fastDisk, filepath.Join(realRoot, invocation.WorkspacesDirName)); err != nil {
						t.Fatalf("Symlink(workspaces): %v", err)
					}
					wsDir := filepath.Join(realRoot, invocation.WorkspacesDirName, "feat")
					mustDir(t, wsDir)
					mustWrite(t, filepath.Join(wsDir, invocation.WorkspaceMarker), "")
					startDir = wsDir
					stopDir = wsDir
				}

				inv := startLeafInvocationWithPWD(t, startDir, home)
				alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

				switch c.afterStart {
				case "broken":
					mustWrite(t, afPath, `broken {{{`)
				case "deleted":
					if err := zfs.RemoveIfPresent(afPath); err != nil {
						t.Fatalf("RemoveIfPresent: %v", err)
					}
				}

				if unsetPWD {
					t.Chdir(stopDir)
					t.Setenv("PWD", "")
				} else {
					chdirWithPWD(t, stopDir)
				}

				stderr, err := execZordonStop(t, home)
				if err != nil {
					t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
				}
				if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
					t.Fatalf("alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
				}
				wantLog := "shutdown requested (workspace=" + c.wantWS + ")"
				if !strings.Contains(stderr, wantLog) {
					t.Errorf("stderr = %q, want %q", stderr, wantLog)
				}
			})
		}
	})

	t.Run("escaping symlinked workspaces/feat rejected with ErrPathEscape", func(t *testing.T) {
		withShortTmpDir(t)
		root := t.TempDir()
		outside := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		wsDir := filepath.Join(root, invocation.WorkspacesDirName)
		mustDir(t, wsDir)
		evil := filepath.Join(wsDir, "feat")
		if err := zfs.Symlink(outside, evil); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		chdirWithPWD(t, evil)

		_, err := execZordonStop(t, home)
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("zordon stop in escaping workspaces/feat error = %v, want %v", err, zfs.ErrPathEscape)
		}
	})
}

func TestRootCommand_stopAgentAndHumanFormatting(t *testing.T) {
	cases := map[string]struct {
		agent        bool
		running      bool
		alphaErr     string
		wantErrText  string
		wantContains string
		wantPrefix   string
	}{
		"human running": {
			agent:        false,
			running:      true,
			wantContains: "[INFO ] - shutdown requested (workspace=main)",
			wantPrefix:   "[",
		},
		"agent running": {
			agent:        true,
			running:      true,
			wantContains: " alpha INFO shutdown requested (workspace=main)",
		},
		"human not running": {
			agent:        false,
			running:      false,
			wantContains: "[INFO ] - alpha is not running",
			wantPrefix:   "[",
		},
		"agent not running": {
			agent:        true,
			running:      false,
			wantContains: " zordon INFO alpha is not running",
		},
		"human alpha error": {
			agent:       false,
			running:     true,
			alphaErr:    "busy",
			wantErrText: "alpha: busy",
		},
		"agent alpha error": {
			agent:       true,
			running:     true,
			alphaErr:    "busy",
			wantErrText: "alpha: busy",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			withShortTmpDir(t)
			root := t.TempDir()
			home := t.TempDir()
			afPath := filepath.Join(root, invocation.AlphasfileName)
			mustWrite(t, afPath, "sysenv = []\n")

			if c.running {
				inv := startLeafInvocation(t, root, home)
				resp := protocol.Response{OK: true}
				if c.alphaErr != "" {
					resp = protocol.Response{Error: c.alphaErr}
				}
				startMockAlpha(t, inv.SocketPath(), resp)
			}
			mustWrite(t, afPath, `broken {{{`)
			chdirWithPWD(t, root)

			rootArgs := []string{"--home", home}
			if c.agent {
				rootArgs = append(rootArgs, "--agent")
			}
			stderr, err := execZordonStopWith(t.Context(), t, rootArgs, nil)
			if c.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErrText) {
					t.Fatalf("error = %v, want substring %q", err, c.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if !strings.Contains(stderr, c.wantContains) {
				t.Errorf("stderr = %q, want substring %q", stderr, c.wantContains)
			}
			if c.wantPrefix != "" && !strings.HasPrefix(stderr, c.wantPrefix) {
				t.Errorf("stderr = %q, want prefix %q", stderr, c.wantPrefix)
			}
			if c.agent && strings.HasPrefix(stderr, "[") {
				t.Errorf("agent stderr = %q, must not start with human timestamp bracket", stderr)
			}
		})
	}
}

func TestRootCommand_stopUnusualAlphasfileEntries(t *testing.T) {
	cases := map[string]struct {
		entryKind string // "dir", "empty", "dangling-symlink", "valid-symlink"
	}{
		"directory named Alphasfile": {entryKind: "dir"},
		"empty 0-byte Alphasfile":    {entryKind: "empty"},
		"dangling symlink":           {entryKind: "dangling-symlink"},
		"valid symlink to broken":    {entryKind: "valid-symlink"},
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

			if err := zfs.RemoveIfPresent(afPath); err != nil {
				t.Fatalf("RemoveIfPresent: %v", err)
			}
			switch c.entryKind {
			case "dir":
				mustDir(t, afPath)
			case "empty":
				mustWrite(t, afPath, "")
			case "dangling-symlink":
				if err := zfs.Symlink(filepath.Join(root, "does-not-exist"), afPath); err != nil {
					t.Fatalf("Symlink(dangling): %v", err)
				}
			case "valid-symlink":
				target := filepath.Join(root, "Alphasfile.broken")
				mustWrite(t, target, `service "go" "api" { broken`)
				if err := zfs.Symlink(target, afPath); err != nil {
					t.Fatalf("Symlink(valid): %v", err)
				}
			}

			chdirWithPWD(t, root)
			stderr, err := execZordonStop(t, home)
			if err != nil {
				t.Fatalf("zordon stop (%s): %v (stderr=%q)", hint, err, stderr)
			}
			if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
				t.Fatalf("alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
			}
			if !strings.Contains(stderr, "shutdown requested (workspace=main)") {
				t.Errorf("stderr = %q, want shutdown requested (workspace=main)", stderr)
			}
		})
	}
}

func TestReconcileAlpha_shutsDownLegacySocketAndWaitsBothSockets(t *testing.T) {
	t.Run("sends OpShutdown to legacy socket and waits for both sockets", func(t *testing.T) {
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
		lvl := fed.Levels()[0]
		inv := lvl.Invocation()
		legacySock := inv.LegacySocketPath()
		if legacySock == "" {
			t.Fatal("expected non-empty LegacySocketPath")
		}

		legacyAlpha := startShutdownClosingMockAlpha(t, legacySock)
		canonicalAlpha := startClosableMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})
		go func() {
			time.Sleep(80 * time.Millisecond)
			canonicalAlpha.close()
		}()

		var logBuf bytes.Buffer
		cfg := startConfig{
			alphaBin:   filepath.Join(base, "nonexistent-alpha-bin"),
			zordonHome: home,
			kc:         kc,
			timeout:    2 * time.Second,
		}
		_, err = reconcileAlpha(t.Context(), lvl, &alphasfile.Alphasfile{}, nil, &protocol.StateInfo{PID: 999999}, legacySock, nil, nil, cfg, zlog.New(&logBuf, false))
		if err == nil {
			t.Fatal("reconcileAlpha succeeded with nonexistent alpha binary, want spawn error")
		}
		if strings.Contains(err.Error(), "waiting for old alpha to exit") {
			t.Fatalf("reconcileAlpha failed during waitAlphaGone: %v", err)
		}
		if ops := legacyAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Fatalf("legacy alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
		}
		if ops := canonicalAlpha.receivedOps(); len(ops) != 0 {
			t.Fatalf("canonical alpha ops = %v, want none (OpShutdown must go to oldSock)", ops)
		}
	})

	t.Run("waits on canonical socket after legacy closes", func(t *testing.T) {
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
		lvl := fed.Levels()[0]
		inv := lvl.Invocation()
		legacySock := inv.LegacySocketPath()

		legacyAlpha := startShutdownClosingMockAlpha(t, legacySock)
		startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

		var logBuf bytes.Buffer
		cfg := startConfig{
			alphaBin:   filepath.Join(base, "nonexistent-alpha-bin"),
			zordonHome: home,
			kc:         kc,
			timeout:    200 * time.Millisecond,
		}
		_, err = reconcileAlpha(t.Context(), lvl, &alphasfile.Alphasfile{}, nil, &protocol.StateInfo{PID: 999999}, legacySock, nil, nil, cfg, zlog.New(&logBuf, false))
		if err == nil || !strings.Contains(err.Error(), "waiting for old alpha to exit") {
			t.Fatalf("reconcileAlpha error = %v, want waiting for old alpha to exit", err)
		}
		if ops := legacyAlpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Fatalf("legacy alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
		}
	})
}

func TestReconcileAlpha_crossPathLockedAlphaActionableError(t *testing.T) {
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

	chdirWithPWD(t, realRoot)
	kc := zlock.NewGlobalKeychain(home)
	fed, err := NewFederationState(home, kc)
	if err != nil {
		t.Fatalf("NewFederationState: %v", err)
	}
	lvl := fed.Levels()[0]

	unlockAlpha, err := lvl.Keychain().LockAlpha(t.Context())
	if err != nil {
		t.Fatalf("LockAlpha: %v", err)
	}
	defer unlockAlpha()

	var logBuf bytes.Buffer
	cfg := startConfig{
		alphaBin:   filepath.Join(base, "nonexistent-alpha-bin"),
		zordonHome: home,
		kc:         kc,
		timeout:    15 * time.Second,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = reconcileAlpha(ctx, lvl, &alphasfile.Alphasfile{}, nil, nil, "", nil, nil, cfg, zlog.New(&logBuf, false))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("reconcileAlpha with locked alpha.lock and old==nil succeeded, want actionable lock error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("reconcileAlpha took %v, want return near 150ms context deadline", elapsed)
	}
	wantPID := fmt.Sprintf("alpha lock is held by pid=%d", syscall.Getpid())
	if !strings.Contains(err.Error(), wantPID) {
		t.Errorf("error = %q, want substring %q", err.Error(), wantPID)
	}
	if !strings.Contains(err.Error(), "different symlink path") {
		t.Errorf("error = %q, want actionable symlink-path hint", err.Error())
	}
}

func TestWaitUnreachableAlphaLock_waitsForDrainingAlphaRelease(t *testing.T) {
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

	chdirWithPWD(t, realRoot)
	kc := zlock.NewGlobalKeychain(home)
	fed, err := NewFederationState(home, kc)
	if err != nil {
		t.Fatalf("NewFederationState: %v", err)
	}
	lvl := fed.Levels()[0]

	unlockAlpha, err := lvl.Keychain().LockAlpha(t.Context())
	if err != nil {
		t.Fatalf("LockAlpha: %v", err)
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(unlockAlpha) }
	t.Cleanup(release)

	released := make(chan struct{})
	go func() {
		time.Sleep(150 * time.Millisecond)
		release()
		close(released)
	}()

	var logBuf bytes.Buffer
	start := time.Now()
	if err := waitUnreachableAlphaLock(t.Context(), lvl, lvl.Invocation().SocketPath(), 3*time.Second, zlog.New(&logBuf, false)); err != nil {
		t.Fatalf("waitUnreachableAlphaLock returned error while draining alpha released lock: %v", err)
	}
	<-released
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("waitUnreachableAlphaLock returned after %v, expected to wait for lock release", elapsed)
	}
}

func TestRunClean_legacySymlinkSocket(t *testing.T) {
	t.Run("waitStopped=false refuses running legacy alpha", func(t *testing.T) {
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
		startMockAlphaState(t, invLink.LegacySocketPath(), &protocol.StateInfo{PID: 4321})

		chdirWithPWD(t, linkRoot)
		var logBuf bytes.Buffer
		err = runClean(t.Context(), zlog.New(&logBuf, false), filepath.Join(base, "nonexistent-alpha-bin"), "", 2*time.Second, false, false, false, home, zlock.NewGlobalKeychain(home), "", 0, alphasfile.TestConfig{})
		if err == nil || !strings.Contains(err.Error(), "alpha is running (pid=4321)") {
			t.Fatalf("runClean(waitStopped=false) error = %v, want alpha is running (pid=4321)", err)
		}
	})

	t.Run("waitStopped=true waits on legacy and canonical sockets then enters cleanLeaf", func(t *testing.T) {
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
		legacyAlpha := startClosableMockAlphaState(t, invLink.LegacySocketPath(), &protocol.StateInfo{PID: 999999})
		go func() {
			time.Sleep(80 * time.Millisecond)
			legacyAlpha.close()
		}()

		chdirWithPWD(t, linkRoot)
		var logBuf bytes.Buffer
		err = runClean(t.Context(), zlog.New(&logBuf, false), filepath.Join(base, "nonexistent-alpha-bin"), "", 2*time.Second, false, false, true, home, zlock.NewGlobalKeychain(home), "", 0, alphasfile.TestConfig{})
		if err == nil {
			t.Fatal("runClean with nonexistent alpha binary succeeded, want spawn error")
		}
		if strings.Contains(err.Error(), "waiting for alpha to stop before clean") {
			t.Fatalf("runClean failed during waitAlphaGone: %v", err)
		}
	})

	t.Run("waitStopped=true waits on canonical socket after legacy closes", func(t *testing.T) {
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
		legacyAlpha := startClosableMockAlphaState(t, invLink.LegacySocketPath(), &protocol.StateInfo{PID: 999999})
		var canonicalStarted sync.Once
		go func() {
			time.Sleep(60 * time.Millisecond)
			canonicalStarted.Do(func() {
				startMockAlpha(t, invLink.SocketPath(), protocol.Response{OK: true})
			})
			legacyAlpha.close()
		}()

		chdirWithPWD(t, linkRoot)
		var logBuf bytes.Buffer
		err = runClean(t.Context(), zlog.New(&logBuf, false), filepath.Join(base, "nonexistent-alpha-bin"), "", 250*time.Millisecond, false, false, true, home, zlock.NewGlobalKeychain(home), "", 0, alphasfile.TestConfig{})
		if err == nil || !strings.Contains(err.Error(), "waiting for alpha to stop before clean") {
			t.Fatalf("runClean error = %v, want waiting for alpha to stop before clean", err)
		}
	})
}

func TestRunClean_crossPathLockedAlphaActionableError(t *testing.T) {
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

	chdirWithPWD(t, realRoot)
	kc := zlock.NewGlobalKeychain(home)
	fed, err := NewFederationState(home, kc)
	if err != nil {
		t.Fatalf("NewFederationState: %v", err)
	}
	unlockAlpha, err := fed.Levels()[0].Keychain().LockAlpha(t.Context())
	if err != nil {
		t.Fatalf("LockAlpha: %v", err)
	}
	defer unlockAlpha()

	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()

	var logBuf bytes.Buffer
	start := time.Now()
	err = runClean(ctx, zlog.New(&logBuf, false), filepath.Join(base, "nonexistent-alpha-bin"), "", 15*time.Second, false, false, false, home, kc, "", 0, alphasfile.TestConfig{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("runClean with locked alpha.lock and old==nil succeeded, want actionable lock error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("runClean took %v, want return near 250ms context deadline", elapsed)
	}
	wantPID := fmt.Sprintf("alpha lock is held by pid=%d", syscall.Getpid())
	if !strings.Contains(err.Error(), wantPID) {
		t.Errorf("error = %q, want substring %q", err.Error(), wantPID)
	}
	if !strings.Contains(err.Error(), "different symlink path") {
		t.Errorf("error = %q, want actionable symlink-path hint", err.Error())
	}
}

func TestRegisterProvisionTools_legacySocketAndLiveMigration(t *testing.T) {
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
	legacySock := invLink.LegacySocketPath()
	canonicalSock := invLink.SocketPath()
	if legacySock == "" {
		t.Fatal("expected non-empty LegacySocketPath")
	}

	provState := &protocol.StateInfo{
		PID: 7001,
		Services: []*alphasfile.Service{
			{
				Toolchain: "go",
				Runtime: &alphasfile.RuntimeConfig{
					Name: "api",
					Provision: []*alphasfile.ProvisionStep{
						{Name: "seed", Cmd: "echo seed"},
					},
				},
			},
		},
	}

	legacyAlpha := startProvisionMockAlpha(t, legacySock, provState, "from-legacy")

	chdirWithPWD(t, linkRoot)
	srv := mcp.NewServer(&mcp.Implementation{Name: "zordon-test", Version: "test"}, nil)
	var logBuf bytes.Buffer
	registerProvisionTools(t.Context(), srv, zlog.New(&logBuf, false), home, zlock.NewGlobalKeychain(home), alphasfile.TestConfig{})

	ct, st := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	clientSession, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })

	const toolName = "provision__go_api__seed"

	// 1. Only legacy alpha running -> falls back to legacy socket.
	res, err := clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: toolName})
	if err != nil {
		t.Fatalf("CallTool(legacy): %v", err)
	}
	if res.IsError || !strings.Contains(mcpResultText(res), "from-legacy") {
		t.Fatalf("CallTool(legacy) = (IsError=%v, text=%q), want from-legacy", res.IsError, mcpResultText(res))
	}

	// 2. Canonical alpha starts alongside legacy -> dials canonical first without restarting MCP.
	canonicalAlpha := startProvisionMockAlpha(t, canonicalSock, provState, "from-canonical")
	res, err = clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: toolName})
	if err != nil {
		t.Fatalf("CallTool(both running): %v", err)
	}
	if res.IsError || !strings.Contains(mcpResultText(res), "from-canonical") {
		t.Fatalf("CallTool(both running) = (IsError=%v, text=%q), want from-canonical", res.IsError, mcpResultText(res))
	}

	// 3. Legacy alpha shuts down -> live migration complete, still reaches canonical without restarting MCP.
	legacyAlpha.close()
	res, err = clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: toolName})
	if err != nil {
		t.Fatalf("CallTool(post-migration): %v", err)
	}
	if res.IsError || !strings.Contains(mcpResultText(res), "from-canonical") {
		t.Fatalf("CallTool(post-migration) = (IsError=%v, text=%q), want from-canonical", res.IsError, mcpResultText(res))
	}

	// 4. Canonical alpha shuts down too -> IsError with actionable not-running message.
	canonicalAlpha.close()
	res, err = clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: toolName})
	if err != nil {
		t.Fatalf("CallTool(both stopped): %v", err)
	}
	if !res.IsError || !strings.Contains(mcpResultText(res), "alpha is not running for this provision") {
		t.Fatalf("CallTool(both stopped) = (IsError=%v, text=%q), want IsError not-running", res.IsError, mcpResultText(res))
	}

	// 5. Security/non-IsNotRunning dial error on canonical socket fails closed immediately.
	if err := zfs.EnsurePrivateDir(filepath.Dir(canonicalSock)); err != nil {
		t.Fatalf("EnsurePrivateDir: %v", err)
	}
	mustWrite(t, canonicalSock, "not-a-socket")
	errRes := invokeProvisionTool(t.Context(), invLink.SocketPaths(), "service.go.api.runtime.provision.seed", nil, nil)
	if !errRes.IsError || !strings.Contains(mcpResultText(errRes), "dial alpha:") {
		t.Fatalf("invokeProvisionTool(regular file) = (IsError=%v, text=%q), want IsError dial alpha:", errRes.IsError, mcpResultText(errRes))
	}
}

func TestIsDeletedInstanceBoundary_artifactsAndCaseVariantWorkspaces(t *testing.T) {
	t.Run("alpha artifacts require regular files", func(t *testing.T) {
		targetFile := filepath.Join(t.TempDir(), "real.log")
		mustWrite(t, targetFile, "")
		targetDir := filepath.Join(t.TempDir(), "real-dir")
		mustDir(t, targetDir)
		targetFIFO := filepath.Join(t.TempDir(), "real.fifo")
		if err := syscall.Mkfifo(targetFIFO, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		makeWS := func(name string) string {
			ws := filepath.Join(t.TempDir(), invocation.WorkspacesDirName, name)
			mustDir(t, ws)
			return ws
		}

		regularLog := makeWS("regular_log")
		mustWrite(t, filepath.Join(regularLog, "alpha.log"), "")

		regularLock := makeWS("regular_lock")
		mustWrite(t, filepath.Join(regularLock, "alpha.lock"), "")

		symlinkLog := makeWS("symlink_log")
		if err := zfs.Symlink(targetFile, filepath.Join(symlinkLog, "alpha.log")); err != nil {
			t.Fatal(err)
		}

		dirLog := makeWS("dir_log")
		mustDir(t, filepath.Join(dirLog, "alpha.log"))

		symlinkDirLock := makeWS("symlink_dir_lock")
		if err := zfs.Symlink(targetDir, filepath.Join(symlinkDirLock, "alpha.lock")); err != nil {
			t.Fatal(err)
		}

		brokenLock := makeWS("broken_lock")
		if err := zfs.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(brokenLock, "alpha.lock")); err != nil {
			t.Fatal(err)
		}

		fifoLog := makeWS("fifo_log")
		if err := syscall.Mkfifo(filepath.Join(fifoLog, "alpha.log"), 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		symlinkFIFOLock := makeWS("symlink_fifo_lock")
		if err := zfs.Symlink(targetFIFO, filepath.Join(symlinkFIFOLock, "alpha.lock")); err != nil {
			t.Fatal(err)
		}

		cases := map[string]struct {
			dir  string
			want bool
		}{
			"regular alpha.log":         {dir: regularLog, want: true},
			"regular alpha.lock":        {dir: regularLock, want: true},
			"symlink to regular file":   {dir: symlinkLog, want: true},
			"directory alpha.log":       {dir: dirLog, want: false},
			"symlink to dir alpha.lock": {dir: symlinkDirLock, want: false},
			"broken symlink":            {dir: brokenLock, want: false},
			"FIFO alpha.log":            {dir: fifoLog, want: false},
			"symlink to FIFO":           {dir: symlinkFIFOLock, want: false},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				if got := hasAlphaArtifacts(c.dir); got != c.want {
					t.Errorf("hasAlphaArtifacts(%q) = %v, want %v", c.dir, got, c.want)
				}
				if got := isDeletedInstanceBoundary(c.dir, true); got != c.want {
					t.Errorf("isDeletedInstanceBoundary(%q, true) = %v, want %v", c.dir, got, c.want)
				}
			})
		}
	})

	t.Run("case-variant WORKSPACES dir respects filesystem aliasing", func(t *testing.T) {
		root := t.TempDir()
		mustDir(t, filepath.Join(root, invocation.WorkspacesDirName, invocation.MainWorkspace))

		fiLower, err := zfs.Stat(filepath.Join(root, invocation.WorkspacesDirName))
		if err != nil {
			t.Fatal(err)
		}
		fiUpper, errUpper := zfs.Stat(filepath.Join(root, "WORKSPACES"))
		caseInsensitive := errUpper == nil && zfs.SameFile(fiLower, fiUpper)

		variantFeat := filepath.Join(root, "WORKSPACES", "feat")
		mustDir(t, variantFeat)

		if caseInsensitive {
			if !isDeletedInstanceBoundary(variantFeat, true) {
				t.Errorf("isDeletedInstanceBoundary(%q, true) = false on case-insensitive FS, want true", variantFeat)
			}
			return
		}

		// On a case-sensitive FS, unrelated WORKSPACES/feat must NOT halt
		// `zordon stop` from reaching <root>'s running main alpha.
		if isDeletedInstanceBoundary(variantFeat, true) {
			t.Errorf("isDeletedInstanceBoundary(%q, true) = true for unrelated WORKSPACES dir, want false", variantFeat)
		}

		withShortTmpDir(t)
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		inv := startLeafInvocation(t, root, home)
		alpha := startMockAlpha(t, inv.SocketPath(), protocol.Response{OK: true})

		chdirWithPWD(t, variantFeat)
		stderr, err := execZordonStop(t, home)
		if err != nil {
			t.Fatalf("zordon stop from unrelated WORKSPACES/feat: %v (stderr=%q)", err, stderr)
		}
		if ops := alpha.receivedOps(); len(ops) != 1 || ops[0] != protocol.OpShutdown {
			t.Fatalf("alpha ops = %v, want [%s]", ops, protocol.OpShutdown)
		}

		// A symlink WORKSPACES -> workspaces on a case-sensitive FS DOES alias workspaces.
		aliasRoot := t.TempDir()
		mustDir(t, filepath.Join(aliasRoot, invocation.WorkspacesDirName, invocation.MainWorkspace))
		if err := zfs.Symlink(invocation.WorkspacesDirName, filepath.Join(aliasRoot, "WORKSPACES")); err != nil {
			t.Fatal(err)
		}
		aliasFeat := filepath.Join(aliasRoot, "WORKSPACES", "feat")
		mustDir(t, aliasFeat)
		if !isDeletedInstanceBoundary(aliasFeat, true) {
			t.Errorf("isDeletedInstanceBoundary(%q, true) = false for symlinked WORKSPACES, want true", aliasFeat)
		}
	})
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
	var rootArgs []string
	if home != "" {
		rootArgs = append(rootArgs, "--home", home)
	}
	return execZordonStopWith(t.Context(), t, rootArgs, extraArgs)
}

func execZordonStopWith(ctx context.Context, t *testing.T, rootArgs, stopArgs []string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd, _ := buildRootCommand(commandIO{Stdin: nil, Stdout: &stdout, Stderr: &stderr})
	args := make([]string, 0, len(rootArgs)+1+len(stopArgs))
	args = append(args, rootArgs...)
	args = append(args, "stop")
	args = append(args, stopArgs...)
	err := cmd.ParseAndRun(ctx, args, ff.WithEnvVarPrefix("ZORDON"))
	if stdout.Len() != 0 {
		t.Errorf("zordon stop wrote unexpected stdout: %q", stdout.String())
	}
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

type closableMockAlpha struct {
	*mockAlpha
	closeOnce sync.Once
	closeFn   func()
}

func (c *closableMockAlpha) close() {
	c.closeOnce.Do(c.closeFn)
}

func startClosableMockAlpha(t *testing.T, sock string, resp protocol.Response) *closableMockAlpha {
	t.Helper()
	return startClosableMockAlphaHandler(t, sock, func(protocol.Request) protocol.Response {
		return resp
	})
}

func startClosableMockAlphaState(t *testing.T, sock string, state *protocol.StateInfo) *closableMockAlpha {
	t.Helper()
	return startClosableMockAlphaHandler(t, sock, func(req protocol.Request) protocol.Response {
		if req.Op == protocol.OpState {
			return protocol.Response{OK: true, State: state}
		}
		return protocol.Response{OK: true}
	})
}

func startShutdownClosingMockAlpha(t *testing.T, sock string) *closableMockAlpha {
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
				resp := protocol.Response{OK: true}
				_ = protocol.NewEncoder(c).Write(&resp)
				_ = c.Close()
				if req.Op == protocol.OpShutdown {
					_ = ln.Close()
					return
				}
				continue
			}
			_ = c.Close()
		}
	})
	cm := &closableMockAlpha{
		mockAlpha: m,
		closeFn: func() {
			_ = ln.Close()
			wg.Wait()
		},
	}
	t.Cleanup(cm.close)
	return cm
}

func startClosableMockAlphaHandler(t *testing.T, sock string, handle func(protocol.Request) protocol.Response) *closableMockAlpha {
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
	cm := &closableMockAlpha{
		mockAlpha: m,
		closeFn: func() {
			_ = ln.Close()
			wg.Wait()
		},
	}
	t.Cleanup(cm.close)
	return cm
}

func startProvisionMockAlpha(t *testing.T, sock string, state *protocol.StateInfo, invokeLine string) *closableMockAlpha {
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
				enc := protocol.NewEncoder(c)
				switch req.Op {
				case protocol.OpState:
					_ = enc.Write(&protocol.Response{OK: true, State: state})
				case protocol.OpInvoke:
					_ = enc.Write(&protocol.Event{Kind: protocol.EventLog, Stream: "stdout", Line: invokeLine})
					_ = enc.Write(&protocol.Event{Kind: protocol.EventDone})
				default:
					_ = enc.Write(&protocol.Response{OK: true})
				}
			}
			_ = c.Close()
		}
	})
	cm := &closableMockAlpha{
		mockAlpha: m,
		closeFn: func() {
			_ = ln.Close()
			wg.Wait()
		},
	}
	t.Cleanup(cm.close)
	return cm
}

func startWedgedMockAlpha(t *testing.T, sock string) {
	t.Helper()
	ln, err := control.Listen(sock)
	if err != nil {
		t.Fatalf("control.Listen(%s): %v", sock, err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				<-done
				_ = c.Close()
			})
		}
	})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		wg.Wait()
	})
}

func createStaleSocket(t *testing.T, sock string) {
	t.Helper()
	ln, err := control.Listen(sock)
	if err != nil {
		t.Fatalf("control.Listen(%s): %v", sock, err)
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		t.Fatalf("listener type = %T, want *net.UnixListener", ln)
	}
	uln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatalf("Close(%s): %v", sock, err)
	}
}
