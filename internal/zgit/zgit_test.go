package zgit

import (
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func TestParseRepo(t *testing.T) {
	cases := map[string]struct {
		raw      string
		host     string
		owner    string
		name     string
		wantStr  string
		cloneURL string
	}{
		"shorthand": {
			raw:      "github.com/acme/app",
			host:     "github.com",
			owner:    "acme",
			name:     "app",
			wantStr:  "github.com/acme/app",
			cloneURL: "https://github.com/acme/app.git",
		},
		"https with .git": {
			raw:      "https://github.com/acme/app.git",
			host:     "github.com",
			owner:    "acme",
			name:     "app",
			wantStr:  "github.com/acme/app",
			cloneURL: "https://github.com/acme/app.git",
		},
		"http gitlab": {
			raw:      "http://gitlab.com/my_org/foo.bar",
			host:     "gitlab.com",
			owner:    "my_org",
			name:     "foo.bar",
			wantStr:  "gitlab.com/my_org/foo.bar",
			cloneURL: "https://gitlab.com/my_org/foo.bar.git",
		},
		"dotted with .git": {
			raw:      "https://bitbucket.org/org-1/foo.bar.git",
			host:     "bitbucket.org",
			owner:    "org-1",
			name:     "foo.bar",
			wantStr:  "bitbucket.org/org-1/foo.bar",
			cloneURL: "https://bitbucket.org/org-1/foo.bar.git",
		},
		"dot-github repo": {
			raw:      "github.com/acme/.github",
			host:     "github.com",
			owner:    "acme",
			name:     ".github",
			wantStr:  "github.com/acme/.github",
			cloneURL: "https://github.com/acme/.github.git",
		},
		"trailing slash": {
			raw:      "https://github.com/acme/app/",
			host:     "github.com",
			owner:    "acme",
			name:     "app",
			wantStr:  "github.com/acme/app",
			cloneURL: "https://github.com/acme/app.git",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			r, err := ParseRepo(c.raw)
			if err != nil {
				t.Fatalf("ParseRepo(%q): %v", c.raw, err)
			}
			if r.IsZero() {
				t.Fatal("IsZero() = true, want false")
			}
			if r.Host() != c.host || r.Owner() != c.owner || r.Name() != c.name {
				t.Errorf("parts = (%q, %q, %q), want (%q, %q, %q)", r.Host(), r.Owner(), r.Name(), c.host, c.owner, c.name)
			}
			if r.String() != c.wantStr {
				t.Errorf("String() = %q, want %q", r.String(), c.wantStr)
			}
			if r.CloneURL() != c.cloneURL {
				t.Errorf("CloneURL() = %q, want %q", r.CloneURL(), c.cloneURL)
			}
		})
	}
}

func TestParseRepo_invalid(t *testing.T) {
	cases := map[string]string{
		"empty":                 "",
		"too short":             "github.com/acme",
		"double dotdot":         "https://github.com/../..",
		"repo dotdot":           "github.com/a/..",
		"owner dot":             "github.com/./b",
		"repo dot":              "github.com/a/.",
		"empty owner and repo":  "github.com//",
		"triple slash":          "github.com///",
		"empty repo":            "github.com/a/",
		"query string":          "github.com/a/b?x=1",
		"fragment":              "github.com/a/b#frag",
		"at sign":               "github.com/a/b@evil",
		"tilde":                 "github.com/a/b~1",
		"leading dash owner":    "github.com/-a/b",
		"leading dash repo":     "github.com/a/-b",
		"space in repo":         "github.com/a/b c",
		"nul byte":              "github.com/a/b\x00c",
		"newline":               "github.com/a/b\nc",
		"backslash owner":       `github.com/a\b/c`,
		"backslash repo":        `github.com/a/b\c`,
		"dotgit repo":           "github.com/a/.git",
		"dotgit owner":          "github.com/.git/b",
		"uppercase dotgit own":  "github.com/.GIT/b",
		"dot plus dotgit":       "github.com/a/..git",
		"dotdot plus dotgit":    "github.com/a/...git",
		"double dotgit":         "github.com/a/b.git.git",
		"uppercase dotgit":      "github.com/a/b.GIT",
		"extra path segment":    "github.com/a/b/extra",
		"trailing traversal":    "github.com/a/b/../../evil",
		"nested schemes":        "https://http://github.com/a/b",
		"dotgit trailing slash": "https://github.com/a/b.git/",
		"double trailing slash": "https://github.com/a/b//",
		"percent encoded":       "github.com/a/b%2fc",
		"unsupported host":      "example.com/a/b",
		"uppercase host":        "GITHUB.COM/a/b",
		"ssh url":               "git@github.com:a/b",
	}

	for hint, raw := range cases {
		t.Run(hint, func(t *testing.T) {
			if r, err := ParseRepo(raw); err == nil {
				t.Fatalf("ParseRepo(%q) = %+v, want error", raw, r)
			}
		})
	}
}

