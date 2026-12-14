package ext

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	// DefaultMaxPendingPerProposer caps pending governance decisions per proposer.
	DefaultMaxPendingPerProposer = 50
	// DefaultMaxTotalPending caps total pending governance decisions across all proposers.
	DefaultMaxTotalPending = 200
	maxAssertionScanLimit  = 100000
)

type publicCodeError struct {
	code string
	msg  string
}

func (e *publicCodeError) Error() string      { return e.msg }
func (e *publicCodeError) PublicCode() string { return e.code }

var (
	// ErrProposalQuarantined is returned when Sanitizer flags a prompt injection,
	// secret leak, BiDi spoofing, or smuggling threat inside a proposal.
	ErrProposalQuarantined error = &publicCodeError{
		code: "proposal_quarantined",
		msg:  "ext: proposal quarantined due to security policy findings",
	}
	// ErrProposalRejected is returned when a proposal fails structural or policy validation.
	ErrProposalRejected error = &publicCodeError{
		code: "proposal_rejected",
		msg:  "ext: proposal rejected",
	}
	// ErrCoreConceptProtected is returned when a proposal attempts to overwrite
	// one of the immutable Core 20 Ontology Concept IDs.
	ErrCoreConceptProtected = fmt.Errorf("%w: core concept ID cannot be overwritten", ErrProposalRejected)
	// ErrVerifiedOntologyProtected is returned when a proposal attempts to overwrite
	// or downgrade an existing verified or approved ontology concept or assertion.
	ErrVerifiedOntologyProtected = fmt.Errorf("%w: verified ontology entry cannot be overwritten", ErrProposalRejected)
	// ErrPendingRateLimit is returned when pending governance proposals exceed
	// the configured per-proposer or global rate-limit cap.
	ErrPendingRateLimit = fmt.Errorf("%w: pending decision rate limit exceeded", ErrProposalRejected)
)

// coreConceptIDs enumerates the immutable Core 20 Ontology Concept IDs that
// external extensions and packs must never redefine or overwrite.
var coreConceptIDs = map[string]struct{}{
	"project":              {},
	"dataset":              {},
	"source-snapshot":      {},
	"source-file":          {},
	"code-symbol":          {},
	"vector-chunk":         {},
	"document-section":     {},
	"claim":                {},
	"evidence-span":        {},
	"semantic-assertion":   {},
	"concept":              {},
	"term":                 {},
	"requirement":          {},
	"acceptance-criterion": {},
	"test-case":            {},
	"test-run":             {},
	"policy":               {},
	"evidence-pack":        {},
	"patch-attempt":        {},
	"criterion-decision":   {},
}

// IsCoreConceptID reports whether id matches one of the protected Core 20
// Ontology Concept IDs (case-insensitive, NFKC-normalized, and diacritic-folded
// after trimming whitespace).
func IsCoreConceptID(id string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(id))
	if trimmed == "" {
		return false
	}
	if _, ok := coreConceptIDs[trimmed]; ok {
		return true
	}
	normed, _ := sanitizer.Normalize(trimmed)
	normed = strings.ToLower(strings.TrimSpace(normed))
	if _, ok := coreConceptIDs[normed]; ok {
		return true
	}
	folded := strings.TrimSpace(stripCombiningMarks(normed))
	_, ok := coreConceptIDs[folded]
	return ok
}

func stripCombiningMarks(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
}

// QuarantineProposalSink enforces ADR-05 (Proposal-Only Contract): every
// extension proposal is sanitized before entering pending governance or
// quarantined ontology storage, and ActiveInRetrieval is always forced false.
type QuarantineProposalSink struct {
	gov                   spi.GovernanceStore
	onto                  spi.OntologyStore
	san                   *sanitizer.Sanitizer
	now                   func() time.Time
	decisionMu            sync.Mutex
	ontoMu                sync.Mutex
	MaxPendingPerProposer int
	MaxTotalPending       int
}

// Compile-time contract assertion.
var _ ProposalSink = (*QuarantineProposalSink)(nil)

