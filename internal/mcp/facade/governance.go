package facade

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
)

const defaultMaxSessionPending = 20

// Opt-in governance and rationale capture MCP tool names.
// These tools are registered ONLY when RegisterGovernanceTools is explicitly
// invoked (never included in the 7-tool compact read-only facade BuildTools).
const (
	GovToolRecordDecision         = "code_record_decision"
	GovToolCheckIntentConflict    = "code_check_intent_conflict"
	GovToolPrepareCommitRationale = "code_prepare_commit_rationale"
)

// GovernanceToolNames returns the 3 opt-in governance tool names registered by
// RegisterGovernanceTools.
func GovernanceToolNames() []string {
	return []string{
		GovToolRecordDecision,
		GovToolCheckIntentConflict,
		GovToolPrepareCommitRationale,
	}
}

// RegisterGovernanceTools attaches the 3 opt-in governance & capture tools to
// srv backed by gov. It does not alter the 7-tool read-only facade.
func RegisterGovernanceTools(srv *server.MCPServer, gov *knowledge.GovernanceEngine) {
	if srv == nil || gov == nil {
		return
	}
	for _, st := range BuildGovernanceTools(gov) {
		srv.AddTool(st.Tool, st.Handler)
	}
}

type recordDecisionResponse struct {
	DecisionID        string                      `json:"decision_id"`
	Status            string                      `json:"status"`
	Principal         string                      `json:"principal,omitempty"`
	Quarantined       bool                        `json:"quarantined"`
	ActiveInRetrieval bool                        `json:"active_in_retrieval"`
	ContentSHA256     string                      `json:"content_sha256"`
	CreatedAt         int64                       `json:"created_at"`
	ConflictWarnings  []knowledge.ConflictWarning `json:"conflict_warnings"`
	Notice            string                      `json:"notice"`
}

type checkIntentConflictResponse struct {
	SymbolIDs     []string                    `json:"symbol_ids"`
	ConflictCount int                         `json:"conflict_count"`
	Warnings      []knowledge.ConflictWarning `json:"warnings"`
}

func newMCPSessionPrincipal() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("mcp-session-%d", time.Now().UTC().UnixNano())
	}
	return "mcp-session-" + hex.EncodeToString(b[:])
}

