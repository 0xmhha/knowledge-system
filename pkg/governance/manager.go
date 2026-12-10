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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

var negativeDirectiveTokens = map[string]struct{}{
	"never": {}, "not": {}, "no": {}, "forbid": {}, "forbidden": {},
	"avoid": {}, "ban": {}, "banned": {}, "prohibit": {}, "prohibited": {},
	"preserve": {}, "keep": {}, "retain": {}, "protect": {}, "require": {},
	"must": {},
}

var mutatingDirectiveTokens = map[string]struct{}{
	"delete": {}, "remove": {}, "drop": {}, "clear": {}, "skip": {},
	"disable": {}, "bypass": {}, "allow": {}, "always": {}, "replace": {},
	"override": {}, "reset": {}, "unconditionally": {},
}

// Manager coordinates approval-gated governance over narrow spi.GovernanceStore,
// optional spi.GraphReader, and optional spi.VectorStore ports.
type Manager struct {
	gov              spi.GovernanceStore
	graph            spi.GraphReader
	vec              spi.VectorStore
	opts             Options
	san              *sanitizer.Sanitizer
	embedder         spi.Embedder
	sessionPrincipal string
	writeMu          sync.Mutex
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
	if opts.MinSoakSeconds < 0 {
		opts.MinSoakSeconds = 0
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

// RecordPending enforces sanitizer.Default(), SymbolID anchor validation (when a
// GraphReader is configured), conflict checks, server-bound principal rate
// limiting, and global pending caps, always staging with ActiveInRetrieval=false.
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
		title = FirstLineSummary(bodyText, 120)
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
	supersedesID := strings.TrimSpace(req.SupersedesChunkID)
	symbolIDs := DedupCleanStrings(req.SymbolIDs)

	// Gate 1: Deterministic SymbolID verification when GraphReader is available.
	if m.graph != nil {
		if _, err := m.verifySymbolIDs(symbolIDs); err != nil {
			return nil, err
		}
	}

	contentSHA := ComputeContentSHA256(title, bodyText, symbolIDs)
	now := m.opts.NowFn()

	// Gate 2: Anti-poisoning / prompt-injection & secret scanner across all fields
	// including caller-provided non-authoritative proposer label.
	if sanRes := m.san.ScanFields(
		req.Title,
		req.BodyText,
		req.Goal,
		req.Constraints,
		req.AlternativesRejected,
		proposerLabel,
		sourcePath,
		commitSHA,
	); sanRes.Blocked || sanRes.HasControlSpoofing {
		rule := FormatSanitizerRuleNames(sanRes.Findings)
		if err := m.recordBlockedPoisoning(symbolIDs, supersedesID, sourcePath, commitSHA, principal, contentSHA, rule, now); err != nil {
			return nil, fmt.Errorf("%w (%s; audit log failed: %v)", ErrPoisoningDetected, rule, err)
		}
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	// Gate 3: Read-only semantic conflict check against active verified constraints.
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

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	pending, err := m.gov.ListPendingDecisions("pending", m.opts.MaxTotalPending+1)
	if err != nil {
		return nil, fmt.Errorf("gate 4 list pending decisions: %w", err)
	}
	for _, p := range pending {
		if p.ContentSHA256 == contentSHA {
			return nil, ErrDuplicateDecision
		}
	}
	if len(pending) >= m.opts.MaxTotalPending {
		return nil, fmt.Errorf("%w: global pending decisions (%d) reached limit (%d)",
			ErrRateLimitExceeded, len(pending), m.opts.MaxTotalPending)
	}
	principalPending := 0
	for _, p := range pending {
		if p.Proposer == principal {
			principalPending++
		}
	}
	if principalPending >= m.opts.MaxPerSession {
		return nil, fmt.Errorf("%w: principal %q has %d pending decisions (limit %d)",
			ErrRateLimitExceeded, principal, principalPending, m.opts.MaxPerSession)
	}

	if err := m.gov.ProposeDecision(spi.GovernanceProposal{
		DecisionID:           decisionID,
		Title:                title,
		BodyText:             storedBody,
		RationaleSlot:        rationaleSlot,
		SymbolIDsJSON:        string(symIDsJSONBytes),
		SupersedesChunkID:    supersedesID,
		SourcePath:           sourcePath,
		CommitSHA:            commitSHA,
		Proposer:             principal,
		Status:               "pending",
		ConflictWarningsJSON: string(warningsJSONBytes),
		ContentSHA256:        contentSHA,
		CreatedAt:            now,
	}); err != nil {
		return nil, fmt.Errorf("persist pending decision: %w", err)
	}

	return &RecordResult{
		DecisionID:        decisionID,
		Status:            "pending",
		Principal:         principal,
		ProposerLabel:     proposerLabel,
		ActiveInRetrieval: false,
		ContentSHA256:     contentSHA,
		ConflictWarnings:  warnings,
		CreatedAt:         now,
	}, nil
}

// ListPending returns proposals filtered by status (default "pending").
func (m *Manager) ListPending(status string, limit int) ([]spi.GovernanceProposal, error) {
	return m.gov.ListPendingDecisions(status, limit)
}

// Approve transitions a pending decision to approved and promotes it to an
// active human_verified VectorChunk when a VectorStore is configured.
func (m *Manager) Approve(ctx context.Context, decisionID, approver, reviewNote string) (*model.VectorChunk, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	decisionID = strings.TrimSpace(decisionID)
	approver = strings.TrimSpace(approver)
	reviewNote = strings.TrimSpace(reviewNote)
	if decisionID == "" || approver == "" {
		return nil, fmt.Errorf("%w: decision_id and approver are required", ErrInvalidInput)
	}

	pd, ok, err := m.gov.GetPendingDecision(decisionID)
	if err != nil {
		return nil, fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrDecisionNotFound, decisionID)
	}
	if pd.Status != "pending" {
		return nil, fmt.Errorf("%w: cannot approve decision in status %q", ErrInvalidTransition, pd.Status)
	}

	now := m.opts.NowFn()
	if m.opts.MinSoakSeconds > 0 && now-pd.CreatedAt < m.opts.MinSoakSeconds {
		return nil, fmt.Errorf("%w: %ds remaining", ErrSoakTimeNotMet, m.opts.MinSoakSeconds-(now-pd.CreatedAt))
	}

	var symbolIDs []string
	if strings.TrimSpace(pd.SymbolIDsJSON) != "" {
		if err := json.Unmarshal([]byte(pd.SymbolIDsJSON), &symbolIDs); err != nil {
			return nil, fmt.Errorf("decode symbol_ids_json for %q: %w", decisionID, err)
		}
	}
	symbolIDs = DedupCleanStrings(symbolIDs)

	var vg int64
	if m.graph != nil {
		vg, err = m.verifySymbolIDs(symbolIDs)
		if err != nil {
			return nil, err
		}
	}
	if sanRes := m.san.ScanFields(pd.Title, pd.BodyText); sanRes.Blocked || sanRes.HasControlSpoofing {
		rule := FormatSanitizerRuleNames(sanRes.Findings)
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	var primarySymID, linkedCodeHash, primaryLang, primaryPath string
	if len(symbolIDs) > 0 {
		primarySymID = symbolIDs[0]
		if m.graph != nil {
			linkedCodeHash, primaryLang, primaryPath = m.computePrimaryAnchorMetadata(vg, primarySymID)
		}
	}
	sourcePath := pd.SourcePath
	if sourcePath == "" {
		sourcePath = primaryPath
	}

	chunkID := "decision:" + decisionID
	chunk := model.VectorChunk{
		ChunkID:        chunkID,
		SourceKind:     "decision",
		Language:       primaryLang,
		Title:          pd.Title,
		BodyText:       pd.BodyText,
		Verified:       true,
		CreatedAt:      now,
		ContextPrefix:  FormatDecisionContextPrefix(decisionID, sourcePath, symbolIDs),
		SourcePath:     sourcePath,
		CommitSHA:      pd.CommitSHA,
		ValidFrom:      now,
		RecordedAt:     now,
		AuthorType:     string(sanitizer.TrustHumanVerified),
		RationaleSlot:  pd.RationaleSlot,
		LinkedCodeHash: linkedCodeHash,
		DriftStatus:    "fresh",
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	if err := m.gov.ApprovePendingDecision(decisionID, approver, reviewNote, now); err != nil {
		if strings.Contains(err.Error(), "no longer pending") || strings.Contains(err.Error(), "in status") {
			return nil, fmt.Errorf("%w: %v", ErrInvalidTransition, err)
		}
		return nil, err
	}

	if m.vec != nil {
		embedText := strings.TrimSpace(chunk.Title + "\n" + chunk.BodyText)
		vec, err := m.embedder.Embed(ctx, embedText)
		if err != nil {
			return nil, fmt.Errorf("embed approved decision chunk %q: %w", chunkID, err)
		}
		chunk.VecF32 = vec
		chunk.Dims = len(vec)
		chunk.EmbedModel = m.embedder.ModelName()
		if len(chunk.VecF32) > 0 {
			chunk.VecInt8, chunk.VecScale = vector.QuantizeINT8(chunk.VecF32)
		}
		chunk.SearchTokens = DedupJoinedTokens(bm25.Tokenize(chunk.Title + " " + chunk.ContextPrefix + " " + chunk.BodyText))

		if err := m.vec.InsertVectorChunks([]model.VectorChunk{chunk}); err != nil {
			return nil, fmt.Errorf("promote vector chunk %q: %w", chunkID, err)
		}
		linkRole := "constrains"
		if pd.RationaleSlot == "goal" || pd.RationaleSlot == "alternative" || pd.RationaleSlot == "incident" {
			linkRole = "motivates"
		}
		if len(symbolIDs) > 0 {
			links := make([]model.ChunkSymbolLink, 0, len(symbolIDs))
			for _, symID := range symbolIDs {
				links = append(links, model.ChunkSymbolLink{
					ChunkID:    chunkID,
					SymbolID:   symID,
					Role:       linkRole,
					Weight:     1.0,
					Provenance: string(sanitizer.TrustHumanVerified),
				})
			}
			if err := m.vec.InsertChunkSymbolLinks(links); err != nil {
				return nil, fmt.Errorf("insert chunk_symbol_links for %q: %w", chunkID, err)
			}
		}
		if pd.SupersedesChunkID != "" {
			if err := m.vec.SupersedeVectorChunk(pd.SupersedesChunkID, chunkID, now); err != nil {
				return nil, fmt.Errorf("supersede chunk %q: %w", pd.SupersedesChunkID, err)
			}
		}
		if err := m.vec.RebuildVectorChunksFTS(); err != nil {
			return nil, fmt.Errorf("rebuild vector FTS for %q: %w", chunkID, err)
		}
	}

	return &chunk, nil
}

// Reject marks a pending decision as rejected and appends a hash-chained audit entry.
func (m *Manager) Reject(decisionID, reviewer, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("%w: decision_id and reviewer are required", ErrInvalidInput)
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	pd, ok, err := m.gov.GetPendingDecision(decisionID)
	if err != nil {
		return fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrDecisionNotFound, decisionID)
	}
	if pd.Status != "pending" {
		return fmt.Errorf("%w: cannot reject decision in status %q", ErrInvalidTransition, pd.Status)
	}
	if err := m.gov.RejectPendingDecision(decisionID, reviewer, reason, m.opts.NowFn()); err != nil {
		if strings.Contains(err.Error(), "no longer pending") || strings.Contains(err.Error(), "in status") {
			return fmt.Errorf("%w: %v", ErrInvalidTransition, err)
		}
		return err
	}
	return nil
}

// Revoke revokes an approved decision (when the backing store implements Revoker)
// and deletes its promoted vector chunk when a VectorStore is configured.
func (m *Manager) Revoke(decisionID, actor, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || actor == "" {
		return fmt.Errorf("%w: decision_id and actor are required", ErrInvalidInput)
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	pd, ok, err := m.gov.GetPendingDecision(decisionID)
	if err != nil {
		return fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrDecisionNotFound, decisionID)
	}
	if pd.Status != "approved" {
		return fmt.Errorf("%w: cannot revoke decision in status %q", ErrInvalidTransition, pd.Status)
	}

	revoker, hasRevoker := m.gov.(Revoker)
	if !hasRevoker {
		return fmt.Errorf("%w: governance store does not implement Revoker", ErrInvalidTransition)
	}
	if err := revoker.RevokePendingDecision(decisionID, actor, reason, m.opts.NowFn()); err != nil {
		return err
	}

	if m.vec != nil {
		if err := m.vec.DeleteVectorChunk("decision:" + decisionID); err != nil {
			return fmt.Errorf("delete revoked vector chunk %q: %w", "decision:"+decisionID, err)
		}
		if err := m.vec.RebuildVectorChunksFTS(); err != nil {
			return fmt.Errorf("rebuild vector FTS after revoke %q: %w", decisionID, err)
		}
	}
	return nil
}

// VerifyAuditChain verifies the cryptographic SHA-256 hash chain over decision_audit_log.
func (m *Manager) VerifyAuditChain() error {
	return m.gov.VerifyAuditChain()
}

// ListAuditLog returns immutable decision_audit_log entries (optionally filtered by decisionID).
func (m *Manager) ListAuditLog(decisionID string, limit int) ([]spi.GovernanceAuditEntry, error) {
	return m.gov.ListAuditLog(decisionID, limit)
}

// CheckIntentConflict inspects active human_verified / verified=1 chunks linked
// to symbolIDs and their 1-hop graph callers/callees (read-only).
func (m *Manager) CheckIntentConflict(ctx context.Context, symbolIDs []string, proposedSummary string) ([]ConflictWarning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	directIDs := DedupCleanStrings(symbolIDs)
	if len(directIDs) == 0 || m.vec == nil {
		return nil, nil
	}

	hopBySym := make(map[string]string, len(directIDs)*4)
	allIDs := make([]string, 0, len(directIDs)*4)
	addSymHop := func(id, hop string) {
		if id == "" {
			return
		}
		if _, exists := hopBySym[id]; !exists {
			hopBySym[id] = hop
			allIDs = append(allIDs, id)
		}
	}
	for _, id := range directIDs {
		addSymHop(id, "direct")
	}

	if m.graph != nil {
		vg, err := m.resolveViewGen()
		if err != nil {
			return nil, err
		}
		for _, id := range directIDs {
			sym, ok, err := m.graph.GetSymbolByID(vg, id)
			if err != nil {
				return nil, fmt.Errorf("resolve symbol %q for conflict check: %w", id, err)
			}
			if !ok {
				continue
			}
			callers, err := m.graph.GetCallers(vg, sym.SymPK, true, 25)
			if err != nil {
				return nil, fmt.Errorf("get callers for %q: %w", id, err)
			}
			for _, c := range callers {
				addSymHop(c.Symbol.SymbolID, "caller")
			}
			callees, err := m.graph.GetCallees(vg, sym.SymPK, true, 25)
			if err != nil {
				return nil, fmt.Errorf("get callees for %q: %w", id, err)
			}
			for _, c := range callees {
				addSymHop(c.Symbol.SymbolID, "callee")
			}
		}
	}

	rationales, err := loadConstraintsForSymbols(m.vec, allIDs)
	if err != nil {
		return nil, fmt.Errorf("get constraints for conflict check: %w", err)
	}

	propTokens := tokenSet(proposedSummary)
	propMutates := hasAnyToken(propTokens, mutatingDirectiveTokens)
	propNegates := hasAnyToken(propTokens, negativeDirectiveTokens)

	var warnings []ConflictWarning
	for _, r := range rationales {
		if r.Chunk.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) || r.Chunk.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
			continue
		}
		if !r.Chunk.Verified && r.Chunk.AuthorType != string(sanitizer.TrustHumanVerified) {
			continue
		}
		if r.Chunk.SourceKind == "code" {
			continue
		}
		hop := bestRelationHop(r.SymbolIDs, hopBySym)
		chunkText := strings.TrimSpace(r.Chunk.Title + " " + r.Chunk.BodyText)
		chunkTokens := tokenSet(chunkText)
		overlap := tokenOverlapScore(propTokens, chunkTokens)

		chunkRestrictive := hasAnyToken(chunkTokens, negativeDirectiveTokens) || r.Link.Role == "constrains" || r.Link.Role == "warns_against"
		polarityTension := chunkRestrictive && (propMutates || propNegates)

		include := false
		switch {
		case strings.TrimSpace(proposedSummary) == "":
			include = true
		case hop == "direct" && (r.Link.Role == "constrains" || r.Link.Role == "warns_against" || overlap > 0 || polarityTension):
			include = true
		case overlap > 0:
			include = true
		}
		if !include {
			continue
		}

		score := overlap
		if polarityTension {
			score += 0.25
		}
		if score > 1.0 {
			score = 1.0
		}

		hint := "active verified constraint on " + hop + " symbol"
		if polarityTension {
			hint = "potential policy/invariant contradiction against " + hop + " verified constraint"
		}

		warnings = append(warnings, ConflictWarning{
			ChunkID:      r.Chunk.ChunkID,
			Title:        r.Chunk.Title,
			Summary:      compactConflictSummary(r.Chunk.Title, r.Chunk.BodyText, 240),
			SourceKind:   r.Chunk.SourceKind,
			AuthorType:   r.Chunk.AuthorType,
			Verified:     r.Chunk.Verified,
			LinkRole:     r.Link.Role,
			RelationHop:  hop,
			SymbolIDs:    append([]string(nil), r.SymbolIDs...),
			OverlapScore: score,
			ConflictHint: hint,
		})
	}

	sort.Slice(warnings, func(i, j int) bool {
		hi, hj := hopPriority(warnings[i].RelationHop), hopPriority(warnings[j].RelationHop)
		if hi != hj {
			return hi < hj
		}
		if warnings[i].OverlapScore != warnings[j].OverlapScore {
			return warnings[i].OverlapScore > warnings[j].OverlapScore
		}
		return warnings[i].ChunkID < warnings[j].ChunkID
	})
	return warnings, nil
}

