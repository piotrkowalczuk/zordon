package alphasfile

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/itchyny/gojq"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zdoc"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/znet"
	"github.com/piotrkowalczuk/zordon/internal/ztypes"
)

// DefaultBranchTemplate is the branch a picked service's checkout lives on
// when the manifest does not override it. Per-service by construction, which
// is what stops two services (or two workspaces) colliding on one branch.
const DefaultBranchTemplate = "zordon/${workspace.name}/${service.name}"

// WorkspacePort derives a stable TCP port from a workspace's FsHash. Stable is
// the whole point: a generated file can carry the port of a server started
// later, which net::pickport (a fresh draw every evaluation) cannot do.
//
// The range sits below Linux's default ephemeral range (32768-60999) and above
// the privileged ports, so the kernel will not hand the same number to an
// unrelated socket while this one is idle. It is still only a derivation, not
// a reservation: two workspaces on one machine could in principle collide, and
// whoever binds second gets the error.
func WorkspacePort(fsHash string) int {
	var sum uint32
	for _, c := range []byte(fsHash) {
		sum = sum*31 + uint32(c)
	}
	return znet.PortRangeBase + int(sum%znet.PortRangeSpan)
}

// DefaultBranchFor renders DefaultBranchTemplate directly. It is the fallback
// for a resolved service that carries no WorkspaceBranch — an Alphasfile
// resolved before this field existed, or a federation parent that predates it.
func DefaultBranchFor(workspace, service string) string {
	return "zordon/" + workspace + "/" + service
}

// WorkspaceFileOp is which of the four ownership models a file uses.
type WorkspaceFileOp string

const (
	// OpCreate writes a whole file zordon owns.
	OpCreate WorkspaceFileOp = "create"
	// OpMerge owns a fragment of a structured file somebody else owns.
	OpMerge WorkspaceFileOp = "merge"
	// OpRegion owns a comment-delimited span of a text file.
	OpRegion WorkspaceFileOp = "region"
	// OpJQ transforms a structured document via a jq expression.
	OpJQ WorkspaceFileOp = "jq"
)

// WorkspaceFile is one resolved entry of the top-level `workspace {}` block.
// Path is still manifest-relative: resolving it against the workspace dir,
// and refusing the ones that would land in zordon's own state, is the
// writer's job.
type WorkspaceFile struct {
	Name    string
	Path    string
	Op      WorkspaceFileOp
	Body    string      // create, region
	Data    any         // merge
	Expr    string      // jq
	Format  zdoc.Format // merge, jq
	Comment string      // region
	// Owner identifies the workspace import that produced this file
	// ("<importPath>" or "<importPath>#<alias>"); empty for entrypoint files.
	Owner string
}

// WorkspaceSpec is a resolved top-level `workspace {}` block.
type WorkspaceSpec struct {
	Files []*WorkspaceFile

	branch         hcl.Expression // nil ⇒ the manifest set none, use the default
	branchTemplate string
	inv            *invocation.InvocationState
}

// RenderWorkspace resolves the top-level `workspace {}` block for one
// workspace. It is a parse-only read of the manifest — services are not
// evaluated, nothing is cloned, no process runs — because it is called by
// `zordon workspace create` before a stack exists at all.
//
// That timing is also why the evaluation context is deliberately narrow. See
// workspaceCtx: anything whose value is only known once alpha is running is
// registered as an error rather than left to resolve into something wrong.
//
// A manifest with no `workspace {}` block yields no files and the default
// branch template, so every existing Alphasfile keeps working untouched.
func RenderWorkspace(path string, inv *invocation.InvocationState) (*WorkspaceSpec, error) {
	if inv == nil {
		panic("alphasfile: RenderWorkspace requires an invocation")
	}
	ws, b, err := unitWorkspace(path)
	if err != nil {
		return nil, err
	}
	if ws != nil && len(ws.Imports) > 0 {
		return RenderWorkspaceWith(path, inv, LoadOptions{})
	}
	return renderWorkspaceBlock(ws, b, nil, inv)
}

// RenderWorkspaceWith loads the manifest tree with opts (resolving remote
// workspace fragment imports via require / zordon.lock / zordon.work) and
// resolves the top-level `workspace {}` block for inv.
func RenderWorkspaceWith(path string, inv *invocation.InvocationState, opts LoadOptions) (*WorkspaceSpec, error) {
	if inv == nil {
		panic("alphasfile: RenderWorkspaceWith requires an invocation")
	}
	opts.LoadWorkspaceImports = true
	tree, err := LoadTreeWith(path, opts)
	if err != nil {
		return nil, err
	}
	return RenderWorkspaceFromTree(tree, inv)
}

