package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/control"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/source"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

func currentProject() (invocation.Project, error) {
	cwd, err := zfs.Getwd()
	if err != nil {
		return invocation.Project{}, err
	}
	return invocation.DiscoverProject(cwd)
}

func runWorkspaceList(out io.Writer) error {
	proj, err := currentProject()
	if err != nil {
		return err
	}
	wss, err := proj.ListWorkspaces()
	if err != nil {
		return err
	}
	if len(wss) == 0 && !zfs.Exists(proj.WorkspacesDir()) {
		fmt.Fprintln(out, "(no workspaces; 'main' is the project root)")
		return nil
	}
	fmt.Fprintf(out, "workspaces of %s:\n", proj.Root())
	fmt.Fprintln(out, "  - main (project root)")
	for _, ws := range wss {
		fmt.Fprintf(out, "  - %s\t%s\n", ws.Name().Name(), ws.Dir())
	}
	return nil
}

func runWorkspaceCreate(ctx context.Context, log *zlog.Logger, out io.Writer, args []string, pull bool, zordonHome string, kc zlock.GlobalKeychain) error {
	if len(args) < 1 {
		return errors.New("usage: zordon workspace create <name> [service[@rev] ...]")
	}
	name, err := invocation.ParseWorkspaceName(args[0])
	if err != nil {
		return err
	}
	if name.IsMain() {
		return errors.New(`"main" is the project root; just run zordon start there`)
	}
	proj, err := currentProject()
	if err != nil {
		return err
	}
	ws := proj.Workspace(name)
	dir, err := ws.Path()
	if err != nil {
		return err
	}
	if dir.Exists() {
		return fmt.Errorf("%w: %q at %s", invocation.ErrWorkspaceExists, name.Name(), dir.String())
	}

	inv, err := ws.Invocation()
	if err != nil {
		return err
	}
	af := ws.Project().Alphasfile()
	// Prevalidate manifest, workspace files, and checkout plan with
	// ReadOnlyLock BEFORE creating directories or mutating zordon.lock so a
	// failed create leaves neither a stray workspaces/ dir nor a mutated lock.
	tree, err := loadWorkspaceTree(af, zordonHome, kc, true, pull)
	if err != nil {
		return err
	}
	spec, err := alphasfile.RenderWorkspaceFromTree(tree, inv)
	if err != nil {
		return err
	}
	metas, err := alphasfile.ParseServicesFromTree(tree)
	if err != nil {
		return err
	}
	protected := serviceSourceDirsFromMetas(metas)
	picks := args[1:]
	checkoutItems, err := planCheckoutServices(spec, ws, metas, picks, zordonHome)
	if err != nil {
		return err
	}
	if _, err := PlanWorkspaceChanges(spec, inv, protected); err != nil {
		return err
	}

	if err := ws.Create(); err != nil {
		return err
	}
	log.Info("zordon", "created workspace %q", name.Name())

	var unlockWS zlock.UnlockFunc
	releaseLock := func() {
		if unlockWS != nil {
			unlockWS()
			unlockWS = nil
		}
	}
	defer releaseLock()

	rollback := func(attempted []checkoutItem) {
		releaseLock()
		cleanupWorktrees(ctx, log, attempted)
		if rmErr := ws.Remove(); rmErr != nil {
			log.Warn("zordon", "rollback workspace %q failed: %v", name.Name(), rmErr)
		}
	}

	// Generated files land BEFORE the checkouts: an agent or a dev container
	// reads them the moment the directory exists, and while src/ is still
	// absent nothing can accidentally be written into a service's git tree.
	// Hold zordon.lock across both file execution and service checkouts so
	// concurrent `workspace rm` or `workspace apply` cannot race mid-create.
	if kc.IsSet() {
		var lockErr error
		unlockWS, lockErr = kc.ForWorkspace(inv.StateDir).TryLockZordon()
		if lockErr != nil {
			rollback(nil)
			return lockErr
		}
	}
	filePlan, execErr := PlanWorkspaceChanges(spec, inv, protected)
	if execErr == nil {
		execErr = ExecuteWorkspacePlan(filePlan, log, out, false)
	}
	if execErr != nil {
		rollback(nil)
		return execErr
	}

	// Materialize source checkouts. With no service args, every workspaceable
	// service gets a working tree (so the whole project is editable in this
	// workspace); pass names (optionally svc@rev) to scope it down.
	if len(checkoutItems) == 0 {
		if len(picks) == 0 {
			log.Info("zordon", "no workspaceable services (all run from $PATH); nothing to check out")
		}
	} else if attempted, _, err := executeCheckoutPlan(ctx, log, checkoutItems); err != nil {
		rollback(attempted)
		return err
	}
	if len(tree.LockChanges()) > 0 {
		lockedTree, err := loadWorkspaceTree(af, zordonHome, kc, false, pull)
		if err != nil {
			rollback(checkoutItems)
			return err
		}
		if changes := lockedTree.LockChanges(); len(changes) > 0 {
			formatWorkspaceLockChanges(out, changes, false)
			logLockChanges(log, changes)
		}
	}
	fmt.Fprintf(out, "workspace ready. Bring it up with:\n  cd %s && zordon start\n", ws.Dir())
	return nil
}

