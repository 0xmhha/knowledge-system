package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
	"github.com/jackc/pgx/v5"
)

// Decision lifecycle statuses and audit actions mirrored from pkg/store/sqlite.
const (
	decisionStatusPending  = "pending"
	decisionStatusApproved = "approved"
	decisionStatusRejected = "rejected"
	decisionStatusRevoked  = "revoked"

	auditActionStaged = "staged"
	auditReasonStaged = "staged"
)

const pendingDecisionSelectCols = `decision_id, title, body_text, rationale_slot, symbol_ids_json,
	supersedes_chunk_id, source_path, commit_sha, proposer, status,
	conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note`

// ProposeDecision inserts proposal with a 'staged' audit entry and no admission checks.
func (s *Store) ProposeDecision(proposal spi.GovernanceProposal) error {
	return s.StageDecision(s.ctx, proposal,
		spi.GovernanceAuditNote{Action: auditActionStaged, Reason: auditReasonStaged}, nil)
}

// StageDecision inserts proposal and one hash-chained audit entry in a single
// transaction. When admit is non-nil the transaction locks pending_decisions
// against concurrent stagers, reads the pending-queue counts, and aborts with
// admit's error unchanged.
func (s *Store) StageDecision(ctx context.Context, proposal spi.GovernanceProposal, note spi.GovernanceAuditNote, admit spi.StageAdmission) error {
	p, err := normalizeProposal(proposal)
	if err != nil {
		return err
	}
	action := strings.TrimSpace(note.Action)
	if action == "" {
		return errors.New("postgres.StageDecision: audit action is required")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin stage decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if admit != nil {
		// SHARE ROW EXCLUSIVE conflicts with itself and with plain inserts, so
		// the counts below stay valid until this transaction commits.
		if _, err := tx.Exec(ctx, `LOCK TABLE pending_decisions IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fmt.Errorf("lock pending_decisions: %w", err)
		}
		var c spi.PendingDecisionCounts
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*),
			        COUNT(*) FILTER (WHERE content_sha256 = $1),
			        COUNT(*) FILTER (WHERE proposer = $2)
			 FROM pending_decisions WHERE status = 'pending'`,
			p.ContentSHA256, p.Proposer,
		).Scan(&c.Total, &c.SameContent, &c.SameProposer); err != nil {
			return fmt.Errorf("gate 4 count pending decisions: %w", err)
		}
		if err := admit(c); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO pending_decisions (`+pendingDecisionSelectCols+`)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		p.DecisionID, p.Title, p.BodyText, p.RationaleSlot, p.SymbolIDsJSON,
		p.SupersedesChunkID, p.SourcePath, p.CommitSHA, p.Proposer, p.Status,
		p.ConflictWarningsJSON, p.ContentSHA256, p.CreatedAt, p.ReviewedAt, p.Reviewer, p.ReviewNote,
	); err != nil {
		return fmt.Errorf("insert pending_decision %q: %w", p.DecisionID, err)
	}
	if err := insertHashedAuditLogTx(ctx, tx, p.DecisionID, action, p.Proposer, note.Reason, p.ContentSHA256, p.CreatedAt); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit staged decision %q: %w", p.DecisionID, err)
	}
	return nil
}

