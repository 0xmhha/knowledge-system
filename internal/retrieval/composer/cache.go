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
	"github.com/0xmhha/knowledge-system/pkg/spi"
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

func loadViewCache(ctx context.Context, store spi.GraphStore, viewGen int64, configOverride string) (*viewCache, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	gbp, hasBuildPort := store.(spi.GraphBuildPort)
	if vc.configName == "" {
		if hasBuildPort {
			if cfg, ok, err := gbp.GetBuildConfig(0); err == nil && ok && cfg.ConfigID != "" {
				vc.configName = cfg.ConfigID
			}
		}
		if vc.configName == "" {
			vc.configName = "default"
		}
	}

	if err := vc.loadFileBlobMetadata(ctx, store, gbp, hasBuildPort, viewGen); err != nil {
		return nil, err
	}
	if err := vc.loadViewSymbols(ctx, store, viewGen); err != nil {
		return nil, err
	}
	if err := vc.loadViewEdges(ctx, store, viewGen); err != nil {
		return nil, err
	}
	vc.buildProdOutAdj()
	vc.hits = graph.ComputeHITSWithOptions(vc.allSymbols, vc.edges, graph.DefaultHITSOptions())
	if hasBuildPort {
		if err := vc.loadBuildPortData(ctx, gbp, viewGen); err != nil {
			return nil, err
		}
	}
	return vc, nil
}

func (vc *viewCache) loadFileBlobMetadata(ctx context.Context, store spi.GraphStore, gbp spi.GraphBuildPort, hasBuildPort bool, viewGen int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		fileBlobs []model.FileBlob
		err       error
	)
	if hasBuildPort {
		fileBlobs, err = gbp.ListFileBlobMeta(viewGen)
	} else {
		fileBlobs, err = store.ListFileBlobs(viewGen)
	}
	if err != nil {
		return fmt.Errorf("load file_blobs metadata: %w", err)
	}
	for _, fb := range fileBlobs {
		meta := model.FileBlob{
			FileID:    fb.FileID,
			ViewGen:   fb.ViewGen,
			FilePath:  fb.FilePath,
			Language:  fb.Language,
			Layer:     fb.Layer,
			SHA256:    fb.SHA256,
			ByteLen:   fb.ByteLen,
			LineCount: fb.LineCount,
		}
		vc.filesByID[meta.FileID] = meta
		vc.filesByPath[meta.FilePath] = meta
		if li := meta.Layer.Int(); li >= 0 && li < 4 {
			vc.layerFileIDs[li] = append(vc.layerFileIDs[li], meta.FileID)
		}
	}
	return nil
}

func (vc *viewCache) loadViewSymbols(ctx context.Context, store spi.GraphStore, viewGen int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	syms, err := store.ListSymbols(viewGen)
	if err != nil {
		return fmt.Errorf("load symbols: %w", err)
	}
	for _, sym := range syms {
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
	return nil
}

func (vc *viewCache) loadViewEdges(ctx context.Context, store spi.GraphStore, viewGen int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	edges, err := store.ListEdges(viewGen)
	if err != nil {
		return fmt.Errorf("load edges: %w", err)
	}
	for _, e := range edges {
		vc.edges = append(vc.edges, e)
		vc.edgesBySrc[e.SrcPK] = append(vc.edgesBySrc[e.SrcPK], e)
		vc.edgesByDst[e.DstPK] = append(vc.edgesByDst[e.DstPK], e)
		if !e.IsCrossLayer && e.KindID != model.EdgeTests {
			vc.prodEdges = append(vc.prodEdges, e)
		}
	}
	return nil
}

func (vc *viewCache) buildProdOutAdj() {
	adjSeen := make(map[[2]int64]struct{})
	for _, e := range vc.prodEdges {
		if e.SrcPK == 0 || e.DstPK == 0 || e.SrcPK == e.DstPK || e.KindID == model.EdgeImports {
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
}

func (vc *viewCache) loadBuildPortData(ctx context.Context, gbp spi.GraphBuildPort, viewGen int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reaches, err := gbp.ListReachEntries(viewGen)
	if err != nil {
		return fmt.Errorf("load reach_index: %w", err)
	}
	for _, re := range reaches {
		vc.reachByPK[re.TargetPK] = re
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	findings, err := gbp.ListSafetyFindings(viewGen)
	if err != nil {
		return fmt.Errorf("load safety_findings: %w", err)
	}
	for _, sf := range findings {
		vc.findings[sf.SymPK] = append(vc.findings[sf.SymPK], sf)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	refs, err := gbp.ListUnresolvedRefs(viewGen)
	if err != nil {
		return fmt.Errorf("load unresolved_refs: %w", err)
	}
	for _, ur := range refs {
		vc.unresolved[ur.SrcPK] = append(vc.unresolved[ur.SrcPK], ur)
	}
	return nil
}

func (vc *viewCache) getFileBlob(store spi.GraphReader, fileID int64) (model.FileBlob, bool, error) {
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
func (vc *viewCache) matchRegexViaTrigrams(ctx context.Context, store spi.GraphReader, pattern string, layer model.Layer, maxMatches int) ([]RegexMatch, error) {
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

func (vc *viewCache) prefilterFileIDsFromTrigrams(ctx context.Context, store spi.GraphReader, layerInt int, pattern string, allLayerFileIDs []int64) ([]int64, error) {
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

func evalSQLiteTrigramAST(ctx context.Context, store spi.GraphReader, viewGen int64, layerInt int, n sqlTriNode) ([]uint32, bool, error) {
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