// applyTarget picks the workspace `workspace apply` acts on: the --workspace
// flag when given, otherwise whichever workspace the current directory is in.
//
// Deriving from cwd is not a convenience, it is the safe default. The
// documented way to work in a workspace is to cd into it, and main's directory
// is the project root — the developer's real repository. A plain `apply` that
// assumed main would rewrite tracked files from inside a workspace that was
// never touched.
func applyTarget(flag invocation.WorkspaceName, cwd string) (invocation.Workspace, error) {
	inv, err := invocation.NewInvocationState(cwd)
	if err != nil {
		return invocation.Workspace{}, err
	}
	if flag.IsSet() {
		return inv.Project().Workspace(flag), nil
	}
	name, err := inv.WorkspaceName()
	if err != nil {
		return invocation.Workspace{}, err
	}
	return inv.Project().Workspace(name), nil
}

// runWorkspaceApply re-renders the declared files for an existing workspace.
// It is also the only way the project root ("main") ever gets them: main is
// never created, so it has no create step to hang them off.
func runWorkspaceApply(log *zlog.Logger, out io.Writer, flag invocation.WorkspaceName, dryRun, showDiff, force, pull bool, zordonHome string, kc zlock.GlobalKeychain) error {
	cwd, err := zfs.Getwd()
	if err != nil {
		return err
	}
	ws, err := applyTarget(flag, cwd)
	if err != nil {
		return err
	}
	if !ws.IsMain() {
		dir, err := ws.Path()
		if err != nil {
			return err
		}
		if dir.Missing() {
			return fmt.Errorf("no such workspace %q; create it with: zordon workspace create %s", ws.Name().Name(), ws.Name().Name())
		}
		if err := verifyWorkspaceDirExactCase(ws); err != nil {
			return err
		}
	}
	spec, plan, err := applyWorkspaceWithOptions(log, out, ws, dryRun, showDiff, force, pull, zordonHome, kc)
	if err != nil {
		return err
	}
	if len(spec.Files) == 0 && !plan.HasChanges() {
		fmt.Fprintf(out, "no workspace files declared (add a top-level workspace { file ... } block)\n")
	}
	return nil
}

// renderWorkspaceFor resolves the workspace branch template WITHOUT fetching
// fragments or writing anything, for callers that only need branch names
// (`workspace service add`).
func renderWorkspaceFor(ws invocation.Workspace) (*alphasfile.WorkspaceSpec, error) {
	inv, err := ws.Invocation()
	if err != nil {
		return nil, err
	}
	return alphasfile.RenderWorkspaceBranch(ws.Project().Alphasfile(), inv)
}

// applyWorkspaceTo renders and writes the declared files for ws.
func applyWorkspaceTo(log *zlog.Logger, out io.Writer, ws invocation.Workspace, zordonHome string, kc zlock.GlobalKeychain) (*alphasfile.WorkspaceSpec, error) {
	spec, _, err := applyWorkspaceWithOptions(log, out, ws, false, false, false, false, zordonHome, kc)
	return spec, err
}

