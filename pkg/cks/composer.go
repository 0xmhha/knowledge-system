package cks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/retrieval/router"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// LocateMode selects the lookup strategy used by Engine.Locate.
type LocateMode string

const (
	// LocateAuto selects the default lookup channels for the active EngineMode.
	LocateAuto LocateMode = ""
	// LocateExact matches exact SymbolID, QualifiedName, or SimpleName in GraphStore.
	LocateExact LocateMode = "exact"
	// LocateRegex runs trigram-prefiltered regular expression search over GraphStore.
	LocateRegex LocateMode = "regex"
	// LocateFTS runs full-text lexical search over the active store(s).
	LocateFTS LocateMode = "fts"
	// LocateSemantic runs two-stage dense+FTS5 RRF search over VectorStore.
	LocateSemantic LocateMode = "semantic"
)

// LocateRequest configures a unified code/knowledge query through Engine.Locate.
type LocateRequest struct {
	Query        string
	Mode         LocateMode
	Limit        int
	Layer        model.Layer
	SourceKinds  []string
	VerifiedOnly bool
	Compact      bool
}

// LocateResult carries structured graph/vector hits and a compact CKX1 card.
type LocateResult struct {
	EngineMode EngineMode
	LocateMode LocateMode
	QueryKind  router.QueryKind
	Symbols    []model.Symbol
	RegexHits  []graph.RegexHit
	VectorHits []vector.SearchHit
	CKX1       string
	// OntologyHits lists the verified ontology anchors (at most
	// ontology.DefaultMaxAnchorHits) that re-ranked this result; CKX1 then
	// carries them as an "ontology" section. It is empty when the ontology store
	// holds no domain data, Config.OntologyExpansion is OntologyExpansionOff, or
	// the locate mode does not expand: regex never does, and exact or auto
	// lookups do not when the exact channel already matched the query.
	OntologyHits []ontology.AnchorHit
}

// locateTrace records what the locate channels observed that ontology
// expansion needs. Lexical scores are kept only when expansion may apply, so
// the fast path allocates nothing extra.
type locateTrace struct {
	// expand is set before the channels run when ontology expansion may apply.
	expand bool
	// exactResolved reports that the exact channel matched the query, which
	// suppresses expansion like the composer's exact short-circuit.
	exactResolved bool
	// lexByID holds the lexical score of each graph FTS symbol in the result.
	lexByID map[string]float64
}

func (t *locateTrace) recordFTS(hits []spi.SymbolSearchHit) {
	if t == nil || !t.expand {
		return
	}
	if t.lexByID == nil {
		t.lexByID = make(map[string]float64, len(hits))
	}
	for _, h := range hits {
		if lex := ftsLexicalScore(h.Score); lex > t.lexByID[h.Symbol.SymbolID] {
			t.lexByID[h.Symbol.SymbolID] = lex
		}
	}
}

