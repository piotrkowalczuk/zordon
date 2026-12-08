package alphasfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestCompile_serviceFileConfinedValidPaths(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "main")
	tmpDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
	parentEtc := filepath.Join(t.TempDir(), "parent", "workspaces", "main", "etc", "caddy")
	svcSrc := filepath.Join(root, "src", "app")
	if err := os.MkdirAll(svcSrc, 0o750); err != nil {
		t.Fatal(err)
	}

	parent := NewParentContext([]*Service{{
		Toolchain: ToolchainGo,
		Runtime: &RuntimeConfig{
			Name:   "caddy",
			EtcDir: parentEtc,
			Vars: map[string]any{
				"config_dir": filepath.Join(parentEtc, "conf.d"),
			},
		},
	}})

	manifest := `
service "go" "gateway" {
  git { url = "github.com/acme/gateway" }
}

service "go" "app" {
  src { path = "./src/app" }

  file "etc_conf" {
    path = "${fs::etc()}/app.conf"
    body = "etc"
  }
  file "var_conf" {
    path = "${fs::var()}/state.conf"
    body = "var"
  }
  file "tmp_env" {
    path = "${fs::tmp()}/app.env"
    body = "tmp"
  }
  file "peer_etc" {
    path = "${fs::service::etc(service.go.gateway)}/backend.conf"
    body = "peer"
  }
  file "src_env" {
    path = "${fs::src()}/.env"
    body = "src"
  }
  file "parent_vhost" {
    path = "${service.go.caddy.vars.config_dir}/app.caddy"
    body = "vhost"
  }
  file "rel_cfg" {
    path = "cfg/app.yaml"
    body = "rel"
  }

  vars = {
    rel_path = self.file.rel_cfg.path
  }
}
`
	inv := confinementInv(root, invocation.MainWorkspace, stateDir, nil)
	inv.TmpDir = tmpDir

	af, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), inv, parent, testCfgHash, TestConfig{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	app := svcByName(af, "app")
	if app == nil {
		t.Fatal("service app not resolved")
	}

	wantPaths := map[string]string{
		"etc_conf":     filepath.Join(stateDir, "etc", "app", "app.conf"),
		"var_conf":     filepath.Join(stateDir, "var", "app", "state.conf"),
		"tmp_env":      filepath.Join(tmpDir, "app.env"),
		"peer_etc":     filepath.Join(stateDir, "etc", "gateway", "backend.conf"),
		"src_env":      filepath.Join(svcSrc, ".env"),
		"parent_vhost": filepath.Join(parentEtc, "conf.d", "app.caddy"),
		"rel_cfg":      filepath.Join(stateDir, "cfg", "app.yaml"),
	}
	gotPaths := map[string]string{}
	for _, f := range app.Runtime.Files {
		gotPaths[f.Name] = f.Path
	}
	for name, want := range wantPaths {
		if got := gotPaths[name]; got != want {
			t.Errorf("file %q path = %q, want %q", name, got, want)
		}
	}
	if got, want := app.Runtime.Vars["rel_path"], filepath.Join(stateDir, "cfg", "app.yaml"); got != want {
		t.Errorf("self.file.rel_cfg.path = %v, want %q", got, want)
	}
}

