package invocation

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// ResolveInvocation is the single source of truth for "from this cwd, what does
// zordon run?" — it walks up to the nearest workspace boundary (a
// workspaces/<name> dir or a .workspace marker), then to the project Alphasfile
// at or above that boundary. The cases below pin every branch that matters,
// including the two the issue #73 rework is about: a subdir resolves to the
// enclosing stack (not a nested one), and a marker boundary SHADOWS an
// Alphasfile buried in a service checkout below it.
func TestResolveInvocation(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)

	// A conventional workspace with a service checkout that carries its own
	// Alphasfile (a service repo does), plus a marker on the workspace dir.
	convWS := filepath.Join(root, "workspaces", "feature")
	mkMarkedWorkspace(t, convWS)
	buriedCheckout := filepath.Join(convWS, "src", "app")
	writeAlphasfile(t, buriedCheckout)

	// A marker workspace living OUTSIDE workspaces/ (marker is the only signal),
	// two levels below the root.
	markerWS := filepath.Join(root, "elsewhere", "sandbox")
	mkMarkedWorkspace(t, markerWS)

	cases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"project root → main": {
			cwd: root, wantRoot: root, wantWS: MainWorkspace, wantInvocation: root,
		},
		"plain project subdir → main (walk up)": {
			cwd: filepath.Join(root, "src", "app"), wantRoot: root, wantWS: MainWorkspace, wantInvocation: root,
		},
		"workspace dir → that workspace": {
			cwd: convWS, wantRoot: root, wantWS: "feature", wantInvocation: convWS,
		},
		"inside a checkout, buried Alphasfile SHADOWED by marker": {
			cwd: buriedCheckout, wantRoot: root, wantWS: "feature", wantInvocation: convWS,
		},
		"deep inside a checkout → the workspace": {
			cwd: filepath.Join(buriedCheckout, "cmd", "server"), wantRoot: root, wantWS: "feature", wantInvocation: convWS,
		},
		"marker workspace outside workspaces/": {
			cwd: markerWS, wantRoot: root, wantWS: "sandbox", wantInvocation: markerWS,
		},
		"deep inside a marker workspace": {
			cwd: filepath.Join(markerWS, "src", "svc", "pkg"), wantRoot: root, wantWS: "sandbox", wantInvocation: markerWS,
		},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}
}

// The .workspace marker is authoritative on the WHOLE subtree, not just the dir
// it sits in: from a deep subdir with no marker of its own, resolution still
// finds the ancestor marker and runs that workspace.
func TestResolveInvocation_markerIsLoadBearingUpTheTree(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	ws := filepath.Join(root, "elsewhere", "sandbox") // NOT under workspaces/
	mkMarkedWorkspace(t, ws)

	deep := filepath.Join(ws, "a", "b", "c")
	gotRoot, gotWS, gotInv, err := ResolveInvocation(deep)
	if err != nil {
		t.Fatal(err)
	}
	if gotWS != "sandbox" || gotRoot != root || gotInv != ws {
		t.Fatalf("deep marker subtree: got (root=%q ws=%q inv=%q); want (root=%q ws=sandbox inv=%q)",
			gotRoot, gotWS, gotInv, root, ws)
	}
}

// Two runs from different subdirs of the same project resolve to the SAME
// invocation dir (hence the same FsHash / StateDir) — the property that stops a
// subdir from forking its own nested stack (issue #73). A distinct workspace
// resolves to a distinct invocation dir.
func TestResolveInvocation_stableAcrossSubdirs(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	ws := filepath.Join(root, "workspaces", "feature")
	mkMarkedWorkspace(t, ws)

	a := mustInvocationDir(t, filepath.Join(root, "src", "app"))
	b := mustInvocationDir(t, filepath.Join(root, "cmd", "tool", "deep"))
	if a != root || b != root {
		t.Fatalf("main subdirs must resolve to root %q; got a=%q b=%q", root, a, b)
	}
	w1 := mustInvocationDir(t, ws)
	w2 := mustInvocationDir(t, filepath.Join(ws, "src", "svc"))
	if w1 != ws || w2 != ws {
		t.Fatalf("workspace subdirs must resolve to %q; got w1=%q w2=%q", ws, w1, w2)
	}
	if a == w1 {
		t.Fatal("main and a named workspace must NOT share an invocation dir")
	}
}

// No Alphasfile anywhere up the tree is a clean error, not a panic.
func TestResolveInvocation_noAlphasfile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	if err := zfs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ResolveInvocation(dir); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("ResolveInvocation() error = %v, want ErrNoAlphasfile", err)
	}
}

func TestResolveInvocation_rejectsInvalidAndEscapingWorkspaces(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	outside := t.TempDir()
	mkMarkedWorkspace(t, outside)
	outsideChild := filepath.Join(outside, "sandbox")
	mkMarkedWorkspace(t, outsideChild)

	wsDir := filepath.Join(root, WorkspacesDirName)
	mustEnsureDir(t, filepath.Join(wsDir, MainWorkspace, "var"))
	mustEnsureDir(t, filepath.Join(wsDir, ".hidden"))
	mustEnsureDir(t, filepath.Join(wsDir, "a b"))
	mustEnsureDir(t, filepath.Join(wsDir, "bad.name"))

	mustSymlink(t, outside, filepath.Join(wsDir, "evil"))
	mustSymlink(t, filepath.Join(outside, "missing"), filepath.Join(wsDir, "dangling"))
	mustSymlink(t, MainWorkspace, filepath.Join(wsDir, "alias"))
	mustSymlink(t, filepath.Join(MainWorkspace, "var"), filepath.Join(wsDir, "main_sub"))
	mustSymlink(t, outside, filepath.Join(wsDir, "poison"))

	invalidMarker := filepath.Join(root, "src", "my.repo")
	mkMarkedWorkspace(t, invalidMarker)

	mainMarker := filepath.Join(root, "elsewhere1", MainWorkspace)
	mkMarkedWorkspace(t, mainMarker)

	upperMainMarker := filepath.Join(root, "elsewhere2", "MAIN")
	mkMarkedWorkspace(t, upperMainMarker)

	poisonMarker := filepath.Join(root, "elsewhere3", "poison")
	mkMarkedWorkspace(t, poisonMarker)

	escapingMarker := filepath.Join(root, "elsewhere4", "escape")
	mustEnsureDir(t, filepath.Dir(escapingMarker))
	mustSymlink(t, outside, escapingMarker)

	escapingMarkerParent := filepath.Join(root, "elsewhere5")
	mustSymlink(t, outside, escapingMarkerParent)

	cases := map[string]struct {
		cwd         string
		wantErr     error
		wantErrText string
	}{
		"symlink escaping project": {
			cwd:     filepath.Join(wsDir, "evil"),
			wantErr: zfs.ErrPathEscape,
		},
		"subdir inside escaping symlink": {
			cwd:     filepath.Join(wsDir, "evil", "sub"),
			wantErr: zfs.ErrPathEscape,
		},
		"dangling escaping symlink": {
			cwd:     filepath.Join(wsDir, "dangling"),
			wantErr: zfs.ErrPathEscape,
		},
		"symlink alias to main": {
			cwd:     filepath.Join(wsDir, "alias"),
			wantErr: zfs.ErrDeniedPath,
		},
		"symlink into main sub": {
			cwd:     filepath.Join(wsDir, "main_sub"),
			wantErr: zfs.ErrPathEscape,
		},
		"workspaces/main": {
			cwd:     filepath.Join(wsDir, MainWorkspace),
			wantErr: ErrMainWorkspace,
		},
		"subdir of workspaces/main": {
			cwd:     filepath.Join(wsDir, MainWorkspace, "src", "app"),
			wantErr: ErrMainWorkspace,
		},
		"workspaces/MAIN": {
			cwd:         filepath.Join(wsDir, "MAIN"),
			wantErrText: "reserved",
		},
		"workspaces/Main": {
			cwd:         filepath.Join(wsDir, "Main"),
			wantErrText: "reserved",
		},
		"workspaces/.hidden": {
			cwd:         filepath.Join(wsDir, ".hidden"),
			wantErrText: "only [A-Za-z0-9_-] allowed",
		},
		"workspaces/a b": {
			cwd:         filepath.Join(wsDir, "a b"),
			wantErrText: "only [A-Za-z0-9_-] allowed",
		},
		"workspaces/bad.name": {
			cwd:         filepath.Join(wsDir, "bad.name"),
			wantErrText: "only [A-Za-z0-9_-] allowed",
		},
		"marker outside workspaces with invalid name": {
			cwd:         invalidMarker,
			wantErrText: "only [A-Za-z0-9_-] allowed",
		},
		"marker outside workspaces named main": {
			cwd:     mainMarker,
			wantErr: ErrMainWorkspace,
		},
		"marker outside workspaces named MAIN": {
			cwd:         upperMainMarker,
			wantErrText: "reserved",
		},
		"marker outside workspaces with poisoned state symlink": {
			cwd:     poisonMarker,
			wantErr: zfs.ErrPathEscape,
		},
		"marker outside workspaces escaping via symlink": {
			cwd:     escapingMarker,
			wantErr: zfs.ErrPathEscape,
		},
		"marker outside workspaces under escaping parent symlink": {
			cwd:     filepath.Join(escapingMarkerParent, "sandbox"),
			wantErr: zfs.ErrPathEscape,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, _, _, err := ResolveInvocation(c.cwd)
			assertResolveErr(t, "ResolveInvocation", c.cwd, err, c.wantErr, c.wantErrText)

			_, err = NewInvocationState(c.cwd)
			assertResolveErr(t, "NewInvocationState", c.cwd, err, c.wantErr, c.wantErrText)

			_, err = DiscoverProject(c.cwd)
			assertResolveErr(t, "DiscoverProject", c.cwd, err, c.wantErr, c.wantErrText)
		})
	}
}

