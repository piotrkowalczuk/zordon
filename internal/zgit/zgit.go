// Package zgit provides validated, opaque value types for git coordinates:
// repositories, refs, branches, commit hashes, module identities, and sparse
// checkout paths.
package zgit

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// Repo is a validated, normalized git repository coordinate (host/owner/name)
// on an allowlisted host. Its zero value is invalid; accessor methods panic on
// a zero Repo.
type Repo struct {
	host  string
	owner string
	name  string
}

// ParseRepo validates and normalizes an http(s) URL or host/owner/repo
// coordinate on an allowlisted host (github.com, gitlab.com, bitbucket.org).
func ParseRepo(raw string) (Repo, error) {
	g := raw
	switch {
	case strings.HasPrefix(g, "https://"):
		g = strings.TrimPrefix(g, "https://")
	case strings.HasPrefix(g, "http://"):
		g = strings.TrimPrefix(g, "http://")
	}
	if !strings.HasSuffix(strings.ToLower(g), ".git/") {
		g = strings.TrimSuffix(g, "/")
	}
	parts := strings.Split(g, "/")
	if len(parts) < 3 {
		return Repo{}, fmt.Errorf("zgit: git path too short: %q", raw)
	}
	if len(parts) > 3 {
		return Repo{}, fmt.Errorf("zgit: git path must be host/owner/repo: %q", raw)
	}
	host := parts[0]
	switch host {
	case "github.com", "gitlab.com", "bitbucket.org":
	default:
		return Repo{}, fmt.Errorf("zgit: unsupported git host %q (github.com, gitlab.com, bitbucket.org)", host)
	}
	owner := parts[1]
	if !isValidSegment(owner) || strings.EqualFold(owner, ".git") {
		return Repo{}, fmt.Errorf("zgit: invalid git owner %q in %q", owner, raw)
	}
	name := strings.TrimSuffix(parts[2], ".git")
	if !isValidSegment(name) || strings.HasSuffix(strings.ToLower(name), ".git") {
		return Repo{}, fmt.Errorf("zgit: invalid git repository %q in %q", parts[2], raw)
	}
	return Repo{host: host, owner: owner, name: name}, nil
}

func (r Repo) IsZero() bool {
	return r.host == "" || r.owner == "" || r.name == ""
}

func (r Repo) Host() string {
	r.requireValid()
	return r.host
}

func (r Repo) Owner() string {
	r.requireValid()
	return r.owner
}

func (r Repo) Name() string {
	r.requireValid()
	return r.name
}

func (r Repo) String() string {
	r.requireValid()
	return r.host + "/" + r.owner + "/" + r.name
}

func (r Repo) CloneURL() string {
	r.requireValid()
	return "https://" + r.host + "/" + r.owner + "/" + r.name + ".git"
}

// BarePath returns the confined bare-clone path (<base>/src/<host>/<owner>/<name>.git).
// Empty zordonHome falls back to ".zordon".
func (r Repo) BarePath(zordonHome string) (zfs.Path, error) {
	r.requireValid()
	base := strings.TrimSpace(zordonHome)
	if base == "" {
		base = ".zordon"
	}
	p, err := zfs.NewPathBuilder(filepath.Join(base, "src"), zfs.ConfinedRelative()).
		Build(r.host, r.owner, r.name+".git")
	if err != nil {
		return zfs.Path{}, fmt.Errorf("zgit: bare path for %q: %w", r.String(), err)
	}
	return p, nil
}

// Ref is a validated git revision (branch, tag, commit, or HEAD) safe to pass
// to git commands. Its zero value represents an unset optional ref.
type Ref struct {
	raw string
}

// ParseRef validates a non-empty git ref, rejecting option prefixes (-),
// whitespace/control characters, and reflog syntax (@{).
func ParseRef(raw string) (Ref, error) {
	if strings.Contains(raw, "@{") {
		return Ref{}, fmt.Errorf("zgit: ref cannot contain '@{', got %q", raw)
	}
	if raw == "" || strings.HasPrefix(raw, "-") || strings.IndexFunc(raw, isRefDisallowedRune) >= 0 {
		return Ref{}, fmt.Errorf("zgit: ref names a branch, tag or commit; it cannot start with - or hold spaces, got %q", raw)
	}
	return Ref{raw: raw}, nil
}

// ParseOptionalRef returns the zero Ref for an empty string and validates
// non-empty inputs with ParseRef.
func ParseOptionalRef(raw string) (Ref, error) {
	if raw == "" {
		return Ref{}, nil
	}
	return ParseRef(raw)
}

func (r Ref) String() string {
	return r.raw
}

