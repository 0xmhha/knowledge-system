package graph

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

// ErrSymbolNotFound indicates that a queried SymbolID does not exist in the
// active view generation.
var ErrSymbolNotFound = errors.New("graph: symbol not found")

// RegexHit represents a single source line matching a LocateRegex query.
type RegexHit struct {
	FilePath string
	Layer    model.Layer
	Line     int
	Text     string
}

// ImpactedSymbol describes a symbol in the reverse-dependency blast radius of
// a target symbol.
type ImpactedSymbol struct {
	Symbol       model.Symbol
	Depth        int
	IsCrossLang  bool
	EdgeKind     model.EdgeKindID
	Provenance   model.ProvenanceTier
	DispatchKind string
}

// ImpactResult summarizes the reverse reachability blast radius for Target,
// including precomputed ReachIndex metadata and cross-language callers.
type ImpactResult struct {
	Target           model.Symbol
	Reach            *model.ReachEntry
	Impacted         []ImpactedSymbol
	CrossLangCallers []ImpactedSymbol
	TotalImpacted    int
	D3Count          int
}

// FlowResult represents a directed shortest call/dependency path between two
// symbols along with the connecting edges (preserving ProvenanceTier).
type FlowResult struct {
	Found   bool
	Symbols []model.Symbol
	Edges   []model.Edge
	Depth   int
}

// Querier provides read-only graph location, edge traversal, blast-radius
// impact analysis, and shortest-path flow tracing over an spi.GraphReader.
type Querier struct {
	store spi.GraphReader
}

// NewQuerier constructs a read-only graph Querier backed by store.
func NewQuerier(store spi.GraphReader) *Querier {
	return &Querier{store: store}
}

// LocateExact resolves symbols matching name by canonical SymbolID,
// QualifiedName, or SimpleName in the active generation.
func (q *Querier) LocateExact(ctx context.Context, name string, limit int) ([]model.Symbol, error) {
	if err := q.checkReady(ctx); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}

	viewGen, err := q.store.ActiveViewGen()
	if err != nil {
		return nil, fmt.Errorf("graph.LocateExact: active view_gen: %w", err)
	}
	if viewGen <= 0 {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var out []model.Symbol
	add := func(sym model.Symbol) {
		if sym.SymbolID == "" {
			return
		}
		if _, dup := seen[sym.SymbolID]; dup {
			return
		}
		seen[sym.SymbolID] = struct{}{}
		out = append(out, sym)
	}

	if strings.Contains(name, ":") {
		if sym, ok, err := q.store.GetSymbolByID(viewGen, name); err != nil {
			return nil, fmt.Errorf("graph.LocateExact: get by ID: %w", err)
		} else if ok {
			add(sym)
		}
	}

	qHits, err := q.store.FindSymbolsByQName(viewGen, name, limit)
	if err != nil {
		return nil, fmt.Errorf("graph.LocateExact: find by qname: %w", err)
	}
	for _, s := range qHits {
		add(s)
		if len(out) >= limit {
			return out[:limit], nil
		}
	}

	sHits, err := q.store.FindSymbolsBySimpleName(viewGen, name, "", false, limit)
	if err != nil {
		return nil, fmt.Errorf("graph.LocateExact: find by simple name: %w", err)
	}
	for _, s := range sHits {
		add(s)
		if len(out) >= limit {
			return out[:limit], nil
		}
	}

	return out, nil
}

// LocateRegex performs trigram-prefiltered regular expression search over
// FileBlobs in the active generation.
func (q *Querier) LocateRegex(ctx context.Context, pattern string, limit int) ([]RegexHit, error) {
	if err := q.checkReady(ctx); err != nil {
		return nil, err
	}
	if pattern == "" {
		return nil, errors.New("graph.LocateRegex: empty pattern")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("graph.LocateRegex: invalid regexp: %w", err)
	}
	if limit <= 0 {
		limit = 50
	}

	viewGen, err := q.store.ActiveViewGen()
	if err != nil {
		return nil, fmt.Errorf("graph.LocateRegex: active view_gen: %w", err)
	}
	if viewGen <= 0 {
		return nil, nil
	}

	blobs, err := q.store.ListFileBlobs(viewGen)
	if err != nil {
		return nil, fmt.Errorf("graph.LocateRegex: list file_blobs: %w", err)
	}
	if len(blobs) == 0 {
		return nil, nil
	}

	stats, statsErr := q.store.Stats(viewGen)
	useTrigrams := statsErr == nil && stats.FileTrigrams > 0

	var triRoot triQueryNode
	if useTrigrams {
		if synRe, synErr := syntax.Parse(pattern, syntax.Perl); synErr == nil {
			triRoot = extractLowerTrigramAST(synRe)
		} else {
			triRoot = triQueryNode{kind: triKindAll}
		}
		if triRoot.kind == triKindNone {
			return nil, nil
		}
	}

	candidates, err := q.selectCandidateBlobs(ctx, viewGen, blobs, useTrigrams, triRoot)
	if err != nil {
		return nil, err
	}

	var hits []RegexHit
	for _, fb := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text := string(fb.Content)
		if text == "" && fb.LineCount > 0 {
			loaded, lErr := q.store.GetFileLines(viewGen, fb.FileID, 1, fb.LineCount)
			if lErr == nil {
				text = loaded
			}
		}
		if text == "" {
			continue
		}
		lines := strings.Split(text, "\n")
		for idx, line := range lines {
			trimmed := strings.TrimSuffix(line, "\r")
			if re.MatchString(trimmed) {
				hits = append(hits, RegexHit{
					FilePath: fb.FilePath,
					Layer:    fb.Layer,
					Line:     idx + 1,
					Text:     trimmed,
				})
				if len(hits) >= limit {
					return hits, nil
				}
			}
		}
	}
	return hits, nil
}

