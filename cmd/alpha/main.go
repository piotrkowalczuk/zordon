package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"
	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/barrier"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/daemon"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/lifecycle"
	"github.com/piotrkowalczuk/zordon/internal/logfilter"
	"github.com/piotrkowalczuk/zordon/internal/parentwatch"
	"github.com/piotrkowalczuk/zordon/internal/probe"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/registry"
	"github.com/piotrkowalczuk/zordon/internal/source"
	"github.com/piotrkowalczuk/zordon/internal/summary"
	"github.com/piotrkowalczuk/zordon/internal/tools"
	"github.com/piotrkowalczuk/zordon/internal/zenv"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
	"github.com/piotrkowalczuk/zordon/internal/znet"
	"github.com/piotrkowalczuk/zordon/internal/zversion"
)

// toolchainEnv blocks until the materialized toolchain entity for the
// given language reaches `ready` (or terminal failure), then returns
// its initial env: mise's `env --json` output, with tools.PostMiseEnv
// already merged in at install time, and the user's `toolchain.<lang>.env`
// overlay applied on top.
//
// This is the BASE the service's cmd.Env is built on — sysenv and the
// user's dotenv / service.env / phase env layer over it. The toolchain
// is the "initial environment", not the final overlay: per-service
// config from the user wins over toolchain defaults.
//
// Returns nil when the Alphasfile didn't pin this language — caller
// falls back to whatever's on PATH from sysenv.
//
// The install itself (EnsureMise / EnsureTools / mise install runtime
// version) happens ONCE per (lang, version) on a dedicated toolchainCtx
// goroutine launched at configure time — see bringupToolchain. The
// barrier wait here is belt-and-braces: in normal flow the implicit
// `toolchain.<lang>@ready` runtime.after dep has already gated the
// caller; this catches paths (provisions, build cmd) that might not
// have been gated explicitly.
func toolchainEnv(toolchainLang string, state *alphaState, log *zlog.Logger) (map[string]string, error) {
	_ = log // reserved for future "waited for ready" debug logs
	state.mu.RLock()
	tc := state.toolchains[toolchainLang]
	state.mu.RUnlock()
	if tc == nil {
		return nil, nil
	}
	select {
	case <-tc.lifecycle.Barrier("ready").Wait():
	case <-tc.lifecycle.Barrier(alphasfile.ToolchainTerminalFailure).Wait():
		if err := tc.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", tc.summaryLabel(), err)
		}
		return nil, fmt.Errorf("%s: install failed", tc.summaryLabel())
	case <-state.shutdownCh:
		return nil, fmt.Errorf("%s: alpha shutting down", tc.summaryLabel())
	}
	// toolchain.<lang>.env (userEnv) overrides mise's defaults — both
	// are "toolchain initial envs", but the explicit `env { ... }`
	// block inside the user's toolchain block is the more specific
	// statement of intent.
	return tc.env.Join(tc.userEnv), nil
}

// toolchainBinPaths blocks until the toolchain entity for key reaches ready
// (or terminal failure), then returns the bin dir(s) it contributes — the
// `mise env` delta cached on the toolchainCtx. nil when the language/pkg
// isn't pinned. The fs::service::bin counterpart to toolchainEnv: a
// provision in service A reaching for service B's binaries waits here for
// B's toolchain install, the same way toolchainEnv gates A's own.
func toolchainBinPaths(key string, state *alphaState, log *zlog.Logger) ([]string, error) {
	_ = log
	state.mu.RLock()
	tc := state.toolchains[key]
	state.mu.RUnlock()
	if tc == nil {
		return nil, nil
	}
	select {
	case <-tc.lifecycle.Barrier("ready").Wait():
	case <-tc.lifecycle.Barrier(alphasfile.ToolchainTerminalFailure).Wait():
		if err := tc.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", tc.summaryLabel(), err)
		}
		return nil, fmt.Errorf("%s: install failed", tc.summaryLabel())
	case <-state.shutdownCh:
		return nil, fmt.Errorf("%s: alpha shutting down", tc.summaryLabel())
	}
	return tc.binPaths, nil
}

// resolveSvcBin maps a fs::service::bin id (e.g. "service.pkg.postgres") to
// that service's toolchain bin dir(s). Unknown service or unpinned
// toolchain → nil (the binary then falls back to whatever PATH already
// provides); a toolchain that failed to install is logged and treated as
// nil. The id shape matches alphasfile's serviceID: service.<toolchain>.<name>.
func resolveSvcBin(serviceID string, state *alphaState, log *zlog.Logger) []string {
	state.mu.RLock()
	var svc *alphasfile.Service
	if state.config != nil {
		for _, s := range state.config.All() {
			if s.ID() == serviceID {
				svc = s
				break
			}
		}
	}
	state.mu.RUnlock()
	if svc == nil {
		log.Error("alpha", "fs::service::bin: unknown service %q", serviceID)
		return nil
	}
	dirs, err := toolchainBinPaths(toolchainKey(svc), state, log)
	if err != nil {
		log.Error("alpha", "fs::service::bin %s: %v", serviceID, err)
		return nil
	}
	return dirs
}

// toolchainStreamWriter line-buffers subprocess output during toolchain
// materialization, writing each line to alpha's log AND streaming it live over
// the control socket as EventLog attributed to entity (e.g. "toolchain/go").
type toolchainStreamWriter struct {
	mu         sync.Mutex
	buf        []byte
	entity     string
	streamKind string
	stream     *safeEncoder
	log        *zlog.Logger
}

func newToolchainStreamWriter(entity, streamKind string, stream *safeEncoder, log *zlog.Logger) *toolchainStreamWriter {
	return &toolchainStreamWriter{
		entity:     entity,
		streamKind: streamKind,
		stream:     stream,
		log:        log,
	}
}

func (w *toolchainStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			if len(w.buf) > 64*1024 {
				w.emitLocked(w.buf)
				w.buf = w.buf[:0]
			}
			break
		}
		w.emitLocked(w.buf[:idx])
		w.buf = w.buf[idx+1:]
	}
	return len(p), nil
}

func (w *toolchainStreamWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emitLocked(w.buf)
		w.buf = w.buf[:0]
	}
}

func (w *toolchainStreamWriter) emitLocked(raw []byte) {
	raw = bytes.TrimRight(raw, "\r")
	if i := bytes.LastIndexByte(raw, '\r'); i >= 0 {
		raw = raw[i+1:]
	}
	line := strings.TrimRight(string(raw), " \t")
	if line == "" {
		return
	}
	if w.log != nil {
		w.log.Service(w.entity, w.streamKind, line)
	}
	if w.stream != nil && !w.stream.IsClosed() {
		w.stream.Send(&protocol.Event{
			Kind:    protocol.EventLog,
			Service: w.entity,
			Stream:  w.streamKind,
			Line:    line,
		})
	}
}

// fsHashFromSocket extracts the fs_hash segment from an alpha socket
// path of the form `<tmpdir>/zordon-<fsHash>/alpha.sock`. Empty
// string if the path doesn't match — registry calls then skip,
// avoiding "all entries" misfires under unexpected layout.
func fsHashFromSocket(sockPath string) string {
	// Parent dir name is "zordon-<fsHash>".
	dir := filepath.Base(filepath.Dir(sockPath))
	const prefix = "zordon-"
	if !strings.HasPrefix(dir, prefix) {
		return ""
	}
	return strings.TrimPrefix(dir, prefix)
}

// relookupPath re-resolves cmd.Path against cmd.Env's PATH instead
// of whatever PATH was when exec.Command first called
// LookPath. Needed when:
//
//  1. exec.Command(name, ...) was constructed with a bare program
//     name. Go's LookPath ran immediately using os.Environ(), so
//     cmd.Path was locked to the FIRST PATH's result.
//  2. Later we overlay a different env (mise toolchain, dotenv, ...)
//     onto cmd.Env. PATH in cmd.Env now points at a different
//     install, but cmd.Path still references the original lookup.
//
// Without this, an explicit `build { cmd = ["go", "build", ...] }`
// would always invoke the system `go` even when toolchain.go is
// pinned to a different version via mise.
//
// No-op when:
//   - cmd.Path is already absolute or contains a path separator
//     (user passed an explicit path; honor it as-is).
//   - cmd.Env's PATH is empty (no overlay to apply).
//   - the lookup against the overlay PATH finds nothing (caller
//     gets a clean error from exec when it eventually runs).
func relookupPath(cmd *exec.Cmd) error {
	if cmd == nil || len(cmd.Args) == 0 {
		return nil
	}
	// Decide based on the ORIGINAL bare name in Args[0], not cmd.Path —
	// exec.Command's LookPath always writes an absolute Path even when
	// the caller passed a bare name, so cmd.Path being absolute is
	// uninformative. If Args[0] already has a separator the user
	// passed an explicit path; honor it.
	name := cmd.Args[0]
	if strings.ContainsAny(name, "/"+string(filepath.Separator)) {
		return nil
	}
	pathVar := ""
	for _, kv := range cmd.Env {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVar = rest
		}
	}
	if pathVar == "" {
		return nil
	}
	for _, dir := range filepath.SplitList(pathVar) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if zfs.IsExecutableFile(candidate) {
			cmd.Path = candidate
			// exec.Command cached a LookPath error against alpha's PATH;
			// Start() returns it even after we fix Path. Clear it now that
			// we've resolved against the overlay PATH.
			cmd.Err = nil
			return nil
		}
	}
	return fmt.Errorf("relookupPath: %q not found on cmd.Env PATH", name)
}

// killGroup sends sig to the process group led by pid. Every service /
// provision spawn sets Setpgid: true, so the process is its own group
// leader (pid == pgid) and a signal to the negative pid hits the whole
// group — the service plus any subprocesses it forked itself. Without
// this, only the group leader would receive the signal; its children
// would be reparented to init and linger as orphans.
//
// The function is best-effort: kill returns ESRCH if the group is
// already gone, which is fine because the caller's loop drains the
// done channel anyway.
func killGroup(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

// closeParentW closes the tommy parent-death pipe write end alpha holds
// for this service, once. Idempotent and nil-safe so every service exit
// path can call it without bookkeeping. Closing it is fd hygiene, not
// the death signal — the signal is alpha's own death closing it for us.
func closeParentW(sc *serviceCtx) {
	if sc != nil && sc.parentW != nil {
		_ = sc.parentW.Close()
		sc.parentW = nil
	}
}

// resolveTommyBin locates the tommy wrapper alpha interposes in front of
// every service. tommy is security-relevant — it is exec'd ahead of
// EVERY service — so resolution is deliberately NOT $PATH-based: a
// writable dir earlier on $PATH could otherwise substitute a malicious
// "tommy" into every spawn. Only two trusted sources, in order:
//
//  1. $ZORDON_TOMMY_BIN — an explicit operator/test override. Setting
//     alpha's environment is the same trust level as launching alpha,
//     so this is NOT an attacker-reachable redirection (it is not a
//     directory swap like $PATH); it exists so tests can pin a freshly
//     built binary and operators can relocate it deliberately.
//  2. a "tommy" sibling of alpha's OWN executable — the secure default.
//     That directory can't be substituted without write access next to
//     the alpha binary itself, and anyone with that can already replace
//     alpha, so nothing is gained. The make build (bin/alpha +
//     bin/tommy) and `go install ./cmd/...` (shared GOBIN) both satisfy
//     it with zero configuration.
//
// No $PATH fallback by design: tommy is exec'd ahead of EVERY service,
// so a writable dir earlier on $PATH must never be able to substitute a
// malicious "tommy" into every spawn. Returns "" when neither resolves;
// the caller logs loudly and falls back to spawning the service
// unwrapped (degraded — orphan guarantee lost — but bringup proceeds).
func resolveTommyBin(override string) string {
	if override != "" {
		return override
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "tommy")
		if zfs.IsExecutableFile(cand) {
			return cand
		}
	}
	return ""
}

// runConfig is the single typed config carried by `alpha run`. Every
// value is populated at flag-parse time from a CLI flag, an env var
// (auto-mapped via ff.WithEnvVarPrefix("ZORDON") — `--ready-fd` reads
// `ZORDON_READY_FD`, etc.), or the documented default. After main()
// nothing in the codebase reads the environment again — values flow
// down by parameter.
type runConfig struct {
	SockPath      string
	LogFile       string
	Stabilization time.Duration
	ShutdownGrace time.Duration
	Home          zfs.DirName              // resolved zordon home (--home → ZORDON_HOME; "" ⇒ host-wide registry/locks disabled)
	Keychain      zlock.GlobalKeychain     // host-wide lock keychain rooted at Home
	StateDir      zfs.DirName              // workspace state dir (--state-dir → ZORDON_STATE_DIR)
	TommyBin      zfs.DirName              // tommy wrapper override (--tommy-bin → ZORDON_TOMMY_BIN)
	Workspace     invocation.WorkspaceName // which workspace this alpha runs for (--workspace → ZORDON_WORKSPACE)
	MiseVersion   tools.MiseVersion        // mise binary version override (--mise.version → ZORDON_MISE_VERSION)
	BuildMaxCPU   buildquota.MaxCPU        // max CPU cores per build step (--build.maxcpu → ZORDON_BUILD_MAXCPU; 0 ⇒ auto)
	ReadyFD       zfs.FileDescriptor       // parent handshake fd (--ready-fd → ZORDON_READY_FD; 0 ⇒ no handshake)
	ParentFD      zfs.FileDescriptor       // parent-death pipe fd (--parent-fd → ZORDON_PARENT_FD; 0 ⇒ standalone)
}

func main() {
	if versionRequested(os.Args[1:]) {
		fmt.Println(zversion.Line("alpha"))
		return
	}

	rootCmd := newRootCommand(runAlpha)

	err := rootCmd.ParseAndRun(context.Background(), os.Args[1:],
		ff.WithEnvVarPrefix("ZORDON"))
	switch {
	case errors.Is(err, ff.ErrHelp), errors.Is(err, ff.ErrNoExec):
		fmt.Fprintln(os.Stderr, ffhelp.Command(rootCmd))
		os.Exit(0)
	case err != nil:
		fmt.Fprintf(os.Stderr, "alpha: %v\n", err)
		os.Exit(1)
	}
}

func newRootCommand(runFn func(context.Context, runConfig) error) *ff.Command {
	if runFn == nil {
		panic("alpha: newRootCommand requires non-nil runFn")
	}

	rootFlags := ff.NewFlagSet("alpha")
	rootCmd := &ff.Command{
		Name:  "alpha",
		Usage: "alpha [FLAGS] <SUBCOMMAND>",
		Flags: rootFlags,
		// --version bypasses ff (see versionRequested), so it cannot
		// advertise itself through the flag set.
		LongHelp: "Print the build identity with `alpha --version`.",
	}

	runFlags := ff.NewFlagSet("run").SetParent(rootFlags)
	logFile := runFlags.StringLong("log-file", "", "path for log output (default: <tmpdir>/alpha-<workspace-hash>.log)")
	sockPath := runFlags.StringLong("socket", "", "control socket path (required; usually injected by zordon)")
	stabilization := runFlags.DurationLong("stabilization", 1*time.Second, "how long a service must stay alive after spawn to be considered ready")
	shutdownGrace := runFlags.DurationLong("shutdown-grace", 2*time.Second, "time given to children to exit on SIGTERM before SIGKILL")
	var home, stateDir, tommyBin zfs.DirName
	var workspace invocation.WorkspaceName
	var miseVersion tools.MiseVersion
	var buildMaxCPU buildquota.MaxCPU
	runFlags.Value(0, "home", &home, "directory holding shared mise install and toolchain cache (env: ZORDON_HOME; defaults to ~/.zordon)")
	runFlags.Value(0, "state-dir", &stateDir, "workspace state directory (env: ZORDON_STATE_DIR)")
	runFlags.Value(0, "tommy-bin", &tommyBin, "tommy wrapper binary path (env: ZORDON_TOMMY_BIN; defaults to alpha-sibling lookup)")
	runFlags.Value(0, "workspace", &workspace, "workspace name this alpha runs for (env: ZORDON_WORKSPACE)")
	runFlags.Value(0, "mise.version", &miseVersion, "mise version to bootstrap and run (env: ZORDON_MISE_VERSION)")
	runFlags.Value(0, "build.maxcpu", &buildMaxCPU, "max CPU cores per build or toolchain compilation step; 0 = auto (cpus-2 when >4 cores, else cpus) (env: ZORDON_BUILD_MAXCPU)")
	var readyFD, parentFD zfs.FileDescriptor
	runFlags.Value(0, "ready-fd", &readyFD, "fd to signal READY=1 on once listening (env: ZORDON_READY_FD; 0 ⇒ no handshake)")
	runFlags.Value(0, "parent-fd", &parentFD, "inherited read-end fd of the parent-death pipe (env: ZORDON_PARENT_FD; 0 ⇒ standalone)")
	runCmd := &ff.Command{
		Name:      "run",
		Usage:     "alpha run --socket <path> [--log-file <path>]",
		ShortHelp: "run the alpha supervisor; signals readiness on --ready-fd if set",
		Flags:     ignoreEmptyEnvFlags(runFlags, "workspace"),
		Exec: func(ctx context.Context, args []string) error {
			zordonHome, err := zfs.ZordonHome(home.Path())
			if err != nil {
				return err
			}
			return runFn(ctx, runConfig{
				SockPath:      *sockPath,
				LogFile:       *logFile,
				Stabilization: *stabilization,
				ShutdownGrace: *shutdownGrace,
				Home:          zfs.DirName(zordonHome),
				Keychain:      zlock.NewGlobalKeychain(zordonHome),
				StateDir:      stateDir,
				TommyBin:      tommyBin,
				Workspace:     workspace,
				MiseVersion:   miseVersion,
				BuildMaxCPU:   buildMaxCPU,
				ReadyFD:       readyFD,
				ParentFD:      parentFD,
			})
		},
	}
	rootCmd.Subcommands = append(rootCmd.Subcommands, runCmd)
	return rootCmd
}

type writtenFile struct {
	path string
	info zfs.FileInfo
	sum  [32]byte
}

type alphaState struct {
	mu             sync.RWMutex
	startedAt      time.Time
	alphasfilePath string
	fsHash         string               // filesystem-location identity (== inv.FsHash)
	cfgHash        string               // manifest identity (Alphasfile+parent ctx); drives drift detection
	zordonHome     string               // ~/.zordon — host-wide registry root (empty ⇒ registry disabled)
	stateDir       string               // workspace state dir (--state-dir → ZORDON_STATE_DIR)
	sockPath       string               // control socket path (--socket); parent dir is inv.TmpDir
	keychain       zlock.GlobalKeychain // host-wide lock keychain rooted at zordonHome
	tommyBin       string               // path to the tommy wrapper interposed before every service (empty ⇒ spawn unwrapped)
	workspace      string               // workspace name this alpha runs for (== invocation.MainWorkspace by default)
	miseVersion    tools.MiseVersion    // mise version for EnsureMise (zero ⇒ tools.DefaultMiseVersion)
	buildLimiter   buildquota.Limiter   // serializes heavy builds and propagates the CPU quota
	parentDotenv   []string             // file-level dotenv paths inherited from federation parents
	parentEnv      map[string]string    // file-level inline env inherited from federation parents (deeper ancestor wins)
	agentMode      bool                 // configured via `zordon --agent`: apply agent{} env overlay
	config         *alphasfile.Alphasfile
	services       map[string]*serviceCtx   // keyed by service name
	provisions     map[string]*provisionCtx // keyed by provision ID ("service.<tc>.<svc>.runtime.provision.<name>")
	toolchains     map[string]*toolchainCtx // keyed by lang ("go", "rust", "ruby")
	readiness      map[string]string        // service name -> readiness state ("probing", "ready", "failed")
	files          []writtenFile            // file{} outputs written by this alpha to unlink on shutdown if still owned

	// shutdownCh is closed exactly once to signal whole-alpha shutdown.
	// Each service supervisor selects on it; the runAlpha main goroutine
	// selects on it; everything composes via channels. requestShutdown()
	// is the only writer.
	//
	// shutdownReason carries the human-readable cause of the close
	// (e.g. "failfast: api exited before ready", "SIGTERM received"). It
	// is set INSIDE shutdownOnce, BEFORE the close, so any goroutine that
	// observes the channel close sees the reason via channel-close
	// release semantics — no mutex needed for the read.
	shutdownCh      chan struct{}
	shutdownOnce    sync.Once
	shutdownReason  string
	shutdownCtxOnce sync.Once
	shutdownCtxVal  context.Context

	// life binds alpha's lifetime to zordon (the spawner) until the commit
	// point: a zordon death before then ends alpha via the daemon.
	// handleConfigure calls life.Release() the instant the first bringup
	// succeeds — BEFORE EventDone — so zordon's clean exit afterward is
	// ignored. Nil when alpha was launched standalone (no ZORDON_PARENT_FD).
	life *daemon.Lifeline

	// handlerDones: each accepted-conn goroutine appends a fresh
	// chan struct{} on entry and closes it on exit. drainedCh waits for
	// them all. Channel-uniform alternative to sync.WaitGroup so it
	// composes with select / context timeouts in shutdown sequencing.
	handlersMu   sync.Mutex
	handlerDones []chan struct{}

	// Per-primary mutex map so two services that share a git/dir
	// primary (monorepo case) don't race in Ensure (clone) when they
	// bring up in parallel. Sequential bringup masked this; once we
	// fan out, two goroutines would both stat-then-clone the same
	// bare path.
	primaryMu    sync.Mutex
	primaryLock_ map[string]*sync.Mutex
}

func (s *alphaState) primaryLockFor(path string) *sync.Mutex {
	s.primaryMu.Lock()
	defer s.primaryMu.Unlock()
	if s.primaryLock_ == nil {
		s.primaryLock_ = map[string]*sync.Mutex{}
	}
	mu, ok := s.primaryLock_[path]
	if !ok {
		mu = &sync.Mutex{}
		s.primaryLock_[path] = mu
	}
	return mu
}

// barrierTarget bundles the two channels alpha hands to any waiter on a
// barrier ref: target fires when the entity reaches the requested state,
// fail fires when the entity terminates in a state that means the target
// will never be reached. Waiters select on both so neither deadlock nor
// silent skip is possible.
type barrierTarget struct {
	target *barrier.Barrier
	fail   *barrier.Barrier
}

