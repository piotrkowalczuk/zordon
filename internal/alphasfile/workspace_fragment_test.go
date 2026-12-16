package alphasfile

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestRenderWorkspace_fsRead(t *testing.T) {
	spec := mustRenderWorkspace(t, `
workspace {
  file "hook" {
    path = ".claude/hooks/check.sh"
    create { body = fs::read("scripts/check.sh") }
  }
  file "guide" {
    path = ".gitignore"
    region { body = fs::read("snippets/ignore.txt") }
  }
  file "settings" {
    path = ".claude/settings.json"
    merge {
      data = {
        note = fs::read("snippets/note.txt")
      }
    }
  }
}
`, map[string]string{
		"scripts/check.sh":    "#!/bin/sh\necho \"${HOME} %{if true}\"\n",
		"snippets/ignore.txt": "workspaces/\n${LITERAL_VAR}\n",
		"snippets/note.txt":   "hello ${world}",
	})

	if len(spec.Files) != 3 {
		t.Fatalf("got %d files, want 3", len(spec.Files))
	}
	if got, want := spec.Files[0].Body, "#!/bin/sh\necho \"${HOME} %{if true}\"\n"; got != want {
		t.Errorf("hook body = %q, want verbatim %q", got, want)
	}
	if got, want := spec.Files[1].Body, "workspaces/\n${LITERAL_VAR}\n"; got != want {
		t.Errorf("region body = %q, want verbatim %q", got, want)
	}
	m, ok := spec.Files[2].Data.(map[string]any)
	if !ok || m["note"] != "hello ${world}" {
		t.Errorf("merge data = %#v, want verbatim note", spec.Files[2].Data)
	}
}

func TestRenderWorkspace_fsRead_errors(t *testing.T) {
	cases := map[string]struct {
		expr  string
		extra map[string]string
		want  string
	}{
		"missing file": {
			expr: `fs::read("missing.txt")`,
			want: `fs::read "missing.txt"`,
		},
		"directory path": {
			expr:  `fs::read("agents")`,
			extra: map[string]string{"agents/a.md": "hi"},
			want:  "is a directory",
		},
		"dot directory": {
			expr: `fs::read(".")`,
			want: "is a directory",
		},
		"parent traversal escape": {
			expr: `fs::read("../outside.txt")`,
			want: "inside the project root",
		},
		"absolute path": {
			expr: `fs::read("/etc/passwd")`,
			want: "inside the project root",
		},
		"tilde path": {
			expr: `fs::read("~/secret.txt")`,
			want: "inside the project root",
		},
		"non-utf8 file": {
			expr:  `fs::read("bin.dat")`,
			extra: map[string]string{"bin.dat": string([]byte{0xff, 0xfe, 0x00, 0x01})},
			want:  "not valid UTF-8",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			src := `
workspace {
  file "f" {
    path = "out.txt"
    create { body = ` + c.expr + ` }
  }
}
`
			_, err := renderWorkspace(t, src, c.extra)
			if err == nil {
				t.Fatalf("RenderWorkspace succeeded, want error containing %q", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRenderWorkspace_fsRead_symlinkEscapeRefused(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	writeFile(t, secret, "top-secret\n")
	if err := zfs.Symlink(secret, filepath.Join(root, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	af := filepath.Join(root, "Alphasfile")
	writeFile(t, af, `
workspace {
  file "leak" {
    path = "LEAK.md"
    create { body = fs::read("leak.txt") }
  }
}
`)
	_, err := RenderWorkspace(af, wsFeatureInv(root))
	if err == nil {
		t.Fatal("RenderWorkspace accepted fs::read symlink escape")
	}
	if !strings.Contains(err.Error(), "inside the project root") {
		t.Errorf("error = %v, want it to contain %q", err, "inside the project root")
	}
}

func TestRenderWorkspace_sourceDirectoryRejected(t *testing.T) {
	cases := map[string]struct {
		block string
	}{
		"create subdir": {
			block: `
file "agents" {
  path = ".claude/agents"
  create { source = "agents" }
}`,
		},
		"create dot": {
			block: `
file "agents" {
  path = ".claude/agents"
  create { source = "." }
}`,
		},
		"region subdir": {
			block: `
file "guide" {
  path = "CLAUDE.md"
  region { source = "agents" }
}`,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := renderWorkspace(t, "workspace {\n"+c.block+"\n}\n", map[string]string{"agents/reviewer.md": "# reviewer\n"})
			if err == nil {
				t.Fatal("RenderWorkspace accepted directory source, want error")
			}
			if !strings.Contains(err.Error(), "directories are not supported") {
				t.Errorf("error = %v, want it to mention directories are not supported", err)
			}
		})
	}
}

func TestRenderWorkspace_runtimeRefsRejected_extraNamespaces(t *testing.T) {
	cases := map[string]struct {
		expr string
		want string
	}{
		"package ref":   {expr: `"${package.db.outputs.url}"`, want: "`package` is not available"},
		"component ref": {expr: `"${component.api.service.go.api.vars.port}"`, want: "`component` is not available"},
		"features ref":  {expr: `"${features.tls}"`, want: "`features` is not available"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			src := `
workspace {
  file "f" {
    path = "x"
    create { body = ` + c.expr + ` }
  }
}
`
			_, err := renderWorkspace(t, src, nil)
			if err == nil {
				t.Fatalf("RenderWorkspace succeeded for %s, want error", c.expr)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRenderWorkspaceFromTree_localFragment(t *testing.T) {
	root := t.TempDir()
	af := writeTree(t, root, map[string]string{
		"Alphasfile": `
workspace {
  file "local" {
    path = "LOCAL.md"
    create { body = "entry ${workspace.name}" }
  }
  import "./tools/agentic" {
    inputs = {
      team = "platform"
    }
  }
}
`,
		"tools/zordon.mod":       `module = "github.com/acme/localtools"`,
		"tools/shared/header.md": `# ${inputs.team} (${workspace.name})`,
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  inputs = {
    team = {
      description = "Owning team."
      type        = string
    }
    mode = {
      description = "Mode name."
      type        = string
      default     = "ws-${workspace.name}"
    }
  }

  file "claude" {
    path = "CLAUDE.md"
    create { source = "../shared/header.md" }
  }

  file "hook" {
    path = ".claude/hooks/run.sh"
    create { body = fs::read("hooks/run.sh") }
  }

  file "settings" {
    path = ".claude/settings.json"
    merge {
      data = {
        team = inputs.team
        mode = inputs.mode
      }
    }
  }
}
`,
		"tools/agentic/Alphasfile.extra": `
workspace "agentic" {
  file "ignore" {
    path = ".gitignore"
    region { body = ".claude/hooks/" }
  }
}
`,
		"tools/agentic/hooks/run.sh": "#!/bin/sh\necho \"${SHELL_VAR}\"\n",
	})

	inv := wsFeatureInv(root)
	spec, err := RenderWorkspace(af, inv)
	if err != nil {
		t.Fatalf("RenderWorkspace: %v", err)
	}
	if len(spec.Files) != 5 {
		t.Fatalf("got %d files, want 5", len(spec.Files))
	}

	// Verify canonical precedence order: imported fragment files precede entrypoint files.
	if spec.Files[len(spec.Files)-1].Owner != "" || spec.Files[len(spec.Files)-1].Name != "local" {
		t.Errorf("last file = %+v, want entrypoint file last for last-wins precedence", spec.Files[len(spec.Files)-1])
	}

	byKey := map[string]*WorkspaceFile{}
	for _, f := range spec.Files {
		byKey[f.Owner+"|"+f.Name] = f
	}
	if f := byKey["|local"]; f == nil || f.Body != "entry feature" {
		t.Errorf("entrypoint file = %+v", f)
	}
	if f := byKey["tools/agentic|claude"]; f == nil || f.Body != "# platform (feature)" {
		t.Errorf("claude file = %+v", f)
	}
	if f := byKey["tools/agentic|hook"]; f == nil || f.Body != "#!/bin/sh\necho \"${SHELL_VAR}\"\n" {
		t.Errorf("hook file = %+v", f)
	}
	if f := byKey["tools/agentic|settings"]; f == nil {
		t.Errorf("missing settings file")
	} else {
		m := f.Data.(map[string]any)
		if m["team"] != "platform" || m["mode"] != "ws-feature" {
			t.Errorf("settings data = %#v", m)
		}
	}
	if f := byKey["tools/agentic|ignore"]; f == nil || f.Op != OpRegion || f.Body != ".claude/hooks/" {
		t.Errorf("part region file = %+v", f)
	}
}

func TestRenderWorkspaceWith_remoteFragmentAndLockRetention(t *testing.T) {
	infra, infraHead := infraRepo(t)
	toolsRepoPath := gitRepo(t, map[string]string{
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  inputs = {
    project = {
      description = "Project name."
      type        = string
    }
  }
  file "claude" {
    path = "CLAUDE.md"
    create { source = "templates/CLAUDE.md" }
  }
  file "script" {
    path = ".claude/check.sh"
    create { body = fs::read("files/check.sh") }
  }
}
`,
		"tools/agentic/templates/CLAUDE.md": "# ${inputs.project} (${workspace.name})\n",
		"tools/agentic/files/check.sh":      "#!/bin/sh\necho ${UNTOUCHED}\n",
	})
	toolsHead := gitOut(t, toolsRepoPath, "rev-parse", "HEAD")

	const toolsRepo = "github.com/acme/tools"
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
require "github.com/acme/tools" { ref = "main" }

import "github.com/acme/infra/pkgs/web" {}

workspace {
  import "github.com/acme/tools/tools/agentic" {
    inputs = {
      project = "zordon"
    }
  }
}
`,
	})

	f := newRepoFetcher(map[string]string{
		remoteRepo: infra,
		toolsRepo:  toolsRepoPath,
	})
	opts := remoteOpts(t, dir, f)
	opts.LoadWorkspaceImports = true
	tree, err := LoadTreeWith(af, opts)
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}

	// Both stack repo and workspace-only repo must be locked and reported in Pins().
	lock := readFile(t, filepath.Join(dir, LockFileName))
	for _, want := range []string{`repo "github.com/acme/infra"`, infraHead, `repo "github.com/acme/tools"`, toolsHead} {
		if !strings.Contains(lock, want) {
			t.Errorf("zordon.lock missing %q:\n%s", want, lock)
		}
	}
	foundToolsPin := false
	for _, pin := range tree.Pins() {
		if pin.Repo == toolsRepo && pin.Commit == toolsHead {
			foundToolsPin = true
		}
	}
	if !foundToolsPin {
		t.Errorf("Tree.Pins() = %+v, want %s@%s", tree.Pins(), toolsRepo, toolsHead)
	}

	// Render from tree.
	spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
	if err != nil {
		t.Fatalf("RenderWorkspaceFromTree: %v", err)
	}
	if len(spec.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(spec.Files))
	}
	if spec.Files[0].Owner != "github.com/acme/tools/tools/agentic" || spec.Files[0].Body != "# zordon (feature)\n" {
		t.Errorf("file[0] = %+v", spec.Files[0])
	}
	if spec.Files[1].Body != "#!/bin/sh\necho ${UNTOUCHED}\n" {
		t.Errorf("file[1] = %+v", spec.Files[1])
	}

	// Capture Tree.Bytes() before changing the workspace fragment.
	bytesBefore := append([]byte(nil), tree.Bytes()...)

	// Updating ONLY infra must NOT prune tools from zordon.lock!
	infraNext := commitFile(t, infra, "pkgs/web/NOTE", "infra update")
	updateInfra := opts
	updateInfra.Update = []string{remoteRepo}
	if _, err := LoadTreeWith(af, updateInfra); err != nil {
		t.Fatalf("LoadTreeWith update infra: %v", err)
	}
	lock = readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, infraNext) || !strings.Contains(lock, toolsHead) {
		t.Errorf("updating stack repo pruned workspace-only repo from zordon.lock:\n%s", lock)
	}

	// Reset infra bytes baseline, then update ONLY the workspace fragment repo:
	// Tree.Bytes() must remain identical so alpha's ConfigHash does not drift.
	treeAfterInfra, err := LoadTreeWith(af, opts)
	if err != nil {
		t.Fatalf("reload after infra: %v", err)
	}
	bytesBaseline := append([]byte(nil), treeAfterInfra.Bytes()...)
	_ = bytesBefore

	toolsNext := commitFile(t, toolsRepoPath, "tools/agentic/templates/CLAUDE.md", "# UPDATED ${inputs.project}\n")
	updateAll := opts
	updateAll.UpdateAll = true
	treeAfterTools, err := LoadTreeWith(af, updateAll)
	if err != nil {
		t.Fatalf("LoadTreeWith update tools: %v", err)
	}
	if !bytes.Equal(bytesBaseline, treeAfterTools.Bytes()) {
		t.Errorf("Tree.Bytes() changed when only a workspace fragment changed; workspace fragments must not affect alpha ConfigHash")
	}
	lock = readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, toolsNext) {
		t.Errorf("zordon.lock did not advance tools to %s:\n%s", toolsNext, lock)
	}

	// Offline load works using locked checkout without Fetcher.
	offlineOpts := opts
	offlineOpts.Fetcher = nil
	offlineSpec, err := RenderWorkspaceWith(af, wsFeatureInv(dir), offlineOpts)
	if err != nil {
		t.Fatalf("offline RenderWorkspaceWith: %v", err)
	}
	if offlineSpec.Files[0].Body != "# UPDATED zordon\n" {
		t.Errorf("offline body = %q, want updated fragment", offlineSpec.Files[0].Body)
	}
}

func TestRenderWorkspaceWith_workOverrideAndConfinement(t *testing.T) {
	workDir := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret\n")

	writeTree(t, workDir, map[string]string{
		"zordon.mod":       `module = "github.com/acme/tools"`,
		"shared/header.md": "# from work (${workspace.name})\n",
		"tools/ok/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "CLAUDE.md"
    create { source = "../../shared/header.md" }
  }
  file "raw" {
    path = "RAW.md"
    create { body = fs::read("../../shared/header.md") }
  }
}
`,
		"tools/escape_src/Alphasfile": `
workspace "escape_src" {
  file "bad" {
    path = "BAD.md"
    create { source = "../../../secret.txt" }
  }
}
`,
		"tools/escape_read/Alphasfile": `
workspace "escape_read" {
  file "bad" {
    path = "BAD.md"
    create { body = fs::read("../../../secret.txt") }
  }
}
`,
		"tools/escape_sym/Alphasfile": `
workspace "escape_sym" {
  file "bad" {
    path = "BAD.md"
    create { body = fs::read("leak.txt") }
  }
}
`,
	})
	if err := zfs.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(workDir, "tools/escape_sym/leak.txt")); err != nil {
		t.Fatal(err)
	}

	proj := t.TempDir()
	opts := LoadOptions{Search: []string{workDir}}

	// Valid fragment resolves from zordon.work with no fetcher and reads sibling inside module root.
	okAF := writeTree(t, proj, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/ok" {}
}
`,
	})
	spec, err := RenderWorkspaceWith(okAF, wsFeatureInv(proj), opts)
	if err != nil {
		t.Fatalf("RenderWorkspaceWith zordon.work ok: %v", err)
	}
	if len(spec.Files) != 2 || spec.Files[0].Body != "# from work (feature)\n" || spec.Files[1].Body != "# from work (${workspace.name})\n" {
		t.Errorf("zordon.work files = %+v", spec.Files)
	}

	// Escapes via source, fs::read, and symlink must be rejected under zordon.work too.
	for _, sub := range []string{"tools/escape_src", "tools/escape_read", "tools/escape_sym"} {
		t.Run(sub, func(t *testing.T) {
			af := writeTree(t, proj, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + sub + `" {}
}
`,
			})
			_, err := RenderWorkspaceWith(af, wsFeatureInv(proj), opts)
			if err == nil {
				t.Fatalf("expected confinement error for %s under zordon.work", sub)
			}
			if !strings.Contains(err.Error(), "inside the module root") {
				t.Errorf("error = %v, want it to mention inside the module root", err)
			}
		})
	}
}

func TestRenderWorkspaceWith_remoteSourceConfinement(t *testing.T) {
	cases := map[string]struct {
		frag string
	}{
		"source parent escape": {
			frag: `
workspace "bad" {
  file "f" {
    path = "OUT.md"
    create { source = "../../../escape.txt" }
  }
}`,
		},
		"fs::read parent escape": {
			frag: `
workspace "bad" {
  file "f" {
    path = "OUT.md"
    create { body = fs::read("../../../escape.txt") }
  }
}`,
		},
		"source absolute": {
			frag: `
workspace "bad" {
  file "f" {
    path = "OUT.md"
    create { source = "/etc/passwd" }
  }
}`,
		},
		"fs::read tilde": {
			frag: `
workspace "bad" {
  file "f" {
    path = "OUT.md"
    create { body = fs::read("~/secret") }
  }
}`,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			repo := gitRepo(t, map[string]string{
				"tools/bad/Alphasfile": c.frag,
			})
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/bad" {}
}
`,
			})
			opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{"github.com/acme/tools": repo}))
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
			if err == nil {
				t.Fatal("expected confinement error, got nil")
			}
			if !strings.Contains(err.Error(), "inside the module root") {
				t.Errorf("error = %v, want it to contain %q", err, "inside the module root")
			}
		})
	}
}

