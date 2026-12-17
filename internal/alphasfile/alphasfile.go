// Package alphasfile parses an Alphasfile (HCL2) into a serializable set of
// service definitions consumed by zordon and alpha.
//
// The runtime side (process spawn, install, etc.) lives elsewhere; here we
// only own the wire-stable data model plus the eval pipeline that resolves
// dynamic expressions (cross-service references, helpers like net.pickport)
// into concrete values before the data is shipped to alpha.
package alphasfile

import (
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/probe"
	"github.com/piotrkowalczuk/zordon/internal/zenv"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
	"github.com/piotrkowalczuk/zordon/internal/zhttp"
)

const (
	ToolchainGo   = "go"
	ToolchainRust = "rust"
	ToolchainRuby = "ruby"
	// ToolchainNode is "nodejs" — same label for the service block and
	// the toolchain sub-block (1:1). The mise tool name is "node", which
	// the install path uses directly; this constant is the zordon-side
	// identifier (block label + service label).
	ToolchainNode = "nodejs"
	// ToolchainJava is "java": a JVM service (Maven/Gradle) with no
	// single-binary artifact — like nodejs it builds into the checkout
	// (target/*.jar or build/libs/*.jar) and runs via an interpreter
	// (`java -jar`). The mise tool name is "java" (identity), and mise's
	// java plugin exports JAVA_HOME. The default build uses the project's
	// committed Maven/Gradle wrapper (./mvnw / ./gradlew); the run command
	// is inferred from the produced jar.
	ToolchainJava = "java"
	// ToolchainPkg is "pkg": a native package (redis/postgres/etcd/…)
	// installed via mise and run as a normal supervised process. Unlike
	// the language toolchains it has no source build — `package` is a
	// registry coordinate (a mise tool ref) and `runtime.cmd` is the run
	// command. Lives in the same per-service mise-materialization path as
	// the language toolchains, so tommy/pgid/registry supervise it like
	// any other child process.
	ToolchainPkg = "pkg"
)

// --- wire-stable types (JSON over the control socket) ---------------------

type LogConfig struct {
	Format string `json:"format,omitempty"`
	Filter string `json:"filter,omitempty"`
	// TTY overrides the toolchain-derived "give the child a PTY?" choice.
	// nil = use default for the toolchain (currently only ruby = true).
	// Use a PTY when the runtime block-buffers stdout under a pipe (Ruby)
	// and you want live log lines to flow without source-code changes.
	// The cost is one PTY per service plus a few µs/line for line discipline.
	TTY *bool `json:"tty,omitempty"`
}

// ArgOptions is the argv-formatting policy for a service's arguments — how
// each argument group is rendered into flags (renderFlags), whether via the
// no-cmd auto-append (Service.Flags) or tpl::render::flags in runtime.cmd.
// nil pointers fall back to the Go-flag defaults (prefix "-", separator "=").
type ArgOptions struct {
	// Prefix: "-" (default) | "--" | "/" | "+" | "" — the dash style.
	Prefix *string `json:"prefix,omitempty"`
	// Separator: "=" (default) | " " | ":" | "" — between flag and value.
	// " " emits two argv elements; anything else glues into one.
	Separator *string `json:"separator,omitempty"`
}

type RuntimeConfig struct {
	Name  string         `json:"name"`
	Color string         `json:"color,omitempty"`
	Log   *LogConfig     `json:"log,omitempty"`
	Vars  map[string]any `json:"vars,omitempty"`
	// Arguments is the resolved `arguments { values = {…} }`: named groups,
	// each a flag→value map. self.arguments.values.<group>.<key> reaches a
	// value; tpl::render::flags("<group>") renders one group into argv.
	Arguments map[string]map[string]any `json:"arguments,omitempty"`
	Options   *ArgOptions               `json:"options,omitempty"` // `arguments { options {…} }` — argv formatting policy
	Env       zenv.EnvironmentVariables `json:"env,omitempty"`     // explicit env (overrides dotenv)
	// Phase-scoped env. BuildEnv is injected only while zordon builds the
	// service (go build / cargo install / bundle); RunEnv only into the
	// running process; AgentEnv is an override layer applied on top (for
	// build and run) when alpha was configured with --agent — lets an AI
	// caller e.g. turn down log verbosity without touching the Alphasfile.
	BuildEnv zenv.EnvironmentVariables `json:"build_env,omitempty"`
	RunEnv   zenv.EnvironmentVariables `json:"run_env,omitempty"`
	AgentEnv zenv.EnvironmentVariables `json:"agent_env,omitempty"`
	Dotenv   []string                  `json:"dotenv,omitempty"` // paths to .env files loaded before Env (in order)
	Command  []string                  `json:"command,omitempty"`
	// After holds runtime-level barrier refs. alpha's per-service
	// bringup goroutine selects on each before starting cmd; with no
	// entries the service starts in parallel with everything else.
	// Same canonical-string grammar as ProvisionStep.After.
	After     []string         `json:"after,omitempty"`
	Sudo      []*SudoStep      `json:"sudo,omitempty"`
	Provision []*ProvisionStep `json:"provision,omitempty"`
	Files     []*File          `json:"files,omitempty"`
	Dir       string           `json:"dir,omitempty"`      // service working dir = <checkout>/<exe> (= fs::exe / self.dir)
	Checkout  string           `json:"checkout,omitempty"` // checkout root (= fs::src); the `git worktree add` target
	BinDir    string           `json:"bin_dir,omitempty"`  // per-invocation build output (= fs::bin)
	EtcDir    string           `json:"etc_dir,omitempty"`  // persistent per-service config dir (= fs::etc)
	VarDir    string           `json:"var_dir,omitempty"`  // persistent per-service state dir (= fs::var)
	Print     string           `json:"print,omitempty"`    // extra `zordon status` line (resolved)
	Readiness *probe.Probe     `json:"readiness,omitempty"`
}