// RenderWorkspaceFromTree resolves the entrypoint's `workspace {}` block and
// all imported workspace fragments from an already-loaded Tree.
func RenderWorkspaceFromTree(tree *Tree, inv *invocation.InvocationState) (*WorkspaceSpec, error) {
	if tree == nil {
		panic("alphasfile: RenderWorkspaceFromTree requires a non-nil tree")
	}
	if inv == nil {
		panic("alphasfile: RenderWorkspaceFromTree requires an invocation")
	}
	entry := tree.files[0]
	if entry.root.Workspace != nil && len(entry.root.Workspace.Imports) > 0 && !tree.wsImportsLoaded {
		panic("alphasfile: RenderWorkspaceFromTree called on a Tree loaded without LoadWorkspaceImports")
	}
	var src []byte
	if entry.root.Workspace != nil {
		src = entry.srcOf(entry.root.Workspace.DefRange.Filename)
	}
	return renderWorkspaceBlock(entry.root.Workspace, src, tree.wsImports, inv)
}

// RenderWorkspaceBranch parses only the entrypoint's `workspace { branch }`
// template without resolving or fetching workspace imports — for callers like
// `zordon workspace service add` that only need branch names.
func RenderWorkspaceBranch(path string, inv *invocation.InvocationState) (*WorkspaceSpec, error) {
	if inv == nil {
		panic("alphasfile: RenderWorkspaceBranch requires an invocation")
	}
	ws, b, err := unitWorkspace(path)
	if err != nil {
		return nil, err
	}
	spec := &WorkspaceSpec{inv: inv, branchTemplate: DefaultBranchTemplate}
	if ws != nil && attrSet(ws.Branch) {
		spec.branch = ws.Branch
		spec.branchTemplate = templateSource(ws.Branch, b)
	}
	return spec, nil
}

// BranchFor renders the branch template for one service.
func (s *WorkspaceSpec) BranchFor(service, toolchain string) (zgit.Branch, error) {
	return renderBranch(s.branch, s.inv, service, toolchain)
}

// BranchesFor renders every service's branch and rejects a template that maps
// two services onto one name — a constant template, say. Per-service branches
// are precisely what keeps parallel checkouts from colliding, so a collision
// has to be a manifest error rather than a git failure much later.
func (s *WorkspaceSpec) BranchesFor(metas []*ServiceMeta) (map[string]zgit.Branch, error) {
	out := make(map[string]zgit.Branch, len(metas))
	for _, m := range metas {
		// Only services that can have a checkout get a branch — the same set
		// eval validates. Including use-only and pkg services here would make
		// a manifest legal under `zordon plan` and illegal under
		// `workspace create`, or the reverse.
		if !m.Workspaceable() {
			continue
		}
		br, err := s.BranchFor(m.Name, m.Toolchain)
		if err != nil {
			return nil, err
		}
		out[m.Name] = br
	}
	if err := checkBranchesUnique(out); err != nil {
		return nil, err
	}
	return out, nil
}

// templateSource recovers an attribute's template text from the manifest
// bytes. The expression's range spans the whole quoted literal, so the
// surrounding quotes come along and have to go: left in, `zordon plan` renders
// a doubly-quoted string and the value never compares equal to
// DefaultBranchTemplate.
func templateSource(expr hcl.Expression, src []byte) string {
	s := string(expr.Range().SliceBytes(src))
	if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		s = s[1 : len(s)-1]
	}
	return s
}

// BranchTemplate reports the manifest's template source, for `zordon plan`.
func (s *WorkspaceSpec) BranchTemplate() string {
	if s == nil || s.branchTemplate == "" {
		return DefaultBranchTemplate
	}
	return s.branchTemplate
}

type jqExprValue struct {
	Expr string
}

var jqExprType = cty.Capsule("jq_expr", reflect.TypeFor[jqExprValue]())

type workspaceEvalEnv struct {
	inv           *invocation.InvocationState
	baseDir       string
	confineRoot   string
	rootLabel     string
	confined      bool
	allowFeatures bool
	features      map[string]cty.Value
	inputs        map[string]cty.Value
}

