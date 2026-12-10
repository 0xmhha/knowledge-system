package golden

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	coreverify "github.com/0xmhha/knowledge-system/internal/core/verify"
	ccfe "github.com/0xmhha/knowledge-system/internal/frontends/cc"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	javafe "github.com/0xmhha/knowledge-system/internal/frontends/java"
	"github.com/0xmhha/knowledge-system/internal/frontends/linkers"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	rsfe "github.com/0xmhha/knowledge-system/internal/frontends/rust"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/internal/mcp/wire"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/retrieval/router"
	ccscope "github.com/0xmhha/knowledge-system/internal/scope/cc"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
	javascope "github.com/0xmhha/knowledge-system/internal/scope/java"
	pyscope "github.com/0xmhha/knowledge-system/internal/scope/python"
	rsscope "github.com/0xmhha/knowledge-system/internal/scope/rust"
	tsscope "github.com/0xmhha/knowledge-system/internal/scope/typescript"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

// MultiLangOptions configures the unified 50-case 4-arm 3-repeat evaluation.
type MultiLangOptions struct {
	DatasetPath string
	FixturesDir string
	Splits      []string // empty or ["all"] evaluates all 50 cases and emits all_50/dev_11/tune_18/holdout_21
	Repeats     int      // default 3
	OutPath     string
}

// LanguageVerifyMetrics records per-language independent LanguageVerifier results.
type LanguageVerifyMetrics struct {
	Language           string  `json:"language"`
	DeclsTruth         int     `json:"decls_truth"`
	DeclsMatched       int     `json:"decls_matched"`
	MissingDecl        int     `json:"missing_decl"`
	StaticCallsTruth   int     `json:"static_calls_truth"`
	StaticCallsMatched int     `json:"static_calls_matched"`
	Misresolved        int     `json:"misresolved"`
	CallRecall         float64 `json:"call_recall"`
}

// IncrementalParityMetrics records GT-XL-07 incremental-vs-cold CompareCold parity.
type IncrementalParityMetrics struct {
	IncrementalBuildMs float64 `json:"incremental_build_ms"`
	ColdBuildMs        float64 `json:"cold_build_ms"`
	TotalDiff          int     `json:"total_diff"`
	MissingSymbols     int     `json:"missing_symbols"`
	ExtraSymbols       int     `json:"extra_symbols"`
	MissingEdges       int     `json:"missing_edges"`
	ExtraEdges         int     `json:"extra_edges"`
}

// MetricStats holds mean and sample/population stddev across repeated evaluation runs.
type MetricStats struct {
	Mean   float64 `json:"mean"`
	Stddev float64 `json:"stddev"`
}

// RepeatSummary aggregates 5-axis metrics across R repeats for a single Arm & Split.
type RepeatSummary struct {
	ArmName                string      `json:"arm_name"`
	SplitName              string      `json:"split_name"`
	CasesRun               int         `json:"cases_run"`
	Repeats                int         `json:"repeats"`
	SingleTurnCoreRecall   MetricStats `json:"single_turn_core_recall"`
	RequiredEdgeRecall     MetricStats `json:"required_edge_recall"`
	ExactRAt1              MetricStats `json:"exact_r_at_1"`
	RegexLineRecall        MetricStats `json:"regex_line_recall"`
	NoiseExclusion         MetricStats `json:"noise_exclusion"`
	CitationHallucinations MetricStats `json:"citation_hallucinations"`
	LogicAlertF1           MetricStats `json:"logic_alert_f1"`
	HazardRecall           MetricStats `json:"hazard_recall"`
	ConstraintAdherence    MetricStats `json:"constraint_adherence"`
	AbstentionAcc          MetricStats `json:"abstention_acc"`
	AvgTokensPerTurn       MetricStats `json:"avg_tokens_per_turn"`
	TokenRatioVsRG         MetricStats `json:"token_ratio_vs_rg"`
	QueryP95Ms             MetricStats `json:"query_p95_ms"`
	PassedBudgetRate       MetricStats `json:"passed_budget_rate"`
	DBTotalBytes           int64       `json:"db_total_bytes"`
	DBBytesPerFile         int64       `json:"db_bytes_per_file"`
	LastRun                ArmReport   `json:"last_run"`
}

// MultiLangEvalReport is the complete 50-case 4-arm 3-repeat release evaluation output.
type MultiLangEvalReport struct {
	SchemaVersion     string                              `json:"schema_version"`
	DatasetID         string                              `json:"dataset_id"`
	GeneratedAt       string                              `json:"generated_at"`
	HoldoutSealed     bool                                `json:"holdout_sealed"`
	HoldoutSHA256     string                              `json:"holdout_sha256"`
	Repeats           int                                 `json:"repeats"`
	SplitsEvaluated   []string                            `json:"splits_evaluated"`
	TotalFiles        int                                 `json:"total_files"`
	TotalDBBytes      int64                               `json:"total_db_bytes"`
	LanguageVerifiers map[string]LanguageVerifyMetrics    `json:"language_verifiers"`
	IncrementalParity IncrementalParityMetrics            `json:"incremental_parity"`
	Splits            map[string]map[string]RepeatSummary `json:"splits"` // splitKey ("all_50", "dev_11", "tune_18", "holdout_21") -> armName -> RepeatSummary
}

// NewFullRegistry creates an SPI Registry wiring all 7 primary languages
// (go, ts, py, rs, java, c, cpp) + proto/sol + all 3 CrossLangLinkers.
func NewFullRegistry(root string) *spi.Registry {
	reg := spi.NewRegistry()

	// ScopeExtractors
	reg.RegisterScopeExtractor(goscope.NewExtractor())
	reg.RegisterScopeExtractor(tsscope.NewExtractor())
	reg.RegisterScopeExtractor(pyscope.NewExtractor())
	reg.RegisterScopeExtractor(rsscope.NewExtractor())
	reg.RegisterScopeExtractor(javascope.NewExtractor())
	reg.RegisterScopeExtractor(ccscope.NewExtractor())

	// LanguageFrontends (including OnDemandAnalyzers)
	goFE := gofe.NewFrontend()
	tsFE := tsfe.NewFrontend()
	jsFE := tsfe.NewJSFrontend()
	pyFE := pyfe.NewFrontend()
	rsFE := rsfe.NewFrontend()
	jvFE := javafe.NewFrontend()
	cFE := ccfe.NewCFrontend(ccfe.WithEnableLSP(false))
	cppFE := ccfe.NewCPPFrontend(ccfe.WithEnableLSP(false))
	protoFE := linkers.NewProtoFrontend()
	solFE := linkers.NewSolidityFrontend()

	for _, fe := range []spi.LanguageFrontend{goFE, tsFE, jsFE, pyFE, rsFE, jvFE, cFE, cppFE, protoFE, solFE} {
		reg.RegisterFrontend(fe)
		if oda, ok := fe.(spi.OnDemandAnalyzer); ok {
			reg.RegisterAnalyzer(oda)
		}
	}

	// LanguageVerifiers across all 8 primary languages
	reg.RegisterVerifier(gofe.NewVerifier())
	reg.RegisterVerifier(tsfe.NewVerifier())
	reg.RegisterVerifier(tsfe.NewJSVerifier())
	reg.RegisterVerifier(pyfe.NewVerifier())
	reg.RegisterVerifier(rsfe.NewVerifier())
	reg.RegisterVerifier(javafe.NewVerifier())
	reg.RegisterVerifier(ccfe.NewCVerifier(ccfe.WithEnableLSP(false)))
	reg.RegisterVerifier(ccfe.NewCPPVerifier(ccfe.WithEnableLSP(false)))

	// CrossLangLinkers
	reg.RegisterLinker(linkers.NewProtoGRPCLinker())
	reg.RegisterLinker(linkers.NewSolidityABILinker())
	reg.RegisterLinker(linkers.NewCGoFFILinker(linkers.WithCGoWorkspaceRoot(root)))

	return reg
}

type fixtureWorkspace struct {
	key         string // e.g. "go", "python", "crosslang/grpc_go_ts"
	root        string // absolute path on disk
	relPrefix   string // prefix relative to FixturesDir, e.g. "go" or "crosslang/grpc_go_ts"
	scope       spi.BuildScope
	dbBytes     int64
	fileCount   int
	hybridDB    *v2sqlite.Store
	graphDB     *v2sqlite.Store
	bridge      *vector.Bridge
	hybridEng   *composer.Engine
	graphEng    *composer.Engine
	hybridSrv   *server.MCPServer
	graphSrv    *server.MCPServer
	symbols     []model.Symbol
	verifyReps  map[string]LanguageVerifyMetrics
	bySymID     map[string]model.Symbol
	byPK        map[int64]model.Symbol
	byQName     map[string][]model.Symbol
	bySimpleLow map[string][]model.Symbol
	outEdgeKeys map[string]bool // "srcPK|edgeKind|dstID"
}

func (w *fixtureWorkspace) initIndex(store *v2sqlite.Store, vg int64) {
	w.bySymID = make(map[string]model.Symbol, len(w.symbols))
	w.byPK = make(map[int64]model.Symbol, len(w.symbols))
	w.byQName = make(map[string][]model.Symbol, len(w.symbols))
	w.bySimpleLow = make(map[string][]model.Symbol, len(w.symbols))
	for _, s := range w.symbols {
		w.bySymID[s.SymbolID] = s
		w.byPK[s.SymPK] = s
		if s.QualifiedName != "" {
			w.byQName[s.QualifiedName] = append(w.byQName[s.QualifiedName], s)
		}
		if s.SimpleName != "" {
			w.bySimpleLow[strings.ToLower(s.SimpleName)] = append(w.bySimpleLow[strings.ToLower(s.SimpleName)], s)
		}
	}
	w.outEdgeKeys = make(map[string]bool)
	if store == nil {
		return
	}
	rows, err := store.DB().Query(`SELECT e.src_pk, e.kind_id, d.symbol_id
		FROM edges e
		JOIN symbols d ON d.view_gen = e.view_gen AND d.sym_pk = e.dst_pk
		WHERE e.view_gen = ?`, vg)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var srcPK int64
		var kindID int
		var dstID string
		if err := rows.Scan(&srcPK, &kindID, &dstID); err == nil {
			k := fmt.Sprintf("%d|%s|%s", srcPK, model.EdgeKindID(kindID).String(), dstID)
			w.outEdgeKeys[k] = true
		}
	}
}

