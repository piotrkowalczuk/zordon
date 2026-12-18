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

func TestAlphaConfinement_rejectsUncleanedSymlinkDotDot(t *testing.T) {
	outside := t.TempDir()
	outsideSub := filepath.Join(outside, "sub")
	if err := os.MkdirAll(outsideSub, 0o750); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(t.TempDir(), "workspaces", "feat")
	plantSymlink(t, stateDir, filepath.Join("etc", "link"), outsideSub)
	plantSymlink(t, stateDir, filepath.Join("bin", "link"), outsideSub)
	plantSymlink(t, stateDir, filepath.Join("src", "app", "link"), outsideSub)

	var logBuf, wireBuf bytes.Buffer
	log := zlog.New(&logBuf, true)
	stream := newSafeEncoder(protocol.NewEncoder(&wireBuf))

	t.Run("ensureAnchorDirs", func(t *testing.T) {
		uncleanEtc := filepath.Join(stateDir, "etc", "link") + string(filepath.Separator) + filepath.FromSlash("../pwn-etc")
		svc := &alphasfile.Service{
			Toolchain: alphasfile.ToolchainGo,
			Runtime:   &alphasfile.RuntimeConfig{Name: "app", EtcDir: uncleanEtc},
		}
		err := ensureAnchorDirs(stateDir, []*alphasfile.Service{svc}, log)
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("ensureAnchorDirs(%q) = %v, want zfs.ErrPathEscape", uncleanEtc, err)
		}
		if zfs.Exists(filepath.Join(outside, "pwn-etc")) {
			t.Fatal("ensureAnchorDirs created directory outside stateDir via symlink/..")
		}
	})

	t.Run("prepareBuild", func(t *testing.T) {
		uncleanBin := filepath.Join(stateDir, "bin", "link") + string(filepath.Separator) + filepath.FromSlash("../pwn-bin")
		svc := &alphasfile.Service{
			Toolchain: alphasfile.ToolchainGo,
			Package:   &alphasfile.Package{Src: t.TempDir()},
			Runtime:   &alphasfile.RuntimeConfig{Name: "app", BinDir: uncleanBin},
		}
		state := &alphaState{stateDir: stateDir, shutdownCh: make(chan struct{})}
		err := prepareBuild(t.Context(), svc, newServiceCtx("app", "go"), "app", t.TempDir(), false, state, stream, log)
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("prepareBuild(%q) = %v, want zfs.ErrPathEscape", uncleanBin, err)
		}
		if zfs.Exists(filepath.Join(outside, "pwn-bin")) {
			t.Fatal("prepareBuild created bin directory outside stateDir via symlink/..")
		}
	})

	t.Run("verifyCheckoutPaths", func(t *testing.T) {
		checkout := filepath.Join(stateDir, "src", "app")
		uncleanDest := filepath.Join(checkout, "link") + string(filepath.Separator) + filepath.FromSlash("../pwn-exe")
		if _, _, err := verifyCheckoutPaths(stateDir, checkout, uncleanDest); !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("verifyCheckoutPaths(%q) = %v, want zfs.ErrPathEscape", uncleanDest, err)
		}
	})

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", outside, err)
	}
	if len(entries) != 2 || entries[0].Name() != "keep.txt" || entries[1].Name() != "sub" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("outside entries = %v, want [keep.txt sub]", names)
	}
}

func TestNewRootCommand_workspaceEnvEmptyDefaultsAndCLIEmptyRejected(t *testing.T) {
	homeDir := t.TempDir()
	cases := map[string]struct {
		envWS   string
		setEnv  bool
		args    []string
		wantWS  string
		wantSet bool
		wantErr bool
	}{
		"empty ZORDON_WORKSPACE defaults to main": {
			setEnv: true,
			envWS:  "",
			args:   []string{"run", "--socket", "/tmp/a.sock", "--home", homeDir},
			wantWS: "main",
		},
		"named ZORDON_WORKSPACE accepted": {
			setEnv:  true,
			envWS:   "feature",
			args:    []string{"run", "--socket", "/tmp/a.sock", "--home", homeDir},
			wantWS:  "feature",
			wantSet: true,
		},
		"reserved ZORDON_WORKSPACE=MAIN rejected": {
			setEnv:  true,
			envWS:   "MAIN",
			args:    []string{"run", "--socket", "/tmp/a.sock", "--home", homeDir},
			wantErr: true,
		},
		"explicit CLI --workspace empty rejected": {
			args:    []string{"run", "--socket", "/tmp/a.sock", "--home", homeDir, "--workspace", ""},
			wantErr: true,
		},
		"explicit CLI --workspace overrides empty env": {
			setEnv:  true,
			envWS:   "",
			args:    []string{"run", "--socket", "/tmp/a.sock", "--home", homeDir, "--workspace", "feat"},
			wantWS:  "feat",
			wantSet: true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if c.setEnv {
				t.Setenv("ZORDON_WORKSPACE", c.envWS)
			} else {
				t.Setenv("ZORDON_WORKSPACE", "")
			}
			var gotRC runConfig
			var called bool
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
					t.Error("runFn must not be invoked on invalid workspace")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAndRun(%v): %v", c.args, err)
			}
			if !called {
				t.Fatal("runFn was not invoked")
			}
			if gotRC.Workspace.Name() != c.wantWS || gotRC.Workspace.IsSet() != c.wantSet {
				t.Errorf("Workspace = (Name=%q IsSet=%v), want (Name=%q IsSet=%v)",
					gotRC.Workspace.Name(), gotRC.Workspace.IsSet(), c.wantWS, c.wantSet)
			}
		})
	}
}

