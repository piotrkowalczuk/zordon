package invocation

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

var (
	ErrMainWorkspace       = errors.New(`cannot modify "main" workspace`)
	ErrWorkspaceExists     = errors.New("workspace already exists")
	ErrNoWorkspace         = errors.New("no such workspace")
	ErrBrokenWorkspaceLink = errors.New("workspace path is a broken symlink")
)

// WorkspaceName is a validated workspace identifier: either MainWorkspace
// ("main", also represented by the zero value) or a named label matching
// [A-Za-z0-9_-]+. Implements flag.Value so cmd/ binaries bind it directly as a
// flag; Set rejects empty strings so an unset or empty flag cannot masquerade
// as an explicit main workspace selection.
//
// Because the underlying field is unexported, callers outside package
// invocation cannot construct an unvalidated name.
type WorkspaceName struct {
	name string
}

// ParseWorkspaceName validates a non-empty workspace name ([A-Za-z0-9_-]+).
func ParseWorkspaceName(s string) (WorkspaceName, error) {
	if s == "" {
		return WorkspaceName{}, errors.New("invocation: workspace name cannot be empty")
	}
	if err := validateWorkspaceName(s); err != nil {
		return WorkspaceName{}, err
	}
	return WorkspaceName{name: s}, nil
}

// MainWorkspaceName returns an explicitly set WorkspaceName for MainWorkspace.
func MainWorkspaceName() WorkspaceName {
	return WorkspaceName{name: MainWorkspace}
}

func (w *WorkspaceName) String() string {
	if w == nil || w.name == "" {
		return MainWorkspace
	}
	return w.name
}

func (w *WorkspaceName) Set(s string) error {
	parsed, err := ParseWorkspaceName(s)
	if err != nil {
		return err
	}
	*w = parsed
	return nil
}

// Name returns the workspace label (MainWorkspace for the zero value or any main variant).
func (w WorkspaceName) Name() string {
	if w.IsMain() {
		return MainWorkspace
	}
	return w.name
}

// IsMain reports whether this is the implicit project-root workspace.
func (w WorkspaceName) IsMain() bool {
	return w.name == "" || strings.EqualFold(w.name, MainWorkspace)
}

// IsSet reports whether a workspace name was explicitly supplied.
func (w WorkspaceName) IsSet() bool {
	return w.name != ""
}

// Project addresses a zordon project rooted at the directory containing its
// Alphasfile and owns the on-disk layout of its workspaces.
type Project struct {
	root string
}

// NewProject returns a Project rooted at root.
func NewProject(root string) Project {
	if strings.TrimSpace(root) == "" {
		panic("invocation: NewProject requires non-empty root")
	}
	return Project{root: filepath.Clean(root)}
}

// DiscoverProject walks up from cwd to locate the enclosing project.
func DiscoverProject(cwd string) (Project, error) {
	root, _, _, err := ResolveInvocation(cwd)
	if err != nil {
		return Project{}, err
	}
	return NewProject(root), nil
}

func (p Project) Root() string {
	return p.revealRoot()
}

func (p Project) Alphasfile() string {
	return filepath.Join(p.revealRoot(), AlphasfileName)
}

func (p Project) WorkspacesDir() string {
	return filepath.Join(p.revealRoot(), WorkspacesDirName)
}

// HasWorkspacesDir reports whether <root>/workspaces exists as a directory
// (following symlinks so a user-created workspaces symlink counts).
func (p Project) HasWorkspacesDir() bool {
	info, err := zfs.Stat(p.WorkspacesDir())
	return err == nil && info.IsDir()
}

func (p Project) Workspace(name WorkspaceName) Workspace {
	_ = p.revealRoot()
	return Workspace{project: p, name: name}
}

// ListWorkspaces returns all valid named workspaces under <root>/workspaces,
// sorted by name. Returns nil, nil when the workspaces directory does not exist.
func (p Project) ListWorkspaces() ([]Workspace, error) {
	entries, err := zfs.ReadDir(p.WorkspacesDir())
	if err != nil {
		if zfs.IsMissingErr(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Workspace
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name, err := ParseWorkspaceName(e.Name())
		if err != nil || name.IsMain() {
			continue
		}
		out = append(out, p.Workspace(name))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].name.Name() < out[j].name.Name()
	})
	return out, nil
}

// Workspace addresses a single workspace within a Project.
type Workspace struct {
	project Project
	name    WorkspaceName
}

func (w Workspace) Project() Project {
	_ = w.project.revealRoot()
	return w.project
}

func (w Workspace) Name() WorkspaceName {
	_ = w.project.revealRoot()
	return w.name
}

