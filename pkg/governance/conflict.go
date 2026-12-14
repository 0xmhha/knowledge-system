package governance

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Relation hops between a proposal's symbols and a constraint's symbols.
const (
	hopDirect = "direct"
	hopCaller = "caller"
	hopCallee = "callee"
)

const (
	conflictNeighborLimit  = 25
	rationaleNeighborLimit = 50
	summaryMaxLen          = 240
	polarityTensionBonus   = 0.25
	maxOverlapScore        = 1.0
	minTokenLen            = 2
	// unboundedLinkLimit asks GetLinkedChunksForSymbol for every link; the
	// constraint lookup must not truncate per symbol.
	unboundedLinkLimit = math.MaxInt32
)

var negativeDirectiveTokens = map[string]struct{}{
	"never": {}, "not": {}, "no": {}, "forbid": {}, "forbidden": {},
	"avoid": {}, "ban": {}, "banned": {}, "prohibit": {}, "prohibited": {},
	"preserve": {}, "keep": {}, "retain": {}, "protect": {}, "require": {},
	"must": {},
}

var mutatingDirectiveTokens = map[string]struct{}{
	"delete": {}, "remove": {}, "drop": {}, "clear": {}, "skip": {},
	"disable": {}, "bypass": {}, "allow": {}, "always": {}, "replace": {},
	"override": {}, "reset": {}, "unconditionally": {},
}

// rationaleRoles are the chunk_symbol_links roles a constraint lookup reads.
var rationaleRoles = []string{"constrains", "motivates", "fixes_regression", "warns_against", "changes", "defines"}

// CheckIntentConflict inspects active human_verified / verified=1 chunks linked
// to symbolIDs and their 1-hop graph callers/callees (read-only).
func (m *Manager) CheckIntentConflict(ctx context.Context, symbolIDs []string, proposedSummary string) ([]ConflictWarning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	directIDs := DedupCleanStrings(symbolIDs)
	if len(directIDs) == 0 || m.vec == nil {
		return nil, nil
	}

	hopBySym := make(map[string]string, len(directIDs)*4)
	allIDs := make([]string, 0, len(directIDs)*4)
	addSymHop := func(id, hop string) {
		if id == "" {
			return
		}
		if _, exists := hopBySym[id]; !exists {
			hopBySym[id] = hop
			allIDs = append(allIDs, id)
		}
	}
	for _, id := range directIDs {
		addSymHop(id, hopDirect)
	}

	if m.graph != nil {
		vg, err := m.resolveViewGen()
		if err != nil {
			return nil, err
		}
		for _, id := range directIDs {
			sym, ok, err := m.graph.GetSymbolByID(vg, id)
			if err != nil {
				return nil, fmt.Errorf("resolve symbol %q for conflict check: %w", id, err)
			}
			if !ok {
				continue
			}
			callers, err := m.graph.GetCallers(vg, sym.SymPK, true, conflictNeighborLimit)
			if err != nil {
				return nil, fmt.Errorf("get callers for %q: %w", id, err)
			}
			for _, c := range callers {
				addSymHop(c.Symbol.SymbolID, hopCaller)
			}
			callees, err := m.graph.GetCallees(vg, sym.SymPK, true, conflictNeighborLimit)
			if err != nil {
				return nil, fmt.Errorf("get callees for %q: %w", id, err)
			}
			for _, c := range callees {
				addSymHop(c.Symbol.SymbolID, hopCallee)
			}
		}
	}

	rationales, err := loadConstraintsForSymbols(m.vec, allIDs)
	if err != nil {
		return nil, fmt.Errorf("get constraints for conflict check: %w", err)
	}

	propTokens := tokenSet(proposedSummary)
	propMutates := hasAnyToken(propTokens, mutatingDirectiveTokens)
	propNegates := hasAnyToken(propTokens, negativeDirectiveTokens)

	var warnings []ConflictWarning
	for _, r := range rationales {
		if isQuarantinedChunk(r.Chunk) {
			continue
		}
		if !r.Chunk.Verified && r.Chunk.AuthorType != string(sanitizer.TrustHumanVerified) {
			continue
		}
		if r.Chunk.SourceKind == "code" {
			continue
		}
		hop := bestRelationHop(r.SymbolIDs, hopBySym)
		chunkText := strings.TrimSpace(r.Chunk.Title + " " + r.Chunk.BodyText)
		chunkTokens := tokenSet(chunkText)
		overlap := tokenOverlapScore(propTokens, chunkTokens)

		chunkRestrictive := hasAnyToken(chunkTokens, negativeDirectiveTokens) || r.Link.Role == "constrains" || r.Link.Role == "warns_against"
		polarityTension := chunkRestrictive && (propMutates || propNegates)

		include := false
		switch {
		case strings.TrimSpace(proposedSummary) == "":
			include = true
		case hop == hopDirect && (r.Link.Role == "constrains" || r.Link.Role == "warns_against" || overlap > 0 || polarityTension):
			include = true
		case overlap > 0:
			include = true
		}
		if !include {
			continue
		}

		score := overlap
		if polarityTension {
			score += polarityTensionBonus
		}
		score = min(score, maxOverlapScore)

		hint := "active verified constraint on " + hop + " symbol"
		if polarityTension {
			hint = "potential policy/invariant contradiction against " + hop + " verified constraint"
		}

		warnings = append(warnings, ConflictWarning{
			ChunkID:      r.Chunk.ChunkID,
			Title:        r.Chunk.Title,
			Summary:      compactConflictSummary(r.Chunk.Title, r.Chunk.BodyText, summaryMaxLen),
			SourceKind:   r.Chunk.SourceKind,
			AuthorType:   r.Chunk.AuthorType,
			Verified:     r.Chunk.Verified,
			LinkRole:     r.Link.Role,
			RelationHop:  hop,
			SymbolIDs:    append([]string(nil), r.SymbolIDs...),
			OverlapScore: score,
			ConflictHint: hint,
		})
	}

	sort.Slice(warnings, func(i, j int) bool {
		hi, hj := hopPriority(warnings[i].RelationHop), hopPriority(warnings[j].RelationHop)
		if hi != hj {
			return hi < hj
		}
		if warnings[i].OverlapScore != warnings[j].OverlapScore {
			return warnings[i].OverlapScore > warnings[j].OverlapScore
		}
		return warnings[i].ChunkID < warnings[j].ChunkID
	})
	return warnings, nil
}