func applyWorkspaceWithOptions(log *zlog.Logger, out io.Writer, ws invocation.Workspace, dryRun, showDiff, force, pull bool, zordonHome string, kc zlock.GlobalKeychain) (*alphasfile.WorkspaceSpec, *WorkspacePlan, error) {
	inv, err := ws.Invocation()
	if err != nil {
		return nil, nil, err
	}
	if !dryRun && kc.IsSet() {
		unlock, err := kc.ForWorkspace(inv.StateDir).TryLockZordon()
		if err != nil {
			return nil, nil, err
		}
		defer unlock()
	}
	af := ws.Project().Alphasfile()
	// Always prevalidate with ReadOnlyLock first so a failed plan (conflict,
	// unmanaged file refusal, non-idempotent jq) never mutates zordon.lock.
	tree, err := loadWorkspaceTree(af, zordonHome, kc, true, pull)
	if err != nil {
		return nil, nil, err
	}
	spec, err := alphasfile.RenderWorkspaceFromTree(tree, inv)
	if err != nil {
		return nil, nil, err
	}
	metas, err := alphasfile.ParseServicesFromTree(tree)
	if err != nil {
		return nil, nil, err
	}
	plan, err := PlanWorkspaceChangesWith(spec, inv, serviceSourceDirsFromMetas(metas), PlanOptions{Force: force})
	if err != nil {
		return nil, nil, err
	}
	if dryRun {
		if changes := tree.LockChanges(); len(changes) > 0 {
			formatWorkspaceLockChanges(out, changes, true)
		}
		renderWorkspacePlan(plan, out, showDiff)
		return spec, plan, nil
	}
	if err := ExecuteWorkspacePlan(plan, log, out, showDiff); err != nil {
		return nil, nil, err
	}
	if len(tree.LockChanges()) > 0 {
		lockedTree, err := loadWorkspaceTree(af, zordonHome, kc, false, pull)
		if err != nil {
			return nil, nil, err
		}
		if changes := lockedTree.LockChanges(); len(changes) > 0 {
			formatWorkspaceLockChanges(out, changes, false)
			logLockChanges(log, changes)
		}
	}
	return spec, plan, nil
}

func formatWorkspaceLockChanges(out io.Writer, changes []alphasfile.LockChange, dryRun bool) {
	prefix := ""
	if dryRun {
		prefix = "[dry-run] "
	}
	for _, c := range changes {
		old := c.Old
		if old == "" {
			old = "(new)"
		}
		fmt.Fprintf(out, "%s%s@%s: %s -> %s\n", prefix, c.Repo, c.Ref, shortSHA(old), shortSHA(c.New))
	}
}

func loadWorkspaceTree(afPath, zordonHome string, kc zlock.GlobalKeychain, readOnlyLock, updateWorkspaceImports bool) (*alphasfile.Tree, error) {
	opts, err := loadOptions(zordonHome, kc, afPath, nil)
	if err != nil {
		return nil, err
	}
	opts.LoadWorkspaceImports = true
	opts.ReadOnlyLock = readOnlyLock
	opts.UpdateWorkspaceImports = updateWorkspaceImports
	return alphasfile.LoadTreeWith(afPath, opts)
}

// serviceSourceDirs lists the trees the services build from, so a generated
// file can be kept out of them. In main those are the developer's own
// directories, which no path convention can identify — only the manifest can.
// A checkout that is absent, git{} standing in, counts too: a file written
// there would conjure it, and the next start would build from it.
func serviceSourceDirs(afPath, zordonHome string, kc zlock.GlobalKeychain) ([]string, error) {
	metas, err := parseServices(zordonHome, kc, afPath)
	if err != nil {
		return nil, err
	}
	return serviceSourceDirsFromMetas(metas), nil
}

func serviceSourceDirsFromMetas(metas []*alphasfile.ServiceMeta) []string {
	var out []string
	for _, m := range metas {
		if m.Package == nil {
			continue
		}
		if src := cmp.Or(m.Package.Src, m.Package.SrcMissing); src != "" {
			out = append(out, src)
		}
	}
	return out
}

