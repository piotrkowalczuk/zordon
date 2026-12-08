// Package registry is a host-wide port → (fs_hash, service) directory
// shared by every alpha running on the machine.
//
// Lives at <zordonHome>/registry.json with an adjacent .lock file
// holding a process-wide LOCK_EX during every read/write so two alphas
// (siblings in a federation chain, or two separate projects) can never
// trample each other's entries.
//
// What it solves:
//
//   - "address already in use" sleuthing: lsof is a fine debugging
//     tool but doesn't tell you WHICH alpha (which Alphasfile, which
//     fs_hash, which service name) owns port X. Registry does.
//   - Orphan reaping: when a previous alpha died non-gracefully
//     (SIGKILL, panic, broken pipe under `zordon start | tail`),
//     its service binaries linger and squat ports. The new alpha
//     for the same fs_hash queries the registry, sends SIGTERM →
//     grace → SIGKILL to every still-alive pgid, then removes the
//     dead entries before binding its own sockets.
//
// What it does NOT solve:
//
//   - Services that don't expose a port (build-only, fire-and-forget
//     provisions). Those need a separate pgid-based mechanism.
//   - Port pre-allocation. Registration happens AFTER the service
//     successfully bound the port; if another process is already
//     squatting, the bind fails first and we never register.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

// Entry is one row in the registry. The (FsHash, Service) pair is the
// natural key — port can collide across fs_hashes legitimately when
// services bind to interfaces (rare but possible), so we don't enforce
// port uniqueness at registry level. Lookup by port is best-effort:
// the first match wins.
type Entry struct {
	Port      int       `json:"port"`
	FsHash    string    `json:"fs_hash"`
	Service   string    `json:"service"`
	PGID      int       `json:"pgid"`
	TS        time.Time `json:"ts"`
	BootID    string    `json:"boot_id,omitempty"`
	ProcStart string    `json:"proc_start,omitempty"`
}

// Logger is the subset of zlog.Logger the registry needs — broken out
// so the package doesn't pull in alpha's logger and can be tested
// without one.
type Logger interface {
	Warn(src, format string, args ...any)
	Error(src, format string, args ...any)
}

// Register adds an entry under flock. Existing entries for the same
// (FsHash, Service) are replaced — a service restart shouldn't leave
// two stale rows.
func Register(kc zlock.GlobalKeychain, zordonHome string, e Entry) error {
	if e.PGID <= 1 {
		return fmt.Errorf("registry: invalid pgid %d (must be > 1)", e.PGID)
	}
	if e.PGID == syscall.Getpgrp() {
		return fmt.Errorf("registry: refusing to register own process group %d", e.PGID)
	}
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	}
	if e.BootID == "" {
		e.BootID = currentBootID()
	}
	if e.ProcStart == "" {
		e.ProcStart = processStartID(e.PGID)
	}
	return withFile(kc, zordonHome, func(entries []Entry) ([]Entry, error) {
		entries = dropByService(entries, e.FsHash, e.Service)
		return append(entries, e), nil
	})
}

// Remove deletes the (FsHash, Service) entry. No-op if absent — a
// service that never registered (no port) calling Remove on shutdown
// is harmless.
func Remove(kc zlock.GlobalKeychain, zordonHome, fsHash, service string) error {
	return withFile(kc, zordonHome, func(entries []Entry) ([]Entry, error) {
		return dropByService(entries, fsHash, service), nil
	})
}

// LookupPort returns the first entry binding the given port. Useful
// for `zordon ports` style debugging: a user staring at "bind: address
// already in use" wants to know WHICH alpha holds 51010.
func LookupPort(kc zlock.GlobalKeychain, zordonHome string, port int) (Entry, bool, error) {
	var found Entry
	var ok bool
	err := withFileReadOnly(kc, zordonHome, func(entries []Entry) {
		for _, e := range entries {
			if e.Port == port {
				found, ok = e, true
				return
			}
		}
	})
	return found, ok, err
}

// ListByFsHash returns every entry registered under the given fs_hash.
// Used by alpha at startup to identify orphans from a previous run
// of the same Alphasfile instance.
func ListByFsHash(kc zlock.GlobalKeychain, zordonHome, fsHash string) ([]Entry, error) {
	var out []Entry
	err := withFileReadOnly(kc, zordonHome, func(entries []Entry) {
		for _, e := range entries {
			if e.FsHash == fsHash {
				out = append(out, e)
			}
		}
	})
	return out, err
}

