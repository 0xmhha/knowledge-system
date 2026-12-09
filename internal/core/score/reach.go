package score

import (
	"container/heap"
	"encoding/binary"
	"sort"

	"github.com/0xmhha/knowledge-system/internal/core/model"
)

const (
	// UnreachableDist marks an unreachable landmark distance in uint16 landmark tables.
	UnreachableDist uint16 = 0xFFFF

	// DefaultMaxD2 caps stored depth-2 reverse dependents per symbol.
	DefaultMaxD2 = 256

	// DefaultNumLandmarks is the default number of farthest-first ALT landmarks.
	DefaultNumLandmarks = 16
)

// ReachOptions configures precomputed reverse reachability and ALT landmarks.
type ReachOptions struct {
	MaxD2             int  // cap on stored D2PKs per symbol (default 256)
	NumLandmarks      int  // number of ALT landmarks to select (default 16)
	IncludeCrossLayer bool // include cross-layer/test edges when true (default false: production-only)
}

// DefaultReachOptions returns the production-only defaults matching reach_index.
func DefaultReachOptions() ReachOptions {
	return ReachOptions{
		MaxD2:             DefaultMaxD2,
		NumLandmarks:      DefaultNumLandmarks,
		IncludeCrossLayer: false,
	}
}

// PackPKs encodes a slice of int64 SymPKs as compact little-endian uint64 bytes,
// matching the reach_index.d1_pks / d2_pks BLOB schema.
func PackPKs(pks []int64) []byte {
	if len(pks) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(pks)*8)
	for i, pk := range pks {
		binary.LittleEndian.PutUint64(buf[i*8:], uint64(pk))
	}
	return buf
}

