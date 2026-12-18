package alphasfile

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

// filePart is an Alphasfile.<name> joined to the Alphasfile next to it.
type filePart struct {
	path string
	src  []byte
}

// loadParts joins every Alphasfile.<name> in f's directory to f: the unit
// is their union. A part obeys the rules of the Alphasfile it joins, so
// next to a package's file it opens the same package, and next to an
// entrypoint it holds no package block. Without an Alphasfile a part is
// never read.
func (t *Tree) loadParts(f *treeFile) error {
	entries, err := zfs.ReadDir(f.dir)
	if err != nil {
		return fmt.Errorf("list %s: %w", f.dir, err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), invocation.AlphasfileName+".") && !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(f.dir, name)
		bound := f.confine
		boundLabel := "the checkout of " + f.repoAt
		if bound == "" && f.modRoot != "" {
			bound = f.modRoot
			boundLabel = "the module root " + f.modRoot
		}
		if bound != "" && !confined(bound, path) {
			return fmt.Errorf("%s leaves %s", path, boundLabel)
		}
		info, statErr := zfs.Stat(path)
		if statErr != nil {
			return fmt.Errorf("alphasfile part %s: %w", path, statErr)
		}
		if info.IsDir() {
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("alphasfile part %s is not a regular file (mode %s); remove or rename it", path, info.Mode())
		}
		b, err := zfs.Read(path)
		if err != nil {
			return fmt.Errorf("alphasfile read: %w", err)
		}
		part, err := decodeFile(path, b)
		if err != nil {
			return err
		}
		if err := checkPart(f, part, path); err != nil {
			return err
		}
		if err := mergeRoot(f.root, part); err != nil {
			return err
		}
		f.parts = append(f.parts, filePart{path: path, src: b})
	}
	if len(f.parts) == 0 {
		return nil
	}
	if err := annotateModules(f.root); err != nil {
		return err
	}
	f.adoptBlocks()
	return nil
}

func checkPart(f *treeFile, part *rootBlock, path string) error {
	var mainPkg *packageBlock
	if len(f.root.Packages) > 0 {
		mainPkg = f.root.Packages[0]
	}
	var mainWS *namedWorkspaceBlock
	if len(f.root.NamedWorkspaces) > 0 {
		mainWS = f.root.NamedWorkspaces[0]
	}
	inModule := mainPkg != nil || mainWS != nil
	if !inModule {
		if len(part.Packages) > 0 {
			return fmt.Errorf("%s: package %q in %s, a part of the entrypoint %s; a package lives in a directory of its own", part.Packages[0].DefRange, part.Packages[0].Name, path, f.path)
		}
		if len(part.NamedWorkspaces) > 0 {
			return fmt.Errorf("%s: workspace %q in %s, a part of the entrypoint %s; a named workspace lives in a module directory of its own", part.NamedWorkspaces[0].DefRange, part.NamedWorkspaces[0].Name, path, f.path)
		}
		return nil
	}
	if len(part.Packages) == 0 && len(part.NamedWorkspaces) == 0 {
		if mainPkg != nil {
			return fmt.Errorf("%s: a part of package %q (%s) must open it with package %q {} like its %s does", path, mainPkg.Name, f.path, mainPkg.Name, invocation.AlphasfileName)
		}
		return fmt.Errorf("%s: a part of workspace %q (%s) must open it with workspace %q {} like its %s does", path, mainWS.Name, f.path, mainWS.Name, invocation.AlphasfileName)
	}
	if err := checkModuleFile(part); err != nil {
		return err
	}
	if len(part.Packages) > 0 && mainPkg != nil {
		if got := part.Packages[0].Name; got != mainPkg.Name {
			return fmt.Errorf("%s: package %q, but %s next to it declares package %q; every part of a directory opens the same package", part.Packages[0].DefRange, got, f.path, mainPkg.Name)
		}
	}
	if len(part.NamedWorkspaces) > 0 && mainWS != nil {
		if got := part.NamedWorkspaces[0].Name; got != mainWS.Name {
			return fmt.Errorf("%s: workspace %q, but %s next to it declares workspace %q; every part of a directory opens the same workspace", part.NamedWorkspaces[0].DefRange, got, f.path, mainWS.Name)
		}
	}
	return nil
}

