package source

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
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
