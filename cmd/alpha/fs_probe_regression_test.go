package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestValidateAlphaFederationParent_rejectsFIFO(t *testing.T) {
	t.Run("ancestor_fifo_alphasfile", func(t *testing.T) {
		root := t.TempDir()
		zordonHome := filepath.Join(root, ".zordon")
		parent := filepath.Join(root, "parent")
		proj := filepath.Join(parent, "proj")
		mustMkdir(t, zordonHome)
		mustMkdir(t, proj)

		fifoAF := filepath.Join(parent, invocation.AlphasfileName)
		mustMkfifoAlpha(t, fifoAF)

		realParent, err := zfs.EvalExisting(parent)
		if err != nil {
			t.Fatalf("EvalExisting(%s): %v", parent, err)
		}
		trustedDirs := invocation.TrustedFederationParentDirs(proj, zordonHome)
		for _, forbiddenDir := range []string{parent, realParent} {
			if slices.Contains(trustedDirs, forbiddenDir) {
				t.Errorf("TrustedFederationParentDirs authorized %s from FIFO parent %s (dirs=%v)", forbiddenDir, fifoAF, trustedDirs)
			}
		}

		roots := alphaFederationAnchorRoots(proj, zordonHome)
		for _, base := range []string{parent, realParent} {
			for _, sub := range []string{"etc", "var"} {
				forbidden := filepath.Join(base, invocation.WorkspacesDirName, invocation.MainWorkspace, sub)
				if slices.Contains(roots, forbidden) {
					t.Errorf("alphaFederationAnchorRoots authorized %s from FIFO parent %s (roots=%v)", forbidden, fifoAF, roots)
				}
			}
		}
	})

	t.Run("global_fifo_alphasfile", func(t *testing.T) {
		root := t.TempDir()
		zordonHome := filepath.Join(root, ".zordon")
		proj := filepath.Join(root, "proj")
		mustMkdir(t, zordonHome)
		mustMkdir(t, proj)

		fifoAF := filepath.Join(zordonHome, invocation.AlphasfileName)
		mustMkfifoAlpha(t, fifoAF)

		if trustedDirs := invocation.TrustedFederationParentDirs(proj, zordonHome); len(trustedDirs) != 0 {
			t.Errorf("TrustedFederationParentDirs = %v for global FIFO %s; want empty", trustedDirs, fifoAF)
		}

		roots := alphaFederationAnchorRoots(proj, zordonHome)
		if len(roots) != 0 {
			t.Errorf("alphaFederationAnchorRoots = %v for global FIFO %s; want empty", roots, fifoAF)
		}
	})
}

func TestAlphaLocalBaseFileRoots_caseVariantWorkspacesDir(t *testing.T) {
	root := t.TempDir()
	zordonHome := filepath.Join(root, ".zordon")
	parent := filepath.Join(root, "parent")
	proj := filepath.Join(parent, "proj")
	canonWS := filepath.Join(proj, invocation.WorkspacesDirName)
	canonStateDir := filepath.Join(canonWS, invocation.MainWorkspace)
	variantWS := filepath.Join(proj, "WORKSPACES")
	variantStateDir := filepath.Join(variantWS, invocation.MainWorkspace)

	mustMkdir(t, zordonHome)
	mustMkdir(t, canonStateDir)
	parentAF := filepath.Join(parent, invocation.AlphasfileName)
	if err := os.WriteFile(parentAF, []byte("sysenv = []\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", parentAF, err)
	}

	// On case-sensitive filesystems (e.g. Linux ext4), alias WORKSPACES -> workspaces
	// via symlink so invocation.IsWorkspacesDir(variantWS) is true on both macOS and Linux.
	fiCanon, err := zfs.Stat(canonWS)
	if err != nil {
		t.Fatalf("Stat(%s): %v", canonWS, err)
	}
	if fiVar, statErr := zfs.Stat(variantWS); statErr != nil || !zfs.SameFile(fiCanon, fiVar) {
		if err := zfs.Symlink(invocation.WorkspacesDirName, variantWS); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", variantWS, invocation.WorkspacesDirName, err)
		}
	}
	if !invocation.IsWorkspacesDir(variantWS) {
		t.Fatalf("precondition failed: invocation.IsWorkspacesDir(%s) = false", variantWS)
	}

	canonRoots, canonProjectRoot := alphaLocalBaseFileRoots(&alphaState{
		stateDir:   canonStateDir,
		zordonHome: zordonHome,
	})
	if canonProjectRoot == "" || len(canonRoots) <= 1 {
		t.Fatalf("canonical baseline missing projectRoot/anchors: projectRoot=%q roots=%v", canonProjectRoot, canonRoots)
	}

	varRoots, varProjectRoot := alphaLocalBaseFileRoots(&alphaState{
		stateDir:   variantStateDir,
		zordonHome: zordonHome,
	})
	if varProjectRoot != canonProjectRoot {
		t.Errorf("alphaLocalBaseFileRoots(WORKSPACES/main) projectRoot = %q, want %q", varProjectRoot, canonProjectRoot)
	}
	wantAnchors := canonRoots[1:]
	gotAnchors := varRoots[1:]
	if !slices.Equal(gotAnchors, wantAnchors) {
		t.Errorf("alphaLocalBaseFileRoots(WORKSPACES/main) federation anchors = %v, want %v", gotAnchors, wantAnchors)
	}
}

