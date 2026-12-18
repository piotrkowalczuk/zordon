package invocation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestParseWorkspaceName(t *testing.T) {
	cases := map[string]struct {
		raw      string
		wantName string
		wantMain bool
		wantErr  string
	}{
		"valid simple":    {raw: "feature", wantName: "feature"},
		"valid symbols":   {raw: "feat_1-A", wantName: "feat_1-A"},
		"main":            {raw: MainWorkspace, wantName: MainWorkspace, wantMain: true},
		"main mixed case": {raw: "Main", wantErr: "reserved"},
		"main upper case": {raw: "MAIN", wantErr: "reserved"},
		"empty":           {raw: "", wantErr: "cannot be empty"},
		"parent dir":      {raw: "..", wantErr: "only [A-Za-z0-9_-] allowed"},
		"current dir":     {raw: ".", wantErr: "only [A-Za-z0-9_-] allowed"},
		"relative climb":  {raw: "../escape", wantErr: "only [A-Za-z0-9_-] allowed"},
		"nested slash":    {raw: "a/b", wantErr: "only [A-Za-z0-9_-] allowed"},
		"dot in name":     {raw: "feat.1", wantErr: "only [A-Za-z0-9_-] allowed"},
		"space in name":   {raw: "my ws", wantErr: "only [A-Za-z0-9_-] allowed"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ParseWorkspaceName(c.raw)
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("ParseWorkspaceName(%q) = %q, want error containing %q", c.raw, got.Name(), c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("ParseWorkspaceName(%q) error = %q, want substring %q", c.raw, err.Error(), c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseWorkspaceName(%q): %v", c.raw, err)
			}
			if got.Name() != c.wantName {
				t.Errorf("Name() = %q, want %q", got.Name(), c.wantName)
			}
			if got.IsMain() != c.wantMain {
				t.Errorf("IsMain() = %v, want %v", got.IsMain(), c.wantMain)
			}
			if !got.IsSet() {
				t.Errorf("IsSet() = false, want true")
			}
		})
	}
}

func TestWorkspaceName_Set(t *testing.T) {
	cases := map[string]struct {
		raw      string
		wantName string
		wantMain bool
		wantErr  bool
	}{
		"empty":           {raw: "", wantErr: true},
		"main":            {raw: MainWorkspace, wantName: MainWorkspace, wantMain: true},
		"main mixed case": {raw: "Main", wantErr: true},
		"main upper case": {raw: "MAIN", wantErr: true},
		"named":           {raw: "feat-1_a", wantName: "feat-1_a"},
		"traversal":       {raw: "..", wantErr: true},
		"slash":           {raw: "a/b", wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			var ws WorkspaceName
			err := ws.Set(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatalf("Set(%q) succeeded, want error", c.raw)
				}
				if ws.IsSet() {
					t.Errorf("IsSet() = true after failed Set(%q), want false", c.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", c.raw, err)
			}
			if ws.Name() != c.wantName || ws.String() != c.wantName {
				t.Errorf("Name/String = (%q, %q), want %q", ws.Name(), ws.String(), c.wantName)
			}
			if ws.IsMain() != c.wantMain {
				t.Errorf("IsMain() = %v, want %v", ws.IsMain(), c.wantMain)
			}
			if !ws.IsSet() {
				t.Errorf("IsSet() = false after Set(%q)", c.raw)
			}
		})
	}
}

func TestWorkspaceName_zeroValue(t *testing.T) {
	var ws WorkspaceName
	if ws.Name() != MainWorkspace || ws.String() != MainWorkspace {
		t.Errorf("zero WorkspaceName Name/String = (%q, %q), want %q", ws.Name(), ws.String(), MainWorkspace)
	}
	if !ws.IsMain() {
		t.Error("zero WorkspaceName.IsMain() = false, want true")
	}
	if ws.IsSet() {
		t.Error("zero WorkspaceName.IsSet() = true, want false")
	}
}

func TestProject_Workspace_paths(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)

	mainWS := proj.Workspace(WorkspaceName{})
	if got := mainWS.Dir(); got != root {
		t.Errorf("main Dir() = %q, want %q", got, root)
	}
	if got, want := mainWS.StateDir(), filepath.Join(root, WorkspacesDirName, MainWorkspace); got != want {
		t.Errorf("main StateDir() = %q, want %q", got, want)
	}

	feat := mustParseWorkspaceName(t, "feature")
	featWS := proj.Workspace(feat)
	wantDir := filepath.Join(root, WorkspacesDirName, "feature")
	if got := featWS.Dir(); got != wantDir {
		t.Errorf("feature Dir() = %q, want %q", got, wantDir)
	}
	if got := featWS.StateDir(); got != wantDir {
		t.Errorf("feature StateDir() = %q, want %q", got, wantDir)
	}
}

