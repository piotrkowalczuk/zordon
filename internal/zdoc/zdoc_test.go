package zdoc

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFormatOf(t *testing.T) {
	cases := map[string]struct {
		path string
		want Format
		ok   bool
	}{
		"json":            {path: ".claude/settings.json", want: FormatJSON, ok: true},
		"yaml":            {path: "compose.yaml", want: FormatYAML, ok: true},
		"yml":             {path: "compose.yml", want: FormatYAML, ok: true},
		"toml":            {path: "config.toml", want: FormatTOML, ok: true},
		"uppercase":       {path: "Config.TOML", want: FormatTOML, ok: true},
		"markdown":        {path: "CLAUDE.md", ok: false},
		"no extension":    {path: "Dockerfile", ok: false},
		"dotfile no ext":  {path: ".gitignore", ok: false},
		"nested dir json": {path: "a/b/c.json", want: FormatJSON, ok: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, ok := FormatOf(c.path)
			if ok != c.ok {
				t.Fatalf("FormatOf(%q) ok = %v, want %v", c.path, ok, c.ok)
			}
			if got != c.want {
				t.Errorf("FormatOf(%q) = %q, want %q", c.path, got, c.want)
			}
		})
	}
}

func TestMerge_JSON(t *testing.T) {
	cases := map[string]struct {
		existing string
		patch    map[string]any
		want     string
	}{
		"adds a key, leaves siblings alone": {
			existing: `{"model":"opus","permissions":{"allow":["Bash"]}}`,
			patch:    map[string]any{"hooks": map[string]any{"PostToolUse": []any{"x"}}},
			want:     "{\n  \"hooks\": {\n    \"PostToolUse\": [\n      \"x\"\n    ]\n  },\n  \"model\": \"opus\",\n  \"permissions\": {\n    \"allow\": [\n      \"Bash\"\n    ]\n  }\n}\n",
		},
		"merges objects key by key": {
			existing: `{"hooks":{"PreToolUse":["keep"]}}`,
			patch:    map[string]any{"hooks": map[string]any{"PostToolUse": []any{"add"}}},
			want:     "{\n  \"hooks\": {\n    \"PostToolUse\": [\n      \"add\"\n    ],\n    \"PreToolUse\": [\n      \"keep\"\n    ]\n  }\n}\n",
		},
		"replaces an array wholesale": {
			existing: `{"hooks":{"PostToolUse":["old","older"]}}`,
			patch:    map[string]any{"hooks": map[string]any{"PostToolUse": []any{"new"}}},
			want:     "{\n  \"hooks\": {\n    \"PostToolUse\": [\n      \"new\"\n    ]\n  }\n}\n",
		},
		"null deletes a key": {
			existing: `{"model":"opus","stale":"gone"}`,
			patch:    map[string]any{"stale": nil},
			want:     "{\n  \"model\": \"opus\"\n}\n",
		},
		"scalar replaces object": {
			existing: `{"a":{"deep":1}}`,
			patch:    map[string]any{"a": "flat"},
			want:     "{\n  \"a\": \"flat\"\n}\n",
		},
		"empty target": {
			existing: ``,
			patch:    map[string]any{"a": int64(1)},
			want:     "{\n  \"a\": 1\n}\n",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := Merge([]byte(c.existing), c.patch, FormatJSON)
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

// TestMerge_idempotent is the property `zordon workspace apply` depends on:
// applying the same patch again must not change a single byte, so a second
// apply is a no-op rather than a growing file.
func TestMerge_idempotent(t *testing.T) {
	cases := map[string]struct {
		format   Format
		existing string
	}{
		"json": {format: FormatJSON, existing: `{"model":"opus","hooks":{"PreToolUse":["keep"]}}`},
		"yaml": {format: FormatYAML, existing: "model: opus\nhooks:\n  PreToolUse:\n    - keep\n"},
		"toml": {format: FormatTOML, existing: "model = \"opus\"\n"},
	}
	patch := map[string]any{"hooks": map[string]any{"PostToolUse": []any{"cmd"}}}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			once, err := Merge([]byte(c.existing), patch, c.format)
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			twice, err := Merge(once, patch, c.format)
			if err != nil {
				t.Fatalf("Merge again: %v", err)
			}
			if string(once) != string(twice) {
				t.Errorf("second apply changed the document:\nfirst:\n%s\nsecond:\n%s", once, twice)
			}
		})
	}
}

// TestMerge_preservesIntegers guards the json.Number path in Decode: a port
// that survives a decode/encode round trip as 8080.0 breaks its consumer.
func TestMerge_preservesIntegers(t *testing.T) {
	got, err := Merge([]byte(`{"port":8080}`), map[string]any{"host": "127.0.0.1"}, FormatJSON)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !strings.Contains(string(got), `"port": 8080`) {
		t.Errorf("got %s, want port to stay an integer", got)
	}
}

func TestMerge_rejectsNonObjectTarget(t *testing.T) {
	_, err := Merge([]byte(`[1,2,3]`), map[string]any{"a": 1}, FormatJSON)
	if err == nil {
		t.Fatal("Merge succeeded, want an error for a non-object document")
	}
	if !strings.Contains(err.Error(), "top level must be an object") {
		t.Errorf("error = %v, want it to name the top-level object requirement", err)
	}
}

