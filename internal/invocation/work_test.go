package invocation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestFindWorkFile(t *testing.T) {
	root := realTempDir(t)
	deep := filepath.Join(root, "a", "b", "c")
	if err := zfs.EnsureDir(deep); err != nil {
		t.Fatal(err)
	}
	if got, err := FindWorkFile(deep); err != nil || got != "" {
		t.Fatalf("no file: got %q, %v", got, err)
	}
	work := filepath.Join(root, "a", WorkFileName)
	writeFile(t, work)
	if got, err := FindWorkFile(deep); err != nil || got != work {
		t.Fatalf("got %q, %v; want %q", got, err, work)
	}
}

func TestFindWorkFile_moreThanOneIsAnError(t *testing.T) {
	root := realTempDir(t)
	deep := filepath.Join(root, "a", "b")
	if err := zfs.EnsureDir(deep); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, WorkFileName))
	writeFile(t, filepath.Join(root, "a", WorkFileName))
	_, err := FindWorkFile(deep)
	if err == nil || !strings.Contains(err.Error(), "found 2 zordon.work files above") || !strings.Contains(err.Error(), "keep exactly one") {
		t.Fatalf("got %v", err)
	}
}

func TestFindWorkFile_followsThePhysicalPath(t *testing.T) {
	root := realTempDir(t)
	real := filepath.Join(root, "real", "project")
	if err := zfs.EnsureDir(real); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "real", WorkFileName))
	link := filepath.Join(root, "link")
	if err := zfs.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := FindWorkFile(link)
	if err != nil || got != filepath.Join(root, "real", WorkFileName) {
		t.Fatalf("got %q, %v; the file above the symlink target applies", got, err)
	}
}

func TestFindWorkFile_stopsAtWorldWritableDir(t *testing.T) {
	outer := realTempDir(t)
	ww := filepath.Join(outer, "shared-tmp")
	sub := filepath.Join(ww, "sub")
	proj := filepath.Join(sub, "proj")
	if err := zfs.EnsureDir(proj); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ww, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ww, 0o700) })

	// zordon.work inside the world-writable dir and above it must be ignored.
	writeFile(t, filepath.Join(ww, WorkFileName))
	writeFile(t, filepath.Join(outer, WorkFileName))

	if got, err := FindWorkFile(proj); err != nil || got != "" {
		t.Fatalf("FindWorkFile(below world-writable) = (%q, %v); want (\"\", nil)", got, err)
	}
	if got, err := FindWorkFile(ww); err != nil || got != "" {
		t.Fatalf("FindWorkFile(world-writable) = (%q, %v); want (\"\", nil)", got, err)
	}

	// A trusted work file inside the non-world-writable child still applies
	// without colliding with the ignored files in or above ww.
	subWork := filepath.Join(sub, WorkFileName)
	writeFile(t, subWork)
	if got, err := FindWorkFile(proj); err != nil || got != subWork {
		t.Fatalf("FindWorkFile(proj with sub work) = (%q, %v); want (%q, nil)", got, err, subWork)
	}
}

func TestFindWorkFile_stopsAtHome(t *testing.T) {
	outer := realTempDir(t)
	home := filepath.Join(outer, "home")
	proj := filepath.Join(home, "work", "proj")
	if err := zfs.EnsureDir(proj); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	// A zordon.work above $HOME must never be adopted.
	writeFile(t, filepath.Join(outer, WorkFileName))
	if got, err := FindWorkFile(proj); err != nil || got != "" {
		t.Fatalf("FindWorkFile(under HOME with work above HOME) = (%q, %v); want (\"\", nil)", got, err)
	}

	// A zordon.work inside $HOME applies and does not conflict with the one above $HOME.
	homeWork := filepath.Join(home, WorkFileName)
	writeFile(t, homeWork)
	if got, err := FindWorkFile(proj); err != nil || got != homeWork {
		t.Fatalf("FindWorkFile(under HOME with work in HOME) = (%q, %v); want (%q, nil)", got, err, homeWork)
	}
}

func TestFindWorkFile_rejectsWorldWritableFile(t *testing.T) {
	root := realTempDir(t)
	proj := filepath.Join(root, "proj")
	if err := zfs.EnsureDir(proj); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(proj, WorkFileName)
	writeFile(t, work)
	if err := os.Chmod(work, 0o666); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(work, 0o600) })

	if got, err := FindWorkFile(proj); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("FindWorkFile(0666 work file) = (%q, %v); want world-writable error", got, err)
	}
}

func TestFindWorkFile_rejectsSymlinkIntoWorldWritableDir(t *testing.T) {
	root := realTempDir(t)
	proj := filepath.Join(root, "proj")
	wwDir := filepath.Join(root, "ww-dir")
	if err := zfs.EnsureDir(proj); err != nil {
		t.Fatal(err)
	}
	if err := zfs.EnsureDir(wwDir); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(wwDir, "evil.work")
	writeFile(t, target)
	if err := os.Chmod(wwDir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(wwDir, 0o700) })

	link := filepath.Join(proj, WorkFileName)
	if err := zfs.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if got, err := FindWorkFile(proj); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("FindWorkFile(symlink into 0777 dir) = (%q, %v); want world-writable error", got, err)
	}

	// Tightening the target directory makes the owned symlink acceptable.
	if err := os.Chmod(wwDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := FindWorkFile(proj); err != nil || got != link {
		t.Fatalf("FindWorkFile(symlink into 0700 dir) = (%q, %v); want (%q, nil)", got, err, link)
	}
}

func TestFindWorkFile_ignoresDirectoryNamedWorkFile(t *testing.T) {
	root := realTempDir(t)
	parent := filepath.Join(root, "parent")
	child := filepath.Join(parent, "child")
	if err := zfs.EnsureDir(filepath.Join(child, WorkFileName)); err != nil {
		t.Fatal(err)
	}
	parentWork := filepath.Join(parent, WorkFileName)
	writeFile(t, parentWork)

	got, err := FindWorkFile(child)
	if err != nil || got != parentWork {
		t.Fatalf("FindWorkFile(child with dir zordon.work) = (%q, %v), want (%q, nil)", got, err, parentWork)
	}
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := zfs.AtomicWrite(path, []byte("")); err != nil {
		t.Fatal(err)
	}
}
