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
//
// Threat model: confinement and deny rules are evaluated against the filesystem
// state at Build/Check time (static-tree assumption). Operations on Path do not
// prevent concurrent local TOCTOU symlink swaps between validation and later
// I/O or external tools; os.Root is intentionally not used because in-base
// absolute symlinks and external tools (such as git) are supported.
//
// String returns the cleaned lexical path (used by Exists, Missing, Stat,
// ReadDir, EnsureDir, EnsureSharedDir, MkdirShared, and RemoveTree, so removing
// an in-base symlink unlinks the link rather than its target). Real returns the
// symlink-evaluated path when resolved by a strategy, or the lexical path
// otherwise (used by Read, WriteAtomic, and WriteAtomicKeepingMode).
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

func (p Path) MkdirShared() error {
	return MkdirShared(p.revealLexical())
}

// RemoveTree recursively deletes the lexical path so removing an in-boundary
// symlink unlinks the link rather than deleting its target.
func (p Path) RemoveTree() error {
	return RemoveTree(p.revealLexical())
}

// PathDraft holds the in-flight state of a path as it moves through a
// PathBuilder's strategies.
type PathDraft struct {
	base      string
	raw       string
	path      string
	unclean   string
	absErr    error
	real      string
	realBase  string
	joinBase  bool
	validated bool
}

func (d *PathDraft) Base() string     { return d.base }
func (d *PathDraft) Raw() string      { return d.raw }
func (d *PathDraft) Path() string     { return d.path }
func (d *PathDraft) Real() string     { return d.real }
func (d *PathDraft) RealBase() string { return d.realBase }

// MarkValidated marks the draft as having been inspected by a validator;
// subsequent calls to SetRaw panic.
func (d *PathDraft) MarkValidated() {
	d.validated = true
}

// SetRaw replaces the raw input and recomputes the lexical path, clearing any
// cached symlink evaluation. Panics if a validator has already run on d.
func (d *PathDraft) SetRaw(raw string) {
	if d.validated {
		panic("zfs: PathDraft.SetRaw called after validation")
	}
	d.raw = raw
	d.real = ""
	d.recompute()
}

// EnsureReal lazily evaluates existing symlinks in base and path via EvalExisting,
// normalizing relative paths to absolute first so symlink comparisons never mix
// relative and absolute anchors.
func (d *PathDraft) EnsureReal() error {
	if d.absErr != nil {
		return d.absErr
	}
	if d.base != "" && d.realBase == "" {
		rb, err := evalExistingAbs(d.base)
		if err != nil {
			return err
		}
		d.realBase = rb
	}
	if d.path != "" && d.real == "" {
		target := d.path
		if !d.joinBase && d.unclean != "" {
			target = d.unclean
		}
		rp, err := evalExistingAbs(target)
		if err != nil {
			return err
		}
		d.real = rp
	}
	return nil
}

// PathStrategy sanitizes and/or validates a path being constructed by PathBuilder.
type PathStrategy interface {
	Apply(d *PathDraft) error
}

// PathStrategyFunc adapts a function to PathStrategy.
type PathStrategyFunc func(d *PathDraft) error

func (f PathStrategyFunc) Apply(d *PathDraft) error {
	if f == nil {
		panic("zfs: nil PathStrategyFunc")
	}
	return f(d)
}

// PathStrategies combines multiple strategies into one reusable PathStrategy
// executed in order.
type PathStrategies []PathStrategy

func (ss PathStrategies) Apply(d *PathDraft) error {
	for _, s := range ss {
		if isNilStrategy(s) {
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
	baseErr    error
	strategies PathStrategies
}

// NewPathBuilder creates a PathBuilder anchored at base (or unanchored when
// base is empty) with the supplied strategies. A non-empty base is trimmed of
// whitespace, cleaned, and absolutized so later working directory changes do
// not shift what the builder targets.
//
// Panics on API misuse: nil strategies (including inside PathStrategies),
// base-requiring strategies (Confine, StrictDescendant, DirectChild) with an
// empty base, or a sanitizer placed after a validator.
func NewPathBuilder(base string, strategies ...PathStrategy) PathBuilder {
	b := ""
	var baseErr error
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			b = filepath.Clean(trimmed)
			baseErr = fmt.Errorf("zfs: resolve base %q: %w", trimmed, err)
		} else {
			b = abs
		}
	}
	validateStrategies(b, strategies, "NewPathBuilder")
	return PathBuilder{
		base:       b,
		baseErr:    baseErr,
		strategies: cloneStrategies(strategies),
	}
}

