package main

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/peterbourgon/ff/v4"
	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/tools"
)

func TestRootCommand_buildMaxCPUFlagAndEnv(t *testing.T) {
	rootNeg, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	err := rootNeg.Parse([]string{"--build.maxcpu=-1", "status"}, ff.WithEnvVarPrefix("ZORDON"))
	if err == nil || !strings.Contains(err.Error(), "invalid build.maxcpu") {
		t.Fatalf("Parse(--build.maxcpu=-1) err = %v, want invalid build.maxcpu error", err)
	}

	rootOK, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	if err := rootOK.Parse([]string{"start", "--build.maxcpu=4"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
		t.Fatalf("Parse(start --build.maxcpu=4): %v", err)
	}

	t.Setenv("ZORDON_BUILD_MAXCPU", "bad")
	rootEnv, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	err = rootEnv.Parse([]string{"status"}, ff.WithEnvVarPrefix("ZORDON"))
	if err == nil || !strings.Contains(err.Error(), "invalid build.maxcpu") {
		t.Fatalf("Parse(ZORDON_BUILD_MAXCPU=bad) err = %v, want invalid build.maxcpu error", err)
	}
}

func TestRootCommand_miseVersionFlagValidation(t *testing.T) {
	root, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	err := root.Parse([]string{"--mise.version=latest", "status"}, ff.WithEnvVarPrefix("ZORDON"))
	if err == nil || !strings.Contains(err.Error(), "invalid mise version") {
		t.Fatalf("Parse(--mise.version=latest) err = %v, want invalid mise version error", err)
	}

	rootOK, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	if err := rootOK.Parse([]string{"start", "--mise.version=2026.10.4"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
		t.Fatalf("Parse(start --mise.version=2026.10.4): %v", err)
	}
}

// TestCommandToolSubcommands pins the MCP command surface to the CLI surface:
// every subcommand except `mcp` becomes a tool. If a command is added or
// removed, this fails so the author confirms the MCP surface intentionally.
func TestCommandToolSubcommands(t *testing.T) {
	root, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})

	var all []string
	for _, s := range root.Subcommands {
		all = append(all, s.Name)
	}
	slices.Sort(all)
	wantAll := []string{"clean", "get", "mcp", "pkg", "plan", "start", "status", "stop", "sudo", "workspace"}
	if !slices.Equal(all, wantAll) {
		t.Fatalf("subcommands = %v; want %v (update the MCP surface intentionally)", all, wantAll)
	}

	var tools []string
	for _, s := range commandToolSubcommands(root) {
		tools = append(tools, s.Name)
	}
	slices.Sort(tools)
	wantTools := []string{"clean", "get", "pkg", "plan", "start", "status", "stop", "sudo", "workspace"}
	if !slices.Equal(tools, wantTools) {
		t.Errorf("command tools = %v; want %v (mcp excluded)", tools, wantTools)
	}
}

func TestCommandArgv(t *testing.T) {
	cases := map[string]struct {
		home        string
		miseVersion tools.MiseVersion
		buildMaxCPU buildquota.MaxCPU
		agent       bool
		testCfg     alphasfile.TestConfig
		name        string
		args        []string
		want        []string
	}{
		"full root context": {
			home:        "/x",
			miseVersion: "2026.10.4",
			buildMaxCPU: 4,
			agent:       true,
			testCfg:     alphasfile.TestConfig{Harness: true, LogPath: "/l"},
			name:        "status",
			args:        []string{"--foo"},
			want:        []string{"--home", "/x", "--mise.version", "2026.10.4", "--build.maxcpu", "4", "--agent", "--test-harness", "--test-log", "/l", "status", "--foo"},
		},
		"minimal": {
			name: "get",
			args: []string{"service.go.app.vars.port"},
			want: []string{"get", "service.go.app.vars.port"},
		},
		"home only": {
			home: "/home/.zordon",
			name: "plan",
			want: []string{"--home", "/home/.zordon", "plan"},
		},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := commandArgv(c.home, c.miseVersion, c.buildMaxCPU, c.agent, c.testCfg, c.name, c.args)
			if !slices.Equal(got, c.want) {
				t.Errorf("commandArgv = %v; want %v", got, c.want)
			}
		})
	}
}

func TestJoinOutput(t *testing.T) {
	cases := map[string]struct {
		parts []string
		want  string
	}{
		"skips empties":     {[]string{"", "a", ""}, "a"},
		"adds separator":    {[]string{"a", "b"}, "a\nb"},
		"respects trailing": {[]string{"a\n", "b"}, "a\nb"},
		"all empty":         {[]string{"", ""}, ""},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := joinOutput(c.parts...); got != c.want {
				t.Errorf("joinOutput(%q) = %q; want %q", c.parts, got, c.want)
			}
		})
	}
}

func TestRootCommand_zordonHomeError(t *testing.T) {
	cases := map[string][]string{
		"unset HOME with status":  {"status"},
		"tilde home with no HOME": {"--home", "~/x", "status"},
	}

	for hint, args := range cases {
		t.Run(hint, func(t *testing.T) {
			t.Setenv("HOME", "")
			t.Setenv("ZORDON_HOME", "")

			root, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
			err := root.ParseAndRun(t.Context(), args, ff.WithEnvVarPrefix("ZORDON"))
			if err == nil {
				t.Fatalf("ParseAndRun(%v) succeeded with unset HOME, want error", args)
			}
		})
	}
}

func TestAlphaRunArgs(t *testing.T) {
	cases := map[string]struct {
		home string
		want []string
	}{
		"forwards home when set": {
			home: "/tmp/custom-zordon-home",
			want: []string{
				"run",
				"--socket", "/tmp/alpha.sock",
				"--log-file", "/tmp/alpha.log",
				"--mise.version", "2026.10.4",
				"--build.maxcpu", "4",
				"--home", "/tmp/custom-zordon-home",
			},
		},
		"omits home when empty": {
			home: "",
			want: []string{
				"run",
				"--socket", "/tmp/alpha.sock",
				"--log-file", "/tmp/alpha.log",
				"--mise.version", "2026.10.4",
				"--build.maxcpu", "4",
			},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := alphaRunArgs("/tmp/alpha.sock", "/tmp/alpha.log", c.home, "2026.10.4", 4)
			if !slices.Equal(got, c.want) {
				t.Errorf("alphaRunArgs = %v, want %v", got, c.want)
			}
		})
	}
}
