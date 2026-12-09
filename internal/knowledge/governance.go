package knowledge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
)

const (
	defaultMaxPendingPerProposer = 20
	defaultMaxTotalPending       = 100
	defaultProposerName          = "agent"
)

var (
	// ErrInvalidSymbolAnchor indicates one or more symbol_ids are empty or absent from active symbols.
	ErrInvalidSymbolAnchor = errors.New("governance: invalid or unknown symbol_id anchor")
	// ErrPoisoningDetected indicates the anti-poisoning / secret scanner blocked the payload.
	ErrPoisoningDetected = errors.New("governance: poisoning, prompt injection, or secret detected")
	// ErrDuplicateDecision indicates an identical pending decision already exists.
	ErrDuplicateDecision = errors.New("governance: duplicate pending decision")
	// ErrRateLimitExceeded indicates the proposer exceeded MaxPendingPerProposer.
	ErrRateLimitExceeded = errors.New("governance: proposer pending decision rate limit exceeded")
	// ErrDecisionNotFound indicates no pending_decisions row exists for the given decision_id.
	ErrDecisionNotFound = errors.New("governance: decision not found")
	// ErrInvalidTransition indicates an invalid lifecycle state transition for a decision.
	ErrInvalidTransition = errors.New("governance: invalid decision status transition")
	// ErrSoakTimeNotMet indicates MinSoakSeconds has not elapsed since staging.
	ErrSoakTimeNotMet = errors.New("governance: minimum soak time has not elapsed")
	// ErrInvalidInput indicates missing required arguments.
	ErrInvalidInput = errors.New("governance: invalid input")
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

// GovernanceOptions configures GovernanceEngine limits and soak policy.
type GovernanceOptions struct {
	MaxPendingPerProposer int
	MaxTotalPending       int
	MinSoakSeconds        int64
	NowFn                 func() int64
}

// GovernanceEngine implements 3-tier approval-gated knowledge capture with
// 4-gate anti-poisoning, semantic conflict detection, approval promotion,
// revocation, and C3Gen-style commit rationale briefing.
type GovernanceEngine struct {
	store   *sqlite.Store
	bridge  *vector.Bridge
	opts    GovernanceOptions
	writeMu sync.Mutex
}

// NewGovernanceEngine constructs a GovernanceEngine backed by store and bridge.
func NewGovernanceEngine(store *sqlite.Store, bridge *vector.Bridge, opts GovernanceOptions) (*GovernanceEngine, error) {
	if store == nil {
		return nil, errors.New("knowledge.NewGovernanceEngine: nil sqlite store")
	}
	if bridge == nil {
		bridge = vector.NewBridge(store, nil)
	}
	if opts.MaxPendingPerProposer <= 0 {
		opts.MaxPendingPerProposer = defaultMaxPendingPerProposer
	}
	if opts.MaxTotalPending <= 0 {
		opts.MaxTotalPending = defaultMaxTotalPending
	}
	if opts.MinSoakSeconds < 0 {
		opts.MinSoakSeconds = 0
	}
	if opts.NowFn == nil {
		opts.NowFn = func() int64 { return time.Now().UTC().Unix() }
	}
	return &GovernanceEngine{
		store:  store,
		bridge: bridge,
		opts:   opts,
	}, nil
}

// Store returns the underlying SQLite v2 store.
func (g *GovernanceEngine) Store() *sqlite.Store { return g.store }

// Bridge returns the underlying Vector-Graph bridge.
func (g *GovernanceEngine) Bridge() *vector.Bridge { return g.bridge }

// StageDecisionRequest captures a proposed architectural/domain decision to be
// quarantined in pending_decisions pending human approval.
type StageDecisionRequest struct {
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
	Proposer             string   `json:"proposer"`
}

// ConflictWarning describes an active human_verified / verified=1 constraint
// linked to the target symbols or their 1-hop graph neighbors that may conflict
// with a proposed change or decision.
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

// StageDecisionResult summarizes the quarantined pending_decisions record.
type StageDecisionResult struct {
	DecisionID       string            `json:"decision_id"`
	Status           string            `json:"status"`
	ContentSHA256    string            `json:"content_sha256"`
	ConflictWarnings []ConflictWarning `json:"conflict_warnings,omitempty"`
	CreatedAt        int64             `json:"created_at"`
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

// StageDecision enforces the 4-gate anti-poisoning & integrity pipeline and
// persists the proposed decision strictly in the quarantined pending_decisions
// table (never mutating active vector_chunks).
func (g *GovernanceEngine) StageDecision(ctx context.Context, req StageDecisionRequest) (*StageDecisionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	title := strings.TrimSpace(req.Title)
	bodyText := composeDecisionBody(req)
	if title == "" && bodyText == "" {
		return nil, fmt.Errorf("%w: title or body_text is required", ErrInvalidInput)
	}
	if title == "" {
		title = firstLineSummary(bodyText, 120)
	}
	if bodyText == "" {
		bodyText = title
	}

	proposer := strings.TrimSpace(req.Proposer)
	if proposer == "" {
		proposer = defaultProposerName
	}
	rationaleSlot := resolveRationaleSlot(req)
	sourcePath := filepath.ToSlash(strings.TrimSpace(req.SourcePath))
	commitSHA := strings.TrimSpace(req.CommitSHA)
	supersedesID := strings.TrimSpace(req.SupersedesChunkID)

	symbolIDs := dedupCleanStrings(req.SymbolIDs)

	// Gate 1: Deterministic SymbolID verification against active view_gen.
	if _, err := g.verifySymbolIDs(symbolIDs); err != nil {
		return nil, err
	}

	contentSHA := computeDecisionContentSHA256(title, bodyText, symbolIDs)
	now := g.opts.NowFn()

	// Gate 2: Anti-poisoning / prompt-injection & secret scanner.
	if sanRes := sanitizer.Default().ScanFields(
		req.Title,
		req.BodyText,
		req.Goal,
		req.Constraints,
		req.AlternativesRejected,
	); sanRes.Blocked {
		rule := formatSanitizerRuleNames(sanRes.Findings)
		if err := g.recordBlockedPoisoning(symbolIDs, supersedesID, sourcePath, commitSHA, proposer, contentSHA, rule, now); err != nil {
			return nil, fmt.Errorf("%w (%s; audit log failed: %v)", ErrPoisoningDetected, rule, err)
		}
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	// Gate 3: Read-only semantic conflict check against active verified constraints & 1-hop neighbors.
	warnings, err := g.CheckIntentConflict(ctx, symbolIDs, title+"\n"+bodyText)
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

	// Gate 4 + atomic quarantine insert inside single serialized SQLite transaction.
	decisionID, err := newDecisionID(contentSHA)
	if err != nil {
		return nil, err
	}

	if err := g.commitStageDecisionTx(
		ctx, decisionID, title, bodyText, rationaleSlot,
		string(symIDsJSONBytes), supersedesID, sourcePath, commitSHA,
		proposer, string(warningsJSONBytes), contentSHA, now,
	); err != nil {
		return nil, err
	}

	return &StageDecisionResult{
		DecisionID:       decisionID,
		Status:           "pending",
		ContentSHA256:    contentSHA,
		ConflictWarnings: warnings,
		CreatedAt:        now,
	}, nil
}

func (g *GovernanceEngine) commitStageDecisionTx(
	ctx context.Context,
	decisionID, title, bodyText, rationaleSlot, symIDsJSON,
	supersedesID, sourcePath, commitSHA, proposer, warningsJSON, contentSHA string,
	now int64,
) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin stage decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Gate 4: Dedup & proposer pending rate limit inside the write transaction.
	var dupCount int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM pending_decisions WHERE content_sha256 = ? AND status = 'pending'`,
		contentSHA,
	).Scan(&dupCount); err != nil {
		return fmt.Errorf("gate 4 duplicate check: %w", err)
	}
	if dupCount > 0 {
		return ErrDuplicateDecision
	}

	var pendingCount int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM pending_decisions WHERE proposer = ? AND status = 'pending'`,
		proposer,
	).Scan(&pendingCount); err != nil {
		return fmt.Errorf("gate 4 rate-limit check: %w", err)
	}
	if pendingCount >= g.opts.MaxPendingPerProposer {
		return fmt.Errorf("%w: proposer %q has %d pending decisions (limit %d)",
			ErrRateLimitExceeded, proposer, pendingCount, g.opts.MaxPendingPerProposer)
	}

	var totalPending int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM pending_decisions WHERE status = 'pending'`,
	).Scan(&totalPending); err != nil {
		return fmt.Errorf("gate 4 global rate-limit check: %w", err)
	}
	if totalPending >= g.opts.MaxTotalPending {
		return fmt.Errorf("%w: global pending decisions (%d) reached limit (%d)",
			ErrRateLimitExceeded, totalPending, g.opts.MaxTotalPending)
	}

	if _, err := tx.Exec(`INSERT INTO pending_decisions (
		decision_id, title, body_text, rationale_slot, symbol_ids_json,
		supersedes_chunk_id, source_path, commit_sha, proposer, status,
		conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, NULL, '', '')`,
		decisionID, title, bodyText, rationaleSlot, symIDsJSON,
		supersedesID, sourcePath, commitSHA, proposer,
		warningsJSON, contentSHA, now,
	); err != nil {
		return fmt.Errorf("insert pending_decision: %w", err)
	}

	if err := insertHashedAuditLog(tx, decisionID, "staged", proposer, "staged via 4-gate guard", contentSHA, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit staged decision: %w", err)
	}
	return nil
}

// CheckIntentConflict inspects active human_verified / verified=1 chunks linked
// to symbolIDs and their 1-hop graph callers/callees (read-only).
func (g *GovernanceEngine) CheckIntentConflict(ctx context.Context, symbolIDs []string, proposedSummary string) ([]ConflictWarning, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	directIDs := dedupCleanStrings(symbolIDs)
	if len(directIDs) == 0 {
		return nil, nil
	}

	vg, err := g.resolveViewGen()
	if err != nil {
		return nil, err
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

	for _, id := range directIDs {
		sym, ok, err := g.store.GetSymbolByID(vg, id)
		if err != nil {
			return nil, fmt.Errorf("resolve symbol %q for conflict check: %w", id, err)
		}
		if !ok {
			continue
		}
		callers, err := g.store.GetCallers(vg, sym.SymPK, true, 25)
		if err != nil {
			return nil, fmt.Errorf("get callers for %q: %w", id, err)
		}
		for _, c := range callers {
			addSymHop(c.Symbol.SymbolID, "caller")
		}
		callees, err := g.store.GetCallees(vg, sym.SymPK, true, 25)
		if err != nil {
			return nil, fmt.Errorf("get callees for %q: %w", id, err)
		}
		for _, c := range callees {
			addSymHop(c.Symbol.SymbolID, "callee")
		}
	}

	rationales, err := g.bridge.GetConstraintsForSymbols(allIDs)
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
		if !r.Chunk.Verified && r.Chunk.AuthorType != "human_verified" {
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

// ListPending returns pending_decisions rows filtered by status (default "pending";
// pass "all" or "*" for all statuses), ordered newest first.
func (g *GovernanceEngine) ListPending(status string, limit int) ([]model.PendingDecision, error) {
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
		rows, err = g.store.DB().Query(`SELECT
			decision_id, title, body_text, rationale_slot, symbol_ids_json,
			supersedes_chunk_id, source_path, commit_sha, proposer, status,
			conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
			FROM pending_decisions
			ORDER BY created_at DESC, decision_id ASC LIMIT ?`, limit)
	} else {
		rows, err = g.store.DB().Query(`SELECT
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

	var out []model.PendingDecision
	for rows.Next() {
		pd, scanErr := scanPendingDecision(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, pd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending_decisions: %w", err)
	}
	return out, nil
}

// ApproveDecision promotes a pending decision from Tier 1 (quarantined) to
// Tier 2 (active searchable human_verified VectorChunk) after checking
// approver identity, soak period, and re-running Gates 1 & 2.
func (g *GovernanceEngine) ApproveDecision(ctx context.Context, decisionID, approver, reviewNote string) (*model.VectorChunk, error) {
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

	pd, err := g.getPendingDecision(decisionID)
	if err != nil {
		return nil, err
	}
	if pd.Status != "pending" {
		return nil, fmt.Errorf("%w: cannot approve decision in status %q", ErrInvalidTransition, pd.Status)
	}

	now := g.opts.NowFn()
	if g.opts.MinSoakSeconds > 0 && now-pd.CreatedAt < g.opts.MinSoakSeconds {
		return nil, fmt.Errorf("%w: %ds remaining", ErrSoakTimeNotMet, g.opts.MinSoakSeconds-(now-pd.CreatedAt))
	}

	var symbolIDs []string
	if err := json.Unmarshal([]byte(pd.SymbolIDsJSON), &symbolIDs); err != nil {
		return nil, fmt.Errorf("decode symbol_ids_json for %q: %w", decisionID, err)
	}
	symbolIDs = dedupCleanStrings(symbolIDs)

	// Defense-in-depth: re-run Gate 1 and Gate 2 before promotion.
	vg, err := g.verifySymbolIDs(symbolIDs)
	if err != nil {
		return nil, err
	}
	if sanRes := sanitizer.Default().ScanFields(pd.Title, pd.BodyText); sanRes.Blocked {
		rule := formatSanitizerRuleNames(sanRes.Findings)
		_ = g.recordAuditEventTx(decisionID, "blocked_poisoning", approver, "approval blocked: "+rule, pd.ContentSHA256, now)
		return nil, fmt.Errorf("%w: matched rule %s", ErrPoisoningDetected, rule)
	}

	linkedCodeHash, primaryLang, primaryPath := g.computePrimaryAnchorMetadata(vg, symbolIDs[0])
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
		ContextPrefix:  formatDecisionContextPrefix(decisionID, sourcePath, symbolIDs),
		SourcePath:     sourcePath,
		CommitSHA:      pd.CommitSHA,
		ValidFrom:      now,
		RecordedAt:     now,
		AuthorType:     "human_verified",
		RationaleSlot:  pd.RationaleSlot,
		LinkedCodeHash: linkedCodeHash,
		DriftStatus:    "fresh",
	}

	linkRole := "constrains"
	if pd.RationaleSlot == "goal" || pd.RationaleSlot == "alternative" || pd.RationaleSlot == "incident" {
		linkRole = "motivates"
	}
	links := make([]model.ChunkSymbolLink, 0, len(symbolIDs))
	for _, symID := range symbolIDs {
		links = append(links, model.ChunkSymbolLink{
			ChunkID:    chunkID,
			SymbolID:   symID,
			Role:       linkRole,
			Weight:     1.0,
			Provenance: "human_verified",
		})
	}

	// Compute embedding, INT8 quantization, and search_tokens BEFORE opening the SQLite transaction.
	embedText := strings.TrimSpace(chunk.Title + "\n" + chunk.BodyText)
	embedder := g.bridge.Embedder()
	vec, err := embedder.Embed(ctx, embedText)
	if err != nil {
		return nil, fmt.Errorf("embed approved decision chunk %q: %w", chunkID, err)
	}
	chunk.VecF32 = vec
	chunk.Dims = len(vec)
	chunk.EmbedModel = embedder.ModelName()
	if len(chunk.VecF32) > 0 {
		chunk.VecInt8, chunk.VecScale = vector.QuantizeInt8(chunk.VecF32)
	}
	chunk.SearchTokens = dedupJoinedTokens(bm25.Tokenize(chunk.Title + " " + chunk.ContextPrefix + " " + chunk.BodyText))

	if err := g.commitApproveDecisionTx(ctx, pd, chunk, links, approver, reviewNote, now); err != nil {
		return nil, err
	}

	g.bridge.InvalidateSlab()

	rows, err := g.store.GetVectorChunksByIDs([]string{chunkID})
	if err == nil && len(rows) == 1 {
		promoted := rows[0]
		return &promoted, nil
	}
	return &chunk, nil
}

func (g *GovernanceEngine) commitApproveDecisionTx(
	ctx context.Context,
	pd model.PendingDecision,
	chunk model.VectorChunk,
	links []model.ChunkSymbolLink,
	approver, reviewNote string,
	now int64,
) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin approve tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// (a) Verify status == 'pending' and atomically transition to 'approved'.
	res, err := tx.Exec(`UPDATE pending_decisions
		SET status = 'approved', reviewed_at = ?, reviewer = ?, review_note = ?
		WHERE decision_id = ? AND status = 'pending'`,
		now, approver, reviewNote, pd.DecisionID,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions approved: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected approving %q: %w", pd.DecisionID, err)
	}
	if n != 1 {
		return fmt.Errorf("%w: decision %q is no longer pending", ErrInvalidTransition, pd.DecisionID)
	}

	// (b) Upsert into vector_chunks + sync vector_chunks_fts + insert chunk_symbol_links.
	var vecInt8Blob []byte
	if len(chunk.VecInt8) > 0 {
		vecInt8Blob = vector.EncodeInt8s(chunk.VecInt8)
	}
	verified := 0
	if chunk.Verified {
		verified = 1
	}
	var prNum sql.NullInt64
	if chunk.PRNumber != nil {
		prNum = sql.NullInt64{Int64: int64(*chunk.PRNumber), Valid: true}
	}
	var validUntil sql.NullInt64
	if chunk.ValidUntil != nil {
		validUntil = sql.NullInt64{Int64: *chunk.ValidUntil, Valid: true}
	}
	var supersededBy sql.NullString
	if chunk.SupersededBy != "" {
		supersededBy = sql.NullString{String: chunk.SupersededBy, Valid: true}
	}

	if _, err := tx.Exec(`INSERT INTO vector_chunks (
		chunk_id, source_kind, language, title, body_text, verified, created_at,
		embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
		commit_sha, pr_number, valid_from, valid_until, superseded_by, recorded_at,
		author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(chunk_id) DO UPDATE SET
		source_kind      = excluded.source_kind,
		language         = excluded.language,
		title            = excluded.title,
		body_text        = excluded.body_text,
		verified         = excluded.verified,
		created_at       = excluded.created_at,
		embed_model      = excluded.embed_model,
		dims             = excluded.dims,
		vec_f32          = excluded.vec_f32,
		context_prefix   = excluded.context_prefix,
		search_tokens    = excluded.search_tokens,
		source_path      = excluded.source_path,
		commit_sha       = excluded.commit_sha,
		pr_number        = excluded.pr_number,
		valid_from       = excluded.valid_from,
		valid_until      = excluded.valid_until,
		superseded_by    = excluded.superseded_by,
		recorded_at      = excluded.recorded_at,
		author_type      = excluded.author_type,
		rationale_slot   = excluded.rationale_slot,
		linked_code_hash = excluded.linked_code_hash,
		drift_status     = excluded.drift_status,
		vec_int8         = excluded.vec_int8,
		vec_scale        = excluded.vec_scale`,
		chunk.ChunkID, chunk.SourceKind, chunk.Language, chunk.Title, chunk.BodyText,
		verified, chunk.CreatedAt, chunk.EmbedModel, chunk.Dims, encodeFloat32sLE(chunk.VecF32),
		chunk.ContextPrefix, chunk.SearchTokens, chunk.SourcePath,
		chunk.CommitSHA, prNum, chunk.ValidFrom, validUntil, supersededBy, chunk.RecordedAt,
		chunk.AuthorType, chunk.RationaleSlot, chunk.LinkedCodeHash, chunk.DriftStatus, vecInt8Blob, float64(chunk.VecScale),
	); err != nil {
		return fmt.Errorf("upsert vector_chunk %q: %w", chunk.ChunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM vector_chunks_fts WHERE chunk_id = ?`, chunk.ChunkID); err != nil {
		return fmt.Errorf("delete vector_chunks_fts %q: %w", chunk.ChunkID, err)
	}
	if _, err := tx.Exec(`INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens) VALUES (?, ?, ?, ?, ?)`,
		chunk.ChunkID, chunk.SourceKind, chunk.Title, chunk.ContextPrefix, chunk.SearchTokens,
	); err != nil {
		return fmt.Errorf("insert vector_chunks_fts %q: %w", chunk.ChunkID, err)
	}
	for _, l := range links {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO chunk_symbol_links
			(chunk_id, symbol_id, role, weight, provenance) VALUES (?, ?, ?, ?, ?)`,
			l.ChunkID, l.SymbolID, l.Role, l.Weight, l.Provenance,
		); err != nil {
			return fmt.Errorf("insert chunk_symbol_link %q/%q/%q: %w", l.ChunkID, l.SymbolID, l.Role, err)
		}
	}

	// (c) Supersede old chunk if SupersedesChunkID is specified.
	if pd.SupersedesChunkID != "" {
		if _, err := tx.Exec(`UPDATE vector_chunks
			SET valid_until = ?, superseded_by = ?, drift_status = 'superseded'
			WHERE chunk_id = ?`,
			now, chunk.ChunkID, pd.SupersedesChunkID,
		); err != nil {
			return fmt.Errorf("supersede chunk %q: %w", pd.SupersedesChunkID, err)
		}
	}

	// (d) Insert 'approved' into decision_audit_log.
	if err := insertHashedAuditLog(tx, pd.DecisionID, "approved", approver, reviewNote, pd.ContentSHA256, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit approval: %w", err)
	}
	return nil
}