func TestDetectNodePMAndJavaBuildCmd_rejectDirsAndNonExecWrappers(t *testing.T) {
	t.Run("node_dir_lockfiles_ignored", func(t *testing.T) {
		cases := map[string]struct {
			dirName string
		}{
			"package-lock.json dir": {dirName: "package-lock.json"},
			"pnpm-lock.yaml dir":    {dirName: "pnpm-lock.yaml"},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				root := t.TempDir()
				mustMkdir(t, filepath.Join(root, c.dirName))

				pm := detectNodePM(root)
				if pm.hasLockfile {
					t.Errorf("detectNodePM(%s dir) = %+v; want hasLockfile=false", c.dirName, pm)
				}
			})
		}
	})

	t.Run("java_dir_pom_xml_ignored", func(t *testing.T) {
		root := t.TempDir()
		mustMkdir(t, filepath.Join(root, "pom.xml"))

		got := javaBuildCmd(root)
		if !strings.Contains(got, "no pom.xml or build.gradle") {
			t.Errorf("javaBuildCmd(dir pom.xml) = %q; want no-build-file error snippet", got)
		}
	})

	t.Run("java_non_exec_and_dir_wrappers_rejected", func(t *testing.T) {
		cases := map[string]struct {
			buildFile   string
			wrapper     string
			wrapperDir  bool
			forbidPref  string
			wantErrPart string
		}{
			"maven non-exec mvnw": {
				buildFile:   "pom.xml",
				wrapper:     "mvnw",
				forbidPref:  "./mvnw",
				wantErrPart: "chmod +x",
			},
			"maven dir mvnw": {
				buildFile:   "pom.xml",
				wrapper:     "mvnw",
				wrapperDir:  true,
				forbidPref:  "./mvnw",
				wantErrPart: "no ./mvnw wrapper",
			},
			"gradle non-exec gradlew": {
				buildFile:   "build.gradle",
				wrapper:     "gradlew",
				forbidPref:  "./gradlew",
				wantErrPart: "chmod +x",
			},
			"gradle dir gradlew": {
				buildFile:   "build.gradle",
				wrapper:     "gradlew",
				wrapperDir:  true,
				forbidPref:  "./gradlew",
				wantErrPart: "no ./gradlew wrapper",
			},
		}

		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				root := t.TempDir()
				touch(t, filepath.Join(root, c.buildFile))
				wrapperPath := filepath.Join(root, c.wrapper)
				if c.wrapperDir {
					mustMkdir(t, wrapperPath)
				} else {
					if err := os.WriteFile(wrapperPath, []byte("#!/bin/sh\n"), 0o644); err != nil {
						t.Fatalf("WriteFile(%s): %v", wrapperPath, err)
					}
				}

				got := javaBuildCmd(root)
				if strings.HasPrefix(got, c.forbidPref) {
					t.Errorf("javaBuildCmd = %q; must not invoke non-executable/directory wrapper %s", got, c.wrapper)
				}
				if !strings.Contains(got, c.wantErrPart) {
					t.Errorf("javaBuildCmd = %q; want snippet containing %q", got, c.wantErrPart)
				}
			})
		}
	})
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
}

func mustMkfifoAlpha(t *testing.T, path string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s): %v", path, err)
	}
}
