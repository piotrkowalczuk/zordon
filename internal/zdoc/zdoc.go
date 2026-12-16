// Package zdoc reads and writes the structured configuration documents
// zordon generates into a workspace — JSON, YAML and TOML.
//
// It owns two write modes that differ in who owns the file. Encode replaces a
// whole document zordon authored. Merge and Region change a fragment of a
// document somebody else owns (a committed .claude/settings.json, a
// .gitignore), leaving everything around that fragment untouched. Both are
// idempotent: re-applying an unchanged manifest yields byte-identical output,
// which is what lets `zordon workspace apply` run as often as it likes.
//
// Caveat for the fragment modes: YAML and TOML round-trip through Go
// libraries that do not preserve comments or original formatting, so merging
// into a hand-written file of those formats rewrites it. JSON has no comments
// to lose.
package zdoc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/itchyny/gojq"
	"gopkg.in/yaml.v3"
)

// ErrMergeConflict reports two merge patches writing to the same leaf key path.
var ErrMergeConflict = errors.New("merge conflict")

// ErrJQNotIdempotent reports a jq pipeline whose second application changes
// the document produced by the first application.
var ErrJQNotIdempotent = errors.New("jq expression is not idempotent")

// JQStep is one compiled jq transformation step in an ApplyJQ pipeline.
type JQStep struct {
	Expr  string
	Label string
}

type Format string

const (
	FormatJSON Format = "json"
	FormatYAML Format = "yaml"
	FormatTOML Format = "toml"
)

// FormatOf maps a file path to the format its extension implies. ok is false
// for an extension with no structured reader, which callers turn into an
// error naming the formats that do work.
func FormatOf(path string) (f Format, ok bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return FormatJSON, true
	case ".yaml", ".yml":
		return FormatYAML, true
	case ".toml":
		return FormatTOML, true
	}
	return "", false
}

// Formats lists every supported format, for error messages.
func Formats() []string { return []string{string(FormatJSON), string(FormatYAML), string(FormatTOML)} }

// Encode serializes a plain Go tree. Object keys are sorted by every encoder,
// so the output is a pure function of the input.
func Encode(v any, f Format) ([]byte, error) {
	switch f {
	case FormatJSON:
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(b, '\n'), nil
	case FormatYAML:
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case FormatTOML:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("top level must be an object, got %T", v)
		}
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(m); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	return nil, fmt.Errorf("unknown format %q", f)
}

// Decode parses a document into a plain Go tree. Empty input decodes to an
// empty object so a merge into a file that does not exist yet behaves like a
// merge into an empty one.
func Decode(b []byte, f Format) (map[string]any, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, nil
	}
	var v any
	switch f {
	case FormatJSON:
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber() // keeps 8080 an integer instead of float64
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			if err == nil {
				return nil, errors.New("unexpected trailing JSON content")
			}
			return nil, fmt.Errorf("unexpected trailing JSON content: %w", err)
		}
		v = normalizeJSON(v)
	case FormatYAML:
		dec := yaml.NewDecoder(bytes.NewReader(b))
		if err := dec.Decode(&v); err != nil {
			if errors.Is(err, io.EOF) {
				return map[string]any{}, nil
			}
			return nil, err
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			if err == nil {
				return nil, errors.New("multi-document YAML is not supported")
			}
			return nil, fmt.Errorf("unexpected trailing YAML document: %w", err)
		}
		if v == nil {
			return map[string]any{}, nil
		}
	case FormatTOML:
		if err := toml.Unmarshal(b, &v); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown format %q", f)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("top level must be an object, got %T", v)
	}
	return m, nil
}

// Merge applies patch to existing as an RFC 7386 JSON Merge Patch and
// re-encodes the result: objects merge key by key, any other value (a scalar,
// a whole array) replaces what was there, and a null deletes its key.
//
// Array replacement is what makes this idempotent, and it is the trade: a
// patch cannot append one entry to a list the user also writes to — it owns
// the list or it does not touch it.
func Merge(existing []byte, patch any, f Format) ([]byte, error) {
	target, err := Decode(existing, f)
	if err != nil {
		return nil, err
	}
	p, ok := patch.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("patch must be an object, got %T", patch)
	}
	merged, err := mergePatch(target, p)
	if err != nil {
		return nil, err
	}
	return Encode(merged, f)
}

// ApplyJQ decodes existing in format f, runs each jq expression in steps
// sequentially with no OS environment or filesystem access, verifies that
// running the pipeline a second time yields an identical document, and encodes
// the result back to f.
func ApplyJQ(existing []byte, steps []JQStep, f Format) ([]byte, error) {
	return applyJQWithTimeout(existing, steps, f, defaultJQTimeout)
}

