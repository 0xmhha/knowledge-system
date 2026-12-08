// Package ckvgolden implements the unbiased 60-case multi-domain golden
// benchmark harness and 6-Arm comparator for CKV/CKS v2.
package ckvgolden

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Split constants matching ckv-golden-v1.json.
const (
	SplitDev     = "dev"
	SplitTune    = "tune"
	SplitHoldout = "holdout"
)

// Track constants matching ckv-golden-v1.json.
const (
	TrackCrossLingualIntent            = "cross_lingual_intent"
	TrackRationaleAntiSlop             = "rationale_anti_slop"
	TrackTemporalGitHistory            = "temporal_git_history"
	TrackMultiDocPack                  = "multi_doc_ckv_ckg_pack"
	TrackNegativeAdversarialAbstention = "negative_adversarial_abstention"
	TrackIncrementalDriftLifecycle     = "incremental_drift_lifecycle"
)

// SealedHoldoutSHA256 is the canonical SHA-256 digest of the 24 frozen holdout
// cases in ckv-golden-v1.json.
const SealedHoldoutSHA256 = "bff3517ef7c6a333c6dc46a0b46fe596bfaa0d35e206712e5f3c7410244caae9"

// Dataset represents the top-level ckv-golden-v1.json schema.
type Dataset struct {
	SchemaVersion  string             `json:"schema_version"`
	DatasetID      string             `json:"dataset_id"`
	CreatedAt      string             `json:"created_at"`
	BiasPolicy     BiasPolicy         `json:"bias_policy"`
	SplitSummary   SplitSummary       `json:"split_summary"`
	CorpusManifest []ManifestArtifact `json:"corpus_manifest"`
	Cases          []Case             `json:"cases"`
}

// BiasPolicy records the project-agnostic corpus construction policy.
type BiasPolicy struct {
	ProjectAgnostic  bool     `json:"project_agnostic"`
	ExcludedDomains  []string `json:"excluded_domains"`
	DomainsIncluded  []string `json:"domains_included"`
	NaturalLanguages []string `json:"natural_languages"`
}

// SplitSummary holds dataset-wide counts and the holdout integrity SHA-256 seal.
type SplitSummary struct {
	TotalCases    int            `json:"total_cases"`
	Dev           int            `json:"dev"`
	Tune          int            `json:"tune"`
	Holdout       int            `json:"holdout"`
	Tracks        map[string]int `json:"tracks"`
	HoldoutSHA256 string         `json:"holdout_sha256"`
}

// ManifestArtifact describes one indexable artifact in corpus_manifest.
type ManifestArtifact struct {
	ArtifactID     string   `json:"artifact_id"`
	Domain         string   `json:"domain"`
	Language       string   `json:"language"`
	SourceKind     string   `json:"source_kind"`
	Path           string   `json:"path"`
	CreatedAtUnix  int64    `json:"created_at_unix"`
	ValidFromUnix  int64    `json:"valid_from_unix"`
	ValidUntilUnix int64    `json:"valid_until_unix,omitempty"`
	SupersededBy   *string  `json:"superseded_by"`
	LinkedSymbols  []string `json:"linked_symbols"`
	SummarySpec    string   `json:"summary_spec"`
}

// Case represents a single benchmark case in ckv-golden-v1.json.
type Case struct {
	ID                        string             `json:"id"`
	Split                     string             `json:"split"`
	Track                     string             `json:"track"`
	Domain                    string             `json:"domain"`
	QueryLang                 string             `json:"query_lang"`
	Query                     string             `json:"query"`
	TemporalCutoffUnix        int64              `json:"temporal_cutoff_unix,omitempty"`
	ExpectedChunks            []string           `json:"expected_chunks"`
	ExpectedSeedSymbols       []string           `json:"expected_seed_symbols"`
	ExpectedGraphPackSymbols  []string           `json:"expected_graph_pack_symbols"`
	MustIncludeRationale      []string           `json:"must_include_rationale"`
	MustNotSuggest            []string           `json:"must_not_suggest,omitempty"`
	MustExcludeChunks         []string           `json:"must_exclude_chunks"`
	RequireSupersededFiltered bool               `json:"require_superseded_filtered,omitempty"`
	ExpectAbstain             bool               `json:"expect_abstain"`
	AbstentionReason          string             `json:"abstention_reason,omitempty"`
	AdversarialType           string             `json:"adversarial_type,omitempty"`
	LifecycleMutation         *LifecycleMutation `json:"lifecycle_mutation,omitempty"`
}

