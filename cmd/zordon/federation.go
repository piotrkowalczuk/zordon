package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/buildquota"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/summary"
	"github.com/piotrkowalczuk/zordon/internal/tools"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

// discoverChain returns every Alphasfile from the leaf up to (and
// including) ZORDON_HOME's parent directory, root-first, with the
// optional global <ZORDON_HOME>/Alphasfile prepended. The last
// element is the invocation (leaf) Alphasfile.
//
// Why bound at filepath.Dir(ZORDON_HOME) rather than $HOME:
//
//	ZORDON_HOME defines the "zordon-world" — where artifacts live and
//	how far zordon's view extends. In production with the default
//	ZORDON_HOME=~/.zordon, the bound is ~/ — identical to the
//	historical $HOME semantic, so user-facing behavior is unchanged.
//	When ZORDON_HOME is redirected (test harness, sandboxed runner,
//	multi-tenant CI), the bound moves with it: an agent running
//	zordon with ZORDON_HOME=/sandbox/zordon won't traverse past
//	/sandbox/ during federation discovery, which is the same scope
//	the toolchain cache and registry already live in.
//
// When zordon is run from <X>/workspaces/<name>/, walkUp
// naturally climbs to <X>/Alphasfile and adopts it as the leaf —
// the workspace shares the project's file; only its Invocation
// (state dir, hash) differs.
func discoverChain(zordonHome string) (chain []string, invocationFile string, err error) {
	invocationFile, err = walkUp()
	if err != nil {
		return nil, "", err
	}
	invocationFile, err = filepath.Abs(invocationFile)
	if err != nil {
		return nil, "", err
	}
	realLeaf, err := zfs.EvalExisting(filepath.Dir(invocationFile))
	if err != nil {
		return nil, "", fmt.Errorf("resolve invocation dir: %w", err)
	}

	var (
		absHome   string
		realBound string
		canClimb  = true
	)
	if zordonHome != "" {
		absHome, err = filepath.Abs(zordonHome)
		if err != nil {
			return nil, "", fmt.Errorf("resolve zordon home: %w", err)
		}
		realHome, err := zfs.EvalExisting(absHome)
		if err != nil {
			return nil, "", fmt.Errorf("resolve zordon home: %w", err)
		}
		realBound = filepath.Dir(realHome)
		canClimb = zfs.Within(realBound, realLeaf)
	}

	var found []string
	if st, e := zfs.Stat(invocationFile); e == nil && !st.IsDir() {
		found = append(found, invocationFile)
	}

	if canClimb && (realBound == "" || realLeaf != realBound) {
		dir := filepath.Dir(realLeaf)
		for dir != realLeaf {
			if realBound != "" && !zfs.Within(realBound, dir) {
				break
			}
			cand := filepath.Join(dir, invocation.AlphasfileName)
			if st, e := zfs.Stat(cand); e == nil && !st.IsDir() {
				if err := validateParentAlphasfile(cand, st); err != nil {
					return nil, "", err
				}
				found = append(found, cand)
			}
			if realBound != "" && dir == realBound {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	slices.Reverse(found)
	chain = found

	if absHome != "" {
		global := filepath.Join(absHome, invocation.AlphasfileName)
		if st, e := zfs.Stat(global); e == nil && !st.IsDir() && !containsResolvedPath(chain, global) {
			if err := validateParentAlphasfile(global, st); err != nil {
				return nil, "", err
			}
			chain = append([]string{global}, chain...)
		}
	}
	return chain, invocationFile, nil
}

func validateParentAlphasfile(cand string, st zfs.FileInfo) error {
	owned, err := zfs.OwnedByCurrentUser(cand)
	if err != nil {
		return fmt.Errorf("federation parent %s: %w", cand, err)
	}
	if !owned {
		return fmt.Errorf("federation parent %s: refused because it is not owned by the current user", cand)
	}
	if st.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("federation parent %s: refused because file is world-writable (mode %#o)", cand, st.Mode().Perm())
	}
	dir := filepath.Dir(cand)
	worldWritable, err := zfs.IsWorldWritableDir(dir)
	if err != nil {
		return fmt.Errorf("federation parent %s: %w", cand, err)
	}
	if worldWritable {
		return fmt.Errorf("federation parent %s: refused because directory %s is world-writable", cand, dir)
	}
	if realCand, err := zfs.EvalExisting(cand); err == nil {
		if realDir := filepath.Dir(realCand); realDir != dir {
			worldWritable, err := zfs.IsWorldWritableDir(realDir)
			if err != nil {
				return fmt.Errorf("federation parent %s: %w", cand, err)
			}
			if worldWritable {
				return fmt.Errorf("federation parent %s: refused because target directory %s is world-writable", cand, realDir)
			}
		}
	}
	return nil
}

func containsResolvedPath(paths []string, target string) bool {
	if slices.Contains(paths, target) {
		return true
	}
	targetInfo, targetStatErr := zfs.Stat(target)
	realTarget, targetEvalErr := zfs.EvalExisting(target)
	for _, p := range paths {
		if targetStatErr == nil {
			if pInfo, err := zfs.Stat(p); err == nil && zfs.SameFile(targetInfo, pInfo) {
				return true
			}
		}
		if targetEvalErr == nil {
			if realP, err := zfs.EvalExisting(p); err == nil && realP == realTarget {
				return true
			}
		}
	}
	return false
}

// level is one Alphasfile in the chain plus its resolved invocation identity
// and (if running) the live alpha state.
type level struct {
	afPath       string
	tree         *alphasfile.Tree
	isInvocation bool
	inv          *invocation.InvocationState
	parentCtx    *alphasfile.ParentContext
	cfgHash      string              // manifest identity: invocation.ConfigHash(bytes, parentJSON)
	state        *protocol.StateInfo // nil ⇒ not running
}

// resolveChain walks the chain top-down WITHOUT spawning anything, building
// each level's Invocation from the resolved services of running ancestors.
// The leaf's Invocation is derived from CWD (so a run from a workspace dir
// gets that workspace's identity); parents are always "main", rooted at
// their own directory.
func resolveChain(ctx context.Context, zordonHome string, kc zlock.GlobalKeychain, testCfg alphasfile.TestConfig) ([]*level, error) {
	return walkChain(zordonHome, kc, func(lv *level) (*protocol.StateInfo, error) {
		// Prefer the running alpha (carries live PIDs / readiness); fall
		// back to static evaluation. A static-eval error is tolerated
		// here — `status` should still print "alpha not running" rather
		// than refuse the whole report just because one level can't be
		// re-evaluated from disk.
		for _, sock := range lv.inv.SocketPaths() {
			if resp, e := control.Roundtrip(ctx, sock, &protocol.Request{Op: protocol.OpState}); e == nil && resp != nil && resp.State != nil {
				return resp.State, nil
			}
		}
		af, err := alphasfile.Resolve(lv.tree, lv.inv, lv.parentCtx, lv.cfgHash, testCfg)
		if err != nil {
			return nil, nil //nolint:nilerr // intentional: see comment above
		}
		return stateFromAlphasfile(af), nil
	})
}

// validateInPlaceSources rejects a service whose in-place src{exe} subdir
// was removed from the checkout, before a build/runtime spawn misreports it
// as fork/exec <toolchain binary>. It reuses zfs.CheckSpawnCwd — the same
// guard the alpha spawn sites use — so plan/start and bringup agree on the
// diagnosis. Only in-place services are checkable here; git/workspace
// checkouts are materialized later at bringup. The zfs.Exists(root) gate
// skips a service whose checkout root itself is absent (a src.path problem,
// and tolerant of not-yet-created trees). fs-touching, so it lives out of
// the pure resolution path and is called only by plan/start.
func validateInPlaceSources(af *alphasfile.Alphasfile) error {
	for _, s := range af.All() {
		pkg := s.Package
		if pkg == nil || !pkg.InPlace || s.Runtime == nil {
			continue
		}
		root, dir := s.Runtime.Checkout, s.Runtime.Dir
		if root == "" || dir == "" || !zfs.Exists(root) {
			continue
		}
		if err := zfs.CheckSpawnCwd(dir, pkg.Exe); err != nil {
			return fmt.Errorf("service %q: %w", s.Name(), err)
		}
	}
	return nil
}

// stateFromAlphasfile projects a resolved Alphasfile into the wire-shape
// StateInfo used as the static-evaluation fallback for federation walks.
// No PIDs / Running — only the static facets (services, toolchain pins,
// sysenv whitelist, file-level dotenv).
func stateFromAlphasfile(af *alphasfile.Alphasfile) *protocol.StateInfo {
	return &protocol.StateInfo{
		Services:  append([]*alphasfile.Service(nil), af.All()...),
		Toolchain: af.Toolchain,
		SysEnv:    af.SysEnv,
		Dotenv:    append([]string(nil), af.Dotenv...),
		Env:       af.Env,
	}
}

// walkChain is the canonical federation-chain walk: discover root→leaf,
// build the per-level Invocation and ParentContext (accumulating
// services / toolchain / sysenv as it descends), and delegate to resolve
// for the level's StateInfo. Used by every command that needs the
// resolved chain — `status`, `sudo`, `get`, `plan`.
//
// resolve owns the per-level policy (live alpha first vs. static-only
// vs. strict-static); a returned (nil, nil) means "no state for this
// level" — deeper levels won't see its services as parent context.
func walkChain(zordonHome string, kc zlock.GlobalKeychain, resolve func(*level) (*protocol.StateInfo, error)) ([]*level, error) {
	return walkChainWithOptions(zordonHome, kc, false, resolve)
}

func walkChainWithOptions(zordonHome string, kc zlock.GlobalKeychain, readOnlyLock bool, resolve func(*level) (*protocol.StateInfo, error)) ([]*level, error) {
	fed, err := NewFederationStateWithOptions(zordonHome, kc, readOnlyLock)
	if err != nil {
		return nil, err
	}

	var parents alphasfile.GlobalComputedState
	out := make([]*level, 0, len(fed.Levels()))
	for _, cl := range fed.Levels() {
		parentJSON, err := json.Marshal(parents.Services())
		if err != nil {
			return nil, fmt.Errorf("marshal parent ctx: %w", err)
		}
		lv := &level{
			afPath:       cl.Path(),
			tree:         cl.Tree(),
			isInvocation: cl.IsLeaf(),
			inv:          cl.Invocation(),
			parentCtx:    parents.ParentContext(),
			cfgHash:      cl.ConfigHash(parentJSON),
		}
		st, err := resolve(lv)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cl.Path(), err)
		}
		lv.state = st
		out = append(out, lv)
		if st != nil {
			parents.Join(adoptedBlock(st))
		}
	}
	return out, nil
}

