package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite/internal/decisionlog"
	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
)

// Golden hashes computed outside Go (Python hashlib/json) with the audit-chain
// formula used by every earlier release:
// payload_sha256 = sha256({"reason":R,"content_sha256":C}) and
// entry_hash = sha256(prev|decision_id|action|actor|unix|payload_sha256).
const (
	legacyPayloadStaged   = "1db8282cb9c51b7e2a8bd1b8af8aa5c759bbf02a3f9e8efcf5f0947fa30be5b1"
	legacyEntryStaged     = "1e24ad2ee20ee6c086216b2bd7b8f4784aaf90d122124d0d5673560415b63e6b"
	legacyPayloadApproved = "5f5afcc50d4a471523a9bff6c0a71daf268166ae3963f7aac596adf2236255c0"
	legacyEntryApproved   = "4f14671ac5610f546de37ebcf77727a96443abfe6705e5612bb22d9cf8eb0a60"
)

func TestAuditHashes_MatchLegacyGoldenVectors(t *testing.T) {
	if got := spi.AuditPayloadSHA256("staged via 4-gate guard", "3f2a"); got != legacyPayloadStaged {
		t.Fatalf("AuditPayloadSHA256 = %s, want %s", got, legacyPayloadStaged)
	}
	if got := spi.AuditEntryHash(spi.AuditGenesisHash, "dec-legacy-1", "staged", "session-abc", 1700000000, legacyPayloadStaged); got != legacyEntryStaged {
		t.Fatalf("AuditEntryHash(staged) = %s, want %s", got, legacyEntryStaged)
	}
	if got := spi.AuditEntryHash(legacyEntryStaged, "dec-legacy-1", "approved", "lead", 1700000100, legacyPayloadApproved); got != legacyEntryApproved {
		t.Fatalf("AuditEntryHash(approved) = %s, want %s", got, legacyEntryApproved)
	}
}

// TestVerifyAuditChain_AcceptsAndExtendsLegacyRows writes audit rows exactly as
// an older release stored them (including a leading unhashed row) and checks
// that verification passes and new entries chain onto them.
func TestVerifyAuditChain_AcceptsAndExtendsLegacyRows(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	db := st.DB()
	if _, err := db.Exec(`INSERT INTO pending_decisions (decision_id, title, body_text, proposer, status, content_sha256, created_at)
		VALUES ('dec-legacy-1', 'Legacy', 'Legacy body', 'session-abc', 'approved', '3f2a', 1700000000)`); err != nil {
		t.Fatalf("insert legacy decision: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO decision_audit_log (decision_id, action, actor, reason, content_sha256, created_at)
		VALUES ('dec-legacy-1', 'staged', 'pre-chain', 'staged', '3f2a', 1699999999)`); err != nil {
		t.Fatalf("insert unhashed legacy row: %v", err)
	}
	for _, row := range []struct {
		action, actor, reason, prev, entry, payload string
		at                                          int64
	}{
		{"staged", "session-abc", "staged via 4-gate guard", spi.AuditGenesisHash, legacyEntryStaged, legacyPayloadStaged, 1700000000},
		{"approved", "lead", "LGTM", legacyEntryStaged, legacyEntryApproved, legacyPayloadApproved, 1700000100},
	} {
		if _, err := db.Exec(`INSERT INTO decision_audit_log (decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256)
			VALUES ('dec-legacy-1', ?, ?, ?, '3f2a', ?, ?, ?, ?)`,
			row.action, row.actor, row.reason, row.at, row.prev, row.entry, row.payload); err != nil {
			t.Fatalf("insert legacy %s row: %v", row.action, err)
		}
	}
	if err := st.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain on legacy rows: %v", err)
	}

	if err := st.AppendAuditEvent(context.Background(), spi.GovernanceAuditEntry{
		DecisionID: "dec-legacy-1", Action: "orphaned_drift", Actor: "drift-detector", Reason: "linked symbol(s) deleted", ContentSHA256: "3f2a", CreatedAt: 1700000200,
	}); err != nil {
		t.Fatalf("AppendAuditEvent: %v", err)
	}
	entries, err := st.ListAuditLog("dec-legacy-1", 1)
	if err != nil || len(entries) != 1 || entries[0].PrevHash != legacyEntryApproved {
		t.Fatalf("new entry = (%+v, %v), want prev_hash %s", entries, err, legacyEntryApproved)
	}
	if err := st.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain after append: %v", err)
	}
}

func TestVerifyAuditChainWithKey_HMACv2_AndConcurrentContract_RRB17(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := st.ProposeDecision(spi.GovernanceProposal{
		DecisionID: "dec-hmac-1", Title: "HMAC Test", BodyText: "Body", Proposer: "sess-1", ContentSHA256: "sha-1", CreatedAt: 1700000000,
	}); err != nil {
		t.Fatalf("ProposeDecision: %v", err)
	}

	key := []byte("sqlite-hmac-secret")
	tx, err := st.DB().Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := decisionlog.AppendAuditLogTxWithKey(tx, key, "dec-hmac-1", "approved", "lead", "verified", "sha-1", 1700000050); err != nil {
		_ = tx.Rollback()
		t.Fatalf("AppendAuditLogTxWithKey: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := st.VerifyAuditChain(); err == nil || !strings.Contains(err.Error(), "HMAC key") {
		t.Fatalf("expected missing HMAC key error, got %v", err)
	}
	if err := st.VerifyAuditChainWithKey([]byte("wrong-key")); err == nil {
		t.Fatal("expected wrong HMAC key failure")
	}
	status, err := st.AuditChainStatus(key)
	if err != nil || !status.Valid || status.Entries != 2 || !strings.HasPrefix(status.HeadHash, spi.AuditHMACPrefix) {
		t.Fatalf("AuditChainStatus = (%+v, %v)", status, err)
	}

	storetest.RunConcurrentAuditChainContract(t, func(t *testing.T) storetest.StoreBundle {
		t.Helper()
		fSt, err := Open(filepath.Join(t.TempDir(), "conc.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := fSt.Migrate(); err != nil {
			_ = fSt.Close()
			t.Fatalf("Migrate: %v", err)
		}
		return storetest.StoreBundle{Governance: fSt.Governance(), Close: fSt.Close}
	})
}
