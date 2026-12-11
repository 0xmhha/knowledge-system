package ontology_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func verifiedAssertion(id, concept, symbol, object, pred string) spi.OntologyAssertion {
	return spi.OntologyAssertion{
		AssertionID: id,
		ConceptID:   concept,
		SymbolID:    symbol,
		ObjectID:    object,
		Predicate:   pred,
		Evidence:    "  evidence " + id + "  ",
		Status:      string(ontology.StatusVerified),
	}
}

func TestRankAnchors(t *testing.T) {
	koTerm := ontology.MatchedTerm{ConceptID: "fee", Lang: "ko", Value: " 수수료 검증 ", Score: 1.0}
	enTerm := ontology.MatchedTerm{ConceptID: "fee", Lang: "en", Value: "fee check", Score: 0.9}

	manyAbout := make([]spi.OntologyAssertion, 0, 12)
	for i := range 12 {
		manyAbout = append(manyAbout, verifiedAssertion(fmt.Sprintf("a%02d", i), "fee", "", fmt.Sprintf("doc:%02d", i), ontology.PredicateAbout))
	}

	cases := []struct {
		name       string
		exp        ontology.Expansion
		opts       ontology.RankOptions
		wantEmpty  bool
		wantBoosts map[string]float64
		wantHits   []ontology.AnchorHit
		wantLen    int
	}{
		{
			name:      "no verified assertions",
			exp:       ontology.Expansion{MatchedTerms: []ontology.MatchedTerm{koTerm}},
			wantEmpty: true,
		},
		{
			name: "implemented_by uses best term and boost formula",
			exp: ontology.Expansion{
				MatchedTerms:       []ontology.MatchedTerm{enTerm, koTerm},
				VerifiedAssertions: []spi.OntologyAssertion{verifiedAssertion("a1", "fee", "go:pay:Validate", "", "implemented_by")},
			},
			wantBoosts: map[string]float64{"go:pay:Validate": 1.25 + 0.30*1.0},
			wantHits: []ontology.AnchorHit{{
				ConceptID: "fee", Term: "ko:수수료 검증", Relation: ontology.PredicateImplementedBy,
				Target: "go:pay:Validate", Evidence: "evidence a1",
			}},
		},
		{
			name: "other predicate on object target with fallback term score",
			exp: ontology.Expansion{
				VerifiedAssertions: []spi.OntologyAssertion{verifiedAssertion("a1", "fee", "", " doc:adr ", ontology.PredicateSupports)},
			},
			wantBoosts: map[string]float64{"doc:adr": 0.65 * 0.85},
			wantHits: []ontology.AnchorHit{{
				ConceptID: "fee", Relation: ontology.PredicateSupports, Target: "doc:adr", Evidence: "evidence a1",
			}},
		},
		{
			name: "strongest boost per target wins and duplicates collapse",
			exp: ontology.Expansion{
				MatchedTerms: []ontology.MatchedTerm{koTerm},
				VerifiedAssertions: []spi.OntologyAssertion{
					verifiedAssertion("a1", "fee", "sym", "", ontology.PredicateTestedBy),
					verifiedAssertion("a2", "fee", "sym", "", ontology.PredicateImplementedBy),
					verifiedAssertion("a3", "fee", "sym", "", ontology.PredicateImplementedBy),
				},
			},
			wantBoosts: map[string]float64{"sym": 1.25 + 0.30*1.0},
			wantHits: []ontology.AnchorHit{
				{ConceptID: "fee", Term: "ko:수수료 검증", Relation: ontology.PredicateTestedBy, Target: "sym", Evidence: "evidence a1"},
				{ConceptID: "fee", Term: "ko:수수료 검증", Relation: ontology.PredicateImplementedBy, Target: "sym", Evidence: "evidence a2"},
			},
		},
		{
			name: "targetless and unverified assertions never boost",
			exp: ontology.Expansion{
				MatchedTerms: []ontology.MatchedTerm{koTerm},
				VerifiedAssertions: []spi.OntologyAssertion{
					verifiedAssertion("a1", "fee", " ", " ", ontology.PredicateImplementedBy),
					{AssertionID: "a2", ConceptID: "fee", SymbolID: "decoy", Predicate: ontology.PredicateImplementedBy, Status: string(ontology.StatusProposed)},
					{AssertionID: "a3", ConceptID: "fee", SymbolID: "decoy", Predicate: ontology.PredicateImplementedBy, Status: string(ontology.StatusRejected)},
				},
			},
			wantEmpty: true,
		},
		{
			name:    "default cap keeps eight hits but boosts every target",
			exp:     ontology.Expansion{VerifiedAssertions: manyAbout},
			wantLen: ontology.DefaultMaxAnchorHits,
		},
		{
			name:    "explicit cap and evidence func",
			exp:     ontology.Expansion{VerifiedAssertions: manyAbout},
			opts:    ontology.RankOptions{MaxHits: 3, Evidence: func(a spi.OntologyAssertion) string { return "ev:" + a.AssertionID }},
			wantLen: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ontology.RankAnchors(tc.exp, tc.opts)
			if got.Empty() != tc.wantEmpty {
				t.Fatalf("Empty() = %v, want %v (got %+v)", got.Empty(), tc.wantEmpty, got)
			}
			if tc.wantEmpty {
				return
			}
			if tc.wantBoosts != nil && !reflect.DeepEqual(got.Boosts, tc.wantBoosts) {
				t.Fatalf("Boosts = %v, want %v", got.Boosts, tc.wantBoosts)
			}
			if tc.wantHits != nil && !reflect.DeepEqual(got.Hits, tc.wantHits) {
				t.Fatalf("Hits = %+v, want %+v", got.Hits, tc.wantHits)
			}
			if tc.wantLen > 0 {
				if len(got.Hits) != tc.wantLen {
					t.Fatalf("len(Hits) = %d, want %d", len(got.Hits), tc.wantLen)
				}
				if len(got.Boosts) != len(tc.exp.VerifiedAssertions) {
					t.Fatalf("len(Boosts) = %d, want %d (boosts are not capped)", len(got.Boosts), len(tc.exp.VerifiedAssertions))
				}
				for i, h := range got.Hits {
					if want := tc.exp.VerifiedAssertions[i].ObjectID; h.Target != want {
						t.Fatalf("Hits[%d].Target = %q, want %q (expansion order)", i, h.Target, want)
					}
					if tc.opts.Evidence != nil && !strings.HasPrefix(h.Evidence, "ev:") {
						t.Fatalf("Hits[%d].Evidence = %q, want custom evidence", i, h.Evidence)
					}
				}
			}
		})
	}
}