func runWorkspaceRm(log *zlog.Logger, args []string, force bool, kc zlock.GlobalKeychain) error {
	if len(args) < 1 {
		return errors.New("usage: zordon workspace rm [--force] <name>")
	}
	name, err := invocation.ParseWorkspaceName(args[0])
	if err != nil {
		return err
	}
	if name.IsMain() {
		return errors.New(`refusing to remove "main" (the project root)`)
	}
	proj, err := currentProject()
	if err != nil {
		return err
	}
	ws := proj.Workspace(name)
	dir, err := ws.Path()
	if err != nil {
		return err
	}
	if dir.Missing() {
		return fmt.Errorf("no such workspace %q", name.Name())
	}
	if err := verifyWorkspaceDirExactCase(ws); err != nil {
		return err
	}
	inv, err := ws.Invocation()
	if err != nil {
		return err
	}
	running, err := workspaceAlphaRunning(inv, kc)
	if err != nil {
		if !force {
			return fmt.Errorf("cannot verify whether workspace %q alpha is stopped (%w); run `zordon stop` inside %s first, or pass --force", name.Name(), err, dir.String())
		}
		log.Warn("zordon", "removing workspace %q despite control socket probe error (--force): %v", name.Name(), err)
	} else if running {
		if !force {
			return fmt.Errorf("workspace %q still has a running alpha; run `zordon stop` inside %s first, or pass --force", name.Name(), dir.String())
		}
		log.Warn("zordon", "removing workspace %q while its alpha is still running (--force)", name.Name())
	}
	if kc.IsSet() {
		unlock, lockErr := kc.ForWorkspace(inv.StateDir).TryLockZordon()
		if lockErr != nil {
			if !force {
				return fmt.Errorf("workspace %q is currently locked by another zordon operation (%w); wait for it to finish or pass --force", name.Name(), lockErr)
			}
			log.Warn("zordon", "removing workspace %q while locked by another zordon operation (--force): %v", name.Name(), lockErr)
		} else {
			unlock()
		}
	}
	if err := ws.Remove(); err != nil {
		return err
	}
	log.Info("zordon", "removed %s", dir.String())
	log.Info("zordon", "note: run `git worktree prune` in affected primaries to drop stale registrations")
	return nil
}

func verifyWorkspaceDirExactCase(ws invocation.Workspace) error {
	entries, err := zfs.ReadDir(ws.Project().WorkspacesDir())
	if err != nil {
		return nil
	}
	want := ws.Name().Name()
	for _, e := range entries {
		if e.Name() == want {
			return nil
		}
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), want) {
			return fmt.Errorf("workspace %q does not match on-disk directory %q; pass --workspace=%s", want, e.Name(), e.Name())
		}
	}
	return fmt.Errorf("no such workspace %q; create it with: zordon workspace create %s", want, want)
}

func workspaceAlphaRunning(inv *invocation.InvocationState, kc zlock.GlobalKeychain) (bool, error) {
	if kc.IsSet() && zfs.Exists(filepath.Join(inv.StateDir, "alpha.lock")) && kc.ForWorkspace(inv.StateDir).IsAlphaLockedBy(0) {
		return true, nil
	}
	for _, sock := range inv.SocketPaths() {
		fi, err := zfs.Lstat(sock)
		if err != nil {
			if zfs.IsMissingErr(err) {
				continue
			}
			return false, fmt.Errorf("inspect control socket %s: %w", sock, err)
		}
		if fi.Mode()&fs.ModeSocket == 0 {
			continue
		}
		c, err := control.Dial(sock, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return true, nil
		}
		if zfs.IsMissingErr(err) || errors.Is(err, syscall.ECONNREFUSED) {
			continue
		}
		return false, fmt.Errorf("probe control socket %s: %w", sock, err)
	}
	return false, nil
}

// runWorkspaceServiceAdd materializes additional service checkouts into an
// already-created workspace (`zordon workspace service add`). It reuses
// checkoutServices — the same machinery `create` uses — so an added service
// lands on the per-service branch and path `zordon start` expects.
func runWorkspaceServiceAdd(ctx context.Context, log *zlog.Logger, out io.Writer, name invocation.WorkspaceName, picks []string, zordonHome string, kc zlock.GlobalKeychain) error {
	if name.IsMain() {
		return errors.New(`"main" uses the live src tree in place — no per-service checkout; pass --workspace=<name>`)
	}
	if len(picks) == 0 {
		return errors.New("usage: zordon workspace service add --workspace=<name> --services=<service[@rev] ...>")
	}
	proj, err := currentProject()
	if err != nil {
		return err
	}
	ws := proj.Workspace(name)
	dir, err := ws.Path()
	if err != nil {
		return err
	}
	if dir.Missing() {
		return fmt.Errorf("no such workspace %q; create it with: zordon workspace create %s", name.Name(), name.Name())
	}
	// Render only: `service add` needs the branch template, but rewriting the
	// workspace's files is not part of adding a checkout — run
	// `zordon workspace apply` for that.
	spec, err := renderWorkspaceFor(ws)
	if err != nil {
		return err
	}
	if err := checkoutServices(ctx, log, spec, ws, picks, zordonHome, kc); err != nil {
		return err
	}
	fmt.Fprintf(out, "added %s to workspace %q\n", strings.Join(picks, ", "), name.Name())
	return nil
}