// Region replaces the block delimited by zordon's markers for name, appending
// it when absent. This is the text-file counterpart of Merge: it owns a
// marked span and nothing else, which is what keeps repeated applies from
// stacking copies of the same lines.
func Region(existing []byte, name, body, comment string) ([]byte, error) {
	if comment == "" {
		comment = "#"
	}
	if strings.ContainsAny(name, "\r\n") {
		return nil, fmt.Errorf("region name %q contains a newline", name)
	}
	if strings.ContainsAny(comment, " \t\r\n") {
		return nil, fmt.Errorf("region comment prefix %q must not contain whitespace", comment)
	}
	openMark := fmt.Sprintf("%s >>> zordon: %s", comment, name)
	closeMark := fmt.Sprintf("%s <<< zordon: %s", comment, name)
	for line := range strings.SplitSeq(body, "\n") {
		if trimmed := strings.TrimRight(line, "\r"); isZordonMarkerLine(trimmed, comment) {
			return nil, fmt.Errorf("region %q body contains marker line %q", name, trimmed)
		}
	}

	block := openMark + "\n"
	if body = trimEdgeLineEndings(body); body != "" {
		block += body + "\n"
	}
	block += closeMark + "\n"

	// Markers match whole LINES, never substrings. An unanchored search would
	// let region "ignore" latch onto "ignore-extra"'s markers and swallow that
	// region whole, and would mistake prose quoting a marker for the real one.
	lines := strings.Split(string(existing), "\n")
	start, end := -1, -1
	for i := range lines {
		switch strings.TrimRight(lines[i], "\r") {
		case openMark:
			if start < 0 {
				start = i
			}
		case closeMark:
			if start < 0 {
				return nil, fmt.Errorf("region %q has a closing marker %q without a preceding %q", name, closeMark, openMark)
			}
			if end < 0 {
				end = i
			}
		}
	}

	if start < 0 {
		text := string(existing)
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return []byte(text + block), nil
	}
	if end < 0 {
		return nil, fmt.Errorf("region %q has an opening marker but no %q", name, closeMark)
	}
	out := make([]string, 0, len(lines))
	out = append(out, lines[:start]...)
	out = append(out, strings.Split(strings.TrimSuffix(block, "\n"), "\n")...)
	out = append(out, lines[end+1:]...)
	return []byte(strings.Join(out, "\n")), nil
}

// CheckMergeConflict reports whether two RFC 7386 merge patches write to any
// overlapping leaf key path. Disjoint object subtrees compose cleanly; scalars,
// arrays, nulls, or object-vs-non-object collisions at the same path return an
// error wrapping ErrMergeConflict that names the offending key path.
func CheckMergeConflict(a, b map[string]any) error {
	return checkMergeConflict(a, b, nil)
}

// MergeLeafValues returns a canonical deep copy of patch holding the leaf
// values owned by that patch (scalars, arrays, and explicit empty objects),
// omitting RFC 7386 null deletions and branches that contain only null
// deletions. Preserving the nested object structure avoids any delimiter
// ambiguity for keys containing dots or slashes.
func MergeLeafValues(patch map[string]any) map[string]any {
	return MergeLeafValuesForFormat(patch, FormatJSON)
}

// MergeLeafValuesForFormat returns a canonical deep copy of patch holding the
// leaf values owned by that patch in the representation produced by format f
// (for TOML, nil fields inside embedded objects/arrays are omitted because
// TOML has no null value).
func MergeLeafValuesForFormat(patch map[string]any, f Format) map[string]any {
	if len(patch) == 0 {
		return map[string]any{}
	}
	out, _ := extractOwnedLeaves(patch, f == FormatTOML)
	if out == nil {
		return map[string]any{}
	}
	return out
}

// RemoveMergeKeys removes leaf keys recorded in owned from existing only when
// the current value still matches what zordon wrote. Keys whose values were
// modified by the user are left intact and reported in keptModified. Parent
// objects that become empty as a result of removals are pruned.
func RemoveMergeKeys(existing []byte, owned map[string]any, f Format) (updated []byte, keptModified []string, changed bool, err error) {
	if len(owned) == 0 || len(bytes.TrimSpace(existing)) == 0 {
		return existing, nil, false, nil
	}
	target, err := Decode(existing, f)
	if err != nil {
		return nil, nil, false, err
	}
	removed := removeOwnedKeys(target, owned, nil, &keptModified, f == FormatTOML)
	if !removed {
		return existing, keptModified, false, nil
	}
	encoded, err := Encode(target, f)
	if err != nil {
		return nil, nil, false, err
	}
	return encoded, keptModified, true, nil
}

