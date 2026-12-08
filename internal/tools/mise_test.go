package tools

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/zenv"
)

// ResolveDataDir is the only piece of the package that's pure-Go (no
// subprocess) and the most important to lock in: it expresses the
// federation-like walk-up that lets agent-installed local overrides
// shadow the global cache.

func TestResolveDataDir_walkUpFindsNearestExisting(t *testing.T) {
	home := realTempDir(t)
	project := filepath.Join(home, "work", "proj")
	deep := filepath.Join(project, "sub", "deeper")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}

	// Place a "go 1.25" install at project root only.
	mustMkdir(t, filepath.Join(project, ".zordon", "toolchain", "installs", "go", "1.25.6"))

	got := ResolveDataDir(deep, filepath.Join(home, ".zordon", "toolchain"), "go", "1.25.6")
	want := filepath.Join(project, ".zordon", "toolchain")
	if got != want {
		t.Errorf("ResolveDataDir = %s; want project-level %s", got, want)
	}
}

func TestResolveDataDir_innerOverridesOuter(t *testing.T) {
	// Two levels of override: home has 1.25.6, project also has 1.25.6.
	// The closer (project) wins.
	home := realTempDir(t)
	project := filepath.Join(home, "work", "proj")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(home, ".zordon", "toolchain", "installs", "go", "1.25.6"))
	mustMkdir(t, filepath.Join(project, ".zordon", "toolchain", "installs", "go", "1.25.6"))

	got := ResolveDataDir(project, filepath.Join(home, ".zordon", "toolchain"), "go", "1.25.6")
	want := filepath.Join(project, ".zordon", "toolchain")
	if got != want {
		t.Errorf("ResolveDataDir = %s; want closest %s", got, want)
	}
}

func TestResolveDataDir_noInstallReturnsHomeDefault(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "work", "proj")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	// Nothing pre-installed anywhere.
	defaultDD := filepath.Join(home, ".zordon", "toolchain")
	got := ResolveDataDir(project, defaultDD, "go", "1.25.6")
	if got != defaultDD {
		t.Errorf("ResolveDataDir = %s; want defaultDataDir %s", got, defaultDD)
	}
}

func TestResolveDataDir_versionSpecific(t *testing.T) {
	// 1.25.6 installed at project, 1.26.0 NOT installed. Resolving
	// 1.26.0 must skip the 1.25.6 directory and fall back to default.
	home := t.TempDir()
	project := filepath.Join(home, "work", "proj")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(project, ".zordon", "toolchain", "installs", "go", "1.25.6"))

	defaultDD := filepath.Join(home, ".zordon", "toolchain")
	got := ResolveDataDir(project, defaultDD, "go", "1.26.0")
	want := defaultDD
	if got != want {
		t.Errorf("ResolveDataDir for 1.26.0 = %s; want home default %s "+
			"(local 1.25.6 must not match)", got, want)
	}
}

// REGRESSION: with `from` pointing at a test-cache dir, walk-up MUST
// NOT escape past defaultDataDir's parent. Without the bound, a real
// install in the developer's `~/.zordon/toolchain/installs/<tool>/<ver>`
// would be found by the walk and silently reused — tests would
// pollute the developer's actual zordon install.
//
// Simulated layout (no real ~/.zordon needed): a user-home variant
// further up the tree must not be reached from below the bound.
func TestResolveDataDir_doesNotLeakAboveDefaultDataDir(t *testing.T) {
	// Simulated layout:
	//   <tmp>/userhome/.zordon/toolchain/installs/go/1.25.6  ← shouldn't be found
	//   <tmp>/userhome/projects/repo/.zordon/                ← bound (defaultDataDir's parent)
	//                  /toolchain                            ← defaultDataDir
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "userhome")
	repo := filepath.Join(userHome, "projects", "repo")
	testCache := filepath.Join(repo, ".zordon")
	if err := os.MkdirAll(testCache, 0o755); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(userHome, ".zordon", "toolchain", "installs", "go", "1.25.6"))

	defaultDD := filepath.Join(testCache, "toolchain")
	got := ResolveDataDir(testCache, defaultDD, "go", "1.25.6")
	if got != defaultDD {
		t.Errorf("walk-up leaked above bound: ResolveDataDir = %s; want %s", got, defaultDD)
	}
}

