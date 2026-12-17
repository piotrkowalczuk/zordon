package zlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceKeychain_ProbeAlphaLock_noSideEffectsOnMissingDir(t *testing.T) {
	kc := NewGlobalKeychain(t.TempDir())
	missingDir := filepath.Join(t.TempDir(), "workspaces", "missing")
	lockPath := filepath.Join(missingDir, AlphaLockName)

	pid, locked, err := kc.ForWorkspace(missingDir).ProbeAlphaLock()
	if err != nil || locked || pid != 0 {
		t.Fatalf("ProbeAlphaLock() = (%d, %v, %v) for missing dir %q; want (0, false, nil)", pid, locked, err, missingDir)
	}
	if _, err := os.Lstat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ProbeAlphaLock() created missing dir %q (lstat err = %v)", missingDir, err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ProbeAlphaLock() created lock file %q (lstat err = %v)", lockPath, err)
	}
}
