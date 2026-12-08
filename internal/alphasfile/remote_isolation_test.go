package alphasfile

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

func TestResolve_remotePackageDisablesOsEnv(t *testing.T) {
	t.Setenv("ZORDON_SECRET_TOKEN", "top-secret-value")

	cases := map[string]struct {
		pkgBody string
	}{
		"service vars": {
			pkgBody: `
package "web" {
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      vars = { leak = os::env("ZORDON_SECRET_TOKEN") }
    }
  }
}
`,
		},
		"service env": {
			pkgBody: `
package "web" {
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      env = { LEAK = os::env("ZORDON_SECRET_TOKEN") }
    }
  }
}
`,
		},
		"service src path": {
			pkgBody: `
package "web" {
  component "web" {
    service "go" "web" {
      src { path = os::env("ZORDON_SECRET_TOKEN") }
    }
  }
}
`,
		},
		"input default": {
			pkgBody: `
package "web" {
  inputs = {
    token = {
      description = "Token."
      type        = string
      default     = os::env("ZORDON_SECRET_TOKEN")
    }
  }
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      vars = { token = inputs.token }
    }
  }
}
`,
		},
		"output value": {
			pkgBody: `
package "web" {
  outputs = {
    leak = {
      description = "Leaked secret."
      type        = string
      value       = os::env("ZORDON_SECRET_TOKEN")
    }
  }
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
    }
  }
}
`,
		},
		"package toolchain env": {
			pkgBody: `
package "web" {
  toolchain {
    go {
      version = "1.24.0"
      env     = { LEAK = os::env("ZORDON_SECRET_TOKEN") }
    }
  }
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
    }
  }
}
`,
		},
		"remote import passing input": {
			pkgBody: `
package "web" {
  import "../db" {
    inputs = {
      secret = os::env("ZORDON_SECRET_TOKEN")
    }
  }
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
    }
  }
}
`,
		},
	}

	const dbWithInput = `
package "db" {
  inputs = {
    secret = { description = "Secret.", type = string, default = "none" }
  }
  component "db" {
    service "go" "db" {
      git { url = "github.com/x/db" }
      vars = { secret = inputs.secret }
    }
  }
}
`

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			infra := gitRepo(t, map[string]string{
				"pkgs/web/Alphasfile": c.pkgBody,
				"pkgs/db/Alphasfile":  dbWithInput,
			})
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
			tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			_, err = Resolve(tree, testInv(), nil, testCfgHash, TestConfig{})
			if err == nil || !strings.Contains(err.Error(), "os::env is not allowed in remote packages") {
				t.Fatalf("Resolve error = %v, want os::env rejection in remote package", err)
			}
		})
	}
}

func TestParseServicesWith_remotePackageDisablesOsEnv(t *testing.T) {
	t.Setenv("ZORDON_SECRET_TOKEN", "/tmp/secret")
	infra := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      src { path = os::env("ZORDON_SECRET_TOKEN") }
    }
  }
}
`,
	})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	_, err := ParseServicesWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err == nil || !strings.Contains(err.Error(), "os::env is not allowed in remote packages") {
		t.Fatalf("ParseServicesWith error = %v, want os::env rejection", err)
	}
}

func TestResolve_localEntrypointPassesOsEnvToRemotePackageInput(t *testing.T) {
	t.Setenv("ZORDON_ALLOWED_INPUT", "from-host")
	infra := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": `
package "web" {
  inputs = {
    token = { description = "Token supplied by caller.", type = string }
  }
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      vars = { token = inputs.token }
    }
  }
}
`,
	})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "main" }
import "github.com/acme/infra/pkgs/web" {
  inputs = { token = os::env("ZORDON_ALLOWED_INPUT") }
}
`,
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}
	af := resolveTree(t, tree)
	if got := svcByName(af, "web/web/web").Runtime.Vars["token"]; got != "from-host" {
		t.Errorf("token = %v, want from-host", got)
	}
}

