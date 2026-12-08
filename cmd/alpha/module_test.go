package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
)

func TestPinnedToolchains_moduleKeys(t *testing.T) {
	got := pinnedToolchains(map[string]*alphasfile.ToolchainConfig{
		"go":         {Version: "1.27.0"},
		"legacy/go":  {Version: "1.22.0"},
		"legacy/pkg": {Tools: map[string]string{"aqua:x/y": "1.0"}},
		"pkg":        {Tools: map[string]string{"aqua:a/b": "2.0"}},
		"ruby":       {},
		"nil":        nil,
	})
	byKey := map[string]*toolchainCtx{}
	for _, tc := range got {
		byKey[tc.key] = tc
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"go", "legacy/go", "legacy/pkg", "pkg"}; !equalKeys(keys, want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	cases := map[string]struct {
		lang, version string
		pkg           bool
	}{
		"go":         {"go", "1.27.0", false},
		"legacy/go":  {"go", "1.22.0", false},
		"legacy/pkg": {alphasfile.ToolchainPkg, "", true},
		"pkg":        {alphasfile.ToolchainPkg, "", true},
	}
	for key, c := range cases {
		t.Run(key, func(t *testing.T) {
			tc := byKey[key]
			if tc.lang != c.lang || tc.version != c.version || (tc.pkgTools != nil) != c.pkg {
				t.Errorf("lang=%q version=%q pkgTools=%v", tc.lang, tc.version, tc.pkgTools)
			}
		})
	}
}

func TestAlphaState_AddToolchain_keyedByKey(t *testing.T) {
	s := &alphaState{}
	legacy := newToolchainCtx("go", "1.22.0", nil, nil)
	legacy.key = "legacy/go"
	s.addToolchain(legacy)
	s.addToolchain(newToolchainCtx("go", "1.27.0", nil, nil))

	if got := s.toolchains["legacy/go"]; got != legacy {
		t.Errorf("legacy/go = %+v", got)
	}
	if got := s.toolchains["go"]; got == nil || got.version != "1.27.0" {
		t.Errorf("an empty key falls back to lang: %+v", got)
	}
}

func TestToolchainKey_module(t *testing.T) {
	cases := map[string]struct {
		svc  *alphasfile.Service
		want string
	}{
		"unpinned falls back to label": {&alphasfile.Service{Toolchain: "go"}, "go"},
		"entrypoint pin":               {&alphasfile.Service{Toolchain: "go", ToolchainKey: "go"}, "go"},
		"module pin":                   {&alphasfile.Service{Toolchain: "go", Module: "legacy", ToolchainKey: "legacy/go"}, "legacy/go"},
		"pkg keys by tool name":        {&alphasfile.Service{Toolchain: "pkg", ToolchainKey: "legacy/pkg", Pkg: &alphasfile.PkgSpec{Name: "redis"}}, "redis"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := toolchainKey(c.svc); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestAlphaState_ResolveBarrier_module(t *testing.T) {
	s := &alphaState{}
	s.addService(newServiceCtx("payments/db", "go"))
	s.addService(newServiceCtx("db", "go"))
	legacy := newToolchainCtx("go", "1.22.0", nil, nil)
	legacy.key = "legacy/go"
	s.addToolchain(legacy)

	cases := map[string]struct {
		ref string
		ok  bool
	}{
		"module runtime":             {"component.payments.service.go.db.runtime@ready", true},
		"module build":               {"component.payments.service.go.db.build@success", true},
		"flat runtime":               {"service.go.db.runtime@ready", true},
		"module toolchain ref":       {"component.legacy.toolchain.go@ready", true},
		"module toolchain by key":    {"toolchain.legacy/go@ready", true},
		"unknown module":             {"component.auth.service.go.db.runtime@ready", false},
		"unpinned module toolchain":  {"component.auth.toolchain.go@ready", false},
		"module ref without service": {"component.payments.runtime@ready", false},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			bt, err := s.resolveBarrier(c.ref)
			if c.ok && (err != nil || bt == nil || bt.target == nil) {
				t.Fatalf("resolveBarrier(%q) = %+v, %v", c.ref, bt, err)
			}
			if !c.ok && err == nil {
				t.Fatalf("resolveBarrier(%q) must fail", c.ref)
			}
		})
	}
}

// Toolchains that name the binary themselves (cargo install, go install)
// must still produce <bin>/<module>/<name> for a module service, because
// the default run path is BinDir joined with the bare service name.
func TestDefaultBuild_moduleService(t *testing.T) {
	const binDir = "/p/workspaces/main/bin/payments"
	cases := map[string]struct {
		svc      *alphasfile.Service
		contains []string
	}{
		"go workspace build": {
			svc:      moduleBuildSvc(alphasfile.ToolchainGo, &alphasfile.Package{Src: "/src"}),
			contains: []string{`-o '/p/workspaces/main/bin/payments/db'`},
		},
		"go use-only install": {
			svc:      moduleBuildSvc(alphasfile.ToolchainGo, &alphasfile.Package{Install: "example.com/cmd/db@v1"}),
			contains: []string{`GOBIN='/p/workspaces/main/bin/payments' go install -- 'example.com/cmd/db@v1'`},
		},
		"rust workspace build": {
			svc: moduleBuildSvc(alphasfile.ToolchainRust, &alphasfile.Package{Src: "/src"}),
			contains: []string{
				`--root '/p/workspaces/main/cargo/payments'`,
				`CARGO_TARGET_DIR='/p/.zordon/cache/rust/target'`,
				`&& cp -f -- '/p/workspaces/main/cargo/payments/bin'/* '/p/workspaces/main/bin/payments'/`,
			},
		},
		"rust crate install": {
			svc: moduleBuildSvc(alphasfile.ToolchainRust, &alphasfile.Package{Install: "db", Version: "1.0.0"}),
			contains: []string{
				`--root '/p/workspaces/main/cargo/payments'`,
				`--locked -- 'db'`,
				`&& cp -f -- '/p/workspaces/main/cargo/payments/bin'/* '/p/workspaces/main/bin/payments'/`,
			},
		},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := defaultBuild(c.svc, artifactName(c.svc), binDir, "/src")
			for _, want := range c.contains {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in\n%s", want, got)
				}
			}
		})
	}
}

