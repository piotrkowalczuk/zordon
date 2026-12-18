package invocation

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestDiscoverFederationChain_emptyLeafPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("DiscoverFederationChain(\"\") did not panic")
		}
	}()
	_, _ = DiscoverFederationChain("   ", "")
}

func TestDiscoverFederationChain_invalidLeafRejected(t *testing.T) {
	root := t.TempDir()
	dirLeaf := filepath.Join(root, "dir-leaf")
	mustEnsureDir(t, dirLeaf)
	fifoLeaf := filepath.Join(root, "fifo-leaf")
	mustMkfifo(t, fifoLeaf)

	cases := map[string]struct {
		leaf string
	}{
		"missing leaf":   {leaf: filepath.Join(root, "missing")},
		"directory leaf": {leaf: dirLeaf},
		"fifo leaf":      {leaf: fifoLeaf},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if chain, err := DiscoverFederationChain(c.leaf, ""); err == nil {
				t.Fatalf("DiscoverFederationChain(%q) = (%v, nil), want error", c.leaf, chain)
			}
		})
	}
}

func TestDiscoverFederationChain_leafOutsideBoundDoesNotClimb(t *testing.T) {
	base := t.TempDir()
	zordonHome := filepath.Join(base, "sandbox", ".zordon")
	mustEnsureDir(t, zordonHome)

	outsideParent := filepath.Join(base, "outside")
	outsideChild := filepath.Join(outsideParent, "proj")
	mustEnsureDir(t, outsideChild)
	writeAlphasfile(t, outsideParent)
	leaf := filepath.Join(outsideChild, AlphasfileName)
	writeAlphasfile(t, outsideChild)

	chain, err := DiscoverFederationChain(leaf, zordonHome)
	if err != nil {
		t.Fatalf("DiscoverFederationChain: %v", err)
	}
	if !slices.Equal(chain, []string{leaf}) {
		t.Fatalf("chain = %v, want [%s]", chain, leaf)
	}
}

func TestDiscoverFederationChain_leafInsideBoundClimbsAndStopsAtBound(t *testing.T) {
	outer := t.TempDir()
	bound := filepath.Join(outer, "sandbox")
	zordonHome := filepath.Join(bound, ".zordon")
	mid := filepath.Join(bound, "org")
	leafDir := filepath.Join(mid, "app")
	mustEnsureDir(t, zordonHome)
	mustEnsureDir(t, leafDir)

	writeAlphasfile(t, outer)
	writeAlphasfile(t, bound)
	writeAlphasfile(t, mid)
	writeAlphasfile(t, leafDir)

	linkRoot := t.TempDir()
	leafLink := filepath.Join(linkRoot, "app-link")
	mustSymlink(t, leafDir, leafLink)
	homeLink := filepath.Join(linkRoot, "home-link")
	mustSymlink(t, zordonHome, homeLink)

	realBound := mustEvalExistingPath(t, bound)
	realMid := mustEvalExistingPath(t, mid)
	realLeaf := mustEvalExistingPath(t, leafDir)
	want := []string{
		filepath.Join(realBound, AlphasfileName),
		filepath.Join(realMid, AlphasfileName),
		filepath.Join(realLeaf, AlphasfileName),
	}

	cases := map[string]struct {
		leafDir string
		home    string
	}{
		"direct path":         {leafDir: leafDir, home: zordonHome},
		"symlinked leaf":      {leafDir: leafLink, home: zordonHome},
		"symlinked home":      {leafDir: leafDir, home: homeLink},
		"both paths symlinks": {leafDir: leafLink, home: homeLink},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			leafFile := filepath.Join(c.leafDir, AlphasfileName)
			chain, err := DiscoverFederationChain(leafFile, c.home)
			if err != nil {
				t.Fatalf("DiscoverFederationChain: %v", err)
			}
			resolved := make([]string, len(chain))
			for i, p := range chain {
				resolved[i] = mustEvalExistingPath(t, p)
			}
			if !slices.Equal(resolved, want) {
				t.Errorf("resolved chain = %v, want %v", resolved, want)
			}
			if chain[len(chain)-1] != leafFile {
				t.Errorf("leaf chain[-1] = %q, want %q", chain[len(chain)-1], leafFile)
			}
		})
	}
}

