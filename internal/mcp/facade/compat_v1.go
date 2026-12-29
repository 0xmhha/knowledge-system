package facade

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// Compatibility tool names mirroring the core legacy cks.context.* entrypoints
// backed directly by the CKS v2 composer.Engine over graph_v2.db.
const (
	CompatToolGetForTaskV2   = "cks.context.get_for_task_v2"
	CompatToolSemanticSearch = "cks.context.semantic_search"
	CompatToolChangeHistory  = "cks.context.change_history"

	// CompatSchemaVersion identifies the JSON payload schema emitted by the
	// v1 compatibility shims.
	CompatSchemaVersion = "2.0"
)

// CompatV1ToolNames returns the 3 legacy compatibility tool names registered by
// RegisterCompatV1Tools.
func CompatV1ToolNames() []string {
	return []string{
		CompatToolGetForTaskV2,
		CompatToolSemanticSearch,
		CompatToolChangeHistory,
	}
}

// RegisterCompatV1Tools attaches thin read-only compatibility adapters for the 3
// core legacy cks.context.* entrypoints backed directly by the v2 composer.Engine.
func RegisterCompatV1Tools(srv *server.MCPServer, engine *composer.Engine, opts Options) {
	if srv == nil || engine == nil {
		return
	}
	for _, st := range BuildCompatV1Tools(engine, opts) {
		srv.AddTool(st.Tool, st.Handler)
	}
}

type compatGetForTaskResponse struct {
	SchemaVersion string                    `json:"schema_version"`
	Engine        string                    `json:"engine"`
	CKX1          string                    `json:"ckx1"`
	Abstained     bool                      `json:"abstained"`
	AbstainReason string                    `json:"abstain_reason,omitempty"`
	QueryKind     string                    `json:"query_kind"`
	CoreSymbols   []model.Symbol            `json:"core_symbols"`
	Edges         []composer.EdgeSummary    `json:"edges"`
	Alerts        []composer.AlertItem      `json:"alerts"`
	Constraints   []composer.ConstraintItem `json:"constraints"`
	UsedTokens    int                       `json:"used_tokens"`
}

type compatSemanticHit struct {
	ChunkID         string   `json:"chunk_id"`
	SourceKind      string   `json:"source_kind"`
	Title           string   `json:"title"`
	SourcePath      string   `json:"source_path"`
	Score           float64  `json:"score"`
	LinkedSymbolIDs []string `json:"linked_symbol_ids"`
	DriftStatus     string   `json:"drift_status"`
}

type compatSemanticSearchResponse struct {
	SchemaVersion string              `json:"schema_version"`
	Engine        string              `json:"engine"`
	Query         string              `json:"query"`
	Hits          []compatSemanticHit `json:"hits"`
	Abstained     bool                `json:"abstained"`
	AbstainReason string              `json:"abstain_reason,omitempty"`
	Confidence    string              `json:"confidence"`
}

type compatChangeHistoryResponse struct {
	SchemaVersion string                    `json:"schema_version"`
	Engine        string                    `json:"engine"`
	Target        string                    `json:"target"`
	CKX1          string                    `json:"ckx1"`
	Abstained     bool                      `json:"abstained"`
	CoreSymbols   []model.Symbol            `json:"core_symbols"`
	Constraints   []composer.ConstraintItem `json:"constraints"`
	History       []composer.ConstraintItem `json:"history"`
	UsedTokens    int                       `json:"used_tokens"`
}

