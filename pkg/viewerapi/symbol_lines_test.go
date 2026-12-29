package viewerapi

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// lineCase is one chunk and the lines that the viewer has to report for it.
type lineCase struct {
	name      string
	chunk     model.VectorChunk
	wantStart int
	wantEnd   int
}

// seedLineCases returns a store with one chunk for every way in which a chunk
// can relate to the symbols of the graph.
func seedLineCases(t *testing.T, embedder spi.Embedder) (*memory.Store, []lineCase) {
	t.Helper()
	const file = "pkg/engine/order.go"
	cases := []lineCase{
		{name: "symbol with lines", wantStart: 377, wantEnd: 395,
			chunk: model.VectorChunk{ChunkID: vector.CodeChunkIDPrefix + "go:m:Known", SourceKind: "code", Language: "go", SourcePath: file}},
		{name: "symbol without lines",
			chunk: model.VectorChunk{ChunkID: vector.CodeChunkIDPrefix + "go:m:External", SourceKind: "code", Language: "go", SourcePath: file}},
		{name: "symbol missing from the graph",
			chunk: model.VectorChunk{ChunkID: vector.CodeChunkIDPrefix + "go:m:Deleted", SourceKind: "code", Language: "go", SourcePath: file}},
		{name: "symbol that moved to another file",
			chunk: model.VectorChunk{ChunkID: vector.CodeChunkIDPrefix + "go:m:Known#moved", SourceKind: "code", Language: "go", SourcePath: "pkg/engine/old.go"}},
		{name: "commit",
			chunk: model.VectorChunk{ChunkID: "commit:0123456789ab", SourceKind: "commit", SourcePath: file}},
		{name: "document",
			chunk: model.VectorChunk{ChunkID: "doc:README.md", SourceKind: "doc", Language: "markdown", SourcePath: "README.md"}},
	}

	st := memory.New()
	t.Cleanup(func() { _ = st.Close() })
	viewGen, err := st.BeginViewGen(0, "c1", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	if err := st.InsertFileBlobs([]model.FileBlob{{FileID: 1, ViewGen: viewGen, FilePath: file, Language: "go", Layer: model.LayerProduction, SHA256: "abc"}}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	symbol := func(pk int64, id string, start, end int) model.Symbol {
		return model.Symbol{
			SymPK: pk, ViewGen: viewGen, SymbolID: id, Language: "go", Kind: "callable", Name: id, SimpleName: id, QualifiedName: id,
			FileID: 1, FilePath: file, StartLine: start, EndLine: end, Layer: model.LayerProduction,
		}
	}
	if err := st.InsertSymbols([]model.Symbol{
		symbol(1, "go:m:Known", 377, 395),
		symbol(2, "go:m:External", 0, 0),
		symbol(3, "go:m:Known#moved", 10, 20),
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.PublishViewGen(viewGen); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	chunks := make([]model.VectorChunk, 0, len(cases))
	for _, tc := range cases {
		ch := tc.chunk
		ch.Title = tc.name
		ch.BodyText = "findable " + tc.name
		ch.DriftStatus = "fresh"
		ch.EmbedModel, ch.Dims = embedder.ModelName(), embedder.Dims()
		if ch.VecF32, err = embedder.Embed(context.Background(), ch.BodyText); err != nil {
			t.Fatalf("Embed: %v", err)
		}
		ch.VecInt8, ch.VecScale = vector.QuantizeINT8(ch.VecF32)
		chunks = append(chunks, ch)
	}
	if err := st.InsertVectorChunks(chunks); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	return st, cases
}

func TestVectorEndpoints_ReportSymbolLines(t *testing.T) {
	embedder := vector.NewLocalHashEmbedder(64)
	st, cases := seedLineCases(t, embedder)

	for _, tc := range []struct {
		name  string
		graph spi.GraphReader
	}{
		{name: "with graph", graph: st.Graph()},
		{name: "without graph"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, Config{Graph: tc.graph, Vector: st.Vector(), QueryEmbedder: embedder})

			for _, target := range []string{"/api/v2/vector/search?q=findable", "/query?q=findable"} {
				var search struct {
					Hits []struct {
						ChunkID  string         `json:"chunk_id"`
						Citation map[string]any `json:"citation"`
					} `json:"hits"`
				}
				getJSON(t, srv, target, &search)
				got := make(map[string]map[string]any, len(search.Hits))
				for _, h := range search.Hits {
					got[h.ChunkID] = h.Citation
				}
				for _, lc := range cases {
					citation, ok := got[lc.chunk.ChunkID]
					if !ok || citation["file"] != lc.chunk.SourcePath {
						t.Errorf("%s: %s: citation = %v, want file %s", target, lc.name, citation, lc.chunk.SourcePath)
						continue
					}
					start, hasStart := citation["start_line"]
					end, hasEnd := citation["end_line"]
					if tc.graph == nil || lc.wantStart == 0 {
						if hasStart || hasEnd {
							t.Errorf("%s: %s: lines = %v-%v, want none", target, lc.name, start, end)
						}
						continue
					}
					if start != float64(lc.wantStart) || end != float64(lc.wantEnd) {
						t.Errorf("%s: %s: lines = %v-%v, want %d-%d", target, lc.name, start, end, lc.wantStart, lc.wantEnd)
					}
				}
			}

			for _, target := range []string{"/api/v2/vector/atlas-projection", "/data/points.json"} {
				var points struct {
					Meta []atlasMetaTuple `json:"meta"`
				}
				getJSON(t, srv, target, &points)
				got := make(map[any]any, len(points.Meta))
				for _, m := range points.Meta {
					got[m[0]] = m[6]
				}
				for _, lc := range cases {
					want := lc.wantStart
					if tc.graph == nil {
						want = 0
					}
					if got[lc.chunk.ChunkID] != float64(want) {
						t.Errorf("%s: %s: line = %v, want %d", target, lc.name, got[lc.chunk.ChunkID], want)
					}
				}
			}
		})
	}
}

func TestVectorEndpoints_QueryProjectionFlag(t *testing.T) {
	embedder := vector.NewLocalHashEmbedder(64)
	st, _ := seedLineCases(t, embedder)
	noChunks := memory.New()
	t.Cleanup(func() { _ = noChunks.Close() })

	for _, tc := range []struct {
		name     string
		vector   spi.VectorReader
		embedder spi.QueryEmbedder
		want     bool
	}{
		{name: "points and embedder", vector: st.Vector(), embedder: embedder, want: true},
		{name: "no embedder", vector: st.Vector()},
		{name: "no points", vector: noChunks.Vector(), embedder: embedder},
		{name: "no vector store", embedder: embedder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, Config{Vector: tc.vector, QueryEmbedder: tc.embedder})
			for _, target := range []string{"/api/v2/vector/atlas-projection", "/config"} {
				var got struct {
					Projection bool `json:"projection"`
				}
				getJSON(t, srv, target, &got)
				if got.Projection != tc.want {
					t.Errorf("%s: projection = %v, want %v", target, got.Projection, tc.want)
				}
			}
		})
	}
}
