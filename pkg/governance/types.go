// Package governance implements Pure-Go L3 approval-gated knowledge capture,
// anti-poisoning quarantine, session-bound principal rate limiting, semantic
// conflict checks, and tamper-evident audit chain verification over narrow SPI
// storage ports.
package governance

import (
	"errors"

	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	// MaxPerSession is the default per-principal/session pending decision cap.
	MaxPerSession = 20
	// MaxTotalPending is the default global pending decision cap across all principals.
	MaxTotalPending = 200
	// MaxBlockedPerPrincipal caps persisted blocked_poisoning rows per principal.
	MaxBlockedPerPrincipal = 20
	// MaxActorIdentityLen caps reviewer, approver, and revoke actor lengths.
	MaxActorIdentityLen = 128
	// MinSoakSecondsEnvVar configures MinSoakSeconds when Options.MinSoakSeconds is 0.
	MinSoakSecondsEnvVar = "CKS_GOVERNANCE_MIN_SOAK_SECONDS"
)

var (
	// ErrInvalidSymbolAnchor indicates one or more symbol_ids are empty or absent from active symbols.
	ErrInvalidSymbolAnchor = errors.New("governance: invalid or unknown symbol_id anchor")
	// ErrPoisoningDetected indicates the anti-poisoning / secret scanner blocked the payload.
	ErrPoisoningDetected = errors.New("governance: poisoning, prompt injection, or secret detected")
	// ErrDuplicateDecision indicates an identical pending decision already exists.
	ErrDuplicateDecision = errors.New("governance: duplicate pending decision")
	// ErrRateLimitExceeded indicates the session principal or global pending cap was exceeded.
	ErrRateLimitExceeded = errors.New("governance: pending decision rate limit exceeded")
	// ErrDecisionNotFound indicates no pending_decisions row exists for the given
	// decision_id. It is spi.ErrDecisionNotFound, so store errors match it.
	ErrDecisionNotFound = spi.ErrDecisionNotFound
	// ErrInvalidTransition indicates an invalid lifecycle state transition for a
	// decision. It is spi.ErrInvalidTransition, so store errors match it.
	ErrInvalidTransition = spi.ErrInvalidTransition
	// ErrSoakTimeNotMet indicates MinSoakSeconds has not elapsed since staging.
	ErrSoakTimeNotMet = errors.New("governance: minimum soak time has not elapsed")
	// ErrInvalidInput indicates missing required arguments.
	ErrInvalidInput = errors.New("governance: invalid input")
)

// Options configures Manager rate limits, soak period, clock, and dependencies.
type Options struct {
	MaxPerSession          int
	MaxTotalPending        int
	MaxBlockedPerPrincipal int
	MinSoakSeconds         int64
	SessionPrincipal       string
	NowFn                  func() int64
	Sanitizer              *sanitizer.Sanitizer
	Embedder               spi.Embedder
}

// Config is an alias for Options for callers configuring governance policy.
type Config = Options

// RecordRequest captures a proposed architectural or domain decision to be
// quarantined in pending state pending human approval.
type RecordRequest struct {
	Title                string   `json:"title"`
	BodyText             string   `json:"body_text"`
	RationaleSlot        string   `json:"rationale_slot"`
	Goal                 string   `json:"goal"`
	Constraints          string   `json:"constraints"`
	AlternativesRejected string   `json:"alternatives_rejected"`
	SymbolIDs            []string `json:"symbol_ids"`
	SupersedesChunkID    string   `json:"supersedes_chunk_id"`
	SourcePath           string   `json:"source_path"`
	CommitSHA            string   `json:"commit_sha"`
	// Principal is the server-bound session or authenticated principal used as
	// the authoritative rate-limit key and audit actor. Untrusted callers MUST NOT
	// control Principal directly.
	Principal string `json:"principal,omitempty"`
	// Proposer is an optional caller-supplied label stored strictly as
	// non-authoritative metadata; it is NEVER used as a rate-limit bucket or
	// authoritative audit actor.
	Proposer string `json:"proposer,omitempty"`
}

// ConflictWarning describes an active verified constraint linked to target
// symbols or their 1-hop graph neighbors that may conflict with a proposal.
type ConflictWarning struct {
	ChunkID      string   `json:"chunk_id"`
	Title        string   `json:"title"`
	Summary      string   `json:"summary"`
	SourceKind   string   `json:"source_kind"`
	AuthorType   string   `json:"author_type"`
	Verified     bool     `json:"verified"`
	LinkRole     string   `json:"link_role"`
	RelationHop  string   `json:"relation_hop"` // "direct" | "caller" | "callee"
	SymbolIDs    []string `json:"symbol_ids,omitempty"`
	OverlapScore float64  `json:"overlap_score"`
	ConflictHint string   `json:"conflict_hint"`
}

// RecordResult summarizes the quarantined pending decision record.
type RecordResult struct {
	DecisionID        string            `json:"decision_id"`
	Status            string            `json:"status"`
	Principal         string            `json:"principal"`
	ProposerLabel     string            `json:"proposer_label,omitempty"`
	ActiveInRetrieval bool              `json:"active_in_retrieval"`
	ContentSHA256     string            `json:"content_sha256"`
	ConflictWarnings  []ConflictWarning `json:"conflict_warnings,omitempty"`
	CreatedAt         int64             `json:"created_at"`
}

// RationaleSymbolSummary provides compact symbol metadata for commit rationale briefs.
type RationaleSymbolSummary struct {
	SymbolID      string `json:"symbol_id"`
	QualifiedName string `json:"qualified_name"`
	Kind          string `json:"kind"`
	FilePath      string `json:"file_path"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
}

// RationaleConstraintSummary summarizes an active constraint or policy linked to
// impacted symbols.
type RationaleConstraintSummary struct {
	ChunkID    string `json:"chunk_id"`
	SourceKind string `json:"source_kind"`
	Role       string `json:"role"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	Verified   bool   `json:"verified"`
	AuthorType string `json:"author_type"`
}

// RationaleRegressionSummary summarizes a past regression fix or incident linked
// to impacted symbols.
type RationaleRegressionSummary struct {
	ChunkID    string `json:"chunk_id"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	SourcePath string `json:"source_path,omitempty"`
}

// CommitRationaleBrief provides C3Gen-style blast-radius context, active
// constraints, past regressions, and a structured ADR/PR template.
type CommitRationaleBrief struct {
	ImpactedSymbols   []RationaleSymbolSummary     `json:"impacted_symbols"`
	DirectCallers     []RationaleSymbolSummary     `json:"direct_callers"`
	DirectCallees     []RationaleSymbolSummary     `json:"direct_callees,omitempty"`
	ActiveConstraints []RationaleConstraintSummary `json:"active_constraints"`
	PastRegressions   []RationaleRegressionSummary `json:"past_regressions"`
	SuggestedTemplate string                       `json:"suggested_template"`
}

// Revoker is the former optional revoke extension of governance stores.
//
// Deprecated: Manager.Revoke uses spi.GovernanceStore.RevokeDecision, which
// every store implements; Manager no longer consults Revoker.
type Revoker interface {
	RevokePendingDecision(decisionID, actor, reason string, atUnix int64) error
}