// Base returns the cleaned, absolute anchor directory ("" if unanchored).
func (b PathBuilder) Base() string {
	return b.base
}

// With returns a copy of b with additional strategies appended.
func (b PathBuilder) With(strategies ...PathStrategy) PathBuilder {
	next := make(PathStrategies, 0, len(b.strategies)+len(strategies))
	next = append(next, b.strategies...)
	next = append(next, strategies...)
	validateStrategies(b.base, next, "PathBuilder.With")
	return PathBuilder{
		base:       b.base,
		baseErr:    b.baseErr,
		strategies: cloneStrategies(next),
	}
}

// Build joins parts against the builder's base and executes every strategy in
// order, returning a validated Path or the first error.
func (b PathBuilder) Build(parts ...string) (Path, error) {
	if b.baseErr != nil {
		return Path{}, b.baseErr
	}
	raw, err := joinRawParts(parts)
	if err != nil {
		return Path{}, err
	}
	d := &PathDraft{base: b.base, joinBase: true}
	d.SetRaw(raw)
	if err := b.strategies.Apply(d); err != nil {
		return Path{}, err
	}
	if d.path == "" {
		return Path{}, fmt.Errorf("zfs: %w", ErrEmptyPath)
	}
	return Path{
		lexical: d.path,
		real:    d.real,
	}, nil
}

// Check validates an already-constructed path against the builder's base and
// strategies without joining it onto base. Relative inputs are resolved against
// the current working directory so lexical and symlink checks compare on a
// common anchor.
//
// Supported strategies: TrimSpace, ExpandHome, RequireNonEmpty, Confine,
// StrictDescendant, DirectChild, DenyNames, DenySubtree, and DenyFile.
// Panics if the builder includes Build-only relative-input strategies
// (RequireRelative, SingleSegment, ConfinedRelative, or ConfinedChild).
func (b PathBuilder) Check(path string) (Path, error) {
	if name, bad := findBuildOnly(b.strategies); bad {
		panic(fmt.Sprintf("zfs: PathBuilder.Check does not support build-only strategy %s", name))
	}
	if b.baseErr != nil {
		return Path{}, b.baseErr
	}
	d := &PathDraft{base: b.base, joinBase: false}
	d.SetRaw(path)
	if err := b.strategies.Apply(d); err != nil {
		return Path{}, err
	}
	if d.absErr != nil {
		return Path{}, d.absErr
	}
	if d.path == "" {
		return Path{}, fmt.Errorf("zfs: %w", ErrEmptyPath)
	}
	return Path{
		lexical: d.path,
		real:    d.real,
	}, nil
}

// UserPath is a preset for user-supplied paths that may point outside a
// workspace (including "~/" and "../"): trims whitespace, expands a leading
// tilde, and requires non-empty input.
func UserPath() PathStrategy {
	return PathStrategies{TrimSpace(), ExpandHome(), RequireNonEmpty()}
}

// ConfinedRelative is a preset for manifest-supplied relative paths (including
// nested paths) that must stay strictly beneath base, lexically and through symlinks.
func ConfinedRelative() PathStrategy {
	return PathStrategies{RequireNonEmpty(), RequireRelative(), Confine(), StrictDescendant()}
}

// ConfinedChild is a preset for a single direct child entry (no separators)
// strictly beneath base, lexically and through symlinks.
func ConfinedChild() PathStrategy {
	return PathStrategies{RequireNonEmpty(), SingleSegment(), Confine(), DirectChild()}
}