// NewQuarantineProposalSink constructs a QuarantineProposalSink backed by gov,
// optional onto, and san (defaulting to sanitizer.Default() when nil).
func NewQuarantineProposalSink(gov spi.GovernanceStore, onto spi.OntologyStore, san *sanitizer.Sanitizer) *QuarantineProposalSink {
	if san == nil {
		san = sanitizer.Default()
	}
	return &QuarantineProposalSink{
		gov:                   gov,
		onto:                  onto,
		san:                   san,
		now:                   time.Now,
		MaxPendingPerProposer: DefaultMaxPendingPerProposer,
		MaxTotalPending:       DefaultMaxTotalPending,
	}
}

// WithPendingLimits configures the per-proposer and global pending decision
// caps and returns s for fluent chaining. Non-positive limits keep the current cap.
func (s *QuarantineProposalSink) WithPendingLimits(perProposer, total int) *QuarantineProposalSink {
	if s == nil {
		return nil
	}
	if perProposer > 0 {
		s.MaxPendingPerProposer = perProposer
	}
	if total > 0 {
		s.MaxTotalPending = total
	}
	return s
}

// Submit sanitizes all text fields of proposal, rejects Core 20 Concept ID
// overwrites, forces ActiveInRetrieval=false, and persists clean proposals
// strictly in pending/quarantined state.
func (s *QuarantineProposalSink) Submit(ctx context.Context, proposer string, proposal KnowledgeProposal) (ProposalReceipt, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return rejectedReceipt("", err.Error()), err
		}
	}
	if s == nil {
		return rejectedReceipt("", "sink is nil"), fmt.Errorf("%w: sink is nil", ErrProposalRejected)
	}

	// Enforce ADR-05 fail-closed: callers can never activate proposals directly.
	proposal.ActiveInRetrieval = false

	cleanProposer := strings.TrimSpace(proposer)
	if cleanProposer == "" {
		cleanProposer = "untrusted_extension"
	}

	switch strings.ToLower(strings.TrimSpace(proposal.ProposalType)) {
	case "decision":
		return s.submitDecision(cleanProposer, proposal.Decision)
	case "concept":
		return s.submitConcept(cleanProposer, proposal.Concept)
	case "assertion":
		return s.submitAssertion(cleanProposer, proposal.Assertion)
	default:
		return rejectedReceipt("", "unsupported proposal_type"),
			fmt.Errorf("%w: unsupported proposal_type %q", ErrProposalRejected, proposal.ProposalType)
	}
}

func (s *QuarantineProposalSink) submitDecision(proposer string, d *ProposedDecision) (ProposalReceipt, error) {
	if d == nil {
		return rejectedReceipt("", "decision payload is required"),
			fmt.Errorf("%w: decision payload is required", ErrProposalRejected)
	}
	decisionID := strings.TrimSpace(d.DecisionID)
	title := strings.TrimSpace(d.Title)
	bodyText := strings.TrimSpace(d.BodyText)
	if decisionID == "" || (title == "" && bodyText == "") {
		return rejectedReceipt(decisionID, "decision_id and title or body_text are required"),
			fmt.Errorf("%w: decision_id and title or body_text are required", ErrProposalRejected)
	}

	fields := make([]string, 0, 8+len(d.SymbolIDs))
	fields = append(fields,
		proposer,
		decisionID,
		title,
		bodyText,
		d.RationaleSlot,
		d.SupersedesChunkID,
		d.SourcePath,
		d.CommitSHA,
	)
	fields = append(fields, d.SymbolIDs...)

	scanRes := s.effectiveSanitizer().ScanFields(fields...)
	if scanRes.Blocked || scanRes.HasControlSpoofing {
		return quarantinedReceipt(decisionID, scanRes)
	}

	if s.gov == nil {
		return rejectedReceipt(decisionID, "governance store unavailable"),
			fmt.Errorf("%w: governance store unavailable", ErrProposalRejected)
	}

	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()

	if receipt, err := s.checkPendingRateLimit(proposer, decisionID); err != nil {
		return receipt, err
	}

	symIDs := d.SymbolIDs
	if symIDs == nil {
		symIDs = []string{}
	}
	symIDsBytes, err := json.Marshal(symIDs)
	if err != nil {
		return rejectedReceipt(decisionID, "marshal symbol_ids failed"),
			fmt.Errorf("%w: marshal symbol_ids: %v", ErrProposalRejected, err)
	}

	if bodyText == "" {
		bodyText = title
	}
	govProp := spi.GovernanceProposal{
		DecisionID:           decisionID,
		Title:                title,
		BodyText:             bodyText,
		RationaleSlot:        strings.TrimSpace(d.RationaleSlot),
		SymbolIDsJSON:        string(symIDsBytes),
		SupersedesChunkID:    strings.TrimSpace(d.SupersedesChunkID),
		SourcePath:           strings.TrimSpace(d.SourcePath),
		CommitSHA:            strings.TrimSpace(d.CommitSHA),
		Proposer:             proposer,
		Status:               "pending",
		ConflictWarningsJSON: "[]",
		ContentSHA256:        scanRes.ContentSHA256,
		CreatedAt:            s.nowUnix(),
	}
	if err := s.gov.ProposeDecision(govProp); err != nil {
		return rejectedReceipt(decisionID, "persist pending decision failed"),
			fmt.Errorf("%w: %v", ErrProposalRejected, err)
	}

	return ProposalReceipt{
		ProposalID:        decisionID,
		Status:            "pending",
		ActiveInRetrieval: false,
	}, nil
}

