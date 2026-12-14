package composer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/internal/retrieval/router"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/analysis/rules"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// Options configures a Single-Turn Context Composer Engine.
type Options struct {
	ViewGen             int64
	DefaultBudgetTokens int
	ConfigName          string
	Ontology            spi.OntologyStore
}

// Engine executes Single-Turn retrieval, graph walks, safety diagnostics,
// rationale joins, and budgeted CKX1 rendering over SQLite v2 + Vector Bridge.
type Engine struct {
	store               *sqlite.Store
	bridge              *vector.Bridge
	ontology            spi.OntologyStore
	defaultBudgetTokens int
	forcedViewGen       int64
	configName          string

	mu    sync.RWMutex
	cache *viewCache

	ontMu            sync.RWMutex
	ontChecked       bool
	ontHasDomainData bool
	ontResolver      *ontology.Resolver
}

const (
	maxTraversalDepth    = 8
	maxBudgetTokens      = 64000
	maxResultLimit       = 500
	maxPaginationOffset  = 100000
	maxQueryBytes        = 8192
	maxRegexPatternBytes = 1024
	maxCoreSymbolsCap    = 32
)

func normalizeContext(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	return ctx, nil
}

func normalizeBudget(reqBudget, defBudget int) int {
	if defBudget <= 0 {
		defBudget = defaultBudgetTokens
	}
	if defBudget > maxBudgetTokens {
		defBudget = maxBudgetTokens
	}
	if reqBudget <= 0 {
		return defBudget
	}
	if reqBudget > maxBudgetTokens {
		return maxBudgetTokens
	}
	return reqBudget
}

func normalizeDepth(reqDepth, defDepth int) int {
	if defDepth <= 0 {
		defDepth = 3
	}
	if defDepth > maxTraversalDepth {
		defDepth = maxTraversalDepth
	}
	if reqDepth <= 0 {
		return defDepth
	}
	if reqDepth > maxTraversalDepth {
		return maxTraversalDepth
	}
	return reqDepth
}

func normalizeLimit(reqLimit, defLimit int) int {
	if defLimit <= 0 {
		defLimit = 20
	}
	if defLimit > maxResultLimit {
		defLimit = maxResultLimit
	}
	if reqLimit <= 0 {
		return defLimit
	}
	if reqLimit > maxResultLimit {
		return maxResultLimit
	}
	return reqLimit
}

func validateBoundedString(field, val string, maxBytes int) error {
	if len(val) > maxBytes*2 {
		return fmt.Errorf("%s exceeds maximum length (%d bytes)", field, maxBytes)
	}
	if trimmed := strings.TrimSpace(val); len(trimmed) > maxBytes {
		return fmt.Errorf("%s exceeds maximum length (%d > %d bytes)", field, len(trimmed), maxBytes)
	}
	return nil
}

func validateRegexPatternIfActive(cls router.Classification, rawQuery string) error {
	if !cls.IsRegex {
		return nil
	}
	pat := cls.RegexPattern
	if pat == "" {
		pat = strings.TrimSpace(rawQuery)
	}
	if len(pat) > maxRegexPatternBytes {
		return fmt.Errorf("regex pattern exceeds maximum length (%d > %d bytes)", len(pat), maxRegexPatternBytes)
	}
	return nil
}

func computeImpactPagination(totalRels, reqOffset, reqLimit int) (offset, end int) {
	if totalRels <= 0 {
		return 0, 0
	}
	offset = reqOffset
	if offset < 0 {
		offset = 0
	}
	if offset > maxPaginationOffset {
		offset = maxPaginationOffset
	}
	if offset > totalRels {
		offset = totalRels
	}
	limit := reqLimit
	if limit < 0 {
		limit = 0
	}
	if limit > maxResultLimit {
		limit = maxResultLimit
	}
	end = totalRels
	if limit > 0 && limit < end-offset {
		end = offset + limit
	}
	return offset, end
}

// NewEngine constructs a Composer Engine backed by store and optional vector bridge.
// Passing bridge == nil disables vector/semantic queries (graph-only offline mode).
func NewEngine(store *sqlite.Store, bridge *vector.Bridge, opts Options) (*Engine, error) {
	if store == nil {
		return nil, fmt.Errorf("composer.NewEngine: nil sqlite store")
	}
	budget := normalizeBudget(opts.DefaultBudgetTokens, defaultBudgetTokens)
	onto := opts.Ontology
	if onto == nil {
		if os, ok := any(store).(spi.OntologyStore); ok {
			onto = os
		}
	}
	return &Engine{
		store:               store,
		bridge:              bridge,
		ontology:            onto,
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
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.cache = nil
	e.mu.Unlock()
	e.InvalidateOntologyCache()
	_, err = e.getCache(ctx)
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
	return vg, nil
}

func (e *Engine) getCache(ctx context.Context) (*viewCache, error) {
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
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
	if vg == 0 {
		cfg := e.configName
		if cfg == "" {
			cfg = "default"
		}
		loaded := &viewCache{
			viewGen:    0,
			configName: cfg,
			rawBlobs:   make(map[int64]model.FileBlob),
		}
		e.cache = loaded
		return loaded, nil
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
	Query             string `json:"query"`
	Mode              string `json:"mode,omitempty"`
	BudgetTokens      int    `json:"budget_tokens,omitempty"`
	Layer             string `json:"layer,omitempty"`
	MaxCore           int    `json:"max_core,omitempty"`
	Format            string `json:"format,omitempty"`
	BeforeUnix        int64  `json:"before_unix,omitempty"`
	IncludeSuperseded bool   `json:"include_superseded,omitempty"`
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
	SourceID    string `json:"source_id"`
	Role        string `json:"role"`
	Verified    string `json:"verified"`
	Summary     string `json:"summary"`
	DriftStatus string `json:"drift_status,omitempty"`
	AuthorType  string `json:"author_type,omitempty"`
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
	Confidence    string             `json:"confidence,omitempty"`
	QueryKind     router.QueryKind   `json:"query_kind"`
	UsedTokens    int                `json:"used_tokens"`
	BudgetTokens  int                `json:"budget_tokens"`
	ViewGen       int64              `json:"view_gen"`
	CoreSymbols   []model.Symbol     `json:"core_symbols,omitempty"`
	Edges         []EdgeSummary      `json:"edges,omitempty"`
	Alerts        []AlertItem        `json:"alerts,omitempty"`
	Constraints   []ConstraintItem   `json:"constraints,omitempty"`
	OntologyHits  []OntologyHit      `json:"ontology_hits,omitempty"`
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
	IncludeBody  bool   `json:"include_body,omitempty"`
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
	OntologyHits  []OntologyHit      `json:"ontology_hits,omitempty"`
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
	Offset       int    `json:"offset,omitempty"`
	Limit        int    `json:"limit,omitempty"`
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
	CKX1       string               `json:"ckx1,omitempty"`
	Card       wire.Card            `json:"card"`
	ViewGen    int64                `json:"view_gen"`
	Generation model.ViewGeneration `json:"generation"`
	Stats      sqlite.StoreStats    `json:"stats"`
	Manifest   map[string]string    `json:"manifest,omitempty"`
	UsedTokens int                  `json:"used_tokens"`
}

// --- 1. ComposeContext (code_context) ---

// ComposeContext executes the 6-stage Single-Turn Senior Engineer Context Pipeline.
func (e *Engine) ComposeContext(ctx context.Context, req ContextRequest) (*ContextResult, error) {
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("query", req.Query, maxQueryBytes); err != nil {
		return nil, err
	}
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)
	layer := model.Layer(strings.TrimSpace(req.Layer))
	if layer == "" {
		layer = model.LayerProduction
	}
	maxCore := req.MaxCore
	if maxCore <= 0 {
		maxCore = 3
	}
	if maxCore > maxCoreSymbolsCap {
		maxCore = maxCoreSymbolsCap
	}

	cls := router.Classify(req.Query)
	modeOpts := applyModeOverride(&cls, req.Mode)
	if err := validateRegexPatternIfActive(cls, req.Query); err != nil {
		return nil, err
	}
	modeOpts.BeforeUnix = req.BeforeUnix
	modeOpts.IncludeSuperseded = req.IncludeSuperseded

	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}

	if vc.viewGen == 0 {
		return e.composeContextStandaloneVector(ctx, vc, req, cls, layer, maxCore, budget)
	}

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
		if sym, ok := vc.byID[cand.ID]; ok && isProdScope(sym.Layer) {
			seedWeights[sym.SymPK] = cand.Score + 0.05
		}
	}
	pprScores := graph.ComputePPR(vc.prodSymbols, vc.prodEdges, seedWeights, graph.DefaultPPROptions())

	coreSyms, decoyPKs := selectCoreSymbolsWithDecoys(vc, cls, recall, pprScores, maxCore)
	if len(coreSyms) == 0 {
		return e.buildAbstainedContextResult(vc, cls, budget), nil
	}

	// Collect surrounding edges (IN & OUT), VTA/DI vs CHA filtered, co-writers, and test-layer isolation.
	safetyOrRoot := cls.NeedsSafetyCheck || cls.Kind == router.KindRootCause
	relations, edgeSummaries, neighborSyms, coWriterSyms, relatedTests, unknownNotes := collectNeighborhood(vc, e.store, coreSyms, pprScores, safetyOrRoot, decoyPKs)

	// Stage 4: Safety / Liveness / Logic / Security Findings on Core Symbols
	// (including shared-field co-writers when safety/root-cause is active, and
	// expanding to 1-hop writers/callers when core symbols are data fields/types with 0 direct findings).
	alerts, wireAlerts := collectCoherentCoreAlerts(vc, cls, coreSyms, neighborSyms, coWriterSyms, "")

	// Stage 5: Bidirectional N:M Constraints & 3NF Change History.
	constraints, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, cls.NeedsRationale, true, req.BeforeUnix, req.IncludeSuperseded)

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
		maxLines := anchoredBodyLineCap(i, budget, 75, 45)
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

	var extraSections []wire.Section
	if len(recall.ontologyHits) > 0 {
		extraSections = []wire.Section{buildOntologyWireSection(recall.ontologyHits)}
	}
	ckx1, finalCard, used := renderBudgetedCardWithSections(card, extraSections, budget)
	return &ContextResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		Confidence:   calibrateContextConfidence(recall),
		QueryKind:    cls.Kind,
		UsedTokens:   used,
		BudgetTokens: budget,
		ViewGen:      vc.viewGen,
		CoreSymbols:  coreSyms,
		Edges:        edgeSummaries,
		Alerts:       alerts,
		Constraints:  constraints,
		OntologyHits: recall.ontologyHits,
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
		Confidence:    "none",
		QueryKind:     cls.Kind,
		UsedTokens:    used,
		BudgetTokens:  budget,
		ViewGen:       vc.viewGen,
		Unknowns:      []string{reason},
	}
}

func calibrateContextConfidence(recall recallBundle) string {
	if len(recall.ranked) == 0 {
		return "none"
	}
	if len(recall.exactPKs) > 0 || recall.hybridRes.Confidence == "high" || recall.ranked[0].Score >= 0.70 {
		return "high"
	}
	if recall.hybridRes.Confidence == "medium" || recall.ranked[0].Score >= 0.35 {
		return "medium"
	}
	return "low"
}

// --- 2. Locate (code_locate) ---

// Locate performs production-first multi-channel symbol & regex search.
func (e *Engine) Locate(ctx context.Context, req LocateRequest) (*LocateResult, error) {
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("query", req.Query, maxQueryBytes); err != nil {
		return nil, err
	}
	layer := model.Layer(strings.TrimSpace(req.Layer))
	if layer == "" {
		layer = model.LayerProduction
	}
	limit := normalizeLimit(req.Limit, 20)
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)

	cls := router.Classify(req.Query)
	var modeOpts recallModeOpts
	if req.Kind != "" && req.Kind != "auto" {
		modeOpts = applyModeOverride(&cls, req.Kind)
	}
	if err := validateRegexPatternIfActive(cls, req.Query); err != nil {
		return nil, err
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	if vc.viewGen == 0 {
		return e.locateStandaloneVector(ctx, vc, req, cls, layer, limit, budget)
	}
	isExactMode := cls.Kind == router.KindExact || strings.EqualFold(strings.TrimSpace(req.Kind), "exact")
	modeOpts.ExactShortCircuit = isExactMode
	modeOpts.RegexShortCircuit = strings.EqualFold(strings.TrimSpace(req.Kind), "regex") || cls.IsRegex
	compactLocate := !req.IncludeBody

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
			Compact:  compactLocate,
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
	totalCandidates := 0
	isExactResult := isExactMode && len(recall.exactPKs) > 0

	if cls.IsRegex && len(recall.regexMatches) > 0 {
		seenSym := make(map[int64]bool)
		seenLine := make(map[string]bool)
		for _, rm := range recall.regexMatches {
			var sym model.Symbol
			qname := ""
			if rm.Symbol != nil {
				sym = *rm.Symbol
				qname = canonicalDisplayQName(sym)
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
			if compactLocate {
				lineKey := fmt.Sprintf("%s:%d", rm.FilePath, rm.Line)
				if !seenLine[lineKey] {
					seenLine[lineKey] = true
					matchedPKs[sym.SymPK] = true
					cardCore = append(cardCore, wire.CoreSymbol{
						ID:         sym.SymbolID,
						Kind:       sym.Kind,
						QName:      qname,
						File:       rm.FilePath,
						Span:       fmt.Sprintf("%d-%d", rm.Line, rm.Line),
						StartLine:  rm.Line,
						EndLine:    rm.Line,
						Authority:  vc.hitsEffectiveScore(sym),
						Provenance: sym.Provenance.String(),
						Match:      compactRegexMatchLine(rm.LineText, 180),
					})
				}
			} else if !seenSym[sym.SymPK] || sym.SymPK == 0 {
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
					Match:      compactRegexMatchLine(rm.LineText, 180),
				})
				bodies = append(bodies, wire.AnchorBody(rm.FilePath, rm.Line, rm.LineText))
			}
			if len(matches) >= limit {
				break
			}
		}
	} else {
		if isExactResult {
			sortExactLocateCandidates(vc, req.Query, layer, recall.ranked)
		}
		for _, c := range recall.ranked {
			sym, ok := vc.byID[c.ID]
			if !ok {
				continue
			}
			totalCandidates++
			if len(matches) >= limit {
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
			if req.IncludeBody && len(bodies) < 3 {
				maxLines := anchoredBodyLineCap(len(bodies), budget, 60, 60)
				if bb, ok := buildAnchoredBody(vc, e.store, sym, maxLines); ok {
					bodies = append(bodies, bb)
				}
			}
		}
	}

	var relTests []wire.RelatedTest
	if req.IncludeTests && len(matches) > 0 {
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
		Compact:      compactLocate,
	}
	if isExactMode {
		if len(cardCore) > 1 {
			if card.Header.Extra == nil {
				card.Header.Extra = make(map[string]string)
			}
			card.Header.Extra["ambiguous"] = "true"
			card.Header.Extra["candidates"] = strconv.Itoa(len(cardCore))
		}
		if isExactResult && totalCandidates > limit {
			if card.Header.Extra == nil {
				card.Header.Extra = make(map[string]string)
			}
			card.Header.Extra["total_candidates"] = strconv.Itoa(totalCandidates)
		}
	}
	var extraSections []wire.Section
	if len(recall.ontologyHits) > 0 {
		extraSections = []wire.Section{buildOntologyWireSection(recall.ontologyHits)}
	}
	ckx1, finalCard, used := renderBudgetedCardWithSections(card, extraSections, budget)
	return &LocateResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		QueryKind:    cls.Kind,
		Matches:      matches,
		OntologyHits: recall.ontologyHits,
		RelatedTests: finalCard.RelatedTests,
		UsedTokens:   used,
	}, nil
}

