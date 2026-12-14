package governance

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// Values written to pending_decisions, decision_audit_log, and promoted
// vector_chunks rows. They are part of the stored format, so changing one
// changes what existing databases and audit chains contain.
const (
	statusPending  = "pending"
	statusRejected = "rejected"

	auditActionStaged           = "staged"
	auditActionBlockedPoisoning = "blocked_poisoning"
	auditReasonStaged           = "staged via 4-gate guard"
	auditReasonBlockedPrefix    = "matched rule "
	auditReasonApprovalBlocked  = "approval blocked: "

	blockedTitlePrefix      = "BLOCKED: "
	blockedBodyPlaceholder  = "[REDACTED_BLOCKED_PAYLOAD]"
	blockedRationaleSlot    = "constraint"
	blockedReviewer         = "anti_poisoning_gate"
	blockedReviewNotePrefix = "blocked by Gate 2: "
	emptyJSONArray          = "[]"

	decisionChunkIDPrefix = "decision:"
	decisionSourceKind    = "decision"
	driftStatusFresh      = "fresh"
	linkRoleConstrains    = "constrains"
	linkRoleMotivates     = "motivates"
	decisionLinkWeight    = 1.0

	titleSummaryMaxLen      = 120
	decisionIDPrefixLen     = 12
	contextPrefixMaxSyms    = 6
	sessionPrincipalBytes   = 6
	decisionIDNonceBytes    = 4
	maxSupersedesChunkIDLen = 256
	maxBlockedScanLimit     = 10000
)

// ErrInvalidSupersedesTarget indicates supersedes_chunk_id is malformed,
// points to a missing, already-superseded, quarantined, or protected chunk,
// or attempts self-supersession.
var ErrInvalidSupersedesTarget = fmt.Errorf("%w: invalid supersedes_chunk_id", ErrInvalidInput)

// Manager coordinates approval-gated governance over narrow spi.GovernanceStore,
// optional spi.GraphReader, and optional spi.VectorStore ports.
//
// The VectorStore, when set, must read the same backing store as the
// GovernanceStore: approval and revocation write the active vector index
// through GovernanceStore.PromoteDecision and GovernanceStore.RevokeDecision so
// the status change, vector rows, and audit entry commit together.
type Manager struct {
	gov              spi.GovernanceStore
	graph            spi.GraphReader
	vec              spi.VectorStore
	opts             Options
	san              *sanitizer.Sanitizer
	embedder         spi.Embedder
	sessionPrincipal string
	// writeMu serializes this Manager's store writes. SQLite rejects (rather than
	// queues) a deferred transaction that read before a concurrent commit, so
	// in-process callers must not race each other into the store.
	writeMu sync.Mutex
}

// NewManager constructs a Pure-Go governance Manager over gov (required),
// optional graph, and optional vec.
func NewManager(gov spi.GovernanceStore, graph spi.GraphReader, vec spi.VectorStore, opts Options) (*Manager, error) {
	if gov == nil {
		return nil, errors.New("governance.NewManager: nil spi.GovernanceStore")
	}
	if opts.MaxPerSession <= 0 {
		opts.MaxPerSession = MaxPerSession
	}
	if opts.MaxTotalPending <= 0 {
		opts.MaxTotalPending = MaxTotalPending
	}
	if opts.MaxBlockedPerPrincipal <= 0 {
		opts.MaxBlockedPerPrincipal = MaxBlockedPerPrincipal
	}
	if opts.MinSoakSeconds < 0 {
		opts.MinSoakSeconds = 0
	}
	if opts.MinSoakSeconds == 0 {
		envSoak, err := MinSoakSecondsFromEnv()
		if err != nil {
			return nil, err
		}
		opts.MinSoakSeconds = envSoak
	}
	if opts.NowFn == nil {
		opts.NowFn = func() int64 { return time.Now().UTC().Unix() }
	}
	san := opts.Sanitizer
	if san == nil {
		san = sanitizer.Default()
	}
	emb := opts.Embedder
	if emb == nil {
		emb = vector.NewLocalHashEmbedder(vector.DefaultDims)
	}
	principal := strings.TrimSpace(opts.SessionPrincipal)
	if principal == "" {
		principal = newSessionPrincipal()
	}
	return &Manager{
		gov:              gov,
		graph:            graph,
		vec:              vec,
		opts:             opts,
		san:              san,
		embedder:         emb,
		sessionPrincipal: principal,
	}, nil
}

// SessionPrincipal returns the server-bound default session principal for this Manager.
func (m *Manager) SessionPrincipal() string {
	if m == nil {
		return ""
	}
	return m.sessionPrincipal
}

