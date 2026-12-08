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

func TestNewPrimary_gitNormalization(t *testing.T) {
	home := t.TempDir()
	cases := map[string]struct {
		git  string
		want string
	}{
		"shorthand":        {git: "github.com/acme/app", want: "github.com/acme/app"},
		"https with .git":  {git: "https://github.com/acme/app.git", want: "github.com/acme/app"},
		"http gitlab":      {git: "http://gitlab.com/my_org/foo.bar", want: "gitlab.com/my_org/foo.bar"},
		"dotted with .git": {git: "https://bitbucket.org/org-1/foo.bar.git", want: "bitbucket.org/org-1/foo.bar"},
		"dot-github repo":  {git: "github.com/acme/.github", want: "github.com/acme/.github"},
		"trailing slash":   {git: "https://github.com/acme/app/", want: "github.com/acme/app"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p, err := NewPrimary(home, c.git, "", "", nil)
			if err != nil {
				t.Fatalf("NewPrimary(%q): %v", c.git, err)
			}
			if p.Kind != KindGit || p.Repo != c.want {
				t.Fatalf("NewPrimary(%q) = {Kind:%q Repo:%q}, want {Kind:%q Repo:%q}", c.git, p.Kind, p.Repo, KindGit, c.want)
			}
			wantBare := filepath.Join(home, "src", filepath.FromSlash(c.want)+".git")
			if got := p.BarePath(); got != wantBare {
				t.Fatalf("BarePath() = %q, want %q", got, wantBare)
			}
		})
	}
}

func TestNewPrimary_rejectsInvalidGit(t *testing.T) {
	home := t.TempDir()
	cases := map[string]string{
		"double dotdot":         "https://github.com/../..",
		"repo dotdot":           "github.com/a/..",
		"owner dot":             "github.com/./b",
		"repo dot":              "github.com/a/.",
		"empty owner and repo":  "github.com//",
		"triple slash":          "github.com///",
		"empty repo":            "github.com/a/",
		"query string":          "github.com/a/b?x=1",
		"fragment":              "github.com/a/b#frag",
		"at sign":               "github.com/a/b@evil",
		"leading dash owner":    "github.com/-a/b",
		"leading dash repo":     "github.com/a/-b",
		"space in repo":         "github.com/a/b c",
		"nul byte":              "github.com/a/b\x00c",
		"newline":               "github.com/a/b\nc",
		"backslash owner":       `github.com/a\b/c`,
		"backslash repo":        `github.com/a/b\c`,
		"dotgit repo":           "github.com/a/.git",
		"dotgit owner":          "github.com/.git/b",
		"dot plus dotgit":       "github.com/a/..git",
		"dotdot plus dotgit":    "github.com/a/...git",
		"double dotgit":         "github.com/a/b.git.git",
		"uppercase dotgit":      "github.com/a/b.GIT",
		"extra path segment":    "github.com/a/b/extra",
		"trailing traversal":    "github.com/a/b/../../evil",
		"nested schemes":        "https://http://github.com/a/b",
		"dotgit trailing slash": "https://github.com/a/b.git/",
		"double trailing slash": "https://github.com/a/b//",
		"percent encoded":       "github.com/a/b%2fc",
		"unsupported host":      "example.com/a/b",
	}

	for hint, raw := range cases {
		t.Run(hint, func(t *testing.T) {
			if p, err := NewPrimary(home, raw, "", "", nil); err == nil {
				t.Fatalf("NewPrimary(%q) succeeded with %+v, want error", raw, p)
			}
		})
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
	if p, err := NewPrimary(home, "github.com/acme/app", "", "", nil); err == nil {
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

	cases := map[string]Primary{
		"double dotdot":      {Kind: KindGit, Repo: "github.com/../..", zordonHome: home},
		"repo dotdot":        {Kind: KindGit, Repo: "github.com/a/..", zordonHome: home},
		"relative traversal": {Kind: KindGit, Repo: "../../etc/passwd", zordonHome: home},
		"absolute repo":      {Kind: KindGit, Repo: "/etc/passwd", zordonHome: home},
		"empty repo":         {Kind: KindGit, Repo: "", zordonHome: home},
		"unnormalized .git":  {Kind: KindGit, Repo: "github.com/acme/app.git", zordonHome: home},
		"symlink escape":     {Kind: KindGit, Repo: "github.com/escaped/app", zordonHome: home},
		"non-git primary":    {Kind: KindDir, Repo: home, zordonHome: home},
	}

	for hint, p := range cases {
		t.Run(hint, func(t *testing.T) {
			assertPanics(t, func() { _ = p.BarePath() })
		})
	}
}

func TestNewPrimary_rejectsInvalidSparse(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()

	for hint, bad := range invalidSparseCases() {
		ws := &Workspace{Sparse: []string{bad}}
		t.Run("git/"+hint, func(t *testing.T) {
			if _, err := NewPrimary(home, "github.com/acme/app", "", "", ws); err == nil {
				t.Fatalf("NewPrimary(git, sparse=%q) succeeded, want error", bad)
			}
		})
		t.Run("dir/"+hint, func(t *testing.T) {
			if _, err := NewPrimary(home, "", dir, "", ws); err == nil {
				t.Fatalf("NewPrimary(dir, sparse=%q) succeeded, want error", bad)
			}
		})
		t.Run("none/"+hint, func(t *testing.T) {
			if _, err := NewPrimary(home, "", "", "", ws); err == nil {
				t.Fatalf("NewPrimary(none, sparse=%q) succeeded, want error", bad)
			}
		})
	}
}

func TestPrimary_AddWorktree_rejectsEmptyBranch(t *testing.T) {
	p := Primary{Kind: KindDir, Repo: t.TempDir()}
	dest := filepath.Join(t.TempDir(), "src", "app")
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}
	if _, err := p.AddWorktree(t.Context(), dest, "", failRunner); err == nil {
		t.Fatal("AddWorktree with empty branch succeeded, want error")
	}
}

func TestPrimary_AddWorktree_rejectsInvalidSparse(t *testing.T) {
	repo := t.TempDir()
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}

	for hint, bad := range invalidSparseCases() {
		t.Run(hint, func(t *testing.T) {
			p := Primary{Kind: KindDir, Repo: repo, Workspace: &Workspace{Sparse: []string{bad}}}
			dest := filepath.Join(t.TempDir(), "src", "app")
			if _, err := p.AddWorktree(t.Context(), dest, "zordon/feat/app", failRunner); err == nil {
				t.Fatalf("AddWorktree(sparse=%q) succeeded, want error", bad)
			}
		})
	}
}