func renderWorkspaceBlock(ws *workspaceRootBlock, src []byte, wsImports []*wsImport, inv *invocation.InvocationState) (*WorkspaceSpec, error) {
	spec := &WorkspaceSpec{inv: inv, branchTemplate: DefaultBranchTemplate}
	if ws == nil {
		return spec, nil
	}
	if attrSet(ws.Branch) {
		spec.branch = ws.Branch
		spec.branchTemplate = templateSource(ws.Branch, src)
	}

	entryEnv := workspaceEvalEnv{
		inv:         inv,
		baseDir:     inv.ProjectRoot(),
		confineRoot: inv.ProjectRoot(),
		rootLabel:   "project root",
		confined:    false,
	}
	entryCtx := workspaceCtx(entryEnv)

	// Emit imported workspaces first (in declaration order), followed by the
	// entrypoint's own files, so slice order matches last-wins precedence
	// (import A -> import B -> entrypoint).
	for _, imp := range wsImports {
		nw := imp.file.namedWorkspace
		features, err := evalNamedWorkspaceFeatures(imp.block, nw)
		if err != nil {
			return nil, err
		}
		fragEnv := workspaceEvalEnv{
			inv:           inv,
			baseDir:       imp.file.dir,
			confineRoot:   imp.file.modRoot,
			rootLabel:     "module root",
			confined:      imp.remote,
			allowFeatures: true,
			features:      features,
		}
		baseFragCtx := workspaceCtx(fragEnv)
		inputs, err := evalNamedWorkspaceInputs(imp.block, nw, entryCtx, baseFragCtx)
		if err != nil {
			return nil, err
		}
		fragEnv.inputs = inputs
		fragCtx := workspaceCtx(fragEnv)

		fragSeen := make(map[string]bool, len(nw.Files))
		for _, fb := range nw.Files {
			if fragSeen[fb.Name] {
				return nil, fmt.Errorf("workspace import %q: file %q: declared twice", imp.owner, fb.Name)
			}
			fragSeen[fb.Name] = true
			wf, err := resolveWorkspaceFile(fb, fragCtx, fragEnv, imp.owner)
			if err != nil {
				return nil, fmt.Errorf("workspace import %q: file %q: %w", imp.owner, fb.Name, err)
			}
			if wf != nil {
				spec.Files = append(spec.Files, wf)
			}
		}
	}

	seen := make(map[string]bool, len(ws.Files))
	for _, fb := range ws.Files {
		if seen[fb.Name] {
			return nil, fmt.Errorf("workspace.file %q: declared twice", fb.Name)
		}
		seen[fb.Name] = true
		wf, err := resolveWorkspaceFile(fb, entryCtx, entryEnv, "")
		if err != nil {
			return nil, fmt.Errorf("workspace.file %q: %w", fb.Name, err)
		}
		if wf != nil {
			spec.Files = append(spec.Files, wf)
		}
	}
	return spec, nil
}

func evalNamedWorkspaceFeatures(wi *workspaceImportBlock, nw *namedWorkspaceBlock) (map[string]cty.Value, error) {
	enabled := map[string]bool{}
	for _, feat := range wi.Features {
		if enabled[feat] {
			return nil, fmt.Errorf("%s: workspace import %q lists feature %q twice", wi.DefRange, wi.Path, feat)
		}
		if _, declared := nw.features[feat]; !declared {
			return nil, fmt.Errorf("%s: feature %q is not declared by workspace %q (declared: %s)", wi.DefRange, feat, nw.Name, listOrNone(sortedKeys(nw.features)))
		}
		enabled[feat] = true
	}
	if len(nw.features) == 0 {
		return nil, nil
	}
	out := make(map[string]cty.Value, len(nw.features))
	for name := range nw.features {
		out[name] = cty.BoolVal(enabled[name])
	}
	return out, nil
}

func evalNamedWorkspaceInputs(wi *workspaceImportBlock, nw *namedWorkspaceBlock, callerCtx, fragCtx *hcl.EvalContext) (map[string]cty.Value, error) {
	type passedArg struct {
		val cty.Value
		at  hcl.Range
	}
	passed := map[string]passedArg{}
	if wi.InputsRange != (hcl.Range{}) {
		obj, ok := wi.Inputs.(*hclsyntax.ObjectConsExpr)
		if !ok {
			return nil, fmt.Errorf("%s: workspace import %q: inputs must be an object such as { name = value }", wi.InputsRange, wi.Path)
		}
		for _, item := range obj.Items {
			name, ok := staticKey(item.KeyExpr)
			if !ok {
				return nil, fmt.Errorf("%s: workspace import %q: inputs must be an object such as { name = value }", item.KeyExpr.Range(), wi.Path)
			}
			if _, dup := passed[name]; dup {
				return nil, fmt.Errorf("%s: workspace import %q: input %q is set twice", item.KeyExpr.Range(), wi.Path, name)
			}
			if _, declared := nw.inputs[name]; !declared {
				return nil, fmt.Errorf("%s: input %q is not declared by workspace %q (declared: %s)", item.KeyExpr.Range(), name, nw.Name, listOrNone(sortedKeys(nw.inputs)))
			}
			if err := rejectRuntimeRefs(item.ValueExpr, "inputs."+name, false); err != nil {
				return nil, err
			}
			v, diags := item.ValueExpr.Value(callerCtx)
			if diags.HasErrors() {
				return nil, fmt.Errorf("%s: input %q: %s", item.ValueExpr.Range(), name, diags.Error())
			}
			passed[name] = passedArg{val: v, at: item.ValueExpr.Range()}
		}
	}
	if len(nw.inputs) == 0 {
		return nil, nil
	}
	out := make(map[string]cty.Value, len(nw.inputs))
	for _, name := range sortedKeys(nw.inputs) {
		decl := nw.inputs[name]
		what := fmt.Sprintf("input %q of workspace %q", name, nw.Name)
		var parts []ztypes.Part
		if p, ok := passed[name]; ok {
			parts = []ztypes.Part{{Value: p.val, At: p.at.String()}}
		}
		v, err := ztypes.Merge(decl.ty, parts, decl.unique...)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		if v.IsNull() && decl.def != nil {
			if err := rejectRuntimeRefs(decl.def, what+" default", true); err != nil {
				return nil, err
			}
			d, diags := decl.def.Value(fragCtx)
			if diags.HasErrors() {
				return nil, fmt.Errorf("%s: %s", what, diags.Error())
			}
			var err error
			if v, err = ztypes.Merge(decl.ty, []ztypes.Part{{Value: d, At: decl.def.Range().String()}}, decl.unique...); err != nil {
				return nil, fmt.Errorf("%s: the default is invalid: %w", what, err)
			}
		}
		if v.IsNull() && decl.def == nil {
			if p, ok := passed[name]; ok {
				return nil, fmt.Errorf("%s: %s: the input is required and cannot be null", what, p.at)
			}
			return nil, fmt.Errorf("%s: workspace %q needs input %q; pass it with inputs = { %s = ... }", wi.DefRange, nw.Name, name, name)
		}
		out[name] = v
	}
	return out, nil
}

