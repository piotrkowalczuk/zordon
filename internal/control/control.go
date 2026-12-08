// Package control owns the unix-domain control socket: deterministic path
// derivation, dial helper (with optional autospawn left to the caller),
// and a tiny request/response loop.
package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"syscall"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/protocol"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// Socket/state paths are now derived per-invocation by internal/invocation
// (Invocation.SocketPath / .StateDir), so this package only owns the
// listener and the request/response helpers.

// Listen binds a unix socket at path with 0600 permissions inside an owner-only
// 0700 parent directory so process-global umask never needs to be mutated.
// Stale sockets from a dead previous alpha are removed automatically.
func Listen(path string) (net.Listener, error) {
	if err := ensureSocketDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := unlinkStale(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", path, err)
	}
	if err := syscall.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	return ln, nil
}

// Dial tries to connect with a short timeout. Returns ErrNotExist or
// connection-refused-class errors verbatim so the caller can decide to spawn.
func Dial(path string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	return net.DialTimeout("unix", path, timeout)
}

// IsNotRunning reports whether err means "no alpha is listening on this path"
// (including a connection that was closed or reset while alpha tore down its
// listener). Context cancellation and read/write timeouts are NOT matched, so
// callers can distinguish a canceled/wedged call from an absent alpha.
func IsNotRunning(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if zfs.IsMissingErr(err) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// Roundtrip opens one connection, sends req, reads one Response, and honors
// ctx cancellation / deadlines across dial, write, and read.
func Roundtrip(ctx context.Context, path string, req *protocol.Request) (*protocol.Response, error) {
	conn, err := (&net.Dialer{Timeout: 1 * time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer conn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	if err := protocol.NewEncoder(conn).Write(req); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("send: %w", err)
	}
	var resp protocol.Response
	if err := protocol.NewDecoder(conn).Read(&resp); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("recv: %w", err)
	}
	return &resp, nil
}

// WaitListening polls until path accepts a connection or ctx is done.
func WaitListening(ctx context.Context, path string) error {
	delay := 10 * time.Millisecond
	d := net.Dialer{Timeout: 100 * time.Millisecond}
	for {
		c, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			_ = c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
}

func ensureSocketDir(dir string) error {
	if err := zfs.EnsureDir(dir); err != nil {
		return fmt.Errorf("control dir %s: %w", dir, err)
	}
	if err := syscall.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod control dir %s: %w", dir, err)
	}
	return nil
}

// unlinkStale removes a socket file if and only if no one is listening on it.
func unlinkStale(path string) error {
	if zfs.Missing(path) {
		return nil
	}
	if _, err := zfs.Stat(path); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	c, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("%s is already in use by another alpha", path)
	}
	return zfs.RemoveIfPresent(path)
}