func TestDefaultBuild_defaultModuleRustUnchanged(t *testing.T) {
	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainRust,
		Runtime:   &alphasfile.RuntimeConfig{Name: "db"},
		Package:   &alphasfile.Package{Toolchain: alphasfile.ToolchainRust, Src: "/src"},
	}
	got := defaultBuild(svc, artifactName(svc), "/p/workspaces/main/bin", "/src")
	want := `CARGO_TARGET_DIR='/p/.zordon/cache/rust/target' cargo install --path . --root '/p/workspaces/main' --locked --force`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]struct {
		in   string
		want string
	}{
		"empty":            {in: "", want: `''`},
		"plain":            {in: "/tmp/app", want: `'/tmp/app'`},
		"spaces":           {in: "/tmp/my app/bin", want: `'/tmp/my app/bin'`},
		"single quote":     {in: "a'b", want: `'a'\''b'`},
		"dollar expansion": {in: "$HOME/$(id)/`uname`", want: `'$HOME/$(id)/` + "`uname`" + `'`},
		"metacharacters":   {in: "a;b|c&d*e?f[g]", want: `'a;b|c&d*e?f[g]'`},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := shellQuote(c.in)
			if got != c.want {
				t.Errorf("shellQuote(%q) = %s, want %s", c.in, got, c.want)
			}
			out, err := exec.Command("/bin/sh", "-c", "printf '%s' "+got).Output()
			if err != nil {
				t.Fatalf("/bin/sh -c printf %s: %v", got, err)
			}
			if string(out) != c.in {
				t.Errorf("/bin/sh roundtrip = %q, want %q", string(out), c.in)
			}
		})
	}
}

