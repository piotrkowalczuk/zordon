package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/alphasfile"
	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zdoc"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zlog"
)

// WorkspaceActionKind describes what one planned workspace file step will do.
type WorkspaceActionKind string

const (
	ActionCreate          WorkspaceActionKind = "create"
	ActionUpdate          WorkspaceActionKind = "update"
	ActionMerge           WorkspaceActionKind = "merge"
	ActionRegion          WorkspaceActionKind = "region"
	ActionRemoveRegion    WorkspaceActionKind = "remove-region"
	ActionRemoveMerge     WorkspaceActionKind = "remove-merge"
	ActionDelete          WorkspaceActionKind = "delete"
	ActionKeepModified    WorkspaceActionKind = "keep-modified"
	ActionKeepPreExisting WorkspaceActionKind = "keep-preexisting"
	ActionUnchanged       WorkspaceActionKind = "unchanged"
)

// PlanOptions configures how PlanWorkspaceChangesWith handles pre-existing
// unmanaged files.
type PlanOptions struct {
	Force bool
}

// ShadowedFile records a create declaration overridden by a later owner
// (import declaration order, then entrypoint).
type ShadowedFile struct {
	Path          string
	ShadowedOwner string
	ShadowedFile  string
	WinnerOwner   string
	WinnerFile    string
}

// PlannedAction is one resolved per-target filesystem operation in a WorkspacePlan.
type PlannedAction struct {
	Target         zfs.Path
	RelPath        string
	Kind           WorkspaceActionKind
	Owners         []string
	Before         []byte
	BeforeExisted  bool
	After          []byte
	KeepMode       bool
	ExpectedSHA256 string
	KeptModified   []string
	Notes          []string

	prevPaths   []string
	nextCreates []ledgerCreateEntry
	nextRegions []ledgerRegionEntry
	nextMerges  []ledgerMergeEntry
}

// WorkspacePlan is the validated, pre-computed changeset produced by
// PlanWorkspaceChanges before any byte is written or deleted.
type WorkspacePlan struct {
	Actions  []PlannedAction
	Shadowed []ShadowedFile

	wsDir           string
	stateDir        string
	activeCount     int
	prevLedger      *workspaceFilesLedger
	prevLedgerBytes []byte
}

// HasChanges reports whether executing the plan will modify or warn on any file.
func (p *WorkspacePlan) HasChanges() bool {
	if p == nil {
		return false
	}
	for _, a := range p.Actions {
		if a.Kind != ActionUnchanged {
			return true
		}
	}
	return false
}

// PlanWorkspaceChanges validates all active workspace file declarations and
// stale ownership-ledger entries using default options (refusing to overwrite
// pre-existing unmanaged files).
func PlanWorkspaceChanges(spec *alphasfile.WorkspaceSpec, inv *invocation.InvocationState, protected []string) (*WorkspacePlan, error) {
	return PlanWorkspaceChangesWith(spec, inv, protected, PlanOptions{})
}

