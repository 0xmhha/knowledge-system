package score

import (
	"math"

	"github.com/0xmhha/knowledge-system/internal/graph/graph"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

// ProvenanceWeight returns the compiler-provenance reliability weight in [0, 1]
// for edge e. Statement, history/meta, goroutine-duplicate, and self-loop
// dispatch-marker edges return 0.
func ProvenanceWeight(e types.Edge) float64 {
	if types.IsGoroutineCode(e) || types.IsDispatchMarker(e) || statementLink[e.Type] {
		return 0.0
	}
	switch e.Type {
	case types.EdgeChangedIn, types.EdgeBlame, types.EdgeHasHunk, types.EdgeAdjacent, types.EdgeModifies, types.EdgeJumpsTo:
		return 0.0
	case types.EdgeFlowsTo:
		if e.DispatchKind == types.DispatchReceived || e.DispatchKind == types.DispatchReflect {
			return 0.0
		}
		return 0.4
	case types.EdgeCalls, types.EdgeInvokes, types.EdgeWritesField, types.EdgeReadsField:
		return 1.0
	case types.EdgeDispatchesTo:
		switch e.DispatchKind {
		case "vta", "interface_method":
			return 0.9
		case "func_value", "closure", "method_value":
			return 0.75
		case "type_hierarchy":
			return 0.15
		default:
			return 0.5
		}
	case types.EdgeWritesMapping, types.EdgeReadsMapping, types.EdgeReferences,
		types.EdgeAccessedUnderLock, types.EdgeAcquiresLock, types.EdgeReleasesLock,
		types.EdgeSpawns, types.EdgeSendsTo, types.EdgeRecvsFrom,
		types.EdgeRPCCalls, types.EdgeGRPCCalls, types.EdgeGRPCListensOn,
		types.EdgeHTTPCalls, types.EdgeListensOn, types.EdgeHandlesMessage,
		types.EdgeHasModifier, types.EdgeEmitsEvent, types.EdgeRevertsWith,
		types.EdgeOverrides, types.EdgeAwaits:
		return 0.85
	case types.EdgeUsesType, types.EdgeInstantiates, types.EdgeImplements, types.EdgeExtends,
		types.EdgeBindsTo, types.EdgeUsesFor, types.EdgeTimeoutPath, types.EdgeCancellationPath,
		types.EdgeGovernedBy, types.EdgeHasSecurityPattern, types.EdgeDefines:
		return 0.4
	case types.EdgeContains, types.EdgeImports, types.EdgeExports:
		return 0.25
	default:
		return 0.25
	}
}

// HITSResult holds L2-normalized Authority and Hub vectors along with
// EffectiveScore = Authority / (1 + Hub), which demotes generic utility hubs
// while elevating true domain core authorities.
type HITSResult struct {
	Authority      map[string]float64
	Hub            map[string]float64
	EffectiveScore map[string]float64
}

// ComputeHITS runs provenance-weighted, L2-normalized iterative HITS over all
// non-meta, non-statement, non-external nodes in g.
func ComputeHITS(g *graph.Graph, iters int) HITSResult {
	res := HITSResult{
		Authority:      map[string]float64{},
		Hub:            map[string]float64{},
		EffectiveScore: map[string]float64{},
	}
	if g == nil || len(g.Nodes) == 0 {
		return res
	}
	if iters <= 0 {
		iters = 30
	}

	participants := make([]string, 0, len(g.Nodes))
	idx := make(map[string]int, len(g.Nodes))
	for _, nd := range g.Nodes {
		if !isParticipantNode(nd) {
			continue
		}
		if _, dup := idx[nd.ID]; dup {
			continue
		}
		idx[nd.ID] = len(participants)
		participants = append(participants, nd.ID)
	}
	n := len(participants)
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
	for _, e := range g.Edges {
		si, ok1 := idx[e.Src]
		di, ok2 := idx[e.Dst]
		if !ok1 || !ok2 {
			continue
		}
		w := ProvenanceWeight(e)
		if w <= 0 {
			continue
		}
		inEdges[di] = append(inEdges[di], weightedEdge{peer: si, w: w})
		outEdges[si] = append(outEdges[si], weightedEdge{peer: di, w: w})
		edgeCount++
	}

	if edgeCount == 0 {
		for _, id := range participants {
			res.Authority[id] = 0
			res.Hub[id] = 0
			res.EffectiveScore[id] = 0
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

	// Regularized HITS (Ng-Zheng-Jordan damping = 0.15) keeps multi-component
	// codebases from collapsing non-dominant packages to 0 while preserving
	// zero Authority for zero-in-degree nodes and zero Hub for zero-out-degree
	// nodes.
	const hitsDamping = 0.15
	for it := 0; it < iters; it++ {
		for v := 0; v < n; v++ {
			sum := 0.0
			for _, in := range inEdges[v] {
				sum += in.w * hub[in.peer]
			}
			newAuth[v] = sum
		}
		l2Normalize(newAuth)
		for v := 0; v < n; v++ {
			newAuth[v] = (1.0-hitsDamping)*newAuth[v] + hitsDamping*baseAuth[v]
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
			newHub[u] = (1.0-hitsDamping)*newHub[u] + hitsDamping*baseHub[u]
		}
		l2Normalize(newHub)

		auth, newAuth = newAuth, auth
		hub, newHub = newHub, hub
	}

	for i, id := range participants {
		res.Authority[id] = auth[i]
		res.Hub[id] = hub[i]
		res.EffectiveScore[id] = auth[i] / (1.0 + hub[i])
	}
	return res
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

// PPROptions configures query-seeded Personalized PageRank.
type PPROptions struct {
	Alpha          float64           // restart probability toward seeds (default 0.15)
	MaxHops        int               // max hop radius around seeds (default 3)
	Iters          int               // power-iteration steps (default 20)
	ProductionOnly bool              // exclude test files when true
	ReverseWeight  float64           // damping factor for caller (reverse) edges relative to callee edges (default 0.7)
	IsTestFile     func(string) bool // optional test-file classifier; defaults to testpath.IsTest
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

// ComputePPR computes query-seeded Personalized PageRank concentrated within
// opts.MaxHops bidirectional provenance-weighted hops of seeds.
func ComputePPR(g *graph.Graph, seeds map[string]float64, opts PPROptions) map[string]float64 {
	out := map[string]float64{}
	if g == nil || len(g.Nodes) == 0 || len(seeds) == 0 {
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
	isTest := opts.IsTestFile
	if isTest == nil {
		isTest = testpath.IsTest
	}

	participants := make([]string, 0, len(g.Nodes))
	idx := make(map[string]int, len(g.Nodes))
	for _, nd := range g.Nodes {
		if !isParticipantNode(nd) {
			continue
		}
		if opts.ProductionOnly && isTest(nd.FilePath) {
			continue
		}
		if _, dup := idx[nd.ID]; dup {
			continue
		}
		idx[nd.ID] = len(participants)
		participants = append(participants, nd.ID)
	}
	n := len(participants)
	if n == 0 {
		return out
	}

	// Filter and normalize seed mass.
	seedWeights := make(map[int]float64)
	totalSeed := 0.0
	for id, w := range seeds {
		if w <= 0 {
			continue
		}
		if gi, ok := idx[id]; ok {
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
	for _, e := range g.Edges {
		si, ok1 := idx[e.Src]
		di, ok2 := idx[e.Dst]
		if !ok1 || !ok2 || si == di {
			continue
		}
		w := ProvenanceWeight(e)
		if w <= 0 {
			continue
		}
		fullAdj[si] = append(fullAdj[si], adjEdge{to: di, w: w})
		fullAdj[di] = append(fullAdj[di], adjEdge{to: si, w: w * opts.ReverseWeight})
	}

	// BFS out to MaxHops from valid seeds to restrict the ego-graph.
	egoMap := make(map[int]int) // global participant idx -> local ego idx
	var egoIDs []string
	type bfsItem struct {
		node int
		hop  int
	}
	queue := make([]bfsItem, 0, len(seedWeights)*4)
	for gi := range seedWeights {
		egoMap[gi] = len(egoIDs)
		egoIDs = append(egoIDs, participants[gi])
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
			egoMap[ae.to] = len(egoIDs)
			egoIDs = append(egoIDs, participants[ae.to])
			queue = append(queue, bfsItem{node: ae.to, hop: cur.hop + 1})
		}
	}

	m := len(egoIDs)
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

	for i, id := range egoIDs {
		if ppr[i] > 0 {
			out[id] = ppr[i]
		}
	}
	return out
}