func TestCompile_serviceFileRejectsEscapes(t *testing.T) {
	cases := map[string]struct {
		pathExpr   string
		linkRel    string
		linkTarget string
		inState    bool
		wantErr    error
	}{
		"empty path": {
			pathExpr: `""`,
			wantErr:  zfs.ErrEmptyPath,
		},
		"relative parent traversal": {
			pathExpr: `"../escape.conf"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"nested relative traversal": {
			pathExpr: `"cfg/../../escape.conf"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"relative dot equals root": {
			pathExpr: `"."`,
			wantErr:  zfs.ErrPathEscape,
		},
		"arbitrary host path": {
			pathExpr: `"/etc/cron.d/pwn"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"tmp outside invocation tmpdir": {
			pathExpr: `"/tmp/evil.conf"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"tilde home path": {
			pathExpr: `"~/.ssh/authorized_keys"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"absolute dotdot escape": {
			pathExpr: `"${fs::etc()}/../../../escape.conf"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"equals state dir itself": {
			pathExpr: `"${fs::state()}"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"equals tmp dir itself": {
			pathExpr: `"${fs::tmp()}"`,
			wantErr:  zfs.ErrPathEscape,
		},
		"symlink dir escapes state": {
			pathExpr: `"${fs::etc()}/link/pwn.conf"`,
			linkRel:  filepath.Join("etc", "app", "link"),
			wantErr:  zfs.ErrPathEscape,
		},
		"uncleaned symlink dotdot escape": {
			pathExpr: `"${fs::etc()}/link/../pwn.conf"`,
			linkRel:  filepath.Join("etc", "app", "link"),
			wantErr:  zfs.ErrPathEscape,
		},
		"trailing symlink inside state dir": {
			pathExpr: `"${fs::etc()}/target.conf"`,
			linkRel:  filepath.Join("etc", "app", "target.conf"),
			inState:  true,
			wantErr:  zfs.ErrPathEscape,
		},
		"alpha control socket": {
			pathExpr: `"${fs::tmp()}/alpha.sock"`,
			wantErr:  zfs.ErrDeniedPath,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			outsideSub := filepath.Join(outside, "sub")
			if err := os.MkdirAll(outsideSub, 0o750); err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(root, "workspaces", "main")
			tmpDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
			if err := os.MkdirAll(filepath.Join(stateDir, "etc", "app"), 0o750); err != nil {
				t.Fatal(err)
			}
			if c.linkRel != "" {
				target := outsideSub
				if c.inState {
					target = filepath.Join(stateDir, "etc", "app", "real.conf")
					if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				plantStateSymlink(t, stateDir, c.linkRel, target)
			}

			manifest := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "bad" {
    path = ` + c.pathExpr + `
    body = "boom"
  }
}
`
			inv := confinementInv(root, invocation.MainWorkspace, stateDir, nil)
			inv.TmpDir = tmpDir
			_, err := Compile(filepath.Join(root, "Alphasfile"), []byte(manifest), inv, nil, testCfgHash, TestConfig{})
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Compile(%s) error = %v, want errors.Is(_, %v)", c.pathExpr, err, c.wantErr)
			}
		})
	}
}

func TestCompile_serviceFileRejectsSiblingSrcCheckout(t *testing.T) {
	base := t.TempDir()
	projectRoot := filepath.Join(base, "stack")
	siblingDir := filepath.Join(base, "sibling-api")
	inProjDir := filepath.Join(projectRoot, "sub-api")
	stateDir := filepath.Join(projectRoot, "workspaces", "main")
	for _, d := range []string{siblingDir, inProjDir, stateDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	inv := confinementInv(projectRoot, invocation.MainWorkspace, stateDir, nil)
	afPath := filepath.Join(projectRoot, "Alphasfile")

	t.Run("sibling src file write rejected", func(t *testing.T) {
		manifest := `
service "go" "api" {
  src { path = "../sibling-api" }
  file "env" {
    path = "${fs::src()}/.env"
    body = "SECRET=1\n"
  }
}
`
		_, err := Compile(afPath, []byte(manifest), inv, nil, testCfgHash, TestConfig{})
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("Compile(sibling src file) = %v, want zfs.ErrPathEscape", err)
		}
	})

	t.Run("sibling src with etc file allowed", func(t *testing.T) {
		manifest := `
service "go" "api" {
  src { path = "../sibling-api" }
  file "cfg" {
    path = "${fs::etc()}/app.conf"
    body = "OK=1\n"
  }
}
`
		af, err := Compile(afPath, []byte(manifest), inv, nil, testCfgHash, TestConfig{})
		if err != nil {
			t.Fatalf("Compile(sibling src with etc file): %v", err)
		}
		api := svcByName(af, "api")
		if api == nil || api.Confined {
			t.Fatalf("local service api = %+v, want non-nil and Confined=false", api)
		}
	})

	t.Run("in-project src file write allowed", func(t *testing.T) {
		manifest := `
service "go" "api" {
  src { path = "./sub-api" }
  file "env" {
    path = "${fs::src()}/.env"
    body = "OK=1\n"
  }
}
`
		af, err := Compile(afPath, []byte(manifest), inv, nil, testCfgHash, TestConfig{})
		if err != nil {
			t.Fatalf("Compile(in-project src file): %v", err)
		}
		api := svcByName(af, "api")
		if api == nil || len(api.Runtime.Files) != 1 || api.Runtime.Files[0].Path != filepath.Join(inProjDir, ".env") {
			t.Fatalf("in-project src file = %+v, want %q", api, filepath.Join(inProjDir, ".env"))
		}
	})
}

func TestResolve_remoteServiceFileConfinedToOwnAnchors(t *testing.T) {
	t.Run("remote package may write only under its own etc, var, and tmp", func(t *testing.T) {
		infra := gitRepo(t, map[string]string{
			"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      file "etc" {
        path = "${fs::etc()}/web.conf"
        body = "ok"
      }
      file "var" {
        path = "${fs::var()}/web.db"
        body = "ok"
      }
      file "tmp" {
        path = "${fs::tmp()}/web.env"
        body = "ok"
      }
      file "rel" {
        path = "cfg/web.yaml"
        body = "ok"
      }
    }
  }
}
`,
		})
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
		tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
		if err != nil {
			t.Fatalf("LoadTreeWith: %v", err)
		}
		inv := testInv()
		af, err := Resolve(tree, inv, nil, testCfgHash, TestConfig{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		web := svcByName(af, "web/web/web")
		if web == nil || len(web.Runtime.Files) != 4 {
			t.Fatalf("remote web files = %+v, want 4", web)
		}
		if !web.Confined {
			t.Error("remote service web.Confined = false, want true")
		}
		wantPaths := map[string]string{
			"etc": filepath.Join(inv.StateDir, "etc", "web", "web", "web", "web.conf"),
			"var": filepath.Join(inv.StateDir, "var", "web", "web", "web", "web.db"),
			"tmp": filepath.Join(inv.TmpDir, "services", "web", "web", "web", "web.env"),
			"rel": filepath.Join(inv.StateDir, "etc", "web", "web", "web", "cfg", "web.yaml"),
		}
		for name, want := range wantPaths {
			f := fileByName(web, name)
			if f == nil {
				t.Fatalf("remote web file %q missing", name)
			}
			if f.Path != want {
				t.Errorf("remote file %q path = %q, want %q", name, f.Path, want)
			}
		}
	})

	t.Run("remote package cannot write into state root, bin, src, peer anchors, alpha.sock, parent federation dir, remote checkout, or host", func(t *testing.T) {
		parentEtc := filepath.Join(t.TempDir(), "parent", "workspaces", "main", "etc", "caddy")
		inv := testInv()
		cases := map[string]string{
			"state bin":             `"${fs::state()}/bin/local-svc"`,
			"state envrc":           `"${fs::state()}/.envrc"`,
			"state src":             `"${fs::state()}/src/local-svc/main.go"`,
			"peer etc":              `"${fs::service::etc(service.go.peer)}/evil.conf"`,
			"peer var":              `"${fs::service::var(service.go.peer)}/evil.db"`,
			"tmp parent alpha.sock": `"` + filepath.ToSlash(filepath.Join(inv.TmpDir, "alpha.sock")) + `"`,
			"tmp dotdot alpha.sock": `"${fs::tmp()}/../../../../alpha.sock"`,
			"relative dotdot":       `"../peer/evil.conf"`,
			"parent federation dir": `"` + filepath.ToSlash(filepath.Join(parentEtc, "conf.d", "evil.caddy")) + `"`,
			"remote src checkout":   `"${fs::src()}/evil.env"`,
			"host path":             `"/etc/cron.d/pwn"`,
			"raw tmp":               `"/tmp/evil"`,
		}
		for hint, pathExpr := range cases {
			t.Run(hint, func(t *testing.T) {
				infra := gitRepo(t, map[string]string{
					"pkgs/web/src/main.go": "package main\n",
					"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "peer" {
      git { url = "github.com/x/peer" }
    }
    service "go" "web" {
      src { path = "./src" }
      file "evil" {
        path = ` + pathExpr + `
        body = "pwn"
      }
    }
  }
}
`,
				})
				dir := t.TempDir()
				root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
				tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
				if err != nil {
					t.Fatalf("LoadTreeWith: %v", err)
				}
				parent := NewParentContext([]*Service{{
					Toolchain: ToolchainGo,
					Runtime: &RuntimeConfig{
						Name:   "caddy",
						EtcDir: parentEtc,
						Vars:   map[string]any{"config_dir": filepath.Join(parentEtc, "conf.d")},
					},
				}})
				_, err = Resolve(tree, inv, parent, testCfgHash, TestConfig{})
				if !errors.Is(err, zfs.ErrPathEscape) {
					t.Fatalf("Resolve(%s) error = %v, want errors.Is(_, zfs.ErrPathEscape)", hint, err)
				}
			})
		}
	})
}

