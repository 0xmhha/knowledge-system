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
	"log/slog"
	"math"
	"os"
	"regexp"
	"regexp/syntax"
	"strings"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/mcpserver"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	maxTraversalDepth      = 8
	maxBudgetTokens        = 64000
	maxResultLimit         = 500
	maxPaginationOffset    = 100000
	maxQueryBytes          = 8192
	maxRegexPatternBytes   = 1024
	maxShortArgBytes       = 256
	maxGovernanceBodyBytes = 65536
	maxSliceArgItems       = 500
	defaultToolTimeout     = 30 * time.Second
)

// clampIntArg safely bounds a float64 numeric MCP argument to [minVal, maxVal]
// before converting to int, falling back to defVal on NaN or +/-Inf.
func clampIntArg(val float64, defVal, minVal, maxVal int) int {
	if minVal > maxVal {
		return defVal
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		if defVal < minVal {
			return minVal
		}
		if defVal > maxVal {
			return maxVal
		}
		return defVal
	}
	if val <= float64(minVal) {
		return minVal
	}
	if val >= float64(maxVal) {
		return maxVal
	}
	n := int(val)
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func clampNonNegInt64Arg(val float64) int64 {
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0
	}
	if val >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	n := int64(val)
	if n < 0 {
		return math.MaxInt64
	}
	return n
}

func clampBudgetArg(val float64, defBudget int) int {
	if defBudget <= 0 {
		defBudget = 2800
	}
	if defBudget > maxBudgetTokens {
		defBudget = maxBudgetTokens
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return defBudget
	}
	return clampIntArg(val, defBudget, 1, maxBudgetTokens)
}

func clampPositiveLimitArg(val float64, defLimit, maxLimit int) int {
	if defLimit <= 0 {
		defLimit = 20
	}
	if defLimit > maxLimit {
		defLimit = maxLimit
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return defLimit
	}
	return clampIntArg(val, defLimit, 1, maxLimit)
}

func withToolContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultToolTimeout)
}

