package zfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	ErrEmptyPath    = errors.New("path cannot be empty")
	ErrAbsolutePath = errors.New("path must be relative")
	ErrPathEscape   = errors.New("path escapes base directory")
	ErrDeniedPath   = errors.New("path denied by policy")
)

// Path is a sanitized and validated filesystem path produced by a PathBuilder.
// Because its fields are unexported, callers cannot construct a Path without
// passing through the builder's strategies.
type Path struct {
	lexical string
	real    string
}

// String returns the cleaned lexical path (preserving the builder's base
// spelling and safe for unlinking symlinks without traversing them).
func (p Path) String() string {
	return p.revealLexical()
}

// Real returns the symlink-evaluated path when resolved by a strategy, or the
// cleaned lexical path otherwise.
func (p Path) Real() string {
	_ = p.revealLexical()
	if p.real != "" {
		return p.real
	}
	return p.lexical
}

func (p Path) Exists() bool {
	return Exists(p.revealLexical())
}

func (p Path) Missing() bool {
	return Missing(p.revealLexical())
}

func (p Path) Stat() (FileInfo, error) {
	return Stat(p.revealLexical())
}

func (p Path) ReadDir() ([]os.DirEntry, error) {
	return ReadDir(p.revealLexical())
}

func (p Path) Read() ([]byte, error) {
	return Read(p.Real())
}

func (p Path) WriteAtomic(data []byte) error {
	return AtomicWrite(p.Real(), data)
}

func (p Path) WriteAtomicKeepingMode(data []byte) error {
	return AtomicWriteKeepingMode(p.Real(), data)
}

func (p Path) EnsureDir() error {
	return EnsureDir(p.revealLexical())
}

func (p Path) EnsureSharedDir() error {
	return EnsureSharedDir(p.revealLexical())
}

// RemoveTree recursively deletes the lexical path so removing an in-boundary
// symlink unlinks the link rather than deleting its target.
func (p Path) RemoveTree() error {
	return RemoveTree(p.revealLexical())
}

// PathDraft holds the in-flight state of a path as it moves through a
// PathBuilder's strategies.
type PathDraft struct {
	Base     string
	Raw      string
	Path     string
	Real     string
	RealBase string

	joinBase bool
}

// SetRaw replaces the raw input and recomputes the lexical Path, clearing any
// cached symlink evaluation.
func (d *PathDraft) SetRaw(raw string) {
	d.Raw = raw
	d.Real = ""
	d.recompute()
}

// EnsureReal lazily evaluates existing symlinks in Base and Path via EvalExisting,
// normalizing relative paths to absolute first so symlink comparisons never mix
// relative and absolute anchors.
func (d *PathDraft) EnsureReal() error {
	if d.Base != "" && d.RealBase == "" {
		rb, err := evalExistingAbs(d.Base)
		if err != nil {
			return err
		}
		d.RealBase = rb
	}
	if d.Path != "" && d.Real == "" {
		rp, err := evalExistingAbs(d.Path)
		if err != nil {
			return err
		}
		d.Real = rp
	}
	return nil
}

// PathStrategy sanitizes and/or validates a path being constructed by PathBuilder.
type PathStrategy interface {
	Apply(d *PathDraft) error
}

// PathStrategyFunc adapts a function to PathStrategy.
type PathStrategyFunc func(d *PathDraft) error

func (f PathStrategyFunc) Apply(d *PathDraft) error { return f(d) }

// PathStrategies combines multiple strategies into one reusable PathStrategy
// executed in order.
type PathStrategies []PathStrategy

func (ss PathStrategies) Apply(d *PathDraft) error {
	for _, s := range ss {
		if s == nil {
			panic("zfs: PathStrategies contains nil PathStrategy")
		}
		if err := s.Apply(d); err != nil {
			return err
		}
	}
	return nil
}

// PathBuilder constructs validated Path values using an ordered pipeline of
// PathStrategy rules. Base may be "" for unanchored paths (such as user home
// or absolute overrides).
type PathBuilder struct {
	base       string
	strategies PathStrategies
}