// PlanWorkspaceChangesWith validates all active workspace file declarations
// and stale ownership-ledger entries, detects conflicts, and computes the exact
// bytes to write or files to remove without mutating disk.
func PlanWorkspaceChangesWith(spec *alphasfile.WorkspaceSpec, inv *invocation.InvocationState, protected []string, opts PlanOptions) (*WorkspacePlan, error) {
	if inv == nil {
		panic("zordon: PlanWorkspaceChanges requires a non-nil invocation")
	}
	prevLedger, prevLedgerBytes, err := readWorkspaceFilesLedgerRaw(inv.StateDir)
	if err != nil {
		return nil, err
	}

	plan := &WorkspacePlan{
		wsDir:           inv.Dir,
		stateDir:        inv.StateDir,
		prevLedger:      prevLedger,
		prevLedgerBytes: prevLedgerBytes,
	}

	var files []*alphasfile.WorkspaceFile
	if spec != nil {
		files = spec.Files
	}
	plan.activeCount = len(files)
	if len(files) == 0 && prevLedger.isEmpty() {
		return plan, nil
	}

	builder := workspaceFileBuilder(inv, protected)
	groups := make(map[string]*wsTargetGroup)
	getGroup := func(canon string, target zfs.Path, rel string) *wsTargetGroup {
		if g, ok := groups[canon]; ok {
			return g
		}
		g := &wsTargetGroup{target: target, relPath: rel, canon: canon}
		groups[canon] = g
		return g
	}

	for _, f := range files {
		target, err := resolveWorkspaceFilePath(builder, inv.Dir, f.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fileRefLabel(f), err)
		}
		rel, err := workspaceRelPath(inv.Dir, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fileRefLabel(f), err)
		}
		canon := canonicalPathKey(target.Real())
		re := &wsResolvedEntry{
			file:    f,
			target:  target,
			relPath: rel,
			canon:   canon,
		}
		g := getGroup(canon, target, rel)
		g.entries = append(g.entries, re)
		switch f.Op {
		case alphasfile.OpCreate:
			g.creates = append(g.creates, re)
		case alphasfile.OpMerge:
			g.merges = append(g.merges, re)
		case alphasfile.OpRegion:
			marker, err := resolveRegionMarker(f.Owner, f.Name)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", fileRefLabel(f), err)
			}
			re.marker = marker
			g.regions = append(g.regions, re)
		default:
			panic("zordon: unknown workspace file op " + string(f.Op))
		}
	}

	if err := checkActiveAncestorConflicts(groups); err != nil {
		return nil, err
	}

	// Attach previous ledger entries. If a previously recorded path is now
	// denied (e.g. a new service protects that subtree) or otherwise blocked,
	// leave the file untouched, warn via keep-modified, and drop ALL raw paths
	// for it from the next ledger so apply recovers cleanly.
	blockedStale := make(map[string]*PlannedAction)
	recordBlockedStale := func(relPath, owner string, resolveErr error) {
		key := strings.ToLower(relPath)
		if existing, exists := blockedStale[key]; exists {
			existing.prevPaths = append(existing.prevPaths, relPath)
			return
		}
		blockedStale[key] = &PlannedAction{
			RelPath:      relPath,
			Kind:         ActionKeepModified,
			Owners:       []string{displayOwner(owner)},
			KeptModified: []string{"path is no longer writable: " + resolveErr.Error()},
			prevPaths:    []string{relPath},
		}
	}
	attachLedgerGroup := func(canon string, target zfs.Path, rel string) *wsTargetGroup {
		if existing, ok := groups[canon]; ok && len(existing.entries) > 0 && existing.relPath != rel {
			if !sameExistingInode(target.String(), existing.target.String()) {
				staleKey := "stale:" + rel
				return getGroup(staleKey, target, rel)
			}
		}
		return getGroup(canon, target, rel)
	}
	for _, ce := range prevLedger.Creates {
		target, rel, canon, err := resolveLedgerPath(builder, inv.Dir, ce.Path)
		if err != nil {
			recordBlockedStale(ce.Path, ce.Owner, err)
			continue
		}
		g := attachLedgerGroup(canon, target, rel)
		g.pCreates = append(g.pCreates, ce)
		g.prevPaths = append(g.prevPaths, ce.Path)
	}
	for _, re := range prevLedger.Regions {
		target, rel, canon, err := resolveLedgerPath(builder, inv.Dir, re.Path)
		if err != nil {
			recordBlockedStale(re.Path, re.Owner, err)
			continue
		}
		g := attachLedgerGroup(canon, target, rel)
		g.pRegions = append(g.pRegions, re)
		g.prevPaths = append(g.prevPaths, re.Path)
	}
	for _, me := range prevLedger.Merges {
		target, rel, canon, err := resolveLedgerPath(builder, inv.Dir, me.Path)
		if err != nil {
			recordBlockedStale(me.Path, me.Owner, err)
			continue
		}
		g := attachLedgerGroup(canon, target, rel)
		g.pMerges = append(g.pMerges, me)
		g.prevPaths = append(g.prevPaths, me.Path)
	}

	ordered := make([]*wsTargetGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	slices.SortFunc(ordered, func(a, b *wsTargetGroup) int {
		return cmp.Or(strings.Compare(a.relPath, b.relPath), strings.Compare(a.canon, b.canon))
	})

	for _, g := range ordered {
		shadowed, err := validateTargetGroup(g)
		if err != nil {
			return nil, err
		}
		plan.Shadowed = append(plan.Shadowed, shadowed...)
		if len(g.entries) > 0 {
			if fi, statErr := zfs.Lstat(g.target.String()); statErr == nil && fi.IsDir() {
				return nil, fmt.Errorf("workspace file path conflict: %s already exists as a directory", g.relPath)
			}
		}
	}

	willDelete := make(map[string]bool)
	for _, g := range ordered {
		var (
			action PlannedAction
			err    error
		)
		switch {
		case len(g.creates) > 0:
			action, err = planCreate(g, opts.Force)
		case len(g.merges) > 0:
			action, err = planMerge(g)
		case len(g.regions) > 0:
			action, err = planRegion(g)
		case len(g.pCreates) > 0:
			action, err = planStaleCreate(g)
		case len(g.pRegions) > 0:
			action, err = planStaleRegion(g)
		case len(g.pMerges) > 0:
			action, err = planStaleMerge(g)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		action.prevPaths = g.prevPaths
		if action.Kind == ActionDelete {
			willDelete[g.canon] = true
		}
		plan.Actions = append(plan.Actions, action)
	}

	if err := checkDiskPathConflicts(inv.Dir, ordered, willDelete); err != nil {
		return nil, err
	}

	if len(blockedStale) > 0 {
		keys := make([]string, 0, len(blockedStale))
		for k := range blockedStale {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			plan.Actions = append(plan.Actions, *blockedStale[k])
		}
		slices.SortFunc(plan.Actions, func(a, b PlannedAction) int {
			return strings.Compare(a.RelPath, b.RelPath)
		})
	}

	return plan, nil
}

// ExecuteWorkspacePlan applies every planned action and updates the ownership
// ledger. If an I/O error occurs partway through, the partial ledger reflecting
// completed actions is still persisted so no orphaned files leak.
func ExecuteWorkspacePlan(plan *WorkspacePlan, log *zlog.Logger, out io.Writer, showDiff bool) error {
	if plan == nil {
		return nil
	}
	if len(plan.Actions) == 0 && (plan.prevLedger == nil || plan.prevLedger.isEmpty()) {
		return nil
	}

	printShadowed(plan.Shadowed, out)

	liveLedger := plan.prevLedger.clone()
	persistLedger := func() error {
		liveLedger.pruneOrphanCreatedDirs(plan.wsDir)
		nextBytes, err := marshalWorkspaceFilesLedger(liveLedger)
		if err != nil {
			return err
		}
		if bytes.Equal(plan.prevLedgerBytes, nextBytes) {
			return nil
		}
		return writeWorkspaceFilesLedger(plan.stateDir, liveLedger)
	}

	changed := 0
	unchanged := 0
	var execErr error
	for _, a := range plan.Actions {
		switch a.Kind {
		case ActionUnchanged:
			unchanged++
			liveLedger.replacePaths(a.prevPaths, a.RelPath, a.nextCreates, a.nextRegions, a.nextMerges)

		case ActionKeepModified:
			changed++
			fmt.Fprintf(out, "  kept modified %s (%s)\n", a.RelPath, strings.Join(a.KeptModified, ", "))
			log.Warn("zordon", "workspace file kept modified: %s (%s)", a.RelPath, strings.Join(a.KeptModified, ", "))
			liveLedger.replacePaths(a.prevPaths, a.RelPath, a.nextCreates, a.nextRegions, a.nextMerges)

		case ActionKeepPreExisting:
			changed++
			fmt.Fprintf(out, "  kept %s (existed before import; not deleted)\n", a.RelPath)
			log.Info("zordon", "workspace file kept: %s (existed before import)", a.RelPath)
			liveLedger.replacePaths(a.prevPaths, a.RelPath, nil, nil, nil)

		case ActionDelete:
			removed, modified, err := zfs.SafeRemoveFile(a.Target, a.ExpectedSHA256)
			if err != nil {
				execErr = fmt.Errorf("workspace file %s: %w", a.RelPath, err)
				break
			}
			if modified {
				changed++
				fmt.Fprintf(out, "  kept modified %s (modified locally)\n", a.RelPath)
				log.Warn("zordon", "workspace file kept modified: %s", a.Target.Real())
				liveLedger.replacePaths(a.prevPaths, a.RelPath, nil, nil, nil)
				continue
			}
			if removed {
				changed++
				pruned, perr := zfs.PruneOwnedEmptyParents(plan.wsDir, filepath.Dir(a.Target.String()), liveLedger.ownedDirsMap())
				if perr != nil {
					log.Warn("zordon", "prune empty dirs under %s: %v", a.RelPath, perr)
				}
				liveLedger.removeCreatedDirs(pruned)
				fmt.Fprintf(out, "  deleted %s\n", a.RelPath)
				log.Info("zordon", "workspace file deleted: %s", a.Target.Real())
				if showDiff {
					if d := formatUnifiedDiff(a.RelPath, a.BeforeExisted, a.Before, true, nil); d != "" {
						fmt.Fprint(out, d)
					}
				}
			}
			liveLedger.replacePaths(a.prevPaths, a.RelPath, nil, nil, nil)

		case ActionCreate, ActionUpdate, ActionMerge, ActionRegion, ActionRemoveRegion, ActionRemoveMerge:
			abs := a.Target.Real()
			if len(a.nextCreates) > 0 || len(a.nextRegions) > 0 || len(a.nextMerges) > 0 {
				createdDirs, err := zfs.EnsureDirTrack(plan.wsDir, filepath.Dir(a.Target.String()))
				if err != nil {
					execErr = fmt.Errorf("workspace file %s: %w", a.RelPath, err)
					break
				}
				liveLedger.addCreatedDirs(createdDirs)
			} else if err := zfs.EnsureDir(filepath.Dir(abs)); err != nil {
				execErr = fmt.Errorf("workspace file %s: %w", a.RelPath, err)
				break
			}
			var err error
			if a.KeepMode {
				err = a.Target.WriteAtomicKeepingMode(a.After)
			} else {
				err = a.Target.WriteAtomic(a.After)
			}
			if err != nil {
				execErr = fmt.Errorf("workspace file %s: %w", a.RelPath, err)
				break
			}
			changed++
			fmt.Fprintf(out, "  %s %s\n", actionVerb(a.Kind, a.BeforeExisted), a.RelPath)
			for _, note := range a.Notes {
				fmt.Fprintf(out, "  note %s: %s\n", a.RelPath, note)
				log.Warn("zordon", "workspace file %s: %s", a.RelPath, note)
			}
			if len(a.KeptModified) > 0 {
				fmt.Fprintf(out, "  kept modified keys in %s (%s)\n", a.RelPath, strings.Join(a.KeptModified, ", "))
				log.Warn("zordon", "workspace file kept modified keys in %s: %s", abs, strings.Join(a.KeptModified, ", "))
			}
			log.Info("zordon", "workspace file %s: %s (%d bytes)", a.Kind, abs, len(a.After))
			if showDiff {
				if d := formatUnifiedDiff(a.RelPath, a.BeforeExisted, a.Before, false, a.After); d != "" {
					fmt.Fprint(out, d)
				}
			}
			liveLedger.replacePaths(a.prevPaths, a.RelPath, a.nextCreates, a.nextRegions, a.nextMerges)

		default:
			panic("zordon: unknown planned action kind " + string(a.Kind))
		}
		if execErr != nil {
			break
		}
	}

	if lerr := persistLedger(); lerr != nil {
		if execErr != nil {
			return fmt.Errorf("%w (also failed to save workspace ledger: %v)", execErr, lerr)
		}
		return lerr
	}
	if execErr != nil {
		return execErr
	}
	if changed == 0 && unchanged > 0 && plan.activeCount > 0 {
		fmt.Fprintf(out, "workspace files: %d already up to date\n", unchanged)
	}
	return nil
}

// reservedStateDirs are the subtrees of a workspace's state dir that a
// generated file may never land in.
//
// src and bin belong to somebody else: src/<svc> is a git working tree, where
// a stray file would show up in that service's `git status` and risk being
// committed to its branch, and bin is build output alpha recreates.
//
// etc and var are excluded for a different reason. They are the right place
// for generated config — but the service-level file{} block already owns them,
// with the full resolved graph in scope, and alpha REMOVES the files it wrote
// there when it shuts down. A workspace file in that space would be deleted by
// a `zordon stop` it has nothing to do with.
var reservedStateDirs = []string{"src", "bin", "etc", "var"}

// reservedStateFiles are zordon's own bookkeeping inside a workspace dir.
var reservedStateFiles = []string{
	invocation.WorkspaceMarker,
	alphasfile.LockFileName,
	"alpha.lock",
	"alpha.log",
	upstreamFileName,
	workspaceFilesLedgerName,
}

const importedRegionPrefix = "import:"

type wsResolvedEntry struct {
	file    *alphasfile.WorkspaceFile
	target  zfs.Path
	relPath string
	canon   string
	marker  string
}

type wsTargetGroup struct {
	target    zfs.Path
	relPath   string
	canon     string
	entries   []*wsResolvedEntry
	creates   []*wsResolvedEntry
	merges    []*wsResolvedEntry
	regions   []*wsResolvedEntry
	pCreates  []ledgerCreateEntry
	pRegions  []ledgerRegionEntry
	pMerges   []ledgerMergeEntry
	prevPaths []string
}

func checkActiveAncestorConflicts(groups map[string]*wsTargetGroup) error {
	// Characters like '-' and '.' sort before '/', so keep scanning while
	// activeCanons[j] shares activeCanons[i] as a prefix.
	activeCanons := make([]string, 0, len(groups))
	for k := range groups {
		activeCanons = append(activeCanons, k)
	}
	slices.Sort(activeCanons)
	sep := string(filepath.Separator)
	for i := 0; i < len(activeCanons); i++ {
		prefix := activeCanons[i] + sep
		for j := i + 1; j < len(activeCanons) && strings.HasPrefix(activeCanons[j], activeCanons[i]); j++ {
			if !strings.HasPrefix(activeCanons[j], prefix) {
				continue
			}
			ga, gb := groups[activeCanons[i]], groups[activeCanons[j]]
			return fmt.Errorf(
				"workspace file path conflict: %s (%s) is an ancestor of %s (%s)",
				ga.relPath, fileRefLabel(ga.entries[0].file),
				gb.relPath, fileRefLabel(gb.entries[0].file),
			)
		}
	}

	// Reject case-variant parent directory spellings across active targets
	// (e.g. "docs/a.md" and "DOCS/b.md") so directory tracking stays consistent
	// on both case-sensitive and case-insensitive filesystems.
	type seenDir struct {
		exact string
		label string
	}
	parentDirs := make(map[string]seenDir)
	for _, k := range activeCanons {
		g := groups[k]
		if len(g.entries) == 0 {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(g.relPath)))
		for dir != "." && dir != "" && dir != "/" {
			fold := strings.ToLower(dir)
			if prev, ok := parentDirs[fold]; ok && prev.exact != dir {
				return fmt.Errorf(
					"workspace file directory case conflict: %s (%s) and %s (%s) collide on case-insensitive filesystems",
					prev.exact, prev.label, dir, fileRefLabel(g.entries[0].file),
				)
			}
			parentDirs[fold] = seenDir{exact: dir, label: fileRefLabel(g.entries[0].file)}
			next := filepath.ToSlash(filepath.Dir(filepath.FromSlash(dir)))
			if next == dir {
				break
			}
			dir = next
		}
	}
	return nil
}

