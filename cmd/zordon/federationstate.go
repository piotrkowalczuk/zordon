package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/registry"
	"github.com/piotrkowalczuk/zordon/internal/summary"
	"github.com/piotrkowalczuk/zordon/internal/tools"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
	"github.com/piotrkowalczuk/zordon/internal/znet"
)

// ChainLevel is one Alphasfile in the federation chain as discovered: its
// path, raw bytes, per-invocation identity, and whether it is the leaf
// (invocation) level. Pure discovery facts — the dynamic per-level bits
// (parent context, cfg hash) depend on the descending accumulator and are
// computed by the walk, not here.
type ChainLevel struct {
	afPath string
	tree   *alphasfile.Tree
	inv    *invocation.InvocationState
	kc     zlock.WorkspaceKeychain
	isLeaf bool
}

func (l ChainLevel) Path() string                            { return l.afPath }
func (l ChainLevel) Bytes() []byte                           { return l.tree.Bytes() }
func (l ChainLevel) Tree() *alphasfile.Tree                  { return l.tree }
func (l ChainLevel) Invocation() *invocation.InvocationState { return l.inv }
func (l ChainLevel) Keychain() zlock.WorkspaceKeychain       { return l.kc }

// IsLeaf reports whether this is the invocation (leaf) level — the one the
// user ran `zordon start` in. Leaf-ness is a chain-position fact, NOT a
// directory fact, so it lives here and not on InvocationState (which is pure
// directory facts).
func (l ChainLevel) IsLeaf() bool { return l.isLeaf }

// FederationState is the discovered chain plus each level's identity, probed
// once (walkUp → read bytes → build InvocationState). Both runStart and
// walkChain iterate it, so discovery + identity construction lives in one
// place instead of being duplicated. Zero HCL, zero eval — just environment
// probing.
type FederationState struct {
	levels []ChainLevel
	home   string
	kc     zlock.GlobalKeychain
	chain  []string
}

// NewFederationState discovers the chain root→leaf from the cwd, reads each
// Alphasfile, and builds its InvocationState (leaf from cwd; parents rooted at
// their own dir).
func NewFederationState(zordonHome string, kc zlock.GlobalKeychain) (*FederationState, error) {
	return NewFederationStateWithOptions(zordonHome, kc, false)
}

// NewFederationStateWithOptions is NewFederationState with explicit control
// over read-only lock loading (used by `zordon plan` so it never creates or
// modifies zordon.lock).
func NewFederationStateWithOptions(zordonHome string, kc zlock.GlobalKeychain, readOnlyLock bool) (*FederationState, error) {
	chain, invFile, err := discoverChain(zordonHome)
	if err != nil {
		return nil, err
	}
	cwd, err := zfs.Getwd()
	if err != nil {
		return nil, err
	}
	levels := make([]ChainLevel, 0, len(chain))
	for _, afPath := range chain {
		isLeaf := afPath == invFile
		opts, err := loadOptions(zordonHome, kc, afPath, chain)
		if err != nil {
			return nil, err
		}
		opts.ReadOnlyLock = readOnlyLock
		tree, err := alphasfile.LoadTreeWith(afPath, opts)
		if err != nil {
			return nil, err
		}
		var inv *invocation.InvocationState
		if isLeaf {
			inv, err = invocation.NewInvocationState(cwd)
		} else {
			inv, err = invocation.NewInvocationStateAt(filepath.Dir(afPath))
		}
		if err != nil {
			return nil, err
		}
		if _, err := inv.WorkspaceName(); err != nil {
			return nil, err
		}
		levels = append(levels, ChainLevel{
			afPath: afPath,
			tree:   tree,
			inv:    inv,
			kc:     kc.ForWorkspace(inv.StateDir),
			isLeaf: isLeaf,
		})
	}
	return &FederationState{levels: levels, home: zordonHome, kc: kc, chain: chain}, nil
}

func (f *FederationState) Levels() []ChainLevel { return f.levels }

// Pull re-resolves the repositories the leaf's Alphasfile requires to their
// newest commit and locks them there, as zordon pkg update does, and returns
// what moved. The caller holds the leaf's workspace lock, so no start running
// here is moved off its pins.
func (f *FederationState) Pull() ([]alphasfile.LockChange, error) {
	for i := range f.levels {
		lvl := &f.levels[i]
		if !lvl.isLeaf {
			continue
		}
		opts, err := loadOptions(f.home, f.kc, lvl.afPath, f.chain)
		if err != nil {
			return nil, err
		}
		opts.UpdateAll = true
		tree, err := alphasfile.LoadTreeWith(lvl.afPath, opts)
		if err != nil {
			return nil, err
		}
		lvl.tree = tree
		return tree.LockChanges(), nil
	}
	return nil, nil
}