func TestMaterializeFiles_allowsConfinedRoots(t *testing.T) {
	base := t.TempDir()
	zordonHome := filepath.Join(base, ".zordon")
	parentRoot := filepath.Join(base, "fed")
	projectRoot := filepath.Join(parentRoot, "project")
	stateDir := filepath.Join(projectRoot, "workspaces", "main")
	svcSrc := filepath.Join(projectRoot, "src", "svc1")
	sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
	sockPath := filepath.Join(sockDir, "alpha.sock")

	for _, d := range []string{zordonHome, parentRoot, stateDir, svcSrc, sockDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(parentRoot, "Alphasfile"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	parentVhost := filepath.Join(parentRoot, "workspaces", "main", "etc", "caddy", "conf.d", "httpbin.caddy")
	etcFile := filepath.Join(stateDir, "etc", "app", "app.conf")
	tmpFile := filepath.Join(sockDir, "app.env")
	srcFile := filepath.Join(svcSrc, ".env")

	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Package:   &alphasfile.Package{Src: svcSrc, InPlace: true},
		Runtime: &alphasfile.RuntimeConfig{
			Name:     "svc1",
			Checkout: svcSrc,
			Dir:      svcSrc,
			Files: []*alphasfile.File{
				{Name: "etc", Path: etcFile, Body: "ETC=1\n"},
				{Name: "tmp", Path: tmpFile, Body: "TMP=1\n"},
				{Name: "rel", Path: "cfg/app.yaml", Body: "REL=1\n"},
				{Name: "src", Path: srcFile, Body: "SRC=1\n"},
				{Name: "fed", Path: parentVhost, Body: "FED=1\n"},
			},
		},
	}
	state := &alphaState{
		zordonHome: zordonHome,
		stateDir:   stateDir,
		sockPath:   sockPath,
		shutdownCh: make(chan struct{}),
		config: &alphasfile.Alphasfile{
			Services: []*alphasfile.Service{svc},
		},
	}
	var logBuf bytes.Buffer
	log := zlog.New(&logBuf, true)

	err := materializeFiles([]*alphasfile.Service{svc}, state, log)
	if err != nil {
		t.Fatalf("materializeFiles: %v", err)
	}

	wantContents := map[string]string{
		etcFile:                                 "ETC=1\n",
		tmpFile:                                 "TMP=1\n",
		filepath.Join(stateDir, "cfg/app.yaml"): "REL=1\n",
		srcFile:                                 "SRC=1\n",
		parentVhost:                             "FED=1\n",
	}
	for p, want := range wantContents {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", p, string(got), want)
		}
	}
}