// RemoveRegion removes the marker-delimited span for name from existing,
// preserving all surrounding text. Returns removed=false when the region is
// absent, and an error if the opening marker is unterminated, a closing marker
// is orphaned, or name/comment is invalid.
func RemoveRegion(existing []byte, name, comment string) (updated []byte, removed bool, err error) {
	if comment == "" {
		comment = "#"
	}
	if strings.ContainsAny(name, "\r\n") {
		return nil, false, fmt.Errorf("region name %q contains a newline", name)
	}
	if strings.ContainsAny(comment, " \t\r\n") {
		return nil, false, fmt.Errorf("region comment prefix %q must not contain whitespace", comment)
	}
	openMark := fmt.Sprintf("%s >>> zordon: %s", comment, name)
	closeMark := fmt.Sprintf("%s <<< zordon: %s", comment, name)

	lines := strings.Split(string(existing), "\n")
	start, end := -1, -1
	for i := range lines {
		switch strings.TrimRight(lines[i], "\r") {
		case openMark:
			if start < 0 {
				start = i
			}
		case closeMark:
			if start < 0 {
				return nil, false, fmt.Errorf("region %q has a closing marker %q without a preceding %q", name, closeMark, openMark)
			}
			if end < 0 {
				end = i
			}
		}
	}
	if start < 0 {
		return existing, false, nil
	}
	if end < 0 {
		return nil, false, fmt.Errorf("region %q has an opening marker but no %q", name, closeMark)
	}

	before := lines[:start]
	after := lines[end+1:]
	if len(before) == 0 {
		if len(after) > 1 && strings.TrimRight(after[0], "\r") == "" {
			after = after[1:]
		}
		return []byte(strings.Join(after, "\n")), true, nil
	}
	if len(after) == 0 {
		return []byte(strings.Join(before, "\n") + "\n"), true, nil
	}
	if len(after) > 1 && strings.TrimRight(before[len(before)-1], "\r") == "" && strings.TrimRight(after[0], "\r") == "" {
		after = after[1:]
	}
	out := make([]string, 0, len(before)+len(after))
	out = append(out, before...)
	out = append(out, after...)
	return []byte(strings.Join(out, "\n")), true, nil
}

const defaultJQTimeout = 2 * time.Second

func applyJQWithTimeout(existing []byte, steps []JQStep, f Format, timeout time.Duration) ([]byte, error) {
	if len(steps) == 0 {
		return existing, nil
	}
	target, err := Decode(existing, f)
	if err != nil {
		return nil, err
	}
	compiled := make([]*gojq.Code, len(steps))
	for i, step := range steps {
		q, err := gojq.Parse(step.Expr)
		if err != nil {
			return nil, jqStepErr(step, fmt.Errorf("parse jq expression: %w", err))
		}
		code, err := gojq.Compile(q, gojq.WithEnvironLoader(nil))
		if err != nil {
			return nil, jqStepErr(step, fmt.Errorf("compile jq expression: %w", err))
		}
		compiled[i] = code
	}

	input1, err := toJQValue(target)
	if err != nil {
		return nil, err
	}
	out1, err := runJQSteps(input1.(map[string]any), steps, compiled, timeout)
	if err != nil {
		return nil, err
	}
	encoded1, err := Encode(out1, f)
	if err != nil {
		return nil, err
	}

	decoded1, err := Decode(encoded1, f)
	if err != nil {
		return nil, err
	}
	input2, err := toJQValue(decoded1)
	if err != nil {
		return nil, err
	}
	out2, err := runJQSteps(input2.(map[string]any), steps, compiled, timeout)
	if err != nil {
		return nil, err
	}
	encoded2, err := Encode(out2, f)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(encoded1, encoded2) || !reflect.DeepEqual(normalizeValue(out1), normalizeValue(out2)) {
		return nil, fmt.Errorf("%w: applying the expression a second time changed the output", ErrJQNotIdempotent)
	}
	return encoded1, nil
}