// RecordPending runs the 4-gate guard and stages req in the quarantined pending
// queue; it never writes the active vector index (ActiveInRetrieval is false).
//
// Gate 1 checks every symbol_id against the active view_gen (only when a
// GraphReader is configured). Gate 2 scans all fields, including the untrusted
// proposer label; a blocked payload is recorded as a redacted 'rejected' row
// with a 'blocked_poisoning' audit entry and ErrPoisoningDetected is returned.
// Gate 3 attaches read-only conflict warnings. Gate 4 runs inside the store's
// write transaction and returns ErrDuplicateDecision or ErrRateLimitExceeded
// unchanged. The rate-limit bucket and audit actor is req.Principal, or the
// Manager's session principal when empty, never req.Proposer.
func (m *Manager) RecordPending(ctx context.Context, req RecordRequest) (*RecordResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	title := strings.TrimSpace(req.Title)
	bodyText := ComposeDecisionBody(req)
	if title == "" && bodyText == "" {
		return nil, fmt.Errorf("%w: title or body_text is required", ErrInvalidInput)
	}
	if title == "" {
		title = FirstLineSummary(bodyText, titleSummaryMaxLen)
	}
	if bodyText == "" {
		bodyText = title
	}

	principal := strings.TrimSpace(req.Principal)
	if principal == "" {
		principal = m.sessionPrincipal
	}
	proposerLabel := strings.TrimSpace(req.Proposer)
	rationaleSlot := ResolveRationaleSlot(req)
	sourcePath := filepath.ToSlash(strings.TrimSpace(req.SourcePath))
	commitSHA := strings.TrimSpace(req.CommitSHA)
	rawSupersedes := req.SupersedesChunkID
	supersedesID := strings.TrimSpace(rawSupersedes)
	symbolIDs := DedupCleanStrings(req.SymbolIDs)

	// Gate 1: deterministic SymbolID verification.
	if m.graph != nil {
		if _, err := m.verifySymbolIDs(symbolIDs); err != nil {
			return nil, err
		}
	}

	contentSHA := ComputeContentSHA256(title, bodyText, symbolIDs)
	now := m.opts.NowFn()

	// Gate 2: anti-poisoning, prompt-injection, and secret scan across every
	// caller-supplied field (including supersedes_chunk_id).
	if sanRes := m.san.ScanFields(
		req.Title,
		req.BodyText,
		req.Goal,
		req.Constraints,
		req.AlternativesRejected,
		proposerLabel,
		sourcePath,
		commitSHA,
		rawSupersedes,
	); sanRes.Blocked || sanRes.HasControlSpoofing {
		rule := FormatSanitizerRuleNames(sanRes.Findings)
		storedSup := supersedesID
		if supSan := m.san.Scan(rawSupersedes); supSan.Blocked || supSan.HasControlSpoofing {
			storedSup = ""
		}
		if err := m.recordBlockedPoisoning(ctx, symbolIDs, storedSup, sourcePath, commitSHA, principal, contentSHA, rule, now); err != nil {
			return nil, fmt.Errorf("%w (%s; audit log failed: %w)", ErrPoisoningDetected, rule, err)
		}
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	// RR-B06: Validate supersedes_chunk_id format, target existence, active state,
	// and non-protected status before conflict checks or staging.
	if rawSupersedes != "" {
		if err := m.validateSupersedesTarget(rawSupersedes, ""); err != nil {
			return nil, err
		}
	}

	// Gate 3: read-only semantic conflict check.
	warnings, err := m.CheckIntentConflict(ctx, symbolIDs, title+"\n"+bodyText)
	if err != nil {
		return nil, fmt.Errorf("gate 3 conflict check: %w", err)
	}
	if warnings == nil {
		warnings = []ConflictWarning{}
	}
	warningsJSONBytes, err := json.Marshal(warnings)
	if err != nil {
		return nil, fmt.Errorf("marshal conflict warnings: %w", err)
	}
	symIDsJSONBytes, err := json.Marshal(symbolIDs)
	if err != nil {
		return nil, fmt.Errorf("marshal symbol_ids: %w", err)
	}

	decisionID, err := NewDecisionID(contentSHA)
	if err != nil {
		return nil, err
	}

	storedBody := bodyText
	if proposerLabel != "" && proposerLabel != principal {
		storedBody = bodyText + "\n\n[proposer_label: " + proposerLabel + "]"
	}

	// Gate 4 and the quarantine insert share the store's write transaction.
	m.writeMu.Lock()
	err = m.gov.StageDecision(ctx, spi.GovernanceProposal{
		DecisionID:           decisionID,
		Title:                title,
		BodyText:             storedBody,
		RationaleSlot:        rationaleSlot,
		SymbolIDsJSON:        string(symIDsJSONBytes),
		SupersedesChunkID:    supersedesID,
		SourcePath:           sourcePath,
		CommitSHA:            commitSHA,
		Proposer:             principal,
		Status:               statusPending,
		ConflictWarningsJSON: string(warningsJSONBytes),
		ContentSHA256:        contentSHA,
		CreatedAt:            now,
	}, spi.GovernanceAuditNote{Action: auditActionStaged, Reason: auditReasonStaged}, m.admitPending(principal))
	m.writeMu.Unlock()
	if err != nil {
		// Gate 4 rejections are returned unchanged; store failures already carry context.
		return nil, err
	}

	return &RecordResult{
		DecisionID:        decisionID,
		Status:            statusPending,
		Principal:         principal,
		ProposerLabel:     proposerLabel,
		ActiveInRetrieval: false,
		ContentSHA256:     contentSHA,
		ConflictWarnings:  warnings,
		CreatedAt:         now,
	}, nil
}

// admitPending returns the Gate 4 check run inside the stage transaction:
// duplicate content first, then the principal bucket, then the global cap.
func (m *Manager) admitPending(principal string) spi.StageAdmission {
	return func(c spi.PendingDecisionCounts) error {
		if c.SameContent > 0 {
			return ErrDuplicateDecision
		}
		if c.SameProposer >= m.opts.MaxPerSession {
			return fmt.Errorf("%w: principal %q has %d pending decisions (limit %d)",
				ErrRateLimitExceeded, principal, c.SameProposer, m.opts.MaxPerSession)
		}
		if c.Total >= m.opts.MaxTotalPending {
			return fmt.Errorf("%w: global pending decisions (%d) reached limit (%d)",
				ErrRateLimitExceeded, c.Total, m.opts.MaxTotalPending)
		}
		return nil
	}
}

// ListPending returns proposals filtered by status (default "pending").
func (m *Manager) ListPending(status string, limit int) ([]spi.GovernanceProposal, error) {
	return m.gov.ListPendingDecisions(status, limit)
}

// Approve promotes a pending decision to an active human_verified VectorChunk
// after checking the soak period and re-running Gates 1 and 2.
//
// With a VectorStore configured, the embedding is computed first and the
// status change, chunk, FTS row, symbol links, supersede, and 'approved' audit
// entry are written in one store transaction; the stored row is returned. A
// payload that now fails Gate 2 gets a 'blocked_poisoning' audit entry and
// ErrPoisoningDetected. Without a VectorStore only the status changes and the
// unembedded chunk is returned.
func (m *Manager) Approve(ctx context.Context, decisionID, approver, reviewNote string) (*model.VectorChunk, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return nil, fmt.Errorf("%w: decision_id and approver are required", ErrInvalidInput)
	}
	approver, err := ValidateActorIdentity(approver, "approver")
	if err != nil {
		return nil, err
	}
	reviewNote = strings.TrimSpace(reviewNote)

	pd, err := m.loadDecision(decisionID)
	if err != nil {
		return nil, err
	}
	if pd.Status != statusPending {
		return nil, fmt.Errorf("%w: cannot approve decision in status %q", ErrInvalidTransition, pd.Status)
	}

	now := m.opts.NowFn()
	if m.opts.MinSoakSeconds > 0 && now-pd.CreatedAt < m.opts.MinSoakSeconds {
		return nil, fmt.Errorf("%w: %ds remaining", ErrSoakTimeNotMet, m.opts.MinSoakSeconds-(now-pd.CreatedAt))
	}

	symbolIDs, err := decodeSymbolIDs(pd)
	if err != nil {
		return nil, err
	}

	// Defense in depth: re-run Gates 1 and 2 before promotion.
	var vg int64
	if m.graph != nil {
		if vg, err = m.verifySymbolIDs(symbolIDs); err != nil {
			return nil, err
		}
	}
	if sanRes := m.san.ScanFields(pd.Title, pd.BodyText, pd.SupersedesChunkID); sanRes.Blocked || sanRes.HasControlSpoofing {
		rule := FormatSanitizerRuleNames(sanRes.Findings)
		if err := m.appendAudit(ctx, spi.GovernanceAuditEntry{
			DecisionID:    decisionID,
			Action:        auditActionBlockedPoisoning,
			Actor:         approver,
			Reason:        auditReasonApprovalBlocked + rule,
			ContentSHA256: pd.ContentSHA256,
			CreatedAt:     now,
		}); err != nil {
			return nil, fmt.Errorf("%w: matched rule %s (audit log failed: %w)", ErrPoisoningDetected, rule, err)
		}
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	selfChunkID := decisionChunkIDPrefix + decisionID
	if pd.SupersedesChunkID != "" {
		if err := m.validateApproveSupersedesTarget(decisionID, pd.SupersedesChunkID, selfChunkID); err != nil {
			return nil, err
		}
	}

	chunk, links := m.buildPromotion(vg, pd, symbolIDs, now)

	if m.vec == nil {
		m.writeMu.Lock()
		err := m.gov.ApprovePendingDecision(decisionID, approver, reviewNote, now)
		m.writeMu.Unlock()
		if err != nil {
			return nil, err
		}
		return &chunk, nil
	}

	// Embed before taking the write lock: the embedder may be slow or remote.
	if err := m.embedChunk(ctx, &chunk); err != nil {
		return nil, err
	}

	m.writeMu.Lock()
	// Re-validate under writeMu right before PromoteDecision to prevent TOCTOU
	// races with concurrent approvals or target mutations during embedding.
	if pd.SupersedesChunkID != "" {
		if err := m.validateApproveSupersedesTarget(decisionID, pd.SupersedesChunkID, selfChunkID); err != nil {
			m.writeMu.Unlock()
			return nil, err
		}
	}
	err = m.gov.PromoteDecision(ctx, decisionID, approver, reviewNote, now, spi.DecisionPromotion{
		Chunk:             chunk,
		Links:             links,
		SupersedesChunkID: pd.SupersedesChunkID,
	})
	m.writeMu.Unlock()
	if err != nil {
		return nil, err
	}

	// Prefer the stored row (what retrieval will read); the promotion already
	// committed, so a failed re-read falls back to the in-memory chunk.
	if rows, readErr := m.vec.GetVectorChunksByIDs([]string{chunk.ChunkID}); readErr == nil && len(rows) == 1 {
		promoted := rows[0]
		return &promoted, nil
	}
	return &chunk, nil
}

// Reject marks a pending decision as rejected and appends a hash-chained audit entry.
func (m *Manager) Reject(decisionID, reviewer, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return fmt.Errorf("%w: decision_id and reviewer are required", ErrInvalidInput)
	}
	cleanReviewer, err := ValidateActorIdentity(reviewer, "reviewer")
	if err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	now := m.opts.NowFn()

	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.gov.RejectPendingDecision(decisionID, cleanReviewer, reason, now)
}

