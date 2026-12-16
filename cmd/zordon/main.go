package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/parentwatch"
	"github.com/piotrkowalczuk/zordon/internal/probe"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/ring"
	"github.com/piotrkowalczuk/zordon/internal/summary"
	"github.com/piotrkowalczuk/zordon/internal/tools"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
	"github.com/piotrkowalczuk/zordon/internal/zversion"
)

// summaryTailLines is how many of each failed service's most recent
// log lines we keep for the post-failure summary block. 50 strikes a
// balance: enough to capture a stack trace or a "couldn't bind" cause,
// not so long that two failed services flood the terminal.
const summaryTailLines = 50

// failure is one row in the post-bringup summary: which service died
// and what alpha said about why. Captured in arrival order so the
// summary preserves cause→effect (first failure is usually the real
// cause; later failures are typically fallout).
type failure struct {
	service string
	err     string
}

// commandIO is where the command tree reads/writes. main wires it to the
// process stdio; the MCP server sets Stdin to nil and swaps in buffers so tool
// invocations never inherit the JSON-RPC stdio channels.
type commandIO struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func main() {
	// Ignore SIGPIPE on stdout/stderr. Go's default for SIGPIPE on the
	// std fds is to kill the process — fine for one-shot CLIs, fatal
	// for `zordon start | tail -N`: tail closes its read end after N
	// lines and the next zordon log line sees a broken pipe, taking
	// zordon down mid-bringup and leaving alpha + service children
	// orphaned. Signal.Notify with no select drains the signal into
	// the channel buffer where it's silently dropped — equivalent to
	// SIG_IGN for our purposes.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	if versionRequested(os.Args[1:]) {
		fmt.Println(zversion.Line("zordon"))
		return
	}

	rootCmd, agent := buildRootCommand(commandIO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})

	err := rootCmd.ParseAndRun(context.Background(), os.Args[1:],
		ff.WithEnvVarPrefix("ZORDON"))
	switch {
	case errors.Is(err, ff.ErrHelp), errors.Is(err, ff.ErrNoExec):
		fmt.Fprintln(os.Stderr, ffhelp.Command(rootCmd))
		os.Exit(0)
	case err != nil:
		zlog.New(os.Stderr, *agent).Error("zordon", "%v", err)
		os.Exit(1)
	}
}

