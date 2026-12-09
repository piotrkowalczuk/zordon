package invocation

import (
	"errors"
	"path/filepath"
	"strings"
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