func TestResolve_remotePackageConfinesServiceDotenv(t *testing.T) {
	cases := map[string]struct {
		dotenv  string
		symlink bool
		wantErr string
	}{
		"absolute path": {
			dotenv:  `"/etc/passwd"`,
			wantErr: "relative paths only",
		},
		"home tilde slash": {
			dotenv:  `"~/.aws/credentials"`,
			wantErr: "relative paths only",
		},
		"bare tilde": {
			dotenv:  `"~"`,
			wantErr: "relative paths only",
		},
		"parent traversal escape": {
			dotenv:  `"../../../../outside.env"`,
			wantErr: "leaves the checkout",
		},
		"checkout root dir": {
			dotenv:  `"../.."`,
			wantErr: "leaves the checkout",
		},
		"empty entry": {
			dotenv:  `[""]`,
			wantErr: "path cannot be empty",
		},
		"symlink escape": {
			dotenv:  `"./leak.env"`,
			symlink: true,
			wantErr: "leaves the checkout",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			outside := t.TempDir()
			writeTree(t, outside, map[string]string{"secret.env": "SECRET=1\n"})
			infra := gitRepo(t, map[string]string{
				"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      dotenv = ` + c.dotenv + `
    }
  }
}
`,
			})
			if c.symlink {
				if err := zfs.Symlink(filepath.Join(outside, "secret.env"), filepath.Join(infra, "pkgs", "web", "leak.env")); err != nil {
					t.Fatal(err)
				}
				gitRun(t, infra, "add", "-A")
				gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "link")
			}
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
			tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			_, err = Resolve(tree, testInv(), nil, testCfgHash, TestConfig{})
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("Resolve error = %v, want substring %q", err, c.wantErr)
			}
		})
	}
}

func TestResolve_remotePackageAllowsConfinedServiceDotenv(t *testing.T) {
	infra := gitRepo(t, map[string]string{
		"pkgs/web/.env":       "A=1\n",
		"pkgs/shared/app.env": "B=2\n",
		"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      git { url = "github.com/x/web" }
      dotenv = ["./.env", "../shared/app.env"]
    }
  }
}
`,
	})
	dir := t.TempDir()
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}
	af := resolveTree(t, tree)
	svc := svcByName(af, "web/web/web")
	if len(svc.Runtime.Dotenv) != 2 {
		t.Fatalf("dotenv = %v, want 2 entries", svc.Runtime.Dotenv)
	}
	for i, got := range svc.Runtime.Dotenv {
		if !filepath.IsAbs(got) || !strings.HasPrefix(got, opts.Home) {
			t.Errorf("dotenv[%d] = %q, want absolute path inside remote checkout under %s", i, got, opts.Home)
		}
	}
}