func validateTargetGroup(g *wsTargetGroup) ([]ShadowedFile, error) {
	if len(g.creates) > 0 && len(g.merges) > 0 {
		return nil, fmt.Errorf(
			"workspace file conflict on %s: %s (create) cannot share a target with %s (merge)",
			g.relPath, fileRefLabel(g.creates[0].file), fileRefLabel(g.merges[0].file),
		)
	}
	if len(g.creates) > 0 && len(g.regions) > 0 {
		return nil, fmt.Errorf(
			"workspace file conflict on %s: %s (create) cannot share a target with %s (region)",
			g.relPath, fileRefLabel(g.creates[0].file), fileRefLabel(g.regions[0].file),
		)
	}
	if len(g.merges) > 0 && len(g.regions) > 0 {
		return nil, fmt.Errorf(
			"workspace file conflict on %s: %s (merge) cannot share a target with %s (region)",
			g.relPath, fileRefLabel(g.merges[0].file), fileRefLabel(g.regions[0].file),
		)
	}

	var shadowed []ShadowedFile
	if len(g.creates) > 1 {
		byOwner := make(map[string]*wsResolvedEntry, len(g.creates))
		for _, c := range g.creates {
			if prev, dup := byOwner[c.file.Owner]; dup {
				return nil, fmt.Errorf(
					"workspace.file %q and %q both target %s; declaration order would decide the result",
					prev.file.Name, c.file.Name, g.target.Real(),
				)
			}
			byOwner[c.file.Owner] = c
		}
	}

	// Reject case-variant path collisions across ALL operations (create, merge,
	// region) so paths like a.json and A.json never silently misroute across
	// case-sensitive and case-insensitive filesystems.
	if len(g.entries) > 1 {
		first := g.entries[0]
		for _, e := range g.entries[1:] {
			if e.relPath != first.relPath {
				return nil, fmt.Errorf(
					"workspace file case conflict: %s (%s) and %s (%s) collide on case-insensitive filesystems",
					first.relPath, fileRefLabel(first.file), e.relPath, fileRefLabel(e.file),
				)
			}
		}
	}

	if len(g.creates) > 1 {
		winner := g.creates[len(g.creates)-1]
		for _, s := range g.creates[:len(g.creates)-1] {
			shadowed = append(shadowed, ShadowedFile{
				Path:          g.relPath,
				ShadowedOwner: displayOwner(s.file.Owner),
				ShadowedFile:  s.file.Name,
				WinnerOwner:   displayOwner(winner.file.Owner),
				WinnerFile:    winner.file.Name,
			})
		}
	}

	if len(g.merges) > 1 {
		baseFmt := g.merges[0].file.Format
		for i := 1; i < len(g.merges); i++ {
			if g.merges[i].file.Format != baseFmt {
				return nil, fmt.Errorf(
					"workspace merge format conflict on %s: %s uses %s while %s uses %s",
					g.relPath, fileRefLabel(g.merges[0].file), baseFmt, fileRefLabel(g.merges[i].file), g.merges[i].file.Format,
				)
			}
		}
		for i := 0; i < len(g.merges); i++ {
			aMap, _ := g.merges[i].file.Data.(map[string]any)
			for j := i + 1; j < len(g.merges); j++ {
				bMap, _ := g.merges[j].file.Data.(map[string]any)
				if err := zdoc.CheckMergeConflict(aMap, bMap); err != nil {
					return nil, fmt.Errorf(
						"workspace merge conflict on %s between %s and %s: %w",
						g.relPath, fileRefLabel(g.merges[i].file), fileRefLabel(g.merges[j].file), err,
					)
				}
			}
		}
	}

	if len(g.regions) > 1 {
		seenMarkers := make(map[string]*wsResolvedEntry, len(g.regions))
		for _, r := range g.regions {
			if prev, dup := seenMarkers[r.marker]; dup {
				return nil, fmt.Errorf(
					"workspace region conflict on %s: %s and %s share region marker %q",
					g.relPath, fileRefLabel(prev.file), fileRefLabel(r.file), r.marker,
				)
			}
			seenMarkers[r.marker] = r
		}
	}
	return shadowed, nil
}

