// Package invocation is the single source of truth for "which run of zordon
// is this, and where does its state live". It is a leaf package (stdlib
// only) so both the CLI and the resolver can depend on it without cycles.
//
// Every run happens in some workspace — the project root is just the
// implicit workspace named "main". A run from
// <X>/workspaces/<name>/ is the workspace "<name>" over the same
// adopted Alphasfile (<X>/Alphasfile), with its own state dir, hash, tmp
// dir and per-service checkouts. There is no separate "default mode": the
// only thing that differs is the name.
package invocation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// ErrNoAlphasfile reports a directory tree with no Alphasfile at or above it:
// not a zordon project, rather than a broken one.
var ErrNoAlphasfile = errors.New("no " + AlphasfileName)

const MainWorkspace = "main"

const WorkspacesDirName = "workspaces"

// WorkspaceMarker is the empty file `zordon workspace create` drops into a
// workspace dir as an explicit, durable "this is a workspace" signal (also
// read by agents via SKILL.md). The <root>/workspaces/<name>/ path stays
// authoritative, so removing the marker can't un-workspace one.
const WorkspaceMarker = ".workspace"

// AlphasfileName is the manifest filename resolution walks up to find. It lives
// here (not just in the CLI) because ResolveInvocation locates the project root
// by it — locating where state lives is this package's job, even though the
// manifest's *content* identity (ConfigHash) stays a caller concern.
const AlphasfileName = "Alphasfile"

const AlphaLogName = "alpha.log"

// InvocationState is the filesystem-location identity of a run: pure directory
// facts. FsHash depends only on realpath(Dir), so two runs from the same
// physical directory (even via a symlink) get the same FsHash, letting zordon
// re-attach to an already-running alpha; it names the socket / tmp dir and
// answers "is this the same alpha instance?".
//
// The manifest identity (ConfigHash) is deliberately NOT here — it depends on the
// Alphasfile bytes + resolved parent context, so it is computed at the call
// site via ConfigHash() and carried by the resolved alphasfile.Alphasfile.
type InvocationState struct {
	Dir       string            // normalized invocation dir (project root or workspace dir)
	Workspace string            // "main" or "<name>"
	StateDir  string            // <X>/workspaces/<Workspace>
	FsHash    string            // sha8(realpath(Dir)) — instance identity
	TmpDir    string            // $TMPDIR/zordon-<FsHash>  (short; sockets live here)
	Env       map[string]string // injected into spawned services

	// OwnedServices is the set of services this (named) workspace took at
	// `zordon workspace create <ws> [svc ...]`. Populated by build() from a
	// scan of <StateDir>/src/**/.git (a .git file = a real `git worktree
	// add` was performed). Services NOT in this set fall back to the anchor
	// Alphasfile's resolved dir (same as the main workspace's InPlace) so
	// they share the user's live tree instead of getting a forked, empty
	// per-workspace checkout.
	//
	// nil (the zero value) is "ownership unknown" — preserved for legacy
	// struct-literal callers and historical behavior (treat every service
	// as owned). Never consulted in the main workspace.
	OwnedServices map[string]bool
}

// OwnsService reports whether the named workspace carries its own per-service
// checkout for svc. Always false in the main workspace (main never forks; it
// uses the live src tree in place). In named workspaces: nil OwnedServices ⇒
// legacy "all owned" default (struct-literal callers in tests); non-nil ⇒
// explicit set membership (the production path, populated from disk in
// build()). MainWorkspace is matched case-insensitively; an empty Workspace is
// still treated as a (degenerate) named workspace, matching the historical
// eval semantics relied on by oracle tests.
func (i *InvocationState) OwnsService(svc string) bool {
	if i == nil || strings.EqualFold(i.Workspace, MainWorkspace) {
		return false
	}
	if i.OwnedServices == nil {
		return true
	}
	return i.OwnedServices[svc]
}

// CheckoutPath is where service <svc>'s git worktree is materialized for
// this invocation.
func (i *InvocationState) CheckoutPath(svc string) string {
	return filepath.Join(i.StateDir, "src", svc)
}

// ConfinedStatePath builds a relative path inside StateDir, rejecting absolute
// segments, parent traversal, and symlink escapes out of StateDir.
func (i *InvocationState) ConfinedStatePath(parts ...string) (zfs.Path, error) {
	if i == nil || strings.TrimSpace(i.StateDir) == "" {
		return zfs.Path{}, errors.New("invocation: state directory is empty")
	}
	return zfs.NewPathBuilder(i.StateDir, zfs.ConfinedRelative()).Build(parts...)
}

