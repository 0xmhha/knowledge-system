package viewerapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

// getJSON decodes the response of a successful GET into dst.
func getJSON(t *testing.T, h http.Handler, target string, dst any) {
	t.Helper()
	rec := doViewerReq(t, h, http.MethodGet, target, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", target, rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode GET %s: %v", target, err)
	}
}

func newTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// unchainedGovStore is a log whose entries predate the hash chain, which
// verification skips without an error.
type unchainedGovStore struct {
	spi.GovernanceStore
}

func (unchainedGovStore) ListAuditLog(string, int) ([]spi.GovernanceAuditEntry, error) {
	return []spi.GovernanceAuditEntry{{AuditID: 1, DecisionID: "dec-old", Action: "staged"}}, nil
}

func (unchainedGovStore) VerifyAuditChain() error { return nil }

func TestGovernanceAuditLog_ChainStatus(t *testing.T) {
	const path = "/api/v2/governance/audit-log"
	fix := seedSQLiteFixture(t) // two staged proposals and one approval
	empty := memory.New()
	t.Cleanup(func() { _ = empty.Close() })

	broken := seedSQLiteFixture(t)
	if _, err := broken.sqliteDB.DB().Exec(`DROP TRIGGER trg_decision_audit_no_update;
		UPDATE decision_audit_log SET actor = 'someone-else' WHERE audit_id = 2`); err != nil {
		t.Fatalf("tamper with the audit log: %v", err)
	}

	tests := []struct {
		name        string
		governance  spi.GovernanceStore
		target      string
		wantStatus  auditChainStatus
		wantValid   bool
		wantChained int
		wantListed  int
		wantError   bool
	}{
		{name: "no governance store", target: path, wantStatus: auditChainUnavailable, wantError: true},
		{name: "no entries", governance: empty.Governance(), target: path, wantStatus: auditChainEmpty, wantValid: true},
		{name: "only entries without hashes", governance: unchainedGovStore{}, target: path, wantStatus: auditChainEmpty, wantValid: true, wantListed: 1},
		{name: "verified", governance: fix.governance, target: path, wantStatus: auditChainVerified, wantValid: true, wantChained: 3, wantListed: 3},
		{name: "limit does not change the count", governance: fix.governance, target: path + "?limit=1", wantStatus: auditChainVerified, wantValid: true, wantChained: 3, wantListed: 1},
		{name: "filter does not make the chain empty", governance: fix.governance, target: path + "?decision_id=unknown", wantStatus: auditChainVerified, wantValid: true, wantChained: 3},
		{name: "broken chain", governance: broken.governance, target: path, wantStatus: auditChainInvalid, wantListed: 3, wantError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got governanceAuditLogDTO
			getJSON(t, newTestServer(t, Config{Governance: tc.governance}), tc.target, &got)
			if got.ChainStatus != tc.wantStatus || got.ChainValid != tc.wantValid || got.ChainEntries != tc.wantChained {
				t.Errorf("chain = (%q, valid %v, %d entries), want (%q, valid %v, %d entries)",
					got.ChainStatus, got.ChainValid, got.ChainEntries, tc.wantStatus, tc.wantValid, tc.wantChained)
			}
			if got.Entries == nil || len(got.Entries) != tc.wantListed || got.Total != tc.wantListed {
				t.Errorf("listed %d entries (nil %v, total %d), want %d", len(got.Entries), got.Entries == nil, got.Total, tc.wantListed)
			}
			if (got.ChainError != "") != tc.wantError {
				t.Errorf("chain_error = %q, want one: %v", got.ChainError, tc.wantError)
			}
		})
	}
}
