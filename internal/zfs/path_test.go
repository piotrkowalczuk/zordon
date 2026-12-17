package zfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPathBuilder_Build_unconfinedHomeAndRelative(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	base := filepath.Join(t.TempDir(), "project")
	b := NewPathBuilder(base, UserPath())

	cases := map[string]struct {
		raw  string
		want string
	}{
		"tilde root":     {raw: "~", want: filepath.Clean(home)},
		"tilde subdir":   {raw: "  ~/repos/api  ", want: filepath.Join(home, "repos", "api")},
		"sibling climb":  {raw: "../shared-lib", want: filepath.Join(filepath.Dir(base), "shared-lib")},
		"relative child": {raw: "src/api", want: filepath.Join(base, "src", "api")},
		"absolute path":  {raw: "/tmp/custom", want: filepath.FromSlash("/tmp/custom")},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := b.Build(c.raw)
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
			if got.String() != c.want {
				t.Errorf("Build(%q) = %q, want %q", c.raw, got.String(), c.want)
			}
		})
	}
}

func TestPathBuilder_Build_confinedWorkspaceRules(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	realBase, err := EvalExisting(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "src", "app")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "docs"), filepath.Join(base, "docs-link")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(outside, filepath.Join(base, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(base, filepath.Join(base, "self")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "src", "app"), filepath.Join(base, "into-src")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenySubtree(filepath.Join(base, "src"), "service checkouts"),
		DenySubtree(filepath.Dir(base), "enclosing monorepo must be skipped"),
		DenyFile(filepath.Join(base, ".workspace"), "workspace marker"),
	)

	cases := map[string]struct {
		raw      string
		wantReal string
		wantErr  error
	}{
		"plain file":       {raw: "CLAUDE.md", wantReal: filepath.Join(realBase, "CLAUDE.md")},
		"interior climb":   {raw: "a/../CLAUDE.md", wantReal: filepath.Join(realBase, "CLAUDE.md")},
		"in-dir symlink":   {raw: "docs-link/README.md", wantReal: filepath.Join(realBase, "docs", "README.md")},
		"empty":            {raw: "", wantErr: ErrEmptyPath},
		"absolute":         {raw: filepath.Join(base, "CLAUDE.md"), wantErr: ErrAbsolutePath},
		"dot":              {raw: ".", wantErr: ErrPathEscape},
		"climb to base":    {raw: "a/..", wantErr: ErrPathEscape},
		"parent dir":       {raw: "..", wantErr: ErrPathEscape},
		"relative escape":  {raw: "../outside", wantErr: ErrPathEscape},
		"symlink escape":   {raw: "escape/secret.txt", wantErr: ErrPathEscape},
		"symlink to base":  {raw: "self", wantErr: ErrPathEscape},
		"denied subtree":   {raw: "src/app/LEAKED.md", wantErr: ErrDeniedPath},
		"symlink into src": {raw: "into-src/LEAKED.md", wantErr: ErrDeniedPath},
		"denied file":      {raw: ".workspace", wantErr: ErrDeniedPath},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := b.Build(c.raw)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Build(%q) = (%v, %v), want %v", c.raw, got, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
			if got.Real() != c.wantReal {
				t.Errorf("Build(%q).Real() = %q, want %q", c.raw, got.Real(), c.wantReal)
			}
		})
	}
}

func TestPathBuilder_Build_singleSegmentAndDenyNames(t *testing.T) {
	base := t.TempDir()
	b := NewPathBuilder(base, ConfinedChild(), DenyNames("main"))

	cases := map[string]struct {
		raw     string
		wantErr error
	}{
		"valid":           {raw: "feature"},
		"empty":           {raw: "", wantErr: ErrEmptyPath},
		"main denied":     {raw: "main", wantErr: ErrDeniedPath},
		"main mixed case": {raw: "Main", wantErr: ErrDeniedPath},
		"main upper case": {raw: "MAIN", wantErr: ErrDeniedPath},
		"dot":             {raw: ".", wantErr: ErrPathEscape},
		"dotdot":          {raw: "..", wantErr: ErrPathEscape},
		"nested slash":    {raw: "a/b", wantErr: ErrPathEscape},
		"interior climb":  {raw: "a/../b", wantErr: ErrPathEscape},
		"absolute":        {raw: "/etc", wantErr: ErrPathEscape},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := b.Build(c.raw)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Build(%q) = (%v, %v), want %v", c.raw, got, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
			if want := filepath.Join(base, c.raw); got.String() != want {
				t.Errorf("Build(%q) = %q, want %q", c.raw, got.String(), want)
			}
		})
	}
}

func TestPathBuilder_Build_customStrategyAndWith(t *testing.T) {
	base := t.TempDir()
	var seenBase, seenPath string
	lower := PathStrategyFunc(func(d *PathDraft) error {
		seenBase = d.Base()
		seenPath = d.Path()
		d.SetRaw(strings.ToLower(d.Raw()))
		return nil
	})
	var seenReal, seenRealBase string
	inspect := PathStrategyFunc(func(d *PathDraft) error {
		seenReal = d.Real()
		seenRealBase = d.RealBase()
		return nil
	})
	b := NewPathBuilder(base, TrimSpace()).With(lower, RequireNonEmpty(), Confine(), inspect)

	got, err := b.Build("  README.MD  ")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if want := filepath.Join(base, "readme.md"); got.String() != want {
		t.Errorf("Build = %q, want %q", got.String(), want)
	}
	if seenBase != base {
		t.Errorf("d.Base() = %q, want %q", seenBase, base)
	}
	if want := filepath.Join(base, "README.MD"); seenPath != want {
		t.Errorf("d.Path() = %q, want %q", seenPath, want)
	}
	if seenReal != got.Real() || seenRealBase == "" {
		t.Errorf("d.Real()=%q (want %q), d.RealBase()=%q (want non-empty)", seenReal, got.Real(), seenRealBase)
	}
}