func runStart(ctx context.Context, log *zlog.Logger, out io.Writer, alphaBin, alphaLog string, timeout time.Duration, failfast, verbose, agent, wantSummary bool, pull pullFlag, picks []string, zordonHome string, kc zlock.GlobalKeychain, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU, testCfg alphasfile.TestConfig) error {
	log.Warn("zordon", "Rangers, you must act swiftly, the development environment is in grave danger!")

	fed, err := NewFederationState(zordonHome, kc)
	if err != nil {
		return err
	}
	for _, lvl := range fed.Levels() {
		logLockChanges(log, lvl.Tree().LockChanges())
	}
	if len(fed.Levels()) > 1 {
		log.Info("zordon", "federation chain (%d):", len(fed.Levels()))
		for _, lvl := range fed.Levels() {
			marker := ""
			if lvl.IsLeaf() {
				marker = " (invocation)"
			}
			log.Info("zordon", "  - %s%s", lvl.Path(), marker)
		}
	}

	// flocks acquired top-down (consistent order ⇒ no deadlock), held until
	// the whole chain is handled.
	var unlocks []func()
	defer func() {
		for _, unlock := range slices.Backward(unlocks) {
			unlock()
		}
	}()

	cfg := startConfig{
		alphaBin:    alphaBin,
		alphaLog:    alphaLog,
		zordonHome:  zordonHome,
		kc:          kc,
		timeout:     timeout,
		failfast:    failfast,
		verbose:     verbose,
		agent:       agent,
		miseVersion: miseVersion,
		buildMaxCPU: buildMaxCPU,
	}

	// The summary is a report, not progress: collect one per brought-up
	// level and render them all at the very end (below), after the whole
	// bringup log stream — so the view lands cleanly after the logs, not
	// interleaved with them.
	showSummary := wantSummary || verbose
	var summaries []*summary.StartSummary

	var parents alphasfile.GlobalComputedState
	levels := fed.Levels()
	for i := range levels {
		lvl := &levels[i]
		inv := lvl.Invocation()
		parentDotenv := append([]string{}, parents.Dotenv()...)
		parentEnv := parents.Env()
		parentJSON, err := json.Marshal(parents.Services())
		if err != nil {
			return fmt.Errorf("marshal parent ctx: %w", err)
		}

		unlock, err := lvl.Keychain().TryLockZordon()
		if err != nil {
			return err
		}
		unlocks = append(unlocks, unlock)

		// Under the workspace lock, so a start already running here is not
		// moved off its pins by this one.
		if lvl.IsLeaf() && pull.pkg {
			changes, err := fed.Pull()
			if err != nil {
				return err
			}
			logLockChanges(log, changes)
		}
		cfgHash := lvl.ConfigHash(parentJSON)

		// resolveLevel carries the multi-agent invariant: the leaf always
		// recomputes/restarts; a parent is reused unless its config drifted.
		af, ports, old, oldSock, reused, err := resolveLevel(ctx, *lvl, cfgHash, parents.ParentContext(), testCfg, kc)
		if err != nil {
			return fmt.Errorf("%s: %w", lvl.Path(), err)
		}
		if ports != nil {
			defer ports.Close()
		}
		if reused {
			log.Info("zordon", "%s [%s] up-to-date (alpha pid=%d), reusing", lvl.Path(), inv.FsHash, old.PID)
			parents.Join(adoptedBlock(old))
			continue
		}

		if lvl.IsLeaf() && len(picks) > 0 {
			filtered, err := pickServices(af.All(), picks)
			if err != nil {
				return fmt.Errorf("%s: %w", lvl.Path(), err)
			}
			log.Info("zordon", "picks=%v → bringing up %d of %d service(s)", picks, len(filtered), len(af.All()))
			af.Services = filtered
		}

		if err := validateInPlaceSources(af); err != nil {
			return fmt.Errorf("%s: %w", lvl.Path(), err)
		}

		if err := pinLevel(ctx, *lvl, af, zordonHome, kc, lvl.IsLeaf() && pull.srv, log); err != nil {
			return fmt.Errorf("%s: %w", lvl.Path(), err)
		}

		sum, err := reconcileAlpha(ctx, *lvl, af, ports, old, oldSock, parentDotenv, parentEnv, cfg, log)
		if err != nil {
			return err
		}
		if sum != nil {
			summaries = append(summaries, sum)
		}

		// Privileged hooks are NOT run here — `zordon start` stays
		// non-interactive. Run `zordon sudo` to apply them across the chain.
		parents.Join(af.Block())
	}

	if showSummary {
		for _, s := range summaries {
			printStartSummary(out, s)
		}
	}
	return nil
}

