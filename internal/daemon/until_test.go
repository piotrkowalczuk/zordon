package daemon

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifeline_Release_beforeArmNeverFires(t *testing.T) {
	w, fd := pipeFD(t)
	defer w.Close()

	life := AsLongAsAlive(fd)
	life.Release()

	var cancelled atomic.Bool
	stop, err := life.arm(func(error) { cancelled.Store(true) })
	if err != nil {
		t.Fatalf("arm: %v", err)
	}
	defer stop()

	_ = w.Close()
	time.Sleep(20 * time.Millisecond)

	if cancelled.Load() {
		t.Fatal("cancel fired even though Release preceded arm")
	}
	if life.Fired() {
		t.Fatal("Fired() = true after pre-arm Release, want false")
	}
}

func TestLifeline_Release_joinsWatchersBeforeReturning(t *testing.T) {
	var polls atomic.Int64
	life := &Lifeline{
		pollInterval: time.Millisecond,
		getppid: func() int {
			polls.Add(1)
			return 100
		},
	}

	stop, err := life.arm(func(error) {})
	if err != nil {
		t.Fatalf("arm: %v", err)
	}
	defer stop()

	deadline := time.Now().Add(time.Second)
	for polls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if polls.Load() < 2 {
		t.Fatalf("reparent watcher did not tick (polls=%d)", polls.Load())
	}

	life.Release()
	after := polls.Load()
	time.Sleep(20 * time.Millisecond)
	if got := polls.Load(); got != after {
		t.Fatalf("watcher kept polling after Release returned: before=%d after=%d", after, got)
	}
}

func TestLifeline_armReleasePipeEOF_concurrentStress(t *testing.T) {
	const iterations = 80
	for i := range iterations {
		w, fd := pipeFD(t)
		life := AsLongAsAlive(fd)

		var afterRelease atomic.Bool
		var cancelCalls atomic.Int32
		var postReleaseCancel atomic.Bool
		cancel := func(error) {
			cancelCalls.Add(1)
			if afterRelease.Load() {
				postReleaseCancel.Store(true)
			}
		}

		start := make(chan struct{})
		var (
			armStop func()
			armErr  error
			wg      sync.WaitGroup
		)
		wg.Go(func() {
			<-start
			armStop, armErr = life.arm(cancel)
		})
		wg.Go(func() {
			<-start
			life.Release()
			afterRelease.Store(true)
		})
		wg.Go(func() {
			<-start
			_ = w.Close()
		})

		close(start)
		wg.Wait()
		if armStop != nil {
			armStop()
		}
		_ = w.Close()

		if armErr != nil {
			t.Fatalf("iter %d: arm error: %v", i, armErr)
		}
		if postReleaseCancel.Load() {
			t.Fatalf("iter %d: cancel invoked after Release returned", i)
		}
		if calls := cancelCalls.Load(); calls > 1 {
			t.Fatalf("iter %d: cancel invoked %d times, want <= 1", i, calls)
		}
		if life.Fired() != (cancelCalls.Load() == 1) {
			t.Fatalf("iter %d: Fired()=%v inconsistent with cancelCalls=%d", i, life.Fired(), cancelCalls.Load())
		}
	}
}

func TestLifeline_armReleaseReparent_concurrentStress(t *testing.T) {
	const iterations = 120
	for i := range iterations {
		var ppid atomic.Int64
		ppid.Store(1000)
		life := &Lifeline{
			pollInterval: 200 * time.Microsecond,
			getppid:      func() int { return int(ppid.Load()) },
		}

		var afterRelease atomic.Bool
		var cancelCalls atomic.Int32
		var postReleaseCancel atomic.Bool
		cancel := func(error) {
			cancelCalls.Add(1)
			if afterRelease.Load() {
				postReleaseCancel.Store(true)
			}
		}

		start := make(chan struct{})
		var (
			armStop func()
			armErr  error
			wg      sync.WaitGroup
		)
		wg.Go(func() {
			<-start
			armStop, armErr = life.arm(cancel)
		})
		wg.Go(func() {
			<-start
			life.Release()
			afterRelease.Store(true)
		})
		wg.Go(func() {
			<-start
			ppid.Store(1)
		})

		close(start)
		wg.Wait()
		if armStop != nil {
			armStop()
		}

		if armErr != nil {
			t.Fatalf("iter %d: arm error: %v", i, armErr)
		}
		if postReleaseCancel.Load() {
			t.Fatalf("iter %d: cancel invoked after Release returned", i)
		}
		if calls := cancelCalls.Load(); calls > 1 {
			t.Fatalf("iter %d: cancel invoked %d times, want <= 1", i, calls)
		}
		if life.Fired() != (cancelCalls.Load() == 1) {
			t.Fatalf("iter %d: Fired()=%v inconsistent with cancelCalls=%d", i, life.Fired(), cancelCalls.Load())
		}
	}
}
