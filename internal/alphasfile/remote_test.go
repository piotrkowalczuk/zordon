package alphasfile

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/ztest"
)

const remoteRepo = "github.com/acme/infra"

const pkgDB = `
package "db" {
  component "db" {
    service "go" "db" {
      git { url = "github.com/x/db" }
    }
  }
}
`

// pkgWebRequiring is pkgWeb with one more line at the top of its package
// block.
func pkgWebRequiring(line string) string {
	return strings.Replace(pkgWeb, "package \"web\" {\n", "package \"web\" {\n  "+line+"\n", 1)
}

// webAt is an entrypoint importing pkgs/web of the infra repository at ref.
func webAt(ref string) string {
	return "require \"github.com/acme/infra\" { ref = \"" + ref + "\" }\nimport \"github.com/acme/infra/pkgs/web\" {}\n"
}

func TestLoadTreeWith_remoteImportFetchesAndLocks(t *testing.T) {
	infra, main := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	f := newRepoFetcher(map[string]string{remoteRepo: infra})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, f))
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web"}) {
		t.Errorf("services = %v", got)
	}
	lock := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, "`zordon pkg update` moves the pins") || !strings.Contains(lock, `repo "github.com/acme/infra"`) || !strings.Contains(lock, `commit = "`+main+`"`) || !strings.Contains(lock, `ref    = "main"`) {
		t.Errorf("lock file:\n%s", lock)
	}
	if ch := tree.LockChanges(); len(ch) != 1 || ch[0].New != main || ch[0].Old != "" {
		t.Errorf("changes = %+v", ch)
	}
	if !strings.Contains(string(tree.Bytes()), remoteRepo+"@"+main+"//pkgs/web/Alphasfile") {
		t.Error("the config hash must record the remote identity and commit")
	}
	if edges := tree.Imports(); len(edges) != 1 || edges[0].Origin != remoteRepo+"@"+main[:12] {
		t.Errorf("edges = %+v", edges)
	}
}

func TestLoadTreeWith_lockedRepoLoadsOffline(t *testing.T) {
	infra, main := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	commitFile(t, infra, "pkgs/web/NOTE", "moved on")
	opts.Fetcher = nil
	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatalf("a locked, checked-out repository needs no fetch: %v", err)
	}
	if !strings.Contains(string(tree.Bytes()), remoteRepo+"@"+main) {
		t.Error("the lock must pin the old commit even though main moved")
	}
}

func TestLoadTreeWith_updateMovesTheLock(t *testing.T) {
	infra, main := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	next := commitFile(t, infra, "pkgs/web/NOTE", "moved on")
	opts.UpdateAll = true
	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if ch := tree.LockChanges(); len(ch) != 1 || ch[0].Old != main || ch[0].New != next {
		t.Errorf("changes = %+v, want %s -> %s", ch, main, next)
	}
	if lock := readFile(t, filepath.Join(dir, LockFileName)); !strings.Contains(lock, next) {
		t.Errorf("lock file:\n%s", lock)
	}
}

func TestLoadTreeWith_updateResolvesARepositoryOnce(t *testing.T) {
	infra, _ := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main") + "import \"github.com/acme/infra/pkgs/db\" {}\n"})
	f := newRepoFetcher(map[string]string{remoteRepo: infra})
	opts := remoteOpts(t, dir, f)
	opts.UpdateAll = true
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	if f.resolves != 1 {
		t.Errorf("resolves = %d; one load resolves a repository once, so every import of it reads the same commit", f.resolves)
	}
}

func TestLoadTreeWith_changedRefResolvesAgain(t *testing.T) {
	infra, _ := infraRepo(t)
	v1 := gitOut(t, infra, "rev-parse", "v1^{commit}")
	commitFile(t, infra, "pkgs/web/NOTE", "after v1")
	dir := t.TempDir()
	opts := remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra}))
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{"Alphasfile": webAt("v1")})
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	lock := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, `ref    = "v1"`) || !strings.Contains(lock, v1) {
		t.Errorf("an import that names another version re-resolves; lock:\n%s", lock)
	}
}

