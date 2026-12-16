package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zdoc"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

const (
	workspaceFilesLedgerName    = "workspace-files.json"
	workspaceFilesLedgerVersion = 1
	maxDiffMatrixCells          = 4_000_000
)

type workspaceFilesLedger struct {
	Version     int                 `json:"version"`
	Creates     []ledgerCreateEntry `json:"creates,omitempty"`
	Regions     []ledgerRegionEntry `json:"regions,omitempty"`
	Merges      []ledgerMergeEntry  `json:"merges,omitempty"`
	JQs         []ledgerJQEntry     `json:"jqs,omitempty"`
	CreatedDirs []string            `json:"created_dirs,omitempty"`
}

type ledgerCreateEntry struct {
	Owner      string `json:"owner"`
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	PreExisted bool   `json:"pre_existed,omitempty"`
}

type ledgerRegionEntry struct {
	Owner       string `json:"owner"`
	Path        string `json:"path"`
	Marker      string `json:"marker"`
	Comment     string `json:"comment"`
	CreatedFile bool   `json:"created_file,omitempty"`
}

type ledgerMergeEntry struct {
	Owner       string         `json:"owner"`
	Path        string         `json:"path"`
	Format      zdoc.Format    `json:"format"`
	Owned       map[string]any `json:"owned"`
	CreatedFile bool           `json:"created_file,omitempty"`
}

type ledgerJQEntry struct {
	Owner       string      `json:"owner"`
	Path        string      `json:"path"`
	Format      zdoc.Format `json:"format"`
	CreatedFile bool        `json:"created_file,omitempty"`
}

func readWorkspaceFilesLedger(stateDir string) (*workspaceFilesLedger, error) {
	ledger, _, err := readWorkspaceFilesLedgerRaw(stateDir)
	return ledger, err
}

func readWorkspaceFilesLedgerRaw(stateDir string) (*workspaceFilesLedger, []byte, error) {
	empty := &workspaceFilesLedger{Version: workspaceFilesLedgerVersion}
	if strings.TrimSpace(stateDir) == "" {
		return empty, nil, nil
	}
	p := filepath.Join(stateDir, workspaceFilesLedgerName)
	b, err := zfs.Read(p)
	if err != nil {
		if zfs.IsMissingErr(err) {
			return empty, nil, nil
		}
		return nil, nil, fmt.Errorf("read %s: %w", workspaceFilesLedgerName, err)
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return empty, b, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil, fmt.Errorf("decode %s: unexpected null JSON value (remove %s to reset workspace file tracking)", workspaceFilesLedgerName, p)
	}
	var ledger workspaceFilesLedger
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&ledger); err != nil {
		return nil, nil, fmt.Errorf("decode %s: %w (remove %s to reset workspace file tracking)", workspaceFilesLedgerName, err, p)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, nil, fmt.Errorf("decode %s: unexpected trailing JSON content (remove %s to reset workspace file tracking)", workspaceFilesLedgerName, p)
		}
		return nil, nil, fmt.Errorf("decode %s: unexpected trailing JSON content: %w (remove %s to reset workspace file tracking)", workspaceFilesLedgerName, err, p)
	}
	if ledger.Version <= 0 {
		return nil, nil, fmt.Errorf("%s: invalid ledger version %d (remove %s to reset workspace file tracking)",
			workspaceFilesLedgerName, ledger.Version, p)
	}
	if ledger.Version > workspaceFilesLedgerVersion {
		return nil, nil, fmt.Errorf("%s: unsupported ledger version %d (supported up to %d); upgrade zordon to manage this workspace's files",
			workspaceFilesLedgerName, ledger.Version, workspaceFilesLedgerVersion)
	}
	if err := validateLedgerEntries(&ledger, p); err != nil {
		return nil, nil, err
	}
	for i := range ledger.Merges {
		ledger.Merges[i].Owned = zdoc.MergeLeafValuesForFormat(ledger.Merges[i].Owned, ledger.Merges[i].Format)
	}
	return &ledger, b, nil
}

