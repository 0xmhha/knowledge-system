package composer

import (
	"context"
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

const maxOntologyCardHits = 8

// OntologyHit records a verified domain ontology match that contributed
// symbol boosting and evidence context to a retrieval card.
type OntologyHit struct {
	ConceptID string `json:"concept_id"`
	Term      string `json:"term"`
	Relation  string `json:"relation"`
	Target    string `json:"target"`
	Evidence  string `json:"evidence"`
}

type ontologyExpansionResult struct {
	hits       []OntologyHit
	boostBySym map[string]float64
}

// InvalidateOntologyCache clears the cached domain-ontology presence flag and
// in-memory term resolver so the next query re-inspects the OntologyStore.
func (e *Engine) InvalidateOntologyCache() {
	if e == nil {
		return
	}
	e.ontMu.Lock()
	e.ontChecked = false
	e.ontHasDomainData = false
	e.ontResolver = nil
	e.ontMu.Unlock()
}

// expandOntologyForQuery implements a zero-overhead fast-path: when the backing
// store has zero domain ontology terms or verified assertions, it returns nil
// in <1µs with zero SQL queries and zero extra CKX1 bytes.
func (e *Engine) expandOntologyForQuery(ctx context.Context, query string) *ontologyExpansionResult {
	if e == nil || e.ontology == nil || strings.TrimSpace(query) == "" {
		return nil
	}

	e.ontMu.RLock()
	checked := e.ontChecked
	hasData := e.ontHasDomainData
	res := e.ontResolver
	e.ontMu.RUnlock()

	if checked && !hasData {
		return nil
	}

	if !checked || res == nil {
		var ok bool
		res, ok = e.initOntologyResolverLocked()
		if !ok || res == nil {
			return nil
		}
	}

	exp, err := res.Expand(ctx, query)
	if err != nil || len(exp.VerifiedAssertions) == 0 {
		return nil
	}

	bestTermByConcept := make(map[string]ontology.MatchedTerm, len(exp.Concepts))
	for _, mt := range exp.MatchedTerms {
		prev, exists := bestTermByConcept[mt.ConceptID]
		if !exists || mt.Score > prev.Score {
			bestTermByConcept[mt.ConceptID] = mt
		}
	}

	hits := make([]OntologyHit, 0, min(maxOntologyCardHits, len(exp.VerifiedAssertions)))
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

		if len(hits) >= maxOntologyCardHits {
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
		evidence := e.resolveAssertionEvidence(a)
		hits = append(hits, OntologyHit{
			ConceptID: a.ConceptID,
			Term:      termLabel,
			Relation:  pred,
			Target:    target,
			Evidence:  evidence,
		})
	}

	if len(hits) == 0 && len(boostBySym) == 0 {
		return nil
	}
	return &ontologyExpansionResult{
		hits:       hits,
		boostBySym: boostBySym,
	}
}

func (e *Engine) initOntologyResolverLocked() (*ontology.Resolver, bool) {
	e.ontMu.Lock()
	defer e.ontMu.Unlock()

	if e.ontChecked {
		return e.ontResolver, e.ontHasDomainData
	}

	terms, err := e.ontology.ListAllTerms()
	if err != nil || len(terms) == 0 {
		e.ontChecked = true
		e.ontHasDomainData = false
		return nil, false
	}
	verifiedAssertions, err := e.ontology.ListAssertions(string(ontology.StatusVerified), 1)
	if err != nil || len(verifiedAssertions) == 0 {
		e.ontChecked = true
		e.ontHasDomainData = false
		return nil, false
	}

	r := ontology.NewResolver(e.ontology)
	if err := r.Refresh(); err != nil {
		e.ontChecked = true
		e.ontHasDomainData = false
		return nil, false
	}

	e.ontResolver = r
	e.ontHasDomainData = true
	e.ontChecked = true
	return r, true
}

func (e *Engine) resolveAssertionEvidence(a spi.OntologyAssertion) string {
	ev := strings.TrimSpace(a.Evidence)
	evID := strings.TrimSpace(a.EvidenceID)
	if evID != "" && e.ontology != nil {
		if sp, ok, err := e.ontology.GetEvidenceSpan(evID); err == nil && ok && sp.Path != "" {
			span := fmt.Sprintf("%s:%d-%d", sp.Path, sp.StartLine, sp.EndLine)
			if ev == "" {
				return span
			}
			if !strings.Contains(ev, sp.Path) {
				return span + " | " + ev
			}
		}
	}
	return ev
}

func buildOntologyWireSection(hits []OntologyHit) wire.Section {
	rows := make([][]string, len(hits))
	for i, h := range hits {
		rows[i] = []string{h.ConceptID, h.Term, h.Relation, h.Target, h.Evidence}
	}
	return wire.Section{
		Name:   "ontology",
		Fields: []string{"concept_id", "term", "relation", "target", "evidence"},
		Rows:   rows,
	}
}