// ConfinedCheckoutPath builds <StateDir>/src/<svc>, validating that src stays
// inside StateDir and the service checkout stays strictly beneath src.
func (i *InvocationState) ConfinedCheckoutPath(svc string) (zfs.Path, error) {
	srcDir, err := i.ConfinedStatePath("src")
	if err != nil {
		return zfs.Path{}, err
	}
	return zfs.NewPathBuilder(srcDir.String(), zfs.ConfinedRelative()).Build(filepath.FromSlash(svc))
}

// BinDir is where build outputs land for this invocation — deliberately
// OUTSIDE the source checkouts so building never dirties a `dir` primary's
// git worktree. This is what fs::bin() returns.
func (i *InvocationState) BinDir() string {
	return filepath.Join(i.StateDir, "bin")
}

// ProjectRoot is the directory the leaf Alphasfile lives in (the workspace's
// <X>). Relative `dir` primaries resolve against this.
func (i *InvocationState) ProjectRoot() string {
	if i == nil || strings.TrimSpace(i.StateDir) == "" {
		return ""
	}
	// StateDir == <root>/workspaces/<ws>
	return filepath.Dir(filepath.Dir(filepath.Clean(i.StateDir)))
}

// Project returns the Project this invocation belongs to.
func (i *InvocationState) Project() Project {
	if i == nil {
		panic("invocation: nil InvocationState")
	}
	return NewProject(i.ProjectRoot())
}

// WorkspaceName returns the validated WorkspaceName for this invocation.
func (i *InvocationState) WorkspaceName() (WorkspaceName, error) {
	if i == nil || i.Workspace == "" || i.Workspace == MainWorkspace {
		return MainWorkspaceName(), nil
	}
	return ParseWorkspaceName(i.Workspace)
}

// SocketPath is the alpha control socket for this invocation (kept under
// $TMPDIR to stay within the unix-socket path length limit).
func (i *InvocationState) SocketPath() string {
	if i == nil {
		panic("invocation: nil InvocationState")
	}
	return filepath.Join(i.TmpDir, "alpha.sock")
}

// LegacyFsHash is a temporary upgrade-migration shim returning the
// pre-canonicalization hash of filepath.Clean(Dir) when Dir traverses a
// symlink, or "" when lexical and physical paths agree. Probe-only: callers
// may use it to locate or reap pre-canonicalization state, never to create new
// state. Removable once the release backwards-compatibility window passes.
func (i *InvocationState) LegacyFsHash() string {
	if i == nil {
		panic("invocation: nil InvocationState")
	}
	if strings.TrimSpace(i.Dir) == "" {
		return ""
	}
	clean := filepath.Clean(i.Dir)
	if canonicalHashDir(clean) == clean {
		return ""
	}
	return shortSum([]byte(clean))
}

// LegacySocketPath is a temporary upgrade-migration shim returning the
// pre-canonicalization control socket path when Dir traverses a symlink, or ""
// when lexical and physical paths agree. Probe-only: callers may dial it to
// query or stop an already-running pre-upgrade alpha, never listen on it.
// Removable once the release backwards-compatibility window passes.
func (i *InvocationState) LegacySocketPath() string {
	legacyHash := i.LegacyFsHash()
	if legacyHash == "" {
		return ""
	}
	return filepath.Join(zfs.SystemTempDir(), "zordon-"+legacyHash, "alpha.sock")
}

// SocketPaths returns SocketPath followed by LegacySocketPath when distinct.
// Probe-only helper for clients that must still reach pre-canonicalization
// symlink alphas during upgrade; new alphas always listen on SocketPath. Once
// the legacy migration shim is removed, this collapses to SocketPath.
func (i *InvocationState) SocketPaths() []string {
	primary := i.SocketPath()
	if legacy := i.LegacySocketPath(); legacy != "" {
		return []string{primary, legacy}
	}
	return []string{primary}
}

// AlphaLogPath lives in the (in-tree) state dir.
func (i *InvocationState) AlphaLogPath() string { return filepath.Join(i.StateDir, AlphaLogName) }

