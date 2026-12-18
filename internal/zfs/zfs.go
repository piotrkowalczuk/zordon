// Package zfs is the project's filesystem-safety chokepoint. It is
// not a re-export of "os"; it is a small set of use-case-named
// operations that bake in the right permissions, atomicity, and
// "what to do on absence" semantics so callers can't get them wrong.
//
// The rules zfs enforces (per AGENTS.md):
//
//   - Private state directories are always 0o750 (owner rwx, group
//     r-x, world none). zordon's state on disk — lock files, sockets,
//     registry, per-invocation tmp — never leaks readable to other
//     users on a shared host.
//   - Sensitive files (locks, logs, atomically-written state) are
//     always 0o600.
//   - Writes that must survive a crash mid-flight go via temp+rename
//     in the same directory, never an in-place truncate.
//
// What zfs is NOT: a re-implementation of "os". Use-case coverage is
// deliberate. Operations that have no convention angle (Stat,
// ReadFile) live here too, but only as thin chokepoints so business
// logic can drop its `import "os"` line — they're a small minority of
// the surface.
package zfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// UnlockFunc releases an acquired file lock and closes its underlying file descriptor.
type UnlockFunc func()

// ErrLocked is returned (wrapped in *LockError) when a lock is held by another process.
var ErrLocked = errors.New("lock held by another process")

// LockError reports a lock contention failure along with the lock file path and holder PID.
type LockError struct {
	Path      string
	HolderPID int
	StalePID  int
	Cause     error
}

func (e *LockError) Error() string {
	if e.Cause != nil {
		if e.HolderPID > 0 {
			return fmt.Sprintf("lock %s held by pid=%d: %v", e.Path, e.HolderPID, e.Cause)
		}
		if e.StalePID > 0 {
			return fmt.Sprintf("lock %s held by another process (stale pid=%d): %v", e.Path, e.StalePID, e.Cause)
		}
		return fmt.Sprintf("lock %s held by another process: %v", e.Path, e.Cause)
	}
	if e.HolderPID > 0 {
		return fmt.Sprintf("lock %s held by pid=%d", e.Path, e.HolderPID)
	}
	if e.StalePID > 0 {
		return fmt.Sprintf("lock %s held by another process (stale pid=%d)", e.Path, e.StalePID)
	}
	return fmt.Sprintf("lock %s held by another process", e.Path)
}

func (e *LockError) Is(target error) bool {
	return target == ErrLocked
}

func (e *LockError) Unwrap() error {
	return e.Cause
}

// File is a type alias so callers can hold a *zfs.File without
// importing "os". Methods come from *os.File.
type File = os.File

// FileInfo is a type alias so callers can hold a zfs.FileInfo without
// importing "os".
type FileInfo = os.FileInfo

// dirPerm is the standard private-state directory mode used across
// zordon (lock dirs, state dirs, tmp dirs, registry parent, ...).
// Centralized so a future audit only has to touch this constant.
const dirPerm os.FileMode = 0o750

// filePerm is the standard sensitive-file mode (locks, logs, atomic
// writes). Owner-only.
const filePerm os.FileMode = 0o600

// PathListSeparator is the platform's PATH-style separator (':' on
// Unix, ';' on Windows). Exposed here so PATH-mangling code doesn't
// need `import "os"` for this one rune.
const PathListSeparator = os.PathListSeparator

// FileDescriptor is an inherited-fd flag type. It implements flag.Value
// so cmd/ binaries register it through ff once and get both `--ready-fd`
// CLI and `ZORDON_READY_FD` env binding for free — no scattered
// os.Getenv calls, no parsing logic at the call site.
//
// Semantics: 0 means "no fd inherited" (the documented "disabled"
// value); 1 and 2 are stdin/stdout, rejected because using them as
// extra parent-supervision fds collides with stdio; 3+ are valid (the
// first slot Go's exec.Cmd.ExtraFiles uses). Negative values are
// rejected.
type FileDescriptor int

// String renders the fd as a decimal — required by flag.Value so
// `--help` can print the default.
func (f *FileDescriptor) String() string {
	if f == nil {
		return "0"
	}
	return strconv.Itoa(int(*f))
}

// Set parses a string value (from CLI or env) and validates it.
func (f *FileDescriptor) Set(s string) error {
	if s == "" {
		*f = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("zfs: bad file descriptor %q: %w", s, err)
	}
	if n < 0 {
		return fmt.Errorf("zfs: file descriptor must be >= 0 (0=disabled, 3+=inherited), got %d", n)
	}
	if n == 1 || n == 2 {
		return fmt.Errorf("zfs: file descriptor %d collides with stdio; first inherited slot is 3", n)
	}
	*f = FileDescriptor(n)
	return nil
}

// Int returns the fd as an int for passing to syscall-shaped APIs.
func (f FileDescriptor) Int() int { return int(f) }

// IsSet reports whether a real fd was provided (non-zero).
func (f FileDescriptor) IsSet() bool { return f > 0 }

// DirName is a directory path. Implements flag.Value so cmd/ binaries
// register it once and get both `--home` CLI and ZORDON_HOME env
// binding through ff with no ad-hoc os.Getenv at the call site.
//
// Validation is intentionally minimal: an empty value is allowed and
// means "use the documented default at the consumer". Whitespace is
// trimmed. Path-existence and absoluteness checks are deferred to the
// consumer because the semantics differ per flag (some accept "" as
// "auto", others require a writable dir, etc.) — keeping that here
// would force one policy on everyone.
type DirName string

