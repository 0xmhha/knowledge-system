package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/jackc/pgx/v5"
)

func (s *Store) ProposeDecision(proposal spi.GovernanceProposal) error {
	decisionID := strings.TrimSpace(proposal.DecisionID)
	if decisionID == "" {
		return errors.New("postgres.ProposeDecision: decision_id is required")
	}
	title := strings.TrimSpace(proposal.Title)
	bodyText := strings.TrimSpace(proposal.BodyText)
	if title == "" && bodyText == "" {
		return errors.New("postgres.ProposeDecision: title or body_text is required")
	}
	if bodyText == "" {
		bodyText = title
	}
	status := strings.ToLower(strings.TrimSpace(proposal.Status))
	if status == "" {
		status = "pending"
	}
	symIDsJSON := strings.TrimSpace(proposal.SymbolIDsJSON)
	if symIDsJSON == "" {
		symIDsJSON = "[]"
	}
	warningsJSON := strings.TrimSpace(proposal.ConflictWarningsJSON)
	if warningsJSON == "" {
		warningsJSON = "[]"
	}
	createdAt := proposal.CreatedAt
	if createdAt <= 0 {
		createdAt = time.Now().UTC().Unix()
	}

	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	if _, err := tx.Exec(s.ctx,
		`INSERT INTO pending_decisions (
			decision_id, title, body_text, rationale_slot, symbol_ids_json,
			supersedes_chunk_id, source_path, commit_sha, proposer, status,
			conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		decisionID, title, bodyText, proposal.RationaleSlot, symIDsJSON,
		proposal.SupersedesChunkID, proposal.SourcePath, proposal.CommitSHA, proposal.Proposer, status,
		warningsJSON, proposal.ContentSHA256, createdAt, proposal.ReviewedAt, proposal.Reviewer, proposal.ReviewNote,
	); err != nil {
		return fmt.Errorf("insert pending_decision %q: %w", decisionID, err)
	}
	if err := s.insertHashedAuditLogTx(tx, decisionID, "staged", proposal.Proposer, "staged", proposal.ContentSHA256, createdAt); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetPendingDecision(decisionID string) (spi.GovernanceProposal, bool, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return spi.GovernanceProposal{}, false, nil
	}
	row := s.pool.QueryRow(s.ctx,
		`SELECT decision_id, title, body_text, rationale_slot, symbol_ids_json,
		        supersedes_chunk_id, source_path, commit_sha, proposer, status,
		        conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
		 FROM pending_decisions WHERE decision_id = $1 LIMIT 1`, decisionID,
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

func (s *Store) ListPendingDecisions(status string, limit int) ([]spi.GovernanceProposal, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = "pending"
	}
	limit = normLimit(limit, 100)

	var (
		rows pgx.Rows
		err  error
	)
	if status == "all" || status == "*" {
		rows, err = s.pool.Query(s.ctx,
			`SELECT decision_id, title, body_text, rationale_slot, symbol_ids_json,
			        supersedes_chunk_id, source_path, commit_sha, proposer, status,
			        conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
			 FROM pending_decisions ORDER BY created_at DESC, decision_id ASC LIMIT $1`, limit,
		)
	} else {
		rows, err = s.pool.Query(s.ctx,
			`SELECT decision_id, title, body_text, rationale_slot, symbol_ids_json,
			        supersedes_chunk_id, source_path, commit_sha, proposer, status,
			        conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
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

func (s *Store) ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, "approved")
}

func (s *Store) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reason, atUnix, "rejected")
}

func (s *Store) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus string) error {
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

	row := tx.QueryRow(s.ctx,
		`SELECT decision_id, title, body_text, rationale_slot, symbol_ids_json,
		        supersedes_chunk_id, source_path, commit_sha, proposer, status,
		        conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
		 FROM pending_decisions WHERE decision_id = $1 FOR UPDATE`, decisionID,
	)
	p, err := scanProposal(row)
	if err != nil {
		return fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if p.Status != "pending" {
		return fmt.Errorf("cannot %s decision %q in status %q", targetStatus, decisionID, p.Status)
	}

	tag, err := tx.Exec(s.ctx,
		`UPDATE pending_decisions SET status = $1, reviewed_at = $2, reviewer = $3, review_note = $4
		 WHERE decision_id = $5 AND status = 'pending'`,
		targetStatus, atUnix, reviewer, note, decisionID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("decision %q is no longer pending", decisionID)
	}
	if err := s.insertHashedAuditLogTx(tx, decisionID, targetStatus, reviewer, note, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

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

func (s *Store) VerifyAuditChain() error {
	rows, err := s.pool.Query(s.ctx,
		`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256
		 FROM decision_audit_log ORDER BY audit_id ASC`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	expectedPrev := "genesis"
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
		if e.PayloadSHA256 != computeAuditPayloadSHA256(e.Reason, e.ContentSHA256) {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d", e.AuditID)
		}
		if e.EntryHash != computeAuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256) {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d", e.AuditID)
		}
		expectedPrev = e.EntryHash
	}
	return rows.Err()
}

func (s *Store) insertHashedAuditLogTx(tx pgx.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	var prevHash string
	err := tx.QueryRow(s.ctx, `SELECT entry_hash FROM decision_audit_log ORDER BY audit_id DESC LIMIT 1`).Scan(&prevHash)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && prevHash == "") {
		prevHash = "genesis"
	} else if err != nil {
		return err
	}

	payloadSHA := computeAuditPayloadSHA256(reason, contentSHA256)
	entryHash := computeAuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)
	_, err = tx.Exec(s.ctx,
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, content_sha256, created_at, prev_hash, entry_hash, payload_sha256)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		decisionID, action, actor, reason, contentSHA256, atUnix, prevHash, entryHash, payloadSHA,
	)
	return err
}

type auditPayload struct {
	Reason        string `json:"reason"`
	ContentSHA256 string `json:"content_sha256"`
}

func computeAuditPayloadSHA256(reason, contentSHA256 string) string {
	b, _ := json.Marshal(auditPayload{Reason: reason, ContentSHA256: contentSHA256})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func computeAuditEntryHash(prevHash, decisionID, action, actor string, atUnix int64, payloadSHA256 string) string {
	raw := prevHash + "|" + decisionID + "|" + action + "|" + actor + "|" + strconv.FormatInt(atUnix, 10) + "|" + payloadSHA256
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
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
