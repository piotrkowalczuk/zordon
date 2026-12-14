package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/ztest"
)

// canReuse encodes the multi-agent invariant: a `zordon start` in a leaf dir
// must never restart a healthy, unchanged parent (shared infra other agents
// depend on), but always (re)starts the leaf itself.
func TestCanReuse(t *testing.T) {
	const hash = "cfg-abc"
	running := &protocol.StateInfo{CfgHash: hash}
	drifted := &protocol.StateInfo{CfgHash: "cfg-xyz"}

	cases := map[string]struct {
		isLeaf bool
		old    *protocol.StateInfo
		cfg    string
		want   bool
	}{
		"parent running, hash matches": {isLeaf: false, old: running, cfg: hash, want: true},
		"parent running, drifted":      {isLeaf: false, old: drifted, cfg: hash, want: false},
		"parent not running":           {isLeaf: false, old: nil, cfg: hash, want: false},
		"leaf running, hash matches":   {isLeaf: true, old: running, cfg: hash, want: false},
		"leaf running, drifted":        {isLeaf: true, old: drifted, cfg: hash, want: false},
		"leaf not running":             {isLeaf: true, old: nil, cfg: hash, want: false},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := canReuse(c.isLeaf, c.old, c.cfg); got != c.want {
				t.Errorf("canReuse(isLeaf=%v, old=%v, cfg=%q) = %v, want %v",
					c.isLeaf, c.old, c.cfg, got, c.want)
			}
		})
	}
}

func TestNewFederationState_rejectsInvalidWorkspace(t *testing.T) {
	t.Run("valid named workspace succeeds", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		t.Chdir(ws.Dir())

		fed, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
		if err != nil {
			t.Fatalf("NewFederationState(valid): %v", err)
		}
		if len(fed.Levels()) != 1 || fed.Levels()[0].Invocation().Workspace != "feature" {
			t.Fatalf("levels = %+v, want single feature level", fed.Levels())
		}
	})

	dirCases := map[string]struct {
		dirName string
		wantIs  error
	}{
		"workspaces/main":    {dirName: "main", wantIs: invocation.ErrMainWorkspace},
		"workspaces/MAIN":    {dirName: "MAIN"},
		"workspaces/.hidden": {dirName: ".hidden"},
	}
	for hint, c := range dirCases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
			dir := filepath.Join(root, invocation.WorkspacesDirName, c.dirName)
			mustDir(t, dir)
			t.Chdir(dir)

			_, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
			if err == nil {
				t.Fatalf("NewFederationState in %s succeeded, want error", dir)
			}
			if c.wantIs != nil && !errors.Is(err, c.wantIs) {
				t.Errorf("NewFederationState error = %v, want %v", err, c.wantIs)
			}
		})
	}

	t.Run("escaping symlink workspace", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		home := t.TempDir()
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		wsRoot := filepath.Join(root, invocation.WorkspacesDirName)
		mustDir(t, wsRoot)
		link := filepath.Join(wsRoot, "evil")
		if err := zfs.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		t.Chdir(link)

		_, err := NewFederationState(home, zlock.NewGlobalKeychain(home))
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("NewFederationState(symlink escape) = %v, want %v", err, zfs.ErrPathEscape)
		}
	})
}