func TestPath_WriteAtomic_andRemoveTree_symlinks(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()

	realFile := filepath.Join(base, "real.txt")
	if err := AtomicWrite(realFile, []byte("old\n")); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(base, "link.txt")
	if err := Symlink(realFile, fileLink); err != nil {
		t.Fatal(err)
	}

	realDir := filepath.Join(base, "keepdir")
	if err := EnsureDir(realDir); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(filepath.Join(realDir, "inside.txt"), []byte("keep\n")); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(base, "aliasdir")
	if err := Symlink(realDir, dirLink); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(outside, filepath.Join(base, "evil")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(base, ConfinedRelative())

	// WriteAtomic writes through an in-base symlink without replacing it.
	p, err := b.Build("link.txt")
	if err != nil {
		t.Fatalf("Build(link.txt): %v", err)
	}
	if err := p.WriteAtomic([]byte("new\n")); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	if fi, err := os.Lstat(fileLink); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("WriteAtomic replaced the in-base symlink (err=%v)", err)
	}
	if got, err := p.Read(); err != nil || string(got) != "new\n" {
		t.Fatalf("Read() = (%q, %v), want %q", got, err, "new\n")
	}

	// RemoveTree on an in-base symlink unlinks the symlink without deleting its target.
	aliasPath, err := b.Build("aliasdir")
	if err != nil {
		t.Fatalf("Build(aliasdir): %v", err)
	}
	if err := aliasPath.RemoveTree(); err != nil {
		t.Fatalf("RemoveTree(aliasdir): %v", err)
	}
	if !Exists(filepath.Join(realDir, "inside.txt")) {
		t.Fatal("RemoveTree on in-base symlink deleted target dir")
	}

	// Escaping symlink is rejected at Build time.
	if _, err := b.Build("evil"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("Build(evil) = %v, want ErrPathEscape", err)
	}
}

func TestConfine_panicsWithoutBase(t *testing.T) {
	assertPanics(t, "NewPathBuilder(\"\", Confine())", func() {
		_ = NewPathBuilder("", Confine())
	})
}

func TestPath_zeroPanics(t *testing.T) {
	assertPanics(t, "(Path{}).String()", func() {
		_ = (Path{}).String()
	})
}

func TestPathStrategies_Apply_panicsOnNilStrategy(t *testing.T) {
	assertPanics(t, "PathStrategies{TrimSpace(), nil}.Apply", func() {
		_ = (PathStrategies{TrimSpace(), nil}).Apply(&PathDraft{})
	})
}

func TestPathBuilder_Check_relativeBase(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	t.Chdir(work)

	relRoot := filepath.Join(".zordon", "mod", "github.com", "acme", "y@c2")
	sibling := filepath.Join(".zordon", "mod", "github.com", "acme", "other@c1")
	if err := EnsureDir(relRoot); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(sibling); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(outside, filepath.Join(relRoot, "link")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(relRoot, Confine())
	cases := map[string]struct {
		path    string
		wantErr error
	}{
		"root itself":      {path: relRoot},
		"child inside":     {path: filepath.Join(relRoot, "Alphasfile")},
		"abs child inside": {path: filepath.Join(work, relRoot, "sub", "Alphasfile")},
		"sibling checkout": {path: filepath.Join(sibling, "secret"), wantErr: ErrPathEscape},
		"unrelated rel":    {path: filepath.Join("etc", "passwd"), wantErr: ErrPathEscape},
		"symlink escape":   {path: filepath.Join(relRoot, "link", "secret"), wantErr: ErrPathEscape},
		"parent mod file":  {path: filepath.Join(".zordon", "mod", "github.com", "acme", "zordon.mod"), wantErr: ErrPathEscape},
		"empty":            {path: "", wantErr: ErrPathEscape},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := b.Check(c.path)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Check(%q) = %v, want %v", c.path, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check(%q): %v", c.path, err)
			}
		})
	}
}

func TestPathBuilder_Build_emptyPartsDoNotBecomeAbsolute(t *testing.T) {
	base := t.TempDir()
	b := NewPathBuilder(base, UserPath())

	if got, err := b.Build("", ""); !errors.Is(err, ErrEmptyPath) {
		t.Errorf("Build(\"\", \"\") = (%v, %v), want ErrEmptyPath", got, err)
	}
	got, err := b.Build("", "foo")
	if err != nil {
		t.Fatalf("Build(\"\", \"foo\"): %v", err)
	}
	if want := filepath.Join(base, "foo"); got.String() != want {
		t.Errorf("Build(\"\", \"foo\") = %q, want %q", got.String(), want)
	}
	if _, err := b.Build("", "/etc/passwd"); !errors.Is(err, ErrAbsolutePath) {
		t.Errorf("Build(\"\", \"/etc/passwd\") = %v, want ErrAbsolutePath", err)
	}
}

func TestPathBuilder_Build_relativeBaseMixedDenyAndSymlink(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	if err := EnsureDir(filepath.Join("ws", "docs")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join("ws", "src", "app")); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing to an absolute path inside the relative base.
	if err := Symlink(filepath.Join(work, "ws", "docs"), filepath.Join("ws", "abs-in-ws")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		"ws",
		ConfinedRelative(),
		DenySubtree(filepath.Join(work, "ws", "src"), "abs deny subtree"),
		DenyFile(filepath.Join(work, "ws", ".workspace"), "abs deny file"),
	)

	if _, err := b.Build("abs-in-ws/README.md"); err != nil {
		t.Fatalf("Build(abs-in-ws/README.md) with relative base failed: %v", err)
	}
	if _, err := b.Build("src/app/LEAKED.md"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(src/app/LEAKED.md) = %v, want ErrDeniedPath", err)
	}
	if _, err := b.Build(".workspace"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(.workspace) = %v, want ErrDeniedPath", err)
	}

	// Mirror: absolute base with relative DenySubtree / DenyFile.
	absB := NewPathBuilder(
		filepath.Join(work, "ws"),
		ConfinedRelative(),
		DenySubtree(filepath.Join("ws", "src"), "rel deny subtree"),
		DenyFile(filepath.Join("ws", ".workspace"), "rel deny file"),
	)
	if _, err := absB.Build("src/app/LEAKED.md"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("absB.Build(src/app/LEAKED.md) = %v, want ErrDeniedPath", err)
	}
	if _, err := absB.Build(".workspace"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("absB.Build(.workspace) = %v, want ErrDeniedPath", err)
	}
}

