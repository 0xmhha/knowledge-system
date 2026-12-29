package viewerapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

type ontologyTermDTO struct {
	TermID    string `json:"term_id"`
	ConceptID string `json:"concept_id"`
	Lang      string `json:"lang"`
	Value     string `json:"value"`
	Preferred bool   `json:"preferred"`
}

type ontologyConceptDTO struct {
	ConceptID   string            `json:"concept_id"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	Description string            `json:"description,omitempty"`
	ParentID    string            `json:"parent_id,omitempty"`
	PackID      string            `json:"pack_id,omitempty"`
	PackVersion string            `json:"pack_version,omitempty"`
	Status      string            `json:"status"`
	ReviewedBy  string            `json:"reviewed_by,omitempty"`
	AttrsJSON   string            `json:"attrs_json,omitempty"`
	CreatedAt   int64             `json:"created_at"`
	UpdatedAt   int64             `json:"updated_at"`
	Terms       []ontologyTermDTO `json:"terms"`
}

type ontologyRequirementDTO struct {
	RequirementID  string `json:"requirement_id"`
	PackID         string `json:"pack_id,omitempty"`
	Title          string `json:"title"`
	Statement      string `json:"statement,omitempty"`
	Status         string `json:"status"`
	ConceptIDsJSON string `json:"concept_ids_json,omitempty"`
	CriteriaJSON   string `json:"criteria_json,omitempty"`
	ReviewedBy     string `json:"reviewed_by,omitempty"`
	CreatedAt      int64  `json:"created_at"`
}

type ontologyEvidenceSpanDTO struct {
	EvidenceID    string `json:"evidence_id"`
	Kind          string `json:"kind"`
	Path          string `json:"path"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	SymbolID      string `json:"symbol_id,omitempty"`
	ChunkID       string `json:"chunk_id,omitempty"`
	CreatedAt     int64  `json:"created_at"`
}

type ontologyAssertionDTO struct {
	AssertionID  string                   `json:"assertion_id"`
	ConceptID    string                   `json:"concept_id"`
	SymbolID     string                   `json:"symbol_id,omitempty"`
	ObjectID     string                   `json:"object_id,omitempty"`
	Predicate    string                   `json:"predicate"`
	Confidence   float64                  `json:"confidence"`
	Provenance   string                   `json:"provenance,omitempty"`
	Evidence     string                   `json:"evidence,omitempty"`
	EvidenceID   string                   `json:"evidence_id,omitempty"`
	Status       string                   `json:"status"`
	DriftStatus  string                   `json:"drift_status"`
	ReviewedBy   string                   `json:"reviewed_by,omitempty"`
	CreatedAt    int64                    `json:"created_at"`
	EvidenceSpan *ontologyEvidenceSpanDTO `json:"evidence_span,omitempty"`
}

type governanceProposalDTO struct {
	DecisionID           string `json:"decision_id"`
	Title                string `json:"title"`
	BodyText             string `json:"body_text"`
	RationaleSlot        string `json:"rationale_slot,omitempty"`
	SymbolIDsJSON        string `json:"symbol_ids_json,omitempty"`
	SupersedesChunkID    string `json:"supersedes_chunk_id,omitempty"`
	SourcePath           string `json:"source_path,omitempty"`
	CommitSHA            string `json:"commit_sha,omitempty"`
	Proposer             string `json:"proposer,omitempty"`
	Status               string `json:"status"`
	ConflictWarningsJSON string `json:"conflict_warnings_json,omitempty"`
	ContentSHA256        string `json:"content_sha256,omitempty"`
	CreatedAt            int64  `json:"created_at"`
	ReviewedAt           *int64 `json:"reviewed_at,omitempty"`
	Reviewer             string `json:"reviewer,omitempty"`
	ReviewNote           string `json:"review_note,omitempty"`
}