// ConfigHash is the level's manifest identity under parentJSON: its
// Alphasfile bytes plus the stack-used repository pins (Tree.Pins) and service
// source pins from zordon.lock. Workspace-only repo pins in zordon.lock are
// deliberately excluded so updating a workspace fragment pin never triggers
// drift/restarts on a running stack or shared federation parent.
func (l ChainLevel) ConfigHash(parentJSON []byte) string {
	lockDigest := stackLockDigest(l.tree, filepath.Join(filepath.Dir(l.afPath), alphasfile.LockFileName))
	return invocation.ConfigHash(slices.Concat(l.Bytes(), lockDigest), parentJSON)
}

func stackLockDigest(tree *alphasfile.Tree, lockPath string) []byte {
	var b strings.Builder
	if tree != nil {
		for _, p := range tree.Pins() {
			fmt.Fprintf(&b, "repo\x00%s\x00%s\x00%s\n", p.Repo, p.Ref, p.Commit)
		}
	}
	raw, err := zfs.Read(lockPath)
	if err != nil {
		return []byte(b.String())
	}
	sources, ok := parseLockSourcePins(raw, lockPath)
	if !ok {
		b.Write(raw)
		return []byte(b.String())
	}
	for _, s := range sources {
		fmt.Fprintf(&b, "source\x00%s\x00%s\x00%s\n", s.Repo, s.Ref, s.Commit)
	}
	return []byte(b.String())
}

func parseLockSourcePins(raw []byte, filename string) ([]alphasfile.LockPin, bool) {
	file, diags := hclsyntax.ParseConfig(raw, filename, hcl.InitialPos)
	if diags.HasErrors() || file == nil {
		return nil, false
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, false
	}
	var out []alphasfile.LockPin
	for _, blk := range body.Blocks {
		if blk.Type != "source" || len(blk.Labels) != 1 {
			continue
		}
		var ref, commit string
		if attr, ok := blk.Body.Attributes["ref"]; ok {
			if v, d := attr.Expr.Value(nil); !d.HasErrors() && !v.IsNull() {
				s, ok := ctyScalarToString(v)
				if !ok {
					return nil, false
				}
				ref = s
			}
		}
		if attr, ok := blk.Body.Attributes["commit"]; ok {
			if v, d := attr.Expr.Value(nil); !d.HasErrors() && !v.IsNull() {
				s, ok := ctyScalarToString(v)
				if !ok {
					return nil, false
				}
				commit = s
			}
		}
		out = append(out, alphasfile.LockPin{Repo: blk.Labels[0], Ref: ref, Commit: commit})
	}
	slices.SortFunc(out, func(a, b alphasfile.LockPin) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		if c := strings.Compare(a.Ref, b.Ref); c != 0 {
			return c
		}
		return strings.Compare(a.Commit, b.Commit)
	})
	return out, true
}

func ctyScalarToString(v cty.Value) (string, bool) {
	if !v.IsKnown() || v.IsNull() {
		return "", false
	}
	switch v.Type() {
	case cty.String:
		return v.AsString(), true
	case cty.Number:
		return v.AsBigFloat().Text('f', -1), true
	case cty.Bool:
		if v.True() {
			return "true", true
		}
		return "false", true
	default:
		return "", false
	}
}

// adoptedBlock rebuilds the BlockComputedState of a running alpha from the
// facts it reported, so a reused (or statically-walked) level folds into the
// accumulator through the same Join(block) path as a freshly resolved one —
// no separate glue per source.
func adoptedBlock(st *protocol.StateInfo) alphasfile.BlockComputedState {
	return alphasfile.AdoptBlock(st.Services, st.Toolchain, st.SysEnv, st.Dotenv, st.Env, st.CfgHash)
}

// startConfig bundles the spawn/configure knobs reconcileAlpha needs so the
// per-level effect call doesn't thread six loose arguments.
type startConfig struct {
	alphaBin    string
	alphaLog    string
	zordonHome  string
	kc          zlock.GlobalKeychain
	timeout     time.Duration
	failfast    bool
	verbose     bool
	agent       bool
	miseVersion tools.MiseVersion
	buildMaxCPU buildquota.MaxCPU
}

