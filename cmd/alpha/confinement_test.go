package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/peterbourgon/ff/v4"
	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
	"github.com/piotrkowalczuk/zordon/internal/ztest"
)

func TestPrepareWorkspace_rejectsEscapingCheckout(t *testing.T) {
	ztest.AssertSystem(t)
	repo := initTestGitRepo(t)

	cases := map[string]struct {
		linkRel         string
		checkoutRel     string
		checkoutOutside bool
		editable        bool
	}{
		"clone path: src symlink escapes": {
			linkRel:     "src",
			checkoutRel: filepath.Join("src", "app"),
			editable:    false,
		},
		"clone path: src/app symlink escapes": {
			linkRel:     filepath.Join("src", "app"),
			checkoutRel: filepath.Join("src", "app"),
			editable:    false,
		},
		"worktree path: src symlink escapes": {
			linkRel:     "src",
			checkoutRel: filepath.Join("src", "app"),
			editable:    true,
		},
		"worktree path: src/app symlink escapes": {
			linkRel:     filepath.Join("src", "app"),
			checkoutRel: filepath.Join("src", "app"),
			editable:    true,
		},
		"clone path: checkout equals src base": {
			checkoutRel: "src",
			editable:    false,
		},
		"worktree path: checkout outside stateDir": {
			checkoutOutside: true,
			editable:        true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "keep.txt")
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			stateDir := filepath.Join(root, "workspaces", "feature")
			zordonHome := filepath.Join(root, ".zordon")
			if err := os.MkdirAll(stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if c.linkRel != "" {
				plantSymlink(t, stateDir, c.linkRel, outside)
			}

			checkout := filepath.Join(stateDir, c.checkoutRel)
			if c.checkoutOutside {
				checkout = filepath.Join(outside, "app")
			}

			svc := &alphasfile.Service{
				Toolchain: "go",
				Package: &alphasfile.Package{
					Src:      repo,
					Editable: c.editable,
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:     "app",
					Checkout: checkout,
					Dir:      checkout,
				},
			}

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			_, err := prepareWorkspace(t.Context(), svc, "app", "feature", zordonHome, stateDir, stream, log)
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("prepareWorkspace error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}

			assertOnlyFile(t, outside, "keep.txt")
		})
	}
}

func TestPrepareWorkspace_rejectsEscapingExeDir(t *testing.T) {
	ztest.AssertSystem(t)
	repo := initTestGitRepo(t)

	cases := map[string]struct {
		dirRel     string
		dirOutside bool
		linkRel    string
	}{
		"dir points to sibling service": {
			dirRel: filepath.Join("src", "other"),
		},
		"dir points outside stateDir": {
			dirOutside: true,
		},
		"dir traverses symlink inside checkout": {
			dirRel:  filepath.Join("src", "app", "sub"),
			linkRel: filepath.Join("src", "app", "sub"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "keep.txt")
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			stateDir := filepath.Join(root, "workspaces", "feature")
			zordonHome := filepath.Join(root, ".zordon")
			if err := os.MkdirAll(stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if c.linkRel != "" {
				plantSymlink(t, stateDir, c.linkRel, outside)
			}

			checkout := filepath.Join(stateDir, "src", "app")
			dest := filepath.Join(stateDir, c.dirRel)
			if c.dirOutside {
				dest = outside
			}

			svc := &alphasfile.Service{
				Toolchain: "go",
				Package: &alphasfile.Package{
					Src:      repo,
					Editable: true,
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:     "app",
					Checkout: checkout,
					Dir:      dest,
				},
			}

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			_, err := prepareWorkspace(t.Context(), svc, "app", "feature", zordonHome, stateDir, stream, log)
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("prepareWorkspace error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}

			assertOnlyFile(t, outside, "keep.txt")
		})
	}
}

func TestPrepareWorkspace_validWorkspaceSucceeds(t *testing.T) {
	ztest.AssertSystem(t)

	cases := map[string]struct {
		editable bool
	}{
		"clone path":    {editable: false},
		"worktree path": {editable: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			repo := initTestGitRepo(t)
			root := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "feature")
			zordonHome := filepath.Join(root, ".zordon")
			checkout := filepath.Join(stateDir, "src", "app")

			svc := &alphasfile.Service{
				Toolchain: "go",
				Package: &alphasfile.Package{
					Src:      repo,
					Editable: c.editable,
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:     "app",
					Checkout: checkout,
					Dir:      checkout,
				},
			}

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			got, err := prepareWorkspace(t.Context(), svc, "app", "feature", zordonHome, stateDir, stream, log)
			if err != nil {
				t.Fatalf("prepareWorkspace: %v", err)
			}
			if got != checkout {
				t.Errorf("prepareWorkspace dir = %q, want %q", got, checkout)
			}
			if _, err := os.Stat(filepath.Join(checkout, "README.md")); err != nil {
				t.Errorf("expected checked-out file in %s: %v", checkout, err)
			}
		})
	}
}

