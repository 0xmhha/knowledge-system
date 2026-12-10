package ontology

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const maxPackFileBytes = 16 * 1024 * 1024

var (
	// ErrPackValidation indicates a structural or semantic validation error in a domain pack.
	ErrPackValidation = errors.New("ontology: invalid domain pack")
	// ErrPackPoisoned indicates a security threat (prompt injection, BiDi spoofing,
	// command injection, or leaked secret) detected by the CISO sanitizer gate.
	ErrPackPoisoned = errors.New("ontology: domain pack rejected by security sanitizer")

	conceptIDPattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	languageTagPattern = regexp.MustCompile(`^[a-zA-Z]{2,3}(?:-[A-Za-z0-9]+)*$`)
)

// ParsePackYAML parses and strictly validates a YAML domain ontology pack,
// enforcing Core 20 immutability and CISO anti-poisoning checks.
func ParsePackYAML(data []byte) (*Pack, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("%w: empty YAML pack", ErrPackValidation)
	}
	var pack Pack
	if err := yaml.Unmarshal(data, &pack); err != nil {
		return nil, fmt.Errorf("%w: decode yaml: %v", ErrPackValidation, err)
	}
	if err := ValidatePack(&pack); err != nil {
		return nil, err
	}
	return &pack, nil
}

// LoadPackFile reads and validates a YAML domain ontology pack from path.
func LoadPackFile(path string) (*Pack, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: pack file path is required", ErrPackValidation)
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return nil, fmt.Errorf("ontology.LoadPackFile: stat %q: %w", trimmed, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: %q is a directory", ErrPackValidation, trimmed)
	}
	if info.Size() > maxPackFileBytes {
		return nil, fmt.Errorf("%w: pack file exceeds %d bytes", ErrPackValidation, maxPackFileBytes)
	}
	data, err := os.ReadFile(trimmed)
	if err != nil {
		return nil, fmt.Errorf("ontology.LoadPackFile: read %q: %w", trimmed, err)
	}
	return ParsePackYAML(data)
}

