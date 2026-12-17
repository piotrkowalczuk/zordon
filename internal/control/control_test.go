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
		"dial-econnrefused": {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}, want: true},
		"dial-enoent":       {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.ENOENT}, want: true},
		"dial-eperm":        {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.EPERM}, want: false},
		"dial-eacces":       {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.EACCES}, want: false},
		"dial-enametoolong": {err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.ENAMETOOLONG}, want: false},
		"dial-deadline":     {err: &net.OpError{Op: "dial", Net: "unix", Err: os.ErrDeadlineExceeded}, want: false},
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

func TestVerifyClientSocket_adoptsLegacyOwnedDirs(t *testing.T) {
	cases := map[string]struct {
		mode os.FileMode
	}{
		"legacy 0755": {mode: 0o755},
		"legacy 0750": {mode: 0o750},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := shortTempDir(t)
			sock := filepath.Join(dir, "a.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatalf("net.Listen: %v", err)
			}
			defer ln.Close()
			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatalf("chmod %04o: %v", c.mode, err)
			}

			if err := verifyClientSocket(sock); err != nil {
				t.Fatalf("verifyClientSocket(%s): %v", hint, err)
			}
			assertPerm(t, dir, 0o700)
		})
	}
}

func TestClient_adoptsLegacyOwnedDirs(t *testing.T) {
	cases := map[string]struct {
		mode os.FileMode
	}{
		"legacy 0755": {mode: 0o755},
		"legacy 0750": {mode: 0o750},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := shortTempDir(t)
			sock := filepath.Join(dir, "a.sock")
			startStateEchoServer(t, sock)

			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatalf("chmod %04o: %v", c.mode, err)
			}
			conn, err := Dial(sock, 200*time.Millisecond)
			if err != nil {
				t.Fatalf("Dial in %s dir: %v", hint, err)
			}
			_ = conn.Close()
			assertPerm(t, dir, 0o700)

			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatalf("chmod %04o: %v", c.mode, err)
			}
			resp, err := Roundtrip(t.Context(), sock, &protocol.Request{Op: protocol.OpState})
			if err != nil {
				t.Fatalf("Roundtrip in %s dir: %v", hint, err)
			}
			if !resp.OK {
				t.Fatalf("Roundtrip response OK = false; want true (%+v)", resp)
			}
			assertPerm(t, dir, 0o700)

			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatalf("chmod %04o: %v", c.mode, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := WaitListening(ctx, sock); err != nil {
				t.Fatalf("WaitListening in %s dir: %v", hint, err)
			}
			assertPerm(t, dir, 0o700)
		})
	}
}

