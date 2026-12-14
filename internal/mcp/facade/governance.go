package facade

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
)

const (
	defaultMaxSessionPending = 20
	maxTrackedSessions       = 4096
	maxSessionPrefixRunes    = 24
)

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

type sessionQuota struct {
	used     int64
	lastSeen int64
}

type sessionQuotaTracker struct {
	mu              sync.Mutex
	serverPrincipal string
	maxPerSession   int64
	maxTracked      int
	seq             int64
	sessions        map[string]*sessionQuota
}

func newSessionQuotaTracker(serverPrincipal string, maxPerSession, maxTracked int) *sessionQuotaTracker {
	if maxPerSession <= 0 {
		maxPerSession = defaultMaxSessionPending
	}
	if maxTracked <= 0 {
		maxTracked = maxTrackedSessions
	}
	return &sessionQuotaTracker{
		serverPrincipal: serverPrincipal,
		maxPerSession:   int64(maxPerSession),
		maxTracked:      maxTracked,
		sessions:        make(map[string]*sessionQuota),
	}
}

func (t *sessionQuotaTracker) resolvePrincipal(ctx context.Context) string {
	if sess := server.ClientSessionFromContext(ctx); sess != nil {
		if sid := strings.TrimSpace(sess.SessionID()); sid != "" {
			return deriveSessionPrincipal(sid)
		}
	}
	return t.serverPrincipal
}

func deriveSessionPrincipal(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	hashSuffix := hex.EncodeToString(sum[:6])
	prefix := sanitizeSessionPrefix(sessionID, maxSessionPrefixRunes)
	if prefix == "" {
		return "mcp-session-" + hashSuffix
	}
	return "mcp-session-" + prefix + "-" + hashSuffix
}

func sanitizeSessionPrefix(raw string, maxRunes int) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
			if b.Len() >= maxRunes {
				break
			}
		}
	}
	return strings.Trim(b.String(), "._-")
}

func (t *sessionQuotaTracker) acquire(principal string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.seq++
	if q, ok := t.sessions[principal]; ok {
		q.lastSeen = t.seq
		if q.used >= t.maxPerSession {
			return false
		}
		q.used++
		return true
	}
	if len(t.sessions) >= t.maxTracked {
		t.evictOneLocked()
	}
	t.sessions[principal] = &sessionQuota{used: 1, lastSeen: t.seq}
	return true
}

func (t *sessionQuotaTracker) refund(principal string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if q, ok := t.sessions[principal]; ok && q.used > 0 {
		q.used--
	}
}

func (t *sessionQuotaTracker) evictOneLocked() {
	var (
		victim      string
		victimSeq   int64
		fallback    string
		fallbackSeq int64
	)
	for k, q := range t.sessions {
		if fallback == "" || q.lastSeen < fallbackSeq {
			fallback = k
			fallbackSeq = q.lastSeen
		}
		if k == t.serverPrincipal || q.used >= t.maxPerSession {
			continue
		}
		if victim == "" || q.lastSeen < victimSeq {
			victim = k
			victimSeq = q.lastSeen
		}
	}
	if victim != "" {
		delete(t.sessions, victim)
		return
	}
	if fallback != "" {
		delete(t.sessions, fallback)
	}
}

// BuildGovernanceTools constructs the 3 opt-in governance ServerTool entries.
func BuildGovernanceTools(gov *knowledge.GovernanceEngine) []server.ServerTool {
	quotas := newSessionQuotaTracker(newMCPSessionPrincipal(), defaultMaxSessionPending, maxTrackedSessions)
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
				return handleRecordDecisionTool(ctx, req, gov, quotas)
			},
		},
		{
			Tool: conflictTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return handleCheckIntentConflictTool(ctx, req, gov)
			},
		},
		{
			Tool: rationaleTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return handlePrepareCommitRationaleTool(ctx, req, gov)
			},
		},
	}
}

func handleRecordDecisionTool(ctx context.Context, req mcp.CallToolRequest, gov *knowledge.GovernanceEngine, quotas *sessionQuotaTracker) (*mcp.CallToolResult, error) {
	if gov == nil {
		return mcp.NewToolResultError(GovToolRecordDecision + ": governance engine is not initialized"), nil
	}
	ctx, cancel := withToolContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return toolErrorResult(GovToolRecordDecision, err), nil
	}
	stageReq, errRes := parseRecordDecisionRequest(req)
	if errRes != nil {
		return errRes, nil
	}

	principal := quotas.resolvePrincipal(ctx)
	if !quotas.acquire(principal) {
		return toolErrorResult(GovToolRecordDecision, errors.New("governance: session pending decision rate limit exceeded")), nil
	}
	stageReq.Principal = principal

	res, err := gov.StageDecision(ctx, stageReq)
	if err != nil {
		// Gate 2 poisoning blocks intentionally consume quota so attackers cannot
		// spam blocked payloads indefinitely; only refund non-poisoning errors.
		if !errors.Is(err, knowledge.ErrPoisoningDetected) {
			quotas.refund(principal)
		}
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
}