func TestDiscoverFederationChain_globalDeduplicatedBeforeProbing(t *testing.T) {
	base := t.TempDir()
	zordonHome := filepath.Join(base, ".zordon")
	mustEnsureDir(t, zordonHome)
	globalAF := filepath.Join(zordonHome, AlphasfileName)
	writeAlphasfile(t, zordonHome)

	// Even when zordonHome is world-writable, invoking directly on the global
	// Alphasfile must not duplicate it or reject the leaf as a federation parent.
	if err := os.Chmod(zordonHome, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(zordonHome, 0o700) })

	homeLink := filepath.Join(t.TempDir(), "home-link")
	mustSymlink(t, zordonHome, homeLink)

	chain, err := DiscoverFederationChain(filepath.Join(homeLink, AlphasfileName), zordonHome)
	if err != nil {
		t.Fatalf("DiscoverFederationChain(leaf == global): %v", err)
	}
	if len(chain) != 1 || !containsResolvedPath(chain, globalAF) {
		t.Fatalf("chain = %v, want single leaf entry matching %s", chain, globalAF)
	}
}

func TestDiscoverFederationChain_rejectsWorldWritableAndNonRegular(t *testing.T) {
	t.Run("world-writable parents and global", func(t *testing.T) {
		cases := map[string]struct {
			dirMode  os.FileMode
			fileMode os.FileMode
			global   bool
		}{
			"world-writable parent dir 0777": {dirMode: 0o777, fileMode: 0o644},
			"sticky world-writable dir 1777": {dirMode: os.ModeSticky | 0o777, fileMode: 0o644},
			"world-writable parent file 666": {dirMode: 0o755, fileMode: 0o666},
			"world-writable global home dir": {dirMode: 0o777, fileMode: 0o644, global: true},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				bound := t.TempDir()
				zordonHome := filepath.Join(bound, ".zordon")
				parent := filepath.Join(bound, "parent")
				leafDir := filepath.Join(parent, "child")
				mustEnsureDir(t, zordonHome)
				mustEnsureDir(t, leafDir)
				writeAlphasfile(t, leafDir)

				targetDir := parent
				if c.global {
					targetDir = zordonHome
				}
				targetFile := filepath.Join(targetDir, AlphasfileName)
				writeAlphasfile(t, targetDir)

				if err := os.Chmod(targetFile, c.fileMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(targetDir, c.dirMode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = os.Chmod(targetDir, 0o700)
					_ = os.Chmod(targetFile, 0o600)
				})

				_, err := DiscoverFederationChain(filepath.Join(leafDir, AlphasfileName), zordonHome)
				if err == nil {
					t.Fatalf("DiscoverFederationChain succeeded for %s, want error", hint)
				}
				if !strings.Contains(err.Error(), "world-writable") {
					t.Errorf("error = %q, want mention of world-writable", err.Error())
				}
			})
		}
	})

	t.Run("fifo ancestor and global rejected", func(t *testing.T) {
		for _, global := range []bool{false, true} {
			name := "ancestor_fifo"
			if global {
				name = "global_fifo"
			}
			t.Run(name, func(t *testing.T) {
				bound := t.TempDir()
				zordonHome := filepath.Join(bound, ".zordon")
				parent := filepath.Join(bound, "parent")
				leafDir := filepath.Join(parent, "child")
				mustEnsureDir(t, zordonHome)
				mustEnsureDir(t, leafDir)
				writeAlphasfile(t, leafDir)

				targetDir := parent
				if global {
					targetDir = zordonHome
				}
				mustMkfifo(t, filepath.Join(targetDir, AlphasfileName))

				if chain, err := DiscoverFederationChain(filepath.Join(leafDir, AlphasfileName), zordonHome); err == nil {
					t.Fatalf("DiscoverFederationChain(%s) = (%v, nil), want error", name, chain)
				}
			})
		}
	})

	t.Run("directory named Alphasfile is skipped", func(t *testing.T) {
		bound := t.TempDir()
		zordonHome := filepath.Join(bound, ".zordon")
		parent := filepath.Join(bound, "parent")
		leafDir := filepath.Join(parent, "child")
		mustEnsureDir(t, filepath.Join(zordonHome, AlphasfileName))
		mustEnsureDir(t, filepath.Join(parent, AlphasfileName))
		mustEnsureDir(t, leafDir)
		leafFile := filepath.Join(leafDir, AlphasfileName)
		writeAlphasfile(t, leafDir)

		chain, err := DiscoverFederationChain(leafFile, zordonHome)
		if err != nil {
			t.Fatalf("DiscoverFederationChain: %v", err)
		}
		if !slices.Equal(chain, []string{leafFile}) {
			t.Errorf("chain = %v, want [%s]", chain, leafFile)
		}
	})

	t.Run("ancestor symlink loop fails closed", func(t *testing.T) {
		bound := t.TempDir()
		zordonHome := filepath.Join(bound, ".zordon")
		parent := filepath.Join(bound, "parent")
		leafDir := filepath.Join(parent, "child")
		mustEnsureDir(t, zordonHome)
		mustEnsureDir(t, leafDir)
		writeAlphasfile(t, leafDir)

		loop := filepath.Join(parent, AlphasfileName)
		mustSymlink(t, loop, loop)

		if chain, err := DiscoverFederationChain(filepath.Join(leafDir, AlphasfileName), zordonHome); err == nil {
			t.Fatalf("DiscoverFederationChain(ELOOP) = (%v, nil), want fail-closed error", chain)
		}
	})

	t.Run("shared world-writable SystemTempDir ELOOP is skipped", func(t *testing.T) {
		sharedTmp := realTempDir(t)
		t.Setenv("TMPDIR", sharedTmp)
		zordonHome := filepath.Join(sharedTmp, ".zordon")
		leafDir := filepath.Join(sharedTmp, "proj")
		mustEnsureDir(t, zordonHome)
		mustEnsureDir(t, leafDir)
		leafFile := filepath.Join(leafDir, AlphasfileName)
		writeAlphasfile(t, leafDir)

		loop := filepath.Join(sharedTmp, AlphasfileName)
		mustSymlink(t, loop, loop)
		if err := os.Chmod(sharedTmp, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sharedTmp, 0o700) })

		chain, err := DiscoverFederationChain(leafFile, zordonHome)
		if err != nil {
			t.Fatalf("DiscoverFederationChain under shared world-writable TMPDIR: %v", err)
		}
		if !slices.Equal(chain, []string{leafFile}) {
			t.Errorf("chain = %v, want [%s]", chain, leafFile)
		}
	})

	if runtime.GOOS == "darwin" {
		t.Run("darwin chmod -h 000 symlink into world-writable dir fails closed", func(t *testing.T) {
			if !requireNonRoot(t) {
				return
			}
			bound := t.TempDir()
			zordonHome := filepath.Join(bound, ".zordon")
			parent := filepath.Join(bound, "parent")
			leafDir := filepath.Join(parent, "child")
			wwDir := filepath.Join(bound, "ww")
			mustEnsureDir(t, zordonHome)
			mustEnsureDir(t, leafDir)
			mustEnsureDir(t, wwDir)
			if err := os.Chmod(wwDir, 0o777); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(wwDir, 0o700) })

			target := filepath.Join(wwDir, AlphasfileName)
			writeAlphasfile(t, wwDir)
			writeAlphasfile(t, leafDir)

			link := filepath.Join(parent, AlphasfileName)
			mustSymlink(t, target, link)
			if out, err := exec.Command("/bin/chmod", "-h", "000", link).CombinedOutput(); err != nil {
				t.Fatalf("/bin/chmod -h 000 %s: %v (%s)", link, err, string(out))
			}
			t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-h", "755", link).Run() })

			if chain, err := DiscoverFederationChain(filepath.Join(leafDir, AlphasfileName), zordonHome); err == nil {
				t.Fatalf("DiscoverFederationChain(chmod -h 000 symlink) = (%v, nil), want fail-closed error", chain)
			}
		})
	}
}

