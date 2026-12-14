package memory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Decision lifecycle statuses and audit actions mirrored from pkg/store/sqlite.
const (
	decisionStatusPending  = "pending"
	decisionStatusApproved = "approved"
	decisionStatusRejected = "rejected"
	decisionStatusRevoked  = "revoked"

	auditActionStaged = "staged"
	auditReasonStaged = "staged"

	driftStatusFresh      = "fresh"
	driftStatusSuperseded = "superseded"
)

// ProposeDecision records a quarantined governance proposal and appends a
// hash-chained 'staged' audit entry.
func (s *Store) ProposeDecision(proposal spi.GovernanceProposal) error {
	return s.StageDecision(context.Background(), proposal,
		spi.GovernanceAuditNote{Action: auditActionStaged, Reason: auditReasonStaged}, nil)
}

// StageDecision records proposal and one hash-chained audit entry under a
// single lock. When admit is non-nil it receives the pending-queue counts read
// under that lock, and its error aborts the stage unchanged.
func (s *Store) StageDecision(ctx context.Context, proposal spi.GovernanceProposal, note spi.GovernanceAuditNote, admit spi.StageAdmission) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stored, err := normalizeProposal(proposal)
	if err != nil {
		return err
	}
	action := strings.TrimSpace(note.Action)
	if action == "" {
		return errors.New("memory.StageDecision: audit action is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.pendingDecisions[stored.DecisionID]; exists {
		return fmt.Errorf("memory.StageDecision: duplicate decision_id %q", stored.DecisionID)
	}
	if admit != nil {
		if err := admit(s.countPendingLocked(stored.ContentSHA256, stored.Proposer)); err != nil {
			return err
		}
	}

	s.pendingDecisions[stored.DecisionID] = stored
	s.appendHashedAuditLocked(stored.DecisionID, action, stored.Proposer, note.Reason, stored.ContentSHA256, stored.CreatedAt)
	return nil
}

