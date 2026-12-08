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

	"github.com/piotrkowalczuk/zordon/internal/source"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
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
	Resolve(repo, ref string) (commit string, err error)
	// Materialize checks repo out at commit into dest, reusing a finished
	// checkout of the same commit.
	Materialize(repo, commit, dest string) error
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
}

// LockChange is one lock entry that loading added or moved.
type LockChange struct {
	Repo string
	Ref  string
	Old  string
	New  string
}

// resolved is where an import points: a file or a package directory on
// disk, the identity the config hash records for it, the checkout root a
// remote file's relative paths must stay inside, and where it came from.
type resolved struct {
	path     string
	identity string
	confine  string
	repoAt   string
	origin   string
}

// importSource resolves an import block to a file or a package directory.
// visit sees every loaded file, the entrypoint first, before any of its
// imports is resolved.
type importSource interface {
	visit(f *treeFile) error
	resolve(importer *treeFile, imp *importBlock) (resolved, error)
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
	// fresh maps (vcsRepo, ref) to the commit resolved during this load, so
	// an update fetches each once and every import of it reads the same commit.
	fresh map[sourceKey]string
}

type refUse struct {
	ref string
	at  hcl.Range
}

// reqScope is where a file takes the versions of its remote imports from:
// the zordon.mod of its module, or its own require blocks when no
// zordon.mod is above it.
type reqScope struct {
	// where names the place in messages, and hint where a missing require
	// goes.
	where string
	hint  string
	reqs  map[string]*requireBlock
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
		fresh:       map[sourceKey]string{},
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
				if repo, sub, _, err := source.SplitIdentity(imp.Path); err == nil {
					if key, _ := matchRequire(sc.reqs, repo, sub); key != "" {
						s.entryDirect[key] = true
					}
				}
			}
		}
	}
	return nil
}

func (s *identitySource) resolve(importer *treeFile, imp *importBlock) (resolved, error) {
	if imp.Git != nil {
		return resolved{}, fmt.Errorf("%s: %s %q: remote imports (git {}) are not supported yet; name the repository in the path instead, such as github.com/owner/repo/dir, and pin it with require", imp.DefRange, imp.keyword, imp.Path)
	}
	if isLocalPath(imp.Path) {
		return s.resolveLocal(importer, imp)
	}
	return s.resolveRemote(importer, imp, imp.Path)
}

