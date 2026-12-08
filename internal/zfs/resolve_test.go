package zfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestResolve(t *testing.T) {
	base := filepath.FromSlash("/proj/workspaces/feature")

	cases := map[string]struct {
		rel  string
		want string
		ok   bool
	}{
		"plain file":            {rel: "CLAUDE.md", want: "/proj/workspaces/feature/CLAUDE.md", ok: true},
		"nested file":           {rel: ".claude/settings.json", want: "/proj/workspaces/feature/.claude/settings.json", ok: true},
		"dot prefix normalized": {rel: "./CLAUDE.md", want: "/proj/workspaces/feature/CLAUDE.md", ok: true},
		"interior climb":        {rel: "a/../b", want: "/proj/workspaces/feature/b", ok: true},
		"escaping climb":        {rel: "../other/x", ok: false},
		"deep escape":           {rel: "../../../etc/passwd", ok: false},
		"absolute":              {rel: "/etc/passwd", ok: false},
		"empty":                 {rel: "", ok: false},
		"climb back to base":    {rel: "a/..", ok: true, want: "/proj/workspaces/feature"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, ok := Resolve(base, c.rel)
			if ok != c.ok {
				t.Fatalf("Resolve(%q, %q) ok = %v, want %v (path %q)", base, c.rel, ok, c.ok, got)
			}
			if !c.ok {
				return
			}
			if want := filepath.FromSlash(c.want); got != want {
				t.Errorf("Resolve(%q, %q) = %q, want %q", base, c.rel, got, want)
			}
		})
	}
}

// TestResolve_isLexicalOnly pins the DIVISION OF LABOUR, not a shortcoming:
// Resolve and Within compare cleaned strings and never touch the filesystem, so
// a symlink inside the base that points out of it still resolves to ok=true.
//
// Seeing through links is EvalExisting's job, and callers that need it compose
// the two — cmd/zordon's workspace guard resolves before it compares, which is
// what stops a link becoming a way past every rule it enforces (see
// TestWorkspaceFilePath_symlinkEscapingTheWorkspace).
//
// Keeping the primitive lexical is deliberate: it is total, needs no I/O, and
// works on paths that do not exist. This test fails if that ever changes
// quietly, since anything composing it would then be resolving twice.
func TestResolve_isLexicalOnly(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()

	link := filepath.Join(base, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}

	got, ok := Resolve(base, "escape/x")
	if !ok {
		t.Fatalf("Resolve refused %q — the guard has become filesystem-aware; update this test and the docs", got)
	}
	if !Within(base, got) {
		t.Errorf("Within(%q, %q) = false, want the lexical answer", base, got)
	}
	// The point: the path lexically inside base leads outside it on disk.
	real, err := filepath.EvalSymlinks(filepath.Dir(got))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if Within(base, real) {
		t.Errorf("the symlink target %q is inside %q — the fixture did not set up an escape", real, base)
	}
}

// TestWithin_isCaseSensitive is the other half of the lexical limitation, and
// the one that actually bites on macOS. Within compares byte-for-byte, so on a
// case-insensitive filesystem "SRC/app" and "src/app" name the same directory
// while comparing unequal — a guard keyed on one spelling does not see the
// other.
//
// Same reasoning as TestResolve_isLexicalOnly: these paths come from a
// manifest the developer wrote, not from an attacker, so the trade is
// deliberate. Written down because a limitation nobody recorded is one
// somebody later assumes away.
func TestWithin_isCaseSensitive(t *testing.T) {
	base := filepath.FromSlash("/proj/workspaces/feature/src")
	other := filepath.FromSlash("/proj/workspaces/feature/SRC/app")

	if Within(base, other) {
		t.Fatalf("Within(%q, %q) = true — the comparison has become case-insensitive; update this test and the docs", base, other)
	}

	// And confirm the filesystem really would treat them as one, so the note
	// is about a live hazard rather than a hypothetical.
	dir := t.TempDir()
	if err := EnsureDir(filepath.Join(dir, "src")); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	if _, err := Stat(filepath.Join(dir, "SRC")); err == nil {
		t.Log("filesystem is case-insensitive here: SRC and src are the same directory, and Within cannot tell")
	} else {
		t.Log("filesystem is case-sensitive here: the mismatch is only reachable on macOS/Windows")
	}
}