func TestDefaultBuild_shellQuotesHostileInputs(t *testing.T) {
	const hostile = "a $HOME $(id) `id` 'q' *"
	const hostileProj = "/tmp/p $HOME $(id) `id` 'q'"
	const binDir = hostileProj + "/workspaces/main/bin"
	const modBinDir = hostileProj + "/workspaces/main/bin/pay"

	cases := map[string]struct {
		svc    *alphasfile.Service
		binDir string
		want   string
	}{
		"go workspace build": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainGo,
				Runtime:   &alphasfile.RuntimeConfig{Name: "api"},
				Package:   &alphasfile.Package{Toolchain: alphasfile.ToolchainGo, Src: "/src"},
			},
			binDir: binDir,
			want:   "go build -o " + shellQuote(filepath.Join(binDir, "api")) + " .",
		},
		"go use-only install": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainGo,
				Runtime:   &alphasfile.RuntimeConfig{Name: "tool"},
				Package:   &alphasfile.Package{Toolchain: alphasfile.ToolchainGo, Install: "example.com/" + hostile + "@v1"},
			},
			binDir: binDir,
			want:   "GOBIN=" + shellQuote(binDir) + " go install -- " + shellQuote("example.com/"+hostile+"@v1"),
		},
		"rust workspace build with module and flags": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Module:    "pay",
				Runtime:   &alphasfile.RuntimeConfig{Name: "worker"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Src:       "/src",
					Features:  []string{"feat1", hostile},
					Bin:       hostile,
				},
			},
			binDir: modBinDir,
			want: "CARGO_TARGET_DIR=" + shellQuote(filepath.Join(hostileProj, ".zordon", "cache", "rust", "target")) +
				" cargo install --path . --root " + shellQuote(filepath.Join(hostileProj, "workspaces", "main", "cargo", "pay")) +
				" --features " + shellQuote("feat1,"+hostile) +
				" --bin " + shellQuote(hostile) +
				" --locked --force && cp -f -- " + shellQuote(filepath.Join(hostileProj, "workspaces", "main", "cargo", "pay", "bin")) +
				"/* " + shellQuote(modBinDir) + "/",
		},
		"rust use-only install with all options": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Module:    "pay",
				Runtime:   &alphasfile.RuntimeConfig{Name: "cli"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Install:   hostile,
					Features:  []string{hostile},
					Version:   "1.0+" + hostile,
					Git:       "https://example.com/" + hostile,
					Branch:    "br-" + hostile,
					Index:     "idx-" + hostile,
					Registry:  "reg-" + hostile,
					Bin:       "bin-" + hostile,
				},
			},
			binDir: modBinDir,
			want: "CARGO_TARGET_DIR=" + shellQuote(filepath.Join(hostileProj, ".zordon", "cache", "rust", "target")) +
				" cargo install --root " + shellQuote(filepath.Join(hostileProj, "workspaces", "main", "cargo", "pay")) +
				" --features " + shellQuote(hostile) +
				" --version " + shellQuote("1.0+"+hostile) +
				" --git " + shellQuote("https://example.com/"+hostile) +
				" --branch " + shellQuote("br-"+hostile) +
				" --index " + shellQuote("idx-"+hostile) +
				" --registry " + shellQuote("reg-"+hostile) +
				" --bin " + shellQuote("bin-"+hostile) +
				" --locked -- " + shellQuote(hostile) +
				" && cp -f -- " + shellQuote(filepath.Join(hostileProj, "workspaces", "main", "cargo", "pay", "bin")) +
				"/* " + shellQuote(modBinDir) + "/",
		},
		"rust use-only tag": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Runtime:   &alphasfile.RuntimeConfig{Name: "cli"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Install:   "crate",
					Git:       "https://example.com/repo",
					Tag:       "v1-" + hostile,
				},
			},
			binDir: binDir,
			want: "CARGO_TARGET_DIR=" + shellQuote(filepath.Join(hostileProj, ".zordon", "cache", "rust", "target")) +
				" cargo install --root " + shellQuote(filepath.Join(hostileProj, "workspaces", "main")) +
				" --git 'https://example.com/repo' --tag " + shellQuote("v1-"+hostile) + " --locked -- 'crate'",
		},
		"rust use-only rev": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Runtime:   &alphasfile.RuntimeConfig{Name: "cli"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Install:   "crate",
					Git:       "https://example.com/repo",
					Rev:       "rev-" + hostile,
				},
			},
			binDir: binDir,
			want: "CARGO_TARGET_DIR=" + shellQuote(filepath.Join(hostileProj, ".zordon", "cache", "rust", "target")) +
				" cargo install --root " + shellQuote(filepath.Join(hostileProj, "workspaces", "main")) +
				" --git 'https://example.com/repo' --rev " + shellQuote("rev-"+hostile) + " --locked -- 'crate'",
		},
		"node install cd": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainNode,
				Runtime:   &alphasfile.RuntimeConfig{Name: "web", Dir: hostileProj + "/src"},
				Package:   &alphasfile.Package{Toolchain: alphasfile.ToolchainNode, Src: hostileProj + "/src"},
			},
			binDir: binDir,
			want:   "cd -- " + shellQuote(hostileProj+"/src") + " && npm install",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := defaultBuild(c.svc, artifactName(c.svc), c.binDir, "/src")
			if got != c.want {
				t.Errorf("defaultBuild =\n  %s\nwant:\n  %s", got, c.want)
			}
		})
	}
}

