package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

var errContractAdmission = errors.New("storetest: admission refused")

// runGovernanceAtomicContract verifies the transactional governance ports:
// StageDecision admission and audit note, PromoteDecision, RevokeDecision,
// AppendAuditEvent, sentinel errors, and all-or-nothing rollback.
func runGovernanceAtomicContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()
	b := openBundle(t, newStore)
	gov, v := b.Governance, b.Vector
	ctx := context.Background()

	const (
		decID    = "dec-atomic"
		chunkID  = "decision:dec-atomic"
		oldChunk = "inv:superseded"
		symID    = "go:acme/gov:Guarded"
		stagedAt = int64(1700000300)
	)
	staged := spi.GovernanceProposal{
		DecisionID:    decID,
		Title:         "Guard quorum writes",
		BodyText:      "Quorum writes must hold the write lock.",
		RationaleSlot: "constraint",
		SymbolIDsJSON: `["` + symID + `"]`,
		Proposer:      "session-a",
		ContentSHA256: "sha-atomic",
		CreatedAt:     stagedAt,
	}
	note := spi.GovernanceAuditNote{Action: "staged", Reason: "staged via 4-gate guard"}

	var firstCounts spi.PendingDecisionCounts
	if err := gov.StageDecision(ctx, staged, note, func(c spi.PendingDecisionCounts) error {
		firstCounts = c
		return nil
	}); err != nil {
		t.Fatalf("StageDecision: %v", err)
	}
	// Backends may share one database across contract subtests, so only this
	// test's own content and proposer are known to be absent.
	if firstCounts.SameContent != 0 || firstCounts.SameProposer != 0 {
		t.Fatalf("first admission counts = %+v, want no same-content or same-proposer rows", firstCounts)
	}
	auditBefore, err := gov.ListAuditLog("", 1000)
	if err != nil {
		t.Fatalf("ListAuditLog(all): %v", err)
	}
	audit, err := gov.ListAuditLog(decID, 10)
	if err != nil || len(audit) != 1 || audit[0].Action != note.Action || audit[0].Reason != note.Reason || audit[0].Actor != staged.Proposer {
		t.Fatalf("staged audit = (%+v, %v), want one %q/%q entry by %q", audit, err, note.Action, note.Reason, staged.Proposer)
	}

	dup := staged
	dup.DecisionID = "dec-atomic-dup"
	var dupCounts spi.PendingDecisionCounts
	err = gov.StageDecision(ctx, dup, note, func(c spi.PendingDecisionCounts) error {
		dupCounts = c
		return errContractAdmission
	})
	if !errors.Is(err, errContractAdmission) {
		t.Fatalf("refused StageDecision error = %v, want admission error unchanged", err)
	}
	if want := (spi.PendingDecisionCounts{SameContent: 1, SameProposer: 1, Total: firstCounts.Total + 1}); dupCounts != want {
		t.Fatalf("admission counts = %+v, want %+v", dupCounts, want)
	}
	if _, ok, err := gov.GetPendingDecision(dup.DecisionID); err != nil || ok {
		t.Fatalf("refused proposal persisted: ok=%v err=%v", ok, err)
	}
	if all, err := gov.ListAuditLog("", 1000); err != nil || len(all) != len(auditBefore) {
		t.Fatalf("refused stage wrote audit rows: (%d, %v), want %d total", len(all), err, len(auditBefore))
	}

	if err := v.InsertVectorChunks([]model.VectorChunk{{
		ChunkID: oldChunk, SourceKind: "invariant", Title: "Legacy quorum rule", BodyText: "legacy quorum rule",
		Verified: true, AuthorType: "deterministic", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
	}}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	promoted := model.VectorChunk{
		ChunkID: chunkID, SourceKind: "decision", Title: staged.Title, BodyText: staged.BodyText,
		Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", RationaleSlot: "constraint",
		ContextPrefix: "decision: " + decID, SearchTokens: "guard quorum writes lockstepsentinel",
		EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{1, 0, 0, 0}, VecInt8: []int8{127, 0, 0, 0}, VecScale: 1.0 / 127,
		CreatedAt: 1700000400, ValidFrom: 1700000400, RecordedAt: 1700000400,
	}
	goodLink := model.ChunkSymbolLink{ChunkID: chunkID, SymbolID: symID, Role: "constrains", Weight: 1, Provenance: "human_verified"}

	// A failing step must roll back the status change and every vector write.
	badLink := model.ChunkSymbolLink{ChunkID: "missing-chunk", SymbolID: symID, Role: "constrains", Weight: 1, Provenance: "human_verified"}
	if err := gov.PromoteDecision(ctx, decID, "lead", "LGTM", 1700000400, spi.DecisionPromotion{
		Chunk: promoted, Links: []model.ChunkSymbolLink{goodLink, badLink}, SupersedesChunkID: oldChunk,
	}); err == nil {
		t.Fatalf("PromoteDecision with a dangling link succeeded, want error")
	}
	assertDecisionStatus(t, gov, decID, "pending")
	if rows, err := v.GetVectorChunksByIDs([]string{chunkID}); err != nil || len(rows) != 0 {
		t.Fatalf("failed promotion left chunk behind: (%+v, %v)", rows, err)
	}
	assertChunkActive(t, v, oldChunk)

	if err := gov.PromoteDecision(ctx, decID, "lead", "LGTM", 1700000400, spi.DecisionPromotion{
		Chunk: promoted, Links: []model.ChunkSymbolLink{goodLink}, SupersedesChunkID: oldChunk,
	}); err != nil {
		t.Fatalf("PromoteDecision: %v", err)
	}
	assertDecisionStatus(t, gov, decID, "approved")
	rows, err := v.GetVectorChunksByIDs([]string{chunkID})
	if err != nil || len(rows) != 1 || !rows[0].Verified || rows[0].AuthorType != "human_verified" {
		t.Fatalf("promoted chunk = (%+v, %v)", rows, err)
	}
	linked, err := v.GetLinkedChunksForSymbol(symID, []string{"constrains"}, 10)
	if err != nil || len(linked) != 1 || linked[0].Chunk.ChunkID != chunkID {
		t.Fatalf("promoted links = (%+v, %v)", linked, err)
	}
	hits, err := v.SearchVectorChunksFTS("lockstepsentinel", spi.VectorChunkSearchFilter{Limit: 10})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != chunkID {
		t.Fatalf("promoted chunk not in FTS: (%+v, %v)", hits, err)
	}
	old, err := v.GetVectorChunksByIDs([]string{oldChunk})
	if err != nil || len(old) != 1 || old[0].SupersededBy != chunkID || old[0].DriftStatus != "superseded" ||
		old[0].ValidUntil == nil || *old[0].ValidUntil != 1700000400 {
		t.Fatalf("superseded chunk = (%+v, %v)", old, err)
	}

	if err := gov.PromoteDecision(ctx, decID, "lead", "again", 1700000401, spi.DecisionPromotion{Chunk: promoted}); !errors.Is(err, spi.ErrInvalidTransition) {
		t.Fatalf("re-promote error = %v, want ErrInvalidTransition", err)
	}
	if err := gov.RejectPendingDecision("dec-unknown", "lead", "x", 1700000402); !errors.Is(err, spi.ErrDecisionNotFound) {
		t.Fatalf("reject unknown error = %v, want ErrDecisionNotFound", err)
	}
	if err := gov.ApprovePendingDecision(decID, "lead", "again", 1700000403); !errors.Is(err, spi.ErrInvalidTransition) {
		t.Fatalf("approve approved error = %v, want ErrInvalidTransition", err)
	}

	if err := gov.AppendAuditEvent(ctx, spi.GovernanceAuditEntry{
		DecisionID: decID, Action: "blocked_poisoning", Actor: "lead", Reason: "approval blocked: rule", ContentSHA256: "sha-atomic", CreatedAt: 1700000450,
	}); err != nil {
		t.Fatalf("AppendAuditEvent: %v", err)
	}

	if err := gov.RevokeDecision(ctx, decID, "lead", "superseded", 1700000500, chunkID); err != nil {
		t.Fatalf("RevokeDecision: %v", err)
	}
	assertDecisionStatus(t, gov, decID, "revoked")
	if rows, err := v.GetVectorChunksByIDs([]string{chunkID}); err != nil || len(rows) != 0 {
		t.Fatalf("revoked chunk still stored: (%+v, %v)", rows, err)
	}
	if linked, err := v.GetLinkedChunksForSymbol(symID, nil, 10); err != nil || len(linked) != 0 {
		t.Fatalf("revoked links still stored: (%+v, %v)", linked, err)
	}
	if hits, err := v.SearchVectorChunksFTS("lockstepsentinel", spi.VectorChunkSearchFilter{Limit: 10}); err != nil || len(hits) != 0 {
		t.Fatalf("revoked chunk still in FTS: (%+v, %v)", hits, err)
	}
	assertChunkActive(t, v, oldChunk)

	if err := gov.RevokeDecision(ctx, decID, "lead", "again", 1700000501, chunkID); !errors.Is(err, spi.ErrInvalidTransition) {
		t.Fatalf("re-revoke error = %v, want ErrInvalidTransition", err)
	}
	if err := gov.RevokeDecision(ctx, "dec-unknown", "lead", "x", 1700000502, ""); !errors.Is(err, spi.ErrDecisionNotFound) {
		t.Fatalf("revoke unknown error = %v, want ErrDecisionNotFound", err)
	}

	audit, err = gov.ListAuditLog(decID, 10)
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	wantActions := []string{"revoked", "blocked_poisoning", "approved", "staged"}
	if len(audit) != len(wantActions) {
		t.Fatalf("audit = %+v, want actions %v", audit, wantActions)
	}
	for i, want := range wantActions {
		if audit[i].Action != want {
			t.Fatalf("audit[%d].Action = %q, want %q (all: %+v)", i, audit[i].Action, want, audit)
		}
	}
	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain: %v", err)
	}
}

