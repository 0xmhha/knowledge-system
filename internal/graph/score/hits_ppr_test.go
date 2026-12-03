package score_test

import (
	"math"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/graph/graph"
	"github.com/0xmhha/knowledge-system/internal/graph/score"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

func mkFuncNode(id, file string) types.Node {
	return types.Node{
		ID:            id,
		Type:          types.NodeFunction,
		Name:          id,
		QualifiedName: "pkg." + id,
		FilePath:      file,
		StartLine:     1,
		EndLine:       10,
		EndByte:       100,
		Language:      "go",
		Confidence:    types.ConfExtracted,
	}
}

func TestProvenanceWeightTiers(t *testing.T) {
	cases := []struct {
		name string
		edge types.Edge
		want float64
	}{
		{"calls", types.Edge{Type: types.EdgeCalls}, 1.0},
		{"invokes", types.Edge{Type: types.EdgeInvokes}, 1.0},
		{"writes_field", types.Edge{Type: types.EdgeWritesField}, 1.0},
		{"reads_field", types.Edge{Type: types.EdgeReadsField}, 1.0},
		{"dispatches_to vta", types.Edge{Type: types.EdgeDispatchesTo, DispatchKind: "vta"}, 0.9},
		{"dispatches_to interface_method", types.Edge{Type: types.EdgeDispatchesTo, DispatchKind: "interface_method"}, 0.9},
		{"dispatches_to func_value", types.Edge{Type: types.EdgeDispatchesTo, DispatchKind: "func_value"}, 0.75},
		{"dispatches_to closure", types.Edge{Type: types.EdgeDispatchesTo, DispatchKind: "closure"}, 0.75},
		{"dispatches_to type_hierarchy", types.Edge{Type: types.EdgeDispatchesTo, DispatchKind: "type_hierarchy"}, 0.15},
		{"statement site_calls", types.Edge{Type: types.EdgeSiteCalls}, 0.0},
		{"meta changed_in", types.Edge{Type: types.EdgeChangedIn}, 0.0},
		{"meta has_hunk", types.Edge{Type: types.EdgeHasHunk}, 0.0},
		{"goroutine code", types.Edge{Type: types.EdgeCalls, DispatchKind: types.DispatchGoroutine}, 0.0},
		{"dispatch marker", types.Edge{Src: "a", Dst: "a", Type: types.EdgeInvokes, DispatchKind: "func_value"}, 0.0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := score.ProvenanceWeight(tc.edge); math.Abs(got-tc.want) > 1e-12 {
				t.Errorf("ProvenanceWeight(%+v) = %.3f, want %.3f", tc.edge, got, tc.want)
			}
		})
	}
}

