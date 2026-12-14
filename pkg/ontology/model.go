package ontology

import (
	"fmt"
	"strings"
)

// Status represents the verification lifecycle state of an ontology record.
// Only StatusVerified assertions are exposed in active query expansion.
type Status string

const (
	StatusProposed Status = "proposed"
	StatusVerified Status = "verified"
	StatusRejected Status = "rejected"
)

// Valid reports whether s is a recognized ontology status.
func (s Status) Valid() bool {
	switch s {
	case StatusProposed, StatusVerified, StatusRejected:
		return true
	default:
		return false
	}
}

// ParseStatus parses and validates an ontology status string.
func ParseStatus(raw string) (Status, error) {
	s := Status(strings.ToLower(strings.TrimSpace(raw)))
	if !s.Valid() {
		return "", fmt.Errorf("unsupported ontology status %q (supported: proposed, verified, rejected)", raw)
	}
	return s, nil
}

// Canonical ontology assertion predicates.
const (
	PredicateImplementedBy = "IMPLEMENTED_BY"
	PredicateTestedBy      = "TESTED_BY"
	PredicateSupports      = "SUPPORTS"
	PredicateContradicts   = "CONTRADICTS"
	PredicateConstrains    = "CONSTRAINS"
	PredicateCheckedBy     = "CHECKED_BY"
	PredicateAbout         = "ABOUT"
)

var validPredicates = map[string]struct{}{
	PredicateImplementedBy: {},
	PredicateTestedBy:      {},
	PredicateSupports:      {},
	PredicateContradicts:   {},
	PredicateConstrains:    {},
	PredicateCheckedBy:     {},
	PredicateAbout:         {},
}

// NormalizePredicate normalizes a predicate name and validates it against the
// canonical ontology predicate set.
func NormalizePredicate(raw string) (string, bool) {
	p := strings.ToUpper(strings.TrimSpace(raw))
	_, ok := validPredicates[p]
	return p, ok
}

// IsValidConceptKind reports whether kind is one of the 4 canonical ontology
// concept kinds: entity, artifact, process, or rule.
func IsValidConceptKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "entity", "artifact", "process", "rule":
		return true
	default:
		return false
	}
}

// Pack describes a versioned YAML domain ontology pack extending the Core 20
// vocabulary with domain concepts, multilingual terms, requirements, evidence
// spans, and semantic assertions.
type Pack struct {
	PackID        string         `yaml:"pack_id" json:"pack_id"`
	Version       string         `yaml:"version" json:"version"`
	Description   string         `yaml:"description,omitempty" json:"description,omitempty"`
	Concepts      []Concept      `yaml:"concepts" json:"concepts"`
	Requirements  []Requirement  `yaml:"requirements,omitempty" json:"requirements,omitempty"`
	EvidenceSpans []EvidenceSpan `yaml:"evidence_spans,omitempty" json:"evidence_spans,omitempty"`
	Assertions    []Assertion    `yaml:"assertions,omitempty" json:"assertions,omitempty"`
}

