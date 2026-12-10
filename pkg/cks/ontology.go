package cks

import (
	"context"
	"errors"
	"fmt"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// OntologyStore returns the configured spi.OntologyStore, if available.
func (e *Engine) OntologyStore() spi.OntologyStore {
	if e == nil {
		return nil
	}
	return e.ontologyStore
}

// LoadOntologyPack validates, merges, and invalidates the cached ontology
// resolver from a YAML domain pack file. It fails closed on Core 20
// redefinitions or CISO sanitizer findings.
func (e *Engine) LoadOntologyPack(path string) (ontology.MergeReport, error) {
	if e == nil {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: nil Engine")
	}
	if e.readOnly {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: engine opened in read-only mode")
	}
	if e.ontologyStore == nil {
		return ontology.MergeReport{}, errors.New("cks.LoadOntologyPack: ontology store not configured")
	}
	pack, err := ontology.LoadPackFile(path)
	if err != nil {
		return ontology.MergeReport{}, err
	}
	rep, err := ontology.MergePack(e.ontologyStore, pack)
	if err != nil {
		return ontology.MergeReport{}, err
	}
	e.invalidateOntologyResolver()
	return rep, nil
}

// RefreshOntology forces a refresh of the cached ontology query resolver.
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
	res := e.ontologyRes
	if res == nil {
		res = ontology.NewResolver(e.ontologyStore)
		e.ontologyRes = res
	}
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
	if e.ontologyRes == nil {
		res := ontology.NewResolver(e.ontologyStore)
		if err := res.Refresh(); err != nil {
			return nil, err
		}
		e.ontologyRes = res
	}
	return e.ontologyRes, nil
}

func (e *Engine) invalidateOntologyResolver() {
	e.ontologyMu.Lock()
	e.ontologyRes = nil
	e.ontologyMu.Unlock()
}