func (s *identitySource) resolveRemote(importer *treeFile, imp *importBlock, rawPath string) (resolved, error) {
	repo, sub, ref, err := source.SplitIdentity(rawPath)
	if err != nil {
		return resolved{}, fmt.Errorf("%s: %s %q is neither a local path (those start with ./, ../, / or ~/) nor a remote identity such as github.com/owner/repo/dir: %w", imp.DefRange, imp.keyword, imp.Path, err)
	}
	sc := s.scopes[importer]
	if ref != "" {
		return resolved{}, fmt.Errorf("%s: %s %q: a version is not part of an import path; drop @%s and add require %q { ref = %q } %s", imp.DefRange, imp.keyword, imp.Path, ref, repo, ref, sc.hint)
	}
	reqKey, req := matchRequire(sc.reqs, repo, sub)
	entryKey, entryReq := matchRequire(s.entry.reqs, repo, sub)
	hasSubpathReq := (reqKey != "" && reqKey != repo) || (entryKey != "" && entryKey != repo)
	if res, ok := sameCheckout(importer, repo, sub); ok {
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
		return resolved{}, fmt.Errorf("%s: %s %q: no version of %s is required here; add require %q { ref = \"<branch, tag or commit>\" } %s, or run zordon pkg get %s@<ref>", imp.DefRange, imp.keyword, imp.Path, repo, repo, sc.hint, repo)
	}
	id := strings.TrimSuffix(repo+"/"+sub, "/")
	if res, ok, err := s.search(imp, id); err != nil || ok {
		// A pin the search stands in for survives a rewrite of the lock.
		if ok {
			for k := range s.lock.repos {
				if k.repo == reqKey || k.repo == repo {
					s.lock.used[k] = true
				}
			}
		}
		return res, err
	}
	ref, at := req.Ref, req.DefRange
	if sc != s.entry {
		if entryReq != nil {
			if len(entryKey) > len(reqKey) || !s.entryDirect[entryKey] {
				reqKey, ref = entryKey, entryReq.Ref
			}
		} else {
			if prev, seen := s.refs[reqKey]; seen && prev.ref != ref {
				return resolved{}, fmt.Errorf("%s: require %q asks for ref %q, but %s asks for %q; one stack uses one version of a repository, so pin it in %s", req.DefRange, reqKey, ref, prev.at, prev.ref, s.entry.where)
			}
			s.refs[reqKey] = refUse{ref: ref, at: at}
		}
	}
	commit, err := s.commitFor(reqKey, repo, ref, imp)
	if err != nil {
		return resolved{}, err
	}
	if s.opts.Home == "" {
		return resolved{}, fmt.Errorf("%s: %s %q: remote imports need a zordon home for their checkouts", imp.DefRange, imp.keyword, imp.Path)
	}
	dest := filepath.Join(s.opts.Home, "mod", filepath.FromSlash(repo)+"@"+commit)
	if s.opts.Fetcher == nil {
		if !zfs.Exists(dest) {
			return resolved{}, fmt.Errorf("%s: %s %q: %s@%s is not checked out and fetching is off", imp.DefRange, imp.keyword, imp.Path, repo, shortCommit(commit))
		}
	} else if err := s.opts.Fetcher.Materialize(repo, commit, dest); err != nil {
		return resolved{}, fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
	}
	repoAt := repo + "@" + commit
	return confinedResult(imp, resolved{
		path:     filepath.Join(dest, filepath.FromSlash(sub)),
		identity: repoAt + "//" + sub,
		confine:  dest,
		repoAt:   repoAt,
		origin:   repo + "@" + shortCommit(commit),
	})
}

func confinedResult(imp *importBlock, res resolved) (resolved, error) {
	if !confined(res.confine, res.path) {
		return resolved{}, fmt.Errorf("%s: %s %q: leaves the checkout of %s", imp.DefRange, imp.keyword, imp.Path, res.repoAt)
	}
	return res, nil
}

// resolveLocal resolves a path relative to the importing file. Inside a
// remote checkout it must stay inside that checkout, so a fetched file can
// never read the machine it runs on.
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
	if own, _, ok := strings.Cut(importer.repoAt, "@"); ok && sub != "." {
		sc := s.scopes[importer]
		reqKey, _ := matchRequire(sc.reqs, own, sub)
		entryKey, _ := matchRequire(s.entry.reqs, own, sub)
		if (reqKey != "" && reqKey != own) || (entryKey != "" && entryKey != own) {
			return s.resolveRemote(importer, imp, own+"/"+sub)
		}
	}
	return resolved{
		path:     p,
		identity: importer.repoAt + "//" + sub,
		confine:  importer.confine,
		repoAt:   importer.repoAt,
		origin:   importer.origin,
	}, nil
}

// confined reports whether p lies inside root, both as spelled and where its
// symlinks really lead, so a link committed to a fetched repository cannot
// reach the machine.
func confined(root, p string) bool {
	if root == "" {
		return false
	}
	_, err := zfs.NewPathBuilder(root, zfs.Confine()).Check(p)
	return err == nil
}

