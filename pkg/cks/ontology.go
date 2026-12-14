package cks

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// OntologyExpansion selects whether Engine.Locate re-ranks results with
// verified domain ontology anchors.
type OntologyExpansion string

const (
	// OntologyExpansionAuto applies verified ontology expansion in Locate
	// whenever the ontology store holds domain terms and verified assertions,
	// matching the `cks mcp` composer. It is the default (zero value).
	OntologyExpansionAuto OntologyExpansion = ""
	// OntologyExpansionOff disables automatic expansion in Locate.
	// Engine.ExpandOntology keeps working for explicit use.
	OntologyExpansionOff OntologyExpansion = "off"
)

const ontologyExpansionAutoAlias = "auto"

// parseOntologyExpansion normalizes a configured setting. Empty input and
// "auto" select OntologyExpansionAuto; "off" selects OntologyExpansionOff.
func parseOntologyExpansion(raw OntologyExpansion) (OntologyExpansion, error) {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case string(OntologyExpansionAuto), ontologyExpansionAutoAlias:
		return OntologyExpansionAuto, nil
	case string(OntologyExpansionOff):
		return OntologyExpansionOff, nil
	default:
		return "", fmt.Errorf("cks.Open: unsupported OntologyExpansion %q (supported: auto, off)", raw)
	}
}

// ontologyGateState caches whether the ontology store holds domain data, so
// Locate skips expansion with one atomic load when it does not.
type ontologyGateState uint32

const (
	ontologyGateUnchecked ontologyGateState = iota
	ontologyGateEmpty
	ontologyGateReady
)

// OntologyStore returns the configured spi.OntologyStore, if available.
func (e *Engine) OntologyStore() spi.OntologyStore {
	if e == nil {
		return nil
	}
	return e.ontologyStore
}

// LoadOntologyPack validates, merges, and invalidates the cached ontology
// resolver and domain-data probe from a YAML domain pack file. It fails closed
// on Core 20 redefinitions or CISO sanitizer findings, and defaults to
// PackLoadOptions{TrustPack: false} (downgrading self-declared verified entries
// to proposed and protecting existing verified ontology). Use
// LoadOntologyPackWithOptions with TrustPack: true for explicitly trusted packs.
func (e *Engine) LoadOntologyPack(path string) (ontology.MergeReport, error) {
	return e.LoadOntologyPackWithOptions(context.Background(), path, ontology.PackLoadOptions{})
}

// LoadOntologyPackWithOptions validates and merges a YAML domain ontology pack
// file using explicit trust options, then invalidates the cached ontology
// resolver and domain-data probe.
func (e *Engine) LoadOntologyPackWithOptions(ctx context.Context, path string, opts ontology.PackLoadOptions) (ontology.MergeReport, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ontology.MergeReport{}, err
		}
	}
	if e == nil {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: nil Engine")
	}
	if e.readOnly {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: engine opened in read-only mode")
	}
	if e.ontologyStore == nil {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: ontology store not configured")
	}
	rep, err := ontology.LoadPackFileWithOptions(ctx, e.ontologyStore, path, opts)
	if err != nil {
		return ontology.MergeReport{}, err
	}
	e.invalidateOntologyResolver()
	return rep, nil
}

// RefreshOntology forces a refresh of the cached ontology query resolver and
// makes the next Locate re-probe the store for domain data. Call it after
// changing the ontology store outside the Engine.
func (e *Engine) RefreshOntology(ctx context.Context) error {
	if e == nil {
		return errors.New("cks.RefreshOntology: nil Engine")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if e.ontologyStore == nil {
		return errors.New("cks.RefreshOntology: ontology store not configured")
	}
	e.ontologyMu.Lock()
	res := e.ontologyRes.Load()
	if res == nil {
		res = ontology.NewResolver(e.ontologyStore)
		e.ontologyRes.Store(res)
	}
	e.ontologyGate.Store(uint32(ontologyGateUnchecked))
	e.ontologyMu.Unlock()
	return res.Refresh()
}

// ExpandOntology expands query across multilingual ontology terms using the
// Engine's cached in-memory Resolver, returning only verified assertions and
// anchored symbol IDs.
func (e *Engine) ExpandOntology(ctx context.Context, query string) (ontology.Expansion, error) {
	if e == nil {
		return ontology.Expansion{}, errors.New("cks.ExpandOntology: nil Engine")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ontology.Expansion{}, err
		}
	}
	if e.ontologyStore == nil {
		return ontology.Expansion{}, errors.New("cks.ExpandOntology: ontology store not configured")
	}
	res, err := e.getOrInitOntologyResolver()
	if err != nil {
		return ontology.Expansion{}, fmt.Errorf("cks.ExpandOntology: %w", err)
	}
	return res.Expand(ctx, query)
}