// PrepareCommitRationale gathers impacted symbols, 1-hop callers/callees blast
// radius, active constrains/policy chunks, and past fixes_regression commits.
func (m *Manager) PrepareCommitRationale(ctx context.Context, symbolIDs []string, changedFiles []string) (*CommitRationaleBrief, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	brief := &CommitRationaleBrief{
		ImpactedSymbols:   []RationaleSymbolSummary{},
		DirectCallers:     []RationaleSymbolSummary{},
		DirectCallees:     []RationaleSymbolSummary{},
		ActiveConstraints: []RationaleConstraintSummary{},
		PastRegressions:   []RationaleRegressionSummary{},
	}

	targetIDs := DedupCleanStrings(symbolIDs)
	var vg int64
	if m.graph != nil {
		var err error
		vg, err = m.resolveViewGen()
		if err != nil {
			return nil, err
		}
		if len(targetIDs) == 0 && len(changedFiles) > 0 {
			if targetIDs, err = m.symbolsInFiles(vg, changedFiles); err != nil {
				return nil, err
			}
		}
	}

	queryIDs := make([]string, 0, len(targetIDs)*2)
	seenQueryID := make(map[string]bool)
	addQueryID := func(id string) {
		if id != "" && !seenQueryID[id] {
			seenQueryID[id] = true
			queryIDs = append(queryIDs, id)
		}
	}

	if m.graph != nil {
		if err := m.collectBlastRadius(vg, targetIDs, brief, addQueryID); err != nil {
			return nil, err
		}
	} else {
		for _, id := range targetIDs {
			addQueryID(id)
		}
	}

	if len(queryIDs) > 0 && m.vec != nil {
		rationales, err := loadConstraintsForSymbols(m.vec, queryIDs)
		if err != nil {
			return nil, fmt.Errorf("load constraints for rationale brief: %w", err)
		}
		appendRationaleSummaries(brief, rationales)
	}

	brief.SuggestedTemplate = renderSuggestedRationaleTemplate(brief)
	return brief, nil
}