func runJQSteps(doc map[string]any, steps []JQStep, compiled []*gojq.Code, timeout time.Duration) (map[string]any, error) {
	cur := doc
	for i, code := range compiled {
		step := steps[i]
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		iter := code.RunWithContext(ctx, cur)
		v, ok := iter.Next()
		if !ok {
			cancel()
			return nil, jqStepErr(step, errors.New("jq expression produced no output"))
		}
		if err, isErr := v.(error); isErr {
			timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
			cancel()
			if timedOut {
				return nil, jqStepErr(step, fmt.Errorf("jq expression timed out after %s", timeout))
			}
			return nil, jqStepErr(step, err)
		}
		if extra, more := iter.Next(); more {
			timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
			cancel()
			if timedOut {
				return nil, jqStepErr(step, fmt.Errorf("jq expression timed out after %s", timeout))
			}
			if err, isErr := extra.(error); isErr {
				return nil, jqStepErr(step, err)
			}
			return nil, jqStepErr(step, errors.New("jq expression produced multiple outputs (must produce exactly one object)"))
		}
		cancel()
		next, ok := v.(map[string]any)
		if !ok {
			return nil, jqStepErr(step, fmt.Errorf("jq expression must produce an object, got %T", v))
		}
		cur = next
	}
	return cur, nil
}

func jqStepErr(step JQStep, err error) error {
	if step.Label == "" {
		return err
	}
	return fmt.Errorf("%s: %w", step.Label, err)
}

// toJQValue deep-copies and converts Go values decoded from JSON/YAML/TOML
// into the exact value types accepted by gojq (nil, bool, int, float64,
// *big.Int, string, []any, map[string]any).
func toJQValue(v any) (any, error) {
	switch t := v.(type) {
	case nil, bool, int, float64, *big.Int, string:
		return t, nil
	case int32:
		return int(t), nil
	case int64:
		if t >= math.MinInt && t <= math.MaxInt {
			return int(t), nil
		}
		return big.NewInt(t), nil
	case uint:
		if uint64(t) <= math.MaxInt {
			return int(t), nil
		}
		return new(big.Int).SetUint64(uint64(t)), nil
	case uint32:
		return int(t), nil
	case uint64:
		if t <= math.MaxInt {
			return int(t), nil
		}
		return new(big.Int).SetUint64(t), nil
	case float32:
		return float64(t), nil
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return toJQValue(i)
		}
		if f, err := t.Float64(); err == nil {
			return f, nil
		}
		return t.String(), nil
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano), nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			ce, err := toJQValue(e)
			if err != nil {
				return nil, err
			}
			out[k] = ce
		}
		return out, nil
	case map[any]any:
		return nil, errors.New("document contains non-string map keys")
	case []map[string]any:
		out := make([]any, len(t))
		for i, m := range t {
			cm, err := toJQValue(m)
			if err != nil {
				return nil, err
			}
			out[i] = cm
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			ce, err := toJQValue(e)
			if err != nil {
				return nil, err
			}
			out[i] = ce
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported value type %T for jq", v)
	}
}