// ValidatePack verifies structural integrity, Core 20 immutability (TS-17),
// and CISO sanitizer cleanliness (fail-closed on any threat).
func ValidatePack(pack *Pack) error {
	if pack == nil {
		return fmt.Errorf("%w: nil pack", ErrPackValidation)
	}

	packID := strings.TrimSpace(pack.PackID)
	if packID == "" {
		return fmt.Errorf("%w: pack_id is required", ErrPackValidation)
	}
	if strings.EqualFold(packID, CorePackID) {
		return fmt.Errorf("%w: pack_id %q is reserved for the immutable core pack", ErrCoreRedefinition, packID)
	}
	if strings.TrimSpace(pack.Version) == "" {
		return fmt.Errorf("%w: version is required", ErrPackValidation)
	}

	// Gate 1: Core 20 Immutability + structural concept validation.
	seenConcepts := make(map[string]struct{}, len(pack.Concepts))
	for i, c := range pack.Concepts {
		cid := strings.TrimSpace(c.ID)
		if cid == "" {
			return fmt.Errorf("%w: concepts[%d].id is required", ErrPackValidation, i)
		}
		if IsCoreConceptID(cid) {
			return fmt.Errorf("%w: concept %q", ErrCoreRedefinition, cid)
		}
		if !conceptIDPattern.MatchString(cid) {
			return fmt.Errorf("%w: invalid concept id %q", ErrPackValidation, cid)
		}
		if _, dup := seenConcepts[cid]; dup {
			return fmt.Errorf("%w: duplicate concept id %q", ErrPackValidation, cid)
		}
		seenConcepts[cid] = struct{}{}

		if !IsValidConceptKind(c.Kind) {
			return fmt.Errorf("%w: concept %q has invalid kind %q (supported: entity, artifact, process, rule)", ErrPackValidation, cid, c.Kind)
		}
		if strings.TrimSpace(string(c.Status)) != "" {
			if _, err := ParseStatus(string(c.Status)); err != nil {
				return fmt.Errorf("%w: concept %q: %v", ErrPackValidation, cid, err)
			}
		}
		for j, t := range c.Terms {
			if strings.TrimSpace(t.Value) == "" {
				return fmt.Errorf("%w: concept %q terms[%d].value is required", ErrPackValidation, cid, j)
			}
			if !languageTagPattern.MatchString(strings.TrimSpace(t.Lang)) {
				return fmt.Errorf("%w: concept %q terms[%d] has invalid lang %q", ErrPackValidation, cid, j, t.Lang)
			}
		}
	}

	seenReqs := make(map[string]struct{}, len(pack.Requirements))
	for i, r := range pack.Requirements {
		rid := strings.TrimSpace(r.ID)
		if rid == "" {
			return fmt.Errorf("%w: requirements[%d].id is required", ErrPackValidation, i)
		}
		if _, dup := seenReqs[rid]; dup {
			return fmt.Errorf("%w: duplicate requirement id %q", ErrPackValidation, rid)
		}
		seenReqs[rid] = struct{}{}
		if strings.TrimSpace(r.Title) == "" {
			return fmt.Errorf("%w: requirement %q title is required", ErrPackValidation, rid)
		}
		if strings.TrimSpace(string(r.Status)) != "" {
			if _, err := ParseStatus(string(r.Status)); err != nil {
				return fmt.Errorf("%w: requirement %q: %v", ErrPackValidation, rid, err)
			}
		}
		for j, ac := range r.AcceptanceCriteria {
			if strings.TrimSpace(ac.ID) == "" {
				return fmt.Errorf("%w: requirement %q acceptance_criteria[%d].id is required", ErrPackValidation, rid, j)
			}
		}
	}

	seenEvidence := make(map[string]struct{}, len(pack.EvidenceSpans))
	for i, sp := range pack.EvidenceSpans {
		eid := strings.TrimSpace(sp.ID)
		if eid == "" {
			return fmt.Errorf("%w: evidence_spans[%d].id is required", ErrPackValidation, i)
		}
		if _, dup := seenEvidence[eid]; dup {
			return fmt.Errorf("%w: duplicate evidence span id %q", ErrPackValidation, eid)
		}
		seenEvidence[eid] = struct{}{}
		if sp.StartLine < 0 || sp.EndLine < sp.StartLine {
			return fmt.Errorf("%w: evidence span %q has invalid line range %d-%d", ErrPackValidation, eid, sp.StartLine, sp.EndLine)
		}
	}

	seenAssertions := make(map[string]struct{}, len(pack.Assertions))
	for i, a := range pack.Assertions {
		aid := strings.TrimSpace(a.ID)
		if aid == "" {
			return fmt.Errorf("%w: assertions[%d].id is required", ErrPackValidation, i)
		}
		if _, dup := seenAssertions[aid]; dup {
			return fmt.Errorf("%w: duplicate assertion id %q", ErrPackValidation, aid)
		}
		seenAssertions[aid] = struct{}{}

		cid := firstNonEmpty(a.ConceptID, a.SubjectID)
		if cid == "" {
			return fmt.Errorf("%w: assertion %q requires concept_id or subject_id", ErrPackValidation, aid)
		}
		if _, ok := NormalizePredicate(a.Predicate); !ok {
			return fmt.Errorf("%w: assertion %q has invalid predicate %q", ErrPackValidation, aid, a.Predicate)
		}
		if strings.TrimSpace(string(a.Status)) != "" {
			if _, err := ParseStatus(string(a.Status)); err != nil {
				return fmt.Errorf("%w: assertion %q: %v", ErrPackValidation, aid, err)
			}
		}
		if math.IsNaN(a.Confidence) || math.IsInf(a.Confidence, 0) || a.Confidence < 0 || a.Confidence > 1 {
			return fmt.Errorf("%w: assertion %q confidence %v must be within [0, 1]", ErrPackValidation, aid, a.Confidence)
		}
	}

	// Gate 2: CISO Anti-Poisoning Sanitizer Scan on all pack strings.
	fields := collectPackStrings(pack)
	res := sanitizer.Default().ScanFields(fields...)
	if res.Blocked {
		first := res.Findings[0]
		return fmt.Errorf("%w: rule=%s category=%s", ErrPackPoisoned, first.Rule, first.Category)
	}

	return nil
}