// DecisionPayload describes a valid or invalid code_record_decision input for LC-03.
type DecisionPayload struct {
	Title         string   `json:"title"`
	RationaleSlot string   `json:"rationale_slot,omitempty"`
	SymbolIDs     []string `json:"symbol_ids"`
}

// LifecycleMutation describes an incremental drift / deletion / capture mutation.
type LifecycleMutation struct {
	Op                      string           `json:"op"`
	TargetFile              string           `json:"target_file,omitempty"`
	TargetSymbol            string           `json:"target_symbol,omitempty"`
	DeletedSymbol           string           `json:"deleted_symbol,omitempty"`
	ExpectedFlaggedChunks   []string         `json:"expected_flagged_chunks,omitempty"`
	ExpectedDriftStatus     string           `json:"expected_drift_status,omitempty"`
	AssertZeroZombieChunks  bool             `json:"assert_zero_zombie_chunks,omitempty"`
	AssertZeroDanglingLinks bool             `json:"assert_zero_dangling_links,omitempty"`
	ValidPayload            *DecisionPayload `json:"valid_payload,omitempty"`
	InvalidPayload          *DecisionPayload `json:"invalid_payload,omitempty"`
	ExpectInvalidRejected   bool             `json:"expect_invalid_rejected,omitempty"`
	ExpectedAuthorType      string           `json:"expected_author_type,omitempty"`
	NewChunkID              string           `json:"new_chunk_id,omitempty"`
	SupersedesChunkID       string           `json:"supersedes_chunk_id,omitempty"`
	LinkedSymbols           []string         `json:"linked_symbols,omitempty"`
	SummarySpec             string           `json:"summary_spec,omitempty"`
	AddedComment            string           `json:"added_comment,omitempty"`
}

// LoadDataset reads, parses, validates, and verifies the holdout seal of path.
func LoadDataset(path string) (*Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %s: %w", path, err)
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("unmarshal dataset %s: %w", path, err)
	}
	ds.normalizeEmptySlices()
	if err := ds.Validate(); err != nil {
		return nil, err
	}
	if err := VerifyHoldoutSeal(&ds); err != nil {
		return nil, err
	}
	return &ds, nil
}

func (d *Dataset) normalizeEmptySlices() {
	for i := range d.Cases {
		c := &d.Cases[i]
		if c.ExpectedChunks == nil {
			c.ExpectedChunks = []string{}
		}
		if c.ExpectedSeedSymbols == nil {
			c.ExpectedSeedSymbols = []string{}
		}
		if c.ExpectedGraphPackSymbols == nil {
			c.ExpectedGraphPackSymbols = []string{}
		}
		if c.MustIncludeRationale == nil {
			c.MustIncludeRationale = []string{}
		}
		if c.MustExcludeChunks == nil {
			c.MustExcludeChunks = []string{}
		}
	}
}

// Validate checks dataset counts, unique IDs, track totals, and artifact references.
func (d *Dataset) Validate() error {
	if d == nil {
		return fmt.Errorf("nil dataset")
	}
	if d.SplitSummary.TotalCases <= 0 {
		return fmt.Errorf("invalid split_summary.total_cases=%d", d.SplitSummary.TotalCases)
	}
	if len(d.Cases) != d.SplitSummary.TotalCases {
		return fmt.Errorf("case count = %d, want %d", len(d.Cases), d.SplitSummary.TotalCases)
	}

	artifactIDs := make(map[string]bool, len(d.CorpusManifest))
	for _, a := range d.CorpusManifest {
		if a.ArtifactID == "" {
			return fmt.Errorf("corpus_manifest contains empty artifact_id")
		}
		if artifactIDs[a.ArtifactID] {
			return fmt.Errorf("duplicate artifact_id %q", a.ArtifactID)
		}
		artifactIDs[a.ArtifactID] = true
	}

	splitCounts := make(map[string]int)
	trackCounts := make(map[string]int)
	caseIDs := make(map[string]bool, len(d.Cases))
	dynamicIDs := make(map[string]bool)

	for _, c := range d.Cases {
		if c.ID == "" {
			return fmt.Errorf("case has empty id")
		}
		if caseIDs[c.ID] {
			return fmt.Errorf("duplicate case id %q", c.ID)
		}
		caseIDs[c.ID] = true
		splitCounts[c.Split]++
		trackCounts[c.Track]++
		if c.LifecycleMutation != nil && c.LifecycleMutation.NewChunkID != "" {
			dynamicIDs[c.LifecycleMutation.NewChunkID] = true
		}
	}

	for _, c := range d.Cases {
		for _, id := range c.ExpectedChunks {
			if !artifactIDs[id] && !dynamicIDs[id] {
				return fmt.Errorf("case %s references unknown expected_chunk %q", c.ID, id)
			}
		}
		for _, id := range c.MustExcludeChunks {
			if !artifactIDs[id] && !dynamicIDs[id] {
				return fmt.Errorf("case %s references unknown must_exclude_chunk %q", c.ID, id)
			}
		}
	}

	if splitCounts[SplitDev] != d.SplitSummary.Dev ||
		splitCounts[SplitTune] != d.SplitSummary.Tune ||
		splitCounts[SplitHoldout] != d.SplitSummary.Holdout {
		return fmt.Errorf("split counts dev=%d tune=%d holdout=%d, want %d/%d/%d",
			splitCounts[SplitDev], splitCounts[SplitTune], splitCounts[SplitHoldout],
			d.SplitSummary.Dev, d.SplitSummary.Tune, d.SplitSummary.Holdout)
	}

	for track, want := range d.SplitSummary.Tracks {
		if trackCounts[track] != want {
			return fmt.Errorf("track %s count = %d, want %d", track, trackCounts[track], want)
		}
	}
	return nil
}

