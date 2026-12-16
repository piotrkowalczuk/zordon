package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zdoc"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

func TestWorkspaceFilePath_accepts(t *testing.T) {
	inv := namedWorkspaceInv("/proj", "feature")

	cases := map[string]string{
		"top level":                    "CLAUDE.md",
		"nested dotdir":                ".claude/settings.json",
		"devcontainer":                 ".devcontainer/devcontainer.json",
		"deeply nested":                "a/b/c/d.txt",
		"interior climb":               "a/../CLAUDE.md",
		"name resembling src":          "srcnotes.md",
		"name resembling etc":          "etcetera.txt",
		"src as a filename, not a dir": "src.md",
	}

	for hint, rel := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := workspaceFilePath(inv, nil, rel)
			if err != nil {
				t.Fatalf("workspaceFilePath(%q) = %v, want it accepted", rel, err)
			}
			if !zfs.Within(inv.Dir, got) {
				t.Errorf("workspaceFilePath(%q) = %q, outside %q", rel, got, inv.Dir)
			}
		})
	}
}

// TestWorkspaceFilePath_rejects covers the two reasons a target is refused:
// it leaves the workspace, or it lands in a subtree owned by zordon or by a
// service's git checkout.
func TestWorkspaceFilePath_rejects(t *testing.T) {
	inv := namedWorkspaceInv("/proj", "feature")

	cases := map[string]struct {
		rel  string
		want string
	}{
		"parent climb":     {rel: "../escape.md", want: "escapes the workspace"},
		"deep climb":       {rel: "../../../etc/passwd", want: "escapes the workspace"},
		"absolute":         {rel: "/etc/passwd", want: "must be relative"},
		"service checkout": {rel: "src/api/CLAUDE.md", want: "src/"},
		"src itself":       {rel: "src/x", want: "src/"},
		"build output":     {rel: "bin/tool", want: "bin/"},
		"service config":   {rel: "etc/api/conf", want: "etc/"},
		"service state":    {rel: "var/api/data", want: "var/"},
		"workspace marker": {rel: invocation.WorkspaceMarker, want: "zordon's own"},
		"zordon lock":      {rel: "zordon.lock", want: "zordon's own"},
		"alpha lock":       {rel: "alpha.lock", want: "zordon's own"},
		"alpha log":        {rel: "alpha.log", want: "zordon's own"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := workspaceFilePath(inv, nil, c.rel)
			if err == nil {
				t.Fatalf("workspaceFilePath(%q) succeeded, want it refused", c.rel)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

// TestWorkspaceFilePath_mainRejectsWorkspacesTree pins the case unique to
// main: its workspace dir IS the project root, so every other workspace's
// directory sits underneath it — and none of them are main's to write into.
func TestWorkspaceFilePath_mainRejectsWorkspacesTree(t *testing.T) {
	inv := mainWorkspaceInv("/proj")

	if _, err := workspaceFilePath(inv, nil, "CLAUDE.md"); err != nil {
		t.Fatalf("main should accept a plain project file: %v", err)
	}
	for _, rel := range []string{
		"workspaces/feature/CLAUDE.md",
		"workspaces/main/src/api/x",
		"workspaces/other",
	} {
		_, err := workspaceFilePath(inv, nil, rel)
		if err == nil {
			t.Errorf("workspaceFilePath(%q) succeeded in main, want it refused", rel)
		}
	}
}

// TestWorkspaceFilePath_mainRejectsServiceSources is the hole the named-
// workspace tests could not see. In a named workspace every checkout lives
// under <StateDir>/src, so a guard keyed on StateDir covers them. In main
// there are no checkouts — services build IN PLACE from the developer's own
// tree — so that guard matches nothing and a declared path walks straight into
// a service's working tree.
func TestWorkspaceFilePath_mainRejectsServiceSources(t *testing.T) {
	inv := mainWorkspaceInv("/proj")
	protected := []string{
		filepath.FromSlash("/proj/src/app"),
		filepath.FromSlash("/proj/services/api"),
	}

	for hint, rel := range map[string]string{
		"inside a service source":       "src/app/LEAKED.md",
		"the service source dir itself": "src/app",
		"deep inside a service source":  "src/app/internal/x/y.go",
		"a second service":              "services/api/CLAUDE.md",
	} {
		t.Run(hint, func(t *testing.T) {
			_, err := workspaceFilePath(inv, protected, rel)
			if err == nil {
				t.Fatalf("workspaceFilePath(%q) succeeded, want it refused", rel)
			}
			if !strings.Contains(err.Error(), "source") {
				t.Errorf("error = %v, want it to say the path is a service's source", err)
			}
		})
	}

	// Neighbours that merely share a prefix are none of the guard's business.
	for hint, rel := range map[string]string{
		"sibling of a service dir":             "src/other/x",
		"prefix impostor":                      "src/appendix/x",
		"unrelated top level":                  "docs/README.md",
		"service rooted at the project itself": "CLAUDE.md",
	} {
		t.Run(hint, func(t *testing.T) {
			if _, err := workspaceFilePath(inv, protected, rel); err != nil {
				t.Errorf("workspaceFilePath(%q) = %v, want it accepted", rel, err)
			}
		})
	}
}

// TestWorkspaceFilePath_sourceTreeContainingTheWorkspace is the other side of
// the guard. A monorepo service declares src{path="../.."} — the repo root —
// and a named workspace lives at <root>/workspaces/<name>, INSIDE it. Treating
// that as "writing into a service's source" would refuse every workspace file
// there is; the checkouts the workspace actually owns are guarded separately.
func TestWorkspaceFilePath_sourceTreeContainingTheWorkspace(t *testing.T) {
	inv := namedWorkspaceInv("/proj", "feature")
	protected := []string{filepath.FromSlash("/proj")}

	for _, rel := range []string{"CLAUDE.md", ".claude/settings.json", ".devcontainer/devcontainer.json"} {
		if _, err := workspaceFilePath(inv, protected, rel); err != nil {
			t.Errorf("workspaceFilePath(%q) = %v, want it accepted", rel, err)
		}
	}
	// The workspace's own checkout stays refused, by the state-dir rule.
	if _, err := workspaceFilePath(inv, protected, "src/app/x"); err == nil {
		t.Error("a path into the workspace's own checkout was accepted")
	}
}

func TestApplyWorkspaceFiles_create(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(&alphasfile.WorkspaceFile{
		Name: "claude", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "# hello\n",
	})
	apply(t, spec, inv)

	if got := readBack(t, filepath.Join(inv.Dir, "CLAUDE.md")); got != "# hello\n" {
		t.Errorf("CLAUDE.md = %q", got)
	}
}

func TestApplyWorkspaceFiles_createsParentDirs(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(&alphasfile.WorkspaceFile{
		Name: "dc", Path: ".devcontainer/devcontainer.json", Op: alphasfile.OpCreate, Body: "{}\n",
	})
	apply(t, spec, inv)

	if got := readBack(t, filepath.Join(inv.Dir, ".devcontainer", "devcontainer.json")); got != "{}\n" {
		t.Errorf("devcontainer.json = %q", got)
	}
}

func TestApplyWorkspaceFiles_mergeKeepsSiblings(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)
	target := filepath.Join(inv.Dir, ".claude", "settings.json")
	mustWrite(t, target, `{"model":"opus"}`)

	spec := specWith(&alphasfile.WorkspaceFile{
		Name: "settings", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
		Format: zdoc.FormatJSON,
		Data:   map[string]any{"hooks": map[string]any{"PostToolUse": []any{"make fmt"}}},
	})
	apply(t, spec, inv)

	got := readBack(t, target)
	for _, want := range []string{`"model": "opus"`, `"hooks"`, `"make fmt"`} {
		if !strings.Contains(got, want) {
			t.Errorf("settings.json = %s, want it to contain %q", got, want)
		}
	}
}

func TestApplyWorkspaceFiles_regionAppends(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)
	target := filepath.Join(inv.Dir, ".gitignore")
	mustWrite(t, target, "node_modules/\n")

	spec := specWith(&alphasfile.WorkspaceFile{
		Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: "build/", Comment: "#",
	})
	apply(t, spec, inv)

	got := readBack(t, target)
	if !strings.HasPrefix(got, "node_modules/\n") {
		t.Errorf(".gitignore = %q, want the original first line kept", got)
	}
	if !strings.Contains(got, "build/") {
		t.Errorf(".gitignore = %q, want the region body", got)
	}
}

// TestApplyWorkspaceFiles_idempotent is the contract behind running apply as
// often as you like: a second pass must leave every byte alone.
func TestApplyWorkspaceFiles_idempotent(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)
	mustWrite(t, filepath.Join(inv.Dir, ".gitignore"), "node_modules/\n")

	spec := specWith(
		&alphasfile.WorkspaceFile{Name: "claude", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "# hi\n"},
		&alphasfile.WorkspaceFile{
			Name: "settings", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"hooks": map[string]any{"a": []any{"b"}}},
		},
		&alphasfile.WorkspaceFile{Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: "build/"},
	)

	apply(t, spec, inv)
	first := map[string]string{}
	for _, rel := range []string{"CLAUDE.md", ".claude/settings.json", ".gitignore"} {
		first[rel] = readBack(t, filepath.Join(inv.Dir, filepath.FromSlash(rel)))
	}

	var out strings.Builder
	if err := applyWorkspaceFiles(spec, inv, nil, zlog.New(io.Discard, false), &out); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for rel, want := range first {
		if got := readBack(t, filepath.Join(inv.Dir, filepath.FromSlash(rel))); got != want {
			t.Errorf("%s changed on the second apply:\nfirst:  %q\nsecond: %q", rel, want, got)
		}
	}
	if !strings.Contains(out.String(), "already up to date") {
		t.Errorf("second apply said %q, want it to report no change", out.String())
	}
}

// TestApplyWorkspaceFiles_preservesModeOfForeignFiles is the wiring half of
// zfs.AtomicWriteKeepingMode: that function can be correct and still unused.
// merge and region edit files somebody else created, so demoting a 0644 config
// to 0600 breaks whatever else on the machine reads it. create owns its files
// outright and keeps zordon's private mode.
func TestApplyWorkspaceFiles_preservesModeOfForeignFiles(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	settings := filepath.Join(inv.Dir, ".claude", "settings.json")
	ignore := filepath.Join(inv.Dir, ".gitignore")
	mustWrite(t, settings, `{"model":"opus"}`)
	mustWrite(t, ignore, "node_modules/\n")
	mustChmod(t, settings, 0o644)
	mustChmod(t, ignore, 0o664)

	apply(t, specWith(
		&alphasfile.WorkspaceFile{
			Name: "settings", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"A": "b"}},
		},
		&alphasfile.WorkspaceFile{Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: "build/"},
	), inv)

	for path, want := range map[string]os.FileMode{settings: 0o644, ignore: 0o664} {
		fi, err := zfs.Stat(path)
		if err != nil {
			t.Fatalf("Stat %s: %v", path, err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode = %v, want the mode the user's file already had (%v)", filepath.Base(path), got, want)
		}
	}
}

