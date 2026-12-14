package memory

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// UpsertConcept inserts or updates an ontology concept.
func (s *Store) UpsertConcept(c spi.OntologyConcept) error {
	id := strings.TrimSpace(c.ConceptID)
	name := strings.TrimSpace(c.Name)
	if id == "" || name == "" {
		return errors.New("memory.UpsertConcept: concept_id and name are required")
	}
	now := time.Now().UTC().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := c.CreatedAt
	if createdAt <= 0 {
		if prev, ok := s.ontConcepts[id]; ok && prev.CreatedAt > 0 {
			createdAt = prev.CreatedAt
		} else {
			createdAt = now
		}
	}
	s.ontConcepts[id] = spi.OntologyConcept{
		ConceptID:   id,
		Name:        name,
		Kind:        strings.TrimSpace(c.Kind),
		Description: c.Description,
		ParentID:    strings.TrimSpace(c.ParentID),
		PackID:      strings.TrimSpace(c.PackID),
		PackVersion: strings.TrimSpace(c.PackVersion),
		Status:      defaultOntStr(strings.ToLower(c.Status), "proposed"),
		ReviewedBy:  strings.TrimSpace(c.ReviewedBy),
		AttrsJSON:   defaultOntStr(c.AttrsJSON, "{}"),
		CreatedAt:   createdAt,
		UpdatedAt:   positiveOntOr(c.UpdatedAt, now),
	}
	return nil
}

