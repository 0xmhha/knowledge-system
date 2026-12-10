package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Compile-time port contract assertions.
var (
	_ spi.GraphStore      = (*Store)(nil)
	_ spi.VectorStore     = (*Store)(nil)
	_ spi.GovernanceStore = (*Store)(nil)
	_ spi.OntologyStore   = (*Store)(nil)
	_ spi.GraphStore      = (*graphPort)(nil)
	_ spi.VectorStore     = (*vectorPort)(nil)
	_ spi.GovernanceStore = (*governancePort)(nil)
	_ spi.OntologyStore   = (*ontologyPort)(nil)
)

// Graph returns a narrow spi.GraphStore view over s whose Close() is a safe
// no-op so callers sharing one Store handle can close views independently while
// Store.Close() owns the underlying database connection.
func (s *Store) Graph() spi.GraphStore {
	return &graphPort{Store: s}
}

// Vector returns a narrow spi.VectorStore view over s whose Close() is a safe
// no-op while Store.Close() owns the underlying database connection.
func (s *Store) Vector() spi.VectorStore {
	return &vectorPort{Store: s}
}

// Governance returns a narrow spi.GovernanceStore view over s whose Close() is a
// safe no-op while Store.Close() owns the underlying database connection.
func (s *Store) Governance() spi.GovernanceStore {
	return &governancePort{Store: s}
}

// Ontology returns a narrow spi.OntologyStore view over s whose Close() is a
// safe no-op while Store.Close() owns the underlying database connection.
func (s *Store) Ontology() spi.OntologyStore {
	return &ontologyPort{Store: s}
}

type graphPort struct{ *Store }

func (p *graphPort) Close() error { return nil }

type vectorPort struct{ *Store }

func (p *vectorPort) Close() error { return nil }

type governancePort struct{ *Store }

func (p *governancePort) Close() error { return nil }

type ontologyPort struct{ *Store }

func (p *ontologyPort) Close() error { return nil }

// ---------------------------------------------------------------------------
// GovernanceStore Implementation (pending_decisions & decision_audit_log)
// ---------------------------------------------------------------------------

