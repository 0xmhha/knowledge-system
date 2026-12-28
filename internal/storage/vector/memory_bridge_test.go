package vector_test

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func TestBridge_MemoryStoreEndToEnd(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	emb := vector.NewLocalHashEmbedder(64)
	br := vector.NewBridge(st.Vector(), emb)

	ch := model.VectorChunk{
		ChunkID:     "adr:mem-1",
		SourceKind:  "adr",
		Language:    "markdown",
		Title:       "Consensus epoch locking invariant",
		BodyText:    "Never acquire txpool lock while holding consensus mutex.",
		Verified:    true,
		SourcePath:  "docs/adr-lock.md",
		AuthorType:  "human_verified",
		DriftStatus: "fresh",
	}
	links := []model.ChunkSymbolLink{
		{ChunkID: "adr:mem-1", SymbolID: "go:consensus:LockEpoch", Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}
	if err := br.IndexChunk(ctx, ch, links); err != nil {
		t.Fatalf("IndexChunk on memory.Store: %v", err)
	}

	rats, err := br.GetConstraintsForSymbols([]string{"go:consensus:LockEpoch"})
	if err != nil {
		t.Fatalf("GetConstraintsForSymbols: %v", err)
	}
	if len(rats) != 1 || rats[0].Chunk.ChunkID != "adr:mem-1" {
		t.Fatalf("expected 1 rationale adr:mem-1, got %+v", rats)
	}

	res, err := br.SearchHybrid(ctx, "consensus epoch locking mutex", vector.HybridSearchOptions{
		TopK:            5,
		VecAbstainFloor: 0.01,
		LexAbstainFloor: 0.01,
	})
	if err != nil {
		t.Fatalf("SearchHybrid on memory.Store: %v", err)
	}
	if len(res.Hits) == 0 || res.Hits[0].Chunk.ChunkID != "adr:mem-1" {
		t.Fatalf("expected adr:mem-1 top hit, got %+v", res.Hits)
	}
	if len(res.Hits[0].LinkedSymbolIDs) != 1 || res.Hits[0].LinkedSymbolIDs[0] != "go:consensus:LockEpoch" {
		t.Fatalf("expected linked symbol go:consensus:LockEpoch, got %v", res.Hits[0].LinkedSymbolIDs)
	}
}