func validateTextArg(toolName, field, raw string, required bool, maxBytes int) (string, *mcp.CallToolResult) {
	if len(raw) > maxBytes*2 {
		return "", mcp.NewToolResultError(fmt.Sprintf("%s: %s exceeds maximum length (%d bytes)", toolName, field, maxBytes))
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxBytes {
		return "", mcp.NewToolResultError(fmt.Sprintf("%s: %s exceeds maximum length (%d > %d bytes)", toolName, field, len(trimmed), maxBytes))
	}
	if required && trimmed == "" {
		return "", mcp.NewToolResultError(fmt.Sprintf("%s: %s is required", toolName, field))
	}
	return trimmed, nil
}

func validateRegexArg(toolName, query, modeOrKind string) *mcp.CallToolResult {
	modeLow := strings.ToLower(strings.TrimSpace(modeOrKind))
	if modeLow == "regex" {
		pat := query
		if strings.HasPrefix(pat, "regex:") {
			pat = strings.TrimSpace(strings.TrimPrefix(pat, "regex:"))
		}
		if len(pat) > maxRegexPatternBytes {
			return mcp.NewToolResultError(fmt.Sprintf("%s: regex pattern exceeds maximum length (%d > %d bytes)", toolName, len(pat), maxRegexPatternBytes))
		}
		return nil
	}
	if (modeLow == "" || modeLow == "auto") && strings.HasPrefix(query, "regex:") {
		pat := strings.TrimSpace(strings.TrimPrefix(query, "regex:"))
		if len(pat) > maxRegexPatternBytes {
			return mcp.NewToolResultError(fmt.Sprintf("%s: regex pattern exceeds maximum length (%d > %d bytes)", toolName, len(pat), maxRegexPatternBytes))
		}
	}
	return nil
}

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
	if defBudget > maxBudgetTokens {
		defBudget = maxBudgetTokens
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
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolLocate, err), nil
				}
				q, errRes := validateTextArg(ToolLocate, "query", req.GetString("query", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				kind, errRes := validateTextArg(ToolLocate, "kind", req.GetString("kind", ""), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				layer, errRes := validateTextArg(ToolLocate, "layer", req.GetString("layer", ""), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolLocate, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolLocate, q, kind); errRes != nil {
					return errRes, nil
				}
				if mode == cks.ModeGraphOnly && strings.EqualFold(kind, "semantic") {
					return mcp.NewToolResultError("code_locate: semantic search is disabled in ckg (graph-only) mode"), nil
				}
				if mode == cks.ModeVectorOnly && (strings.EqualFold(kind, "exact") || strings.EqualFold(kind, "regex")) {
					return mcp.NewToolResultError("code_locate: exact/regex code search is disabled in ckv (vector-only) mode"), nil
				}
				res, err := engine.Locate(ctx, composer.LocateRequest{
					Query:        q,
					Kind:         kind,
					Layer:        layer,
					Limit:        clampPositiveLimitArg(req.GetFloat("limit", 20), 20, maxResultLimit),
					IncludeBody:  req.GetBool("include_body", false),
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolLocate, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: contextTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolContext, err), nil
				}
				q, errRes := validateTextArg(ToolContext, "query", req.GetString("query", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				modeArg, errRes := validateTextArg(ToolContext, "mode", req.GetString("mode", "auto"), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolContext, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolContext, q, modeArg); errRes != nil {
					return errRes, nil
				}
				budget := clampBudgetArg(req.GetFloat("budget", float64(defBudget)), defBudget)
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
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: flowTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolFlow, err), nil
				}
				from, errRes := validateTextArg(ToolFlow, "from", req.GetString("from", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				to, errRes := validateTextArg(ToolFlow, "to", req.GetString("to", ""), false, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				dir, errRes := validateTextArg(ToolFlow, "direction", req.GetString("direction", "both"), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolFlow, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolFlow, from, ""); errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolFlow, to, ""); errRes != nil {
					return errRes, nil
				}
				res, err := engine.TraceFlow(ctx, composer.FlowRequest{
					From:         from,
					To:           to,
					Direction:    dir,
					Depth:        clampIntArg(req.GetFloat("depth", 3), 3, 1, maxTraversalDepth),
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolFlow, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: impactTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolImpact, err), nil
				}
				target, errRes := validateTextArg(ToolImpact, "target", req.GetString("target", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolImpact, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				budget := clampBudgetArg(req.GetFloat("budget", float64(defBudget)), defBudget)
				res, err := engine.ComputeImpact(ctx, composer.ImpactRequest{
					Target:       target,
					Depth:        clampIntArg(req.GetFloat("depth", 3), 3, 1, maxTraversalDepth),
					IncludeTests: req.GetBool("include_tests", true),
					Offset:       clampIntArg(req.GetFloat("offset", 0), 0, 0, maxPaginationOffset),
					Limit:        clampIntArg(req.GetFloat("limit", 0), 0, 0, maxResultLimit),
					BudgetTokens: budget,
				})
				if err != nil {
					return toolErrorResult(ToolImpact, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: verifyTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolVerifyLogic, err), nil
				}
				q, errRes := validateTextArg(ToolVerifyLogic, "query", req.GetString("query", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				cat, errRes := validateTextArg(ToolVerifyLogic, "category", req.GetString("category", ""), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolVerifyLogic, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolVerifyLogic, q, ""); errRes != nil {
					return errRes, nil
				}
				res, err := engine.VerifyLogic(ctx, composer.VerifyLogicRequest{
					Query:        q,
					Category:     cat,
					BudgetTokens: defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolVerifyLogic, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: rationaleTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolRationale, err), nil
				}
				target, errRes := validateTextArg(ToolRationale, "target", req.GetString("target", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolRationale, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if errRes := validateRegexArg(ToolRationale, target, ""); errRes != nil {
					return errRes, nil
				}
				res, err := engine.GetRationale(ctx, composer.RationaleRequest{
					Target:         target,
					BeforeUnix:     clampNonNegInt64Arg(req.GetFloat("before_unix", 0)),
					IncludeHistory: req.GetBool("include_history", true),
					BudgetTokens:   defBudget,
				})
				if err != nil {
					return toolErrorResult(ToolRationale, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
			},
		},
		{
			Tool: workspaceTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolWorkspace, err), nil
				}
				format, errRes := validateTextArg(ToolWorkspace, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				res, err := engine.WorkspaceInfo(ctx)
				if err != nil {
					return toolErrorResult(ToolWorkspace, err), nil
				}
				return formatResult(format, res.CKX1, res), nil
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
	safeTool := strings.TrimSpace(redact.RedactText(toolName))
	if err == nil {
		return safeTool
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return redact.SanitizeError(safeTool, err).Error()
	}
	if !hasWrappedOSOrSQLError(err) && isAllowlistedUserError(err) {
		msg := redact.RedactText(err.Error())
		if safeTool == "" {
			return msg
		}
		return safeTool + ": " + msg
	}
	slog.Error("mcp tool internal error",
		"tool", safeTool,
		"err", redact.RedactText(err.Error()),
	)
	if safeTool == "" {
		return "internal error"
	}
	return safeTool + ": internal error"
}

func hasWrappedOSOrSQLError(err error) bool {
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, os.ErrInvalid) ||
		errors.Is(err, sql.ErrNoRows) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) {
		return true
	}
	var pathErr *os.PathError
	return errors.As(err, &pathErr)
}

func isAllowlistedUserError(err error) bool {
	if errors.Is(err, governance.ErrInvalidInput) ||
		errors.Is(err, governance.ErrInvalidSupersedesTarget) ||
		errors.Is(err, governance.ErrInvalidSymbolAnchor) ||
		errors.Is(err, governance.ErrPoisoningDetected) ||
		errors.Is(err, governance.ErrDuplicateDecision) ||
		errors.Is(err, governance.ErrRateLimitExceeded) ||
		errors.Is(err, governance.ErrSoakTimeNotMet) ||
		errors.Is(err, spi.ErrDecisionNotFound) ||
		errors.Is(err, spi.ErrInvalidTransition) ||
		errors.Is(err, ext.ErrProposalRejected) ||
		errors.Is(err, ext.ErrVerifiedOntologyProtected) ||
		errors.Is(err, ext.ErrProposalQuarantined) ||
		errors.Is(err, ontology.ErrPackValidation) ||
		errors.Is(err, ontology.ErrPackPoisoned) ||
		errors.Is(err, ontology.ErrCoreRedefinition) {
		return true
	}
	var pub interface{ PublicCode() string }
	if errors.As(err, &pub) && strings.TrimSpace(pub.PublicCode()) != "" {
		return true
	}
	var synErr *syntax.Error
	if errors.As(err, &synErr) {
		return true
	}
	msg := err.Error()
	if msg == "governance: session pending decision rate limit exceeded" {
		return true
	}
	return composerValidationErrRe.MatchString(msg)
}

var composerValidationErrRe = regexp.MustCompile(`^(?:regex pattern|query|from|to|target) exceeds maximum length \(\d+(?: > \d+)? bytes\)$`)