func TestRepo_BarePath(t *testing.T) {
	r := mustParseRepo(t, "https://github.com/acme/app.git")

	t.Run("explicit home", func(t *testing.T) {
		home := t.TempDir()
		p, err := r.BarePath(home)
		if err != nil {
			t.Fatalf("BarePath: %v", err)
		}
		want := filepath.Join(home, "src", "github.com", "acme", "app.git")
		if p.String() != want {
			t.Errorf("BarePath() = %q, want %q", p.String(), want)
		}
	})

	t.Run("empty home falls back to .zordon", func(t *testing.T) {
		work := t.TempDir()
		t.Chdir(work)
		p, err := r.BarePath("")
		if err != nil {
			t.Fatalf("BarePath: %v", err)
		}
		want, err := filepath.Abs(filepath.Join(".zordon", "src", "github.com", "acme", "app.git"))
		if err != nil {
			t.Fatal(err)
		}
		if p.String() != want {
			t.Errorf("BarePath(\"\") = %q, want %q", p.String(), want)
		}
	})

	t.Run("symlink escape rejected", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		hostDir := filepath.Join(home, "src", "github.com")
		if err := zfs.EnsureDir(hostDir); err != nil {
			t.Fatal(err)
		}
		if err := zfs.Symlink(outside, filepath.Join(hostDir, "acme")); err != nil {
			t.Fatal(err)
		}
		if p, err := r.BarePath(home); err == nil {
			t.Fatalf("BarePath with escaping symlink succeeded (%q), want error", p.String())
		}
	})
}

func TestRepo_zeroPanics(t *testing.T) {
	var r Repo
	if !r.IsZero() {
		t.Fatal("zero Repo.IsZero() = false, want true")
	}
	assertPanics(t, func() { _ = r.Host() })
	assertPanics(t, func() { _ = r.Owner() })
	assertPanics(t, func() { _ = r.Name() })
	assertPanics(t, func() { _ = r.String() })
	assertPanics(t, func() { _ = r.CloneURL() })
	assertPanics(t, func() { _, _ = r.BarePath(t.TempDir()) })
}

func TestParseRef(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("0", 64)

	valid := map[string]struct {
		raw      string
		isCommit bool
		short    string
	}{
		"branch":        {raw: "main", isCommit: false, short: "main"},
		"tag":           {raw: "v1.2.0", isCommit: false, short: "v1.2.0"},
		"slash branch":  {raw: "feat/packages", isCommit: false, short: "feat/packages"},
		"HEAD":          {raw: "HEAD", isCommit: false, short: "HEAD"},
		"sha1 commit":   {raw: sha1, isCommit: true, short: sha1[:12]},
		"sha256 commit": {raw: sha256, isCommit: true, short: sha256[:12]},
		"short sha":     {raw: sha1[:12], isCommit: false, short: sha1[:12]},
	}

	for hint, c := range valid {
		t.Run("valid/"+hint, func(t *testing.T) {
			ref, err := ParseRef(c.raw)
			if err != nil {
				t.Fatalf("ParseRef(%q): %v", c.raw, err)
			}
			if ref.IsEmpty() {
				t.Fatal("IsEmpty() = true, want false")
			}
			if ref.String() != c.raw {
				t.Errorf("String() = %q, want %q", ref.String(), c.raw)
			}
			if ref.IsCommit() != c.isCommit {
				t.Errorf("IsCommit() = %v, want %v", ref.IsCommit(), c.isCommit)
			}
			if ref.Short() != c.short {
				t.Errorf("Short() = %q, want %q", ref.Short(), c.short)
			}
		})
	}

	invalid := map[string]string{
		"empty":        "",
		"long option":  "--upload-pack=touch x",
		"short option": "-x",
		"bare dash":    "-",
		"space":        "a b",
		"newline":      "a\nb",
		"cr":           "a\rb",
		"tab":          "a\tb",
		"nul":          "a\x00b",
		"del":          "a\x7fb",
		"reflog":       "@{upstream}",
		"branch ref":   "main@{0}",
	}

	for hint, raw := range invalid {
		t.Run("invalid/"+hint, func(t *testing.T) {
			if ref, err := ParseRef(raw); err == nil {
				t.Fatalf("ParseRef(%q) = %q, want error", raw, ref.String())
			}
		})
	}
}