func TestPrepareBuild_rejectsEscapingBinDir(t *testing.T) {
	cases := map[string]struct {
		linkRel string
		binRel  string
	}{
		"bin symlink escapes": {
			linkRel: "bin",
			binRel:  "bin",
		},
		"bin symlink escapes module": {
			linkRel: "bin",
			binRel:  filepath.Join("bin", "mod"),
		},
		"bin/mod symlink escapes": {
			linkRel: filepath.Join("bin", "mod"),
			binRel:  filepath.Join("bin", "mod"),
		},
		"bin dir escapes lexically": {
			binRel: filepath.Join("..", "outside"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "main")
			workDir := filepath.Join(root, "work")
			if err := os.MkdirAll(stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(workDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if c.linkRel != "" {
				plantSymlink(t, stateDir, c.linkRel, outside)
			}

			marker := filepath.Join(root, "build-ran")
			state := &alphaState{
				zordonHome: filepath.Join(root, ".zordon"),
				stateDir:   stateDir,
				shutdownCh: make(chan struct{}),
				config:     &alphasfile.Alphasfile{},
			}
			svc := &alphasfile.Service{
				Toolchain: "go",
				Package: &alphasfile.Package{
					Src:      workDir,
					BuildCmd: []string{"/bin/sh", "-c", "touch '" + marker + "'"},
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:   "app",
					Dir:    workDir,
					BinDir: filepath.Join(stateDir, c.binRel),
				},
			}
			sc := newServiceCtx("app", "go")

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			err := prepareBuild(t.Context(), svc, sc, "app", workDir, false, state, stream, log)
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("prepareBuild error = %v, want errors.Is(_, zfs.ErrPathEscape)", err)
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("build command should not have run; marker stat = %v", statErr)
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

func TestPrepareBuild_validBinDirSucceeds(t *testing.T) {
	cases := map[string]struct {
		binRel string
	}{
		"default bin dir": {binRel: "bin"},
		"module bin dir":  {binRel: filepath.Join("bin", "payments")},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "workspaces", "main")
			workDir := filepath.Join(root, "work")
			if err := os.MkdirAll(stateDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(workDir, 0o750); err != nil {
				t.Fatal(err)
			}

			binDir := filepath.Join(stateDir, c.binRel)
			state := &alphaState{
				zordonHome: filepath.Join(root, ".zordon"),
				stateDir:   stateDir,
				shutdownCh: make(chan struct{}),
				config:     &alphasfile.Alphasfile{},
			}
			svc := &alphasfile.Service{
				Toolchain: "go",
				Package: &alphasfile.Package{
					Src:      workDir,
					BuildCmd: []string{"/bin/sh", "-c", "true"},
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:   "app",
					Dir:    workDir,
					BinDir: binDir,
				},
			}
			sc := newServiceCtx("app", "go")

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			if err := prepareBuild(t.Context(), svc, sc, "app", workDir, false, state, stream, log); err != nil {
				t.Fatalf("prepareBuild: %v", err)
			}
			info, err := os.Stat(binDir)
			if err != nil {
				t.Fatalf("binDir %s not created: %v", binDir, err)
			}
			if !info.IsDir() {
				t.Errorf("%s is not a directory", binDir)
			}
		})
	}
}

func TestNewRootCommand_zordonHomeErrorsCleanly(t *testing.T) {
	explicitHome := filepath.Join(t.TempDir(), "custom-home")

	cases := map[string]struct {
		args     []string
		wantErr  bool
		wantHome string
	}{
		"unset HOME with default home flag": {
			args:    []string{"run", "--socket", "/tmp/alpha.sock"},
			wantErr: true,
		},
		"unset HOME with tilde subpath": {
			args:    []string{"run", "--socket", "/tmp/alpha.sock", "--home", "~/x"},
			wantErr: true,
		},
		"unset HOME with bare tilde": {
			args:    []string{"run", "--socket", "/tmp/alpha.sock", "--home", "~"},
			wantErr: true,
		},
		"unset HOME with explicit absolute home": {
			args:     []string{"run", "--socket", "/tmp/alpha.sock", "--home", explicitHome},
			wantErr:  false,
			wantHome: explicitHome,
		},
	}

	t.Setenv("HOME", "")
	t.Setenv("ZORDON_HOME", "")

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			var called bool
			var gotRC runConfig
			cmd := newRootCommand(func(_ context.Context, rc runConfig) error {
				called = true
				gotRC = rc
				return nil
			})

			err := cmd.ParseAndRun(t.Context(), c.args, ff.WithEnvVarPrefix("ZORDON"))
			if c.wantErr {
				if err == nil {
					t.Fatalf("ParseAndRun(%v) = nil, want error", c.args)
				}
				if called {
					t.Error("runFn must not be invoked when ZordonHome resolution fails")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAndRun(%v): %v", c.args, err)
			}
			if !called {
				t.Fatal("runFn was not invoked")
			}
			if got := gotRC.Home.Path(); got != c.wantHome {
				t.Errorf("runConfig.Home = %q, want %q", got, c.wantHome)
			}
			unlock, err := gotRC.Keychain.TryLockPort(12345)
			if err != nil {
				t.Fatalf("Keychain unusable: %v", err)
			}
			unlock()
		})
	}
}

func TestNewRootCommand_panicsOnNilRunFn(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("newRootCommand(nil) did not panic")
		}
	}()
	_ = newRootCommand(nil)
}