func TestMaterializeFiles_rejectsEscapesAndSymlinks(t *testing.T) {
	t.Run("escapes and invalid targets", func(t *testing.T) {
		cases := map[string]struct {
			pathKind string
			wantErr  error
		}{
			"empty path":                        {pathKind: "empty", wantErr: zfs.ErrEmptyPath},
			"outside absolute path":             {pathKind: "outside", wantErr: zfs.ErrPathEscape},
			"tilde home path":                   {pathKind: "tilde", wantErr: zfs.ErrPathEscape},
			"relative dotdot escape":            {pathKind: "rel_escape", wantErr: zfs.ErrPathEscape},
			"nested relative dotdot escape":     {pathKind: "rel_nested_escape", wantErr: zfs.ErrPathEscape},
			"equals stateDir":                   {pathKind: "state_root", wantErr: zfs.ErrPathEscape},
			"equals tmpDir":                     {pathKind: "tmp_root", wantErr: zfs.ErrPathEscape},
			"symlink dir escapes stateDir":      {pathKind: "symlink_dir", wantErr: zfs.ErrPathEscape},
			"uncleaned symlink dotdot":          {pathKind: "symlink_dotdot", wantErr: zfs.ErrPathEscape},
			"trailing symlink at target":        {pathKind: "trailing_symlink", wantErr: zfs.ErrPathEscape},
			"socket in /tmp does not open /tmp": {pathKind: "raw_tmp", wantErr: zfs.ErrPathEscape},
			"forged in-place outside root":      {pathKind: "forged_inplace", wantErr: zfs.ErrPathEscape},
			"parent outside zordonHome bound":   {pathKind: "unbounded_parent", wantErr: zfs.ErrPathEscape},
			"no configured roots fails closed":  {pathKind: "no_roots", wantErr: zfs.ErrPathEscape},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				base := t.TempDir()
				outside := t.TempDir()
				outsideSub := filepath.Join(outside, "sub")
				if err := os.MkdirAll(outsideSub, 0o750); err != nil {
					t.Fatal(err)
				}
				sentinel := filepath.Join(outside, "keep.txt")
				if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}

				zordonHome := filepath.Join(base, "home", ".zordon")
				projRoot := filepath.Join(base, "outside-bound", "proj")
				stateDir := filepath.Join(projRoot, "workspaces", "main")
				sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
				sockPath := filepath.Join(sockDir, "alpha.sock")
				for _, d := range []string{zordonHome, filepath.Join(stateDir, "etc", "app"), sockDir} {
					if err := os.MkdirAll(d, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(base, "outside-bound", "Alphasfile"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}

				state := &alphaState{
					zordonHome: zordonHome,
					stateDir:   stateDir,
					sockPath:   sockPath,
					shutdownCh: make(chan struct{}),
					config: &alphasfile.Alphasfile{
						Services: []*alphasfile.Service{{
							Toolchain: alphasfile.ToolchainGo,
							Package:   &alphasfile.Package{Src: outside, InPlace: true},
							Runtime:   &alphasfile.RuntimeConfig{Name: "forged", Checkout: outside, Dir: outside},
						}},
					},
				}

				inStateVictim := filepath.Join(stateDir, "etc", "app", "victim.conf")
				if err := os.WriteFile(inStateVictim, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}

				var target string
				switch c.pathKind {
				case "empty":
					target = ""
				case "outside":
					target = filepath.Join(outside, "pwn.conf")
				case "tilde":
					target = "~/.ssh/authorized_keys"
				case "rel_escape":
					target = "../pwn.conf"
				case "rel_nested_escape":
					target = "etc/../../pwn.conf"
				case "state_root":
					target = stateDir
				case "tmp_root":
					target = sockDir
				case "symlink_dir":
					plantSymlink(t, stateDir, filepath.Join("etc", "link"), outsideSub)
					target = filepath.Join(stateDir, "etc", "link", "pwn.conf")
				case "symlink_dotdot":
					plantSymlink(t, stateDir, filepath.Join("etc", "link"), outsideSub)
					target = filepath.Join(stateDir, "etc", "link") + string(filepath.Separator) + filepath.FromSlash("../pwn.conf")
				case "trailing_symlink":
					plantSymlink(t, stateDir, filepath.Join("etc", "app", "link.conf"), inStateVictim)
					target = filepath.Join(stateDir, "etc", "app", "link.conf")
				case "raw_tmp":
					state.sockPath = "/tmp/alpha.sock"
					target = "/tmp/zordon-escape-test.conf"
				case "forged_inplace":
					target = filepath.Join(outside, "pwn.conf")
				case "unbounded_parent":
					target = filepath.Join(base, "outside-bound", "workspaces", "main", "etc", "caddy", "pwn.caddy")
				case "no_roots":
					state = &alphaState{shutdownCh: make(chan struct{})}
					target = filepath.Join(outside, "pwn.conf")
				}

				var logBuf bytes.Buffer
				log := zlog.New(&logBuf, true)
				svc := &alphasfile.Service{
					Toolchain: alphasfile.ToolchainGo,
					Package:   &alphasfile.Package{Src: outside, InPlace: true},
					Runtime: &alphasfile.RuntimeConfig{
						Name:     "forged",
						Checkout: outside,
						Dir:      outside,
						Files:    []*alphasfile.File{{Name: "bad", Path: target, Body: "pwned"}},
					},
				}
				err := materializeFiles([]*alphasfile.Service{svc}, state, log)
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("materializeFiles(%q) error = %v, want errors.Is(_, %v)", target, err, c.wantErr)
				}

				gotVictim, err := os.ReadFile(inStateVictim)
				if err != nil || string(gotVictim) != "untouched" {
					t.Errorf("in-state victim modified: (%q, %v)", string(gotVictim), err)
				}
				entries, err := os.ReadDir(outside)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 2 || entries[0].Name() != "keep.txt" || entries[1].Name() != "sub" {
					t.Errorf("outside directory was modified: %v", entries)
				}
			})
		}
	})

	t.Run("existing directory target rejected", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "workspaces", "main")
		dirTarget := filepath.Join(stateDir, "etc", "app", "existing-dir")
		if err := os.MkdirAll(dirTarget, 0o750); err != nil {
			t.Fatal(err)
		}
		state := &alphaState{stateDir: stateDir, shutdownCh: make(chan struct{})}
		var logBuf bytes.Buffer
		err := materializeFiles(localFileServices(&alphasfile.File{Name: "dir", Path: dirTarget, Body: "x"}), state, zlog.New(&logBuf, true))
		if err == nil {
			t.Fatal("materializeFiles(existing dir) = nil; want error")
		}
	})

	t.Run("all-or-nothing pre-validation writes nothing on batch error", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "workspaces", "main")
		outside := t.TempDir()
		goodPath := filepath.Join(stateDir, "etc", "app", "good.conf")
		badPath := filepath.Join(outside, "bad.conf")
		state := &alphaState{stateDir: stateDir, shutdownCh: make(chan struct{})}
		var logBuf bytes.Buffer

		err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "good", Path: goodPath, Body: "GOOD=1\n"},
			&alphasfile.File{Name: "bad", Path: badPath, Body: "BAD=1\n"},
		), state, zlog.New(&logBuf, true))
		if !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("materializeFiles error = %v, want zfs.ErrPathEscape", err)
		}
		if zfs.Exists(goodPath) {
			t.Fatalf("good file %s was written despite later invalid file in batch", goodPath)
		}
		if zfs.Exists(badPath) {
			t.Fatalf("bad file %s was written", badPath)
		}
	})
}