// Locate executes mode-aware retrieval over GraphStore and/or VectorStore and
// renders a compact CKX1 response card.
func (e *Engine) Locate(ctx context.Context, req LocateRequest) (LocateResult, error) {
	if e == nil {
		return LocateResult{}, errors.New("cks.Locate: nil Engine")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return LocateResult{}, err
	}

	locMode, err := parseLocateMode(req.Mode)
	if err != nil {
		return LocateResult{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}

	cls := router.Classify(req.Query)
	if locMode == LocateAuto && cls.IsRegex && e.mode != ModeVectorOnly {
		locMode = LocateRegex
	}
	effectiveReq := req
	if locMode == LocateRegex && cls.IsRegex && cls.RegexPattern != "" && req.Mode == LocateAuto {
		effectiveReq.Query = cls.RegexPattern
	}

	res := LocateResult{
		EngineMode: e.mode,
		LocateMode: locMode,
		QueryKind:  cls.Kind,
	}
	trace := locateTrace{expand: locMode != LocateRegex && e.ontologyExpansionEnabled()}

	switch e.mode {
	case ModeGraphOnly:
		if err := e.locateGraphOnly(ctx, effectiveReq, locMode, cls, limit, &res, &trace); err != nil {
			return LocateResult{}, err
		}
	case ModeVectorOnly:
		if err := e.locateVectorOnly(ctx, effectiveReq, locMode, limit, &res); err != nil {
			return LocateResult{}, err
		}
	default:
		if err := e.locateHybrid(ctx, effectiveReq, locMode, cls, limit, &res, &trace); err != nil {
			return LocateResult{}, err
		}
	}

	if trace.expand && !trace.exactResolved {
		if err := e.applyOntologyAnchors(ctx, req, locMode, limit, &trace, &res); err != nil {
			return LocateResult{}, err
		}
	}

	res.CKX1 = e.renderLocateCKX1(req, res)
	return res, nil
}

// Flow finds a shortest directed dependency/call path from src to dst within depth hops.
func (e *Engine) Flow(ctx context.Context, src, dst string, depth int) (*graph.FlowResult, error) {
	if e == nil {
		return nil, errors.New("cks.Flow: nil Engine")
	}
	if e.mode == ModeVectorOnly || e.graphQuerier == nil {
		return nil, fmt.Errorf("%w: Flow is unavailable in %s (vector-only) mode; reopen with mode %q (cks) or %q (ckg)",
			ErrModeUnsupported, e.mode, ModeHybrid, ModeGraphOnly)
	}
	res, err := e.graphQuerier.Flow(ctx, src, dst, depth)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Impact computes the reverse-dependency blast radius of target within depth hops.
func (e *Engine) Impact(ctx context.Context, target string, depth int) (*graph.ImpactResult, error) {
	if e == nil {
		return nil, errors.New("cks.Impact: nil Engine")
	}
	if e.mode == ModeVectorOnly || e.graphQuerier == nil {
		return nil, fmt.Errorf("%w: Impact is unavailable in %s (vector-only) mode; reopen with mode %q (cks) or %q (ckg)",
			ErrModeUnsupported, e.mode, ModeHybrid, ModeGraphOnly)
	}
	res, err := e.graphQuerier.Impact(ctx, target, depth)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SearchSemantic runs two-stage INT8+FP32 + FTS5 RRF hybrid search over VectorStore.
func (e *Engine) SearchSemantic(ctx context.Context, query string, opts vector.SearchOptions) ([]vector.SearchHit, error) {
	if e == nil {
		return nil, errors.New("cks.SearchSemantic: nil Engine")
	}
	if e.mode == ModeGraphOnly || e.vectorBuilder == nil {
		return nil, fmt.Errorf("%w: SearchSemantic is unavailable in %s (graph-only) mode; reopen with mode %q (cks) or %q (ckv)",
			ErrModeUnsupported, e.mode, ModeHybrid, ModeVectorOnly)
	}
	return e.vectorBuilder.SearchHybrid(ctx, query, opts)
}

func (e *Engine) locateGraphOnly(ctx context.Context, req LocateRequest, locMode LocateMode, cls router.Classification, limit int, res *LocateResult, trace *locateTrace) error {
	if locMode == LocateSemantic {
		return fmt.Errorf("%w: semantic locate is unavailable in %s (graph-only) mode; reopen with mode %q (cks) or %q (ckv)",
			ErrModeUnsupported, e.mode, ModeHybrid, ModeVectorOnly)
	}
	switch locMode {
	case LocateExact:
		syms, err := e.graphQuerier.LocateExact(ctx, req.Query, limit)
		if err != nil {
			return err
		}
		res.Symbols = filterSymbolsByLayer(syms, req.Layer)
		trace.exactResolved = len(res.Symbols) > 0
	case LocateRegex:
		hits, err := e.graphQuerier.LocateRegex(ctx, req.Query, limit)
		if err != nil {
			return err
		}
		res.RegexHits = hits
	case LocateFTS:
		syms, err := e.searchGraphFTS(ctx, req.Query, req.Layer, limit, trace)
		if err != nil {
			return err
		}
		res.Symbols = syms
	case LocateAuto:
		syms, err := e.locateGraphAuto(ctx, req.Query, cls, req.Layer, limit, trace)
		if err != nil {
			return err
		}
		res.Symbols = syms
	}
	return nil
}

func (e *Engine) locateVectorOnly(ctx context.Context, req LocateRequest, locMode LocateMode, limit int, res *LocateResult) error {
	switch locMode {
	case LocateExact, LocateRegex:
		return fmt.Errorf("%w: %s locate is unavailable in %s (vector-only) mode; use semantic or fts locate, or reopen with mode %q (cks) or %q (ckg)",
			ErrModeUnsupported, locMode, e.mode, ModeHybrid, ModeGraphOnly)
	case LocateFTS:
		hits, err := e.searchVectorFTS(ctx, req, limit)
		if err != nil {
			return err
		}
		res.VectorHits = hits
	case LocateSemantic, LocateAuto:
		hits, err := e.vectorBuilder.SearchHybrid(ctx, req.Query, vector.SearchOptions{
			TopK:         limit,
			SourceKinds:  req.SourceKinds,
			VerifiedOnly: req.VerifiedOnly,
		})
		if err != nil {
			return err
		}
		res.VectorHits = hits
	}
	return nil
}

func (e *Engine) locateHybrid(ctx context.Context, req LocateRequest, locMode LocateMode, cls router.Classification, limit int, res *LocateResult, trace *locateTrace) error {
	switch locMode {
	case LocateExact:
		syms, err := e.graphQuerier.LocateExact(ctx, req.Query, limit)
		if err != nil {
			return err
		}
		res.Symbols = filterSymbolsByLayer(syms, req.Layer)
		trace.exactResolved = len(res.Symbols) > 0
	case LocateRegex:
		hits, err := e.graphQuerier.LocateRegex(ctx, req.Query, limit)
		if err != nil {
			return err
		}
		res.RegexHits = hits
	case LocateFTS:
		syms, err := e.searchGraphFTS(ctx, req.Query, req.Layer, limit, trace)
		if err != nil {
			return err
		}
		vHits, err := e.searchVectorFTS(ctx, req, limit)
		if err != nil {
			return err
		}
		res.Symbols = syms
		res.VectorHits = vHits
	case LocateSemantic:
		vHits, err := e.vectorBuilder.SearchHybrid(ctx, req.Query, vector.SearchOptions{
			TopK:         limit,
			SourceKinds:  req.SourceKinds,
			VerifiedOnly: req.VerifiedOnly,
		})
		if err != nil {
			return err
		}
		res.VectorHits = vHits
	case LocateAuto:
		syms, err := e.locateGraphAuto(ctx, req.Query, cls, req.Layer, limit, trace)
		if err != nil {
			return err
		}
		vHits, err := e.vectorBuilder.SearchHybrid(ctx, req.Query, vector.SearchOptions{
			TopK:         limit,
			SourceKinds:  req.SourceKinds,
			VerifiedOnly: req.VerifiedOnly,
		})
		if err != nil {
			return err
		}
		res.Symbols = syms
		res.VectorHits = vHits
	}
	return nil
}

func (e *Engine) locateGraphAuto(ctx context.Context, query string, cls router.Classification, layer model.Layer, limit int, trace *locateTrace) ([]model.Symbol, error) {
	exact, err := e.graphQuerier.LocateExact(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	exact = filterSymbolsByLayer(exact, layer)
	if len(exact) == 0 && cls.Kind == router.KindExact && len(cls.ExtractedSymbols) > 0 {
		for _, cand := range cls.ExtractedSymbols {
			if strings.EqualFold(cand, strings.TrimSpace(query)) {
				continue
			}
			hits, cErr := e.graphQuerier.LocateExact(ctx, cand, limit)
			if cErr != nil {
				return nil, cErr
			}
			hits = filterSymbolsByLayer(hits, layer)
			exact = append(exact, hits...)
			if len(exact) >= limit {
				break
			}
		}
	}
	trace.exactResolved = len(exact) > 0
	if len(exact) >= limit {
		return exact[:limit], nil
	}

	// Lexical scores matter only when the exact channel missed, because an
	// exact match suppresses ontology expansion.
	ftsTrace := trace
	if trace.exactResolved {
		ftsTrace = nil
	}
	ftsSyms, err := e.searchGraphFTS(ctx, query, layer, limit, ftsTrace)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(exact)+len(ftsSyms))
	out := make([]model.Symbol, 0, min(limit, len(exact)+len(ftsSyms)))
	for _, s := range exact {
		if _, dup := seen[s.SymbolID]; dup {
			continue
		}
		seen[s.SymbolID] = struct{}{}
		out = append(out, s)
	}
	for _, s := range ftsSyms {
		if len(out) >= limit {
			break
		}
		if _, dup := seen[s.SymbolID]; dup {
			continue
		}
		seen[s.SymbolID] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

// searchGraphFTS runs symbol FTS and, when trace is non-nil and expansion may
// apply, records each hit's lexical score for ontology re-ranking.
func (e *Engine) searchGraphFTS(ctx context.Context, query string, layer model.Layer, limit int, trace *locateTrace) ([]model.Symbol, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" || e.graphStore == nil {
		return nil, nil
	}
	viewGen, err := e.graphStore.ActiveViewGen()
	if err != nil {
		return nil, fmt.Errorf("cks.Locate: active view_gen: %w", err)
	}
	if viewGen <= 0 {
		return nil, nil
	}
	hits, err := e.graphStore.SearchSymbolFTS(viewGen, query, layer, limit)
	if err != nil {
		return nil, fmt.Errorf("cks.Locate: symbol FTS: %w", err)
	}
	trace.recordFTS(hits)
	out := make([]model.Symbol, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Symbol)
	}
	return out, nil
}

func (e *Engine) searchVectorFTS(ctx context.Context, req LocateRequest, limit int) ([]vector.SearchHit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Query) == "" || e.vectorStore == nil {
		return nil, nil
	}
	ftsHits, err := e.vectorStore.SearchVectorChunksFTS(req.Query, spi.VectorChunkSearchFilter{
		SourceKinds:  req.SourceKinds,
		VerifiedOnly: req.VerifiedOnly,
		Limit:        limit,
	})
	if err != nil {
		return nil, fmt.Errorf("cks.Locate: vector FTS: %w", err)
	}
	if len(ftsHits) == 0 {
		return nil, nil
	}

	ids := make([]string, 0, len(ftsHits))
	scoreByID := make(map[string]float64, len(ftsHits))
	for _, h := range ftsHits {
		if h.ChunkID == "" {
			continue
		}
		ids = append(ids, h.ChunkID)
		scoreByID[h.ChunkID] = h.Score
	}
	chunks, err := e.vectorStore.GetVectorChunksByIDs(ids)
	if err != nil {
		return nil, fmt.Errorf("cks.Locate: hydrate FTS chunks: %w", err)
	}
	out := make([]vector.SearchHit, 0, len(chunks))
	for _, ch := range chunks {
		if ch.DriftStatus == "quarantined_untrusted" || ch.AuthorType == "quarantined_untrusted" {
			continue
		}
		sc := scoreByID[ch.ChunkID]
		out = append(out, vector.SearchHit{
			Chunk:    ch,
			Score:    sc,
			FTSScore: sc,
		})
	}
	return out, nil
}

func (e *Engine) renderLocateCKX1(req LocateRequest, res LocateResult) string {
	hdrMode := string(res.LocateMode)
	if hdrMode == "" {
		hdrMode = string(e.mode)
	}
	if len(res.RegexHits) > 0 && len(res.Symbols) == 0 && len(res.VectorHits) == 0 {
		hdrMode = string(LocateRegex)
	}

	card := wire.Card{
		Header: wire.Header{
			Tool: "code_locate",
			Mode: hdrMode,
			Extra: map[string]string{
				"engine": string(e.mode),
			},
		},
		Compact: req.Compact,
	}

	seenCoreIDs := make(map[string]struct{}, len(res.Symbols)+len(res.VectorHits))
	for _, sym := range res.Symbols {
		seenCoreIDs[sym.SymbolID] = struct{}{}
		qname := sym.QualifiedName
		if qname == "" {
			qname = sym.Name
		}
		card.Core = append(card.Core, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      qname,
			File:       sym.FilePath,
			StartLine:  sym.StartLine,
			EndLine:    sym.EndLine,
			Authority:  sym.Authority,
			Provenance: sym.Provenance.String(),
		})
	}

	for _, rh := range res.RegexHits {
		card.Core = append(card.Core, wire.CoreSymbol{
			ID:        fmt.Sprintf("regex:%s:%d", rh.FilePath, rh.Line),
			Kind:      "line",
			QName:     rh.FilePath,
			File:      rh.FilePath,
			StartLine: rh.Line,
			EndLine:   rh.Line,
			Match:     rh.Text,
		})
	}

	for _, vh := range res.VectorHits {
		ch := vh.Chunk
		if symID, ok := strings.CutPrefix(ch.ChunkID, codeChunkIDPrefix); ok {
			if _, dup := seenCoreIDs[symID]; dup {
				continue
			}
		}
		if ch.SourceKind == "code" {
			card.Core = append(card.Core, wire.CoreSymbol{
				ID:         ch.ChunkID,
				Kind:       ch.SourceKind,
				QName:      ch.Title,
				File:       ch.SourcePath,
				Authority:  vh.Score,
				Provenance: ch.AuthorType,
			})
			continue
		}
		card.Constraints = append(card.Constraints, wire.Constraint{
			SourceID: ch.ChunkID,
			Role:     ch.SourceKind,
			Verified: strconv.FormatBool(ch.Verified),
			Trust:    ch.AuthorType,
			Summary:  truncateSummary(ch.Title+": "+ch.BodyText, 180),
		})
	}

	if len(res.OntologyHits) == 0 {
		return wire.FormatCard(card)
	}
	doc := wire.BuildCardDocument(card)
	doc.Sections = append(doc.Sections, ontology.AnchorSection(res.OntologyHits))
	return wire.Encode(doc)
}

func parseLocateMode(raw LocateMode) (LocateMode, error) {
	switch LocateMode(strings.ToLower(strings.TrimSpace(string(raw)))) {
	case LocateAuto:
		return LocateAuto, nil
	case LocateExact:
		return LocateExact, nil
	case LocateRegex:
		return LocateRegex, nil
	case LocateFTS:
		return LocateFTS, nil
	case LocateSemantic:
		return LocateSemantic, nil
	default:
		return "", fmt.Errorf("cks.Locate: unsupported locate mode %q (supported: exact, regex, fts, semantic)", raw)
	}
}

func filterSymbolsByLayer(syms []model.Symbol, layer model.Layer) []model.Symbol {
	if layer == "" || len(syms) == 0 {
		return syms
	}
	out := make([]model.Symbol, 0, len(syms))
	for _, s := range syms {
		if s.Layer == layer {
			out = append(out, s)
		}
	}
	return out
}

func truncateSummary(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars]) + "..."
}