func resolveWorkspaceFile(fb *workspaceFileBlock, ctx *hcl.EvalContext, env workspaceEvalEnv, owner string) (*WorkspaceFile, error) {
	if fb.EnabledRange != (hcl.Range{}) {
		if err := rejectRuntimeRefs(fb.Enabled, "enabled", env.allowFeatures); err != nil {
			return nil, err
		}
		v, diags := fb.Enabled.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("enabled: %s", diags.Error())
		}
		if v.IsNull() || !v.IsKnown() || v.Type() != cty.Bool {
			return nil, fmt.Errorf("enabled must be a bool, got %s", valueDesc(v))
		}
		if !v.True() {
			return nil, nil
		}
	}

	hasExpr := fb.ExprRange != (hcl.Range{})
	ops := 0
	for _, set := range []bool{fb.Create != nil, fb.Merge != nil, fb.Region != nil, hasExpr} {
		if set {
			ops++
		}
	}
	if ops != 1 {
		return nil, fmt.Errorf("needs exactly one of create/merge/region/expr, got %d", ops)
	}
	if fb.FormatRange != (hcl.Range{}) && !hasExpr {
		return nil, errors.New("format attribute on file is only valid with expr")
	}

	path, err := evalWorkspaceStr(fb.Path, ctx, "path", env.allowFeatures)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("path is empty")
	}
	wf := &WorkspaceFile{Name: fb.Name, Path: path, Owner: owner}

	switch {
	case fb.Create != nil:
		wf.Op = OpCreate
		wf.Body, err = evalContent(fb.Create.Body, fb.Create.Source, ctx, env, "create")
		if err != nil {
			return nil, err
		}
	case fb.Region != nil:
		wf.Op = OpRegion
		if f, ok := zdoc.FormatOf(path); ok && f == zdoc.FormatJSON {
			return nil, errors.New("region cannot be used on a JSON file (no comment syntax); use merge instead")
		}
		wf.Comment = fb.Region.Comment
		wf.Body, err = evalContent(fb.Region.Body, fb.Region.Source, ctx, env, "region")
		if err != nil {
			return nil, err
		}
	case fb.Merge != nil:
		wf.Op = OpMerge
		if wf.Format, err = docFormat("merge", fb.Merge.Format, path); err != nil {
			return nil, err
		}
		if err := rejectRuntimeRefs(fb.Merge.Data, "merge.data", env.allowFeatures); err != nil {
			return nil, err
		}
		v, diags := fb.Merge.Data.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("merge.data: %s", diags.Error())
		}
		if wf.Data, err = ctyToGo(v); err != nil {
			return nil, fmt.Errorf("merge.data: %w", err)
		}
		if _, ok := wf.Data.(map[string]any); !ok {
			return nil, fmt.Errorf("merge.data must be an object, got %T", wf.Data)
		}
	case hasExpr:
		wf.Op = OpJQ
		formatStr := ""
		if fb.FormatRange != (hcl.Range{}) {
			if formatStr, err = evalWorkspaceStr(fb.Format, ctx, "format", env.allowFeatures); err != nil {
				return nil, err
			}
		}
		if wf.Format, err = docFormat("expr", formatStr, path); err != nil {
			return nil, err
		}
		if err := rejectRuntimeRefs(fb.Expr, "expr", env.allowFeatures); err != nil {
			return nil, err
		}
		v, diags := fb.Expr.Value(ctx)
		if diags.HasErrors() {
			return nil, fmt.Errorf("expr: %s", diags.Error())
		}
		if v.IsNull() || !v.IsKnown() || !v.Type().Equals(jqExprType) {
			return nil, fmt.Errorf("file.expr must be a jq::expr(...) value, got %s", valueDesc(v))
		}
		wf.Expr = v.EncapsulatedValue().(*jqExprValue).Expr
	}
	return wf, nil
}