// ComputeHoldoutHash computes the canonical SHA-256 hex digest of all holdout
// cases (preserving dataset order, sorted JSON object keys recursively, compact
// JSON with unescaped UTF-8).
func ComputeHoldoutHash(ds *Dataset) (string, error) {
	if ds == nil {
		return "", fmt.Errorf("nil dataset")
	}
	var holdout []Case
	for _, c := range ds.Cases {
		if c.Split == SplitHoldout {
			holdout = append(holdout, c)
		}
	}
	if len(holdout) == 0 {
		return "", fmt.Errorf("no holdout cases present")
	}

	raw, err := json.Marshal(holdout)
	if err != nil {
		return "", fmt.Errorf("marshal holdout cases: %w", err)
	}
	var normalized any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&normalized); err != nil {
		return "", fmt.Errorf("decode holdout canonical form: %w", err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalized); err != nil {
		return "", fmt.Errorf("encode holdout canonical form: %w", err)
	}
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyHoldoutSeal checks that ComputeHoldoutHash(ds) matches both
// ds.SplitSummary.HoldoutSHA256 and SealedHoldoutSHA256.
func VerifyHoldoutSeal(ds *Dataset) error {
	if ds == nil {
		return fmt.Errorf("nil dataset")
	}
	got, err := ComputeHoldoutHash(ds)
	if err != nil {
		return err
	}
	want := ds.SplitSummary.HoldoutSHA256
	if want == "" {
		want = SealedHoldoutSHA256
	}
	if want != SealedHoldoutSHA256 {
		return fmt.Errorf("dataset split_summary.holdout_sha256=%s differs from sealed constant %s", want, SealedHoldoutSHA256)
	}
	if got != want {
		return fmt.Errorf("holdout integrity seal mismatch: got %s, want %s", got, want)
	}
	return nil
}

// ParseSplits parses split expressions such as "dev", "tune", "holdout",
// "dev+tune", "all", or comma-separated combinations into canonical split names.
// Returns nil when all splits are selected.
func ParseSplits(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" || trimmed == "all" {
		return nil, nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == '+'
	}) {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		if s == "all" {
			return nil, nil
		}
		switch s {
		case SplitDev, SplitTune, SplitHoldout:
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		default:
			return nil, fmt.Errorf("unknown split %q (want dev, tune, holdout, dev+tune, or all)", s)
		}
	}
	return out, nil
}

// FilterCases returns all cases matching any of splits (all if empty) and track (all if empty).
func (d *Dataset) FilterCases(splits []string, track string) []Case {
	splitSet := make(map[string]bool, len(splits))
	for _, s := range splits {
		splitSet[strings.ToLower(strings.TrimSpace(s))] = true
	}
	var out []Case
	for _, c := range d.Cases {
		if len(splitSet) > 0 && !splitSet[c.Split] {
			continue
		}
		if track != "" && c.Track != track {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ArtifactByID returns the ManifestArtifact with artifactID, if present.
func (d *Dataset) ArtifactByID(artifactID string) (ManifestArtifact, bool) {
	for _, a := range d.CorpusManifest {
		if a.ArtifactID == artifactID {
			return a, true
		}
	}
	return ManifestArtifact{}, false
}