func checkDiskPathConflicts(wsDir string, ordered []*wsTargetGroup, willDelete map[string]bool) error {
	absBase, err := filepath.Abs(wsDir)
	if err != nil {
		return err
	}
	for _, g := range ordered {
		if len(g.entries) == 0 {
			continue
		}
		for cur := filepath.Dir(g.target.String()); cur != absBase && zfs.Within(absBase, cur); cur = filepath.Dir(cur) {
			fi, statErr := zfs.Lstat(cur)
			if statErr != nil {
				if zfs.IsMissingErr(statErr) {
					continue
				}
				return fmt.Errorf("inspect ancestor of %s: %w", g.relPath, statErr)
			}
			if fi.IsDir() {
				break
			}
			if fi.Mode()&fs.ModeSymlink != 0 {
				if sfi, serr := zfs.Stat(cur); serr == nil && sfi.IsDir() {
					break
				}
			}
			realCur, rerr := zfs.EvalExisting(cur)
			if rerr == nil && willDelete[canonicalPathKey(realCur)] {
				continue
			}
			ancRel, _ := filepath.Rel(absBase, cur)
			return fmt.Errorf(
				"workspace file path conflict: %s cannot be created because ancestor %s exists and is not a directory",
				g.relPath, filepath.ToSlash(ancRel),
			)
		}
	}
	return nil
}

func planCreate(g *wsTargetGroup, force bool) (PlannedAction, error) {
	winner := g.creates[len(g.creates)-1]
	old, existed, err := readIfPresent(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(winner.file), err)
	}
	next := []byte(winner.file.Body)
	var nextCreates []ledgerCreateEntry
	var notes []string
	switch {
	case winner.file.Owner != "":
		managedPure, preExisted, err := classifyPriorForCreate(g, old, existed)
		if err != nil {
			return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(winner.file), err)
		}
		if existed && !managedPure && !bytes.Equal(old, next) {
			if !force {
				return PlannedAction{}, fmt.Errorf(
					"workspace file %q already exists and is not managed by zordon (declared by %q); remove it or re-run with --force to overwrite",
					g.relPath, winner.file.Owner,
				)
			}
			preExisted = true
			notes = append(notes, "overwriting pre-existing unmanaged file (--force); will not be deleted if import is removed")
		}
		nextCreates = []ledgerCreateEntry{{
			Owner:      winner.file.Owner,
			Path:       g.relPath,
			SHA256:     sha256Hex(next),
			PreExisted: preExisted,
		}}
	case len(g.creates) > 1:
		// Entrypoint shadows an imported create: preserve provenance so later
		// removing the entrypoint override cleanly unshadows the import
		// without tripping unmanaged-file refusal or flipping PreExisted.
		preExisted := false
		if existed {
			if len(g.pCreates) > 0 {
				preExisted = g.pCreates[len(g.pCreates)-1].PreExisted
			} else if !anyPrevRegionCreated(g.pRegions) && !anyPrevMergeCreated(g.pMerges) {
				preExisted = true
			}
		}
		nextCreates = []ledgerCreateEntry{{
			Owner:      "",
			Path:       g.relPath,
			SHA256:     sha256Hex(next),
			PreExisted: preExisted,
		}}
	}
	kind := ActionCreate
	if existed {
		if bytes.Equal(old, next) {
			kind = ActionUnchanged
		} else {
			kind = ActionUpdate
		}
	}
	return PlannedAction{
		Target:        g.target,
		RelPath:       g.relPath,
		Kind:          kind,
		Owners:        []string{displayOwner(winner.file.Owner)},
		Before:        old,
		BeforeExisted: existed,
		After:         next,
		Notes:         notes,
		nextCreates:   nextCreates,
	}, nil
}

