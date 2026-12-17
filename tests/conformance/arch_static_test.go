package conformance_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestArch_GoldenPathNoRawOSFS(t *testing.T) {
	forbidden := map[string]bool{
		"Stat":       true,
		"Lstat":      true,
		"Open":       true,
		"OpenFile":   true,
		"ReadFile":   true,
		"WriteFile":  true,
		"Remove":     true,
		"RemoveAll":  true,
		"Mkdir":      true,
		"MkdirAll":   true,
		"ReadDir":    true,
		"Symlink":    true,
		"Readlink":   true,
		"Chmod":      true,
		"Rename":     true,
		"Create":     true,
		"CreateTemp": true,
	}

	// Test harness files under internal/zordontest that still use raw os.*
	// directly rather than production Golden Path helpers.
	allowFiles := map[string]bool{
		"internal/zordontest/fs.go":        true,
		"internal/zordontest/leftovers.go": true,
		"internal/zordontest/logs.go":      true,
		"internal/zordontest/project.go":   true,
		"internal/zordontest/start.go":     true,
	}
	seenAllow := make(map[string]bool, len(allowFiles))

	for _, pf := range loadArchFiles(t) {
		if isInPackage(pf.pkgDir, "internal/zfs") {
			continue
		}
		aliases, dotImported := importAliases(pf.file, "os")
		if dotImported {
			t.Errorf("%s: dot-import of \"os\" is forbidden outside internal/zfs", pf.relPath)
			continue
		}
		if len(aliases) == 0 {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !aliases[ident.Name] || !forbidden[sel.Sel.Name] {
				return true
			}
			if allowFiles[pf.relPath] {
				seenAllow[pf.relPath] = true
				return true
			}
			pos := pf.fset.Position(sel.Pos())
			t.Errorf("%s:%d: raw %s.%s call outside internal/zfs; use internal/zfs Golden Path",
				pf.relPath, pos.Line, ident.Name, sel.Sel.Name)
			return true
		})
	}

	for path := range allowFiles {
		if !seenAllow[path] {
			t.Errorf("stale allowlist entry %q in TestArch_GoldenPathNoRawOSFS: remove it to tighten the guardrail", path)
		}
	}
}

func TestArch_Tier1LeafDAG(t *testing.T) {
	leafPkgs := []string{
		"internal/invocation",
		"internal/zlock",
		"internal/zgit",
		"internal/ztest",
	}
	seenPkg := make(map[string]bool, len(leafPkgs)+1)

	for _, pf := range loadArchFiles(t) {
		if isInPackage(pf.pkgDir, "internal/zfs") {
			seenPkg["internal/zfs"] = true
			for _, imp := range pf.file.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Errorf("%s: invalid import literal %s: %v", pf.relPath, imp.Path.Value, err)
					continue
				}
				if !isStdlibImport(impPath) {
					pos := pf.fset.Position(imp.Pos())
					t.Errorf("%s:%d: internal/zfs must import stdlib only, found %q",
						pf.relPath, pos.Line, impPath)
				}
			}
			continue
		}
		for _, leaf := range leafPkgs {
			if !isInPackage(pf.pkgDir, leaf) {
				continue
			}
			seenPkg[leaf] = true
			for _, imp := range pf.file.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Errorf("%s: invalid import literal %s: %v", pf.relPath, imp.Path.Value, err)
					continue
				}
				if isModuleImport(impPath) && impPath != archZFSImportPath {
					pos := pf.fset.Position(imp.Pos())
					t.Errorf("%s:%d: Tier-1 leaf %s may import only %s from this module, found %q",
						pf.relPath, pos.Line, leaf, archZFSImportPath, impPath)
				}
			}
			break
		}
	}

	if !seenPkg["internal/zfs"] {
		t.Fatal("expected to scan at least one non-test file in internal/zfs")
	}
	for _, pkg := range leafPkgs {
		if !seenPkg[pkg] {
			t.Fatalf("expected to scan at least one non-test file in %s", pkg)
		}
	}
}

