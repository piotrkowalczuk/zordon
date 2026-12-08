package zlock

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkspaceKeychain_TryLockZordon(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(t.TempDir())

	unlock, err := kc.TryLockZordon()
	if err != nil {
		t.Fatalf("TryLockZordon: %v", err)
	}
	if _, err := kc.TryLockZordon(); !errors.Is(err, ErrLocked) {
		unlock()
		t.Fatalf("second TryLockZordon = %v, want ErrLocked", err)
	}
	unlock()

	unlock2, err := kc.TryLockZordon()
	if err != nil {
		t.Fatalf("TryLockZordon after unlock: %v", err)
	}
	unlock2()
}

func TestWorkspaceKeychain_LockAlphaAndWaitUnlockedAlpha(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(t.TempDir())

	synctest.Test(t, func(t *testing.T) {
		if kc.IsAlphaLockedBy(os.Getpid()) {
			t.Fatal("IsAlphaLockedBy true before LockAlpha")
		}
		unlock, err := kc.LockAlpha(t.Context())
		if err != nil {
			t.Fatalf("LockAlpha: %v", err)
		}
		if !kc.IsAlphaLockedBy(os.Getpid()) {
			t.Fatal("IsAlphaLockedBy(self) false while holding LockAlpha")
		}
		if kc.IsAlphaLockedBy(os.Getpid() + 100000) {
			t.Fatal("IsAlphaLockedBy(otherPID) true while held by self")
		}
		go func() {
			select {
			case <-time.After(150 * time.Millisecond):
			case <-t.Context().Done():
			}
			unlock()
		}()

		if err := kc.WaitUnlockedAlpha(t.Context()); err != nil {
			t.Fatalf("WaitUnlockedAlpha: %v", err)
		}
		if kc.IsAlphaLockedBy(os.Getpid()) {
			t.Fatal("IsAlphaLockedBy true after unlock")
		}
	})
}

func TestGlobalKeychain(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	ctx := t.Context()

	unlockReg, err := kc.LockRegistry(ctx)
	if err != nil {
		t.Fatalf("LockRegistry: %v", err)
	}
	unlockReg()

	unlockMise, err := kc.LockMise(ctx)
	if err != nil {
		t.Fatalf("LockMise: %v", err)
	}
	unlockMise()

	unlockTool, err := kc.LockTool(ctx, "aqua:etcd-io/etcd", "3.5")
	if err != nil {
		t.Fatalf("LockTool: %v", err)
	}
	unlockTool()

	unlockRepo, err := kc.LockRepo(ctx, "github.com/acme/infra")
	if err != nil {
		t.Fatalf("LockRepo: %v", err)
	}
	unlockRepo()
}

func TestGlobalKeychain_LockPins(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	project := filepath.Join(t.TempDir(), "zordon.lock")

	unlock, err := kc.LockPins(t.Context(), project)
	if err != nil {
		t.Fatalf("LockPins: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := kc.LockPins(ctx, project); !errors.Is(err, context.DeadlineExceeded) {
		unlock()
		t.Fatalf("second LockPins of one project = %v, want it to wait", err)
	}
	other, err := kc.LockPins(t.Context(), filepath.Join(t.TempDir(), "zordon.lock"))
	if err != nil {
		unlock()
		t.Fatalf("LockPins of another project: %v", err)
	}
	other()
	unlock()

	again, err := kc.LockPins(t.Context(), project)
	if err != nil {
		t.Fatalf("LockPins after unlock: %v", err)
	}
	again()
}

func TestGlobalKeychain_TryLockPort(t *testing.T) {
	var zero GlobalKeychain
	if zero.IsSet() {
		t.Fatal("zero GlobalKeychain.IsSet() = true; want false")
	}

	kc := NewGlobalKeychain(t.TempDir())
	if !kc.IsSet() {
		t.Fatal("initialized GlobalKeychain.IsSet() = false; want true")
	}

	unlock, err := kc.TryLockPort(20001)
	if err != nil {
		t.Fatalf("TryLockPort: %v", err)
	}
	if _, err := kc.TryLockPort(20001); !errors.Is(err, ErrLocked) {
		unlock()
		t.Fatalf("second TryLockPort(20001) = %v, want ErrLocked", err)
	}
	other, err := kc.TryLockPort(20002)
	if err != nil {
		unlock()
		t.Fatalf("TryLockPort(20002): %v", err)
	}
	other()
	unlock()

	again, err := kc.TryLockPort(20001)
	if err != nil {
		t.Fatalf("TryLockPort after unlock: %v", err)
	}
	again()
}

func TestGlobalKeychain_TryLockPort_invalidPortPanics(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	cases := map[string]struct {
		port int
	}{
		"negative":     {port: -1},
		"zero":         {port: 0},
		"above_uint16": {port: 65536},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("TryLockPort(%d) did not panic", c.port)
				}
			}()
			_, _ = kc.TryLockPort(c.port)
		})
	}
}