func TestLoadTreeWith_oneVersionPerRepository(t *testing.T) {
	infra, _ := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile":     "import \"./app\" {}\nimport \"./ops\" {}\n",
		"app/Alphasfile": "package \"app\" {\n  require \"github.com/acme/infra\" { ref = \"main\" }\n  import \"github.com/acme/infra/pkgs/web\" {}\n}\n",
		"ops/Alphasfile": "package \"ops\" {\n  require \"github.com/acme/infra\" { ref = \"v1\" }\n  import \"github.com/acme/infra/pkgs/db\" {}\n}\n",
	})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err == nil || !strings.Contains(err.Error(), "one stack uses one version of a repository, so pin it in "+root) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_entrypointRequireWins(t *testing.T) {
	infra, _ := infraRepo(t)
	v1 := gitOut(t, infra, "rev-parse", "v1^{commit}")
	commitFile(t, infra, "pkgs/web/NOTE", "after v1")
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile":     "require \"github.com/acme/infra\" { ref = \"v1\" }\nimport \"./app\" {}\n",
		"app/Alphasfile": "package \"app\" {\n  require \"github.com/acme/infra\" { ref = \"main\" }\n  import \"github.com/acme/infra/pkgs/web\" {}\n}\n",
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tree.Bytes()), remoteRepo+"@"+v1) {
		t.Error("the entrypoint's require picks the version for the whole stack")
	}
}

func TestLoadTreeWith_switchedOffRemoteImportIsStillLocked(t *testing.T) {
	infra, main := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": `import "./prom" {}`,
		"prom/Alphasfile": `
package "prom" {
  require "github.com/acme/infra" { ref = "main" }
  features = { tsdb = { description = "Stores samples in the tsdb package." } }

  import "github.com/acme/infra/pkgs/db" {
    enabled = features.tsdb
  }
}
`,
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceNames(resolveTree(t, tree)); len(got) != 0 {
		t.Errorf("services = %v; the feature is off", got)
	}
	if lock := readFile(t, filepath.Join(dir, LockFileName)); !strings.Contains(lock, main) {
		t.Errorf("an import switched off by a feature is still resolved and locked, so turning the feature on needs no new version; lock:\n%s", lock)
	}
}

func TestLoadTreeWith_remoteImportNeedsRequire(t *testing.T) {
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": `import "github.com/acme/infra/pkgs/web" {}`})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(nil)))
	want := `no version of github.com/acme/infra is required here; add require "github.com/acme/infra" { ref = "<branch, tag or commit>" } at the top of ` + root + ", or run zordon pkg get github.com/acme/infra@<ref>"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_versionInPathIsRejected(t *testing.T) {
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": `import "github.com/acme/infra/pkgs/web@main" {}`})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(nil)))
	if err == nil || !strings.Contains(err.Error(), `a version is not part of an import path; drop @main and add require "github.com/acme/infra" { ref = "main" }`) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_requireFromZordonMod(t *testing.T) {
	infra, main := infraRepo(t)
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		ModFileName:        "module = \"github.com/acme/stack\"\nrequire \"github.com/acme/infra\" { ref = \"main\" }\n",
		"place/Alphasfile": `import "github.com/acme/infra/pkgs/web" {}`,
	})
	root := filepath.Join(dir, "place", "Alphasfile")
	tree, err := LoadTreeWith(root, remoteOpts(t, filepath.Join(dir, "place"), newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tree.Bytes()), remoteRepo+"@"+main) {
		t.Error("a file takes its versions from the zordon.mod above it")
	}
}

