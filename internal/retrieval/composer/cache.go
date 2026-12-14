// Package composer implements the Single-Turn Senior Engineer Context
// Composer, orchestrating multi-channel recall, query-seeded PPR, VTA/CHA
// dispatch filtering, precomputed reachability, safety/liveness findings,
// bidirectional N:M rationale constraints, AST elision, and CKX1 rendering.
package composer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"sync"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

type viewCache struct {
	viewGen    int64
	configName string

	allSymbols      []model.Symbol
	prodSymbols     []model.Symbol
	byPK            map[int64]model.Symbol
	byID            map[string]model.Symbol
	byQName         map[string][]model.Symbol
	bySimpleLow     map[string][]model.Symbol
	byFileSpan      map[int64][]model.Symbol
	declaredPkgByPK map[int64]string

	edges      []model.Edge
	prodEdges  []model.Edge
	edgesBySrc map[int64][]model.Edge
	edgesByDst map[int64][]model.Edge
	prodOutAdj map[int64][]int64

	hits        graph.HITSResult
	reachByPK   map[int64]model.ReachEntry
	findings    map[int64][]model.SafetyFinding
	unresolved  map[int64][]model.UnresolvedRef
	filesByID   map[int64]model.FileBlob
	filesByPath map[string]model.FileBlob
	// Layer-sorted file IDs matching file_trigrams docID ordering (file_id ASC).
	layerFileIDs [4][]int64

	blobMu   sync.RWMutex
	rawBlobs map[int64]model.FileBlob
}

