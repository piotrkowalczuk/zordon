package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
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