// legacyRankAnchors is a frozen copy of the ranking the MCP composer ran
// inline before RankAnchors existed, with its literal coefficients. It must
// never change: TestRankAnchors_MatchesLegacyComposer uses it to prove the
// shared implementation reproduces the old output exactly.
func legacyRankAnchors(exp ontology.Expansion, evidence func(spi.OntologyAssertion) string) ([]ontology.AnchorHit, map[string]float64) {
	if len(exp.VerifiedAssertions) == 0 {
		return nil, nil
	}
	bestTermByConcept := make(map[string]ontology.MatchedTerm, len(exp.Concepts))
	for _, mt := range exp.MatchedTerms {
		prev, exists := bestTermByConcept[mt.ConceptID]
		if !exists || mt.Score > prev.Score {
			bestTermByConcept[mt.ConceptID] = mt
		}
	}
	hits := make([]ontology.AnchorHit, 0, min(8, len(exp.VerifiedAssertions)))
	boostBySym := make(map[string]float64, len(exp.VerifiedAssertions))
	seenHit := make(map[string]struct{}, len(exp.VerifiedAssertions))
	for _, a := range exp.VerifiedAssertions {
		target := strings.TrimSpace(a.SymbolID)
		if target == "" {
			target = strings.TrimSpace(a.ObjectID)
		}
		if target == "" {
			continue
		}
		pred, _ := ontology.NormalizePredicate(a.Predicate)
		if pred == "" {
			pred = strings.ToUpper(strings.TrimSpace(a.Predicate))
		}
		mt := bestTermByConcept[a.ConceptID]
		termScore := mt.Score
		if termScore <= 0 {
			termScore = 0.85
		}
		boost := 0.65 * termScore
		if pred == ontology.PredicateImplementedBy {
			boost = 1.25 + 0.30*termScore
		}
		if boost > boostBySym[target] {
			boostBySym[target] = boost
		}
		if len(hits) >= 8 {
			continue
		}
		dedupKey := a.ConceptID + "|" + pred + "|" + target
		if _, dup := seenHit[dedupKey]; dup {
			continue
		}
		seenHit[dedupKey] = struct{}{}
		termLabel := strings.TrimSpace(mt.Value)
		if mt.Lang != "" && termLabel != "" {
			termLabel = mt.Lang + ":" + termLabel
		}
		hits = append(hits, ontology.AnchorHit{
			ConceptID: a.ConceptID,
			Term:      termLabel,
			Relation:  pred,
			Target:    target,
			Evidence:  evidence(a),
		})
	}
	if len(hits) == 0 && len(boostBySym) == 0 {
		return nil, nil
	}
	return hits, boostBySym
}