// resolveBarrier parses a canonical ref and returns the concrete
// barriers behind it. Grammar:
//
//	toolchain.<lang>@<state>                                    — toolchain barrier
//	service.<tc>.<svc>.build@<state>                            — service build barrier
//	service.<tc>.<svc>.runtime@<state>                          — service runtime barrier
//	service.<tc>.<svc>.runtime.provision.<name>@<state>          — provision barrier
//
// The path mirrors HCL block nesting (self-discoverable: see a block,
// guess the path). Returns an error for unknown entities (typo,
// dropped service, federation parent not in scope).
func (s *alphaState) resolveBarrier(ref string) (*barrierTarget, error) {
	at := strings.LastIndexByte(ref, '@')
	if at < 0 {
		return nil, fmt.Errorf("barrier ref %q has no @state suffix", ref)
	}
	entityID, state := ref[:at], lifecycle.State(ref[at+1:])
	// Toolchain ref: `toolchain.<key>` or `component.<c>.toolchain.<lang>`.
	// Checked first: neither form can be a service ref.
	if key, ok := alphasfile.ParseToolchainRef(entityID); ok {
		s.mu.RLock()
		tc := s.toolchains[key]
		s.mu.RUnlock()
		if tc == nil {
			return nil, fmt.Errorf("unknown toolchain %q (not pinned in Alphasfile.toolchain{})", entityID)
		}
		t := tc.Barrier(state)
		if t == nil {
			return nil, fmt.Errorf("toolchain %q has no %q state", entityID, state)
		}
		return &barrierTarget{target: t, fail: tc.TerminalFailure()}, nil
	}
	// Provision ref: ends with `.runtime.provision.<name>`.
	if found := strings.Contains(entityID, ".runtime.provision."); found {
		s.mu.RLock()
		pc := s.provisions[entityID]
		s.mu.RUnlock()
		if pc == nil {
			return nil, fmt.Errorf("unknown provision %q", entityID)
		}
		t := pc.Barrier(state)
		if t == nil {
			return nil, fmt.Errorf("provision %q has no %q state", entityID, state)
		}
		return &barrierTarget{target: t, fail: pc.TerminalFailure()}, nil
	}
	// Service build ref: ends with `.build` (and isn't a provision).
	// Check before `.runtime` so a future `service.X.build.subblock`
	// doesn't get misdispatched.
	if before, ok := strings.CutSuffix(entityID, ".build"); ok {
		svcName, ok := serviceNameOfRef(before)
		if !ok {
			return nil, fmt.Errorf("bad barrier entity ID %q", entityID)
		}
		s.mu.RLock()
		sc := s.services[svcName]
		s.mu.RUnlock()
		if sc == nil {
			return nil, fmt.Errorf("unknown service %q", entityID)
		}
		t := sc.BuildBarrier(state)
		if t == nil {
			return nil, fmt.Errorf("service %q has no %q build state", entityID, state)
		}
		return &barrierTarget{target: t, fail: sc.BuildTerminalFailure()}, nil
	}
	// Service runtime ref: ends with `.runtime` (and isn't a provision).
	if before, ok := strings.CutSuffix(entityID, ".runtime"); ok {
		svcName, ok := serviceNameOfRef(before)
		if !ok {
			return nil, fmt.Errorf("bad barrier entity ID %q", entityID)
		}
		s.mu.RLock()
		sc := s.services[svcName]
		s.mu.RUnlock()
		if sc == nil {
			return nil, fmt.Errorf("unknown service %q", entityID)
		}
		t := sc.Barrier(state)
		if t == nil {
			return nil, fmt.Errorf("service %q has no %q runtime state", entityID, state)
		}
		return &barrierTarget{target: t, fail: sc.TerminalFailure()}, nil
	}
	return nil, fmt.Errorf("bad barrier entity ID %q (expected toolchain.<key> | [component.<c>.]service.<tc>.<n>.{build,runtime[.provision.<p>]})", entityID)
}

// requestShutdown closes shutdownCh once and records why. The reason is
// surfaced in the SIGTERM log line of every supervisor that picks up
// the shutdown — so an operator skimming alpha.log can immediately
// tell whether the shutdown was a signal, an OpShutdown control op, or
// a specific failfast trigger.
func (s *alphaState) requestShutdown(reason string) {
	s.shutdownOnce.Do(func() {
		s.shutdownReason = reason
		close(s.shutdownCh)
	})
}

func (s *alphaState) shutdownCtx() context.Context {
	s.shutdownCtxOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-s.shutdownCh
			cancel()
		}()
		s.shutdownCtxVal = ctx
	})
	return s.shutdownCtxVal
}

func (s *alphaState) registerHandler() chan struct{} {
	done := make(chan struct{})
	s.handlersMu.Lock()
	s.handlerDones = append(s.handlerDones, done)
	s.handlersMu.Unlock()
	return done
}

// drainedCh returns a channel that closes once every registered handler's
// done channel is closed. Snapshot under lock so concurrent registrations
// don't races with the drain.
func (s *alphaState) drainedCh() <-chan struct{} {
	s.handlersMu.Lock()
	snapshot := append([]chan struct{}{}, s.handlerDones...)
	s.handlersMu.Unlock()
	out := make(chan struct{})
	go func() {
		for _, c := range snapshot {
			<-c
		}
		close(out)
	}()
	return out
}

// toolchainCtx is one materialized language pin (lang + version) —
// installing the interpreter via mise, installing the declared tools
// (gem install bundler, ...), then caching the resolved env so every
// service of that language can layer it onto cmd.Env in O(1) without
// re-running mise per spawn.
//
// One instance per (lang, version) declared in Alphasfile.Toolchain.
// Allocated and Reach("installing")'d in handleConfigure before any
// service goroutine sees its first `runtime.after` barrier; the
// bringupToolchain goroutine then drives EnsureMise → EnsureTools →
// MiseEnv and Reaches "ready" (or "failed") on completion.
//
// All operations are serialized per (lang, version) by kc.LockTool
// — same lock that prevented the gem-install race when applyToolchain-
// Env did this work inline.
type toolchainCtx struct {
	// key is the state.toolchains map key and barrier-ref segment
	// (`toolchain.<key>@ready`): the language label for the entrypoint's
	// pin, `<module>/<lang>` for a module's own pin. Empty means "same as
	// lang" (pkg entities and pre-module callers).
	key string
	// aliases are the other pin keys whose toolchain is identical to this
	// one; they share its install and its barriers instead of each
	// installing the same thing into the same directory.
	aliases []string
	lang    string
	version string
	// env is the result of `mise env --json <lang>@<version>`, set
	// before Reach("ready"). Read only after waiting on the ready
	// barrier — the write happens-before that close.
	env zenv.EnvironmentVariables
	// binPaths is the bin dir(s) this toolchain prepends to PATH (the
	// `mise env` delta). Set with env, before Reach("ready") — same
	// happens-before. fs::service::bin resolves to these.
	binPaths []string
	// userEnv is the Alphasfile-declared overlay (`toolchain { <lang>
	// { env = {...} } }`). Set at allocation; never mutated.
	userEnv zenv.EnvironmentVariables
	// tools is the name→version map of language-native tools to
	// install into this pinned interpreter (bundler@2.5.3, dlv@..., etc).
	tools map[string]string
	// isPkg marks a per-service `pkg` entity: the install verb is
	// `mise install <name>@<version>` (EnsurePackage) rather than the
	// language EnsureTools, and lang holds the mise tool ref (e.g.
	// "redis" / "aqua:etcd-io/etcd").
	isPkg bool
	// pkgTools marks the `toolchain { pkg { tools } }` pseudo-toolchain:
	// standalone mise-backend CLIs (mise-ref → version, e.g.
	// "aqua:ariga/atlas" → "0.29.0") that belong to no language. Each is
	// installed via EnsurePackage; their bin dirs are pooled into
	// binPaths behind fs::toolchain::bin(toolchain.pkg). lang/version are
	// unused in this mode.
	pkgTools map[string]string
	// installEnv (pkg only): the service's `build { env }` overlaid onto
	// the `mise install` — configure flags / build vars a source-compiled
	// backend needs (e.g. POSTGRES_EXTRA_CONFIGURE_OPTIONS). NOT applied
	// to the run env.
	installEnv zenv.EnvironmentVariables
	lifecycle  *lifecycle.Instance
	doneBar    *barrier.Barrier // Any(ready, failed)
	mu         sync.Mutex
	phase      string
	err        error
}

func newToolchainCtx(lang, version string, toolsMap map[string]string, userEnv zenv.EnvironmentVariables) *toolchainCtx {
	tc := &toolchainCtx{
		lang:      lang,
		version:   version,
		tools:     toolsMap,
		userEnv:   userEnv,
		lifecycle: lifecycle.NewInstance(alphasfile.ToolchainLifecycle),
		doneBar:   barrier.New(),
	}
	barrier.Any(tc.doneBar,
		tc.lifecycle.Barrier("ready"),
		tc.lifecycle.Barrier(alphasfile.ToolchainTerminalFailure))
	return tc
}

func (tc *toolchainCtx) Barrier(s lifecycle.State) *barrier.Barrier {
	if s == alphasfile.SyntheticStateDone {
		return tc.doneBar
	}
	return tc.lifecycle.Barrier(s)
}

func (tc *toolchainCtx) TerminalFailure() *barrier.Barrier {
	return tc.lifecycle.Barrier(alphasfile.ToolchainTerminalFailure)
}

func (tc *toolchainCtx) displayName() string {
	return "toolchain/" + cmp.Or(tc.key, tc.lang)
}

func (tc *toolchainCtx) summaryLabel() string {
	switch {
	case tc.pkgTools != nil:
		return "toolchain pkg"
	case tc.isPkg:
		return fmt.Sprintf("package %s@%s", tc.lang, tc.version)
	default:
		return fmt.Sprintf("toolchain %s@%s", tc.lang, tc.version)
	}
}

func (tc *toolchainCtx) setPhase(phase string) {
	tc.mu.Lock()
	tc.phase = phase
	tc.mu.Unlock()
}

func (tc *toolchainCtx) Phase() string {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.phase
}

func (tc *toolchainCtx) setErr(err error) {
	tc.mu.Lock()
	tc.err = err
	tc.mu.Unlock()
}

func (tc *toolchainCtx) Err() error {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.err
}

func (tc *toolchainCtx) waitStatus() string {
	return fmt.Sprintf("%s: %s", tc.summaryLabel(), cmp.Or(tc.Phase(), "installing"))
}

// bringupToolchain runs the install side-effects for one pinned
// toolchain on a dedicated goroutine: EnsureMise (release download, cargo
// fallback) → kc.LockTool (per-(lang,version) flock) → EnsureToolchain →
// EnsureTools (gem install bundler, etc.) → MiseEnv (read PATH/etc. in JSON).
// Subprocess output streams live over b.stream so `zordon start` shows
// bootstrap/install progress and captures tail lines on failure.
func bringupToolchain(ctx context.Context, b *bringup, tc *toolchainCtx) {
	state, stream, log, failfast := b.state, b.stream, b.log, b.failfast
	zordonHome, kc := state.zordonHome, state.keychain
	entity := tc.displayName()
	out := newToolchainStreamWriter(entity, "stderr", stream, log)
	defer out.Flush()

	failTC := func(err error) {
		out.Flush()
		tc.setErr(err)
		select {
		case <-state.shutdownCh:
			tc.lifecycle.Reach("failed")
			return
		default:
		}
		log.Error("alpha", "%s: %v", entity, err)
		if stream != nil {
			stream.Send(&protocol.Event{
				Kind:    protocol.EventServiceFail,
				Service: entity,
				Error:   err.Error(),
			})
		}
		if failfast {
			state.requestShutdown(fmt.Sprintf("failfast: %s: %v", entity, err))
		}
		tc.lifecycle.Reach("failed")
	}

	tc.setPhase("installing mise")
	tc.lifecycle.Reach("installing")
	log.Info("alpha", "%s: installing", tc.summaryLabel())

	if zordonHome == "" {
		failTC(errors.New("zordon home not configured"))
		return
	}
	state.mu.RLock()
	miseVer := state.miseVersion
	state.mu.RUnlock()
	bin, err := tools.EnsureMise(ctx, kc, &state.buildLimiter, tc.setPhase, zordonHome, miseVer, out)
	if err != nil {
		failTC(fmt.Errorf("ensure mise: %w", err))
		return
	}
	// pkg pseudo-toolchain: install each standalone CLI (aqua:ariga/atlas,
	// …) via `mise install` and pool every tool's bin dir behind
	// fs::toolchain::bin(toolchain.pkg). Distinct from the language path
	// below: multiple independent (ref, version) installs, each locked on
	// its own key, rather than one interpreter with tools layered in.
	if tc.pkgTools != nil {
		bringupPkgTools(ctx, tc, bin, zordonHome, kc, &state.buildLimiter, out, failTC, log)
		return
	}
	// ResolveDataDir uses zordonHome as the walk-up anchor; the
	// default toolchain root lives directly under it. Alpha doesn't
	// have a per-service cwd to pivot from at this stage (we
	// materialize toolchains BEFORE services run).
	defaultDataDir := filepath.Join(zordonHome, "toolchain")
	tc.setPhase("waiting for lock")
	release, err := kc.LockTool(ctx, tc.lang, tc.version)
	if err != nil {
		failTC(fmt.Errorf("lock tool: %w", err))
		return
	}
	defer release()
	dataDir := tools.ResolveDataDir(zordonHome, defaultDataDir, tc.lang, tc.version)

	// Tools must be installed before MiseEnv because mise env's
	// PATH lists the per-version bin dir — but the gem/bundler
	// binaries land under `installs/<lang>/<version>/lib/.../gems/...`
	// only after gem install runs.
	if tc.isPkg {
		tc.setPhase("installing")
		if err := tools.EnsurePackage(ctx, &state.buildLimiter, tc.setPhase, bin, dataDir, tc.lang, tc.version, tc.installEnv, out); err != nil {
			failTC(err)
			return
		}
	} else {
		tc.setPhase("installing")
		if err := tools.EnsureToolchain(ctx, &state.buildLimiter, tc.setPhase, bin, dataDir, tc.lang, tc.version, out); err != nil {
			failTC(err)
			return
		}
		if len(tc.tools) > 0 {
			tc.setPhase("installing tools")
			if err := tools.EnsureTools(ctx, &state.buildLimiter, tc.setPhase, bin, dataDir, tc.lang, tc.version, tc.tools, out); err != nil {
				failTC(err)
				return
			}
		}
	}
	tc.setPhase("resolving env")
	env, binDirs, err := tools.MiseEnvWithBinDirs(bin, dataDir, tc.lang, tc.version, out)
	if err != nil {
		failTC(err)
		return
	}
	tools.PostMiseEnv(tc.lang, env)

	// nodejs only: refresh Corepack (bundled corepack in older node
	// distributions has a stale keyring → pnpm install fails). After
	// this, env carries shim-dir + refreshed-corepack-bin on PATH, so
	// pnpm/yarn invocations through `<pm> install` find the managed
	// shims rather than node's own bundled corepack.
	if tc.lang == alphasfile.ToolchainNode {
		tc.setPhase("refreshing corepack")
		if err := tools.EnsureNodeCorepack(bin, dataDir, tc.version, env, out); err != nil {
			failTC(fmt.Errorf("corepack: %w", err))
			return
		}
	}

	out.Flush()
	tc.setPhase("ready")
	tc.env = env
	tc.binPaths = binDirs
	tc.lifecycle.Reach("ready")
	log.Info("alpha", "%s: ready", tc.summaryLabel())
}

// bringupPkgTools materializes the `toolchain { pkg { tools } }`
// pseudo-toolchain: each (mise-ref, version) is installed with `mise
// install` (EnsurePackage) and its bin dir(s) pooled into tc.binPaths, so
// fs::toolchain::bin(toolchain.pkg) hands every declared tool's binaries
// to a provision that env::prepends it. Unlike the language path, each
// tool takes its own per-(ref, version) lock — they're independent
// installs, not one interpreter's layered tool world.
func bringupPkgTools(ctx context.Context, tc *toolchainCtx, bin, zordonHome string, kc zlock.GlobalKeychain, limiter *buildquota.Limiter, out *toolchainStreamWriter, failTC func(error), log *zlog.Logger) {
	defaultDataDir := filepath.Join(zordonHome, "toolchain")
	var pooled []string
	for _, ref := range slices.Sorted(maps.Keys(tc.pkgTools)) {
		version := tc.pkgTools[ref]
		installPhase := fmt.Sprintf("installing %s@%s", ref, version)
		tc.setPhase(installPhase)
		release, err := kc.LockTool(ctx, ref, version)
		if err != nil {
			failTC(fmt.Errorf("lock tool %s@%s: %w", ref, version, err))
			return
		}
		dataDir := tools.ResolveDataDir(zordonHome, defaultDataDir, ref, version)
		log.Info("alpha", "toolchain pkg: installing %s@%s", ref, version)
		setInstallPhase := func(p string) {
			if p == "installing" {
				tc.setPhase(installPhase)
				return
			}
			tc.setPhase(p)
		}
		if err := tools.EnsurePackage(ctx, limiter, setInstallPhase, bin, dataDir, ref, version, nil, out); err != nil {
			release()
			failTC(err)
			return
		}
		_, binDirs, err := tools.MiseEnvWithBinDirs(bin, dataDir, ref, version, out)
		release()
		if err != nil {
			failTC(err)
			return
		}
		pooled = append(pooled, binDirs...)
	}
	out.Flush()
	tc.setPhase("ready")
	tc.binPaths = pooled
	tc.lifecycle.Reach("ready")
	log.Info("alpha", "toolchain pkg: ready (%d tools)", len(tc.pkgTools))
}

// Env precedence (lowest to highest), assembled in serviceEnv:
//
//  1. sysenv whitelist filters host env → base.
//  2. mise's `env --json` → toolchain reality (PATH, GOROOT, GEM_PATH, ...).
//  3. tools.PostMiseEnv → per-language pin reinforcement (e.g. Go's
//     GOTOOLCHAIN=local). Lives in internal/tools/lang.go so alpha
//     stays language-agnostic. Merged into tc.env at toolchain bringup.
//  4. toolchain.<lang>.env → user-explicit overrides at the language
//     level. Layers 2–4 together form the "toolchain initial envs"
//     returned by toolchainEnv.
//  5. global dotenv files (federation parents → this Alphasfile).
//  6. global inline env (federation parents merged → this Alphasfile) —
//     the dotenv-less way to set a variable for every service.
//  7. service dotenv files.
//  8. service.env + phase env (build/runtime) + agent overlay →
//     per-service overrides at the top.
//
// Layers 5–6 are the "global" tier applied under every service; 7–8 are
// the service's own. Within each tier inline env beats dotenv files;
// across tiers the service always beats the global default. The build
// phase is hermetic — it skips layers 5–7 entirely.

// serviceCtx is one running service plus the channels that drive its
// lifecycle. The supervisor goroutine is the sole owner of cmd.Wait —
// no other goroutine calls it — so the "exec: Wait was already called"
// race that the old two-watchers design had can't happen.
//
//	stopCh closed   → "stop just this service" (reconfigure path)
//	shutdownCh      → "stop all services" (failfast / signal)
//	cmd self-exit   → supervisor handles it (failfast trigger if `ready`)
//	done closed     → supervisor has finished; safe to read exitErr
//
// lifecycle holds the scheduled→running→{ready,failed}→stopped DAG. Reaches
// at the natural transition points; status barriers are exposed to other
// entities (provisions, cross-service waiters) via the barrierLookup.
type serviceCtx struct {
	name      string // display name (state.services key)
	toolchain string
	id        string // canonical id, the barrier entity prefix
	// cmd belongs to the bringup goroutine alone — it is assigned only
	// after cmd.Start() and read only by that same goroutine. Anything
	// cross-goroutine (the OpState snapshot) reads pid instead, which is
	// published under alphaState.mu by setServicePID.
	cmd *exec.Cmd
	pid int
	// parentW is the write end of the tommy parent-death pipe. alpha
	// holds it open for the whole service lifetime and never writes to
	// it: tommy blocks reading the matching read end, so the kernel
	// closing this fd when alpha dies (SIGKILL/OOM included) is what
	// tells tommy to reap the service. Closed explicitly on clean exit
	// so the fd doesn't leak across restarts. nil when tommy was
	// unavailable and the service runs unwrapped.
	parentW *os.File
	// stopCh / stopReason — see requestStop. stopReason is set inside
	// stopOnce BEFORE close, so any goroutine that observes the
	// channel close also sees the reason (channel-close release sync).
	stopCh     chan struct{}
	stopOnce   sync.Once
	stopReason string
	done       chan struct{}

	lifecycle *lifecycle.Instance
	// doneBar is the synthetic "outcome decided" barrier (Any(ready,
	// failed)). It lives outside the lifecycle DAG because no single set
	// of predecessors can model "either of these happened".
	doneBar *barrier.Barrier

	// build is the parallel one-shot lifecycle for the service's build
	// phase (the `build { cmd = [...] }` step, or the toolchain default
	// when absent). Exposed as `service.<tc>.<n>.build@<state>` so other
	// services sharing the source checkout can wait on its success
	// before their own runtime starts (vendor dir populated, generated
	// code present, etc.).
	//
	// Services with no build cmd reach `success` synthetically the
	// moment the prepare step finishes (Pass-like behavior).
	build        *lifecycle.Instance
	buildDoneBar *barrier.Barrier // Any(build.success, build.failure)
	phaseMu      sync.Mutex
	buildPhase   string

	// exitErr is the result of cmd.Wait. Written by supervisor before
	// closing done; the close is the happens-before edge for any reader
	// that has already received <-done.
	exitErr error

	// startedAt marks when runtime.after deps cleared, after the build and
	// before the spawn. It's the one boundary that isn't a lifecycle state,
	// so it can't come from lifecycle.ReachedAt; the start summary uses it
	// to split the dep-wait phase from the build and the spawn.
	startedAt time.Time
	// deps records, per dependency (toolchain first, then runtime.after), when its
	// barrier actually fired — captured from the barrier itself, so the
	// start summary can attribute the wait phase correctly regardless of
	// the order this goroutine observed the barriers in.
	deps []depSat

	ports *znet.Lease
}

// depSat is one dependency and the moment its barrier fired.
type depSat struct {
	ref string
	at  time.Time
}

// newServiceCtx derives the canonical id from the display name; production
// callers overwrite id with Service.ID(), the resolver's own answer.
func newServiceCtx(name, toolchain string) *serviceCtx {
	module, bare := alphasfile.SplitDisplayName(name)
	sc := &serviceCtx{
		name:         name,
		toolchain:    toolchain,
		id:           alphasfile.ServiceRef(module, toolchain, bare),
		stopCh:       make(chan struct{}),
		done:         make(chan struct{}),
		lifecycle:    lifecycle.NewInstance(alphasfile.ServiceLifecycle),
		doneBar:      barrier.New(),
		build:        lifecycle.NewInstance(alphasfile.BuildLifecycle),
		buildDoneBar: barrier.New(),
	}
	barrier.Any(sc.doneBar,
		sc.lifecycle.Barrier("ready"),
		sc.lifecycle.Barrier(alphasfile.ServiceTerminalFailure))
	barrier.Any(sc.buildDoneBar,
		sc.build.Barrier("success"),
		sc.build.Barrier(alphasfile.BuildTerminalFailure))
	sc.lifecycle.Reach("scheduled")
	sc.build.Reach("scheduled")
	return sc
}

// BuildBarrier returns the build-phase barrier for state s, or the
// composed done barrier when s == SyntheticStateDone.
func (sc *serviceCtx) BuildBarrier(s lifecycle.State) *barrier.Barrier {
	if s == alphasfile.SyntheticStateDone {
		return sc.buildDoneBar
	}
	return sc.build.Barrier(s)
}

// BuildTerminalFailure is the build's terminal-failure barrier, paired
// with every BuildBarrier in resolveBarrier so waiters don't deadlock
// when a build fails.
func (sc *serviceCtx) BuildTerminalFailure() *barrier.Barrier {
	return sc.build.Barrier(alphasfile.BuildTerminalFailure)
}

func (sc *serviceCtx) setBuildPhase(phase string) {
	sc.phaseMu.Lock()
	sc.buildPhase = phase
	sc.phaseMu.Unlock()
}

func (sc *serviceCtx) BuildPhase() string {
	sc.phaseMu.Lock()
	defer sc.phaseMu.Unlock()
	return sc.buildPhase
}

// requestStop closes this service's stopCh once and records why.
// Reasons surface in the SIGTERM log line emitted by the supervisor —
// e.g. "alpha shutdown: <shutdownReason>" (whole-alpha teardown) or
// "reconfigure: replaced by new manifest" (this service's spec changed
// and a fresh ctx is taking over).
func (sc *serviceCtx) requestStop(reason string) {
	sc.stopOnce.Do(func() {
		sc.stopReason = reason
		close(sc.stopCh)
	})
}

func (sc *serviceCtx) holdPorts(ports []int, kc zlock.GlobalKeychain, log *zlog.Logger) {
	sc.ports = znet.HoldPorts(kc, ports, func(port int, err error) {
		if log != nil {
			log.Error("alpha", "service[%s]: hold port %d: %v", sc.name, port, err)
		}
	})
}

func (sc *serviceCtx) releasePortHolders(log *zlog.Logger) {
	if sc.ports == nil {
		return
	}
	sc.ports.HandOff(func(port int) {
		if log != nil {
			log.Info("alpha", "service[%s]: port %d released without IPv6 TIME_WAIT guard (flock remains active)", sc.name, port)
		}
	})
}

func (sc *serviceCtx) releasePorts() {
	if sc.ports == nil {
		return
	}
	sc.ports.Close()
}