// pinLevel pins the git sources of the level's services to the lock, moving
// them to the newest commit with pull, and records how far every pin of the
// level, sources and required repositories alike, is behind its ref as of the
// last fetch.
func pinLevel(ctx context.Context, lvl ChainLevel, af *alphasfile.Alphasfile, zordonHome string, kc zlock.GlobalKeychain, pull bool, log *zlog.Logger) error {
	opts, err := loadOptions(zordonHome, kc, lvl.Path(), nil)
	if err != nil {
		return err
	}
	changes, pins, err := alphasfile.PinSources(af, opts, pull)
	if err != nil {
		return err
	}
	logLockChanges(log, changes)
	if counter, ok := opts.Fetcher.(behindCounter); ok {
		recordUpstream(ctx, lvl.Invocation().StateDir, lvl.Tree().Pins(), pins, counter, log)
	}
	return nil
}

func logLockChanges(log *zlog.Logger, changes []alphasfile.LockChange) {
	for _, c := range changes {
		old := c.Old
		if old == "" {
			old = "(new)"
		}
		log.Info("zordon", "%s %s@%s: %s -> %s", alphasfile.LockFileName, c.Repo, c.Ref, shortSHA(old), shortSHA(c.New))
	}
}

// runClean runs each provision's `clean` teardown snippet for the
// invocation (leaf) level. Like `zordon stop`, shared parents are left
// untouched; we still walk the chain to accumulate the leaf's parent context
// (services / toolchain / sysenv / dotenv) so clean snippets resolve against
// the same env they ran under.
//
// Clean operates on a STOPPED stack: it spawns a transient alpha that
// materializes toolchains and rebuilds service env WITHOUT starting the
// services, runs the clean snippets, then shuts that alpha down. When
// waitStopped is set (the `zordon stop --clean` path) a still-running leaf
// alpha is waited out rather than rejected; otherwise a running stack is an
// error directing the user to stop first.
func runClean(ctx context.Context, log *zlog.Logger, alphaBin, alphaLog string, timeout time.Duration, verbose, agent, waitStopped bool, zordonHome string, kc zlock.GlobalKeychain, miseVersion tools.MiseVersion, buildMaxCPU buildquota.MaxCPU, testCfg alphasfile.TestConfig) error {
	fed, err := NewFederationState(zordonHome, kc)
	if err != nil {
		return err
	}

	cfg := startConfig{
		alphaBin:    alphaBin,
		alphaLog:    alphaLog,
		zordonHome:  zordonHome,
		timeout:     timeout,
		verbose:     verbose,
		agent:       agent,
		miseVersion: miseVersion,
		buildMaxCPU: buildMaxCPU,
	}

	var parents alphasfile.GlobalComputedState
	for _, lvl := range fed.Levels() {
		inv := lvl.Invocation()
		parentDotenv := append([]string{}, parents.Dotenv()...)
		parentEnv := parents.Env()
		parentJSON, err := json.Marshal(parents.Services())
		if err != nil {
			return fmt.Errorf("marshal parent ctx: %w", err)
		}
		cfgHash := lvl.ConfigHash(parentJSON)

		af, _, old, oldSock, reused, err := resolveLevel(ctx, lvl, cfgHash, parents.ParentContext(), testCfg, zlock.GlobalKeychain{})
		if err != nil {
			return fmt.Errorf("%s: %w", lvl.Path(), err)
		}

		if !lvl.IsLeaf() {
			// Accumulate parent context only — shared parents are never cleaned.
			if reused {
				parents.Join(adoptedBlock(old))
			} else {
				parents.Join(af.Block())
			}
			continue
		}

		// Leaf. Clean requires the stack to be down.
		unlock, err := lvl.Keychain().TryLockZordon()
		if err != nil {
			return err
		}
		defer unlock()

		if old != nil && !waitStopped {
			return fmt.Errorf("%s: alpha is running (pid=%d); run `zordon stop` first, or `zordon stop --clean`", lvl.Path(), old.PID)
		}
		if old == nil && !waitStopped {
			if err := waitUnreachableAlphaLock(ctx, lvl, inv.SocketPath(), timeout, log); err != nil {
				return fmt.Errorf("%s: %w", lvl.Path(), err)
			}
		}
		oldPID := 0
		oldHasLock := false
		if old != nil {
			oldPID = old.PID
			oldHasLock = lvl.Keychain().IsAlphaLockedBy(oldPID)
		}
		if err := waitAlphaGone(ctx, lvl.Keychain(), oldSock, oldPID, oldHasLock, timeout, log); err != nil {
			return fmt.Errorf("%s: waiting for alpha to stop before clean: %w", lvl.Path(), err)
		}
		if oldSock != inv.SocketPath() {
			if err := waitAlphaGone(ctx, lvl.Keychain(), inv.SocketPath(), 0, true, timeout, log); err != nil {
				return fmt.Errorf("%s: waiting for alpha to stop before clean: %w", lvl.Path(), err)
			}
		}

		return cleanLeaf(ctx, lvl, af, parentDotenv, parentEnv, cfg, log)
	}
	return errors.New("no invocation level in chain")
}

