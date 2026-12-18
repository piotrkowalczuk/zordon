package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestPrimary_clearStaleCheckout_removesDanglingSymlink(t *testing.T) {
	p := mustDirPrimary(t, t.TempDir(), "")
	dest := filepath.Join(t.TempDir(), "checkout")
	danglingTarget := filepath.Join(t.TempDir(), "nonexistent-target")
	if err := os.Symlink(danglingTarget, dest); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := zfs.Lstat(dest); err != nil {
		t.Fatalf("precondition Lstat(%s): %v", dest, err)
	}

	noopRunner := func(context.Context, *exec.Cmd) error { return nil }
	if err := p.clearStaleCheckout(t.Context(), dest, noopRunner); err != nil {
		t.Fatalf("clearStaleCheckout: %v", err)
	}
	if fi, err := zfs.Lstat(dest); !zfs.IsMissingErr(err) {
		t.Fatalf("dangling symlink %s survived clearStaleCheckout (Lstat info=%v, err=%v); want missing", dest, fi, err)
	}
}

func TestPrimary_inspectDest_regularFileClassifiedForeign(t *testing.T) {
	p := mustDirPrimary(t, t.TempDir(), "")
	dest := filepath.Join(t.TempDir(), "checkout")
	if err := os.WriteFile(dest, []byte("plain file blocking checkout\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	state, reason := p.inspectDest(t.Context(), dest, "zordon/ws/app")
	if state != destForeign {
		t.Fatalf("inspectDest(%s) = (state=%v, reason=%q); want destForeign (%v)", dest, state, reason, destForeign)
	}
	if reason == "" {
		t.Error("inspectDest returned destForeign with empty reason")
	}
}
