package alphasfile

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

// LockPin is a repository the lock holds at a commit for a ref.
type LockPin struct {
	Repo   string
	Ref    string
	Commit string
}

// PinSources pins every service of af whose git source follows a branch, or
// the default branch, to the commit zordon.lock holds for that repository and
// ref, locking the commit the ref points at now when the lock holds none. With
// pull it moves each of them to the newest commit instead. Services that build
// from one repository and ref share its pin, so they never run different
// commits of it. A picked checkout is the developer's and is left alone; a
// service running its local checkout keeps the git source it would fall back
// to pinned, so the lock reads the same on a machine without the checkout. It
// returns the lock entries it added or moved, and every pin it set.
func PinSources(af *Alphasfile, opts LoadOptions, pull bool) ([]LockChange, []LockPin, error) {
	release, err := lockPins(opts)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	lock, err := readLock(opts.LockPath)
	if err != nil {
		return nil, nil, err
	}
	var changes []LockChange
	pinned := map[sourceKey]zgit.Commit{}
	for _, svc := range af.All() {
		p := svc.Package
		if p == nil || !p.FollowsBranch() || p.Editable {
			continue
		}
		repo, err := zgit.ParseRepo(p.Git)
		if err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", svc.Name(), err)
		}
		if _, err := repo.BarePath(opts.Home); err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", svc.Name(), err)
		}
		ref, err := zgit.ParseRef(p.FollowedRef())
		if err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", svc.Name(), err)
		}
		key := sourceKey{repo: repo.String(), ref: ref}
		commit, ok := pinned[key]
		if !ok {
			locked, inLock := lock.sources[key]
			commit = locked
			if !inLock || pull {
				if opts.Fetcher == nil {
					return nil, nil, fmt.Errorf("service %s: %s@%s is not in %s and fetching is off", svc.Name(), key.repo, ref.String(), LockFileName)
				}
				if commit, err = opts.Fetcher.Resolve(repo, ref); err != nil {
					return nil, nil, fmt.Errorf("service %s: %w", svc.Name(), err)
				}
				if commit != locked {
					oldStr := ""
					if !locked.IsZero() {
						oldStr = locked.String()
					}
					changes = append(changes, LockChange{Repo: key.repo, Ref: ref.String(), Old: oldStr, New: commit.String()})
					lock.sources[key] = commit
					lock.dirty = true
				}
			}
			pinned[key] = commit
		}
		p.Locked = commit.String()
	}
	if lock.dirty && opts.LockPath != "" {
		if err := lock.write(false); err != nil {
			return nil, nil, fmt.Errorf("write %s: %w", LockFileName, err)
		}
	}
	pins := make([]LockPin, 0, len(pinned))
	for k, commit := range pinned {
		pins = append(pins, LockPin{Repo: k.repo, Ref: k.ref.String(), Commit: commit.String()})
	}
	return changes, sortPins(pins), nil
}

// FollowsBranch reports whether the package is a git source whose revision
// moves: one that names a branch, or none and so takes the default branch.
func (p *Package) FollowsBranch() bool {
	return p.Git != "" && p.Tag == "" && p.Rev == ""
}

// FollowedRef is the ref a source that follows a branch resolves: its
// branch, or HEAD for the default branch.
func (p *Package) FollowedRef() string {
	if p.Branch != "" {
		return p.Branch
	}
	return "HEAD"
}

// pins lists the repositories a load used, sorted.
func (l *lockFile) pins() []LockPin {
	pins := make([]LockPin, 0, len(l.used))
	for k := range l.used {
		pins = append(pins, LockPin{Repo: k.repo, Ref: k.ref.String(), Commit: l.repos[k].String()})
	}
	return sortPins(pins)
}

func sortPins(pins []LockPin) []LockPin {
	slices.SortFunc(pins, func(a, b LockPin) int {
		return cmp.Or(strings.Compare(a.Repo, b.Repo), strings.Compare(a.Ref, b.Ref))
	})
	return pins
}