func (s *QuarantineProposalSink) submitConcept(proposer string, c *ProposedConcept) (ProposalReceipt, error) {
	if c == nil {
		return rejectedReceipt("", "concept payload is required"),
			fmt.Errorf("%w: concept payload is required", ErrProposalRejected)
	}
	conceptID := strings.TrimSpace(c.ConceptID)
	name := strings.TrimSpace(c.Name)
	kind := strings.TrimSpace(c.Kind)
	if conceptID == "" || name == "" {
		return rejectedReceipt(conceptID, "concept_id and name are required"),
			fmt.Errorf("%w: concept_id and name are required", ErrProposalRejected)
	}

	fields := make([]string, 0, 6+len(c.Terms))
	fields = append(fields, proposer, conceptID, name, kind, c.Description, c.ParentID)
	fields = append(fields, c.Terms...)

	scanRes := s.effectiveSanitizer().ScanFields(fields...)
	if scanRes.Blocked || scanRes.HasControlSpoofing {
		return quarantinedReceipt(conceptID, scanRes)
	}

	if IsCoreConceptID(conceptID) {
		return ProposalReceipt{
			ProposalID:        conceptID,
			Status:            "rejected",
			ActiveInRetrieval: false,
			Warnings:          []string{"core_concept_protected"},
		}, fmt.Errorf("%w: %q", ErrCoreConceptProtected, conceptID)
	}

	if s.onto == nil {
		return rejectedReceipt(conceptID, "ontology store unavailable"),
			fmt.Errorf("%w: ontology store unavailable", ErrProposalRejected)
	}

	attrs := map[string]any{
		"provenance":     string(sanitizer.TrustLLMProposedQuarantined),
		"proposer":       proposer,
		"content_sha256": scanRes.ContentSHA256,
	}
	if len(c.Terms) > 0 {
		attrs["terms"] = c.Terms
	}
	attrsBytes, err := json.Marshal(attrs)
	if err != nil {
		return rejectedReceipt(conceptID, "marshal concept attrs failed"),
			fmt.Errorf("%w: marshal concept attrs: %v", ErrProposalRejected, err)
	}

	s.ontoMu.Lock()
	defer s.ontoMu.Unlock()

	existing, exists, err := s.onto.GetConcept(conceptID)
	if err != nil {
		return rejectedReceipt(conceptID, "lookup existing concept failed"),
			fmt.Errorf("%w: get concept %q: %v", ErrProposalRejected, conceptID, err)
	}
	if exists && isProtectedOntologyStatus(existing.Status) {
		return rejectedReceipt(conceptID, "verified_ontology_protected"),
			fmt.Errorf("%w: concept %q has status %q", ErrVerifiedOntologyProtected, conceptID, strings.ToLower(strings.TrimSpace(existing.Status)))
	}

	nowUnix := s.nowUnix()
	err = s.onto.UpsertConcept(spi.OntologyConcept{
		ConceptID:   conceptID,
		Name:        name,
		Kind:        kind,
		Description: strings.TrimSpace(c.Description),
		ParentID:    strings.TrimSpace(c.ParentID),
		Status:      "pending",
		AttrsJSON:   string(attrsBytes),
		CreatedAt:   nowUnix,
		UpdatedAt:   nowUnix,
	})
	if err != nil {
		return rejectedReceipt(conceptID, "persist concept failed"),
			fmt.Errorf("%w: %v", ErrProposalRejected, err)
	}

	return ProposalReceipt{
		ProposalID:        conceptID,
		Status:            "pending",
		ActiveInRetrieval: false,
	}, nil
}