// buildRootCommand assembles the full ff command tree, wiring every command's
// output to stdio. It returns the agent flag pointer so main can honor it when
// formatting a fatal error. The tree is rebuilt per call with fresh flag
// pointers, so the MCP server can both introspect it (to generate one tool per
// command) and re-run a single command against capture buffers without sharing
// parse state with the live process.
func buildRootCommand(stdio commandIO) (*ff.Command, *bool) {
	rootFlags := ff.NewFlagSet("zordon")
	verbose := rootFlags.Bool('v', "verbose", "verbose logging")
	agent := rootFlags.BoolLong("agent", "agent mode: machine-friendly logs '<ms-since-start> <src> <LEVEL> <msg>' and --format=agent unless --format is given")
	format := rootFlags.StringLong("format", "", "output format of commands that report: text, agent or json (default: agent under --agent, else text)")
	var home, testLog zfs.DirName
	var miseVersion tools.MiseVersion
	var buildMaxCPU buildquota.MaxCPU
	rootFlags.Value(0, "home", &home, "directory holding zordon's host-wide state (env: ZORDON_HOME; defaults to ~/.zordon)")
	rootFlags.Value(0, "mise.version", &miseVersion, "mise version to bootstrap and run (env: ZORDON_MISE_VERSION)")
	rootFlags.Value(0, "build.maxcpu", &buildMaxCPU, "max CPU cores per build or toolchain compilation step; 0 = auto (cpus-2 when >4 cores, else cpus) (env: ZORDON_BUILD_MAXCPU)")
	testHarness := rootFlags.BoolLong("test-harness", "enable test:: HCL functions (env: ZORDON_TEST_HARNESS; conformance harness use only)")
	rootFlags.Value(0, "test-log", &testLog, "path test::log() writes to (env: ZORDON_TEST_LOG; only used when --test-harness)")
	rootCmd := &ff.Command{
		Name:  "zordon",
		Usage: "zordon [FLAGS] <SUBCOMMAND>",
		Flags: rootFlags,
		// --version is handled before ff parses (see versionRequested), so it
		// cannot advertise itself through the flag set.
		LongHelp: "Print the build identity with `zordon --version`.",
	}
	_ = home // resolved later through zfs.ZordonHome() when needed

	testCfg := func() alphasfile.TestConfig {
		return alphasfile.TestConfig{Harness: *testHarness, LogPath: testLog.Path()}
	}
	homeAndKeychain := func() (string, zlock.GlobalKeychain, error) {
		h, err := zfs.ZordonHome(home.Path())
		if err != nil {
			return "", zlock.GlobalKeychain{}, err
		}
		return h, zlock.NewGlobalKeychain(h), nil
	}

	// start
	startFlags := ff.NewFlagSet("start").SetParent(rootFlags)
	startAlphaBin := startFlags.StringLong("alpha", "alpha", "alpha binary (name on $PATH or absolute path)")
	startAlphaLog := startFlags.StringLong("alpha-log", "", "log file for alpha (default: <tmpdir>/alpha-<workspace-hash>.log)")
	startTimeout := startFlags.DurationLong("timeout", 30*time.Second, "max wait for old alpha teardown and new alpha to become ready")
	// Failfast defaults to true (the safe stance for local dev: surface
	// the first failure rather than letting other services flap behind
	// it). BoolLongDefault, unlike BoolLong + post-registration pointer
	// mutation, also makes `--help` print "(default: true)" so users
	// know they need `--failfast=false` to opt out.
	startFailfast := startFlags.BoolLongDefault("failfast", true, "abort bringup and shut down alpha on first service failure")
	startServices := startFlags.StringLong("services", "", "services to bring up, comma/space-separated (env: ZORDON_SERVICES); merged with any positional [service ...] args")
	startSummary := startFlags.BoolLong("summary", "after a successful start, print a per-service/per-provision timing summary (also shown by -v)")
	var startPull pullFlag
	startFlags.ValueLong("pull", &startPull, "move to the newest commit of their ref, and lock there: srv the git sources of the services started, pkg the repositories the Alphasfile requires, all both; bare --pull is all (write --pull=srv, not --pull srv)")
	startCmd := &ff.Command{
		Name:      "start",
		Usage:     "zordon start [FLAGS] [service ...]",
		ShortHelp: "ensure alpha is running and push the Alphasfile config (--services/ZORDON_SERVICES or positional args bring up just that subset)",
		Flags:     startFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runStart(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdout, *startAlphaBin, *startAlphaLog, *startTimeout, *startFailfast, *verbose, *agent, *startSummary,
				startPull, parsePicks(append(strings.Fields(*startServices), args...)),
				zordonHome, kc, miseVersion, buildMaxCPU,
				testCfg())
		},
	}

	// status
	statusFlags := ff.NewFlagSet("status").SetParent(rootFlags)
	statusCmd := &ff.Command{
		Name:      "status",
		Usage:     "zordon status",
		ShortHelp: "query the running alpha for its state (--format text, agent or json; see docs/reference/status-formats.md)",
		Flags:     statusFlags,
		Exec: func(ctx context.Context, args []string) error {
			f, err := outputFormat(*format, *agent)
			if err != nil {
				return err
			}
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			if f == FormatText {
				return runStatus(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdout, zordonHome, kc, testCfg())
			}
			return runStatusReport(ctx, stdio.Stdout, zordonHome, kc, testCfg(), f)
		},
	}

	// stop
	stopFlags := ff.NewFlagSet("stop").SetParent(rootFlags)
	stopClean := stopFlags.BoolLong("clean", "after the stack is down, run each provision's clean teardown snippet (= zordon stop → zordon clean)")
	stopAlphaBin := stopFlags.StringLong("alpha", "alpha", "alpha binary used for the --clean phase (name on $PATH or absolute path)")
	stopAlphaLog := stopFlags.StringLong("alpha-log", "", "log file for the transient alpha during --clean (default: <tmpdir>/alpha-<workspace-hash>.log)")
	stopTimeout := stopFlags.DurationLong("timeout", 30*time.Second, "max wait for the stack to stop and the transient alpha to become ready during --clean")
	stopCmd := &ff.Command{
		Name:      "stop",
		Usage:     "zordon stop [--clean]",
		ShortHelp: "shut down the invocation level's running alpha without loading Alphasfile (works if broken or deleted; --clean still requires a valid Alphasfile for teardown)",
		Flags:     stopFlags,
		Exec: func(ctx context.Context, args []string) error {
			log := zlog.New(stdio.Stderr, *agent)
			stopped, err := runStop(ctx, log)
			if err != nil {
				return err
			}
			if *stopClean {
				zordonHome, kc, err := homeAndKeychain()
				if err != nil {
					return err
				}
				return runClean(ctx, log, *stopAlphaBin, *stopAlphaLog, *stopTimeout, *verbose, *agent, stopped, zordonHome, kc, miseVersion, buildMaxCPU, testCfg())
			}
			return nil
		},
	}

	// sudo
	sudoFlags := ff.NewFlagSet("sudo").SetParent(rootFlags)
	sudoCmd := &ff.Command{
		Name:      "sudo",
		Usage:     "zordon sudo",
		ShortHelp: "run the idempotent privileged hooks for the whole federation chain",
		Flags:     sudoFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runSudo(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdin, stdio.Stderr, zordonHome, kc, testCfg())
		},
	}

	// workspace (parent + nested create/list/rm/service as full ff subcommands
	// — not a hand-rolled args switch — so each gets ff's own parsing, usage
	// and -h).
	wsFlags := ff.NewFlagSet("workspace").SetParent(rootFlags)
	wsCmd := &ff.Command{
		Name:      "workspace",
		Usage:     "zordon workspace <create|apply|list|rm|service> [args]",
		ShortHelp: "manage parallel workspaces (isolated state/ports over the same Alphasfile)",
		Flags:     wsFlags,
		// No Exec: bare `zordon workspace` prints help listing the subcommands.
	}
	wsCreateFlags := ff.NewFlagSet("create").SetParent(wsFlags)
	var wsCreatePull wsPullFlag
	wsCreateFlags.ValueLong("pull", &wsCreatePull, "move remote workspace-imported repositories to the newest commit of their ref and lock there (bare --pull or --pull=pkg)")
	wsCreateCmd := &ff.Command{
		Name:      "create",
		Usage:     "zordon workspace create [--pull[=pkg]] <name> [service[@rev] ...]",
		ShortHelp: "create a workspace and check out its workspaceable services",
		Flags:     withoutEnvFlags(wsCreateFlags, "pull"),
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runWorkspaceCreate(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdout, args, wsCreatePull.pkg, zordonHome, kc)
		},
	}
	wsListFlags := ff.NewFlagSet("list").SetParent(wsFlags)
	wsListCmd := &ff.Command{
		Name:      "list",
		Usage:     "zordon workspace list",
		ShortHelp: "list the workspaces of the current project",
		Flags:     wsListFlags,
		Exec: func(ctx context.Context, args []string) error {
			return runWorkspaceList(stdio.Stdout)
		},
	}
	wsRmFlags := ff.NewFlagSet("rm").SetParent(wsFlags)
	wsRmForce := wsRmFlags.Bool('f', "force", "remove the workspace even if its alpha is still running")
	wsRmCmd := &ff.Command{
		Name:      "rm",
		Usage:     "zordon workspace rm [--force] <name>",
		ShortHelp: "remove a workspace directory",
		Flags:     withoutEnvFlags(wsRmFlags, "force"),
		Exec: func(ctx context.Context, args []string) error {
			_, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runWorkspaceRm(zlog.New(stdio.Stderr, *agent), args, *wsRmForce, kc)
		},
	}
	// workspace service add/rm: manage individual service checkouts inside an
	// existing workspace. The target workspace is a --workspace flag value (not
	// a positional), so the name never collides with the add/rm tokens;
	// --services mirrors `zordon start --services`.
	wsServiceFlags := ff.NewFlagSet("service").SetParent(wsFlags)
	wsServiceCmd := &ff.Command{
		Name:      "service",
		Usage:     "zordon workspace service <add|rm> --workspace <name> --services <svc,...>",
		ShortHelp: "add or remove individual service checkouts in an existing workspace",
		Flags:     wsServiceFlags,
		// No Exec: bare `zordon workspace service` prints help.
	}
	wsServiceAddFlags := ff.NewFlagSet("add").SetParent(wsServiceFlags)
	var wsAddWorkspace invocation.WorkspaceName
	mustAddFlag(wsServiceAddFlags, ff.FlagConfig{
		LongName:  "workspace",
		Value:     &wsAddWorkspace,
		Usage:     "target workspace (created with zordon workspace create)",
		NoDefault: true,
	})
	wsAddServices := wsServiceAddFlags.StringLong("services", "", "services to check out, comma/space-separated; items may be service[@rev]; merged with positional args")
	wsServiceAddCmd := &ff.Command{
		Name:      "add",
		Usage:     "zordon workspace service add --workspace <name> --services <svc[@rev],...>",
		ShortHelp: "check out additional services into an existing workspace",
		Flags:     withoutEnvFlags(wsServiceAddFlags, "workspace"),
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runWorkspaceServiceAdd(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdout, wsAddWorkspace,
				parsePicks(append(strings.Fields(*wsAddServices), args...)), zordonHome, kc)
		},
	}
	wsServiceRmFlags := ff.NewFlagSet("rm").SetParent(wsServiceFlags)
	var wsRmWorkspace invocation.WorkspaceName
	mustAddFlag(wsServiceRmFlags, ff.FlagConfig{
		LongName:  "workspace",
		Value:     &wsRmWorkspace,
		Usage:     "target workspace",
		NoDefault: true,
	})
	wsRmServices := wsServiceRmFlags.StringLong("services", "", "services to detach, comma/space-separated; merged with positional args")
	wsServiceRmCmd := &ff.Command{
		Name:      "rm",
		Usage:     "zordon workspace service rm --workspace <name> --services <svc,...>",
		ShortHelp: "detach service checkouts from an existing workspace",
		Flags:     withoutEnvFlags(wsServiceRmFlags, "workspace"),
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runWorkspaceServiceRm(ctx, zlog.New(stdio.Stderr, *agent), stdio.Stdout, wsRmWorkspace,
				parsePicks(append(strings.Fields(*wsRmServices), args...)), zordonHome, kc)
		},
	}
	// workspace apply: re-render the top-level `workspace { file ... }` block
	// into an existing workspace. `create` already does this for a new one;
	// this is how an edited Alphasfile reaches an existing workspace, and the
	// only way the project root ("main") ever gets its files at all.
	wsApplyFlags := ff.NewFlagSet("apply").SetParent(wsFlags)
	// Left at its zero value on purpose: unset means "the workspace I am in"
	// (see applyTarget). Pre-seeding it with main would make a plain `apply`
	// from inside a workspace rewrite the project root instead.
	var wsApplyWorkspace invocation.WorkspaceName
	mustAddFlag(wsApplyFlags, ff.FlagConfig{
		LongName:  "workspace",
		Value:     &wsApplyWorkspace,
		Usage:     "target workspace (default: the one the current directory is in)",
		NoDefault: true,
	})
	wsApplyDryRun := wsApplyFlags.BoolLong("dry-run", "show planned workspace file changes without writing or deleting anything")
	wsApplyDiff := wsApplyFlags.BoolLong("diff", "print unified diffs of planned file changes")
	wsApplyForce := wsApplyFlags.Bool('f', "force", "overwrite pre-existing unmanaged files declared by workspace imports")
	var wsApplyPull wsPullFlag
	wsApplyFlags.ValueLong("pull", &wsApplyPull, "move remote workspace-imported repositories to the newest commit of their ref and lock there (bare --pull or --pull=pkg)")
	wsApplyCmd := &ff.Command{
		Name:      "apply",
		Usage:     "zordon workspace apply [--workspace <name>] [--dry-run] [--diff] [--force] [--pull[=pkg]]",
		ShortHelp: "write the declared workspace files into an existing workspace",
		Flags:     withoutEnvFlags(wsApplyFlags, "workspace", "dry-run", "diff", "force", "pull"),
		Exec: func(ctx context.Context, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("unexpected argument %q; pass --workspace=%s", args[0], args[0])
			}
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runWorkspaceApply(zlog.New(stdio.Stderr, *agent), stdio.Stdout, wsApplyWorkspace, *wsApplyDryRun, *wsApplyDiff, *wsApplyForce, wsApplyPull.pkg, zordonHome, kc)
		},
	}
	wsServiceCmd.Subcommands = []*ff.Command{wsServiceAddCmd, wsServiceRmCmd}
	wsCmd.Subcommands = []*ff.Command{wsCreateCmd, wsListCmd, wsRmCmd, wsApplyCmd, wsServiceCmd}

	// plan
	planFlags := ff.NewFlagSet("plan").SetParent(rootFlags)
	planServices := planFlags.StringLong("services", "", "services to render, comma/space-separated (env: ZORDON_SERVICES); merged with any positional [service ...] args")
	planCmd := &ff.Command{
		Name:      "plan",
		Usage:     "zordon plan [FLAGS] [service ...]",
		ShortHelp: "render the resolved Alphasfile chain with every interpolation baked to a concrete value (--services/ZORDON_SERVICES or positional args render just that subset of the invocation level); errors on the first unresolvable expression",
		Flags:     planFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runPlan(ctx, stdio.Stdout, zordonHome, kc, parsePicks(append(strings.Fields(*planServices), args...)), testCfg())
		},
	}

	// get
	getFlags := ff.NewFlagSet("get").SetParent(rootFlags)
	getCmd := &ff.Command{
		Name:      "get",
		Usage:     "zordon get <expr>",
		ShortHelp: "print a resolved value (dotted path or Go template) e.g. service.go.prometheus.vars.address",
		Flags:     getFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runGet(ctx, args, stdio.Stdout, zordonHome, kc, testCfg())
		},
	}

	// mcp
	mcpFlags := ff.NewFlagSet("mcp").SetParent(rootFlags)
	var mcpDir zfs.DirName
	mcpFlags.Value(0, "dir", &mcpDir, "project directory to serve — where the tools look for an Alphasfile (env: ZORDON_DIR; defaults to the current directory). Lets a client that does not launch in your project (e.g. a desktop MCP host) still target it.")
	mcpTransport := mcpFlags.StringLong("transport", transportStdio, "MCP transport, `stdio|http`: stdio is a client-launched subprocess; http is a host-side network service an isolated client reaches by URL (env: ZORDON_TRANSPORT)")
	// No ff-level default: an empty value is how Exec tells "unset" from "the
	// user asked for an address", which makes --listen with stdio an error
	// instead of a silently ignored flag.
	mcpListen := mcpFlags.StringLong("listen", "", "address to bind when --transport=http, as `host:port` (env: ZORDON_LISTEN; defaults to "+defaultMCPListen+"). Wildcard hosts are refused — name the interface the client reaches you on.")
	mcpAllowHost := mcpFlags.StringSetLong("allow-host", "extra `hostname` accepted in the Host header on a loopback --listen, repeatable (env: ZORDON_ALLOW_HOST). Needed when a sandbox dials this host by name rather than by loopback, e.g. --allow-host host.docker.internal.")
	mcpCmd := &ff.Command{
		Name:      "mcp",
		Usage:     "zordon mcp [--dir DIR] [--transport stdio|http] [--listen ADDR] [--allow-host HOST]",
		ShortHelp: "serve an MCP server over stdio or HTTP: every command plus every provision as a tool",
		Flags:     mcpFlags,
		Exec: func(ctx context.Context, args []string) error {
			listen, err := resolveMCPListen(*mcpTransport, *mcpListen)
			if err != nil {
				return err
			}
			if err := validateMCPAllowHosts(*mcpTransport, *mcpAllowHost); err != nil {
				return err
			}
			if dir := mcpDir.Path(); dir != "" {
				if err := zfs.Chdir(dir); err != nil {
					return fmt.Errorf("mcp --dir: %w", err)
				}
			}
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runMCP(ctx, stdio, mcpConfig{
				Transport:   *mcpTransport,
				Listen:      listen,
				AllowHosts:  *mcpAllowHost,
				Home:        zordonHome,
				Keychain:    kc,
				MiseVersion: miseVersion,
				BuildMaxCPU: buildMaxCPU,
				Agent:       *agent,
				Test:        testCfg(),
			})
		},
	}

	// clean
	cleanFlags := ff.NewFlagSet("clean").SetParent(rootFlags)
	cleanAlphaBin := cleanFlags.StringLong("alpha", "alpha", "alpha binary (name on $PATH or absolute path)")
	cleanAlphaLog := cleanFlags.StringLong("alpha-log", "", "log file for the transient alpha (default: <tmpdir>/alpha-<workspace-hash>.log)")
	cleanTimeout := cleanFlags.DurationLong("timeout", 30*time.Second, "max wait for old alpha teardown and the transient alpha to become ready")
	cleanCmd := &ff.Command{
		Name:      "clean",
		Usage:     "zordon clean [FLAGS]",
		ShortHelp: "run each provision's clean teardown snippet for the invocation level; the stack must be stopped first (or use zordon stop --clean)",
		Flags:     cleanFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runClean(ctx, zlog.New(stdio.Stderr, *agent), *cleanAlphaBin, *cleanAlphaLog, *cleanTimeout, *verbose, *agent, false, zordonHome, kc, miseVersion, buildMaxCPU, testCfg())
		},
	}

	// pkg (parent + nested get/update)
	pkgFlags := ff.NewFlagSet("pkg").SetParent(rootFlags)
	pkgCmd := &ff.Command{
		Name:      "pkg",
		Usage:     "zordon pkg <get|update> [args]",
		ShortHelp: "manage the versions of the remote repositories the Alphasfile imports",
		Flags:     pkgFlags,
	}
	pkgGetFlags := ff.NewFlagSet("get").SetParent(pkgFlags)
	pkgGetCmd := &ff.Command{
		Name:      "get",
		Usage:     "zordon pkg get <repo>@<ref>",
		ShortHelp: "require a repository at a branch, tag or commit (in the zordon.mod above the Alphasfile, or in the Alphasfile when there is none) and lock it",
		Flags:     pkgGetFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runPkgGet(stdio.Stdout, zordonHome, kc, args)
		},
	}
	pkgUpdateFlags := ff.NewFlagSet("update").SetParent(pkgFlags)
	pkgUpdateCmd := &ff.Command{
		Name:      "update",
		Usage:     "zordon pkg update [repo ...]",
		ShortHelp: "re-resolve the required repositories (all, or the named ones) to their newest commits and rewrite zordon.lock",
		Flags:     pkgUpdateFlags,
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, kc, err := homeAndKeychain()
			if err != nil {
				return err
			}
			return runUpdate(stdio.Stdout, zordonHome, kc, args)
		},
	}
	pkgCmd.Subcommands = []*ff.Command{pkgGetCmd, pkgUpdateCmd}

	rootCmd.Subcommands = append(rootCmd.Subcommands, startCmd, statusCmd, stopCmd, sudoCmd, wsCmd, getCmd, planCmd, cleanCmd, pkgCmd, mcpCmd)
	return rootCmd, agent
}