// evalContent resolves a body/source pair into the text to write. source is
// read relative to env.baseDir and confined to env.confineRoot.
func evalContent(body, source hcl.Expression, ctx *hcl.EvalContext, env workspaceEvalEnv, op string) (string, error) {
	hasBody, hasSource := attrSet(body), attrSet(source)
	switch {
	case hasBody && hasSource:
		return "", fmt.Errorf("%s: set body or source, not both", op)
	case !hasBody && !hasSource:
		return "", fmt.Errorf("%s: needs body or source", op)
	case hasBody:
		return evalWorkspaceStr(body, ctx, op+".body", env.allowFeatures)
	}

	rel, err := evalWorkspaceStr(source, ctx, op+".source", env.allowFeatures)
	if err != nil {
		return "", err
	}
	tplPath, err := resolveWorkspaceSourcePath(env, rel, op+".source", "directories are not supported; declare explicit files with source = \"<file>\" or fs::read(\"<file>\")")
	if err != nil {
		return "", err
	}
	abs := tplPath.Real()
	b, err := tplPath.Read()
	if err != nil {
		return "", fmt.Errorf("%s.source %q: %w", op, rel, err)
	}
	if !utf8.Valid(b) {
		return "", fmt.Errorf("%s.source %q: file is not valid UTF-8", op, rel)
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return "", fmt.Errorf("%s.source %q: file contains NUL byte", op, rel)
	}
	// The file is an HCL template, not a verbatim copy, so it can reach
	// workspace.* the same way an inline body can. A literal ${ or %{ that is
	// NOT meant as interpolation has to be escaped $${ / %%{ — the usual HCL
	// rule, and the price of templating a whole file.
	tpl, diags := hclsyntax.ParseTemplate(b, abs, hcl.InitialPos)
	if diags.HasErrors() {
		return "", fmt.Errorf("%s.source %q: %s", op, rel, diags.Error())
	}
	if err := rejectRuntimeRefs(tpl, op+".source "+rel, env.allowFeatures); err != nil {
		return "", err
	}
	v, diags := tpl.Value(ctx)
	if diags.HasErrors() {
		return "", fmt.Errorf("%s.source %q: %s", op, rel, diags.Error())
	}
	if v.IsNull() || v.Type() != cty.String {
		return "", fmt.Errorf("%s.source %q did not render to text", op, rel)
	}
	return v.AsString(), nil
}

func resolveWorkspaceSourcePath(env workspaceEvalEnv, raw, field, dirErrMsg string) (zfs.Path, error) {
	if strings.TrimSpace(raw) == "" {
		return zfs.Path{}, fmt.Errorf("%s %q: must be a relative path inside the %s %s", field, raw, env.rootLabel, env.confineRoot)
	}
	if strings.ContainsRune(raw, '\x00') {
		return zfs.Path{}, fmt.Errorf("%s %q: contains NUL byte", field, raw)
	}
	trimmed := strings.TrimSpace(raw)
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) ||
		trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return zfs.Path{}, fmt.Errorf("%s %q: must be a relative path inside the %s %s", field, raw, env.rootLabel, env.confineRoot)
	}
	joined := filepath.Clean(filepath.Join(env.baseDir, raw))
	p, err := zfs.NewPathBuilder(env.confineRoot, zfs.Confine()).Check(joined)
	if err != nil {
		if errors.Is(err, zfs.ErrAbsolutePath) || errors.Is(err, zfs.ErrPathEscape) || errors.Is(err, zfs.ErrEmptyPath) {
			return zfs.Path{}, fmt.Errorf("%s %q: must be a relative path inside the %s %s", field, raw, env.rootLabel, env.confineRoot)
		}
		return zfs.Path{}, fmt.Errorf("%s %q: %w", field, raw, err)
	}
	info, err := p.Stat()
	if err != nil {
		return zfs.Path{}, fmt.Errorf("%s %q: %w", field, raw, err)
	}
	if info.IsDir() {
		return zfs.Path{}, fmt.Errorf("%s %q: %s", field, raw, dirErrMsg)
	}
	if !info.Mode().IsRegular() {
		return zfs.Path{}, fmt.Errorf("%s %q: must be a regular file", field, raw)
	}
	return p, nil
}

// attrSet reports whether an optional hcl.Expression attribute was actually
// written. Checking for nil is not enough: gohcl fills an absent optional
// expression with a static null placeholder, so the field is non-nil either
// way. A placeholder evaluates to null against an empty context without
// complaint; a real expression either yields a value or complains about the
// variables that context lacks.
func attrSet(expr hcl.Expression) bool {
	if expr == nil {
		return false
	}
	v, diags := expr.Value(nil)
	return diags.HasErrors() || !v.IsNull()
}

func evalWorkspaceStr(expr hcl.Expression, ctx *hcl.EvalContext, field string, allowFeatures bool) (string, error) {
	if expr == nil {
		return "", nil
	}
	if err := rejectRuntimeRefs(expr, field, allowFeatures); err != nil {
		return "", err
	}
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return "", fmt.Errorf("%s: %s", field, diags.Error())
	}
	if v.IsNull() {
		return "", nil
	}
	if v.Type() != cty.String {
		return "", fmt.Errorf("%s must be a string, got %s", field, v.Type().FriendlyName())
	}
	return v.AsString(), nil
}