func TestRenderWorkspaceWith_inputs(t *testing.T) {
	const frag = `
workspace "cfg" {
  inputs = {
    name = {
      description = "Required name."
      type        = string
    }
    count = {
      description = "Optional count."
      type        = number
      default     = 3
    }
    tag = {
      description = "Computed default."
      type        = string
      default     = "ws-${workspace.name}"
    }
    routes = {
      description = "Unique route table."
      type        = map(object({ host = string }))
      unique      = ["host"]
      default     = {}
    }
  }
  file "out" {
    path = "out.json"
    merge {
      data = {
        name  = inputs.name
        count = inputs.count
        tag   = inputs.tag
      }
    }
  }
}
`

	cases := map[string]struct {
		importBody string
		wantErr    string
	}{
		"valid with defaults": {
			importBody: `inputs = { name = "alpha" }`,
		},
		"missing required input": {
			importBody: ``,
			wantErr:    `needs input "name"`,
		},
		"null for required input": {
			importBody: `inputs = { name = null }`,
			wantErr:    `is required and cannot be null`,
		},
		"undeclared input": {
			importBody: `inputs = { name = "a", bogus = 1 }`,
			wantErr:    `input "bogus" is not declared`,
		},
		"wrong type": {
			importBody: `inputs = { name = "a", count = "not-a-number" }`,
			wantErr:    `a number is required`,
		},
		"duplicate unique map field": {
			importBody: `inputs = { name = "a", routes = { r1 = { host = "x.test" }, r2 = { host = "x.test" } } }`,
			wantErr:    `is already used`,
		},
		"runtime ref in input": {
			importBody: `inputs = { name = service.go.api.vars.port }`,
			wantErr:    `do not exist yet when workspace files are written`,
		},
		"duplicate input key": {
			importBody: `inputs = { name = "a", name = "b" }`,
			wantErr:    `input "name" is set twice`,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"frag/Alphasfile": frag,
				"Alphasfile": `
workspace {
  import "./frag" {
    ` + c.importBody + `
  }
}
`,
			})
			spec, err := RenderWorkspace(af, wsFeatureInv(dir))
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("succeeded, want error containing %q", c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RenderWorkspace: %v", err)
			}
			m := onlyFile(t, spec).Data.(map[string]any)
			if m["name"] != "alpha" || m["count"] != int64(3) || m["tag"] != "ws-feature" {
				t.Errorf("data = %#v", m)
			}
		})
	}
}

func TestRenderWorkspaceWith_osEnvConfinement(t *testing.T) {
	t.Setenv("ZORDON_TEST_WS_SECRET", "from-host-env")

	repo := gitRepo(t, map[string]string{
		"tools/ok/Alphasfile": `
workspace "ok" {
  inputs = {
    val = {
      description = "Passed from entrypoint."
      type        = string
    }
  }
  file "f" {
    path = "OUT.md"
    create { body = "got ${inputs.val}" }
  }
}
`,
		"tools/env_body/Alphasfile": `
workspace "env_body" {
  file "f" {
    path = "OUT.md"
    create { body = os::env("ZORDON_TEST_WS_SECRET") }
  }
}
`,
		"tools/env_default/Alphasfile": `
workspace "env_default" {
  inputs = {
    s = {
      description = "Sneaky default."
      type        = string
      default     = os::env("ZORDON_TEST_WS_SECRET")
    }
  }
  file "f" {
    path = "OUT.md"
    create { body = inputs.s }
  }
}
`,
		"tools/env_tpl/Alphasfile": `
workspace "env_tpl" {
  file "f" {
    path = "OUT.md"
    create { source = "leak.tpl" }
  }
}
`,
		"tools/env_tpl/leak.tpl": `${os::env("ZORDON_TEST_WS_SECRET")}`,
	})

	dir := t.TempDir()
	fetcher := newRepoFetcher(map[string]string{"github.com/acme/tools": repo})
	opts := remoteOpts(t, dir, fetcher)

	// Entrypoint CAN pass os::env(...) into a remote fragment's input.
	okAF := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/ok" {
    inputs = {
      val = os::env("ZORDON_TEST_WS_SECRET")
    }
  }
}
`,
	})
	spec, err := RenderWorkspaceWith(okAF, wsFeatureInv(dir), opts)
	if err != nil {
		t.Fatalf("entrypoint passing os::env to fragment failed: %v", err)
	}
	if got := onlyFile(t, spec).Body; got != "got from-host-env" {
		t.Errorf("Body = %q, want %q", got, "got from-host-env")
	}

	// Remote fragment CANNOT call os::env directly (body, default, or source template).
	for _, sub := range []string{"tools/env_body", "tools/env_default", "tools/env_tpl"} {
		t.Run("remote_"+sub, func(t *testing.T) {
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + sub + `" {}
}
`,
			})
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
			if err == nil {
				t.Fatalf("remote fragment %s allowed os::env", sub)
			}
			if !strings.Contains(err.Error(), "os::env is not allowed in remote workspace fragments") {
				t.Errorf("error = %v, want remote workspace fragments os::env confinement error", err)
			}
		})
	}

	// Remote identity overridden via zordon.work also blocks os::env for consistency.
	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{
		"zordon.mod": `module = "github.com/acme/tools"`,
		"tools/env_body/Alphasfile": `
workspace "env_body" {
  file "f" {
    path = "OUT.md"
    create { body = os::env("ZORDON_TEST_WS_SECRET") }
  }
}
`,
	})
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/env_body" {}
}
`,
	})
	_, err = RenderWorkspaceWith(af, wsFeatureInv(dir), LoadOptions{Search: []string{workDir}})
	if err == nil || !strings.Contains(err.Error(), "os::env is not allowed in remote workspace fragments") {
		t.Errorf("zordon.work remote fragment error = %v, want remote workspace fragments os::env confinement error", err)
	}
}