func (d *DirName) String() string {
	if d == nil {
		return ""
	}
	return string(*d)
}

func (d *DirName) Set(s string) error {
	*d = DirName(strings.TrimSpace(s))
	return nil
}

// String returns the path as a Go string for filepath.Join etc.
func (d DirName) Path() string { return string(d) }

// IsSet reports whether the user provided a non-empty value.
func (d DirName) IsSet() bool { return d != "" }

// EnsureDir makes path (and any missing parents) exist with the
// zordon-standard private mode (0o750). Use for: state dirs, lock
// dirs, registry parent, tmp dirs that hold sensitive files. The
// owner has rwx; the group has r-x; world has nothing.
//
// For directories that must be readable by other users on the host
// (per-invocation worktree checkouts, log dirs scrape-able by an
// admin), use EnsureSharedDir.
func EnsureDir(path string) error {
	if err := os.MkdirAll(path, dirPerm); err != nil {
		return fmt.Errorf("zfs: ensure dir %s: %w", path, err)
	}
	return nil
}

// sharedDirPerm is the world-readable directory mode (0o755).
// Reserved for dirs that legitimately need to be visible to other
// users on a shared host — worktree source checkouts (so `ls`-by-
// teammate works), $TMPDIR/zordon-* (other users can see the dir
// exists; the unix socket inside is still 0o600).
const sharedDirPerm os.FileMode = 0o755

// EnsureSharedDir makes path exist with 0o755 (world-readable).
// Use sparingly — the default and safer choice is EnsureDir. The
// legitimate use cases in zordon today are git worktree dirs and
// the per-invocation $TMPDIR/zordon-<hash> dir.
func EnsureSharedDir(path string) error {
	if err := os.MkdirAll(path, sharedDirPerm); err != nil {
		return fmt.Errorf("zfs: ensure shared dir %s: %w", path, err)
	}
	return nil
}

// MkdirShared atomically creates a single directory at path with 0o755 without
// creating missing parents or swallowing os.ErrExist.
func MkdirShared(path string) error {
	if strings.TrimSpace(path) == "" {
		panic("zfs: MkdirShared requires non-empty path")
	}
	if err := os.Mkdir(path, sharedDirPerm); err != nil {
		return fmt.Errorf("zfs: mkdir shared %s: %w", path, err)
	}
	return nil
}

// EnsurePrivateDir makes path exist as a non-symlink directory owned by the
// current effective UID with mode 0o700. It rejects symlinks, non-directories,
// foreign-owned directories, filesystem roots, and world-writable or sticky
// shared directories (such as /tmp) instead of following or chmodding them.
// Existing owned non-shared directories with broader modes (such as 0o755 or
// 0o750) are tightened to 0o700 via an O_NOFOLLOW file descriptor.
func EnsurePrivateDir(path string) error {
	clean, euid, err := preparePrivateDirPath("ensure", path)
	if err != nil {
		return err
	}

	linfo, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(clean, privateDirPerm); mkErr != nil {
			if errors.Is(mkErr, os.ErrNotExist) {
				if pErr := os.MkdirAll(filepath.Dir(clean), privateDirPerm); pErr != nil {
					return fmt.Errorf("zfs: ensure private dir %s: %w", path, pErr)
				}
				mkErr = os.Mkdir(clean, privateDirPerm)
			}
			if mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return fmt.Errorf("zfs: ensure private dir %s: %w", path, mkErr)
			}
		}
		linfo, err = os.Lstat(clean)
	}
	if err != nil {
		return fmt.Errorf("zfs: lstat private dir %s: %w", path, err)
	}
	if err := validatePrivateDirInfo(path, linfo, euid); err != nil {
		return err
	}

	f, err := os.OpenFile(clean, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("zfs: open private dir %s: %w", path, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("zfs: fstat private dir %s: %w", path, err)
	}
	if err := validatePrivateDirInfo(path, finfo, euid); err != nil {
		return err
	}
	if finfo.Mode().Perm() != privateDirPerm {
		if err := f.Chmod(privateDirPerm); err != nil {
			return fmt.Errorf("zfs: chmod private dir %s: %w", path, err)
		}
	}
	return nil
}

// VerifyPrivateDir checks that path already exists as a non-symlink directory
// owned by the current effective UID with no group or other permissions
// (0o700). It never creates or modifies path, and preserves os.ErrNotExist when
// path is absent.
func VerifyPrivateDir(path string) error {
	clean, euid, err := preparePrivateDirPath("verify", path)
	if err != nil {
		return err
	}
	return verifyPrivateDir(path, clean, euid)
}

// AdoptPrivateDir verifies that path already exists as a non-symlink directory
// owned by the current effective UID with mode 0o700, transparently tightening
// legacy owner-only-writable directories (such as 0o755 or 0o750) to 0o700 via
// an O_NOFOLLOW file descriptor. It never creates missing directories
// (preserving os.ErrNotExist) and refuses to modify group-writable,
// world-writable, sticky, symlinked, or foreign-owned paths.
func AdoptPrivateDir(path string) error {
	clean, euid, err := preparePrivateDirPath("adopt", path)
	if err != nil {
		return err
	}
	return adoptPrivateDir(path, clean, euid)
}