func (e *Engine) getOrInitOntologyResolver() (*ontology.Resolver, error) {
	e.ontologyMu.Lock()
	defer e.ontologyMu.Unlock()
	if res := e.ontologyRes.Load(); res != nil {
		return res, nil
	}
	res := ontology.NewResolver(e.ontologyStore)
	if err := res.Refresh(); err != nil {
		return nil, err
	}
	e.ontologyRes.Store(res)
	return res, nil
}

func (e *Engine) invalidateOntologyResolver() {
	e.ontologyMu.Lock()
	e.ontologyGate.Store(uint32(ontologyGateUnchecked))
	e.ontologyRes.Store(nil)
	e.ontologyMu.Unlock()
}

// ontologyExpansionEnabled reports whether Locate may expand at all. When the
// store was already probed and found empty it costs one atomic load, which is
// the zero-overhead fast path.
func (e *Engine) ontologyExpansionEnabled() bool {
	if e.ontologyExpansion == OntologyExpansionOff || e.ontologyStore == nil {
		return false
	}
	return ontologyGateState(e.ontologyGate.Load()) != ontologyGateEmpty
}

// rankOntologyAnchors expands query through verified ontology assertions and
// ranks the anchored targets with the same ontology.RankAnchors the `cks mcp`
// composer uses. It returns the zero AnchorRanking when the store holds no
// domain data.
func (e *Engine) rankOntologyAnchors(ctx context.Context, query string) (ontology.AnchorRanking, error) {
	if !e.ontologyExpansionEnabled() || strings.TrimSpace(query) == "" {
		return ontology.AnchorRanking{}, nil
	}
	res := e.readyOntologyResolver()
	if res == nil {
		return ontology.AnchorRanking{}, nil
	}
	exp, err := res.Expand(ctx, query)
	if err != nil {
		return ontology.AnchorRanking{}, fmt.Errorf("cks.Locate: ontology expansion: %w", err)
	}
	return ontology.RankAnchors(exp, ontology.RankOptions{
		MaxHits:  ontology.DefaultMaxAnchorHits,
		Evidence: ontology.StoreEvidence(e.ontologyStore),
	}), nil
}

// readyOntologyResolver returns a warmed resolver when the ontology store holds
// domain data and nil otherwise. The store is probed at most once per
// invalidation; a probe or refresh failure counts as "no data" so Locate
// degrades to its non-ontology ranking, like the `cks mcp` composer.
func (e *Engine) readyOntologyResolver() *ontology.Resolver {
	switch ontologyGateState(e.ontologyGate.Load()) {
	case ontologyGateEmpty:
		return nil
	case ontologyGateReady:
		if res := e.ontologyRes.Load(); res != nil {
			return res
		}
	}

	e.ontologyMu.Lock()
	defer e.ontologyMu.Unlock()
	switch ontologyGateState(e.ontologyGate.Load()) {
	case ontologyGateEmpty:
		return nil
	case ontologyGateReady:
		if res := e.ontologyRes.Load(); res != nil {
			return res
		}
	}

	if ok, err := ontology.HasDomainData(e.ontologyStore); err != nil || !ok {
		e.ontologyGate.Store(uint32(ontologyGateEmpty))
		return nil
	}
	res := e.ontologyRes.Load()
	if res == nil {
		res = ontology.NewResolver(e.ontologyStore)
		if err := res.Refresh(); err != nil {
			e.ontologyGate.Store(uint32(ontologyGateEmpty))
			return nil
		}
		e.ontologyRes.Store(res)
	}
	e.ontologyGate.Store(uint32(ontologyGateReady))
	return res
}
