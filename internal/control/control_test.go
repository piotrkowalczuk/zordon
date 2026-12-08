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