// HasAlphaLog reports whether stateDir carries a regular alpha.log file
// (following symlinks for compatibility with pre-hardening symlinked state).
func HasAlphaLog(stateDir string) bool {
	if strings.TrimSpace(stateDir) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(stateDir, AlphaLogName))
	return err == nil && info.Mode().IsRegular()
}

// IsProjectRoot reports whether dir carries a regular Alphasfile manifest.
func IsProjectRoot(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(dir, AlphasfileName))
	return err == nil && info.Mode().IsRegular()
}

// HasWorkspaceMarker reports whether dir carries a regular .workspace marker file.
func HasWorkspaceMarker(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(dir, WorkspaceMarker))
	return err == nil && info.Mode().IsRegular()
}

// HasMainStateDir reports whether root contains a workspaces/main state directory.
func HasMainStateDir(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	info, err := zfs.Stat(filepath.Join(root, WorkspacesDirName, MainWorkspace))
	return err == nil && info.IsDir()
}

// IsWorkspacesDir reports whether dir names a project's workspaces directory:
// either the canonical "workspaces" spelling, or a case-variant directory that
// resolves to the same directory as its sibling "workspaces" (for example on a
// case-insensitive filesystem or via a symlink).
func IsWorkspacesDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	clean := filepath.Clean(dir)
	base := filepath.Base(clean)
	if base == WorkspacesDirName {
		return true
	}
	if !strings.EqualFold(base, WorkspacesDirName) {
		return false
	}
	parent := filepath.Dir(clean)
	if parent == clean {
		return false
	}
	fiDir, err := zfs.Stat(clean)
	if err != nil || !fiDir.IsDir() {
		return false
	}
	fiCanonical, err := zfs.Stat(filepath.Join(parent, WorkspacesDirName))
	if err != nil || !fiCanonical.IsDir() {
		return false
	}
	return zfs.SameFile(fiDir, fiCanonical)
}

// ResolveInvocation walks up from cwd to determine the run's identity, the way
// git resolves a repo from any subdir:
//
//   - workspace: the enclosing workspace boundary (workspaceBoundary);
//     "main" if none.
//   - root: the nearest Alphasfile strictly above that boundary (or at/above
//     cwd when there is no boundary). Searching strictly above the boundary
//     stops a service checkout's or rogue workspace Alphasfile from being
//     adopted as a project root and materializing a nested stack (issue #73).
//   - invocationDir: the instance-identity seed (FsHash). It is the workspace
//     dir when in a workspace, else the root — so EVERY subdir of a project
//     resolves to the same instance instead of forking one per cwd.
//
// Named workspace boundaries are validated for syntax, reserved/main collision,
// and symlink confinement before returning.
func ResolveInvocation(cwd string) (root, workspace, invocationDir string, err error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", "", "", err
	}
	root, workspace, invocationDir, err = resolveInvocationLexical(abs)
	if err == nil {
		realAbs, evalErr := zfs.EvalExisting(abs)
		if evalErr != nil || realAbs == abs {
			return root, workspace, invocationDir, nil
		}
		if workspace == MainWorkspace {
			if _, _, inRealWS := workspaceBoundary(realAbs); inRealWS {
				return resolveInvocationLexical(realAbs)
			}
			return root, workspace, invocationDir, nil
		}
		if isWorkspaceAlias(root, invocationDir) {
			return resolveInvocationLexical(realAbs)
		}
		return root, workspace, invocationDir, nil
	}
	if !errors.Is(err, ErrNoAlphasfile) {
		if wsDir, wsRoot, inWS := workspaceBoundary(abs); inWS &&
			wsDir != filepath.Join(wsRoot, WorkspacesDirName, filepath.Base(wsDir)) {
			if _, checkErr := zfs.NewPathBuilder(wsRoot, zfs.Confine(), zfs.StrictDescendant()).Check(wsDir); checkErr == nil && isWorkspaceAlias(wsRoot, wsDir) {
				if realAbs, evalErr := zfs.EvalExisting(abs); evalErr == nil && realAbs != abs {
					return resolveInvocationLexical(realAbs)
				}
			}
		}
		return "", "", "", err
	}
	realAbs, evalErr := zfs.EvalExisting(abs)
	if evalErr != nil || realAbs == abs {
		return "", "", "", err
	}
	rRoot, rWS, rInv, rErr := resolveInvocationLexical(realAbs)
	if rErr != nil {
		if errors.Is(rErr, ErrNoAlphasfile) {
			return "", "", "", err
		}
		return "", "", "", rErr
	}
	return rRoot, rWS, rInv, nil
}

