// Package source owns the "where does a service's code live" question.
//
// A service has a *primary* repository — either zordon-owned (`git`,
// bare-cloned under ~/.zordon/src) or user-owned (`dir`, an existing git
// checkout zordon never writes to). Every invocation gets its own working
// tree via `git worktree add` from that primary, so parallel invocations
// (workspaces) are isolated. Services with neither git nor dir (a crates.io
// crate, a prebuilt binary on $PATH) have no primary and are not
// workspaceable.
package source

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

type Kind string

const (
	KindNone Kind = ""    // crate / prebuilt — not workspaceable
	KindGit  Kind = "git" // zordon-owned bare primary
	KindDir  Kind = "dir" // user-owned repo primary
)

// Runner abstracts how a caller captures exec.Cmd output (e.g. piping into
// a per-service log stream). It must Start and Wait the command.
type Runner func(ctx context.Context, cmd *exec.Cmd) error

// Primary identifies a service's validated source of truth. Fields are
// unexported so callers must construct a Primary through NewPrimary.
type Primary struct {
	kind       Kind
	repo       zgit.Repo
	dir        zfs.Path
	ref        zgit.Ref
	sparse     zgit.Sparse
	zordonHome string
}

// NewPrimary builds a Primary from validated git/dir/ref/sparse values. dir
// wins over repo, as a service's local checkout does over the git source it
// falls back to; both empty yields KindNone (not workspaceable).
func NewPrimary(zordonHome string, repo zgit.Repo, dir string, ref zgit.Ref, sparse zgit.Sparse) (Primary, error) {
	switch {
	case dir != "":
		userPath, err := zfs.NewPathBuilder("", zfs.UserPath()).Build(dir)
		if err != nil {
			return Primary{}, err
		}
		abs, err := filepath.Abs(userPath.String())
		if err != nil {
			return Primary{}, err
		}
		absPath, err := zfs.NewPathBuilder("", zfs.RequireNonEmpty()).Build(abs)
		if err != nil {
			return Primary{}, err
		}
		return Primary{
			kind:       KindDir,
			dir:        absPath,
			ref:        ref,
			sparse:     sparse,
			zordonHome: zordonHome,
		}, nil
	case !repo.IsZero():
		if _, err := repo.BarePath(zordonHome); err != nil {
			return Primary{}, err
		}
		return Primary{
			kind:       KindGit,
			repo:       repo,
			ref:        ref,
			sparse:     sparse,
			zordonHome: zordonHome,
		}, nil
	default:
		return Primary{
			kind:       KindNone,
			ref:        ref,
			sparse:     sparse,
			zordonHome: zordonHome,
		}, nil
	}
}

func (p Primary) Kind() Kind { return p.kind }

func (p Primary) Repo() zgit.Repo { return p.repo }

func (p Primary) Dir() zfs.Path { return p.dir }

func (p Primary) Ref() zgit.Ref { return p.ref }

func (p Primary) Sparse() zgit.Sparse { return p.sparse }

// Workspaceable reports whether this service can get a git worktree.
func (p Primary) Workspaceable() bool { return p.kind == KindGit || p.kind == KindDir }

// BarePath returns where the zordon-owned bare primary lives (KindGit only).
// Panics if p is not a valid confined KindGit primary.
func (p Primary) BarePath() string {
	if p.kind != KindGit {
		panic(fmt.Sprintf("source.BarePath: requires KindGit, got %q", p.kind))
	}
	path, err := p.repo.BarePath(p.zordonHome)
	if err != nil {
		panic(fmt.Sprintf("source.BarePath: %v", err))
	}
	return path.String()
}

