package zfs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestZordonHome_overrideWins(t *testing.T) {
	got, err := ZordonHome("/from/flag")
	if err != nil {
		t.Fatalf("ZordonHome(/from/flag): %v", err)
	}
	if got != "/from/flag" {
		t.Errorf("ZordonHome(/from/flag) = %q; want explicit override to win", got)
	}
}

func TestZordonHome_relativeOverrideResolvesToAbs(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	got, err := ZordonHome(".zordon")
	if err != nil {
		t.Fatalf("ZordonHome(.zordon): %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("ZordonHome(.zordon) = %q; want absolute path", got)
	}
	gotReal, err := EvalExisting(got)
	if err != nil {
		t.Fatal(err)
	}
	wantReal, err := EvalExisting(filepath.Join(work, ".zordon"))
	if err != nil {
		t.Fatal(err)
	}
	if gotReal != wantReal {
		t.Errorf("ZordonHome(.zordon) resolved = %q; want %q", gotReal, wantReal)
	}
}

// Not parallel: it mutates the process working directory.
func TestChdir(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	target := t.TempDir()
	if err := Chdir(target); err != nil {
		t.Fatalf("Chdir(%q): %v", target, err)
	}

	got, err := Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// macOS temp dirs are behind symlinks; compare resolved paths.
	gotResolved, _ := filepath.EvalSymlinks(got)
	wantResolved, _ := filepath.EvalSymlinks(target)
	if gotResolved != wantResolved {
		t.Errorf("after Chdir, Getwd = %q; want %q", gotResolved, wantResolved)
	}

	if err := Chdir(filepath.Join(target, "does-not-exist")); err == nil {
		t.Error("Chdir to a nonexistent dir returned nil; want an error")
	}
}

func TestZordonHome_defaultsToUserHomeZordon(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal("UserHomeDir unavailable on this platform")
	}
	want := filepath.Join(home, ".zordon")
	got, err := ZordonHome("")
	if err != nil {
		t.Fatalf("ZordonHome(\"\"): %v", err)
	}
	if got != want {
		t.Errorf("ZordonHome(\"\") = %q; want %q", got, want)
	}
}

func TestZordonHome_expandsTildeAndTrimsWhitespace(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal("UserHomeDir unavailable on this platform")
	}

	cases := map[string]struct {
		override string
		want     string
	}{
		"tilde root":      {override: "~", want: filepath.Clean(home)},
		"tilde subdir":    {override: "~/custom", want: filepath.Join(home, "custom")},
		"padded tilde":    {override: "  ~/spaced  ", want: filepath.Join(home, "spaced")},
		"whitespace only": {override: "   ", want: filepath.Join(home, ".zordon")},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ZordonHome(c.override)
			if err != nil {
				t.Fatalf("ZordonHome(%q): %v", c.override, err)
			}
			if got != c.want {
				t.Errorf("ZordonHome(%q) = %q, want %q", c.override, got, c.want)
			}
		})
	}
}

func TestZordonHome_relativeEnvHomeResolvesToAbs(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	t.Setenv("HOME", "relhome")

	wantSuffix := string(filepath.Separator) + filepath.Join("relhome", ".zordon")
	wantReal, err := EvalExisting(filepath.Join(work, "relhome", ".zordon"))
	if err != nil {
		t.Fatal(err)
	}

	for hint, override := range map[string]string{
		"empty":           "",
		"whitespace only": "   ",
	} {
		t.Run(hint, func(t *testing.T) {
			got, err := ZordonHome(override)
			if err != nil {
				t.Fatalf("ZordonHome(%q): %v", override, err)
			}
			if !filepath.IsAbs(got) {
				t.Fatalf("ZordonHome(%q) = %q, want absolute path", override, got)
			}
			if !strings.HasSuffix(got, wantSuffix) {
				t.Errorf("ZordonHome(%q) = %q, want suffix %q", override, got, wantSuffix)
			}
			gotReal, err := EvalExisting(got)
			if err != nil {
				t.Fatal(err)
			}
			if gotReal != wantReal {
				t.Errorf("ZordonHome(%q) resolved = %q, want %q", override, gotReal, wantReal)
			}
		})
	}
}

func TestZordonHome_unsetHomeReturnsError(t *testing.T) {
	t.Setenv("HOME", "")

	cases := map[string]string{
		"empty":           "",
		"whitespace only": "   ",
		"tilde root":      "~",
		"tilde subdir":    "~/x",
	}
	for hint, override := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ZordonHome(override)
			if err == nil {
				t.Fatalf("ZordonHome(%q) = (%q, nil), want error with unset HOME", override, got)
			}
			if got != "" {
				t.Errorf("ZordonHome(%q) returned path %q alongside error %v", override, got, err)
			}
		})
	}

	got, err := ZordonHome("/explicit/home")
	if err != nil {
		t.Fatalf("ZordonHome(/explicit/home) with unset HOME: %v", err)
	}
	if got != "/explicit/home" {
		t.Errorf("ZordonHome(/explicit/home) = %q, want /explicit/home", got)
	}
}

func TestFileDescriptor_setAndValidate(t *testing.T) {
	cases := map[string]struct {
		in      string
		want    int
		wantErr bool
	}{
		"empty":   {"", 0, false},
		"zero":    {"0", 0, false},
		"valid":   {"3", 3, false},
		"high":    {"99", 99, false},
		"stdin":   {"0", 0, false},
		"stdout":  {"1", 0, true},
		"stderr":  {"2", 0, true},
		"neg":     {"-1", 0, true},
		"garbage": {"oops", 0, true},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			var fd FileDescriptor
			err := fd.Set(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("Set(%q) wanted error; got fd=%d", c.in, fd)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", c.in, err)
			}
			if int(fd) != c.want {
				t.Errorf("Set(%q) → %d; want %d", c.in, int(fd), c.want)
			}
		})
	}
}

func TestDirName_setTrimsWhitespace(t *testing.T) {
	var d DirName
	if err := d.Set("  /some/path  "); err != nil {
		t.Fatal(err)
	}
	if d.Path() != "/some/path" {
		t.Errorf("DirName=%q; want trimmed", d.Path())
	}
}

func TestResolver_AlphaLogFile_overrideWins(t *testing.T) {
	got := NewResolver("/ws/a", "deadbeefcafef00d").AlphaLogFile("/explicit/alpha.log")
	if got != "/explicit/alpha.log" {
		t.Errorf("AlphaLogFile(override) = %q; want the explicit path to win", got)
	}
}

