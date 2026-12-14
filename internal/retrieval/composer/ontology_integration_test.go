package composer_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

type countingOntologyStore struct {
	spi.OntologyStore
	listAllTermsCalls   atomic.Int64
	listAssertionsCalls atomic.Int64
	findTermsCalls      atomic.Int64
}

func (c *countingOntologyStore) ListAllTerms() ([]spi.OntologyTerm, error) {
	c.listAllTermsCalls.Add(1)
	return c.OntologyStore.ListAllTerms()
}

func (c *countingOntologyStore) ListAssertions(status string, limit int) ([]spi.OntologyAssertion, error) {
	c.listAssertionsCalls.Add(1)
	return c.OntologyStore.ListAssertions(status, limit)
}

func (c *countingOntologyStore) FindTerms(normalizedQuery string) ([]spi.OntologyTerm, error) {
	c.findTermsCalls.Add(1)
	return c.OntologyStore.FindTerms(normalizedQuery)
}

func setupOntologyComposerFixture(t *testing.T) (*sqlite.Store, *vector.Bridge, string, string) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	vg, err := st.BeginViewGen(0, "ont-composer-sha", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	feeSrc := `package pay

// ValidateTxFee checks fee floor and cap invariants.
func ValidateTxFee(fee uint64, maxFee uint64) bool {
	if fee == 0 || fee > maxFee {
		return false
	}
	return true
}
`
	healthSrc := `package pay

func HandleHealth() string {
	return "ok"
}
`
	fFee := identity.FileID(vg, "pkg/pay/fee.go")
	fHealth := identity.FileID(vg, "pkg/pay/health.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fFee, ViewGen: vg, FilePath: "pkg/pay/fee.go", Language: "go", Layer: model.LayerProduction, Content: []byte(feeSrc)},
		{FileID: fHealth, ViewGen: vg, FilePath: "pkg/pay/health.go", Language: "go", Layer: model.LayerProduction, Content: []byte(healthSrc)},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	symFee := "go:example.com/pay:ValidateTxFee"
	symHealth := "go:example.com/pay:HandleHealth"
	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK: identity.SymPK(symFee), ViewGen: vg, SymbolID: symFee,
			Language: "go", Kind: "callable", LangKind: "Function",
			Name: "ValidateTxFee", SimpleName: "ValidateTxFee", QualifiedName: "pay.ValidateTxFee",
			FileID: fFee, StartLine: 4, EndLine: 9, Layer: model.LayerProduction,
			Authority: 0.75, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(symHealth), ViewGen: vg, SymbolID: symHealth,
			Language: "go", Kind: "callable", LangKind: "Function",
			Name: "HandleHealth", SimpleName: "HandleHealth", QualifiedName: "pay.HandleHealth",
			FileID: fHealth, StartLine: 3, EndLine: 5, Layer: model.LayerProduction,
			Authority: 0.90, Provenance: model.TierCompilerVerified,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(64))
	return st, br, symFee, symHealth
}