// Ensure makes the primary available. KindGit: bare-clone on first use,
// otherwise fetch all refs. KindDir: assert it's a git repo. KindNone: noop.
//
// The bare clone is a partial clone (--filter=blob:none): all refs and
// commit metadata are downloaded so any branch/tag/rev resolves, but blob
// content is fetched lazily on first checkout.
func (p Primary) Ensure(ctx context.Context, run Runner) error {
	if run == nil {
		return errors.New("source.Ensure: nil runner")
	}
	switch p.kind {
	case KindNone:
		return nil
	case KindDir:
		dir := p.dir.String()
		if err := run(ctx, exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--git-dir")); err != nil {
			return fmt.Errorf("dir primary %s is not a git repo: %w", dir, err)
		}
		return nil
	case KindGit:
		bare := p.BarePath()
		needClone := false
		bareInfo, err := zfs.Stat(bare)
		switch {
		case zfs.IsMissingErr(err):
			needClone = true
		case err != nil:
			return err
		case !bareInfo.IsDir():
			return fmt.Errorf("bare primary %s is not a directory", bare)
		default:
			// Legacy bare repos were created with --depth=1 (only the default
			// branch's HEAD), so tags failed to resolve. Wipe and re-clone as a
			// partial clone (metadata-only, blobs lazy on first checkout).
			if out, _ := exec.CommandContext(ctx, "git", "-C", bare,
				"rev-parse", "--is-shallow-repository").Output(); strings.TrimSpace(string(out)) == "true" {
				if err := zfs.RemoveTree(bare); err != nil {
					return fmt.Errorf("remove stale shallow bare %s: %w", bare, err)
				}
				needClone = true
			}
		}
		if needClone {
			if err := zfs.EnsureDir(filepath.Dir(bare)); err != nil {
				return fmt.Errorf("mkdir bare parent: %w", err)
			}
			if err := run(ctx, exec.CommandContext(ctx, "git", "clone",
				"--bare", "--filter=blob:none", p.repo.CloneURL(), bare)); err != nil {
				return fmt.Errorf("git clone --bare: %w", err)
			}
			return nil
		}
		if err := run(ctx, exec.CommandContext(ctx, "git", "-C", bare, "fetch",
			"--force", "origin",
			"+refs/heads/*:refs/heads/*",
			"+refs/tags/*:refs/tags/*")); err != nil {
			return fmt.Errorf("git fetch bare: %w", err)
		}
		return nil
	}
	return fmt.Errorf("unknown primary kind %q", p.kind)
}

// AddWorktree materializes an editable working tree at dest on branch,
// starting from p.Ref() (or the primary's HEAD). It never force-overwrites
// existing content it does not own: a clean worktree on branch is reused
// silently; our own interrupted init is rebuilt; any other existing content is
// reused in place with a warning. Panics if branch is zero.
func (p Primary) AddWorktree(ctx context.Context, dest string, branch zgit.Branch, run Runner) (string, error) {
	if branch.IsZero() {
		panic("source.AddWorktree: requires non-zero branch")
	}
	if !p.Workspaceable() {
		return "", fmt.Errorf("service has no git/dir primary; not workspaceable")
	}
	if run == nil {
		return "", errors.New("source.AddWorktree: nil runner")
	}
	branchName := branch.String()
	gitDir := p.primaryPath()
	switch state, reason := p.inspectDest(ctx, dest, branchName); state {
	case destCanonical:
		return "", nil
	case destForeign:
		return fmt.Sprintf("checkout at %s reused as-is — %s; zordon did not overwrite it. "+
			"Remove or move it aside for a clean worktree on %s.", dest, reason, branchName), nil
	case destEmpty, destOurInterrupted:
	}
	if err := zfs.EnsureDir(filepath.Dir(dest)); err != nil {
		return "", fmt.Errorf("mkdir worktree parent: %w", err)
	}
	start := p.ref.String()
	if start == "" {
		start = "HEAD"
	}

	// Reclaim a leftover registration of branch before re-adding (e.g. a setup
	// killed mid-init leaves a locked entry blocking prune and add -B).
	if regPath, registered := branchWorktreePath(ctx, gitDir, branchName); registered {
		if samePath(regPath, dest) {
			_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gitDir, "worktree", "unlock", "--", dest))
			_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gitDir, "worktree", "remove", "--force", "--", dest))
		}
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gitDir, "worktree", "prune"))
		if other, still := branchWorktreePath(ctx, gitDir, branchName); still {
			return "", fmt.Errorf("branch %q is already checked out at %s; "+
				"remove that worktree first (e.g. `zordon workspace rm`) or point this one elsewhere",
				branchName, other)
		}
	}

	// Create locked and unchecked-out; `--reason` is omitted for git < 2.34 compatibility.
	args := []string{"-C", gitDir, "worktree", "add", "--lock", "--no-checkout", "--force", "-B", branchName, dest, start}
	if err := run(ctx, exec.CommandContext(ctx, "git", args...)); err != nil {
		return "", fmt.Errorf("git worktree add: %w", err)
	}

	if !p.sparse.IsEmpty() {
		if err := run(ctx, exec.CommandContext(ctx, "git", "-C", dest, "sparse-checkout", "init")); err != nil {
			return "", fmt.Errorf("git sparse-checkout init: %w", err)
		}
		sparseArgs := append([]string{"-C", dest, "sparse-checkout", "set", "--"}, p.sparse.Paths()...)
		if err := run(ctx, exec.CommandContext(ctx, "git", sparseArgs...)); err != nil {
			return "", fmt.Errorf("git sparse-checkout set: %w", err)
		}
	}

	if err := run(ctx, exec.CommandContext(ctx, "git", "-C", dest, "checkout", branchName)); err != nil {
		return "", fmt.Errorf("git checkout: %w", err)
	}

	if err := run(ctx, exec.CommandContext(ctx, "git", "-C", gitDir, "worktree", "unlock", "--", dest)); err != nil {
		return "", fmt.Errorf("git worktree unlock: %w", err)
	}
	return "", nil
}

