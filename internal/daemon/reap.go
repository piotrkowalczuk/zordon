package daemon

import (
	"fmt"
	"syscall"
	"time"
)

// ReapGroup drives a process group to exit: SIGTERM(-pgid), wait up to grace for
// exited to close, then SIGKILL(-pgid). Returns nil once the group is gone.
//
// exited is closed by the caller when the supervised process has been waited;
// after a SIGKILL the process dies and that wait returns, so the final receive
// does not block. A group that is already gone (ESRCH) is a no-op success.
//
// pgid MUST be > 1: kill(0) signals the caller's process group implicitly,
// kill(-1) broadcasts to every process owned by the current user, and negative
// values flip into single-PID kills. Callers such as tommy intentionally share
// a process group with their child and pass syscall.Getpgrp(), so self-PGID is
// permitted here.
func ReapGroup(pgid int, grace time.Duration, exited <-chan struct{}) error {
	if pgid <= 1 {
		panic(fmt.Sprintf("daemon.ReapGroup: invalid pgid %d (must be > 1)", pgid))
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			return nil
		}
		return fmt.Errorf("SIGTERM group %d: %w", pgid, err)
	}
	select {
	case <-exited:
		return nil
	case <-time.After(grace):
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return fmt.Errorf("SIGKILL group %d: %w", pgid, err)
		}
		<-exited
		return nil
	}
}