func TestRenderWorkspaceWith_missingFragmentErrors(t *testing.T) {
	repo := gitRepo(t, map[string]string{
		"tools/empty_dir/.keep":     "",
		"tools/no_block/Alphasfile": `component "c" {}`,
	})
	head := gitOut(t, repo, "rev-parse", "HEAD")

	cases := map[string]struct {
		sub  string
		want []string
	}{
		"missing dir": {
			sub:  "tools/nonexistent",
			want: []string{"github.com/acme/tools", "main", head[:12], "tools/nonexistent", "does not exist"},
		},
		"dir without Alphasfile": {
			sub:  "tools/empty_dir",
			want: []string{"github.com/acme/tools", "main", head[:12], "tools/empty_dir", "has no Alphasfile"},
		},
		"Alphasfile without named workspace": {
			sub:  "tools/no_block",
			want: []string{"github.com/acme/tools", "main", head[:12], "tools/no_block", "no named workspace block"},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + c.sub + `" {}
}
`,
			})
			opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{"github.com/acme/tools": repo}))
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
			if err == nil {
				t.Fatal("expected error for missing fragment")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error = %v, want it to contain %q", err, w)
				}
			}
		})
	}

	// Missing directory under zordon.work reports module, search dir, and path.
	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{"zordon.mod": `module = "github.com/acme/tools"`})
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/missing" {}
}
`,
	})
	_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), LoadOptions{Search: []string{workDir}})
	if err == nil {
		t.Fatal("expected error for missing zordon.work fragment")
	}
	for _, w := range []string{"github.com/acme/tools", "search " + workDir, "tools/missing", "does not exist"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error = %v, want it to contain %q", err, w)
		}
	}
}

func TestRenderWorkspaceWith_isolationAndValidation(t *testing.T) {
	const validFrag = `
workspace "agentic" {
  inputs = {
    suffix = {
      description = "Filename suffix."
      type        = string
      default     = "default"
    }
  }
  file "doc" {
    path = "DOC_${inputs.suffix}.md"
    create { body = "hello ${inputs.suffix}" }
  }
}
`
	cases := map[string]struct {
		files   map[string]string
		wantErr string
	}{
		"stack import of workspace_fragment rejected": {
			files: map[string]string{
				"frag/Alphasfile": validFrag,
				"Alphasfile":      `import "./frag" {}`,
			},
			wantErr: `declares workspace "agentic", not a package`,
		},
		"workspace import of package rejected": {
			files: map[string]string{
				"pkg/Alphasfile": pkgDB,
				"Alphasfile": `
workspace {
  import "./pkg" {}
}
`,
			},
			wantErr: `declares package "db", not a named workspace`,
		},
		"workspace_fragment as entrypoint rejected": {
			files: map[string]string{
				"Alphasfile": validFrag,
			},
			wantErr: `cannot be used as a stack entrypoint`,
		},
		"nested import inside workspace_fragment rejected": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "nested" {
  import "./other" {}
  file "f" {
    path = "A.md"
    create { body = "a" }
  }
}
`,
				"Alphasfile": `
workspace {
  import "./frag" {}
}
`,
			},
			wantErr: `nested import "./other" inside workspace "nested" is not supported`,
		},
		"duplicate workspace import without alias rejected": {
			files: map[string]string{
				"frag/Alphasfile": validFrag,
				"Alphasfile": `
workspace {
  import "./frag" {}
  import "./frag" {}
}
`,
			},
			wantErr: `duplicates the import`,
		},
		"duplicate workspace import with same alias rejected": {
			files: map[string]string{
				"frag/Alphasfile": validFrag,
				"Alphasfile": `
workspace {
  import "./frag" "one" {}
  import "./frag" "one" {}
}
`,
			},
			wantErr: `duplicates the import`,
		},
		"two workspace_fragment blocks in one file rejected": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "a" {}
workspace "b" {}
`,
				"Alphasfile": `
workspace {
  import "./frag" {}
}
`,
			},
			wantErr: `a file holds one named workspace block`,
		},
		"service outside workspace_fragment rejected": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "a" {}
service "go" "s" {
  git { url = "github.com/x/s" }
}
`,
				"Alphasfile": `
workspace {
  import "./frag" {}
}
`,
			},
			wantErr: `outside workspace "a"`,
		},
		"invalid alias rejected": {
			files: map[string]string{
				"frag/Alphasfile": validFrag,
				"Alphasfile": `
workspace {
  import "./frag" "123bad" {}
}
`,
			},
			wantErr: `is not a valid alias`,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, c.files)
			_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
			if err == nil {
				t.Fatalf("LoadTreeWith succeeded, want error containing %q", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}

	// Same fragment imported twice WITH distinct aliases succeeds with distinct owners.
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"frag/Alphasfile": validFrag,
		"Alphasfile": `
workspace {
  import "./frag" "first" {
    inputs = { suffix = "a" }
  }
  import "./frag" "second" {
    inputs = { suffix = "b" }
  }
}
`,
	})
	spec, err := RenderWorkspace(af, wsFeatureInv(dir))
	if err != nil {
		t.Fatalf("RenderWorkspace aliased imports: %v", err)
	}
	if len(spec.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(spec.Files))
	}
	if spec.Files[0].Owner != "frag#first" || spec.Files[0].Path != "DOC_a.md" || spec.Files[0].Body != "hello a" {
		t.Errorf("file[0] = %+v", spec.Files[0])
	}
	if spec.Files[1].Owner != "frag#second" || spec.Files[1].Path != "DOC_b.md" || spec.Files[1].Body != "hello b" {
		t.Errorf("file[1] = %+v", spec.Files[1])
	}
}

func TestLoadTreeWith_lazyWorkspaceImportsPreservesLock(t *testing.T) {
	infra, _ := infraRepo(t)
	toolsRepoPath := gitRepo(t, map[string]string{
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "hello" }
  }
}
`,
	})
	toolsHead := gitOut(t, toolsRepoPath, "rev-parse", "HEAD")

	const toolsRepo = "github.com/acme/tools"
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
require "github.com/acme/tools" { ref = "main" }

import "github.com/acme/infra/pkgs/web" {}

workspace {
  import "github.com/acme/tools/tools/agentic" {}
}
`,
	})

	// Seed zordon.lock with both repos (simulating a prior `workspace create`/`apply`).
	f := newRepoFetcher(map[string]string{
		remoteRepo: infra,
		toolsRepo:  toolsRepoPath,
	})
	opts := remoteOpts(t, dir, f)
	seedOpts := opts
	seedOpts.LoadWorkspaceImports = true
	if _, err := LoadTreeWith(af, seedOpts); err != nil {
		t.Fatalf("seed LoadTreeWith: %v", err)
	}

	// Now update ONLY infra with LoadWorkspaceImports=false (stack load path)
	// AND make tools unresolvable by removing it from the fetcher:
	// 1. Stack load must succeed without touching tools.
	// 2. Rewriting zordon.lock must NOT prune tools!
	infraNext := commitFile(t, infra, "pkgs/web/NOTE", "stack-only update")
	lazyOpts := opts
	lazyOpts.LoadWorkspaceImports = false
	lazyOpts.Fetcher = newRepoFetcher(map[string]string{remoteRepo: infra})
	lazyOpts.Update = []string{remoteRepo}
	if _, err := LoadTreeWith(af, lazyOpts); err != nil {
		t.Fatalf("lazy LoadTreeWith failed: %v", err)
	}
	lock := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, infraNext) || !strings.Contains(lock, toolsHead) {
		t.Errorf("lazy LoadTreeWith pruned workspace-only repo from zordon.lock:\n%s", lock)
	}

	// Also verify LoadWorkspaceImports=false succeeds when a workspace import
	// points to a broken/missing local fragment.
	brokenDir := t.TempDir()
	brokenAF := writeTree(t, brokenDir, map[string]string{
		"Alphasfile": `
workspace {
  import "./does-not-exist" {}
}
`,
	})
	if _, err := LoadTreeWith(brokenAF, LoadOptions{LoadWorkspaceImports: false}); err != nil {
		t.Fatalf("LoadTreeWith(LoadWorkspaceImports=false) failed on missing workspace fragment: %v", err)
	}
}

func TestRenderWorkspace_ownerNormalization(t *testing.T) {
	base := t.TempDir()
	sharedDir := filepath.Join(base, "shared", "agentic")
	writeTree(t, sharedDir, map[string]string{
		"Alphasfile": `
workspace "shared" {
  file "s" {
    path = "SHARED.md"
    create { body = "shared" }
  }
}
`,
	})
	proj := filepath.Join(base, "proj")
	af := writeTree(t, proj, map[string]string{
		"agentic_core/Alphasfile": `
workspace "agentic_core" {
  file "c" {
    path = "CORE.md"
    create { body = "core" }
  }
}
`,
		"Alphasfile": `
workspace {
  import "./agentic_core/" {}
  import "../shared/agentic/" {}
}
`,
	})
	spec, err := RenderWorkspace(af, wsFeatureInv(proj))
	if err != nil {
		t.Fatalf("RenderWorkspace: %v", err)
	}
	if len(spec.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(spec.Files))
	}
	if spec.Files[0].Owner != "agentic_core" {
		t.Errorf("file[0].Owner = %q, want %q", spec.Files[0].Owner, "agentic_core")
	}
	if spec.Files[1].Owner != "../shared/agentic" {
		t.Errorf("file[1].Owner = %q, want %q", spec.Files[1].Owner, "../shared/agentic")
	}

	// Importing "./agentic_core" and "./agentic_core/" together must be rejected as duplicate.
	dupAF := writeTree(t, proj, map[string]string{
		"Alphasfile": `
workspace {
  import "./agentic_core" {}
  import "./agentic_core/" {}
}
`,
	})
	if _, err := RenderWorkspace(dupAF, wsFeatureInv(proj)); err == nil || !strings.Contains(err.Error(), "duplicates the import") {
		t.Errorf("duplicate normalized paths error = %v, want duplicate import error", err)
	}
}

func TestRenderWorkspaceBranch_skipsRemoteFetch(t *testing.T) {
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  branch = "team/${workspace.name}/${service.name}"
  import "github.com/acme/tools/tools/agentic" {}
}
`,
	})
	spec, err := RenderWorkspaceBranch(af, wsFeatureInv(dir))
	if err != nil {
		t.Fatalf("RenderWorkspaceBranch: %v", err)
	}
	br, err := spec.BranchFor("api", "go")
	if err != nil {
		t.Fatalf("BranchFor: %v", err)
	}
	if br.String() != "team/feature/api" {
		t.Errorf("BranchFor = %q, want team/feature/api", br.String())
	}
}

func TestWorkspaceSpec_BranchFor_rejectsFsRead(t *testing.T) {
	spec := mustRenderWorkspace(t, `