// Package is the unified, toolchain-tagged source/build manifest. A
// service's primary is Git (a zordon-owned bare clone), Src (a user-owned
// local checkout), both (the checkout while it is there, git while it is
// not; SrcMissing says which), or Install (rust crate from a registry /
// go module). Build overrides the per-toolchain default.
type Package struct {
	Toolchain string `json:"toolchain"` // go|rust|ruby
	Git       string `json:"git,omitempty"`
	Src       string `json:"src,omitempty"` // Relates to the local checkout path
	// SrcMissing is the src{path} that was not there when git{} stood in
	// for it; empty otherwise.
	SrcMissing string `json:"src_missing,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Tag        string `json:"tag,omitempty"`
	Rev        string `json:"rev,omitempty"`
	// Locked is the commit zordon.lock holds for a git source that follows
	// a branch, or the default branch when it names none. A checkout that
	// was not picked is cloned at it rather than at the moving ref, so the
	// code changes only when the lock does. Empty for a source pinned by tag
	// or rev, and for every other primary.
	Locked string `json:"locked,omitempty"`
	// Use-only: install a dependency instead of giving it a workspace.
	// Install is the resolved coordinate — Go: `pkg@version` for
	// `go install`; Rust: the crate name for `cargo install`. Features is
	// Rust-only. Mutually exclusive with git/src.
	Install   string     `json:"install,omitempty"`
	Version   string     `json:"version,omitempty"`  // rust use-only: cargo install --version
	Index     string     `json:"index,omitempty"`    // rust use-only: cargo install --index
	Registry  string     `json:"registry,omitempty"` // rust use-only: cargo install --registry
	Features  []string   `json:"features,omitempty"`
	Exe       string     `json:"exe,omitempty"`       // relative subdir within git/src where the build target lives ("" = project root)
	Bin       string     `json:"bin,omitempty"`       // rust: cargo --bin target (multi-bin crates)
	BuildCmd  []string   `json:"build_cmd,omitempty"` // explicit build argv (from build{cmd}); empty ⇒ toolchain default
	Cmd       string     `json:"cmd,omitempty"`       // Explicit execution argv if needed
	Workspace *Workspace `json:"workspace,omitempty"`
	// InPlace: a present src{path} in the "main" workspace, with or without
	// git{} beside it — build/run from src as-is, no git worktree add, no
	// HEAD reset (the edit→start loop).
	InPlace bool `json:"in_place,omitempty"`
	// Editable: this (workspace, service) was picked at `workspace create` /
	// `workspace service add`, so it gets its own editable git worktree on a
	// per-workspace branch (zordon/<ws>/<svc>) — the IDE-ergonomics case. A
	// git-source service that was NOT picked is third-party code with no such
	// benefit: alpha materializes it with a plain `git clone` at its ref, no
	// branch, no worktree registration (so nested/parallel checkouts of the
	// same service never collide, issue #73). Always false in "main" (nothing
	// is picked there) and for InPlace services.
	Editable bool `json:"editable,omitempty"`
	// WorkspaceBranch is the branch an Editable checkout lives on, rendered
	// from the top-level `workspace { branch }` template. Resolved once at
	// eval so alpha and `zordon status` read a concrete value rather than
	// each re-deriving the naming scheme.
	WorkspaceBranch string `json:"workspace_branch,omitempty"`
}

type Workspace struct {
	Sparse []string `json:"sparse,omitempty"`
}

type Service struct {
	Toolchain string `json:"toolchain"`
	// Module is the declaring module block's name; empty for a top-level
	// service (DefaultModule). Runtime.Name stays the bare label; Name()
	// and ID() derive the qualified forms.
	Module string `json:"module,omitempty"`
	// ToolchainKey is the materialized pin this service runs under: its
	// module's own `toolchain {}` when declared, else the entrypoint's.
	// Empty when the language is not pinned at all.
	ToolchainKey string         `json:"toolchain_key,omitempty"`
	Runtime      *RuntimeConfig `json:"runtime"`
	Package      *Package       `json:"package,omitempty"`
	// Pkg is set instead of Package for `pkg` services: a mise coordinate
	// with no source build. Mutually exclusive with Package.
	Pkg      *PkgSpec        `json:"pkg,omitempty"`
	Debugger *DebuggerConfig `json:"debugger,omitempty"`
	Agent    *ServiceAgent   `json:"agent,omitempty"`
	Ports    []int           `json:"ports,omitempty"`
	// Confined marks a service declared inside a remote-fetched package
	// checkout; alpha narrows its file{} write roots to its own anchors.
	Confined bool `json:"confined,omitempty"`
}

// PkgSpec is the resolved mise coordinate for a `pkg` service. Name is
// the mise tool ref, optionally backend-qualified (e.g. "redis" or
// "aqua:etcd-io/etcd"); Version pins it. alpha materializes it via
// `mise install <Name>@<Version>` and runs Runtime.Command under the
// package's mise env — there is no source build.
type PkgSpec struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ServiceAgent struct {
	// Keyed by feature name so `service.X.agent.mcp.<feature>.<field>`
	// lookups don't need positional indexing.
	MCP map[string]*AgentMCPFeature `json:"mcp,omitempty"`
}

type DebuggerConfig struct {
	Enabled bool `json:"enabled"`
	// Port: 0 from this struct means "picked by the eval pass" — alpha
	// always sees a concrete number.
	Port          int  `json:"port"`
	WaitForClient bool `json:"wait_for_client,omitempty"`
	Log           bool `json:"log,omitempty"`
	MCP           bool `json:"mcp,omitempty"`
	WrapRuntime   bool `json:"wrap_runtime,omitempty"`
}

type AgentMCPFeature struct {
	Name    string `json:"name"`
	Bridge  string `json:"bridge"`
	Address string `json:"address,omitempty"`
}

// ServiceMeta is the static, eval-free view of a service: identity plus its
// source primary. `zordon workspace` uses it to materialize checkouts
// without resolving the dynamic graph (no Invocation / parent context /
// pickport needed just to `git worktree add`).
type ServiceMeta struct {
	Name      string // DisplayName: `<module>/<name>` inside a module
	Module    string
	Toolchain string
	Package   *Package
}

// Ref is the default revision for this service's workspace (Branch, then
// Tag, then Rev; empty = primary HEAD).
func (m *ServiceMeta) Ref() string {
	switch {
	case m.Package == nil:
		return ""
	case m.Package.Branch != "":
		return m.Package.Branch
	case m.Package.Tag != "":
		return m.Package.Tag
	case m.Package.Rev != "":
		return m.Package.Rev
	}
	return ""
}

// Workspaceable reports whether this service has a git/src primary.
func (m *ServiceMeta) Workspaceable() bool {
	return m.Package != nil && (m.Package.Git != "" || m.Package.Src != "")
}

// ParseServices does a parse-only decode of an Alphasfile: it returns each
// service's identity and source primary without evaluating any expression
// (vars / arguments / files / readiness / sudo are ignored). Pure, needs no
// Invocation — the entry point for `zordon workspace`.
func ParseServices(path string) ([]*ServiceMeta, error) {
	return ParseServicesWith(path, LoadOptions{})
}

// ParseServicesWith is ParseServices with load options, so imports resolve
// the same way they do for the rest of a command.
func ParseServicesWith(path string, opts LoadOptions) ([]*ServiceMeta, error) {
	tree, err := LoadTreeWith(path, opts)
	if err != nil {
		return nil, err
	}
	return ParseServicesFromTree(tree)
}

// ParseServicesFromTree extracts ServiceMeta records from an already-loaded
// Tree without re-reading disk or re-resolving imports.
func ParseServicesFromTree(tree *Tree) ([]*ServiceMeta, error) {
	if tree == nil {
		panic("alphasfile: ParseServicesFromTree requires a non-nil tree")
	}
	blocks := tree.merged().allServices()
	out := make([]*ServiceMeta, 0, len(blocks))
	for _, sb := range blocks {
		if !identNameRe.MatchString(sb.Name) {
			return nil, fmt.Errorf("%s: invalid service name %q: use letters, digits, '_' or '-' and start with a letter or digit", sb.DefRange, sb.Name)
		}
		base := sb.file.dir // relative src anchor = the declaring file's dir
		display := DisplayName(sb.module, sb.Name)
		remote := isRemoteConfined(sb.file)
		pkg := &Package{Toolchain: sb.Toolchain}
		srcPath := ""
		if sb.Src != nil {
			p, err := evalStaticSrcPath(sb.Src, remote)
			if err != nil {
				return nil, fmt.Errorf("service %q: %w", sb.Name, err)
			}
			srcPath = p
		}
		if sb.Crate != nil && (sb.Git != nil || srcPath != "") {
			return nil, fmt.Errorf("service %q: crate {} cannot coexist with src{path}/git", sb.Name)
		}
		if sb.Git != nil {
			pkg.Git = strings.TrimSpace(sb.Git.URL)
			pkg.Branch = sb.Git.Branch
			pkg.Tag = sb.Git.Tag
			pkg.Rev = sb.Git.Rev
		}
		if sb.Src != nil {
			if remote {
				if srcPath != "" {
					resolved, err := resolveConfinedPath(sb.file, srcPath, "src.path", false)
					if err != nil {
						return nil, fmt.Errorf("service %q: %w", display, err)
					}
					pkg.Src = resolved
				}
				if err := checkConfinedExe(sb.file, pkg.Src, sb.Src.Exe, pkg.Src != ""); err != nil {
					return nil, fmt.Errorf("service %q: %w", display, err)
				}
			} else {
				pkg.Src = resolveSrcDir(base, srcPath)
			}
			pkg.Exe = sb.Src.Exe
			if pkg.Git != "" && pkg.Src != "" {
				ok, err := localSrcDirExists(pkg.Src)
				if err != nil {
					return nil, fmt.Errorf("service %q: src.path %q: %w", display, pkg.Src, err)
				}
				if !ok {
					pkg.SrcMissing, pkg.Src = pkg.Src, ""
				}
			}
		}
		if sb.Crate != nil {
			install, err := validateInstallSpec(sb.Crate.Name, "crate.name")
			if err != nil {
				return nil, fmt.Errorf("service %q: %w", display, err)
			}
			pkg.Install = install
		}
		if sb.Workspace != nil && len(sb.Workspace.Sparse) > 0 {
			sparse, err := zgit.ParseSparse(sb.Workspace.Sparse)
			if err != nil {
				return nil, fmt.Errorf("service %q: workspace.sparse: %w", display, err)
			}
			pkg.Workspace = &Workspace{Sparse: sparse.Paths()}
		}
		out = append(out, &ServiceMeta{Name: display, Module: sb.module, Toolchain: sb.Toolchain, Package: pkg})
	}
	return out, nil
}

// allServices lists every service block, top-level first then module by
// module in declaration order. This is the one evaluation order.
func (rb *rootBlock) allServices() []*serviceBlock {
	out := append([]*serviceBlock(nil), rb.Services...)
	for _, mb := range rb.Modules {
		out = append(out, mb.Services...)
	}
	return out
}

// allImports is every import block of the file: the top level's, then each
// module's.
func (rb *rootBlock) allImports() []*importBlock {
	out := append([]*importBlock(nil), rb.Imports...)
	for _, mb := range rb.Modules {
		out = append(out, mb.Imports...)
	}
	for _, pb := range rb.Packages {
		out = append(out, pb.Imports...)
		for _, mb := range pb.Modules {
			out = append(out, mb.Imports...)
		}
	}
	return out
}

// fileRequires is the file's own require blocks: the top level's, or the
// package block's in a package's file.
func (rb *rootBlock) fileRequires() []*requireBlock {
	out := append([]*requireBlock(nil), rb.Requires...)
	for _, pb := range rb.Packages {
		out = append(out, pb.Requires...)
	}
	return out
}

// resolveSrcDir turns a `src` value into an absolute path: ~ expands to
// $HOME; absolute stays; relative resolves against base (the Alphasfile's
// directory). Empty stays empty.
func resolveSrcDir(base, dir string) string {
	if dir == "" {
		return ""
	}
	if strings.HasPrefix(dir, "~/") {
		if home, err := zenv.UserHomeDir(); err == nil {
			return filepath.Join(home, dir[2:])
		}
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Clean(filepath.Join(base, dir))
}

func (s *Service) Name() string {
	if s.Runtime != nil {
		return DisplayName(s.Module, s.Runtime.Name)
	}
	return ""
}

// ShortName is Name shortened as ShortName does.
func (s *Service) ShortName() string {
	if s.Runtime != nil {
		return ShortName(s.Module, s.Runtime.Name)
	}
	return ""
}

// ID is the canonical service id (see ServiceRef).
func (s *Service) ID() string {
	if s.Runtime == nil {
		return ""
	}
	return ServiceRef(s.Module, s.Toolchain, s.Runtime.Name)
}

// Ref returns the default revision for git worktree add: Branch wins, then
// Tag, then Rev. Empty = primary HEAD.
func (s *Service) Ref() string {
	if s.Package == nil {
		return ""
	}
	switch {
	case s.Package.Branch != "":
		return s.Package.Branch
	case s.Package.Tag != "":
		return s.Package.Tag
	case s.Package.Rev != "":
		return s.Package.Rev
	}
	return ""
}

// Workspaceable reports whether the service has a git/src primary (so it can
// get a per-invocation checkout). Crate services don't (cargo install).
func (s *Service) Workspaceable() bool {
	return s.Package != nil && !s.UseOnly() &&
		(s.Package.Git != "" || s.Package.Src != "")
}

// UseOnly reports a use-only service: installed (go/cargo install) into
// fs::bin, no workspace, not editable.
func (s *Service) UseOnly() bool {
	return s.Package != nil && s.Package.Install != ""
}

// Buildable reports whether zordon produces this service's binary itself
// (a checkout build, or a use-only install). Every service must be
// buildable — there is no "use a prebuilt $PATH binary" path.
func (s *Service) Buildable() bool {
	return s.Workspaceable() || s.UseOnly()
}

// BuildCmd returns the explicit build argv (from `build { cmd = [...] }`),
// or nil for the toolchain default.
func (s *Service) BuildCmd() []string {
	if s.Package == nil {
		return nil
	}
	return s.Package.BuildCmd
}

// toolchainDefaults holds the per-toolchain answers to "what should this
// field be when the user didn't say?". One place to look when adding a new
// toolchain; one place to look when answering "why did my service get X?".
//
// Resolved during eval, baked into the wire-stable *Service so alpha never
// needs to know about toolchain identities — it just reads the resolved
// fields. Add new defaults here as they appear (env nudges for python,
// readiness defaults, etc.).
type toolchainDefaults struct {
	// TTY: hand the child a PTY for stdout so it line-buffers naturally.
	//   - go:     false (os.Stdout writes through to write(2))
	//   - rust:   false (println! uses LineWriter, flushes on '\n')
	//   - ruby:   true  (STDOUT.sync defaults to false on pipes — startup
	//                    logs would stay buffered until process exit)
	//   - nodejs: true  (process.stdout switches to block-buffered when
	//                    piped; same startup-log-buffering pitfall as Ruby)
	TTY bool
}

var toolchainDefaultsFor = map[string]toolchainDefaults{
	ToolchainGo:   {TTY: false},
	ToolchainRust: {TTY: false},
	ToolchainRuby: {TTY: true},
	ToolchainNode: {TTY: true},
	// java: JVM System.out and logback's ConsoleAppender flush per line
	// under a pipe, so startup logs flow without a PTY (like go/rust).
	ToolchainJava: {TTY: false},
	// pkg: the package binary (redis-server / postgres / …) writes
	// startup logs line-by-line to stderr; no PTY needed.
	ToolchainPkg: {TTY: false},
}

// renderFlags turns one argument group (flag name → value) into argv tokens.
// Prefix/separator follow opts (defaults "-" / "="); Ruby always separates
// flag and value by space. A " " separator emits two argv elements; any
// other separator glues prefix+flag+sep+value into one. Keys are sorted so
// the argv is deterministic.
func renderFlags(group map[string]any, opts *ArgOptions, toolchain string) []string {
	prefix, sep := "-", "="
	if opts != nil {
		if opts.Prefix != nil {
			prefix = *opts.Prefix
		}
		if opts.Separator != nil {
			sep = *opts.Separator
		}
	}
	if toolchain == ToolchainRuby {
		sep = " "
	}
	keys := make([]string, 0, len(group))
	for k := range group {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, 2*len(keys))
	for _, flag := range keys {
		value := group[flag]
		if sep == " " {
			out = append(out, prefix+flag, fmt.Sprintf("%v", value))
		} else {
			out = append(out, fmt.Sprintf("%s%s%s%v", prefix, flag, sep, value))
		}
	}
	return out
}

// Flags is the auto-append argv for a service with no explicit runtime.cmd:
// every argument group, rendered (renderFlags) and concatenated in
// group-name order. When runtime.cmd is set the caller places groups itself
// via tpl::render::flags and this is not used.
func (s *Service) Flags() []string {
	if s.Runtime == nil {
		return nil
	}
	names := make([]string, 0, len(s.Runtime.Arguments))
	for n := range s.Runtime.Arguments {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, n := range names {
		out = append(out, renderFlags(s.Runtime.Arguments[n], s.Runtime.Options, s.Toolchain)...)
	}
	return out
}

// File is a generated file written by alpha at Configure time and unlinked
// on shutdown. Path and Body are already-resolved concrete strings.
type File struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Body string `json:"body"`
}

// SudoStep is one resolved idempotent privileged hook. Check/Apply/Verify
// are concrete shell snippets. zordon runs Check unprivileged; if it exits
// non-zero (or is empty) it runs Apply via sudo, then optional Verify
// unprivileged.
type SudoStep struct {
	Name   string `json:"name"`
	Check  string `json:"check,omitempty"`
	Apply  string `json:"apply"`
	Verify string `json:"verify,omitempty"`
}

// ProvisionStep is one declared bringup-time action attached to a
// service's runtime. Same shape as sudo (check/cmd/verify) plus a
// per-step env overlay and an `after` dependency list. Provisions run
// during bringup after the parent service becomes ready (implicit dep),
// so bringup isn't reported complete until they've all finished.
//
// after entries name what this step depends on; alpha resolves them at
// runtime against the live service set:
//
//	"<name>"                                local provision in the same service
//	"service.<tc>.<svc>.ready"              wait for another service ready
//	"service.<tc>.<svc>.provision.<name>"   wait for another provision
//
// ProvisionArg is one declared input of a provision. Type drives the MCP tool
// field's JSON-schema type and the coercion alpha applies to the supplied
// value; Default (a concrete value resolved at eval) is used when the caller
// omits it; a Required argument with no value is an invocation error.
type ProvisionArg struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"` // string|number|bool (default string)
	Required    bool   `json:"required,omitempty"`
	Default     any    `json:"default,omitempty"`
	Description string `json:"description,omitempty"`
}

