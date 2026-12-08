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
// /tmp). A zordon.work owned by another user is refused. More than one file on
// the way is an error: which one wins is never something to guess.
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
				owned, err := zfs.OwnedByCurrentUser(cand)
				if err != nil {
					return "", err
				}
				if !owned {
					return "", fmt.Errorf("refusing %s: not owned by current user", cand)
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
