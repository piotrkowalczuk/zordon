package alphasfile

import (
	"fmt"
	"regexp"
	"strings"
)

// DefaultModule is the module of every top-level service block: the flat
// namespace an Alphasfile had before modules existed. Its ids carry no
// module prefix, so pre-module manifests keep their exact identities.
const DefaultModule = ""

// ServiceRef is the canonical id of a service: `service.<tc>.<name>` in the
// default module, `component.<c>.service.<tc>.<name>` inside a module, and
// `package.<p>.component.<c>.service.<tc>.<name>` inside a package's module,
// whose module id is "<p>/<m>". It is the barrier entity prefix, the
// fs::service::bin handle and the MCP provision id root, so every producer
// of such a string goes through here.
func ServiceRef(module, toolchain, name string) string {
	if module == DefaultModule {
		return "service." + toolchain + "." + name
	}
	return modulePath(module) + ".service." + toolchain + "." + name
}

// modulePath is the HCL path of a module id: component.<c>, or
// package.<p>.component.<c> for a package's module.
func modulePath(module string) string {
	if p, m, ok := SplitPackageModule(module); ok {
		return "package." + strings.ReplaceAll(p, "/", ".package.") + ".component." + m
	}
	return "component." + module
}

// parseModulePath is the inverse of modulePath on the front of id: it
// returns the module id and what follows the module path, without its dot.
func parseModulePath(id string) (module, rest string, ok bool) {
	if after, found := strings.CutPrefix(id, "package."); found {
		p, after, found := strings.Cut(after, ".component.")
		if !found || p == "" {
			return "", "", false
		}
		pkgs := strings.Split(p, ".package.")
		for _, seg := range pkgs {
			if seg == "" || strings.Contains(seg, ".") {
				return "", "", false
			}
		}
		m, rest, found := strings.Cut(after, ".")
		if !found || m == "" {
			return "", "", false
		}
		return strings.Join(pkgs, "/") + "/" + m, rest, true
	}
	if after, found := strings.CutPrefix(id, "component."); found {
		m, rest, found := strings.Cut(after, ".")
		if !found || m == "" {
			return "", "", false
		}
		return m, rest, true
	}
	return "", "", false
}

// ProvisionRef is the canonical id of one provision step of a service.
func ProvisionRef(module, toolchain, name, step string) string {
	return ServiceRef(module, toolchain, name) + ".runtime.provision." + step
}

// ParseServiceRef splits a canonical id (optionally followed by more
// segments or an `@state` suffix) back into its service coordinates. rest
// is whatever followed the service name, without its leading dot.
func ParseServiceRef(id string) (module, toolchain, name, rest string, ok bool) {
	if at := strings.LastIndexByte(id, '@'); at >= 0 {
		id = id[:at]
	}
	if m, rest, found := parseModulePath(id); found {
		after, found := strings.CutPrefix(rest, "service.")
		if !found {
			return "", "", "", "", false
		}
		module, id = m, after
	} else if after, found := strings.CutPrefix(id, "service."); found {
		id = after
	} else {
		return "", "", "", "", false
	}
	parts := strings.SplitN(id, ".", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", "", false
	}
	if len(parts) == 3 {
		rest = parts[2]
	}
	return module, parts[0], parts[1], rest, true
}

// DisplayName is the user-facing service name: bare in the default module,
// `<module>/<name>` inside a module. It is what picks, `zordon status`,
// checkout dirs and worktree branches use.
func DisplayName(module, name string) string {
	if module == DefaultModule {
		return name
	}
	return module + "/" + name
}

// ShortName is DisplayName without the module of a package when the module
// is named like the package: <p>/<svc> for <p>/<p>/<svc>. Package and
// module names are unique across the stack, so it names one service.
func ShortName(module, name string) string {
	if p, m, ok := SplitPackageModule(module); ok {
		last := p
		if i := strings.LastIndexByte(p, '/'); i >= 0 {
			last = p[i+1:]
		}
		if m == last {
			return p + "/" + name
		}
	}
	return DisplayName(module, name)
}

// SplitPackageModule splits a package module id ("<pkg>/<comp>" or
// "<parent>/<pkg>/<comp>") into its package path and component name.
func SplitPackageModule(module string) (pkg, comp string, ok bool) {
	i := strings.LastIndexByte(module, '/')
	if i <= 0 || i == len(module)-1 {
		return "", "", false
	}
	return module[:i], module[i+1:], true
}

// PackageOf returns the package a module id belongs to: the part before the
// last '/' of <package>/<module>.
func PackageOf(module string) (string, bool) {
	p, _, ok := SplitPackageModule(module)
	return p, ok
}

// SplitDisplayName is the inverse of DisplayName.
func SplitDisplayName(display string) (module, name string) {
	if i := strings.LastIndexByte(display, '/'); i >= 0 {
		return display[:i], display[i+1:]
	}
	return DefaultModule, display
}

// ToolchainKey names one materialized toolchain pin: `<lang>` for the
// entrypoint's pin, `<module>/<lang>` for a module's own pin.
func ToolchainKey(module, lang string) string {
	if module == DefaultModule {
		return lang
	}
	return module + "/" + lang
}