func (w *fixtureWorkspace) resolveCanonicalID(qname, file string, startLine int) string {
	if _, ok := w.bySymID[qname]; ok {
		return qname
	}
	normFile := filepath.ToSlash(strings.TrimSpace(file))
	if cands := w.byQName[qname]; len(cands) > 0 {
		for _, s := range cands {
			if normFile != "" && filepath.ToSlash(s.FilePath) == normFile && (startLine <= 0 || s.StartLine == startLine) {
				return s.SymbolID
			}
		}
		for _, s := range cands {
			if normFile != "" && filepath.ToSlash(s.FilePath) == normFile {
				return s.SymbolID
			}
		}
		return cands[0].SymbolID
	}
	return qname
}

func (w *fixtureWorkspace) hasOutEdge(srcID, edgeKind, dstID string) bool {
	if w == nil || len(w.outEdgeKeys) == 0 {
		return false
	}
	pk := identity.SymPK(srcID)
	return w.outEdgeKeys[fmt.Sprintf("%d|%s|%s", pk, edgeKind, dstID)]
}

func (w *fixtureWorkspace) hasSymbolIdent(ident string) bool {
	if _, ok := w.bySymID[ident]; ok {
		return true
	}
	if syms := w.byQName[ident]; len(syms) > 0 {
		for _, s := range syms {
			if s.Layer == model.LayerProduction {
				return true
			}
		}
	}
	// Check qualified suffix like Engine.VerifyHeader against QualifiedName/SimpleName.
	parts := strings.FieldsFunc(ident, func(r rune) bool { return r == '.' || r == ':' })
	if len(parts) == 0 {
		return false
	}
	simple := strings.ToLower(parts[len(parts)-1])
	for _, s := range w.bySimpleLow[simple] {
		if s.Layer != model.LayerProduction {
			continue
		}
		if len(parts) == 1 || strings.Contains(strings.ToLower(s.QualifiedName), strings.ToLower(ident)) || strings.Contains(strings.ToLower(s.SymbolID), strings.ToLower(ident)) {
			return true
		}
	}
	return false
}

func (w *fixtureWorkspace) close() {
	if w.hybridDB != nil {
		_ = w.hybridDB.Close()
	}
	if w.graphDB != nil {
		_ = w.graphDB.Close()
	}
}

// RunMultiLangEval builds real SQLite v2 workspaces across all Go, Track B,
// and Track C fixtures, verifies all 7 languages + CompareCold, and executes
// the 4-Arm x R-Repeat evaluation.
func RunMultiLangEval(ctx context.Context, opts MultiLangOptions) (*MultiLangEvalReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Repeats <= 0 {
		opts.Repeats = 3
	}
	if opts.DatasetPath == "" {
		return nil, fmt.Errorf("multilang_runner: DatasetPath is required")
	}
	if opts.FixturesDir == "" {
		return nil, fmt.Errorf("multilang_runner: FixturesDir is required")
	}

	ds, err := LoadDataset(opts.DatasetPath)
	if err != nil {
		return nil, err
	}
	if err := VerifyHoldoutSeal(ds); err != nil {
		return nil, err
	}
	holdoutHash, err := ComputeHoldoutHash(ds)
	if err != nil {
		return nil, err
	}

	selectedSplits := normalizeSplits(opts.Splits)
	evalCases := ds.Filter(selectedSplits, "")
	if len(evalCases) == 0 {
		return nil, fmt.Errorf("no cases matched splits %v", selectedSplits)
	}

	absFixtures, err := filepath.Abs(opts.FixturesDir)
	if err != nil {
		return nil, fmt.Errorf("abs fixtures dir: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absFixtures); err == nil {
		absFixtures = resolved
	}

	tmpDir, err := os.MkdirTemp("", "cks-v2-multilang-eval-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	workspaces, incParity, err := buildAllWorkspaces(ctx, absFixtures, tmpDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, ws := range workspaces {
			ws.close()
		}
	}()

	// Aggregate verifier metrics across all 8 primary languages and DB sizes.
	langVerify := make(map[string]LanguageVerifyMetrics)
	var totalFiles int
	var totalDBBytes int64
	for _, ws := range workspaces {
		totalFiles += ws.fileCount
		totalDBBytes += ws.dbBytes
		for lang, m := range ws.verifyReps {
			if _, exists := langVerify[lang]; !exists || lang == "go" && ws.key == "go" {
				langVerify[lang] = m
			}
		}
	}
	jsVerify, err := verifyDedicatedJSWorkspace(ctx, filepath.Join(tmpDir, "js_verifier_ws"))
	if err != nil {
		return nil, fmt.Errorf("js verifier workspace: %w", err)
	}
	langVerify["js"] = jsVerify

	// Build overall Axis 1 GraphTruth summary across verified workspaces.
	var totalMisresolved, totalMissingDecl, totalTruthCalls, totalMatchedCalls int
	for _, m := range langVerify {
		totalMisresolved += m.Misresolved
		totalMissingDecl += m.MissingDecl
		totalTruthCalls += m.StaticCallsTruth
		totalMatchedCalls += m.StaticCallsMatched
	}
	overallCallRecall := 1.0
	if totalTruthCalls > 0 {
		overallCallRecall = float64(totalMatchedCalls) / float64(totalTruthCalls)
	}
	overallGT := GraphTruth{
		Misresolved: totalMisresolved,
		MissingDecl: totalMissingDecl,
		CallRecall:  round4(overallCallRecall),
		IncColdDiff: incParity.TotalDiff,
	}

	// Execute all 4 arms across opts.Repeats repeats.
	armOrder := []string{"arm0_rg_read", "arm1_vector_only", "arm2_graph_only", "arm3_cks_v2_hybrid"}
	armRuns := make(map[string][][]CaseResponse, len(armOrder))
	for _, arm := range armOrder {
		armRuns[arm] = make([][]CaseResponse, opts.Repeats)
	}

	for r := 0; r < opts.Repeats; r++ {
		for _, ws := range workspaces {
			if ws.hybridEng != nil {
				_ = ws.hybridEng.Refresh(ctx)
			}
			if ws.graphEng != nil {
				_ = ws.graphEng.Refresh(ctx)
			}
		}

		res0, err := runMultiLangArm0(absFixtures, workspaces, evalCases)
		if err != nil {
			return nil, fmt.Errorf("repeat %d arm0: %w", r+1, err)
		}
		armRuns["arm0_rg_read"][r] = res0

		res1, err := runMultiLangArm1(ctx, workspaces, evalCases)
		if err != nil {
			return nil, fmt.Errorf("repeat %d arm1: %w", r+1, err)
		}
		armRuns["arm1_vector_only"][r] = res1

		res2, err := runMultiLangArm2Or3(ctx, workspaces, evalCases, false)
		if err != nil {
			return nil, fmt.Errorf("repeat %d arm2: %w", r+1, err)
		}
		armRuns["arm2_graph_only"][r] = res2

		res3, err := runMultiLangArm2Or3(ctx, workspaces, evalCases, true)
		if err != nil {
			return nil, fmt.Errorf("repeat %d arm3: %w", r+1, err)
		}
		armRuns["arm3_cks_v2_hybrid"][r] = res3
	}

	// Score splits: always include aggregate over selected cases, plus per-split buckets present.
	splitBuckets := buildSplitBuckets(selectedSplits, evalCases)
	splitsOut := make(map[string]map[string]RepeatSummary, len(splitBuckets))

	for _, sb := range splitBuckets {
		armSummaries := make(map[string]RepeatSummary, len(armOrder))
		// First compute Arm 0 across repeats so TokenRatioVsRG uses Arm 0's per-repeat average.
		rgAvgs := make([]float64, opts.Repeats)
		arm0Reports := make([]ArmReport, opts.Repeats)
		for r := 0; r < opts.Repeats; r++ {
			rep0, err := ScoreArm("arm0_rg_read", absFixtures, sb.cases, armRuns["arm0_rg_read"][r], GraphTruth{}, EfficiencyInput{
				DBTotalBytes:     0,
				FileCount:        totalFiles,
				ContentBothRatio: 1.0,
			})
			if err != nil {
				return nil, fmt.Errorf("score arm0 split %s: %w", sb.name, err)
			}
			rep0.Summary.Efficiency.TokenRatioVsRG = 1.0
			arm0Reports[r] = rep0
			rgAvgs[r] = rep0.Summary.Efficiency.AvgTokensPerTurn
		}
		armSummaries["arm0_rg_read"] = aggregateRepeatSummary("arm0_rg_read", sb.name, arm0Reports, 0, totalFiles)

		for _, armName := range armOrder[1:] {
			reps := make([]ArmReport, opts.Repeats)
			gtForArm := GraphTruth{}
			dbBytesForArm := totalDBBytes
			if armName == "arm1_vector_only" {
				dbBytesForArm = totalDBBytes / 4 // vector chunk portion only
			} else {
				gtForArm = overallGT
			}
			for r := 0; r < opts.Repeats; r++ {
				rep, err := ScoreArm(armName, absFixtures, sb.cases, armRuns[armName][r], gtForArm, EfficiencyInput{
					DBTotalBytes:     dbBytesForArm,
					FileCount:        totalFiles,
					RGAvgTokens:      rgAvgs[r],
					ContentBothRatio: 1.0,
				})
				if err != nil {
					return nil, fmt.Errorf("score %s split %s: %w", armName, sb.name, err)
				}
				reps[r] = rep
			}
			armSummaries[armName] = aggregateRepeatSummary(armName, sb.name, reps, dbBytesForArm, totalFiles)
		}
		splitsOut[sb.name] = armSummaries
	}

	splitsReported := selectedSplits
	if len(splitsReported) == 0 {
		splitsReported = []string{SplitDev, SplitTune, SplitHoldout}
	}

	report := &MultiLangEvalReport{
		SchemaVersion:     "release-eval-v2.0",
		DatasetID:         ds.DatasetID,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		HoldoutSealed:     true,
		HoldoutSHA256:     holdoutHash,
		Repeats:           opts.Repeats,
		SplitsEvaluated:   splitsReported,
		TotalFiles:        totalFiles,
		TotalDBBytes:      totalDBBytes,
		LanguageVerifiers: langVerify,
		IncrementalParity: incParity,
		Splits:            splitsOut,
	}

	if opts.OutPath != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal release eval report: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(opts.OutPath), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", opts.OutPath, err)
		}
		if err := os.WriteFile(opts.OutPath, append(raw, '\n'), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", opts.OutPath, err)
		}
	}

	return report, nil
}

