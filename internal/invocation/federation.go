package invocation

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// DiscoverFederationChain returns every Alphasfile from the leaf up to (and
// including) zordonHome's parent directory, root-first, with the optional
// global <zordonHome>/Alphasfile prepended. The last element is the leaf
// Alphasfile.
func DiscoverFederationChain(leafFile, zordonHome string) ([]string, error) {
	if strings.TrimSpace(leafFile) == "" {
		panic("invocation: DiscoverFederationChain requires non-empty leafFile")
	}
	absLeaf, err := filepath.Abs(leafFile)
	if err != nil {
		return nil, err
	}
	leafInfo, err := zfs.Stat(absLeaf)
	if err != nil {
		return nil, fmt.Errorf("invocation: stat leaf %s: %w", absLeaf, err)
	}
	if !leafInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("invocation: leaf %s is not a regular file", absLeaf)
	}
	realLeaf, err := zfs.EvalExisting(filepath.Dir(absLeaf))
	if err != nil {
		return nil, fmt.Errorf("resolve invocation dir: %w", err)
	}

	var (
		absHome   string
		realBound string
		canClimb  = true
	)
	if trimmedHome := strings.TrimSpace(zordonHome); trimmedHome != "" {
		absHome, err = filepath.Abs(trimmedHome)
		if err != nil {
			return nil, fmt.Errorf("resolve zordon home: %w", err)
		}
		realHome, err := zfs.EvalExisting(absHome)
		if err != nil {
			return nil, fmt.Errorf("resolve zordon home: %w", err)
		}
		realBound = filepath.Dir(realHome)
		canClimb = zfs.Within(realBound, realLeaf)
	}

	found := []string{absLeaf}

	if canClimb && (realBound == "" || realLeaf != realBound) {
		dir := filepath.Dir(realLeaf)
		for dir != realLeaf {
			if realBound != "" && !zfs.Within(realBound, dir) {
				break
			}
			cand := filepath.Join(dir, AlphasfileName)
			ok, err := probeFederationCandidate(cand)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, cand)
			}
			if realBound != "" && dir == realBound {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	slices.Reverse(found)
	chain := found

	if absHome != "" {
		global := filepath.Join(absHome, AlphasfileName)
		if !containsResolvedPath(chain, global) {
			ok, err := probeFederationCandidate(global)
			if err != nil {
				return nil, err
			}
			if ok {
				chain = append([]string{global}, chain...)
			}
		}
	}
	return chain, nil
}

// TrustedFederationParentDirs returns every trusted federation parent directory
// (and its verified lexical aliases) for projectRoot under zordonHome, skipping
// untrusted or unreadable candidates fail-closed without aborting.
func TrustedFederationParentDirs(projectRoot, zordonHome string) []string {
	trimmedHome := strings.TrimSpace(zordonHome)
	if trimmedHome == "" || !filepath.IsAbs(trimmedHome) {
		return nil
	}
	cleanHome := filepath.Clean(trimmedHome)
	realHome, err := zfs.EvalExisting(cleanHome)
	if err != nil {
		return nil
	}

	var out []string
	seen := map[string]bool{}
	addDir := func(dir string) {
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}

	if ok, err := probeFederationCandidate(filepath.Join(cleanHome, AlphasfileName)); err == nil && ok {
		addDir(realHome)
		if cleanHome != realHome {
			addDir(cleanHome)
		}
	}

	trimmedProject := strings.TrimSpace(projectRoot)
	if trimmedProject == "" {
		return out
	}
	realBound := filepath.Dir(realHome)
	realProject, err := zfs.EvalExisting(trimmedProject)
	if err != nil {
		return out
	}
	if realProject == realBound || !zfs.Within(realBound, realProject) {
		return out
	}

	trustedPhysical := map[string]bool{}
	var trustedList []string
	dir := filepath.Dir(realProject)
	for dir != realProject {
		if !zfs.Within(realBound, dir) {
			break
		}
		if ok, err := probeFederationCandidate(filepath.Join(dir, AlphasfileName)); err == nil && ok {
			trustedPhysical[dir] = true
			trustedList = append(trustedList, dir)
			addDir(dir)
		}
		if dir == realBound {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Preserve lexical aliases (such as /var -> /private/var on macOS) only
	// when they resolve to an already-validated physical ancestor.
	if cleanProject := filepath.Clean(trimmedProject); filepath.IsAbs(cleanProject) {
		for lex := filepath.Dir(cleanProject); ; {
			if realLex, err := zfs.EvalExisting(lex); err == nil && trustedPhysical[realLex] && lex != realLex {
				addDir(lex)
			}
			parent := filepath.Dir(lex)
			if parent == lex {
				break
			}
			lex = parent
		}
	}
	if lexBound := filepath.Dir(cleanHome); lexBound != realBound {
		if realLexBound, err := zfs.EvalExisting(lexBound); err == nil && realLexBound == realBound {
			for _, physDir := range trustedList {
				rel, err := filepath.Rel(realBound, physDir)
				if err != nil {
					continue
				}
				lexDir := filepath.Clean(filepath.Join(lexBound, rel))
				if lexDir == physDir {
					continue
				}
				if evalLex, err := zfs.EvalExisting(lexDir); err == nil && evalLex == physDir {
					addDir(lexDir)
				}
			}
		}
	}
	return out
}

func probeFederationCandidate(cand string) (bool, error) {
	st, err := zfs.Stat(cand)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return false, nil
		}
		dir := filepath.Dir(cand)
		if isSharedSystemTempDir(dir) {
			if ww, wwErr := zfs.IsWorldWritableDir(dir); wwErr == nil && ww {
				return false, nil
			}
		}
		return false, fmt.Errorf("federation parent %s: %w", cand, err)
	}
	if st.IsDir() {
		return false, nil
	}
	if !st.Mode().IsRegular() {
		return false, fmt.Errorf("federation parent %s: not a regular file", cand)
	}
	if err := validateTrustedManifestFile("federation parent", cand, st); err != nil {
		return false, err
	}
	return true, nil
}