func TestResolver_AlphaLogFile_fallbackIsHashNamespaced(t *testing.T) {
	a := NewResolver("/ws/a", "deadbeefcafef00d").AlphaLogFile("")
	want := filepath.Join(SystemTempDir(), "alpha-deadbeefcafef00d.log")
	if a != want {
		t.Errorf("AlphaLogFile(\"\") = %q; want %q", a, want)
	}

	// Different workspaces (different FsHash) must not collide on one
	// shared alpha.log — that's the whole point of the hash in the name.
	b := NewResolver("/ws/b", "0123456789abcdef").AlphaLogFile("")
	if a == b {
		t.Errorf("two workspaces share default alpha log %q — hash not in the name", a)
	}
}

func TestResolver_ToolBinDirs(t *testing.T) {
	sep := string(os.PathListSeparator)
	cases := map[string]struct {
		fullPATH string
		basePATH string
		want     []string
	}{
		"single prepended dir": {
			"/dd/installs/pg/bin" + sep + "/zordon/bin" + sep + "/usr/bin",
			"/zordon/bin" + sep + "/usr/bin",
			[]string{"/dd/installs/pg/bin"},
		},
		"multiple leading dirs": {
			"/pg/bin" + sep + "/pg/lib/bin" + sep + "/zordon/bin",
			"/zordon/bin",
			[]string{"/pg/bin", "/pg/lib/bin"},
		},
		"shared dir in base excluded": {
			"/pg/bin" + sep + "/zordon/bin" + sep + "/usr/bin",
			"/zordon/bin" + sep + "/usr/bin",
			[]string{"/pg/bin"},
		},
		"empty delta": {
			"/zordon/bin" + sep + "/usr/bin",
			"/zordon/bin" + sep + "/usr/bin",
			nil,
		},
		"empty base returns all": {
			"/a" + sep + "/b",
			"",
			[]string{"/a", "/b"},
		},
		"base dir mid-list stops the walk": {
			"/new" + sep + "/usr/bin" + sep + "/other-new",
			"/usr/bin",
			[]string{"/new"},
		},
		"empty full path": {
			"",
			"/usr/bin",
			nil,
		},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := NewResolver("", "").ForToolchain(c.fullPATH, c.basePATH).ToolBinDirs()
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}
}

func TestResolver_ToolBinDirs_panicsWhenUnscoped(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic when ToolBinDirs is called without ForToolchain")
		}
	}()
	_ = NewResolver("/ws", "abc").ToolBinDirs()
}

// CheckSpawnCwd is the spawn-time companion to ServiceCwd (issue #44): a
// missing working directory must be named explicitly, never surfaced as the
// os/exec fork/exec-against-the-toolchain-binary red herring — so the word
// "fork/exec" must never appear in its message.
func TestCheckSpawnCwd(t *testing.T) {
	tmp := t.TempDir()
	existing := tmp
	missing := filepath.Join(tmp, "gone")
	aFile := filepath.Join(tmp, "afile")
	if err := AtomicWrite(aFile, []byte("x")); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}

	cases := map[string]struct {
		dir     string
		exe     string
		wantErr bool
		want    []string // substrings the message must contain
		notWant []string // substrings the message must NOT contain
	}{
		"existing dir": {
			dir: existing, exe: "./cmd/foo", wantErr: false,
		},
		"missing dir with exe": {
			dir: missing, exe: "./cmd/foo", wantErr: true,
			want:    []string{missing, `"./cmd/foo"`, "does not exist"},
			notWant: []string{"fork/exec"},
		},
		"missing dir no exe": {
			dir: missing, exe: "", wantErr: true,
			want:    []string{missing, "does not exist"},
			notWant: []string{"fork/exec"},
		},
		"missing dir dot exe": {
			dir: missing, exe: ".", wantErr: true,
			want:    []string{missing, "does not exist"},
			notWant: []string{`"."`, "fork/exec"},
		},
		"empty dir short-circuits": {
			dir: "", exe: "./cmd/foo", wantErr: false,
		},
		"path is a file": {
			dir: aFile, exe: "x", wantErr: true,
			want: []string{aFile, "not a directory"},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := CheckSpawnCwd(c.dir, c.exe)
			if c.wantErr && err == nil {
				t.Fatalf("CheckSpawnCwd(%q, %q) = nil, want error", c.dir, c.exe)
			}
			if !c.wantErr {
				if err != nil {
					t.Fatalf("CheckSpawnCwd(%q, %q) = %v, want nil", c.dir, c.exe, err)
				}
				return
			}
			msg := err.Error()
			for _, w := range c.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error %q missing substring %q", msg, w)
				}
			}
			for _, nw := range c.notWant {
				if strings.Contains(msg, nw) {
					t.Errorf("error %q unexpectedly contains %q", msg, nw)
				}
			}
		})
	}
}

func TestTryLock(t *testing.T) {
	dir := t.TempDir()

	unlock, err := TryLock(dir, "aqua:etcd-io/etcd-3.5")
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	wantPath := filepath.Join(dir, "aqua-etcd-io-etcd-3.5.lock")
	if !Exists(wantPath) {
		t.Fatalf("expected sanitized lock file %s to exist", wantPath)
	}

	_, err = TryLock(dir, "aqua:etcd-io/etcd-3.5")
	if !errors.Is(err, ErrLocked) {
		unlock()
		t.Fatalf("TryLock while held = %v, want ErrLocked", err)
	}
	var lockErr *LockError
	if !errors.As(err, &lockErr) || lockErr.HolderPID != os.Getpid() || lockErr.Path != wantPath {
		unlock()
		t.Fatalf("LockError = %+v, want HolderPID=%d Path=%s", lockErr, os.Getpid(), wantPath)
	}

	unlock()

	unlock2, err := TryLock(dir, "aqua:etcd-io/etcd-3.5")
	if err != nil {
		t.Fatalf("TryLock after unlock: %v", err)
	}
	unlock2()
}

func TestLock_waitsUntilUnlocked(t *testing.T) {
	dir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		unlock1, err := TryLock(dir, "start")
		if err != nil {
			t.Fatalf("TryLock: %v", err)
		}
		go func() {
			select {
			case <-time.After(150 * time.Millisecond):
			case <-t.Context().Done():
			}
			unlock1()
		}()

		unlock2, err := Lock(t.Context(), dir, "start")
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		unlock2()
	})
}

func TestLock_contextCancelled(t *testing.T) {
	dir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		unlock, err := TryLock(dir, "start")
		if err != nil {
			t.Fatalf("TryLock: %v", err)
		}
		defer unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err = Lock(ctx, dir, "start")
		if !errors.Is(err, ErrLocked) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Lock error = %v, want ErrLocked and context.DeadlineExceeded", err)
		}
		var lockErr *LockError
		if !errors.As(err, &lockErr) || lockErr.HolderPID != os.Getpid() {
			t.Fatalf("LockError = %+v, want HolderPID=%d", lockErr, os.Getpid())
		}
	})
}