// checkoutTarget is one service a workspace pick checks out, at rev when
// the pick gave one.
type checkoutTarget struct {
	svc string
	rev zgit.Ref
}

// workspaceTargets resolves workspace picks to services. A pick names a
// service, module or package (see resolvePick); only a service may carry
// @rev. A module or package checks out its members that have a git or dir
// source, and is an error when none has.
func workspaceTargets(metas []*alphasfile.ServiceMeta, picks []string) ([]checkoutTarget, error) {
	all := metaPickables(metas)
	workspaceable := map[string]bool{}
	for _, m := range metas {
		workspaceable[m.Name] = m.Workspaceable()
	}
	var out []checkoutTarget
	seen := map[string]bool{}
	for _, raw := range picks {
		pick, rawRev, hasRev := strings.Cut(raw, "@")
		var rev zgit.Ref
		if hasRev {
			var err error
			rev, err = zgit.ParseRef(rawRev)
			if err != nil {
				return nil, fmt.Errorf("%q: %w", raw, err)
			}
		}
		sel, err := resolvePick(all, pick)
		switch {
		case errors.Is(err, errUnknownPick):
			return nil, fmt.Errorf("unknown service, component or package %q (%s)", pick, available(all))
		case err != nil:
			return nil, err
		case !sel.single && !rev.IsEmpty():
			return nil, fmt.Errorf("%q: a revision names one service's checkout; pick the services of %s one by one", raw, pick)
		}
		kept := 0
		for _, name := range sel.names {
			if !sel.single && !workspaceable[name] {
				continue
			}
			kept++
			if !seen[name] {
				seen[name] = true
				out = append(out, checkoutTarget{svc: name, rev: rev})
			}
		}
		if kept == 0 {
			return nil, fmt.Errorf("%q has no service with a git or dir source; nothing to check out", pick)
		}
	}
	return out, nil
}