func (w Workspace) IsMain() bool {
	_ = w.project.revealRoot()
	return w.name.IsMain()
}

// Dir returns the working directory of this workspace: the project root for
// "main", or <root>/workspaces/<name> for a named workspace.
func (w Workspace) Dir() string {
	root := w.project.revealRoot()
	if w.name.IsMain() {
		return root
	}
	return w.StateDir()
}

// StateDir returns <root>/workspaces/<name> for any workspace (including "main").
func (w Workspace) StateDir() string {
	name := w.name.Name()
	if err := validateWorkspaceName(name); err != nil {
		panic("invocation: unvalidated WorkspaceName: " + err.Error())
	}
	return filepath.Join(w.project.WorkspacesDir(), name)
}

// Path returns the validated zfs.Path for this workspace's working directory:
// the project root for "main", or a confined child under <root>/workspaces for
// a named workspace (rejecting symlink escapes and reserved aliases).
func (w Workspace) Path() (zfs.Path, error) {
	root := w.project.revealRoot()
	if w.name.IsMain() {
		return zfs.NewPathBuilder(root).Build()
	}
	return w.project.workspacePathBuilder().Build(w.name.Name())
}

// ConfinedCheckoutPath builds <wsPath>/src/<svc> for a named workspace,
// rejecting main, escaping segments, and symlink escapes.
func (w Workspace) ConfinedCheckoutPath(svc string) (zfs.Path, error) {
	_ = w.project.revealRoot()
	if w.name.IsMain() {
		return zfs.Path{}, fmt.Errorf("invocation: %w", ErrMainWorkspace)
	}
	wsPath, err := w.Path()
	if err != nil {
		return zfs.Path{}, err
	}
	srcDir, err := zfs.NewPathBuilder(wsPath.String(), zfs.ConfinedRelative()).Build("src")
	if err != nil {
		return zfs.Path{}, err
	}
	return zfs.NewPathBuilder(srcDir.String(), zfs.ConfinedRelative()).Build(filepath.FromSlash(svc))
}

// VerifyExists confirms that this workspace exists on disk as a directory with
// exact on-disk casing (failing closed on unreadable directories, broken
// symlinks, and non-directory collisions).
func (w Workspace) VerifyExists() (zfs.Path, error) {
	dir, err := w.Path()
	if err != nil {
		return zfs.Path{}, err
	}
	if w.name.IsMain() {
		fi, err := dir.Stat()
		if err != nil {
			if zfs.IsMissingErr(err) {
				return zfs.Path{}, fmt.Errorf("%w %q", ErrNoWorkspace, MainWorkspace)
			}
			return zfs.Path{}, err
		}
		if !fi.IsDir() {
			return zfs.Path{}, fmt.Errorf("workspace %q path %s is not a workspace directory; remove or move it manually", MainWorkspace, dir.String())
		}
		return dir, nil
	}
	if err := verifyWorkspaceExactCase(w); err != nil {
		return zfs.Path{}, err
	}
	fi, err := dir.Stat()
	if err != nil {
		if zfs.IsMissingErr(err) {
			return zfs.Path{}, fmt.Errorf("%w: %q at %s (remove the broken symlink with: zordon workspace rm %s)", ErrBrokenWorkspaceLink, w.name.Name(), dir.String(), w.name.Name())
		}
		return zfs.Path{}, err
	}
	if !fi.IsDir() {
		return zfs.Path{}, fmt.Errorf("workspace %q path %s is not a workspace directory; remove or move it manually", w.name.Name(), dir.String())
	}
	return dir, nil
}

func (w Workspace) Exists() bool {
	_, err := w.VerifyExists()
	return err == nil
}

// Create materializes a named workspace directory and writes its .workspace marker.
func (w Workspace) Create() error {
	_ = w.project.revealRoot()
	if w.name.IsMain() {
		return fmt.Errorf("invocation: %w", ErrMainWorkspace)
	}
	dir, err := w.Path()
	if err != nil {
		return err
	}
	if err := zfs.EnsureSharedDir(w.project.WorkspacesDir()); err != nil {
		return err
	}
	if err := dir.MkdirShared(); err != nil {
		if zfs.IsExistErr(err) {
			return workspaceExistsError(w.name.Name(), dir.String())
		}
		return err
	}
	marker, err := zfs.NewPathBuilder(dir.String(), zfs.ConfinedChild()).Build(WorkspaceMarker)
	if err != nil {
		_ = zfs.RemoveIfPresent(dir.String())
		return err
	}
	if err := marker.WriteAtomic(nil); err != nil {
		_ = zfs.RemoveIfPresent(dir.String())
		return err
	}
	return nil
}

