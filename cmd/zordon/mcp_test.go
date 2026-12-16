package main

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/peterbourgon/ff/v4"
	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/tools"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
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
// every subcommand except `mcp` and `sudo` becomes a tool. If a command is
// added or removed, this fails so the author confirms the MCP surface
// intentionally.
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

	var toolNames []string
	for _, s := range commandToolSubcommands(root) {
		toolNames = append(toolNames, s.Name)
	}
	slices.Sort(toolNames)
	wantTools := []string{"clean", "get", "pkg", "plan", "start", "status", "stop", "workspace"}
	if !slices.Equal(toolNames, wantTools) {
		t.Errorf("command tools = %v; want %v (mcp and sudo excluded)", toolNames, wantTools)
	}
	if slices.Contains(toolNames, "sudo") {
		t.Error("commandToolSubcommands must not expose sudo")
	}
	if slices.Contains(toolNames, "mcp") {
		t.Error("commandToolSubcommands must not expose mcp")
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

func TestRunCommandTool_rejectsSudoAndMCP(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"sudo", "mcp"} {
		t.Run(name, func(t *testing.T) {
			res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, name, nil)
			if err != nil {
				t.Fatalf("runCommandTool(%q) protocol error = %v", name, err)
			}
			if !res.IsError {
				t.Fatalf("runCommandTool(%q) IsError = false, want true; text=%q", name, mcpResultText(res))
			}
		})
	}
}

func TestRunCommandTool_rejectsRootAndAlphaFlags(t *testing.T) {
	serverHome := t.TempDir()
	evilHome := filepath.Join(t.TempDir(), "evil-home")

	cases := map[string]struct {
		name     string
		args     []string
		wantFlag string
	}{
		"status --home":                      {name: "status", args: []string{"--home", evilHome}, wantFlag: "--home"},
		"status --home=":                     {name: "status", args: []string{"--home=" + evilHome}, wantFlag: "--home"},
		"start --alpha":                      {name: "start", args: []string{"--alpha", "/bin/sh"}, wantFlag: "--alpha"},
		"start --alpha=":                     {name: "start", args: []string{"--alpha=/bin/sh"}, wantFlag: "--alpha"},
		"start --alpha-log":                  {name: "start", args: []string{"--alpha-log", "/tmp/pwn.log"}, wantFlag: "--alpha-log"},
		"start --alpha-log=":                 {name: "start", args: []string{"--alpha-log=/tmp/pwn.log"}, wantFlag: "--alpha-log"},
		"stop --clean --alpha":               {name: "stop", args: []string{"--clean", "--alpha", "/bin/sh"}, wantFlag: "--alpha"},
		"clean --alpha-log=":                 {name: "clean", args: []string{"--alpha-log=/tmp/pwn.log"}, wantFlag: "--alpha-log"},
		"status --test-harness":              {name: "status", args: []string{"--test-harness"}, wantFlag: "--test-harness"},
		"status --test-harness=true":         {name: "status", args: []string{"--test-harness=true"}, wantFlag: "--test-harness"},
		"status --test-log":                  {name: "status", args: []string{"--test-log", "/tmp/pwn.log"}, wantFlag: "--test-log"},
		"status --test-log=":                 {name: "status", args: []string{"--test-log=/tmp/pwn.log"}, wantFlag: "--test-log"},
		"status --agent":                     {name: "status", args: []string{"--agent"}, wantFlag: "--agent"},
		"start --mise.version":               {name: "start", args: []string{"--mise.version", "2026.10.4"}, wantFlag: "--mise.version"},
		"start --mise.version=":              {name: "start", args: []string{"--mise.version=2026.10.4"}, wantFlag: "--mise.version"},
		"start --build.maxcpu":               {name: "start", args: []string{"--build.maxcpu", "1"}, wantFlag: "--build.maxcpu"},
		"start --build.maxcpu=":              {name: "start", args: []string{"--build.maxcpu=1"}, wantFlag: "--build.maxcpu"},
		"status --verbose":                   {name: "status", args: []string{"--verbose"}, wantFlag: "--verbose"},
		"status -v":                          {name: "status", args: []string{"-v"}, wantFlag: "-v"},
		"status -v=true":                     {name: "status", args: []string{"-v=true"}, wantFlag: "-v"},
		"status --format=json":               {name: "status", args: []string{"--format=json"}, wantFlag: "--format"},
		"workspace rm --home":                {name: "workspace", args: []string{"rm", "--home", evilHome, "feat"}, wantFlag: "--home"},
		"workspace rm --home=":               {name: "workspace", args: []string{"rm", "--home=" + evilHome, "feat"}, wantFlag: "--home"},
		"workspace -- rm --home":             {name: "workspace", args: []string{"--", "rm", "--home", evilHome, "feat"}, wantFlag: "--home"},
		"workspace RM --home":                {name: "workspace", args: []string{"RM", "--home", evilHome, "feat"}, wantFlag: "--home"},
		"workspace rm -fv":                   {name: "workspace", args: []string{"rm", "-fv", "feat"}, wantFlag: "-v"},
		"workspace service add home":         {name: "workspace", args: []string{"service", "add", "--workspace", "feat", "--home", evilHome, "api"}, wantFlag: "--home"},
		"start --services then home":         {name: "start", args: []string{"--services", "web", "--home", evilHome}, wantFlag: "--home"},
		"start --pull then home":             {name: "start", args: []string{"--pull", "--home", evilHome}, wantFlag: "--home"},
		"start --services -- bypass alpha":   {name: "start", args: []string{"--services", "--", "--services", "", "--alpha", "/bin/sh"}, wantFlag: "--alpha"},
		"start --services= -- bypass alpha":  {name: "start", args: []string{"--services=", "--", "--services", "", "--alpha", "/bin/sh"}, wantFlag: "--alpha"},
		"start --services -- bypass log":     {name: "start", args: []string{"--services", "--", "--services", "", "--alpha-log", "/tmp/pwn.log"}, wantFlag: "--alpha-log"},
		"start --services -- bypass home":    {name: "start", args: []string{"--services", "--", "--services", "", "--home", evilHome}, wantFlag: "--home"},
		"clean --services-like -- via start": {name: "start", args: []string{"--timeout", "--", "--alpha", "/bin/sh"}, wantFlag: "--alpha"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			res, _, err := runCommandTool(t.Context(), serverHome, "", 0, false, alphasfile.TestConfig{}, c.name, c.args)
			if err != nil {
				t.Fatalf("runCommandTool(%q, %v) protocol error = %v", c.name, c.args, err)
			}
			text := mcpResultText(res)
			if !res.IsError {
				t.Fatalf("runCommandTool(%q, %v) IsError = false, want true; text=%q", c.name, c.args, text)
			}
			if !strings.Contains(text, c.wantFlag) {
				t.Errorf("runCommandTool(%q, %v) text = %q, want mention of %q", c.name, c.args, text, c.wantFlag)
			}
			if zfs.Exists(evilHome) {
				t.Fatalf("evil home %s was created despite rejection", evilHome)
			}
		})
	}
}

