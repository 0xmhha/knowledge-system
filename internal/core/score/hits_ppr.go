// Package score implements integer-PK graph ranking (Provenance-Weighted HITS,
// Query-Seeded Personalized PageRank), precomputed Depth-1..3 reverse
// reachability, and ALT (A*, Landmarks, Triangle inequality) shortest-path
// search over Universal Symbol Contract v2.
package score

import (
	"math"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/model"
)

// ProvenanceTierWeight returns the reliability weight in [0, 1] for a
// ProvenanceTier and optional edge dispatchKind.
//
// Canonical tier weights:
//   - TierCompilerVerified (5): 1.00
//   - TierStaticFlow (4):       0.90
//   - TierRuntimeObserved (3):  0.85
//   - TierASTStructural (2):    0.60
//   - TierTypeHierarchy (1):    0.15
//
// An explicit type-hierarchy/CHA dispatchKind caps the weight at 0.15 even if
// the caller tagged the edge with a higher tier.
func ProvenanceTierWeight(tier model.ProvenanceTier, dispatchKind string) float64 {
	dk := strings.ToLower(strings.TrimSpace(dispatchKind))
	if dk == "type_hierarchy" || dk == "cha" {
		return 0.15
	}

	switch tier {
	case model.TierCompilerVerified:
		return 1.0
	case model.TierStaticFlow:
		return 0.90
	case model.TierRuntimeObserved:
		return 0.85
	case model.TierASTStructural:
		return 0.60
	case model.TierTypeHierarchy:
		return 0.15
	default:
		switch dk {
		case "vta", "interface_method":
			return 0.90
		case "func_value", "closure", "method_value":
			return 0.75
		default:
			return 0.50
		}
	}
}

// HITSResult holds L2-normalized Authority and Hub scores keyed by SymPK,
// along with Effective[pk] = Authority[pk] / (1.0 + Hub[pk]) which demotes
// generic high-fan-out utility sinks while elevating domain core authorities.
type HITSResult struct {
	Authority map[int64]float64
	Hub       map[int64]float64
	Effective map[int64]float64
}

// HITSOptions configures regularized Provenance-Weighted HITS.
type HITSOptions struct {
	Iters          int
	ProductionOnly bool
	Damping        float64
}

// DefaultHITSOptions returns the recommended production-only HITS defaults.
func DefaultHITSOptions() HITSOptions {
	return HITSOptions{
		Iters:          30,
		ProductionOnly: true,
		Damping:        0.15,
	}
}

// ComputeHITS runs regularized L2-normalized HITS over production symbols
// keyed by compact int64 SymPK.
func ComputeHITS(symbols []model.Symbol, edges []model.Edge, iters int) HITSResult {
	opts := DefaultHITSOptions()
	if iters > 0 {
		opts.Iters = iters
	}
	return ComputeHITSWithOptions(symbols, edges, opts)
}

