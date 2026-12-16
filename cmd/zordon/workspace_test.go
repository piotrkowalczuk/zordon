package main

import (
	"errors"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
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
	br, err := spec.BranchFor("app", "go")
	if err != nil || br.String() != "zordon/feature/app" {
		t.Fatalf("BranchFor = (%q, %v), want zordon/feature/app", br.String(), err)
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

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat_1-a"}, false, home, zlock.NewGlobalKeychain(home)); err != nil {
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
	kc := zlock.NewGlobalKeychain(t.TempDir())

	if err := runWorkspaceRm(discardLogger(), []string{"feat_1-a"}, false, kc); err != nil {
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
	kc := zlock.NewGlobalKeychain(t.TempDir())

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
			err := runWorkspaceRm(discardLogger(), []string{c.name}, false, kc)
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
			err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{c.name}, false, home, zlock.NewGlobalKeychain(home))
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

	if err := runWorkspaceApply(discardLogger(), io.Discard, evil, false, false, false, false, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceApply(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard, evil, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceServiceAdd(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceServiceRm(t.Context(), discardLogger(), io.Discard, evil, []string{"app"}, home, kc); !errors.Is(err, zfs.ErrPathEscape) {
		t.Errorf("runWorkspaceServiceRm(evil) = %v, want zfs.ErrPathEscape", err)
	}
	if err := runWorkspaceRm(discardLogger(), []string{"evil"}, false, kc); !errors.Is(err, zfs.ErrPathEscape) {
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

func TestRootCommand_workspaceApplyIgnoresEnvVar(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "where" {
    path = "WHERE.md"
    create { body = "workspace: ${workspace.name}\n" }
  }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	rootFile := filepath.Join(root, "WHERE.md")
	wsFile := filepath.Join(ws.Dir(), "WHERE.md")
	home := t.TempDir()

	t.Run("ZORDON_WORKSPACE=main ignored inside workspace", func(t *testing.T) {
		mustWrite(t, rootFile, "HAND WRITTEN\n")
		_ = zfs.RemoveTree(wsFile)
		t.Chdir(ws.Dir())
		t.Setenv("ZORDON_WORKSPACE", "main")
		t.Setenv("ZORDON_HOME", home)

		cmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmd.ParseAndRun(t.Context(), []string{"workspace", "apply"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
			t.Fatalf("workspace apply: %v", err)
		}
		if got := readBack(t, wsFile); got != "workspace: feature\n" {
			t.Errorf("workspace file = %q, want feature", got)
		}
		if got := readBack(t, rootFile); got != "HAND WRITTEN\n" {
			t.Errorf("project root file was overwritten: %q", got)
		}
	})

	t.Run("empty ZORDON_WORKSPACE ignored inside workspace", func(t *testing.T) {
		mustWrite(t, rootFile, "HAND WRITTEN\n")
		_ = zfs.RemoveTree(wsFile)
		t.Chdir(ws.Dir())
		t.Setenv("ZORDON_WORKSPACE", "")
		t.Setenv("ZORDON_HOME", home)

		cmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmd.ParseAndRun(t.Context(), []string{"workspace", "apply"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
			t.Fatalf("workspace apply: %v", err)
		}
		if got := readBack(t, wsFile); got != "workspace: feature\n" {
			t.Errorf("workspace file = %q, want feature", got)
		}
		if got := readBack(t, rootFile); got != "HAND WRITTEN\n" {
			t.Errorf("project root file was overwritten: %q", got)
		}
	})

	t.Run("explicit --workspace=main still targets main", func(t *testing.T) {
		mustWrite(t, rootFile, "HAND WRITTEN\n")
		t.Chdir(ws.Dir())
		t.Setenv("ZORDON_WORKSPACE", "feature")
		t.Setenv("ZORDON_HOME", home)

		cmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmd.ParseAndRun(t.Context(), []string{"workspace", "apply", "--workspace=main"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
			t.Fatalf("workspace apply --workspace=main: %v", err)
		}
		if got := readBack(t, rootFile); got != "workspace: main\n" {
			t.Errorf("project root file = %q, want main", got)
		}
	})

	t.Run("explicit empty --workspace returns error", func(t *testing.T) {
		t.Chdir(ws.Dir())
		t.Setenv("ZORDON_WORKSPACE", "feature")
		t.Setenv("ZORDON_HOME", home)

		cmdEq, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmdEq.ParseAndRun(t.Context(), []string{"workspace", "apply", "--workspace="}, ff.WithEnvVarPrefix("ZORDON")); err == nil {
			t.Fatal("workspace apply --workspace= succeeded, want error")
		}

		cmdSep, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		err := cmdSep.ParseAndRun(t.Context(), []string{"workspace", "apply", "--workspace", ""}, ff.WithEnvVarPrefix("ZORDON"))
		if err == nil || !strings.Contains(err.Error(), "workspace name cannot be empty") {
			t.Fatalf("workspace apply --workspace \"\" err = %v, want empty workspace name error", err)
		}
	})
}

func TestRootCommand_workspaceServiceIgnoresEnvVar(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "api" {
  src { path = "." }
  runtime { cmd = ["./api"] }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	home := t.TempDir()

	for _, action := range []string{"add", "rm"} {
		t.Run("service "+action+" ignores ZORDON_WORKSPACE", func(t *testing.T) {
			t.Chdir(root)
			t.Setenv("ZORDON_WORKSPACE", "feature")
			t.Setenv("ZORDON_HOME", home)

			cmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
			err := cmd.ParseAndRun(t.Context(), []string{"workspace", "service", action, "--services=api"}, ff.WithEnvVarPrefix("ZORDON"))
			if err == nil || !strings.Contains(err.Error(), "--workspace=<name>") {
				t.Fatalf("workspace service %s err = %v, want error asking for --workspace=<name>", action, err)
			}
		})
	}
}

func TestRootCommand_workspaceHelpOmitsMainDefault(t *testing.T) {
	root, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
	wsCmd := findSubcommand(root, "workspace")
	if wsCmd == nil {
		t.Fatal("workspace subcommand not found")
	}
	applyCmd := findSubcommand(wsCmd, "apply")
	if applyCmd == nil {
		t.Fatal("workspace apply subcommand not found")
	}
	svcCmd := findSubcommand(wsCmd, "service")
	if svcCmd == nil {
		t.Fatal("workspace service subcommand not found")
	}

	targets := map[string]*ff.Command{
		"apply":       applyCmd,
		"service add": findSubcommand(svcCmd, "add"),
		"service rm":  findSubcommand(svcCmd, "rm"),
	}
	for name, cmd := range targets {
		t.Run(name, func(t *testing.T) {
			if cmd == nil {
				t.Fatalf("subcommand %q not found", name)
			}
			help := ffhelp.Command(cmd).String()
			if !strings.Contains(help, "--workspace") {
				t.Errorf("help for %s missing --workspace:\n%s", name, help)
			}
			if strings.Contains(help, "(default: main)") {
				t.Errorf("help for %s unexpectedly prints (default: main):\n%s", name, help)
			}
		})
	}
}

func TestRunWorkspaceCreate_prevalidatesBeforeCreating(t *testing.T) {
	t.Run("invalid workspace file path leaves no workspace dir", func(t *testing.T) {
		root := t.TempDir()
		af := filepath.Join(root, invocation.AlphasfileName)
		mustWrite(t, af, `
workspace {
  file "bad" {
    path = "src/app/LEAKED.md"
    create { body = "nope\n" }
  }
}
`)
		t.Chdir(root)
		home := t.TempDir()
		kc := zlock.NewGlobalKeychain(home)

		err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat"}, false, home, kc)
		if err == nil {
			t.Fatal("runWorkspaceCreate succeeded with invalid workspace file path, want error")
		}
		wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
		if zfs.Exists(wsDir) {
			t.Fatalf("failed create left workspace directory behind at %s", wsDir)
		}

		mustWrite(t, af, `
workspace {
  file "good" {
    path = "CLAUDE.md"
    create { body = "ok\n" }
  }
}
`)
		if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat"}, false, home, kc); err != nil {
			t.Fatalf("retry with valid manifest failed: %v", err)
		}
		if got := readBack(t, filepath.Join(wsDir, "CLAUDE.md")); got != "ok\n" {
			t.Errorf("CLAUDE.md = %q, want ok", got)
		}
	})

	t.Run("bad service pick leaves no workspace dir", func(t *testing.T) {
		root := t.TempDir()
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

		t.Chdir(root)
		home := t.TempDir()
		kc := zlock.NewGlobalKeychain(home)

		err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "does-not-exist"}, false, home, kc)
		if err == nil {
			t.Fatal("runWorkspaceCreate succeeded with unknown service, want error")
		}
		wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
		if zfs.Exists(wsDir) {
			t.Fatalf("failed create left workspace directory behind at %s", wsDir)
		}

		if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "app"}, false, home, kc); err != nil {
			t.Fatalf("retry with valid service failed: %v", err)
		}
		if !zfs.Exists(filepath.Join(wsDir, "src", "app", ".git")) {
			t.Fatal("expected worktree checkout after retry")
		}
	})
}

func TestRunWorkspaceCreate_rollsBackOnCheckoutFailure(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "claude" {
    path = "CLAUDE.md"
    create { body = "generated\n" }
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

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "app@nonexistent-ref"}, false, home, kc)
	if err == nil {
		t.Fatal("runWorkspaceCreate succeeded with nonexistent ref, want error")
	}
	wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
	if zfs.Exists(wsDir) {
		t.Fatalf("checkout failure did not roll back workspace directory %s", wsDir)
	}

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "app"}, false, home, kc); err != nil {
		t.Fatalf("retry after rollback failed: %v", err)
	}
	if !zfs.Exists(filepath.Join(wsDir, "src", "app", ".git")) {
		t.Fatal("expected worktree checkout after retry")
	}
}

func TestRunWorkspaceCreate_existingWorkspaceUntouched(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	keep := filepath.Join(ws.Dir(), "keep.txt")
	mustWrite(t, keep, "important\n")

	t.Chdir(root)
	home := t.TempDir()
	err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat"}, false, home, zlock.NewGlobalKeychain(home))
	if !errors.Is(err, invocation.ErrWorkspaceExists) {
		t.Fatalf("runWorkspaceCreate(existing) = %v, want %v", err, invocation.ErrWorkspaceExists)
	}
	if got := readBack(t, keep); got != "important\n" {
		t.Errorf("existing workspace file = %q, want untouched", got)
	}
}

func TestRunWorkspaceServiceRm_rejectsNonWorkspaceableService(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
component "tools" {
  service "go" "lint" {
    runtime { cmd = ["lint"] }
  }
}

service "go" "tool" {
  runtime { cmd = ["tool"] }
}

service "go" "pkgtool" {
  package = "example.com/pkgtool@v1"
  runtime { cmd = ["pkgtool"] }
}
`)
	feat := mustWorkspaceName(t, "feat")
	ws := invocation.NewProject(root).Workspace(feat)
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, rel := range []string{"tool", "pkgtool", filepath.Join("tools", "lint")} {
		mustWrite(t, filepath.Join(ws.Dir(), "src", rel, "keep.txt"), "keep\n")
	}

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	for _, svc := range []string{"tool", "pkgtool"} {
		t.Run(svc, func(t *testing.T) {
			err := runWorkspaceServiceRm(t.Context(), discardLogger(), io.Discard, feat, []string{svc}, home, kc)
			if err == nil {
				t.Fatalf("runWorkspaceServiceRm(%q) succeeded, want error", svc)
			}
			if !strings.Contains(err.Error(), "no git/dir primary") {
				t.Errorf("error = %v, want no git/dir primary message", err)
			}
			if !zfs.Exists(filepath.Join(ws.Dir(), "src", svc, "keep.txt")) {
				t.Errorf("existing src/%s/keep.txt was deleted", svc)
			}
		})
	}

	t.Run("module skips non-workspaceable members", func(t *testing.T) {
		err := runWorkspaceServiceRm(t.Context(), discardLogger(), io.Discard, feat, []string{"tools"}, home, kc)
		if err == nil {
			t.Fatal("runWorkspaceServiceRm(tools) succeeded, want error")
		}
		if !strings.Contains(err.Error(), "no service of") {
			t.Errorf("error = %v, want no service checked out message", err)
		}
		if !zfs.Exists(filepath.Join(ws.Dir(), "src", "tools", "lint", "keep.txt")) {
			t.Error("existing src/tools/lint/keep.txt was deleted")
		}
	})
}

func TestWorkspaceTargets_rejectsLeadingDashRev(t *testing.T) {
	cases := map[string]string{
		"upload-pack option": "web@--upload-pack=evil",
		"short flag":         "web@-b",
		"single dash":        "web@-",
	}
	for hint, pick := range cases {
		t.Run(hint, func(t *testing.T) {
			if _, err := workspaceTargets(workspaceMetas(), []string{pick}); err == nil {
				t.Fatalf("workspaceTargets(%q) succeeded, want rejection", pick)
			}
		})
	}
}

func TestRunWorkspaceCreate_rollsBackPartialCheckoutWorktrees(t *testing.T) {
	ztest.AssertSystem(t)

	root := t.TempDir()
	repo1 := filepath.Join(root, "repos", "svc1")
	repo2 := filepath.Join(root, "repos", "svc2")
	initGitRepo(t, repo1, map[string]string{"main.go": "package main\n"})
	initGitRepo(t, repo2, map[string]string{"main.go": "package main\n"})

	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "svc1" {
  src { path = "./repos/svc1" }
  runtime { cmd = ["./svc1"] }
}

service "go" "svc2" {
  src { path = "./repos/svc2" }
  runtime { cmd = ["./svc2"] }
}
`)

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "svc1", "svc2@nonexistent-ref"}, false, home, kc)
	if err == nil {
		t.Fatal("runWorkspaceCreate succeeded with nonexistent ref for svc2, want error")
	}
	if !strings.Contains(err.Error(), "svc2") {
		t.Errorf("error = %v, want svc2 checkout failure", err)
	}

	wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
	if zfs.Exists(wsDir) {
		t.Fatalf("workspace directory still exists after rollback: %s", wsDir)
	}
	assertOnlyPrimaryWorktree(t, repo1)
	assertOnlyPrimaryWorktree(t, repo2)

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "svc1", "svc2"}, false, home, kc); err != nil {
		t.Fatalf("retry runWorkspaceCreate after rollback failed: %v", err)
	}
	for _, svc := range []string{"svc1", "svc2"} {
		if !zfs.Exists(filepath.Join(wsDir, "src", svc, ".git")) {
			t.Fatalf("expected %s worktree checkout after retry", svc)
		}
	}
}