// PrepareCommitRationale gathers impacted symbols, 1-hop callers/callees blast
// radius, active constrains/policy chunks, and past fixes_regression commits.
func (m *Manager) PrepareCommitRationale(ctx context.Context, symbolIDs []string, changedFiles []string) (*CommitRationaleBrief, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	brief := &CommitRationaleBrief{
		ImpactedSymbols:   []RationaleSymbolSummary{},
		DirectCallers:     []RationaleSymbolSummary{},
		DirectCallees:     []RationaleSymbolSummary{},
		ActiveConstraints: []RationaleConstraintSummary{},
		PastRegressions:   []RationaleRegressionSummary{},
	}

	targetIDs := DedupCleanStrings(symbolIDs)
	var vg int64
	if m.graph != nil {
		var err error
		vg, err = m.resolveViewGen()
		if err != nil {
			return nil, err
		}
		if len(targetIDs) == 0 && len(changedFiles) > 0 {
			for _, cf := range changedFiles {
				norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(cf), "./"))
				if norm == "" {
					continue
				}
				syms, err := loadSymbolsByFilePath(m.graph, vg, norm)
				if err != nil {
					return nil, err
				}
				for _, sym := range syms {
					if sym.SymbolID == "" || sym.Kind == "file" || sym.Kind == "module" {
						continue
					}
					targetIDs = append(targetIDs, sym.SymbolID)
				}
			}
			targetIDs = DedupCleanStrings(targetIDs)
		}
	}

	seenCaller := make(map[string]bool)
	seenCallee := make(map[string]bool)
	queryIDs := make([]string, 0, len(targetIDs)*2)
	seenQueryID := make(map[string]bool)
	addQueryID := func(id string) {
		if id != "" && !seenQueryID[id] {
			seenQueryID[id] = true
			queryIDs = append(queryIDs, id)
		}
	}

	if m.graph != nil {
		for _, id := range targetIDs {
			sym, ok, err := m.graph.GetSymbolByID(vg, id)
			if err != nil {
				return nil, fmt.Errorf("load symbol %q: %w", id, err)
			}
			if !ok {
				continue
			}
			brief.ImpactedSymbols = append(brief.ImpactedSymbols, toRationaleSymbolSummary(sym))
			addQueryID(sym.SymbolID)

			callers, err := m.graph.GetCallers(vg, sym.SymPK, true, 50)
			if err != nil {
				return nil, fmt.Errorf("load callers for %q: %w", id, err)
			}
			for _, c := range callers {
				if c.Symbol.SymbolID != "" && !seenCaller[c.Symbol.SymbolID] {
					seenCaller[c.Symbol.SymbolID] = true
					brief.DirectCallers = append(brief.DirectCallers, toRationaleSymbolSummary(c.Symbol))
				}
				addQueryID(c.Symbol.SymbolID)
			}

			callees, err := m.graph.GetCallees(vg, sym.SymPK, true, 50)
			if err != nil {
				return nil, fmt.Errorf("load callees for %q: %w", id, err)
			}
			for _, c := range callees {
				if c.Symbol.SymbolID != "" && !seenCallee[c.Symbol.SymbolID] {
					seenCallee[c.Symbol.SymbolID] = true
					brief.DirectCallees = append(brief.DirectCallees, toRationaleSymbolSummary(c.Symbol))
				}
			}
		}
	} else {
		for _, id := range targetIDs {
			addQueryID(id)
		}
	}

	if len(queryIDs) > 0 && m.vec != nil {
		rationales, err := loadConstraintsForSymbols(m.vec, queryIDs)
		if err != nil {
			return nil, fmt.Errorf("load constraints for rationale brief: %w", err)
		}
		seenCon := make(map[string]bool)
		seenReg := make(map[string]bool)
		for _, r := range rationales {
			if r.Chunk.SourceKind == "code" {
				continue
			}
			summary := compactConflictSummary(r.Chunk.Title, r.Chunk.BodyText, 240)
			if r.Link.Role == "fixes_regression" || r.Chunk.SourceKind == "incident" {
				if !seenReg[r.Chunk.ChunkID] {
					seenReg[r.Chunk.ChunkID] = true
					brief.PastRegressions = append(brief.PastRegressions, RationaleRegressionSummary{
						ChunkID:    r.Chunk.ChunkID,
						Title:      r.Chunk.Title,
						Summary:    summary,
						CommitSHA:  r.Chunk.CommitSHA,
						SourcePath: r.Chunk.SourcePath,
					})
				}
				continue
			}
			if r.Link.Role == "constrains" || r.Link.Role == "warns_against" || r.Link.Role == "motivates" ||
				r.Chunk.SourceKind == "policy" || r.Chunk.SourceKind == "invariant" || r.Chunk.SourceKind == "adr" || r.Chunk.SourceKind == "decision" {
				if !seenCon[r.Chunk.ChunkID] {
					seenCon[r.Chunk.ChunkID] = true
					brief.ActiveConstraints = append(brief.ActiveConstraints, RationaleConstraintSummary{
						ChunkID:    r.Chunk.ChunkID,
						SourceKind: r.Chunk.SourceKind,
						Role:       r.Link.Role,
						Title:      r.Chunk.Title,
						Summary:    summary,
						Verified:   r.Chunk.Verified,
						AuthorType: r.Chunk.AuthorType,
					})
				}
			}
		}
	}

	brief.SuggestedTemplate = renderSuggestedRationaleTemplate(brief)
	return brief, nil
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