// VerifyOwnedSocket checks that path exists as a non-symlink Unix domain socket
// owned by the current effective UID. It preserves os.ErrNotExist when path is
// absent.
func VerifyOwnedSocket(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("zfs: verify socket: empty path")
	}
	euid := os.Geteuid()
	if euid < 0 {
		return fmt.Errorf("zfs: invalid effective uid %d", euid)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("zfs: lstat socket %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("zfs: socket %s must not be a symlink", path)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("zfs: %s is not a unix socket", path)
	}
	owned, err := ownedByUID(fi, euid)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("zfs: socket %s is not owned by current user", path)
	}
	return nil
}

// TryLock attempts a non-blocking exclusive flock on <stateDir>/<name>.lock.
// When held by another process, it returns a *LockError wrapping ErrLocked.
func TryLock(stateDir, name string) (UnlockFunc, error) {
	lockPath := validateLockPath("TryLock", stateDir, name)
	if err := EnsureDir(stateDir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, filePerm)
	if err != nil {
		return nil, fmt.Errorf("zfs: open lock %s: %w", lockPath, err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		writeLockPID(f)
		return unlockClosure(f), nil
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		_ = f.Close()
		return nil, fmt.Errorf("zfs: flock %s: %w", lockPath, err)
	}
	holderPID, stalePID := resolveLockHolder(f)
	_ = f.Close()
	return nil, &LockError{Path: lockPath, HolderPID: holderPID, StalePID: stalePID}
}

// ProbeLock checks without side effects whether <stateDir>/<name>.lock is
// currently held by another process. It never creates missing directories or
// lock files, never writes or truncates, and refuses symlinks and non-regular
// files.
func ProbeLock(stateDir, name string) (holderPID int, locked bool, err error) {
	lockPath := validateLockPath("ProbeLock", stateDir, name)
	f, err := os.OpenFile(lockPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return 0, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return 0, false, fmt.Errorf("zfs: lock %s must not be a symlink: %w", lockPath, err)
		}
		if errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) {
			return 0, false, fmt.Errorf("zfs: lock %s is not a regular file: %w", lockPath, err)
		}
		return 0, false, fmt.Errorf("zfs: probe lock %s: %w", lockPath, err)
	}
	fi, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return 0, false, fmt.Errorf("zfs: fstat lock %s: %w", lockPath, statErr)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return 0, false, fmt.Errorf("zfs: lock %s is not a regular file", lockPath)
	}
	// LOCK_SH works on O_RDONLY descriptors over NFS/CIFS and allows concurrent
	// read-only probes without self-contention while still conflicting with LOCK_EX.
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return 0, false, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		holderPID, _ = resolveLockHolder(f)
		_ = f.Close()
		return holderPID, true, nil
	}
	_ = f.Close()
	return 0, false, fmt.Errorf("zfs: flock %s: %w", lockPath, err)
}

// Lock takes a process-wide exclusive flock on <stateDir>/<name>.lock, waiting
// until acquired or ctx is done.
func Lock(ctx context.Context, stateDir, name string) (UnlockFunc, error) {
	if ctx == nil {
		panic("zfs: Lock requires non-nil context")
	}
	unlock, err := TryLock(stateDir, name)
	if err == nil || !errors.Is(err, ErrLocked) {
		return unlock, err
	}
	var lastErr *LockError
	errors.As(err, &lastErr)

	for {
		select {
		case <-ctx.Done():
			holderPID, stalePID := lastErr.HolderPID, lastErr.StalePID
			if holderPID > 0 && !ProcessAlive(holderPID) {
				stalePID = holderPID
				holderPID = 0
			}
			return nil, &LockError{
				Path:      lastErr.Path,
				HolderPID: holderPID,
				StalePID:  stalePID,
				Cause:     ctx.Err(),
			}
		case <-time.After(50 * time.Millisecond):
		}
		unlock, err = TryLock(stateDir, name)
		if err == nil || !errors.Is(err, ErrLocked) {
			return unlock, err
		}
		if cur, ok := errors.AsType[*LockError](err); ok {
			switch {
			case cur.HolderPID > 0:
				lastErr.HolderPID = cur.HolderPID
				lastErr.StalePID = 0
			case cur.StalePID > 0:
				lastErr.HolderPID = 0
				lastErr.StalePID = cur.StalePID
			case lastErr.HolderPID > 0 && !ProcessAlive(lastErr.HolderPID):
				lastErr.StalePID = lastErr.HolderPID
				lastErr.HolderPID = 0
			}
		}
	}
}

// WaitUnlocked blocks until <stateDir>/<name>.lock is not held by any process or ctx is done.
func WaitUnlocked(ctx context.Context, stateDir, name string) error {
	unlock, err := Lock(ctx, stateDir, name)
	if err != nil {
		return err
	}
	unlock()
	return nil
}

// ProcessAlive reports whether a process with the given positive PID exists.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// AtomicWrite replaces path's contents with data via temp+sync+rename
// in the same directory. A crash mid-write can never leave a half-
// truncated file at path — only the previous good state, or the new
// good state. The parent directory must already exist (callers
// typically pair this with EnsureDir on the parent). Mode is 0o600.
func AtomicWrite(path string, data []byte) error {
	return atomicWriteWithMode(path, data, filePerm)
}