// Revoke moves an approved decision to 'revoked' and appends a 'revoked' audit
// entry. With a VectorStore configured, the same store transaction deletes the
// promoted chunk with its FTS row and links and restores the chunks it superseded.
func (m *Manager) Revoke(decisionID, actor, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return fmt.Errorf("%w: decision_id and actor are required", ErrInvalidInput)
	}
	cleanActor, err := ValidateActorIdentity(actor, "actor")
	if err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	demoteChunkID := ""
	if m.vec != nil {
		demoteChunkID = decisionChunkIDPrefix + decisionID
	}
	now := m.opts.NowFn()

	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.gov.RevokeDecision(context.Background(), decisionID, cleanActor, reason, now, demoteChunkID)
}

// VerifyAuditChain verifies the cryptographic SHA-256 hash chain over decision_audit_log.
func (m *Manager) VerifyAuditChain() error {
	return m.gov.VerifyAuditChain()
}

// VerifyAuditChainWithKey verifies the decision_audit_log hash chain using key
// for hmac-v2 entries while remaining backward-compatible with legacy/v1 rows.
func (m *Manager) VerifyAuditChainWithKey(key []byte) error {
	if kv, ok := m.gov.(interface{ VerifyAuditChainWithKey([]byte) error }); ok {
		return kv.VerifyAuditChainWithKey(key)
	}
	if len(key) == 0 {
		return m.gov.VerifyAuditChain()
	}
	return errors.New("governance: configured store does not support HMAC key audit verification")
}