func (m *Manager) recordBlockedPoisoning(
	symbolIDs []string,
	supersedesID, sourcePath, commitSHA, principal, contentSHA, rule string,
	now int64,
) error {
	decisionID, err := NewDecisionID(contentSHA)
	if err != nil {
		return err
	}
	symJSON, _ := json.Marshal(symbolIDs)
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	return m.gov.ProposeDecision(spi.GovernanceProposal{
		DecisionID:           decisionID,
		Title:                "BLOCKED: " + rule,
		BodyText:             "[REDACTED_BLOCKED_PAYLOAD]",
		RationaleSlot:        "constraint",
		SymbolIDsJSON:        string(symJSON),
		SupersedesChunkID:    supersedesID,
		SourcePath:           sourcePath,
		CommitSHA:            commitSHA,
		Proposer:             principal,
		Status:               "rejected",
		ConflictWarningsJSON: "[]",
		ContentSHA256:        contentSHA,
		CreatedAt:            now,
		ReviewedAt:           &now,
		Reviewer:             "anti_poisoning_gate",
		ReviewNote:           "blocked by Gate 2: " + rule,
	})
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

func symbolBodyHash(gr spi.GraphReader, vg int64, sym model.Symbol) string {
	if sym.FileID <= 0 || sym.StartLine <= 0 {
		return ""
	}
	endLine := sym.EndLine
	if endLine < sym.StartLine {
		endLine = sym.StartLine
	}
	snippet, err := gr.GetFileLines(vg, sym.FileID, sym.StartLine, endLine)
	if err != nil || strings.TrimSpace(snippet) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(snippet))
	return hex.EncodeToString(sum[:])
}