func parseRecordDecisionRequest(req mcp.CallToolRequest) (knowledge.StageDecisionRequest, *mcp.CallToolResult) {
	var out knowledge.StageDecisionRequest
	var errRes *mcp.CallToolResult

	if out.Title, errRes = validateTextArg(GovToolRecordDecision, "title", req.GetString("title", ""), false, maxQueryBytes); errRes != nil {
		return out, errRes
	}
	if out.BodyText, errRes = validateTextArg(GovToolRecordDecision, "body_text", req.GetString("body_text", ""), false, maxGovernanceBodyBytes); errRes != nil {
		return out, errRes
	}
	if out.RationaleSlot, errRes = validateTextArg(GovToolRecordDecision, "rationale_slot", req.GetString("rationale_slot", ""), false, maxShortArgBytes); errRes != nil {
		return out, errRes
	}
	if out.Goal, errRes = validateTextArg(GovToolRecordDecision, "goal", req.GetString("goal", ""), false, maxGovernanceBodyBytes); errRes != nil {
		return out, errRes
	}
	if out.Constraints, errRes = validateTextArg(GovToolRecordDecision, "constraints", req.GetString("constraints", ""), false, maxGovernanceBodyBytes); errRes != nil {
		return out, errRes
	}
	if out.AlternativesRejected, errRes = validateTextArg(GovToolRecordDecision, "alternatives_rejected", req.GetString("alternatives_rejected", ""), false, maxGovernanceBodyBytes); errRes != nil {
		return out, errRes
	}
	rawSupersedes := req.GetString("supersedes_chunk_id", "")
	if len(rawSupersedes) > maxShortArgBytes {
		return out, mcp.NewToolResultError(fmt.Sprintf("%s: supersedes_chunk_id exceeds maximum length (%d > %d bytes)", GovToolRecordDecision, len(rawSupersedes), maxShortArgBytes))
	}
	out.SupersedesChunkID = rawSupersedes
	if out.SourcePath, errRes = validateTextArg(GovToolRecordDecision, "source_path", req.GetString("source_path", ""), false, maxQueryBytes); errRes != nil {
		return out, errRes
	}
	if out.CommitSHA, errRes = validateTextArg(GovToolRecordDecision, "commit_sha", req.GetString("commit_sha", ""), false, maxShortArgBytes); errRes != nil {
		return out, errRes
	}
	if out.Proposer, errRes = validateTextArg(GovToolRecordDecision, "proposer", req.GetString("proposer", ""), false, maxQueryBytes); errRes != nil {
		return out, errRes
	}
	if out.SymbolIDs, errRes = validateStringSliceArg(GovToolRecordDecision, req, "symbol_ids"); errRes != nil {
		return out, errRes
	}
	return out, nil
}

func handleCheckIntentConflictTool(ctx context.Context, req mcp.CallToolRequest, gov *knowledge.GovernanceEngine) (*mcp.CallToolResult, error) {
	if gov == nil {
		return mcp.NewToolResultError(GovToolCheckIntentConflict + ": governance engine is not initialized"), nil
	}
	ctx, cancel := withToolContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return toolErrorResult(GovToolCheckIntentConflict, err), nil
	}
	symbolIDs, errRes := validateStringSliceArg(GovToolCheckIntentConflict, req, "symbol_ids")
	if errRes != nil {
		return errRes, nil
	}
	if len(symbolIDs) == 0 {
		return mcp.NewToolResultError(GovToolCheckIntentConflict + ": symbol_ids is required"), nil
	}
	proposed, errRes := validateTextArg(GovToolCheckIntentConflict, "proposed_summary", req.GetString("proposed_summary", ""), false, maxGovernanceBodyBytes)
	if errRes != nil {
		return errRes, nil
	}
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
}

func handlePrepareCommitRationaleTool(ctx context.Context, req mcp.CallToolRequest, gov *knowledge.GovernanceEngine) (*mcp.CallToolResult, error) {
	if gov == nil {
		return mcp.NewToolResultError(GovToolPrepareCommitRationale + ": governance engine is not initialized"), nil
	}
	ctx, cancel := withToolContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return toolErrorResult(GovToolPrepareCommitRationale, err), nil
	}
	symbolIDs, errRes := validateStringSliceArg(GovToolPrepareCommitRationale, req, "symbol_ids")
	if errRes != nil {
		return errRes, nil
	}
	changedFiles, errRes := validateStringSliceArg(GovToolPrepareCommitRationale, req, "changed_files")
	if errRes != nil {
		return errRes, nil
	}
	if len(symbolIDs) == 0 && len(changedFiles) == 0 {
		return mcp.NewToolResultError(GovToolPrepareCommitRationale + ": symbol_ids or changed_files is required"), nil
	}
	brief, err := gov.PrepareCommitRationale(ctx, symbolIDs, changedFiles)
	if err != nil {
		return toolErrorResult(GovToolPrepareCommitRationale, err), nil
	}
	return marshalJSONResult(brief)
}

func validateStringSliceArg(toolName string, req mcp.CallToolRequest, key string) ([]string, *mcp.CallToolResult) {
	if raw, ok := req.GetArguments()[key]; ok {
		if s, isStr := raw.(string); isStr && len(s) > maxGovernanceBodyBytes {
			return nil, mcp.NewToolResultError(fmt.Sprintf("%s: %s exceeds maximum length (%d bytes)", toolName, key, maxGovernanceBodyBytes))
		}
	}
	vals := extractStringSliceArg(req, key)
	if len(vals) > maxSliceArgItems {
		return nil, mcp.NewToolResultError(fmt.Sprintf("%s: %s exceeds maximum item count (%d > %d)", toolName, key, len(vals), maxSliceArgItems))
	}
	for _, v := range vals {
		if len(v) > maxQueryBytes {
			return nil, mcp.NewToolResultError(fmt.Sprintf("%s: %s item exceeds maximum length (%d > %d bytes)", toolName, key, len(v), maxQueryBytes))
		}
	}
	return vals, nil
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