// ListAuditLog returns immutable decision_audit_log entries (optionally filtered by decisionID).
func (m *Manager) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	return m.gov.ListAuditLog(decisionID, limit)
}

func (m *Manager) loadDecision(decisionID string) (spi.GovernanceProposal, error) {
	pd, ok, err := m.gov.GetPendingDecision(decisionID)
	if err != nil {
		return pd, fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if !ok {
		return pd, fmt.Errorf("%w: %s", ErrDecisionNotFound, decisionID)
	}
	return pd, nil
}

func decodeSymbolIDs(pd spi.GovernanceProposal) ([]string, error) {
	var symbolIDs []string
	if strings.TrimSpace(pd.SymbolIDsJSON) != "" {
		if err := json.Unmarshal([]byte(pd.SymbolIDsJSON), &symbolIDs); err != nil {
			return nil, fmt.Errorf("decode symbol_ids_json for %q: %w", pd.DecisionID, err)
		}
	}
	return DedupCleanStrings(symbolIDs), nil
}

// buildPromotion returns the human_verified chunk and symbol links an approved
// decision is promoted to, without embedding.
func (m *Manager) buildPromotion(vg int64, pd spi.GovernanceProposal, symbolIDs []string, now int64) (model.VectorChunk, []model.ChunkSymbolLink) {
	var linkedCodeHash, primaryLang, primaryPath string
	if m.graph != nil && len(symbolIDs) > 0 {
		linkedCodeHash, primaryLang, primaryPath = m.computePrimaryAnchorMetadata(vg, symbolIDs[0])
	}
	sourcePath := pd.SourcePath
	if sourcePath == "" {
		sourcePath = primaryPath
	}

	chunkID := decisionChunkIDPrefix + pd.DecisionID
	chunk := model.VectorChunk{
		ChunkID:        chunkID,
		SourceKind:     decisionSourceKind,
		Language:       primaryLang,
		Title:          pd.Title,
		BodyText:       pd.BodyText,
		Verified:       true,
		CreatedAt:      now,
		ContextPrefix:  FormatDecisionContextPrefix(pd.DecisionID, sourcePath, symbolIDs),
		SourcePath:     sourcePath,
		CommitSHA:      pd.CommitSHA,
		ValidFrom:      now,
		RecordedAt:     now,
		AuthorType:     string(sanitizer.TrustHumanVerified),
		RationaleSlot:  pd.RationaleSlot,
		LinkedCodeHash: linkedCodeHash,
		DriftStatus:    driftStatusFresh,
	}

	linkRole := linkRoleConstrains
	switch pd.RationaleSlot {
	case "goal", "alternative", "incident":
		linkRole = linkRoleMotivates
	}
	links := make([]model.ChunkSymbolLink, 0, len(symbolIDs))
	for _, symID := range symbolIDs {
		links = append(links, model.ChunkSymbolLink{
			ChunkID:    chunkID,
			SymbolID:   symID,
			Role:       linkRole,
			Weight:     decisionLinkWeight,
			Provenance: string(sanitizer.TrustHumanVerified),
		})
	}
	return chunk, links
}

// embedChunk fills the dense vector, its INT8 quantization, and search tokens.
func (m *Manager) embedChunk(ctx context.Context, chunk *model.VectorChunk) error {
	embedText := strings.TrimSpace(chunk.Title + "\n" + chunk.BodyText)
	vec, err := m.embedder.Embed(ctx, embedText)
	if err != nil {
		return fmt.Errorf("embed approved decision chunk %q: %w", chunk.ChunkID, err)
	}
	chunk.VecF32 = vec
	chunk.Dims = len(vec)
	chunk.EmbedModel = m.embedder.ModelName()
	if len(chunk.VecF32) > 0 {
		chunk.VecInt8, chunk.VecScale = vector.QuantizeINT8(chunk.VecF32)
	}
	chunk.SearchTokens = DedupJoinedTokens(bm25.Tokenize(chunk.Title + " " + chunk.ContextPrefix + " " + chunk.BodyText))
	return nil
}

func (m *Manager) resolveViewGen() (int64, error) {
	vg, err := m.graph.ActiveViewGen()
	if err != nil {
		return 0, fmt.Errorf("resolve active view_gen: %w", err)
	}
	if vg == 0 {
		return 1, nil
	}
	return vg, nil
}

func (m *Manager) verifySymbolIDs(symbolIDs []string) (int64, error) {
	if len(symbolIDs) == 0 {
		return 0, fmt.Errorf("%w: at least one anchored symbol_id is required", ErrInvalidSymbolAnchor)
	}
	vg, err := m.resolveViewGen()
	if err != nil {
		return 0, err
	}
	for _, id := range symbolIDs {
		if id == "" {
			return 0, fmt.Errorf("%w: empty symbol_id", ErrInvalidSymbolAnchor)
		}
		_, ok, err := m.graph.GetSymbolByID(vg, id)
		if err != nil {
			return 0, fmt.Errorf("verify symbol_id %q: %w", id, err)
		}
		if !ok {
			return 0, fmt.Errorf("%w: %q not found in active view_gen %d", ErrInvalidSymbolAnchor, id, vg)
		}
	}
	return vg, nil
}

func (m *Manager) validateApproveSupersedesTarget(decisionID, supersedesID, selfChunkID string) error {
	if cur, lerr := m.loadDecision(decisionID); lerr == nil && cur.Status != statusPending {
		return fmt.Errorf("%w: cannot approve decision in status %q", ErrInvalidTransition, cur.Status)
	}
	err := m.validateSupersedesTarget(supersedesID, selfChunkID)
	if err != nil {
		// Re-check status so concurrent Approve calls on the same decisionID report ErrInvalidTransition.
		if cur, lerr := m.loadDecision(decisionID); lerr == nil && cur.Status != statusPending {
			return fmt.Errorf("%w: cannot approve decision in status %q", ErrInvalidTransition, cur.Status)
		}
	}
	return err
}

func (m *Manager) validateSupersedesTarget(supersedesID, selfChunkID string) error {
	if err := validateSupersedesChunkIDFormat(supersedesID); err != nil {
		return err
	}
	if selfChunkID != "" && supersedesID == selfChunkID {
		return fmt.Errorf("%w: decision cannot supersede itself (%q)", ErrInvalidSupersedesTarget, supersedesID)
	}
	if m.vec == nil {
		return fmt.Errorf("%w: vector store unavailable to verify target %q", ErrInvalidSupersedesTarget, supersedesID)
	}
	rows, err := m.vec.GetVectorChunksByIDs([]string{supersedesID})
	if err != nil {
		return fmt.Errorf("verify supersedes_chunk_id %q: %w", supersedesID, err)
	}
	if len(rows) != 1 {
		return fmt.Errorf("%w: target chunk %q does not exist", ErrInvalidSupersedesTarget, supersedesID)
	}
	target := rows[0]
	if target.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || target.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
		return fmt.Errorf("%w: target chunk %q is quarantined", ErrInvalidSupersedesTarget, supersedesID)
	}
	if target.ValidUntil != nil || strings.TrimSpace(target.SupersededBy) != "" || target.DriftStatus == "superseded" {
		return fmt.Errorf("%w: target chunk %q is already superseded", ErrInvalidSupersedesTarget, supersedesID)
	}
	if isProtectedGovernanceSupersedeTarget(target.ChunkID, target.SourceKind) {
		return fmt.Errorf("%w: target chunk %q (source_kind=%q) is protected and cannot be superseded by a proposal", ErrInvalidSupersedesTarget, supersedesID, target.SourceKind)
	}
	return nil
}