// walkUp resolves the project Alphasfile for the current run. It does NOT stop
// at the nearest Alphasfile blindly: it walks up to the nearest workspace
// boundary (a workspaces/<name> dir or a .workspace marker) first, so an
// Alphasfile buried in a service checkout below that boundary is shadowed, and
// the boundary's project Alphasfile (at or above it) is adopted instead. A run
// from any subdir therefore resolves to the enclosing project/workspace — like
// git from a subdir — instead of forking a nested stack (issue #73).
func walkUp() (string, error) {
	cwd, err := zfs.Getwd()
	if err != nil {
		return "", err
	}
	root, _, _, err := invocation.ResolveInvocation(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, invocation.AlphasfileName), nil
}

// pushConfigure streams one level's bringup and, on success, returns the
// start summary the daemon attached to EventDone (nil on failure). It does
// NOT render the summary: rendering waits until the whole log stream is done
// (see runStart), so the summary lands as a clean block after the logs, not
// mid-stream.
func pushConfigure(ctx context.Context, log *zlog.Logger, sock, afPath, fsHash, cfgHash string, parentDotenv []string, parentEnv map[string]string, af *alphasfile.Alphasfile, failfast, agent bool, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU, alphaLog string) (*summary.StartSummary, error) {
	log.Info("alpha", "Understood, Zordon!")

	conn, err := control.Dial(sock, 1*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)

	if err := enc.Write(&protocol.Request{
		Op: protocol.OpConfigure,
		Configure: &protocol.ConfigureArgs{
			AlphasfilePath: afPath,
			Alphasfile:     af,
			Failfast:       failfast,
			Agent:          agent,
			MiseVersion:    miseVersion.Version(),
			BuildMaxCPU:    buildMaxCPU.Int(),
			FsHash:         fsHash,
			CfgHash:        cfgHash,
			ParentDotenv:   parentDotenv,
			ParentEnv:      parentEnv,
		},
	}); err != nil {
		return nil, fmt.Errorf("send configure: %w", err)
	}

	// Clear the deadline for the streaming phase (bringup can take minutes)
	_ = conn.SetDeadline(time.Time{})

	log.Info("zordon", "config pushed (%d services, failfast=%v), streaming bringup logs", len(af.All()), failfast)

	// Tail buffers per service: we capture every EventLog into a ring
	// of summaryTailLines so that when bringup fails we can print a
	// focused "what each failed service was saying last" block at the
	// end — instead of forcing the user to scroll back through the
	// stream and re-derive cause from sequence.
	tails := map[string]*ring.Buffer{}
	tailOf := func(svc string) *ring.Buffer {
		b, ok := tails[svc]
		if !ok {
			b = ring.New(summaryTailLines)
			tails[svc] = b
		}
		return b
	}

	var failures []failure

	// finish prints the summary block (if any failures) and returns
	// the appropriate error. Called from every exit path so the
	// summary appears whether bringup ended on EventDone, EventError,
	// or an unexpected stream close.
	finish := func(streamErr error) error {
		if len(failures) > 0 {
			printFailureSummary(log, failures, tails, alphaLog)
		}
		switch {
		case streamErr != nil:
			return streamErr
		case len(failures) > 0:
			names := make([]string, len(failures))
			for i, f := range failures {
				names[i] = f.service
			}
			return fmt.Errorf("bringup finished with %d failure(s): %s", len(failures), strings.Join(names, ", "))
		}
		return nil
	}

	for {
		var ev protocol.Event
		if err := dec.Read(&ev); err != nil {
			// Stream died without an explicit verdict (EOF or read
			// error from alpha disappearing). Run the summary on
			// whatever failures we've already recorded — the first
			// service that died is almost always the real cause and
			// the alpha-side error after that is noise.
			return nil, finish(fmt.Errorf("recv event: %w", err))
		}
		switch ev.Kind {
		case protocol.EventLog:
			log.Service(ev.Service, ev.Stream, ev.Line)
			if ev.Service != "" {
				tailOf(ev.Service).Push(formatTailLine(ev.Stream, ev.Line))
			}
		case protocol.EventServiceStart:
			log.Info("alpha", "service start: %s", ev.Service)
		case protocol.EventServiceReady:
			log.Info("alpha", "service ready: %s", ev.Service)
		case protocol.EventServiceFail:
			log.Error("alpha", "service FAILED: %s: %s", ev.Service, ev.Error)
			failures = append(failures, failure{service: ev.Service, err: ev.Error})
		case protocol.EventDone:
			if len(failures) > 0 {
				return nil, finish(nil)
			}
			log.Info("zordon", "alpha ready, detaching")
			return ev.Summary, nil
		case protocol.EventError:
			return nil, finish(fmt.Errorf("alpha: %s", ev.Error))
		default:
			log.Info("zordon", "alpha sent unknown event kind=%q", ev.Kind)
		}
	}
}

