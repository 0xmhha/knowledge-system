package memory

import (
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestStore_GetAssertion(t *testing.T) {
	st := New()
	defer func() { _ = st.Close() }()

	if err := st.UpsertConcept(spi.OntologyConcept{
		ConceptID: "conc:auth",
		Name:      "Auth Guard",
		Kind:      "rule",
		Status:    "verified",
	}); err != nil {
		t.Fatalf("UpsertConcept: %v", err)
	}
	want := spi.OntologyAssertion{
		AssertionID: "assert:auth:1",
		ConceptID:   "conc:auth",
		SymbolID:    "go:example.com/auth:Check",
		Predicate:   "IMPLEMENTED_BY",
		Confidence:  0.98,
		Status:      "verified",
		ReviewedBy:  "security-lead",
	}
	if err := st.UpsertAssertion(want); err != nil {
		t.Fatalf("UpsertAssertion: %v", err)
	}

	got, ok, err := st.GetAssertion("assert:auth:1")
	if err != nil || !ok {
		t.Fatalf("GetAssertion found = (%+v, %v, %v)", got, ok, err)
	}
	if got.AssertionID != want.AssertionID || got.Status != "verified" || got.SymbolID != want.SymbolID {
		t.Fatalf("GetAssertion mismatch: got=%+v want=%+v", got, want)
	}

	if _, ok, err := st.GetAssertion("assert:missing"); err != nil || ok {
		t.Fatalf("GetAssertion(missing) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := st.GetAssertion("   "); err != nil || ok {
		t.Fatalf("GetAssertion(blank) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}