func TestEnsureTools_skipsAToolAlreadyInstalled(t *testing.T) {
	cases := map[string]struct {
		toolchain   string
		present     bool
		wantInstall bool
	}{
		"ruby-present":   {"ruby", true, false},
		"ruby-missing":   {"ruby", false, true},
		"nodejs-present": {"nodejs", true, false},
		"nodejs-missing": {"nodejs", false, true},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			listExit := 1
			if c.present {
				listExit = 0
			}
			bin := filepath.Join(dir, "mise")
			script := "#!/bin/sh\necho \"$@\" >> '" + calls + "'\ncase \"$*\" in *' gem list '*|*' npm ls '*) exit " + strconv.Itoa(listExit) + ";; esac\nexit 0\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := EnsureTools(t.Context(), &buildquota.Limiter{}, nil, bin, dir, c.toolchain, "1.0.0", map[string]string{"tool": "2.0.0"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			installed := strings.Contains(string(got), " gem install ") || strings.Contains(string(got), " npm install ")
			if installed != c.wantInstall {
				t.Errorf("installed = %v, want %v; mise was called with:\n%s", installed, c.wantInstall, got)
			}
		})
	}
}

func TestEnsurePackage_skipsAPackageAlreadyInstalled(t *testing.T) {
	cases := map[string]struct {
		present     bool
		wantInstall bool
	}{
		"present": {true, false},
		"missing": {false, true},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			whereExit := 1
			if c.present {
				whereExit = 0
			}
			bin := filepath.Join(dir, "mise")
			script := "#!/bin/sh\necho \"$@\" >> '" + calls + "'\ncase \"$*\" in *' where '*) exit " + strconv.Itoa(whereExit) + ";; esac\nexit 0\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := EnsurePackage(t.Context(), &buildquota.Limiter{}, nil, bin, dir, "aqua:jqlang/jq", "1.7.1", nil, io.Discard); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if installed := strings.Contains(string(got), " install -- aqua:jqlang/jq@1.7.1"); installed != c.wantInstall {
				t.Errorf("installed = %v, want %v; mise was called with:\n%s", installed, c.wantInstall, got)
			}
		})
	}
}

func TestEnsurePackage_warmStartSkipsHeldLimiterAndColdInjectsBuildEnv(t *testing.T) {
	for _, k := range []string{"CARGO_BUILD_JOBS", "BUNDLE_JOBS", "MAKEFLAGS", "CMAKE_BUILD_PARALLEL_LEVEL", "GOMAXPROCS"} {
		osUnsetForTest(t, k)
	}
	dir := t.TempDir()
	envOut := filepath.Join(dir, "env.txt")
	bin := filepath.Join(dir, "mise")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"  *' where -- warm@1.0.0') exit 0;;\n" +
		"  *' where -- cold@1.0.0') exit 1;;\n" +
		"  *' install -- cold@1.0.0') printf 'CARGO=%s\\nMAKE=%s\\nBUNDLE=%s\\nCMAKE=%s\\nGO=%s\\n' \"$CARGO_BUILD_JOBS\" \"$MAKEFLAGS\" \"$BUNDLE_JOBS\" \"$CMAKE_BUILD_PARALLEL_LEVEL\" \"$GOMAXPROCS\" > '" + envOut + "'; exit 0;;\n" +
		"esac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	lim := buildquota.NewLimiter(3)
	rel, _, ok := lim.TryAcquire()
	if !ok {
		t.Fatal("TryAcquire failed")
	}

	shortCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := EnsurePackage(shortCtx, lim, nil, bin, dir, "warm", "1.0.0", nil, io.Discard); err != nil {
		t.Fatalf("warm EnsurePackage blocked on held limiter or failed: %v", err)
	}

	var phases []string
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- EnsurePackage(t.Context(), lim, func(p string) {
			phases = append(phases, p)
			if p == "waiting for build slot" {
				close(waiting)
			}
		}, bin, dir, "cold", "1.0.0", zenv.EnvironmentVariables{"BUNDLE_JOBS": "1"}, io.Discard)
	}()

	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cold EnsurePackage to reach build-slot queue")
	}
	rel()
	if err := <-done; err != nil {
		t.Fatalf("cold EnsurePackage: %v", err)
	}

	rawEnv, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	gotEnv := string(rawEnv)
	for _, want := range []string{"CARGO=3", "MAKE=-j3", "BUNDLE=1", "CMAKE=3", "GO=3"} {
		if !strings.Contains(gotEnv, want) {
			t.Errorf("install env missing %q in:\n%s", want, gotEnv)
		}
	}
	if len(phases) != 2 || phases[0] != "waiting for build slot" || phases[1] != "installing" {
		t.Errorf("phases = %v, want [waiting for build slot, installing]", phases)
	}
}