// pushClean sends OpClean to a freshly-spawned transient alpha and streams
// its teardown output. Simpler than pushConfigure: clean never starts
// services, so there are no per-service ready/fail events or failure
// summary — just log lines until EventDone (success) or EventError.
func pushClean(ctx context.Context, log *zlog.Logger, sock, afPath, fsHash, cfgHash string, parentDotenv []string, parentEnv map[string]string, af *alphasfile.Alphasfile, agent bool, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU) error {
	conn, err := control.Dial(sock, 1*time.Second)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)

	if err := enc.Write(&protocol.Request{
		Op: protocol.OpClean,
		Configure: &protocol.ConfigureArgs{
			AlphasfilePath: afPath,
			Alphasfile:     af,
			Agent:          agent,
			MiseVersion:    miseVersion.Version(),
			BuildMaxCPU:    buildMaxCPU.Int(),
			FsHash:         fsHash,
			CfgHash:        cfgHash,
			ParentDotenv:   parentDotenv,
			ParentEnv:      parentEnv,
		},
	}); err != nil {
		return fmt.Errorf("send clean: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	log.Info("zordon", "clean requested (%d services), streaming", len(af.All()))

	for {
		var ev protocol.Event
		if err := dec.Read(&ev); err != nil {
			return fmt.Errorf("recv event: %w", err)
		}
		switch ev.Kind {
		case protocol.EventLog:
			log.Service(ev.Service, ev.Stream, ev.Line)
		case protocol.EventDone:
			log.Info("zordon", "clean complete")
			return nil
		case protocol.EventError:
			return fmt.Errorf("alpha: %s", ev.Error)
		default:
			// clean emits only log/done/error; ignore anything else.
		}
	}
}

// formatTailLine renders one EventLog payload for the summary tail.
// We prefix with the stream label so a reader can tell stdout from
// stderr at a glance — critical when the failure cause sat on stderr
// while stdout was happily printing routine progress.
func formatTailLine(stream, line string) string {
	switch stream {
	case "stdout", "stderr":
		return "[" + stream + "] " + line
	case "":
		return line
	default:
		return "[" + stream + "] " + line
	}
}

// printFailureSummary writes a structured block to the logger: one
// section per failed service, each carrying the alpha-reported error
// plus the tail of that service's own output. Order follows the
// failure-arrival order — usually first-failure-is-cause, the rest
// fallout.
//
// Goes through the standard zlog so test capture and the user's
// terminal both see it on stderr alongside the rest of zordon's
// chatter. No ANSI, no emoji — runs into CI / agent / piped contexts.
func printFailureSummary(log *zlog.Logger, failures []failure, tails map[string]*ring.Buffer, alphaLog string) {
	bar := strings.Repeat("-", 60)
	log.Error("zordon", "%s", bar)
	log.Error("zordon", "Bringup failed: %d service(s)", len(failures))
	for _, f := range failures {
		log.Error("zordon", "")
		log.Error("zordon", "  [%s] error: %s", f.service, f.err)
		buf, ok := tails[f.service]
		if !ok || buf.Len() == 0 {
			if alphaLog != "" {
				log.Error("zordon", "  [%s] (no service output captured; see alpha log %s)", f.service, alphaLog)
			} else {
				log.Error("zordon", "  [%s] (no service output captured)", f.service)
			}
			continue
		}
		lines := buf.Dump()
		log.Error("zordon", "  [%s] last %d line(s):", f.service, len(lines))
		for _, ln := range lines {
			log.Error("zordon", "      %s", ln)
		}
	}
	log.Error("zordon", "%s", bar)
}

// printStartSummary writes the success counterpart of printFailureSummary,
// but as a structured VIEW on stdout — plain fmt.Fprintf, no zlog timestamp/
// src/level prefix — following the same convention as status/get/plan (log
// chatter goes to stderr, the actual report goes to stdout). Without the
// per-line prefix the fixed-width columns align exactly. A 60-dash-delimited
// block lists each service's bringup phases (wait / build / spawn / ready /
// total) in start order, each service's per-dependency wait, then each
// provision's run. No ANSI/emoji, so it survives CI / agent / piped contexts.
// Rendered only behind --summary / -v.
func printStartSummary(out io.Writer, s *summary.StartSummary) {
	bar := strings.Repeat("-", 60)
	fmt.Fprintln(out, bar)

	head := fmt.Sprintf("Bringup complete: %d service(s)", len(s.Services))
	if len(s.Provisions) > 0 {
		head += fmt.Sprintf(", %d provision(s)", len(s.Provisions))
	}
	head += fmt.Sprintf(" in %s", fmtDur(s.TotalMS))
	fmt.Fprintln(out, head)

	if len(s.Services) > 0 {
		fmt.Fprintf(out, "  %-3s %-16s %-8s %8s %8s %8s %8s %8s\n",
			"#", "service", "toolchain", "build", "wait", "spawn", "ready", "total")
		for i, st := range s.Services {
			fmt.Fprintf(out, "  %-3d %-16s %-8s %8s %8s %8s %8s %8s\n",
				i+1, st.Name, st.Toolchain,
				fmtDur(st.BuildMS), fmtDur(st.WaitMS), fmtDur(st.SpawnMS), fmtDur(st.ReadyMS), fmtDur(st.TotalMS))
			if len(st.Deps) > 0 {
				fmt.Fprintln(out, "      after:")
				for _, d := range st.Deps {
					marker := ""
					if d.LongPole {
						marker = "   <- long pole"
					}
					fmt.Fprintf(out, "        %-30s %8s%s\n", d.Ref, fmtDur(d.WaitMS), marker)
				}
			}
		}
	}

	if len(s.Provisions) > 0 {
		fmt.Fprintln(out, "  provisions:")
		for _, pt := range s.Provisions {
			dur := fmtDur(pt.RunMS)
			if pt.Detached {
				if pt.RunMS == 0 {
					dur = "detached (running)"
				} else {
					dur += " (detached)"
				}
			}
			svc := pt.Service
			if svc == "" {
				svc = "?"
			}
			fmt.Fprintf(out, "    %-18s (%s) %s\n", pt.Name, svc, dur)
			if len(pt.After) > 0 {
				fmt.Fprintf(out, "      after: %s\n", strings.Join(pt.After, ", "))
			}
		}
	}

	fmt.Fprintln(out, bar)
}

// fmtDur renders a millisecond duration compactly: "0ms", "320ms", "1.80s".
func fmtDur(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.2fs", float64(ms)/1000)
}

// spawnAlpha starts alpha in workDir, waits for READY=1 on its handshake pipe,
// and returns a release function that closes the parent-death pipe write end.
// Callers must invoke release once bringup or teardown finishes; alpha releases
// its parentwatch lifeline right before sending EventDone, so closing after
// pushConfigure/pushClean never triggers a false parent-death shutdown and
// avoids leaking file descriptors across long-lived MCP sessions.
func spawnAlpha(alphaBin, alphaLog, sock, workDir, zordonHome string, timeout time.Duration, verbose bool, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU, log *zlog.Logger, extraEnv map[string]string) (func(), error) {
	logf := func(format string, a ...any) { log.Info("zordon", format, a...) }
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("pipe: %w", err)
	}
	parentR, parentW, err := parentwatch.Pipe()
	if err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, fmt.Errorf("parent pipe: %w", err)
	}

	cmd := exec.Command(alphaBin, alphaRunArgs(sock, alphaLog, zordonHome, miseVersion, buildMaxCPU)...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.Env = append(os.Environ(), "ZORDON_READY_FD="+strconv.Itoa(2+len(cmd.ExtraFiles)))
	parentwatch.Attach(cmd, parentR, "ZORDON_PARENT_FD")
	for k, v := range extraEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		_ = parentR.Close()
		_ = parentW.Close()
		return nil, fmt.Errorf("start alpha: %w", err)
	}
	logf("spawned alpha pid=%d log=%s", cmd.Process.Pid, alphaLog)
	_ = readyW.Close()
	_ = parentR.Close()

	var closeOnce sync.Once
	releaseParent := func() {
		closeOnce.Do(func() {
			_ = parentW.Close()
		})
	}

	readyCh := make(chan struct{})
	errCh := make(chan error, 1)
	go readHandshake(readyR, readyCh, errCh, logf, verbose)

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	select {
	case <-readyCh:
		logf("alpha ready (pid=%d)", cmd.Process.Pid)
		return releaseParent, nil
	case err := <-errCh:
		releaseParent()
		_ = cmd.Process.Kill()
		return nil, err
	case err := <-waitCh:
		releaseParent()
		if err == nil {
			return nil, errors.New("alpha exited before READY")
		}
		return nil, fmt.Errorf("alpha exited before READY: %w", err)
	case <-time.After(timeout):
		releaseParent()
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("timed out after %s waiting for READY", timeout)
	}
}