type linkedRationale struct {
	Chunk     model.VectorChunk
	Link      model.ChunkSymbolLink
	SymbolIDs []string
}

var constraintRoles = []string{"constrains", "motivates", "fixes_regression", "warns_against", "changes"}

func loadConstraintsForSymbols(vec spi.VectorStore, symbolIDs []string) ([]linkedRationale, error) {
	byChunk := make(map[string]*linkedRationale)
	order := make([]string, 0, len(symbolIDs)*2)
	for _, symID := range symbolIDs {
		linked, err := vec.GetLinkedChunksForSymbol(symID, constraintRoles, 32)
		if err != nil {
			return nil, err
		}
		for _, lc := range linked {
			if lc.Chunk.SupersededBy != "" {
				continue
			}
			lr, exists := byChunk[lc.Chunk.ChunkID]
			if !exists {
				lr = &linkedRationale{
					Chunk: lc.Chunk,
					Link:  lc.Link,
				}
				byChunk[lc.Chunk.ChunkID] = lr
				order = append(order, lc.Chunk.ChunkID)
			}
			lr.SymbolIDs = append(lr.SymbolIDs, symID)
		}
	}
	out := make([]linkedRationale, 0, len(order))
	for _, id := range order {
		out = append(out, *byChunk[id])
	}
	return out, nil
}