func TestComputeHITS_BreaksTiesAndDemotesHubs(t *testing.T) {
	// Construct a graph with:
	// - Entrypoints E1, E2, E3 calling CoreDomain and UtilWrapper
	// - UtilWrapper (high hub) fanning out to Leaf1, Leaf2, Leaf3, Leaf4
	// - CoreDomain is purely an authority (no fan-out to leaves), whereas UtilWrapper
	//   both receives calls from entrypoints and fans out heavily as a hub.
	// Also test VTA vs type_hierarchy provenance weighting:
	//   Iface -> VTAImpl (vta, weight 0.9) vs Iface -> THImpl (type_hierarchy, weight 0.15).
	nodes := []types.Node{
		mkFuncNode("E1______________", "pkg/entry.go"),
		mkFuncNode("E2______________", "pkg/entry.go"),
		mkFuncNode("E3______________", "pkg/entry.go"),
		mkFuncNode("CoreDomain______", "pkg/core.go"),
		mkFuncNode("UtilWrapper_____", "pkg/log.go"),
		mkFuncNode("Leaf1___________", "pkg/leaf.go"),
		mkFuncNode("Leaf2___________", "pkg/leaf.go"),
		mkFuncNode("Leaf3___________", "pkg/leaf.go"),
		mkFuncNode("Leaf4___________", "pkg/leaf.go"),
		mkFuncNode("Iface___________", "pkg/iface.go"),
		mkFuncNode("VTAImpl_________", "pkg/impl.go"),
		mkFuncNode("THImpl__________", "pkg/impl.go"),
		// Non-participants must be excluded.
		{ID: "CommitMeta______", Type: types.NodeCommit, Name: "c", QualifiedName: "commit:1", FilePath: "pkg/core.go", StartLine: 1, EndLine: 1, EndByte: 1, Language: "go", Confidence: types.ConfExtracted},
		{ID: "StmtSite________", Type: types.NodeCallSite, Name: "s", QualifiedName: "pkg.CoreDomain#site", FilePath: "pkg/core.go", StartLine: 2, EndLine: 2, EndByte: 2, Language: "go", Confidence: types.ConfExtracted},
	}

	var edges []types.Edge
	call := func(s, d string) {
		edges = append(edges, types.Edge{Src: s, Dst: d, Type: types.EdgeCalls, Count: 1, Confidence: types.ConfExtracted})
	}
	for _, e := range []string{"E1______________", "E2______________", "E3______________"} {
		call(e, "CoreDomain______")
		call(e, "UtilWrapper_____")
	}
	call("E1______________", "Iface___________")
	call("E2______________", "Iface___________")
	for _, l := range []string{"Leaf1___________", "Leaf2___________", "Leaf3___________", "Leaf4___________"} {
		call("UtilWrapper_____", l)
	}
	edges = append(edges,
		types.Edge{Src: "Iface___________", Dst: "VTAImpl_________", Type: types.EdgeDispatchesTo, DispatchKind: "vta", Count: 1, Confidence: types.ConfInferred},
		types.Edge{Src: "Iface___________", Dst: "THImpl__________", Type: types.EdgeDispatchesTo, DispatchKind: "type_hierarchy", Count: 1, Confidence: types.ConfInferred},
		types.Edge{Src: "CoreDomain______", Dst: "CommitMeta______", Type: types.EdgeChangedIn, Count: 1, Confidence: types.ConfExtracted},
		types.Edge{Src: "CoreDomain______", Dst: "StmtSite________", Type: types.EdgeContains, Count: 1, Confidence: types.ConfExtracted},
	)

	g := &graph.Graph{Nodes: nodes, Edges: edges}
	score.Compute(g)
	hits := score.ComputeHITS(g, 30)

	// Non-participants must not appear in HITS output.
	if _, ok := hits.Authority["CommitMeta______"]; ok {
		t.Error("Commit node unexpectedly included in HITS")
	}
	if _, ok := hits.Authority["StmtSite________"]; ok {
		t.Error("Statement node unexpectedly included in HITS")
	}

	// CoreDomain and UtilWrapper have identical in-degree (3 from E1, E2, E3),
	// yet UtilWrapper is a high-hub fan-out node so its EffectiveScore must be
	// strictly demoted below CoreDomain.
	if hits.Hub["UtilWrapper_____"] <= hits.Hub["CoreDomain______"] {
		t.Errorf("expected UtilWrapper Hub (%f) > CoreDomain Hub (%f)", hits.Hub["UtilWrapper_____"], hits.Hub["CoreDomain______"])
	}
	if hits.EffectiveScore["CoreDomain______"] <= hits.EffectiveScore["UtilWrapper_____"] {
		t.Errorf("expected CoreDomain EffectiveScore (%f) > UtilWrapper EffectiveScore (%f)",
			hits.EffectiveScore["CoreDomain______"], hits.EffectiveScore["UtilWrapper_____"])
	}

	// Provenance weighting: VTA target must strictly outrank type_hierarchy target.
	if hits.Authority["VTAImpl_________"] <= hits.Authority["THImpl__________"] {
		t.Errorf("expected VTAImpl Authority (%f) > THImpl Authority (%f)",
			hits.Authority["VTAImpl_________"], hits.Authority["THImpl__________"])
	}

	// Compare against flat PageRank where CoreDomain and UtilWrapper have identical PageRank.
	var prCore, prUtil float64
	for _, n := range g.Nodes {
		if n.ID == "CoreDomain______" {
			prCore = n.PageRank
		} else if n.ID == "UtilWrapper_____" {
			prUtil = n.PageRank
		}
	}
	if math.Abs(prCore-prUtil) > 1e-6 {
		t.Logf("note: prCore=%f prUtil=%f", prCore, prUtil)
	}
	if math.Abs(hits.EffectiveScore["CoreDomain______"]-hits.EffectiveScore["UtilWrapper_____"]) < 1e-3 {
		t.Errorf("HITS EffectiveScore failed to separate CoreDomain (%f) from UtilWrapper (%f)",
			hits.EffectiveScore["CoreDomain______"], hits.EffectiveScore["UtilWrapper_____"])
	}
}