// TrimSpace strips leading and trailing whitespace from the raw input.
func TrimSpace() PathStrategy {
	return strategyRule{
		name:      "TrimSpace",
		sanitizer: true,
		apply: func(d *PathDraft) error {
			d.SetRaw(strings.TrimSpace(d.raw))
			return nil
		},
	}
}

// ExpandHome expands a leading "~" or "~/" using the current user's home dir.
func ExpandHome() PathStrategy {
	return strategyRule{
		name:      "ExpandHome",
		sanitizer: true,
		apply: func(d *PathDraft) error {
			if d.raw != "~" && !strings.HasPrefix(d.raw, "~/") && !strings.HasPrefix(d.raw, `~\`) {
				return nil
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("zfs: expand home in %q: %w", d.raw, err)
			}
			if d.raw == "~" || d.raw[2:] == "" {
				d.SetRaw(home)
				return nil
			}
			d.SetRaw(joinUnclean(home, d.raw[2:]))
			return nil
		},
	}
}

// RequireNonEmpty rejects an empty input path.
func RequireNonEmpty() PathStrategy {
	return strategyRule{
		name:      "RequireNonEmpty",
		validator: true,
		apply: func(d *PathDraft) error {
			if d.raw == "" {
				return fmt.Errorf("zfs: %w", ErrEmptyPath)
			}
			return nil
		},
	}
}

// RequireRelative rejects absolute inputs.
func RequireRelative() PathStrategy {
	return strategyRule{
		name:      "RequireRelative",
		validator: true,
		onlyBuild: true,
		apply: func(d *PathDraft) error {
			if filepath.IsAbs(d.raw) {
				return fmt.Errorf("zfs: %q: %w", d.raw, ErrAbsolutePath)
			}
			return nil
		},
	}
}

// SingleSegment requires the raw input to be a single path segment (no path
// separators, not empty, not "." or "..").
func SingleSegment() PathStrategy {
	return strategyRule{
		name:      "SingleSegment",
		validator: true,
		onlyBuild: true,
		apply: func(d *PathDraft) error {
			if d.raw == "" {
				return fmt.Errorf("zfs: %w", ErrEmptyPath)
			}
			if d.raw == "." || d.raw == ".." || strings.ContainsAny(d.raw, `/\`) {
				return fmt.Errorf("zfs: %q must be a single path segment: %w", d.raw, ErrPathEscape)
			}
			return nil
		},
	}
}

// Confine ensures the path stays inside base both lexically and after symlink
// evaluation (base itself is allowed; pair with StrictDescendant to forbid it).
func Confine() PathStrategy {
	return strategyRule{
		name:      "Confine",
		validator: true,
		needsBase: true,
		apply: func(d *PathDraft) error {
			if d.base == "" {
				panic("zfs: Confine requires a PathBuilder with non-empty base")
			}
			base, target, err := alignAnchors(d.base, d.path)
			if err != nil {
				return err
			}
			if !Within(base, target) {
				return fmt.Errorf("zfs: %q: %w %s", d.raw, ErrPathEscape, d.base)
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			if !Within(d.realBase, d.real) {
				return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.raw, d.real, ErrPathEscape, d.realBase)
			}
			return nil
		},
	}
}

// StrictDescendant forbids the resolved path from equaling base itself (both
// lexically and after symlink evaluation).
func StrictDescendant() PathStrategy {
	return strategyRule{
		name:      "StrictDescendant",
		validator: true,
		needsBase: true,
		apply: func(d *PathDraft) error {
			if d.base == "" {
				panic("zfs: StrictDescendant requires a PathBuilder with non-empty base")
			}
			base, target, err := alignAnchors(d.base, d.path)
			if err != nil {
				return err
			}
			if target == base {
				return fmt.Errorf("zfs: %q: %w %s", d.raw, ErrPathEscape, d.base)
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			if d.real == d.realBase {
				return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.raw, d.real, ErrPathEscape, d.realBase)
			}
			return nil
		},
	}
}

// DirectChild requires the path to be an immediate child of base (depth 1),
// both lexically and after symlink evaluation.
func DirectChild() PathStrategy {
	return strategyRule{
		name:      "DirectChild",
		validator: true,
		needsBase: true,
		apply: func(d *PathDraft) error {
			if d.base == "" {
				panic("zfs: DirectChild requires a PathBuilder with non-empty base")
			}
			base, target, err := alignAnchors(d.base, d.path)
			if err != nil {
				return err
			}
			if target == "" || target == base || filepath.Dir(target) != base {
				return fmt.Errorf("zfs: %q: %w %s", d.raw, ErrPathEscape, d.base)
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			if d.real == d.realBase || filepath.Dir(d.real) != d.realBase {
				return fmt.Errorf("zfs: %q resolves to %s: %w %s", d.raw, d.real, ErrPathEscape, d.realBase)
			}
			return nil
		},
	}
}

// DenyNames rejects paths whose final segment matches any of names
// (case-insensitively, so reserved names cannot be bypassed on
// case-insensitive filesystems). Evaluates symlinks so an alias resolving to a
// reserved name is rejected regardless of strategy order.
func DenyNames(names ...string) PathStrategy {
	denied := slices.Clone(names)
	return strategyRule{
		name:      "DenyNames",
		validator: true,
		apply: func(d *PathDraft) error {
			if d.path != "" {
				base := filepath.Base(d.path)
				for _, name := range denied {
					if strings.EqualFold(base, name) {
						return fmt.Errorf("zfs: %q is reserved: %w", base, ErrDeniedPath)
					}
				}
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			if d.real != "" {
				realBase := filepath.Base(d.real)
				for _, name := range denied {
					if strings.EqualFold(realBase, name) {
						return fmt.Errorf("zfs: %q resolves to reserved %q: %w", d.raw, realBase, ErrDeniedPath)
					}
				}
			}
			return nil
		},
	}
}

// DenySubtree rejects paths landing inside dir (evaluated through symlinks,
// case-insensitive segment matching, and filesystem identity). When the builder
// is anchored at a base that lies inside or equals dir (for example, a monorepo
// primary enclosing a workspace), the rule is skipped so it does not deny the
// entire base. Panics if dir is empty or whitespace-only.
func DenySubtree(dir, reason string) PathStrategy {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		panic("zfs: DenySubtree requires a non-empty dir")
	}
	absDir, absErr := filepath.Abs(trimmed)
	return strategyRule{
		name:      "DenySubtree",
		validator: true,
		apply: func(d *PathDraft) error {
			if absErr != nil {
				return fmt.Errorf("zfs: resolve %s: %w", trimmed, absErr)
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			realDir, err := evalExistingAbs(absDir)
			if err != nil {
				return err
			}
			// A symlink strictly inside base pointing back to base (or an ancestor)
			// must fail closed rather than disabling the deny rule.
			strictlyInsideBase := d.base != "" && withinFold(d.base, absDir) && !equalPathFold(d.base, absDir)
			if d.realBase != "" && !strictlyInsideBase && matchDeniedPath(realDir, d.realBase, true) {
				return nil
			}
			if d.real != "" && matchDeniedPath(realDir, d.real, true) {
				if reason != "" {
					return fmt.Errorf("zfs: %q writes into %s (%s): %w", d.raw, realDir, reason, ErrDeniedPath)
				}
				return fmt.Errorf("zfs: %q writes into %s: %w", d.raw, realDir, ErrDeniedPath)
			}
			return nil
		},
	}
}

// DenyFile rejects paths resolving to path or any child beneath it (evaluated
// through symlinks, case-insensitive segment matching, and filesystem identity)
// so a reserved file cannot be overwritten or turned into a directory. Panics
// if path is empty or whitespace-only.
func DenyFile(path, reason string) PathStrategy {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		panic("zfs: DenyFile requires a non-empty path")
	}
	absPath, absErr := filepath.Abs(trimmed)
	return strategyRule{
		name:      "DenyFile",
		validator: true,
		apply: func(d *PathDraft) error {
			if absErr != nil {
				return fmt.Errorf("zfs: resolve %s: %w", trimmed, absErr)
			}
			if err := d.EnsureReal(); err != nil {
				return err
			}
			realFile, err := evalExistingAbs(absPath)
			if err != nil {
				return err
			}
			if d.real != "" && matchDeniedPath(realFile, d.real, true) {
				if reason != "" {
					return fmt.Errorf("zfs: %q targets %s (%s): %w", d.raw, realFile, reason, ErrDeniedPath)
				}
				return fmt.Errorf("zfs: %q targets %s: %w", d.raw, realFile, ErrDeniedPath)
			}
			return nil
		},
	}
}

type sanitizerStrategy interface {
	isSanitizer() bool
}

type validatorStrategy interface {
	isValidator() bool
}

type baseRequirer interface {
	requiresBase() bool
}

type buildOnlyStrategy interface {
	buildOnly() bool
}

type namedStrategy interface {
	strategyName() string
}

type strategyRule struct {
	name      string
	apply     func(d *PathDraft) error
	sanitizer bool
	validator bool
	needsBase bool
	onlyBuild bool
}

func (r strategyRule) Apply(d *PathDraft) error {
	if r.validator {
		d.MarkValidated()
	}
	return r.apply(d)
}

func (r strategyRule) isSanitizer() bool    { return r.sanitizer }
func (r strategyRule) isValidator() bool    { return r.validator }
func (r strategyRule) requiresBase() bool   { return r.needsBase }
func (r strategyRule) buildOnly() bool      { return r.onlyBuild }
func (r strategyRule) strategyName() string { return r.name }

func describeStrategy(s PathStrategy) string {
	if ns, ok := s.(namedStrategy); ok && ns.strategyName() != "" {
		return ns.strategyName()
	}
	return fmt.Sprintf("%T", s)
}

func isNilStrategy(s PathStrategy) bool {
	if s == nil {
		return true
	}
	fn, ok := s.(PathStrategyFunc)
	return ok && fn == nil
}

func validateStrategies(base string, strategies []PathStrategy, caller string) {
	seenValidator := false
	var walk func(ss []PathStrategy)
	walk = func(ss []PathStrategy) {
		for _, s := range ss {
			if isNilStrategy(s) {
				panic("zfs: " + caller + " received nil PathStrategy")
			}
			if nested, ok := s.(PathStrategies); ok {
				walk(nested)
				continue
			}
			if base == "" {
				if br, ok := s.(baseRequirer); ok && br.requiresBase() {
					panic(fmt.Sprintf("zfs: %s requires a PathBuilder with non-empty base", describeStrategy(s)))
				}
			}
			if san, ok := s.(sanitizerStrategy); ok && san.isSanitizer() {
				if seenValidator {
					panic(fmt.Sprintf("zfs: sanitizer %s cannot follow a validator", describeStrategy(s)))
				}
			}
			if val, ok := s.(validatorStrategy); ok && val.isValidator() {
				seenValidator = true
			}
		}
	}
	walk(strategies)
}

func findBuildOnly(strategies []PathStrategy) (string, bool) {
	for _, s := range strategies {
		if nested, ok := s.(PathStrategies); ok {
			if name, found := findBuildOnly(nested); found {
				return name, true
			}
			continue
		}
		if bo, ok := s.(buildOnlyStrategy); ok && bo.buildOnly() {
			return describeStrategy(s), true
		}
	}
	return "", false
}

func cloneStrategies(ss []PathStrategy) PathStrategies {
	out := make(PathStrategies, len(ss))
	for i, s := range ss {
		if nested, ok := s.(PathStrategies); ok {
			out[i] = cloneStrategies(nested)
			continue
		}
		out[i] = s
	}
	return out
}

func (p Path) revealLexical() string {
	if p.lexical == "" {
		panic("zfs: zero-value Path used — construct with PathBuilder.Build")
	}
	return p.lexical
}

func (d *PathDraft) recompute() {
	switch {
	case d.raw == "":
		d.unclean = ""
		d.absErr = nil
		if d.joinBase {
			d.path = d.base
		} else {
			d.path = ""
		}
	case !d.joinBase:
		if filepath.IsAbs(d.raw) {
			d.unclean = d.raw
			d.path = filepath.Clean(d.raw)
			d.absErr = nil
			return
		}
		wd, err := os.Getwd()
		if err != nil {
			d.absErr = fmt.Errorf("zfs: resolve %q: %w", d.raw, err)
			d.unclean = d.raw
			d.path = filepath.Clean(d.raw)
			return
		}
		d.unclean = joinUnclean(wd, d.raw)
		d.path = filepath.Clean(d.unclean)
		d.absErr = nil
	case d.base == "" || filepath.IsAbs(d.raw):
		d.unclean = ""
		d.absErr = nil
		d.path = filepath.Clean(d.raw)
	default:
		d.unclean = ""
		d.absErr = nil
		d.path = filepath.Clean(filepath.Join(d.base, d.raw))
	}
}

func joinUnclean(prefix, suffix string) string {
	if strings.HasSuffix(prefix, string(filepath.Separator)) {
		return prefix + suffix
	}
	return prefix + string(filepath.Separator) + suffix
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

func matchDeniedPath(denied, target string, subtree bool) bool {
	if subtree {
		if withinFold(denied, target) {
			return true
		}
	} else {
		if equalPathFold(denied, target) {
			return true
		}
	}
	deniedFI, deniedTail, ok := deepestExistingAncestor(denied)
	if !ok {
		return false
	}
	anchor, segs := splitPathSegments(filepath.Clean(target))
	for n := len(segs); n >= 0; n-- {
		candidate := joinAnchorSegs(anchor, segs[:n])
		if candidate == "" {
			break
		}
		targetFI, err := os.Lstat(candidate)
		if err != nil || !os.SameFile(deniedFI, targetFI) {
			continue
		}
		targetTail := segs[n:]
		if subtree {
			if hasPrefixSegsFold(targetTail, deniedTail) {
				return true
			}
		} else {
			if equalSegsFold(targetTail, deniedTail) {
				return true
			}
		}
	}
	return false
}

func withinFold(base, target string) bool {
	baseAnchor, baseSegs := splitPathSegments(filepath.Clean(base))
	targetAnchor, targetSegs := splitPathSegments(filepath.Clean(target))
	return strings.EqualFold(baseAnchor, targetAnchor) && hasPrefixSegsFold(targetSegs, baseSegs)
}

func equalPathFold(a, b string) bool {
	aAnchor, aSegs := splitPathSegments(filepath.Clean(a))
	bAnchor, bSegs := splitPathSegments(filepath.Clean(b))
	return strings.EqualFold(aAnchor, bAnchor) && equalSegsFold(aSegs, bSegs)
}

func hasPrefixSegsFold(segs, prefix []string) bool {
	if len(segs) < len(prefix) {
		return false
	}
	for i := range prefix {
		if !strings.EqualFold(segs[i], prefix[i]) {
			return false
		}
	}
	return true
}

func equalSegsFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func deepestExistingAncestor(p string) (os.FileInfo, []string, bool) {
	anchor, segs := splitPathSegments(filepath.Clean(p))
	for n := len(segs); n >= 0; n-- {
		candidate := joinAnchorSegs(anchor, segs[:n])
		if candidate == "" {
			break
		}
		if fi, err := os.Lstat(candidate); err == nil {
			return fi, segs[n:], true
		}
	}
	return nil, nil, false
}

func joinAnchorSegs(anchor string, segs []string) string {
	if len(segs) == 0 {
		return anchor
	}
	if anchor == "" {
		return filepath.Join(segs...)
	}
	parts := make([]string, 0, len(segs)+1)
	parts = append(parts, anchor)
	parts = append(parts, segs...)
	return filepath.Join(parts...)
}
