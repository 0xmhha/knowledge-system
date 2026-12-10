// Package facade exposes the 7-Tool Compact Read-Only MCP Facade for CKS v2,
// returning single-copy CKX1 TextContent by default (with format="json" opt-in)
// and keeping total tool schema overhead <= 3,500 bytes.
package facade

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/mcpserver"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
)

// Canonical tool names exposed by the 7-tool compact read-only facade.
const (
	ToolLocate      = "code_locate"
	ToolContext     = "code_context"
	ToolFlow        = "code_flow"
	ToolImpact      = "code_impact"
	ToolVerifyLogic = "code_verify_logic"
	ToolRationale   = "code_rationale"
	ToolWorkspace   = "code_workspace"
)

// Options configures the compact read-only MCP Facade.
type Options struct {
	Mode                cks.EngineMode // "cks" (default) | "ckg" | "ckv"
	DefaultFormat       string         // "ckx1" (default) | "json"
	DefaultBudgetTokens int            // default 2800
}

// ToolNames returns the exact 7 read-only tool names registered by Register.
func ToolNames() []string {
	return []string{
		ToolLocate,
		ToolContext,
		ToolFlow,
		ToolImpact,
		ToolVerifyLogic,
		ToolRationale,
		ToolWorkspace,
	}
}

// Register attaches the 7 read-only compact tools to srv backed by engine.
func Register(srv *server.MCPServer, engine *composer.Engine, opts Options) {
	if srv == nil || engine == nil {
		return
	}
	for _, st := range BuildTools(engine, opts) {
		srv.AddTool(st.Tool, st.Handler)
	}
}