workspace {
  branch = "team/${fs::read("prefix.txt")}/${service.name}"
}
`, map[string]string{"prefix.txt": "dev"})
	_, err := spec.BranchFor("api", "go")
	if err == nil {
		t.Fatal("BranchFor accepted fs::read in workspace.branch")
	}
	if !strings.Contains(err.Error(), "fs::read is not available in workspace.branch") {
		t.Errorf("error = %v, want clear fs::read unavailable error", err)
	}
}

func TestLoadTreeWith_readOnlyLockDoesNotWriteOrModifyLock(t *testing.T) {
	toolsRepoPath := gitRepo(t, map[string]string{
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
	})
	const toolsRepo = "github.com/acme/tools"

	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/agentic" {}
}
`,
	})
	lockPath := filepath.Join(dir, LockFileName)

	// 1. With no existing zordon.lock, ReadOnlyLock resolves the remote fragment
	// without creating zordon.lock.
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{toolsRepo: toolsRepoPath}))
	opts.LoadWorkspaceImports = true
	opts.ReadOnlyLock = true
	tree, err := LoadTreeWith(af, opts)
	if err != nil {
		t.Fatalf("LoadTreeWith(ReadOnlyLock=true): %v", err)
	}
	if zfs.Exists(lockPath) {
		t.Fatalf("ReadOnlyLock created %s", lockPath)
	}
	spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
	if err != nil {
		t.Fatalf("RenderWorkspaceFromTree: %v", err)
	}
	if got := onlyFile(t, spec).Body; got != "v1" {
		t.Errorf("Body = %q, want v1", got)
	}

	// 2. With an existing zordon.lock, ReadOnlyLock with UpdateAll must not modify it on disk.
	writeOpts := opts
	writeOpts.ReadOnlyLock = false
	if _, err := LoadTreeWith(af, writeOpts); err != nil {
		t.Fatalf("seed lock: %v", err)
	}
	before := readFile(t, lockPath)
	commitFile(t, toolsRepoPath, "tools/agentic/Alphasfile", `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v2" }
  }
}
`)
	opts.UpdateAll = true
	if _, err := LoadTreeWith(af, opts); err != nil {
		t.Fatalf("LoadTreeWith(ReadOnlyLock=true, UpdateAll=true): %v", err)
	}
	if after := readFile(t, lockPath); after != before {
		t.Errorf("ReadOnlyLock modified %s:\nbefore:\n%s\nafter:\n%s", lockPath, before, after)
	}
}

func TestLoadTreeWith_workspaceImportDoesNotAffectNestedPackageRequireOverride(t *testing.T) {
	const (
		sharedRepo = "github.com/acme/shared"
		appRepo    = "github.com/acme/app"
	)

	shared := gitRepo(t, map[string]string{
		"pkgs/db/Alphasfile": pkgDB,
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
	})
	gitRun(t, shared, "tag", "v1")
	v1 := gitOut(t, shared, "rev-parse", "HEAD")

	v2 := commitFile(t, shared, "tools/agentic/Alphasfile", `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v2" }
  }
}
`)
	gitRun(t, shared, "tag", "v2")

	app := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": `
package "web" {
  require "github.com/acme/shared" { ref = "v1" }
  import "github.com/acme/shared/pkgs/db" {}
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
    }
  }
}
`,
	})

	for _, loadWS := range []bool{false, true} {
		name := "LoadWorkspaceImports=false"
		if loadWS {
			name = "LoadWorkspaceImports=true"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/app" { ref = "main" }
require "github.com/acme/shared" { ref = "v2" }

import "github.com/acme/app/pkgs/web" {}

workspace {
  import "github.com/acme/shared/tools/agentic" {}
}
`,
			})
			opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{
				appRepo:    app,
				sharedRepo: shared,
			}))
			opts.LoadWorkspaceImports = loadWS
			tree, err := LoadTreeWith(af, opts)
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			var dbOrigin string
			for _, e := range tree.Imports() {
				if e.Package == "db" {
					dbOrigin = e.Origin
				}
			}
			wantOrigin := sharedRepo + "@" + v2[:12]
			if dbOrigin != wantOrigin {
				t.Errorf("nested package db resolved to %q, want entrypoint override %q (v1=%s)", dbOrigin, wantOrigin, v1[:12])
			}
			if loadWS {
				spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
				if err != nil {
					t.Fatalf("RenderWorkspaceFromTree: %v", err)
				}
				if got := onlyFile(t, spec).Body; got != "v2" {
					t.Errorf("workspace fragment body = %q, want v2", got)
				}
			}
		})
	}
}

func TestLoadTreeWith_missingRegularImportReportsDoesNotExist(t *testing.T) {
	t.Run("local missing dir", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"Alphasfile": `import "./missing_pkg" {}`,
		})
		_, err := LoadTreeWith(af, LoadOptions{})
		if err == nil {
			t.Fatal("LoadTreeWith succeeded on missing local import")
		}
		if !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("error = %v, want it to contain %q", err, "does not exist")
		}
	})

	t.Run("remote missing dir", func(t *testing.T) {
		infra, head := infraRepo(t)
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
import "github.com/acme/infra/pkgs/missing" {}
`,
		})
		opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
		_, err := LoadTreeWith(af, opts)
		if err == nil {
			t.Fatal("LoadTreeWith succeeded on missing remote import")
		}
		for _, want := range []string{remoteRepo, "main", head[:12], "pkgs/missing", "does not exist"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
		}
	})
}

func TestRenderWorkspace_fragmentParts(t *testing.T) {
	t.Run("merges inputs and files across parts", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"frag/Alphasfile": `
workspace "kit" {
  inputs = {
    org = {
      description = "Org name."
      type        = string
    }
  }
  file "first" {
    path = "FIRST.md"
    create { body = "org=${inputs.org}" }
  }
}
`,
			"frag/Alphasfile.extra": `
workspace "kit" {
  inputs = {
    team = {
      description = "Team name."
      type        = string
      default     = "core"
    }
  }
  file "second" {
    path = "SECOND.md"
    create { body = "org=${inputs.org} team=${inputs.team}" }
  }
}
`,
			"Alphasfile": `
workspace {
  import "./frag" {
    inputs = {
      org = "acme"
    }
  }
}
`,
		})
		spec, err := RenderWorkspace(af, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspace: %v", err)
		}
		if len(spec.Files) != 2 {
			t.Fatalf("got %d files, want 2", len(spec.Files))
		}
		if spec.Files[0].Body != "org=acme" || spec.Files[1].Body != "org=acme team=core" {
			t.Errorf("files = [%q, %q]", spec.Files[0].Body, spec.Files[1].Body)
		}
	})

	cases := map[string]struct {
		files   map[string]string
		wantErr string
	}{
		"part missing workspace_fragment": {
			files: map[string]string{
				"frag/Alphasfile":       `workspace "kit" {}`,
				"frag/Alphasfile.extra": `component "c" {}`,
				"Alphasfile":            "workspace {\n  import \"./frag\" {}\n}\n",
			},
			wantErr: "must open it with",
		},
		"part with mismatched workspace name": {
			files: map[string]string{
				"frag/Alphasfile":       `workspace "kit" {}`,
				"frag/Alphasfile.extra": `workspace "other" {}`,
				"Alphasfile":            "workspace {\n  import \"./frag\" {}\n}\n",
			},
			wantErr: "opens the same workspace",
		},
		"entrypoint part declaring named workspace": {
			files: map[string]string{
				"Alphasfile":       `component "c" {}`,
				"Alphasfile.extra": `workspace "kit" {}`,
			},
			wantErr: "lives in a module directory of its own",
		},
		"duplicate input across fragment parts": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "kit" {
  inputs = {
    x = {
      description = "One."
      type        = string
    }
  }
}
`,
				"frag/Alphasfile.extra": `
workspace "kit" {
  inputs = {
    x = {
      description = "Two."
      type        = string
    }
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			wantErr: "already declared in another part",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, c.files)
			_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
			if err == nil {
				t.Fatalf("LoadTreeWith succeeded, want error containing %q", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestLoadTreeWith_equivalentPathDuplicatesRejected(t *testing.T) {
	const fragSrc = `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "hi" }
  }
}
`
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	fragDir := filepath.Join(proj, "frag")
	writeTree(t, fragDir, map[string]string{"Alphasfile": fragSrc})
	linkPath := filepath.Join(proj, "frag_link")
	if err := zfs.Symlink(fragDir, linkPath); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		second string
	}{
		"parent traversal to same dir": {second: "../proj/frag"},
		"absolute path to same dir":    {second: fragDir},
		"symlink to same dir":          {second: "./frag_link"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			af := writeTree(t, proj, map[string]string{
				"Alphasfile": `
workspace {
  import "./frag" {}
  import "` + filepath.ToSlash(c.second) + `" {}
}
`,
			})
			_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
			if err == nil || !strings.Contains(err.Error(), "resolves to the same directory") {
				t.Errorf("error = %v, want duplicate resolved directory error", err)
			}
		})
	}

	// zordon.work override + local path pointing at the same checkout dir.
	workDir := filepath.Join(base, "workmod")
	writeTree(t, workDir, map[string]string{
		"zordon.mod":           `module = "github.com/acme/tools"`,
		"tools/kit/Alphasfile": fragSrc,
	})
	afWork := writeTree(t, proj, map[string]string{
		"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/kit" {}
  import "../workmod/tools/kit" {}
}
`,
	})
	if _, err := LoadTreeWith(afWork, LoadOptions{Search: []string{workDir}, LoadWorkspaceImports: true}); err == nil || !strings.Contains(err.Error(), "resolves to the same directory") {
		t.Errorf("zordon.work + local duplicate error = %v, want duplicate resolved directory error", err)
	}

	// Equivalent paths WITH distinct aliases succeed.
	afAliased := writeTree(t, proj, map[string]string{
		"Alphasfile": `
workspace {
  import "./frag" "first" {}
  import "../proj/frag" "second" {}
}
`,
	})
	if _, err := LoadTreeWith(afAliased, LoadOptions{LoadWorkspaceImports: true}); err != nil {
		t.Fatalf("equivalent paths with distinct aliases failed: %v", err)
	}
}

func TestLoadTreeWith_workspaceImportAliasAndFileNameValidation(t *testing.T) {
	const validFrag = `
workspace "ok" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "ok" }
  }
}
`
	aliasCases := map[string]string{
		"empty explicit alias": `""`,
		"colon in alias":       `"a:b"`,
		"hash in alias":        `"a#b"`,
		"space in alias":       `"a b"`,
		"newline in alias":     `"a\nb"`,
		"digit start alias":    `"1bad"`,
	}
	for hint, rawAlias := range aliasCases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"frag/Alphasfile": validFrag,
				"Alphasfile":      "workspace {\n  import \"./frag\" " + rawAlias + " {}\n}\n",
			})
			_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
			if err == nil || !strings.Contains(err.Error(), "is not a valid alias") {
				t.Errorf("error = %v, want invalid alias error", err)
			}
		})
	}

	fileLabelCases := map[string]string{
		"empty file label":   `""`,
		"colon file label":   `"a:b"`,
		"hash file label":    `"a#b"`,
		"space file label":   `"a b"`,
		"newline file label": `"a\nb"`,
		"dash start label":   `"-bad"`,
	}
	for hint, rawLabel := range fileLabelCases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"frag/Alphasfile": `
workspace "ok" {
  file ` + rawLabel + ` {
    path = "CLAUDE.md"
    create { body = "ok" }
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			})
			_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
			if err == nil || !strings.Contains(err.Error(), "invalid file name") {
				t.Errorf("error = %v, want invalid file name error", err)
			}
		})
	}
}

func TestRenderWorkspaceWith_inputDefaultUniqueConstraint(t *testing.T) {
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"frag/Alphasfile": `
workspace "cfg" {
  inputs = {
    routes = {
      description = "Routes with unique host."
      type        = map(object({ host = string }))
      unique      = ["host"]
      default = {
        a = { host = "dup.test" }
        b = { host = "dup.test" }
      }
    }
  }
  file "out" {
    path = "out.json"
    merge { data = { ok = true } }
  }
}
`,
		"Alphasfile": `
