package alphasfile

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zlock"
)

const (
	// LockFileName sits next to an entrypoint and pins every remote
	// repository its imports name to a commit.
	LockFileName = "zordon.lock"
	// ModFileName marks the root of a module: `module = "<identity>"` and
	// the require blocks that pin the repositories its files import.
	ModFileName = "zordon.mod"
)

// Fetcher gets the repositories that imports name by identity.
type Fetcher interface {
	// Resolve returns the commit ref points at now, fetching as needed.
	Resolve(repo zgit.Repo, ref zgit.Ref) (commit zgit.Commit, err error)
	// Materialize checks repo out at commit into dest, reusing a finished
	// checkout of the same commit.
	Materialize(repo zgit.Repo, commit zgit.Commit, dest string) error
}

// LoadOptions tunes how LoadTreeWith follows imports.
type LoadOptions struct {
	// Chain lists the Alphasfile of every federation level of the current
	// invocation. Importing one of them as a package is an error: it would
	// run in two levels at once.
	Chain []string
	// Home is the zordon home; remote checkouts live under Home/mod.
	Home string
	// Search are the directories of the zordon.work that applies, already
	// absolute. A repository they provide is read from there, not fetched.
	Search []string
	// LockPath is the lock file of the entrypoint; empty disables locking.
	LockPath string
	// Keychain serializes reading and rewriting the lock across zordon
	// processes; the zero keychain leaves that to the caller.
	Keychain zlock.GlobalKeychain
	// Fetcher gets remote repositories; nil means remote imports resolve
	// only from the lock and the existing checkouts.
	Fetcher Fetcher
	// Update lists repositories to re-resolve to their newest commit;
	// UpdateAll re-resolves every one.
	Update    []string
	UpdateAll bool
	// LoadWorkspaceImports resolves, fetches, and parses imports inside the
	// entrypoint's workspace {} block. When false, workspace fragments are not
	// touched (so a broken or missing fragment never blocks stack commands
	// like start/status), while already-pinned workspace-only repos in
	// zordon.lock are still marked used so rewriting the lock never prunes them.
	LoadWorkspaceImports bool
	// UpdateWorkspaceImports re-resolves remote repositories imported inside
	// workspace {} to the newest commit of their required ref (advancing their
	// lock entries) without bumping unrelated stack-only package pins.
	UpdateWorkspaceImports bool
	// ReadOnlyLock reads existing pins from LockPath as normal, but never
	// creates or rewrites zordon.lock (used by --dry-run previews).
	ReadOnlyLock bool
}

// LockChange is one lock entry that loading added or moved.
type LockChange struct {
	Repo string
	Ref  string
	Old  string
	New  string
}

// ReadWorkFile returns the search directories of a zordon.work file,
// absolute, in declaration order. Relative directories resolve against the
// file's own directory.
func ReadWorkFile(path string) ([]string, error) {
	b, err := zfs.Read(path)
	if err != nil {
		return nil, err
	}
	file, diags := hclparse.NewParser().ParseHCL(b, path)
	if diags.HasErrors() {
		return nil, fmt.Errorf("zordon.work: %s", diags.Error())
	}
	var doc workDoc
	if diags := gohcl.DecodeBody(file.Body, nil, &doc); diags.HasErrors() {
		return nil, fmt.Errorf("zordon.work: %s", diags.Error())
	}
	seen := map[string]hcl.Range{}
	out := make([]string, 0, len(doc.Search))
	for _, s := range doc.Search {
		dir := filepath.Clean(resolveSrcDir(filepath.Dir(path), s.Dir))
		info, err := zfs.Stat(dir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%s: search %q: %s is not a directory", s.DefRange, s.Dir, dir)
		}
		if prev, dup := seen[dir]; dup {
			return nil, fmt.Errorf("%s: search %q repeats the entry at %s", s.DefRange, s.Dir, prev)
		}
		seen[dir] = s.DefRange
		out = append(out, dir)
	}
	return out, nil
}

type resolved struct {
	path     string
	identity string
	confine  string
	repoAt   string
	origin   string
	module   string
	ref      string
	commit   string
	sub      string
	modRoot  string
}

