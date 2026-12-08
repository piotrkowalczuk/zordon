package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

func TestRegister_thenLookup(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	want := Entry{Port: 51010, FsHash: "abc", Service: "svc", PGID: safeTestPGID(1)}

	if err := Register(kc, home, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := LookupPort(kc, home, 51010)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("LookupPort: entry missing after Register")
	}
	if got.FsHash != want.FsHash || got.Service != want.Service || got.PGID != want.PGID {
		t.Errorf("LookupPort got %+v; want match for %+v", got, want)
	}
	if curBoot := currentBootID(); curBoot != "" && got.BootID != curBoot {
		t.Errorf("LookupPort BootID = %q, want %q", got.BootID, curBoot)
	}
}

func TestRegister_rejectsInvalidPGID(t *testing.T) {
	cases := map[string]int{
		"zero":        0,
		"one":         1,
		"minus-one":   -1,
		"negative-42": -42,
		"self-pgrp":   syscall.Getpgrp(),
	}

	for hint, pgid := range cases {
		t.Run(hint, func(t *testing.T) {
			home := t.TempDir()
			kc := zlock.NewGlobalKeychain(home)
			err := Register(kc, home, Entry{Port: 5000, FsHash: "abc", Service: "svc", PGID: pgid})
			if err == nil {
				t.Fatalf("Register(pgid=%d) succeeded, want error", pgid)
			}
			got, listErr := ListByFsHash(kc, home, "abc")
			if listErr != nil {
				t.Fatalf("ListByFsHash: %v", listErr)
			}
			if len(got) != 0 {
				t.Fatalf("invalid Register persisted entry: %+v", got)
			}
		})
	}
}

// REGRESSION: a service that restarts inside the same alpha (reconfigure)
// must overwrite its old row — otherwise stale (PGID, port) entries
// accumulate and confuse later reapers / debuggers.
func TestRegister_sameServiceReplacesPriorEntry(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	p1, p2 := safeTestPGID(100), safeTestPGID(200)
	if err := Register(kc, home, Entry{Port: 1000, FsHash: "abc", Service: "svc", PGID: p1}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2000, FsHash: "abc", Service: "svc", PGID: p2}); err != nil {
		t.Fatal(err)
	}

	got, ok, _ := LookupPort(kc, home, 2000)
	if !ok || got.PGID != p2 {
		t.Errorf("new entry not present: ok=%v pgid=%d", ok, got.PGID)
	}
	if _, ok, _ := LookupPort(kc, home, 1000); ok {
		t.Error("stale entry on port 1000 survived a re-register")
	}
}

func TestListByFsHash_filtersByFsHash(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	if err := Register(kc, home, Entry{Port: 1, FsHash: "abc", Service: "s1", PGID: safeTestPGID(1)}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2, FsHash: "xyz", Service: "s2", PGID: safeTestPGID(2)}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 3, FsHash: "abc", Service: "s3", PGID: safeTestPGID(3)}); err != nil {
		t.Fatal(err)
	}

	got, err := ListByFsHash(kc, home, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("ListByFsHash(abc) = %d entries; want 2", len(got))
	}
	for _, e := range got {
		if e.FsHash != "abc" {
			t.Errorf("foreign entry leaked: %+v", e)
		}
	}
}

func TestRemove_byFsHashAndService(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	if err := Register(kc, home, Entry{Port: 1, FsHash: "abc", Service: "keep", PGID: safeTestPGID(1)}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2, FsHash: "abc", Service: "drop", PGID: safeTestPGID(2)}); err != nil {
		t.Fatal(err)
	}

	if err := Remove(kc, home, "abc", "drop"); err != nil {
		t.Fatal(err)
	}
	got, _ := ListByFsHash(kc, home, "abc")
	if len(got) != 1 || got[0].Service != "keep" {
		t.Errorf("Remove left wrong entries: %+v", got)
	}
}

func TestRemove_missingIsNoOp(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	if err := Remove(kc, home, "doesnt", "exist"); err != nil {
		t.Errorf("Remove on absent entry errored: %v", err)
	}
}