func checkMergeConflict(a, b map[string]any, prefix []string) error {
	for _, k := range slices.Sorted(maps.Keys(a)) {
		vb, ok := b[k]
		if !ok {
			continue
		}
		va := a[k]
		next := append(slices.Clip(prefix), k)
		am, aMap := va.(map[string]any)
		bm, bMap := vb.(map[string]any)
		if aMap && bMap {
			if err := checkMergeConflict(am, bm, next); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("%w on key %s", ErrMergeConflict, formatKeyPath(next))
	}
	return nil
}

func extractOwnedLeaves(m map[string]any, stripTOMLNil bool) (map[string]any, bool) {
	if len(m) == 0 {
		return map[string]any{}, true
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			if len(sub) == 0 {
				out[k] = map[string]any{}
				continue
			}
			extracted, keep := extractOwnedLeaves(sub, stripTOMLNil)
			if keep {
				out[k] = extracted
			}
			continue
		}
		nv := normalizeValue(v)
		if stripTOMLNil {
			nv = stripNilMapEntries(nv)
		}
		out[k] = nv
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func removeOwnedKeys(target, owned map[string]any, prefix []string, keptModified *[]string, stripTOMLNil bool) bool {
	removed := false
	for _, k := range slices.Sorted(maps.Keys(owned)) {
		ownedVal := owned[k]
		curVal, exists := target[k]
		if !exists {
			continue
		}
		next := append(slices.Clip(prefix), k)
		if ownedSub, ok := ownedVal.(map[string]any); ok && len(ownedSub) > 0 {
			curSub, ok := curVal.(map[string]any)
			if !ok {
				*keptModified = append(*keptModified, formatKeyPath(next))
				continue
			}
			if removeOwnedKeys(curSub, ownedSub, next, keptModified, stripTOMLNil) {
				removed = true
				if len(curSub) == 0 {
					delete(target, k)
				}
			}
			continue
		}
		cmpOwned := normalizeValue(ownedVal)
		if stripTOMLNil {
			cmpOwned = stripNilMapEntries(cmpOwned)
		}
		if reflect.DeepEqual(normalizeValue(curVal), cmpOwned) {
			delete(target, k)
			removed = true
		} else {
			*keptModified = append(*keptModified, formatKeyPath(next))
		}
	}
	return removed
}

func stripNilMapEntries(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			if e == nil {
				continue
			}
			out[k] = stripNilMapEntries(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = stripNilMapEntries(e)
		}
		return out
	}
	return v
}

func formatKeyPath(parts []string) string {
	var b strings.Builder
	for i, p := range parts {
		needsQuote := p == "" || strings.ContainsAny(p, ". \t\r\n[]\"")
		if needsQuote {
			fmt.Fprintf(&b, "[%q]", p)
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(p)
	}
	return b.String()
}

// normalizeValue canonicalizes numeric and container representations across
// JSON, YAML, TOML, and cty so value comparisons are format-independent.
func normalizeValue(v any) any {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		if f, err := t.Float64(); err == nil {
			return normalizeFloat(f)
		}
		return t.String()
	case int:
		return int64(t)
	case int32:
		return int64(t)
	case int64:
		return t
	case uint:
		if uint64(t) <= math.MaxInt64 {
			return int64(t)
		}
		return uint64(t)
	case uint32:
		return int64(t)
	case uint64:
		if t <= math.MaxInt64 {
			return int64(t)
		}
		return t
	case float32:
		return normalizeFloat(float64(t))
	case float64:
		return normalizeFloat(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = normalizeValue(e)
		}
		return out
	case []map[string]any:
		out := make([]any, len(t))
		for i, m := range t {
			out[i] = normalizeValue(m)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = normalizeValue(e)
		}
		return out
	case time.Time:
		return t.UTC().Format(time.RFC3339Nano)
	}
	return v
}

func normalizeFloat(f float64) any {
	const maxInt64Float = 9223372036854775808.0 // 2^63
	if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= -maxInt64Float && f < maxInt64Float && math.Trunc(f) == f {
		return int64(f)
	}
	return f
}

func isZordonMarkerLine(line, comment string) bool {
	if strings.HasPrefix(line, comment+" >>> zordon:") || strings.HasPrefix(line, comment+" <<< zordon:") {
		return true
	}
	for _, tok := range []string{" >>> zordon:", " <<< zordon:"} {
		if before, _, ok := strings.Cut(line, tok); ok && before != "" && !strings.ContainsAny(before, " \t") {
			return true
		}
	}
	return false
}

func trimEdgeLineEndings(s string) string {
	for {
		switch {
		case strings.HasPrefix(s, "\r\n"):
			s = s[2:]
		case strings.HasPrefix(s, "\n"):
			s = s[1:]
		default:
			goto trimRight
		}
	}
trimRight:
	for {
		switch {
		case strings.HasSuffix(s, "\r\n"):
			s = s[:len(s)-2]
		case strings.HasSuffix(s, "\n"):
			s = s[:len(s)-1]
		default:
			return s
		}
	}
}

func mergePatch(target map[string]any, patch map[string]any) (map[string]any, error) {
	if target == nil {
		target = map[string]any{}
	}
	for k, v := range patch {
		if v == nil {
			delete(target, k)
			continue
		}
		sub, ok := v.(map[string]any)
		if !ok {
			target[k] = v
			continue
		}
		if _, nonStr := target[k].(map[any]any); nonStr {
			return nil, fmt.Errorf("cannot merge into key %q: existing object has non-string map keys", k)
		}
		prev, prevMap := target[k].(map[string]any)
		if !prevMap && target[k] == nil && isNullOnlyPatch(sub) {
			continue
		}
		merged, err := mergePatch(prev, sub)
		if err != nil {
			return nil, err
		}
		target[k] = merged
	}
	return target, nil
}

// isNullOnlyPatch reports whether patch is a non-empty map whose entries are
// all RFC 7386 null deletions (or recursively null-only maps). An explicit
// empty map {} returns false so empty-object patches still materialize {}.
func isNullOnlyPatch(patch map[string]any) bool {
	if len(patch) == 0 {
		return false
	}
	for _, v := range patch {
		if v == nil {
			continue
		}
		sub, ok := v.(map[string]any)
		if !ok || !isNullOnlyPatch(sub) {
			return false
		}
	}
	return true
}

// normalizeJSON turns the json.Number values UseNumber produces back into
// concrete Go numbers, so a re-encode writes 8080 rather than "8080".
func normalizeJSON(v any) any {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		if f, err := t.Float64(); err == nil {
			return f
		}
		return t.String()
	case map[string]any:
		for k, e := range t {
			t[k] = normalizeJSON(e)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = normalizeJSON(e)
		}
		return t
	}
	return v
}