func validateSupersedesChunkIDFormat(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty supersedes_chunk_id", ErrInvalidSupersedesTarget)
	}
	if len(id) > maxSupersedesChunkIDLen {
		return fmt.Errorf("%w: exceeds maximum length (%d > %d bytes)", ErrInvalidSupersedesTarget, len(id), maxSupersedesChunkIDLen)
	}
	if strings.Contains(id, "..") || strings.Contains(id, "//") {
		return fmt.Errorf("%w: invalid path segment in %q", ErrInvalidSupersedesTarget, id)
	}
	for i, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r > 0x7f {
			return fmt.Errorf("%w: whitespace or non-ASCII/control character not permitted", ErrInvalidSupersedesTarget)
		}
		if !isAllowedChunkIDRune(r) {
			return fmt.Errorf("%w: invalid character %q in chunk_id", ErrInvalidSupersedesTarget, r)
		}
		if i == 0 && !isASCIIAlphaNum(r) {
			return fmt.Errorf("%w: chunk_id must start with an alphanumeric character", ErrInvalidSupersedesTarget)
		}
	}
	last := rune(id[len(id)-1])
	if last == '/' || last == ':' || last == '.' {
		return fmt.Errorf("%w: invalid trailing character %q in chunk_id", ErrInvalidSupersedesTarget, last)
	}
	if colon := strings.IndexByte(id, ':'); colon >= 0 {
		prefix := strings.ToLower(id[:colon])
		rest := id[colon+1:]
		if rest == "" {
			return fmt.Errorf("%w: missing chunk identifier after prefix %q", ErrInvalidSupersedesTarget, prefix)
		}
		if isProtectedSupersedePrefix(prefix) {
			return fmt.Errorf("%w: protected target prefix %q cannot be superseded by a proposal", ErrInvalidSupersedesTarget, prefix)
		}
		switch prefix {
		case "adr", "inv", "invariant", "decision", "dec", "doc", "incident", "inc", "pr", "warn", "summary", "custom":
		default:
			return fmt.Errorf("%w: unsupported chunk_id prefix %q", ErrInvalidSupersedesTarget, prefix)
		}
	}
	return nil
}

