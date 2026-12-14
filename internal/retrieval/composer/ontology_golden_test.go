package composer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
)

// goldenOntologyPack exercises every branch of ontology anchor ranking:
// IMPLEMENTED_BY and weaker predicates, object-only targets, evidence spans
// with and without inline evidence text, duplicate anchors, the hit cap, and
// a proposed assertion that must never boost.
func goldenOntologyPack(symFee, symHealth string) *ontology.Pack {
	pack := &ontology.Pack{
		PackID:  "pay-golden",
		Version: "1.0.0",
		Concepts: []ontology.Concept{
			{
				ID: "tx-fee-validation", Name: "Transaction Fee Validation", Kind: "rule",
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
				Terms: []ontology.Term{
					{Lang: "ko", Value: "트랜잭션 수수료 검증", Preferred: true},
					{Lang: "en", Value: "transaction fee validation", Preferred: true},
					{Lang: "en", Value: "fee floor"},
				},
			},
			{
				ID: "health-probe", Name: "Health Probe", Kind: "process",
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
				Terms: []ontology.Term{
					{Lang: "ko", Value: "헬스 체크 응답", Preferred: true},
					{Lang: "en", Value: "health probe"},
				},
			},
			{
				ID: "unverified-draft", Name: "Unverified Draft", Kind: "rule",
				Status: ontology.StatusProposed,
				Terms:  []ontology.Term{{Lang: "ko", Value: "미검증 헬스체크", Preferred: true}},
			},
		},
		EvidenceSpans: []ontology.EvidenceSpan{
			{ID: "ev-fee-01", Kind: "code", Path: "pkg/pay/fee.go", StartLine: 4, EndLine: 9, SymbolID: symFee},
			{ID: "ev-health-01", Kind: "code", Path: "pkg/pay/health.go", StartLine: 3, EndLine: 5, SymbolID: symHealth},
		},
		Assertions: []ontology.Assertion{
			{
				ID: "assert-fee-impl", ConceptID: "tx-fee-validation", SymbolID: symFee,
				Predicate: ontology.PredicateImplementedBy, Confidence: 0.98,
				Evidence: "ValidateTxFee enforces min/max fee bounds", EvidenceID: "ev-fee-01",
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
			},
			{
				ID: "assert-fee-checked", ConceptID: "tx-fee-validation", SymbolID: symHealth,
				Predicate: ontology.PredicateCheckedBy, Confidence: 0.7, EvidenceID: "ev-health-01",
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
			},
			{
				ID: "assert-fee-supports", ConceptID: "tx-fee-validation", ObjectID: "doc:adr-fee",
				Predicate: ontology.PredicateSupports, Confidence: 0.9,
				Evidence: "pkg/pay/fee.go documents the fee policy", EvidenceID: "ev-fee-01",
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
			},
			{
				ID: "assert-health-impl", ConceptID: "health-probe", SymbolID: symHealth,
				Predicate: ontology.PredicateImplementedBy, Confidence: 0.95,
				Evidence: "HandleHealth returns ok",
				Status:   ontology.StatusVerified, ReviewedBy: "domain-architect",
			},
			{
				ID: "assert-health-tested", ConceptID: "health-probe", SymbolID: symFee,
				Predicate: ontology.PredicateTestedBy, Confidence: 0.6,
				Status: ontology.StatusVerified, ReviewedBy: "domain-architect",
			},
			{
				ID: "assert-unverified-prop", ConceptID: "unverified-draft", SymbolID: symHealth,
				Predicate: ontology.PredicateImplementedBy, Confidence: 0.99,
				Evidence: "unverified assertion must never boost",
				Status:   ontology.StatusProposed,
			},
		},
	}
	// Ten ABOUT anchors push tx-fee-validation past the 8-row hit cap.
	for i := range 10 {
		pack.Assertions = append(pack.Assertions, ontology.Assertion{
			ID:         fmt.Sprintf("assert-fee-about-%02d", i),
			ConceptID:  "tx-fee-validation",
			ObjectID:   fmt.Sprintf("doc:fee-note-%02d", i),
			Predicate:  ontology.PredicateAbout,
			Confidence: 0.5,
			Evidence:   fmt.Sprintf("fee note %02d", i),
			Status:     ontology.StatusVerified,
			ReviewedBy: "domain-architect",
		})
	}
	return pack
}