func (r resolved) describeTarget() string {
	p := r.sub
	if p == "" {
		p = "."
	}
	if r.commit != "" {
		rev := r.commit
		if len(rev) > 12 {
			rev = rev[:12]
		}
		if r.ref != "" {
			rev = r.ref + " (" + rev + ")"
		}
		return fmt.Sprintf("module %s at %s, path %s", r.module, rev, p)
	}
	if r.origin != "" {
		mod := r.module
		if mod == "" {
			mod = r.path
		}
		return fmt.Sprintf("module %s (%s), path %s", mod, r.origin, p)
	}
	return fmt.Sprintf("path %s", r.path)
}

type importSource interface {
	visit(f *treeFile) error
	resolve(importer *treeFile, imp *importBlock) (resolved, error)
	resolveWorkspace(importer *treeFile, imp *importBlock) (resolved, error)
	modRootFor(dir string) (string, error)
	shouldLoadWorkspaceImports() bool
	preserveWorkspaceLocks(entry *treeFile)
}

type identitySource struct {
	opts        LoadOptions
	lock        *lockFile
	refs        map[string]refUse
	mods        map[string]*modFile
	scopes      map[*treeFile]*reqScope
	entry       *reqScope
	entryDirect map[string]bool
	changes     []LockChange
	fresh       map[repoRefKey]zgit.Commit
	updated     map[sourceKey]bool
}

type refUse struct {
	ref zgit.Ref
	at  hcl.Range
}

type parsedRequire struct {
	block *requireBlock
	ref   zgit.Ref
}

type reqScope struct {
	where string
	hint  string
	reqs  map[string]*parsedRequire
}

type repoRefKey struct {
	repo zgit.Repo
	ref  zgit.Ref
}

func newIdentitySource(opts LoadOptions) (*identitySource, error) {
	if trimmed := strings.TrimSpace(opts.Home); trimmed != "" {
		p, err := zfs.NewPathBuilder("", zfs.UserPath()).Build(trimmed)
		if err != nil {
			return nil, fmt.Errorf("alphasfile: resolve home %q: %w", opts.Home, err)
		}
		absHome, err := filepath.Abs(p.String())
		if err != nil {
			return nil, fmt.Errorf("alphasfile: resolve home %q: %w", opts.Home, err)
		}
		opts.Home = absHome
	} else {
		opts.Home = ""
	}
	lock, err := readLock(opts.LockPath)
	if err != nil {
		return nil, err
	}
	return &identitySource{
		opts:        opts,
		lock:        lock,
		refs:        map[string]refUse{},
		mods:        map[string]*modFile{},
		scopes:      map[*treeFile]*reqScope{},
		entryDirect: map[string]bool{},
		fresh:       map[repoRefKey]zgit.Commit{},
		updated:     map[sourceKey]bool{},
	}, nil
}

func (s *identitySource) visit(f *treeFile) error {
	mod, err := s.modAbove(f.dir, f.confine)
	if err != nil {
		return err
	}
	own := f.root.fileRequires()
	var sc *reqScope
	if mod != nil {
		if len(own) > 0 {
			return fmt.Errorf("%s: require %q: %s belongs to the module of %s, so its versions live there; move the require into it", own[0].DefRange, own[0].Repo, f.path, mod.path)
		}
		sc = &reqScope{where: mod.path, hint: "to " + mod.path, reqs: mod.reqs}
	} else {
		reqs, err := requireMap(own)
		if err != nil {
			return err
		}
		hint := "at the top of " + f.path
		if f.block != nil {
			hint = fmt.Sprintf("inside package %q in %s", f.block.Name, f.path)
		}
		sc = &reqScope{where: f.path, hint: hint, reqs: reqs}
	}
	s.scopes[f] = sc
	if s.entry == nil {
		s.entry = sc
		for _, imp := range f.root.allImports() {
			if !isLocalPath(imp.Path) {
				if id, err := zgit.ParseIdentity(imp.Path); err == nil {
					if key, _ := matchRequire(sc.reqs, id.Repo().String(), id.Sub()); key != "" {
						s.entryDirect[key] = true
					}
				}
			}
		}
	}
	return nil
}