func isAllowedChunkIDRune(r rune) bool {
	return isASCIIAlphaNum(r) || r == ':' || r == '_' || r == '.' || r == '/' || r == '#' || r == '-'
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isProtectedSupersedePrefix(prefix string) bool {
	switch prefix {
	case "policy", "code", "commit", "system", "domain", "quar":
		return true
	default:
		return false
	}
}

func isProtectedGovernanceSupersedeTarget(chunkID, sourceKind string) bool {
	switch strings.ToLower(strings.TrimSpace(sourceKind)) {
	case "adr", "invariant", "decision", "doc", "incident", "pr":
	default:
		return true
	}
	if colon := strings.IndexByte(chunkID, ':'); colon >= 0 {
		return isProtectedSupersedePrefix(strings.ToLower(strings.TrimSpace(chunkID[:colon])))
	}
	return false
}

// recordBlockedPoisoning stores a redacted 'rejected' row and its
// 'blocked_poisoning' audit entry for a payload Gate 2 blocked, enforcing a
// per-principal cap and hashing any secret/poisoning-matching metadata fields.
func (m *Manager) recordBlockedPoisoning(
	ctx context.Context,
	symbolIDs []string,
	supersedesID, sourcePath, commitSHA, principal, contentSHA, rule string,
	now int64,
) error {
	decisionID, err := NewDecisionID(contentSHA)
	if err != nil {
		return err
	}
	redactedSyms := m.redactBlockedSlice(symbolIDs)
	symJSON, err := json.Marshal(redactedSyms)
	if err != nil {
		return fmt.Errorf("marshal symbol_ids: %w", err)
	}
	safeSourcePath := m.redactBlockedValue(sourcePath)
	safeCommitSHA := m.redactBlockedValue(commitSHA)
	reviewedAt := now

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	blockedCount, err := m.countBlockedForPrincipalLocked(principal)
	if err != nil {
		return err
	}
	if blockedCount >= m.opts.MaxBlockedPerPrincipal {
		return nil
	}

	// The block record is evidence of an attack: write it even if the caller
	// has already given up on the request.
	return m.gov.StageDecision(context.WithoutCancel(ctx), spi.GovernanceProposal{
		DecisionID:           decisionID,
		Title:                blockedTitlePrefix + rule,
		BodyText:             blockedBodyPlaceholder,
		RationaleSlot:        blockedRationaleSlot,
		SymbolIDsJSON:        string(symJSON),
		SupersedesChunkID:    supersedesID,
		SourcePath:           safeSourcePath,
		CommitSHA:            safeCommitSHA,
		Proposer:             principal,
		Status:               statusRejected,
		ConflictWarningsJSON: emptyJSONArray,
		ContentSHA256:        contentSHA,
		CreatedAt:            now,
		ReviewedAt:           &reviewedAt,
		Reviewer:             blockedReviewer,
		ReviewNote:           blockedReviewNotePrefix + rule,
	}, spi.GovernanceAuditNote{Action: auditActionBlockedPoisoning, Reason: auditReasonBlockedPrefix + rule}, nil)
}

func (m *Manager) countBlockedForPrincipalLocked(principal string) (int, error) {
	rows, err := m.gov.ListPendingDecisions(statusRejected, maxBlockedScanLimit)
	if err != nil {
		return 0, fmt.Errorf("count blocked poisoning rows: %w", err)
	}
	count := 0
	for _, row := range rows {
		if row.Proposer == principal && row.Reviewer == blockedReviewer {
			count++
		}
	}
	return count, nil
}

func (m *Manager) redactBlockedValue(val string) string {
	if val == "" {
		return ""
	}
	res := m.san.Scan(val)
	if res.Blocked || res.HasControlSpoofing {
		sum := sha256.Sum256([]byte(val))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return val
}

func (m *Manager) redactBlockedSlice(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = m.redactBlockedValue(v)
	}
	return out
}

// MinSoakSecondsFromEnv parses CKS_GOVERNANCE_MIN_SOAK_SECONDS when set,
// returning 0 when unset/blank and an error for invalid or negative values.
func MinSoakSecondsFromEnv() (int64, error) {
	raw, ok := os.LookupEnv(MinSoakSecondsEnvVar)
	if !ok {
		return 0, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	val, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("%w: invalid %s=%q (must be a non-negative integer)", ErrInvalidInput, MinSoakSecondsEnvVar, raw)
	}
	return val, nil
}

// ValidateActorIdentity validates an authoritative human reviewer, approver, or
// revoke actor identity, rejecting blank/whitespace-only values, control or
// spoofing characters, overlong strings, and reserved internal/session prefixes.
func ValidateActorIdentity(actor, field string) (string, error) {
	if field == "" {
		field = "actor"
	}
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is required and must not be blank", ErrInvalidInput, field)
	}
	if len(trimmed) > MaxActorIdentityLen {
		return "", fmt.Errorf("%w: %s exceeds maximum length (%d > %d)", ErrInvalidInput, field, len(trimmed), MaxActorIdentityLen)
	}
	for _, r := range actor {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: %s must not contain control characters", ErrInvalidInput, field)
		}
	}
	if norm, spoofing := sanitizer.Normalize(trimmed); spoofing || strings.TrimSpace(norm) == "" {
		return "", fmt.Errorf("%w: %s contains disallowed invisible or spoofing characters", ErrInvalidInput, field)
	}
	low := strings.ToLower(trimmed)
	for _, reserved := range []string{"anti_poisoning_gate", "untrusted_extension", "drift-detector", "rpcplugin"} {
		if low == reserved {
			return "", fmt.Errorf("%w: %s %q is a reserved internal principal", ErrInvalidInput, field, trimmed)
		}
	}
	for _, prefix := range []string{"ext:", "mcp-session-", "session-"} {
		if strings.HasPrefix(low, prefix) {
			return "", fmt.Errorf("%w: %s %q uses reserved principal prefix %q", ErrInvalidInput, field, trimmed, prefix)
		}
	}
	return trimmed, nil
}