func loadSymbolsByFilePath(gr spi.GraphReader, vg int64, normPath string) ([]model.Symbol, error) {
	fb, ok, err := gr.GetFileBlobByPath(vg, normPath)
	if err != nil || !ok {
		return nil, err
	}
	all, err := gr.ListSymbols(vg)
	if err != nil {
		return nil, err
	}
	var out []model.Symbol
	for _, s := range all {
		if s.FileID == fb.FileID {
			out = append(out, s)
		}
	}
	return out, nil
}

func newSessionPrincipal() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UTC().UnixNano())
	}
	return "session-" + hex.EncodeToString(b[:])
}

// NewDecisionID generates a unique decision_id prefixed with contentSHA.
func NewDecisionID(contentSHA string) (string, error) {
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate decision_id nonce: %w", err)
	}
	prefix := contentSHA
	if len(prefix) > 12 {
		prefix = prefix[:12]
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
		limit := len(symbolIDs)
		if limit > 6 {
			limit = 6
		}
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

func compactConflictSummary(title, body string, maxLen int) string {
	s := strings.TrimSpace(title)
	b := strings.TrimSpace(body)
	if b != "" && !strings.EqualFold(s, b) {
		if s != "" {
			s += ": " + b
		} else {
			s = b
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(s) > maxLen {
		return strings.TrimSpace(s[:maxLen-3]) + "..."
	}
	return s
}

func tokenSet(text string) map[string]struct{} {
	toks := bm25.Tokenize(text)
	if len(toks) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(toks))
	for _, t := range toks {
		if len(t) < 2 {
			continue
		}
		out[t] = struct{}{}
	}
	return out
}

func hasAnyToken(set, dict map[string]struct{}) bool {
	for k := range set {
		if _, ok := dict[k]; ok {
			return true
		}
	}
	return false
}

func tokenOverlapScore(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	shared := 0
	for k := range a {
		if _, ok := b[k]; ok {
			shared++
		}
	}
	if shared == 0 {
		return 0
	}
	denom := len(a)
	if len(b) < denom {
		denom = len(b)
	}
	return float64(shared) / float64(denom)
}

func bestRelationHop(linked []string, hopBySym map[string]string) string {
	best := "callee"
	bestRank := 3
	for _, id := range linked {
		hop, ok := hopBySym[id]
		if !ok {
			continue
		}
		r := hopPriority(hop)
		if r < bestRank {
			best = hop
			bestRank = r
		}
	}
	return best
}

func hopPriority(hop string) int {
	switch hop {
	case "direct":
		return 1
	case "caller":
		return 2
	default:
		return 3
	}
}

func toRationaleSymbolSummary(sym model.Symbol) RationaleSymbolSummary {
	qname := sym.QualifiedName
	if qname == "" {
		qname = sym.Name
	}
	return RationaleSymbolSummary{
		SymbolID:      sym.SymbolID,
		QualifiedName: qname,
		Kind:          sym.Kind,
		FilePath:      sym.FilePath,
		StartLine:     sym.StartLine,
		EndLine:       sym.EndLine,
	}
}

func renderSuggestedRationaleTemplate(brief *CommitRationaleBrief) string {
	var b strings.Builder
	b.WriteString("## Change Rationale\n\n")
	if len(brief.ImpactedSymbols) > 0 {
		names := make([]string, 0, len(brief.ImpactedSymbols))
		for _, s := range brief.ImpactedSymbols {
			names = append(names, s.QualifiedName)
		}
		b.WriteString("Linked-Symbols: " + strings.Join(names, ", ") + "\n\n")
	}
	b.WriteString("- **Goal**: <why this change is needed>\n")
	b.WriteString("- **Constraints Preserved**: ")
	if len(brief.ActiveConstraints) > 0 {
		titles := make([]string, 0, len(brief.ActiveConstraints))
		for _, c := range brief.ActiveConstraints {
			titles = append(titles, fmt.Sprintf("%s (%s)", c.Title, c.ChunkID))
		}
		b.WriteString(strings.Join(titles, "; ") + "\n")
	} else {
		b.WriteString("<none detected — document invariants enforced>\n")
	}
	b.WriteString("- **Blast Radius**: ")
	fmt.Fprintf(&b, "%d direct callers, %d direct callees\n", len(brief.DirectCallers), len(brief.DirectCallees))
	if len(brief.PastRegressions) > 0 {
		regs := make([]string, 0, len(brief.PastRegressions))
		for _, r := range brief.PastRegressions {
			regs = append(regs, fmt.Sprintf("%s (%s)", r.Title, r.ChunkID))
		}
		b.WriteString("- **Past Regressions Checked**: " + strings.Join(regs, "; ") + "\n")
	}
	b.WriteString("- **Alternatives Rejected**: <rejected approaches and trade-offs>\n")
	return b.String()
}