func (s *QuarantineProposalSink) submitAssertion(proposer string, a *ProposedAssertion) (ProposalReceipt, error) {
	if a == nil {
		return rejectedReceipt("", "assertion payload is required"),
			fmt.Errorf("%w: assertion payload is required", ErrProposalRejected)
	}
	assertionID := strings.TrimSpace(a.AssertionID)
	conceptID := strings.TrimSpace(a.ConceptID)
	symbolID := strings.TrimSpace(a.SymbolID)
	predicate := strings.TrimSpace(a.Predicate)
	if assertionID == "" || conceptID == "" || symbolID == "" || predicate == "" {
		return rejectedReceipt(assertionID, "assertion_id, concept_id, symbol_id, and predicate are required"),
			fmt.Errorf("%w: assertion_id, concept_id, symbol_id, and predicate are required", ErrProposalRejected)
	}
	if math.IsNaN(a.Confidence) || math.IsInf(a.Confidence, 0) || a.Confidence < 0 || a.Confidence > 1 {
		return rejectedReceipt(assertionID, "confidence must be within [0, 1]"),
			fmt.Errorf("%w: invalid confidence %v", ErrProposalRejected, a.Confidence)
	}

	scanRes := s.effectiveSanitizer().ScanFields(
		proposer,
		assertionID,
		conceptID,
		symbolID,
		predicate,
		a.Evidence,
	)
	if scanRes.Blocked || scanRes.HasControlSpoofing {
		return quarantinedReceipt(assertionID, scanRes)
	}

	if s.onto == nil {
		return rejectedReceipt(assertionID, "ontology store unavailable"),
			fmt.Errorf("%w: ontology store unavailable", ErrProposalRejected)
	}

	s.ontoMu.Lock()
	defer s.ontoMu.Unlock()

	existing, exists, err := findAssertionByID(s.onto, assertionID, symbolID)
	if err != nil {
		return rejectedReceipt(assertionID, "lookup existing assertion failed"),
			fmt.Errorf("%w: lookup assertion %q: %v", ErrProposalRejected, assertionID, err)
	}
	if exists && isProtectedOntologyStatus(existing.Status) {
		return rejectedReceipt(assertionID, "verified_ontology_protected"),
			fmt.Errorf("%w: assertion %q has status %q", ErrVerifiedOntologyProtected, assertionID, strings.ToLower(strings.TrimSpace(existing.Status)))
	}

	err = s.onto.UpsertAssertion(spi.OntologyAssertion{
		AssertionID: assertionID,
		ConceptID:   conceptID,
		SymbolID:    symbolID,
		Predicate:   predicate,
		Confidence:  a.Confidence,
		Provenance:  string(sanitizer.TrustLLMProposedQuarantined),
		Evidence:    strings.TrimSpace(a.Evidence),
		Status:      "pending",
		DriftStatus: "fresh",
		CreatedAt:   s.nowUnix(),
	})
	if err != nil {
		return rejectedReceipt(assertionID, "persist assertion failed"),
			fmt.Errorf("%w: %v", ErrProposalRejected, err)
	}

	return ProposalReceipt{
		ProposalID:        assertionID,
		Status:            "pending",
		ActiveInRetrieval: false,
	}, nil
}