// OpenAppendLog opens path in append-create mode with 0o600 without following
// trailing symlinks, and verifies via fstat that the opened descriptor is a
// regular file owned by the current effective UID with no group/other
// permissions. Caller closes.
func OpenAppendLog(path string) (*File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("zfs: open append log: empty path")
	}
	euid := os.Geteuid()
	if euid < 0 {
		return nil, fmt.Errorf("zfs: invalid effective uid %d", euid)
	}
	// O_NONBLOCK prevents hanging if an attacker pre-created a readerless FIFO.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, filePerm)
	if err != nil {
		return nil, fmt.Errorf("zfs: open append log %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("zfs: fstat append log %s: %w", path, err)
	}
	if err := validateAppendLogInfo(path, fi, euid); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := syscall.SetNonblock(int(f.Fd()), false); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("zfs: configure append log %s: %w", path, err)
	}
	return f, nil
}

// RemoveIfPresent deletes a single file or empty dir at path. A
// missing path is success (no-op), not an error — most callers want
// "make sure this is gone" semantics on socket/tmp/marker cleanup.
// Use RemoveTree for recursive removal.
func RemoveIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("zfs: remove %s: %w", path, err)
	}
	return nil
}

// RemoveTree deletes path and everything under it. Missing path is
// success (mirrors os.RemoveAll). For wiping per-invocation state
// dirs, stale bare clones, dead worktrees.
func RemoveTree(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("zfs: remove tree %s: %w", path, err)
	}
	return nil
}

// Symlink creates link pointing at target.
func Symlink(target, link string) error {
	return os.Symlink(target, link)
}

// Exists reports whether os.Stat(path) did not return os.ErrNotExist.
//
// Do not use Exists for check-then-act sequences (races with concurrent
// mutations — use atomic primitives such as MkdirShared or direct Open/Read) or
// when file type or non-missing errors matter (Exists conflates directories,
// FIFOs, sockets, and errors like EACCES/ELOOP into true; call Stat or Lstat
// directly instead).
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// Missing is the inverse of Exists (true only when os.Stat returns
// os.ErrNotExist).
//
// Do not use Missing for check-then-act guards or when distinguishing file
// types or hard errors (EACCES, ELOOP, ENOTDIR) from absence; call Stat or
// Lstat directly or use an atomic mutator.
func Missing(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// IsExecutableFile reports whether path names a regular file (or a symlink to
// one) with at least one execute bit set (owner, group, or other). Used by
// binary-resolution code that walks PATH or probes well-known install dirs for
// an existing tommy/mise/etc. False on any error (missing, permission denied)
// or non-regular file (directory, FIFO, socket) — callers continue the search
// instead of aborting.
func IsExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// LookPathIn searches pathEnv (a PATH-style list) for an executable regular
// file named name, skipping empty segments so CWD is never implicitly searched.
func LookPathIn(pathEnv, name string) (string, bool) {
	if name == "" || name == "." || name == ".." || pathEnv == "" || strings.ContainsAny(name, "/"+string(filepath.Separator)) {
		return "", false
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if IsExecutableFile(cand) {
			return cand, true
		}
	}
	return "", false
}

// ValidateRegularFileTarget verifies that path either does not exist yet or is
// already a regular file (never a trailing symlink, directory, FIFO, or socket).
func ValidateRegularFileTarget(path string) error {
	if strings.TrimSpace(path) == "" {
		panic("zfs: ValidateRegularFileTarget requires non-empty path")
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if IsMissingErr(err) {
			return nil
		}
		return fmt.Errorf("zfs: lstat %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("zfs: target %s must not be a symlink: %w", path, ErrPathEscape)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("zfs: target %s is not a regular file", path)
	}
	return nil
}

// IsMissingErr reports whether err signals "no such file or
// directory" (or a wrapped equivalent). Use this instead of importing
// "os" for errors.Is(err, os.ErrNotExist) — same predicate, no
// `import "os"` in business logic.
func IsMissingErr(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}

// IsExistErr reports whether err signals "file already exists" (or a wrapped
// equivalent). Use this instead of importing "os" for errors.Is(err, os.ErrExist).
func IsExistErr(err error) bool {
	return errors.Is(err, os.ErrExist)
}

// Stat is a thin chokepoint for stat(2). No convention to enforce;
// exposed so business logic doesn't import "os" just for one call.
// FileInfo is os.FileInfo (interface from io/fs).
func Stat(path string) (FileInfo, error) { return os.Stat(path) }

// Lstat is a thin chokepoint for lstat(2), inspecting path without following a
// trailing symlink.
func Lstat(path string) (FileInfo, error) { return os.Lstat(path) }

// SameFile reports whether fi1 and fi2 describe the same underlying file
// (inode + device on Unix). Used by alpha's file teardown to verify a path has
// not been atomically replaced by a newer writer before unlinking.
func SameFile(fi1, fi2 FileInfo) bool { return os.SameFile(fi1, fi2) }

// Read is a thin chokepoint for reading a whole file into memory.
// Same reason as Stat: avoid `import "os"` in business logic. Use
// for small config/manifest files; for large files stream via Open.
func Read(path string) ([]byte, error) { return os.ReadFile(path) }

// Open opens path for reading. Caller closes. Thin chokepoint.
func Open(path string) (*File, error) { return os.Open(path) }

// ReadDir returns the directory entries of name. Thin chokepoint;
// no convention to enforce. Use for listing worktrees, level logs.
func ReadDir(name string) ([]os.DirEntry, error) { return os.ReadDir(name) }

// Getwd returns the current working dir. Thin chokepoint so cmd/
// can drop `import "os"` for this one call.
func Getwd() (string, error) { return os.Getwd() }

// Chdir changes the current working dir. Thin chokepoint, same reason
// as Getwd. Errors if dir does not exist or is not a directory.
func Chdir(dir string) error { return os.Chdir(dir) }

// SystemTempDir returns the OS-wide temp dir ($TMPDIR or /tmp). This
// is NOT the per-invocation tmp dir — that lives at
// <SystemTempDir>/zordon-<fsHash>/ and is computed at the call site.
// Exposed here so callers don't need `import "os"` for one call.
func SystemTempDir() string { return os.TempDir() }

// ZordonHome resolves the directory holding zordon's host-wide state
// (shared mise install, toolchain cache, port registry, bare-clone
// mirrors). A non-empty override (after trimming whitespace) wins: a
// leading "~" or "~/" is expanded against the user's home directory and
// the result is resolved to an absolute path. An empty override defaults
// to <UserHomeDir>/.zordon (resolved to an absolute path). Returns an
// error when the home directory cannot be determined or the path cannot
// be resolved to an absolute path.
//
// This is the ONLY function that resolves the home path. Per-binary
// `main()` calls it once at startup with the flag value; everything
// downstream takes the resolved string as a parameter. zordon's env-
// var bridge (ZORDON_HOME) is handled by the flag library (ff env-
// prefix), not by this function — keeps env reads out of business
// logic.
func ZordonHome(override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		p, err := NewPathBuilder("", UserPath()).Build(trimmed)
		if err != nil {
			return "", err
		}
		abs, err := filepath.Abs(p.String())
		if err != nil {
			return "", fmt.Errorf("zfs: resolve zordon home %q: %w", p.String(), err)
		}
		return abs, nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("zfs: resolve user home dir: %w", err)
	}
	defaultHome := filepath.Join(h, ".zordon")
	abs, err := filepath.Abs(defaultHome)
	if err != nil {
		return "", fmt.Errorf("zfs: resolve zordon home %q: %w", defaultHome, err)
	}
	return abs, nil
}

// AtomicWriteKeepingMode is AtomicWrite that leaves an existing file's
// permissions alone. AtomicWrite always lands on filePerm, which is right for
// the private state zordon owns but wrong when it is editing a fragment of a
// file somebody else created: a 0644 config silently becoming 0600 can break
// whatever else reads it.
//
// A file that does not exist yet is created with AtomicWrite's own mode.
func AtomicWriteKeepingMode(path string, data []byte) error {
	mode := filePerm
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		if perm := fi.Mode().Perm(); perm != 0 {
			mode = perm
		}
	}
	return atomicWriteWithMode(path, data, mode)
}