func assertDecisionStatus(t *testing.T, gov spi.GovernanceStore, decisionID, want string) {
	t.Helper()
	p, ok, err := gov.GetPendingDecision(decisionID)
	if err != nil || !ok || p.Status != want {
		t.Fatalf("decision %q = (%+v, %v, %v), want status %q", decisionID, p, ok, err, want)
	}
}

func assertChunkActive(t *testing.T, v spi.VectorStore, chunkID string) {
	t.Helper()
	rows, err := v.GetVectorChunksByIDs([]string{chunkID})
	if err != nil || len(rows) != 1 || rows[0].SupersededBy != "" || rows[0].ValidUntil != nil || rows[0].DriftStatus != "fresh" {
		t.Fatalf("chunk %q not active: (%+v, %v)", chunkID, rows, err)
	}
}

// RunConcurrentAuditChainContract verifies that concurrent StageDecision
// writers serialize audit log appends cleanly without forking the hash chain.
func RunConcurrentAuditChainContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()
	b := openBundle(t, newStore)
	gov := b.Governance
	ctx := context.Background()

	const workers = 12
	const opsPerWorker = 3
	var wg sync.WaitGroup
	errs := make(chan error, workers*opsPerWorker)
	start := make(chan struct{})

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for j := 0; j < opsPerWorker; j++ {
				id := fmt.Sprintf("dec-conc-%02d-%02d", worker, j)
				err := gov.StageDecision(ctx, spi.GovernanceProposal{
					DecisionID:    id,
					Title:         "Concurrent decision " + id,
					BodyText:      "Body " + id,
					Proposer:      fmt.Sprintf("worker-%d", worker),
					ContentSHA256: "sha-" + id,
					CreatedAt:     1700001000 + int64(worker*10+j),
				}, spi.GovernanceAuditNote{Action: "staged", Reason: "concurrent"}, nil)
				if err != nil {
					errs <- err
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent StageDecision error: %v", err)
	}
	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain after concurrent writes failed: %v", err)
	}
	entries, err := gov.ListAuditLog("", 1000)
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	if len(entries) < workers*opsPerWorker {
		t.Fatalf("expected at least %d audit entries, got %d", workers*opsPerWorker, len(entries))
	}
}