func digestOf(t *testing.T, parts ...any) string {
	t.Helper()
	h := sha256.New()
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			_, _ = h.Write([]byte(v))
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			_, _ = h.Write(raw)
		}
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TestComposer_OntologyGoldenBytes pins the CKX1 bytes, ranked matches, and
// ontology hits the composer produced before anchor ranking moved into
// pkg/ontology.RankAnchors. A digest change means the MCP wire output changed;
// re-record the digests only when that ranking change is intentional, because
// the cks-vs-grep benchmark compares these bytes. Raw LocateMatch.Score values
// are hashed directly without test-side rounding, proving cross-arch arm64/amd64
// determinism at the source.
func TestComposer_OntologyGoldenBytes(t *testing.T) {
	ctx := context.Background()
	st, br, symFee, symHealth := setupOntologyComposerFixture(t)
	if _, err := ontology.MergePackWithOptions(ctx, st, goldenOntologyPack(symFee, symHealth), ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("MergePackWithOptions: %v", err)
	}
	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2048})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	cases := []struct {
		name   string
		tool   string
		query  string
		kind   string
		digest string
	}{
		{name: "context_ko_fee", tool: "context", query: "트랜잭션 수수료 검증", digest: "111e1364f0850930d1e063def453400760bff28bf6c2069ed41147182d413729"},
		{name: "context_en_fee", tool: "context", query: "transaction fee validation", digest: "38cdb54e0fcd1be2747442ff88118a530eeb97854389700648360661bf83588e"},
		{name: "context_ko_health", tool: "context", query: "헬스 체크 응답 처리", digest: "b95667df12e7b4d06e79c9dbecc903d55fa235da572acda3d508d2007d407da3"},
		{name: "context_unverified", tool: "context", query: "미검증 헬스체크", digest: "b95667df12e7b4d06e79c9dbecc903d55fa235da572acda3d508d2007d407da3"},
		{name: "locate_ko_fee", tool: "locate", query: "트랜잭션 수수료 검증", digest: "87747c672f6b900b34f8c743e7bef79446b7573586aad9c1db33c5ecfdb90f8f"},
		{name: "locate_en_fee_floor", tool: "locate", query: "where is the fee floor", digest: "64af70bd6d8ecfdbf27e564c84a9ecc827836788dc80d6e113bdabf09de5c995"},
		{name: "locate_health_probe", tool: "locate", query: "health probe", digest: "1645eae2097ae62436db34eb3455f1c305ff02932aa993ef869f61555110af62"},
		{name: "locate_fts_fee", tool: "locate", query: "transaction fee validation", kind: "fts", digest: "35bdd3b203ec195d782bbe55e20b99024f41746dfb6c77d76b7532eeaf6bca07"},
		{name: "locate_exact_identifier", tool: "locate", query: "ValidateTxFee", kind: "exact", digest: "3d794be5a9ab09c2f73a119035c0ad2ace72e403c5b382b315bd54211f2b165b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			switch tc.tool {
			case "context":
				res, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: tc.query})
				if err != nil {
					t.Fatalf("ComposeContext: %v", err)
				}
				got = digestOf(t, res.CKX1, res.CoreSymbols, res.OntologyHits)
			case "locate":
				res, err := eng.Locate(ctx, composer.LocateRequest{Query: tc.query, Kind: tc.kind})
				if err != nil {
					t.Fatalf("Locate: %v", err)
				}
				got = digestOf(t, res.CKX1, res.Matches, res.OntologyHits)
			}
			if got != tc.digest {
				t.Fatalf("digest = %s, want %s", got, tc.digest)
			}
		})
	}
}

func TestComposer_LocateScoreCrossArchDeterministicAndWeights(t *testing.T) {
	ctx := context.Background()
	st, br, symFee, symHealth := setupOntologyComposerFixture(t)
	if _, err := ontology.MergePackWithOptions(ctx, st, goldenOntologyPack(symFee, symHealth), ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("MergePackWithOptions: %v", err)
	}
	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2048})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	res, err := eng.Locate(ctx, composer.LocateRequest{Query: "ValidateTxFee", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(exact): %v", err)
	}
	if len(res.Matches) == 0 {
		t.Fatalf("expected at least 1 match")
	}
	// Exact IEEE-754 representation of 0.91 (must hold on both arm64 and amd64 without test rounding).
	const want091Bits uint64 = 0x3fed1eb851eb851f
	if gotBits := math.Float64bits(res.Matches[0].Score); gotBits != want091Bits {
		t.Fatalf("exact locate Score bits = %#x (%.20g), want %#x (0.91)", gotBits, res.Matches[0].Score, want091Bits)
	}

	if composer.ConfidenceHighThreshold != 0.70 || composer.ConfidenceMediumThreshold != 0.35 {
		t.Fatalf("unexpected confidence thresholds: high=%v medium=%v", composer.ConfidenceHighThreshold, composer.ConfidenceMediumThreshold)
	}
	w := composer.DefaultScoringWeights
	if w.ConfidenceHigh != composer.ConfidenceHighThreshold || w.ConfidenceMedium != composer.ConfidenceMediumThreshold {
		t.Fatalf("DefaultScoringWeights confidence mismatch: %+v", w)
	}
	if w.ExactAlpha != 0.85 || w.NLAlpha != 0.30 || w.MultiHopAlpha != 0.55 || w.CorePPRWeight != 0.35 {
		t.Fatalf("unexpected DefaultScoringWeights values: %+v", w)
	}
}