// NewPathBuilder creates a PathBuilder anchored at base (or unanchored when
// base is empty) with the supplied strategies.
func NewPathBuilder(base string, strategies ...PathStrategy) PathBuilder {
	for _, s := range strategies {
		if s == nil {
			panic("zfs: NewPathBuilder received nil PathStrategy")
		}
	}
	b := ""
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		b = filepath.Clean(trimmed)
	}
	return PathBuilder{
		base:       b,
		strategies: slices.Clone(strategies),
	}
}

// Base returns the cleaned anchor directory ("" if unanchored).
func (b PathBuilder) Base() string {
	return b.base
}

// With returns a copy of b with additional strategies appended.
func (b PathBuilder) With(strategies ...PathStrategy) PathBuilder {
	for _, s := range strategies {
		if s == nil {
			panic("zfs: PathBuilder.With received nil PathStrategy")
		}
	}
	next := make(PathStrategies, 0, len(b.strategies)+len(strategies))
	next = append(next, b.strategies...)
	next = append(next, strategies...)
	return PathBuilder{
		base:       b.base,
		strategies: next,
	}
}

// Build joins parts against the builder's base and executes every strategy in
// order, returning a validated Path or the first error.
func (b PathBuilder) Build(parts ...string) (Path, error) {
	raw, err := joinRawParts(parts)
	if err != nil {
		return Path{}, err
	}
	d := &PathDraft{Base: b.base, joinBase: true}
	d.SetRaw(raw)
	if err := b.strategies.Apply(d); err != nil {
		return Path{}, err
	}
	if d.Path == "" {
		return Path{}, fmt.Errorf("zfs: %w", ErrEmptyPath)
	}
	return Path{
		lexical: d.Path,
		real:    d.Real,
	}, nil
}

// Check validates an already-constructed path against the builder's Base and
// strategies without joining it onto Base. Relative Base or path values are
// resolved against the current working directory so lexical and symlink checks
// compare on a common anchor.
func (b PathBuilder) Check(path string) (Path, error) {
	base := b.base
	if base != "" && !filepath.IsAbs(base) {
		absBase, err := filepath.Abs(base)
		if err != nil {
			return Path{}, fmt.Errorf("zfs: resolve %s: %w", base, err)
		}
		base = absBase
	}
	target := ""
	if path != "" {
		target = filepath.Clean(path)
		if !filepath.IsAbs(target) {
			absTarget, err := filepath.Abs(target)
			if err != nil {
				return Path{}, fmt.Errorf("zfs: resolve %q: %w", path, err)
			}
			target = absTarget
		}
	}
	d := &PathDraft{
		Base: base,
		Raw:  path,
		Path: target,
	}
	if err := b.strategies.Apply(d); err != nil {
		return Path{}, err
	}
	if d.Path == "" {
		return Path{}, fmt.Errorf("zfs: %w", ErrEmptyPath)
	}
	return Path{
		lexical: d.Path,
		real:    d.Real,
	}, nil
}

// UserPath is a preset for user-supplied paths that may point outside a
// workspace (including "~/" and "../"): trims whitespace, requires non-empty
// input, and expands a leading tilde.
func UserPath() PathStrategy {
	return PathStrategies{TrimSpace(), RequireNonEmpty(), ExpandHome()}
}

// ConfinedRelative is a preset for manifest-supplied relative paths (including
// nested paths) that must stay strictly beneath Base, lexically and through symlinks.
func ConfinedRelative() PathStrategy {
	return PathStrategies{RequireNonEmpty(), RequireRelative(), Confine(), StrictDescendant()}
}

// ConfinedChild is a preset for a single direct child entry (no separators)
// strictly beneath Base, lexically and through symlinks.
func ConfinedChild() PathStrategy {
	return PathStrategies{RequireNonEmpty(), SingleSegment(), Confine(), DirectChild()}
}

// TrimSpace strips leading and trailing whitespace from the raw input.
func TrimSpace() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		d.SetRaw(strings.TrimSpace(d.Raw))
		return nil
	})
}