func TestComposer_EmptyOntologyZeroOverheadFastPath(t *testing.T) {
	ctx := context.Background()
	st, br, _, _ := setupOntologyComposerFixture(t)

	// Seed only Core 20 concepts (zero domain terms, zero assertions).
	if err := ontology.SeedCoreConcepts(st); err != nil {
		t.Fatalf("SeedCoreConcepts: %v", err)
	}

	counter := &countingOntologyStore{OntologyStore: st.Ontology()}
	eng, err := composer.NewEngine(st, br, composer.Options{
		DefaultBudgetTokens: 2048,
		Ontology:            counter,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Warm baseline engine with a disabled ontology store.
	disabledStore := &countingOntologyStore{OntologyStore: emptyOntologyStoreStub{}}
	baselineEng, err := composer.NewEngine(st, br, composer.Options{
		DefaultBudgetTokens: 2048,
		Ontology:            disabledStore,
	})
	if err != nil {
		t.Fatalf("NewEngine(baseline): %v", err)
	}

	baseRes, err := baselineEng.ComposeContext(ctx, composer.ContextRequest{Query: "ValidateTxFee"})
	if err != nil {
		t.Fatalf("baseline ComposeContext: %v", err)
	}

	// Query 1 triggers the one-time fast-path probe; subsequent queries do 0 ontology store calls.
	firstRes, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "ValidateTxFee"})
	if err != nil {
		t.Fatalf("first ComposeContext: %v", err)
	}
	if firstRes.CKX1 != baseRes.CKX1 {
		t.Fatalf("empty ontology altered CKX1 output:\ngot:\n%s\nwant:\n%s", firstRes.CKX1, baseRes.CKX1)
	}
	if len(firstRes.OntologyHits) != 0 {
		t.Fatalf("expected 0 OntologyHits on empty ontology DB, got %+v", firstRes.OntologyHits)
	}
	if strings.Contains(firstRes.CKX1, "section=ontology") || strings.Contains(firstRes.CKX1, "@ontology") {
		t.Fatalf("unexpected ontology section in empty DB CKX1:\n%s", firstRes.CKX1)
	}

	callsAfterFirstTerms := counter.listAllTermsCalls.Load()
	callsAfterFirstAsserts := counter.listAssertionsCalls.Load()
	if callsAfterFirstTerms != 1 || callsAfterFirstAsserts != 0 {
		t.Fatalf("expected (terms=1, assertions=0) after first probe on empty terms, got (%d, %d)",
			callsAfterFirstTerms, callsAfterFirstAsserts)
	}

	// Next 50 queries must perform ZERO ontology store queries and emit identical CKX1.
	for i := 0; i < 50; i++ {
		res, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "HandleHealth"})
		if err != nil {
			t.Fatalf("ComposeContext #%d: %v", i, err)
		}
		if len(res.OntologyHits) != 0 {
			t.Fatalf("iter %d unexpectedly emitted OntologyHits", i)
		}
		loc, err := eng.Locate(ctx, composer.LocateRequest{Query: "nonexistent korean query 테스트"})
		if err != nil {
			t.Fatalf("Locate #%d: %v", i, err)
		}
		if len(loc.OntologyHits) != 0 {
			t.Fatalf("Locate iter %d unexpectedly emitted OntologyHits", i)
		}
	}

	if got := counter.listAllTermsCalls.Load(); got != callsAfterFirstTerms {
		t.Fatalf("fast-path violated: ListAllTerms called %d times, want %d", got, callsAfterFirstTerms)
	}
	if got := counter.listAssertionsCalls.Load(); got != 0 {
		t.Fatalf("fast-path violated: ListAssertions called %d times, want 0", got)
	}
	if got := counter.findTermsCalls.Load(); got != 0 {
		t.Fatalf("fast-path violated: FindTerms called %d times, want 0", got)
	}
}