// NewInvocationState builds the leaf invocation for a run started from cwd. It
// walks up (ResolveInvocation) to the workspace boundary and project Alphasfile,
// so a run from any subdir resolves to the SAME instance as one from the root —
// the identity (FsHash, StateDir) comes from the resolved root/workspace, never
// from the raw cwd, which is what kept a subdir from forking a nested stack.
// Pure directory facts: the manifest identity (ConfigHash) is NOT here — it is
// the resolved Alphasfile's concern (see ConfigHash + alphasfile.Alphasfile.CfgHash).
func NewInvocationState(cwd string) (*InvocationState, error) {
	root, ws, invocationDir, err := ResolveInvocation(cwd)
	if err != nil {
		return nil, err
	}
	return build(invocationDir, root, ws), nil
}

// NewInvocationStateAt builds the invocation rooted directly at alphasfileDir
// without walking up for an Alphasfile. Used for federation parents (always
// "main" rooted at the file's dir) and for probing candidate directories during
// a deleted-Alphasfile `zordon stop` ancestor walk.
func NewInvocationStateAt(alphasfileDir string) (*InvocationState, error) {
	abs, err := filepath.Abs(alphasfileDir)
	if err != nil {
		return nil, err
	}
	return build(abs, abs, MainWorkspace), nil
}

// ConfigHash is the manifest identity: sha8 of the Alphasfile bytes joined with
// the serialized resolved parent context. It changes whenever the manifest (or
// any federation parent it sees) changes, and drives drift detection. It lives
// here (next to FsHash) because both share shortSum, but it is a property of
// the (bytes, parent) pair — NOT of the directory — so it is computed at the
// call site, never stored on InvocationState.
func ConfigHash(afBytes, parentCtx []byte) string {
	return shortSum(afBytes, parentCtx)
}

func resolveInvocationLexical(abs string) (root, workspace, invocationDir string, err error) {
	wsDir, wsRoot, inWorkspace := workspaceBoundary(abs)
	if inWorkspace {
		wsName, err := ParseWorkspaceName(filepath.Base(wsDir))
		if err != nil {
			return "", "", "", err
		}
		if wsName.IsMain() {
			return "", "", "", fmt.Errorf("invocation: %w (%s is the %q state directory, not a named workspace; run from %s instead)", ErrMainWorkspace, wsDir, MainWorkspace, wsRoot)
		}
		wsPath, err := NewProject(wsRoot).Workspace(wsName).Path()
		if err != nil {
			return "", "", "", err
		}
		if wsDir != wsPath.String() {
			if _, err := zfs.NewPathBuilder(wsRoot, zfs.Confine(), zfs.StrictDescendant()).Check(wsDir); err != nil {
				return "", "", "", err
			}
		}
		return wsRoot, wsName.Name(), wsDir, nil
	}
	for d := abs; ; {
		if IsProjectRoot(d) {
			return d, MainWorkspace, d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", "", "", fmt.Errorf("invocation: %w at or above %s", ErrNoAlphasfile, abs)
		}
		d = parent
	}
}

func isWorkspaceAlias(wsRoot, wsDir string) bool {
	cleanRoot := filepath.Clean(wsRoot)
	cleanDir := filepath.Clean(wsDir)
	realWs, err := zfs.EvalExisting(cleanDir)
	if err != nil || realWs == cleanDir {
		return false
	}
	if cleanDir == filepath.Join(cleanRoot, WorkspacesDirName, filepath.Base(cleanDir)) {
		if filepath.Join(canonicalHashDir(filepath.Dir(cleanDir)), filepath.Base(cleanDir)) == realWs {
			return false
		}
	}
	realBoundaryDir, realBoundaryRoot, ok := workspaceBoundary(realWs)
	if !ok {
		return false
	}
	realRoot := canonicalHashDir(cleanRoot)
	lexRel, err1 := filepath.Rel(cleanRoot, cleanDir)
	realRel, err2 := filepath.Rel(realRoot, realBoundaryDir)
	if err1 != nil || err2 != nil {
		return true
	}
	return realBoundaryRoot != realRoot || lexRel != realRel
}