// Remove deletes a named workspace directory under <root>/workspaces/<name>.
func (w Workspace) Remove() error {
	_ = w.project.revealRoot()
	if w.name.IsMain() {
		return fmt.Errorf("invocation: %w", ErrMainWorkspace)
	}
	dir, err := w.Path()
	if err != nil {
		return err
	}
	lfi, err := zfs.Lstat(dir.String())
	if err != nil {
		if zfs.IsMissingErr(err) {
			return fmt.Errorf("%w %q", ErrNoWorkspace, w.name.Name())
		}
		return err
	}
	if err := verifyWorkspaceExactCase(w); err != nil {
		return err
	}
	if !lfi.IsDir() {
		if lfi.Mode()&fs.ModeSymlink == 0 {
			return fmt.Errorf("workspace %q path %s is not a workspace directory; remove or move it manually", w.name.Name(), dir.String())
		}
		sfi, serr := zfs.Stat(dir.String())
		if serr != nil {
			if !zfs.IsMissingErr(serr) {
				return fmt.Errorf("workspace %q path %s: %w", w.name.Name(), dir.String(), serr)
			}
		} else if !sfi.IsDir() {
			return fmt.Errorf("workspace %q path %s does not point to a workspace directory; remove or move it manually", w.name.Name(), dir.String())
		}
	}
	return dir.RemoveTree()
}

// Invocation builds the InvocationState for this workspace.
func (w Workspace) Invocation() (*InvocationState, error) {
	absRoot, err := filepath.Abs(w.project.revealRoot())
	if err != nil {
		return nil, err
	}
	if !IsProjectRoot(absRoot) {
		return nil, fmt.Errorf("invocation: %w at %s", ErrNoAlphasfile, absRoot)
	}
	ws := NewProject(absRoot).Workspace(w.name)
	dir, err := ws.Path()
	if err != nil {
		return nil, err
	}
	return build(dir.String(), absRoot, ws.name.Name()), nil
}

func (p Project) revealRoot() string {
	if p.root == "" {
		panic("invocation: zero Project (construct with NewProject or DiscoverProject)")
	}
	return p.root
}

// workspacePathBuilder trusts WorkspacesDir itself as the confinement anchor so
// a user-created <root>/workspaces symlink onto a separate disk remains valid.
func (p Project) workspacePathBuilder() zfs.PathBuilder {
	return zfs.NewPathBuilder(p.WorkspacesDir(), zfs.ConfinedChild(), zfs.DenyNames(MainWorkspace))
}

func validateWorkspaceName(s string) error {
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_'
		if !ok {
			return fmt.Errorf("invocation: workspace name %q: only [A-Za-z0-9_-] allowed", s)
		}
	}
	if strings.EqualFold(s, MainWorkspace) && s != MainWorkspace {
		return fmt.Errorf("invocation: workspace name %q: reserved (collides with %q on case-insensitive filesystems)", s, MainWorkspace)
	}
	return nil
}

func verifyWorkspaceExactCase(w Workspace) error {
	wsDir := w.project.WorkspacesDir()
	want := w.name.Name()
	entries, err := zfs.ReadDir(wsDir)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return fmt.Errorf("%w %q; create it with: zordon workspace create %s", ErrNoWorkspace, want, want)
		}
		return fmt.Errorf("cannot read workspaces directory %s: %w (ensure it is a readable directory, e.g. chmod u+rx %s)", wsDir, err, wsDir)
	}
	for _, e := range entries {
		if e.Name() == want {
			return nil
		}
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), want) {
			return fmt.Errorf("workspace %q does not match on-disk directory %q; pass --workspace=%s", want, e.Name(), e.Name())
		}
	}
	return fmt.Errorf("%w %q; create it with: zordon workspace create %s", ErrNoWorkspace, want, want)
}

func workspaceExistsError(name, dirPath string) error {
	lfi, err := zfs.Lstat(dirPath)
	if err != nil || lfi.IsDir() {
		return fmt.Errorf("%w: %q at %s", ErrWorkspaceExists, name, dirPath)
	}
	if lfi.Mode()&fs.ModeSymlink != 0 {
		if _, serr := zfs.Stat(dirPath); zfs.IsMissingErr(serr) {
			return fmt.Errorf("%w: %q at %s is a broken symlink (remove it with: zordon workspace rm %s)", ErrWorkspaceExists, name, dirPath, name)
		}
		return fmt.Errorf("%w: %q at %s", ErrWorkspaceExists, name, dirPath)
	}
	return fmt.Errorf("%w: %q at %s is not a directory; remove or move it manually", ErrWorkspaceExists, name, dirPath)
}