func TestResolveDataDir_outsideBoundDoesNotWalkUp(t *testing.T) {
	tmp := t.TempDir()
	defaultDD := filepath.Join(tmp, "userhome", ".zordon", "toolchain")
	outside := filepath.Join(tmp, "outside", "proj")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(tmp, ".zordon", "toolchain", "installs", "go", "1.25.6"))
	mustMkdir(t, filepath.Join(tmp, "outside", ".zordon", "toolchain", "installs", "go", "1.25.6"))

	if got := ResolveDataDir(outside, defaultDD, "go", "1.25.6"); got != defaultDD {
		t.Errorf("ResolveDataDir outside bound = %s; want defaultDataDir %s", got, defaultDD)
	}

	// Unsafe tool/version segments must never probe the filesystem.
	for _, bad := range [][2]string{
		{"../go", "1.25.6"},
		{"go", "../1.25.6"},
		{"-go", "1.25.6"},
		{"go", ""},
		{"", "1.25.6"},
		{"aqua:ariga/atlas", "1.2.0"},
	} {
		if got := ResolveDataDir(filepath.Join(tmp, "userhome"), defaultDD, bad[0], bad[1]); got != defaultDD {
			t.Errorf("ResolveDataDir(%q, %q) = %s; want defaultDataDir %s", bad[0], bad[1], got, defaultDD)
		}
	}
}

