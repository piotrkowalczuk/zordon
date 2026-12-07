package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// ensureAnchorDirs pre-creates each service's fs::etc / fs::var dirs (0o750) so
// a provision writing into ${fs::var()}/... doesn't have to mkdir first.
// Services with no anchor paths (or no runtime) are skipped without error.
func TestEnsureAnchorDirs_createsEtcVarAt0750(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "main")
	etc := filepath.Join(stateDir, "etc", "api")
	vardir := filepath.Join(stateDir, "var", "api")

	services := []*alphasfile.Service{
		{Runtime: &alphasfile.RuntimeConfig{Name: "api", EtcDir: etc, VarDir: vardir}},
		{Runtime: &alphasfile.RuntimeConfig{Name: "noanchor"}}, // empty dirs → skipped
		{Runtime: nil}, // nil runtime → skipped
	}

	if err := ensureAnchorDirs(stateDir, services, discardLog(t)); err != nil {
		t.Fatalf("ensureAnchorDirs: %v", err)
	}

	for _, dir := range []string{etc, vardir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("anchor dir %s not created: %v", dir, err)
		}
		if !info.IsDir() {
			t.Errorf("%s is not a directory", dir)
		}
		if perm := info.Mode().Perm(); perm != 0o750 {
			t.Errorf("%s mode = %o, want 0750", dir, perm)
		}
	}
}

func TestEnsureAnchorDirs_rejectsEscapingPaths(t *testing.T) {
	cases := map[string]struct {
		linkRel string
		etcRel  string
		varRel  string
	}{
		"etc symlink escapes": {
			linkRel: "etc",
			etcRel:  filepath.Join("etc", "app"),
			varRel:  filepath.Join("var", "app"),
		},
		"etc/app symlink escapes": {
			linkRel: filepath.Join("etc", "app"),
			etcRel:  filepath.Join("etc", "app"),
			varRel:  filepath.Join("var", "app"),
		},
		"var symlink escapes": {
			linkRel: "var",
			etcRel:  filepath.Join("etc", "app"),
			varRel:  filepath.Join("var", "app"),
		},
		"var/app symlink escapes": {
			linkRel: filepath.Join("var", "app"),
			etcRel:  filepath.Join("etc", "app"),
			varRel:  filepath.Join("var", "app"),
		},
		"etc equals base dir": {
			etcRel: "etc",
			varRel: filepath.Join("var", "app"),
		},
		"var escapes lexically": {
			etcRel: filepath.Join("etc", "app"),
			varRel: filepath.Join("..", "outside", "app"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "main")
			if err := os.MkdirAll(stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if c.linkRel != "" {
				linkPath := filepath.Join(stateDir, c.linkRel)
				if err := os.MkdirAll(filepath.Dir(linkPath), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, linkPath); err != nil {
					t.Fatal(err)
				}
			}

			services := []*alphasfile.Service{
				{
					Runtime: &alphasfile.RuntimeConfig{
						Name:   "app",
						EtcDir: filepath.Join(stateDir, c.etcRel),
						VarDir: filepath.Join(stateDir, c.varRel),
					},
				},
			}
			err := ensureAnchorDirs(stateDir, services, discardLog(t))
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("ensureAnchorDirs error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}

			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatalf("ReadDir(outside): %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("outside dir was modified: %v", entries)
			}
		})
	}
}