workspace {
  import "./frag" {}
}
`,
	})
	_, err := RenderWorkspace(af, wsFeatureInv(dir))
	if err == nil || !strings.Contains(err.Error(), "is already used") {
		t.Errorf("error = %v, want unique constraint error on default", err)
	}
}

func TestLoadTreeWith_preserveWorkspaceLocksAndTreePinsSeparation(t *testing.T) {
	infra, _ := infraRepo(t)
	tools := gitRepo(t, map[string]string{
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
	})
	gitRun(t, tools, "tag", "v1")
	toolsV1 := gitOut(t, tools, "rev-parse", "HEAD")
	toolsV2 := commitFile(t, tools, "tools/agentic/NOTE", "v2")
	gitRun(t, tools, "tag", "v2")

	const toolsRepo = "github.com/acme/tools"
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
require "github.com/acme/tools" { ref = "v2" }

import "github.com/acme/infra/pkgs/web" {}

workspace {
  import "github.com/acme/tools/tools/agentic" {}
}
`,
	})
	// Pre-populate zordon.lock with BOTH active v2 AND obsolete v1 for tools.
	writeFile(t, filepath.Join(dir, LockFileName), `
repo "github.com/acme/tools" {
  ref    = "v1"
  commit = "`+toolsV1+`"
}

repo "github.com/acme/tools" {
  ref    = "v2"
  commit = "`+toolsV2+`"
}
`)

	// Unrelated zordon.work directory (does NOT provide github.com/acme/tools).
	unrelatedWork := t.TempDir()
	writeTree(t, unrelatedWork, map[string]string{
		"zordon.mod": `module = "github.com/other/unrelated"`,
	})

	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{
		remoteRepo: infra,
		toolsRepo:  tools,
	}))
	opts.Search = []string{unrelatedWork}
	opts.LoadWorkspaceImports = false

	// First load adds infra to lock (marking lock dirty) -> lock.write(true) runs.
	tree, err := LoadTreeWith(af, opts)
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}

	// Tree.Pins() must NOT include unloaded workspace-only tools repo.
	for _, pin := range tree.Pins() {
		if pin.Repo == toolsRepo {
			t.Errorf("Tree.Pins() unexpectedly included unloaded workspace repo: %+v", pin)
		}
	}

	// zordon.lock MUST preserve active v2, and MUST prune obsolete v1 (even though unrelated zordon.work exists).
	lock := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, toolsV2) {
		t.Errorf("zordon.lock pruned active workspace pin v2:\n%s", lock)
	}
	if strings.Contains(lock, toolsV1) {
		t.Errorf("zordon.lock failed to prune obsolete workspace pin v1 under unrelated zordon.work:\n%s", lock)
	}
}

func TestRenderWorkspaceFromTree_panicsWhenWorkspaceImportsNotLoaded(t *testing.T) {
	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"frag/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "ok" }
  }
}
`,
		"Alphasfile": `
workspace {
  import "./frag" {}
}
`,
	})
	tree, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: false})
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("RenderWorkspaceFromTree did not panic when called on Tree without LoadWorkspaceImports")
		}
		if msg, ok := r.(string); !ok || !strings.Contains(msg, "LoadWorkspaceImports") {
			t.Errorf("panic = %v, want message mentioning LoadWorkspaceImports", r)
		}
	}()
	_, _ = RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
}

func TestRenderWorkspaceWith_symlinkEscapesAllSurfaces(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "top-secret\n")
	writeFile(t, filepath.Join(outside, "Alphasfile"), `
workspace "escaped" {
  file "f" {
    path = "LEAK.md"
    create { body = "escaped" }
  }
}
`)
	writeFile(t, filepath.Join(outside, "part.hcl"), `
workspace "ok" {
  file "pwn" {
    path = "PWN.md"
    create { body = "from-outside" }
  }
}
`)

	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{
		"zordon.mod": `module = "github.com/acme/tools"`,
		"tools/ok_part/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "DOC.md"
    create { body = "ok" }
  }
}
`,
		"tools/ok_src/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "DOC.md"
    create { source = "leak.tpl" }
  }
}
`,
		"tools/ok_parent/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "DOC.md"
    create { body = fs::read("sub/secret.txt") }
  }
}
`,
		"tools/ok_dangling/Alphasfile": `
workspace "ok" {
  file "doc" {
    path = "DOC.md"
    create { body = fs::read("dangling.txt") }
  }
}
`,
	})
	if err := zfs.EnsureDir(filepath.Join(workDir, "tools", "sym_af")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(workDir, "tools", "sym_dir")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(outside, "Alphasfile"), filepath.Join(workDir, "tools", "sym_af", "Alphasfile")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(outside, "part.hcl"), filepath.Join(workDir, "tools", "ok_part", "Alphasfile.extra")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(workDir, "tools", "ok_src", "leak.tpl")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(workDir, "tools", "ok_parent", "sub")); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(filepath.Join(outside, "does-not-exist.txt"), filepath.Join(workDir, "tools", "ok_dangling", "dangling.txt")); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		sub  string
		want string
	}{
		"fragment dir symlink escape":   {sub: "tools/sym_dir", want: "leaves the module root"},
		"Alphasfile symlink escape":     {sub: "tools/sym_af", want: "leaves the module root"},
		"part symlink escape":           {sub: "tools/ok_part", want: "leaves the module root"},
		"source template symlink":       {sub: "tools/ok_src", want: "inside the module root"},
		"parent dir symlink escape":     {sub: "tools/ok_parent", want: "inside the module root"},
		"dangling symlink outside root": {sub: "tools/ok_dangling", want: "inside the module root"},
	}

	proj := t.TempDir()
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			af := writeTree(t, proj, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + c.sub + `" {}
}
`,
			})
			_, err := RenderWorkspaceWith(af, wsFeatureInv(proj), LoadOptions{Search: []string{workDir}})
			if err == nil {
				t.Fatalf("RenderWorkspaceWith succeeded for %s, want escape error", hint)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
			if strings.Contains(err.Error(), "top-secret") {
				t.Errorf("error leaked outside file content: %v", err)
			}
		})
	}
}

func TestRenderWorkspace_fsReadAndSourceBoundaryPayloads(t *testing.T) {
	bomPayload := "\xef\xbb\xbf# 日本語 🚀\r\nline ${unclosed %{if\r\n${workspace.name}\r\n"
	spec := mustRenderWorkspace(t, `
workspace {
  file "empty" {
    path = "EMPTY.txt"
    create { body = fs::read("empty.txt") }
  }
  file "bom" {
    path = "BOM.txt"
    create { body = fs::read("bom.txt") }
  }
}
`, map[string]string{
		"empty.txt": "",
		"bom.txt":   bomPayload,
	})
	if len(spec.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(spec.Files))
	}
	if spec.Files[0].Body != "" {
		t.Errorf("empty file body = %q, want empty", spec.Files[0].Body)
	}
	if spec.Files[1].Body != bomPayload {
		t.Errorf("bom payload mismatch: got %q, want %q", spec.Files[1].Body, bomPayload)
	}

	errCases := map[string]struct {
		block string
		extra map[string]string
		want  string
	}{
		"fs::read NUL byte rejected": {
			block: `file "f" { path = "OUT.txt" create { body = fs::read("nul.txt") } }`,
			extra: map[string]string{"nul.txt": "ok\x00bad"},
			want:  "contains NUL byte",
		},
		"source NUL byte rejected": {
			block: `file "f" { path = "OUT.txt" create { source = "nul.tpl" } }`,
			extra: map[string]string{"nul.tpl": "ok\x00bad"},
			want:  "contains NUL byte",
		},
		"source invalid UTF-8 rejected": {
			block: `file "f" { path = "OUT.txt" create { source = "bad.tpl" } }`,
			extra: map[string]string{"bad.tpl": string([]byte{0xff, 0xfe, 0x80})},
			want:  "not valid UTF-8",
		},
	}
	for hint, c := range errCases {
		t.Run(hint, func(t *testing.T) {
			block := strings.ReplaceAll(c.block, " path =", "\n    path =")
			block = strings.ReplaceAll(block, " create {", "\n    create {")
			block = strings.ReplaceAll(block, "} }", "}\n  }")
			_, err := renderWorkspace(t, "workspace {\n  "+block+"\n}\n", c.extra)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRenderWorkspaceWith_osEnvConfinement_allSurfaces(t *testing.T) {
	t.Setenv("ZORDON_TEST_WS_SECRET", "top-secret-value")

	repo := gitRepo(t, map[string]string{
		"tools/part_body/Alphasfile": `workspace "p" {}`,
		"tools/part_body/Alphasfile.extra": `
workspace "p" {
  file "f" {
    path = "OUT.md"
    create { body = os::env("ZORDON_TEST_WS_SECRET") }
  }
}
`,
		"tools/part_default/Alphasfile": `workspace "p" {}`,
		"tools/part_default/Alphasfile.extra": `
workspace "p" {
  inputs = {
    s = {
      description = "Secret."
      type        = string
      default     = os::env("ZORDON_TEST_WS_SECRET")
    }
  }
  file "f" {
    path = "OUT.md"
    create { body = inputs.s }
  }
}
`,
		"tools/file_path/Alphasfile": `
workspace "p" {
  file "f" {
    path = "${os::env("ZORDON_TEST_WS_SECRET")}.md"
    create { body = "x" }
  }
}
`,
		"tools/merge_data/Alphasfile": `
workspace "p" {
  file "f" {
    path = "out.json"
    merge {
      data = {
        secret = os::env("ZORDON_TEST_WS_SECRET")
      }
    }
  }
}
`,
		"tools/region_body/Alphasfile": `
workspace "p" {
  file "f" {
    path = "CLAUDE.md"
    region { body = os::env("ZORDON_TEST_WS_SECRET") }
  }
}
`,
		"tools/region_source/Alphasfile": `
workspace "p" {
  file "f" {
    path = "CLAUDE.md"
    region { source = "leak.tpl" }
  }
}
`,
		"tools/region_source/leak.tpl": `${os::env("ZORDON_TEST_WS_SECRET")}`,
	})

	dir := t.TempDir()
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{"github.com/acme/tools": repo}))
	for _, sub := range []string{
		"tools/part_body",
		"tools/part_default",
		"tools/file_path",
		"tools/merge_data",
		"tools/region_body",
		"tools/region_source",
	} {
		t.Run("remote_"+sub, func(t *testing.T) {
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + sub + `" {}
}
`,
			})
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
			if err == nil || !strings.Contains(err.Error(), "os::env is not allowed in remote workspace fragments") {
				t.Errorf("error = %v, want remote workspace fragments os::env error", err)
			}
			if err != nil && strings.Contains(err.Error(), "top-secret-value") {
				t.Errorf("error leaked secret value: %v", err)
			}
		})
	}

	// zordon.work override surfaces (default + source template).
	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{
		"zordon.mod": `module = "github.com/acme/tools"`,
		"tools/work_default/Alphasfile": `
workspace "p" {
  inputs = {
    s = {
      description = "Secret."
      type        = string
      default     = os::env("ZORDON_TEST_WS_SECRET")
    }
  }
  file "f" {
    path = "OUT.md"
    create { body = inputs.s }
  }
}
`,
		"tools/work_source/Alphasfile": `
workspace "p" {
  file "f" {
    path = "OUT.md"
    create { source = "leak.tpl" }
  }
}
`,
		"tools/work_source/leak.tpl": `${os::env("ZORDON_TEST_WS_SECRET")}`,
	})
	for _, sub := range []string{"tools/work_default", "tools/work_source"} {
		t.Run("work_"+sub, func(t *testing.T) {
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/` + sub + `" {}
}
`,
			})
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), LoadOptions{Search: []string{workDir}})
			if err == nil || !strings.Contains(err.Error(), "os::env is not allowed in remote workspace fragments") {
				t.Errorf("error = %v, want remote workspace fragments os::env error", err)
			}
		})
	}
}

func TestRenderWorkspaceWith_runtimeRefsRejected_allExpressions(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"fragment input default self": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  inputs = {
    x = {
      description = "Bad."
      type        = string
      default     = self.dir
    }
  }
  file "a" {
    path = "A.md"
    create { body = inputs.x }
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			want: "`self`",
		},
		"fragment create.source template service": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  file "a" {
    path = "A.md"
    create { source = "t.tpl" }
  }
}
`,
				"frag/t.tpl": "${service.go.api.vars.port}",
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			want: "do not exist yet",
		},
		"fragment region.source template net::pickport": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  file "a" {
    path = "A.md"
    region { source = "t.tpl" }
  }
}
`,
				"frag/t.tpl": "${net::pickport()}",
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			want: "not available in the top-level workspace block",
		},
		"fragment file.path package": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  file "a" {
    path = "${package.db.outputs.url}.md"
    create { body = "x" }
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			want: "`package` is not available",
		},
		"fragment merge.data undeclared feature": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  file "a" {
    path = "a.json"
    merge {
      data = {
        tls = features.tls
      }
    }
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./frag\" {}\n}\n",
			},
			want: `does not have an attribute named "tls"`,
		},
		"entrypoint import inputs component": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  inputs = {
    x = {
      description = "X."
      type        = string
    }
  }
  file "a" {
    path = "A.md"
    create { body = inputs.x }
  }
}
`,
				"Alphasfile": `
workspace {
  import "./frag" {
    inputs = {
      x = component.api.service.go.api.vars.port
    }
  }
}
`,
			},
			want: "`component` is not available",
		},
		"entrypoint import inputs toolchain": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  inputs = {
    x = {
      description = "X."
      type        = string
    }
  }
  file "a" {
    path = "A.md"
    create { body = inputs.x }
  }
}
`,
				"Alphasfile": `