type ProvisionStep struct {
	Name string `json:"name"`
	// Description is the author's free-text summary of what this provision
	// does. Optional; surfaced as the MCP tool description (see `zordon mcp`)
	// so an agent listing provisions sees intent, not just the shell snippet.
	Description string `json:"description,omitempty"`
	// Arguments are typed inputs supplied at invocation time (e.g. via an MCP
	// tool call), declared with `argument "<name>" { ... }`. Referenced in the
	// snippets as `${self.runtime.provision.<name>.arguments.<arg>}`; at
	// configure each such reference resolves to a placeholder, substituted by
	// alpha at invoke. A provision with arguments must be latent.
	Arguments []*ProvisionArg `json:"arguments,omitempty"`
	Check     string          `json:"check,omitempty"`
	Cmd       string          `json:"cmd"`
	Verify    string          `json:"verify,omitempty"`
	// Clean is the teardown snippet `zordon clean` runs (stack stopped) to
	// undo this provision's side effects. Always the provision's own snippet
	// — never inherited from a CmdRef template, since the teardown reflects
	// what THIS provision did with its own env. Empty ⇒ nothing to clean.
	Clean string                    `json:"clean,omitempty"`
	Env   zenv.EnvironmentVariables `json:"env,omitempty"`
	// After holds the resolved barrier refs ("service.go.db@ready",
	// "service.go.api.runtime.provision.create-tables@success", ...).
	// alpha parses these at bringup and selects on (target, terminal-
	// failure) pairs to keep waiters deadlock-free.
	After []string `json:"after,omitempty"`
	// Detached: when true, bringup completion (EventDone) doesn't wait
	// for this provision to finish. Useful for warmups / notifications
	// that shouldn't block declaring the stack "up". Detached failures
	// don't trigger failfast (you opted out of synchronous coupling).
	Detached bool `json:"detached,omitempty"`
	// Latent: provision declared with `after = never`. It is registered
	// (its barrier resolves, and it can be used as a CmdRef template) but
	// NOT auto-run at bringup. A latent provision is a reusable action a
	// service exposes for *other* services to invoke for themselves —
	// e.g. a kafka service declares `create-topic` once; each consumer
	// invokes it with its own TOPIC. Mutually exclusive with After refs.
	Latent bool `json:"latent,omitempty"`
	// CmdRef, when set, means this provision has no inline cmd of its
	// own: it runs another (latent) provision's resolved check/cmd/
	// verify snippets, but under THIS provision's barrier and with THIS
	// step's env overlay (layered on the invoking service's env). Value
	// is the canonical target ID
	// "service.<tc>.<svc>.runtime.provision.<name>". The snippet is the
	// provider's (resolved at the provider's eval time); parameterization
	// flows through env the snippet reads at runtime (e.g. ${TOPIC}).
	// Note: the snippet runs in the *invoking* service's cwd.
	CmdRef string `json:"cmd_ref,omitempty"`
}