// GetConcept fetches a single ontology concept by ID.
func (s *Store) GetConcept(conceptID string) (spi.OntologyConcept, bool, error) {
	id := strings.TrimSpace(conceptID)
	if id == "" {
		return spi.OntologyConcept{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	c, ok := s.ontConcepts[id]
	return c, ok, nil
}

// ListConcepts lists ontology concepts optionally filtered by kind.
func (s *Store) ListConcepts(kind string, limit int) ([]spi.OntologyConcept, error) {
	kind = strings.TrimSpace(kind)
	limit = positiveOntLimit(limit)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyConcept
	for _, c := range s.ontConcepts {
		if kind != "" && kind != "all" && kind != "*" && c.Kind != kind {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ConceptID < out[j].ConceptID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpsertTerm inserts or updates an ontology term mapped to an existing concept.
func (s *Store) UpsertTerm(term spi.OntologyTerm) error {
	id := strings.TrimSpace(term.TermID)
	cid := strings.TrimSpace(term.ConceptID)
	val := strings.TrimSpace(term.Value)
	if id == "" || cid == "" || val == "" {
		return errors.New("memory.UpsertTerm: term_id, concept_id, and value are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.ontConcepts[cid]; !ok {
		return fmt.Errorf("memory.UpsertTerm: foreign key concept_id %q not found", cid)
	}
	s.ontTerms[id] = spi.OntologyTerm{
		TermID:    id,
		ConceptID: cid,
		Lang:      defaultOntStr(strings.ToLower(term.Lang), "en"),
		Value:     val,
		Preferred: term.Preferred,
	}
	return nil
}

// ListTermsForConcept lists all terms associated with conceptID.
func (s *Store) ListTermsForConcept(conceptID string) ([]spi.OntologyTerm, error) {
	cid := strings.TrimSpace(conceptID)
	if cid == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyTerm
	for _, t := range s.ontTerms {
		if t.ConceptID == cid {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Preferred != out[j].Preferred {
			return out[i].Preferred
		}
		if out[i].Lang != out[j].Lang {
			return out[i].Lang < out[j].Lang
		}
		return out[i].TermID < out[j].TermID
	})
	return out, nil
}

// FindTerms returns terms matching normalizedQuery (exact, substring, or contained in query).
func (s *Store) FindTerms(normalizedQuery string) ([]spi.OntologyTerm, error) {
	q := normalizeOntTerm(normalizedQuery)
	if q == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyTerm
	for _, t := range s.ontTerms {
		norm := normalizeOntTerm(t.Value)
		if norm != "" && (strings.Contains(norm, q) || strings.Contains(q, norm)) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ei := normalizeOntTerm(out[i].Value) == q
		ej := normalizeOntTerm(out[j].Value) == q
		if ei != ej {
			return ei
		}
		if out[i].Preferred != out[j].Preferred {
			return out[i].Preferred
		}
		return out[i].TermID < out[j].TermID
	})
	return out, nil
}

// ListAllTerms returns all stored ontology terms in deterministic order.
func (s *Store) ListAllTerms() ([]spi.OntologyTerm, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]spi.OntologyTerm, 0, len(s.ontTerms))
	for _, t := range s.ontTerms {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ConceptID != out[j].ConceptID {
			return out[i].ConceptID < out[j].ConceptID
		}
		if out[i].Preferred != out[j].Preferred {
			return out[i].Preferred
		}
		if out[i].Lang != out[j].Lang {
			return out[i].Lang < out[j].Lang
		}
		return out[i].TermID < out[j].TermID
	})
	return out, nil
}

// UpsertRequirement inserts or updates an ontology requirement.
func (s *Store) UpsertRequirement(req spi.OntologyRequirement) error {
	id := strings.TrimSpace(req.RequirementID)
	title := strings.TrimSpace(req.Title)
	if id == "" || title == "" {
		return errors.New("memory.UpsertRequirement: requirement_id and title are required")
	}
	now := time.Now().UTC().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := req.CreatedAt
	if createdAt <= 0 {
		if prev, ok := s.ontRequirements[id]; ok && prev.CreatedAt > 0 {
			createdAt = prev.CreatedAt
		} else {
			createdAt = now
		}
	}
	s.ontRequirements[id] = spi.OntologyRequirement{
		RequirementID:  id,
		PackID:         strings.TrimSpace(req.PackID),
		Title:          title,
		Statement:      req.Statement,
		Status:         defaultOntStr(strings.ToLower(req.Status), "proposed"),
		ConceptIDsJSON: defaultOntStr(req.ConceptIDsJSON, "[]"),
		CriteriaJSON:   defaultOntStr(req.CriteriaJSON, "[]"),
		ReviewedBy:     strings.TrimSpace(req.ReviewedBy),
		CreatedAt:      createdAt,
	}
	return nil
}

// ListRequirements lists requirements optionally filtered by status.
func (s *Store) ListRequirements(status string, limit int) ([]spi.OntologyRequirement, error) {
	st := strings.ToLower(strings.TrimSpace(status))
	limit = positiveOntLimit(limit)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyRequirement
	for _, r := range s.ontRequirements {
		if st != "" && st != "all" && st != "*" && r.Status != st {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].RequirementID < out[j].RequirementID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpsertEvidenceSpan inserts or updates an ontology evidence span.
func (s *Store) UpsertEvidenceSpan(span spi.OntologyEvidenceSpan) error {
	id := strings.TrimSpace(span.EvidenceID)
	if id == "" {
		return errors.New("memory.UpsertEvidenceSpan: evidence_id is required")
	}
	now := time.Now().UTC().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := span.CreatedAt
	if createdAt <= 0 {
		if prev, ok := s.ontEvidenceSpans[id]; ok && prev.CreatedAt > 0 {
			createdAt = prev.CreatedAt
		} else {
			createdAt = now
		}
	}
	s.ontEvidenceSpans[id] = spi.OntologyEvidenceSpan{
		EvidenceID:    id,
		Kind:          defaultOntStr(strings.TrimSpace(span.Kind), "code"),
		Path:          strings.TrimSpace(span.Path),
		StartLine:     span.StartLine,
		EndLine:       span.EndLine,
		ContentSHA256: strings.TrimSpace(span.ContentSHA256),
		SymbolID:      strings.TrimSpace(span.SymbolID),
		ChunkID:       strings.TrimSpace(span.ChunkID),
		CreatedAt:     createdAt,
	}
	return nil
}

// GetEvidenceSpan fetches an ontology evidence span by ID.
func (s *Store) GetEvidenceSpan(evidenceID string) (spi.OntologyEvidenceSpan, bool, error) {
	id := strings.TrimSpace(evidenceID)
	if id == "" {
		return spi.OntologyEvidenceSpan{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	sp, ok := s.ontEvidenceSpans[id]
	return sp, ok, nil
}

// UpsertAssertion inserts or updates an ontology assertion linked to an existing concept.
func (s *Store) UpsertAssertion(a spi.OntologyAssertion) error {
	id := strings.TrimSpace(a.AssertionID)
	cid := strings.TrimSpace(a.ConceptID)
	pred := strings.TrimSpace(a.Predicate)
	if id == "" || cid == "" || pred == "" {
		return errors.New("memory.UpsertAssertion: assertion_id, concept_id, and predicate are required")
	}
	now := time.Now().UTC().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.ontConcepts[cid]; !ok {
		return fmt.Errorf("memory.UpsertAssertion: foreign key concept_id %q not found", cid)
	}
	createdAt := a.CreatedAt
	if createdAt <= 0 {
		if prev, ok := s.ontAssertions[id]; ok && prev.CreatedAt > 0 {
			createdAt = prev.CreatedAt
		} else {
			createdAt = now
		}
	}
	s.ontAssertions[id] = spi.OntologyAssertion{
		AssertionID: id,
		ConceptID:   cid,
		SymbolID:    strings.TrimSpace(a.SymbolID),
		ObjectID:    strings.TrimSpace(a.ObjectID),
		Predicate:   pred,
		Confidence:  a.Confidence,
		Provenance:  strings.TrimSpace(a.Provenance),
		Evidence:    a.Evidence,
		EvidenceID:  strings.TrimSpace(a.EvidenceID),
		Status:      defaultOntStr(strings.ToLower(a.Status), "proposed"),
		DriftStatus: defaultOntStr(strings.ToLower(a.DriftStatus), "fresh"),
		ReviewedBy:  strings.TrimSpace(a.ReviewedBy),
		CreatedAt:   createdAt,
	}
	return nil
}

// GetAssertion fetches a single ontology assertion by ID.
func (s *Store) GetAssertion(assertionID string) (spi.OntologyAssertion, bool, error) {
	id := strings.TrimSpace(assertionID)
	if id == "" {
		return spi.OntologyAssertion{}, false, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	a, ok := s.ontAssertions[id]
	return a, ok, nil
}

// ListAssertionsForSymbol returns all assertions targeting symbolID.
func (s *Store) ListAssertionsForSymbol(symbolID string) ([]spi.OntologyAssertion, error) {
	sid := strings.TrimSpace(symbolID)
	if sid == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyAssertion
	for _, a := range s.ontAssertions {
		if a.SymbolID == sid {
			out = append(out, a)
		}
	}
	sortAssertions(out)
	return out, nil
}

// ListAssertions returns assertions optionally filtered by status.
func (s *Store) ListAssertions(status string, limit int) ([]spi.OntologyAssertion, error) {
	st := strings.ToLower(strings.TrimSpace(status))
	limit = positiveOntLimit(limit)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.OntologyAssertion
	for _, a := range s.ontAssertions {
		if st != "" && st != "all" && st != "*" && a.Status != st {
			continue
		}
		out = append(out, a)
	}
	sortAssertions(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UpdateAssertionStatus updates status and reviewer for an existing assertion.
func (s *Store) UpdateAssertionStatus(assertionID, status, reviewer string) error {
	id := strings.TrimSpace(assertionID)
	st := strings.ToLower(strings.TrimSpace(status))
	if id == "" || st == "" {
		return errors.New("memory.UpdateAssertionStatus: assertion_id and status are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.ontAssertions[id]
	if !ok {
		return fmt.Errorf("memory.UpdateAssertionStatus: assertion %q not found", id)
	}
	a.Status = st
	a.ReviewedBy = strings.TrimSpace(reviewer)
	s.ontAssertions[id] = a
	return nil
}

// MarkAssertionDriftBySymbol updates drift_status on assertions linked to symbolID.
func (s *Store) MarkAssertionDriftBySymbol(symbolID, driftStatus string) (int64, error) {
	sid := strings.TrimSpace(symbolID)
	ds := strings.ToLower(strings.TrimSpace(driftStatus))
	if sid == "" || ds == "" {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var n int64
	for id, a := range s.ontAssertions {
		if a.SymbolID == sid && a.DriftStatus != ds {
			a.DriftStatus = ds
			s.ontAssertions[id] = a
			n++
		}
	}
	return n, nil
}

func sortAssertions(out []spi.OntologyAssertion) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].AssertionID < out[j].AssertionID
	})
}

func normalizeOntTerm(v string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(v))), " ")
}

func defaultOntStr(v, dflt string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return dflt
}

func positiveOntOr(v, dflt int64) int64 {
	if v > 0 {
		return v
	}
	return dflt
}

func positiveOntLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}