func TestArch_NoGenericZFSBoolHelpers(t *testing.T) {
	forbidden := map[string]bool{
		"IsDir":         true,
		"IsRegularFile": true,
		"IsSymlink":     true,
	}

	scanned := 0
	for _, pf := range loadArchFiles(t) {
		if !isInPackage(pf.pkgDir, "internal/zfs") {
			continue
		}
		scanned++
		for _, decl := range pf.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && forbidden[d.Name.Name] {
					pos := pf.fset.Position(d.Name.Pos())
					t.Errorf("%s:%d: internal/zfs must not export generic bool helper %s",
						pf.relPath, pos.Line, d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, name := range vs.Names {
						if forbidden[name.Name] {
							pos := pf.fset.Position(name.Pos())
							t.Errorf("%s:%d: internal/zfs must not export generic bool helper %s",
								pf.relPath, pos.Line, name.Name)
						}
					}
				}
			}
		}
	}

	if scanned == 0 {
		t.Fatal("expected to scan at least one non-test file in internal/zfs")
	}
}

func TestArch_MagicFilenameOwnership(t *testing.T) {
	rules := map[string]magicFilenameRule{
		"alpha.lock": {
			ownerPkg: "internal/zlock",
		},
		"alpha.log": {
			ownerPkg: "internal/invocation",
			allowFiles: map[string]bool{
				// Test harness helper building project-relative log path.
				"internal/zordontest/project.go": true,
			},
		},
		".workspace": {
			ownerPkg: "internal/invocation",
		},
		"Alphasfile": {
			ownerPkg: "internal/invocation",
			allowFiles: map[string]bool{
				// Test harness leftover check for project Alphasfile.
				"internal/zordontest/leftovers.go": true,
			},
		},
		"zordon.work": {
			ownerPkg: "internal/invocation",
			allowFiles: map[string]bool{
				// Reserved workspace file denial rules.
				"cmd/zordon/workspacefiles.go": true,
			},
		},
	}

	seenAllow := make(map[string]map[string]bool, len(rules))
	for name := range rules {
		seenAllow[name] = make(map[string]bool)
	}

	for _, pf := range loadArchFiles(t) {
		ast.Inspect(pf.file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			rule, tracked := rules[val]
			if !tracked {
				return true
			}
			if isInPackage(pf.pkgDir, rule.ownerPkg) {
				return true
			}
			if rule.allowFiles[pf.relPath] {
				seenAllow[val][pf.relPath] = true
				return true
			}
			pos := pf.fset.Position(lit.Pos())
			t.Errorf("%s:%d: magic filename literal %q belongs to %s; use its exported constant/helper",
				pf.relPath, pos.Line, val, rule.ownerPkg)
			return true
		})
	}

	for name, rule := range rules {
		for path := range rule.allowFiles {
			if !seenAllow[name][path] {
				t.Errorf("stale allowlist entry %q for %q in TestArch_MagicFilenameOwnership: remove it to tighten the guardrail",
					path, name)
			}
		}
	}
}

func TestArch_ZFSExistsRatchet(t *testing.T) {
	// Tight per-file cap on remaining justified zfs.Exists / zfs.Missing sites.
	// New sites must use a richer zfs probe or open-and-handle instead of adding here.
	allowCounts := map[string]int{
		// In-place source root presence gate before CheckSpawnCwd.
		"cmd/zordon/federation.go": 1,
		// Primary gitdir presence check before git worktree remove/prune.
		"internal/source/source.go": 1,
		// Linux /lib/ld-musl-* dynamic linker probes for mise binary selection.
		"internal/tools/mise_bootstrap.go": 4,
		// Repo root go.mod walk in test helper package.
		"internal/ztest/ztest.go": 1,
	}

	counts := make(map[string]int, len(allowCounts))

	for _, pf := range loadArchFiles(t) {
		aliases, dotImported := importAliases(pf.file, archZFSImportPath)
		if dotImported {
			t.Errorf("%s: dot-import of %q is forbidden", pf.relPath, archZFSImportPath)
			continue
		}
		if len(aliases) == 0 {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !aliases[ident.Name] {
				return true
			}
			if sel.Sel.Name != "Exists" && sel.Sel.Name != "Missing" {
				return true
			}
			counts[pf.relPath]++
			maxAllowed, allowed := allowCounts[pf.relPath]
			if !allowed || counts[pf.relPath] > maxAllowed {
				pos := pf.fset.Position(sel.Pos())
				t.Errorf("%s:%d: unratcheted %s.%s call (allowed=%d for file); use a typed zfs probe or open-and-handle",
					pf.relPath, pos.Line, ident.Name, sel.Sel.Name, maxAllowed)
			}
			return true
		})
	}

	for path, maxAllowed := range allowCounts {
		if counts[path] == 0 {
			t.Errorf("stale allowlist entry %q (cap %d) in TestArch_ZFSExistsRatchet: remove it to tighten the ratchet",
				path, maxAllowed)
		}
	}
}