// canReuse is the pure multi-agent-invariant decision: a running level may be
// adopted as-is ONLY when it is a parent (not the leaf) whose live config hash
// still matches. The leaf is never reusable (the user asked to (re)start it
// here); a drifted parent isn't either; a level with no running alpha isn't.
func canReuse(isLeaf bool, old *protocol.StateInfo, cfgHash string) bool {
	return !isLeaf && old != nil && old.CfgHash == cfgHash
}

// resolveLevel decides whether a chain level can reuse its running alpha or
// must (re)compute. The leaf is ALWAYS recomputed (the user ran `zordon start`
// here); a parent is reused as long as it is running and its config hasn't
// drifted — so a leaf start never restarts a healthy shared parent other
// agents depend on (see canReuse). A parent restarts only on drift, never
// "by the way".
//
//	reused=true  → adopt the running alpha as-is (af is nil; old carries its state)
//	reused=false → af is freshly resolved; old (if non-nil) is a running alpha
//	               the caller must stop before spawning the replacement.
func resolveLevel(ctx context.Context, lvl ChainLevel, cfgHash string, parentCtx *alphasfile.ParentContext, testCfg alphasfile.TestConfig, kc zlock.GlobalKeychain) (af *alphasfile.Alphasfile, ports *znet.Picker, old *protocol.StateInfo, oldSock string, reused bool, err error) {
	stateCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	oldSock = lvl.inv.SocketPath()
	for _, sock := range lvl.inv.SocketPaths() {
		resp, stateErr := control.Roundtrip(stateCtx, sock, &protocol.Request{Op: protocol.OpState})
		switch {
		case stateErr == nil && resp != nil && resp.State != nil:
			old = resp.State
			oldSock = sock
		case stateErr != nil && !control.IsNotRunning(stateErr):
			return nil, nil, nil, "", false, fmt.Errorf("query running alpha state: %w", stateErr)
		}
		if old != nil {
			break
		}
	}
	if canReuse(lvl.IsLeaf(), old, cfgHash) {
		return nil, nil, old, oldSock, true, nil
	}
	// Fresh: Plan (ordering; a cycle fails here) then Compute (eval + effects),
	// over the tree loaded once at discovery, the same bytes cfgHash covers.
	plan, err := alphasfile.NewManifestStateFromTree(lvl.tree, lvl.inv).Plan(parentCtx, cfgHash, testCfg)
	if err != nil {
		return nil, nil, old, oldSock, false, err
	}
	if kc.IsSet() {
		ports = plan.ReservePorts(kc)
	}
	af, err = plan.Compute()
	if err != nil {
		return nil, nil, old, oldSock, false, err
	}
	return af, ports, old, oldSock, false, nil
}

