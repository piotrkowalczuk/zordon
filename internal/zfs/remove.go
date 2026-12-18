package zfs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// IsNotDirErr reports whether err indicates traversal through a non-directory
// path component (ENOTDIR).
func IsNotDirErr(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}

// BuildAllowingFileAncestor resolves rel like PathBuilder.Build, except when
// resolution fails with ENOTDIR solely because an in-base ancestor component
// is currently a regular file (e.g. replacing managed file "foo" with
// "foo/bar.md" in one plan). Every strategy on b still runs on the full path.
func (b PathBuilder) BuildAllowingFileAncestor(rel string) (Path, error) {
	p, err := b.Build(rel)
	if err == nil || !errors.Is(err, syscall.ENOTDIR) {
		return p, err
	}
	if b.baseErr != nil || b.base == "" || !filepath.IsLocal(rel) {
		return Path{}, err
	}
	clean := filepath.Clean(rel)
	if clean == "." {
		return Path{}, err
	}
	segs := strings.Split(filepath.ToSlash(clean), "/")
	fileIdx := -1
	for i := 0; i < len(segs)-1; i++ {
		prefix := filepath.Join(append([]string{b.base}, segs[:i+1]...)...)
		fi, lerr := os.Lstat(prefix)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				break
			}
			return Path{}, err
		}
		if fi.IsDir() {
			continue
		}
		if fi.Mode().IsRegular() {
			fileIdx = i
			break
		}
		return Path{}, err
	}
	if fileIdx < 0 {
		return Path{}, err
	}
	ancRel := filepath.Join(segs[:fileIdx+1]...)
	ancPath, aerr := b.Build(ancRel)
	if aerr != nil {
		return Path{}, aerr
	}
	realBase, rbErr := evalExistingAbs(b.base)
	if rbErr != nil {
		return Path{}, rbErr
	}
	tail := filepath.Join(segs[fileIdx+1:]...)
	d := &PathDraft{
		base:     b.base,
		joinBase: true,
		realBase: realBase,
	}
	d.SetRaw(rel)
	d.real = filepath.Join(ancPath.Real(), tail)
	if serr := b.strategies.Apply(d); serr != nil {
		return Path{}, serr
	}
	if d.path == "" {
		return Path{}, fmt.Errorf("zfs: %w", ErrEmptyPath)
	}
	return Path{lexical: d.path, real: d.real}, nil
}

// SafeRemoveFile deletes target only when it is a regular file (not a symlink
// or directory) whose content SHA-256 matches expectedSHA256. Missing files
// return (false, false, nil); non-regular or modified files are left intact
// and return (false, true, nil).
func SafeRemoveFile(target Path, expectedSHA256 string) (removed bool, modified bool, err error) {
	_ = target.String()
	if strings.TrimSpace(expectedSHA256) == "" {
		panic("zfs: SafeRemoveFile requires non-empty expectedSHA256")
	}
	return safeRemoveFile(target, nil, expectedSHA256)
}

// SafeRemoveFileIfSame is SafeRemoveFile with an additional inode identity
// check: if target no longer refers to expectedInfo (for example, replaced
// atomically by another writer even with identical content), it is left intact
// and returns (false, true, nil).
func SafeRemoveFileIfSame(target Path, expectedInfo FileInfo, expectedSHA256 string) (removed bool, modified bool, err error) {
	_ = target.String()
	if expectedInfo == nil {
		panic("zfs: SafeRemoveFileIfSame requires non-nil expectedInfo")
	}
	if strings.TrimSpace(expectedSHA256) == "" {
		panic("zfs: SafeRemoveFileIfSame requires non-empty expectedSHA256")
	}
	return safeRemoveFile(target, expectedInfo, expectedSHA256)
}