// mergeRoot adds part to dst. Lists add up; a name declared twice is an
// error naming both places; env, dotenv and sysenv of every part are
// evaluated and joined with the level's own.
func mergeRoot(dst, part *rootBlock) error {
	dst.Services = append(dst.Services, part.Services...)
	dst.Modules = append(dst.Modules, part.Modules...)
	dst.Imports = append(dst.Imports, part.Imports...)
	dst.Requires = append(dst.Requires, part.Requires...)
	if err := mergeToolchain(&dst.Toolchain, part.Toolchain); err != nil {
		return err
	}
	switch {
	case part.Workspace == nil:
	case dst.Workspace != nil:
		return fmt.Errorf("%s: workspace is already declared at %s; a unit declares it once", part.Workspace.DefRange, dst.Workspace.DefRange)
	default:
		dst.Workspace = part.Workspace
	}
	if part.EnvRange != (hcl.Range{}) || part.DotenvRange != (hcl.Range{}) || part.SysEnvRange != (hcl.Range{}) {
		dst.parts = append(dst.parts, part)
	}
	if len(part.Packages) == 1 {
		if len(dst.Packages) == 1 {
			if err := mergePackage(dst.Packages[0], part.Packages[0]); err != nil {
				return err
			}
		} else {
			dst.Packages = part.Packages
		}
	}
	if len(part.NamedWorkspaces) == 1 {
		if len(dst.NamedWorkspaces) == 1 {
			if err := mergeNamedWorkspace(dst.NamedWorkspaces[0], part.NamedWorkspaces[0]); err != nil {
				return err
			}
		} else {
			dst.NamedWorkspaces = part.NamedWorkspaces
		}
	}
	return nil
}

func mergeNamedWorkspace(dst, part *namedWorkspaceBlock) error {
	for name, desc := range part.features {
		if _, dup := dst.features[name]; dup {
			return fmt.Errorf("%s: feature %q of workspace %q is already declared in another part (%s)", part.DefRange, name, dst.Name, dst.DefRange.Filename)
		}
		if dst.features == nil {
			dst.features = map[string]string{}
		}
		dst.features[name] = desc
	}
	for name, decl := range part.inputs {
		if _, dup := dst.inputs[name]; dup {
			return fmt.Errorf("%s: input %q of workspace %q is already declared in another part (%s)", part.DefRange, name, dst.Name, dst.DefRange.Filename)
		}
		if dst.inputs == nil {
			dst.inputs = map[string]*inputDecl{}
		}
		dst.inputs[name] = decl
	}
	if dst.FeaturesRange == (hcl.Range{}) {
		dst.FeaturesRange = part.FeaturesRange
	}
	if dst.InputsRange == (hcl.Range{}) {
		dst.InputsRange = part.InputsRange
	}
	dst.Files = append(dst.Files, part.Files...)
	dst.Imports = append(dst.Imports, part.Imports...)
	return nil
}

func mergePackage(dst, part *packageBlock) error {
	for name, desc := range part.features {
		if _, dup := dst.features[name]; dup {
			return fmt.Errorf("%s: feature %q of package %q is already declared in another part (%s)", part.DefRange, name, dst.Name, dst.DefRange.Filename)
		}
		dst.features[name] = desc
	}
	for name, decl := range part.inputs {
		if _, dup := dst.inputs[name]; dup {
			return fmt.Errorf("%s: input %q of package %q is already declared in another part (%s)", part.DefRange, name, dst.Name, dst.DefRange.Filename)
		}
		dst.inputs[name] = decl
	}
	for name, decl := range part.outputs {
		if _, dup := dst.outputs[name]; dup {
			return fmt.Errorf("%s: output %q of package %q is already declared in another part (%s)", part.DefRange, name, dst.Name, dst.DefRange.Filename)
		}
		dst.outputs[name] = decl
	}
	if dst.InputsRange == (hcl.Range{}) {
		dst.InputsRange = part.InputsRange
	}
	dst.Imports = append(dst.Imports, part.Imports...)
	dst.Requires = append(dst.Requires, part.Requires...)
	dst.Modules = append(dst.Modules, part.Modules...)
	return mergeToolchain(&dst.Toolchain, part.Toolchain)
}

// mergeToolchain adds the languages part pins to dst; a language pinned by
// two parts is an error.
func mergeToolchain(dst **toolchainBlock, part *toolchainBlock) error {
	if part == nil {
		return nil
	}
	if *dst == nil {
		*dst = part
		return nil
	}
	d := *dst
	dup := func(lang string) error {
		return fmt.Errorf("%s: toolchain %s is already pinned at %s", part.DefRange, lang, d.DefRange)
	}
	for _, l := range []struct {
		name     string
		dst, src **langToolchainBlock
	}{{"go", &d.Go, &part.Go}, {"rust", &d.Rust, &part.Rust}, {"ruby", &d.Ruby, &part.Ruby}, {"nodejs", &d.Nodejs, &part.Nodejs}, {"java", &d.Java, &part.Java}} {
		if *l.src == nil {
			continue
		}
		if *l.dst != nil {
			return dup(l.name)
		}
		*l.dst = *l.src
	}
	if part.Pkg != nil {
		if d.Pkg != nil {
			return dup("pkg")
		}
		d.Pkg = part.Pkg
	}
	return nil
}

// srcOf is the source of the file a range points into: the Alphasfile or
// one of its parts.
func (f *treeFile) srcOf(filename string) []byte {
	for _, p := range f.parts {
		if p.path == filename {
			return p.src
		}
	}
	return f.src
}

// levelParts is the level's root block and every part that sets env,
// dotenv or sysenv, in file order.
func (rb *rootBlock) levelParts() []*rootBlock {
	return append([]*rootBlock{rb}, rb.parts...)
}