func TestClient_rejectsUnsafeSocketAndDir(t *testing.T) {
	t.Run("group-writable, world-writable, and sticky parent dirs rejected fail-closed", func(t *testing.T) {
		modes := map[string]os.FileMode{
			"0775":         0o775,
			"0770":         0o770,
			"0777":         0o777,
			"sticky-01755": os.ModeSticky | 0o755,
			"sticky-01777": os.ModeSticky | 0o777,
		}
		for hint, mode := range modes {
			t.Run(hint, func(t *testing.T) {
				dir := shortTempDir(t)
				sock := filepath.Join(dir, "a.sock")
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatalf("net.Listen: %v", err)
				}
				defer ln.Close()
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatalf("chmod %o: %v", mode, err)
				}
				before, err := os.Lstat(dir)
				if err != nil {
					t.Fatal(err)
				}

				if conn, err := Dial(sock, 200*time.Millisecond); err == nil {
					_ = conn.Close()
					t.Fatalf("Dial in %s dir succeeded; want error", hint)
				} else if IsNotRunning(err) {
					t.Errorf("IsNotRunning(Dial err) = true for %s dir; want false (%v)", hint, err)
				}

				if _, err := Roundtrip(t.Context(), sock, &protocol.Request{Op: protocol.OpState}); err == nil {
					t.Fatalf("Roundtrip in %s dir succeeded; want error", hint)
				} else if IsNotRunning(err) {
					t.Errorf("IsNotRunning(Roundtrip err) = true for %s dir; want false (%v)", hint, err)
				}

				if err := WaitListening(t.Context(), sock); err == nil {
					t.Fatalf("WaitListening in %s dir succeeded; want error", hint)
				} else if IsNotRunning(err) {
					t.Errorf("IsNotRunning(WaitListening err) = true for %s dir; want false (%v)", hint, err)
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

	t.Run("symlinked parent dir rejected fail-closed", func(t *testing.T) {
		base := shortTempDir(t)
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		realSock := filepath.Join(realDir, "a.sock")
		ln, err := Listen(realSock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()
		if err := os.Chmod(realDir, 0o755); err != nil {
			t.Fatal(err)
		}

		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		linkSock := filepath.Join(linkDir, "a.sock")

		if conn, err := Dial(linkSock, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Fatal("Dial through symlinked dir succeeded; want error")
		} else if IsNotRunning(err) {
			t.Errorf("IsNotRunning(Dial err) = true; want false (%v)", err)
		}

		if _, err := Roundtrip(t.Context(), linkSock, &protocol.Request{Op: protocol.OpState}); err == nil {
			t.Fatal("Roundtrip through symlinked dir succeeded; want error")
		} else if IsNotRunning(err) {
			t.Errorf("IsNotRunning(Roundtrip err) = true; want false (%v)", err)
		}

		if err := WaitListening(t.Context(), linkSock); err == nil {
			t.Fatal("WaitListening through symlinked dir succeeded; want error")
		} else if IsNotRunning(err) {
			t.Errorf("IsNotRunning(WaitListening err) = true; want false (%v)", err)
		}

		assertPerm(t, realDir, 0o755)
	})

	t.Run("symlinked socket and regular file rejected fail-closed", func(t *testing.T) {
		dir := shortTempDir(t)
		realSock := filepath.Join(dir, "real.sock")
		ln, err := Listen(realSock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		symSock := filepath.Join(dir, "sym.sock")
		if err := os.Symlink(realSock, symSock); err != nil {
			t.Fatal(err)
		}
		regFile := filepath.Join(dir, "plain.sock")
		if err := os.WriteFile(regFile, []byte("nope"), 0o600); err != nil {
			t.Fatal(err)
		}

		for hint, p := range map[string]string{"symlink": symSock, "regular": regFile} {
			if conn, err := Dial(p, 200*time.Millisecond); err == nil {
				_ = conn.Close()
				t.Fatalf("Dial(%s) succeeded; want error", hint)
			} else if IsNotRunning(err) {
				t.Errorf("IsNotRunning(Dial(%s)) = true; want false (%v)", hint, err)
			}
			if _, err := Roundtrip(t.Context(), p, &protocol.Request{Op: protocol.OpState}); err == nil {
				t.Fatalf("Roundtrip(%s) succeeded; want error", hint)
			} else if IsNotRunning(err) {
				t.Errorf("IsNotRunning(Roundtrip(%s)) = true; want false (%v)", hint, err)
			}
			if err := WaitListening(t.Context(), p); err == nil {
				t.Fatalf("WaitListening(%s) succeeded; want error", hint)
			} else if IsNotRunning(err) {
				t.Errorf("IsNotRunning(WaitListening(%s)) = true; want false (%v)", hint, err)
			}
		}
	})

	t.Run("missing dir or socket reports IsNotRunning without creating dir", func(t *testing.T) {
		dir := shortTempDir(t)
		missingDir := filepath.Join(dir, "absent")
		for hint, p := range map[string]string{
			"missing socket": filepath.Join(dir, "missing.sock"),
			"missing dir":    filepath.Join(missingDir, "a.sock"),
		} {
			if conn, err := Dial(p, 200*time.Millisecond); err == nil {
				_ = conn.Close()
				t.Fatalf("Dial(%s) succeeded; want ErrNotExist", hint)
			} else if !IsNotRunning(err) {
				t.Errorf("IsNotRunning(Dial(%s)) = false; want true (%v)", hint, err)
			}
			if _, err := Roundtrip(t.Context(), p, &protocol.Request{Op: protocol.OpState}); err == nil {
				t.Fatalf("Roundtrip(%s) succeeded; want ErrNotExist", hint)
			} else if !IsNotRunning(err) {
				t.Errorf("IsNotRunning(Roundtrip(%s)) = false; want true (%v)", hint, err)
			}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if err := WaitListening(ctx, filepath.Join(missingDir, "a.sock")); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("WaitListening(missing dir) = %v; want context.DeadlineExceeded", err)
		}
		if _, err := os.Lstat(missingDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing dir was created by client probes: lstat err = %v", err)
		}
	})

	t.Run("valid 0700 dir and owned socket succeed", func(t *testing.T) {
		dir := shortTempDir(t)
		sock := filepath.Join(dir, "ok.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := WaitListening(ctx, sock); err != nil {
			t.Fatalf("WaitListening(valid): %v", err)
		}
		conn, err := Dial(sock, 200*time.Millisecond)
		if err != nil {
			t.Fatalf("Dial(valid): %v", err)
		}
		_ = conn.Close()
	})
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

func TestIsListening_missingAndLiveSocket(t *testing.T) {
	t.Run("missing socket and missing parent dir return false without creating dir", func(t *testing.T) {
		dir := shortTempDir(t)
		missingDir := filepath.Join(dir, "absent")
		cases := map[string]string{
			"missing socket": filepath.Join(dir, "missing.sock"),
			"missing dir":    filepath.Join(missingDir, "a.sock"),
		}
		for hint, sock := range cases {
			t.Run(hint, func(t *testing.T) {
				ok, err := IsListening(sock, 200*time.Millisecond)
				if err != nil || ok {
					t.Fatalf("IsListening(%s) = (%v, %v); want (false, nil)", sock, ok, err)
				}
			})
		}
		if _, err := os.Lstat(missingDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("IsListening created missing dir %s: lstat err = %v", missingDir, err)
		}
	})

	t.Run("live socket returns true and stale socket returns false", func(t *testing.T) {
		dir := shortTempDir(t)
		sock := filepath.Join(dir, "a.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		uln, ok := ln.(*net.UnixListener)
		if !ok {
			_ = ln.Close()
			t.Fatalf("listener type = %T; want *net.UnixListener", ln)
		}

		listening, err := IsListening(sock, 200*time.Millisecond)
		if err != nil || !listening {
			_ = ln.Close()
			t.Fatalf("IsListening(live) = (%v, %v); want (true, nil)", listening, err)
		}

		uln.SetUnlinkOnClose(false)
		_ = ln.Close()

		listening, err = IsListening(sock, 200*time.Millisecond)
		if err != nil || listening {
			t.Fatalf("IsListening(stale) = (%v, %v); want (false, nil)", listening, err)
		}
	})
}

func TestIsListening_rejectsUnsafeAndAdoptsLegacyDir(t *testing.T) {
	t.Run("adopts legacy 0755 and 0750 owned dirs", func(t *testing.T) {
		cases := map[string]os.FileMode{
			"legacy 0755": 0o755,
			"legacy 0750": 0o750,
		}
		for hint, mode := range cases {
			t.Run(hint, func(t *testing.T) {
				dir := shortTempDir(t)
				sock := filepath.Join(dir, "a.sock")
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatalf("net.Listen: %v", err)
				}
				defer ln.Close()
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatalf("chmod %04o: %v", mode, err)
				}

				ok, err := IsListening(sock, 200*time.Millisecond)
				if err != nil || !ok {
					t.Fatalf("IsListening(%s) = (%v, %v); want (true, nil)", hint, ok, err)
				}
				assertPerm(t, dir, 0o700)
			})
		}
	})

	t.Run("rejects unsafe parent dirs fail-closed without modifying mode", func(t *testing.T) {
		cases := map[string]os.FileMode{
			"0775":         0o775,
			"0777":         0o777,
			"sticky-01755": os.ModeSticky | 0o755,
		}
		for hint, mode := range cases {
			t.Run(hint, func(t *testing.T) {
				dir := shortTempDir(t)
				sock := filepath.Join(dir, "a.sock")
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatalf("net.Listen: %v", err)
				}
				defer ln.Close()
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatalf("chmod %04o: %v", mode, err)
				}
				before, err := os.Lstat(dir)
				if err != nil {
					t.Fatal(err)
				}

				ok, err := IsListening(sock, 200*time.Millisecond)
				if err == nil || ok {
					t.Fatalf("IsListening(%s dir) = (%v, %v); want (false, err)", hint, ok, err)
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

	t.Run("rejects symlinked parent, symlinked socket, and regular file fail-closed", func(t *testing.T) {
		base := shortTempDir(t)
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		realSock := filepath.Join(realDir, "real.sock")
		ln, err := Listen(realSock)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		symSock := filepath.Join(realDir, "sym.sock")
		if err := os.Symlink(realSock, symSock); err != nil {
			t.Fatal(err)
		}
		regFile := filepath.Join(realDir, "plain.sock")
		if err := os.WriteFile(regFile, []byte("nope"), 0o600); err != nil {
			t.Fatal(err)
		}

		cases := map[string]string{
			"symlinked parent": filepath.Join(linkDir, "real.sock"),
			"symlinked socket": symSock,
			"regular file":     regFile,
		}
		for hint, p := range cases {
			t.Run(hint, func(t *testing.T) {
				ok, err := IsListening(p, 200*time.Millisecond)
				if err == nil || ok {
					t.Fatalf("IsListening(%s) = (%v, %v); want (false, err)", hint, ok, err)
				}
			})
		}
	})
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

func startStateEchoServer(t *testing.T, sock string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("net.Listen(%s): %v", sock, err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req protocol.Request
			if err := protocol.NewDecoder(c).Read(&req); err == nil {
				_ = protocol.NewEncoder(c).Write(&protocol.Response{OK: true})
			}
			_ = c.Close()
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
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