type Alphasfile struct {
	// CfgHash is the manifest identity (sha8 of Alphasfile bytes + resolved
	// parent ctx) — the value cfg::hash() returns. Carried on the resolved
	// result, not on the Invocation (which is pure directory facts).
	CfgHash string   `json:"cfg_hash,omitempty"`
	Dotenv  []string `json:"dotenv,omitempty"` // file-level .env files, applied under every service's env (in order)
	// Env is the file-level inline env overlay applied under every
	// service's own env — the dotenv-less way to set a global variable.
	// Layered above the file-level Dotenv (inline wins over file, as it
	// does per-service) but below each service's own dotenv/env (a
	// service's explicit config always wins over a global default).
	// Federation merges parent ∪ child with the child winning on
	// collision, the same direction toolchain env merges.
	Env      zenv.EnvironmentVariables `json:"env,omitempty"`
	Services []*Service                `json:"services,omitempty"`
	// Toolchain pins the version+env of each language toolchain
	// alpha materializes via mise. Keyed by the same string as
	// service.Toolchain (`go`, `rust`, `ruby`). Federation children
	// inherit from parents; the resolver merges down the chain with
	// child overriding on collision. Empty/absent = use whatever
	// `go`/`cargo`/`bundle` is on PATH (status quo, no mise).
	Toolchain map[string]*ToolchainConfig `json:"toolchain,omitempty"`
	// SysEnv is the closed-world whitelist of OS env vars that pass
	// through from alpha's parent shell into every spawned service /
	// build / provision. Default-deny: anything not in this list is
	// stripped. Federation merges parent ∪ child (no widening that
	// would silently expose more of the host than each level chose).
	//
	// Why default-deny: an interactive shell with a version manager
	// activated exports per-language path vars (RUBYLIB / GEM_HOME /
	// BUNDLE_* / PYTHONPATH / CARGO_HOME / ...) pointing at the user's
	// tool world. Those override mise's PATH ordering, so a service
	// "pinned" via toolchain{} silently loads its tooling from the
	// shell's install — or mixes interpreters from incompatible
	// installs. Whitelisting forces the user to declare exactly what
	// the spawn is allowed to inherit.
	SysEnv []string `json:"sysenv,omitempty"`
}

// ToolchainConfig declares the version a particular language toolchain
// should be pinned to, the tools to install into that pinned version
// (each version has its OWN tool world — a tool installed for one
// patch is not visible to another), and an env overlay applied to
// every service of this toolchain (and its provisions).
type ToolchainConfig struct {
	Version string `json:"version"`
	// Tools is a name→version map of language-native tools alpha
	// ensures are installed under the pinned interpreter before any
	// service starts. "Tool" rather than "package" because these are
	// auxiliary binaries used by the toolchain (bundler, dlv, cargo-
	// watch), not library deps of the user's code. The install command
	// is language-specific:
	//   ruby   → `gem install <name> --version <ver> --no-document`
	//   python → `pip install <name>==<ver>`
	//   rust   → `cargo install <name> --version <ver> --locked`
	//   go     → `go install <name>@<ver>`
	// All run through `mise exec <lang>@<version> -- ...` so they
	// land in the right version's tool world.
	Tools map[string]string         `json:"tools,omitempty"`
	Env   zenv.EnvironmentVariables `json:"env,omitempty"`
}

func (af *Alphasfile) All() []*Service { return af.Services }

// AllFiles flattens every service's generated files into one list (the order
// services were resolved). Used by alpha to materialize / clean up.
func (af *Alphasfile) AllFiles() []*File {
	var out []*File
	for _, s := range af.Services {
		if s.Runtime != nil {
			out = append(out, s.Runtime.Files...)
		}
	}
	return out
}

// --- HCL2 intermediate (parser-internal) ----------------------------------

type rootBlock struct {
	Dotenv    hcl.Expression  `hcl:"dotenv,optional"` // file-level .env applied to every service
	Env       hcl.Expression  `hcl:"env,optional"`    // file-level inline env applied to every service
	SysEnv    hcl.Expression  `hcl:"sysenv,optional"` // closed-world whitelist of inherited OS env vars
	Services  []*serviceBlock `hcl:"service,block"`
	Toolchain *toolchainBlock `hcl:"toolchain,block"`
	// Workspace is how to prepare a workspace DIRECTORY (generated files,
	// branch naming) — not to be confused with serviceBlock.Workspace, which
	// is how to cut one service's checkout.
	Workspace *workspaceRootBlock `hcl:"workspace,block"`
	Modules   []*moduleBlock      `hcl:"component,block"`
	Imports   []*importBlock      `hcl:"import,block"`
	// Requires pin the repositories remote imports name, for a file that is
	// its own module; under a zordon.mod they belong there.
	Requires []*requireBlock `hcl:"require,block"`
	// Packages is set only in a module's file, which may hold one package block
	// and/or one named workspace block and nothing else.
	Packages []*packageBlock `hcl:"package,block"`
	// NamedWorkspaces holds top-level labeled `workspace "<name>" {}` blocks
	// (decoded after rewriting 1-label `workspace` blocks in decodeFile).
	NamedWorkspaces []*namedWorkspaceBlock `hcl:"workspace_named,block"`

	// gohcl synthesizes a null expression for an absent optional
	// attribute, so presence is read off the attribute's range.
	DotenvRange hcl.Range `hcl:"dotenv,attr_range"`
	EnvRange    hcl.Range `hcl:"env,attr_range"`
	SysEnvRange hcl.Range `hcl:"sysenv,attr_range"`

	// parts are the Alphasfile.<name> files joined to this one that set
	// env, dotenv or sysenv; see levelParts.
	parts []*rootBlock
}

// importBlock pulls a package into the
// stack: `import "<path>" "<alias>"? { ... }`. A remote path carries no
// version; the require that covers its repository does. An import at the
// entrypoint's top level is the final word on a package's features; any
// other import turns features on when the entrypoint does not import the
// package, and must be satisfied by the entrypoint when it does. Inputs are
// joined from every import, as ztypes.Merge does.
type importBlock struct {
	Path          string         `hcl:"path,label"`
	Modules       []string       `hcl:"components,optional"`
	Inputs        hcl.Expression `hcl:"inputs,optional"`
	InputsRange   hcl.Range      `hcl:"inputs,attr_range"`
	Features      []string       `hcl:"features,optional"`
	Packages      hcl.Expression `hcl:"packages,optional"`
	PackagesRange hcl.Range      `hcl:"packages,attr_range"`
	Enabled       hcl.Expression `hcl:"enabled,optional"`
	EnabledRange  hcl.Range      `hcl:"enabled,attr_range"`
	Git           *gitBlock      `hcl:"git,block"`
	DefRange      hcl.Range      `hcl:",def_range"`

	keyword string
	// alias is the optional second label; HCL block schemas have a fixed
	// label count, so decodeFile lifts it off before decoding.
	alias string
}

// requireBlock pins a repository that remote imports name:
// `require "github.com/owner/repo" { ref = "v1.0.0" }`.
type requireBlock struct {
	Repo     string    `hcl:"repo,label"`
	Ref      string    `hcl:"ref"`
	DefRange hcl.Range `hcl:",def_range"`
}

// packageBlock is the API boundary between a stack and the modules that
// implement a package: `package "<name>" { features = {...} inputs = {...}
// outputs = {...} ... module "<m>" { ... } }`. Each maps a name to
// { description = "...", ... }. Features are fixed before planning, because
// they decide which blocks exist; they are read as features.<n>. Inputs are
// what goes in and outputs what comes out, both evaluated with the services:
// an input of type map(T) takes entries from every import that sets it, any
// other input one value from one import; both are read as inputs.<n>. Outputs
// are read from outside as package.<p>.outputs.<n>. The package's toolchain
// pins every module that has none of its own.
type packageBlock struct {
	Name          string          `hcl:"name,label"`
	DefRange      hcl.Range       `hcl:",def_range"`
	Inputs        hcl.Expression  `hcl:"inputs,optional"`
	InputsRange   hcl.Range       `hcl:"inputs,attr_range"`
	Features      hcl.Expression  `hcl:"features,optional"`
	FeaturesRange hcl.Range       `hcl:"features,attr_range"`
	Outputs       hcl.Expression  `hcl:"outputs,optional"`
	OutputsRange  hcl.Range       `hcl:"outputs,attr_range"`
	Imports       []*importBlock  `hcl:"import,block"`
	Requires      []*requireBlock `hcl:"require,block"`
	Toolchain     *toolchainBlock `hcl:"toolchain,block"`
	Modules       []*moduleBlock  `hcl:"component,block"`

	// features, inputs and outputs are Features, Inputs and Outputs decoded.
	features map[string]string
	inputs   map[string]*inputDecl
	outputs  map[string]*outputDecl
}

// moduleBlock is a named namespace of services with an optional toolchain
// pin of its own. Its services are addressed as
// `component.<name>.service.<tc>.<svc>` from outside and as `service.<tc>.<svc>`
// from inside the block.
type moduleBlock struct {
	Name      string          `hcl:"name,label"`
	DefRange  hcl.Range       `hcl:",def_range"`
	Imports   []*importBlock  `hcl:"import,block"`
	Toolchain *toolchainBlock `hcl:"toolchain,block"`
	Services  []*serviceBlock `hcl:"service,block"`
}

// toolchainBlock is the optional top-level pin map. Each language gets
// its own named sub-block — keeping them typed (rather than a generic
// labeled block) means `toolchain { go { ... } nodejs { ... } }`
// catches typos at decode time, not at runtime in alpha.
type toolchainBlock struct {
	DefRange hcl.Range `hcl:",def_range"`
	file     *treeFile

	Go     *langToolchainBlock `hcl:"go,block"`
	Rust   *langToolchainBlock `hcl:"rust,block"`
	Ruby   *langToolchainBlock `hcl:"ruby,block"`
	Nodejs *langToolchainBlock `hcl:"nodejs,block"`
	Java   *langToolchainBlock `hcl:"java,block"`
	Pkg    *pkgToolchainBlock  `hcl:"pkg,block"`
}

