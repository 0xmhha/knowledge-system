package composer

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/0xmhha/knowledge-system/internal/analysis/rules"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/mcp/wire"
	"github.com/0xmhha/knowledge-system/internal/retrieval/router"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

// Options configures a Single-Turn Context Composer Engine.
type Options struct {
	ViewGen             int64
	DefaultBudgetTokens int
	ConfigName          string
}

// Engine executes Single-Turn retrieval, graph walks, safety diagnostics,
// rationale joins, and budgeted CKX1 rendering over SQLite v2 + Vector Bridge.
type Engine struct {
	store               *sqlite.Store
	bridge              *vector.Bridge
	defaultBudgetTokens int
	forcedViewGen       int64
	configName          string

	mu    sync.RWMutex
	cache *viewCache
}

// NewEngine constructs a Composer Engine backed by store and optional vector bridge.
func NewEngine(store *sqlite.Store, bridge *vector.Bridge, opts Options) (*Engine, error) {
	if store == nil {
		return nil, fmt.Errorf("composer.NewEngine: nil sqlite store")
	}
	if bridge == nil {
		bridge = vector.NewBridge(store, nil)
	}
	budget := opts.DefaultBudgetTokens
	if budget <= 0 {
		budget = defaultBudgetTokens
	}
	return &Engine{
		store:               store,
		bridge:              bridge,
		defaultBudgetTokens: budget,
		forcedViewGen:       opts.ViewGen,
		configName:          opts.ConfigName,
	}, nil
}

// Store returns the underlying SQLite v2 store.
func (e *Engine) Store() *sqlite.Store { return e.store }

// Bridge returns the underlying Vector-Graph bridge.
func (e *Engine) Bridge() *vector.Bridge { return e.bridge }

// Refresh invalidates and reloads the cached graph/reach index for the active view_gen.
func (e *Engine) Refresh(ctx context.Context) error {
	e.mu.Lock()
	e.cache = nil
	e.mu.Unlock()
	_, err := e.getCache(ctx)
	return err
}

func (e *Engine) resolveViewGen() (int64, error) {
	if e.forcedViewGen > 0 {
		return e.forcedViewGen, nil
	}
	vg, err := e.store.ActiveViewGen()
	if err != nil {
		return 0, fmt.Errorf("resolve active view_gen: %w", err)
	}
	if vg == 0 {
		return 1, nil
	}
	return vg, nil
}

func (e *Engine) getCache(ctx context.Context) (*viewCache, error) {
	vg, err := e.resolveViewGen()
	if err != nil {
		return nil, err
	}

	e.mu.RLock()
	if e.cache != nil && e.cache.viewGen == vg {
		c := e.cache
		e.mu.RUnlock()
		return c, nil
	}
	e.mu.RUnlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cache != nil && e.cache.viewGen == vg {
		return e.cache, nil
	}
	loaded, err := loadViewCache(ctx, e.store, vg, e.configName)
	if err != nil {
		return nil, err
	}
	e.cache = loaded
	return loaded, nil
}

// --- Request & Response Types ---