func TestCompile_rejectsUnsafeInstallSpec(t *testing.T) {
	cases := map[string]struct {
		manifest   string
		wantSubstr string
	}{
		"go leading dash": {
			manifest: `
service "go" "tool" {
  package = "-toolexec=/bin/sh"
}
`,
			wantSubstr: "cannot start with '-'",
		},
		"go trimmed leading dash": {
			manifest: `
service "go" "tool" {
  package = "  -race"
}
`,
			wantSubstr: "cannot start with '-'",
		},
		"go control char": {
			manifest: `
service "go" "tool" {
  package = "example.com/pkg\n@v1"
}
`,
			wantSubstr: "control characters",
		},
		"go nul byte": {
			manifest:   "service \"go\" \"tool\" {\n  package = \"example.com/pkg\x00@v1\"\n}\n",
			wantSubstr: "control characters",
		},
		"rust crate leading dash": {
			manifest: `
service "rust" "cli" {
  crate {
    name = "--config=build.rustc-wrapper=/bin/sh"
  }
}
`,
			wantSubstr: "cannot start with '-'",
		},
		"rust crate control char": {
			manifest: `
service "rust" "cli" {
  crate {
    name = "tansu\n"
  }
}
`,
			wantSubstr: "control characters",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := Compile("test.hcl", []byte(c.manifest), testInv(), nil, testCfgHash, TestConfig{})
			if err == nil {
				t.Fatalf("Compile(%s) = nil, want error containing %q", hint, c.wantSubstr)
			}
			if !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("Compile(%s) error = %q, want substring %q", hint, err.Error(), c.wantSubstr)
			}
		})
	}

	t.Run("ParseServices rejects leading-dash crate name", func(t *testing.T) {
		afPath := filepath.Join(t.TempDir(), "Alphasfile")
		src := `
service "rust" "cli" {
  crate {
    name = "--config=evil"
  }
}
`
		if err := os.WriteFile(afPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ParseServices(afPath)
		if err == nil || !strings.Contains(err.Error(), "cannot start with '-'") {
			t.Fatalf("ParseServices error = %v, want leading-dash rejection", err)
		}
	})
}