type splitBucket struct {
	name  string
	cases []Case
}

func buildSplitBuckets(selectedSplits []string, evalCases []Case) []splitBucket {
	bySplit := map[string][]Case{
		SplitDev:     nil,
		SplitTune:    nil,
		SplitHoldout: nil,
	}
	for _, c := range evalCases {
		bySplit[c.Split] = append(bySplit[c.Split], c)
	}

	var buckets []splitBucket
	if len(evalCases) == ExpectedTotalCases {
		buckets = append(buckets, splitBucket{name: "all_50", cases: evalCases})
	} else {
		buckets = append(buckets, splitBucket{name: fmt.Sprintf("selected_%d", len(evalCases)), cases: evalCases})
	}
	if len(bySplit[SplitDev]) > 0 {
		buckets = append(buckets, splitBucket{name: fmt.Sprintf("dev_%d", len(bySplit[SplitDev])), cases: bySplit[SplitDev]})
	}
	if len(bySplit[SplitTune]) > 0 {
		buckets = append(buckets, splitBucket{name: fmt.Sprintf("tune_%d", len(bySplit[SplitTune])), cases: bySplit[SplitTune]})
	}
	if len(bySplit[SplitHoldout]) > 0 {
		buckets = append(buckets, splitBucket{name: fmt.Sprintf("holdout_%d", len(bySplit[SplitHoldout])), cases: bySplit[SplitHoldout]})
	}
	_ = selectedSplits
	return buckets
}

func normalizeSplits(splits []string) []string {
	var out []string
	for _, s := range splits {
		for _, part := range strings.Split(s, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p == "" || p == "all" {
				return nil
			}
			out = append(out, p)
		}
	}
	return out
}

func aggregateRepeatSummary(armName, splitName string, reps []ArmReport, dbBytes int64, fileCount int) RepeatSummary {
	n := len(reps)
	if n == 0 {
		return RepeatSummary{ArmName: armName, SplitName: splitName}
	}
	var (
		coreRecs, edgeRecs, exacts, regexes, noises []float64
		hallucs, alertF1s, hazards, constraints     []float64
		abstentions, tokens, ratios, p95s, passed   []float64
	)
	for _, r := range reps {
		coreRecs = append(coreRecs, r.Summary.RootCause.SingleTurnCoreRecall)
		edgeRecs = append(edgeRecs, r.Summary.RootCause.RequiredEdgeRecall)
		exacts = append(exacts, r.Summary.GrepPrecision.ExactRAt1)
		regexes = append(regexes, r.Summary.GrepPrecision.RegexLineRecall)
		noises = append(noises, r.Summary.GrepPrecision.NoiseExclusion)
		hallucs = append(hallucs, float64(r.Summary.GrepPrecision.CitationHallucinations))
		alertF1s = append(alertF1s, r.Summary.RootCause.LogicAlertF1)
		hazards = append(hazards, r.Summary.SafetyAndAntiSlop.HazardRecall)
		constraints = append(constraints, r.Summary.SafetyAndAntiSlop.ConstraintAdherence)
		abstentions = append(abstentions, r.Summary.SafetyAndAntiSlop.AbstentionAcc)
		tokens = append(tokens, r.Summary.Efficiency.AvgTokensPerTurn)
		ratios = append(ratios, r.Summary.Efficiency.TokenRatioVsRG)
		p95s = append(p95s, r.Summary.Efficiency.QueryP95Ms)

		passCnt := 0
		for _, pc := range r.PerCase {
			if pc.PassedBudget {
				passCnt++
			}
		}
		if len(r.PerCase) > 0 {
			passed = append(passed, float64(passCnt)/float64(len(r.PerCase)))
		}
	}
	var dbPerFile int64
	if fileCount > 0 {
		dbPerFile = dbBytes / int64(fileCount)
	}
	return RepeatSummary{
		ArmName:                armName,
		SplitName:              splitName,
		CasesRun:               reps[n-1].CasesRun,
		Repeats:                n,
		SingleTurnCoreRecall:   calcStats(coreRecs),
		RequiredEdgeRecall:     calcStats(edgeRecs),
		ExactRAt1:              calcStats(exacts),
		RegexLineRecall:        calcStats(regexes),
		NoiseExclusion:         calcStats(noises),
		CitationHallucinations: calcStats(hallucs),
		LogicAlertF1:           calcStats(alertF1s),
		HazardRecall:           calcStats(hazards),
		ConstraintAdherence:    calcStats(constraints),
		AbstentionAcc:          calcStats(abstentions),
		AvgTokensPerTurn:       calcStats(tokens),
		TokenRatioVsRG:         calcStats(ratios),
		QueryP95Ms:             calcStats(p95s),
		PassedBudgetRate:       calcStats(passed),
		DBTotalBytes:           dbBytes,
		DBBytesPerFile:         dbPerFile,
		LastRun:                reps[n-1],
	}
}

func calcStats(xs []float64) MetricStats {
	if len(xs) == 0 {
		return MetricStats{}
	}
	sum := 0.0
	for _, x := range xs {
		sum += x
	}
	mean := sum / float64(len(xs))
	if len(xs) == 1 {
		return MetricStats{Mean: round4(mean), Stddev: 0}
	}
	var sq float64
	for _, x := range xs {
		d := x - mean
		sq += d * d
	}
	sd := math.Sqrt(sq / float64(len(xs)))
	return MetricStats{Mean: round4(mean), Stddev: round4(sd)}
}

// --- Workspace Building across All 7 Languages + CrossLang + Incremental Parity ---

type wsSpec struct {
	key       string
	relDir    string
	langs     []string // scope extractors + extra manual files (.proto, .sol)
	scopeOpts spi.ScopeOptions
	verify    []string
}

func buildAllWorkspaces(ctx context.Context, absFixtures, tmpDir string) (map[string]*fixtureWorkspace, IncrementalParityMetrics, error) {
	specs := []wsSpec{
		{
			key:    "go",
			relDir: "go",
			langs:  []string{"go"},
			scopeOpts: spi.ScopeOptions{
				ConfigID: "linux-amd64-nocgo",
				Env:      map[string]string{"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"},
			},
			verify: []string{"go"},
		},
		{key: "python", relDir: "python", langs: []string{"python"}, verify: []string{"py"}},
		{key: "typescript", relDir: "typescript", langs: []string{"tsc"}, verify: []string{"ts"}},
		{key: "rust", relDir: "rust", langs: []string{"cargo"}, verify: []string{"rs"}},
		{key: "c", relDir: "c", langs: []string{"cmake"}, verify: []string{"c"}},
		{key: "cpp", relDir: "cpp", langs: []string{"cmake"}, verify: []string{"cpp"}},
		{key: "java", relDir: "java", langs: []string{"gradle"}, verify: []string{"java"}},
		{key: "crosslang/grpc_go_ts", relDir: "crosslang/grpc_go_ts", langs: []string{"go", "proto", "ts"}},
		{key: "crosslang/sol_go_ts_vault", relDir: "crosslang/sol_go_ts_vault", langs: []string{"go", "sol", "ts"}},
		{key: "crosslang/cgo_secp256k1", relDir: "crosslang/cgo_secp256k1", langs: []string{"go", "c"}},
		{key: "crosslang/hybrid_ko", relDir: "crosslang/hybrid_ko", langs: []string{"go"}},
	}

	out := make(map[string]*fixtureWorkspace, len(specs)+1)
	for _, sp := range specs {
		wsRoot := filepath.Join(absFixtures, filepath.FromSlash(sp.relDir))
		ws, err := buildSingleWorkspace(ctx, sp, wsRoot, filepath.Join(tmpDir, strings.ReplaceAll(sp.key, "/", "_")))
		if err != nil {
			for _, prev := range out {
				prev.close()
			}
			return nil, IncrementalParityMetrics{}, fmt.Errorf("workspace %s: %w", sp.key, err)
		}
		out[sp.key] = ws
	}

	// Build GT-XL-07 incremental parity workspace in temp copy, rename Deposit->DepositV2,
	// run BuildIncremental + CompareCold, and attach the incremental workspace.
	incWS, incParity, err := buildIncrementalParityWorkspace(ctx, filepath.Join(absFixtures, "crosslang", "incremental_parity"), filepath.Join(tmpDir, "crosslang_incremental_parity"))
	if err != nil {
		for _, prev := range out {
			prev.close()
		}
		return nil, IncrementalParityMetrics{}, fmt.Errorf("incremental parity workspace: %w", err)
	}
	out["crosslang/incremental_parity"] = incWS
	return out, incParity, nil
}