type langToolchainBlock struct {
	Version string         `hcl:"version"`
	Tools   hcl.Expression `hcl:"tools,optional"`
	Env     hcl.Expression `hcl:"env,optional"`
}

// pkgToolchainBlock declares standalone CLI tools installed via mise's
// package backends (e.g. `aqua:ariga/atlas`) — tools that belong to no
// language runtime. Unlike langToolchainBlock there is no single
// `version` (each entry pins its own) and no `env` overlay: the tools
// are materialized only to expose their binaries via
// fs::toolchain::bin(toolchain.pkg). The map is mise-ref → version.
type pkgToolchainBlock struct {
	Tools hcl.Expression `hcl:"tools,optional"`
}

// byLabel projects the typed sub-blocks back into a label-keyed map so
// the resolver can iterate without caring about which languages exist.
func (t *toolchainBlock) byLabel() map[string]*langToolchainBlock {
	out := map[string]*langToolchainBlock{}
	if t.Go != nil {
		out[ToolchainGo] = t.Go
	}
	if t.Rust != nil {
		out[ToolchainRust] = t.Rust
	}
	if t.Ruby != nil {
		out[ToolchainRuby] = t.Ruby
	}
	if t.Nodejs != nil {
		out[ToolchainNode] = t.Nodejs
	}
	if t.Java != nil {
		out[ToolchainJava] = t.Java
	}
	return out
}

type serviceBlock struct {
	Toolchain string    `hcl:"toolchain,label"`
	Name      string    `hcl:"name,label"`
	DefRange  hcl.Range `hcl:",def_range"`
	Body      hcl.Body  `hcl:",body"`
	module    string
	file      *treeFile // declaring file: anchors relative src.path, scopes module visibility

	Enabled      hcl.Expression `hcl:"enabled,optional"`
	EnabledRange hcl.Range      `hcl:"enabled,attr_range"`

	// static fields
	Color string    `hcl:"color,optional"`
	Log   *logBlock `hcl:"log,block"`

	// Source: exactly one of `src { ... }` (local checkout, no clone),
	// `git { ... }` (remote — zordon clones), or `crate { ... }` (rust
	// use-only install via `cargo install`). Go services also pick:
	// src/git block XOR top-level `package` (go install <pkg@ver>).
	// `bin` / `features` are rust-only artifact knobs and apply to all
	// source modes.
	Src   *srcBlock   `hcl:"src,block"`
	Git   *gitBlock   `hcl:"git,block"`
	Crate *crateBlock `hcl:"crate,block"`
	// Package is polymorphic: a string (go use-only `pkg@ver`) or, for the
	// `pkg` toolchain, a string (`name@ver` / `backend:name@ver`) or an
	// object `{ name, backend?, version }`. Decoded as an expression so one
	// field serves both; eval interprets it by cty type.
	Package  hcl.Expression `hcl:"package,optional"`
	Bin      string         `hcl:"bin,optional"`      // rust: cargo --bin target
	Features []string       `hcl:"features,optional"` // rust: cargo --features (applies to crate-install AND workspace build)

	// dynamic (interpolated; order resolved by intra-service dependency DAG)
	Vars hcl.Expression `hcl:"vars,optional"`
	// Arguments is a block: `values = {…}` (dynamic; joins the DAG) plus an
	// optional `options {…}` argv-formatting policy. The values map is what
	// `self.arguments.<key>` resolves to.
	Arguments *argumentsBlock `hcl:"arguments,block"`
	Env       hcl.Expression  `hcl:"env,optional"`
	Dotenv    hcl.Expression  `hcl:"dotenv,optional"`
	// Print is an extra line shown per service in `zordon status` —
	// interpolated, so e.g. a Go service can surface its live endpoint:
	// print = "http://127.0.0.1:${self.vars.port}/". URLs are emitted as
	// clickable terminal hyperlinks.
	Print hcl.Expression `hcl:"print,optional"`

	// Phase blocks — each a full phase, not just an env container:
	// `cmd` (argv list) + `env` (interpolated, joins the DAG). `build`
	// is the build step (empty ⇒ toolchain default); `runtime` is the
	// run step (its `cmd` is the service argv — there is no top-level
	// `cmd`); `agent` is an env overlay applied in `--agent` mode (it
	// has no `cmd`).
	Build    *buildBlock    `hcl:"build,block"`
	Runtime  *runtimeBlock  `hcl:"runtime,block"`
	Agent    *agentBlock    `hcl:"agent,block"`
	Debugger *debuggerBlock `hcl:"debugger,block"`

	Workspace *workspaceBlock `hcl:"workspace,block"`
	Sudo      []*sudoBlock    `hcl:"sudo,block"`
	Files     []*fileBlock    `hcl:"file,block"`
	Readiness *probeSpec      `hcl:"readiness,block"`
}

// build/runtime/agent are distinct phases with distinct payloads (not
// one generic block): `cmd` is an argv list — no implicit shell, use
// ["sh","-lc","..."] when you need one — and `env` is interpolated,
// joining the intra-service DAG like any other field.

// buildBlock is the build step: `cmd` is the build command (empty ⇒
// toolchain default); `env` is injected only while building
// (go build / cargo install / bundle), never into the running process.
type buildBlock struct {
	Cmd hcl.Expression `hcl:"cmd,optional"`
	Env hcl.Expression `hcl:"env,optional"`
}

// runtimeBlock is the run step: `cmd` is the service argv (there is no
// top-level `cmd`); `env` is the running process env. `after` is a list
// of barrier refs (same grammar as provision.after) — the service's
// own bringup goroutine selects on each before starting cmd, so
// runtime-level ordering is *explicit*: with no `after`, services come
// up in parallel and may race each other.
//
// `provision` blocks are bringup-time actions that fire once their own
// `after` deps are satisfied.
type runtimeBlock struct {
	Cmd       hcl.Expression    `hcl:"cmd,optional"`
	Env       hcl.Expression    `hcl:"env,optional"`
	After     hcl.Expression    `hcl:"after,optional"`
	Provision []*provisionBlock `hcl:"provision,block"`
}

// provisionBlock is one bringup action. cmd is required; check/verify
// are interpolated shell snippets like sudo's. env overlays the
// service's runtime env for this step only. after is an HCL list whose
// elements are barrier traversals (e.g. service.go.db.ready); keeping
// it as hcl.Expression lets the DAG resolver see those traversals and
// order service evaluation accordingly. detached=true means bringup
// doesn't wait for this provision's success before sending EventDone.
type provisionBlock struct {
	Name        string           `hcl:"name,label"`
	Description string           `hcl:"description,optional"`
	Argument    []*argumentBlock `hcl:"argument,block"`
	Check       hcl.Expression   `hcl:"check,optional"`
	Cmd         hcl.Expression   `hcl:"cmd"`
	Verify      hcl.Expression   `hcl:"verify,optional"`
	Clean       hcl.Expression   `hcl:"clean,optional"`
	Env         hcl.Expression   `hcl:"env,optional"`
	After       hcl.Expression   `hcl:"after,optional"`
	Detached    bool             `hcl:"detached,optional"`

	Enabled      hcl.Expression `hcl:"enabled,optional"`
	EnabledRange hcl.Range      `hcl:"enabled,attr_range"`
}

// argumentBlock declares one typed input of a provision (`argument "<name>" {
// ... }`). Default is an expression (resolved at eval, so it may reference
// vars/functions); type defaults to "string".
type argumentBlock struct {
	Name        string         `hcl:"name,label"`
	Type        string         `hcl:"type,optional"`
	Required    bool           `hcl:"required,optional"`
	Default     hcl.Expression `hcl:"default,optional"`
	Description string         `hcl:"description,optional"`
}

// agentBlock overlays `env` on top of build AND runtime, but only when
// alpha is configured with `zordon --agent` (an AI/automation caller).
// It has no `cmd` — it never starts anything, only adjusts env.
type agentBlock struct {
	Env hcl.Expression `hcl:"env,optional"`
}

type debuggerBlock struct {
	Enabled       bool           `hcl:"enabled,optional"`
	Port          hcl.Expression `hcl:"port,optional"`
	WaitForClient *bool          `hcl:"wait_for_client,optional"`
	Log           *bool          `hcl:"log,optional"`
	MCP           *bool          `hcl:"mcp,optional"`
	WrapRuntime   *bool          `hcl:"wrap_runtime,optional"`
}

type workspaceBlock struct {
	Sparse []string `hcl:"sparse,optional"`
}

// gitBlock is a remote-git source. zordon bare-clones `url` and
// `branch`/`tag`/`rev` pin the revision. The build-target subdir
// (`exe`) is described by a sibling `src { }` block.
type gitBlock struct {
	URL    string `hcl:"url"`
	Branch string `hcl:"branch,optional"`
	Tag    string `hcl:"tag,optional"`
	Rev    string `hcl:"rev,optional"`
}