// TestApplyWorkspaceFiles_writesThroughASymlink: a link whose target is still
// inside the workspace is written THROUGH, not over.
//
// AtomicWrite renames over its target, so writing to the link itself would
// replace the link with a regular file and leave the real file holding stale
// content — the edit lands somewhere the user is not looking.
func TestApplyWorkspaceFiles_writesThroughASymlink(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	realFile := filepath.Join(inv.Dir, "shared", "settings.json")
	mustWrite(t, realFile, `{"model":"opus"}`)

	link := filepath.Join(inv.Dir, ".claude", "settings.json")
	mustDir(t, filepath.Dir(link))
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}

	apply(t, specWith(&alphasfile.WorkspaceFile{
		Name: "settings", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
		Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"A": "b"}},
	}), inv)

	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a regular file")
	}
	got := readBack(t, realFile)
	for _, want := range []string{`"model": "opus"`, `"A": "b"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the symlink target is missing %q — the write did not go through the link:\n%s", want, got)
		}
	}
}

// TestApplyWorkspaceFiles_symlinkOutOfTheWorkspaceIsRefused is the dotfiles
// case, and the common one: a link into ~/dotfiles points OUT of the workspace
// by definition.
//
// zordon will not write there, and the interesting part is that it says so.
// Previously the rename simply replaced the link with a regular file, the
// dotfiles copy kept the old content, and nothing reported anything.
func TestApplyWorkspaceFiles_symlinkOutOfTheWorkspaceIsRefused(t *testing.T) {
	root := t.TempDir()
	elsewhere := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	realFile := filepath.Join(elsewhere, "settings.json")
	mustWrite(t, realFile, `{"model":"opus"}`)

	link := filepath.Join(inv.Dir, ".claude", "settings.json")
	mustDir(t, filepath.Dir(link))
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}

	// Control: a plain file in the same workspace must still go through, so a
	// blanket refusal cannot masquerade as this rule working.
	apply(t, specWith(&alphasfile.WorkspaceFile{
		Name: "claude", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "ok\n",
	}), inv)

	var out strings.Builder
	err := applyWorkspaceFiles(specWith(&alphasfile.WorkspaceFile{
		Name: "settings", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
		Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"A": "b"}},
	}), inv, nil, discardLogger(), &out)

	if err == nil {
		t.Fatal("applyWorkspaceFiles succeeded, want the write outside the workspace refused")
	}
	if !strings.Contains(err.Error(), "resolves to") {
		t.Errorf("error = %v, want it to say where the path actually lands", err)
	}
	if fi, lerr := os.Lstat(link); lerr == nil && fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced even though the write was refused")
	}
	if got := readBack(t, realFile); got != `{"model":"opus"}` {
		t.Errorf("the file outside the workspace was modified: %q", got)
	}
}

// TestWorkspaceFilePath_symlinkEscapingTheWorkspace is the other half: writing
// through a link is only safe because the guard re-runs on where the link
// actually lands. A link out of the workspace must not become a way past every
// rule the guard enforces.
func TestWorkspaceFilePath_symlinkEscapingTheWorkspace(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	// Control: an ordinary path must still be accepted in this same setup.
	// Without it the test would pass just as well against a guard that refuses
	// everything, which is what a half-applied symlink fix looks like.
	if _, err := workspaceFilePath(inv, nil, "CLAUDE.md"); err != nil {
		t.Fatalf("control path was refused, so the assertions below prove nothing: %v", err)
	}

	if err := os.Symlink(outside, filepath.Join(inv.Dir, "escape")); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}
	if _, err := workspaceFilePath(inv, nil, "escape/x"); err == nil {
		t.Fatal("a path through a symlink leaving the workspace was accepted")
	}

	// A link into a service checkout is the same hazard aimed at the rule that
	// keeps generated files out of somebody's git tree.
	mustDir(t, filepath.Join(inv.Dir, "src", "app"))
	if err := os.Symlink(filepath.Join(inv.Dir, "src", "app"), filepath.Join(inv.Dir, "into-src")); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}
	if _, err := workspaceFilePath(inv, nil, "into-src/LEAKED.md"); err == nil {
		t.Fatal("a path through a symlink into the service checkout was accepted")
	}
}

// TestApplyWorkspaceFiles_rejectsDuplicateTargets: two blocks aimed at one
// file would let declaration order decide the result, and a merge racing a
// create on the same path is never what anybody meant. Distinct from the
// "declared twice" check in alphasfile, which catches a repeated block NAME —
// these blocks have different names and the same target.
func TestApplyWorkspaceFiles_rejectsDuplicateTargets(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(
		&alphasfile.WorkspaceFile{Name: "first", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "a\n"},
		&alphasfile.WorkspaceFile{Name: "second", Path: "./CLAUDE.md", Op: alphasfile.OpCreate, Body: "b\n"},
	)

	var out strings.Builder
	err := applyWorkspaceFiles(spec, inv, nil, discardLogger(), &out)
	if err == nil {
		t.Fatal("applyWorkspaceFiles succeeded, want the duplicate target refused")
	}
	for _, want := range []string{"first", "second", "CLAUDE.md"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
	if zfs.Exists(filepath.Join(inv.Dir, "CLAUDE.md")) {
		t.Error("a file was written despite the conflict")
	}
}

// TestApplyWorkspaceFiles_validatesBeforeWriting keeps a manifest with one bad
// path from leaving a half-written workspace behind.
func TestApplyWorkspaceFiles_validatesBeforeWriting(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(
		&alphasfile.WorkspaceFile{Name: "good", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "# hi\n"},
		&alphasfile.WorkspaceFile{Name: "bad", Path: "src/api/x", Op: alphasfile.OpCreate, Body: "nope\n"},
	)

	var out strings.Builder
	err := applyWorkspaceFiles(spec, inv, nil, zlog.New(io.Discard, false), &out)
	if err == nil {
		t.Fatal("applyWorkspaceFiles succeeded, want the bad path refused")
	}
	if !strings.Contains(err.Error(), `"bad"`) {
		t.Errorf("error = %v, want it to name the offending file", err)
	}
	if zfs.Exists(filepath.Join(inv.Dir, "CLAUDE.md")) {
		t.Error("the valid file was written even though another path was refused")
	}
}

func TestWorkspaceFilePath_rejectsReservedMetadataAndCaseVariants(t *testing.T) {
	t.Run("named workspace", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustDir(t, filepath.Join(inv.Dir, "src", "app"))
		if err := zfs.Symlink(filepath.Join(inv.Dir, "SRC", "app"), filepath.Join(inv.Dir, "alias")); err != nil {
			t.Fatal(err)
		}

		// Controls ensure the deny rules are selective.
		for _, okRel := range []string{"CLAUDE.md", ".gitignore"} {
			if _, err := workspaceFilePath(inv, nil, okRel); err != nil {
				t.Fatalf("control workspaceFilePath(%q) failed: %v", okRel, err)
			}
		}

		rejected := map[string]string{
			"upstream.json":            upstreamFileName,
			"UPSTREAM.JSON":            "UPSTREAM.JSON",
			"workspace-files.json":     workspaceFilesLedgerName,
			"WORKSPACE-FILES.JSON":     "WORKSPACE-FILES.JSON",
			"uppercase marker":         ".WORKSPACE",
			"uppercase src":            "SRC/app/LEAKED.md",
			"normalized uppercase src": "src/../SRC/x",
			"symlink into uppercase":   "alias/LEAKED.md",
			"workspace Alphasfile":     invocation.AlphasfileName,
			"workspace ALPHASFILE":     "ALPHASFILE",
			"workspace git hook":       ".git/hooks/pre-commit",
			"workspace uppercase git":  ".GIT/config",
		}
		for hint, rel := range rejected {
			t.Run(hint, func(t *testing.T) {
				if _, err := workspaceFilePath(inv, nil, rel); err == nil {
					t.Fatalf("workspaceFilePath(%q) succeeded, want refusal", rel)
				}
			})
		}
	})

	t.Run("main workspace", func(t *testing.T) {
		root := t.TempDir()
		inv := mainWorkspaceInv(root)
		mustDir(t, inv.StateDir)

		for _, okRel := range []string{"CLAUDE.md", ".gitignore"} {
			if _, err := workspaceFilePath(inv, nil, okRel); err != nil {
				t.Fatalf("control workspaceFilePath(%q) in main failed: %v", okRel, err)
			}
		}

		rejected := map[string]string{
			"Alphasfile":    invocation.AlphasfileName,
			"ALPHASFILE":    "ALPHASFILE",
			"zordon.lock":   alphasfile.LockFileName,
			"ZORDON.LOCK":   "ZORDON.LOCK",
			"git hook":      ".git/hooks/pre-commit",
			"uppercase git": ".GIT/config",
		}
		for hint, rel := range rejected {
			t.Run(hint, func(t *testing.T) {
				if _, err := workspaceFilePath(inv, nil, rel); err == nil {
					t.Fatalf("workspaceFilePath(%q) in main succeeded, want refusal", rel)
				}
			})
		}
	})

	t.Run("child paths under reserved files rejected", func(t *testing.T) {
		root := t.TempDir()
		named := namedWorkspaceInv(root, "feature")
		mustDir(t, named.Dir)
		for _, rel := range []string{
			"alpha.lock/pwn.txt",
			"alpha.log/pwn.txt",
			"zordon.lock/pwn.txt",
			"upstream.json/pwn.txt",
			".workspace/pwn.txt",
			".WORKSPACE/pwn.txt",
			"Alphasfile/pwn.txt",
			"ALPHASFILE/nested/pwn.txt",
			"Alphasfile.ws",
			"Alphasfile.bak",
			"ALPHASFILE.WS",
			"Alphasfile.ws/nested",
			"zordon.work",
			"ZORDON.WORK",
			"zordon.work/nested",
			"zordon.mod",
			"ZORDON.MOD",
			"zordon.mod/nested",
		} {
			if _, err := workspaceFilePath(named, nil, rel); err == nil {
				t.Errorf("workspaceFilePath(%q) in named workspace succeeded, want refusal", rel)
			}
		}
		for _, rel := range []string{"alpha.lock.tmp", "Alphasfile_notes", ".workspace_notes"} {
			if _, err := workspaceFilePath(named, nil, rel); err != nil {
				t.Errorf("workspaceFilePath(%q) in named workspace = %v, want accepted", rel, err)
			}
		}
		// Symlink targeting Alphasfile.ws in a named workspace must be denied.
		if err := zfs.Symlink(filepath.Join(named.Dir, "Alphasfile.ws"), filepath.Join(named.Dir, "ws-link.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := workspaceFilePath(named, nil, "ws-link.md"); err == nil {
			t.Error("workspaceFilePath(symlink -> Alphasfile.ws) in named workspace succeeded, want refusal")
		}

		mainInv := mainWorkspaceInv(root)
		for _, rel := range []string{
			"Alphasfile/pwn.txt",
			"zordon.lock/pwn.txt",
			"Alphasfile.ws",
			"Alphasfile.bak",
			"ALPHASFILE.WS",
			"Alphasfile.ws/nested",
			"zordon.work",
			"zordon.work/nested",
			"zordon.mod",
			"zordon.mod/nested",
		} {
			if _, err := workspaceFilePath(mainInv, nil, rel); err == nil {
				t.Errorf("workspaceFilePath(%q) in main succeeded, want refusal", rel)
			}
		}
		if err := zfs.Symlink(filepath.Join(root, "Alphasfile.ws"), filepath.Join(root, "main-ws-link.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := workspaceFilePath(mainInv, nil, "main-ws-link.md"); err == nil {
			t.Error("workspaceFilePath(symlink -> Alphasfile.ws) in main succeeded, want refusal")
		}
	})
}

func TestPlanWorkspaceChanges_lastWinsAndRestoreOnRemoval(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	specBoth := specWith(
		&alphasfile.WorkspaceFile{Owner: "./modA", Name: "rev", Path: ".claude/agents/reviewer.md", Op: alphasfile.OpCreate, Body: "from A\n"},
		&alphasfile.WorkspaceFile{Owner: "./modB", Name: "rev", Path: ".claude/agents/reviewer.md", Op: alphasfile.OpCreate, Body: "from B\n"},
		&alphasfile.WorkspaceFile{Owner: "./modB", Name: "onlyB", Path: ".claude/agents/only_b.md", Op: alphasfile.OpCreate, Body: "only B\n"},
	)

	plan, err := PlanWorkspaceChanges(specBoth, inv, nil)
	if err != nil {
		t.Fatalf("PlanWorkspaceChanges: %v", err)
	}
	if len(plan.Shadowed) != 1 {
		t.Fatalf("Shadowed = %+v, want 1 entry", plan.Shadowed)
	}
	if plan.Shadowed[0].ShadowedOwner != "./modA" || plan.Shadowed[0].WinnerOwner != "./modB" {
		t.Errorf("Shadowed[0] = %+v, want ./modA shadowed by ./modB", plan.Shadowed[0])
	}

	var out strings.Builder
	if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
		t.Fatalf("ExecuteWorkspacePlan: %v", err)
	}
	if !strings.Contains(out.String(), "shadowed .claude/agents/reviewer.md") {
		t.Errorf("output = %q, want shadowed notice", out.String())
	}
	if got := readBack(t, filepath.Join(inv.Dir, ".claude/agents/reviewer.md")); got != "from B\n" {
		t.Errorf("reviewer.md = %q, want from B", got)
	}

	// Drop ./modB: only_b.md is deleted and reviewer.md is restored to ./modA.
	specAOnly := specWith(
		&alphasfile.WorkspaceFile{Owner: "./modA", Name: "rev", Path: ".claude/agents/reviewer.md", Op: alphasfile.OpCreate, Body: "from A\n"},
	)
	apply(t, specAOnly, inv)

	if zfs.Exists(filepath.Join(inv.Dir, ".claude/agents/only_b.md")) {
		t.Error("only_b.md was not deleted after ./modB was removed")
	}
	if got := readBack(t, filepath.Join(inv.Dir, ".claude/agents/reviewer.md")); got != "from A\n" {
		t.Errorf("reviewer.md = %q, want restored from A", got)
	}
}

func TestPlanWorkspaceChanges_conflicts(t *testing.T) {
	cases := map[string]struct {
		files []*alphasfile.WorkspaceFile
		want  string
	}{
		"create vs merge": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: ".claude/settings.json", Op: alphasfile.OpCreate, Body: "{}\n"},
				{Owner: "./b", Name: "f2", Path: ".claude/settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"x": 1}},
			},
			want: "cannot share a target",
		},
		"create vs region": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "hi\n"},
				{Owner: "./b", Name: "f2", Path: "CLAUDE.md", Op: alphasfile.OpRegion, Body: "sec\n"},
			},
			want: "cannot share a target",
		},
		"merge vs region": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: "config.yaml", Op: alphasfile.OpMerge, Format: zdoc.FormatYAML, Data: map[string]any{"a": 1}},
				{Owner: "./b", Name: "f2", Path: "config.yaml", Op: alphasfile.OpRegion, Body: "note\n"},
			},
			want: "cannot share a target",
		},
		"file vs descendant path": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: "agents", Op: alphasfile.OpCreate, Body: "file\n"},
				{Owner: "./b", Name: "f2", Path: "agents/reviewer.md", Op: alphasfile.OpCreate, Body: "child\n"},
			},
			want: "ancestor of",
		},
		"file vs descendant path with dot sibling sorting between them": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: "a", Op: alphasfile.OpCreate, Body: "file\n"},
				{Owner: "./b", Name: "f2", Path: "a.txt", Op: alphasfile.OpCreate, Body: "sibling\n"},
				{Owner: "./c", Name: "f3", Path: "a/b", Op: alphasfile.OpCreate, Body: "child\n"},
			},
			want: "ancestor of",
		},
		"merge format mismatch": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: "cfg", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"a": 1}},
				{Owner: "./b", Name: "f2", Path: "cfg", Op: alphasfile.OpMerge, Format: zdoc.FormatYAML, Data: map[string]any{"b": 2}},
			},
			want: "format conflict",
		},
		"merge overlapping key": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "./a", Name: "f1", Path: ".claude/settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"hooks": map[string]any{"PostToolUse": []any{"a"}}}},
				{Owner: "./b", Name: "f2", Path: ".claude/settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"hooks": map[string]any{"PostToolUse": []any{"b"}}}},
			},
			want: "hooks.PostToolUse",
		},
		"entrypoint region import prefix spoofing": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "", Name: "import:./a:sec", Path: "CLAUDE.md", Op: alphasfile.OpRegion, Body: "spoof\n"},
			},
			want: `may not start with "import:"`,
		},
		"case-variant same-owner create collision": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "", Name: "upper", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "a\n"},
				{Owner: "", Name: "lower", Path: "claude.md", Op: alphasfile.OpCreate, Body: "b\n"},
			},
			want: "both target",
		},
		"case-variant cross-owner create collision": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "modA", Name: "upper", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "a\n"},
				{Owner: "modB", Name: "lower", Path: "claude.md", Op: alphasfile.OpCreate, Body: "b\n"},
			},
			want: "case conflict",
		},
		"case-variant merge collision": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "modA", Name: "m1", Path: "a.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"x": 1}},
				{Owner: "modB", Name: "m2", Path: "A.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"y": 2}},
			},
			want: "case conflict",
		},
		"case-variant region collision": {
			files: []*alphasfile.WorkspaceFile{
				{Owner: "modA", Name: "r1", Path: "CLAUDE.md", Op: alphasfile.OpRegion, Body: "a\n"},
				{Owner: "modB", Name: "r2", Path: "claude.md", Op: alphasfile.OpRegion, Body: "b\n"},
			},
			want: "case conflict",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := t.TempDir()
			inv := namedWorkspaceInv(root, "feature")
			mustDir(t, inv.Dir)

			_, err := PlanWorkspaceChanges(specWith(c.files...), inv, nil)
			if err == nil {
				t.Fatalf("PlanWorkspaceChanges succeeded, want error containing %q", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want substring %q", err, c.want)
			}
		})
	}
}

func TestApplyWorkspaceFiles_disjointMergeAndCleanup(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	settingsPath := filepath.Join(inv.Dir, ".claude/settings.json")
	mustWrite(t, settingsPath, `{"model":"opus"}`)

	specBoth := specWith(
		&alphasfile.WorkspaceFile{
			Owner: "./a", Name: "s1", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"A": "1"}},
		},
		&alphasfile.WorkspaceFile{
			Owner: "./b", Name: "s2", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"B": "2"}, "extra": map[string]any{"keep": "orig"}},
		},
	)
	apply(t, specBoth, inv)

	// User modifies extra.keep while leaving env.B untouched.
	mustWrite(t, settingsPath, `{"env":{"A":"1","B":"2"},"extra":{"keep":"user-edited"},"model":"opus"}`)

	// Remove ./b: env.B must disappear, extra.keep must be preserved with warning.
	specAOnly := specWith(
		&alphasfile.WorkspaceFile{
			Owner: "./a", Name: "s1", Path: ".claude/settings.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"env": map[string]any{"A": "1"}},
		},
	)
	var out strings.Builder
	if err := applyWorkspaceFiles(specAOnly, inv, nil, discardLogger(), &out); err != nil {
		t.Fatalf("apply after removing ./b: %v", err)
	}
	if !strings.Contains(out.String(), "extra.keep") {
		t.Errorf("output = %q, want kept modified key extra.keep", out.String())
	}
	got := readBack(t, settingsPath)
	for _, want := range []string{`"model": "opus"`, `"A": "1"`, `"keep": "user-edited"`} {
		if !strings.Contains(got, want) {
			t.Errorf("settings.json missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"B"`) {
		t.Errorf("settings.json still contains removed key B:\n%s", got)
	}
}

