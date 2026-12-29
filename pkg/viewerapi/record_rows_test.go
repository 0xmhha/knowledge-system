package viewerapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

// seedRecords stores n concepts, requirements, assertions and pending
// decisions. The first assertion is the oldest and the only drifted one.
func seedRecords(t *testing.T, n int) Config {
	t.Helper()
	st := memory.New()
	t.Cleanup(func() { _ = st.Close() })
	onto, gov := st.Ontology(), st.Governance()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		at := int64(1000 + i)
		concept, drift := fmt.Sprintf("concept-%d", i), "fresh"
		if i == 0 {
			drift = "suspect_drift"
		}
		must(onto.UpsertConcept(spi.OntologyConcept{ConceptID: concept, Name: concept, Kind: "entity", CreatedAt: at}))
		must(onto.UpsertRequirement(spi.OntologyRequirement{RequirementID: fmt.Sprintf("req-%d", i), Title: "title", CreatedAt: at}))
		must(onto.UpsertAssertion(spi.OntologyAssertion{
			AssertionID: fmt.Sprintf("assert-%d", i), ConceptID: concept, SymbolID: "go:example.com/mod:F",
			Predicate: "IMPLEMENTED_BY", DriftStatus: drift, CreatedAt: at,
		}))
		must(gov.ProposeDecision(spi.GovernanceProposal{DecisionID: fmt.Sprintf("dec-%d", i), Title: "title", CreatedAt: at}))
	}
	return Config{Ontology: onto, Governance: gov}
}

func TestRecordEndpoints_CountRowsBeyondTheLimit(t *testing.T) {
	const seeded = 600 // more than every default limit
	cfg := seedRecords(t, seeded)
	if err := cfg.Governance.ApprovePendingDecision("dec-7", "reviewer", "", 5000); err != nil {
		t.Fatalf("ApprovePendingDecision: %v", err)
	}

	tests := []struct {
		target       string
		key          string
		wantListed   int
		wantMatching int
	}{
		{"/api/v2/ontology/concepts", "concepts", 500, seeded},
		{"/api/v2/ontology/concepts?kind=process", "concepts", 0, 0},
		{"/api/v2/ontology/requirements?limit=3", "requirements", 3, seeded},
		{"/api/v2/ontology/assertions?limit=5000", "assertions", seeded, seeded},
		{"/api/v2/ontology/assertions?limit=2&symbol_id=go:example.com/mod:F", "assertions", 2, seeded},
		{"/api/v2/governance/pending?status=all", "decisions", 200, seeded},
		{"/api/v2/governance/pending", "decisions", 200, seeded - 1},
		{"/api/v2/governance/pending?status=approved", "decisions", 1, 1},
		{"/api/v2/governance/audit-log", "entries", 200, seeded + 1},
		{"/api/v2/governance/audit-log?decision_id=dec-7&limit=1", "entries", 1, 2},
	}
	srv, bare := newTestServer(t, cfg), newTestServer(t, Config{})
	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			listed, total, matching := getRecordCounts(t, srv, tc.target, tc.key)
			if listed != tc.wantListed || total != tc.wantListed || matching != tc.wantMatching {
				t.Errorf("listed %d, total %d, total_matching %d; want %d, %d, %d",
					listed, total, matching, tc.wantListed, tc.wantListed, tc.wantMatching)
			}
			if listed, total, matching := getRecordCounts(t, bare, tc.target, tc.key); listed+total+matching != 0 {
				t.Errorf("without a store: listed %d, total %d, total_matching %d; want zeros", listed, total, matching)
			}
		})
	}
}

// getRecordCounts returns the number of rows under key, "total" and
// "total_matching". A field that is missing fails the test.
func getRecordCounts(t *testing.T, srv *Server, target, key string) (listed, total, matching int) {
	t.Helper()
	var body map[string]json.RawMessage
	getJSON(t, srv, target, &body)
	var rows []json.RawMessage
	for field, dst := range map[string]any{key: &rows, "total": &total, "total_matching": &matching} {
		if err := json.Unmarshal(body[field], dst); err != nil {
			t.Fatalf("field %q of GET %s: %v", field, target, err)
		}
	}
	if rows == nil {
		t.Errorf("GET %s: %q is null, want an array", target, key)
	}
	return len(rows), total, matching
}

func TestOntologyDrift_CoversAllRecords(t *testing.T) {
	const seeded = 5001
	var got struct {
		DriftedAssertions []ontologyAssertionDTO `json:"drifted_assertions"`
		PendingDecisions  int                    `json:"pending_decisions"`
	}
	getJSON(t, newTestServer(t, seedRecords(t, seeded)), "/api/v2/ontology/drift", &got)
	if len(got.DriftedAssertions) != 1 || got.DriftedAssertions[0].AssertionID != "assert-0" {
		t.Errorf("drifted assertions = %+v, want the oldest one", got.DriftedAssertions)
	}
	if got.PendingDecisions != seeded {
		t.Errorf("pending decisions = %d, want %d", got.PendingDecisions, seeded)
	}
}

var errStoreGone = errors.New("store is gone")

type failingOntologyStore struct{ spi.OntologyStore }

func (failingOntologyStore) ListConcepts(string, int) ([]spi.OntologyConcept, error) {
	return nil, errStoreGone
}

func (failingOntologyStore) ListRequirements(string, int) ([]spi.OntologyRequirement, error) {
	return nil, errStoreGone
}

func (failingOntologyStore) ListAssertions(string, int) ([]spi.OntologyAssertion, error) {
	return nil, errStoreGone
}

type failingGovernanceStore struct{ spi.GovernanceStore }

func (failingGovernanceStore) ListPendingDecisions(string, int) ([]spi.GovernanceProposal, error) {
	return nil, errStoreGone
}

// ListAuditLog fails for a single decision only when the whole log is readable.
func (f failingGovernanceStore) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	if f.GovernanceStore != nil && decisionID == "" {
		return f.GovernanceStore.ListAuditLog(decisionID, limit)
	}
	return nil, errStoreGone
}

func TestRecordEndpoints_StoreFailure(t *testing.T) {
	readableLog := failingGovernanceStore{seedRecords(t, 1).Governance}
	tests := []struct {
		target     string
		governance spi.GovernanceStore
	}{
		{target: "/api/v2/ontology/concepts"},
		{target: "/api/v2/ontology/requirements"},
		{target: "/api/v2/ontology/assertions"},
		{target: "/api/v2/ontology/drift"},
		{target: "/api/v2/governance/pending", governance: failingGovernanceStore{}},
		{target: "/api/v2/governance/audit-log", governance: failingGovernanceStore{}},
		{target: "/api/v2/governance/audit-log?decision_id=dec-0", governance: readableLog},
	}
	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			srv := newTestServer(t, Config{Ontology: failingOntologyStore{}, Governance: tc.governance})
			if rec := doViewerReq(t, srv, http.MethodGet, tc.target, nil); rec.Code != http.StatusInternalServerError {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
			}
		})
	}
}