// symbolsInFiles returns the deduplicated symbol IDs declared in changedFiles,
// skipping file and module symbols.
func (m *Manager) symbolsInFiles(vg int64, changedFiles []string) ([]string, error) {
	var ids []string
	for _, cf := range changedFiles {
		norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(cf), "./"))
		if norm == "" {
			continue
		}
		syms, err := loadSymbolsByFilePath(m.graph, vg, norm)
		if err != nil {
			return nil, err
		}
		for _, sym := range syms {
			if sym.SymbolID == "" || sym.Kind == "file" || sym.Kind == "module" {
				continue
			}
			ids = append(ids, sym.SymbolID)
		}
	}
	return DedupCleanStrings(ids), nil
}

// collectBlastRadius fills the impacted symbols and their direct callers and
// callees, reporting every symbol whose constraints matter to addQueryID.
func (m *Manager) collectBlastRadius(vg int64, targetIDs []string, brief *CommitRationaleBrief, addQueryID func(string)) error {
	seenCaller := make(map[string]bool)
	seenCallee := make(map[string]bool)
	for _, id := range targetIDs {
		sym, ok, err := m.graph.GetSymbolByID(vg, id)
		if err != nil {
			return fmt.Errorf("load symbol %q: %w", id, err)
		}
		if !ok {
			continue
		}
		brief.ImpactedSymbols = append(brief.ImpactedSymbols, toRationaleSymbolSummary(sym))
		addQueryID(sym.SymbolID)

		callers, err := m.graph.GetCallers(vg, sym.SymPK, true, rationaleNeighborLimit)
		if err != nil {
			return fmt.Errorf("load callers for %q: %w", id, err)
		}
		for _, c := range callers {
			if c.Symbol.SymbolID != "" && !seenCaller[c.Symbol.SymbolID] {
				seenCaller[c.Symbol.SymbolID] = true
				brief.DirectCallers = append(brief.DirectCallers, toRationaleSymbolSummary(c.Symbol))
			}
			addQueryID(c.Symbol.SymbolID)
		}

		callees, err := m.graph.GetCallees(vg, sym.SymPK, true, rationaleNeighborLimit)
		if err != nil {
			return fmt.Errorf("load callees for %q: %w", id, err)
		}
		for _, c := range callees {
			if c.Symbol.SymbolID != "" && !seenCallee[c.Symbol.SymbolID] {
				seenCallee[c.Symbol.SymbolID] = true
				brief.DirectCallees = append(brief.DirectCallees, toRationaleSymbolSummary(c.Symbol))
			}
		}
	}
	return nil
}

// appendRationaleSummaries sorts rationales into past regressions and active
// constraints, keeping the first appearance of each chunk.
func appendRationaleSummaries(brief *CommitRationaleBrief, rationales []linkedRationale) {
	seenCon := make(map[string]bool)
	seenReg := make(map[string]bool)
	for _, r := range rationales {
		if r.Chunk.SourceKind == "code" {
			continue
		}
		summary := compactConflictSummary(r.Chunk.Title, r.Chunk.BodyText, summaryMaxLen)
		if r.Link.Role == "fixes_regression" || r.Chunk.SourceKind == "incident" {
			if !seenReg[r.Chunk.ChunkID] {
				seenReg[r.Chunk.ChunkID] = true
				brief.PastRegressions = append(brief.PastRegressions, RationaleRegressionSummary{
					ChunkID:    r.Chunk.ChunkID,
					Title:      r.Chunk.Title,
					Summary:    summary,
					CommitSHA:  r.Chunk.CommitSHA,
					SourcePath: r.Chunk.SourcePath,
				})
			}
			continue
		}
		if r.Link.Role == "constrains" || r.Link.Role == "warns_against" || r.Link.Role == "motivates" ||
			r.Chunk.SourceKind == "policy" || r.Chunk.SourceKind == "invariant" || r.Chunk.SourceKind == "adr" || r.Chunk.SourceKind == "decision" {
			if !seenCon[r.Chunk.ChunkID] {
				seenCon[r.Chunk.ChunkID] = true
				brief.ActiveConstraints = append(brief.ActiveConstraints, RationaleConstraintSummary{
					ChunkID:    r.Chunk.ChunkID,
					SourceKind: r.Chunk.SourceKind,
					Role:       r.Link.Role,
					Title:      r.Chunk.Title,
					Summary:    summary,
					Verified:   r.Chunk.Verified,
					AuthorType: r.Chunk.AuthorType,
				})
			}
		}
	}
}