// appendAudit writes one standalone audit entry, even if ctx is already done.
func (m *Manager) appendAudit(ctx context.Context, entry spi.GovernanceAuditEntry) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.gov.AppendAuditEvent(context.WithoutCancel(ctx), entry)
}

func (m *Manager) computePrimaryAnchorMetadata(vg int64, primarySymID string) (codeHash, lang, filePath string) {
	sym, ok, err := m.graph.GetSymbolByID(vg, primarySymID)
	if err != nil || !ok {
		return "", "", ""
	}
	lang = sym.Language
	filePath = sym.FilePath
	if sym.FileID <= 0 {
		return "", lang, filePath
	}
	fb, fbOK, err := m.graph.GetFileBlob(vg, sym.FileID)
	if err != nil || !fbOK {
		return "", lang, filePath
	}
	if filePath == "" {
		filePath = fb.FilePath
	}
	if h := symbolBodyHash(m.graph, vg, sym); h != "" {
		return h, lang, filePath
	}
	return fb.SHA256, lang, filePath
}

// symbolBodyHash returns the SHA-256 of the symbol's source lines, or "" when
// the symbol has no valid line span or the span is empty.
func symbolBodyHash(gr spi.GraphReader, vg int64, sym model.Symbol) string {
	if sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
		return ""
	}
	body, err := gr.GetFileLines(vg, sym.FileID, sym.StartLine, sym.EndLine)
	if err != nil || body == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func newSessionPrincipal() string {
	var b [sessionPrincipalBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UTC().UnixNano())
	}
	return "session-" + hex.EncodeToString(b[:])
}