// runWorkspaceServiceRm detaches one or more service checkouts from an
// existing workspace (`zordon workspace service rm`), removing the git
// worktree and its tree while leaving the rest of the workspace intact.
func runWorkspaceServiceRm(ctx context.Context, log *zlog.Logger, out io.Writer, name invocation.WorkspaceName, svcs []string, zordonHome string, kc zlock.GlobalKeychain) error {
	if name.IsMain() {
		return errors.New(`"main" uses the live src tree in place — no per-service checkout; pass --workspace=<name>`)
	}
	if len(svcs) == 0 {
		return errors.New("usage: zordon workspace service rm --workspace=<name> --services=<service ...>")
	}
	proj, err := currentProject()
	if err != nil {
		return err
	}
	ws := proj.Workspace(name)
	wsPath, err := ws.Path()
	if err != nil {
		return err
	}
	if wsPath.Missing() {
		return fmt.Errorf("no such workspace %q", name.Name())
	}
	dir := wsPath.String()
	srcDir, err := zfs.NewPathBuilder(dir, zfs.ConfinedRelative()).Build("src")
	if err != nil {
		return err
	}
	srcBuilder := zfs.NewPathBuilder(srcDir.String(), zfs.ConfinedRelative())
	af := ws.Project().Alphasfile()
	metas, err := parseServices(zordonHome, kc, af)
	if err != nil {
		return err
	}
	byName := make(map[string]*alphasfile.ServiceMeta, len(metas))
	for _, m := range metas {
		byName[m.Name] = m
	}
	runner := func(ctx context.Context, c *exec.Cmd) error {
		c.Stdout = os.Stderr // keep stdout clean
		c.Stderr = os.Stderr
		return c.Run()
	}
	type rmTarget struct {
		svc  string
		dest zfs.Path
	}
	var remove []rmTarget
	for _, pick := range svcs {
		sel, err := resolvePick(metaPickables(metas), pick)
		switch {
		case errors.Is(err, errUnknownPick):
			return fmt.Errorf("no service, component or package %q in %s", pick, af)
		case err != nil:
			return err
		case sel.single:
			svcName := sel.names[0]
			m := byName[svcName]
			if m == nil || m.Package == nil || !m.Workspaceable() {
				return fmt.Errorf("service %q has no git/dir primary; nothing to remove (it runs from $PATH)", svcName)
			}
			dest, err := srcBuilder.Build(filepath.FromSlash(svcName))
			if err != nil {
				return fmt.Errorf("%s: %w", svcName, err)
			}
			if !dest.Exists() {
				return fmt.Errorf("service %q is not checked out in workspace %q", svcName, name.Name())
			}
			remove = append(remove, rmTarget{svc: svcName, dest: dest})
			continue
		}
		n := len(remove)
		for _, svcName := range sel.names {
			m := byName[svcName]
			if m == nil || m.Package == nil || !m.Workspaceable() {
				continue
			}
			dest, err := srcBuilder.Build(filepath.FromSlash(svcName))
			if err != nil {
				return fmt.Errorf("%s: %w", svcName, err)
			}
			if dest.Exists() {
				remove = append(remove, rmTarget{svc: svcName, dest: dest})
			}
		}
		if len(remove) == n {
			return fmt.Errorf("no service of %q is checked out in workspace %q", pick, name.Name())
		}
	}
	for _, item := range remove {
		m := byName[item.svc]
		if m == nil || m.Package == nil || !m.Workspaceable() {
			return fmt.Errorf("service %q has no git/dir primary; nothing to remove (it runs from $PATH)", item.svc)
		}
		dest := item.dest.String()
		var repo zgit.Repo
		if m.Package.Src == "" && m.Package.Git != "" {
			repo, err = zgit.ParseRepo(m.Package.Git)
			if err != nil {
				return fmt.Errorf("%s: %w", item.svc, err)
			}
		}
		ref, err := zgit.ParseOptionalRef(m.Ref())
		if err != nil {
			return fmt.Errorf("%s: %w", item.svc, err)
		}
		p, err := source.NewPrimary(zordonHome, repo, m.Package.Src, ref, zgit.Sparse{})
		if err != nil {
			return fmt.Errorf("%s: %w", item.svc, err)
		}
		log.Info("zordon", "%s: git worktree remove %s", item.svc, dest)
		if err := p.RemoveWorktree(ctx, dest, runner); err != nil {
			return fmt.Errorf("%s: %w", item.svc, err)
		}
	}
	fmt.Fprintf(out, "removed %s from workspace %q\n", strings.Join(svcs, ", "), name.Name())
	return nil
}

// checkoutServices materializes a git worktree under
// <wsdir>/src/<svc> for each picked service ("svc" or "svc@rev"). For a
// `dir` primary it `git worktree add`s from the user's repo; for a `git`
// primary it bare-clones into ~/.zordon/src on first use, then worktree-adds
// from that. The dest path and per-service branch match exactly what alpha
// resolves at `zordon start` — both come from the same
// `workspace { branch }` template — so start reuses these checkouts (and
// monorepo services sharing one primary don't collide on a shared branch).
func checkoutServices(ctx context.Context, log *zlog.Logger, spec *alphasfile.WorkspaceSpec, ws invocation.Workspace, picks []string, zordonHome string, kc zlock.GlobalKeychain) error {
	metas, err := parseServices(zordonHome, kc, ws.Project().Alphasfile())
	if err != nil {
		return err
	}
	items, err := planCheckoutServices(spec, ws, metas, picks, zordonHome)
	if err != nil {
		return err
	}
	if len(items) == 0 && len(picks) == 0 {
		log.Info("zordon", "no workspaceable services (all run from $PATH); nothing to check out")
		return nil
	}
	_, failed, err := executeCheckoutPlan(ctx, log, items)
	if err != nil {
		if failed != nil {
			cleanupWorktrees(ctx, log, []checkoutItem{*failed})
		}
		return err
	}
	return nil
}

type checkoutItem struct {
	svc     string
	ref     zgit.Ref
	branch  zgit.Branch
	dest    string
	primary source.Primary
}