func TestWorkspace_Create_andRemove(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	proj := NewProject(root)

	ws := proj.Workspace(mustParseWorkspaceName(t, "feature"))
	if ws.Exists() {
		t.Fatal("fresh workspace already exists")
	}
	if err := ws.Create(); err != nil {
		t.Fatalf("Create(): %v", err)
	}
	if !ws.Exists() {
		t.Fatal("workspace missing after Create()")
	}
	if !zfs.Exists(filepath.Join(ws.Dir(), WorkspaceMarker)) {
		t.Fatal("marker missing after Create()")
	}
	if err := ws.Create(); !errors.Is(err, ErrWorkspaceExists) {
		t.Fatalf("second Create() error = %v, want ErrWorkspaceExists", err)
	}
	if err := ws.Remove(); err != nil {
		t.Fatalf("Remove(): %v", err)
	}
	if ws.Exists() {
		t.Fatal("workspace still exists after Remove()")
	}
	if err := ws.Remove(); !errors.Is(err, ErrNoWorkspace) {
		t.Fatalf("second Remove() error = %v, want ErrNoWorkspace", err)
	}
}

func TestWorkspace_Create_andRemove_refusesMain(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	keep := filepath.Join(root, "keep.txt")
	if err := zfs.AtomicWrite(keep, []byte("ok\n")); err != nil {
		t.Fatal(err)
	}

	proj := NewProject(root)
	for _, ws := range []Workspace{
		proj.Workspace(WorkspaceName{}),
		proj.Workspace(MainWorkspaceName()),
	} {
		if err := ws.Create(); !errors.Is(err, ErrMainWorkspace) {
			t.Errorf("Create() on main = %v, want ErrMainWorkspace", err)
		}
		if err := ws.Remove(); !errors.Is(err, ErrMainWorkspace) {
			t.Errorf("Remove() on main = %v, want ErrMainWorkspace", err)
		}
		if !zfs.Exists(keep) {
			t.Fatal("project root file was deleted")
		}
		if zfs.Exists(filepath.Join(root, WorkspaceMarker)) {
			t.Fatal("workspace marker was written into project root")
		}
	}
}

func TestProject_ListWorkspaces(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)

	got, err := proj.ListWorkspaces()
	if err != nil {
		t.Fatalf("ListWorkspaces (missing dir): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListWorkspaces (missing dir) = %d, want 0", len(got))
	}

	for _, name := range []string{"zebra", "alpha"} {
		if err := proj.Workspace(mustParseWorkspaceName(t, name)).Create(); err != nil {
			t.Fatalf("Create(%q): %v", name, err)
		}
	}
	// Main state dir and an invalid directory name must both be excluded.
	if err := zfs.EnsureDir(filepath.Join(proj.WorkspacesDir(), MainWorkspace)); err != nil {
		t.Fatal(err)
	}
	if err := zfs.EnsureDir(filepath.Join(proj.WorkspacesDir(), "bad.dir")); err != nil {
		t.Fatal(err)
	}

	got, err = proj.ListWorkspaces()
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	if len(got) != 2 || got[0].Name().Name() != "alpha" || got[1].Name().Name() != "zebra" {
		t.Fatalf("ListWorkspaces = %v, want [alpha zebra]", got)
	}
}

