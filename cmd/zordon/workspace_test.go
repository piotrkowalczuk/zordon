package main

import (
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/ztest"
)

// TestApplyTarget is the guard on which directory `zordon workspace apply`
// writes into.
//
// Defaulting to main is actively dangerous rather than merely surprising: the
// documented way to work in a workspace is to cd into it (SKILL.md says so),
// and main's directory is the project root — the developer's real repository,
// with its tracked CLAUDE.md and .claude/settings.json. A plain `apply` run
// from inside a workspace must act on THAT workspace.
func TestApplyTarget(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

	proj := invocation.NewProject(root)
	feature := mustWorkspaceName(t, "feature")
	if err := proj.Workspace(feature).Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	wsDir := proj.Workspace(feature).Dir()

	nested := filepath.Join(wsDir, "src", "app")
	mustDir(t, nested)

	cases := map[string]struct {
		flag invocation.WorkspaceName
		cwd  string
		want string
	}{
		"project root, no flag":       {cwd: root, want: invocation.MainWorkspace},
		"inside a workspace, no flag": {cwd: wsDir, want: "feature"},
		"deep inside a workspace":     {cwd: nested, want: "feature"},
		"flag wins over cwd":          {flag: feature, cwd: root, want: "feature"},
		"flag can name main":          {flag: invocation.MainWorkspaceName(), cwd: wsDir, want: invocation.MainWorkspace},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := applyTarget(c.flag, c.cwd)
			if err != nil {
				t.Fatalf("applyTarget: %v", err)
			}
			if got.Name().Name() != c.want {
				t.Errorf("applyTarget(%q, %q) = %q, want %q", c.flag.Name(), c.cwd, got.Name().Name(), c.want)
			}
			if got.Project().Root() != root {
				t.Errorf("applyTarget(%q, %q) root = %q, want %q", c.flag.Name(), c.cwd, got.Project().Root(), root)
			}
		})
	}
}

// TestApplyWorkspaceTo_passesServiceSources closes the gap between a guard
// that works and a guard that is wired up. workspaceFilePath is tested
// directly, but nothing else proves the caller hands it the services' source
// directories — pass nil there and the guard silently protects nothing, which
// is exactly how the original hole looked.
func TestApplyWorkspaceTo_passesServiceSources(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "leak" {
    path = "src/app/LEAKED.md"
    create { body = "should never be written\n" }
  }
}

service "go" "app" {
  src {
    path = "./src/app"
  }
  runtime { cmd = ["./app"] }
}
`)
	mustDir(t, filepath.Join(root, "src", "app"))

	home := t.TempDir()
	ws := invocation.NewProject(root).Workspace(invocation.MainWorkspaceName())
	_, err := applyWorkspaceTo(discardLogger(), io.Discard, ws, home, zlock.NewGlobalKeychain(home))
	if err == nil {
		t.Fatal("applyWorkspaceTo succeeded, want the write into a service source refused")
	}
	if !strings.Contains(err.Error(), "source tree") {
		t.Errorf("error = %v, want it to name the service's source tree", err)
	}
	if zfs.Exists(filepath.Join(root, "src", "app", "LEAKED.md")) {
		t.Error("the file was written into the service's source tree")
	}
}

// TestRenderWorkspaceFor_writesNothing is the fast-feedback guard on what
// `workspace service add` uses. Adding a checkout is no reason to rewrite the
// workspace's files, and an agent that has edited CLAUDE.md must not lose that
// edit to an unrelated command.
//
// The example asserts the same thing end to end, but only `make e2e` runs it;
// this fails in `go test ./...` instead, which is where a regression gets
// noticed.
func TestRenderWorkspaceFor_writesNothing(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "claude" {
    path = "CLAUDE.md"
    create { body = "generated for ${workspace.name}\n" }
  }
  file "settings" {
    path = ".claude/settings.json"
    merge { data = { env = { A = "b" } } }
  }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	edited := filepath.Join(ws.Dir(), "CLAUDE.md")
	mustWrite(t, edited, "EDITED BY THE USER\n")

	spec, err := renderWorkspaceFor(ws)
	if err != nil {
		t.Fatalf("renderWorkspaceFor: %v", err)
	}
	if len(spec.Files) != 2 {
		t.Fatalf("got %d files, want the block resolved", len(spec.Files))
	}

	if got := readBack(t, edited); got != "EDITED BY THE USER\n" {
		t.Errorf("the edited file was rewritten: %q", got)
	}
	if zfs.Exists(filepath.Join(ws.Dir(), ".claude", "settings.json")) {
		t.Error("a file that did not exist was created")
	}
}

// TestRunWorkspaceServiceAdd_leavesGeneratedFilesAlone covers the WIRING that
// TestRenderWorkspaceFor_writesNothing cannot: swapping the call back to
// applyWorkspaceTo would leave that test green while the command started
// overwriting files again. It does real git work, which is why it is the one
// heavier test here — the alternative was leaving this to `make e2e`.
func TestRunWorkspaceServiceAdd_leavesGeneratedFilesAlone(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "claude" {
    path = "CLAUDE.md"
    create { body = "generated for ${workspace.name}\n" }
  }
}

service "go" "app" {
  src { path = "." }
  runtime { cmd = ["./app"] }
}
`)
	mustWrite(t, filepath.Join(root, "main.go"), "package main\n")
	gitRun(t, root, "init", "-q", "-b", "main")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	feature := mustWorkspaceName(t, "feature")
	ws := invocation.NewProject(root).Workspace(feature)
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	edited := filepath.Join(ws.Dir(), "CLAUDE.md")
	mustWrite(t, edited, "EDITED BY THE USER\n")

	t.Chdir(root)
	home := t.TempDir()
	err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard,
		feature, []string{"app"}, home, zlock.NewGlobalKeychain(home))
	if err != nil {
		t.Fatalf("runWorkspaceServiceAdd: %v", err)
	}

	if got := readBack(t, edited); got != "EDITED BY THE USER\n" {
		t.Errorf("service add rewrote the edited file: %q", got)
	}
	if !zfs.Exists(filepath.Join(ws.Dir(), "src", "app", ".git")) {
		t.Error("the service was not actually checked out, so the assertion above proves nothing")
	}
}