func TestRunWorkspaceCreate_rollsBackLockedWorktreeFailure(t *testing.T) {
	ztest.AssertSystem(t)

	root := t.TempDir()
	repo := filepath.Join(root, "repos", "app")
	initGitRepo(t, repo, map[string]string{
		".gitattributes": "*.fail filter=boom\n",
		"x.fail":         "payload\n",
		"main.go":        "package main\n",
	})
	// Required failing smudge filter lets `git worktree add --lock --no-checkout`
	// succeed and then fails `git checkout` while the worktree is still locked.
	gitRun(t, repo, "config", "filter.boom.smudge", "false")
	gitRun(t, repo, "config", "filter.boom.required", "true")

	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "app" {
  src { path = "./repos/app" }
  runtime { cmd = ["./app"] }
}
`)

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "app"}, false, home, kc)
	if err == nil {
		t.Fatal("runWorkspaceCreate succeeded despite failing checkout filter, want error")
	}
	if !strings.Contains(err.Error(), "git checkout:") {
		t.Fatalf("error = %v, want failure after worktree add --lock (git checkout)", err)
	}

	wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
	if zfs.Exists(wsDir) {
		t.Fatalf("workspace directory still exists after rollback: %s", wsDir)
	}
	assertOnlyPrimaryWorktree(t, repo)

	gitRun(t, repo, "config", "--unset", "filter.boom.required")
	gitRun(t, repo, "config", "--unset", "filter.boom.smudge")

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "app"}, false, home, kc); err != nil {
		t.Fatalf("retry runWorkspaceCreate after clearing filter failed: %v", err)
	}
	if !zfs.Exists(filepath.Join(wsDir, "src", "app", ".git")) {
		t.Fatal("expected app worktree checkout after retry")
	}
}

func TestRunWorkspaceServiceAdd_cleansLockedFailedWorktree(t *testing.T) {
	ztest.AssertSystem(t)

	root := t.TempDir()
	repo1 := filepath.Join(root, "repos", "svc1")
	repo2 := filepath.Join(root, "repos", "svc2")
	initGitRepo(t, repo1, map[string]string{"main.go": "package main\n"})
	initGitRepo(t, repo2, map[string]string{
		".gitattributes": "*.fail filter=boom\n",
		"x.fail":         "payload\n",
		"main.go":        "package main\n",
	})
	gitRun(t, repo2, "config", "filter.boom.smudge", "false")
	gitRun(t, repo2, "config", "filter.boom.required", "true")

	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
service "go" "svc1" {
  src { path = "./repos/svc1" }
  runtime { cmd = ["./svc1"] }
}

service "go" "svc2" {
  src { path = "./repos/svc2" }
  runtime { cmd = ["./svc2"] }
}
`)

	t.Chdir(root)
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)

	if err := runWorkspaceCreate(t.Context(), discardLogger(), io.Discard, []string{"feat", "svc1"}, false, home, kc); err != nil {
		t.Fatalf("runWorkspaceCreate: %v", err)
	}
	wsDir := filepath.Join(root, invocation.WorkspacesDirName, "feat")
	userEdit := filepath.Join(wsDir, "src", "svc1", "user.txt")
	mustWrite(t, userEdit, "keep\n")

	feat := mustWorkspaceName(t, "feat")
	err := runWorkspaceServiceAdd(t.Context(), discardLogger(), io.Discard, feat, []string{"svc1", "svc2"}, home, kc)
	if err == nil {
		t.Fatal("runWorkspaceServiceAdd succeeded despite failing checkout filter, want error")
	}
	if !strings.Contains(err.Error(), "git checkout:") {
		t.Fatalf("error = %v, want failure after worktree add --lock (git checkout)", err)
	}
	if zfs.Exists(filepath.Join(wsDir, "src", "svc2")) {
		t.Fatal("failed svc2 worktree directory was left behind")
	}
	assertOnlyPrimaryWorktree(t, repo2)
	if got := readBack(t, userEdit); got != "keep\n" {
		t.Errorf("existing svc1 worktree was disturbed: %q", got)
	}
}

