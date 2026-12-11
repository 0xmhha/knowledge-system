package ontology

import (
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// DefaultMaxAnchorHits is the number of AnchorHit rows RankAnchors keeps when
// RankOptions.MaxHits is not positive.
const DefaultMaxAnchorHits = 8

// AnchorSectionName is the CKX1 section name that carries AnchorHit rows.
const AnchorSectionName = "ontology"

// Anchor boost coefficients. Every retrieval surface ranks through
// RankAnchors, so these are the only copies.
const (
	// implementedByBoostBase lifts IMPLEMENTED_BY anchors above every lexical
	// channel score (those stay below 1.0) so the implementing symbol ranks first.
	implementedByBoostBase       = 1.25
	implementedByBoostTermWeight = 0.30
	// relatedBoostTermWeight keeps the other predicates (TESTED_BY, SUPPORTS,
	// ABOUT, ...) in the range of lexical hits instead of overriding them.
	relatedBoostTermWeight = 0.65
	// fallbackTermScore stands in when no matched term of the assertion's
	// concept carries a positive score.
	fallbackTermScore = 0.85
)

// AnchorHit is one verified ontology assertion that anchored a query to a code
// symbol or object. It is the row rendered in the CKX1 ontology section.
type AnchorHit struct {
	ConceptID string `json:"concept_id"`
	Term      string `json:"term"`
	Relation  string `json:"relation"`
	Target    string `json:"target"`
	Evidence  string `json:"evidence"`
}

// AnchorRanking is the ranking signal RankAnchors derives from an Expansion.
// The zero value means expansion contributed nothing.
type AnchorRanking struct {
	// Hits lists deduplicated anchors in expansion order, capped at
	// RankOptions.MaxHits.
	Hits []AnchorHit
	// Boosts maps every anchored target (symbol or object ID) to the highest
	// boost any verified assertion gave it. It is not capped.
	Boosts map[string]float64
}

// Empty reports whether r carries neither hits nor boosts.
func (r AnchorRanking) Empty() bool {
	return len(r.Hits) == 0 && len(r.Boosts) == 0
}

// EvidenceFunc renders the evidence text shown for a verified assertion.
type EvidenceFunc func(spi.OntologyAssertion) string

// RankOptions configures RankAnchors. The zero value is ready to use.
type RankOptions struct {
	// MaxHits caps len(AnchorRanking.Hits). Values <= 0 use DefaultMaxAnchorHits.
	MaxHits int
	// Evidence renders AnchorHit.Evidence. Nil uses the assertion's trimmed
	// Evidence text, which is StoreEvidence(nil).
	Evidence EvidenceFunc
}

// RankAnchors converts exp into a per-target boost and a deduplicated, capped
// hit list. For each assertion it scores the best matched term of the
// assertion's concept: IMPLEMENTED_BY anchors get 1.25 + 0.30*termScore and
// every other predicate gets 0.65*termScore. Assertions without a target and
// assertions whose status is not verified are skipped, so a hand-built
// Expansion cannot boost proposed or rejected assertions. The result is
// deterministic for a given exp.
func RankAnchors(exp Expansion, opts RankOptions) AnchorRanking {
	if len(exp.VerifiedAssertions) == 0 {
		return AnchorRanking{}
	}
	maxHits := opts.MaxHits
	if maxHits <= 0 {
		maxHits = DefaultMaxAnchorHits
	}
	evidence := opts.Evidence
	if evidence == nil {
		evidence = StoreEvidence(nil)
	}

	bestTermByConcept := make(map[string]MatchedTerm, len(exp.Concepts))
	for _, mt := range exp.MatchedTerms {
		prev, exists := bestTermByConcept[mt.ConceptID]
		if !exists || mt.Score > prev.Score {
			bestTermByConcept[mt.ConceptID] = mt
		}
	}

	hits := make([]AnchorHit, 0, min(maxHits, len(exp.VerifiedAssertions)))
	boosts := make(map[string]float64, len(exp.VerifiedAssertions))
	seenHit := make(map[string]struct{}, len(exp.VerifiedAssertions))

	for _, a := range exp.VerifiedAssertions {
		if !strings.EqualFold(strings.TrimSpace(a.Status), string(StatusVerified)) {
			continue
		}
		target := anchorTarget(a)
		if target == "" {
			continue
		}
		pred, _ := NormalizePredicate(a.Predicate)
		mt := bestTermByConcept[a.ConceptID]

		if boost := anchorBoost(pred, mt.Score); boost > boosts[target] {
			boosts[target] = boost
		}

		if len(hits) >= maxHits {
			continue
		}
		dedupKey := a.ConceptID + "|" + pred + "|" + target
		if _, dup := seenHit[dedupKey]; dup {
			continue
		}
		seenHit[dedupKey] = struct{}{}
		hits = append(hits, AnchorHit{
			ConceptID: a.ConceptID,
			Term:      termLabel(mt),
			Relation:  pred,
			Target:    target,
			Evidence:  evidence(a),
		})
	}

	if len(hits) == 0 && len(boosts) == 0 {
		return AnchorRanking{}
	}
	return AnchorRanking{Hits: hits, Boosts: boosts}
}

// StoreEvidence returns an EvidenceFunc that prefixes an assertion's evidence
// text with its "path:start-end" evidence span looked up in store. The span is
// omitted when the text already names the path. A nil store, a missing span,
// or a store error falls back to the trimmed evidence text, because evidence
// only decorates a hit and must not fail retrieval.
func StoreEvidence(store spi.OntologyStore) EvidenceFunc {
	return func(a spi.OntologyAssertion) string {
		ev := strings.TrimSpace(a.Evidence)
		evID := strings.TrimSpace(a.EvidenceID)
		if evID == "" || store == nil {
			return ev
		}
		sp, ok, err := store.GetEvidenceSpan(evID)
		if err != nil || !ok || sp.Path == "" {
			return ev
		}
		span := fmt.Sprintf("%s:%d-%d", sp.Path, sp.StartLine, sp.EndLine)
		if ev == "" {
			return span
		}
		if !strings.Contains(ev, sp.Path) {
			return span + " | " + ev
		}
		return ev
	}
}

// AnchorSection renders hits as the CKX1 section named AnchorSectionName with
// the columns concept_id, term, relation, target, evidence.
func AnchorSection(hits []AnchorHit) wire.Section {
	rows := make([][]string, len(hits))
	for i, h := range hits {
		rows[i] = []string{h.ConceptID, h.Term, h.Relation, h.Target, h.Evidence}
	}
	return wire.Section{
		Name:   AnchorSectionName,
		Fields: []string{"concept_id", "term", "relation", "target", "evidence"},
		Rows:   rows,
	}
}

// HasDomainData reports whether store holds what query expansion needs to
// anchor anything: at least one term and at least one verified assertion. It
// lists terms first and skips the assertion query when there are none, so a
// store seeded only with the Core 20 concepts costs a single query.
func HasDomainData(store spi.OntologyStore) (bool, error) {
	if store == nil {
		return false, nil
	}
	terms, err := store.ListAllTerms()
	if err != nil {
		return false, fmt.Errorf("ontology.HasDomainData: list terms: %w", err)
	}
	if len(terms) == 0 {
		return false, nil
	}
	verified, err := store.ListAssertions(string(StatusVerified), 1)
	if err != nil {
		return false, fmt.Errorf("ontology.HasDomainData: list verified assertions: %w", err)
	}
	return len(verified) > 0, nil
}

func anchorTarget(a spi.OntologyAssertion) string {
	if target := strings.TrimSpace(a.SymbolID); target != "" {
		return target
	}
	return strings.TrimSpace(a.ObjectID)
}

func anchorBoost(pred string, termScore float64) float64 {
	if termScore <= 0 {
		termScore = fallbackTermScore
	}
	if pred == PredicateImplementedBy {
		return implementedByBoostBase + implementedByBoostTermWeight*termScore
	}
	return relatedBoostTermWeight * termScore
}

func termLabel(mt MatchedTerm) string {
	label := strings.TrimSpace(mt.Value)
	if mt.Lang != "" && label != "" {
		return mt.Lang + ":" + label
	}
	return label
}
