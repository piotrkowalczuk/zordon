package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/probe"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

// Pinpoints TODO "ENV nie jest wstrzykiwane do procesu": does buildCmd put
// the resolved env { } map onto exec.Cmd.Env?
func TestBuildCmd_injectsEnv(t *testing.T) {
	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Runtime: &alphasfile.RuntimeConfig{
			Name:    "app",
			Command: []string{"/bin/echo", "hi"},
			Env:     map[string]string{"ZTEST_INJECT": "yes"},
		},
		Package: &alphasfile.Package{Toolchain: alphasfile.ToolchainGo, Src: "/tmp/x"},
	}
	cmd, err := buildCmd(svc, "/tmp/x", nil, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env == nil {
		t.Fatal("cmd.Env is nil — env map not injected at all")
	}
	if !slices.Contains(cmd.Env, "ZTEST_INJECT=yes") {
		var got []string
		for _, kv := range cmd.Env {
			if strings.HasPrefix(kv, "ZTEST_") {
				got = append(got, kv)
			}
		}
		t.Fatalf("ZTEST_INJECT=yes missing from cmd.Env (ZTEST_* = %v)", got)
	}
}

// An explicit runtime.cmd is used verbatim — argument groups are NOT
// auto-appended (the user places them inline via tpl::render::flags at eval
// time, so by buildCmd the argv is already complete). Auto-append happens
// only on the no-explicit-cmd branches (nodejs, built-bin, default).
func TestBuildCmd_explicitCmdDoesNotAutoAppend(t *testing.T) {
	doubleDash := "--"
	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Runtime: &alphasfile.RuntimeConfig{
			Name:      "app",
			Command:   []string{"/bin/echo", "hi"},
			Arguments: map[string]map[string]any{"main": {"addr": "127.0.0.1:9000"}},
			Options:   &alphasfile.ArgOptions{Prefix: &doubleDash},
		},
		Package: &alphasfile.Package{Toolchain: alphasfile.ToolchainGo, Src: "/tmp/x"},
	}
	cmd, err := buildCmd(svc, "/tmp/x", nil, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/bin/echo", "hi"}
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("argv = %v, want %v (explicit cmd must not auto-append groups)", cmd.Args, want)
	}
}

// Closed-world sysenv whitelist: with no allow list, the spawned cmd's
// env contains NONE of the host shell's exports — even widely-present
// vars like HOME and PATH are filtered out. This is the chokepoint that
// stops user shell mise/asdf/rbenv pollution leaking into services.
func TestServiceEnv_emptyAllowDropsHostVars(t *testing.T) {
	t.Setenv("RUBYLIB", "/host/poison")
	t.Setenv("BUNDLE_GEMFILE", "/host/poison/Gemfile")
	t.Setenv("HOME", "/Users/test")

	got := serviceEnv(nil, nil, nil, nil, nil, nil)

	for _, kv := range got {
		if strings.HasPrefix(kv, "RUBYLIB=") || strings.HasPrefix(kv, "BUNDLE_") || strings.HasPrefix(kv, "HOME=") {
			t.Errorf("host var leaked through empty whitelist: %s", kv)
		}
	}
}

// With an explicit whitelist, only those keys cross over; everything
// else (RUBYLIB, BUNDLE_*, etc.) is stripped.
func TestServiceEnv_whitelistDropsEverythingElse(t *testing.T) {
	t.Setenv("HOME", "/Users/test")
	t.Setenv("LANG", "en_US.UTF-8")
	t.Setenv("RUBYLIB", "/host/poison")
	t.Setenv("GEM_HOME", "/host/poison")
	t.Setenv("BUNDLE_GEMFILE", "/host/poison/Gemfile")

	got := serviceEnv([]string{"HOME", "LANG"}, nil, nil, nil, nil, nil)

	want := map[string]string{"HOME": "/Users/test", "LANG": "en_US.UTF-8"}
	gotMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		gotMap[k] = v
	}
	for k, v := range want {
		if gotMap[k] != v {
			t.Errorf("whitelisted %s missing or wrong: got %q, want %q", k, gotMap[k], v)
		}
	}
	for _, leaked := range []string{"RUBYLIB", "GEM_HOME", "BUNDLE_GEMFILE"} {
		if _, ok := gotMap[leaked]; ok {
			t.Errorf("non-whitelisted %s leaked through: %s", leaked, gotMap[leaked])
		}
	}
}

// Explicit env map overlays on top of the (filtered) host env.
func TestServiceEnv_explicitOverlay(t *testing.T) {
	t.Setenv("LANG", "C")
	got := serviceEnv([]string{"LANG"}, nil, nil, nil, nil, map[string]string{"PATH": "/svc/bin", "EXTRA": "yes"})
	gotMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		gotMap[k] = v
	}
	if gotMap["LANG"] != "C" {
		t.Errorf("whitelisted LANG dropped: %v", gotMap)
	}
	if gotMap["PATH"] != "/svc/bin" || gotMap["EXTRA"] != "yes" {
		t.Errorf("explicit overlay missing: %v", gotMap)
	}
}

