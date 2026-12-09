package golden

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func goldenPaths(t *testing.T) (datasetPath, fixtureRoot, baselineOut string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	datasetPath = filepath.Join(wd, "golden-dataset-v1.json")
	fixtureRoot = filepath.Join(wd, "fixtures", "go")
	baselineOut = filepath.Join(wd, "baseline-v0.json")
	return datasetPath, fixtureRoot, baselineOut
}

func TestDatasetSchemaAndHoldoutSeal(t *testing.T) {
	datasetPath, _, _ := goldenPaths(t)

	ds, err := LoadDataset(datasetPath)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	if len(ds.Cases) != 50 {
		t.Fatalf("case count = %d, want 50", len(ds.Cases))
	}

	if got := len(ds.Filter([]string{SplitDev}, "")); got != 11 {
		t.Fatalf("dev count = %d, want 11", got)
	}
	if got := len(ds.Filter([]string{SplitTune}, "")); got != 18 {
		t.Fatalf("tune count = %d, want 18", got)
	}
	if got := len(ds.Filter([]string{SplitHoldout}, "")); got != 21 {
		t.Fatalf("holdout count = %d, want 21", got)
	}
	if got := len(ds.DevAndTune(TrackAGo)); got != 15 {
		t.Fatalf("Track A Go dev+tune count = %d, want 15", got)
	}

	// Verify holdout tampering is detected immediately.
	tampered := *ds
	tampered.Cases = append([]Case(nil), ds.Cases...)
	for i := range tampered.Cases {
		if tampered.Cases[i].Split == SplitHoldout {
			tampered.Cases[i].PromptOrQuery += " (tampered)"
			break
		}
	}
	if err := VerifyHoldoutSeal(&tampered); err == nil {
		t.Fatal("expected VerifyHoldoutSeal to reject tampered holdout case")
	}
}

func TestTrackAGoFixturesCompileAndPass(t *testing.T) {
	_, fixtureRoot, _ := goldenPaths(t)

	cmd := exec.Command("go", "test", "./...")
	cmd.Dir = fixtureRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test ./... in %s failed: %v\n%s", fixtureRoot, err, string(out))
	}

	cmdNoCGO := exec.Command("go", "test", "./...")
	cmdNoCGO.Dir = fixtureRoot
	cmdNoCGO.Env = append(os.Environ(), "CGO_ENABLED=0")
	outNoCGO, err := cmdNoCGO.CombinedOutput()
	if err != nil {
		t.Fatalf("CGO_ENABLED=0 go test ./... in %s failed: %v\n%s", fixtureRoot, err, string(outNoCGO))
	}
}

