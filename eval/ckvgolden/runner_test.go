package ckvgolden

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestCKVGoldenDatasetIntegrity(t *testing.T) {
	ds, err := LoadDataset("ckv-golden-v1.json")
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Cases) != 60 {
		t.Fatalf("total cases = %d, want 60", len(ds.Cases))
	}
	if len(ds.CorpusManifest) != 45 {
		t.Fatalf("corpus_manifest len = %d, want 45", len(ds.CorpusManifest))
	}
	if got := len(ds.FilterCases([]string{SplitDev}, "")); got != 12 {
		t.Fatalf("dev count = %d, want 12", got)
	}
	if got := len(ds.FilterCases([]string{SplitTune}, "")); got != 24 {
		t.Fatalf("tune count = %d, want 24", got)
	}
	if got := len(ds.FilterCases([]string{SplitHoldout}, "")); got != 24 {
		t.Fatalf("holdout count = %d, want 24", got)
	}

	devTuneSplits, err := ParseSplits("dev+tune")
	if err != nil {
		t.Fatalf("ParseSplits(dev+tune): %v", err)
	}
	if got := len(ds.FilterCases(devTuneSplits, "")); got != 36 {
		t.Fatalf("dev+tune count = %d, want 36", got)
	}

	if err := VerifyHoldoutSeal(ds); err != nil {
		t.Fatalf("VerifyHoldoutSeal: %v", err)
	}

	// Verify tampering detection on a holdout case.
	tampered := *ds
	tampered.Cases = append([]Case(nil), ds.Cases...)
	for i := range tampered.Cases {
		if tampered.Cases[i].Split == SplitHoldout {
			tampered.Cases[i].Query += " (tampered)"
			break
		}
	}
	if err := VerifyHoldoutSeal(&tampered); err == nil {
		t.Fatalf("expected VerifyHoldoutSeal to fail on tampered holdout case")
	}
}

func TestCKVGoldenDevTuneBaseline(t *testing.T) {
	ctx := context.Background()
	report, err := RunCompare(ctx, CompareOptions{
		DatasetPath: "ckv-golden-v1.json",
		Splits:      []string{SplitDev, SplitTune},
		Arms:        []string{Arm0Grep, Arm1FTS, Arm3Baseline, Arm4CKVv2, Arm5CKSv2},
		Embedder:    "hash",
	})
	if err != nil {
		t.Fatalf("RunCompare: %v", err)
	}
	if report.CasesEvaluated != 36 {
		t.Fatalf("CasesEvaluated = %d, want 36", report.CasesEvaluated)
	}
	if report.GraphSymbols == 0 || report.GraphEdges == 0 {
		t.Fatalf("expected real graph_v2 symbols & edges, got symbols=%d edges=%d", report.GraphSymbols, report.GraphEdges)
	}
	if !report.HoldoutSealed || report.HoldoutSHA256 != SealedHoldoutSHA256 {
		t.Fatalf("holdout seal unexpected: sealed=%v sha=%s", report.HoldoutSealed, report.HoldoutSHA256)
	}

	for _, arm := range []string{Arm4CKVv2, Arm5CKSv2} {
		rep, ok := report.Arms[arm]
		if !ok {
			t.Fatalf("missing arm %q in report", arm)
		}
		if rep.Overall.TemporalLeakageRate != 0 {
			t.Errorf("%s TemporalLeakageRate = %.4f, want 0.000", arm, rep.Overall.TemporalLeakageRate)
		}
		if rep.Overall.SupersededSuppressionRate != 1.0 {
			t.Errorf("%s SupersededSuppressionRate = %.4f, want 1.000", arm, rep.Overall.SupersededSuppressionRate)
		}
	}

	arm3 := report.Arms[Arm3Baseline].Overall
	arm5 := report.Arms[Arm5CKSv2].Overall
	if arm5.GraphPackRecall <= arm3.GraphPackRecall {
		t.Errorf("expected arm5_cks_v2 GraphPackRecall (%.4f) > arm3_baseline (%.4f)", arm5.GraphPackRecall, arm3.GraphPackRecall)
	}
	if arm5.RationaleCoverage <= arm3.RationaleCoverage {
		t.Errorf("expected arm5_cks_v2 RationaleCoverage (%.4f) > arm3_baseline (%.4f)", arm5.RationaleCoverage, arm3.RationaleCoverage)
	}

	md := FormatMarkdownTable(report)
	if !strings.Contains(md, "arm5_cks_v2") || !strings.Contains(md, "Overall 6-Axis Comparison") {
		t.Fatalf("unexpected Markdown output:\n%s", md)
	}
	t.Logf("\n%s", md)
}

func TestCKVGoldenLiveOllama(t *testing.T) {
	if os.Getenv("CKV_LIVE_OLLAMA") != "1" {
		t.Skip("set CKV_LIVE_OLLAMA=1 to run live Ollama benchmark")
	}
	type modelSpec struct {
		label string
		model string
		dim   int
	}
	specs := []modelSpec{
		{label: "bge-m3", model: "bge-m3", dim: 0},
		{label: "qwen3-embedding:4b", model: "qwen3-embedding:4b", dim: 0},
		{label: "qwen3-embedding:4b@512", model: "qwen3-embedding:4b", dim: 512},
	}
	if custom := strings.TrimSpace(os.Getenv("CKV_OLLAMA_MODEL")); custom != "" {
		specs = nil
		var defaultDim int
		if rawDim := strings.TrimSpace(os.Getenv("CKV_OLLAMA_DIM")); rawDim != "" {
			if d, err := strconv.Atoi(rawDim); err == nil && d > 0 {
				defaultDim = d
			}
		}
		for _, entry := range strings.Split(custom, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			sp := modelSpec{label: entry, model: entry, dim: defaultDim}
			if idx := strings.LastIndex(entry, "@"); idx > 0 {
				if d, err := strconv.Atoi(entry[idx+1:]); err == nil && d > 0 {
					sp.model = entry[:idx]
					sp.dim = d
				}
			}
			specs = append(specs, sp)
		}
	}
	for _, sp := range specs {
		t.Run(sp.label, func(t *testing.T) {
			report, err := RunCompare(context.Background(), CompareOptions{
				DatasetPath: "ckv-golden-v1.json",
				Splits:      []string{SplitDev, SplitTune},
				Arms:        AllArms(),
				Embedder:    "ollama",
				OllamaModel: sp.model,
				EmbedDim:    sp.dim,
				OllamaURL:   os.Getenv("CKV_OLLAMA_ENDPOINT"),
			})
			if err != nil {
				t.Fatalf("RunCompare(%s): %v", sp.label, err)
			}
			t.Logf("\n%s", FormatMarkdownTable(report))
		})
	}
}