type linkedRationale struct {
	Chunk     model.VectorChunk
	Link      model.ChunkSymbolLink
	SymbolIDs []string
}

// loadConstraintsForSymbols returns the active rationale chunks linked to
// symbolIDs, grouped per (chunk, role) with every linked symbol collected.
//
// Superseded, closed-window, and quarantined chunks are skipped. Rows are
// ordered verified first, then by role priority, weight (descending), chunk
// ID, and symbol ID, so the first symbol of a group and the group order match
// the SQL constraint lookup the production engine ran.
func loadConstraintsForSymbols(vec spi.VectorReader, symbolIDs []string) ([]linkedRationale, error) {
	var rows []spi.LinkedChunk
	seen := make(map[string]struct{}, len(symbolIDs))
	for _, symID := range symbolIDs {
		if symID == "" {
			continue
		}
		if _, dup := seen[symID]; dup {
			continue
		}
		seen[symID] = struct{}{}
		linked, err := vec.GetLinkedChunksForSymbol(symID, rationaleRoles, unboundedLinkLimit)
		if err != nil {
			return nil, err
		}
		for _, lc := range linked {
			if isQuarantinedChunk(lc.Chunk) || lc.Chunk.SupersededBy != "" || lc.Chunk.ValidUntil != nil {
				continue
			}
			rows = append(rows, lc)
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Chunk.Verified != b.Chunk.Verified {
			return a.Chunk.Verified
		}
		if pa, pb := rationaleRolePriority(a.Link.Role), rationaleRolePriority(b.Link.Role); pa != pb {
			return pa < pb
		}
		if a.Link.Weight != b.Link.Weight {
			return a.Link.Weight > b.Link.Weight
		}
		if a.Link.ChunkID != b.Link.ChunkID {
			return a.Link.ChunkID < b.Link.ChunkID
		}
		return a.Link.SymbolID < b.Link.SymbolID
	})

	type groupKey struct{ chunkID, role string }
	byKey := make(map[groupKey]int, len(rows))
	var out []linkedRationale
	for _, lc := range rows {
		k := groupKey{chunkID: lc.Link.ChunkID, role: lc.Link.Role}
		if idx, exists := byKey[k]; exists {
			if !slices.Contains(out[idx].SymbolIDs, lc.Link.SymbolID) {
				out[idx].SymbolIDs = append(out[idx].SymbolIDs, lc.Link.SymbolID)
			}
			continue
		}
		byKey[k] = len(out)
		out = append(out, linkedRationale{Chunk: lc.Chunk, Link: lc.Link, SymbolIDs: []string{lc.Link.SymbolID}})
	}
	return out, nil
}

func rationaleRolePriority(role string) int {
	switch role {
	case "constrains":
		return 1
	case "warns_against":
		return 2
	case "fixes_regression":
		return 3
	case "motivates":
		return 4
	case "changes":
		return 5
	case "defines":
		return 6
	default:
		return 7
	}
}

func isQuarantinedChunk(ch model.VectorChunk) bool {
	return ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) ||
		ch.AuthorType == string(sanitizer.TrustQuarantinedUntrusted)
}

// fileSymbolLister is implemented by graph stores that list one file's symbols
// in a single query, ordered by start line then sym_pk.
type fileSymbolLister interface {
	ListSymbolsByFilePath(viewGen int64, filePath string) ([]model.Symbol, error)
}

// loadSymbolsByFilePath returns the symbols declared in normPath, ordered by
// start line then sym_pk.
func loadSymbolsByFilePath(gr spi.GraphReader, vg int64, normPath string) ([]model.Symbol, error) {
	if l, ok := gr.(fileSymbolLister); ok {
		return l.ListSymbolsByFilePath(vg, normPath)
	}
	fb, ok, err := gr.GetFileBlobByPath(vg, normPath)
	if err != nil || !ok {
		return nil, err
	}
	all, err := gr.ListSymbols(vg)
	if err != nil {
		return nil, err
	}
	var out []model.Symbol
	for _, s := range all {
		if s.FileID == fb.FileID {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		return out[i].SymPK < out[j].SymPK
	})
	return out, nil
}