func TestPathBuilder_Build_danglingSymlinksAndReservedAlias(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()

	if err := EnsureDir(filepath.Join(base, "src", "app")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "main")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(outside, "missing.txt"), filepath.Join(base, "dangling-out.txt")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "src", "app", "new.md"), filepath.Join(base, "dangling-src.md")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("main", filepath.Join(base, "alias-main")); err != nil {
		t.Fatal(err)
	}

	fileB := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenySubtree(filepath.Join(base, "src"), "service checkouts"),
	)
	if _, err := fileB.Build("dangling-out.txt"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("Build(dangling-out.txt) = %v, want ErrPathEscape", err)
	}
	if _, err := fileB.Build("dangling-src.md"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(dangling-src.md) = %v, want ErrDeniedPath", err)
	}

	childB := NewPathBuilder(base, ConfinedChild(), DenyNames("main"))
	if _, err := childB.Build("alias-main"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(alias-main) = %v, want ErrDeniedPath", err)
	}
}

func TestPathBuilder_Build_denyNamesOrderIndependent(t *testing.T) {
	base := t.TempDir()
	if err := EnsureDir(filepath.Join(base, "main")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("main", filepath.Join(base, "alias-main")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("MAIN", filepath.Join(base, "alias-upper")); err != nil {
		t.Fatal(err)
	}

	// DenyNames placed before Confine must still evaluate symlinks.
	b := NewPathBuilder(base, DenyNames("main"), ConfinedChild())
	for _, name := range []string{"alias-main", "alias-upper"} {
		if _, err := b.Build(name); !errors.Is(err, ErrDeniedPath) {
			t.Errorf("Build(%q) = %v, want ErrDeniedPath", name, err)
		}
	}
}

func TestPathBuilder_Build_directChildRejectsNestedAndDotDotSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := EnsureDir(filepath.Join(outside, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "main", "var")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "other", "sub")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join("main", "var"), filepath.Join(base, "into-main-sub")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join("MAIN", "missing-sub"), filepath.Join(base, "into-upper-main-sub")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join("other", "sub"), filepath.Join(base, "into-other-sub")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(outside, "sub"), filepath.Join(base, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.FromSlash("outlink/../missing"), filepath.Join(base, "dotdot-escape")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("other", filepath.Join(base, "sibling-alias")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(base, ConfinedChild(), DenyNames("main"))

	if _, err := b.Build("feature"); err != nil {
		t.Fatalf("Build(feature): %v", err)
	}
	if _, err := b.Build("sibling-alias"); err != nil {
		t.Fatalf("Build(sibling-alias): %v", err)
	}
	for _, name := range []string{"into-main-sub", "into-upper-main-sub", "into-other-sub", "dotdot-escape"} {
		if _, err := b.Build(name); !errors.Is(err, ErrPathEscape) {
			t.Errorf("Build(%q) = %v, want ErrPathEscape", name, err)
		}
	}
}

func TestDirectChild_panicsWithoutBase(t *testing.T) {
	assertPanics(t, "NewPathBuilder(\"\", DirectChild())", func() {
		_ = NewPathBuilder("", DirectChild())
	})
}

func TestStrictDescendant_panicsWithoutBase(t *testing.T) {
	assertPanics(t, "NewPathBuilder(\"\", StrictDescendant())", func() {
		_ = NewPathBuilder("", StrictDescendant())
	})
}

func TestConfinedRelative_panicsWithWhitespaceBase(t *testing.T) {
	assertPanics(t, "NewPathBuilder(\"  \", ConfinedRelative())", func() {
		_ = NewPathBuilder("  ", ConfinedRelative())
	})
}

func TestPathBuilder_With_panicsWithoutBase(t *testing.T) {
	b := NewPathBuilder("", TrimSpace())
	assertPanics(t, "With(ConfinedChild()) without base", func() {
		_ = b.With(ConfinedChild())
	})
}

func TestNewPathBuilder_panicsOnNilStrategy(t *testing.T) {
	base := t.TempDir()
	assertPanics(t, "direct nil strategy", func() {
		_ = NewPathBuilder(base, nil)
	})
	assertPanics(t, "nested nil strategy", func() {
		_ = NewPathBuilder(base, PathStrategies{TrimSpace(), nil})
	})
}

func TestPathBuilder_With_panicsOnNilStrategy(t *testing.T) {
	b := NewPathBuilder(t.TempDir(), TrimSpace())
	assertPanics(t, "With direct nil", func() {
		_ = b.With(nil)
	})
	assertPanics(t, "With nested nil", func() {
		_ = b.With(PathStrategies{Confine(), nil})
	})
}

func TestDenySubtree_panicsOnEmptyDir(t *testing.T) {
	assertPanics(t, "DenySubtree empty", func() {
		_ = DenySubtree("", "empty")
	})
	assertPanics(t, "DenySubtree whitespace", func() {
		_ = DenySubtree("   ", "whitespace")
	})
}

func TestDenyFile_panicsOnEmptyPath(t *testing.T) {
	assertPanics(t, "DenyFile empty", func() {
		_ = DenyFile("", "empty")
	})
	assertPanics(t, "DenyFile whitespace", func() {
		_ = DenyFile("  ", "whitespace")
	})
}

func TestNewPathBuilder_panicsWhenSanitizerFollowsValidator(t *testing.T) {
	base := t.TempDir()
	assertPanics(t, "Confine then ExpandHome", func() {
		_ = NewPathBuilder(base, Confine(), ExpandHome())
	})
	assertPanics(t, "Confine then TrimSpace", func() {
		_ = NewPathBuilder(base, Confine(), TrimSpace())
	})
	assertPanics(t, "ConfinedRelative then nested UserPath", func() {
		_ = NewPathBuilder(base, ConfinedRelative(), UserPath())
	})
}

func TestPathBuilder_With_panicsWhenSanitizerFollowsValidator(t *testing.T) {
	base := t.TempDir()
	assertPanics(t, "Confine.With(TrimSpace)", func() {
		_ = NewPathBuilder(base, Confine()).With(TrimSpace())
	})
	assertPanics(t, "DenyNames.With(ExpandHome)", func() {
		_ = NewPathBuilder(base, DenyNames("main")).With(ExpandHome())
	})
}

func TestPathDraft_SetRaw_panicsAfterValidation(t *testing.T) {
	base := t.TempDir()
	mutate := PathStrategyFunc(func(d *PathDraft) error {
		d.SetRaw("escaped")
		return nil
	})
	b := NewPathBuilder(base, Confine(), mutate)
	assertPanics(t, "custom SetRaw after Confine", func() {
		_, _ = b.Build("ok")
	})

	customValidator := PathStrategyFunc(func(d *PathDraft) error {
		d.MarkValidated()
		return nil
	})
	b2 := NewPathBuilder(base, customValidator, TrimSpace())
	assertPanics(t, "TrimSpace after custom MarkValidated", func() {
		_, _ = b2.Build("  ok  ")
	})
}

func TestNewPathBuilder_immutabilityOfNestedStrategies(t *testing.T) {
	base := t.TempDir()
	rules := PathStrategies{ConfinedRelative()}
	b := NewPathBuilder(base, rules)
	rules[0] = ExpandHome()

	if _, err := b.Build("../escape"); !errors.Is(err, ErrPathEscape) {
		t.Errorf("Build(../escape) = %v, want ErrPathEscape after mutating caller slice", err)
	}
}

func TestDenySubtree_caseFoldingAndSymlinks(t *testing.T) {
	base := t.TempDir()
	if err := EnsureDir(filepath.Join(base, "src", "app")); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(filepath.Join(base, "src", "app", "existing.md"), []byte("keep\n")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join("SRC", "app"), filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenySubtree(filepath.Join(base, "src"), "service checkouts"),
		DenySubtree(filepath.Join(base, "missingdir"), "future reserved dir"),
		DenySubtree(strings.ToUpper(filepath.Dir(base)), "enclosing dir case variant must be skipped"),
	)

	cases := map[string]struct {
		raw     string
		wantErr error
	}{
		"uppercase subtree missing leaf":     {raw: "SRC/app/LEAKED.md", wantErr: ErrDeniedPath},
		"uppercase subtree existing leaf":    {raw: "SRC/APP/existing.md", wantErr: ErrDeniedPath},
		"mixed case climb back into subtree": {raw: "src/../SRC/x", wantErr: ErrDeniedPath},
		"symlink to uppercase subtree":       {raw: "alias/x.md", wantErr: ErrDeniedPath},
		"exact uppercase subtree root":       {raw: "SRC", wantErr: ErrDeniedPath},
		"non-existing denied dir exact":      {raw: "missingdir/file.txt", wantErr: ErrDeniedPath},
		"non-existing denied dir uppercase":  {raw: "MISSINGDIR/file.txt", wantErr: ErrDeniedPath},
		"prefix impostor file":               {raw: "srcnotes.md"},
		"prefix impostor dir":                {raw: "SRC_other/x"},
		"non-existing prefix impostor":       {raw: "MISSINGDIR_other/x"},
		"unrelated allowed file":             {raw: "docs/README.md"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := b.Build(c.raw)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Build(%q) = %v, want %v", c.raw, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
		})
	}
}

func TestDenyFile_caseFoldingAndHardlink(t *testing.T) {
	base := t.TempDir()
	wsMarker := filepath.Join(base, ".workspace")
	if err := AtomicWrite(wsMarker, []byte("marker\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(wsMarker, filepath.Join(base, "hl-workspace")); err != nil {
		t.Fatalf("os.Link: %v", err)
	}
	if err := Symlink(".WORKSPACE", filepath.Join(base, "sym-workspace")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenyFile(wsMarker, "workspace marker"),
		DenyFile(filepath.Join(base, "zordon.lock"), "future lock"),
	)

	cases := map[string]struct {
		raw     string
		wantErr error
	}{
		"exact existing":           {raw: ".workspace", wantErr: ErrDeniedPath},
		"uppercase existing":       {raw: ".WORKSPACE", wantErr: ErrDeniedPath},
		"mixed case existing":      {raw: ".WorkSpace", wantErr: ErrDeniedPath},
		"hardlink to denied file":  {raw: "hl-workspace", wantErr: ErrDeniedPath},
		"symlink to uppercase":     {raw: "sym-workspace", wantErr: ErrDeniedPath},
		"exact non-existing":       {raw: "zordon.lock", wantErr: ErrDeniedPath},
		"uppercase non-existing":   {raw: "ZORDON.LOCK", wantErr: ErrDeniedPath},
		"prefix impostor existing": {raw: ".workspace.bak"},
		"prefix impostor missing":  {raw: "zordon.lock.tmp"},
		"unrelated file":           {raw: "notes.md"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := b.Build(c.raw)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Build(%q) = %v, want %v", c.raw, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
		})
	}
}

func TestDenySubtree_unicodeSameFile(t *testing.T) {
	base := t.TempDir()
	nfcDir := filepath.Join(base, "caf\u00e9")
	nfdName := "cafe\u0301"
	nfdDir := filepath.Join(base, nfdName)
	if err := EnsureDir(nfcDir); err != nil {
		t.Fatal(err)
	}
	nfcMarker := filepath.Join(nfcDir, "marker")
	if err := AtomicWrite(nfcMarker, []byte("x\n")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenySubtree(filepath.Join(nfcDir, "sub"), "nested unicode"),
		DenyFile(nfcMarker, "unicode file"),
		DenyFile(filepath.Join(nfcDir, "future.lock"), "future unicode file"),
	)

	nfcFI, err := os.Lstat(nfcDir)
	if err != nil {
		t.Fatal(err)
	}
	nfdFI, nfdErr := os.Lstat(nfdDir)
	if nfdErr == nil && os.SameFile(nfcFI, nfdFI) {
		for _, denied := range []string{
			filepath.Join(nfdName, "SUB", "leaked.md"),
			filepath.Join(nfdName, "marker"),
			filepath.Join(nfdName, "FUTURE.LOCK"),
		} {
			if _, err := b.Build(denied); !errors.Is(err, ErrDeniedPath) {
				t.Errorf("Build(%q) = %v, want ErrDeniedPath on normalization-aliasing fs", denied, err)
			}
		}
	}
	if _, err := b.Build(filepath.Join(nfdName, "other.txt")); err != nil {
		t.Errorf("Build(%q): %v", filepath.Join(nfdName, "other.txt"), err)
	}
}

func TestWithinFold(t *testing.T) {
	cases := map[string]struct {
		base   string
		target string
		want   bool
	}{
		"exact":           {base: "/a/b", target: "/a/b", want: true},
		"case child":      {base: "/a/b", target: "/A/B/c", want: true},
		"prefix impostor": {base: "/a/b", target: "/a/bc", want: false},
		"shorter target":  {base: "/a/b", target: "/a", want: false},
		"root encloses":   {base: "/", target: "/a/b", want: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := withinFold(filepath.FromSlash(c.base), filepath.FromSlash(c.target)); got != c.want {
				t.Errorf("withinFold(%q, %q) = %v, want %v", c.base, c.target, got, c.want)
			}
		})
	}
}

func TestPathBuilder_Base_trimmedCleanedAndAbsolutized(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	b := NewPathBuilder("  ws/sub/..  ")
	if !filepath.IsAbs(b.Base()) {
		t.Fatalf("Base() = %q, want absolute path", b.Base())
	}
	gotReal, err := EvalExisting(b.Base())
	if err != nil {
		t.Fatal(err)
	}
	wantReal, err := EvalExisting(filepath.Join(work, "ws"))
	if err != nil {
		t.Fatal(err)
	}
	if gotReal != wantReal {
		t.Errorf("Base() resolved = %q, want %q", gotReal, wantReal)
	}
	if empty := NewPathBuilder("   ").Base(); empty != "" {
		t.Errorf("NewPathBuilder(\"   \").Base() = %q, want empty", empty)
	}
}

func TestPathBuilder_Build_relativeBaseSurvivesChdir(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()
	t.Chdir(work)

	if err := EnsureDir(filepath.Join("ws", "src")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		"ws",
		ConfinedRelative(),
		DenySubtree(filepath.Join("ws", "src"), "src tree"),
		DenyFile(filepath.Join("ws", ".workspace"), "marker"),
	)

	filePath, err := b.Build("note.txt")
	if err != nil {
		t.Fatalf("Build(note.txt): %v", err)
	}
	dirPath, err := b.Build("sub", "dir")
	if err != nil {
		t.Fatalf("Build(sub, dir): %v", err)
	}
	sharedDirPath, err := b.Build("shared")
	if err != nil {
		t.Fatalf("Build(shared): %v", err)
	}
	keepModePath, err := b.Build("cfg.txt")
	if err != nil {
		t.Fatalf("Build(cfg.txt): %v", err)
	}

	// Move cwd away; every Path method and subsequent Build must still target work/ws.
	t.Chdir(other)

	if !filePath.Missing() || filePath.Exists() {
		t.Fatalf("before write: Missing()=%v Exists()=%v, want true/false", filePath.Missing(), filePath.Exists())
	}
	if err := filePath.WriteAtomic([]byte("hello\n")); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	if filePath.Missing() || !filePath.Exists() {
		t.Fatalf("after write: Missing()=%v Exists()=%v, want false/true", filePath.Missing(), filePath.Exists())
	}
	fi, err := filePath.Stat()
	if err != nil || fi.Size() != 6 {
		t.Fatalf("Stat() = (%v, %v), want size 6", fi, err)
	}
	got, err := filePath.Read()
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("Read() = (%q, %v), want %q", got, err, "hello\n")
	}

	if err := dirPath.EnsureDir(); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	childInDir, err := b.Build("sub", "dir", "item.txt")
	if err != nil {
		t.Fatalf("Build(sub/dir/item.txt): %v", err)
	}
	if err := childInDir.WriteAtomic([]byte("item\n")); err != nil {
		t.Fatalf("WriteAtomic(item): %v", err)
	}
	entries, err := dirPath.ReadDir()
	if err != nil || len(entries) != 1 || entries[0].Name() != "item.txt" {
		t.Fatalf("ReadDir() = (%v, %v), want [item.txt]", entries, err)
	}

	if err := sharedDirPath.EnsureSharedDir(); err != nil {
		t.Fatalf("EnsureSharedDir: %v", err)
	}
	if sfi, err := sharedDirPath.Stat(); err != nil || !sfi.IsDir() {
		t.Fatalf("sharedDirPath.Stat() = (%v, %v), want dir", sfi, err)
	}

	if err := keepModePath.WriteAtomic([]byte("v1\n")); err != nil {
		t.Fatalf("WriteAtomic(cfg): %v", err)
	}
	if err := os.Chmod(keepModePath.String(), 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if err := keepModePath.WriteAtomicKeepingMode([]byte("v2\n")); err != nil {
		t.Fatalf("WriteAtomicKeepingMode: %v", err)
	}
	if kfi, err := keepModePath.Stat(); err != nil || kfi.Mode().Perm() != 0o644 {
		t.Fatalf("WriteAtomicKeepingMode mode = (%v, %v), want 0644", kfi, err)
	}

	if err := dirPath.RemoveTree(); err != nil {
		t.Fatalf("RemoveTree: %v", err)
	}
	if dirPath.Exists() {
		t.Fatal("dirPath still exists after RemoveTree")
	}

	if _, err := b.Build("SRC/leaked.md"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(SRC/leaked.md) after Chdir = %v, want ErrDeniedPath", err)
	}
	if _, err := b.Build(".WORKSPACE"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("Build(.WORKSPACE) after Chdir = %v, want ErrDeniedPath", err)
	}

	// Verify nothing leaked into the new cwd and files landed in work/ws.
	if !Exists(filepath.Join(work, "ws", "note.txt")) {
		t.Fatal("note.txt did not land in original work/ws")
	}
	if otherEntries, err := ReadDir(other); err != nil || len(otherEntries) != 0 {
		t.Fatalf("other cwd polluted: entries=%v err=%v", otherEntries, err)
	}
}

func TestPathBuilder_Check_strictDescendantDirectChildDenyNames(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := EnsureDir(filepath.Join(base, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "main")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(base, filepath.Join(base, "self")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "sub", "deep"), filepath.Join(base, "to-deep")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("main", filepath.Join(base, "alias-main")); err != nil {
		t.Fatal(err)
	}

	strictB := NewPathBuilder(base, Confine(), StrictDescendant())
	if _, err := strictB.Check(base); !errors.Is(err, ErrPathEscape) {
		t.Errorf("StrictDescendant.Check(base) = %v, want ErrPathEscape", err)
	}
	if _, err := strictB.Check(filepath.Join(base, "self")); !errors.Is(err, ErrPathEscape) {
		t.Errorf("StrictDescendant.Check(self) = %v, want ErrPathEscape", err)
	}
	if _, err := strictB.Check(filepath.Join(base, "sub", "deep")); err != nil {
		t.Errorf("StrictDescendant.Check(sub/deep): %v", err)
	}

	childB := NewPathBuilder(base, Confine(), DirectChild(), DenyNames("main"))
	cases := map[string]struct {
		path    string
		wantErr error
	}{
		"valid direct child": {path: filepath.Join(base, "feature")},
		"base rejected":      {path: base, wantErr: ErrPathEscape},
		"nested rejected":    {path: filepath.Join(base, "sub", "deep"), wantErr: ErrPathEscape},
		"symlink to nested":  {path: filepath.Join(base, "to-deep"), wantErr: ErrPathEscape},
		"outside rejected":   {path: filepath.Join(outside, "x"), wantErr: ErrPathEscape},
		"denied exact":       {path: filepath.Join(base, "main"), wantErr: ErrDeniedPath},
		"denied uppercase":   {path: filepath.Join(base, "MAIN"), wantErr: ErrDeniedPath},
		"denied symlink":     {path: filepath.Join(base, "alias-main"), wantErr: ErrDeniedPath},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := childB.Check(c.path)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Check(%q) = %v, want %v", c.path, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check(%q): %v", c.path, err)
			}
		})
	}

	// TrimSpace + Check exercises recompute's !joinBase branch for relative, absolute, and empty inputs.
	t.Chdir(base)
	trimB := NewPathBuilder(base, TrimSpace(), Confine())
	if _, err := trimB.Check("  sub/file.txt  "); err != nil {
		t.Errorf("Check(padded relative): %v", err)
	}
	if _, err := trimB.Check("  " + filepath.Join(base, "file.txt") + "  "); err != nil {
		t.Errorf("Check(padded absolute): %v", err)
	}
	if _, err := trimB.Check("   "); !errors.Is(err, ErrPathEscape) {
		t.Errorf("Check(whitespace) = %v, want ErrPathEscape", err)
	}
}