// Resolve joins a manifest-supplied relative path onto base and reports
// whether the result stays inside base. It is the containment primitive for
// every path that comes out of an Alphasfile: a generated file's target, a
// template's source. An absolute rel, a "../" climb and a symlink-free
// traversal all resolve to ok=false.
//
// base is assumed already trustworthy (an invocation dir, a project root).
// The returned path is cleaned and absolute whenever base is.
func Resolve(base, rel string) (path string, ok bool) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", false
	}
	base = filepath.Clean(base)
	path = filepath.Clean(filepath.Join(base, rel))
	return path, Within(base, path)
}

// EvalExisting resolves symlinks in the deepest existing ancestor of path and
// re-joins the components that do not exist yet.
//
// filepath.EvalSymlinks fails outright when the leaf is missing, which is the
// normal case for a file about to be created — so a containment check that
// wants to see through symlinks cannot use it directly. Pair this with Within
// to ask "where does this path REALLY land?" rather than "what does it spell?".
//
// Resolution follows POSIX semantics left-to-right: symlinks are expanded
// before applying "..", traversing ".." past a missing component returns
// os.ErrNotExist, traversing through a non-directory returns syscall.ENOTDIR,
// and symlink loops return an error.
func EvalExisting(path string) (string, error) {
	if path == "" {
		return ".", nil
	}
	return evalExistingWalk(path)
}