// ToolchainRef is the barrier entity of a toolchain pin, shaped like the
// HCL path that reaches it: `toolchain.<lang>` for the entrypoint's pin,
// `component.<c>.toolchain.<lang>` for a module's own pin.
func ToolchainRef(module, lang string) string {
	if module == DefaultModule {
		return "toolchain." + lang
	}
	return modulePath(module) + ".toolchain." + lang
}

// ParseToolchainRef maps a toolchain barrier entity back to its toolchain
// key. The flat form passes its key through verbatim, since a pkg tool key
// such as `aqua:etcd-io/etcd` may itself contain '/'.
func ParseToolchainRef(entity string) (key string, ok bool) {
	if m, rest, found := parseModulePath(entity); found {
		lang, found := strings.CutPrefix(rest, "toolchain.")
		if !found || lang == "" {
			return "", false
		}
		return ToolchainKey(m, lang), true
	}
	key, found := strings.CutPrefix(entity, "toolchain.")
	if !found || key == "" {
		return "", false
	}
	return key, true
}

// ToolchainLang recovers the language label from a toolchain key.
func ToolchainLang(key string) string {
	if i := strings.LastIndexByte(key, '/'); i >= 0 {
		return key[i+1:]
	}
	return key
}

// annotateModules stamps every service block with the module it was
// declared in and validates identity: module names must be traversable
// HCL identifiers (they appear as `component.<name>` in expressions) declared
// once per file, and service names may not contain '/', the display-name
// separator between module and service.
func annotateModules(root *rootBlock) error {
	seen := map[string]*moduleBlock{}
	for _, mb := range root.Modules {
		if !moduleNameRe.MatchString(mb.Name) {
			return fmt.Errorf("%s: invalid component name %q: use letters, digits, '_' or '-' and start with a letter", mb.DefRange, mb.Name)
		}
		if prev, dup := seen[mb.Name]; dup {
			return fmt.Errorf("duplicate component %q: declared at %s and %s", mb.Name, prev.DefRange, mb.DefRange)
		}
		seen[mb.Name] = mb
		for _, sb := range mb.Services {
			sb.module = mb.Name
		}
	}
	for _, sb := range root.Services {
		if mb, clash := seen[sb.Name]; clash {
			return fmt.Errorf("%s: component %q has the same name as the top-level service declared at %s; both would own <state>/{bin,src,etc,var}/%s and the git branch zordon/<ws>/%s, so rename one of them", mb.DefRange, mb.Name, sb.DefRange, sb.Name, sb.Name)
		}
	}
	services := root.allServices()
	for _, pb := range root.Packages {
		if !moduleNameRe.MatchString(pb.Name) {
			return fmt.Errorf("%s: invalid package name %q: use letters, digits, '_' or '-' and start with a letter", pb.DefRange, pb.Name)
		}
		inPkg := map[string]*moduleBlock{}
		for _, mb := range pb.Modules {
			if !moduleNameRe.MatchString(mb.Name) {
				return fmt.Errorf("%s: invalid component name %q: use letters, digits, '_' or '-' and start with a letter", mb.DefRange, mb.Name)
			}
			if prev, dup := inPkg[mb.Name]; dup {
				return fmt.Errorf("duplicate component %q in package %q: declared at %s and %s", mb.Name, pb.Name, prev.DefRange, mb.DefRange)
			}
			inPkg[mb.Name] = mb
			for _, sb := range mb.Services {
				sb.module = mb.Name
			}
			services = append(services, mb.Services...)
		}
	}
	for _, sb := range services {
		if strings.Contains(sb.Name, "/") {
			return fmt.Errorf("%s: invalid service name %q: '/' separates a component from a service name; declare the service inside a component block instead", sb.DefRange, sb.Name)
		}
		if !identNameRe.MatchString(sb.Name) {
			return fmt.Errorf("%s: invalid service name %q: use letters, digits, '_' or '-' and start with a letter or digit", sb.DefRange, sb.Name)
		}
		for _, fb := range sb.Files {
			if !identNameRe.MatchString(fb.Name) {
				return fmt.Errorf("%s: service %q: invalid file name %q: use letters, digits, '_' or '-' and start with a letter or digit", sb.DefRange, sb.Name, fb.Name)
			}
		}
		if sb.Runtime != nil {
			for _, pb := range sb.Runtime.Provision {
				if !identNameRe.MatchString(pb.Name) {
					return fmt.Errorf("%s: service %q: invalid provision name %q: use letters, digits, '_' or '-' and start with a letter or digit", sb.DefRange, sb.Name, pb.Name)
				}
			}
		}
	}
	if root.Workspace != nil {
		for _, fb := range root.Workspace.Files {
			if !identNameRe.MatchString(fb.Name) {
				return fmt.Errorf("%s: invalid workspace file name %q: use letters, digits, '_' or '-' and start with a letter or digit", root.Workspace.DefRange, fb.Name)
			}
		}
	}
	for _, wf := range root.WorkspaceFragments {
		for _, fb := range wf.Files {
			if !identNameRe.MatchString(fb.Name) {
				return fmt.Errorf("%s: workspace_fragment %q: invalid file name %q: use letters, digits, '_' or '-' and start with a letter or digit", wf.DefRange, wf.Name, fb.Name)
			}
		}
	}
	return nil
}

var (
	moduleNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	identNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)