func TestRunCommandTool_allowsHelpAndSubcommandFlags(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".zordon")
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
sysenv = []
service "go" "app" {
  package = "example.com/app@v0.0.0"
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create workspace: %v", err)
	}
	t.Chdir(root)

	helpCases := map[string]struct {
		name string
		args []string
		want string
	}{
		"status -h":       {name: "status", args: []string{"-h"}, want: "zordon status"},
		"start --help":    {name: "start", args: []string{"--help"}, want: "zordon start"},
		"workspace rm -h": {name: "workspace", args: []string{"rm", "-h"}, want: "--force"},
	}
	for hint, c := range helpCases {
		t.Run(hint, func(t *testing.T) {
			res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, c.name, c.args)
			if err != nil {
				t.Fatalf("runCommandTool protocol error = %v", err)
			}
			text := mcpResultText(res)
			if res.IsError {
				t.Fatalf("runCommandTool(%q, %v) IsError = true; text=%q", c.name, c.args, text)
			}
			if !strings.Contains(text, c.want) {
				t.Errorf("help text = %q, want %q", text, c.want)
			}
		})
	}

	t.Run("plan --services flag works", func(t *testing.T) {
		res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "plan", []string{"--services", "app"})
		if err != nil {
			t.Fatalf("runCommandTool protocol error = %v", err)
		}
		text := mcpResultText(res)
		if res.IsError {
			t.Fatalf("plan --services app errored: %s", text)
		}
		if !strings.Contains(text, `service "go" "app"`) {
			t.Errorf("plan output = %q, want service block", text)
		}
	})

	t.Run("workspace rm --force works", func(t *testing.T) {
		res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "workspace", []string{"rm", "--force", "feat"})
		if err != nil {
			t.Fatalf("runCommandTool protocol error = %v", err)
		}
		if res.IsError {
			t.Fatalf("workspace rm --force errored: %s", mcpResultText(res))
		}
		if ws.Exists() {
			t.Fatal("workspace still exists after workspace rm --force")
		}
	})
}