// workspaceBoundary walks up from abs to the outermost enclosing workspace
// boundary. Both conventional <root>/workspaces/<name> boundaries (grandparent
// carries an Alphasfile) and .workspace marker boundaries (carrying .workspace
// without an Alphasfile of their own, with an enclosing Alphasfile strictly
// above) participate on equal footing so an outer boundary always shadows any
// nested workspaces/ dir or .workspace marker inside a checked-out service
// repo. Case-variant workspaces/ directory spellings on case-insensitive
// filesystems are canonicalized to <root>/workspaces/<name>.
func workspaceBoundary(abs string) (wsDir, root string, ok bool) {
	var confirmedDir, confirmedRoot string
	var pendingMarker string
	for d := filepath.Clean(abs); ; {
		projectRoot := IsProjectRoot(d)
		if pendingMarker != "" && projectRoot {
			confirmedDir = pendingMarker
			confirmedRoot = d
			pendingMarker = ""
		}
		if convDir, convRoot, ok := conventionalWorkspaceBoundary(d); ok {
			confirmedDir = convDir
			confirmedRoot = convRoot
			pendingMarker = ""
		} else if !projectRoot && HasWorkspaceMarker(d) {
			pendingMarker = d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if confirmedDir != "" {
		return confirmedDir, confirmedRoot, true
	}
	return "", "", false
}

func conventionalWorkspaceBoundary(dir string) (wsDir, root string, ok bool) {
	parent := filepath.Dir(dir)
	if parent == dir {
		return "", "", false
	}
	grandparent := filepath.Dir(parent)
	if grandparent == parent || !IsWorkspacesDir(parent) || !IsProjectRoot(grandparent) {
		return "", "", false
	}
	return filepath.Join(grandparent, WorkspacesDirName, filepath.Base(dir)), grandparent, true
}

// shortSum returns the first 16 hex chars of sha256(parts joined by 0-byte).
// Joining with NUL keeps boundaries unambiguous so two distinct inputs can
// never collide by concatenation.
func shortSum(parts ...[]byte) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func canonicalHashDir(dir string) string {
	clean := filepath.Clean(dir)
	if realDir, err := zfs.EvalExisting(clean); err == nil {
		return realDir
	}
	return clean
}

func build(dir, root, ws string) *InvocationState {
	stateDir := filepath.Join(root, WorkspacesDirName, ws)
	fsh := shortSum([]byte(canonicalHashDir(dir)))
	tmp := filepath.Join(zfs.SystemTempDir(), "zordon-"+fsh)
	return &InvocationState{
		Dir:           dir,
		Workspace:     ws,
		StateDir:      stateDir,
		FsHash:        fsh,
		TmpDir:        tmp,
		OwnedServices: scanOwnedServices(stateDir, ws),
		Env: map[string]string{
			"ZORDON_WORKSPACE": ws,
			"ZORDON_STATE_DIR": stateDir,
			"ZORDON_FS_HASH":   fsh,
		},
	}
}

// scanOwnedServices reads the .git files under <stateDir>/src, the gitlink
// each real `git worktree add` leaves, and keys them by the path
// below src, which is the service's display name: <svc>, <module>/<svc>, or
// <package>/<component>/<svc>. A directory that holds a marker is a checkout,
// so nothing below it is read. Returns nil for the main workspace
// (irrelevant — main never forks) and for a fresh workspace with no
// materialized services (== "ownership unknown", legacy default).
func scanOwnedServices(stateDir, ws string) map[string]bool {
	if ws == "" || strings.EqualFold(ws, MainWorkspace) {
		return nil
	}
	owned := map[string]bool{}
	var scan func(dir, name string, depth int)
	scan = func(dir, name string, depth int) {
		entries, err := zfs.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub := filepath.Join(dir, e.Name())
			svc := path.Join(name, e.Name())
			// A worktree's .git is a file; a directory is the plain clone
			// of an unpicked git source, for the next start to rebuild.
			if info, err := zfs.Stat(filepath.Join(sub, ".git")); err == nil {
				if info.Mode().IsRegular() {
					owned[svc] = true
				}
				continue
			}
			// A display name has at most three segments; deeper is a
			// checkout's own tree, or a leftover, and not worth walking.
			if depth < 3 {
				scan(sub, svc, depth+1)
			}
		}
	}
	scan(filepath.Join(stateDir, "src"), "", 1)
	if len(owned) == 0 {
		return nil
	}
	return owned
}