func validateTrustedManifestFile(prefix, cand string, info zfs.FileInfo) error {
	owned, err := zfs.OwnedByCurrentUser(cand)
	if err != nil {
		return fmt.Errorf("%s %s: %w", prefix, cand, err)
	}
	if !owned {
		return fmt.Errorf("%s %s: not owned by current user", prefix, cand)
	}
	if info.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("%s %s: file is world-writable (mode %#o)", prefix, cand, info.Mode().Perm())
	}
	dir := filepath.Dir(cand)
	worldWritable, err := zfs.IsWorldWritableDir(dir)
	if err != nil {
		return fmt.Errorf("%s %s: %w", prefix, cand, err)
	}
	if worldWritable {
		return fmt.Errorf("%s %s: directory %s is world-writable", prefix, cand, dir)
	}
	realCand, err := zfs.EvalExisting(cand)
	if err != nil {
		return fmt.Errorf("%s %s: %w", prefix, cand, err)
	}
	if realDir := filepath.Dir(realCand); realDir != dir {
		worldWritable, err := zfs.IsWorldWritableDir(realDir)
		if err != nil {
			return fmt.Errorf("%s %s: %w", prefix, cand, err)
		}
		if worldWritable {
			return fmt.Errorf("%s %s: target directory %s is world-writable", prefix, cand, realDir)
		}
	}
	return nil
}

func containsResolvedPath(paths []string, target string) bool {
	if slices.Contains(paths, target) {
		return true
	}
	targetInfo, targetStatErr := zfs.Stat(target)
	realTarget, targetEvalErr := zfs.EvalExisting(target)
	for _, p := range paths {
		if targetStatErr == nil {
			if pInfo, err := zfs.Stat(p); err == nil && zfs.SameFile(targetInfo, pInfo) {
				return true
			}
		}
		if targetEvalErr == nil {
			if realP, err := zfs.EvalExisting(p); err == nil && realP == realTarget {
				return true
			}
		}
	}
	return false
}

func isSharedSystemTempDir(dir string) bool {
	clean := filepath.Clean(dir)
	if clean == "/tmp" || clean == "/private/tmp" {
		return true
	}
	sysTmp := filepath.Clean(zfs.SystemTempDir())
	if filepath.IsAbs(sysTmp) {
		if clean == sysTmp {
			return true
		}
		if realSysTmp, err := zfs.EvalExisting(sysTmp); err == nil && clean == filepath.Clean(realSysTmp) {
			return true
		}
	}
	return false
}