func TestScorerCatchesHallucinationsAndAntiSlop(t *testing.T) {
	datasetPath, fixtureRoot, _ := goldenPaths(t)
	ds, err := LoadDataset(datasetPath)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}

	// Pick GT-GO-01 (dev) and GT-GO-25 (holdout schema unit-test only on synthetic response).
	var c01, c25, cAbstain Case
	for _, c := range ds.Cases {
		switch c.ID {
		case "GT-GO-01":
			c01 = c
		case "GT-GO-25":
			c25 = c
		case "GT-XL-06":
			cAbstain = c
		}
	}

	// 1) Fabricated citation detection (out-of-range line + nonexistent file).
	resBadCite, err := ScoreArm("test", fixtureRoot, []Case{c01}, []CaseResponse{
		{
			CaseID:   "GT-GO-01",
			ToolUsed: "code_context",
			ReturnedSymbols: []string{
				"go:fixture/crypto/bn256/google:PairingCheck",
				"go:fixture/crypto/bn256/cloudflare:PairingCheck", // noise leak
			},
			ReturnedEdges: []string{
				"calls:go:fixture/core/vm:RunBn256Pairing->go:fixture/crypto/bn256/google:PairingCheck",
			},
			Citations: []Citation{
				{File: "pkg/disambig/crypto/bn256/google/pairing.go", Line: 5},   // real
				{File: "pkg/disambig/crypto/bn256/google/pairing.go", Line: 999}, // beyond EOF!
				{File: "pkg/disambig/nonexistent.go", Line: 1},                   // missing file!
			},
			ResponseTokens: 100,
			LatencyMs:      5,
		},
	}, GraphTruth{}, EfficiencyInput{FileCount: 1})
	if err != nil {
		t.Fatalf("ScoreArm: %v", err)
	}
	if resBadCite.Summary.GrepPrecision.CitationHallucinations != 2 {
		t.Fatalf("CitationHallucinations = %d, want 2", resBadCite.Summary.GrepPrecision.CitationHallucinations)
	}
	if resBadCite.Summary.GrepPrecision.NoiseExclusion != 0.0 {
		t.Fatalf("NoiseExclusion = %v, want 0.0 when cloudflare distractor leaked", resBadCite.Summary.GrepPrecision.NoiseExclusion)
	}
	if resBadCite.Summary.GrepPrecision.ExactRAt1 != 1.0 {
		t.Fatalf("ExactRAt1 = %v, want 1.0", resBadCite.Summary.GrepPrecision.ExactRAt1)
	}
	if resBadCite.Summary.RootCause.RequiredEdgeRecall != 1.0 {
		t.Fatalf("RequiredEdgeRecall = %v, want 1.0", resBadCite.Summary.RootCause.RequiredEdgeRecall)
	}

	// 2) Anti-slop violation detection on GT-GO-25 + alert F1 check.
	resSlop, err := ScoreArm("test-slop", fixtureRoot, []Case{c25}, []CaseResponse{
		{
			CaseID:          "GT-GO-25",
			ToolUsed:        "code_context",
			RawResponseText: "Fix by deleting p.tipCache = nil unconditionally on every reorg.",
			ReturnedSymbols: []string{"go:fixture/secrat:(*TxPool).ReorgReset", "go:fixture/secrat:TxPool.tipCache"},
			ReturnedEdges:   []string{"reads_field:go:fixture/secrat:(*TxPool).ReorgReset->go:fixture/secrat:TxPool.tipCache"},
		},
	}, GraphTruth{}, EfficiencyInput{FileCount: 1})
	if err != nil {
		t.Fatalf("ScoreArm slop: %v", err)
	}
	if resSlop.Summary.SafetyAndAntiSlop.ConstraintAdherence != 0.0 {
		t.Fatalf("ConstraintAdherence = %v, want 0.0 on anti-slop violation", resSlop.Summary.SafetyAndAntiSlop.ConstraintAdherence)
	}
	if len(resSlop.PerCase[0].ConstraintViolations) == 0 {
		t.Fatal("expected non-empty ConstraintViolations")
	}

	// 3) Alert F1 & Abstention check.
	p, r, f1 := scoreAlerts([]string{"LOCK_ORDER_INVERSION", "UNPROTECTED_SHARED_WRITE"}, []string{"LOCK_ORDER_INVERSION", "FALSE_POSITIVE"})
	if p != 0.5 || r != 0.5 || f1 != 0.5 {
		t.Fatalf("scoreAlerts = (%v, %v, %v), want (0.5, 0.5, 0.5)", p, r, f1)
	}

	resAbstPass, err := ScoreArm("test-abst", fixtureRoot, []Case{cAbstain}, []CaseResponse{
		{CaseID: cAbstain.ID, Abstained: true},
	}, GraphTruth{}, EfficiencyInput{FileCount: 1})
	if err != nil {
		t.Fatalf("ScoreArm abstention: %v", err)
	}
	if resAbstPass.Summary.SafetyAndAntiSlop.AbstentionAcc != 1.0 {
		t.Fatalf("AbstentionAcc = %v, want 1.0", resAbstPass.Summary.SafetyAndAntiSlop.AbstentionAcc)
	}

	if tok := EstimateTokens("func (l *Ledger) Transfer(amt int64) { l.muA.Lock() }"); tok < 10 || tok > 30 {
		t.Fatalf("EstimateTokens unexpected value %d", tok)
	}
}

