package alphasfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestLoadTree_partSymlinkToDirAndFIFO(t *testing.T) {
	t.Run("symlink to dir is skipped", func(t *testing.T) {
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			"Alphasfile": `component "api" {}`,
		})
		target := filepath.Join(dir, "subdir")
		if err := os.MkdirAll(target, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "Alphasfile.sub")); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadTree(root); err != nil {
			t.Fatalf("LoadTree with symlink-to-dir part failed: %v; want nil (skip directory symlink)", err)
		}
	})

	t.Run("fifo part rejected without hanging", func(t *testing.T) {
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			"Alphasfile": `component "api" {}`,
		})
		fifo := filepath.Join(dir, "Alphasfile.fifo")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		done := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, err := LoadTree(root)
			done <- err
		}()
		t.Cleanup(func() {
			unblockFIFOReader(fifo, finished)
		})

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("LoadTree accepted FIFO part Alphasfile.fifo; want non-regular file error")
			}
		case <-time.After(300 * time.Millisecond):
			t.Fatal("LoadTree hung >300ms reading FIFO part Alphasfile.fifo")
		}
	})
}

func TestParseServicesAndOpen_regularFileSrcFallsBackToGit(t *testing.T) {
	dir := t.TempDir()
	notADir := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(notADir, []byte("regular file, not a checkout dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	afPath := writeTree(t, dir, map[string]string{
		"Alphasfile": `
service "go" "api" {
  src { path = "./not-a-dir" }
  git { url = "github.com/acme/api" }
}
`,
	})

	t.Run("ParseServices", func(t *testing.T) {
		metas, err := ParseServices(afPath)
		if err != nil {
			t.Fatalf("ParseServices: %v", err)
		}
		if len(metas) != 1 {
			t.Fatalf("len(metas) = %d, want 1", len(metas))
		}
		pkg := metas[0].Package
		if pkg.SrcMissing != notADir || pkg.Src != "" || pkg.Git != "github.com/acme/api" {
			t.Fatalf("ParseServices Package = {Src:%q SrcMissing:%q Git:%q}; want fallback to git with SrcMissing=%q, Src=\"\"",
				pkg.Src, pkg.SrcMissing, pkg.Git, notADir)
		}
	})

	t.Run("Open", func(t *testing.T) {
		inv, err := invocation.NewInvocationState(dir)
		if err != nil {
			t.Fatalf("NewInvocationState: %v", err)
		}
		af, err := Open(afPath, inv, nil, testCfgHash, TestConfig{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		api := svcByName(af, "api")
		if api == nil || api.Package == nil {
			t.Fatal("service api not resolved")
		}
		pkg := api.Package
		if pkg.SrcMissing != notADir || pkg.Src != "" || pkg.InPlace || pkg.Git != "github.com/acme/api" {
			t.Fatalf("Open Package = {Src:%q SrcMissing:%q InPlace:%v Git:%q}; want fallback to git with SrcMissing=%q, Src=\"\", InPlace=false",
				pkg.Src, pkg.SrcMissing, pkg.InPlace, pkg.Git, notADir)
		}
	})
}

func TestLoadTreeWith_regularFileInSearchAndOfflineCache(t *testing.T) {
	t.Run("regular file in search dir ignored in favor of package dir", func(t *testing.T) {
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			"Alphasfile": webAt("main"),
		})

		search1 := t.TempDir()
		bogusFile := filepath.Join(search1, "github.com", "acme", "infra", "pkgs", "web")
		if err := os.MkdirAll(filepath.Dir(bogusFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bogusFile, []byte("not a package dir\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		search2 := t.TempDir()
		writeTree(t, search2, map[string]string{
			"github.com/acme/infra/pkgs/web/Alphasfile": pkgWeb,
		})

		tree, err := LoadTreeWith(root, LoadOptions{
			Search: []string{search1, search2},
		})
		if err != nil {
			t.Fatalf("LoadTreeWith failed: %v; want search2 package dir to be used cleanly", err)
		}
		if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web"}) {
			t.Errorf("services = %v, want [web/web/web]", got)
		}
	})

	t.Run("regular file at offline cache path reports not checked out", func(t *testing.T) {
		const commit = "0123456789abcdef0123456789abcdef01234567"
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			"Alphasfile": webAt("main"),
			LockFileName: "repo \"github.com/acme/infra\" {\n  ref    = \"main\"\n  commit = \"" + commit + "\"\n}\n",
		})

		home := t.TempDir()
		cacheFile := filepath.Join(home, "mod", "github.com", "acme", "infra@"+commit)
		if err := os.MkdirAll(filepath.Dir(cacheFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cacheFile, []byte("not a checkout dir\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := LoadTreeWith(root, LoadOptions{
			Home:     home,
			LockPath: filepath.Join(dir, LockFileName),
			Fetcher:  nil,
		})
		if err == nil || !strings.Contains(err.Error(), "is not checked out and fetching is off") {
			t.Fatalf("LoadTreeWith error = %v; want error containing %q", err, "is not checked out and fetching is off")
		}
	})
}

func TestCompile_serviceFileRejectsDirAndFIFO(t *testing.T) {
	t.Run("existing directory target rejected", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "workspaces", "main")
		targetDir := filepath.Join(stateDir, "etc", "app", "config.toml")
		if err := os.MkdirAll(targetDir, 0o750); err != nil {
			t.Fatal(err)
		}

		src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "cfg" {
    path = "${fs::etc()}/config.toml"
    body = "key = 1\n"
  }
}
`
		if _, err := Compile(filepath.Join(root, "Alphasfile"), []byte(src), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{}); err == nil {
			t.Fatalf("Compile accepted file {} targeting existing directory %s; want error", targetDir)
		}
	})

	t.Run("existing fifo target rejected", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "workspaces", "main")
		etcDir := filepath.Join(stateDir, "etc", "app")
		if err := os.MkdirAll(etcDir, 0o750); err != nil {
			t.Fatal(err)
		}
		targetFIFO := filepath.Join(etcDir, "config.fifo")
		if err := syscall.Mkfifo(targetFIFO, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		src := `
service "go" "app" {
  git { url = "github.com/acme/app" }
  file "cfg" {
    path = "${fs::etc()}/config.fifo"
    body = "key = 1\n"
  }
}
`
		if _, err := Compile(filepath.Join(root, "Alphasfile"), []byte(src), confinementInv(root, invocation.MainWorkspace, stateDir, nil), nil, testCfgHash, TestConfig{}); err == nil {
			t.Fatalf("Compile accepted file {} targeting existing FIFO %s; want error", targetFIFO)
		}
	})
}

func TestReadLock_readError(t *testing.T) {
	t.Run("missing lock file returns empty lock", func(t *testing.T) {
		l, err := readLock(filepath.Join(t.TempDir(), LockFileName))
		if err != nil {
			t.Fatalf("readLock(missing) err = %v, want nil", err)
		}
		if l == nil || len(l.repos) != 0 || len(l.sources) != 0 {
			t.Fatalf("readLock(missing) = %+v, want empty *lockFile", l)
		}
	})

	t.Run("unreadable lock file returns error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test EACCES as root")
			}
			return
		}
		path := filepath.Join(t.TempDir(), LockFileName)
		if err := os.WriteFile(path, []byte(""), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		if _, err := readLock(path); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("readLock(000 file) err = %v, want os.ErrPermission", err)
		}
	})
}

func TestReadMod_readError(t *testing.T) {
	t.Run("missing mod file returns nil", func(t *testing.T) {
		m, err := readMod(t.TempDir())
		if err != nil || m != nil {
			t.Fatalf("readMod(missing) = (%v, %v), want (nil, nil)", m, err)
		}
	})

	t.Run("unreadable mod file returns error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test EACCES as root")
			}
			return
		}
		dir := t.TempDir()
		path := filepath.Join(dir, ModFileName)
		if err := os.WriteFile(path, []byte("module = \"github.com/acme/infra\"\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		if _, err := readMod(dir); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("readMod(000 file) err = %v, want os.ErrPermission", err)
		}
	})
}

func TestLocalSrcDirExists(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-dir")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(base, "sym-dir")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(base, "reg-file")
	if err := os.WriteFile(regFile, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"directory":      {dir: realDir, want: true},
		"symlink to dir": {dir: symDir, want: true},
		"regular file":   {dir: regFile, want: false},
		"missing":        {dir: filepath.Join(base, "missing"), want: false},
		"file ancestor":  {dir: filepath.Join(regFile, "child"), want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := localSrcDirExists(c.dir)
			if err != nil {
				t.Fatalf("localSrcDirExists(%q) err = %v, want nil", c.dir, err)
			}
			if got != c.want {
				t.Fatalf("localSrcDirExists(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}

	t.Run("EACCES returns error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test EACCES as root")
			}
			return
		}
		dir := t.TempDir()
		locked := filepath.Join(dir, "locked")
		srcDir := filepath.Join(locked, "app")
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })

		ok, err := localSrcDirExists(srcDir)
		if !errors.Is(err, os.ErrPermission) || ok {
			t.Fatalf("localSrcDirExists(%q) = (%v, %v), want (false, os.ErrPermission)", srcDir, ok, err)
		}

		afPath := writeTree(t, dir, map[string]string{
			"Alphasfile": `
service "go" "api" {
  src { path = "./locked/app" }
  git { url = "github.com/acme/api" }
}
`,
		})
		if _, err := ParseServices(afPath); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("ParseServices(EACCES src) err = %v, want os.ErrPermission", err)
		}
		inv, err := invocation.NewInvocationState(dir)
		if err != nil {
			t.Fatalf("NewInvocationState: %v", err)
		}
		if _, err := Open(afPath, inv, nil, testCfgHash, TestConfig{}); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Open(EACCES src) err = %v, want os.ErrPermission", err)
		}
	})
}

func TestLoadTreeWith_symlinkedDirPartCannotLeaveTheCheckout(t *testing.T) {
	outside := t.TempDir()
	outsideDir := filepath.Join(outside, "escaped-dir")
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatal(err)
	}
	infra := gitRepo(t, map[string]string{"pkgs/web/Alphasfile": pkgWeb})
	if err := zfs.Symlink(outsideDir, filepath.Join(infra, "pkgs", "web", "Alphasfile.dir")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, infra, "add", "-A")
	gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "dir-link")
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err == nil || !strings.Contains(err.Error(), "leaves the checkout of github.com/acme/infra@") {
		t.Fatalf("a symlink-to-dir part leaving the checkout must be rejected by confinement, got %v", err)
	}
}

func TestCompile_caseVariantWorkspacesDir(t *testing.T) {
	root := t.TempDir()
	canonWS := filepath.Join(root, invocation.WorkspacesDirName)
	canonStateDir := filepath.Join(canonWS, invocation.MainWorkspace)
	if err := os.MkdirAll(canonStateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o750); err != nil {
		t.Fatal(err)
	}

	variantWS := filepath.Join(root, "WORKSPACES")
	fiCanon, err := zfs.Stat(canonWS)
	if err != nil {
		t.Fatal(err)
	}
	if fiVar, statErr := zfs.Stat(variantWS); statErr != nil || !zfs.SameFile(fiCanon, fiVar) {
		if err := zfs.Symlink(invocation.WorkspacesDirName, variantWS); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", variantWS, invocation.WorkspacesDirName, err)
		}
	}
	if !invocation.IsWorkspacesDir(variantWS) {
		t.Fatalf("precondition failed: invocation.IsWorkspacesDir(%s) = false", variantWS)
	}

	src := `
service "go" "app" {
  src { path = "./app" }
  file "env" {
    path = "${fs::src()}/.env"
    body = "A=1\n"
  }
}
`
	afPath := filepath.Join(root, invocation.AlphasfileName)

	t.Run("case-variant workspaces dir allows local checkout file root", func(t *testing.T) {
		variantStateDir := filepath.Join(variantWS, invocation.MainWorkspace)
		inv := confinementInv(root, invocation.MainWorkspace, variantStateDir, nil)
		af, err := Compile(afPath, []byte(src), inv, nil, testCfgHash, TestConfig{})
		if err != nil {
			t.Fatalf("Compile with case-variant workspaces dir failed: %v", err)
		}
		if files := af.AllFiles(); len(files) != 1 {
			t.Fatalf("len(af.AllFiles()) = %d, want 1", len(files))
		}
	})

	t.Run("unrelated parent dir does not allow local checkout file root", func(t *testing.T) {
		otherStateDir := filepath.Join(root, "other", invocation.MainWorkspace)
		if err := os.MkdirAll(otherStateDir, 0o750); err != nil {
			t.Fatal(err)
		}
		inv := confinementInv(root, invocation.MainWorkspace, otherStateDir, nil)
		if _, err := Compile(afPath, []byte(src), inv, nil, testCfgHash, TestConfig{}); !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("Compile with unrelated parent dir err = %v, want zfs.ErrPathEscape", err)
		}
	})
}

// unblockFIFOReader wakes a goroutine blocked in open(O_RDONLY) on fifo so it
// exits cleanly before t.TempDir() removes the test directory.
func unblockFIFOReader(fifo string, finished <-chan struct{}) {
	select {
	case <-finished:
		return
	default:
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_ = syscall.Close(fd)
			select {
			case <-finished:
				return
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		select {
		case <-finished:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}