// UnpackPKs decodes little-endian uint64 bytes back into a slice of int64 SymPKs.
func UnpackPKs(b []byte) []int64 {
	n := len(b) / 8
	if n == 0 {
		return nil
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = int64(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return out
}

// PackPKsVarint encodes sorted or arbitrary uint64/int64 PKs using unsigned
// varints (with a length prefix) for compact in-memory or wire transport.
func PackPKsVarint(pks []int64) []byte {
	if len(pks) == 0 {
		return []byte{}
	}
	buf := make([]byte, 0, len(pks)*4+binary.MaxVarintLen64)
	buf = binary.AppendUvarint(buf, uint64(len(pks)))
	for _, pk := range pks {
		buf = binary.AppendUvarint(buf, uint64(pk))
	}
	return buf
}

// UnpackPKsVarint decodes a varint-encoded PK slice produced by PackPKsVarint.
func UnpackPKsVarint(b []byte) []int64 {
	if len(b) == 0 {
		return nil
	}
	count, n := binary.Uvarint(b)
	if n <= 0 || count == 0 {
		return nil
	}
	pos := n
	out := make([]int64, 0, count)
	for uint64(len(out)) < count && pos < len(b) {
		v, m := binary.Uvarint(b[pos:])
		if m <= 0 {
			break
		}
		out = append(out, int64(v))
		pos += m
	}
	return out
}

// PackLandmarkDists encodes uint16 landmark distances as little-endian bytes,
// matching the reach_index.landmark_fwd / landmark_rev BLOB schema.
func PackLandmarkDists(dists []uint16) []byte {
	if len(dists) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(dists)*2)
	for i, d := range dists {
		binary.LittleEndian.PutUint16(buf[i*2:], d)
	}
	return buf
}

// UnpackLandmarkDists decodes little-endian uint16 landmark distances.
func UnpackLandmarkDists(b []byte) []uint16 {
	n := len(b) / 2
	if n == 0 {
		return nil
	}
	out := make([]uint16, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return out
}

// ComputeReachIndex precomputes Depth-1..3 reverse dependents and up to
// opts.NumLandmarks farthest-first ALT landmark distances for every participant
// symbol in the production graph.
func ComputeReachIndex(viewGen int64, symbols []model.Symbol, edges []model.Edge, opts ReachOptions) []model.ReachEntry {
	if len(symbols) == 0 {
		return nil
	}
	if opts.MaxD2 <= 0 {
		opts.MaxD2 = DefaultMaxD2
	}
	if opts.NumLandmarks <= 0 {
		opts.NumLandmarks = DefaultNumLandmarks
	}

	productionOnly := !opts.IncludeCrossLayer
	pks, pkToIdx := indexReachParticipantSymbols(symbols, productionOnly)
	n := len(pks)
	if n == 0 {
		return nil
	}

	// Sort participant PKs deterministically so output order, landmark tie-breaking,
	// and packed D1/D2 slices are reproducible across runs.
	sortedPKs := make([]int64, len(pks))
	copy(sortedPKs, pks)
	sort.Slice(sortedPKs, func(i, j int) bool { return sortedPKs[i] < sortedPKs[j] })
	for i, pk := range sortedPKs {
		pkToIdx[pk] = i
	}
	pks = sortedPKs

	isFileOrModule := make([]bool, n)
	for _, sym := range symbols {
		if sym.Kind == "file" || sym.Kind == "module" {
			if idx, ok := pkToIdx[sym.SymPK]; ok {
				isFileOrModule[idx] = true
			}
		}
	}

	fwdAdj := make([][]int, n)
	revAdj := make([][]int, n)
	undirAdj := make([][]int, n)

	for _, e := range edges {
		if e.SrcPK == 0 || e.DstPK == 0 || e.SrcPK == e.DstPK {
			continue
		}
		if productionOnly && (e.IsCrossLayer || e.KindID == model.EdgeTests) {
			continue
		}
		if !isReachDependentEdge(e.KindID) {
			continue
		}
		si, ok1 := pkToIdx[e.SrcPK]
		di, ok2 := pkToIdx[e.DstPK]
		if !ok1 || !ok2 {
			continue
		}
		// Skip structural file/module containment (e.g. file -> fn) so files/packages
		// do not pollute symbol blast-radius, while preserving type/message/service
		// containment (e.g. Proto Message -> Field, Class -> Method).
		if e.KindID == model.EdgeContains && isFileOrModule[si] {
			continue
		}
		fwdAdj[si] = append(fwdAdj[si], di)
		revAdj[di] = append(revAdj[di], si)
		undirAdj[si] = append(undirAdj[si], di)
		undirAdj[di] = append(undirAdj[di], si)
	}

	for i := 0; i < n; i++ {
		fwdAdj[i] = dedupSortedInts(fwdAdj[i])
		revAdj[i] = dedupSortedInts(revAdj[i])
		undirAdj[i] = dedupSortedInts(undirAdj[i])
	}

	// Select farthest-first ALT landmarks and compute forward/reverse distances.
	landmarks := selectFarthestLandmarks(n, undirAdj, opts.NumLandmarks)
	numLM := len(landmarks)
	lmFwd := make([][]uint16, numLM)
	lmRev := make([][]uint16, numLM)
	for li, lmNode := range landmarks {
		lmFwd[li] = bfsDistances(n, fwdAdj, lmNode)
		lmRev[li] = bfsDistances(n, revAdj, lmNode)
	}

	entries := make([]model.ReachEntry, n)
	// Reusable generation-stamped visited array for O(n) total allocation-free 3-hop BFS.
	seenStamp := make([]int, n)
	stamp := 0

	for targetIdx := 0; targetIdx < n; targetIdx++ {
		stamp++
		seenStamp[targetIdx] = stamp

		// Depth 1: direct production reverse dependents.
		d1Nodes := revAdj[targetIdx]
		d1PKs := make([]int64, len(d1Nodes))
		for i, u := range d1Nodes {
			seenStamp[u] = stamp
			d1PKs[i] = pks[u]
		}

		// Depth 2: reverse dependents at exact distance 2.
		var d2Nodes []int
		for _, u := range d1Nodes {
			for _, w := range revAdj[u] {
				if seenStamp[w] == stamp {
					continue
				}
				seenStamp[w] = stamp
				d2Nodes = append(d2Nodes, w)
			}
		}
		sort.Ints(d2Nodes)

		// Depth 3: exact count of distance-3 nodes across all D2 frontier nodes.
		d3Count := 0
		for _, w := range d2Nodes {
			for _, x := range revAdj[w] {
				if seenStamp[x] == stamp {
					continue
				}
				seenStamp[x] = stamp
				d3Count++
			}
		}

		truncated := false
		if len(d2Nodes) > opts.MaxD2 {
			d2Nodes = d2Nodes[:opts.MaxD2]
			truncated = true
		}
		d2PKs := make([]int64, len(d2Nodes))
		for i, w := range d2Nodes {
			d2PKs[i] = pks[w]
		}

		var fwdDists, revDists []uint16
		if numLM > 0 {
			fwdDists = make([]uint16, numLM)
			revDists = make([]uint16, numLM)
			for li := 0; li < numLM; li++ {
				fwdDists[li] = lmFwd[li][targetIdx]
				revDists[li] = lmRev[li][targetIdx]
			}
		}

		entries[targetIdx] = model.ReachEntry{
			ViewGen:     viewGen,
			TargetPK:    pks[targetIdx],
			D1PKs:       d1PKs,
			D2PKs:       d2PKs,
			D3Count:     d3Count,
			Truncated:   truncated,
			LandmarkFwd: fwdDists,
			LandmarkRev: revDists,
		}
	}

	return entries
}

// ALTSearchPath finds a shortest directed path from srcPK to dstPK in adj using
// ALT A* with the admissible triangle-inequality landmark lower bound:
//
//	h(u, t) = max_L( max(d(L,t) - d(L,u), d(u,L) - d(t,L), 0) )
//
// Returns the shortest path (including srcPK and dstPK), the number of expanded
// nodes, and whether a path was found within maxExpanded (<= 0 means unbounded).
func ALTSearchPath(adj map[int64][]int64, reachByPK map[int64]model.ReachEntry, srcPK, dstPK int64, maxExpanded int) (path []int64, expanded int, found bool) {
	if srcPK == 0 || dstPK == 0 {
		return nil, 0, false
	}
	if srcPK == dstPK {
		return []int64{srcPK}, 0, true
	}

	tEntry, hasTarget := reachByPK[dstPK]
	h0 := 0
	if hasTarget {
		if sEntry, ok := reachByPK[srcPK]; ok {
			h0 = altLowerBound(sEntry, tEntry)
		}
	}

	bestG := map[int64]int{srcPK: 0}
	parent := make(map[int64]int64)
	pq := &altMinHeap{{pk: srcPK, g: 0, h: h0, f: h0}}
	heap.Init(pq)

	for pq.Len() > 0 {
		cur := heap.Pop(pq).(altNode)
		if cur.g > bestG[cur.pk] {
			continue
		}
		expanded++
		if cur.pk == dstPK {
			return reconstructPath(parent, srcPK, dstPK), expanded, true
		}
		if maxExpanded > 0 && expanded >= maxExpanded {
			return nil, expanded, false
		}

		ng := cur.g + 1
		for _, nxt := range adj[cur.pk] {
			if prev, ok := bestG[nxt]; ok && ng >= prev {
				continue
			}
			bestG[nxt] = ng
			parent[nxt] = cur.pk
			nh := 0
			if hasTarget {
				if nEntry, ok := reachByPK[nxt]; ok {
					nh = altLowerBound(nEntry, tEntry)
				}
			}
			heap.Push(pq, altNode{pk: nxt, g: ng, h: nh, f: ng + nh})
		}
	}

	return nil, expanded, false
}

func altLowerBound(u, t model.ReachEntry) int {
	best := 0
	nFwd := len(u.LandmarkFwd)
	if len(t.LandmarkFwd) < nFwd {
		nFwd = len(t.LandmarkFwd)
	}
	for i := 0; i < nFwd; i++ {
		dLu := u.LandmarkFwd[i]
		dLt := t.LandmarkFwd[i]
		if dLu != UnreachableDist && dLt != UnreachableDist && dLt > dLu {
			if diff := int(dLt - dLu); diff > best {
				best = diff
			}
		}
	}

	nRev := len(u.LandmarkRev)
	if len(t.LandmarkRev) < nRev {
		nRev = len(t.LandmarkRev)
	}
	for i := 0; i < nRev; i++ {
		duL := u.LandmarkRev[i]
		dtL := t.LandmarkRev[i]
		if duL != UnreachableDist && dtL != UnreachableDist && duL > dtL {
			if diff := int(duL - dtL); diff > best {
				best = diff
			}
		}
	}
	return best
}

func reconstructPath(parent map[int64]int64, srcPK, dstPK int64) []int64 {
	rev := []int64{dstPK}
	cur := dstPK
	for cur != srcPK {
		p, ok := parent[cur]
		if !ok {
			return nil
		}
		rev = append(rev, p)
		cur = p
	}
	for l, r := 0, len(rev)-1; l < r; l, r = l+1, r-1 {
		rev[l], rev[r] = rev[r], rev[l]
	}
	return rev
}

type altNode struct {
	pk int64
	g  int
	h  int
	f  int
}

type altMinHeap []altNode

func (h altMinHeap) Len() int { return len(h) }

func (h altMinHeap) Less(i, j int) bool {
	if h[i].f != h[j].f {
		return h[i].f < h[j].f
	}
	if h[i].h != h[j].h {
		return h[i].h < h[j].h
	}
	return h[i].pk < h[j].pk
}

func (h altMinHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *altMinHeap) Push(x any) {
	*h = append(*h, x.(altNode))
}

func (h *altMinHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func isReachDependentEdge(kind model.EdgeKindID) bool {
	switch kind {
	case model.EdgeCalls,
		model.EdgeInvokes,
		model.EdgeDispatchesTo,
		model.EdgeReadsField,
		model.EdgeWritesField,
		model.EdgeImplements,
		model.EdgeExtends,
		model.EdgeOverrides,
		model.EdgeUsesType,
		model.EdgeInstantiates,
		model.EdgeReferences,
		model.EdgeSpawns,
		model.EdgeSendsTo,
		model.EdgeRecvsFrom,
		model.EdgeTriggers,
		model.EdgeFlowsTo,
		model.EdgeRegisters,
		model.EdgeLinksTo,
		model.EdgeBindsTo,
		model.EdgeServes,
		model.EdgeRequests,
		model.EdgeContains,
		model.EdgeExports,
		model.EdgeRPCCalls,
		model.EdgeHTTPCalls,
		model.EdgeGRPCCalls:
		return true
	default:
		return false
	}
}

func dedupSortedInts(in []int) []int {
	if len(in) <= 1 {
		return in
	}
	sort.Ints(in)
	out := in[:1]
	for _, v := range in[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}

func selectFarthestLandmarks(n int, undirAdj [][]int, k int) []int {
	if n == 0 || k <= 0 {
		return nil
	}
	if k > n {
		k = n
	}

	// Start from the node with highest undirected degree (tie-break lowest idx)
	// so the initial landmark sits inside the main connected component.
	first := 0
	bestDeg := -1
	for i := 0; i < n; i++ {
		if d := len(undirAdj[i]); d > bestDeg {
			bestDeg = d
			first = i
		}
	}

	landmarks := make([]int, 0, k)
	isLandmark := make([]bool, n)
	minDist := make([]uint16, n)
	for i := range minDist {
		minDist[i] = UnreachableDist
	}

	addLandmark := func(node int) {
		landmarks = append(landmarks, node)
		isLandmark[node] = true
		dists := bfsDistances(n, undirAdj, node)
		for i := 0; i < n; i++ {
			if dists[i] < minDist[i] {
				minDist[i] = dists[i]
			}
		}
	}

	addLandmark(first)
	for len(landmarks) < k {
		bestNode := -1
		var bestFinite uint16
		firstUnreach := -1
		for i := 0; i < n; i++ {
			if isLandmark[i] {
				continue
			}
			d := minDist[i]
			if d == UnreachableDist {
				if firstUnreach < 0 {
					firstUnreach = i
				}
				continue
			}
			if bestNode < 0 || d > bestFinite {
				bestFinite = d
				bestNode = i
			}
		}
		if bestNode < 0 {
			bestNode = firstUnreach
		}
		if bestNode < 0 {
			break
		}
		addLandmark(bestNode)
	}

	return landmarks
}

func bfsDistances(n int, adj [][]int, start int) []uint16 {
	dists := make([]uint16, n)
	for i := range dists {
		dists[i] = UnreachableDist
	}
	dists[start] = 0
	queue := make([]int, 1, 64)
	queue[0] = start
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		nextDist := dists[u] + 1
		if nextDist == UnreachableDist {
			continue
		}
		for _, v := range adj[u] {
			if dists[v] == UnreachableDist {
				dists[v] = nextDist
				queue = append(queue, v)
			}
		}
	}
	return dists
}

func isProdScope(l model.Layer) bool {
	return l == model.LayerProduction || l == model.LayerGenerated
}

func indexReachParticipantSymbols(symbols []model.Symbol, productionOnly bool) ([]int64, map[int64]int) {
	pks := make([]int64, 0, len(symbols))
	pkToIdx := make(map[int64]int, len(symbols))
	for _, sym := range symbols {
		if sym.SymPK == 0 {
			continue
		}
		if !isReachParticipantSymbol(sym, productionOnly) {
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

func isReachParticipantSymbol(sym model.Symbol, productionOnly bool) bool {
	if productionOnly {
		if sym.Layer != "" && !isProdScope(sym.Layer) {
			return false
		}
	}
	switch sym.Kind {
	case "external", "policy", "rationale":
		return false
	}
	return true
}