// BuildTools constructs the mode-allowed ServerTool definitions and handlers.
func BuildTools(engine *composer.Engine, opts Options) []server.ServerTool {
	mode := opts.Mode.Normalized()
	defFormat := strings.ToLower(strings.TrimSpace(opts.DefaultFormat))
	if defFormat == "" {
		defFormat = "ckx1"
	}
	defBudget := opts.DefaultBudgetTokens
	if defBudget <= 0 {
		defBudget = 2800
	}

	roOpts := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	}

	locateTool := mcp.NewTool(ToolLocate, append([]mcp.ToolOption{
		mcp.WithDescription("Find symbols/code via exact, regex/trigram, FTS5, and vector."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Symbol, regex, or query")),
		mcp.WithString("kind", mcp.Description("auto|exact|regex|fts|semantic")),
		mcp.WithString("layer", mcp.Description("production|test|generated")),
		mcp.WithNumber("limit"),
		mcp.WithBoolean("include_body"),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	contextTool := mcp.NewTool(ToolContext, append([]mcp.ToolOption{
		mcp.WithDescription("Single-turn anchored code, graph, safety alerts, and rationale."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Question or symbol")),
		mcp.WithString("mode", mcp.Description("auto|exact|regex|nl|multi_hop|root_cause|security|rationale")),
		mcp.WithNumber("budget"),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	flowTool := mcp.NewTool(ToolFlow, append([]mcp.ToolOption{
		mcp.WithDescription("Trace execution, dispatch, channel, or ALT shortest path."),
		mcp.WithString("from", mcp.Required(), mcp.Description("Source symbol")),
		mcp.WithString("to", mcp.Description("Optional target symbol")),
		mcp.WithString("direction", mcp.Description("forward|backward|both")),
		mcp.WithNumber("depth"),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	impactTool := mcp.NewTool(ToolImpact, append([]mcp.ToolOption{
		mcp.WithDescription("Sub-ms blast radius (D1/D2/D3) from precomputed reach_index."),
		mcp.WithString("target", mcp.Required(), mcp.Description("Target symbol")),
		mcp.WithNumber("depth"),
		mcp.WithBoolean("include_tests"),
		mcp.WithNumber("offset"),
		mcp.WithNumber("limit"),
		mcp.WithNumber("budget"),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	verifyTool := mcp.NewTool(ToolVerifyLogic, append([]mcp.ToolOption{
		mcp.WithDescription("Check safety, liveness, logic, and security findings."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Symbol or symptom")),
		mcp.WithString("category", mcp.Description("safety|liveness|security|logic|resource")),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	rationaleTool := mcp.NewTool(ToolRationale, append([]mcp.ToolOption{
		mcp.WithDescription("Fetch verified design constraints, policies, and PR history."),
		mcp.WithString("target", mcp.Required(), mcp.Description("Target symbol or topic")),
		mcp.WithNumber("before_unix"),
		mcp.WithBoolean("include_history"),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	workspaceTool := mcp.NewTool(ToolWorkspace, append([]mcp.ToolOption{
		mcp.WithDescription("Report active view_gen, layer counts, and freshness."),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	allTools := []server.ServerTool{
		{
			Tool: locateTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				q := strings.TrimSpace(req.GetString("query", ""))
				if q == "" {
					return mcp.NewToolResultError("code_locate: query is required"), nil
				}
				kind := strings.TrimSpace(req.GetString("kind", ""))
				if mode == cks.ModeGraphOnly && strings.EqualFold(kind, "semantic") {
					return mcp.NewToolResultError("code_locate: semantic search is disabled in ckg (graph-only) mode"), nil
				}
				if mode == cks.ModeVectorOnly && (strings.EqualFold(kind, "exact") || strings.EqualFold(kind, "regex")) {
					return mcp.NewToolResultError("code_locate: exact/regex code search is disabled in ckv (vector-only) mode"), nil
				}
				res, err := engine.Locate(ctx, composer.LocateRequest{
					Query:        q,
					Kind:         kind,
					Layer:        req.GetString("layer", ""),
					Limit:        int(req.GetFloat("limit", 20)),
					IncludeBody:  req.GetBool("include_body", false),
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolLocate, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: contextTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				q := strings.TrimSpace(req.GetString("query", ""))
				if q == "" {
					return mcp.NewToolResultError("code_context: query is required"), nil
				}
				budget := int(req.GetFloat("budget", float64(defBudget)))
				if budget <= 0 {
					budget = defBudget
				}
				modeArg := strings.TrimSpace(req.GetString("mode", "auto"))
				if mode == cks.ModeVectorOnly && (modeArg == "" || strings.EqualFold(modeArg, "auto")) {
					modeArg = "nl"
				}
				res, err := engine.ComposeContext(ctx, composer.ContextRequest{
					Query:        q,
					Mode:         modeArg,
					BudgetTokens: budget,
				})
				if err != nil {
					return toolErrorResult(ToolContext, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: flowTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				from := strings.TrimSpace(req.GetString("from", ""))
				if from == "" {
					return mcp.NewToolResultError("code_flow: from is required"), nil
				}
				res, err := engine.TraceFlow(ctx, composer.FlowRequest{
					From:         from,
					To:           req.GetString("to", ""),
					Direction:    req.GetString("direction", "both"),
					Depth:        int(req.GetFloat("depth", 3)),
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolFlow, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: impactTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				target := strings.TrimSpace(req.GetString("target", ""))
				if target == "" {
					return mcp.NewToolResultError("code_impact: target is required"), nil
				}
				budget := int(req.GetFloat("budget", float64(defBudget)))
				if budget <= 0 {
					budget = defBudget
				}
				res, err := engine.ComputeImpact(ctx, composer.ImpactRequest{
					Target:       target,
					Depth:        int(req.GetFloat("depth", 3)),
					IncludeTests: req.GetBool("include_tests", true),
					Offset:       int(req.GetFloat("offset", 0)),
					Limit:        int(req.GetFloat("limit", 0)),
					BudgetTokens: budget,
				})
				if err != nil {
					return toolErrorResult(ToolImpact, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: verifyTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				q := strings.TrimSpace(req.GetString("query", ""))
				if q == "" {
					return mcp.NewToolResultError("code_verify_logic: query is required"), nil
				}
				res, err := engine.VerifyLogic(ctx, composer.VerifyLogicRequest{
					Query:        q,
					Category:     req.GetString("category", ""),
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolVerifyLogic, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: rationaleTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				target := strings.TrimSpace(req.GetString("target", ""))
				if target == "" {
					return mcp.NewToolResultError("code_rationale: target is required"), nil
				}
				res, err := engine.GetRationale(ctx, composer.RationaleRequest{
					Target:         target,
					BeforeUnix:     int64(req.GetFloat("before_unix", 0)),
					IncludeHistory: req.GetBool("include_history", true),
					BudgetTokens:   defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolRationale, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
		{
			Tool: workspaceTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				res, err := engine.WorkspaceInfo(ctx)
				if err != nil {
					return toolErrorResult(ToolWorkspace, err), nil
				}
				return formatResult(req.GetString("format", defFormat), res.CKX1, res), nil
			},
		},
	}

	filtered := make([]server.ServerTool, 0, len(allTools))
	for _, st := range allTools {
		if mcpserver.IsToolAllowed(mode, st.Tool.Name) {
			filtered = append(filtered, st)
		}
	}
	return filtered
}

func formatResult(format, ckx1 string, payload any) *mcp.CallToolResult {
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		raw, err := json.Marshal(payload)
		if err != nil {
			return toolErrorResult("encode json", err)
		}
		return mcp.NewToolResultText(string(raw))
	}
	return mcp.NewToolResultText(ckx1)
}

func toolErrorResult(toolName string, err error) *mcp.CallToolResult {
	return mcp.NewToolResultError(formatSafeToolError(toolName, err))
}

func formatSafeToolError(toolName string, err error) string {
	if err == nil {
		return redact.RedactText(toolName)
	}
	if isGovernanceError(err) {
		return redact.RedactText(fmt.Sprintf("%s: %v", toolName, err))
	}
	if isUnexpectedInternalOrIOError(err) {
		return redact.SanitizeError(toolName, err).Error()
	}
	return redact.RedactText(fmt.Sprintf("%s: %v", toolName, err))
}

func isGovernanceError(err error) bool {
	return errors.Is(err, knowledge.ErrInvalidSymbolAnchor) ||
		errors.Is(err, knowledge.ErrPoisoningDetected) ||
		errors.Is(err, knowledge.ErrDuplicateDecision) ||
		errors.Is(err, knowledge.ErrRateLimitExceeded) ||
		errors.Is(err, knowledge.ErrDecisionNotFound) ||
		errors.Is(err, knowledge.ErrInvalidTransition) ||
		errors.Is(err, knowledge.ErrSoakTimeNotMet) ||
		errors.Is(err, knowledge.ErrInvalidInput)
}

func isUnexpectedInternalOrIOError(err error) bool {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, os.ErrInvalid) ||
		errors.Is(err, sql.ErrNoRows) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) {
		return true
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"sql: database is closed",
		"database disk image",
		"unable to open database",
		"database is locked",
		"readonly database",
		"file is not a database",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