func TestWorkspaceKeychain_IsAlphaLockedBy_deadPID(t *testing.T) {
	wsDir := t.TempDir()
	kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
	deadPID := reapedChildPID(t)

	holdRawLockWithPID(t, filepath.Join(wsDir, "alpha.lock"), deadPID)

	if kc.IsAlphaLockedBy(deadPID) {
		t.Errorf("IsAlphaLockedBy(%d) = true for dead process; want false", deadPID)
	}
	if !kc.IsAlphaLockedBy(0) {
		t.Error("IsAlphaLockedBy(0) = false while alpha.lock is held by another fd; want true")
	}
}

func TestGlobalKeychain_LockTool_noDelimiterCollisionAndLongName(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	ctx := t.Context()

	u1, err := kc.LockTool(ctx, "a-b", "c")
	if err != nil {
		t.Fatalf("LockTool(a-b, c): %v", err)
	}
	defer u1()

	shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	for _, pair := range [][2]string{{"a", "b-c"}, {"a/b", "c"}, {"a:b", "c"}} {
		u, err := kc.LockTool(shortCtx, pair[0], pair[1])
		if err != nil {
			t.Fatalf("LockTool(%q, %q) collided with (a-b, c): %v", pair[0], pair[1], err)
		}
		u()
	}

	uLong, err := kc.LockTool(ctx, strings.Repeat("x", 300), strings.Repeat("y", 300))
	if err != nil {
		t.Fatalf("LockTool with >250-byte name failed: %v", err)
	}
	uLong()
}

func TestGlobalKeychain_LockRepo_noDelimiterCollisionAndLongName(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	ctx := t.Context()

	u1, err := kc.LockRepo(ctx, "github.com/a/b-c")
	if err != nil {
		t.Fatalf("LockRepo(b-c): %v", err)
	}
	defer u1()

	shortCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	for _, repo := range []string{"github.com/a/b/c", "github.com/a-b/c", "github.com/a:b/c"} {
		u, err := kc.LockRepo(shortCtx, repo)
		if err != nil {
			t.Fatalf("LockRepo(%q) collided with github.com/a/b-c: %v", repo, err)
		}
		u()
	}

	uLong, err := kc.LockRepo(ctx, "github.com/"+strings.Repeat("r", 300))
	if err != nil {
		t.Fatalf("LockRepo with >250-byte name failed: %v", err)
	}
	uLong()
}

func TestGlobalKeychain_LockPins_resolvesSymlinks(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	u, err := kc.LockPins(t.Context(), filepath.Join(realDir, "zordon.lock"))
	if err != nil {
		t.Fatalf("LockPins(real): %v", err)
	}
	defer u()

	shortCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := kc.LockPins(shortCtx, filepath.Join(linkDir, "zordon.lock")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockPins(symlink) = %v; want DeadlineExceeded (must share lockfile with real path)", err)
	}
}

func reapedChildPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run no-op child: %v", err)
	}
	return cmd.Process.Pid
}

func holdRawLockWithPID(t *testing.T, lockPath string, pid int) {
	t.Helper()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		t.Fatalf("flock %s: %v", lockPath, err)
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		t.Fatalf("write pid to %s: %v", lockPath, err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	})
}