func TestChainLevel_ConfigHash_excludesWorkspaceOnlyPin(t *testing.T) {
	tmp := t.TempDir()
	stackUpstream := filepath.Join(tmp, "stack-repo")
	fragUpstream := filepath.Join(tmp, "frag-repo")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(stackUpstream, "mod", invocation.AlphasfileName), `
package "mod" {
  component "c" {
    service "go" "svc" {
      package = "example.com/svc@v0.0.0"
    }
  }
}
`)
	gitRun(t, stackUpstream, "init", "-q", "-b", "main")
	gitRun(t, stackUpstream, "add", "-A")
	gitRun(t, stackUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "stack v1")
	stackSHA1 := strings.TrimSpace(gitOutput(t, stackUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(stackUpstream, "mod", invocation.AlphasfileName), `
package "mod" {
  component "c" {
    service "go" "svc" {
      package = "example.com/svc@v0.0.1"
    }
  }
}
`)
	gitRun(t, stackUpstream, "add", "-A")
	gitRun(t, stackUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "stack v2")
	stackSHA2 := strings.TrimSpace(gitOutput(t, stackUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(fragUpstream, "f", invocation.AlphasfileName), `
workspace "f" {
  file "doc" {
    path = "DOC.md"
    create { body = "v1\n" }
  }
}
`)
	gitRun(t, fragUpstream, "init", "-q", "-b", "main")
	gitRun(t, fragUpstream, "add", "-A")
	gitRun(t, fragUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "frag v1")
	fragSHA1 := strings.TrimSpace(gitOutput(t, fragUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(fragUpstream, "f", invocation.AlphasfileName), `
workspace "f" {
  file "doc" {
    path = "DOC.md"
    create { body = "v2\n" }
  }
}
`)
	gitRun(t, fragUpstream, "add", "-A")
	gitRun(t, fragUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "frag v2")
	fragSHA2 := strings.TrimSpace(gitOutput(t, fragUpstream, "rev-parse", "HEAD"))

	const stackRepo = "github.com/acme/hash-stack"
	const fragRepo = "github.com/acme/hash-frag"
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+stackUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+stackRepo+".git")
	t.Setenv("GIT_CONFIG_KEY_1", "url.file://"+fragUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", "https://"+fragRepo+".git")

	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "`+stackRepo+`" { ref = "main" }
require "`+fragRepo+`" { ref = "main" }

import "`+stackRepo+`/mod" {}

workspace {
  import "`+fragRepo+`/f" {}
}
`)
	lockPath := filepath.Join(proj, alphasfile.LockFileName)
	writeLock := func(stackSHA, fragSHA, srcSHA string) {
		mustWrite(t, lockPath, `
repo "`+stackRepo+`" {
  ref    = "main"
  commit = "`+stackSHA+`"
}

repo "`+fragRepo+`" {
  ref    = "main"
  commit = "`+fragSHA+`"
}

source "github.com/acme/svc-src" {
  ref    = "main"
  commit = "`+srcSHA+`"
}
`)
	}

	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)
	computeHash := func() string {
		t.Helper()
		fed, err := NewFederationStateWithOptions(home, kc, true)
		if err != nil {
			t.Fatalf("NewFederationStateWithOptions: %v", err)
		}
		return fed.Levels()[0].ConfigHash(nil)
	}

	writeLock(stackSHA1, fragSHA1, "1111111111111111111111111111111111111111")
	hBase := computeHash()

	// Advancing ONLY the workspace-only repo pin must keep ConfigHash identical.
	writeLock(stackSHA1, fragSHA2, "1111111111111111111111111111111111111111")
	hAfterFragChange := computeHash()
	if hAfterFragChange != hBase {
		t.Fatalf("ConfigHash changed when workspace-only repo pin moved: %s -> %s", hBase, hAfterFragChange)
	}

	// Advancing the stack-used repo pin must change ConfigHash.
	writeLock(stackSHA2, fragSHA2, "1111111111111111111111111111111111111111")
	hAfterStackChange := computeHash()
	if hAfterStackChange == hBase {
		t.Fatalf("ConfigHash did not change when stack repo pin moved: stayed %s", hBase)
	}

	// Advancing a service source pin must change ConfigHash.
	writeLock(stackSHA1, fragSHA1, "2222222222222222222222222222222222222222")
	hAfterSourceChange := computeHash()
	if hAfterSourceChange == hBase {
		t.Fatalf("ConfigHash did not change when source pin moved: stayed %s", hBase)
	}
}

func TestChainLevel_ConfigHash_nonStringLockSourceAttrs(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(root, alphasfile.LockFileName), `
source "github.com/acme/svc" {
  ref    = 123
  commit = "1111111111111111111111111111111111111111"
}
`)
	t.Chdir(root)
	fed, err := NewFederationStateWithOptions(home, zlock.NewGlobalKeychain(home), true)
	if err != nil {
		t.Fatalf("NewFederationStateWithOptions: %v", err)
	}
	h1 := fed.Levels()[0].ConfigHash(nil)
	h2 := fed.Levels()[0].ConfigHash(nil)
	if h1 == "" || h1 != h2 {
		t.Fatalf("ConfigHash = (%q, %q), want non-empty deterministic hash", h1, h2)
	}
	pins, ok := parseLockSourcePins([]byte("source \"github.com/acme/svc\" {\n  ref = 123\n  commit = true\n}\n"), "zordon.lock")
	if !ok || len(pins) != 1 || pins[0].Ref != "123" || pins[0].Commit != "true" {
		t.Fatalf("parseLockSourcePins(non-string) = (%+v, %v), want ref=123 commit=true", pins, ok)
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ztest.AssertSystem(t)
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