func planCheckoutServices(spec *alphasfile.WorkspaceSpec, ws invocation.Workspace, metas []*alphasfile.ServiceMeta, picks []string, zordonHome string) ([]checkoutItem, error) {
	wsPath, err := ws.Path()
	if err != nil {
		return nil, err
	}
	srcDir, err := zfs.NewPathBuilder(wsPath.String(), zfs.ConfinedRelative()).Build("src")
	if err != nil {
		return nil, err
	}
	srcBuilder := zfs.NewPathBuilder(srcDir.String(), zfs.ConfinedRelative())
	byName := make(map[string]*alphasfile.ServiceMeta, len(metas))
	for _, m := range metas {
		byName[m.Name] = m
	}
	// Rendering every branch up front also validates the template: a
	// collision surfaces here, before the first worktree exists, rather than
	// as a git failure partway through.
	branches, err := spec.BranchesFor(metas)
	if err != nil {
		return nil, err
	}
	var targets []checkoutTarget
	if len(picks) > 0 {
		if targets, err = workspaceTargets(metas, picks); err != nil {
			return nil, err
		}
	} else {
		// No args ⇒ every workspaceable service gets a checkout.
		for _, m := range metas {
			if m.Workspaceable() {
				targets = append(targets, checkoutTarget{svc: m.Name})
			}
		}
		if len(targets) == 0 {
			return nil, nil
		}
	}
	af := ws.Project().Alphasfile()
	items := make([]checkoutItem, len(targets))
	for i, target := range targets {
		destPath, err := srcBuilder.Build(filepath.FromSlash(target.svc))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target.svc, err)
		}
		svc, rev := target.svc, target.rev
		m := byName[svc]
		if m == nil {
			return nil, fmt.Errorf("no service %q in %s", svc, af)
		}
		if !m.Workspaceable() {
			return nil, fmt.Errorf("service %q has no git/dir primary; nothing to check out (it runs from $PATH)", svc)
		}
		ref, err := zgit.ParseOptionalRef(m.Ref())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", svc, err)
		}
		if !rev.IsEmpty() {
			ref = rev
		}
		var repo zgit.Repo
		if m.Package.Src == "" && m.Package.Git != "" {
			repo, err = zgit.ParseRepo(m.Package.Git)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", svc, err)
			}
		}
		var sparse zgit.Sparse
		if m.Package.Workspace != nil {
			sparse, err = zgit.ParseSparse(m.Package.Workspace.Sparse)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", svc, err)
			}
		}
		p, err := source.NewPrimary(zordonHome, repo, m.Package.Src, ref, sparse)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", svc, err)
		}
		items[i] = checkoutItem{
			svc:     svc,
			ref:     ref,
			branch:  branches[svc],
			dest:    destPath.String(),
			primary: p,
		}
	}
	return items, nil
}

func executeCheckoutPlan(ctx context.Context, log *zlog.Logger, items []checkoutItem) ([]checkoutItem, *checkoutItem, error) {
	runner := func(ctx context.Context, c *exec.Cmd) error {
		c.Stdout = os.Stderr // keep stdout clean
		c.Stderr = os.Stderr
		return c.Run()
	}
	attempted := make([]checkoutItem, 0, len(items))
	for _, item := range items {
		log.Info("zordon", "%s: ensuring primary (%s)", item.svc, item.primary.Kind())
		if err := item.primary.Ensure(ctx, runner); err != nil {
			return attempted, nil, fmt.Errorf("%s: ensure primary: %w", item.svc, err)
		}
		// Track before AddWorktree so a mid-checkout failure while the worktree
		// is still locked is included in rollback cleanup.
		attempted = append(attempted, item)
		refMsg := item.ref.String()
		if refMsg == "" {
			refMsg = "HEAD"
		}
		log.Info("zordon", "%s: git worktree add %s @ %s (branch %s)", item.svc, item.dest, refMsg, item.branch.String())
		warn, err := item.primary.AddWorktree(ctx, item.dest, item.branch, runner)
		if err != nil {
			failed := item
			return attempted, &failed, fmt.Errorf("%s: %w", item.svc, err)
		}
		if warn != "" {
			log.Warn("zordon", "%s: %s", item.svc, warn)
		}
	}
	return attempted, nil, nil
}

func cleanupWorktrees(ctx context.Context, log *zlog.Logger, items []checkoutItem) {
	if len(items) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	quietRunner := func(ctx context.Context, c *exec.Cmd) error {
		c.Stdout = io.Discard
		c.Stderr = io.Discard
		return c.Run()
	}
	for _, item := range slices.Backward(items) {
		if err := item.primary.RemoveWorktree(cleanupCtx, item.dest, quietRunner); err != nil {
			log.Warn("zordon", "rollback worktree %s failed: %v", item.svc, err)
		}
	}
}