// provisionCtx is one bringup action — same channel/lifecycle shape as
// serviceCtx but with a transient-task vocabulary (scheduled / running /
// success / failure) and bringup-blocking semantics governed by Detached.
//
// A goroutine waits on the resolved barrier deps, optionally runs the
// idempotent check, runs cmd, then verify. The process gets a stable
// stopCh and the global state.shutdownCh just like services, so shutdown
// converges on the same mechanism.
type provisionCtx struct {
	id        string // canonical "service.<tc>.<svc>.runtime.provision.<name>"
	serviceID string // parent service identity
	step      *alphasfile.ProvisionStep

	stopCh     chan struct{}
	stopOnce   sync.Once
	stopReason string
	done       chan struct{}

	lifecycle *lifecycle.Instance
	doneBar   *barrier.Barrier // Any(success, failure)
}

func newProvisionCtx(serviceID string, step *alphasfile.ProvisionStep) *provisionCtx {
	pc := &provisionCtx{
		id:        serviceID + ".runtime.provision." + step.Name,
		serviceID: serviceID,
		step:      step,
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
		lifecycle: lifecycle.NewInstance(alphasfile.ProvisionLifecycle),
		doneBar:   barrier.New(),
	}
	barrier.Any(pc.doneBar,
		pc.lifecycle.Barrier("success"),
		pc.lifecycle.Barrier(alphasfile.ProvisionTerminalFailure))
	return pc
}

// requestStop closes this provision's stopCh once and records why.
// Same shape and reasoning as serviceCtx.requestStop.
func (pc *provisionCtx) requestStop(reason string) {
	pc.stopOnce.Do(func() {
		pc.stopReason = reason
		close(pc.stopCh)
	})
}

func (pc *provisionCtx) Barrier(s lifecycle.State) *barrier.Barrier {
	if s == alphasfile.SyntheticStateDone {
		return pc.doneBar
	}
	return pc.lifecycle.Barrier(s)
}

func (pc *provisionCtx) TerminalFailure() *barrier.Barrier {
	return pc.lifecycle.Barrier(alphasfile.ProvisionTerminalFailure)
}

// runProvision is the per-provision goroutine: own barrier lifecycle,
// waits on EXPLICIT `after` refs (no implicit parent.ready dep — the
// user is responsible for declaring `after = [self.runtime.ready, ...]`
// if the snippet needs the service operational; `after = never` makes
// it latent — not auto-run here at all), runs check (skip cmd if
// check=0), runs cmd, runs verify (best effort). With a CmdRef the
// check/cmd/verify snippets come from the referenced template instead.
// Reach success/failure terminal, close done. Failure under failfast on
// a non-detached provision triggers global shutdown.
func runProvision(b *bringup, pc *provisionCtx, parent *serviceCtx) {
	state, stream, log, failfast := b.state, b.stream, b.log, b.failfast
	grace := b.cfg.shutdownGrace
	defer close(pc.done)
	// Same reasoning as bringupAndSupervise: keep the entry in
	// state.provisions so other entities that wait on this provision's
	// success/failure can still resolve it after the goroutine has
	// returned. Map cleanup is the next configure's or shutdown's job.

	pc.lifecycle.Reach("scheduled")

	// Snippets to run. By default the provision's own; with a CmdRef
	// they come from the referenced template provision — resolved at
	// the *provider's* eval time — while env, cwd and the barrier stay
	// this (invoking) provision's. That's what lets one service expose
	// an action many peers run for themselves. Any provision can be a
	// template: `after = never` is not required, it only means the
	// template doesn't ALSO auto-run for its own service.
	checkSnippet, cmdSnippet, verifySnippet := pc.step.Check, pc.step.Cmd, pc.step.Verify
	if pc.step.CmdRef != "" {
		state.mu.RLock()
		tpl := state.provisions[pc.step.CmdRef]
		state.mu.RUnlock()
		if tpl == nil {
			log.Error("alpha", "provision[%s]: cmd references unknown provision %q", pc.id, pc.step.CmdRef)
			pc.lifecycle.Reach("failure")
			if failfast && !pc.step.Detached {
				state.requestShutdown(fmt.Sprintf("failfast: provision %s references unknown provision %q", pc.id, pc.step.CmdRef))
			}
			return
		}
		checkSnippet, cmdSnippet, verifySnippet = tpl.step.Check, tpl.step.Cmd, tpl.step.Verify
	}

	for _, ref := range pc.step.After {
		bt, err := state.resolveBarrier(ref)
		if err != nil {
			log.Error("alpha", "provision[%s]: %v", pc.id, err)
			pc.lifecycle.Reach("failure")
			return
		}
		select {
		case <-bt.target.Wait():
		case <-bt.fail.Wait():
			log.Error("alpha", "provision[%s]: dep %s reached terminal failure; skipping", pc.id, ref)
			pc.lifecycle.Reach("failure")
			return
		case <-pc.stopCh:
			pc.lifecycle.Reach("failure")
			return
		case <-state.shutdownCh:
			pc.lifecycle.Reach("failure")
			return
		}
	}

	pc.lifecycle.Reach("running")
	log.Info("alpha", "provision[%s]: running", pc.id)

	// fs::service::bin / fs::toolchain::bin sentinels resolve here — in
	// snippets (so a `${fs::service::bin(...)}/pg_dump` cmd works) and,
	// below, in env values. Both block until the referenced toolchain is
	// installed, so a provision reaching for another service's binary should
	// still gate on it with `after` when it also needs it running.
	resolveBin := func(kind, ref string) []string {
		switch kind {
		case "svc":
			return resolveSvcBin(ref, state, log)
		case "tc":
			dirs, err := toolchainBinPaths(ref, state, log)
			if err != nil {
				log.Error("alpha", "fs::toolchain::bin %s: %v", ref, err)
				return nil
			}
			return dirs
		default:
			log.Error("alpha", "provision[%s]: unknown bin ref kind %q", pc.id, kind)
			return nil
		}
	}
	checkSnippet = alphasfile.SubstituteBins(checkSnippet, resolveBin)
	cmdSnippet = alphasfile.SubstituteBins(cmdSnippet, resolveBin)
	verifySnippet = alphasfile.SubstituteBins(verifySnippet, resolveBin)

	// Per-provision env precedence (low → high):
	//   sysenv-filtered process env
	//   toolchain env (mise + PostMiseEnv + toolchain.<lang>.env)
	//   parent service's env { } block
	//   parent service's runtime.env (if any) — keeps migrate scripts in
	//                                           sync with the daemon's vars
	//   parent service's agent.env when --agent
	//   provision step's own env { }
	//
	// Toolchain envs sit BELOW parent service.env / pc.step.Env so the
	// user's per-service overrides take precedence — same model as the
	// runtime spawn. Inheriting the parent service's env is what
	// `db_url = ...` in service.env needs to be visible to a `migrate`
	// provision without the user having to retype it.
	state.mu.RLock()
	var sysenv []string
	var parentSvc *alphasfile.Service
	agentMode := state.agentMode
	alphasfileDir := ""
	if state.alphasfilePath != "" {
		alphasfileDir = filepath.Dir(state.alphasfilePath)
	}
	if state.config != nil {
		sysenv = state.config.SysEnv
		for _, s := range state.config.All() {
			if s.Name() == parent.name {
				parentSvc = s
				break
			}
		}
	}
	state.mu.RUnlock()
	// A pkg service's toolchain entity is keyed by its mise tool name, not
	// the "pkg" label — route through toolchainKey so an initdb/seed
	// provision sees the package's bin (initdb, psql, …) on PATH.
	tcKey := parent.toolchain
	if parentSvc != nil {
		tcKey = toolchainKey(parentSvc)
	}
	tcEnv, err := toolchainEnv(tcKey, state, log)
	if err != nil {
		log.Error("alpha", "provision[%s]: toolchain: %v", pc.id, err)
		pc.lifecycle.Reach("failure")
		if failfast && !pc.step.Detached {
			state.requestShutdown(fmt.Sprintf("failfast: provision %s toolchain env: %v", pc.id, err))
		}
		return
	}
	var parentEnv map[string]string
	if parentSvc != nil {
		parentEnv = phaseEnv(parentSvc, parentSvc.Runtime.RunEnv, agentMode)
	}
	// pc.step.Env entries may carry env::prepend / env::append directives
	// (after svcbin substitution) instead of plain values; those mutate the
	// PATH-style var named by the key against the already-assembled base,
	// rather than replacing it the way a Join overlay would. Plain entries
	// still overlay verbatim.
	base := zenv.FromHost(sysenv).Join(tcEnv, parentEnv)
	base = zenv.EnvironmentVariables(baselineVars(func(k string) bool { _, ok := base[k]; return ok }, state.zordonHome)).Join(base)
	for k, v := range pc.step.Env {
		v = alphasfile.SubstituteBins(v, resolveBin)
		if op, args, ok := alphasfile.ParseEnvOp(v); ok {
			switch op {
			case "prepend":
				base = base.PrependPath(k, args)
			case "append":
				base = base.AppendPath(k, args)
			default:
				log.Error("alpha", "provision[%s]: unknown env op %q on %s", pc.id, op, k)
			}
			continue
		}
		base[k] = v
	}
	env := base.Slice()
	cwd := provisionCwd(parentSvc, alphasfileDir)
	exe := ""
	if parentSvc != nil && parentSvc.Package != nil {
		exe = parentSvc.Package.Exe
	}
	if err := zfs.CheckSpawnCwd(cwd, exe); err != nil {
		log.Error("alpha", "provision[%s]: %v", pc.id, err)
		pc.lifecycle.Reach("failure")
		if failfast && !pc.step.Detached {
			state.requestShutdown(fmt.Sprintf("failfast: provision %s: %v", pc.id, err))
		}
		return
	}

	// Stream labels are just the phase — the canonical entity ID is
	// already part of the log line's service column and the provision
	// name is in the messages alpha emits. A second
	// "provision:<name>:<phase>" wrapping was just visual noise.
	if strings.TrimSpace(checkSnippet) != "" {
		if err := runShell(pc, state, grace, checkSnippet, env, cwd, parent.name, "check", stream, log); err == nil {
			log.Info("alpha", "provision[%s]: check passed, skipping cmd", pc.id)
			pc.lifecycle.Reach("success")
			return
		}
	}

	if err := runShell(pc, state, grace, cmdSnippet, env, cwd, parent.name, "cmd", stream, log); err != nil {
		log.Error("alpha", "provision[%s]: cmd failed: %v", pc.id, err)
		pc.lifecycle.Reach("failure")
		if failfast && !pc.step.Detached {
			state.requestShutdown(fmt.Sprintf("failfast: provision %s cmd failed: %v", pc.id, err))
		}
		return
	}

	if strings.TrimSpace(verifySnippet) != "" {
		if err := runShell(pc, state, grace, verifySnippet, env, cwd, parent.name, "verify", stream, log); err != nil {
			log.Error("alpha", "provision[%s]: verify failed (best-effort, not fatal): %v", pc.id, err)
		}
	}

	log.Info("alpha", "provision[%s]: success", pc.id)
	pc.lifecycle.Reach("success")
}

// provisionCwd is where a provision shell runs. Preference: the parent
// service's source dir, so language-native tooling (bundle exec, go
// run ./cmd/..., etc.) resolves manifests and package paths the same
// way a developer running them by hand would. Fallback for use-only
// services with no source checkout: the Alphasfile's own directory —
// the project root a user invoking `zordon start` would expect, so a
// relative provision cmd like `./scripts/foo.sh` resolves against it.
//
// Pulled out so a unit test can pin the rule without spinning real
// shells: see TestProvisionCwd in barriers_test.go.
func provisionCwd(parentSvc *alphasfile.Service, alphasfileDir string) string {
	if parentSvc != nil && parentSvc.Runtime != nil && parentSvc.Runtime.Dir != "" {
		return parentSvc.Runtime.Dir
	}
	return alphasfileDir
}

// runShell executes a single shell snippet (check / cmd / verify) with
// the provision's env (already toolchain-layered by the caller),
// streams its stdout+stderr through the safe encoder, and reacts to
// pc.stopCh / state.shutdownCh by SIGTERM → grace → SIGKILL. Returns
// the cmd.Wait() error (nil on exit 0).
func runShell(pc *provisionCtx, state *alphaState, grace time.Duration, snippet string, env []string, cwd, svcName, label string, stream *safeEncoder, log *zlog.Logger) error {
	cmd := exec.Command("/bin/sh", "-c", snippet)
	cmd.Env = env
	cmd.Dir = cwd // provisions run from the parent service's source dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	var streamWg sync.WaitGroup
	streamWg.Add(2)
	go func() { defer streamWg.Done(); streamLines(svcName, label, stdout, stream, log, nil) }()
	go func() { defer streamWg.Done(); streamLines(svcName, label, stderr, stream, log, nil) }()

	cmdDone := make(chan struct{})
	var cmdErr error
	go func() {
		cmdErr = cmd.Wait()
		close(cmdDone)
	}()

	var stopReason string
	select {
	case <-cmdDone:
		streamWg.Wait()
		return cmdErr
	case <-pc.stopCh:
		stopReason = pc.stopReason
	case <-state.shutdownCh:
		stopReason = state.shutdownReason
	}
	// External cancel — SIGTERM the group (service plus any forked
	// children), grace, then SIGKILL the group.
	log.Info("alpha", "SIGTERM provision[%s] %s pgid=%d (reason: %s)", pc.id, label, cmd.Process.Pid, stopReason)
	_ = killGroup(cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-cmdDone:
	case <-time.After(grace):
		_ = killGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-cmdDone
	}
	streamWg.Wait()
	return fmt.Errorf("cancelled")
}

// Barrier returns the barrier for an HCL-visible state. "done" is the
// synthetic Any(ready, failed); other states delegate to the lifecycle
// instance.
func (sc *serviceCtx) Barrier(s lifecycle.State) *barrier.Barrier {
	if s == alphasfile.SyntheticStateDone {
		return sc.doneBar
	}
	return sc.lifecycle.Barrier(s)
}

// TerminalFailure returns the barrier alpha pairs with any waiter on
// this service so the waiter unblocks on terminal failure instead of
// deadlocking on a status that won't be reached.
func (sc *serviceCtx) TerminalFailure() *barrier.Barrier {
	return sc.lifecycle.Barrier(alphasfile.ServiceTerminalFailure)
}

// (Old serviceCtx.supervise was merged into bringupAndSupervise so a
// single goroutine owns the entire scheduled→running→ready→stopped
// lifecycle. cmd.Wait has exactly one owner across the whole codebase,
// which keeps "exec: Wait was already called" from being expressible.)

func (s *alphaState) configure(path, fsHash, cfgHash string, parentDotenv []string, parentEnv map[string]string, agent bool, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU, af *alphasfile.Alphasfile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alphasfilePath = path
	s.fsHash = fsHash
	s.cfgHash = cfgHash
	s.parentDotenv = parentDotenv
	s.parentEnv = parentEnv
	s.agentMode = agent
	if miseVersion != "" {
		s.miseVersion = miseVersion
	}
	if buildMaxCPU > 0 {
		s.buildLimiter.SetMaxCPU(buildMaxCPU)
	}
	s.config = af
	s.readiness = make(map[string]string)
}

func (s *alphaState) addFile(wf writtenFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.files {
		if s.files[i].path == wf.path {
			s.files[i] = wf
			return
		}
	}
	s.files = append(s.files, wf)
}

func (s *alphaState) addService(sc *serviceCtx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.services == nil {
		s.services = make(map[string]*serviceCtx)
	}
	s.services[sc.name] = sc
}

func (s *alphaState) addProvision(pc *provisionCtx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provisions == nil {
		s.provisions = make(map[string]*provisionCtx)
	}
	s.provisions[pc.id] = pc
}

func (s *alphaState) addToolchain(tc *toolchainCtx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.toolchains == nil {
		s.toolchains = make(map[string]*toolchainCtx)
	}
	key := tc.key
	if key == "" {
		key = tc.lang
	}
	s.toolchains[key] = tc
	for _, alias := range tc.aliases {
		s.toolchains[alias] = tc
	}
}

func (s *alphaState) toolchainFor(svc *alphasfile.Service) *toolchainCtx {
	if s == nil || svc == nil {
		return nil
	}
	key := toolchainKey(svc)
	s.mu.RLock()
	tc := s.toolchains[key]
	s.mu.RUnlock()
	return tc
}

func (s *alphaState) unreadyToolchains() []*toolchainCtx {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.toolchains) == 0 {
		return nil
	}
	seen := make(map[*toolchainCtx]bool, len(s.toolchains))
	var out []*toolchainCtx
	for _, key := range slices.Sorted(maps.Keys(s.toolchains)) {
		tc := s.toolchains[key]
		if tc == nil || seen[tc] || tc.doneBar.Triggered() {
			continue
		}
		seen[tc] = true
		out = append(out, tc)
	}
	return out
}

func (s *alphaState) depFailureDetail(ref string) string {
	if s == nil {
		return ""
	}
	at := strings.LastIndexByte(ref, '@')
	if at < 0 {
		return ""
	}
	key, ok := alphasfile.ParseToolchainRef(ref[:at])
	if !ok {
		return ""
	}
	s.mu.RLock()
	tc := s.toolchains[key]
	s.mu.RUnlock()
	if tc == nil || tc.Err() == nil {
		return ""
	}
	return tc.Err().Error()
}

// pinnedToolchains allocates the toolchainCtx of the pins in the resolved
// Toolchain map: language pins (versioned) and the version-less `pkg`
// pseudo-toolchains that carry standalone CLIs. Keys may be module-scoped
// (`<module>/<lang>`); the language label is recovered for mise. Pins with
// the same toolchain share one ctx, the other keys as its aliases: a package
// that pins every component it imports would otherwise install one toolchain
// once per component, concurrently, into one directory, rewriting files a
// service already runs from.
func pinnedToolchains(toolchain map[string]*alphasfile.ToolchainConfig) []*toolchainCtx {
	var out []*toolchainCtx
	byConfig := map[string]*toolchainCtx{}
	for _, key := range slices.Sorted(maps.Keys(toolchain)) {
		tcCfg := toolchain[key]
		if tcCfg == nil {
			continue
		}
		lang := alphasfile.ToolchainLang(key)
		if tcCfg.Version == "" && (lang != alphasfile.ToolchainPkg || len(tcCfg.Tools) == 0) {
			continue
		}
		id := toolchainIdentity(lang, tcCfg)
		if tc, ok := byConfig[id]; ok {
			tc.aliases = append(tc.aliases, key)
			continue
		}
		var tc *toolchainCtx
		if tcCfg.Version != "" {
			tc = newToolchainCtx(lang, tcCfg.Version, tcCfg.Tools, tcCfg.Env)
		} else {
			tc = newToolchainCtx(alphasfile.ToolchainPkg, "", nil, nil)
			tc.pkgTools = tcCfg.Tools
		}
		tc.key = key
		byConfig[id] = tc
		out = append(out, tc)
	}
	return out
}

// toolchainIdentity is everything an install depends on: two pins with the
// same language, version, tools and env install the same thing.
func toolchainIdentity(lang string, cfg *alphasfile.ToolchainConfig) string {
	var b strings.Builder
	b.WriteString(lang + "@" + cfg.Version)
	for _, k := range slices.Sorted(maps.Keys(cfg.Tools)) {
		b.WriteString("|tool:" + k + "=" + cfg.Tools[k])
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.Env)) {
		b.WriteString("|env:" + k + "=" + cfg.Env[k])
	}
	return b.String()
}

func (s *alphaState) setReadiness(name, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readiness == nil {
		s.readiness = make(map[string]string)
	}
	s.readiness[name] = state
}

// setServicePID publishes a freshly spawned service's pid so the OpState
// snapshot can report it without touching the bringup goroutine's *exec.Cmd.
func (s *alphaState) setServicePID(name string, pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc := s.services[name]; sc != nil {
		sc.pid = pid
	}
}

func (s *alphaState) snapshot() *protocol.StateInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info := &protocol.StateInfo{
		PID:            os.Getpid(),
		AlphasfilePath: s.alphasfilePath,
		StartedAt:      s.startedAt.Format(time.RFC3339),
		FsHash:         s.fsHash,
		CfgHash:        s.cfgHash,
	}
	if s.config != nil {
		info.Services = s.config.All()
		info.Dotenv = s.config.Dotenv
		info.Env = s.config.Env
		info.Toolchain = s.config.Toolchain
		info.SysEnv = s.config.SysEnv
	}
	for name, sc := range s.services {
		info.Running = append(info.Running, protocol.ServiceStatus{
			Name:      name,
			PID:       sc.pid,
			Readiness: s.readiness[name],
		})
	}
	return info
}

// shutdownAll closes every supervisor's stopCh (services AND provisions)
// and waits for their done channels. Each supervisor handles its own
// SIGTERM/grace/SIGKILL logic, so this function carries no timer of its
// own. Files generated by materializeFiles are removed at the end.
//
// Provisions get the same teardown semantics as services because they
// own subprocesses too — detached or not, they need a clean shutdown
// path when alpha is going away.
func (s *alphaState) shutdownAll(log *zlog.Logger) {
	s.mu.Lock()
	services := s.services
	provisions := s.provisions
	s.services = nil
	s.provisions = nil
	files := s.files
	s.files = nil
	s.mu.Unlock()

	// Forward the alpha-wide reason verbatim — supervisors log it as
	// the SIGTERM cause. Empty when shutdownCh fires before any
	// requestShutdown() (shouldn't happen in normal flow, but the
	// fallback string keeps the log readable).
	reason := s.shutdownReason
	if reason == "" {
		reason = "alpha shutdown"
	}
	for _, sc := range services {
		sc.requestStop(reason)
	}
	for _, pc := range provisions {
		pc.requestStop(reason)
	}
	for _, sc := range services {
		<-sc.done
	}
	for _, pc := range provisions {
		<-pc.done
	}

	removeWrittenFiles(files, log)
}

// stopServices stops only the named services, leaving every other service
// untouched. Used on reconfigure so a changed service restarts without
// disturbing the ones whose code/manifest didn't change. Generated files
// are left in place (cleaned only on full shutdownAll). The supervisors
// of the affected services log their own SIGTERM/SIGKILL lifecycle.
//
// Provisions belonging to the stopped services get the same treatment —
// otherwise a detached provision launched by the previous configuration
// would keep running past its parent's death, and a fresh configure
// would register a new ctx with the same ID, leaking the old one.
func (s *alphaState) stopServices(names map[string]bool) {
	s.mu.Lock()
	pickedSvcs := make([]*serviceCtx, 0, len(names))
	for name := range names {
		if sc := s.services[name]; sc != nil {
			pickedSvcs = append(pickedSvcs, sc)
			delete(s.services, name)
		}
	}
	var pickedProvs []*provisionCtx
	for id, pc := range s.provisions {
		for _, sc := range pickedSvcs {
			prefix := sc.id + ".runtime.provision."
			if strings.HasPrefix(id, prefix) {
				pickedProvs = append(pickedProvs, pc)
				delete(s.provisions, id)
				break
			}
		}
	}
	s.mu.Unlock()

	for _, sc := range pickedSvcs {
		sc.requestStop("reconfigure: service replaced by new manifest")
	}
	for _, pc := range pickedProvs {
		pc.requestStop("reconfigure: parent service replaced by new manifest")
	}
	for _, sc := range pickedSvcs {
		<-sc.done
	}
	for _, pc := range pickedProvs {
		<-pc.done
	}
}