func TestComposer_OntologyKoreanAndEnglishExpansion_TS17_TS28C(t *testing.T) {
	ctx := context.Background()
	st, br, symFee, symHealth := setupOntologyComposerFixture(t)

	pack := ontology.Pack{
		PackID:  "pay-domain",
		Version: "1.0.0",
		Concepts: []ontology.Concept{
			{
				ID:         "tx-fee-validation",
				Name:       "Transaction Fee Validation",
				Kind:       "rule",
				Status:     ontology.StatusVerified,
				ReviewedBy: "domain-architect",
				Terms: []ontology.Term{
					{ID: "term-fee-ko", Lang: "ko", Value: "트랜잭션 수수료 검증", Preferred: true},
					{ID: "term-fee-en", Lang: "en", Value: "transaction fee validation", Preferred: true},
				},
			},
			{
				ID:         "unverified-draft",
				Name:       "Unverified Draft Concept",
				Kind:       "rule",
				Status:     ontology.StatusProposed,
				ReviewedBy: "",
				Terms: []ontology.Term{
					{ID: "term-unverified-ko", Lang: "ko", Value: "미검증 헬스체크", Preferred: true},
				},
			},
		},
		EvidenceSpans: []ontology.EvidenceSpan{
			{
				ID:        "ev-fee-01",
				Kind:      "code",
				Path:      "pkg/pay/fee.go",
				StartLine: 4,
				EndLine:   9,
				SymbolID:  symFee,
			},
		},
		Assertions: []ontology.Assertion{
			{
				ID:         "assert-fee-impl",
				ConceptID:  "tx-fee-validation",
				SymbolID:   symFee,
				Predicate:  ontology.PredicateImplementedBy,
				Confidence: 0.98,
				Provenance: "human_verified",
				Evidence:   "ValidateTxFee enforces min/max fee bounds",
				EvidenceID: "ev-fee-01",
				Status:     ontology.StatusVerified,
				ReviewedBy: "domain-architect",
			},
			{
				ID:         "assert-unverified-prop",
				ConceptID:  "unverified-draft",
				SymbolID:   symHealth,
				Predicate:  ontology.PredicateImplementedBy,
				Confidence: 0.99,
				Provenance: "llm_proposed_quarantined",
				Evidence:   "unverified assertion must never boost",
				Status:     ontology.StatusProposed,
			},
		},
	}

	if _, err := ontology.MergePackWithOptions(ctx, st, &pack, ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("MergePackWithOptions: %v", err)
	}

	// Auto-detects spi.OntologyStore from *sqlite.Store when Options.Ontology is omitted.
	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2048})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Warm-up call initializes cache + ontology resolver.
	koRes, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "트랜잭션 수수료 검증"})
	if err != nil {
		t.Fatalf("ComposeContext(ko): %v", err)
	}
	if koRes.Abstained {
		t.Fatalf("expected Korean domain query not to abstain, unknowns=%v", koRes.Unknowns)
	}
	if len(koRes.CoreSymbols) == 0 || koRes.CoreSymbols[0].SymbolID != symFee {
		t.Fatalf("expected Hit@1 symbol %q for Korean domain query, got %+v", symFee, koRes.CoreSymbols)
	}
	if len(koRes.OntologyHits) == 0 {
		t.Fatal("expected OntologyHits in ContextResult")
	}
	if koRes.OntologyHits[0].ConceptID != "tx-fee-validation" ||
		koRes.OntologyHits[0].Relation != ontology.PredicateImplementedBy ||
		koRes.OntologyHits[0].Target != symFee ||
		!strings.Contains(koRes.OntologyHits[0].Evidence, "pkg/pay/fee.go:4-9") {
		t.Fatalf("unexpected OntologyHit[0]: %+v", koRes.OntologyHits[0])
	}

	// Decode CKX1 card and verify the ontology section round-trips cleanly.
	doc, err := wire.Decode(koRes.CKX1)
	if err != nil {
		t.Fatalf("wire.Decode(koRes.CKX1): %v\nraw:\n%s", err, koRes.CKX1)
	}
	var foundOntSec bool
	for _, sec := range doc.Sections {
		if sec.Name == "ontology" {
			foundOntSec = true
			wantFields := []string{"concept_id", "term", "relation", "target", "evidence"}
			if len(sec.Fields) != len(wantFields) {
				t.Fatalf("ontology section fields = %v, want %v", sec.Fields, wantFields)
			}
			for i, wf := range wantFields {
				if sec.Fields[i] != wf {
					t.Fatalf("ontology section field[%d] = %q, want %q", i, sec.Fields[i], wf)
				}
			}
			if len(sec.Rows) == 0 || sec.Rows[0][0] != "tx-fee-validation" || sec.Rows[0][3] != symFee {
				t.Fatalf("unexpected ontology section rows: %+v", sec.Rows)
			}
		}
	}
	if !foundOntSec {
		t.Fatalf("expected ontology section in CKX1 document:\n%s", koRes.CKX1)
	}

	// English domain query also resolves ValidateTxFee at Hit@1.
	enRes, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "transaction fee validation"})
	if err != nil {
		t.Fatalf("ComposeContext(en): %v", err)
	}
	if len(enRes.CoreSymbols) == 0 || enRes.CoreSymbols[0].SymbolID != symFee {
		t.Fatalf("expected Hit@1 symbol %q for English domain query, got %+v", symFee, enRes.CoreSymbols)
	}

	// Locate also boosts and surfaces the ontology section.
	locRes, err := eng.Locate(ctx, composer.LocateRequest{Query: "트랜잭션 수수료 검증"})
	if err != nil {
		t.Fatalf("Locate(ko): %v", err)
	}
	if len(locRes.Matches) == 0 || locRes.Matches[0].Symbol.SymbolID != symFee {
		t.Fatalf("expected Locate Hit@1 symbol %q, got %+v", symFee, locRes.Matches)
	}
	if len(locRes.OntologyHits) == 0 {
		t.Fatal("expected OntologyHits on LocateResult")
	}

	// Unverified/proposed assertions must NEVER activate or emit ontology hits.
	unverifiedRes, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "미검증 헬스체크"})
	if err != nil {
		t.Fatalf("ComposeContext(unverified): %v", err)
	}
	if len(unverifiedRes.OntologyHits) != 0 {
		t.Fatalf("proposed ontology assertion leaked into ComposeContext: %+v", unverifiedRes.OntologyHits)
	}

	// TS-28C: Warm latency <= ontologyWarmSLA (15ms non-race, 150ms under -race).
	start := time.Now()
	const runs = 20
	for i := 0; i < runs; i++ {
		if _, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "트랜잭션 수수료 검증"}); err != nil {
			t.Fatalf("warm ComposeContext %d: %v", i, err)
		}
	}
	avg := time.Since(start) / runs
	if avg > ontologyWarmSLA {
		t.Fatalf("TS-28C SLA exceeded: warm ComposeContext with ontology avg=%v (want <= %v)", avg, ontologyWarmSLA)
	}
}