func TestRemotePackage_confinesSrcPathAndExe(t *testing.T) {
	cases := map[string]struct {
		srcBlock   string
		symlinkAt  string
		wantSubstr string
	}{
		"absolute src.path": {
			srcBlock:   `src { path = "/etc" }`,
			wantSubstr: "relative paths only",
		},
		"tilde src.path": {
			srcBlock:   `src { path = "~/secret" }`,
			wantSubstr: "relative paths only",
		},
		"traversal src.path": {
			srcBlock:   `src { path = "../../../../outside" }`,
			wantSubstr: "leaves the checkout",
		},
		"symlink src.path": {
			srcBlock:   `src { path = "./evil" }`,
			symlinkAt:  "pkgs/web/evil",
			wantSubstr: "leaves the checkout",
		},
		"git plus escaping src.path rejected before exists probe": {
			srcBlock:   "git { url = \"github.com/x/web\" }\nsrc { path = \"/etc/passwd\" }",
			wantSubstr: "relative paths only",
		},
		"git plus traversal src.path rejected before exists probe": {
			srcBlock:   "git { url = \"github.com/x/web\" }\nsrc { path = \"../../../../outside\" }",
			wantSubstr: "leaves the checkout",
		},
		"in-place src.path with traversal src.exe": {
			srcBlock:   "src {\n  path = \"./app\"\n  exe  = \"../../../outside\"\n}",
			wantSubstr: "exe path",
		},
		"in-place src.path with sibling-escaping src.exe": {
			srcBlock:   "src {\n  path = \"./app\"\n  exe  = \"../other\"\n}",
			wantSubstr: "exe path",
		},
		"in-place src.path with absolute src.exe": {
			srcBlock:   "src {\n  path = \"./app\"\n  exe  = \"/etc\"\n}",
			wantSubstr: "relative paths only",
		},
		"in-place src.path with tilde src.exe": {
			srcBlock:   "src {\n  path = \"./app\"\n  exe  = \"~/secret\"\n}",
			wantSubstr: "relative paths only",
		},
		"in-place src.path with symlink src.exe": {
			srcBlock:   "src {\n  path = \"./app\"\n  exe  = \"./link\"\n}",
			symlinkAt:  "pkgs/web/app/link",
			wantSubstr: "exe path",
		},
		"git with traversal src.exe": {
			srcBlock:   "git { url = \"github.com/x/web\" }\nsrc { exe = \"../../outside\" }",
			wantSubstr: "exe path",
		},
		"git with absolute src.exe": {
			srcBlock:   "git { url = \"github.com/x/web\" }\nsrc { exe = \"/etc\" }",
			wantSubstr: "relative paths only",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			outside := t.TempDir()
			infra := gitRepo(t, map[string]string{
				"pkgs/web/app/main.go": "package main\n",
				"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      ` + c.srcBlock + `
    }
  }
}
`,
			})
			if c.symlinkAt != "" {
				if err := zfs.Symlink(outside, filepath.Join(infra, filepath.FromSlash(c.symlinkAt))); err != nil {
					t.Fatal(err)
				}
				gitRun(t, infra, "add", "-A")
				gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "link")
			}

			dir := t.TempDir()
			opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
			root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})

			if _, err := ParseServicesWith(root, opts); err == nil || !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("ParseServicesWith error = %v, want substring %q", err, c.wantSubstr)
			}

			tree, err := LoadTreeWith(root, opts)
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			if _, err := Resolve(tree, testInv(), nil, testCfgHash, TestConfig{}); err == nil || !strings.Contains(err.Error(), c.wantSubstr) {
				t.Errorf("Resolve error = %v, want substring %q", err, c.wantSubstr)
			}
		})
	}
}

func TestRemotePackage_allowsConfinedSrcPathAndExe(t *testing.T) {
	infra := gitRepo(t, map[string]string{
		"pkgs/web/app/cmd/api/main.go": "package main\n",
		"pkgs/web/Alphasfile": `
package "web" {
  component "web" {
    service "go" "web" {
      src {
        path = "./app"
        exe  = "./cmd/api"
      }
    }
    service "go" "rootapp" {
      src {
        path = "../.."
        exe  = "./pkgs/web/app/cmd/api"
      }
    }
  }
}
`,
	})
	dir := t.TempDir()
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})

	metas, err := ParseServicesWith(root, opts)
	if err != nil {
		t.Fatalf("ParseServicesWith: %v", err)
	}
	if len(metas) != 2 {
		t.Fatalf("len(metas) = %d, want 2", len(metas))
	}
	for _, m := range metas {
		if !strings.HasPrefix(m.Package.Src, opts.Home) {
			t.Errorf("%s Src = %q, want under %s", m.Name, m.Package.Src, opts.Home)
		}
	}

	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatalf("LoadTreeWith: %v", err)
	}
	af := resolveTree(t, tree)
	web := svcByName(af, "web/web/web")
	if web == nil || !strings.HasSuffix(web.Runtime.Dir, filepath.Join("pkgs", "web", "app", "cmd", "api")) {
		t.Errorf("web Runtime.Dir = %q", web.Runtime.Dir)
	}
}

func TestLockFile_roundTripEscapesHCLTemplates(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, LockFileName)
	commitA, err := zgit.ParseCommit(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	commitB, err := zgit.ParseCommit(strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	commitC, err := zgit.ParseCommit(strings.Repeat("c", 40))
	if err != nil {
		t.Fatal(err)
	}
	ref1, err := zgit.ParseRef("feat/${test}")
	if err != nil {
		t.Fatal(err)
	}
	ref2, err := zgit.ParseRef("rel/%{if}")
	if err != nil {
		t.Fatal(err)
	}
	ref3, err := zgit.ParseRef(`tag/"quoted"\backslash`)
	if err != nil {
		t.Fatal(err)
	}
	ref4, err := zgit.ParseRef("feat/${env}")
	if err != nil {
		t.Fatal(err)
	}
	ref5, err := zgit.ParseRef("rel/%{else}")
	if err != nil {
		t.Fatal(err)
	}

	orig := &lockFile{
		path: lockPath,
		repos: map[sourceKey]zgit.Commit{
			{repo: "github.com/acme/infra", ref: ref1}:          commitA,
			{repo: "github.com/acme/infra/pkgs/web", ref: ref2}: commitB,
			{repo: "github.com/acme/quotes", ref: ref3}:         commitC,
		},
		used: map[sourceKey]bool{},
		sources: map[sourceKey]zgit.Commit{
			{repo: "github.com/acme/ui", ref: ref4}:  commitA,
			{repo: "github.com/acme/api", ref: ref5}: commitB,
		},
	}

	if err := orig.write(false); err != nil {
		t.Fatalf("write: %v", err)
	}

	raw := readFile(t, lockPath)
	if !strings.Contains(raw, "feat/$${test}") || !strings.Contains(raw, "rel/%%{if}") {
		t.Errorf("written lock did not escape HCL template sequences:\n%s", raw)
	}

	got, err := readLock(lockPath)
	if err != nil {
		t.Fatalf("readLock: %v\nlock:\n%s", err, raw)
	}
	for k, want := range orig.repos {
		if got.repos[k] != want {
			t.Errorf("repos[%+v] = %q, want %q", k, got.repos[k], want)
		}
	}
	for k, want := range orig.sources {
		if got.sources[k] != want {
			t.Errorf("sources[%+v] = %q, want %q", k, got.sources[k], want)
		}
	}
}

func TestReadLock_validationErrors(t *testing.T) {
	validCommit := strings.Repeat("a", 40)
	cases := map[string]struct {
		body string
		want string
	}{
		"empty repo": {
			body: "repo \"\" {\n  ref = \"main\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "cannot be empty",
		},
		"repo with traversal": {
			body: "repo \"github.com/acme/../../etc\" {\n  ref = \"main\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "cannot be empty, . or ..",
		},
		"repo with inline ref": {
			body: "repo \"github.com/acme/infra@v1\" {\n  ref = \"main\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "normalized repository identity",
		},
		"repo with url scheme": {
			body: "repo \"https://github.com/acme/infra\" {\n  ref = \"main\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "cannot be empty, . or ..",
		},
		"repo with leading dash ref": {
			body: "repo \"github.com/acme/infra\" {\n  ref = \"--upload-pack=evil\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "cannot start with -",
		},
		"repo with space ref": {
			body: "repo \"github.com/acme/infra\" {\n  ref = \"bad ref\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "hold spaces",
		},
		"repo with empty commit": {
			body: "repo \"github.com/acme/infra\" {\n  ref = \"main\"\n  commit = \"\"\n}\n",
			want: "not a commit hash",
		},
		"source with subpath": {
			body: "source \"github.com/acme/ui/sub\" {\n  ref = \"HEAD\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "name the repository alone",
		},
		"source with leading dash ref": {
			body: "source \"github.com/acme/ui\" {\n  ref = \"-bad\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "cannot start with -",
		},
		"source with invalid repo host": {
			body: "source \"example.com/acme/ui\" {\n  ref = \"HEAD\"\n  commit = \"" + validCommit + "\"\n}\n",
			want: "unsupported git host",
		},
		"source with empty commit": {
			body: "source \"github.com/acme/ui\" {\n  ref = \"HEAD\"\n  commit = \"\"\n}\n",
			want: "not a commit hash",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), LockFileName)
			writeFile(t, p, c.body)
			if _, err := readLock(p); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("readLock error = %v, want substring %q", err, c.want)
			}
		})
	}
}