func TestWithin(t *testing.T) {
	cases := map[string]struct {
		base, path string
		want       bool
	}{
		"same dir":        {base: "/a/b", path: "/a/b", want: true},
		"child":           {base: "/a/b", path: "/a/b/c", want: true},
		"deep child":      {base: "/a/b", path: "/a/b/c/d/e", want: true},
		"parent":          {base: "/a/b", path: "/a", want: false},
		"sibling":         {base: "/a/b", path: "/a/c", want: false},
		"prefix impostor": {base: "/a/b", path: "/a/bc", want: false},
		"unclean child":   {base: "/a/b", path: "/a/b/./c", want: true},
		"unclean escape":  {base: "/a/b", path: "/a/b/../c", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			base, path := filepath.FromSlash(c.base), filepath.FromSlash(c.path)
			if got := Within(base, path); got != c.want {
				t.Errorf("Within(%q, %q) = %v, want %v", base, path, got, c.want)
			}
		})
	}
}

func TestEvalExisting_danglingSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}

	if err := Symlink(filepath.Join(outside, "new.txt"), filepath.Join(base, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(outside, "missing-dir"), filepath.Join(base, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	got, err := EvalExisting(filepath.Join(base, "escape.txt"))
	if err != nil {
		t.Fatalf("EvalExisting(escape.txt): %v", err)
	}
	if want := filepath.Join(realOutside, "new.txt"); got != want {
		t.Errorf("EvalExisting(escape.txt) = %q, want %q", got, want)
	}

	got, err = EvalExisting(filepath.Join(base, "escape-dir", "sub", "f.txt"))
	if err != nil {
		t.Fatalf("EvalExisting(escape-dir/sub/f.txt): %v", err)
	}
	if want := filepath.Join(realOutside, "missing-dir", "sub", "f.txt"); got != want {
		t.Errorf("EvalExisting(escape-dir/sub/f.txt) = %q, want %q", got, want)
	}

	// Cyclic dangling symlinks must return an error rather than loop forever.
	if err := Symlink(filepath.Join(base, "b", "x"), filepath.Join(base, "a")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "a", "y"), filepath.Join(base, "b")); err != nil {
		t.Fatal(err)
	}
	if _, err := EvalExisting(filepath.Join(base, "a")); err == nil {
		t.Fatal("EvalExisting on cyclic dangling symlink succeeded, want error")
	}
}

func TestEvalExisting_danglingSymlinkWithDotDotAndRegularFile(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	outsideSub := filepath.Join(outside, "sub")
	if err := EnsureDir(outsideSub); err != nil {
		t.Fatal(err)
	}
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}

	// POSIX resolves "a" before "..", so "a/../missing" lands in outside/missing,
	// not base/missing.
	if err := Symlink(outsideSub, filepath.Join(base, "a")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.FromSlash("a/../missing"), filepath.Join(base, "dotdot-escape")); err != nil {
		t.Fatal(err)
	}
	got, err := EvalExisting(filepath.Join(base, "dotdot-escape"))
	if err != nil {
		t.Fatalf("EvalExisting(dotdot-escape): %v", err)
	}
	if want := filepath.Join(realOutside, "missing"); got != want {
		t.Errorf("EvalExisting(dotdot-escape) = %q, want %q", got, want)
	}

	// Traversing ".." past a missing component cannot pretend to land back in base.
	missingDotDot := outside + string(filepath.Separator) + filepath.FromSlash("nonexistent/../ok")
	if err := Symlink(missingDotDot, filepath.Join(base, "missing-dotdot")); err != nil {
		t.Fatal(err)
	}
	if _, err := EvalExisting(filepath.Join(base, "missing-dotdot")); err == nil {
		t.Error("EvalExisting(missing-dotdot) succeeded, want error")
	}

	// Traversing through a regular file via a symlink must fail.
	if err := AtomicWrite(filepath.Join(base, "plain"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join("plain", "child"), filepath.Join(base, "through-file")); err != nil {
		t.Fatal(err)
	}
	if _, err := EvalExisting(filepath.Join(base, "through-file")); err == nil {
		t.Error("EvalExisting(through-file) succeeded, want error")
	}
}

func TestEvalExisting_relativeRootAndTrailingSlash(t *testing.T) {
	work := t.TempDir()
	if err := EnsureDir(filepath.Join(work, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(filepath.Join(work, "plain"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	cases := map[string]struct {
		in   string
		want string
	}{
		"empty":                   {in: "", want: "."},
		"relative existing":       {in: "sub", want: "sub"},
		"relative trailing slash": {in: "sub/", want: "sub"},
		"relative missing tail":   {in: filepath.Join("sub", "missing", "f.txt"), want: filepath.Join("sub", "missing", "f.txt")},
		"missing trailing slash":  {in: "sub/missing/", want: filepath.Join("sub", "missing")},
		"dot missing":             {in: "./missing", want: "missing"},
		"parent climb missing":    {in: "../zordon-missing-probe", want: filepath.Join("..", "zordon-missing-probe")},
		"double parent missing":   {in: "../../zordon-missing-probe", want: filepath.Join("..", "..", "zordon-missing-probe")},
		"interior climb":          {in: "sub/../missing", want: "missing"},
		"above root":              {in: "/../zordon-nonexistent-probe", want: "/zordon-nonexistent-probe"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := EvalExisting(c.in)
			if err != nil {
				t.Fatalf("EvalExisting(%q): %v", c.in, err)
			}
			if got != c.want {
				t.Errorf("EvalExisting(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}

	if _, err := EvalExisting(filepath.Join(work, "plain", "child")); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("EvalExisting(plain/child) = %v, want ENOTDIR", err)
	}
	if _, err := EvalExisting(filepath.Join(work, "plain") + string(filepath.Separator)); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("EvalExisting(plain/) = %v, want ENOTDIR", err)
	}

	locked := filepath.Join(work, "locked")
	if err := EnsureDir(locked); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	if os.Geteuid() != 0 {
		if _, err := EvalExisting(filepath.Join(locked, "missing")); !errors.Is(err, os.ErrPermission) {
			t.Errorf("EvalExisting(locked/missing) = %v, want os.ErrPermission", err)
		}
	}
}

func TestEvalExisting_emptySymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	if err := AtomicWrite(filepath.Join(dir, "existing"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "empty-link")
	if err := os.Symlink("", link); err != nil {
		// Linux kernels reject empty symlink targets at creation time.
		return
	}

	cases := map[string]string{
		"direct":        link,
		"missing child": filepath.Join(link, "missing"),
		"existing file": filepath.Join(link, "existing"),
	}
	for hint, target := range cases {
		t.Run(hint, func(t *testing.T) {
			if got, err := EvalExisting(target); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("EvalExisting(%q) = (%q, %v), want os.ErrNotExist", target, got, err)
			}
		})
	}
}

func TestStepParent(t *testing.T) {
	cases := map[string]struct {
		cur  string
		want string
	}{
		"empty":         {cur: "", want: ".."},
		"dot":           {cur: ".", want: ".."},
		"dotdot":        {cur: "..", want: filepath.Join("..", "..")},
		"nested dotdot": {cur: filepath.Join("..", ".."), want: filepath.Join("..", "..", "..")},
		"relative pair": {cur: filepath.Join("a", "b"), want: "a"},
		"single seg":    {cur: "a", want: "."},
		"root":          {cur: string(filepath.Separator), want: string(filepath.Separator)},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := stepParent(c.cur); got != c.want {
				t.Errorf("stepParent(%q) = %q, want %q", c.cur, got, c.want)
			}
		})
	}
}