// ComputeHITSWithOptions runs regularized L2-normalized HITS with explicit options.
func ComputeHITSWithOptions(symbols []model.Symbol, edges []model.Edge, opts HITSOptions) HITSResult {
	res := HITSResult{
		Authority: make(map[int64]float64),
		Hub:       make(map[int64]float64),
		Effective: make(map[int64]float64),
	}
	if len(symbols) == 0 {
		return res
	}
	if opts.Iters <= 0 {
		opts.Iters = 30
	}
	if opts.Damping <= 0 || opts.Damping >= 1 {
		opts.Damping = 0.15
	}

	pks, pkToIdx := indexParticipantSymbols(symbols, opts.ProductionOnly)
	n := len(pks)
	if n == 0 {
		return res
	}

	type weightedEdge struct {
		peer int
		w    float64
	}
	inEdges := make([][]weightedEdge, n)
	outEdges := make([][]weightedEdge, n)
	edgeCount := 0

	for _, e := range edges {
		if e.SrcPK == 0 || e.DstPK == 0 || e.SrcPK == e.DstPK {
			continue
		}
		if opts.ProductionOnly && (e.IsCrossLayer || e.KindID == model.EdgeTests) {
			continue
		}
		si, ok1 := pkToIdx[e.SrcPK]
		di, ok2 := pkToIdx[e.DstPK]
		if !ok1 || !ok2 {
			continue
		}
		w := edgeRankingWeight(e)
		if w <= 0 {
			continue
		}
		inEdges[di] = append(inEdges[di], weightedEdge{peer: si, w: w})
		outEdges[si] = append(outEdges[si], weightedEdge{peer: di, w: w})
		edgeCount++
	}

	if edgeCount == 0 {
		for _, pk := range pks {
			res.Authority[pk] = 0
			res.Hub[pk] = 0
			res.Effective[pk] = 0
		}
		return res
	}

	initVal := 1.0 / math.Sqrt(float64(n))
	auth := make([]float64, n)
	hub := make([]float64, n)
	baseAuth := make([]float64, n)
	baseHub := make([]float64, n)
	newAuth := make([]float64, n)
	newHub := make([]float64, n)

	for i := 0; i < n; i++ {
		auth[i] = initVal
		hub[i] = initVal
		for _, in := range inEdges[i] {
			baseAuth[i] += in.w
		}
		for _, out := range outEdges[i] {
			baseHub[i] += out.w
		}
	}
	l2Normalize(baseAuth)
	l2Normalize(baseHub)

	damping := opts.Damping
	for it := 0; it < opts.Iters; it++ {
		for v := 0; v < n; v++ {
			sum := 0.0
			for _, in := range inEdges[v] {
				sum += in.w * hub[in.peer]
			}
			newAuth[v] = sum
		}
		l2Normalize(newAuth)
		for v := 0; v < n; v++ {
			newAuth[v] = (1.0-damping)*newAuth[v] + damping*baseAuth[v]
		}
		l2Normalize(newAuth)

		for u := 0; u < n; u++ {
			sum := 0.0
			for _, out := range outEdges[u] {
				sum += out.w * newAuth[out.peer]
			}
			newHub[u] = sum
		}
		l2Normalize(newHub)
		for u := 0; u < n; u++ {
			newHub[u] = (1.0-damping)*newHub[u] + damping*baseHub[u]
		}
		l2Normalize(newHub)

		auth, newAuth = newAuth, auth
		hub, newHub = newHub, hub
	}

	for i, pk := range pks {
		res.Authority[pk] = auth[i]
		res.Hub[pk] = hub[i]
		res.Effective[pk] = auth[i] / (1.0 + hub[i])
	}
	return res
}

// PPROptions configures query-seeded 2-3-hop Personalized PageRank over int64 SymPKs.
type PPROptions struct {
	Alpha          float64 // restart probability toward seeds (default 0.15)
	MaxHops        int     // max hop radius around seeds (default 3)
	Iters          int     // power-iteration steps (default 20)
	ProductionOnly bool    // exclude non-production symbols and cross-layer edges
	ReverseWeight  float64 // damping multiplier for reverse (caller) edges (default 0.7)
}

// DefaultPPROptions returns the recommended defaults for production-first
// query-seeded Personalized PageRank.
func DefaultPPROptions() PPROptions {
	return PPROptions{
		Alpha:          0.15,
		MaxHops:        3,
		Iters:          20,
		ProductionOnly: true,
		ReverseWeight:  0.7,
	}
}

