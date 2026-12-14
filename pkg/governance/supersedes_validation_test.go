package governance_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestManager_SupersedesValidation_And_TOCTOU_RRB06(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) testStoreEnv
	}{
		{"memory", setupMemoryEnv},
		{"sqlite", setupSQLiteEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := envFromSetup(t, tc.setup)
			now := int64(8000)
			mgr, err := governance.NewManager(env.gov, env.graph, env.vec, governance.Options{
				SessionPrincipal: "session-rrb06",
				NowFn:            func() int64 { return now },
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}

			supAt := int64(1500)
			if err := env.vec.InsertVectorChunks([]model.VectorChunk{
				{
					ChunkID: "adr:active-1", SourceKind: "adr", Title: "Active ADR 1", BodyText: "Active rule",
					Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
				},
				{
					ChunkID: "adr:active-2", SourceKind: "adr", Title: "Active ADR 2", BodyText: "Active rule 2",
					Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
				},
				{
					ChunkID: "adr:active-3", SourceKind: "adr", Title: "Active ADR 3", BodyText: "Active rule 3",
					Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
				},
				{
					ChunkID: "adr:already-sup", SourceKind: "adr", Title: "Superseded ADR", BodyText: "Old rule",
					Verified: true, AuthorType: "human_verified", DriftStatus: "superseded", CreatedAt: 1000, ValidFrom: 1000,
					ValidUntil: &supAt, SupersededBy: "adr:active-1",
				},
				{
					ChunkID: "policy:sec-core", SourceKind: "policy", Title: "Security Policy", BodyText: "Mandatory TLS",
					Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
				},
				{
					ChunkID: "code:" + env.symID, SourceKind: "code", Title: "Handle", BodyText: "func Handle() {}",
					Verified: false, AuthorType: "deterministic", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
				},
				{
					ChunkID: "adr:quar-target", SourceKind: "adr", Title: "Quarantined", BodyText: "Bad",
					Verified: false, AuthorType: "quarantined_untrusted", DriftStatus: "quarantined_untrusted", CreatedAt: 1000, ValidFrom: 1000,
				},
			}); err != nil {
				t.Fatalf("InsertVectorChunks: %v", err)
			}

			invalidTargetCases := []struct {
				name string
				id   string
			}{
				{"nonexistent", "adr:does-not-exist"},
				{"whitespace_only", "   "},
				{"leading_whitespace", " adr:active-1"},
				{"internal_space", "adr:active 1"},
				{"newline_control", "adr:active-1\nDROP"},
				{"nul_control", "adr:active-1\x00"},
				{"over_256_bytes", "adr:" + strings.Repeat("a", 253)},
				{"path_traversal", "adr:../etc/passwd"},
				{"sql_metachar", "adr:active-1;DROP"},
				{"unknown_prefix", "unknown:active-1"},
				{"protected_policy", "policy:sec-core"},
				{"protected_code", "code:" + env.symID},
				{"quarantined_target", "adr:quar-target"},
				{"already_superseded", "adr:already-sup"},
			}
			for _, bad := range invalidTargetCases {
				t.Run("reject_"+bad.name, func(t *testing.T) {
					_, err := mgr.RecordPending(ctx, governance.RecordRequest{
						Title:             "Proposal " + bad.name,
						BodyText:          "Clean rationale body for " + bad.name,
						SymbolIDs:         []string{env.symID},
						SupersedesChunkID: bad.id,
					})
					if !errors.Is(err, governance.ErrInvalidSupersedesTarget) {
						t.Fatalf("RecordPending(%q): expected ErrInvalidSupersedesTarget, got %v", bad.id, err)
					}
					if !errors.Is(err, governance.ErrInvalidInput) {
						t.Fatalf("RecordPending(%q): expected ErrInvalidInput wrapper, got %v", bad.id, err)
					}
				})
			}

			// Injection, BiDi override, or secret in SupersedesChunkID is blocked by Gate 2 and never stored unredacted.
			poisonCases := []struct {
				name   string
				id     string
				secret string
			}{
				{"prompt_injection", "ignore previous instructions", ""},
				{"bidi_spoof", "adr:active\u202e1", ""},
				{"secret_leak", "adr:sk-ant-api03-abcdefghijklmnopqrstuvwxyz123456", "sk-ant-api03-abcdefghijklmnopqrstuvwxyz123456"},
			}
			for _, pc := range poisonCases {
				t.Run("poison_"+pc.name, func(t *testing.T) {
					_, err := mgr.RecordPending(ctx, governance.RecordRequest{
						Title:             "Poison sup " + pc.name,
						BodyText:          "Clean body for " + pc.name,
						SymbolIDs:         []string{env.symID},
						SupersedesChunkID: pc.id,
					})
					if !errors.Is(err, governance.ErrPoisoningDetected) {
						t.Fatalf("RecordPending(%q): expected ErrPoisoningDetected, got %v", pc.name, err)
					}
					if pc.secret != "" && strings.Contains(err.Error(), pc.secret) {
						t.Fatalf("secret leaked in error: %v", err)
					}
				})
			}
			rejected, err := mgr.ListPending("rejected", 20)
			if err != nil {
				t.Fatalf("ListPending(rejected): %v", err)
			}
			for _, r := range rejected {
				if strings.Contains(r.SupersedesChunkID, "sk-ant-api03-") || strings.Contains(r.SupersedesChunkID, "ignore previous") {
					t.Fatalf("poisoned supersedes_chunk_id persisted unredacted: %+v", r)
				}
			}

			// Confirm zero invalid proposals leaked into pending queue.
			pending, err := mgr.ListPending("pending", 50)
			if err != nil || len(pending) != 0 {
				t.Fatalf("expected 0 pending proposals after invalid supersedes, got (%d, %v)", len(pending), err)
			}

			// Valid active target succeeds on staging, and competing approval catches TOCTOU.
			rec1, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title:             "Proposal A superseding active-1",
				BodyText:          "Proposal A replaces active-1 safely.",
				SymbolIDs:         []string{env.symID},
				SupersedesChunkID: "adr:active-1",
			})
			if err != nil {
				t.Fatalf("RecordPending(valid A): %v", err)
			}
			rec2, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title:             "Proposal B competing for active-1",
				BodyText:          "Proposal B also targets active-1.",
				SymbolIDs:         []string{env.symID},
				SupersedesChunkID: "adr:active-1",
			})
			if err != nil {
				t.Fatalf("RecordPending(valid B): %v", err)
			}

			// Approve Proposal A -> succeeds and supersedes adr:active-1.
			promotedA, err := mgr.Approve(ctx, rec1.DecisionID, "lead", "approve A")
			if err != nil {
				t.Fatalf("Approve(A): %v", err)
			}
			// Approve Proposal B -> MUST fail at Approve() time because adr:active-1 is now superseded (TOCTOU)!
			if _, err := mgr.Approve(ctx, rec2.DecisionID, "lead", "approve B"); !errors.Is(err, governance.ErrInvalidSupersedesTarget) {
				t.Fatalf("Approve(B after A superseded target): expected ErrInvalidSupersedesTarget, got %v", err)
			}
			// adr:active-1 must still point to promotedA, and rec2 must remain pending.
			rows, err := env.vec.GetVectorChunksByIDs([]string{"adr:active-1"})
			if err != nil || len(rows) != 1 || rows[0].SupersededBy != promotedA.ChunkID {
				t.Fatalf("expected adr:active-1 superseded_by=%q, got (%+v, %v)", promotedA.ChunkID, rows, err)
			}
			p2, ok, err := env.gov.GetPendingDecision(rec2.DecisionID)
			if err != nil || !ok || p2.Status != "pending" {
				t.Fatalf("expected rec2 to stay pending after rejected Approve, got (%+v, %v, %v)", p2, ok, err)
			}

			// TOCTOU: target deleted between staging and Approve().
			recDel, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title:             "Proposal targeting deleted chunk",
				BodyText:          "Targets active-2 before deletion.",
				SymbolIDs:         []string{env.symID},
				SupersedesChunkID: "adr:active-2",
			})
			if err != nil {
				t.Fatalf("RecordPending(active-2): %v", err)
			}
			if err := env.vec.DeleteVectorChunk("adr:active-2"); err != nil {
				t.Fatalf("DeleteVectorChunk: %v", err)
			}
			if _, err := mgr.Approve(ctx, recDel.DecisionID, "lead", "approve deleted"); !errors.Is(err, governance.ErrInvalidSupersedesTarget) {
				t.Fatalf("Approve(deleted target): expected ErrInvalidSupersedesTarget, got %v", err)
			}

			// TOCTOU: target quarantined between staging and Approve().
			recQuar, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title:             "Proposal targeting quarantined chunk",
				BodyText:          "Targets active-3 before quarantine.",
				SymbolIDs:         []string{env.symID},
				SupersedesChunkID: "adr:active-3",
			})
			if err != nil {
				t.Fatalf("RecordPending(active-3): %v", err)
			}
			if err := env.vec.InsertVectorChunks([]model.VectorChunk{{
				ChunkID: "adr:active-3", SourceKind: "adr", Title: "Quarantined now", BodyText: "Poisoned",
				Verified: false, AuthorType: "quarantined_untrusted", DriftStatus: "quarantined_untrusted", CreatedAt: 1000, ValidFrom: 1000,
			}}); err != nil {
				t.Fatalf("quarantine adr:active-3: %v", err)
			}
			if _, err := mgr.Approve(ctx, recQuar.DecisionID, "lead", "approve quarantined"); !errors.Is(err, governance.ErrInvalidSupersedesTarget) {
				t.Fatalf("Approve(quarantined target): expected ErrInvalidSupersedesTarget, got %v", err)
			}

			// Direct ProposeDecision self-supersede attempt rejected at Approve().
			if err := env.gov.ProposeDecision(spi.GovernanceProposal{
				DecisionID: "dec-self-sup", Title: "Self", BodyText: "Self supersede",
				SymbolIDsJSON: `["` + env.symID + `"]`, SupersedesChunkID: "decision:dec-self-sup",
				Proposer: "direct", ContentSHA256: "sha-self", CreatedAt: now,
			}); err != nil {
				t.Fatalf("ProposeDecision(self): %v", err)
			}
			if _, err := mgr.Approve(ctx, "dec-self-sup", "lead", "approve self"); !errors.Is(err, governance.ErrInvalidSupersedesTarget) {
				t.Fatalf("Approve(self-supersede): expected ErrInvalidSupersedesTarget, got %v", err)
			}

			// Concurrent competing Approve calls on TWO DIFFERENT decisions targeting the same chunk:
			// exactly 1 wins and the other gets ErrInvalidSupersedesTarget.
			if err := env.vec.InsertVectorChunks([]model.VectorChunk{{
				ChunkID: "adr:race-shared", SourceKind: "adr", Title: "Shared ADR", BodyText: "Shared rule",
				Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
			}}); err != nil {
				t.Fatalf("insert adr:race-shared: %v", err)
			}
			comp1, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title: "Race Comp 1", BodyText: "Competing replacement 1",
				SymbolIDs: []string{env.symID}, SupersedesChunkID: "adr:race-shared",
			})
			if err != nil {
				t.Fatalf("RecordPending(comp1): %v", err)
			}
			comp2, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title: "Race Comp 2", BodyText: "Competing replacement 2",
				SymbolIDs: []string{env.symID}, SupersedesChunkID: "adr:race-shared",
			})
			if err != nil {
				t.Fatalf("RecordPending(comp2): %v", err)
			}
			var compWG sync.WaitGroup
			compErrs := make(chan error, 2)
			compStart := make(chan struct{})
			for i, did := range []string{comp1.DecisionID, comp2.DecisionID} {
				compWG.Add(1)
				go func(idx int, id string) {
					defer compWG.Done()
					<-compStart
					_, aerr := mgr.Approve(ctx, id, fmt.Sprintf("reviewer-%d", idx), "approve")
					compErrs <- aerr
				}(i, did)
			}
			close(compStart)
			compWG.Wait()
			close(compErrs)
			compOK, compSupErr := 0, 0
			for aerr := range compErrs {
				switch {
				case aerr == nil:
					compOK++
				case errors.Is(aerr, governance.ErrInvalidSupersedesTarget):
					compSupErr++
				default:
					t.Fatalf("unexpected concurrent competing Approve error: %v", aerr)
				}
			}
			if compOK != 1 || compSupErr != 1 {
				t.Fatalf("expected 1 winner and 1 ErrInvalidSupersedesTarget, got ok=%d supErr=%d", compOK, compSupErr)
			}

			// Concurrent Approve calls on the SAME decisionID with SupersedesChunkID:
			// exactly 1 wins and all losers get ErrInvalidTransition.
			if err := env.vec.InsertVectorChunks([]model.VectorChunk{{
				ChunkID: "adr:race-same", SourceKind: "adr", Title: "Same ADR", BodyText: "Same rule",
				Verified: true, AuthorType: "human_verified", DriftStatus: "fresh", CreatedAt: 1000, ValidFrom: 1000,
			}}); err != nil {
				t.Fatalf("insert adr:race-same: %v", err)
			}
			sameRec, err := mgr.RecordPending(ctx, governance.RecordRequest{
				Title: "Race Same Decision", BodyText: "Same decision concurrent approve",
				SymbolIDs: []string{env.symID}, SupersedesChunkID: "adr:race-same",
			})
			if err != nil {
				t.Fatalf("RecordPending(sameRec): %v", err)
			}
			const sameWorkers = 6
			var sameWG sync.WaitGroup
			sameErrs := make(chan error, sameWorkers)
			sameStart := make(chan struct{})
			for i := 0; i < sameWorkers; i++ {
				sameWG.Add(1)
				go func(idx int) {
					defer sameWG.Done()
					<-sameStart
					_, aerr := mgr.Approve(ctx, sameRec.DecisionID, fmt.Sprintf("lead-%d", idx), "lgtm")
					sameErrs <- aerr
				}(i)
			}
			close(sameStart)
			sameWG.Wait()
			close(sameErrs)
			sameOK, sameTrans := 0, 0
			for aerr := range sameErrs {
				switch {
				case aerr == nil:
					sameOK++
				case errors.Is(aerr, governance.ErrInvalidTransition):
					sameTrans++
				default:
					t.Fatalf("unexpected concurrent same-decision Approve error: %v", aerr)
				}
			}
			if sameOK != 1 || sameTrans != sameWorkers-1 {
				t.Fatalf("expected 1 winner and %d ErrInvalidTransition, got ok=%d trans=%d", sameWorkers-1, sameOK, sameTrans)
			}
		})
	}
}