func (s *identitySource) modRootFor(dir string) (string, error) {
	mod, err := s.modAbove(dir, "")
	if err != nil || mod == nil {
		return "", err
	}
	return filepath.Dir(mod.path), nil
}

func (s *identitySource) shouldLoadWorkspaceImports() bool {
	return s.opts.LoadWorkspaceImports
}

func (s *identitySource) preserveWorkspaceLocks(entry *treeFile) {
	if entry == nil || entry.root == nil || entry.root.Workspace == nil {
		return
	}
	sc := s.scopes[entry]
	if sc == nil {
		return
	}
	for _, wi := range entry.root.Workspace.Imports {
		if isLocalPath(wi.Path) {
			continue
		}
		parsed, err := zgit.ParseIdentity(wi.Path)
		if err != nil || !parsed.Ref().IsEmpty() {
			continue
		}
		repoStr := parsed.Repo().String()
		reqKey, req := matchRequire(sc.reqs, repoStr, parsed.Sub())
		if req == nil {
			continue
		}
		k := sourceKey{repo: reqKey, ref: req.ref}
		if _, locked := s.lock.repos[k]; locked {
			s.lock.preserve[k] = true
		}
	}
}

func (s *identitySource) resolve(importer *treeFile, imp *importBlock) (resolved, error) {
	return s.resolveWith(importer, imp, false)
}

func (s *identitySource) resolveWorkspace(importer *treeFile, imp *importBlock) (resolved, error) {
	return s.resolveWith(importer, imp, s.opts.UpdateWorkspaceImports)
}

func (s *identitySource) resolveWith(importer *treeFile, imp *importBlock, forceUpdate bool) (resolved, error) {
	if imp.Git != nil {
		return resolved{}, fmt.Errorf("%s: %s %q: remote imports (git {}) are not supported yet; name the repository in the path instead, such as github.com/owner/repo/dir, and pin it with require", imp.DefRange, imp.keyword, imp.Path)
	}
	if isLocalPath(imp.Path) {
		return s.resolveLocal(importer, imp)
	}
	return s.resolveRemote(importer, imp, imp.Path, forceUpdate)
}