// Clone materializes a third-party (unpicked git-source) service at dest by
// cloning its primary directly and checking it out detached at ref (or HEAD
// when ref is empty).
func (p Primary) Clone(ctx context.Context, dest string, ref zgit.Ref, run Runner) error {
	if !p.Workspaceable() {
		return fmt.Errorf("source.Clone: service has no git/dir primary; nothing to clone")
	}
	if run == nil {
		return errors.New("source.Clone: nil runner")
	}
	want := ref.String()
	if want == "" {
		want = "HEAD"
	}
	if cur, ok := readCloneRef(dest); ok && cur == want {
		return nil
	}
	if err := p.clearStaleCheckout(ctx, dest, run); err != nil {
		return err
	}
	if err := zfs.EnsureDir(filepath.Dir(dest)); err != nil {
		return fmt.Errorf("mkdir checkout parent: %w", err)
	}
	if err := run(ctx, exec.CommandContext(ctx, "git", "clone",
		"--filter=blob:none", "--no-checkout", p.cloneSource(), dest)); err != nil {
		return fmt.Errorf("git clone: %w", err)
	}
	if !p.sparse.IsEmpty() {
		if err := run(ctx, exec.CommandContext(ctx, "git", "-C", dest, "sparse-checkout", "init")); err != nil {
			return fmt.Errorf("git sparse-checkout init: %w", err)
		}
		sparseArgs := append([]string{"-C", dest, "sparse-checkout", "set", "--"}, p.sparse.Paths()...)
		if err := run(ctx, exec.CommandContext(ctx, "git", sparseArgs...)); err != nil {
			return fmt.Errorf("git sparse-checkout set: %w", err)
		}
	}
	if err := run(ctx, exec.CommandContext(ctx, "git", "-C", dest, "checkout", "--detach", want)); err != nil {
		return fmt.Errorf("git checkout: %w", err)
	}
	if err := zfs.AtomicWrite(filepath.Join(dest, ".git", cloneRefFile), []byte(want)); err != nil {
		return fmt.Errorf("write clone sentinel: %w", err)
	}
	return nil
}

// RemoveWorktree unlocks, detaches, and deletes a worktree from its primary.
func (p Primary) RemoveWorktree(ctx context.Context, dest string, run Runner) error {
	if run == nil {
		return errors.New("source.RemoveWorktree: nil runner")
	}
	gd := p.primaryPath()
	if gd != "" {
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gd, "worktree", "unlock", "--", dest))
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gd, "worktree", "remove", "--force", "--", dest))
	}
	err := zfs.RemoveTree(dest)
	if gd != "" {
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gd, "worktree", "prune"))
	}
	return err
}

// cloneRefFile is the completion sentinel Clone drops inside a finished
// clone's .git dir, recording the ref the tree was checked out at.
const cloneRefFile = "zordon-clone-ref"

type destState int

const (
	destEmpty destState = iota
	destCanonical
	destOurInterrupted
	destForeign
)

func (p Primary) cloneSource() string {
	switch p.kind {
	case KindGit:
		return p.repo.CloneURL()
	case KindDir:
		return p.dir.String()
	}
	return ""
}

func (p Primary) primaryPath() string {
	switch p.kind {
	case KindGit:
		return p.BarePath()
	case KindDir:
		return p.dir.String()
	}
	return ""
}

func (p Primary) displayName() string {
	switch p.kind {
	case KindGit:
		return p.repo.String()
	case KindDir:
		return p.dir.String()
	}
	return ""
}

func (p Primary) inspectDest(ctx context.Context, dest, branch string) (destState, string) {
	lfi, err := zfs.Lstat(dest)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return destEmpty, ""
		}
		return destForeign, fmt.Sprintf("could not inspect path: %v", err)
	}
	if !lfi.IsDir() {
		return destForeign, "it is not a directory"
	}
	entries, err := zfs.ReadDir(dest)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return destEmpty, ""
		}
		return destForeign, fmt.Sprintf("could not read directory: %v", err)
	}
	if len(entries) == 0 {
		return destEmpty, ""
	}
	if worktreeHealthy(ctx, dest, branch) {
		return destCanonical, ""
	}
	if p.isOurInterruptedInit(ctx, dest) {
		return destOurInterrupted, ""
	}
	return destForeign, p.foreignReason(ctx, dest, branch)
}

