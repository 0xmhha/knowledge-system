package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	ontConceptCols  = `concept_id, name, kind, description, parent_id, pack_id, pack_version, status, reviewed_by, attrs_json, created_at, updated_at`
	ontTermCols     = `term_id, concept_id, lang, value, preferred`
	ontReqCols      = `requirement_id, pack_id, title, statement, status, concept_ids_json, criteria_json, reviewed_by, created_at`
	ontEvidenceCols = `evidence_id, kind, path, start_line, end_line, content_sha256, symbol_id, chunk_id, created_at`
	ontAssertCols   = `assertion_id, concept_id, symbol_id, object_id, predicate, confidence, provenance, evidence, evidence_id, status, drift_status, reviewed_by, created_at`
)

// UpsertConcept inserts or updates an ontology concept.
func (s *Store) UpsertConcept(c spi.OntologyConcept) error {
	id := strings.TrimSpace(c.ConceptID)
	name := strings.TrimSpace(c.Name)
	if id == "" || name == "" {
		return errors.New("sqlite.UpsertConcept: concept_id and name are required")
	}
	now := time.Now().UTC().Unix()
	createdAt := positiveOr(c.CreatedAt, now)
	updatedAt := positiveOr(c.UpdatedAt, now)
	_, err := s.db.Exec(`INSERT INTO ontology_concepts (`+ontConceptCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(concept_id) DO UPDATE SET
			name = excluded.name, kind = excluded.kind, description = excluded.description,
			parent_id = excluded.parent_id, pack_id = excluded.pack_id, pack_version = excluded.pack_version,
			status = excluded.status, reviewed_by = excluded.reviewed_by, attrs_json = excluded.attrs_json,
			created_at = CASE WHEN ? > 0 THEN excluded.created_at ELSE ontology_concepts.created_at END,
			updated_at = excluded.updated_at`,
		id, name, strings.TrimSpace(c.Kind), c.Description, strings.TrimSpace(c.ParentID),
		strings.TrimSpace(c.PackID), strings.TrimSpace(c.PackVersion),
		defaultStr(strings.ToLower(c.Status), "proposed"), strings.TrimSpace(c.ReviewedBy),
		defaultStr(c.AttrsJSON, "{}"), createdAt, updatedAt, c.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert ontology concept %q: %w", id, err)
	}
	return nil
}

// GetConcept fetches a single ontology concept by ID.
func (s *Store) GetConcept(conceptID string) (spi.OntologyConcept, bool, error) {
	id := strings.TrimSpace(conceptID)
	if id == "" {
		return spi.OntologyConcept{}, false, nil
	}
	row := s.db.QueryRow(`SELECT `+ontConceptCols+` FROM ontology_concepts WHERE concept_id = ? LIMIT 1`, id)
	c, err := scanOntologyConcept(row)
	if errors.Is(err, sql.ErrNoRows) {
		return spi.OntologyConcept{}, false, nil
	}
	if err != nil {
		return spi.OntologyConcept{}, false, fmt.Errorf("get ontology concept %q: %w", id, err)
	}
	return c, true, nil
}

// ListConcepts lists ontology concepts optionally filtered by kind.
func (s *Store) ListConcepts(kind string, limit int) ([]spi.OntologyConcept, error) {
	kind = strings.TrimSpace(kind)
	limit = positiveLimit(limit)
	if kind == "" || kind == "all" || kind == "*" {
		return queryOntList(s.db, `SELECT `+ontConceptCols+` FROM ontology_concepts ORDER BY created_at DESC, concept_id ASC LIMIT ?`, scanOntologyConcept, limit)
	}
	return queryOntList(s.db, `SELECT `+ontConceptCols+` FROM ontology_concepts WHERE kind = ? ORDER BY created_at DESC, concept_id ASC LIMIT ?`, scanOntologyConcept, kind, limit)
}

// UpsertTerm inserts or updates an ontology term mapped to a concept.
func (s *Store) UpsertTerm(term spi.OntologyTerm) error {
	id := strings.TrimSpace(term.TermID)
	cid := strings.TrimSpace(term.ConceptID)
	val := strings.TrimSpace(term.Value)
	if id == "" || cid == "" || val == "" {
		return errors.New("sqlite.UpsertTerm: term_id, concept_id, and value are required")
	}
	pref := 0
	if term.Preferred {
		pref = 1
	}
	_, err := s.db.Exec(`INSERT INTO ontology_terms (term_id, concept_id, lang, value, norm_value, preferred)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(term_id) DO UPDATE SET
			concept_id = excluded.concept_id, lang = excluded.lang, value = excluded.value,
			norm_value = excluded.norm_value, preferred = excluded.preferred`,
		id, cid, defaultStr(strings.ToLower(term.Lang), "en"), val, normalizeOntTerm(val), pref,
	)
	if err != nil {
		return fmt.Errorf("upsert ontology term %q: %w", id, err)
	}
	return nil
}

// ListTermsForConcept lists all terms associated with conceptID.
func (s *Store) ListTermsForConcept(conceptID string) ([]spi.OntologyTerm, error) {
	cid := strings.TrimSpace(conceptID)
	if cid == "" {
		return nil, nil
	}
	return queryOntList(s.db, `SELECT `+ontTermCols+` FROM ontology_terms WHERE concept_id = ? ORDER BY preferred DESC, lang ASC, term_id ASC`, scanOntologyTerm, cid)
}

// FindTerms returns terms matching normalizedQuery (exact, substring, or contained in query).
func (s *Store) FindTerms(normalizedQuery string) ([]spi.OntologyTerm, error) {
	q := normalizeOntTerm(normalizedQuery)
	if q == "" {
		return nil, nil
	}
	return queryOntList(s.db,
		`SELECT `+ontTermCols+` FROM ontology_terms
		 WHERE norm_value <> '' AND (instr(norm_value, ?) > 0 OR instr(?, norm_value) > 0)
		 ORDER BY (norm_value = ?) DESC, preferred DESC, term_id ASC`,
		scanOntologyTerm, q, q, q,
	)
}

// ListAllTerms returns all stored ontology terms in deterministic order.
func (s *Store) ListAllTerms() ([]spi.OntologyTerm, error) {
	return queryOntList(s.db, `SELECT `+ontTermCols+` FROM ontology_terms ORDER BY concept_id ASC, preferred DESC, lang ASC, term_id ASC`, scanOntologyTerm)
}

// UpsertRequirement inserts or updates an ontology requirement.
func (s *Store) UpsertRequirement(req spi.OntologyRequirement) error {
	id := strings.TrimSpace(req.RequirementID)
	title := strings.TrimSpace(req.Title)
	if id == "" || title == "" {
		return errors.New("sqlite.UpsertRequirement: requirement_id and title are required")
	}
	createdAt := positiveOr(req.CreatedAt, time.Now().UTC().Unix())
	_, err := s.db.Exec(`INSERT INTO ontology_requirements (`+ontReqCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(requirement_id) DO UPDATE SET
			pack_id = excluded.pack_id, title = excluded.title, statement = excluded.statement,
			status = excluded.status, concept_ids_json = excluded.concept_ids_json,
			criteria_json = excluded.criteria_json, reviewed_by = excluded.reviewed_by,
			created_at = CASE WHEN ? > 0 THEN excluded.created_at ELSE ontology_requirements.created_at END`,
		id, strings.TrimSpace(req.PackID), title, req.Statement,
		defaultStr(strings.ToLower(req.Status), "proposed"),
		defaultStr(req.ConceptIDsJSON, "[]"), defaultStr(req.CriteriaJSON, "[]"),
		strings.TrimSpace(req.ReviewedBy), createdAt, req.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert ontology requirement %q: %w", id, err)
	}
	return nil
}

// ListRequirements lists requirements optionally filtered by status.
func (s *Store) ListRequirements(status string, limit int) ([]spi.OntologyRequirement, error) {
	st := strings.ToLower(strings.TrimSpace(status))
	limit = positiveLimit(limit)
	if st == "" || st == "all" || st == "*" {
		return queryOntList(s.db, `SELECT `+ontReqCols+` FROM ontology_requirements ORDER BY created_at DESC, requirement_id ASC LIMIT ?`, scanOntologyRequirement, limit)
	}
	return queryOntList(s.db, `SELECT `+ontReqCols+` FROM ontology_requirements WHERE status = ? ORDER BY created_at DESC, requirement_id ASC LIMIT ?`, scanOntologyRequirement, st, limit)
}

// UpsertEvidenceSpan inserts or updates an ontology evidence span.
func (s *Store) UpsertEvidenceSpan(span spi.OntologyEvidenceSpan) error {
	id := strings.TrimSpace(span.EvidenceID)
	if id == "" {
		return errors.New("sqlite.UpsertEvidenceSpan: evidence_id is required")
	}
	createdAt := positiveOr(span.CreatedAt, time.Now().UTC().Unix())
	_, err := s.db.Exec(`INSERT INTO ontology_evidence_spans (`+ontEvidenceCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(evidence_id) DO UPDATE SET
			kind = excluded.kind, path = excluded.path, start_line = excluded.start_line,
			end_line = excluded.end_line, content_sha256 = excluded.content_sha256,
			symbol_id = excluded.symbol_id, chunk_id = excluded.chunk_id,
			created_at = CASE WHEN ? > 0 THEN excluded.created_at ELSE ontology_evidence_spans.created_at END`,
		id, defaultStr(strings.TrimSpace(span.Kind), "code"), strings.TrimSpace(span.Path),
		span.StartLine, span.EndLine, strings.TrimSpace(span.ContentSHA256),
		strings.TrimSpace(span.SymbolID), strings.TrimSpace(span.ChunkID), createdAt, span.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert ontology evidence span %q: %w", id, err)
	}
	return nil
}

// GetEvidenceSpan fetches an ontology evidence span by ID.
func (s *Store) GetEvidenceSpan(evidenceID string) (spi.OntologyEvidenceSpan, bool, error) {
	id := strings.TrimSpace(evidenceID)
	if id == "" {
		return spi.OntologyEvidenceSpan{}, false, nil
	}
	row := s.db.QueryRow(`SELECT `+ontEvidenceCols+` FROM ontology_evidence_spans WHERE evidence_id = ? LIMIT 1`, id)
	sp, err := scanOntologyEvidenceSpan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return spi.OntologyEvidenceSpan{}, false, nil
	}
	if err != nil {
		return spi.OntologyEvidenceSpan{}, false, fmt.Errorf("get ontology evidence span %q: %w", id, err)
	}
	return sp, true, nil
}

// UpsertAssertion inserts or updates an ontology assertion.
func (s *Store) UpsertAssertion(a spi.OntologyAssertion) error {
	id := strings.TrimSpace(a.AssertionID)
	cid := strings.TrimSpace(a.ConceptID)
	pred := strings.TrimSpace(a.Predicate)
	if id == "" || cid == "" || pred == "" {
		return errors.New("sqlite.UpsertAssertion: assertion_id, concept_id, and predicate are required")
	}
	createdAt := positiveOr(a.CreatedAt, time.Now().UTC().Unix())
	_, err := s.db.Exec(`INSERT INTO ontology_assertions (`+ontAssertCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(assertion_id) DO UPDATE SET
			concept_id = excluded.concept_id, symbol_id = excluded.symbol_id, object_id = excluded.object_id,
			predicate = excluded.predicate, confidence = excluded.confidence, provenance = excluded.provenance,
			evidence = excluded.evidence, evidence_id = excluded.evidence_id, status = excluded.status,
			drift_status = excluded.drift_status, reviewed_by = excluded.reviewed_by,
			created_at = CASE WHEN ? > 0 THEN excluded.created_at ELSE ontology_assertions.created_at END`,
		id, cid, strings.TrimSpace(a.SymbolID), strings.TrimSpace(a.ObjectID), pred, a.Confidence,
		strings.TrimSpace(a.Provenance), a.Evidence, strings.TrimSpace(a.EvidenceID),
		defaultStr(strings.ToLower(a.Status), "proposed"),
		defaultStr(strings.ToLower(a.DriftStatus), "fresh"),
		strings.TrimSpace(a.ReviewedBy), createdAt, a.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert ontology assertion %q: %w", id, err)
	}
	return nil
}

// GetAssertion fetches a single ontology assertion by ID.
func (s *Store) GetAssertion(assertionID string) (spi.OntologyAssertion, bool, error) {
	id := strings.TrimSpace(assertionID)
	if id == "" {
		return spi.OntologyAssertion{}, false, nil
	}
	row := s.db.QueryRow(`SELECT `+ontAssertCols+` FROM ontology_assertions WHERE assertion_id = ? LIMIT 1`, id)
	a, err := scanOntologyAssertion(row)
	if errors.Is(err, sql.ErrNoRows) {
		return spi.OntologyAssertion{}, false, nil
	}
	if err != nil {
		return spi.OntologyAssertion{}, false, fmt.Errorf("get ontology assertion %q: %w", id, err)
	}
	return a, true, nil
}

// ListAssertionsForSymbol returns all assertions targeting symbolID.
func (s *Store) ListAssertionsForSymbol(symbolID string) ([]spi.OntologyAssertion, error) {
	sid := strings.TrimSpace(symbolID)
	if sid == "" {
		return nil, nil
	}
	return queryOntList(s.db, `SELECT `+ontAssertCols+` FROM ontology_assertions WHERE symbol_id = ? ORDER BY created_at DESC, assertion_id ASC`, scanOntologyAssertion, sid)
}

// ListAssertions returns assertions optionally filtered by status.
func (s *Store) ListAssertions(status string, limit int) ([]spi.OntologyAssertion, error) {
	st := strings.ToLower(strings.TrimSpace(status))
	limit = positiveLimit(limit)
	if st == "" || st == "all" || st == "*" {
		return queryOntList(s.db, `SELECT `+ontAssertCols+` FROM ontology_assertions ORDER BY created_at DESC, assertion_id ASC LIMIT ?`, scanOntologyAssertion, limit)
	}
	return queryOntList(s.db, `SELECT `+ontAssertCols+` FROM ontology_assertions WHERE status = ? ORDER BY created_at DESC, assertion_id ASC LIMIT ?`, scanOntologyAssertion, st, limit)
}

// UpdateAssertionStatus updates status and reviewer for an existing assertion.
func (s *Store) UpdateAssertionStatus(assertionID, status, reviewer string) error {
	id := strings.TrimSpace(assertionID)
	st := strings.ToLower(strings.TrimSpace(status))
	if id == "" || st == "" {
		return errors.New("sqlite.UpdateAssertionStatus: assertion_id and status are required")
	}
	res, err := s.db.Exec(`UPDATE ontology_assertions SET status = ?, reviewed_by = ? WHERE assertion_id = ?`,
		st, strings.TrimSpace(reviewer), id,
	)
	if err != nil {
		return fmt.Errorf("update ontology assertion %q status: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected updating assertion %q: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite.UpdateAssertionStatus: assertion %q not found", id)
	}
	return nil
}

// MarkAssertionDriftBySymbol updates drift_status on assertions linked to symbolID.
func (s *Store) MarkAssertionDriftBySymbol(symbolID, driftStatus string) (int64, error) {
	sid := strings.TrimSpace(symbolID)
	ds := strings.ToLower(strings.TrimSpace(driftStatus))
	if sid == "" || ds == "" {
		return 0, nil
	}
	res, err := s.db.Exec(`UPDATE ontology_assertions SET drift_status = ? WHERE symbol_id = ? AND drift_status <> ?`, ds, sid, ds)
	if err != nil {
		return 0, fmt.Errorf("mark assertion drift for symbol %q: %w", sid, err)
	}
	return res.RowsAffected()
}

func queryOntList[T any](db *sql.DB, query string, scan func(rowScanner) (T, error), args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanOntologyConcept(sc rowScanner) (spi.OntologyConcept, error) {
	var c spi.OntologyConcept
	err := sc.Scan(&c.ConceptID, &c.Name, &c.Kind, &c.Description, &c.ParentID, &c.PackID, &c.PackVersion, &c.Status, &c.ReviewedBy, &c.AttrsJSON, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

func scanOntologyTerm(sc rowScanner) (spi.OntologyTerm, error) {
	var t spi.OntologyTerm
	var pref int
	err := sc.Scan(&t.TermID, &t.ConceptID, &t.Lang, &t.Value, &pref)
	t.Preferred = pref != 0
	return t, err
}

func scanOntologyRequirement(sc rowScanner) (spi.OntologyRequirement, error) {
	var r spi.OntologyRequirement
	err := sc.Scan(&r.RequirementID, &r.PackID, &r.Title, &r.Statement, &r.Status, &r.ConceptIDsJSON, &r.CriteriaJSON, &r.ReviewedBy, &r.CreatedAt)
	return r, err
}

func scanOntologyEvidenceSpan(sc rowScanner) (spi.OntologyEvidenceSpan, error) {
	var sp spi.OntologyEvidenceSpan
	err := sc.Scan(&sp.EvidenceID, &sp.Kind, &sp.Path, &sp.StartLine, &sp.EndLine, &sp.ContentSHA256, &sp.SymbolID, &sp.ChunkID, &sp.CreatedAt)
	return sp, err
}

func scanOntologyAssertion(sc rowScanner) (spi.OntologyAssertion, error) {
	var a spi.OntologyAssertion
	err := sc.Scan(&a.AssertionID, &a.ConceptID, &a.SymbolID, &a.ObjectID, &a.Predicate, &a.Confidence, &a.Provenance, &a.Evidence, &a.EvidenceID, &a.Status, &a.DriftStatus, &a.ReviewedBy, &a.CreatedAt)
	return a, err
}

func normalizeOntTerm(v string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(v))), " ")
}

func defaultStr(v, dflt string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return dflt
}

func positiveOr(v, dflt int64) int64 {
	if v > 0 {
		return v
	}
	return dflt
}

func positiveLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return limit
}