// classifyPriorForCreate determines whether an existing file on disk is purely
// zordon-owned (safe to replace without --force) and what PreExisted flag the
// next ledger entry should carry.
func classifyPriorForCreate(g *wsTargetGroup, old []byte, existed bool) (managedPure, preExisted bool, err error) {
	if !existed {
		return true, false, nil
	}
	if len(g.pCreates) > 0 {
		return true, g.pCreates[len(g.pCreates)-1].PreExisted, nil
	}
	if len(g.pRegions) > 0 && anyPrevRegionCreated(g.pRegions) {
		cur := old
		for _, pr := range g.pRegions {
			updated, _, rerr := zdoc.RemoveRegion(cur, pr.Marker, pr.Comment)
			if rerr != nil {
				return false, true, fmt.Errorf("inspect prior region %q in %s: %w", pr.Marker, g.relPath, rerr)
			}
			cur = updated
		}
		if strings.TrimSpace(string(cur)) == "" {
			return true, false, nil
		}
		return false, true, nil
	}
	if len(g.pMerges) > 0 && anyPrevMergeCreated(g.pMerges) {
		cur := old
		var kept []string
		for _, fm := range mergeEntriesByFormat(g.pMerges) {
			updated, k, _, merr := zdoc.RemoveMergeKeys(cur, fm.owned, fm.format)
			if merr != nil {
				return false, true, fmt.Errorf("inspect prior merge keys in %s: %w", g.relPath, merr)
			}
			cur = updated
			kept = append(kept, k...)
		}
		if len(kept) == 0 {
			decoded, derr := zdoc.Decode(cur, g.pMerges[0].Format)
			if derr == nil && len(decoded) == 0 {
				return true, false, nil
			}
		}
		return false, true, nil
	}
	return false, true, nil
}

func planMerge(g *wsTargetGroup) (PlannedAction, error) {
	old, existed, err := readIfPresent(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(g.merges[0].file), err)
	}
	cur := old
	if existed && len(g.pCreates) > 0 && len(g.pRegions) == 0 && len(g.pMerges) == 0 {
		prior := g.pCreates[len(g.pCreates)-1]
		if !prior.PreExisted && sha256Hex(old) == strings.ToLower(prior.SHA256) {
			cur = nil
		}
	}

	if existed && len(g.pRegions) > 0 {
		for _, pr := range g.pRegions {
			updated, _, err := zdoc.RemoveRegion(cur, pr.Marker, pr.Comment)
			if err != nil {
				return PlannedAction{}, fmt.Errorf("clean prior region %q before merge in %s: %w", pr.Marker, g.relPath, err)
			}
			cur = updated
		}
	}

	var activeOwned map[string]any
	for _, m := range g.merges {
		if patch, ok := m.file.Data.(map[string]any); ok {
			activeOwned = unionOwnedLeaves(activeOwned, zdoc.MergeLeafValues(patch))
		}
	}
	var keptModified []string
	if existed {
		for _, fm := range mergeEntriesByFormat(g.pMerges) {
			staleOwned := subtractOwnedLeaves(fm.owned, activeOwned)
			if len(staleOwned) == 0 {
				continue
			}
			updated, kept, _, err := zdoc.RemoveMergeKeys(cur, staleOwned, fm.format)
			if err != nil {
				return PlannedAction{}, fmt.Errorf("clean stale merge keys in %s: %w", g.relPath, err)
			}
			cur = updated
			keptModified = append(keptModified, kept...)
		}
	}
	owners := make([]string, 0, len(g.merges))
	createdFile := !existed || anyPrevMergeCreated(g.pMerges) || anyPrevRegionCreated(g.pRegions) || anyPrevCreateOwnedFile(g.pCreates)
	var nextMerges []ledgerMergeEntry
	for _, m := range g.merges {
		cur, err = zdoc.Merge(cur, m.file.Data, m.file.Format)
		if err != nil {
			return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(m.file), err)
		}
		owners = append(owners, displayOwner(m.file.Owner))
		if m.file.Owner != "" {
			patch, _ := m.file.Data.(map[string]any)
			nextMerges = append(nextMerges, ledgerMergeEntry{
				Owner:       m.file.Owner,
				Path:        g.relPath,
				Format:      m.file.Format,
				Owned:       zdoc.MergeLeafValues(patch),
				CreatedFile: createdFile,
			})
		}
	}
	kind := ActionMerge
	if existed && bytes.Equal(old, cur) {
		if len(keptModified) > 0 {
			kind = ActionKeepModified
		} else {
			kind = ActionUnchanged
		}
	}
	return PlannedAction{
		Target:        g.target,
		RelPath:       g.relPath,
		Kind:          kind,
		Owners:        dedupStrings(owners),
		Before:        old,
		BeforeExisted: existed,
		After:         cur,
		KeepMode:      true,
		KeptModified:  keptModified,
		nextMerges:    nextMerges,
	}, nil
}

func planRegion(g *wsTargetGroup) (PlannedAction, error) {
	old, existed, err := readIfPresent(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(g.regions[0].file), err)
	}
	cur := old
	if existed && len(g.pCreates) > 0 && len(g.pRegions) == 0 && len(g.pMerges) == 0 {
		prior := g.pCreates[len(g.pCreates)-1]
		if !prior.PreExisted && sha256Hex(old) == strings.ToLower(prior.SHA256) {
			cur = nil
		}
	}
	var keptModified []string
	if existed && len(g.pMerges) > 0 {
		for _, fm := range mergeEntriesByFormat(g.pMerges) {
			updated, kept, changed, err := zdoc.RemoveMergeKeys(cur, fm.owned, fm.format)
			if err != nil {
				return PlannedAction{}, fmt.Errorf("clean prior merge keys before region in %s: %w", g.relPath, err)
			}
			if changed {
				cur = updated
			}
			keptModified = append(keptModified, kept...)
		}
	}
	activeMarkers := make(map[string]string, len(g.regions))
	for _, r := range g.regions {
		activeMarkers[r.marker] = effectiveRegionComment(r.file.Comment)
	}
	if existed {
		for _, pr := range g.pRegions {
			if activeComment, ok := activeMarkers[pr.Marker]; ok && activeComment == effectiveRegionComment(pr.Comment) {
				continue
			}
			updated, _, err := zdoc.RemoveRegion(cur, pr.Marker, pr.Comment)
			if err != nil {
				return PlannedAction{}, fmt.Errorf("clean stale region %q in %s: %w", pr.Marker, g.relPath, err)
			}
			cur = updated
		}
	}
	owners := make([]string, 0, len(g.regions))
	createdFile := !existed || anyPrevRegionCreated(g.pRegions) || anyPrevMergeCreated(g.pMerges) || anyPrevCreateOwnedFile(g.pCreates)
	var nextRegions []ledgerRegionEntry
	for _, r := range g.regions {
		cur, err = zdoc.Region(cur, r.marker, r.file.Body, r.file.Comment)
		if err != nil {
			return PlannedAction{}, fmt.Errorf("%s: %w", fileRefLabel(r.file), err)
		}
		owners = append(owners, displayOwner(r.file.Owner))
		if r.file.Owner != "" {
			nextRegions = append(nextRegions, ledgerRegionEntry{
				Owner:       r.file.Owner,
				Path:        g.relPath,
				Marker:      r.marker,
				Comment:     effectiveRegionComment(r.file.Comment),
				CreatedFile: createdFile,
			})
		}
	}
	kind := ActionRegion
	if existed && bytes.Equal(old, cur) {
		if len(keptModified) > 0 {
			kind = ActionKeepModified
		} else {
			kind = ActionUnchanged
		}
	}
	return PlannedAction{
		Target:        g.target,
		RelPath:       g.relPath,
		Kind:          kind,
		Owners:        dedupStrings(owners),
		Before:        old,
		BeforeExisted: existed,
		After:         cur,
		KeepMode:      true,
		KeptModified:  keptModified,
		nextRegions:   nextRegions,
	}, nil
}

