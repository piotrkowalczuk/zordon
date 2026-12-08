package invocation

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// WorkFileName is the local, uncommitted file that points zordon at the
// checkouts a developer is changing.
const WorkFileName = "zordon.work"

// FindWorkFile returns the zordon.work that applies to cwd, or "" when there
// is none. It walks the physical path, symlinks resolved, stopping at $HOME
// (when cwd lies beneath it) and before any world-writable directory (such as
// /tmp). A zordon.work owned by another user, world-writable, or symlinked into
// a world-writable directory is refused. More than one file on the way is an
// error: which one wins is never something to guess.
func FindWorkFile(cwd string) (string, error) {
	dir, err := zfs.EvalExisting(cwd)
	if err != nil {
		return "", err
	}
	ceiling := ""
	if home, err := zfs.UserHomeDir(); err == nil && home != "" {
		if realHome, err := zfs.EvalExisting(home); err == nil && zfs.Within(realHome, dir) {
			ceiling = realHome
		}
	}
	var found []string
	for {
		worldWritable, err := zfs.IsWorldWritableDir(dir)
		if err != nil {
			if !zfs.IsMissingErr(err) {
				return "", err
			}
		} else {
			if worldWritable {
				break
			}
			cand := filepath.Join(dir, WorkFileName)
			if info, err := zfs.Stat(cand); err == nil && !info.IsDir() {
				if err := validateWorkFile(cand, dir, info); err != nil {
					return "", err
				}
				found = append(found, cand)
			}
		}
		if ceiling != "" && dir == ceiling {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("found %d %s files above %s:\n  %s\nkeep exactly one", len(found), WorkFileName, cwd, strings.Join(found, "\n  "))
}

func validateWorkFile(cand, dir string, info zfs.FileInfo) error {
	owned, err := zfs.OwnedByCurrentUser(cand)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("refusing %s: not owned by current user", cand)
	}
	if info.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("refusing %s: file is world-writable (mode %#o)", cand, info.Mode().Perm())
	}
	realCand, err := zfs.EvalExisting(cand)
	if err != nil {
		return fmt.Errorf("refusing %s: %w", cand, err)
	}
	if realDir := filepath.Dir(realCand); realDir != dir {
		worldWritable, err := zfs.IsWorldWritableDir(realDir)
		if err != nil {
			return fmt.Errorf("refusing %s: %w", cand, err)
		}
		if worldWritable {
			return fmt.Errorf("refusing %s: target directory %s is world-writable", cand, realDir)
		}
	}
	return nil
}
