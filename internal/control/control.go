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
	"strings"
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
	if strings.TrimSpace(path) == "" || strings.HasSuffix(path, string(filepath.Separator)) {
		return nil, fmt.Errorf("control: invalid socket path %q", path)
	}
	if err := zfs.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("control dir %s: %w", filepath.Dir(path), err)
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
// Refuses to dial sockets inside unsafe parent directories or non-owned/symlink
// socket paths.
func Dial(path string, timeout time.Duration) (net.Conn, error) {
	if err := verifyClientSocket(path); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	return net.DialTimeout("unix", path, timeout)
}

// IsListening reports whether a listener is accepting connections on path.
// Missing sockets or refused connections return (false, nil). Unsafe parent
// directories, symlinked or non-socket paths, and other dial errors return
// (false, err).
func IsListening(path string, timeout time.Duration) (bool, error) {
	conn, err := Dial(path, timeout)
	if err == nil {
		_ = conn.Close()
		return true, nil
	}
	if IsNotRunning(err) {
		return false, nil
	}
	return false, err
}

// IsNotRunning reports whether err means "no alpha is listening on this path"
// (including a connection that was closed or reset while alpha tore down its
// listener). Context cancellation, timeouts, and permission or path-length dial
// errors (such as EPERM, EACCES, ENAMETOOLONG) are NOT matched, so callers can
// distinguish a canceled, wedged, or inaccessible socket from an absent alpha.
func IsNotRunning(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return zfs.IsMissingErr(err) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

// Roundtrip opens one connection, sends req, reads one Response, and honors
// ctx cancellation / deadlines across dial, write, and read.
func Roundtrip(ctx context.Context, path string, req *protocol.Request) (*protocol.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := verifyClientSocket(path); err != nil {
		return nil, err
	}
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
// Security violations on the parent directory or socket path abort immediately
// without dialing.
func WaitListening(ctx context.Context, path string) error {
	delay := 10 * time.Millisecond
	d := net.Dialer{Timeout: 100 * time.Millisecond}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verifyClientSocket(path); err != nil {
			if !zfs.IsMissingErr(err) {
				return err
			}
		} else {
			c, err := d.DialContext(ctx, "unix", path)
			if err == nil {
				_ = c.Close()
				return nil
			}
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

func verifyClientSocket(path string) error {
	if strings.TrimSpace(path) == "" || strings.HasSuffix(path, string(filepath.Separator)) {
		return fmt.Errorf("control: invalid socket path %q", path)
	}
	if err := zfs.AdoptPrivateDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("control dir %s: %w", filepath.Dir(path), err)
	}
	if err := zfs.VerifyOwnedSocket(path); err != nil {
		return fmt.Errorf("control socket %s: %w", path, err)
	}
	return nil
}

// unlinkStale removes a socket file if and only if no one is listening on it.
func unlinkStale(path string) error {
	if err := zfs.VerifyOwnedSocket(path); err != nil {
		if zfs.IsMissingErr(err) {
			return nil
		}
		return err
	}
	c, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("%s is already in use by another alpha", path)
	}
	if zfs.IsMissingErr(err) {
		return nil
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe existing socket %s: %w", path, err)
	}
	return zfs.RemoveIfPresent(path)
}