// cleanLeaf mirrors reconcileAlpha's leaf path but drives a teardown instead
// of a bringup: spawn a transient alpha, send OpClean, then always shut that
// alpha down (it exists only to run the clean snippets).
func cleanLeaf(ctx context.Context, lvl ChainLevel, af *alphasfile.Alphasfile, parentDotenv []string, parentEnv map[string]string, cfg startConfig, log *zlog.Logger) error {
	inv := lvl.inv
	sock := inv.SocketPath()

	levelLog := zfs.NewResolver(inv.Dir, inv.FsHash).AlphaLogFile(cfg.alphaLog)
	if err := zfs.EnsureSharedDir(filepath.Dir(levelLog)); err != nil {
		return fmt.Errorf("mkdir state dir: %w", err)
	}
	if err := zfs.EnsurePrivateDir(inv.TmpDir); err != nil {
		return fmt.Errorf("mkdir tmp dir: %w", err)
	}

	ctxLevel, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	releaseParent, err := spawnAlpha(cfg.alphaBin, levelLog, sock, inv.Dir, cfg.zordonHome, cfg.timeout, cfg.verbose, cfg.miseVersion, cfg.buildMaxCPU, log, inv.Env)
	if err != nil {
		return fmt.Errorf("%s: %w", lvl.afPath, err)
	}
	defer releaseParent()
	if err := control.WaitListening(ctxLevel, sock); err != nil {
		return fmt.Errorf("%s: waiting for alpha socket: %w", lvl.afPath, err)
	}

	cleanErr := pushClean(ctxLevel, log, sock, lvl.afPath, inv.FsHash, af.CfgHash, parentDotenv, parentEnv, af, cfg.agent, cfg.miseVersion, cfg.buildMaxCPU)
	// Always shut the transient alpha down, success or failure.
	if _, e := control.Roundtrip(ctx, sock, &protocol.Request{Op: protocol.OpShutdown}); e != nil && !control.IsNotRunning(e) {
		log.Error("zordon", "shutdown transient alpha: %v", e)
	}
	_ = waitAlphaGone(ctx, lvl.Keychain(), sock, 0, true, cfg.timeout, nil)
	if cleanErr != nil {
		return fmt.Errorf("%s: %w", lvl.afPath, cleanErr)
	}
	return nil
}

