package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

func TestWaitAlphaGone_deadPIDNotReportedAsTearingDown(t *testing.T) {
	cases := map[string]struct {
		passOldPID bool
	}{
		"no_live_old_state": {passOldPID: false},
		"old_pid_died":      {passOldPID: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			wsDir := t.TempDir()
			kc := zlock.NewGlobalKeychain(t.TempDir()).ForWorkspace(wsDir)
			deadPID := reapedChildPID(t)
			holdRawLockWithPID(t, filepath.Join(wsDir, "alpha.lock"), deadPID)

			oldPID := 0
			if c.passOldPID {
				oldPID = deadPID
			}
			sock := filepath.Join(t.TempDir(), "alpha.sock")

			err := waitAlphaGone(t.Context(), kc, sock, oldPID, true, 120*time.Millisecond, nil)
			if err == nil {
				t.Fatal("waitAlphaGone = nil while alpha.lock is held; want timeout error")
			}
			msg := err.Error()
			notWantTeardown := fmt.Sprintf("old alpha (pid=%d) still tearing down", deadPID)
			if strings.Contains(msg, notWantTeardown) {
				t.Errorf("error %q falsely reports dead alpha as still tearing down", msg)
			}
			notWantHeld := fmt.Sprintf("held by pid=%d", deadPID)
			if strings.Contains(msg, notWantHeld) {
				t.Errorf("error %q falsely reports dead alpha as lock holder", msg)
			}
			wantStale := fmt.Sprintf("stale pid=%d", deadPID)
			if !strings.Contains(msg, wantStale) || !strings.Contains(msg, "held by another process") {
				t.Errorf("error %q missing stale-PID diagnostic (%q / \"held by another process\")", msg, wantStale)
			}
		})
	}
}

func TestSudoCommand_stdinAndNonInteractive(t *testing.T) {
	in := strings.NewReader("input")
	var out bytes.Buffer

	cases := map[string]struct {
		sudo       bool
		stdin      io.Reader
		out        io.Writer
		wantArgs   []string
		wantNilIn  bool
		wantOutBuf bool
	}{
		"sudo nil stdin uses -n": {
			sudo:       true,
			stdin:      nil,
			out:        &out,
			wantArgs:   []string{"sudo", "-n", "/bin/sh", "-c", "echo hi"},
			wantNilIn:  true,
			wantOutBuf: true,
		},
		"sudo with stdin omits -n": {
			sudo:       true,
			stdin:      in,
			out:        &out,
			wantArgs:   []string{"sudo", "/bin/sh", "-c", "echo hi"},
			wantOutBuf: true,
		},
		"non-sudo with nil stdin": {
			sudo:       false,
			stdin:      nil,
			out:        &out,
			wantArgs:   []string{"/bin/sh", "-c", "echo hi"},
			wantNilIn:  true,
			wantOutBuf: true,
		},
		"nil out falls back to discard": {
			sudo:      true,
			stdin:     nil,
			out:       nil,
			wantArgs:  []string{"sudo", "-n", "/bin/sh", "-c", "echo hi"},
			wantNilIn: true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			cmd := sudoCommand("echo hi", c.sudo, c.stdin, c.out)
			if !slices.Equal(cmd.Args, c.wantArgs) {
				t.Errorf("cmd.Args = %v, want %v", cmd.Args, c.wantArgs)
			}
			if c.wantNilIn && cmd.Stdin != nil {
				t.Errorf("cmd.Stdin = %v, want nil", cmd.Stdin)
			}
			if !c.wantNilIn && cmd.Stdin != c.stdin {
				t.Errorf("cmd.Stdin = %v, want caller stdin", cmd.Stdin)
			}
			if c.wantOutBuf {
				if cmd.Stdout != &out || cmd.Stderr != &out {
					t.Errorf("cmd stdout/stderr did not route to caller writer")
				}
			} else if cmd.Stdout != io.Discard || cmd.Stderr != io.Discard {
				t.Errorf("nil out did not fall back to io.Discard")
			}
		})
	}
}

