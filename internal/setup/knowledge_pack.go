package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

var (
	kpPackIDPattern     = regexp.MustCompile(`^[a-z][a-z0-9]*(?:\.[a-z][a-z0-9]*)+$`)
	kpLocalIDPattern    = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	kpVersionPattern    = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	kpDigestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	kpInstanceIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._:-]{0,127}$`)
)

// KnowledgeTypeRef identifies a concept or relation type within a pack.
type KnowledgeTypeRef struct {
	PackID  string `yaml:"pack_id" json:"pack_id"`
	LocalID string `yaml:"local_id" json:"local_id"`
}

// KnowledgeDependency pins an external pack dependency by version and digest.
type KnowledgeDependency struct {
	PackID  string `yaml:"pack_id" json:"pack_id"`
	Version string `yaml:"version" json:"version"`
	Digest  string `yaml:"digest" json:"digest"`
}

// KnowledgeConceptType defines one typed concept inside a local knowledge pack.
type KnowledgeConceptType struct {
	ID         string            `yaml:"id" json:"id"`
	Kind       string            `yaml:"kind" json:"kind"`
	Definition string            `yaml:"definition" json:"definition"`
	Extends    *KnowledgeTypeRef `yaml:"extends,omitempty" json:"extends,omitempty"`
}

// KnowledgeRelationType defines a typed directed relation between two concept types.
type KnowledgeRelationType struct {
	Predicate        string           `yaml:"predicate" json:"predicate"`
	SubjectType      KnowledgeTypeRef `yaml:"subject_type" json:"subject_type"`
	ObjectType       KnowledgeTypeRef `yaml:"object_type" json:"object_type"`
	Direction        string           `yaml:"direction" json:"direction"`
	Cardinality      string           `yaml:"cardinality" json:"cardinality"`
	RequiredEvidence bool             `yaml:"required_evidence" json:"required_evidence"`
	ReviewRule       string           `yaml:"review_rule" json:"review_rule"`
}

// KnowledgeConstraint represents a pack-level rule or constraint.
type KnowledgeConstraint struct {
	ID          string `yaml:"id" json:"id"`
	Description string `yaml:"description" json:"description"`
}

// KnowledgePack is the parsed contents of a local pack.yaml file.
type KnowledgePack struct {
	PackSchemaVersion   int                     `yaml:"pack_schema_version" json:"pack_schema_version"`
	PackID              string                  `yaml:"pack_id" json:"pack_id"`
	Version             string                  `yaml:"version" json:"version"`
	Owner               string                  `yaml:"owner" json:"owner"`
	Scope               string                  `yaml:"scope" json:"scope"`
	Requires            []KnowledgeDependency   `yaml:"requires" json:"requires"`
	Concepts            []KnowledgeConceptType  `yaml:"concepts" json:"concepts"`
	RelationTypes       []KnowledgeRelationType `yaml:"relation_types" json:"relation_types"`
	Constraints         []KnowledgeConstraint   `yaml:"constraints" json:"constraints"`
	CompetencyQuestions []string                `yaml:"competency_questions" json:"competency_questions"`
}

// LoadedKnowledgePack pairs a validated pack with its root directory and tree digest.
type LoadedKnowledgePack struct {
	Pack   KnowledgePack
	Root   string
	Digest string
}

// KnowledgeSelection selects one local pack from .cks/knowledge/manifest.yaml.
type KnowledgeSelection struct {
	PackID  string `yaml:"pack_id" json:"pack_id"`
	Version string `yaml:"version" json:"version"`
	Source  string `yaml:"source" json:"source"`
	SHA256  string `yaml:"sha256" json:"sha256"`
}

// KnowledgeManifest represents .cks/knowledge/manifest.yaml.
type KnowledgeManifest struct {
	SchemaVersion int                    `yaml:"schema_version" json:"schema_version"`
	ProjectID     string                 `yaml:"project_id" json:"project_id"`
	SelectedPacks []KnowledgeSelection   `yaml:"selected_packs" json:"selected_packs"`
	OverlayRoot   string                 `yaml:"overlay_root" json:"overlay_root"`
	ReviewPolicy  *KnowledgeReviewQuorum `yaml:"review_policy" json:"review_policy,omitempty"`
}

// KnowledgeReviewQuorum specifies the minimum distinct approvals required.
type KnowledgeReviewQuorum struct {
	MinApprovals int `yaml:"min_approvals" json:"min_approvals"`
}

// LockedKnowledgePack records a locked pack's version, digest, and dependencies.
type LockedKnowledgePack struct {
	PackID       string                `json:"pack_id"`
	Version      string                `json:"version"`
	Digest       string                `json:"digest"`
	Dependencies []KnowledgeDependency `json:"dependencies"`
	OriginID     string                `json:"origin_id"`
}

// KnowledgeLock represents .cks/knowledge/knowledge.lock.json.
type KnowledgeLock struct {
	ProjectID         string                `json:"project_id"`
	PackSchemaVersion int                   `json:"pack_schema_version"`
	Packs             []LockedKnowledgePack `json:"packs"`
	OverlayDigest     string                `json:"overlay_digest"`
	LockDigest        string                `json:"lock_digest,omitempty"`
}

// KnowledgeSourceRef points to a source-backed record inside the repo or pack.
type KnowledgeSourceRef struct {
	OriginID string `yaml:"origin_id" json:"origin_id"`
	Path     string `yaml:"path" json:"path"`
}

// KnowledgePolicy represents a project policy YAML record.
type KnowledgePolicy struct {
	ID            string             `yaml:"id" json:"id"`
	Type          KnowledgeTypeRef   `yaml:"type" json:"type"`
	Statement     string             `yaml:"statement" json:"statement"`
	Owner         string             `yaml:"owner" json:"owner"`
	Scope         map[string]string  `yaml:"scope" json:"scope"`
	EffectiveFrom string             `yaml:"effective_from" json:"effective_from"`
	EffectiveTo   string             `yaml:"effective_to" json:"effective_to"`
	Status        string             `yaml:"status" json:"status"`
	ReviewedBy    string             `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewReason  string             `yaml:"review_reason" json:"review_reason"`
	Visibility    string             `yaml:"visibility" json:"visibility"`
	ConflictsWith []string           `yaml:"conflicts_with" json:"conflicts_with"`
	SourceRef     KnowledgeSourceRef `yaml:"source_ref" json:"source_ref"`
}

// KnowledgeDecision represents a project ADR markdown record.
type KnowledgeDecision struct {
	ID             string             `yaml:"id" json:"id"`
	Type           KnowledgeTypeRef   `yaml:"type" json:"type"`
	Problem        string             `yaml:"problem" json:"problem"`
	Decision       string             `yaml:"decision" json:"decision"`
	Rationale      string             `yaml:"rationale" json:"rationale"`
	Alternatives   []string           `yaml:"alternatives" json:"alternatives"`
	Assumptions    []string           `yaml:"assumptions" json:"assumptions"`
	Scope          map[string]string  `yaml:"scope" json:"scope"`
	Date           string             `yaml:"date" json:"date"`
	Status         string             `yaml:"status" json:"status"`
	ReviewedBy     string             `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewReason   string             `yaml:"review_reason" json:"review_reason"`
	Visibility     string             `yaml:"visibility" json:"visibility"`
	Supersedes     string             `yaml:"supersedes" json:"supersedes"`
	RequirementIDs []string           `yaml:"requirement_ids" json:"requirement_ids"`
	SourceRef      KnowledgeSourceRef `yaml:"source_ref" json:"source_ref"`
	Body           string             `yaml:"-" json:"body"`
}

// KnowledgeInstanceRef identifies an endpoint instance in a relation.
type KnowledgeInstanceRef struct {
	ID   string           `yaml:"id" json:"id"`
	Type KnowledgeTypeRef `yaml:"type" json:"type"`
}

// KnowledgeRelationInstance links two typed knowledge instances.
type KnowledgeRelationInstance struct {
	ID           string               `yaml:"id" json:"id"`
	Type         KnowledgeTypeRef     `yaml:"type" json:"type"`
	Subject      KnowledgeInstanceRef `yaml:"subject" json:"subject"`
	Object       KnowledgeInstanceRef `yaml:"object" json:"object"`
	Status       string               `yaml:"status" json:"status"`
	ReviewedBy   string               `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewReason string               `yaml:"review_reason" json:"review_reason"`
	Visibility   string               `yaml:"visibility" json:"visibility"`
	SourceRef    KnowledgeSourceRef   `yaml:"source_ref" json:"source_ref"`
	EvidenceRefs []KnowledgeSourceRef `yaml:"evidence_refs" json:"evidence_refs"`
}