// EnsureDirTrack creates targetDir (and any missing parents strictly beneath
// baseDir) and returns the slash-separated paths relative to baseDir of the
// directories that did not exist before creation.
func EnsureDirTrack(baseDir, targetDir string) ([]string, error) {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(targetDir) == "" {
		panic("zfs: EnsureDirTrack requires non-empty baseDir and targetDir")
	}
	stopBase, checked, err := resolveConfinedDirPair(baseDir, targetDir)
	if err != nil {
		return nil, err
	}

	var missing []string
	cur := checked.String()
	for cur != stopBase && Within(stopBase, cur) {
		_, statErr := os.Lstat(cur)
		if statErr == nil {
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("zfs: lstat %s: %w", cur, statErr)
		}
		rel, rerr := filepath.Rel(stopBase, cur)
		if rerr != nil {
			return nil, fmt.Errorf("zfs: rel %s: %w", cur, rerr)
		}
		missing = append(missing, filepath.ToSlash(rel))
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	if err := EnsureDir(checked.String()); err != nil {
		return nil, err
	}
	slices.Sort(missing)
	return missing, nil
}

// PruneOwnedEmptyParents removes startDir and any empty parent directories
// upward until reaching baseDir, a non-empty directory, a symlink, or a
// directory whose relative path is not in owned. Returns the slash-separated
// relative paths of directories actually removed.
func PruneOwnedEmptyParents(baseDir, startDir string, owned map[string]bool) ([]string, error) {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(startDir) == "" {
		panic("zfs: PruneOwnedEmptyParents requires non-empty baseDir and startDir")
	}
	stopBase, checked, err := resolveConfinedDirPair(baseDir, startDir)
	if err != nil {
		return nil, err
	}
	if len(owned) == 0 {
		return nil, nil
	}
	baseInfo, baseStatErr := os.Lstat(stopBase)

	var pruned []string
	cur := checked.String()
	hasLink, err := hasSymlinkAncestor(stopBase, cur)
	if err != nil {
		return nil, err
	}
	if hasLink {
		return nil, nil
	}
	for cur != stopBase && Within(stopBase, cur) {
		rel, rerr := filepath.Rel(stopBase, cur)
		if rerr != nil {
			return pruned, fmt.Errorf("zfs: rel %s: %w", cur, rerr)
		}
		relSlash := filepath.ToSlash(rel)
		if !owned[relSlash] {
			return pruned, nil
		}

		linfo, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				pruned = append(pruned, relSlash)
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
				continue
			}
			return pruned, fmt.Errorf("zfs: lstat %s: %w", cur, err)
		}
		if baseStatErr == nil && os.SameFile(baseInfo, linfo) {
			return pruned, nil
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
			return pruned, nil
		}
		entries, err := os.ReadDir(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				pruned = append(pruned, relSlash)
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
				continue
			}
			return pruned, fmt.Errorf("zfs: readdir %s: %w", cur, err)
		}
		if len(entries) > 0 {
			return pruned, nil
		}
		if err := os.Remove(cur); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				pruned = append(pruned, relSlash)
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
				continue
			}
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				return pruned, nil
			}
			return pruned, fmt.Errorf("zfs: remove empty dir %s: %w", cur, err)
		}
		pruned = append(pruned, relSlash)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return pruned, nil
}

var errNonRegularTarget = errors.New("non-regular target")

func safeRemoveFile(target Path, expectedInfo FileInfo, expectedSHA256 string) (removed bool, modified bool, err error) {
	p := target.String()
	expected := strings.ToLower(strings.TrimSpace(expectedSHA256))

	linfo, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("zfs: lstat %s: %w", p, err)
	}
	if !linfo.Mode().IsRegular() {
		return false, true, nil
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, linfo) {
		return false, true, nil
	}

	f, finfo, err := openRegularNoFollow(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		if errors.Is(err, errNonRegularTarget) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("zfs: open %s: %w", p, err)
	}
	if !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return false, true, nil
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return false, false, fmt.Errorf("zfs: read %s: %w", p, err)
	}
	if err := f.Close(); err != nil {
		return false, false, fmt.Errorf("zfs: close %s: %w", p, err)
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return false, true, nil
	}

	curInfo, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("zfs: lstat %s: %w", p, err)
	}
	if !curInfo.Mode().IsRegular() || !os.SameFile(linfo, curInfo) {
		return false, true, nil
	}
	if err := os.Remove(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("zfs: remove %s: %w", p, err)
	}
	return true, false, nil
}

func openRegularNoFollow(path string) (*os.File, FileInfo, error) {
	// O_NONBLOCK prevents hanging if a concurrent race swaps the path to a writerless FIFO.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !finfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errNonRegularTarget
	}
	return f, finfo, nil
}

func resolveConfinedDirPair(baseDir, targetDir string) (string, Path, error) {
	absBase, err := filepath.Abs(strings.TrimSpace(baseDir))
	if err != nil {
		return "", Path{}, fmt.Errorf("zfs: resolve base dir %s: %w", baseDir, err)
	}
	absTarget, err := filepath.Abs(strings.TrimSpace(targetDir))
	if err != nil {
		return "", Path{}, fmt.Errorf("zfs: resolve target dir %s: %w", targetDir, err)
	}
	stopBase := absBase
	if !Within(absBase, absTarget) {
		if realBase, rerr := EvalExisting(absBase); rerr == nil && Within(realBase, absTarget) {
			stopBase = realBase
		}
	}
	checked, err := NewPathBuilder(stopBase, Confine()).Check(absTarget)
	if err != nil {
		return "", Path{}, err
	}
	return stopBase, checked, nil
}

func hasSymlinkAncestor(base, target string) (bool, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false, fmt.Errorf("zfs: rel %s: %w", target, err)
	}
	if rel == "." || rel == "" {
		return false, nil
	}
	cur := base
	for seg := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lerr := os.Lstat(cur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("zfs: lstat %s: %w", cur, lerr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}