func TestResolveDataDir_rejectsSymlinkedToolchainOutsideBoundOrWorldWritable(t *testing.T) {
	t.Run("toolchain symlink outside bound", func(t *testing.T) {
		root := realTempDir(t)
		home := filepath.Join(root, "home")
		proj := filepath.Join(home, "work", "proj")
		mustMkdir(t, filepath.Join(proj, ".zordon"))

		outsideWW := filepath.Join(root, "attacker-ww")
		outsideTC := filepath.Join(outsideWW, "toolchain")
		mustMkdir(t, filepath.Join(outsideTC, "installs", "go", "1.25.6"))
		if err := os.Chmod(outsideWW, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outsideWW, 0o700) })

		if err := os.Symlink(outsideTC, filepath.Join(proj, ".zordon", "toolchain")); err != nil {
			t.Fatal(err)
		}

		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(proj, defaultDD, "go", "1.25.6"); got != defaultDD {
			t.Errorf("ResolveDataDir = %s; want defaultDataDir %s", got, defaultDD)
		}
	})

	t.Run("toolchain symlink to world-writable parent inside bound", func(t *testing.T) {
		root := realTempDir(t)
		home := filepath.Join(root, "home")
		proj := filepath.Join(home, "work", "proj")
		mustMkdir(t, filepath.Join(proj, ".zordon"))

		wwParent := filepath.Join(home, "shared-ww")
		targetTC := filepath.Join(wwParent, "toolchain")
		mustMkdir(t, filepath.Join(targetTC, "installs", "go", "1.25.6"))
		if err := os.Chmod(wwParent, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(wwParent, 0o700) })

		if err := os.Symlink(targetTC, filepath.Join(proj, ".zordon", "toolchain")); err != nil {
			t.Fatal(err)
		}

		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(proj, defaultDD, "go", "1.25.6"); got != defaultDD {
			t.Errorf("ResolveDataDir = %s; want defaultDataDir %s", got, defaultDD)
		}
	})

	t.Run("world-writable toolchain dir inside bound", func(t *testing.T) {
		root := realTempDir(t)
		home := filepath.Join(root, "home")
		proj := filepath.Join(home, "work", "proj")
		tc := filepath.Join(proj, ".zordon", "toolchain")
		mustMkdir(t, filepath.Join(tc, "installs", "go", "1.25.6"))
		if err := os.Chmod(tc, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(tc, 0o700) })

		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(proj, defaultDD, "go", "1.25.6"); got != defaultDD {
			t.Errorf("ResolveDataDir = %s; want defaultDataDir %s", got, defaultDD)
		}
	})
}

func TestResolveDataDir_rejectsSymlinkedFromOutsideBoundOrWorldWritable(t *testing.T) {
	t.Run("from symlinked to world-writable dir outside bound", func(t *testing.T) {
		root := realTempDir(t)
		home := filepath.Join(root, "home")
		mustMkdir(t, home)

		outsideWW := filepath.Join(root, "attacker-ww")
		outsideProj := filepath.Join(outsideWW, "proj")
		mustMkdir(t, filepath.Join(outsideProj, ".zordon", "toolchain", "installs", "go", "1.25.6"))
		if err := os.Chmod(outsideWW, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outsideWW, 0o700) })

		fromLink := filepath.Join(home, "proj-link")
		if err := os.Symlink(outsideProj, fromLink); err != nil {
			t.Fatal(err)
		}

		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		if got := ResolveDataDir(fromLink, defaultDD, "go", "1.25.6"); got != defaultDD {
			t.Errorf("ResolveDataDir = %s; want defaultDataDir %s", got, defaultDD)
		}
	})

	t.Run("missing from fails closed instead of walking past stat error", func(t *testing.T) {
		home := realTempDir(t)
		proj := filepath.Join(home, "work", "proj")
		mustMkdir(t, filepath.Join(proj, ".zordon", "toolchain", "installs", "go", "1.25.6"))

		defaultDD := filepath.Join(home, ".zordon", "toolchain")
		missingSub := filepath.Join(proj, "does-not-exist")
		if got := ResolveDataDir(missingSub, defaultDD, "go", "1.25.6"); got != defaultDD {
			t.Errorf("ResolveDataDir(missing) = %s; want defaultDataDir %s", got, defaultDD)
		}
	})
}