// runSudo applies the idempotent privileged hooks for every running level
// in the chain (steps pulled from each alpha's live state so snippets carry
// the ports services actually bound to).
func runSudo(ctx context.Context, log *zlog.Logger, stdin io.Reader, out io.Writer, zordonHome string, kc zlock.GlobalKeychain, testCfg alphasfile.TestConfig) error {
	levels, err := resolveChain(ctx, zordonHome, kc, testCfg)
	if err != nil {
		return err
	}
	any := false
	for _, lv := range levels {
		if lv.state == nil || len(lv.state.Services) == 0 {
			if lv.state == nil {
				log.Info("zordon", "%s: alpha not running, skipping sudo", lv.afPath)
			}
			continue
		}
		marker := ""
		if lv.isInvocation {
			marker = " (invocation)"
		}
		log.Info("zordon", "sudo hooks for %s%s", lv.afPath, marker)
		any = true
		runSudoSteps(lv.state.Services, log, stdin, out)
	}
	if !any {
		return errors.New("no running alpha in the federation chain")
	}
	return nil
}

// runSudoSteps runs each service's idempotent privileged hooks. `check`
// runs WITHOUT sudo: if it exits 0 the step is already satisfied and we
// skip `apply` entirely — so no password prompt on steady state. Only when
// check fails (or is absent) does `apply` run via sudo (non-interactive
// `sudo -n` when stdin is nil). Optional `verify` runs WITHOUT sudo afterwards.
// Failures are logged, not fatal.
func runSudoSteps(services []*alphasfile.Service, log *zlog.Logger, stdin io.Reader, out io.Writer) {
	sh := func(snippet string, sudo bool) error {
		return sudoCommand(snippet, sudo, stdin, out).Run()
	}
	for _, s := range services {
		if s.Runtime == nil {
			continue
		}
		for _, step := range s.Runtime.Sudo {
			if strings.TrimSpace(step.Apply) == "" {
				continue
			}
			if c := strings.TrimSpace(step.Check); c != "" {
				if err := sh(c, false); err == nil {
					log.Info("zordon", "sudo[%s/%s]: already satisfied, skipping", s.Name(), step.Name)
					continue
				}
			}
			log.Info("zordon", "sudo[%s/%s]: applying (may prompt for password)", s.Name(), step.Name)
			if err := sh(step.Apply, true); err != nil {
				log.Error("zordon", "sudo[%s/%s]: apply failed (continuing): %v", s.Name(), step.Name, err)
				continue
			}
			if v := strings.TrimSpace(step.Verify); v != "" {
				if err := sh(v, false); err != nil {
					log.Error("zordon", "sudo[%s/%s]: verify failed: %v", s.Name(), step.Name, err)
				} else {
					log.Info("zordon", "sudo[%s/%s]: verified", s.Name(), step.Name)
				}
			}
		}
	}
}