// TestServiceSourceDirs pins what feeds that guard.
func TestServiceSourceDirs(t *testing.T) {
	root := t.TempDir()
	af := filepath.Join(root, invocation.AlphasfileName)
	mustWrite(t, af, `
service "go" "app" {
  src { path = "./src/app" }
  runtime { cmd = ["./app"] }
}

service "go" "tool" {
  package = "example.com/tool@v1"
  runtime { cmd = ["./tool"] }
}
`)

	home := t.TempDir()
	got, err := serviceSourceDirs(af, home, zlock.NewGlobalKeychain(home))
	if err != nil {
		t.Fatalf("serviceSourceDirs: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %v, want only the service with a local source", got)
	}
	if want := filepath.Join(root, "src", "app"); got[0] != want {
		t.Errorf("got %q, want the resolved absolute source %q", got[0], want)
	}
}

// TestApplyTarget_writesIntoTheWorkspaceItIsIn is the end-to-end shape of the
// same bug: a file declared for the workspace must land in the workspace, not
// in the project root next to it.
func TestApplyTarget_writesIntoTheWorkspaceItIsIn(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "marker" {
    path = "WHERE.md"
    create { body = "workspace: ${workspace.name}\n" }
  }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A hand-written file in the project root that must survive untouched.
	rootFile := filepath.Join(root, "WHERE.md")
	mustWrite(t, rootFile, "HAND WRITTEN\n")

	target, err := applyTarget(invocation.WorkspaceName{}, ws.Dir())
	if err != nil {
		t.Fatalf("applyTarget: %v", err)
	}
	home := t.TempDir()
	if _, err := applyWorkspaceTo(discardLogger(), io.Discard, target, home, zlock.NewGlobalKeychain(home)); err != nil {
		t.Fatalf("applyWorkspaceTo: %v", err)
	}

	if got := readBack(t, rootFile); got != "HAND WRITTEN\n" {
		t.Errorf("the project root's file was rewritten: %q", got)
	}
	wsFile := filepath.Join(ws.Dir(), "WHERE.md")
	if !zfs.Exists(wsFile) {
		t.Fatalf("nothing was written into the workspace at %s", wsFile)
	}
	if got := readBack(t, wsFile); got != "workspace: feature\n" {
		t.Errorf("workspace file = %q, want it rendered for \"feature\"", got)
	}
}