// MergePack re-validates pack (fail-closed with zero partial writes on error),
// seeds the 20 immutable core concepts, and upserts the domain pack's concepts,
// multilingual terms, requirements, evidence spans, and assertions into store.
func MergePack(store spi.OntologyStore, pack *Pack) (MergeReport, error) {
	if store == nil {
		return MergeReport{}, errors.New("ontology.MergePack: store is required")
	}
	if err := ValidatePack(pack); err != nil {
		return MergeReport{}, err
	}

	if err := SeedCoreConcepts(store); err != nil {
		return MergeReport{}, fmt.Errorf("ontology.MergePack: %w", err)
	}

	packID := strings.TrimSpace(pack.PackID)
	packVersion := strings.TrimSpace(pack.Version)
	rep := MergeReport{
		PackID:             packID,
		Version:            packVersion,
		CoreConceptsSeeded: len(coreConceptKinds),
	}

	for _, c := range pack.Concepts {
		cid := strings.TrimSpace(c.ID)
		name := firstNonEmpty(c.Name, preferredTermValue(c.Terms), cid)
		desc := firstNonEmpty(c.Definition, c.Description)
		attrsJSON, err := marshalConceptAttrs(c)
		if err != nil {
			return rep, fmt.Errorf("ontology.MergePack: concept %q attrs: %w", cid, err)
		}
		status := defaultStatus(c.Status, StatusProposed)

		if err := store.UpsertConcept(spi.OntologyConcept{
			ConceptID:   cid,
			Name:        name,
			Kind:        strings.ToLower(strings.TrimSpace(c.Kind)),
			Description: desc,
			ParentID:    strings.TrimSpace(c.ParentID),
			PackID:      packID,
			PackVersion: packVersion,
			Status:      string(status),
			ReviewedBy:  strings.TrimSpace(c.ReviewedBy),
			AttrsJSON:   attrsJSON,
		}); err != nil {
			return rep, fmt.Errorf("ontology.MergePack: upsert concept %q: %w", cid, err)
		}
		rep.ConceptsUpserted++

		for _, t := range c.Terms {
			lang := strings.ToLower(strings.TrimSpace(t.Lang))
			val := strings.TrimSpace(t.Value)
			termID := strings.TrimSpace(t.ID)
			if termID == "" {
				termID = deterministicTermID(packID, cid, lang, val)
			}
			if err := store.UpsertTerm(spi.OntologyTerm{
				TermID:    termID,
				ConceptID: cid,
				Lang:      lang,
				Value:     val,
				Preferred: t.Preferred,
			}); err != nil {
				return rep, fmt.Errorf("ontology.MergePack: upsert term %q: %w", termID, err)
			}
			rep.TermsUpserted++
		}
	}

	for _, r := range pack.Requirements {
		rid := strings.TrimSpace(r.ID)
		conceptIDsJSON, err := marshalJSONOrDefault(r.ConceptIDs, "[]")
		if err != nil {
			return rep, fmt.Errorf("ontology.MergePack: requirement %q concept_ids: %w", rid, err)
		}
		criteriaJSON, err := marshalJSONOrDefault(r.AcceptanceCriteria, "[]")
		if err != nil {
			return rep, fmt.Errorf("ontology.MergePack: requirement %q criteria: %w", rid, err)
		}
		if err := store.UpsertRequirement(spi.OntologyRequirement{
			RequirementID:  rid,
			PackID:         packID,
			Title:          strings.TrimSpace(r.Title),
			Statement:      strings.TrimSpace(r.Statement),
			Status:         string(defaultStatus(r.Status, StatusProposed)),
			ConceptIDsJSON: conceptIDsJSON,
			CriteriaJSON:   criteriaJSON,
			ReviewedBy:     strings.TrimSpace(r.ReviewedBy),
		}); err != nil {
			return rep, fmt.Errorf("ontology.MergePack: upsert requirement %q: %w", rid, err)
		}
		rep.RequirementsUpserted++
	}

	for _, sp := range pack.EvidenceSpans {
		eid := strings.TrimSpace(sp.ID)
		if err := store.UpsertEvidenceSpan(spi.OntologyEvidenceSpan{
			EvidenceID:    eid,
			Kind:          firstNonEmpty(sp.Kind, "code"),
			Path:          strings.TrimSpace(sp.Path),
			StartLine:     sp.StartLine,
			EndLine:       sp.EndLine,
			ContentSHA256: strings.TrimSpace(sp.ContentSHA256),
			SymbolID:      strings.TrimSpace(sp.SymbolID),
			ChunkID:       strings.TrimSpace(sp.ChunkID),
		}); err != nil {
			return rep, fmt.Errorf("ontology.MergePack: upsert evidence span %q: %w", eid, err)
		}
		rep.EvidenceUpserted++
	}

	for _, a := range pack.Assertions {
		aid := strings.TrimSpace(a.ID)
		pred, _ := NormalizePredicate(a.Predicate)
		cid := firstNonEmpty(a.ConceptID, a.SubjectID)
		symID := strings.TrimSpace(a.SymbolID)
		objID := strings.TrimSpace(a.ObjectID)
		if symID == "" && objID != "" && isSymbolTargetPredicate(pred) {
			symID = objID
		}
		if objID == "" && symID != "" {
			objID = symID
		}
		conf := a.Confidence
		if conf == 0 {
			conf = 1.0
		}
		evID := firstNonEmpty(a.EvidenceID, firstSliceItem(a.EvidenceIDs))
		if err := store.UpsertAssertion(spi.OntologyAssertion{
			AssertionID: aid,
			ConceptID:   cid,
			SymbolID:    symID,
			ObjectID:    objID,
			Predicate:   pred,
			Confidence:  conf,
			Provenance:  strings.TrimSpace(a.Provenance),
			Evidence:    strings.TrimSpace(a.Evidence),
			EvidenceID:  evID,
			Status:      string(defaultStatus(a.Status, StatusProposed)),
			DriftStatus: firstNonEmpty(a.DriftStatus, "fresh"),
			ReviewedBy:  strings.TrimSpace(a.ReviewedBy),
		}); err != nil {
			return rep, fmt.Errorf("ontology.MergePack: upsert assertion %q: %w", aid, err)
		}
		rep.AssertionsUpserted++
	}

	return rep, nil
}