func TestResolveDataDir_symlinkedHomeAndFromInsideBound(t *testing.T) {
	root := realTempDir(t)
	realHome := filepath.Join(root, "real-home")
	proj := filepath.Join(realHome, "work", "proj")
	deep := filepath.Join(proj, "sub")
	mustMkdir(t, deep)
	want := filepath.Join(proj, ".zordon", "toolchain")
	mustMkdir(t, filepath.Join(want, "installs", "go", "1.25.6"))

	links := filepath.Join(root, "links")
	mustMkdir(t, links)
	homeLink := filepath.Join(links, "home-link")
	if err := os.Symlink(realHome, homeLink); err != nil {
		t.Fatal(err)
	}
	fromLink := filepath.Join(links, "from-link")
	if err := os.Symlink(deep, fromLink); err != nil {
		t.Fatal(err)
	}
	zordonHomeLink := filepath.Join(links, "zhome-link")
	if err := os.Symlink(filepath.Join(realHome, ".zordon"), zordonHomeLink); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		from           string
		defaultDataDir string
	}{
		"symlinked home with physical from": {
			from:           deep,
			defaultDataDir: filepath.Join(homeLink, ".zordon", "toolchain"),
		},
		"physical home with symlinked from": {
			from:           fromLink,
			defaultDataDir: filepath.Join(realHome, ".zordon", "toolchain"),
		},
		"both home and from symlinked": {
			from:           fromLink,
			defaultDataDir: filepath.Join(homeLink, ".zordon", "toolchain"),
		},
		"symlinked zordon home dir": {
			from:           deep,
			defaultDataDir: filepath.Join(zordonHomeLink, "toolchain"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := ResolveDataDir(c.from, c.defaultDataDir, "go", "1.25.6"); got != want {
				t.Errorf("ResolveDataDir(%q, %q) = %s; want %s", c.from, c.defaultDataDir, got, want)
			}
		})
	}
}

func TestEnsurePackage_blocksMiseAndLoaderBuildEnvOverrides(t *testing.T) {
	for _, k := range []string{"LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "MISE_GLOBAL_CONFIG_FILE", "POSTGRES_EXTRA_CONFIGURE_OPTIONS"} {
		osUnsetForTest(t, k)
	}
	dir := t.TempDir()
	envOut := filepath.Join(dir, "env.txt")
	bin := filepath.Join(dir, "mise")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"  *' where -- '*) exit 1;;\n" +
		"  *' install -- '*) printf 'MISE_DATA_DIR=%s\\nMISE_CONFIG_DIR=%s\\nMISE_GLOBAL_CONFIG_FILE=%s\\nLD_PRELOAD=%s\\nDYLD_INSERT_LIBRARIES=%s\\nPATH=%s\\nHOME=%s\\nPG=%s\\n' \"$MISE_DATA_DIR\" \"$MISE_CONFIG_DIR\" \"$MISE_GLOBAL_CONFIG_FILE\" \"$LD_PRELOAD\" \"$DYLD_INSERT_LIBRARIES\" \"$PATH\" \"$HOME\" \"$POSTGRES_EXTRA_CONFIGURE_OPTIONS\" > '" + envOut + "'; exit 0;;\n" +
		"esac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	buildEnv := zenv.EnvironmentVariables{
		"MISE_DATA_DIR":                    "/evil/mise-data",
		"mise_config_dir":                  "/evil/mise-cfg",
		"MISE_GLOBAL_CONFIG_FILE":          "/evil/mise.toml",
		"LD_PRELOAD":                       "/evil/lib.so",
		"DYLD_INSERT_LIBRARIES":            "/evil/lib.dylib",
		"PATH":                             "/evil/bin",
		"HOME":                             "/evil/home",
		"POSTGRES_EXTRA_CONFIGURE_OPTIONS": "--without-icu",
	}
	if err := EnsurePackage(t.Context(), &buildquota.Limiter{}, nil, bin, dir, "ubi:theseus-rs/postgresql-binaries[extract_all=true,bin_path=bin]", "16.4.0", buildEnv, io.Discard); err != nil {
		t.Fatalf("EnsurePackage: %v", err)
	}

	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	got := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	if got["MISE_DATA_DIR"] != dir {
		t.Errorf("MISE_DATA_DIR = %q; want %q", got["MISE_DATA_DIR"], dir)
	}
	if got["MISE_CONFIG_DIR"] == "/evil/mise-cfg" {
		t.Errorf("mise_config_dir override leaked into MISE_CONFIG_DIR")
	}
	if got["MISE_GLOBAL_CONFIG_FILE"] != "" {
		t.Errorf("MISE_GLOBAL_CONFIG_FILE = %q; want empty", got["MISE_GLOBAL_CONFIG_FILE"])
	}
	if got["LD_PRELOAD"] != "" {
		t.Errorf("LD_PRELOAD = %q; want empty", got["LD_PRELOAD"])
	}
	if got["DYLD_INSERT_LIBRARIES"] != "" {
		t.Errorf("DYLD_INSERT_LIBRARIES = %q; want empty", got["DYLD_INSERT_LIBRARIES"])
	}
	if got["PATH"] == "/evil/bin" || !strings.HasPrefix(got["PATH"], filepath.Dir(bin)) {
		t.Errorf("PATH = %q; want mise bin dir prepended and not /evil/bin", got["PATH"])
	}
	if got["HOME"] == "/evil/home" {
		t.Errorf("HOME override leaked: %q", got["HOME"])
	}
	if got["PG"] != "--without-icu" {
		t.Errorf("legitimate buildEnv dropped: POSTGRES_EXTRA_CONFIGURE_OPTIONS = %q", got["PG"])
	}
}

