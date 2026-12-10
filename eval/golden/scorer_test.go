package golden

import (
	"os"
	"os/exec"
	"path/filepath"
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