// KnowledgeTraceLink binds a decision to requirement, criterion, code, and test IDs.
type KnowledgeTraceLink struct {
	ID              string               `yaml:"id" json:"id"`
	DecisionID      string               `yaml:"decision_id" json:"decision_id"`
	RequirementID   string               `yaml:"requirement_id" json:"requirement_id"`
	CriterionID     string               `yaml:"criterion_id" json:"criterion_id"`
	CodeCanonicalID string               `yaml:"code_canonical_id" json:"code_canonical_id"`
	TestCanonicalID string               `yaml:"test_canonical_id" json:"test_canonical_id"`
	Status          string               `yaml:"status" json:"status"`
	ReviewedBy      string               `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewReason    string               `yaml:"review_reason" json:"review_reason"`
	Visibility      string               `yaml:"visibility" json:"visibility"`
	SourceRef       KnowledgeSourceRef   `yaml:"source_ref" json:"source_ref"`
	EvidenceRefs    []KnowledgeSourceRef `yaml:"evidence_refs" json:"evidence_refs"`
}

// KnowledgeBasisSpan records a line range backing a declared unknown.
type KnowledgeBasisSpan struct {
	Path      string `yaml:"path" json:"path"`
	StartLine int    `yaml:"start_line" json:"start_line"`
	EndLine   int    `yaml:"end_line" json:"end_line"`
}

// KnowledgeDeclaredUnknown records an explicitly undecided project fact.
type KnowledgeDeclaredUnknown struct {
	ID           string               `yaml:"id" json:"id"`
	Statement    string               `yaml:"statement" json:"statement"`
	Scope        map[string]string    `yaml:"scope" json:"scope"`
	RecordedOn   string               `yaml:"recorded_on" json:"recorded_on"`
	ResolvedOn   string               `yaml:"resolved_on" json:"resolved_on"`
	MatchAny     [][]string           `yaml:"match_any" json:"match_any"`
	Basis        []KnowledgeBasisSpan `yaml:"basis" json:"basis"`
	Status       string               `yaml:"status" json:"status"`
	ReviewedBy   string               `yaml:"reviewed_by" json:"reviewed_by"`
	ReviewReason string               `yaml:"review_reason" json:"review_reason"`
	Visibility   string               `yaml:"visibility" json:"visibility"`
	SourceRef    KnowledgeSourceRef   `yaml:"source_ref" json:"source_ref"`
}

// KnowledgeReviewRecord records a human review vote bound to exact source bytes.
type KnowledgeReviewRecord struct {
	TargetKind   string             `yaml:"target_kind" json:"target_kind"`
	TargetID     string             `yaml:"target_id" json:"target_id"`
	TargetRef    KnowledgeSourceRef `yaml:"target_ref" json:"target_ref"`
	TargetSHA256 string             `yaml:"target_sha256" json:"target_sha256"`
	SnapshotID   string             `yaml:"snapshot_id" json:"snapshot_id"`
	Decision     string             `yaml:"decision" json:"decision"`
	Reviewer     string             `yaml:"reviewer" json:"reviewer"`
	Reason       string             `yaml:"reason" json:"reason"`
	ReviewedAt   string             `yaml:"reviewed_at" json:"reviewed_at"`
}

// KnowledgeConflict represents a detected conflict between verified policies.
type KnowledgeConflict struct {
	LeftID  string `json:"left_id"`
	RightID string `json:"right_id"`
	Reason  string `json:"reason"`
}

// KnowledgeInstances aggregates validated overlay records for a project.
type KnowledgeInstances struct {
	Policies   []KnowledgePolicy           `json:"policies"`
	Decisions  []KnowledgeDecision         `json:"decisions"`
	Relations  []KnowledgeRelationInstance `json:"relations"`
	TraceLinks []KnowledgeTraceLink        `json:"trace_links"`
	Unknowns   []KnowledgeDeclaredUnknown  `json:"unknowns"`
	Reviews    []KnowledgeReviewRecord     `json:"reviews"`
	Conflicts  []KnowledgeConflict         `json:"conflicts"`
}

// WorksheetSource pins the file and line-range provenance of a worksheet risk item.
type WorksheetSource struct {
	Path          string `yaml:"path" json:"path"`
	First         int    `yaml:"first" json:"first"`
	Last          int    `yaml:"last" json:"last"`
	FileSHA256    string `yaml:"file_sha256" json:"file_sha256"`
	ContentSHA256 string `yaml:"content_sha256" json:"content_sha256"`
}

// WorksheetReference names a reference document inside a worksheet catalog.
type WorksheetReference struct {
	Label  string          `yaml:"label"`
	Source WorksheetSource `yaml:"source"`
}

// WorksheetRisk describes one curated risk entry inside a worksheet catalog.
type WorksheetRisk struct {
	ID           string           `yaml:"id"`
	Label        string           `yaml:"label"`
	MappingLabel string           `yaml:"mapping_label"`
	Keywords     []string         `yaml:"keywords"`
	Type         KnowledgeTypeRef `yaml:"type"`
	Source       WorksheetSource  `yaml:"source"`
}

// WorksheetCatalog holds curated worksheet risks for a pinned local pack.
type WorksheetCatalog struct {
	SchemaVersion int                  `yaml:"catalog_schema_version"`
	PackID        string               `yaml:"pack_id"`
	PackVersion   string               `yaml:"pack_version"`
	Title         string               `yaml:"title"`
	Authority     string               `yaml:"authority"`
	Scope         string               `yaml:"scope"`
	References    []WorksheetReference `yaml:"references"`
	Items         []WorksheetRisk      `yaml:"items"`
	Digest        string               `yaml:"-"`
	SourceRoot    string               `yaml:"-"`
}

// ReadKnowledgeManifest loads and validates <projectRoot>/.cks/knowledge/manifest.yaml.
func ReadKnowledgeManifest(projectRoot string) (KnowledgeManifest, error) {
	root, err := kpRegisteredDir(projectRoot, ".cks/knowledge")
	if err != nil {
		return KnowledgeManifest{}, err
	}
	buf, err := ReadSourceFileNoFollow(root, "manifest.yaml", 1<<20)
	if err != nil {
		return KnowledgeManifest{}, fmt.Errorf("pack_incompatible: read knowledge manifest: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(buf))
	decoder.KnownFields(true)
	var m KnowledgeManifest
	if err := decoder.Decode(&m); err != nil {
		return KnowledgeManifest{}, fmt.Errorf("pack_incompatible: manifest YAML: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return KnowledgeManifest{}, fmt.Errorf("pack_incompatible: multiple manifest YAML documents")
	}
	if m.SchemaVersion != 1 || strings.TrimSpace(m.ProjectID) == "" || m.OverlayRoot != ".cks/knowledge" {
		return KnowledgeManifest{}, fmt.Errorf("pack_incompatible: invalid knowledge manifest header")
	}
	if m.ReviewPolicy == nil {
		m.ReviewPolicy = &KnowledgeReviewQuorum{MinApprovals: 1}
	}
	if m.ReviewPolicy.MinApprovals < 1 {
		return KnowledgeManifest{}, fmt.Errorf("pack_incompatible: review_policy.min_approvals must be positive")
	}
	return m, nil
}

// BuildKnowledgeLock validates selected packs and overlay records and computes a deterministic lock.
func BuildKnowledgeLock(projectRoot string) (KnowledgeLock, error) {
	m, err := ReadKnowledgeManifest(projectRoot)
	if err != nil {
		return KnowledgeLock{}, err
	}
	root, err := kpRegisteredDir(projectRoot, m.OverlayRoot)
	if err != nil {
		return KnowledgeLock{}, err
	}
	_, overlayDigest, err := kpInventory(root, true)
	if err != nil {
		return KnowledgeLock{}, err
	}
	loaded := make([]LoadedKnowledgePack, 0, len(m.SelectedPacks))
	selected := map[string]bool{}
	for _, selection := range m.SelectedPacks {
		if !kpPackIDPattern.MatchString(selection.PackID) || !kpVersionPattern.MatchString(selection.Version) ||
			!kpDigestPattern.MatchString(selection.SHA256) || selected[selection.PackID] {
			return KnowledgeLock{}, fmt.Errorf("pack_incompatible: invalid or duplicate selected pack %q", selection.PackID)
		}
		selected[selection.PackID] = true
		packRoot, err := kpRegisteredDir(projectRoot, selection.Source)
		if err != nil {
			return KnowledgeLock{}, err
		}
		pack, err := loadKnowledgePack(packRoot)
		if err != nil {
			return KnowledgeLock{}, err
		}
		if pack.Pack.PackID != selection.PackID || pack.Pack.Version != selection.Version || pack.Digest != selection.SHA256 {
			return KnowledgeLock{}, fmt.Errorf("pack_lock_mismatch: selected pack %q differs from registered version or digest", selection.PackID)
		}
		loaded = append(loaded, pack)
	}
	ordered, err := resolveKnowledgePacks(loaded)
	if err != nil {
		return KnowledgeLock{}, err
	}
	if _, err := loadKnowledgeInstancesWithQuorum(root, ordered, m.ReviewPolicy.MinApprovals); err != nil {
		return KnowledgeLock{}, err
	}
	lock := KnowledgeLock{ProjectID: m.ProjectID, PackSchemaVersion: 1, Packs: []LockedKnowledgePack{}, OverlayDigest: overlayDigest}
	for _, pack := range ordered {
		deps := append([]KnowledgeDependency(nil), pack.Pack.Requires...)
		sort.Slice(deps, func(i, j int) bool { return deps[i].PackID < deps[j].PackID })
		lock.Packs = append(lock.Packs, LockedKnowledgePack{
			PackID: pack.Pack.PackID, Version: pack.Pack.Version,
			Digest: pack.Digest, Dependencies: deps, OriginID: "knowledge:" + pack.Pack.PackID,
		})
	}
	if err := lock.stamp(); err != nil {
		return KnowledgeLock{}, err
	}
	return lock, nil
}

func (l *KnowledgeLock) stamp() error {
	if l == nil || l.ProjectID == "" || l.PackSchemaVersion != 1 || !kpDigestPattern.MatchString(l.OverlayDigest) {
		return fmt.Errorf("pack_incompatible: invalid knowledge lock")
	}
	l.LockDigest = ""
	data, err := json.Marshal(*l)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	l.LockDigest = hex.EncodeToString(sum[:])
	return nil
}

// VerifyKnowledgeLock verifies <projectRoot>/.cks/knowledge/knowledge.lock.json against live bytes.
func VerifyKnowledgeLock(projectRoot string) (KnowledgeLock, error) {
	want, err := BuildKnowledgeLock(projectRoot)
	if err != nil {
		return KnowledgeLock{}, err
	}
	root, err := kpRegisteredDir(projectRoot, ".cks/knowledge")
	if err != nil {
		return KnowledgeLock{}, err
	}
	buf, err := ReadSourceFileNoFollow(root, "knowledge.lock.json", 1<<20)
	if err != nil {
		return KnowledgeLock{}, fmt.Errorf("pack_lock_mismatch: lock file missing: %w", err)
	}
	var got KnowledgeLock
	decoder := json.NewDecoder(bytes.NewReader(buf))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		return KnowledgeLock{}, fmt.Errorf("pack_lock_mismatch: invalid lock: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return KnowledgeLock{}, fmt.Errorf("pack_lock_mismatch: trailing lock data")
	}
	if got.LockDigest != want.LockDigest || !bytes.Equal(kpMustJSON(got), kpMustJSON(want)) {
		return KnowledgeLock{}, fmt.Errorf("pack_lock_mismatch: saved lock differs from current registered bytes")
	}
	return want, nil
}

// LoadRegisteredKnowledgePack validates and hashes a project-relative local pack directory.
func LoadRegisteredKnowledgePack(projectRoot, source string) (LoadedKnowledgePack, error) {
	root, err := kpRegisteredDir(projectRoot, source)
	if err != nil {
		return LoadedKnowledgePack{}, err
	}
	return loadKnowledgePack(root)
}

// LoadProjectKnowledgeInstances loads validated overlay instances for projectRoot.
func LoadProjectKnowledgeInstances(projectRoot string) (KnowledgeInstances, error) {
	m, err := ReadKnowledgeManifest(projectRoot)
	if err != nil {
		return KnowledgeInstances{}, err
	}
	overlay, err := kpRegisteredDir(projectRoot, m.OverlayRoot)
	if err != nil {
		return KnowledgeInstances{}, err
	}
	var packs []LoadedKnowledgePack
	for _, selected := range m.SelectedPacks {
		root, err := kpRegisteredDir(projectRoot, selected.Source)
		if err != nil {
			return KnowledgeInstances{}, err
		}
		pack, err := loadKnowledgePack(root)
		if err != nil {
			return KnowledgeInstances{}, err
		}
		if pack.Pack.PackID != selected.PackID || pack.Pack.Version != selected.Version || pack.Digest != selected.SHA256 {
			return KnowledgeInstances{}, fmt.Errorf("pack_lock_mismatch: selected pack bytes changed")
		}
		packs = append(packs, pack)
	}
	ordered, err := resolveKnowledgePacks(packs)
	if err != nil {
		return KnowledgeInstances{}, err
	}
	return loadKnowledgeInstancesWithQuorum(overlay, ordered, m.ReviewPolicy.MinApprovals)
}

// LoadRetainedProjectKnowledgeInstances materializes retained knowledge inputs from versionDir and validates them.
func LoadRetainedProjectKnowledgeInstances(versionDir string) (KnowledgeInstances, KnowledgeLock, error) {
	ctx := context.Background()
	identity, err := InspectVersionIdentityContext(ctx, versionDir)
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	if identity == nil {
		return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("reindex_required: retained knowledge needs a pinned dataset")
	}
	root, ctx, cleanup, err := MaterializeRetainedReadTreeGuardedContext(ctx, versionDir)
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	defer cleanup()
	manifest, err := ReadKnowledgeManifest(root)
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	if manifest.ProjectID != identity.Source.ProjectID {
		return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("snapshot_mismatch: knowledge project differs from candidate")
	}
	data, err := os.ReadFile(filepath.Join(versionDir, "sources", "manifest.json"))
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	var archive CapturedSource
	if err := json.Unmarshal(data, &archive); err != nil || archive.Identity != identity.Source {
		return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("snapshot_mismatch: retained knowledge inventory differs from candidate")
	}
	selected := make(map[string]string, len(manifest.SelectedPacks))
	for _, pack := range manifest.SelectedPacks {
		if !kpPackIDPattern.MatchString(pack.PackID) || !kpSafeRetainedPackPath(pack.Source) || selected[pack.PackID] != "" {
			return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("pack_incompatible: unsafe or duplicate selected pack")
		}
		selected[pack.PackID] = strings.TrimPrefix(pack.Source, "./")
	}
	seen := map[string]bool{}
	for _, file := range archive.Files {
		if !strings.HasPrefix(file.OriginID, "knowledge:") {
			continue
		}
		packID := strings.TrimPrefix(file.OriginID, "knowledge:")
		source, ok := selected[packID]
		if !ok {
			return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("pack_incompatible: unselected knowledge origin")
		}
		buf, _, _, err := ReadRetainedFileContext(ctx, versionDir, file.OriginID, file.Path)
		if err != nil {
			return KnowledgeInstances{}, KnowledgeLock{}, err
		}
		if err := kpWriteRetainedPackFile(root, source, file.Path, buf); err != nil {
			return KnowledgeInstances{}, KnowledgeLock{}, err
		}
		seen[packID] = true
	}
	for id := range selected {
		if !seen[id] {
			return KnowledgeInstances{}, KnowledgeLock{}, fmt.Errorf("source_missing: selected pack %q has no archived files", id)
		}
	}
	lock, err := VerifyKnowledgeLock(root)
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	instances, err := LoadProjectKnowledgeInstances(root)
	if err != nil {
		return KnowledgeInstances{}, KnowledgeLock{}, err
	}
	return instances, lock, nil
}

// ValidateKnowledgeReviewRecord checks a locally authored review before writing.
func ValidateKnowledgeReviewRecord(record KnowledgeReviewRecord) error {
	if record.TargetKind != "policy" && record.TargetKind != "decision" && record.TargetKind != "relation" && record.TargetKind != "trace-link" && record.TargetKind != "unknown" ||
		!kpInstanceIDPattern.MatchString(record.TargetID) || record.TargetRef.OriginID != "repo" ||
		!strings.HasPrefix(record.TargetRef.Path, ".cks/knowledge/") || !kpSafeRetainedPackPath(record.TargetRef.Path) ||
		!kpDigestPattern.MatchString(record.TargetSHA256) || !kpDigestPattern.MatchString(record.SnapshotID) ||
		(record.Decision != "verified" && record.Decision != "rejected") ||
		!kpInstanceIDPattern.MatchString(record.Reviewer) || strings.TrimSpace(record.Reason) == "" {
		return fmt.Errorf("evidence_unverified: invalid review record")
	}
	if _, err := time.Parse(time.RFC3339, record.ReviewedAt); err != nil {
		return fmt.Errorf("evidence_unverified: invalid review timestamp")
	}
	return nil
}

// LoadWorksheetCatalogs loads worksheet-catalog.yaml files from pinned local packs.
func LoadWorksheetCatalogs(projectRoot string, selections []KnowledgeSelection) ([]WorksheetCatalog, error) {
	if len(selections) > 32 {
		return nil, fmt.Errorf("pack_incompatible: too many worksheet packs")
	}
	loaded := make([]LoadedKnowledgePack, 0, len(selections))
	sources := map[string]string{}
	for _, selected := range selections {
		if !kpPackIDPattern.MatchString(selected.PackID) || !kpVersionPattern.MatchString(selected.Version) || !kpDigestPattern.MatchString(selected.SHA256) || sources[selected.PackID] != "" {
			return nil, fmt.Errorf("pack_incompatible: invalid worksheet selection")
		}
		root, err := kpRegisteredDir(projectRoot, selected.Source)
		if err != nil {
			return nil, err
		}
		pack, err := loadKnowledgePack(root)
		if err != nil {
			return nil, err
		}
		if pack.Pack.PackID != selected.PackID || pack.Pack.Version != selected.Version || pack.Digest != selected.SHA256 {
			return nil, fmt.Errorf("pack_lock_mismatch: worksheet selection differs from pack bytes")
		}
		loaded = append(loaded, pack)
		sources[selected.PackID] = selected.Source
	}
	ordered, err := resolveKnowledgePacks(loaded)
	if err != nil {
		return nil, err
	}
	types := map[KnowledgeTypeRef]bool{}
	for _, pack := range ordered {
		for _, concept := range pack.Pack.Concepts {
			types[KnowledgeTypeRef{PackID: pack.Pack.PackID, LocalID: concept.ID}] = true
		}
	}
	catalogs := make([]WorksheetCatalog, 0, len(ordered))
	for _, pack := range ordered {
		path := filepath.Join(pack.Root, "worksheet-catalog.yaml")
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("pack_incompatible: worksheet catalog must be regular")
		}
		data, err := ReadSourceFileNoFollow(pack.Root, "worksheet-catalog.yaml", 1<<20)
		if err != nil {
			return nil, err
		}
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		decoder.KnownFields(true)
		var catalog WorksheetCatalog
		if err := decoder.Decode(&catalog); err != nil {
			return nil, fmt.Errorf("pack_incompatible: invalid worksheet catalog")
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return nil, fmt.Errorf("pack_incompatible: multiple worksheet catalog documents")
		}
		if err := catalog.validate(pack, types); err != nil {
			return nil, err
		}
		_, digest, err := kpInventory(pack.Root, false)
		if err != nil {
			return nil, err
		}
		if digest != pack.Digest {
			return nil, fmt.Errorf("pack_lock_mismatch: worksheet pack changed during validation")
		}
		catalog.Digest = pack.Digest
		catalog.SourceRoot = sources[pack.Pack.PackID]
		catalogs = append(catalogs, catalog)
	}
	return catalogs, nil
}

func (c WorksheetCatalog) validate(pack LoadedKnowledgePack, types map[KnowledgeTypeRef]bool) error {
	if c.SchemaVersion != 1 || c.PackID != pack.Pack.PackID || c.PackVersion != pack.Pack.Version || !kpWorksheetText(c.Title) || !kpWorksheetText(c.Authority) || !kpWorksheetText(c.Scope) || len(c.Items) == 0 || len(c.Items) > 128 || len(c.References) > 32 {
		return fmt.Errorf("pack_incompatible: invalid worksheet catalog header")
	}
	dependencies := map[string]bool{pack.Pack.PackID: true}
	for _, dep := range pack.Pack.Requires {
		dependencies[dep.PackID] = true
	}
	seen := map[string]bool{}
	for _, item := range c.Items {
		if !kpLocalIDPattern.MatchString(item.ID) || seen[item.ID] || !kpWorksheetText(item.Label) || !kpWorksheetText(item.MappingLabel) || len(item.Keywords) == 0 || len(item.Keywords) > 64 || !types[item.Type] || !dependencies[item.Type.PackID] {
			return fmt.Errorf("pack_incompatible: invalid worksheet risk type or item")
		}
		seen[item.ID] = true
		keywords := map[string]bool{}
		for _, word := range item.Keywords {
			key := strings.ToLower(word)
			if !kpWorksheetText(word) || len(word) > 128 || keywords[key] {
				return fmt.Errorf("pack_incompatible: invalid worksheet keywords")
			}
			keywords[key] = true
		}
		if err := kpValidateWorksheetSource(pack.Root, item.Source); err != nil {
			return err
		}
	}
	for _, ref := range c.References {
		if !kpWorksheetText(ref.Label) {
			return fmt.Errorf("pack_incompatible: invalid worksheet reference")
		}
		if err := kpValidateWorksheetSource(pack.Root, ref.Source); err != nil {
			return err
		}
	}
	return nil
}

func kpWorksheetText(s string) bool {
	if s == "" || len(s) > 2048 || !utf8.ValidString(s) || strings.TrimSpace(s) != s || strings.ContainsAny(s, "`\r\n") {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func kpValidateWorksheetSource(root string, source WorksheetSource) error {
	if source.First < 1 || source.Last < source.First || !kpDigestPattern.MatchString(source.FileSHA256) || !kpDigestPattern.MatchString(source.ContentSHA256) {
		return fmt.Errorf("pack_incompatible: invalid worksheet provenance")
	}
	data, err := ReadSourceFileNoFollow(root, source.Path, 1<<20)
	if err != nil {
		return fmt.Errorf("pack_incompatible: worksheet provenance source unavailable")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != source.FileSHA256 {
		return fmt.Errorf("pack_incompatible: worksheet provenance file hash differs")
	}
	lines := bytes.SplitAfter(data, []byte{'\n'})
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if source.Last > len(lines) {
		return fmt.Errorf("pack_incompatible: worksheet provenance line range differs")
	}
	sum = sha256.Sum256(bytes.Join(lines[source.First-1:source.Last], nil))
	if hex.EncodeToString(sum[:]) != source.ContentSHA256 {
		return fmt.Errorf("pack_incompatible: worksheet provenance span hash differs")
	}
	return nil
}

func decodeKnowledgePackYAML(source []byte) (KnowledgePack, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(source))
	decoder.KnownFields(true)
	var pack KnowledgePack
	if err := decoder.Decode(&pack); err != nil {
		return KnowledgePack{}, fmt.Errorf("pack_incompatible: decode: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return KnowledgePack{}, fmt.Errorf("pack_incompatible: multiple or invalid YAML documents")
	}
	if err := pack.validate(); err != nil {
		return KnowledgePack{}, err
	}
	return pack, nil
}

func loadKnowledgePack(root string) (LoadedKnowledgePack, error) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return LoadedKnowledgePack{}, fmt.Errorf("pack_incompatible: pack root is not a directory")
	}
	data, err := ReadSourceFileNoFollow(root, "pack.yaml", 1<<20)
	if err != nil {
		return LoadedKnowledgePack{}, fmt.Errorf("pack_incompatible: read pack.yaml: %w", err)
	}
	pack, err := decodeKnowledgePackYAML(data)
	if err != nil {
		return LoadedKnowledgePack{}, err
	}
	_, digest, err := kpInventory(root, false)
	if err != nil {
		return LoadedKnowledgePack{}, err
	}
	return LoadedKnowledgePack{Pack: pack, Root: root, Digest: digest}, nil
}