// search finds id in the zordon.work search directories: a directory whose
// zordon.mod module is a prefix of id, or a root laid out as
// <host>/<owner>/<repo>. Two directories providing id is an error.
func (s *identitySource) search(imp *importBlock, id string) (resolved, bool, error) {
	type hit struct{ dir, path, how string }
	var hits []hit
	for _, dir := range s.opts.Search {
		if subPath, subMod, err := s.subModOf(dir, id); err != nil {
			return resolved{}, false, err
		} else if subMod != "" {
			hits = append(hits, hit{dir: dir, path: subPath, how: fmt.Sprintf("zordon.mod: module %q", subMod)})
			continue
		}
		mod, err := s.modOf(dir)
		if err != nil {
			return resolved{}, false, err
		}
		if mod != "" && (id == mod || strings.HasPrefix(id, mod+"/")) {
			rest := strings.TrimPrefix(strings.TrimPrefix(id, mod), "/")
			hits = append(hits, hit{dir: dir, path: filepath.Join(dir, filepath.FromSlash(rest)), how: fmt.Sprintf("zordon.mod: module %q", mod)})
			continue
		}
		if p := filepath.Join(dir, filepath.FromSlash(id)); zfs.Exists(p) {
			hits = append(hits, hit{dir: dir, path: p, how: "path " + p})
		}
	}
	switch len(hits) {
	case 0:
		return resolved{}, false, nil
	case 1:
		return resolved{path: hits[0].path, identity: hits[0].path, origin: "search " + hits[0].dir}, true, nil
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

func (s *identitySource) subModOf(dir, id string) (string, string, error) {
	_, sub, _, err := source.SplitIdentity(id)
	if err != nil || sub == "" {
		return "", "", nil
	}
	for cur := sub; cur != ""; {
		subDir := filepath.Join(dir, filepath.FromSlash(cur))
		mod, err := s.modOf(subDir)
		if err != nil {
			return "", "", err
		}
		if mod != "" && (id == mod || strings.HasPrefix(id, mod+"/")) {
			rest := strings.TrimPrefix(strings.TrimPrefix(id, mod), "/")
			return filepath.Join(subDir, filepath.FromSlash(rest)), mod, nil
		}
		if i := strings.LastIndexByte(cur, '/'); i >= 0 {
			cur = cur[:i]
		} else {
			cur = ""
		}
	}
	return "", "", nil
}

// modIn reads dir/zordon.mod once; nil when the directory has none.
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

// modAbove finds the nearest zordon.mod at or above dir. Inside a remote
// checkout the search stops at the checkout's root.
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

// sameCheckout resolves an identity that names the repository the importer
// was itself fetched from: the same checkout, not a second version.
func sameCheckout(importer *treeFile, repo, sub string) (resolved, bool) {
	own, _, ok := strings.Cut(importer.repoAt, "@")
	if !ok || own != repo {
		return resolved{}, false
	}
	return resolved{
		path:     filepath.Join(importer.confine, filepath.FromSlash(sub)),
		identity: importer.repoAt + "//" + sub,
		confine:  importer.confine,
		repoAt:   importer.repoAt,
		origin:   importer.origin,
	}, true
}

// matchRequire finds the longest prefix match for repo[/sub] in reqs.
func matchRequire(reqs map[string]*requireBlock, repo, sub string) (string, *requireBlock) {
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

func requireMap(blocks []*requireBlock) (map[string]*requireBlock, error) {
	out := map[string]*requireBlock{}
	for _, rb := range blocks {
		repo, sub, ref, err := source.SplitIdentity(rb.Repo)
		key := repo
		if sub != "" {
			key = repo + "/" + sub
		}
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s: require %q: %w", rb.DefRange, rb.Repo, err)
		case ref != "" || key != rb.Repo:
			return nil, fmt.Errorf("%s: require %q: name the repository alone, such as %q, and put the version in ref", rb.DefRange, rb.Repo, key)
		case strings.TrimSpace(rb.Ref) == "":
			return nil, fmt.Errorf("%s: require %q: ref names a branch, tag or commit and cannot be empty", rb.DefRange, rb.Repo)
		}
		if err := source.CheckRef(rb.Ref); err != nil {
			return nil, fmt.Errorf("%s: require %q: %w", rb.DefRange, rb.Repo, err)
		}
		if prev, dup := out[key]; dup {
			return nil, fmt.Errorf("%s: require %q repeats the require at %s", rb.DefRange, rb.Repo, prev.DefRange)
		}
		out[key] = rb
	}
	return out, nil
}

func (s *identitySource) commitFor(reqKey, vcsRepo, ref string, imp *importBlock) (string, error) {
	k := sourceKey{repo: reqKey, ref: ref}
	fk := sourceKey{repo: vcsRepo, ref: ref}
	commit, locked := s.lock.repos[k]
	if locked && (!s.updating(reqKey, vcsRepo) || s.fresh[fk] != "") {
		s.lock.used[k] = true
		return commit, nil
	}
	if c := s.fresh[fk]; c != "" {
		commit = c
	} else {
		if s.opts.Fetcher == nil {
			return "", fmt.Errorf("%s: %s %q: %s@%s is not in %s and fetching is off", imp.DefRange, imp.keyword, imp.Path, reqKey, ref, LockFileName)
		}
		var err error
		commit, err = s.opts.Fetcher.Resolve(vcsRepo, ref)
		if err != nil {
			return "", fmt.Errorf("%s: %s %q: %w", imp.DefRange, imp.keyword, imp.Path, err)
		}
		s.fresh[fk] = commit
	}
	old := s.lock.repos[k]
	if old == "" {
		if init, ok := s.lock.initial[reqKey]; ok && !s.lock.used[sourceKey{repo: reqKey, ref: init.ref}] {
			old = init.commit
		}
	}
	if !locked || s.lock.repos[k] != commit {
		s.changes = append(s.changes, LockChange{Repo: reqKey, Ref: ref, Old: old, New: commit})
		s.lock.dirty = true
	}
	s.lock.repos[k] = commit
	s.lock.used[k] = true
	return commit, nil
}

func (s *identitySource) updating(reqKey, vcsRepo string) bool {
	return s.opts.UpdateAll || slices.Contains(s.opts.Update, reqKey) || slices.Contains(s.opts.Update, vcsRepo)
}

type lockFile struct {
	path    string
	repos   map[sourceKey]string
	initial map[string]lockEntry
	used    map[sourceKey]bool
	sources map[sourceKey]string
	dirty   bool
}

// sourceKey names a git source in the lock: the repository a service builds
// from and the ref it follows, HEAD when it names no branch.
type sourceKey struct {
	repo string
	ref  string
}

type lockEntry struct {
	ref    string
	commit string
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
		path:    path,
		repos:   map[sourceKey]string{},
		initial: map[string]lockEntry{},
		used:    map[sourceKey]bool{},
		sources: map[sourceKey]string{},
	}
	if path == "" || !zfs.Exists(path) {
		return l, nil
	}
	b, err := zfs.Read(path)
	if err != nil {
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
		if r.Ref != "" {
			if err := source.CheckRef(r.Ref); err != nil {
				return nil, fmt.Errorf("%s: repo %q: %w; remove the entry and run zordon pkg update", path, r.Repo, err)
			}
		}
		if !source.IsCommit(r.Commit) {
			return nil, fmt.Errorf("%s: repo %q: commit %q is not a commit hash; remove the entry and run zordon pkg update", path, r.Repo, r.Commit)
		}
		l.repos[sourceKey{repo: r.Repo, ref: r.Ref}] = r.Commit
		l.initial[r.Repo] = lockEntry{ref: r.Ref, commit: r.Commit}
	}
	for _, s := range doc.Sources {
		if err := validateLockRepo(s.Repo, false); err != nil {
			return nil, fmt.Errorf("%s: source %q: %w; remove the entry and run zordon start --pull=srv", path, s.Repo, err)
		}
		if s.Ref != "" {
			if err := source.CheckRef(s.Ref); err != nil {
				return nil, fmt.Errorf("%s: source %q: %w; remove the entry and run zordon start --pull=srv", path, s.Repo, err)
			}
		}
		if !source.IsCommit(s.Commit) {
			return nil, fmt.Errorf("%s: source %q: commit %q is not a commit hash; remove the entry and run zordon start --pull=srv", path, s.Repo, s.Commit)
		}
		l.sources[sourceKey{repo: s.Repo, ref: s.Ref}] = s.Commit
	}
	return l, nil
}

// lockPins serializes reading and rewriting the lock across zordon processes,
// see zlock.GlobalKeychain.LockPins. Without a lock or a keychain there is
// nothing to serialize.
func lockPins(opts LoadOptions) (func(), error) {
	if opts.LockPath == "" || opts.Keychain == (zlock.GlobalKeychain{}) {
		return func() {}, nil
	}
	return opts.Keychain.LockPins(context.Background(), opts.LockPath)
}

// write rewrites the lock, sorted: the repositories this load used when
// pruneRepos is set, every repository it holds otherwise, and every source.
// A load of the tree knows which repositories the stack imports but nothing
// of the services' sources; pinning the sources knows the reverse.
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
		if !pruneRepos || l.used[k] {
			repos = append(repos, k)
		}
	}
	slices.SortFunc(repos, func(a, b sourceKey) int {
		return cmp.Or(strings.Compare(a.repo, b.repo), strings.Compare(a.ref, b.ref))
	})
	for _, k := range repos {
		body.AppendNewline()
		blk := body.AppendNewBlock("repo", []string{k.repo})
		blk.Body().SetAttributeValue("ref", cty.StringVal(k.ref))
		blk.Body().SetAttributeValue("commit", cty.StringVal(l.repos[k]))
	}
	keys := slices.SortedFunc(maps.Keys(l.sources), func(a, b sourceKey) int {
		return cmp.Or(strings.Compare(a.repo, b.repo), strings.Compare(a.ref, b.ref))
	})
	for _, k := range keys {
		body.AppendNewline()
		blk := body.AppendNewBlock("source", []string{k.repo})
		blk.Body().SetAttributeValue("ref", cty.StringVal(k.ref))
		blk.Body().SetAttributeValue("commit", cty.StringVal(l.sources[k]))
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
	reqs   map[string]*requireBlock
}

