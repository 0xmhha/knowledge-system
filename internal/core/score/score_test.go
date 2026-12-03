package score_test

import (
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
)

func mkProdSym(pk int64, name string) model.Symbol {
	return model.Symbol{
		SymPK:         pk,
		ViewGen:       1,
		SymbolID:      fmt.Sprintf("go:pkg/core:%s", name),
		Language:      "go",
		Kind:          "callable",
		Name:          name,
		SimpleName:    name,
		QualifiedName: "pkg/core." + name,
		Layer:         model.LayerProduction,
		Provenance:    model.TierCompilerVerified,
	}
}

func TestPackUnpackRoundTrip(t *testing.T) {
	pks := []int64{1, 42, 1024, (1 << 48) + 7, math.MaxInt64}
	packed := score.PackPKs(pks)
	if len(packed) != len(pks)*8 {
		t.Fatalf("PackPKs len = %d, want %d", len(packed), len(pks)*8)
	}
	unpacked := score.UnpackPKs(packed)
	if !reflect.DeepEqual(unpacked, pks) {
		t.Fatalf("UnpackPKs = %v, want %v", unpacked, pks)
	}

	if got := score.UnpackPKs(score.PackPKs(nil)); len(got) != 0 {
		t.Fatalf("expected empty slice for nil PackPKs, got %v", got)
	}

	vPacked := score.PackPKsVarint(pks)
	vUnpacked := score.UnpackPKsVarint(vPacked)
	if !reflect.DeepEqual(vUnpacked, pks) {
		t.Fatalf("UnpackPKsVarint = %v, want %v", vUnpacked, pks)
	}
	if got := score.UnpackPKsVarint(score.PackPKsVarint(nil)); len(got) != 0 {
		t.Fatalf("expected empty slice for nil PackPKsVarint, got %v", got)
	}

	dists := []uint16{0, 1, 2, 17, 255, score.UnreachableDist, 42, 9}
	dPacked := score.PackLandmarkDists(dists)
	if len(dPacked) != len(dists)*2 {
		t.Fatalf("PackLandmarkDists len = %d, want %d", len(dPacked), len(dists)*2)
	}
	dUnpacked := score.UnpackLandmarkDists(dPacked)
	if !reflect.DeepEqual(dUnpacked, dists) {
		t.Fatalf("UnpackLandmarkDists = %v, want %v", dUnpacked, dists)
	}
	if got := score.UnpackLandmarkDists(score.PackLandmarkDists(nil)); len(got) != 0 {
		t.Fatalf("expected empty slice for nil PackLandmarkDists, got %v", got)
	}
}

func TestProvenanceTierWeight(t *testing.T) {
	cases := []struct {
		name string
		tier model.ProvenanceTier
		dk   string
		want float64
	}{
		{"compiler_verified", model.TierCompilerVerified, "", 1.0},
		{"static_flow_vta", model.TierStaticFlow, "vta", 0.90},
		{"runtime_observed", model.TierRuntimeObserved, "", 0.85},
		{"ast_structural", model.TierASTStructural, "", 0.60},
		{"type_hierarchy", model.TierTypeHierarchy, "", 0.15},
		{"cha_override", model.TierCompilerVerified, "cha", 0.15},
		{"type_hierarchy_override", model.TierStaticFlow, "type_hierarchy", 0.15},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := score.ProvenanceTierWeight(tc.tier, tc.dk)
			if math.Abs(got-tc.want) > 1e-12 {
				t.Errorf("ProvenanceTierWeight(%v, %q) = %.3f, want %.3f", tc.tier, tc.dk, got, tc.want)
			}
		})
	}
}

