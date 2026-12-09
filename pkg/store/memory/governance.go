package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ProposeDecision records a quarantined governance proposal and appends a
// hash-chained 'staged' audit entry.
func (s *Store) ProposeDecision(proposal spi.GovernanceProposal) error {
	decisionID := strings.TrimSpace(proposal.DecisionID)
	if decisionID == "" {
		return errors.New("memory.ProposeDecision: decision_id is required")
	}
	title := strings.TrimSpace(proposal.Title)
	bodyText := strings.TrimSpace(proposal.BodyText)
	if title == "" && bodyText == "" {
		return errors.New("memory.ProposeDecision: title or body_text is required")
	}
	if bodyText == "" {
		bodyText = title
	}
	status := strings.ToLower(strings.TrimSpace(proposal.Status))
	if status == "" {
		status = "pending"
	}
	switch status {
	case "pending", "approved", "rejected", "revoked":
	default:
		return fmt.Errorf("memory.ProposeDecision: invalid status %q", status)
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

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.pendingDecisions[decisionID]; exists {
		return fmt.Errorf("memory.ProposeDecision: duplicate decision_id %q", decisionID)
	}

	stored := proposal
	stored.DecisionID = decisionID
	stored.Title = title
	stored.BodyText = bodyText
	stored.Status = status
	stored.SymbolIDsJSON = symIDsJSON
	stored.ConflictWarningsJSON = warningsJSON
	stored.CreatedAt = createdAt
	if proposal.ReviewedAt != nil {
		v := *proposal.ReviewedAt
		stored.ReviewedAt = &v
	}

	s.pendingDecisions[decisionID] = stored
	s.appendHashedAuditLocked(decisionID, "staged", proposal.Proposer, "staged", proposal.ContentSHA256, createdAt)
	return nil
}

// GetPendingDecision fetches a single governance proposal by decisionID.
func (s *Store) GetPendingDecision(decisionID string) (spi.GovernanceProposal, bool, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return spi.GovernanceProposal{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.pendingDecisions[decisionID]
	if !ok {
		return spi.GovernanceProposal{}, false, nil
	}
	return cloneProposal(p), true, nil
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

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.GovernanceProposal
	for _, p := range s.pendingDecisions {
		if status != "all" && status != "*" && p.Status != status {
			continue
		}
		out = append(out, cloneProposal(p))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].DecisionID < out[j].DecisionID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ApprovePendingDecision transitions a pending proposal to 'approved' and appends
// a hash-chained 'approved' audit event.
func (s *Store) ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, "approved")
}

// RejectPendingDecision transitions a pending proposal to 'rejected' and appends
// a hash-chained 'rejected' audit event.
func (s *Store) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reason, atUnix, "rejected")
}

func (s *Store) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	note = strings.TrimSpace(note)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("memory.%s: decision_id and reviewer are required", targetStatus)
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.pendingDecisions[decisionID]
	if !ok {
		return fmt.Errorf("memory.%s: decision %q not found", targetStatus, decisionID)
	}
	if p.Status != "pending" {
		return fmt.Errorf("cannot %s decision %q in status %q", targetStatus, decisionID, p.Status)
	}

	v := atUnix
	p.Status = targetStatus
	p.ReviewedAt = &v
	p.Reviewer = reviewer
	p.ReviewNote = note
	s.pendingDecisions[decisionID] = p

	s.appendHashedAuditLocked(decisionID, targetStatus, reviewer, note, p.ContentSHA256, atUnix)
	return nil
}

// ListAuditLog returns immutable audit entries (optionally filtered by decisionID),
// ordered newest first.
func (s *Store) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	decisionID = strings.TrimSpace(decisionID)
	if limit <= 0 {
		limit = 100
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.GovernanceAuditEntry
	for _, e := range s.auditLog {
		if decisionID != "" && e.DecisionID != decisionID {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].AuditID > out[j].AuditID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// VerifyAuditChain walks the audit log in insertion order and verifies the
// SHA-256 hash chain (prev_hash, payload_sha256, entry_hash).
func (s *Store) VerifyAuditChain() error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	expectedPrev := "genesis"
	seenHashed := false
	for _, e := range s.auditLog {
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
	return nil
}

type auditPayload struct {
	Reason        string `json:"reason"`
	ContentSHA256 string `json:"content_sha256"`
}

func (s *Store) appendHashedAuditLocked(decisionID, action, actor, reason, contentSHA256 string, atUnix int64) {
	prevHash := "genesis"
	if n := len(s.auditLog); n > 0 && s.auditLog[n-1].EntryHash != "" {
		prevHash = s.auditLog[n-1].EntryHash
	}
	payloadSHA := computeAuditPayloadSHA256(reason, contentSHA256)
	entryHash := computeAuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)

	auditID := int64(len(s.auditLog) + 1)
	s.auditLog = append(s.auditLog, spi.GovernanceAuditEntry{
		AuditID:       auditID,
		DecisionID:    decisionID,
		Action:        action,
		Actor:         actor,
		Reason:        reason,
		ContentSHA256: contentSHA256,
		CreatedAt:     atUnix,
		PrevHash:      prevHash,
		EntryHash:     entryHash,
		PayloadSHA256: payloadSHA,
	})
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

func cloneProposal(p spi.GovernanceProposal) spi.GovernanceProposal {
	cp := p
	if p.ReviewedAt != nil {
		v := *p.ReviewedAt
		cp.ReviewedAt = &v
	}
	return cp
}