func validateLedgerEntries(ledger *workspaceFilesLedger, ledgerPath string) error {
	checkPath := func(kind, raw string) error {
		if !filepath.IsLocal(raw) || filepath.Clean(raw) == "." {
			return fmt.Errorf("%s: invalid %s path %q (remove %s to reset workspace file tracking)",
				workspaceFilesLedgerName, kind, raw, ledgerPath)
		}
		return nil
	}
	checkFormat := func(kind string, f zdoc.Format) error {
		switch f {
		case zdoc.FormatJSON, zdoc.FormatYAML, zdoc.FormatTOML:
			return nil
		default:
			return fmt.Errorf("%s: invalid %s format %q (remove %s to reset workspace file tracking)",
				workspaceFilesLedgerName, kind, f, ledgerPath)
		}
	}
	for _, e := range ledger.Creates {
		if err := checkPath("create", e.Path); err != nil {
			return err
		}
	}
	for _, e := range ledger.Regions {
		if err := checkPath("region", e.Path); err != nil {
			return err
		}
		if strings.ContainsAny(e.Marker, "\r\n") {
			return fmt.Errorf("%s: invalid region marker %q (remove %s to reset workspace file tracking)",
				workspaceFilesLedgerName, e.Marker, ledgerPath)
		}
		if e.Comment != "" && strings.ContainsAny(e.Comment, " \t\r\n") {
			return fmt.Errorf("%s: invalid region comment %q (remove %s to reset workspace file tracking)",
				workspaceFilesLedgerName, e.Comment, ledgerPath)
		}
	}
	for _, e := range ledger.Merges {
		if err := checkPath("merge", e.Path); err != nil {
			return err
		}
		if err := checkFormat("merge", e.Format); err != nil {
			return err
		}
	}
	for _, e := range ledger.JQs {
		if err := checkPath("jq", e.Path); err != nil {
			return err
		}
		if err := checkFormat("jq", e.Format); err != nil {
			return err
		}
	}
	for _, d := range ledger.CreatedDirs {
		if err := checkPath("created_dir", d); err != nil {
			return err
		}
	}
	return nil
}

func marshalWorkspaceFilesLedger(ledger *workspaceFilesLedger) ([]byte, error) {
	if ledger == nil || ledger.isEmpty() {
		return nil, nil
	}
	cp := ledger.clone()
	cp.Version = workspaceFilesLedgerVersion
	cp.sort()
	b, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", workspaceFilesLedgerName, err)
	}
	return append(b, '\n'), nil
}

func writeWorkspaceFilesLedger(stateDir string, ledger *workspaceFilesLedger) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	p := filepath.Join(stateDir, workspaceFilesLedgerName)
	b, err := marshalWorkspaceFilesLedger(ledger)
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return zfs.RemoveIfPresent(p)
	}
	if err := zfs.EnsureDir(stateDir); err != nil {
		return err
	}
	return zfs.AtomicWrite(p, b)
}

func (l *workspaceFilesLedger) isEmpty() bool {
	return len(l.Creates) == 0 && len(l.Regions) == 0 && len(l.Merges) == 0 && len(l.JQs) == 0 && len(l.CreatedDirs) == 0
}

func (l *workspaceFilesLedger) clone() *workspaceFilesLedger {
	if l == nil {
		return &workspaceFilesLedger{Version: workspaceFilesLedgerVersion}
	}
	out := &workspaceFilesLedger{
		Version:     l.Version,
		Creates:     slices.Clone(l.Creates),
		Regions:     slices.Clone(l.Regions),
		Merges:      make([]ledgerMergeEntry, len(l.Merges)),
		JQs:         slices.Clone(l.JQs),
		CreatedDirs: slices.Clone(l.CreatedDirs),
	}
	for i, m := range l.Merges {
		m.Owned = zdoc.MergeLeafValuesForFormat(m.Owned, m.Format)
		out.Merges[i] = m
	}
	return out
}

func (l *workspaceFilesLedger) addCreatedDirs(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	have := l.ownedDirsMap()
	for _, d := range dirs {
		if d == "" || have[d] {
			continue
		}
		have[d] = true
		l.CreatedDirs = append(l.CreatedDirs, d)
	}
	slices.Sort(l.CreatedDirs)
}

func (l *workspaceFilesLedger) removeCreatedDirs(dirs []string) {
	if len(dirs) == 0 || len(l.CreatedDirs) == 0 {
		return
	}
	drop := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		drop[d] = true
	}
	l.CreatedDirs = slices.DeleteFunc(l.CreatedDirs, func(d string) bool { return drop[d] })
}

func (l *workspaceFilesLedger) ownedDirsMap() map[string]bool {
	out := make(map[string]bool, len(l.CreatedDirs))
	for _, d := range l.CreatedDirs {
		out[d] = true
	}
	return out
}

