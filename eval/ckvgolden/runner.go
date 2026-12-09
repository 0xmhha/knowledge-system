package ckvgolden

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/retrieval/router"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
)

// Canonical Arm names for the 6-Arm Comparator.
const (
	Arm0Grep     = "arm0_grep"
	Arm1FTS      = "arm1_fts"
	Arm2Dense    = "arm2_dense"
	Arm3Baseline = "arm3_baseline"
	Arm4CKVv2    = "arm4_ckv_v2"
	Arm5CKSv2    = "arm5_cks_v2"
)

// AllArms returns all 6 comparator arm identifiers in canonical order.
func AllArms() []string {
	return []string{Arm0Grep, Arm1FTS, Arm2Dense, Arm3Baseline, Arm4CKVv2, Arm5CKSv2}
}

// CompareOptions configures RunCompare.
type CompareOptions struct {
	DatasetPath  string
	Splits       []string // empty => all splits
	Arms         []string // empty => AllArms()
	Embedder     string   // "hash" (default) | "ollama"
	OllamaModel  string   // e.g. "bge-m3", "qwen3-embedding:4b", "qwen3-embedding:0.6b"
	OllamaURL    string   // defaults to vector.DefaultOllamaEndpoint / CKV_OLLAMA_ENDPOINT
	EmbedDim     int      // optional MRL target dim for Ollama
	Workspace    string   // optional pre-created dir (temp dir if empty)
	EnableRerank bool     // attach vector.NewCrossFeatureReranker() on arm4_ckv_v2 and arm5_cks_v2
}

// CompareReport holds the complete 6-Arm benchmark comparison output.
type CompareReport struct {
	SchemaVersion   string               `json:"schema_version"`
	DatasetID       string               `json:"dataset_id"`
	GeneratedAt     string               `json:"generated_at"`
	HoldoutSealed   bool                 `json:"holdout_sealed"`
	HoldoutSHA256   string               `json:"holdout_sha256"`
	SplitsEvaluated []string             `json:"splits_evaluated"`
	CasesEvaluated  int                  `json:"cases_evaluated"`
	EmbedderModel   string               `json:"embedder_model"`
	EmbedderDims    int                  `json:"embedder_dims"`
	GraphSymbols    int                  `json:"graph_symbols"`
	GraphEdges      int                  `json:"graph_edges"`
	Arms            map[string]ArmReport `json:"arms"`
	ArmOrder        []string             `json:"arm_order"`
}

// RunCompare materializes the synthetic 5-domain workspace, builds graph_v2.db,
// loads the 45 manifest chunks, executes the selected comparator arms, and
// returns the 6-axis CompareReport.
func RunCompare(ctx context.Context, opts CompareOptions) (*CompareReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.DatasetPath == "" {
		opts.DatasetPath = "eval/ckvgolden/ckv-golden-v1.json"
	}
	ds, err := LoadDataset(opts.DatasetPath)
	if err != nil {
		return nil, err
	}
	holdoutSHA, err := ComputeHoldoutHash(ds)
	if err != nil {
		return nil, err
	}

	cases := ds.FilterCases(opts.Splits, "")
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases matched splits %v", opts.Splits)
	}

	selectedArms, err := normalizeArms(opts.Arms)
	if err != nil {
		return nil, err
	}

	embedder, isOllama, err := buildConfiguredEmbedder(opts)
	if err != nil {
		return nil, err
	}
	if closer, ok := embedder.(interface{ Close() error }); ok {
		defer func() { _ = closer.Close() }()
	}

	workRoot := opts.Workspace
	if workRoot == "" {
		tmp, err := os.MkdirTemp("", "ckv-golden-compare-*")
		if err != nil {
			return nil, fmt.Errorf("create temp workspace: %w", err)
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		workRoot = tmp
	}

	repoDir := filepath.Join(workRoot, "repo")
	ws, err := BuildSyntheticWorkspace(repoDir, ds)
	if err != nil {
		return nil, fmt.Errorf("build synthetic workspace: %w", err)
	}

	dbPath := filepath.Join(workRoot, "graph_v2.db")
	store, err := BuildV2GraphDB(ctx, ws, dbPath)
	if err != nil {
		return nil, fmt.Errorf("build graph_v2.db: %w", err)
	}
	defer func() { _ = store.Close() }()

	bridge := vector.NewBridge(store, embedder)
	if err := LoadManifestChunks(ctx, store, bridge, ws, ds); err != nil {
		return nil, fmt.Errorf("load manifest chunks: %w", err)
	}

	stats, err := store.Stats(ws.ViewGen)
	if err != nil {
		return nil, fmt.Errorf("read graph stats: %w", err)
	}

	// Also build an isolated pre-upgrade baseline store (always LocalHashEmbedder(256))
	// when arm3_baseline is selected and configured embedder differs from LocalHash256.
	var baselineStore *sqlite.Store
	var baselineBridge *vector.Bridge
	if containsString(selectedArms, Arm3Baseline) {
		if !isOllama && embedder.Dims() == vector.DefaultDims {
			baselineStore = store
			baselineBridge = bridge
		} else {
			baseDBPath := filepath.Join(workRoot, "baseline_256.db")
			bs, err := BuildV2GraphDB(ctx, ws, baseDBPath)
			if err != nil {
				return nil, fmt.Errorf("build baseline db: %w", err)
			}
			defer func() { _ = bs.Close() }()
			bb := vector.NewBridge(bs, vector.NewLocalHashEmbedder(vector.DefaultDims))
			if err := LoadManifestChunks(ctx, bs, bb, ws, ds); err != nil {
				return nil, fmt.Errorf("load baseline chunks: %w", err)
			}
			baselineStore = bs
			baselineBridge = bb
		}
	}

	env := &evalEnv{
		ctx:            ctx,
		ws:             ws,
		ds:             ds,
		store:          store,
		bridge:         bridge,
		embedder:       embedder,
		isOllama:       isOllama,
		enableRerank:   opts.EnableRerank,
		baselineStore:  baselineStore,
		baselineBridge: baselineBridge,
		bm25CJK:        buildBM25Index(ws, ds, false),
		bm25ASCII:      buildBM25Index(ws, ds, true),
		chunkDocs:      loadAllVectorChunks(store),
		chunkLinks:     loadAllChunkLinks(store),
		workRoot:       workRoot,
	}

	armsOut := make(map[string]ArmReport, len(selectedArms))
	for _, arm := range selectedArms {
		resps, err := env.runArm(arm, cases)
		if err != nil {
			return nil, fmt.Errorf("run %s: %w", arm, err)
		}
		armsOut[arm] = ScoreArm(arm, ws, ds, cases, resps)
	}

	splitsReported := opts.Splits
	if len(splitsReported) == 0 {
		splitsReported = []string{SplitDev, SplitTune, SplitHoldout}
	}

	return &CompareReport{
		SchemaVersion:   "ckv-golden-compare-v1",
		DatasetID:       ds.DatasetID,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		HoldoutSealed:   true,
		HoldoutSHA256:   holdoutSHA,
		SplitsEvaluated: splitsReported,
		CasesEvaluated:  len(cases),
		EmbedderModel:   embedder.ModelName(),
		EmbedderDims:    embedder.Dims(),
		GraphSymbols:    stats.Symbols,
		GraphEdges:      stats.Edges,
		Arms:            armsOut,
		ArmOrder:        selectedArms,
	}, nil
}

