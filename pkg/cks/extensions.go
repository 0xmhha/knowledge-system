package cks

import (
	"context"
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func (e *Engine) runPostBuildExtensions(ctx context.Context) error {
	if len(e.extensions) == 0 {
		return nil
	}

	view := &readOnlyKnowledgeView{engine: e}
	var proposalSink ext.ProposalSink
	if e.govStore != nil || e.ontologyStore != nil {
		proposalSink = ext.NewQuarantineProposalSink(e.govStore, e.ontologyStore, e.sanitizer)
	} else {
		proposalSink = denyProposalSink{reason: "governance and ontology stores are unavailable"}
	}

	for _, ex := range e.extensions {
		if ex == nil {
			continue
		}
		enricher, ok := ex.(ext.PostBuildEnricher)
		if !ok {
			continue
		}
		manifest := ex.Manifest()
		sink := proposalSink
		if !manifest.HasCapability(ext.CapProposeOnly) {
			sink = denyProposalSink{reason: fmt.Sprintf("extension %q lacks %q capability", manifest.Name, ext.CapProposeOnly)}
		}
		if err := enricher.Enrich(ctx, view, sink); err != nil {
			return fmt.Errorf("cks.Build: post-build extension %q: %w", manifest.Name, err)
		}
	}
	return nil
}

// readOnlyKnowledgeView exposes strictly read-only queries to extensions
// without exposing storage writers, raw SQLite handles, or mutation methods.
type readOnlyKnowledgeView struct {
	engine *Engine
}

var _ ext.ReadOnlyKnowledgeView = (*readOnlyKnowledgeView)(nil)

func (v *readOnlyKnowledgeView) GetStatus(ctx context.Context) (ext.KnowledgeStatus, error) {
	if v == nil || v.engine == nil {
		return ext.KnowledgeStatus{}, fmt.Errorf("read-only view: nil engine")
	}
	ws, err := v.engine.Status(ctx)
	if err != nil {
		return ext.KnowledgeStatus{}, err
	}
	out := ext.KnowledgeStatus{
		ViewGen:      ws.ViewGen,
		CommitSHA:    "",
		Symbols:      ws.Symbols,
		Edges:        ws.Edges,
		VectorChunks: ws.VectorChunks,
		EmbedModel:   ws.EmbedModel,
		EmbedDim:     ws.EmbedDim,
	}
	if v.engine.graphStore != nil && ws.ViewGen > 0 {
		if vgMeta, err := v.engine.graphStore.GetViewGen(ws.ViewGen); err == nil {
			out.CommitSHA = vgMeta.CommitSHA
		}
		if gs, err := v.engine.graphStore.Stats(ws.ViewGen); err == nil {
			out.Files = gs.FileBlobs
			out.ChunkSymbolLinks = gs.ChunkSymbolLinks
			out.ChangeRequests = gs.ChangeRequests
			out.SafetyFindings = gs.SafetyFindings
		}
	}
	if v.engine.govStore != nil {
		if pending, err := v.engine.govStore.ListPendingDecisions("pending", 1000); err == nil {
			out.PendingDecisions = len(pending)
		}
		if approved, err := v.engine.govStore.ListPendingDecisions("approved", 1000); err == nil {
			out.ApprovedDecisions = len(approved)
		}
	}
	return out, nil
}

func (v *readOnlyKnowledgeView) LocateSymbols(ctx context.Context, query string, limit int) ([]spi.SymbolSearchHit, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if v == nil || v.engine == nil || v.engine.graphStore == nil {
		return nil, nil
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	vg, err := v.engine.graphStore.ActiveViewGen()
	if err != nil || vg <= 0 {
		return nil, err
	}
	return v.engine.graphStore.SearchSymbolFTS(vg, query, model.LayerProduction, limit)
}

func (v *readOnlyKnowledgeView) SearchVector(ctx context.Context, query string, limit int) ([]spi.VectorChunkFTSHit, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if v == nil || v.engine == nil || v.engine.vectorStore == nil {
		return nil, nil
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	return v.engine.vectorStore.SearchVectorChunksFTS(query, spi.VectorChunkSearchFilter{
		Limit: limit,
	})
}

func (v *readOnlyKnowledgeView) ListPending(ctx context.Context, limit int) ([]spi.GovernanceProposal, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if v == nil || v.engine == nil || v.engine.govStore == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	return v.engine.govStore.ListPendingDecisions("pending", limit)
}

func (v *readOnlyKnowledgeView) ListConcepts(ctx context.Context, kind string, limit int) ([]spi.OntologyConcept, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if v == nil || v.engine == nil || v.engine.ontologyStore == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	return v.engine.ontologyStore.ListConcepts(kind, limit)
}

type denyProposalSink struct {
	reason string
}

func (d denyProposalSink) Submit(_ context.Context, _ string, _ ext.KnowledgeProposal) (ext.ProposalReceipt, error) {
	return ext.ProposalReceipt{
		Status:            "rejected",
		ActiveInRetrieval: false,
		Warnings:          []string{d.reason},
	}, fmt.Errorf("%w: %s", ext.ErrProposalRejected, d.reason)
}