// Within reports whether path is base itself or lies beneath it. Both are
// cleaned first; neither is required to exist.
func Within(base, path string) bool {
	base, path = filepath.Clean(base), filepath.Clean(path)
	if path == base {
		return true
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ServiceCwd is the canonical "where does this service work from?"
// answer: the checkout root joined with the service's exe offset.
// Single source of truth across the codebase — the resolved value is
// baked into Service.Runtime.Dir at eval time, exposed to HCL as
// `fs::src()`, and read by alpha for build cwd, runtime cwd, and
// provision cwd. Adding a new consumer means calling THIS function,
// not re-deriving the join inline.
//
// `exe` semantics:
//
//   - "" / "."         ⇒ the checkout itself (no offset).
//   - relative path    ⇒ joined to checkout; the result is the dir
//     where the user holds go.mod / Cargo.toml /
//     package.json.
//   - absolute path    ⇒ returned verbatim (escape hatch; not used
//     by current HCL grammar but kept robust).
//
// Empty `checkout` returns "" — callers (use-only crate installs)
// fall back to their own cwd policy.
func ServiceCwd(checkout, exe string) string {
	if checkout == "" {
		return ""
	}
	exe = strings.TrimSpace(exe)
	if exe == "" || exe == "." {
		return checkout
	}
	if filepath.IsAbs(exe) {
		return filepath.Clean(exe)
	}
	return filepath.Clean(filepath.Join(checkout, exe))
}

// CheckSpawnCwd validates a resolved service working directory (the output
// of ServiceCwd) before it is handed to os/exec as cmd.Dir. It is the
// spawn-time companion to the eval-time ServiceCwd builder.
//
// Why it exists: os/exec reports a missing cwd as a fork/exec PathError
// against cmd.Path — the toolchain binary — not against the directory. So a
// build/runtime spawned with a vanished checkout subdir surfaces as
// "fork/exec <…>/go: no such file or directory", pointing at a healthy
// binary. This check turns that red herring into the real cause.
//
// dir "" is a no-op (use-only installs leave cmd.Dir unset). exe is the
// src{} exe offset (may be "") used only to enrich the message.
func CheckSpawnCwd(dir, exe string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("working directory is not a directory: %s", dir)
	case !IsMissingErr(err):
		return err // permission-denied etc. — surface verbatim
	}
	if exe = strings.TrimSpace(exe); exe != "" && exe != "." {
		return fmt.Errorf("working directory does not exist: %s (src exe %q not found in checkout — removed upstream?)", dir, exe)
	}
	return fmt.Errorf("working directory does not exist: %s", dir)
}

// Resolver computes the on-disk paths that depend on a single zordon
// run's context — the directory it was invoked from and that run's
// FsHash. It is the intended single home for every derived path in
// zordon: as call sites stop hand-rolling filepath.Join's, their
// methods move here so exactly one place knows the layout.
//
// Either field may be "" when the caller doesn't have it (alpha, for
// instance, recovers only the hash from its socket path). Each method
// documents which fields it relies on.
//
// A Resolver narrows by refinement: ForToolchain returns a clone carrying
// extra scope (the toolchain's resolved env), and scope-specific queries
// (ToolBinDirs) read that state instead of taking it as arguments. Because
// every field is a value type, the value receiver IS the clone — refinement
// needs no copy machinery.
type Resolver struct {
	dir  string
	hash string
	// toolchain scope, set by ForToolchain; tcScoped guards the queries
	// that require it. Empty/false on an unrefined Resolver.
	tcScoped       bool
	tcResolvedPATH string
	tcBasePATH     string
}

// NewResolver builds a Resolver for the run rooted at dir with FsHash
// hash.
func NewResolver(dir, hash string) Resolver { return Resolver{dir: dir, hash: hash} }

// ForToolchain returns a clone scoped to a toolchain whose `mise env`
// produced resolvedPATH, layered over basePATH (the PATH handed to mise).
// The clone is what ToolBinDirs reads. Value receiver → the original is
// untouched and no deep-copy is needed (every field is a value type).
func (r Resolver) ForToolchain(resolvedPATH, basePATH string) Resolver {
	r.tcScoped = true
	r.tcResolvedPATH = resolvedPATH
	r.tcBasePATH = basePATH
	return r
}

// AlphaLogFile resolves where a leaf alpha logs. A non-empty override
// (the operator's explicit path) is returned unchanged; otherwise it
// falls back to a stable, easy-to-tail file in the system temp dir,
// namespaced by FsHash so runs from different workspaces never clobber
// one shared alpha.log. The fallback relies on hash.
func (r Resolver) AlphaLogFile(override string) string {
	if override != "" {
		return override
	}
	return filepath.Join(SystemTempDir(), "alpha-"+r.hash+".log")
}

// ToolBinDirs returns the bin dir(s) the scoped toolchain contributes: the
// leading entries of its resolved PATH not present in the base PATH,
// stopping at the first entry that is. `mise env` prepends a tool's bin
// dir(s) to the PATH it is handed, so the genuinely-new dirs are a
// contiguous leading prefix; a shared dir already in the base (e.g. the
// zordon mise bin dir) is therefore excluded.
//
// Panics if the resolver isn't toolchain-scoped: calling it without
// ForToolchain is API misuse (a programmer error), not a runtime condition
// (AGENTS.md). The scope rather than arguments is what makes the two PATHs
// impossible to swap at the call site.
func (r Resolver) ToolBinDirs() []string {
	if !r.tcScoped {
		panic("zfs: Resolver.ToolBinDirs requires a toolchain scope — call ForToolchain first")
	}
	if r.tcResolvedPATH == "" {
		return nil
	}
	baseSet := make(map[string]struct{})
	for _, d := range filepath.SplitList(r.tcBasePATH) {
		if d != "" {
			baseSet[d] = struct{}{}
		}
	}
	var out []string
	for _, d := range filepath.SplitList(r.tcResolvedPATH) {
		if d == "" {
			continue
		}
		if _, ok := baseSet[d]; ok {
			break
		}
		out = append(out, d)
	}
	return out
}

// Copy streams src into dst with 0o600. Used for moving build
// artifacts into invocation bin dirs without going through `cp` and
// without inheriting an in-tree mode.
func Copy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("zfs: open src %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, filePerm)
	if err != nil {
		return fmt.Errorf("zfs: open dst %s: %w", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("zfs: copy %s -> %s: %w", src, dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("zfs: close %s: %w", dst, err)
	}
	return nil
}

// CreateTemp creates a new temporary file in dir with mode 0o600.
func CreateTemp(dir, pattern string) (*File, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, fmt.Errorf("zfs: tempfile in %s: %w", dir, err)
	}
	return f, nil
}

// AtomicWriteExecutable streams r into path with mode 0o755 via temp+sync+rename
// in the same directory so readers never observe a partial binary or ETXTBSY.
func AtomicWriteExecutable(path string, r io.Reader) error {
	if path == "" || r == nil {
		panic("zfs: AtomicWriteExecutable requires non-empty path and non-nil reader")
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("zfs: tempfile in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: write %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: sync %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(execFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: chmod %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("zfs: close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("zfs: rename %s -> %s: %w", tmpPath, path, err)
	}
	return nil
}

// UserHomeDir returns the current user's home directory.
func UserHomeDir() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("zfs: user home dir: %w", err)
	}
	return h, nil
}

// IsWorldWritableDir reports whether dir is a directory writable by other
// users (including sticky directories such as /tmp at 0o1777).
func IsWorldWritableDir(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	return info.IsDir() && info.Mode().Perm()&0o002 != 0, nil
}

// IsSafeFileRoot reports whether dir is a safe root directory for service file
// materialization: an absolute, non-root, non-shared-temp directory that is
// neither world-writable nor sticky. Symlinks are followed so target
// permissions (not link mode bits) are inspected; dangling symlinks and
// non-directories are rejected, while not-yet-created directories are allowed.
func IsSafeFileRoot(dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || !filepath.IsAbs(trimmed) {
		return false
	}
	clean := filepath.Clean(trimmed)
	if isForbiddenFileRoot(clean) {
		return false
	}
	resolved, err := EvalExisting(clean)
	if err != nil {
		return false
	}
	if isForbiddenFileRoot(filepath.Clean(resolved)) {
		return false
	}
	fi, err := os.Stat(clean)
	if err == nil {
		return fi.IsDir() && fi.Mode()&os.ModeSticky == 0 && fi.Mode().Perm()&0o002 == 0
	}
	if !IsMissingErr(err) {
		return false
	}
	if _, lerr := os.Lstat(clean); !IsMissingErr(lerr) {
		return false
	}
	return true
}

// OwnedByCurrentUser reports whether path is owned by the current effective UID.
// For symlinks, both the link itself and its target must be owned by the caller.
func OwnedByCurrentUser(path string) (bool, error) {
	euid := os.Geteuid()
	if euid < 0 {
		return false, fmt.Errorf("zfs: invalid effective uid %d", euid)
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	owned, err := ownedByUID(linfo, euid)
	if err != nil || !owned {
		return owned, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		return ownedByUID(info, euid)
	}
	return true, nil
}

const (
	execFilePerm   os.FileMode = 0o755
	privateDirPerm os.FileMode = 0o700
)

func preparePrivateDirPath(op, path string) (string, int, error) {
	if strings.TrimSpace(path) == "" {
		return "", 0, fmt.Errorf("zfs: %s private dir: empty path", op)
	}
	clean := filepath.Clean(path)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", 0, fmt.Errorf("zfs: resolve private dir %s: %w", path, err)
	}
	if filepath.Dir(abs) == abs {
		return "", 0, fmt.Errorf("zfs: private dir %s must not be a filesystem root", path)
	}
	euid := os.Geteuid()
	if euid < 0 {
		return "", 0, fmt.Errorf("zfs: invalid effective uid %d", euid)
	}
	return clean, euid, nil
}

func adoptPrivateDir(origPath, clean string, euid int) error {
	linfo, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("zfs: lstat private dir %s: %w", origPath, err)
	}
	if linfo.IsDir() && linfo.Mode()&(os.ModeSymlink|os.ModeSticky) == 0 &&
		linfo.Mode().Perm()&0o022 == 0 && linfo.Mode().Perm()&0o077 != 0 {
		owned, err := ownedByUID(linfo, euid)
		if err != nil {
			return err
		}
		if owned {
			if err := tightenLegacyPrivateDir(origPath, clean, euid); err != nil {
				return err
			}
		}
	}
	return verifyPrivateDir(origPath, clean, euid)
}