func planStaleCreate(g *wsTargetGroup) (PlannedAction, error) {
	stale := g.pCreates[len(g.pCreates)-1]
	linfo, lerr := zfs.Lstat(g.target.String())
	if lerr != nil {
		if zfs.IsMissingErr(lerr) {
			return PlannedAction{
				Target:  g.target,
				RelPath: g.relPath,
				Kind:    ActionUnchanged,
				Owners:  []string{displayOwner(stale.Owner)},
			}, nil
		}
		return PlannedAction{}, fmt.Errorf("inspect stale file %s: %w", g.relPath, lerr)
	}
	if stale.PreExisted || stale.Owner == "" {
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionKeepPreExisting,
			Owners:  []string{displayOwner(stale.Owner)},
		}, nil
	}
	if !linfo.Mode().IsRegular() {
		return PlannedAction{
			Target:       g.target,
			RelPath:      g.relPath,
			Kind:         ActionKeepModified,
			Owners:       []string{displayOwner(stale.Owner)},
			KeptModified: []string{"no longer a regular file"},
		}, nil
	}
	old, err := zfs.Read(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("read stale file %s: %w", g.relPath, err)
	}
	if sha256Hex(old) != strings.ToLower(stale.SHA256) {
		return PlannedAction{
			Target:        g.target,
			RelPath:       g.relPath,
			Kind:          ActionKeepModified,
			Owners:        []string{displayOwner(stale.Owner)},
			Before:        old,
			BeforeExisted: true,
			KeptModified:  []string{"modified locally"},
		}, nil
	}
	return PlannedAction{
		Target:         g.target,
		RelPath:        g.relPath,
		Kind:           ActionDelete,
		Owners:         []string{displayOwner(stale.Owner)},
		Before:         old,
		BeforeExisted:  true,
		ExpectedSHA256: stale.SHA256,
	}, nil
}

func planStaleRegion(g *wsTargetGroup) (PlannedAction, error) {
	owners := make([]string, 0, len(g.pRegions))
	for _, pr := range g.pRegions {
		owners = append(owners, displayOwner(pr.Owner))
	}
	state, err := inspectRegularTarget(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("inspect %s for region cleanup: %w", g.relPath, err)
	}
	switch state {
	case targetMissing:
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionUnchanged,
			Owners:  dedupStrings(owners),
		}, nil
	case targetNonRegular:
		return PlannedAction{
			Target:       g.target,
			RelPath:      g.relPath,
			Kind:         ActionKeepModified,
			Owners:       dedupStrings(owners),
			KeptModified: []string{"no longer a regular file"},
		}, nil
	}
	old, existed, err := readIfPresent(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("read %s for region cleanup: %w", g.relPath, err)
	}
	if !existed {
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionUnchanged,
			Owners:  dedupStrings(owners),
		}, nil
	}
	cur := old
	anyRemoved := false
	for _, pr := range g.pRegions {
		updated, removed, err := zdoc.RemoveRegion(cur, pr.Marker, pr.Comment)
		if err != nil {
			return PlannedAction{}, fmt.Errorf("remove region %q from %s: %w", pr.Marker, g.relPath, err)
		}
		if removed {
			anyRemoved = true
			cur = updated
		}
	}
	if !anyRemoved {
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionUnchanged,
			Owners:  dedupStrings(owners),
		}, nil
	}
	if strings.TrimSpace(string(cur)) == "" && anyPrevRegionCreated(g.pRegions) && isRegularFile(g.target.String()) {
		return PlannedAction{
			Target:         g.target,
			RelPath:        g.relPath,
			Kind:           ActionDelete,
			Owners:         dedupStrings(owners),
			Before:         old,
			BeforeExisted:  true,
			ExpectedSHA256: sha256Hex(old),
		}, nil
	}
	return PlannedAction{
		Target:        g.target,
		RelPath:       g.relPath,
		Kind:          ActionRemoveRegion,
		Owners:        dedupStrings(owners),
		Before:        old,
		BeforeExisted: true,
		After:         cur,
		KeepMode:      true,
	}, nil
}

func planStaleMerge(g *wsTargetGroup) (PlannedAction, error) {
	owners := make([]string, 0, len(g.pMerges))
	for _, pm := range g.pMerges {
		owners = append(owners, displayOwner(pm.Owner))
	}
	state, err := inspectRegularTarget(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("inspect %s for merge cleanup: %w", g.relPath, err)
	}
	switch state {
	case targetMissing:
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionUnchanged,
			Owners:  dedupStrings(owners),
		}, nil
	case targetNonRegular:
		return PlannedAction{
			Target:       g.target,
			RelPath:      g.relPath,
			Kind:         ActionKeepModified,
			Owners:       dedupStrings(owners),
			KeptModified: []string{"no longer a regular file"},
		}, nil
	}
	old, existed, err := readIfPresent(g.target.String())
	if err != nil {
		return PlannedAction{}, fmt.Errorf("read %s for merge cleanup: %w", g.relPath, err)
	}
	if !existed {
		return PlannedAction{
			Target:  g.target,
			RelPath: g.relPath,
			Kind:    ActionUnchanged,
			Owners:  dedupStrings(owners),
		}, nil
	}
	cur := old
	anyChanged := false
	var keptModified []string
	for _, fm := range mergeEntriesByFormat(g.pMerges) {
		updated, kept, changed, err := zdoc.RemoveMergeKeys(cur, fm.owned, fm.format)
		if err != nil {
			return PlannedAction{}, fmt.Errorf("remove merge keys from %s: %w", g.relPath, err)
		}
		if changed {
			anyChanged = true
			cur = updated
		}
		keptModified = append(keptModified, kept...)
	}
	if len(keptModified) == 0 && anyPrevMergeCreated(g.pMerges) && isRegularFile(g.target.String()) {
		decoded, decErr := zdoc.Decode(cur, g.pMerges[0].Format)
		if decErr == nil && len(decoded) == 0 {
			return PlannedAction{
				Target:         g.target,
				RelPath:        g.relPath,
				Kind:           ActionDelete,
				Owners:         dedupStrings(owners),
				Before:         old,
				BeforeExisted:  true,
				ExpectedSHA256: sha256Hex(old),
			}, nil
		}
	}
	if !anyChanged {
		kind := ActionUnchanged
		if len(keptModified) > 0 {
			kind = ActionKeepModified
		}
		return PlannedAction{
			Target:        g.target,
			RelPath:       g.relPath,
			Kind:          kind,
			Owners:        dedupStrings(owners),
			Before:        old,
			BeforeExisted: true,
			KeptModified:  keptModified,
		}, nil
	}
	return PlannedAction{
		Target:        g.target,
		RelPath:       g.relPath,
		Kind:          ActionRemoveMerge,
		Owners:        dedupStrings(owners),
		Before:        old,
		BeforeExisted: true,
		After:         cur,
		KeepMode:      true,
		KeptModified:  keptModified,
	}, nil
}

