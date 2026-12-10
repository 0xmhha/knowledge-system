package golden

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNewFullRegistryWiresAll7LanguagesAndLinkers(t *testing.T) {
	reg := NewFullRegistry(t.TempDir())
	defer func() { _ = reg.Close() }()
	for _, lang := range []string{"go", "ts", "js", "py", "rs", "java", "c", "cpp", "proto", "sol"} {
		if _, ok := reg.Frontend(lang); !ok {
			t.Fatalf("missing frontend for language %q", lang)
		}
	}
	for _, lang := range []string{"go", "ts", "js", "py", "rs", "java", "c", "cpp"} {
		if _, ok := reg.Verifier(lang); !ok {
			t.Fatalf("missing verifier for language %q", lang)
		}
	}
	for _, bs := range []string{"go", "tsc", "python", "cargo", "gradle", "cmake"} {
		if _, ok := reg.ScopeExtractor(bs); !ok {
			t.Fatalf("missing scope extractor for build system %q", bs)
		}
	}
	if len(reg.Linkers()) < 3 {
		t.Fatalf("expected >= 3 cross-language linkers, got %d", len(reg.Linkers()))
	}
}

func TestFinal50Case4ArmReleaseEval(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "final-release-eval-v2.json")
	if os.Getenv("CKS_WRITE_RELEASE_EVAL") == "1" {
		outPath = filepath.Join(".", "final-release-eval-v2.json")
	}

	report, err := RunMultiLangEval(context.Background(), MultiLangOptions{
		DatasetPath: "golden-dataset-v1.json",
		FixturesDir: "fixtures",
		Splits:      []string{"all"},
		Repeats:     3,
		OutPath:     outPath,
	})
	if err != nil {
		t.Fatalf("RunMultiLangEval failed: %v", err)
	}

	if !report.HoldoutSealed || report.HoldoutSHA256 == "" {
		t.Fatalf("expected verified holdout seal, got sealed=%v sha=%q", report.HoldoutSealed, report.HoldoutSHA256)
	}
	if report.Repeats != 3 {
		t.Fatalf("expected 3 repeats, got %d", report.Repeats)
	}
	if len(report.LanguageVerifiers) != 8 {
		t.Fatalf("expected 8 language verifiers, got %d", len(report.LanguageVerifiers))
	}
	if _, ok := report.LanguageVerifiers["js"]; !ok {
		t.Fatal("missing js language verifier in report")
	}
	if report.IncrementalParity.TotalDiff != 0 {
		t.Fatalf("GT-XL-07 CompareCold parity failed: %+v", report.IncrementalParity)
	}

	expectedSplitCounts := map[string]int{
		"all_50":     50,
		"dev_11":     11,
		"tune_18":    18,
		"holdout_21": 21,
	}
	for splitKey, wantN := range expectedSplitCounts {
		arms, ok := report.Splits[splitKey]
		if !ok {
			t.Fatalf("missing split %q in report", splitKey)
		}
		for _, armName := range []string{"arm0_rg_read", "arm1_vector_only", "arm2_graph_only", "arm3_cks_v2_hybrid"} {
			sum, ok := arms[armName]
			if !ok {
				t.Fatalf("missing arm %q in split %q", armName, splitKey)
			}
			if sum.CasesRun != wantN {
				t.Fatalf("%s/%s: cases_run=%d want %d", splitKey, armName, sum.CasesRun, wantN)
			}
			if sum.Repeats != 3 {
				t.Fatalf("%s/%s: repeats=%d want 3", splitKey, armName, sum.Repeats)
			}
		}
	}

	for lang, lv := range report.LanguageVerifiers {
		t.Logf("Verifier %-4s: decls=%d/%d calls=%d/%d misresolved=%d call_recall=%.4f",
			lang, lv.DeclsMatched, lv.DeclsTruth, lv.StaticCallsMatched, lv.StaticCallsTruth, lv.Misresolved, lv.CallRecall)
		if lv.CallRecall < 0.85 {
			t.Errorf("verifier %s call_recall=%.4f below 0.85", lang, lv.CallRecall)
		}
	}
	t.Logf("GT-XL-07 CompareCold: total_diff=%d inc_ms=%.2f cold_ms=%.2f",
		report.IncrementalParity.TotalDiff, report.IncrementalParity.IncrementalBuildMs, report.IncrementalParity.ColdBuildMs)

	for _, splitKey := range []string{"all_50", "holdout_21"} {
		t.Logf("=== Split: %s ===", splitKey)
		arms := report.Splits[splitKey]
		for _, armName := range []string{"arm0_rg_read", "arm1_vector_only", "arm2_graph_only", "arm3_cks_v2_hybrid"} {
			s := arms[armName]
			t.Logf("  %-20s CoreRec=%.3f±%.3f EdgeRec=%.3f Halluc=%.3f Abst=%.3f AlertF1=%.3f Hazard=%.3f Constr=%.3f Tok=%.1f±%.1f Ratio=%.3f P95=%.2fms Budget=%.3f",
				armName,
				s.SingleTurnCoreRecall.Mean, s.SingleTurnCoreRecall.Stddev,
				s.RequiredEdgeRecall.Mean,
				s.CitationHallucinations.Mean,
				s.AbstentionAcc.Mean,
				s.LogicAlertF1.Mean,
				s.HazardRecall.Mean,
				s.ConstraintAdherence.Mean,
				s.AvgTokensPerTurn.Mean, s.AvgTokensPerTurn.Stddev,
				s.TokenRatioVsRG.Mean,
				s.QueryP95Ms.Mean,
				s.PassedBudgetRate.Mean,
			)
		}
	}

	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected output file %s: %v", outPath, err)
	}
}