func tightenLegacyPrivateDir(origPath, clean string, euid int) error {
	f, err := os.OpenFile(clean, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("zfs: open private dir %s: %w", origPath, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("zfs: fstat private dir %s: %w", origPath, err)
	}
	if err := validatePrivateDirInfo(origPath, finfo, euid); err != nil {
		return err
	}
	if perm := finfo.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("zfs: private dir %s has group/other write permissions %04o", origPath, perm)
	}
	if finfo.Mode().Perm() != privateDirPerm {
		if err := f.Chmod(privateDirPerm); err != nil {
			return fmt.Errorf("zfs: chmod private dir %s: %w", origPath, err)
		}
	}
	return nil
}

func verifyPrivateDir(origPath, clean string, euid int) error {
	linfo, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("zfs: lstat private dir %s: %w", origPath, err)
	}
	if err := validatePrivateDirInfo(origPath, linfo, euid); err != nil {
		return err
	}
	if perm := linfo.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("zfs: private dir %s has group/other permissions %04o", origPath, perm)
	}
	return nil
}

func validatePrivateDirInfo(path string, info os.FileInfo, euid int) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("zfs: private dir %s must not be a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("zfs: private dir %s is not a directory", path)
	}
	owned, err := ownedByUID(info, euid)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("zfs: private dir %s is not owned by current user", path)
	}
	if info.Mode()&os.ModeSticky != 0 || info.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("zfs: private dir %s must not be world-writable or sticky", path)
	}
	return nil
}

