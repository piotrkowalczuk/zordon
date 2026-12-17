package alphasfile

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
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