func TestTrustedFederationParentDirs(t *testing.T) {
	t.Run("empty or relative zordonHome returns nil", func(t *testing.T) {
		proj := t.TempDir()
		for _, home := range []string{"", "   ", "relative/.zordon"} {
			if got := TrustedFederationParentDirs(proj, home); got != nil {
				t.Errorf("TrustedFederationParentDirs(%q, %q) = %v, want nil", proj, home, got)
			}
		}
	})

	t.Run("symlinked home emits both realHome and cleanHome even when project is outside bound", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "sandbox", ".zordon")
		outsideProj := filepath.Join(base, "outside", "app")
		links := filepath.Join(base, "links")
		mustEnsureDir(t, realHome)
		mustEnsureDir(t, outsideProj)
		mustEnsureDir(t, links)
		writeAlphasfile(t, realHome)

		homeLink := filepath.Join(links, "home")
		mustSymlink(t, realHome, homeLink)

		got := TrustedFederationParentDirs(outsideProj, homeLink)
		evalHome := mustEvalExistingPath(t, realHome)
		if !slices.Contains(got, evalHome) || !slices.Contains(got, filepath.Clean(homeLink)) {
			t.Errorf("TrustedFederationParentDirs = %v, want both %q and %q", got, evalHome, homeLink)
		}
	})

	t.Run("symlinked project allows physical parent and denies lexical impostor", func(t *testing.T) {
		base := t.TempDir()
		sandbox := filepath.Join(base, "sandbox")
		zordonHome := filepath.Join(sandbox, ".zordon")
		orgA := filepath.Join(sandbox, "orgA")
		orgB := filepath.Join(sandbox, "orgB")
		appDir := filepath.Join(orgB, "app")
		mustEnsureDir(t, zordonHome)
		mustEnsureDir(t, orgA)
		mustEnsureDir(t, appDir)
		writeAlphasfile(t, orgA)
		writeAlphasfile(t, orgB)

		appLink := filepath.Join(orgA, "app-link")
		mustSymlink(t, appDir, appLink)

		got := TrustedFederationParentDirs(appLink, zordonHome)
		realOrgA := mustEvalExistingPath(t, orgA)
		realOrgB := mustEvalExistingPath(t, orgB)
		if !slices.Contains(got, realOrgB) {
			t.Errorf("TrustedFederationParentDirs = %v, want physical parent %q", got, realOrgB)
		}
		if slices.Contains(got, orgA) || slices.Contains(got, realOrgA) {
			t.Errorf("TrustedFederationParentDirs = %v, must not include lexical impostor %q", got, orgA)
		}
	})

	t.Run("skips untrusted candidates without aborting", func(t *testing.T) {
		bound := t.TempDir()
		zordonHome := filepath.Join(bound, ".zordon")
		goodParent := filepath.Join(bound, "good")
		badMid := filepath.Join(goodParent, "bad-fifo")
		proj := filepath.Join(badMid, "app")
		mustEnsureDir(t, zordonHome)
		mustEnsureDir(t, proj)
		writeAlphasfile(t, goodParent)
		mustMkfifo(t, filepath.Join(badMid, AlphasfileName))
		mustMkfifo(t, filepath.Join(zordonHome, AlphasfileName))

		got := TrustedFederationParentDirs(proj, zordonHome)
		realGood := mustEvalExistingPath(t, goodParent)
		realBad := mustEvalExistingPath(t, badMid)
		realHome := mustEvalExistingPath(t, zordonHome)
		if !slices.Contains(got, realGood) {
			t.Errorf("TrustedFederationParentDirs = %v, want trusted ancestor %q", got, realGood)
		}
		if slices.Contains(got, realBad) || slices.Contains(got, badMid) {
			t.Errorf("TrustedFederationParentDirs = %v, must not include FIFO parent %q", got, badMid)
		}
		if slices.Contains(got, realHome) || slices.Contains(got, zordonHome) {
			t.Errorf("TrustedFederationParentDirs = %v, must not include FIFO global %q", got, zordonHome)
		}
	})
}