type governanceAuditEntryDTO struct {
	AuditID       int64  `json:"audit_id"`
	DecisionID    string `json:"decision_id"`
	Action        string `json:"action"`
	Actor         string `json:"actor,omitempty"`
	Reason        string `json:"reason,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	PrevHash      string `json:"prev_hash,omitempty"`
	EntryHash     string `json:"entry_hash,omitempty"`
	PayloadSHA256 string `json:"payload_sha256,omitempty"`
}

// auditChainStatus says what the verification of the audit log hash chain found.
type auditChainStatus string

const (
	// auditChainVerified means that every hash-chained entry was verified.
	auditChainVerified auditChainStatus = "verified"
	// auditChainInvalid means that verification failed.
	auditChainInvalid auditChainStatus = "invalid"
	// auditChainEmpty means that the log has no hash-chained entry to verify.
	auditChainEmpty auditChainStatus = "empty"
	// auditChainUnavailable means that the server has no audit log.
	auditChainUnavailable auditChainStatus = "unavailable"
)

const (
	// auditChainUnavailableMessage tells clients that only read chain_valid why
	// it is false when there is no audit log.
	auditChainUnavailableMessage = "no audit log is configured, nothing was verified"
	// wholeTable is a list limit that no table reaches.
	wholeTable = math.MaxInt32
)

type governanceAuditLogDTO struct {
	Entries []governanceAuditEntryDTO `json:"entries"`
	// Total counts Entries. TotalMatching also counts the entries that the
	// filter matches but the limit left out.
	Total         int `json:"total"`
	TotalMatching int `json:"total_matching"`
	// ChainValid is true when verification ran and found no error, also for an
	// empty log. ChainStatus tells these two cases apart.
	ChainValid  bool             `json:"chain_valid"`
	ChainStatus auditChainStatus `json:"chain_status"`
	// ChainEntries counts the verified entries of the whole log, regardless of
	// the filter and limit that apply to Entries.
	ChainEntries int    `json:"chain_entries"`
	ChainError   string `json:"chain_error,omitempty"`
}

// firstRows returns the rows that limit allows in a response. Handlers read the
// whole table and cut it here, because the stores cannot count without listing.
func firstRows[T any](rows []T, limit int) []T {
	return rows[:min(limit, len(rows))]
}

// writeRows sends rows under key. "total" counts them; "total_matching" also
// counts the rows that the filter matches but the limit left out.
func writeRows[T any](w http.ResponseWriter, key string, rows []T, matching int) {
	writeJSON(w, http.StatusOK, map[string]any{
		key:              rows,
		"total":          len(rows),
		"total_matching": matching,
	})
}

func (s *Server) handleOntologyConcepts(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeRows(w, "concepts", []ontologyConceptDTO{}, 0)
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 500, 5000)

	concepts, err := s.cfg.Ontology.ListConcepts(kind, wholeTable)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_concepts", err)
		return
	}
	terms, err := s.cfg.Ontology.ListAllTerms()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_terms", err)
		return
	}
	termsByConcept := make(map[string][]ontologyTermDTO)
	for _, t := range terms {
		termsByConcept[t.ConceptID] = append(termsByConcept[t.ConceptID], ontologyTermDTO{
			TermID:    t.TermID,
			ConceptID: t.ConceptID,
			Lang:      t.Lang,
			Value:     t.Value,
			Preferred: t.Preferred,
		})
	}

	page := firstRows(concepts, limit)
	out := make([]ontologyConceptDTO, 0, len(page))
	for _, c := range page {
		tList := termsByConcept[c.ConceptID]
		if tList == nil {
			tList = []ontologyTermDTO{}
		}
		out = append(out, ontologyConceptDTO{
			ConceptID:   c.ConceptID,
			Name:        c.Name,
			Kind:        c.Kind,
			Description: c.Description,
			ParentID:    c.ParentID,
			PackID:      c.PackID,
			PackVersion: c.PackVersion,
			Status:      c.Status,
			ReviewedBy:  c.ReviewedBy,
			AttrsJSON:   c.AttrsJSON,
			CreatedAt:   c.CreatedAt,
			UpdatedAt:   c.UpdatedAt,
			Terms:       tList,
		})
	}
	writeRows(w, "concepts", out, len(concepts))
}

func (s *Server) handleOntologyRequirements(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeRows(w, "requirements", []ontologyRequirementDTO{}, 0)
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 500, 5000)

	reqs, err := s.cfg.Ontology.ListRequirements(status, wholeTable)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_requirements", err)
		return
	}
	page := firstRows(reqs, limit)
	out := make([]ontologyRequirementDTO, 0, len(page))
	for _, req := range page {
		out = append(out, ontologyRequirementDTO{
			RequirementID:  req.RequirementID,
			PackID:         req.PackID,
			Title:          req.Title,
			Statement:      req.Statement,
			Status:         req.Status,
			ConceptIDsJSON: req.ConceptIDsJSON,
			CriteriaJSON:   req.CriteriaJSON,
			ReviewedBy:     req.ReviewedBy,
			CreatedAt:      req.CreatedAt,
		})
	}
	writeRows(w, "requirements", out, len(reqs))
}

func (s *Server) handleOntologyAssertions(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeRows(w, "assertions", []ontologyAssertionDTO{}, 0)
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	symbolID := strings.TrimSpace(r.URL.Query().Get("symbol_id"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 500, 5000)

	var (
		list []spi.OntologyAssertion
		err  error
	)
	if symbolID != "" {
		list, err = s.cfg.Ontology.ListAssertionsForSymbol(symbolID)
	} else {
		list, err = s.cfg.Ontology.ListAssertions(status, wholeTable)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_assertions", err)
		return
	}

	page := firstRows(list, limit)
	out := make([]ontologyAssertionDTO, 0, len(page))
	for _, a := range page {
		dto := assertionToDTO(a)
		if a.EvidenceID != "" {
			if sp, ok, spErr := s.cfg.Ontology.GetEvidenceSpan(a.EvidenceID); spErr == nil && ok {
				dto.EvidenceSpan = evidenceSpanToDTO(sp)
			}
		}
		out = append(out, dto)
	}
	writeRows(w, "assertions", out, len(list))
}

func (s *Server) handleOntologyDrift(w http.ResponseWriter, _ *http.Request) {
	type driftedChunk struct {
		ChunkID     string `json:"chunk_id"`
		SourceKind  string `json:"source_kind"`
		SourcePath  string `json:"source_path,omitempty"`
		DriftStatus string `json:"drift_status"`
	}

	driftedAssertions := []ontologyAssertionDTO{}
	evidenceSpans := map[string]ontologyEvidenceSpanDTO{}
	driftedChunks := []driftedChunk{}
	pendingCount := 0

	if s.cfg.Ontology != nil {
		all, err := s.cfg.Ontology.ListAssertions("", wholeTable)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "ontology_drift", err)
			return
		}
		for _, a := range all {
			ds := strings.ToLower(strings.TrimSpace(a.DriftStatus))
			if ds == "" || ds == "fresh" {
				continue
			}
			dto := assertionToDTO(a)
			if a.EvidenceID != "" {
				if sp, ok, spErr := s.cfg.Ontology.GetEvidenceSpan(a.EvidenceID); spErr == nil && ok {
					spDTO := evidenceSpanToDTO(sp)
					dto.EvidenceSpan = spDTO
					evidenceSpans[sp.EvidenceID] = *spDTO
				}
			}
			driftedAssertions = append(driftedAssertions, dto)
		}
	}

	if s.cfg.Vector != nil {
		if slabs, err := s.cfg.Vector.ListVectorChunkSlabs(); err == nil {
			for _, sl := range slabs {
				ds := strings.ToLower(strings.TrimSpace(sl.DriftStatus))
				if ds == "" || ds == "fresh" {
					continue
				}
				driftedChunks = append(driftedChunks, driftedChunk{
					ChunkID:     sl.ChunkID,
					SourceKind:  sl.SourceKind,
					SourcePath:  sl.SourcePath,
					DriftStatus: sl.DriftStatus,
				})
			}
		}
	}

	if s.cfg.Governance != nil {
		if pending, err := s.cfg.Governance.ListPendingDecisions("pending", wholeTable); err == nil {
			pendingCount = len(pending)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"drifted_assertions": driftedAssertions,
		"evidence_spans":     evidenceSpans,
		"drifted_chunks":     driftedChunks,
		"pending_decisions":  pendingCount,
		"total":              len(driftedAssertions) + len(driftedChunks),
	})
}

func (s *Server) handleGovernancePending(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Governance == nil {
		writeRows(w, "decisions", []governanceProposalDTO{}, 0)
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "pending"
	}
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 200, 2000)

	list, err := s.cfg.Governance.ListPendingDecisions(status, wholeTable)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "governance_pending", err)
		return
	}
	page := firstRows(list, limit)
	out := make([]governanceProposalDTO, 0, len(page))
	for _, p := range page {
		out = append(out, governanceProposalDTO{
			DecisionID:           p.DecisionID,
			Title:                p.Title,
			BodyText:             p.BodyText,
			RationaleSlot:        p.RationaleSlot,
			SymbolIDsJSON:        p.SymbolIDsJSON,
			SupersedesChunkID:    p.SupersedesChunkID,
			SourcePath:           p.SourcePath,
			CommitSHA:            p.CommitSHA,
			Proposer:             p.Proposer,
			Status:               p.Status,
			ConflictWarningsJSON: p.ConflictWarningsJSON,
			ContentSHA256:        p.ContentSHA256,
			CreatedAt:            p.CreatedAt,
			ReviewedAt:           p.ReviewedAt,
			Reviewer:             p.Reviewer,
			ReviewNote:           p.ReviewNote,
		})
	}
	writeRows(w, "decisions", out, len(list))
}

func (s *Server) handleGovernanceAuditLog(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Governance == nil {
		writeJSON(w, http.StatusOK, governanceAuditLogDTO{
			Entries:     []governanceAuditEntryDTO{},
			ChainStatus: auditChainUnavailable,
			ChainError:  auditChainUnavailableMessage,
		})
		return
	}
	decisionID := strings.TrimSpace(r.URL.Query().Get("decision_id"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 200, 2000)

	log, err := s.cfg.Governance.ListAuditLog("", wholeTable)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "governance_audit_log", err)
		return
	}
	entries := log
	if decisionID != "" {
		entries, err = s.cfg.Governance.ListAuditLog(decisionID, wholeTable)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "governance_audit_log", err)
			return
		}
	}
	page := firstRows(entries, limit)
	out := make([]governanceAuditEntryDTO, 0, len(page))
	for _, e := range page {
		out = append(out, governanceAuditEntryDTO{
			AuditID:       e.AuditID,
			DecisionID:    e.DecisionID,
			Action:        e.Action,
			Actor:         e.Actor,
			Reason:        e.Reason,
			ContentSHA256: e.ContentSHA256,
			CreatedAt:     e.CreatedAt,
			PrevHash:      e.PrevHash,
			EntryHash:     e.EntryHash,
			PayloadSHA256: e.PayloadSHA256,
		})
	}

	resp := governanceAuditLogDTO{Entries: out, Total: len(out), TotalMatching: len(entries)}
	if err := s.cfg.Governance.VerifyAuditChain(); err != nil {
		resp.ChainStatus = auditChainInvalid
		resp.ChainError = redact.SanitizeError("verify_audit_chain", err).Message
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.ChainValid = true
	resp.ChainEntries = countChainedAuditEntries(log)
	resp.ChainStatus = auditChainVerified
	if resp.ChainEntries == 0 {
		resp.ChainStatus = auditChainEmpty
	}
	writeJSON(w, http.StatusOK, resp)
}

// countChainedAuditEntries counts the entries that a chain verification covers.
// Entries written before the log had hashes are part of the log, not the chain.
func countChainedAuditEntries(log []spi.GovernanceAuditEntry) int {
	chained := 0
	for _, e := range log {
		if e.EntryHash != "" {
			chained++
		}
	}
	return chained
}

func assertionToDTO(a spi.OntologyAssertion) ontologyAssertionDTO {
	return ontologyAssertionDTO{
		AssertionID: a.AssertionID,
		ConceptID:   a.ConceptID,
		SymbolID:    a.SymbolID,
		ObjectID:    a.ObjectID,
		Predicate:   a.Predicate,
		Confidence:  a.Confidence,
		Provenance:  a.Provenance,
		Evidence:    a.Evidence,
		EvidenceID:  a.EvidenceID,
		Status:      a.Status,
		DriftStatus: a.DriftStatus,
		ReviewedBy:  a.ReviewedBy,
		CreatedAt:   a.CreatedAt,
	}
}

func evidenceSpanToDTO(sp spi.OntologyEvidenceSpan) *ontologyEvidenceSpanDTO {
	return &ontologyEvidenceSpanDTO{
		EvidenceID:    sp.EvidenceID,
		Kind:          sp.Kind,
		Path:          sp.Path,
		StartLine:     sp.StartLine,
		EndLine:       sp.EndLine,
		ContentSHA256: sp.ContentSHA256,
		SymbolID:      sp.SymbolID,
		ChunkID:       sp.ChunkID,
		CreatedAt:     sp.CreatedAt,
	}
}

func parsePositiveInt(raw string, def, maxVal int) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return def
	}
	if v > maxVal {
		return maxVal
	}
	return v
}