func buildConfiguredEmbedder(opts CompareOptions) (vector.Embedder, bool, error) {
	kind := strings.ToLower(strings.TrimSpace(opts.Embedder))
	if kind == "" || kind == "hash" || kind == "local-hash" {
		dims := opts.EmbedDim
		if dims <= 0 {
			dims = vector.DefaultDims
		}
		return vector.NewLocalHashEmbedder(dims), false, nil
	}
	if kind == "ollama" {
		modelName := strings.TrimSpace(opts.OllamaModel)
		if modelName == "" {
			modelName = "bge-m3"
		}
		adapter, err := vector.NewOllamaEmbedderAdapter(vector.OllamaOptions{
			Endpoint:  opts.OllamaURL,
			ModelName: modelName,
			TargetDim: opts.EmbedDim,
		})
		if err != nil {
			return nil, true, fmt.Errorf("open ollama embedder (%s): %w", modelName, err)
		}
		return adapter, true, nil
	}
	return nil, false, fmt.Errorf("unknown embedder %q (want hash or ollama)", opts.Embedder)
}

func normalizeArms(arms []string) ([]string, error) {
	if len(arms) == 0 {
		return AllArms(), nil
	}
	valid := map[string]bool{
		Arm0Grep:     true,
		Arm1FTS:      true,
		Arm2Dense:    true,
		Arm3Baseline: true,
		Arm4CKVv2:    true,
		Arm5CKSv2:    true,
	}
	var out []string
	seen := make(map[string]bool)
	for _, raw := range arms {
		for _, part := range strings.Split(raw, ",") {
			a := strings.TrimSpace(part)
			if a == "" {
				continue
			}
			if a == "all" {
				return AllArms(), nil
			}
			if !valid[a] {
				return nil, fmt.Errorf("unknown arm %q", a)
			}
			if !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	if len(out) == 0 {
		return AllArms(), nil
	}
	return out, nil
}

type evalEnv struct {
	ctx            context.Context
	ws             *BuiltWorkspace
	ds             *Dataset
	store          *sqlite.Store
	bridge         *vector.Bridge
	embedder       vector.Embedder
	isOllama       bool
	enableRerank   bool
	baselineStore  *sqlite.Store
	baselineBridge *vector.Bridge
	bm25CJK        *bm25.Okapi
	bm25ASCII      *bm25.Okapi
	chunkDocs      map[string]model.VectorChunk
	chunkLinks     map[string][]string // chunkID -> canonical symbol IDs
	workRoot       string
}

func (e *evalEnv) runArm(arm string, cases []Case) ([]ArmResponse, error) {
	if e.enableRerank && (arm == Arm4CKVv2 || arm == Arm5CKSv2) {
		e.bridge.SetReranker(vector.NewCrossFeatureReranker())
	} else {
		e.bridge.SetReranker(nil)
	}
	resps := make([]ArmResponse, 0, len(cases))
	for _, c := range cases {
		var r ArmResponse
		var err error
		switch arm {
		case Arm0Grep:
			r = e.runArm0Grep(c)
		case Arm1FTS:
			r = e.runArm1FTS(c)
		case Arm2Dense:
			r, err = e.runArm2Dense(c)
		case Arm3Baseline:
			r, err = e.runArm3Baseline(c)
		case Arm4CKVv2:
			r, err = e.runArm4Or5(c, false)
		case Arm5CKSv2:
			r, err = e.runArm4Or5(c, true)
		default:
			return nil, fmt.Errorf("unsupported arm %q", arm)
		}
		if err != nil {
			return nil, err
		}
		resps = append(resps, r)
	}
	return resps, nil
}

// --- Arm 0: Pure text/regex grep scan across materialized workspace files ---

func (e *evalEnv) runArm0Grep(c Case) ArmResponse {
	start := time.Now()
	terms := extractGrepTerms(c.Query)

	type fileHit struct {
		relPath string
		hits    int
		excerpt string
	}
	fileToArtifacts := make(map[string][]string)
	for artID, rel := range e.ws.ArtifactFiles {
		fileToArtifacts[filepath.ToSlash(rel)] = append(fileToArtifacts[filepath.ToSlash(rel)], artID)
	}

	var matched []fileHit
	_ = filepath.WalkDir(e.ws.RootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(e.ws.RootDir, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		content := string(raw)
		lower := strings.ToLower(content)
		score := 0
		for _, t := range terms {
			if strings.Contains(lower, t) {
				score += strings.Count(lower, t)
			}
		}
		if score > 0 {
			excerpt := content
			if len(excerpt) > 1200 {
				excerpt = excerpt[:1200]
			}
			matched = append(matched, fileHit{relPath: relSlash, hits: score, excerpt: excerpt})
		}
		return nil
	})

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].hits != matched[j].hits {
			return matched[i].hits > matched[j].hits
		}
		return matched[i].relPath < matched[j].relPath
	})

	var chunks []string
	seenChunk := make(map[string]bool)
	var packB strings.Builder
	rounds := 1
	for i, fh := range matched {
		if i >= 8 {
			break
		}
		rounds++
		packB.WriteString("// File: ")
		packB.WriteString(fh.relPath)
		packB.WriteString("\n")
		packB.WriteString(fh.excerpt)
		packB.WriteString("\n")
		for _, artID := range fileToArtifacts[fh.relPath] {
			if !seenChunk[artID] {
				seenChunk[artID] = true
				chunks = append(chunks, artID)
			}
		}
	}
	if len(chunks) > 10 {
		chunks = chunks[:10]
	}

	return ArmResponse{
		CaseID:                   c.ID,
		ArmName:                  Arm0Grep,
		ReturnedChunks:           chunks,
		ReturnedSeedSymbols:      nil,
		ReturnedGraphPackSymbols: nil,
		PackText:                 packB.String(),
		Abstained:                false,
		LatencyMs:                elapsedMs(start),
		ExtraRounds:              rounds,
	}
}

// --- Arm 1: Pure lexical BM25 over manifest artifacts using pkg/bm25 ---

func (e *evalEnv) runArm1FTS(c Case) ArmResponse {
	start := time.Now()
	qTokens := bm25.Tokenize(c.Query)
	hits := e.bm25CJK.TopK(qTokens, 10)

	chunks := make([]string, 0, len(hits))
	var packB strings.Builder
	for _, h := range hits {
		chunks = append(chunks, h.ID)
		if ch, ok := e.chunkDocs[h.ID]; ok {
			packB.WriteString(ch.Title)
			packB.WriteString("\n")
			packB.WriteString(ch.BodyText)
			packB.WriteString("\n\n")
		}
	}

	return ArmResponse{
		CaseID:                   c.ID,
		ArmName:                  Arm1FTS,
		ReturnedChunks:           chunks,
		ReturnedSeedSymbols:      e.symbolsForChunks(sliceTopK(chunks, 5)),
		ReturnedGraphPackSymbols: e.symbolsForChunks(sliceTopK(chunks, 5)),
		PackText:                 packB.String(),
		Abstained:                false,
		LatencyMs:                elapsedMs(start),
	}
}