func loadViewCache(ctx context.Context, store *sqlite.Store, viewGen int64, configOverride string) (*viewCache, error) {
	db := store.DB()
	vc := &viewCache{
		viewGen:         viewGen,
		configName:      configOverride,
		byPK:            make(map[int64]model.Symbol),
		byID:            make(map[string]model.Symbol),
		byQName:         make(map[string][]model.Symbol),
		bySimpleLow:     make(map[string][]model.Symbol),
		byFileSpan:      make(map[int64][]model.Symbol),
		declaredPkgByPK: make(map[int64]string),
		edgesBySrc:      make(map[int64][]model.Edge),
		edgesByDst:      make(map[int64][]model.Edge),
		prodOutAdj:      make(map[int64][]int64),
		reachByPK:       make(map[int64]model.ReachEntry),
		findings:        make(map[int64][]model.SafetyFinding),
		unresolved:      make(map[int64][]model.UnresolvedRef),
		filesByID:       make(map[int64]model.FileBlob),
		filesByPath:     make(map[string]model.FileBlob),
		rawBlobs:        make(map[int64]model.FileBlob),
	}

	if vc.configName == "" {
		var cfgID string
		if err := db.QueryRowContext(ctx, `SELECT config_id FROM build_configs ORDER BY config_bit ASC LIMIT 1`).Scan(&cfgID); err == nil && cfgID != "" {
			vc.configName = cfgID
		} else {
			vc.configName = "default"
		}
	}

	// Load file_blobs metadata ordered by file_id ASC so trigram docIDs map O(1).
	fRows, err := db.QueryContext(ctx,
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count
		 FROM file_blobs WHERE view_gen = ? ORDER BY file_id ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load file_blobs metadata: %w", err)
	}
	for fRows.Next() {
		var fb model.FileBlob
		var layer string
		if err := fRows.Scan(&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer, &fb.SHA256, &fb.ByteLen, &fb.LineCount); err != nil {
			_ = fRows.Close()
			return nil, fmt.Errorf("scan file_blob meta: %w", err)
		}
		fb.Layer = model.Layer(layer)
		vc.filesByID[fb.FileID] = fb
		vc.filesByPath[fb.FilePath] = fb
		if li := fb.Layer.Int(); li >= 0 && li < 4 {
			vc.layerFileIDs[li] = append(vc.layerFileIDs[li], fb.FileID)
		}
	}
	if err := fRows.Err(); err != nil {
		_ = fRows.Close()
		return nil, fmt.Errorf("iterate file_blobs meta: %w", err)
	}
	_ = fRows.Close()

	// Load all symbols for viewGen.
	sRows, err := db.QueryContext(ctx,
		`SELECT s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		        s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
		        s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		        s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		        s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')
		 FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = ?`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load symbols: %w", err)
	}
	for sRows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reachable int
		if err := sRows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reachable, &sym.AttrsJSON,
		); err != nil {
			_ = sRows.Close()
			return nil, fmt.Errorf("scan symbol: %w", err)
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		vc.allSymbols = append(vc.allSymbols, sym)
		vc.byPK[sym.SymPK] = sym
		vc.byID[sym.SymbolID] = sym
		if sym.QualifiedName != "" {
			vc.byQName[sym.QualifiedName] = append(vc.byQName[sym.QualifiedName], sym)
		}
		if sym.SimpleName != "" {
			low := strings.ToLower(sym.SimpleName)
			vc.bySimpleLow[low] = append(vc.bySimpleLow[low], sym)
		}
		if sym.FileID != 0 {
			vc.byFileSpan[sym.FileID] = append(vc.byFileSpan[sym.FileID], sym)
		}
		if sym.AttrsJSON != "" && strings.Contains(sym.AttrsJSON, `"pkg"`) {
			var attrs struct {
				Pkg string `json:"pkg"`
			}
			if json.Unmarshal([]byte(sym.AttrsJSON), &attrs) == nil && attrs.Pkg != "" {
				vc.declaredPkgByPK[sym.SymPK] = attrs.Pkg
			}
		}
		if isProdScope(sym.Layer) {
			vc.prodSymbols = append(vc.prodSymbols, sym)
		}
	}
	if err := sRows.Err(); err != nil {
		_ = sRows.Close()
		return nil, fmt.Errorf("iterate symbols: %w", err)
	}
	_ = sRows.Close()

	// Load all edges for viewGen.
	eRows, err := db.QueryContext(ctx,
		`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		 FROM edges WHERE view_gen = ?`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load edges: %w", err)
	}
	for eRows.Next() {
		var e model.Edge
		var kindID, prov, cross int
		if err := eRows.Scan(
			&e.ViewGen, &e.SrcPK, &e.DstPK, &kindID, &e.Line, &e.Count,
			&prov, &e.DispatchKind, &e.ConfigMask, &cross,
		); err != nil {
			_ = eRows.Close()
			return nil, fmt.Errorf("scan edge: %w", err)
		}
		e.KindID = model.EdgeKindID(kindID)
		e.Provenance = model.ProvenanceTier(prov)
		e.IsCrossLayer = cross != 0
		vc.edges = append(vc.edges, e)
		vc.edgesBySrc[e.SrcPK] = append(vc.edgesBySrc[e.SrcPK], e)
		vc.edgesByDst[e.DstPK] = append(vc.edgesByDst[e.DstPK], e)
		if !e.IsCrossLayer && e.KindID != model.EdgeTests {
			vc.prodEdges = append(vc.prodEdges, e)
		}
	}
	if err := eRows.Err(); err != nil {
		_ = eRows.Close()
		return nil, fmt.Errorf("iterate edges: %w", err)
	}
	_ = eRows.Close()

	// Build VTA/DI-filtered production forward adjacency for ALTSearchPath.
	adjSeen := make(map[[2]int64]struct{})
	for _, e := range vc.prodEdges {
		if e.SrcPK == 0 || e.DstPK == 0 || e.SrcPK == e.DstPK {
			continue
		}
		if e.KindID == model.EdgeImports {
			continue
		}
		if e.KindID == model.EdgeContains {
			if src, ok := vc.byPK[e.SrcPK]; ok && (src.Kind == "file" || src.Kind == "module") {
				continue
			}
		}
		if e.KindID == model.EdgeDispatchesTo && isCHADecoyEdge(e) && vc.hasStrongDispatch(e.SrcPK) {
			continue
		}
		key := [2]int64{e.SrcPK, e.DstPK}
		if _, ok := adjSeen[key]; !ok {
			adjSeen[key] = struct{}{}
			vc.prodOutAdj[e.SrcPK] = append(vc.prodOutAdj[e.SrcPK], e.DstPK)
		}
	}

	// Compute Provenance-Weighted HITS on production graph.
	vc.hits = graph.ComputeHITSWithOptions(vc.allSymbols, vc.edges, graph.DefaultHITSOptions())

	// Load precomputed reach_index entries for sub-ms Impact & ALT path search.
	rRows, err := db.QueryContext(ctx,
		`SELECT view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev
		 FROM reach_index WHERE view_gen = ?`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load reach_index: %w", err)
	}
	for rRows.Next() {
		var re model.ReachEntry
		var d1, d2, lmFwd, lmRev []byte
		var trunc int
		if err := rRows.Scan(&re.ViewGen, &re.TargetPK, &d1, &d2, &re.D3Count, &trunc, &lmFwd, &lmRev); err != nil {
			_ = rRows.Close()
			return nil, fmt.Errorf("scan reach_index: %w", err)
		}
		re.D1PKs = graph.UnpackPKs(d1)
		re.D2PKs = graph.UnpackPKs(d2)
		re.Truncated = trunc != 0
		re.LandmarkFwd = graph.UnpackLandmarkDists(lmFwd)
		re.LandmarkRev = graph.UnpackLandmarkDists(lmRev)
		vc.reachByPK[re.TargetPK] = re
	}
	if err := rRows.Err(); err != nil {
		_ = rRows.Close()
		return nil, fmt.Errorf("iterate reach_index: %w", err)
	}
	_ = rRows.Close()

	// Load safety_findings.
	sfRows, err := db.QueryContext(ctx,
		`SELECT finding_id, view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		 FROM safety_findings WHERE view_gen = ?`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load safety_findings: %w", err)
	}
	for sfRows.Next() {
		var sf model.SafetyFinding
		var prov int
		if err := sfRows.Scan(&sf.FindingID, &sf.ViewGen, &sf.SymPK, &sf.Category, &sf.RuleID, &sf.Severity, &sf.FileLine, &sf.EvidenceJSON, &prov); err != nil {
			_ = sfRows.Close()
			return nil, fmt.Errorf("scan safety_finding: %w", err)
		}
		sf.Provenance = model.ProvenanceTier(prov)
		vc.findings[sf.SymPK] = append(vc.findings[sf.SymPK], sf)
	}
	if err := sfRows.Err(); err != nil {
		_ = sfRows.Close()
		return nil, fmt.Errorf("iterate safety_findings: %w", err)
	}
	_ = sfRows.Close()

	// Load unresolved_refs.
	urRows, err := db.QueryContext(ctx,
		`SELECT view_gen, src_pk, line, written_target, reason FROM unresolved_refs WHERE view_gen = ?`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("load unresolved_refs: %w", err)
	}
	for urRows.Next() {
		var ur model.UnresolvedRef
		if err := urRows.Scan(&ur.ViewGen, &ur.SrcPK, &ur.Line, &ur.WrittenTarget, &ur.Reason); err != nil {
			_ = urRows.Close()
			return nil, fmt.Errorf("scan unresolved_ref: %w", err)
		}
		vc.unresolved[ur.SrcPK] = append(vc.unresolved[ur.SrcPK], ur)
	}
	if err := urRows.Err(); err != nil {
		_ = urRows.Close()
		return nil, fmt.Errorf("iterate unresolved_refs: %w", err)
	}
	_ = urRows.Close()

	return vc, nil
}