func TestApplyWorkspaceFiles_createdFileDeletedWhenEmptied(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(
		&alphasfile.WorkspaceFile{
			Owner: "./a", Name: "rules", Path: "sub/dir/RULES.md", Op: alphasfile.OpRegion, Body: "rule 1\n",
		},
		&alphasfile.WorkspaceFile{
			Owner: "./a", Name: "cfg", Path: "nested/cfg.json", Op: alphasfile.OpMerge,
			Format: zdoc.FormatJSON, Data: map[string]any{"k": "v"},
		},
	)
	apply(t, spec, inv)
	// Re-apply once to ensure CreatedFile persists across idempotent applies.
	apply(t, spec, inv)

	// Remove all imports (empty spec): both zordon-created files and empty parents must be deleted,
	// and workspace-files.json itself must be cleaned up.
	apply(t, &alphasfile.WorkspaceSpec{}, inv)

	for _, rel := range []string{"sub/dir/RULES.md", "sub", "nested/cfg.json", "nested", workspaceFilesLedgerName} {
		if zfs.Exists(filepath.Join(inv.Dir, filepath.FromSlash(rel))) {
			t.Errorf("%s still exists after empty-spec cleanup", rel)
		}
	}
}

func TestApplyWorkspaceFiles_dryRunAndDiff(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(
		&alphasfile.WorkspaceFile{Owner: "./a", Name: "r", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "from A\n"},
		&alphasfile.WorkspaceFile{Owner: "./b", Name: "r", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "from B\n"},
	)
	plan, err := PlanWorkspaceChanges(spec, inv, nil)
	if err != nil {
		t.Fatalf("PlanWorkspaceChanges: %v", err)
	}
	var out strings.Builder
	renderWorkspacePlan(plan, &out, true)

	got := out.String()
	for _, want := range []string{
		"shadowed CLAUDE.md",
		"[dry-run] create CLAUDE.md",
		"--- /dev/null",
		"+++ b/CLAUDE.md",
		"+from B",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, got)
		}
	}
	if zfs.Exists(filepath.Join(inv.Dir, "CLAUDE.md")) {
		t.Error("dry-run wrote CLAUDE.md")
	}
	if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
		t.Error("dry-run wrote workspace-files.json")
	}
}

func TestApplyWorkspaceFiles_backwardsCompatiblePreLedgerUpgrade(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	// Pre-upgrade workspace: no workspace-files.json, existing user file, and
	// existing unnamespaced entrypoint region in .gitignore.
	mustWrite(t, filepath.Join(inv.Dir, "PRE_EXISTING.md"), "user file\n")
	mustWrite(t, filepath.Join(inv.Dir, ".gitignore"), "node_modules/\n# >>> zordon: ignore\n.devcontainer/\n# <<< zordon: ignore\n")

	specWithImport := specWith(
		&alphasfile.WorkspaceFile{Owner: "./modA", Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: "dist/\n"},
		&alphasfile.WorkspaceFile{Owner: "", Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: ".devcontainer/\n"},
	)
	apply(t, specWithImport, inv)

	// Drop ./modA: entrypoint region and PRE_EXISTING.md remain untouched.
	specEntryOnly := specWith(
		&alphasfile.WorkspaceFile{Owner: "", Name: "ignore", Path: ".gitignore", Op: alphasfile.OpRegion, Body: ".devcontainer/\n"},
	)
	apply(t, specEntryOnly, inv)

	if got := readBack(t, filepath.Join(inv.Dir, "PRE_EXISTING.md")); got != "user file\n" {
		t.Errorf("PRE_EXISTING.md = %q, want untouched", got)
	}
	wantIgnore := "node_modules/\n# >>> zordon: ignore\n.devcontainer/\n# <<< zordon: ignore\n"
	if got := readBack(t, filepath.Join(inv.Dir, ".gitignore")); got != wantIgnore {
		t.Errorf(".gitignore = %q, want %q", got, wantIgnore)
	}
}

func TestApplyWorkspaceFiles_regionCommentPrefixChangeRemovesOldSpan(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)
	target := filepath.Join(inv.Dir, "NOTES.txt")
	mustWrite(t, target, "user line\n")

	apply(t, specWith(&alphasfile.WorkspaceFile{
		Owner: "./modA", Name: "rules", Path: "NOTES.txt", Op: alphasfile.OpRegion, Body: "v1\n", Comment: "#",
	}), inv)
	apply(t, specWith(&alphasfile.WorkspaceFile{
		Owner: "./modA", Name: "rules", Path: "NOTES.txt", Op: alphasfile.OpRegion, Body: "v2\n", Comment: "//",
	}), inv)

	got := readBack(t, target)
	if strings.Contains(got, "# >>> zordon:") || strings.Contains(got, "v1") {
		t.Errorf("old #-commented region was left orphaned:\n%s", got)
	}
	for _, want := range []string{"user line\n", "// >>> zordon: import:./modA:rules", "v2", "// <<< zordon: import:./modA:rules"} {
		if !strings.Contains(got, want) {
			t.Errorf("NOTES.txt missing %q:\n%s", want, got)
		}
	}
}

func TestRunWorkspaceApply_workFileOverride(t *testing.T) {
	tmp := t.TempDir()
	workMod := filepath.Join(tmp, "local-mod")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(workMod, "zordon.mod"), `module = "github.com/acme/shared"`)
	mustWrite(t, filepath.Join(workMod, "agentic", "rule.md"), "Keep ${VAR} literal\n")
	mustWrite(t, filepath.Join(workMod, "agentic", "Alphasfile"), `
workspace "agentic" {
  file "rule" {
    path = "CLAUDE.md"
    region { body = fs::read("rule.md") }
  }
}
`)
	mustWrite(t, filepath.Join(tmp, "zordon.work"), `search "./local-mod" {}`+"\n")
	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "github.com/acme/shared" {
  ref = "main"
}