func TestRunWorkspaceCreate(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

	t.Chdir(root)
	home := t.TempDir()

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat_1-a"}, home, zlock.NewGlobalKeychain(home)); err != nil {
		t.Fatalf("runWorkspaceCreate: %v", err)
	}
	if !zfs.Exists(filepath.Join(root, "workspaces", "feat_1-a", invocation.WorkspaceMarker)) {
		t.Fatalf("workspace marker was not created")
	}
}

func TestRunWorkspaceRm(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat_1-a"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Chdir(root)

	if err := runWorkspaceRm(discardLogger(), []string{"feat_1-a"}); err != nil {
		t.Fatalf("runWorkspaceRm: %v", err)
	}
	if ws.Exists() {
		t.Fatalf("workspace directory still exists after runWorkspaceRm")
	}
}

func TestRunWorkspaceRm_rejectsInvalidName(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	mustDir(t, root)
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
	mustWrite(t, filepath.Join(root, "important.txt"), "keep\n")
	mainState := filepath.Join(root, "workspaces", invocation.MainWorkspace, "state.txt")
	mustDir(t, filepath.Dir(mainState))
	mustWrite(t, mainState, "keep\n")
	existing := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "existing"))
	if err := existing.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Chdir(root)

	cases := map[string]struct {
		name    string
		wantErr string
	}{
		"empty":           {name: "", wantErr: "workspace name cannot be empty"},
		"main":            {name: "main", wantErr: `refusing to remove "main"`},
		"main mixed case": {name: "Main", wantErr: "reserved"},
		"main upper case": {name: "MAIN", wantErr: "reserved"},
		"parent dir":      {name: "..", wantErr: "only [A-Za-z0-9_-] allowed"},
		"grandparent dir": {name: "../..", wantErr: "only [A-Za-z0-9_-] allowed"},
		"current dir":     {name: ".", wantErr: "only [A-Za-z0-9_-] allowed"},
		"relative escape": {name: "../project", wantErr: "only [A-Za-z0-9_-] allowed"},
		"nested slash":    {name: "foo/bar", wantErr: "only [A-Za-z0-9_-] allowed"},
		"absolute path":   {name: root, wantErr: "only [A-Za-z0-9_-] allowed"},
		"space":           {name: "my ws", wantErr: "only [A-Za-z0-9_-] allowed"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := runWorkspaceRm(discardLogger(), []string{c.name})
			if err == nil {
				t.Fatalf("runWorkspaceRm(%q) succeeded, want error containing %q", c.name, c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("runWorkspaceRm(%q) error = %q, want substring %q", c.name, err.Error(), c.wantErr)
			}
			if !zfs.Exists(filepath.Join(root, "important.txt")) {
				t.Fatalf("project root file was deleted by runWorkspaceRm(%q)", c.name)
			}
			if !zfs.Exists(mainState) {
				t.Fatalf("main workspace state was deleted by runWorkspaceRm(%q)", c.name)
			}
			if !zfs.Exists(filepath.Join(existing.Dir(), invocation.WorkspaceMarker)) {
				t.Fatalf("existing workspace was deleted by runWorkspaceRm(%q)", c.name)
			}
		})
	}
}

func TestRunWorkspaceCreate_rejectsInvalidName(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	mustDir(t, root)
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

	t.Chdir(root)
	home := t.TempDir()

	cases := map[string]struct {
		name    string
		wantErr string
	}{
		"empty":           {name: "", wantErr: "workspace name cannot be empty"},
		"main":            {name: "main", wantErr: `"main" is the project root`},
		"main mixed case": {name: "Main", wantErr: "reserved"},
		"main upper case": {name: "MAIN", wantErr: "reserved"},
		"parent dir":      {name: "..", wantErr: "only [A-Za-z0-9_-] allowed"},
		"current dir":     {name: ".", wantErr: "only [A-Za-z0-9_-] allowed"},
		"relative escape": {name: "../escaped", wantErr: "only [A-Za-z0-9_-] allowed"},
		"nested slash":    {name: "foo/bar", wantErr: "only [A-Za-z0-9_-] allowed"},
		"absolute path":   {name: filepath.Join(parent, "abs"), wantErr: "only [A-Za-z0-9_-] allowed"},
		"space":           {name: "my ws", wantErr: "only [A-Za-z0-9_-] allowed"},
		"dot":             {name: "feat.1", wantErr: "only [A-Za-z0-9_-] allowed"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{c.name}, home, zlock.NewGlobalKeychain(home))
			if err == nil {
				t.Fatalf("runWorkspaceCreate(%q) succeeded, want error containing %q", c.name, c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("runWorkspaceCreate(%q) error = %q, want substring %q", c.name, err.Error(), c.wantErr)
			}
			if zfs.Exists(filepath.Join(parent, "escaped")) {
				t.Fatalf("directory outside workspaces was created for %q", c.name)
			}
			if zfs.Exists(filepath.Join(root, "workspaces")) {
				t.Fatalf("workspaces directory should not be created for invalid name %q", c.name)
			}
		})
	}
}

