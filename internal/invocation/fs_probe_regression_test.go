package invocation

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestFindWorkFile_rejectsFIFOAndFailsClosedOnAccessErrors(t *testing.T) {
	t.Run("fifo", func(t *testing.T) {
		root := realTempDir(t)
		t.Setenv("HOME", root)
		proj := filepath.Join(root, "proj")
		if err := zfs.EnsureDir(proj); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(proj, WorkFileName)
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("Mkfifo(%s): %v", fifo, err)
		}

		if got, err := FindWorkFile(proj); err == nil {
			t.Errorf("FindWorkFile(%q) = (%q, nil) for FIFO %s; want error", proj, got, fifo)
		}
	})

	t.Run("symlink loop", func(t *testing.T) {
		root := realTempDir(t)
		t.Setenv("HOME", root)
		parent := filepath.Join(root, "parent")
		child := filepath.Join(parent, "child")
		if err := zfs.EnsureDir(child); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(parent, WorkFileName))

		loop := filepath.Join(child, WorkFileName)
		if err := os.Symlink(loop, loop); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", loop, loop, err)
		}

		if got, err := FindWorkFile(child); err == nil {
			t.Errorf("FindWorkFile(%q) = (%q, nil) with child ELOOP; want error instead of falling back to parent", child, got)
		}
	})

	t.Run("unreadable child dir", func(t *testing.T) {
		if !requireNonRoot(t) {
			return
		}
		root := realTempDir(t)
		t.Setenv("HOME", root)
		parent := filepath.Join(root, "parent")
		child := filepath.Join(parent, "child")
		if err := zfs.EnsureDir(child); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(parent, WorkFileName))

		if err := os.Chmod(child, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(child, 0o700) })

		if got, err := FindWorkFile(child); err == nil {
			t.Errorf("FindWorkFile(%q) = (%q, nil) with 000 child dir; want error instead of falling back to parent", child, got)
		}
	})

	t.Run("symlink into unreadable dir", func(t *testing.T) {
		if !requireNonRoot(t) {
			return
		}
		root := realTempDir(t)
		t.Setenv("HOME", root)
		parent := filepath.Join(root, "parent")
		child := filepath.Join(parent, "child")
		secret := filepath.Join(child, "secret")
		if err := zfs.EnsureDir(secret); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(parent, WorkFileName))
		target := filepath.Join(secret, "work")
		writeFile(t, target)
		if err := os.Symlink(target, filepath.Join(child, WorkFileName)); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(secret, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secret, 0o700) })

		if got, err := FindWorkFile(child); err == nil {
			t.Errorf("FindWorkFile(%q) = (%q, nil) with symlink into 000 dir; want error instead of falling back to parent", child, got)
		}
	})
}

func TestWorkspace_regularFileRejectedNotDeleted(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)
	if err := zfs.EnsureDir(proj.WorkspacesDir()); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(proj.WorkspacesDir(), "foo")
	wantContent := []byte("important user data\n")
	if err := os.WriteFile(filePath, wantContent, 0o600); err != nil {
		t.Fatal(err)
	}

	ws := proj.Workspace(mustParseWorkspaceName(t, "foo"))
	if ws.Exists() {
		t.Errorf("Workspace(%q).Exists() = true for regular file %s; want false", "foo", filePath)
	}
	if err := ws.Remove(); err == nil {
		t.Errorf("Workspace(%q).Remove() = nil for regular file %s; want error", "foo", filePath)
	}
	got, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("regular file %s was removed or unreadable after Workspace.Remove(): %v", filePath, err)
	}
	if string(got) != string(wantContent) {
		t.Errorf("regular file %s content = %q; want %q", filePath, got, wantContent)
	}
}

func TestWorkspace_internalDanglingSymlinkCreateAndRemove(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)
	if err := zfs.EnsureDir(proj.WorkspacesDir()); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(proj.WorkspacesDir(), "foo")
	if err := os.Symlink("nonexistent_sibling", linkPath); err != nil {
		t.Fatal(err)
	}

	ws := proj.Workspace(mustParseWorkspaceName(t, "foo"))
	if err := ws.Create(); !errors.Is(err, ErrWorkspaceExists) {
		t.Errorf("Workspace(%q).Create() on internal dangling symlink = %v; want ErrWorkspaceExists", "foo", err)
	}
	if err := ws.Remove(); err != nil {
		t.Errorf("Workspace(%q).Remove() on internal dangling symlink = %v; want nil", "foo", err)
	}
	if _, err := os.Lstat(linkPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dangling symlink %s still exists after Remove() (lstat err = %v)", linkPath, err)
	}
}

func requireNonRoot(t *testing.T) bool {
	t.Helper()
	if os.Geteuid() == 0 {
		if os.Getenv("ZORDON_REQUIRE_NONROOT") == "1" {
			t.Fatal("expected non-root")
		}
		return false
	}
	return true
}