func TestRunSudoSteps_nilStdinAndCapturedOutput(t *testing.T) {
	var logBuf, cmdOut bytes.Buffer
	services := []*alphasfile.Service{{
		Toolchain: "go",
		Runtime: &alphasfile.RuntimeConfig{
			Name: "net",
			Sudo: []*alphasfile.SudoStep{{
				Name: "eof-check",
				// With stdin == nil, read returns EOF immediately (non-zero),
				// so the branch echoes and exits 0 without touching apply.
				Check: `if read line; then echo "unexpected-stdin:$line"; exit 1; else echo "eof-ok"; exit 0; fi`,
				Apply: `echo "should-not-run"`,
			}},
		},
	}}

	runSudoSteps(services, zlog.New(&logBuf, false), nil, &cmdOut)

	if !strings.Contains(cmdOut.String(), "eof-ok") {
		t.Errorf("cmd output = %q, want %q", cmdOut.String(), "eof-ok")
	}
	if !strings.Contains(logBuf.String(), "already satisfied, skipping") {
		t.Errorf("log output = %q, want check satisfaction message", logBuf.String())
	}
}

func TestDiscoverChain_leafOutsideBoundDoesNotClimb(t *testing.T) {
	base := t.TempDir()
	zordonHome := filepath.Join(base, "sandbox", ".zordon")
	mustDir(t, zordonHome)

	outsideParent := filepath.Join(base, "outside")
	outsideChild := filepath.Join(outsideParent, "proj")
	mustDir(t, outsideChild)
	mustWrite(t, filepath.Join(outsideParent, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(outsideChild, invocation.AlphasfileName), "sysenv = []\n")

	t.Chdir(outsideChild)

	chain, invFile, err := discoverChain(zordonHome)
	if err != nil {
		t.Fatalf("discoverChain: %v", err)
	}
	if len(chain) != 1 {
		t.Fatalf("chain = %v, want only leaf (must not climb outside bound)", chain)
	}
	if chain[0] != invFile {
		t.Errorf("chain[0] = %q, want invFile %q", chain[0], invFile)
	}
}

func TestDiscoverChain_leafInsideBoundClimbsAndStopsAtBound(t *testing.T) {
	outer := t.TempDir()
	bound := filepath.Join(outer, "sandbox")
	zordonHome := filepath.Join(bound, ".zordon")
	mid := filepath.Join(bound, "org")
	leaf := filepath.Join(mid, "app")
	mustDir(t, zordonHome)
	mustDir(t, leaf)

	mustWrite(t, filepath.Join(outer, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(bound, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(mid, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

	linkRoot := t.TempDir()
	leafLink := filepath.Join(linkRoot, "app-link")
	if err := zfs.Symlink(leaf, leafLink); err != nil {
		t.Fatalf("symlink leaf: %v", err)
	}
	homeLink := filepath.Join(linkRoot, "home-link")
	if err := zfs.Symlink(zordonHome, homeLink); err != nil {
		t.Fatalf("symlink home: %v", err)
	}

	realBound := mustEvalExisting(t, bound)
	realMid := mustEvalExisting(t, mid)
	realLeaf := mustEvalExisting(t, leaf)
	want := []string{
		filepath.Join(realBound, invocation.AlphasfileName),
		filepath.Join(realMid, invocation.AlphasfileName),
		filepath.Join(realLeaf, invocation.AlphasfileName),
	}

	cases := map[string]struct {
		chdir string
		home  string
	}{
		"direct path":         {chdir: leaf, home: zordonHome},
		"symlinked leaf":      {chdir: leafLink, home: zordonHome},
		"symlinked home":      {chdir: leaf, home: homeLink},
		"both paths symlinks": {chdir: leafLink, home: homeLink},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			t.Chdir(c.chdir)
			chain, invFile, err := discoverChain(c.home)
			if err != nil {
				t.Fatalf("discoverChain: %v", err)
			}
			resolved := make([]string, len(chain))
			for i, p := range chain {
				resolved[i] = mustEvalExisting(t, p)
			}
			if !slices.Equal(resolved, want) {
				t.Errorf("resolved chain = %v, want %v", resolved, want)
			}
			if chain[len(chain)-1] != invFile {
				t.Errorf("leaf chain[-1] = %q, want invFile %q", chain[len(chain)-1], invFile)
			}
		})
	}
}

func TestDiscoverChain_rejectsWorldWritableParent(t *testing.T) {
	cases := map[string]struct {
		dirMode  os.FileMode
		fileMode os.FileMode
		global   bool
	}{
		"world-writable parent dir 0777": {dirMode: 0o777, fileMode: 0o644},
		"sticky world-writable dir 1777": {dirMode: os.ModeSticky | 0o777, fileMode: 0o644},
		"world-writable parent file 666": {dirMode: 0o755, fileMode: 0o666},
		"world-writable global home dir": {dirMode: 0o777, fileMode: 0o644, global: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			bound := t.TempDir()
			zordonHome := filepath.Join(bound, ".zordon")
			parent := filepath.Join(bound, "parent")
			leaf := filepath.Join(parent, "child")
			mustDir(t, zordonHome)
			mustDir(t, leaf)
			mustWrite(t, filepath.Join(leaf, invocation.AlphasfileName), "sysenv = []\n")

			targetDir := parent
			if c.global {
				targetDir = zordonHome
			}
			targetFile := filepath.Join(targetDir, invocation.AlphasfileName)
			mustWrite(t, targetFile, "sysenv = []\n")

			if err := os.Chmod(targetFile, c.fileMode); err != nil {
				t.Fatalf("chmod file: %v", err)
			}
			if err := os.Chmod(targetDir, c.dirMode); err != nil {
				t.Fatalf("chmod dir: %v", err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(targetDir, 0o700)
				_ = os.Chmod(targetFile, 0o600)
			})

			t.Chdir(leaf)
			_, _, err := discoverChain(zordonHome)
			if err == nil {
				t.Fatalf("discoverChain succeeded for %s, want rejection error", hint)
			}
			if !strings.Contains(err.Error(), "world-writable") {
				t.Errorf("discoverChain error = %q, want mention of world-writable", err.Error())
			}
		})
	}
}

func TestContainsResolvedPath(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, invocation.AlphasfileName)
	other := filepath.Join(dir, "OtherAlphasfile")
	mustWrite(t, orig, "sysenv = []\n")
	mustWrite(t, other, "sysenv = []\n")

	sym := filepath.Join(dir, "Alphasfile.sym")
	if err := zfs.Symlink(orig, sym); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	hard := filepath.Join(dir, "Alphasfile.hard")
	if err := os.Link(orig, hard); err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	dirLink := filepath.Join(t.TempDir(), "dir-link")
	if err := zfs.Symlink(dir, dirLink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	if !containsResolvedPath([]string{orig}, orig) {
		t.Error("exact match = false, want true")
	}
	if !containsResolvedPath([]string{orig}, sym) {
		t.Error("symlink match = false, want true")
	}
	if !containsResolvedPath([]string{orig}, hard) {
		t.Error("hardlink match (SameFile) = false, want true")
	}
	if containsResolvedPath([]string{orig}, other) {
		t.Error("distinct file = true, want false")
	}
	if !containsResolvedPath([]string{filepath.Join(dir, "missing")}, filepath.Join(dirLink, "missing")) {
		t.Error("missing file via symlinked parent = false, want true")
	}
	if containsResolvedPath([]string{filepath.Join(dir, "missing-a")}, filepath.Join(dir, "missing-b")) {
		t.Error("distinct missing files = true, want false")
	}

	// On case-insensitive filesystems (e.g. macOS APFS), case variants refer to
	// the same inode even though lexical/resolved spellings differ.
	caseVariant := filepath.Join(dir, strings.ToLower(invocation.AlphasfileName))
	if origInfo, err := zfs.Stat(orig); err == nil {
		if varInfo, err := zfs.Stat(caseVariant); err == nil && zfs.SameFile(origInfo, varInfo) {
			if !containsResolvedPath([]string{orig}, caseVariant) {
				t.Errorf("case-variant match (%q vs %q) = false, want true", orig, caseVariant)
			}
		}
	}
}

func TestSpawnAlpha_workDirAndParentPipeCleanup(t *testing.T) {
	scriptDir := t.TempDir()
	fakeAlpha := filepath.Join(scriptDir, "fake-alpha")
	script := `#!/bin/sh
pwd > "$TEST_PWD_FILE"
printf 'READY=1\n' >&3
cat <&4 >/dev/null
printf 'eof\n' > "$TEST_EOF_FILE"
`
	if err := os.WriteFile(fakeAlpha, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake alpha: %v", err)
	}

	t.Run("sets cmd.Dir and closes parentW on release", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "project")
		mustDir(t, workDir)
		pwdFile := filepath.Join(t.TempDir(), "pwd.txt")
		eofFile := filepath.Join(t.TempDir(), "eof.txt")

		release, err := spawnAlpha(
			fakeAlpha,
			filepath.Join(t.TempDir(), "alpha.log"),
			filepath.Join(t.TempDir(), "alpha.sock"),
			workDir,
			t.TempDir(),
			5*time.Second,
			false,
			"",
			0,
			zlog.New(io.Discard, false),
			map[string]string{
				"TEST_PWD_FILE": pwdFile,
				"TEST_EOF_FILE": eofFile,
			},
		)
		if err != nil {
			t.Fatalf("spawnAlpha: %v", err)
		}
		defer release()

		gotPwd := strings.TrimSpace(readBack(t, pwdFile))
		wantPwd := mustEvalExisting(t, workDir)
		if mustEvalExisting(t, gotPwd) != wantPwd {
			t.Errorf("alpha cwd = %q, want %q", gotPwd, wantPwd)
		}

		// Parent pipe must stay open after READY until release is invoked.
		time.Sleep(50 * time.Millisecond)
		if zfs.Exists(eofFile) {
			t.Fatal("parent watch pipe closed prematurely before release()")
		}

		release()
		release() // idempotent

		waitFilePresent(t, eofFile, 3*time.Second)
	})

	t.Run("early exit returns error without leaking", func(t *testing.T) {
		failAlpha := filepath.Join(scriptDir, "fail-alpha")
		if err := os.WriteFile(failAlpha, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatalf("write fail alpha: %v", err)
		}
		release, err := spawnAlpha(
			failAlpha,
			filepath.Join(t.TempDir(), "alpha.log"),
			filepath.Join(t.TempDir(), "alpha.sock"),
			t.TempDir(),
			t.TempDir(),
			5*time.Second,
			false,
			"",
			0,
			zlog.New(io.Discard, false),
			nil,
		)
		if err == nil {
			if release != nil {
				release()
			}
			t.Fatal("spawnAlpha succeeded for exiting child, want error")
		}
	})

	t.Run("concurrent spawns are race-free", func(t *testing.T) {
		const n = 6
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				dir := filepath.Join(t.TempDir(), fmt.Sprintf("w%d", idx))
				if err := os.MkdirAll(dir, 0o755); err != nil {
					errs <- err
					return
				}
				pwdFile := filepath.Join(dir, "pwd.txt")
				eofFile := filepath.Join(dir, "eof.txt")
				release, err := spawnAlpha(
					fakeAlpha,
					filepath.Join(dir, "alpha.log"),
					filepath.Join(dir, "alpha.sock"),
					dir,
					dir,
					5*time.Second,
					false,
					"",
					0,
					zlog.New(io.Discard, false),
					map[string]string{
						"TEST_PWD_FILE": pwdFile,
						"TEST_EOF_FILE": eofFile,
					},
				)
				if err != nil {
					errs <- err
					return
				}
				release()
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					if zfs.Exists(eofFile) {
						return
					}
					time.Sleep(15 * time.Millisecond)
				}
				errs <- fmt.Errorf("worker %d: parent pipe did not observe EOF", idx)
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent spawnAlpha: %v", err)
		}
	})
}

func mustEvalExisting(t *testing.T, p string) string {
	t.Helper()
	got, err := zfs.EvalExisting(p)
	if err != nil {
		t.Fatalf("EvalExisting(%q): %v", p, err)
	}
	return got
}

func waitFilePresent(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if zfs.Exists(path) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to appear", path)
}

func reapedChildPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run no-op child: %v", err)
	}
	return cmd.Process.Pid
}

func holdRawLockWithPID(t *testing.T, lockPath string, pid int) {
	t.Helper()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open %s: %v", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		t.Fatalf("flock %s: %v", lockPath, err)
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		t.Fatalf("write pid to %s: %v", lockPath, err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	})
}