func normalizeProposal(proposal spi.GovernanceProposal) (spi.GovernanceProposal, error) {
	p := proposal
	p.DecisionID = strings.TrimSpace(p.DecisionID)
	if p.DecisionID == "" {
		return p, errors.New("postgres.StageDecision: decision_id is required")
	}
	p.Title = strings.TrimSpace(p.Title)
	p.BodyText = strings.TrimSpace(p.BodyText)
	if p.Title == "" && p.BodyText == "" {
		return p, errors.New("postgres.StageDecision: title or body_text is required")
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

// GetPendingDecision fetches a single pending_decisions record by decisionID.
func (s *Store) GetPendingDecision(decisionID string) (spi.GovernanceProposal, bool, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return spi.GovernanceProposal{}, false, nil
	}
	row := s.pool.QueryRow(s.ctx,
		`SELECT `+pendingDecisionSelectCols+` FROM pending_decisions WHERE decision_id = $1 LIMIT 1`, decisionID,
	)
	p, err := scanProposal(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return spi.GovernanceProposal{}, false, nil
	}
	if err != nil {
		return spi.GovernanceProposal{}, false, err
	}
	return p, true, nil
}

// ListPendingDecisions returns proposals filtered by status (default "pending";
// pass "all" or "*" for all statuses), ordered newest first.
func (s *Store) ListPendingDecisions(status string, limit int) ([]spi.GovernanceProposal, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = decisionStatusPending
	}
	limit = normLimit(limit, 100)

	var (
		rows pgx.Rows
		err  error
	)
	if status == "all" || status == "*" {
		rows, err = s.pool.Query(s.ctx,
			`SELECT `+pendingDecisionSelectCols+`
			 FROM pending_decisions ORDER BY created_at DESC, decision_id ASC LIMIT $1`, limit,
		)
	} else {
		rows, err = s.pool.Query(s.ctx,
			`SELECT `+pendingDecisionSelectCols+`
			 FROM pending_decisions WHERE status = $1 ORDER BY created_at DESC, decision_id ASC LIMIT $2`, status, limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.GovernanceProposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ApprovePendingDecision transitions a pending proposal to 'approved' and
// appends a hash-chained 'approved' audit entry.
func (s *Store) ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, decisionStatusApproved, "approve")
}

// RejectPendingDecision transitions a pending proposal to 'rejected' and
// appends a hash-chained 'rejected' audit entry.
func (s *Store) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reason, atUnix, decisionStatusRejected, "reject")
}

