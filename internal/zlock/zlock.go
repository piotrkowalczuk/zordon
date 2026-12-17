// Package zlock is the single catalog of process-wide file locks in zordon.
// Locks are split by scope into two distinct types matching the lock hierarchy:
// WorkspaceKeychain (per-workspace lifecycle locks) and GlobalKeychain
// (host-wide resource locks under ZORDON_HOME).
package zlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

const AlphaLockName = "alpha.lock"

type UnlockFunc = zfs.UnlockFunc
type LockError = zfs.LockError

var ErrLocked = zfs.ErrLocked

// GlobalKeychain holds host-wide resource locks rooted at ZORDON_HOME (~/.zordon).
type GlobalKeychain struct {
	homeDir string
}

func NewGlobalKeychain(homeDir string) GlobalKeychain {
	if strings.TrimSpace(homeDir) == "" {
		panic("zlock: NewGlobalKeychain requires non-empty homeDir")
	}
	return GlobalKeychain{homeDir: homeDir}
}

func (k GlobalKeychain) IsSet() bool {
	return k.homeDir != ""
}

func (k GlobalKeychain) ForWorkspace(workspaceDir string) WorkspaceKeychain {
	_ = k.revealHome()
	if strings.TrimSpace(workspaceDir) == "" {
		panic("zlock: GlobalKeychain.ForWorkspace requires non-empty workspaceDir")
	}
	return WorkspaceKeychain{workspaceDir: workspaceDir}
}

// LockRegistry takes an exclusive lock on <homeDir>/registry.lock.
func (k GlobalKeychain) LockRegistry(ctx context.Context) (UnlockFunc, error) {
	return zfs.Lock(ctx, k.revealHome(), "registry")
}

// LockMise takes an exclusive lock on <homeDir>/locks/mise.lock.
func (k GlobalKeychain) LockMise(ctx context.Context) (UnlockFunc, error) {
	return zfs.Lock(ctx, filepath.Join(k.revealHome(), "locks"), "mise")
}

// LockTool takes an exclusive lock on <homeDir>/locks/tool-<prefix>-<hash>.lock.
func (k GlobalKeychain) LockTool(ctx context.Context, tool, version string) (UnlockFunc, error) {
	if strings.TrimSpace(tool) == "" || strings.TrimSpace(version) == "" {
		panic("zlock: GlobalKeychain.LockTool requires non-empty tool and version")
	}
	return zfs.Lock(ctx, filepath.Join(k.revealHome(), "locks"), hashedLockName("tool", tool, version))
}

// LockRepo takes an exclusive lock on <homeDir>/locks/repo-<prefix>-<hash>.lock.
func (k GlobalKeychain) LockRepo(ctx context.Context, repo string) (UnlockFunc, error) {
	if strings.TrimSpace(repo) == "" {
		panic("zlock: GlobalKeychain.LockRepo requires non-empty repo")
	}
	return zfs.Lock(ctx, filepath.Join(k.revealHome(), "locks"), hashedLockName("repo", repo))
}

// LockPins takes an exclusive lock on <homeDir>/locks/pins-<hash>.lock, where
// hash names the canonical zordon.lock path at lockPath. Every workspace of a
// project shares that file and each start reads and may rewrite it, so the lock
// serializes the read-modify-write across processes without adding a file to
// the project.
func (k GlobalKeychain) LockPins(ctx context.Context, lockPath string) (UnlockFunc, error) {
	if strings.TrimSpace(lockPath) == "" {
		panic("zlock: GlobalKeychain.LockPins requires non-empty lockPath")
	}
	abs, err := filepath.Abs(lockPath)
	if err != nil {
		return nil, err
	}
	canonical, err := zfs.EvalExisting(abs)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(canonical))
	return zfs.Lock(ctx, filepath.Join(k.revealHome(), "locks"), "pins-"+hex.EncodeToString(sum[:8]))
}

// TryLockPort takes a non-blocking lock on <homeDir>/locks/port-<port>.lock.
func (k GlobalKeychain) TryLockPort(port int) (UnlockFunc, error) {
	if port <= 0 || port > 65535 {
		panic("zlock: GlobalKeychain.TryLockPort requires port in 1..65535")
	}
	return zfs.TryLock(filepath.Join(k.revealHome(), "locks"), "port-"+strconv.Itoa(port))
}

// WorkspaceKeychain holds per-workspace lifecycle locks rooted at <projectRoot>/workspaces/<workspace>.
type WorkspaceKeychain struct {
	workspaceDir string
}

// TryLockZordon takes a non-blocking lock on <workspaceDir>/zordon.lock.
func (k WorkspaceKeychain) TryLockZordon() (UnlockFunc, error) {
	return zfs.TryLock(k.revealWorkspace(), "zordon")
}

// LockAlpha takes an exclusive lock on <workspaceDir>/alpha.lock held for the
// lifetime of an alpha daemon (including its shutdownAll teardown phase).
func (k WorkspaceKeychain) LockAlpha(ctx context.Context) (UnlockFunc, error) {
	return zfs.Lock(ctx, k.revealWorkspace(), "alpha")
}

// WaitUnlockedAlpha blocks until no alpha daemon holds <workspaceDir>/alpha.lock or ctx expires.
func (k WorkspaceKeychain) WaitUnlockedAlpha(ctx context.Context) error {
	return zfs.WaitUnlocked(ctx, k.revealWorkspace(), "alpha")
}

// ProbeAlphaLock checks without side effects whether <workspaceDir>/alpha.lock
// is currently held by another process.
func (k WorkspaceKeychain) ProbeAlphaLock() (holderPID int, locked bool, err error) {
	return zfs.ProbeLock(k.revealWorkspace(), "alpha")
}

// IsAlphaLockedBy reports whether <workspaceDir>/alpha.lock is currently held
// by pid (or by any process when pid <= 0).
func (k WorkspaceKeychain) IsAlphaLockedBy(pid int) bool {
	holderPID, locked, err := k.ProbeAlphaLock()
	if err != nil || !locked {
		return false
	}
	return pid <= 0 || holderPID == pid
}

// HasAlphaLock reports whether stateDir contains a regular alpha.lock file
// (following symlinks for compatibility with pre-hardening symlinked state).
func HasAlphaLock(stateDir string) bool {
	if strings.TrimSpace(stateDir) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(stateDir, AlphaLockName))
	return err == nil && info.Mode().IsRegular()
}

func (k GlobalKeychain) revealHome() string {
	if k.homeDir == "" {
		panic("zlock: zero-value GlobalKeychain used — construct with NewGlobalKeychain")
	}
	return k.homeDir
}

func (k WorkspaceKeychain) revealWorkspace() string {
	if k.workspaceDir == "" {
		panic("zlock: zero-value WorkspaceKeychain used — construct with GlobalKeychain.ForWorkspace")
	}
	return k.workspaceDir
}

func hashedLockName(kind string, parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(p))
	}
	suffix := hex.EncodeToString(h.Sum(nil)[:8])

	const maxPrefixLen = 48
	prefix := sanitizeLockPrefix(strings.Join(parts, "-"), maxPrefixLen)
	if prefix == "" {
		return kind + "-" + suffix
	}
	return kind + "-" + prefix + "-" + suffix
}

func sanitizeLockPrefix(s string, maxLen int) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(s) && b.Len() < maxLen; i++ {
		c := s[i]
		isSafe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_'
		if isSafe {
			b.WriteByte(c)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), ".-")
}