func sudoCommand(snippet string, sudo bool, stdin io.Reader, out io.Writer) *exec.Cmd {
	var cmd *exec.Cmd
	if sudo {
		if stdin == nil {
			cmd = exec.Command("sudo", "-n", "/bin/sh", "-c", snippet)
		} else {
			cmd = exec.Command("sudo", "/bin/sh", "-c", snippet)
		}
	} else {
		cmd = exec.Command("/bin/sh", "-c", snippet)
	}
	cmd.Stdin = stdin
	if out == nil {
		out = io.Discard
	}
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd
}

// waitAlphaGone blocks until nothing answers on sock and the workspace's
// alpha.lock is released (meaning old alpha's shutdownAll — including service
// SIGTERM drain and generated-file cleanup — has finished), or timeout elapses.
// When restarting over an older alpha that predates alpha.lock (!oldHasLock),
// it falls back to polling syscall.Kill(oldPID, 0) until that process exits.
func waitAlphaGone(ctx context.Context, kc zlock.WorkspaceKeychain, sock string, oldPID int, oldHasLock bool, timeout time.Duration, log *zlog.Logger) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stopLog := startTeardownWaitLog(waitCtx, log)
	defer stopLog()

	if err := waitSocketGone(waitCtx, sock); err != nil {
		return wrapAlphaTeardownErr(err, oldPID, timeout)
	}
	if err := kc.WaitUnlockedAlpha(waitCtx); err != nil {
		return wrapAlphaTeardownErr(err, oldPID, timeout)
	}
	if oldPID > 0 && !oldHasLock && zfs.ProcessAlive(oldPID) {
		if log != nil {
			log.Info("zordon", "old alpha pid=%d predates alpha.lock, waiting for exit", oldPID)
		}
		if err := waitPIDGone(waitCtx, oldPID); err != nil {
			return wrapAlphaTeardownErr(err, oldPID, timeout)
		}
	}
	return nil
}