func (vc *viewCache) getFileBlob(store *sqlite.Store, fileID int64) (model.FileBlob, bool, error) {
	if fileID == 0 {
		return model.FileBlob{}, false, nil
	}
	vc.blobMu.RLock()
	if fb, ok := vc.rawBlobs[fileID]; ok {
		vc.blobMu.RUnlock()
		return fb, true, nil
	}
	vc.blobMu.RUnlock()

	fb, ok, err := store.GetFileBlob(vc.viewGen, fileID)
	if err != nil || !ok {
		return model.FileBlob{}, ok, err
	}

	vc.blobMu.Lock()
	vc.rawBlobs[fileID] = fb
	vc.blobMu.Unlock()
	return fb, true, nil
}

func isProdScope(l model.Layer) bool {
	return l == model.LayerProduction || l == model.LayerGenerated
}

func layerAllows(symLayer, reqLayer model.Layer) bool {
	if reqLayer == "" {
		return true
	}
	if reqLayer == model.LayerProduction {
		return isProdScope(symLayer)
	}
	return symLayer == reqLayer
}

func (vc *viewCache) enclosingSymbol(fileID int64, line int, layer model.Layer) (model.Symbol, bool) {
	syms := vc.byFileSpan[fileID]
	var best model.Symbol
	bestSpan := math.MaxInt
	found := false
	for _, s := range syms {
		if !layerAllows(s.Layer, layer) {
			continue
		}
		if s.Kind == "file" || s.Kind == "module" {
			continue
		}
		if s.StartLine <= 0 || line < s.StartLine || (s.EndLine > 0 && line > s.EndLine) {
			continue
		}
		span := s.EndLine - s.StartLine
		if span < 0 {
			span = 0
		}
		if !found || span < bestSpan {
			best = s
			bestSpan = span
			found = true
		}
	}
	if found {
		return best, true
	}
	// Fallback: nearest symbol at or before line.
	for _, s := range syms {
		if !layerAllows(s.Layer, layer) {
			continue
		}
		if s.Kind == "file" || s.Kind == "module" {
			continue
		}
		if s.StartLine == line {
			return s, true
		}
	}
	return model.Symbol{}, false
}

