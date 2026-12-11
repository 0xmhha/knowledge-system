package cks

import (
	"context"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

func symbolIDs(syms []model.Symbol) []string {
	out := make([]string, 0, len(syms))
	for _, s := range syms {
		out = append(out, s.SymbolID)
	}
	return out
}

func chunkIDs(hits []vector.SearchHit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Chunk.ChunkID)
	}
	return out
}

// newAnchorTestEngine returns an Engine over a memory store holding the
// symbols "hyd-prod" (production) and "hyd-test" (test layer) in a published
// view, plus code chunks for hydration tests.
func newAnchorTestEngine(t *testing.T) *Engine {
	t.Helper()
	mem := memory.New()
	vg, err := mem.BeginViewGen(0, "anchor-test", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	if err := mem.InsertSymbols([]model.Symbol{
		{SymPK: 101, ViewGen: vg, SymbolID: "hyd-prod", Name: "HydProd", Kind: "callable", Layer: model.LayerProduction},
		{SymPK: 102, ViewGen: vg, SymbolID: "hyd-test", Name: "HydTest", Kind: "callable", Layer: model.LayerTest},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := mem.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}
	until := int64(1)
	if err := mem.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "code:hyd-prod", SourceKind: "code", Verified: true},
		{ChunkID: "code:hyd-unverified", SourceKind: "code"},
		{ChunkID: "code:hyd-quarantined", SourceKind: "code", Verified: true, DriftStatus: string(sanitizer.TrustQuarantinedUntrusted)},
		{ChunkID: "code:hyd-superseded", SourceKind: "code", Verified: true, ValidUntil: &until},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	return &Engine{graphStore: mem.Graph(), vectorStore: mem.Vector()}
}

func TestAnchorSymbols(t *testing.T) {
	sym := func(id string) model.Symbol {
		return model.Symbol{SymbolID: id, Layer: model.LayerProduction}
	}
	ftsSyms := []model.Symbol{sym("a"), sym("b"), sym("c")}
	ftsLex := map[string]float64{"a": 0.85, "b": 0.65, "c": 0.50}

	cases := []struct {
		name   string
		syms   []model.Symbol
		lex    map[string]float64
		boosts map[string]float64
		layer  model.Layer
		limit  int
		want   []string
	}{
		{name: "implemented_by anchor jumps to the top", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"c": 1.55}, limit: 10, want: []string{"c", "a", "b"}},
		{name: "weak anchor interleaves by score", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"c": 0.7}, limit: 10, want: []string{"a", "c", "b"}},
		{name: "weak anchor below lexical score keeps order", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"c": 0.55}, limit: 10, want: []string{"a", "b", "c"}},
		{name: "missing anchor is hydrated", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"hyd-prod": 1.5}, limit: 10, want: []string{"hyd-prod", "a", "b", "c"}},
		{name: "unknown target is skipped", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"doc:adr": 1.5}, limit: 10, want: []string{"a", "b", "c"}},
		{name: "layer filter applies to hydrated anchors", syms: nil, boosts: map[string]float64{"hyd-prod": 1.5, "hyd-test": 1.6}, layer: model.LayerTest, limit: 10, want: []string{"hyd-test"}},
		{name: "equal boosts order by target id", syms: nil, boosts: map[string]float64{"hyd-test": 1.5, "hyd-prod": 1.5}, limit: 10, want: []string{"hyd-prod", "hyd-test"}},
		{name: "limit caps the merged list", syms: ftsSyms, lex: ftsLex, boosts: map[string]float64{"hyd-prod": 1.5}, limit: 2, want: []string{"hyd-prod", "a"}},
	}
	e := newAnchorTestEngine(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e.anchorSymbols(context.Background(), tc.syms, tc.lex, tc.boosts, tc.layer, tc.limit)
			if err != nil {
				t.Fatalf("anchorSymbols: %v", err)
			}
			if ids := symbolIDs(got); !slices.Equal(ids, tc.want) {
				t.Fatalf("order = %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestAnchorVectorHits(t *testing.T) {
	hit := func(id string) vector.SearchHit {
		return vector.SearchHit{Chunk: model.VectorChunk{ChunkID: id, SourceKind: "code"}, Score: 0.016}
	}
	recalled := []vector.SearchHit{hit("doc:adr"), hit("code:x"), hit("code:y")}

	cases := []struct {
		name   string
		req    LocateRequest
		boosts map[string]float64
		limit  int
		want   []string
	}{
		{name: "anchors lead in boost order", boosts: map[string]float64{"y": 1.5, "x": 0.6}, limit: 10, want: []string{"code:y", "code:x", "doc:adr"}},
		{name: "missing anchor chunk is hydrated", boosts: map[string]float64{"hyd-prod": 1.5}, limit: 10, want: []string{"code:hyd-prod", "doc:adr", "code:x", "code:y"}},
		{name: "quarantined and superseded chunks are not hydrated", boosts: map[string]float64{"hyd-quarantined": 1.6, "hyd-superseded": 1.5}, limit: 10, want: []string{"doc:adr", "code:x", "code:y"}},
		{name: "verified-only skips unverified chunks", req: LocateRequest{VerifiedOnly: true}, boosts: map[string]float64{"hyd-unverified": 1.6, "hyd-prod": 1.5}, limit: 10, want: []string{"code:hyd-prod", "doc:adr", "code:x", "code:y"}},
		{name: "source kinds filter hydration", req: LocateRequest{SourceKinds: []string{"doc"}}, boosts: map[string]float64{"hyd-prod": 1.5}, limit: 10, want: []string{"doc:adr", "code:x", "code:y"}},
		{name: "limit caps the list", boosts: map[string]float64{"hyd-prod": 1.5}, limit: 2, want: []string{"code:hyd-prod", "doc:adr"}},
	}
	e := newAnchorTestEngine(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e.anchorVectorHits(context.Background(), tc.req, recalled, tc.boosts, tc.limit)
			if err != nil {
				t.Fatalf("anchorVectorHits: %v", err)
			}
			if ids := chunkIDs(got); !slices.Equal(ids, tc.want) {
				t.Fatalf("order = %v, want %v", ids, tc.want)
			}
			for _, h := range got {
				if h.Chunk.ChunkID == "code:hyd-prod" && h.Score != tc.boosts["hyd-prod"] {
					t.Fatalf("hydrated hit Score = %v, want boost %v", h.Score, tc.boosts["hyd-prod"])
				}
			}
		})
	}
}