// renderWorkspacePlan prints the planned workspace file operations without
// modifying disk or persisting the ledger (used for --dry-run).
func renderWorkspacePlan(plan *WorkspacePlan, out io.Writer, showDiff bool) {
	if plan == nil || len(plan.Actions) == 0 {
		return
	}
	printShadowed(plan.Shadowed, out)

	changed := 0
	unchanged := 0
	for _, a := range plan.Actions {
		switch a.Kind {
		case ActionUnchanged:
			unchanged++
		case ActionKeepModified:
			changed++
			fmt.Fprintf(out, "  [dry-run] keep-modified %s (%s)\n", a.RelPath, strings.Join(a.KeptModified, ", "))
		case ActionKeepPreExisting:
			changed++
			fmt.Fprintf(out, "  [dry-run] keep %s (existed before import; not deleted)\n", a.RelPath)
		case ActionDelete:
			changed++
			fmt.Fprintf(out, "  [dry-run] delete %s\n", a.RelPath)
			if showDiff {
				if d := formatUnifiedDiff(a.RelPath, a.BeforeExisted, a.Before, true, nil); d != "" {
					fmt.Fprint(out, d)
				}
			}
		default:
			changed++
			fmt.Fprintf(out, "  [dry-run] %s %s\n", a.Kind, a.RelPath)
			for _, note := range a.Notes {
				fmt.Fprintf(out, "  [dry-run] note %s: %s\n", a.RelPath, note)
			}
			if len(a.KeptModified) > 0 {
				fmt.Fprintf(out, "  [dry-run] keep-modified keys in %s (%s)\n", a.RelPath, strings.Join(a.KeptModified, ", "))
			}
			if showDiff {
				if d := formatUnifiedDiff(a.RelPath, a.BeforeExisted, a.Before, false, a.After); d != "" {
					fmt.Fprint(out, d)
				}
			}
		}
	}
	if changed == 0 && unchanged > 0 && plan.activeCount > 0 {
		fmt.Fprintf(out, "workspace files: %d already up to date (dry-run)\n", unchanged)
	}
}

// applyWorkspaceFiles materializes every declared file and cleans up stale
// imported files for one workspace.
func applyWorkspaceFiles(spec *alphasfile.WorkspaceSpec, inv *invocation.InvocationState, protected []string, log *zlog.Logger, out io.Writer) error {
	plan, err := PlanWorkspaceChanges(spec, inv, protected)
	if err != nil {
		return err
	}
	return ExecuteWorkspacePlan(plan, log, out, false)
}

func printShadowed(shadowed []ShadowedFile, out io.Writer) {
	for _, s := range shadowed {
		fmt.Fprintf(out, "  shadowed %s: %s (%s) shadowed by %s (%s)\n",
			s.Path, s.ShadowedOwner, s.ShadowedFile, s.WinnerOwner, s.WinnerFile)
	}
}

func actionVerb(kind WorkspaceActionKind, existed bool) string {
	switch kind {
	case ActionCreate:
		return "created"
	case ActionUpdate:
		return "rewrote"
	case ActionMerge:
		if !existed {
			return "created"
		}
		return "merged into"
	case ActionRegion:
		if !existed {
			return "created"
		}
		return "updated the zordon region in"
	case ActionRemoveRegion:
		return "removed zordon region from"
	case ActionRemoveMerge:
		return "removed zordon keys from"
	case ActionDelete:
		return "deleted"
	default:
		return string(kind)
	}
}

func workspaceFileBuilder(inv *invocation.InvocationState, protected []string) zfs.PathBuilder {
	proj := inv.Project()
	rules := zfs.PathStrategies{zfs.ConfinedRelative()}
	for _, src := range protected {
		rules = append(rules, zfs.DenySubtree(src, "a service's source tree; declare a file{} block inside that service instead"))
	}
	// In main the workspace dir is the project root, so the whole workspaces/
	// tree sits underneath it — and none of it is main's to write to.
	if strings.EqualFold(inv.Workspace, invocation.MainWorkspace) || filepath.Clean(inv.Dir) == proj.Root() {
		rules = append(rules, zfs.DenySubtree(proj.WorkspacesDir(), "belongs to the workspaces themselves"))
	}
	rules = append(rules,
		zfs.DenyFile(proj.Alphasfile(), "zordon's own "+invocation.AlphasfileName),
		denyAlphasfileParts(proj.Root()),
		zfs.DenyFile(filepath.Join(proj.Root(), alphasfile.LockFileName), "zordon's own "+alphasfile.LockFileName),
		zfs.DenyFile(filepath.Join(proj.Root(), "zordon.mod"), "zordon's own zordon.mod"),
		zfs.DenyFile(filepath.Join(proj.Root(), "zordon.work"), "zordon's own zordon.work"),
		zfs.DenySubtree(filepath.Join(proj.Root(), ".git"), "git metadata"),
	)
	if filepath.Clean(inv.Dir) != proj.Root() {
		rules = append(rules,
			zfs.DenyFile(filepath.Join(inv.Dir, invocation.AlphasfileName), "zordon's own "+invocation.AlphasfileName),
			denyAlphasfileParts(inv.Dir),
			zfs.DenyFile(filepath.Join(inv.Dir, "zordon.mod"), "zordon's own zordon.mod"),
			zfs.DenyFile(filepath.Join(inv.Dir, "zordon.work"), "zordon's own zordon.work"),
			zfs.DenySubtree(filepath.Join(inv.Dir, ".git"), "git metadata"),
		)
	}
	for _, sub := range reservedStateDirs {
		rules = append(rules, zfs.DenySubtree(filepath.Join(inv.StateDir, sub), sub+"/, which zordon and its services own; declare a file{} block inside the service instead"))
	}
	for _, name := range reservedStateFiles {
		rules = append(rules, zfs.DenyFile(filepath.Join(inv.StateDir, name), "zordon's own "+name))
	}
	return zfs.NewPathBuilder(inv.Dir, rules)
}