func TestWorkspace_Invocation(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)

	if _, err := proj.Workspace(MainWorkspaceName()).Invocation(); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("Invocation without Alphasfile = %v, want ErrNoAlphasfile", err)
	}

	// A directory, symlink-to-dir, or FIFO named Alphasfile must be rejected as ErrNoAlphasfile.
	dirAF := t.TempDir()
	if err := zfs.EnsureDir(filepath.Join(dirAF, AlphasfileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := NewProject(dirAF).Workspace(MainWorkspaceName()).Invocation(); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("Invocation with Alphasfile dir = %v, want ErrNoAlphasfile", err)
	}
	linkDirAF := t.TempDir()
	if err := zfs.Symlink(t.TempDir(), filepath.Join(linkDirAF, AlphasfileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := NewProject(linkDirAF).Workspace(MainWorkspaceName()).Invocation(); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("Invocation with Alphasfile symlink-to-dir = %v, want ErrNoAlphasfile", err)
	}
	fifoAF := t.TempDir()
	mustMkfifo(t, filepath.Join(fifoAF, AlphasfileName))
	if _, err := NewProject(fifoAF).Workspace(MainWorkspaceName()).Invocation(); !errors.Is(err, ErrNoAlphasfile) {
		t.Fatalf("Invocation with Alphasfile FIFO = %v, want ErrNoAlphasfile", err)
	}

	writeAlphasfile(t, root)
	feat := proj.Workspace(mustParseWorkspaceName(t, "feature"))
	if err := feat.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	inv, err := feat.Invocation()
	if err != nil {
		t.Fatalf("Invocation: %v", err)
	}
	if inv.Dir != feat.Dir() || inv.StateDir != feat.StateDir() || inv.Workspace != "feature" {
		t.Errorf("Invocation = (Dir=%q StateDir=%q Workspace=%q), want (%q, %q, feature)",
			inv.Dir, inv.StateDir, inv.Workspace, feat.Dir(), feat.StateDir())
	}
	if inv.Project().Root() != root {
		t.Errorf("inv.Project().Root() = %q, want %q", inv.Project().Root(), root)
	}
	wsName, err := inv.WorkspaceName()
	if err != nil || wsName.Name() != "feature" {
		t.Errorf("inv.WorkspaceName() = (%q, %v), want (feature, nil)", wsName.Name(), err)
	}
}

func TestNewProject_panicsOnEmptyRoot(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("NewProject(\"\") did not panic")
		}
	}()
	_ = NewProject("   ")
}

func TestWorkspace_zeroPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("(Workspace{}).Remove() did not panic")
		}
	}()
	_ = (Workspace{}).Remove()
}

func TestWorkspace_Create_andRemove_refusesSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	writeAlphasfile(t, root)
	outside := t.TempDir()
	outsideSub := filepath.Join(outside, "sub")
	if err := zfs.EnsureDir(outsideSub); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(outside, "keep.txt")
	if err := zfs.AtomicWrite(keep, []byte("keep\n")); err != nil {
		t.Fatal(err)
	}

	proj := NewProject(root)
	mainVar := filepath.Join(proj.WorkspacesDir(), MainWorkspace, "var")
	if err := zfs.EnsureDir(mainVar); err != nil {
		t.Fatal(err)
	}
	mainKeep := filepath.Join(mainVar, "state.txt")
	if err := zfs.AtomicWrite(mainKeep, []byte("keep\n")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(proj.WorkspacesDir(), "evil")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(outside, "missing"), filepath.Join(proj.WorkspacesDir(), "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(MainWorkspace, filepath.Join(proj.WorkspacesDir(), "alias")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(MainWorkspace, "var"), filepath.Join(proj.WorkspacesDir(), "main_sub")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join("MAIN", "missing"), filepath.Join(proj.WorkspacesDir(), "main_upper_sub")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outsideSub, filepath.Join(proj.WorkspacesDir(), "outsub")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.FromSlash("outsub/../missing"), filepath.Join(proj.WorkspacesDir(), "dotdot_escape")); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		name    string
		wantErr error
	}{
		"escaping symlink":        {name: "evil", wantErr: zfs.ErrPathEscape},
		"dangling escape":         {name: "dangling", wantErr: zfs.ErrPathEscape},
		"symlink to main":         {name: "alias", wantErr: zfs.ErrDeniedPath},
		"symlink into main sub":   {name: "main_sub", wantErr: zfs.ErrPathEscape},
		"dangling into MAIN sub":  {name: "main_upper_sub", wantErr: zfs.ErrPathEscape},
		"dotdot through out link": {name: "dotdot_escape", wantErr: zfs.ErrPathEscape},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			ws := proj.Workspace(mustParseWorkspaceName(t, c.name))
			if _, err := ws.Path(); !errors.Is(err, c.wantErr) {
				t.Errorf("Path() = %v, want %v", err, c.wantErr)
			}
			if ws.Exists() {
				t.Errorf("Exists() = true, want false")
			}
			if err := ws.Create(); !errors.Is(err, c.wantErr) {
				t.Errorf("Create() = %v, want %v", err, c.wantErr)
			}
			if err := ws.Remove(); !errors.Is(err, c.wantErr) {
				t.Errorf("Remove() = %v, want %v", err, c.wantErr)
			}
			if _, err := ws.Invocation(); !errors.Is(err, c.wantErr) {
				t.Errorf("Invocation() = %v, want %v", err, c.wantErr)
			}
		})
	}
	if !zfs.Exists(keep) {
		t.Fatal("outside target file was deleted")
	}
	if zfs.Exists(filepath.Join(outside, WorkspaceMarker)) {
		t.Fatal("workspace marker was written outside project")
	}
	if !zfs.Exists(mainKeep) {
		t.Fatal("main workspace state was deleted")
	}
	if zfs.Exists(filepath.Join(mainVar, WorkspaceMarker)) {
		t.Fatal("workspace marker was written into main workspace state")
	}
}

