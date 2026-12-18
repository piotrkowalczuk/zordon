package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

func TestNewPrimary_git(t *testing.T) {
	home := t.TempDir()
	repo := mustRepo(t, "https://github.com/acme/app.git")
	ref := mustRef(t, "v1.0.0")
	sparse := mustSparse(t, "pkg/app")

	p, err := NewPrimary(home, repo, "", ref, sparse)
	if err != nil {
		t.Fatalf("NewPrimary: %v", err)
	}
	if p.Kind() != KindGit {
		t.Fatalf("Kind() = %q, want %q", p.Kind(), KindGit)
	}
	if p.Repo() != repo {
		t.Errorf("Repo() = %q, want %q", p.Repo().String(), repo.String())
	}
	if p.Ref() != ref {
		t.Errorf("Ref() = %q, want %q", p.Ref().String(), ref.String())
	}
	if !slices.Equal(p.Sparse().Paths(), []string{"pkg/app"}) {
		t.Errorf("Sparse() = %v, want [pkg/app]", p.Sparse().Paths())
	}
	if !p.Workspaceable() {
		t.Error("Workspaceable() = false, want true")
	}
	wantBare := filepath.Join(home, "src", "github.com", "acme", "app.git")
	if got := p.BarePath(); got != wantBare {
		t.Errorf("BarePath() = %q, want %q", got, wantBare)
	}
}

func TestNewPrimary_dirExpansion(t *testing.T) {
	t.Run("relative dir resolves to absolute zfs.Path", func(t *testing.T) {
		work := t.TempDir()
		t.Chdir(work)
		p, err := NewPrimary("", zgit.Repo{}, "sub/repo", zgit.Ref{}, zgit.Sparse{})
		if err != nil {
			t.Fatalf("NewPrimary: %v", err)
		}
		if p.Kind() != KindDir {
			t.Fatalf("Kind() = %q, want %q", p.Kind(), KindDir)
		}
		want, err := filepath.Abs("sub/repo")
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Dir().String(); got != want {
			t.Errorf("Dir() = %q, want %q", got, want)
		}
	})

	t.Run("tilde dir expands home", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		p, err := NewPrimary("", zgit.Repo{}, "~/repos/app", zgit.Ref{}, zgit.Sparse{})
		if err != nil {
			t.Fatalf("NewPrimary: %v", err)
		}
		want := filepath.Join(fakeHome, "repos", "app")
		if got := p.Dir().String(); got != want {
			t.Errorf("Dir() = %q, want %q", got, want)
		}
	})

	t.Run("whitespace-only dir rejected", func(t *testing.T) {
		if _, err := NewPrimary("", zgit.Repo{}, "   ", zgit.Ref{}, zgit.Sparse{}); err == nil {
			t.Fatal("NewPrimary with whitespace-only dir succeeded, want error")
		}
	})
}

func TestNewPrimary_none(t *testing.T) {
	p, err := NewPrimary("", zgit.Repo{}, "", zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatalf("NewPrimary: %v", err)
	}
	if p.Kind() != KindNone || p.Workspaceable() {
		t.Fatalf("got Kind=%q Workspaceable=%v, want KindNone/false", p.Kind(), p.Workspaceable())
	}
}

func TestNewPrimary_rejectsBarePathSymlinkEscape(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	hostDir := filepath.Join(home, "src", "github.com")
	if err := zfs.EnsureDir(hostDir); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(hostDir, "acme")); err != nil {
		t.Fatal(err)
	}
	repo := mustRepo(t, "github.com/acme/app")
	if p, err := NewPrimary(home, repo, "", zgit.Ref{}, zgit.Sparse{}); err == nil {
		t.Fatalf("NewPrimary with escaping symlink succeeded (%+v), want error", p)
	}
}

func TestPrimary_BarePath_panicsOnViolation(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	hostDir := filepath.Join(home, "src", "github.com")
	if err := zfs.EnsureDir(hostDir); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(hostDir, "escaped")); err != nil {
		t.Fatal(err)
	}

	dirPrimary, err := NewPrimary(home, zgit.Repo{}, home, zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]Primary{
		"zero primary":      {},
		"zero repo KindGit": {kind: KindGit, zordonHome: home},
		"symlink escape":    {kind: KindGit, repo: mustRepo(t, "github.com/escaped/app"), zordonHome: home},
		"non-git primary":   dirPrimary,
		"KindNone primary":  {kind: KindNone, zordonHome: home},
	}

	for hint, p := range cases {
		t.Run(hint, func(t *testing.T) {
			assertPanics(t, func() { _ = p.BarePath() })
		})
	}
}