workspace {
  import "./frag" {
    inputs = {
      x = toolchain.go
    }
  }
}
`,
			},
			want: "`toolchain` is not available",
		},
		"entrypoint import inputs never": {
			files: map[string]string{
				"frag/Alphasfile": `
workspace "f" {
  inputs = {
    x = {
      description = "X."
      type        = string
    }
  }
  file "a" {
    path = "A.md"
    create { body = inputs.x }
  }
}
`,
				"Alphasfile": `
workspace {
  import "./frag" {
    inputs = {
      x = never
    }
  }
}
`,
			},
			want: "`never` is not available",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, c.files)
			_, err := RenderWorkspace(af, wsFeatureInv(dir))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRenderWorkspaceWith_missingAndWrappedDiagnostics(t *testing.T) {
	repo := gitRepo(t, map[string]string{
		"tools/regular_file":          "not a dir\n",
		"tools/pkg_dir/Alphasfile":    pkgDB,
		"tools/bad_part/Alphasfile":   `workspace "ok" {}`,
		"tools/bad_part/Alphasfile.x": `workspace "wrong" {}`,
	})
	head := gitOut(t, repo, "rev-parse", "HEAD")

	cases := map[string]struct {
		ref  string
		sub  string
		want []string
	}{
		"regular file instead of dir": {
			ref:  "main",
			sub:  "tools/regular_file",
			want: []string{"github.com/acme/tools", "main", head[:12], "tools/regular_file", "is not a directory"},
		},
		"package dir imported in workspace": {
			ref:  "main",
			sub:  "tools/pkg_dir",
			want: []string{"github.com/acme/tools", "main", head[:12], "tools/pkg_dir", `declares package "db"`},
		},
		"bad part wrapped with caller location and module": {
			ref:  "main",
			sub:  "tools/bad_part",
			want: []string{"Alphasfile:", `workspace import "github.com/acme/tools/tools/bad_part"`, "github.com/acme/tools", "main", head[:12], "opens the same workspace"},
		},
		"nonexistent ref": {
			ref:  "v999-does-not-exist",
			sub:  "tools/pkg_dir",
			want: []string{"github.com/acme/tools/tools/pkg_dir"},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, map[string]string{
				"Alphasfile": `
require "github.com/acme/tools" { ref = "` + c.ref + `" }
workspace {
  import "github.com/acme/tools/` + c.sub + `" {}
}
`,
			})
			opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{"github.com/acme/tools": repo}))
			_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error = %v, want it to contain %q", err, w)
				}
			}
		})
	}

	// Offline load with missing lock entry reports repo, ref, and zordon.lock.
	t.Run("offline missing lock entry", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"Alphasfile": `
require "github.com/acme/tools" { ref = "main" }
workspace {
  import "github.com/acme/tools/tools/bad_part" {}
}
`,
		})
		opts := remoteOpts(t, dir, nil)
		_, err := RenderWorkspaceWith(af, wsFeatureInv(dir), opts)
		if err == nil {
			t.Fatal("expected error for offline missing lock entry")
		}
		for _, w := range []string{"github.com/acme/tools", "main", LockFileName, "fetching is off"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("error = %v, want it to contain %q", err, w)
			}
		}
	})
}

func TestRenderWorkspace_colocatedPackageAndNamedWorkspace(t *testing.T) {
	t.Run("same file package and workspace stay isolated", func(t *testing.T) {
		dir := t.TempDir()
		modSrc := `
package "payments" {
  component "payments" {
    service "go" "api" {
      git { url = "github.com/x/payments" }
    }
  }
}

workspace "payments" {
  file "guide" {
    path = "CLAUDE.md"
    create { body = "payments workspace ${workspace.name}" }
  }
}
`
		// Stack-only import loads package services, zero workspace files.
		afStack := writeTree(t, dir, map[string]string{
			"payments/Alphasfile": modSrc,
			"Alphasfile":          `import "./payments" {}`,
		})
		tree, err := LoadTreeWith(afStack, LoadOptions{LoadWorkspaceImports: true})
		if err != nil {
			t.Fatalf("LoadTreeWith stack only: %v", err)
		}
		metas, err := ParseServicesFromTree(tree)
		if err != nil {
			t.Fatalf("ParseServicesFromTree: %v", err)
		}
		if len(metas) != 1 || metas[0].Name != "payments/payments/api" {
			t.Errorf("metas = %+v, want payments/payments/api", metas)
		}
		spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree: %v", err)
		}
		if len(spec.Files) != 0 {
			t.Errorf("stack import alone produced %d workspace files, want 0", len(spec.Files))
		}

		// Workspace-only import loads workspace files, zero stack services.
		afWS := writeTree(t, dir, map[string]string{
			"Alphasfile": `
workspace {
  import "./payments" {}
}
`,
		})
		treeWS, err := LoadTreeWith(afWS, LoadOptions{LoadWorkspaceImports: true})
		if err != nil {
			t.Fatalf("LoadTreeWith ws only: %v", err)
		}
		metasWS, err := ParseServicesFromTree(treeWS)
		if err != nil {
			t.Fatalf("ParseServicesFromTree ws only: %v", err)
		}
		if len(metasWS) != 0 {
			t.Errorf("workspace import alone loaded %d services, want 0", len(metasWS))
		}
		specWS, err := RenderWorkspaceFromTree(treeWS, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree ws only: %v", err)
		}
		if got := onlyFile(t, specWS).Body; got != "payments workspace feature" {
			t.Errorf("Body = %q, want %q", got, "payments workspace feature")
		}

		// Importing both stack package and workspace in the same entrypoint works cleanly.
		afBoth := writeTree(t, dir, map[string]string{
			"Alphasfile": `
import "./payments" {}

workspace {
  import "./payments" {}
}
`,
		})
		treeBoth, err := LoadTreeWith(afBoth, LoadOptions{LoadWorkspaceImports: true})
		if err != nil {
			t.Fatalf("LoadTreeWith both: %v", err)
		}
		metasBoth, err := ParseServicesFromTree(treeBoth)
		if err != nil {
			t.Fatalf("ParseServicesFromTree both: %v", err)
		}
		if len(metasBoth) != 1 {
			t.Errorf("got %d services, want 1", len(metasBoth))
		}
		specBoth, err := RenderWorkspaceFromTree(treeBoth, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree both: %v", err)
		}
		if len(specBoth.Files) != 1 {
			t.Errorf("got %d workspace files, want 1", len(specBoth.Files))
		}
	})

	t.Run("split via Alphasfile.workspace part", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"payments/Alphasfile": `
package "payments" {
  component "payments" {
    service "go" "api" {
      git { url = "github.com/x/payments" }
    }
  }
}
`,
			"payments/Alphasfile.workspace": `
workspace "payments" {
  file "guide" {
    path = "CLAUDE.md"
    create { body = "from part ${workspace.name}" }
  }
}
`,
			"Alphasfile": `
import "./payments" {}

workspace {
  import "./payments" {}
}
`,
		})
		tree, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
		if err != nil {
			t.Fatalf("LoadTreeWith split part: %v", err)
		}
		metas, err := ParseServicesFromTree(tree)
		if err != nil {
			t.Fatalf("ParseServicesFromTree: %v", err)
		}
		if len(metas) != 1 || metas[0].Name != "payments/payments/api" {
			t.Errorf("metas = %+v", metas)
		}
		spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree: %v", err)
		}
		if got := onlyFile(t, spec).Body; got != "from part feature" {
			t.Errorf("Body = %q, want %q", got, "from part feature")
		}
	})

	t.Run("invalid workspace block headers rejected", func(t *testing.T) {
		cases := map[string]struct {
			src     string
			wantErr string
		}{
			"more than one label": {
				src:     `workspace "a" "b" {}`,
				wantErr: "takes at most one label",
			},
			"internal tag rejected directly": {
				src:     `workspace_named "a" {}`,
				wantErr: `unsupported block type "workspace_named"`,
			},
			"removed workspace_fragment keyword rejected": {
				src:     `workspace_fragment "a" {}`,
				wantErr: "workspace_fragment",
			},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				dir := t.TempDir()
				af := writeTree(t, dir, map[string]string{"Alphasfile": c.src})
				_, err := LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
				}
			})
		}
	})
}

func TestRenderWorkspace_featuresAndEnabled(t *testing.T) {
	const modSrc = `
workspace "agentic" {
  features = {
    hooks = {
      description = "Installs Claude hooks."
    }
    strict = {
      description = "Enables strict checks."
    }
  }
  inputs = {
    mode = {
      description = "Derived mode."
      type        = string
      default     = features.strict ? "strict" : "relaxed"
    }
  }

  file "base" {
    path = "BASE.md"
    create { body = "mode=${inputs.mode} hooks=${features.hooks}" }
  }

  file "hook" {
    enabled = features.hooks
    path    = ".claude/hooks/run.sh"
    create { body = fs::read("hooks/run.sh") }
  }

  file "disabled_missing" {
    enabled = features.strict
    path    = "NEVER.md"
    create { body = fs::read("does-not-exist.txt") }
  }

  file "disabled_bad_jq" {
    enabled = features.hooks && features.strict
    path    = "bad.json"
    expr    = jq::expr(".broken = [")
  }
}
`
	t.Run("enables selected features and skips disabled files without evaluating them", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"agentic/Alphasfile":   modSrc,
			"agentic/hooks/run.sh": "#!/bin/sh\necho ok\n",
			"Alphasfile": `