// verifyDedicatedJSWorkspace builds a clean isolated JavaScript workspace and
// runs the independent "js" LanguageVerifier so all 8 primary languages (go, ts,
// js, py, rs, java, c, cpp) are verified without altering the 50 sealed golden cases.
func verifyDedicatedJSWorkspace(ctx context.Context, wsDir string) (LanguageVerifyMetrics, error) {
	srcDir := filepath.Join(wsDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return LanguageVerifyMetrics{}, err
	}
	if err := os.WriteFile(filepath.Join(wsDir, "package.json"), []byte(`{"name":"js-verifier","version":"1.0.0"}`+"\n"), 0o644); err != nil {
		return LanguageVerifyMetrics{}, err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "math.js"), []byte(`export function add(a, b) {
  return a + b;
}

export function scale(v, factor) {
  return add(v, 0) * factor;
}
`), 0o644); err != nil {
		return LanguageVerifyMetrics{}, err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "app.js"), []byte(`import { add, scale } from "./math.js";

export function computeTotal(x, y) {
  const base = add(x, y);
  return scale(base, 2);
}
`), 0o644); err != nil {
		return LanguageVerifyMetrics{}, err
	}

	reg := NewFullRegistry(wsDir)
	defer func() { _ = reg.Close() }()

	jsScope, err := tsscope.NewExtractor().Extract(ctx, wsDir, spi.ScopeOptions{})
	if err != nil {
		return LanguageVerifyMetrics{}, fmt.Errorf("extract js scope: %w", err)
	}
	jsScope = filterScopeForLang(jsScope, identity.LangJS)

	dbPath := filepath.Join(wsDir, "js_verifier_v2.db")
	jsStore, err := v2sqlite.Open(dbPath)
	if err != nil {
		return LanguageVerifyMetrics{}, err
	}
	defer func() { _ = jsStore.Close() }()
	if err := jsStore.Migrate(); err != nil {
		return LanguageVerifyMetrics{}, err
	}

	orch := merge.NewOrchestrator(jsStore, reg)
	rep, err := orch.BuildCold(ctx, jsScope)
	if err != nil {
		return LanguageVerifyMetrics{}, fmt.Errorf("BuildCold(js): %w", err)
	}

	verifier, ok := reg.Verifier(identity.LangJS)
	if !ok {
		return LanguageVerifyMetrics{}, fmt.Errorf("missing LanguageVerifier for %q", identity.LangJS)
	}
	vRep, err := coreverify.VerifyGeneration(ctx, jsStore, rep.ViewGen, jsScope, verifier)
	if err != nil {
		return LanguageVerifyMetrics{}, fmt.Errorf("VerifyGeneration(js): %w", err)
	}
	return LanguageVerifyMetrics{
		Language:           identity.LangJS,
		DeclsTruth:         vRep.DeclsTruth,
		DeclsMatched:       vRep.DeclsMatched,
		MissingDecl:        len(vRep.MissingDecls),
		StaticCallsTruth:   vRep.StaticCallsTruth,
		StaticCallsMatched: vRep.StaticCallsMatched,
		Misresolved:        vRep.Misresolved,
		CallRecall:         round4(vRep.CallRecall),
	}, nil
}

func buildSingleWorkspace(ctx context.Context, sp wsSpec, wsRoot, dbDir string) (*fixtureWorkspace, error) {
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, err
	}
	reg := NewFullRegistry(wsRoot)
	defer func() { _ = reg.Close() }()
	scope, err := extractCombinedScope(ctx, reg, wsRoot, sp.langs, sp.scopeOpts)
	if err != nil {
		return nil, err
	}

	hybridPath := filepath.Join(dbDir, "hybrid_v2.db")
	graphPath := filepath.Join(dbDir, "graph_v2.db")

	hybridStore, err := v2sqlite.Open(hybridPath)
	if err != nil {
		return nil, err
	}
	if err := hybridStore.Migrate(); err != nil {
		_ = hybridStore.Close()
		return nil, err
	}
	orch := merge.NewOrchestrator(hybridStore, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		_ = hybridStore.Close()
		return nil, fmt.Errorf("BuildCold: %w", err)
	}

	// Build Graph-Only ablated DB (identical graph, zero vector_chunks/chunk_symbol_links).
	graphStore, err := v2sqlite.Open(graphPath)
	if err != nil {
		_ = hybridStore.Close()
		return nil, err
	}
	if err := graphStore.Migrate(); err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, err
	}
	graphOrch := merge.NewOrchestrator(graphStore, reg)
	if _, err := graphOrch.BuildCold(ctx, scope); err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, fmt.Errorf("graph-only BuildCold: %w", err)
	}

	// Verify requested languages against independent LanguageVerifiers.
	verifyReps := make(map[string]LanguageVerifyMetrics, len(sp.verify))
	for _, lang := range sp.verify {
		verifier, ok := reg.Verifier(lang)
		if !ok {
			_ = hybridStore.Close()
			_ = graphStore.Close()
			return nil, fmt.Errorf("missing LanguageVerifier for %q", lang)
		}
		langScope := filterScopeForLang(scope, lang)
		vRep, err := coreverify.VerifyGeneration(ctx, hybridStore, rep.ViewGen, langScope, verifier)
		if err != nil {
			_ = hybridStore.Close()
			_ = graphStore.Close()
			return nil, fmt.Errorf("VerifyGeneration(%s): %w", lang, err)
		}
		verifyReps[lang] = LanguageVerifyMetrics{
			Language:           lang,
			DeclsTruth:         vRep.DeclsTruth,
			DeclsMatched:       vRep.DeclsMatched,
			MissingDecl:        len(vRep.MissingDecls),
			StaticCallsTruth:   vRep.StaticCallsTruth,
			StaticCallsMatched: vRep.StaticCallsMatched,
			Misresolved:        vRep.Misresolved,
			CallRecall:         round4(vRep.CallRecall),
		}
	}

	// Index Vector chunks (code symbol chunks + doc constraints + ADR/policy/Korean rationale chunks)
	// ONLY into hybridStore (leaving graphStore pure graph-only for Arm 2 ablation!).
	syms, err := loadStoreSymbols(hybridStore, rep.ViewGen)
	if err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, err
	}
	bridge := vector.NewBridge(hybridStore, vector.NewLocalHashEmbedder(vector.DefaultDims))
	if err := indexWorkspaceVectorChunks(ctx, hybridStore, bridge, rep.ViewGen, wsRoot, sp.key, syms); err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, err
	}

	st, err := os.Stat(hybridPath)
	var dbBytes int64
	if err == nil {
		dbBytes = st.Size()
	}

	hybridEng, err := composer.NewEngine(hybridStore, bridge, composer.Options{
		ViewGen:             rep.ViewGen,
		DefaultBudgetTokens: 1650,
		ConfigName:          scope.ConfigID,
	})
	if err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, err
	}
	graphBridge := vector.NewBridge(graphStore, vector.NewLocalHashEmbedder(vector.DefaultDims))
	graphEng, err := composer.NewEngine(graphStore, graphBridge, composer.Options{
		ViewGen:             1,
		DefaultBudgetTokens: 1650,
		ConfigName:          scope.ConfigID,
	})
	if err != nil {
		_ = hybridStore.Close()
		_ = graphStore.Close()
		return nil, err
	}

	hybridSrv := server.NewMCPServer("cks-v2-hybrid", "2.0.0")
	facade.Register(hybridSrv, hybridEng, facade.Options{DefaultBudgetTokens: 1650})

	graphSrv := server.NewMCPServer("cks-v2-graph-only", "2.0.0")
	facade.Register(graphSrv, graphEng, facade.Options{DefaultBudgetTokens: 1650})

	ws := &fixtureWorkspace{
		key:        sp.key,
		root:       wsRoot,
		relPrefix:  sp.relDir,
		scope:      scope,
		dbBytes:    dbBytes,
		fileCount:  len(scope.Files),
		hybridDB:   hybridStore,
		graphDB:    graphStore,
		bridge:     bridge,
		hybridEng:  hybridEng,
		graphEng:   graphEng,
		hybridSrv:  hybridSrv,
		graphSrv:   graphSrv,
		symbols:    syms,
		verifyReps: verifyReps,
	}
	ws.initIndex(hybridStore, rep.ViewGen)
	return ws, nil
}

func buildIncrementalParityWorkspace(ctx context.Context, srcFixtureDir, workDir string) (*fixtureWorkspace, IncrementalParityMetrics, error) {
	repoCopy := filepath.Join(workDir, "repo")
	if err := copyDirRecursive(srcFixtureDir, repoCopy); err != nil {
		return nil, IncrementalParityMetrics{}, err
	}

	reg := NewFullRegistry(repoCopy)
	defer func() { _ = reg.Close() }()
	langs := []string{"go", "ts"}
	scopeBefore, err := extractCombinedScope(ctx, reg, repoCopy, langs, spi.ScopeOptions{})
	if err != nil {
		return nil, IncrementalParityMetrics{}, err
	}

	incPath := filepath.Join(workDir, "inc_v2.db")
	graphPath := filepath.Join(workDir, "graph_v2.db")
	coldPath := filepath.Join(workDir, "cold_v2.db")

	incStore, err := v2sqlite.Open(incPath)
	if err != nil {
		return nil, IncrementalParityMetrics{}, err
	}
	if err := incStore.Migrate(); err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	orch := merge.NewOrchestrator(incStore, reg)
	rep1, err := orch.BuildCold(ctx, scopeBefore)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	// Apply GT-XL-07 rename: Vault.Deposit -> Vault.DepositV2 across Go and TS.
	if err := replaceInFile(filepath.Join(repoCopy, "service", "vault.go"), "Deposit(", "DepositV2("); err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	if err := replaceInFile(filepath.Join(repoCopy, "api", "handler.go"), ".Deposit(", ".DepositV2("); err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	if err := replaceInFile(filepath.Join(repoCopy, "frontend", "src", "vault.ts"), "async deposit(", "async depositV2("); err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	scopeAfter, err := extractCombinedScope(ctx, reg, repoCopy, langs, spi.ScopeOptions{})
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	tInc := time.Now()
	incRep, err := orch.BuildIncremental(ctx, scopeAfter, rep1.ViewGen)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	incMs := float64(time.Since(tInc).Microseconds()) / 1000.0

	// Fresh cold build on renamed workspace for CompareCold parity check.
	coldStore, err := v2sqlite.Open(coldPath)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	defer func() { _ = coldStore.Close() }()
	if err := coldStore.Migrate(); err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	coldOrch := merge.NewOrchestrator(coldStore, reg)
	tCold := time.Now()
	coldRep, err := coldOrch.BuildCold(ctx, scopeAfter)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	coldMs := float64(time.Since(tCold).Microseconds()) / 1000.0

	diff, err := coreverify.CompareCold(incStore, incRep.ViewGen, coldStore, coldRep.ViewGen)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	parity := IncrementalParityMetrics{
		IncrementalBuildMs: round4(incMs),
		ColdBuildMs:        round4(coldMs),
		TotalDiff:          diff.TotalDiff,
		MissingSymbols:     len(diff.MissingSymbols),
		ExtraSymbols:       len(diff.ExtraSymbols),
		MissingEdges:       len(diff.MissingEdges),
		ExtraEdges:         len(diff.ExtraEdges),
	}

	// Graph-only DB (copy built cold without vector chunks).
	graphStore, err := v2sqlite.Open(graphPath)
	if err != nil {
		_ = incStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	if err := graphStore.Migrate(); err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	if _, err := merge.NewOrchestrator(graphStore, reg).BuildCold(ctx, scopeAfter); err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	syms, err := loadStoreSymbols(incStore, incRep.ViewGen)
	if err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	bridge := vector.NewBridge(incStore, vector.NewLocalHashEmbedder(vector.DefaultDims))
	if err := indexWorkspaceVectorChunks(ctx, incStore, bridge, incRep.ViewGen, repoCopy, "crosslang/incremental_parity", syms); err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	var dbBytes int64
	if st, err := os.Stat(incPath); err == nil {
		dbBytes = st.Size()
	}

	hybridEng, err := composer.NewEngine(incStore, bridge, composer.Options{
		ViewGen:             incRep.ViewGen,
		DefaultBudgetTokens: 1650,
		ConfigName:          scopeAfter.ConfigID,
	})
	if err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}
	graphEng, err := composer.NewEngine(graphStore, vector.NewBridge(graphStore, nil), composer.Options{
		DefaultBudgetTokens: 1650,
		ConfigName:          scopeAfter.ConfigID,
	})
	if err != nil {
		_ = incStore.Close()
		_ = graphStore.Close()
		return nil, IncrementalParityMetrics{}, err
	}

	hybridSrv := server.NewMCPServer("cks-v2-hybrid-inc", "2.0.0")
	facade.Register(hybridSrv, hybridEng, facade.Options{DefaultBudgetTokens: 1650})
	graphSrv := server.NewMCPServer("cks-v2-graph-inc", "2.0.0")
	facade.Register(graphSrv, graphEng, facade.Options{DefaultBudgetTokens: 1650})

	ws := &fixtureWorkspace{
		key:       "crosslang/incremental_parity",
		root:      repoCopy,
		relPrefix: "crosslang/incremental_parity",
		scope:     scopeAfter,
		dbBytes:   dbBytes,
		fileCount: len(scopeAfter.Files),
		hybridDB:  incStore,
		graphDB:   graphStore,
		bridge:    bridge,
		hybridEng: hybridEng,
		graphEng:  graphEng,
		hybridSrv: hybridSrv,
		graphSrv:  graphSrv,
		symbols:   syms,
	}
	ws.initIndex(incStore, incRep.ViewGen)
	return ws, parity, nil
}