func (s *identitySource) resolveRemote(importer *treeFile, imp *importBlock, rawPath string, forceUpdate bool) (resolved, error) {
	parsed, err := zgit.ParseIdentity(rawPath)
	if err != nil {
		return resolved{}, fmt.Errorf("%s: %s %q is neither a local path (those start with ./, ../, / or ~/) nor a remote identity such as github.com/owner/repo/dir: %w", imp.DefRange, imp.keyword, imp.Path, err)
	}
	repo := parsed.Repo()
	repoStr := repo.String()
	sub := parsed.Sub()
	sc := s.scopes[importer]
	if !parsed.Ref().IsEmpty() {
		refStr := parsed.Ref().String()
		return resolved{}, fmt.Errorf("%s: %s %q: a version is not part of an import path; drop @%s and add require %q { ref = %q } %s", imp.DefRange, imp.keyword, imp.Path, refStr, repoStr, refStr, sc.hint)
	}
	reqKey, req := matchRequire(sc.reqs, repoStr, sub)
	entryKey, entryReq := matchRequire(s.entry.reqs, repoStr, sub)
	hasSubpathReq := (reqKey != "" && reqKey != repoStr) || (entryKey != "" && entryKey != repoStr)
	if res, ok := sameCheckout(importer, repoStr, sub); ok {
		if !hasSubpathReq {
			return confinedResult(imp, res)
		}
		if req == nil && entryReq != nil {
			reqKey, req = entryKey, entryReq
		}
	}
	if req == nil && entryReq != nil {
		reqKey, req = entryKey, entryReq
	}
	if req == nil {
		return resolved{}, fmt.Errorf("%s: %s %q: no version of %s is required here; add require %q { ref = \"<branch, tag or commit>\" } %s, or run zordon pkg get %s@<ref>", imp.DefRange, imp.keyword, imp.Path, repoStr, repoStr, sc.hint, repoStr)
	}
	id := parsed.Path()
	if res, ok, err := s.search(imp, id); err != nil || ok {
		if ok {
			activeKey, activeRef := reqKey, req.ref
			if sc != s.entry && entryReq != nil && (len(entryKey) > len(reqKey) || !s.entryDirect[entryKey]) {
				activeKey, activeRef = entryKey, entryReq.ref
			}
			k := sourceKey{repo: activeKey, ref: activeRef}
			if _, locked := s.lock.repos[k]; locked {
				s.lock.used[k] = true
			}
		}
		return res, err
	}
	ref, at := req.ref, req.block.DefRange
	if sc != s.entry {
		if entryReq != nil {
			if len(entryKey) > len(reqKey) || !s.entryDirect[entryKey] {
				reqKey, ref = entryKey, entryReq.ref
			}
		} else {
			if prev, seen := s.refs[reqKey]; seen && prev.ref != ref {
				return resolved{}, fmt.Errorf("%s: require %q asks for ref %q, but %s asks for %q; one stack uses one version of a repository, so pin it in %s", req.block.DefRange, reqKey, ref.String(), prev.at, prev.ref.String(), s.entry.where)
			}
			s.refs[reqKey] = refUse{ref: ref, at: at}
		}
	}
	commit, err := s.commitFor(reqKey, repo, ref, imp, forceUpdate)
	if err != nil {
		return resolved{}, err
	}
	if s.opts.Home == "" {
		return resolved{}, fmt.Errorf("%s: %s %q: remote imports need a zordon home for their checkouts", imp.DefRange, imp.keyword, imp.Path)
	}
	dest := filepath.Join(s.opts.Home, "mod", filepath.FromSlash(repoStr)+"@"+commit.String())
	if s.opts.Fetcher == nil {
		info, err := zfs.Stat(dest)
		if err != nil && !zfs.IsMissingErr(err) && !zfs.IsNotDirErr(err) {
			return resolved{}, fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
		}
		if err != nil || !info.IsDir() {
			return resolved{}, fmt.Errorf("%s: %s %q: %s@%s is not checked out and fetching is off", imp.DefRange, imp.keyword, imp.Path, repoStr, commit.Short())
		}
	} else if err := s.opts.Fetcher.Materialize(repo, commit, dest); err != nil {
		return resolved{}, fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
	}
	repoAt := repoStr + "@" + commit.String()
	return confinedResult(imp, resolved{
		path:     filepath.Join(dest, filepath.FromSlash(sub)),
		identity: repoAt + "//" + sub,
		confine:  dest,
		repoAt:   repoAt,
		origin:   repoStr + "@" + commit.Short(),
		module:   repoStr,
		ref:      ref.String(),
		commit:   commit.String(),
		sub:      sub,
		modRoot:  dest,
	})
}

func confinedResult(imp *importBlock, res resolved) (resolved, error) {
	if !confined(res.confine, res.path) {
		return resolved{}, fmt.Errorf("%s: %s %q: leaves the checkout of %s", imp.DefRange, imp.keyword, imp.Path, res.repoAt)
	}
	return res, nil
}

func (s *identitySource) resolveLocal(importer *treeFile, imp *importBlock) (resolved, error) {
	p := filepath.Clean(resolveSrcDir(importer.dir, imp.Path))
	if importer.confine == "" {
		return resolved{path: p, identity: p}, nil
	}
	if !strings.HasPrefix(imp.Path, "./") && !strings.HasPrefix(imp.Path, "../") {
		return resolved{}, fmt.Errorf("%s: %s %q: a file fetched from a remote repository may import relative paths only", imp.DefRange, imp.keyword, imp.Path)
	}
	if !confined(importer.confine, p) {
		return resolved{}, fmt.Errorf("%s: %s %q: leaves the checkout of %s", imp.DefRange, imp.keyword, imp.Path, importer.repoAt)
	}
	rel, err := filepath.Rel(importer.confine, p)
	if err != nil {
		return resolved{}, err
	}
	sub := filepath.ToSlash(rel)
	own, commit, ok := strings.Cut(importer.repoAt, "@")
	if ok && sub != "." {
		sc := s.scopes[importer]
		reqKey, _ := matchRequire(sc.reqs, own, sub)
		entryKey, _ := matchRequire(s.entry.reqs, own, sub)
		if (reqKey != "" && reqKey != own) || (entryKey != "" && entryKey != own) {
			return s.resolveRemote(importer, imp, own+"/"+sub, false)
		}
	}
	return resolved{
		path:     p,
		identity: importer.repoAt + "//" + sub,
		confine:  importer.confine,
		repoAt:   importer.repoAt,
		origin:   importer.origin,
		module:   own,
		commit:   commit,
		sub:      sub,
		modRoot:  importer.confine,
	}, nil
}