func docFormat(op, declared, path string) (zdoc.Format, error) {
	if declared == "" {
		f, ok := zdoc.FormatOf(path)
		if !ok {
			return "", fmt.Errorf("%s: cannot tell the format of %q; set format = one of %s", op, path, strings.Join(zdoc.Formats(), ", "))
		}
		return f, nil
	}
	if slices.Contains(zdoc.Formats(), declared) {
		return zdoc.Format(declared), nil
	}
	return "", fmt.Errorf("%s: unknown format %q, want one of %s", op, declared, strings.Join(zdoc.Formats(), ", "))
}

// workspaceCtx is the evaluation context for the top-level workspace block.
//
// What it offers is everything knowable from the manifest and the directory
// alone. What it withholds is everything that only becomes true once alpha is
// running — and it withholds it LOUDLY, via stub functions that explain
// themselves, because the silent alternative (a port that does not match the
// one alpha later draws) produces a file that looks right and is wrong.
func workspaceCtx(env workspaceEvalEnv) *hcl.EvalContext {
	inv := env.inv
	vars := map[string]cty.Value{
		"workspace": cty.ObjectVal(map[string]cty.Value{
			"name": cty.StringVal(workspaceName(inv)),
			"dir":  cty.StringVal(inv.Dir),
			"root": cty.StringVal(inv.ProjectRoot()),
			"hash": cty.StringVal(inv.FsHash),
			"port": cty.NumberIntVal(int64(WorkspacePort(inv.FsHash))),
		}),
	}
	if env.allowFeatures {
		if len(env.features) > 0 {
			vars["features"] = cty.ObjectVal(env.features)
		} else {
			vars["features"] = cty.EmptyObjectVal
		}
	}
	if len(env.inputs) > 0 {
		vars["inputs"] = cty.ObjectVal(env.inputs)
	}
	fns := map[string]function.Function{
		"os::env":     osEnvFuncWithKind(env.confined, "remote workspace fragments"),
		"fs::read":    fsReadFunc(env),
		"fs::tmp":     staticStrFunc(inv.TmpDir),
		"fs::state":   staticStrFunc(inv.StateDir),
		"fs::bin":     confinedWorkspaceBinFunc(inv),
		"fs::hash":    staticStrFunc(inv.FsHash),
		"tpl::render": tplRenderFunc(vars, env.allowFeatures),
		"jq::expr":    jqExprFunc(),
	}
	maps.Copy(fns, encodeFuncs())
	for _, name := range runtimeOnlyFuncs {
		fns[name] = unavailableFunc(name)
	}
	return &hcl.EvalContext{
		Functions: fns,
		Variables: vars,
	}
}

func tplRenderFunc(baseVars map[string]cty.Value, allowFeatures bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "template", Type: cty.String}},
		VarParam: &function.Parameter{
			Name:             "vars",
			Type:             cty.DynamicPseudoType,
			AllowNull:        false,
			AllowDynamicType: true,
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if len(args) > 2 {
				return cty.NilVal, fmt.Errorf("tpl::render takes 1 or 2 arguments (template, optional vars object), got %d", len(args))
			}
			if args[0].IsNull() {
				return cty.NilVal, errors.New("tpl::render: template must not be null")
			}
			vars := maps.Clone(baseVars)
			if vars == nil {
				vars = map[string]cty.Value{}
			}
			if len(args) == 2 {
				v := args[1]
				if v.IsNull() || !v.IsKnown() || (!v.Type().IsObjectType() && !v.Type().IsMapType()) {
					return cty.NilVal, fmt.Errorf("tpl::render: second argument must be an object or map, got %s", valueDesc(v))
				}
				if v.LengthInt() > 0 {
					maps.Copy(vars, v.AsValueMap())
				}
			}
			tpl, diags := hclsyntax.ParseTemplate([]byte(args[0].AsString()), "<tpl::render>", hcl.InitialPos)
			if diags.HasErrors() {
				return cty.NilVal, fmt.Errorf("tpl::render: %s", diags.Error())
			}
			if err := rejectRuntimeRefs(tpl, "tpl::render", allowFeatures); err != nil {
				return cty.NilVal, err
			}
			out, diags := tpl.Value(&hcl.EvalContext{
				Variables: vars,
				Functions: encodeFuncs(),
			})
			if diags.HasErrors() {
				return cty.NilVal, fmt.Errorf("tpl::render: %s", diags.Error())
			}
			if out.IsNull() || !out.IsKnown() || out.Type() != cty.String {
				return cty.NilVal, errors.New("tpl::render: template did not render to a string")
			}
			return out, nil
		},
	})
}