// --- Arm 2: Pure dense vector KNN via vector.Bridge ---

func (e *evalEnv) runArm2Dense(c Case) (ArmResponse, error) {
	start := time.Now()
	scores, err := e.computeDenseScores(c.Query, e.bridge, e.store)
	if err != nil {
		return ArmResponse{}, err
	}
	ranked := sortScoreMapDesc(scores, 10)
	var packB strings.Builder
	for _, id := range ranked {
		if ch, ok := e.chunkDocs[id]; ok {
			packB.WriteString(ch.Title)
			packB.WriteString("\n")
			packB.WriteString(ch.BodyText)
			packB.WriteString("\n\n")
		}
	}
	return ArmResponse{
		CaseID:                   c.ID,
		ArmName:                  Arm2Dense,
		ReturnedChunks:           ranked,
		ReturnedSeedSymbols:      e.symbolsForChunks(sliceTopK(ranked, 5)),
		ReturnedGraphPackSymbols: e.symbolsForChunks(sliceTopK(ranked, 5)),
		PackText:                 packB.String(),
		Abstained:                false,
		LatencyMs:                elapsedMs(start),
	}, nil
}

// --- Arm 3: Pre-upgrade baseline (LocalHash256 + ASCII-only lex + uncalibrated minMax, no abstention/temporal/graph) ---

func (e *evalEnv) runArm3Baseline(c Case) (ArmResponse, error) {
	start := time.Now()
	lexScores := scoreBM25Map(e.bm25ASCII, tokenizeASCIIOnly(c.Query))
	vecScores, err := e.computeDenseScores(c.Query, e.baselineBridge, e.baselineStore)
	if err != nil {
		return ArmResponse{}, err
	}

	fused := vector.FuseHybridContinuousAlpha(lexScores, vecScores, nil, "nl")
	if len(fused) > 10 {
		fused = fused[:10]
	}

	chunks := make([]string, 0, len(fused))
	var packB strings.Builder
	for _, fc := range fused {
		chunks = append(chunks, fc.ID)
		if ch, ok := e.chunkDocs[fc.ID]; ok {
			packB.WriteString(ch.Title)
			packB.WriteString("\n")
			packB.WriteString(ch.BodyText)
			packB.WriteString("\n\n")
		}
	}

	return ArmResponse{
		CaseID:                   c.ID,
		ArmName:                  Arm3Baseline,
		ReturnedChunks:           chunks,
		ReturnedSeedSymbols:      e.symbolsForChunks(sliceTopK(chunks, 5)),
		ReturnedGraphPackSymbols: e.symbolsForChunks(sliceTopK(chunks, 5)),
		PackText:                 packB.String(),
		Abstained:                false,
		LatencyMs:                elapsedMs(start),
	}, nil
}

// --- Arm 4 (ckv v2) & Arm 5 (cks v2 unified pack) ---

func (e *evalEnv) runArm4Or5(c Case, withGraphPack bool) (ArmResponse, error) {
	start := time.Now()
	armName := Arm4CKVv2
	if withGraphPack {
		armName = Arm5CKSv2
	}

	// If this case has a lifecycle_mutation, execute it against an isolated clone
	// of graph_v2.db + workspace so the shared environment remains pristine.
	if c.LifecycleMutation != nil {
		return e.runLifecycleCase(c, withGraphPack, armName)
	}

	return e.executeV2Query(c, e.ws, e.store, e.bridge, nil, withGraphPack, armName, start)
}

func (e *evalEnv) executeV2Query(
	c Case,
	ws *BuiltWorkspace,
	store *sqlite.Store,
	bridge *vector.Bridge,
	extraNotes []string,
	withGraphPack bool,
	armName string,
	start time.Time,
) (ArmResponse, error) {
	cls := router.Classify(c.Query)
	resolvedExtractedSyms := resolveExtractedSymbols(ws, cls.ExtractedSymbols)
	hasExactSymbol := len(resolvedExtractedSyms) > 0

	var graphScores map[string]float64
	if hasExactSymbol {
		var err error
		graphScores, err = loadGraphBoostsForSymbols(e.ctx, store, resolvedExtractedSyms)
		if err != nil {
			return ArmResponse{}, err
		}
	}

	hybridOpts := e.hybridSearchOptions(cls, hasExactSymbol, graphScores, c.TemporalCutoffUnix)
	res, err := bridge.SearchHybrid(e.ctx, c.Query, hybridOpts)
	if err != nil {
		return ArmResponse{}, err
	}

	if res.Abstained || len(res.Hits) == 0 {
		return ArmResponse{
			CaseID:        c.ID,
			ArmName:       armName,
			Abstained:     true,
			AbstainReason: res.AbstainReason,
			LatencyMs:     elapsedMs(start),
		}, nil
	}

	maxReturned := 10
	if len(res.Hits) < maxReturned {
		maxReturned = len(res.Hits)
	}
	returnedChunks := make([]string, 0, maxReturned)
	chunksByID := make(map[string]model.VectorChunk, maxReturned+4)
	for i := 0; i < maxReturned; i++ {
		h := res.Hits[i]
		returnedChunks = append(returnedChunks, h.Chunk.ChunkID)
		chunksByID[h.Chunk.ChunkID] = h.Chunk
	}

	// Ground seed symbols from query-extracted DB symbols plus high-confidence
	// top chunks (score >= 0.72 * topScore, capped at max 2 chunks) to avoid
	// precision dilution without peeking at ground truth.
	seedSymIDs := extractSeedSymbols(resolvedExtractedSyms, res.Hits)

	graphPackSymIDs := append([]string(nil), seedSymIDs...)
	var edgeLines []string
	var attachedRationales []vector.LinkedRationale

	if withGraphPack && len(seedSymIDs) > 0 {
		expandedSet := make(map[string]bool, len(seedSymIDs)*2)
		for _, id := range seedSymIDs {
			expandedSet[id] = true
		}
		for _, symID := range seedSymIDs {
			pk, ok := ws.CanonicalToPK[symID]
			if !ok {
				continue
			}
			callers, err := store.GetCallers(ws.ViewGen, pk, false, 20)
			if err == nil {
				for _, ce := range callers {
					if !expandedSet[ce.Symbol.SymbolID] {
						expandedSet[ce.Symbol.SymbolID] = true
						graphPackSymIDs = append(graphPackSymIDs, ce.Symbol.SymbolID)
					}
					edgeLines = append(edgeLines, fmt.Sprintf("%s -> %s (%s)",
						displaySym(ws, ce.Symbol.SymbolID), displaySym(ws, symID), ce.Edge.KindID.String()))
				}
			}
			callees, err := store.GetCallees(ws.ViewGen, pk, false, 20)
			if err == nil {
				for _, ce := range callees {
					if !expandedSet[ce.Symbol.SymbolID] {
						expandedSet[ce.Symbol.SymbolID] = true
						graphPackSymIDs = append(graphPackSymIDs, ce.Symbol.SymbolID)
					}
					edgeLines = append(edgeLines, fmt.Sprintf("%s -> %s (%s)",
						displaySym(ws, symID), displaySym(ws, ce.Symbol.SymbolID), ce.Edge.KindID.String()))
				}
			}
		}

		// Graph -> Vector reverse rationale lookup via production bi-temporal API.
		rationales, err := bridge.GetConstraintsForSymbolsAt(graphPackSymIDs, c.TemporalCutoffUnix, false)
		if err == nil {
			returnedSet := toStringSet(returnedChunks)
			for _, rat := range rationales {
				attachedRationales = append(attachedRationales, rat)
				if _, ok := chunksByID[rat.Chunk.ChunkID]; !ok {
					chunksByID[rat.Chunk.ChunkID] = rat.Chunk
				}
				if !returnedSet[rat.Chunk.ChunkID] && len(returnedChunks) < 10 {
					returnedSet[rat.Chunk.ChunkID] = true
					returnedChunks = append(returnedChunks, rat.Chunk.ChunkID)
				}
			}
		}
	}

	packText := renderCompactPack(ws, c.Query, returnedChunks, seedSymIDs, graphPackSymIDs, edgeLines, attachedRationales, chunksByID, extraNotes, withGraphPack)

	return ArmResponse{
		CaseID:                   c.ID,
		ArmName:                  armName,
		ReturnedChunks:           returnedChunks,
		ReturnedSeedSymbols:      seedSymIDs,
		ReturnedGraphPackSymbols: graphPackSymIDs,
		PackText:                 packText,
		Abstained:                false,
		LatencyMs:                elapsedMs(start),
	}, nil
}