func TestParseOptionalRef(t *testing.T) {
	empty, err := ParseOptionalRef("")
	if err != nil {
		t.Fatalf("ParseOptionalRef(\"\"): %v", err)
	}
	if !empty.IsEmpty() || empty.String() != "" || empty.IsCommit() || empty.Short() != "" {
		t.Errorf("empty Ref methods wrong: empty=%v str=%q commit=%v short=%q", empty.IsEmpty(), empty.String(), empty.IsCommit(), empty.Short())
	}

	var zero Ref
	if !zero.IsEmpty() || zero.String() != "" || zero.IsCommit() || zero.Short() != "" {
		t.Errorf("zero Ref methods wrong: empty=%v str=%q commit=%v short=%q", zero.IsEmpty(), zero.String(), zero.IsCommit(), zero.Short())
	}

	ref, err := ParseOptionalRef("v1.0.0")
	if err != nil || ref.String() != "v1.0.0" {
		t.Fatalf("ParseOptionalRef(\"v1.0.0\") = %q, %v", ref.String(), err)
	}

	if _, err := ParseOptionalRef("-bad"); err == nil {
		t.Fatal("ParseOptionalRef(\"-bad\") succeeded, want error")
	}
}

func TestParseBranch(t *testing.T) {
	valid := []string{
		"main",
		"zordon/feature/api",
		"wip/go/svc-1",
		"release/v1.2.3",
		"feat_x",
	}
	for _, raw := range valid {
		t.Run("valid/"+raw, func(t *testing.T) {
			b, err := ParseBranch(raw)
			if err != nil {
				t.Fatalf("ParseBranch(%q): %v", raw, err)
			}
			if b.IsZero() {
				t.Fatal("IsZero() = true, want false")
			}
			if b.String() != raw {
				t.Errorf("String() = %q, want %q", b.String(), raw)
			}
			if b.Ref().String() != raw {
				t.Errorf("Ref().String() = %q, want %q", b.Ref().String(), raw)
			}
		})
	}

	invalid := map[string]string{
		"empty":          "",
		"leading dash":   "-bad",
		"leading slash":  "/api",
		"trailing slash": "api/",
		"double slash":   "a//b",
		"double dot":     "a..b/api",
		"reflog":         "feat/@{1}",
		"trailing dot":   "feat.",
		"trailing lock":  "feat.lock",
		"segment dot":    "a/.hidden",
		"segment lock":   "a/b.lock/c",
		"single at":      "@",
		"space":          "my branch/api",
		"tilde":          "a~1",
		"caret":          "a^2",
		"colon":          "a:b",
		"question":       "a?b",
		"asterisk":       "a*b",
		"open bracket":   "a[b",
		"backslash":      `a\b`,
		"del":            "a\x7fb",
		"nul":            "a\x00b",
		"newline":        "a\nb",
		"tab":            "a\tb",
		"control char":   "a\x01b",
	}
	for hint, raw := range invalid {
		t.Run("invalid/"+hint, func(t *testing.T) {
			if b, err := ParseBranch(raw); err == nil {
				t.Fatalf("ParseBranch(%q) = %q, want error", raw, b.String())
			}
		})
	}
}