// BuildCompatV1Tools constructs the 3 ServerTool definitions and handlers for
// legacy cks.context.* compatibility over the v2 composer.Engine.
func BuildCompatV1Tools(engine *composer.Engine, opts Options) []server.ServerTool {
	defBudget := opts.DefaultBudgetTokens
	if defBudget <= 0 {
		defBudget = 2800
	}
	if defBudget > maxBudgetTokens {
		defBudget = maxBudgetTokens
	}

	roOpts := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	}

	getForTaskTool := mcp.NewTool(CompatToolGetForTaskV2, append([]mcp.ToolOption{
		mcp.WithDescription("Compatibility adapter: compose v2 grounded context (CKX1 + structured symbols/edges/alerts/constraints) for a task."),
		mcp.WithString("task", mcp.Description("Task description or query (alias: prompt, query)")),
		mcp.WithString("prompt", mcp.Description("Alias for task")),
		mcp.WithString("query", mcp.Description("Alias for task")),
		mcp.WithNumber("max_tokens", mcp.Description("Token budget (alias: budget)")),
		mcp.WithNumber("budget", mcp.Description("Alias for max_tokens")),
		mcp.WithNumber("before_unix", mcp.Description("Optional Unix timestamp upper bound for bi-temporal anti-leakage")),
	}, roOpts...)...)

	semanticSearchTool := mcp.NewTool(CompatToolSemanticSearch, append([]mcp.ToolOption{
		mcp.WithDescription("Compatibility adapter: hybrid semantic + FTS5 search over v2 vector chunks."),
		mcp.WithString("intent", mcp.Description("Natural-language intent or query (alias: query)")),
		mcp.WithString("query", mcp.Description("Alias for intent")),
		mcp.WithNumber("k", mcp.Description("Maximum hits to return (alias: limit)")),
		mcp.WithNumber("limit", mcp.Description("Alias for k")),
		mcp.WithNumber("before_unix", mcp.Description("Optional Unix timestamp upper bound for bi-temporal anti-leakage")),
	}, roOpts...)...)

	changeHistoryTool := mcp.NewTool(CompatToolChangeHistory, append([]mcp.ToolOption{
		mcp.WithDescription("Compatibility adapter: retrieve verified constraints and change history for a symbol or topic."),
		mcp.WithString("target", mcp.Description("Target symbol or topic (alias: symbol, query)")),
		mcp.WithString("symbol", mcp.Description("Alias for target")),
		mcp.WithString("query", mcp.Description("Alias for target")),
		mcp.WithNumber("before_unix", mcp.Description("Optional Unix timestamp upper bound for bi-temporal anti-leakage")),
	}, roOpts...)...)

	return []server.ServerTool{
		{
			Tool: getForTaskTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(CompatToolGetForTaskV2, err), nil
				}
				q, errRes := validateFirstNonEmptyTextArg(
					CompatToolGetForTaskV2,
					CompatToolGetForTaskV2+": task (or prompt/query) is required",
					maxQueryBytes,
					namedTextArg{"task", req.GetString("task", "")},
					namedTextArg{"prompt", req.GetString("prompt", "")},
					namedTextArg{"query", req.GetString("query", "")},
				)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(CompatToolGetForTaskV2, q, ""); errRes != nil {
					return errRes, nil
				}
				budget := defBudget
				if raw := req.GetFloat("max_tokens", 0); !math.IsNaN(raw) && !math.IsInf(raw, 0) && raw > 0 {
					budget = clampBudgetArg(raw, defBudget)
				} else if raw := req.GetFloat("budget", 0); !math.IsNaN(raw) && !math.IsInf(raw, 0) && raw > 0 {
					budget = clampBudgetArg(raw, defBudget)
				}
				beforeUnix := clampNonNegInt64Arg(req.GetFloat("before_unix", 0))

				res, err := engine.ComposeContext(ctx, composer.ContextRequest{
					Query:        q,
					BudgetTokens: budget,
					BeforeUnix:   beforeUnix,
				})
				if err != nil {
					return toolErrorResult(CompatToolGetForTaskV2, err), nil
				}

				ckx1 := res.CKX1
				constraints := res.Constraints
				if beforeUnix > 0 && !res.Abstained {
					var changed bool
					constraints, _, changed = reconcileItemsBeforeUnix(engine, res.CoreSymbols, constraints, nil, beforeUnix, true)
					if changed {
						card := res.Card
						card.Constraints = toWireConstraints(constraints)
						ckx1 = wire.FormatCard(card)
					}
				}

				payload := compatGetForTaskResponse{
					SchemaVersion: CompatSchemaVersion,
					Engine:        "v2",
					CKX1:          ckx1,
					Abstained:     res.Abstained,
					AbstainReason: res.AbstainReason,
					QueryKind:     string(res.QueryKind),
					CoreSymbols:   nonNilSymbols(res.CoreSymbols),
					Edges:         nonNilEdges(res.Edges),
					Alerts:        nonNilAlerts(res.Alerts),
					Constraints:   nonNilConstraints(constraints),
					UsedTokens:    res.UsedTokens,
				}
				return marshalJSONResult(payload)
			},
		},
		{
			Tool: semanticSearchTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(CompatToolSemanticSearch, err), nil
				}
				intent, errRes := validateFirstNonEmptyTextArg(
					CompatToolSemanticSearch,
					CompatToolSemanticSearch+": intent (or query) is required",
					maxQueryBytes,
					namedTextArg{"intent", req.GetString("intent", "")},
					namedTextArg{"query", req.GetString("query", "")},
				)
				if errRes != nil {
					return errRes, nil
				}
				k := 10
				if raw := req.GetFloat("k", 0); !math.IsNaN(raw) && !math.IsInf(raw, 0) && raw > 0 {
					k = clampPositiveLimitArg(raw, 10, maxResultLimit)
				} else if raw := req.GetFloat("limit", 0); !math.IsNaN(raw) && !math.IsInf(raw, 0) && raw > 0 {
					k = clampPositiveLimitArg(raw, 10, maxResultLimit)
				}
				beforeUnix := clampNonNegInt64Arg(req.GetFloat("before_unix", 0))

				br := engine.Bridge()
				if br == nil {
					return mcp.NewToolResultError(CompatToolSemanticSearch + ": vector bridge is not initialized"), nil
				}
				res, err := br.SearchHybrid(ctx, intent, vector.HybridSearchOptions{
					TopK:     k,
					AsOfUnix: beforeUnix,
				})
				if err != nil {
					return toolErrorResult(CompatToolSemanticSearch, err), nil
				}

				hits := make([]compatSemanticHit, 0, len(res.Hits))
				for _, h := range res.Hits {
					hits = append(hits, compatSemanticHit{
						ChunkID:         h.Chunk.ChunkID,
						SourceKind:      h.Chunk.SourceKind,
						Title:           h.Chunk.Title,
						SourcePath:      h.Chunk.SourcePath,
						Score:           h.Score,
						LinkedSymbolIDs: nonNilStrings(h.LinkedSymbolIDs),
						DriftStatus:     h.Chunk.DriftStatus,
					})
				}

				payload := compatSemanticSearchResponse{
					SchemaVersion: CompatSchemaVersion,
					Engine:        "v2",
					Query:         intent,
					Hits:          hits,
					Abstained:     res.Abstained,
					AbstainReason: res.AbstainReason,
					Confidence:    res.Confidence,
				}
				return marshalJSONResult(payload)
			},
		},
		{
			Tool: changeHistoryTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(CompatToolChangeHistory, err), nil
				}
				target, errRes := validateFirstNonEmptyTextArg(
					CompatToolChangeHistory,
					CompatToolChangeHistory+": target (or symbol/query) is required",
					maxQueryBytes,
					namedTextArg{"target", req.GetString("target", "")},
					namedTextArg{"symbol", req.GetString("symbol", "")},
					namedTextArg{"query", req.GetString("query", "")},
					namedTextArg{"intent", req.GetString("intent", "")},
				)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(CompatToolChangeHistory, target, ""); errRes != nil {
					return errRes, nil
				}
				beforeUnix := clampNonNegInt64Arg(req.GetFloat("before_unix", 0))

				res, err := engine.GetRationale(ctx, composer.RationaleRequest{
					Target:         target,
					BeforeUnix:     beforeUnix,
					IncludeHistory: true,
					BudgetTokens:   defBudget,
				})
				if err != nil {
					return toolErrorResult(CompatToolChangeHistory, err), nil
				}

				ckx1 := res.CKX1
				constraints := res.Constraints
				history := res.History
				if beforeUnix > 0 && !res.Abstained {
					var changed bool
					constraints, history, changed = reconcileItemsBeforeUnix(engine, res.CoreSymbols, constraints, history, beforeUnix, false)
					if changed {
						card := res.Card
						combined := make([]composer.ConstraintItem, 0, len(constraints)+len(history))
						combined = append(combined, constraints...)
						combined = append(combined, history...)
						card.Constraints = toWireConstraints(combined)
						ckx1 = wire.FormatCard(card)
					}
				}

				payload := compatChangeHistoryResponse{
					SchemaVersion: CompatSchemaVersion,
					Engine:        "v2",
					Target:        target,
					CKX1:          ckx1,
					Abstained:     res.Abstained,
					CoreSymbols:   nonNilSymbols(res.CoreSymbols),
					Constraints:   nonNilConstraints(constraints),
					History:       nonNilConstraints(history),
					UsedTokens:    res.UsedTokens,
				}
				return marshalJSONResult(payload)
			},
		},
	}
}