func (p Primary) isOurInterruptedInit(ctx context.Context, dest string) bool {
	adminDir, ok := worktreeAdminDir(ctx, dest)
	if !ok || !p.ownsAdminDir(ctx, adminDir) {
		return false
	}
	info, err := zfs.Stat(filepath.Join(adminDir, "locked"))
	return err == nil && info.Mode().IsRegular()
}

func (p Primary) foreignReason(ctx context.Context, dest, branch string) string {
	adminDir, ok := worktreeAdminDir(ctx, dest)
	if !ok {
		return "it is not a git worktree (plain files, or a foreign checkout)"
	}
	if !p.ownsAdminDir(ctx, adminDir) {
		return "it is a checkout of a different repository"
	}
	if back, err := zfs.Read(filepath.Join(adminDir, "gitdir")); err != nil ||
		!samePath(strings.TrimSpace(string(back)), filepath.Join(dest, ".git")) {
		return "its git wiring is inconsistent (cross-linked to another workspace's checkout)"
	}
	switch head := headBranchRef(adminDir); head {
	case branch:
		return "it is in an unexpected state"
	case "":
		return "it is on a detached commit, not branch " + branch
	default:
		return "it is on branch " + head + ", not " + branch
	}
}

func (p Primary) ownsAdminDir(ctx context.Context, adminDir string) bool {
	out, err := exec.CommandContext(ctx, "git", "-C", p.primaryPath(), "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return false
	}
	return samePath(filepath.Dir(adminDir), filepath.Join(strings.TrimSpace(string(out)), "worktrees"))
}

func (p Primary) clearStaleCheckout(ctx context.Context, dest string, run Runner) error {
	if gd := p.primaryPath(); zfs.Exists(gd) {
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gd, "worktree", "remove", "--force", "--", dest))
		_ = run(ctx, exec.CommandContext(ctx, "git", "-C", gd, "worktree", "prune"))
	}
	if err := zfs.RemoveTree(dest); err != nil {
		return fmt.Errorf("clear stale checkout %s: %w", dest, err)
	}
	return nil
}

func branchWorktreePath(ctx context.Context, gitDir, branch string) (string, bool) {
	out, err := exec.CommandContext(ctx, "git", "-C", gitDir, "worktree", "list", "--porcelain").Output()
	if err != nil {
		return "", false
	}
	want := "branch refs/heads/" + branch
	var cur string
	for line := range strings.SplitSeq(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			cur = strings.TrimPrefix(line, "worktree ")
		case line == want && cur != "":
			return cur, true
		}
	}
	return "", false
}

// worktreeHealthy reads admin files directly rather than porcelain columns
// because `git worktree list --porcelain` locked/HEAD columns require git >= 2.36.
func worktreeHealthy(ctx context.Context, dest, branch string) bool {
	out, err := exec.CommandContext(ctx, "git", "-C", dest, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return false
	}
	adminDir := strings.TrimSpace(string(out))
	if filepath.Base(filepath.Dir(adminDir)) != "worktrees" {
		return false
	}
	if _, err := zfs.Stat(filepath.Join(adminDir, "locked")); !zfs.IsMissingErr(err) {
		return false
	}
	back, err := zfs.Read(filepath.Join(adminDir, "gitdir"))
	if err != nil || !samePath(strings.TrimSpace(string(back)), filepath.Join(dest, ".git")) {
		return false
	}
	head, err := zfs.Read(filepath.Join(adminDir, "HEAD"))
	if err != nil || strings.TrimSpace(string(head)) != "ref: refs/heads/"+branch {
		return false
	}
	return true
}

func samePath(a, b string) bool {
	return normPath(a) == normPath(b)
}

func normPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func worktreeAdminDir(ctx context.Context, dest string) (string, bool) {
	out, err := exec.CommandContext(ctx, "git", "-C", dest, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

func headBranchRef(adminDir string) string {
	b, err := zfs.Read(filepath.Join(adminDir, "HEAD"))
	if err != nil {
		return ""
	}
	const p = "ref: refs/heads/"
	if s := strings.TrimSpace(string(b)); strings.HasPrefix(s, p) {
		return strings.TrimPrefix(s, p)
	}
	return ""
}

func readCloneRef(dest string) (string, bool) {
	b, err := zfs.Read(filepath.Join(dest, ".git", cloneRefFile))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}