func jqExprFunc() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "expr", Type: cty.String}},
		Type:   function.StaticReturnType(jqExprType),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if args[0].IsNull() {
				return cty.NilVal, errors.New("jq::expr: expression must not be null")
			}
			expr := strings.TrimSpace(args[0].AsString())
			if expr == "" {
				return cty.NilVal, errors.New("jq::expr: expression cannot be empty")
			}
			if _, err := gojq.Parse(expr); err != nil {
				return cty.NilVal, fmt.Errorf("jq::expr: invalid jq expression: %w", err)
			}
			return cty.CapsuleVal(jqExprType, &jqExprValue{Expr: expr}), nil
		},
	})
}

func fsReadFunc(env workspaceEvalEnv) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if args[0].IsNull() {
				return cty.NilVal, errors.New("fs::read: path must not be null")
			}
			rel := args[0].AsString()
			p, err := resolveWorkspaceSourcePath(env, rel, "fs::read", "is a directory; pass a file path")
			if err != nil {
				return cty.NilVal, err
			}
			b, err := p.Read()
			if err != nil {
				return cty.NilVal, fmt.Errorf("fs::read %q: %w", rel, err)
			}
			if !utf8.Valid(b) {
				return cty.NilVal, fmt.Errorf("fs::read %q: file is not valid UTF-8", rel)
			}
			if bytes.IndexByte(b, 0) >= 0 {
				return cty.NilVal, fmt.Errorf("fs::read %q: file contains NUL byte", rel)
			}
			return cty.StringVal(string(b)), nil
		},
	})
}

// workspaceName is inv.Workspace, falling back to the last element of
// StateDir. Struct-literal invocations leave Workspace empty while StateDir
// already ends in workspaces/<name>, so when the two disagree the directory is
// the one carrying real information.
func workspaceName(inv *invocation.InvocationState) string {
	if inv.Workspace != "" {
		return inv.Workspace
	}
	if inv.StateDir != "" {
		return filepath.Base(inv.StateDir)
	}
	return invocation.MainWorkspace
}

// runtimeOnlyFuncs cannot answer truthfully before the stack exists: either
// they need a service scope (fs::src and friends) or they would answer
// differently every time they are asked (net::pickport).
var runtimeOnlyFuncs = []string{
	"net::pickport",
	"src::hash",
	"cfg::hash",
	"fs::src",
	"fs::exe",
	"fs::etc",
	"fs::var",
	"fs::service::bin",
	"fs::service::etc",
	"fs::service::var",
	"fs::toolchain::bin",
	"env::prepend",
	"env::append",
	"tpl::render::flags",
	"test::log",
	"test::fail",
}

func unavailableFunc(name string) function.Function {
	return function.New(&function.Spec{
		VarParam: &function.Parameter{
			Name:             "args",
			Type:             cty.DynamicPseudoType,
			AllowNull:        true,
			AllowDynamicType: true,
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) {
			return cty.NilVal, fmt.Errorf(
				"%s is not available in the top-level workspace block: these files are written by `zordon workspace create` / `workspace apply`, before any service is built or started. Put values that depend on a running stack in that service's own file{} block instead", name)
		},
	})
}

func staticStrFunc(v string) function.Function {
	return function.New(&function.Spec{
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) { return cty.StringVal(v), nil },
	})
}

func confinedWorkspaceBinFunc(inv *invocation.InvocationState) function.Function {
	return function.New(&function.Spec{
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) {
			if inv != nil && inv.StateDir != "" {
				p, err := inv.ConfinedStatePath("bin")
				if err != nil {
					return cty.NilVal, err
				}
				return cty.StringVal(p.String()), nil
			}
			return cty.StringVal(inv.BinDir()), nil
		},
	})
}

// rejectRuntimeRefs turns a reference to the dynamic namespace into an error
// that names the alternative. HCL's own "unknown variable" message would be
// accurate but would not explain why `service.go.api.vars.port` — legal three
// lines away in a service block — is refused here.
func rejectRuntimeRefs(expr hcl.Expression, field string, allowFeatures bool) error {
	if expr == nil {
		return nil
	}
	for _, tr := range expr.Variables() {
		switch tr.RootName() {
		case "self":
			return fmt.Errorf("%s: `self` refers to a service and has no meaning in the top-level workspace block", field)
		case "service":
			return fmt.Errorf(
				"%s: a service's resolved values (like a picked port) do not exist yet when workspace files are written; declare a file{} block inside that service instead", field)
		case "toolchain", "never", "package", "component":
			return fmt.Errorf("%s: `%s` is not available in the top-level workspace block", field, tr.RootName())
		case "features":
			if !allowFeatures {
				return fmt.Errorf("%s: `features` is not available in the top-level workspace block", field)
			}
		}
	}
	return nil
}