// EdgesFrom returns outgoing edges from symbolID (optionally filtered by kinds).
func (q *Querier) EdgesFrom(ctx context.Context, symbolID string, kinds ...model.EdgeKindID) ([]model.Edge, error) {
	if err := q.checkReady(ctx); err != nil {
		return nil, err
	}
	viewGen, sym, err := q.resolveSymbol(symbolID)
	if err != nil {
		return nil, err
	}
	return q.store.GetEdgesBySrc(viewGen, sym.SymPK, kinds, true)
}

// EdgesTo returns incoming edges targeting symbolID (optionally filtered by kinds).
func (q *Querier) EdgesTo(ctx context.Context, symbolID string, kinds ...model.EdgeKindID) ([]model.Edge, error) {
	if err := q.checkReady(ctx); err != nil {
		return nil, err
	}
	viewGen, sym, err := q.resolveSymbol(symbolID)
	if err != nil {
		return nil, err
	}
	return q.store.GetEdgesByDst(viewGen, sym.SymPK, kinds, true)
}

// Impact computes the reverse-dependency blast radius of symbolID up to
// maxDepth hops (default 3) using precomputed ReachIndex entries combined with
// live BFS traversal over incoming dependent edges and GetCallers (including
// cross-language callers).
func (q *Querier) Impact(ctx context.Context, symbolID string, maxDepth int) (ImpactResult, error) {
	if err := q.checkReady(ctx); err != nil {
		return ImpactResult{}, err
	}
	if maxDepth <= 0 {
		maxDepth = 3
	}
	viewGen, target, err := q.resolveSymbol(symbolID)
	if err != nil {
		return ImpactResult{}, err
	}

	res := ImpactResult{Target: target}
	if reach, ok, err := q.store.GetReach(viewGen, target.SymPK); err == nil && ok {
		rc := reach
		res.Reach = &rc
		res.D3Count = reach.D3Count
	}

	type queueItem struct {
		sym   model.Symbol
		depth int
	}
	visited := map[int64]bool{target.SymPK: true}
	impactedByPK := make(map[int64]ImpactedSymbol)
	queue := []queueItem{{sym: target, depth: 0}}

	recordNeighbor := func(srcSym model.Symbol, depth int, edge model.Edge, peerLang string) {
		if srcSym.SymPK == 0 || visited[srcSym.SymPK] {
			return
		}
		visited[srcSym.SymPK] = true
		crossLang := (srcSym.Language != "" && target.Language != "" && srcSym.Language != target.Language) ||
			(srcSym.Language != "" && peerLang != "" && srcSym.Language != peerLang)
		imp := ImpactedSymbol{
			Symbol:       srcSym,
			Depth:        depth,
			IsCrossLang:  crossLang,
			EdgeKind:     edge.KindID,
			Provenance:   edge.Provenance,
			DispatchKind: edge.DispatchKind,
		}
		impactedByPK[srcSym.SymPK] = imp
		queue = append(queue, queueItem{sym: srcSym, depth: depth})
	}

	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return ImpactResult{}, err
		}
		cur := queue[head]
		if cur.depth >= maxDepth {
			continue
		}
		nextDepth := cur.depth + 1

		// 1. Incoming edges via GetEdgesByDst (covers cross-language Serves/Requests/BindsTo/LinksTo/etc.).
		inEdges, err := q.store.GetEdgesByDst(viewGen, cur.sym.SymPK, nil, true)
		if err != nil {
			return ImpactResult{}, fmt.Errorf("graph.Impact: get incoming edges: %w", err)
		}
		for _, e := range inEdges {
			if !isReachDependentEdge(e.KindID) || e.SrcPK == 0 || visited[e.SrcPK] {
				continue
			}
			srcSym, ok, err := q.store.GetSymbolByPK(e.SrcPK)
			if err != nil || !ok {
				continue
			}
			recordNeighbor(srcSym, nextDepth, e, cur.sym.Language)
		}

		// 2. Fallback via GetCallers in case the store serves callers separately.
		callers, err := q.store.GetCallers(viewGen, cur.sym.SymPK, true, 0)
		if err == nil {
			for _, se := range callers {
				if se.Symbol.SymPK == 0 || visited[se.Symbol.SymPK] {
					continue
				}
				recordNeighbor(se.Symbol, nextDepth, se.Edge, cur.sym.Language)
			}
		}
	}

	// Incorporate any ReachIndex D1/D2 PKs not yet visited (e.g., stores with precomputed reach only).
	if res.Reach != nil {
		for _, pk := range res.Reach.D1PKs {
			if visited[pk] || maxDepth < 1 {
				continue
			}
			if sym, ok, err := q.store.GetSymbolByPK(pk); err == nil && ok {
				visited[pk] = true
				impactedByPK[pk] = ImpactedSymbol{
					Symbol:      sym,
					Depth:       1,
					IsCrossLang: sym.Language != "" && target.Language != "" && sym.Language != target.Language,
				}
			}
		}
		if maxDepth >= 2 {
			for _, pk := range res.Reach.D2PKs {
				if visited[pk] {
					continue
				}
				if sym, ok, err := q.store.GetSymbolByPK(pk); err == nil && ok {
					visited[pk] = true
					impactedByPK[pk] = ImpactedSymbol{
						Symbol:      sym,
						Depth:       2,
						IsCrossLang: sym.Language != "" && target.Language != "" && sym.Language != target.Language,
					}
				}
			}
		}
	}

	impacted := make([]ImpactedSymbol, 0, len(impactedByPK))
	var crossCallers []ImpactedSymbol
	for _, imp := range impactedByPK {
		impacted = append(impacted, imp)
		if imp.IsCrossLang {
			crossCallers = append(crossCallers, imp)
		}
	}
	sortImpacted := func(s []ImpactedSymbol) {
		sort.Slice(s, func(i, j int) bool {
			if s[i].Depth != s[j].Depth {
				return s[i].Depth < s[j].Depth
			}
			return s[i].Symbol.SymbolID < s[j].Symbol.SymbolID
		})
	}
	sortImpacted(impacted)
	sortImpacted(crossCallers)

	res.Impacted = impacted
	res.CrossLangCallers = crossCallers
	res.TotalImpacted = len(impacted)
	return res, nil
}