func TestResolveInvocation_precedenceAndFalsePositives(t *testing.T) {
	// Project inside a parent dir named "workspaces" without an Alphasfile above it.
	projInWorkspaces := filepath.Join(t.TempDir(), WorkspacesDirName, "myproj")
	writeAlphasfile(t, projInWorkspaces)

	// Codespaces-style project literally named "main" under workspaces/ with no grandparent Alphasfile.
	projNamedMainInWorkspaces := filepath.Join(t.TempDir(), WorkspacesDirName, MainWorkspace)
	writeAlphasfile(t, projNamedMainInWorkspaces)

	// Project with conventional workspace containing a rogue Alphasfile, a
	// committed .workspace marker inside a checkout, and npm/yarn workspaces/pkg.
	root := t.TempDir()
	writeAlphasfile(t, root)
	convWS := filepath.Join(root, WorkspacesDirName, "feature")
	mkMarkedWorkspace(t, convWS)
	writeAlphasfile(t, convWS)
	nestedMarker := filepath.Join(convWS, "src", "app")
	mkMarkedWorkspace(t, nestedMarker)
	npmInRoot := filepath.Join(root, "src", "web", WorkspacesDirName, "pkg")
	mustEnsureDir(t, npmInRoot)
	npmInWS := filepath.Join(convWS, "src", "web", WorkspacesDirName, "pkg")
	mustEnsureDir(t, npmInWS)

	// Project root accidentally carrying its own .workspace marker.
	markedRoot := t.TempDir()
	writeAlphasfile(t, markedRoot)
	mkMarkedWorkspace(t, markedRoot)

	// Project with a symlinked workspaces directory (allowed).
	linkedRoot := t.TempDir()
	writeAlphasfile(t, linkedRoot)
	fastDisk := t.TempDir()
	mustSymlink(t, fastDisk, filepath.Join(linkedRoot, WorkspacesDirName))
	linkedWS := filepath.Join(linkedRoot, WorkspacesDirName, "feature")
	mkMarkedWorkspace(t, linkedWS)

	cases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"project under workspaces/myproj root": {
			cwd:            projInWorkspaces,
			wantRoot:       projInWorkspaces,
			wantWS:         MainWorkspace,
			wantInvocation: projInWorkspaces,
		},
		"project under workspaces/myproj subdir": {
			cwd:            filepath.Join(projInWorkspaces, "src", "app"),
			wantRoot:       projInWorkspaces,
			wantWS:         MainWorkspace,
			wantInvocation: projInWorkspaces,
		},
		"project under workspaces/main root without grandparent Alphasfile": {
			cwd:            projNamedMainInWorkspaces,
			wantRoot:       projNamedMainInWorkspaces,
			wantWS:         MainWorkspace,
			wantInvocation: projNamedMainInWorkspaces,
		},
		"project under workspaces/main subdir without grandparent Alphasfile": {
			cwd:            filepath.Join(projNamedMainInWorkspaces, "src", "app"),
			wantRoot:       projNamedMainInWorkspaces,
			wantWS:         MainWorkspace,
			wantInvocation: projNamedMainInWorkspaces,
		},
		"npm workspaces/pkg inside project": {
			cwd:            npmInRoot,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"npm workspaces/pkg inside conventional workspace": {
			cwd:            npmInWS,
			wantRoot:       root,
			wantWS:         "feature",
			wantInvocation: convWS,
		},
		"marker inside conventional workspace checkout": {
			cwd:            nestedMarker,
			wantRoot:       root,
			wantWS:         "feature",
			wantInvocation: convWS,
		},
		"subdir of marker inside conventional workspace checkout": {
			cwd:            filepath.Join(nestedMarker, "cmd"),
			wantRoot:       root,
			wantWS:         "feature",
			wantInvocation: convWS,
		},
		"rogue Alphasfile at workspace dir": {
			cwd:            convWS,
			wantRoot:       root,
			wantWS:         "feature",
			wantInvocation: convWS,
		},
		"rogue Alphasfile from workspace subdir": {
			cwd:            filepath.Join(convWS, "src", "other"),
			wantRoot:       root,
			wantWS:         "feature",
			wantInvocation: convWS,
		},
		"project root carrying .workspace marker": {
			cwd:            markedRoot,
			wantRoot:       markedRoot,
			wantWS:         MainWorkspace,
			wantInvocation: markedRoot,
		},
		"subdir of project root carrying .workspace marker": {
			cwd:            filepath.Join(markedRoot, "src"),
			wantRoot:       markedRoot,
			wantWS:         MainWorkspace,
			wantInvocation: markedRoot,
		},
		"symlinked workspaces directory": {
			cwd:            linkedWS,
			wantRoot:       linkedRoot,
			wantWS:         "feature",
			wantInvocation: linkedWS,
		},
		"subdir under symlinked workspaces directory": {
			cwd:            filepath.Join(linkedWS, "src", "app"),
			wantRoot:       linkedRoot,
			wantWS:         "feature",
			wantInvocation: linkedWS,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
			state, err := NewInvocationState(c.cwd)
			if err != nil {
				t.Fatalf("NewInvocationState(%q): %v", c.cwd, err)
			}
			if state.Workspace != c.wantWS || state.Dir != c.wantInvocation || state.ProjectRoot() != c.wantRoot {
				t.Fatalf("NewInvocationState(%q) = (root=%q, ws=%q, dir=%q); want (root=%q, ws=%q, dir=%q)",
					c.cwd, state.ProjectRoot(), state.Workspace, state.Dir, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}
}

func TestResolveInvocation_caseVariantWorkspacesDir(t *testing.T) {
	root := t.TempDir()
	setupCaseVariantProject(t, root)

	if sameCaseInsensitiveFS(t, root) {
		assertCaseVariantWorkspacesDir(t, root, "WORKSPACES")
		assertCaseVariantWorkspacesDir(t, root, "Workspaces")

		linkedRoot := t.TempDir()
		writeAlphasfile(t, linkedRoot)
		fastDisk := t.TempDir()
		mustSymlink(t, fastDisk, filepath.Join(linkedRoot, WorkspacesDirName))
		mkMarkedWorkspace(t, filepath.Join(linkedRoot, WorkspacesDirName, "feat"))

		wantState, err := NewInvocationState(filepath.Join(linkedRoot, WorkspacesDirName, "feat"))
		if err != nil {
			t.Fatalf("NewInvocationState(canonical linked): %v", err)
		}
		gotState, err := NewInvocationState(filepath.Join(linkedRoot, "WORKSPACES", "feat"))
		if err != nil {
			t.Fatalf("NewInvocationState(WORKSPACES linked): %v", err)
		}
		if gotState.Dir != wantState.Dir || gotState.Workspace != wantState.Workspace || gotState.FsHash != wantState.FsHash {
			t.Fatalf("linked WORKSPACES state = (Dir=%q, Workspace=%q, FsHash=%q); want (%q, %q, %q)",
				gotState.Dir, gotState.Workspace, gotState.FsHash, wantState.Dir, wantState.Workspace, wantState.FsHash)
		}
		return
	}

	unrelated := filepath.Join(root, "WORKSPACES", "unrelated")
	mustEnsureDir(t, unrelated)
	gotRoot, gotWS, gotInv, err := ResolveInvocation(unrelated)
	if err != nil {
		t.Fatalf("ResolveInvocation(unrelated WORKSPACES): %v", err)
	}
	if gotRoot != root || gotWS != MainWorkspace || gotInv != root {
		t.Fatalf("ResolveInvocation(unrelated WORKSPACES) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
			gotRoot, gotWS, gotInv, root, MainWorkspace, root)
	}

	aliasRoot := t.TempDir()
	setupCaseVariantProject(t, aliasRoot)
	mustSymlink(t, WorkspacesDirName, filepath.Join(aliasRoot, "WORKSPACES"))
	assertCaseVariantWorkspacesDir(t, aliasRoot, "WORKSPACES")
}

func TestResolveInvocation_outerWorkspaceShadowsInnerWorkspacesDir(t *testing.T) {
	outer := t.TempDir()
	writeAlphasfile(t, outer)
	outerWS := filepath.Join(outer, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, outerWS)

	subproj := filepath.Join(outerWS, "src", "subproj")
	writeAlphasfile(t, subproj)
	innerWS := filepath.Join(subproj, WorkspacesDirName, "inner")
	mkMarkedWorkspace(t, innerWS)
	innerSubdir := filepath.Join(innerWS, "cmd", "server")
	mustEnsureDir(t, innerSubdir)
	innerMain := filepath.Join(subproj, WorkspacesDirName, MainWorkspace)
	mustEnsureDir(t, innerMain)

	outerMainSub := filepath.Join(outer, WorkspacesDirName, MainWorkspace, "src", "subproj")
	writeAlphasfile(t, outerMainSub)
	outerMainInnerWS := filepath.Join(outerMainSub, WorkspacesDirName, "inner")
	mkMarkedWorkspace(t, outerMainInnerWS)

	fedParent := t.TempDir()
	writeAlphasfile(t, fedParent)
	fedChild := filepath.Join(fedParent, "child")
	writeAlphasfile(t, fedChild)
	fedChildWS := filepath.Join(fedChild, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, fedChildWS)
	fedChildWSSub := filepath.Join(fedChildWS, "src", "app")
	mustEnsureDir(t, fedChildWSSub)

	cases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"inner workspaces/inner inside outer workspace": {
			cwd:            innerWS,
			wantRoot:       outer,
			wantWS:         "feat",
			wantInvocation: outerWS,
		},
		"subdir of inner workspaces/inner inside outer workspace": {
			cwd:            innerSubdir,
			wantRoot:       outer,
			wantWS:         "feat",
			wantInvocation: outerWS,
		},
		"inner workspaces/main inside outer workspace": {
			cwd:            innerMain,
			wantRoot:       outer,
			wantWS:         "feat",
			wantInvocation: outerWS,
		},
		"federated child workspace": {
			cwd:            fedChildWS,
			wantRoot:       fedChild,
			wantWS:         "feat",
			wantInvocation: fedChildWS,
		},
		"subdir of federated child workspace": {
			cwd:            fedChildWSSub,
			wantRoot:       fedChild,
			wantWS:         "feat",
			wantInvocation: fedChildWS,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
			state, err := NewInvocationState(c.cwd)
			if err != nil {
				t.Fatalf("NewInvocationState(%q): %v", c.cwd, err)
			}
			if state.Workspace != c.wantWS || state.Dir != c.wantInvocation || state.ProjectRoot() != c.wantRoot {
				t.Fatalf("NewInvocationState(%q) = (root=%q, ws=%q, dir=%q); want (root=%q, ws=%q, dir=%q)",
					c.cwd, state.ProjectRoot(), state.Workspace, state.Dir, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}

	if _, _, _, err := ResolveInvocation(outerMainInnerWS); !errors.Is(err, ErrMainWorkspace) {
		t.Fatalf("ResolveInvocation(outer workspaces/main/.../workspaces/inner) = %v, want ErrMainWorkspace", err)
	}
}

func TestResolveInvocation_ignoresNonFileMarkers(t *testing.T) {
	// Only an Alphasfile directory (no real file anywhere above).
	dirOnlyRoot := t.TempDir()
	mustEnsureDir(t, filepath.Join(dirOnlyRoot, AlphasfileName))

	// Real ancestor Alphasfile with non-file Alphasfile and .workspace entries below.
	root := t.TempDir()
	writeAlphasfile(t, root)

	subWithAFDir := filepath.Join(root, "sub_af_dir")
	mustEnsureDir(t, filepath.Join(subWithAFDir, AlphasfileName))

	targetDir := filepath.Join(t.TempDir(), "target_dir")
	mustEnsureDir(t, targetDir)
	subWithAFSymlinkDir := filepath.Join(root, "sub_af_link_dir")
	mustEnsureDir(t, subWithAFSymlinkDir)
	mustSymlink(t, targetDir, filepath.Join(subWithAFSymlinkDir, AlphasfileName))

	targetFile := filepath.Join(t.TempDir(), "Alphasfile.real")
	if err := zfs.AtomicWrite(targetFile, []byte("\n")); err != nil {
		t.Fatal(err)
	}
	subWithAFSymlinkFile := filepath.Join(root, "sub_af_link_file")
	mustEnsureDir(t, subWithAFSymlinkFile)
	mustSymlink(t, targetFile, filepath.Join(subWithAFSymlinkFile, AlphasfileName))

	subWithBrokenAFLink := filepath.Join(root, "sub_af_broken_link")
	mustEnsureDir(t, subWithBrokenAFLink)
	mustSymlink(t, filepath.Join(root, "does-not-exist"), filepath.Join(subWithBrokenAFLink, AlphasfileName))

	targetFIFO := filepath.Join(t.TempDir(), "target.fifo")
	mustMkfifo(t, targetFIFO)

	subWithAFFIFO := filepath.Join(root, "sub_af_fifo")
	mustEnsureDir(t, subWithAFFIFO)
	mustMkfifo(t, filepath.Join(subWithAFFIFO, AlphasfileName))

	subWithAFLinkFIFO := filepath.Join(root, "sub_af_link_fifo")
	mustEnsureDir(t, subWithAFLinkFIFO)
	mustSymlink(t, targetFIFO, filepath.Join(subWithAFLinkFIFO, AlphasfileName))

	// A directory named Alphasfile/ above workspaces/myproj must NOT make
	// myproj look like a named workspace of the bogus grandparent.
	bogusParent := t.TempDir()
	mustEnsureDir(t, filepath.Join(bogusParent, AlphasfileName))
	projUnderBogus := filepath.Join(bogusParent, WorkspacesDirName, "myproj")
	writeAlphasfile(t, projUnderBogus)

	// A directory, symlink-to-dir, broken symlink, or FIFO named .workspace
	// must NOT act as a workspace boundary.
	subWithWSDir := filepath.Join(root, "src", "ide_proj")
	mustEnsureDir(t, filepath.Join(subWithWSDir, WorkspaceMarker))

	subWithWSLinkDir := filepath.Join(root, "src", "ide_link_proj")
	mustEnsureDir(t, subWithWSLinkDir)
	mustSymlink(t, targetDir, filepath.Join(subWithWSLinkDir, WorkspaceMarker))

	subWithBrokenWSLink := filepath.Join(root, "src", "ide_broken_ws_link")
	mustEnsureDir(t, subWithBrokenWSLink)
	mustSymlink(t, filepath.Join(root, "does-not-exist"), filepath.Join(subWithBrokenWSLink, WorkspaceMarker))

	subWithWSFIFO := filepath.Join(root, "src", "ide_ws_fifo")
	mustEnsureDir(t, subWithWSFIFO)
	mustMkfifo(t, filepath.Join(subWithWSFIFO, WorkspaceMarker))

	subWithWSLinkFIFO := filepath.Join(root, "src", "ide_ws_link_fifo")
	mustEnsureDir(t, subWithWSLinkFIFO)
	mustSymlink(t, targetFIFO, filepath.Join(subWithWSLinkFIFO, WorkspaceMarker))

	// A directory named Alphasfile/ alongside a real .workspace file must NOT
	// suppress the real .workspace marker.
	markedWithAFDir := filepath.Join(root, "elsewhere", "sandbox")
	mkMarkedWorkspace(t, markedWithAFDir)
	mustEnsureDir(t, filepath.Join(markedWithAFDir, AlphasfileName))

	// Passing a regular file as cwd triggers ENOTDIR on Stat(file/Alphasfile);
	// ResolveInvocation must walk up instead of adopting the file as root.
	regularFile := filepath.Join(root, "README.md")
	if err := zfs.AtomicWrite(regularFile, []byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := ResolveInvocation(dirOnlyRoot); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("ResolveInvocation(Alphasfile dir only) = %v, want ErrNoAlphasfile", err)
	}

	cases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"Alphasfile directory walks up to real ancestor": {
			cwd:            subWithAFDir,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"Alphasfile symlink-to-dir walks up to real ancestor": {
			cwd:            subWithAFSymlinkDir,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"Alphasfile symlink-to-file is accepted": {
			cwd:            subWithAFSymlinkFile,
			wantRoot:       subWithAFSymlinkFile,
			wantWS:         MainWorkspace,
			wantInvocation: subWithAFSymlinkFile,
		},
		"Alphasfile broken symlink walks up to real ancestor": {
			cwd:            subWithBrokenAFLink,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"Alphasfile FIFO walks up to real ancestor": {
			cwd:            subWithAFFIFO,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"Alphasfile symlink-to-FIFO walks up to real ancestor": {
			cwd:            subWithAFLinkFIFO,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"grandparent Alphasfile directory does not hijack workspaces/myproj": {
			cwd:            projUnderBogus,
			wantRoot:       projUnderBogus,
			wantWS:         MainWorkspace,
			wantInvocation: projUnderBogus,
		},
		".workspace directory is ignored": {
			cwd:            subWithWSDir,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		".workspace symlink-to-dir is ignored": {
			cwd:            subWithWSLinkDir,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		".workspace broken symlink is ignored": {
			cwd:            subWithBrokenWSLink,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		".workspace FIFO is ignored": {
			cwd:            subWithWSFIFO,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		".workspace symlink-to-FIFO is ignored": {
			cwd:            subWithWSLinkFIFO,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
		"Alphasfile directory does not mask real .workspace marker": {
			cwd:            markedWithAFDir,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: markedWithAFDir,
		},
		"regular file cwd walks up to project root": {
			cwd:            regularFile,
			wantRoot:       root,
			wantWS:         MainWorkspace,
			wantInvocation: root,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}
}

func TestResolveInvocation_markerBoundaryPrecedence(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)

	outerMarker := filepath.Join(root, "elsewhere", "sandbox")
	mkMarkedWorkspace(t, outerMarker)

	// Nested .workspace markers inside a marker workspace checkout.
	nestedMarker := filepath.Join(outerMarker, "src", "app")
	mkMarkedWorkspace(t, nestedMarker)
	nestedMarkerSub := filepath.Join(nestedMarker, "cmd")
	mustEnsureDir(t, nestedMarkerSub)

	nestedInvalidMarker := filepath.Join(outerMarker, "src", "my.app")
	mkMarkedWorkspace(t, nestedInvalidMarker)

	nestedMainMarker := filepath.Join(outerMarker, "src", MainWorkspace)
	mkMarkedWorkspace(t, nestedMainMarker)

	// Inner subproject with its own Alphasfile and conventional workspaces/
	// inside an outer marker workspace.
	subproj := filepath.Join(outerMarker, "src", "subproj")
	writeAlphasfile(t, subproj)
	innerConvWS := filepath.Join(subproj, WorkspacesDirName, "inner")
	mkMarkedWorkspace(t, innerConvWS)
	innerConvSub := filepath.Join(innerConvWS, "cmd")
	mustEnsureDir(t, innerConvSub)
	innerConvMain := filepath.Join(subproj, WorkspacesDirName, MainWorkspace)
	mustEnsureDir(t, innerConvMain)
	innerMarkerUnderBuriedAF := filepath.Join(subproj, "nested", "deep")
	mkMarkedWorkspace(t, innerMarkerUnderBuriedAF)

	// Stray .workspace strictly above all Alphasfiles must not clobber workspaces below.
	strayOuter := t.TempDir()
	mkMarkedWorkspace(t, strayOuter)
	strayProj := filepath.Join(strayOuter, "proj")
	writeAlphasfile(t, strayProj)
	strayConvWS := filepath.Join(strayProj, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, strayConvWS)
	strayMarkerWS := filepath.Join(strayProj, "elsewhere", "ws")
	mkMarkedWorkspace(t, strayMarkerWS)
	strayMainSub := filepath.Join(strayProj, "src")
	mustEnsureDir(t, strayMainSub)

	// Federation parent + child where the child owns a marker workspace.
	fedParent := t.TempDir()
	writeAlphasfile(t, fedParent)
	fedChild := filepath.Join(fedParent, "child")
	writeAlphasfile(t, fedChild)
	fedChildMarker := filepath.Join(fedChild, "elsewhere", "sandbox")
	mkMarkedWorkspace(t, fedChildMarker)
	fedChildMarkerSub := filepath.Join(fedChildMarker, "src", "app")
	mustEnsureDir(t, fedChildMarkerSub)

	cases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"nested .workspace inside outer marker workspace": {
			cwd:            nestedMarker,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"subdir of nested .workspace inside outer marker workspace": {
			cwd:            nestedMarkerSub,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"nested invalid-name .workspace inside outer marker workspace": {
			cwd:            nestedInvalidMarker,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"nested main-named .workspace inside outer marker workspace": {
			cwd:            nestedMainMarker,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"inner workspaces/inner inside outer marker workspace": {
			cwd:            innerConvWS,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"subdir of inner workspaces/inner inside outer marker workspace": {
			cwd:            innerConvSub,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"inner workspaces/main inside outer marker workspace": {
			cwd:            innerConvMain,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"inner .workspace under buried Alphasfile inside outer marker workspace": {
			cwd:            innerMarkerUnderBuriedAF,
			wantRoot:       root,
			wantWS:         "sandbox",
			wantInvocation: outerMarker,
		},
		"stray .workspace above project does not clobber conventional workspace": {
			cwd:            strayConvWS,
			wantRoot:       strayProj,
			wantWS:         "feat",
			wantInvocation: strayConvWS,
		},
		"stray .workspace above project does not clobber marker workspace": {
			cwd:            strayMarkerWS,
			wantRoot:       strayProj,
			wantWS:         "ws",
			wantInvocation: strayMarkerWS,
		},
		"stray .workspace above project does not clobber main": {
			cwd:            strayMainSub,
			wantRoot:       strayProj,
			wantWS:         MainWorkspace,
			wantInvocation: strayProj,
		},
		"federated child marker workspace": {
			cwd:            fedChildMarker,
			wantRoot:       fedChild,
			wantWS:         "sandbox",
			wantInvocation: fedChildMarker,
		},
		"subdir of federated child marker workspace": {
			cwd:            fedChildMarkerSub,
			wantRoot:       fedChild,
			wantWS:         "sandbox",
			wantInvocation: fedChildMarker,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}
}

func TestResolveInvocation_symlinkResolution(t *testing.T) {
	base, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting: %v", err)
	}

	proj := filepath.Join(base, "proj")
	writeAlphasfile(t, proj)
	projSub := filepath.Join(proj, "src", "app")
	mustEnsureDir(t, projSub)

	featWS := filepath.Join(proj, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, featWS)
	featSub := filepath.Join(featWS, "src", "app")
	mustEnsureDir(t, featSub)
	featBuried := filepath.Join(featWS, "src", "buried")
	writeAlphasfile(t, featBuried)
	featNestedMarker := filepath.Join(featWS, "src", "nested_marked")
	mkMarkedWorkspace(t, featNestedMarker)

	mainWS := filepath.Join(proj, WorkspacesDirName, MainWorkspace)
	mustEnsureDir(t, mainWS)
	mainBuried := filepath.Join(mainWS, "src", "buried")
	writeAlphasfile(t, mainBuried)

	sandboxWS := filepath.Join(proj, "elsewhere", "sandbox")
	mkMarkedWorkspace(t, sandboxWS)

	// Separate project where workspaces/main also carries a stray .workspace file.
	markedMainProj := filepath.Join(base, "marked-main-proj")
	writeAlphasfile(t, markedMainProj)
	markedMainWS := filepath.Join(markedMainProj, WorkspacesDirName, MainWorkspace)
	mkMarkedWorkspace(t, markedMainWS)
	internalMarkedMainAlias := filepath.Join(markedMainProj, "current")
	mustSymlink(t, markedMainWS, internalMarkedMainAlias)
	internalMarkedMainDotAlias := filepath.Join(markedMainProj, "feat.link")
	mustSymlink(t, markedMainWS, internalMarkedMainDotAlias)

	// Separate project whose workspaces/ is symlinked to an in-project storage dir.
	inProjLinkedWSRoot := filepath.Join(base, "inproj-linked-ws")
	writeAlphasfile(t, inProjLinkedWSRoot)
	inProjStorageWS := filepath.Join(inProjLinkedWSRoot, "storage", "ws")
	mustEnsureDir(t, inProjStorageWS)
	mustSymlink(t, inProjStorageWS, filepath.Join(inProjLinkedWSRoot, WorkspacesDirName))
	inProjLinkedFeat := filepath.Join(inProjLinkedWSRoot, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, inProjLinkedFeat)

	// External symlinks (Gap 3a & 3b).
	outside := filepath.Join(base, "outside")
	mustEnsureDir(t, outside)
	extSubLink := filepath.Join(outside, "sub-link")
	mustSymlink(t, projSub, extSubLink)
	extFeatLink := filepath.Join(outside, "feat-link")
	mustSymlink(t, featWS, extFeatLink)
	extFeatSubLink := filepath.Join(outside, "feat-sub-link")
	mustSymlink(t, featSub, extFeatSubLink)
	extBuriedLink := filepath.Join(outside, "buried-link")
	mustSymlink(t, featBuried, extBuriedLink)
	extMainWSLink := filepath.Join(outside, "main-ws-link")
	mustSymlink(t, mainWS, extMainWSLink)
	extMainBuriedLink := filepath.Join(outside, "main-buried-link")
	mustSymlink(t, mainBuried, extMainBuriedLink)
	extNoProjTarget := filepath.Join(outside, "no-proj-target")
	mustEnsureDir(t, extNoProjTarget)
	extNoProjLink := filepath.Join(outside, "no-proj-link")
	mustSymlink(t, extNoProjTarget, extNoProjLink)

	// Internal symlinks (Gap 3b & 3c).
	intCurrent := filepath.Join(proj, "current")
	mustSymlink(t, featWS, intCurrent)
	intDotLink := filepath.Join(proj, "feat.link")
	mustSymlink(t, featWS, intDotLink)
	intMainNamedLink := filepath.Join(proj, MainWorkspace)
	mustSymlink(t, featWS, intMainNamedLink)
	convSiblingAlias := filepath.Join(proj, WorkspacesDirName, "alias")
	mustSymlink(t, "feat", convSiblingAlias)
	intAliasSandbox := filepath.Join(proj, "alias-sandbox")
	mustSymlink(t, sandboxWS, intAliasSandbox)
	intBuriedLink := filepath.Join(proj, "buried-link")
	mustSymlink(t, featBuried, intBuriedLink)
	intNestedMarkerLink := filepath.Join(proj, "nested-marker-link")
	mustSymlink(t, featNestedMarker, intNestedMarkerLink)
	intMainLink := filepath.Join(proj, "main-link")
	mustSymlink(t, mainWS, intMainLink)
	intMainBuriedLink := filepath.Join(proj, "main-buried-link")
	mustSymlink(t, mainBuried, intMainBuriedLink)

	// Symlinked external service checkout inside main (no Alphasfile in target):
	// must still resolve to the enclosing project root.
	extSvcRepo := filepath.Join(outside, "ext-svc")
	mustEnsureDir(t, extSvcRepo)
	inProjExtSvc := filepath.Join(proj, "src", "ext-svc")
	mustSymlink(t, extSvcRepo, inProjExtSvc)

	// Symlinked project root with a marker workspace must preserve lexical Dir
	// so LegacyFsHash stays populated.
	linkProj := filepath.Join(base, "link-proj")
	mustSymlink(t, proj, linkProj)
	linkSandboxWS := filepath.Join(linkProj, "elsewhere", "sandbox")

	okCases := map[string]struct {
		cwd            string
		wantRoot       string
		wantWS         string
		wantInvocation string
	}{
		"external symlink to project subdir": {
			cwd:            extSubLink,
			wantRoot:       proj,
			wantWS:         MainWorkspace,
			wantInvocation: proj,
		},
		"external symlink to named workspace": {
			cwd:            extFeatLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"external symlink to named workspace subdir": {
			cwd:            extFeatSubLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"external symlink to buried Alphasfile inside named workspace": {
			cwd:            extBuriedLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"internal symlink to buried Alphasfile inside named workspace": {
			cwd:            intBuriedLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"internal symlink aliasing conventional workspace": {
			cwd:            intCurrent,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"subdir under internal symlink aliasing conventional workspace": {
			cwd:            filepath.Join(intCurrent, "src", "app"),
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"internal dot-named symlink aliasing conventional workspace": {
			cwd:            intDotLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"subdir under internal dot-named symlink aliasing conventional workspace": {
			cwd:            filepath.Join(intDotLink, "src", "app"),
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"internal main-named symlink aliasing conventional workspace": {
			cwd:            intMainNamedLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"conventional workspaces/alias symlink to sibling named workspace": {
			cwd:            convSiblingAlias,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"subdir under conventional workspaces/alias symlink to sibling named workspace": {
			cwd:            filepath.Join(convSiblingAlias, "src", "app"),
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"in-project symlinked workspaces dir preserves lexical path": {
			cwd:            inProjLinkedFeat,
			wantRoot:       inProjLinkedWSRoot,
			wantWS:         "feat",
			wantInvocation: inProjLinkedFeat,
		},
		"internal symlink aliasing marker workspace": {
			cwd:            intAliasSandbox,
			wantRoot:       proj,
			wantWS:         "sandbox",
			wantInvocation: sandboxWS,
		},
		"internal symlink to nested .workspace inside conventional workspace": {
			cwd:            intNestedMarkerLink,
			wantRoot:       proj,
			wantWS:         "feat",
			wantInvocation: featWS,
		},
		"symlinked external service checkout stays in main project": {
			cwd:            inProjExtSvc,
			wantRoot:       proj,
			wantWS:         MainWorkspace,
			wantInvocation: proj,
		},
		"marker workspace via symlinked project root preserves lexical path": {
			cwd:            linkSandboxWS,
			wantRoot:       linkProj,
			wantWS:         "sandbox",
			wantInvocation: linkSandboxWS,
		},
	}

	for hint, c := range okCases {
		t.Run(hint, func(t *testing.T) {
			gotRoot, gotWS, gotInv, err := ResolveInvocation(c.cwd)
			if err != nil {
				t.Fatalf("ResolveInvocation(%q): %v", c.cwd, err)
			}
			if gotRoot != c.wantRoot || gotWS != c.wantWS || gotInv != c.wantInvocation {
				t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=%q, inv=%q)",
					c.cwd, gotRoot, gotWS, gotInv, c.wantRoot, c.wantWS, c.wantInvocation)
			}
		})
	}

	errCases := map[string]struct {
		cwd         string
		wantErr     error
		wantErrText string
	}{
		"external symlink to workspaces/main": {
			cwd:     extMainWSLink,
			wantErr: ErrMainWorkspace,
		},
		"external symlink to buried Alphasfile under workspaces/main": {
			cwd:     extMainBuriedLink,
			wantErr: ErrMainWorkspace,
		},
		"internal symlink to workspaces/main": {
			cwd:     intMainLink,
			wantErr: ErrMainWorkspace,
		},
		"internal symlink to buried Alphasfile under workspaces/main": {
			cwd:     intMainBuriedLink,
			wantErr: ErrMainWorkspace,
		},
		"internal symlink to marked workspaces/main": {
			cwd:     internalMarkedMainAlias,
			wantErr: ErrMainWorkspace,
		},
		"internal dot-named symlink to marked workspaces/main": {
			cwd:     internalMarkedMainDotAlias,
			wantErr: ErrMainWorkspace,
		},
		"external symlink outside any project reports lexical path": {
			cwd:         extNoProjLink,
			wantErr:     ErrNoAlphasfile,
			wantErrText: extNoProjLink,
		},
	}

	for hint, c := range errCases {
		t.Run(hint, func(t *testing.T) {
			_, _, _, err := ResolveInvocation(c.cwd)
			assertResolveErr(t, "ResolveInvocation", c.cwd, err, c.wantErr, c.wantErrText)
		})
	}

	t.Run("marker workspace via symlinked project root keeps LegacyFsHash", func(t *testing.T) {
		realState, err := NewInvocationState(sandboxWS)
		if err != nil {
			t.Fatalf("NewInvocationState(sandboxWS): %v", err)
		}
		linkState, err := NewInvocationState(linkSandboxWS)
		if err != nil {
			t.Fatalf("NewInvocationState(linkSandboxWS): %v", err)
		}
		if linkState.FsHash != realState.FsHash {
			t.Errorf("FsHash mismatch: link=%q real=%q", linkState.FsHash, realState.FsHash)
		}
		if wantLegacy := shortSum([]byte(linkSandboxWS)); linkState.LegacyFsHash() != wantLegacy {
			t.Errorf("LegacyFsHash() = %q, want %q", linkState.LegacyFsHash(), wantLegacy)
		}
	})

	t.Run("in-project symlinked workspaces dir keeps LegacyFsHash", func(t *testing.T) {
		state, err := NewInvocationState(inProjLinkedFeat)
		if err != nil {
			t.Fatalf("NewInvocationState(inProjLinkedFeat): %v", err)
		}
		realFeat := filepath.Join(inProjStorageWS, "feat")
		if wantHash := shortSum([]byte(realFeat)); state.FsHash != wantHash {
			t.Errorf("FsHash = %q, want %q", state.FsHash, wantHash)
		}
		if wantLegacy := shortSum([]byte(inProjLinkedFeat)); state.LegacyFsHash() != wantLegacy {
			t.Errorf("LegacyFsHash() = %q, want %q", state.LegacyFsHash(), wantLegacy)
		}
	})
}

func TestInvocationState_OwnsService(t *testing.T) {
	cases := map[string]struct {
		inv  *InvocationState
		svc  string
		want bool
	}{
		"nil receiver": {
			inv:  nil,
			svc:  "api",
			want: false,
		},
		"main": {
			inv:  &InvocationState{Workspace: MainWorkspace},
			svc:  "api",
			want: false,
		},
		"MAIN uppercase": {
			inv:  &InvocationState{Workspace: "MAIN"},
			svc:  "api",
			want: false,
		},
		"Main mixed case with OwnedServices": {
			inv:  &InvocationState{Workspace: "Main", OwnedServices: map[string]bool{"api": true}},
			svc:  "api",
			want: false,
		},
		"empty workspace nil OwnedServices": {
			inv:  &InvocationState{Workspace: ""},
			svc:  "api",
			want: true,
		},
		"empty workspace explicit owned": {
			inv:  &InvocationState{Workspace: "", OwnedServices: map[string]bool{"api": true}},
			svc:  "api",
			want: true,
		},
		"empty workspace explicit unowned": {
			inv:  &InvocationState{Workspace: "", OwnedServices: map[string]bool{"api": true}},
			svc:  "db",
			want: false,
		},
		"named workspace nil OwnedServices": {
			inv:  &InvocationState{Workspace: "feature"},
			svc:  "api",
			want: true,
		},
		"named workspace explicit owned": {
			inv:  &InvocationState{Workspace: "feature", OwnedServices: map[string]bool{"api": true}},
			svc:  "api",
			want: true,
		},
		"named workspace explicit unowned": {
			inv:  &InvocationState{Workspace: "feature", OwnedServices: map[string]bool{"api": true}},
			svc:  "db",
			want: false,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := c.inv.OwnsService(c.svc); got != c.want {
				t.Errorf("OwnsService(%q) = %v, want %v", c.svc, got, c.want)
			}
		})
	}
}

func TestScanOwnedServices_mainCaseVariants(t *testing.T) {
	stateDir := t.TempDir()
	svcDir := filepath.Join(stateDir, "src", "api")
	mustEnsureDir(t, svcDir)
	if err := zfs.AtomicWrite(filepath.Join(svcDir, ".git"), []byte("gitdir: ../repo\n")); err != nil {
		t.Fatal(err)
	}

	for _, ws := range []string{"", MainWorkspace, "Main", "MAIN", "mAiN"} {
		if got := scanOwnedServices(stateDir, ws); got != nil {
			t.Errorf("scanOwnedServices(%q) = %v, want nil", ws, got)
		}
	}
	got := scanOwnedServices(stateDir, "feature")
	if !got["api"] {
		t.Errorf("scanOwnedServices(feature) = %v, want api=true", got)
	}
}

func TestInvocationState_ConfinedStatePath(t *testing.T) {
	stateDir := t.TempDir()
	outside := t.TempDir()

	mustEnsureDir(t, filepath.Join(stateDir, "src"))
	mustEnsureDir(t, filepath.Join(stateDir, "etc"))
	mustEnsureDir(t, filepath.Join(stateDir, "var"))

	mustSymlink(t, outside, filepath.Join(stateDir, "bin"))
	mustSymlink(t, outside, filepath.Join(stateDir, "src", "escape"))
	mustSymlink(t, outside, filepath.Join(stateDir, "etc", "escape"))
	mustSymlink(t, outside, filepath.Join(stateDir, "var", "escape"))

	inv := &InvocationState{StateDir: stateDir}

	cases := map[string]struct {
		inv         *InvocationState
		parts       []string
		wantRel     string
		wantErr     error
		wantErrText string
	}{
		"nil receiver": {
			inv:         nil,
			parts:       []string{"bin"},
			wantErrText: "state directory is empty",
		},
		"empty StateDir": {
			inv:         &InvocationState{StateDir: "   "},
			parts:       []string{"bin"},
			wantErrText: "state directory is empty",
		},
		"valid nested src path": {
			inv:     inv,
			parts:   []string{"src", "payments/db"},
			wantRel: filepath.Join("src", "payments", "db"),
		},
		"valid etc path": {
			inv:     inv,
			parts:   []string{"etc", "api"},
			wantRel: filepath.Join("etc", "api"),
		},
		"empty parts": {
			inv:     inv,
			parts:   nil,
			wantErr: zfs.ErrEmptyPath,
		},
		"absolute part": {
			inv:     inv,
			parts:   []string{"/etc/passwd"},
			wantErr: zfs.ErrAbsolutePath,
		},
		"absolute nested part": {
			inv:     inv,
			parts:   []string{"src", "/etc/passwd"},
			wantErr: zfs.ErrAbsolutePath,
		},
		"dotdot escape": {
			inv:     inv,
			parts:   []string{"..", "outside"},
			wantErr: zfs.ErrPathEscape,
		},
		"nested dotdot escape": {
			inv:     inv,
			parts:   []string{"src", "..", "..", "outside"},
			wantErr: zfs.ErrPathEscape,
		},
		"current dir rejected by strict descendant": {
			inv:     inv,
			parts:   []string{"."},
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked bin escapes": {
			inv:     inv,
			parts:   []string{"bin"},
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked src/escape": {
			inv:     inv,
			parts:   []string{"src", "escape"},
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked etc/escape": {
			inv:     inv,
			parts:   []string{"etc", "escape"},
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked var/escape": {
			inv:     inv,
			parts:   []string{"var", "escape"},
			wantErr: zfs.ErrPathEscape,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := c.inv.ConfinedStatePath(c.parts...)
			if c.wantErr != nil || c.wantErrText != "" {
				assertResolveErr(t, "ConfinedStatePath", strings.Join(c.parts, "/"), err, c.wantErr, c.wantErrText)
				return
			}
			if err != nil {
				t.Fatalf("ConfinedStatePath(%q): %v", c.parts, err)
			}
			want := filepath.Join(stateDir, c.wantRel)
			if got.String() != want {
				t.Errorf("ConfinedStatePath(%q) = %q, want %q", c.parts, got.String(), want)
			}
		})
	}

	// Symlinked src itself escaping StateDir.
	srcEscState := t.TempDir()
	mustSymlink(t, outside, filepath.Join(srcEscState, "src"))
	srcEscInv := &InvocationState{StateDir: srcEscState}
	if _, err := srcEscInv.ConfinedStatePath("src", "app"); !errors.Is(err, zfs.ErrPathEscape) {
		t.Fatalf("ConfinedStatePath(src -> outside) = %v, want ErrPathEscape", err)
	}
}

func TestInvocationState_ConfinedCheckoutPath(t *testing.T) {
	stateDir := t.TempDir()
	outside := t.TempDir()
	mustEnsureDir(t, filepath.Join(stateDir, "src"))
	mustEnsureDir(t, filepath.Join(stateDir, "var"))

	mustSymlink(t, outside, filepath.Join(stateDir, "src", "escape"))
	mustSymlink(t, filepath.FromSlash("../var"), filepath.Join(stateDir, "src", "to_var"))
	mustSymlink(t, filepath.FromSlash("../var"), filepath.Join(stateDir, "src", "payments_esc"))

	inv := &InvocationState{StateDir: stateDir}

	cases := map[string]struct {
		inv         *InvocationState
		svc         string
		wantErr     error
		wantErrText string
	}{
		"nil receiver": {
			inv:         nil,
			svc:         "app",
			wantErrText: "state directory is empty",
		},
		"empty StateDir": {
			inv:         &InvocationState{},
			svc:         "app",
			wantErrText: "state directory is empty",
		},
		"valid simple service": {
			inv: inv,
			svc: "app",
		},
		"valid nested service": {
			inv: inv,
			svc: "payments/db",
		},
		"empty service": {
			inv:     inv,
			svc:     "",
			wantErr: zfs.ErrEmptyPath,
		},
		"dot service": {
			inv:     inv,
			svc:     ".",
			wantErr: zfs.ErrPathEscape,
		},
		"absolute service": {
			inv:     inv,
			svc:     "/etc/passwd",
			wantErr: zfs.ErrAbsolutePath,
		},
		"dotdot escape to sibling var": {
			inv:     inv,
			svc:     "../var",
			wantErr: zfs.ErrPathEscape,
		},
		"nested dotdot escape": {
			inv:     inv,
			svc:     "payments/../../var",
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked src/app to outside": {
			inv:     inv,
			svc:     "escape",
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked src/app to ../var": {
			inv:     inv,
			svc:     "to_var",
			wantErr: zfs.ErrPathEscape,
		},
		"symlinked nested parent to ../var": {
			inv:     inv,
			svc:     "payments_esc/db",
			wantErr: zfs.ErrPathEscape,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := c.inv.ConfinedCheckoutPath(c.svc)
			if c.wantErr != nil || c.wantErrText != "" {
				assertResolveErr(t, "ConfinedCheckoutPath", c.svc, err, c.wantErr, c.wantErrText)
				return
			}
			if err != nil {
				t.Fatalf("ConfinedCheckoutPath(%q): %v", c.svc, err)
			}
			if want := c.inv.CheckoutPath(c.svc); got.String() != want {
				t.Errorf("ConfinedCheckoutPath(%q) = %q, want %q", c.svc, got.String(), want)
			}
		})
	}

	// Symlinked src -> outside rejects every checkout.
	srcEscState := t.TempDir()
	mustSymlink(t, outside, filepath.Join(srcEscState, "src"))
	srcEscInv := &InvocationState{StateDir: srcEscState}
	if _, err := srcEscInv.ConfinedCheckoutPath("app"); !errors.Is(err, zfs.ErrPathEscape) {
		t.Fatalf("ConfinedCheckoutPath(src -> outside) = %v, want ErrPathEscape", err)
	}
}

func TestInvocationState_ProjectRoot(t *testing.T) {
	cases := map[string]struct {
		inv  *InvocationState
		want string
	}{
		"nil receiver": {
			inv:  nil,
			want: "",
		},
		"empty StateDir": {
			inv:  &InvocationState{},
			want: "",
		},
		"whitespace StateDir": {
			inv:  &InvocationState{StateDir: "   "},
			want: "",
		},
		"normal StateDir": {
			inv:  &InvocationState{StateDir: filepath.FromSlash("/proj/workspaces/feat")},
			want: filepath.FromSlash("/proj"),
		},
		"trailing slash": {
			inv:  &InvocationState{StateDir: filepath.FromSlash("/proj/workspaces/feat/")},
			want: filepath.FromSlash("/proj"),
		},
		"multiple trailing slashes": {
			inv:  &InvocationState{StateDir: filepath.FromSlash("/proj/workspaces/feat///")},
			want: filepath.FromSlash("/proj"),
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := c.inv.ProjectRoot(); got != c.want {
				t.Errorf("ProjectRoot() = %q, want %q", got, c.want)
			}
		})
	}

	assertProjectPanics(t, "empty StateDir", &InvocationState{})
	assertProjectPanics(t, "whitespace StateDir", &InvocationState{StateDir: "   "})
	assertProjectPanics(t, "nil receiver", nil)
}

func TestInvocationState_SocketPaths_symlinkCanonicalization(t *testing.T) {
	base, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting: %v", err)
	}
	realRoot := filepath.Join(base, "real-project")
	writeAlphasfile(t, realRoot)
	realWS := filepath.Join(realRoot, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, realWS)

	linkRoot := filepath.Join(base, "link-project")
	mustSymlink(t, realRoot, linkRoot)
	linkWS := filepath.Join(linkRoot, WorkspacesDirName, "feat")

	invReal, err := NewInvocationState(realRoot)
	if err != nil {
		t.Fatalf("NewInvocationState(realRoot): %v", err)
	}
	invLink, err := NewInvocationState(linkRoot)
	if err != nil {
		t.Fatalf("NewInvocationState(linkRoot): %v", err)
	}
	if invReal.FsHash != invLink.FsHash {
		t.Fatalf("FsHash mismatch: real=%q link=%q", invReal.FsHash, invLink.FsHash)
	}
	if invReal.SocketPath() != invLink.SocketPath() {
		t.Fatalf("SocketPath mismatch: real=%q link=%q", invReal.SocketPath(), invLink.SocketPath())
	}
	if got := invReal.LegacySocketPath(); got != "" {
		t.Errorf("realRoot LegacySocketPath() = %q, want empty", got)
	}
	if got := invReal.LegacyFsHash(); got != "" {
		t.Errorf("realRoot LegacyFsHash() = %q, want empty", got)
	}
	wantLegacyHash := shortSum([]byte(linkRoot))
	if got := invLink.LegacyFsHash(); got != wantLegacyHash {
		t.Errorf("linkRoot LegacyFsHash() = %q, want %q", got, wantLegacyHash)
	}
	wantLegacy := filepath.Join(zfs.SystemTempDir(), "zordon-"+wantLegacyHash, "alpha.sock")
	if got := invLink.LegacySocketPath(); got != wantLegacy {
		t.Errorf("linkRoot LegacySocketPath() = %q, want %q", got, wantLegacy)
	}
	if paths := invReal.SocketPaths(); len(paths) != 1 || paths[0] != invReal.SocketPath() {
		t.Errorf("realRoot SocketPaths() = %v, want [%s]", paths, invReal.SocketPath())
	}
	if paths := invLink.SocketPaths(); len(paths) != 2 || paths[0] != invLink.SocketPath() || paths[1] != wantLegacy {
		t.Errorf("linkRoot SocketPaths() = %v, want [%s %s]", paths, invLink.SocketPath(), wantLegacy)
	}

	wsReal, err := NewInvocationState(realWS)
	if err != nil {
		t.Fatalf("NewInvocationState(realWS): %v", err)
	}
	wsLink, err := NewInvocationState(linkWS)
	if err != nil {
		t.Fatalf("NewInvocationState(linkWS): %v", err)
	}
	if wsReal.FsHash != wsLink.FsHash || wsReal.SocketPath() != wsLink.SocketPath() {
		t.Fatalf("workspace canonical mismatch: real=(%q,%q) link=(%q,%q)", wsReal.FsHash, wsReal.SocketPath(), wsLink.FsHash, wsLink.SocketPath())
	}
	if wsLink.LegacySocketPath() == "" || wsLink.LegacySocketPath() == wsLink.SocketPath() {
		t.Errorf("workspace link LegacySocketPath() = %q, want distinct non-empty path", wsLink.LegacySocketPath())
	}

	atReal, err := NewInvocationStateAt(realRoot)
	if err != nil {
		t.Fatalf("NewInvocationStateAt(realRoot): %v", err)
	}
	atLink, err := NewInvocationStateAt(linkRoot)
	if err != nil {
		t.Fatalf("NewInvocationStateAt(linkRoot): %v", err)
	}
	if atReal.SocketPath() != atLink.SocketPath() {
		t.Errorf("NewInvocationStateAt SocketPath mismatch: real=%q link=%q", atReal.SocketPath(), atLink.SocketPath())
	}
	if atLink.LegacySocketPath() != wantLegacy {
		t.Errorf("NewInvocationStateAt LegacySocketPath() = %q, want %q", atLink.LegacySocketPath(), wantLegacy)
	}
}

func TestInvocationState_SocketPaths_symlinkPermutations(t *testing.T) {
	base, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting: %v", err)
	}
	realTmp := filepath.Join(base, "real-tmp")
	mustEnsureDir(t, realTmp)
	linkTmp := filepath.Join(base, "link-tmp")
	mustSymlink(t, realTmp, linkTmp)
	t.Setenv("TMPDIR", linkTmp)

	realParent := filepath.Join(base, "real-parent")
	realRoot := filepath.Join(realParent, "proj")
	writeAlphasfile(t, realRoot)

	linkParent := filepath.Join(base, "link-parent")
	mustSymlink(t, realParent, linkParent)
	viaLinkParent := filepath.Join(linkParent, "proj")

	link1 := filepath.Join(base, "link1")
	link2 := filepath.Join(base, "link2")
	mustSymlink(t, realRoot, link1)
	mustSymlink(t, link1, link2)

	linkedWSRoot := filepath.Join(base, "linked-ws-proj")
	writeAlphasfile(t, linkedWSRoot)
	fastDisk := filepath.Join(base, "fast-disk")
	mustEnsureDir(t, fastDisk)
	mustSymlink(t, fastDisk, filepath.Join(linkedWSRoot, WorkspacesDirName))
	linkedWS := filepath.Join(linkedWSRoot, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, linkedWS)
	realLinkedWS := filepath.Join(fastDisk, "feat")

	realInv, err := NewInvocationState(realRoot)
	if err != nil {
		t.Fatalf("NewInvocationState(realRoot): %v", err)
	}

	cases := map[string]struct {
		cwd         string
		wantHash    string
		wantLegacy  string
		wantTmpBase string
	}{
		"symlinked parent dir": {
			cwd:         viaLinkParent,
			wantHash:    realInv.FsHash,
			wantLegacy:  shortSum([]byte(viaLinkParent)),
			wantTmpBase: linkTmp,
		},
		"chained symlinks link2 -> link1 -> realRoot": {
			cwd:         link2,
			wantHash:    realInv.FsHash,
			wantLegacy:  shortSum([]byte(link2)),
			wantTmpBase: linkTmp,
		},
		"symlinked workspaces dir": {
			cwd:         linkedWS,
			wantHash:    shortSum([]byte(realLinkedWS)),
			wantLegacy:  shortSum([]byte(linkedWS)),
			wantTmpBase: linkTmp,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			inv, err := NewInvocationState(c.cwd)
			if err != nil {
				t.Fatalf("NewInvocationState(%q): %v", c.cwd, err)
			}
			if inv.FsHash != c.wantHash {
				t.Errorf("FsHash = %q, want %q", inv.FsHash, c.wantHash)
			}
			if got := inv.LegacyFsHash(); got != c.wantLegacy {
				t.Errorf("LegacyFsHash() = %q, want %q", got, c.wantLegacy)
			}
			wantSock := filepath.Join(c.wantTmpBase, "zordon-"+c.wantHash, "alpha.sock")
			if got := inv.SocketPath(); got != wantSock {
				t.Errorf("SocketPath() = %q, want %q", got, wantSock)
			}
			wantLegacySock := filepath.Join(c.wantTmpBase, "zordon-"+c.wantLegacy, "alpha.sock")
			if got := inv.LegacySocketPath(); got != wantLegacySock {
				t.Errorf("LegacySocketPath() = %q, want %q", got, wantLegacySock)
			}
			paths := inv.SocketPaths()
			if len(paths) != 2 || paths[0] != wantSock || paths[1] != wantLegacySock {
				t.Errorf("SocketPaths() = %v, want [%s %s]", paths, wantSock, wantLegacySock)
			}
		})
	}

	t.Run("deleted Dir falls back without legacy hash", func(t *testing.T) {
		deleted := filepath.Join(base, "deleted-dir")
		inv := &InvocationState{Dir: deleted, TmpDir: filepath.Join(linkTmp, "zordon-deleted")}
		if got := inv.LegacyFsHash(); got != "" {
			t.Errorf("LegacyFsHash(deleted) = %q, want empty", got)
		}
		if got := inv.LegacySocketPath(); got != "" {
			t.Errorf("LegacySocketPath(deleted) = %q, want empty", got)
		}
		if paths := inv.SocketPaths(); len(paths) != 1 || paths[0] != inv.SocketPath() {
			t.Errorf("SocketPaths(deleted) = %v, want [%s]", paths, inv.SocketPath())
		}
	})
}

func TestInvocationState_SocketPaths_nilAndEmptyReceiver(t *testing.T) {
	assertSocketMethodPanics(t, "SocketPath", func(inv *InvocationState) { _ = inv.SocketPath() })
	assertSocketMethodPanics(t, "LegacyFsHash", func(inv *InvocationState) { _ = inv.LegacyFsHash() })
	assertSocketMethodPanics(t, "LegacySocketPath", func(inv *InvocationState) { _ = inv.LegacySocketPath() })
	assertSocketMethodPanics(t, "SocketPaths", func(inv *InvocationState) { _ = inv.SocketPaths() })

	cases := map[string]struct {
		dir string
	}{
		"empty Dir":      {dir: ""},
		"whitespace Dir": {dir: "   "},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			inv := &InvocationState{Dir: c.dir, TmpDir: "/tmp/zordon-empty"}
			if got := inv.LegacyFsHash(); got != "" {
				t.Errorf("LegacyFsHash() = %q, want empty", got)
			}
			if got := inv.LegacySocketPath(); got != "" {
				t.Errorf("LegacySocketPath() = %q, want empty", got)
			}
			if paths := inv.SocketPaths(); len(paths) != 1 || paths[0] != inv.SocketPath() {
				t.Errorf("SocketPaths() = %v, want [%s]", paths, inv.SocketPath())
			}
		})
	}
}

func TestIsProjectRoot(t *testing.T) {
	base := t.TempDir()
	targetFile := filepath.Join(base, "real.alphasfile")
	if err := zfs.AtomicWrite(targetFile, []byte("\n")); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(base, "real-dir")
	mustEnsureDir(t, targetDir)
	targetFIFO := filepath.Join(base, "real.fifo")
	mustMkfifo(t, targetFIFO)

	regular := filepath.Join(base, "regular")
	writeAlphasfile(t, regular)

	symlinkFile := filepath.Join(base, "symlink-file")
	mustEnsureDir(t, symlinkFile)
	mustSymlink(t, targetFile, filepath.Join(symlinkFile, AlphasfileName))

	asDir := filepath.Join(base, "dir")
	mustEnsureDir(t, filepath.Join(asDir, AlphasfileName))

	symlinkDir := filepath.Join(base, "symlink-dir")
	mustEnsureDir(t, symlinkDir)
	mustSymlink(t, targetDir, filepath.Join(symlinkDir, AlphasfileName))

	brokenLink := filepath.Join(base, "broken-link")
	mustEnsureDir(t, brokenLink)
	mustSymlink(t, filepath.Join(base, "does-not-exist"), filepath.Join(brokenLink, AlphasfileName))

	fifoDir := filepath.Join(base, "fifo")
	mustEnsureDir(t, fifoDir)
	mustMkfifo(t, filepath.Join(fifoDir, AlphasfileName))

	symlinkFIFO := filepath.Join(base, "symlink-fifo")
	mustEnsureDir(t, symlinkFIFO)
	mustSymlink(t, targetFIFO, filepath.Join(symlinkFIFO, AlphasfileName))

	emptyDir := filepath.Join(base, "empty")
	mustEnsureDir(t, emptyDir)

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"regular Alphasfile":   {dir: regular, want: true},
		"symlink to regular":   {dir: symlinkFile, want: true},
		"directory":            {dir: asDir, want: false},
		"symlink to directory": {dir: symlinkDir, want: false},
		"broken symlink":       {dir: brokenLink, want: false},
		"FIFO":                 {dir: fifoDir, want: false},
		"symlink to FIFO":      {dir: symlinkFIFO, want: false},
		"empty directory":      {dir: emptyDir, want: false},
		"regular file as dir":  {dir: targetFile, want: false},
		"missing directory":    {dir: filepath.Join(base, "missing"), want: false},
		"empty string":         {dir: "", want: false},
		"whitespace":           {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsProjectRoot(c.dir); got != c.want {
				t.Errorf("IsProjectRoot(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}
}

func TestHasWorkspaceMarker(t *testing.T) {
	base := t.TempDir()
	targetFile := filepath.Join(base, "real.marker")
	if err := zfs.AtomicWrite(targetFile, nil); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(base, "real-dir")
	mustEnsureDir(t, targetDir)
	targetFIFO := filepath.Join(base, "real.fifo")
	mustMkfifo(t, targetFIFO)

	regular := filepath.Join(base, "regular")
	mkMarkedWorkspace(t, regular)

	symlinkFile := filepath.Join(base, "symlink-file")
	mustEnsureDir(t, symlinkFile)
	mustSymlink(t, targetFile, filepath.Join(symlinkFile, WorkspaceMarker))

	asDir := filepath.Join(base, "dir")
	mustEnsureDir(t, filepath.Join(asDir, WorkspaceMarker))

	symlinkDir := filepath.Join(base, "symlink-dir")
	mustEnsureDir(t, symlinkDir)
	mustSymlink(t, targetDir, filepath.Join(symlinkDir, WorkspaceMarker))

	brokenLink := filepath.Join(base, "broken-link")
	mustEnsureDir(t, brokenLink)
	mustSymlink(t, filepath.Join(base, "does-not-exist"), filepath.Join(brokenLink, WorkspaceMarker))

	fifoDir := filepath.Join(base, "fifo")
	mustEnsureDir(t, fifoDir)
	mustMkfifo(t, filepath.Join(fifoDir, WorkspaceMarker))

	symlinkFIFO := filepath.Join(base, "symlink-fifo")
	mustEnsureDir(t, symlinkFIFO)
	mustSymlink(t, targetFIFO, filepath.Join(symlinkFIFO, WorkspaceMarker))

	emptyDir := filepath.Join(base, "empty")
	mustEnsureDir(t, emptyDir)

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"regular marker":       {dir: regular, want: true},
		"symlink to regular":   {dir: symlinkFile, want: true},
		"directory":            {dir: asDir, want: false},
		"symlink to directory": {dir: symlinkDir, want: false},
		"broken symlink":       {dir: brokenLink, want: false},
		"FIFO":                 {dir: fifoDir, want: false},
		"symlink to FIFO":      {dir: symlinkFIFO, want: false},
		"empty directory":      {dir: emptyDir, want: false},
		"regular file as dir":  {dir: targetFile, want: false},
		"missing directory":    {dir: filepath.Join(base, "missing"), want: false},
		"empty string":         {dir: "", want: false},
		"whitespace":           {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := HasWorkspaceMarker(c.dir); got != c.want {
				t.Errorf("HasWorkspaceMarker(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}
}

func TestHasMainStateDir(t *testing.T) {
	base := t.TempDir()
	targetDir := filepath.Join(base, "real-main")
	mustEnsureDir(t, targetDir)

	realRoot := filepath.Join(base, "real")
	mustEnsureDir(t, filepath.Join(realRoot, WorkspacesDirName, MainWorkspace))

	symlinkRoot := filepath.Join(base, "symlink-dir")
	mustEnsureDir(t, filepath.Join(symlinkRoot, WorkspacesDirName))
	mustSymlink(t, targetDir, filepath.Join(symlinkRoot, WorkspacesDirName, MainWorkspace))

	fileRoot := filepath.Join(base, "regular-file")
	mustEnsureDir(t, filepath.Join(fileRoot, WorkspacesDirName))
	if err := zfs.AtomicWrite(filepath.Join(fileRoot, WorkspacesDirName, MainWorkspace), nil); err != nil {
		t.Fatal(err)
	}

	fifoRoot := filepath.Join(base, "fifo")
	mustEnsureDir(t, filepath.Join(fifoRoot, WorkspacesDirName))
	mustMkfifo(t, filepath.Join(fifoRoot, WorkspacesDirName, MainWorkspace))

	brokenRoot := filepath.Join(base, "broken-link")
	mustEnsureDir(t, filepath.Join(brokenRoot, WorkspacesDirName))
	mustSymlink(t, filepath.Join(base, "does-not-exist"), filepath.Join(brokenRoot, WorkspacesDirName, MainWorkspace))

	emptyRoot := filepath.Join(base, "empty")
	mustEnsureDir(t, emptyRoot)

	cases := map[string]struct {
		root string
		want bool
	}{
		"workspaces/main directory": {root: realRoot, want: true},
		"symlink to directory":      {root: symlinkRoot, want: true},
		"regular file":              {root: fileRoot, want: false},
		"FIFO":                      {root: fifoRoot, want: false},
		"broken symlink":            {root: brokenRoot, want: false},
		"missing workspaces/main":   {root: emptyRoot, want: false},
		"missing root":              {root: filepath.Join(base, "missing"), want: false},
		"empty string":              {root: "", want: false},
		"whitespace":                {root: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := HasMainStateDir(c.root); got != c.want {
				t.Errorf("HasMainStateDir(%q) = %v, want %v", c.root, got, c.want)
			}
		})
	}
}

func TestIsWorkspacesDir(t *testing.T) {
	base := t.TempDir()
	canonical := filepath.Join(base, WorkspacesDirName)
	mustEnsureDir(t, canonical)

	fileRoot := t.TempDir()
	if err := zfs.AtomicWrite(filepath.Join(fileRoot, WorkspacesDirName), nil); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"canonical existing":   {dir: canonical, want: true},
		"canonical missing":    {dir: filepath.Join(t.TempDir(), WorkspacesDirName), want: true},
		"unrelated directory":  {dir: filepath.Join(base, "other"), want: false},
		"case-variant file":    {dir: filepath.Join(fileRoot, "WORKSPACES"), want: false},
		"case-variant missing": {dir: filepath.Join(t.TempDir(), "WORKSPACES"), want: false},
		"filesystem root":      {dir: string(filepath.Separator), want: false},
		"empty string":         {dir: "", want: false},
		"whitespace":           {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsWorkspacesDir(c.dir); got != c.want {
				t.Errorf("IsWorkspacesDir(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}

	t.Run("case-variant directory matches only when aliased", func(t *testing.T) {
		variant := filepath.Join(base, "WORKSPACES")
		if sameCaseInsensitiveFS(t, base) {
			if !IsWorkspacesDir(variant) {
				t.Errorf("IsWorkspacesDir(%q) = false on case-insensitive FS, want true", variant)
			}
			return
		}
		mustEnsureDir(t, variant)
		if IsWorkspacesDir(variant) {
			t.Errorf("IsWorkspacesDir(%q) = true for unrelated dir on case-sensitive FS, want false", variant)
		}

		aliasRoot := t.TempDir()
		mustEnsureDir(t, filepath.Join(aliasRoot, WorkspacesDirName))
		aliasVariant := filepath.Join(aliasRoot, "WORKSPACES")
		mustSymlink(t, WorkspacesDirName, aliasVariant)
		if !IsWorkspacesDir(aliasVariant) {
			t.Errorf("IsWorkspacesDir(%q) = false for symlink alias, want true", aliasVariant)
		}
	})
}

func TestHasAlphaLog(t *testing.T) {
	base := t.TempDir()

	regDir := filepath.Join(base, "reg")
	mustEnsureDir(t, regDir)
	writeFile(t, filepath.Join(regDir, AlphaLogName))

	symTarget := filepath.Join(base, "target.log")
	writeFile(t, symTarget)
	symDir := filepath.Join(base, "sym")
	mustEnsureDir(t, symDir)
	mustSymlink(t, symTarget, filepath.Join(symDir, AlphaLogName))

	dirLog := filepath.Join(base, "dir")
	mustEnsureDir(t, filepath.Join(dirLog, AlphaLogName))

	fifoDir := filepath.Join(base, "fifo")
	mustEnsureDir(t, fifoDir)
	mustMkfifo(t, filepath.Join(fifoDir, AlphaLogName))

	brokenDir := filepath.Join(base, "broken")
	mustEnsureDir(t, brokenDir)
	mustSymlink(t, filepath.Join(base, "missing.log"), filepath.Join(brokenDir, AlphaLogName))

	emptyDir := filepath.Join(base, "empty")
	mustEnsureDir(t, emptyDir)

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"regular file":       {dir: regDir, want: true},
		"symlink to regular": {dir: symDir, want: true},
		"directory":          {dir: dirLog, want: false},
		"FIFO":               {dir: fifoDir, want: false},
		"broken symlink":     {dir: brokenDir, want: false},
		"empty dir":          {dir: emptyDir, want: false},
		"missing dir":        {dir: filepath.Join(base, "missing"), want: false},
		"empty string":       {dir: "", want: false},
		"whitespace":         {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := HasAlphaLog(c.dir); got != c.want {
				t.Errorf("HasAlphaLog(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}
}

func assertSocketMethodPanics(t *testing.T, name string, call func(*InvocationState)) {
	t.Helper()
	t.Run("nil receiver "+name+" panics", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("nil.%s() did not panic", name)
			}
			if msg, ok := r.(string); !ok || !strings.Contains(msg, "nil InvocationState") {
				t.Fatalf("nil.%s() panic = %v, want nil InvocationState", name, r)
			}
		}()
		call(nil)
	})
}

func assertProjectPanics(t *testing.T, label string, inv *InvocationState) {
	t.Helper()
	t.Run(label+" Project panics", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("(%s).Project() did not panic", label)
			}
		}()
		_ = inv.Project()
	})
}

func setupCaseVariantProject(t *testing.T, root string) {
	t.Helper()
	writeAlphasfile(t, root)
	feat := filepath.Join(root, WorkspacesDirName, "feat")
	mkMarkedWorkspace(t, feat)
	nestedSvc := filepath.Join(feat, "src", "svc")
	mkMarkedWorkspace(t, nestedSvc)
	writeAlphasfile(t, nestedSvc)
	mainSvc := filepath.Join(root, WorkspacesDirName, MainWorkspace, "src", "svc")
	writeAlphasfile(t, mainSvc)
}

func sameCaseInsensitiveFS(t *testing.T, root string) bool {
	t.Helper()
	fiLower, errLower := zfs.Stat(filepath.Join(root, WorkspacesDirName))
	if errLower != nil {
		t.Fatalf("stat canonical workspaces dir: %v", errLower)
	}
	fiUpper, errUpper := zfs.Stat(filepath.Join(root, strings.ToUpper(WorkspacesDirName)))
	if errUpper != nil {
		return false
	}
	return zfs.SameFile(fiLower, fiUpper)
}

func assertCaseVariantWorkspacesDir(t *testing.T, root, variant string) {
	t.Helper()
	canonicalFeat := filepath.Join(root, WorkspacesDirName, "feat")
	variantFeat := filepath.Join(root, variant, "feat")

	wantState, err := NewInvocationState(canonicalFeat)
	if err != nil {
		t.Fatalf("NewInvocationState(%q): %v", canonicalFeat, err)
	}
	gotState, err := NewInvocationState(variantFeat)
	if err != nil {
		t.Fatalf("NewInvocationState(%q): %v", variantFeat, err)
	}
	if gotState.Dir != wantState.Dir || gotState.Workspace != wantState.Workspace ||
		gotState.StateDir != wantState.StateDir || gotState.FsHash != wantState.FsHash {
		t.Fatalf("NewInvocationState(%q) = (Dir=%q, Workspace=%q, StateDir=%q, FsHash=%q); want (%q, %q, %q, %q)",
			variantFeat, gotState.Dir, gotState.Workspace, gotState.StateDir, gotState.FsHash,
			wantState.Dir, wantState.Workspace, wantState.StateDir, wantState.FsHash)
	}

	nestedSvc := filepath.Join(root, variant, "feat", "src", "svc")
	gotRoot, gotWS, gotInv, err := ResolveInvocation(nestedSvc)
	if err != nil {
		t.Fatalf("ResolveInvocation(%q): %v", nestedSvc, err)
	}
	if gotRoot != root || gotWS != "feat" || gotInv != canonicalFeat {
		t.Fatalf("ResolveInvocation(%q) = (root=%q, ws=%q, inv=%q); want (root=%q, ws=feat, inv=%q)",
			nestedSvc, gotRoot, gotWS, gotInv, root, canonicalFeat)
	}

	for _, mainPath := range []string{
		filepath.Join(root, variant, MainWorkspace),
		filepath.Join(root, variant, MainWorkspace, "src", "svc"),
	} {
		_, _, _, err := ResolveInvocation(mainPath)
		assertResolveErr(t, "ResolveInvocation", mainPath, err, ErrMainWorkspace, "")
		_, err = NewInvocationState(mainPath)
		assertResolveErr(t, "NewInvocationState", mainPath, err, ErrMainWorkspace, "")
	}

	upperMain := filepath.Join(root, variant, "MAIN")
	_, _, _, err = ResolveInvocation(upperMain)
	assertResolveErr(t, "ResolveInvocation", upperMain, err, nil, "reserved")
}

func assertResolveErr(t *testing.T, fn, arg string, err, wantErr error, wantText string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s(%q) succeeded, want error (is=%v, text=%q)", fn, arg, wantErr, wantText)
	}
	if wantErr != nil && !errors.Is(err, wantErr) {
		t.Errorf("%s(%q) error = %v, want %v", fn, arg, err, wantErr)
	}
	if wantText != "" && !strings.Contains(err.Error(), wantText) {
		t.Errorf("%s(%q) error = %q, want substring %q", fn, arg, err.Error(), wantText)
	}
}

func mustEnsureDir(t *testing.T, dir string) {
	t.Helper()
	if err := zfs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := zfs.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func mustMkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustInvocationDir(t *testing.T, cwd string) string {
	t.Helper()
	_, _, inv, err := ResolveInvocation(cwd)
	if err != nil {
		t.Fatalf("ResolveInvocation(%q): %v", cwd, err)
	}
	return inv
}

func writeAlphasfile(t *testing.T, dir string) {
	t.Helper()
	if err := zfs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := zfs.AtomicWrite(filepath.Join(dir, AlphasfileName), []byte("\n")); err != nil {
		t.Fatal(err)
	}
}

func mkMarkedWorkspace(t *testing.T, dir string) {
	t.Helper()
	if err := zfs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := zfs.AtomicWrite(filepath.Join(dir, WorkspaceMarker), nil); err != nil {
		t.Fatal(err)
	}
}