func TestRunWorkspaceCommands_refuseSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	mustWrite(t, keep, "keep\n")
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "claude" {
    path = "CLAUDE.md"
    create { body = "generated for ${workspace.name}\n" }
  }
}

service "go" "app" {
  src { path = "." }
  runtime { cmd = ["./app"] }
}
`)
	mustWrite(t, filepath.Join(root, "main.go"), "package main\n")
	gitRun(t, root, "init", "-q", "-b", "main")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	proj := invocation.NewProject(root)
	mustDir(t, proj.WorkspacesDir())
	if err := zfs.Symlink(outside, filepath.Join(proj.WorkspacesDir(), "evil")); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	evil := mustWorkspaceName(t, "evil")

	if err := runWorkspaceApply(discardLogger(), io.Discard, evil, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceApply(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard, evil, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceServiceAdd(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceServiceRm(t.Context(), discardLogger(), io.Discard, evil, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceServiceRm(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceRm(discardLogger(), []string{"evil"}); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceRm(evil) = %v, want zfs.ErrPathEscape", err)
	}

	if zfs.Exists(filepath.Join(outside, "CLAUDE.md")) {
		t.Fatal("CLAUDE.md was written outside workspace")
	}
	if zfs.Exists(filepath.Join(outside, "src")) {
		t.Fatal("src checkout was created outside workspace")
	}
	if !zfs.Exists(keep) {
		t.Fatal("outside keep.txt was deleted")
	}
}

func TestRunWorkspaceService_refusesSymlinkedSrcEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	mustWrite(t, keep, "keep\n")
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "app" {
  src { path = "." }
  runtime { cmd = ["./app"] }
}
`)
	mustWrite(t, filepath.Join(root, "main.go"), "package main\n")
	gitRun(t, root, "init", "-q", "-b", "main")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	proj := invocation.NewProject(root)
	wsSrcLink := mustWorkspaceName(t, "src_link")
	if err := proj.Workspace(wsSrcLink).Create(); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(proj.Workspace(wsSrcLink).Dir(), "src")); err != nil {
		t.Fatal(err)
	}

	wsAppLink := mustWorkspaceName(t, "app_link")
	if err := proj.Workspace(wsAppLink).Create(); err != nil {
		t.Fatal(err)
	}
	mustDir(t, filepath.Join(proj.Workspace(wsAppLink).Dir(), "src"))
	if err := zfs.Symlink(outside, filepath.Join(proj.Workspace(wsAppLink).Dir(), "src", "app")); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	for _, wsName := range []invocation.WorkspaceName{wsSrcLink, wsAppLink} {
		if err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard, wsName, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
			t.Errorf("runWorkspaceServiceAdd(%s) = %v, want zfs.ErrPathEscape", wsName.Name(), err)
		}
		if err := runWorkspaceServiceRm(t.Context(), discardLogger(), io.Discard, wsName, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
			t.Errorf("runWorkspaceServiceRm(%s) = %v, want zfs.ErrPathEscape", wsName.Name(), err)
		}
	}
	if !zfs.Exists(keep) {
		t.Fatal("outside keep.txt was deleted")
	}
	if zfs.Exists(filepath.Join(outside, "app")) {
		t.Fatal("worktree was created outside workspace")
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	ztest.AssertSystem(t)
	c := exec.Command("git", args...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func mustWorkspaceName(t *testing.T, raw string) invocation.WorkspaceName {
	t.Helper()
	ws, err := invocation.ParseWorkspaceName(raw)
	if err != nil {
		t.Fatalf("ParseWorkspaceName(%q): %v", raw, err)
	}
	return ws
}
