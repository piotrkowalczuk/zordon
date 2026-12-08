package source

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

func TestModFetcher(t *testing.T) {
	upstream := taggedRepo(t)
	gitHome := t.TempDir()
	cfg := "[url \"file://" + upstream + "\"]\n\tinsteadOf = https://github.com/acme/infra.git\n"
	if err := zfs.AtomicWrite(filepath.Join(gitHome, ".gitconfig"), []byte(cfg)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", gitHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(gitHome, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	home := t.TempDir()
	f := ModFetcher{Home: home, Keychain: zlock.NewGlobalKeychain(home)}
	infraRepo := mustRepo(t, "github.com/acme/infra")
	commit, err := f.Resolve(infraRepo, mustRef(t, "v1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := revParse(t, upstream, "v1"); commit.String() != want {
		t.Fatalf("Resolve = %q, want %q", commit.String(), want)
	}
	dest := filepath.Join(t.TempDir(), "checkout")
	if err := f.Materialize(infraRepo, commit, dest); err != nil {
		t.Fatal(err)
	}
	if got := revParse(t, dest, "HEAD"); got != commit.String() {
		t.Errorf("checkout HEAD = %q, want %q", got, commit.String())
	}
	if body, err := zfs.Read(filepath.Join(dest, "README.md")); err != nil || strings.TrimSpace(string(body)) != "one" {
		t.Errorf("README.md = %q, %v; want the v1 content", body, err)
	}
	if _, err := f.Resolve(infraRepo, mustRef(t, "nope")); err == nil || !strings.Contains(err.Error(), `no branch, tag or commit "nope"`) {
		t.Errorf("Resolve of an unknown ref: %v", err)
	}
}

func TestModFetcher_concurrent(t *testing.T) {
	upstream := taggedRepo(t)
	gitHome := t.TempDir()
	cfg := "[url \"file://" + upstream + "\"]\n\tinsteadOf = https://github.com/acme/infra.git\n"
	if err := zfs.AtomicWrite(filepath.Join(gitHome, ".gitconfig"), []byte(cfg)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", gitHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(gitHome, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	home := t.TempDir()
	f := ModFetcher{Home: home, Keychain: zlock.NewGlobalKeychain(home)}
	infraRepo := mustRepo(t, "github.com/acme/infra")
	v1Ref := mustRef(t, "v1")
	dest := filepath.Join(t.TempDir(), "checkout")
	want := revParse(t, upstream, "v1")
	errs := make(chan error, 6)
	for range 6 {
		go func() {
			commit, err := f.Resolve(infraRepo, v1Ref)
			if err == nil && commit.String() != want {
				err = fmt.Errorf("Resolve = %q, want %q", commit.String(), want)
			}
			if err == nil {
				err = f.Materialize(infraRepo, commit, dest)
			}
			errs <- err
		}()
	}
	for range 6 {
		if err := <-errs; err != nil {
			t.Errorf("two zordons fetching one repository at once must both succeed: %v", err)
		}
	}
	if got := revParse(t, dest, "HEAD"); got != want {
		t.Errorf("checkout HEAD = %q, want %q", got, want)
	}
}

func TestModFetcher_panicsOnZeroValues(t *testing.T) {
	home := t.TempDir()
	f := ModFetcher{Home: home, Keychain: zlock.NewGlobalKeychain(home)}
	repo := mustRepo(t, "github.com/acme/infra")
	ref := mustRef(t, "main")
	commit := mustCommit(t, strings.Repeat("a", 40))

	assertPanics(t, func() { _, _ = f.Resolve(zgit.Repo{}, ref) })
	assertPanics(t, func() { _, _ = f.Resolve(repo, zgit.Ref{}) })
	assertPanics(t, func() { _ = f.Materialize(zgit.Repo{}, commit, filepath.Join(t.TempDir(), "x")) })
	assertPanics(t, func() { _ = f.Materialize(repo, zgit.Commit{}, filepath.Join(t.TempDir(), "x")) })
	assertPanics(t, func() { _, _, _ = f.Behind(t.Context(), zgit.Repo{}, ref, commit) })
	assertPanics(t, func() { _, _, _ = f.Behind(t.Context(), repo, zgit.Ref{}, commit) })
	assertPanics(t, func() { _, _, _ = f.Behind(t.Context(), repo, ref, zgit.Commit{}) })
}

func TestPrimary_ResolveCommit_panicsOnEmptyRef(t *testing.T) {
	p := mustDirPrimary(t, taggedRepo(t), "")
	assertPanics(t, func() {
		_, _ = p.ResolveCommit(t.Context(), zgit.Ref{})
	})
}

func TestPrimary_ResolveCommit(t *testing.T) {
	repo := taggedRepo(t)
	p := mustDirPrimary(t, repo, "")
	v1 := revParse(t, repo, "v1")
	v2 := revParse(t, repo, "v2")
	cases := map[string]struct{ ref, want string }{
		"tag":    {"v1", v1},
		"branch": {"main", v2},
		"commit": {v1[:12], v1},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := p.ResolveCommit(t.Context(), mustRef(t, c.ref))
			if err != nil || got.String() != c.want {
				t.Errorf("ResolveCommit(%q) = %v, %v; want %q", c.ref, got, err, c.want)
			}
		})
	}
	if _, err := p.ResolveCommit(t.Context(), mustRef(t, "nope")); err == nil || !strings.Contains(err.Error(), `no branch, tag or commit "nope"`) {
		t.Errorf("unknown ref: %v", err)
	}
}

func TestCountBehind(t *testing.T) {
	repo := taggedRepo(t)
	v1 := mustCommit(t, revParse(t, repo, "v1"))
	head := mustCommit(t, revParse(t, repo, "main"))
	cases := map[string]struct {
		ref    string
		commit zgit.Commit
		want   int
	}{
		"behind":  {"main", v1, 1},
		"current": {"main", head, 0},
		"HEAD":    {"HEAD", v1, 1},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := countBehind(t.Context(), repo, mustRef(t, c.ref), c.commit)
			if err != nil || got != c.want {
				t.Fatalf("countBehind(%s, %s) = %d, %v; want %d", c.ref, c.commit.String(), got, err, c.want)
			}
		})
	}
}

func TestModFetcher_Behind_neverFetched(t *testing.T) {
	_, _, err := (ModFetcher{Home: t.TempDir()}).Behind(
		t.Context(),
		mustRepo(t, "github.com/acme/ui"),
		mustRef(t, "main"),
		mustCommit(t, strings.Repeat("a", 40)),
	)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist: counting must not go to the network", err)
	}
}

func TestLastFetch(t *testing.T) {
	bare := t.TempDir()
	if _, err := lastFetch(bare); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a bare without packed-refs or FETCH_HEAD: got %v", err)
	}
	stamp := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"packed-refs", "FETCH_HEAD"} {
		path := filepath.Join(bare, name)
		if err := zfs.AtomicWrite(path, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		stamp = stamp.Add(time.Hour)
	}
	got, err := lastFetch(bare)
	if err != nil || !got.Equal(stamp.Add(-time.Hour)) {
		t.Fatalf("got %v, %v; want FETCH_HEAD's time", got, err)
	}
}

func revParse(t *testing.T, repo, ref string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", ref+"^{commit}").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}
