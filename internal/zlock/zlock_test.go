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
	wsDir := t.TempDir()
	kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)

	synctest.Test(t, func(t *testing.T) {
		pid, locked, err := kc.ProbeAlphaLock()
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeAlphaLock before LockAlpha = (%d, %v, %v), want (0, false, nil)", pid, locked, err)
		}
		if _, statErr := os.Lstat(filepath.Join(wsDir, AlphaLockName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("ProbeAlphaLock created %s before LockAlpha (err=%v)", AlphaLockName, statErr)
		}
		unlock, err := kc.LockAlpha(t.Context())
		if err != nil {
			t.Fatalf("LockAlpha: %v", err)
		}
		pid, locked, err = kc.ProbeAlphaLock()
		if err != nil || !locked || pid != os.Getpid() {
			t.Fatalf("ProbeAlphaLock while holding LockAlpha = (%d, %v, %v), want (%d, true, nil)", pid, locked, err, os.Getpid())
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
		pid, locked, err = kc.ProbeAlphaLock()
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeAlphaLock after unlock = (%d, %v, %v), want (0, false, nil)", pid, locked, err)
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

func TestWorkspaceKeychain_ProbeAlphaLock_deadPID(t *testing.T) {
	wsDir := t.TempDir()
	kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
	deadPID := reapedChildPID(t)

	holdRawLockWithPID(t, filepath.Join(wsDir, AlphaLockName), deadPID)

	pid, locked, err := kc.ProbeAlphaLock()
	if err != nil {
		t.Fatalf("ProbeAlphaLock: %v", err)
	}
	if !locked {
		t.Error("ProbeAlphaLock locked = false while alpha.lock is held by another fd; want true")
	}
	if pid != 0 {
		t.Errorf("ProbeAlphaLock holderPID = %d for dead process %d; want 0", pid, deadPID)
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

func TestWorkspaceKeychain_ProbeAlphaLock(t *testing.T) {
	t.Run("missing dir has no side effects", func(t *testing.T) {
		kc := NewGlobalKeychain(t.TempDir())
		missingDir := filepath.Join(t.TempDir(), "workspaces", "missing")
		pid, locked, err := kc.ForWorkspace(missingDir).ProbeAlphaLock()
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeAlphaLock() = (%d, %v, %v), want (0, false, nil)", pid, locked, err)
		}
		if _, statErr := os.Lstat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("ProbeAlphaLock created missing dir %s (err=%v)", missingDir, statErr)
		}
	})

	t.Run("unlocked existing file", func(t *testing.T) {
		wsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(wsDir, AlphaLockName), []byte("12345\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		pid, locked, err := kc.ProbeAlphaLock()
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeAlphaLock() = (%d, %v, %v), want (0, false, nil)", pid, locked, err)
		}
	})

	t.Run("locked by live PID", func(t *testing.T) {
		wsDir := t.TempDir()
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		unlock, err := kc.LockAlpha(t.Context())
		if err != nil {
			t.Fatalf("LockAlpha: %v", err)
		}
		defer unlock()

		pid, locked, err := kc.ProbeAlphaLock()
		if err != nil || !locked || pid != os.Getpid() {
			t.Fatalf("ProbeAlphaLock() = (%d, %v, %v), want (%d, true, nil)", pid, locked, err, os.Getpid())
		}
	})

	t.Run("locked with stale dead PID", func(t *testing.T) {
		wsDir := t.TempDir()
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		deadPID := reapedChildPID(t)
		holdRawLockWithPID(t, filepath.Join(wsDir, AlphaLockName), deadPID)

		pid, locked, err := kc.ProbeAlphaLock()
		if err != nil || !locked || pid != 0 {
			t.Fatalf("ProbeAlphaLock() = (%d, %v, %v), want (0, true, nil)", pid, locked, err)
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		wsDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "target.lock")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(wsDir, AlphaLockName)); err != nil {
			t.Fatal(err)
		}
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		if pid, locked, err := kc.ProbeAlphaLock(); err == nil {
			t.Fatalf("ProbeAlphaLock(symlink) = (%d, %v, nil), want error", pid, locked)
		}
	})

	t.Run("directory rejected", func(t *testing.T) {
		wsDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(wsDir, AlphaLockName), 0o700); err != nil {
			t.Fatal(err)
		}
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		if pid, locked, err := kc.ProbeAlphaLock(); err == nil {
			t.Fatalf("ProbeAlphaLock(dir) = (%d, %v, nil), want error", pid, locked)
		}
	})

	t.Run("fifo rejected", func(t *testing.T) {
		wsDir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(wsDir, AlphaLockName), 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		if pid, locked, err := kc.ProbeAlphaLock(); err == nil {
			t.Fatalf("ProbeAlphaLock(fifo) = (%d, %v, nil), want error", pid, locked)
		}
	})

	t.Run("unreadable lock file fails closed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("ZORDON_REQUIRE_NONROOT=1: cannot test EACCES as root")
			}
			return
		}
		wsDir := t.TempDir()
		lockPath := filepath.Join(wsDir, AlphaLockName)
		if err := os.WriteFile(lockPath, nil, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })

		kc := NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
		if pid, locked, err := kc.ProbeAlphaLock(); err == nil {
			t.Fatalf("ProbeAlphaLock(000 file) = (%d, %v, nil), want error", pid, locked)
		}
	})
}

func TestHasAlphaLock(t *testing.T) {
	regDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(regDir, AlphaLockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	symTarget := filepath.Join(t.TempDir(), "real.lock")
	if err := os.WriteFile(symTarget, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	symDir := t.TempDir()
	if err := os.Symlink(symTarget, filepath.Join(symDir, AlphaLockName)); err != nil {
		t.Fatal(err)
	}

	dirLock := t.TempDir()
	if err := os.Mkdir(filepath.Join(dirLock, AlphaLockName), 0o700); err != nil {
		t.Fatal(err)
	}

	fifoDir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(fifoDir, AlphaLockName), 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	brokenSymDir := t.TempDir()
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(brokenSymDir, AlphaLockName)); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"regular file":       {dir: regDir, want: true},
		"symlink to regular": {dir: symDir, want: true},
		"directory":          {dir: dirLock, want: false},
		"fifo":               {dir: fifoDir, want: false},
		"broken symlink":     {dir: brokenSymDir, want: false},
		"missing file":       {dir: t.TempDir(), want: false},
		"missing dir":        {dir: filepath.Join(t.TempDir(), "missing"), want: false},
		"empty":              {dir: "", want: false},
		"whitespace":         {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := HasAlphaLock(c.dir); got != c.want {
				t.Errorf("HasAlphaLock(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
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
