package decisionlog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Decision lifecycle statuses and audit actions stored in pending_decisions
// and decision_audit_log.
const (
	decisionStatusPending  = "pending"
	decisionStatusApproved = "approved"
	decisionStatusRejected = "rejected"
	decisionStatusRevoked  = "revoked"

	auditActionStaged = "staged"
	auditReasonStaged = "staged"
)

// ChunkUpserter writes chunk and its vector_chunks_fts row inside tx exactly as
// given. The owning store supplies it so the ledger never duplicates the
// vector_chunks schema mapping.
type ChunkUpserter func(ctx context.Context, tx *sql.Tx, chunk model.VectorChunk) error

// Ledger implements the spi.GovernanceStore persistence methods over one
// SQLite handle. It does not own db; the caller closes it.
type Ledger struct {
	db          *sql.DB
	upsertChunk ChunkUpserter
}

// New returns a Ledger over db that promotes decision chunks with upsertChunk.
func New(db *sql.DB, upsertChunk ChunkUpserter) *Ledger {
	return &Ledger{db: db, upsertChunk: upsertChunk}
}

type rowScanner interface {
	Scan(dest ...any) error
}

const pendingDecisionSelectCols = `
	decision_id, title, body_text, rationale_slot, symbol_ids_json,
	supersedes_chunk_id, source_path, commit_sha, proposer, status,
	conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note`

// ProposeDecision inserts a quarantined governance proposal into pending_decisions
// and appends a hash-chained 'staged' record to decision_audit_log.
func (l *Ledger) ProposeDecision(proposal spi.GovernanceProposal) error {
	return l.StageDecision(context.Background(), proposal,
		spi.GovernanceAuditNote{Action: auditActionStaged, Reason: auditReasonStaged}, nil)
}