type namedTextArg struct {
	name string
	val  string
}

func validateFirstNonEmptyTextArg(toolName, missingErr string, maxBytes int, fields ...namedTextArg) (string, *mcp.CallToolResult) {
	chosen := ""
	for _, f := range fields {
		trimmed, errRes := validateTextArg(toolName, f.name, f.val, false, maxBytes)
		if errRes != nil {
			return "", errRes
		}
		if chosen == "" && trimmed != "" {
			chosen = trimmed
		}
	}
	if chosen == "" {
		return "", mcp.NewToolResultError(missingErr)
	}
	return chosen, nil
}

func marshalJSONResult(payload any) (*mcp.CallToolResult, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode json: %v", err)), nil
	}
	return mcp.NewToolResultText(string(raw)), nil
}

// reconcileItemsBeforeUnix enforces bi-temporal anti-leakage for vector_chunks
// and (optionally) 3NF change_requests when beforeUnix > 0.
func reconcileItemsBeforeUnix(
	engine *composer.Engine,
	coreSyms []model.Symbol,
	constraints []composer.ConstraintItem,
	history []composer.ConstraintItem,
	beforeUnix int64,
	filterCRs bool,
) ([]composer.ConstraintItem, []composer.ConstraintItem, bool) {
	if beforeUnix <= 0 || engine == nil {
		return constraints, history, false
	}

	graphStore := engine.GraphStore()
	vecStore := engine.VectorStore()
	bridge := engine.Bridge()

	// Collect IDs from existing items to check vector_chunks bi-temporal bounds.
	var chunkIDs []string
	seenID := make(map[string]struct{}, len(constraints)+len(history))
	for _, it := range constraints {
		if _, ok := seenID[it.SourceID]; !ok {
			seenID[it.SourceID] = struct{}{}
			chunkIDs = append(chunkIDs, it.SourceID)
		}
	}
	for _, it := range history {
		if _, ok := seenID[it.SourceID]; !ok {
			seenID[it.SourceID] = struct{}{}
			chunkIDs = append(chunkIDs, it.SourceID)
		}
	}

	chunkValidAt := make(map[string]bool)
	isChunk := make(map[string]bool)
	if vecStore != nil && len(chunkIDs) > 0 {
		if chunks, err := vecStore.GetVectorChunksByIDs(chunkIDs); err == nil {
			for _, ch := range chunks {
				isChunk[ch.ChunkID] = true
				valid := ch.ValidFrom <= beforeUnix && (ch.ValidUntil == nil || *ch.ValidUntil > beforeUnix)
				chunkValidAt[ch.ChunkID] = valid
			}
		}
	}

	allowedCR := make(map[string]bool)
	if filterCRs && graphStore != nil {
		for _, sym := range coreSyms {
			if changes, err := graphStore.GetSymbolChanges(sym.SymbolID, beforeUnix, 5); err == nil {
				for _, ch := range changes {
					allowedCR[ch.Request.CRID] = true
				}
			}
		}
	}

	changed := false
	filterList := func(in []composer.ConstraintItem) []composer.ConstraintItem {
		out := make([]composer.ConstraintItem, 0, len(in))
		for _, it := range in {
			if isChunk[it.SourceID] {
				if !chunkValidAt[it.SourceID] {
					changed = true
					continue
				}
				out = append(out, it)
				continue
			}
			if filterCRs && strings.HasPrefix(it.Verified, "history:") {
				if !allowedCR[it.SourceID] {
					changed = true
					continue
				}
			}
			out = append(out, it)
		}
		return out
	}

	filteredConstraints := filterList(constraints)
	filteredHistory := filterList(history)

	// Re-hydrate any bi-temporally valid linked chunks at beforeUnix (including
	// historical versions superseded at a later timestamp).
	if bridge != nil && len(coreSyms) > 0 {
		symIDs := make([]string, 0, len(coreSyms))
		for _, sym := range coreSyms {
			if sym.SymbolID != "" {
				symIDs = append(symIDs, sym.SymbolID)
			}
		}
		if rationales, err := bridge.GetConstraintsForSymbolsAt(symIDs, beforeUnix, false); err == nil {
			seenPair := make(map[string]bool, len(filteredConstraints)+len(filteredHistory))
			for _, it := range filteredConstraints {
				seenPair[it.SourceID+"|"+it.Role] = true
			}
			for _, it := range filteredHistory {
				seenPair[it.SourceID+"|"+it.Role] = true
			}
			for _, r := range rationales {
				key := r.Chunk.ChunkID + "|" + r.Link.Role
				if seenPair[key] {
					continue
				}
				seenPair[key] = true
				ver := "unverified"
				if r.Chunk.Verified {
					ver = "verified"
				}
				summary := r.Chunk.Title
				if r.Chunk.BodyText != "" && !strings.EqualFold(strings.TrimSpace(r.Chunk.Title), strings.TrimSpace(r.Chunk.BodyText)) {
					summary = r.Chunk.Title + ": " + r.Chunk.BodyText
				}
				item := composer.ConstraintItem{
					SourceID:    r.Chunk.ChunkID,
					Role:        r.Link.Role,
					Verified:    ver,
					Summary:     compactSummary(summary, 240),
					DriftStatus: r.Chunk.DriftStatus,
					AuthorType:  r.Chunk.AuthorType,
				}
				if !filterCRs && (item.Role == "changes" || strings.HasPrefix(item.SourceID, "pr:") || strings.HasPrefix(item.SourceID, "commit:")) {
					filteredHistory = append(filteredHistory, item)
				} else {
					filteredConstraints = append(filteredConstraints, item)
				}
				changed = true
			}
		}
	}

	return filteredConstraints, filteredHistory, changed
}