func TestPrimary_Clone_rejectsInvalidSparse(t *testing.T) {
	repo := t.TempDir()
	failRunner := func(ctx context.Context, cmd *exec.Cmd) error {
		t.Fatalf("unexpected git invocation: %v", cmd.Args)
		return nil
	}

	for hint, bad := range invalidSparseCases() {
		t.Run(hint, func(t *testing.T) {
			p := Primary{Kind: KindDir, Repo: repo, Workspace: &Workspace{Sparse: []string{bad}}}
			dest := filepath.Join(t.TempDir(), "src", "app")
			if err := p.Clone(t.Context(), dest, "", failRunner); err == nil {
				t.Fatalf("Clone(sparse=%q) succeeded, want error", bad)
			}
		})
	}
}

func TestPrimary_AddWorktree_sparseUsesDoubleDash(t *testing.T) {
	repo := commitFilesRepo(t, map[string]string{
		"pkg/app/main.go":  "package app\n",
		"other/unused.txt": "ignore\n",
	})
	p, err := NewPrimary("", "", repo, "", &Workspace{Sparse: []string{"pkg/app"}})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "src", "app")

	var calls [][]string
	rec := func(ctx context.Context, c *exec.Cmd) error {
		calls = append(calls, slices.Clone(c.Args))
		return c.Run()
	}
	if _, err := p.AddWorktree(t.Context(), dest, "zordon/feat/app", rec); err != nil {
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
	p, err := NewPrimary("", "", repo, "", &Workspace{Sparse: []string{"pkg/app"}})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "src", "app")

	var calls [][]string
	rec := func(ctx context.Context, c *exec.Cmd) error {
		calls = append(calls, slices.Clone(c.Args))
		return c.Run()
	}
	if err := p.Clone(t.Context(), dest, "", rec); err != nil {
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

func invalidSparseCases() map[string]string {
	return map[string]string{
		"empty":               "",
		"stdin option":        "--stdin",
		"no-cone option":      "--no-cone",
		"skip-checks option":  "--skip-checks",
		"bare dash":           "-",
		"parent traversal":    "../escape",
		"nested traversal":    "a/../b",
		"trailing traversal":  "a/..",
		"bare dotdot":         "..",
		"backslash traversal": `..\escape`,
		"absolute unix":       "/etc/passwd",
		"leading backslash":   `\etc\passwd`,
		"nul byte":            "pkg/\x00app",
		"newline":             "pkg/app\n--no-cone",
		"carriage return":     "pkg/app\rfoo",
	}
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