func (s *Store) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus, verb string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	note = strings.TrimSpace(note)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("postgres.%s: decision_id and reviewer are required", targetStatus)
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	p, err := lockProposalTx(s.ctx, tx, decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusPending {
		return fmt.Errorf("%w: cannot %s decision in status %q", spi.ErrInvalidTransition, verb, p.Status)
	}
	if err := updatePendingStatusTx(s.ctx, tx, decisionID, decisionStatusPending, targetStatus, reviewer, note, atUnix); err != nil {
		return err
	}
	if err := insertHashedAuditLogTx(s.ctx, tx, decisionID, targetStatus, reviewer, note, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

// PromoteDecision transitions a pending decision to 'approved', upserts the
// promoted chunk and symbol links, supersedes promotion.SupersedesChunkID, and
// appends an 'approved' audit entry in one transaction. The full-text vector is
// a generated column, so it follows the chunk row.
func (s *Store) PromoteDecision(ctx context.Context, decisionID, reviewer, reviewNote string, atUnix int64, promotion spi.DecisionPromotion) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	reviewNote = strings.TrimSpace(reviewNote)
	if decisionID == "" || reviewer == "" {
		return errors.New("postgres.PromoteDecision: decision_id and reviewer are required")
	}
	chunk := promotion.Chunk
	if chunk.ChunkID == "" {
		return errors.New("postgres.PromoteDecision: promotion chunk_id is required")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin approve tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := updatePendingStatusTx(ctx, tx, decisionID, decisionStatusPending, decisionStatusApproved, reviewer, reviewNote, atUnix); err != nil {
		return err
	}
	var contentSHA256 string
	if err := tx.QueryRow(ctx, `SELECT content_sha256 FROM pending_decisions WHERE decision_id = $1`, decisionID).Scan(&contentSHA256); err != nil {
		return fmt.Errorf("load content_sha256 for %q: %w", decisionID, err)
	}
	if err := upsertPromotedChunkTx(ctx, tx, chunk); err != nil {
		return err
	}
	for _, l := range promotion.Links {
		if _, err := tx.Exec(ctx,
			`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role, weight, provenance) VALUES ($1,$2,$3,$4,$5)
			 ON CONFLICT(chunk_id, symbol_id, role) DO UPDATE SET weight = excluded.weight, provenance = excluded.provenance`,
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
	if err := insertHashedAuditLogTx(ctx, tx, decisionID, decisionStatusApproved, reviewer, reviewNote, contentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit approval: %w", err)
	}
	return nil
}

func supersedePromotionTargetTx(ctx context.Context, tx pgx.Tx, oldChunkID, newChunkID string, atUnix int64) error {
	if oldChunkID == newChunkID {
		return fmt.Errorf("supersede chunk %q: cannot supersede self", oldChunkID)
	}
	var (
		sourceKind   string
		validUntil   *int64
		supersededBy string
		authorType   string
		driftStatus  string
	)
	err := tx.QueryRow(ctx,
		`SELECT source_kind, valid_until, COALESCE(superseded_by, ''), author_type, drift_status
		 FROM vector_chunks WHERE chunk_id = $1 FOR UPDATE`, oldChunkID,
	).Scan(&sourceKind, &validUntil, &supersededBy, &authorType, &driftStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect supersedes target %q: %w", oldChunkID, err)
	}
	if validUntil != nil || supersededBy != "" || driftStatus == "superseded" {
		return fmt.Errorf("supersede chunk %q: target is already superseded", oldChunkID)
	}
	if driftStatus == "quarantined_untrusted" || authorType == "quarantined_untrusted" {
		return fmt.Errorf("supersede chunk %q: target is quarantined", oldChunkID)
	}
	if isProtectedPromotionSupersedeTarget(oldChunkID, sourceKind) {
		return fmt.Errorf("supersede chunk %q: target source_kind %q is protected", oldChunkID, sourceKind)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE vector_chunks SET valid_until = $1, superseded_by = $2, drift_status = 'superseded'
		 WHERE chunk_id = $3
		   AND valid_until IS NULL
		   AND (superseded_by IS NULL OR superseded_by = '')
		   AND drift_status <> 'quarantined_untrusted'
		   AND author_type <> 'quarantined_untrusted'`,
		atUnix, newChunkID, oldChunkID,
	)
	if err != nil {
		return fmt.Errorf("supersede chunk %q: %w", oldChunkID, err)
	}
	if tag.RowsAffected() != 1 {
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

// upsertPromotedChunkTx writes chunk exactly as given (no defaulting).
func upsertPromotedChunkTx(ctx context.Context, tx pgx.Tx, ch model.VectorChunk) error {
	var supBy *string
	if ch.SupersededBy != "" {
		v := ch.SupersededBy
		supBy = &v
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO vector_chunks (
			chunk_id, source_kind, language, title, body_text, verified, created_at,
			embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
			commit_sha, pr_number, valid_from, valid_until, superseded_by, recorded_at,
			author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)
		ON CONFLICT(chunk_id) DO UPDATE SET
			source_kind = excluded.source_kind, language = excluded.language, title = excluded.title,
			body_text = excluded.body_text, verified = excluded.verified, created_at = excluded.created_at,
			embed_model = excluded.embed_model, dims = excluded.dims, vec_f32 = excluded.vec_f32,
			context_prefix = excluded.context_prefix, search_tokens = excluded.search_tokens,
			source_path = excluded.source_path, commit_sha = excluded.commit_sha, pr_number = excluded.pr_number,
			valid_from = excluded.valid_from, valid_until = excluded.valid_until, superseded_by = excluded.superseded_by,
			recorded_at = excluded.recorded_at, author_type = excluded.author_type, rationale_slot = excluded.rationale_slot,
			linked_code_hash = excluded.linked_code_hash, drift_status = excluded.drift_status,
			vec_int8 = excluded.vec_int8, vec_scale = excluded.vec_scale`,
		ch.ChunkID, ch.SourceKind, ch.Language, ch.Title, ch.BodyText, ch.Verified, ch.CreatedAt,
		ch.EmbedModel, ch.Dims, vector.EncodeFloat32s(ch.VecF32), ch.ContextPrefix, ch.SearchTokens, ch.SourcePath,
		ch.CommitSHA, ch.PRNumber, ch.ValidFrom, ch.ValidUntil, supBy, ch.RecordedAt,
		ch.AuthorType, ch.RationaleSlot, ch.LinkedCodeHash, ch.DriftStatus, vector.EncodeInt8s(ch.VecInt8), float64(ch.VecScale),
	); err != nil {
		return fmt.Errorf("upsert vector_chunk %q: %w", ch.ChunkID, err)
	}
	return nil
}

// RevokeDecision transitions an approved decision to 'revoked' and appends a
// 'revoked' audit entry in one transaction. When demoteChunkID is non-empty the
// same transaction restores chunks it superseded and deletes it with its links.
func (s *Store) RevokeDecision(ctx context.Context, decisionID, actor, reason string, atUnix int64, demoteChunkID string) error {
	decisionID = strings.TrimSpace(decisionID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || actor == "" {
		return errors.New("postgres.RevokeDecision: decision_id and actor are required")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin revoke tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	p, err := lockProposalTx(ctx, tx, decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusApproved {
		return fmt.Errorf("%w: cannot revoke decision in status %q", spi.ErrInvalidTransition, p.Status)
	}
	if err := updatePendingStatusTx(ctx, tx, decisionID, decisionStatusApproved, decisionStatusRevoked, actor, reason, atUnix); err != nil {
		return err
	}
	if chunkID := strings.TrimSpace(demoteChunkID); chunkID != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE vector_chunks SET valid_until = NULL, superseded_by = NULL, drift_status = 'fresh' WHERE superseded_by = $1`,
			chunkID,
		); err != nil {
			return fmt.Errorf("restore superseded chunks for %q: %w", chunkID, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM chunk_symbol_links WHERE chunk_id = $1`, chunkID); err != nil {
			return fmt.Errorf("delete chunk_symbol_links %q: %w", chunkID, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM vector_chunks WHERE chunk_id = $1`, chunkID); err != nil {
			return fmt.Errorf("delete vector_chunk %q: %w", chunkID, err)
		}
	}
	if err := insertHashedAuditLogTx(ctx, tx, decisionID, decisionStatusRevoked, actor, reason, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit revoke: %w", err)
	}
	return nil
}

// AppendAuditEvent appends one standalone hash-chained audit entry.
func (s *Store) AppendAuditEvent(ctx context.Context, entry spi.GovernanceAuditEntry) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin audit event tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := insertHashedAuditLogTx(ctx, tx, entry.DecisionID, entry.Action, entry.Actor, entry.Reason, entry.ContentSHA256, entry.CreatedAt); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit audit event (%s): %w", entry.Action, err)
	}
	return nil
}

// lockProposalTx reads and row-locks decisionID, wrapping spi.ErrDecisionNotFound
// when the row is missing.
func lockProposalTx(ctx context.Context, tx pgx.Tx, decisionID string) (spi.GovernanceProposal, error) {
	row := tx.QueryRow(ctx,
		`SELECT `+pendingDecisionSelectCols+` FROM pending_decisions WHERE decision_id = $1 FOR UPDATE`, decisionID,
	)
	p, err := scanProposal(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, fmt.Errorf("%w: %s", spi.ErrDecisionNotFound, decisionID)
	}
	if err != nil {
		return p, fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	return p, nil
}

// updatePendingStatusTx moves decisionID from fromStatus to toStatus, wrapping
// spi.ErrInvalidTransition when no row is in fromStatus any longer.
func updatePendingStatusTx(ctx context.Context, tx pgx.Tx, decisionID, fromStatus, toStatus, reviewer, note string, atUnix int64) error {
	tag, err := tx.Exec(ctx,
		`UPDATE pending_decisions SET status = $1, reviewed_at = $2, reviewer = $3, review_note = $4
		 WHERE decision_id = $5 AND status = $6`,
		toStatus, atUnix, reviewer, note, decisionID, fromStatus,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions %s: %w", toStatus, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: decision %q is no longer %s", spi.ErrInvalidTransition, decisionID, fromStatus)
	}
	return nil
}

// ListAuditLog returns decision_audit_log entries (optionally filtered by
// decisionID), ordered newest first.
func (s *Store) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	decisionID = strings.TrimSpace(decisionID)
	limit = normLimit(limit, 100)
	var (
		rows pgx.Rows
		err  error
	)
	if decisionID != "" {
		rows, err = s.pool.Query(s.ctx,
			`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256
			 FROM decision_audit_log WHERE decision_id = $1 ORDER BY created_at DESC, audit_id DESC LIMIT $2`, decisionID, limit,
		)
	} else {
		rows, err = s.pool.Query(s.ctx,
			`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256
			 FROM decision_audit_log ORDER BY created_at DESC, audit_id DESC LIMIT $1`, limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.GovernanceAuditEntry
	for rows.Next() {
		var e spi.GovernanceAuditEntry
		if err := rows.Scan(&e.AuditID, &e.DecisionID, &e.Action, &e.Actor, &e.Reason, &e.ContentSHA256, &e.CreatedAt, &e.PrevHash, &e.EntryHash, &e.PayloadSHA256); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// VerifyAuditChain walks decision_audit_log in insertion order and verifies the
// SHA-256 hash chain (prev_hash, payload_sha256, entry_hash).
func (s *Store) VerifyAuditChain() error {
	rows, err := s.pool.Query(s.ctx,
		`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256
		 FROM decision_audit_log ORDER BY audit_id ASC`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	expectedPrev := spi.AuditGenesisHash
	seenHashed := false
	for rows.Next() {
		var e spi.GovernanceAuditEntry
		if err := rows.Scan(&e.AuditID, &e.DecisionID, &e.Action, &e.Actor, &e.Reason, &e.ContentSHA256, &e.CreatedAt, &e.PrevHash, &e.EntryHash, &e.PayloadSHA256); err != nil {
			return err
		}
		if !seenHashed && e.EntryHash == "" && e.PrevHash == "" && e.PayloadSHA256 == "" {
			continue
		}
		seenHashed = true
		if e.PrevHash != expectedPrev {
			return fmt.Errorf("governance: audit chain broken at audit_id %d: prev_hash %q != expected %q", e.AuditID, e.PrevHash, expectedPrev)
		}
		if e.PayloadSHA256 != spi.AuditPayloadSHA256(e.Reason, e.ContentSHA256) {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d", e.AuditID)
		}
		if e.EntryHash != spi.AuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256) {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d", e.AuditID)
		}
		expectedPrev = e.EntryHash
	}
	return rows.Err()
}

func insertHashedAuditLogTx(ctx context.Context, tx pgx.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	var prevHash string
	err := tx.QueryRow(ctx, `SELECT entry_hash FROM decision_audit_log ORDER BY audit_id DESC LIMIT 1`).Scan(&prevHash)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && prevHash == "") {
		prevHash = spi.AuditGenesisHash
	} else if err != nil {
		return fmt.Errorf("read latest decision_audit_log entry_hash: %w", err)
	}

	payloadSHA := spi.AuditPayloadSHA256(reason, contentSHA256)
	entryHash := spi.AuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)
	if _, err := tx.Exec(ctx,
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		decisionID, action, actor, reason, contentSHA256, atUnix, prevHash, entryHash, payloadSHA,
	); err != nil {
		return fmt.Errorf("insert decision_audit_log (%s): %w", action, err)
	}
	return nil
}

func scanProposal(sc pgRowScanner) (spi.GovernanceProposal, error) {
	var p spi.GovernanceProposal
	err := sc.Scan(
		&p.DecisionID, &p.Title, &p.BodyText, &p.RationaleSlot, &p.SymbolIDsJSON,
		&p.SupersedesChunkID, &p.SourcePath, &p.CommitSHA, &p.Proposer, &p.Status,
		&p.ConflictWarningsJSON, &p.ContentSHA256, &p.CreatedAt, &p.ReviewedAt, &p.Reviewer, &p.ReviewNote,
	)
	return p, err
}
