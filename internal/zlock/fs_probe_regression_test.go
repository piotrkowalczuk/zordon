package zlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceKeychain_IsAlphaLockedBy_noSideEffectsOnMissingDir(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	missingDir := filepath.Join(t.TempDir(), "workspaces", "missing")
	lockPath := filepath.Join(missingDir, "alpha.lock")

	if kc.ForWorkspace(missingDir).IsAlphaLockedBy(0) {
		t.Fatalf("IsAlphaLockedBy(0) = true for missing dir %q; want false", missingDir)
	}
	if _, err := os.Lstat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("IsAlphaLockedBy(0) created missing dir %q (lstat err = %v)", missingDir, err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("IsAlphaLockedBy(0) created lock file %q (lstat err = %v)", lockPath, err)
	}
}
