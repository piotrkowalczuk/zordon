package alphasfile

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/piotrkowalczuk/zordon/internal/ztypes"
)

// pkgNeed is an import of a package from anywhere but the entrypoint's top
// level, with what it passes.
type pkgNeed struct {
	by    string // "package caddy" or "component gw"
	block *importBlock
	set   *pkgSettings
	bound bool
}

// inputDecl is one input of a package. Every import that sets it gives a
// part and ztypes.Merge joins them: a map takes entries from all of them,
// any other type one value.
type inputDecl struct {
	description string
	ty          ztypes.Type
	// def is the default value's expression, used when no import sets the
	// input; nil marks a required input.
	def    hcl.Expression
	unique []string
}

// outputDecl is one output of a package.
type outputDecl struct {
	description string
	ty          ztypes.Type
	value       hcl.Expression
}

// inputArg is a value an import passes to one input, evaluated later, with
// the producers, in the scope of the import.
type inputArg struct {
	expr  hcl.Expression
	scope string
	at    hcl.Range
	src   string
}

// decodeAPI reads a package's features, inputs and outputs. Each is a map of
// name to { description = "...", ... }; types and value expressions are
// read from the syntax, so nothing is evaluated here.
func (pb *packageBlock) decodeAPI() error {
	var err error
	if pb.features, err = decodeFeatures(pb); err != nil {
		return err
	}
	if pb.inputs, err = decodeInputs(pb); err != nil {
		return err
	}
	pb.outputs, err = decodeOutputs(pb)
	return err
}

// declItems iterates `<attr> = { <name> = { <field> = <expr> ... } ... }`,
// checking names and that each entry is an object with a description.
func declItems(expr hcl.Expression, at hcl.Range, what, example, kind, owner string, nameRe *regexp.Regexp, each func(name string, at hcl.Range, fields map[string]hcl.Expression) error) error {
	if at == (hcl.Range{}) {
		return nil
	}
	shape := fmt.Sprintf("%ss of %s %q map each name to { description = \"...\", ... }, such as %s", what, kind, owner, example)
	obj, ok := expr.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return fmt.Errorf("%s: %s", at, shape)
	}
	seen := map[string]bool{}
	for _, item := range obj.Items {
		name, ok := staticKey(item.KeyExpr)
		itemAt := item.KeyExpr.Range()
		if !ok || !nameRe.MatchString(name) {
			return fmt.Errorf("%s: %s of %s %q: name it with letters, digits, '_' or '-', starting with a letter", itemAt, what, kind, owner)
		}
		if seen[name] {
			return fmt.Errorf("%s: %s %q of %s %q is declared twice", itemAt, what, name, kind, owner)
		}
		seen[name] = true
		body, ok := item.ValueExpr.(*hclsyntax.ObjectConsExpr)
		if !ok {
			return fmt.Errorf("%s: %s %q: %s", itemAt, what, name, shape)
		}
		fields := map[string]hcl.Expression{}
		for _, f := range body.Items {
			key, ok := staticKey(f.KeyExpr)
			if !ok {
				return fmt.Errorf("%s: %s %q: %s", f.KeyExpr.Range(), what, name, shape)
			}
			fields[key] = f.ValueExpr
		}
		d, ok := fields["description"]
		if !ok {
			return fmt.Errorf("%s: %s %q of %s %q needs a description, so whoever uses the %s knows what it is for", itemAt, what, name, kind, owner, kind)
		}
		v, diags := d.Value(nil)
		if diags.HasErrors() || v.IsNull() || !v.Type().Equals(cty.String) || strings.TrimSpace(v.AsString()) == "" {
			return fmt.Errorf("%s: %s %q of %s %q needs a description, so whoever uses the %s knows what it is for", d.Range(), what, name, kind, owner, kind)
		}
		if err := each(name, itemAt, fields); err != nil {
			return err
		}
	}
	return nil
}

func staticKey(expr hcl.Expression) (string, bool) {
	v, diags := expr.Value(nil)
	if diags.HasErrors() || v.IsNull() || !v.IsKnown() || !v.Type().Equals(cty.String) {
		return "", false
	}
	return v.AsString(), true
}