// RejectDecision marks a pending decision as rejected and records an audit event.
func (g *GovernanceEngine) RejectDecision(decisionID, reviewer, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	reviewer = strings.TrimSpace(reviewer)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || reviewer == "" {
		return fmt.Errorf("%w: decision_id and reviewer are required", ErrInvalidInput)
	}

	now := g.opts.NowFn()

	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().Begin()
	if err != nil {
		return fmt.Errorf("begin reject tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	pd, err := queryPendingDecision(tx, decisionID)
	if err != nil {
		return err
	}
	if pd.Status != "pending" {
		return fmt.Errorf("%w: cannot reject decision in status %q", ErrInvalidTransition, pd.Status)
	}

	res, err := tx.Exec(`UPDATE pending_decisions
		SET status = 'rejected', reviewed_at = ?, reviewer = ?, review_note = ?
		WHERE decision_id = ? AND status = 'pending'`,
		now, reviewer, reason, decisionID,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions rejected: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected rejecting %q: %w", decisionID, err)
	}
	if n != 1 {
		return fmt.Errorf("%w: decision %q is no longer pending", ErrInvalidTransition, decisionID)
	}
	if err := insertHashedAuditLog(tx, decisionID, "rejected", reviewer, reason, pd.ContentSHA256, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeDecision removes a promoted decision chunk from vector_chunks, FTS5,
// and chunk_symbol_links, marks pending_decisions as 'revoked', invalidates the
// vector slab, and records a 'revoked' audit event.
func (g *GovernanceEngine) RevokeDecision(decisionID, actor, reason string) error {
	decisionID = strings.TrimSpace(decisionID)
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if decisionID == "" || actor == "" {
		return fmt.Errorf("%w: decision_id and actor are required", ErrInvalidInput)
	}

	if err := g.commitRevokeDecisionTx(decisionID, actor, reason); err != nil {
		return err
	}

	g.bridge.InvalidateSlab()
	return nil
}

func (g *GovernanceEngine) commitRevokeDecisionTx(decisionID, actor, reason string) error {
	now := g.opts.NowFn()

	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().Begin()
	if err != nil {
		return fmt.Errorf("begin revoke tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	pd, err := queryPendingDecision(tx, decisionID)
	if err != nil {
		return err
	}
	if pd.Status != "approved" {
		return fmt.Errorf("%w: cannot revoke decision in status %q", ErrInvalidTransition, pd.Status)
	}

	// (a) Verify status == 'approved' and atomically transition to 'revoked'.
	res, err := tx.Exec(`UPDATE pending_decisions
		SET status = 'revoked', reviewed_at = ?, reviewer = ?, review_note = ?
		WHERE decision_id = ? AND status = 'approved'`,
		now, actor, reason, decisionID,
	)
	if err != nil {
		return fmt.Errorf("update pending_decisions revoked: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected revoking %q: %w", decisionID, err)
	}
	if n != 1 {
		return fmt.Errorf("%w: decision %q is no longer approved", ErrInvalidTransition, decisionID)
	}

	// (b) Restore any chunks superseded by this decision before deleting it,
	// then delete from vector_chunks_fts, chunk_symbol_links, and vector_chunks.
	chunkID := "decision:" + decisionID
	if _, err := tx.Exec(`UPDATE vector_chunks
		SET valid_until = NULL, superseded_by = NULL, drift_status = 'fresh'
		WHERE superseded_by = ?`, chunkID); err != nil {
		return fmt.Errorf("restore superseded chunks for %q: %w", chunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM vector_chunks_fts WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete vector_chunks_fts %q: %w", chunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM chunk_symbol_links WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete chunk_symbol_links %q: %w", chunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM vector_chunks WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete vector_chunk %q: %w", chunkID, err)
	}

	// (c) Insert 'revoked' into decision_audit_log.
	if err := insertHashedAuditLog(tx, decisionID, "revoked", actor, reason, pd.ContentSHA256, now); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit revoke: %w", err)
	}
	return nil
}

// ListAuditLog returns immutable decision_audit_log entries (optionally filtered
// by decisionID), ordered newest first.
func (g *GovernanceEngine) ListAuditLog(decisionID string, limit int) ([]model.DecisionAuditEntry, error) {
	decisionID = strings.TrimSpace(decisionID)
	if limit <= 0 {
		limit = 100
	}

	var (
		rows *sql.Rows
		err  error
	)
	if decisionID != "" {
		rows, err = g.store.DB().Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at
			FROM decision_audit_log WHERE decision_id = ?
			ORDER BY created_at DESC, audit_id DESC LIMIT ?`, decisionID, limit)
	} else {
		rows, err = g.store.DB().Query(`SELECT audit_id, decision_id, action, actor, reason, content_sha256, created_at
			FROM decision_audit_log
			ORDER BY created_at DESC, audit_id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list decision_audit_log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.DecisionAuditEntry
	for rows.Next() {
		var e model.DecisionAuditEntry
		if err := rows.Scan(&e.AuditID, &e.DecisionID, &e.Action, &e.Actor, &e.Reason, &e.ContentSHA256, &e.CreatedAt); err != nil {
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
// the cryptographic hash chain (prev_hash, payload_sha256, entry_hash).
// Legacy pre-v2.6 rows with empty hash fields prior to the first chained entry
// are skipped.
func (g *GovernanceEngine) VerifyAuditChain() error {
	rows, err := g.store.DB().Query(`SELECT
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
		var (
			auditID       int64
			decisionID    string
			action        string
			actor         string
			reason        string
			contentSHA256 string
			createdAt     int64
			prevHash      string
			entryHash     string
			payloadSHA    string
		)
		if err := rows.Scan(
			&auditID, &decisionID, &action, &actor, &reason, &contentSHA256, &createdAt,
			&prevHash, &entryHash, &payloadSHA,
		); err != nil {
			return fmt.Errorf("scan decision_audit_log row: %w", err)
		}
		if !seenHashed && entryHash == "" && prevHash == "" && payloadSHA == "" {
			continue
		}
		seenHashed = true
		if prevHash != expectedPrev {
			return fmt.Errorf("governance: audit chain broken at audit_id %d: prev_hash %q != expected %q",
				auditID, prevHash, expectedPrev)
		}
		wantPayload := computeAuditPayloadSHA256(reason, contentSHA256)
		if payloadSHA != wantPayload {
			return fmt.Errorf("governance: audit payload tamper detected at audit_id %d: payload_sha256 mismatch", auditID)
		}
		wantEntry := computeAuditEntryHash(prevHash, decisionID, action, actor, createdAt, payloadSHA)
		if entryHash != wantEntry {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: entry_hash mismatch", auditID)
		}
		expectedPrev = entryHash
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate decision_audit_log for chain verification: %w", err)
	}
	return nil
}

// PrepareCommitRationale gathers impacted symbols, 1-hop callers/callees blast
// radius, active constrains/policy chunks, and past fixes_regression commits,
// returning a structured brief so agents write rich PR/commit/ADR rationale.
func (g *GovernanceEngine) PrepareCommitRationale(ctx context.Context, symbolIDs []string, changedFiles []string) (*CommitRationaleBrief, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	vg, err := g.resolveViewGen()
	if err != nil {
		return nil, err
	}

	targetIDs := dedupCleanStrings(symbolIDs)
	if len(targetIDs) == 0 && len(changedFiles) > 0 {
		for _, cf := range changedFiles {
			norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(cf), "./"))
			if norm == "" {
				continue
			}
			syms, err := loadSymbolsByFilePath(g.store, vg, norm)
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
		targetIDs = dedupCleanStrings(targetIDs)
	}

	brief := &CommitRationaleBrief{
		ImpactedSymbols:   []RationaleSymbolSummary{},
		DirectCallers:     []RationaleSymbolSummary{},
		DirectCallees:     []RationaleSymbolSummary{},
		ActiveConstraints: []RationaleConstraintSummary{},
		PastRegressions:   []RationaleRegressionSummary{},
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

	for _, id := range targetIDs {
		sym, ok, err := g.store.GetSymbolByID(vg, id)
		if err != nil {
			return nil, fmt.Errorf("load symbol %q: %w", id, err)
		}
		if !ok {
			continue
		}
		brief.ImpactedSymbols = append(brief.ImpactedSymbols, toRationaleSymbolSummary(sym))
		addQueryID(sym.SymbolID)

		callers, err := g.store.GetCallers(vg, sym.SymPK, true, 50)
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

		callees, err := g.store.GetCallees(vg, sym.SymPK, true, 50)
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

	if len(queryIDs) > 0 {
		rationales, err := g.bridge.GetConstraintsForSymbols(queryIDs)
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

func (g *GovernanceEngine) resolveViewGen() (int64, error) {
	vg, err := g.store.ActiveViewGen()
	if err != nil {
		return 0, fmt.Errorf("resolve active view_gen: %w", err)
	}
	if vg == 0 {
		return 1, nil
	}
	return vg, nil
}

func (g *GovernanceEngine) verifySymbolIDs(symbolIDs []string) (int64, error) {
	if len(symbolIDs) == 0 {
		return 0, fmt.Errorf("%w: at least one anchored symbol_id is required", ErrInvalidSymbolAnchor)
	}
	vg, err := g.resolveViewGen()
	if err != nil {
		return 0, err
	}
	for _, id := range symbolIDs {
		if id == "" {
			return 0, fmt.Errorf("%w: empty symbol_id", ErrInvalidSymbolAnchor)
		}
		_, ok, err := g.store.GetSymbolByID(vg, id)
		if err != nil {
			return 0, fmt.Errorf("verify symbol_id %q: %w", id, err)
		}
		if !ok {
			return 0, fmt.Errorf("%w: %q not found in active view_gen %d", ErrInvalidSymbolAnchor, id, vg)
		}
	}
	return vg, nil
}

func (g *GovernanceEngine) recordBlockedPoisoning(
	symbolIDs []string,
	supersedesID, sourcePath, commitSHA, proposer, contentSHA, rule string,
	now int64,
) error {
	decisionID, err := newDecisionID(contentSHA)
	if err != nil {
		return err
	}
	symJSON, _ := json.Marshal(symbolIDs)

	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO pending_decisions (
		decision_id, title, body_text, rationale_slot, symbol_ids_json,
		supersedes_chunk_id, source_path, commit_sha, proposer, status,
		conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
	) VALUES (?, ?, '[REDACTED_BLOCKED_PAYLOAD]', 'constraint', ?, ?, ?, ?, ?, 'rejected', '[]', ?, ?, ?, 'anti_poisoning_gate', ?)`,
		decisionID, "BLOCKED: "+rule, string(symJSON),
		supersedesID, sourcePath, commitSHA, proposer,
		contentSHA, now, now, "blocked by Gate 2: "+rule,
	); err != nil {
		return err
	}
	if err := insertHashedAuditLog(tx, decisionID, "blocked_poisoning", proposer, "matched rule "+rule, contentSHA, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *GovernanceEngine) recordAuditEventTx(decisionID, action, actor, reason, contentSHA string, now int64) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()

	tx, err := g.store.DB().Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertHashedAuditLog(tx, decisionID, action, actor, reason, contentSHA, now); err != nil {
		return err
	}
	return tx.Commit()
}

type auditPayload struct {
	Reason        string `json:"reason"`
	ContentSHA256 string `json:"content_sha256"`
}

func insertHashedAuditLog(tx *sql.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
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

func (g *GovernanceEngine) getPendingDecision(decisionID string) (model.PendingDecision, error) {
	return queryPendingDecision(g.store.DB(), decisionID)
}

func queryPendingDecision(q interface{ QueryRow(string, ...any) *sql.Row }, decisionID string) (model.PendingDecision, error) {
	row := q.QueryRow(`SELECT
		decision_id, title, body_text, rationale_slot, symbol_ids_json,
		supersedes_chunk_id, source_path, commit_sha, proposer, status,
		conflict_warnings_json, content_sha256, created_at, reviewed_at, reviewer, review_note
		FROM pending_decisions WHERE decision_id = ? LIMIT 1`, decisionID)
	pd, err := scanPendingDecision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PendingDecision{}, fmt.Errorf("%w: %s", ErrDecisionNotFound, decisionID)
	}
	if err != nil {
		return model.PendingDecision{}, fmt.Errorf("load pending_decision %q: %w", decisionID, err)
	}
	return pd, nil
}

func (g *GovernanceEngine) computePrimaryAnchorMetadata(vg int64, primarySymID string) (codeHash, lang, filePath string) {
	sym, ok, err := g.store.GetSymbolByID(vg, primarySymID)
	if err != nil || !ok {
		return "", "", ""
	}
	lang = sym.Language
	filePath = sym.FilePath
	if sym.FileID <= 0 {
		return "", lang, filePath
	}
	fb, fbOK, err := g.store.GetFileBlob(vg, sym.FileID)
	if err != nil || !fbOK {
		return "", lang, filePath
	}
	if filePath == "" {
		filePath = fb.FilePath
	}
	if h := SymbolBodyHash(fb.Content, fb.LineOffsets, sym); h != "" {
		return h, lang, filePath
	}
	return fb.SHA256, lang, filePath
}

func scanPendingDecision(sc interface{ Scan(dest ...any) error }) (model.PendingDecision, error) {
	var pd model.PendingDecision
	var reviewedAt sql.NullInt64
	if err := sc.Scan(
		&pd.DecisionID, &pd.Title, &pd.BodyText, &pd.RationaleSlot, &pd.SymbolIDsJSON,
		&pd.SupersedesChunkID, &pd.SourcePath, &pd.CommitSHA, &pd.Proposer, &pd.Status,
		&pd.ConflictWarningsJSON, &pd.ContentSHA256, &pd.CreatedAt, &reviewedAt, &pd.Reviewer, &pd.ReviewNote,
	); err != nil {
		return pd, err
	}
	if reviewedAt.Valid {
		v := reviewedAt.Int64
		pd.ReviewedAt = &v
	}
	return pd, nil
}

func formatSanitizerRuleNames(findings []sanitizer.Finding) string {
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

func composeDecisionBody(req StageDecisionRequest) string {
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

func resolveRationaleSlot(req StageDecisionRequest) string {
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

func computeDecisionContentSHA256(title, body string, symbolIDs []string) string {
	sorted := append([]string(nil), symbolIDs...)
	sort.Strings(sorted)
	payload := title + "\n" + body + "\n" + strings.Join(sorted, ",")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func newDecisionID(contentSHA string) (string, error) {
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

func dedupCleanStrings(in []string) []string {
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

func firstLineSummary(s string, maxLen int) string {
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

func formatDecisionContextPrefix(decisionID, sourcePath string, symbolIDs []string) string {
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

func encodeFloat32sLE(vals []float32) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func dedupJoinedTokens(tokens []string) string {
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