// emptyOntologyEngine returns an Engine whose ontology store holds only the
// Core 20 concepts, after the one-time probe has cached "no domain data".
func emptyOntologyEngine(tb testing.TB) *Engine {
	tb.Helper()
	mem := memory.New()
	if err := ontology.SeedCoreConcepts(mem.Ontology()); err != nil {
		tb.Fatalf("SeedCoreConcepts: %v", err)
	}
	e := &Engine{ontologyStore: mem.Ontology()}
	rank, err := e.rankOntologyAnchors(context.Background(), "주문 원장 멱등성 보호")
	if err != nil || !rank.Empty() {
		tb.Fatalf("probe: rank=%+v err=%v", rank, err)
	}
	if got := ontologyGateState(e.ontologyGate.Load()); got != ontologyGateEmpty {
		tb.Fatalf("gate = %d after probe, want ontologyGateEmpty", got)
	}
	return e
}

func TestRankOntologyAnchors_EmptyFastPathAllocatesNothing(t *testing.T) {
	e := emptyOntologyEngine(t)
	ctx := context.Background()
	allocs := testing.AllocsPerRun(1000, func() {
		if e.ontologyExpansionEnabled() {
			t.Fatal("expansion enabled on an empty ontology store")
		}
		if _, err := e.rankOntologyAnchors(ctx, "주문 원장 멱등성 보호"); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("empty-ontology fast path allocates %.1f times per call, want 0", allocs)
	}
}

// BenchmarkRankOntologyAnchors_EmptyFastPath measures the whole per-Locate
// cost of ontology expansion when the store holds no domain data.
func BenchmarkRankOntologyAnchors_EmptyFastPath(b *testing.B) {
	e := emptyOntologyEngine(b)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.rankOntologyAnchors(ctx, "주문 원장 멱등성 보호"); err != nil {
			b.Fatal(err)
		}
	}
}
