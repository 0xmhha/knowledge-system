package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestSupersedeVectorChunk_ProtectsVerifiedDecisionPolicyAndQuarantined_RRB05(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID: "adr:unverified-v1", SourceKind: "adr", Title: "ADR v1", BodyText: "v1 body",
			Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "adr:unverified-v2", SourceKind: "adr", Title: "ADR v2", BodyText: "v2 body",
			Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{0, 1}, ValidFrom: 2000,
		},
		{
			ChunkID: "adr:verified-flag", SourceKind: "adr", Title: "Verified ADR", BodyText: "verified flag body",
			Verified: true, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "adr:human-authored", SourceKind: "adr", Title: "Human ADR", BodyText: "human authored body",
			Verified: false, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "decision:dec-123", SourceKind: "decision", Title: "Decision 123", BodyText: "decision body",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "policy:docs/policy/security.md", SourceKind: "policy", Title: "Security Policy", BodyText: "mTLS required",
			Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "code:go:pkg:Fn", SourceKind: "code", Title: "Fn", BodyText: "func Fn() {}",
			Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "doc:clean-new", SourceKind: "doc", Title: "Clean Doc", BodyText: "clean doc",
			Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{0, 1}, ValidFrom: 2000,
		},
		{
			ChunkID: "adr:quarantined-new", SourceKind: "adr", Title: "Quarantined ADR", BodyText: "poisoned",
			Verified: false, AuthorType: "quarantined_untrusted", DriftStatus: "quarantined_untrusted", EmbedModel: "m", VecF32: []float32{0, 1}, ValidFrom: 2000,
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	assertActive := func(chunkID string) {
		t.Helper()
		rows, err := st.GetVectorChunksByIDs([]string{chunkID})
		if err != nil || len(rows) != 1 {
			t.Fatalf("GetVectorChunksByIDs(%q) = (%+v, %v)", chunkID, rows, err)
		}
		if rows[0].ValidUntil != nil || rows[0].SupersededBy != "" || rows[0].DriftStatus != "fresh" {
			t.Fatalf("protected/active chunk %q was unexpectedly retired: %+v", chunkID, rows[0])
		}
	}

	blockedCases := []struct {
		name  string
		oldID string
		newID string
	}{
		{"quarantined_source_cannot_retire_unverified_same_corpus", "adr:unverified-v1", "adr:quarantined-new"},
		{"deterministic_source_cannot_retire_verified_flag", "adr:verified-flag", "adr:unverified-v2"},
		{"deterministic_source_cannot_retire_human_verified", "adr:human-authored", "adr:unverified-v2"},
		{"deterministic_source_cannot_retire_decision", "decision:dec-123", "adr:unverified-v2"},
		{"cross_corpus_doc_cannot_retire_policy", "policy:docs/policy/security.md", "doc:clean-new"},
		{"cross_corpus_doc_cannot_retire_adr", "adr:unverified-v1", "doc:clean-new"},
		{"deterministic_source_cannot_retire_code", "code:go:pkg:Fn", "doc:clean-new"},
		{"self_supersede_rejected", "adr:unverified-v1", "adr:unverified-v1"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			err := st.SupersedeVectorChunk(tc.oldID, tc.newID, 3000)
			if !errors.Is(err, ErrSupersedeBlocked) {
				t.Fatalf("expected ErrSupersedeBlocked for %s -> %s, got %v", tc.oldID, tc.newID, err)
			}
			assertActive(tc.oldID)
		})
	}

	// Nonexistent target fails with sql.ErrNoRows.
	if err := st.SupersedeVectorChunk("adr:missing", "adr:unverified-v2", 3000); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for missing target, got %v", err)
	}

	// Legitimate unverified same-corpus ADR supersede succeeds.
	if err := st.SupersedeVectorChunk("adr:unverified-v1", "adr:unverified-v2", 3000); err != nil {
		t.Fatalf("legitimate same-corpus SupersedeVectorChunk failed: %v", err)
	}
	rows, err := st.GetVectorChunksByIDs([]string{"adr:unverified-v1"})
	if err != nil || len(rows) != 1 || rows[0].SupersededBy != "adr:unverified-v2" || rows[0].DriftStatus != "superseded" || rows[0].ValidUntil == nil || *rows[0].ValidUntil != 3000 {
		t.Fatalf("expected adr:unverified-v1 superseded by adr:unverified-v2, got (%+v, %v)", rows, err)
	}
}