// StageDecision inserts proposal and one hash-chained audit entry in a single
// transaction. When admit is non-nil it receives the pending-queue counts read
// inside that transaction, and its error aborts the stage unchanged.
func (l *Ledger) StageDecision(ctx context.Context, proposal spi.GovernanceProposal, note spi.GovernanceAuditNote, admit spi.StageAdmission) error {
	p, err := normalizeProposal(proposal)
	if err != nil {
		return err
	}
	action := strings.TrimSpace(note.Action)
	if action == "" {
		return errors.New("sqlite.StageDecision: audit action is required")
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin stage decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if admit != nil {
		counts, err := countPendingDecisionsTx(ctx, tx, p.ContentSHA256, p.Proposer)
		if err != nil {
			return err
		}
		if err := admit(counts); err != nil {
			return err
		}
	}

	var reviewedAt sql.NullInt64
	if p.ReviewedAt != nil {
		reviewedAt = sql.NullInt64{Int64: *p.ReviewedAt, Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pending_decisions (`+pendingDecisionSelectCols+`
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.DecisionID, p.Title, p.BodyText, p.RationaleSlot, p.SymbolIDsJSON,
		p.SupersedesChunkID, p.SourcePath, p.CommitSHA, p.Proposer, p.Status,
		p.ConflictWarningsJSON, p.ContentSHA256, p.CreatedAt, reviewedAt, p.Reviewer, p.ReviewNote,
	); err != nil {
		return fmt.Errorf("insert pending_decision %q: %w", p.DecisionID, err)
	}

	if err := AppendAuditLogTx(tx, p.DecisionID, action, p.Proposer, note.Reason, p.ContentSHA256, p.CreatedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit staged decision %q: %w", p.DecisionID, err)
	}
	return nil
}

func normalizeProposal(proposal spi.GovernanceProposal) (spi.GovernanceProposal, error) {
	p := proposal
	p.DecisionID = strings.TrimSpace(p.DecisionID)
	if p.DecisionID == "" {
		return p, errors.New("sqlite.StageDecision: decision_id is required")
	}
	p.Title = strings.TrimSpace(p.Title)
	p.BodyText = strings.TrimSpace(p.BodyText)
	if p.Title == "" && p.BodyText == "" {
		return p, errors.New("sqlite.StageDecision: title or body_text is required")
	}
	if p.BodyText == "" {
		p.BodyText = p.Title
	}
	p.Status = strings.ToLower(strings.TrimSpace(p.Status))
	if p.Status == "" {
		p.Status = decisionStatusPending
	}
	p.SymbolIDsJSON = strings.TrimSpace(p.SymbolIDsJSON)
	if p.SymbolIDsJSON == "" {
		p.SymbolIDsJSON = "[]"
	}
	p.ConflictWarningsJSON = strings.TrimSpace(p.ConflictWarningsJSON)
	if p.ConflictWarningsJSON == "" {
		p.ConflictWarningsJSON = "[]"
	}
	if p.CreatedAt <= 0 {
		p.CreatedAt = time.Now().UTC().Unix()
	}
	return p, nil
}

func countPendingDecisionsTx(ctx context.Context, tx *sql.Tx, contentSHA256, proposer string) (spi.PendingDecisionCounts, error) {
	var c spi.PendingDecisionCounts
	if err := tx.QueryRowContext(ctx, `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN content_sha256 = ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN proposer = ? THEN 1 ELSE 0 END), 0)
		FROM pending_decisions WHERE status = 'pending'`,
		contentSHA256, proposer,
	).Scan(&c.Total, &c.SameContent, &c.SameProposer); err != nil {
		return c, fmt.Errorf("gate 4 count pending decisions: %w", err)
	}
	return c, nil
}

// GetPendingDecision fetches a single pending_decisions record by decisionID.
func (l *Ledger) GetPendingDecision(decisionID string) (spi.GovernanceProposal, bool, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return spi.GovernanceProposal{}, false, nil
	}
	p, err := queryGovernanceProposal(l.db, decisionID)
	if errors.Is(err, sql.ErrNoRows) {
		return spi.GovernanceProposal{}, false, nil
	}
	if err != nil {
		return spi.GovernanceProposal{}, false, err
	}
	return p, true, nil
}

// ListPendingDecisions returns proposals filtered by status (default "pending";
// pass "all" or "*" for all statuses), ordered newest first.
func (l *Ledger) ListPendingDecisions(status string, limit int) ([]spi.GovernanceProposal, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = decisionStatusPending
	}
	if limit <= 0 {
		limit = 100
	}

	var (
		rows *sql.Rows
		err  error
	)
	if status == "all" || status == "*" {
		rows, err = l.db.Query(`SELECT `+pendingDecisionSelectCols+`
			FROM pending_decisions
			ORDER BY created_at DESC, decision_id ASC LIMIT ?`, limit)
	} else {
		rows, err = l.db.Query(`SELECT `+pendingDecisionSelectCols+`
			FROM pending_decisions
			WHERE status = ?
			ORDER BY created_at DESC, decision_id ASC LIMIT ?`, status, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list pending_decisions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []spi.GovernanceProposal
	for rows.Next() {
		p, scanErr := scanGovernanceProposal(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan pending_decision: %w", scanErr)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending_decisions: %w", err)
	}
	return out, nil
}

// ApprovePendingDecision transitions a pending proposal to 'approved' and
// appends a hash-chained 'approved' event to decision_audit_log.
func (l *Ledger) ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error {
	return l.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, decisionStatusApproved, "approve")
}

// RejectPendingDecision transitions a pending proposal to 'rejected' and
// appends a hash-chained 'rejected' event to decision_audit_log.
func (l *Ledger) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return l.transitionPendingDecision(decisionID, reviewer, reason, atUnix, decisionStatusRejected, "reject")
}

func (l *Ledger) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus, verb string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	note = strings.TrimSpace(note)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("sqlite.%s: decision_id and reviewer are required", targetStatus)
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := l.db.Begin()
	if err != nil {
		return fmt.Errorf("begin %s decision tx: %w", verb, err)
	}
	defer func() { _ = tx.Rollback() }()

	p, err := loadProposalTx(tx, decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusPending {
		return fmt.Errorf("%w: cannot %s decision in status %q", spi.ErrInvalidTransition, verb, p.Status)
	}
	if err := updatePendingStatusTx(tx, decisionID, decisionStatusPending, targetStatus, reviewer, note, atUnix); err != nil {
		return err
	}
	if err := AppendAuditLogTx(tx, decisionID, targetStatus, reviewer, note, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s decision %q: %w", verb, decisionID, err)
	}
	return nil
}

// PromoteDecision transitions a pending decision to 'approved', upserts the
// promoted chunk with its FTS row and symbol links, supersedes
// promotion.SupersedesChunkID, and appends an 'approved' audit entry in one
// transaction.
func (l *Ledger) PromoteDecision(ctx context.Context, decisionID, reviewer, reviewNote string, atUnix int64, promotion spi.DecisionPromotion) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	reviewNote = strings.TrimSpace(reviewNote)
	if decisionID == "" || reviewer == "" {
		return errors.New("sqlite.PromoteDecision: decision_id and reviewer are required")
	}
	chunk := promotion.Chunk
	if chunk.ChunkID == "" {
		return errors.New("sqlite.PromoteDecision: promotion chunk_id is required")
	}
	if l.upsertChunk == nil {
		return errors.New("sqlite.PromoteDecision: ledger has no chunk upserter")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin approve tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := updatePendingStatusTx(tx, decisionID, decisionStatusPending, decisionStatusApproved, reviewer, reviewNote, atUnix); err != nil {
		return err
	}
	var contentSHA256 string
	if err := tx.QueryRowContext(ctx, `SELECT content_sha256 FROM pending_decisions WHERE decision_id = ?`, decisionID).Scan(&contentSHA256); err != nil {
		return fmt.Errorf("load content_sha256 for %q: %w", decisionID, err)
	}

	if err := l.upsertChunk(ctx, tx, chunk); err != nil {
		return err
	}
	for _, l := range promotion.Links {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO chunk_symbol_links
			(chunk_id, symbol_id, role, weight, provenance) VALUES (?, ?, ?, ?, ?)`,
			l.ChunkID, l.SymbolID, l.Role, l.Weight, l.Provenance,
		); err != nil {
			return fmt.Errorf("insert chunk_symbol_link %q/%q/%q: %w", l.ChunkID, l.SymbolID, l.Role, err)
		}
	}
	if old := strings.TrimSpace(promotion.SupersedesChunkID); old != "" {
		if err := supersedePromotionTargetTx(ctx, tx, old, chunk.ChunkID, atUnix); err != nil {
			return err
		}
	}

	if err := AppendAuditLogTx(tx, decisionID, decisionStatusApproved, reviewer, reviewNote, contentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit approval: %w", err)
	}
	return nil
}

func supersedePromotionTargetTx(ctx context.Context, tx *sql.Tx, oldChunkID, newChunkID string, atUnix int64) error {
	if oldChunkID == newChunkID {
		return fmt.Errorf("supersede chunk %q: cannot supersede self", oldChunkID)
	}
	var (
		sourceKind   string
		validUntil   sql.NullInt64
		supersededBy string
		authorType   string
		driftStatus  string
	)
	err := tx.QueryRowContext(ctx, `SELECT source_kind, valid_until, COALESCE(superseded_by, ''), author_type, drift_status
		FROM vector_chunks WHERE chunk_id = ?`, oldChunkID).Scan(
		&sourceKind, &validUntil, &supersededBy, &authorType, &driftStatus,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect supersedes target %q: %w", oldChunkID, err)
	}
	if validUntil.Valid || supersededBy != "" || driftStatus == "superseded" {
		return fmt.Errorf("supersede chunk %q: target is already superseded", oldChunkID)
	}
	if driftStatus == "quarantined_untrusted" || authorType == "quarantined_untrusted" {
		return fmt.Errorf("supersede chunk %q: target is quarantined", oldChunkID)
	}
	if isProtectedPromotionSupersedeTarget(oldChunkID, sourceKind) {
		return fmt.Errorf("supersede chunk %q: target source_kind %q is protected", oldChunkID, sourceKind)
	}
	res, err := tx.ExecContext(ctx, `UPDATE vector_chunks
		SET valid_until = ?, superseded_by = ?, drift_status = 'superseded'
		WHERE chunk_id = ?
		  AND valid_until IS NULL
		  AND (superseded_by IS NULL OR superseded_by = '')
		  AND drift_status <> 'quarantined_untrusted'
		  AND author_type <> 'quarantined_untrusted'`,
		atUnix, newChunkID, oldChunkID,
	)
	if err != nil {
		return fmt.Errorf("supersede chunk %q: %w", oldChunkID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected superseding chunk %q: %w", oldChunkID, err)
	}
	if n != 1 {
		return fmt.Errorf("supersede chunk %q: concurrent state change", oldChunkID)
	}
	return nil
}

func isProtectedPromotionSupersedeTarget(chunkID, sourceKind string) bool {
	switch strings.ToLower(strings.TrimSpace(sourceKind)) {
	case "policy", "code", "commit", "summary":
		return true
	}
	low := strings.ToLower(strings.TrimSpace(chunkID))
	for _, prefix := range []string{"policy:", "code:", "commit:", "system:", "domain:", "quar:"} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// RevokeDecision transitions an approved decision to 'revoked' and appends a
// 'revoked' audit entry in one transaction. When demoteChunkID is non-empty the
// same transaction restores chunks it superseded and deletes it with its FTS
// row and symbol links.
func (l *Ledger) RevokeDecision(ctx context.Context, decisionID, actor, reason string, atUnix int64, demoteChunkID string) error {
	decisionID = strings.TrimSpace(decisionID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || actor == "" {
		return errors.New("sqlite.RevokeDecision: decision_id and actor are required")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin revoke tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	p, err := loadProposalTx(tx, decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusApproved {
		return fmt.Errorf("%w: cannot revoke decision in status %q", spi.ErrInvalidTransition, p.Status)
	}
	if err := updatePendingStatusTx(tx, decisionID, decisionStatusApproved, decisionStatusRevoked, actor, reason, atUnix); err != nil {
		return err
	}

	if chunkID := strings.TrimSpace(demoteChunkID); chunkID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE vector_chunks
			SET valid_until = NULL, superseded_by = NULL, drift_status = 'fresh'
			WHERE superseded_by = ?`, chunkID); err != nil {
			return fmt.Errorf("restore superseded chunks for %q: %w", chunkID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_chunks_fts WHERE chunk_id = ?`, chunkID); err != nil {
			return fmt.Errorf("delete vector_chunks_fts %q: %w", chunkID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_symbol_links WHERE chunk_id = ?`, chunkID); err != nil {
			return fmt.Errorf("delete chunk_symbol_links %q: %w", chunkID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_chunks WHERE chunk_id = ?`, chunkID); err != nil {
			return fmt.Errorf("delete vector_chunk %q: %w", chunkID, err)
		}
	}

	if err := AppendAuditLogTx(tx, decisionID, decisionStatusRevoked, actor, reason, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit revoke: %w", err)
	}
	return nil
}

// AppendAuditEvent appends one standalone hash-chained decision_audit_log entry.
func (l *Ledger) AppendAuditEvent(ctx context.Context, entry spi.GovernanceAuditEntry) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit event tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := AppendAuditLogTx(tx, entry.DecisionID, entry.Action, entry.Actor, entry.Reason, entry.ContentSHA256, entry.CreatedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit event (%s): %w", entry.Action, err)
	}
	return nil
}

// loadProposalTx reads decisionID inside tx, wrapping spi.ErrDecisionNotFound
// when the row is missing.
func loadProposalTx(tx *sql.Tx, decisionID string) (spi.GovernanceProposal, error) {
	p, err := queryGovernanceProposal(tx, decisionID)
	if errors.Is(err, sql.ErrNoRows) {
		return p, fmt.Errorf("%w: %s", spi.ErrDecisionNotFound, decisionID)
	}
	if err != nil {
		return p, fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	return p, nil
}

// updatePendingStatusTx moves decisionID from fromStatus to toStatus, wrapping
// spi.ErrInvalidTransition when no row is in fromStatus any longer.
func updatePendingStatusTx(tx *sql.Tx, decisionID, fromStatus, toStatus, reviewer, note string, atUnix int64) error {
	res, err := tx.Exec(`UPDATE pending_decisions
		SET status = ?, reviewed_at = ?, reviewer = ?, review_note = ?
		WHERE decision_id = ? AND status = ?`,
		toStatus, atUnix, reviewer, note, decisionID, fromStatus,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions %s: %w", toStatus, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected updating %q: %w", decisionID, err)
	}
	if n != 1 {
		return fmt.Errorf("%w: decision %q is no longer %s", spi.ErrInvalidTransition, decisionID, fromStatus)
	}
	return nil
}

// ListAuditLog returns decision_audit_log entries (optionally filtered by
// decisionID), ordered newest first.
func (l *Ledger) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	decisionID = strings.TrimSpace(decisionID)
	if limit <= 0 {
		limit = 100
	}

	var (
		rows *sql.Rows
		err  error
	)
	if decisionID != "" {
		rows, err = l.db.Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at,
			prev_hash, entry_hash, payload_sha256
			FROM decision_audit_log WHERE decision_id = ?
			ORDER BY created_at DESC, audit_id DESC LIMIT ?`, decisionID, limit)
	} else {
		rows, err = l.db.Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at,
			prev_hash, entry_hash, payload_sha256
			FROM decision_audit_log
			ORDER BY created_at DESC, audit_id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list decision_audit_log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []spi.GovernanceAuditEntry
	for rows.Next() {
		var e spi.GovernanceAuditEntry
		if err := rows.Scan(
			&e.AuditID, &e.DecisionID, &e.Action, &e.Actor, &e.Reason, &e.ContentSHA256, &e.CreatedAt,
			&e.PrevHash, &e.EntryHash, &e.PayloadSHA256,
		); err != nil {
			return nil, fmt.Errorf("scan decision_audit_log: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate decision_audit_log: %w", err)
	}
	return out, nil
}

// VerifyAuditChain walks decision_audit_log in insertion order and verifies
// the SHA-256 hash chain (prev_hash, payload_sha256, entry_hash). Leading
// legacy rows without hash fields prior to the first chained entry are skipped.
func (l *Ledger) VerifyAuditChain() error {
	rows, err := l.db.Query(`SELECT
		audit_id, decision_id, action, actor, reason, content_sha256, created_at,
		prev_hash, entry_hash, payload_sha256
		FROM decision_audit_log
		ORDER BY audit_id ASC`)
	if err != nil {
		return fmt.Errorf("query decision_audit_log for chain verification: %w", err)
	}
	defer func() { _ = rows.Close() }()

	expectedPrev := spi.AuditGenesisHash
	seenHashed := false
	for rows.Next() {
		var e spi.GovernanceAuditEntry
		if err := rows.Scan(
			&e.AuditID, &e.DecisionID, &e.Action, &e.Actor, &e.Reason, &e.ContentSHA256, &e.CreatedAt,
			&e.PrevHash, &e.EntryHash, &e.PayloadSHA256,
		); err != nil {
			return fmt.Errorf("scan decision_audit_log row: %w", err)
		}
		if !seenHashed && e.EntryHash == "" && e.PrevHash == "" && e.PayloadSHA256 == "" {
			continue
		}
		seenHashed = true
		if e.PrevHash != expectedPrev {
			return fmt.Errorf("governance: audit chain broken at audit_id %d: prev_hash %q != expected %q",
				e.AuditID, e.PrevHash, expectedPrev)
		}
		if e.PayloadSHA256 != spi.AuditPayloadSHA256(e.Reason, e.ContentSHA256) {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d: payload_sha256 mismatch", e.AuditID)
		}
		if e.EntryHash != spi.AuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256) {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: entry_hash mismatch", e.AuditID)
		}
		expectedPrev = e.EntryHash
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate decision_audit_log for chain verification: %w", err)
	}
	return nil
}

// AppendAuditLogTx appends one hash-chained decision_audit_log row inside tx,
// chaining it to the latest entry.
func AppendAuditLogTx(tx *sql.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	var prevHash string
	err := tx.QueryRow(`SELECT entry_hash FROM decision_audit_log ORDER BY audit_id DESC LIMIT 1`).Scan(&prevHash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && prevHash == "") {
		prevHash = spi.AuditGenesisHash
	} else if err != nil {
		return fmt.Errorf("read latest decision_audit_log entry_hash: %w", err)
	}

	payloadSHA := spi.AuditPayloadSHA256(reason, contentSHA256)
	entryHash := spi.AuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)

	if _, err := tx.Exec(`INSERT INTO decision_audit_log (
		decision_id, action, actor, reason, content_sha256, created_at,
		prev_hash, entry_hash, payload_sha256
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		decisionID, action, actor, reason, contentSHA256, atUnix,
		prevHash, entryHash, payloadSHA,
	); err != nil {
		return fmt.Errorf("insert decision_audit_log (%s): %w", action, err)
	}
	return nil
}

func queryGovernanceProposal(q interface{ QueryRow(string, ...any) *sql.Row }, decisionID string) (spi.GovernanceProposal, error) {
	row := q.QueryRow(`SELECT `+pendingDecisionSelectCols+`
		FROM pending_decisions WHERE decision_id = ? LIMIT 1`, decisionID)
	return scanGovernanceProposal(row)
}

func scanGovernanceProposal(sc rowScanner) (spi.GovernanceProposal, error) {
	var p spi.GovernanceProposal
	var reviewedAt sql.NullInt64
	if err := sc.Scan(
		&p.DecisionID, &p.Title, &p.BodyText, &p.RationaleSlot, &p.SymbolIDsJSON,
		&p.SupersedesChunkID, &p.SourcePath, &p.CommitSHA, &p.Proposer, &p.Status,
		&p.ConflictWarningsJSON, &p.ContentSHA256, &p.CreatedAt, &reviewedAt, &p.Reviewer, &p.ReviewNote,
	); err != nil {
		return p, err
	}
	if reviewedAt.Valid {
		v := reviewedAt.Int64
		p.ReviewedAt = &v
	}
	return p, nil
}