// readMod reads dir/zordon.mod; nil when the directory has none.
func readMod(dir string) (*modFile, error) {
	path := filepath.Join(dir, ModFileName)
	if !zfs.Exists(path) {
		return nil, nil
	}
	b, err := zfs.Read(path)
	if err != nil {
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
	if _, _, _, err := source.SplitIdentity(doc.Module); err != nil {
		return nil, fmt.Errorf("%s: module %q: %w", path, doc.Module, err)
	}
	reqs, err := requireMap(doc.Requires)
	if err != nil {
		return nil, err
	}
	return &modFile{path: path, module: strings.TrimSuffix(doc.Module, "/"), reqs: reqs}, nil
}

type workDoc struct {
	Search []struct {
		Dir      string    `hcl:"dir,label"`
		DefRange hcl.Range `hcl:",def_range"`
	} `hcl:"search,block"`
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

func validateLockRepo(raw string, allowSubpath bool) error {
	if raw == "" {
		return fmt.Errorf("repository identity cannot be empty")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 || strings.ContainsAny(raw, "?#\\") {
		return fmt.Errorf("repository identity %q contains invalid characters", raw)
	}
	repo, sub, ref, err := source.SplitIdentity(raw)
	if err != nil {
		return err
	}
	key := repo
	if sub != "" {
		if !allowSubpath {
			return fmt.Errorf("must name the repository alone, such as %q", repo)
		}
		key = repo + "/" + sub
	}
	if ref != "" || key != raw {
		return fmt.Errorf("must be a normalized repository identity, such as %q", key)
	}
	return nil
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}