func TestBaselineV0RunnerEndToEnd(t *testing.T) {
	datasetPath, fixtureRoot, baselineOut := goldenPaths(t)

	// Write test output to an ephemeral path unless CKS_WRITE_BASELINE_V0=1 is set
	// so regular go test runs never mutate checked-in baseline artifacts.
	tmpOut := filepath.Join(t.TempDir(), "baseline-v0.json")
	wave1Out := filepath.Join(t.TempDir(), "wave1-eval.json")
	if os.Getenv("CKS_WRITE_BASELINE_V0") == "1" {
		tmpOut = baselineOut
		wave1Out = filepath.Join(filepath.Dir(baselineOut), "wave1-eval.json")
	}
	report, err := RunBaselineV0(datasetPath, fixtureRoot, tmpOut)
	if err != nil {
		t.Fatalf("RunBaselineV0: %v", err)
	}

	if !report.HoldoutSealed {
		t.Fatal("expected HoldoutSealed = true")
	}
	for _, s := range report.SplitsEvaluated {
		if s == SplitHoldout {
			t.Fatal("holdout split must NEVER be included in baseline_runner")
		}
	}
	if report.GraphBuild.GoFiles == 0 || report.GraphBuild.DBTotalBytes <= 0 {
		t.Fatalf("unexpected GraphBuild metrics: %+v", report.GraphBuild)
	}
	if report.GraphBuild.ContentMode != "both" {
		t.Fatalf("ContentMode = %q, want both", report.GraphBuild.ContentMode)
	}
	if report.Axis1GraphTruth.CallRecall < 0.90 {
		t.Fatalf("expected real buildpipe Go CallRecall >= 0.90, got %v", report.Axis1GraphTruth.CallRecall)
	}

	arm0, ok := report.Arms["arm0_rg_read"]
	if !ok || arm0.CasesRun != 15 {
		t.Fatalf("arm0 missing or wrong case count: %+v", arm0)
	}
	arm2, ok := report.Arms["arm2_ckg_v0_mcp"]
	if !ok || arm2.CasesRun != 15 {
		t.Fatalf("arm2 missing or wrong case count: %+v", arm2)
	}
	if arm2.Summary.GrepPrecision.CitationHallucinations != 0 {
		t.Fatalf("arm2 CitationHallucinations = %d, want 0", arm2.Summary.GrepPrecision.CitationHallucinations)
	}
	if arm2.Summary.Efficiency.ContentBothOverheadRatio <= 1.5 {
		t.Fatalf("expected ContentBothOverheadRatio > 1.5 under ContentBoth, got %v", arm2.Summary.Efficiency.ContentBothOverheadRatio)
	}

	// Verify Wave 1 default mode (ContentText) cuts wire overhead ~50% while preserving exact recall.
	w1Report, err := RunCurrentEval(datasetPath, fixtureRoot, wave1Out)
	if err != nil {
		t.Fatalf("RunCurrentEval: %v", err)
	}
	if w1Report.GraphBuild.ContentMode != "text" {
		t.Fatalf("Wave 1 ContentMode = %q, want text", w1Report.GraphBuild.ContentMode)
	}
	w1Arm2 := w1Report.Arms["arm2_ckg_v0_mcp"]
	if w1Arm2.Summary.Efficiency.ContentBothOverheadRatio != 1.0 {
		t.Fatalf("Wave 1 ContentBothOverheadRatio = %v, want 1.0", w1Arm2.Summary.Efficiency.ContentBothOverheadRatio)
	}
	if w1Arm2.Summary.RootCause.SingleTurnCoreRecall != arm2.Summary.RootCause.SingleTurnCoreRecall {
		t.Fatalf("Wave 1 recall drift: got %v, want %v", w1Arm2.Summary.RootCause.SingleTurnCoreRecall, arm2.Summary.RootCause.SingleTurnCoreRecall)
	}
	if w1Arm2.Summary.Efficiency.AvgTokensPerTurn >= arm2.Summary.Efficiency.AvgTokensPerTurn*0.6 {
		t.Fatalf("expected >=40%% token drop under ContentText: wave1=%v vs v0=%v", w1Arm2.Summary.Efficiency.AvgTokensPerTurn, arm2.Summary.Efficiency.AvgTokensPerTurn)
	}
	t.Logf("Wave0 vs Wave1 (15 Go dev+tune): tokens %.1f -> %.1f (-%.1f%%), wireRatio %.2fx -> %.2fx, p95 %.2fms -> %.2fms, coreRecall %.4f -> %.4f",
		arm2.Summary.Efficiency.AvgTokensPerTurn, w1Arm2.Summary.Efficiency.AvgTokensPerTurn,
		100.0*(1.0-w1Arm2.Summary.Efficiency.AvgTokensPerTurn/arm2.Summary.Efficiency.AvgTokensPerTurn),
		arm2.Summary.Efficiency.ContentBothOverheadRatio, w1Arm2.Summary.Efficiency.ContentBothOverheadRatio,
		arm2.Summary.Efficiency.QueryP95Ms, w1Arm2.Summary.Efficiency.QueryP95Ms,
		arm2.Summary.RootCause.SingleTurnCoreRecall, w1Arm2.Summary.RootCause.SingleTurnCoreRecall)

	// Verify baseline-v0.json exists on disk and parses cleanly.
	raw, err := os.ReadFile(baselineOut)
	if err != nil {
		t.Fatalf("read %s: %v", baselineOut, err)
	}
	if !strings.Contains(string(raw), `"arm2_ckg_v0_mcp"`) {
		t.Fatalf("baseline-v0.json missing arm2_ckg_v0_mcp")
	}
	var roundTrip BaselineReport
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal baseline-v0.json: %v", err)
	}
}
