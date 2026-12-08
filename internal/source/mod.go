package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/zenv"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

// ResolveCommit resolves a branch, tag or commit to a full commit sha in the
// primary's git dir. Panics if ref is empty.
func (p Primary) ResolveCommit(ctx context.Context, ref zgit.Ref) (zgit.Commit, error) {
	if ref.IsEmpty() {
		panic("source.ResolveCommit: requires non-empty ref")
	}
	if !p.Workspaceable() {
		return zgit.Commit{}, errors.New("source.ResolveCommit: service has no git/dir primary")
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "-C", p.primaryPath(), "rev-parse", "--verify", "--quiet", ref.String()+"^{commit}")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return zgit.Commit{}, fmt.Errorf("%s has no branch, tag or commit %q", p.displayName(), ref.String())
	}
	commit, err := zgit.ParseCommit(strings.TrimSpace(out.String()))
	if err != nil {
		return zgit.Commit{}, fmt.Errorf("%s resolved %q to invalid commit: %w", p.displayName(), ref.String(), err)
	}
	return commit, nil
}

// ModFetcher fetches repositories that Alphasfiles import by identity. It
// keeps the bare clones under the zordon home, like service sources.
type ModFetcher struct {
	Home     string
	Keychain zlock.GlobalKeychain
}

// Resolve fetches repo and returns the commit ref points at now.
// Panics if repo is zero or ref is empty.
func (f ModFetcher) Resolve(repo zgit.Repo, ref zgit.Ref) (zgit.Commit, error) {
	if repo.IsZero() {
		panic("source.ModFetcher.Resolve: requires non-zero repo")
	}
	if ref.IsEmpty() {
		panic("source.ModFetcher.Resolve: requires non-empty ref")
	}
	release, err := f.Keychain.LockRepo(context.Background(), repo.String())
	if err != nil {
		return zgit.Commit{}, err
	}
	defer release()
	ctx := context.Background()
	p, err := NewPrimary(f.Home, repo, "", ref, zgit.Sparse{})
	if err != nil {
		return zgit.Commit{}, err
	}
	if err := p.Ensure(ctx, captureRunner); err != nil {
		return zgit.Commit{}, fmt.Errorf("fetch %s: %w", repo.String(), err)
	}
	return p.ResolveCommit(ctx, ref)
}

// Materialize checks repo out at commit into dest. A finished checkout of the
// same commit is reused without touching the network.
// Panics if repo or commit is zero.
func (f ModFetcher) Materialize(repo zgit.Repo, commit zgit.Commit, dest string) error {
	if repo.IsZero() {
		panic("source.ModFetcher.Materialize: requires non-zero repo")
	}
	if commit.IsZero() {
		panic("source.ModFetcher.Materialize: requires non-zero commit")
	}
	release, err := f.Keychain.LockRepo(context.Background(), repo.String())
	if err != nil {
		return err
	}
	defer release()
	p, err := NewPrimary(f.Home, repo, "", commit.Ref(), zgit.Sparse{})
	if err != nil {
		return err
	}
	if err := p.Clone(context.Background(), dest, commit.Ref(), captureRunner); err != nil {
		return fmt.Errorf("check out %s@%s: %w", repo.String(), commit.String(), err)
	}
	return nil
}

// Behind counts the commits ref has that commit does not in repo's bare
// clone, without the network: as of the last fetch, whose time it returns. A
// repository never fetched, or one that has not fetched commit yet, yields an
// error wrapping fs.ErrNotExist. Panics if repo/commit is zero or ref is empty.
func (f ModFetcher) Behind(ctx context.Context, repo zgit.Repo, ref zgit.Ref, commit zgit.Commit) (int, time.Time, error) {
	if repo.IsZero() {
		panic("source.ModFetcher.Behind: requires non-zero repo")
	}
	if ref.IsEmpty() {
		panic("source.ModFetcher.Behind: requires non-empty ref")
	}
	if commit.IsZero() {
		panic("source.ModFetcher.Behind: requires non-zero commit")
	}
	p, err := NewPrimary(f.Home, repo, "", ref, zgit.Sparse{})
	if err != nil {
		return 0, time.Time{}, err
	}
	bare := p.primaryPath()
	fetched, err := lastFetch(bare)
	if err != nil {
		return 0, time.Time{}, err
	}
	release, err := f.Keychain.LockRepo(ctx, repo.String())
	if err != nil {
		return 0, time.Time{}, err
	}
	defer release()
	n, err := countBehind(ctx, bare, ref, commit)
	return n, fetched, err
}

func captureRunner(_ context.Context, cmd *exec.Cmd) error {
	if cmd.Env == nil {
		cmd.Env = append(zenv.Environ(), "GIT_TERMINAL_PROMPT=0")
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(cmd.Args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

func countBehind(ctx context.Context, gitDir string, ref zgit.Ref, commit zgit.Commit) (int, error) {
	if err := exec.CommandContext(ctx, "git", "-C", gitDir, "cat-file", "-e", commit.String()+"^{commit}").Run(); err != nil {
		return 0, fmt.Errorf("%s has not fetched %s yet: %w", gitDir, commit.Short(), fs.ErrNotExist)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", gitDir, "rev-list", "--count", commit.String()+".."+ref.String()).Output()
	if err != nil {
		return 0, fmt.Errorf("count %s..%s in %s: %w", commit.Short(), ref.String(), gitDir, err)
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

func lastFetch(bare string) (time.Time, error) {
	for _, name := range []string{"FETCH_HEAD", "packed-refs"} {
		if fi, err := zfs.Stat(filepath.Join(bare, name)); err == nil {
			return fi.ModTime(), nil
		}
	}
	if _, err := zfs.Stat(bare); err != nil {
		return time.Time{}, fmt.Errorf("%s not fetched yet: %w", bare, err)
	}
	return time.Time{}, fmt.Errorf("%s has no fetch to date: %w", bare, fs.ErrNotExist)
}
