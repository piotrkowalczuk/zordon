package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

func TestRenderSource_pathBesideGit(t *testing.T) {
	cases := map[string]struct {
		pkg alphasfile.Package
	}{
		"present": {alphasfile.Package{Toolchain: "go", Git: "github.com/acme/ui", Src: "/checkouts/ui", Exe: "./ui"}},
		"missing": {alphasfile.Package{Toolchain: "go", Git: "github.com/acme/ui", SrcMissing: "/checkouts/ui", Exe: "./ui"}},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			f := hclwrite.NewEmptyFile()
			renderSource(f.Body(), &c.pkg)
			got := strings.Join(strings.Fields(string(f.Bytes())), " ")
			for _, want := range []string{`url = "github.com/acme/ui"`, `path = "/checkouts/ui"`, `exe = "./ui"`} {
				if !strings.Contains(got, want) {
					t.Errorf("renderSource() = %q, want %q in it", got, want)
				}
			}
		})
	}
}

func TestRunPlan_readOnlyLockAndAtomicError(t *testing.T) {
	tmp := t.TempDir()
	stackUpstream := filepath.Join(tmp, "stack-repo")
	fragUpstream := filepath.Join(tmp, "frag-repo")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(stackUpstream, "mod", invocation.AlphasfileName), `
package "mod" {
  component "c" {
    service "go" "svc" {
      package = "example.com/svc@v0.0.0"
    }
  }
}
`)
	gitRun(t, stackUpstream, "init", "-q", "-b", "main")
	gitRun(t, stackUpstream, "add", "-A")
	gitRun(t, stackUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init stack")

	mustWrite(t, filepath.Join(fragUpstream, "a", invocation.AlphasfileName), `
workspace "a" {
  file "cfg" {
    path = "settings.json"
    merge {
      format = "json"
      data   = { shared = "from-a" }
    }
  }
}
`)
	mustWrite(t, filepath.Join(fragUpstream, "b", invocation.AlphasfileName), `
workspace "b" {
  file "cfg" {
    path = "settings.json"
    merge {
      format = "json"
      data   = { shared = "from-b" }
    }
  }
}
`)
	gitRun(t, fragUpstream, "init", "-q", "-b", "main")
	gitRun(t, fragUpstream, "add", "-A")
	gitRun(t, fragUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init frag")

	const stackRepo = "github.com/acme/plan-stack"
	const fragRepo = "github.com/acme/plan-frag"
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+stackUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+stackRepo+".git")
	t.Setenv("GIT_CONFIG_KEY_1", "url.file://"+fragUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", "https://"+fragRepo+".git")

	// First: valid stack + single remote fragment -> succeeds without creating zordon.lock.
	af := filepath.Join(proj, invocation.AlphasfileName)
	mustWrite(t, af, `
require "`+stackRepo+`" { ref = "main" }
require "`+fragRepo+`" { ref = "main" }

import "`+stackRepo+`/mod" {}

workspace {
  import "`+fragRepo+`/a" {}
}
`)
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	var okOut bytes.Buffer
	if err := runPlan(t.Context(), &okOut, home, kc, nil, alphasfile.TestConfig{}); err != nil {
		t.Fatalf("runPlan(valid): %v", err)
	}
	if zfs.Exists(filepath.Join(proj, alphasfile.LockFileName)) {
		t.Fatal("runPlan created zordon.lock despite ReadOnlyLock")
	}
	if !strings.Contains(okOut.String(), `settings.json`) {
		t.Errorf("runPlan output missing settings.json:\n%s", okOut.String())
	}

	// Second: conflicting merge key between remote fragments -> returns error with 0 bytes written to stdout.
	mustWrite(t, af, `
require "`+stackRepo+`" { ref = "main" }
require "`+fragRepo+`" { ref = "main" }

import "`+stackRepo+`/mod" {}

workspace {
  import "`+fragRepo+`/a" {}
  import "`+fragRepo+`/b" {}
}
`)
	var errOut bytes.Buffer
	err := runPlan(t.Context(), &errOut, home, kc, nil, alphasfile.TestConfig{})
	if err == nil {
		t.Fatal("runPlan(merge conflict) succeeded, want error")
	}
	if errOut.Len() != 0 {
		t.Errorf("runPlan wrote %d bytes to stdout on error (want 0 atomic stdout):\n%s", errOut.Len(), errOut.String())
	}
	if zfs.Exists(filepath.Join(proj, alphasfile.LockFileName)) {
		t.Fatal("runPlan created zordon.lock on failing run")
	}
}

func TestRunPlan_jqExprAndSymlinkShadowing(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustDir(t, filepath.Join(root, "real"))
	if err := zfs.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "mod_a", invocation.AlphasfileName), `
workspace "mod_a" {
  file "doc" {
    path = "real/GUIDE.md"
    create { body = "from a\n" }
  }
  file "cfg" {
    path   = "settings"
    format = "json"
    expr   = jq::expr(".permissions.deny = ((.permissions.deny // []) + [\"Read(.env)\"] | unique)")
  }
}
`)
	mustWrite(t, filepath.Join(root, "mod_b", invocation.AlphasfileName), `
workspace "mod_b" {
  file "doc" {
    path = "link/GUIDE.md"
    create { body = "from b\n" }
  }
}
`)
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./mod_a" {}
  import "./mod_b" {}
}
`)
	t.Chdir(root)
	var out bytes.Buffer
	if err := runPlan(t.Context(), &out, home, zlock.NewGlobalKeychain(home), nil, alphasfile.TestConfig{}); err != nil {
		t.Fatalf("runPlan: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		`shadowed_by = "mod_b"`,
		`format = "json"`,
		`expr   = jq::expr(`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plan output missing %q:\n%s", want, got)
		}
	}
}