func (l *workspaceFilesLedger) replacePaths(oldPaths []string, relPath string, creates []ledgerCreateEntry, regions []ledgerRegionEntry, merges []ledgerMergeEntry, jqs []ledgerJQEntry) {
	evict := make(map[string]bool, len(oldPaths)+1)
	evict[relPath] = true
	for _, p := range oldPaths {
		if p != "" {
			evict[p] = true
		}
	}
	l.Creates = slices.DeleteFunc(l.Creates, func(e ledgerCreateEntry) bool { return evict[e.Path] })
	l.Regions = slices.DeleteFunc(l.Regions, func(e ledgerRegionEntry) bool { return evict[e.Path] })
	l.Merges = slices.DeleteFunc(l.Merges, func(e ledgerMergeEntry) bool { return evict[e.Path] })
	l.JQs = slices.DeleteFunc(l.JQs, func(e ledgerJQEntry) bool { return evict[e.Path] })
	l.Creates = append(l.Creates, creates...)
	l.Regions = append(l.Regions, regions...)
	l.Merges = append(l.Merges, merges...)
	l.JQs = append(l.JQs, jqs...)
}

// pruneOrphanCreatedDirs tries to remove any empty tracked directories that no
// longer have tracked files beneath them (respecting workspace deny rules and
// never pruning still-referenced parent directories), and drops all unreferenced
// directories from CreatedDirs so the ledger can reach an empty state cleanly.
func (l *workspaceFilesLedger) pruneOrphanCreatedDirs(wsDir string, builder zfs.PathBuilder) {
	if len(l.CreatedDirs) == 0 {
		return
	}
	referenced := make(map[string]bool)
	markAncestors := func(relPath string) {
		dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(relPath)))
		for dir != "." && dir != "" && dir != "/" {
			referenced[strings.ToLower(dir)] = true
			next := filepath.ToSlash(filepath.Dir(filepath.FromSlash(dir)))
			if next == dir {
				break
			}
			dir = next
		}
	}
	for _, e := range l.Creates {
		markAncestors(e.Path)
	}
	for _, e := range l.Regions {
		markAncestors(e.Path)
	}
	for _, e := range l.Merges {
		markAncestors(e.Path)
	}
	for _, e := range l.JQs {
		markAncestors(e.Path)
	}

	// Process unreferenced dirs deepest-first so child dirs are pruned before parents.
	var orphans []string
	for _, d := range l.CreatedDirs {
		if !referenced[strings.ToLower(d)] {
			orphans = append(orphans, d)
		}
	}
	if len(orphans) == 0 {
		return
	}
	slices.SortFunc(orphans, func(a, b string) int {
		da, db := strings.Count(a, "/"), strings.Count(b, "/")
		if da != db {
			return db - da
		}
		return strings.Compare(b, a)
	})
	// Build owned strictly from unreferenced orphans allowed by builder so we
	// never prune still-referenced parent directories or newly protected trees.
	owned := make(map[string]bool, len(orphans))
	for _, d := range orphans {
		if builder.Base() != "" {
			if _, err := builder.Build(d); err != nil {
				continue
			}
		}
		owned[d] = true
	}
	for _, d := range orphans {
		if wsDir != "" && owned[d] {
			full := filepath.Join(wsDir, filepath.FromSlash(d))
			if pruned, err := zfs.PruneOwnedEmptyParents(wsDir, full, owned); err == nil {
				for _, p := range pruned {
					delete(owned, p)
				}
			}
		}
		delete(owned, d)
	}
	l.removeCreatedDirs(orphans)
}

func (l *workspaceFilesLedger) sort() {
	slices.SortFunc(l.Creates, func(a, b ledgerCreateEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Owner, b.Owner))
	})
	slices.SortFunc(l.Regions, func(a, b ledgerRegionEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Marker, b.Marker), strings.Compare(a.Owner, b.Owner))
	})
	slices.SortFunc(l.Merges, func(a, b ledgerMergeEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Owner, b.Owner))
	})
	slices.SortFunc(l.JQs, func(a, b ledgerJQEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Owner, b.Owner))
	})
	slices.Sort(l.CreatedDirs)
	l.CreatedDirs = slices.Compact(l.CreatedDirs)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// subtractOwnedLeaves returns the subset of prev leaf paths that are not
