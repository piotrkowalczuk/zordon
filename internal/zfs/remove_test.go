package zfs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestSafeRemoveFile(t *testing.T) {
	t.Run("removes matching regular file", func(t *testing.T) {
		root := t.TempDir()
		content := []byte("managed content\n")
		target := mustBuildConfined(t, root, "a/file.md")
		writeTestFile(t, target.String(), content, 0o600)

		removed, modified, err := SafeRemoveFile(target, sha256Hex(content))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if !removed || modified {
			t.Fatalf("got removed=%v modified=%v, want true/false", removed, modified)
		}
		if Exists(target.String()) {
			t.Error("file still exists after SafeRemoveFile")
		}
	})

	t.Run("keeps user-modified file", func(t *testing.T) {
		root := t.TempDir()
		orig := []byte("managed content\n")
		target := mustBuildConfined(t, root, "file.md")
		writeTestFile(t, target.String(), []byte("user edited\n"), 0o600)

		removed, modified, err := SafeRemoveFile(target, sha256Hex(orig))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if !Exists(target.String()) {
			t.Error("modified file was deleted")
		}
	})

	t.Run("refuses symlink even if target hash matches", func(t *testing.T) {
		root := t.TempDir()
		content := []byte("same content\n")
		realFile := filepath.Join(root, "real.md")
		writeTestFile(t, realFile, content, 0o600)
		linkPath := filepath.Join(root, "link.md")
		if err := os.Symlink(realFile, linkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		target := mustBuildConfined(t, root, "link.md")

		removed, modified, err := SafeRemoveFile(target, sha256Hex(content))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if _, err := os.Lstat(linkPath); err != nil {
			t.Errorf("symlink was removed: %v", err)
		}
		if !Exists(realFile) {
			t.Error("symlink target was removed")
		}
	})

	t.Run("refuses directory", func(t *testing.T) {
		root := t.TempDir()
		dirPath := filepath.Join(root, "dir")
		if err := EnsureDir(dirPath); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}
		target := mustBuildConfined(t, root, "dir")

		removed, modified, err := SafeRemoveFile(target, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if !Exists(dirPath) {
			t.Error("directory was deleted")
		}
	})

	t.Run("missing file is clean no-op", func(t *testing.T) {
		root := t.TempDir()
		target := mustBuildConfined(t, root, "absent.md")

		removed, modified, err := SafeRemoveFile(target, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || modified {
			t.Fatalf("got removed=%v modified=%v, want false/false", removed, modified)
		}
	})

	t.Run("refuses dangling symlink", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(root, "dangling.md")
		if err := os.Symlink(filepath.Join(root, "does-not-exist.md"), link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		target := mustBuildConfined(t, root, "dangling.md")
		removed, modified, err := SafeRemoveFile(target, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if _, lerr := os.Lstat(link); lerr != nil {
			t.Errorf("dangling symlink was removed: %v", lerr)
		}
	})

	t.Run("refuses FIFO without blocking", func(t *testing.T) {
		root := t.TempDir()
		fifo := filepath.Join(root, "pipe")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		target := mustBuildConfined(t, root, "pipe")
		removed, modified, err := SafeRemoveFile(target, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if !Exists(fifo) {
			t.Error("FIFO was deleted")
		}
	})

	t.Run("refuses unix domain socket", func(t *testing.T) {
		root := shortTempDir(t)
		sock := filepath.Join(root, "a.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		target := mustBuildConfined(t, root, "a.sock")

		removed, modified, err := SafeRemoveFile(target, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFile: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if _, lerr := os.Lstat(sock); lerr != nil {
			t.Errorf("socket was removed: %v", lerr)
		}
	})
}

func TestOpenRegularNoFollow_rejectsNonRegularWithoutBlocking(t *testing.T) {
	root := shortTempDir(t)

	t.Run("writerless FIFO does not block", func(t *testing.T) {
		fifo := filepath.Join(root, "pipe")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			f, _, err := openRegularNoFollow(fifo)
			if f != nil {
				_ = f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, errNonRegularTarget) {
				t.Fatalf("openRegularNoFollow(FIFO) = %v; want errNonRegularTarget", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("openRegularNoFollow(FIFO) blocked without O_NONBLOCK")
		}
	})

	t.Run("symlink returns ELOOP", func(t *testing.T) {
		realFile := filepath.Join(root, "real.txt")
		writeTestFile(t, realFile, []byte("hi"), 0o600)
		link := filepath.Join(root, "link.txt")
		if err := os.Symlink(realFile, link); err != nil {
			t.Fatal(err)
		}
		f, _, err := openRegularNoFollow(link)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("openRegularNoFollow(symlink) = %v; want ELOOP", err)
		}
	})

	t.Run("unix socket returns ENXIO or EOPNOTSUPP", func(t *testing.T) {
		sock := filepath.Join(root, "s.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		f, _, err := openRegularNoFollow(sock)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, syscall.ENXIO) && !errors.Is(err, syscall.EOPNOTSUPP) {
			t.Fatalf("openRegularNoFollow(socket) = %v; want ENXIO or EOPNOTSUPP", err)
		}
	})

	t.Run("directory returns errNonRegularTarget", func(t *testing.T) {
		dir := filepath.Join(root, "subdir")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		f, _, err := openRegularNoFollow(dir)
		if f != nil {
			_ = f.Close()
		}
		if !errors.Is(err, errNonRegularTarget) {
			t.Fatalf("openRegularNoFollow(dir) = %v; want errNonRegularTarget", err)
		}
	})

	t.Run("regular file succeeds", func(t *testing.T) {
		reg := filepath.Join(root, "ok.txt")
		writeTestFile(t, reg, []byte("ok"), 0o600)
		f, fi, err := openRegularNoFollow(reg)
		if err != nil {
			t.Fatalf("openRegularNoFollow(regular): %v", err)
		}
		_ = f.Close()
		if !fi.Mode().IsRegular() {
			t.Fatalf("fi.Mode() = %v; want regular file", fi.Mode())
		}
	})
}

func TestSafeRemoveFileIfSame(t *testing.T) {
	t.Run("removes matching regular file with same inode", func(t *testing.T) {
		root := t.TempDir()
		content := []byte("alpha-managed\n")
		target := mustBuildConfined(t, root, "a.env")
		writeTestFile(t, target.String(), content, 0o600)
		expectedInfo, err := Lstat(target.String())
		if err != nil {
			t.Fatal(err)
		}

		removed, modified, err := SafeRemoveFileIfSame(target, expectedInfo, sha256Hex(content))
		if err != nil {
			t.Fatalf("SafeRemoveFileIfSame: %v", err)
		}
		if !removed || modified {
			t.Fatalf("got removed=%v modified=%v, want true/false", removed, modified)
		}
		if Exists(target.String()) {
			t.Error("file still exists after SafeRemoveFileIfSame")
		}
	})

	t.Run("refuses replacement with same bytes on different inode", func(t *testing.T) {
		root := t.TempDir()
		content := []byte("identical bytes\n")
		target := mustBuildConfined(t, root, "a.env")
		writeTestFile(t, target.String(), content, 0o600)
		expectedInfo, err := Lstat(target.String())
		if err != nil {
			t.Fatal(err)
		}
		// Atomically replace with identical content on a new inode.
		if err := AtomicWrite(target.String(), content); err != nil {
			t.Fatalf("AtomicWrite: %v", err)
		}

		removed, modified, err := SafeRemoveFileIfSame(target, expectedInfo, sha256Hex(content))
		if err != nil {
			t.Fatalf("SafeRemoveFileIfSame: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if !Exists(target.String()) {
			t.Error("replaced file with different inode was deleted")
		}
	})

	t.Run("refuses in-place modified content on same inode", func(t *testing.T) {
		root := t.TempDir()
		orig := []byte("v1\n")
		target := mustBuildConfined(t, root, "a.env")
		writeTestFile(t, target.String(), orig, 0o600)
		expectedInfo, err := Lstat(target.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target.String(), []byte("v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		removed, modified, err := SafeRemoveFileIfSame(target, expectedInfo, sha256Hex(orig))
		if err != nil {
			t.Fatalf("SafeRemoveFileIfSame: %v", err)
		}
		if removed || !modified {
			t.Fatalf("got removed=%v modified=%v, want false/true", removed, modified)
		}
		if !Exists(target.String()) {
			t.Error("modified file was deleted")
		}
	})

	t.Run("missing file is clean no-op", func(t *testing.T) {
		root := t.TempDir()
		seed := filepath.Join(root, "seed.env")
		writeTestFile(t, seed, []byte("x"), 0o600)
		expectedInfo, err := Lstat(seed)
		if err != nil {
			t.Fatal(err)
		}
		target := mustBuildConfined(t, root, "missing.env")

		removed, modified, err := SafeRemoveFileIfSame(target, expectedInfo, sha256Hex([]byte("x")))
		if err != nil {
			t.Fatalf("SafeRemoveFileIfSame: %v", err)
		}
		if removed || modified {
			t.Fatalf("got removed=%v modified=%v, want false/false", removed, modified)
		}
	})

	t.Run("refuses symlink FIFO and socket", func(t *testing.T) {
		root := shortTempDir(t)
		content := []byte("x")
		seed := filepath.Join(root, "seed")
		writeTestFile(t, seed, content, 0o600)
		expectedInfo, err := Lstat(seed)
		if err != nil {
			t.Fatal(err)
		}

		link := filepath.Join(root, "link")
		if err := os.Symlink(seed, link); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(root, "pipe")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(root, "a.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		for _, rel := range []string{"link", "pipe", "a.sock"} {
			target := mustBuildConfined(t, root, rel)
			removed, modified, err := SafeRemoveFileIfSame(target, expectedInfo, sha256Hex(content))
			if err != nil {
				t.Fatalf("SafeRemoveFileIfSame(%s): %v", rel, err)
			}
			if removed || !modified {
				t.Errorf("SafeRemoveFileIfSame(%s) = (%v, %v); want false/true", rel, removed, modified)
			}
			if _, lerr := os.Lstat(target.String()); lerr != nil {
				t.Errorf("%s was removed: %v", rel, lerr)
			}
		}
	})

	t.Run("panics on invalid arguments", func(t *testing.T) {
		root := t.TempDir()
		target := mustBuildConfined(t, root, "a.env")
		writeTestFile(t, target.String(), []byte("x"), 0o600)
		info, err := Lstat(target.String())
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256Hex([]byte("x"))

		assertPanicsWithPrefix(t, "zero Path", "zfs: ", func() {
			_, _, _ = SafeRemoveFileIfSame(Path{}, info, sum)
		})
		assertPanicsWithPrefix(t, "nil expectedInfo", "zfs: ", func() {
			_, _, _ = SafeRemoveFileIfSame(target, nil, sum)
		})
		assertPanicsWithPrefix(t, "empty sha", "zfs: ", func() {
			_, _, _ = SafeRemoveFileIfSame(target, info, "  ")
		})
	})
}

func TestEnsureDirTrack(t *testing.T) {
	t.Run("tracks only newly created dirs beneath existing user dir", func(t *testing.T) {
		base := t.TempDir()
		userEmpty := filepath.Join(base, "docs", "empty_user_dir")
		if err := EnsureDir(userEmpty); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}

		targetDir := filepath.Join(userEmpty, "sub", "deep")
		created, err := EnsureDirTrack(base, targetDir)
		if err != nil {
			t.Fatalf("EnsureDirTrack: %v", err)
		}
		wantCreated := []string{"docs/empty_user_dir/sub", "docs/empty_user_dir/sub/deep"}
		if !slices.Equal(created, wantCreated) {
			t.Fatalf("created = %v, want %v", created, wantCreated)
		}

		again, err := EnsureDirTrack(base, targetDir)
		if err != nil {
			t.Fatalf("second EnsureDirTrack: %v", err)
		}
		if len(again) != 0 {
			t.Errorf("second EnsureDirTrack = %v, want empty", again)
		}
	})

	t.Run("rejects targetDir outside baseDir", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(t.TempDir(), "sub")
		if _, err := EnsureDirTrack(base, outside); err == nil || !errors.Is(err, ErrPathEscape) {
			t.Fatalf("EnsureDirTrack error = %v, want ErrPathEscape", err)
		}
	})
}

func TestPruneOwnedEmptyParents(t *testing.T) {
	t.Run("never prunes pre-existing user empty dir", func(t *testing.T) {
		base := t.TempDir()
		userEmpty := filepath.Join(base, "docs", "empty_user_dir")
		if err := EnsureDir(userEmpty); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}

		targetDir := filepath.Join(userEmpty, "sub", "deep")
		created, err := EnsureDirTrack(base, targetDir)
		if err != nil {
			t.Fatalf("EnsureDirTrack: %v", err)
		}
		wantCreated := []string{"docs/empty_user_dir/sub", "docs/empty_user_dir/sub/deep"}

		owned := map[string]bool{}
		for _, d := range created {
			owned[d] = true
		}
		pruned, err := PruneOwnedEmptyParents(base, targetDir, owned)
		if err != nil {
			t.Fatalf("PruneOwnedEmptyParents: %v", err)
		}
		slices.Sort(pruned)
		if !slices.Equal(pruned, wantCreated) {
			t.Errorf("pruned = %v, want %v", pruned, wantCreated)
		}
		if Exists(filepath.Join(userEmpty, "sub")) {
			t.Error("owned empty dir sub was not pruned")
		}
		if !Exists(userEmpty) {
			t.Error("pre-existing empty user directory was wrongly pruned")
		}
	})

	t.Run("stops at non-empty owned parent", func(t *testing.T) {
		base := t.TempDir()
		deep := filepath.Join(base, "a", "b", "c")
		created, err := EnsureDirTrack(base, deep)
		if err != nil {
			t.Fatalf("EnsureDirTrack: %v", err)
		}
		writeTestFile(t, filepath.Join(base, "a", "keep.txt"), []byte("stay"), 0o600)

		owned := map[string]bool{}
		for _, d := range created {
			owned[d] = true
		}
		if _, err := PruneOwnedEmptyParents(base, deep, owned); err != nil {
			t.Fatalf("PruneOwnedEmptyParents: %v", err)
		}
		if Exists(filepath.Join(base, "a", "b")) {
			t.Error("owned empty dir b was not pruned")
		}
		if !Exists(filepath.Join(base, "a", "keep.txt")) {
			t.Error("non-empty sibling file was lost")
		}
	})

	t.Run("rejects startDir outside baseDir", func(t *testing.T) {
		base := t.TempDir()
		outside := filepath.Join(t.TempDir(), "empty")
		if err := EnsureDir(outside); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}
		_, err := PruneOwnedEmptyParents(base, outside, map[string]bool{"empty": true})
		if err == nil || !errors.Is(err, ErrPathEscape) {
			t.Fatalf("PruneOwnedEmptyParents error = %v, want ErrPathEscape", err)
		}
		if !Exists(outside) {
			t.Error("directory outside base was removed")
		}
	})

	t.Run("accepts symlink-resolved startDir under macOS temp base", func(t *testing.T) {
		base := t.TempDir()
		deep := filepath.Join(base, "x", "y")
		created, err := EnsureDirTrack(base, deep)
		if err != nil {
			t.Fatalf("EnsureDirTrack: %v", err)
		}
		realDeep, err := EvalExisting(deep)
		if err != nil {
			t.Fatalf("EvalExisting: %v", err)
		}
		owned := map[string]bool{}
		for _, d := range created {
			owned[d] = true
		}
		if _, err := PruneOwnedEmptyParents(base, realDeep, owned); err != nil {
			t.Fatalf("PruneOwnedEmptyParents: %v", err)
		}
		if !Exists(base) {
			t.Fatal("base directory was removed")
		}
		if Exists(filepath.Join(base, "x")) {
			t.Error("owned empty dir x was not pruned")
		}
	})

	t.Run("refuses symlink ancestor without pruning target dir", func(t *testing.T) {
		base := t.TempDir()
		userDir := filepath.Join(base, "user-real", "sub")
		if err := EnsureDir(userDir); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}
		link := filepath.Join(base, "alias")
		if err := os.Symlink(filepath.Join(base, "user-real"), link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		pruned, err := PruneOwnedEmptyParents(base, filepath.Join(link, "sub"), map[string]bool{
			"alias":     true,
			"alias/sub": true,
		})
		if err != nil {
			t.Fatalf("PruneOwnedEmptyParents: %v", err)
		}
		if len(pruned) != 0 {
			t.Errorf("pruned = %v, want empty when ancestor is symlink", pruned)
		}
		if !Exists(userDir) {
			t.Error("directory behind symlink ancestor was pruned")
		}
	})

	t.Run("refuses leaf symlink", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := EnsureDir(realDir); err != nil {
			t.Fatalf("EnsureDir: %v", err)
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		pruned, err := PruneOwnedEmptyParents(base, link, map[string]bool{"link": true})
		if err != nil {
			t.Fatalf("PruneOwnedEmptyParents: %v", err)
		}
		if len(pruned) != 0 {
			t.Errorf("pruned = %v, want empty for leaf symlink", pruned)
		}
		if _, lerr := os.Lstat(link); lerr != nil {
			t.Errorf("leaf symlink was removed: %v", lerr)
		}
	})
}

func writeTestFile(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func mustBuildConfined(t *testing.T, root, rel string) Path {
	t.Helper()
	p, err := NewPathBuilder(root, ConfinedRelative()).Build(rel)
	if err != nil {
		t.Fatalf("Build(%q): %v", rel, err)
	}
	return p
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