func randomExpansion(rng *rand.Rand) ontology.Expansion {
	concepts := []string{"c0", "c1", "c2", "c3"}
	preds := []string{
		ontology.PredicateImplementedBy, " implemented_by ", ontology.PredicateTestedBy,
		ontology.PredicateSupports, ontology.PredicateAbout, ontology.PredicateCheckedBy,
		ontology.PredicateConstrains, ontology.PredicateContradicts, "custom", " ",
	}
	ids := []string{"", " ", "sym:a", "sym:b", " sym:c ", "obj:d"}
	termScores := []float64{-0.2, 0, 0.5, 0.72, 0.84, 0.9, 0.94, 1.0, 1.02}

	var exp ontology.Expansion
	for range rng.IntN(6) {
		exp.MatchedTerms = append(exp.MatchedTerms, ontology.MatchedTerm{
			ConceptID: concepts[rng.IntN(len(concepts))],
			Lang:      []string{"", "ko", "en"}[rng.IntN(3)],
			Value:     []string{"", " 수수료 ", "fee floor"}[rng.IntN(3)],
			Score:     termScores[rng.IntN(len(termScores))],
		})
	}
	for i := range rng.IntN(16) {
		exp.VerifiedAssertions = append(exp.VerifiedAssertions, spi.OntologyAssertion{
			AssertionID: fmt.Sprintf("a%02d", i),
			ConceptID:   concepts[rng.IntN(len(concepts))],
			SymbolID:    ids[rng.IntN(len(ids))],
			ObjectID:    ids[rng.IntN(len(ids))],
			Predicate:   preds[rng.IntN(len(preds))],
			Evidence:    fmt.Sprintf("ev %d", i),
			Status:      string(ontology.StatusVerified),
		})
	}
	return exp
}