func TestContainsResolvedPath(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, AlphasfileName)
	other := filepath.Join(dir, "OtherAlphasfile")
	writeFile(t, orig)
	writeFile(t, other)

	sym := filepath.Join(dir, "Alphasfile.sym")
	mustSymlink(t, orig, sym)
	hard := filepath.Join(dir, "Alphasfile.hard")
	if err := os.Link(orig, hard); err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	dirLink := filepath.Join(t.TempDir(), "dir-link")
	mustSymlink(t, dir, dirLink)

	if !containsResolvedPath([]string{orig}, orig) {
		t.Error("exact match = false, want true")
	}
	if !containsResolvedPath([]string{orig}, sym) {
		t.Error("symlink match = false, want true")
	}
	if !containsResolvedPath([]string{orig}, hard) {
		t.Error("hardlink match (SameFile) = false, want true")
	}
	if containsResolvedPath([]string{orig}, other) {
		t.Error("distinct file = true, want false")
	}
	if !containsResolvedPath([]string{filepath.Join(dir, "missing")}, filepath.Join(dirLink, "missing")) {
		t.Error("missing file via symlinked parent = false, want true")
	}
	if containsResolvedPath([]string{filepath.Join(dir, "missing-a")}, filepath.Join(dir, "missing-b")) {
		t.Error("distinct missing files = true, want false")
	}

	caseVariant := filepath.Join(dir, strings.ToLower(AlphasfileName))
	if origInfo, err := zfs.Stat(orig); err == nil {
		if varInfo, err := zfs.Stat(caseVariant); err == nil && zfs.SameFile(origInfo, varInfo) {
			if !containsResolvedPath([]string{orig}, caseVariant) {
				t.Errorf("case-variant match (%q vs %q) = false, want true", orig, caseVariant)
			}
		}
	}
}

func mustEvalExistingPath(t *testing.T, path string) string {
	t.Helper()
	got, err := zfs.EvalExisting(path)
	if err != nil {
		t.Fatalf("EvalExisting(%q): %v", path, err)
	}
	return got
}