type flowParentLink struct {
	prevPK int64
	edge   model.Edge
}

// Flow finds a shortest directed path from srcSymbolID to dstSymbolID within
// maxDepth hops using BFS over outgoing edges (GetEdgesBySrc / GetCallees),
// preserving connecting edges and their ProvenanceTier.
func (q *Querier) Flow(ctx context.Context, srcSymbolID, dstSymbolID string, maxDepth int) (FlowResult, error) {
	if err := q.checkReady(ctx); err != nil {
		return FlowResult{}, err
	}
	if maxDepth <= 0 {
		maxDepth = 8
	}
	viewGen, srcSym, err := q.resolveSymbol(srcSymbolID)
	if err != nil {
		return FlowResult{}, err
	}
	_, dstSym, err := q.resolveSymbol(dstSymbolID)
	if err != nil {
		return FlowResult{}, err
	}
	if srcSym.SymPK == dstSym.SymPK {
		return FlowResult{
			Found:   true,
			Symbols: []model.Symbol{srcSym},
			Depth:   0,
		}, nil
	}

	visited := map[int64]bool{srcSym.SymPK: true}
	parents := make(map[int64]flowParentLink)
	symCache := map[int64]model.Symbol{
		srcSym.SymPK: srcSym,
		dstSym.SymPK: dstSym,
	}

	type queueItem struct {
		pk    int64
		depth int
	}
	queue := []queueItem{{pk: srcSym.SymPK, depth: 0}}

	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return FlowResult{}, err
		}
		cur := queue[head]
		if cur.depth >= maxDepth {
			continue
		}

		outEdges, err := q.store.GetEdgesBySrc(viewGen, cur.pk, nil, true)
		if err != nil {
			return FlowResult{}, fmt.Errorf("graph.Flow: get outgoing edges: %w", err)
		}
		if len(outEdges) == 0 {
			if callees, cErr := q.store.GetCallees(viewGen, cur.pk, true, 0); cErr == nil {
				for _, se := range callees {
					outEdges = append(outEdges, se.Edge)
					if se.Symbol.SymPK != 0 {
						symCache[se.Symbol.SymPK] = se.Symbol
					}
				}
			}
		}

		// Prefer higher-provenance edges first when multiple shortest paths tie.
		sort.Slice(outEdges, func(i, j int) bool {
			if outEdges[i].Provenance != outEdges[j].Provenance {
				return outEdges[i].Provenance > outEdges[j].Provenance
			}
			if outEdges[i].DstPK != outEdges[j].DstPK {
				return outEdges[i].DstPK < outEdges[j].DstPK
			}
			return outEdges[i].KindID < outEdges[j].KindID
		})

		for _, e := range outEdges {
			if e.DstPK == 0 || e.DstPK == cur.pk || visited[e.DstPK] {
				continue
			}
			visited[e.DstPK] = true
			parents[e.DstPK] = flowParentLink{prevPK: cur.pk, edge: e}
			if e.DstPK == dstSym.SymPK {
				return q.buildFlowResult(srcSym.SymPK, dstSym.SymPK, parents, symCache), nil
			}
			queue = append(queue, queueItem{pk: e.DstPK, depth: cur.depth + 1})
		}
	}

	return FlowResult{Found: false}, nil
}