// ComputePPR runs query-seeded Personalized PageRank within opts.MaxHops
// provenance-weighted bidirectional hops of seeds, keyed by SymPK.
func ComputePPR(symbols []model.Symbol, edges []model.Edge, seeds map[int64]float64, opts PPROptions) map[int64]float64 {
	out := make(map[int64]float64)
	if len(symbols) == 0 || len(seeds) == 0 {
		return out
	}

	if opts.Alpha <= 0 || opts.Alpha >= 1 {
		opts.Alpha = 0.15
	}
	if opts.MaxHops <= 0 {
		opts.MaxHops = 3
	}
	if opts.Iters <= 0 {
		opts.Iters = 20
	}
	if opts.ReverseWeight <= 0 {
		opts.ReverseWeight = 0.7
	}

	pks, pkToIdx := indexParticipantSymbols(symbols, opts.ProductionOnly)
	n := len(pks)
	if n == 0 {
		return out
	}

	seedWeights := make(map[int]float64)
	totalSeed := 0.0
	for pk, w := range seeds {
		if w <= 0 {
			continue
		}
		if gi, ok := pkToIdx[pk]; ok {
			seedWeights[gi] += w
			totalSeed += w
		}
	}
	if totalSeed <= 0 {
		return out
	}

	type adjEdge struct {
		to int
		w  float64
	}
	fullAdj := make([][]adjEdge, n)
	for _, e := range edges {
		if e.SrcPK == 0 || e.DstPK == 0 || e.SrcPK == e.DstPK {
			continue
		}
		if opts.ProductionOnly && (e.IsCrossLayer || e.KindID == model.EdgeTests) {
			continue
		}
		si, ok1 := pkToIdx[e.SrcPK]
		di, ok2 := pkToIdx[e.DstPK]
		if !ok1 || !ok2 {
			continue
		}
		w := edgeRankingWeight(e)
		if w <= 0 {
			continue
		}
		fullAdj[si] = append(fullAdj[si], adjEdge{to: di, w: w})
		fullAdj[di] = append(fullAdj[di], adjEdge{to: si, w: w * opts.ReverseWeight})
	}

	// Restrict to the MaxHops bidirectional ego-graph around valid seeds.
	egoMap := make(map[int]int)
	egoPKs := make([]int64, 0, len(seedWeights)*4)
	type bfsItem struct {
		node int
		hop  int
	}
	queue := make([]bfsItem, 0, len(seedWeights)*4)
	for gi := range seedWeights {
		egoMap[gi] = len(egoPKs)
		egoPKs = append(egoPKs, pks[gi])
		queue = append(queue, bfsItem{node: gi, hop: 0})
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if cur.hop >= opts.MaxHops {
			continue
		}
		for _, ae := range fullAdj[cur.node] {
			if _, seen := egoMap[ae.to]; seen {
				continue
			}
			egoMap[ae.to] = len(egoPKs)
			egoPKs = append(egoPKs, pks[ae.to])
			queue = append(queue, bfsItem{node: ae.to, hop: cur.hop + 1})
		}
	}

	m := len(egoPKs)
	seedVec := make([]float64, m)
	for gi, w := range seedWeights {
		seedVec[egoMap[gi]] = w / totalSeed
	}

	egoAdj := make([][]adjEdge, m)
	outSum := make([]float64, m)
	for gi, li := range egoMap {
		for _, ae := range fullAdj[gi] {
			if lj, ok := egoMap[ae.to]; ok {
				egoAdj[li] = append(egoAdj[li], adjEdge{to: lj, w: ae.w})
				outSum[li] += ae.w
			}
		}
	}

	ppr := make([]float64, m)
	next := make([]float64, m)
	copy(ppr, seedVec)

	for it := 0; it < opts.Iters; it++ {
		for i := 0; i < m; i++ {
			next[i] = opts.Alpha * seedVec[i]
		}
		dangling := 0.0
		for i := 0; i < m; i++ {
			if outSum[i] <= 0 {
				dangling += ppr[i]
				continue
			}
			share := (1.0 - opts.Alpha) * ppr[i] / outSum[i]
			for _, ae := range egoAdj[i] {
				next[ae.to] += share * ae.w
			}
		}
		if dangling > 0 {
			add := (1.0 - opts.Alpha) * dangling
			for i := 0; i < m; i++ {
				next[i] += add * seedVec[i]
			}
		}
		ppr, next = next, ppr
	}

	for i, pk := range egoPKs {
		if ppr[i] > 0 {
			out[pk] = ppr[i]
		}
	}
	return out
}

func indexParticipantSymbols(symbols []model.Symbol, productionOnly bool) ([]int64, map[int64]int) {
	pks := make([]int64, 0, len(symbols))
	pkToIdx := make(map[int64]int, len(symbols))
	for _, sym := range symbols {
		if sym.SymPK == 0 {
			continue
		}
		if !isParticipantSymbol(sym, productionOnly) {
			continue
		}
		if _, dup := pkToIdx[sym.SymPK]; dup {
			continue
		}
		pkToIdx[sym.SymPK] = len(pks)
		pks = append(pks, sym.SymPK)
	}
	return pks, pkToIdx
}

func isParticipantSymbol(sym model.Symbol, productionOnly bool) bool {
	if productionOnly {
		if sym.Layer != "" && sym.Layer != model.LayerProduction {
			return false
		}
	}
	switch sym.Kind {
	case "external", "policy", "rationale":
		return false
	}
	return true
}

func edgeRankingWeight(e model.Edge) float64 {
	if e.KindID == model.EdgeTests {
		return 0.0
	}
	w := ProvenanceTierWeight(e.Provenance, e.DispatchKind)
	if w <= 0 {
		return 0.0
	}
	if e.Count > 1 {
		// Mild sublinear multiplicity factor so repeated call sites matter without dominating.
		w *= 1.0 + 0.15*math.Log1p(float64(e.Count-1))
	}
	return w
}

func l2Normalize(v []float64) {
	sumSq := 0.0
	for _, x := range v {
		sumSq += x * x
	}
	if sumSq <= 0 {
		return
	}
	inv := 1.0 / math.Sqrt(sumSq)
	for i := range v {
		v[i] *= inv
	}
}
