package viewerapi

import (
	"fmt"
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
	// wholeAuditLog is a ListAuditLog limit that no log reaches.
	wholeAuditLog = math.MaxInt32
)

type governanceAuditLogDTO struct {
	Entries []governanceAuditEntryDTO `json:"entries"`
	Total   int                       `json:"total"`
	// ChainValid is true when verification ran and found no error, also for an
	// empty log. ChainStatus tells these two cases apart.
	ChainValid  bool             `json:"chain_valid"`
	ChainStatus auditChainStatus `json:"chain_status"`
	// ChainEntries counts the verified entries of the whole log, regardless of
	// the filter and limit that apply to Entries.
	ChainEntries int    `json:"chain_entries"`
	ChainError   string `json:"chain_error,omitempty"`
}

func (s *Server) handleOntologyConcepts(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeJSON(w, http.StatusOK, map[string]any{"concepts": []ontologyConceptDTO{}, "total": 0})
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 500, 5000)

	concepts, err := s.cfg.Ontology.ListConcepts(kind, limit)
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

	out := make([]ontologyConceptDTO, 0, len(concepts))
	for _, c := range concepts {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"concepts": out,
		"total":    len(out),
	})
}

func (s *Server) handleOntologyRequirements(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeJSON(w, http.StatusOK, map[string]any{"requirements": []ontologyRequirementDTO{}, "total": 0})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 500, 5000)

	reqs, err := s.cfg.Ontology.ListRequirements(status, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_requirements", err)
		return
	}
	out := make([]ontologyRequirementDTO, 0, len(reqs))
	for _, req := range reqs {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"requirements": out,
		"total":        len(out),
	})
}

func (s *Server) handleOntologyAssertions(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Ontology == nil {
		writeJSON(w, http.StatusOK, map[string]any{"assertions": []ontologyAssertionDTO{}, "total": 0})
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
		list, err = s.cfg.Ontology.ListAssertions(status, limit)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ontology_assertions", err)
		return
	}
	if len(list) > limit {
		list = list[:limit]
	}

	out := make([]ontologyAssertionDTO, 0, len(list))
	for _, a := range list {
		dto := assertionToDTO(a)
		if a.EvidenceID != "" {
			if sp, ok, spErr := s.cfg.Ontology.GetEvidenceSpan(a.EvidenceID); spErr == nil && ok {
				dto.EvidenceSpan = evidenceSpanToDTO(sp)
			}
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assertions": out,
		"total":      len(out),
	})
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
		all, err := s.cfg.Ontology.ListAssertions("", 5000)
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
		if pending, err := s.cfg.Governance.ListPendingDecisions("pending", 1000); err == nil {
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
		writeJSON(w, http.StatusOK, map[string]any{"decisions": []governanceProposalDTO{}, "total": 0})
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "pending"
	}
	limit := parsePositiveInt(r.URL.Query().Get("limit"), 200, 2000)

	list, err := s.cfg.Governance.ListPendingDecisions(status, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "governance_pending", err)
		return
	}
	out := make([]governanceProposalDTO, 0, len(list))
	for _, p := range list {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"decisions": out,
		"total":     len(out),
	})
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

	entries, err := s.cfg.Governance.ListAuditLog(decisionID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "governance_audit_log", err)
		return
	}
	out := make([]governanceAuditEntryDTO, 0, len(entries))
	for _, e := range entries {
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

	resp := governanceAuditLogDTO{Entries: out, Total: len(out)}
	chained, err := s.countChainedAuditEntries()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "governance_audit_log", err)
		return
	}
	if err := s.cfg.Governance.VerifyAuditChain(); err != nil {
		resp.ChainStatus = auditChainInvalid
		resp.ChainError = redact.SanitizeError("verify_audit_chain", err).Message
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.ChainValid = true
	resp.ChainEntries = chained
	resp.ChainStatus = auditChainVerified
	if chained == 0 {
		resp.ChainStatus = auditChainEmpty
	}
	writeJSON(w, http.StatusOK, resp)
}

// countChainedAuditEntries counts the entries that a chain verification covers.
// Entries written before the log had hashes are part of the log, not the chain.
func (s *Server) countChainedAuditEntries() (int, error) {
	entries, err := s.cfg.Governance.ListAuditLog("", wholeAuditLog)
	if err != nil {
		return 0, fmt.Errorf("count audit entries: %w", err)
	}
	chained := 0
	for _, e := range entries {
		if e.EntryHash != "" {
			chained++
		}
	}
	return chained, nil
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