// ExpandHome expands a leading "~" or "~/" using the current user's home dir.
func ExpandHome() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Raw != "~" && !strings.HasPrefix(d.Raw, "~/") && !strings.HasPrefix(d.Raw, `~\`) {
			return nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("zfs: expand home in %q: %w", d.Raw, err)
		}
		if d.Raw == "~" {
			d.SetRaw(home)
			return nil
		}
		d.SetRaw(filepath.Join(home, d.Raw[2:]))
		return nil
	})
}

// RequireNonEmpty rejects an empty input path.
func RequireNonEmpty() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Raw == "" {
			return fmt.Errorf("zfs: %w", ErrEmptyPath)
		}
		return nil
	})
}

// RequireRelative rejects absolute inputs.
func RequireRelative() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if filepath.IsAbs(d.Raw) {
			return fmt.Errorf("zfs: %q: %w", d.Raw, ErrAbsolutePath)
		}
		return nil
	})
}

// SingleSegment requires the raw input to be a single path segment (no path
// separators, not empty, not "." or "..").
func SingleSegment() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Raw == "" {
			return fmt.Errorf("zfs: %w", ErrEmptyPath)
		}
		if d.Raw == "." || d.Raw == ".." || strings.ContainsAny(d.Raw, `/\`) {
			return fmt.Errorf("zfs: %q must be a single path segment: %w", d.Raw, ErrPathEscape)
		}
		return nil
	})
}

// Confine ensures the path stays inside Base both lexically and after symlink
// evaluation (Base itself is allowed; pair with StrictDescendant to forbid it).
func Confine() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Base == "" {
			panic("zfs: Confine requires a PathBuilder with non-empty base")
		}
		base, target, err := alignAnchors(d.Base, d.Path)
		if err != nil {
			return err
		}
		if !Within(base, target) {
			return fmt.Errorf("zfs: %q: %w %s", d.Raw, ErrPathEscape, d.Base)
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		if !Within(d.RealBase, d.Real) {
			return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.Raw, d.Real, ErrPathEscape, d.RealBase)
		}
		return nil
	})
}

// StrictDescendant forbids the resolved path from equaling Base itself (both
// lexically and after symlink evaluation).
func StrictDescendant() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Base == "" {
			panic("zfs: StrictDescendant requires a PathBuilder with non-empty base")
		}
		base, target, err := alignAnchors(d.Base, d.Path)
		if err != nil {
			return err
		}
		if target == base {
			return fmt.Errorf("zfs: %q: %w %s", d.Raw, ErrPathEscape, d.Base)
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		if d.Real == d.RealBase {
			return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.Raw, d.Real, ErrPathEscape, d.RealBase)
		}
		return nil
	})
}

// DirectChild requires the path to be an immediate child of Base (depth 1),
// both lexically and after symlink evaluation.
func DirectChild() PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Base == "" {
			panic("zfs: DirectChild requires a PathBuilder with non-empty base")
		}
		base, target, err := alignAnchors(d.Base, d.Path)
		if err != nil {
			return err
		}
		if target == "" || target == base || filepath.Dir(target) != base {
			return fmt.Errorf("zfs: %q: %w %s", d.Raw, ErrPathEscape, d.Base)
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		if d.Real == d.RealBase || filepath.Dir(d.Real) != d.RealBase {
			return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.Raw, d.Real, ErrPathEscape, d.RealBase)
		}
		return nil
	})
}

// DenyNames rejects paths whose final segment matches any of names
// (case-insensitively, so reserved names cannot be bypassed on
// case-insensitive filesystems). Evaluates symlinks so an alias resolving to a
// reserved name is rejected regardless of strategy order.
func DenyNames(names ...string) PathStrategy {
	denied := slices.Clone(names)
	return PathStrategyFunc(func(d *PathDraft) error {
		if d.Path != "" {
			base := filepath.Base(d.Path)
			for _, name := range denied {
				if strings.EqualFold(base, name) {
					return fmt.Errorf("zfs: %q is reserved: %w", base, ErrDeniedPath)
				}
			}
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		if d.Real != "" {
			realBase := filepath.Base(d.Real)
			for _, name := range denied {
				if strings.EqualFold(realBase, name) {
					return fmt.Errorf("zfs: %q resolves to reserved %q: %w", d.Raw, realBase, ErrDeniedPath)
				}
			}
		}
		return nil
	})
}

// DenySubtree rejects paths landing inside dir (evaluated through symlinks).
// When the builder is anchored at a Base that lies inside or equals dir (for
// example, a monorepo primary enclosing a workspace), the rule is skipped so
// it does not deny the entire base.
func DenySubtree(dir, reason string) PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if strings.TrimSpace(dir) == "" {
			return nil
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		realDir, err := evalExistingAbs(dir)
		if err != nil {
			return err
		}
		if d.RealBase != "" && Within(realDir, d.RealBase) {
			return nil
		}
		if d.Real != "" && Within(realDir, d.Real) {
			if reason != "" {
				return fmt.Errorf("zfs: %q writes into %s (%s): %w", d.Raw, realDir, reason, ErrDeniedPath)
			}
			return fmt.Errorf("zfs: %q writes into %s: %w", d.Raw, realDir, ErrDeniedPath)
		}
		return nil
	})
}

// DenyFile rejects paths resolving to exact file path (evaluated through symlinks).
func DenyFile(path, reason string) PathStrategy {
	return PathStrategyFunc(func(d *PathDraft) error {
		if strings.TrimSpace(path) == "" {
			return nil
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		realFile, err := evalExistingAbs(path)
		if err != nil {
			return err
		}
		if d.Real != "" && d.Real == realFile {
			if reason != "" {
				return fmt.Errorf("zfs: %q targets %s (%s): %w", d.Raw, realFile, reason, ErrDeniedPath)
			}
			return fmt.Errorf("zfs: %q targets %s: %w", d.Raw, realFile, ErrDeniedPath)
		}
		return nil
	})
}

func (p Path) revealLexical() string {
	if p.lexical == "" {
		panic("zfs: zero-value Path used — construct with PathBuilder.Build")
	}
	return p.lexical
}

func (d *PathDraft) recompute() {
	switch {
	case d.Raw == "":
		if d.joinBase {
			d.Path = d.Base
		} else {
			d.Path = ""
		}
	case !d.joinBase:
		p := filepath.Clean(d.Raw)
		if !filepath.IsAbs(p) {
			if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
		}
		d.Path = p
	case d.Base == "" || filepath.IsAbs(d.Raw):
		d.Path = filepath.Clean(d.Raw)
	default:
		d.Path = filepath.Clean(filepath.Join(d.Base, d.Raw))
	}
}

func joinRawParts(parts []string) (string, error) {
	if len(parts) == 0 {
		return "", nil
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	var nonEmpty []string
	for i, p := range parts {
		if i > 0 && filepath.IsAbs(p) {
			return "", fmt.Errorf("zfs: %q: %w", p, ErrAbsolutePath)
		}
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, string(filepath.Separator)), nil
}

func alignAnchors(base, target string) (string, string, error) {
	if target == "" || filepath.IsAbs(base) == filepath.IsAbs(target) {
		return base, target, nil
	}
	if !filepath.IsAbs(base) {
		absBase, err := filepath.Abs(base)
		if err != nil {
			return "", "", fmt.Errorf("zfs: resolve %s: %w", base, err)
		}
		base = absBase
	}
	if !filepath.IsAbs(target) {
		absTarget, err := filepath.Abs(target)
		if err != nil {
			return "", "", fmt.Errorf("zfs: resolve %s: %w", target, err)
		}
		target = absTarget
	}
	return base, target, nil
}

func evalExistingAbs(p string) (string, error) {
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("zfs: resolve %s: %w", p, err)
		}
		p = abs
	}
	r, err := EvalExisting(p)
	if err != nil {
		return "", fmt.Errorf("zfs: resolve %s: %w", p, err)
	}
	return r, nil
}