func TestRemoveWrittenFiles_skipsSymlinkAndNonRegular(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "workspaces", "main")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("ORIG=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	symPath := filepath.Join(stateDir, "etc", "app", "sym.env")
	dirPath := filepath.Join(stateDir, "etc", "app", "dir.env")
	state := &alphaState{stateDir: stateDir, shutdownCh: make(chan struct{})}
	var logBuf bytes.Buffer
	log := zlog.New(&logBuf, true)

	if err := materializeFiles(localFileServices(
		&alphasfile.File{Name: "sym", Path: symPath, Body: "ORIG=1\n"},
		&alphasfile.File{Name: "dir", Path: dirPath, Body: "ORIG=1\n"},
	), state, log); err != nil {
		t.Fatalf("materializeFiles: %v", err)
	}

	// Replace the written regular files with a symlink and a directory before shutdown.
	if err := os.Remove(symPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, symPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dirPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}

	state.shutdownAll(log)

	if fi, err := os.Lstat(symPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink at %s was removed or altered: (%v, %v)", symPath, fi, err)
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "ORIG=1\n" {
		t.Errorf("symlink target victim was modified or deleted: (%q, %v)", string(got), err)
	}
	if fi, err := os.Lstat(dirPath); err != nil || !fi.IsDir() {
		t.Errorf("directory at %s was removed or altered: (%v, %v)", dirPath, fi, err)
	}
}

func TestRemoveWrittenFiles_sameInodeAndTOCTOU(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "workspaces", "main")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("ORIG=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	untouchedPath := filepath.Join(stateDir, "etc", "app", "untouched.env")
	replacedSameBytesPath := filepath.Join(stateDir, "etc", "app", "replaced.env")
	symPath := filepath.Join(stateDir, "etc", "app", "sym.env")
	fifoPath := filepath.Join(stateDir, "etc", "app", "fifo.env")

	state := &alphaState{stateDir: stateDir, shutdownCh: make(chan struct{})}
	var logBuf bytes.Buffer
	log := zlog.New(&logBuf, true)

	if err := materializeFiles(localFileServices(
		&alphasfile.File{Name: "untouched", Path: untouchedPath, Body: "ORIG=1\n"},
		&alphasfile.File{Name: "replaced", Path: replacedSameBytesPath, Body: "ORIG=1\n"},
		&alphasfile.File{Name: "sym", Path: symPath, Body: "ORIG=1\n"},
		&alphasfile.File{Name: "fifo", Path: fifoPath, Body: "ORIG=1\n"},
	), state, log); err != nil {
		t.Fatalf("materializeFiles: %v", err)
	}

	// Atomically replace with a distinct inode containing identical bytes.
	tmpSwap := filepath.Join(filepath.Dir(replacedSameBytesPath), "swap.tmp")
	if err := os.WriteFile(tmpSwap, []byte("ORIG=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpSwap, replacedSameBytesPath); err != nil {
		t.Fatal(err)
	}

	// Replace with symlink to outside file carrying identical bytes.
	if err := os.Remove(symPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, symPath); err != nil {
		t.Fatal(err)
	}

	// Replace with a writerless FIFO (must not hang or delete).
	if err := os.Remove(fifoPath); err != nil {
		t.Fatal(err)
	}
	mustMkfifoAlpha(t, fifoPath)

	state.shutdownAll(log)

	if _, err := os.Lstat(untouchedPath); !os.IsNotExist(err) {
		t.Errorf("untouched file %s still exists: err=%v", untouchedPath, err)
	}
	if got, err := os.ReadFile(replacedSameBytesPath); err != nil || string(got) != "ORIG=1\n" {
		t.Errorf("replaced-same-bytes file %s was removed or altered: (%q, %v)", replacedSameBytesPath, string(got), err)
	}
	if fi, err := os.Lstat(symPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink at %s was removed or altered: (%v, %v)", symPath, fi, err)
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "ORIG=1\n" {
		t.Errorf("symlink victim %s was modified or deleted: (%q, %v)", victim, string(got), err)
	}
	if fi, err := os.Lstat(fifoPath); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("FIFO at %s was removed or altered: (%v, %v)", fifoPath, fi, err)
	}
}

func TestMaterializeFiles_federationSymlinkedHomeAndProjectRoot(t *testing.T) {
	t.Run("symlinked home and projectRoot allow real physical parents", func(t *testing.T) {
		cases := map[string]struct {
			symlinkHome bool
			symlinkProj bool
		}{
			"symlinked ZORDON_HOME": {symlinkHome: true},
			"symlinked projectRoot": {symlinkProj: true},
			"both symlinked":        {symlinkHome: true, symlinkProj: true},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				base := t.TempDir()
				sandbox := filepath.Join(base, "sandbox")
				realHome := filepath.Join(sandbox, ".zordon")
				orgB := filepath.Join(sandbox, "orgB")
				appDir := filepath.Join(orgB, "app")
				links := filepath.Join(base, "links")
				for _, d := range []string{realHome, appDir, links} {
					if err := os.MkdirAll(d, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(realHome, "Alphasfile"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(orgB, "Alphasfile"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(links, "Alphasfile"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}

				homeLink := filepath.Join(links, "home")
				if err := os.Symlink(realHome, homeLink); err != nil {
					t.Fatal(err)
				}
				appLink := filepath.Join(links, "app")
				if err := os.Symlink(appDir, appLink); err != nil {
					t.Fatal(err)
				}

				zordonHome := realHome
				if c.symlinkHome {
					zordonHome = homeLink
				}
				projRoot := appDir
				if c.symlinkProj {
					projRoot = appLink
				}
				stateDir := filepath.Join(projRoot, "workspaces", "main")
				if err := os.MkdirAll(stateDir, 0o750); err != nil {
					t.Fatal(err)
				}

				realOrgB, err := zfs.EvalExisting(orgB)
				if err != nil {
					t.Fatal(err)
				}
				realOrgBTarget := filepath.Join(realOrgB, "workspaces", "main", "etc", "caddy", "app.caddy")
				globalTarget := filepath.Join(zordonHome, "workspaces", "main", "etc", "global", "g.conf")

				state := &alphaState{
					zordonHome: zordonHome,
					stateDir:   stateDir,
					shutdownCh: make(chan struct{}),
				}
				var logBuf bytes.Buffer
				if err := materializeFiles(localFileServices(
					&alphasfile.File{Name: "orgB", Path: realOrgBTarget, Body: "ORGB=1\n"},
					&alphasfile.File{Name: "global", Path: globalTarget, Body: "GLOBAL=1\n"},
				), state, zlog.New(&logBuf, true)); err != nil {
					t.Fatalf("materializeFiles: %v", err)
				}
				for p, want := range map[string]string{realOrgBTarget: "ORGB=1\n", globalTarget: "GLOBAL=1\n"} {
					got, err := os.ReadFile(p)
					if err != nil || string(got) != want {
						t.Errorf("read %s = (%q, %v), want %q", p, string(got), err, want)
					}
				}

				linksTarget := filepath.Join(links, "workspaces", "main", "etc", "caddy", "pwn.caddy")
				if err := materializeFiles(localFileServices(
					&alphasfile.File{Name: "links", Path: linksTarget, Body: "NO\n"},
				), state, zlog.New(&logBuf, true)); !errors.Is(err, zfs.ErrPathEscape) {
					t.Fatalf("materializeFiles(links ancestor) = %v, want zfs.ErrPathEscape", err)
				}
			})
		}
	})

	t.Run("lexical-impostor projectRoot allows physical orgB and denies lexical orgA", func(t *testing.T) {
		base := t.TempDir()
		sandbox := filepath.Join(base, "sandbox")
		zordonHome := filepath.Join(sandbox, ".zordon")
		orgA := filepath.Join(sandbox, "orgA")
		orgB := filepath.Join(sandbox, "orgB")
		appDir := filepath.Join(orgB, "app")
		for _, d := range []string{zordonHome, orgA, appDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(orgA, "Alphasfile"), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(orgB, "Alphasfile"), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}

		appLink := filepath.Join(orgA, "app-link")
		if err := os.Symlink(appDir, appLink); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(appLink, "workspaces", "main")
		if err := os.MkdirAll(stateDir, 0o750); err != nil {
			t.Fatal(err)
		}

		state := &alphaState{
			zordonHome: zordonHome,
			stateDir:   stateDir,
			shutdownCh: make(chan struct{}),
		}
		var logBuf bytes.Buffer
		log := zlog.New(&logBuf, true)

		orgBTarget := filepath.Join(orgB, "workspaces", "main", "etc", "caddy", "ok.caddy")
		if err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "orgB", Path: orgBTarget, Body: "OK=1\n"},
		), state, log); err != nil {
			t.Fatalf("materializeFiles(real physical parent orgB): %v", err)
		}

		orgATarget := filepath.Join(orgA, "workspaces", "main", "etc", "caddy", "pwn.caddy")
		if err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "orgA", Path: orgATarget, Body: "NO\n"},
		), state, log); !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("materializeFiles(lexical impostor orgA) = %v, want zfs.ErrPathEscape", err)
		}
		if zfs.Exists(orgATarget) {
			t.Fatalf("impostor parent target %s was created", orgATarget)
		}
	})
}