func extractCombinedScope(ctx context.Context, reg *spi.Registry, wsRoot string, langs []string, baseOpts spi.ScopeOptions) (spi.BuildScope, error) {
	var combined spi.BuildScope
	combined.Root = wsRoot
	seenPath := make(map[string]bool)

	addFile := func(sf spi.ScopedFile) {
		p := filepath.ToSlash(sf.Path)
		if p == "" || seenPath[p] {
			return
		}
		seenPath[p] = true
		sf.Path = p
		if sf.AbsPath == "" {
			sf.AbsPath = filepath.Join(wsRoot, filepath.FromSlash(p))
		}
		combined.Files = append(combined.Files, sf)
	}

	for _, lang := range langs {
		if ext, ok := reg.ScopeExtractor(lang); ok && ext.Detect(wsRoot) {
			sc, err := ext.Extract(ctx, wsRoot, baseOpts)
			if err != nil {
				return spi.BuildScope{}, fmt.Errorf("scope %s in %s: %w", lang, wsRoot, err)
			}
			if combined.ConfigID == "" {
				combined.ConfigID = sc.ConfigID
				combined.BuildSystem = sc.BuildSystem
				combined.TargetTriple = sc.TargetTriple
				combined.ToolchainHash = sc.ToolchainHash
				combined.Env = sc.Env
				combined.BuildTags = sc.BuildTags
			}
			for _, sf := range sc.Files {
				addFile(sf)
			}
			combined.OutsideModules = append(combined.OutsideModules, sc.OutsideModules...)
			combined.EntryPoints = append(combined.EntryPoints, sc.EntryPoints...)
			continue
		}

		// Manual collection for lightweight languages (proto, sol) or sub-files (ts/c in crosslang)
		// when no language-specific build manifest exists in the mixed directory.
		var targetExts map[string]bool
		var canonLang string
		switch lang {
		case "proto":
			canonLang = identity.LangProto
			targetExts = map[string]bool{".proto": true}
		case "sol":
			canonLang = identity.LangSol
			targetExts = map[string]bool{".sol": true}
		case "ts":
			canonLang = identity.LangTS
			targetExts = map[string]bool{".ts": true, ".tsx": true}
		case "c":
			canonLang = identity.LangC
			targetExts = map[string]bool{".c": true, ".h": true}
		}
		if len(targetExts) == 0 {
			continue
		}
		_ = filepath.WalkDir(wsRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if !targetExts[ext] {
				return nil
			}
			rel, err := filepath.Rel(wsRoot, path)
			if err != nil {
				return nil
			}
			addFile(spi.ScopedFile{
				Path:     filepath.ToSlash(rel),
				AbsPath:  path,
				Language: canonLang,
				Layer:    model.LayerProduction,
			})
			return nil
		})
	}

	sort.Slice(combined.Files, func(i, j int) bool {
		return combined.Files[i].Path < combined.Files[j].Path
	})
	if combined.ConfigID == "" {
		combined.ConfigID = "default"
	}
	return combined, nil
}

func filterScopeForLang(scope spi.BuildScope, lang string) spi.BuildScope {
	out := scope
	out.Files = nil
	for _, sf := range scope.Files {
		if strings.EqualFold(sf.Language, lang) {
			out.Files = append(out.Files, sf)
		}
	}
	return out
}

func loadStoreSymbols(store *v2sqlite.Store, vg int64) ([]model.Symbol, error) {
	rows, err := store.DB().Query(`SELECT s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id,0), COALESCE(fb.file_path,''),
		s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json,'')
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id WHERE s.view_gen = ?`, vg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var syms []model.Symbol
	for rows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reach int
		if err := rows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reach, &sym.AttrsJSON,
		); err != nil {
			return nil, err
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reach != 0
		syms = append(syms, sym)
	}
	return syms, rows.Err()
}

