package source

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/ztest"
)

func TestMonorepoPerServiceBranches(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q",
		"--allow-empty", "-m", "init")

	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind() != KindDir {
		t.Fatalf("kind=%q", p.Kind())
	}
	ctx := t.Context()
	wt := t.TempDir()

	for _, svc := range []string{"svc-a", "svc-b"} {
		dest := filepath.Join(wt, "src", svc)
		if _, err := p.AddWorktree(ctx, dest, mustBranch(t, "zordon/main/"+svc), run); err != nil {
			t.Fatalf("monorepo workspace %s: %v", svc, err)
		}
		if !zfs.Exists(filepath.Join(dest, ".git")) {
			t.Fatalf("workspace %s not materialized", svc)
		}
	}

	_, err = p.AddWorktree(ctx, filepath.Join(wt, "elsewhere"), mustBranch(t, "zordon/main/svc-a"), run)
	if err == nil || !strings.Contains(err.Error(), "already checked out") {
		t.Fatalf("want already-checked-out error for reused branch, got %v", err)
	}
}

func TestPrimary_AddWorktree_respectsUserBranchSwitch(t *testing.T) {
	repo := commitFileRepo(t, "app/main.go", "package app\n")
	git(t, repo, "branch", "mine")
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dest := filepath.Join(t.TempDir(), "src", "app")
	branch := mustBranch(t, "zordon/feature/app")
	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("first AddWorktree: %v", err)
	}

	git(t, dest, "checkout", "-q", "mine")
	edit := filepath.Join(dest, "app", "main.go")
	if err := zfs.AtomicWrite(edit, []byte("package app // WIP\n")); err != nil {
		t.Fatal(err)
	}

	warn, err := p.AddWorktree(ctx, dest, branch, run)
	if err != nil {
		t.Fatalf("second AddWorktree must not error over the user's checkout: %v", err)
	}
	if warn == "" || !strings.Contains(warn, "mine") {
		t.Errorf("want a warning naming branch %q; got %q", "mine", warn)
	}
	if got := currentBranch(t, dest); got != "mine" {
		t.Errorf("checkout was reset to %q; user's branch %q must be preserved", got, "mine")
	}
	if b, _ := zfs.Read(edit); !strings.Contains(string(b), "WIP") {
		t.Error("uncommitted edit was lost — AddWorktree overwrote the user's tree")
	}
}

func TestPrimary_AddWorktree_respectsPlainDirectory(t *testing.T) {
	p, err := NewPrimary("", zgit.Repo{}, commitFileRepo(t, "app/main.go", "package app\n"), zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "src", "app")
	if err := zfs.EnsureDir(dest); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dest, "notes.txt")
	if err := zfs.AtomicWrite(keep, []byte("my notes\n")); err != nil {
		t.Fatal(err)
	}
	warn, err := p.AddWorktree(t.Context(), dest, mustBranch(t, "zordon/feature/app"), run)
	if err != nil {
		t.Fatalf("AddWorktree over a plain dir must not error: %v", err)
	}
	if warn == "" {
		t.Error("want a warning that existing content was reused as-is")
	}
	if !zfs.Exists(keep) {
		t.Error("plain-directory content was deleted — must be preserved")
	}
}

func TestPrimary_AddWorktree_rebuildsInterruptedSparseCheckout(t *testing.T) {
	repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")

	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dest := filepath.Join(t.TempDir(), "src", "app")
	src := filepath.Join(dest, "pkg", "app", "main.go")
	branch := mustBranch(t, "zordon/main/app")

	killed := func(ctx context.Context, c *exec.Cmd) error {
		if slices.Contains(c.Args, "sparse-checkout") && slices.Contains(c.Args, "init") {
			return errors.New("simulated failfast kill mid-setup")
		}
		return c.Run()
	}
	if _, err := p.AddWorktree(ctx, dest, branch, killed); err == nil {
		t.Fatal("interrupted setup: want error from AddWorktree, got nil")
	}
	if !zfs.Exists(filepath.Join(dest, ".git")) {
		t.Fatal("interrupted setup should still leave dest/.git")
	}
	if !zfs.Missing(src) {
		t.Fatalf("interrupted setup should leave source absent: %s", src)
	}

	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("second AddWorktree: %v", err)
	}
	if !zfs.Exists(src) {
		t.Fatalf("worktree not healed: %s still missing after reuse", src)
	}
}

func TestPrimary_AddWorktree_reusesCompletedWorktree(t *testing.T) {
	repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dest := filepath.Join(t.TempDir(), "src", "app")
	branch := mustBranch(t, "zordon/main/app")

	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("first AddWorktree: %v", err)
	}
	if !worktreeHealthy(ctx, dest, branch.String()) {
		t.Fatal("completed worktree is not healthy (should be unlocked and on its branch)")
	}

	sentinel := filepath.Join(dest, "sentinel")
	if err := zfs.AtomicWrite(sentinel, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("second AddWorktree: %v", err)
	}
	if !zfs.Exists(sentinel) {
		t.Fatal("healthy worktree was rebuilt, not reused (sentinel gone)")
	}
}

func TestPrimary_AddWorktree_rebuildsLockedWorktree(t *testing.T) {
	repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dest := filepath.Join(t.TempDir(), "src", "app")
	branch := mustBranch(t, "zordon/main/app")

	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("first AddWorktree: %v", err)
	}
	sentinel := filepath.Join(dest, "sentinel")
	if err := zfs.AtomicWrite(sentinel, []byte("x")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "worktree", "lock", dest)

	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("second AddWorktree: %v", err)
	}
	if zfs.Exists(sentinel) {
		t.Fatal("locked worktree was reused, not rebuilt (sentinel survived)")
	}
	if !zfs.Exists(filepath.Join(dest, "pkg", "app", "main.go")) {
		t.Fatal("rebuilt worktree is missing its source")
	}
}

func TestPrimary_AddWorktree_reclaimsOrphanedLockedRegistration(t *testing.T) {
	repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	dest := filepath.Join(t.TempDir(), "app")
	src := filepath.Join(dest, "pkg", "app", "main.go")
	branch := mustBranch(t, "zordon/main/app")

	git(t, repo, "worktree", "add", "--lock",
		"--no-checkout", "--force", "-B", branch.String(), dest, "HEAD")
	if err := zfs.RemoveTree(dest); err != nil {
		t.Fatal(err)
	}

	if _, err := p.AddWorktree(ctx, dest, branch, run); err != nil {
		t.Fatalf("AddWorktree over orphaned locked registration: %v", err)
	}
	if !zfs.Exists(src) {
		t.Fatalf("worktree not rebuilt: %s missing", src)
	}
}

func run(_ context.Context, c *exec.Cmd) error { return c.Run() }

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	ztest.AssertSystem(t)
	c := exec.Command("git", args...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func currentBranch(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func commitFileRepo(t *testing.T, rel, content string) string {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	full := filepath.Join(repo, rel)
	if err := zfs.EnsureDir(filepath.Dir(full)); err != nil {
		t.Fatal(err)
	}
	if err := zfs.AtomicWrite(full, []byte(content)); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "add", "-A")
	git(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")
	return repo
}