const (
	archModulePath    = "github.com/piotrkowalczuk/zordon"
	archModulePrefix  = archModulePath + "/"
	archZFSImportPath = archModulePrefix + "internal/zfs"
)

type parsedArchFile struct {
	relPath string
	pkgDir  string
	fset    *token.FileSet
	file    *ast.File
}

type magicFilenameRule struct {
	ownerPkg   string
	allowFiles map[string]bool
}

var (
	archFilesOnce sync.Once
	archFiles     []*parsedArchFile
	archFilesErr  error
)

func loadArchFiles(t *testing.T) []*parsedArchFile {
	t.Helper()
	archFilesOnce.Do(func() {
		_, thisFile, _, ok := runtime.Caller(0)
		if !ok {
			archFilesErr = fs.ErrNotExist
			return
		}
		repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
		var parsed []*parsedArchFile
		for _, sub := range []string{"cmd", "internal"} {
			root := filepath.Join(repoRoot, sub)
			err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					if strings.HasPrefix(d.Name(), ".") {
						return filepath.SkipDir
					}
					return nil
				}
				name := d.Name()
				if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
					return nil
				}
				rel, err := filepath.Rel(repoRoot, path)
				if err != nil {
					return err
				}
				relSlash := filepath.ToSlash(rel)
				fset := token.NewFileSet()
				f, err := parser.ParseFile(fset, path, nil, 0)
				if err != nil {
					return err
				}
				parsed = append(parsed, &parsedArchFile{
					relPath: relSlash,
					pkgDir:  filepath.ToSlash(filepath.Dir(rel)),
					fset:    fset,
					file:    f,
				})
				return nil
			})
			if err != nil {
				archFilesErr = err
				return
			}
		}
		archFiles = parsed
	})
	if archFilesErr != nil {
		t.Fatalf("loadArchFiles: %v", archFilesErr)
	}
	if len(archFiles) == 0 {
		t.Fatal("loadArchFiles: parsed 0 non-test Go files under cmd/ and internal/")
	}
	return archFiles
}

func importAliases(f *ast.File, targetPath string) (aliases map[string]bool, dotImported bool) {
	defaultName := targetPath
	if idx := strings.LastIndex(targetPath, "/"); idx >= 0 {
		defaultName = targetPath[idx+1:]
	}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != targetPath {
			continue
		}
		if imp.Name == nil {
			if aliases == nil {
				aliases = make(map[string]bool, 1)
			}
			aliases[defaultName] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
			continue
		case ".":
			dotImported = true
		default:
			if aliases == nil {
				aliases = make(map[string]bool, 1)
			}
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, dotImported
}

func isInPackage(pkgDir, pkg string) bool {
	return pkgDir == pkg || strings.HasPrefix(pkgDir, pkg+"/")
}

func isModuleImport(impPath string) bool {
	return impPath == archModulePath || strings.HasPrefix(impPath, archModulePrefix)
}

func isStdlibImport(impPath string) bool {
	first, _, _ := strings.Cut(impPath, "/")
	return !strings.Contains(first, ".")
}