func TestComputeHITS_DemotesUtilityLoggerHub(t *testing.T) {
	const (
		pkE1     int64 = 1
		pkE2     int64 = 2
		pkE3     int64 = 3
		pkCore   int64 = 10
		pkLogger int64 = 11
		pkLeaf1  int64 = 21
		pkLeaf2  int64 = 22
		pkLeaf3  int64 = 23
		pkLeaf4  int64 = 24
		pkIface  int64 = 30
		pkVTA    int64 = 31
		pkCHA    int64 = 32
		pkTest   int64 = 99
	)

	testSym := mkProdSym(pkTest, "TestCore")
	testSym.Layer = model.LayerTest

	symbols := []model.Symbol{
		mkProdSym(pkE1, "HandleTx"),
		mkProdSym(pkE2, "HandleBlock"),
		mkProdSym(pkE3, "HandleSync"),
		mkProdSym(pkCore, "CoreConsensus"),
		mkProdSym(pkLogger, "UtilLogger"),
		mkProdSym(pkLeaf1, "FormatTime"),
		mkProdSym(pkLeaf2, "WriteBuf"),
		mkProdSym(pkLeaf3, "EncodeJSON"),
		mkProdSym(pkLeaf4, "FlushIO"),
		mkProdSym(pkIface, "Executor"),
		mkProdSym(pkVTA, "EVMExecutor"),
		mkProdSym(pkCHA, "StubExecutor"),
		testSym,
	}

	call := func(src, dst int64) model.Edge {
		return model.Edge{
			ViewGen:    1,
			SrcPK:      src,
			DstPK:      dst,
			KindID:     model.EdgeCalls,
			Provenance: model.TierCompilerVerified,
		}
	}

	edges := []model.Edge{
		call(pkE1, pkCore),
		call(pkE2, pkCore),
		call(pkE3, pkCore),
		call(pkE1, pkLogger),
		call(pkE2, pkLogger),
		call(pkE3, pkLogger),
		call(pkLogger, pkLeaf1),
		call(pkLogger, pkLeaf2),
		call(pkLogger, pkLeaf3),
		call(pkLogger, pkLeaf4),
		call(pkE1, pkIface),
		call(pkE2, pkIface),
		{ViewGen: 1, SrcPK: pkIface, DstPK: pkVTA, KindID: model.EdgeDispatchesTo, Provenance: model.TierStaticFlow, DispatchKind: "vta"},
		{ViewGen: 1, SrcPK: pkIface, DstPK: pkCHA, KindID: model.EdgeDispatchesTo, Provenance: model.TierTypeHierarchy, DispatchKind: "type_hierarchy"},
		{ViewGen: 1, SrcPK: pkTest, DstPK: pkCore, KindID: model.EdgeTests, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}

	res := score.ComputeHITS(symbols, edges, 30)

	if _, ok := res.Authority[pkTest]; ok {
		t.Fatalf("test symbol pk=%d must be excluded in production-only HITS", pkTest)
	}
	if res.Hub[pkLogger] <= res.Hub[pkCore] {
		t.Fatalf("expected UtilLogger Hub (%f) > CoreConsensus Hub (%f)", res.Hub[pkLogger], res.Hub[pkCore])
	}
	if res.Effective[pkCore] <= res.Effective[pkLogger] {
		t.Fatalf("expected CoreConsensus Effective (%f) > UtilLogger Effective (%f)", res.Effective[pkCore], res.Effective[pkLogger])
	}
	if res.Authority[pkVTA] <= res.Authority[pkCHA] {
		t.Fatalf("expected VTA Authority (%f) > CHA Authority (%f)", res.Authority[pkVTA], res.Authority[pkCHA])
	}
}

func TestComputePPR_TwoThreeHopSeedFocus(t *testing.T) {
	// Chain: Caller0(10) -> Seed(1) -> Hop1(2) -> Hop2(3) -> Hop3(4) -> Hop4(5) -> Hop5(6)
	// Plus isolated test node 7 calling Seed(1).
	symbols := []model.Symbol{
		mkProdSym(10, "Caller0"),
		mkProdSym(1, "Seed"),
		mkProdSym(2, "Hop1"),
		mkProdSym(3, "Hop2"),
		mkProdSym(4, "Hop3"),
		mkProdSym(5, "Hop4"),
		mkProdSym(6, "Hop5"),
	}
	testSym := mkProdSym(7, "TestFn1")
	testSym.Layer = model.LayerTest
	symbols = append(symbols, testSym)

	edges := []model.Edge{
		{SrcPK: 10, DstPK: 1, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 1, DstPK: 2, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 2, DstPK: 3, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 3, DstPK: 4, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 4, DstPK: 5, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 5, DstPK: 6, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		{SrcPK: 7, DstPK: 1, KindID: model.EdgeTests, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}

	opts := score.DefaultPPROptions() // Alpha=0.15, MaxHops=3, ProductionOnly=true
	ppr := score.ComputePPR(symbols, edges, map[int64]float64{1: 1.0}, opts)

	if _, ok := ppr[7]; ok {
		t.Fatalf("test symbol 7 must be excluded when ProductionOnly=true")
	}
	if _, ok := ppr[5]; ok {
		t.Fatalf("hop-4 symbol 5 must be outside MaxHops=3 ego-graph, got score %f", ppr[5])
	}
	if ppr[10] <= 0 || ppr[2] <= 0 {
		t.Fatalf("expected bidirectional propagation to Caller0 (%f) and Hop1 (%f)", ppr[10], ppr[2])
	}
	if ppr[1] <= ppr[2] || ppr[2] <= ppr[3] || ppr[3] <= ppr[4] {
		t.Fatalf("expected monotonic decay over hops: Seed=%f Hop1=%f Hop2=%f Hop3=%f", ppr[1], ppr[2], ppr[3], ppr[4])
	}
	sum := 0.0
	for _, v := range ppr {
		sum += v
	}
	if math.Abs(sum-1.0) > 1e-6 {
		t.Fatalf("expected PPR total mass = 1.0, got %.6f", sum)
	}
}

func TestComputeReachIndex_DepthsTruncationIsolationAndLatency(t *testing.T) {
	// Target pk=1 has:
	// - D1 callers/writers/impls: 2, 3, 4 (3 nodes)
	// - D2 reverse dependents: 10..29 (20 nodes calling 2) + 30 (reads_field on 3)
	// - D3 reverse dependents: 40, 41 (calling 10), 42 (dispatches_to 30)
	// - Cross-layer test node 999 calling 1 (must be excluded)
	var symbols []model.Symbol
	var edges []model.Edge

	addSym := func(pk int64, layer model.Layer) {
		s := mkProdSym(pk, fmt.Sprintf("Sym%d", pk))
		s.Layer = layer
		symbols = append(symbols, s)
	}
	addSym(1, model.LayerProduction)
	addSym(2, model.LayerProduction)
	addSym(3, model.LayerProduction)
	addSym(4, model.LayerProduction)
	edges = append(edges,
		model.Edge{ViewGen: 7, SrcPK: 2, DstPK: 1, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified},
		model.Edge{ViewGen: 7, SrcPK: 3, DstPK: 1, KindID: model.EdgeWritesField, Provenance: model.TierCompilerVerified},
		model.Edge{ViewGen: 7, SrcPK: 4, DstPK: 1, KindID: model.EdgeImplements, Provenance: model.TierCompilerVerified},
	)

	for pk := int64(10); pk <= 29; pk++ {
		addSym(pk, model.LayerProduction)
		edges = append(edges, model.Edge{ViewGen: 7, SrcPK: pk, DstPK: 2, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
	}
	addSym(30, model.LayerProduction)
	edges = append(edges, model.Edge{ViewGen: 7, SrcPK: 30, DstPK: 3, KindID: model.EdgeReadsField, Provenance: model.TierCompilerVerified})

	for _, pk := range []int64{40, 41} {
		addSym(pk, model.LayerProduction)
		edges = append(edges, model.Edge{ViewGen: 7, SrcPK: pk, DstPK: 10, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
	}
	addSym(42, model.LayerProduction)
	edges = append(edges, model.Edge{ViewGen: 7, SrcPK: 42, DstPK: 30, KindID: model.EdgeDispatchesTo, Provenance: model.TierStaticFlow, DispatchKind: "vta"})

	addSym(999, model.LayerTest)
	edges = append(edges, model.Edge{ViewGen: 7, SrcPK: 999, DstPK: 1, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified, IsCrossLayer: true})

	entries := score.ComputeReachIndex(7, symbols, edges, score.DefaultReachOptions())
	byPK := make(map[int64]model.ReachEntry, len(entries))
	for _, e := range entries {
		byPK[e.TargetPK] = e
	}

	if _, ok := byPK[999]; ok {
		t.Fatalf("test symbol 999 must not appear in production reach_index")
	}
	target, ok := byPK[1]
	if !ok {
		t.Fatalf("missing reach entry for target pk=1")
	}
	if !reflect.DeepEqual(target.D1PKs, []int64{2, 3, 4}) {
		t.Fatalf("D1PKs = %v, want [2 3 4]", target.D1PKs)
	}
	if len(target.D2PKs) != 21 || target.Truncated {
		t.Fatalf("D2PKs len=%d truncated=%v, want 21, false", len(target.D2PKs), target.Truncated)
	}
	if target.D3Count != 3 {
		t.Fatalf("D3Count = %d, want 3", target.D3Count)
	}

	// Test MaxD2 truncation at 256 (with 300 D2 nodes + 5 D3 nodes).
	truncSyms := []model.Symbol{mkProdSym(1, "Root"), mkProdSym(2, "Mid")}
	truncEdges := []model.Edge{{ViewGen: 1, SrcPK: 2, DstPK: 1, KindID: model.EdgeCalls}}
	for i := int64(100); i < 400; i++ {
		truncSyms = append(truncSyms, mkProdSym(i, fmt.Sprintf("D2_%d", i)))
		truncEdges = append(truncEdges, model.Edge{ViewGen: 1, SrcPK: i, DstPK: 2, KindID: model.EdgeCalls})
	}
	// Attach D3 nodes to node 399 (which is past the 256 truncation slice!) to verify
	// D3Count still counts the full depth-3 frontier.
	for i := int64(500); i < 505; i++ {
		truncSyms = append(truncSyms, mkProdSym(i, fmt.Sprintf("D3_%d", i)))
		truncEdges = append(truncEdges, model.Edge{ViewGen: 1, SrcPK: i, DstPK: 399, KindID: model.EdgeCalls})
	}
	truncEntries := score.ComputeReachIndex(1, truncSyms, truncEdges, score.DefaultReachOptions())
	var rootEntry model.ReachEntry
	for _, e := range truncEntries {
		if e.TargetPK == 1 {
			rootEntry = e
			break
		}
	}
	if !rootEntry.Truncated || len(rootEntry.D2PKs) != 256 {
		t.Fatalf("expected Truncated=true and len(D2PKs)=256, got truncated=%v len=%d", rootEntry.Truncated, len(rootEntry.D2PKs))
	}
	if rootEntry.D3Count != 5 {
		t.Fatalf("expected D3Count=5 even when D2 is truncated, got %d", rootEntry.D3Count)
	}

	// Test lookup latency (< 2ms) over 1,200 symbols.
	const numSyms = 1200
	bigSyms := make([]model.Symbol, 0, numSyms)
	bigEdges := make([]model.Edge, 0, numSyms*3)
	for i := int64(1); i <= numSyms; i++ {
		bigSyms = append(bigSyms, mkProdSym(i, fmt.Sprintf("Node%d", i)))
		if i > 1 {
			bigEdges = append(bigEdges, model.Edge{ViewGen: 1, SrcPK: i, DstPK: i - 1, KindID: model.EdgeCalls})
		}
		if i > 5 {
			bigEdges = append(bigEdges, model.Edge{ViewGen: 1, SrcPK: i, DstPK: i - 5, KindID: model.EdgeCalls})
		}
	}
	bigEntries := score.ComputeReachIndex(1, bigSyms, bigEdges, score.DefaultReachOptions())
	packedMap := make(map[int64]struct {
		d1, d2 []byte
		d3     int
	}, len(bigEntries))
	for _, e := range bigEntries {
		packedMap[e.TargetPK] = struct {
			d1, d2 []byte
			d3     int
		}{
			d1: score.PackPKs(e.D1PKs),
			d2: score.PackPKs(e.D2PKs),
			d3: e.D3Count,
		}
	}

	start := time.Now()
	const lookups = 500
	totalDepCount := 0
	for i := 0; i < lookups; i++ {
		targetPK := int64((i % 200) + 1)
		row := packedMap[targetPK]
		d1 := score.UnpackPKs(row.d1)
		d2 := score.UnpackPKs(row.d2)
		totalDepCount += len(d1) + len(d2) + row.d3
	}
	elapsed := time.Since(start)
	perLookup := elapsed / lookups
	t.Logf("Reach lookup (1,200 symbols): %d lookups in %v (%v/lookup, totalDeps=%d)", lookups, elapsed, perLookup, totalDepCount)
	if perLookup >= 2*time.Millisecond {
		t.Fatalf("expected reach lookup < 2ms, got %v", perLookup)
	}
}

func TestALTSearchPath_OptimalAndFasterThanBFS(t *testing.T) {
	// Build a 200-node layered graph: 20 layers x 10 nodes per layer.
	// Node PK = int64(layer*10 + col + 1), for layer in [0..19], col in [0..9].
	// Directed edges go from (layer, col) -> (layer+1, col), (layer+1, (col+1)%10),
	// and lateral hops within the same layer (col -> col+1) so the graph has rich
	// branching and multiple paths across 200 nodes.
	// Searching from src=(0, 0) [pk=1] to dst=(19, 0) [pk=191] (or (14, 0) -> (19, 8)
	// with landmarks at boundaries) tests both optimality and reduced node expansions.
	const layers = 20
	const width = 10
	pkOf := func(l, c int) int64 {
		return int64(l*width + c + 1)
	}

	symbols := make([]model.Symbol, 0, layers*width)
	edges := make([]model.Edge, 0, layers*width*4)
	adj := make(map[int64][]int64, layers*width)

	for l := 0; l < layers; l++ {
		for c := 0; c < width; c++ {
			u := pkOf(l, c)
			symbols = append(symbols, mkProdSym(u, fmt.Sprintf("L%d_C%d", l, c)))
			if l+1 < layers {
				for _, nc := range []int{c, (c + 1) % width} {
					v := pkOf(l+1, nc)
					edges = append(edges, model.Edge{ViewGen: 1, SrcPK: u, DstPK: v, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
					adj[u] = append(adj[u], v)
				}
			}
			// Bidirectional lateral edges inside each layer create non-trivial exploration
			// space for plain BFS while ALT landmarks guide directly to target.
			if c+1 < width {
				v := pkOf(l, c+1)
				edges = append(edges, model.Edge{ViewGen: 1, SrcPK: u, DstPK: v, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
				edges = append(edges, model.Edge{ViewGen: 1, SrcPK: v, DstPK: u, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
				adj[u] = append(adj[u], v)
				adj[v] = append(adj[v], u)
			}
			// Backward edge every 3 layers from col 9 -> col 9 of prev layer to ensure
			// reverse reachability and rich cycles.
			if l > 0 && c == width-1 {
				v := pkOf(l-1, c)
				edges = append(edges, model.Edge{ViewGen: 1, SrcPK: u, DstPK: v, KindID: model.EdgeCalls, Provenance: model.TierCompilerVerified})
				adj[u] = append(adj[u], v)
			}
		}
	}

	entries := score.ComputeReachIndex(1, symbols, edges, score.DefaultReachOptions())
	reachByPK := make(map[int64]model.ReachEntry, len(entries))
	for _, e := range entries {
		reachByPK[e.TargetPK] = e
	}

	// Test multiple source->target pairs across the 200-node graph.
	pairs := [][2]int64{
		{pkOf(0, 0), pkOf(18, 0)},
		{pkOf(2, 5), pkOf(19, 9)},
		{pkOf(0, 9), pkOf(15, 2)},
	}

	totalBFSExpanded := 0
	totalALTExpanded := 0

	for _, pair := range pairs {
		srcPK, dstPK := pair[0], pair[1]
		bfsPath, bfsExpanded, bfsFound := plainBFS(adj, srcPK, dstPK)
		altPath, altExpanded, altFound := score.ALTSearchPath(adj, reachByPK, srcPK, dstPK, 0)

		if !bfsFound || !altFound {
			t.Fatalf("pair %d->%d: bfsFound=%v altFound=%v", srcPK, dstPK, bfsFound, altFound)
		}
		if len(altPath) != len(bfsPath) {
			t.Fatalf("pair %d->%d: ALT path len %d != BFS optimal len %d (alt=%v, bfs=%v)",
				srcPK, dstPK, len(altPath), len(bfsPath), altPath, bfsPath)
		}
		if altPath[0] != srcPK || altPath[len(altPath)-1] != dstPK {
			t.Fatalf("invalid ALT endpoints: %v", altPath)
		}
		for i := 0; i+1 < len(altPath); i++ {
			if !containsInt64(adj[altPath[i]], altPath[i+1]) {
				t.Fatalf("invalid edge %d -> %d in ALT path", altPath[i], altPath[i+1])
			}
		}
		if altExpanded >= bfsExpanded {
			t.Fatalf("pair %d->%d: expected ALT expanded (%d) < BFS expanded (%d)",
				srcPK, dstPK, altExpanded, bfsExpanded)
		}
		totalBFSExpanded += bfsExpanded
		totalALTExpanded += altExpanded
		t.Logf("200-node layered graph (%d->%d, pathLen=%d): BFS expanded=%d, ALT expanded=%d (%.2fx fewer)",
			srcPK, dstPK, len(altPath), bfsExpanded, altExpanded, float64(bfsExpanded)/float64(altExpanded))
	}

	t.Logf("Aggregate 200-node speedup: BFS total=%d, ALT total=%d (%.2fx speedup)",
		totalBFSExpanded, totalALTExpanded, float64(totalBFSExpanded)/float64(totalALTExpanded))

	// Check unreachable, trivial self-loop, and maxExpanded cap.
	if p, exp, ok := score.ALTSearchPath(adj, reachByPK, pkOf(0, 0), pkOf(0, 0), 10); !ok || len(p) != 1 || exp != 0 {
		t.Fatalf("self-path got (%v, %d, %v), want ([src], 0, true)", p, exp, ok)
	}
	if _, _, ok := score.ALTSearchPath(adj, reachByPK, pkOf(0, 0), 999999, 0); ok {
		t.Fatalf("expected unreachable target to return found=false")
	}
	if _, exp, ok := score.ALTSearchPath(adj, reachByPK, pkOf(0, 0), pkOf(18, 0), 3); ok || exp != 3 {
		t.Fatalf("expected maxExpanded=3 cutoff, got (exp=%d, ok=%v)", exp, ok)
	}
}

func plainBFS(adj map[int64][]int64, srcPK, dstPK int64) ([]int64, int, bool) {
	if srcPK == dstPK {
		return []int64{srcPK}, 0, true
	}
	visited := map[int64]bool{srcPK: true}
	parent := make(map[int64]int64)
	queue := []int64{srcPK}
	expanded := 0
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		expanded++
		if u == dstPK {
			rev := []int64{dstPK}
			cur := dstPK
			for cur != srcPK {
				cur = parent[cur]
				rev = append(rev, cur)
			}
			for l, r := 0, len(rev)-1; l < r; l, r = l+1, r-1 {
				rev[l], rev[r] = rev[r], rev[l]
			}
			return rev, expanded, true
		}
		for _, v := range adj[u] {
			if !visited[v] {
				visited[v] = true
				parent[v] = u
				queue = append(queue, v)
			}
		}
	}
	return nil, expanded, false
}

func containsInt64(s []int64, target int64) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}