// materializeFiles validates every generated file{} target against its owning
// service's allowed roots before touching disk, then writes each file
// atomically. Remote/confined services are restricted to their own per-service
// etc, var, and tmp subtrees.
func materializeFiles(services []*alphasfile.Service, state *alphaState, log *zlog.Logger) error {
	type plannedFile struct {
		file   *alphasfile.File
		target zfs.Path
	}
	var planned []plannedFile
	var (
		localReady  bool
		localBase   []string
		projectRoot string
		sockPath    string
	)
	if state != nil {
		sockPath = state.sockPath
	}

	for _, svc := range services {
		if svc == nil || svc.Runtime == nil || len(svc.Runtime.Files) == 0 {
			continue
		}
		var (
			roots   []string
			relBase string
		)
		if svc.Confined {
			roots, relBase = alphaConfinedServiceFileScope(svc, state)
		} else {
			if !localReady {
				localBase, projectRoot = alphaLocalBaseFileRoots(state)
				localReady = true
			}
			roots = alphaLocalServiceFileRoots(svc, projectRoot, localBase)
			relBase = alphaLocalRelativeFileBase(state)
		}
		for _, f := range svc.Runtime.Files {
			if f == nil {
				continue
			}
			target, err := resolveAlphaFilePath(f.Path, relBase, sockPath, roots)
			if err != nil {
				return fmt.Errorf("file %q: %w", f.Name, err)
			}
			if err := checkAlphaFileTarget(target.String()); err != nil {
				return fmt.Errorf("file %q: %w", f.Name, err)
			}
			planned = append(planned, plannedFile{file: f, target: target})
		}
	}
	if len(planned) == 0 {
		return nil
	}

	for _, item := range planned {
		targetPath := item.target.String()
		if err := zfs.EnsureDir(filepath.Dir(targetPath)); err != nil {
			return err
		}
		if err := checkAlphaFileTarget(targetPath); err != nil {
			return fmt.Errorf("file %q: %w", item.file.Name, err)
		}
		body := []byte(item.file.Body)
		if err := zfs.AtomicWrite(targetPath, body); err != nil {
			return err
		}
		info, err := zfs.Lstat(targetPath)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("file %q: materialized target %s is not a regular file", item.file.Name, targetPath)
		}
		state.addFile(writtenFile{
			path: targetPath,
			info: info,
			sum:  sha256.Sum256(body),
		})
		log.Info("alpha", "wrote file %s (%d bytes)", targetPath, len(body))
	}
	return nil
}

func removeWrittenFiles(files []writtenFile, log *zlog.Logger) {
	for _, wf := range files {
		if wf.path == "" || wf.info == nil || !wf.info.Mode().IsRegular() {
			continue
		}
		curInfo, err := zfs.Lstat(wf.path)
		if zfs.IsMissingErr(err) {
			continue
		}
		if err != nil {
			log.Error("alpha", "lstat %s: %v", wf.path, err)
			continue
		}
		if !curInfo.Mode().IsRegular() {
			log.Info("alpha", "keeping file %s (no longer a regular file)", wf.path)
			continue
		}
		if !zfs.SameFile(wf.info, curInfo) {
			log.Info("alpha", "keeping file %s (replaced by another writer)", wf.path)
			continue
		}
		curBody, err := zfs.Read(wf.path)
		if zfs.IsMissingErr(err) {
			continue
		}
		if err != nil {
			log.Error("alpha", "read %s: %v", wf.path, err)
			continue
		}
		if sha256.Sum256(curBody) != wf.sum {
			log.Info("alpha", "keeping file %s (modified since written)", wf.path)
			continue
		}
		if err := zfs.RemoveIfPresent(wf.path); err != nil {
			log.Error("alpha", "unlink %s: %v", wf.path, err)
		} else {
			log.Info("alpha", "removed file %s", wf.path)
		}
	}
}

func alphaLocalBaseFileRoots(state *alphaState) ([]string, string) {
	if state == nil {
		return nil, ""
	}
	var roots []string
	add := func(dir string) {
		if !isSafeAlphaFileRoot(dir) {
			return
		}
		clean := filepath.Clean(strings.TrimSpace(dir))
		if !slices.Contains(roots, clean) {
			roots = append(roots, clean)
		}
	}
	add(state.stateDir)
	if state.sockPath != "" {
		add(filepath.Dir(filepath.Clean(state.sockPath)))
	}
	var projectRoot string
	if state.stateDir != "" {
		cleanState := filepath.Clean(state.stateDir)
		if filepath.Base(filepath.Dir(cleanState)) == invocation.WorkspacesDirName {
			candidate := (&invocation.InvocationState{StateDir: cleanState}).ProjectRoot()
			if isSafeAlphaFileRoot(candidate) {
				projectRoot = candidate
				for _, anc := range alphaFederationAnchorRoots(projectRoot, state.zordonHome) {
					add(anc)
				}
			}
		}
	}
	return roots, projectRoot
}

func alphaLocalServiceFileRoots(svc *alphasfile.Service, projectRoot string, baseRoots []string) []string {
	roots := append([]string(nil), baseRoots...)
	if svc == nil || svc.Package == nil || !svc.Package.InPlace || svc.Runtime == nil || !isSafeAlphaFileRoot(projectRoot) {
		return roots
	}
	checkout := svc.Runtime.Checkout
	if checkout == "" {
		checkout = svc.Runtime.Dir
	}
	if checkout == "" {
		return roots
	}
	if checked, err := zfs.NewPathBuilder(projectRoot, zfs.Confine()).Check(checkout); err == nil {
		if isSafeAlphaFileRoot(checked.String()) {
			clean := filepath.Clean(checked.String())
			if !slices.Contains(roots, clean) {
				roots = append(roots, clean)
			}
		}
	}
	return roots
}

func alphaLocalRelativeFileBase(state *alphaState) string {
	if state == nil || !isSafeAlphaFileRoot(state.stateDir) {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(state.stateDir))
}

func alphaConfinedServiceFileScope(svc *alphasfile.Service, state *alphaState) (roots []string, relBase string) {
	if svc == nil || state == nil {
		return nil, ""
	}
	subpath, ok := cleanConfinedServiceSubpath(svc.Name())
	if !ok {
		return nil, ""
	}
	add := func(dir string) {
		if !isSafeAlphaFileRoot(dir) {
			return
		}
		clean := filepath.Clean(strings.TrimSpace(dir))
		if !slices.Contains(roots, clean) {
			roots = append(roots, clean)
		}
	}
	if isSafeAlphaFileRoot(state.stateDir) {
		if etcBase, err := zfs.NewPathBuilder(state.stateDir, zfs.ConfinedRelative()).Build("etc"); err == nil {
			if etcDir, err := zfs.NewPathBuilder(etcBase.String(), zfs.ConfinedRelative()).Build(subpath); err == nil && isSafeAlphaFileRoot(etcDir.String()) {
				relBase = filepath.Clean(etcDir.String())
				add(relBase)
			}
		}
		if varBase, err := zfs.NewPathBuilder(state.stateDir, zfs.ConfinedRelative()).Build("var"); err == nil {
			if varDir, err := zfs.NewPathBuilder(varBase.String(), zfs.ConfinedRelative()).Build(subpath); err == nil {
				add(varDir.String())
			}
		}
	}
	if state.sockPath != "" {
		tmpBase := filepath.Dir(filepath.Clean(state.sockPath))
		if isSafeAlphaFileRoot(tmpBase) {
			if svcTmpBase, err := zfs.NewPathBuilder(tmpBase, zfs.ConfinedRelative()).Build("services"); err == nil {
				if tmpDir, err := zfs.NewPathBuilder(svcTmpBase.String(), zfs.ConfinedRelative()).Build(subpath); err == nil {
					add(tmpDir.String())
				}
			}
		}
	}
	return roots, relBase
}

func cleanConfinedServiceSubpath(svcName string) (string, bool) {
	if svcName == "" || strings.ContainsRune(svcName, '\x00') || strings.ContainsRune(svcName, '\\') {
		return "", false
	}
	parts := strings.Split(svcName, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return filepath.Join(parts...), true
}

func alphaFederationAnchorRoots(projectRoot, zordonHome string) []string {
	cleanHome := filepath.Clean(strings.TrimSpace(zordonHome))
	if cleanHome == "" || !filepath.IsAbs(cleanHome) {
		return nil
	}
	realHome, err := zfs.EvalExisting(cleanHome)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	addAnchor := func(dir string) {
		ws := filepath.Join(dir, invocation.WorkspacesDirName, invocation.MainWorkspace)
		for _, sub := range []string{"etc", "var"} {
			p := filepath.Join(ws, sub)
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	if validateAlphaFederationParent(filepath.Join(cleanHome, invocation.AlphasfileName)) {
		addAnchor(realHome)
		if cleanHome != realHome {
			addAnchor(cleanHome)
		}
	}

	realBound := filepath.Dir(realHome)
	realProject, err := zfs.EvalExisting(projectRoot)
	if err != nil {
		return out
	}
	if realProject == realBound || !zfs.Within(realBound, realProject) {
		return out
	}

	trustedPhysical := map[string]bool{}
	var trustedList []string
	dir := filepath.Dir(realProject)
	for dir != realProject {
		if !zfs.Within(realBound, dir) {
			break
		}
		if validateAlphaFederationParent(filepath.Join(dir, invocation.AlphasfileName)) {
			trustedPhysical[dir] = true
			trustedList = append(trustedList, dir)
			addAnchor(dir)
		}
		if dir == realBound {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Preserve lexical aliases (such as /var -> /private/var on macOS) only
	// when they resolve to an already-validated physical ancestor.
	if cleanProject := filepath.Clean(strings.TrimSpace(projectRoot)); filepath.IsAbs(cleanProject) {
		for lex := filepath.Dir(cleanProject); ; {
			if realLex, err := zfs.EvalExisting(lex); err == nil && trustedPhysical[realLex] && lex != realLex {
				addAnchor(lex)
			}
			parent := filepath.Dir(lex)
			if parent == lex {
				break
			}
			lex = parent
		}
	}
	if lexBound := filepath.Dir(cleanHome); lexBound != realBound {
		if realLexBound, err := zfs.EvalExisting(lexBound); err == nil && realLexBound == realBound {
			for _, physDir := range trustedList {
				rel, err := filepath.Rel(realBound, physDir)
				if err != nil {
					continue
				}
				lexDir := filepath.Clean(filepath.Join(lexBound, rel))
				if lexDir == physDir {
					continue
				}
				if evalLex, err := zfs.EvalExisting(lexDir); err == nil && evalLex == physDir {
					addAnchor(lexDir)
				}
			}
		}
	}
	return out
}

func validateAlphaFederationParent(afPath string) bool {
	st, err := zfs.Stat(afPath)
	if err != nil || st.IsDir() {
		return false
	}
	owned, err := zfs.OwnedByCurrentUser(afPath)
	if err != nil || !owned {
		return false
	}
	if st.Mode().Perm()&0o002 != 0 {
		return false
	}
	dir := filepath.Dir(afPath)
	ww, err := zfs.IsWorldWritableDir(dir)
	if err != nil || ww {
		return false
	}
	realCand, err := zfs.EvalExisting(afPath)
	if err != nil {
		return false
	}
	if realDir := filepath.Dir(realCand); realDir != dir {
		ww, err := zfs.IsWorldWritableDir(realDir)
		if err != nil || ww {
			return false
		}
	}
	return true
}

func resolveAlphaFilePath(rawPath, relBase, sockPath string, roots []string) (zfs.Path, error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return zfs.Path{}, fmt.Errorf("path contains NUL byte: %w", zfs.ErrPathEscape)
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return zfs.Path{}, zfs.ErrEmptyPath
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return zfs.Path{}, fmt.Errorf("%q is outside allowed directories: %w", rawPath, zfs.ErrPathEscape)
	}
	if !filepath.IsAbs(trimmed) {
		if !isSafeAlphaFileRoot(relBase) {
			return zfs.Path{}, fmt.Errorf("relative path %q requires a configured state directory: %w", rawPath, zfs.ErrPathEscape)
		}
		strategies := []zfs.PathStrategy{zfs.ConfinedRelative()}
		if strings.TrimSpace(sockPath) != "" {
			strategies = append(strategies, zfs.DenyFile(sockPath, "alpha control socket"))
		}
		return zfs.NewPathBuilder(relBase, strategies...).Build(trimmed)
	}
	if len(roots) == 0 {
		return zfs.Path{}, fmt.Errorf("%q has no allowed root directory: %w", rawPath, zfs.ErrPathEscape)
	}
	strategies := []zfs.PathStrategy{zfs.Confine(), zfs.StrictDescendant()}
	if strings.TrimSpace(sockPath) != "" {
		strategies = append(strategies, zfs.DenyFile(sockPath, "alpha control socket"))
	}
	var lexicalErr error
	cleanedTarget := filepath.Clean(trimmed)
	for _, root := range roots {
		p, err := zfs.NewPathBuilder(root, strategies...).Check(trimmed)
		if err == nil {
			return p, nil
		}
		if lexicalErr == nil && zfs.Within(root, cleanedTarget) {
			lexicalErr = err
		}
	}
	if lexicalErr != nil {
		return zfs.Path{}, lexicalErr
	}
	return zfs.Path{}, fmt.Errorf("%q is outside allowed directories: %w", rawPath, zfs.ErrPathEscape)
}

func checkAlphaFileTarget(path string) error {
	fi, err := zfs.Lstat(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return nil
		}
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("target %s must not be a symlink: %w", path, zfs.ErrPathEscape)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("target %s is not a regular file", path)
	}
	return nil
}

func isSafeAlphaFileRoot(dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return false
	}
	clean := filepath.Clean(trimmed)
	if filepath.Dir(clean) == clean {
		return false
	}
	if clean == "/tmp" || clean == "/private/tmp" || clean == filepath.Clean(zfs.SystemTempDir()) {
		return false
	}
	if fi, err := zfs.Lstat(clean); err == nil {
		if fi.Mode()&fs.ModeSticky != 0 || fi.Mode().Perm()&0o002 != 0 {
			return false
		}
	}
	return true
}

// ensureAnchorDirs pre-creates each service's persistent per-service anchor
// dirs (fs::etc / fs::var → <StateDir>/etc|var/<svc>) so a provision or cmd
// that writes into them (e.g. `${fs::var()}/pgdata`) doesn't have to `mkdir -p`
// first. Idempotent; 0o750 to match the private state these anchors hold.
// bin (<StateDir>/bin) is created at build time and src/checkout by the
// worktree, so only etc/var need pre-creation here.
func ensureAnchorDirs(stateDir string, services []*alphasfile.Service, log *zlog.Logger) error {
	type anchorDir struct {
		svc  string
		dir  string
		path zfs.Path
		has  bool
	}
	var toEnsure []anchorDir
	for _, s := range services {
		if s.Runtime == nil {
			continue
		}
		anchors := []struct {
			sub string
			dir string
		}{
			{"etc", s.Runtime.EtcDir},
			{"var", s.Runtime.VarDir},
		}
		for _, a := range anchors {
			if a.dir == "" {
				continue
			}
			item := anchorDir{svc: s.Name(), dir: a.dir}
			if stateDir != "" {
				base, err := zfs.NewPathBuilder(stateDir, zfs.ConfinedRelative()).Build(a.sub)
				if err != nil {
					return fmt.Errorf("service %s: %s dir: %w", s.Name(), a.sub, err)
				}
				checked, err := zfs.NewPathBuilder(base.String(), zfs.Confine(), zfs.StrictDescendant()).Check(a.dir)
				if err != nil {
					return fmt.Errorf("service %s: %s dir: %w", s.Name(), a.sub, err)
				}
				item.path = checked
				item.dir = checked.String()
				item.has = true
			}
			toEnsure = append(toEnsure, item)
		}
	}
	for _, item := range toEnsure {
		var err error
		if item.has {
			err = item.path.EnsureDir()
		} else {
			err = zfs.EnsureDir(item.dir)
		}
		if err != nil {
			return fmt.Errorf("service %s: %w", item.svc, err)
		}
		log.Info("alpha", "ensured anchor dir %s", item.dir)
	}
	return nil
}

func ensureConfinedTmpDirs(sockPath string, services []*alphasfile.Service, log *zlog.Logger) error {
	if strings.TrimSpace(sockPath) == "" {
		return nil
	}
	tmpBase := filepath.Dir(filepath.Clean(sockPath))
	if !isSafeAlphaFileRoot(tmpBase) {
		return nil
	}
	var toEnsure []zfs.Path
	for _, s := range services {
		if s == nil || !s.Confined || s.Runtime == nil {
			continue
		}
		subpath, ok := cleanConfinedServiceSubpath(s.Name())
		if !ok {
			return fmt.Errorf("service %q: invalid service name for tmp dir: %w", s.Name(), zfs.ErrPathEscape)
		}
		svcTmpBase, err := zfs.NewPathBuilder(tmpBase, zfs.ConfinedRelative()).Build("services")
		if err != nil {
			return fmt.Errorf("service %s: tmp dir: %w", s.Name(), err)
		}
		p, err := zfs.NewPathBuilder(svcTmpBase.String(), zfs.ConfinedRelative()).Build(subpath)
		if err != nil {
			return fmt.Errorf("service %s: tmp dir: %w", s.Name(), err)
		}
		toEnsure = append(toEnsure, p)
	}
	for _, p := range toEnsure {
		if err := p.EnsureDir(); err != nil {
			return err
		}
		log.Info("alpha", "ensured confined tmp dir %s", p.String())
	}
	return nil
}

// safeEncoder serializes writes from multiple goroutines and silently drops
// events once the underlying connection has gone away.
type safeEncoder struct {
	mu     sync.Mutex
	enc    *protocol.Encoder
	closed atomic.Bool
}

func newSafeEncoder(enc *protocol.Encoder) *safeEncoder {
	return &safeEncoder{enc: enc}
}

func (e *safeEncoder) Send(ev *protocol.Event) {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return
	}
	if err := e.enc.Write(ev); err != nil {
		e.closed.Store(true)
	}
}

func (e *safeEncoder) Close() { e.closed.Store(true) }

// IsClosed exposes the closed flag so callers can skip allocations that
// would only be thrown away by Send.
func (e *safeEncoder) IsClosed() bool { return e.closed.Load() }

type bringupConfig struct {
	stabilization time.Duration
	shutdownGrace time.Duration
}

// bringup bundles the per-configure context every service/provision bringup
// goroutine threads — shared supervisor state, timings, event stream, logger,
// and the failfast flag — so the bringup functions don't each carry five loose
// arguments. Built once in handleConfigure; read-only from the goroutines.
type bringup struct {
	state    *alphaState
	cfg      bringupConfig
	stream   *safeEncoder
	log      *zlog.Logger
	failfast bool
}

func runAlpha(ctx context.Context, rc runConfig) error {
	if rc.SockPath == "" {
		return errors.New("--socket is required")
	}

	// Bind alpha's life to zordon (the spawner) until the commit point; a
	// standalone alpha (no ZORDON_PARENT_FD) runs Forever. The Lifeline is also
	// handed to serveAlpha so handleConfigure can Release it the instant the
	// first bringup commits. daemon.Run arms it (claiming the parent fd via
	// parentwatch) BEFORE serveAlpha opens any file — preserving the invariant
	// that an early open can't be assigned the very fd zordon passed us.
	var until daemon.Until = daemon.Forever()
	var life *daemon.Lifeline
	if rc.ParentFD.IsSet() {
		life = daemon.AsLongAsAlive(rc.ParentFD)
		until = life
	}

	// alpha ends on SIGTERM/SIGINT (the daemon default) — its prior signal
	// surface. A parent death or terminal signal cancels serveAlpha's context,
	// which drives the ordered shutdown. SIGPIPE is drained inside daemon.Run.
	// serveAlpha returns nil after an ordered shutdown (any koniec) and an error
	// only on a startup failure (socket bind, log open) — pass it straight through.
	return daemon.New().Run(ctx, func(ctx context.Context) error {
		return serveAlpha(ctx, rc, life)
	}, until)
}

// serveAlpha is the daemon body: bind the control socket, signal readiness,
// accept configure/invoke/state/shutdown connections, and on koniec — parent
// death / terminal signal (via ctx) or an internal requestShutdown — run the
// ordered shutdown. It assumes daemon.Run already armed the parent-death watch,
// so the first file it opens cannot collide with zordon's inherited fd.
func serveAlpha(ctx context.Context, rc runConfig, life *daemon.Lifeline) error {
	sockPath := rc.SockPath
	zordonHome := rc.Home.Path()
	cfg := bringupConfig{stabilization: rc.Stabilization, shutdownGrace: rc.ShutdownGrace}

	// fsHash is the filesystem-location identity, recovered from the socket
	// path ($TMPDIR/zordon-<fsHash>/alpha.sock). Needed both for the default
	// log path and for the orphan reap below.
	fsHash := fsHashFromSocket(sockPath)

	logF, err := zfs.OpenAppendLog(zfs.NewResolver("", fsHash).AlphaLogFile(rc.LogFile))
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer logF.Close()

	log := zlog.New(logF, false).WithPID(os.Getpid())
	if err := daemon.LowerSelfPriority(); err != nil && !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		log.Warn("alpha", "lower priority: %v", err)
	}
	if nice, err := daemon.ProcessNice(os.Getpid()); err == nil {
		log.Info("alpha", "starting pid=%d socket=%s nice=%d", os.Getpid(), sockPath, nice)
	} else {
		log.Info("alpha", "starting pid=%d socket=%s", os.Getpid(), sockPath)
	}

	if zordonHome != "" && rc.StateDir.IsSet() {
		unlockAlpha, err := rc.Keychain.ForWorkspace(rc.StateDir.Path()).LockAlpha(ctx)
		if err != nil {
			return fmt.Errorf("alpha lock: %w", err)
		}
		defer unlockAlpha()
	} else {
		log.Info("alpha", "lifecycle lock disabled (--state-dir / ZORDON_STATE_DIR not set)")
	}

	// Reap orphans from a previous alpha for THIS fs_hash before binding the
	// control socket: a service binary from the prior run holding a TCP port
	// would make a fresh bind fail otherwise.
	if zordonHome != "" && fsHash != "" {
		if err := registry.ReapByFsHash(rc.Keychain, zordonHome, fsHash, cfg.shutdownGrace, log); err != nil {
			log.Error("alpha", "registry reap: %v", err)
		}
	}

	ln, err := control.Listen(sockPath)
	if err != nil {
		return fmt.Errorf("control listen: %w", err)
	}
	defer ln.Close()
	log.Info("alpha", "listening on %s", sockPath)

	tommyBin := resolveTommyBin(rc.TommyBin.Path())
	if tommyBin == "" {
		log.Error("alpha", "tommy wrapper not found (--tommy-bin / alpha sibling / $PATH) — services run UNWRAPPED; an alpha SIGKILL/OOM will orphan them")
	} else {
		log.Info("alpha", "tommy wrapper: %s", tommyBin)
	}

	state := &alphaState{
		startedAt:   time.Now(),
		fsHash:      fsHash,
		zordonHome:  zordonHome,
		stateDir:    rc.StateDir.Path(),
		sockPath:    sockPath,
		keychain:    rc.Keychain,
		tommyBin:    tommyBin,
		workspace:   rc.Workspace.Name(),
		miseVersion: rc.MiseVersion,
		shutdownCh:  make(chan struct{}),
		life:        life,
	}
	state.buildLimiter.SetMaxCPU(rc.BuildMaxCPU)

	// signalReady means only "alpha is listening", NOT "zordon may detach":
	// zordon blocks in pushConfigure until EventDone, and the Lifeline stays
	// armed across that window (released by handleConfigure on commit), so a
	// zordon death there still shuts us down.
	if err := signalReady(rc.ReadyFD.Int()); err != nil {
		log.Error("alpha", "ready signal: %v", err)
	}

	acceptDone := make(chan struct{})
	go func() {
		acceptLoop(ln, state, cfg, log)
		close(acceptDone)
	}()

	// Wait for the daemon to declare koniec (parent death / terminal signal →
	// ctx) or an internal shutdown request (control-socket OpShutdown, failfast,
	// readiness failure). Either way mirror it into requestShutdown so the
	// bringup goroutines (which select on shutdownCh) unblock. life.Fired()
	// distinguishes a parent death — the conformance contract requires the
	// "zordon parent died" log line on that path and its ABSENCE on a clean exit.
	select {
	case <-ctx.Done():
		if life != nil && life.Fired() {
			log.Error("alpha", "zordon parent died during bringup; shutting down")
			state.requestShutdown("parent (zordon) died during bringup")
		} else {
			reason := "terminal signal"
			if c := context.Cause(ctx); c != nil {
				reason = c.Error()
			}
			log.Info("alpha", "received %s, shutting down children", reason)
			state.requestShutdown(reason)
		}
	case <-state.shutdownCh:
		log.Info("alpha", "shutdown requested: %s", state.shutdownReason)
	}

	// Ordered shutdown so the conn that triggered shutdown can flush its final
	// EventError/EventDone and close cleanly:
	//   1. close listener  -> no new connections accepted
	//   2. wait acceptLoop -> in-flight registerHandler() calls observed
	//   3. shutdownAll     -> close stopCh / wait done for every service
	//   4. drain handlers  -> defer conn.Close() in handleConn fires before
	//                         exit, so zordon sees the final event then EOF;
	//                         bounded by shutdownGrace so a hung handler can't
	//                         pin alpha.
	_ = ln.Close()
	<-acceptDone
	state.shutdownAll(log)
	select {
	case <-state.drainedCh():
	case <-time.After(cfg.shutdownGrace):
		log.Error("alpha", "handlers did not drain within %s, exiting anyway", cfg.shutdownGrace)
	}
	return nil
}