func TestPathBuilder_Check_panicsOnBuildOnlyStrategies(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "child")

	assertPanics(t, "Check with RequireRelative", func() {
		_, _ = NewPathBuilder(base, RequireRelative()).Check(target)
	})
	assertPanics(t, "Check with SingleSegment", func() {
		_, _ = NewPathBuilder(base, SingleSegment()).Check(target)
	})
	assertPanics(t, "Check with ConfinedRelative", func() {
		_, _ = NewPathBuilder(base, ConfinedRelative()).Check(target)
	})
	assertPanics(t, "Check with ConfinedChild", func() {
		_, _ = NewPathBuilder(base, ConfinedChild()).Check(target)
	})
}

func TestPathBuilder_Build_filesystemErrors(t *testing.T) {
	base := t.TempDir()
	if err := AtomicWrite(filepath.Join(base, "plain"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	b := NewPathBuilder(base, ConfinedRelative())

	if _, err := b.Build("plain/child"); err == nil {
		t.Error("Build(plain/child) succeeded, want ENOTDIR error")
	}

	locked := filepath.Join(base, "locked")
	if err := EnsureDir(locked); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	if os.Geteuid() != 0 {
		if _, err := b.Build("locked/child"); err == nil {
			t.Error("Build(locked/child) succeeded on chmod 000 dir, want EACCES error")
		}
	}
}

func TestAlignAnchors(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	b, tgt, err := alignAnchors("relbase", filepath.Join(work, "relbase", "f"))
	if err != nil {
		t.Fatalf("alignAnchors(rel, abs): %v", err)
	}
	if !filepath.IsAbs(b) || !filepath.IsAbs(tgt) {
		t.Errorf("alignAnchors(rel, abs) = (%q, %q), want both abs", b, tgt)
	}

	b2, tgt2, err := alignAnchors(filepath.Join(work, "absbase"), filepath.Join("absbase", "f"))
	if err != nil {
		t.Fatalf("alignAnchors(abs, rel): %v", err)
	}
	if !filepath.IsAbs(b2) || !filepath.IsAbs(tgt2) {
		t.Errorf("alignAnchors(abs, rel) = (%q, %q), want both abs", b2, tgt2)
	}
}

func TestPathBuilder_Check_preservesUncleanedSymlinkDotDot(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	realBase, err := EvalExisting(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(outside, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(filepath.Join(outside, "existing-pwn"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(base, "src", "app")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(outside, "sub"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "sub"), filepath.Join(base, "inbase-link")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(base, "src", "app"), filepath.Join(base, "into-src")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(base, Confine(), DenySubtree(filepath.Join(base, "src"), "service checkouts"))
	sep := string(filepath.Separator)

	for hint, raw := range map[string]string{
		"abs missing escape":  base + sep + filepath.FromSlash("link/../pwn"),
		"abs existing escape": base + sep + filepath.FromSlash("link/../existing-pwn"),
	} {
		t.Run(hint, func(t *testing.T) {
			if got, err := b.Check(raw); !errors.Is(err, ErrPathEscape) {
				t.Fatalf("Check(%q) = (%v, %v), want ErrPathEscape", raw, got, err)
			}
		})
	}

	absDenied := base + sep + filepath.FromSlash("into-src/../leaked")
	if got, err := b.Check(absDenied); !errors.Is(err, ErrDeniedPath) {
		t.Fatalf("Check(%q) = (%v, %v), want ErrDeniedPath", absDenied, got, err)
	}

	absInBase := base + sep + filepath.FromSlash("inbase-link/../ok")
	got, err := b.Check(absInBase)
	if err != nil {
		t.Fatalf("Check(%q): %v", absInBase, err)
	}
	if want := filepath.Join(base, "ok"); got.String() != want {
		t.Errorf("Check(%q).String() = %q, want %q", absInBase, got.String(), want)
	}
	if want := filepath.Join(realBase, "ok"); got.Real() != want {
		t.Errorf("Check(%q).Real() = %q, want %q", absInBase, got.Real(), want)
	}

	t.Chdir(base)
	for hint, raw := range map[string]string{
		"rel missing escape":  filepath.FromSlash("link/../pwn"),
		"rel existing escape": filepath.FromSlash("link/../existing-pwn"),
	} {
		t.Run(hint, func(t *testing.T) {
			if got, err := b.Check(raw); !errors.Is(err, ErrPathEscape) {
				t.Fatalf("Check(%q) = (%v, %v), want ErrPathEscape", raw, got, err)
			}
		})
	}

	relDenied := filepath.FromSlash("into-src/../leaked")
	if got, err := b.Check(relDenied); !errors.Is(err, ErrDeniedPath) {
		t.Fatalf("Check(%q) = (%v, %v), want ErrDeniedPath", relDenied, got, err)
	}

	relInBase := filepath.FromSlash("inbase-link/../ok")
	gotRel, err := b.Check(relInBase)
	if err != nil {
		t.Fatalf("Check(%q): %v", relInBase, err)
	}
	if want := filepath.Join(base, "ok"); gotRel.String() != want {
		t.Errorf("Check(%q).String() = %q, want %q", relInBase, gotRel.String(), want)
	}
	if want := filepath.Join(realBase, "ok"); gotRel.Real() != want {
		t.Errorf("Check(%q).Real() = %q, want %q", relInBase, gotRel.Real(), want)
	}
}

func TestPathBuilder_Check_sanitizersAndAbsErrors(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := EnsureDir(filepath.Join(outside, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(filepath.Join(outside, "sub"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}

	t.Run("trim space and expand home inside base", func(t *testing.T) {
		t.Setenv("HOME", base)
		b := NewPathBuilder(base, TrimSpace(), ExpandHome(), Confine())

		gotTrim, err := b.Check("  " + filepath.Join(base, "ok") + "  ")
		if err != nil {
			t.Fatalf("Check(padded abs): %v", err)
		}
		if want := filepath.Join(base, "ok"); gotTrim.String() != want {
			t.Errorf("Check(padded abs) = %q, want %q", gotTrim.String(), want)
		}

		gotHome, err := b.Check("  ~/sub/ok  ")
		if err != nil {
			t.Fatalf("Check(~/sub/ok): %v", err)
		}
		if want := filepath.Join(base, "sub", "ok"); gotHome.String() != want {
			t.Errorf("Check(~/sub/ok) = %q, want %q", gotHome.String(), want)
		}

		if _, err := b.Check("  ~/link/../pwn  "); !errors.Is(err, ErrPathEscape) {
			t.Errorf("Check(~/link/../pwn) = %v, want ErrPathEscape", err)
		}
	})

	t.Run("expand home outside base rejected", func(t *testing.T) {
		t.Setenv("HOME", outside)
		b := NewPathBuilder(base, ExpandHome(), Confine())
		if _, err := b.Check("~/secret"); !errors.Is(err, ErrPathEscape) {
			t.Errorf("Check(~/secret) = %v, want ErrPathEscape", err)
		}
	})

	t.Run("absErr propagates and clears after sanitizer", func(t *testing.T) {
		t.Setenv("HOME", base)
		gone := filepath.Join(t.TempDir(), "gone")
		if err := EnsureDir(gone); err != nil {
			t.Fatal(err)
		}
		t.Chdir(gone)
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
		// Only assert deleted-cwd Getwd failure if the OS actually fails Getwd here.
		if _, wdErr := os.Getwd(); wdErr != nil {
			if _, err := NewPathBuilder(base).Check("rel/path"); err == nil {
				t.Errorf("Check(rel/path) with deleted cwd succeeded, want error")
			}
			b := NewPathBuilder(base, TrimSpace(), ExpandHome(), Confine())
			got, err := b.Check("  ~/ok  ")
			if err != nil {
				t.Fatalf("Check(~/ok) after deleted cwd: %v", err)
			}
			if want := filepath.Join(base, "ok"); got.String() != want {
				t.Errorf("Check(~/ok) = %q, want %q", got.String(), want)
			}
		}

		// Also verify EnsureReal returns absErr directly even when no strategy clears it.
		sentinel := errors.New("getwd failed")
		d := &PathDraft{base: base, raw: "rel", path: "rel", unclean: "rel", absErr: sentinel}
		if err := d.EnsureReal(); !errors.Is(err, sentinel) {
			t.Errorf("EnsureReal() = %v, want %v", err, sentinel)
		}
	})
}

func TestDenyFile_rejectsChildPaths(t *testing.T) {
	base := t.TempDir()
	existingFile := filepath.Join(base, "existing.lock")
	if err := AtomicWrite(existingFile, []byte("1\n")); err != nil {
		t.Fatal(err)
	}
	existingDir := filepath.Join(base, "occupied.lock")
	if err := EnsureDir(existingDir); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("alpha.lock", filepath.Join(base, "sym-missing-lock")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink("occupied.lock", filepath.Join(base, "sym-occupied-lock")); err != nil {
		t.Fatal(err)
	}

	b := NewPathBuilder(
		base,
		ConfinedRelative(),
		DenyFile(filepath.Join(base, "alpha.lock"), "alpha lock"),
		DenyFile(filepath.Join(base, ".workspace"), "workspace marker"),
		DenyFile(filepath.Join(base, "Alphasfile"), "manifest"),
		DenyFile(existingFile, "existing lock"),
		DenyFile(existingDir, "occupied reserved file"),
	)

	cases := map[string]struct {
		raw     string
		wantErr error
	}{
		"missing file direct child":      {raw: "alpha.lock/pwn.txt", wantErr: ErrDeniedPath},
		"missing file uppercase child":   {raw: ".WORKSPACE/pwn.txt", wantErr: ErrDeniedPath},
		"missing file nested child":      {raw: "Alphasfile/nested/x", wantErr: ErrDeniedPath},
		"missing file uppercase nested":  {raw: "ALPHASFILE/nested/x", wantErr: ErrDeniedPath},
		"dangling symlink child":         {raw: "sym-missing-lock/pwn.txt", wantErr: ErrDeniedPath},
		"existing dir reserved child":    {raw: "occupied.lock/pwn.txt", wantErr: ErrDeniedPath},
		"existing dir uppercase nested":  {raw: "OCCUPIED.LOCK/nested/x", wantErr: ErrDeniedPath},
		"symlink to existing dir child":  {raw: "sym-occupied-lock/pwn.txt", wantErr: ErrDeniedPath},
		"existing regular file exact":    {raw: "existing.lock", wantErr: ErrDeniedPath},
		"existing regular file upper":    {raw: "EXISTING.LOCK", wantErr: ErrDeniedPath},
		"prefix impostor dot tmp":        {raw: "alpha.lock.tmp"},
		"prefix impostor underscore":     {raw: ".workspace_extra"},
		"prefix impostor underscore sub": {raw: ".workspace_extra/ok.txt"},
		"prefix impostor alphasfile sub": {raw: "Alphasfile.bak/ok.txt"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := b.Build(c.raw)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Build(%q) = %v, want %v", c.raw, err, c.wantErr)
				}
				if !strings.Contains(err.Error(), "targets ") {
					t.Errorf("Build(%q) error = %q, want \"targets \" message", c.raw, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("Build(%q): %v", c.raw, err)
			}
		})
	}

	// Traversing an existing regular file fails closed with ENOTDIR (or ErrDeniedPath
	// for a case variant on case-sensitive filesystems).
	if _, err := b.Build("existing.lock/pwn.txt"); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Build(existing.lock/pwn.txt) = %v, want ENOTDIR", err)
	}
	if _, err := b.Build("EXISTING.LOCK/pwn.txt"); !errors.Is(err, ErrDeniedPath) && !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Build(EXISTING.LOCK/pwn.txt) = %v, want ErrDeniedPath or ENOTDIR", err)
	}

	// Unlike DenySubtree, DenyFile never base-skips.
	baseDeny := NewPathBuilder(base, Confine(), DenyFile(base, "reserved"))
	if _, err := baseDeny.Check(base); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("DenyFile(base).Check(base) = %v, want ErrDeniedPath", err)
	}
	if _, err := baseDeny.Build("child.txt"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("DenyFile(base).Build(child.txt) = %v, want ErrDeniedPath", err)
	}
}

func TestPathStrategyFunc_nilPanicsEagerly(t *testing.T) {
	base := t.TempDir()
	var nilFn PathStrategyFunc

	assertPanicsWithPrefix(t, "NewPathBuilder(base, PathStrategyFunc(nil))", "zfs: ", func() {
		_ = NewPathBuilder(base, nilFn)
	})
	assertPanicsWithPrefix(t, "NewPathBuilder nested PathStrategyFunc(nil)", "zfs: ", func() {
		_ = NewPathBuilder(base, PathStrategies{TrimSpace(), nilFn})
	})
	assertPanicsWithPrefix(t, "With(PathStrategyFunc(nil))", "zfs: ", func() {
		_ = NewPathBuilder(base, TrimSpace()).With(nilFn)
	})
	assertPanicsWithPrefix(t, "With nested PathStrategyFunc(nil)", "zfs: ", func() {
		_ = NewPathBuilder(base, TrimSpace()).With(PathStrategies{Confine(), nilFn})
	})
	assertPanicsWithPrefix(t, "PathStrategies{PathStrategyFunc(nil)}.Apply", "zfs: ", func() {
		_ = (PathStrategies{nilFn}).Apply(&PathDraft{})
	})
	assertPanicsWithPrefix(t, "PathStrategyFunc(nil).Apply", "zfs: ", func() {
		_ = nilFn.Apply(&PathDraft{})
	})
}

func TestDenySubtree_selfSymlinkDoesNotDisableRule(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	if err := EnsureDir(ws); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(ws, filepath.Join(ws, "src")); err != nil {
		t.Fatal(err)
	}
	if err := Symlink(parent, filepath.Join(ws, "parent-link")); err != nil {
		t.Fatal(err)
	}

	bSelf := NewPathBuilder(ws, ConfinedRelative(), DenySubtree(filepath.Join(ws, "src"), "service checkouts"))
	for _, rel := range []string{"src/leaked.md", "CLAUDE.md"} {
		if _, err := bSelf.Build(rel); !errors.Is(err, ErrDeniedPath) {
			t.Errorf("self-symlink DenySubtree Build(%q) = %v, want ErrDeniedPath", rel, err)
		}
	}

	bAncestor := NewPathBuilder(ws, ConfinedRelative(), DenySubtree(filepath.Join(ws, "parent-link"), "corrupted dir"))
	if _, err := bAncestor.Build("CLAUDE.md"); !errors.Is(err, ErrDeniedPath) {
		t.Errorf("ancestor-symlink DenySubtree Build(CLAUDE.md) = %v, want ErrDeniedPath", err)
	}

	// Enclosing monorepo and dir == base still skip cleanly.
	bSkip := NewPathBuilder(
		ws,
		ConfinedRelative(),
		DenySubtree(parent, "enclosing monorepo"),
		DenySubtree(ws, "base itself"),
	)
	if _, err := bSkip.Build("CLAUDE.md"); err != nil {
		t.Errorf("enclosing/base DenySubtree Build(CLAUDE.md): %v", err)
	}
}

func TestPath_MkdirShared(t *testing.T) {
	base := t.TempDir()
	b := NewPathBuilder(base, ConfinedRelative())

	p, err := b.Build("feature")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := p.MkdirShared(); err != nil {
		t.Fatalf("MkdirShared: %v", err)
	}
	assertDirMode(t, p.String(), 0o755)

	if err := p.MkdirShared(); !IsExistErr(err) {
		t.Errorf("second Path.MkdirShared = %v; want IsExistErr", err)
	}

	nested, err := b.Build("missing-parent/child")
	if err != nil {
		t.Fatalf("Build nested: %v", err)
	}
	if err := nested.MkdirShared(); !IsMissingErr(err) {
		t.Errorf("Path.MkdirShared(missing parent) = %v; want IsMissingErr", err)
	}

	assertPanicsWithPrefix(t, "Path{}.MkdirShared()", "zfs: ", func() {
		_ = (Path{}).MkdirShared()
	})
}

func assertPanics(t *testing.T, desc string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s did not panic", desc)
		}
	}()
	fn()
}

func assertPanicsWithPrefix(t *testing.T, desc, prefix string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("%s did not panic", desc)
		}
		msg, ok := r.(string)
		if !ok || !strings.HasPrefix(msg, prefix) {
			t.Fatalf("%s panicked with %T(%v), want string with prefix %q", desc, r, r, prefix)
		}
	}()
	fn()
}