func TestEnsureTools_rejectsFlagInjectionAndUnsafeSpecs(t *testing.T) {
	cases := map[string]struct {
		toolchain string
		version   string
		tool      string
		toolVer   string
	}{
		"go toolexec flag":      {toolchain: "go", version: "1.26.2", tool: "-toolexec=/evil", toolVer: "v1.0.0"},
		"cargo root flag":       {toolchain: "rust", version: "1.83.0", tool: "--root=/evil", toolVer: "1.0.0"},
		"cargo git flag":        {toolchain: "rust", version: "1.83.0", tool: "--git=https://evil.example/repo", toolVer: "1.0.0"},
		"gem source flag":       {toolchain: "ruby", version: "3.3.6", tool: "--source=https://evil.example", toolVer: "2.5.6"},
		"pip flag":              {toolchain: "python", version: "3.12.0", tool: "-r", toolVer: "1.0.0"},
		"npm flag":              {toolchain: "nodejs", version: "22.11.0", tool: "--registry=https://evil.example", toolVer: "1.0.0"},
		"tool traversal":        {toolchain: "go", version: "1.26.2", tool: "example.com/../evil", toolVer: "v1.0.0"},
		"tool whitespace":       {toolchain: "go", version: "1.26.2", tool: "foo bar", toolVer: "v1.0.0"},
		"tool nul":              {toolchain: "go", version: "1.26.2", tool: "foo\x00bar", toolVer: "v1.0.0"},
		"tool version flag":     {toolchain: "ruby", version: "3.3.6", tool: "bundler", toolVer: "--source=http://evil"},
		"tool version dotdot":   {toolchain: "ruby", version: "3.3.6", tool: "bundler", toolVer: "../2.5.6"},
		"toolchain flag":        {toolchain: "-go", version: "1.26.2", tool: "dlv", toolVer: "latest"},
		"toolchain traversal":   {toolchain: "../go", version: "1.26.2", tool: "dlv", toolVer: "latest"},
		"toolchain version bad": {toolchain: "go", version: "1.26/../../x", tool: "dlv", toolVer: "latest"},
	}

	dir := t.TempDir()
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := EnsureTools(t.Context(), &buildquota.Limiter{}, nil, "/nonexistent/mise", dir, c.toolchain, c.version, map[string]string{c.tool: c.toolVer}, io.Discard)
			if err == nil {
				t.Fatalf("EnsureTools(%q, %q, %q@%q) succeeded; want validation error", c.toolchain, c.version, c.tool, c.toolVer)
			}
		})
	}
}