func (p KnowledgePack) validate() error {
	if p.PackSchemaVersion != 1 || !kpPackIDPattern.MatchString(p.PackID) ||
		!kpVersionPattern.MatchString(p.Version) || strings.TrimSpace(p.Owner) == "" ||
		strings.TrimSpace(p.Scope) == "" || len(p.CompetencyQuestions) == 0 {
		return fmt.Errorf("pack_incompatible: invalid pack header")
	}
	for _, question := range p.CompetencyQuestions {
		if strings.TrimSpace(question) == "" {
			return fmt.Errorf("pack_incompatible: empty competency question")
		}
	}
	seenDeps := map[string]bool{}
	for _, dep := range p.Requires {
		if !kpPackIDPattern.MatchString(dep.PackID) || !kpVersionPattern.MatchString(dep.Version) ||
			!kpDigestPattern.MatchString(dep.Digest) || dep.PackID == p.PackID || seenDeps[dep.PackID] {
			return fmt.Errorf("pack_incompatible: invalid or duplicate dependency %q", dep.PackID)
		}
		seenDeps[dep.PackID] = true
	}
	seenTypes := map[string]bool{}
	for _, concept := range p.Concepts {
		if !kpLocalIDPattern.MatchString(concept.ID) || strings.TrimSpace(concept.Definition) == "" ||
			seenTypes[concept.ID] {
			return fmt.Errorf("pack_incompatible: invalid or duplicate concept %q", concept.ID)
		}
		switch concept.Kind {
		case "entity", "artifact", "process", "rule":
		default:
			return fmt.Errorf("pack_incompatible: concept %q has invalid kind", concept.ID)
		}
		if concept.Extends != nil && (concept.Extends.PackID == p.PackID && concept.Extends.LocalID == concept.ID) {
			return fmt.Errorf("pack_incompatible: concept %q extends itself", concept.ID)
		}
		seenTypes[concept.ID] = true
	}
	seenRelations := map[string]bool{}
	for _, relation := range p.RelationTypes {
		if !kpLocalIDPattern.MatchString(relation.Predicate) || seenRelations[relation.Predicate] ||
			relation.Direction != "forward" || !kpValidCardinality(relation.Cardinality) ||
			!relation.RequiredEvidence || strings.TrimSpace(relation.ReviewRule) == "" {
			return fmt.Errorf("pack_incompatible: invalid relation type %q", relation.Predicate)
		}
		seenRelations[relation.Predicate] = true
	}
	seenConstraints := map[string]bool{}
	for _, c := range p.Constraints {
		if !kpLocalIDPattern.MatchString(c.ID) || c.Description == "" || seenConstraints[c.ID] {
			return fmt.Errorf("pack_incompatible: invalid constraint %q", c.ID)
		}
		seenConstraints[c.ID] = true
	}
	return nil
}