func TestRegion(t *testing.T) {
	cases := map[string]struct {
		existing string
		body     string
		want     string
	}{
		"appends to an empty file": {
			existing: "",
			body:     "workspaces/",
			want:     "# >>> zordon: ws\nworkspaces/\n# <<< zordon: ws\n",
		},
		"appends after existing content": {
			existing: "node_modules/\n",
			body:     "workspaces/",
			want:     "node_modules/\n# >>> zordon: ws\nworkspaces/\n# <<< zordon: ws\n",
		},
		"adds the missing trailing newline first": {
			existing: "node_modules/",
			body:     "workspaces/",
			want:     "node_modules/\n# >>> zordon: ws\nworkspaces/\n# <<< zordon: ws\n",
		},
		"replaces an existing region in place": {
			existing: "a/\n# >>> zordon: ws\nold/\n# <<< zordon: ws\nb/\n",
			body:     "new/",
			want:     "a/\n# >>> zordon: ws\nnew/\n# <<< zordon: ws\nb/\n",
		},
		"empty body keeps the markers": {
			existing: "",
			body:     "",
			want:     "# >>> zordon: ws\n# <<< zordon: ws\n",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := Region([]byte(c.existing), "ws", c.body, "#")
			if err != nil {
				t.Fatalf("Region: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

// TestRegion_idempotent is Region's half of the apply-twice contract: the
// marked span is replaced, never appended to, so repeats cannot stack.
func TestRegion_idempotent(t *testing.T) {
	once, err := Region([]byte("node_modules/\n"), "ws", "workspaces/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	twice, err := Region(once, "ws", "workspaces/", "#")
	if err != nil {
		t.Fatalf("Region again: %v", err)
	}
	if string(once) != string(twice) {
		t.Errorf("second apply changed the file:\nfirst:\n%s\nsecond:\n%s", once, twice)
	}
}

// TestRegion_prefixCollision pins marker matching to whole lines. A region
// named "ignore" must not latch onto "ignore-extra"'s markers, which an
// unanchored substring search does whenever the longer name is written first:
// the sibling region is swallowed and its tail ("-extra") is left orphaned in
// the file.
func TestRegion_prefixCollision(t *testing.T) {
	doc, err := Region(nil, "ignore-extra", "b/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	doc, err = Region(doc, "ignore", "a/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}

	want := "# >>> zordon: ignore-extra\nb/\n# <<< zordon: ignore-extra\n" +
		"# >>> zordon: ignore\na/\n# <<< zordon: ignore\n"
	if string(doc) != want {
		t.Fatalf("writing \"ignore\" damaged the \"ignore-extra\" region:\ngot:\n%s\nwant:\n%s", doc, want)
	}

	again, err := Region(doc, "ignore", "a/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	if string(again) != want {
		t.Errorf("re-applying \"ignore\" changed the file:\ngot:\n%s\nwant:\n%s", again, want)
	}
}

// TestRegion_markerIsWholeLine guards the other half of anchoring: a line that
// merely contains the marker text must not be mistaken for the marker.
func TestRegion_markerIsWholeLine(t *testing.T) {
	existing := "see '# >>> zordon: ws' in the docs\n"
	doc, err := Region([]byte(existing), "ws", "x", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	want := existing + "# >>> zordon: ws\nx\n# <<< zordon: ws\n"
	if string(doc) != want {
		t.Errorf("prose mentioning the marker was treated as one:\ngot:\n%s\nwant:\n%s", doc, want)
	}
}

func TestRegion_independentNames(t *testing.T) {
	first, err := Region(nil, "one", "a/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	both, err := Region(first, "two", "b/", "#")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	for _, want := range []string{"# >>> zordon: one", "a/", "# >>> zordon: two", "b/"} {
		if !strings.Contains(string(both), want) {
			t.Errorf("got %q, want it to contain %q", both, want)
		}
	}
}

func TestRegion_customComment(t *testing.T) {
	got, err := Region(nil, "ws", "x", "//")
	if err != nil {
		t.Fatalf("Region: %v", err)
	}
	if want := "// >>> zordon: ws\nx\n// <<< zordon: ws\n"; string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRegion_rejectsMultilineMarkers: a newline anywhere in the marker makes a
// marker that can never be matched again, so the next apply appends a second
// copy instead of replacing the first. Rejecting beats writing a region that
// grows on every run.
func TestRegion_rejectsMultilineMarkers(t *testing.T) {
	cases := map[string]struct{ name, comment string }{
		"newline in the name":       {name: "a\nb", comment: "#"},
		"newline in the comment":    {name: "ws", comment: "#\n#"},
		"carriage return in name":   {name: "a\rb", comment: "#"},
		"carriage return in prefix": {name: "ws", comment: "#\r"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if _, err := Region(nil, c.name, "x", c.comment); err == nil {
				t.Fatalf("Region(name=%q, comment=%q) succeeded, want it refused", c.name, c.comment)
			}
		})
	}
}

// TestMerge_output pins what merge actually WRITES for each format, not just
// that writing it twice is stable — an encoder that dropped a key would still
// be idempotent.
func TestMerge_output(t *testing.T) {
	patch := map[string]any{"added": "yes", "nested": map[string]any{"k": int64(2)}}

	cases := map[string]struct {
		format   Format
		existing string
		want     []string
	}{
		"json": {
			format:   FormatJSON,
			existing: `{"kept":"original","nested":{"other":1}}`,
			want:     []string{`"kept": "original"`, `"added": "yes"`, `"other": 1`, `"k": 2`},
		},
		"yaml": {
			format:   FormatYAML,
			existing: "kept: original\nnested:\n  other: 1\n",
			// `added: "yes"` and not `added: yes`: bare yes is a YAML 1.1
			// boolean, so the encoder has to quote it or the value comes back
			// as true. Asserted deliberately — it is the encoder protecting a
			// string, not noise.
			want: []string{"kept: original", `added: "yes"`, "other: 1", "k: 2"},
		},
		"toml": {
			format:   FormatTOML,
			existing: "kept = \"original\"\n\n[nested]\nother = 1\n",
			want:     []string{`kept = "original"`, `added = "yes"`, "other = 1", "k = 2"},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := Merge([]byte(c.existing), patch, c.format)
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			for _, want := range c.want {
				if !strings.Contains(string(got), want) {
					t.Errorf("merged %s is missing %q:\n%s", c.format, want, got)
				}
			}
		})
	}
}

// TestMerge_dropsCommentsInYAMLAndTOML pins the documented cost of the
// fragment modes. It is a real limitation, not an accident, so it should fail
// loudly if a future encoder change makes the docs wrong in either direction.
func TestMerge_dropsCommentsInYAMLAndTOML(t *testing.T) {
	cases := map[string]struct {
		format   Format
		existing string
	}{
		"yaml": {format: FormatYAML, existing: "# a comment the user wrote\nkept: original\n"},
		"toml": {format: FormatTOML, existing: "# a comment the user wrote\nkept = \"original\"\n"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := Merge([]byte(c.existing), map[string]any{"added": "yes"}, c.format)
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if strings.Contains(string(got), "a comment the user wrote") {
				t.Errorf("the comment survived — the documented caveat is now wrong:\n%s", got)
			}
			if !strings.Contains(string(got), "original") {
				t.Errorf("the value was lost along with the comment:\n%s", got)
			}
		})
	}

	// JSON has no comments to lose, which is why it is the safe format here.
	got, err := Merge([]byte(`{"kept":"original"}`), map[string]any{"added": "yes"}, FormatJSON)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !strings.Contains(string(got), `"kept": "original"`) {
		t.Errorf("json merge lost the original value:\n%s", got)
	}
}

func TestRegion_unterminated(t *testing.T) {
	_, err := Region([]byte("# >>> zordon: ws\nstuff\n"), "ws", "x", "#")
	if err == nil {
		t.Fatal("Region succeeded, want an error for a region with no closing marker")
	}
}

func TestRegion_rejectsMarkersInBody(t *testing.T) {
	cases := map[string]struct {
		body    string
		comment string
		wantErr bool
	}{
		"embedded close marker":         {body: "a/\n# <<< zordon: ws\nb/", comment: "#", wantErr: true},
		"embedded open marker":          {body: "a/\n# >>> zordon: ws\nb/", comment: "#", wantErr: true},
		"crlf close marker":             {body: "a/\r\n# <<< zordon: ws\r\nb/", comment: "#", wantErr: true},
		"crlf open marker":              {body: "a/\r\n# >>> zordon: ws\r\nb/", comment: "#", wantErr: true},
		"trailing cr close marker":      {body: "# <<< zordon: ws\r", comment: "#", wantErr: true},
		"custom comment close marker":   {body: "// <<< zordon: ws", comment: "//", wantErr: true},
		"prose mentioning close marker": {body: "note: # <<< zordon: ws", comment: "#", wantErr: false},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := Region(nil, "ws", c.body, c.comment)
			if c.wantErr && err == nil {
				t.Fatalf("Region(body=%q) succeeded; want marker-in-body error", c.body)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("Region(body=%q) = %v; want nil", c.body, err)
			}
		})
	}
}

func TestCheckMergeConflict(t *testing.T) {
	cases := map[string]struct {
		a       map[string]any
		b       map[string]any
		wantErr string
	}{
		"disjoint top-level keys": {
			a: map[string]any{"model": "opus"},
			b: map[string]any{"env": map[string]any{"A": "1"}},
		},
		"disjoint nested object keys": {
			a: map[string]any{"hooks": map[string]any{"PreToolUse": []any{"a"}}},
			b: map[string]any{"hooks": map[string]any{"PostToolUse": []any{"b"}}},
		},
		"empty object with nested object is compatible": {
			a: map[string]any{"features": map[string]any{"claude": map[string]any{}}},
			b: map[string]any{"features": map[string]any{"claude": map[string]any{"version": "1"}}},
		},
		"same scalar leaf conflicts": {
			a:       map[string]any{"env": map[string]any{"A": "1"}},
			b:       map[string]any{"env": map[string]any{"A": "2"}},
			wantErr: "env.A",
		},
		"same array leaf conflicts": {
			a:       map[string]any{"hooks": map[string]any{"PostToolUse": []any{"a"}}},
			b:       map[string]any{"hooks": map[string]any{"PostToolUse": []any{"b"}}},
			wantErr: "hooks.PostToolUse",
		},
		"null vs value conflicts": {
			a:       map[string]any{"env": map[string]any{"A": nil}},
			b:       map[string]any{"env": map[string]any{"A": "1"}},
			wantErr: "env.A",
		},
		"null vs null conflicts": {
			a:       map[string]any{"stale": nil},
			b:       map[string]any{"stale": nil},
			wantErr: "stale",
		},
		"object vs scalar conflicts": {
			a:       map[string]any{"hooks": map[string]any{"PostToolUse": []any{"a"}}},
			b:       map[string]any{"hooks": "disabled"},
			wantErr: "hooks",
		},
		"scalar vs object conflicts": {
			a:       map[string]any{"hooks": "disabled"},
			b:       map[string]any{"hooks": map[string]any{"PostToolUse": []any{"a"}}},
			wantErr: "hooks",
		},
		"key containing dot is quoted safely": {
			a:       map[string]any{"features": map[string]any{"ghcr.io/a:1.0": "x"}},
			b:       map[string]any{"features": map[string]any{"ghcr.io/a:1.0": "y"}},
			wantErr: `features["ghcr.io/a:1.0"]`,
		},
		"reports lexicographically first conflict deterministically": {
			a:       map[string]any{"z": 1, "a": 1, "m": 1},
			b:       map[string]any{"z": 2, "a": 2, "m": 2},
			wantErr: "a",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			err := CheckMergeConflict(c.a, c.b)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckMergeConflict = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("CheckMergeConflict = nil; want error naming %q", c.wantErr)
			}
			if !errors.Is(err, ErrMergeConflict) {
				t.Errorf("error %v does not wrap ErrMergeConflict", err)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error = %q; want it to mention %q", err.Error(), c.wantErr)
			}
		})
	}
}

func TestMergeLeafValues(t *testing.T) {
	patch := map[string]any{
		"env": map[string]any{
			"PORT": 8080,
			"DROP": nil,
		},
		"features": map[string]any{
			"ghcr.io/anthropics/claude:1.0": map[string]any{},
		},
		"onlyDeletes": map[string]any{
			"gone": nil,
		},
		"list": []any{json.Number("42"), "ok"},
	}

	got := MergeLeafValues(patch)
	want := map[string]any{
		"env": map[string]any{
			"PORT": int64(8080),
		},
		"features": map[string]any{
			"ghcr.io/anthropics/claude:1.0": map[string]any{},
		},
		"list": []any{int64(42), "ok"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeLeafValues =\n%#v\nwant:\n%#v", got, want)
	}

	// Mutating original patch must not affect extracted copy.
	patch["env"].(map[string]any)["PORT"] = 9999
	if got["env"].(map[string]any)["PORT"] != int64(8080) {
		t.Error("MergeLeafValues aliased input map")
	}
}

func TestRemoveMergeKeys(t *testing.T) {
	cases := map[string]struct {
		format       Format
		existing     string
		owned        map[string]any
		wantChanged  bool
		wantKept     []string
		wantContains []string
		wantAbsent   []string
	}{
		"removes unmodified keys and prunes empty parent": {
			format:   FormatJSON,
			existing: `{"model":"opus","hooks":{"PostToolUse":["cmd"]}}`,
			owned: map[string]any{
				"hooks": map[string]any{"PostToolUse": []any{"cmd"}},
			},
			wantChanged:  true,
			wantContains: []string{`"model": "opus"`},
			wantAbsent:   []string{`"hooks"`, `"PostToolUse"`},
		},
		"keeps sibling keys inside parent object": {
			format:   FormatJSON,
			existing: `{"hooks":{"PreToolUse":["keep"],"PostToolUse":["drop"]}}`,
			owned: map[string]any{
				"hooks": map[string]any{"PostToolUse": []any{"drop"}},
			},
			wantChanged:  true,
			wantContains: []string{`"PreToolUse"`, `"keep"`},
			wantAbsent:   []string{`"PostToolUse"`, `"drop"`},
		},
		"keeps user-modified leaf and reports it": {
			format:   FormatJSON,
			existing: `{"env":{"A":"user-edited","B":"unchanged"}}`,
			owned: map[string]any{
				"env": map[string]any{"A": "original", "B": "unchanged"},
			},
			wantChanged:  true,
			wantKept:     []string{"env.A"},
			wantContains: []string{`"A": "user-edited"`},
			wantAbsent:   []string{`"B"`},
		},
		"all keys modified leaves file untouched without re-encoding": {
			format:   FormatYAML,
			existing: "# user comment\nport: 9090\n",
			owned:    map[string]any{"port": int64(8080)},
			wantKept: []string{"port"},
			wantContains: []string{
				"# user comment",
				"port: 9090",
			},
		},
		"matches integer across YAML int and JSON float64 representations": {
			format:       FormatYAML,
			existing:     "keep: true\nport: 8080\n",
			owned:        map[string]any{"port": float64(8080)},
			wantChanged:  true,
			wantContains: []string{"keep: true"},
			wantAbsent:   []string{"port"},
		},
		"already absent keys are clean no-op": {
			format:       FormatJSON,
			existing:     `{"model":"opus"}`,
			owned:        map[string]any{"hooks": map[string]any{"PostToolUse": []any{"x"}}},
			wantChanged:  false,
			wantContains: []string{`"model":"opus"`},
		},
		"keys containing dots are removed cleanly": {
			format:   FormatJSON,
			existing: `{"features":{"ghcr.io/a:1.0":{},"other":true}}`,
			owned: map[string]any{
				"features": map[string]any{"ghcr.io/a:1.0": map[string]any{}},
			},
			wantChanged:  true,
			wantContains: []string{`"other": true`},
			wantAbsent:   []string{`ghcr.io/a:1.0`},
		},
		"modified empty object is kept and reported with quoted key": {
			format:   FormatJSON,
			existing: `{"features":{"ghcr.io/a:1.0":{"custom":1}}}`,
			owned: map[string]any{
				"features": map[string]any{"ghcr.io/a:1.0": map[string]any{}},
			},
			wantChanged:  false,
			wantKept:     []string{`features["ghcr.io/a:1.0"]`},
			wantContains: []string{`"custom":1`},
		},
		"toml removal works": {
			format:       FormatTOML,
			existing:     "keep = \"yes\"\n\n[env]\nA = \"1\"\n",
			owned:        map[string]any{"env": map[string]any{"A": "1"}},
			wantChanged:  true,
			wantContains: []string{`keep = "yes"`},
			wantAbsent:   []string{"[env]", `A = "1"`},
		},
		"parent replaced by scalar is reported kept": {
			format:       FormatJSON,
			existing:     `{"hooks":"disabled"}`,
			owned:        map[string]any{"hooks": map[string]any{"PostToolUse": []any{"x"}}},
			wantChanged:  false,
			wantKept:     []string{"hooks"},
			wantContains: []string{`"hooks":"disabled"`},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, kept, changed, err := RemoveMergeKeys([]byte(c.existing), c.owned, c.format)
			if err != nil {
				t.Fatalf("RemoveMergeKeys: %v", err)
			}
			if changed != c.wantChanged {
				t.Errorf("changed = %v, want %v (got=%q)", changed, c.wantChanged, got)
			}
			if !slices.Equal(kept, c.wantKept) {
				t.Errorf("keptModified = %v, want %v", kept, c.wantKept)
			}
			for _, sub := range c.wantContains {
				if !strings.Contains(string(got), sub) {
					t.Errorf("updated %q missing %q", got, sub)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(string(got), sub) {
					t.Errorf("updated %q still contains %q", got, sub)
				}
			}
		})
	}
}

func TestRemoveRegion(t *testing.T) {
	cases := map[string]struct {
		existing    string
		name        string
		comment     string
		want        string
		wantRemoved bool
	}{
		"removes sole region leaving empty file": {
			existing:    "# >>> zordon: ws\nworkspaces/\n# <<< zordon: ws\n",
			name:        "ws",
			comment:     "#",
			want:        "",
			wantRemoved: true,
		},
		"removes appended region restoring exact original": {
			existing:    "node_modules/\n# >>> zordon: ws\nworkspaces/\n# <<< zordon: ws\n",
			name:        "ws",
			comment:     "#",
			want:        "node_modules/\n",
			wantRemoved: true,
		},
		"removes middle region preserving neighbors": {
			existing:    "a/\n# >>> zordon: ws\nold/\n# <<< zordon: ws\nb/\n",
			name:        "ws",
			comment:     "#",
			want:        "a/\nb/\n",
			wantRemoved: true,
		},
		"collapses double blank line around removed middle region": {
			existing:    "a/\n\n# >>> zordon: ws\nold/\n# <<< zordon: ws\n\nb/\n",
			name:        "ws",
			comment:     "#",
			want:        "a/\n\nb/\n",
			wantRemoved: true,
		},
		"trims leading blank line after removed top region": {
			existing:    "# >>> zordon: ws\nold/\n# <<< zordon: ws\n\nb/\n",
			name:        "ws",
			comment:     "#",
			want:        "b/\n",
			wantRemoved: true,
		},
		"leaves sibling region with shared prefix untouched": {
			existing:    "# >>> zordon: ignore-extra\nb/\n# <<< zordon: ignore-extra\n# >>> zordon: ignore\na/\n# <<< zordon: ignore\n",
			name:        "ignore",
			comment:     "#",
			want:        "# >>> zordon: ignore-extra\nb/\n# <<< zordon: ignore-extra\n",
			wantRemoved: true,
		},
		"supports namespaced region names and custom comment": {
			existing:    "top\n// >>> zordon: import:agentic:rules\nbody\n// <<< zordon: import:agentic:rules\n",
			name:        "import:agentic:rules",
			comment:     "//",
			want:        "top\n",
			wantRemoved: true,
		},
		"absent region is no-op": {
			existing:    "node_modules/\n",
			name:        "ws",
			comment:     "#",
			want:        "node_modules/\n",
			wantRemoved: false,
		},
		"defaults empty comment to hash": {
			existing:    "keep\n# >>> zordon: ws\nx\n# <<< zordon: ws\n",
			name:        "ws",
			comment:     "",
			want:        "keep\n",
			wantRemoved: true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, removed, err := RemoveRegion([]byte(c.existing), c.name, c.comment)
			if err != nil {
				t.Fatalf("RemoveRegion: %v", err)
			}
			if removed != c.wantRemoved {
				t.Errorf("removed = %v, want %v", removed, c.wantRemoved)
			}
			if string(got) != c.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

func TestRemoveRegion_errors(t *testing.T) {
	cases := map[string]struct {
		existing string
		name     string
		comment  string
	}{
		"unterminated region": {existing: "# >>> zordon: ws\nstuff\n", name: "ws", comment: "#"},
		"newline in name":     {existing: "", name: "a\nb", comment: "#"},
		"newline in comment":  {existing: "", name: "ws", comment: "#\n"},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if _, _, err := RemoveRegion([]byte(c.existing), c.name, c.comment); err == nil {
				t.Fatalf("RemoveRegion succeeded, want error")
			}
		})
	}
}

func TestRemoveMergeKeys_TOMLArrayOfTablesAndDatetime(t *testing.T) {
	existing := "keep = \"yes\"\ncreated = 2026-05-01T12:00:00Z\n\n[[hooks]]\nname = \"lint\"\ncmd = \"make lint\"\n"
	decoded, err := Decode([]byte(existing), FormatTOML)
	if err != nil {
		t.Fatalf("Decode TOML: %v", err)
	}
	ownedRaw := MergeLeafValues(map[string]any{
		"created": decoded["created"],
		"hooks":   decoded["hooks"],
	})
	// Simulate JSON ledger persistence round-trip.
	ledgerJSON, err := json.Marshal(ownedRaw)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var ownedFromLedger map[string]any
	if err := json.Unmarshal(ledgerJSON, &ownedFromLedger); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	got, kept, changed, err := RemoveMergeKeys([]byte(existing), ownedFromLedger, FormatTOML)
	if err != nil {
		t.Fatalf("RemoveMergeKeys: %v", err)
	}
	if !changed {
		t.Fatalf("changed = false, want true (kept=%v)", kept)
	}
	if len(kept) != 0 {
		t.Errorf("keptModified = %v, want empty", kept)
	}
	if !strings.Contains(string(got), `keep = "yes"`) {
		t.Errorf("updated TOML lost keep key:\n%s", got)
	}
	for _, gone := range []string{"created", "hooks", "lint"} {
		if strings.Contains(string(got), gone) {
			t.Errorf("updated TOML still contains %q:\n%s", gone, got)
		}
	}
}

func TestRegion_rejectsForeignMarkerInjection(t *testing.T) {
	cases := map[string]struct {
		body    string
		comment string
	}{
		"foreign open marker same comment":  {body: "# >>> zordon: other", comment: "#"},
		"foreign close marker same comment": {body: "# <<< zordon: import:b:rules", comment: "#"},
		"foreign marker different comment":  {body: "// >>> zordon: other", comment: "#"},
		"hash marker inside slash region":   {body: "# <<< zordon: guide", comment: "//"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			if _, err := Region(nil, "ws", c.body, c.comment); err == nil {
				t.Fatalf("Region accepted foreign marker %q, want error", c.body)
			}
		})
	}
}

func TestRegion_CRLFTrimming(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"only crlf":                 {body: "\r\n", want: "# >>> zordon: ws\n# <<< zordon: ws\n"},
		"leading and trailing crlf": {body: "\r\nline1\r\n", want: "# >>> zordon: ws\nline1\n# <<< zordon: ws\n"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := Region(nil, "ws", c.body, "#")
			if err != nil {
				t.Fatalf("Region: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestDecode_edgeCases(t *testing.T) {
	t.Run("trailing JSON tokens rejected", func(t *testing.T) {
		for _, raw := range []string{`{"a":1}{"b":2}`, `{"a":1} trailing`, "{\"a\":1}\n<<<<<<< HEAD\n"} {
			if _, err := Decode([]byte(raw), FormatJSON); err == nil {
				t.Errorf("Decode(%q) succeeded, want trailing JSON error", raw)
			}
		}
	})

	t.Run("multi-doc YAML rejected", func(t *testing.T) {
		if _, err := Decode([]byte("a: 1\n---\nb: 2\n"), FormatYAML); err == nil {
			t.Fatal("Decode(multi-doc YAML) succeeded, want error")
		}
	})

	t.Run("comment-only YAML decodes to empty object", func(t *testing.T) {
		got, err := Decode([]byte("# just a comment\n"), FormatYAML)
		if err != nil {
			t.Fatalf("Decode(comment-only YAML): %v", err)
		}
		if len(got) != 0 {
			t.Errorf("got %#v, want empty map", got)
		}
	})

	t.Run("YAML non-string nested map keys refuse merge instead of wiping", func(t *testing.T) {
		existing := "ports:\n  8080: http\n"
		_, err := Merge([]byte(existing), map[string]any{"ports": map[string]any{"9090": "metrics"}}, FormatYAML)
		if err == nil || !strings.Contains(err.Error(), "non-string map keys") {
			t.Fatalf("Merge error = %v, want non-string map keys error", err)
		}
	})
}

func TestRemoveMergeKeys_largeIntAndTOMLTimezone(t *testing.T) {
	t.Run("large int64 preserved across comparison", func(t *testing.T) {
		const big int64 = 9007199254740993 // 2^53 + 1
		existing := `{"big":9007199254740993,"keep":true}`
		got, kept, changed, err := RemoveMergeKeys([]byte(existing), map[string]any{"big": big}, FormatJSON)
		if err != nil || !changed || len(kept) != 0 {
			t.Fatalf("RemoveMergeKeys = (%q, kept=%v, changed=%v, err=%v)", got, kept, changed, err)
		}
		if strings.Contains(string(got), "9007199254740993") {
			t.Errorf("big int64 was not removed: %s", got)
		}
	})

	t.Run("TOML timezone offset normalizes to UTC", func(t *testing.T) {
		existing := "keep = true\nts = 2026-05-01T14:00:00+02:00\n"
		owned := map[string]any{"ts": "2026-05-01T12:00:00Z"}
		got, kept, changed, err := RemoveMergeKeys([]byte(existing), owned, FormatTOML)
		if err != nil || !changed || len(kept) != 0 {
			t.Fatalf("RemoveMergeKeys = (%q, kept=%v, changed=%v, err=%v)", got, kept, changed, err)
		}
		if strings.Contains(string(got), "ts") {
			t.Errorf("ts was not removed: %s", got)
		}
	})

	t.Run("TOML list of objects with nil optional fields cleans up cleanly", func(t *testing.T) {
		patch := map[string]any{
			"items": []any{
				map[string]any{"name": "a", "note": nil},
				map[string]any{"name": "b", "note": "present"},
			},
		}
		merged, err := Merge(nil, patch, FormatTOML)
		if err != nil {
			t.Fatalf("Merge(TOML): %v", err)
		}
		owned := MergeLeafValuesForFormat(patch, FormatTOML)
		got, kept, changed, err := RemoveMergeKeys(merged, owned, FormatTOML)
		if err != nil || !changed || len(kept) != 0 {
			t.Fatalf("RemoveMergeKeys(TOML) = (%q, kept=%v, changed=%v, err=%v)", got, kept, changed, err)
		}
		if strings.TrimSpace(string(got)) != "" {
			t.Errorf("expected empty TOML after removing owned items, got:\n%s", got)
		}
		legacyOwned := MergeLeafValues(patch)
		got2, kept2, changed2, err := RemoveMergeKeys(merged, legacyOwned, FormatTOML)
		if err != nil || !changed2 || len(kept2) != 0 {
			t.Fatalf("RemoveMergeKeys(legacy TOML owned) = (%q, kept=%v, changed=%v, err=%v)", got2, kept2, changed2, err)
		}
	})

	t.Run("null-only nested merge patch does not materialize empty parent on missing key", func(t *testing.T) {
		got, err := Merge(nil, map[string]any{
			"env":     map[string]any{"DEPRECATED": nil},
			"servers": map[string]any{"s1": map[string]any{"note": nil}},
		}, FormatJSON)
		if err != nil {
			t.Fatalf("Merge: %v", err)
		}
		if strings.TrimSpace(string(got)) != "{}" {
			t.Errorf("Merge(null-only nested) = %q, want {}", got)
		}
		gotEmpty, err := Merge(nil, map[string]any{"hooks": map[string]any{}}, FormatJSON)
		if err != nil {
			t.Fatalf("Merge(explicit empty): %v", err)
		}
		if !strings.Contains(string(gotEmpty), `"hooks": {}`) {
			t.Errorf("Merge(explicit empty) = %q, want hooks: {}", gotEmpty)
		}
	})
}

func TestRegion_wave2Hardening(t *testing.T) {
	t.Run("rejects whitespace in comment prefix", func(t *testing.T) {
		for _, bad := range []string{"   ", "\t", "<!-- ", "/* "} {
			if _, err := Region(nil, "m", "body", bad); err == nil {
				t.Errorf("Region accepted comment %q, want error", bad)
			}
			if _, _, err := RemoveRegion([]byte(bad+" >>> zordon: m\nbody\n"+bad+" <<< zordon: m\n"), "m", bad); err == nil {
				t.Errorf("RemoveRegion accepted comment %q, want error", bad)
			}
		}
	})

	t.Run("rejects foreign marker with non-hash prefix", func(t *testing.T) {
		body := "<!-- >>> zordon: import:fa:a\npwned\n<!-- <<< zordon: import:fa:a"
		if _, err := Region(nil, "import:fb:b", body, "#"); err == nil {
			t.Fatal("Region accepted foreign marker with <!-- prefix, want error")
		}
	})

	t.Run("rejects orphaned closing marker in Region and RemoveRegion", func(t *testing.T) {
		orphan := []byte("old body\n# <<< zordon: foo\n")
		if _, err := Region(orphan, "foo", "new", "#"); err == nil {
			t.Fatal("Region accepted orphaned closing marker, want error")
		}
		if _, _, err := RemoveRegion(orphan, "foo", "#"); err == nil {
			t.Fatal("RemoveRegion accepted orphaned closing marker, want error")
		}
	})
}

func TestApplyJQ_expressionsAndFormats(t *testing.T) {
	t.Run("permissions.deny unique union across JSON, YAML, and TOML", func(t *testing.T) {
		expr := `.permissions.deny = ((.permissions.deny // []) + ["Read(.env)", "Read(.secrets/*)"] | unique)`
		cases := map[string]struct {
			format   Format
			existing string
		}{
			"empty JSON":    {format: FormatJSON, existing: ""},
			"existing JSON": {format: FormatJSON, existing: `{"permissions":{"deny":["Read(.env)","Bash(rm -rf *)"]},"user":true}`},
			"empty YAML":    {format: FormatYAML, existing: ""},
			"existing YAML": {format: FormatYAML, existing: "permissions:\n  deny:\n    - Bash(rm -rf *)\nuser: true\n"},
			"empty TOML":    {format: FormatTOML, existing: ""},
			"existing TOML": {format: FormatTOML, existing: "user = true\n\n[permissions]\ndeny = [\"Bash(rm -rf *)\"]\n"},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				got, err := ApplyJQ([]byte(c.existing), []JQStep{{Expr: expr, Label: "deny"}}, c.format)
				if err != nil {
					t.Fatalf("ApplyJQ(%s): %v", hint, err)
				}
				decoded, err := Decode(got, c.format)
				if err != nil {
					t.Fatalf("Decode output: %v", err)
				}
				perms, _ := decoded["permissions"].(map[string]any)
				deny, _ := perms["deny"].([]any)
				if len(deny) < 2 {
					t.Fatalf("deny = %#v, want at least 2 entries", deny)
				}
				got2, err := ApplyJQ(got, []JQStep{{Expr: expr, Label: "deny"}}, c.format)
				if err != nil {
					t.Fatalf("second ApplyJQ: %v", err)
				}
				if string(got) != string(got2) {
					t.Errorf("second ApplyJQ drifted:\nfirst:\n%s\nsecond:\n%s", got, got2)
				}
			})
		}
	})

	t.Run("hooks.PostToolUse upsert by matcher in 3-step pipeline preserving user keys", func(t *testing.T) {
		existing := `{
  "userCustom": "keep-me",
  "legacy": "drop-me",
  "hooks": {
    "PostToolUse": [
      {"matcher": "UserTool", "hooks": [{"type": "command", "command": "echo user"}]},
      {"matcher": "Edit|Write", "hooks": [{"type": "command", "command": "old-gofmt"}]}
    ]
  },
  "tags": ["keep", "drop-me"]
}`
		step1 := `
.hooks.PostToolUse = (
  ((.hooks.PostToolUse // []) | map(select(.matcher != "Edit|Write")))
  + [{"matcher": "Edit|Write", "hooks": [{"type": "command", "command": "gofmt -w"}]}]
)`
		step2 := `
.hooks.PostToolUse = (
  ((.hooks.PostToolUse // []) | map(select(.matcher != "Bash")))
  + [{"matcher": "Bash", "hooks": [{"type": "command", "command": "audit-bash"}]}]
)`
		step3 := `
del(.legacy)
| .tags = ((.tags // []) | map(select(. != "drop-me")))
| .mode = (if .userCustom == "keep-me" then "custom" else "default" end)
`
		got, err := ApplyJQ([]byte(existing), []JQStep{
			{Expr: step1, Label: "agentic_core"},
			{Expr: step2, Label: "team_security"},
			{Expr: step3, Label: "cleanup"},
		}, FormatJSON)
		if err != nil {
			t.Fatalf("ApplyJQ pipeline: %v", err)
		}
		text := string(got)
		for _, want := range []string{`"userCustom": "keep-me"`, `"matcher": "UserTool"`, `"gofmt -w"`, `"audit-bash"`, `"mode": "custom"`} {
			if !strings.Contains(text, want) {
				t.Errorf("output missing %q:\n%s", want, text)
			}
		}
		for _, forbid := range []string{`"legacy"`, `"old-gofmt"`, `"drop-me"`} {
			if strings.Contains(text, forbid) {
				t.Errorf("output still contains %q:\n%s", forbid, text)
			}
		}
	})
}

func TestApplyJQ_rejectionsAndSecurity(t *testing.T) {
	t.Run("rejects non-idempotent expression", func(t *testing.T) {
		_, err := ApplyJQ([]byte(`{}`), []JQStep{{Expr: `.items += ["x"]`, Label: "append"}}, FormatJSON)
		if !errors.Is(err, ErrJQNotIdempotent) {
			t.Fatalf("ApplyJQ(non-idempotent) err = %v, want ErrJQNotIdempotent", err)
		}
	})

	t.Run("env and $ENV cannot read OS environment", func(t *testing.T) {
		t.Setenv("ZORDON_JQ_SECRET_TEST", "super-secret-value")
		got, err := ApplyJQ([]byte(`{}`), []JQStep{{Expr: `.leaked = ($ENV.ZORDON_JQ_SECRET_TEST // env.ZORDON_JQ_SECRET_TEST // "blocked")`, Label: "env-check"}}, FormatJSON)
		if err != nil {
			return
		}
		if strings.Contains(string(got), "super-secret-value") {
			t.Fatalf("ApplyJQ leaked OS environment variable:\n%s", got)
		}
		if !strings.Contains(string(got), `"leaked": "blocked"`) {
			t.Errorf("unexpected env output:\n%s", got)
		}
	})

	t.Run("infinite loop times out cleanly", func(t *testing.T) {
		_, err := applyJQWithTimeout([]byte(`{}`), []JQStep{{Expr: `until(false; .)`, Label: "spin"}}, FormatJSON, 50*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "spin") {
			t.Fatalf("applyJQWithTimeout(infinite loop) err = %v, want timeout error naming 'spin'", err)
		}
	})

	cases := map[string]struct {
		expr    string
		wantSub string
	}{
		"zero outputs":      {expr: `empty`, wantSub: "no output"},
		"multiple outputs":  {expr: `., .`, wantSub: "multiple outputs"},
		"string output":     {expr: `"not-an-object"`, wantSub: "must produce an object"},
		"array output":      {expr: `[1, 2, 3]`, wantSub: "must produce an object"},
		"null output":       {expr: `null`, wantSub: "must produce an object"},
		"runtime type err":  {expr: `1 + "a"`, wantSub: "bad-step"},
		"invalid jq syntax": {expr: `.foo[`, wantSub: "parse jq"},
	}
	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			_, err := ApplyJQ([]byte(`{}`), []JQStep{{Expr: c.expr, Label: "bad-step"}}, FormatJSON)
			if err == nil || !strings.Contains(err.Error(), c.wantSub) {
				t.Fatalf("ApplyJQ(%q) err = %v, want substring %q", c.expr, err, c.wantSub)
			}
		})
	}
}