type emptyOntologyStoreStub struct{}

func (emptyOntologyStoreStub) UpsertConcept(spi.OntologyConcept) error { return nil }
func (emptyOntologyStoreStub) GetConcept(string) (spi.OntologyConcept, bool, error) {
	return spi.OntologyConcept{}, false, nil
}
func (emptyOntologyStoreStub) ListConcepts(string, int) ([]spi.OntologyConcept, error) {
	return nil, nil
}
func (emptyOntologyStoreStub) UpsertTerm(spi.OntologyTerm) error { return nil }
func (emptyOntologyStoreStub) ListTermsForConcept(string) ([]spi.OntologyTerm, error) {
	return nil, nil
}
func (emptyOntologyStoreStub) FindTerms(string) ([]spi.OntologyTerm, error)    { return nil, nil }
func (emptyOntologyStoreStub) ListAllTerms() ([]spi.OntologyTerm, error)       { return nil, nil }
func (emptyOntologyStoreStub) UpsertRequirement(spi.OntologyRequirement) error { return nil }
func (emptyOntologyStoreStub) ListRequirements(string, int) ([]spi.OntologyRequirement, error) {
	return nil, nil
}
func (emptyOntologyStoreStub) UpsertEvidenceSpan(spi.OntologyEvidenceSpan) error { return nil }
func (emptyOntologyStoreStub) GetEvidenceSpan(string) (spi.OntologyEvidenceSpan, bool, error) {
	return spi.OntologyEvidenceSpan{}, false, nil
}
func (emptyOntologyStoreStub) UpsertAssertion(spi.OntologyAssertion) error { return nil }
func (emptyOntologyStoreStub) ListAssertionsForSymbol(string) ([]spi.OntologyAssertion, error) {
	return nil, nil
}
func (emptyOntologyStoreStub) ListAssertions(string, int) ([]spi.OntologyAssertion, error) {
	return nil, nil
}
func (emptyOntologyStoreStub) UpdateAssertionStatus(string, string, string) error { return nil }
func (emptyOntologyStoreStub) MarkAssertionDriftBySymbol(string, string) (int64, error) {
	return 0, nil
}
func (emptyOntologyStoreStub) Close() error { return nil }