func resolveWorkspaceFilePath(builder zfs.PathBuilder, wsDir, rel string) (zfs.Path, error) {
	p, err := builder.Build(rel)
	if err != nil {
		switch {
		case errors.Is(err, zfs.ErrAbsolutePath):
			return zfs.Path{}, fmt.Errorf("path %q must be relative to the workspace directory", rel)
		case errors.Is(err, zfs.ErrPathEscape):
			return zfs.Path{}, fmt.Errorf("path %q escapes the workspace directory %s (%w)", rel, wsDir, err)
		default:
			return zfs.Path{}, fmt.Errorf("path %q: %w", rel, err)
		}
	}
	return p, nil
}

func resolveLedgerPath(builder zfs.PathBuilder, wsDir, rel string) (zfs.Path, string, string, error) {
	target, err := resolveWorkspaceFilePath(builder, wsDir, rel)
	if err != nil {
		return zfs.Path{}, "", "", err
	}
	normRel, err := workspaceRelPath(wsDir, target)
	if err != nil {
		return zfs.Path{}, "", "", err
	}
	return target, normRel, canonicalPathKey(target.Real()), nil
}

// workspaceFilePath resolves a manifest path against the directory the user
// actually works in, and refuses everything that belongs to zordon or to a
// service's source tree.
func workspaceFilePath(inv *invocation.InvocationState, protected []string, rel string) (string, error) {
	p, err := resolveWorkspaceFilePath(workspaceFileBuilder(inv, protected), inv.Dir, rel)
	if err != nil {
		return "", err
	}
	return p.Real(), nil
}

func workspaceRelPath(wsDir string, target zfs.Path) (string, error) {
	absBase, err := filepath.Abs(wsDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, target.String())
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func canonicalPathKey(realPath string) string {
	return strings.ToLower(filepath.Clean(realPath))
}

func resolveRegionMarker(owner, name string) (string, error) {
	if owner == "" {
		if strings.HasPrefix(name, importedRegionPrefix) {
			return "", fmt.Errorf("region name %q may not start with %q (reserved for imported workspace fragments)", name, importedRegionPrefix)
		}
		return name, nil
	}
	return importedRegionPrefix + owner + ":" + name, nil
}

func effectiveRegionComment(comment string) string {
	if comment == "" {
		return "#"
	}
	return comment
}

func displayOwner(owner string) string {
	if owner == "" {
		return "entrypoint"
	}
	return owner
}

func fileRefLabel(f *alphasfile.WorkspaceFile) string {
	if f.Owner == "" {
		return fmt.Sprintf("workspace.file %q", f.Name)
	}
	return fmt.Sprintf("workspace import %q file %q", f.Owner, f.Name)
}

func anyPrevMergeCreated(entries []ledgerMergeEntry) bool {
	for _, e := range entries {
		if e.CreatedFile {
			return true
		}
	}
	return false
}

func anyPrevRegionCreated(entries []ledgerRegionEntry) bool {
	for _, e := range entries {
		if e.CreatedFile {
			return true
		}
	}
	return false
}

func anyPrevCreateOwnedFile(entries []ledgerCreateEntry) bool {
	for _, e := range entries {
		if !e.PreExisted {
			return true
		}
	}
	return false
}

func sameExistingInode(a, b string) bool {
	fa, errA := zfs.Lstat(a)
	if errA != nil {
		return false
	}
	fb, errB := zfs.Lstat(b)
	if errB != nil {
		return false
	}
	return zfs.SameFile(fa, fb)
}

func isRegularFile(path string) bool {
	fi, err := zfs.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

func dedupStrings(ss []string) []string {
	out := make([]string, 0, len(ss))
	seen := make(map[string]bool, len(ss))
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func readIfPresent(path string) ([]byte, bool, error) {
	state, err := inspectRegularTarget(path)
	if err != nil {
		return nil, false, err
	}
	switch state {
	case targetMissing:
		return nil, false, nil
	case targetNonRegular:
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := zfs.Read(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return b, true, nil
}

type targetFileState int

const (
	targetMissing targetFileState = iota
	targetRegular
	targetNonRegular
)

// inspectRegularTarget checks whether path exists as a regular file (or a
// symlink to a regular file) without opening FIFOs or reading directories.
func inspectRegularTarget(path string) (targetFileState, error) {
	lfi, err := zfs.Lstat(path)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return targetMissing, nil
		}
		return targetMissing, err
	}
	if lfi.Mode()&fs.ModeSymlink != 0 {
		sfi, serr := zfs.Stat(path)
		if serr != nil {
			if zfs.IsMissingErr(serr) {
				return targetNonRegular, nil
			}
			return targetMissing, serr
		}
		if !sfi.Mode().IsRegular() {
			return targetNonRegular, nil
		}
		return targetRegular, nil
	}
	if !lfi.Mode().IsRegular() {
		return targetNonRegular, nil
	}
	return targetRegular, nil
}

type groupedMerge struct {
	format zdoc.Format
	owned  map[string]any
}

func mergeEntriesByFormat(entries []ledgerMergeEntry) []groupedMerge {
	if len(entries) == 0 {
		return nil
	}
	byFmt := make(map[zdoc.Format]map[string]any)
	var order []zdoc.Format
	for _, e := range entries {
		if _, ok := byFmt[e.Format]; !ok {
			order = append(order, e.Format)
		}
		byFmt[e.Format] = unionOwnedLeaves(byFmt[e.Format], e.Owned)
	}
	out := make([]groupedMerge, 0, len(order))
	for _, f := range order {
		out = append(out, groupedMerge{format: f, owned: byFmt[f]})
	}
	return out
}

// denyAlphasfileParts rejects any Alphasfile.<name> sibling part file (or
// child path beneath one) directly inside dir, case-insensitively and across
// symlinks.
func denyAlphasfileParts(dir string) zfs.PathStrategy {
	absDir, absErr := filepath.Abs(dir)
	partPrefix := strings.ToLower(invocation.AlphasfileName) + "."
	check := func(baseDir, candidate string) bool {
		if candidate == "" {
			return false
		}
		rel, err := filepath.Rel(baseDir, candidate)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
		firstSeg, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		return strings.HasPrefix(strings.ToLower(firstSeg), partPrefix)
	}
	return zfs.PathStrategyFunc(func(d *zfs.PathDraft) error {
		if absErr != nil {
			return absErr
		}
		if err := d.EnsureReal(); err != nil {
			return err
		}
		realDir, err := zfs.EvalExisting(absDir)
		if err != nil {
			return err
		}
		if check(absDir, d.Path()) || check(realDir, d.Real()) {
			return fmt.Errorf("zfs: %q targets zordon's own %s part in %s: %w", d.Raw(), invocation.AlphasfileName, dir, zfs.ErrDeniedPath)
		}
		return nil
	})
}