func readHandshake(r *os.File, readyCh chan<- struct{}, errCh chan<- error, logf func(string, ...any), verbose bool) {
	defer r.Close()
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			if verbose {
				logf("alpha: %s", line)
			}
			continue
		}
		switch key {
		case "STATUS":
			logf("alpha status: %s", value)
		case "VERSION":
			if msg := skewWarning(zversion.Get().Version, value); msg != "" {
				logf("%s", msg)
			}
		case "READY":
			if value == "1" {
				close(readyCh)
				return
			}
		case "ERROR":
			errCh <- fmt.Errorf("alpha reported error: %s", value)
			return
		default:
			if verbose {
				logf("alpha %s=%s", key, value)
			}
		}
	}
	if err := s.Err(); err != nil {
		errCh <- fmt.Errorf("read handshake: %w", err)
		return
	}
	errCh <- errors.New("alpha closed handshake without READY")
}

func runStatus(ctx context.Context, log *zlog.Logger, out io.Writer, zordonHome string, kc zlock.GlobalKeychain, testCfg alphasfile.TestConfig) error {

	// Status reports the whole federation chain, not just the invocation.
	levels, err := resolveChain(ctx, zordonHome, kc, testCfg)
	if err != nil {
		return err
	}

	wd, _ := zfs.Getwd()
	anyRunning := false
	for i, lv := range levels {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprint(out, statusHeader(lv, wd))
		up, err := readUpstream(lv.inv.StateDir)
		if err != nil {
			log.Warn("zordon", "%s: %v", lv.afPath, err)
		}
		if imports := statusImports(lv.tree, wd, up); imports != "" {
			fmt.Fprint(out, "\n"+imports)
		}
		if lv.state == nil {
			continue
		}
		anyRunning = true
		fmt.Fprint(out, "\n"+statusServices(ctx, lv.state, lv.inv.Workspace, up))
	}
	if !anyRunning {
		return errors.New("no alpha running in the federation chain")
	}
	return nil
}