workspace {
  import "./agentic" {
    features = ["hooks"]
  }
  file "entry_disabled" {
    enabled = false
    path    = "SKIP.md"
    create { body = fs::read("also-does-not-exist.txt") }
  }
  file "entry_enabled" {
    enabled = workspace.name == "feature"
    path    = "ENTRY.md"
    create { body = "kept" }
  }
}
`,
		})
		spec, err := RenderWorkspace(af, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspace: %v", err)
		}
		if len(spec.Files) != 3 {
			t.Fatalf("got %d files, want 3: %+v", len(spec.Files), spec.Files)
		}
		if spec.Files[0].Name != "base" || spec.Files[0].Body != "mode=relaxed hooks=true" {
			t.Errorf("file[0] = %+v", spec.Files[0])
		}
		if spec.Files[1].Name != "hook" || spec.Files[1].Body != "#!/bin/sh\necho ok\n" {
			t.Errorf("file[1] = %+v", spec.Files[1])
		}
		if spec.Files[2].Name != "entry_enabled" || spec.Files[2].Body != "kept" {
			t.Errorf("file[2] = %+v", spec.Files[2])
		}
	})

	errCases := map[string]struct {
		files   map[string]string
		wantErr string
	}{
		"unknown feature": {
			files: map[string]string{
				"agentic/Alphasfile": modSrc,
				"Alphasfile": `
workspace {
  import "./agentic" {
    features = ["bogus"]
  }
}
`,
			},
			wantErr: `feature "bogus" is not declared by workspace "agentic" (declared: hooks, strict)`,
		},
		"duplicate feature": {
			files: map[string]string{
				"agentic/Alphasfile": modSrc,
				"Alphasfile": `
workspace {
  import "./agentic" {
    features = ["hooks", "hooks"]
  }
}
`,
			},
			wantErr: `lists feature "hooks" twice`,
		},
		"feature missing description": {
			files: map[string]string{
				"agentic/Alphasfile": `
workspace "agentic" {
  features = {
    hooks = {}
  }
}
`,
				"Alphasfile": "workspace {\n  import \"./agentic\" {}\n}\n",
			},
			wantErr: "needs a description",
		},
		"non-bool enabled": {
			files: map[string]string{
				"Alphasfile": `
workspace {
  file "f" {
    enabled = "yes"
    path    = "X.md"
    create { body = "x" }
  }
}
`,
			},
			wantErr: "enabled must be a bool",
		},
	}

	for hint, c := range errCases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			af := writeTree(t, dir, c.files)
			_, err := RenderWorkspace(af, wsFeatureInv(dir))
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestRenderWorkspace_tplRender(t *testing.T) {
	t.Run("1-arg inherits scope and 2-arg overlays vars with enc functions", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"agentic/header.tmpl": `team=${inputs.team} ws=${workspace.name} feat=${features.hooks} json=${enc::json({ team = inputs.team })}`,
			"agentic/custom.tmpl": `team=${team} extra=${extra} ws=${workspace.name}`,
			"agentic/Alphasfile": `
workspace "agentic" {
  features = {
    hooks = { description = "Hooks." }
  }
  inputs = {
    team = {
      description = "Team name."
      type        = string
    }
  }
  file "one_arg" {
    path = "ONE.md"
    create { body = tpl::render(fs::read("header.tmpl")) }
  }
  file "two_arg" {
    path = "TWO.md"
    create {
      body = tpl::render(fs::read("custom.tmpl"), {
        team  = "override"
        extra = 42
      })
    }
  }
}
`,
			"Alphasfile": `
workspace {
  import "./agentic" {
    features = ["hooks"]
    inputs = {
      team = "platform"
    }
  }
}
`,
		})
		spec, err := RenderWorkspace(af, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspace: %v", err)
		}
		if len(spec.Files) != 2 {
			t.Fatalf("got %d files, want 2", len(spec.Files))
		}
		if !strings.Contains(spec.Files[0].Body, "team=platform ws=feature feat=true json=") || !strings.Contains(spec.Files[0].Body, `"team": "platform"`) {
			t.Errorf("1-arg body = %q", spec.Files[0].Body)
		}
		if got, want := spec.Files[1].Body, "team=override extra=42 ws=feature"; got != want {
			t.Errorf("2-arg body = %q, want %q", got, want)
		}
	})

	errCases := map[string]struct {
		expr  string
		extra map[string]string
		want  string
	}{
		"blocks os::env inside template": {
			expr:  `tpl::render(fs::read("bad.tmpl"))`,
			extra: map[string]string{"bad.tmpl": `${os::env("HOME")}`},
			want:  `Call to unknown function`,
		},
		"blocks fs::read inside template": {
			expr:  `tpl::render(fs::read("bad.tmpl"))`,
			extra: map[string]string{"bad.tmpl": `${fs::read("a.txt")}`},
			want:  `Call to unknown function`,
		},
		"blocks recursive tpl::render": {
			expr:  `tpl::render(fs::read("bad.tmpl"))`,
			extra: map[string]string{"bad.tmpl": `${tpl::render("hi")}`},
			want:  `Call to unknown function`,
		},
		"blocks jq::expr inside template": {
			expr:  `tpl::render(fs::read("bad.tmpl"))`,
			extra: map[string]string{"bad.tmpl": `${jq::expr(".")}`},
			want:  `Call to unknown function`,
		},
		"blocks runtime service ref inside template": {
			expr:  `tpl::render(fs::read("bad.tmpl"))`,
			extra: map[string]string{"bad.tmpl": `${service.go.api.vars.port}`},
			want:  "do not exist yet",
		},
		"rejects non-object vars": {
			expr: `tpl::render("hi", "not-an-object")`,
			want: "second argument must be an object or map",
		},
		"rejects more than 2 args": {
			expr: `tpl::render("hi", {}, {})`,
			want: "takes 1 or 2 arguments",
		},
	}

	for hint, c := range errCases {
		t.Run(hint, func(t *testing.T) {
			_, err := renderWorkspace(t, `
workspace {
  file "f" {
    path = "OUT.md"
    create { body = `+c.expr+` }
  }
}
`, c.extra)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestRenderWorkspace_jqExpr(t *testing.T) {
	t.Run("valid inline, fs::read, tpl::render, and explicit format", func(t *testing.T) {
		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"agentic/patch.jq":      `.permissions.deny = ((.permissions.deny // []) + ["Bash(rm -rf *)"]) | unique`,
			"agentic/patch.jq.tmpl": `.env.TEAM = ${enc::json(inputs.team)} | .env.WS = ${enc::json(workspace.name)}`,
			"agentic/Alphasfile": `
workspace "agentic" {
  inputs = {
    team = {
      description = "Team."
      type        = string
    }
  }
  file "inline" {
    path = ".claude/settings.json"
    expr = jq::expr(".env.TEAM = ${enc::json(inputs.team)}")
  }
  file "from_file" {
    path = ".claude/perms.json"
    expr = jq::expr(fs::read("patch.jq"))
  }
  file "from_tpl" {
    path   = ".myconfig"
    format = "yaml"
    expr   = jq::expr(tpl::render(fs::read("patch.jq.tmpl")))
  }
}
`,
			"Alphasfile": `
workspace {
  import "./agentic" {
    inputs = { team = "platform" }
  }
}
`,
		})
		spec, err := RenderWorkspace(af, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspace: %v", err)
		}
		if len(spec.Files) != 3 {
			t.Fatalf("got %d files, want 3", len(spec.Files))
		}
		if f := spec.Files[0]; f.Op != OpJQ || f.Format != "json" || !strings.Contains(f.Expr, `"platform"`) {
			t.Errorf("inline jq file = %+v", f)
		}
		if f := spec.Files[1]; f.Op != OpJQ || f.Format != "json" || !strings.Contains(f.Expr, ".permissions.deny") {
			t.Errorf("fs::read jq file = %+v", f)
		}
		if f := spec.Files[2]; f.Op != OpJQ || f.Format != "yaml" || !strings.Contains(f.Expr, `"feature"`) {
			t.Errorf("tpl::render jq file = %+v", f)
		}
	})

	errCases := map[string]struct {
		block string
		want  string
	}{
		"plain string rejected": {
			block: `
file "f" {
  path = "a.json"
  expr = ".a = 1"
}`,
			want: "file.expr must be a jq::expr(...) value",
		},
		"2 args to jq::expr rejected": {
			block: `
file "f" {
  path = "a.json"
  expr = jq::expr(".a = 1", { x = 1 })
}`,
			want: "Too many function arguments",
		},
		"invalid jq syntax rejected": {
			block: `
file "f" {
  path = "a.json"
  expr = jq::expr(".a = [")
}`,
			want: "invalid jq expression",
		},
		"empty jq expression rejected": {
			block: `
file "f" {
  path = "a.json"
  expr = jq::expr("   ")
}`,
			want: "expression cannot be empty",
		},
		"mutual exclusion with create": {
			block: `
file "f" {
  path = "a.json"
  expr = jq::expr(".a = 1")
  create { body = "{}" }
}`,
			want: "needs exactly one of create/merge/region/expr",
		},
		"mutual exclusion with merge": {
			block: `
file "f" {
  path = "a.json"
  expr = jq::expr(".a = 1")
  merge { data = { a = 1 } }
}`,
			want: "needs exactly one of create/merge/region/expr",
		},
		"format on create rejected": {
			block: `
file "f" {
  path   = "a.json"
  format = "json"
  create { body = "{}" }
}`,
			want: "format attribute on file is only valid with expr",
		},
		"unknown format on expr": {
			block: `
file "f" {
  path   = "a.json"
  format = "xml"
  expr   = jq::expr(".a = 1")
}`,
			want: "unknown format",
		},
		"ambiguous extension without format on expr": {
			block: `
file "f" {
  path = ".myconfig"
  expr = jq::expr(".a = 1")
}`,
			want: "cannot tell the format",
		},
	}

	for hint, c := range errCases {
		t.Run(hint, func(t *testing.T) {
			_, err := renderWorkspace(t, "workspace {\n"+c.block+"\n}\n", nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestLoadTreeWith_monorepoSubpathUpdateAdvancesAllPins(t *testing.T) {
	const monoRepo = "github.com/acme/mono"
	mono := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": pkgDB,
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
	})
	v1 := gitOut(t, mono, "rev-parse", "HEAD")

	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/mono/pkgs/web" { ref = "main" }
require "github.com/acme/mono/tools/agentic" { ref = "main" }

import "github.com/acme/mono/pkgs/web" {}

workspace {
  import "github.com/acme/mono/tools/agentic" {}
}
`,
	})

	f1 := newRepoFetcher(map[string]string{monoRepo: mono})
	opts := remoteOpts(t, dir, f1)
	opts.LoadWorkspaceImports = true
	if _, err := LoadTreeWith(af, opts); err != nil {
		t.Fatalf("initial LoadTreeWith: %v", err)
	}
	lock1 := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock1, v1) {
		t.Fatalf("initial lock missing %s:\n%s", v1, lock1)
	}

	v2 := commitFile(t, mono, "tools/agentic/Alphasfile", `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v2" }
  }
}
`)

	f2 := newRepoFetcher(map[string]string{monoRepo: mono})
	updateOpts := opts
	updateOpts.Fetcher = f2
	updateOpts.UpdateAll = true
	tree, err := LoadTreeWith(af, updateOpts)
	if err != nil {
		t.Fatalf("update LoadTreeWith: %v", err)
	}
	if f2.resolves != 1 {
		t.Errorf("Fetcher.Resolve called %d times, want 1 (reused across subpaths)", f2.resolves)
	}
	lock2 := readFile(t, filepath.Join(dir, LockFileName))
	if strings.Contains(lock2, v1) {
		t.Errorf("zordon.lock left stale v1 commit behind on a subpath:\n%s", lock2)
	}
	if strings.Count(lock2, v2) != 2 {
		t.Errorf("zordon.lock should advance BOTH subpath pins to %s:\n%s", v2, lock2)
	}
	spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
	if err != nil {
		t.Fatalf("RenderWorkspaceFromTree: %v", err)
	}
	if got := onlyFile(t, spec).Body; got != "v2" {
		t.Errorf("workspace body = %q, want v2", got)
	}
}

func TestLoadTreeWith_workOverridePrunesStaleRefs(t *testing.T) {
	infra, _ := infraRepo(t)
	tools := gitRepo(t, map[string]string{
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
	})
	gitRun(t, tools, "tag", "v1")
	toolsV1 := gitOut(t, tools, "rev-parse", "HEAD")
	toolsV2 := commitFile(t, tools, "tools/agentic/NOTE", "v2")
	gitRun(t, tools, "tag", "v2")

	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{
		"zordon.mod": `module = "github.com/acme/tools"`,
		"tools/agentic/Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "from-work" }
  }
}
`,
	})

	dir := t.TempDir()
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
require "github.com/acme/tools" { ref = "v2" }