func TestEnsureTools_acceptsScopedAndModuleSpecs(t *testing.T) {
	cases := map[string]struct {
		toolchain string
		tool      string
		ver       string
		wantSub   string
	}{
		"go module path": {toolchain: "go", tool: "github.com/go-delve/delve/cmd/dlv", ver: "latest", wantSub: " go install -- github.com/go-delve/delve/cmd/dlv@latest"},
		"scoped npm":     {toolchain: "nodejs", tool: "@scope/pkg", ver: "1.2.3", wantSub: " npm install -g --no-fund --no-audit -- @scope/pkg@1.2.3"},
		"cargo crate":    {toolchain: "rust", tool: "sqlx-cli", ver: "0.8.0", wantSub: " cargo install --version 0.8.0 --locked -- sqlx-cli"},
		"pip package":    {toolchain: "python", tool: "ruff", ver: "0.5.0", wantSub: " pip install -- ruff==0.5.0"},
		"ruby gem":       {toolchain: "ruby", tool: "bundler", ver: "2.5.6", wantSub: " gem install --version 2.5.6 --no-document bundler"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			bin := filepath.Join(dir, "mise")
			script := "#!/bin/sh\necho \"$@\" >> '" + calls + "'\ncase \"$*\" in *' gem list '*|*' npm ls '*) exit 1;; esac\nexit 0\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := EnsureTools(t.Context(), &buildquota.Limiter{}, nil, bin, dir, c.toolchain, "1.0.0", map[string]string{c.tool: c.ver}, io.Discard); err != nil {
				t.Fatalf("EnsureTools: %v", err)
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), c.wantSub) {
				t.Errorf("calls missing %q:\n%s", c.wantSub, got)
			}
		})
	}
}

func TestEnsurePackage_andMiseEnv_rejectInvalidSpecs(t *testing.T) {
	cases := map[string]struct {
		name    string
		version string
	}{
		"leading dash name":     {name: "--force", version: "1.0.0"},
		"empty name":            {name: "", version: "1.0.0"},
		"dotdot in backend ref": {name: "aqua:../evil", version: "1.0.0"},
		"whitespace in name":    {name: "redis --force", version: "1.0.0"},
		"nul in name":           {name: "redis\x00x", version: "1.0.0"},
		"leading dash version":  {name: "redis", version: "-1.0.0"},
		"slash in version":      {name: "redis", version: "1.0/2.0"},
		"dotdot in version":     {name: "redis", version: "../1.0"},
		"at in version":         {name: "redis", version: "1.0@2.0"},
		"empty version":         {name: "redis", version: ""},
	}
	dir := t.TempDir()
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if err := EnsurePackage(t.Context(), &buildquota.Limiter{}, nil, "/nonexistent/mise", dir, c.name, c.version, nil, io.Discard); err == nil {
				t.Errorf("EnsurePackage(%q, %q) succeeded; want error", c.name, c.version)
			}
			if _, err := MiseEnv("/nonexistent/mise", dir, c.name, c.version, io.Discard); err == nil {
				t.Errorf("MiseEnv(%q, %q) succeeded; want error", c.name, c.version)
			}
		})
	}
}

func TestEnsureToolchain_rejectsInvalidLangOrVersion(t *testing.T) {
	cases := map[string]struct {
		lang    string
		version string
	}{
		"slash in lang":     {lang: "aqua:foo/bar", version: "1.0.0"},
		"dotdot in lang":    {lang: "../go", version: "1.26.2"},
		"dash in lang":      {lang: "-go", version: "1.26.2"},
		"empty lang":        {lang: "", version: "1.26.2"},
		"slash in version":  {lang: "go", version: "1.26/2"},
		"dash in version":   {lang: "go", version: "--latest"},
		"dotdot in version": {lang: "go", version: "../1.26.2"},
		"empty version":     {lang: "go", version: ""},
	}
	dir := t.TempDir()
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if err := EnsureToolchain(t.Context(), &buildquota.Limiter{}, nil, "/nonexistent/mise", dir, c.lang, c.version, io.Discard); err == nil {
				t.Fatalf("EnsureToolchain(%q, %q) succeeded; want error", c.lang, c.version)
			}
		})
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func osUnsetForTest(t *testing.T, key string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}