func (s *QuarantineProposalSink) checkPendingRateLimit(proposer, decisionID string) (ProposalReceipt, error) {
	perProposerLimit, totalLimit := s.effectivePendingLimits()
	pending, err := s.gov.ListPendingDecisions("pending", totalLimit+1)
	if err != nil {
		return rejectedReceipt(decisionID, "check pending decision quota failed"),
			fmt.Errorf("%w: list pending decisions: %v", ErrProposalRejected, err)
	}
	if len(pending) >= totalLimit {
		return rejectedReceipt(decisionID, "pending_rate_limit"),
			fmt.Errorf("%w: global pending limit (%d) reached", ErrPendingRateLimit, totalLimit)
	}
	proposerCount := 0
	for _, p := range pending {
		if p.Proposer == proposer {
			proposerCount++
			if proposerCount >= perProposerLimit {
				return rejectedReceipt(decisionID, "pending_rate_limit"),
					fmt.Errorf("%w: proposer %q pending limit (%d) reached", ErrPendingRateLimit, proposer, perProposerLimit)
			}
		}
	}
	return ProposalReceipt{}, nil
}

func (s *QuarantineProposalSink) effectivePendingLimits() (perProposer, total int) {
	perProposer = s.MaxPendingPerProposer
	if perProposer <= 0 {
		perProposer = DefaultMaxPendingPerProposer
	}
	total = s.MaxTotalPending
	if total <= 0 {
		total = DefaultMaxTotalPending
	}
	return perProposer, total
}

func (s *QuarantineProposalSink) effectiveSanitizer() *sanitizer.Sanitizer {
	if s.san != nil {
		return s.san
	}
	return sanitizer.Default()
}

func (s *QuarantineProposalSink) nowUnix() int64 {
	if s.now != nil {
		return s.now().UTC().Unix()
	}
	return time.Now().UTC().Unix()
}

type assertionGetter interface {
	GetAssertion(assertionID string) (spi.OntologyAssertion, bool, error)
}

func findAssertionByID(onto spi.OntologyStore, assertionID, symbolID string) (spi.OntologyAssertion, bool, error) {
	if g, ok := onto.(assertionGetter); ok {
		return g.GetAssertion(assertionID)
	}
	all, err := onto.ListAssertions("all", maxAssertionScanLimit)
	if err != nil {
		return spi.OntologyAssertion{}, false, err
	}
	for _, a := range all {
		if strings.TrimSpace(a.AssertionID) == assertionID {
			return a, true, nil
		}
	}
	if symbolID != "" {
		bySym, err := onto.ListAssertionsForSymbol(symbolID)
		if err != nil {
			return spi.OntologyAssertion{}, false, err
		}
		for _, a := range bySym {
			if strings.TrimSpace(a.AssertionID) == assertionID {
				return a, true, nil
			}
		}
	}
	return spi.OntologyAssertion{}, false, nil
}

func isProtectedOntologyStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "verified", "approved":
		return true
	default:
		return false
	}
}

func quarantinedReceipt(proposalID string, res sanitizer.Result) (ProposalReceipt, error) {
	warnings := make([]string, 0, len(res.Findings)+1)
	seen := make(map[string]struct{}, len(res.Findings)+1)
	for _, f := range res.Findings {
		tag := f.Rule
		if tag == "" {
			tag = f.Category
		}
		if f.ViaEncoding != "" {
			tag = tag + " (via " + f.ViaEncoding + ")"
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		warnings = append(warnings, tag)
	}
	if res.HasControlSpoofing {
		if _, ok := seen["bidi_spoofing:override"]; !ok {
			warnings = append(warnings, "bidi_spoofing:override")
		}
	}
	return ProposalReceipt{
		ProposalID:        proposalID,
		Status:            "quarantined_untrusted",
		ActiveInRetrieval: false,
		Warnings:          warnings,
	}, fmt.Errorf("%w: %s", ErrProposalQuarantined, strings.Join(warnings, "; "))
}

func rejectedReceipt(proposalID, warning string) ProposalReceipt {
	var warnings []string
	if warning != "" {
		warnings = []string{warning}
	}
	return ProposalReceipt{
		ProposalID:        proposalID,
		Status:            "rejected",
		ActiveInRetrieval: false,
		Warnings:          warnings,
	}
}