workspace {
  import "github.com/acme/shared/agentic" {}
}
`)

	ws := invocation.NewProject(proj).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}

	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	var dryOut strings.Builder
	if err := runWorkspaceApply(discardLogger(), &dryOut, ws.Name(), true, true, false, false, home, kc); err != nil {
		t.Fatalf("runWorkspaceApply --dry-run: %v", err)
	}
	if !strings.Contains(dryOut.String(), "[dry-run] region CLAUDE.md") {
		t.Errorf("dry-run output = %q, want planned region", dryOut.String())
	}
	if zfs.Exists(filepath.Join(ws.Dir(), "CLAUDE.md")) {
		t.Fatal("CLAUDE.md was written during --dry-run")
	}

	var applyOut strings.Builder
	if err := runWorkspaceApply(discardLogger(), &applyOut, ws.Name(), false, false, false, false, home, kc); err != nil {
		t.Fatalf("runWorkspaceApply: %v", err)
	}
	got := readBack(t, filepath.Join(ws.Dir(), "CLAUDE.md"))
	for _, want := range []string{"# >>> zordon: import:github.com/acme/shared/agentic:rule", "Keep ${VAR} literal"} {
		if !strings.Contains(got, want) {
			t.Errorf("CLAUDE.md = %q, want %q", got, want)
		}
	}
}

func TestPlanWorkspaceChanges_blockedStaleLedgerEntryRecoversCleanly(t *testing.T) {
	root := t.TempDir()
	inv := mainWorkspaceInv(root)
	mustDir(t, inv.StateDir)

	// Previously managed file under custom/file.md before a service claimed custom/.
	managed := filepath.Join(inv.Dir, "custom", "file.md")
	mustWrite(t, managed, "managed content\n")
	if err := writeWorkspaceFilesLedger(inv.StateDir, &workspaceFilesLedger{
		Version: workspaceFilesLedgerVersion,
		Creates: []ledgerCreateEntry{{Owner: "modA", Path: "custom/file.md", SHA256: sha256Hex([]byte("managed content\n"))}},
	}); err != nil {
		t.Fatalf("writeWorkspaceFilesLedger: %v", err)
	}

	// Now a service protects <root>/custom, and modA is removed.
	protected := []string{filepath.Join(inv.Dir, "custom")}
	var out strings.Builder
	if err := applyWorkspaceFiles(&alphasfile.WorkspaceSpec{}, inv, protected, discardLogger(), &out); err != nil {
		t.Fatalf("applyWorkspaceFiles failed on newly protected stale entry: %v", err)
	}
	if !strings.Contains(out.String(), "kept modified custom/file.md") {
		t.Errorf("output = %q, want kept modified warning", out.String())
	}
	if !zfs.Exists(managed) {
		t.Error("newly protected file was deleted")
	}
	// Ledger entry was dropped so the next apply is a clean no-op.
	if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
		t.Error("stale ledger was not cleaned up after dropping blocked entry")
	}
}

func TestPlanWorkspaceChanges_onDiskFileAndDirConflicts(t *testing.T) {
	t.Run("existing regular file blocks descendant creation", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.Dir, "agents"), "i am a regular file\n")

		_, err := PlanWorkspaceChanges(specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "rev", Path: "agents/reviewer.md", Op: alphasfile.OpCreate, Body: "hi\n"},
		), inv, nil)
		if err == nil {
			t.Fatal("PlanWorkspaceChanges succeeded when ancestor is a regular file, want error")
		}
	})

	t.Run("existing directory blocks file creation", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, filepath.Join(inv.Dir, "CLAUDE.md"))

		_, err := PlanWorkspaceChanges(specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "hi\n"},
		), inv, nil)
		if err == nil || !strings.Contains(err.Error(), "already exists as a directory") {
			t.Fatalf("PlanWorkspaceChanges error = %v, want directory conflict error", err)
		}
	})
}

func TestReadWorkspaceFilesLedger_rejectsFutureVersion(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, workspaceFilesLedgerName), `{"version":99}`)

	_, err := readWorkspaceFilesLedger(dir)
	if err == nil || !strings.Contains(err.Error(), "unsupported ledger version 99") {
		t.Fatalf("readWorkspaceFilesLedger error = %v, want unsupported version error", err)
	}
}

func TestFormatUnifiedDiff_trailingNewlineAndSizeBound(t *testing.T) {
	t.Run("eof newline added produces visible diff", func(t *testing.T) {
		d := formatUnifiedDiff("a.txt", true, []byte("hello"), false, []byte("hello\n"))
		if !strings.Contains(d, `\ No newline at end of file`) {
			t.Fatalf("diff = %q, want no-newline marker", d)
		}
	})

	t.Run("eof newline removed produces visible diff", func(t *testing.T) {
		d := formatUnifiedDiff("a.txt", true, []byte("hello\n"), false, []byte("hello"))
		if !strings.Contains(d, `\ No newline at end of file`) {
			t.Fatalf("diff = %q, want no-newline marker", d)
		}
	})

	t.Run("huge diff hits cell budget cleanly", func(t *testing.T) {
		var oldB, newB strings.Builder
		for i := range 2500 {
			oldB.WriteString("old-")
			oldB.WriteByte(byte('a' + i%26))
			oldB.WriteByte('\n')
			newB.WriteString("new-")
			newB.WriteByte(byte('a' + (i+1)%26))
			newB.WriteByte('\n')
		}
		d := formatUnifiedDiff("big.txt", true, []byte(oldB.String()), false, []byte(newB.String()))
		if !strings.Contains(d, "file too large to diff") {
			t.Fatalf("diff = %q, want size-bound fallback message", d)
		}
	})
}

func TestApplyWorkspaceWithOptions_lockSerializationAndAlphaCoexistence(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  file "doc" {
    path = "DOC.md"
    create { body = "hello\n" }
  }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	inv, err := ws.Invocation()
	if err != nil {
		t.Fatalf("Invocation: %v", err)
	}
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	wsKC := kc.ForWorkspace(inv.StateDir)

	// Holding alpha.lock MUST NOT block workspace apply.
	unlockAlpha, err := wsKC.LockAlpha(t.Context())
	if err != nil {
		t.Fatalf("LockAlpha: %v", err)
	}
	t.Chdir(root)
	if _, _, err := applyWorkspaceWithOptions(discardLogger(), io.Discard, ws, false, false, false, false, home, kc); err != nil {
		unlockAlpha()
		t.Fatalf("applyWorkspaceWithOptions blocked by alpha.lock: %v", err)
	}
	unlockAlpha()

	// Holding zordon.lock MUST block concurrent workspace apply with ErrLocked.
	unlockZordon, err := wsKC.TryLockZordon()
	if err != nil {
		t.Fatalf("TryLockZordon: %v", err)
	}
	defer unlockZordon()

	_, _, err = applyWorkspaceWithOptions(discardLogger(), io.Discard, ws, false, false, false, false, home, kc)
	if !errors.Is(err, zlock.ErrLocked) {
		t.Fatalf("applyWorkspaceWithOptions while zordon.lock held = %v, want ErrLocked", err)
	}
}

func TestLoadTreeWith_ignoresBrokenWorkspaceImport(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./does_not_exist" {}
}

service "go" "app" {
  package = "example.com/app@v1"
  runtime { cmd = ["./app"] }
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	home := t.TempDir()
	kc := zlock.NewGlobalKeychain(home)
	t.Chdir(root)

	// Stack lifecycle loading (used by start/status/stop) must succeed even
	// when a workspace import is missing or broken.
	if _, err := NewFederationState(home, kc); err != nil {
		t.Fatalf("NewFederationState failed on broken workspace import: %v", err)
	}

	// workspace apply and plan must still fail naming the missing fragment.
	if err := runWorkspaceApply(discardLogger(), io.Discard, ws.Name(), false, false, false, false, home, kc); err == nil || !strings.Contains(err.Error(), "does_not_exist") {
		t.Fatalf("runWorkspaceApply = %v, want missing fragment error", err)
	}
	var planBuf strings.Builder
	if err := runPlan(t.Context(), &planBuf, home, kc, nil, alphasfile.TestConfig{}); err == nil || !strings.Contains(err.Error(), "does_not_exist") {
		t.Fatalf("runPlan = %v, want missing fragment error", err)
	}
}

func TestRenderWorkspaceBlock_marksShadowedCreate(t *testing.T) {
	spec := specWith(
		&alphasfile.WorkspaceFile{Owner: "agentic_core", Name: "rev", Path: ".claude/agents/reviewer.md", Op: alphasfile.OpCreate, Body: "a\n"},
		&alphasfile.WorkspaceFile{Owner: "team_security", Name: "rev", Path: ".claude/agents/reviewer.md", Op: alphasfile.OpCreate, Body: "b\n"},
	)
	got := string(renderWorkspaceBlock(spec, nil))
	if !strings.Contains(got, `shadowed_by = "team_security"`) {
		t.Errorf("renderWorkspaceBlock missing shadowed_by annotation:\n%s", got)
	}
}

func TestApplyWorkspaceFiles_preExistingFileNotDeletedOnImportRemoval(t *testing.T) {
	t.Run("default refuses overwriting pre-existing file with different content", func(t *testing.T) {
		root := t.TempDir()
		inv := mainWorkspaceInv(root)
		mustDir(t, inv.StateDir)

		mk := filepath.Join(inv.Dir, "Makefile")
		mustWrite(t, mk, "all:\n\techo user\n")

		spec := specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "mk", Path: "Makefile", Op: alphasfile.OpCreate, Body: "all:\n\techo module\n",
		})
		_, err := PlanWorkspaceChanges(spec, inv, nil)
		if err == nil {
			t.Fatal("PlanWorkspaceChanges succeeded on pre-existing unmanaged Makefile, want refusal")
		}
		for _, want := range []string{"Makefile", "modA", "--force"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want substring %q", err, want)
			}
		}
		if got := readBack(t, mk); got != "all:\n\techo user\n" {
			t.Errorf("Makefile was modified despite refusal: %q", got)
		}
	})

	t.Run("identical pre-existing file adopts without force and is kept on removal", func(t *testing.T) {
		root := t.TempDir()
		inv := mainWorkspaceInv(root)
		mustDir(t, inv.StateDir)

		doc := filepath.Join(inv.Dir, "IDENTICAL.md")
		mustWrite(t, doc, "same content\n")

		spec := specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "IDENTICAL.md", Op: alphasfile.OpCreate, Body: "same content\n",
		})
		apply(t, spec, inv)

		var rmOut strings.Builder
		if err := applyWorkspaceFiles(&alphasfile.WorkspaceSpec{}, inv, nil, discardLogger(), &rmOut); err != nil {
			t.Fatalf("apply after removing import: %v", err)
		}
		if !strings.Contains(rmOut.String(), "kept IDENTICAL.md (existed before import; not deleted)") {
			t.Errorf("removal output = %q, want honest pre-existing keep message", rmOut.String())
		}
		if strings.Contains(rmOut.String(), "kept modified") {
			t.Errorf("removal output used misleading 'kept modified': %q", rmOut.String())
		}
		if !zfs.Exists(doc) {
			t.Fatal("pre-existing identical file was deleted when import was removed")
		}
	})

	t.Run("force overwrites pre-existing file and keeps it on import removal", func(t *testing.T) {
		root := t.TempDir()
		inv := mainWorkspaceInv(root)
		mustDir(t, inv.StateDir)

		mk := filepath.Join(inv.Dir, "Makefile")
		mustWrite(t, mk, "all:\n\techo user\n")

		spec := specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "mk", Path: "Makefile", Op: alphasfile.OpCreate, Body: "all:\n\techo module\n",
		})
		plan, err := PlanWorkspaceChangesWith(spec, inv, nil, PlanOptions{Force: true})
		if err != nil {
			t.Fatalf("PlanWorkspaceChangesWith(Force): %v", err)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan: %v", err)
		}
		if !strings.Contains(out.String(), "overwriting pre-existing unmanaged file (--force)") {
			t.Errorf("output = %q, want force overwrite note", out.String())
		}
		if got := readBack(t, mk); got != "all:\n\techo module\n" {
			t.Errorf("Makefile = %q, want module body", got)
		}

		// Idempotent re-apply preserves PreExisted=true without requiring --force.
		apply(t, spec, inv)

		// Removing the import keeps Makefile with an honest message (NOT "kept modified").
		var rmOut strings.Builder
		if err := applyWorkspaceFiles(&alphasfile.WorkspaceSpec{}, inv, nil, discardLogger(), &rmOut); err != nil {
			t.Fatalf("apply after removing import: %v", err)
		}
		if !strings.Contains(rmOut.String(), "kept Makefile (existed before import; not deleted)") {
			t.Errorf("removal output = %q, want honest kept message", rmOut.String())
		}
		if strings.Contains(rmOut.String(), "kept modified") {
			t.Errorf("removal output used misleading 'kept modified': %q", rmOut.String())
		}
		if !zfs.Exists(mk) {
			t.Fatal("pre-existing Makefile was deleted when import was removed")
		}
	})
}

func TestApplyWorkspaceFiles_prunesOnlyOwnedEmptyParents(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	userEmpty := filepath.Join(inv.Dir, "docs", "empty_user_dir")
	mustDir(t, userEmpty)

	spec := specWith(&alphasfile.WorkspaceFile{
		Owner: "modA", Name: "doc", Path: "docs/empty_user_dir/sub/x.md", Op: alphasfile.OpCreate, Body: "hi\n",
	})
	apply(t, spec, inv)
	apply(t, &alphasfile.WorkspaceSpec{}, inv)

	if zfs.Exists(filepath.Join(userEmpty, "sub", "x.md")) {
		t.Error("imported file x.md was not deleted")
	}
	if zfs.Exists(filepath.Join(userEmpty, "sub")) {
		t.Error("zordon-created dir sub was not pruned")
	}
	if !zfs.Exists(userEmpty) {
		t.Error("pre-existing user directory docs/empty_user_dir was wrongly pruned")
	}
}

func TestApplyWorkspaceFiles_opTypeSwitch(t *testing.T) {
	t.Run("region to merge strips prior region first", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		cfg := filepath.Join(inv.Dir, "config.yaml")
		mustWrite(t, cfg, "keep: true\n")

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "config.yaml", Op: alphasfile.OpRegion, Body: "old: 1\n", Comment: "#",
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "config.yaml", Op: alphasfile.OpMerge,
			Format: zdoc.FormatYAML, Data: map[string]any{"added": "yes"},
		}), inv)

		got := readBack(t, cfg)
		if strings.Contains(got, "old:") || strings.Contains(got, "zordon:") {
			t.Errorf("prior region leaked into YAML after switch to merge:\n%s", got)
		}
		if !strings.Contains(got, "keep: true") || !strings.Contains(got, `added: "yes"`) {
			t.Errorf("config.yaml missing expected keys:\n%s", got)
		}
	})

	t.Run("merge to region removes prior merge keys first", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		cfg := filepath.Join(inv.Dir, "config.yaml")
		mustWrite(t, cfg, "keep: true\n")

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "config.yaml", Op: alphasfile.OpMerge,
			Format: zdoc.FormatYAML, Data: map[string]any{"tempKey": "gone"},
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "config.yaml", Op: alphasfile.OpRegion, Body: "# note\n", Comment: "#",
		}), inv)

		got := readBack(t, cfg)
		if strings.Contains(got, "tempKey") {
			t.Errorf("prior merge key was not cleaned up when switching to region:\n%s", got)
		}
		if !strings.Contains(got, "keep: true") || !strings.Contains(got, "# >>> zordon: import:modA:cfg") {
			t.Errorf("config.yaml missing expected content:\n%s", got)
		}
	})
}

func TestFormatUnifiedDiff_trailingNewlineWithOtherLineChanges(t *testing.T) {
	d := formatUnifiedDiff("a.txt", true, []byte("line1\nlast"), false, []byte("line1-mod\nlast\n"))
	for _, want := range []string{"-line1", "+line1-mod", "-last", `\ No newline at end of file`, "+last"} {
		if !strings.Contains(d, want) {
			t.Errorf("diff missing %q:\n%s", want, d)
		}
	}
}

func TestReadWorkspaceFilesLedger_corruptJSONIncludesResetHint(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, workspaceFilesLedgerName), `{not valid json`)

	_, err := readWorkspaceFilesLedger(dir)
	if err == nil || !strings.Contains(err.Error(), "to reset workspace file tracking") {
		t.Fatalf("readWorkspaceFilesLedger error = %v, want reset hint", err)
	}
}

func TestApplyWorkspaceWithOptions_dryRunDoesNotWriteZordonLock(t *testing.T) {
	tmp := t.TempDir()
	upstream := filepath.Join(tmp, "upstream")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(upstream, "agentic", "Alphasfile"), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "from remote\n" }
  }
}
`)
	gitRun(t, upstream, "init", "-q", "-b", "main")
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	const repo = "github.com/acme/dryrun-lock-test"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo+".git")

	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "`+repo+`" {
  ref = "main"
}

workspace {
  import "`+repo+`/agentic" {}
}
`)
	ws := invocation.NewProject(proj).Workspace(mustWorkspaceName(t, "feature"))
	if err := ws.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	var out strings.Builder
	if _, _, err := applyWorkspaceWithOptions(discardLogger(), &out, ws, true, true, false, false, home, kc); err != nil {
		t.Fatalf("dry-run applyWorkspaceWithOptions: %v", err)
	}
	if !strings.Contains(out.String(), "[dry-run] create DOC.md") {
		t.Errorf("dry-run output = %q, want planned create DOC.md", out.String())
	}
	if zfs.Exists(filepath.Join(proj, alphasfile.LockFileName)) {
		t.Fatal("--dry-run created zordon.lock")
	}
	if zfs.Exists(filepath.Join(ws.Dir(), "DOC.md")) {
		t.Fatal("--dry-run wrote DOC.md")
	}
}

func TestRunPlan_workspaceImportsReadOnlyLock(t *testing.T) {
	tmp := t.TempDir()
	upstream := filepath.Join(tmp, "upstream")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(upstream, "base", "Alphasfile"), `
workspace "base" {
  file "rev" {
    path = ".claude/agents/reviewer.md"
    create { body = "base reviewer\n" }
  }
}
`)
	mustWrite(t, filepath.Join(upstream, "override", "Alphasfile"), `