func TestRunWorkspaceRm_refusesWhenAlphaRunning(t *testing.T) {
	t.Run("alpha lock held requires --force", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		kc := zlock.NewGlobalKeychain(home)
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		inv, err := ws.Invocation()
		if err != nil {
			t.Fatalf("Invocation: %v", err)
		}
		unlock, err := kc.ForWorkspace(inv.StateDir).LockAlpha(t.Context())
		if err != nil {
			t.Fatalf("LockAlpha: %v", err)
		}
		defer unlock()

		t.Chdir(root)
		t.Setenv("ZORDON_HOME", home)
		t.Setenv("ZORDON_FORCE", "true")

		err = runWorkspaceRm(discardLogger(), []string{"feat"}, false, kc)
		if err == nil {
			t.Fatal("runWorkspaceRm succeeded while alpha.lock is held, want error")
		}
		if !strings.Contains(err.Error(), "zordon stop") || !strings.Contains(err.Error(), "--force") {
			t.Errorf("error = %q, want guidance to run zordon stop or pass --force", err.Error())
		}
		if !ws.Exists() {
			t.Fatal("workspace was removed despite active alpha.lock")
		}

		// CLI invocation without --force must still refuse even with ZORDON_FORCE=true.
		cmdNoForce, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmdNoForce.ParseAndRun(t.Context(), []string{"workspace", "rm", "feat"}, ff.WithEnvVarPrefix("ZORDON")); err == nil {
			t.Fatal("CLI workspace rm succeeded while alpha.lock is held, want error")
		}
		if !ws.Exists() {
			t.Fatal("workspace was removed via ZORDON_FORCE env var")
		}

		// Explicit --force succeeds.
		cmdForce, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmdForce.ParseAndRun(t.Context(), []string{"workspace", "rm", "--force", "feat"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
			t.Fatalf("CLI workspace rm --force: %v", err)
		}
		if ws.Exists() {
			t.Fatal("workspace still exists after --force")
		}
	})

	t.Run("-f short flag forces removal", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		kc := zlock.NewGlobalKeychain(home)
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "shortf"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		inv, err := ws.Invocation()
		if err != nil {
			t.Fatalf("Invocation: %v", err)
		}
		unlock, err := kc.ForWorkspace(inv.StateDir).LockAlpha(t.Context())
		if err != nil {
			t.Fatalf("LockAlpha: %v", err)
		}
		defer unlock()

		t.Chdir(root)
		t.Setenv("ZORDON_HOME", home)

		cmd, _ := buildRootCommand(commandIO{Stdout: io.Discard, Stderr: io.Discard})
		if err := cmd.ParseAndRun(t.Context(), []string{"workspace", "rm", "-f", "shortf"}, ff.WithEnvVarPrefix("ZORDON")); err != nil {
			t.Fatalf("CLI workspace rm -f: %v", err)
		}
		if ws.Exists() {
			t.Fatal("workspace still exists after -f")
		}
	})

	t.Run("live control socket requires --force", func(t *testing.T) {
		shortTmp := filepath.Join("/tmp", "zrm-"+filepath.Base(t.TempDir()))
		if err := zfs.EnsurePrivateDir(shortTmp); err != nil {
			t.Fatalf("EnsurePrivateDir: %v", err)
		}
		t.Cleanup(func() { _ = zfs.RemoveTree(shortTmp) })
		t.Setenv("TMPDIR", shortTmp)

		root := t.TempDir()
		home := t.TempDir()
		kc := zlock.NewGlobalKeychain(home)
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "sockws"))
		if err := ws.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
		inv, err := ws.Invocation()
		if err != nil {
			t.Fatalf("Invocation: %v", err)
		}
		if err := zfs.EnsurePrivateDir(inv.TmpDir); err != nil {
			t.Fatalf("EnsurePrivateDir(inv.TmpDir): %v", err)
		}
		ln, err := net.Listen("unix", inv.SocketPath())
		if err != nil {
			t.Fatalf("listen unix socket %s: %v", inv.SocketPath(), err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()

		t.Chdir(root)

		if err := runWorkspaceRm(discardLogger(), []string{"sockws"}, false, kc); err == nil {
			t.Fatal("runWorkspaceRm succeeded while control socket is live, want error")
		}
		if !ws.Exists() {
			t.Fatal("workspace was removed despite live control socket")
		}
		if err := runWorkspaceRm(discardLogger(), []string{"sockws"}, true, kc); err != nil {
			t.Fatalf("runWorkspaceRm(--force) with live socket: %v", err)
		}
		if ws.Exists() {
			t.Fatal("workspace still exists after --force")
		}
	})
}

