package alphasfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestCompile_confinesStatePaths(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "main")
	for _, sub := range []string{"src", "bin", "etc", "var"} {
		if err := os.MkdirAll(filepath.Join(stateDir, sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  src { exe = "./cmd/api" }
  vars = {
    etc = fs::etc()
    var = fs::var()
    bin = fs::bin()
  }
}

component "payments" {
  service "go" "worker" {
    git { url = "github.com/acme/worker" }
    vars = {
      etc = fs::etc()
      var = fs::var()
      bin = fs::bin()
    }
  }
}
`
	af, err := Compile(filepath.Join(root, "Alphasfile"), []byte(src), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	app := svcByName(af, "app")
	if app == nil {
		t.Fatal("service app not resolved")
	}
	if got, want := app.Runtime.Checkout, filepath.Join(stateDir, "src", "app"); got != want {
		t.Errorf("app Checkout = %q, want %q", got, want)
	}
	if got, want := app.Runtime.Dir, filepath.Join(stateDir, "src", "app", "cmd", "api"); got != want {
		t.Errorf("app Dir = %q, want %q", got, want)
	}
	if got, want := app.Runtime.BinDir, filepath.Join(stateDir, "bin"); got != want {
		t.Errorf("app BinDir = %q, want %q", got, want)
	}
	if got, want := app.Runtime.EtcDir, filepath.Join(stateDir, "etc", "app"); got != want {
		t.Errorf("app EtcDir = %q, want %q", got, want)
	}
	if got, want := app.Runtime.VarDir, filepath.Join(stateDir, "var", "app"); got != want {
		t.Errorf("app VarDir = %q, want %q", got, want)
	}

	worker := svcByName(af, "payments/worker")
	if worker == nil {
		t.Fatal("service payments/worker not resolved")
	}
	if got, want := worker.Runtime.Checkout, filepath.Join(stateDir, "src", "payments", "worker"); got != want {
		t.Errorf("worker Checkout = %q, want %q", got, want)
	}
	if got, want := worker.Runtime.BinDir, filepath.Join(stateDir, "bin", "payments"); got != want {
		t.Errorf("worker BinDir = %q, want %q", got, want)
	}
	if got, want := worker.Runtime.EtcDir, filepath.Join(stateDir, "etc", "payments", "worker"); got != want {
		t.Errorf("worker EtcDir = %q, want %q", got, want)
	}
	if got, want := worker.Runtime.VarDir, filepath.Join(stateDir, "var", "payments", "worker"); got != want {
		t.Errorf("worker VarDir = %q, want %q", got, want)
	}
}

func TestCompile_rejectsEscapingStateSymlinks(t *testing.T) {
	cases := map[string]struct {
		linkRel    string
		relTarget  string
		wantSubstr string
	}{
		"src symlink escapes": {
			linkRel:    "src",
			wantSubstr: "checkout path",
		},
		"src/app symlink escapes": {
			linkRel:    filepath.Join("src", "app"),
			wantSubstr: "checkout path",
		},
		"bin symlink escapes": {
			linkRel:    "bin",
			wantSubstr: "bin path",
		},
		"etc symlink escapes": {
			linkRel:    "etc",
			wantSubstr: "etc path",
		},
		"etc/app symlink escapes": {
			linkRel:    filepath.Join("etc", "app"),
			wantSubstr: "etc path",
		},
		"etc/app symlink crosses into var": {
			linkRel:    filepath.Join("etc", "app"),
			relTarget:  filepath.Join("..", "var", "app"),
			wantSubstr: "etc path",
		},
		"var symlink escapes": {
			linkRel:    "var",
			wantSubstr: "var path",
		},
		"var/app symlink escapes": {
			linkRel:    filepath.Join("var", "app"),
			wantSubstr: "var path",
		},
	}

	manifest := `
service "go" "app" {
  git { url = "github.com/acme/app" }
}
`
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "main")
			target := outside
			if c.relTarget != "" {
				target = c.relTarget
			}
			plantStateSymlink(t, stateDir, c.linkRel, target)

			_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{})
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("Compile error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}
			if !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("Compile error = %q, want substring %q", err.Error(), c.wantSubstr)
			}
		})
	}
}

func TestCompile_rejectsEscapingModuleStateSymlinks(t *testing.T) {
	cases := map[string]struct {
		linkRel    string
		wantSubstr string
	}{
		"module src escapes": {
			linkRel:    filepath.Join("src", "payments"),
			wantSubstr: "checkout path",
		},
		"module bin escapes": {
			linkRel:    filepath.Join("bin", "payments"),
			wantSubstr: "bin path",
		},
		"module etc escapes": {
			linkRel:    filepath.Join("etc", "payments"),
			wantSubstr: "etc path",
		},
		"module var escapes": {
			linkRel:    filepath.Join("var", "payments"),
			wantSubstr: "var path",
		},
	}

	manifest := `
component "payments" {
  service "go" "api" {
    git { url = "github.com/acme/api" }
  }
}
`
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "main")
			plantStateSymlink(t, stateDir, c.linkRel, outside)

			_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{})
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("Compile error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}
			if !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("Compile error = %q, want substring %q", err.Error(), c.wantSubstr)
			}
		})
	}
}

func TestCompile_rejectsEscapingExePath(t *testing.T) {
	cases := map[string]struct {
		exe        string
		absOutside bool
		symlinkSub string
	}{
		"parent traversal": {
			exe: "../../outside",
		},
		"absolute exe outside checkout": {
			absOutside: true,
		},
		"symlinked exe subdir": {
			exe:        "./sub",
			symlinkSub: "sub",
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

			exe := c.exe
			if c.absOutside {
				exe = outside
			}
			if c.symlinkSub != "" {
				plantStateSymlink(t, stateDir, filepath.Join("src", "app", c.symlinkSub), outside)
			}

			manifest := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  src { exe = ` + `"` + filepath.ToSlash(exe) + `"` + ` }
}
`
			_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{})
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("Compile error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}
			if !strings.Contains(err.Error(), "exe path") {
				t.Errorf("Compile error = %q, want substring %q", err.Error(), "exe path")
			}
		})
	}
}