// resolveWorkspaceBranches renders the per-workspace branch for every service
// that can have a checkout, then rejects a template that would put two of them
// on the same branch.
//
// Only Editable services keep the result: an unpicked git service is cloned at
// its ref with no branch at all. The others are still rendered because
// validating the template is worth doing wherever the manifest is resolved —
// including `zordon plan` in main, where nothing is editable.
func (r *resolver) resolveWorkspaceBranches() error {
	if r.inv == nil {
		return nil // no invocation to name a workspace after
	}
	var branchExpr hcl.Expression
	if r.root != nil && r.root.Workspace != nil {
		branchExpr = r.root.Workspace.Branch
	}
	rendered := map[string]zgit.Branch{}
	for _, s := range r.resolvedServices {
		if s == nil || s.Package == nil {
			continue
		}
		if s.Package.Git == "" && s.Package.Src == "" {
			continue // use-only or pkg: nothing is ever checked out
		}
		br, err := renderBranch(branchExpr, r.inv, s.Name(), s.Toolchain)
		if err != nil {
			return err
		}
		rendered[s.Name()] = br
	}
	if err := checkBranchesUnique(rendered); err != nil {
		return err
	}
	for _, s := range r.resolvedServices {
		if s != nil && s.Package != nil && s.Package.Editable {
			if br, ok := rendered[s.Name()]; ok {
				s.Package.WorkspaceBranch = br.String()
			}
		}
	}
	return nil
}

// renderBranch evaluates the branch template for one service. A manifest that
// set no template gets DefaultBranchTemplate; one that set an empty string
// gets a validation error, because that is a mistake rather than a default.
func renderBranch(expr hcl.Expression, inv *invocation.InvocationState, service, toolchain string) (zgit.Branch, error) {
	ctx := workspaceCtx(workspaceEvalEnv{
		inv:         inv,
		baseDir:     inv.ProjectRoot(),
		confineRoot: inv.ProjectRoot(),
		rootLabel:   "project root",
	})
	ctx.Functions["fs::read"] = branchUnavailableFunc("fs::read")
	ctx.Variables["service"] = cty.ObjectVal(map[string]cty.Value{
		"name":      cty.StringVal(service),
		"toolchain": cty.StringVal(toolchain),
	})
	if expr == nil || !attrSet(expr) {
		var err error
		if expr, err = defaultBranchExpr(); err != nil {
			return zgit.Branch{}, err
		}
	}
	v, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return zgit.Branch{}, fmt.Errorf("workspace.branch: %s", diags.Error())
	}
	if v.IsNull() || v.Type() != cty.String {
		return zgit.Branch{}, fmt.Errorf("workspace.branch must be a string, got %s", v.Type().FriendlyName())
	}
	raw := v.AsString()
	br, err := zgit.ParseBranch(raw)
	if err != nil {
		return zgit.Branch{}, fmt.Errorf("workspace.branch resolved to %q for service %q: %w", raw, service, err)
	}
	return br, nil
}

func branchUnavailableFunc(name string) function.Function {
	return function.New(&function.Spec{
		VarParam: &function.Parameter{
			Name:             "args",
			Type:             cty.DynamicPseudoType,
			AllowNull:        true,
			AllowDynamicType: true,
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func([]cty.Value, cty.Type) (cty.Value, error) {
			return cty.NilVal, fmt.Errorf("%s is not available in workspace.branch", name)
		},
	})
}

func defaultBranchExpr() (hcl.Expression, error) {
	expr, diags := hclsyntax.ParseTemplate([]byte(DefaultBranchTemplate), "<default branch>", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fmt.Errorf("default branch template: %s", diags.Error())
	}
	return expr, nil
}

// checkBranchesUnique reports the FIRST collision in branch-name order, not in
// map order: a manifest that collapses several groups must always name the
// same one, or the error changes between identical runs.
func checkBranchesUnique(byService map[string]zgit.Branch) error {
	owners := map[string][]string{}
	for svc, br := range byService {
		name := br.String()
		owners[name] = append(owners[name], svc)
	}
	branches := make([]string, 0, len(owners))
	for br := range owners {
		branches = append(branches, br)
	}
	sort.Strings(branches)
	for _, br := range branches {
		svcs := owners[br]
		if len(svcs) < 2 {
			continue
		}
		sort.Strings(svcs)
		return fmt.Errorf(
			"workspace.branch renders to %q for more than one service (%s); include ${service.name} so each checkout gets its own branch",
			br, strings.Join(svcs, ", "))
	}
	return nil
}

// unitWorkspace finds the workspace {} block of the unit path anchors, in
// the Alphasfile or one of its parts, with the source of the file holding
// it. A unit declares it once.
func unitWorkspace(path string) (*workspaceRootBlock, []byte, error) {
	b, err := zfs.Read(path)
	if err != nil {
		return nil, nil, fmt.Errorf("alphasfile read: %w", err)
	}
	root, err := decodeFile(path, b)
	if err != nil {
		return nil, nil, err
	}
	f := newTreeFile(path, path, b, root)
	if err := (&Tree{}).loadParts(f); err != nil {
		return nil, nil, err
	}
	if root.Workspace == nil {
		return nil, nil, nil
	}
	return root.Workspace, f.srcOf(root.Workspace.DefRange.Filename), nil
}