func startTeardownWaitLog(ctx context.Context, log *zlog.Logger) func() {
	if log == nil {
		return func() {}
	}
	start := time.Now()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		timer := time.NewTimer(1 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			log.Warn("zordon", "waiting for old alpha to finish teardown (%s elapsed)", time.Since(start).Round(100*time.Millisecond))
		}
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				log.Warn("zordon", "waiting for old alpha to finish teardown (%s elapsed)", time.Since(start).Round(100*time.Millisecond))
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

func wrapAlphaTeardownErr(err error, oldPID int, timeout time.Duration) error {
	if lockErr, ok := errors.AsType[*zlock.LockError](err); ok {
		if lockErr.HolderPID > 0 && zfs.ProcessAlive(lockErr.HolderPID) {
			return fmt.Errorf("old alpha (pid=%d) still tearing down after %s (rerun or raise --timeout): %w", lockErr.HolderPID, timeout, err)
		}
		if oldPID > 0 && zfs.ProcessAlive(oldPID) {
			return fmt.Errorf("old alpha (pid=%d) still tearing down after %s (rerun or raise --timeout): %w", oldPID, timeout, err)
		}
		if oldPID > 0 && lockErr.StalePID == 0 {
			return fmt.Errorf("alpha lock still held after %s (stale pid=%d; rerun or raise --timeout): %w", timeout, oldPID, err)
		}
		return fmt.Errorf("alpha lock still held after %s (rerun or raise --timeout): %w", timeout, err)
	}
	if oldPID > 0 && zfs.ProcessAlive(oldPID) {
		return fmt.Errorf("old alpha (pid=%d) still tearing down after %s (rerun or raise --timeout): %w", oldPID, timeout, err)
	}
	return fmt.Errorf("old alpha still tearing down after %s (rerun or raise --timeout): %w", timeout, err)
}

func waitSocketGone(ctx context.Context, sock string) error {
	delay := 20 * time.Millisecond
	for {
		c, err := control.Dial(sock, 100*time.Millisecond)
		if err != nil {
			return nil
		}
		_ = c.Close()
		select {
		case <-ctx.Done():
			return errors.New("old alpha still listening")
		case <-time.After(delay):
		}
		delay = min(delay*2, 250*time.Millisecond)
	}
}

func waitPIDGone(ctx context.Context, pid int) error {
	delay := 20 * time.Millisecond
	for zfs.ProcessAlive(pid) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("old alpha pid=%d still alive: %w", pid, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(delay*2, 250*time.Millisecond)
	}
	return nil
}