func TestWorkspace_Create_andRemove_allowsSymlinkedWorkspacesDir(t *testing.T) {
	root := t.TempDir()
	fastDisk := t.TempDir()
	proj := NewProject(root)
	if err := zfs.Symlink(fastDisk, proj.WorkspacesDir()); err != nil {
		t.Fatal(err)
	}

	ws := proj.Workspace(mustParseWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create() under symlinked workspaces dir: %v", err)
	}
	if !zfs.Exists(filepath.Join(fastDisk, "feature", WorkspaceMarker)) {
		t.Fatal("marker not written into symlinked workspaces dir")
	}
	if err := ws.Remove(); err != nil {
		t.Fatalf("Remove() under symlinked workspaces dir: %v", err)
	}
	if zfs.Exists(filepath.Join(fastDisk, "feature")) {
		t.Fatal("workspace dir still exists after Remove()")
	}
}

func TestWorkspace_Remove_protectsMainStateFromCaseVariants(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)
	mainData := filepath.Join(proj.WorkspacesDir(), MainWorkspace, "var", "db", "data")
	if err := zfs.EnsureDir(filepath.Dir(mainData)); err != nil {
		t.Fatal(err)
	}
	if err := zfs.AtomicWrite(mainData, []byte("keep\n")); err != nil {
		t.Fatal(err)
	}

	for _, variant := range []string{"Main", "MAIN", "mAiN"} {
		if _, err := ParseWorkspaceName(variant); err == nil {
			t.Errorf("ParseWorkspaceName(%q) succeeded, want error", variant)
		}
		ws := Workspace{project: proj, name: WorkspaceName{name: variant}}
		if err := ws.Remove(); !errors.Is(err, ErrMainWorkspace) {
			t.Errorf("Remove(%q) = %v, want ErrMainWorkspace", variant, err)
		}
		if err := ws.Create(); !errors.Is(err, ErrMainWorkspace) {
			t.Errorf("Create(%q) = %v, want ErrMainWorkspace", variant, err)
		}
	}
	if !zfs.Exists(mainData) {
		t.Fatal("main workspace state was deleted")
	}
}

func TestProject_HasWorkspacesDir(t *testing.T) {
	missingProj := NewProject(t.TempDir())
	if missingProj.HasWorkspacesDir() {
		t.Error("HasWorkspacesDir() = true when missing, want false")
	}

	dirRoot := t.TempDir()
	mustEnsureDir(t, filepath.Join(dirRoot, WorkspacesDirName))
	if !NewProject(dirRoot).HasWorkspacesDir() {
		t.Error("HasWorkspacesDir() = false for directory, want true")
	}

	symRoot := t.TempDir()
	mustSymlink(t, t.TempDir(), filepath.Join(symRoot, WorkspacesDirName))
	if !NewProject(symRoot).HasWorkspacesDir() {
		t.Error("HasWorkspacesDir() = false for symlink to directory, want true")
	}

	fileRoot := t.TempDir()
	writeFile(t, filepath.Join(fileRoot, WorkspacesDirName))
	if NewProject(fileRoot).HasWorkspacesDir() {
		t.Error("HasWorkspacesDir() = true for regular file, want false")
	}

	brokenRoot := t.TempDir()
	mustSymlink(t, filepath.Join(t.TempDir(), "missing"), filepath.Join(brokenRoot, WorkspacesDirName))
	if NewProject(brokenRoot).HasWorkspacesDir() {
		t.Error("HasWorkspacesDir() = true for broken symlink, want false")
	}
}