func collectPackStrings(p *Pack) []string {
	fields := make([]string, 0, 16+len(p.Concepts)*6+len(p.Requirements)*4+len(p.Assertions)*4)
	fields = append(fields, p.PackID, p.Version, p.Description)
	for _, c := range p.Concepts {
		fields = append(fields, c.ID, c.Name, c.Kind, c.Definition, c.Description, c.ParentID, c.ReviewedBy)
		fields = append(fields, c.Includes...)
		fields = append(fields, c.Excludes...)
		for _, t := range c.Terms {
			fields = append(fields, t.ID, t.Lang, t.Value)
		}
	}
	for _, r := range p.Requirements {
		fields = append(fields, r.ID, r.Title, r.Statement, r.ReviewedBy, r.EvidenceID)
		fields = append(fields, r.ConceptIDs...)
		for _, ac := range r.AcceptanceCriteria {
			fields = append(fields, ac.ID, ac.Given, ac.When, ac.Then, ac.EvidenceID)
		}
	}
	for _, sp := range p.EvidenceSpans {
		fields = append(fields, sp.ID, sp.Kind, sp.Path, sp.ContentSHA256, sp.SymbolID, sp.ChunkID)
	}
	for _, a := range p.Assertions {
		fields = append(fields,
			a.ID, a.ConceptID, a.SubjectID, a.SymbolID, a.ObjectID,
			a.Predicate, a.Provenance, a.Evidence, a.EvidenceID, a.ReviewedBy,
		)
		fields = append(fields, a.EvidenceIDs...)
	}
	return fields
}

func marshalConceptAttrs(c Concept) (string, error) {
	if len(c.Attrs) == 0 && len(c.Includes) == 0 && len(c.Excludes) == 0 && strings.TrimSpace(c.Definition) == "" {
		return "{}", nil
	}
	attrs := make(map[string]any, len(c.Attrs)+3)
	for k, v := range c.Attrs {
		attrs[k] = v
	}
	if len(c.Includes) > 0 {
		attrs["includes"] = c.Includes
	}
	if len(c.Excludes) > 0 {
		attrs["excludes"] = c.Excludes
	}
	if def := strings.TrimSpace(c.Definition); def != "" {
		attrs["definition"] = def
	}
	raw, err := json.Marshal(attrs)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func marshalJSONOrDefault(v any, dflt string) (string, error) {
	switch s := v.(type) {
	case []string:
		if len(s) == 0 {
			return dflt, nil
		}
	case []AcceptanceCriterion:
		if len(s) == 0 {
			return dflt, nil
		}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func deterministicTermID(packID, conceptID, lang, val string) string {
	sum := sha256.Sum256([]byte(packID + "\x00" + conceptID + "\x00" + lang + "\x00" + normalizeQuery(val)))
	return fmt.Sprintf("%s:%s:%s:%s", packID, conceptID, lang, hex.EncodeToString(sum[:6]))
}

func preferredTermValue(terms []Term) string {
	for _, t := range terms {
		if t.Preferred && strings.TrimSpace(t.Value) != "" {
			return strings.TrimSpace(t.Value)
		}
	}
	for _, t := range terms {
		if strings.TrimSpace(t.Value) != "" {
			return strings.TrimSpace(t.Value)
		}
	}
	return ""
}

func defaultStatus(s, dflt Status) Status {
	if strings.TrimSpace(string(s)) == "" {
		return dflt
	}
	parsed, err := ParseStatus(string(s))
	if err != nil {
		return dflt
	}
	return parsed
}

func isSymbolTargetPredicate(pred string) bool {
	switch pred {
	case PredicateImplementedBy, PredicateTestedBy, PredicateConstrains, PredicateCheckedBy:
		return true
	default:
		return false
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstSliceItem(vals []string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