// ReapByFsHash removes every entry registered under fsHash under flock, then
// sends SIGTERM → grace → SIGKILL outside the lock so the grace sleep never
// starves concurrent Register / Remove calls from other instances. Called at
// alpha startup BEFORE binding the control socket so the new alpha doesn't
// collide with squatters from the previous (dead) one.
//
// Entries whose pgid is invalid (<= 1 or our own process group), from a prior
// boot, recycled to a newer process, or already gone are pruned without
// signaling.
func ReapByFsHash(kc zlock.GlobalKeychain, zordonHome, fsHash string, grace time.Duration, log Logger) error {
	var ours []Entry
	if err := withFile(kc, zordonHome, func(entries []Entry) ([]Entry, error) {
		var others []Entry
		for _, e := range entries {
			if e.FsHash == fsHash {
				ours = append(ours, e)
			} else {
				others = append(others, e)
			}
		}
		return others, nil
	}); err != nil {
		return err
	}

	selfPGID := syscall.Getpgrp()
	curBoot := currentBootID()
	var alive []Entry
	for _, e := range ours {
		if e.PGID <= 1 || e.PGID == selfPGID {
			if log != nil {
				log.Warn("registry", "orphan reaper: skipping invalid pgid=%d (%s)", e.PGID, e.Service)
			}
			continue
		}
		if curBoot != "" && e.BootID != "" && e.BootID != curBoot {
			if log != nil {
				log.Warn("registry", "orphan reaper: skipping stale pgid=%d (%s) from previous boot", e.PGID, e.Service)
			}
			continue
		}
		if e.ProcStart != "" {
			if curStart := processStartID(e.PGID); curStart != "" && curStart != e.ProcStart {
				if log != nil {
					log.Warn("registry", "orphan reaper: skipping recycled pgid=%d (%s)", e.PGID, e.Service)
				}
				continue
			}
		}
		if syscall.Kill(-e.PGID, 0) != nil {
			continue
		}
		if log != nil {
			log.Warn("registry", "orphan reaper: SIGTERM pgid=%d (%s on port %d)", e.PGID, e.Service, e.Port)
		}
		_ = syscall.Kill(-e.PGID, syscall.SIGTERM)
		alive = append(alive, e)
	}
	if len(alive) == 0 {
		return nil
	}
	time.Sleep(grace)
	for _, e := range alive {
		if syscall.Kill(-e.PGID, 0) != nil {
			continue
		}
		if log != nil {
			log.Warn("registry", "orphan reaper: SIGKILL pgid=%d (%s)", e.PGID, e.Service)
		}
		_ = syscall.Kill(-e.PGID, syscall.SIGKILL)
	}
	return nil
}

// dropByService returns entries minus any (fsHash, service) match.
func dropByService(entries []Entry, fsHash, service string) []Entry {
	out := entries[:0]
	for _, e := range entries {
		if e.FsHash == fsHash && e.Service == service {
			continue
		}
		out = append(out, e)
	}
	// Detach from input backing array.
	cp := make([]Entry, len(out))
	copy(cp, out)
	return cp
}

// withFile is the read-modify-write primitive: takes LOCK_EX on the
// adjacent .lock file, reads the registry JSON, hands it to f for
// mutation, writes the result back atomically (temp + rename so a
// crash mid-write leaves the previous good state intact).
func withFile(kc zlock.GlobalKeychain, zordonHome string, f func([]Entry) ([]Entry, error)) error {
	regPath, release, err := openLocked(kc, zordonHome)
	if err != nil {
		return err
	}
	defer release()

	entries, err := readEntries(regPath)
	if err != nil {
		return err
	}
	next, err := f(entries)
	if err != nil {
		return err
	}
	return writeEntries(regPath, next)
}

// withFileReadOnly avoids the rewrite cost — still takes LOCK_EX so
// the snapshot it reads is consistent with whatever a parallel writer
// is doing (no half-written file ever observed).
func withFileReadOnly(kc zlock.GlobalKeychain, zordonHome string, f func([]Entry)) error {
	regPath, release, err := openLocked(kc, zordonHome)
	if err != nil {
		return err
	}
	defer release()

	entries, err := readEntries(regPath)
	if err != nil {
		return err
	}
	f(entries)
	return nil
}

// openLocked makes sure <zordonHome> exists, takes LOCK_EX on
// <zordonHome>/registry.lock, and returns the registry's data path
// plus a release function. The lock is held for as long as the
// caller keeps the release closure unrun.
func openLocked(kc zlock.GlobalKeychain, zordonHome string) (string, zlock.UnlockFunc, error) {
	if zordonHome == "" {
		return "", nil, errors.New("registry: empty zordon home")
	}
	release, err := kc.LockRegistry(context.Background())
	if err != nil {
		return "", nil, fmt.Errorf("registry: %w", err)
	}
	return filepath.Join(zordonHome, "registry.json"), release, nil
}

func readEntries(path string) ([]Entry, error) {
	data, err := zfs.Read(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("registry: read: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("registry: parse: %w", err)
	}
	return entries, nil
}

// writeEntries serializes via zfs.AtomicWrite (temp+sync+rename in the
// same dir) so a crash mid-flight can never leave a half-truncated
// registry — only the previous good state or the new good state.
func writeEntries(path string, entries []Entry) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("registry: marshal: %w", err)
	}
	if err := zfs.AtomicWrite(path, data); err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	return nil
}

// parseLinuxProcStart extracts field 22 (starttime in clock ticks since boot)
// from a /proc/<pid>/stat line, anchoring on the last ')' because comm may
// contain spaces and parentheses.
func parseLinuxProcStart(stat string) string {
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 || idx+1 >= len(stat) {
		return ""
	}
	fields := strings.Fields(stat[idx+1:])
	if len(fields) <= 19 {
		return ""
	}
	return fields[19]
}