// checkoutStatus renders a service's on-disk source state for `zordon status`:
// where its code is checked out and what branch/revision it currently sits on.
// It reads the working tree directly (client-side), so it also reveals when a
// developer has switched an editable worktree onto another branch — the case
// zordon reuses-with-a-warning rather than overwriting. Returns "" for services
// with no source checkout (use-only / pkg) or whose checkout isn't a git tree.
func checkoutStatus(ctx context.Context, s *alphasfile.Service, workspace string) string {
	co, ok := checkoutOf(ctx, s, workspace)
	if !ok {
		return ""
	}
	var where string
	switch {
	case co.Ref == "":
		where = "detached @ " + co.SHA
	case co.isDrifted():
		where = fmt.Sprintf("branch %s ⚠ not %s — building your branch", co.Ref, co.Want)
	default:
		where = "branch " + co.Ref
	}
	if s.Package.SrcMissing != "" {
		where += "; src " + s.Package.SrcMissing + " missing"
	}
	return fmt.Sprintf("checkout: %s (%s)", co.Path, where)
}

// checkout is where a service's source sits and which revision it is on.
type checkout struct {
	Path string // relative to the working directory when beneath it
	Ref  string // branch; "" when detached
	SHA  string // short revision of a detached HEAD
	Want string // canonical branch of an editable worktree; "" otherwise
}

func (c checkout) isDrifted() bool {
	return c.Want != "" && c.Ref != "" && c.Ref != c.Want
}