// REGRESSION: the registry file must be safe to read on first run
// (file doesn't exist yet). LookupPort/ListByFsHash should return
// "no entries" without surfacing an os.IsNotExist error.
func TestLookup_emptyHomeReturnsNoEntries(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	if _, ok, err := LookupPort(kc, home, 1000); err != nil || ok {
		t.Errorf("LookupPort on fresh home: ok=%v err=%v; want ok=false err=nil", ok, err)
	}
	got, err := ListByFsHash(kc, home, "anything")
	if err != nil {
		t.Errorf("ListByFsHash on fresh home: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("ListByFsHash on fresh home returned %d entries", len(got))
	}
}

// REGRESSION: two concurrent writers must serialize via the flock so
// neither sees the other mid-write. Without the lock, json.Unmarshal
// of a half-written file would error and entries would silently vanish.
func TestRegister_concurrentWritersSerialize(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	const goroutines = 8
	const each = 5
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range each {
				err := Register(kc, home, Entry{
					Port:    g*100 + i,
					FsHash:  "fs",
					Service: fmt.Sprintf("svc-%d-%d", g, i),
					PGID:    safeTestPGID(g*1000 + i),
				})
				if err != nil {
					t.Errorf("Register: %v", err)
				}
			}
		})
	}
	wg.Wait()

	got, err := ListByFsHash(kc, home, "fs")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != goroutines*each {
		t.Errorf("concurrent Register lost rows: got %d, want %d", len(got), goroutines*each)
	}
}

// REGRESSION: reaper must drop entries whose process group is already
// gone (clean exit between Register and Reap) without signalling them,
// AND must drop them from the registry too — otherwise every subsequent
// Reap re-checks them forever.
func TestReapByFsHash_dropsDeadEntriesWithoutSignal(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	if err := Register(kc, home, Entry{Port: 1, FsHash: "abc", Service: "ghost", PGID: safeTestPGID(9999)}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2, FsHash: "xyz", Service: "other", PGID: safeTestPGID(9998)}); err != nil {
		t.Fatal(err)
	}

	if err := ReapByFsHash(kc, home, "abc", 10*time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := ListByFsHash(kc, home, "abc"); len(got) != 0 {
		t.Errorf("dead entries not pruned: %+v", got)
	}
	if got, _ := ListByFsHash(kc, home, "xyz"); len(got) != 1 {
		t.Errorf("foreign fs_hash entry collateral-damaged: %+v", got)
	}
}

func TestReapByFsHash_skipsInvalidPGIDsAndPrunes(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	selfPGID := syscall.Getpgrp()

	// Write corrupt entries directly to disk (bypassing Register validation) to
	// simulate a corrupted or tampered registry.json.
	corrupt := []Entry{
		{Port: 1001, FsHash: "corrupt", Service: "zero", PGID: 0},
		{Port: 1002, FsHash: "corrupt", Service: "one", PGID: 1},
		{Port: 1003, FsHash: "corrupt", Service: "minus-one", PGID: -1},
		{Port: 1004, FsHash: "corrupt", Service: "neg-42", PGID: -42},
		{Port: 1005, FsHash: "corrupt", Service: "self-pgid", PGID: selfPGID},
		{Port: 2000, FsHash: "other", Service: "keep", PGID: safeTestPGID(50)},
	}
	raw, err := json.MarshalIndent(corrupt, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "registry.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var warnings []string
	log := warnLoggerFunc(func(_, format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	if err := ReapByFsHash(kc, home, "corrupt", 10*time.Millisecond, log); err != nil {
		t.Fatalf("ReapByFsHash: %v", err)
	}
	if len(warnings) != 5 {
		t.Fatalf("expected 5 skip warnings, got %d: %v", len(warnings), warnings)
	}
	for _, w := range warnings {
		if !strings.Contains(w, "skipping invalid pgid=") {
			t.Errorf("unexpected warning %q", w)
		}
	}
	if got, err := ListByFsHash(kc, home, "corrupt"); err != nil || len(got) != 0 {
		t.Fatalf("corrupt entries not pruned: got=%+v err=%v", got, err)
	}
	if got, err := ListByFsHash(kc, home, "other"); err != nil || len(got) != 1 {
		t.Fatalf("other fs_hash entry damaged: got=%+v err=%v", got, err)
	}
}

func TestReapByFsHash_skipsStaleBootID(t *testing.T) {
	if currentBootID() == "" {
		t.Fatal("expected non-empty currentBootID on this platform")
	}
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	cmdSleep := exec.Command("sleep", "60")
	cmdSleep.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmdSleep.Start(); err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmdSleep.Process.Pid, syscall.SIGKILL)
		_, _ = cmdSleep.Process.Wait()
	})
	pgid := cmdSleep.Process.Pid

	if err := Register(kc, home, Entry{
		Port:    4321,
		FsHash:  "stale-boot",
		Service: "sleeper",
		PGID:    pgid,
		BootID:  "00000000-0000-0000-0000-000000000000",
	}); err != nil {
		t.Fatal(err)
	}

	var warned bool
	log := warnLoggerFunc(func(_, format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "previous boot") {
			warned = true
		}
	})

	if err := ReapByFsHash(kc, home, "stale-boot", 10*time.Millisecond, log); err != nil {
		t.Fatalf("ReapByFsHash: %v", err)
	}
	if !warned {
		t.Fatal("expected warning for stale boot entry")
	}
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Fatalf("stale-boot reap killed live process group %d: %v", pgid, err)
	}
	if got, _ := ListByFsHash(kc, home, "stale-boot"); len(got) != 0 {
		t.Fatalf("stale-boot entry not pruned: %+v", got)
	}
}

