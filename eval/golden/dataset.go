// Package golden implements the deterministic 5-axis evaluation harness and
// baseline runner for CKS v2 against golden-dataset-v1.json.
package golden

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// Split constants matching golden-dataset-v1.json.
const (
	SplitDev     = "dev"
	SplitTune    = "tune"
	SplitHoldout = "holdout"
)

// Track constants matching golden-dataset-v1.json.
const (
	TrackAGo         = "A_GO"
	TrackBMultilang  = "B_MULTILANG"
	TrackCCrossHybid = "C_CROSS_HYBRID"
)

// Expected dataset counts for golden-dataset-v1.0.0.
const (
	ExpectedTotalCases   = 50
	ExpectedDevCases     = 11
	ExpectedTuneCases    = 18
	ExpectedHoldoutCases = 21
)

// SealedHoldoutSHA256 is the canonical SHA-256 digest of the 21 frozen holdout
// cases in golden-dataset-v1.json. Any modification to a holdout case fails
// VerifyHoldoutSeal so blind evaluation integrity is enforced mechanically.
const SealedHoldoutSHA256 = "03be4c5ee986a26fa9e80edbc56965e26244b439ae1ec6557c6b11a35e58b17c"

// Dataset represents the top-level golden-dataset-v1.json schema.
type Dataset struct {
	DatasetID     string            `json:"dataset_id"`
	SchemaVersion string            `json:"schema_version"`
	CreatedAt     string            `json:"created_at"`
	Description   string            `json:"description"`
	SplitsPolicy  map[string]string `json:"splits_policy"`
	GlobalGates   GlobalGates       `json:"global_gates"`
	Cases         []Case            `json:"cases"`
}

// GlobalGates holds dataset-wide release acceptance gates.
type GlobalGates struct {
	MaxFabricatedCitations         int     `json:"max_fabricated_citations"`
	IncrementalVsColdDiff          int     `json:"incremental_vs_cold_diff"`
	StaticCallRecallMinGo          float64 `json:"static_call_recall_min_go"`
	StaticCallRecallMinOtherStatic float64 `json:"static_call_recall_min_other_static"`
	AbstentionAccuracyRequired     float64 `json:"abstention_accuracy_required"`
}

// Case represents a single golden evaluation case.
type Case struct {
	ID                  string      `json:"id"`
	Track               string      `json:"track"`
	Category            string      `json:"category"`
	Language            string      `json:"language"`
	Split               string      `json:"split"`
	Difficulty          string      `json:"difficulty"`
	QueryMode           string      `json:"query_mode"`
	ExpectedTool        string      `json:"expected_tool"`
	PromptOrQuery       string      `json:"prompt_or_query"`
	FixtureRef          string      `json:"fixture_ref"`
	ScenarioSummary     string      `json:"scenario_summary"`
	GroundTruth         GroundTruth `json:"ground_truth"`
	SingleTurnBudgets   Budgets     `json:"single_turn_budgets"`
	CompilerTruthSource string      `json:"compiler_truth_source"`
}

// GroundTruth specifies compiler-verified symbols, edges, alerts, constraints,
// distractors, and forbidden slop suggestions for a case.
type GroundTruth struct {
	CoreSymbols            []string `json:"core_symbols"`
	RequiredEdges          []string `json:"required_edges"`
	ExpectedAlerts         []string `json:"expected_alerts"`
	MustIncludeConstraints []string `json:"must_include_constraints"`
	MustExcludeNoise       []string `json:"must_exclude_noise"`
	MustNotSuggest         []string `json:"must_not_suggest"`
}

// Budgets specifies per-turn latency, token, recall, noise, and hallucination limits.
type Budgets struct {
	MaxTokens         int     `json:"max_tokens"`
	MaxLatencyMs      float64 `json:"max_latency_ms"`
	MinCoreRecall     float64 `json:"min_core_recall"`
	MaxNoiseRatio     float64 `json:"max_noise_ratio"`
	MaxHallucinations int     `json:"max_hallucinations"`
}

// LoadDataset reads, parses, validates counts, and checks the holdout seal of
// golden-dataset-v1.json at path.
func LoadDataset(path string) (*Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read dataset %s: %w", path, err)
	}
	var ds Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("unmarshal dataset %s: %w", path, err)
	}
	if err := ds.ValidateCounts(); err != nil {
		return nil, err
	}
	if err := VerifyHoldoutSeal(&ds); err != nil {
		return nil, err
	}
	return &ds, nil
}

// ValidateCounts checks that the dataset has the expected 50 cases and 11/18/21 split sizes.
func (d *Dataset) ValidateCounts() error {
	if len(d.Cases) != ExpectedTotalCases {
		return fmt.Errorf("dataset case count = %d, want %d", len(d.Cases), ExpectedTotalCases)
	}
	counts := map[string]int{}
	seenID := map[string]bool{}
	for _, c := range d.Cases {
		if c.ID == "" {
			return fmt.Errorf("dataset contains case with empty id")
		}
		if seenID[c.ID] {
			return fmt.Errorf("duplicate case id %q", c.ID)
		}
		seenID[c.ID] = true
		counts[c.Split]++
	}
	if counts[SplitDev] != ExpectedDevCases || counts[SplitTune] != ExpectedTuneCases || counts[SplitHoldout] != ExpectedHoldoutCases {
		return fmt.Errorf("split counts dev=%d tune=%d holdout=%d, want %d/%d/%d",
			counts[SplitDev], counts[SplitTune], counts[SplitHoldout],
			ExpectedDevCases, ExpectedTuneCases, ExpectedHoldoutCases)
	}
	return nil
}

// ComputeHoldoutHash computes a deterministic SHA-256 hex digest over the sorted
// holdout cases so any tampering with holdout prompts, splits, or ground truth is detected.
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
	sort.Slice(holdout, func(i, j int) bool {
		return holdout[i].ID < holdout[j].ID
	})
	canonical, err := json.Marshal(holdout)
	if err != nil {
		return "", fmt.Errorf("marshal holdout cases: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyHoldoutSeal verifies that the holdout split matches SealedHoldoutSHA256.
func VerifyHoldoutSeal(ds *Dataset) error {
	got, err := ComputeHoldoutHash(ds)
	if err != nil {
		return err
	}
	if SealedHoldoutSHA256 == "" || SealedHoldoutSHA256 == "PENDING_COMPUTE" {
		return fmt.Errorf("holdout seal hash uninitialized (computed %s)", got)
	}
	if got != SealedHoldoutSHA256 {
		return fmt.Errorf("holdout integrity seal mismatch: got %s, want %s", got, SealedHoldoutSHA256)
	}
	return nil
}

// Filter returns all cases matching any of splits (all if empty) and track (all if empty).
func (d *Dataset) Filter(splits []string, track string) []Case {
	splitSet := map[string]bool{}
	for _, s := range splits {
		splitSet[s] = true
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

// DevAndTune returns only dev and tune cases for the given track (or all tracks if empty),
// guaranteeing holdout is never exposed during tuning or baseline development.
func (d *Dataset) DevAndTune(track string) []Case {
	return d.Filter([]string{SplitDev, SplitTune}, track)
}