func kpValidCardinality(value string) bool {
	switch value {
	case "one-to-one", "one-to-many", "many-to-one", "many-to-many":
		return true
	}
	return false
}

func resolveKnowledgePacks(packs []LoadedKnowledgePack) ([]LoadedKnowledgePack, error) {
	byID := map[string]LoadedKnowledgePack{}
	for _, loaded := range packs {
		if err := loaded.Pack.validate(); err != nil {
			return nil, err
		}
		if !kpDigestPattern.MatchString(loaded.Digest) || byID[loaded.Pack.PackID].Pack.PackID != "" {
			return nil, fmt.Errorf("pack_incompatible: duplicate pack or digest for %q", loaded.Pack.PackID)
		}
		byID[loaded.Pack.PackID] = loaded
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	state := map[string]int{}
	var ordered []LoadedKnowledgePack
	var visit func(string) error
	visit = func(id string) error {
		if state[id] == 1 {
			return fmt.Errorf("pack_incompatible: dependency cycle at %q", id)
		}
		if state[id] == 2 {
			return nil
		}
		loaded, ok := byID[id]
		if !ok {
			return fmt.Errorf("pack_incompatible: missing pack %q", id)
		}
		state[id] = 1
		deps := append([]KnowledgeDependency(nil), loaded.Pack.Requires...)
		sort.Slice(deps, func(i, j int) bool { return deps[i].PackID < deps[j].PackID })
		for _, dep := range deps {
			found, ok := byID[dep.PackID]
			if !ok || found.Pack.Version != dep.Version || found.Digest != dep.Digest {
				return fmt.Errorf("pack_incompatible: missing or mismatched dependency %q", dep.PackID)
			}
			if err := visit(dep.PackID); err != nil {
				return err
			}
		}
		state[id] = 2
		ordered = append(ordered, loaded)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	coreKinds := ontology.CoreConceptKinds()
	for _, loaded := range ordered {
		allowed := map[string]bool{ontology.CorePackID: true, loaded.Pack.PackID: true}
		for _, dep := range loaded.Pack.Requires {
			allowed[dep.PackID] = true
		}
		checkRef := func(ref KnowledgeTypeRef) error {
			if !allowed[ref.PackID] {
				return fmt.Errorf("pack_incompatible: undeclared type namespace %q", ref.PackID)
			}
			if ref.PackID == ontology.CorePackID {
				if _, ok := coreKinds[ref.LocalID]; !ok {
					return fmt.Errorf("pack_incompatible: unknown core type %q", ref.LocalID)
				}
			} else {
				found := false
				for _, c := range byID[ref.PackID].Pack.Concepts {
					if c.ID == ref.LocalID {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("pack_incompatible: unknown type %s#%s", ref.PackID, ref.LocalID)
				}
			}
			return nil
		}
		for _, c := range loaded.Pack.Concepts {
			if c.Extends != nil {
				if err := checkRef(*c.Extends); err != nil {
					return nil, err
				}
			}
		}
		for _, relation := range loaded.Pack.RelationTypes {
			if err := checkRef(relation.SubjectType); err != nil {
				return nil, err
			}
			if err := checkRef(relation.ObjectType); err != nil {
				return nil, err
			}
		}
		local := map[string]*KnowledgeTypeRef{}
		for _, c := range loaded.Pack.Concepts {
			local[c.ID] = c.Extends
		}
		extState := map[string]int{}
		var checkExtends func(string) error
		checkExtends = func(id string) error {
			if extState[id] == 1 {
				return fmt.Errorf("pack_incompatible: concept inheritance cycle at %s#%s", loaded.Pack.PackID, id)
			}
			if extState[id] == 2 {
				return nil
			}
			extState[id] = 1
			if parent := local[id]; parent != nil && parent.PackID == loaded.Pack.PackID {
				if err := checkExtends(parent.LocalID); err != nil {
					return err
				}
			}
			extState[id] = 2
			return nil
		}
		for id := range local {
			if err := checkExtends(id); err != nil {
				return nil, err
			}
		}
	}
	return ordered, nil
}

func loadKnowledgeInstancesWithQuorum(overlayRoot string, packs []LoadedKnowledgePack, minApprovals int) (KnowledgeInstances, error) {
	if minApprovals < 1 {
		return KnowledgeInstances{}, fmt.Errorf("evidence_unverified: invalid review quorum")
	}
	result := KnowledgeInstances{
		Policies:   []KnowledgePolicy{},
		Decisions:  []KnowledgeDecision{},
		Relations:  []KnowledgeRelationInstance{},
		TraceLinks: []KnowledgeTraceLink{},
		Unknowns:   []KnowledgeDeclaredUnknown{},
		Reviews:    []KnowledgeReviewRecord{},
		Conflicts:  []KnowledgeConflict{},
	}
	types := map[KnowledgeTypeRef]bool{}
	relationTypes := map[KnowledgeTypeRef]KnowledgeRelationType{}
	for _, loaded := range packs {
		for _, concept := range loaded.Pack.Concepts {
			types[KnowledgeTypeRef{PackID: loaded.Pack.PackID, LocalID: concept.ID}] = true
		}
		for _, relation := range loaded.Pack.RelationTypes {
			relationTypes[KnowledgeTypeRef{PackID: loaded.Pack.PackID, LocalID: relation.Predicate}] = relation
		}
	}
	seen := map[string]bool{}
	readDir := func(name string, handle func(string, []byte) error) error {
		entries, err := os.ReadDir(filepath.Join(overlayRoot, name))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("evidence_unverified: nonregular %s entry", name)
			}
			if name == "policies" && filepath.Ext(entry.Name()) != ".yaml" ||
				name == "relations" && filepath.Ext(entry.Name()) != ".yaml" ||
				name == "reviews" && filepath.Ext(entry.Name()) != ".yaml" ||
				name == "trace-links" && filepath.Ext(entry.Name()) != ".yaml" ||
				name == "unknowns" && filepath.Ext(entry.Name()) != ".yaml" ||
				name == "decisions" && filepath.Ext(entry.Name()) != ".md" {
				return fmt.Errorf("evidence_unverified: unsupported %s file %q", name, entry.Name())
			}
			rel := name + "/" + entry.Name()
			buf, err := ReadSourceFileNoFollow(overlayRoot, rel, 4<<20)
			if err != nil {
				return fmt.Errorf("evidence_unverified: read %q: %w", rel, err)
			}
			if err := handle(rel, buf); err != nil {
				return err
			}
		}
		return nil
	}
	if err := readDir("policies", func(rel string, buf []byte) error {
		var p KnowledgePolicy
		if err := kpDecodeYAML(buf, &p); err != nil {
			return fmt.Errorf("evidence_unverified: policy %q: %w", rel, err)
		}
		if err := kpValidatePolicy(p, rel, types); err != nil {
			return err
		}
		if seen[p.ID] {
			return fmt.Errorf("evidence_unverified: duplicate instance ID %q", p.ID)
		}
		seen[p.ID] = true
		result.Policies = append(result.Policies, p)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	if err := readDir("decisions", func(rel string, buf []byte) error {
		var d KnowledgeDecision
		front, body, err := kpMarkdownFrontMatter(buf)
		if err != nil {
			return fmt.Errorf("evidence_unverified: decision %q: %w", rel, err)
		}
		if err := kpDecodeYAML(front, &d); err != nil {
			return fmt.Errorf("evidence_unverified: decision %q: %w", rel, err)
		}
		d.Body = body
		if err := kpValidateDecision(d, rel, types); err != nil {
			return err
		}
		if seen[d.ID] {
			return fmt.Errorf("evidence_unverified: duplicate instance ID %q", d.ID)
		}
		seen[d.ID] = true
		result.Decisions = append(result.Decisions, d)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	policyByID := map[string]KnowledgePolicy{}
	for _, p := range result.Policies {
		policyByID[p.ID] = p
	}
	decisionByID := map[string]KnowledgeDecision{}
	for _, d := range result.Decisions {
		decisionByID[d.ID] = d
	}
	if err := readDir("relations", func(rel string, buf []byte) error {
		var edge KnowledgeRelationInstance
		if err := kpDecodeYAML(buf, &edge); err != nil {
			return fmt.Errorf("evidence_unverified: relation %q: %w", rel, err)
		}
		if err := kpValidateRelation(edge, rel, relationTypes, policyByID, decisionByID); err != nil {
			return err
		}
		if seen[edge.ID] {
			return fmt.Errorf("evidence_unverified: duplicate instance ID %q", edge.ID)
		}
		seen[edge.ID] = true
		result.Relations = append(result.Relations, edge)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	if err := readDir("trace-links", func(rel string, buf []byte) error {
		var link KnowledgeTraceLink
		if err := kpDecodeYAML(buf, &link); err != nil {
			return fmt.Errorf("evidence_unverified: trace link %q: %w", rel, err)
		}
		if err := kpValidateTraceLink(link, rel); err != nil {
			return err
		}
		if seen[link.ID] {
			return fmt.Errorf("evidence_unverified: duplicate instance ID %q", link.ID)
		}
		seen[link.ID] = true
		result.TraceLinks = append(result.TraceLinks, link)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	if err := readDir("unknowns", func(rel string, buf []byte) error {
		var u KnowledgeDeclaredUnknown
		if err := kpDecodeYAML(buf, &u); err != nil {
			return fmt.Errorf("evidence_unverified: declared unknown %q: %w", rel, err)
		}
		if err := kpValidateDeclaredUnknown(u, rel); err != nil {
			return err
		}
		if seen[u.ID] {
			return fmt.Errorf("evidence_unverified: duplicate instance ID %q", u.ID)
		}
		seen[u.ID] = true
		result.Unknowns = append(result.Unknowns, u)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	if err := readDir("reviews", func(rel string, buf []byte) error {
		var record KnowledgeReviewRecord
		if err := kpDecodeYAML(buf, &record); err != nil {
			return fmt.Errorf("evidence_unverified: review %q: %w", rel, err)
		}
		if err := ValidateKnowledgeReviewRecord(record); err != nil {
			return err
		}
		result.Reviews = append(result.Reviews, record)
		return nil
	}); err != nil {
		return KnowledgeInstances{}, err
	}
	if err := kpApplyReviewRecords(overlayRoot, &result, minApprovals); err != nil {
		return KnowledgeInstances{}, err
	}
	policyByID = map[string]KnowledgePolicy{}
	for _, p := range result.Policies {
		policyByID[p.ID] = p
	}
	decisionByID = map[string]KnowledgeDecision{}
	for _, d := range result.Decisions {
		decisionByID[d.ID] = d
	}
	for _, relation := range result.Relations {
		if err := kpValidateRelation(relation, strings.TrimPrefix(relation.SourceRef.Path, ".cks/knowledge/"), relationTypes, policyByID, decisionByID); err != nil {
			return KnowledgeInstances{}, err
		}
	}
	for _, u := range result.Unknowns {
		if err := kpValidateDeclaredUnknown(u, strings.TrimPrefix(u.SourceRef.Path, ".cks/knowledge/")); err != nil {
			return KnowledgeInstances{}, err
		}
	}
	for _, link := range result.TraceLinks {
		if err := kpValidateTraceLink(link, strings.TrimPrefix(link.SourceRef.Path, ".cks/knowledge/")); err != nil {
			return KnowledgeInstances{}, err
		}
		decision, ok := decisionByID[link.DecisionID]
		if !ok || link.Status == "verified" && (decision.Status != "verified" || !kpContainsString(decision.RequirementIDs, link.RequirementID) ||
			!kpContainsSourceRef(link.EvidenceRefs, decision.SourceRef)) {
			return KnowledgeInstances{}, fmt.Errorf("evidence_unverified: trace link %q lacks reviewed ADR evidence", link.ID)
		}
	}
	for _, decision := range result.Decisions {
		if decision.Supersedes == "" {
			continue
		}
		prior, ok := decisionByID[decision.Supersedes]
		if !ok || prior.ID == decision.ID || decision.Date == "" || prior.Date == "" ||
			decision.Date <= prior.Date || !kpScopeOverlaps(decision.Scope, prior.Scope) {
			return KnowledgeInstances{}, fmt.Errorf("evidence_unverified: invalid ADR supersedes reference %q", decision.Supersedes)
		}
	}
	byID := map[string]KnowledgePolicy{}
	for _, p := range result.Policies {
		byID[p.ID] = p
	}
	conflicts := map[string]bool{}
	for _, p := range result.Policies {
		for _, otherID := range p.ConflictsWith {
			other, ok := byID[otherID]
			if !ok || otherID == p.ID {
				return KnowledgeInstances{}, fmt.Errorf("evidence_unverified: invalid policy conflict reference")
			}
			if p.Status != "verified" || other.Status != "verified" {
				continue
			}
			if !kpScopeOverlaps(p.Scope, other.Scope) || !kpTimeOverlaps(p, other) {
				continue
			}
			ids := []string{p.ID, otherID}
			sort.Strings(ids)
			key := ids[0] + "\x00" + ids[1]
			if !conflicts[key] {
				conflicts[key] = true
				result.Conflicts = append(result.Conflicts, KnowledgeConflict{ids[0], ids[1], "explicit_verified_policy_conflict"})
			}
		}
	}
	sort.Slice(result.Conflicts, func(i, j int) bool {
		if result.Conflicts[i].LeftID == result.Conflicts[j].LeftID {
			return result.Conflicts[i].RightID < result.Conflicts[j].RightID
		}
		return result.Conflicts[i].LeftID < result.Conflicts[j].LeftID
	})
	return result, nil
}

func kpApplyReviewRecords(root string, instances *KnowledgeInstances, minApprovals int) error {
	if instances == nil {
		return fmt.Errorf("evidence_unverified: missing instances")
	}
	type target struct {
		ref    KnowledgeSourceRef
		status *string
		by     *string
		reason *string
	}
	targets := map[string]target{}
	for i := range instances.Policies {
		p := &instances.Policies[i]
		targets["policy\x00"+p.ID] = target{p.SourceRef, &p.Status, &p.ReviewedBy, &p.ReviewReason}
	}
	for i := range instances.Decisions {
		d := &instances.Decisions[i]
		targets["decision\x00"+d.ID] = target{d.SourceRef, &d.Status, &d.ReviewedBy, &d.ReviewReason}
	}
	for i := range instances.Relations {
		r := &instances.Relations[i]
		targets["relation\x00"+r.ID] = target{r.SourceRef, &r.Status, &r.ReviewedBy, &r.ReviewReason}
	}
	for i := range instances.TraceLinks {
		link := &instances.TraceLinks[i]
		targets["trace-link\x00"+link.ID] = target{link.SourceRef, &link.Status, &link.ReviewedBy, &link.ReviewReason}
	}
	for i := range instances.Unknowns {
		u := &instances.Unknowns[i]
		targets["unknown\x00"+u.ID] = target{u.SourceRef, &u.Status, &u.ReviewedBy, &u.ReviewReason}
	}
	votes := map[string]map[string]KnowledgeReviewRecord{}
	for _, record := range instances.Reviews {
		key := record.TargetKind + "\x00" + record.TargetID
		tgt, ok := targets[key]
		if !ok || tgt.ref != record.TargetRef || *tgt.status != "proposed" {
			return fmt.Errorf("evidence_unverified: review target missing or already decided")
		}
		rel := strings.TrimPrefix(record.TargetRef.Path, ".cks/knowledge/")
		buf, err := ReadSourceFileNoFollow(root, rel, 4<<20)
		if err != nil {
			return fmt.Errorf("evidence_unverified: review target unreadable: %w", err)
		}
		sum := sha256.Sum256(buf)
		if hex.EncodeToString(sum[:]) != record.TargetSHA256 {
			return fmt.Errorf("evidence_unverified: review target bytes changed")
		}
		if votes[key] == nil {
			votes[key] = map[string]KnowledgeReviewRecord{}
		}
		if previous, duplicate := votes[key][record.Reviewer]; duplicate {
			if previous.Decision != record.Decision || previous.TargetSHA256 != record.TargetSHA256 {
				return fmt.Errorf("evidence_unverified: conflicting reviewer records")
			}
			continue
		}
		votes[key][record.Reviewer] = record
	}
	for key, tgt := range targets {
		if *tgt.status != "proposed" {
			if minApprovals > 1 {
				return fmt.Errorf("evidence_unverified: inline review cannot meet multi-reviewer quorum")
			}
			continue
		}
		byDecision := map[string][]KnowledgeReviewRecord{}
		for _, record := range votes[key] {
			byDecision[record.Decision] = append(byDecision[record.Decision], record)
		}
		if len(byDecision["verified"]) > 0 && len(byDecision["rejected"]) > 0 {
			continue
		}
		for _, decision := range []string{"verified", "rejected"} {
			approved := byDecision[decision]
			if len(approved) < minApprovals {
				continue
			}
			sort.Slice(approved, func(a, b int) bool { return approved[a].Reviewer < approved[b].Reviewer })
			reviewers, reasons := make([]string, 0, len(approved)), make([]string, 0, len(approved))
			for _, record := range approved {
				reviewers = append(reviewers, record.Reviewer)
				reasons = append(reasons, record.Reason)
			}
			*tgt.status = decision
			*tgt.by = strings.Join(reviewers, ",")
			*tgt.reason = strings.Join(reasons, " | ")
		}
	}
	return nil
}

type kpFileRecord struct {
	Path   string
	Size   int64
	SHA256 string
}

func kpInventory(root string, overlay bool) ([]kpFileRecord, string, error) {
	var records []kpFileRecord
	seenFolded := map[string]bool{}
	fold := cases.Fold()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !utf8.ValidString(rel) || !norm.NFC.IsNormalString(rel) || strings.Contains(rel, "\\") ||
			strings.HasPrefix(rel, "../") || rel == ".." || strings.HasPrefix(rel, "/") {
			return fmt.Errorf("pack_incompatible: nonportable path %q", rel)
		}
		for _, component := range strings.Split(rel, "/") {
			if component == "" || component == "." || component == ".." || strings.HasPrefix(component, ".") {
				return fmt.Errorf("pack_incompatible: hidden or unsafe path %q", rel)
			}
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("pack_incompatible: linked path %q", rel)
		}
		if entry.IsDir() {
			if overlay && !kpValidOverlayDir(rel) {
				return fmt.Errorf("pack_incompatible: unregistered overlay directory %q", rel)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("pack_incompatible: nonregular path %q", rel)
		}
		if overlay {
			if rel == "knowledge.lock.json" {
				return nil
			}
			if !kpValidOverlayFile(rel) {
				return fmt.Errorf("pack_incompatible: unregistered overlay file %q", rel)
			}
		}
		folded := fold.String(rel)
		if seenFolded[folded] {
			return fmt.Errorf("pack_incompatible: case-colliding path %q", rel)
		}
		seenFolded[folded] = true
		buf, err := ReadSourceFileNoFollow(root, rel, 32<<20)
		if err != nil {
			return fmt.Errorf("pack_incompatible: read %q: %w", rel, err)
		}
		sum := sha256.Sum256(buf)
		records = append(records, kpFileRecord{Path: rel, Size: int64(len(buf)), SHA256: hex.EncodeToString(sum[:])})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if len(records) == 0 {
		return nil, "", fmt.Errorf("pack_incompatible: empty input tree")
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Path < records[j].Path })
	h := sha256.New()
	h.Write([]byte("cks.knowledge-files.v1\x00"))
	var length [8]byte
	for _, record := range records {
		for _, field := range []string{"regular", record.Path, fmt.Sprintf("%d", record.Size), record.SHA256} {
			binary.BigEndian.PutUint64(length[:], uint64(len(field)))
			h.Write(length[:])
			h.Write([]byte(field))
		}
	}
	return records, hex.EncodeToString(h.Sum(nil)), nil
}

func kpValidOverlayDir(rel string) bool {
	first := strings.SplitN(rel, "/", 2)[0]
	switch first {
	case "domain", "policies", "decisions", "relations", "trace-links", "unknowns", "reviews", "questions":
		return true
	}
	return false
}

func kpValidOverlayFile(rel string) bool {
	if rel == "manifest.yaml" {
		return true
	}
	return strings.Contains(rel, "/") && kpValidOverlayDir(strings.SplitN(rel, "/", 2)[0])
}

func kpRegisteredDir(projectRoot, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("pack_incompatible: invalid registered source path")
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == ".." || strings.HasPrefix(clean, "../") || clean != strings.TrimPrefix(rel, "./") {
		return "", fmt.Errorf("pack_incompatible: source path escapes project")
	}
	project, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", err
	}
	project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return "", err
	}
	current := project
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("pack_incompatible: unsafe source path component")
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("pack_incompatible: source root is missing, linked or not a directory")
		}
	}
	return current, nil
}

func kpSafeRetainedPackPath(path string) bool {
	path = strings.TrimPrefix(path, "./")
	return path != "" && path != "." && !filepath.IsAbs(path) && !strings.Contains(path, "\\") &&
		!strings.ContainsRune(path, 0) && filepath.ToSlash(filepath.Clean(path)) == path &&
		path != ".." && !strings.HasPrefix(path, "../")
}

func kpWriteRetainedPackFile(root, source, relative string, data []byte) error {
	if !kpSafeRetainedPackPath(source) || !kpSafeRetainedPackPath(relative) {
		return fmt.Errorf("pack_incompatible: unsafe archived pack path")
	}
	path := filepath.Join(root, filepath.FromSlash(source), filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(old, data) {
			return fmt.Errorf("snapshot_mismatch: repository and pack origin disagree on %q", relative)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func kpMustJSON(value any) []byte { data, _ := json.Marshal(value); return data }

func kpDecodeYAML(buf []byte, out any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(buf))
	decoder.KnownFields(true)
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("multiple YAML documents")
	}
	return nil
}

func kpMarkdownFrontMatter(data []byte) ([]byte, string, error) {
	if !bytes.HasPrefix(data, []byte("---\n")) {
		return nil, "", fmt.Errorf("missing YAML front matter")
	}
	end := bytes.Index(data[4:], []byte("\n---\n"))
	if end < 0 {
		return nil, "", fmt.Errorf("unterminated YAML front matter")
	}
	start := 4 + end
	return data[4:start], string(data[start+5:]), nil
}

func kpValidReview(status, reviewer, reason string) bool {
	switch status {
	case "proposed":
		return reviewer == "" && reason == ""
	case "verified", "rejected":
		return strings.TrimSpace(reviewer) != "" && strings.TrimSpace(reason) != ""
	}
	return false
}

func kpValidDate(value string) bool { _, err := time.Parse("2006-01-02", value); return err == nil }

func kpValidSource(ref KnowledgeSourceRef, path string) bool {
	return ref.OriginID == "repo" && ref.Path == ".cks/knowledge/"+path
}

func kpValidatePolicy(p KnowledgePolicy, path string, types map[KnowledgeTypeRef]bool) error {
	if !kpInstanceIDPattern.MatchString(p.ID) || !types[p.Type] || strings.TrimSpace(p.Statement) == "" ||
		strings.TrimSpace(p.Owner) == "" || len(p.Scope) == 0 || !kpValidSource(p.SourceRef, path) ||
		!kpValidReview(p.Status, p.ReviewedBy, p.ReviewReason) ||
		(p.Visibility != "public" && p.Visibility != "restricted") {
		return fmt.Errorf("evidence_unverified: invalid policy %q", path)
	}
	for key, value := range p.Scope {
		if !kpInstanceIDPattern.MatchString(key) || strings.TrimSpace(value) == "" || len(value) > 128 {
			return fmt.Errorf("evidence_unverified: empty policy scope")
		}
	}
	for _, id := range p.ConflictsWith {
		if !kpInstanceIDPattern.MatchString(id) {
			return fmt.Errorf("evidence_unverified: invalid policy conflict ID")
		}
	}
	if p.EffectiveFrom != "" && !kpValidDate(p.EffectiveFrom) || p.EffectiveTo != "" && !kpValidDate(p.EffectiveTo) ||
		p.EffectiveTo != "" && (p.EffectiveFrom == "" || p.EffectiveTo < p.EffectiveFrom) ||
		p.Status == "verified" && p.EffectiveFrom == "" {
		return fmt.Errorf("evidence_unverified: invalid policy effective dates")
	}
	return nil
}

func kpValidateDecision(d KnowledgeDecision, path string, types map[KnowledgeTypeRef]bool) error {
	if !kpInstanceIDPattern.MatchString(d.ID) || !types[d.Type] || strings.TrimSpace(d.Problem) == "" ||
		strings.TrimSpace(d.Decision) == "" || strings.TrimSpace(d.Rationale) == "" ||
		len(d.Alternatives) == 0 || len(d.Scope) == 0 || !kpValidSource(d.SourceRef, path) ||
		!kpValidReview(d.Status, d.ReviewedBy, d.ReviewReason) ||
		(d.Visibility != "public" && d.Visibility != "restricted") || strings.TrimSpace(d.Body) == "" {
		return fmt.Errorf("evidence_unverified: invalid decision %q", path)
	}
	if d.Date != "" && !kpValidDate(d.Date) || d.Status == "verified" && d.Date == "" {
		return fmt.Errorf("evidence_unverified: invalid decision date")
	}
	if d.Supersedes != "" && !kpInstanceIDPattern.MatchString(d.Supersedes) {
		return fmt.Errorf("evidence_unverified: invalid ADR predecessor ID")
	}
	for _, id := range d.RequirementIDs {
		if !kpInstanceIDPattern.MatchString(id) {
			return fmt.Errorf("evidence_unverified: invalid ADR requirement ID")
		}
	}
	for key, value := range d.Scope {
		if !kpInstanceIDPattern.MatchString(key) || strings.TrimSpace(value) == "" || len(value) > 128 {
			return fmt.Errorf("evidence_unverified: invalid ADR scope")
		}
	}
	return nil
}

func kpValidateRelation(edge KnowledgeRelationInstance, path string, relationTypes map[KnowledgeTypeRef]KnowledgeRelationType,
	policies map[string]KnowledgePolicy, decisions map[string]KnowledgeDecision) error {
	relationType, ok := relationTypes[edge.Type]
	if !ok || !kpInstanceIDPattern.MatchString(edge.ID) ||
		!kpInstanceIDPattern.MatchString(edge.Subject.ID) || !kpInstanceIDPattern.MatchString(edge.Object.ID) ||
		edge.Subject.Type != relationType.SubjectType || edge.Object.Type != relationType.ObjectType ||
		!kpValidSource(edge.SourceRef, path) || !kpValidReview(edge.Status, edge.ReviewedBy, edge.ReviewReason) ||
		(edge.Visibility != "public" && edge.Visibility != "restricted") || len(edge.EvidenceRefs) == 0 {
		return fmt.Errorf("evidence_unverified: invalid relation %q", path)
	}
	refs := map[KnowledgeSourceRef]bool{}
	for _, ref := range edge.EvidenceRefs {
		if ref.OriginID != "repo" || !strings.HasPrefix(ref.Path, ".cks/knowledge/") ||
			!kpSafeRetainedPackPath(ref.Path) || refs[ref] {
			return fmt.Errorf("evidence_unverified: invalid relation evidence reference %q", path)
		}
		refs[ref] = true
	}
	if edge.Status != "verified" {
		return nil
	}
	endpoint := func(ref KnowledgeInstanceRef) (KnowledgeSourceRef, bool) {
		if p, ok := policies[ref.ID]; ok && p.Type == ref.Type && p.Status == "verified" {
			return p.SourceRef, true
		}
		if d, ok := decisions[ref.ID]; ok && d.Type == ref.Type && d.Status == "verified" {
			return d.SourceRef, true
		}
		return KnowledgeSourceRef{}, false
	}
	left, leftOK := endpoint(edge.Subject)
	right, rightOK := endpoint(edge.Object)
	if !leftOK || !rightOK || !refs[left] || !refs[right] {
		return fmt.Errorf("evidence_unverified: relation %q lacks verified local endpoints and source evidence", edge.ID)
	}
	return nil
}

func kpValidateTraceLink(link KnowledgeTraceLink, path string) error {
	if !kpInstanceIDPattern.MatchString(link.ID) || !kpInstanceIDPattern.MatchString(link.DecisionID) ||
		!kpInstanceIDPattern.MatchString(link.RequirementID) || !kpInstanceIDPattern.MatchString(link.CriterionID) ||
		!kpValidCanonicalLinkID(link.CodeCanonicalID) || !kpValidCanonicalLinkID(link.TestCanonicalID) ||
		!kpValidSource(link.SourceRef, path) || !kpValidReview(link.Status, link.ReviewedBy, link.ReviewReason) ||
		(link.Visibility != "public" && link.Visibility != "restricted") || len(link.EvidenceRefs) == 0 {
		return fmt.Errorf("evidence_unverified: invalid trace link %q", path)
	}
	seen := map[KnowledgeSourceRef]bool{}
	for _, ref := range link.EvidenceRefs {
		if ref.OriginID != "repo" || !strings.HasPrefix(ref.Path, ".cks/knowledge/") ||
			!kpSafeRetainedPackPath(ref.Path) || seen[ref] {
			return fmt.Errorf("evidence_unverified: invalid trace link evidence %q", path)
		}
		seen[ref] = true
	}
	return nil
}

func kpValidateDeclaredUnknown(u KnowledgeDeclaredUnknown, path string) error {
	const (
		maxGroups     = 16
		maxGroupTerms = 6
		maxBasis      = 4
	)
	if !kpInstanceIDPattern.MatchString(u.ID) || strings.TrimSpace(u.Statement) == "" || len(u.Scope) == 0 ||
		!kpValidSource(u.SourceRef, path) || !kpValidReview(u.Status, u.ReviewedBy, u.ReviewReason) ||
		(u.Visibility != "public" && u.Visibility != "restricted") {
		return fmt.Errorf("evidence_unverified: invalid declared unknown %q", path)
	}
	for key, value := range u.Scope {
		if !kpInstanceIDPattern.MatchString(key) || strings.TrimSpace(value) == "" || len(value) > 128 {
			return fmt.Errorf("evidence_unverified: invalid declared unknown scope")
		}
	}
	if !kpValidDate(u.RecordedOn) || u.ResolvedOn != "" && (!kpValidDate(u.ResolvedOn) || u.ResolvedOn <= u.RecordedOn) {
		return fmt.Errorf("evidence_unverified: invalid declared unknown dates")
	}
	if len(u.MatchAny) == 0 || len(u.MatchAny) > maxGroups {
		return fmt.Errorf("evidence_unverified: declared unknown needs 1..%d match groups", maxGroups)
	}
	for _, group := range u.MatchAny {
		if len(group) == 0 || len(group) > maxGroupTerms {
			return fmt.Errorf("evidence_unverified: declared unknown match group needs 1..%d terms", maxGroupTerms)
		}
		for _, term := range group {
			if t := strings.TrimSpace(term); t != term || len([]rune(t)) < 2 || len(t) > 64 {
				return fmt.Errorf("evidence_unverified: invalid declared unknown match term")
			}
		}
	}
	if len(u.Basis) == 0 || len(u.Basis) > maxBasis {
		return fmt.Errorf("evidence_unverified: declared unknown needs 1..%d basis spans", maxBasis)
	}
	for _, b := range u.Basis {
		if b.Path == "" || strings.HasPrefix(b.Path, "/") || strings.Contains(b.Path, "..") || strings.Contains(b.Path, "\\") ||
			b.StartLine < 1 || b.EndLine < b.StartLine {
			return fmt.Errorf("evidence_unverified: invalid declared unknown basis span")
		}
	}
	return nil
}

func kpValidCanonicalLinkID(id string) bool {
	return id != "" && len(id) <= 512 && utf8.ValidString(id) && strings.TrimSpace(id) == id &&
		!strings.ContainsAny(id, "\x00\r\n\t")
}

func kpContainsString(ids []string, id string) bool {
	for _, item := range ids {
		if item == id {
			return true
		}
	}
	return false
}

func kpContainsSourceRef(refs []KnowledgeSourceRef, want KnowledgeSourceRef) bool {
	for _, ref := range refs {
		if ref == want {
			return true
		}
	}
	return false
}

func kpScopeOverlaps(a, b map[string]string) bool {
	for key, value := range a {
		if other, ok := b[key]; ok && other != value {
			return false
		}
	}
	return true
}

func kpTimeOverlaps(a, b KnowledgePolicy) bool {
	if a.EffectiveTo != "" && b.EffectiveFrom != "" && a.EffectiveTo < b.EffectiveFrom {
		return false
	}
	if b.EffectiveTo != "" && a.EffectiveFrom != "" && b.EffectiveTo < a.EffectiveFrom {
		return false
	}
	return true
}