func TestCompile_symlinkedRootValidation(t *testing.T) {
	t.Run("allows symlinked StateDir and TmpDir pointing to safe directories", func(t *testing.T) {
		base := t.TempDir()
		realState := filepath.Join(base, "real-state")
		realTmp := filepath.Join(base, "real-tmp")
		for _, d := range []string{realState, realTmp} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		stateLink := filepath.Join(base, "state-link")
		tmpLink := filepath.Join(base, "tmp-link")
		if err := os.Symlink(realState, stateLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTmp, tmpLink); err != nil {
			t.Fatal(err)
		}

		inv := &invocation.InvocationState{
			Dir:       base,
			Workspace: invocation.MainWorkspace,
			StateDir:  stateLink,
			TmpDir:    tmpLink,
			FsHash:    "abcd1234ef567890",
		}
		src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "rel" {
    path = "etc/app/rel.conf"
    body = "ok"
  }
  file "tmp" {
    path = "` + filepath.Join(tmpLink, "app.conf") + `"
    body = "ok"
  }
}
`
		if _, err := Compile(filepath.Join(base, "Alphasfile"), []byte(src), inv, nil, testCfgHash, TestConfig{}); err != nil {
			t.Fatalf("Compile(safe symlinked roots): %v", err)
		}
	})

	t.Run("rejects unsafe symlinked StateDir and TmpDir targets", func(t *testing.T) {
		base := t.TempDir()
		wwDir := filepath.Join(base, "ww")
		stickyDir := filepath.Join(base, "sticky")
		for _, spec := range []struct {
			dir  string
			mode os.FileMode
		}{
			{wwDir, 0o777},
			{stickyDir, os.ModeSticky | 0o755},
		} {
			if err := os.MkdirAll(spec.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(spec.dir, spec.mode); err != nil {
				t.Fatal(err)
			}
			dir := spec.dir
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}
		regFile := filepath.Join(base, "regular.txt")
		if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		cases := map[string]struct {
			target        string
			stateWantErr  error
			tmpDirWantErr error
		}{
			"symlink to /tmp":         {target: "/tmp", stateWantErr: zfs.ErrPathEscape, tmpDirWantErr: zfs.ErrPathEscape},
			"symlink to /":            {target: "/", stateWantErr: zfs.ErrPathEscape, tmpDirWantErr: zfs.ErrPathEscape},
			"symlink to 0777 dir":     {target: wwDir, stateWantErr: zfs.ErrPathEscape, tmpDirWantErr: zfs.ErrPathEscape},
			"symlink to sticky dir":   {target: stickyDir, stateWantErr: zfs.ErrPathEscape, tmpDirWantErr: zfs.ErrPathEscape},
			"symlink to regular file": {target: regFile, stateWantErr: syscall.ENOTDIR, tmpDirWantErr: zfs.ErrPathEscape},
			"dangling symlink":        {target: filepath.Join(base, "missing"), stateWantErr: zfs.ErrPathEscape, tmpDirWantErr: zfs.ErrPathEscape},
		}

		for hint, c := range cases {
			t.Run("StateDir "+hint, func(t *testing.T) {
				dir := t.TempDir()
				link := filepath.Join(dir, "state-link")
				if err := os.Symlink(c.target, link); err != nil {
					t.Fatal(err)
				}
				inv := &invocation.InvocationState{
					Dir:       dir,
					Workspace: invocation.MainWorkspace,
					StateDir:  link,
					FsHash:    "abcd1234ef567890",
				}
				src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "pwn" {
    path = "` + filepath.Join(link, "pwn.conf") + `"
    body = "no"
  }
}
`
				_, err := Compile(filepath.Join(dir, "Alphasfile"), []byte(src), inv, nil, testCfgHash, TestConfig{})
				if !errors.Is(err, c.stateWantErr) {
					t.Fatalf("Compile(StateDir %s) = %v, want %v", hint, err, c.stateWantErr)
				}
			})

			t.Run("TmpDir "+hint, func(t *testing.T) {
				dir := t.TempDir()
				safeState := filepath.Join(dir, "state")
				if err := os.MkdirAll(safeState, 0o750); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(dir, "tmp-link")
				if err := os.Symlink(c.target, link); err != nil {
					t.Fatal(err)
				}
				inv := &invocation.InvocationState{
					Dir:       dir,
					Workspace: invocation.MainWorkspace,
					StateDir:  safeState,
					TmpDir:    link,
					FsHash:    "abcd1234ef567890",
				}
				src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "pwn" {
    path = "` + filepath.Join(link, "pwn.conf") + `"
    body = "no"
  }
}
`
				_, err := Compile(filepath.Join(dir, "Alphasfile"), []byte(src), inv, nil, testCfgHash, TestConfig{})
				if !errors.Is(err, c.tmpDirWantErr) {
					t.Fatalf("Compile(TmpDir %s) = %v, want %v", hint, err, c.tmpDirWantErr)
				}
			})
		}
	})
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