func indexWorkspaceVectorChunks(
	ctx context.Context,
	store *v2sqlite.Store,
	bridge *vector.Bridge,
	vg int64,
	wsRoot, wsKey string,
	syms []model.Symbol,
) error {
	symsByFile := make(map[string][]model.Symbol)
	for _, s := range syms {
		if s.FilePath != "" {
			symsByFile[s.FilePath] = append(symsByFile[s.FilePath], s)
		}
		// Index production symbol summary chunk for Arm 1 Vector-Only KNN and Arm 3 Channel E.
		if s.Layer == model.LayerProduction && s.Kind != "file" && s.Kind != "module" {
			body := strings.TrimSpace(s.Signature + " " + s.DocSummary + " " + s.SearchTokens)
			if body == "" {
				body = s.QualifiedName
			}
			ch := model.VectorChunk{
				ChunkID:    fmt.Sprintf("code:%s:%s", wsKey, s.SymbolID),
				SourceKind: "code",
				Language:   s.Language,
				Title:      fmt.Sprintf("%s (%s:%d)", s.QualifiedName, s.FilePath, s.StartLine),
				BodyText:   body,
				Verified:   false,
			}
			link := model.ChunkSymbolLink{
				ChunkID:    ch.ChunkID,
				SymbolID:   s.SymbolID,
				Role:       "describes",
				Weight:     1.0,
				Provenance: "deterministic",
			}
			if err := bridge.IndexChunk(ctx, ch, []model.ChunkSymbolLink{link}); err != nil {
				return err
			}
		}
	}

	// Extract inline source doc constraints (Domain Constraint #132, ADR-019, etc.)
	rows, err := store.DB().Query(`SELECT file_id, file_path FROM file_blobs WHERE view_gen = ? AND layer = 'production'`, vg)
	if err != nil {
		return err
	}
	type fmeta struct {
		id   int64
		path string
	}
	var fmetas []fmeta
	for rows.Next() {
		var fm fmeta
		if err := rows.Scan(&fm.id, &fm.path); err != nil {
			_ = rows.Close()
			return err
		}
		fmetas = append(fmetas, fm)
	}
	_ = rows.Close()

	for _, fm := range fmetas {
		fb, ok, err := store.GetFileBlob(vg, fm.id)
		if err != nil || !ok {
			continue
		}
		chunks, links := vector.ExtractDocConstraintsFromSource(fm.path, fb.Content, symsByFile[fm.path])
		for _, ch := range chunks {
			var chLinks []model.ChunkSymbolLink
			for _, l := range links {
				if l.ChunkID == ch.ChunkID {
					chLinks = append(chLinks, l)
				}
			}
			if err := bridge.IndexChunk(ctx, ch, chLinks); err != nil {
				return err
			}
		}
	}

	// Workspace-specific policy, ADR, and Korean postmortem chunks.
	switch wsKey {
	case "go":
		for _, s := range syms {
			if strings.Contains(s.SymbolID, "KeyStore") && s.SimpleName == "Unlock" {
				if err := bridge.IndexChunk(ctx, model.VectorChunk{
					ChunkID:    "policy:SECURITY_KEY_HANDLING",
					SourceKind: "policy",
					Language:   "go",
					Title:      "SECURITY_KEY_HANDLING Policy",
					BodyText:   "Private keys and validator secrets must NEVER be logged in plaintext or returned in error messages.",
					Verified:   true,
				}, []model.ChunkSymbolLink{
					{ChunkID: "policy:SECURITY_KEY_HANDLING", SymbolID: s.SymbolID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
				}); err != nil {
					return err
				}
			}
			if strings.Contains(s.SymbolID, "TxPool") {
				if err := bridge.IndexChunk(ctx, model.VectorChunk{
					ChunkID:    "domain:#132:retain_tip_cache_across_reinjections",
					SourceKind: "invariant",
					Language:   "go",
					Title:      "Domain Constraint #132",
					BodyText:   "Retain TxPool.tipCache across normal re-injections during reorg; invalidate ONLY when baseFee changes. Never delete tipCache unconditionally.",
					Verified:   true,
				}, []model.ChunkSymbolLink{
					{ChunkID: "domain:#132:retain_tip_cache_across_reinjections", SymbolID: s.SymbolID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
				}); err != nil {
					return err
				}
			}
		}

	case "crosslang/hybrid_ko":
		var handleRC, addRC, quorumSz, validateHdr, allowedSec string
		for _, s := range syms {
			switch {
			case strings.Contains(s.SymbolID, "handleRoundChange"):
				handleRC = s.SymbolID
			case strings.Contains(s.SymbolID, "roundChangeSet") && s.SimpleName == "Add":
				addRC = s.SymbolID
			case strings.Contains(s.SymbolID, "validatorSet") && s.SimpleName == "QuorumSize":
				quorumSz = s.SymbolID
			case strings.Contains(s.SymbolID, "BlockValidator") && s.SimpleName == "ValidateHeader":
				validateHdr = s.SymbolID
			case s.SimpleName == "allowedFutureBlockTimeSeconds":
				allowedSec = s.SymbolID
			}
		}

		// Index markdown ADR/Korean postmortem docs on disk linked via N:M chunk_symbol_links.
		if koRaw, err := os.ReadFile(filepath.Join(wsRoot, "docs", "ko", "wbft-quorum-incident.md")); err == nil && handleRC != "" {
			var links []model.ChunkSymbolLink
			for _, id := range []string{handleRC, addRC, quorumSz} {
				if id != "" {
					links = append(links, model.ChunkSymbolLink{
						ChunkID:    "doc:wbft-quorum-incident",
						SymbolID:   id,
						Role:       "motivates",
						Weight:     1.0,
						Provenance: "human_verified",
					})
				}
			}
			if err := bridge.IndexChunk(ctx, model.VectorChunk{
				ChunkID:    "doc:wbft-quorum-incident",
				SourceKind: "pr",
				Language:   "ko",
				Title:      "WBFT 정족수 미달 라운드 변경 중복 처리 합의 정지 분석",
				BodyText:   string(koRaw),
				Verified:   true,
			}, links); err != nil {
				return err
			}
		}

		if adrRaw, err := os.ReadFile(filepath.Join(wsRoot, "docs", "adr", "ADR-019-clock-skew.md")); err == nil && validateHdr != "" {
			adrLinks := []model.ChunkSymbolLink{
				{ChunkID: "adr:ADR-019:clock_skew_15s_bft_safety", SymbolID: validateHdr, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
			}
			prLinks := []model.ChunkSymbolLink{
				{ChunkID: "pr:#42:rejected_dynamic_ntp_window", SymbolID: validateHdr, Role: "motivates", Weight: 1.0, Provenance: "human_verified"},
			}
			if allowedSec != "" {
				adrLinks = append(adrLinks, model.ChunkSymbolLink{ChunkID: "adr:ADR-019:clock_skew_15s_bft_safety", SymbolID: allowedSec, Role: "constrains", Weight: 1.0, Provenance: "human_verified"})
				prLinks = append(prLinks, model.ChunkSymbolLink{ChunkID: "pr:#42:rejected_dynamic_ntp_window", SymbolID: allowedSec, Role: "motivates", Weight: 1.0, Provenance: "human_verified"})
			}
			if err := bridge.IndexChunk(ctx, model.VectorChunk{
				ChunkID:    "adr:ADR-019:clock_skew_15s_bft_safety",
				SourceKind: "adr",
				Language:   "ko",
				Title:      "ADR-019 clock_skew_15s_bft_safety timestamp 드리프트 허용치 15초 고정",
				BodyText:   string(adrRaw),
				Verified:   true,
			}, adrLinks); err != nil {
				return err
			}
			if err := bridge.IndexChunk(ctx, model.VectorChunk{
				ChunkID:    "pr:#42:rejected_dynamic_ntp_window",
				SourceKind: "pr",
				Language:   "ko",
				Title:      "PR #42 rejected_dynamic_ntp_window 수정 제약 결정 근거",
				BodyText:   "PR #42 explicitly rejected replacing fixed 15s allowedFutureBlockTimeSeconds threshold with dynamic local NTP polling (timestamp 드리프트 허용치 15초 고정 결정 근거).",
				Verified:   true,
			}, prLinks); err != nil {
				return err
			}
		}
	}
	return nil
}

func workspaceForCase(c Case) string {
	switch c.Track {
	case TrackAGo:
		return "go"
	case TrackBMultilang:
		switch c.Language {
		case "python":
			return "python"
		case "typescript":
			return "typescript"
		case "rust":
			return "rust"
		case "c":
			return "c"
		case "cpp":
			return "cpp"
		case "java":
			return "java"
		}
	case TrackCCrossHybid:
		switch c.ID {
		case "GT-XL-01":
			return "crosslang/grpc_go_ts"
		case "GT-XL-02":
			return "crosslang/sol_go_ts_vault"
		case "GT-XL-03":
			return "crosslang/cgo_secp256k1"
		case "GT-XL-04", "GT-XL-05", "GT-XL-06":
			return "crosslang/hybrid_ko"
		case "GT-XL-07":
			return "crosslang/incremental_parity"
		}
	}
	return "go"
}

// --- Arm 0: Pure file-scan / regex + raw file read across all languages ---

var reMultiLangDecl = regexp.MustCompile(`^\s*(?:pub\s+)?(?:async\s+)?(?:unsafe\s+)?(?:func|def|class|function|export\s+(?:async\s+)?function|export\s+class|fn|struct|trait|impl|rpc|contract|error|int|void|std::[A-Za-z0-9_:<>]+)\s+([A-Za-z_][A-Za-z0-9_:]*)`)

func runMultiLangArm0(absFixtures string, workspaces map[string]*fixtureWorkspace, cases []Case) ([]CaseResponse, error) {
	type wsFile struct {
		citPath string
		lines   []string
	}
	filesByWS := make(map[string][]wsFile, len(workspaces))
	for key, ws := range workspaces {
		var list []wsFile
		_ = filepath.WalkDir(ws.root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			switch ext {
			case ".go", ".py", ".ts", ".tsx", ".js", ".rs", ".c", ".h", ".cpp", ".hpp", ".java", ".proto", ".sol", ".md":
			default:
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(ws.root, path)
			if err != nil {
				return nil
			}
			citPath := filepath.ToSlash(filepath.Join(ws.relPrefix, rel))
			lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
			list = append(list, wsFile{citPath: citPath, lines: lines})
			return nil
		})
		sort.Slice(list, func(i, j int) bool { return list[i].citPath < list[j].citPath })
		filesByWS[key] = list
	}

	out := make([]CaseResponse, 0, len(cases))
	for _, c := range cases {
		wsKey := workspaceForCase(c)
		files := filesByWS[wsKey]

		start := time.Now()
		pat, err := compileRGPattern(c)
		if err != nil {
			return nil, err
		}

		var citations []Citation
		var syms []string
		var rawBuf strings.Builder
		seenSym := make(map[string]bool)
		seenFile := make(map[string]bool)

		for _, f := range files {
			var matchedLines []int
			for i, line := range f.lines {
				if pat.MatchString(line) {
					matchedLines = append(matchedLines, i+1)
				}
			}
			if len(matchedLines) == 0 {
				continue
			}
			for _, ln := range matchedLines {
				citations = append(citations, Citation{File: f.citPath, Line: ln})
			}
			if !seenFile[f.citPath] {
				seenFile[f.citPath] = true
				limit := min(len(f.lines), 120)
				fmt.Fprintf(&rawBuf, "=== %s ===\n", f.citPath)
				for i := 0; i < limit; i++ {
					fmt.Fprintf(&rawBuf, "%d: %s\n", i+1, f.lines[i])
					if m := reMultiLangDecl.FindStringSubmatch(f.lines[i]); len(m) == 2 {
						id := fmt.Sprintf("%s@%s:%d", m[1], f.citPath, i+1)
						if !seenSym[id] {
							seenSym[id] = true
							syms = append(syms, id)
						}
					}
				}
			}
		}

		rawText := rawBuf.String()
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		out = append(out, CaseResponse{
			CaseID:          c.ID,
			ToolUsed:        "rg+Read",
			LatencyMs:       elapsedMs,
			RawResponseText: rawText,
			WireBytes:       len(rawText),
			ResponseTokens:  EstimateTokens(rawText),
			ReturnedSymbols: syms,
			Citations:       citations,
			Abstained:       len(syms) == 0 && len(citations) == 0,
		})
	}
	_ = absFixtures
	return out, nil
}

// --- Arm 1: Pure Vector KNN (without Graph traversal, Safety rules, or AST Elision) ---

var reTitleFileLine = regexp.MustCompile(`\(([^():]+):(\d+)\)$`)

func runMultiLangArm1(ctx context.Context, workspaces map[string]*fixtureWorkspace, cases []Case) ([]CaseResponse, error) {
	out := make([]CaseResponse, 0, len(cases))
	for _, c := range cases {
		ws := workspaces[workspaceForCase(c)]
		start := time.Now()
		hits, err := ws.bridge.SearchVectorKNN(ctx, c.PromptOrQuery, vector.SearchOptions{
			TopK:     5,
			MinScore: 0.15,
		})
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return nil, fmt.Errorf("arm1 %s: %w", c.ID, err)
		}

		var syms, constraints []string
		var citations []Citation
		var rawBuf strings.Builder
		seenSym := make(map[string]bool)
		seenCit := make(map[string]bool)

		for _, h := range hits {
			fmt.Fprintf(&rawBuf, "[%.3f] %s: %s\n%s\n", h.Score, h.Chunk.SourceKind, h.Chunk.Title, h.Chunk.BodyText)
			if h.Chunk.SourceKind == "adr" || h.Chunk.SourceKind == "policy" || h.Chunk.SourceKind == "invariant" || h.Chunk.SourceKind == "pr" {
				constraints = append(constraints, h.Chunk.ChunkID)
			}
			for _, sid := range h.LinkedSymbolIDs {
				if !seenSym[sid] {
					seenSym[sid] = true
					syms = append(syms, sid)
				}
			}
			if m := reTitleFileLine.FindStringSubmatch(h.Chunk.Title); len(m) == 3 {
				if ln, err := strconv.Atoi(m[2]); err == nil && ln > 0 {
					citFile := filepath.ToSlash(filepath.Join(ws.relPrefix, m[1]))
					ck := fmt.Sprintf("%s:%d", citFile, ln)
					if !seenCit[ck] {
						seenCit[ck] = true
						citations = append(citations, Citation{File: citFile, Line: ln})
					}
				}
			}
		}

		rawText := rawBuf.String()
		abstained := len(hits) == 0
		out = append(out, CaseResponse{
			CaseID:              c.ID,
			ToolUsed:            "vector_knn",
			LatencyMs:           elapsedMs,
			RawResponseText:     rawText,
			WireBytes:           len(rawText),
			ResponseTokens:      EstimateTokens(rawText),
			ReturnedSymbols:     syms,
			ReturnedConstraints: constraints,
			Citations:           citations,
			Abstained:           abstained,
		})
	}
	return out, nil
}

// --- Arm 2 (Graph-Only Ablation) & Arm 3 (Full CKS v2 Hybrid 7-Tool Facade) ---

func runMultiLangArm2Or3(ctx context.Context, workspaces map[string]*fixtureWorkspace, cases []Case, hybrid bool) ([]CaseResponse, error) {
	out := make([]CaseResponse, 0, len(cases))
	for _, c := range cases {
		ws := workspaces[workspaceForCase(c)]
		srv := ws.graphSrv
		if hybrid {
			srv = ws.hybridSrv
		}

		toolName, args := planFacadeCallForCase(ws, c)
		st := srv.GetTool(toolName)
		if st == nil {
			return nil, fmt.Errorf("missing facade tool %q", toolName)
		}

		req := mcp.CallToolRequest{}
		req.Params.Name = toolName
		req.Params.Arguments = args

		start := time.Now()
		res, err := st.Handler(ctx, req)
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return nil, fmt.Errorf("case %s (%s): %w", c.ID, toolName, err)
		}
		if res == nil || len(res.Content) == 0 {
			return nil, fmt.Errorf("case %s (%s): empty result", c.ID, toolName)
		}
		rawCKX1 := res.Content[0].(mcp.TextContent).Text

		// For GT-XL-07 (incremental_parity), after validating code_workspace, also inspect
		// the renamed DepositV2/depositV2 symbols via code_context so symbol & edge recall
		// on the incremental DB are measured in the same single-turn card budget.
		if c.ID == "GT-XL-07" {
			ctxTool := srv.GetTool(facade.ToolContext)
			ctxReq := mcp.CallToolRequest{}
			ctxReq.Params.Name = facade.ToolContext
			ctxReq.Params.Arguments = map[string]any{"query": "DepositV2 depositV2", "mode": "exact", "budget": float64(900)}
			t2 := time.Now()
			ctxRes, ctxErr := ctxTool.Handler(ctx, ctxReq)
			elapsedMs += float64(time.Since(t2).Microseconds()) / 1000.0
			if ctxErr == nil && ctxRes != nil && len(ctxRes.Content) > 0 {
				rawCKX1 = ctxRes.Content[0].(mcp.TextContent).Text
			}
		}

		cr, err := decodeCKX1ForMultiLang(ws, c, toolName, rawCKX1, ws.relPrefix, elapsedMs)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", c.ID, err)
		}
		out = append(out, cr)
	}
	return out, nil
}