func validateAppendLogInfo(path string, info os.FileInfo, euid int) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("zfs: append log %s must be a regular file", path)
	}
	owned, err := ownedByUID(info, euid)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("zfs: append log %s is not owned by current user", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("zfs: append log %s has group/other permissions %04o", path, perm)
	}
	return nil
}

func atomicWriteWithMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("zfs: tempfile in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op if rename succeeded
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: write %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: sync %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zfs: chmod %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("zfs: close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("zfs: rename %s -> %s: %w", tmpPath, path, err)
	}
	return nil
}

func isForbiddenFileRoot(clean string) bool {
	if filepath.Dir(clean) == clean {
		return true
	}
	if clean == "/tmp" || clean == "/private/tmp" {
		return true
	}
	sysTmp := filepath.Clean(os.TempDir())
	if filepath.IsAbs(sysTmp) {
		if clean == sysTmp {
			return true
		}
		if realSysTmp, err := EvalExisting(sysTmp); err == nil && clean == filepath.Clean(realSysTmp) {
			return true
		}
	}
	return false
}

func ownedByUID(info os.FileInfo, euid int) (bool, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, fmt.Errorf("zfs: cannot inspect owner of %s", info.Name())
	}
	return int64(st.Uid) == int64(euid), nil
}

func validateLockPath(op, stateDir, name string) string {
	if stateDir == "" || strings.TrimSpace(name) == "" {
		panic("zfs: " + op + " requires non-empty stateDir and name")
	}
	cleanName := sanitizeLockName(name)
	if cleanName == "" {
		panic(fmt.Sprintf("zfs: %s name %q sanitizes to empty", op, name))
	}
	return filepath.Join(stateDir, cleanName+".lock")
}

func sanitizeLockName(name string) string {
	s := strings.NewReplacer("/", "-", ":", "-", "\\", "-").Replace(strings.TrimSpace(name))
	return strings.TrimLeft(s, ".-")
}

func unlockClosure(f *os.File) UnlockFunc {
	return func() {
		_ = f.Truncate(0)
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func resolveLockHolder(f *os.File) (holderPID, stalePID int) {
	pid := readLockPID(f)
	if pid > 0 && ProcessAlive(pid) {
		return pid, 0
	}
	time.Sleep(10 * time.Millisecond)
	pid = readLockPID(f)
	if pid <= 0 {
		return 0, 0
	}
	if ProcessAlive(pid) {
		return pid, 0
	}
	return 0, pid
}

func writeLockPID(f *os.File) {
	b := []byte(strconv.Itoa(os.Getpid()) + "\n")
	if _, err := f.WriteAt(b, 0); err == nil {
		_ = f.Truncate(int64(len(b)))
	}
}

func readLockPID(f *os.File) int {
	var buf [32]byte
	n, _ := f.ReadAt(buf[:], 0)
	if n <= 0 {
		return 0
	}
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// evalExistingWalk resolves symlinks left-to-right across existing components
// and appends any non-existent tail. Resolving component-by-component avoids
// collapsing "symlink/.." lexically before seeing where "symlink" leads.
func evalExistingWalk(path string) (string, error) {
	const maxSymlinkHops = 40

	cur, queue := splitPathSegments(path)
	trailingSlash := len(path) > 0 && os.IsPathSeparator(path[len(path)-1])
	hops := 0
	missing := false

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]

		switch seg {
		case ".":
			if cur == "" {
				cur = "."
			}
			continue
		case "..":
			if missing {
				return "", fmt.Errorf("zfs: %s traverses missing component before '..': %w", path, os.ErrNotExist)
			}
			cur = stepParent(cur)
			continue
		}

		if missing {
			cur = filepath.Join(cur, seg)
			continue
		}

		next := seg
		if cur != "" {
			next = filepath.Join(cur, seg)
		}
		fi, err := os.Lstat(next)
		if err != nil {
			if IsMissingErr(err) {
				cur = next
				missing = true
				continue
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("zfs: too many symlinks resolving %s", path)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if target == "" {
				return "", &os.PathError{Op: "readlink", Path: next, Err: os.ErrNotExist}
			}
			if len(queue) == 0 && os.IsPathSeparator(target[len(target)-1]) {
				trailingSlash = true
			}
			tAnchor, tSegs := splitPathSegments(target)
			if tAnchor != "" {
				cur = tAnchor
			}
			queue = append(tSegs, queue...)
			continue
		}
		if (len(queue) > 0 || trailingSlash) && !fi.IsDir() {
			return "", &os.PathError{Op: "lstat", Path: next, Err: syscall.ENOTDIR}
		}
		cur = next
	}
	if cur == "" {
		return ".", nil
	}
	return cur, nil
}

func splitPathSegments(p string) (anchor string, segs []string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	if len(rest) > 0 && os.IsPathSeparator(rest[0]) {
		anchor = vol + string(filepath.Separator)
	} else {
		anchor = vol
	}
	start := 0
	for i := 0; i <= len(rest); i++ {
		if i == len(rest) || os.IsPathSeparator(rest[i]) {
			if i > start {
				segs = append(segs, rest[start:i])
			}
			start = i + 1
		}
	}
	return anchor, segs
}

func stepParent(cur string) string {
	if cur == "" || cur == "." {
		return ".."
	}
	if cur == ".." || strings.HasSuffix(cur, string(filepath.Separator)+"..") {
		return filepath.Join(cur, "..")
	}
	return filepath.Dir(cur)
}