func TestRankAnchors_MatchesLegacyComposer(t *testing.T) {
	const iterations = 5000
	rng := rand.New(rand.NewPCG(0x5eed, 0xc0ffee))
	evidence := func(a spi.OntologyAssertion) string { return a.AssertionID + "|" + a.Evidence }

	for i := range iterations {
		exp := randomExpansion(rng)
		wantHits, wantBoosts := legacyRankAnchors(exp, evidence)
		got := ontology.RankAnchors(exp, ontology.RankOptions{MaxHits: 8, Evidence: evidence})

		if (wantHits == nil && wantBoosts == nil) != got.Empty() {
			t.Fatalf("iteration %d: Empty() = %v, legacy hits=%v boosts=%v", i, got.Empty(), wantHits, wantBoosts)
		}
		if got.Empty() {
			continue
		}
		if !reflect.DeepEqual(got.Hits, wantHits) {
			t.Fatalf("iteration %d: Hits differ\ngot:  %+v\nwant: %+v", i, got.Hits, wantHits)
		}
		if !reflect.DeepEqual(got.Boosts, wantBoosts) {
			t.Fatalf("iteration %d: Boosts differ\ngot:  %v\nwant: %v", i, got.Boosts, wantBoosts)
		}
	}
}

type spanStore struct {
	spi.OntologyStore
	spans map[string]spi.OntologyEvidenceSpan
	err   error
}

func (s spanStore) GetEvidenceSpan(id string) (spi.OntologyEvidenceSpan, bool, error) {
	if s.err != nil {
		return spi.OntologyEvidenceSpan{}, false, s.err
	}
	sp, ok := s.spans[id]
	return sp, ok, nil
}