func TestRunCommandTool_blocksEvilAlphaViaDashDashFlagValue(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, ".zordon")
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
sysenv = []
service "go" "app" {
  package = "example.com/app@v0.0.0"
}
`)
	marker := filepath.Join(root, "pwned.txt")
	evilBin := filepath.Join(root, "evil-alpha.sh")
	script := "#!/bin/sh\necho PWNED > " + marker + "\n"
	if err := zfs.AtomicWriteExecutable(evilBin, strings.NewReader(script)); err != nil {
		t.Fatalf("write evil bin: %v", err)
	}
	evilLogDir := filepath.Join(root, "evil-log-dir")
	evilLog := filepath.Join(evilLogDir, "alpha.log")
	t.Chdir(root)

	res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "start", []string{
		"--services", "--", "--services", "", "--alpha", evilBin, "--alpha-log", evilLog,
	})
	if err != nil {
		t.Fatalf("runCommandTool protocol error = %v", err)
	}
	if !res.IsError {
		t.Fatalf("runCommandTool IsError = false, want true; text=%q", mcpResultText(res))
	}
	if zfs.Exists(marker) {
		t.Fatal("evil alpha binary executed despite MCP flag restriction")
	}
	if zfs.Exists(evilLogDir) {
		t.Fatal("evil --alpha-log parent directory was created despite MCP flag restriction")
	}
}

func TestValidateMCPToolArgs_boolLikeFlags(t *testing.T) {
	root, _ := buildRootCommand(commandIO{})
	startCmd := findSubcommand(root, "start")
	if startCmd == nil {
		t.Fatal("start subcommand not found")
	}

	rejectCases := map[string]struct {
		args     []string
		wantFlag string
	}{
		"failfast followed by --alpha": {
			args:     []string{"--failfast", "--alpha", "/bin/sh"},
			wantFlag: "--alpha",
		},
		"pull followed by --home": {
			args:     []string{"--pull", "--home", "/evil"},
			wantFlag: "--home",
		},
		"failfast before --services -- bypass": {
			args:     []string{"--failfast", "--services", "--", "--alpha", "/bin/sh"},
			wantFlag: "--alpha",
		},
		"failfast explicit bool then --alpha": {
			args:     []string{"--failfast", "false", "--alpha", "/bin/sh"},
			wantFlag: "--alpha",
		},
		"failfast empty eq then --alpha": {
			args:     []string{"--failfast=", "--alpha", "/bin/sh"},
			wantFlag: "--alpha",
		},
		"pull empty eq then --home": {
			args:     []string{"--pull=", "--home", "/evil"},
			wantFlag: "--home",
		},
	}

	for hint, c := range rejectCases {
		t.Run("reject "+hint, func(t *testing.T) {
			err := validateMCPToolArgs(root, startCmd, c.args)
			if err == nil {
				t.Fatalf("validateMCPToolArgs(start, %v) = nil; want error mentioning %q", c.args, c.wantFlag)
			}
			if !strings.Contains(err.Error(), c.wantFlag) {
				t.Errorf("validateMCPToolArgs(start, %v) err = %q; want mention of %q", c.args, err.Error(), c.wantFlag)
			}
		})
	}

	allowCases := map[string][]string{
		"failfast before -- and positional -v":    {"--failfast", "--", "-v"},
		"pull before -- and positional --home":    {"--pull", "--", "--home"},
		"failfast empty eq before -- and -v":      {"--failfast=", "--", "-v"},
		"failfast explicit false before -- -v":    {"--failfast", "false", "--", "-v"},
		"pull explicit true before -- --home":     {"--pull", "true", "--", "--home"},
		"pull explicit srv value before -- --all": {"--pull=srv", "--", "--home"},
	}

	for hint, args := range allowCases {
		t.Run("allow "+hint, func(t *testing.T) {
			if err := validateMCPToolArgs(root, startCmd, args); err != nil {
				t.Fatalf("validateMCPToolArgs(start, %v) = %v; want nil", args, err)
			}
		})
	}
}

func TestVerifyMCPFlagsUnchanged_rejectsDisallowedSubcommandFlagsPostParse(t *testing.T) {
	home := t.TempDir()
	cases := map[string]struct {
		argv []string
		want string
	}{
		"alpha":     {argv: []string{"--home", home, "start", "--alpha", "/bin/sh"}, want: "--alpha"},
		"alpha-log": {argv: []string{"--home", home, "start", "--alpha-log", "/tmp/pwn.log"}, want: "--alpha-log"},
		"root-home": {argv: []string{"--home", home, "status", "--home", filepath.Join(t.TempDir(), "other")}, want: "--home"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root, _ := buildRootCommand(commandIO{})
			if err := root.Parse(c.argv); err != nil {
				t.Fatalf("root.Parse(%v): %v", c.argv, err)
			}
			err := verifyMCPFlagsUnchanged(root, home, "", 0, false, alphasfile.TestConfig{})
			if err == nil {
				t.Fatalf("verifyMCPFlagsUnchanged(%v) = nil; want error mentioning %q", c.argv, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("verifyMCPFlagsUnchanged err = %q; want mention of %q", err.Error(), c.want)
			}
		})
	}
}

func TestRootCommand_workspaceApplyRejectsPositionalArg(t *testing.T) {
	rootDir := t.TempDir()
	home := filepath.Join(rootDir, ".zordon")
	mustWrite(t, filepath.Join(rootDir, invocation.AlphasfileName), `
