package composer

import (
	"context"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// OntologyHit records a verified domain ontology match that contributed
// symbol boosting and evidence context to a retrieval card. It is the shared
// ontology.AnchorHit so the MCP composer and the pkg/cks SDK emit identical rows.
type OntologyHit = ontology.AnchorHit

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
// in <1µs with zero SQL queries and zero extra CKX1 bytes. Ranking itself is
// ontology.RankAnchors, shared with pkg/cks.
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
	if err != nil {
		return nil
	}
	rank := ontology.RankAnchors(exp, ontology.RankOptions{
		MaxHits:  ontology.DefaultMaxAnchorHits,
		Evidence: ontology.StoreEvidence(e.ontology),
	})
	if rank.Empty() {
		return nil
	}
	return &ontologyExpansionResult{
		hits:       rank.Hits,
		boostBySym: rank.Boosts,
	}
}

func (e *Engine) initOntologyResolverLocked() (*ontology.Resolver, bool) {
	e.ontMu.Lock()
	defer e.ontMu.Unlock()

	if e.ontChecked {
		return e.ontResolver, e.ontHasDomainData
	}

	if ok, err := ontology.HasDomainData(e.ontology); err != nil || !ok {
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

func buildOntologyWireSection(hits []OntologyHit) wire.Section {
	return ontology.AnchorSection(hits)
}
