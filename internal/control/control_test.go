package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/protocol"
)

func TestIsNotRunning(t *testing.T) {
	c1, c2 := net.Pipe()
	_ = c2.Close()
	var resp protocol.Response
	pipeReadErr := protocol.NewDecoder(c1).Read(&resp)
	_ = c1.Close()

	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":               {err: nil, want: false},
		"not-exist":         {err: os.ErrNotExist, want: true},
		"eof":               {err: io.EOF, want: true},
		"pipe-closed":       {err: pipeReadErr, want: true},
		"econnreset":        {err: syscall.ECONNRESET, want: true},
		"epipe":             {err: syscall.EPIPE, want: true},
		"dial-op-err":       {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}, want: true},
		"dial-ctx-canceled": {err: &net.OpError{Op: "dial", Net: "unix", Err: context.Canceled}, want: false},
		"ctx-canceled":      {err: context.Canceled, want: false},
		"ctx-deadline":      {err: context.DeadlineExceeded, want: false},
		"read-timeout":      {err: &net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}, want: false},
		"generic-err":       {err: errors.New("boom"), want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsNotRunning(c.err); got != c.want {
				t.Errorf("IsNotRunning(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

func TestListen_enforcesOwnerOnlyDirAndSocketPerms(t *testing.T) {
	t.Run("tightens pre-existing permissive dir", func(t *testing.T) {
		dir := shortTempDir(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod setup dir: %v", err)
		}
		sock := filepath.Join(dir, "a.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		assertPerm(t, dir, 0o700)
		assertPerm(t, sock, 0o600)
	})

	t.Run("creates missing parent dir as 0700", func(t *testing.T) {
		base := shortTempDir(t)
		dir := filepath.Join(base, "s")
		sock := filepath.Join(dir, "a.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		assertPerm(t, dir, 0o700)
		assertPerm(t, sock, 0o600)
	})
}

func TestListen_concurrentCallsSafeUnderRace(t *testing.T) {
	base := shortTempDir(t)
	const n = 16
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			dir := filepath.Join(base, fmt.Sprintf("d%d", i))
			sock := filepath.Join(dir, "a.sock")
			ln, err := Listen(sock)
			if err != nil {
				t.Errorf("Listen(%s): %v", sock, err)
				return
			}
			defer ln.Close()
			assertPerm(t, dir, 0o700)
			assertPerm(t, sock, 0o600)
		})
	}
	wg.Wait()
}

func TestListen_rejectsUnsafeParentDir(t *testing.T) {
	t.Run("symlinked parent dir leaves target untouched", func(t *testing.T) {
		base := shortTempDir(t)
		victim := filepath.Join(base, "victim")
		if err := os.Mkdir(victim, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(victim, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(victim, link); err != nil {
			t.Fatal(err)
		}

		ln, err := Listen(filepath.Join(link, "a.sock"))
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen under symlink parent = nil; want error")
		}
		assertPerm(t, victim, 0o755)
		if _, err := os.Lstat(filepath.Join(victim, "a.sock")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("socket created inside symlink target: %v", err)
		}
	})

	t.Run("shared world-writable or sticky parent dir untouched", func(t *testing.T) {
		base := shortTempDir(t)
		cases := map[string]os.FileMode{
			"world-writable": 0o777,
			"sticky":         os.ModeSticky | 0o755,
			"sticky-world":   os.ModeSticky | 0o777,
		}
		for hint, mode := range cases {
			t.Run(hint, func(t *testing.T) {
				dir := filepath.Join(base, hint)
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatal(err)
				}
				before, err := os.Lstat(dir)
				if err != nil {
					t.Fatal(err)
				}

				ln, err := Listen(filepath.Join(dir, "a.sock"))
				if err == nil {
					_ = ln.Close()
					t.Fatalf("Listen in %s dir = nil; want error", hint)
				}
				after, err := os.Lstat(dir)
				if err != nil {
					t.Fatal(err)
				}
				if after.Mode() != before.Mode() {
					t.Errorf("%s dir mode changed from %v to %v", hint, before.Mode(), after.Mode())
				}
			})
		}
	})

	t.Run("direct /tmp socket rejected", func(t *testing.T) {
		sock := filepath.Join("/tmp", fmt.Sprintf("zctl-reject-%d.sock", os.Getpid()))
		ln, err := Listen(sock)
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen(/tmp/...) = nil; want error")
		}
	})
}

func TestListen_refusesToUnlinkNonSocket(t *testing.T) {
	t.Run("regular file", func(t *testing.T) {
		dir := shortTempDir(t)
		path := filepath.Join(dir, "keep.txt")
		if err := os.WriteFile(path, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		ln, err := Listen(path)
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen on regular file = nil; want error")
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "keep-me" {
			t.Fatalf("regular file modified or unlinked: (%q, %v)", got, err)
		}
	})

	t.Run("symlink to regular file", func(t *testing.T) {
		dir := shortTempDir(t)
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("keep-target"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "a.sock")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		ln, err := Listen(link)
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen on symlink = nil; want error")
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink unlinked or modified: (%v, %v)", fi, err)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "keep-target" {
			t.Fatalf("target modified or unlinked: (%q, %v)", got, err)
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		dir := shortTempDir(t)
		link := filepath.Join(dir, "a.sock")
		if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
			t.Fatal(err)
		}

		ln, err := Listen(link)
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen on dangling symlink = nil; want error")
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("dangling symlink unlinked or modified: (%v, %v)", fi, err)
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir := shortTempDir(t)
		sub := filepath.Join(dir, "a.sock")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}

		ln, err := Listen(sub)
		if err == nil {
			_ = ln.Close()
			t.Fatal("Listen on directory = nil; want error")
		}
		if fi, err := os.Lstat(sub); err != nil || !fi.IsDir() {
			t.Fatalf("directory unlinked or modified: (%v, %v)", fi, err)
		}
	})
}

func TestListen_replacesStaleSocketAndRejectsLiveSocket(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "a.sock")

	first, err := Listen(sock)
	if err != nil {
		t.Fatalf("initial Listen: %v", err)
	}
	uln, ok := first.(*net.UnixListener)
	if !ok {
		_ = first.Close()
		t.Fatalf("listener type = %T; want *net.UnixListener", first)
	}

	if dup, err := Listen(sock); err == nil {
		_ = dup.Close()
		_ = first.Close()
		t.Fatal("second Listen on active socket = nil; want error")
	}

	uln.SetUnlinkOnClose(false)
	_ = first.Close()

	rebound, err := Listen(sock)
	if err != nil {
		t.Fatalf("Listen replacing stale socket: %v", err)
	}
	defer rebound.Close()
	assertPerm(t, sock, 0o600)
}

func TestRoundtrip_honorsPreCanceledContext(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "missing.sock")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	_, err := Roundtrip(ctx, sock, &protocol.Request{Op: protocol.OpState})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Roundtrip err = %v, want context.Canceled", err)
	}
	if IsNotRunning(err) {
		t.Fatalf("IsNotRunning(%v) = true, want false for canceled ctx", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Roundtrip took %v on pre-canceled ctx, want immediate return", elapsed)
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	// Unix socket sun_path is capped at 104 bytes on Darwin, so use /tmp directly
	// rather than t.TempDir() when subtest names make paths long.
	dir, err := os.MkdirTemp("/tmp", "zctl-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Errorf("stat %s: %v", path, err)
		return
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}