func TestPrepareWorkspace_refusesCommittedExeSymlinkOnFirstCheckout(t *testing.T) {
	ztest.AssertSystem(t)
	outside := t.TempDir()
	repo := initTestGitRepo(t)
	if err := os.Symlink(outside, filepath.Join(repo, "sub")); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "sub")
	runGit(t, repo, "commit", "-q", "-m", "add escaping exe symlink")

	cases := map[string]struct {
		editable bool
	}{
		"clone mode":    {editable: false},
		"worktree mode": {editable: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "workspaces", "feat")
			checkout := filepath.Join(stateDir, "src", "app")
			dest := filepath.Join(checkout, "sub")
			svc := &alphasfile.Service{
				Toolchain: alphasfile.ToolchainGo,
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainGo,
					Src:       repo,
					Exe:       "sub",
					Editable:  c.editable,
				},
				Runtime: &alphasfile.RuntimeConfig{
					Name:     "app",
					Checkout: checkout,
					Dir:      dest,
				},
			}

			var logBuf, wireBuf bytes.Buffer
			log := zlog.New(&logBuf, true)
			stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

			got, err := prepareWorkspace(t.Context(), svc, "app", "feat", t.TempDir(), stateDir, stream, log)
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("first prepareWorkspace() = (%q, %v), want zfs.ErrPathEscape", got, err)
			}
			if !zfs.Exists(filepath.Join(checkout, ".git")) {
				t.Fatalf("checkout %s was not materialized (err=%v); expected post-checkout verification to catch committed symlink", checkout, err)
			}
		})
	}
}

func plantSymlink(t *testing.T, stateDir, linkRel, target string) {
	t.Helper()
	linkPath := filepath.Join(stateDir, linkRel)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}
}

func assertOnlyFile(t *testing.T, dir, wantName string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != wantName {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("dir %s entries = %v, want only [%s]", dir, names, wantName)
	}
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