// canonicalDisplayQName formats sym into a concise package-qualified identifier
// preserving full package path for disambiguation (e.g. Go importpath.Sym).
func canonicalDisplayQName(sym model.Symbol) string {
	if sym.SymbolID != "" {
		if p, err := identity.Parse(sym.SymbolID); err == nil {
			if p.Lang == identity.LangGo && p.ModuleID != "" {
				q := p.ModuleID + "." + p.SymbolPath
				if p.LocalDisamb != "" {
					q += "@" + p.LocalDisamb
				}
				return q
			}
			return sym.SymbolID
		}
	}
	if sym.QualifiedName != "" {
		return sym.QualifiedName
	}
	return sym.Name
}

// hasProductionActivity returns true if sym has at least one incoming or
// outgoing call, dispatch, field, or reference edge from a production declaration
// (ignoring structural file/module containment edges).
func (vc *viewCache) hasProductionActivity(symPK int64) bool {
	isStructural := func(k model.EdgeKindID) bool {
		return k == model.EdgeContains || k == model.EdgeDefines || k == model.EdgeImports || k == model.EdgeTests
	}
	for _, e := range vc.edgesByDst[symPK] {
		if e.IsCrossLayer || isStructural(e.KindID) {
			continue
		}
		if src, ok := vc.byPK[e.SrcPK]; ok && src.Kind != "file" && src.Kind != "module" {
			return true
		}
	}
	for _, e := range vc.edgesBySrc[symPK] {
		if e.IsCrossLayer || isStructural(e.KindID) {
			continue
		}
		if dst, ok := vc.byPK[e.DstPK]; ok && dst.Kind != "file" && dst.Kind != "module" {
			return true
		}
	}
	return false
}

func isCHADecoyEdge(e model.Edge) bool {
	if e.KindID != model.EdgeDispatchesTo {
		return false
	}
	dk := strings.ToLower(e.DispatchKind)
	if dk == "type_hierarchy" || dk == "cha" {
		return true
	}
	return dk == "" && e.Provenance <= model.TierTypeHierarchy
}

func isStrongDispatchEdge(e model.Edge) bool {
	if e.KindID != model.EdgeDispatchesTo {
		return false
	}
	dk := strings.ToLower(e.DispatchKind)
	if dk == "vta" || dk == "di" {
		return true
	}
	if dk == "type_hierarchy" || dk == "cha" {
		return false
	}
	return e.Provenance >= model.TierRuntimeObserved
}

func (vc *viewCache) hasStrongDispatch(symPK int64) bool {
	for _, e := range vc.edgesBySrc[symPK] {
		if isStrongDispatchEdge(e) {
			return true
		}
	}
	return false
}

func (vc *viewCache) hitsEffectiveScore(sym model.Symbol) float64 {
	if eff, ok := vc.hits.Effective[sym.SymPK]; ok && eff > 0 {
		return eff
	}
	if sym.Authority > 0 {
		return sym.Authority / (1.0 + sym.Hub)
	}
	return 0
}

