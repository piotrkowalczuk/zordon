package zfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsExecutableFile_rejectsExecutableFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "tool-fifo")
	if err := syscall.Mkfifo(fifo, 0o755); err != nil {
		t.Fatalf("Mkfifo(%s): %v", fifo, err)
	}
	if err := os.Chmod(fifo, 0o755); err != nil {
		t.Fatalf("Chmod(%s): %v", fifo, err)
	}
	link := filepath.Join(dir, "tool-fifo-link")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatalf("Symlink(%s -> %s): %v", link, fifo, err)
	}

	if IsExecutableFile(fifo) {
		t.Errorf("IsExecutableFile(%q) = true for 0755 FIFO; want false", fifo)
	}
	if IsExecutableFile(link) {
		t.Errorf("IsExecutableFile(%q) = true for symlink to 0755 FIFO; want false", link)
	}
}