func TestServiceEnv_precedence(t *testing.T) {
	dir := t.TempDir()
	gdot := filepath.Join(dir, "global.env")
	sdot := filepath.Join(dir, "svc.env")
	mustWriteEnvFile(t, gdot, "LAYER=global-dotenv\n")
	mustWriteEnvFile(t, sdot, "LAYER=svc-dotenv\n")

	cases := map[string]struct {
		toolchain map[string]string
		globalDot []string
		globalEnv map[string]string
		svcDot    []string
		svcEnv    map[string]string
		want      string
	}{
		"global env beats global dotenv": {
			globalDot: []string{gdot},
			globalEnv: map[string]string{"LAYER": "global-env"},
			want:      "global-env",
		},
		"global env beats toolchain": {
			toolchain: map[string]string{"LAYER": "toolchain"},
			globalEnv: map[string]string{"LAYER": "global-env"},
			want:      "global-env",
		},
		"service dotenv beats global env": {
			globalEnv: map[string]string{"LAYER": "global-env"},
			svcDot:    []string{sdot},
			want:      "svc-dotenv",
		},
		"service env beats everything": {
			toolchain: map[string]string{"LAYER": "toolchain"},
			globalDot: []string{gdot},
			globalEnv: map[string]string{"LAYER": "global-env"},
			svcDot:    []string{sdot},
			svcEnv:    map[string]string{"LAYER": "svc-env"},
			want:      "svc-env",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := serviceEnv(nil, c.toolchain, c.globalDot, c.globalEnv, c.svcDot, c.svcEnv)
			m := map[string]string{}
			for _, kv := range got {
				k, v, _ := strings.Cut(kv, "=")
				m[k] = v
			}
			if m["LAYER"] != c.want {
				t.Errorf("LAYER = %q, want %q", m["LAYER"], c.want)
			}
		})
	}
}

// Phase env: runtime{} overlays the base env{}; agent{} overlays on top
// only when alpha runs in --agent mode. Build env stays separate.
func TestPhaseEnv_precedence(t *testing.T) {
	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Runtime: &alphasfile.RuntimeConfig{
			Name:     "app",
			Env:      map[string]string{"LEVEL": "base", "KEEP": "1"},
			RunEnv:   map[string]string{"LEVEL": "runtime"},
			BuildEnv: map[string]string{"LEVEL": "build"},
			AgentEnv: map[string]string{"LEVEL": "agent", "QUIET": "1"},
		},
	}
	// runtime, no agent: runtime overrides base, agent NOT applied.
	got := phaseEnv(svc, svc.Runtime.RunEnv, false)
	if got["LEVEL"] != "runtime" || got["KEEP"] != "1" || got["QUIET"] != "" {
		t.Fatalf("runtime/no-agent wrong: %v", got)
	}
	// runtime, agent on: agent overlay wins and adds its keys.
	got = phaseEnv(svc, svc.Runtime.RunEnv, true)
	if got["LEVEL"] != "agent" || got["QUIET"] != "1" {
		t.Fatalf("runtime/agent wrong: %v", got)
	}
	// build phase is independent of runtime.
	got = phaseEnv(svc, svc.Runtime.BuildEnv, false)
	if got["LEVEL"] != "build" {
		t.Fatalf("build wrong: %v", got)
	}
	got = phaseEnv(svc, svc.Runtime.BuildEnv, true)
	if got["LEVEL"] != "agent" {
		t.Fatalf("build/agent overlay wrong: %v", got)
	}
}

func TestWaitReady_execProbeFollowsSysenvPolicy(t *testing.T) {
	t.Setenv("ZORDON_ALPHA_PROBE_SECRET", "leaked")
	t.Setenv("ZORDON_ALPHA_PROBE_ALLOWED", "visible")

	svc := &alphasfile.Service{
		Toolchain: alphasfile.ToolchainGo,
		Runtime: &alphasfile.RuntimeConfig{
			Name: "app",
			Readiness: &probe.Probe{
				Exec: &probe.ExecAction{
					Command: []string{"sh", "-c", `test -z "${ZORDON_ALPHA_PROBE_SECRET:-}" && test "$ZORDON_ALPHA_PROBE_ALLOWED" = "visible" && test "$SVC_VAR" = "ok"`},
					Env:     map[string]string{"PROBE_VAR": "1"},
				},
				Period:           10 * time.Millisecond,
				Timeout:          2 * time.Second,
				FailureThreshold: 1,
				SuccessThreshold: 1,
			},
		},
	}

	baseEnv := serviceEnv([]string{"ZORDON_ALPHA_PROBE_ALLOWED"}, nil, nil, nil, nil, map[string]string{"SVC_VAR": "ok"})
	log := zlog.New(io.Discard, false)
	if err := waitReady(t.Context(), svc, baseEnv, 0, log); err != nil {
		t.Fatalf("waitReady: %v", err)
	}
}

func mustWriteEnvFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