// covered by any leaf or subtree in active.
func subtractOwnedLeaves(prev, active map[string]any) map[string]any {
	if len(prev) == 0 {
		return nil
	}
	if len(active) == 0 {
		return zdoc.MergeLeafValues(prev)
	}
	out := make(map[string]any)
	for k, pv := range prev {
		av, ok := active[k]
		if !ok {
			if sub, isMap := pv.(map[string]any); isMap {
				out[k] = zdoc.MergeLeafValues(sub)
			} else {
				out[k] = pv
			}
			continue
		}
		pSub, pMap := pv.(map[string]any)
		aSub, aMap := av.(map[string]any)
		if pMap && len(pSub) > 0 && aMap {
			if len(aSub) == 0 {
				out[k] = zdoc.MergeLeafValues(pSub)
			} else if diff := subtractOwnedLeaves(pSub, aSub); len(diff) > 0 {
				out[k] = diff
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// unionOwnedLeaves merges disjoint leaf maps into one map for stale-key diffing.
// Commutative with respect to empty objects: an empty map never overwrites a
// non-empty map already present at the same key.
func unionOwnedLeaves(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			if len(sub) == 0 {
				if _, exists := dst[k]; !exists {
					dst[k] = map[string]any{}
				}
				continue
			}
			prev, _ := dst[k].(map[string]any)
			dst[k] = unionOwnedLeaves(prev, sub)
			continue
		}
		dst[k] = v
	}
	return dst
}

// formatUnifiedDiff renders a concise unified diff between oldBytes and
// newBytes for relPath.
func formatUnifiedDiff(relPath string, existed bool, oldBytes []byte, deleted bool, newBytes []byte) string {
	if existed && !deleted && bytes.Equal(oldBytes, newBytes) {
		return ""
	}
	oldHeader := "--- a/" + relPath
	if !existed {
		oldHeader = "--- /dev/null"
	}
	newHeader := "+++ b/" + relPath
	if deleted {
		newHeader = "+++ /dev/null"
	}

	var oldLines, newLines []string
	var oldHasNL, newHasNL bool
	if existed {
		oldLines, oldHasNL = splitDiffLines(oldBytes)
	}
	if !deleted {
		newLines, newHasNL = splitDiffLines(newBytes)
	}

	ops, tooLarge := diffLineOps(oldLines, newLines)
	if tooLarge {
		return fmt.Sprintf("%s\n%s\n--- file too large to diff (%d vs %d lines) ---\n",
			oldHeader, newHeader, len(oldLines), len(newLines))
	}
	ops = splitEOFTrailingNewlineOps(ops, len(oldLines) > 0, oldHasNL, len(newLines) > 0, newHasNL)
	if len(ops) == 0 {
		return ""
	}
	const contextLines = 3
	type hunkRange struct{ start, end int }
	var hunks []hunkRange
	for i, op := range ops {
		if op.kind == '=' {
			continue
		}
		s := max(0, i-contextLines)
		e := min(len(ops), i+contextLines+1)
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
			hunks[len(hunks)-1].end = e
		} else {
			hunks = append(hunks, hunkRange{start: s, end: e})
		}
	}
	if len(hunks) == 0 {
		return ""
	}

	lastOldOp, lastNewOp := -1, -1
	for i, op := range ops {
		if op.kind == '=' || op.kind == '-' {
			lastOldOp = i
		}
		if op.kind == '=' || op.kind == '+' {
			lastNewOp = i
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\n", oldHeader, newHeader)
	for _, h := range hunks {
		oldStart, oldCount, newStart, newCount := hunkHeader(ops, h.start, h.end)
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for idx := h.start; idx < h.end; idx++ {
			op := ops[idx]
			switch op.kind {
			case '=':
				fmt.Fprintf(&b, " %s\n", op.line)
				if idx == lastOldOp && len(oldLines) > 0 && !oldHasNL && idx == lastNewOp && len(newLines) > 0 && !newHasNL {
					b.WriteString("\\ No newline at end of file\n")
				}
			case '-':
				fmt.Fprintf(&b, "-%s\n", op.line)
				if idx == lastOldOp && len(oldLines) > 0 && !oldHasNL {
					b.WriteString("\\ No newline at end of file\n")
				}
			case '+':
				fmt.Fprintf(&b, "+%s\n", op.line)
				if idx == lastNewOp && len(newLines) > 0 && !newHasNL {
					b.WriteString("\\ No newline at end of file\n")
				}
			}
		}
	}
	return b.String()
}

type diffOp struct {
	kind byte // '=', '-', '+'
	line string
}

func splitDiffLines(b []byte) ([]string, bool) {
	if len(b) == 0 {
		return nil, true
	}
	hasNL := bytes.HasSuffix(b, []byte("\n"))
	s := strings.TrimSuffix(string(b), "\n")
	return strings.Split(s, "\n"), hasNL
}

func diffLineOps(a, b []string) ([]diffOp, bool) {
	n, m := len(a), len(b)
	// Trim common prefix and suffix to keep DP small on large files.
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}

	aMid := a[prefix : n-suffix]
	bMid := b[prefix : m-suffix]
	an, bm := len(aMid), len(bMid)
	if an > 0 && bm > 0 && an > maxDiffMatrixCells/bm {
		return nil, true
	}

	dp := make([][]int, an+1)
	for i := range dp {
		dp[i] = make([]int, bm+1)
	}
	for i := an - 1; i >= 0; i-- {
		for j := bm - 1; j >= 0; j-- {
			switch {
			case aMid[i] == bMid[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	for i := range prefix {
		ops = append(ops, diffOp{kind: '=', line: a[i]})
	}
	i, j := 0, 0
	for i < an && j < bm {
		switch {
		case aMid[i] == bMid[j]:
			ops = append(ops, diffOp{kind: '=', line: aMid[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffOp{kind: '-', line: aMid[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', line: bMid[j]})
			j++
		}
	}
	for ; i < an; i++ {
		ops = append(ops, diffOp{kind: '-', line: aMid[i]})
	}
	for ; j < bm; j++ {
		ops = append(ops, diffOp{kind: '+', line: bMid[j]})
	}
	for k := n - suffix; k < n; k++ {
		ops = append(ops, diffOp{kind: '=', line: a[k]})
	}
	return ops, false
}

func hunkHeader(ops []diffOp, start, end int) (oldStart, oldCount, newStart, newCount int) {
	oldLine, newLine := 1, 1
	for i := range start {
		switch ops[i].kind {
		case '=':
			oldLine++
			newLine++
		case '-':
			oldLine++
		case '+':
			newLine++
		}
	}
	oldStart, newStart = oldLine, newLine
	for i := start; i < end; i++ {
		switch ops[i].kind {
		case '=':
			oldCount++
			newCount++
		case '-':
			oldCount++
		case '+':
			newCount++
		}
	}
	if oldCount == 0 {
		oldStart--
	}
	if newCount == 0 {
		newStart--
	}
	return oldStart, oldCount, newStart, newCount
}

// splitEOFTrailingNewlineOps splits a shared '=' line at EOF of either side
// whenever that line's trailing-newline status differs across old/new (either
// at the very end of the file, or right before appended '+' or deleted '-'
// lines), so hunks emit accurate "\ No newline at end of file" markers.
func splitEOFTrailingNewlineOps(ops []diffOp, hasOld, oldHasNL, hasNew, newHasNL bool) []diffOp {
	if len(ops) == 0 {
		return ops
	}
	lastOld, lastNew := -1, -1
	for i, op := range ops {
		if op.kind == '=' || op.kind == '-' {
			lastOld = i
		}
		if op.kind == '=' || op.kind == '+' {
			lastNew = i
		}
	}
	// Both sides end on the same '=' op, but trailing newline state differs.
	if lastOld == lastNew && lastOld >= 0 && ops[lastOld].kind == '=' && hasOld && hasNew && oldHasNL != newHasNL {
		line := ops[lastOld].line
		return append(ops[:lastOld], diffOp{kind: '-', line: line}, diffOp{kind: '+', line: line})
	}
	// Old ended on '=' without a newline, followed only by '+' lines.
	if hasOld && !oldHasNL && lastOld >= 0 && lastOld != lastNew && ops[lastOld].kind == '=' {
		line := ops[lastOld].line
		out := make([]diffOp, 0, len(ops)+1)
		out = append(out, ops[:lastOld]...)
		out = append(out, diffOp{kind: '-', line: line}, diffOp{kind: '+', line: line})
		out = append(out, ops[lastOld+1:]...)
		return out
	}
	// New ended on '=' without a newline, followed only by '-' lines.
	if hasNew && !newHasNL && lastNew >= 0 && lastNew != lastOld && ops[lastNew].kind == '=' {
		line := ops[lastNew].line
		out := make([]diffOp, 0, len(ops)+1)
		out = append(out, ops[:lastNew]...)
		out = append(out, diffOp{kind: '-', line: line})
		out = append(out, ops[lastNew+1:]...)
		out = append(out, diffOp{kind: '+', line: line})
		return out
	}
	return ops
}