workspace "override" {
  file "rev" {
    path = ".claude/agents/reviewer.md"
    create { body = "override reviewer\n" }
  }
}
`)
	gitRun(t, upstream, "init", "-q", "-b", "main")
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "init")

	const repo = "github.com/acme/plan-ro-lock"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo+".git")

	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "`+repo+`" {
  ref = "main"
}

workspace {
  import "`+repo+`/base" {}
  import "`+repo+`/override" {}
}
`)
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	var out strings.Builder
	if err := runPlan(t.Context(), &out, home, kc, nil, alphasfile.TestConfig{}); err != nil {
		t.Fatalf("runPlan: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		`owner       = "` + repo + `/base"`,
		`shadowed_by = "` + repo + `/override"`,
		`owner = "` + repo + `/override"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plan output missing %q:\n%s", want, got)
		}
	}
	if zfs.Exists(filepath.Join(proj, alphasfile.LockFileName)) {
		t.Fatal("zordon plan created zordon.lock")
	}
}

func TestUpdateLock_workspaceOnlyRepo(t *testing.T) {
	tmp := t.TempDir()
	upstream := filepath.Join(tmp, "upstream")
	proj := filepath.Join(tmp, "proj")
	home := t.TempDir()

	mustWrite(t, filepath.Join(upstream, "agentic", "Alphasfile"), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "v1\n" }
  }
}
`)
	gitRun(t, upstream, "init", "-q", "-b", "main")
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "v1")

	const repo = "github.com/acme/ws-only-update"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+upstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo+".git")

	af := filepath.Join(proj, invocation.AlphasfileName)
	mustWrite(t, af, `
require "`+repo+`" {
  ref = "main"
}

workspace {
  import "`+repo+`/agentic" {}
}
`)
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)
	opts, err := loadOptions(home, kc, af, nil)
	if err != nil {
		t.Fatalf("loadOptions: %v", err)
	}

	var firstOut strings.Builder
	if err := updateLock(&firstOut, af, opts, nil); err != nil {
		t.Fatalf("first updateLock: %v", err)
	}
	lockPath := filepath.Join(proj, alphasfile.LockFileName)
	firstLock := readBack(t, lockPath)
	if !strings.Contains(firstLock, repo) {
		t.Fatalf("zordon.lock missing workspace-only repo %q:\n%s", repo, firstLock)
	}

	// Advance upstream and re-run updateLock; the pin must advance.
	mustWrite(t, filepath.Join(upstream, "agentic", "Alphasfile"), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "v2\n" }
  }
}
`)
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "v2")

	var secondOut strings.Builder
	if err := updateLock(&secondOut, af, opts, nil); err != nil {
		t.Fatalf("second updateLock: %v", err)
	}
	secondLock := readBack(t, lockPath)
	if secondLock == firstLock {
		t.Fatalf("zordon.lock did not advance for workspace-only repo:\n%s", secondLock)
	}
	if !strings.Contains(secondOut.String(), "->") {
		t.Errorf("second updateLock output = %q, want moved pin report", secondOut.String())
	}
}

func TestWorkspaceFilesLedger_isEmptyWithCreatedDirs(t *testing.T) {
	l := &workspaceFilesLedger{
		Version:     workspaceFilesLedgerVersion,
		CreatedDirs: []string{"docs/sub"},
	}
	if l.isEmpty() {
		t.Fatal("ledger with CreatedDirs reported isEmpty() = true, want false")
	}
	l.CreatedDirs = nil
	if !l.isEmpty() {
		t.Fatal("empty ledger reported isEmpty() = false, want true")
	}
}

func TestExecuteWorkspacePlan_noopDoesNotRewriteLedger(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	spec := specWith(&alphasfile.WorkspaceFile{
		Owner: "modA", Name: "doc", Path: "sub/DOC.md", Op: alphasfile.OpCreate, Body: "hello\n",
	})
	apply(t, spec, inv)

	ledgerPath := filepath.Join(inv.StateDir, workspaceFilesLedgerName)
	beforeInfo, err := zfs.Lstat(ledgerPath)
	if err != nil {
		t.Fatalf("Lstat ledger: %v", err)
	}

	// Second apply is a no-op and must not atomically replace the ledger file.
	apply(t, spec, inv)

	afterInfo, err := zfs.Lstat(ledgerPath)
	if err != nil {
		t.Fatalf("Lstat ledger after noop: %v", err)
	}
	if !zfs.SameFile(beforeInfo, afterInfo) {
		t.Error("workspace-files.json was rewritten on an idempotent no-op apply")
	}
}

func TestPlanWorkspaceChanges_danglingSymlinkAndFIFO(t *testing.T) {
	t.Run("active ops reject dangling symlink and FIFO without hanging", func(t *testing.T) {
		cases := map[string]struct {
			op     alphasfile.WorkspaceFileOp
			format zdoc.Format
			body   string
			patch  map[string]any
		}{
			"create": {op: alphasfile.OpCreate, body: "hello\n"},
			"merge":  {op: alphasfile.OpMerge, format: zdoc.FormatJSON, patch: map[string]any{"a": 1}},
			"region": {op: alphasfile.OpRegion, body: "note\n"},
		}
		for hint, c := range cases {
			t.Run("dangling symlink/"+hint, func(t *testing.T) {
				root := t.TempDir()
				inv := namedWorkspaceInv(root, "feature")
				mustDir(t, inv.Dir)
				if err := zfs.Symlink(filepath.Join(inv.Dir, "missing-target"), filepath.Join(inv.Dir, "dangling.txt")); err != nil {
					t.Fatal(err)
				}
				f := &alphasfile.WorkspaceFile{Owner: "modA", Name: "f", Path: "dangling.txt", Op: c.op, Format: c.format, Body: c.body, Data: c.patch}
				if c.op == alphasfile.OpRegion {
					f.Comment = "#"
				}
				if _, err := PlanWorkspaceChangesWith(specWith(f), inv, nil, PlanOptions{Force: true}); err == nil {
					t.Fatalf("PlanWorkspaceChangesWith(dangling symlink, %s) succeeded, want error", hint)
				}
			})

			t.Run("fifo/"+hint, func(t *testing.T) {
				root := t.TempDir()
				inv := namedWorkspaceInv(root, "feature")
				mustDir(t, inv.Dir)
				fifoPath := filepath.Join(inv.Dir, "pipe.txt")
				if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
					t.Fatalf("Mkfifo: %v", err)
				}
				f := &alphasfile.WorkspaceFile{Owner: "modA", Name: "f", Path: "pipe.txt", Op: c.op, Format: c.format, Body: c.body, Data: c.patch}
				if c.op == alphasfile.OpRegion {
					f.Comment = "#"
				}
				if _, err := PlanWorkspaceChangesWith(specWith(f), inv, nil, PlanOptions{Force: true}); err == nil {
					t.Fatalf("PlanWorkspaceChangesWith(FIFO, %s) succeeded, want error", hint)
				}
			})
		}
	})

	t.Run("stale region and merge on dir, dangling symlink, or FIFO emit keep-modified", func(t *testing.T) {
		kinds := map[string]string{
			"directory":        "dir",
			"dangling symlink": "symlink",
			"fifo":             "fifo",
		}
		for opHint, op := range map[string]alphasfile.WorkspaceFileOp{
			"region": alphasfile.OpRegion,
			"merge":  alphasfile.OpMerge,
		} {
			for kindHint, kind := range kinds {
				t.Run(opHint+"/"+kindHint, func(t *testing.T) {
					root := t.TempDir()
					inv := namedWorkspaceInv(root, "feature")
					mustDir(t, inv.Dir)

					f := &alphasfile.WorkspaceFile{Owner: "modA", Name: "f", Path: "target.json", Op: op}
					if op == alphasfile.OpRegion {
						f.Comment = "#"
						f.Body = "hello\n"
					} else {
						f.Format = zdoc.FormatJSON
						f.Data = map[string]any{"k": "v"}
					}
					apply(t, specWith(f), inv)

					targetPath := filepath.Join(inv.Dir, "target.json")
					if err := zfs.RemoveIfPresent(targetPath); err != nil {
						t.Fatal(err)
					}
					switch kind {
					case "dir":
						mustDir(t, targetPath)
					case "symlink":
						if err := zfs.Symlink(filepath.Join(inv.Dir, "missing"), targetPath); err != nil {
							t.Fatal(err)
						}
					case "fifo":
						if err := syscall.Mkfifo(targetPath, 0o600); err != nil {
							t.Fatalf("Mkfifo: %v", err)
						}
					}

					plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
					if err != nil {
						t.Fatalf("PlanWorkspaceChanges(empty): %v", err)
					}
					if len(plan.Actions) != 1 || plan.Actions[0].Kind != ActionKeepModified {
						t.Fatalf("Actions = %+v, want single ActionKeepModified", plan.Actions)
					}
					if !strings.Contains(strings.Join(plan.Actions[0].KeptModified, ","), "no longer a regular file") {
						t.Errorf("KeptModified = %v, want 'no longer a regular file'", plan.Actions[0].KeptModified)
					}
					var out strings.Builder
					if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
						t.Fatalf("ExecuteWorkspacePlan: %v", err)
					}
					if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
						t.Fatal("stale ledger entry was not removed after keep-modified")
					}
				})
			}
		}
	})
}

func TestPlanWorkspaceChanges_tamperedLedger(t *testing.T) {
	t.Run("traversal path in ledger rejected", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.StateDir, workspaceFilesLedgerName), `{
  "version": 1,
  "creates": [{"owner": "modA", "path": "../evil.txt", "sha256": "deadbeef"}]
}`)
		if _, err := PlanWorkspaceChanges(specWith(), inv, nil); err == nil {
			t.Fatal("PlanWorkspaceChanges accepted ../evil.txt in ledger, want error")
		}
	})

	t.Run("negative ledger version rejected", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.StateDir, workspaceFilesLedgerName), `{"version": -1}`)
		if _, err := PlanWorkspaceChanges(specWith(), inv, nil); err == nil {
			t.Fatal("PlanWorkspaceChanges accepted version -1 in ledger, want error")
		}
	})

	t.Run("non-canonical ledger path evicted cleanly", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		body := "v1\n"
		mustWrite(t, filepath.Join(inv.Dir, "foo.md"), body)
		mustWrite(t, filepath.Join(inv.StateDir, workspaceFilesLedgerName), `{
  "version": 1,
  "creates": [{"owner": "modA", "path": "./foo.md", "sha256": "`+sha256Hex([]byte(body))+`"}]
}`)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "foo", Path: "foo.md", Op: alphasfile.OpCreate, Body: "v2\n",
		}), inv)

		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.Creates) != 1 || ledger.Creates[0].Path != "foo.md" {
			t.Fatalf("ledger.Creates = %+v, want single canonical foo.md", ledger.Creates)
		}
	})

	t.Run("duplicate case-variant blocked entries both evicted", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.StateDir, workspaceFilesLedgerName), `{
  "version": 1,
  "creates": [
    {"owner": "modA", "path": "SRC/a.md", "sha256": "aaa"},
    {"owner": "modB", "path": "src/a.md", "sha256": "bbb"}
  ]
}`)
		apply(t, specWith(), inv)
		if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
			t.Fatal("workspace-files.json still exists after evicting duplicate case-variant blocked entries")
		}
	})
}

func TestPlanWorkspaceChanges_importReorderingAliasAndRename(t *testing.T) {
	t.Run("import reordering flips last-wins winner cleanly", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "./modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "from A\n"},
			&alphasfile.WorkspaceFile{Owner: "./modB", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "from B\n"},
		), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "DOC.md")); got != "from B\n" {
			t.Fatalf("after A->B, DOC.md = %q, want from B", got)
		}

		// Reverse import order: modB then modA -> modA now wins without --force.
		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "./modB", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "from B\n"},
			&alphasfile.WorkspaceFile{Owner: "./modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "from A\n"},
		), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "DOC.md")); got != "from A\n" {
			t.Fatalf("after B->A, DOC.md = %q, want from A", got)
		}
		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.Creates) != 1 || ledger.Creates[0].PreExisted {
			t.Fatalf("ledger.Creates = %+v, want single PreExisted=false entry", ledger.Creates)
		}
	})

	t.Run("aliased duplicate import and alias rename", func(t *testing.T) {
		root := t.TempDir()
		mustWrite(t, filepath.Join(root, "frag", invocation.AlphasfileName), `