// srcBlock describes the local view of the source. Standalone (no
// sibling `git { }`) it IS the source — `path` is the local checkout
// zordon uses in place. Alongside `git { }`, `path` names the checkout
// to prefer while it is there (git stands in while it is not) and `exe`
// the subdir to build within either. `path` is therefore optional, but
// at least one of `path`/`exe` must be set.
//
// `path` is an interpolated expression so it can derive the checkout
// location from the host environment, e.g.
// `path = "${os::env("MONOREPO")}/services/api"`. In the eval pass the
// full function set is available; the parse-only path (ParseServices,
// used by `zordon workspace`) exposes only the host-level helpers
// (os::env) — invocation/identity namespaces error there.
type srcBlock struct {
	Path hcl.Expression `hcl:"path,optional"`
	Exe  string         `hcl:"exe,optional"`
}

// crateBlock is the rust use-only primary: `cargo install <name>`.
// Mirrors the cargo install CLI source-selection flags: `version`/
// `index`/`registry` for a registry source, or `git`+`branch`/`tag`/
// `rev` for a git source (cargo handles the fetch — no zordon
// workspace). Presence of this block is mutually exclusive with the
// top-level `git {}` block (workspace/source path). `features` and
// `bin` are top-level on the service.
type crateBlock struct {
	Name     string `hcl:"name"`
	Version  string `hcl:"version,optional"`
	Index    string `hcl:"index,optional"`
	Registry string `hcl:"registry,optional"`
	Git      string `hcl:"git,optional"`
	Branch   string `hcl:"branch,optional"`
	Tag      string `hcl:"tag,optional"`
	Rev      string `hcl:"rev,optional"`
}

type sudoBlock struct {
	Name   string         `hcl:"name,label"`
	Check  hcl.Expression `hcl:"check,optional"`
	Apply  hcl.Expression `hcl:"apply"`
	Verify hcl.Expression `hcl:"verify,optional"`

	Enabled      hcl.Expression `hcl:"enabled,optional"`
	EnabledRange hcl.Range      `hcl:"enabled,attr_range"`
}

type logBlock struct {
	Format string `hcl:"format,optional"`
	Filter string `hcl:"filter,optional"`
	TTY    *bool  `hcl:"tty,optional"`
}

type argumentsBlock struct {
	Values  hcl.Expression `hcl:"values,optional"` // dynamic; joins the DAG
	Options *argOptions    `hcl:"options,block"`
}

type argOptions struct {
	Prefix    *string `hcl:"prefix,optional"`
	Separator *string `hcl:"separator,optional"`
}

var (
	allowedArgPrefixes   = map[string]bool{"-": true, "--": true, "/": true, "+": true, "": true}
	allowedArgSeparators = map[string]bool{"=": true, " ": true, ":": true, "": true}
)

// resolveArgOptions validates the `arguments { options {…} }` policy and
// lifts it into the wire-stable *ArgOptions. A nil block or nil options
// yields nil, and Flags() falls back to the defaults "-" / "=".
func resolveArgOptions(sb *serviceBlock) (*ArgOptions, error) {
	if sb.Arguments == nil || sb.Arguments.Options == nil {
		return nil, nil
	}
	o := sb.Arguments.Options
	if o.Prefix != nil && !allowedArgPrefixes[*o.Prefix] {
		return nil, fmt.Errorf("service %q: arguments.options.prefix %q is invalid (allowed: \"-\", \"--\", \"/\", \"+\", \"\")", sb.Name, *o.Prefix)
	}
	if o.Separator != nil && !allowedArgSeparators[*o.Separator] {
		return nil, fmt.Errorf("service %q: arguments.options.separator %q is invalid (allowed: \"=\", \" \", \":\", \"\")", sb.Name, *o.Separator)
	}
	return &ArgOptions{Prefix: o.Prefix, Separator: o.Separator}, nil
}

type probeSpec struct {
	HTTP             *httpActionSpec `hcl:"http,block"`
	Exec             *execActionSpec `hcl:"exec,block"`
	TCP              *tcpActionSpec  `hcl:"tcp,block"`
	InitialDelay     string          `hcl:"initial_delay,optional"`
	Period           string          `hcl:"period,optional"`
	Timeout          string          `hcl:"timeout,optional"`
	FailureThreshold int             `hcl:"failure_threshold,optional"`
	SuccessThreshold int             `hcl:"success_threshold,optional"`
}

type httpActionSpec struct {
	Path   string         `hcl:"path,optional"`
	Port   hcl.Expression `hcl:"port"`
	Host   string         `hcl:"host,optional"`
	Scheme string         `hcl:"scheme,optional"`
}

// execActionSpec is the CLI readiness action: `command` is the argv (no
// implicit shell) and is interpolated, so it can reference self.vars and
// peers — e.g. command = ["pg_isready", "-h", "127.0.0.1", "-p",
// "${self.vars.port}"]. `env` overlays the probe process environment.
type execActionSpec struct {
	Command hcl.Expression `hcl:"command"`
	Env     hcl.Expression `hcl:"env,optional"`
}

type tcpActionSpec struct {
	Port hcl.Expression `hcl:"port"`
	Host string         `hcl:"host,optional"`
}

type fileBlock struct {
	Name string         `hcl:"name,label"`
	Path hcl.Expression `hcl:"path"`
	Body hcl.Expression `hcl:"body"`

	Enabled      hcl.Expression `hcl:"enabled,optional"`
	EnabledRange hcl.Range      `hcl:"enabled,attr_range"`
}

// workspaceRootBlock is the top-level `workspace {}`: how to PREPARE a
// workspace directory. Distinct from the service-level `workspace { sparse }`
// (workspaceBlock), which says how to cut one service's checkout.
//
// Its files are rendered by `zordon workspace create` / `workspace apply`,
// before anything is built or started, so an agent or a dev container finds
// its config already in place. That timing is why the evaluation context is
// static — see RenderWorkspace.
type workspaceRootBlock struct {
	DefRange hcl.Range `hcl:",def_range"`

	Branch  hcl.Expression          `hcl:"branch,optional"`
	Files   []*workspaceFileBlock   `hcl:"file,block"`
	Imports []*workspaceImportBlock `hcl:"import,block"`
}

// workspaceImportBlock pulls a named workspace into the entrypoint's
// workspace {} block: `import "<path>" "<alias>"? { features = [...] inputs = { ... } }`.
type workspaceImportBlock struct {
	Path        string         `hcl:"path,label"`
	Features    []string       `hcl:"features,optional"`
	Inputs      hcl.Expression `hcl:"inputs,optional"`
	InputsRange hcl.Range      `hcl:"inputs,attr_range"`
	DefRange    hcl.Range      `hcl:",def_range"`

	alias    string
	hasAlias bool
}

// namedWorkspaceBlock exports workspace files from a module directory:
// `workspace "<name>" { features = { ... } inputs = { ... } file "<label>" { ... } }`.
type namedWorkspaceBlock struct {
	Name          string                  `hcl:"name,label"`
	DefRange      hcl.Range               `hcl:",def_range"`
	Features      hcl.Expression          `hcl:"features,optional"`
	FeaturesRange hcl.Range               `hcl:"features,attr_range"`
	Inputs        hcl.Expression          `hcl:"inputs,optional"`
	InputsRange   hcl.Range               `hcl:"inputs,attr_range"`
	Files         []*workspaceFileBlock   `hcl:"file,block"`
	Imports       []*workspaceImportBlock `hcl:"import,block"`

	features map[string]string
	inputs   map[string]*inputDecl
}

// workspaceFileBlock carries the target path plus exactly one operation
// (create, merge, region, or expr = jq::expr(...)).
type workspaceFileBlock struct {
	Name         string         `hcl:"name,label"`
	Path         hcl.Expression `hcl:"path"`
	Enabled      hcl.Expression `hcl:"enabled,optional"`
	EnabledRange hcl.Range      `hcl:"enabled,attr_range"`
	Expr         hcl.Expression `hcl:"expr,optional"`
	ExprRange    hcl.Range      `hcl:"expr,attr_range"`
	Format       hcl.Expression `hcl:"format,optional"`
	FormatRange  hcl.Range      `hcl:"format,attr_range"`
	Create       *createOpBlock `hcl:"create,block"`
	Merge        *mergeOpBlock  `hcl:"merge,block"`
	Region       *regionOpBlock `hcl:"region,block"`
}

// createOpBlock writes a whole file zordon owns. Exactly one of body/source.
type createOpBlock struct {
	Body   hcl.Expression `hcl:"body,optional"`
	Source hcl.Expression `hcl:"source,optional"`
}

// mergeOpBlock owns a fragment of a structured file somebody else owns,
// applied as an RFC 7386 merge patch. Format defaults to the path's extension.
type mergeOpBlock struct {
	Data   hcl.Expression `hcl:"data"`
	Format string         `hcl:"format,optional"`
}

// regionOpBlock owns a comment-delimited span of a text file — the text
// counterpart of merge. Comment defaults to "#".
type regionOpBlock struct {
	Body    hcl.Expression `hcl:"body,optional"`
	Source  hcl.Expression `hcl:"source,optional"`
	Comment string         `hcl:"comment,optional"`
}

// --- public entry point ---------------------------------------------------

// Open reads, parses and resolves an Alphasfile at path. inv carries the
// invocation identity (hash, tmp dir, per-service checkout paths); parent
// pre-seeds the flat service namespace with values resolved by Alphasfiles
// higher in a federation chain (nil for a standalone file).
func Open(path string, inv *invocation.InvocationState, parent *ParentContext, cfgHash string, testCfg TestConfig) (*Alphasfile, error) {
	tree, err := LoadTree(path)
	if err != nil {
		return nil, err
	}
	return Resolve(tree, inv, parent, cfgHash, testCfg)
}