func confined(root, p string) bool {
	if root == "" {
		return false
	}
	_, err := zfs.NewPathBuilder(root, zfs.Confine()).Check(p)
	return err == nil
}

func (s *identitySource) search(imp *importBlock, id string) (resolved, bool, error) {
	type hit struct{ dir, path, how, module, sub, modRoot string }
	var hits []hit
	for _, dir := range s.opts.Search {
		if subPath, subMod, subRoot, subRest, err := s.subModOf(dir, id); err != nil {
			return resolved{}, false, err
		} else if subMod != "" {
			hits = append(hits, hit{
				dir:     dir,
				path:    subPath,
				how:     fmt.Sprintf("zordon.mod: module %q", subMod),
				module:  subMod,
				sub:     subRest,
				modRoot: subRoot,
			})
			continue
		}
		mod, err := s.modOf(dir)
		if err != nil {
			return resolved{}, false, err
		}
		if mod != "" && (id == mod || strings.HasPrefix(id, mod+"/")) {
			rest := strings.TrimPrefix(strings.TrimPrefix(id, mod), "/")
			hits = append(hits, hit{
				dir:     dir,
				path:    filepath.Join(dir, filepath.FromSlash(rest)),
				how:     fmt.Sprintf("zordon.mod: module %q", mod),
				module:  mod,
				sub:     rest,
				modRoot: dir,
			})
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(id))
		info, err := zfs.Stat(p)
		if err != nil && !zfs.IsMissingErr(err) && !zfs.IsNotDirErr(err) {
			return resolved{}, false, fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
		}
		if err == nil && info.IsDir() {
			modName, subRest, modRoot := id, "", dir
			if parsed, perr := zgit.ParseIdentity(id); perr == nil {
				modName = parsed.Repo().String()
				subRest = parsed.Sub()
				modRoot = filepath.Join(dir, filepath.FromSlash(modName))
			}
			hits = append(hits, hit{
				dir:     dir,
				path:    p,
				how:     "path " + p,
				module:  modName,
				sub:     subRest,
				modRoot: modRoot,
			})
		}
	}
	switch len(hits) {
	case 0:
		return resolved{}, false, nil
	case 1:
		h := hits[0]
		return resolved{
			path:     h.path,
			identity: h.path,
			origin:   "search " + h.dir,
			module:   h.module,
			sub:      h.sub,
			modRoot:  h.modRoot,
		}, true, nil
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		lines[i] = "  " + h.dir + " (" + h.how + ")"
	}
	return resolved{}, false, fmt.Errorf("%s: %s %q: %s is provided by %d search entries in zordon.work:\n%s\nkeep one of them", imp.DefRange, imp.keyword, imp.Path, id, len(hits), strings.Join(lines, "\n"))
}

func (s *identitySource) modOf(dir string) (string, error) {
	mod, err := s.modIn(dir)
	if err != nil || mod == nil {
		return "", err
	}
	return mod.module, nil
}

func (s *identitySource) subModOf(dir, id string) (string, string, string, string, error) {
	parsed, err := zgit.ParseIdentity(id)
	if err != nil || parsed.Sub() == "" {
		return "", "", "", "", nil
	}
	for cur := parsed.Sub(); cur != ""; {
		subDir := filepath.Join(dir, filepath.FromSlash(cur))
		mod, err := s.modOf(subDir)
		if err != nil {
			return "", "", "", "", err
		}
		if mod != "" && (id == mod || strings.HasPrefix(id, mod+"/")) {
			rest := strings.TrimPrefix(strings.TrimPrefix(id, mod), "/")
			return filepath.Join(subDir, filepath.FromSlash(rest)), mod, subDir, rest, nil
		}
		if i := strings.LastIndexByte(cur, '/'); i >= 0 {
			cur = cur[:i]
		} else {
			cur = ""
		}
	}
	return "", "", "", "", nil
}