workspace "frag" {
  inputs = {
    label = {
      description = "Section label"
      type        = string
    }
  }
  file "note" {
    path = "NOTES.md"
    region {
      comment = "#"
      body    = "section ${inputs.label}\n"
    }
  }
}
`)
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./frag" "a" {
    inputs = {
      label = "alpha"
    }
  }
  import "./frag" "b" {
    inputs = {
      label = "beta"
    }
  }
}
`)
		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
		if err := ws.Create(); err != nil {
			t.Fatalf("ws.Create: %v", err)
		}
		inv, err := ws.Invocation()
		if err != nil {
			t.Fatalf("ws.Invocation: %v", err)
		}

		render := func() *alphasfile.WorkspaceSpec {
			t.Helper()
			tree, err := alphasfile.LoadTreeWith(filepath.Join(root, invocation.AlphasfileName), alphasfile.LoadOptions{LoadWorkspaceImports: true})
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			spec, err := alphasfile.RenderWorkspaceFromTree(tree, inv)
			if err != nil {
				t.Fatalf("RenderWorkspaceFromTree: %v", err)
			}
			return spec
		}

		apply(t, render(), inv)
		got := readBack(t, filepath.Join(inv.Dir, "NOTES.md"))
		if !strings.Contains(got, "section alpha") || !strings.Contains(got, "section beta") {
			t.Fatalf("NOTES.md missing aliased regions:\n%s", got)
		}

		// Rename alias "b" -> "c": old "b" region is removed, "c" is added.
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./frag" "a" {
    inputs = {
      label = "alpha"
    }
  }
  import "./frag" "c" {
    inputs = {
      label = "gamma"
    }
  }
}
`)
		apply(t, render(), inv)
		got = readBack(t, filepath.Join(inv.Dir, "NOTES.md"))
		if strings.Contains(got, "section beta") {
			t.Errorf("NOTES.md still contains removed alias 'b':\n%s", got)
		}
		if !strings.Contains(got, "section alpha") || !strings.Contains(got, "section gamma") {
			t.Errorf("NOTES.md missing alpha/gamma after alias rename:\n%s", got)
		}
	})
}

func TestPlanWorkspaceChanges_entrypointShadowsImportHandoff(t *testing.T) {
	root := t.TempDir()
	inv := namedWorkspaceInv(root, "feature")
	mustDir(t, inv.Dir)

	modA := &alphasfile.WorkspaceFile{Owner: "./modA", Name: "claude", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "from modA\n"}
	entry := &alphasfile.WorkspaceFile{Owner: "", Name: "claude", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "from entrypoint\n"}

	// Step 1: modA creates CLAUDE.md.
	apply(t, specWith(modA), inv)
	if got := readBack(t, filepath.Join(inv.Dir, "CLAUDE.md")); got != "from modA\n" {
		t.Fatalf("step 1 CLAUDE.md = %q", got)
	}

	// Step 2: entrypoint shadows modA.
	apply(t, specWith(modA, entry), inv)
	if got := readBack(t, filepath.Join(inv.Dir, "CLAUDE.md")); got != "from entrypoint\n" {
		t.Fatalf("step 2 CLAUDE.md = %q", got)
	}

	// Step 3: remove entrypoint override -> modA restores WITHOUT --force.
	apply(t, specWith(modA), inv)
	if got := readBack(t, filepath.Join(inv.Dir, "CLAUDE.md")); got != "from modA\n" {
		t.Fatalf("step 3 CLAUDE.md = %q, want restored modA body", got)
	}

	// Step 4: remove modA -> CLAUDE.md is deleted (PreExisted stayed false).
	apply(t, specWith(), inv)
	if zfs.Exists(filepath.Join(inv.Dir, "CLAUDE.md")) {
		t.Fatal("CLAUDE.md still exists after removing modA; PreExisted provenance was lost during entrypoint shadow handoff")
	}
}

func TestExecuteWorkspacePlan_zombieCreatedDirsCleanup(t *testing.T) {
	t.Run("external manual delete prunes dirs and removes ledger", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "a/b/doc.md", Op: alphasfile.OpCreate, Body: "hi\n",
		}), inv)

		if err := zfs.RemoveIfPresent(filepath.Join(inv.Dir, "a/b/doc.md")); err != nil {
			t.Fatal(err)
		}
		apply(t, specWith(), inv)

		if zfs.Exists(filepath.Join(inv.Dir, "a")) {
			t.Fatal("empty created dir 'a' was not pruned after external file deletion")
		}
		if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
			t.Fatal("workspace-files.json still exists (zombie CreatedDirs)")
		}
	})

	t.Run("user-modified file drops CreatedDirs and removes ledger", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "a/b/doc.md", Op: alphasfile.OpCreate, Body: "original\n",
		}), inv)

		mustWrite(t, filepath.Join(inv.Dir, "a/b/doc.md"), "user edited\n")
		apply(t, specWith(), inv)

		if got := readBack(t, filepath.Join(inv.Dir, "a/b/doc.md")); got != "user edited\n" {
			t.Fatalf("user-modified file = %q, want preserved", got)
		}
		if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
			t.Fatal("workspace-files.json still exists after keeping user-modified file (zombie CreatedDirs)")
		}
	})

	t.Run("shared dir kept until last owner removed", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		fA := &alphasfile.WorkspaceFile{Owner: "modA", Name: "one", Path: "a/b/one.md", Op: alphasfile.OpCreate, Body: "1\n"}
		fB := &alphasfile.WorkspaceFile{Owner: "modB", Name: "two", Path: "a/b/two.md", Op: alphasfile.OpCreate, Body: "2\n"}
		apply(t, specWith(fA, fB), inv)

		// Remove modA: modB still owns a/b/two.md so a/b stays in CreatedDirs.
		apply(t, specWith(fB), inv)
		if !zfs.Exists(filepath.Join(inv.Dir, "a/b/two.md")) {
			t.Fatal("a/b/two.md unexpectedly removed")
		}
		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.CreatedDirs) == 0 {
			t.Fatal("CreatedDirs dropped prematurely while modB still owns a/b/two.md")
		}

		// Remove modB: both a/b and a are pruned and ledger is deleted.
		apply(t, specWith(), inv)
		if zfs.Exists(filepath.Join(inv.Dir, "a")) {
			t.Fatal("shared dir 'a' was not pruned after removing last owner")
		}
		if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
			t.Fatal("workspace-files.json still exists after removing all owners")
		}
	})
}

func TestPlanWorkspaceChanges_opTypeTransitions(t *testing.T) {
	t.Run("create to region starts clean without leaking create body", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "legacy create body\n",
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpRegion, Comment: "#", Body: "new region body\n",
		}), inv)

		got := readBack(t, filepath.Join(inv.Dir, "DOC.md"))
		if strings.Contains(got, "legacy create body") {
			t.Fatalf("create -> region leaked old create body:\n%s", got)
		}
		if !strings.Contains(got, "new region body") {
			t.Fatalf("create -> region missing new region body:\n%s", got)
		}
	})

	t.Run("create to merge starts clean even when prior create was non-JSON", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpCreate, Body: "not valid json!\n",
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"a": 1},
		}), inv)

		got := readBack(t, filepath.Join(inv.Dir, "cfg.json"))
		if !strings.Contains(got, `"a": 1`) {
			t.Fatalf("create -> merge output = %q, want JSON with a=1", got)
		}
	})

	t.Run("region to create succeeds when pure and refuses when user added content", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		reg := &alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpRegion, Comment: "#", Body: "reg\n"}
		cre := &alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "created\n"}

		// Pure zordon-created region -> create works without --force.
		apply(t, specWith(reg), inv)
		apply(t, specWith(cre), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "DOC.md")); got != "created\n" {
			t.Fatalf("pure region -> create = %q, want created", got)
		}

		// Reset to region, then append user content outside markers -> create refuses without --force.
		apply(t, specWith(), inv)
		apply(t, specWith(reg), inv)
		cur := readBack(t, filepath.Join(inv.Dir, "DOC.md"))
		mustWrite(t, filepath.Join(inv.Dir, "DOC.md"), cur+"\nuser hand-written notes\n")

		if _, err := PlanWorkspaceChanges(specWith(cre), inv, nil); err == nil {
			t.Fatal("region (with user notes) -> create without --force succeeded, want refusal")
		}
		plan, err := PlanWorkspaceChangesWith(specWith(cre), inv, nil, PlanOptions{Force: true})
		if err != nil {
			t.Fatalf("region -> create with --force: %v", err)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan: %v", err)
		}
		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.Creates) != 1 || !ledger.Creates[0].PreExisted {
			t.Fatalf("ledger.Creates = %+v, want PreExisted=true after forced overwrite of user-augmented region file", ledger.Creates)
		}
	})

	t.Run("merge to create succeeds when pure and refuses when user added keys", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		mrg := &alphasfile.WorkspaceFile{Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"managed": true}}
		cre := &alphasfile.WorkspaceFile{Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpCreate, Body: `{"fresh":1}` + "\n"}

		// Pure zordon-created merge -> create works without --force.
		apply(t, specWith(mrg), inv)
		apply(t, specWith(cre), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "cfg.json")); got != `{"fresh":1}`+"\n" {
			t.Fatalf("pure merge -> create = %q", got)
		}

		// Reset to merge, add user key -> create refuses without --force.
		apply(t, specWith(), inv)
		apply(t, specWith(mrg), inv)
		mustWrite(t, filepath.Join(inv.Dir, "cfg.json"), `{"managed":true,"userKey":"keep"}`+"\n")

		if _, err := PlanWorkspaceChanges(specWith(cre), inv, nil); err == nil {
			t.Fatal("merge (with user key) -> create without --force succeeded, want refusal")
		}
		plan, err := PlanWorkspaceChangesWith(specWith(cre), inv, nil, PlanOptions{Force: true})
		if err != nil {
			t.Fatalf("merge -> create with --force: %v", err)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan: %v", err)
		}
		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.Creates) != 1 || !ledger.Creates[0].PreExisted {
			t.Fatalf("ledger.Creates = %+v, want PreExisted=true after forced overwrite of user-augmented merge file", ledger.Creates)
		}
	})
}

func TestPlanWorkspaceChanges_mergeEmptyObjectEdgeCases(t *testing.T) {
	t.Run("subtree shrink to empty object removes dropped key", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON,
			Data: map[string]any{"hooks": map[string]any{"PostToolUse": []any{"x"}}},
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON,
			Data: map[string]any{"hooks": map[string]any{}},
		}), inv)

		got := readBack(t, filepath.Join(inv.Dir, "settings.json"))
		if strings.Contains(got, "PostToolUse") {
			t.Fatalf("PostToolUse was not removed on shrink to empty object:\n%s", got)
		}
	})

	t.Run("removing compatible empty-object and nested merges deletes file cleanly", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "a", Path: "settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"features": map[string]any{"a": map[string]any{}}}},
			&alphasfile.WorkspaceFile{Owner: "modB", Name: "b", Path: "settings.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"features": map[string]any{"a": map[string]any{"v": "1"}}}},
		), inv)

		plan, err := PlanWorkspaceChanges(specWith(), inv, nil)
		if err != nil {
			t.Fatalf("PlanWorkspaceChanges(empty): %v", err)
		}
		if len(plan.Actions) != 1 || plan.Actions[0].Kind != ActionDelete || len(plan.Actions[0].KeptModified) != 0 {
			t.Fatalf("Actions = %+v, want clean ActionDelete with zero KeptModified", plan.Actions)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan: %v", err)
		}
		if zfs.Exists(filepath.Join(inv.Dir, "settings.json")) {
			t.Fatal("settings.json still exists after removing both compatible merges")
		}
	})

	t.Run("removing single zordon-created empty-object merge deletes file", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "empty", Path: "empty.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{},
		}), inv)
		if !zfs.Exists(filepath.Join(inv.Dir, "empty.json")) {
			t.Fatal("empty.json was not created")
		}

		apply(t, specWith(), inv)
		if zfs.Exists(filepath.Join(inv.Dir, "empty.json")) {
			t.Fatal("empty.json still exists after removing zordon-created {} merge")
		}
	})
}

func TestPlanWorkspaceChanges_caseRenameAndDirCaseConflict(t *testing.T) {
	t.Run("case-only rename leaves zero ghost ledger entries", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "CLAUDE.md", Op: alphasfile.OpCreate, Body: "v1\n",
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "claude.md", Op: alphasfile.OpCreate, Body: "v2\n",
		}), inv)

		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		if len(ledger.Creates) != 1 || ledger.Creates[0].Path != "claude.md" {
			t.Fatalf("ledger.Creates = %+v, want single claude.md entry without ghost CLAUDE.md", ledger.Creates)
		}
	})

	t.Run("case-variant parent directories rejected", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		_, err := PlanWorkspaceChanges(specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "a", Path: "docs/a.md", Op: alphasfile.OpCreate, Body: "a\n"},
			&alphasfile.WorkspaceFile{Owner: "modB", Name: "b", Path: "DOCS/b.md", Op: alphasfile.OpCreate, Body: "b\n"},
		), inv, nil)
		if err == nil || !strings.Contains(err.Error(), "directory case conflict") {
			t.Fatalf("PlanWorkspaceChanges(docs/a.md + DOCS/b.md) = %v, want 'directory case conflict'", err)
		}
	})
}

func TestRunWorkspaceApply_emptySpecNoDoubleOutput(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	mustWrite(t, filepath.Join(root, "frag", invocation.AlphasfileName), `
workspace "frag" {
  file "doc" {
    path = "sub/DOC.md"
    create { body = "hello\n" }
  }
}
`)
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./frag" {}
}
`)
	ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
	if err := ws.Create(); err != nil {
		t.Fatalf("ws.Create: %v", err)
	}
	t.Chdir(ws.Dir())

	kc := zlock.NewGlobalKeychain(home)
	var out1 bytes.Buffer
	if err := runWorkspaceApply(discardLogger(), &out1, invocation.WorkspaceName{}, false, false, false, false, home, kc); err != nil {
		t.Fatalf("first runWorkspaceApply: %v", err)
	}
	// Manually remove the created file, then clear workspace {}.
	if err := zfs.RemoveIfPresent(filepath.Join(ws.Dir(), "sub/DOC.md")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")

	var out2 bytes.Buffer
	if err := runWorkspaceApply(discardLogger(), &out2, invocation.WorkspaceName{}, false, false, false, false, home, kc); err != nil {
		t.Fatalf("second runWorkspaceApply: %v", err)
	}
	got := out2.String()
	if strings.Contains(got, "already up to date") {
		t.Errorf("empty spec cleanup printed 'already up to date':\n%s", got)
	}
	if !strings.Contains(got, "no workspace files declared") {
		t.Errorf("empty spec cleanup missing 'no workspace files declared':\n%s", got)
	}
	if zfs.Exists(filepath.Join(ws.Dir(), "sub")) {
		t.Error("empty created dir 'sub' was not pruned")
	}
}

func TestFormatUnifiedDiff_eofNewlines(t *testing.T) {
	cases := map[string]struct {
		before   string
		after    string
		wantHave []string
	}{
		"append newline and line": {
			before:   "a",
			after:    "a\nb\n",
			wantHave: []string{"-a\n\\ No newline at end of file", "+a\n", "+b\n"},
		},
		"remove line and trailing newline": {
			before:   "a\nb\n",
			after:    "a",
			wantHave: []string{"-a\n", "-b\n", "+a\n\\ No newline at end of file"},
		},
		"append line without trailing newline": {
			before:   "a",
			after:    "a\nb",
			wantHave: []string{"-a\n\\ No newline at end of file", "+a\n", "+b\n\\ No newline at end of file"},
		},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got := formatUnifiedDiff("f.txt", true, []byte(c.before), false, []byte(c.after))
			for _, want := range c.wantHave {
				if !strings.Contains(got, want) {
					t.Errorf("formatUnifiedDiff(%q -> %q) =\n%s\nwant substring %q", c.before, c.after, got, want)
				}
			}
		})
	}
}