func TestSameFile_detectsAtomicReplacement(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	if err := AtomicWrite(p, []byte("v1\n")); err != nil {
		t.Fatal(err)
	}
	fi1, err := Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	fi1Again, err := Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !SameFile(fi1, fi1Again) {
		t.Fatal("SameFile(fi1, fi1Again) = false; want true for unchanged file")
	}

	if err := AtomicWrite(p, []byte("v2\n")); err != nil {
		t.Fatal(err)
	}
	fi2, err := Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if SameFile(fi1, fi2) {
		t.Fatal("SameFile(fi1, fi2) = true after AtomicWrite rename; want false")
	}
}

func TestAtomicWriteExecutable(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mise")
	if err := AtomicWriteExecutable(bin, strings.NewReader("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatalf("AtomicWriteExecutable: %v", err)
	}
	if !IsExecutableFile(bin) {
		t.Fatalf("IsExecutableFile(%s) = false; want executable", bin)
	}
	got, err := Read(bin)
	if err != nil || string(got) != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("Read(%s) = (%q, %v)", bin, string(got), err)
	}
}

func TestTryLock_staleHolderPID(t *testing.T) {
	dir := t.TempDir()
	deadPID := reapedChildPID(t)
	lockPath := filepath.Join(dir, "alpha.lock")
	holdRawLockWithPID(t, lockPath, deadPID)

	_, err := TryLock(dir, "alpha")
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock = %v, want ErrLocked", err)
	}
	var lockErr *LockError
	if !errors.As(err, &lockErr) {
		t.Fatalf("TryLock error %T does not unwrap to *LockError", err)
	}
	if lockErr.HolderPID != 0 {
		t.Errorf("LockError.HolderPID = %d for dead process, want 0", lockErr.HolderPID)
	}
	msg := err.Error()
	wantStale := fmt.Sprintf("stale pid=%d", deadPID)
	if !strings.Contains(msg, wantStale) || !strings.Contains(msg, "held by another process") {
		t.Errorf("error %q missing stale-holder diagnostic (%q / \"held by another process\")", msg, wantStale)
	}
	notWant := fmt.Sprintf("held by pid=%d", deadPID)
	if strings.Contains(msg, notWant) {
		t.Errorf("error %q falsely blames dead process (%q)", msg, notWant)
	}
}

func TestLock_holderDiesMidWait(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "alpha.lock")

	cmd := exec.Command("/bin/sh", "-c", "sleep 60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	childPID := cmd.Process.Pid
	holdRawLockWithPID(t, lockPath, childPID)

	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		time.Sleep(60 * time.Millisecond)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-reaped
	})

	ctx, cancel := context.WithTimeout(t.Context(), 220*time.Millisecond)
	defer cancel()

	_, err := Lock(ctx, dir, "alpha")
	if !errors.Is(err, ErrLocked) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock = %v, want ErrLocked and DeadlineExceeded", err)
	}
	var lockErr *LockError
	if !errors.As(err, &lockErr) {
		t.Fatalf("Lock error %T does not unwrap to *LockError", err)
	}
	if lockErr.HolderPID != 0 {
		t.Errorf("LockError.HolderPID = %d after holder died mid-wait, want 0", lockErr.HolderPID)
	}
	msg := err.Error()
	wantStale := fmt.Sprintf("stale pid=%d", childPID)
	if !strings.Contains(msg, wantStale) || !strings.Contains(msg, "held by another process") {
		t.Errorf("error %q missing stale-holder diagnostic (%q / \"held by another process\")", msg, wantStale)
	}
}