func signalReady(fd int) error {
	if fd == 0 {
		return nil
	}
	if fd < 3 {
		return fmt.Errorf("bad --ready-fd=%d (below first ExtraFiles slot)", fd)
	}
	f := os.NewFile(uintptr(fd), "zordon-ready")
	if f == nil {
		return fmt.Errorf("fd %d not open", fd)
	}
	defer f.Close()
	// VERSION goes first: zordon's reader returns as soon as it sees READY,
	// so anything written after it would never be read.
	if _, err := fmt.Fprintln(f, "VERSION="+zversion.Get().Version); err != nil {
		return err
	}
	_, err := fmt.Fprintln(f, "READY=1")
	return err
}

func acceptLoop(ln net.Listener, state *alphaState, cfg bringupConfig, log *zlog.Logger) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Error("alpha", "accept: %v", err)
			return
		}
		// Register the handler's done channel BEFORE spawning so the
		// shutdown-side drainedCh() snapshot can't observe an empty list
		// between Accept and the goroutine's first instruction.
		done := state.registerHandler()
		go func() {
			defer close(done)
			handleConn(conn, state, cfg, log)
		}()
	}
}

func handleConn(conn net.Conn, state *alphaState, cfg bringupConfig, log *zlog.Logger) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))

	dec := protocol.NewDecoder(conn)
	enc := protocol.NewEncoder(conn)

	var req protocol.Request
	if err := dec.Read(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return
		}
		log.Error("alpha", "read req: %v", err)
		_ = enc.Write(&protocol.Response{Error: err.Error()})
		return
	}

	switch req.Op {
	case protocol.OpConfigure:
		_ = conn.SetDeadline(time.Time{})
		handleConfigure(&req, state, cfg, enc, log)
	case protocol.OpState:
		_ = enc.Write(&protocol.Response{OK: true, State: state.snapshot()})
	case protocol.OpShutdown:
		log.Info("alpha", "shutdown op received")
		state.requestShutdown("control socket: shutdown op received")
		_ = enc.Write(&protocol.Response{OK: true})
	case protocol.OpInvoke:
		_ = conn.SetDeadline(time.Time{})
		handleInvoke(&req, state, cfg, enc, log)
	case protocol.OpClean:
		_ = conn.SetDeadline(time.Time{})
		handleClean(&req, state, cfg, enc, log)
	default:
		_ = enc.Write(&protocol.Response{Error: fmt.Sprintf("unknown op: %q", req.Op)})
	}
}

// handleInvoke runs one already-registered provision on demand, inside the
// live alpha, and streams the same Event sequence as Configure. It reuses the
// CmdRef template path: a synthetic provisionCtx points its CmdRef at the
// target so runProvision pulls the target's resolved check/cmd/verify snippets,
// while env (the target's own overlaid with the caller's overrides), cwd,
// toolchain and barriers stay the target service's.
//
// The per-invoke bringup carries failfast=false: a failed invoke reaches the
// `failure` terminal and reports EventError, but never calls requestShutdown —
// that is the "run a provision like a script without killing alpha" contract.
// Shutdown still reaches an in-flight invoke: runProvision selects on
// state.shutdownCh, and this handler runs in a registered handleConn goroutine
// that shutdownAll drains.
func handleInvoke(req *protocol.Request, state *alphaState, cfg bringupConfig, enc *protocol.Encoder, log *zlog.Logger) {
	stream := newSafeEncoder(enc)
	defer stream.Close()

	if req.Invoke == nil || req.Invoke.Provision == "" {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "invoke: missing provision id"})
		return
	}
	id := req.Invoke.Provision

	state.mu.RLock()
	target := state.provisions[id]
	var parent *serviceCtx
	if target != nil {
		for _, sc := range state.services {
			if sc.id == target.serviceID {
				parent = sc
				break
			}
		}
	}
	state.mu.RUnlock()

	if target == nil {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("invoke: unknown provision %q", id)})
		return
	}
	if parent == nil {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("invoke: service for %q is not running; run `zordon start`", id)})
		return
	}

	// Effective snippets: an invoker provision (CmdRef) runs its template's
	// snippets; everything else runs its own. Resolved once here so we can
	// substitute argument placeholders into concrete strings.
	check, cmd, verify := target.step.Check, target.step.Cmd, target.step.Verify
	if target.step.CmdRef != "" {
		state.mu.RLock()
		tpl := state.provisions[target.step.CmdRef]
		state.mu.RUnlock()
		if tpl == nil {
			stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("invoke %s: cmd-ref target %q not found", id, target.step.CmdRef)})
			return
		}
		check, cmd, verify = tpl.step.Check, tpl.step.Cmd, tpl.step.Verify
	}

	// Validate the supplied arguments against the declared set and substitute
	// their placeholders. Arg-bearing provisions are never CmdRef invokers
	// (rejected at eval), so the declarations always belong to `target`.
	subst, err := resolveProvisionArgs(target.step.Arguments, req.Invoke.Args)
	if err != nil {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("invoke %s: %v", id, err)})
		return
	}
	check = substituteArgs(check, subst)
	cmd = substituteArgs(cmd, subst)
	verify = substituteArgs(verify, subst)

	// Synthetic step: concrete snippets, no `after` (fires now), the target's
	// declared env overlaid by the caller's.
	step := &alphasfile.ProvisionStep{
		Name:   target.step.Name + "@invoke",
		Check:  check,
		Cmd:    cmd,
		Verify: verify,
		Env:    target.step.Env.Join(zenv.EnvironmentVariables(req.Invoke.Env)),
	}
	pc := newProvisionCtx(target.serviceID, step)

	log.Info("alpha", "invoke %s (args=%d, env=%d override(s))", id, len(req.Invoke.Args), len(req.Invoke.Env))
	b := &bringup{state: state, cfg: cfg, stream: stream, log: log, failfast: false}
	runProvision(b, pc, parent)

	if pc.lifecycle.Reached("success") {
		stream.Send(&protocol.Event{Kind: protocol.EventDone})
		return
	}
	stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("invoke %s: provision failed", id)})
}