func TestBranch_zeroPanics(t *testing.T) {
	var b Branch
	if !b.IsZero() {
		t.Fatal("zero Branch.IsZero() = false, want true")
	}
	assertPanics(t, func() { _ = b.String() })
	assertPanics(t, func() { _ = b.Ref() })
}

func TestParseCommit(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("0", 64)

	for _, raw := range []string{sha1, sha256} {
		c, err := ParseCommit(raw)
		if err != nil {
			t.Fatalf("ParseCommit(%q): %v", raw, err)
		}
		if c.IsZero() {
			t.Fatal("IsZero() = true, want false")
		}
		if c.String() != raw {
			t.Errorf("String() = %q, want %q", c.String(), raw)
		}
		if c.Short() != raw[:12] {
			t.Errorf("Short() = %q, want %q", c.Short(), raw[:12])
		}
		if c.Ref().String() != raw || !c.Ref().IsCommit() {
			t.Errorf("Ref() = %q (IsCommit=%v)", c.Ref().String(), c.Ref().IsCommit())
		}
	}

	invalid := map[string]string{
		"empty":         "",
		"too short":     strings.Repeat("a", 39),
		"middle length": strings.Repeat("a", 41),
		"too long":      strings.Repeat("a", 65),
		"uppercase":     strings.Repeat("A", 40),
		"non-hex":       strings.Repeat("g", 40),
		"traversal":     "../../../../etc",
		"leading dash":  "-" + strings.Repeat("a", 39),
	}
	for hint, raw := range invalid {
		t.Run("invalid/"+hint, func(t *testing.T) {
			if c, err := ParseCommit(raw); err == nil {
				t.Fatalf("ParseCommit(%q) = %q, want error", raw, c.String())
			}
		})
	}
}

func TestCommit_zeroPanics(t *testing.T) {
	var c Commit
	if !c.IsZero() {
		t.Fatal("zero Commit.IsZero() = false, want true")
	}
	assertPanics(t, func() { _ = c.String() })
	assertPanics(t, func() { _ = c.Short() })
	assertPanics(t, func() { _ = c.Ref() })
}

func TestParseIdentity(t *testing.T) {
	cases := map[string]struct {
		raw      string
		wantRepo string
		wantSub  string
		wantRef  string
		wantPath string
		wantStr  string
		wantErr  string
	}{
		"repo only": {
			raw:      "github.com/acme/infra",
			wantRepo: "github.com/acme/infra",
			wantPath: "github.com/acme/infra",
			wantStr:  "github.com/acme/infra",
		},
		"subpath and tag": {
			raw:      "github.com/acme/infra/stacks/kafka@v1.2.0",
			wantRepo: "github.com/acme/infra",
			wantSub:  "stacks/kafka",
			wantRef:  "v1.2.0",
			wantPath: "github.com/acme/infra/stacks/kafka",
			wantStr:  "github.com/acme/infra/stacks/kafka@v1.2.0",
		},
		"branch with slash": {
			raw:      "gitlab.com/a/b/c@feature/x",
			wantRepo: "gitlab.com/a/b",
			wantSub:  "c",
			wantRef:  "feature/x",
			wantPath: "gitlab.com/a/b/c",
			wantStr:  "gitlab.com/a/b/c@feature/x",
		},
		"trailing separator": {
			raw:      "github.com/acme/infra/stacks/",
			wantRepo: "github.com/acme/infra",
			wantSub:  "stacks",
			wantPath: "github.com/acme/infra/stacks",
			wantStr:  "github.com/acme/infra/stacks",
		},
		"dotted repo": {
			raw:      "github.com/acme/foo.bar/stacks@v1.0.0",
			wantRepo: "github.com/acme/foo.bar",
			wantSub:  "stacks",
			wantRef:  "v1.0.0",
			wantPath: "github.com/acme/foo.bar/stacks",
			wantStr:  "github.com/acme/foo.bar/stacks@v1.0.0",
		},
		"empty version": {raw: "github.com/acme/infra@", wantErr: "empty version"},
		"unknown host":  {raw: "example.com/a/b", wantErr: "unsupported git host"},
		"too short":     {raw: "github.com/acme", wantErr: "too short"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			id, err := ParseIdentity(c.raw)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("ParseIdentity(%q) error = %v, want substring %q", c.raw, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseIdentity(%q): %v", c.raw, err)
			}
			if id.IsZero() {
				t.Fatal("IsZero() = true, want false")
			}
			if id.Repo().String() != c.wantRepo || id.Sub() != c.wantSub || id.Ref().String() != c.wantRef {
				t.Errorf("ParseIdentity(%q) = (%q, %q, %q), want (%q, %q, %q)",
					c.raw, id.Repo().String(), id.Sub(), id.Ref().String(), c.wantRepo, c.wantSub, c.wantRef)
			}
			if id.Path() != c.wantPath {
				t.Errorf("Path() = %q, want %q", id.Path(), c.wantPath)
			}
			if id.String() != c.wantStr {
				t.Errorf("String() = %q, want %q", id.String(), c.wantStr)
			}
		})
	}
}