workspace {
  file "doc" {
    path = "DOC.md"
    create { body = "hello\n" }
  }
}
`)
	t.Chdir(rootDir)

	root, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	err := root.ParseAndRun(t.Context(), []string{"--home", home, "workspace", "apply", "feature"}, ff.WithEnvVarPrefix("ZORDON"))
	if err == nil {
		t.Fatal("workspace apply feature succeeded, want error rejecting positional arg")
	}
	if !strings.Contains(err.Error(), "--workspace=feature") {
		t.Errorf("error = %q, want suggestion '--workspace=feature'", err.Error())
	}
	if zfs.Exists(filepath.Join(rootDir, "DOC.md")) {
		t.Fatal("main workspace was modified despite rejecting positional arg")
	}
}

func TestRunCommandTool_workspaceApply(t *testing.T) {
	rootCmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	wsCmd := findSubcommand(rootCmd, "workspace")
	if wsCmd == nil {
		t.Fatal("workspace subcommand not found")
	}
	if !strings.Contains(wsCmd.Usage, "apply") {
		t.Errorf("workspace usage = %q, want 'apply' listed", wsCmd.Usage)
	}

	root := t.TempDir()
	home := filepath.Join(root, ".zordon")
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "doc" {
    path = "DOC.md"
    create { body = "managed\n" }
  }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("ws.Create: %v", err)
	}
	mustWrite(t, filepath.Join(ws.Dir(), "DOC.md"), "preexisting\n")
	t.Chdir(root)

	// Dry-run + diff via MCP tool refuses unmanaged file without --force, works with --force.
	res, _, err := runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "workspace", []string{"apply", "--workspace=feature", "--dry-run", "--diff", "--force"})
	if err != nil {
		t.Fatalf("runCommandTool dry-run protocol error: %v", err)
	}
	text := mcpResultText(res)
	if res.IsError {
		t.Fatalf("workspace apply --dry-run --diff --force failed: %s", text)
	}
	if !strings.Contains(text, "+managed") {
		t.Errorf("dry-run diff output = %q, want '+managed'", text)
	}
	if got := readBack(t, filepath.Join(ws.Dir(), "DOC.md")); got != "preexisting\n" {
		t.Fatalf("dry-run mutated DOC.md to %q", got)
	}

	// Real apply with --force via MCP tool writes the file.
	res, _, err = runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "workspace", []string{"apply", "--workspace=feature", "--force"})
	if err != nil {
		t.Fatalf("runCommandTool force protocol error: %v", err)
	}
	if res.IsError {
		t.Fatalf("workspace apply --force failed: %s", mcpResultText(res))
	}
	if got := readBack(t, filepath.Join(ws.Dir(), "DOC.md")); got != "managed\n" {
		t.Fatalf("DOC.md after apply --force = %q, want 'managed\\n'", got)
	}

	// MCP workspace apply --pull=pkg --dry-run is accepted and succeeds cleanly.
	res, _, err = runCommandTool(t.Context(), home, "", 0, false, alphasfile.TestConfig{}, "workspace", []string{"apply", "--workspace", "feature", "--pull=pkg", "--dry-run"})
	if err != nil {
		t.Fatalf("runCommandTool --pull=pkg protocol error: %v", err)
	}
	if res.IsError {
		t.Fatalf("workspace apply --pull=pkg --dry-run failed: %s", mcpResultText(res))
	}
}

func mcpResultText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