func TestMaterializeFiles_rejectsWorldWritableFederationParents(t *testing.T) {
	cases := map[string]struct {
		dirMode       os.FileMode
		fileMode      os.FileMode
		global        bool
		symlinkTarget bool
	}{
		"world-writable parent dir 0777": {
			dirMode:  0o777,
			fileMode: 0o644,
		},
		"sticky world-writable parent dir 1777": {
			dirMode:  os.ModeSticky | 0o777,
			fileMode: 0o644,
		},
		"world-writable parent Alphasfile 0666": {
			dirMode:  0o755,
			fileMode: 0o666,
		},
		"symlinked parent Alphasfile in world-writable dir": {
			dirMode:       0o755,
			fileMode:      0o644,
			symlinkTarget: true,
		},
		"world-writable global home dir 0777": {
			dirMode:  0o777,
			fileMode: 0o644,
			global:   true,
		},
		"world-writable global Alphasfile 0666": {
			dirMode:  0o755,
			fileMode: 0o666,
			global:   true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			base := t.TempDir()
			zordonHome := filepath.Join(base, ".zordon")
			parentDir := filepath.Join(base, "org")
			projDir := filepath.Join(parentDir, "app")
			stateDir := filepath.Join(projDir, "workspaces", "main")
			for _, d := range []string{zordonHome, stateDir} {
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
			}

			targetDir := parentDir
			if c.global {
				targetDir = zordonHome
			}
			afPath := filepath.Join(targetDir, "Alphasfile")
			if c.symlinkTarget {
				wwDir := filepath.Join(base, "ww-target")
				if err := os.MkdirAll(wwDir, 0o755); err != nil {
					t.Fatal(err)
				}
				realAF := filepath.Join(wwDir, "Alphasfile")
				if err := os.WriteFile(realAF, []byte(""), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(wwDir, 0o777); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(wwDir, 0o700) })
				if err := os.Symlink(realAF, afPath); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(afPath, []byte(""), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(afPath, c.fileMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(targetDir, c.dirMode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = os.Chmod(targetDir, 0o700)
					_ = os.Chmod(afPath, 0o600)
				})
			}

			target := filepath.Join(targetDir, "workspaces", "main", "etc", "caddy", "pwn.caddy")
			state := &alphaState{
				zordonHome: zordonHome,
				stateDir:   stateDir,
				shutdownCh: make(chan struct{}),
			}
			var logBuf bytes.Buffer
			err := materializeFiles(localFileServices(
				&alphasfile.File{Name: "pwn", Path: target, Body: "NO\n"},
			), state, zlog.New(&logBuf, true))
			if !errors.Is(err, zfs.ErrPathEscape) {
				t.Fatalf("materializeFiles(%s) = %v, want zfs.ErrPathEscape", hint, err)
			}
			if zfs.Exists(target) {
				t.Fatalf("target %s was written under untrusted federation parent", target)
			}
		})
	}
}