func compactSummary(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(s) > maxLen {
		return strings.TrimSpace(s[:maxLen-3]) + "..."
	}
	return s
}

func toWireConstraints(items []composer.ConstraintItem) []wire.Constraint {
	out := make([]wire.Constraint, len(items))
	for i, it := range items {
		summary := it.Summary
		if it.DriftStatus == "suspect_drift" && !strings.HasPrefix(summary, "[drift:suspect_drift]") {
			summary = "[drift:suspect_drift] " + summary
		}
		out[i] = wire.Constraint{
			SourceID: it.SourceID,
			Role:     it.Role,
			Verified: it.Verified,
			Summary:  summary,
		}
	}
	return out
}

func nonNilSymbols(in []model.Symbol) []model.Symbol {
	if in == nil {
		return []model.Symbol{}
	}
	return in
}

func nonNilEdges(in []composer.EdgeSummary) []composer.EdgeSummary {
	if in == nil {
		return []composer.EdgeSummary{}
	}
	return in
}

func nonNilAlerts(in []composer.AlertItem) []composer.AlertItem {
	if in == nil {
		return []composer.AlertItem{}
	}
	return in
}

func nonNilConstraints(in []composer.ConstraintItem) []composer.ConstraintItem {
	if in == nil {
		return []composer.ConstraintItem{}
	}
	return in
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