func TestRunWorkspaceCreate_failureDoesNotMutateZordonLock(t *testing.T) {
	tmp := t.TempDir()
	upstream := filepath.Join(tmp, "upstream")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(upstream, "a", invocation.AlphasfileName), `
workspace "a" {
  file "cfg" {
    path = "settings.json"
    merge {
      data = { shared = "from-a" }
    }
  }
}
`)
	mustWrite(t, filepath.Join(upstream, "b", invocation.AlphasfileName), `
workspace "b" {
  file "cfg" {
    path = "settings.json"
    merge {
      data = { shared = "from-b" }
    }
  }
}
`)
	gitRun(t, upstream, "init", "-q", "-b", "main")
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	const repo = "github.com/acme/create-lock-check"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo+".git")

	t.Run("merge conflict leaves no workspaces dir or zordon.lock", func(t *testing.T) {
		p := filepath.Join(proj, "conflict")
		mustWrite(t, filepath.Join(p, invocation.AlphasfileName), `
require "`+repo+`" { ref = "main" }
workspace {
  import "`+repo+`/a" {}
  import "`+repo+`/b" {}
}
`)
		t.Chdir(p)
		var out strings.Builder
		err := runWorkspaceCreate(t.Context(), discardLogger(), &out, []string{"badws"}, false, home, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Fatal("runWorkspaceCreate(merge conflict) succeeded, want error")
		}
		if zfs.Exists(filepath.Join(p, invocation.WorkspacesDirName)) {
			t.Fatal("failed workspace create left workspaces/ directory behind")
		}
		if zfs.Exists(filepath.Join(p, alphasfile.LockFileName)) {
			t.Fatal("failed workspace create mutated/created zordon.lock")
		}
	})

	t.Run("unknown service pick leaves no zordon.lock", func(t *testing.T) {
		p := filepath.Join(proj, "badpick")
		mustWrite(t, filepath.Join(p, invocation.AlphasfileName), `
require "`+repo+`" { ref = "main" }
workspace {
  import "`+repo+`/a" {}
}
`)
		t.Chdir(p)
		var out strings.Builder
		err := runWorkspaceCreate(t.Context(), discardLogger(), &out, []string{"feat", "nonexistent-svc"}, false, home, zlock.NewGlobalKeychain(home))
		if err == nil {
			t.Fatal("runWorkspaceCreate(unknown pick) succeeded, want error")
		}
		if zfs.Exists(filepath.Join(p, alphasfile.LockFileName)) {
			t.Fatal("failed workspace create mutated/created zordon.lock")
		}
	})
}

