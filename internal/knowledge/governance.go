package knowledge

import (
	"context"
	"errors"
	"fmt"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

var (
	// ErrInvalidSymbolAnchor indicates one or more symbol_ids are empty or absent from active symbols.
	ErrInvalidSymbolAnchor = governance.ErrInvalidSymbolAnchor
	// ErrPoisoningDetected indicates the anti-poisoning / secret scanner blocked the payload.
	ErrPoisoningDetected = governance.ErrPoisoningDetected
	// ErrDuplicateDecision indicates an identical pending decision already exists.
	ErrDuplicateDecision = governance.ErrDuplicateDecision
	// ErrRateLimitExceeded indicates the proposer exceeded MaxPendingPerProposer.
	ErrRateLimitExceeded = governance.ErrRateLimitExceeded
	// ErrDecisionNotFound indicates no pending_decisions row exists for the given decision_id.
	ErrDecisionNotFound = governance.ErrDecisionNotFound
	// ErrInvalidTransition indicates an invalid lifecycle state transition for a decision.
	ErrInvalidTransition = governance.ErrInvalidTransition
	// ErrSoakTimeNotMet indicates MinSoakSeconds has not elapsed since staging.
	ErrSoakTimeNotMet = governance.ErrSoakTimeNotMet
	// ErrInvalidInput indicates missing required arguments.
	ErrInvalidInput = governance.ErrInvalidInput
)

// Type aliases re-exporting Pure-Go governance DTOs for existing internal callers.
type (
	// StageDecisionRequest captures a proposed decision to quarantine pending
	// human approval. Principal is the server-bound rate-limit bucket and audit
	// actor; Proposer is an untrusted label stored only in the body.
	StageDecisionRequest = governance.RecordRequest
	// StageDecisionResult summarizes the quarantined pending_decisions record.
	StageDecisionResult        = governance.RecordResult
	ConflictWarning            = governance.ConflictWarning
	RationaleSymbolSummary     = governance.RationaleSymbolSummary
	RationaleConstraintSummary = governance.RationaleConstraintSummary
	RationaleRegressionSummary = governance.RationaleRegressionSummary
	CommitRationaleBrief       = governance.CommitRationaleBrief
)

// GovernanceOptions configures GovernanceEngine limits and soak policy.
type GovernanceOptions struct {
	MaxPendingPerProposer int
	MaxTotalPending       int
	MinSoakSeconds        int64
	SessionPrincipal      string
	NowFn                 func() int64
}

// GovernanceEngine adapts pkg/governance.Manager to the local SQLite store and
// vector bridge. The Manager owns every governance rule; the engine adds only
// the bridge's embedder and vector slab invalidation after promotions.
type GovernanceEngine struct {
	store  *sqlite.Store
	bridge *vector.Bridge
	mgr    *governance.Manager
}

// NewGovernanceEngine constructs a GovernanceEngine backed by store and bridge.
// A nil bridge gets the default local hash embedder.
func NewGovernanceEngine(store *sqlite.Store, bridge *vector.Bridge, opts GovernanceOptions) (*GovernanceEngine, error) {
	if store == nil {
		return nil, errors.New("knowledge.NewGovernanceEngine: nil sqlite store")
	}
	eng, err := NewGovernanceEngineFromPorts(store.Governance(), store.Graph(), store.Vector(), bridge, opts)
	if err != nil {
		return nil, err
	}
	eng.store = store
	return eng, nil
}

// NewGovernanceEngineFromPorts constructs a GovernanceEngine directly over
// narrow SPI ports so callers (such as unified pkg/cks.Open) need not depend
// on *sqlite.Store.
func NewGovernanceEngineFromPorts(
	gov spi.GovernanceStore,
	graph spi.GraphReader,
	vec spi.VectorStore,
	bridge *vector.Bridge,
	opts GovernanceOptions,
) (*GovernanceEngine, error) {
	if gov == nil || graph == nil || vec == nil {
		return nil, errors.New("knowledge.NewGovernanceEngineFromPorts: governance, graph, and vector stores are required")
	}
	if bridge == nil {
		bridge = vector.NewBridge(vec, nil)
	}
	mgr, err := governance.NewManager(gov, graph, vec, governance.Options{
		MaxPerSession:    opts.MaxPendingPerProposer,
		MaxTotalPending:  opts.MaxTotalPending,
		MinSoakSeconds:   opts.MinSoakSeconds,
		SessionPrincipal: opts.SessionPrincipal,
		NowFn:            opts.NowFn,
		Embedder:         bridge.Embedder(),
	})
	if err != nil {
		return nil, fmt.Errorf("knowledge.NewGovernanceEngine: %w", err)
	}
	return &GovernanceEngine{bridge: bridge, mgr: mgr}, nil
}

// Store returns the underlying SQLite v2 store.
func (g *GovernanceEngine) Store() *sqlite.Store { return g.store }

// Bridge returns the underlying Vector-Graph bridge.
func (g *GovernanceEngine) Bridge() *vector.Bridge { return g.bridge }

// SessionPrincipal returns the server-bound session principal for this engine.
func (g *GovernanceEngine) SessionPrincipal() string { return g.mgr.SessionPrincipal() }

// StageDecision runs the 4-gate guard and quarantines the decision in
// pending_decisions; see governance.Manager.RecordPending.
func (g *GovernanceEngine) StageDecision(ctx context.Context, req StageDecisionRequest) (*StageDecisionResult, error) {
	return g.mgr.RecordPending(ctx, req)
}

// CheckIntentConflict inspects active human_verified / verified=1 chunks linked
// to symbolIDs and their 1-hop graph callers/callees (read-only).
func (g *GovernanceEngine) CheckIntentConflict(ctx context.Context, symbolIDs []string, proposedSummary string) ([]ConflictWarning, error) {
	return g.mgr.CheckIntentConflict(ctx, symbolIDs, proposedSummary)
}

// ListPending returns pending_decisions rows filtered by status (default "pending";
// pass "all" or "*" for all statuses), ordered newest first.
func (g *GovernanceEngine) ListPending(status string, limit int) ([]model.PendingDecision, error) {
	rows, err := g.mgr.ListPending(status, limit)
	if err != nil {
		return nil, err
	}
	var out []model.PendingDecision
	for _, p := range rows {
		out = append(out, model.PendingDecision(p))
	}
	return out, nil
}

// ApproveDecision promotes a pending decision to an active human_verified
// VectorChunk; see governance.Manager.Approve. The vector slab is invalidated
// after a successful promotion.
func (g *GovernanceEngine) ApproveDecision(ctx context.Context, decisionID, approver, reviewNote string) (*model.VectorChunk, error) {
	chunk, err := g.mgr.Approve(ctx, decisionID, approver, reviewNote)
	if err != nil {
		return nil, err
	}
	g.bridge.InvalidateSlab()
	return chunk, nil
}

// RejectDecision marks a pending decision as rejected and records an audit event.
func (g *GovernanceEngine) RejectDecision(decisionID, reviewer, reason string) error {
	return g.mgr.Reject(decisionID, reviewer, reason)
}

// RevokeDecision removes a promoted decision chunk, restores what it
// superseded, marks the decision 'revoked', records an audit event, and
// invalidates the vector slab.
func (g *GovernanceEngine) RevokeDecision(decisionID, actor, reason string) error {
	if err := g.mgr.Revoke(decisionID, actor, reason); err != nil {
		return err
	}
	g.bridge.InvalidateSlab()
	return nil
}

// ListAuditLog returns immutable decision_audit_log entries (optionally filtered
// by decisionID), ordered newest first.
func (g *GovernanceEngine) ListAuditLog(decisionID string, limit int) ([]model.DecisionAuditEntry, error) {
	rows, err := g.mgr.ListAuditLog(decisionID, limit)
	if err != nil {
		return nil, err
	}
	var out []model.DecisionAuditEntry
	for _, e := range rows {
		out = append(out, model.DecisionAuditEntry{
			AuditID:       e.AuditID,
			DecisionID:    e.DecisionID,
			Action:        e.Action,
			Actor:         e.Actor,
			Reason:        e.Reason,
			ContentSHA256: e.ContentSHA256,
			CreatedAt:     e.CreatedAt,
		})
	}
	return out, nil
}

// VerifyAuditChain verifies the decision_audit_log SHA-256 hash chain.
func (g *GovernanceEngine) VerifyAuditChain() error {
	return g.mgr.VerifyAuditChain()
}

// PrepareCommitRationale gathers impacted symbols, 1-hop callers/callees blast
// radius, active constrains/policy chunks, and past fixes_regression commits,
// returning a structured brief so agents write rich PR/commit/ADR rationale.
func (g *GovernanceEngine) PrepareCommitRationale(ctx context.Context, symbolIDs []string, changedFiles []string) (*CommitRationaleBrief, error) {
	return g.mgr.PrepareCommitRationale(ctx, symbolIDs, changedFiles)
}

func dedupJoinedTokens(tokens []string) string {
	return governance.DedupJoinedTokens(tokens)
}