func (s *identitySource) modIn(dir string) (*modFile, error) {
	if mod, ok := s.mods[dir]; ok {
		return mod, nil
	}
	mod, err := readMod(dir)
	if err != nil {
		return nil, err
	}
	s.mods[dir] = mod
	return mod, nil
}

func (s *identitySource) modAbove(dir, confine string) (*modFile, error) {
	for {
		if p := filepath.Join(dir, ModFileName); confine != "" && !confined(confine, p) {
			return nil, fmt.Errorf("%s leaves the checkout %s", p, confine)
		}
		mod, err := s.modIn(dir)
		if err != nil || mod != nil {
			return mod, err
		}
		parent := filepath.Dir(dir)
		if parent == dir || dir == confine {
			return nil, nil
		}
		dir = parent
	}
}

func sameCheckout(importer *treeFile, repo, sub string) (resolved, bool) {
	own, commit, ok := strings.Cut(importer.repoAt, "@")
	if !ok || own != repo {
		return resolved{}, false
	}
	return resolved{
		path:     filepath.Join(importer.confine, filepath.FromSlash(sub)),
		identity: importer.repoAt + "//" + sub,
		confine:  importer.confine,
		repoAt:   importer.repoAt,
		origin:   importer.origin,
		module:   own,
		commit:   commit,
		sub:      sub,
		modRoot:  importer.confine,
	}, true
}

func matchRequire(reqs map[string]*parsedRequire, repo, sub string) (string, *parsedRequire) {
	if len(reqs) == 0 {
		return "", nil
	}
	full := repo
	if sub != "" {
		full = repo + "/" + sub
	}
	for cur := full; ; {
		if req := reqs[cur]; req != nil {
			return cur, req
		}
		if cur == repo {
			return "", nil
		}
		i := strings.LastIndexByte(cur, '/')
		cur = cur[:i]
	}
}

func requireMap(blocks []*requireBlock) (map[string]*parsedRequire, error) {
	out := map[string]*parsedRequire{}
	for _, rb := range blocks {
		id, err := zgit.ParseIdentity(rb.Repo)
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s: require %q: %w", rb.DefRange, rb.Repo, err)
		case !id.Ref().IsEmpty() || id.Path() != rb.Repo:
			return nil, fmt.Errorf("%s: require %q: name the repository alone, such as %q, and put the version in ref", rb.DefRange, rb.Repo, id.Path())
		case strings.TrimSpace(rb.Ref) == "":
			return nil, fmt.Errorf("%s: require %q: ref names a branch, tag or commit and cannot be empty", rb.DefRange, rb.Repo)
		}
		ref, err := zgit.ParseRef(rb.Ref)
		if err != nil {
			return nil, fmt.Errorf("%s: require %q: %w", rb.DefRange, rb.Repo, err)
		}
		key := id.Path()
		if prev, dup := out[key]; dup {
			return nil, fmt.Errorf("%s: require %q repeats the require at %s", rb.DefRange, rb.Repo, prev.block.DefRange)
		}
		out[key] = &parsedRequire{block: rb, ref: ref}
	}
	return out, nil
}

func (s *identitySource) commitFor(reqKey string, vcsRepo zgit.Repo, ref zgit.Ref, imp *importBlock, forceUpdate bool) (zgit.Commit, error) {
	k := sourceKey{repo: reqKey, ref: ref}
	fk := repoRefKey{repo: vcsRepo, ref: ref}
	commit, locked := s.lock.repos[k]
	shouldUpdate := forceUpdate || s.updating(reqKey, vcsRepo.String())
	if locked && (!shouldUpdate || s.updated[k]) {
		s.lock.used[k] = true
		return commit, nil
	}
	if c := s.fresh[fk]; !c.IsZero() {
		commit = c
	} else {
		if s.opts.Fetcher == nil {
			return zgit.Commit{}, fmt.Errorf("%s: %s %q: %s@%s is not in %s and fetching is off", imp.DefRange, imp.keyword, imp.Path, reqKey, ref.String(), LockFileName)
		}
		var err error
		commit, err = s.opts.Fetcher.Resolve(vcsRepo, ref)
		if err != nil {
			return zgit.Commit{}, fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
		}
		s.fresh[fk] = commit
	}
	old := s.lock.repos[k]
	if old.IsZero() {
		if init, ok := s.lock.initial[reqKey]; ok && !s.lock.used[sourceKey{repo: reqKey, ref: init.ref}] {
			old = init.commit
		}
	}
	if !locked || s.lock.repos[k] != commit {
		oldStr := ""
		if !old.IsZero() {
			oldStr = old.String()
		}
		s.changes = append(s.changes, LockChange{Repo: reqKey, Ref: ref.String(), Old: oldStr, New: commit.String()})
		s.lock.dirty = true
	}
	s.lock.repos[k] = commit
	s.lock.used[k] = true
	s.updated[k] = true
	return commit, nil
}