func (r Ref) IsEmpty() bool {
	return r.raw == ""
}

func (r Ref) IsCommit() bool {
	return isCommitHash(r.raw)
}

func (r Ref) Short() string {
	if r.IsCommit() {
		return r.raw[:12]
	}
	return r.raw
}

// Branch is a validated git branch name following the git check-ref-format
// rules. Its zero value is invalid; accessor methods panic on a zero Branch.
type Branch struct {
	raw string
}

// ParseBranch validates a branch name against git check-ref-format rules.
func ParseBranch(raw string) (Branch, error) {
	switch {
	case raw == "":
		return Branch{}, errors.New("zgit: branch name is empty")
	case strings.HasPrefix(raw, "-"):
		return Branch{}, errors.New("zgit: branch name may not start with '-'")
	case strings.HasPrefix(raw, "/"), strings.HasSuffix(raw, "/"):
		return Branch{}, errors.New("zgit: branch name may not start or end with '/'")
	case strings.Contains(raw, "//"):
		return Branch{}, errors.New("zgit: branch name may not contain '//'")
	case strings.Contains(raw, ".."):
		return Branch{}, errors.New("zgit: branch name may not contain '..'")
	case strings.Contains(raw, "@{"):
		return Branch{}, errors.New("zgit: branch name may not contain '@{'")
	case strings.HasSuffix(raw, "."), strings.HasSuffix(raw, ".lock"):
		return Branch{}, errors.New("zgit: branch name may not end with '.' or '.lock'")
	case raw == "@":
		return Branch{}, errors.New("zgit: branch name may not be '@'")
	case strings.ContainsAny(raw, " ~^:?*[\\\x7f"):
		return Branch{}, errors.New("zgit: branch name may not contain a space or any of ~^:?*[\\")
	}
	for _, r := range raw {
		if r < 0x20 {
			return Branch{}, errors.New("zgit: branch name may not contain control characters")
		}
	}
	for seg := range strings.SplitSeq(raw, "/") {
		if seg == "" {
			return Branch{}, errors.New("zgit: branch name has an empty path segment")
		}
		if strings.HasPrefix(seg, ".") {
			return Branch{}, fmt.Errorf("zgit: branch name segment %q may not start with '.'", seg)
		}
		if strings.HasSuffix(seg, ".lock") {
			return Branch{}, fmt.Errorf("zgit: branch name segment %q may not end with '.lock'", seg)
		}
	}
	return Branch{raw: raw}, nil
}

func (b Branch) IsZero() bool {
	return b.raw == ""
}

func (b Branch) String() string {
	return b.reveal()
}

func (b Branch) Ref() Ref {
	return Ref{raw: b.reveal()}
}

// Commit is a validated full lowercase hex SHA-1 (40 chars) or SHA-256 (64 chars)
// commit hash. Its zero value is invalid; accessor methods panic on a zero Commit.
type Commit struct {
	raw string
}

// ParseCommit validates a full 40- or 64-character lowercase hexadecimal commit hash.
func ParseCommit(raw string) (Commit, error) {
	if !isCommitHash(raw) {
		return Commit{}, fmt.Errorf("zgit: %q is not a commit hash", raw)
	}
	return Commit{raw: raw}, nil
}

func (c Commit) IsZero() bool {
	return c.raw == ""
}

func (c Commit) String() string {
	return c.reveal()
}

func (c Commit) Short() string {
	return c.reveal()[:12]
}

func (c Commit) Ref() Ref {
	return Ref{raw: c.reveal()}
}

// Identity is a validated Go-style remote module identity:
// <host>/<owner>/<repo>[/<sub...>][@<ref>]. Its zero value is invalid; accessor
// methods panic on a zero Identity.
type Identity struct {
	repo Repo
	sub  string
	ref  Ref
}

// ParseIdentity splits and validates a Go-style remote identity.
func ParseIdentity(raw string) (Identity, error) {
	p, rawRef, hasRef := strings.Cut(raw, "@")
	if hasRef && rawRef == "" {
		return Identity{}, fmt.Errorf("zgit: %q: empty version after @", raw)
	}
	p = strings.TrimSuffix(p, "/")
	parts := strings.Split(p, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') || strings.IndexFunc(seg, isControlChar) >= 0 {
			return Identity{}, fmt.Errorf("zgit: %q: a path segment cannot be empty, . or .., so an identity always stays inside its repository", raw)
		}
		if strings.EqualFold(seg, ".git") {
			return Identity{}, fmt.Errorf("zgit: %q: a path segment cannot be .git", raw)
		}
	}
	var ref Ref
	if hasRef {
		var err error
		ref, err = ParseRef(rawRef)
		if err != nil {
			return Identity{}, fmt.Errorf("zgit: %q: %w", raw, err)
		}
	}
	if len(parts) < 3 {
		return Identity{}, fmt.Errorf("zgit: git path too short: %q", p)
	}
	if strings.HasSuffix(strings.ToLower(parts[2]), ".git") {
		return Identity{}, fmt.Errorf("zgit: %q: repository segment %q must not end with .git", raw, parts[2])
	}
	repo, err := ParseRepo(strings.Join(parts[:3], "/"))
	if err != nil {
		return Identity{}, err
	}
	return Identity{
		repo: repo,
		sub:  strings.Join(parts[3:], "/"),
		ref:  ref,
	}, nil
}