// handleClean runs each provision's `clean` teardown snippet against a
// STOPPED stack. It mirrors handleConfigure's setup (store config,
// materialize files + toolchains) but never spawns the services
// (bringupAndSupervise). For every provision that declares a `clean`
// snippet it builds a synthetic step — same trick as handleInvoke — whose
// cmd IS the clean snippet, with no `after` (fires now; nothing is running
// to wait on) and no check/verify, then runs it via runProvision in REVERSE
// declaration order (teardown is the inverse of bringup). failfast is off:
// a failed clean reports EventError but never shuts anything down.
//
// Service contexts are built locally, NOT addService'd: a registered ctx
// whose bringup goroutine never runs would leave its `done` channel open
// and hang the follow-up OpShutdown in shutdownAll. runProvision only needs
// the parent's name/toolchain; bin resolution reads state.config/toolchains,
// both populated below.
func handleClean(req *protocol.Request, state *alphaState, cfg bringupConfig, enc *protocol.Encoder, log *zlog.Logger) {
	stream := newSafeEncoder(enc)
	defer stream.Close()

	if req.Configure == nil || req.Configure.Alphasfile == nil {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "clean: missing alphasfile"})
		return
	}
	args := req.Configure
	newConfig := args.Alphasfile
	var miseVer tools.MiseVersion
	if args.MiseVersion != "" {
		if err := miseVer.Set(args.MiseVersion); err != nil {
			stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "clean: " + err.Error()})
			return
		}
	}
	if args.BuildMaxCPU < 0 {
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("clean: invalid build.maxcpu %d", args.BuildMaxCPU)})
		return
	}

	state.configure(args.AlphasfilePath, args.FsHash, args.CfgHash, args.ParentDotenv, args.ParentEnv, args.Agent, miseVer, buildquota.MaxCPU(args.BuildMaxCPU), newConfig)
	services := newConfig.All()
	log.Info("alpha", "clean: configured from %s (%d services)", args.AlphasfilePath, len(services))

	b := &bringup{state: state, cfg: cfg, stream: stream, log: log, failfast: false}

	if err := materializeFiles(services, state, log); err != nil {
		log.Error("alpha", "clean: materialize files: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "file: " + err.Error()})
		return
	}
	if err := ensureAnchorDirs(state.stateDir, services, log); err != nil {
		log.Error("alpha", "clean: ensure anchor dirs: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "anchor dir: " + err.Error()})
		return
	}
	if err := ensureConfinedTmpDirs(state.sockPath, services, log); err != nil {
		log.Error("alpha", "clean: ensure confined tmp dirs: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "tmp dir: " + err.Error()})
		return
	}

	// Materialize toolchains so a clean snippet that shells out to the
	// service's tooling (psql, redis-cli, bundle exec) finds it on PATH.
	// runProvision's toolchainEnv blocks on the `ready` barrier, so spawning
	// the goroutines here is enough — they short-circuit when the install is
	// already cached in ZORDON_HOME.
	ctx := state.shutdownCtx()
	for _, tc := range pinnedToolchains(newConfig.Toolchain) {
		state.addToolchain(tc)
		go bringupToolchain(ctx, b, tc)
	}
	pkgSeen := map[string]bool{}
	for _, svc := range services {
		if svc.Toolchain != alphasfile.ToolchainPkg || svc.Pkg == nil {
			continue
		}
		if pkgSeen[svc.Pkg.Name] {
			continue
		}
		pkgSeen[svc.Pkg.Name] = true
		tc := newToolchainCtx(svc.Pkg.Name, svc.Pkg.Version, nil, nil)
		tc.isPkg = true
		if svc.Runtime != nil {
			tc.installEnv = svc.Runtime.BuildEnv
		}
		state.addToolchain(tc)
		go bringupToolchain(ctx, b, tc)
	}

	// Reverse order: services last-declared first, provisions within a
	// service last-declared first.
	cleaned := 0
	for _, svc := range slices.Backward(services) {
		if svc.Runtime == nil {
			continue
		}
		parent := newServiceCtx(svc.Name(), svc.Toolchain)
		parent.id = svc.ID()
		serviceID := svc.ID()
		steps := svc.Runtime.Provision
		for _, orig := range slices.Backward(steps) {
			if strings.TrimSpace(orig.Clean) == "" {
				continue
			}
			step := &alphasfile.ProvisionStep{
				Name: orig.Name + "@clean",
				Cmd:  orig.Clean,
				Env:  orig.Env,
			}
			pc := newProvisionCtx(serviceID, step)
			log.Info("alpha", "clean %s.runtime.provision.%s", serviceID, orig.Name)
			runProvision(b, pc, parent)
			cleaned++
		}
	}

	log.Info("alpha", "clean: ran %d provision clean step(s)", cleaned)
	stream.Send(&protocol.Event{Kind: protocol.EventDone})
}

// resolveProvisionArgs validates supplied invocation values against a
// provision's declared arguments and returns name→string for placeholder
// substitution. A supplied key with no declaration, a missing required
// argument, or a value whose type doesn't match the declaration is an error;
// an omitted optional argument uses its default (or "").
//
// This is the authoritative type check: the MCP input schema is only a hint to
// the client, and a raw OpInvoke can bypass it entirely.
func resolveProvisionArgs(decls []*alphasfile.ProvisionArg, supplied map[string]any) (map[string]string, error) {
	declared := make(map[string]*alphasfile.ProvisionArg, len(decls))
	for _, d := range decls {
		declared[d.Name] = d
	}
	for k := range supplied {
		if _, ok := declared[k]; !ok {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
	}
	out := make(map[string]string, len(decls))
	for _, d := range decls {
		v, ok := supplied[d.Name]
		if !ok {
			switch {
			case d.Default != nil:
				v = d.Default
			case d.Required:
				return nil, fmt.Errorf("missing required argument %q", d.Name)
			default:
				out[d.Name] = "" // optional, absent
				continue
			}
		}
		s, err := coerceArg(d, v)
		if err != nil {
			return nil, err
		}
		out[d.Name] = s
	}
	return out, nil
}

// coerceArg type-checks a value against an argument's declared type and renders
// it for the shell. JSON numbers decode to float64; eval defaults to int64.
func coerceArg(d *alphasfile.ProvisionArg, v any) (string, error) {
	switch d.Type {
	case "number":
		switch n := v.(type) {
		case float64:
			if i := int64(n); float64(i) == n {
				return strconv.FormatInt(i, 10), nil
			}
			return strconv.FormatFloat(n, 'g', -1, 64), nil
		case int64:
			return strconv.FormatInt(n, 10), nil
		case int:
			return strconv.Itoa(n), nil
		default:
			return "", fmt.Errorf("argument %q must be a number, got %T", d.Name, v)
		}
	case "bool":
		b, ok := v.(bool)
		if !ok {
			return "", fmt.Errorf("argument %q must be a bool, got %T", d.Name, v)
		}
		return strconv.FormatBool(b), nil
	default: // string
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("argument %q must be a string, got %T", d.Name, v)
		}
		return s, nil
	}
}

// substituteArgs replaces each argument's placeholder sentinel in a snippet
// with its resolved value.
func substituteArgs(snippet string, subst map[string]string) string {
	if snippet == "" || len(subst) == 0 {
		return snippet
	}
	for name, val := range subst {
		snippet = strings.ReplaceAll(snippet, alphasfile.ArgSentinel(name), val)
	}
	return snippet
}

func handleConfigure(req *protocol.Request, state *alphaState, cfg bringupConfig, enc *protocol.Encoder, log *zlog.Logger) {
	if req.Configure == nil || req.Configure.Alphasfile == nil {
		_ = enc.Write(&protocol.Event{Kind: protocol.EventError, Error: "configure: missing alphasfile"})
		return
	}

	failfast := req.Configure.Failfast
	newConfig := req.Configure.Alphasfile
	var miseVer tools.MiseVersion
	if req.Configure.MiseVersion != "" {
		if err := miseVer.Set(req.Configure.MiseVersion); err != nil {
			_ = enc.Write(&protocol.Event{Kind: protocol.EventError, Error: "configure: " + err.Error()})
			return
		}
	}
	if req.Configure.BuildMaxCPU < 0 {
		_ = enc.Write(&protocol.Event{Kind: protocol.EventError, Error: fmt.Sprintf("configure: invalid build.maxcpu %d", req.Configure.BuildMaxCPU)})
		return
	}

	// Determine services to stop: those running but missing or changed in newConfig
	toStop := make(map[string]bool)
	state.mu.RLock()
	oldConfig := state.config
	running := make(map[string]bool)
	for name := range state.services {
		running[name] = true
	}
	state.mu.RUnlock()

	if oldConfig != nil {
		newSvcs := make(map[string]*alphasfile.Service)
		for _, s := range newConfig.All() {
			newSvcs[s.Name()] = s
		}

		for _, oldSvc := range oldConfig.All() {
			name := oldSvc.Name()
			if !running[name] {
				continue
			}
			newSvc, exists := newSvcs[name]
			if !exists || fmt.Sprintf("%v", oldSvc) != fmt.Sprintf("%v", newSvc) {
				toStop[name] = true
			}
		}
	}

	if len(toStop) > 0 {
		state.stopServices(toStop)
	}

	state.configure(req.Configure.AlphasfilePath, req.Configure.FsHash, req.Configure.CfgHash, req.Configure.ParentDotenv, req.Configure.ParentEnv, req.Configure.Agent, miseVer, buildquota.MaxCPU(req.Configure.BuildMaxCPU), newConfig)
	services := newConfig.All()
	files := newConfig.AllFiles()
	log.Info("alpha", "configured from %s (%d services, %d files, failfast=%v, build.maxcpu=%d), starting bringup",
		req.Configure.AlphasfilePath, len(services), len(files), failfast, state.buildLimiter.Quota())

	stream := newSafeEncoder(enc)
	b := &bringup{state: state, cfg: cfg, stream: stream, log: log, failfast: failfast}
	defer stream.Close()

	if err := materializeFiles(services, state, log); err != nil {
		log.Error("alpha", "materialize files: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "file: " + err.Error()})
		return
	}
	if err := ensureAnchorDirs(state.stateDir, services, log); err != nil {
		log.Error("alpha", "ensure anchor dirs: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "anchor dir: " + err.Error()})
		return
	}
	if err := ensureConfinedTmpDirs(state.sockPath, services, log); err != nil {
		log.Error("alpha", "ensure confined tmp dirs: %v", err)
		stream.Send(&protocol.Event{Kind: protocol.EventError, Error: "tmp dir: " + err.Error()})
		return
	}

	// Materialize every pinned toolchain BEFORE services try to spawn.
	// One goroutine per (lang, version): EnsureMise + EnsureTools +
	// MiseEnv, cached on tc.env, Reach("ready"). Service goroutines
	// pick this up via the implicit `toolchain.<lang>@ready` dep
	// injected into runtime.after below — and via applyToolchainEnv's
	// belt-and-braces wait for code paths that don't go through the
	// after loop (provisions, build cmd).
	//
	// Allocated even when toolchains are already cached on disk: the
	// bringupToolchain goroutine short-circuits to Reach("ready") in
	// microseconds when the install is a no-op, and other entities can
	// always resolve `toolchain.X@ready` as a barrier.
	ctx := state.shutdownCtx()
	var configuredToolchains []*toolchainCtx
	for _, tc := range pinnedToolchains(newConfig.Toolchain) {
		state.addToolchain(tc)
		configuredToolchains = append(configuredToolchains, tc)
		go bringupToolchain(ctx, b, tc)
	}

	// pkg services: each declares a native package (redis/postgres/…)
	// materialized by mise. Keyed by the mise tool name so peers sharing
	// a package share one install + one barrier. Same bringup goroutine
	// as language toolchains (EnsureMise → install → MiseEnv → ready);
	// gated into each pkg service via the implicit toolchain.<tool>@ready
	// dep (see toolchainAfter / toolchainKey).
	pkgSeen := map[string]bool{}
	for _, svc := range services {
		if svc.Toolchain != alphasfile.ToolchainPkg || svc.Pkg == nil {
			continue
		}
		if pkgSeen[svc.Pkg.Name] {
			continue
		}
		pkgSeen[svc.Pkg.Name] = true
		tc := newToolchainCtx(svc.Pkg.Name, svc.Pkg.Version, nil, nil)
		tc.isPkg = true
		if svc.Runtime != nil {
			tc.installEnv = svc.Runtime.BuildEnv
		}
		state.addToolchain(tc)
		configuredToolchains = append(configuredToolchains, tc)
		go bringupToolchain(ctx, b, tc)
	}

	// Pre-allocate every entity FIRST so cross-refs in `after` resolve
	// the moment we spawn goroutines. Each ctx exposes its barriers
	// immediately even though cmd hasn't been started yet — the bringup
	// goroutine assigns sc.cmd inside itself once it's past the deps.
	var toBringup []*alphasfile.Service
	for _, svc := range services {
		if running[svc.Name()] && !toStop[svc.Name()] {
			continue
		}
		toBringup = append(toBringup, svc)
	}
	bringupStart := time.Now()
	serviceCtxs := map[string]*serviceCtx{}
	for _, svc := range toBringup {
		sc := newServiceCtx(svc.Name(), svc.Toolchain)
		sc.id = svc.ID()
		sc.holdPorts(svc.Ports, state.keychain, log)
		state.addService(sc)
		serviceCtxs[svc.Name()] = sc
	}
	var provs []provEntry
	for _, svc := range toBringup {
		if svc.Runtime == nil {
			continue
		}
		parent := serviceCtxs[svc.Name()]
		for _, step := range svc.Runtime.Provision {
			pc := newProvisionCtx(svc.ID(), step)
			// Latent provisions (`after = never`) are registered so they
			// resolve as barriers and can be used as CmdRef templates by
			// other services, but no goroutine runs them at bringup —
			// they fire only when a peer invokes them for itself.
			state.addProvision(pc)
			if step.Latent {
				// No supervisor will ever set this latent's `done`, so
				// close it eagerly. Without this, shutdownAll's
				// `for pc := range provisions { <-pc.done }` deadlocks
				// on the latent's never-fired channel — alpha then
				// lingers forever on any subsequent OpShutdown / SIGINT,
				// pgrep stacks alphas, and the user has no clean way
				// out except SIGKILL of every alpha by hand. We do NOT
				// Reach() any lifecycle state: peer waiters on a
				// latent's barrier are a configuration error (templates
				// are not real entities to depend on), and silently
				// satisfying their wait would mask that error.
				close(pc.done)
				continue
			}
			provs = append(provs, provEntry{pc: pc, parent: parent, detached: step.Detached})
		}
	}

	// Spawn everything. Each goroutine selects on its deps and blocks
	// only when it must; bringup parallelism is naturally bounded by
	// the dep graph the user authored.
	for _, svc := range toBringup {
		go bringupAndSupervise(b, svc, serviceCtxs[svc.Name()])
	}
	for _, p := range provs {
		go runProvision(b, p.pc, p.parent)
	}

	bringupDone := make(chan struct{})
	defer close(bringupDone)
	go watchBringupProgress(bringupDone, bringupStart, toBringup, serviceCtxs, provs, state, stream, log)

	// Wait for every service to settle (ready ∪ failed). doneBar is the
	// composed "outcome decided" barrier — fires regardless of which
	// terminal state was reached.
	for _, sc := range serviceCtxs {
		select {
		case <-sc.doneBar.Wait():
		case <-state.shutdownCh:
			if reason := state.shutdownReason; reason != "" {
				stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
			}
			return
		}
	}
	for name, sc := range serviceCtxs {
		if !sc.lifecycle.Reached("ready") {
			if failfast {
				reason := fmt.Sprintf("failfast: %s failed during bringup", name)
				stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
				state.requestShutdown(reason)
				return
			}
		}
	}

	// Now wait for non-detached provisions. Detached ones keep running
	// in the background; alpha shutdown will reap them with the rest.
	for _, p := range provs {
		if p.detached {
			continue
		}
		select {
		case <-p.pc.doneBar.Wait():
		case <-state.shutdownCh:
			if reason := state.shutdownReason; reason != "" {
				stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
			}
			return
		}
	}
	for _, p := range provs {
		if p.detached {
			continue
		}
		if !p.pc.lifecycle.Reached("success") && failfast {
			reason := fmt.Sprintf("failfast: provision %s failed", p.pc.id)
			stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
			state.requestShutdown(reason)
			return
		}
	}

	for _, tc := range configuredToolchains {
		select {
		case <-tc.doneBar.Wait():
		case <-state.shutdownCh:
			if reason := state.shutdownReason; reason != "" {
				stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
			}
			return
		}
	}
	for _, tc := range configuredToolchains {
		if !tc.lifecycle.Reached("ready") && failfast {
			reason := fmt.Sprintf("failfast: %s failed during bringup", tc.displayName())
			stream.Send(&protocol.Event{Kind: protocol.EventError, Error: reason})
			state.requestShutdown(reason)
			return
		}
	}

	// Commit point: the first bringup succeeded, so alpha is now committed to
	// staying up. Release the zordon Lifeline BEFORE EventDone — zordon exits
	// the instant it reads EventDone, and Release (Watcher.Stop sets its guard
	// before closing the fd) guarantees that the subsequent pipe close can't be
	// misread as a death. life is nil for a standalone alpha.
	if state.life != nil {
		state.life.Release()
	}
	stream.Send(&protocol.Event{
		Kind:    protocol.EventDone,
		Summary: buildStartSummary(toBringup, serviceCtxs, provs, bringupStart, time.Now()),
	})
	log.Info("alpha", "bringup complete")
}

// watchBringupProgress periodically logs what handleConfigure is still waiting
// on so a long or stuck build, readiness probe, toolchain install, or provision
// never leaves the user facing a silent terminal.
func watchBringupProgress(done <-chan struct{}, bringupStart time.Time, services []*alphasfile.Service, serviceCtxs map[string]*serviceCtx, provs []provEntry, state *alphaState, stream *safeEncoder, log *zlog.Logger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-state.shutdownCh:
			return
		case <-ticker.C:
			now := time.Now()
			pending := describeBringupWait(services, serviceCtxs, provs, state, bringupStart, now)
			if pending == "" {
				continue
			}
			msg := fmt.Sprintf("still bringing up (%s elapsed): waiting on %s",
				now.Sub(bringupStart).Round(time.Second), pending)
			log.Info("alpha", "%s", msg)
			stream.Send(&protocol.Event{Kind: protocol.EventLog, Service: "alpha", Stream: "stderr", Line: msg})
		}
	}
}

type bringupWaitItem struct {
	name  string
	phase string
	since time.Time
}

func describeBringupWait(services []*alphasfile.Service, serviceCtxs map[string]*serviceCtx, provs []provEntry, state *alphaState, bringupStart, now time.Time) string {
	var items []bringupWaitItem
	counts := make(map[string]int)
	seenTC := make(map[*toolchainCtx]bool)
	for _, svc := range services {
		sc := serviceCtxs[svc.Name()]
		if sc == nil || sc.doneBar.Triggered() {
			continue
		}
		phase := "starting"
		since := bringupStart
		switch {
		case !sc.build.Reached("running"):
			phase = "waiting for dependencies"
			if t, ok := sc.lifecycle.ReachedAt("scheduled"); ok {
				since = t
			}
			if tc := state.toolchainFor(svc); tc != nil && !tc.doneBar.Triggered() {
				seenTC[tc] = true
				phase = tc.waitStatus()
				if t, ok := tc.lifecycle.ReachedAt("installing"); ok {
					since = t
				}
			}
		case !sc.buildDoneBar.Triggered():
			phase = cmp.Or(sc.BuildPhase(), "building")
			if t, ok := sc.build.ReachedAt("running"); ok {
				since = t
			}
		case sc.lifecycle.Reached("running"):
			phase = "probing readiness"
			if t, ok := sc.lifecycle.ReachedAt("running"); ok {
				since = t
			}
		}
		counts[phase]++
		items = append(items, bringupWaitItem{name: svc.Name(), phase: phase, since: since})
	}
	for _, tc := range state.unreadyToolchains() {
		if seenTC[tc] {
			continue
		}
		phase := cmp.Or(tc.Phase(), "installing")
		since := bringupStart
		if t, ok := tc.lifecycle.ReachedAt("installing"); ok {
			since = t
		}
		counts[phase]++
		items = append(items, bringupWaitItem{name: tc.displayName(), phase: phase, since: since})
	}
	for _, p := range provs {
		if p.detached || p.pc.doneBar.Triggered() {
			continue
		}
		label := p.pc.step.Name
		if p.parent != nil {
			label = p.parent.name + "/" + label
		}
		phase := "waiting for dependencies"
		since := bringupStart
		if p.pc.lifecycle.Reached("running") {
			phase = "running"
			if t, ok := p.pc.lifecycle.ReachedAt("running"); ok {
				since = t
			}
		}
		counts[phase]++
		items = append(items, bringupWaitItem{name: "provision " + label, phase: phase, since: since})
	}
	if len(items) == 0 {
		return ""
	}
	if len(items) <= 3 {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = fmt.Sprintf("%s (%s)", it.name, it.phase)
		}
		return strings.Join(parts, ", ")
	}
	phaseOrder := []string{"building", "waiting for build slot", "probing readiness", "running", "starting", "waiting for dependencies"}
	seenPhase := make(map[string]bool, len(phaseOrder))
	var phaseParts []string
	for _, ph := range phaseOrder {
		seenPhase[ph] = true
		if c := counts[ph]; c > 0 {
			phaseParts = append(phaseParts, fmt.Sprintf("%d %s", c, ph))
		}
	}
	for _, ph := range slices.Sorted(maps.Keys(counts)) {
		if !seenPhase[ph] && counts[ph] > 0 {
			phaseParts = append(phaseParts, fmt.Sprintf("%d %s", counts[ph], ph))
		}
	}
	slices.SortStableFunc(items, func(a, b bringupWaitItem) int {
		return a.since.Compare(b.since)
	})
	var longest []string
	for _, it := range items[:3] {
		dur := max(now.Sub(it.since).Round(time.Second), 0)
		longest = append(longest, fmt.Sprintf("%s (%s %s)", it.name, it.phase, dur))
	}
	return fmt.Sprintf("%d: %s; longest: %s", len(items), strings.Join(phaseParts, ", "), strings.Join(longest, ", "))
}

// provEntry pairs a provision with its parent service so the bringup
// waiter and the start summary can reach both its lifecycle timing and
// its owning service's name.
type provEntry struct {
	pc       *provisionCtx
	parent   *serviceCtx
	detached bool
}

// buildStartSummary reads the per-entity timestamps recorded during bringup
// and hands them to summary.Build (which owns the phase math and ordering).
// Only services that reached ready are included: a non-failfast run may leave
// a failed service behind, whose timing is meaningless and already reported
// via EventServiceFail.
func buildStartSummary(services []*alphasfile.Service, serviceCtxs map[string]*serviceCtx, provs []provEntry, bringupStart, now time.Time) *summary.StartSummary {
	var svcs []summary.Service
	for _, svc := range services {
		sc := serviceCtxs[svc.Name()]
		if sc == nil || !sc.lifecycle.Reached("ready") {
			continue
		}
		scheduled, _ := sc.lifecycle.ReachedAt("scheduled")
		buildDone, _ := sc.build.ReachedAt("success")
		running, _ := sc.lifecycle.ReachedAt("running")
		ready, _ := sc.lifecycle.ReachedAt("ready")
		item := summary.Service{
			Name:      svc.Name(),
			Toolchain: svc.Toolchain,
			Scheduled: scheduled,
			Started:   sc.startedAt,
			BuildDone: buildDone,
			Running:   running,
			Ready:     ready,
		}
		for _, d := range sc.deps {
			item.Deps = append(item.Deps, summary.Dep{Ref: d.ref, SatisfiedAt: d.at})
		}
		svcs = append(svcs, item)
	}

	var provisions []summary.Provision
	for _, p := range provs {
		pc := p.pc
		scheduled, _ := pc.lifecycle.ReachedAt("scheduled")
		running, _ := pc.lifecycle.ReachedAt("running")
		done, _ := provisionTerminalAt(pc)
		item := summary.Provision{
			Name:      pc.step.Name,
			After:     pc.step.After,
			Detached:  p.detached,
			Scheduled: scheduled,
			Running:   running,
			Done:      done,
		}
		if p.parent != nil {
			item.Service = p.parent.name
		}
		provisions = append(provisions, item)
	}

	return summary.Build(bringupStart, now, svcs, provisions)
}

// provisionTerminalAt returns when a provision reached a terminal state
// (success or failure) and whether it has. A detached provision still
// running when the bringup completed has neither — its run duration is
// omitted rather than guessed.
func provisionTerminalAt(pc *provisionCtx) (time.Time, bool) {
	if t, ok := pc.lifecycle.ReachedAt("success"); ok {
		return t, true
	}
	return pc.lifecycle.ReachedAt("failure")
}

// toolchainAfter returns the implicit dep a service waits on before its
// build: its toolchain's ready barrier, when the toolchain is pinned.
//
// The toolchain entity becomes a hard precondition because every spawn
// (build cmd, runtime cmd, provision shells) layers tc.env onto its
// cmd.Env via applyToolchainEnv — and that env can only be cached once
// `mise install` + `gem install bundler` etc. have completed.
// toolchainKey is the state.toolchains map key (and barrier-ref segment)
// for a service's materialized toolchain. Language services key by their
// toolchain label; a pkg service keys by its mise tool name, so peers
// sharing a package share one install and one `toolchain.<tool>@ready`
// barrier.
func toolchainKey(svc *alphasfile.Service) string {
	if svc.Toolchain == alphasfile.ToolchainPkg && svc.Pkg != nil {
		return svc.Pkg.Name
	}
	if svc.ToolchainKey != "" {
		return svc.ToolchainKey
	}
	return svc.Toolchain
}

// artifactName is the file name of a service's build output inside its
// bin dir. It is the bare label, never the `<module>/<name>` display name:
// the module is already the bin dir's last segment.
func artifactName(svc *alphasfile.Service) string {
	if svc.Runtime == nil {
		return ""
	}
	return svc.Runtime.Name
}

// serviceNameOfRef maps a canonical service id (service.<tc>.<n> or
// component.<c>.service.<tc>.<n>) to the state.services key, the display name.
func serviceNameOfRef(id string) (string, bool) {
	module, _, name, _, ok := alphasfile.ParseServiceRef(id)
	if !ok {
		return "", false
	}
	return alphasfile.DisplayName(module, name), true
}

func toolchainAfter(svc *alphasfile.Service, state *alphaState) []string {
	key := toolchainKey(svc)
	state.mu.RLock()
	_, pinned := state.toolchains[key]
	state.mu.RUnlock()
	if pinned {
		ref := "toolchain." + key
		if prefix := svc.Module + "/"; svc.Module != alphasfile.DefaultModule && key == svc.ToolchainKey && strings.HasPrefix(key, prefix) {
			ref = alphasfile.ToolchainRef(svc.Module, strings.TrimPrefix(key, prefix))
		}
		return []string{ref + "@ready"}
	}
	return nil
}

// bringupAndSupervise runs one service's full lifecycle on a single
// goroutine: wait for the toolchain → prepare/build → wait for
// runtime.after deps → start → race
// probe vs cmd self-exit → reach ready or failed → supervise until
// external stop or self-exit → reach stopped or failed (terminal).
// sc.done closes on return so anyone selecting on it (other bringup
// goroutines, handleConfigure's outcome wait, shutdownAll) unblocks.
func bringupAndSupervise(b *bringup, svc *alphasfile.Service, sc *serviceCtx) {
	state, stream, log, failfast := b.state, b.stream, b.log, b.failfast
	defer close(sc.done)
	defer sc.releasePorts()
	// Note: DO NOT removeService here. Entity entries (and their
	// closed barriers) must remain in state.services for the rest of
	// the configure so late waiters — other provisions chained via
	// after, or a slow handler reading status — can still resolve the
	// canonical ref. Cleanup happens at the next stopServices (this
	// service replaced) or at shutdownAll (whole alpha gone).

	name := svc.Name()

	// 1. Wait for the toolchain. Build, runtime and provisions all run
	//    under it, so nothing of this service starts before it's ready.
	if !waitAfter(b, sc, toolchainAfter(svc, state)) {
		return
	}

	log.Info("alpha", "bringup service=%s toolchain=%s", name, svc.Toolchain)
	stream.Send(&protocol.Event{Kind: protocol.EventServiceStart, Service: name})

	state.mu.RLock()
	agent := state.agentMode
	state.mu.RUnlock()

	// 2. Prepare. Two stages with different concurrency profiles:
	//
	//    a. Workspace materialization (git clone --bare + git worktree
	//       add): serialized per-primary via state.primaryLockFor so
	//       monorepo siblings don't race on the same bare clone path.
	//       Cheap when the bare already exists — just a `git fetch`.
	//    b. Build: parallel across all services. Each writes to its own
	//       dest dir / bin dir, so there's nothing to serialize. The
	//       lock is RELEASED before this step kicks off, which means a
	//       monorepo with five services builds five in parallel rather
	//       than queueing behind whichever sibling got the lock first.
	//
	//    Around both stages, drive the build lifecycle:
	//    running → success/failure. Cross-service waiters on
	//    `service.X.build@success` block here.
	sc.build.Reach("running")
	prepareFail := func(err error) {
		log.Error("alpha", "prepare %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: fmt.Sprintf("Ayiyiyiyi! %s", err)})
		sc.build.Reach("failure")
		sc.lifecycle.Reach("failed")
		// Without this a `--failfast=false` stack would keep reporting the
		// service as still starting: readiness is otherwise only ever set
		// from the spawn onwards, which this service never reaches.
		state.setReadiness(name, protocol.ReadinessFailed)
		// Failfast: a failed prepare means this service will never reach
		// ready. Trigger the alpha-wide shutdown immediately so peers
		// still in their own dep-wait or post-prepare gate bail out
		// instead of marching on to runtime spawn. Without this, peers
		// would only notice at the outer bringup loop's final reckoning
		// (after every doneBar has fired) — i.e., far too late.
		if failfast {
			state.requestShutdown(fmt.Sprintf("failfast: service %s prepare failed: %v", name, err))
		}
	}
	// prepCtx bridges alpha-wide shutdown + this-service stop into a ctx so
	// newPrepareRunner can SIGTERM/SIGKILL the build/git pgid on cancel.
	// Without it, a long-running build (cargo install, big go module graph)
	// or a slow git clone would block bringupAndSupervise in c.Wait, sc.done
	// would never close, and state.shutdownAll would hang alpha forever —
	// which is what surfaced as multiple alpha processes accumulating across
	// repeated Ctrl-C-then-restart cycles. Background is acceptable here:
	// bringupAndSupervise is one service's lifecycle entry point and has no
	// parent ctx to inherit; the cancel channels above ARE the parent.
	prepCtx, cancelPrep := context.WithCancel(context.Background())
	defer cancelPrep()
	go func() {
		select {
		case <-state.shutdownCh:
			cancelPrep()
		case <-sc.stopCh:
			cancelPrep()
		case <-prepCtx.Done():
		}
	}()

	var (
		repoDir string
		err     error
	)
	if primaryKey := primaryKeyOf(svc); primaryKey != "" {
		mu := state.primaryLockFor(primaryKey)
		mu.Lock()
		repoDir, err = prepareWorkspace(prepCtx, svc, name, state.workspace, state.zordonHome, state.stateDir, stream, log)
		mu.Unlock()
	} else {
		repoDir, err = prepareWorkspace(prepCtx, svc, name, state.workspace, state.zordonHome, state.stateDir, stream, log)
	}
	if err != nil {
		prepareFail(err)
		return
	}
	if err := prepareBuild(prepCtx, svc, sc, name, repoDir, agent, state, stream, log); err != nil {
		prepareFail(err)
		return
	}
	sc.build.Reach("success")

	// Shutdown gate: if failfast / signal / external stop fired during
	// prepare (which can take minutes for cargo install / go build /
	// bundle install), don't burn cycles starting a runtime that will
	// be SIGTERM'd a second later. Previously a service that finished
	// its build right after another's failfast would still spawn the
	// daemon, hit ready, then be killed — wasted compute + noisy logs.
	select {
	case <-sc.stopCh:
		sc.lifecycle.Reach("failed")
		return
	case <-state.shutdownCh:
		sc.lifecycle.Reach("failed")
		return
	default:
	}

	// 3. Wait for runtime.after. Only the process waits: the checkout and
	//    build above are this service's own, so a provision gated on
	//    self.build.success can run before the runtime it unblocks.
	if svc.Runtime != nil && !waitAfter(b, sc, svc.Runtime.After) {
		return
	}
	sc.startedAt = time.Now()

	bringupAndSuperviseStart(prepCtx, b, svc, sc, repoDir, agent)
}

// waitAfter blocks until every ref's barrier fires, recording when each did.
// It returns false when a dep fails or the service or alpha stops first, with
// the service already marked failed.
func waitAfter(b *bringup, sc *serviceCtx, refs []string) bool {
	state, stream, log, failfast := b.state, b.stream, b.log, b.failfast
	name := sc.name
	fail := func() {
		sc.lifecycle.Reach("failed")
		if !sc.build.Reached("success") {
			sc.build.Reach("failure")
		}
	}
	for _, ref := range refs {
		bt, err := state.resolveBarrier(ref)
		if err != nil {
			log.Error("alpha", "service[%s]: unresolvable dep %s: %v", name, ref, err)
			fail()
			stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "dep: " + err.Error()})
			if failfast {
				state.requestShutdown(fmt.Sprintf("failfast: service %s unresolvable dep %s: %v", name, ref, err))
			}
			return false
		}
		select {
		case <-bt.target.Wait():
			at, _ := bt.target.FiredAt()
			sc.deps = append(sc.deps, depSat{ref: ref, at: at})
		case <-bt.fail.Wait():
			fail()
			// Under failfast, the upstream entity that actually failed already
			// emitted EventServiceFail and closed shutdownCh; don't bury the
			// culprit under secondary "(no service output captured)" entries.
			select {
			case <-state.shutdownCh:
				return false
			default:
			}
			depErr := "dep " + ref + " failed"
			if detail := state.depFailureDetail(ref); detail != "" {
				depErr = fmt.Sprintf("dep %s failed: %s", ref, detail)
			}
			log.Error("alpha", "service[%s]: %s", name, depErr)
			stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: depErr})
			return false
		case <-sc.stopCh:
			fail()
			return false
		case <-state.shutdownCh:
			fail()
			return false
		}
	}
	return true
}

// primaryKeyOf returns the cross-service-shareable key for a primary
// (so monorepo services lock on the same string), chosen as NewPrimary
// chooses: a present checkout before the git source it stands in for.
// Empty for services without a workspaceable primary (crate / install).
func primaryKeyOf(svc *alphasfile.Service) string {
	if svc.Package == nil {
		return ""
	}
	switch {
	case svc.Package.Src != "":
		return "src:" + svc.Package.Src
	case svc.Package.Git != "":
		return "git:" + svc.Package.Git
	}
	return ""
}