func TestPrimary_AddWorktree_panicsOnZeroBranch(t *testing.T) {
	p := mustDirPrimary(t, t.TempDir(), "")
	dest := filepath.Join(t.TempDir(), "src", "app")
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}
	assertPanics(t, func() {
		_, _ = p.AddWorktree(t.Context(), dest, zgit.Branch{}, failRunner)
	})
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
		p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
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
		if _, err := p.AddWorktree(t.Context(), dest, mustBranch(t, "zordon/feat/app"), failSparse); err == nil {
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

func TestPrimary_AddWorktree_sparseUsesDoubleDash(t *testing.T) {
	repo := commitFilesRepo(t, map[string]string{
		"pkg/app/main.go":  "package app\n",
		"other/unused.txt": "ignore\n",
	})
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "src", "app")

	var calls [][]string
	rec := func(ctx context.Context, c *exec.Cmd) error {
		calls = append(calls, slices.Clone(c.Args))
		return c.Run()
	}
	if _, err := p.AddWorktree(t.Context(), dest, mustBranch(t, "zordon/feat/app"), rec); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if !zfs.Exists(filepath.Join(dest, "pkg", "app", "main.go")) {
		t.Fatal("sparse path pkg/app/main.go was not materialized")
	}
	if zfs.Exists(filepath.Join(dest, "other", "unused.txt")) {
		t.Fatal("non-sparse path other/unused.txt was materialized")
	}
	assertCallArgs(t, calls, []string{"sparse-checkout", "set", "--", "pkg/app"})
	assertCallArgs(t, calls, []string{"worktree", "unlock", "--", dest})

	calls = nil
	if err := p.RemoveWorktree(t.Context(), dest, rec); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	assertCallArgs(t, calls, []string{"worktree", "unlock", "--", dest})
	assertCallArgs(t, calls, []string{"worktree", "remove", "--force", "--", dest})
}

func TestPrimary_Clone_sparseUsesDoubleDash(t *testing.T) {
	repo := commitFilesRepo(t, map[string]string{
		"pkg/app/main.go":  "package app\n",
		"other/unused.txt": "ignore\n",
	})
	p, err := NewPrimary("", zgit.Repo{}, repo, zgit.Ref{}, mustSparse(t, "pkg/app"))
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "src", "app")

	var calls [][]string
	rec := func(ctx context.Context, c *exec.Cmd) error {
		calls = append(calls, slices.Clone(c.Args))
		return c.Run()
	}
	if err := p.Clone(t.Context(), dest, zgit.Ref{}, rec); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if !zfs.Exists(filepath.Join(dest, "pkg", "app", "main.go")) {
		t.Fatal("sparse path pkg/app/main.go was not materialized")
	}
	if zfs.Exists(filepath.Join(dest, "other", "unused.txt")) {
		t.Fatal("non-sparse path other/unused.txt was materialized")
	}
	assertCallArgs(t, calls, []string{"sparse-checkout", "set", "--", "pkg/app"})
	assertCallArgs(t, calls, []string{"worktree", "remove", "--force", "--", dest})
}

func TestPrimary_Ensure_rejectsNonDirBareRepo(t *testing.T) {
	t.Run("regular file at bare path", func(t *testing.T) {
		home := t.TempDir()
		repo := mustRepo(t, "https://github.com/acme/app.git")
		p, err := NewPrimary(home, repo, "", zgit.Ref{}, zgit.Sparse{})
		if err != nil {
			t.Fatal(err)
		}
		bare := p.BarePath()
		if err := zfs.EnsureDir(filepath.Dir(bare)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bare, []byte("not a bare repo\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		failRunner := func(_ context.Context, cmd *exec.Cmd) error {
			t.Fatalf("unexpected git invocation: %v", cmd.Args)
			return nil
		}
		err = p.Ensure(t.Context(), failRunner)
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Ensure(non-dir bare) = %v; want not-a-directory error", err)
		}
	})

	t.Run("symlink to regular file at bare path", func(t *testing.T) {
		home := t.TempDir()
		repo := mustRepo(t, "https://github.com/acme/app.git")
		p, err := NewPrimary(home, repo, "", zgit.Ref{}, zgit.Sparse{})
		if err != nil {
			t.Fatal(err)
		}
		bare := p.BarePath()
		parent := filepath.Dir(bare)
		if err := zfs.EnsureDir(parent); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(parent, "plain-file")
		if err := os.WriteFile(target, []byte("not a bare repo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, bare); err != nil {
			t.Fatal(err)
		}

		failRunner := func(_ context.Context, cmd *exec.Cmd) error {
			t.Fatalf("unexpected git invocation: %v", cmd.Args)
			return nil
		}
		err = p.Ensure(t.Context(), failRunner)
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Ensure(symlink to regular bare) = %v; want not-a-directory error", err)
		}
	})
}

