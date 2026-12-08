package daemon

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/parentwatch"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// Until is the external stop condition layered on Run's universal sources
// (terminal signal, parent ctx). arm starts watching and calls cancel(cause)
// when the condition fires; it returns a stop func that tears the watch down
// (Run defers it), or an error if arming fails.
type Until interface {
	arm(cancel context.CancelCauseFunc) (stop func(), err error)
}

// Forever couples the daemon to nothing external: only a terminal signal or the
// parent ctx ends it. Use for a root / standalone process.
func Forever() Until { return forever{} }

// Lifeline binds the daemon's life to the process that owns fd: when that
// process dies — pipe-EOF (instant, SIGKILL/OOM-proof) or a getppid() reparent
// as backup — it cancels the daemon's context with that cause. Release severs
// the binding (the commit point) so the owner may afterwards exit cleanly
// without ending the daemon.
//
// Release must precede the body telling the owner it may exit (e.g. sending an
// OK): Release sets released under mu and joins the armed watchers before
// returning, so no death callback can fire after Release returns.
type Lifeline struct {
	fd zfs.FileDescriptor

	// Unexported test hooks; zero values default to reparentInterval and os.Getppid.
	pollInterval time.Duration
	getppid      func() int

	tripped atomic.Bool // a detector fired (parent died) before any Release

	mu       sync.Mutex
	released bool
	fdOwned  bool
	disarm   func()
}

// AsLongAsAlive builds a Lifeline against fd (an inherited parent-death pipe).
// fd <= 0 arms the getppid() poll only (standalone-safe).
func AsLongAsAlive(fd zfs.FileDescriptor) *Lifeline { return &Lifeline{fd: fd} }

// Fired reports whether a detector tripped (the owner died) before any Release.
// After Release on a clean handshake it stays false, so a caller woken by Run's
// context can tell a parent death apart from a signal.
func (l *Lifeline) Fired() bool { return l.tripped.Load() }

// Release severs the binding. Idempotent and safe from any goroutine. A Release
// before the Lifeline is armed marks it so arm() never fires.
func (l *Lifeline) Release() {
	l.mu.Lock()
	l.released = true
	disarm := l.disarm
	l.mu.Unlock()
	if disarm != nil {
		disarm()
	}
}

// reparentInterval is how often a Lifeline polls getppid() as a backup to the
// pipe-EOF detector.
const reparentInterval = 250 * time.Millisecond

type forever struct{}

func (forever) arm(context.CancelCauseFunc) (func(), error) { return func() {}, nil }

func (l *Lifeline) arm(cancel context.CancelCauseFunc) (func(), error) {
	l.mu.Lock()
	if l.released {
		closeFD := l.fd >= 3 && !l.fdOwned
		l.fdOwned = true
		l.mu.Unlock()
		if closeFD {
			_ = syscall.Close(l.fd.Int())
		}
		return func() {}, nil
	}
	l.fdOwned = true
	l.mu.Unlock()

	// Pipe-EOF leg (primary). nil watcher ⇒ fd<=0 (getppid-only); a non-nil
	// error is a misconfigured fd and is fatal to arming.
	w, err := parentwatch.Watch(l.fd)
	if err != nil {
		return nil, err
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(done)
			if w != nil {
				w.Stop()
			}
			wg.Wait()
		})
	}

	var fired bool
	fire := func(reason string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.released || fired {
			return
		}
		fired = true
		l.tripped.Store(true)
		cancel(errors.New(reason))
	}

	interval := l.pollInterval
	if interval <= 0 {
		interval = reparentInterval
	}
	getppid := l.getppid
	if getppid == nil {
		getppid = os.Getppid
	}

	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		stop()
		return func() {}, nil
	}
	if w != nil {
		wg.Go(func() {
			select {
			case <-w.Died():
				fire("parent gone (pipe EOF)")
			case <-done:
			}
		})
	}
	// getppid() reparent backup: on parent death the kernel reparents us to
	// launchd/init, so a changed ppid means the spawner is gone.
	origPPID := getppid()
	wg.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if getppid() != origPPID {
					fire("parent gone (reparented)")
					return
				}
			case <-done:
				return
			}
		}
	})
	l.disarm = stop
	l.mu.Unlock()
	return stop, nil
}