// RegexMatch represents a single physical line match from trigram-prefiltered regex search.
type RegexMatch struct {
	FileID   int64
	FilePath string
	Line     int
	LineText string
	Symbol   *model.Symbol
}

// matchRegexViaTrigrams uses file_trigrams (lowercased ASCII trigrams, sorted by
// file_id ASC) to prefilter candidate file_ids, then runs regexp verification on
// exact lines. Achieves zero false negatives.
func (vc *viewCache) matchRegexViaTrigrams(ctx context.Context, store *sqlite.Store, pattern string, layer model.Layer, maxMatches int) ([]RegexMatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pattern) > maxRegexPatternBytes {
		return nil, fmt.Errorf("regex pattern exceeds maximum length (%d > %d bytes)", len(pattern), maxRegexPatternBytes)
	}
	if maxMatches <= 0 {
		maxMatches = 100
	}
	if maxMatches > maxResultLimit {
		maxMatches = maxResultLimit
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("compile regex %q: %w", pattern, err)
	}

	li := layer.Int()
	if li < 0 || li > 2 {
		li = 0
	}
	fileIDs := vc.layerFileIDs[li]
	if len(fileIDs) == 0 {
		return nil, nil
	}

	candidateFileIDs, err := vc.prefilterFileIDsFromTrigrams(ctx, store, li, pattern, fileIDs)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Fall back safely to full layer scan on trigram syntax fallback.
		candidateFileIDs = fileIDs
	}

	var matches []RegexMatch
	for _, fid := range candidateFileIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fb, ok, err := vc.getFileBlob(store, fid)
		if err != nil || !ok {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(fb.Content), "\r\n", "\n"), "\n")
		for idx, lineText := range lines {
			if idx&0xFF == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if re.MatchString(lineText) {
				ln := idx + 1
				var symPtr *model.Symbol
				if s, ok := vc.enclosingSymbol(fid, ln, layer); ok {
					sc := s
					symPtr = &sc
				}
				matches = append(matches, RegexMatch{
					FileID:   fid,
					FilePath: fb.FilePath,
					Line:     ln,
					LineText: strings.TrimSpace(lineText),
					Symbol:   symPtr,
				})
				if len(matches) >= maxMatches {
					return matches, nil
				}
			}
		}
	}
	return matches, nil
}

func (vc *viewCache) prefilterFileIDsFromTrigrams(ctx context.Context, store *sqlite.Store, layerInt int, pattern string, allLayerFileIDs []int64) ([]int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	syn, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return allLayerFileIDs, nil
	}
	node := extractLowerTrigramAST(syn)
	docIDs, isAll, err := evalSQLiteTrigramAST(ctx, store, vc.viewGen, layerInt, node)
	if err != nil || isAll {
		return allLayerFileIDs, err
	}
	if len(docIDs) == 0 {
		return nil, nil
	}
	out := make([]int64, 0, len(docIDs))
	for _, docID := range docIDs {
		if uint64(docID) < uint64(len(allLayerFileIDs)) {
			out = append(out, allLayerFileIDs[docID])
		}
	}
	return out, nil
}

type sqlTriKind uint8

const (
	sqlTriAll sqlTriKind = iota
	sqlTriNone
	sqlTriLeaf
	sqlTriAnd
	sqlTriOr
)

type sqlTriNode struct {
	kind sqlTriKind
	tri  [3]byte
	sub  []sqlTriNode
}