// ProposeDecision inserts a quarantined governance proposal into pending_decisions
// and appends a hash-chained 'staged' record to decision_audit_log.
func (s *Store) ProposeDecision(proposal spi.GovernanceProposal) error {
	decisionID := strings.TrimSpace(proposal.DecisionID)
	if decisionID == "" {
		return errors.New("sqlite.ProposeDecision: decision_id is required")
	}
	title := strings.TrimSpace(proposal.Title)
	bodyText := strings.TrimSpace(proposal.BodyText)
	if title == "" && bodyText == "" {
		return errors.New("sqlite.ProposeDecision: title or body_text is required")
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

	var reviewedAt sql.NullInt64
	if proposal.ReviewedAt != nil {
		reviewedAt = sql.NullInt64{Int64: *proposal.ReviewedAt, Valid: true}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin propose decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO pending_decisions (
		decision_id, title, body_text, rationale_slot, symbol_ids_json,
		supersedes_chunk_id, source_path, commit_sha, proposer, status,
		conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		decisionID, title, bodyText, proposal.RationaleSlot, symIDsJSON,
		proposal.SupersedesChunkID, proposal.SourcePath, proposal.CommitSHA, proposal.Proposer, status,
		warningsJSON, proposal.ContentSHA256, createdAt, reviewedAt, proposal.Reviewer, proposal.ReviewNote,
	); err != nil {
		return fmt.Errorf("insert pending_decision %q: %w", decisionID, err)
	}

	if err := insertHashedAuditLogTx(tx, decisionID, "staged", proposal.Proposer, "staged", proposal.ContentSHA256, createdAt); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit propose decision %q: %w", decisionID, err)
	}
	return nil
}

// GetPendingDecision fetches a single pending_decisions record by decisionID.
func (s *Store) GetPendingDecision(decisionID string) (spi.GovernanceProposal, bool, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return spi.GovernanceProposal{}, false, nil
	}
	p, err := queryGovernanceProposal(s.db, decisionID)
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
func (s *Store) ListPendingDecisions(status string, limit int) ([]spi.GovernanceProposal, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = "pending"
	}
	if limit <= 0 {
		limit = 100
	}

	var (
		rows *sql.Rows
		err  error
	)
	if status == "all" || status == "*" {
		rows, err = s.db.Query(`SELECT
			decision_id, title, body_text, rationale_slot, symbol_ids_json,
			supersedes_chunk_id, source_path, commit_sha, proposer, status,
			conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
			FROM pending_decisions
			ORDER BY created_at DESC, decision_id ASC LIMIT ?`, limit)
	} else {
		rows, err = s.db.Query(`SELECT
			decision_id, title, body_text, rationale_slot, symbol_ids_json,
			supersedes_chunk_id, source_path, commit_sha, proposer, status,
			conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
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
func (s *Store) ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, "approved")
}

// RejectPendingDecision transitions a pending proposal to 'rejected' and
// appends a hash-chained 'rejected' event to decision_audit_log.
func (s *Store) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reason, atUnix, "rejected")
}

func (s *Store) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	note = strings.TrimSpace(note)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("sqlite.%s: decision_id and reviewer are required", targetStatus)
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin %s decision tx: %w", targetStatus, err)
	}
	defer func() { _ = tx.Rollback() }()

	p, err := queryGovernanceProposal(tx, decisionID)
	if err != nil {
		return fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if p.Status != "pending" {
		return fmt.Errorf("cannot %s decision %q in status %q", targetStatus, decisionID, p.Status)
	}

	res, err := tx.Exec(`UPDATE pending_decisions
		SET status = ?, reviewed_at = ?, reviewer = ?, review_note = ?
		WHERE decision_id = ? AND status = 'pending'`,
		targetStatus, atUnix, reviewer, note, decisionID,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions %s: %w", targetStatus, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected updating %q: %w", decisionID, err)
	}
	if n != 1 {
		return fmt.Errorf("decision %q is no longer pending", decisionID)
	}
	if err := insertHashedAuditLogTx(tx, decisionID, targetStatus, reviewer, note, p.ContentSHA256, atUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s decision %q: %w", targetStatus, decisionID, err)
	}
	return nil
}

// ListAuditLog returns decision_audit_log entries (optionally filtered by
// decisionID), ordered newest first.
func (s *Store) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	decisionID = strings.TrimSpace(decisionID)
	if limit <= 0 {
		limit = 100
	}

	var (
		rows *sql.Rows
		err  error
	)
	if decisionID != "" {
		rows, err = s.db.Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at,
			prev_hash, entry_hash, payload_sha256
			FROM decision_audit_log WHERE decision_id = ?
			ORDER BY created_at DESC, audit_id DESC LIMIT ?`, decisionID, limit)
	} else {
		rows, err = s.db.Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at,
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
func (s *Store) VerifyAuditChain() error {
	rows, err := s.db.Query(`SELECT
		audit_id, decision_id, action, actor, reason, content_sha256, created_at,
		prev_hash, entry_hash, payload_sha256
		FROM decision_audit_log
		ORDER BY audit_id ASC`)
	if err != nil {
		return fmt.Errorf("query decision_audit_log for chain verification: %w", err)
	}
	defer func() { _ = rows.Close() }()

	expectedPrev := "genesis"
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
		wantPayload := computeAuditPayloadSHA256(e.Reason, e.ContentSHA256)
		if e.PayloadSHA256 != wantPayload {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d: payload_sha256 mismatch", e.AuditID)
		}
		wantEntry := computeAuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256)
		if e.EntryHash != wantEntry {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: entry_hash mismatch", e.AuditID)
		}
		expectedPrev = e.EntryHash
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate decision_audit_log for chain verification: %w", err)
	}
	return nil
}

type auditPayload struct {
	Reason        string `json:"reason"`
	ContentSHA256 string `json:"content_sha256"`
}

func insertHashedAuditLogTx(tx *sql.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	var prevHash string
	err := tx.QueryRow(`SELECT entry_hash FROM decision_audit_log ORDER BY audit_id DESC LIMIT 1`).Scan(&prevHash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && prevHash == "") {
		prevHash = "genesis"
	} else if err != nil {
		return fmt.Errorf("read latest decision_audit_log entry_hash: %w", err)
	}

	payloadSHA := computeAuditPayloadSHA256(reason, contentSHA256)
	entryHash := computeAuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)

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

func computeAuditPayloadSHA256(reason, contentSHA256 string) string {
	detailsJSON, _ := json.Marshal(auditPayload{
		Reason:        reason,
		ContentSHA256: contentSHA256,
	})
	sum := sha256.Sum256(detailsJSON)
	return hex.EncodeToString(sum[:])
}

func computeAuditEntryHash(prevHash, decisionID, action, actor string, atUnix int64, payloadSHA256 string) string {
	raw := prevHash + "|" + decisionID + "|" + action + "|" + actor + "|" + strconv.FormatInt(atUnix, 10) + "|" + payloadSHA256
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func queryGovernanceProposal(q interface{ QueryRow(string, ...any) *sql.Row }, decisionID string) (spi.GovernanceProposal, error) {
	row := q.QueryRow(`SELECT
		decision_id, title, body_text, rationale_slot, symbol_ids_json,
		supersedes_chunk_id, source_path, commit_sha, proposer, status,
		conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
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