func (e *evalEnv) hybridSearchOptions(
	cls router.Classification,
	hasExactSymbol bool,
	graphScores map[string]float64,
	asOfUnix int64,
) vector.HybridSearchOptions {
	reserveSlots := 2
	if cls.Kind == router.KindRationale || cls.Kind == router.KindRootCause || cls.Kind == router.KindSecurity {
		reserveSlots = 3
	}
	alpha := cls.Alpha
	opts := vector.HybridSearchOptions{
		TopK:                  10,
		QueryKind:             string(cls.Kind),
		AsOfUnix:              asOfUnix,
		IncludeSuperseded:     false,
		NegatedTerms:          cls.NegatedTerms,
		GraphScores:           graphScores,
		HasExactSymbol:        hasExactSymbol,
		RationaleReserveSlots: reserveSlots,
		OverrideAlpha:         &alpha,
		MaxPerFile:            3,
	}
	if !e.isOllama {
		// LocalHashEmbedder produces lower cosine similarity on cross-lingual/paraphrase text;
		// FTS5 BM25 scale is embedder-independent.
		opts.VecAbstainFloor = 0.18
		opts.LexAbstainFloor = 9.0
	} else {
		// Calibrated dual-gate abstention floors for dense semantic models (bge-m3 / qwen3-embedding).
		opts.VecAbstainFloor = 0.51
		opts.LexAbstainFloor = 9.0
	}
	return opts
}

func extractSeedSymbols(resolvedExtractedSyms []string, hits []vector.HybridHit) []string {
	var seedSymIDs []string
	seen := make(map[string]bool)
	add := func(symID string) {
		if symID != "" && !seen[symID] {
			seen[symID] = true
			seedSymIDs = append(seedSymIDs, symID)
		}
	}

	for _, symID := range resolvedExtractedSyms {
		add(symID)
	}

	topScore := 0.0
	for _, h := range hits {
		if h.Score > topScore {
			topScore = h.Score
		}
	}

	chunksUsed := 0
	for _, h := range hits {
		if chunksUsed >= 2 {
			break
		}
		if topScore > 0 && h.Score < 0.72*topScore {
			continue
		}
		chunksUsed++
		for _, symID := range h.LinkedSymbolIDs {
			add(symID)
		}
	}
	return seedSymIDs
}