func TestWorkspaceFilePath_deniesReservedBasenamesAtAnyDepth(t *testing.T) {
	root := t.TempDir()
	named := namedWorkspaceInv(root, "feature")
	mustDir(t, named.Dir)
	mainInv := mainWorkspaceInv(root)

	denied := []string{
		"sub/zordon.work",
		"sub/ZORDON.WORK",
		"team/Alphasfile",
		"team/Alphasfile.inject",
		"team/ALPHASFILE.EXTRA",
		"team/zordon.mod",
		"team/zordon.lock",
		"services/api/.git/hooks/pre-commit",
		"services/api/.GIT/config",
	}
	for _, rel := range denied {
		if _, err := workspaceFilePath(named, nil, rel); err == nil {
			t.Errorf("workspaceFilePath(named, %q) succeeded, want refusal", rel)
		}
		if _, err := workspaceFilePath(mainInv, nil, rel); err == nil {
			t.Errorf("workspaceFilePath(main, %q) succeeded, want refusal", rel)
		}
	}
	for _, okRel := range []string{"docs/guide.md", "sub/Alphasfile_notes.md"} {
		if _, err := workspaceFilePath(named, nil, okRel); err != nil {
			t.Errorf("workspaceFilePath(named, %q) = %v, want accepted", okRel, err)
		}
	}
}

func TestPlanWorkspaceChanges_jqExprEndToEnd(t *testing.T) {
	t.Run("two-module jq pipeline with features, enabled, fs::read, tpl::render, and removal", func(t *testing.T) {
		root := t.TempDir()
		mustWrite(t, filepath.Join(root, "agentic_core", "settings.jq.tmpl"), `
.env.AGENTIC_TEAM = ${enc::json(inputs.team)}
| .env.WORKSPACE = ${enc::json(workspace.name)}
| .permissions.deny = ((.permissions.deny // []) + ["Read(.env)"] | unique)
| .hooks.PostToolUse = (
    ((.hooks.PostToolUse // []) | map(select(.matcher != "Edit|Write")))
    + [{"matcher": "Edit|Write", "hooks": [{"type": "command", "command": "gofmt -w"}]}]
  )
`)
		mustWrite(t, filepath.Join(root, "agentic_core", invocation.AlphasfileName), `
workspace "agentic_core" {
  features = {
    hooks = { description = "Install Claude Code hooks" }
  }
  inputs = {
    team = {
      description = "Owning team"
      type        = string
      default     = "platform"
    }
  }
  file "settings" {
    enabled = features.hooks
    path    = ".claude/settings.json"
    expr    = jq::expr(tpl::render(fs::read("settings.jq.tmpl")))
  }
}
`)
		mustWrite(t, filepath.Join(root, "team_security", "sec.jq"), `
.permissions.deny = ((.permissions.deny // []) + ["Read(.secrets/*)"] | unique)
| .hooks.PostToolUse = (
    ((.hooks.PostToolUse // []) | map(select(.matcher != "Bash")))
    + [{"matcher": "Bash", "hooks": [{"type": "command", "command": "audit-bash"}]}]
  )
`)
		mustWrite(t, filepath.Join(root, "team_security", invocation.AlphasfileName), `
workspace "team_security" {
  file "settings" {
    path = ".claude/settings.json"
    expr = jq::expr(fs::read("sec.jq"))
  }
  file "yaml_cfg" {
    path = "cfg.yaml"
    expr = jq::expr(".security.strict = true")
  }
  file "toml_cfg" {
    path = "cfg.toml"
    expr = jq::expr(".security.strict = true")
  }
}
`)
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), `
workspace {
  import "./agentic_core" {
    features = ["hooks"]
    inputs   = { team = "payments" }
  }
  import "./team_security" {}
}
`)
		ws := invocation.NewProject(root).Workspace(mustWorkspaceName(t, "feat"))
		if err := ws.Create(); err != nil {
			t.Fatalf("ws.Create: %v", err)
		}
		inv, err := ws.Invocation()
		if err != nil {
			t.Fatalf("ws.Invocation: %v", err)
		}
		// Seed a pre-existing user key in .claude/settings.json.
		mustWrite(t, filepath.Join(inv.Dir, ".claude/settings.json"), `{"userSetting":"keep","permissions":{"deny":["UserRule"]}}`+"\n")

		render := func() *alphasfile.WorkspaceSpec {
			t.Helper()
			tree, err := alphasfile.LoadTreeWith(filepath.Join(root, invocation.AlphasfileName), alphasfile.LoadOptions{LoadWorkspaceImports: true})
			if err != nil {
				t.Fatalf("LoadTreeWith: %v", err)
			}
			spec, err := alphasfile.RenderWorkspaceFromTree(tree, inv)
			if err != nil {
				t.Fatalf("RenderWorkspaceFromTree: %v", err)
			}
			return spec
		}

		apply(t, render(), inv)
		gotJSON := readBack(t, filepath.Join(inv.Dir, ".claude/settings.json"))
		for _, want := range []string{
			`"userSetting": "keep"`,
			`"UserRule"`,
			`"Read(.env)"`,
			`"Read(.secrets/*)"`,
			`"AGENTIC_TEAM": "payments"`,
			`"WORKSPACE": "feat"`,
			`"gofmt -w"`,
			`"audit-bash"`,
		} {
			if !strings.Contains(gotJSON, want) {
				t.Errorf(".claude/settings.json missing %q:\n%s", want, gotJSON)
			}
		}
		if gotYAML := readBack(t, filepath.Join(inv.Dir, "cfg.yaml")); !strings.Contains(gotYAML, "strict: true") {
			t.Errorf("cfg.yaml = %q", gotYAML)
		}
		if gotTOML := readBack(t, filepath.Join(inv.Dir, "cfg.toml")); !strings.Contains(gotTOML, "strict = true") {
			t.Errorf("cfg.toml = %q", gotTOML)
		}

		// Second apply is a clean no-op.
		plan2, err := PlanWorkspaceChanges(render(), inv, nil)
		if err != nil {
			t.Fatalf("second plan: %v", err)
		}
		if plan2.HasChanges() {
			t.Fatalf("second jq apply reported changes: %+v", plan2.Actions)
		}

		// Removing all imports keeps jq-modified files with clear note and drops ledger.
		mustWrite(t, filepath.Join(root, invocation.AlphasfileName), "sysenv = []\n")
		var out strings.Builder
		if err := applyWorkspaceFiles(render(), inv, nil, discardLogger(), &out); err != nil {
			t.Fatalf("apply after removing jq imports: %v", err)
		}
		if !strings.Contains(out.String(), "modified by jq; remove changes manually if needed") {
			t.Errorf("output missing jq removal note:\n%s", out.String())
		}
		if !zfs.Exists(filepath.Join(inv.Dir, ".claude/settings.json")) {
			t.Fatal(".claude/settings.json was deleted on jq import removal")
		}
		if zfs.Exists(filepath.Join(inv.StateDir, workspaceFilesLedgerName)) {
			t.Fatal("workspace-files.json still exists after jq import removal")
		}
	})

	t.Run("rejects non-idempotent jq, op mixing, and format mismatch", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.Dir, "s.json"), `{"a":1}`+"\n")

		_, err := PlanWorkspaceChanges(specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "bad", Path: "s.json", Op: alphasfile.OpJQ, Format: zdoc.FormatJSON, Expr: `.items += ["x"]`,
		}), inv, nil)
		if err == nil || !errors.Is(err, zdoc.ErrJQNotIdempotent) {
			t.Fatalf("non-idempotent jq err = %v, want ErrJQNotIdempotent", err)
		}
		if got := readBack(t, filepath.Join(inv.Dir, "s.json")); got != `{"a":1}`+"\n" {
			t.Fatalf("failed jq mutated s.json: %q", got)
		}

		_, err = PlanWorkspaceChanges(specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "j", Path: "s.json", Op: alphasfile.OpJQ, Format: zdoc.FormatJSON, Expr: `.a = 1`},
			&alphasfile.WorkspaceFile{Owner: "modB", Name: "m", Path: "s.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"b": 2}},
		), inv, nil)
		if err == nil || !strings.Contains(err.Error(), "cannot share a target") {
			t.Fatalf("jq+merge mix err = %v, want conflict", err)
		}

		_, err = PlanWorkspaceChanges(specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "j1", Path: "cfg", Op: alphasfile.OpJQ, Format: zdoc.FormatJSON, Expr: `.a = 1`},
			&alphasfile.WorkspaceFile{Owner: "modB", Name: "j2", Path: "cfg", Op: alphasfile.OpJQ, Format: zdoc.FormatYAML, Expr: `.b = 2`},
		), inv, nil)
		if err == nil || !strings.Contains(err.Error(), "format conflict") {
			t.Fatalf("jq format mismatch err = %v, want format conflict", err)
		}
	})
}