// bringupAndSuperviseStart is the half of bringupAndSupervise after
// prepare has produced a repoDir — does buildCmd, attachStdio, Start,
// races probe vs self-exit, then supervises the running process until
// external stop or self-exit. Split out so the per-primary lock doesn't
// have to wrap this much code.
func bringupAndSuperviseStart(prepCtx context.Context, b *bringup, svc *alphasfile.Service, sc *serviceCtx, repoDir string, agent bool) {
	state, cfg, stream, log, failfast := b.state, b.cfg, b.stream, b.log, b.failfast
	name := svc.Name()

	// env precedence (low→high): process env → toolchain → global dotenv
	// files (federation parents root-first, then this Alphasfile) → global
	// inline env (parents merged, then this Alphasfile) → this service's
	// dotenv → this service's env block.
	state.mu.RLock()
	globalDotenv := append([]string{}, state.parentDotenv...)
	globalEnv := zenv.EnvironmentVariables(state.parentEnv)
	var sysenv []string
	if state.config != nil {
		globalDotenv = append(globalDotenv, state.config.Dotenv...)
		globalEnv = globalEnv.Join(state.config.Env)
		sysenv = state.config.SysEnv
	}
	state.mu.RUnlock()

	// Resolve toolchain envs FIRST — they're the initial environment
	// (PATH/GOROOT/GEM_PATH/...) the service runs under. Dotenv +
	// service.env / phase env layer over them inside buildCmd. Blocks
	// until the toolchain entity reaches ready (no-op when none).
	tcEnv, err := toolchainEnv(toolchainKey(svc), state, log)
	if err != nil {
		log.Error("alpha", "toolchain %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "toolchain: " + err.Error()})
		sc.lifecycle.Reach("failed")
		return
	}

	cmd, err := buildCmd(svc, repoDir, globalDotenv, globalEnv, agent, sysenv, tcEnv)
	if err == nil {
		cmd.Env = withBaseline(cmd.Env, state.zordonHome)
	}
	if err != nil {
		log.Error("alpha", "build cmd %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: fmt.Sprintf("Ayiyiyiyi! %s", err)})
		sc.lifecycle.Reach("failed")
		return
	}
	// Snapshot the curated service env before tommy wrapping appends TOMMY_PARENT_FD.
	probeEnv := append([]string(nil), cmd.Env...)
	exe := ""
	if svc.Package != nil {
		exe = svc.Package.Exe
	}
	if err := zfs.CheckSpawnCwd(cmd.Dir, exe); err != nil {
		log.Error("alpha", "runtime %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: fmt.Sprintf("Ayiyiyiyi! %s", err)})
		sc.lifecycle.Reach("failed")
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// exec.Command resolved cmd.Path against alpha's os.Environ() PATH
	// when the command was constructed. cmd.Env's PATH now reflects the
	// toolchain pin (mise's GOROOT/bin) which may differ from system —
	// re-resolve so a bare `go` / `cargo` etc. invocation lands on the
	// pinned binary, not whatever alpha's PATH had.
	if err := relookupPath(cmd); err != nil {
		log.Error("alpha", "relookup %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "relookup: " + err.Error()})
		sc.lifecycle.Reach("failed")
		return
	}

	// Interpose tommy in front of the resolved service binary. tommy
	// execs the real binary and, if alpha dies without a chance to
	// clean up (SIGKILL / OOM), reaps it so it never orphans. tommy
	// shares the alpha-assigned process group with the service (it does
	// NOT make a new one), so the registry row, killGroup, and status
	// pid below all stay correct against cmd.Process.Pid exactly as
	// before — tommy is transparent to alpha's supervision. When tommy
	// is unavailable we already logged at startup; run unwrapped (the
	// pre-tommy behavior) rather than fail bringup.
	if state.tommyBin != "" {
		pr, pw, perr := parentwatch.Pipe()
		if perr != nil {
			log.Error("alpha", "tommy pipe %s: %v", name, perr)
			stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "tommy pipe: " + perr.Error()})
			sc.lifecycle.Reach("failed")
			return
		}
		wrapped := exec.Command(state.tommyBin, append([]string{
			"--shutdown-grace", cfg.shutdownGrace.String(),
			"--", cmd.Path,
		}, cmd.Args[1:]...)...)
		wrapped.Dir = cmd.Dir
		// tommy is env-transparent: it inherits this env and passes it
		// to the service verbatim. parentwatch.Attach sets up
		// ExtraFiles + TOMMY_PARENT_FD env in lock-step.
		wrapped.Env = append([]string(nil), cmd.Env...)
		parentwatch.Attach(wrapped, pr, "TOMMY_PARENT_FD")
		wrapped.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		sc.parentW = pw
		cmd = wrapped
		// alpha keeps only the write end (pw, on sc) open; tommy dups
		// its own read end at Start, so drop ours at function exit.
		defer pr.Close()
	}

	filt, err := logfilter.Compile(svc.Runtime.Log.Filter)
	if err != nil {
		log.Error("alpha", "log filter %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "log filter: " + err.Error()})
		sc.lifecycle.Reach("failed")
		return
	}

	stdout, stderr, ttyCleanup, err := attachStdio(cmd, *svc.Runtime.Log.TTY)
	if err != nil {
		closeParentW(sc)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: fmt.Sprintf("Ayiyiyiyi! %s", err)})
		sc.lifecycle.Reach("failed")
		return
	}
	sc.releasePortHolders(log)
	if err := cmd.Start(); err != nil {
		ttyCleanup()
		closeParentW(sc)
		log.Error("alpha", "start %s: %v", name, err)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: fmt.Sprintf("Ayiyiyiyi! %s", err)})
		sc.lifecycle.Reach("failed")
		return
	}
	ttyCleanup()
	sc.cmd = cmd
	state.setServicePID(name, cmd.Process.Pid)
	state.setReadiness(name, protocol.ReadinessProbing)
	sc.lifecycle.Reach("running")
	log.Info("alpha", "started %s pid=%d argv=%v", name, cmd.Process.Pid, cmd.Args)

	// Record the spawn in the host-wide registry so a future alpha
	// boot for this same fs_hash can reap us if we die uncleanly.
	// Best-effort: a registry write error doesn't fail the service —
	// it just means orphan cleanup won't catch THIS service later.
	registered := false
	if state.zordonHome != "" && state.fsHash != "" {
		port := 0
		if p := readinessOf(svc); p != nil && p.HTTP != nil {
			port = p.HTTP.Port
		}
		err := registry.Register(state.keychain, state.zordonHome, registry.Entry{
			Port:    port,
			FsHash:  state.fsHash,
			Service: name,
			PGID:    cmd.Process.Pid, // Setpgid=true ⇒ pid == pgid
		})
		if err != nil {
			log.Error("alpha", "registry register %s: %v", name, err)
		} else {
			registered = true
		}
	}
	// Drop the registry row + tommy pipe on EVERY return path below —
	// clean stop, external stop, self-exit, readiness fail, AND
	// exit-before-ready. The earlier shape only deferred this inside
	// the post-ready branch, so a service that died during bringup
	// leaked its registry row until the next alpha boot's reaper —
	// which is exactly what TestLifecycle_failureSummaryShowsCulprit
	// catches via AssertNoLeftovers.
	defer func() {
		if registered {
			if err := registry.Remove(state.keychain, state.zordonHome, state.fsHash, name); err != nil {
				log.Error("alpha", "registry remove %s: %v", name, err)
			}
		}
		// Release the tommy parent-death pipe. By this point the
		// service has exited and tommy with it, so this is just fd
		// hygiene across restarts — not the death signal.
		closeParentW(sc)
	}()

	go streamLines(name, "stdout", stdout, stream, log, filt)
	go streamLines(name, "stderr", stderr, stream, log, filt)

	// Own cmd.Wait here. No separate supervise goroutine — bringup AND
	// runtime supervision live on the same stack.
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	probeCtx, cancelProbe := context.WithCancel(prepCtx)
	defer cancelProbe()
	readyCh := make(chan error, 1)
	go func() { readyCh <- waitReady(probeCtx, svc, probeEnv, cfg.stabilization, log) }()

	// Race probe vs self-exit.
	select {
	case err := <-readyCh:
		if err != nil {
			if prepCtx.Err() == nil {
				state.setReadiness(name, protocol.ReadinessFailed)
				stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: "readiness: " + err.Error()})
			}
			log.Info("alpha", "SIGTERM %s pgid=%d (reason: readiness probe failed: %v)", name, cmd.Process.Pid, err)
			_ = killGroup(cmd.Process.Pid, syscall.SIGTERM)
			select {
			case sc.exitErr = <-waitErr:
			case <-time.After(cfg.shutdownGrace):
				_ = killGroup(cmd.Process.Pid, syscall.SIGKILL)
				sc.exitErr = <-waitErr
			}
			sc.lifecycle.Reach("failed")
			if failfast && prepCtx.Err() == nil {
				state.requestShutdown(fmt.Sprintf("failfast: service %s readiness probe failed: %v", name, err))
			}
			return
		}
		sc.lifecycle.Reach("ready")
		state.setReadiness(name, protocol.ReadinessReady)
		stream.Send(&protocol.Event{Kind: protocol.EventServiceReady, Service: name})
	case sc.exitErr = <-waitErr:
		cancelProbe()
		if sc.exitErr != nil {
			log.Error("alpha", "%s exited before ready: %v", name, sc.exitErr)
		}
		state.setReadiness(name, protocol.ReadinessFailed)
		msg := "exited before ready"
		if sc.exitErr != nil {
			msg = sc.exitErr.Error()
		}
		stream.Send(&protocol.Event{Kind: protocol.EventServiceFail, Service: name, Error: msg})
		sc.lifecycle.Reach("failed")
		if failfast {
			state.requestShutdown(fmt.Sprintf("failfast: service %s exited before ready: %s", name, msg))
		}
		return
	}

	// Post-ready: wait for self-exit or external stop. stopReason
	// captures WHICH external stop fired so the SIGTERM log line
	// below can tell the operator "alpha killed this because X" —
	// e.g. "control socket: shutdown op received" vs "failfast: db
	// exited before ready" vs "reconfigure: replaced by new manifest".
	// Reading the reason after the channel close is safe: the writer
	// sets it inside sync.Once.Do BEFORE close, so channel-close
	// release semantics make the value visible to the reader.
	var (
		selfExit   bool
		stopReason string
	)
	select {
	case sc.exitErr = <-waitErr:
		selfExit = true
	case <-sc.stopCh:
		stopReason = sc.stopReason
	case <-state.shutdownCh:
		stopReason = state.shutdownReason
	}
	if selfExit {
		if sc.exitErr != nil {
			log.Error("alpha", "%s exited: %v", name, sc.exitErr)
		} else {
			log.Info("alpha", "%s exited cleanly", name)
		}
		sc.lifecycle.Reach("stopped")
		if failfast {
			reason := fmt.Sprintf("failfast: service %s exited after ready", name)
			if sc.exitErr != nil {
				reason = fmt.Sprintf("%s: %v", reason, sc.exitErr)
			}
			log.Info("alpha", "%s, requesting alpha shutdown", reason)
			state.requestShutdown(reason)
		}
		return
	}
	// External stop. The reason was captured from whichever channel
	// fired (sc.stopCh ⇒ this service was singled out, state.shutdownCh
	// ⇒ alpha-wide shutdown). Surface it in the SIGTERM line so a
	// `tail -f alpha.log` immediately shows the cause instead of just
	// "SIGTERM api pgid=N" with no context — the question users asked
	// most often when debugging unexpected shutdowns.
	log.Info("alpha", "SIGTERM %s pgid=%d (reason: %s)", name, cmd.Process.Pid, stopReason)
	_ = killGroup(cmd.Process.Pid, syscall.SIGTERM)
	select {
	case sc.exitErr = <-waitErr:
		log.Info("alpha", "%s exited after SIGTERM", name)
	case <-time.After(cfg.shutdownGrace):
		log.Info("alpha", "SIGKILL %s pgid=%d (grace expired)", name, cmd.Process.Pid)
		_ = killGroup(cmd.Process.Pid, syscall.SIGKILL)
		sc.exitErr = <-waitErr
	}
	sc.lifecycle.Reach("stopped")
}

// waitReady runs the readiness probe (or stabilization timer if none) and
// returns nil on ready, or an error describing why probing failed.
// Composable: callers run this in a goroutine and select its result
// channel against other lifecycle signals.
func waitReady(ctx context.Context, svc *alphasfile.Service, baseEnv []string, stabilization time.Duration, log *zlog.Logger) error {
	p := readinessOf(svc)
	if p == nil {
		select {
		case <-time.After(stabilization):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	log.Info("alpha", "probing %s readiness", svc.Name())
	return p.Wait(ctx, probe.Options{BaseEnv: baseEnv}, func(ok bool, reason string) {
		if ok {
			log.Info("alpha", "probe ok %s (%s)", svc.Name(), reason)
		} else {
			log.Info("alpha", "probe miss %s (%s)", svc.Name(), reason)
		}
	})
}

func readinessOf(svc *alphasfile.Service) *probe.Probe {
	if svc == nil || svc.Runtime == nil {
		return nil
	}
	return svc.Runtime.Readiness
}

// attachStdio wires up stdout/stderr for a child process. With useTTY=false
// both are anonymous pipes (the default). With useTTY=true stdout is given
// a PTY slave so the child sees isatty(1)==true and picks line-buffering
// itself; stderr stays as a pipe so the stream-attribution survives.
//
// cleanup must be called after cmd.Start() to drop the parent's copy of the
// slave end. Safe to call even when no PTY was allocated (no-op).
func attachStdio(cmd *exec.Cmd, useTTY bool) (stdout, stderr io.ReadCloser, cleanup func(), err error) {
	cleanup = func() {}
	stderr, err = cmd.StderrPipe()
	if err != nil {
		return nil, nil, cleanup, err
	}
	if !useTTY {
		stdout, err = cmd.StdoutPipe()
		if err != nil {
			return nil, nil, cleanup, err
		}
		return stdout, stderr, cleanup, nil
	}
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, nil, cleanup, fmt.Errorf("pty open: %w", err)
	}
	cmd.Stdout = tty
	// stderr remains the pipe from StderrPipe above.
	cleanup = func() { _ = tty.Close() }
	return ptmx, stderr, cleanup, nil
}

func streamLines(name, kind string, r io.Reader, stream *safeEncoder, log *zlog.Logger, filt *logfilter.Filter) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 1024*1024)
	for s.Scan() {
		// PTYs default to ONLCR (LF→CRLF on output); strip the trailing CR
		// rather than fiddle with termios so the same path handles pipes
		// (no CR) and PTYs uniformly.
		raw := bytes.TrimRight(s.Bytes(), "\r")
		// Drop a filtered line before either sink — the log file AND the
		// wire — so at extreme volume a dropped line costs one predicate on
		// the raw bytes and nothing else (no string, no marshal, no write).
		if filt.Drop(raw, kind, name) {
			continue
		}
		line := string(raw)
		log.Service(name, kind, line)
		// Skip the event allocation entirely when zordon has detached:
		// the marshal would be thrown away, and per-line allocations
		// dominate GC pressure for talkative services.
		if !stream.IsClosed() {
			stream.Send(&protocol.Event{
				Kind:    protocol.EventLog,
				Service: name,
				Stream:  kind,
				Line:    line,
			})
		}
	}
}

// serviceEnv composes a child process env in the precedence documented
// at the top of this file (lowest → highest):
//
//	FromHost(allow) → toolchain → global dotenv files → global env →
//	    service dotenv files → service env
//
// The split between the global pair (file-level dotenv + inline env,
// applied to every service) and the service pair keeps the rule "a
// service's own config always wins over a global default" while still
// letting an inline value beat a file at each tier.
//
// Thin wrapper over zenv.EnvironmentVariables.Join / .JoinFile so the
// spawn sites don't have to spell out the chain by hand.
func serviceEnv(allow []string, toolchain map[string]string, globalDotenv []string, globalEnv map[string]string, svcDotenv []string, env map[string]string) []string {
	return zenv.FromHost(allow).
		Join(toolchain).
		JoinFile(globalDotenv...).
		Join(globalEnv).
		JoinFile(svcDotenv...).
		Join(env).
		Slice()
}

// withBaseline adds baselineVars to a composed env for the keys it lacks.
func withBaseline(env []string, zordonHome string) []string {
	have := make(map[string]bool, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		have[k] = true
	}
	extra := baselineVars(func(k string) bool { return have[k] }, zordonHome)
	for _, k := range sortedMapKeys(extra) {
		env = append(env, k+"="+extra[k])
	}
	return env
}

// baselineVars is what zordon supplies when the stack passes nothing from
// the host, so a package builds without any sysenv: without HOME, the Go
// caches under the zordon home instead of the ones Go would derive from
// HOME. Whatever the env already has wins. PATH stays unset: with none, a
// bare `go` still resolves against alpha's own PATH (see relookupPath).
func baselineVars(has func(string) bool, zordonHome string) map[string]string {
	out := map[string]string{}
	if has("HOME") || zordonHome == "" {
		return out
	}
	for k, v := range map[string]string{
		"GOPATH":     filepath.Join(zordonHome, "go"),
		"GOMODCACHE": filepath.Join(zordonHome, "go", "pkg", "mod"),
		"GOCACHE":    filepath.Join(zordonHome, "go", "cache"),
	} {
		if !has(k) {
			out[k] = v
		}
	}
	return out
}

func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// phaseEnv is the explicit env map for one phase: the service-wide
// `env {}` base, then the phase overlay (build/runtime), then the
// `agent {}` overlay when alpha runs in --agent mode (each later layer
// overrides earlier keys).
func phaseEnv(svc *alphasfile.Service, phase zenv.EnvironmentVariables, agent bool) zenv.EnvironmentVariables {
	if svc.Runtime == nil {
		return nil
	}
	var ag zenv.EnvironmentVariables
	if agent {
		ag = svc.Runtime.AgentEnv
	}
	return svc.Runtime.Env.Join(phase, ag)
}

func debuggerWrap(svc *alphasfile.Service, argv []string) []string {
	d := svc.Debugger
	if d == nil || !d.Enabled || !d.WrapRuntime {
		return argv
	}
	wrap := []string{
		"dlv", "exec",
		"--headless",
		fmt.Sprintf("--listen=127.0.0.1:%d", d.Port),
		"--api-version=2",
		"--accept-multiclient",
	}
	if !d.WaitForClient {
		wrap = append(wrap, "--continue")
	}
	if d.Log {
		wrap = append(wrap, "--log")
	}
	wrap = append(wrap, "--")
	return append(wrap, argv...)
}

func buildCmd(svc *alphasfile.Service, checkout string, globalDotenv []string, globalEnv map[string]string, agent bool, sysenv []string, toolchain map[string]string) (*exec.Cmd, error) {
	name := svc.Name()
	if name == "" {
		return nil, errors.New("service has no name")
	}
	binDir := ""
	if svc.Runtime != nil {
		binDir = svc.Runtime.BinDir
	}
	var cmd *exec.Cmd
	switch {
	case svc.Runtime != nil && len(svc.Runtime.Command) > 0:
		// Explicit argv (subcommand-driven binaries / built artifacts).
		// With an explicit cmd there is no auto-append — argument groups
		// are placed inline via tpl::render::flags at eval time, so the
		// command is already complete.
		argv := append([]string{}, svc.Runtime.Command...)
		cmd = exec.Command(argv[0], argv[1:]...)
	case svc.Toolchain == alphasfile.ToolchainNode:
		// Node has no single-binary build artifact; with no explicit
		// runtime cmd, inference reads package.json (scripts.start →
		// main → bin) so the common case "just run my package.json"
		// needs zero config.
		root := serviceCwd(svc)
		if root == "" {
			root = checkout
		}
		argv, err := inferNodeRunCmd(root)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", name, err)
		}
		cmd = exec.Command(argv[0], append(argv[1:], svc.Flags()...)...)
	case svc.Toolchain == alphasfile.ToolchainJava:
		// Java has no single-binary artifact (a jar isn't directly
		// executable via <binDir>/<name>); with no explicit runtime cmd,
		// inference finds the built jar and runs `java -jar <jar>`. Must
		// sit before the binDir branch since a Java service is Buildable().
		root := serviceCwd(svc)
		if root == "" {
			root = checkout
		}
		argv, err := inferJavaRunCmd(root)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", name, err)
		}
		cmd = exec.Command(argv[0], append(argv[1:], svc.Flags()...)...)
	case binDir != "" && svc.Buildable():
		// Every service is built by zordon (git/src checkout or crate
		// cargo-install) into the out-of-tree bin dir; run it from there.
		// cwd = source checkout (when there is one) so relative config
		// paths resolve.
		argv := debuggerWrap(svc, append([]string{filepath.Join(binDir, artifactName(svc))}, svc.Flags()...))
		cmd = exec.Command(argv[0], argv[1:]...)
	default:
		argv := debuggerWrap(svc, append([]string{artifactName(svc)}, svc.Flags()...))
		cmd = exec.Command(argv[0], argv[1:]...)
	}
	if checkout != "" {
		// Exe-anchored runtime cwd for every toolchain: `<checkout>/<exe>`,
		// matching the build cwd. Without this, a monorepo Go/Rust service
		// would start with cwd at the repo root mirror and relative file
		// refs (`./config.yml`) would resolve differently in main vs named
		// workspace — a footgun the unification closes.
		cmd.Dir = serviceCwd(svc)
		if cmd.Dir == "" {
			cmd.Dir = checkout
		}
	}
	var runEnv map[string]string
	var svcDotenv []string
	if svc.Runtime != nil {
		runEnv = phaseEnv(svc, svc.Runtime.RunEnv, agent)
		svcDotenv = svc.Runtime.Dotenv
	}
	// ALWAYS set cmd.Env (even when no dotenv / no overlay): with cmd.Env
	// nil, exec inherits the full alpha process env — defeating the
	// closed-world whitelist. serviceEnv with empty sysenv returns no
	// host vars, which is the desired strictest default.
	cmd.Env = serviceEnv(sysenv, toolchain, globalDotenv, globalEnv, svcDotenv, runEnv)
	return cmd, nil
}

// defaultBuild is the per-toolchain build run inside a fresh checkout when
// the service doesn't set `build = "..."`. For Go it honors `package`
// (the main package within the repo, default ".") so a repo whose main
// lives in cmd/foo needs no explicit build string. Output goes to the
// out-of-tree bin dir so a `dir` primary's worktree stays clean.
//
// dest is the checkout directory; nodejs reads package.json + lockfiles
// from there to pick the right package-manager invocation. Other
// toolchains ignore it.
func defaultBuild(svc *alphasfile.Service, name, binDir, dest string) string {
	out := filepath.Join(binDir, name)
	// binDir = <stateDir>/bin, or <stateDir>/bin/<module> for a module
	// service. cargo install writes to <root>/bin, so a module gets its own
	// cargo root and the installed binaries are copied into binDir.
	stateDir := filepath.Dir(binDir)
	root := stateDir
	syncCargoBins := ""
	if svc.Module != alphasfile.DefaultModule {
		stateDir = filepath.Dir(stateDir)
		root = filepath.Join(stateDir, "cargo", svc.Module)
		syncCargoBins = fmt.Sprintf(" && cp -f -- %s/* %s/", shellQuote(filepath.Join(root, "bin")), shellQuote(binDir))
	}
	projectRoot := (&invocation.InvocationState{StateDir: stateDir}).ProjectRoot()
	rustCache := filepath.Join(projectRoot, ".zordon", "cache", "rust", "target")

	// Use-only: install the dependency's binary into fs::bin, no checkout.
	if svc.UseOnly() {
		switch svc.Toolchain {
		case alphasfile.ToolchainGo:
			// go install drops the binary (named after the package's last
			// path element) into GOBIN — point that at fs::bin.
			return fmt.Sprintf("GOBIN=%s go install -- %s", shellQuote(binDir), shellQuote(svc.Package.Install))
		case alphasfile.ToolchainRust:
			opts := ""
			if len(svc.Package.Features) > 0 {
				opts += fmt.Sprintf(" --features %s", shellQuote(strings.Join(svc.Package.Features, ",")))
			}
			if v := strings.TrimSpace(svc.Package.Version); v != "" {
				opts += fmt.Sprintf(" --version %s", shellQuote(v))
			}
			if u := strings.TrimSpace(svc.Package.Git); u != "" {
				opts += fmt.Sprintf(" --git %s", shellQuote(u))
				switch {
				case svc.Package.Branch != "":
					opts += fmt.Sprintf(" --branch %s", shellQuote(svc.Package.Branch))
				case svc.Package.Tag != "":
					opts += fmt.Sprintf(" --tag %s", shellQuote(svc.Package.Tag))
				case svc.Package.Rev != "":
					opts += fmt.Sprintf(" --rev %s", shellQuote(svc.Package.Rev))
				}
			}
			if i := strings.TrimSpace(svc.Package.Index); i != "" {
				opts += fmt.Sprintf(" --index %s", shellQuote(i))
			}
			if reg := strings.TrimSpace(svc.Package.Registry); reg != "" {
				opts += fmt.Sprintf(" --registry %s", shellQuote(reg))
			}
			if b := strings.TrimSpace(svc.Package.Bin); b != "" {
				opts += fmt.Sprintf(" --bin %s", shellQuote(b))
			}
			// crates are immutable ⇒ no --force (reuse if already installed).
			return fmt.Sprintf("CARGO_TARGET_DIR=%s cargo install --root %s%s --locked -- %s%s",
				shellQuote(rustCache), shellQuote(root), opts, shellQuote(svc.Package.Install), syncCargoBins)
		}
		return ""
	}

	// Build cwd is `<dest>/<exe>` for every toolchain (see serviceCwd /
	// prepareBuild). The defaultBuild snippet runs from there, so it
	// references the module root as ".": Go's main package, Rust's
	// crate, Node's package.json all sit at the exe-anchor by
	// convention.
	switch svc.Toolchain {
	case alphasfile.ToolchainGo:
		// dlv breakpoints land on wrong lines (or "could not find file" for
		// inlined frames) without -N -l. Quoted because the build runs
		// through /bin/sh -c and the value has an embedded space.
		gcflags := ""
		if svc.Debugger != nil && svc.Debugger.Enabled {
			gcflags = `-gcflags='all=-N -l' `
		}
		return fmt.Sprintf("go build %s-o %s .", gcflags, shellQuote(out))
	case alphasfile.ToolchainRust:
		// Workspace rust: `cargo install --path .` from the exe-anchor into
		// <stateDir>/bin (== binDir). Stable CARGO_TARGET_DIR keeps
		// compilation incremental across runs; --force so code edits land.
		opts := ""
		if svc.Package != nil && len(svc.Package.Features) > 0 {
			opts += fmt.Sprintf(" --features %s", shellQuote(strings.Join(svc.Package.Features, ",")))
		}
		if svc.Package != nil && strings.TrimSpace(svc.Package.Bin) != "" {
			opts += fmt.Sprintf(" --bin %s", shellQuote(svc.Package.Bin))
		}
		return fmt.Sprintf("CARGO_TARGET_DIR=%s cargo install --path . --root %s%s --locked --force%s",
			shellQuote(rustCache), shellQuote(root), opts, syncCargoBins)
	case alphasfile.ToolchainRuby:
		// `--path` was removed in Bundler 2.x — write the path into the
		// per-checkout .bundle/config first (so `bundle exec` at runtime
		// finds the gems too) and then install.
		return "bundle config set --local path vendor/bundle && bundle install"
	case alphasfile.ToolchainNode:
		// PM detection reads cwd (the exe-anchor). All four PMs install
		// into ./node_modules there; we never copy the artifact out
		// (Node has no single binary).
		root := serviceCwd(svc)
		pm := detectNodePM(root)
		return nodeInstallCmd(pm, root)
	case alphasfile.ToolchainJava:
		// Wrapper-first Maven/Gradle build from the exe-anchor; the jar it
		// produces is picked up by inferJavaRunCmd at run time.
		return javaBuildCmd(serviceCwd(svc))
	}
	return ""
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// serviceCwd reads the canonical "where this service works from".
// Single source of truth lives in zfs.ServiceCwd; eval bakes the
// exe-anchored path into Runtime.Dir at compile time, so here we
// just read it back. Kept as a one-line helper so any new alpha-side
// consumer (build, runtime, provision, future probe sandboxing, ...)
// goes through the same accessor and a regression that tries to
// re-derive `<checkout>/<exe>` locally stands out.
func serviceCwd(svc *alphasfile.Service) string {
	if svc == nil || svc.Runtime == nil {
		return ""
	}
	return svc.Runtime.Dir
}

// nodePM is the result of PM detection — both the binary to invoke and
// whether a lockfile exists (which decides between `install` and the
// reproducible-mode flag).
type nodePM struct {
	bin         string // npm | pnpm | yarn | bun
	hasLockfile bool
}

// detectNodePM picks the package manager for a Node project root, in
// the order: bun.lock(b) → pnpm-lock.yaml → yarn.lock → package-lock.json
// → package.json#packageManager → npm fallback. The lockfile signal also
// flips the build into reproducible mode (`npm ci`, `--frozen-lockfile`).
func detectNodePM(root string) nodePM {
	if exists(filepath.Join(root, "bun.lockb")) || exists(filepath.Join(root, "bun.lock")) {
		return nodePM{bin: "bun", hasLockfile: true}
	}
	if exists(filepath.Join(root, "pnpm-lock.yaml")) {
		return nodePM{bin: "pnpm", hasLockfile: true}
	}
	if exists(filepath.Join(root, "yarn.lock")) {
		return nodePM{bin: "yarn", hasLockfile: true}
	}
	if exists(filepath.Join(root, "package-lock.json")) {
		return nodePM{bin: "npm", hasLockfile: true}
	}
	if pm := readPackageManagerField(filepath.Join(root, "package.json")); pm != "" {
		return nodePM{bin: pm}
	}
	return nodePM{bin: "npm"}
}

// readPackageManagerField parses package.json#packageManager (the
// Corepack-style pin, e.g. "pnpm@9.12.0+sha512:..."). Returns just the
// PM name (everything before '@'); the version part is handled by
// Corepack at runtime via the shim, not by zordon.
func readPackageManagerField(packageJSON string) string {
	b, err := zfs.Read(packageJSON)
	if err != nil {
		return ""
	}
	var pj struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		return ""
	}
	pm := strings.TrimSpace(pj.PackageManager)
	if at := strings.IndexByte(pm, '@'); at > 0 {
		pm = pm[:at]
	}
	switch pm {
	case "npm", "pnpm", "yarn", "bun":
		return pm
	}
	return ""
}