func TestParseIdentity_staysInsideRepository(t *testing.T) {
	bad := []string{
		"",
		"/github.com/acme/infra",
		"github.com/acme/infra//",
		"github.com/acme/infra/../../etc",
		"github.com/acme/infra/./x",
		"github.com/../infra",
		"github.com/acme//infra",
		`github.com/acme/infra/a\b`,
		"github.com/acme/infra/a\x00b",
		"github.com/acme/infra/a\nb",
		"github.com/acme/infra@-x",
		"github.com/acme/infra@@{0}",
		"github.com/owner/repo.git",
		"github.com/owner/repo.git/sub",
		"github.com/owner/repo.git@v1.0.0",
		"github.com/owner/repo.GIT",
		"github.com/owner/repo.GIT/sub",
		"github.com/owner/repo/.git",
		"github.com/owner/repo/.git/config",
		"github.com/owner/repo/.GIT/config",
		"github.com/a/b?x=1",
		"github.com/a/b#frag",
		"github.com/-a/b",
		"github.com/a/-b",
		"https://github.com/../..",
		"https://github.com/acme/infra",
	}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			if id, err := ParseIdentity(raw); err == nil {
				t.Fatalf("ParseIdentity(%q) = %q, want error", raw, id.String())
			}
		})
	}
}

func TestIdentity_zeroPanics(t *testing.T) {
	var id Identity
	if !id.IsZero() {
		t.Fatal("zero Identity.IsZero() = false, want true")
	}
	assertPanics(t, func() { _ = id.Repo() })
	assertPanics(t, func() { _ = id.Sub() })
	assertPanics(t, func() { _ = id.Ref() })
	assertPanics(t, func() { _ = id.Path() })
	assertPanics(t, func() { _ = id.String() })
}