func TestPlanWorkspaceChanges_wave2Hardening(t *testing.T) {
	t.Run("managed create replaced by in-workspace symlink refuses overwrite without --force", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "a", Path: "a.txt", Op: alphasfile.OpCreate, Body: "v1\n",
		}), inv)
		mustWrite(t, filepath.Join(inv.Dir, "secret.txt"), "USER SECRET DATA\n")
		if err := zfs.RemoveIfPresent(filepath.Join(inv.Dir, "a.txt")); err != nil {
			t.Fatal(err)
		}
		if err := zfs.Symlink(filepath.Join(inv.Dir, "secret.txt"), filepath.Join(inv.Dir, "a.txt")); err != nil {
			t.Fatal(err)
		}

		_, err := PlanWorkspaceChanges(specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "a", Path: "a.txt", Op: alphasfile.OpCreate, Body: "v2\n",
		}), inv, nil)
		if err == nil {
			t.Fatal("PlanWorkspaceChanges overwrote symlink target secret.txt without --force, want refusal")
		}
		if got := readBack(t, filepath.Join(inv.Dir, "secret.txt")); got != "USER SECRET DATA\n" {
			t.Fatalf("secret.txt mutated: %q", got)
		}
	})

	t.Run("symlink-aliased targets compose disjoint regions cleanly", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		mustWrite(t, filepath.Join(inv.Dir, "AGENTS.md"), "# Agents\n")
		if err := zfs.Symlink(filepath.Join(inv.Dir, "AGENTS.md"), filepath.Join(inv.Dir, "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}

		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "f1", Name: "c", Path: "CLAUDE.md", Op: alphasfile.OpRegion, Comment: "#", Body: "from f1\n"},
			&alphasfile.WorkspaceFile{Owner: "f2", Name: "a", Path: "AGENTS.md", Op: alphasfile.OpRegion, Comment: "#", Body: "from f2\n"},
		), inv)
		got := readBack(t, filepath.Join(inv.Dir, "AGENTS.md"))
		if !strings.Contains(got, "from f1") || !strings.Contains(got, "from f2") {
			t.Fatalf("AGENTS.md missing composed regions:\n%s", got)
		}
	})

	t.Run("create --force preserves executable mode on pre-existing file", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)
		scriptPath := filepath.Join(inv.Dir, "run.sh")
		mustWrite(t, scriptPath, "#!/bin/sh\necho old\n")
		mustChmod(t, scriptPath, 0o755)

		plan, err := PlanWorkspaceChangesWith(specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "run", Path: "run.sh", Op: alphasfile.OpCreate, Body: "#!/bin/sh\necho new\n",
		}), inv, nil, PlanOptions{Force: true})
		if err != nil {
			t.Fatalf("PlanWorkspaceChangesWith(--force): %v", err)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan: %v", err)
		}
		fi, err := zfs.Lstat(scriptPath)
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Errorf("run.sh mode = %#o, want 0755", fi.Mode().Perm())
		}
	})

	t.Run("stale merge preserves comment-only YAML and TOML and merge->create refuses without --force", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			path   string
			format zdoc.Format
		}{
			{"yaml", "config.yaml", zdoc.FormatYAML},
			{"toml", "config.toml", zdoc.FormatTOML},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				inv := namedWorkspaceInv(root, "feature")
				mustDir(t, inv.Dir)

				apply(t, specWith(&alphasfile.WorkspaceFile{
					Owner: "modA", Name: "cfg", Path: tc.path, Op: alphasfile.OpMerge, Format: tc.format, Data: map[string]any{"a": 1},
				}), inv)
				mustWrite(t, filepath.Join(inv.Dir, tc.path), "# User comment — keep!\n")

				if _, err := PlanWorkspaceChanges(specWith(&alphasfile.WorkspaceFile{
					Owner: "modA", Name: "cfg", Path: tc.path, Op: alphasfile.OpCreate, Body: "replaced\n",
				}), inv, nil); err == nil {
					t.Fatalf("merge->create overwrote comment-only %s without --force", tc.path)
				}

				apply(t, specWith(), inv)
				if got := readBack(t, filepath.Join(inv.Dir, tc.path)); got != "# User comment — keep!\n" {
					t.Fatalf("comment-only %s was lost/altered: %q", tc.path, got)
				}
			})
		}
	})

	t.Run("managed file replaced by descendant dir (same-case and case-variant)", func(t *testing.T) {
		for _, nextPath := range []string{"foo/bar.md", "FOO/bar.md"} {
			t.Run(nextPath, func(t *testing.T) {
				root := t.TempDir()
				inv := namedWorkspaceInv(root, "feature")
				mustDir(t, inv.Dir)

				apply(t, specWith(&alphasfile.WorkspaceFile{
					Owner: "modA", Name: "f", Path: "foo", Op: alphasfile.OpCreate, Body: "file\n",
				}), inv)
				apply(t, specWith(&alphasfile.WorkspaceFile{
					Owner: "modA", Name: "f", Path: nextPath, Op: alphasfile.OpCreate, Body: "nested\n",
				}), inv)

				if got := readBack(t, filepath.Join(inv.Dir, filepath.FromSlash(nextPath))); got != "nested\n" {
					t.Fatalf("%s = %q, want 'nested\\n'", nextPath, got)
				}
			})
		}
	})

	t.Run("force recovers corrupt prior merge and region transitioning to create", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"a": 1}},
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpRegion, Comment: "#", Body: "hi\n"},
		), inv)
		mustWrite(t, filepath.Join(inv.Dir, "cfg.json"), "// jsonc comment\n{\"a\": 1}\n")
		mustWrite(t, filepath.Join(inv.Dir, "DOC.md"), "# >>> zordon: import:modA:doc\nbroken without close\n")

		nextSpec := specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "cfg", Path: "cfg.json", Op: alphasfile.OpCreate, Body: "{}\n"},
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "fresh\n"},
		)
		if _, err := PlanWorkspaceChanges(nextSpec, inv, nil); err == nil {
			t.Fatal("default plan succeeded on corrupt merge/region -> create, want error")
		}
		plan, err := PlanWorkspaceChangesWith(nextSpec, inv, nil, PlanOptions{Force: true})
		if err != nil {
			t.Fatalf("PlanWorkspaceChangesWith(--force): %v", err)
		}
		var out strings.Builder
		if err := ExecuteWorkspacePlan(plan, discardLogger(), &out, false); err != nil {
			t.Fatalf("ExecuteWorkspacePlan(--force): %v", err)
		}
		ledger, err := readWorkspaceFilesLedger(inv.StateDir)
		if err != nil {
			t.Fatalf("readWorkspaceFilesLedger: %v", err)
		}
		for _, ce := range ledger.Creates {
			if !ce.PreExisted {
				t.Errorf("forced overwrite entry %+v has PreExisted=false, want true", ce)
			}
		}
	})

	t.Run("entrypoint shadow preserves PreExisted on user-augmented region and does not wipe on switch", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpRegion, Comment: "#", Body: "reg\n",
		}), inv)
		cur := readBack(t, filepath.Join(inv.Dir, "DOC.md"))
		mustWrite(t, filepath.Join(inv.Dir, "DOC.md"), cur+"\nuser custom text\n")

		// Entrypoint + modA both switch to create (entrypoint wins).
		apply(t, specWith(
			&alphasfile.WorkspaceFile{Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "modA\n"},
			&alphasfile.WorkspaceFile{Owner: "", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "entrypoint\n"},
		), inv)
		// Unshadow entrypoint -> modA takes over, keeping PreExisted=true.
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "doc", Path: "DOC.md", Op: alphasfile.OpCreate, Body: "modA\n",
		}), inv)
		// Remove modA -> DOC.md MUST survive because user had added custom text!
		apply(t, specWith(), inv)
		if !zfs.Exists(filepath.Join(inv.Dir, "DOC.md")) {
			t.Fatal("DOC.md was deleted despite user-augmented prior region before entrypoint shadow")
		}
	})

	t.Run("merge format switch on pure zordon-owned file succeeds", func(t *testing.T) {
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, inv.Dir)

		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "app.conf", Op: alphasfile.OpMerge, Format: zdoc.FormatYAML, Data: map[string]any{"a": 1},
		}), inv)
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "app.conf", Op: alphasfile.OpMerge, Format: zdoc.FormatJSON, Data: map[string]any{"a": 1},
		}), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "app.conf")); !strings.Contains(got, `"a": 1`) {
			t.Fatalf("yaml->json app.conf = %q", got)
		}
		apply(t, specWith(&alphasfile.WorkspaceFile{
			Owner: "modA", Name: "cfg", Path: "app.conf", Op: alphasfile.OpMerge, Format: zdoc.FormatTOML, Data: map[string]any{"b": 2},
		}), inv)
		if got := readBack(t, filepath.Join(inv.Dir, "app.conf")); !strings.Contains(got, "b = 2") {
			t.Fatalf("json->toml app.conf = %q", got)
		}
	})

	t.Run("corrupt ledger payloads rejected and pruneOrphanCreatedDirs respects referenced and protected dirs", func(t *testing.T) {
		badPayloads := map[string]string{
			"trailing object":   `{"version":1}{"version":99}`,
			"trailing garbage":  `{"version":1} trailing`,
			"null json":         `null`,
			"missing version":   `{"wrong":true}`,
			"zero version":      `{"version":0}`,
			"bad merge format":  `{"version":1,"merges":[{"owner":"m","path":"a.json","format":"xml","owned":{}}]}`,
			"newline in marker": `{"version":1,"regions":[{"owner":"m","path":"a.md","marker":"bad\nmark","comment":"#"}]}`,
			"space in comment":  `{"version":1,"regions":[{"owner":"m","path":"a.md","marker":"ok","comment":"<!-- "}]}`,
		}
		for hint, raw := range badPayloads {
			t.Run(hint, func(t *testing.T) {
				root := t.TempDir()
				inv := namedWorkspaceInv(root, "feature")
				mustDir(t, inv.StateDir)
				mustWrite(t, filepath.Join(inv.StateDir, workspaceFilesLedgerName), raw)
				if _, err := readWorkspaceFilesLedger(inv.StateDir); err == nil {
					t.Errorf("readWorkspaceFilesLedger(%s) succeeded, want error", hint)
				}
			})
		}

		// pruneOrphanCreatedDirs never prunes still-referenced parent "a" or protected "svc/empty".
		root := t.TempDir()
		inv := namedWorkspaceInv(root, "feature")
		mustDir(t, filepath.Join(inv.Dir, "a/b"))
		mustDir(t, filepath.Join(inv.Dir, "svc/empty"))
		builder := workspaceFileBuilder(inv, []string{filepath.Join(inv.Dir, "svc")})
		l := &workspaceFilesLedger{
			Version:     workspaceFilesLedgerVersion,
			Creates:     []ledgerCreateEntry{{Owner: "m", Path: "a/c/keep.txt", SHA256: "abc"}},
			CreatedDirs: []string{"a", "a/b", "svc/empty"},
		}
		l.pruneOrphanCreatedDirs(inv.Dir, builder)
		if zfs.Exists(filepath.Join(inv.Dir, "a/b")) {
			t.Error("orphan a/b was not pruned")
		}
		if !zfs.Exists(filepath.Join(inv.Dir, "a")) {
			t.Error("still-referenced parent dir 'a' was pruned")
		}
		if !zfs.Exists(filepath.Join(inv.Dir, "svc/empty")) {
			t.Error("protected dir 'svc/empty' was pruned")
		}
	})
}

func TestRunWorkspaceApply_pullUpdatesWorkspaceRepoOnly(t *testing.T) {
	tmp := t.TempDir()
	stackUpstream := filepath.Join(tmp, "stack-repo")
	wsUpstream := filepath.Join(tmp, "ws-repo")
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
	gitRun(t, stackUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "stack v1")
	stackC1 := strings.TrimSpace(gitOutput(t, stackUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(stackUpstream, "mod", invocation.AlphasfileName), `
package "mod" {
  component "c" {
    service "go" "svc" {
      package = "example.com/svc@v0.0.1"
    }
  }
}
`)
	gitRun(t, stackUpstream, "add", "-A")
	gitRun(t, stackUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "stack v2")
	stackC2 := strings.TrimSpace(gitOutput(t, stackUpstream, "rev-parse", "HEAD"))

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
	gitRun(t, wsUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "ws v1")
	wsC1 := strings.TrimSpace(gitOutput(t, wsUpstream, "rev-parse", "HEAD"))

	mustWrite(t, filepath.Join(wsUpstream, "agentic", invocation.AlphasfileName), `
workspace "agentic" {
  file "doc" {
    path = "DOC.md"
    create { body = "v2\n" }
  }
}
`)
	gitRun(t, wsUpstream, "add", "-A")
	gitRun(t, wsUpstream, "-c", "user.email=a@b", "-c", "user.name=z", "commit", "-q", "-m", "ws v2")
	wsC2 := strings.TrimSpace(gitOutput(t, wsUpstream, "rev-parse", "HEAD"))

	const stackRepo = "github.com/acme/apply-pull-stack"
	const wsRepo = "github.com/acme/apply-pull-ws"
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+stackUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+stackRepo+".git")
	t.Setenv("GIT_CONFIG_KEY_1", "url.file://"+wsUpstream+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", "https://"+wsRepo+".git")

	mustWrite(t, filepath.Join(proj, invocation.AlphasfileName), `
require "`+stackRepo+`" { ref = "main" }
require "`+wsRepo+`" { ref = "main" }

import "`+stackRepo+`/mod" {}

workspace {
  import "`+wsRepo+`/agentic" {}
}
`)
	lockPath := filepath.Join(proj, alphasfile.LockFileName)
	initialLock := `
repo "` + stackRepo + `" {
  ref    = "main"
  commit = "` + stackC1 + `"
}

repo "` + wsRepo + `" {
  ref    = "main"
  commit = "` + wsC1 + `"
}
`
	mustWrite(t, lockPath, initialLock)

	ws := invocation.NewProject(proj).Workspace(mustWorkspaceName(t, "feat"))
	if err := ws.Create(); err != nil {
		t.Fatalf("ws.Create: %v", err)
	}
	t.Chdir(proj)
	kc := zlock.NewGlobalKeychain(home)

	// First apply without --pull uses locked C1.
	var out1 strings.Builder
	if err := runWorkspaceApply(discardLogger(), &out1, ws.Name(), false, false, false, false, home, kc); err != nil {
		t.Fatalf("initial runWorkspaceApply: %v", err)
	}
	if got := readBack(t, filepath.Join(ws.Dir(), "DOC.md")); got != "v1\n" {
		t.Fatalf("DOC.md after initial apply = %q, want 'v1\\n'", got)
	}

	// apply --pull --dry-run --diff previews C2 diff + lock move without mutating disk or zordon.lock.
	var dryOut strings.Builder
	if err := runWorkspaceApply(discardLogger(), &dryOut, ws.Name(), true, true, false, true, home, kc); err != nil {
		t.Fatalf("dry-run apply --pull: %v", err)
	}
	dryText := dryOut.String()
	for _, want := range []string{"[dry-run] " + wsRepo + "@main:", "->", "+v2"} {
		if !strings.Contains(dryText, want) {
			t.Errorf("dry-run --pull output missing %q:\n%s", want, dryText)
		}
	}
	if got := readBack(t, filepath.Join(ws.Dir(), "DOC.md")); got != "v1\n" {
		t.Fatalf("dry-run mutated DOC.md to %q", got)
	}
	if lock := readBack(t, lockPath); lock != initialLock {
		t.Fatalf("dry-run mutated zordon.lock:\n%s", lock)
	}

	// Real apply --pull advances ONLY wsRepo to C2, keeps stackRepo at C1, writes v2, and prints lock change.
	var pullOut strings.Builder
	if err := runWorkspaceApply(discardLogger(), &pullOut, ws.Name(), false, false, false, true, home, kc); err != nil {
		t.Fatalf("apply --pull: %v", err)
	}
	if got := readBack(t, filepath.Join(ws.Dir(), "DOC.md")); got != "v2\n" {
		t.Fatalf("DOC.md after apply --pull = %q, want 'v2\\n'", got)
	}
	afterLock := readBack(t, lockPath)
	if !strings.Contains(afterLock, wsC2) {
		t.Fatalf("zordon.lock missing wsRepo C2 (%s):\n%s", wsC2, afterLock)
	}
	if !strings.Contains(afterLock, stackC1) || strings.Contains(afterLock, stackC2) {
		t.Fatalf("zordon.lock bumped stackRepo (want %s, not %s):\n%s", stackC1, stackC2, afterLock)
	}
	if !strings.Contains(pullOut.String(), wsRepo+"@main:") || !strings.Contains(pullOut.String(), "->") {
		t.Errorf("apply --pull output missing lock change:\n%s", pullOut.String())
	}
}

func discardLogger() *zlog.Logger { return zlog.New(io.Discard, false) }

func namedWorkspaceInv(root, name string) *invocation.InvocationState {
	dir := filepath.Join(root, "workspaces", name)
	return &invocation.InvocationState{
		Dir: dir, Workspace: name, StateDir: dir,
		FsHash: "abcd1234ef567890", TmpDir: filepath.Join(root, "tmp"),
	}
}

func mainWorkspaceInv(root string) *invocation.InvocationState {
	return &invocation.InvocationState{
		Dir: root, Workspace: invocation.MainWorkspace,
		StateDir: filepath.Join(root, "workspaces", invocation.MainWorkspace),
		FsHash:   "abcd1234ef567890", TmpDir: filepath.Join(root, "tmp"),
	}
}

func specWith(files ...*alphasfile.WorkspaceFile) *alphasfile.WorkspaceSpec {
	return &alphasfile.WorkspaceSpec{Files: files}
}

func apply(t *testing.T, spec *alphasfile.WorkspaceSpec, inv *invocation.InvocationState) {
	t.Helper()
	var out strings.Builder
	if err := applyWorkspaceFiles(spec, inv, nil, zlog.New(io.Discard, false), &out); err != nil {
		t.Fatalf("applyWorkspaceFiles: %v", err)
	}
}

func mustDir(t *testing.T, dir string) {
	t.Helper()
	if err := zfs.EnsureDir(dir); err != nil {
		t.Fatalf("EnsureDir %s: %v", dir, err)
	}
}

// mustChmod reaches for os directly: this is a test ABOUT file modes, and zfs
// deliberately exposes no chmod — it owns one private mode by design.
func mustChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	mustDir(t, filepath.Dir(path))
	if err := zfs.AtomicWrite(path, []byte(body)); err != nil {
		t.Fatalf("AtomicWrite %s: %v", path, err)
	}
}

func readBack(t *testing.T, path string) string {
	t.Helper()
	b, err := zfs.Read(path)
	if err != nil {
		t.Fatalf("Read %s: %v", path, err)
	}
	return string(b)
}