// nodeInstallCmd builds the install shell line for the resolved PM.
// Reproducible mode (--frozen-lockfile / npm ci) when a lockfile is
// present — the common case for any committed project; first-time
// scaffold without a lockfile gets a plain install that creates one.
func nodeInstallCmd(pm nodePM, root string) string {
	cd := ""
	if root != "" {
		cd = fmt.Sprintf("cd -- %s && ", shellQuote(root))
	}
	switch pm.bin {
	case "npm":
		if pm.hasLockfile {
			return cd + "npm ci"
		}
		return cd + "npm install"
	case "pnpm":
		if pm.hasLockfile {
			return cd + "pnpm install --frozen-lockfile"
		}
		return cd + "pnpm install"
	case "yarn":
		// `--immutable` is yarn 2+; `--frozen-lockfile` is v1. yarn
		// accepts the wrong flag with a warning rather than a failure
		// on the version that doesn't own it, so pass both via shell
		// fallback: try immutable first (modern projects), then v1.
		if pm.hasLockfile {
			return cd + "yarn install --immutable 2>/dev/null || yarn install --frozen-lockfile"
		}
		return cd + "yarn install"
	case "bun":
		if pm.hasLockfile {
			return cd + "bun install --frozen-lockfile"
		}
		return cd + "bun install"
	}
	return cd + "npm install"
}

func exists(path string) bool {
	_, err := zfs.Stat(path)
	return err == nil
}

// inferNodeRunCmd builds the runtime argv for a Node service that has
// no `runtime { cmd = [...] }`. Precedence — first hit wins:
//
//  1. package.json#scripts.start  →  <pm> start  (PM auto-detected)
//  2. package.json#main           →  node <main>
//  3. package.json#bin (string or single-entry map)  →  node <bin>
//
// Anything else is a hard error — we'd rather make the user write an
// explicit cmd than guess wrongly (e.g. picking `index.js` because it
// happens to exist).
func inferNodeRunCmd(root string) ([]string, error) {
	b, err := zfs.Read(filepath.Join(root, "package.json"))
	if err != nil {
		return nil, fmt.Errorf("read package.json (%s): %w — declare runtime { cmd = [...] }", root, err)
	}
	var pj struct {
		Scripts map[string]string `json:"scripts"`
		Main    string            `json:"main"`
		Bin     json.RawMessage   `json:"bin"`
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		return nil, fmt.Errorf("parse package.json: %w", err)
	}
	if start := strings.TrimSpace(pj.Scripts["start"]); start != "" {
		pm := detectNodePM(root).bin
		return []string{pm, "start"}, nil
	}
	if m := strings.TrimSpace(pj.Main); m != "" {
		return []string{"node", m}, nil
	}
	if len(pj.Bin) > 0 {
		// `bin` may be a string ("./cli.js") or an object ({"foo": "./cli.js"}).
		var s string
		if err := json.Unmarshal(pj.Bin, &s); err == nil && strings.TrimSpace(s) != "" {
			return []string{"node", s}, nil
		}
		var m map[string]string
		if err := json.Unmarshal(pj.Bin, &m); err == nil && len(m) == 1 {
			for _, v := range m {
				return []string{"node", v}, nil
			}
		}
	}
	return nil, fmt.Errorf("package.json has no scripts.start, main, or single-entry bin — declare runtime { cmd = [...] }")
}

// javaBuildCmd is the default build for a Java service: wrapper-first,
// so the committed Maven/Gradle wrapper self-provisions the exact
// build-tool version the project pins (JDK still comes from mise). root
// is the exe-anchor where pom.xml / build.gradle lives. Returns a shell
// snippet run via /bin/sh -c (cwd = root). When a build file is present
// but its wrapper isn't, it returns a snippet that fails loudly rather
// than "" (which prepareBuild reads as "nothing to build").
func javaBuildCmd(root string) string {
	switch {
	case exists(filepath.Join(root, "pom.xml")):
		if exists(filepath.Join(root, "mvnw")) {
			return "./mvnw -q -B -DskipTests package"
		}
		return javaNoWrapper("Maven", "mvnw", "mvn -N wrapper:wrapper")
	case exists(filepath.Join(root, "build.gradle")) || exists(filepath.Join(root, "build.gradle.kts")):
		if exists(filepath.Join(root, "gradlew")) {
			// --no-daemon so no Gradle daemon lingers outside the
			// supervisor's process group; -x test skips the test task.
			return "./gradlew --console=plain --no-daemon -x test build"
		}
		return javaNoWrapper("Gradle", "gradlew", "gradle wrapper")
	}
	return "echo 'zordon: java service has no pom.xml or build.gradle at the exe-anchor; declare build { cmd = [...] }' >&2; exit 1"
}

func javaNoWrapper(tool, wrapper, gen string) string {
	return fmt.Sprintf("echo 'zordon: %s project has no ./%s wrapper; generate one (%s) or declare build { cmd = [...] }' >&2; exit 1",
		tool, wrapper, gen)
}

// inferJavaRunCmd builds the runtime argv for a Java service with no
// `runtime { cmd = [...] }`: it locates the single runnable jar the
// build produced and runs `java -jar <jar>`. Maven writes to target/,
// Gradle to build/libs/. Spring Boot leaves a non-runnable sibling next
// to the fat jar (`*.jar.original` for Maven, `*-plain.jar` for Gradle),
// plus the usual `-sources`/`-javadoc` artifacts — all excluded so the
// match is unambiguous. Zero or many candidates is a hard error telling
// the user to declare runtime { cmd }.
func inferJavaRunCmd(root string) ([]string, error) {
	var dir string
	switch {
	case exists(filepath.Join(root, "pom.xml")):
		dir = filepath.Join(root, "target")
	case exists(filepath.Join(root, "build.gradle")) || exists(filepath.Join(root, "build.gradle.kts")):
		dir = filepath.Join(root, "build", "libs")
	default:
		return nil, fmt.Errorf("no pom.xml or build.gradle at %s — declare runtime { cmd = [...] }", root)
	}
	entries, err := zfs.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read build output %s: %w — declare runtime { cmd = [...] }", dir, err)
	}
	var jars []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".jar") {
			continue
		}
		if strings.HasSuffix(n, "-sources.jar") || strings.HasSuffix(n, "-javadoc.jar") || strings.HasSuffix(n, "-plain.jar") {
			continue
		}
		jars = append(jars, n)
	}
	switch len(jars) {
	case 1:
		return []string{"java", "-jar", filepath.Join(dir, jars[0])}, nil
	case 0:
		return nil, fmt.Errorf("no runnable jar in %s — declare runtime { cmd = [...] }", dir)
	default:
		// zfs.ReadDir (os.ReadDir) returns entries sorted by name.
		return nil, fmt.Errorf("multiple jars in %s (%s) — declare runtime { cmd = [...] }", dir, strings.Join(jars, ", "))
	}
}

// prepareWorkspace materializes the per-invocation checkout (or just
// resolves the live src dir for InPlace / returns "" for use-only) and
// returns the dir the subsequent build step should run in. Split out
// from the build step so the per-primary lock — which exists to keep
// concurrent `git clone --bare` / `git worktree add` on the same
// primary serial — only covers the git operations. Builds in distinct
// dest dirs are independent and run in parallel even when their
// services share a primary (a monorepo).
//
// Returns the checkout dir (empty for use-only services). Workspaceable
// = has a git or dir primary; crate/prebuilt services return "" here
// and let the subsequent build step (`cargo install <crate>` /
// `go install ...`) materialize the binary into bin dir.
func prepareWorkspace(ctx context.Context, svc *alphasfile.Service, name, wsName, zordonHome, stateDir string, stream *safeEncoder, log *zlog.Logger) (string, error) {
	if svc.Package == nil || !svc.Buildable() {
		return "", nil
	}
	runner := newPrepareRunner(name, stream, log)

	switch {
	case svc.Package.InPlace:
		// src-only in the "main" workspace: use the live src tree as-is —
		// no git worktree add, no HEAD reset. Uncommitted edits just work.
		dest := ""
		if svc.Runtime != nil {
			dest = svc.Runtime.Dir
		}
		if dest == "" {
			return "", fmt.Errorf("in-place service %q has no resolved src dir", name)
		}
		log.Info("alpha", "prepare %s: in place %s (no worktree)", name, dest)
		return dest, nil
	case svc.Workspaceable():
		dest := ""
		if svc.Runtime != nil {
			dest = svc.Runtime.Dir
		}
		if dest == "" {
			return "", fmt.Errorf("workspaceable service %q has no resolved checkout dir", name)
		}
		// The git worktree checks out at the checkout ROOT (= fs::src).
		// `dest` (= fs::exe / self.dir) is the <root>/<exe> build+run cwd,
		// a subdir of the root when exe != ".". Adding the worktree at
		// `dest` would target the wrong path and collide with
		// `zordon workspace create` (which registers the root) the moment
		// exe != "." — see TestWorkspace_Go_exeOffset.
		checkout := dest
		if svc.Runtime != nil && svc.Runtime.Checkout != "" {
			checkout = svc.Runtime.Checkout
		}
		var err error
		checkout, dest, err = verifyCheckoutPaths(stateDir, checkout, dest)
		if err != nil {
			return "", err
		}
		var repo zgit.Repo
		if svc.Package.Src == "" && svc.Package.Git != "" {
			repo, err = zgit.ParseRepo(svc.Package.Git)
			if err != nil {
				return "", err
			}
		}
		primaryRef, err := zgit.ParseOptionalRef(svc.Ref())
		if err != nil {
			return "", err
		}
		var sparse zgit.Sparse
		if svc.Package.Workspace != nil {
			sparse, err = zgit.ParseSparse(svc.Package.Workspace.Sparse)
			if err != nil {
				return "", err
			}
		}
		p, err := source.NewPrimary(zordonHome, repo, svc.Package.Src, primaryRef, sparse)
		if err != nil {
			return "", err
		}
		// A service that was NOT picked at `workspace create` is third-party
		// code: clone it directly at its ref, DETACHED — no shared bare, no
		// branch, no worktree registration (issue #73). Only a picked
		// (editable) service earns a real worktree on zordon/<ws>/<svc>.
		// A source that follows a branch is cloned at the commit zordon.lock
		// holds for it, so its code moves only when the lock does.
		if svc.Package.SrcMissing != "" {
			log.Info("alpha", "prepare %s: src %s is missing; %s stands in", name, svc.Package.SrcMissing, svc.Package.Git)
		}
		if !svc.Package.Editable {
			cloneRef, err := zgit.ParseOptionalRef(cmp.Or(svc.Package.Locked, svc.Ref()))
			if err != nil {
				return "", err
			}
			log.Info("alpha", "prepare %s: clone -> %s @ %s (third-party, no worktree)", name, checkout, cloneRef.String())
			if err := p.Clone(ctx, checkout, cloneRef, runner); err != nil {
				return "", fmt.Errorf("git clone: %w", err)
			}
			// Re-check after materialization so a symlink committed inside the
			// repository (e.g. exe offset pointing outside checkout) cannot
			// escape on the first checkout.
			_, dest, err = verifyCheckoutPaths(stateDir, checkout, dest)
			if err != nil {
				return "", err
			}
			return dest, nil
		}
		// Branch is per (workspace, service): a monorepo where several
		// services share one primary repo would otherwise all want
		// `zordon/<ws>` and the 2nd `git worktree add` would fail with
		// "branch already checked out". Slashes are valid in ref names.
		//
		// Resolved at eval from the top-level `workspace { branch }` template,
		// so alpha reads it rather than re-deriving the naming scheme.
		rawBranch := svc.Package.WorkspaceBranch
		if rawBranch == "" {
			rawBranch = alphasfile.DefaultBranchFor(wsName, name)
		}
		branch, err := zgit.ParseBranch(rawBranch)
		if err != nil {
			return "", fmt.Errorf("git worktree: %w", err)
		}
		log.Info("alpha", "prepare %s: ensuring primary (%s)", name, p.Kind())
		if err := p.Ensure(ctx, runner); err != nil {
			return "", fmt.Errorf("ensure primary: %w", err)
		}
		log.Info("alpha", "prepare %s: worktree -> %s (branch %s)", name, checkout, branch.String())
		warn, err := p.AddWorktree(ctx, checkout, branch, runner)
		if err != nil {
			return "", fmt.Errorf("git worktree: %w", err)
		}
		if warn != "" {
			log.Warn("alpha", "prepare %s: %s", name, warn)
		}
		_, dest, err = verifyCheckoutPaths(stateDir, checkout, dest)
		if err != nil {
			return "", err
		}
		return dest, nil
	default:
		log.Info("alpha", "prepare %s: use-only %s (install)", name, svc.Package.Install)
		return "", nil
	}
}

func verifyCheckoutPaths(stateDir, checkout, dest string) (string, string, error) {
	checkedCheckout := checkout
	checkedDest := dest
	if stateDir != "" {
		srcDir, err := zfs.NewPathBuilder(stateDir, zfs.ConfinedRelative()).Build("src")
		if err != nil {
			return "", "", fmt.Errorf("checkout path: %w", err)
		}
		srcCheck := zfs.NewPathBuilder(srcDir.String(), zfs.Confine(), zfs.StrictDescendant())
		cPath, err := srcCheck.Check(checkout)
		if err != nil {
			return "", "", fmt.Errorf("checkout path: %w", err)
		}
		checkedCheckout = cPath.String()
		if dest != checkout {
			dPath, err := zfs.NewPathBuilder(checkedCheckout, zfs.Confine()).Check(dest)
			if err != nil {
				return "", "", fmt.Errorf("checkout dir: %w", err)
			}
			if _, err := srcCheck.Check(dest); err != nil {
				return "", "", fmt.Errorf("checkout dir: %w", err)
			}
			checkedDest = dPath.String()
		} else {
			checkedDest = checkedCheckout
		}
		return checkedCheckout, checkedDest, nil
	}
	if dest != checkout {
		dPath, err := zfs.NewPathBuilder(checkout, zfs.Confine()).Check(dest)
		if err != nil {
			return "", "", fmt.Errorf("checkout dir: %w", err)
		}
		checkedDest = dPath.String()
	}
	return checkedCheckout, checkedDest, nil
}

// prepareBuild runs the service's build step in dest (the worktree from
// prepareWorkspace, or "" for use-only `cargo install` / `go install`).
// Each service writes to its own dest and bin dir; the per-primary lock is
// released BEFORE this step, while heavy compiler execution serializes on
// state.buildLimiter.
func prepareBuild(ctx context.Context, svc *alphasfile.Service, sc *serviceCtx, name, dest string, agent bool, state *alphaState, stream *safeEncoder, log *zlog.Logger) error {
	if svc.Package == nil || !svc.Buildable() {
		return nil
	}
	runner := newPrepareRunner(name, stream, log)

	binDir := ""
	if svc.Runtime != nil {
		binDir = svc.Runtime.BinDir
	}
	if binDir != "" {
		if state != nil && state.stateDir != "" {
			binBase, err := zfs.NewPathBuilder(state.stateDir, zfs.ConfinedRelative()).Build("bin")
			if err != nil {
				return fmt.Errorf("bin dir: %w", err)
			}
			checkedBin, err := zfs.NewPathBuilder(binBase.String(), zfs.Confine()).Check(binDir)
			if err != nil {
				return fmt.Errorf("bin dir: %w", err)
			}
			binDir = checkedBin.String()
			if err := checkedBin.EnsureDir(); err != nil {
				return fmt.Errorf("mkdir bin dir: %w", err)
			}
		} else if err := zfs.EnsureDir(binDir); err != nil {
			return fmt.Errorf("mkdir bin dir: %w", err)
		}
	}

	// Explicit `build { cmd = [...] }` is exec'd as argv (no shell). With
	// no build block, the toolchain default runs via /bin/sh (it relies
	// on shell: env-prefixed `GOBIN=… go install`, `&&`, etc).
	var c *exec.Cmd
	if bc := svc.BuildCmd(); len(bc) > 0 {
		log.Info("alpha", "prepare %s: build (%v)", name, bc)
		c = exec.Command(bc[0], bc[1:]...)
	} else if def := strings.TrimSpace(defaultBuild(svc, artifactName(svc), binDir, dest)); def != "" {
		log.Info("alpha", "prepare %s: build (%s)", name, def)
		c = exec.Command("/bin/sh", "-c", def)
	}
	if c == nil {
		return nil
	}
	c.Dir = serviceCwd(svc) // exe-anchored; "" ⇒ alpha's cwd (use-only crate install)
	if c.Dir == "" {
		c.Dir = dest
	}
	if err := zfs.CheckSpawnCwd(c.Dir, svc.Package.Exe); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var be map[string]string
	if svc.Runtime != nil {
		be = phaseEnv(svc, svc.Runtime.BuildEnv, agent)
	}
	state.mu.RLock()
	var sysenv []string
	if state.config != nil {
		sysenv = state.config.SysEnv
	}
	state.mu.RUnlock()
	// Toolchain envs sit BELOW build.env — they're the initial
	// language environment (mise PATH/GOROOT/GOTOOLCHAIN etc.), the
	// build's explicit env overlays on top. Sharing this pin with
	// the runtime is what keeps build artifacts (vendor dirs,
	// generated code) ABI-compatible with the runtime that
	// consumes them.
	tcEnv, err := toolchainEnv(toolchainKey(svc), state, log)
	if err != nil {
		return fmt.Errorf("build toolchain: %w", err)
	}
	// ALWAYS set Env (even empty) — nil would inherit alpha's full env
	// and undo the closed-world whitelist. The build stays hermetic:
	// like file-level dotenv, the global env overlay is a runtime concern
	// and does not reach the build (use build.env / toolchain.env for that).
	c.Env = withBaseline(serviceEnv(sysenv, tcEnv, nil, nil, nil, be), state.zordonHome)
	// exec.Command resolved c.Path against alpha's os.Environ()
	// BEFORE we set c.Env. If the user passed a bare name (`go`,
	// `cargo`, etc.) it now points at whatever is on alpha's PATH
	// (typically the system install), not the mise-pinned binary
	// we just put on c.Env's PATH. Re-resolve now that env is final.
	if err := relookupPath(c); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	var setPhase func(string)
	if sc != nil {
		setPhase = func(p string) {
			sc.setBuildPhase(p)
			if p == "waiting for build slot" {
				log.Info("alpha", "prepare %s: waiting for build slot", name)
			}
		}
		defer sc.setBuildPhase("")
	}
	release, quota, err := state.buildLimiter.AcquireWithPhase(ctx, setPhase, "waiting for build slot", "building")
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	defer release()
	c.Env = buildquota.WithBuildEnv(c.Env, quota)
	if err := runner(ctx, c); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	return nil
}

// newPrepareRunner builds a source.Runner that pipes exec.Cmd output through
// the per-service log stream and waits for the command to exit. Honors the
// caller's ctx: on ctx.Done() the subprocess group gets SIGTERM, grace,
// then SIGKILL — without this, a `go build` / `cargo install` / `git clone`
// started during bringup would block forever in c.Wait, which is what kept
// bringupAndSupervise from closing sc.done and made state.shutdownAll hang
// alpha indefinitely on Ctrl-C of zordon.
//
// Setpgid is forced (preserving any other SysProcAttr fields the caller set)
// so the kill targets the whole group — necessary because build tools
// routinely fork helpers (go's cgo, cargo's rustc workers, git's pack/index
// helpers) that would otherwise survive a bare PID kill and keep stdout/
// stderr pipes open, hanging the parent's Wait.
func newPrepareRunner(name string, stream *safeEncoder, log *zlog.Logger) source.Runner {
	return func(ctx context.Context, c *exec.Cmd) error {
		stdout, err := c.StdoutPipe()
		if err != nil {
			return err
		}
		stderr, err := c.StderrPipe()
		if err != nil {
			return err
		}
		if c.SysProcAttr == nil {
			c.SysProcAttr = &syscall.SysProcAttr{}
		}
		c.SysProcAttr.Setpgid = true
		if err := c.Start(); err != nil {
			return err
		}
		// Two INDEPENDENT goroutines:
		//   1. cmd.Wait — reaps the direct child. As a side effect (per
		//      os/exec.Wait docs) it closes our parent-side stdout/stderr
		//      pipe fds once the process has exited.
		//   2. streamLines × 2 — drain the pipes until they EOF.
		//
		// Critical that #1 does NOT sit behind #2 (the prior shape did:
		// wg.Wait → c.Wait inside the same goroutine). A grandchild that
		// escapes the pgid via setsid (Spring forked by bundle install,
		// mise reshim helpers, etc.) keeps the inherited write fd alive
		// after our SIGKILL hits the original pgid. With #1 behind #2,
		// the scanners block on Read with no EOF, wg.Wait blocks, c.Wait
		// is never called, and the cancel path deadlocks. With them
		// independent, c.Wait reaps and closes OUR pipe fds — scanners
		// get EBADF and exit even if the grandchild still holds the
		// write end.
		var streamWg sync.WaitGroup
		streamWg.Add(2)
		go func() { defer streamWg.Done(); streamLines(name, "prepare", stdout, stream, log, nil) }()
		go func() { defer streamWg.Done(); streamLines(name, "prepare", stderr, stream, log, nil) }()

		waitErr := make(chan error, 1)
		go func() { waitErr <- c.Wait() }()

		select {
		case err := <-waitErr:
			// Happy path: cmd exited naturally. Drain remaining buffered
			// log lines (c.Wait already closed the pipes, so the scanners
			// are already returning).
			streamWg.Wait()
			return err
		case <-ctx.Done():
			pid := 0
			if c.Process != nil {
				pid = c.Process.Pid
			}
			if pid > 0 {
				log.Info("alpha", "prepare %s: ctx cancelled, SIGTERM pgid=%d", name, pid)
				_ = syscall.Kill(-pid, syscall.SIGTERM)
			}
			select {
			case <-waitErr:
			case <-time.After(2 * time.Second):
				if pid > 0 {
					log.Info("alpha", "prepare %s: SIGKILL pgid=%d (grace expired)", name, pid)
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
				<-waitErr
			}
			streamWg.Wait()
			return ctx.Err()
		}
	}
}

// ignoreEmptyEnvFlagSet treats an empty environment value as unset for the
// named flags while preserving explicit CLI validation (e.g. `--workspace ""`).
type ignoreEmptyEnvFlagSet struct {
	*ff.FlagSet
	names map[string]bool
}

func ignoreEmptyEnvFlags(fs *ff.FlagSet, names ...string) *ignoreEmptyEnvFlagSet {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return &ignoreEmptyEnvFlagSet{FlagSet: fs, names: m}
}

func (s *ignoreEmptyEnvFlagSet) WalkFlags(fn func(ff.Flag) error) error {
	return s.FlagSet.WalkFlags(func(f ff.Flag) error {
		if name, ok := f.GetLongName(); ok && s.names[name] {
			return fn(ignoreEmptyEnvFlag{Flag: f})
		}
		return fn(f)
	})
}

type ignoreEmptyEnvFlag struct {
	ff.Flag
}

func (f ignoreEmptyEnvFlag) SetValue(v string) error {
	if v == "" {
		return nil
	}
	return f.Flag.SetValue(v)
}