// Resolve is Open for an already loaded Tree, so a caller that hashed the
// tree's bytes evaluates exactly those bytes.
func Resolve(tree *Tree, inv *invocation.InvocationState, parent *ParentContext, cfgHash string, testCfg TestConfig) (*Alphasfile, error) {
	p, err := NewManifestStateFromTree(tree, inv).Plan(parent, cfgHash, testCfg)
	if err != nil {
		return nil, err
	}
	return p.Compute()
}

// Compile is Open without filesystem I/O: it resolves the given Alphasfile
// source bytes. Pure (no process spawn, no clone) — the unit-test entry
// point for the whole resolution pipeline. name is only used in diagnostics.
//
// testCfg gates the test:: HCL functions; the zero value (production
// default) leaves them erroring out so a non-harness Alphasfile that
// uses test::log() fails fast.
func Compile(name string, src []byte, inv *invocation.InvocationState, parent *ParentContext, cfgHash string, testCfg TestConfig) (*Alphasfile, error) {
	m, err := NewManifestState(name, src, inv)
	if err != nil {
		return nil, err
	}
	p, err := m.Plan(parent, cfgHash, testCfg)
	if err != nil {
		return nil, err
	}
	return p.Compute()
}

// ManifestState is a parsed-but-not-evaluated Alphasfile placed in its
// invocation: the raw block tree ready to be planned and computed. Parent-free
// — federation parent context enters at Plan, not here.
type ManifestState struct {
	name string
	tree *Tree
	root *rootBlock
	inv  *invocation.InvocationState
}

// NewManifestState parses a single inline Alphasfile into its block tree.
// This is the only step that fails on HCL syntax; ordering (Plan) and
// evaluation (Compute) come after. Imports need a file on disk, see
// NewManifestStateFromTree.
func NewManifestState(name string, src []byte, inv *invocation.InvocationState) (*ManifestState, error) {
	tree, err := ParseTree(name, src)
	if err != nil {
		return nil, err
	}
	m := NewManifestStateFromTree(tree, inv)
	m.name = name
	return m, nil
}

// NewManifestStateFromTree places a loaded Tree in its invocation.
func NewManifestStateFromTree(tree *Tree, inv *invocation.InvocationState) *ManifestState {
	return &ManifestState{name: tree.Root(), tree: tree, root: tree.merged(), inv: inv}
}

// ParentContext carries what a federation child needs from its parents:
// resolved services projected into cty (so cross-service refs work) AND
// the cumulative toolchain pins (so the child inherits go/rust/ruby
// versions from above without having to re-declare).
type ParentContext struct {
	byModule   map[string]map[string]map[string]cty.Value // module → toolchain → name
	toolchain  map[string]*ToolchainConfig
	sysenv     []string
	anchorDirs []string
}

// NewParentContext builds a ParentContext from already-resolved services
// (typically obtained from a running parent alpha via the state RPC).
// Re-projects each service into the same cty shape the resolver exposes:
// { name, toolchain, dir, vars, arguments, file }.
func NewParentContext(services []*Service) *ParentContext {
	pc := &ParentContext{
		byModule:  map[string]map[string]map[string]cty.Value{},
		toolchain: map[string]*ToolchainConfig{},
	}
	for _, s := range services {
		if s == nil || s.Runtime == nil {
			continue
		}
		for _, dir := range []string{s.Runtime.EtcDir, s.Runtime.VarDir} {
			if clean, ok := cleanAnchorRoot(dir); ok && !slices.Contains(pc.anchorDirs, clean) {
				pc.anchorDirs = append(pc.anchorDirs, clean)
			}
		}
		tc, name := s.Toolchain, s.Runtime.Name
		obj := map[string]cty.Value{
			"name":      cty.StringVal(name),
			"component": cty.StringVal(s.Module),
			"toolchain": cty.StringVal(tc),
			"dir":       cty.StringVal(serviceDirOf(s)),
			"vars":      mapValToCty(s.Runtime.Vars),
			"arguments": argsSelfCty(s.Runtime.Arguments),
		}
		files := map[string]cty.Value{}
		for _, f := range s.Runtime.Files {
			files[f.Name] = cty.ObjectVal(map[string]cty.Value{
				"name": cty.StringVal(f.Name),
				"path": cty.StringVal(f.Path),
				"body": cty.StringVal(f.Body),
			})
		}
		if len(files) > 0 {
			obj["file"] = cty.ObjectVal(files)
		} else {
			obj["file"] = cty.EmptyObjectVal
		}
		byTC := pc.byModule[s.Module]
		if byTC == nil {
			byTC = map[string]map[string]cty.Value{}
			pc.byModule[s.Module] = byTC
		}
		if byTC[tc] == nil {
			byTC[tc] = map[string]cty.Value{}
		}
		byTC[tc][name] = cty.ObjectVal(obj)
	}
	return pc
}

// Merge folds another resolved Alphasfile's services into this context so a
// chain can accumulate top-down. Later levels see everything above them.
func (pc *ParentContext) Merge(services []*Service) *ParentContext {
	next := NewParentContext(services)
	for module, byTC := range next.byModule {
		if pc.byModule[module] == nil {
			pc.byModule[module] = map[string]map[string]cty.Value{}
		}
		for tc, byName := range byTC {
			if pc.byModule[module][tc] == nil {
				pc.byModule[module][tc] = map[string]cty.Value{}
			}
			maps.Copy(pc.byModule[module][tc], byName)
		}
	}
	for _, dir := range next.anchorDirs {
		if !slices.Contains(pc.anchorDirs, dir) {
			pc.anchorDirs = append(pc.anchorDirs, dir)
		}
	}
	return pc
}

// WithToolchain returns a context with the given toolchain map layered
// over what's already there. Later calls (children, deeper in the
// chain) override earlier entries on collision — exactly the federation
// "child wins" semantic the rest of the system uses.
func (pc *ParentContext) WithToolchain(tc map[string]*ToolchainConfig) *ParentContext {
	if pc.toolchain == nil {
		pc.toolchain = map[string]*ToolchainConfig{}
	}
	maps.Copy(pc.toolchain, tc)
	return pc
}

// Toolchain returns the accumulated toolchain pins so the resolver can
// merge them into the child's own (child wins).
func (pc *ParentContext) Toolchain() map[string]*ToolchainConfig {
	return pc.toolchain
}

// WithSysEnv returns a context with the given sysenv names unioned with
// what's already there. Order-preserving with stable dedup so the merge
// is deterministic across runs (federation chains hash the resulting
// Alphasfile and any list reorder would flap cfg::hash()).
func (pc *ParentContext) WithSysEnv(names []string) *ParentContext {
	pc.sysenv = mergeSysEnv(pc.sysenv, names)
	return pc
}

// SysEnv returns the accumulated whitelist from the federation chain.
func (pc *ParentContext) SysEnv() []string {
	return pc.sysenv
}

// BlockComputedState is the computed state of one federation level: the static
// facts it contributes to its children (services / toolchain / sysenv / dotenv)
// plus its manifest identity (CfgHash). Both a freshly resolved Alphasfile
// (Alphasfile.Block) and an adopted running alpha (AdoptBlock) produce one, so
// GlobalComputedState.Join folds a STATE — not a loose glue struct, and there
// is a single result type regardless of source.
type BlockComputedState struct {
	services  []*Service
	toolchain map[string]*ToolchainConfig
	sysenv    []string
	dotenv    []string
	env       zenv.EnvironmentVariables
	cfgHash   string
}

func (b BlockComputedState) Services() []*Service                   { return b.services }
func (b BlockComputedState) Toolchain() map[string]*ToolchainConfig { return b.toolchain }
func (b BlockComputedState) SysEnv() []string                       { return b.sysenv }
func (b BlockComputedState) Dotenv() []string                       { return b.dotenv }
func (b BlockComputedState) Env() zenv.EnvironmentVariables         { return b.env }
func (b BlockComputedState) CfgHash() string                        { return b.cfgHash }

// Block is the fresh-eval constructor: the resolved Alphasfile's own computed
// state of this level.
func (af *Alphasfile) Block() BlockComputedState {
	return BlockComputedState{
		services:  af.Services,
		toolchain: af.Toolchain,
		sysenv:    af.SysEnv,
		dotenv:    af.Dotenv,
		env:       af.Env,
		cfgHash:   af.CfgHash,
	}
}

// AdoptBlock is the reuse constructor: the computed state of a running alpha,
// rebuilt from its reported facts (the caller reads these off a
// protocol.StateInfo, which this package can't import without a cycle).
func AdoptBlock(services []*Service, toolchain map[string]*ToolchainConfig, sysenv, dotenv []string, env zenv.EnvironmentVariables, cfgHash string) BlockComputedState {
	return BlockComputedState{
		services:  services,
		toolchain: toolchain,
		sysenv:    sysenv,
		dotenv:    dotenv,
		env:       env,
		cfgHash:   cfgHash,
	}
}

// GlobalComputedState accumulates the resolved facts of every federation
// ancestor, root-first, into the single parent context a child level evaluates
// against. The zero value is the empty context the chain root sees — usable
// without construction. Join mutates the receiver in place (math/big style);
// pass it down the chain as a single accumulator, not by value copy.
type GlobalComputedState struct {
	services  []*Service
	toolchain map[string]*ToolchainConfig
	sysenv    []string
	dotenv    []string
	env       zenv.EnvironmentVariables
}