func (q *Querier) buildFlowResult(
	srcPK, dstPK int64,
	parents map[int64]flowParentLink,
	symCache map[int64]model.Symbol,
) FlowResult {
	var revSyms []model.Symbol
	var revEdges []model.Edge

	cur := dstPK
	for cur != srcPK {
		sym, ok := symCache[cur]
		if !ok {
			if loaded, found, err := q.store.GetSymbolByPK(cur); err == nil && found {
				sym = loaded
			}
		}
		revSyms = append(revSyms, sym)
		pl := parents[cur]
		revEdges = append(revEdges, pl.edge)
		cur = pl.prevPK
	}
	revSyms = append(revSyms, symCache[srcPK])

	for l, r := 0, len(revSyms)-1; l < r; l, r = l+1, r-1 {
		revSyms[l], revSyms[r] = revSyms[r], revSyms[l]
	}
	for l, r := 0, len(revEdges)-1; l < r; l, r = l+1, r-1 {
		revEdges[l], revEdges[r] = revEdges[r], revEdges[l]
	}

	return FlowResult{
		Found:   true,
		Symbols: revSyms,
		Edges:   revEdges,
		Depth:   len(revEdges),
	}
}

func (q *Querier) checkReady(ctx context.Context) error {
	if q == nil || q.store == nil {
		return errors.New("graph.Querier: nil GraphReader")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (q *Querier) resolveSymbol(symbolID string) (int64, model.Symbol, error) {
	viewGen, err := q.store.ActiveViewGen()
	if err != nil {
		return 0, model.Symbol{}, fmt.Errorf("graph: active view_gen: %w", err)
	}
	if viewGen <= 0 {
		return 0, model.Symbol{}, fmt.Errorf("%w: %s", ErrSymbolNotFound, symbolID)
	}
	sym, ok, err := q.store.GetSymbolByID(viewGen, symbolID)
	if err != nil {
		return 0, model.Symbol{}, fmt.Errorf("graph: get symbol %q: %w", symbolID, err)
	}
	if !ok {
		return 0, model.Symbol{}, fmt.Errorf("%w: %s", ErrSymbolNotFound, symbolID)
	}
	return viewGen, sym, nil
}

func (q *Querier) selectCandidateBlobs(
	ctx context.Context,
	viewGen int64,
	blobs []model.FileBlob,
	useTrigrams bool,
	triRoot triQueryNode,
) ([]model.FileBlob, error) {
	if !useTrigrams || triRoot.kind == triKindAll {
		sorted := make([]model.FileBlob, len(blobs))
		copy(sorted, blobs)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].FilePath < sorted[j].FilePath })
		return sorted, nil
	}

	byLayer := make(map[int][]model.FileBlob)
	for _, fb := range blobs {
		li := fb.Layer.Int()
		if li < 0 || li > 2 {
			continue
		}
		byLayer[li] = append(byLayer[li], fb)
	}

	var candidates []model.FileBlob
	for _, layerInt := range []int{0, 1, 2} {
		list := byLayer[layerInt]
		if len(list) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sort.Slice(list, func(i, j int) bool { return list[i].FileID < list[j].FileID })
		docIDs, isAll, err := q.evalTrigramAST(viewGen, layerInt, triRoot)
		if err != nil {
			return nil, err
		}
		if isAll {
			candidates = append(candidates, list...)
			continue
		}
		for _, id := range docIDs {
			idx := int(id)
			if idx >= 0 && idx < len(list) {
				candidates = append(candidates, list[idx])
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].FilePath < candidates[j].FilePath })
	return candidates, nil
}