func TestDefaultBuild_shExecutionDoesNotExpandHostileSnippets(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(base, "pwned")
	hostileSeg := "dir $HOME $(touch " + marker + ") `touch " + marker + "` 'q'"
	projRoot := filepath.Join(base, hostileSeg)
	binDir := filepath.Join(projRoot, "workspaces", "main", "bin")
	modBinDir := filepath.Join(binDir, "pay")
	cargoBinDir := filepath.Join(projRoot, "workspaces", "main", "cargo", "pay", "bin")
	nodeDir := filepath.Join(projRoot, "web")
	shimDir := filepath.Join(base, "shim")
	for _, d := range []string{binDir, modBinDir, cargoBinDir, nodeDir, shimDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cargoBinDir, "worker"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	outFile := filepath.Join(base, "captured.txt")
	shimScript := "#!/bin/sh\nprintf 'GOBIN=%s\\nCARGO_TARGET_DIR=%s\\nPWD=%s\\n' \"$GOBIN\" \"$CARGO_TARGET_DIR\" \"$PWD\" > " + shellQuote(outFile) + "\nfor a in \"$@\"; do printf 'ARG=%s\\n' \"$a\" >> " + shellQuote(outFile) + "; done\n"
	for _, tool := range []string{"go", "cargo", "npm"} {
		if err := os.WriteFile(filepath.Join(shimDir, tool), []byte(shimScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cases := map[string]struct {
		svc      *alphasfile.Service
		binDir   string
		wantLine string
		wantFile string
	}{
		"go use-only": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainGo,
				Runtime:   &alphasfile.RuntimeConfig{Name: "tool"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainGo,
					Install:   "example.com/$(touch " + marker + ")@v1",
				},
			},
			binDir:   binDir,
			wantLine: "ARG=example.com/$(touch " + marker + ")@v1",
		},
		"rust workspace": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Runtime:   &alphasfile.RuntimeConfig{Name: "api"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Src:       nodeDir,
					Features:  []string{"$(touch " + marker + ")"},
				},
			},
			binDir:   binDir,
			wantLine: "ARG=$(touch " + marker + ")",
		},
		"rust module cp glob": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Module:    "pay",
				Runtime:   &alphasfile.RuntimeConfig{Name: "worker"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Src:       nodeDir,
				},
			},
			binDir:   modBinDir,
			wantLine: "CARGO_TARGET_DIR=" + filepath.Join(projRoot, ".zordon", "cache", "rust", "target"),
			wantFile: filepath.Join(modBinDir, "worker"),
		},
		"node cd": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainNode,
				Runtime:   &alphasfile.RuntimeConfig{Name: "web", Dir: nodeDir},
				Package:   &alphasfile.Package{Toolchain: alphasfile.ToolchainNode, Src: nodeDir},
			},
			binDir:   binDir,
			wantLine: "ARG=install",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			snippet := defaultBuild(c.svc, artifactName(c.svc), c.binDir, nodeDir)
			cmd := exec.Command("/bin/sh", "-c", snippet)
			cmd.Env = []string{"PATH=" + shimDir + ":/usr/bin:/bin", "HOME=/should-not-expand"}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("/bin/sh -c %q failed: %v\n%s", snippet, err, out)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("command substitution executed: marker %s exists (stat err=%v)", marker, err)
			}
			captured, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("read captured args: %v", err)
			}
			if !strings.Contains(string(captured), c.wantLine) {
				t.Errorf("captured output missing %q:\n%s", c.wantLine, captured)
			}
			if c.wantFile != "" {
				if _, err := os.Stat(c.wantFile); err != nil {
					t.Errorf("expected copied binary %s: %v", c.wantFile, err)
				}
			}
		})
	}
}

func TestDefaultBuild_terminatesOptionsBeforeInstall(t *testing.T) {
	const binDir = "/p/workspaces/main/bin"
	cases := map[string]struct {
		svc  *alphasfile.Service
		want string
	}{
		"go leading dash": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainGo,
				Runtime:   &alphasfile.RuntimeConfig{Name: "tool"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainGo,
					Install:   "-toolexec=/bin/sh",
				},
			},
			want: "GOBIN='/p/workspaces/main/bin' go install -- '-toolexec=/bin/sh'",
		},
		"rust leading dash": {
			svc: &alphasfile.Service{
				Toolchain: alphasfile.ToolchainRust,
				Runtime:   &alphasfile.RuntimeConfig{Name: "cli"},
				Package: &alphasfile.Package{
					Toolchain: alphasfile.ToolchainRust,
					Install:   "--config=build.rustc-wrapper=/bin/sh",
				},
			},
			want: "CARGO_TARGET_DIR='/p/.zordon/cache/rust/target' cargo install --root '/p/workspaces/main' --locked -- '--config=build.rustc-wrapper=/bin/sh'",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := defaultBuild(c.svc, artifactName(c.svc), binDir, "/src"); got != c.want {
				t.Errorf("defaultBuild =\n  %s\nwant:\n  %s", got, c.want)
			}
		})
	}
}