// ContextRequest configures ComposeContext (code_context).
type ContextRequest struct {
	Query        string `json:"query"`
	Mode         string `json:"mode,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Layer        string `json:"layer,omitempty"`
	MaxCore      int    `json:"max_core,omitempty"`
	Format       string `json:"format,omitempty"`
}

// AlertItem captures a resolved safety/liveness/logic/security finding.
type AlertItem struct {
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	RuleID      string `json:"rule_id"`
	SymbolQName string `json:"symbol_qname"`
	FileLine    string `json:"file_line"`
	Evidence    string `json:"evidence"`
}

// ConstraintItem captures a bidirectional N:M rationale or 3NF history record.
type ConstraintItem struct {
	SourceID string `json:"source_id"`
	Role     string `json:"role"`
	Verified string `json:"verified"`
	Summary  string `json:"summary"`
}

// EdgeSummary describes a directed edge surfaced in relations or flow.
type EdgeSummary struct {
	Kind       string `json:"kind"`
	SrcQName   string `json:"src_qname"`
	DstQName   string `json:"dst_qname"`
	Line       int    `json:"line"`
	Provenance string `json:"provenance"`
}

// ContextResult is the output of ComposeContext.
type ContextResult struct {
	CKX1          string             `json:"ckx1,omitempty"`
	Card          wire.Card          `json:"card"`
	Abstained     bool               `json:"abstained"`
	AbstainReason string             `json:"abstain_reason,omitempty"`
	QueryKind     router.QueryKind   `json:"query_kind"`
	UsedTokens    int                `json:"used_tokens"`
	BudgetTokens  int                `json:"budget_tokens"`
	ViewGen       int64              `json:"view_gen"`
	CoreSymbols   []model.Symbol     `json:"core_symbols,omitempty"`
	Edges         []EdgeSummary      `json:"edges,omitempty"`
	Alerts        []AlertItem        `json:"alerts,omitempty"`
	Constraints   []ConstraintItem   `json:"constraints,omitempty"`
	RelatedTests  []wire.RelatedTest `json:"related_tests,omitempty"`
	Unknowns      []string           `json:"unknowns,omitempty"`
}

// LocateRequest configures Locate (code_locate).
type LocateRequest struct {
	Query        string `json:"query"`
	Kind         string `json:"kind,omitempty"` // auto | exact | regex | fts | semantic
	Layer        string `json:"layer,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	IncludeTests bool   `json:"include_tests,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// LocateMatch represents one matched symbol or line hit.
type LocateMatch struct {
	Symbol   model.Symbol `json:"symbol"`
	Score    float64      `json:"score"`
	MatchSrc string       `json:"match_src"`
	Line     int          `json:"line,omitempty"`
	Snippet  string       `json:"snippet,omitempty"`
}

// LocateResult is the output of Locate.
type LocateResult struct {
	CKX1          string             `json:"ckx1,omitempty"`
	Card          wire.Card          `json:"card"`
	Abstained     bool               `json:"abstained"`
	AbstainReason string             `json:"abstain_reason,omitempty"`
	QueryKind     router.QueryKind   `json:"query_kind"`
	Matches       []LocateMatch      `json:"matches,omitempty"`
	RelatedTests  []wire.RelatedTest `json:"related_tests,omitempty"`
	UsedTokens    int                `json:"used_tokens"`
}

// FlowRequest configures TraceFlow (code_flow).
type FlowRequest struct {
	From         string `json:"from"`
	To           string `json:"to,omitempty"`
	Direction    string `json:"direction,omitempty"` // forward | backward | both
	Depth        int    `json:"depth,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// FlowResult is the output of TraceFlow.
type FlowResult struct {
	CKX1         string             `json:"ckx1,omitempty"`
	Card         wire.Card          `json:"card"`
	Abstained    bool               `json:"abstained"`
	CoreSymbols  []model.Symbol     `json:"core_symbols,omitempty"`
	Edges        []EdgeSummary      `json:"edges,omitempty"`
	PathSymbols  []model.Symbol     `json:"path_symbols,omitempty"`
	Alerts       []AlertItem        `json:"alerts,omitempty"`
	RelatedTests []wire.RelatedTest `json:"related_tests,omitempty"`
	UsedTokens   int                `json:"used_tokens"`
}

// ImpactRequest configures ComputeImpact (code_impact).
type ImpactRequest struct {
	Target       string `json:"target"`
	Depth        int    `json:"depth,omitempty"`
	IncludeTests bool   `json:"include_tests,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// ImpactResult is the output of ComputeImpact.
type ImpactResult struct {
	CKX1         string             `json:"ckx1,omitempty"`
	Card         wire.Card          `json:"card"`
	Abstained    bool               `json:"abstained"`
	TargetSymbol model.Symbol       `json:"target_symbol,omitempty"`
	D1Callers    []model.Symbol     `json:"d1_callers,omitempty"`
	D2Callers    []model.Symbol     `json:"d2_callers,omitempty"`
	D3Count      int                `json:"d3_count"`
	Truncated    bool               `json:"truncated"`
	Edges        []EdgeSummary      `json:"edges,omitempty"`
	RelatedTests []wire.RelatedTest `json:"related_tests,omitempty"`
	UsedTokens   int                `json:"used_tokens"`
}

// VerifyLogicRequest configures VerifyLogic (code_verify_logic).
type VerifyLogicRequest struct {
	Query        string `json:"query"`
	Category     string `json:"category,omitempty"`
	OnDemandDir  string `json:"on_demand_dir,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// VerifyLogicResult is the output of VerifyLogic.
type VerifyLogicResult struct {
	CKX1         string             `json:"ckx1,omitempty"`
	Card         wire.Card          `json:"card"`
	Abstained    bool               `json:"abstained"`
	CoreSymbols  []model.Symbol     `json:"core_symbols,omitempty"`
	Edges        []EdgeSummary      `json:"edges,omitempty"`
	Alerts       []AlertItem        `json:"alerts,omitempty"`
	Constraints  []ConstraintItem   `json:"constraints,omitempty"`
	RelatedTests []wire.RelatedTest `json:"related_tests,omitempty"`
	UsedTokens   int                `json:"used_tokens"`
}

// RationaleRequest configures GetRationale (code_rationale).
type RationaleRequest struct {
	Target         string `json:"target"`
	BeforeUnix     int64  `json:"before_unix,omitempty"`
	IncludeHistory bool   `json:"include_history,omitempty"`
	BudgetTokens   int    `json:"budget_tokens,omitempty"`
}

// RationaleResult is the output of GetRationale.
type RationaleResult struct {
	CKX1        string           `json:"ckx1,omitempty"`
	Card        wire.Card        `json:"card"`
	Abstained   bool             `json:"abstained"`
	CoreSymbols []model.Symbol   `json:"core_symbols,omitempty"`
	Constraints []ConstraintItem `json:"constraints,omitempty"`
	History     []ConstraintItem `json:"history,omitempty"`
	UsedTokens  int              `json:"used_tokens"`
}

// WorkspaceResult is the output of WorkspaceInfo (code_workspace).
type WorkspaceResult struct {
	CKX1       string              `json:"ckx1,omitempty"`
	Card       wire.Card           `json:"card"`
	ViewGen    int64               `json:"view_gen"`
	Generation model.ViewGeneration `json:"generation"`
	Stats      sqlite.StoreStats   `json:"stats"`
	Manifest   map[string]string   `json:"manifest,omitempty"`
	UsedTokens int                 `json:"used_tokens"`
}

// --- 1. ComposeContext (code_context) ---

// ComposeContext executes the 6-stage Single-Turn Senior Engineer Context Pipeline.
func (e *Engine) ComposeContext(ctx context.Context, req ContextRequest) (*ContextResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}
	layer := model.Layer(strings.TrimSpace(req.Layer))
	if layer == "" {
		layer = model.LayerProduction
	}
	maxCore := req.MaxCore
	if maxCore <= 0 {
		maxCore = 3
	}

	cls := router.Classify(req.Query)
	modeOpts := applyModeOverride(&cls, req.Mode)

	recall, err := e.recallSeeds(ctx, vc, req.Query, cls, layer, modeOpts)
	if err != nil {
		return nil, err
	}

	if shouldAbstain(vc, req.Query, cls, recall, layer) {
		return e.buildAbstainedContextResult(vc, cls, budget), nil
	}

	// Stage 3: Query-Seeded PPR (2-3 hops, production-only).
	seedWeights := make(map[int64]float64)
	for i, cand := range recall.ranked {
		if i >= 8 {
			break
		}
		if sym, ok := vc.byID[cand.ID]; ok && sym.Layer == model.LayerProduction {
			seedWeights[sym.SymPK] = cand.Score + 0.05
		}
	}
	pprScores := score.ComputePPR(vc.prodSymbols, vc.prodEdges, seedWeights, score.DefaultPPROptions())

	coreSyms := selectCoreSymbols(vc, cls, recall, pprScores, maxCore)
	if len(coreSyms) == 0 {
		return e.buildAbstainedContextResult(vc, cls, budget), nil
	}

	// Collect surrounding edges (IN & OUT), VTA vs CHA filtered, and test-layer isolation.
	relations, edgeSummaries, neighborSyms, relatedTests, unknownNotes := collectNeighborhood(vc, e.store, coreSyms, pprScores)

	// Stage 4: Safety / Liveness / Logic / Security Findings on Core Symbols
	// (expanding to 1-hop writers/callers only when core symbols are data fields/types with 0 direct findings).
	alerts, wireAlerts := collectCoreAlerts(vc, coreSyms, neighborSyms)

	// Stage 5: Bidirectional N:M Constraints & 3NF Change History.
	constraints, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, cls.NeedsRationale, true, 0)

	// Stage 6: Line-Anchored Top-K Bodies + AST-Elided Relations + Budgeted CKX1.
	cardCore := make([]wire.CoreSymbol, 0, len(coreSyms))
	bodies := make([]wire.BodyBlock, 0, len(coreSyms))
	for i, sym := range coreSyms {
		cardCore = append(cardCore, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      canonicalDisplayQName(sym),
			File:       sym.FilePath,
			Span:       formatSpan(sym),
			StartLine:  sym.StartLine,
			EndLine:    sym.EndLine,
			Authority:  vc.hitsEffectiveScore(sym),
			Provenance: sym.Provenance.String(),
		})
		maxLines := 75
		if i > 0 {
			maxLines = 45
		}
		if bb, ok := buildAnchoredBody(vc, e.store, sym, maxLines); ok {
			bodies = append(bodies, bb)
		}
	}

	unknowns := collectUnknowns(vc, coreSyms, unknownNotes)
	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_context",
			Mode:   string(cls.Kind),
			Layer:  string(layer),
			Config: vc.configName,
		},
		Core:         cardCore,
		Bodies:       bodies,
		Relations:    relations,
		Alerts:       wireAlerts,
		Constraints:  wireConstraints,
		RelatedTests: relatedTests,
		Unknowns:     unknowns,
	}

	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &ContextResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		QueryKind:    cls.Kind,
		UsedTokens:   used,
		BudgetTokens: budget,
		ViewGen:      vc.viewGen,
		CoreSymbols:  coreSyms,
		Edges:        edgeSummaries,
		Alerts:       alerts,
		Constraints:  constraints,
		RelatedTests: finalCard.RelatedTests,
		Unknowns:     finalCard.Unknowns,
	}, nil
}

func (e *Engine) buildAbstainedContextResult(vc *viewCache, cls router.Classification, budget int) *ContextResult {
	reason := "ABSTAINED: symbol/API not found in indexed workspace"
	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_context",
			Mode:   string(cls.Kind),
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
		},
		Unknowns: []string{reason},
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &ContextResult{
		CKX1:          ckx1,
		Card:          finalCard,
		Abstained:     true,
		AbstainReason: reason,
		QueryKind:     cls.Kind,
		UsedTokens:    used,
		BudgetTokens:  budget,
		ViewGen:       vc.viewGen,
		Unknowns:      []string{reason},
	}
}

// --- 2. Locate (code_locate) ---

// Locate performs production-first multi-channel symbol & regex search.
func (e *Engine) Locate(ctx context.Context, req LocateRequest) (*LocateResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	layer := model.Layer(strings.TrimSpace(req.Layer))
	if layer == "" {
		layer = model.LayerProduction
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}

	cls := router.Classify(req.Query)
	var modeOpts recallModeOpts
	if req.Kind != "" && req.Kind != "auto" {
		modeOpts = applyModeOverride(&cls, req.Kind)
	}

	recall, err := e.recallSeeds(ctx, vc, req.Query, cls, layer, modeOpts)
	if err != nil {
		return nil, err
	}

	if shouldAbstain(vc, req.Query, cls, recall, layer) {
		reason := "ABSTAINED: no matching symbol or pattern in indexed workspace"
		card := wire.Card{
			Header: wire.Header{
				Tool:   "code_locate",
				Mode:   string(cls.Kind),
				Layer:  string(layer),
				Config: vc.configName,
			},
			Unknowns: []string{reason},
		}
		ckx1, finalCard, used := renderBudgetedCard(card, budget)
		return &LocateResult{
			CKX1:          ckx1,
			Card:          finalCard,
			Abstained:     true,
			AbstainReason: reason,
			QueryKind:     cls.Kind,
			UsedTokens:    used,
		}, nil
	}

	matches := make([]LocateMatch, 0, min(limit, len(recall.ranked)))
	cardCore := make([]wire.CoreSymbol, 0, min(limit, len(recall.ranked)))
	var bodies []wire.BodyBlock
	matchedPKs := make(map[int64]bool)

	if cls.IsRegex && len(recall.regexMatches) > 0 {
		seenSym := make(map[int64]bool)
		for _, rm := range recall.regexMatches {
			var sym model.Symbol
			if rm.Symbol != nil {
				sym = *rm.Symbol
			} else {
				sym = model.Symbol{
					SymbolID:      fmt.Sprintf("line:%s:%d", rm.FilePath, rm.Line),
					Kind:          "line",
					QualifiedName: rm.FilePath,
					FilePath:      rm.FilePath,
					StartLine:     rm.Line,
					EndLine:       rm.Line,
					Layer:         layer,
					Provenance:    model.TierASTStructural,
				}
			}
			matches = append(matches, LocateMatch{
				Symbol:   sym,
				Score:    1.0,
				MatchSrc: "regex_trigram",
				Line:     rm.Line,
				Snippet:  rm.LineText,
			})
			if !seenSym[sym.SymPK] || sym.SymPK == 0 {
				seenSym[sym.SymPK] = true
				matchedPKs[sym.SymPK] = true
				cardCore = append(cardCore, wire.CoreSymbol{
					ID:         sym.SymbolID,
					Kind:       sym.Kind,
					QName:      canonicalDisplayQName(sym),
					File:       rm.FilePath,
					Span:       fmt.Sprintf("%d-%d", rm.Line, rm.Line),
					StartLine:  rm.Line,
					EndLine:    rm.Line,
					Authority:  vc.hitsEffectiveScore(sym),
					Provenance: sym.Provenance.String(),
				})
				bodies = append(bodies, wire.AnchorBody(rm.FilePath, rm.Line, rm.LineText))
			}
			if len(matches) >= limit {
				break
			}
		}
	} else {
		for i, c := range recall.ranked {
			if i >= limit {
				break
			}
			sym, ok := vc.byID[c.ID]
			if !ok {
				continue
			}
			matchedPKs[sym.SymPK] = true
			srcTag := "hybrid"
			if recall.exactPKs[sym.SymPK] {
				srcTag = "exact"
			}
			matches = append(matches, LocateMatch{
				Symbol:   sym,
				Score:    c.Score,
				MatchSrc: srcTag,
				Line:     sym.StartLine,
				Snippet:  sym.Signature,
			})
			cardCore = append(cardCore, wire.CoreSymbol{
				ID:         sym.SymbolID,
				Kind:       sym.Kind,
				QName:      canonicalDisplayQName(sym),
				File:       sym.FilePath,
				Span:       formatSpan(sym),
				StartLine:  sym.StartLine,
				EndLine:    sym.EndLine,
				Authority:  vc.hitsEffectiveScore(sym),
				Provenance: sym.Provenance.String(),
			})
			if len(bodies) < 3 {
				if bb, ok := buildAnchoredBody(vc, e.store, sym, 60); ok {
					bodies = append(bodies, bb)
				}
			}
		}
	}

	var relTests []wire.RelatedTest
	if req.IncludeTests || len(matches) > 0 {
		relTests = collectRelatedTests(vc, matchedPKs)
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_locate",
			Mode:   string(cls.Kind),
			Layer:  string(layer),
			Config: vc.configName,
		},
		Core:         cardCore,
		Bodies:       bodies,
		RelatedTests: relTests,
		Unknowns:     []string{"0 unresolved locate gaps"},
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &LocateResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		QueryKind:    cls.Kind,
		Matches:      matches,
		RelatedTests: finalCard.RelatedTests,
		UsedTokens:   used,
	}, nil
}

// --- 3. TraceFlow (code_flow) ---

// TraceFlow traces execution/call/dispatch/concurrency flows from req.From
// (and shortest ALT path to req.To when provided).
func (e *Engine) TraceFlow(ctx context.Context, req FlowRequest) (*FlowResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}
	depth := req.Depth
	if depth <= 0 {
		depth = 3
	}
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	if dir == "" {
		dir = "both"
	}

	cls := router.Classify(req.From)
	recall, err := e.recallSeeds(ctx, vc, req.From, cls, model.LayerProduction, recallModeOpts{})
	if err != nil {
		return nil, err
	}
	if shouldAbstain(vc, req.From, cls, recall, model.LayerProduction) {
		return abstainedFlowResult(vc, budget, "ABSTAINED: flow source symbol not found in indexed workspace"), nil
	}

	var coreSyms []model.Symbol
	for _, c := range recall.ranked {
		if sym, ok := vc.byID[c.ID]; ok && sym.Layer == model.LayerProduction {
			coreSyms = append(coreSyms, sym)
			// When an exact qualified seed matched, trace from that exact seed
			// rather than pulling unrelated same-name symbols from other packages.
			if len(recall.exactPKs) > 0 && recall.exactPKs[sym.SymPK] {
				break
			}
			if len(coreSyms) >= 2 {
				break
			}
		}
	}
	if len(coreSyms) == 0 {
		return abstainedFlowResult(vc, budget, "ABSTAINED: flow source symbol not found in indexed workspace"), nil
	}

	var pathSyms []model.Symbol
	var pathEdges []EdgeSummary
	var pathRelations []wire.Relation

	if strings.TrimSpace(req.To) != "" {
		toCls := router.Classify(req.To)
		toRecall, err := e.recallSeeds(ctx, vc, req.To, toCls, model.LayerProduction, recallModeOpts{})
		if err == nil && len(toRecall.ranked) > 0 {
			if toSym, ok := vc.byID[toRecall.ranked[0].ID]; ok {
				pks, _, found := score.ALTSearchPath(vc.prodOutAdj, vc.reachByPK, coreSyms[0].SymPK, toSym.SymPK, 0)
				if found {
					for i, pk := range pks {
						if sym, ok := vc.byPK[pk]; ok {
							pathSyms = append(pathSyms, sym)
						}
						if i+1 < len(pks) {
							u, v := pks[i], pks[i+1]
							for _, edge := range vc.edgesBySrc[u] {
								if edge.DstPK == v {
									srcS := vc.byPK[u]
									dstS := vc.byPK[v]
									pathEdges = append(pathEdges, EdgeSummary{
										Kind:       edge.KindID.String(),
										SrcQName:   canonicalDisplayQName(srcS),
										DstQName:   canonicalDisplayQName(dstS),
										Line:       edge.Line,
										Provenance: formatProvenance(edge),
									})
									pathRelations = append(pathRelations, wire.Relation{
										Dir:           "OUT",
										Edge:          edge.KindID.String(),
										Provenance:    formatProvenance(edge),
										FromLine:      edge.Line,
										TargetQName:   canonicalDisplayQName(dstS),
										File:          dstS.FilePath,
										Span:          formatSpan(dstS),
										ElidedSummary: buildElidedSummary(vc, e.store, dstS, edge.Line),
									})
									break
								}
							}
						}
					}
				}
			}
		}
	}

	// BFS flow expansion from coreSyms up to depth hops (VTA-filtered).
	relations, edgeSummaries, neighborSyms, relatedTests, unknownNotes := walkFlowGraph(vc, e.store, coreSyms, dir, depth)
	if len(pathRelations) > 0 {
		relations = append(pathRelations, relations...)
		edgeSummaries = append(pathEdges, edgeSummaries...)
	}

	alerts, wireAlerts := collectCoreAlerts(vc, coreSyms, neighborSyms)

	cardCore := make([]wire.CoreSymbol, 0, len(coreSyms))
	bodies := make([]wire.BodyBlock, 0, len(coreSyms))
	for i, sym := range coreSyms {
		cardCore = append(cardCore, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      canonicalDisplayQName(sym),
			File:       sym.FilePath,
			Span:       formatSpan(sym),
			StartLine:  sym.StartLine,
			EndLine:    sym.EndLine,
			Authority:  vc.hitsEffectiveScore(sym),
			Provenance: sym.Provenance.String(),
		})
		if i < 2 {
			if bb, ok := buildAnchoredBody(vc, e.store, sym, 80); ok {
				bodies = append(bodies, bb)
			}
		}
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_flow",
			Mode:   dir,
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
		},
		Core:         cardCore,
		Bodies:       bodies,
		Relations:    relations,
		Alerts:       wireAlerts,
		RelatedTests: relatedTests,
		Unknowns:     collectUnknowns(vc, coreSyms, unknownNotes),
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &FlowResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		CoreSymbols:  coreSyms,
		Edges:        edgeSummaries,
		PathSymbols:  pathSyms,
		Alerts:       alerts,
		RelatedTests: finalCard.RelatedTests,
		UsedTokens:   used,
	}, nil
}

// --- 4. ComputeImpact (code_impact) ---

// ComputeImpact performs a sub-2ms blast-radius lookup via precomputed reach_index.
func (e *Engine) ComputeImpact(ctx context.Context, req ImpactRequest) (*ImpactResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}
	depth := req.Depth
	if depth <= 0 {
		depth = 3
	}

	targetSym, ok := resolveSingleTargetFast(vc, req.Target)
	if !ok {
		reason := "ABSTAINED: impact target symbol not found in indexed workspace"
		card := wire.Card{
			Header:   wire.Header{Tool: "code_impact", Mode: "impact", Layer: "production", Config: vc.configName},
			Unknowns: []string{reason},
		}
		ckx1, finalCard, used := renderBudgetedCard(card, budget)
		return &ImpactResult{CKX1: ckx1, Card: finalCard, Abstained: true, UsedTokens: used}, nil
	}

	reach, hasReach := vc.reachByPK[targetSym.SymPK]
	if !hasReach {
		if r, okDB, dbErr := e.store.GetReach(vc.viewGen, targetSym.SymPK); dbErr == nil && okDB {
			reach = r
			hasReach = true
		}
	}

	d1Set := make(map[int64]bool, len(reach.D1PKs))
	d1Callers := make([]model.Symbol, 0, len(reach.D1PKs))
	for _, pk := range reach.D1PKs {
		d1Set[pk] = true
		if s, ok := vc.byPK[pk]; ok {
			d1Callers = append(d1Callers, s)
		}
	}
	if !hasReach {
		// Fallback to direct incoming edges when reach_index has not been computed.
		for _, edge := range vc.edgesByDst[targetSym.SymPK] {
			if edge.IsCrossLayer || edge.KindID == model.EdgeTests {
				continue
			}
			if !d1Set[edge.SrcPK] {
				d1Set[edge.SrcPK] = true
				if s, ok := vc.byPK[edge.SrcPK]; ok {
					d1Callers = append(d1Callers, s)
				}
			}
		}
	}

	var d2Callers []model.Symbol
	if depth >= 2 {
		for _, pk := range reach.D2PKs {
			if s, ok := vc.byPK[pk]; ok {
				d2Callers = append(d2Callers, s)
			}
		}
	}

	edgeByCaller := make(map[int64]model.Edge)
	for _, edge := range vc.edgesByDst[targetSym.SymPK] {
		if !edge.IsCrossLayer && edge.KindID != model.EdgeTests {
			if _, exists := edgeByCaller[edge.SrcPK]; !exists {
				edgeByCaller[edge.SrcPK] = edge
			}
		}
	}

	relations := make([]wire.Relation, 0, len(d1Callers)+len(d2Callers))
	edgeSummaries := make([]EdgeSummary, 0, len(d1Callers))
	targetQName := canonicalDisplayQName(targetSym)

	for _, caller := range d1Callers {
		edge, hasEdge := edgeByCaller[caller.SymPK]
		edgeName := "calls"
		prov := caller.Provenance.String()
		line := caller.StartLine
		if hasEdge {
			edgeName = edge.KindID.String()
			prov = formatProvenance(edge)
			line = edge.Line
		}
		callerQName := canonicalDisplayQName(caller)
		edgeSummaries = append(edgeSummaries, EdgeSummary{
			Kind:       edgeName,
			SrcQName:   callerQName,
			DstQName:   targetQName,
			Line:       line,
			Provenance: prov,
		})
		relations = append(relations, wire.Relation{
			Dir:           "IN",
			Edge:          edgeName,
			Provenance:    prov,
			FromLine:      line,
			TargetQName:   callerQName,
			File:          caller.FilePath,
			Span:          formatSpan(caller),
			ElidedSummary: caller.Signature,
		})
	}
	for _, caller := range d2Callers {
		if len(relations) >= 24 {
			break
		}
		relations = append(relations, wire.Relation{
			Dir:           "IN",
			Edge:          "d2_dependent",
			Provenance:    caller.Provenance.String(),
			FromLine:      caller.StartLine,
			TargetQName:   canonicalDisplayQName(caller),
			File:          caller.FilePath,
			Span:          formatSpan(caller),
			ElidedSummary: caller.Signature,
		})
	}

	var relTests []wire.RelatedTest
	if req.IncludeTests {
		relTests = collectRelatedTests(vc, map[int64]bool{targetSym.SymPK: true})
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_impact",
			Mode:   fmt.Sprintf("d%d", depth),
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
			Extra: map[string]string{
				"d1": strconv.Itoa(len(d1Callers)),
				"d2": strconv.Itoa(len(reach.D2PKs)),
				"d3": strconv.Itoa(reach.D3Count),
			},
		},
		Core: []wire.CoreSymbol{{
			ID:         targetSym.SymbolID,
			Kind:       targetSym.Kind,
			QName:      targetQName,
			File:       targetSym.FilePath,
			Span:       formatSpan(targetSym),
			StartLine:  targetSym.StartLine,
			EndLine:    targetSym.EndLine,
			Authority:  vc.hitsEffectiveScore(targetSym),
			Provenance: targetSym.Provenance.String(),
		}},
		Relations:    relations,
		RelatedTests: relTests,
		Unknowns:     collectUnknowns(vc, []model.Symbol{targetSym}, nil),
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &ImpactResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		TargetSymbol: targetSym,
		D1Callers:    d1Callers,
		D2Callers:    d2Callers,
		D3Count:      reach.D3Count,
		Truncated:    reach.Truncated,
		Edges:        edgeSummaries,
		RelatedTests: finalCard.RelatedTests,
		UsedTokens:   used,
	}, nil
}

// --- 5. VerifyLogic (code_verify_logic) ---

// VerifyLogic retrieves deterministic safety/liveness/logic/security findings
// (and optional on-demand rules.Analyzer findings) plus core source & constraints.
func (e *Engine) VerifyLogic(ctx context.Context, req VerifyLogicRequest) (*VerifyLogicResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}

	cls := router.Classify(req.Query)
	cls.NeedsSafetyCheck = true
	recall, err := e.recallSeeds(ctx, vc, req.Query, cls, model.LayerProduction, recallModeOpts{})
	if err != nil {
		return nil, err
	}
	if shouldAbstain(vc, req.Query, cls, recall, model.LayerProduction) {
		return abstainedVerifyLogicResult(vc, budget, "ABSTAINED: verification target not found in indexed workspace"), nil
	}

	seedWeights := make(map[int64]float64)
	for i, c := range recall.ranked {
		if i >= 6 {
			break
		}
		if s, ok := vc.byID[c.ID]; ok && s.Layer == model.LayerProduction {
			seedWeights[s.SymPK] = c.Score + 0.05
		}
	}
	ppr := score.ComputePPR(vc.prodSymbols, vc.prodEdges, seedWeights, score.DefaultPPROptions())
	coreSyms := selectCoreSymbols(vc, cls, recall, ppr, 3)
	if len(coreSyms) == 0 {
		return abstainedVerifyLogicResult(vc, budget, "ABSTAINED: verification target not found in indexed workspace"), nil
	}

	relations, edgeSummaries, neighborSyms, relatedTests, unknownNotes := collectNeighborhood(vc, e.store, coreSyms, ppr)

	alerts, wireAlerts := collectCoherentCoreAlerts(vc, cls, coreSyms, neighborSyms, req.Category)
	if len(alerts) == 0 && req.OnDemandDir != "" {
		onDemand, odErr := (&rules.Analyzer{}).AnalyzePackageDir(req.OnDemandDir)
		if odErr == nil {
			coreFiles := make(map[string]bool)
			for _, s := range coreSyms {
				if s.FilePath != "" {
					coreFiles[filepath.ToSlash(s.FilePath)] = true
				}
			}
			for _, f := range onDemand {
				if req.Category != "" && !strings.EqualFold(f.Category, req.Category) {
					continue
				}
				fp := filepath.ToSlash(f.FilePath)
				matchedFile := len(coreFiles) == 0
				for cf := range coreFiles {
					if strings.HasSuffix(fp, cf) {
						matchedFile = true
						break
					}
				}
				if !matchedFile {
					continue
				}
				fl := fmt.Sprintf("%s:%d", fp, f.FileLine)
				alerts = append(alerts, AlertItem{
					Severity:    f.Severity,
					Category:    f.Category,
					RuleID:      f.RuleID,
					SymbolQName: f.SymbolQName,
					FileLine:    fl,
					Evidence:    f.Evidence,
				})
				wireAlerts = append(wireAlerts, wire.Alert{
					Severity: strings.ToUpper(f.Severity),
					Category: strings.ToUpper(f.Category),
					RuleID:   f.RuleID,
					FileLine: fl,
					Evidence: f.Evidence,
				})
			}
		}
	}

	constraints, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, true, true, 0)

	cardCore := make([]wire.CoreSymbol, 0, len(coreSyms))
	bodies := make([]wire.BodyBlock, 0, len(coreSyms))
	for i, sym := range coreSyms {
		cardCore = append(cardCore, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      canonicalDisplayQName(sym),
			File:       sym.FilePath,
			Span:       formatSpan(sym),
			StartLine:  sym.StartLine,
			EndLine:    sym.EndLine,
			Authority:  vc.hitsEffectiveScore(sym),
			Provenance: sym.Provenance.String(),
		})
		if i < 3 {
			if bb, ok := buildAnchoredBody(vc, e.store, sym, 80); ok {
				bodies = append(bodies, bb)
			}
		}
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_verify_logic",
			Mode:   string(cls.Kind),
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
		},
		Core:         cardCore,
		Bodies:       bodies,
		Relations:    relations,
		Alerts:       wireAlerts,
		Constraints:  wireConstraints,
		RelatedTests: relatedTests,
		Unknowns:     collectUnknowns(vc, coreSyms, unknownNotes),
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &VerifyLogicResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		CoreSymbols:  coreSyms,
		Edges:        edgeSummaries,
		Alerts:       alerts,
		Constraints:  constraints,
		RelatedTests: finalCard.RelatedTests,
		UsedTokens:   used,
	}, nil
}

// --- 6. GetRationale (code_rationale) ---

// GetRationale resolves bidirectional N:M chunk_symbol_links constraints/policies
// and 3NF change_requests history for req.Target.
func (e *Engine) GetRationale(ctx context.Context, req RationaleRequest) (*RationaleResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := req.BudgetTokens
	if budget <= 0 {
		budget = e.defaultBudgetTokens
	}

	cls := router.Classify(req.Target)
	cls.NeedsRationale = true
	recall, err := e.recallSeeds(ctx, vc, req.Target, cls, model.LayerProduction, recallModeOpts{})
	if err != nil {
		return nil, err
	}
	if shouldAbstain(vc, req.Target, cls, recall, model.LayerProduction) {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	var coreSyms []model.Symbol
	for _, c := range recall.ranked {
		if sym, ok := vc.byID[c.ID]; ok && sym.Layer == model.LayerProduction {
			coreSyms = append(coreSyms, sym)
			if len(coreSyms) >= 3 {
				break
			}
		}
	}
	if len(coreSyms) == 0 {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	allItems, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, true, req.IncludeHistory, req.BeforeUnix)
	var constraints, history []ConstraintItem
	for _, it := range allItems {
		if it.Role == "changes" || strings.HasPrefix(it.SourceID, "pr:") || strings.HasPrefix(it.SourceID, "commit:") {
			history = append(history, it)
		} else {
			constraints = append(constraints, it)
		}
	}

	cardCore := make([]wire.CoreSymbol, 0, len(coreSyms))
	for _, sym := range coreSyms {
		cardCore = append(cardCore, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      canonicalDisplayQName(sym),
			File:       sym.FilePath,
			Span:       formatSpan(sym),
			StartLine:  sym.StartLine,
			EndLine:    sym.EndLine,
			Authority:  vc.hitsEffectiveScore(sym),
			Provenance: sym.Provenance.String(),
		})
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_rationale",
			Mode:   "rationale",
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
		},
		Core:        cardCore,
		Constraints: wireConstraints,
		Unknowns:    collectUnknowns(vc, coreSyms, nil),
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &RationaleResult{
		CKX1:        ckx1,
		Card:        finalCard,
		Abstained:   false,
		CoreSymbols: coreSyms,
		Constraints: constraints,
		History:     history,
		UsedTokens:  used,
	}, nil
}

// --- 7. WorkspaceInfo (code_workspace) ---

// WorkspaceInfo reports active view_gen, layer counts, index coverage, and freshness.
func (e *Engine) WorkspaceInfo(ctx context.Context) (*WorkspaceResult, error) {
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	stats, err := e.store.Stats(vc.viewGen)
	if err != nil {
		return nil, fmt.Errorf("workspace stats: %w", err)
	}
	vg, err := e.store.GetViewGen(vc.viewGen)
	if err != nil {
		vg = model.ViewGeneration{ViewGen: vc.viewGen, State: "active"}
	}
	manifest, err := e.store.GetManifest()
	if err != nil {
		manifest = map[string]string{}
	}

	doc := wire.Document{
		Header: wire.Header{
			Tool:   "code_workspace",
			Mode:   "info",
			Layer:  "all",
			Config: vc.configName,
			Extra: map[string]string{
				"view_gen": strconv.FormatInt(vc.viewGen, 10),
				"state":    vg.State,
			},
		},
		Sections: []wire.Section{
			{
				Name:    "workspace",
				Comment: "ACTIVE_WORKSPACE_STATS",
				Fields:  []string{"metric", "value"},
				Rows: [][]string{
					{"view_gen", strconv.FormatInt(stats.ViewGen, 10)},
					{"state", vg.State},
					{"commit_sha", vg.CommitSHA},
					{"file_blobs", strconv.Itoa(stats.FileBlobs)},
					{"symbols_total", strconv.Itoa(stats.Symbols)},
					{"symbols_production", strconv.Itoa(stats.SymbolsByLayer[model.LayerProduction])},
					{"symbols_test", strconv.Itoa(stats.SymbolsByLayer[model.LayerTest])},
					{"symbols_generated", strconv.Itoa(stats.SymbolsByLayer[model.LayerGenerated])},
					{"symbols_outside", strconv.Itoa(stats.SymbolsByLayer[model.LayerOutside])},
					{"edges", strconv.Itoa(stats.Edges)},
					{"stmt_facts", strconv.Itoa(stats.StmtFacts)},
					{"reach_entries", strconv.Itoa(stats.ReachEntries)},
					{"safety_findings", strconv.Itoa(stats.SafetyFindings)},
					{"vector_chunks", strconv.Itoa(stats.VectorChunks)},
					{"chunk_symbol_links", strconv.Itoa(stats.ChunkSymbolLinks)},
					{"change_requests", strconv.Itoa(stats.ChangeRequests)},
					{"unresolved_refs", strconv.Itoa(stats.UnresolvedRefs)},
				},
			},
		},
		Unknowns: []string{fmt.Sprintf("%d total unresolved_refs in workspace", stats.UnresolvedRefs)},
	}
	ckx1 := wire.Encode(doc)
	used := EstimateTokens(ckx1)
	doc.Header.UsedTokens = used
	ckx1 = wire.Encode(doc)
	return &WorkspaceResult{
		CKX1:       ckx1,
		Card:       wire.Card{Header: doc.Header, Unknowns: doc.Unknowns},
		ViewGen:    vc.viewGen,
		Generation: vg,
		Stats:      stats,
		Manifest:   manifest,
		UsedTokens: used,
	}, nil
}

// --- Multi-Channel Seed Recall & Graph Expansion Helpers ---

type recallBundle struct {
	ranked        []vector.FusedCandidate
	exactPKs      map[int64]bool
	suppressedPKs map[int64]bool
	regexMatches  []RegexMatch
	vectorHits    []vector.VectorHit
}

type recallModeOpts struct {
	SkipExact bool
	VectorMin float64
}

func applyModeOverride(cls *router.Classification, mode string) recallModeOpts {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		return recallModeOpts{}
	case "exact":
		cls.Kind = router.KindExact
		cls.Alpha = 0.85
	case "regex":
		cls.Kind = router.KindRegex
		cls.IsRegex = true
		cls.Alpha = 0.85
	case "fts":
		cls.Kind = router.KindNL
		cls.Alpha = 0.85
		return recallModeOpts{SkipExact: true}
	case "semantic":
		cls.Kind = router.KindNL
		cls.Alpha = 0.25
		return recallModeOpts{SkipExact: true, VectorMin: 0.15}
	case "nl":
		cls.Kind = router.KindNL
		cls.Alpha = 0.30
	case "multi_hop", "flow", "execution_flow":
		cls.Kind = router.KindMultiHop
		cls.Alpha = 0.55
	case "root_cause":
		cls.Kind = router.KindRootCause
		cls.NeedsSafetyCheck = true
		cls.Alpha = 0.45
	case "security", "security_taint":
		cls.Kind = router.KindSecurity
		cls.NeedsSafetyCheck = true
		cls.Alpha = 0.45
	case "rationale":
		cls.Kind = router.KindRationale
		cls.NeedsRationale = true
		cls.Alpha = 0.45
	}
	return recallModeOpts{}
}

func (e *Engine) recallSeeds(ctx context.Context, vc *viewCache, query string, cls router.Classification, layer model.Layer, opts recallModeOpts) (recallBundle, error) {
	out := recallBundle{
		exactPKs:      make(map[int64]bool),
		suppressedPKs: make(map[int64]bool),
	}

	lexScores := make(map[string]float64)
	vecScores := make(map[string]float64)
	graphScores := make(map[string]float64)
	meta := make(map[string]vector.CandidateMeta)

	addCandidate := func(sym model.Symbol, lex, vec float64, isExact bool) {
		if sym.SymbolID == "" || sym.Kind == "file" || sym.Kind == "module" {
			return
		}
		if out.suppressedPKs[sym.SymPK] {
			return
		}
		if layer == model.LayerProduction && sym.Layer != model.LayerProduction && sym.Layer != model.LayerOutside {
			return
		}
		if sym.Layer == model.LayerTest || sym.Layer == model.LayerGenerated {
			if layer == model.LayerProduction {
				return
			}
		}
		if lex > lexScores[sym.SymbolID] {
			lexScores[sym.SymbolID] = lex
		}
		if vec > vecScores[sym.SymbolID] {
			vecScores[sym.SymbolID] = vec
		}
		eff := vc.hitsEffectiveScore(sym)
		if eff > graphScores[sym.SymbolID] {
			graphScores[sym.SymbolID] = eff
		}
		if isExact {
			out.exactPKs[sym.SymPK] = true
		}
		meta[sym.SymbolID] = vector.CandidateMeta{
			FilePath:   sym.FilePath,
			Provenance: sym.Provenance,
		}
	}

	// Channel A: Regex + Trigram prefilter.
	if cls.IsRegex {
		pat := cls.RegexPattern
		if pat == "" {
			pat = strings.TrimSpace(query)
		}
		rms, err := vc.matchRegexViaTrigrams(e.store, pat, layer, 100)
		if err != nil {
			return out, err
		}
		out.regexMatches = rms
		for _, rm := range rms {
			if rm.Symbol != nil {
				addCandidate(*rm.Symbol, 1.0, 0, true)
			}
		}
	}

	// Channel B: Tier-0 Exact Symbol Lookup on ExtractedSymbols (+ single-token query).
	if !opts.SkipExact {
		searchIdents := append([]string(nil), cls.ExtractedSymbols...)
		trimmedQ := strings.TrimSpace(query)
		if len(searchIdents) == 0 && trimmedQ != "" && !strings.ContainsAny(trimmedQ, " \t\n") {
			searchIdents = append(searchIdents, trimmedQ)
		}
		for _, ident := range searchIdents {
			matches, suppressed := lookupSymbolCandidates(vc, ident, layer, cls.Kind == router.KindExact)
			for _, pk := range suppressed {
				out.suppressedPKs[pk] = true
			}
			for _, m := range matches {
				addCandidate(m.sym, m.score, 0, true)
			}
		}
	}

	// Channel C: Declaration-Only FTS5 + In-Memory Token & Source-Body Lexical Scoring.
	if ftsHits, err := e.store.SearchSymbolFTS(vc.viewGen, query, layer, 30); err == nil {
		for _, h := range ftsHits {
			addCandidate(h.Symbol, 0.45+0.40*h.Score, 0, false)
		}
	}
	scoreTokenOverlap(vc, e.store, query, cls, layer, addCandidate)

	// Channel D: Safety-Findings-Aware Boost when NeedsSafetyCheck is active.
	if cls.NeedsSafetyCheck {
		scoreSafetyFindingsChannel(vc, query, layer, addCandidate)
	}

	// Channel E: Vector KNN via Bridge + N:M Linked Symbols.
	if e.bridge != nil {
		vecMin := opts.VectorMin
		if vecMin <= 0 {
			vecMin = 0.22
		}
		if vHits, err := e.bridge.SearchVectorKNN(ctx, query, vector.SearchOptions{TopK: 15, MinScore: vecMin}); err == nil {
			out.vectorHits = vHits
			for _, vh := range vHits {
				boost := vh.Score
				if vh.Chunk.Verified {
					boost += 0.15
				}
				for _, symID := range vh.LinkedSymbolIDs {
					if sym, ok := vc.byID[symID]; ok {
						addCandidate(sym, 0, boost, false)
					}
				}
			}
		}
	}

	alpha := cls.Alpha
	out.ranked = vector.FuseHybridWithMeta(lexScores, vecScores, graphScores, string(cls.Kind), meta, vector.FusionOptions{
		OverrideAlpha: &alpha,
		MaxPerFile:    6,
	})
	return out, nil
}

type scoredSym struct {
	sym   model.Symbol
	score float64
}

func lookupSymbolCandidates(vc *viewCache, ident string, layer model.Layer, isExactKind bool) ([]scoredSym, []int64) {
	norm := stripGenericParams(strings.TrimSpace(ident))
	if norm == "" {
		return nil, nil
	}

	// 1. Canonical SymbolID match.
	if sym, ok := vc.byID[norm]; ok {
		if layer == "" || sym.Layer == layer {
			return []scoredSym{{sym: sym, score: 1.5}}, nil
		}
	}

	// 2. QualifiedName exact match (including normalized receiver variants).
	var qMatches []model.Symbol
	for _, v := range qnameVariants(norm) {
		if syms, ok := vc.byQName[v]; ok {
			for _, s := range syms {
				if layer == "" || s.Layer == layer {
					qMatches = append(qMatches, s)
				}
			}
		}
	}

	// 3. Parse qualifier + simpleName (e.g., "core.Genesis", "bn256.PairingCheck",
	//    "FastExecutor.Apply", "consensus.Engine.VerifyHeader", "(*TxPool).ReorgReset").
	qual, simple := splitQualAndSimple(norm)
	if simple != "" {
		cands := vc.bySimpleLow[strings.ToLower(simple)]
		for _, s := range cands {
			if layer != "" && s.Layer != layer && s.Layer != model.LayerOutside {
				continue
			}
			if qual == "" {
				qMatches = append(qMatches, s)
				continue
			}
			if qualifierMatches(s, qual) {
				qMatches = append(qMatches, s)
			}
		}
	}

	// Deduplicate.
	dedup := dedupSymbols(qMatches)

	// Promoted method resolution (e.g. FastExecutor.Apply -> (*BaseExecutor).Apply):
	// If qualifier names a struct that embeds another type, or a promoted symbol
	// shares the same (FileID, StartLine) as the underlying method, surface the
	// underlying method with high score!
	if qual != "" && simple != "" {
		promoted := resolvePromotedTargets(vc, qual, simple, dedup, layer)
		dedup = dedupSymbols(append(dedup, promoted...))
	}

	if len(dedup) == 0 {
		return nil, nil
	}

	// Ambiguous exact-symbol disambiguation (e.g. google:PairingCheck vs cloudflare:PairingCheck):
	// When no package qualifier was given and multiple production symbols share SimpleName,
	// if some have active production edges and others have 0 production activity,
	// suppress the dead/test-only siblings!
	var suppressedPKs []int64
	if isExactKind && qual == "" && len(dedup) > 1 {
		var active []model.Symbol
		for _, s := range dedup {
			if vc.hasProductionActivity(s.SymPK) {
				active = append(active, s)
			} else {
				suppressedPKs = append(suppressedPKs, s.SymPK)
			}
		}
		if len(active) > 0 && len(active) < len(dedup) {
			dedup = active
		} else {
			suppressedPKs = nil
		}
	}

	out := make([]scoredSym, 0, len(dedup))
	for _, s := range dedup {
		sc := 1.0
		if qual != "" && qualifierMatches(s, qual) {
			sc += 0.35
		}
		if s.SubKind == "promoted" {
			// Slightly prefer the declaring method over promoted alias if both present.
			sc -= 0.05
		}
		if vc.hasProductionActivity(s.SymPK) {
			sc += 0.15
		}
		out = append(out, scoredSym{sym: s, score: sc})
	}
	return out, suppressedPKs
}

func resolvePromotedTargets(vc *viewCache, qual, simple string, existing []model.Symbol, layer model.Layer) []model.Symbol {
	var extra []model.Symbol
	// Case 1: Co-located symbol at same (FileID, StartLine) or linked via defines/calls.
	for _, s := range existing {
		if s.FileID != 0 && s.StartLine > 0 {
			for _, peer := range vc.byFileSpan[s.FileID] {
				if peer.SymPK != s.SymPK && peer.StartLine == s.StartLine && strings.EqualFold(peer.SimpleName, simple) {
					extra = append(extra, peer)
				}
			}
		}
		for _, edge := range vc.edgesBySrc[s.SymPK] {
			if edge.KindID == model.EdgeDefines || edge.KindID == model.EdgeCalls || edge.KindID == model.EdgeReferences {
				if dst, ok := vc.byPK[edge.DstPK]; ok && strings.EqualFold(dst.SimpleName, simple) {
					extra = append(extra, dst)
				}
			}
		}
	}

	// Case 2: Struct `qual` has uses_type / extends / references edge to embedded type `Base`,
	// which declares method `simple`.
	qualSimple := qual
	if dot := strings.LastIndex(qualSimple, "."); dot >= 0 {
		qualSimple = qualSimple[dot+1:]
	}
	qualSimple = strings.Trim(qualSimple, "(*)")
	for _, typeSym := range vc.bySimpleLow[strings.ToLower(qualSimple)] {
		if layer != "" && typeSym.Layer != layer {
			continue
		}
		for _, edge := range vc.edgesBySrc[typeSym.SymPK] {
			if edge.KindID != model.EdgeUsesType && edge.KindID != model.EdgeExtends && edge.KindID != model.EdgeReferences && edge.KindID != model.EdgeContains {
				continue
			}
			embType, ok := vc.byPK[edge.DstPK]
			if !ok {
				continue
			}
			for _, cand := range vc.bySimpleLow[strings.ToLower(simple)] {
				if cand.Layer != model.LayerProduction {
					continue
				}
				if qualifierMatches(cand, embType.SimpleName) {
					extra = append(extra, cand)
				}
			}
		}
	}
	return extra
}

func qualifierMatches(sym model.Symbol, qual string) bool {
	qNorm := strings.ToLower(strings.Trim(qual, "(*)"))
	if qNorm == "" {
		return true
	}
	qnameLow := strings.ToLower(sym.QualifiedName)
	idLow := strings.ToLower(sym.SymbolID)
	fileLow := strings.ToLower(filepath.ToSlash(sym.FilePath))

	// Split dotted qualifier parts (e.g. "consensus.Engine" -> ["consensus", "engine"]).
	parts := strings.FieldsFunc(qNorm, func(r rune) bool {
		return r == '.' || r == '/' || r == ':'
	})
	for _, p := range parts {
		if p == "" {
			continue
		}
		if !strings.Contains(qnameLow, p) && !strings.Contains(idLow, p) && !strings.Contains(fileLow, "/"+p+"/") {
			return false
		}
	}
	return true
}

func splitQualAndSimple(ident string) (qual, simple string) {
	if idx := strings.LastIndex(ident, "::"); idx >= 0 {
		return ident[:idx], ident[idx+2:]
	}
	if dot := strings.LastIndexByte(ident, '.'); dot >= 0 {
		return ident[:dot], ident[dot+1:]
	}
	if colon := strings.LastIndexByte(ident, ':'); colon >= 0 {
		return ident[:colon], ident[colon+1:]
	}
	return "", ident
}

func qnameVariants(q string) []string {
	vars := []string{q}
	stripped := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(q, "(*", ""), "(", ""), ")", "")
	if stripped != q {
		vars = append(vars, stripped)
	}
	return vars
}

func stripGenericParams(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}

func scoreTokenOverlap(
	vc *viewCache,
	store *sqlite.Store,
	query string,
	cls router.Classification,
	layer model.Layer,
	addCandidate func(sym model.Symbol, lex, vec float64, isExact bool),
) {
	tokens := tokenizeQueryTerms(query)
	if len(tokens) == 0 {
		return
	}

	for _, sym := range vc.allSymbols {
		if layer == model.LayerProduction && sym.Layer != model.LayerProduction {
			continue
		}
		if sym.Kind == "file" || sym.Kind == "module" {
			continue
		}
		hay := strings.ToLower(sym.Name + " " + sym.QualifiedName + " " + sym.DocSummary + " " + sym.SearchTokens + " " + sym.Signature)
		hits := 0
		for _, tok := range tokens {
			if strings.Contains(hay, tok) {
				hits++
			}
		}
		if hits > 0 {
			cov := float64(hits) / float64(len(tokens))
			lex := 0.25 + 0.65*cov
			if hits >= 2 {
				lex += 0.15
			}
			addCandidate(sym, lex, 0, false)
		}
	}

	// For NL / RootCause / Security queries, also match distinctive query tokens
	// inside production FileBlobs so body-level identifiers (e.g. `rawPrivKey`,
	// `checkQuorum`, `decodeHeader`, `SELECT`) resolve cleanly to enclosing symbols.
	if cls.Kind == router.KindExact || cls.IsRegex {
		return
	}
	var bodyTokens []string
	for _, tok := range tokens {
		if len(tok) >= 4 {
			bodyTokens = append(bodyTokens, tok)
		}
	}
	if len(bodyTokens) == 0 {
		return
	}
	for _, fid := range vc.layerFileIDs[0] {
		fb, ok, err := vc.getFileBlob(store, fid)
		if err != nil || !ok || len(fb.Content) == 0 {
			continue
		}
		lowerContent := strings.ToLower(string(fb.Content))
		fileHits := 0
		for _, tok := range bodyTokens {
			if strings.Contains(lowerContent, tok) {
				fileHits++
			}
		}
		if fileHits == 0 {
			continue
		}
		lines := strings.Split(lowerContent, "\n")
		for idx, lineText := range lines {
			lineHits := 0
			for _, tok := range bodyTokens {
				if strings.Contains(lineText, tok) {
					lineHits++
				}
			}
			if lineHits == 0 {
				continue
			}
			if sym, ok := vc.enclosingSymbol(fid, idx+1, model.LayerProduction); ok {
				score := 0.20 + 0.35*(float64(lineHits)/float64(len(bodyTokens))) + 0.15*(float64(fileHits)/float64(len(bodyTokens)))
				addCandidate(sym, score, 0, false)
			}
		}
	}
}

func scoreSafetyFindingsChannel(
	vc *viewCache,
	query string,
	layer model.Layer,
	addCandidate func(sym model.Symbol, lex, vec float64, isExact bool),
) {
	lowerQ := strings.ToLower(query)
	ruleKeywords := map[string][]string{
		"LOCK_ORDER_INVERSION":             {"deadlock", "lock order", "inversion", "mutex", "데드락", "교착"},
		"UNPROTECTED_SHARED_WRITE":         {"unprotected", "data race", "concurrent write", "without holding", "레이스"},
		"GOROUTINE_BLOCKING_SEND_NO_CANCEL": {"goroutine", "blocking", "accumulate", "shutdown", "unboundedly", "고루틴", "누수"},
		"DEFER_UNLOCK_IN_LOOP":             {"defer", "unlock in loop", "self-deadlock"},
		"SHADOWED_ERR":                     {"shadow", "shadowed", "return nil", "fails"},
		"RESOURCE_LEAK_EARLY_RETURN":       {"resource leak", "fd leak", "close()", "early return"},
		"DISCARDED_ERROR_RETURN":           {"discarded error", "ignored error", "unchecked error"},
		"UNGUARDED_STATE_MUTATION":         {"unguarded", "quorum", "mutates", "mutation", "without checking", "override"},
		"TAINT_SQL_INJECTION":              {"sql", "taint", "injection", "unsanitized", "query parameter", "인젝션"},
		"SECRET_EXPOSURE_LOG":              {"secret", "private key", "plaintext", "structured log", "slog", "비밀키", "노출"},
		"INTEGER_OVERFLOW_UNCHECKED_CAST":  {"overflow", "unchecked cast", "uint64", "int64", "오버플로우"},
	}

	for symPK, list := range vc.findings {
		sym, ok := vc.byPK[symPK]
		if !ok {
			continue
		}
		if layer == model.LayerProduction && sym.Layer != model.LayerProduction {
			continue
		}
		for _, f := range list {
			kws := ruleKeywords[f.RuleID]
			matches := 0
			for _, kw := range kws {
				if strings.Contains(lowerQ, kw) {
					matches++
				}
			}
			if matches > 0 {
				boost := 0.30 + 0.15*float64(min(matches, 3))
				addCandidate(sym, boost, 0, false)
			}
		}
	}
}

func shouldAbstain(vc *viewCache, query string, cls router.Classification, recall recallBundle, layer model.Layer) bool {
	if cls.IsRegex {
		return len(recall.regexMatches) == 0
	}
	if len(recall.ranked) == 0 {
		return true
	}

	if cls.Kind == router.KindExact && len(cls.ExtractedSymbols) > 0 {
		for _, ident := range cls.ExtractedSymbols {
			if identifierExistsInWorkspace(vc, ident, layer) {
				return false
			}
		}
		return true
	}
	return false
}

func identifierExistsInWorkspace(vc *viewCache, ident string, layer model.Layer) bool {
	norm := stripGenericParams(strings.TrimSpace(ident))
	if norm == "" {
		return false
	}
	layerAllowed := func(s model.Symbol) bool {
		return layer == "" || s.Layer == layer || s.Layer == model.LayerOutside
	}
	if s, ok := vc.byID[norm]; ok && layerAllowed(s) {
		return true
	}
	if syms, ok := vc.byQName[norm]; ok {
		for _, s := range syms {
			if layerAllowed(s) {
				return true
			}
		}
	}
	qual, simple := splitQualAndSimple(norm)
	if simple != "" {
		cands := vc.bySimpleLow[strings.ToLower(simple)]
		for _, s := range cands {
			if layerAllowed(s) && (qual == "" || qualifierMatches(s, qual)) {
				return true
			}
		}
	}
	return false
}

func selectCoreSymbols(vc *viewCache, cls router.Classification, recall recallBundle, pprScores map[int64]float64, maxCore int) []model.Symbol {
	type scored struct {
		sym   model.Symbol
		score float64
	}
	seen := make(map[int64]bool)
	var pool []scored

	for _, c := range recall.ranked {
		sym, ok := vc.byID[c.ID]
		if !ok || sym.Layer != model.LayerProduction {
			continue
		}
		if recall.suppressedPKs[sym.SymPK] || seen[sym.SymPK] {
			continue
		}
		seen[sym.SymPK] = true
		sc := c.Score + 0.35*pprScores[sym.SymPK]
		if recall.exactPKs[sym.SymPK] {
			sc += 0.35
			if vc.hasProductionActivity(sym.SymPK) {
				sc += 0.15
			}
		}
		if cls.NeedsSafetyCheck && len(vc.findings[sym.SymPK]) > 0 {
			sc += 0.25
		}
		pool = append(pool, scored{sym: sym, score: sc})
	}

	// Include top PPR neighbors if pool is small (e.g. multi-hop root-cause or registration).
	if len(pool) < maxCore*2 {
		for pk, ppr := range pprScores {
			if seen[pk] || ppr <= 0 {
				continue
			}
			sym, ok := vc.byPK[pk]
			if !ok || sym.Layer != model.LayerProduction || sym.Kind == "file" || sym.Kind == "module" {
				continue
			}
			seen[pk] = true
			pool = append(pool, scored{sym: sym, score: 0.30 * ppr})
		}
	}

	sort.Slice(pool, func(i, j int) bool {
		if pool[i].score != pool[j].score {
			return pool[i].score > pool[j].score
		}
		return pool[i].sym.SymPK < pool[j].sym.SymPK
	})

	out := make([]model.Symbol, 0, maxCore)
	for _, p := range pool {
		out = append(out, p.sym)
		if len(out) >= maxCore {
			break
		}
	}
	return out
}

func collectNeighborhood(
	vc *viewCache,
	store *sqlite.Store,
	coreSyms []model.Symbol,
	pprScores map[int64]float64,
) ([]wire.Relation, []EdgeSummary, []model.Symbol, []wire.RelatedTest, []string) {
	coreSet := make(map[int64]bool, len(coreSyms))
	for _, s := range coreSyms {
		coreSet[s.SymPK] = true
	}

	type relCand struct {
		rel      wire.Relation
		summary  EdgeSummary
		neighbor model.Symbol
		priority float64
	}

	var cands []relCand
	var unknownNotes []string
	seenRel := make(map[string]bool)
	neighborMap := make(map[int64]model.Symbol)

	for _, core := range coreSyms {
		// Pre-check whether this symbol has VTA/verified dispatches_to edges.
		hasVTA := false
		hasCHA := false
		for _, e := range vc.edgesBySrc[core.SymPK] {
			if e.KindID != model.EdgeDispatchesTo {
				continue
			}
			dk := strings.ToLower(e.DispatchKind)
			if dk == "type_hierarchy" || dk == "cha" {
				hasCHA = true
			} else {
				hasVTA = true
			}
		}
		if !hasVTA && hasCHA {
			unknownNotes = append(unknownNotes, fmt.Sprintf("interface dispatch for %s uses type_hierarchy (CHA) fallback", canonicalDisplayQName(core)))
		}

		// Outgoing edges (production + outside boundary callees).
		for _, edge := range vc.edgesBySrc[core.SymPK] {
			if edge.KindID == model.EdgeTests || edge.KindID == model.EdgeContains || edge.KindID == model.EdgeImports {
				continue
			}
			if edge.KindID == model.EdgeDispatchesTo && hasVTA {
				dk := strings.ToLower(edge.DispatchKind)
				if dk == "type_hierarchy" || dk == "cha" {
					continue
				}
			}
			dst, ok := vc.byPK[edge.DstPK]
			if !ok {
				continue
			}
			if dst.Layer == model.LayerTest || dst.Layer == model.LayerGenerated {
				continue
			}
			key := fmt.Sprintf("OUT|%d|%d|%d|%d", core.SymPK, edge.KindID, dst.SymPK, edge.Line)
			if seenRel[key] {
				continue
			}
			seenRel[key] = true
			neighborMap[dst.SymPK] = dst

			prio := score.ProvenanceTierWeight(edge.Provenance, edge.DispatchKind) + pprScores[dst.SymPK]
			if edge.KindID == model.EdgeDispatchesTo || edge.KindID == model.EdgeCalls || edge.KindID == model.EdgeWritesField || edge.KindID == model.EdgeAcquiresLock {
				prio += 0.25
			}

			dstQ := canonicalDisplayQName(dst)
			cands = append(cands, relCand{
				rel: wire.Relation{
					Dir:           "OUT",
					Edge:          edge.KindID.String(),
					Provenance:    formatProvenance(edge),
					FromLine:      edge.Line,
					TargetQName:   dstQ,
					File:          dst.FilePath,
					Span:          formatSpan(dst),
					ElidedSummary: buildElidedSummary(vc, store, dst, edge.Line),
				},
				summary: EdgeSummary{
					Kind:       edge.KindID.String(),
					SrcQName:   canonicalDisplayQName(core),
					DstQName:   dstQ,
					Line:       edge.Line,
					Provenance: formatProvenance(edge),
				},
				neighbor: dst,
				priority: prio,
			})
		}

		// Incoming edges (production callers, field writers, invocators).
		for _, edge := range vc.edgesByDst[core.SymPK] {
			if edge.KindID == model.EdgeTests || edge.KindID == model.EdgeContains || edge.KindID == model.EdgeImports {
				continue
			}
			src, ok := vc.byPK[edge.SrcPK]
			if !ok || src.Layer != model.LayerProduction {
				continue
			}
			key := fmt.Sprintf("IN|%d|%d|%d|%d", src.SymPK, edge.KindID, core.SymPK, edge.Line)
			if seenRel[key] {
				continue
			}
			seenRel[key] = true
			neighborMap[src.SymPK] = src

			prio := score.ProvenanceTierWeight(edge.Provenance, edge.DispatchKind) + pprScores[src.SymPK] + 0.15
			srcQ := canonicalDisplayQName(src)
			cands = append(cands, relCand{
				rel: wire.Relation{
					Dir:           "IN",
					Edge:          edge.KindID.String(),
					Provenance:    formatProvenance(edge),
					FromLine:      edge.Line,
					TargetQName:   srcQ,
					File:          src.FilePath,
					Span:          formatSpan(src),
					ElidedSummary: buildElidedSummary(vc, store, src, edge.Line),
				},
				summary: EdgeSummary{
					Kind:       edge.KindID.String(),
					SrcQName:   srcQ,
					DstQName:   canonicalDisplayQName(core),
					Line:       edge.Line,
					Provenance: formatProvenance(edge),
				},
				neighbor: src,
				priority: prio,
			})
		}
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority > cands[j].priority
		}
		return cands[i].rel.TargetQName < cands[j].rel.TargetQName
	})

	if len(cands) > 10 {
		cands = cands[:10]
	}

	relations := make([]wire.Relation, 0, len(cands))
	edgeSummaries := make([]EdgeSummary, 0, len(cands))
	for _, c := range cands {
		relations = append(relations, c.rel)
		edgeSummaries = append(edgeSummaries, c.summary)
	}

	neighbors := make([]model.Symbol, 0, len(neighborMap))
	for pk, s := range neighborMap {
		if !coreSet[pk] {
			neighbors = append(neighbors, s)
		}
	}

	relatedTests := collectRelatedTests(vc, coreSet)
	return relations, edgeSummaries, neighbors, relatedTests, unknownNotes
}

func walkFlowGraph(
	vc *viewCache,
	store *sqlite.Store,
	seeds []model.Symbol,
	dir string,
	maxDepth int,
) ([]wire.Relation, []EdgeSummary, []model.Symbol, []wire.RelatedTest, []string) {
	visited := make(map[int64]bool, len(seeds))
	queue := make([]struct {
		sym   model.Symbol
		depth int
	}, 0, len(seeds)*4)
	for _, s := range seeds {
		visited[s.SymPK] = true
		queue = append(queue, struct {
			sym   model.Symbol
			depth int
		}{sym: s, depth: 0})
	}

	var relations []wire.Relation
	var summaries []EdgeSummary
	var neighbors []model.Symbol
	var notes []string
	seenRel := make(map[string]bool)

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if cur.depth >= maxDepth {
			continue
		}
		if dir == "forward" || dir == "both" {
			hasVTA := false
			for _, e := range vc.edgesBySrc[cur.sym.SymPK] {
				if e.KindID == model.EdgeDispatchesTo {
					dk := strings.ToLower(e.DispatchKind)
					if dk != "type_hierarchy" && dk != "cha" {
						hasVTA = true
						break
					}
				}
			}
			for _, e := range vc.edgesBySrc[cur.sym.SymPK] {
				if e.KindID == model.EdgeTests || e.KindID == model.EdgeContains || e.KindID == model.EdgeImports {
					continue
				}
				if e.KindID == model.EdgeDispatchesTo && hasVTA {
					dk := strings.ToLower(e.DispatchKind)
					if dk == "type_hierarchy" || dk == "cha" {
						continue
					}
				}
				dst, ok := vc.byPK[e.DstPK]
				if !ok || dst.Layer == model.LayerTest || dst.Layer == model.LayerGenerated {
					continue
				}
				key := fmt.Sprintf("OUT|%d|%d|%d|%d", cur.sym.SymPK, e.KindID, dst.SymPK, e.Line)
				if !seenRel[key] {
					seenRel[key] = true
					dstQ := canonicalDisplayQName(dst)
					relations = append(relations, wire.Relation{
						Dir:           "OUT",
						Edge:          e.KindID.String(),
						Provenance:    formatProvenance(e),
						FromLine:      e.Line,
						TargetQName:   dstQ,
						File:          dst.FilePath,
						Span:          formatSpan(dst),
						ElidedSummary: buildElidedSummary(vc, store, dst, e.Line),
					})
					summaries = append(summaries, EdgeSummary{
						Kind:       e.KindID.String(),
						SrcQName:   canonicalDisplayQName(cur.sym),
						DstQName:   dstQ,
						Line:       e.Line,
						Provenance: formatProvenance(e),
					})
				}
				if !visited[dst.SymPK] && dst.Layer == model.LayerProduction {
					visited[dst.SymPK] = true
					neighbors = append(neighbors, dst)
					queue = append(queue, struct {
						sym   model.Symbol
						depth int
					}{sym: dst, depth: cur.depth + 1})
				}
			}
		}

		if dir == "backward" || dir == "both" {
			for _, e := range vc.edgesByDst[cur.sym.SymPK] {
				if e.KindID == model.EdgeTests || e.KindID == model.EdgeContains || e.KindID == model.EdgeImports {
					continue
				}
				src, ok := vc.byPK[e.SrcPK]
				if !ok || src.Layer != model.LayerProduction {
					continue
				}
				key := fmt.Sprintf("IN|%d|%d|%d|%d", src.SymPK, e.KindID, cur.sym.SymPK, e.Line)
				if !seenRel[key] {
					seenRel[key] = true
					srcQ := canonicalDisplayQName(src)
					relations = append(relations, wire.Relation{
						Dir:           "IN",
						Edge:          e.KindID.String(),
						Provenance:    formatProvenance(e),
						FromLine:      e.Line,
						TargetQName:   srcQ,
						File:          src.FilePath,
						Span:          formatSpan(src),
						ElidedSummary: buildElidedSummary(vc, store, src, e.Line),
					})
					summaries = append(summaries, EdgeSummary{
						Kind:       e.KindID.String(),
						SrcQName:   srcQ,
						DstQName:   canonicalDisplayQName(cur.sym),
						Line:       e.Line,
						Provenance: formatProvenance(e),
					})
				}
				if !visited[src.SymPK] {
					visited[src.SymPK] = true
					neighbors = append(neighbors, src)
					queue = append(queue, struct {
						sym   model.Symbol
						depth int
					}{sym: src, depth: cur.depth + 1})
				}
			}
		}
		if len(relations) >= 24 {
			break
		}
	}

	seedPKs := make(map[int64]bool, len(seeds))
	for _, s := range seeds {
		seedPKs[s.SymPK] = true
	}
	return relations, summaries, neighbors, collectRelatedTests(vc, seedPKs), notes
}

func collectRelatedTests(vc *viewCache, targetPKs map[int64]bool) []wire.RelatedTest {
	var out []wire.RelatedTest
	seen := make(map[int64]bool)
	for pk := range targetPKs {
		for _, edge := range vc.edgesByDst[pk] {
			src, ok := vc.byPK[edge.SrcPK]
			if !ok || src.Layer != model.LayerTest || seen[src.SymPK] {
				continue
			}
			seen[src.SymPK] = true
			out = append(out, wire.RelatedTest{
				QName: canonicalDisplayQName(src),
				File:  src.FilePath,
				Line:  src.StartLine,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func collectCoreAlerts(vc *viewCache, coreSyms, neighborSyms []model.Symbol) ([]AlertItem, []wire.Alert) {
	return collectCoherentCoreAlerts(vc, router.Classification{}, coreSyms, neighborSyms, "")
}

func collectCoherentCoreAlerts(vc *viewCache, cls router.Classification, coreSyms, neighborSyms []model.Symbol, category string) ([]AlertItem, []wire.Alert) {
	if len(coreSyms) == 0 {
		return nil, nil
	}
	// Always collect findings from Core #1 plus any core symbol that is
	// graph-connected to Core #1 (or explicitly named in the query).
	connected := make(map[int64]bool)
	connected[coreSyms[0].SymPK] = true
	for _, e := range vc.edgesBySrc[coreSyms[0].SymPK] {
		connected[e.DstPK] = true
	}
	for _, e := range vc.edgesByDst[coreSyms[0].SymPK] {
		connected[e.SrcPK] = true
	}

	alertScope := []model.Symbol{coreSyms[0]}
	for _, s := range coreSyms[1:] {
		if connected[s.SymPK] || symbolNamedInQuery(s, cls.ExtractedSymbols) {
			alertScope = append(alertScope, s)
		}
	}

	items, wireAlerts := collectAlertsForSymbolsFiltered(vc, alertScope, category)
	if len(items) > 0 {
		return items, wireAlerts
	}
	// Fall back to 1-hop writer/implementor neighbors only when core symbols are
	// fields/types/interfaces with zero direct findings.
	hasNonCallableCore := false
	for _, s := range alertScope {
		if s.Kind != "callable" {
			hasNonCallableCore = true
			break
		}
	}
	if hasNonCallableCore {
		return collectAlertsForSymbolsFiltered(vc, neighborSyms, category)
	}
	return items, wireAlerts
}

func symbolNamedInQuery(sym model.Symbol, extracted []string) bool {
	for _, ident := range extracted {
		_, simple := splitQualAndSimple(stripGenericParams(ident))
		if strings.EqualFold(simple, sym.SimpleName) {
			return true
		}
	}
	return false
}

func collectAlertsForSymbols(vc *viewCache, syms []model.Symbol) ([]AlertItem, []wire.Alert) {
	return collectAlertsForSymbolsFiltered(vc, syms, "")
}

func collectAlertsForSymbolsFiltered(vc *viewCache, syms []model.Symbol, category string) ([]AlertItem, []wire.Alert) {
	var items []AlertItem
	seen := make(map[string]bool)
	for _, sym := range syms {
		for _, sf := range vc.findings[sym.SymPK] {
			if category != "" && !strings.EqualFold(sf.Category, category) {
				continue
			}
			fl := fmt.Sprintf("%s:%d", sym.FilePath, sf.FileLine)
			key := sf.RuleID + "|" + fl
			if seen[key] {
				continue
			}
			seen[key] = true
			items = append(items, AlertItem{
				Severity:    sf.Severity,
				Category:    sf.Category,
				RuleID:      sf.RuleID,
				SymbolQName: canonicalDisplayQName(sym),
				FileLine:    fl,
				Evidence:    sf.EvidenceJSON,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		ri := severityRank(items[i].Severity)
		rj := severityRank(items[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if items[i].FileLine != items[j].FileLine {
			return items[i].FileLine < items[j].FileLine
		}
		return items[i].RuleID < items[j].RuleID
	})
	wireAlerts := make([]wire.Alert, len(items))
	for i, it := range items {
		wireAlerts[i] = wire.Alert{
			Severity: strings.ToUpper(it.Severity),
			Category: strings.ToUpper(it.Category),
			RuleID:   it.RuleID,
			FileLine: it.FileLine,
			Evidence: it.Evidence,
		}
	}
	return items, wireAlerts
}

func severityRank(s string) int {
	switch strings.ToLower(s) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func abstainedFlowResult(vc *viewCache, budget int, reason string) *FlowResult {
	card := wire.Card{
		Header:   wire.Header{Tool: "code_flow", Mode: "flow", Layer: "production", Config: vc.configName},
		Unknowns: []string{reason},
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &FlowResult{CKX1: ckx1, Card: finalCard, Abstained: true, UsedTokens: used}
}

func abstainedVerifyLogicResult(vc *viewCache, budget int, reason string) *VerifyLogicResult {
	card := wire.Card{
		Header:   wire.Header{Tool: "code_verify_logic", Mode: "verify", Layer: "production", Config: vc.configName},
		Unknowns: []string{reason},
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &VerifyLogicResult{CKX1: ckx1, Card: finalCard, Abstained: true, UsedTokens: used}
}

func abstainedRationaleResult(vc *viewCache, budget int, reason string) *RationaleResult {
	card := wire.Card{
		Header:   wire.Header{Tool: "code_rationale", Mode: "rationale", Layer: "production", Config: vc.configName},
		Unknowns: []string{reason},
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &RationaleResult{CKX1: ckx1, Card: finalCard, Abstained: true, UsedTokens: used}
}

func (e *Engine) collectConstraintsAndHistory(
	ctx context.Context,
	vc *viewCache,
	coreSyms []model.Symbol,
	vectorHits []vector.VectorHit,
	includeVectorRationale bool,
	includeHistory bool,
	beforeUnix int64,
) ([]ConstraintItem, []wire.Constraint) {
	symIDs := expandCoreAndEnclosingSymbolIDs(vc, coreSyms)

	var items []ConstraintItem
	seen := make(map[string]bool)
	addItem := func(sourceID, role, verified, summary string) {
		if sourceID == "" || seen[sourceID+"|"+role] {
			return
		}
		seen[sourceID+"|"+role] = true
		items = append(items, ConstraintItem{
			SourceID: sourceID,
			Role:     role,
			Verified: verified,
			Summary:  compactSingleLine(summary, 240),
		})
	}

	if e.bridge != nil && len(symIDs) > 0 {
		if rationales, err := e.bridge.GetConstraintsForSymbols(symIDs); err == nil {
			for _, r := range rationales {
				if !includeHistory && (r.Link.Role == "changes" || r.Chunk.SourceKind == "pr" || r.Chunk.SourceKind == "commit") {
					continue
				}
				ver := "unverified"
				if r.Chunk.Verified {
					ver = "verified"
				}
				summary := r.Chunk.Title
				if r.Chunk.BodyText != "" && !strings.EqualFold(strings.TrimSpace(r.Chunk.Title), strings.TrimSpace(r.Chunk.BodyText)) {
					summary = r.Chunk.Title + ": " + r.Chunk.BodyText
				}
				addItem(r.Chunk.ChunkID, r.Link.Role, ver, summary)
			}
		}
	}

	// Include matched policy/invariant vector chunks when rationale/safety query hits them.
	if includeVectorRationale {
		for _, vh := range vectorHits {
			if vh.Score < 0.25 {
				continue
			}
			if !includeHistory && (vh.Chunk.SourceKind == "pr" || vh.Chunk.SourceKind == "commit") {
				continue
			}
			if vh.Chunk.SourceKind != "invariant" && vh.Chunk.SourceKind != "policy" && vh.Chunk.SourceKind != "adr" && vh.Chunk.SourceKind != "pr" {
				continue
			}
			ver := "unverified"
			if vh.Chunk.Verified {
				ver = "verified"
			}
			role := "constrains"
			if len(vh.Links) > 0 {
				role = vh.Links[0].Role
			}
			summary := vh.Chunk.Title
			if vh.Chunk.BodyText != "" {
				summary = vh.Chunk.Title + ": " + vh.Chunk.BodyText
			}
			addItem(vh.Chunk.ChunkID, role, ver, summary)
		}
	}

	// 3NF change_requests / symbol_changes history.
	if includeHistory {
		for _, sym := range coreSyms {
			if changes, err := e.store.GetSymbolChanges(sym.SymbolID, beforeUnix, 5); err == nil {
				for _, ch := range changes {
					summary := ch.Request.Title
					if ch.Request.IntentSummary != "" {
						summary += " — " + ch.Request.IntentSummary
					}
					ver := "history:" + ch.Request.IntentSource
					addItem(ch.Request.CRID, "changes", ver, summary)
				}
			}
		}
	}

	wireCons := make([]wire.Constraint, len(items))
	for i, it := range items {
		wireCons[i] = wire.Constraint{
			SourceID: it.SourceID,
			Role:     it.Role,
			Verified: it.Verified,
			Summary:  it.Summary,
		}
	}
	return items, wireCons
}

func expandCoreAndEnclosingSymbolIDs(vc *viewCache, coreSyms []model.Symbol) []string {
	seen := make(map[string]bool)
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, sym := range coreSyms {
		add(sym.SymbolID)
		// Also include same-file type/struct symbols (e.g., (*TxPool).ReorgReset -> TxPool)
		// so struct-level Domain Constraints apply to methods too.
		if sym.FileID != 0 {
			for _, peer := range vc.byFileSpan[sym.FileID] {
				if peer.Kind == "type" || peer.Kind == "interface" {
					add(peer.SymbolID)
				}
			}
		}
	}
	return ids
}

func collectUnknowns(vc *viewCache, coreSyms []model.Symbol, notes []string) []string {
	var unknowns []string
	totalUnresolved := 0
	var targets []string
	for _, sym := range coreSyms {
		for _, ur := range vc.unresolved[sym.SymPK] {
			totalUnresolved++
			if len(targets) < 3 {
				targets = append(targets, fmt.Sprintf("%s (%s@%d)", ur.WrittenTarget, ur.Reason, ur.Line))
			}
		}
	}
	if totalUnresolved > 0 {
		unknowns = append(unknowns, fmt.Sprintf("%d unresolved_refs on core symbols: %s", totalUnresolved, strings.Join(targets, ", ")))
	}
	unknowns = append(unknowns, notes...)
	if len(unknowns) == 0 {
		unknowns = append(unknowns, "0 unresolved_refs on core symbols; 0 dropped production edges")
	}
	return unknowns
}

func resolveSingleTargetFast(vc *viewCache, rawTarget string) (model.Symbol, bool) {
	q := strings.TrimSpace(rawTarget)
	if q == "" {
		return model.Symbol{}, false
	}
	// If caller passed a sentence (e.g. "Impact of changing generic method (*RingBuffer[T]).Push signature"),
	// extract the symbol identifier via router first.
	idents := []string{q}
	if strings.ContainsAny(q, " \t") {
		cls := router.Classify(q)
		if len(cls.ExtractedSymbols) > 0 {
			idents = cls.ExtractedSymbols
		}
	}
	for _, ident := range idents {
		cands, _ := lookupSymbolCandidates(vc, ident, model.LayerProduction, true)
		if len(cands) > 0 {
			sort.Slice(cands, func(i, j int) bool {
				if cands[i].score != cands[j].score {
					return cands[i].score > cands[j].score
				}
				return cands[i].sym.SymPK < cands[j].sym.SymPK
			})
			return cands[0].sym, true
		}
	}
	return model.Symbol{}, false
}

func tokenizeQueryTerms(q string) []string {
	stop := map[string]bool{
		"why": true, "does": true, "when": true, "which": true, "where": true,
		"what": true, "how": true, "with": true, "without": true, "under": true,
		"from": true, "into": true, "that": true, "this": true, "must": true,
		"been": true, "even": true, "only": true, "after": true, "before": true,
		"check": true, "whether": true, "find": true, "audit": true, "could": true,
		"runs": true, "called": true, "becomes": true, "unexpectedly": true,
		"can": true, "return": true, "returns": true, "error": true, "errors": true,
		"material": true, "structured": true, "parameter": true,
	}
	fields := strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_')
	})
	seen := make(map[string]bool)
	var out []string
	for _, f := range fields {
		if len(f) < 3 || stop[f] || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func dedupSymbols(in []model.Symbol) []model.Symbol {
	seen := make(map[int64]bool, len(in))
	out := make([]model.Symbol, 0, len(in))
	for _, s := range in {
		if seen[s.SymPK] {
			continue
		}
		seen[s.SymPK] = true
		out = append(out, s)
	}
	return out
}

func compactSingleLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}