// REGRESSION: reaper sends signals only to entries matching fsHash;
// peers from other federation levels / projects on the same host
// must not get killed.
func TestReapByFsHash_sparesOtherFsHashes(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	cmdSleep := exec.Command("sleep", "60")
	cmdSleep.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmdSleep.Start(); err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmdSleep.Process.Pid, syscall.SIGKILL)
		_, _ = cmdSleep.Process.Wait()
	})
	pgid := cmdSleep.Process.Pid

	if err := Register(kc, home, Entry{Port: 1, FsHash: "alive", Service: "sleeper", PGID: pgid}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2, FsHash: "abc", Service: "ghost", PGID: safeTestPGID(9999)}); err != nil {
		t.Fatal(err)
	}

	if err := ReapByFsHash(kc, home, "abc", 10*time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pgid, 0); err != nil {
		t.Errorf("reap targeting 'abc' killed sleeper from 'alive' fs_hash: %v", err)
	}
}

// Sanity: registry.json must be valid JSON post-write so external
// tooling (jq, future `zordon ports` debug cmd) can parse it.
func TestWriteEntries_producesParseableJSON(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	if err := Register(kc, home, Entry{Port: 1, FsHash: "abc", Service: "svc", PGID: safeTestPGID(1)}); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(home, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 || data[0] != '[' {
		t.Errorf("registry.json doesn't look like a JSON array: %q", string(data))
	}
}

func TestReapByFsHash_doesNotHoldLockDuringSignalPhase(t *testing.T) {
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})

	if err := Register(kc, home, Entry{Port: 1, FsHash: "reap-me", Service: "stuck", PGID: cmd.Process.Pid}); err != nil {
		t.Fatal(err)
	}
	if err := Register(kc, home, Entry{Port: 2, FsHash: "other", Service: "peer", PGID: safeTestPGID(9991)}); err != nil {
		t.Fatal(err)
	}

	var checked bool
	log := warnLoggerFunc(func(_, _ string, _ ...any) {
		if checked {
			return
		}
		checked = true
		done := make(chan error, 1)
		go func() {
			done <- Remove(kc, home, "other", "peer")
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Remove during ReapByFsHash signal phase: %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Errorf("Remove blocked during ReapByFsHash signal phase (registry.lock still held)")
		}
	})

	if err := ReapByFsHash(kc, home, "reap-me", time.Millisecond, log); err != nil {
		t.Fatalf("ReapByFsHash: %v", err)
	}
	if !checked {
		t.Fatal("expected ReapByFsHash to invoke logger during signal phase")
	}
}

func TestParseLinuxProcStart(t *testing.T) {
	cases := map[string]struct {
		stat string
		want string
	}{
		"normal comm": {
			stat: "1234 (sleep) S 1 1234 1234 0 -1 4194304 10 0 0 0 1 0 0 0 20 0 1 0 987654 100 200",
			want: "987654",
		},
		"comm with spaces and parens": {
			stat: "1234 (my (weird) proc) S 1 1234 1234 0 -1 4194304 10 0 0 0 1 0 0 0 20 0 1 0 424242 100",
			want: "424242",
		},
		"truncated line": {
			stat: "1234 (sleep) S 1 1234",
			want: "",
		},
		"malformed line": {
			stat: "not a stat line",
			want: "",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := parseLinuxProcStart(c.stat); got != c.want {
				t.Fatalf("parseLinuxProcStart(%q) = %q, want %q", c.stat, got, c.want)
			}
		})
	}
}

func safeTestPGID(offset int) int {
	pgid := 900000 + offset
	if pgid == syscall.Getpgrp() {
		pgid += 50000
	}
	return pgid
}

type warnLoggerFunc func(src, format string, args ...any)

func (f warnLoggerFunc) Warn(src, format string, args ...any) {
	f(src, format, args...)
}

func (f warnLoggerFunc) Error(src, format string, args ...any) {
	f(src, format, args...)
}