func TestMaterializeFiles_rejectsSiblingInPlaceCheckout(t *testing.T) {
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

	state := &alphaState{
		zordonHome: filepath.Join(base, ".zordon"),
		stateDir:   stateDir,
		shutdownCh: make(chan struct{}),
	}
	var logBuf bytes.Buffer
	log := zlog.New(&logBuf, true)

	siblingTarget := filepath.Join(siblingDir, ".env")
	siblingSvc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Package:   &alphasfile.Package{Src: siblingDir, InPlace: true},
		Runtime: &alphasfile.RuntimeConfig{
			Name:     "api",
			Checkout: siblingDir,
			Dir:      siblingDir,
			Files:    []*alphasfile.File{{Name: "env", Path: siblingTarget, Body: "NO=1\n"}},
		},
	}
	if err := materializeFiles([]*alphasfile.Service{siblingSvc}, state, log); !errors.Is(err, zfs.ErrPathEscape) {
		t.Fatalf("materializeFiles(sibling checkout) = %v, want zfs.ErrPathEscape", err)
	}
	if zfs.Exists(siblingTarget) {
		t.Fatalf("sibling target %s was created", siblingTarget)
	}

	inProjTarget := filepath.Join(inProjDir, ".env")
	inProjSvc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Package:   &alphasfile.Package{Src: inProjDir, InPlace: true},
		Runtime: &alphasfile.RuntimeConfig{
			Name:     "sub",
			Checkout: inProjDir,
			Dir:      inProjDir,
			Files:    []*alphasfile.File{{Name: "env", Path: inProjTarget, Body: "OK=1\n"}},
		},
	}
	if err := materializeFiles([]*alphasfile.Service{inProjSvc}, state, log); err != nil {
		t.Fatalf("materializeFiles(in-project checkout): %v", err)
	}
	got, err := os.ReadFile(inProjTarget)
	if err != nil || string(got) != "OK=1\n" {
		t.Errorf("read %s = (%q, %v), want OK=1\\n", inProjTarget, string(got), err)
	}
}