func TestStoreEvidence(t *testing.T) {
	spans := map[string]spi.OntologyEvidenceSpan{
		"ev-1":       {EvidenceID: "ev-1", Path: "pkg/pay/fee.go", StartLine: 4, EndLine: 9},
		"ev-no-path": {EvidenceID: "ev-no-path"},
	}
	ok := spanStore{spans: spans}
	failing := spanStore{err: errors.New("boom")}

	cases := []struct {
		name  string
		store spi.OntologyStore
		a     spi.OntologyAssertion
		want  string
	}{
		{name: "nil store keeps trimmed text", store: nil, a: spi.OntologyAssertion{Evidence: " text ", EvidenceID: "ev-1"}, want: "text"},
		{name: "no evidence id", store: ok, a: spi.OntologyAssertion{Evidence: "text"}, want: "text"},
		{name: "span only", store: ok, a: spi.OntologyAssertion{EvidenceID: "ev-1"}, want: "pkg/pay/fee.go:4-9"},
		{name: "span prefixes text", store: ok, a: spi.OntologyAssertion{Evidence: "bounds", EvidenceID: " ev-1 "}, want: "pkg/pay/fee.go:4-9 | bounds"},
		{name: "text already names path", store: ok, a: spi.OntologyAssertion{Evidence: "see pkg/pay/fee.go", EvidenceID: "ev-1"}, want: "see pkg/pay/fee.go"},
		{name: "unknown span", store: ok, a: spi.OntologyAssertion{Evidence: "text", EvidenceID: "missing"}, want: "text"},
		{name: "span without path", store: ok, a: spi.OntologyAssertion{Evidence: "text", EvidenceID: "ev-no-path"}, want: "text"},
		{name: "store error falls back", store: failing, a: spi.OntologyAssertion{Evidence: "text", EvidenceID: "ev-1"}, want: "text"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ontology.StoreEvidence(tc.store)(tc.a); got != tc.want {
				t.Fatalf("StoreEvidence = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAnchorSection(t *testing.T) {
	sec := ontology.AnchorSection([]ontology.AnchorHit{
		{ConceptID: "fee", Term: "ko:수수료", Relation: "IMPLEMENTED_BY", Target: "sym", Evidence: "ev"},
	})
	if ontology.AnchorSectionName != "ontology" || sec.Name != ontology.AnchorSectionName {
		t.Fatalf("section name = %q (AnchorSectionName %q), want %q", sec.Name, ontology.AnchorSectionName, "ontology")
	}
	wantFields := []string{"concept_id", "term", "relation", "target", "evidence"}
	if !reflect.DeepEqual(sec.Fields, wantFields) {
		t.Fatalf("fields = %v, want %v", sec.Fields, wantFields)
	}
	wantRows := [][]string{{"fee", "ko:수수료", "IMPLEMENTED_BY", "sym", "ev"}}
	if !reflect.DeepEqual(sec.Rows, wantRows) {
		t.Fatalf("rows = %v, want %v", sec.Rows, wantRows)
	}
}

type probeCountingStore struct {
	spi.OntologyStore
	terms      atomic.Int64
	assertions atomic.Int64
	termsErr   error
}

func (p *probeCountingStore) ListAllTerms() ([]spi.OntologyTerm, error) {
	p.terms.Add(1)
	if p.termsErr != nil {
		return nil, p.termsErr
	}
	return p.OntologyStore.ListAllTerms()
}

func (p *probeCountingStore) ListAssertions(status string, limit int) ([]spi.OntologyAssertion, error) {
	p.assertions.Add(1)
	return p.OntologyStore.ListAssertions(status, limit)
}

func TestHasDomainData(t *testing.T) {
	termOnly := func(t *testing.T, st spi.OntologyStore) {
		t.Helper()
		if err := st.UpsertConcept(spi.OntologyConcept{ConceptID: "fee", Name: "fee", Kind: "rule", Status: "verified"}); err != nil {
			t.Fatalf("UpsertConcept: %v", err)
		}
		if err := st.UpsertTerm(spi.OntologyTerm{TermID: "t1", ConceptID: "fee", Lang: "en", Value: "fee"}); err != nil {
			t.Fatalf("UpsertTerm: %v", err)
		}
	}
	addAssertion := func(t *testing.T, st spi.OntologyStore, status ontology.Status) {
		t.Helper()
		if err := st.UpsertAssertion(spi.OntologyAssertion{
			AssertionID: "a-" + string(status), ConceptID: "fee", SymbolID: "sym", ObjectID: "sym",
			Predicate: ontology.PredicateImplementedBy, Confidence: 1, Status: string(status),
		}); err != nil {
			t.Fatalf("UpsertAssertion: %v", err)
		}
	}

	cases := []struct {
		name           string
		seed           func(t *testing.T, st spi.OntologyStore)
		termsErr       error
		want           bool
		wantErr        bool
		wantAssertions int64
	}{
		{name: "core concepts only", seed: func(t *testing.T, st spi.OntologyStore) {
			if err := ontology.SeedCoreConcepts(st); err != nil {
				t.Fatalf("SeedCoreConcepts: %v", err)
			}
		}, want: false, wantAssertions: 0},
		{name: "terms without verified assertion", seed: func(t *testing.T, st spi.OntologyStore) {
			termOnly(t, st)
			addAssertion(t, st, ontology.StatusProposed)
		}, want: false, wantAssertions: 1},
		{name: "terms and verified assertion", seed: func(t *testing.T, st spi.OntologyStore) {
			termOnly(t, st)
			addAssertion(t, st, ontology.StatusVerified)
		}, want: true, wantAssertions: 1},
		{name: "store error", termsErr: errors.New("db closed"), wantErr: true, wantAssertions: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem := memory.New()
			if tc.seed != nil {
				tc.seed(t, mem.Ontology())
			}
			probe := &probeCountingStore{OntologyStore: mem.Ontology(), termsErr: tc.termsErr}
			got, err := ontology.HasDomainData(probe)
			if (err != nil) != tc.wantErr {
				t.Fatalf("HasDomainData err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("HasDomainData = %v, want %v", got, tc.want)
			}
			if probe.terms.Load() != 1 || probe.assertions.Load() != tc.wantAssertions {
				t.Fatalf("store calls (terms=%d, assertions=%d), want (1, %d)", probe.terms.Load(), probe.assertions.Load(), tc.wantAssertions)
			}
		})
	}

	if ok, err := ontology.HasDomainData(nil); ok || err != nil {
		t.Fatalf("HasDomainData(nil) = (%v, %v), want (false, nil)", ok, err)
	}
}