// --- 3. TraceFlow (code_flow) ---

// TraceFlow traces execution/call/dispatch/concurrency flows from req.From
// (and shortest ALT path to req.To when provided).
func (e *Engine) TraceFlow(ctx context.Context, req FlowRequest) (*FlowResult, error) {
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("from", req.From, maxQueryBytes); err != nil {
		return nil, err
	}
	if err := validateBoundedString("to", req.To, maxQueryBytes); err != nil {
		return nil, err
	}
	cls := router.Classify(req.From)
	if err := validateRegexPatternIfActive(cls, req.From); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.To) != "" {
		toCls := router.Classify(req.To)
		if err := validateRegexPatternIfActive(toCls, req.To); err != nil {
			return nil, err
		}
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)
	depth := normalizeDepth(req.Depth, 3)
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	if dir == "" {
		dir = "both"
	}

	recall, err := e.recallSeeds(ctx, vc, req.From, cls, model.LayerProduction, recallModeOpts{})
	if err != nil {
		return nil, err
	}
	if shouldAbstain(vc, req.From, cls, recall, model.LayerProduction) {
		return abstainedFlowResult(vc, budget, "ABSTAINED: flow source symbol not found in indexed workspace"), nil
	}

	var coreSyms []model.Symbol
	for _, c := range recall.ranked {
		if sym, ok := vc.byID[c.ID]; ok && isProdScope(sym.Layer) && !recall.suppressedPKs[sym.SymPK] {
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

	explicitlyNamed := buildExplicitNamePKSet(vc, cls.ExtractedSymbols)
	decoyPKs := computeVTADIDecoySet(vc, coreSyms, explicitlyNamed)

	var pathSyms []model.Symbol
	var pathEdges []EdgeSummary
	var pathRelations []wire.Relation

	if strings.TrimSpace(req.To) != "" {
		toCls := router.Classify(req.To)
		toRecall, err := e.recallSeeds(ctx, vc, req.To, toCls, model.LayerProduction, recallModeOpts{})
		if err == nil {
			for _, tc := range toRecall.ranked {
				toSym, ok := vc.byID[tc.ID]
				if !ok || toRecall.suppressedPKs[toSym.SymPK] || decoyPKs[toSym.SymPK] {
					continue
				}
				pks, _, found := graph.ALTSearchPath(vc.prodOutAdj, vc.reachByPK, coreSyms[0].SymPK, toSym.SymPK, 0)
				if found {
					for i, pk := range pks {
						if sym, ok := vc.byPK[pk]; ok {
							pathSyms = append(pathSyms, sym)
						}
						if i+1 < len(pks) {
							u, v := pks[i], pks[i+1]
							if edge, okEdge := pickBestFlowEdge(vc, u, v); okEdge {
								srcS := vc.byPK[u]
								dstS := vc.byPK[v]
								srcQ := canonicalDisplayQName(srcS)
								dstQ := canonicalDisplayQName(dstS)
								pathEdges = append(pathEdges, EdgeSummary{
									Kind:       edge.KindID.String(),
									SrcQName:   srcQ,
									DstQName:   dstQ,
									Line:       edge.Line,
									Provenance: formatProvenance(edge),
								})
								pathRelations = append(pathRelations, wire.Relation{
									Dir:           "OUT",
									Edge:          edge.KindID.String(),
									Provenance:    formatProvenance(edge),
									FromLine:      edge.Line,
									SrcQName:      srcQ,
									TargetQName:   dstQ,
									File:          dstS.FilePath,
									Span:          formatSpan(dstS),
									ElidedSummary: buildElidedSummary(vc, e.store, dstS, edge.Line),
								})
							}
						}
					}
				}
				break
			}
		}
	}

	// BFS flow expansion from coreSyms up to depth hops (VTA/DI-filtered).
	relations, edgeSummaries, neighborSyms, relatedTests, unknownNotes := walkFlowGraph(vc, e.store, coreSyms, dir, depth, decoyPKs)
	if len(pathRelations) > 0 {
		relations = mergeUniqueRelations(pathRelations, relations)
		edgeSummaries = mergeUniqueEdgeSummaries(pathEdges, edgeSummaries)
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
			maxLines := anchoredBodyLineCap(i, budget, 80, 80)
			if bb, ok := buildAnchoredBody(vc, e.store, sym, maxLines); ok {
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
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("target", req.Target, maxQueryBytes); err != nil {
		return nil, err
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)
	depth := normalizeDepth(req.Depth, 3)

	targetSym, ambiguousSyms, ok := resolveTargetForImpact(vc, req.Target)
	if !ok && len(ambiguousSyms) > 0 {
		return e.buildAmbiguousImpactResult(vc, ambiguousSyms, budget), nil
	}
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
	// Always scan direct incoming edges and union them with reach_index D1PKs so
	// reach_index skips (e.g. self-recursive call loops or non-reach edge kinds)
	// never cause D1 misses.
	var extraD1 []model.Symbol
	for _, edge := range vc.edgesByDst[targetSym.SymPK] {
		if edge.IsCrossLayer || edge.KindID == model.EdgeTests {
			continue
		}
		if edge.SrcPK == targetSym.SymPK && (edge.Line <= 0 || edge.Line == targetSym.StartLine) {
			continue
		}
		s, ok := vc.byPK[edge.SrcPK]
		if !ok {
			continue
		}
		if (s.Kind == "file" || s.Kind == "module") && (edge.KindID == model.EdgeContains || edge.KindID == model.EdgeDefines || edge.KindID == model.EdgeImports) {
			continue
		}
		if !d1Set[edge.SrcPK] {
			d1Set[edge.SrcPK] = true
			extraD1 = append(extraD1, s)
		}
	}
	if len(extraD1) > 1 {
		sort.Slice(extraD1, func(i, j int) bool { return extraD1[i].SymPK < extraD1[j].SymPK })
	}
	d1Callers = append(d1Callers, extraD1...)

	var d2Callers []model.Symbol
	if depth >= 2 {
		for _, pk := range reach.D2PKs {
			if s, ok := vc.byPK[pk]; ok {
				d2Callers = append(d2Callers, s)
			}
		}
	}

	type impactCallerAgg struct {
		bestEdge model.Edge
		hasEdge  bool
		lines    []int
		lineSeen map[int]bool
	}
	aggByCaller := make(map[int64]*impactCallerAgg)
	for _, edge := range vc.edgesByDst[targetSym.SymPK] {
		if edge.IsCrossLayer || edge.KindID == model.EdgeTests {
			continue
		}
		if edge.SrcPK == targetSym.SymPK && (edge.Line <= 0 || edge.Line == targetSym.StartLine) {
			continue
		}
		agg := aggByCaller[edge.SrcPK]
		if agg == nil {
			agg = &impactCallerAgg{lineSeen: make(map[int]bool)}
			aggByCaller[edge.SrcPK] = agg
		}
		if !agg.hasEdge || edgeBetterForImpact(edge, agg.bestEdge) {
			agg.bestEdge = edge
			agg.hasEdge = true
		}
		if edge.Line > 0 && !agg.lineSeen[edge.Line] {
			agg.lineSeen[edge.Line] = true
			agg.lines = append(agg.lines, edge.Line)
		}
	}
	for _, agg := range aggByCaller {
		if len(agg.lines) > 1 {
			sort.Ints(agg.lines)
		}
	}

	relations := make([]wire.Relation, 0, len(d1Callers)+len(d2Callers))
	edgeSummaries := make([]EdgeSummary, 0, len(d1Callers)+len(d2Callers))
	targetQName := canonicalDisplayQName(targetSym)

	for _, caller := range d1Callers {
		agg := aggByCaller[caller.SymPK]
		edgeName := "calls"
		prov := caller.Provenance.String()
		bestLine := caller.StartLine
		var lines []int
		if agg != nil {
			lines = agg.lines
			if agg.hasEdge {
				edgeName = agg.bestEdge.KindID.String()
				prov = formatProvenance(agg.bestEdge)
			}
			if len(lines) > 0 {
				bestLine = lines[0]
			} else if agg.hasEdge && agg.bestEdge.Line > 0 {
				bestLine = agg.bestEdge.Line
			}
		}
		elidedSummary := caller.Signature
		if depth == 1 {
			elidedSummary = ""
		}
		callerQName := canonicalDisplayQName(caller)
		edgeSummaries = append(edgeSummaries, EdgeSummary{
			Kind:       edgeName,
			SrcQName:   callerQName,
			DstQName:   targetQName,
			Line:       bestLine,
			Provenance: prov,
		})
		relations = append(relations, wire.Relation{
			Dir:           "IN",
			Edge:          edgeName,
			Provenance:    prov,
			FromLine:      bestLine,
			FromLines:     lines,
			SrcQName:      callerQName,
			TargetQName:   targetQName,
			File:          caller.FilePath,
			Span:          formatSpan(caller),
			ElidedSummary: elidedSummary,
		})
	}
	for _, caller := range d2Callers {
		if len(relations) >= 24 {
			break
		}
		callerQName := canonicalDisplayQName(caller)
		var bestD2Edge model.Edge
		hasD2Edge := false
		for _, e := range vc.edgesBySrc[caller.SymPK] {
			if e.IsCrossLayer || e.KindID == model.EdgeTests {
				continue
			}
			if !d1Set[e.DstPK] {
				continue
			}
			if !hasD2Edge || edgeImpactPriority(e) > edgeImpactPriority(bestD2Edge) {
				bestD2Edge = e
				hasD2Edge = true
			}
		}
		edgeName := "d2_dependent"
		prov := caller.Provenance.String()
		line := caller.StartLine
		dstQName := targetQName
		if hasD2Edge {
			edgeName = bestD2Edge.KindID.String()
			prov = formatProvenance(bestD2Edge)
			if bestD2Edge.Line > 0 {
				line = bestD2Edge.Line
			}
			if inter, ok := vc.byPK[bestD2Edge.DstPK]; ok {
				dstQName = canonicalDisplayQName(inter)
			}
			edgeSummaries = append(edgeSummaries, EdgeSummary{
				Kind:       edgeName,
				SrcQName:   callerQName,
				DstQName:   dstQName,
				Line:       line,
				Provenance: prov,
			})
		}
		relations = append(relations, wire.Relation{
			Dir:           "IN",
			Edge:          edgeName,
			Provenance:    prov,
			FromLine:      line,
			SrcQName:      callerQName,
			TargetQName:   dstQName,
			File:          caller.FilePath,
			Span:          formatSpan(caller),
			ElidedSummary: caller.Signature,
		})
	}

	totalRels := len(relations)
	offset, end := computeImpactPagination(totalRels, req.Offset, req.Limit)
	pageRels := relations[offset:end]

	var relTests []wire.RelatedTest
	if req.IncludeTests {
		relTests = collectRelatedTests(vc, map[int64]bool{targetSym.SymPK: true})
	}

	extra := map[string]string{
		"d1": strconv.Itoa(len(d1Callers)),
	}
	if depth >= 2 {
		extra["d2"] = strconv.Itoa(len(reach.D2PKs))
		extra["d3"] = strconv.Itoa(reach.D3Count)
	}
	if offset > 0 {
		extra["offset"] = strconv.Itoa(offset)
	}
	if end < totalRels {
		extra["more"] = "true"
		extra["next_offset"] = strconv.Itoa(end)
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_impact",
			Mode:   fmt.Sprintf("d%d", depth),
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
			Extra:  extra,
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
		Relations:    pageRels,
		RelatedTests: relTests,
		Unknowns:     collectUnknowns(vc, []model.Symbol{targetSym}, nil),
		Compact:      depth == 1,
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	for {
		shown := len(finalCard.Relations)
		if offset+shown >= totalRels {
			break
		}
		wantNext := strconv.Itoa(offset + shown)
		if finalCard.Header.Extra["more"] == "true" && finalCard.Header.Extra["next_offset"] == wantNext && used <= budget {
			break
		}
		if finalCard.Header.Extra == nil {
			finalCard.Header.Extra = make(map[string]string)
		}
		finalCard.Header.Extra["more"] = "true"
		finalCard.Header.Extra["next_offset"] = wantNext
		if finalCard.Compact {
			wasTrimmed := finalCard.Header.Extra["truncated"] == "true"
			ckx1, finalCard, used = renderCompactBudgetedCard(finalCard, budget, end-offset, wasTrimmed)
		} else {
			ckx1, finalCard, used = renderBudgetedCard(finalCard, budget)
		}
		if len(finalCard.Relations) == 0 {
			finalCard.Header.Extra["next_offset"] = strconv.Itoa(offset)
			if finalCard.Compact {
				wasTrimmed := finalCard.Header.Extra["truncated"] == "true"
				ckx1, finalCard, used = renderCompactBudgetedCard(finalCard, budget, end-offset, wasTrimmed)
			} else {
				ckx1, finalCard, used = renderBudgetedCard(finalCard, budget)
			}
			break
		}
	}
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

func (e *Engine) buildAmbiguousImpactResult(vc *viewCache, ambiguous []model.Symbol, budget int) *ImpactResult {
	const maxCandidates = 20
	n := len(ambiguous)
	if n > maxCandidates {
		n = maxCandidates
	}
	core := make([]wire.CoreSymbol, 0, n)
	for _, sym := range ambiguous[:n] {
		core = append(core, wire.CoreSymbol{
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
	extra := map[string]string{
		"ambiguous":  "true",
		"candidates": strconv.Itoa(len(ambiguous)),
	}
	if len(ambiguous) > maxCandidates {
		extra["shown"] = strconv.Itoa(maxCandidates)
	}
	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_impact",
			Mode:   "ambiguous",
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
			Extra:  extra,
		},
		Core:     core,
		Unknowns: []string{"ambiguous: use id or qname@file:line"},
		Compact:  true,
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &ImpactResult{
		CKX1:       ckx1,
		Card:       finalCard,
		Abstained:  false,
		UsedTokens: used,
	}
}

// --- 5. VerifyLogic (code_verify_logic) ---

// VerifyLogic retrieves deterministic safety/liveness/logic/security findings
// (and optional on-demand rules.Analyzer findings) plus core source & constraints.
func (e *Engine) VerifyLogic(ctx context.Context, req VerifyLogicRequest) (*VerifyLogicResult, error) {
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("query", req.Query, maxQueryBytes); err != nil {
		return nil, err
	}
	cls := router.Classify(req.Query)
	if err := validateRegexPatternIfActive(cls, req.Query); err != nil {
		return nil, err
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)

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
		if s, ok := vc.byID[c.ID]; ok && isProdScope(s.Layer) {
			seedWeights[s.SymPK] = c.Score + 0.05
		}
	}
	ppr := graph.ComputePPR(vc.prodSymbols, vc.prodEdges, seedWeights, graph.DefaultPPROptions())
	coreSyms, decoyPKs := selectCoreSymbolsWithDecoys(vc, cls, recall, ppr, 3)
	if len(coreSyms) == 0 {
		return abstainedVerifyLogicResult(vc, budget, "ABSTAINED: verification target not found in indexed workspace"), nil
	}

	relations, edgeSummaries, neighborSyms, coWriterSyms, relatedTests, unknownNotes := collectNeighborhood(vc, e.store, coreSyms, ppr, true, decoyPKs)

	alerts, wireAlerts := collectCoherentCoreAlerts(vc, cls, coreSyms, neighborSyms, coWriterSyms, req.Category)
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

	constraints, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, true, true, 0, false)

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
			maxLines := anchoredBodyLineCap(i, budget, 80, 80)
			if bb, ok := buildAnchoredBody(vc, e.store, sym, maxLines); ok {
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
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBoundedString("target", req.Target, maxQueryBytes); err != nil {
		return nil, err
	}
	cls := router.Classify(req.Target)
	if err := validateRegexPatternIfActive(cls, req.Target); err != nil {
		return nil, err
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	budget := normalizeBudget(req.BudgetTokens, e.defaultBudgetTokens)

	cls.NeedsRationale = true
	if vc.viewGen == 0 {
		return e.getRationaleStandaloneVector(ctx, vc, req, budget)
	}
	recall, err := e.recallSeeds(ctx, vc, req.Target, cls, model.LayerProduction, recallModeOpts{
		BeforeUnix: req.BeforeUnix,
	})
	if err != nil {
		return nil, err
	}
	if shouldAbstain(vc, req.Target, cls, recall, model.LayerProduction) {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	var coreSyms []model.Symbol
	for _, c := range recall.ranked {
		if sym, ok := vc.byID[c.ID]; ok && isProdScope(sym.Layer) {
			coreSyms = append(coreSyms, sym)
			if len(coreSyms) >= 3 {
				break
			}
		}
	}
	if len(coreSyms) == 0 {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	allItems, wireConstraints := e.collectConstraintsAndHistory(ctx, vc, coreSyms, recall.vectorHits, true, req.IncludeHistory, req.BeforeUnix, false)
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
	ctx, err := normalizeContext(ctx)
	if err != nil {
		return nil, err
	}
	vc, err := e.getCache(ctx)
	if err != nil {
		return nil, err
	}
	stats, err := e.store.Stats(vc.viewGen)
	if err != nil {
		return nil, fmt.Errorf("workspace stats: %w", err)
	}
	var vg model.ViewGeneration
	var embedModel string
	var embedDims int
	if vc.viewGen == 0 {
		vg = model.ViewGeneration{ViewGen: 0, State: "vector_only"}
		embedModel, embedDims, _, _ = e.store.DetectVectorEmbedConfig()
		if embedModel == "" && e.bridge != nil && e.bridge.Embedder() != nil {
			embedModel = e.bridge.Embedder().ModelName()
			embedDims = e.bridge.Embedder().Dims()
		}
	} else {
		vg, err = e.store.GetViewGen(vc.viewGen)
		if err != nil {
			vg = model.ViewGeneration{ViewGen: vc.viewGen, State: "active"}
		}
	}
	manifest, err := e.store.GetManifest()
	if err != nil {
		manifest = map[string]string{}
	}

	rows := [][]string{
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
	}
	unknowns := []string{fmt.Sprintf("%d total unresolved_refs in workspace", stats.UnresolvedRefs)}
	if vc.viewGen == 0 {
		if embedModel != "" {
			rows = append(rows, []string{"embed_model", embedModel})
		}
		if embedDims > 0 {
			rows = append(rows, []string{"embed_dims", strconv.Itoa(embedDims)})
		}
		unknowns = []string{"vector-only mode: no active graph view_gen (view_gen=0)"}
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
				Rows:    rows,
			},
		},
		Unknowns: unknowns,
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
	hybridRes     vector.HybridSearchResult
	ontologyHits  []OntologyHit
	ontologyPKs   map[int64]float64
}

type recallModeOpts struct {
	SkipExact         bool
	ExactShortCircuit bool
	RegexShortCircuit bool
	VectorMin         float64
	BeforeUnix        int64
	IncludeSuperseded bool
}

func applyModeOverride(cls *router.Classification, mode string) recallModeOpts {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		return recallModeOpts{}
	case "exact":
		cls.Kind = router.KindExact
		cls.IsRegex = false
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
		if layer == model.LayerProduction && !isProdScope(sym.Layer) && sym.Layer != model.LayerOutside {
			return
		}
		if sym.Layer == model.LayerTest {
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
		rms, err := vc.matchRegexViaTrigrams(ctx, e.store, pat, layer, 100)
		if err != nil {
			return out, err
		}
		out.regexMatches = rms
		for _, rm := range rms {
			if rm.Symbol != nil {
				addCandidate(*rm.Symbol, 1.0, 0, true)
			}
		}
		if opts.RegexShortCircuit {
			return out, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return out, err
	}

	// Channel B: Tier-0 Exact Symbol Lookup on ExtractedSymbols (+ single-token query).
	if !opts.SkipExact {
		searchIdents := append([]string(nil), cls.ExtractedSymbols...)
		trimmedQ := strings.TrimSpace(query)
		if trimmedQ != "" && !strings.ContainsAny(trimmedQ, " \t\n") {
			if _, _, _, isSite := parseSiteQualifiedIdent(stripGenericParams(trimmedQ)); isSite {
				searchIdents = []string{trimmedQ}
			} else if len(searchIdents) == 0 {
				searchIdents = append(searchIdents, trimmedQ)
			}
		}
		for _, ident := range searchIdents {
			matches, suppressed := lookupSymbolCandidates(vc, ident, layer, cls.Kind == router.KindExact || opts.ExactShortCircuit)
			for _, pk := range suppressed {
				out.suppressedPKs[pk] = true
			}
			for _, m := range matches {
				addCandidate(m.sym, m.score, 0, true)
			}
		}
	}

	shortCircuitExact := opts.ExactShortCircuit && len(out.exactPKs) > 0

	// Channel C: Declaration-Only FTS5 + In-Memory Token & Source-Body Lexical Scoring.
	if !shortCircuitExact {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if ftsHits, err := e.store.SearchSymbolFTS(vc.viewGen, query, layer, 30); err == nil {
			for _, h := range ftsHits {
				addCandidate(h.Symbol, 0.45+0.40*h.Score, 0, false)
			}
		}
		if err := scoreTokenOverlap(ctx, vc, e.store, query, cls, layer, addCandidate); err != nil {
			return out, err
		}
	}

	// Channel D: Safety-Findings-Aware Boost when NeedsSafetyCheck is active.
	if !shortCircuitExact && cls.NeedsSafetyCheck {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		scoreSafetyFindingsChannel(vc, query, layer, addCandidate)
	}

	// Channel E: Hybrid Search (Dense INT8+FP32 KNN + FTS5 BM25 + Bi-Temporal/Negation) via Bridge + N:M Linked Symbols.
	if !shortCircuitExact && e.bridge != nil {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		vecFloor := opts.VectorMin
		if vecFloor <= 0 && e.bridge.Embedder() != nil {
			if _, isHash := e.bridge.Embedder().(*vector.LocalHashEmbedder); isHash {
				vecFloor = 0.22
			}
		}
		hRes, err := e.bridge.SearchHybrid(ctx, query, vector.HybridSearchOptions{
			TopK:              15,
			QueryKind:         string(cls.Kind),
			AsOfUnix:          opts.BeforeUnix,
			IncludeSuperseded: opts.IncludeSuperseded,
			NegatedTerms:      cls.NegatedTerms,
			HasExactSymbol:    len(out.exactPKs) > 0,
			VecAbstainFloor:   vecFloor,
		})
		if err != nil && ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err == nil {
			out.hybridRes = hRes
			if !hRes.Abstained && len(hRes.Hits) > 0 {
				out.vectorHits = make([]vector.VectorHit, 0, len(hRes.Hits))
				for _, hh := range hRes.Hits {
					effScore := math.Max(hh.Score, hh.VectorNorm)
					if hh.LexicalNorm > 0.5 && effScore < 0.25 {
						effScore = math.Max(effScore, hh.LexicalNorm*0.5)
					}
					out.vectorHits = append(out.vectorHits, vector.VectorHit{
						Chunk:           hh.Chunk,
						Score:           effScore,
						LinkedSymbolIDs: hh.LinkedSymbolIDs,
						Links:           hh.Links,
					})
					boost := effScore
					if hh.Chunk.Verified {
						boost += 0.15
					}
					for _, symID := range hh.LinkedSymbolIDs {
						if sym, ok := vc.byID[symID]; ok {
							addCandidate(sym, hh.LexicalNorm, boost, false)
						}
					}
				}
			}
		}
	}

	// Channel F: Verified Domain Ontology Expansion (0-overhead fast-path when DB has 0 domain ontology terms/assertions).
	if !shortCircuitExact {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if ontRes := e.expandOntologyForQuery(ctx, query); ontRes != nil {
			for symID, boost := range ontRes.boostBySym {
				if sym, ok := vc.byID[symID]; ok {
					addCandidate(sym, boost, boost, false)
					if out.ontologyPKs == nil {
						out.ontologyPKs = make(map[int64]float64)
					}
					if boost > out.ontologyPKs[sym.SymPK] {
						out.ontologyPKs[sym.SymPK] = boost
					}
				}
			}
			out.ontologyHits = ontRes.hits
		}
	}

	alpha := cls.Alpha
	out.ranked = vector.FuseHybridWithMeta(lexScores, vecScores, graphScores, string(cls.Kind), meta, vector.FusionOptions{
		OverrideAlpha:  &alpha,
		MaxPerFile:     6,
		DisableFileCap: shortCircuitExact,
	})
	applyQueryDisambiguation(vc, query, &out)
	return out, nil
}

func sortExactLocateCandidates(vc *viewCache, query string, layer model.Layer, ranked []vector.FusedCandidate) {
	if len(ranked) <= 1 {
		return
	}
	trimmedQ := strings.TrimSpace(query)
	normQ := stripGenericParams(trimmedQ)
	if baseIdent, _, _, hasSite := parseSiteQualifiedIdent(normQ); hasSite {
		normQ = baseIdent
	}
	normQ = stripOverloadSuffix(normQ)
	_, simple := splitQualAndSimple(normQ)

	layerPriority := func(symLayer model.Layer) int {
		if layer == "" || layer == model.LayerProduction {
			if isProdScope(symLayer) {
				return 0
			}
			if symLayer == model.LayerTest {
				return 1
			}
			return 2
		}
		if symLayer == layer {
			return 0
		}
		return 1
	}

	exactNamePriority := func(sym model.Symbol) int {
		if sym.SymbolID == trimmedQ || (normQ != "" && sym.QualifiedName == normQ) {
			return 2
		}
		if simple != "" && sym.SimpleName == simple {
			return 1
		}
		return 0
	}

	parsedQual := parseQualifierQuery(query)

	inDegree := func(sym model.Symbol) int {
		d := sym.InDegree
		if ec := len(vc.edgesByDst[sym.SymPK]); ec > d {
			d = ec
		}
		return d
	}

	sort.Slice(ranked, func(i, j int) bool {
		si, okI := vc.byID[ranked[i].ID]
		sj, okJ := vc.byID[ranked[j].ID]
		if !okI || !okJ {
			if okI != okJ {
				return okI
			}
			return ranked[i].ID < ranked[j].ID
		}
		if li, lj := layerPriority(si.Layer), layerPriority(sj.Layer); li != lj {
			return li < lj
		}
		if ei, ej := exactNamePriority(si), exactNamePriority(sj); ei != ej {
			return ei > ej
		}
		if qi, qj := exactQualifierPriorityForParsed(vc, si, parsedQual), exactQualifierPriorityForParsed(vc, sj, parsedQual); qi != qj {
			return qi > qj
		}
		if ai, aj := vc.hitsEffectiveScore(si), vc.hitsEffectiveScore(sj); ai != aj {
			return ai > aj
		}
		if di, dj := inDegree(si), inDegree(sj); di != dj {
			return di > dj
		}
		if si.FilePath != sj.FilePath {
			return si.FilePath < sj.FilePath
		}
		if si.StartLine != sj.StartLine {
			return si.StartLine < sj.StartLine
		}
		return si.SymbolID < sj.SymbolID
	})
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
		if layerAllows(sym.Layer, layer) {
			return []scoredSym{{sym: sym, score: 1.5}}, nil
		}
	}

	// Optional site-form `<qname>@<file>:<line>` disambiguation when Step 1 did not match.
	baseIdent, siteFile, siteLine, hasSite := parseSiteQualifiedIdent(norm)
	lookupBase := norm
	if hasSite {
		lookupBase = baseIdent
	}

	// Strip trailing parameter signature (e.g. "Handle(int,long)" or "Handle#(int,long)")
	// while keeping Go receiver prefixes "(*Type).Method" intact.
	normLookup := stripOverloadSuffix(lookupBase)

	// 2. QualifiedName exact match (including normalized receiver variants).
	var qMatches []model.Symbol
	qnameCandidates := qnameVariants(normLookup)
	if hasSite {
		qnameCandidates = append(qnameCandidates, qnameVariants(stripOverloadSuffix(norm))...)
	}
	for _, v := range qnameCandidates {
		if syms, ok := vc.byQName[v]; ok {
			for _, s := range syms {
				if layerAllows(s.Layer, layer) {
					qMatches = append(qMatches, s)
				}
			}
		}
	}

	// 3. Parse qualifier + simpleName (e.g., "core.Genesis", "bn256.PairingCheck",
	//    "FastExecutor.Apply", "consensus.Engine.VerifyHeader", "(*TxPool).ReorgReset").
	qual, simple := splitQualAndSimple(normLookup)
	if simple != "" {
		cands := vc.bySimpleLow[strings.ToLower(simple)]
		for _, s := range cands {
			if !layerAllows(s.Layer, layer) && s.Layer != model.LayerOutside {
				continue
			}
			if qual == "" {
				qMatches = append(qMatches, s)
				continue
			}
			if qualifierMatches(vc, s, qual) {
				qMatches = append(qMatches, s)
			}
		}
	}

	// Deduplicate.
	dedup := dedupSymbols(qMatches)
	directCount := len(dedup)

	// Promoted method resolution (e.g. FastExecutor.Apply -> (*BaseExecutor).Apply):
	// If qualifier names a struct that embeds another type, or a promoted symbol
	// shares the same (FileID, StartLine) as the underlying method, surface the
	// underlying method (and the embedding type when no direct method existed) with high score!
	promotedBaseTypePKs := make(map[int64]bool)
	if qual != "" && simple != "" {
		promotedMethods, embeddingTypes := resolvePromotedTargets(vc, qual, simple, dedup, layer)
		dedup = dedupSymbols(append(dedup, promotedMethods...))
		if directCount == 0 && len(promotedMethods) > 0 {
			for _, ts := range embeddingTypes {
				promotedBaseTypePKs[ts.SymPK] = true
			}
			dedup = dedupSymbols(append(dedup, embeddingTypes...))
		}
	}

	if hasSite {
		siteFileNorm := filepath.ToSlash(siteFile)
		fileMatched := make([]model.Symbol, 0, len(dedup))
		for _, s := range dedup {
			if filepath.ToSlash(s.FilePath) == siteFileNorm {
				fileMatched = append(fileMatched, s)
			}
		}
		dedup = filterBySiteLine(fileMatched, siteLine)
	}

	if len(dedup) == 0 {
		return nil, nil
	}

	// Prefer production symbols over external stubs on exact production lookups.
	if isExactKind && layer == model.LayerProduction {
		hasProd := false
		for _, s := range dedup {
			if isProdScope(s.Layer) {
				hasProd = true
				break
			}
		}
		if hasProd {
			filtered := make([]model.Symbol, 0, len(dedup))
			for _, s := range dedup {
				if s.Layer != model.LayerOutside {
					filtered = append(filtered, s)
				}
			}
			dedup = filtered
		}
	}

	// Prefer exact-case SimpleName matches over case-only mismatches when available.
	if isExactKind && simple != "" {
		hasExactCase := false
		for _, s := range dedup {
			if !promotedBaseTypePKs[s.SymPK] && s.SimpleName == simple {
				hasExactCase = true
				break
			}
		}
		if hasExactCase {
			filtered := make([]model.Symbol, 0, len(dedup))
			for _, s := range dedup {
				if promotedBaseTypePKs[s.SymPK] || s.SimpleName == simple {
					filtered = append(filtered, s)
				}
			}
			dedup = filtered
		}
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

	parsedQual := parseQualifierQuery(normLookup)
	out := make([]scoredSym, 0, len(dedup))
	for _, s := range dedup {
		sc := 1.0
		if qual != "" {
			if exactQualifierPriorityForParsed(vc, s, parsedQual) >= 2 {
				sc += 0.55
			} else if qualifierMatches(vc, s, qual) {
				sc += 0.35
			}
		}
		if promotedBaseTypePKs[s.SymPK] {
			// Embedding struct is included alongside the promoted Base.Method (slightly below the method).
			sc += 0.10
		} else if directCount == 0 && qual != "" {
			// Promoted target method found via embedded base type.
			sc += 0.30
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

func resolvePromotedTargets(vc *viewCache, qual, simple string, existing []model.Symbol, layer model.Layer) (methods []model.Symbol, embeddingTypes []model.Symbol) {
	// Case 1: Co-located symbol at same (FileID, StartLine) or linked via defines/calls.
	for _, s := range existing {
		if s.FileID != 0 && s.StartLine > 0 {
			for _, peer := range vc.byFileSpan[s.FileID] {
				if peer.SymPK != s.SymPK && peer.StartLine == s.StartLine && strings.EqualFold(peer.SimpleName, simple) {
					methods = append(methods, peer)
				}
			}
		}
		for _, edge := range vc.edgesBySrc[s.SymPK] {
			if edge.KindID == model.EdgeDefines || edge.KindID == model.EdgeCalls || edge.KindID == model.EdgeReferences {
				if dst, ok := vc.byPK[edge.DstPK]; ok && strings.EqualFold(dst.SimpleName, simple) {
					methods = append(methods, dst)
				}
			}
		}
	}

	// Case 2: Struct/Type `qual` has EdgeExtends / uses_type / references / contains->uses_type
	// to embedded base type `Base` (up to 3 hops), which declares method `simple`.
	qualSimple := qual
	if dot := strings.LastIndex(qualSimple, "."); dot >= 0 {
		qualSimple = qualSimple[dot+1:]
	}
	if colon := strings.LastIndex(qualSimple, "::"); colon >= 0 {
		qualSimple = qualSimple[colon+2:]
	}
	qualSimple = strings.Trim(qualSimple, "(*)")
	hasPkgQual := qualSimple != strings.Trim(qual, "(*)")

	for _, typeSym := range vc.bySimpleLow[strings.ToLower(qualSimple)] {
		if !layerAllows(typeSym.Layer, layer) {
			continue
		}
		if hasPkgQual && !qualifierMatches(vc, typeSym, qual) {
			continue
		}
		baseTypes := collectEmbeddedBaseTypes(vc, typeSym.SymPK, 3)
		for _, embType := range baseTypes {
			for _, cand := range vc.bySimpleLow[strings.ToLower(simple)] {
				if !isProdScope(cand.Layer) && !layerAllows(cand.Layer, layer) {
					continue
				}
				if cand.FileID == embType.FileID || qualifierMatches(vc, cand, embType.QualifiedName) || qualifierMatches(vc, cand, embType.SimpleName) {
					methods = append(methods, cand)
					embeddingTypes = append(embeddingTypes, typeSym)
				}
			}
		}
	}
	return dedupSymbols(methods), dedupSymbols(embeddingTypes)
}

func collectEmbeddedBaseTypes(vc *viewCache, startPK int64, maxDepth int) []model.Symbol {
	visited := map[int64]bool{startPK: true}
	type qItem struct {
		pk    int64
		depth int
	}
	queue := []qItem{{pk: startPK, depth: 0}}
	var bases []model.Symbol
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if cur.depth >= maxDepth {
			continue
		}
		for _, edge := range vc.edgesBySrc[cur.pk] {
			if edge.KindID != model.EdgeExtends && edge.KindID != model.EdgeUsesType && edge.KindID != model.EdgeReferences && edge.KindID != model.EdgeContains {
				continue
			}
			dst, ok := vc.byPK[edge.DstPK]
			if !ok || visited[dst.SymPK] {
				continue
			}
			visited[dst.SymPK] = true
			if dst.Kind == "type" || dst.Kind == "interface" || dst.Kind == "struct" || dst.Kind == "class" {
				bases = append(bases, dst)
				queue = append(queue, qItem{pk: dst.SymPK, depth: cur.depth + 1})
			} else if edge.KindID == model.EdgeContains {
				// Embedded field inside a struct: follow Field -[uses_type]-> Base.
				queue = append(queue, qItem{pk: dst.SymPK, depth: cur.depth + 1})
			}
		}
	}
	return bases
}

func qualifierMatches(vc *viewCache, sym model.Symbol, qual string) bool {
	qNorm := strings.ToLower(strings.Trim(qual, "(*)"))
	if qNorm == "" {
		return true
	}
	qnameLow := strings.ToLower(sym.QualifiedName)
	idLow := strings.ToLower(sym.SymbolID)
	fileLow := strings.ToLower(filepath.ToSlash(sym.FilePath))

	// Direct file/path match for qualifiers like "net/rx.c" or "handler.hpp".
	if strings.Contains(qNorm, "/") || reSourceFileExt.MatchString(qNorm) {
		if strings.Contains(fileLow, qNorm) || strings.Contains(idLow, qNorm) {
			return true
		}
	}

	// Split dotted qualifier parts (e.g. "consensus.Engine" -> ["consensus", "engine"]).
	parts := strings.FieldsFunc(qNorm, func(r rune) bool {
		return r == '.' || r == '/' || r == ':'
	})
	if vc != nil {
		if declaredPkg := vc.declaredPkgByPK[sym.SymPK]; declaredPkg != "" && len(parts) > 0 {
			if matchDeclaredPkgQualifier(sym, strings.ToLower(declaredPkg), parts) {
				return true
			}
		}
	}
	for _, p := range parts {
		p = strings.Trim(p, "(*)")
		if p == "" {
			continue
		}
		if !strings.Contains(qnameLow, p) && !strings.Contains(idLow, p) && !strings.Contains(fileLow, "/"+p+"/") {
			return false
		}
	}
	return true
}

func matchDeclaredPkgQualifier(sym model.Symbol, declaredLow string, rawParts []string) bool {
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		p = strings.Trim(p, "(*)")
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 || parts[0] != declaredLow {
		return false
	}
	if len(parts) == 1 {
		return true
	}
	rem := parts[1:]
	if typeSeg := symbolReceiverOrTypeSegment(sym); typeSeg != "" {
		rawSegs := strings.Split(typeSeg, ".")
		typeSegs := make([]string, 0, len(rawSegs))
		for _, s := range rawSegs {
			s = strings.Trim(stripGenericParams(s), "(*)")
			if s != "" {
				typeSegs = append(typeSegs, s)
			}
		}
		if len(rem) <= len(typeSegs) {
			offset := len(typeSegs) - len(rem)
			matched := true
			for i, r := range rem {
				if typeSegs[offset+i] != r {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	if len(rem) == 1 && strings.EqualFold(sym.SimpleName, rem[0]) {
		switch sym.Kind {
		case "type", "struct", "interface", "class":
			return true
		}
	}
	return false
}

func symbolReceiverOrTypeSegment(sym model.Symbol) string {
	symPath := ""
	if p, err := identity.Parse(sym.SymbolID); err == nil && p.SymbolPath != "" {
		symPath = p.SymbolPath
	} else if idx := strings.LastIndexByte(sym.QualifiedName, ':'); idx >= 0 {
		symPath = sym.QualifiedName[idx+1:]
		if at := strings.LastIndexByte(symPath, '@'); at >= 0 {
			symPath = symPath[:at]
		}
	} else {
		qname := sym.QualifiedName
		if dot := strings.LastIndexByte(qname, '.'); dot > 0 {
			prefix := qname[:dot]
			if pDot := strings.IndexByte(prefix, '.'); pDot >= 0 {
				return strings.ToLower(prefix[pDot+1:])
			}
			if strings.ContainsAny(prefix, "(*)") {
				return strings.ToLower(prefix)
			}
		}
		return ""
	}
	if dot := strings.LastIndexByte(symPath, '.'); dot > 0 {
		return strings.ToLower(symPath[:dot])
	}
	return ""
}

type parsedQualifierQuery struct {
	qual          string
	qualTrimmed   string
	isFileExt     bool
	singleSegment bool
	hasSlash      bool
	checkRecvOnly bool
	checkColonMod bool
	splits        [][2]string
}

func parseQualifierQuery(query string) parsedQualifierQuery {
	trimmedQ := strings.TrimSpace(query)
	if trimmedQ == "" {
		return parsedQualifierQuery{}
	}
	normQ := stripGenericParams(trimmedQ)
	if baseIdent, _, _, hasSite := parseSiteQualifiedIdent(normQ); hasSite {
		normQ = baseIdent
	}
	normQ = stripOverloadSuffix(normQ)

	var qual string
	if p, err := identity.Parse(normQ); err == nil && p.ModuleID != "" {
		qual = strings.TrimPrefix(p.ModuleID, "tu:")
		if dot := strings.LastIndexByte(p.SymbolPath, '.'); dot > 0 {
			qual += "." + p.SymbolPath[:dot]
		} else if dc := strings.LastIndex(p.SymbolPath, "::"); dc > 0 {
			qual += "::" + p.SymbolPath[:dc]
		}
	} else {
		qual, _ = splitQualAndSimple(normQ)
	}
	qualTrimmed := strings.TrimSpace(qual)
	if qualTrimmed == "" {
		return parsedQualifierQuery{}
	}

	pq := parsedQualifierQuery{
		qual:        qual,
		qualTrimmed: qualTrimmed,
		hasSlash:    strings.ContainsRune(qualTrimmed, '/'),
		isFileExt:   reSourceFileExt.MatchString(strings.ToLower(qualTrimmed)),
	}
	if pq.isFileExt {
		return pq
	}

	lastSlash := strings.LastIndexByte(qualTrimmed, '/')
	tail := qualTrimmed
	if lastSlash >= 0 {
		tail = qualTrimmed[lastSlash+1:]
	}
	hasDotInTail := strings.ContainsRune(tail, '.')
	hasColonInTail := strings.ContainsRune(tail, ':')
	if !hasDotInTail && !hasColonInTail {
		pq.singleSegment = true
		return pq
	}

	if lastSlash < 0 && !strings.ContainsRune(qualTrimmed, ':') {
		pq.checkRecvOnly = true
	}
	if hasDotInTail {
		if firstDot := strings.IndexByte(tail, '.'); firstDot > 0 {
			abs := lastSlash + 1 + firstDot
			pq.splits = append(pq.splits, [2]string{qualTrimmed[:abs], qualTrimmed[abs+1:]})
		}
		if lastDot := strings.LastIndexByte(tail, '.'); lastDot > 0 {
			abs := lastSlash + 1 + lastDot
			if len(pq.splits) == 0 || qualTrimmed[:abs] != pq.splits[0][0] {
				pq.splits = append(pq.splits, [2]string{qualTrimmed[:abs], qualTrimmed[abs+1:]})
			}
		}
	}
	if hasColonInTail {
		if dc := strings.LastIndex(tail, "::"); dc > 0 {
			abs := lastSlash + 1 + dc
			pq.splits = append(pq.splits, [2]string{qualTrimmed[:abs], qualTrimmed[abs+2:]})
		} else if sc := strings.IndexByte(tail, ':'); sc > 0 && (sc+1 >= len(tail) || tail[sc+1] != ':') {
			abs := lastSlash + 1 + sc
			pq.splits = append(pq.splits, [2]string{qualTrimmed[:abs], qualTrimmed[abs+1:]})
		}
	}
	if strings.Contains(qualTrimmed, "::") && !hasDotInTail {
		pq.checkColonMod = true
	}
	return pq
}

// exactQualifierPriorityForParsed ranks how accurately sym matches pq's qualifier:
// 2 = exact declared package, exact module suffix, and/or exact receiver/owner match;
// 1 = ancestor/substring qualifier match via qualifierMatches;
// 0 = bare query (no qualifier) or non-matching qualifier.
func exactQualifierPriorityForParsed(vc *viewCache, sym model.Symbol, pq parsedQualifierQuery) int {
	if pq.qualTrimmed == "" {
		return 0
	}
	declPkg := strings.ToLower(symbolDeclaredPkg(vc, sym))
	modLow := symbolModulePath(sym)
	recvSegs := symbolReceiverSegments(sym)

	pkgMatches := func(pkgQual string) bool {
		clean := strings.ToLower(strings.Trim(strings.TrimSpace(pkgQual), "(*)"))
		if clean == "" {
			return false
		}
		if declPkg != "" && !strings.ContainsAny(clean, "/:") && declPkg == clean {
			return true
		}
		if modLow != "" {
			if modLow == clean || strings.HasSuffix(modLow, "/"+clean) || strings.HasSuffix(modLow, "::"+clean) {
				return true
			}
		}
		return false
	}

	recvMatches := func(recvQual string) bool {
		rqParts := splitCleanQualifierParts(recvQual)
		if len(rqParts) == 0 || len(recvSegs) == 0 {
			return false
		}
		if len(rqParts) == 1 {
			return recvSegs[len(recvSegs)-1] == rqParts[0]
		}
		if len(rqParts) > len(recvSegs) {
			return false
		}
		offset := len(recvSegs) - len(rqParts)
		for i, rp := range rqParts {
			if recvSegs[offset+i] != rp {
				return false
			}
		}
		return true
	}

	if pq.isFileExt {
		fq := strings.ToLower(filepath.ToSlash(pq.qualTrimmed))
		fp := strings.ToLower(filepath.ToSlash(sym.FilePath))
		if modLow == fq || strings.HasSuffix(modLow, "/"+fq) ||
			(fp != "" && (fp == fq || strings.HasSuffix(fp, "/"+fq) || (!strings.Contains(fq, "/") && filepath.Base(fp) == fq))) {
			return 2
		}
		if qualifierMatches(vc, sym, pq.qual) {
			return 1
		}
		return 0
	}

	if pq.singleSegment {
		if pkgMatches(pq.qualTrimmed) || (!pq.hasSlash && recvMatches(pq.qualTrimmed)) {
			return 2
		}
		if qualifierMatches(vc, sym, pq.qual) {
			return 1
		}
		return 0
	}

	if pq.checkRecvOnly && recvMatches(pq.qualTrimmed) {
		return 2
	}
	for _, sp := range pq.splits {
		if pkgMatches(sp[0]) && recvMatches(sp[1]) {
			return 2
		}
	}
	if pq.checkColonMod && pkgMatches(pq.qualTrimmed) {
		return 2
	}
	if qualifierMatches(vc, sym, pq.qual) {
		return 1
	}
	return 0
}

func symbolDeclaredPkg(vc *viewCache, sym model.Symbol) string {
	if vc != nil {
		if pkg := vc.declaredPkgByPK[sym.SymPK]; pkg != "" {
			return pkg
		}
	}
	if sym.AttrsJSON != "" && strings.Contains(sym.AttrsJSON, `"pkg"`) {
		var attrs struct {
			Pkg string `json:"pkg"`
		}
		if json.Unmarshal([]byte(sym.AttrsJSON), &attrs) == nil && attrs.Pkg != "" {
			return attrs.Pkg
		}
	}
	return ""
}

func symbolModulePath(sym model.Symbol) string {
	if sym.SymbolID != "" {
		if p, err := identity.Parse(sym.SymbolID); err == nil && p.ModuleID != "" {
			return strings.TrimPrefix(strings.ToLower(p.ModuleID), "tu:")
		}
	}
	qname := strings.TrimSpace(sym.QualifiedName)
	if qname == "" {
		return ""
	}
	if at := strings.LastIndexByte(qname, '@'); at > 0 {
		qname = qname[:at]
	}
	if colon := strings.LastIndexByte(qname, ':'); colon > 0 && qname[colon-1] != ':' {
		return strings.ToLower(qname[:colon])
	}
	searchFrom := 0
	if slash := strings.LastIndexByte(qname, '/'); slash >= 0 {
		searchFrom = slash + 1
	}
	if relDot := strings.IndexByte(qname[searchFrom:], '.'); relDot > 0 {
		prefix := qname[:searchFrom+relDot]
		if !strings.ContainsAny(prefix, "(*)") {
			return strings.ToLower(prefix)
		}
	}
	return ""
}

func symbolReceiverSegments(sym model.Symbol) []string {
	var symPath string
	if p, err := identity.Parse(sym.SymbolID); err == nil && p.SymbolPath != "" {
		symPath = p.SymbolPath
	} else if idx := strings.LastIndexByte(sym.QualifiedName, ':'); idx >= 0 && (idx == 0 || sym.QualifiedName[idx-1] != ':') {
		symPath = sym.QualifiedName[idx+1:]
		if at := strings.LastIndexByte(symPath, '@'); at >= 0 {
			symPath = symPath[:at]
		}
	} else {
		qname := strings.TrimSpace(sym.QualifiedName)
		if at := strings.LastIndexByte(qname, '@'); at > 0 {
			qname = qname[:at]
		}
		if dot := strings.LastIndexByte(qname, '.'); dot > 0 {
			prefix := qname[:dot]
			searchFrom := 0
			if slash := strings.LastIndexByte(prefix, '/'); slash >= 0 {
				searchFrom = slash + 1
			}
			if relDot := strings.IndexByte(prefix[searchFrom:], '.'); relDot >= 0 {
				symPath = qname[searchFrom+relDot+1:]
			} else if strings.ContainsAny(prefix, "(*)") {
				symPath = qname
			}
		} else if dc := strings.LastIndex(qname, "::"); dc > 0 {
			symPath = qname
		}
	}
	if symPath == "" {
		return nil
	}
	var owner string
	if dot := strings.LastIndexByte(symPath, '.'); dot > 0 {
		owner = symPath[:dot]
	} else if dc := strings.LastIndex(symPath, "::"); dc > 0 {
		owner = symPath[:dc]
	}
	if owner == "" {
		return nil
	}
	return splitCleanQualifierParts(owner)
}

func splitCleanQualifierParts(s string) []string {
	cleaned := stripGenericParams(strings.TrimSpace(s))
	cleaned = strings.ReplaceAll(cleaned, "::", ".")
	raw := strings.Split(cleaned, ".")
	parts := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.ToLower(strings.Trim(strings.TrimSpace(p), "(*)"))
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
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
	ctx context.Context,
	vc *viewCache,
	store *sqlite.Store,
	query string,
	cls router.Classification,
	layer model.Layer,
	addCandidate func(sym model.Symbol, lex, vec float64, isExact bool),
) error {
	tokens := tokenizeQueryTerms(query)
	if len(tokens) == 0 {
		return nil
	}

	for _, sym := range vc.allSymbols {
		if layer == model.LayerProduction && !isProdScope(sym.Layer) {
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
		return nil
	}
	var bodyTokens []string
	for _, tok := range tokens {
		if utf8.RuneCountInString(tok) >= 2 && (!isASCIIString(tok) || len(tok) >= 4) {
			bodyTokens = append(bodyTokens, tok)
		}
	}
	if len(bodyTokens) == 0 {
		return nil
	}
	for _, fid := range vc.layerFileIDs[0] {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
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
	return nil
}

func scoreSafetyFindingsChannel(
	vc *viewCache,
	query string,
	layer model.Layer,
	addCandidate func(sym model.Symbol, lex, vec float64, isExact bool),
) {
	lowerQ := strings.ToLower(query)
	ruleKeywords := map[string][]string{
		"LOCK_ORDER_INVERSION":              {"deadlock", "lock order", "inversion", "mutex", "데드락", "교착"},
		"UNPROTECTED_SHARED_WRITE":          {"unprotected", "data race", "concurrent write", "without holding", "레이스"},
		"GOROUTINE_BLOCKING_SEND_NO_CANCEL": {"goroutine", "blocking", "accumulate", "shutdown", "unboundedly", "고루틴", "누수"},
		"DEFER_UNLOCK_IN_LOOP":              {"defer", "unlock in loop", "self-deadlock"},
		"SHADOWED_ERR":                      {"shadow", "shadowed", "return nil", "fails"},
		"RESOURCE_LEAK_EARLY_RETURN":        {"resource leak", "fd leak", "close()", "early return"},
		"DISCARDED_ERROR_RETURN":            {"discarded error", "ignored error", "unchecked error"},
		"UNGUARDED_STATE_MUTATION":          {"unguarded", "quorum", "mutates", "mutation", "without checking", "override"},
		"TAINT_SQL_INJECTION":               {"sql", "taint", "injection", "unsanitized", "query parameter", "인젝션"},
		"SECRET_EXPOSURE_LOG":               {"secret", "private key", "plaintext", "structured log", "slog", "비밀키", "노출"},
		"INTEGER_OVERFLOW_UNCHECKED_CAST":   {"overflow", "unchecked cast", "uint64", "int64", "오버플로우"},
	}

	for symPK, list := range vc.findings {
		sym, ok := vc.byPK[symPK]
		if !ok {
			continue
		}
		if layer == model.LayerProduction && !isProdScope(sym.Layer) {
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
		if len(recall.ontologyHits) > 0 && len(recall.ranked) > 0 {
			return false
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
		return layerAllows(s.Layer, layer) || s.Layer == model.LayerOutside
	}
	if s, ok := vc.byID[norm]; ok && layerAllowed(s) {
		return true
	}
	normLookup := stripOverloadSuffix(norm)
	if syms, ok := vc.byQName[normLookup]; ok {
		for _, s := range syms {
			if layerAllowed(s) {
				return true
			}
		}
	}
	qual, simple := splitQualAndSimple(normLookup)
	if simple != "" {
		cands := vc.bySimpleLow[strings.ToLower(simple)]
		for _, s := range cands {
			if layerAllowed(s) && (qual == "" || qualifierMatches(vc, s, qual)) {
				return true
			}
		}
		if qual != "" {
			if methods, _ := resolvePromotedTargets(vc, qual, simple, nil, layer); len(methods) > 0 {
				return true
			}
		}
	}
	return false
}

func selectCoreSymbolsWithDecoys(vc *viewCache, cls router.Classification, recall recallBundle, pprScores map[int64]float64, maxCore int) ([]model.Symbol, map[int64]bool) {
	type scored struct {
		sym   model.Symbol
		score float64
	}
	seen := make(map[int64]bool)
	var pool []scored
	var poolSyms []model.Symbol

	for _, c := range recall.ranked {
		sym, ok := vc.byID[c.ID]
		if !ok || !isProdScope(sym.Layer) {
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
		if b := recall.ontologyPKs[sym.SymPK]; b > 0 {
			sc += b
		}
		pool = append(pool, scored{sym: sym, score: sc})
		poolSyms = append(poolSyms, sym)
	}

	// Include top PPR neighbors if pool is small (e.g. multi-hop root-cause or registration).
	if len(pool) < maxCore*2 {
		for pk, ppr := range pprScores {
			if seen[pk] || ppr <= 0 {
				continue
			}
			sym, ok := vc.byPK[pk]
			if !ok || !isProdScope(sym.Layer) || sym.Kind == "file" || sym.Kind == "module" {
				continue
			}
			if recall.suppressedPKs[pk] {
				continue
			}
			seen[pk] = true
			pool = append(pool, scored{sym: sym, score: 0.30 * ppr})
			poolSyms = append(poolSyms, sym)
		}
	}

	explicitlyNamed := buildExplicitNamePKSet(vc, cls.ExtractedSymbols)
	decoyPKs := computeVTADIDecoySet(vc, poolSyms, explicitlyNamed)

	filtered := pool[:0]
	for _, p := range pool {
		if decoyPKs[p.sym.SymPK] {
			continue
		}
		filtered = append(filtered, p)
	}
	pool = filtered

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
	return out, decoyPKs
}

func collectNeighborhood(
	vc *viewCache,
	store *sqlite.Store,
	coreSyms []model.Symbol,
	pprScores map[int64]float64,
	safetyOrRootCause bool,
	decoyPKs map[int64]bool,
) ([]wire.Relation, []EdgeSummary, []model.Symbol, []model.Symbol, []wire.RelatedTest, []string) {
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
	coWriterMap := make(map[int64]model.Symbol)

	for _, core := range coreSyms {
		coreQ := canonicalDisplayQName(core)
		// Pre-check whether this symbol has VTA/DI/verified dispatches_to edges.
		hasVTA := vc.hasStrongDispatch(core.SymPK)
		hasCHA := false
		for _, e := range vc.edgesBySrc[core.SymPK] {
			if e.KindID == model.EdgeDispatchesTo && isCHADecoyEdge(e) {
				hasCHA = true
				break
			}
		}
		if !hasVTA && hasCHA {
			unknownNotes = append(unknownNotes, fmt.Sprintf("interface dispatch for %s uses type_hierarchy (CHA) fallback", coreQ))
		}

		// Outgoing edges (production + outside boundary callees).
		for _, edge := range vc.edgesBySrc[core.SymPK] {
			if edge.KindID == model.EdgeTests || edge.KindID == model.EdgeContains || edge.KindID == model.EdgeImports {
				continue
			}
			if edge.KindID == model.EdgeDispatchesTo && hasVTA && isCHADecoyEdge(edge) {
				continue
			}
			dst, ok := vc.byPK[edge.DstPK]
			if !ok {
				continue
			}
			if dst.Layer == model.LayerTest {
				continue
			}
			if decoyPKs[dst.SymPK] {
				continue
			}
			key := fmt.Sprintf("OUT|%d|%d|%d|%d", core.SymPK, edge.KindID, dst.SymPK, edge.Line)
			if seenRel[key] {
				continue
			}
			seenRel[key] = true
			neighborMap[dst.SymPK] = dst

			prio := graph.ProvenanceTierWeight(edge.Provenance, edge.DispatchKind) + pprScores[dst.SymPK]
			if safetyOrRootCause && isSafetyConcurrencyEdge(edge.KindID) {
				prio += 0.45
			} else if isSalientRelationEdge(edge.KindID) {
				prio += 0.25
			}
			if edge.KindID == model.EdgeExtends {
				prio += 0.20
			}

			dstQ := canonicalDisplayQName(dst)
			cands = append(cands, relCand{
				rel: wire.Relation{
					Dir:           "OUT",
					Edge:          edge.KindID.String(),
					Provenance:    formatProvenance(edge),
					FromLine:      edge.Line,
					SrcQName:      coreQ,
					TargetQName:   dstQ,
					File:          dst.FilePath,
					Span:          formatSpan(dst),
					ElidedSummary: buildElidedSummary(vc, store, dst, edge.Line),
				},
				summary: EdgeSummary{
					Kind:       edge.KindID.String(),
					SrcQName:   coreQ,
					DstQName:   dstQ,
					Line:       edge.Line,
					Provenance: formatProvenance(edge),
				},
				neighbor: dst,
				priority: prio,
			})

			// Shared-field co-writer expansion: when safety/root-cause is active and
			// a core symbol writes field F, surface sibling production writers of F.
			if safetyOrRootCause && edge.KindID == model.EdgeWritesField {
				fieldSym := dst
				fieldQ := dstQ
				for _, wEdge := range vc.edgesByDst[fieldSym.SymPK] {
					if wEdge.KindID != model.EdgeWritesField || wEdge.SrcPK == core.SymPK {
						continue
					}
					if decoyPKs[wEdge.SrcPK] {
						continue
					}
					writer, okW := vc.byPK[wEdge.SrcPK]
					if !okW || !isProdScope(writer.Layer) || writer.Kind == "file" || writer.Kind == "module" {
						continue
					}
					coWriterMap[writer.SymPK] = writer
					neighborMap[writer.SymPK] = writer
					if coreSet[writer.SymPK] {
						continue
					}
					wKey := fmt.Sprintf("CW|%d|%d|%d|%d", writer.SymPK, wEdge.KindID, fieldSym.SymPK, wEdge.Line)
					if seenRel[wKey] {
						continue
					}
					seenRel[wKey] = true
					wQ := canonicalDisplayQName(writer)
					wPrio := graph.ProvenanceTierWeight(wEdge.Provenance, wEdge.DispatchKind) + pprScores[writer.SymPK] + 0.40
					if len(vc.findings[writer.SymPK]) > 0 {
						wPrio += 0.25
					}
					cands = append(cands, relCand{
						rel: wire.Relation{
							Dir:           "IN",
							Edge:          wEdge.KindID.String(),
							Provenance:    formatProvenance(wEdge),
							FromLine:      wEdge.Line,
							SrcQName:      wQ,
							TargetQName:   fieldQ,
							File:          writer.FilePath,
							Span:          formatSpan(writer),
							ElidedSummary: buildElidedSummary(vc, store, writer, wEdge.Line),
						},
						summary: EdgeSummary{
							Kind:       wEdge.KindID.String(),
							SrcQName:   wQ,
							DstQName:   fieldQ,
							Line:       wEdge.Line,
							Provenance: formatProvenance(wEdge),
						},
						neighbor: writer,
						priority: wPrio,
					})
				}
			}
		}

		// Incoming edges (production callers, field writers, invocators).
		for _, edge := range vc.edgesByDst[core.SymPK] {
			if edge.KindID == model.EdgeTests || edge.KindID == model.EdgeContains || edge.KindID == model.EdgeImports {
				continue
			}
			if edge.KindID == model.EdgeDispatchesTo && isCHADecoyEdge(edge) && vc.hasStrongDispatch(edge.SrcPK) {
				continue
			}
			src, ok := vc.byPK[edge.SrcPK]
			if !ok || !isProdScope(src.Layer) {
				continue
			}
			if decoyPKs[src.SymPK] {
				continue
			}
			key := fmt.Sprintf("IN|%d|%d|%d|%d", src.SymPK, edge.KindID, core.SymPK, edge.Line)
			if seenRel[key] {
				continue
			}
			seenRel[key] = true
			neighborMap[src.SymPK] = src

			prio := graph.ProvenanceTierWeight(edge.Provenance, edge.DispatchKind) + pprScores[src.SymPK] + 0.15
			if safetyOrRootCause && isSafetyConcurrencyEdge(edge.KindID) {
				prio += 0.35
			} else if isSalientRelationEdge(edge.KindID) && safetyOrRootCause {
				prio += 0.20
			}
			srcQ := canonicalDisplayQName(src)
			cands = append(cands, relCand{
				rel: wire.Relation{
					Dir:           "IN",
					Edge:          edge.KindID.String(),
					Provenance:    formatProvenance(edge),
					FromLine:      edge.Line,
					SrcQName:      srcQ,
					TargetQName:   coreQ,
					File:          src.FilePath,
					Span:          formatSpan(src),
					ElidedSummary: buildElidedSummary(vc, store, src, edge.Line),
				},
				summary: EdgeSummary{
					Kind:       edge.KindID.String(),
					SrcQName:   srcQ,
					DstQName:   coreQ,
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
		if cands[i].rel.SrcQName != cands[j].rel.SrcQName {
			return cands[i].rel.SrcQName < cands[j].rel.SrcQName
		}
		return cands[i].rel.TargetQName < cands[j].rel.TargetQName
	})

	maxRels := 10
	if safetyOrRootCause {
		maxRels = 12
	}
	if len(cands) > maxRels {
		cands = cands[:maxRels]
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
	coWriters := make([]model.Symbol, 0, len(coWriterMap))
	for _, s := range coWriterMap {
		coWriters = append(coWriters, s)
	}

	relatedTests := collectRelatedTests(vc, coreSet)
	return relations, edgeSummaries, neighbors, coWriters, relatedTests, unknownNotes
}

func walkFlowGraph(
	vc *viewCache,
	store *sqlite.Store,
	seeds []model.Symbol,
	dir string,
	maxDepth int,
	decoyPKs map[int64]bool,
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
		curQ := canonicalDisplayQName(cur.sym)
		if dir == "forward" || dir == "both" {
			hasVTA := vc.hasStrongDispatch(cur.sym.SymPK)
			outEdges := sortedFlowEdges(vc.edgesBySrc[cur.sym.SymPK])
			for _, e := range outEdges {
				if e.KindID == model.EdgeTests || e.KindID == model.EdgeContains || e.KindID == model.EdgeImports {
					continue
				}
				if e.KindID == model.EdgeDispatchesTo && hasVTA && isCHADecoyEdge(e) {
					continue
				}
				dst, ok := vc.byPK[e.DstPK]
				if !ok || dst.Layer == model.LayerTest || decoyPKs[dst.SymPK] {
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
						SrcQName:      curQ,
						TargetQName:   dstQ,
						File:          dst.FilePath,
						Span:          formatSpan(dst),
						ElidedSummary: buildElidedSummary(vc, store, dst, e.Line),
					})
					summaries = append(summaries, EdgeSummary{
						Kind:       e.KindID.String(),
						SrcQName:   curQ,
						DstQName:   dstQ,
						Line:       e.Line,
						Provenance: formatProvenance(e),
					})
				}
				if !visited[dst.SymPK] && isProdScope(dst.Layer) {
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
			inEdges := sortedFlowEdges(vc.edgesByDst[cur.sym.SymPK])
			for _, e := range inEdges {
				if e.KindID == model.EdgeTests || e.KindID == model.EdgeContains || e.KindID == model.EdgeImports {
					continue
				}
				if e.KindID == model.EdgeDispatchesTo && isCHADecoyEdge(e) && vc.hasStrongDispatch(e.SrcPK) {
					continue
				}
				src, ok := vc.byPK[e.SrcPK]
				if !ok || !isProdScope(src.Layer) || decoyPKs[src.SymPK] {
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
						SrcQName:      srcQ,
						TargetQName:   curQ,
						File:          src.FilePath,
						Span:          formatSpan(src),
						ElidedSummary: buildElidedSummary(vc, store, src, e.Line),
					})
					summaries = append(summaries, EdgeSummary{
						Kind:       e.KindID.String(),
						SrcQName:   srcQ,
						DstQName:   curQ,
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
		if len(relations) >= 36 {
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
	return collectCoherentCoreAlerts(vc, router.Classification{}, coreSyms, neighborSyms, nil, "")
}

func collectCoherentCoreAlerts(vc *viewCache, cls router.Classification, coreSyms, neighborSyms, coWriterSyms []model.Symbol, category string) ([]AlertItem, []wire.Alert) {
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
	scopeSeen := map[int64]bool{coreSyms[0].SymPK: true}
	for _, s := range coreSyms[1:] {
		if (connected[s.SymPK] || symbolNamedInQuery(s, cls.ExtractedSymbols)) && !scopeSeen[s.SymPK] {
			scopeSeen[s.SymPK] = true
			alertScope = append(alertScope, s)
		}
	}

	items, wireAlerts := collectAlertsForSymbolsFiltered(vc, alertScope, category)
	if (cls.NeedsSafetyCheck || cls.Kind == router.KindRootCause) && len(coWriterSyms) > 0 {
		var cwScope []model.Symbol
		for _, w := range coWriterSyms {
			if !scopeSeen[w.SymPK] {
				cwScope = append(cwScope, w)
			}
		}
		if len(cwScope) > 0 {
			cwItems, _ := collectAlertsForSymbolsFiltered(vc, cwScope, category)
			onlySharedWrite := len(items) > 0
			for _, it := range cwItems {
				if onlySharedWrite && !isSharedWriteRule(it.RuleID) {
					continue
				}
				items = append(items, it)
			}
			items, wireAlerts = dedupAndSortAlerts(items)
		}
	}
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

func isSharedWriteRule(ruleID string) bool {
	switch ruleID {
	case "UNPROTECTED_SHARED_WRITE", "UNGUARDED_STATE_MUTATION", "LOCK_ORDER_INVERSION":
		return true
	default:
		return false
	}
}

func dedupAndSortAlerts(in []AlertItem) ([]AlertItem, []wire.Alert) {
	seen := make(map[string]bool, len(in))
	items := make([]AlertItem, 0, len(in))
	for _, it := range in {
		key := it.RuleID + "|" + it.FileLine
		if seen[key] {
			continue
		}
		seen[key] = true
		items = append(items, it)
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

func symbolNamedInQuery(sym model.Symbol, extracted []string) bool {
	for _, ident := range extracted {
		_, simple := splitQualAndSimple(stripGenericParams(ident))
		if strings.EqualFold(simple, sym.SimpleName) {
			return true
		}
	}
	return false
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
	includeSuperseded bool,
) ([]ConstraintItem, []wire.Constraint) {
	symIDs := expandCoreAndEnclosingSymbolIDs(vc, coreSyms)

	var items []ConstraintItem
	seen := make(map[string]bool)
	addItem := func(sourceID, role, verified, summary, driftStatus, authorType string) {
		if sourceID == "" || seen[sourceID+"|"+role] {
			return
		}
		seen[sourceID+"|"+role] = true
		items = append(items, ConstraintItem{
			SourceID:    sourceID,
			Role:        role,
			Verified:    verified,
			Summary:     compactSingleLine(summary, 240),
			DriftStatus: driftStatus,
			AuthorType:  authorType,
		})
	}

	if e.bridge != nil && len(symIDs) > 0 {
		if rationales, err := e.bridge.GetConstraintsForSymbolsAt(symIDs, beforeUnix, includeSuperseded); err == nil {
			for _, r := range rationales {
				if r.Chunk.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || r.Chunk.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
					continue
				}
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
				addItem(r.Chunk.ChunkID, r.Link.Role, ver, summary, r.Chunk.DriftStatus, r.Chunk.AuthorType)
			}
		}
	}

	// Include matched policy/invariant vector chunks when rationale/safety query hits them.
	if includeVectorRationale {
		for _, vh := range vectorHits {
			if vh.Chunk.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || vh.Chunk.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
				continue
			}
			if vh.Score < 0.25 {
				continue
			}
			if beforeUnix > 0 {
				if vh.Chunk.ValidFrom > beforeUnix {
					continue
				}
				if vh.Chunk.ValidUntil != nil && *vh.Chunk.ValidUntil <= beforeUnix {
					continue
				}
			} else if !includeSuperseded {
				if vh.Chunk.SupersededBy != "" || vh.Chunk.ValidUntil != nil {
					continue
				}
			}
			if !includeHistory && (vh.Chunk.SourceKind == "pr" || vh.Chunk.SourceKind == "commit") {
				continue
			}
			switch vh.Chunk.SourceKind {
			case "invariant", "policy", "adr", "pr", "decision", "incident":
			default:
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
			addItem(vh.Chunk.ChunkID, role, ver, summary, vh.Chunk.DriftStatus, vh.Chunk.AuthorType)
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
					addItem(ch.Request.CRID, "changes", ver, summary, "", ch.Request.AuthorRole)
				}
			}
		}
	}

	return items, buildWireConstraints(items)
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
	var allCands []scoredSym
	seen := make(map[int64]bool)
	for _, ident := range idents {
		cands, _ := lookupSymbolCandidates(vc, ident, model.LayerProduction, true)
		for _, c := range cands {
			if !seen[c.sym.SymPK] {
				seen[c.sym.SymPK] = true
				allCands = append(allCands, c)
			}
		}
	}
	if len(allCands) == 0 {
		return model.Symbol{}, false
	}
	fileQuals := extractFileQualifiers(q)
	paramHints := extractOverloadParamHints(q)
	hasFileMatch := false
	if len(fileQuals) > 0 {
		for _, c := range allCands {
			if symMatchesFileQualifiers(c.sym, fileQuals) {
				hasFileMatch = true
				break
			}
		}
	}
	hasOverloadMatch := false
	if len(paramHints) > 0 {
		for _, c := range allCands {
			if symMatchesOverloadHints(c.sym, paramHints) {
				hasOverloadMatch = true
				break
			}
		}
	}
	for i := range allCands {
		if hasFileMatch && symMatchesFileQualifiers(allCands[i].sym, fileQuals) {
			allCands[i].score += 0.60
		}
		if hasOverloadMatch && symMatchesOverloadHints(allCands[i].sym, paramHints) {
			allCands[i].score += 0.60
		}
	}
	sort.Slice(allCands, func(i, j int) bool {
		if allCands[i].score != allCands[j].score {
			return allCands[i].score > allCands[j].score
		}
		return allCands[i].sym.SymPK < allCands[j].sym.SymPK
	})
	return allCands[0].sym, true
}

func resolveTargetForImpact(vc *viewCache, rawTarget string) (model.Symbol, []model.Symbol, bool) {
	q := strings.TrimSpace(rawTarget)
	if q == "" {
		return model.Symbol{}, nil, false
	}
	if strings.ContainsAny(q, " \t\n") {
		sym, ok := resolveSingleTargetFast(vc, q)
		return sym, nil, ok
	}
	if sym, ok := vc.byID[q]; ok {
		return sym, nil, true
	}
	cands, _ := lookupSymbolCandidates(vc, q, model.LayerProduction, true)
	if len(cands) == 0 {
		return model.Symbol{}, nil, false
	}
	if len(cands) == 1 {
		return cands[0].sym, nil, true
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		authI, authJ := vc.hitsEffectiveScore(cands[i].sym), vc.hitsEffectiveScore(cands[j].sym)
		if authI != authJ {
			return authI > authJ
		}
		if cands[i].sym.InDegree != cands[j].sym.InDegree {
			return cands[i].sym.InDegree > cands[j].sym.InDegree
		}
		if cands[i].sym.FilePath != cands[j].sym.FilePath {
			return cands[i].sym.FilePath < cands[j].sym.FilePath
		}
		if cands[i].sym.StartLine != cands[j].sym.StartLine {
			return cands[i].sym.StartLine < cands[j].sym.StartLine
		}
		return cands[i].sym.SymPK < cands[j].sym.SymPK
	})

	norm := stripGenericParams(q)
	baseIdent, _, _, hasSite := parseSiteQualifiedIdent(norm)
	if !hasSite {
		baseIdent = norm
	}
	qual, _ := splitQualAndSimple(stripOverloadSuffix(baseIdent))
	if (qual != "" || hasSite) && cands[0].score > cands[1].score+1e-9 {
		return cands[0].sym, nil, true
	}

	candSyms := make([]model.Symbol, len(cands))
	for i, c := range cands {
		candSyms[i] = c.sym
	}
	return model.Symbol{}, candSyms, false
}

func parseSiteQualifiedIdent(norm string) (baseIdent, siteFile string, siteLine int, ok bool) {
	at := strings.LastIndexByte(norm, '@')
	if at <= 0 || at >= len(norm)-1 {
		return "", "", 0, false
	}
	base := strings.TrimSpace(norm[:at])
	site := norm[at+1:]
	colon := strings.LastIndexByte(site, ':')
	if colon <= 0 || colon >= len(site)-1 {
		return "", "", 0, false
	}
	filePart := site[:colon]
	linePart := site[colon+1:]
	if filePart == "" || (!strings.ContainsRune(filePart, '/') && !strings.ContainsRune(filePart, '.')) {
		return "", "", 0, false
	}
	line, err := strconv.Atoi(linePart)
	if err != nil || line <= 0 {
		return "", "", 0, false
	}
	return base, filePart, line, true
}

func filterBySiteLine(syms []model.Symbol, siteLine int) []model.Symbol {
	if len(syms) <= 1 {
		return syms
	}
	var exact []model.Symbol
	bestDist := -1
	for _, s := range syms {
		if s.StartLine == siteLine {
			exact = append(exact, s)
			continue
		}
		d := s.StartLine - siteLine
		if d < 0 {
			d = -d
		}
		if bestDist < 0 || d < bestDist {
			bestDist = d
		}
	}
	if len(exact) > 0 {
		return exact
	}
	var closest []model.Symbol
	for _, s := range syms {
		d := s.StartLine - siteLine
		if d < 0 {
			d = -d
		}
		if d == bestDist {
			closest = append(closest, s)
		}
	}
	return closest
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
		// Multilingual particles / function words that dilute coverage.
		"에서": true, "으로": true, "부터": true, "까지": true, "하는": true,
		"되는": true, "하고": true, "어떻게": true, "무엇": true, "있는": true, "없는": true,
		"です": true, "ます": true, "する": true, "から": true, "まで": true,
		"について": true, "なぜ": true, "どの": true, "どう": true,
		"的": true, "了": true, "是": true, "在": true, "和": true, "有": true,
		"为什么": true, "如何": true, "什么": true, "哪个": true, "哪里": true,
	}
	fields := bm25.Tokenize(q)
	seen := make(map[string]bool, len(fields))
	var out []string
	for _, f := range fields {
		if stop[f] || seen[f] {
			continue
		}
		if isASCIIString(f) && len(f) < 3 {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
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

// --- General Scope, Overload, DI/VTA & Flow Helpers ---

var (
	reSourceFileExt = regexp.MustCompile(`(?i)\b[A-Za-z0-9_.-]+\.(?:go|c|h|cc|cpp|hpp|cxx|hxx|rs|py|ts|tsx|js|jsx|mjs|cjs|java|sol|proto)\b`)
	rePathFragment  = regexp.MustCompile(`[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+`)
)

func applyQueryDisambiguation(vc *viewCache, query string, out *recallBundle) {
	if out == nil || len(out.ranked) == 0 {
		return
	}

	// 1. File / TU qualifier filtering.
	fileQuals := extractFileQualifiers(query)
	if len(fileQuals) > 0 {
		matchedNames := make(map[string]bool)
		matchedPKs := make(map[int64]bool)
		for _, c := range out.ranked {
			sym, ok := vc.byID[c.ID]
			if !ok {
				continue
			}
			if symMatchesFileQualifiers(sym, fileQuals) {
				matchedPKs[sym.SymPK] = true
				if sym.SimpleName != "" {
					matchedNames[strings.ToLower(sym.SimpleName)] = true
				}
			}
		}
		if len(matchedPKs) > 0 {
			connected := make(map[int64]bool)
			for pk := range matchedPKs {
				connected[pk] = true
				for _, e := range vc.edgesBySrc[pk] {
					connected[e.DstPK] = true
				}
				for _, e := range vc.edgesByDst[pk] {
					connected[e.SrcPK] = true
				}
			}
			filtered := out.ranked[:0]
			for _, c := range out.ranked {
				sym, ok := vc.byID[c.ID]
				if !ok {
					continue
				}
				if matchedPKs[sym.SymPK] {
					c.Score += 0.45
					filtered = append(filtered, c)
					continue
				}
				// Suppress conflicting siblings from other files/TUs and foreign C static TU symbols.
				if matchedNames[strings.ToLower(sym.SimpleName)] || strings.Contains(sym.SymbolID, ":tu:") {
					out.suppressedPKs[sym.SymPK] = true
					continue
				}
				if !connected[sym.SymPK] {
					c.Score *= 0.40
				}
				filtered = append(filtered, c)
			}
			out.ranked = filtered
		}
	}

	// 2. Signature / Overload matching.
	paramHints := extractOverloadParamHints(query)
	if len(paramHints) > 0 {
		matchedNames := make(map[string]bool)
		matchedPKs := make(map[int64]bool)
		for _, c := range out.ranked {
			sym, ok := vc.byID[c.ID]
			if !ok {
				continue
			}
			if symMatchesOverloadHints(sym, paramHints) {
				matchedPKs[sym.SymPK] = true
				if sym.SimpleName != "" {
					matchedNames[strings.ToLower(sym.SimpleName)] = true
				}
			}
		}
		if len(matchedPKs) > 0 {
			filtered := out.ranked[:0]
			for _, c := range out.ranked {
				sym, ok := vc.byID[c.ID]
				if !ok {
					continue
				}
				if matchedPKs[sym.SymPK] {
					c.Score += 0.50
					filtered = append(filtered, c)
					continue
				}
				if matchedNames[strings.ToLower(sym.SimpleName)] {
					out.suppressedPKs[sym.SymPK] = true
					continue
				}
				filtered = append(filtered, c)
			}
			out.ranked = filtered
		}
	}

	sort.Slice(out.ranked, func(i, j int) bool {
		if out.ranked[i].Score != out.ranked[j].Score {
			return out.ranked[i].Score > out.ranked[j].Score
		}
		return out.ranked[i].ID < out.ranked[j].ID
	})
}

func extractFileQualifiers(query string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.Trim(strings.TrimSpace(s), `"'(),;`)
		if s == "" || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
			return
		}
		// Strip trailing :line or :sym from path/file.c:func
		if idx := strings.IndexByte(s, ':'); idx > 0 {
			s = s[:idx]
		}
		low := strings.ToLower(s)
		if low == "" || seen[low] {
			return
		}
		seen[low] = true
		out = append(out, s)
	}
	for _, m := range rePathFragment.FindAllString(query, -1) {
		add(m)
	}
	for _, m := range reSourceFileExt.FindAllString(query, -1) {
		add(m)
	}
	return out
}

func symMatchesFileQualifiers(sym model.Symbol, quals []string) bool {
	fp := strings.ToLower(filepath.ToSlash(sym.FilePath))
	id := strings.ToLower(sym.SymbolID)
	base := filepath.Base(fp)
	for _, q := range quals {
		qLow := strings.ToLower(filepath.ToSlash(q))
		if qLow == "" {
			continue
		}
		if strings.Contains(qLow, "/") {
			if strings.Contains(fp, qLow) || strings.Contains(id, qLow) {
				return true
			}
			continue
		}
		if base == qLow || strings.HasSuffix(fp, "/"+qLow) ||
			strings.Contains(id, "tu:"+qLow+":") ||
			strings.Contains(id, "/"+qLow+":") ||
			strings.Contains(id, ":"+qLow+":") {
			return true
		}
	}
	return false
}

func stripOverloadSuffix(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasSuffix(s, ")") {
		return s
	}
	depth := 0
	openIdx := -1
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				openIdx = i
			}
		}
		if openIdx >= 0 {
			break
		}
	}
	if openIdx <= 0 {
		return s
	}
	prefix := strings.TrimSuffix(s[:openIdx], "#")
	if prefix == "" || strings.HasSuffix(prefix, ":") || strings.HasSuffix(prefix, ".") {
		return s
	}
	return prefix
}

func extractOverloadParamHints(query string) [][]string {
	var hints [][]string
	for i := 0; i < len(query); i++ {
		if query[i] != '(' {
			continue
		}
		// Find matching ')'
		depth := 0
		end := -1
		for j := i; j < len(query); j++ {
			if query[j] == '(' {
				depth++
			} else if query[j] == ')' {
				depth--
				if depth == 0 {
					end = j
					break
				}
			}
		}
		if end < 0 {
			continue
		}
		// Skip Go receiver prefixes like "(*TxPool).Method" or "(LiveBFT).VerifyHeader".
		if end+1 < len(query) && query[end+1] == '.' {
			i = end
			continue
		}
		inside := strings.TrimSpace(query[i+1 : end])
		if inside == "" {
			// Treat empty "()" as a 0-arg hint only when attached to an identifier (e.g. "foo()").
			if i > 0 && isIdentChar(query[i-1]) {
				hints = append(hints, []string{})
			}
			i = end
			continue
		}
		// Ignore parenthesized natural-language asides (> 4 params or long prose words without type punctuation/commas).
		params := splitParamsTopLevel(inside)
		if len(params) > 0 && len(params) <= 8 {
			hints = append(hints, params)
		}
		i = end
	}
	return hints
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '>'
}

func splitParamsTopLevel(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" || s == "void" {
		return []string{}
	}
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '<':
			depth++
		case ')', ']', '>':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

func extractCandidateParams(sym model.Symbol) ([]string, bool) {
	if sym.SymbolID != "" {
		if p, err := identity.Parse(sym.SymbolID); err == nil && p.OverloadSig != "" {
			sig := strings.TrimSpace(p.OverloadSig)
			if strings.HasPrefix(sig, "(") && strings.HasSuffix(sig, ")") {
				return splitParamsTopLevel(sig[1 : len(sig)-1]), true
			}
		}
	}
	sig := strings.TrimSpace(sym.Signature)
	if sig == "" {
		return nil, false
	}
	startSearch := 0
	// For Go methods "func (recv) Name(params)", skip receiver "(recv)".
	if strings.HasPrefix(sig, "func (") || strings.HasPrefix(sig, "func(") {
		if firstClose := strings.IndexByte(sig, ')'); firstClose > 0 {
			startSearch = firstClose + 1
		}
	}
	openIdx := strings.IndexByte(sig[startSearch:], '(')
	if openIdx < 0 {
		return nil, false
	}
	openIdx += startSearch
	depth := 0
	closeIdx := -1
	for i := openIdx; i < len(sig); i++ {
		if sig[i] == '(' {
			depth++
		} else if sig[i] == ')' {
			depth--
			if depth == 0 {
				closeIdx = i
				break
			}
		}
	}
	if closeIdx < 0 {
		return nil, false
	}
	return splitParamsTopLevel(sig[openIdx+1 : closeIdx]), true
}

func symMatchesOverloadHints(sym model.Symbol, hints [][]string) bool {
	cParams, ok := extractCandidateParams(sym)
	if !ok {
		return false
	}
	for _, qParams := range hints {
		if overloadParamsMatch(qParams, cParams) {
			return true
		}
	}
	return false
}

func overloadParamsMatch(qParams, cParams []string) bool {
	if len(qParams) != len(cParams) {
		return false
	}
	if len(qParams) == 0 {
		return true
	}
	for i := range qParams {
		qt := tokenizeParamType(qParams[i])
		ct := tokenizeParamType(cParams[i])
		if len(qt) == 0 {
			return false
		}
		cSet := make(map[string]bool, len(ct))
		for _, tok := range ct {
			cSet[tok] = true
		}
		for _, tok := range qt {
			if !cSet[tok] {
				return false
			}
		}
	}
	return true
}

func tokenizeParamType(p string) []string {
	low := strings.ToLower(strings.TrimSpace(p))
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(low); i++ {
		c := low[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			cur.WriteByte(c)
			continue
		}
		flush()
		if c == '&' || c == '*' || c == '[' || c == ']' {
			out = append(out, string(c))
		}
	}
	flush()
	return out
}

func buildExplicitNamePKSet(vc *viewCache, extracted []string) map[int64]bool {
	out := make(map[int64]bool)
	for _, ident := range extracted {
		norm := stripOverloadSuffix(stripGenericParams(strings.TrimSpace(ident)))
		qual, simple := splitQualAndSimple(norm)
		if qual == "" || simple == "" {
			continue
		}
		for _, s := range vc.bySimpleLow[strings.ToLower(simple)] {
			if qualifierMatches(vc, s, qual) {
				out[s.SymPK] = true
			}
		}
	}
	return out
}

func computeVTADIDecoySet(vc *viewCache, pool []model.Symbol, explicitlyNamed map[int64]bool) map[int64]bool {
	decoys := make(map[int64]bool)
	if len(pool) == 0 {
		return decoys
	}

	hubPKs := make(map[int64]bool, len(pool)*2)
	for _, s := range pool {
		hubPKs[s.SymPK] = true
		for _, e := range vc.edgesBySrc[s.SymPK] {
			if e.KindID == model.EdgeCalls || e.KindID == model.EdgeInvokes || e.KindID == model.EdgeDispatchesTo || e.KindID == model.EdgeImplements || e.KindID == model.EdgeOverrides {
				hubPKs[e.DstPK] = true
			}
		}
		for _, e := range vc.edgesByDst[s.SymPK] {
			if e.KindID == model.EdgeCalls || e.KindID == model.EdgeInvokes || e.KindID == model.EdgeDispatchesTo || e.KindID == model.EdgeImplements || e.KindID == model.EdgeOverrides {
				hubPKs[e.SrcPK] = true
			}
		}
	}

	for hubPK := range hubPKs {
		strongTargets := make(map[int64]bool)
		chaTargets := make(map[int64]bool)

		for _, e := range vc.edgesBySrc[hubPK] {
			if e.KindID != model.EdgeDispatchesTo {
				continue
			}
			if isStrongDispatchEdge(e) {
				strongTargets[e.DstPK] = true
			} else if isCHADecoyEdge(e) {
				chaTargets[e.DstPK] = true
			}
		}
		for _, e := range vc.edgesByDst[hubPK] {
			if e.KindID == model.EdgeImplements || e.KindID == model.EdgeOverrides {
				if isDIServiceOrBean(vc, e.SrcPK) {
					strongTargets[e.SrcPK] = true
				} else {
					chaTargets[e.SrcPK] = true
				}
			}
		}
		if len(strongTargets) == 0 || len(chaTargets) == 0 {
			continue
		}
		for candPK := range chaTargets {
			if strongTargets[candPK] || explicitlyNamed[candPK] {
				continue
			}
			if !hasNonDecoyProductionRefs(vc, candPK, hubPK) {
				decoys[candPK] = true
			}
		}
	}
	return decoys
}

func isDIServiceOrBean(vc *viewCache, symPK int64) bool {
	for _, e := range vc.edgesByDst[symPK] {
		if e.KindID == model.EdgeDispatchesTo && isStrongDispatchEdge(e) {
			return true
		}
	}
	for _, e := range vc.edgesBySrc[symPK] {
		if e.KindID == model.EdgeHasDecorator {
			if dst, ok := vc.byPK[e.DstPK]; ok {
				low := strings.ToLower(dst.Name + " " + dst.QualifiedName)
				if strings.Contains(low, "service") || strings.Contains(low, "component") || strings.Contains(low, "repository") {
					return true
				}
			}
		}
	}
	if sym, ok := vc.byPK[symPK]; ok && sym.AttrsJSON != "" {
		low := strings.ToLower(sym.AttrsJSON)
		if strings.Contains(low, "@service") || strings.Contains(low, "@component") || strings.Contains(low, "@repository") {
			return true
		}
	}
	return false
}

func hasNonDecoyProductionRefs(vc *viewCache, candPK, hubPK int64) bool {
	for _, e := range vc.edgesByDst[candPK] {
		if e.SrcPK == hubPK || e.IsCrossLayer || e.KindID == model.EdgeTests {
			continue
		}
		src, ok := vc.byPK[e.SrcPK]
		if !ok || !isProdScope(src.Layer) {
			continue
		}
		switch e.KindID {
		case model.EdgeCalls, model.EdgeInvokes, model.EdgeInstantiates:
			return true
		case model.EdgeDispatchesTo:
			if isStrongDispatchEdge(e) {
				return true
			}
		}
	}
	return false
}

func pickBestFlowEdge(vc *viewCache, srcPK, dstPK int64) (model.Edge, bool) {
	var best model.Edge
	found := false
	hasVTA := vc.hasStrongDispatch(srcPK)
	for _, e := range vc.edgesBySrc[srcPK] {
		if e.DstPK != dstPK || e.IsCrossLayer || e.KindID == model.EdgeTests {
			continue
		}
		if e.KindID == model.EdgeDispatchesTo && hasVTA && isCHADecoyEdge(e) {
			continue
		}
		if !found || flowEdgePriority(e) > flowEdgePriority(best) {
			best = e
			found = true
		}
	}
	return best, found
}

func sortedFlowEdges(edges []model.Edge) []model.Edge {
	if len(edges) <= 1 {
		return edges
	}
	cp := make([]model.Edge, len(edges))
	copy(cp, edges)
	sort.SliceStable(cp, func(i, j int) bool {
		pi := flowEdgePriority(cp[i])
		pj := flowEdgePriority(cp[j])
		if pi != pj {
			return pi > pj
		}
		return cp[i].Line < cp[j].Line
	})
	return cp
}

func flowEdgePriority(e model.Edge) int {
	base := int(e.Provenance) * 10
	if e.KindID == model.EdgeDispatchesTo && isStrongDispatchEdge(e) {
		base += 50
	}
	switch e.KindID {
	case model.EdgeDispatchesTo, model.EdgeCalls, model.EdgeInvokes,
		model.EdgeSendsTo, model.EdgeRecvsFrom, model.EdgeTriggers,
		model.EdgeFlowsTo, model.EdgeRegisters, model.EdgeSpawns,
		model.EdgeAwaits, model.EdgeServes, model.EdgeRequests,
		model.EdgeBindsTo, model.EdgeLinksTo, model.EdgeHandles,
		model.EdgeHandlesMessage, model.EdgeRPCCalls, model.EdgeHTTPCalls,
		model.EdgeGRPCCalls, model.EdgeRunsFunc:
		return base + 40
	case model.EdgeWritesField, model.EdgeReadsField, model.EdgeAcquiresLock,
		model.EdgeReleasesLock, model.EdgePropagatesError, model.EdgeTimeoutPath,
		model.EdgeCancellationPath:
		return base + 20
	default:
		return base
	}
}

func edgeImpactPriority(e model.Edge) float64 {
	w := graph.ProvenanceTierWeight(e.Provenance, e.DispatchKind)
	if isSalientRelationEdge(e.KindID) {
		w += 0.20
	}
	return w
}

func edgeBetterForImpact(a, b model.Edge) bool {
	pa := edgeImpactPriority(a)
	pb := edgeImpactPriority(b)
	if pa != pb {
		return pa > pb
	}
	if (a.Line > 0) != (b.Line > 0) {
		return a.Line > 0
	}
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.KindID < b.KindID
}

func isSafetyConcurrencyEdge(kind model.EdgeKindID) bool {
	switch kind {
	case model.EdgeWritesField, model.EdgeReadsField,
		model.EdgeAcquiresLock, model.EdgeReleasesLock, model.EdgeAccessedUnderLock,
		model.EdgeSendsTo, model.EdgeRecvsFrom, model.EdgeAwaits,
		model.EdgeFlowsTo, model.EdgeTriggers, model.EdgeSpawns,
		model.EdgeCloses, model.EdgePropagatesError, model.EdgeRunsUnderLock:
		return true
	default:
		return false
	}
}

func isSalientRelationEdge(kind model.EdgeKindID) bool {
	switch kind {
	case model.EdgeWritesField, model.EdgeReadsField,
		model.EdgeAcquiresLock, model.EdgeReleasesLock, model.EdgeAccessedUnderLock,
		model.EdgeSendsTo, model.EdgeRecvsFrom, model.EdgeAwaits,
		model.EdgeCalls, model.EdgeInvokes, model.EdgeDispatchesTo,
		model.EdgeFlowsTo, model.EdgeTriggers, model.EdgeSpawns,
		model.EdgeCloses, model.EdgePropagatesError, model.EdgeRunsUnderLock,
		model.EdgeRegisters, model.EdgeServes, model.EdgeRequests,
		model.EdgeBindsTo, model.EdgeLinksTo:
		return true
	default:
		return false
	}
}

func mergeUniqueRelations(primary, secondary []wire.Relation) []wire.Relation {
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]wire.Relation, 0, len(primary)+len(secondary))
	add := func(r wire.Relation) {
		key := fmt.Sprintf("%s|%s|%s|%s|%d", r.Dir, r.Edge, r.SrcQName, r.TargetQName, r.FromLine)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, r)
	}
	for _, r := range primary {
		add(r)
	}
	for _, r := range secondary {
		add(r)
	}
	return out
}

func mergeUniqueEdgeSummaries(primary, secondary []EdgeSummary) []EdgeSummary {
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]EdgeSummary, 0, len(primary)+len(secondary))
	add := func(e EdgeSummary) {
		key := fmt.Sprintf("%s|%s|%s|%d", e.Kind, e.SrcQName, e.DstQName, e.Line)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, e)
	}
	for _, e := range primary {
		add(e)
	}
	for _, e := range secondary {
		add(e)
	}
	return out
}

// --- Standalone Vector-Only (viewGen == 0) Support ---

type standaloneVectorHit struct {
	chunk    model.VectorChunk
	score    float64
	matchSrc string
}

func (e *Engine) searchStandaloneVectorChunks(
	ctx context.Context,
	query, kind, queryKind string,
	limit int,
	asOfUnix int64,
	includeSuperseded bool,
) ([]standaloneVectorHit, error) {
	if e.bridge == nil || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	limit = normalizeLimit(limit, 20)

	kindLow := strings.ToLower(strings.TrimSpace(kind))
	if kindLow == "fts" {
		return e.searchVectorChunksFTSOnly(query, limit, asOfUnix, includeSuperseded)
	}

	var vecFloor float64
	if kindLow == "semantic" {
		vecFloor = 0.15
	} else if emb := e.bridge.Embedder(); emb != nil {
		if _, isHash := emb.(*vector.LocalHashEmbedder); isHash {
			vecFloor = 0.22
		}
	}

	hRes, err := e.bridge.SearchHybrid(ctx, query, vector.HybridSearchOptions{
		TopK:              limit,
		QueryKind:         queryKind,
		AsOfUnix:          asOfUnix,
		IncludeSuperseded: includeSuperseded,
		VecAbstainFloor:   vecFloor,
	})
	if err == nil && !hRes.Abstained && len(hRes.Hits) > 0 {
		src := "hybrid"
		if kindLow == "semantic" {
			src = "semantic"
		}
		out := make([]standaloneVectorHit, 0, len(hRes.Hits))
		for _, hh := range hRes.Hits {
			if hh.Chunk.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || hh.Chunk.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
				continue
			}
			sc := math.Max(hh.Score, hh.VectorNorm)
			if hh.LexicalNorm > 0.5 && sc < 0.25 {
				sc = math.Max(sc, hh.LexicalNorm*0.5)
			}
			out = append(out, standaloneVectorHit{
				chunk:    hh.Chunk,
				score:    sc,
				matchSrc: src,
			})
		}
		if len(out) > 0 {
			return out, nil
		}
	}

	// On small standalone doc corpora, FTS5 IDF may fall below SearchHybrid's
	// default calibrated floor; fall back to direct FTS unless semantic-only was requested.
	if kindLow != "semantic" {
		return e.searchVectorChunksFTSOnly(query, limit, asOfUnix, includeSuperseded)
	}
	return nil, err
}

func (e *Engine) searchVectorChunksFTSOnly(query string, limit int, asOfUnix int64, includeSuperseded bool) ([]standaloneVectorHit, error) {
	if e.store == nil || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	ftsHits, err := e.store.SearchVectorChunksFTS(query, sqlite.VectorChunkSearchFilter{
		AsOfUnix:          asOfUnix,
		IncludeSuperseded: includeSuperseded,
		Limit:             limit,
	})
	if err != nil || len(ftsHits) == 0 {
		return nil, err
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
	if len(ids) == 0 {
		return nil, nil
	}

	chunks, err := e.store.GetVectorChunksByIDs(ids)
	if err != nil {
		return nil, err
	}
	chunkByID := make(map[string]model.VectorChunk, len(chunks))
	for _, ch := range chunks {
		if ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || ch.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
			continue
		}
		if asOfUnix == 0 && !includeSuperseded && (ch.SupersededBy != "" || ch.ValidUntil != nil) {
			continue
		}
		chunkByID[ch.ChunkID] = ch
	}

	out := make([]standaloneVectorHit, 0, len(ids))
	for _, id := range ids {
		ch, ok := chunkByID[id]
		if !ok {
			continue
		}
		sc := scoreByID[id]
		if sc <= 0 {
			sc = 0.5
		}
		out = append(out, standaloneVectorHit{
			chunk:    ch,
			score:    sc,
			matchSrc: "fts",
		})
	}
	return out, nil
}

func vectorChunkToSymbol(ch model.VectorChunk, layer model.Layer) model.Symbol {
	qname := ch.Title
	if qname == "" {
		qname = ch.ChunkID
	}
	prov := model.TierASTStructural
	if ch.Verified {
		prov = model.TierCompilerVerified
	}
	return model.Symbol{
		SymbolID:      ch.ChunkID,
		Kind:          ch.SourceKind,
		Name:          qname,
		SimpleName:    qname,
		QualifiedName: qname,
		FilePath:      ch.SourcePath,
		StartLine:     1,
		EndLine:       1,
		Layer:         layer,
		Provenance:    prov,
		DocSummary:    compactSingleLine(ch.BodyText, 180),
	}
}

func vectorChunkToConstraintItem(ch model.VectorChunk) ConstraintItem {
	ver := "unverified"
	if ch.Verified {
		ver = "verified"
	}
	summary := ch.Title
	if ch.BodyText != "" && !strings.EqualFold(strings.TrimSpace(ch.Title), strings.TrimSpace(ch.BodyText)) {
		if summary != "" {
			summary += ": " + ch.BodyText
		} else {
			summary = ch.BodyText
		}
	}
	role := ch.SourceKind
	if role == "" {
		role = "doc"
	}
	return ConstraintItem{
		SourceID:    ch.ChunkID,
		Role:        role,
		Verified:    ver,
		Summary:     compactSingleLine(summary, 240),
		DriftStatus: ch.DriftStatus,
		AuthorType:  ch.AuthorType,
	}
}

func (e *Engine) locateStandaloneVector(
	ctx context.Context,
	vc *viewCache,
	req LocateRequest,
	cls router.Classification,
	layer model.Layer,
	limit, budget int,
) (*LocateResult, error) {
	compactLocate := !req.IncludeBody
	kindLow := strings.ToLower(strings.TrimSpace(req.Kind))
	if kindLow == "exact" || kindLow == "regex" {
		if kindLow == "regex" {
			pat := cls.RegexPattern
			if pat == "" {
				pat = strings.TrimSpace(req.Query)
			}
			if _, err := regexp.Compile(pat); err != nil {
				return nil, fmt.Errorf("compile regex %q: %w", pat, err)
			}
		}
		reason := "ABSTAINED: exact/regex code search unavailable without active graph view_gen"
		card := wire.Card{
			Header: wire.Header{
				Tool:   "code_locate",
				Mode:   string(cls.Kind),
				Layer:  string(layer),
				Config: vc.configName,
			},
			Unknowns: []string{reason},
			Compact:  compactLocate,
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

	hits, err := e.searchStandaloneVectorChunks(ctx, req.Query, kindLow, string(cls.Kind), limit, 0, false)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		reason := "ABSTAINED: no matching document or chunk in indexed workspace"
		card := wire.Card{
			Header: wire.Header{
				Tool:   "code_locate",
				Mode:   string(cls.Kind),
				Layer:  string(layer),
				Config: vc.configName,
			},
			Unknowns: []string{reason},
			Compact:  compactLocate,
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

	matches := make([]LocateMatch, 0, len(hits))
	cardCore := make([]wire.CoreSymbol, 0, len(hits))
	var bodies []wire.BodyBlock
	for _, h := range hits {
		sym := vectorChunkToSymbol(h.chunk, layer)
		matches = append(matches, LocateMatch{
			Symbol:   sym,
			Score:    h.score,
			MatchSrc: h.matchSrc,
			Line:     1,
			Snippet:  sym.DocSummary,
		})
		cardCore = append(cardCore, wire.CoreSymbol{
			ID:         sym.SymbolID,
			Kind:       sym.Kind,
			QName:      sym.QualifiedName,
			File:       sym.FilePath,
			Span:       "1-1",
			StartLine:  1,
			EndLine:    1,
			Authority:  h.score,
			Provenance: sym.Provenance.String(),
		})
		if req.IncludeBody && len(bodies) < 3 && h.chunk.BodyText != "" {
			bodies = append(bodies, wire.AnchorBody(h.chunk.SourcePath, 1, h.chunk.BodyText))
		}
	}

	modeName := string(cls.Kind)
	if kindLow != "" && kindLow != "auto" {
		modeName = kindLow
	}
	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_locate",
			Mode:   modeName,
			Layer:  string(layer),
			Config: vc.configName,
		},
		Core:    cardCore,
		Bodies:  bodies,
		Compact: compactLocate,
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)
	return &LocateResult{
		CKX1:       ckx1,
		Card:       finalCard,
		Abstained:  false,
		QueryKind:  cls.Kind,
		Matches:    matches,
		UsedTokens: used,
	}, nil
}

func (e *Engine) composeContextStandaloneVector(
	ctx context.Context,
	vc *viewCache,
	req ContextRequest,
	cls router.Classification,
	layer model.Layer,
	maxCore, budget int,
) (*ContextResult, error) {
	if e.bridge == nil {
		return e.buildAbstainedContextResult(vc, cls, budget), nil
	}
	hits, err := e.searchStandaloneVectorChunks(ctx, req.Query, req.Mode, string(cls.Kind), 8, req.BeforeUnix, req.IncludeSuperseded)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return e.buildAbstainedContextResult(vc, cls, budget), nil
	}

	coreLimit := maxCore
	if coreLimit <= 0 || coreLimit > len(hits) {
		coreLimit = len(hits)
		if coreLimit > 3 {
			coreLimit = 3
		}
	}

	coreSyms := make([]model.Symbol, 0, coreLimit)
	cardCore := make([]wire.CoreSymbol, 0, coreLimit)
	bodies := make([]wire.BodyBlock, 0, coreLimit)
	constraints := make([]ConstraintItem, 0, len(hits))

	for i, h := range hits {
		constraints = append(constraints, vectorChunkToConstraintItem(h.chunk))
		if i < coreLimit {
			sym := vectorChunkToSymbol(h.chunk, layer)
			coreSyms = append(coreSyms, sym)
			cardCore = append(cardCore, wire.CoreSymbol{
				ID:         sym.SymbolID,
				Kind:       sym.Kind,
				QName:      sym.QualifiedName,
				File:       sym.FilePath,
				Span:       "1-1",
				StartLine:  1,
				EndLine:    1,
				Authority:  h.score,
				Provenance: sym.Provenance.String(),
			})
			if h.chunk.BodyText != "" {
				bodies = append(bodies, wire.AnchorBody(h.chunk.SourcePath, 1, h.chunk.BodyText))
			}
		}
	}

	wireConstraints := buildWireConstraints(constraints)
	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_context",
			Mode:   string(cls.Kind),
			Layer:  string(layer),
			Config: vc.configName,
		},
		Core:        cardCore,
		Bodies:      bodies,
		Constraints: wireConstraints,
	}
	ckx1, finalCard, used := renderBudgetedCard(card, budget)

	conf := "low"
	if hits[0].score >= 0.70 {
		conf = "high"
	} else if hits[0].score >= 0.35 {
		conf = "medium"
	}

	return &ContextResult{
		CKX1:         ckx1,
		Card:         finalCard,
		Abstained:    false,
		Confidence:   conf,
		QueryKind:    cls.Kind,
		UsedTokens:   used,
		BudgetTokens: budget,
		ViewGen:      0,
		CoreSymbols:  coreSyms,
		Constraints:  constraints,
	}, nil
}

func (e *Engine) getRationaleStandaloneVector(
	ctx context.Context,
	vc *viewCache,
	req RationaleRequest,
	budget int,
) (*RationaleResult, error) {
	if e.bridge == nil {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}
	hits, err := e.searchStandaloneVectorChunks(ctx, req.Target, "", "rationale", 10, req.BeforeUnix, false)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	var coreSyms []model.Symbol
	var cardCore []wire.CoreSymbol
	var allItems, constraints, history []ConstraintItem

	for i, h := range hits {
		isHist := h.chunk.SourceKind == "pr" || h.chunk.SourceKind == "commit"
		if !req.IncludeHistory && isHist {
			continue
		}
		item := vectorChunkToConstraintItem(h.chunk)
		allItems = append(allItems, item)
		if isHist {
			history = append(history, item)
		} else {
			constraints = append(constraints, item)
		}
		if i < 3 {
			sym := vectorChunkToSymbol(h.chunk, model.LayerProduction)
			coreSyms = append(coreSyms, sym)
			cardCore = append(cardCore, wire.CoreSymbol{
				ID:         sym.SymbolID,
				Kind:       sym.Kind,
				QName:      sym.QualifiedName,
				File:       sym.FilePath,
				Span:       "1-1",
				StartLine:  1,
				EndLine:    1,
				Authority:  h.score,
				Provenance: sym.Provenance.String(),
			})
		}
	}

	if len(allItems) == 0 {
		return abstainedRationaleResult(vc, budget, "ABSTAINED: rationale target not found in indexed workspace"), nil
	}

	card := wire.Card{
		Header: wire.Header{
			Tool:   "code_rationale",
			Mode:   "rationale",
			Layer:  string(model.LayerProduction),
			Config: vc.configName,
		},
		Core:        cardCore,
		Constraints: buildWireConstraints(allItems),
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