// reconcileAlpha brings a freshly resolved level's alpha into being: stop a
// drifted/old alpha if one is still running, then spawn + configure the
// replacement and block until it has accepted the config (EventDone) or
// failed. Resolution already happened (resolveLevel) — so a config that
// won't even parse never tears down the old, healthy alpha.
func reconcileAlpha(ctx context.Context, lvl ChainLevel, af *alphasfile.Alphasfile, ports *znet.Picker, old *protocol.StateInfo, oldSock string, parentDotenv []string, parentEnv map[string]string, cfg startConfig, log *zlog.Logger) (*summary.StartSummary, error) {
	inv := lvl.inv
	sock := inv.SocketPath()
	if oldSock == "" {
		oldSock = sock
	}

	oldPID := 0
	oldHasLock := false
	if old != nil {
		oldPID = old.PID
		holderPID, locked, probeErr := lvl.Keychain().ProbeAlphaLock()
		if probeErr != nil {
			return nil, fmt.Errorf("%s: probe alpha lock: %w", lvl.afPath, probeErr)
		}
		oldHasLock = locked && oldPID > 0 && holderPID == oldPID
		reason := "restart requested"
		if !lvl.IsLeaf() {
			reason = "drift detected (config changed since alpha started)"
		}
		log.Info("zordon", "%s [%s]: %s, restarting alpha pid=%d", lvl.afPath, inv.FsHash, reason, old.PID)
		if _, e := control.Roundtrip(ctx, oldSock, &protocol.Request{Op: protocol.OpShutdown}); e != nil && !control.IsNotRunning(e) {
			log.Error("zordon", "shutdown %s: %v", lvl.afPath, e)
		}
	} else {
		if err := waitUnreachableAlphaLock(ctx, lvl, sock, cfg.timeout, log); err != nil {
			return nil, fmt.Errorf("%s: %w", lvl.afPath, err)
		}
		_, locked, probeErr := lvl.Keychain().ProbeAlphaLock()
		if probeErr != nil {
			return nil, fmt.Errorf("%s: probe alpha lock: %w", lvl.afPath, probeErr)
		}
		oldHasLock = locked
	}
	if err := waitAlphaGone(ctx, lvl.Keychain(), oldSock, oldPID, oldHasLock, cfg.timeout, log); err != nil {
		return nil, fmt.Errorf("%s: waiting for old alpha to exit: %w", lvl.afPath, err)
	}
	if oldSock != sock {
		if err := waitAlphaGone(ctx, lvl.Keychain(), sock, 0, true, cfg.timeout, log); err != nil {
			return nil, fmt.Errorf("%s: waiting for old alpha to exit: %w", lvl.afPath, err)
		}
	}
	if legacyHash := inv.LegacyFsHash(); legacyHash != "" && cfg.zordonHome != "" && cfg.kc.IsSet() {
		const legacyReapGrace = 2 * time.Second
		if err := registry.ReapByFsHash(cfg.kc, cfg.zordonHome, legacyHash, legacyReapGrace, log); err != nil {
			log.Error("zordon", "legacy registry reap: %v", err)
		}
	}

	levelLog := inv.AlphaLogPath()
	if lvl.IsLeaf() {
		levelLog = zfs.NewResolver(inv.Dir, inv.FsHash).AlphaLogFile(cfg.alphaLog)
	}
	if err := zfs.EnsureSharedDir(filepath.Dir(levelLog)); err != nil {
		return nil, fmt.Errorf("mkdir state dir: %w", err)
	}
	// The socket lives in inv.TmpDir ($TMPDIR/zordon-<FsHash>); alpha can't
	// bind into a missing directory.
	if err := zfs.EnsurePrivateDir(inv.TmpDir); err != nil {
		return nil, fmt.Errorf("mkdir tmp dir: %w", err)
	}

	ctxLevel, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	releaseParent, err := spawnAlpha(cfg.alphaBin, levelLog, sock, inv.Dir, cfg.zordonHome, cfg.timeout, cfg.verbose, cfg.miseVersion, cfg.buildMaxCPU, log, inv.Env)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", lvl.afPath, err)
	}
	defer releaseParent()
	if err := control.WaitListening(ctxLevel, sock); err != nil {
		return nil, fmt.Errorf("%s: waiting for alpha socket: %w", lvl.afPath, err)
	}
	if ports != nil {
		ports.HandOff(func(port int) {
			if log != nil {
				log.Info("zordon", "%s: port %d handed off without IPv6 TIME_WAIT guard", lvl.afPath, port)
			}
		})
	}
	sum, err := pushConfigure(ctxLevel, log, sock, lvl.afPath, inv.FsHash, af.CfgHash, parentDotenv, parentEnv, af, cfg.failfast, cfg.agent, cfg.miseVersion, cfg.buildMaxCPU, levelLog)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", lvl.afPath, err)
	}
	return sum, nil
}

// waitUnreachableAlphaLock handles the case where no alpha answered on any of
// lvl's candidate sockets (old == nil), yet <StateDir>/alpha.lock is held by a
// live process. A draining alpha legitimately holds alpha.lock while
// shutdownAll runs, so we wait for timeout (respecting ctx) before returning
// an actionable error naming the holder PID. Stale/dead PIDs are left to
// waitAlphaGone so stale-PID diagnostics stay intact.
func waitUnreachableAlphaLock(ctx context.Context, lvl ChainLevel, sock string, timeout time.Duration, log *zlog.Logger) error {
	holderPID, locked, err := lvl.Keychain().ProbeAlphaLock()
	if err != nil {
		return fmt.Errorf("probe alpha lock: %w", err)
	}
	if !locked || holderPID <= 0 {
		return nil
	}

	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stopLog := startTeardownWaitLog(waitCtx, log)
	defer stopLog()

	err = lvl.Keychain().WaitUnlockedAlpha(waitCtx)
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if cur, ok := errors.AsType[*zlock.LockError](err); ok && cur.HolderPID > 0 && zfs.ProcessAlive(cur.HolderPID) {
		return fmt.Errorf(
			"alpha lock is held by pid=%d, but no alpha is listening on %s (if it was started via a different symlink path before upgrading, stop it from its original path or stop pid=%d): %w",
			cur.HolderPID, sock, cur.HolderPID, cur,
		)
	}
	return wrapAlphaTeardownErr(err, 0, timeout)
}