// Join folds one level's computed block into the accumulator, preserving the
// chain's merge rules: services append (the resolver de-dups on seed via
// NewParentContext, child overriding parent by name), toolchain map-merges
// with the later (deeper/child) entry winning, sysenv unions order-preserving,
// dotenv appends root-first. CfgHash is per-level identity, not accumulated.
func (g *GlobalComputedState) Join(b BlockComputedState) {
	g.services = append(g.services, b.services...)
	if len(b.toolchain) > 0 {
		if g.toolchain == nil {
			g.toolchain = make(map[string]*ToolchainConfig, len(b.toolchain))
		}
		maps.Copy(g.toolchain, b.toolchain)
	}
	g.sysenv = mergeSysEnv(g.sysenv, b.sysenv)
	g.dotenv = append(g.dotenv, b.dotenv...)
	if len(b.env) > 0 {
		g.env = g.env.Join(b.env)
	}
}

// Services returns the accumulated services (root-first, undeduped) — the slice
// federation marshals into the parent-context bytes feeding cfg::hash().
func (g *GlobalComputedState) Services() []*Service { return g.services }

// Dotenv returns the accumulated file-level dotenv paths, root-first — the
// parentDotenv a child alpha layers under its own services' env.
func (g *GlobalComputedState) Dotenv() []string { return g.dotenv }

// Env returns the accumulated file-level inline env (ancestors merged, the
// deeper one winning) — the parentEnv a child alpha layers under its own
// file-level env. Like Dotenv it flows separately from ParentContext.
func (g *GlobalComputedState) Env() zenv.EnvironmentVariables { return g.env }

// ParentContext projects the accumulator into the *ParentContext the resolver
// consumes, or nil when nothing has accumulated yet (the root level passes nil,
// exactly as before). Dotenv is excluded by design — it flows via Dotenv(), not
// through eval.
func (g *GlobalComputedState) ParentContext() *ParentContext {
	if len(g.services) == 0 && len(g.toolchain) == 0 && len(g.sysenv) == 0 {
		return nil
	}
	return NewParentContext(g.services).WithToolchain(g.toolchain).WithSysEnv(g.sysenv)
}

// mergeSysEnv unions two sysenv lists preserving the order of first
// occurrence (a, then any new keys from b). Empty entries dropped.
func mergeSysEnv(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(append([]string(nil), a...), b...) {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// --- value coercion -------------------------------------------------------

func ctyToAny(v cty.Value) any {
	if v.IsNull() {
		return nil
	}
	t := v.Type()
	switch {
	case t == cty.String:
		return v.AsString()
	case t == cty.Bool:
		return v.True()
	case t == cty.Number:
		bf := v.AsBigFloat()
		if i, acc := bf.Int64(); acc == big.Exact {
			return i
		}
		f, _ := bf.Float64()
		return f
	}
	return v.GoString()
}

// anyToCty converts a Go scalar to a cty.Value for the EvalContext. Used to
// expose already-evaluated arguments back into HCL space so later blocks can
// reference them via service.<tc>.<name>.arguments["..."].
func anyToCty(v any) cty.Value {
	switch x := v.(type) {
	case nil:
		return cty.NullVal(cty.DynamicPseudoType)
	case string:
		return cty.StringVal(x)
	case bool:
		return cty.BoolVal(x)
	case int:
		return cty.NumberIntVal(int64(x))
	case int64:
		return cty.NumberIntVal(x)
	case float64:
		return cty.NumberFloatVal(x)
	}
	return cty.StringVal(fmt.Sprintf("%v", v))
}

func compileProbe(ps *probeSpec, port int, execCmd []string, execEnv map[string]string) (*probe.Probe, error) {
	n := 0
	for _, set := range []bool{ps.HTTP != nil, ps.TCP != nil, ps.Exec != nil} {
		if set {
			n++
		}
	}
	switch {
	case n > 1:
		return nil, fmt.Errorf("readiness: choose a single action (http, tcp, or exec), not both")
	case n == 0:
		return nil, fmt.Errorf("readiness: requires an http or exec action")
	}
	p := &probe.Probe{
		FailureThreshold: ps.FailureThreshold,
		SuccessThreshold: ps.SuccessThreshold,
	}
	if ps.HTTP != nil {
		switch ps.HTTP.Scheme {
		case "", "http", "https":
		default:
			return nil, fmt.Errorf("http.scheme %q must be \"http\" or \"https\"", ps.HTTP.Scheme)
		}
		var (
			hostStr   string
			checkHost = zhttp.LoopbackHost()
		)
		if ps.HTTP.Host != "" {
			parsed, err := zhttp.ParseHost(ps.HTTP.Host)
			if err != nil {
				return nil, fmt.Errorf("http.host: %w", err)
			}
			hostStr = parsed.String()
			checkHost = parsed
		}
		if port != 0 {
			if _, err := zhttp.BuildEndpointURL(ps.HTTP.Scheme, checkHost, port, ps.HTTP.Path); err != nil {
				return nil, fmt.Errorf("http: %w", err)
			}
		}
		p.HTTP = &probe.HTTPAction{
			Path:   ps.HTTP.Path,
			Port:   port,
			Host:   hostStr,
			Scheme: ps.HTTP.Scheme,
		}
	}
	if ps.Exec != nil {
		if len(execCmd) == 0 {
			return nil, fmt.Errorf("exec.command must not be empty")
		}
		p.Exec = &probe.ExecAction{
			Command: execCmd,
			Env:     execEnv,
		}
	}
	if ps.TCP != nil {
		var hostStr string
		if ps.TCP.Host != "" {
			parsed, err := zhttp.ParseHost(ps.TCP.Host)
			if err != nil {
				return nil, fmt.Errorf("tcp.host: %w", err)
			}
			hostStr = parsed.String()
		}
		p.TCP = &probe.TCPAction{
			Port: port,
			Host: hostStr,
		}
	}
	parse := func(field, raw string) (time.Duration, error) {
		if raw == "" {
			return 0, nil
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("%s=%q: %w", field, raw, err)
		}
		return d, nil
	}
	var err error
	if p.InitialDelay, err = parse("initial_delay", ps.InitialDelay); err != nil {
		return nil, err
	}
	if p.Period, err = parse("period", ps.Period); err != nil {
		return nil, err
	}
	if p.Timeout, err = parse("timeout", ps.Timeout); err != nil {
		return nil, err
	}
	return p, nil
}

func isRemoteConfined(f *treeFile) bool {
	return f != nil && f.confine != ""
}

func rejectAbsOrTilde(raw, field string) error {
	if strings.ContainsRune(raw, '\x00') {
		return fmt.Errorf("%s %q contains NUL byte", field, raw)
	}
	trimmed := strings.TrimSpace(raw)
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return fmt.Errorf("%s %q: a file fetched from a remote repository may use relative paths only: %w", field, raw, zfs.ErrAbsolutePath)
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return fmt.Errorf("%s %q: a file fetched from a remote repository may use relative paths only: %w", field, raw, zfs.ErrPathEscape)
	}
	return nil
}

func resolveConfinedPath(f *treeFile, raw, field string, strictDescendant bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s: %w", field, zfs.ErrEmptyPath)
	}
	if err := rejectAbsOrTilde(raw, field); err != nil {
		return "", err
	}
	resolved := filepath.Clean(filepath.Join(f.dir, raw))
	strategies := []zfs.PathStrategy{zfs.Confine()}
	if strictDescendant {
		strategies = append(strategies, zfs.StrictDescendant())
	}
	p, err := zfs.NewPathBuilder(f.confine, strategies...).Check(resolved)
	if err != nil {
		return "", fmt.Errorf("%s %q: leaves the checkout of %s: %w", field, raw, f.repoAt, err)
	}
	return p.String(), nil
}

func checkConfinedExe(f *treeFile, checkout, exe string, inConfine bool) error {
	if strings.ContainsRune(exe, '\x00') {
		return fmt.Errorf("exe path %q contains NUL byte", exe)
	}
	trimmed := strings.TrimSpace(exe)
	if trimmed == "" || trimmed == "." {
		return nil
	}
	if err := rejectAbsOrTilde(exe, "src.exe"); err != nil {
		return err
	}
	if checkout != "" {
		dir := zfs.ServiceCwd(checkout, exe)
		if _, err := zfs.NewPathBuilder(checkout, zfs.Confine()).Check(dir); err != nil {
			return fmt.Errorf("exe path: %w", err)
		}
		if inConfine {
			if _, err := zfs.NewPathBuilder(f.confine, zfs.Confine()).Check(dir); err != nil {
				return fmt.Errorf("exe path: leaves the checkout of %s: %w", f.repoAt, err)
			}
		}
		return nil
	}
	// No concrete checkout dir yet (e.g., git primary in ParseServicesWith):
	// still reject lexical escapes out of the checkout root.
	clean := filepath.Clean(trimmed)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("exe path %q: %w", exe, zfs.ErrPathEscape)
	}
	return nil
}

func cleanAnchorRoot(dir string) (string, bool) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return "", false
	}
	clean := filepath.Clean(trimmed)
	if filepath.Dir(clean) == clean {
		return "", false
	}
	return clean, true
}

func localSrcDirExists(dir string) (bool, error) {
	info, err := zfs.Stat(dir)
	if err != nil {
		if zfs.IsMissingErr(err) || zfs.IsNotDirErr(err) {
			return false, nil
		}
		return false, err
	}
	return info.IsDir(), nil
}