func compactConflictSummary(title, body string, maxLen int) string {
	s := strings.TrimSpace(title)
	b := strings.TrimSpace(body)
	if b != "" && !strings.EqualFold(s, b) {
		if s != "" {
			s += ": " + b
		} else {
			s = b
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(s) > maxLen {
		return strings.TrimSpace(s[:maxLen-3]) + "..."
	}
	return s
}

func tokenSet(text string) map[string]struct{} {
	toks := bm25.Tokenize(text)
	if len(toks) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(toks))
	for _, t := range toks {
		if len(t) < minTokenLen {
			continue
		}
		out[t] = struct{}{}
	}
	return out
}

func hasAnyToken(set, dict map[string]struct{}) bool {
	for k := range set {
		if _, ok := dict[k]; ok {
			return true
		}
	}
	return false
}

func tokenOverlapScore(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	shared := 0
	for k := range a {
		if _, ok := b[k]; ok {
			shared++
		}
	}
	if shared == 0 {
		return 0
	}
	return float64(shared) / float64(min(len(a), len(b)))
}

func bestRelationHop(linked []string, hopBySym map[string]string) string {
	best := hopCallee
	bestRank := hopPriority(hopCallee)
	for _, id := range linked {
		hop, ok := hopBySym[id]
		if !ok {
			continue
		}
		if r := hopPriority(hop); r < bestRank {
			best = hop
			bestRank = r
		}
	}
	return best
}

func hopPriority(hop string) int {
	switch hop {
	case hopDirect:
		return 1
	case hopCaller:
		return 2
	default:
		return 3
	}
}

func toRationaleSymbolSummary(sym model.Symbol) RationaleSymbolSummary {
	qname := sym.QualifiedName
	if qname == "" {
		qname = sym.Name
	}
	return RationaleSymbolSummary{
		SymbolID:      sym.SymbolID,
		QualifiedName: qname,
		Kind:          sym.Kind,
		FilePath:      sym.FilePath,
		StartLine:     sym.StartLine,
		EndLine:       sym.EndLine,
	}
}

func renderSuggestedRationaleTemplate(brief *CommitRationaleBrief) string {
	var b strings.Builder
	b.WriteString("## Change Rationale\n\n")
	if len(brief.ImpactedSymbols) > 0 {
		names := make([]string, 0, len(brief.ImpactedSymbols))
		for _, s := range brief.ImpactedSymbols {
			names = append(names, s.QualifiedName)
		}
		b.WriteString("Linked-Symbols: " + strings.Join(names, ", ") + "\n\n")
	}
	b.WriteString("- **Goal**: <why this change is needed>\n")
	b.WriteString("- **Constraints Preserved**: ")
	if len(brief.ActiveConstraints) > 0 {
		titles := make([]string, 0, len(brief.ActiveConstraints))
		for _, c := range brief.ActiveConstraints {
			titles = append(titles, fmt.Sprintf("%s (%s)", c.Title, c.ChunkID))
		}
		b.WriteString(strings.Join(titles, "; ") + "\n")
	} else {
		b.WriteString("<none detected — document invariants enforced>\n")
	}
	b.WriteString("- **Blast Radius**: ")
	fmt.Fprintf(&b, "%d direct callers, %d direct callees\n", len(brief.DirectCallers), len(brief.DirectCallees))
	if len(brief.PastRegressions) > 0 {
		regs := make([]string, 0, len(brief.PastRegressions))
		for _, r := range brief.PastRegressions {
			regs = append(regs, fmt.Sprintf("%s (%s)", r.Title, r.ChunkID))
		}
		b.WriteString("- **Past Regressions Checked**: " + strings.Join(regs, "; ") + "\n")
	}
	b.WriteString("- **Alternatives Rejected**: <rejected approaches and trade-offs>\n")
	return b.String()
}