func TestLoadTreeWith_fileRequireUnderZordonMod(t *testing.T) {
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		ModFileName:  `module = "github.com/acme/stack"`,
		"Alphasfile": "require \"github.com/acme/infra\" { ref = \"main\" }\n",
	})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, nil))
	if err == nil || !strings.Contains(err.Error(), "belongs to the module of "+filepath.Join(dir, ModFileName)+", so its versions live there; move the require into it") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_requireErrors(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"version":   {`require "github.com/acme/infra@v1" { ref = "main" }`, `name the repository alone`},
		"empty ref": {`require "github.com/acme/infra" { ref = "" }`, "ref names a branch, tag or commit and cannot be empty"},
		"repeated":  {"require \"github.com/acme/infra\" { ref = \"a\" }\nrequire \"github.com/acme/infra\" { ref = \"b\" }", "repeats the require at"},
		"no ref":    {`require "github.com/acme/infra" {}`, `The argument "ref" is required`},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": c.body + "\n"})
			if _, err := LoadTreeWith(root, remoteOpts(t, dir, nil)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestLoadTreeWith_subpathRequireLongestPrefix(t *testing.T) {
	infra, v1 := infraRepo(t)
	v2 := commitFile(t, infra, "pkgs/web/Alphasfile", strings.Replace(pkgWeb, "8080", "9090", 1))
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra" { ref = "` + v1 + `" }
require "github.com/acme/infra/pkgs/web" { ref = "` + v2 + `" }
import "github.com/acme/infra/pkgs/web" {}
import "github.com/acme/infra/pkgs/db" {}
`,
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	af := resolveTree(t, tree)
	if got := fmt.Sprint(svcByName(af, "web/web/web").Runtime.Vars["port"]); got != "9090" {
		t.Errorf("web port = %s, want 9090 (from subpath require)", got)
	}
	if svcByName(af, "db/db/db") == nil {
		t.Errorf("db service missing, services = %v", serviceNames(af))
	}
}

func TestLoadTreeWith_subpackagePinnedToDifferentVersion(t *testing.T) {
	infra, v1 := infraRepo(t)
	v2 := commitFile(t, infra, "pkgs/web/Alphasfile", strings.Replace(pkgWeb, "8080", "9090", 1))
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra/pkgs/web" { ref = "` + v2 + `" }
import "github.com/acme/infra/pkgs/web" {}
import "./billing" {}
`,
		"billing/Alphasfile": `
package "billing" {
  require "github.com/acme/infra/pkgs/web" { ref = "` + v1 + `" }
  import "github.com/acme/infra/pkgs/web" {}

  component "api" {
    service "go" "api" {
      git { url = "github.com/x/api" }
      vars = { web_port = package.web.component.web.service.go.web.vars.port }
    }
  }
}
`,
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	af := resolveTree(t, tree)
	if got := fmt.Sprint(svcByName(af, "web/web/web").Runtime.Vars["port"]); got != "9090" {
		t.Errorf("entry web port = %s, want 9090", got)
	}
	if got := fmt.Sprint(svcByName(af, "billing/web/web/web").Runtime.Vars["port"]); got != "8080" {
		t.Errorf("billing/web port = %s, want 8080", got)
	}
	if got := fmt.Sprint(svcByName(af, "billing/api/api").Runtime.Vars["web_port"]); got != "8080" {
		t.Errorf("billing api web_port = %s, want 8080", got)
	}
}

func TestLoadTreeWith_nestedPackageWithoutRequireInheritsEntrypointPin(t *testing.T) {
	infra, v1 := infraRepo(t)
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": `
require "github.com/acme/infra/pkgs/web" { ref = "` + v1 + `" }
import "github.com/acme/infra/pkgs/web" {}
import "./orders" {
  packages = {
    web = package.web
  }
}
`,
		"orders/Alphasfile": `
package "orders" {
  import "github.com/acme/infra/pkgs/web" {}

  component "api" {
    service "go" "api" {
      git { url = "github.com/x/api" }
      vars = { web_port = package.web.component.web.service.go.web.vars.port }
    }
  }
}
`,
	})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	af := resolveTree(t, tree)
	if got := fmt.Sprint(svcByName(af, "orders/api/api").Runtime.Vars["web_port"]); got != "8080" {
		t.Errorf("orders api web_port = %s, want 8080", got)
	}
}

func TestLoadTreeWith_remoteFileImportsItsOwnRepository(t *testing.T) {
	infra := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": pkgWebRequiring(`import "github.com/acme/infra/pkgs/db" {}`),
		"pkgs/db/Alphasfile":  pkgDB,
	})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatalf("a file naming its own repository reads the same checkout, without a require: %v", err)
	}
	if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web", "db/db/db"}) {
		t.Errorf("services = %v", got)
	}
}

func TestLoadTreeWith_searchByZordonMod(t *testing.T) {
	checkout := t.TempDir()
	writeTree(t, checkout, map[string]string{
		ModFileName:           `module = "github.com/acme/infra"`,
		"pkgs/web/Alphasfile": pkgWeb,
	})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	opts := remoteOpts(t, dir, nil)
	opts.Search = []string{checkout}
	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web"}) {
		t.Errorf("services = %v", got)
	}
	if edges := tree.Imports(); len(edges) != 1 || edges[0].Origin != "search "+checkout {
		t.Errorf("edges = %+v", edges)
	}
	if zfs.Exists(filepath.Join(dir, LockFileName)) {
		t.Error("a repository provided by search is not locked")
	}
}

func TestLoadTreeWith_searchKeepsTheLockedPin(t *testing.T) {
	infra, main := infraRepo(t)
	other := gitRepo(t, map[string]string{"pkgs/db/Alphasfile": pkgDB})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	f := newRepoFetcher(map[string]string{remoteRepo: infra, "github.com/acme/other": other})
	opts := remoteOpts(t, dir, f)
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	checkout := t.TempDir()
	writeTree(t, checkout, map[string]string{
		ModFileName:           `module = "github.com/acme/infra"`,
		"pkgs/web/Alphasfile": pkgWeb,
	})
	writeTree(t, dir, map[string]string{"Alphasfile": webAt("main") + "require \"github.com/acme/other\" { ref = \"main\" }\nimport \"github.com/acme/other/pkgs/db\" {}\n"})
	opts.Search = []string{checkout}
	if _, err := LoadTreeWith(root, opts); err != nil {
		t.Fatal(err)
	}
	lock := readFile(t, filepath.Join(dir, LockFileName))
	if !strings.Contains(lock, `repo "github.com/acme/other"`) || !strings.Contains(lock, `repo "github.com/acme/infra"`) || !strings.Contains(lock, main) {
		t.Errorf("a repository served by search keeps its pin when the lock is rewritten; lock:\n%s", lock)
	}
}

func TestLoadTreeWith_searchByLayout(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{"github.com/acme/infra/pkgs/web/Alphasfile": pkgWeb})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	opts := remoteOpts(t, dir, nil)
	opts.Search = []string{src}
	tree, err := LoadTreeWith(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web"}) {
		t.Errorf("services = %v", got)
	}
}

func TestLoadTreeWith_searchDuplicateProvider(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		writeTree(t, d, map[string]string{ModFileName: `module = "github.com/acme/infra"`, "pkgs/web/Alphasfile": pkgWeb})
	}
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	opts := remoteOpts(t, dir, nil)
	opts.Search = []string{a, b}
	_, err := LoadTreeWith(root, opts)
	if err == nil || !strings.Contains(err.Error(), "is provided by 2 search entries in zordon.work") || !strings.Contains(err.Error(), "keep one of them") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_remoteFilesStayInsideTheirCheckout(t *testing.T) {
	cases := map[string]struct{ require, want string }{
		"escape":   {`import "../../../../outside" {}`, "leaves the checkout of github.com/acme/infra@"},
		"absolute": {`import "/etc" {}`, "a file fetched from a remote repository may import relative paths only"},
		"home":     {`import "~/x" {}`, "a file fetched from a remote repository may import relative paths only"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			infra := gitRepo(t, map[string]string{"pkgs/web/Alphasfile": pkgWebRequiring(c.require)})
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
			_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestLoadTreeWith_identityCannotLeaveItsRepository(t *testing.T) {
	cases := map[string]string{
		"parent in path":  "github.com/acme/infra/../../outside",
		"dot in path":     "github.com/acme/infra/./pkgs/web",
		"parent as owner": "github.com/../infra/pkgs/web",
	}
	for hint, path := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": "require \"github.com/acme/infra\" { ref = \"main\" }\nimport \"" + path + "\" {}\n"})
			_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(nil)))
			if err == nil || !strings.Contains(err.Error(), "cannot be empty, . or ..") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestLoadTreeWith_remoteFileImportsItsOwnRepositoryOutsideIt(t *testing.T) {
	infra := gitRepo(t, map[string]string{"pkgs/web/Alphasfile": pkgWebRequiring(`import "github.com/acme/infra/../../../outside" {}`)})
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err == nil || !strings.Contains(err.Error(), "cannot be empty, . or ..") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_symlinkCannotLeaveTheCheckout(t *testing.T) {
	outside := t.TempDir()
	writeTree(t, outside, map[string]string{"Alphasfile": pkgDB})
	infra := gitRepo(t, map[string]string{"pkgs/web/Alphasfile": pkgWebRequiring(`import "../evil" {}`)})
	if err := zfs.Symlink(outside, filepath.Join(infra, "pkgs", "evil")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, infra, "add", "-A")
	gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "link")
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err == nil || !strings.Contains(err.Error(), "leaves the checkout of github.com/acme/infra@") {
		t.Fatalf("a symlink inside a fetched repository must not reach the machine, got %v", err)
	}
}

func TestLoadTreeWith_symlinkedIdentityCannotLeaveTheCheckout(t *testing.T) {
	cases := map[string]struct{ entry, web string }{
		"from the entrypoint":          {entry: "require \"github.com/acme/infra\" { ref = \"main\" }\nimport \"github.com/acme/infra/pkgs/evil\" {}\n"},
		"from a file of the same repo": {entry: webAt("main"), web: `import "github.com/acme/infra/pkgs/evil" {}`},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			outside := t.TempDir()
			writeTree(t, outside, map[string]string{"Alphasfile": pkgDB})
			web := pkgWeb
			if c.web != "" {
				web = pkgWebRequiring(c.web)
			}
			infra := gitRepo(t, map[string]string{"pkgs/web/Alphasfile": web})
			if err := zfs.Symlink(outside, filepath.Join(infra, "pkgs", "evil")); err != nil {
				t.Fatal(err)
			}
			gitRun(t, infra, "add", "-A")
			gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "link")
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": c.entry})
			_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
			if err == nil || !strings.Contains(err.Error(), "leaves the checkout of github.com/acme/infra@") {
				t.Fatalf("an identity whose path is a symlink out of the repository must not reach the machine, got %v", err)
			}
		})
	}
}

func TestLoadTreeWith_symlinkedFileCannotLeaveTheCheckout(t *testing.T) {
	cases := map[string]struct {
		link  string
		files map[string]string
	}{
		"package Alphasfile": {link: "pkgs/web/Alphasfile", files: map[string]string{"pkgs/web/README": "web"}},
		"zordon.mod":         {link: ModFileName, files: map[string]string{"pkgs/web/Alphasfile": pkgWeb}},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			outside := t.TempDir()
			writeTree(t, outside, map[string]string{"Alphasfile": pkgWeb, ModFileName: `module = "github.com/acme/infra"`})
			infra := gitRepo(t, c.files)
			if err := zfs.Symlink(filepath.Join(outside, filepath.Base(c.link)), filepath.Join(infra, filepath.FromSlash(c.link))); err != nil {
				t.Fatal(err)
			}
			gitRun(t, infra, "add", "-A")
			gitRun(t, infra, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "link")
			dir := t.TempDir()
			root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
			_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
			if err == nil || !strings.Contains(err.Error(), "leaves the checkout") {
				t.Fatalf("a file of a fetched repository that links out of it must not be read, got %v", err)
			}
		})
	}
}

func TestLoadTreeWith_refCannotBeAnOption(t *testing.T) {
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": "require \"github.com/acme/infra\" { ref = \"--upload-pack=touch /tmp/x\" }\nimport \"github.com/acme/infra/pkgs/web\" {}\n"})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(nil)))
	if err == nil || !strings.Contains(err.Error(), "ref names a branch, tag or commit; it cannot start with - or hold spaces") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_lockCommitMustBeAHash(t *testing.T) {
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{
		"Alphasfile": webAt("main"),
		LockFileName: "repo \"github.com/acme/infra\" {\n  ref    = \"main\"\n  commit = \"../../../../etc\"\n}\n",
	})
	_, err := LoadTreeWith(root, remoteOpts(t, dir, nil))
	if err == nil || !strings.Contains(err.Error(), `commit "../../../../etc" is not a commit hash`) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadTreeWith_remoteRelativeRequireInsideCheckout(t *testing.T) {
	infra := gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": pkgWebRequiring(`import "../db" {}`),
		"pkgs/db/Alphasfile":  pkgDB,
	})
	main := gitOut(t, infra, "rev-parse", "HEAD")
	dir := t.TempDir()
	root := writeTree(t, dir, map[string]string{"Alphasfile": webAt("main")})
	tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
	if err != nil {
		t.Fatal(err)
	}
	if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web", "db/db/db"}) {
		t.Errorf("services = %v", got)
	}
	if !strings.Contains(string(tree.Bytes()), remoteRepo+"@"+main+"//pkgs/db/Alphasfile") {
		t.Error("a relative file inside a checkout keeps the remote identity in the hash")
	}
}

func TestLoadTreeWith_perModuleZordonModInSubdirectories(t *testing.T) {
	infra := gitRepo(t, map[string]string{
		"pkgs/db/zordon.mod":  "module = \"github.com/acme/infra/pkgs/db\"\n",
		"pkgs/db/Alphasfile":  pkgDB,
		"pkgs/web/zordon.mod": "module = \"github.com/acme/infra/pkgs/web\"\nrequire \"github.com/acme/infra/pkgs/db\" { ref = \"pkgs/db/v0.1.0\" }\n",
		"pkgs/web/Alphasfile": pkgWebRequiring(`import "github.com/acme/infra/pkgs/db" {}`),
	})
	gitRun(t, infra, "tag", "pkgs/db/v0.1.0")
	gitRun(t, infra, "tag", "pkgs/web/v0.1.0")

	t.Run("remote fetch resolves module require from its own zordon.mod", func(t *testing.T) {
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			ModFileName:  "module = \"github.com/acme/app\"\nrequire \"github.com/acme/infra/pkgs/web\" { ref = \"pkgs/web/v0.1.0\" }\n",
			"Alphasfile": `import "github.com/acme/infra/pkgs/web" {}` + "\n",
		})
		tree, err := LoadTreeWith(root, remoteOpts(t, dir, newRepoFetcher(map[string]string{remoteRepo: infra})))
		if err != nil {
			t.Fatal(err)
		}
		if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web", "db/db/db"}) {
			t.Fatalf("services = %v", got)
		}
	})

	t.Run("zordon.work search at repo root discovers subdirectory zordon.mod", func(t *testing.T) {
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			ModFileName:  "module = \"github.com/acme/app\"\nrequire \"github.com/acme/infra/pkgs/web\" { ref = \"pkgs/web/v0.1.0\" }\n",
			"Alphasfile": `import "github.com/acme/infra/pkgs/web" {}` + "\n",
		})
		opts := remoteOpts(t, dir, nil)
		opts.Search = []string{infra}
		tree, err := LoadTreeWith(root, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web", "db/db/db"}) {
			t.Fatalf("services = %v", got)
		}
	})

	t.Run("zordon.work search at repo root with both root and subdirectory zordon.mod", func(t *testing.T) {
		both := t.TempDir()
		writeTree(t, both, map[string]string{
			ModFileName:           "module = \"github.com/acme/infra\"\n",
			"pkgs/db/zordon.mod":  "module = \"github.com/acme/infra/pkgs/db\"\n",
			"pkgs/db/Alphasfile":  pkgDB,
			"pkgs/web/zordon.mod": "module = \"github.com/acme/infra/pkgs/web\"\nrequire \"github.com/acme/infra/pkgs/db\" { ref = \"pkgs/db/v0.1.0\" }\n",
			"pkgs/web/Alphasfile": pkgWebRequiring(`import "github.com/acme/infra/pkgs/db" {}`),
		})
		dir := t.TempDir()
		root := writeTree(t, dir, map[string]string{
			ModFileName:  "module = \"github.com/acme/app\"\nrequire \"github.com/acme/infra/pkgs/web\" { ref = \"pkgs/web/v0.1.0\" }\n",
			"Alphasfile": `import "github.com/acme/infra/pkgs/web" {}` + "\n",
		})
		opts := remoteOpts(t, dir, nil)
		opts.Search = []string{both}
		tree, err := LoadTreeWith(root, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := serviceNames(resolveTree(t, tree)); !equalStrs(got, []string{"web/web/web", "db/db/db"}) {
			t.Fatalf("services = %v", got)
		}
	})
}

func TestReadWorkFile(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"code/infra/.keep": "", "zordon.work": "search \"./code/infra\" {}\n"})
	got, err := ReadWorkFile(filepath.Join(dir, "zordon.work"))
	if err != nil || !equalStrs(got, []string{filepath.Join(dir, "code", "infra")}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestReadWorkFile_errors(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"missing dir":   {`search "./nope" {}`, "is not a directory"},
		"repeated":      {"search \"./code\" {}\nsearch \"./code/\" {}\n", "repeats the entry at"},
		"unknown field": {`project "./code" {}`, `Blocks of type "project" are not expected here`},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, map[string]string{"code/.keep": "", "zordon.work": c.body + "\n"})
			if _, err := ReadWorkFile(filepath.Join(dir, "zordon.work")); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestReadMod_rejectsAnInvalidModule(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{ModFileName: `module = "example.com/x/y"`})
	if _, err := readMod(dir); err == nil || !strings.Contains(err.Error(), "unsupported git host") {
		t.Fatalf("got %v", err)
	}
}

func TestConfined_relativeRoot(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	t.Chdir(work)

	root := filepath.Join(".zordon", "mod", "github.com", "acme", "y@c2")
	sibling := filepath.Join(".zordon", "mod", "github.com", "acme", "other@c1")
	if err := zfs.EnsureDir(root); err != nil {
		t.Fatal(err)
	}
	if err := zfs.EnsureDir(sibling); err != nil {
		t.Fatal(err)
	}
	if err := zfs.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		path string
		want bool
	}{
		"checkout root":    {path: root, want: true},
		"inside checkout":  {path: filepath.Join(root, "pkgs", "web", "Alphasfile"), want: true},
		"sibling checkout": {path: filepath.Join(sibling, "secret"), want: false},
		"etc passwd":       {path: filepath.Join("etc", "passwd"), want: false},
		"symlink escape":   {path: filepath.Join(root, "link", "secret"), want: false},
		"mod above root":   {path: filepath.Join(".zordon", "mod", "github.com", "acme", ModFileName), want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := confined(root, c.path); got != c.want {
				t.Errorf("confined(%q, %q) = %v, want %v", root, c.path, got, c.want)
			}
		})
	}
}

func TestNewIdentitySource_normalizesHome(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal("UserHomeDir unavailable on this platform")
	}

	srcTilde, err := newIdentitySource(LoadOptions{Home: "  ~/custom-zordon  "})
	if err != nil {
		t.Fatalf("newIdentitySource(tilde): %v", err)
	}
	if want := filepath.Join(home, "custom-zordon"); srcTilde.opts.Home != want {
		t.Errorf("Home = %q, want %q", srcTilde.opts.Home, want)
	}

	srcBlank, err := newIdentitySource(LoadOptions{Home: "   "})
	if err != nil {
		t.Fatalf("newIdentitySource(blank): %v", err)
	}
	if srcBlank.opts.Home != "" {
		t.Errorf("Home = %q, want empty", srcBlank.opts.Home)
	}

	srcRel, err := newIdentitySource(LoadOptions{Home: ".zordon"})
	if err != nil {
		t.Fatalf("newIdentitySource(rel): %v", err)
	}
	if !filepath.IsAbs(srcRel.opts.Home) {
		t.Errorf("Home = %q, want absolute", srcRel.opts.Home)
	}
}

// repoFetcher serves repository identities from local git repositories, so
// remote resolution is exercised without the network.
type repoFetcher struct {
	repos    map[string]string
	resolves int
}

func newRepoFetcher(repos map[string]string) *repoFetcher {
	return &repoFetcher{repos: repos}
}

func (f *repoFetcher) Resolve(repo zgit.Repo, ref zgit.Ref) (zgit.Commit, error) {
	f.resolves++
	local, ok := f.repos[repo.String()]
	if !ok {
		return zgit.Commit{}, &exec.Error{Name: repo.String(), Err: exec.ErrNotFound}
	}
	out, err := exec.Command("git", "-C", local, "rev-parse", "--verify", ref.String()+"^{commit}").Output()
	if err != nil {
		return zgit.Commit{}, err
	}
	return zgit.ParseCommit(strings.TrimSpace(string(out)))
}

func (f *repoFetcher) Materialize(repo zgit.Repo, commit zgit.Commit, dest string) error {
	if zfs.Exists(dest) {
		return nil
	}
	if out, err := exec.Command("git", "clone", "-q", f.repos[repo.String()], dest).CombinedOutput(); err != nil {
		return &exec.ExitError{Stderr: out}
	}
	return exec.Command("git", "-C", dest, "checkout", "-q", "--detach", commit.String()).Run()
}

func remoteOpts(t *testing.T, dir string, f Fetcher) LoadOptions {
	t.Helper()
	home := t.TempDir()
	opts := LoadOptions{Home: home, LockPath: filepath.Join(dir, LockFileName), Keychain: zlock.NewGlobalKeychain(home)}
	if f != nil {
		opts.Fetcher = f
	}
	return opts
}

// infraRepo is a repository with packages pkgs/web and pkgs/db, tagged v1.
func infraRepo(t *testing.T) (repo, head string) {
	t.Helper()
	repo = gitRepo(t, map[string]string{
		"pkgs/web/Alphasfile": pkgWeb,
		"pkgs/db/Alphasfile":  pkgDB,
	})
	gitRun(t, repo, "tag", "v1")
	return repo, gitOut(t, repo, "rev-parse", "HEAD")
}

func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	ztest.AssertSystem(t)
	repo := t.TempDir()
	writeTree(t, repo, files)
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	return repo
}

func commitFile(t *testing.T, repo, rel, body string) string {
	t.Helper()
	writeTree(t, repo, map[string]string{rel: body})
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "-c", "user.email=a@b", "-c", "user.name=z", "-c", "commit.gpgsign=false", "commit", "-q", "-m", rel)
	return gitOut(t, repo, "rev-parse", "HEAD")
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := zfs.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func resolveTree(t *testing.T, tree *Tree) *Alphasfile {
	t.Helper()
	af, err := Resolve(tree, testInv(), nil, testCfgHash, TestConfig{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return af
}