func TestTryLock_sanitizedEmptyNamePanics(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"dotdot":    "..",
		"dot":       ".",
		"slash":     "/",
		"slashes":   "///...",
		"dashes":    "---",
		"colons":    ":::",
		"backslash": `\`,
	}
	for hint, name := range cases {
		t.Run(hint, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("TryLock(dir, %q) did not panic", name)
				}
			}()
			_, _ = TryLock(dir, name)
		})
	}
}

func TestAtomicWriteKeepingMode_replacesSymlinkWithoutChmodTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := AtomicWriteKeepingMode(link, []byte("replaced")); err != nil {
		t.Fatalf("AtomicWriteKeepingMode: %v", err)
	}

	linfo, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		t.Fatal("link is still a symlink; want atomic replacement with regular file")
	}
	if got := linfo.Mode().Perm(); got != filePerm {
		t.Errorf("replaced file mode = %o; want %o", got, filePerm)
	}
	gotTarget, err := os.ReadFile(target)
	if err != nil || string(gotTarget) != "original" {
		t.Errorf("symlink target modified: (%q, %v)", gotTarget, err)
	}
	tinfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := tinfo.Mode().Perm(); got != 0o644 {
		t.Errorf("symlink target mode changed to %o; want 0644", got)
	}
}

func TestIsWorldWritableDir(t *testing.T) {
	base := t.TempDir()
	cases := map[string]struct {
		mode os.FileMode
		file bool
		want bool
	}{
		"private 0700":        {mode: 0o700, want: false},
		"standard 0755":       {mode: 0o755, want: false},
		"world writable 0777": {mode: 0o777, want: true},
		"sticky 1777":         {mode: os.ModeSticky | 0o777, want: true},
		"world writable file": {mode: 0o666, file: true, want: false},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := filepath.Join(base, strings.ReplaceAll(hint, " ", "_"))
			if c.file {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, c.mode); err != nil {
				t.Fatal(err)
			}
			got, err := IsWorldWritableDir(p)
			if err != nil {
				t.Fatalf("IsWorldWritableDir: %v", err)
			}
			if got != c.want {
				t.Errorf("IsWorldWritableDir(%o) = %v; want %v", c.mode, got, c.want)
			}
		})
	}
}

func TestIsSafeFileRoot(t *testing.T) {
	base := t.TempDir()

	safe0700 := filepath.Join(base, "safe-0700")
	safe0750 := filepath.Join(base, "safe-0750")
	safe0755 := filepath.Join(base, "safe-0755")
	wwDir := filepath.Join(base, "world-writable")
	stickyDir := filepath.Join(base, "sticky")
	stickyWWDir := filepath.Join(base, "sticky-ww")
	for _, spec := range []struct {
		dir  string
		mode os.FileMode
	}{
		{safe0700, 0o700},
		{safe0750, 0o750},
		{safe0755, 0o755},
		{wwDir, 0o777},
		{stickyDir, os.ModeSticky | 0o755},
		{stickyWWDir, os.ModeSticky | 0o777},
	} {
		if err := os.Mkdir(spec.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(spec.dir, spec.mode); err != nil {
			t.Fatal(err)
		}
		dir := spec.dir
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}

	regFile := filepath.Join(base, "regular.txt")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	sysTmp := filepath.Clean(SystemTempDir())
	realSysTmp, err := EvalExisting(sysTmp)
	if err != nil {
		t.Fatalf("EvalExisting(%q): %v", sysTmp, err)
	}

	linkSafe := filepath.Join(base, "link-safe")
	linkTmp := filepath.Join(base, "link-tmp")
	linkSysTmp := filepath.Join(base, "link-systmp")
	linkRoot := filepath.Join(base, "link-root")
	linkWW := filepath.Join(base, "link-ww")
	linkSticky := filepath.Join(base, "link-sticky")
	linkFile := filepath.Join(base, "link-file")
	linkDangling := filepath.Join(base, "link-dangling")
	loopA := filepath.Join(base, "loop-a")
	loopB := filepath.Join(base, "loop-b")
	for _, l := range []struct {
		link   string
		target string
	}{
		{linkSafe, safe0750},
		{linkTmp, "/tmp"},
		{linkSysTmp, sysTmp},
		{linkRoot, "/"},
		{linkWW, wwDir},
		{linkSticky, stickyDir},
		{linkFile, regFile},
		{linkDangling, filepath.Join(base, "does-not-exist")},
		{loopA, loopB},
		{loopB, loopA},
	} {
		if err := os.Symlink(l.target, l.link); err != nil {
			t.Fatal(err)
		}
	}

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"safe dir 0700":                  {dir: safe0700, want: true},
		"safe dir 0750":                  {dir: safe0750, want: true},
		"safe dir 0755":                  {dir: safe0755, want: true},
		"not-yet-created dir":            {dir: filepath.Join(safe0750, "workspaces", "main", "etc"), want: true},
		"symlink to safe dir":            {dir: linkSafe, want: true},
		"symlink to safe dir with slash": {dir: linkSafe + string(filepath.Separator), want: true},
		"missing subdir via safe link":   {dir: filepath.Join(linkSafe, "workspaces", "main", "etc"), want: true},
		"empty":                          {dir: "", want: false},
		"whitespace":                     {dir: "   ", want: false},
		"nul byte":                       {dir: safe0750 + "\x00x", want: false},
		"relative path":                  {dir: "workspaces/main", want: false},
		"filesystem root":                {dir: "/", want: false},
		"/tmp":                           {dir: "/tmp", want: false},
		"/private/tmp":                   {dir: "/private/tmp", want: false},
		"system temp dir":                {dir: sysTmp, want: false},
		"resolved system temp dir":       {dir: realSysTmp, want: false},
		"regular file":                   {dir: regFile, want: false},
		"path through regular file":      {dir: filepath.Join(regFile, "sub"), want: false},
		"world-writable dir 0777":        {dir: wwDir, want: false},
		"sticky dir 1755":                {dir: stickyDir, want: false},
		"sticky world-writable dir 1777": {dir: stickyWWDir, want: false},
		"symlink to /tmp":                {dir: linkTmp, want: false},
		"symlink to system temp dir":     {dir: linkSysTmp, want: false},
		"symlink to /":                   {dir: linkRoot, want: false},
		"symlink to 0777 dir":            {dir: linkWW, want: false},
		"symlink to sticky dir":          {dir: linkSticky, want: false},
		"symlink to regular file":        {dir: linkFile, want: false},
		"dangling symlink":               {dir: linkDangling, want: false},
		"dangling symlink with slash":    {dir: linkDangling + string(filepath.Separator), want: false},
		"symlink loop":                   {dir: loopA, want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsSafeFileRoot(c.dir); got != c.want {
				t.Errorf("IsSafeFileRoot(%q) = %v; want %v", c.dir, got, c.want)
			}
		})
	}
}

func TestOwnedByCurrentUser(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "mine")
	if err := AtomicWrite(f, []byte("x")); err != nil {
		t.Fatal(err)
	}
	owned, err := OwnedByCurrentUser(f)
	if err != nil || !owned {
		t.Fatalf("OwnedByCurrentUser(own file) = (%v, %v); want (true, nil)", owned, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(f, link); err != nil {
		t.Fatal(err)
	}
	owned, err = OwnedByCurrentUser(link)
	if err != nil || !owned {
		t.Fatalf("OwnedByCurrentUser(own symlink) = (%v, %v); want (true, nil)", owned, err)
	}
	if _, err := OwnedByCurrentUser(filepath.Join(dir, "missing")); !IsMissingErr(err) {
		t.Errorf("OwnedByCurrentUser(missing) err = %v; want ErrNotExist", err)
	}
}

func TestUserHomeDir(t *testing.T) {
	want := t.TempDir()
	t.Setenv("HOME", want)
	got, err := UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if got != want {
		t.Errorf("UserHomeDir = %q; want %q", got, want)
	}
}

func TestLstat(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	info, err := Lstat(link)
	if err != nil {
		t.Fatalf("Lstat(link): %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Lstat(link) mode = %v; want symlink", info.Mode())
	}
}

func TestEnsurePrivateDir_createsAndTightensOwnedDirs(t *testing.T) {
	t.Run("creates missing leaf at 0700", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "leaf")
		if err := EnsurePrivateDir(dir); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		assertDirMode(t, dir, 0o700)
	})

	t.Run("creates nested missing parents at 0700", func(t *testing.T) {
		base := t.TempDir()
		parent := filepath.Join(base, "a")
		leaf := filepath.Join(parent, "b")
		if err := EnsurePrivateDir(leaf); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		assertDirMode(t, parent, 0o700)
		assertDirMode(t, leaf, 0o700)
	})

	t.Run("tightens owned 0755 dir to 0700", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "owned")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := EnsurePrivateDir(dir); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		assertDirMode(t, dir, 0o700)
	})
}

func TestEnsurePrivateDir_rejectsSymlinkWithoutChmodTarget(t *testing.T) {
	base := t.TempDir()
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

	if err := EnsurePrivateDir(link); err == nil {
		t.Fatal("EnsurePrivateDir(symlink) = nil; want error")
	}
	if err := EnsurePrivateDir(link + string(filepath.Separator)); err == nil {
		t.Fatal("EnsurePrivateDir(symlink/) = nil; want error")
	}
	assertDirMode(t, victim, 0o755)
}

func TestEnsurePrivateDir_rejectsDanglingSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "nonexistent")
	link := filepath.Join(base, "dangling")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := EnsurePrivateDir(link); err == nil {
		t.Fatal("EnsurePrivateDir(dangling symlink) = nil; want error")
	}
	if Exists(target) {
		t.Fatal("dangling symlink target was created")
	}
}

func TestEnsurePrivateDir_rejectsSharedAndInvalidPaths(t *testing.T) {
	base := t.TempDir()

	filePath := filepath.Join(base, "regular")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(filePath); err == nil {
		t.Fatal("EnsurePrivateDir(regular file) = nil; want error")
	}

	cases := map[string]struct {
		mode os.FileMode
	}{
		"world writable 0777": {mode: 0o777},
		"sticky 1755":         {mode: os.ModeSticky | 0o755},
		"sticky world 1777":   {mode: os.ModeSticky | 0o777},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := filepath.Join(base, strings.ReplaceAll(hint, " ", "_"))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := EnsurePrivateDir(dir); err == nil {
				t.Fatalf("EnsurePrivateDir(%o) = nil; want error", c.mode)
			}
			after, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != before.Mode() {
				t.Errorf("mode changed from %v to %v on rejected dir", before.Mode(), after.Mode())
			}
		})
	}

	for _, bad := range []string{"", "   ", "/", "/tmp"} {
		if err := EnsurePrivateDir(bad); err == nil {
			t.Errorf("EnsurePrivateDir(%q) = nil; want error", bad)
		}
	}
}

func TestVerifyPrivateDir(t *testing.T) {
	base := t.TempDir()

	okDir := filepath.Join(base, "ok")
	if err := os.Mkdir(okDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPrivateDir(okDir); err != nil {
		t.Fatalf("VerifyPrivateDir(0700) = %v; want nil", err)
	}

	missing := filepath.Join(base, "missing")
	if err := VerifyPrivateDir(missing); !IsMissingErr(err) {
		t.Errorf("VerifyPrivateDir(missing) = %v; want ErrNotExist", err)
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(okDir, link); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPrivateDir(link); err == nil || IsMissingErr(err) {
		t.Errorf("VerifyPrivateDir(symlink) = %v; want non-missing error", err)
	}

	for hint, mode := range map[string]os.FileMode{
		"0750":         0o750,
		"0755":         0o755,
		"0777":         0o777,
		"sticky-01755": os.ModeSticky | 0o755,
	} {
		dir := filepath.Join(base, hint)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := VerifyPrivateDir(dir); err == nil || IsMissingErr(err) {
			t.Errorf("VerifyPrivateDir(%s) = %v; want non-missing error", hint, err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode.Perm() {
			t.Errorf("VerifyPrivateDir(%s) modified dir mode to %04o", hint, info.Mode().Perm())
		}
	}
}

func TestAdoptPrivateDir_acceptsAndTightensLegacyOwnedDirs(t *testing.T) {
	cases := map[string]struct {
		mode          os.FileMode
		trailingSlash bool
	}{
		"already 0700":                  {mode: 0o700},
		"legacy 0755":                   {mode: 0o755},
		"legacy 0750":                   {mode: 0o750},
		"legacy 0755 with trailing dir": {mode: 0o755, trailingSlash: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatal(err)
			}
			arg := dir
			if c.trailingSlash {
				arg += string(filepath.Separator)
			}
			if err := AdoptPrivateDir(arg); err != nil {
				t.Fatalf("AdoptPrivateDir(%q, mode %04o) = %v; want nil", arg, c.mode, err)
			}
			assertDirMode(t, dir, 0o700)
		})
	}
}

func TestAdoptPrivateDir_rejectsUnsafeModesWithoutModifying(t *testing.T) {
	cases := map[string]struct {
		mode os.FileMode
	}{
		"group writable 0775": {mode: 0o775},
		"group writable 0770": {mode: 0o770},
		"world writable 0777": {mode: 0o777},
		"sticky 1755":         {mode: os.ModeSticky | 0o755},
		"sticky world 1777":   {mode: os.ModeSticky | 0o777},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "unsafe")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}

			err = AdoptPrivateDir(dir)
			if err == nil || IsMissingErr(err) {
				t.Fatalf("AdoptPrivateDir(%v) = %v; want non-missing error", c.mode, err)
			}
			after, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != before.Mode() {
				t.Errorf("mode changed from %v to %v on rejected dir", before.Mode(), after.Mode())
			}
		})
	}
}

func TestAdoptPrivateDir_rejectsSymlinkWithoutChmodTarget(t *testing.T) {
	base := t.TempDir()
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

	if err := AdoptPrivateDir(link); err == nil || IsMissingErr(err) {
		t.Fatalf("AdoptPrivateDir(symlink) = %v; want non-missing error", err)
	}
	if err := AdoptPrivateDir(link + string(filepath.Separator)); err == nil || IsMissingErr(err) {
		t.Fatalf("AdoptPrivateDir(symlink/) = %v; want non-missing error", err)
	}
	assertDirMode(t, victim, 0o755)

	danglingTarget := filepath.Join(base, "missing-target")
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(danglingTarget, dangling); err != nil {
		t.Fatal(err)
	}
	if err := AdoptPrivateDir(dangling); err == nil || IsMissingErr(err) {
		t.Fatalf("AdoptPrivateDir(dangling symlink) = %v; want non-missing error", err)
	}
	if Exists(danglingTarget) {
		t.Fatal("AdoptPrivateDir created dangling symlink target")
	}
}

func TestAdoptPrivateDir_rejectsInvalidAndForeignPaths(t *testing.T) {
	base := t.TempDir()

	filePath := filepath.Join(base, "regular")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AdoptPrivateDir(filePath); err == nil || IsMissingErr(err) {
		t.Fatalf("AdoptPrivateDir(regular file) = %v; want non-missing error", err)
	}

	for _, bad := range []string{"", "   ", "/"} {
		if err := AdoptPrivateDir(bad); err == nil || IsMissingErr(err) {
			t.Errorf("AdoptPrivateDir(%q) = %v; want non-missing error", bad, err)
		}
	}

	foreignDir := filepath.Join(base, "foreign")
	if err := os.Mkdir(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := adoptPrivateDir(foreignDir, foreignDir, os.Geteuid()+1); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("adoptPrivateDir(foreign uid) = %v; want ownership error", err)
	}
	assertDirMode(t, foreignDir, 0o755)

	toctouCases := map[string]struct {
		mode os.FileMode
		euid int
	}{
		"group writable 0775": {mode: 0o775, euid: os.Geteuid()},
		"group writable 0770": {mode: 0o770, euid: os.Geteuid()},
		"world writable 0777": {mode: 0o777, euid: os.Geteuid()},
		"sticky 1755":         {mode: os.ModeSticky | 0o755, euid: os.Geteuid()},
		"foreign owner 0755":  {mode: 0o755, euid: os.Geteuid() + 1},
	}
	for hint, c := range toctouCases {
		t.Run("reverify/"+hint, func(t *testing.T) {
			dir := filepath.Join(base, "toctou_"+strings.ReplaceAll(hint, " ", "_"))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, c.mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := tightenLegacyPrivateDir(dir, dir, c.euid); err == nil || IsMissingErr(err) {
				t.Fatalf("tightenLegacyPrivateDir(%s) = %v; want non-missing error", hint, err)
			}
			after, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != before.Mode() {
				t.Errorf("mode changed from %v to %v on TOCTOU-rejected dir", before.Mode(), after.Mode())
			}
		})
	}

	gone := filepath.Join(base, "removed-during-race")
	if err := tightenLegacyPrivateDir(gone, gone, os.Geteuid()); !IsMissingErr(err) {
		t.Errorf("tightenLegacyPrivateDir(missing) = %v; want ErrNotExist", err)
	}
	if Exists(gone) {
		t.Fatal("tightenLegacyPrivateDir created missing directory")
	}
}

func TestAdoptPrivateDir_missingDirPreservesErrNotExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")

	err := AdoptPrivateDir(missing)
	if !IsMissingErr(err) {
		t.Fatalf("AdoptPrivateDir(missing) = %v; want ErrNotExist", err)
	}
	if _, statErr := os.Lstat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("AdoptPrivateDir created missing dir: lstat err = %v", statErr)
	}
}

func TestOpenAppendLog_createsAndAppendsOwnedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "alpha.log")

	f, err := OpenAppendLog(p)
	if err != nil {
		t.Fatalf("OpenAppendLog(fresh): %v", err)
	}
	if _, err := f.WriteString("first\n"); err != nil {
		_ = f.Close()
		t.Fatalf("write first: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}

	info, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("fresh log mode = %04o; want 0600", got)
	}

	f, err = OpenAppendLog(p)
	if err != nil {
		t.Fatalf("OpenAppendLog(existing): %v", err)
	}
	if _, err := f.WriteString("second\n"); err != nil {
		_ = f.Close()
		t.Fatalf("write second: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close second: %v", err)
	}

	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	if string(got) != "first\nsecond\n" {
		t.Errorf("log content = %q; want %q", string(got), "first\nsecond\n")
	}
}

func TestOpenAppendLog_rejectsSymlinks(t *testing.T) {
	t.Run("symlink to regular file", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "victim.txt")
		if err := os.WriteFile(target, []byte("untouched\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "alpha.log")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		f, err := OpenAppendLog(link)
		if err == nil {
			_ = f.Close()
			t.Fatal("OpenAppendLog(symlink) = nil; want error")
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "untouched\n" {
			t.Errorf("symlink target modified: got %q; want %q", string(got), "untouched\n")
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "nonexistent.log")
		link := filepath.Join(base, "alpha.log")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		f, err := OpenAppendLog(link)
		if err == nil {
			_ = f.Close()
			t.Fatal("OpenAppendLog(dangling symlink) = nil; want error")
		}
		if Exists(target) {
			t.Fatal("dangling symlink target was created")
		}
	})
}

func TestOpenAppendLog_rejectsGroupAndOtherPermissions(t *testing.T) {
	cases := map[string]struct {
		mode os.FileMode
	}{
		"world readable 0644": {mode: 0o644},
		"group readable 0640": {mode: 0o640},
		"other readable 0604": {mode: 0o604},
		"group writable 0660": {mode: 0o660},
		"world writable 0666": {mode: 0o666},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "alpha.log")
			if err := os.WriteFile(p, []byte("orig\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, c.mode); err != nil {
				t.Fatal(err)
			}

			f, err := OpenAppendLog(p)
			if err == nil {
				_ = f.Close()
				t.Fatalf("OpenAppendLog(mode %04o) = nil; want error", c.mode)
			}
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != c.mode {
				t.Errorf("mode changed from %04o to %04o on rejected log", c.mode, got)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "orig\n" {
				t.Errorf("file modified on rejected open: got %q", string(data))
			}
		})
	}
}

func TestOpenAppendLog_rejectsNonRegularFiles(t *testing.T) {
	t.Run("fifo without reader", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "alpha.fifo")
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := OpenAppendLog(p)
		if err == nil {
			_ = f.Close()
			t.Fatal("OpenAppendLog(fifo without reader) = nil; want error")
		}
	})

	t.Run("fifo with reader", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "alpha.fifo")
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		f, err := OpenAppendLog(p)
		if err == nil {
			_ = f.Close()
			t.Fatal("OpenAppendLog(fifo with reader) = nil; want error")
		}
		if !strings.Contains(err.Error(), "regular file") {
			t.Errorf("error = %v; want substring %q", err, "regular file")
		}
	})

	t.Run("directory", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "dir")
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		f, err := OpenAppendLog(p)
		if err == nil {
			_ = f.Close()
			t.Fatal("OpenAppendLog(dir) = nil; want error")
		}
	})

	t.Run("empty path", func(t *testing.T) {
		for _, bad := range []string{"", "   "} {
			if f, err := OpenAppendLog(bad); err == nil {
				_ = f.Close()
				t.Errorf("OpenAppendLog(%q) = nil; want error", bad)
			}
		}
	})
}

func TestValidateAppendLogInfo_rejectsForeignOwner(t *testing.T) {
	p := filepath.Join(t.TempDir(), "alpha.log")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	err = validateAppendLogInfo(p, fi, os.Geteuid()+1)
	if err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("validateAppendLogInfo(foreign uid) = %v; want ownership error", err)
	}
}

func TestIsExistErr(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":            {err: nil, want: false},
		"not exist":      {err: os.ErrNotExist, want: false},
		"unrelated":      {err: errors.New("boom"), want: false},
		"direct exist":   {err: os.ErrExist, want: true},
		"wrapped exist":  {err: fmt.Errorf("create: %w", os.ErrExist), want: true},
		"syscall eexist": {err: &os.PathError{Op: "mkdir", Path: "/x", Err: syscall.EEXIST}, want: true},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsExistErr(c.err); got != c.want {
				t.Errorf("IsExistErr(%v) = %v; want %v", c.err, got, c.want)
			}
		})
	}
}

func TestMkdirShared(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "ws")

	if err := MkdirShared(dir); err != nil {
		t.Fatalf("MkdirShared(%s): %v", dir, err)
	}
	assertDirMode(t, dir, 0o755)

	if err := MkdirShared(dir); !IsExistErr(err) {
		t.Errorf("second MkdirShared(%s) = %v; want IsExistErr", dir, err)
	}

	nested := filepath.Join(base, "missing-parent", "child")
	if err := MkdirShared(nested); !IsMissingErr(err) {
		t.Errorf("MkdirShared(missing parent) = %v; want IsMissingErr", err)
	}

	for _, bad := range []string{"", "   "} {
		assertPanicsWithPrefix(t, fmt.Sprintf("MkdirShared(%q)", bad), "zfs: ", func() {
			_ = MkdirShared(bad)
		})
	}
}

func TestProbeLock_missingCreatesNothing(t *testing.T) {
	t.Run("missing state dir", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "does-not-exist")
		pid, locked, err := ProbeLock(stateDir, "alpha")
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeLock(missing dir) = (%d, %v, %v); want (0, false, nil)", pid, locked, err)
		}
		if _, lerr := os.Lstat(stateDir); !IsMissingErr(lerr) {
			t.Fatalf("ProbeLock created missing stateDir: lstat=%v", lerr)
		}
	})

	t.Run("existing dir missing lock file", func(t *testing.T) {
		stateDir := t.TempDir()
		pid, locked, err := ProbeLock(stateDir, "alpha")
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeLock(missing file) = (%d, %v, %v); want (0, false, nil)", pid, locked, err)
		}
		entries, rerr := os.ReadDir(stateDir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("ProbeLock created entries in stateDir: %v", entries)
		}
	})

	t.Run("stateDir is a regular file", func(t *testing.T) {
		notDir := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		pid, locked, err := ProbeLock(notDir, "alpha")
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeLock(ENOTDIR) = (%d, %v, %v); want (0, false, nil)", pid, locked, err)
		}
	})
}

func TestProbeLock_unlockedHeldAndConcurrent(t *testing.T) {
	t.Run("unlocked file with stale pid is not truncated", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "alpha.lock")
		const staleContent = "99999\n"
		if err := os.WriteFile(lockPath, []byte(staleContent), 0o600); err != nil {
			t.Fatal(err)
		}

		pid, locked, err := ProbeLock(dir, "alpha")
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeLock(unlocked) = (%d, %v, %v); want (0, false, nil)", pid, locked, err)
		}
		got, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != staleContent {
			t.Errorf("ProbeLock mutated unlocked lock file: got %q, want %q", string(got), staleContent)
		}
	})

	t.Run("held lock with live pid", func(t *testing.T) {
		dir := t.TempDir()
		unlock, err := TryLock(dir, "alpha")
		if err != nil {
			t.Fatalf("TryLock: %v", err)
		}
		defer unlock()

		lockPath := filepath.Join(dir, "alpha.lock")
		before, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}

		pid, locked, err := ProbeLock(dir, "alpha")
		if err != nil || !locked || pid != os.Getpid() {
			t.Fatalf("ProbeLock(held live) = (%d, %v, %v); want (%d, true, nil)", pid, locked, err, os.Getpid())
		}
		after, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Errorf("ProbeLock modified held lock file: got %q, want %q", string(after), string(before))
		}
	})

	t.Run("held lock with dead pid without truncating", func(t *testing.T) {
		dir := t.TempDir()
		deadPID := reapedChildPID(t)
		lockPath := filepath.Join(dir, "alpha.lock")
		holdRawLockWithPID(t, lockPath, deadPID)
		wantContent := strconv.Itoa(deadPID) + "\n"

		pid, locked, err := ProbeLock(dir, "alpha")
		if err != nil || !locked || pid != 0 {
			t.Fatalf("ProbeLock(held dead) = (%d, %v, %v); want (0, true, nil)", pid, locked, err)
		}
		after, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != wantContent {
			t.Errorf("ProbeLock modified dead-PID lock file: got %q, want %q", string(after), wantContent)
		}
	})

	t.Run("concurrent shared probes do not conflict", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "alpha.lock")
		if err := os.WriteFile(lockPath, []byte("12345\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			t.Fatalf("LOCK_SH: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})

		pid, locked, err := ProbeLock(dir, "alpha")
		if err != nil || locked || pid != 0 {
			t.Fatalf("ProbeLock(concurrent LOCK_SH) = (%d, %v, %v); want (0, false, nil)", pid, locked, err)
		}
	})
}

func TestProbeLock_rejectsInvalidTargets(t *testing.T) {
	t.Run("symlink to regular file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.lock")
		if err := os.WriteFile(target, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "alpha.lock")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !errors.Is(err, syscall.ELOOP) || !strings.Contains(err.Error(), "must not be a symlink") {
			t.Fatalf("ProbeLock(symlink) = (locked=%v, err=%v); want ELOOP symlink error", locked, err)
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "alpha.lock")
		if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
			t.Fatal(err)
		}
		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !errors.Is(err, syscall.ELOOP) || !strings.Contains(err.Error(), "must not be a symlink") {
			t.Fatalf("ProbeLock(dangling symlink) = (locked=%v, err=%v); want ELOOP symlink error", locked, err)
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "alpha.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ProbeLock(dir) = (locked=%v, err=%v); want not-a-regular-file error", locked, err)
		}
	})

	t.Run("FIFO without blocking", func(t *testing.T) {
		dir := t.TempDir()
		fifo := filepath.Join(dir, "alpha.lock")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := ProbeLock(dir, "alpha")
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("ProbeLock(FIFO) = %v; want not-a-regular-file error", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ProbeLock(FIFO) blocked")
		}
	})

	t.Run("unix domain socket", func(t *testing.T) {
		dir := shortTempDir(t)
		sock := filepath.Join(dir, "alpha.lock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ProbeLock(socket) = (locked=%v, err=%v); want not-a-regular-file error", locked, err)
		}
	})

	t.Run("unreadable lock file EACCES", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "alpha.lock")
		if err := os.WriteFile(lockPath, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })

		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("ProbeLock(chmod 000) = (locked=%v, err=%v); want ErrPermission", locked, err)
		}
	})

	t.Run("unsearchable stateDir EACCES", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}
		dir := filepath.Join(t.TempDir(), "sealed")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		_, locked, err := ProbeLock(dir, "alpha")
		if err == nil || locked || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("ProbeLock(sealed dir) = (locked=%v, err=%v); want ErrPermission", locked, err)
		}
	})
}

func TestProbeLock_panicsOnInvalidArgs(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]struct {
		stateDir string
		name     string
	}{
		"empty stateDir":  {stateDir: "", name: "alpha"},
		"empty name":      {stateDir: dir, name: ""},
		"whitespace name": {stateDir: dir, name: "   "},
		"dotdot":          {stateDir: dir, name: ".."},
		"slash":           {stateDir: dir, name: "/"},
		"colons":          {stateDir: dir, name: ":::"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			assertPanicsWithPrefix(t, fmt.Sprintf("ProbeLock(%q, %q)", c.stateDir, c.name), "zfs: ", func() {
				_, _, _ = ProbeLock(c.stateDir, c.name)
			})
		})
	}
}

func TestLookPathIn(t *testing.T) {
	root := t.TempDir()
	cwdDir := filepath.Join(root, "cwd")
	badDir := filepath.Join(root, "bad")
	goodDir := filepath.Join(root, "good")
	laterDir := filepath.Join(root, "later")
	for _, d := range []string{cwdDir, badDir, goodDir, laterDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(cwdDir)

	// Executable in CWD must never be matched via empty PATH segments.
	writeExecFixture(t, filepath.Join(cwdDir, "mytool"), 0o755)

	// badDir has non-executable file, directory, and executable FIFO.
	writeExecFixture(t, filepath.Join(badDir, "mytool"), 0o644)
	if err := os.Mkdir(filepath.Join(badDir, "dirtool"), 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(badDir, "fifotool")
	if err := syscall.Mkfifo(fifo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fifo, 0o755); err != nil {
		t.Fatal(err)
	}

	goodBin := filepath.Join(goodDir, "mytool")
	writeExecFixture(t, goodBin, 0o755)
	goodDirTool := filepath.Join(goodDir, "dirtool")
	writeExecFixture(t, goodDirTool, 0o755)
	goodFifoTool := filepath.Join(goodDir, "fifotool")
	writeExecFixture(t, goodFifoTool, 0o755)

	symTarget := filepath.Join(root, "real-symtool")
	writeExecFixture(t, symTarget, 0o755)
	goodSym := filepath.Join(goodDir, "symtool")
	if err := os.Symlink(symTarget, goodSym); err != nil {
		t.Fatal(err)
	}

	laterBin := filepath.Join(laterDir, "mytool")
	writeExecFixture(t, laterBin, 0o755)

	sep := string(os.PathListSeparator)
	cases := map[string]struct {
		pathEnv string
		name    string
		want    string
		wantOK  bool
	}{
		"empty pathEnv":         {pathEnv: "", name: "mytool"},
		"empty name":            {pathEnv: goodDir, name: ""},
		"dot name":              {pathEnv: goodDir, name: "."},
		"dotdot name":           {pathEnv: goodDir, name: ".."},
		"slash in name":         {pathEnv: goodDir, name: "sub/mytool"},
		"abs name":              {pathEnv: goodDir, name: goodBin},
		"only empty segments":   {pathEnv: sep + sep, name: "mytool"},
		"leading empty skips":   {pathEnv: sep + badDir, name: "mytool"},
		"trailing empty skips":  {pathEnv: badDir + sep, name: "mytool"},
		"middle empty skips":    {pathEnv: badDir + sep + sep + goodDir, name: "mytool", want: goodBin, wantOK: true},
		"skips non-exec":        {pathEnv: badDir + sep + goodDir, name: "mytool", want: goodBin, wantOK: true},
		"skips dir":             {pathEnv: badDir + sep + goodDir, name: "dirtool", want: goodDirTool, wantOK: true},
		"skips executable fifo": {pathEnv: badDir + sep + goodDir, name: "fifotool", want: goodFifoTool, wantOK: true},
		"first match wins":      {pathEnv: goodDir + sep + laterDir, name: "mytool", want: goodBin, wantOK: true},
		"symlink to exec":       {pathEnv: goodDir, name: "symtool", want: goodSym, wantOK: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, ok := LookPathIn(c.pathEnv, c.name)
			if ok != c.wantOK || got != c.want {
				t.Errorf("LookPathIn(%q, %q) = (%q, %v); want (%q, %v)", c.pathEnv, c.name, got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestValidateRegularFileTarget(t *testing.T) {
	base := shortTempDir(t)

	reg := filepath.Join(base, "regular.txt")
	if err := os.WriteFile(reg, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(base, "sym.txt")
	if err := os.Symlink(reg, sym); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling.txt")
	if err := os.Symlink(filepath.Join(base, "absent"), dangling); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(base, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	cases := map[string]struct {
		path           string
		wantErr        bool
		wantPathEscape bool
		wantSubstr     string
	}{
		"missing":          {path: filepath.Join(base, "new.txt")},
		"regular file":     {path: reg},
		"symlink":          {path: sym, wantErr: true, wantPathEscape: true, wantSubstr: "must not be a symlink"},
		"dangling symlink": {path: dangling, wantErr: true, wantPathEscape: true, wantSubstr: "must not be a symlink"},
		"directory":        {path: dir, wantErr: true, wantSubstr: "not a regular file"},
		"fifo":             {path: fifo, wantErr: true, wantSubstr: "not a regular file"},
		"unix socket":      {path: sock, wantErr: true, wantSubstr: "not a regular file"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := ValidateRegularFileTarget(c.path)
			if !c.wantErr {
				if err != nil {
					t.Fatalf("ValidateRegularFileTarget(%s) = %v; want nil", c.path, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateRegularFileTarget(%s) = nil; want error", c.path)
			}
			if gotEscape := errors.Is(err, ErrPathEscape); gotEscape != c.wantPathEscape {
				t.Errorf("errors.Is(%v, ErrPathEscape) = %v; want %v", err, gotEscape, c.wantPathEscape)
			}
			if c.wantSubstr != "" && !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("error %q missing %q", err.Error(), c.wantSubstr)
			}
		})
	}

	t.Run("unsearchable parent EACCES", func(t *testing.T) {
		if os.Geteuid() == 0 {
			if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
				t.Fatal("cannot verify EACCES behavior as root (ZORDON_REQUIRE_NONROOT=1)")
			}
			return
		}
		sealed := filepath.Join(base, "sealed")
		if err := os.Mkdir(sealed, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sealed, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) })

		err := ValidateRegularFileTarget(filepath.Join(sealed, "f.txt"))
		if err == nil || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("ValidateRegularFileTarget(sealed) = %v; want ErrPermission", err)
		}
	})

	for _, bad := range []string{"", "   "} {
		assertPanicsWithPrefix(t, fmt.Sprintf("ValidateRegularFileTarget(%q)", bad), "zfs: ", func() {
			_ = ValidateRegularFileTarget(bad)
		})
	}
}

func assertDirMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", path)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o; want %04o", path, got, want)
	}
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

func shortTempDir(t *testing.T) string {
	t.Helper()
	// Unix socket sun_path is capped at 104 bytes on Darwin.
	dir, err := os.MkdirTemp("/tmp", "zfs-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func writeExecFixture(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod(%s): %v", path, err)
	}
}