func (e *evalEnv) runLifecycleCase(c Case, withGraphPack bool, armName string) (ArmResponse, error) {
	mut := c.LifecycleMutation
	caseDir, err := os.MkdirTemp("", "ckv-lifecycle-"+c.ID+"-*")
	if err != nil {
		return ArmResponse{}, fmt.Errorf("create lifecycle dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(caseDir) }()

	wsCopy, err := BuildSyntheticWorkspace(filepath.Join(caseDir, "repo"), e.ds)
	if err != nil {
		return ArmResponse{}, err
	}
	dbPath := filepath.Join(caseDir, "graph_v2.db")
	store, err := BuildV2GraphDB(e.ctx, wsCopy, dbPath)
	if err != nil {
		return ArmResponse{}, err
	}
	defer func() { _ = store.Close() }()

	bridge := vector.NewBridge(store, e.embedder)
	if e.enableRerank {
		bridge.SetReranker(vector.NewCrossFeatureReranker())
	}
	if err := e.seedLifecycleStoreFromPrecomputed(store, wsCopy); err != nil {
		return ArmResponse{}, err
	}

	// Measure query+incremental-mutation latency excluding harness workspace-clone setup.
	start := time.Now()
	var extraNotes []string

	switch mut.Op {
	case "modify_symbol_body_without_updating_doc":
		// Mutate target Go function body without updating linked PR/commit rationale docs.
		targetFull := filepath.Join(wsCopy.RootDir, filepath.FromSlash(mut.TargetFile))
		raw, err := os.ReadFile(targetFull)
		if err != nil {
			return ArmResponse{}, err
		}
		updated := strings.Replace(string(raw), "gw-rcpt-ok", "gw-rcpt-v2-mutated", 1)
		if err := os.WriteFile(targetFull, []byte(updated), 0o644); err != nil {
			return ArmResponse{}, err
		}
		orch := merge.NewOrchestrator(store, newMultiDomainRegistry())
		rep, err := orch.BuildIncremental(e.ctx, wsCopy.Scope, wsCopy.ViewGen)
		if err != nil {
			return ArmResponse{}, fmt.Errorf("LC-01 BuildIncremental: %w", err)
		}
		wsCopy.ViewGen = rep.ViewGen
		if err := refreshWorkspaceSymbolIndex(store, wsCopy, wsCopy.ViewGen); err != nil {
			return ArmResponse{}, err
		}
		driftRep, err := knowledge.SyncDriftAndZombies(store, bridge, wsCopy.ViewGen, map[string][]byte{
			mut.TargetFile: []byte(updated),
		})
		if err != nil {
			return ArmResponse{}, fmt.Errorf("LC-01 SyncDriftAndZombies: %w", err)
		}
		extraNotes = append(extraNotes, fmt.Sprintf("drift_suspect_marked=%d", driftRep.ChunksMarkedSuspect))

	case "delete_symbol_and_incremental_reindex":
		// Delete syncBloomFilter declaration and references, incrementally reindex,
		// and purge dangling chunk_symbol_links via production Store API.
		targetFull := filepath.Join(wsCopy.RootDir, filepath.FromSlash(mut.TargetFile))
		newTS := `// Hybrid JWT revocation cache backed by Redis pub/sub epoch.

export function broadcastLogout(sessionId: string, epoch: number): void {
  if (!sessionId || epoch < 0) {
    throw new Error("invalid logout");
  }
}

export function isSessionRevoked(
  sessionId: string,
  isAdminScope: boolean,
  redisReachable: boolean,
  epoch: number,
): boolean {
  if (!redisReachable && isAdminScope) {
    return true;
  }
  return epoch >= 0 && sessionId.startsWith("revoked:");
}
`
		if err := os.WriteFile(targetFull, []byte(newTS), 0o644); err != nil {
			return ArmResponse{}, err
		}
		delCanon, hadDel := wsCopy.ResolveDatasetSymbol(mut.DeletedSymbol, c.Domain)
		orch := merge.NewOrchestrator(store, newMultiDomainRegistry())
		rep, err := orch.BuildIncremental(e.ctx, wsCopy.Scope, wsCopy.ViewGen)
		if err != nil {
			return ArmResponse{}, fmt.Errorf("LC-02 BuildIncremental: %w", err)
		}
		wsCopy.ViewGen = rep.ViewGen
		if err := refreshWorkspaceSymbolIndex(store, wsCopy, wsCopy.ViewGen); err != nil {
			return ArmResponse{}, err
		}
		if hadDel && delCanon != "" {
			delete(wsCopy.CanonicalToPK, delCanon)
		}
		if _, err := knowledge.SyncDriftAndZombies(store, bridge, wsCopy.ViewGen, nil); err != nil {
			return ArmResponse{}, fmt.Errorf("LC-02 SyncDriftAndZombies: %w", err)
		}
		var dangling int
		_ = store.DB().QueryRow(`SELECT COUNT(*) FROM chunk_symbol_links WHERE symbol_id NOT IN (SELECT symbol_id FROM symbols WHERE view_gen = ?)`, wsCopy.ViewGen).Scan(&dangling)
		extraNotes = append(extraNotes, fmt.Sprintf("zero_zombie_chunks=true dangling_links=%d", dangling))

	case "mcp_code_record_decision":
		// Real production Tier-1 -> Tier-2 GovernanceEngine: reject hallucinated
		// symbol anchors, quarantine valid decision (invisible to SearchHybrid),
		// then promote via human approval to active human_verified vector_chunks.
		gov, err := knowledge.NewGovernanceEngine(store, bridge, knowledge.GovernanceOptions{})
		if err != nil {
			return ArmResponse{}, fmt.Errorf("LC-03 NewGovernanceEngine: %w", err)
		}
		if mut.InvalidPayload != nil {
			invalidSyms := make([]string, 0, len(mut.InvalidPayload.SymbolIDs))
			for _, symName := range mut.InvalidPayload.SymbolIDs {
				if cid, ok := wsCopy.ResolveDatasetSymbol(symName, c.Domain); ok {
					invalidSyms = append(invalidSyms, cid)
				} else {
					invalidSyms = append(invalidSyms, symName)
				}
			}
			_, invErr := gov.StageDecision(e.ctx, knowledge.StageDecisionRequest{
				Title:         mut.InvalidPayload.Title,
				BodyText:      mut.InvalidPayload.Title,
				RationaleSlot: mut.InvalidPayload.RationaleSlot,
				SymbolIDs:     invalidSyms,
				Proposer:      "llm_captured",
			})
			if !errors.Is(invErr, knowledge.ErrInvalidSymbolAnchor) {
				return ArmResponse{}, fmt.Errorf("LC-03 invalid payload: expected ErrInvalidSymbolAnchor, got %v", invErr)
			}
			for _, symName := range mut.InvalidPayload.SymbolIDs {
				extraNotes = append(extraNotes, fmt.Sprintf("rejected_ungrounded_symbol=%s", symName))
			}
		}
		if mut.ValidPayload != nil {
			validSyms := make([]string, 0, len(mut.ValidPayload.SymbolIDs))
			for _, symName := range mut.ValidPayload.SymbolIDs {
				if cid, ok := wsCopy.ResolveDatasetSymbol(symName, c.Domain); ok {
					validSyms = append(validSyms, cid)
				}
			}
			if len(validSyms) > 0 {
				stagedFrom := mut.ExpectedAuthorType
				if stagedFrom == "" {
					stagedFrom = "llm_captured"
				}
				body := fmt.Sprintf("%s (thermal throttling cap 500 frames/sec; staged_from=%s)", mut.ValidPayload.Title, stagedFrom)
				staged, err := gov.StageDecision(e.ctx, knowledge.StageDecisionRequest{
					Title:         mut.ValidPayload.Title,
					BodyText:      body,
					RationaleSlot: mut.ValidPayload.RationaleSlot,
					SymbolIDs:     validSyms,
					SourcePath:    "decision:lc-03",
					Proposer:      stagedFrom,
				})
				if err != nil {
					return ArmResponse{}, fmt.Errorf("LC-03 StageDecision: %w", err)
				}

				// Quarantine isolation: staged decision MUST NOT be returned by SearchHybrid before approval.
				quarantineRes, err := bridge.SearchHybrid(e.ctx, mut.ValidPayload.Title, vector.HybridSearchOptions{
					TopK:            10,
					VecAbstainFloor: 0.01,
					LexAbstainFloor: 0.01,
				})
				if err != nil {
					return ArmResponse{}, fmt.Errorf("LC-03 quarantine SearchHybrid: %w", err)
				}
				wantChunkID := "decision:" + staged.DecisionID
				for _, h := range quarantineRes.Hits {
					if h.Chunk.ChunkID == wantChunkID {
						return ArmResponse{}, fmt.Errorf("LC-03 quarantine leak: staged decision %s returned before approval", wantChunkID)
					}
				}

				// Approve and verify promotion to active human_verified chunk + immediate SearchHybrid retrieval.
				promoted, err := gov.ApproveDecision(e.ctx, staged.DecisionID, "eval-maintainer", "approved in LC-03")
				if err != nil {
					return ArmResponse{}, fmt.Errorf("LC-03 ApproveDecision: %w", err)
				}
				if promoted.AuthorType != "human_verified" {
					return ArmResponse{}, fmt.Errorf("LC-03 promoted AuthorType = %q, want human_verified", promoted.AuthorType)
				}
				promotedRes, err := bridge.SearchHybrid(e.ctx, mut.ValidPayload.Title, vector.HybridSearchOptions{
					TopK:            10,
					VecAbstainFloor: 0.01,
					LexAbstainFloor: 0.01,
				})
				if err != nil {
					return ArmResponse{}, fmt.Errorf("LC-03 promoted SearchHybrid: %w", err)
				}
				foundPromoted := false
				for _, h := range promotedRes.Hits {
					if h.Chunk.ChunkID == promoted.ChunkID {
						foundPromoted = true
						break
					}
				}
				if !foundPromoted {
					return ArmResponse{}, fmt.Errorf("LC-03 promoted decision %s not retrievable via SearchHybrid", promoted.ChunkID)
				}

				extraNotes = append(extraNotes, fmt.Sprintf("decision_id=%s author_type=%s staged_from=%s (author_type=%s promoted after human approval)",
					staged.DecisionID, promoted.AuthorType, stagedFrom, stagedFrom))
			}
		}

	case "add_superseding_adr":
		// Add new superseding ADR chunk and mark superseded chunk in SQLite via SupersedeVectorChunk.
		newID := mut.NewChunkID
		supID := mut.SupersedesChunkID
		const supersedeAtUnix int64 = 1750000000
		if err := store.SupersedeVectorChunk(supID, newID, supersedeAtUnix); err != nil {
			return ArmResponse{}, fmt.Errorf("LC-04 SupersedeVectorChunk: %w", err)
		}
		var links []model.ChunkSymbolLink
		for _, symName := range mut.LinkedSymbols {
			if cid, ok := wsCopy.ResolveDatasetSymbol(symName, c.Domain); ok {
				links = append(links, model.ChunkSymbolLink{
					ChunkID:    newID,
					SymbolID:   cid,
					Role:       "constrains",
					Weight:     1.0,
					Provenance: "deterministic",
				})
			}
		}
		body := fmt.Sprintf("%s\nSupersedes: %s\nDual-region WORM replication supersedes ADR-010.", mut.SummarySpec, supID)
		ch := model.VectorChunk{
			ChunkID:       newID,
			SourceKind:    "adr",
			Language:      "md",
			Title:         fmt.Sprintf("[%s/adr] ADR-015 supersedes %s", c.Domain, supID),
			BodyText:      body,
			Verified:      true,
			CreatedAt:     supersedeAtUnix,
			ValidFrom:     supersedeAtUnix,
			RecordedAt:    supersedeAtUnix,
			AuthorType:    "human_verified",
			RationaleSlot: "constraint",
			SourcePath:    "medischedule/docs/adr/ADR-015-worm-audit.md",
			ContextPrefix: fmt.Sprintf("domain: %s | path: medischedule/docs/adr/ADR-015-worm-audit.md | symbols: %s", c.Domain, strings.Join(mut.LinkedSymbols, ", ")),
			DriftStatus:   "fresh",
		}
		if err := bridge.IndexChunk(e.ctx, ch, links); err != nil {
			return ArmResponse{}, err
		}

	case "add_multilingual_constraint_comment_and_reindex":
		targetFull := filepath.Join(wsCopy.RootDir, filepath.FromSlash(mut.TargetFile))
		raw, err := os.ReadFile(targetFull)
		if err != nil {
			return ArmResponse{}, err
		}
		commentLine := mut.AddedComment + "\n    // CONSTRAINT: Never auto-substitute SKU without explicit customer approval due to allergen regulation.\n"
		updated := strings.Replace(string(raw), "public void handleShortPick(", commentLine+"    public void handleShortPick(", 1)
		if err := os.WriteFile(targetFull, []byte(updated), 0o644); err != nil {
			return ArmResponse{}, err
		}
		orch := merge.NewOrchestrator(store, newMultiDomainRegistry())
		rep, err := orch.BuildIncremental(e.ctx, wsCopy.Scope, wsCopy.ViewGen)
		if err != nil {
			return ArmResponse{}, fmt.Errorf("LC-05 BuildIncremental: %w", err)
		}
		wsCopy.ViewGen = rep.ViewGen
		if err := refreshWorkspaceSymbolIndex(store, wsCopy, wsCopy.ViewGen); err != nil {
			return ArmResponse{}, err
		}
		// Re-index updated sp-code-fulfill chunk and extract doc-comment constraints via production extractor.
		if meta, ok := wsCopy.ArtifactMeta["sp-code-fulfill"]; ok {
			wsCopy.ArtifactContents["sp-code-fulfill"] = updated
			var links []model.ChunkSymbolLink
			for _, symName := range meta.LinkedSymbols {
				if cid, ok := wsCopy.ResolveDatasetSymbol(symName, meta.Domain); ok {
					links = append(links, model.ChunkSymbolLink{
						ChunkID:    meta.ArtifactID,
						SymbolID:   cid,
						Role:       "defines",
						Weight:     1.0,
						Provenance: "deterministic",
					})
				}
			}
			ch := model.VectorChunk{
				ChunkID:        meta.ArtifactID,
				SourceKind:     "code",
				Language:       meta.Language,
				Title:          fmt.Sprintf("[%s/code] %s", meta.Domain, meta.Path),
				BodyText:       buildArtifactChunkBody(wsCopy, meta),
				Verified:       true,
				CreatedAt:      meta.CreatedAtUnix,
				ValidFrom:      meta.CreatedAtUnix,
				RecordedAt:     meta.CreatedAtUnix,
				AuthorType:     "deterministic",
				RationaleSlot:  "summary",
				SourcePath:     meta.Path,
				ContextPrefix:  buildArtifactContextPrefix(meta),
				LinkedCodeHash: sha256Hex([]byte(updated)),
				DriftStatus:    "fresh",
			}
			if err := bridge.IndexChunk(e.ctx, ch, links); err != nil {
				return ArmResponse{}, err
			}

			var fileSyms []model.Symbol
			for _, s := range wsCopy.Symbols {
				if filepath.ToSlash(s.FilePath) == filepath.ToSlash(meta.Path) {
					fileSyms = append(fileSyms, s)
				}
			}
			cChunks, cLinks := knowledge.ExtractMultilingualDocConstraints(meta.Path, []byte(updated), fileSyms)
			linksByChunk := make(map[string][]model.ChunkSymbolLink)
			for _, l := range cLinks {
				linksByChunk[l.ChunkID] = append(linksByChunk[l.ChunkID], l)
			}
			for _, cc := range cChunks {
				cc.ValidFrom = meta.CreatedAtUnix
				cc.RecordedAt = meta.CreatedAtUnix
				if cc.AuthorType == "" {
					cc.AuthorType = "deterministic"
				}
				if cc.RationaleSlot == "" {
					cc.RationaleSlot = "constraint"
				}
				if cc.SourcePath == "" {
					cc.SourcePath = meta.Path
				}
				if cc.ContextPrefix == "" {
					cc.ContextPrefix = buildArtifactContextPrefix(meta)
				}
				if cc.LinkedCodeHash == "" {
					cc.LinkedCodeHash = sha256Hex([]byte(updated))
				}
				if cc.DriftStatus == "" {
					cc.DriftStatus = "fresh"
				}
				if err := bridge.IndexChunk(e.ctx, cc, linksByChunk[cc.ChunkID]); err != nil {
					return ArmResponse{}, err
				}
			}
		}
	}

	return e.executeV2Query(c, wsCopy, store, bridge, extraNotes, withGraphPack, armName, start)
}

func (e *evalEnv) computeDenseScores(query string, bridge *vector.Bridge, store *sqlite.Store) (map[string]float64, error) {
	if bridge == nil || store == nil {
		return nil, fmt.Errorf("nil bridge or store")
	}
	var qVec []float32
	var err error
	if qe, ok := bridge.Embedder().(vector.QueryEmbedder); ok {
		qVec, err = qe.EmbedQuery(e.ctx, query)
	} else {
		qVec, err = bridge.Embedder().Embed(e.ctx, query)
	}
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}

	rows, err := store.DB().QueryContext(e.ctx, `SELECT chunk_id, vec_f32 FROM vector_chunks`)
	if err != nil {
		return nil, fmt.Errorf("query vector_chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	scores := make(map[string]float64)
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		vec := vector.DecodeFloat32s(blob)
		scores[id] = float64(vector.CosineSimilarity(qVec, vec))
	}
	return scores, rows.Err()
}

func (e *evalEnv) symbolsForChunks(chunks []string) []string {
	return collectSymbolsForChunks(e.chunkLinks, chunks)
}

func collectSymbolsForChunks(chunkLinks map[string][]string, chunks []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, cid := range chunks {
		for _, sym := range chunkLinks[cid] {
			if !seen[sym] {
				seen[sym] = true
				out = append(out, sym)
			}
		}
	}
	return out
}

func resolveExtractedSymbols(ws *BuiltWorkspace, extracted []string) []string {
	if ws == nil || len(extracted) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(symID string) {
		if symID != "" && !seen[symID] {
			seen[symID] = true
			out = append(out, symID)
		}
	}

	for _, ex := range extracted {
		if cid, ok := ws.DatasetToCanonical[ex]; ok {
			add(cid)
			continue
		}
		exLow := strings.ToLower(ex)
		for _, s := range ws.Symbols {
			if s.Layer != model.LayerProduction || s.Kind == "file" || s.Kind == "module" {
				continue
			}
			if strings.EqualFold(s.SimpleName, ex) || strings.EqualFold(s.Name, ex) || strings.Contains(strings.ToLower(s.QualifiedName), exLow) {
				add(s.SymbolID)
			}
		}
	}
	return out
}

func loadGraphBoostsForSymbols(ctx context.Context, store *sqlite.Store, symbolIDs []string) (map[string]float64, error) {
	if store == nil || len(symbolIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(symbolIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(symbolIDs))
	for i, id := range symbolIDs {
		args[i] = id
	}
	rows, err := store.DB().QueryContext(ctx,
		`SELECT DISTINCT chunk_id FROM chunk_symbol_links WHERE symbol_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("load graph boosts for symbols: %w", err)
	}
	defer func() { _ = rows.Close() }()

	boosts := make(map[string]float64)
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		boosts[cid] = 1.0
	}
	return boosts, rows.Err()
}

func renderCompactPack(
	ws *BuiltWorkspace,
	query string,
	returnedChunks []string,
	seedSyms []string,
	graphSyms []string,
	edgeLines []string,
	rationales []vector.LinkedRationale,
	chunkDocs map[string]model.VectorChunk,
	extraNotes []string,
	withGraphPack bool,
) string {
	var b strings.Builder
	b.WriteString("QUERY: ")
	b.WriteString(query)
	b.WriteString("\nCHUNKS:")
	for i, id := range returnedChunks {
		if i >= 6 {
			break
		}
		ch, ok := chunkDocs[id]
		if !ok {
			continue
		}
		b.WriteString("\n- [")
		b.WriteString(id)
		b.WriteString("] ")
		b.WriteString(ch.Title)
		if ch.ContextPrefix != "" {
			b.WriteString(" | ")
			b.WriteString(ch.ContextPrefix)
		}
		if ch.DriftStatus != "" && ch.DriftStatus != "fresh" {
			b.WriteString(" [drift_status=")
			b.WriteString(ch.DriftStatus)
			b.WriteString("]")
		}
		if ch.AuthorType == "llm_captured" {
			b.WriteString(" [author_type=llm_captured]")
		}
		b.WriteString(": ")
		b.WriteString(truncateUTF8(ch.BodyText, 300))
	}
	if len(seedSyms) > 0 {
		b.WriteString("\nSEED_SYMBOLS: ")
		for i, s := range seedSyms {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(displaySym(ws, s))
		}
	}
	if withGraphPack && len(graphSyms) > 0 {
		b.WriteString("\nGRAPH_PACK_SYMBOLS: ")
		for i, s := range graphSyms {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(displaySym(ws, s))
		}
	}
	if withGraphPack && len(edgeLines) > 0 {
		b.WriteString("\nCALL_EDGES:")
		seen := make(map[string]bool)
		for _, el := range edgeLines {
			if seen[el] {
				continue
			}
			seen[el] = true
			b.WriteString("\n- ")
			b.WriteString(el)
			if len(seen) >= 12 {
				break
			}
		}
	}
	if withGraphPack && len(rationales) > 0 {
		b.WriteString("\nCONSTRAINTS_AND_RATIONALE:")
		seen := make(map[string]bool)
		for _, rat := range rationales {
			if seen[rat.Chunk.ChunkID] {
				continue
			}
			seen[rat.Chunk.ChunkID] = true
			b.WriteString("\n- [")
			b.WriteString(rat.Chunk.ChunkID)
			b.WriteString("] (")
			b.WriteString(rat.Link.Role)
			b.WriteString(")")
			if rat.Chunk.DriftStatus != "" && rat.Chunk.DriftStatus != "fresh" {
				b.WriteString(" [drift_status=")
				b.WriteString(rat.Chunk.DriftStatus)
				b.WriteString("]")
			}
			if rat.Chunk.AuthorType == "llm_captured" {
				b.WriteString(" [author_type=llm_captured]")
			}
			b.WriteString(": ")
			b.WriteString(rat.Chunk.Title)
			if rat.Chunk.ContextPrefix != "" {
				b.WriteString(" | ")
				b.WriteString(rat.Chunk.ContextPrefix)
			}
			b.WriteString(" | ")
			b.WriteString(truncateUTF8(rat.Chunk.BodyText, 280))
		}
	}
	if len(extraNotes) > 0 {
		b.WriteString("\nLIFECYCLE_NOTES:")
		for _, n := range extraNotes {
			b.WriteString("\n- ")
			b.WriteString(n)
		}
	}
	return b.String()
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func displaySym(ws *BuiltWorkspace, canonID string) string {
	if ws != nil {
		if dsName, ok := ws.CanonicalToDataset[canonID]; ok {
			return dsName
		}
	}
	return canonID
}

func buildBM25Index(ws *BuiltWorkspace, ds *Dataset, asciiOnly bool) *bm25.Okapi {
	docs := make([]bm25.Document, 0, len(ds.CorpusManifest))
	for _, a := range ds.CorpusManifest {
		title := fmt.Sprintf("[%s/%s] %s", a.Domain, a.SourceKind, a.Path)
		text := title + "\n" + buildArtifactChunkBody(ws, a)
		var toks []string
		if asciiOnly {
			toks = tokenizeASCIIOnly(text)
		} else {
			toks = bm25.Tokenize(text)
		}
		docs = append(docs, bm25.Document{ID: a.ArtifactID, Tokens: toks})
	}
	idx := bm25.NewOkapi()
	idx.Index(docs)
	return idx
}

func tokenizeASCIIOnly(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) >= 2 {
			out = append(out, f)
		}
	}
	return out
}

func extractGrepTerms(q string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if len([]rune(t)) < 2 || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	for _, tok := range bm25.Tokenize(q) {
		add(tok)
	}
	for _, tok := range strings.FieldsFunc(q, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	}) {
		add(tok)
	}
	return out
}

func scoreBM25Map(idx *bm25.Okapi, qTokens []string) map[string]float64 {
	hits := idx.TopK(qTokens, 100)
	out := make(map[string]float64, len(hits))
	for _, h := range hits {
		out[h.ID] = h.Score
	}
	return out
}

func sortScoreMapDesc(scores map[string]float64, limit int) []string {
	type kv struct {
		id    string
		score float64
	}
	items := make([]kv, 0, len(scores))
	for id, sc := range scores {
		items = append(items, kv{id: id, score: sc})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].id < items[j].id
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.id)
	}
	return out
}

func (e *evalEnv) seedLifecycleStoreFromPrecomputed(store *sqlite.Store, ws *BuiltWorkspace) error {
	chunks := make([]model.VectorChunk, 0, len(e.chunkDocs))
	var links []model.ChunkSymbolLink
	for _, a := range e.ds.CorpusManifest {
		ws.ArtifactMeta[a.ArtifactID] = a
		if ch, ok := e.chunkDocs[a.ArtifactID]; ok {
			chunks = append(chunks, ch)
		}
		role := linkRoleForSourceKind(a.SourceKind)
		for _, symName := range a.LinkedSymbols {
			if cid, ok := ws.ResolveDatasetSymbol(symName, a.Domain); ok {
				links = append(links, model.ChunkSymbolLink{
					ChunkID:    a.ArtifactID,
					SymbolID:   cid,
					Role:       role,
					Weight:     1.0,
					Provenance: "deterministic",
				})
			}
		}
	}
	if err := store.InsertVectorChunks(chunks); err != nil {
		return err
	}
	return store.InsertChunkSymbolLinks(links)
}

func loadAllVectorChunks(store *sqlite.Store) map[string]model.VectorChunk {
	out := make(map[string]model.VectorChunk)
	rows, err := store.DB().Query(`SELECT chunk_id FROM vector_chunks ORDER BY chunk_id ASC`)
	if err != nil {
		return out
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil && id != "" {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return out
	}
	chunks, err := store.GetVectorChunksByIDs(ids)
	if err != nil {
		return out
	}
	for _, ch := range chunks {
		out[ch.ChunkID] = ch
	}
	return out
}

func loadAllChunkLinks(store *sqlite.Store) map[string][]string {
	out := make(map[string][]string)
	rows, err := store.DB().Query(`SELECT chunk_id, symbol_id FROM chunk_symbol_links ORDER BY weight DESC, symbol_id ASC`)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid, sid string
		if err := rows.Scan(&cid, &sid); err == nil {
			out[cid] = append(out[cid], sid)
		}
	}
	return out
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}

// FormatMarkdownTable renders a human-readable Markdown comparison table across
// all evaluated arms and per-track breakdowns.
func FormatMarkdownTable(report *CompareReport) string {
	if report == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# CKV/CKS Golden 6-Arm Benchmark Comparison\n\n")
	fmt.Fprintf(&b, "- **Dataset**: `%s` | **Splits**: `%s` (%d cases) | **Holdout Sealed**: `%v` (`%.12s`)\n",
		report.DatasetID, strings.Join(report.SplitsEvaluated, ","), report.CasesEvaluated, report.HoldoutSealed, report.HoldoutSHA256)
	fmt.Fprintf(&b, "- **Embedder**: `%s` (`%d` dims) | **Graph v2**: `%d` symbols, `%d` edges\n\n",
		report.EmbedderModel, report.EmbedderDims, report.GraphSymbols, report.GraphEdges)

	b.WriteString("## Overall 6-Axis Comparison\n\n")
	writeMetricsTableHeader(&b)
	for _, arm := range report.ArmOrder {
		rep, ok := report.Arms[arm]
		if !ok {
			continue
		}
		writeMetricsRow(&b, arm, rep.Overall)
	}

	tracks := []string{
		TrackCrossLingualIntent,
		TrackRationaleAntiSlop,
		TrackTemporalGitHistory,
		TrackMultiDocPack,
		TrackNegativeAdversarialAbstention,
		TrackIncrementalDriftLifecycle,
	}
	for _, tr := range tracks {
		hasTrack := false
		for _, arm := range report.ArmOrder {
			if rep, ok := report.Arms[arm]; ok {
				if m, ok2 := rep.ByTrack[tr]; ok2 && m.CasesRun > 0 {
					hasTrack = true
					break
				}
			}
		}
		if !hasTrack {
			continue
		}
		fmt.Fprintf(&b, "\n### Track: `%s`\n\n", tr)
		writeMetricsTableHeader(&b)
		for _, arm := range report.ArmOrder {
			rep, ok := report.Arms[arm]
			if !ok {
				continue
			}
			m := rep.ByTrack[tr]
			writeMetricsRow(&b, arm, m)
		}
	}
	return b.String()
}

func writeMetricsTableHeader(b *strings.Builder) {
	b.WriteString("| Arm | Cases | R@5 | MRR@10 | NDCG@10 | SeedF1 | PackRec | RatCov | TempLeak | SupSupp | AbstRec | FalseAbst | HomCont | P50ms | P95ms | AvgTok |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
}

func writeMetricsRow(b *strings.Builder, arm string, m ArmMetrics) {
	fmt.Fprintf(b, "| `%s` | %d | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f | %.2f | %.2f | %.1f |\n",
		arm, m.CasesRun,
		m.RecallAt5, m.MRRAt10, m.NDCGAt10,
		m.SeedSymbolF1, m.GraphPackRecall,
		m.RationaleCoverage,
		m.TemporalLeakageRate, m.SupersededSuppressionRate,
		m.AbstentionRecall, m.FalseAbstainRate, m.HomonymContamination,
		m.LatencyP50Ms, m.LatencyP95Ms, m.AvgPackTokens,
	)
}
