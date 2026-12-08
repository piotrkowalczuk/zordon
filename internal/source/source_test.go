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
)

func TestNewPrimary_rejectsLeadingDashRef(t *testing.T) {
	dir := t.TempDir()
	badRefs := []string{"--upload-pack=evil", "-b", "-x", "-"}

	for _, ref := range badRefs {
		t.Run("git/"+ref, func(t *testing.T) {
			if _, err := NewPrimary("", "github.com/acme/app", "", ref, nil); err == nil {
				t.Fatalf("NewPrimary(git, ref=%q) succeeded, want error", ref)
			}
		})
		t.Run("dir/"+ref, func(t *testing.T) {
			if _, err := NewPrimary("", "", dir, ref, nil); err == nil {
				t.Fatalf("NewPrimary(dir, ref=%q) succeeded, want error", ref)
			}
		})
		t.Run("none/"+ref, func(t *testing.T) {
			if _, err := NewPrimary("", "", "", ref, nil); err == nil {
				t.Fatalf("NewPrimary(none, ref=%q) succeeded, want error", ref)
			}
		})
	}
}

func TestPrimary_AddWorktree_rejectsLeadingDashRef(t *testing.T) {
	repo := t.TempDir()
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}

	cases := map[string]struct {
		ref    string
		branch string
	}{
		"ref upload-pack": {ref: "--upload-pack=evil", branch: "zordon/feat/app"},
		"ref short flag":  {ref: "-b", branch: "zordon/feat/app"},
		"branch flag":     {ref: "", branch: "-b"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := Primary{Kind: KindDir, Repo: repo, Ref: c.ref}
			dest := filepath.Join(t.TempDir(), "src", "app")
			if _, err := p.AddWorktree(t.Context(), dest, c.branch, failRunner); err == nil {
				t.Fatalf("AddWorktree(ref=%q, branch=%q) succeeded, want error", c.ref, c.branch)
			}
		})
	}
}

func TestPrimary_Clone_rejectsLeadingDashRef(t *testing.T) {
	repo := t.TempDir()
	p := Primary{Kind: KindDir, Repo: repo}
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}

	for _, ref := range []string{"--upload-pack=evil", "-b", "-"} {
		t.Run(ref, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "src", "app")
			if err := p.Clone(t.Context(), dest, ref, failRunner); err == nil {
				t.Fatalf("Clone(ref=%q) succeeded, want error", ref)
			}
		})
	}
}

func TestPrimary_RemoveWorktree_cleansLockedWorktree(t *testing.T) {
	t.Run("locked worktree created with --lock", func(t *testing.T) {
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p := mustDirPrimary(t, repo, "")
		dest := filepath.Join(t.TempDir(), "src", "app")

		git(t, repo, "worktree", "add", "--lock", "--no-checkout", "--force", "-B", "zordon/feat/app", dest, "HEAD")
		if !zfs.Exists(filepath.Join(adminDir(t, dest), "locked")) {
			t.Fatal("precondition: expected locked marker file in worktree admin dir")
		}
		if before := worktreeList(t, repo); countWorktreeEntries(before) != 2 {
			t.Fatalf("precondition: want 2 worktree entries, got:\n%s", before)
		}

		if err := p.RemoveWorktree(t.Context(), dest, run); err != nil {
			t.Fatalf("RemoveWorktree: %v", err)
		}
		if zfs.Exists(dest) {
			t.Fatalf("worktree directory still exists at %s", dest)
		}
		assertNoLeftoverWorktrees(t, repo)
	})

	t.Run("locked worktree left by failed mid-AddWorktree", func(t *testing.T) {
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p, err := NewPrimary("", "", repo, "", &Workspace{Sparse: []string{"pkg/app"}})
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "src", "app")

		failSparse := func(ctx context.Context, c *exec.Cmd) error {
			if slices.Contains(c.Args, "sparse-checkout") && slices.Contains(c.Args, "init") {
				return errors.New("simulated sparse-checkout failure")
			}
			return c.Run()
		}
		if _, err := p.AddWorktree(t.Context(), dest, "zordon/feat/app", failSparse); err == nil {
			t.Fatal("AddWorktree succeeded, want simulated failure")
		}
		if !zfs.Exists(filepath.Join(adminDir(t, dest), "locked")) {
			t.Fatal("precondition: expected locked marker file after failed mid-AddWorktree")
		}
		if before := worktreeList(t, repo); countWorktreeEntries(before) != 2 {
			t.Fatalf("precondition: want 2 worktree entries after failed AddWorktree, got:\n%s", before)
		}

		if err := p.RemoveWorktree(t.Context(), dest, run); err != nil {
			t.Fatalf("RemoveWorktree: %v", err)
		}
		if zfs.Exists(dest) {
			t.Fatalf("worktree directory still exists at %s", dest)
		}
		assertNoLeftoverWorktrees(t, repo)
	})

	t.Run("orphaned locked worktree with deleted directory", func(t *testing.T) {
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p := mustDirPrimary(t, repo, "")
		dest := filepath.Join(t.TempDir(), "src", "app")

		git(t, repo, "worktree", "add", "--lock", "--no-checkout", "--force", "-B", "zordon/feat/app", dest, "HEAD")
		if !zfs.Exists(filepath.Join(adminDir(t, dest), "locked")) {
			t.Fatal("precondition: expected locked marker file before deleting worktree dir")
		}
		if err := zfs.RemoveTree(dest); err != nil {
			t.Fatal(err)
		}
		if before := worktreeList(t, repo); countWorktreeEntries(before) != 2 {
			t.Fatalf("precondition: want orphaned locked registration, got:\n%s", before)
		}

		if err := p.RemoveWorktree(t.Context(), dest, run); err != nil {
			t.Fatalf("RemoveWorktree: %v", err)
		}
		assertNoLeftoverWorktrees(t, repo)
	})
}

func assertNoLeftoverWorktrees(t *testing.T, repo string) {
	t.Helper()
	after := worktreeList(t, repo)
	if countWorktreeEntries(after) != 1 || hasWorktreeAttr(after, "locked") || hasWorktreeAttr(after, "prunable") {
		t.Fatalf("leftover worktree registration after RemoveWorktree:\n%s", after)
	}
	if entries, err := zfs.ReadDir(filepath.Join(repo, ".git", "worktrees")); err == nil && len(entries) > 0 {
		t.Fatalf("leftover admin entries in .git/worktrees: %d", len(entries))
	}
}

func countWorktreeEntries(porcelain string) int {
	n := 0
	for line := range strings.SplitSeq(porcelain, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			n++
		}
	}
	return n
}

func hasWorktreeAttr(porcelain, attr string) bool {
	for line := range strings.SplitSeq(porcelain, "\n") {
		if line == attr || strings.HasPrefix(line, attr+" ") {
			return true
		}
	}
	return false
}