func TestCompile_rejectsEscapingOwnedCheckout(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "feature")
	plantStateSymlink(t, stateDir, filepath.Join("src", "app"), outside)

	manifest := `
service "go" "app" {
  src { path = "." }
}
`
	inv := confinementInv(root, "feature", stateDir, map[string]bool{"app": true})
	_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), inv, nil, testCfgHash, TestConfig{})
	if !errors.Is(err, zfs.ErrPathEscape) {
		t.Fatalf("Compile error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
	}
}

func TestCompile_rejectsEscapingFileScopeBin(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "main")
	plantStateSymlink(t, stateDir, "bin", outside)

	manifest := `
env = { BIN = fs::bin() }
`
	_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{})
	if err == nil || !strings.Contains(err.Error(), zfs.ErrPathEscape.Error()) {
		t.Fatalf("Compile error = %v, want path escape error", err)
	}
}

func TestCompile_rejectsEscapingServiceAnchorFunc(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "main")
	plantStateSymlink(t, stateDir, filepath.Join("etc", "db"), outside)

	parent := NewParentContext([]*Service{{
		Toolchain: "go",
		Runtime:   &RuntimeConfig{Name: "db"},
	}})
	manifest := `
service "go" "api" {
  git { url = "github.com/acme/api" }
  vars = { db_etc = fs::service::etc(service.go.db) }
}
`
	_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), confinementInv(root, invocation.MainWorkspace, stateDir, nil), parent, testCfgHash, TestConfig{})
	if err == nil || !strings.Contains(err.Error(), zfs.ErrPathEscape.Error()) {
		t.Fatalf("Compile error = %v, want path escape error", err)
	}
}

func TestRenderWorkspace_rejectsEscapingBinSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "feature")
	plantStateSymlink(t, stateDir, "bin", outside)

	afPath := filepath.Join(root, "Alphasfile")
	manifest := `
workspace {
  file "env" {
    path = ".env"
    create {
      body = "BIN=${fs::bin()}\n"
    }
  }
}
`
	if err := os.WriteFile(afPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := RenderWorkspace(afPath, confinementInv(root, "feature", stateDir, nil))
	if err == nil || !strings.Contains(err.Error(), zfs.ErrPathEscape.Error()) {
		t.Fatalf("RenderWorkspace error = %v, want path escape error", err)
	}
}

func confinementInv(root, ws, stateDir string, owned map[string]bool) *invocation.InvocationState {
	dir := root
	if ws != invocation.MainWorkspace {
		dir = stateDir
	}
	return &invocation.InvocationState{
		Dir:           dir,
		Workspace:     ws,
		StateDir:      stateDir,
		FsHash:        "abcd1234ef567890",
		TmpDir:        "/tmp/zordon-abcd1234ef567890",
		OwnedServices: owned,
	}
}

func plantStateSymlink(t *testing.T, stateDir, linkRel, target string) {
	t.Helper()
	linkPath := filepath.Join(stateDir, linkRel)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}
}