func checkoutOf(ctx context.Context, s *alphasfile.Service, workspace string) (checkout, bool) {
	if s.Runtime == nil || s.Package == nil {
		return checkout{}, false
	}
	co := s.Runtime.Checkout
	if co == "" || !zfs.Exists(filepath.Join(co, ".git")) {
		return checkout{}, false
	}
	head, err := exec.CommandContext(ctx, "git", "-C", co, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return checkout{}, false
	}
	out := checkout{Path: co}
	if wd, e := zfs.Getwd(); e == nil {
		if r, e := filepath.Rel(wd, co); e == nil && !strings.HasPrefix(r, "..") {
			out.Path = r
		}
	}
	ref := strings.TrimSpace(string(head))
	if ref == "HEAD" { // detached (a clone or a user checkout of a tag/commit)
		sha, _ := exec.CommandContext(ctx, "git", "-C", co, "rev-parse", "--short", "HEAD").Output()
		out.SHA = strings.TrimSpace(string(sha))
		return out, true
	}
	out.Ref = ref
	// An editable worktree is expected on its resolved workspace branch; a
	// mismatch means the user is building their own branch, not the canonical one.
	if s.Package.Editable {
		out.Want = s.Package.WorkspaceBranch
		if out.Want == "" {
			out.Want = alphasfile.DefaultBranchFor(workspace, s.Name())
		}
	}
	return out, true
}

// serviceState renders one service's state cell for `zordon status` out of
// what the running alpha reported. The live readiness probe fires ONLY for a
// service alpha already calls ready: alpha stops probing at that point, so a
// single-shot check is the only way to catch a service that degraded after
// bringup. Below `ready` alpha's own verdict is the truthful one — re-probing
// a service that is still being built would just print "connection refused"
// about a process that was never claimed to be up.
func serviceState(ctx context.Context, s *alphasfile.Service, status protocol.ServiceStatus) string {
	switch status.Readiness {
	case protocol.ReadinessReady:
		return fmt.Sprintf("running pid=%d%s", status.PID, liveHealth(ctx, s))
	case protocol.ReadinessProbing:
		return fmt.Sprintf("running pid=%d [probing]", status.PID)
	case protocol.ReadinessFailed:
		// No pid: alpha has already reaped the process group, so printing
		// the number it used to have only invites a stale `ps`.
		return "failed"
	}
	return "starting"
}

// liveHealth is the single-shot probe suffix. A service that declares no
// readiness has nothing to check — alpha called it ready on stabilization
// alone — so it takes alpha's word for it.
func liveHealth(ctx context.Context, s *alphasfile.Service) string {
	if err := healthErr(ctx, s); err != nil {
		return fmt.Sprintf(" [unhealthy: %v]", err)
	}
	return " [ready]"
}

const defaultProbePath = "/usr/local/bin:/usr/bin:/bin"

func healthErr(ctx context.Context, s *alphasfile.Service) error {
	if s.Runtime == nil || s.Runtime.Readiness == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return s.Runtime.Readiness.CheckWithOptions(pctx, probe.Options{BaseEnv: probeBaseEnv(s.Runtime)})
}

func probeBaseEnv(rt *alphasfile.RuntimeConfig) []string {
	pathVal := ""
	if rt != nil {
		if v := rt.RunEnv["PATH"]; v != "" {
			pathVal = v
		} else if v := rt.Env["PATH"]; v != "" {
			pathVal = v
		}
	}
	if pathVal == "" {
		pathVal = defaultProbePath
	}
	if rt != nil && rt.BinDir != "" {
		pathVal = rt.BinDir + string(zfs.PathListSeparator) + pathVal
	}
	return []string{"PATH=" + pathVal}
}

type stopWalkOutcome int

const (
	stopWalkMiss stopWalkOutcome = iota
	stopWalkStopped
	stopWalkBoundary
)

func runStop(ctx context.Context, log *zlog.Logger) (bool, error) {
	cwd, err := zfs.Getwd()
	if err != nil {
		return false, err
	}
	inv, err := resolveStopInvocation(cwd)
	if err != nil {
		if !errors.Is(err, invocation.ErrNoAlphasfile) {
			return false, err
		}
		outcome, stopErr := walkStopAncestors(ctx, log, cwd, map[string]struct{}{}, nil, nil, false)
		if stopErr != nil {
			return false, stopErr
		}
		if outcome != stopWalkMiss {
			return outcome == stopWalkStopped, nil
		}
		return false, err
	}
	return stopResolvedInvocation(ctx, log, cwd, inv)
}

func resolveStopInvocation(cwd string) (*invocation.InvocationState, error) {
	inv, err := invocation.NewInvocationState(cwd)
	if err == nil {
		if _, err := inv.WorkspaceName(); err != nil {
			return nil, err
		}
		return inv, nil
	}
	if !errors.Is(err, invocation.ErrNoAlphasfile) {
		return nil, err
	}
	realCwd, realErr := zfs.EvalExisting(cwd)
	if realErr != nil || realCwd == filepath.Clean(cwd) {
		return nil, err
	}
	inv, realInvErr := invocation.NewInvocationState(realCwd)
	if realInvErr != nil {
		if errors.Is(realInvErr, invocation.ErrNoAlphasfile) {
			return nil, err
		}
		return nil, realInvErr
	}
	if _, err := inv.WorkspaceName(); err != nil {
		return nil, err
	}
	return inv, nil
}

func stopResolvedInvocation(ctx context.Context, log *zlog.Logger, cwd string, inv *invocation.InvocationState) (bool, error) {
	invDir := filepath.Clean(inv.Dir)
	realInvDir, err := zfs.EvalExisting(invDir)
	if err != nil {
		realInvDir = invDir
	}

	invSocks := inv.SocketPaths()
	seen := make(map[string]struct{}, len(invSocks))
	for _, s := range invSocks {
		seen[s] = struct{}{}
	}

	// Only a main invocation can enclose a deleted federated child project; a
	// named workspace shadows nested manifests and markers inside its checkouts.
	if inv.Workspace == invocation.MainWorkspace {
		outcome, err := walkStopAncestors(
			ctx, log, cwd, seen,
			func(d string) bool { return d != realInvDir && zfs.Within(realInvDir, d) },
			func(d string) bool { return isStrictSubdirOfInvocation(d, invDir, realInvDir) },
			true,
		)
		if err != nil {
			return false, err
		}
		if outcome != stopWalkMiss {
			return outcome == stopWalkStopped, nil
		}
	}

	for _, sock := range invSocks {
		resp, err := control.Roundtrip(ctx, sock, &protocol.Request{Op: protocol.OpShutdown})
		if err != nil {
			if control.IsNotRunning(err) {
				continue
			}
			return false, err
		}
		if resp.Error != "" {
			return false, fmt.Errorf("alpha: %s", resp.Error)
		}
		log.Info("alpha", "shutdown requested (workspace=%s)", inv.Workspace)
		return true, nil
	}
	log.Info("zordon", "alpha is not running")
	return false, nil
}