func (s *identitySource) updating(reqKey, vcsRepo string) bool {
	return s.opts.UpdateAll || slices.Contains(s.opts.Update, reqKey) || slices.Contains(s.opts.Update, vcsRepo)
}

type lockFile struct {
	path     string
	repos    map[sourceKey]zgit.Commit
	initial  map[string]lockEntry
	used     map[sourceKey]bool
	preserve map[sourceKey]bool
	sources  map[sourceKey]zgit.Commit
	dirty    bool
}

type sourceKey struct {
	repo string
	ref  zgit.Ref
}

type lockEntry struct {
	ref    zgit.Ref
	commit zgit.Commit
}

type lockDoc struct {
	Repos []struct {
		Repo   string `hcl:"repo,label"`
		Ref    string `hcl:"ref"`
		Commit string `hcl:"commit"`
	} `hcl:"repo,block"`
	Sources []struct {
		Repo   string `hcl:"repo,label"`
		Ref    string `hcl:"ref"`
		Commit string `hcl:"commit"`
	} `hcl:"source,block"`
}

func readLock(path string) (*lockFile, error) {
	l := &lockFile{
		path:     path,
		repos:    map[sourceKey]zgit.Commit{},
		initial:  map[string]lockEntry{},
		used:     map[sourceKey]bool{},
		preserve: map[sourceKey]bool{},
		sources:  map[sourceKey]zgit.Commit{},
	}
	if path == "" {
		return l, nil
	}
	b, err := zfs.Read(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return l, nil
		}
		return nil, err
	}
	file, diags := hclparse.NewParser().ParseHCL(b, path)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s: %s", LockFileName, diags.Error())
	}
	var doc lockDoc
	if diags := gohcl.DecodeBody(file.Body, nil, &doc); diags.HasErrors() {
		return nil, fmt.Errorf("%s: %s", LockFileName, diags.Error())
	}
	for _, r := range doc.Repos {
		if err := validateLockRepo(r.Repo, true); err != nil {
			return nil, fmt.Errorf("%s: repo %q: %w; remove the entry and run zordon pkg update", path, r.Repo, err)
		}
		ref, err := zgit.ParseOptionalRef(r.Ref)
		if err != nil {
			return nil, fmt.Errorf("%s: repo %q: %w; remove the entry and run zordon pkg update", path, r.Repo, err)
		}
		commit, err := zgit.ParseCommit(r.Commit)
		if err != nil {
			return nil, fmt.Errorf("%s: repo %q: commit %q is not a commit hash; remove the entry and run zordon pkg update", path, r.Repo, r.Commit)
		}
		l.repos[sourceKey{repo: r.Repo, ref: ref}] = commit
		l.initial[r.Repo] = lockEntry{ref: ref, commit: commit}
	}
	for _, s := range doc.Sources {
		if err := validateLockRepo(s.Repo, false); err != nil {
			return nil, fmt.Errorf("%s: source %q: %w; remove the entry and run zordon start --pull=srv", path, s.Repo, err)
		}
		ref, err := zgit.ParseOptionalRef(s.Ref)
		if err != nil {
			return nil, fmt.Errorf("%s: source %q: %w; remove the entry and run zordon start --pull=srv", path, s.Repo, err)
		}
		commit, err := zgit.ParseCommit(s.Commit)
		if err != nil {
			return nil, fmt.Errorf("%s: source %q: commit %q is not a commit hash; remove the entry and run zordon start --pull=srv", path, s.Repo, s.Commit)
		}
		l.sources[sourceKey{repo: s.Repo, ref: ref}] = commit
	}
	return l, nil
}