func TestRunWorkspaceApply_caseMismatchedWorkspaceFlagRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "a" {
    path = "A.txt"
    create { body = "ws=${workspace.name}\n" }
  }
}
`)
	t.Chdir(root)
	kc := zlock.NewGlobalKeychain(home)
	var out strings.Builder
	if err := runWorkspaceCreate(t.Context(), discardLogger(), &out, []string{"Feat"}, false, home, kc); err != nil {
		t.Fatalf("runWorkspaceCreate(Feat): %v", err)
	}
	err := runWorkspaceApply(discardLogger(), &out, mustWorkspaceName(t, "feat"), false, false, false, false, home, kc)
	if err == nil {
		t.Fatal("runWorkspaceApply(--workspace=feat) on Feat succeeded, want error")
	}
	if got := readBack(t, filepath.Join(root, invocation.WorkspacesDirName, "Feat", "A.txt")); got != "ws=Feat\n" {
		t.Fatalf("workspaces/Feat/A.txt = %q, want 'ws=Feat\\n'", got)
	}
}

func TestRunWorkspaceRm_refusesWhenZordonLockHeld(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "busy"))
	if err := ws.Create(); err != nil {
		t.Fatalf("ws.Create: %v", err)
	}
	inv, err := ws.Invocation()
	if err != nil {
		t.Fatalf("ws.Invocation: %v", err)
	}
	kc := zlock.NewGlobalKeychain(home)
	unlock, err := kc.ForWorkspace(inv.StateDir).TryLockZordon()
	if err != nil {
		t.Fatalf("TryLockZordon: %v", err)
	}
	t.Chdir(root)

	if err := runWorkspaceRm(discardLogger(), []string{"busy"}, false, kc); err == nil {
		unlock()
		t.Fatal("runWorkspaceRm succeeded while zordon.lock is held, want error")
	}
	if !ws.Exists() {
		unlock()
		t.Fatal("workspace removed while zordon.lock was held")
	}
	unlock()

	if err := runWorkspaceRm(discardLogger(), []string{"busy"}, false, kc); err != nil {
		t.Fatalf("runWorkspaceRm after unlock: %v", err)
	}
	if ws.Exists() {
		t.Fatal("workspace still exists after unlocked rm")
	}
}

func TestRunWorkspaceCreate_pullUpdatesWorkspaceRepo(t *testing.T) {
	tmp := t.TempDir()
	wsUpstream := filepath.Join(tmp, "ws-repo")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(wsUpstream, "agentic", invocation.AlphasfileName), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "v1\n" }
  }
}
`)
	gitRun(t, wsUpstream, "init", "-q", "-b", "main")
	gitRun(t, wsUpstream, "add", "-A")
	gitRun(t, wsUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "v1")
	c1 := strings.TrimSpace(gitOutput(t, wsUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(wsUpstream, "agentic", invocation.AlphasfileName), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "v2\n" }
  }
}
`)
	gitRun(t, wsUpstream, "add", "-A")
	gitRun(t, wsUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "v2")
	c2 := strings.TrimSpace(gitOutput(t, wsUpstream, "rev-parse", "HEAD"))

	const repo = "github.com/acme/ws-create-pull"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+wsUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo+".git")

	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "`+repo+`" { ref = "main" }
workspace {
  import "`+repo+`/agentic" {}
}
`)
	lockPath := filepath.Join(proj, alphasfile.LockFileName)
	mustWrite(t, lockPath, `
repo "`+repo+`" {
  ref    = "main"
  commit = "`+c1+`"
}
`)
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	// Failing workspace create --pull (unknown service pick) leaves zordon.lock untouched at C1.
	var failOut strings.Builder
	if err := runWorkspaceCreate(t.Context(), discardLogger(), &failOut, []string{"badws", "no-such-svc"}, true, home, kc); err == nil {
		t.Fatal("runWorkspaceCreate(--pull, bad pick) succeeded, want error")
	}
	if lock := readBack(t, lockPath); !strings.Contains(lock, c1) || strings.Contains(lock, c2) {
		t.Fatalf("failed create --pull mutated zordon.lock:\n%s", lock)
	}

	// Succeeding workspace create --pull fetches C2, updates zordon.lock, and reports the lock move.
	var okOut strings.Builder
	if err := runWorkspaceCreate(t.Context(), discardLogger(), &okOut, []string{"feat"}, true, home, kc); err != nil {
		t.Fatalf("runWorkspaceCreate(--pull): %v", err)
	}
	if got := readBack(t, filepath.Join(proj, invocation.WorkspacesDirName, "feat", "DOC.md")); got != "v2\n" {
		t.Fatalf("DOC.md = %q, want 'v2\\n'", got)
	}
	if lock := readBack(t, lockPath); !strings.Contains(lock, c2) {
		t.Fatalf("zordon.lock not updated to C2 (%s):\n%s", c2, lock)
	}
	if !strings.Contains(okOut.String(), "->") || !strings.Contains(okOut.String(), repo) {
		t.Errorf("create --pull output missing lock change report:\n%s", okOut.String())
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

func initGitRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	mustDir(t, dir)
	for rel, body := range files {
		mustWrite(t, filepath.Join(dir, rel), body)
	}
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")
}

func assertOnlyPrimaryWorktree(t *testing.T, repo string) {
	t.Helper()
	ztest.AssertSystem(t)
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	list := string(out)
	var worktrees []string
	for line := range strings.SplitSeq(list, "\n") {
		if wt, ok := strings.CutPrefix(line, "worktree "); ok {
			worktrees = append(worktrees, wt)
		}
		if line == "locked" || strings.HasPrefix(line, "locked ") || line == "prunable" || strings.HasPrefix(line, "prunable ") {
			t.Fatalf("unexpected locked/prunable worktree state for %s:\n%s", repo, list)
		}
	}
	if len(worktrees) != 1 {
		t.Fatalf("expected only primary worktree for %s, got:\n%s", repo, list)
	}
	if entries, err := zfs.ReadDir(filepath.Join(repo, ".git", "worktrees")); err == nil && len(entries) > 0 {
		t.Fatalf("leftover admin entries in %s/.git/worktrees: %d", repo, len(entries))
	}
	wantRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", repo, err)
	}
	gotRepo, err := filepath.EvalSymlinks(worktrees[0])
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", worktrees[0], err)
	}
	if gotRepo != wantRepo {
		t.Fatalf("remaining worktree = %q, want primary %q", gotRepo, wantRepo)
	}
}
