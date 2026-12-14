package spi

import (
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

func TestScopePolicy_LinkedOnlyAndExcludePatterns(t *testing.T) {
	scope := BuildScope{
		Root:        "/repo",
		BuildSystem: "go",
		Files: []ScopedFile{
			{Path: "pkg/a/a.go", Layer: model.LayerProduction},
			{Path: "pkg/a/a_test.go", Layer: model.LayerTest},
			{Path: "pkg/a/types.pb.go", Layer: model.LayerGenerated},
			{Path: "vendor/dep/d.go", Layer: model.LayerOutside},
			{Path: "testdata/fixture.go", Layer: model.LayerProduction},
		},
		Inclusions: []ExplicitInclude{
			{Path: "proto/service.proto", Language: "proto"},
			{Path: "vendor/proto/ext.proto", Language: "proto"},
		},
	}

	// Nil ScopePolicyFunc is a no-op.
	var nilFn ScopePolicyFunc
	unchanged := nilFn.Filter(scope)
	if len(unchanged.Files) != len(scope.Files) {
		t.Fatalf("nil ScopePolicyFunc altered file count: %d != %d", len(unchanged.Files), len(scope.Files))
	}

	linked := LinkedOnlyPolicy.Filter(scope)
	if len(linked.Files) != 4 {
		t.Fatalf("LinkedOnlyPolicy kept %d files, want 4", len(linked.Files))
	}
	for _, f := range linked.Files {
		if f.Layer == model.LayerOutside {
			t.Fatalf("LinkedOnlyPolicy retained outside file: %+v", f)
		}
	}

	// Original slice must not be mutated.
	if len(scope.Files) != 5 {
		t.Fatalf("LinkedOnlyPolicy mutated original scope.Files")
	}

	excl := ExcludePatternsPolicy("*.pb.go", "vendor/**", "**/fixture.go")
	filtered := excl.Filter(linked)
	if len(filtered.Files) != 2 {
		t.Fatalf("ExcludePatternsPolicy kept %d files (%+v), want 2", len(filtered.Files), filtered.Files)
	}
	if filtered.Files[0].Path != "pkg/a/a.go" || filtered.Files[1].Path != "pkg/a/a_test.go" {
		t.Fatalf("unexpected remaining files: %+v", filtered.Files)
	}
	if len(filtered.Inclusions) != 1 || filtered.Inclusions[0].Path != "proto/service.proto" {
		t.Fatalf("unexpected remaining inclusions: %+v", filtered.Inclusions)
	}
}

func TestNormalizeProposal_Table(t *testing.T) {
	revAt := int64(1700000123)
	tests := []struct {
		name      string
		in        GovernanceProposal
		wantErr   string
		checkProp func(t *testing.T, out GovernanceProposal)
	}{
		{
			name:    "missing_decision_id",
			in:      GovernanceProposal{DecisionID: "   ", Title: "T"},
			wantErr: "decision_id is required",
		},
		{
			name:    "missing_title_and_body",
			in:      GovernanceProposal{DecisionID: "dec-1", Title: "  ", BodyText: "\t"},
			wantErr: "title or body_text is required",
		},
		{
			name:    "invalid_status",
			in:      GovernanceProposal{DecisionID: "dec-1", Title: "T", Status: "bogus"},
			wantErr: "invalid status",
		},
		{
			name: "trims_defaults_and_clones_reviewed_at",
			in: GovernanceProposal{
				DecisionID: "  dec-1  ",
				Title:      "  Keep invariant  ",
				Status:     " APPROVED ",
				ReviewedAt: &revAt,
			},
			checkProp: func(t *testing.T, out GovernanceProposal) {
				if out.DecisionID != "dec-1" || out.Title != "Keep invariant" || out.BodyText != "Keep invariant" {
					t.Fatalf("unexpected text fields: %+v", out)
				}
				if out.Status != "approved" || out.SymbolIDsJSON != "[]" || out.ConflictWarningsJSON != "[]" {
					t.Fatalf("unexpected defaults: %+v", out)
				}
				if out.CreatedAt <= 0 {
					t.Fatalf("expected positive defaulted CreatedAt, got %d", out.CreatedAt)
				}
				if out.ReviewedAt == nil || *out.ReviewedAt != revAt || out.ReviewedAt == &revAt {
					t.Fatalf("expected deep-copied ReviewedAt")
				}
			},
		},
		{
			name: "preserves_explicit_fields",
			in: GovernanceProposal{
				DecisionID:           "dec-2",
				BodyText:             "Body only",
				SymbolIDsJSON:        `["go:pkg:Fn"]`,
				ConflictWarningsJSON: `[{"chunk_id":"adr:1"}]`,
				CreatedAt:            1700000999,
			},
			checkProp: func(t *testing.T, out GovernanceProposal) {
				if out.Status != "pending" || out.CreatedAt != 1700000999 {
					t.Fatalf("unexpected status/createdAt: %+v", out)
				}
				if out.SymbolIDsJSON != `["go:pkg:Fn"]` || out.ConflictWarningsJSON != `[{"chunk_id":"adr:1"}]` {
					t.Fatalf("explicit json fields altered: %+v", out)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := NormalizeProposal(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("NormalizeProposal() err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeProposal() unexpected err = %v", err)
			}
			tc.checkProp(t, out)
		})
	}
}

func TestAuditEntryHMAC_AndVerifyAuditEntries(t *testing.T) {
	key := []byte("super-secret-audit-key")
	p1 := AuditPayloadSHA256("staged via 4-gate guard", "3f2a")
	e1Hash := AuditEntryHash(AuditGenesisHash, "dec-1", "staged", "session-abc", 1700000000, p1)

	// Length prefix prevents delimiter collision across fields.
	macA := AuditEntryHMAC(key, e1Hash, "dec-1", "a|b", "c", "1700000100", p1)
	macB := AuditEntryHMAC(key, e1Hash, "dec-1", "a", "b|c", "1700000100", p1)
	if !strings.HasPrefix(macA, AuditHMACPrefix) || macA == macB {
		t.Fatalf("expected distinct hmac-v2 digests for delimiter boundary shift: %q vs %q", macA, macB)
	}

	p2 := AuditPayloadSHA256("LGTM", "3f2a")
	e2Hash := AuditEntryHMAC(key, e1Hash, "dec-1", "approved", "lead", "1700000100", p2)

	entries := []GovernanceAuditEntry{
		{AuditID: 1, DecisionID: "dec-1", Action: "staged", Actor: "pre-chain", Reason: "staged", ContentSHA256: "3f2a", CreatedAt: 1699999999},
		{AuditID: 2, DecisionID: "dec-1", Action: "staged", Actor: "session-abc", Reason: "staged via 4-gate guard", ContentSHA256: "3f2a", CreatedAt: 1700000000, PrevHash: AuditGenesisHash, EntryHash: e1Hash, PayloadSHA256: p1},
		{AuditID: 3, DecisionID: "dec-1", Action: "approved", Actor: "lead", Reason: "LGTM", ContentSHA256: "3f2a", CreatedAt: 1700000100, PrevHash: e1Hash, EntryHash: e2Hash, PayloadSHA256: p2},
	}

	// Missing key fails on hmac-v2 entry.
	if _, err := VerifyAuditEntries(entries, nil); err == nil {
		t.Fatal("expected error verifying hmac-v2 chain without key")
	}
	// Wrong key fails.
	if _, err := VerifyAuditEntries(entries, []byte("wrong-key")); err == nil {
		t.Fatal("expected error verifying hmac-v2 chain with wrong key")
	}
	// Correct key verifies legacy unhashed + v1 SHA-256 + hmac-v2 seamlessly.
	res, err := VerifyAuditEntries(entries, key)
	if err != nil || !res.Valid || res.Entries != 3 || res.HeadHash != e2Hash {
		t.Fatalf("VerifyAuditEntries() = (%+v, %v), want valid head=%s", res, err, e2Hash)
	}

	// Tampering actor fails verification.
	tampered := append([]GovernanceAuditEntry(nil), entries...)
	tampered[2].Actor = "attacker"
	if _, err := VerifyAuditEntries(tampered, key); err == nil {
		t.Fatal("expected tamper error when actor is altered")
	}
}