func lockPins(opts LoadOptions) (func(), error) {
	if opts.LockPath == "" || opts.Keychain == (zlock.GlobalKeychain{}) {
		return func() {}, nil
	}
	return opts.Keychain.LockPins(context.Background(), opts.LockPath)
}

func (l *lockFile) write(pruneRepos bool) error {
	f := hclwrite.NewEmptyFile()
	body := f.Body()
	body.AppendUnstructuredTokens(hclwrite.Tokens{
		{
			Type:  hclsyntax.TokenComment,
			Bytes: []byte("# Generated by zordon. Commit it; `zordon pkg update` moves the pins.\n"),
		},
	})
	repos := make([]sourceKey, 0, len(l.repos))
	for k := range l.repos {
		if !pruneRepos || l.used[k] || l.preserve[k] {
			repos = append(repos, k)
		}
	}
	slices.SortFunc(repos, func(a, b sourceKey) int {
		return cmp.Or(strings.Compare(a.repo, b.repo), strings.Compare(a.ref.String(), b.ref.String()))
	})
	for _, k := range repos {
		body.AppendNewline()
		blk := body.AppendNewBlock("repo", []string{k.repo})
		blk.Body().SetAttributeValue("ref", cty.StringVal(k.ref.String()))
		blk.Body().SetAttributeValue("commit", cty.StringVal(l.repos[k].String()))
	}
	keys := slices.SortedFunc(maps.Keys(l.sources), func(a, b sourceKey) int {
		return cmp.Or(strings.Compare(a.repo, b.repo), strings.Compare(a.ref.String(), b.ref.String()))
	})
	for _, k := range keys {
		body.AppendNewline()
		blk := body.AppendNewBlock("source", []string{k.repo})
		blk.Body().SetAttributeValue("ref", cty.StringVal(k.ref.String()))
		blk.Body().SetAttributeValue("commit", cty.StringVal(l.sources[k].String()))
	}
	return zfs.AtomicWrite(l.path, hclwrite.Format(f.Bytes()))
}

type modDoc struct {
	Module   string          `hcl:"module"`
	Requires []*requireBlock `hcl:"require,block"`
}

type modFile struct {
	path   string
	module string
	reqs   map[string]*parsedRequire
}

func readMod(dir string) (*modFile, error) {
	path := filepath.Join(dir, ModFileName)
	b, err := zfs.Read(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return nil, nil
		}
		return nil, err
	}
	file, diags := hclparse.NewParser().ParseHCL(b, path)
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s: %s", path, diags.Error())
	}
	var doc modDoc
	if diags := gohcl.DecodeBody(file.Body, nil, &doc); diags.HasErrors() {
		return nil, fmt.Errorf("%s", diags.Error())
	}
	id, err := zgit.ParseIdentity(doc.Module)
	if err != nil {
		return nil, fmt.Errorf("%s: module %q: %w", path, doc.Module, err)
	}
	if !id.Ref().IsEmpty() {
		return nil, fmt.Errorf("%s: module %q: must not include a version", path, doc.Module)
	}
	reqs, err := requireMap(doc.Requires)
	if err != nil {
		return nil, err
	}
	return &modFile{path: path, module: id.Path(), reqs: reqs}, nil
}

type workDoc struct {
	Search []struct {
		Dir      string    `hcl:"dir,label"`
		DefRange hcl.Range `hcl:",def_range"`
	} `hcl:"search,block"`
}

func validateLockRepo(raw string, allowSubpath bool) error {
	if raw == "" {
		return fmt.Errorf("repository identity cannot be empty")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 || strings.ContainsAny(raw, "?#\\") {
		return fmt.Errorf("repository identity %q contains invalid characters", raw)
	}
	id, err := zgit.ParseIdentity(raw)
	if err != nil {
		return err
	}
	if id.Sub() != "" && !allowSubpath {
		return fmt.Errorf("must name the repository alone, such as %q", id.Repo().String())
	}
	if !id.Ref().IsEmpty() || id.Path() != raw {
		return fmt.Errorf("must be a normalized repository identity, such as %q", id.Path())
	}
	return nil
}
