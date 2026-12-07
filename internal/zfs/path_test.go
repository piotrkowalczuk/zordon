package zfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	lower := PathStrategyFunc(func(d *PathDraft) error {
		d.SetRaw(strings.ToLower(d.Raw))
		return nil
	})
	b := NewPathBuilder(base, TrimSpace()).With(lower, RequireNonEmpty(), Confine())

	got, err := b.Build("  README.MD  ")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if want := filepath.Join(base, "readme.md"); got.String() != want {
		t.Errorf("Build = %q, want %q", got.String(), want)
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

func TestPathBuilder_Confine_panicsWithoutBase(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("Confine() without base did not panic")
		}
	}()
	_, _ = NewPathBuilder("", Confine()).Build("foo")
}

func TestPath_zeroPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("(Path{}).String() did not panic")
		}
	}()
	_ = (Path{}).String()
}

func TestPathStrategies_Apply_panicsOnNilStrategy(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("PathStrategies with nil did not panic")
		}
	}()
	_, _ = NewPathBuilder(t.TempDir(), PathStrategies{TrimSpace(), nil}).Build("foo")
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

func TestPathBuilder_DirectChild_panicsWithoutBase(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("DirectChild() without base did not panic")
		}
	}()
	_, _ = NewPathBuilder("", DirectChild()).Build("foo")
}