func TestBuildCmd_moduleRunsBareArtifact(t *testing.T) {
	svc := moduleBuildSvc(alphasfile.ToolchainGo, &alphasfile.Package{Src: "/src"})
	svc.Runtime.BinDir = "/p/workspaces/main/bin/payments"
	cmd, err := buildCmd(svc, "/src", nil, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != "/p/workspaces/main/bin/payments/db" {
		t.Errorf("Path = %q", cmd.Path)
	}
}

func TestToolchainAfter_moduleToolchainRef(t *testing.T) {
	s := &alphaState{}
	legacy := newToolchainCtx("go", "1.22.0", nil, nil)
	legacy.key = "legacy/go"
	s.addToolchain(legacy)
	s.addToolchain(newToolchainCtx("go", "1.27.0", nil, nil))

	cases := map[string]struct {
		svc  *alphasfile.Service
		want string
	}{
		"module pin":            {&alphasfile.Service{Toolchain: "go", Module: "legacy", ToolchainKey: "legacy/go"}, "component.legacy.toolchain.go@ready"},
		"module on default pin": {&alphasfile.Service{Toolchain: "go", Module: "modern", ToolchainKey: "go"}, "toolchain.go@ready"},
		"top level":             {&alphasfile.Service{Toolchain: "go", ToolchainKey: "go"}, "toolchain.go@ready"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := toolchainAfter(c.svc, s)
			if len(got) != 1 || got[0] != c.want {
				t.Fatalf("got %v, want [%s]", got, c.want)
			}
			if _, err := s.resolveBarrier(got[0]); err != nil {
				t.Errorf("implicit dep must resolve: %v", err)
			}
		})
	}
}

func TestNewServiceCtx_idFromDisplayName(t *testing.T) {
	cases := map[string]struct{ name, want string }{
		"flat":   {"db", "service.go.db"},
		"module": {"payments/db", "component.payments.service.go.db"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := newServiceCtx(c.name, "go").id; got != c.want {
				t.Errorf("id = %q, want %q", got, c.want)
			}
		})
	}
}

func moduleBuildSvc(tc string, pkg *alphasfile.Package) *alphasfile.Service {
	pkg.Toolchain = tc
	return &alphasfile.Service{
		Toolchain: tc,
		Module:    "payments",
		Runtime:   &alphasfile.RuntimeConfig{Name: "db"},
		Package:   pkg,
	}
}

func equalKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPinnedToolchains_sharesIdenticalPins(t *testing.T) {
	ruby := func() *alphasfile.ToolchainConfig {
		return &alphasfile.ToolchainConfig{Version: "3.3.12", Tools: map[string]string{"bundler": "2.5.22"}}
	}
	got := pinnedToolchains(map[string]*alphasfile.ToolchainConfig{
		"a/app/ruby":   ruby(),
		"b/app/ruby":   ruby(),
		"c/app/ruby":   {Version: "3.3.12", Tools: map[string]string{"bundler": "2.6.0"}},
		"a/app/pkg":    {Tools: map[string]string{"aqua:a/b": "1.0"}},
		"b/app/pkg":    {Tools: map[string]string{"aqua:a/b": "1.0"}},
		"b/app/nodejs": {Version: "24.0.0"},
	})
	if len(got) != 4 {
		t.Fatalf("got %d toolchains, want one per distinct pin: ruby with bundler 2.5.22, ruby with 2.6.0, pkg, nodejs", len(got))
	}
	s := &alphaState{}
	for _, tc := range got {
		s.addToolchain(tc)
	}
	if s.toolchains["a/app/ruby"] != s.toolchains["b/app/ruby"] {
		t.Error("identical ruby pins must share one toolchain, so it is installed once")
	}
	if s.toolchains["a/app/ruby"] == s.toolchains["c/app/ruby"] {
		t.Error("ruby pins with different tools must not share a toolchain")
	}
	if s.toolchains["a/app/pkg"] != s.toolchains["b/app/pkg"] {
		t.Error("identical pkg pins must share one toolchain")
	}
	if len(s.toolchains) != 6 {
		t.Errorf("every pin key must resolve, got %v", toolchainKeysOf(s))
	}
}

func toolchainKeysOf(s *alphaState) []string {
	keys := make([]string, 0, len(s.toolchains))
	for k := range s.toolchains {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