func TestComputePPR_HopFocusAndProductionOnly(t *testing.T) {
	// Chain: Caller0 -> Seed -> Hop1 -> Hop2 -> Hop3 -> Hop4 -> Hop5
	// Plus a test caller: TestFn -> Seed
	// Plus a meta node: CommitMeta <- Seed
	nodes := []types.Node{
		mkFuncNode("Caller0_________", "pkg/app.go"),
		mkFuncNode("Seed____________", "pkg/app.go"),
		mkFuncNode("Hop1____________", "pkg/app.go"),
		mkFuncNode("Hop2____________", "pkg/app.go"),
		mkFuncNode("Hop3____________", "pkg/app.go"),
		mkFuncNode("Hop4____________", "pkg/app.go"),
		mkFuncNode("Hop5____________", "pkg/app.go"),
		mkFuncNode("TestFn__________", "pkg/app_test.go"),
		{ID: "CommitMeta______", Type: types.NodeCommit, Name: "c", QualifiedName: "commit:1", FilePath: "pkg/app.go", StartLine: 1, EndLine: 1, EndByte: 1, Language: "go", Confidence: types.ConfExtracted},
	}
	call := func(s, d string) types.Edge {
		return types.Edge{Src: s, Dst: d, Type: types.EdgeCalls, Count: 1, Confidence: types.ConfExtracted}
	}
	edges := []types.Edge{
		call("Caller0_________", "Seed____________"),
		call("Seed____________", "Hop1____________"),
		call("Hop1____________", "Hop2____________"),
		call("Hop2____________", "Hop3____________"),
		call("Hop3____________", "Hop4____________"),
		call("Hop4____________", "Hop5____________"),
		call("TestFn__________", "Seed____________"),
		{Src: "Seed____________", Dst: "CommitMeta______", Type: types.EdgeChangedIn, Count: 1, Confidence: types.ConfExtracted},
	}
	g := &graph.Graph{Nodes: nodes, Edges: edges}

	opts := score.DefaultPPROptions() // Alpha=0.15, MaxHops=3, ProductionOnly=true
	ppr := score.ComputePPR(g, map[string]float64{"Seed____________": 1.0}, opts)

	// Nodes beyond MaxHops=3 must have 0 rank.
	if ppr["Hop4____________"] != 0 || ppr["Hop5____________"] != 0 {
		t.Errorf("expected Hop4/Hop5 out of MaxHops=3 radius, got Hop4=%f Hop5=%f", ppr["Hop4____________"], ppr["Hop5____________"])
	}
	// Test and meta nodes must be excluded when ProductionOnly=true.
	if ppr["TestFn__________"] != 0 {
		t.Errorf("expected TestFn excluded when ProductionOnly=true, got %f", ppr["TestFn__________"])
	}
	if ppr["CommitMeta______"] != 0 {
		t.Errorf("expected CommitMeta excluded, got %f", ppr["CommitMeta______"])
	}
	// Bidirectional propagation reaches both Caller0 (caller) and Hop1 (callee).
	if ppr["Caller0_________"] <= 0 || ppr["Hop1____________"] <= 0 {
		t.Errorf("expected both caller (%f) and callee (%f) > 0", ppr["Caller0_________"], ppr["Hop1____________"])
	}
	// Monotonic decay by hop distance from Seed -> Hop1 -> Hop2 -> Hop3.
	if !(ppr["Seed____________"] > ppr["Hop1____________"] &&
		ppr["Hop1____________"] > ppr["Hop2____________"] &&
		ppr["Hop2____________"] > ppr["Hop3____________"]) {
		t.Errorf("expected monotonic decay Seed > Hop1 > Hop2 > Hop3, got %v", ppr)
	}
	// Total mass sums to 1.0.
	sum := 0.0
	for _, v := range ppr {
		sum += v
	}
	if math.Abs(sum-1.0) > 1e-6 {
		t.Errorf("PPR total mass = %.6f, want 1.0", sum)
	}

	// When ProductionOnly=false, TestFn must be included (while CommitMeta remains excluded).
	optsWithTests := opts
	optsWithTests.ProductionOnly = false
	pprWithTests := score.ComputePPR(g, map[string]float64{"Seed____________": 1.0}, optsWithTests)
	if pprWithTests["TestFn__________"] <= 0 {
		t.Errorf("expected TestFn > 0 when ProductionOnly=false, got %f", pprWithTests["TestFn__________"])
	}
	if pprWithTests["CommitMeta______"] != 0 {
		t.Errorf("expected CommitMeta still excluded when ProductionOnly=false, got %f", pprWithTests["CommitMeta______"])
	}
}