func walkStopAncestors(
	ctx context.Context,
	log *zlog.Logger,
	cwd string,
	seen map[string]struct{},
	allowReal func(string) bool,
	allowLex func(string) bool,
	requireExplicitWorkspaceMarker bool,
) (stopWalkOutcome, error) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return stopWalkMiss, err
	}
	realCwd, err := zfs.EvalExisting(absCwd)
	if err != nil {
		realCwd = absCwd
	}

	realDir := realCwd
	lexDir := absCwd
	realActive := allowReal == nil || allowReal(realDir)
	lexActive := lexDir != realDir && (allowLex == nil || allowLex(lexDir))

	for realActive || lexActive {
		var stepReal, stepLex string
		if realActive {
			stepReal = realDir
			lexHint := ""
			if lexActive {
				if evalLex, err := zfs.EvalExisting(lexDir); err == nil && evalLex == realDir {
					lexHint = lexDir
				}
			}
			stopped, err := tryStopDir(ctx, log, realDir, lexHint, seen)
			if err != nil {
				return stopWalkMiss, err
			}
			if stopped {
				return stopWalkStopped, nil
			}
		}
		if lexActive {
			stepLex = lexDir
			stopped, err := tryStopDir(ctx, log, lexDir, "", seen)
			if err != nil {
				return stopWalkMiss, err
			}
			if stopped {
				return stopWalkStopped, nil
			}
		}

		// Both canonical and legacy sockets at this depth have been probed; do
		// not climb past a stopped zordon instance into an enclosing main or
		// federation parent.
		if (stepReal != "" && isDeletedInstanceBoundary(stepReal, requireExplicitWorkspaceMarker)) ||
			(stepLex != "" && isDeletedInstanceBoundary(stepLex, requireExplicitWorkspaceMarker)) {
			log.Info("zordon", "alpha is not running")
			return stopWalkBoundary, nil
		}

		if realActive {
			parent := filepath.Dir(realDir)
			if parent == realDir {
				realActive = false
			} else {
				realDir = parent
				realActive = allowReal == nil || allowReal(realDir)
			}
		}
		if lexActive {
			parent := filepath.Dir(lexDir)
			if parent == lexDir {
				lexActive = false
			} else {
				lexDir = parent
				lexActive = allowLex == nil || allowLex(lexDir)
			}
		}
	}
	return stopWalkMiss, nil
}

func tryStopDir(ctx context.Context, log *zlog.Logger, dir, lexHint string, seen map[string]struct{}) (bool, error) {
	inv, err := invocation.NewInvocationStateAt(dir)
	if err != nil {
		return false, err
	}
	for _, sock := range inv.SocketPaths() {
		if _, dup := seen[sock]; dup {
			continue
		}
		seen[sock] = struct{}{}
		resp, err := control.Roundtrip(ctx, sock, &protocol.Request{Op: protocol.OpShutdown})
		if err != nil {
			if control.IsNotRunning(err) {
				continue
			}
			return false, err
		}
		if resp.Error != "" {
			return false, fmt.Errorf("alpha: %s", resp.Error)
		}
		ws := inferDeletedWorkspace(dir)
		if ws == invocation.MainWorkspace && lexHint != "" {
			ws = inferDeletedWorkspace(lexHint)
		}
		log.Info("alpha", "shutdown requested (workspace=%s)", ws)
		return true, nil
	}
	return false, nil
}

func isStrictSubdirOfInvocation(dir, invDir, realInvDir string) bool {
	clean := filepath.Clean(dir)
	if clean == invDir {
		return false
	}
	if evalDir, err := zfs.EvalExisting(clean); err == nil {
		if evalDir == realInvDir {
			return false
		}
		if zfs.Within(realInvDir, evalDir) {
			return true
		}
	}
	return zfs.Within(invDir, clean)
}

// isDeletedInstanceBoundary reports whether dir is a zordon instance root or
// workspace boundary that a deleted-Alphasfile ancestor walk must not climb
// past. When requireExplicitWorkspaceMarker is false (no Alphasfile exists
// anywhere above cwd), any .../workspaces/<name> directory halts the walk
// fail-closed so `zordon stop` can never climb into an enclosing main or
// parent/global stack.
func isDeletedInstanceBoundary(dir string, requireExplicitWorkspaceMarker bool) bool {
	clean := filepath.Clean(dir)
	if isExistingDir(filepath.Join(clean, invocation.WorkspacesDirName, invocation.MainWorkspace)) {
		return true
	}
	ws, err := invocation.ParseWorkspaceName(filepath.Base(clean))
	if err != nil || ws.IsMain() {
		return false
	}
	if zfs.Exists(filepath.Join(clean, invocation.WorkspaceMarker)) {
		return true
	}
	parent := filepath.Dir(clean)
	if parent == clean || !strings.EqualFold(filepath.Base(parent), invocation.WorkspacesDirName) {
		return false
	}
	if !requireExplicitWorkspaceMarker {
		return true
	}
	return isExistingDir(filepath.Join(parent, invocation.MainWorkspace)) ||
		zfs.Exists(filepath.Join(clean, "alpha.log")) ||
		zfs.Exists(filepath.Join(clean, "alpha.lock"))
}

func isExistingDir(path string) bool {
	info, err := zfs.Stat(path)
	return err == nil && info.IsDir()
}

func inferDeletedWorkspace(dir string) string {
	clean := filepath.Clean(dir)
	ws, err := invocation.ParseWorkspaceName(filepath.Base(clean))
	if err != nil || ws.IsMain() {
		return invocation.MainWorkspace
	}
	if zfs.Exists(filepath.Join(clean, invocation.WorkspaceMarker)) {
		return ws.Name()
	}
	parent := filepath.Dir(clean)
	if parent != clean && strings.EqualFold(filepath.Base(parent), invocation.WorkspacesDirName) &&
		!zfs.Exists(filepath.Join(clean, invocation.WorkspacesDirName, invocation.MainWorkspace)) {
		return ws.Name()
	}
	return invocation.MainWorkspace
}

func alphaRunArgs(sock, alphaLog, zordonHome string, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU) []string {
	args := []string{
		"run",
		"--socket", sock,
		"--log-file", alphaLog,
		"--mise.version", miseVersion.Version(),
		"--build.maxcpu", buildMaxCPU.String(),
	}
	if zordonHome != "" {
		args = append(args, "--home", zordonHome)
	}
	return args
}

func mustAddFlag(fs *ff.FlagSet, cfg ff.FlagConfig) {
	if _, err := fs.AddFlag(cfg); err != nil {
		panic(err)
	}
}

// noEnvFlagSet prevents ff's env-var pass from populating named flags while
// keeping explicit CLI flags and ffhelp rendering intact.
type noEnvFlagSet struct {
	*ff.FlagSet
	noEnv map[string]bool
}

func withoutEnvFlags(fs *ff.FlagSet, names ...string) *noEnvFlagSet {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return &noEnvFlagSet{FlagSet: fs, noEnv: m}
}

func (s *noEnvFlagSet) WalkFlags(fn func(ff.Flag) error) error {
	return s.FlagSet.WalkFlags(func(f ff.Flag) error {
		if name, ok := f.GetLongName(); ok && s.noEnv[name] {
			return fn(noEnvFlag{Flag: f})
		}
		return fn(f)
	})
}

type noEnvFlag struct {
	ff.Flag
}

func (noEnvFlag) SetValue(string) error { return nil }