// BuildGovernanceTools constructs the 3 opt-in governance ServerTool entries.
func BuildGovernanceTools(gov *knowledge.GovernanceEngine) []server.ServerTool {
	var sessionStaged atomic.Int64
	sessionPrincipal := newMCPSessionPrincipal()

	roOpts := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	}

	writeStageOpts := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	}

	recordTool := mcp.NewTool(GovToolRecordDecision, append([]mcp.ToolOption{
		mcp.WithDescription("Stage a proposed architectural or domain decision into quarantined pending_decisions pending human approval (never immediately active in retrieval)."),
		mcp.WithString("title", mcp.Required(), mcp.Description("Concise decision title")),
		mcp.WithString("body_text", mcp.Description("Decision body rationale")),
		mcp.WithString("rationale_slot", mcp.Description("constraint|goal|alternative|incident|business_rule")),
		mcp.WithString("goal", mcp.Description("Goal or motivation")),
		mcp.WithString("constraints", mcp.Description("Invariants or constraints enforced")),
		mcp.WithString("alternatives_rejected", mcp.Description("Alternatives considered and rejected")),
		mcp.WithArray("symbol_ids", mcp.Required(), mcp.Description("Anchored symbol_id list from the active code graph"), mcp.WithStringItems()),
		mcp.WithString("supersedes_chunk_id", mcp.Description("Optional chunk_id superseded once human-approved")),
		mcp.WithString("source_path", mcp.Description("Related source or ADR file path")),
		mcp.WithString("commit_sha", mcp.Description("Optional commit SHA")),
		mcp.WithString("proposer", mcp.Description("Proposer identifier (agent or author)")),
	}, writeStageOpts...)...)

	conflictTool := mcp.NewTool(GovToolCheckIntentConflict, append([]mcp.ToolOption{
		mcp.WithDescription("Read-only check for active human-verified constraints on target symbols and 1-hop callers/callees that may conflict with a proposed change."),
		mcp.WithArray("symbol_ids", mcp.Required(), mcp.Description("Target symbol_ids to inspect"), mcp.WithStringItems()),
		mcp.WithString("proposed_summary", mcp.Required(), mcp.Description("Summary of proposed change or decision")),
	}, roOpts...)...)

	rationaleTool := mcp.NewTool(GovToolPrepareCommitRationale, append([]mcp.ToolOption{
		mcp.WithDescription("Read-only C3Gen-style brief returning impacted symbols, 1-hop callers/callees, active constraints, past regressions, and a suggested ADR/PR rationale template."),
		mcp.WithArray("symbol_ids", mcp.Description("Target symbol_ids (optional if changed_files is provided)"), mcp.WithStringItems()),
		mcp.WithArray("changed_files", mcp.Description("Changed repository-relative file paths"), mcp.WithStringItems()),
	}, roOpts...)...)

	return []server.ServerTool{
		{
			Tool: recordTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if gov == nil {
					return mcp.NewToolResultError(GovToolRecordDecision + ": governance engine is not initialized"), nil
				}
				for {
					cur := sessionStaged.Load()
					if cur >= defaultMaxSessionPending {
						return toolErrorResult(GovToolRecordDecision, errors.New("governance: session pending decision rate limit exceeded")), nil
					}
					if sessionStaged.CompareAndSwap(cur, cur+1) {
						break
					}
				}
				symbolIDs := extractStringSliceArg(req, "symbol_ids")
				res, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
					Title:                req.GetString("title", ""),
					BodyText:             req.GetString("body_text", ""),
					RationaleSlot:        req.GetString("rationale_slot", ""),
					Goal:                 req.GetString("goal", ""),
					Constraints:          req.GetString("constraints", ""),
					AlternativesRejected: req.GetString("alternatives_rejected", ""),
					SymbolIDs:            symbolIDs,
					SupersedesChunkID:    req.GetString("supersedes_chunk_id", ""),
					SourcePath:           req.GetString("source_path", ""),
					CommitSHA:            req.GetString("commit_sha", ""),
					Principal:            sessionPrincipal,
					Proposer:             req.GetString("proposer", ""),
				})
				if err != nil {
					sessionStaged.Add(-1)
					return toolErrorResult(GovToolRecordDecision, err), nil
				}
				warnings := res.ConflictWarnings
				if warnings == nil {
					warnings = []knowledge.ConflictWarning{}
				}
				return marshalJSONResult(recordDecisionResponse{
					DecisionID:        res.DecisionID,
					Status:            res.Status,
					Principal:         res.Principal,
					Quarantined:       true,
					ActiveInRetrieval: false,
					ContentSHA256:     res.ContentSHA256,
					CreatedAt:         res.CreatedAt,
					ConflictWarnings:  warnings,
					Notice:            "Decision is quarantined in pending_decisions pending human approval via PR merge or `cks knowledge approve " + res.DecisionID + "`; it is NOT active in retrieval.",
				})
			},
		},
		{
			Tool: conflictTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if gov == nil {
					return mcp.NewToolResultError(GovToolCheckIntentConflict + ": governance engine is not initialized"), nil
				}
				symbolIDs := extractStringSliceArg(req, "symbol_ids")
				if len(symbolIDs) == 0 {
					return mcp.NewToolResultError(GovToolCheckIntentConflict + ": symbol_ids is required"), nil
				}
				proposed := strings.TrimSpace(req.GetString("proposed_summary", ""))
				warnings, err := gov.CheckIntentConflict(ctx, symbolIDs, proposed)
				if err != nil {
					return toolErrorResult(GovToolCheckIntentConflict, err), nil
				}
				if warnings == nil {
					warnings = []knowledge.ConflictWarning{}
				}
				return marshalJSONResult(checkIntentConflictResponse{
					SymbolIDs:     symbolIDs,
					ConflictCount: len(warnings),
					Warnings:      warnings,
				})
			},
		},
		{
			Tool: rationaleTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if gov == nil {
					return mcp.NewToolResultError(GovToolPrepareCommitRationale + ": governance engine is not initialized"), nil
				}
				symbolIDs := extractStringSliceArg(req, "symbol_ids")
				changedFiles := extractStringSliceArg(req, "changed_files")
				if len(symbolIDs) == 0 && len(changedFiles) == 0 {
					return mcp.NewToolResultError(GovToolPrepareCommitRationale + ": symbol_ids or changed_files is required"), nil
				}
				brief, err := gov.PrepareCommitRationale(ctx, symbolIDs, changedFiles)
				if err != nil {
					return toolErrorResult(GovToolPrepareCommitRationale, err), nil
				}
				return marshalJSONResult(brief)
			},
		},
	}
}

func extractStringSliceArg(req mcp.CallToolRequest, key string) []string {
	if vals := req.GetStringSlice(key, nil); len(vals) > 0 {
		out := make([]string, 0, len(vals))
		for _, v := range vals {
			if t := strings.TrimSpace(v); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	args := req.GetArguments()
	if raw, ok := args[key]; ok {
		switch v := raw.(type) {
		case string:
			parts := strings.Split(v, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if t := strings.TrimSpace(p); t != "" {
					out = append(out, t)
				}
			}
			return out
		case []any:
			out := make([]string, 0, len(v))
			for _, elem := range v {
				if s, ok := elem.(string); ok {
					if t := strings.TrimSpace(s); t != "" {
						out = append(out, t)
					}
				}
			}
			return out
		}
	}
	return nil
}