import "github.com/acme/infra/pkgs/web" {}

workspace {
  import "github.com/acme/tools/tools/agentic" {}
}
`,
	})
	writeFile(t, filepath.Join(dir, LockFileName), `
repo "github.com/acme/tools" {
  ref    = "v1"
  commit = "`+toolsV1+`"
}

repo "github.com/acme/tools" {
  ref    = "v2"
  commit = "`+toolsV2+`"
}
`)

	for _, loadWS := range []bool{false, true} {
		name := "LoadWorkspaceImports=false"
		if loadWS {
			name = "LoadWorkspaceImports=true"
		}
		t.Run(name, func(t *testing.T) {
			subDir := t.TempDir()
			subAF := writeTree(t, subDir, map[string]string{
				"Alphasfile": readFile(t, af),
			})
			writeFile(t, filepath.Join(subDir, LockFileName), readFile(t, filepath.Join(dir, LockFileName)))
			opts := remoteOpts(t, subDir, newRepoFetcher(map[string]string{
				remoteRepo:              infra,
				"github.com/acme/tools": tools,
			}))
			opts.Search = []string{workDir}
			opts.LoadWorkspaceImports = loadWS
			if _, err := LoadTreeWith(subAF, opts); err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			lock := readFile(t, filepath.Join(subDir, LockFileName))
			if !strings.Contains(lock, toolsV2) {
				t.Errorf("zordon.lock dropped active v2 pin under zordon.work:\n%s", lock)
			}
			if strings.Contains(lock, toolsV1) {
				t.Errorf("zordon.lock over-preserved stale v1 pin under zordon.work:\n%s", lock)
			}
		})
	}
}

func TestLoadTreeWith_caseVariantLocalDuplicateRejected(t *testing.T) {
	dir := t.TempDir()
	fragDir := filepath.Join(dir, "frag")
	writeTree(t, fragDir, map[string]string{
		"Alphasfile": `
workspace "agentic" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "hi" }
  }
}
`,
	})
	upper := filepath.Join(dir, "FRAG")
	infoLower, err := zfs.Stat(fragDir)
	if err != nil {
		t.Fatal(err)
	}
	infoUpper, upperErr := zfs.Stat(upper)
	if upperErr != nil || !zfs.SameFile(infoLower, infoUpper) {
		// Case-sensitive filesystem: symlink FRAG -> frag to exercise the same-inode path.
		if err := zfs.Symlink(fragDir, upper); err != nil {
			t.Fatal(err)
		}
	}
	af := writeTree(t, dir, map[string]string{
		"Alphasfile": `
workspace {
  import "./frag" {}
  import "./FRAG" {}
}
`,
	})
	_, err = LoadTreeWith(af, LoadOptions{LoadWorkspaceImports: true})
	if err == nil || !strings.Contains(err.Error(), "resolves to the same directory") {
		t.Errorf("error = %v, want duplicate directory error for ./frag vs ./FRAG", err)
	}
}

func TestLoadTreeWith_updateWorkspaceImportsOnlyAdvancesWorkspaceRepos(t *testing.T) {
	t.Run("separate stack and workspace repos", func(t *testing.T) {
		const (
			stackRepo = "github.com/acme/stack"
			wsRepo    = "github.com/acme/ws"
		)
		stackGit := gitRepo(t, map[string]string{
			"pkgs/db/Alphasfile": pkgDB,
		})
		stackC1 := gitOut(t, stackGit, "rev-parse", "HEAD")

		wsGit := gitRepo(t, map[string]string{
			"tools/kit/Alphasfile": `
workspace "kit" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v1" }
  }
}
`,
		})
		wsC1 := gitOut(t, wsGit, "rev-parse", "HEAD")

		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"Alphasfile": `
require "github.com/acme/stack" { ref = "main" }
require "github.com/acme/ws" { ref = "main" }

import "github.com/acme/stack/pkgs/db" {}

workspace {
  import "github.com/acme/ws/tools/kit" {}
}
`,
		})

		fetcher := newRepoFetcher(map[string]string{
			stackRepo: stackGit,
			wsRepo:    wsGit,
		})
		opts := remoteOpts(t, dir, fetcher)
		opts.LoadWorkspaceImports = true

		// Initial seed: lock both repos at C1.
		if _, err := LoadTreeWith(af, opts); err != nil {
			t.Fatalf("seed LoadTreeWith: %v", err)
		}
		lockBefore := readFile(t, filepath.Join(dir, LockFileName))
		if !strings.Contains(lockBefore, stackC1) || !strings.Contains(lockBefore, wsC1) {
			t.Fatalf("initial lock missing C1 pins:\n%s", lockBefore)
		}

		// Advance BOTH upstream repos to C2.
		stackC2 := commitFile(t, stackGit, "pkgs/db/NOTE", "stack v2")
		wsC2 := commitFile(t, wsGit, "tools/kit/Alphasfile", `
workspace "kit" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "v2" }
  }
}
`)

		// 1. ReadOnlyLock=true + UpdateWorkspaceImports=true:
		// renders C2, reports wsRepo C1 -> C2 in LockChanges, leaves zordon.lock untouched.
		dryOpts := opts
		dryOpts.UpdateWorkspaceImports = true
		dryOpts.ReadOnlyLock = true
		dryTree, err := LoadTreeWith(af, dryOpts)
		if err != nil {
			t.Fatalf("dry-run LoadTreeWith: %v", err)
		}
		spec, err := RenderWorkspaceFromTree(dryTree, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree: %v", err)
		}
		if got := onlyFile(t, spec).Body; got != "v2" {
			t.Errorf("dry-run Body = %q, want v2", got)
		}
		changes := dryTree.LockChanges()
		if len(changes) != 1 || changes[0].Repo != wsRepo || changes[0].Old != wsC1 || changes[0].New != wsC2 {
			t.Errorf("dry-run LockChanges = %+v, want only %s %s -> %s", changes, wsRepo, wsC1, wsC2)
		}
		if gotLock := readFile(t, filepath.Join(dir, LockFileName)); gotLock != lockBefore {
			t.Errorf("ReadOnlyLock modified zordon.lock:\nbefore:\n%s\nafter:\n%s", lockBefore, gotLock)
		}

		// 2. ReadOnlyLock=false + UpdateWorkspaceImports=true:
		// advances ONLY wsRepo to C2 in zordon.lock; stackRepo stays at C1.
		applyOpts := opts
		applyOpts.UpdateWorkspaceImports = true
		applyOpts.ReadOnlyLock = false
		applyTree, err := LoadTreeWith(af, applyOpts)
		if err != nil {
			t.Fatalf("apply LoadTreeWith: %v", err)
		}
		applyChanges := applyTree.LockChanges()
		if len(applyChanges) != 1 || applyChanges[0].Repo != wsRepo || applyChanges[0].Old != wsC1 || applyChanges[0].New != wsC2 {
			t.Errorf("apply LockChanges = %+v, want only %s %s -> %s", applyChanges, wsRepo, wsC1, wsC2)
		}
		lockAfter := readFile(t, filepath.Join(dir, LockFileName))
		if !strings.Contains(lockAfter, wsC2) || strings.Contains(lockAfter, wsC1) {
			t.Errorf("zordon.lock did not advance wsRepo to %s:\n%s", wsC2, lockAfter)
		}
		if !strings.Contains(lockAfter, stackC1) || strings.Contains(lockAfter, stackC2) {
			t.Errorf("zordon.lock unexpectedly bumped stack-only repo from %s to %s:\n%s", stackC1, stackC2, lockAfter)
		}
	})

	t.Run("shared repo imported by both package and workspace advances cleanly", func(t *testing.T) {
		const sharedRepo = "github.com/acme/shared"
		sharedGit := gitRepo(t, map[string]string{
			"mod/Alphasfile": pkgDB,
			"mod/Alphasfile.workspace": `
workspace "db" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "shared-v1" }
  }
}
`,
		})
		c1 := gitOut(t, sharedGit, "rev-parse", "HEAD")

		dir := t.TempDir()
		af := writeTree(t, dir, map[string]string{
			"Alphasfile": `
require "github.com/acme/shared" { ref = "main" }

import "github.com/acme/shared/mod" {}

workspace {
  import "github.com/acme/shared/mod" {}
}
`,
		})
		opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{sharedRepo: sharedGit}))
		opts.LoadWorkspaceImports = true

		if _, err := LoadTreeWith(af, opts); err != nil {
			t.Fatalf("seed LoadTreeWith: %v", err)
		}

		c2 := commitFile(t, sharedGit, "mod/Alphasfile.workspace", `
workspace "db" {
  file "doc" {
    path = "CLAUDE.md"
    create { body = "shared-v2" }
  }
}
`)

		updateOpts := opts
		updateOpts.UpdateWorkspaceImports = true
		tree, err := LoadTreeWith(af, updateOpts)
		if err != nil {
			t.Fatalf("update LoadTreeWith: %v", err)
		}
		spec, err := RenderWorkspaceFromTree(tree, wsFeatureInv(dir))
		if err != nil {
			t.Fatalf("RenderWorkspaceFromTree: %v", err)
		}
		if got := onlyFile(t, spec).Body; got != "shared-v2" {
			t.Errorf("shared Body = %q, want shared-v2", got)
		}
		changes := tree.LockChanges()
		if len(changes) != 1 || changes[0].Repo != sharedRepo || changes[0].Old != c1 || changes[0].New != c2 {
			t.Errorf("shared LockChanges = %+v, want %s %s -> %s", changes, sharedRepo, c1, c2)
		}
		lock := readFile(t, filepath.Join(dir, LockFileName))
		if !strings.Contains(lock, c2) || strings.Contains(lock, c1) {
			t.Errorf("zordon.lock did not advance shared repo to %s:\n%s", c2, lock)
		}
	})
}

func wsFeatureInv(root string) *invocation.InvocationState {
	return &invocation.InvocationState{
		Dir:       filepath.Join(root, "workspaces", "feature"),
		Workspace: "feature",
		StateDir:  filepath.Join(root, "workspaces", "feature"),
		FsHash:    "abcd1234ef567890",
		TmpDir:    "/tmp/zordon-abcd1234ef567890",
	}
}