// Concept defines a domain concept or architectural boundary within a Pack.
type Concept struct {
	ID          string         `yaml:"id" json:"id"`
	Name        string         `yaml:"name,omitempty" json:"name,omitempty"`
	Kind        string         `yaml:"kind" json:"kind"`
	Definition  string         `yaml:"definition,omitempty" json:"definition,omitempty"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	ParentID    string         `yaml:"parent_id,omitempty" json:"parent_id,omitempty"`
	Includes    []string       `yaml:"includes,omitempty" json:"includes,omitempty"`
	Excludes    []string       `yaml:"excludes,omitempty" json:"excludes,omitempty"`
	Terms       []Term         `yaml:"terms,omitempty" json:"terms,omitempty"`
	Status      Status         `yaml:"status,omitempty" json:"status,omitempty"`
	ReviewedBy  string         `yaml:"reviewed_by,omitempty" json:"reviewed_by,omitempty"`
	Attrs       map[string]any `yaml:"attrs,omitempty" json:"attrs,omitempty"`
}

// Term maps a multilingual synonym or preferred label to a Concept.
type Term struct {
	ID        string `yaml:"id,omitempty" json:"id,omitempty"`
	Lang      string `yaml:"lang" json:"lang"`
	Value     string `yaml:"value" json:"value"`
	Preferred bool   `yaml:"preferred,omitempty" json:"preferred,omitempty"`
}

// Requirement specifies a domain requirement linked to concepts and criteria.
type Requirement struct {
	ID                 string                `yaml:"id" json:"id"`
	Version            int                   `yaml:"version,omitempty" json:"version,omitempty"`
	Title              string                `yaml:"title" json:"title"`
	Statement          string                `yaml:"statement,omitempty" json:"statement,omitempty"`
	Status             Status                `yaml:"status,omitempty" json:"status,omitempty"`
	ReviewedBy         string                `yaml:"reviewed_by,omitempty" json:"reviewed_by,omitempty"`
	EvidenceID         string                `yaml:"evidence_id,omitempty" json:"evidence_id,omitempty"`
	ConceptIDs         []string              `yaml:"concept_ids,omitempty" json:"concept_ids,omitempty"`
	AcceptanceCriteria []AcceptanceCriterion `yaml:"acceptance_criteria,omitempty" json:"acceptance_criteria,omitempty"`
}

// AcceptanceCriterion defines a Given/When/Then acceptance criterion for a Requirement.
type AcceptanceCriterion struct {
	ID         string `yaml:"id" json:"id"`
	Given      string `yaml:"given" json:"given"`
	When       string `yaml:"when" json:"when"`
	Then       string `yaml:"then" json:"then"`
	EvidenceID string `yaml:"evidence_id,omitempty" json:"evidence_id,omitempty"`
}

// EvidenceSpan points to a committed source code or document span backing an assertion.
type EvidenceSpan struct {
	ID            string `yaml:"id" json:"id"`
	Kind          string `yaml:"kind,omitempty" json:"kind,omitempty"`
	Path          string `yaml:"path" json:"path"`
	StartLine     int    `yaml:"start_line" json:"start_line"`
	EndLine       int    `yaml:"end_line" json:"end_line"`
	ContentSHA256 string `yaml:"content_sha256,omitempty" json:"content_sha256,omitempty"`
	SymbolID      string `yaml:"symbol_id,omitempty" json:"symbol_id,omitempty"`
	ChunkID       string `yaml:"chunk_id,omitempty" json:"chunk_id,omitempty"`
}

// Assertion links a Concept to a canonical SymbolID or object via a canonical predicate.
type Assertion struct {
	ID          string   `yaml:"id" json:"id"`
	ConceptID   string   `yaml:"concept_id,omitempty" json:"concept_id,omitempty"`
	SubjectID   string   `yaml:"subject_id,omitempty" json:"subject_id,omitempty"`
	SymbolID    string   `yaml:"symbol_id,omitempty" json:"symbol_id,omitempty"`
	ObjectID    string   `yaml:"object_id,omitempty" json:"object_id,omitempty"`
	Predicate   string   `yaml:"predicate" json:"predicate"`
	Confidence  float64  `yaml:"confidence,omitempty" json:"confidence,omitempty"`
	Provenance  string   `yaml:"provenance,omitempty" json:"provenance,omitempty"`
	Evidence    string   `yaml:"evidence,omitempty" json:"evidence,omitempty"`
	EvidenceID  string   `yaml:"evidence_id,omitempty" json:"evidence_id,omitempty"`
	EvidenceIDs []string `yaml:"evidence_ids,omitempty" json:"evidence_ids,omitempty"`
	Status      Status   `yaml:"status,omitempty" json:"status,omitempty"`
	DriftStatus string   `yaml:"drift_status,omitempty" json:"drift_status,omitempty"`
	ReviewedBy  string   `yaml:"reviewed_by,omitempty" json:"reviewed_by,omitempty"`
}

// PackLoadOptions configures trust boundaries when merging a domain ontology pack
// into an spi.OntologyStore. The zero value is safe by default (TrustPack: false),
// downgrading self-declared status: verified entries to proposed and protecting
// pre-existing verified entries from overwrite.
type PackLoadOptions struct {
	TrustPack bool `json:"trust_pack"`
}

// MergeReport summarizes the records seeded and upserted by MergePack and
// MergePackWithOptions.
type MergeReport struct {
	PackID               string   `json:"pack_id"`
	Version              string   `json:"version"`
	CoreConceptsSeeded   int      `json:"core_concepts_seeded"`
	ConceptsUpserted     int      `json:"concepts_upserted"`
	TermsUpserted        int      `json:"terms_upserted"`
	RequirementsUpserted int      `json:"requirements_upserted"`
	EvidenceUpserted     int      `json:"evidence_upserted"`
	AssertionsUpserted   int      `json:"assertions_upserted"`
	TrustPack            bool     `json:"trust_pack,omitempty"`
	DowngradedVerified   int      `json:"downgraded_verified,omitempty"`
	SkippedVerified      int      `json:"skipped_verified,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`
}