// NewDecisionID generates a unique decision_id prefixed with contentSHA.
func NewDecisionID(contentSHA string) (string, error) {
	var nonce [decisionIDNonceBytes]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate decision_id nonce: %w", err)
	}
	prefix := contentSHA
	if len(prefix) > decisionIDPrefixLen {
		prefix = prefix[:decisionIDPrefixLen]
	}
	return "dec-" + prefix + "-" + hex.EncodeToString(nonce[:]), nil
}

// ComputeContentSHA256 returns the canonical SHA-256 hex digest of a decision.
func ComputeContentSHA256(title, body string, symbolIDs []string) string {
	sorted := append([]string(nil), symbolIDs...)
	sort.Strings(sorted)
	payload := title + "\n" + body + "\n" + strings.Join(sorted, ",")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// ComposeDecisionBody joins body, goal, constraints, and alternatives_rejected.
func ComposeDecisionBody(req RecordRequest) string {
	var sections []string
	if b := strings.TrimSpace(req.BodyText); b != "" {
		sections = append(sections, b)
	}
	if g := strings.TrimSpace(req.Goal); g != "" {
		sections = append(sections, "Goal: "+g)
	}
	if c := strings.TrimSpace(req.Constraints); c != "" {
		sections = append(sections, "Constraints: "+c)
	}
	if a := strings.TrimSpace(req.AlternativesRejected); a != "" {
		sections = append(sections, "Alternatives Rejected: "+a)
	}
	return strings.Join(sections, "\n\n")
}

// ResolveRationaleSlot normalizes rationale_slot or infers a default from request fields.
func ResolveRationaleSlot(req RecordRequest) string {
	slot := strings.ToLower(strings.TrimSpace(req.RationaleSlot))
	switch slot {
	case "goal", "constraint", "alternative", "incident", "business_rule", "summary":
		return slot
	}
	if strings.TrimSpace(req.Constraints) != "" {
		return "constraint"
	}
	if strings.TrimSpace(req.Goal) != "" {
		return "goal"
	}
	if strings.TrimSpace(req.AlternativesRejected) != "" {
		return "alternative"
	}
	return "constraint"
}

// FormatSanitizerRuleNames formats matched sanitizer findings as a stable rule list.
func FormatSanitizerRuleNames(findings []sanitizer.Finding) string {
	if len(findings) == 0 {
		return "unknown"
	}
	seen := make(map[string]struct{}, len(findings))
	names := make([]string, 0, len(findings))
	for _, f := range findings {
		name := f.Rule
		if f.ViaEncoding != "" {
			name += "(" + f.ViaEncoding + ")"
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// DedupCleanStrings trims, deduplicates, and filters empty strings preserving order.
func DedupCleanStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// FirstLineSummary returns the first non-empty line capped at maxLen.
func FirstLineSummary(s string, maxLen int) string {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			if maxLen > 0 && len(t) > maxLen {
				return strings.TrimSpace(t[:maxLen-3]) + "..."
			}
			return t
		}
	}
	return ""
}

// FormatDecisionContextPrefix builds a compact context prefix for promoted decision chunks.
func FormatDecisionContextPrefix(decisionID, sourcePath string, symbolIDs []string) string {
	parts := []string{"decision: " + decisionID}
	if sourcePath != "" {
		parts = append(parts, "path: "+sourcePath)
	}
	if len(symbolIDs) > 0 {
		limit := min(len(symbolIDs), contextPrefixMaxSyms)
		parts = append(parts, "symbols: "+strings.Join(symbolIDs[:limit], ", "))
	}
	return strings.Join(parts, " | ")
}

// DedupJoinedTokens deduplicates search tokens while preserving order.
func DedupJoinedTokens(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

// EncodeFloat32sLE encodes a float32 slice as little-endian bytes.
func EncodeFloat32sLE(vals []float32) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}