func TestWorkspace_ConfinedCheckoutPath(t *testing.T) {
	t.Run("zero workspace panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("(Workspace{}).ConfinedCheckoutPath did not panic")
			}
		}()
		_, _ = (Workspace{}).ConfinedCheckoutPath("api")
	})

	root := t.TempDir()
	proj := NewProject(root)

	if _, err := proj.Workspace(MainWorkspaceName()).ConfinedCheckoutPath("api"); !errors.Is(err, ErrMainWorkspace) {
		t.Errorf("main ConfinedCheckoutPath = %v, want ErrMainWorkspace", err)
	}

	ws := proj.Workspace(mustParseWorkspaceName(t, "feat"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := ws.ConfinedCheckoutPath("pkg/comp/api")
	if err != nil {
		t.Fatalf("ConfinedCheckoutPath: %v", err)
	}
	want := filepath.Join(ws.Dir(), "src", "pkg", "comp", "api")
	if got.String() != want {
		t.Errorf("ConfinedCheckoutPath = %q, want %q", got.String(), want)
	}

	for _, bad := range []string{"", "../escape", "/etc/passwd"} {
		if p, err := ws.ConfinedCheckoutPath(bad); err == nil {
			t.Errorf("ConfinedCheckoutPath(%q) = (%q, nil), want error", bad, p.String())
		}
	}
}

func TestWorkspace_VerifyExists(t *testing.T) {
	t.Run("main workspace", func(t *testing.T) {
		root := t.TempDir()
		ws := NewProject(root).Workspace(MainWorkspaceName())
		got, err := ws.VerifyExists()
		if err != nil || got.String() != root {
			t.Fatalf("main VerifyExists() = (%q, %v), want (%q, nil)", got.String(), err, root)
		}

		missing := NewProject(filepath.Join(t.TempDir(), "gone")).Workspace(MainWorkspaceName())
		if _, err := missing.VerifyExists(); !errors.Is(err, ErrNoWorkspace) {
			t.Errorf("missing main VerifyExists() = %v, want ErrNoWorkspace", err)
		}
	})

	t.Run("named workspace states", func(t *testing.T) {
		root := t.TempDir()
		proj := NewProject(root)
		realWS := proj.Workspace(mustParseWorkspaceName(t, "feat"))
		if _, err := realWS.VerifyExists(); !errors.Is(err, ErrNoWorkspace) {
			t.Fatalf("missing VerifyExists() = %v, want ErrNoWorkspace", err)
		}
		if err := realWS.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if got, err := realWS.VerifyExists(); err != nil || got.String() != realWS.Dir() {
			t.Fatalf("existing VerifyExists() = (%q, %v), want (%q, nil)", got.String(), err, realWS.Dir())
		}

		// Confined symlink to existing workspace dir.
		mustSymlink(t, "feat", filepath.Join(proj.WorkspacesDir(), "alias"))
		aliasWS := proj.Workspace(mustParseWorkspaceName(t, "alias"))
		if _, err := aliasWS.VerifyExists(); err != nil {
			t.Errorf("confined symlink-to-dir VerifyExists() = %v, want nil", err)
		}

		// Internal broken symlink.
		mustSymlink(t, "nonexistent", filepath.Join(proj.WorkspacesDir(), "broken"))
		brokenWS := proj.Workspace(mustParseWorkspaceName(t, "broken"))
		_, err := brokenWS.VerifyExists()
		if !errors.Is(err, ErrBrokenWorkspaceLink) || !strings.Contains(err.Error(), "zordon workspace rm broken") {
			t.Errorf("broken symlink VerifyExists() = %v, want ErrBrokenWorkspaceLink with rm hint", err)
		}

		// Regular file and FIFO.
		writeFile(t, filepath.Join(proj.WorkspacesDir(), "reg"))
		if _, err := proj.Workspace(mustParseWorkspaceName(t, "reg")).VerifyExists(); err == nil || !strings.Contains(err.Error(), "is not a workspace directory") {
			t.Errorf("regular file VerifyExists() = %v, want non-directory error", err)
		}
		mustMkfifo(t, filepath.Join(proj.WorkspacesDir(), "pipe"))
		if _, err := proj.Workspace(mustParseWorkspaceName(t, "pipe")).VerifyExists(); err == nil || !strings.Contains(err.Error(), "is not a workspace directory") {
			t.Errorf("FIFO VerifyExists() = %v, want non-directory error", err)
		}
	})

	t.Run("unreadable workspaces dir fails closed", func(t *testing.T) {
		if !requireNonRoot(t) {
			return
		}
		root := t.TempDir()
		proj := NewProject(root)
		ws := proj.Workspace(mustParseWorkspaceName(t, "feat"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := os.Chmod(proj.WorkspacesDir(), 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(proj.WorkspacesDir(), 0o755) })

		_, err := ws.VerifyExists()
		if err == nil || !strings.Contains(err.Error(), "chmod u+rx") {
			t.Errorf("VerifyExists(0111 workspaces dir) = %v, want chmod u+rx hint", err)
		}
		if err := ws.Remove(); err == nil || !strings.Contains(err.Error(), "chmod u+rx") {
			t.Errorf("Remove(0111 workspaces dir) = %v, want chmod u+rx hint", err)
		}
	})

	t.Run("case mismatch fails closed on case-insensitive FS", func(t *testing.T) {
		root := t.TempDir()
		proj := NewProject(root)
		if err := proj.Workspace(mustParseWorkspaceName(t, "feat")).Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if !sameCaseInsensitiveFS(t, root) {
			return
		}
		upper := proj.Workspace(mustParseWorkspaceName(t, "FEAT"))
		if _, err := upper.VerifyExists(); err == nil || !strings.Contains(err.Error(), `does not match on-disk directory "feat"`) {
			t.Errorf("VerifyExists(FEAT) = %v, want case mismatch naming feat", err)
		}
		if err := upper.Remove(); err == nil || !strings.Contains(err.Error(), `does not match on-disk directory "feat"`) {
			t.Errorf("Remove(FEAT) = %v, want case mismatch naming feat", err)
		}
		if !proj.Workspace(mustParseWorkspaceName(t, "feat")).Exists() {
			t.Fatal("on-disk workspace feat was deleted by mismatched case Remove(FEAT)")
		}
	})
}

func TestWorkspace_Create_andRemove_nonDirAndConfinedSymlinks(t *testing.T) {
	root := t.TempDir()
	proj := NewProject(root)
	mustEnsureDir(t, proj.WorkspacesDir())

	// Regular file collision on Create wraps ErrWorkspaceExists.
	regPath := filepath.Join(proj.WorkspacesDir(), "reg")
	writeFile(t, regPath)
	if err := proj.Workspace(mustParseWorkspaceName(t, "reg")).Create(); !errors.Is(err, ErrWorkspaceExists) {
		t.Errorf("Create(existing file) = %v, want ErrWorkspaceExists", err)
	}

	// FIFO rejected by Remove and left intact.
	fifoPath := filepath.Join(proj.WorkspacesDir(), "pipe")
	mustMkfifo(t, fifoPath)
	if err := proj.Workspace(mustParseWorkspaceName(t, "pipe")).Remove(); err == nil {
		t.Error("Remove(FIFO) = nil, want error")
	}
	if _, err := os.Lstat(fifoPath); err != nil {
		t.Fatalf("FIFO was deleted by Remove: %v", err)
	}

	// Confined symlink to regular file rejected by Remove and left intact.
	fileLink := filepath.Join(proj.WorkspacesDir(), "filelink")
	mustSymlink(t, "reg", fileLink)
	if err := proj.Workspace(mustParseWorkspaceName(t, "filelink")).Remove(); err == nil {
		t.Error("Remove(symlink to file) = nil, want error")
	}
	if _, err := os.Lstat(fileLink); err != nil {
		t.Fatalf("symlink-to-file was deleted by Remove: %v", err)
	}

	// Confined symlink to directory unlinks only the symlink, preserving target dir.
	realWS := proj.Workspace(mustParseWorkspaceName(t, "target"))
	if err := realWS.Create(); err != nil {
		t.Fatalf("Create(target): %v", err)
	}
	dirLink := filepath.Join(proj.WorkspacesDir(), "dirlink")
	mustSymlink(t, "target", dirLink)
	if err := proj.Workspace(mustParseWorkspaceName(t, "dirlink")).Remove(); err != nil {
		t.Fatalf("Remove(confined symlink to dir): %v", err)
	}
	if _, err := os.Lstat(dirLink); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dirlink still exists after Remove (err=%v)", err)
	}
	if !realWS.Exists() {
		t.Fatal("target workspace directory was deleted when removing confined symlink")
	}
}

func mustParseWorkspaceName(t *testing.T, raw string) WorkspaceName {
	t.Helper()
	ws, err := ParseWorkspaceName(raw)
	if err != nil {
		t.Fatalf("ParseWorkspaceName(%q): %v", raw, err)
	}
	return ws
}