type triNodeKind uint8

const (
	triKindAll triNodeKind = iota
	triKindNone
	triKindLeaf
	triKindAnd
	triKindOr
)

type triQueryNode struct {
	kind triNodeKind
	tri  [3]byte
	sub  []triQueryNode
}

func extractLowerTrigramAST(re *syntax.Regexp) triQueryNode {
	if re == nil {
		return triQueryNode{kind: triKindAll}
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return triQueryNode{kind: triKindNone}
	case syntax.OpLiteral:
		return lowerStringToTriAND(lowerASCIIString(string(re.Rune)))
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			return extractLowerTrigramAST(re.Sub[0])
		}
		return triQueryNode{kind: triKindAll}
	case syntax.OpPlus:
		if len(re.Sub) > 0 {
			return extractLowerTrigramAST(re.Sub[0])
		}
		return triQueryNode{kind: triKindAll}
	case syntax.OpRepeat:
		if re.Min > 0 && len(re.Sub) > 0 {
			return extractLowerTrigramAST(re.Sub[0])
		}
		return triQueryNode{kind: triKindAll}
	case syntax.OpConcat:
		var subs []triQueryNode
		var litBuf strings.Builder
		flushLit := func() {
			if litBuf.Len() >= 3 {
				n := lowerStringToTriAND(lowerASCIIString(litBuf.String()))
				if n.kind != triKindAll {
					subs = append(subs, n)
				}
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
			if n.kind == triKindNone {
				return triQueryNode{kind: triKindNone}
			}
			if n.kind != triKindAll {
				subs = append(subs, n)
			}
		}
		flushLit()
		if len(subs) == 0 {
			return triQueryNode{kind: triKindAll}
		}
		if len(subs) == 1 {
			return subs[0]
		}
		return triQueryNode{kind: triKindAnd, sub: subs}
	case syntax.OpAlternate:
		subs := make([]triQueryNode, 0, len(re.Sub))
		for _, sub := range re.Sub {
			n := extractLowerTrigramAST(sub)
			if n.kind == triKindAll {
				return triQueryNode{kind: triKindAll}
			}
			if n.kind != triKindNone {
				subs = append(subs, n)
			}
		}
		if len(subs) == 0 {
			return triQueryNode{kind: triKindNone}
		}
		if len(subs) == 1 {
			return subs[0]
		}
		return triQueryNode{kind: triKindOr, sub: subs}
	default:
		return triQueryNode{kind: triKindAll}
	}
}

func lowerStringToTriAND(s string) triQueryNode {
	if len(s) < 3 {
		return triQueryNode{kind: triKindAll}
	}
	var subs []triQueryNode
	seen := make(map[[3]byte]bool)
	for i := 0; i <= len(s)-3; i++ {
		b0, b1, b2 := s[i], s[i+1], s[i+2]
		if isASCIIWhitespace(b0) && isASCIIWhitespace(b1) && isASCIIWhitespace(b2) {
			continue
		}
		tri := [3]byte{b0, b1, b2}
		if seen[tri] {
			continue
		}
		seen[tri] = true
		subs = append(subs, triQueryNode{kind: triKindLeaf, tri: tri})
	}
	if len(subs) == 0 {
		return triQueryNode{kind: triKindAll}
	}
	if len(subs) == 1 {
		return subs[0]
	}
	return triQueryNode{kind: triKindAnd, sub: subs}
}

func (q *Querier) evalTrigramAST(viewGen int64, layerInt int, n triQueryNode) ([]uint32, bool, error) {
	switch n.kind {
	case triKindAll:
		return nil, true, nil
	case triKindNone:
		return nil, false, nil
	case triKindLeaf:
		ids, err := q.store.GetTrigramPostings(viewGen, layerInt, n.tri)
		return ids, false, err
	case triKindAnd:
		var acc []uint32
		hasAcc := false
		for _, sub := range n.sub {
			ids, isAll, err := q.evalTrigramAST(viewGen, layerInt, sub)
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
	case triKindOr:
		var acc []uint32
		for _, sub := range n.sub {
			ids, isAll, err := q.evalTrigramAST(viewGen, layerInt, sub)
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