func (id Identity) IsZero() bool {
	return id.repo.IsZero()
}

func (id Identity) Repo() Repo {
	id.requireValid()
	return id.repo
}

func (id Identity) Sub() string {
	id.requireValid()
	return id.sub
}

func (id Identity) Ref() Ref {
	id.requireValid()
	return id.ref
}

func (id Identity) Path() string {
	id.requireValid()
	if id.sub == "" {
		return id.repo.String()
	}
	return id.repo.String() + "/" + id.sub
}

func (id Identity) String() string {
	p := id.Path()
	if id.ref.IsEmpty() {
		return p
	}
	return p + "@" + id.ref.String()
}

// Sparse holds validated, normalized repo-relative sparse-checkout cone paths.
// Its zero value is validly empty.
type Sparse struct {
	paths []string
}

// ParseSparse validates and normalizes repo-relative sparse-checkout cone paths,
// preserving order and deduplicating equivalent entries.
func ParseSparse(paths []string) (Sparse, error) {
	if len(paths) == 0 {
		return Sparse{}, nil
	}
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		cleaned, err := parseSparseEntry(raw)
		if err != nil {
			return Sparse{}, err
		}
		if !slices.Contains(out, cleaned) {
			out = append(out, cleaned)
		}
	}
	return Sparse{paths: out}, nil
}

func (s Sparse) Paths() []string {
	if len(s.paths) == 0 {
		return nil
	}
	return slices.Clone(s.paths)
}

func (s Sparse) IsEmpty() bool {
	return len(s.paths) == 0
}

// IsRepoRoot reports whether dir holds a git checkout (.git directory or gitlink file).
func IsRepoRoot(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(dir, ".git"))
	return err == nil && (info.IsDir() || info.Mode().IsRegular())
}

func (r Repo) requireValid() {
	if r.IsZero() {
		panic("zgit: zero-value Repo used — construct with ParseRepo")
	}
}

func (b Branch) reveal() string {
	if b.raw == "" {
		panic("zgit: zero-value Branch used — construct with ParseBranch")
	}
	return b.raw
}

func (c Commit) reveal() string {
	if c.raw == "" {
		panic("zgit: zero-value Commit used — construct with ParseCommit")
	}
	return c.raw
}

func (id Identity) requireValid() {
	if id.IsZero() {
		panic("zgit: zero-value Identity used — construct with ParseIdentity")
	}
}

func isValidSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, "-") {
		return false
	}
	for i := range len(seg) {
		c := seg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func isRefDisallowedRune(r rune) bool {
	return r <= ' ' || r == 0x7f
}

func isControlChar(r rune) bool {
	return r < 0x20 || r == 0x7f
}

func isCommitHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }) < 0
}

func parseSparseEntry(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("zgit: sparse entry %q contains NUL byte", raw)
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("zgit: sparse entry %q contains newline", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("zgit: sparse entry %q cannot be empty", raw)
	}
	if strings.IndexFunc(s, isControlChar) >= 0 {
		return "", fmt.Errorf("zgit: sparse entry %q contains control character", raw)
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("zgit: sparse entry %q cannot start with '-'", raw)
	}
	if filepath.IsAbs(s) || strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) {
		return "", fmt.Errorf("zgit: sparse entry %q must be a relative path", raw)
	}
	for seg := range strings.SplitSeq(strings.ReplaceAll(s, `\`, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("zgit: sparse entry %q cannot contain '..'", raw)
		}
	}
	if strings.ContainsRune(s, '\\') {
		return "", fmt.Errorf("zgit: sparse entry %q cannot contain backslash", raw)
	}
	cleaned := path.Clean(s)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("zgit: sparse entry %q must name a subdirectory inside the repository", raw)
	}
	if strings.HasPrefix(cleaned, "-") {
		return "", fmt.Errorf("zgit: sparse entry %q cannot start with '-'", raw)
	}
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("zgit: sparse entry %q must be a relative path", raw)
	}
	return cleaned, nil
}