func TestPromoteDecision_AllowsLegitimateSupersedeAndGuardsProtectedAndTOCTOU_RRB05_RRB06(t *testing.T) {
	ctx := context.Background()
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID: "decision:dec-prev", SourceKind: "decision", Title: "Prior Decision", BodyText: "old rule",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "policy:sec-1", SourceKind: "policy", Title: "Policy", BodyText: "policy rule",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
		{
			ChunkID: "adr:quar", SourceKind: "adr", Title: "Quar", BodyText: "bad",
			Verified: false, AuthorType: "quarantined_untrusted", DriftStatus: "quarantined_untrusted", EmbedModel: "m", VecF32: []float32{1, 0}, ValidFrom: 1000,
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	stage := func(id, sup string) {
		t.Helper()
		if err := st.ProposeDecision(spi.GovernanceProposal{
			DecisionID: id, Title: "Title " + id, BodyText: "Body " + id,
			SymbolIDsJSON: `["go:pkg:Fn"]`, SupersedesChunkID: sup,
			Proposer: "sess", ContentSHA256: "sha-" + id, CreatedAt: 1500,
		}); err != nil {
			t.Fatalf("ProposeDecision(%s): %v", id, err)
		}
	}

	// 1. Legitimate human Approve() promotion supersedes an earlier validated decision: chunk.
	stage("dec-next", "decision:dec-prev")
	if err := st.PromoteDecision(ctx, "dec-next", "human-lead", "approved", 2000, spi.DecisionPromotion{
		Chunk: model.VectorChunk{
			ChunkID: "decision:dec-next", SourceKind: "decision", Title: "Title dec-next", BodyText: "Body dec-next",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", Dims: 2, VecF32: []float32{0, 1}, ValidFrom: 2000,
		},
		SupersedesChunkID: "decision:dec-prev",
	}); err != nil {
		t.Fatalf("PromoteDecision(dec-next -> decision:dec-prev) failed: %v", err)
	}
	prev, err := st.GetVectorChunksByIDs([]string{"decision:dec-prev"})
	if err != nil || len(prev) != 1 || prev[0].SupersededBy != "decision:dec-next" || prev[0].DriftStatus != "superseded" {
		t.Fatalf("expected decision:dec-prev superseded by decision:dec-next, got (%+v, %v)", prev, err)
	}

	// 2. Competing promotion targeting already-superseded decision:dec-prev fails & rolls back.
	stage("dec-race", "decision:dec-prev")
	if err := st.PromoteDecision(ctx, "dec-race", "human-lead", "race", 2500, spi.DecisionPromotion{
		Chunk: model.VectorChunk{
			ChunkID: "decision:dec-race", SourceKind: "decision", Title: "Race", BodyText: "Race",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", Dims: 2, VecF32: []float32{0, 1}, ValidFrom: 2500,
		},
		SupersedesChunkID: "decision:dec-prev",
	}); err == nil {
		t.Fatal("expected PromoteDecision on already-superseded target to fail")
	}
	if p, ok, _ := st.GetPendingDecision("dec-race"); !ok || p.Status != "pending" {
		t.Fatalf("expected dec-race rolled back to pending, got (%+v, %v)", p, ok)
	}

	// 3. Direct PromoteDecision targeting protected policy or quarantined chunk fails & rolls back.
	stage("dec-pol", "policy:sec-1")
	if err := st.PromoteDecision(ctx, "dec-pol", "human-lead", "bad", 2600, spi.DecisionPromotion{
		Chunk: model.VectorChunk{
			ChunkID: "decision:dec-pol", SourceKind: "decision", Title: "Pol", BodyText: "Pol",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", Dims: 2, VecF32: []float32{0, 1}, ValidFrom: 2600,
		},
		SupersedesChunkID: "policy:sec-1",
	}); err == nil {
		t.Fatal("expected PromoteDecision targeting policy chunk to fail")
	}

	stage("dec-quar", "adr:quar")
	if err := st.PromoteDecision(ctx, "dec-quar", "human-lead", "bad", 2700, spi.DecisionPromotion{
		Chunk: model.VectorChunk{
			ChunkID: "decision:dec-quar", SourceKind: "decision", Title: "Quar", BodyText: "Quar",
			Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", EmbedModel: "m", Dims: 2, VecF32: []float32{0, 1}, ValidFrom: 2700,
		},
		SupersedesChunkID: "adr:quar",
	}); err == nil {
		t.Fatal("expected PromoteDecision targeting quarantined chunk to fail")
	}
}