func extractLowerTrigramAST(re *syntax.Regexp) sqlTriNode {
	if re == nil {
		return sqlTriNode{kind: sqlTriAll}
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return sqlTriNode{kind: sqlTriNone}
	case syntax.OpLiteral:
		s := lowerASCIIString(string(re.Rune))
		return lowerStringToTriAND(s)
	case syntax.OpCapture, syntax.OpPlus:
		if len(re.Sub) > 0 {
			return extractLowerTrigramAST(re.Sub[0])
		}
	case syntax.OpRepeat:
		if re.Min > 0 && len(re.Sub) > 0 {
			return extractLowerTrigramAST(re.Sub[0])
		}
	case syntax.OpConcat:
		var subs []sqlTriNode
		// Merge adjacent OpLiteral nodes so e.g. "func" + " " + "foo" keeps boundary trigrams.
		var litBuf strings.Builder
		flushLit := func() {
			if litBuf.Len() >= 3 {
				subs = append(subs, lowerStringToTriAND(lowerASCIIString(litBuf.String())))
			}
			litBuf.Reset()
		}
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpLiteral {
				litBuf.WriteString(string(sub.Rune))
				continue
			}
			flushLit()
			n := extractLowerTrigramAST(sub)
			if n.kind == sqlTriNone {
				return sqlTriNode{kind: sqlTriNone}
			}
			if n.kind != sqlTriAll {
				subs = append(subs, n)
			}
		}
		flushLit()
		if len(subs) == 0 {
			return sqlTriNode{kind: sqlTriAll}
		}
		if len(subs) == 1 {
			return subs[0]
		}
		return sqlTriNode{kind: sqlTriAnd, sub: subs}
	case syntax.OpAlternate:
		subs := make([]sqlTriNode, 0, len(re.Sub))
		for _, sub := range re.Sub {
			n := extractLowerTrigramAST(sub)
			if n.kind == sqlTriAll {
				return sqlTriNode{kind: sqlTriAll}
			}
			if n.kind != sqlTriNone {
				subs = append(subs, n)
			}
		}
		if len(subs) == 0 {
			return sqlTriNode{kind: sqlTriNone}
		}
		if len(subs) == 1 {
			return subs[0]
		}
		return sqlTriNode{kind: sqlTriOr, sub: subs}
	}
	return sqlTriNode{kind: sqlTriAll}
}

func lowerStringToTriAND(s string) sqlTriNode {
	if len(s) < 3 {
		return sqlTriNode{kind: sqlTriAll}
	}
	var subs []sqlTriNode
	seen := make(map[[3]byte]bool)
	for i := 0; i <= len(s)-3; i++ {
		b0, b1, b2 := s[i], s[i+1], s[i+2]
		if isSpaceASCII(b0) && isSpaceASCII(b1) && isSpaceASCII(b2) {
			continue
		}
		tri := [3]byte{b0, b1, b2}
		if seen[tri] {
			continue
		}
		seen[tri] = true
		subs = append(subs, sqlTriNode{kind: sqlTriLeaf, tri: tri})
	}
	if len(subs) == 0 {
		return sqlTriNode{kind: sqlTriAll}
	}
	if len(subs) == 1 {
		return subs[0]
	}
	return sqlTriNode{kind: sqlTriAnd, sub: subs}
}

func evalSQLiteTrigramAST(ctx context.Context, store *sqlite.Store, viewGen int64, layerInt int, n sqlTriNode) ([]uint32, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	switch n.kind {
	case sqlTriAll:
		return nil, true, nil
	case sqlTriNone:
		return nil, false, nil
	case sqlTriLeaf:
		ids, err := store.GetTrigramPostings(viewGen, layerInt, n.tri)
		return ids, false, err
	case sqlTriAnd:
		var acc []uint32
		hasAcc := false
		for _, sub := range n.sub {
			ids, isAll, err := evalSQLiteTrigramAST(ctx, store, viewGen, layerInt, sub)
			if err != nil {
				return nil, false, err
			}
			if isAll {
				continue
			}
			if len(ids) == 0 {
				return nil, false, nil
			}
			if !hasAcc {
				acc = ids
				hasAcc = true
				continue
			}
			acc = trigram.Intersect(acc, ids)
			if len(acc) == 0 {
				return nil, false, nil
			}
		}
		if !hasAcc {
			return nil, true, nil
		}
		return acc, false, nil
	case sqlTriOr:
		var acc []uint32
		for _, sub := range n.sub {
			ids, isAll, err := evalSQLiteTrigramAST(ctx, store, viewGen, layerInt, sub)
			if err != nil {
				return nil, false, err
			}
			if isAll {
				return nil, true, nil
			}
			acc = trigram.Union(acc, ids)
		}
		return acc, false, nil
	default:
		return nil, true, nil
	}
}

func lowerASCIIString(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func isSpaceASCII(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// sortReachPKs deterministically orders PKs (keeping varint/pack helper unused check clean).
var _ = binary.LittleEndian
var _ = sort.Slice