func onlyFields(fields map[string]hcl.Expression, what, name string, at hcl.Range, allowed ...string) error {
	for _, key := range sortedKeys(fields) {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("%s: %s %q takes %s only", at, what, name, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func decodeFeatures(pb *packageBlock) (map[string]string, error) {
	return decodeFeatureDecls(pb.Features, pb.FeaturesRange, "package", pb.Name, moduleNameRe)
}

func decodeFeatureDecls(expr hcl.Expression, at hcl.Range, kind, owner string, nameRe *regexp.Regexp) (map[string]string, error) {
	out := map[string]string{}
	err := declItems(expr, at, "feature", `{ tls = { description = "Serves HTTPS with a local CA." } }`, kind, owner, nameRe, func(name string, at hcl.Range, fields map[string]hcl.Expression) error {
		if err := onlyFields(fields, "feature", name, at, "description"); err != nil {
			return err
		}
		v, _ := fields["description"].Value(nil)
		out[name] = v.AsString()
		return nil
	})
	return out, err
}

func decodeInputs(pb *packageBlock) (map[string]*inputDecl, error) {
	return decodeInputDecls(pb.Inputs, pb.InputsRange, "package", pb.Name)
}

func (nw *namedWorkspaceBlock) decodeAPI() error {
	var err error
	if nw.features, err = decodeFeatureDecls(nw.Features, nw.FeaturesRange, "workspace", nw.Name, identNameRe); err != nil {
		return err
	}
	nw.inputs, err = decodeInputDecls(nw.Inputs, nw.InputsRange, "workspace", nw.Name)
	return err
}

func decodeInputDecls(expr hcl.Expression, at hcl.Range, kind, owner string) (map[string]*inputDecl, error) {
	out := map[string]*inputDecl{}
	err := declItems(expr, at, "input", `{ port = { description = "Port to listen on.", type = number, default = null } }`, kind, owner, moduleNameRe, func(name string, at hcl.Range, fields map[string]hcl.Expression) error {
		if err := onlyFields(fields, "input", name, at, "description", "type", "default", "unique"); err != nil {
			return err
		}
		d, _ := fields["description"].Value(nil)
		decl := &inputDecl{description: d.AsString(), def: fields["default"]}
		te, ok := fields["type"]
		if !ok {
			return fmt.Errorf("%s: input %q of %s %q needs a type, such as type = string", at, name, kind, owner)
		}
		ty, err := ztypes.Parse(te)
		if err != nil {
			return fmt.Errorf("%s: input %q: type: %w", te.Range(), name, err)
		}
		decl.ty = ty
		if u, ok := fields["unique"]; ok {
			entry, isObject := ztypes.Object{}, false
			if m, isMap := ty.(ztypes.Map); isMap {
				entry, isObject = m.Elem.(ztypes.Object)
			}
			if !isObject {
				return fmt.Errorf("%s: input %q: unique applies to a map of objects, such as map(object({ host = string }))", u.Range(), name)
			}
			v, diags := u.Value(nil)
			if diags.HasErrors() || v.IsNull() || !(v.Type().IsTupleType() || v.Type().IsListType()) {
				return fmt.Errorf("%s: input %q: unique lists entry attributes, such as [\"host\"]", u.Range(), name)
			}
			for _, a := range v.AsValueSlice() {
				if a.IsNull() || !a.Type().Equals(cty.String) {
					return fmt.Errorf("%s: input %q: unique lists entry attributes, such as [\"host\"]", u.Range(), name)
				}
				if !entry.Has(a.AsString()) {
					return fmt.Errorf("%s: input %q: unique names %q, which the type does not declare", u.Range(), name, a.AsString())
				}
				decl.unique = append(decl.unique, a.AsString())
			}
		}
		out[name] = decl
		return nil
	})
	return out, err
}

func decodeOutputs(pb *packageBlock) (map[string]*outputDecl, error) {
	out := map[string]*outputDecl{}
	err := declItems(pb.Outputs, pb.OutputsRange, "output", `{ url = { description = "Where it listens.", value = "http://127.0.0.1:${component.web.service.go.web.vars.port}" } }`, "package", pb.Name, moduleNameRe, func(name string, at hcl.Range, fields map[string]hcl.Expression) error {
		if err := onlyFields(fields, "output", name, at, "description", "type", "value"); err != nil {
			return err
		}
		value, ok := fields["value"]
		if !ok {
			return fmt.Errorf("%s: output %q of package %q needs a value", at, name, pb.Name)
		}
		te, ok := fields["type"]
		if !ok {
			return fmt.Errorf("%s: output %q of package %q needs a type, such as type = string", at, name, pb.Name)
		}
		ty, err := ztypes.Parse(te)
		if err != nil {
			return fmt.Errorf("%s: output %q: type: %w", te.Range(), name, err)
		}
		d, _ := fields["description"].Value(nil)
		out[name] = &outputDecl{description: d.AsString(), ty: ty, value: value}
		return nil
	})
	return out, err
}

// passedSettings reads what an import passes to a package: its features and,
// per input, the expression that gives the value, evaluated later in scope.
func passedSettings(ib *importBlock, scope string, src []byte) (*pkgSettings, error) {
	set := &pkgSettings{at: ib.DefRange, inputs: map[string]*inputArg{}, features: slices.Clone(ib.Features)}
	sort.Strings(set.features)
	for i := 1; i < len(set.features); i++ {
		if set.features[i] == set.features[i-1] {
			return nil, fmt.Errorf("%s: import %q lists feature %q twice", ib.DefRange, ib.Path, set.features[i])
		}
	}
	if ib.InputsRange == (hcl.Range{}) {
		return set, nil
	}
	obj, ok := ib.Inputs.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil, fmt.Errorf("%s: import %q: inputs must be an object such as { name = value }", ib.InputsRange, ib.Path)
	}
	for _, item := range obj.Items {
		name, ok := staticKey(item.KeyExpr)
		if !ok {
			return nil, fmt.Errorf("%s: import %q: inputs must be an object such as { name = value }", item.KeyExpr.Range(), ib.Path)
		}
		arg := &inputArg{expr: item.ValueExpr, scope: scope, at: item.ValueExpr.Range()}
		if r := item.ValueExpr.Range(); src != nil && r.End.Byte <= len(src) {
			arg.src = string(r.SliceBytes(src))
		}
		set.inputs[name] = arg
	}
	return set, nil
}

func sameSettings(a, b *pkgSettings) bool {
	if !slices.Equal(a.features, b.features) || len(a.inputs) != len(b.inputs) {
		return false
	}
	for k, av := range a.inputs {
		bv, ok := b.inputs[k]
		if !ok || av.src != bv.src {
			return false
		}
	}
	return true
}

func (t *Tree) parsePackageRules(f *treeFile, scope string, ib *importBlock) ([]*pkgRule, error) {
	if ib.PackagesRange == (hcl.Range{}) {
		return nil, nil
	}
	obj, ok := ib.Packages.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil, fmt.Errorf("%s: import %q: packages must be an object such as { pkg = package.pkg }", ib.PackagesRange, ib.Path)
	}
	src := f.srcOf(ib.PackagesRange.Filename)
	seen := map[string]bool{}
	var rules []*pkgRule
	for _, item := range obj.Items {
		key, ok := staticKey(item.KeyExpr)
		if !ok || !validRuleTarget(key) {
			return nil, fmt.Errorf("%s: import %q: packages key must be a package name or path such as \"caddy\" or \"billing/postgres\"", item.KeyExpr.Range(), ib.Path)
		}
		if seen[key] {
			return nil, fmt.Errorf("%s: import %q: packages key %q is listed twice", item.KeyExpr.Range(), ib.Path, key)
		}
		seen[key] = true
		switch val := item.ValueExpr.(type) {
		case *hclsyntax.ScopeTraversalExpr:
			name, ok := traverseAttrName(val.Traversal[len(val.Traversal)-1])
			if !ok || len(val.Traversal) != 2 || val.Traversal.RootName() != "package" {
				return nil, fmt.Errorf("%s: import %q: packages[%q] must be package.<name> or { features = [...], inputs = { ... } }", val.Range(), ib.Path, key)
			}
			target := t.resolveTargetPackage(scope, name)
			if target == nil {
				return nil, fmt.Errorf("%s: import %q: package.%s is not imported in this scope; import it before %q", val.Range(), ib.Path, name, ib.Path)
			}
			rules = append(rules, &pkgRule{key: key, at: val.Range(), target: target, used: new(bool)})
		case *hclsyntax.ObjectConsExpr:
			set, err := parseRuleSettings(val, ib, key, scope, src)
			if err != nil {
				return nil, err
			}
			rules = append(rules, &pkgRule{key: key, at: val.Range(), set: set, used: new(bool)})
		default:
			return nil, fmt.Errorf("%s: import %q: packages[%q] must be package.<name> or { features = [...], inputs = { ... } }", item.ValueExpr.Range(), ib.Path, key)
		}
	}
	return rules, nil
}

func (t *Tree) resolveTargetPackage(scope, name string) *pkgInstance {
	for _, l := range t.links[scope] {
		if l.pkg != nil && (l.localName == name || l.localName == "" && l.pkg.name == name) {
			return l.pkg
		}
	}
	if p, inPkg := packageOf(scope); inPkg {
		for _, l := range t.links[pkgScope(p)] {
			if l.pkg != nil && (l.localName == name || l.localName == "" && l.pkg.name == name) {
				return l.pkg
			}
		}
	} else if scope != DefaultModule {
		for _, l := range t.links[DefaultModule] {
			if l.pkg != nil && (l.localName == name || l.localName == "" && l.pkg.name == name) {
				return l.pkg
			}
		}
	}
	return nil
}

func parseRuleSettings(body *hclsyntax.ObjectConsExpr, ib *importBlock, key, scope string, src []byte) (*pkgSettings, error) {
	set := &pkgSettings{at: body.Range(), inputs: map[string]*inputArg{}}
	seenField := map[string]bool{}
	for _, item := range body.Items {
		field, ok := staticKey(item.KeyExpr)
		if !ok || (field != "features" && field != "inputs") {
			return nil, fmt.Errorf("%s: import %q: packages[%q] takes features and inputs only", item.KeyExpr.Range(), ib.Path, key)
		}
		if seenField[field] {
			return nil, fmt.Errorf("%s: import %q: packages[%q] sets %s twice", item.KeyExpr.Range(), ib.Path, key, field)
		}
		seenField[field] = true
		switch field {
		case "features":
			v, diags := item.ValueExpr.Value(nil)
			if diags.HasErrors() || v.IsNull() || !(v.Type().IsTupleType() || v.Type().IsListType()) {
				return nil, fmt.Errorf("%s: import %q: packages[%q].features must be a list of strings", item.ValueExpr.Range(), ib.Path, key)
			}
			for _, elem := range v.AsValueSlice() {
				if elem.IsNull() || !elem.Type().Equals(cty.String) {
					return nil, fmt.Errorf("%s: import %q: packages[%q].features must be a list of strings", item.ValueExpr.Range(), ib.Path, key)
				}
				set.features = append(set.features, elem.AsString())
			}
			sort.Strings(set.features)
			for i := 1; i < len(set.features); i++ {
				if set.features[i] == set.features[i-1] {
					return nil, fmt.Errorf("%s: import %q: packages[%q] lists feature %q twice", item.ValueExpr.Range(), ib.Path, key, set.features[i])
				}
			}
		case "inputs":
			inObj, ok := item.ValueExpr.(*hclsyntax.ObjectConsExpr)
			if !ok {
				return nil, fmt.Errorf("%s: import %q: packages[%q].inputs must be an object such as { name = value }", item.ValueExpr.Range(), ib.Path, key)
			}
			for _, inItem := range inObj.Items {
				name, ok := staticKey(inItem.KeyExpr)
				if !ok {
					return nil, fmt.Errorf("%s: import %q: packages[%q].inputs must be an object such as { name = value }", inItem.KeyExpr.Range(), ib.Path, key)
				}
				arg := &inputArg{expr: inItem.ValueExpr, scope: scope, at: inItem.ValueExpr.Range()}
				if r := inItem.ValueExpr.Range(); src != nil && r.End.Byte <= len(src) {
					arg.src = string(r.SliceBytes(src))
				}
				set.inputs[name] = arg
			}
		}
	}
	return set, nil
}

func validRuleTarget(target string) bool {
	if target == "" {
		return false
	}
	for part := range strings.SplitSeq(target, "/") {
		if !moduleNameRe.MatchString(part) {
			return false
		}
	}
	return true
}

// resolvePackages fixes the features of every package and the source of each
// of its inputs. A package the entrypoint imports at its top level gets what
// that import passes, and every other import of it in the stack must be
// satisfied by that. Any other package gets the union of the features its
// importers in the stack pass, and each input from the one importer that
// sets it; importers are resolved first, because their features decide which
// of their imports count. An import with no enabled counts whatever those
// features are, so packages that import each other that way need no order.
func (t *Tree) resolvePackages() error {
	plain := t.plainActive()
	sure := t.surelyActive(plain)
	pending := maps.Clone(t.packages)
	for len(pending) > 0 {
		progressed := false
		for _, name := range sortedKeys(pending) {
			p := pending[name]
			if !p.entry && !t.importersDone(p, pending, sure) {
				continue
			}
			if err := t.resolvePackage(p, plain, sure); err != nil {
				return err
			}
			delete(pending, name)
			progressed = true
		}
		if !progressed {
			return fmt.Errorf("packages %s import each other, so none of them can be configured first; import one of them at the top of the entrypoint to configure it there", strings.Join(sortedKeys(pending), ", "))
		}
	}
	for _, name := range sortedKeys(t.packages) {
		p := t.packages[name]
		if !p.entry {
			continue
		}
		needs, err := t.needsOf(p, plain, sure)
		if err != nil {
			return err
		}
		p.needs = needs
		for _, n := range needs {
			if err := checkSatisfied(p, n); err != nil {
				return err
			}
			addNeedArgs(p, p.file.block, n)
		}
	}
	for _, name := range sortedKeys(t.packages) {
		if p := t.packages[name]; p.active {
			if err := checkRequired(p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tree) resolvePackage(p *pkgInstance, plain, sure map[string]bool) error {
	pb, who := p.file.block, "package "+p.name
	if p.entry {
		var err error
		p.active = true
		p.settings, err = resolveSettings(p, pb, p.set, who)
		if err != nil {
			return err
		}
		for _, inj := range p.injected {
			if err := checkDeclared(pb, inj, who); err != nil {
				return err
			}
			for _, f := range inj.features {
				p.settings.features[f] = true
			}
			addInjectedArgs(p, pb, inj)
		}
		return nil
	}
	needs, err := t.needsOf(p, plain, sure)
	if err != nil {
		return err
	}
	if len(needs) == 0 && len(p.injected) == 0 {
		p.settings = idleSettings(pb)
		return nil
	}
	for _, inj := range p.injected {
		if err := checkDeclared(pb, inj, who); err != nil {
			return err
		}
	}
	p.active, p.needs = true, needs
	p.settings, err = resolveSettings(p, pb, mergeNeeds(needs, p.injected), who)
	if err != nil {
		return err
	}
	for _, inj := range p.injected {
		addInjectedArgs(p, pb, inj)
	}
	for _, n := range needs {
		addNeedArgs(p, pb, n)
	}
	return nil
}

// needsOf lists the imports of p that are part of the stack, other than the
// entrypoint's top level: from scopes outside packages the entrypoint
// reaches, and from packages in the stack whose enabled keeps the import. A
// package in sure counts before it is resolved: only an enabled reads its
// settings, and an import from a package still pending has none.
func (t *Tree) needsOf(p *pkgInstance, plain, sure map[string]bool) ([]pkgNeed, error) {
	who := "package " + p.name
	var needs []pkgNeed
	for _, scope := range sortedKeys(t.links) {
		if scope == DefaultModule {
			continue
		}
		owner, inPkg := packageOf(scope)
		for _, l := range t.links[scope] {
			if l.pkg != p || l.block == nil {
				continue
			}
			by := "component " + scope
			if inPkg {
				q := t.packages[owner]
				if owner == p.name || !q.active && !sure[owner] {
					continue
				}
				if l.block.EnabledRange != (hcl.Range{}) {
					on, err := evalEnabled(l.block.Enabled, q.settings)
					if err != nil {
						return nil, err
					}
					if !on {
						continue
					}
				}
				by = "package " + owner
			} else if !plain[scope] {
				continue
			}
			set, err := passedSettings(l.block, scope, nil)
			if err != nil {
				return nil, err
			}
			if err := checkDeclared(p.file.block, set, who); err != nil {
				return nil, err
			}
			needs = append(needs, pkgNeed{by: by, block: l.block, set: set, bound: l.bound})
		}
	}
	return needs, nil
}

// importersDone reports whether every package whose import of p depends on
// its settings is resolved. An import with no enabled from a package in sure
// counts whatever that package's features are, so it does not wait.
func (t *Tree) importersDone(p *pkgInstance, pending map[string]*pkgInstance, sure map[string]bool) bool {
	for scope, links := range t.links {
		owner, ok := packageOf(scope)
		if !ok || owner == p.name || pending[owner] == nil {
			continue
		}
		for _, l := range links {
			if l.pkg != p || sure[owner] && unconditional(l) {
				continue
			}
			return false
		}
	}
	return true
}

// surelyActive is the set of packages the stack reaches through imports that
// carry no enabled: they are part of it whatever features resolve to.
func (t *Tree) surelyActive(plain map[string]bool) map[string]bool {
	sure := map[string]bool{}
	for _, p := range t.packages {
		if p.entry {
			sure[p.name] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for scope, links := range t.links {
			if owner, inPkg := packageOf(scope); inPkg && !sure[owner] || !inPkg && !plain[scope] {
				continue
			}
			for _, l := range links {
				if l.pkg != nil && unconditional(l) && !sure[l.pkg.name] {
					sure[l.pkg.name], changed = true, true
				}
			}
		}
	}
	return sure
}

func unconditional(l importLink) bool {
	return l.block != nil && l.block.EnabledRange == (hcl.Range{})
}

// plainActive is the set of scopes outside packages in the stack: the
// entrypoint's top level and its components. None of them can switch an
// import off.
func (t *Tree) plainActive() map[string]bool {
	seen := map[string]bool{}
	queue := append([]string{DefaultModule}, sortedKeys(t.files[0].declared)...)
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if seen[s] {
			continue
		}
		seen[s] = true
		for _, l := range t.links[s] {
			queue = append(queue, l.modules...)
		}
	}
	return seen
}

// mergeNeeds joins the features the imports of a package outside the
// entrypoint's top level pass, plus any features injected via packages = {}.
func mergeNeeds(needs []pkgNeed, injected []*pkgSettings) *pkgSettings {
	on := map[string]bool{}
	var at hcl.Range
	for _, inj := range injected {
		if at == (hcl.Range{}) {
			at = inj.at
		}
		for _, f := range inj.features {
			on[f] = true
		}
	}
	for _, n := range needs {
		if at == (hcl.Range{}) {
			at = n.block.DefRange
		}
		for _, f := range n.set.features {
			on[f] = true
		}
	}
	return &pkgSettings{at: at, features: sortedKeys(on)}
}

// checkSatisfied reports a feature another importer needs and the
// entrypoint's import of p leaves off.
func checkSatisfied(p *pkgInstance, n pkgNeed) error {
	at := p.at
	if p.set != nil {
		at = p.set.at
	}
	for _, f := range n.set.features {
		if p.settings.features[f] {
			continue
		}
		return fmt.Errorf("%s: package %s runs with feature %q off, but %s needs it (%s):\n  %s: %s\nturn it on here with features = [%q], or %s", at, p.name, f, n.by, n.block.DefRange, f, p.file.block.features[f], f, dropHint(n))
	}
	return nil
}

func dropHint(n pkgNeed) string {
	if n.block.EnabledRange == (hcl.Range{}) {
		return "drop that import"
	}
	var names []string
	for _, trav := range n.block.Enabled.Variables() {
		if len(trav) < 2 {
			continue
		}
		if name, ok := traverseAttrName(trav[1]); ok && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return fmt.Sprintf("turn off what enables that import in %s (features %s)", n.by, strings.Join(names, ", "))
}

func checkDeclared(pb *packageBlock, set *pkgSettings, who string) error {
	for _, n := range set.features {
		if _, ok := pb.features[n]; !ok {
			return fmt.Errorf("%s: feature %q is not declared by %s (declared: %s)", set.at, n, who, listOrNone(sortedKeys(pb.features)))
		}
	}
	for _, n := range sortedKeys(set.inputs) {
		if _, ok := pb.inputs[n]; !ok {
			return fmt.Errorf("%s: input %q is not declared by %s (declared: %s)", set.at, n, who, listOrNone(sortedKeys(pb.inputs)))
		}
	}
	return nil
}

// resolveSettings fixes the features a package runs with and records what
// set passes to its inputs. set nil means a package run on its own: no
// features.
func resolveSettings(p *pkgInstance, pb *packageBlock, set *pkgSettings, who string) (*scopeSettings, error) {
	s := idleSettings(pb)
	p.args = map[string][]*inputArg{}
	if set != nil {
		if err := checkDeclared(pb, set, who); err != nil {
			return nil, err
		}
		for _, n := range set.features {
			s.features[n] = true
		}
		addArgs(p, set)
	}
	return s, nil
}

// addArgs appends what set passes to each input of p.
func addArgs(p *pkgInstance, set *pkgSettings) {
	for _, k := range sortedKeys(set.inputs) {
		p.args[k] = append(p.args[k], set.inputs[k])
	}
}

func addInjectedArgs(p *pkgInstance, pb *packageBlock, set *pkgSettings) {
	for _, k := range sortedKeys(set.inputs) {
		if _, isMap := pb.inputs[k].ty.(ztypes.Map); !isMap && len(p.args[k]) > 0 {
			continue
		}
		p.args[k] = append(p.args[k], set.inputs[k])
	}
}

func addNeedArgs(p *pkgInstance, pb *packageBlock, n pkgNeed) {
	for _, k := range sortedKeys(n.set.inputs) {
		if _, isMap := pb.inputs[k].ty.(ztypes.Map); !isMap && (n.bound || len(p.injected) > 0) && len(p.args[k]) > 0 {
			continue
		}
		p.args[k] = append(p.args[k], n.set.inputs[k])
	}
}

// checkRequired reports an input of p that no import sets and that has no
// default.
func checkRequired(p *pkgInstance) error {
	pb, who := p.file.block, "package "+p.name
	for _, name := range sortedKeys(pb.inputs) {
		if len(p.args[name]) > 0 || pb.inputs[name].def != nil {
			continue
		}
		if p.set == nil {
			if p.entry {
				return fmt.Errorf("%s: input %q of %s is required, so the package cannot run on its own", pb.InputsRange, name, who)
			}
			return fmt.Errorf("%s: %s needs input %q; pass it with inputs = { %s = ... }", p.needs[0].block.DefRange, who, name, name)
		}
		return fmt.Errorf("%s: %s needs input %q; pass it with inputs = { %s = ... }", p.set.at, who, name, name)
	}
	return nil
}

// idleSettings are every feature off: what a package outside the stack sees,
// and where resolveSettings starts.
func idleSettings(pb *packageBlock) *scopeSettings {
	s := &scopeSettings{features: map[string]bool{}}
	for n := range pb.features {
		s.features[n] = false
	}
	return s
}

// evalEnabled evaluates an enabled attribute. It accepts feature
// expressions only (features.x, !features.x, &&, ||), so which blocks exist
// is known from the features alone, before any service is evaluated.
func evalEnabled(expr hcl.Expression, s *scopeSettings) (bool, error) {
	r := expr.Range()
	if s == nil || len(s.features) == 0 {
		return false, fmt.Errorf("%s: enabled needs a feature, and none is declared here; only a package declares features = { ... }", r)
	}
	if se, ok := expr.(hclsyntax.Expression); ok {
		var call hcl.Range
		hclsyntax.VisitAll(se, func(n hclsyntax.Node) hcl.Diagnostics {
			if fc, ok := n.(*hclsyntax.FunctionCallExpr); ok && call == (hcl.Range{}) {
				call = fc.Range()
			}
			return nil
		})
		if call != (hcl.Range{}) {
			return false, fmt.Errorf("%s: enabled accepts feature expressions only, such as features.x, !features.x or features.a && features.b; it cannot call functions", call)
		}
	}
	for _, trav := range expr.Variables() {
		if trav.RootName() != "features" || len(trav) < 2 {
			return false, fmt.Errorf("%s: enabled may reference features.<name> only", trav.SourceRange())
		}
		name, ok := traverseAttrName(trav[1])
		if _, declared := s.features[name]; !ok || !declared {
			return false, fmt.Errorf("%s: unknown feature %q (declared: %s)", trav.SourceRange(), name, listOrNone(sortedKeys(s.features)))
		}
	}
	vals := make(map[string]cty.Value, len(s.features))
	for n, on := range s.features {
		vals[n] = cty.BoolVal(on)
	}
	v, diags := expr.Value(&hcl.EvalContext{Variables: map[string]cty.Value{"features": cty.ObjectVal(vals)}})
	if diags.HasErrors() {
		return false, fmt.Errorf("%s: enabled: %s", r, diags.Error())
	}
	if v.IsNull() || !v.IsKnown() || !v.Type().Equals(cty.Bool) {
		return false, fmt.Errorf("%s: enabled must be true or false", r)
	}
	return v.True(), nil
}

// offRecord remembers where a block was switched off, for the error that
// names a kept block still referencing it.
type offRecord struct {
	what string
	at   hcl.Range
}

type offIndex struct {
	services map[string]offRecord            // ServiceRef
	files    map[string]offRecord            // ServiceRef + "/" + file
	provs    map[string]offRecord            // ServiceRef + "/" + provision
	links    map[string]map[string]offRecord // scope → module or package
}

func (o *offIndex) empty() bool {
	return len(o.services) == 0 && len(o.files) == 0 && len(o.provs) == 0 && len(o.links) == 0
}

// prune drops the services, files, provisions and sudo steps whose enabled is false and
// stamps module onto what stays. Blocks without enabled keep their pointer.
func (t *Tree) prune(services []*serviceBlock, s *scopeSettings, module string) ([]*serviceBlock, error) {
	out := make([]*serviceBlock, 0, len(services))
	for _, sb := range services {
		if sb.EnabledRange != (hcl.Range{}) {
			on, err := evalEnabled(sb.Enabled, s)
			if err != nil {
				return nil, err
			}
			if !on {
				t.off().services[ServiceRef(module, sb.Toolchain, sb.Name)] = offRecord{what: fmt.Sprintf("service %q %q", sb.Toolchain, sb.Name), at: sb.EnabledRange}
				continue
			}
		}
		cp, err := t.pruneService(sb, s, module)
		if err != nil {
			return nil, err
		}
		if cp.module != module {
			if cp == sb {
				c := *sb
				cp = &c
			}
			cp.module = module
		}
		out = append(out, cp)
	}
	return out, nil
}

// pruneModule instantiates a module under its id: enabled applied, the id
// stamped on its services, and the package's toolchain as its pin when it
// has none of its own.
func (t *Tree) pruneModule(mb *moduleBlock, s *scopeSettings, id string, pkgToolchain *toolchainBlock) (*moduleBlock, error) {
	services, err := t.prune(mb.Services, s, id)
	if err != nil {
		return nil, err
	}
	cp := *mb
	cp.Name = id
	cp.Services = services
	if cp.Toolchain == nil {
		cp.Toolchain = pkgToolchain
	}
	return &cp, nil
}

func (t *Tree) pruneService(sb *serviceBlock, s *scopeSettings, module string) (*serviceBlock, error) {
	ref := ServiceRef(module, sb.Toolchain, sb.Name)
	var files []*fileBlock
	filesChanged := false
	for _, fb := range sb.Files {
		if fb.EnabledRange != (hcl.Range{}) {
			on, err := evalEnabled(fb.Enabled, s)
			if err != nil {
				return nil, err
			}
			if !on {
				filesChanged = true
				t.off().files[ref+"/"+fb.Name] = offRecord{what: fmt.Sprintf("file %q", fb.Name), at: fb.EnabledRange}
				t.disableNested(sb.file, sb.Body, "", "file", fb.Name)
				continue
			}
		}
		files = append(files, fb)
	}
	var provs []*provisionBlock
	provsChanged := false
	if sb.Runtime != nil {
		for _, pb := range sb.Runtime.Provision {
			if pb.EnabledRange != (hcl.Range{}) {
				on, err := evalEnabled(pb.Enabled, s)
				if err != nil {
					return nil, err
				}
				if !on {
					provsChanged = true
					t.off().provs[ref+"/"+pb.Name] = offRecord{what: fmt.Sprintf("provision %q", pb.Name), at: pb.EnabledRange}
					t.disableNested(sb.file, sb.Body, "runtime", "provision", pb.Name)
					continue
				}
			}
			provs = append(provs, pb)
		}
	}
	var sudos []*sudoBlock
	sudosChanged := false
	for _, sd := range sb.Sudo {
		if sd.EnabledRange != (hcl.Range{}) {
			on, err := evalEnabled(sd.Enabled, s)
			if err != nil {
				return nil, err
			}
			if !on {
				sudosChanged = true
				t.disableNested(sb.file, sb.Body, "", "sudo", sd.Name)
				continue
			}
		}
		sudos = append(sudos, sd)
	}
	if !filesChanged && !provsChanged && !sudosChanged {
		return sb, nil
	}
	cp := *sb
	if sudosChanged {
		cp.Sudo = sudos
	}
	if filesChanged {
		cp.Files = files
	}
	if provsChanged {
		rt := *sb.Runtime
		rt.Provision = provs
		cp.Runtime = &rt
	}
	return &cp, nil
}

// disableNested records the source range of a nested block, optionally
// inside a parent block, so static passes over the service body skip it.
func (t *Tree) disableNested(f *treeFile, body hcl.Body, parent, typ, label string) {
	if f == nil {
		return
	}
	sb, ok := body.(*hclsyntax.Body)
	if !ok {
		return
	}
	if parent != "" {
		for _, blk := range sb.Blocks {
			if blk.Type == parent {
				t.disableNested(f, blk.Body, "", typ, label)
			}
		}
		return
	}
	for _, blk := range sb.Blocks {
		if blk.Type == typ && len(blk.Labels) > 0 && blk.Labels[0] == label {
			f.disabled = append(f.disabled, blk.Range())
		}
	}
}

func (t *Tree) off() *offIndex {
	if t.offs == nil {
		t.offs = &offIndex{
			services: map[string]offRecord{},
			files:    map[string]offRecord{},
			provs:    map[string]offRecord{},
			links:    map[string]map[string]offRecord{},
		}
	}
	return t.offs
}

// checkGated reports a kept block that references something enabled
// switched off. Without this the reference would fail later as a bare
// "unsupported attribute" with no hint about the feature.
func (t *Tree) checkGated() error {
	if t.offs == nil || t.offs.empty() {
		return nil
	}
	services := slices.Clone(t.entryServices)
	for _, mb := range t.modules {
		services = append(services, mb.Services...)
	}
	for _, sb := range services {
		body, ok := sb.Body.(*hclsyntax.Body)
		if !ok {
			continue
		}
		ref := ServiceRef(sb.module, sb.Toolchain, sb.Name)
		var found error
		hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
			if found != nil || sb.file.isDisabled(n.Range()) {
				return nil
			}
			st, ok := n.(*hclsyntax.ScopeTraversalExpr)
			if !ok {
				return nil
			}
			if rec, hit := t.gatedTarget(st.Traversal, sb.module, ref); hit {
				found = fmt.Errorf("%s: references %s, which is switched off by enabled at %s; give this block the same enabled", st.SrcRange, rec.what, rec.at)
			}
			return nil
		})
		if found != nil {
			return found
		}
	}
	return nil
}

func (t *Tree) gatedTarget(trav hcl.Traversal, module, selfRef string) (offRecord, bool) {
	names := make([]string, 0, len(trav))
	names = append(names, trav.RootName())
	for _, step := range trav[1:] {
		name, ok := traverseAttrName(step)
		if !ok {
			break
		}
		names = append(names, name)
	}
	o := t.offs
	switch {
	case names[0] == "self" && len(names) >= 3 && names[1] == "file":
		rec, ok := o.files[selfRef+"/"+names[2]]
		return rec, ok
	case names[0] == "self" && len(names) >= 4 && names[1] == "runtime" && names[2] == "provision":
		rec, ok := o.provs[selfRef+"/"+names[3]]
		return rec, ok
	case names[0] == "service" && len(names) >= 3:
		rec, ok := o.services[ServiceRef(module, names[1], names[2])]
		return rec, ok
	case names[0] == "component" && len(names) >= 2:
		id := resolveModule(module, names[1])
		if rec, ok := t.offLink(module, id); ok && !t.moduleVisible(module, id) {
			return rec, true
		}
		if len(names) >= 5 && names[2] == "service" {
			rec, ok := o.services[ServiceRef(id, names[3], names[4])]
			return rec, ok
		}
	case names[0] == "package" && len(names) >= 2:
		if rec, ok := t.offLink(module, pkgScope(names[1])); ok && !t.packageVisible(module, names[1]) {
			return rec, true
		}
		if len(names) >= 7 && names[2] == "component" && names[4] == "service" {
			pkgName := t.resolvePackageRef(module, names[1])
			rec, ok := o.services[ServiceRef(pkgName+"/"+names[3], names[5], names[6])]
			return rec, ok
		}
	}
	return offRecord{}, false
}

// offLink finds a switched-off import of target in a module's
// scope or in the scope of the package it belongs to.
func (t *Tree) offLink(module, target string) (offRecord, bool) {
	if rec, ok := t.offs.links[module][target]; ok {
		return rec, true
	}
	if p, ok := packageOf(module); ok {
		rec, ok := t.offs.links[pkgScope(p)][target]
		return rec, ok
	}
	return offRecord{}, false
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