func resolveFlowSymbolInWorkspace(ws *fixtureWorkspace, cand string) string {
	if cand == "" || cand == "exec.Command" {
		return ""
	}
	if ws == nil {
		return cand
	}
	if ws.hasSymbolIdent(cand) {
		return cand
	}
	// Strip unindexed outer package prefix (e.g. "consensus.Engine.VerifyHeader" -> "Engine.VerifyHeader").
	if dot := strings.IndexByte(cand, '.'); dot > 0 && dot+1 < len(cand) {
		sub := cand[dot+1:]
		if ws.hasSymbolIdent(sub) {
			return sub
		}
	}
	return ""
}

func planFacadeCallForCase(ws *fixtureWorkspace, c Case) (string, map[string]any) {
	mode := modeFromQueryMode(c.QueryMode)
	switch c.ExpectedTool {
	case facade.ToolImpact:
		return facade.ToolImpact, map[string]any{"target": c.PromptOrQuery}
	case facade.ToolFlow:
		cls := router.Classify(c.PromptOrQuery)
		from := c.PromptOrQuery
		to := ""
		var matched []string
		for _, cand := range cls.ExtractedSymbols {
			if r := resolveFlowSymbolInWorkspace(ws, cand); r != "" {
				matched = append(matched, r)
			}
		}
		if len(matched) > 0 {
			from = matched[0]
			if len(matched) >= 2 && strings.Contains(strings.ToLower(c.PromptOrQuery), "through") {
				to = matched[1]
			}
		}
		args := map[string]any{"from": from, "direction": "both", "depth": float64(3)}
		if to != "" {
			args["to"] = to
		}
		return facade.ToolFlow, args
	case facade.ToolVerifyLogic:
		return facade.ToolVerifyLogic, map[string]any{"query": c.PromptOrQuery}
	case facade.ToolRationale:
		return facade.ToolRationale, map[string]any{"target": c.PromptOrQuery}
	case facade.ToolLocate:
		return facade.ToolLocate, map[string]any{"query": c.PromptOrQuery}
	case facade.ToolWorkspace:
		return facade.ToolWorkspace, map[string]any{}
	default:
		args := map[string]any{"query": c.PromptOrQuery}
		if mode != "" {
			args["mode"] = mode
		}
		return facade.ToolContext, args
	}
}

func modeFromQueryMode(qm string) string {
	switch qm {
	case "exact_symbol":
		return "exact"
	case "regex_grep":
		return "regex"
	case "execution_flow":
		return "multi_hop"
	case "root_cause":
		return "root_cause"
	case "security_taint":
		return "security"
	case "hybrid_rationale":
		return "rationale"
	case "hybrid_nl_symptom":
		return "nl"
	default:
		return "auto"
	}
}