func TestParseSparse(t *testing.T) {
	t.Run("empty and zero value", func(t *testing.T) {
		var zero Sparse
		if !zero.IsEmpty() || zero.Paths() != nil {
			t.Errorf("zero Sparse: empty=%v paths=%v", zero.IsEmpty(), zero.Paths())
		}
		sp, err := ParseSparse(nil)
		if err != nil || !sp.IsEmpty() || sp.Paths() != nil {
			t.Fatalf("ParseSparse(nil) = %+v, %v", sp, err)
		}
		sp, err = ParseSparse([]string{})
		if err != nil || !sp.IsEmpty() || sp.Paths() != nil {
			t.Fatalf("ParseSparse([]) = %+v, %v", sp, err)
		}
	})

	t.Run("normalizes, deduplicates, and clones defensively", func(t *testing.T) {
		in := []string{"./cmd/api", "examples/workspace/src/serviceA/", "pkg/sub-dir", "cmd/api/"}
		sp, err := ParseSparse(in)
		if err != nil {
			t.Fatalf("ParseSparse: %v", err)
		}
		if sp.IsEmpty() {
			t.Fatal("IsEmpty() = true, want false")
		}
		want := []string{"cmd/api", "examples/workspace/src/serviceA", "pkg/sub-dir"}
		got := sp.Paths()
		if !slices.Equal(got, want) {
			t.Fatalf("Paths() = %v, want %v", got, want)
		}

		// Mutating both the input slice and returned slice must not affect Sparse.
		in[0] = "--evil"
		got[0] = "--mutated"
		if again := sp.Paths(); !slices.Equal(again, want) {
			t.Fatalf("Paths() mutated to %v, want %v", again, want)
		}
	})

	t.Run("invalid entries rejected", func(t *testing.T) {
		cases := map[string]struct {
			entry   string
			wantErr string
		}{
			"empty":               {entry: "", wantErr: "empty"},
			"whitespace only":     {entry: "   ", wantErr: "empty"},
			"stdin option":        {entry: "--stdin", wantErr: "'-'"},
			"no-cone option":      {entry: "--no-cone", wantErr: "'-'"},
			"skip-checks option":  {entry: "--skip-checks", wantErr: "'-'"},
			"bare dash":           {entry: "-", wantErr: "'-'"},
			"dot slash dash":      {entry: "./--no-cone", wantErr: "'-'"},
			"nested dot dash":     {entry: "././-x", wantErr: "'-'"},
			"absolute unix":       {entry: "/etc/passwd", wantErr: "relative"},
			"absolute backslash":  {entry: `\windows\system32`, wantErr: "relative"},
			"parent traversal":    {entry: "../outside", wantErr: "'..'"},
			"embedded traversal":  {entry: "a/../b", wantErr: "'..'"},
			"trailing traversal":  {entry: "a/..", wantErr: "'..'"},
			"bare dotdot":         {entry: "..", wantErr: "'..'"},
			"backslash traversal": {entry: `a\..\b`, wantErr: "'..'"},
			"backslash segment":   {entry: `a\b`, wantErr: "backslash"},
			"dot only":            {entry: ".", wantErr: "subdirectory"},
			"dot slash only":      {entry: "./", wantErr: "subdirectory"},
			"nul byte":            {entry: "a\x00b", wantErr: "NUL"},
			"newline":             {entry: "a\nb", wantErr: "newline"},
			"carriage return":     {entry: "a\rb", wantErr: "newline"},
			"control char":        {entry: "a\x01b", wantErr: "control"},
			"del char":            {entry: "a\x7fb", wantErr: "control"},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				if sp, err := ParseSparse([]string{c.entry}); err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("ParseSparse(%q) = (%v, %v), want error containing %q", c.entry, sp.Paths(), err, c.wantErr)
				}
			})
		}
	})
}

func TestIsRepoRoot(t *testing.T) {
	dirWithGitDir := t.TempDir()
	if err := zfs.EnsureDir(filepath.Join(dirWithGitDir, ".git")); err != nil {
		t.Fatal(err)
	}

	dirWithGitFile := t.TempDir()
	if err := zfs.AtomicWrite(filepath.Join(dirWithGitFile, ".git"), []byte("gitdir: /tmp/example\n")); err != nil {
		t.Fatal(err)
	}

	emptyDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "missing")

	dirWithFIFO := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dirWithFIFO, ".git"), 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	cases := map[string]struct {
		dir  string
		want bool
	}{
		"git dir":      {dir: dirWithGitDir, want: true},
		"git file":     {dir: dirWithGitFile, want: true},
		"empty dir":    {dir: emptyDir, want: false},
		"missing dir":  {dir: missingDir, want: false},
		"fifo dotgit":  {dir: dirWithFIFO, want: false},
		"empty string": {dir: "", want: false},
		"whitespace":   {dir: "   ", want: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if got := IsRepoRoot(c.dir); got != c.want {
				t.Errorf("IsRepoRoot(%q) = %v, want %v", c.dir, got, c.want)
			}
		})
	}
}

func mustParseRepo(t *testing.T, raw string) Repo {
	t.Helper()
	r, err := ParseRepo(raw)
	if err != nil {
		t.Fatalf("ParseRepo(%q): %v", raw, err)
	}
	return r
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, got none")
		}
	}()
	fn()
}
