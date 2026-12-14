package cks

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// codeChunkIDPrefix prefixes the VectorChunk ID that pkg/vector projects from
// a code symbol ("code:<SymbolID>").
const codeChunkIDPrefix = "code:"

// Lexical scale of a graph FTS hit, the same as the `cks mcp` composer's FTS
// channel. Ontology boosts are on this scale, so an IMPLEMENTED_BY anchor
// (>= 1.25) outranks every FTS hit while weaker predicates interleave.
const (
	ftsLexicalBase   = 0.45
	ftsLexicalWeight = 0.40
)

func ftsLexicalScore(normalized float64) float64 {
	return ftsLexicalBase + ftsLexicalWeight*normalized
}

// applyOntologyAnchors re-ranks the primary result list of res with verified
// ontology anchors and records the hits. Modes that return graph symbols
// re-rank res.Symbols; semantic and vector-only locates re-rank res.VectorHits.
// Anchored targets missing from the list are hydrated from the store, so an
// anchor is found even when no lexical or vector channel recalled it.
func (e *Engine) applyOntologyAnchors(ctx context.Context, req LocateRequest, locMode LocateMode, limit int, trace *locateTrace, res *LocateResult) error {
	rank, err := e.rankOntologyAnchors(ctx, req.Query)
	if err != nil {
		return err
	}
	if rank.Empty() {
		return nil
	}
	if e.mode == ModeVectorOnly || locMode == LocateSemantic {
		hits, err := e.anchorVectorHits(ctx, req, res.VectorHits, rank.Boosts, limit)
		if err != nil {
			return err
		}
		res.VectorHits = hits
	} else {
		syms, err := e.anchorSymbols(ctx, res.Symbols, trace.lexByID, rank.Boosts, req.Layer, limit)
		if err != nil {
			return err
		}
		res.Symbols = syms
	}
	res.OntologyHits = rank.Hits
	return nil
}

type anchorTarget struct {
	id    string
	boost float64
}

// anchorTargetsByBoost lists boosted targets, strongest first and then by ID,
// so re-ranking is deterministic regardless of map order.
func anchorTargetsByBoost(boosts map[string]float64) []anchorTarget {
	out := make([]anchorTarget, 0, len(boosts))
	for id, b := range boosts {
		out = append(out, anchorTarget{id: id, boost: b})
	}
	slices.SortFunc(out, func(a, b anchorTarget) int {
		if c := cmp.Compare(b.boost, a.boost); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	return out
}

// anchorSymbols merges anchored symbols into syms. Each symbol scores the
// higher of its lexical score and its ontology boost, mirroring how the
// composer feeds a boost into the lexical channel; anchors not yet in syms are
// added with their boost. The list is stably sorted by score and capped at limit.
func (e *Engine) anchorSymbols(ctx context.Context, syms []model.Symbol, lexByID, boosts map[string]float64, layer model.Layer, limit int) ([]model.Symbol, error) {
	type scoredSymbol struct {
		sym   model.Symbol
		score float64
	}
	merged := make([]scoredSymbol, 0, len(syms)+len(boosts))
	present := make(map[string]struct{}, len(syms))
	for _, s := range syms {
		present[s.SymbolID] = struct{}{}
		merged = append(merged, scoredSymbol{sym: s, score: max(lexByID[s.SymbolID], boosts[s.SymbolID])})
	}

	missing := make([]anchorTarget, 0, len(boosts))
	for _, t := range anchorTargetsByBoost(boosts) {
		if _, ok := present[t.id]; !ok {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 && e.graphStore != nil {
		viewGen, err := e.graphStore.ActiveViewGen()
		if err != nil {
			return nil, fmt.Errorf("cks.Locate: active view_gen for ontology anchors: %w", err)
		}
		for _, t := range missing {
			if viewGen <= 0 {
				break
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sym, ok, err := e.graphStore.GetSymbolByID(viewGen, t.id)
			if err != nil {
				return nil, fmt.Errorf("cks.Locate: hydrate ontology anchor %q: %w", t.id, err)
			}
			if !ok || (layer != "" && sym.Layer != layer) {
				continue
			}
			merged = append(merged, scoredSymbol{sym: sym, score: t.boost})
		}
	}

	slices.SortStableFunc(merged, func(a, b scoredSymbol) int {
		return cmp.Compare(b.score, a.score)
	})
	out := make([]model.Symbol, 0, min(limit, len(merged)))
	for _, m := range merged[:min(limit, len(merged))] {
		out = append(out, m.sym)
	}
	return out, nil
}

// anchorVectorHits moves the code chunks of anchored symbols to the front of
// hits, strongest anchor first, keeping the remaining hits in their original
// order. Vector scores are RRF ranks rather than the lexical scale, so anchors
// lead instead of interleaving. Anchored chunks absent from hits are hydrated
// by ID and carry their ontology boost as Score; they pass the same
// quarantine, source-kind, verified, and supersession filters as search.
func (e *Engine) anchorVectorHits(ctx context.Context, req LocateRequest, hits []vector.SearchHit, boosts map[string]float64, limit int) ([]vector.SearchHit, error) {
	targets := anchorTargetsByBoost(boosts)
	indexByChunk := make(map[string]int, len(hits))
	for i, h := range hits {
		if _, dup := indexByChunk[h.Chunk.ChunkID]; !dup {
			indexByChunk[h.Chunk.ChunkID] = i
		}
	}

	var missingIDs []string
	for _, t := range targets {
		if _, ok := indexByChunk[codeChunkIDPrefix+t.id]; !ok {
			missingIDs = append(missingIDs, codeChunkIDPrefix+t.id)
		}
	}
	hydrated := make(map[string]model.VectorChunk, len(missingIDs))
	if len(missingIDs) > 0 && e.vectorStore != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunks, err := e.vectorStore.GetVectorChunksByIDs(missingIDs)
		if err != nil {
			return nil, fmt.Errorf("cks.Locate: hydrate ontology anchor chunks: %w", err)
		}
		for _, ch := range chunks {
			if anchorChunkVisible(ch, req) {
				hydrated[ch.ChunkID] = ch
			}
		}
	}

	out := make([]vector.SearchHit, 0, len(hits)+len(hydrated))
	used := make([]bool, len(hits))
	for _, t := range targets {
		id := codeChunkIDPrefix + t.id
		if i, ok := indexByChunk[id]; ok {
			if !used[i] {
				used[i] = true
				out = append(out, hits[i])
			}
			continue
		}
		if ch, ok := hydrated[id]; ok {
			out = append(out, vector.SearchHit{Chunk: ch, Score: t.boost})
		}
	}
	for i, h := range hits {
		if !used[i] {
			out = append(out, h)
		}
	}
	return out[:min(limit, len(out))], nil
}

func anchorChunkVisible(ch model.VectorChunk, req LocateRequest) bool {
	quarantined := string(sanitizer.TrustQuarantinedUntrusted)
	if ch.DriftStatus == quarantined || ch.AuthorType == quarantined {
		return false
	}
	if len(req.SourceKinds) > 0 && !slices.Contains(req.SourceKinds, ch.SourceKind) {
		return false
	}
	if req.VerifiedOnly && !ch.Verified {
		return false
	}
	return ch.SupersededBy == "" && ch.ValidUntil == nil
}