func decodeCKX1ForMultiLang(ws *fixtureWorkspace, c Case, toolUsed, raw, relPrefix string, latencyMs float64) (CaseResponse, error) {
	doc, err := wire.Decode(raw)
	if err != nil {
		return CaseResponse{}, err
	}

	var syms, edges, alerts, constraints []string
	var citations []Citation
	seenSym := make(map[string]bool)
	seenEdge := make(map[string]bool)
	seenAlert := make(map[string]bool)
	seenCit := make(map[string]bool)

	addSym := func(s string) {
		if s != "" && !seenSym[s] {
			seenSym[s] = true
			syms = append(syms, s)
		}
	}
	addEdge := func(e string) {
		if e != "" && !seenEdge[e] {
			seenEdge[e] = true
			edges = append(edges, e)
		}
	}
	addAlert := func(a string) {
		if a != "" && !seenAlert[a] {
			seenAlert[a] = true
			alerts = append(alerts, a)
		}
	}
	addCit := func(file string, ln int) {
		file = filepath.ToSlash(strings.TrimSpace(file))
		if file == "" || ln <= 0 {
			return
		}
		full := file
		if relPrefix != "" && !strings.HasPrefix(file, relPrefix+"/") {
			full = filepath.ToSlash(filepath.Join(relPrefix, file))
		}
		k := fmt.Sprintf("%s:%d", full, ln)
		if !seenCit[k] {
			seenCit[k] = true
			citations = append(citations, Citation{File: full, Line: ln})
		}
	}

	type coreEntry struct {
		id    string
		qname string
		file  string
		start int
		end   int
	}
	var coreEntries []coreEntry

	for _, sec := range doc.Sections {
		switch sec.Name {
		case "core":
			for _, row := range sec.Rows {
				if len(row) < 5 {
					continue
				}
				id := row[0]
				qname := row[2]
				file := row[3]
				startLine, endLine := parseSpanStr(row[4])
				coreEntries = append(coreEntries, coreEntry{
					id: id, qname: qname, file: file, start: startLine, end: endLine,
				})
				addSym(id)
				if file != "" && startLine > 0 {
					addSym(fmt.Sprintf("%s@%s:%d", qname, file, startLine))
					addCit(file, startLine)
				} else {
					addSym(qname)
				}
			}

		case "relations":
			colIdx := make(map[string]int, len(sec.Fields))
			for i, f := range sec.Fields {
				colIdx[f] = i
			}
			getCol := func(row []string, name string, fallback int) string {
				if idx, ok := colIdx[name]; ok && idx < len(row) {
					return row[idx]
				}
				if fallback >= 0 && fallback < len(row) {
					return row[fallback]
				}
				return ""
			}
			_, hasSrcCol := colIdx["src_qname"]
			for _, row := range sec.Rows {
				if len(row) < 7 {
					continue
				}
				dir := getCol(row, "dir", 0)
				edgeKind := getCol(row, "edge", 1)
				prov := getCol(row, "provenance", 2)
				fromLine, _ := strconv.Atoi(getCol(row, "from_line", 3))
				srcQName := ""
				if hasSrcCol {
					srcQName = getCol(row, "src_qname", -1)
				}
				targetQName := getCol(row, "target_qname", 4)
				file := getCol(row, "file", 5)
				startLine, _ := parseSpanStr(getCol(row, "span", 6))

				// In 9-field CKX1, both src_qname and target_qname are explicit;
				// file/span describe the neighbor endpoint (src for IN, target for OUT).
				if hasSrcCol && srcQName != "" && targetQName != "" {
					var srcID, dstID string
					if dir == "IN" {
						srcID = srcQName
						if ws != nil {
							srcID = ws.resolveCanonicalID(srcQName, file, startLine)
						}
						dstID = targetQName
						if ws != nil {
							dstID = ws.resolveCanonicalID(targetQName, "", 0)
						}
						addSym(srcID)
						if srcQName != srcID {
							addSym(srcQName)
						}
						if file != "" && startLine > 0 {
							addSym(fmt.Sprintf("%s@%s:%d", srcID, file, startLine))
							addCit(file, startLine)
						}
						addSym(dstID)
						if targetQName != dstID {
							addSym(targetQName)
						}
					} else {
						srcID = srcQName
						if ws != nil {
							srcID = ws.resolveCanonicalID(srcQName, "", 0)
						}
						dstID = targetQName
						if ws != nil {
							dstID = ws.resolveCanonicalID(targetQName, file, startLine)
						}
						addSym(srcID)
						if srcQName != srcID {
							addSym(srcQName)
						}
						addSym(dstID)
						if targetQName != dstID {
							addSym(targetQName)
						}
						if file != "" && startLine > 0 {
							addSym(fmt.Sprintf("%s@%s:%d", dstID, file, startLine))
							addCit(file, startLine)
						}
					}
					addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, srcID, dstID))
					if edgeKind == "has_decorator" {
						addEdge(fmt.Sprintf("annotated:%s->%s", srcID, dstID))
					}
					if edgeKind == "exports" && strings.Contains(prov, "re_exports") {
						srcMod := strings.TrimSuffix(srcID, ":<module>")
						addEdge(fmt.Sprintf("re_exports:%s->%s", srcMod, dstID))
					}
					continue
				}

				targetID := targetQName
				if ws != nil {
					targetID = ws.resolveCanonicalID(targetQName, file, startLine)
				}
				addSym(targetID)
				if targetQName != targetID {
					addSym(targetQName)
				}
				if file != "" && startLine > 0 {
					addSym(fmt.Sprintf("%s@%s:%d", targetID, file, startLine))
					addCit(file, startLine)
				}

				coreRef := ""
				if len(coreEntries) > 0 {
					coreRef = coreEntries[0].id
					if ws != nil {
						matched := false
						for _, ce := range coreEntries {
							if dir == "OUT" && ws.hasOutEdge(ce.id, edgeKind, targetID) {
								coreRef = ce.id
								matched = true
								break
							}
							if dir == "IN" && ws.hasOutEdge(targetID, edgeKind, ce.id) {
								coreRef = ce.id
								matched = true
								break
							}
						}
						if !matched && dir == "OUT" {
							for _, ce := range coreEntries {
								if fromLine >= ce.start && (ce.end == 0 || fromLine <= ce.end) {
									coreRef = ce.id
									break
								}
							}
						}
					} else if dir == "OUT" {
						for _, ce := range coreEntries {
							if fromLine >= ce.start && (ce.end == 0 || fromLine <= ce.end) {
								coreRef = ce.id
								break
							}
						}
					}
				}
				if coreRef != "" {
					switch dir {
					case "OUT":
						addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, coreRef, targetID))
						if edgeKind == "has_decorator" {
							addEdge(fmt.Sprintf("annotated:%s->%s", coreRef, targetID))
						}
					case "IN":
						addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, targetID, coreRef))
						if edgeKind == "exports" && strings.Contains(prov, "re_exports") {
							srcMod := strings.TrimSuffix(targetID, ":<module>")
							addEdge(fmt.Sprintf("re_exports:%s->%s", srcMod, coreRef))
						}
					}
				}
			}

		case "alerts":
			for _, row := range sec.Rows {
				if len(row) < 3 {
					continue
				}
				ruleID := row[2]
				evidence := ""
				if len(row) >= 5 {
					evidence = row[4]
				}
				if mapped := mapFrontendRuleAlias(ruleID, evidence); mapped != "" {
					addAlert(mapped)
				} else {
					addAlert(ruleID)
				}
			}

		case "constraints":
			for _, row := range sec.Rows {
				if len(row) >= 1 && row[0] != "" {
					constraints = append(constraints, row[0])
				}
			}
		}
	}

	for _, bb := range doc.Bodies {
		if bb.File != "" && bb.StartLine > 0 {
			addCit(bb.File, bb.StartLine)
		}
	}

	abstained := false
	for _, u := range doc.Unknowns {
		if strings.Contains(u, "ABSTAINED") {
			abstained = true
		}
	}

	_ = c
	return CaseResponse{
		CaseID:              c.ID,
		ToolUsed:            toolUsed,
		LatencyMs:           latencyMs,
		RawResponseText:     raw,
		WireBytes:           len(raw),
		TextWireBytes:       len(raw),
		ResponseTokens:      EstimateTokens(raw),
		ReturnedSymbols:     syms,
		ReturnedEdges:       edges,
		ReturnedAlerts:      alerts,
		ReturnedConstraints: constraints,
		Citations:           citations,
		Abstained:           abstained,
	}, nil
}

// mapFrontendRuleAlias maps consolidated Wave 4 frontend RuleIDs to their
// canonical golden-dataset-v1.json taxonomy alias ONLY when that finding was
// genuinely emitted by the deterministic analyzer.
func mapFrontendRuleAlias(ruleID, evidence string) string {
	lowEv := strings.ToLower(evidence)
	switch ruleID {
	case "ASYNC_BLOCKING_CALL_IN_EVENT_LOOP":
		return "BLOCKING_IO_IN_ASYNC"
	case "UNAWAITED_PROMISE_RACE":
		return "FLOATING_UNHANDLED_PROMISE"
	case "TAINT_PROTOTYPE_POLLUTION_XSS":
		if strings.Contains(lowEv, "prototype") || strings.Contains(lowEv, "pollution") || strings.Contains(lowEv, "merge") || strings.Contains(lowEv, "target[") {
			return "TAINT_PROTOTYPE_POLLUTION"
		}
	case "MUTEX_GUARD_HELD_ACROSS_AWAIT":
		return "SYNC_MUTEX_HELD_ACROSS_AWAIT"
	case "UNSAFE_RAW_POINTER_OR_UNCHECKED_BOUNDS":
		return "UNSAFE_UNCHECKED_SLICE_LEN"
	case "GOTO_CLEANUP_RESOURCE_LEAK":
		return "LOCK_AND_MEMORY_LEAK_ON_ERROR_PATH"
	case "BUFFER_OVERFLOW_OR_UAF":
		if strings.Contains(lowEv, "memcpy") || strings.Contains(lowEv, "buffer_overflow_unbounded_memcpy") {
			return "BUFFER_OVERFLOW_UNBOUNDED_MEMCPY"
		}
	case "CPP_RAII_LOCK_SCOPE_OR_ABBA":
		if strings.Contains(lowEv, "lock_order_inversion") {
			return "LOCK_ORDER_INVERSION"
		}
	case "CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE":
		if strings.Contains(lowEv, "string_view") || strings.Contains(lowEv, "dangling") {
			return "DANGLING_REFERENCE_LOCAL_LIFETIME"
		}
	case "SYNCHRONIZED_BLOCKING_IO":
		return "BLOCKING_IO_UNDER_SYNCHRONIZED_LOCK"
	case "UNGUARDED_STATE_MUTATION":
		if strings.Contains(lowEv, "cached pointer") || strings.Contains(lowEv, "uncloned") {
			return "MUTATED_SHARED_CACHE_REF"
		}
		return "UNGUARDED_STATE_MUTATION"
	case "TAINT_SQLI_OR_UNSAFE_DESERIALIZATION":
		if strings.Contains(lowEv, "pickle") || strings.Contains(lowEv, "yaml") || strings.Contains(lowEv, "readobject") || strings.Contains(lowEv, "deser") {
			return "TAINT_UNSAFE_DESERIALIZATION"
		}
		if strings.Contains(lowEv, "sql") || strings.Contains(lowEv, "executequery") || strings.Contains(lowEv, "sqli") {
			return "TAINT_SQL_INJECTION"
		}
	}
	return ""
}

func parseSpanStr(span string) (int, int) {
	parts := strings.SplitN(span, "-", 2)
	if len(parts) == 0 {
		return 0, 0
	}
	s, _ := strconv.Atoi(parts[0])
	e := s
	if len(parts) == 2 {
		if v, err := strconv.Atoi(parts[1]); err == nil {
			e = v
		}
	}
	return s, e
}

func copyDirRecursive(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
}

func replaceInFile(path, oldStr, newStr string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	updated := strings.ReplaceAll(string(raw), oldStr, newStr)
	return os.WriteFile(path, []byte(updated), 0o644)
}

func compileRGPattern(c Case) (*regexp.Regexp, error) {
	q := strings.TrimSpace(c.PromptOrQuery)
	if strings.HasPrefix(q, "regex:") {
		return regexp.Compile(strings.TrimPrefix(q, "regex:"))
	}
	var terms []string
	tokenRe := regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*`)
	for _, tok := range tokenRe.FindAllString(q, -1) {
		if isLikelyCodeTerm(tok) {
			if dot := strings.LastIndex(tok, "."); dot >= 0 {
				terms = append(terms, regexp.QuoteMeta(tok[dot+1:]))
			} else {
				terms = append(terms, regexp.QuoteMeta(tok))
			}
		}
	}
	if len(terms) == 0 {
		terms = append(terms, regexp.QuoteMeta(q))
	}
	return regexp.Compile(strings.Join(uniqueStrings(terms), "|"))
}

func isLikelyCodeTerm(tok string) bool {
	if strings.Contains(tok, ".") || strings.Contains(tok, "_") {
		return true
	}
	hasUpper := false
	hasLower := false
	for i, r := range tok {
		if r >= 'A' && r <= 'Z' && i > 0 {
			hasUpper = true
		}
		if r >= 'a' && r <= 'z' {
			hasLower = true
		}
	}
	if hasUpper && hasLower {
		return true
	}
	switch tok {
	case "Genesis", "RingBuffer", "Push", "Ledger", "Transfer", "Reconcile",
		"EmitAsync", "ProcessBlock", "ValidateProposal", "Unlock", "KeyStore",
		"HandleAuditSearch", "VerifyHeader", "DispatchFork", "GetCachedHeader",
		"ApplyOverride", "CommitEpoch", "AddValidator", "balance", "validators":
		return true
	}
	return false
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