func TestMaterializeFiles_confinedServicePerServiceIsolation(t *testing.T) {
	t.Run("confined service allowed in own etc, var, tmp, and relative under own etc", func(t *testing.T) {
		base := t.TempDir()
		projectRoot := filepath.Join(base, "proj")
		stateDir := filepath.Join(projectRoot, "workspaces", "main")
		sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
		sockPath := filepath.Join(sockDir, "alpha.sock")
		for _, d := range []string{stateDir, sockDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}

		etcFile := filepath.Join(stateDir, "etc", "web", "web", "web", "web.conf")
		varFile := filepath.Join(stateDir, "var", "web", "web", "web", "state.db")
		tmpFile := filepath.Join(sockDir, "services", "web", "web", "web", "web.env")
		relWant := filepath.Join(stateDir, "etc", "web", "web", "web", "cfg", "web.yaml")

		svc := &alphasfile.Service{
			Toolchain: alphasfile.ToolchainGo,
			Module:    "web/web",
			Confined:  true,
			Runtime: &alphasfile.RuntimeConfig{
				Name:   "web",
				EtcDir: filepath.Join(stateDir, "etc", "web", "web", "web"),
				VarDir: filepath.Join(stateDir, "var", "web", "web", "web"),
				Files: []*alphasfile.File{
					{Name: "etc", Path: etcFile, Body: "ETC=1\n"},
					{Name: "var", Path: varFile, Body: "VAR=1\n"},
					{Name: "tmp", Path: tmpFile, Body: "TMP=1\n"},
					{Name: "rel", Path: "cfg/web.yaml", Body: "REL=1\n"},
				},
			},
		}
		state := &alphaState{
			zordonHome: filepath.Join(base, ".zordon"),
			stateDir:   stateDir,
			sockPath:   sockPath,
			shutdownCh: make(chan struct{}),
		}
		var logBuf bytes.Buffer
		if err := materializeFiles([]*alphasfile.Service{svc}, state, zlog.New(&logBuf, true)); err != nil {
			t.Fatalf("materializeFiles(confined valid): %v", err)
		}

		for p, want := range map[string]string{
			etcFile: "ETC=1\n",
			varFile: "VAR=1\n",
			tmpFile: "TMP=1\n",
			relWant: "REL=1\n",
		} {
			got, err := os.ReadFile(p)
			if err != nil || string(got) != want {
				t.Errorf("read %s = (%q, %v), want %q", p, string(got), err, want)
			}
		}
	})

	t.Run("confined service rejected outside its own etc, var, and tmp", func(t *testing.T) {
		cases := map[string]struct {
			kind    string
			svcName string
			module  string
		}{
			"state bin overwrite":          {kind: "state_bin", module: "web/web", svcName: "web"},
			"state workspace envrc":        {kind: "state_envrc", module: "web/web", svcName: "web"},
			"state src overwrite":          {kind: "state_src", module: "web/web", svcName: "web"},
			"peer etc dir":                 {kind: "peer_etc", module: "web/web", svcName: "web"},
			"peer var dir":                 {kind: "peer_var", module: "web/web", svcName: "web"},
			"alpha socket":                 {kind: "alpha_sock", module: "web/web", svcName: "web"},
			"shared tmp root":              {kind: "shared_tmp", module: "web/web", svcName: "web"},
			"peer tmp dir":                 {kind: "peer_tmp", module: "web/web", svcName: "web"},
			"parent federation anchor":     {kind: "parent_fed", module: "web/web", svcName: "web"},
			"forged in-place project file": {kind: "forged_inplace", module: "web/web", svcName: "web"},
			"relative dotdot escape":       {kind: "rel_escape", module: "web/web", svcName: "web"},
			"forged dotdot service name":   {kind: "forged_name", module: "web", svcName: "../peer"},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				base := t.TempDir()
				zordonHome := filepath.Join(base, ".zordon")
				parentDir := filepath.Join(base, "fed")
				projectRoot := filepath.Join(parentDir, "proj")
				stateDir := filepath.Join(projectRoot, "workspaces", "main")
				inProjSrc := filepath.Join(projectRoot, "src", "local")
				sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
				sockPath := filepath.Join(sockDir, "alpha.sock")
				for _, d := range []string{zordonHome, stateDir, inProjSrc, sockDir} {
					if err := os.MkdirAll(d, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(parentDir, "Alphasfile"), []byte(""), 0o600); err != nil {
					t.Fatal(err)
				}

				var target string
				switch c.kind {
				case "state_bin":
					target = filepath.Join(stateDir, "bin", "local-svc")
				case "state_envrc":
					target = filepath.Join(stateDir, ".envrc")
				case "state_src":
					target = filepath.Join(stateDir, "src", "local-svc", "main.go")
				case "peer_etc":
					target = filepath.Join(stateDir, "etc", "peer", "evil.conf")
				case "peer_var":
					target = filepath.Join(stateDir, "var", "peer", "evil.db")
				case "alpha_sock":
					target = sockPath
				case "shared_tmp":
					target = filepath.Join(sockDir, "evil.env")
				case "peer_tmp":
					target = filepath.Join(sockDir, "services", "peer", "evil.env")
				case "parent_fed":
					target = filepath.Join(parentDir, "workspaces", "main", "etc", "caddy", "evil.caddy")
				case "forged_inplace":
					target = filepath.Join(inProjSrc, ".env")
				case "rel_escape":
					target = "../peer/evil.conf"
				case "forged_name":
					target = filepath.Join(stateDir, "etc", "peer", "evil.conf")
				}

				svc := &alphasfile.Service{
					Toolchain: alphasfile.ToolchainGo,
					Module:    c.module,
					Confined:  true,
					Package:   &alphasfile.Package{Src: inProjSrc, InPlace: true},
					Runtime: &alphasfile.RuntimeConfig{
						Name:     c.svcName,
						Checkout: inProjSrc,
						Dir:      inProjSrc,
						EtcDir:   stateDir,
						VarDir:   stateDir,
						Files:    []*alphasfile.File{{Name: "evil", Path: target, Body: "pwned"}},
					},
				}
				state := &alphaState{
					zordonHome: zordonHome,
					stateDir:   stateDir,
					sockPath:   sockPath,
					shutdownCh: make(chan struct{}),
				}
				var logBuf bytes.Buffer
				err := materializeFiles([]*alphasfile.Service{svc}, state, zlog.New(&logBuf, true))
				if !errors.Is(err, zfs.ErrPathEscape) {
					t.Fatalf("materializeFiles(%s) = %v, want zfs.ErrPathEscape", hint, err)
				}
				if filepath.IsAbs(target) && zfs.Exists(target) {
					t.Fatalf("confined service wrote disallowed target %s", target)
				}
			})
		}
	})

	t.Run("local service cannot overwrite alpha.sock", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "workspaces", "main")
		sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
		sockPath := filepath.Join(sockDir, "alpha.sock")
		for _, d := range []string{stateDir, sockDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		state := &alphaState{
			stateDir:   stateDir,
			sockPath:   sockPath,
			shutdownCh: make(chan struct{}),
		}
		var logBuf bytes.Buffer
		err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "sock", Path: sockPath, Body: "pwned"},
		), state, zlog.New(&logBuf, true))
		if !errors.Is(err, zfs.ErrDeniedPath) {
			t.Fatalf("materializeFiles(alpha.sock) = %v, want zfs.ErrDeniedPath", err)
		}
		if zfs.Exists(sockPath) {
			t.Fatalf("alpha.sock target %s was created", sockPath)
		}
	})
}