func normalizeProposal(proposal spi.GovernanceProposal) (spi.GovernanceProposal, error) {
	p := cloneProposal(proposal)
	p.DecisionID = strings.TrimSpace(p.DecisionID)
	if p.DecisionID == "" {
		return p, errors.New("memory.StageDecision: decision_id is required")
	}
	p.Title = strings.TrimSpace(p.Title)
	p.BodyText = strings.TrimSpace(p.BodyText)
	if p.Title == "" && p.BodyText == "" {
		return p, errors.New("memory.StageDecision: title or body_text is required")
	}
	if p.BodyText == "" {
		p.BodyText = p.Title
	}
	p.Status = strings.ToLower(strings.TrimSpace(p.Status))
	if p.Status == "" {
		p.Status = decisionStatusPending
	}
	switch p.Status {
	case decisionStatusPending, decisionStatusApproved, decisionStatusRejected, decisionStatusRevoked:
	default:
		return p, fmt.Errorf("memory.StageDecision: invalid status %q", p.Status)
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

func (s *Store) countPendingLocked(contentSHA256, proposer string) spi.PendingDecisionCounts {
	var c spi.PendingDecisionCounts
	for _, p := range s.pendingDecisions {
		if p.Status != decisionStatusPending {
			continue
		}
		c.Total++
		if p.ContentSHA256 == contentSHA256 {
			c.SameContent++
		}
		if p.Proposer == proposer {
			c.SameProposer++
		}
	}
	return c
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
		status = decisionStatusPending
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
	return s.transitionPendingDecision(decisionID, reviewer, reviewNote, atUnix, decisionStatusApproved, "approve")
}

// RejectPendingDecision transitions a pending proposal to 'rejected' and appends
// a hash-chained 'rejected' audit event.
func (s *Store) RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error {
	return s.transitionPendingDecision(decisionID, reviewer, reason, atUnix, decisionStatusRejected, "reject")
}

func (s *Store) transitionPendingDecision(decisionID, reviewer, note string, atUnix int64, targetStatus, verb string) error {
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

	p, err := s.lookupProposalLocked(decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusPending {
		return fmt.Errorf("%w: cannot %s decision in status %q", spi.ErrInvalidTransition, verb, p.Status)
	}
	s.setStatusLocked(p, targetStatus, reviewer, note, atUnix)
	return nil
}

// PromoteDecision transitions a pending decision to 'approved', stores the
// promoted chunk and links, supersedes promotion.SupersedesChunkID, and appends
// an 'approved' audit entry under a single lock.
func (s *Store) PromoteDecision(ctx context.Context, decisionID, reviewer, reviewNote string, atUnix int64, promotion spi.DecisionPromotion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	reviewNote = strings.TrimSpace(reviewNote)
	if decisionID == "" || reviewer == "" {
		return errors.New("memory.PromoteDecision: decision_id and reviewer are required")
	}
	chunkID := promotion.Chunk.ChunkID
	if chunkID == "" {
		return errors.New("memory.PromoteDecision: promotion chunk_id is required")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.pendingDecisions[decisionID]
	if !ok || p.Status != decisionStatusPending {
		return fmt.Errorf("%w: decision %q is no longer pending", spi.ErrInvalidTransition, decisionID)
	}
	// Validate every link before mutating so a bad link leaves no partial state.
	for _, l := range promotion.Links {
		if _, exists := s.vectorChunks[l.ChunkID]; !exists && l.ChunkID != chunkID {
			return fmt.Errorf("insert chunk_symbol_link %q/%q/%q: chunk not found", l.ChunkID, l.SymbolID, l.Role)
		}
	}

	s.insertVectorChunksLocked([]model.VectorChunk{promotion.Chunk})
	if err := s.insertChunkSymbolLinksLocked(promotion.Links); err != nil {
		return err
	}
	if old := strings.TrimSpace(promotion.SupersedesChunkID); old != "" {
		if ch, exists := s.vectorChunks[old]; exists {
			until := atUnix
			ch.ValidUntil = &until
			ch.SupersededBy = chunkID
			ch.DriftStatus = driftStatusSuperseded
			s.vectorChunks[old] = ch
		}
	}
	s.setStatusLocked(p, decisionStatusApproved, reviewer, reviewNote, atUnix)
	return nil
}

// RevokeDecision transitions an approved decision to 'revoked' and appends a
// 'revoked' audit entry under a single lock. When demoteChunkID is non-empty it
// also restores chunks demoteChunkID superseded and deletes it with its links.
func (s *Store) RevokeDecision(ctx context.Context, decisionID, actor, reason string, atUnix int64, demoteChunkID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	decisionID = strings.TrimSpace(decisionID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || actor == "" {
		return errors.New("memory.RevokeDecision: decision_id and actor are required")
	}
	if atUnix <= 0 {
		atUnix = time.Now().UTC().Unix()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, err := s.lookupProposalLocked(decisionID)
	if err != nil {
		return err
	}
	if p.Status != decisionStatusApproved {
		return fmt.Errorf("%w: cannot revoke decision in status %q", spi.ErrInvalidTransition, p.Status)
	}
	if chunkID := strings.TrimSpace(demoteChunkID); chunkID != "" {
		for id, ch := range s.vectorChunks {
			if ch.SupersededBy != chunkID {
				continue
			}
			ch.ValidUntil = nil
			ch.SupersededBy = ""
			ch.DriftStatus = driftStatusFresh
			s.vectorChunks[id] = ch
		}
		s.deleteVectorChunkLocked(chunkID)
	}
	s.setStatusLocked(p, decisionStatusRevoked, actor, reason, atUnix)
	return nil
}

// AppendAuditEvent appends one standalone hash-chained audit entry.
func (s *Store) AppendAuditEvent(ctx context.Context, entry spi.GovernanceAuditEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.appendHashedAuditLocked(entry.DecisionID, entry.Action, entry.Actor, entry.Reason, entry.ContentSHA256, entry.CreatedAt)
	return nil
}

func (s *Store) lookupProposalLocked(decisionID string) (spi.GovernanceProposal, error) {
	p, ok := s.pendingDecisions[decisionID]
	if !ok {
		return p, fmt.Errorf("%w: %s", spi.ErrDecisionNotFound, decisionID)
	}
	return p, nil
}

// setStatusLocked stores p with its new status and review fields and appends
// the matching audit entry; s.mu must be held.
func (s *Store) setStatusLocked(p spi.GovernanceProposal, status, reviewer, note string, atUnix int64) {
	reviewedAt := atUnix
	p.Status = status
	p.ReviewedAt = &reviewedAt
	p.Reviewer = reviewer
	p.ReviewNote = note
	s.pendingDecisions[p.DecisionID] = p
	s.appendHashedAuditLocked(p.DecisionID, status, reviewer, note, p.ContentSHA256, atUnix)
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

	expectedPrev := spi.AuditGenesisHash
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
		if e.PayloadSHA256 != spi.AuditPayloadSHA256(e.Reason, e.ContentSHA256) {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d: payload_sha256 mismatch", e.AuditID)
		}
		if e.EntryHash != spi.AuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256) {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: entry_hash mismatch", e.AuditID)
		}
		expectedPrev = e.EntryHash
	}
	return nil
}

func (s *Store) appendHashedAuditLocked(decisionID, action, actor, reason, contentSHA256 string, atUnix int64) {
	prevHash := spi.AuditGenesisHash
	if n := len(s.auditLog); n > 0 && s.auditLog[n-1].EntryHash != "" {
		prevHash = s.auditLog[n-1].EntryHash
	}
	payloadSHA := spi.AuditPayloadSHA256(reason, contentSHA256)
	entryHash := spi.AuditEntryHash(prevHash, decisionID, action, actor, atUnix, payloadSHA)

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

func cloneProposal(p spi.GovernanceProposal) spi.GovernanceProposal {
	cp := p
	if p.ReviewedAt != nil {
		v := *p.ReviewedAt
		cp.ReviewedAt = &v
	}
	return cp
}