func TestPrimary_inspectDest_unreadableAdminDirLocked(t *testing.T) {
	t.Run("non-regular directory at locked path", func(t *testing.T) {
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p := mustDirPrimary(t, repo, "")
		dest := filepath.Join(t.TempDir(), "src", "app")
		branch := mustBranch(t, "zordon/feat/app")

		if _, err := p.AddWorktree(t.Context(), dest, branch, run); err != nil {
			t.Fatalf("AddWorktree: %v", err)
		}
		locked := filepath.Join(adminDir(t, dest), "locked")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatalf("mkdir locked: %v", err)
		}

		if worktreeHealthy(t.Context(), dest, branch.String()) {
			t.Fatal("worktreeHealthy = true with directory at adminDir/locked; want false")
		}
		if p.isOurInterruptedInit(t.Context(), dest) {
			t.Fatal("isOurInterruptedInit = true with directory at adminDir/locked; want false")
		}
		if state, _ := p.inspectDest(t.Context(), dest, branch.String()); state != destForeign {
			t.Fatalf("inspectDest = %v; want destForeign (%v)", state, destForeign)
		}
	})

	t.Run("symlink loop ELOOP at locked path", func(t *testing.T) {
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p := mustDirPrimary(t, repo, "")
		dest := filepath.Join(t.TempDir(), "src", "app")
		branch := mustBranch(t, "zordon/feat/app")

		if _, err := p.AddWorktree(t.Context(), dest, branch, run); err != nil {
			t.Fatalf("AddWorktree: %v", err)
		}
		locked := filepath.Join(adminDir(t, dest), "locked")
		if err := os.Symlink("locked", locked); err != nil {
			t.Fatalf("symlink loop locked: %v", err)
		}

		if worktreeHealthy(t.Context(), dest, branch.String()) {
			t.Fatal("worktreeHealthy = true with ELOOP at adminDir/locked; want false")
		}
		if p.isOurInterruptedInit(t.Context(), dest) {
			t.Fatal("isOurInterruptedInit = true with ELOOP at adminDir/locked; want false")
		}
		if state, _ := p.inspectDest(t.Context(), dest, branch.String()); state != destForeign {
			t.Fatalf("inspectDest = %v; want destForeign (%v)", state, destForeign)
		}
	})

	t.Run("unreadable target EACCES at locked path", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}
		repo := commitFileRepo(t, "pkg/app/main.go", "package app\n")
		p := mustDirPrimary(t, repo, "")
		dest := filepath.Join(t.TempDir(), "src", "app")
		branch := mustBranch(t, "zordon/feat/app")

		if _, err := p.AddWorktree(t.Context(), dest, branch, run); err != nil {
			t.Fatalf("AddWorktree: %v", err)
		}
		noAccess := filepath.Join(t.TempDir(), "noaccess")
		if err := os.Mkdir(noAccess, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(noAccess, "locked")
		if err := os.WriteFile(target, []byte("locked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noAccess, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noAccess, 0o700) })

		locked := filepath.Join(adminDir(t, dest), "locked")
		if err := os.Symlink(target, locked); err != nil {
			t.Fatalf("symlink locked: %v", err)
		}

		if worktreeHealthy(t.Context(), dest, branch.String()) {
			t.Fatal("worktreeHealthy = true with EACCES adminDir/locked; want false")
		}
		if p.isOurInterruptedInit(t.Context(), dest) {
			t.Fatal("isOurInterruptedInit = true with EACCES adminDir/locked; want false")
		}
		if state, _ := p.inspectDest(t.Context(), dest, branch.String()); state != destForeign {
			t.Fatalf("inspectDest = %v; want destForeign (%v)", state, destForeign)
		}
	})
}

func mustRepo(t *testing.T, raw string) zgit.Repo {
	t.Helper()
	r, err := zgit.ParseRepo(raw)
	if err != nil {
		t.Fatalf("ParseRepo(%q): %v", raw, err)
	}
	return r
}

func mustRef(t *testing.T, raw string) zgit.Ref {
	t.Helper()
	r, err := zgit.ParseRef(raw)
	if err != nil {
		t.Fatalf("ParseRef(%q): %v", raw, err)
	}
	return r
}

func mustOptionalRef(t *testing.T, raw string) zgit.Ref {
	t.Helper()
	r, err := zgit.ParseOptionalRef(raw)
	if err != nil {
		t.Fatalf("ParseOptionalRef(%q): %v", raw, err)
	}
	return r
}

func mustBranch(t *testing.T, raw string) zgit.Branch {
	t.Helper()
	b, err := zgit.ParseBranch(raw)
	if err != nil {
		t.Fatalf("ParseBranch(%q): %v", raw, err)
	}
	return b
}

func mustCommit(t *testing.T, raw string) zgit.Commit {
	t.Helper()
	c, err := zgit.ParseCommit(raw)
	if err != nil {
		t.Fatalf("ParseCommit(%q): %v", raw, err)
	}
	return c
}

func mustSparse(t *testing.T, paths ...string) zgit.Sparse {
	t.Helper()
	s, err := zgit.ParseSparse(paths)
	if err != nil {
		t.Fatalf("ParseSparse(%v): %v", paths, err)
	}
	return s
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, got none")
		}
	}()
	fn()
}

func assertCallArgs(t *testing.T, calls [][]string, seq []string) {
	t.Helper()
	for _, args := range calls {
		for i := 0; i+len(seq) <= len(args); i++ {
			if slices.Equal(args[i:i+len(seq)], seq) {
				return
			}
		}
	}
	t.Fatalf("no git invocation contained sequence %v; calls:\n%v", seq, calls)
}

func commitFilesRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := zfs.EnsureDir(filepath.Dir(full)); err != nil {
			t.Fatal(err)
		}
		if err := zfs.AtomicWrite(full, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "add", "-A")
	git(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")
	return repo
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