func TestEnsureConfinedTmpDirs_createsAndConfines(t *testing.T) {
	sockDir := filepath.Join(t.TempDir(), "zordon-abcd1234ef567890")
	sockPath := filepath.Join(sockDir, "alpha.sock")
	if err := os.MkdirAll(sockDir, 0o750); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	log := zlog.New(&logBuf, true)
	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Module:    "web/web",
		Confined:  true,
		Runtime:   &alphasfile.RuntimeConfig{Name: "web"},
	}
	if err := ensureConfinedTmpDirs(sockPath, []*alphasfile.Service{svc}, log); err != nil {
		t.Fatalf("ensureConfinedTmpDirs: %v", err)
	}
	wantDir := filepath.Join(sockDir, "services", "web", "web", "web")
	info, err := os.Stat(wantDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("confined tmp dir %s missing: (%v, %v)", wantDir, info, err)
	}

	outside := t.TempDir()
	escapeSockDir := filepath.Join(t.TempDir(), "zordon-escape12345678")
	if err := os.MkdirAll(escapeSockDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(escapeSockDir, "services")); err != nil {
		t.Fatal(err)
	}
	err = ensureConfinedTmpDirs(filepath.Join(escapeSockDir, "alpha.sock"), []*alphasfile.Service{svc}, log)
	if !errors.Is(err, zfs.ErrPathEscape) {
		t.Fatalf("ensureConfinedTmpDirs(symlink escape) = %v, want zfs.ErrPathEscape", err)
	}
}

func TestMaterializeFiles_symlinkedRootValidation(t *testing.T) {
	t.Run("allows symlinked stateDir pointing to safe directory", func(t *testing.T) {
		base := t.TempDir()
		realState := filepath.Join(base, "real-state")
		if err := os.MkdirAll(realState, 0o750); err != nil {
			t.Fatal(err)
		}
		stateLink := filepath.Join(base, "state-link")
		if err := os.Symlink(realState, stateLink); err != nil {
			t.Fatal(err)
		}
		state := &alphaState{
			stateDir:   stateLink,
			shutdownCh: make(chan struct{}),
		}
		var logBuf bytes.Buffer
		absTarget := filepath.Join(stateLink, "etc", "app", "abs.conf")
		if err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "rel", Path: "etc/app/rel.conf", Body: "REL=1\n"},
			&alphasfile.File{Name: "abs", Path: absTarget, Body: "ABS=1\n"},
		), state, zlog.New(&logBuf, true)); err != nil {
			t.Fatalf("materializeFiles(safe symlinked stateDir): %v", err)
		}
		for _, p := range []string{filepath.Join(realState, "etc", "app", "rel.conf"), filepath.Join(realState, "etc", "app", "abs.conf")} {
			if !zfs.Exists(p) {
				t.Errorf("expected materialized file %s to exist", p)
			}
		}
	})

	t.Run("rejects unsafe symlinked stateDir targets", func(t *testing.T) {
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
			target string
		}{
			"symlink to /tmp":         {target: "/tmp"},
			"symlink to /":            {target: "/"},
			"symlink to 0777 dir":     {target: wwDir},
			"symlink to sticky dir":   {target: stickyDir},
			"symlink to regular file": {target: regFile},
			"dangling symlink":        {target: filepath.Join(base, "missing")},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				link := filepath.Join(t.TempDir(), "state-link")
				if err := os.Symlink(c.target, link); err != nil {
					t.Fatal(err)
				}
				state := &alphaState{
					stateDir:   link,
					shutdownCh: make(chan struct{}),
				}
				var logBuf bytes.Buffer
				log := zlog.New(&logBuf, true)

				if err := materializeFiles(localFileServices(
					&alphasfile.File{Name: "rel", Path: "pwn.conf", Body: "NO\n"},
				), state, log); !errors.Is(err, zfs.ErrPathEscape) {
					t.Fatalf("materializeFiles(relative, %s) = %v, want zfs.ErrPathEscape", hint, err)
				}
				absTarget := filepath.Join(link, "pwn-abs.conf")
				if err := materializeFiles(localFileServices(
					&alphasfile.File{Name: "abs", Path: absTarget, Body: "NO\n"},
				), state, log); !errors.Is(err, zfs.ErrPathEscape) {
					t.Fatalf("materializeFiles(absolute, %s) = %v, want zfs.ErrPathEscape", hint, err)
				}
			})
		}
	})

	t.Run("rejects unsafe symlinked sockPath parent dir", func(t *testing.T) {
		base := t.TempDir()
		safeState := filepath.Join(base, "state")
		wwDir := filepath.Join(base, "ww")
		if err := os.MkdirAll(safeState, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wwDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wwDir, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(wwDir, 0o700) })

		sockDirLink := filepath.Join(base, "sock-dir")
		if err := os.Symlink(wwDir, sockDirLink); err != nil {
			t.Fatal(err)
		}
		state := &alphaState{
			stateDir:   safeState,
			sockPath:   filepath.Join(sockDirLink, "alpha.sock"),
			shutdownCh: make(chan struct{}),
		}
		var logBuf bytes.Buffer
		target := filepath.Join(sockDirLink, "pwn.conf")
		if err := materializeFiles(localFileServices(
			&alphasfile.File{Name: "pwn", Path: target, Body: "NO\n"},
		), state, zlog.New(&logBuf, true)); !errors.Is(err, zfs.ErrPathEscape) {
			t.Fatalf("materializeFiles(0777 symlink sockDir) = %v, want zfs.ErrPathEscape", err)
		}
	})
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
