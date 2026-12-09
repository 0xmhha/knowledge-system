package ckvgolden

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

const (
	scaleDims        = 512
	scaleNumClusters = 32
	scaleStage1Limit = 64
	scaleTopK        = 10
	scaleBatchSize   = 2500
)

type scaleQueryEmbedder struct {
	dims    int
	queries map[string][]float32
}

func (e *scaleQueryEmbedder) ModelName() string { return "scale-bench-512" }
func (e *scaleQueryEmbedder) Dims() int         { return e.dims }

func (e *scaleQueryEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v, ok := e.queries[text]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("scaleQueryEmbedder: unknown query %q", text)
}

func (e *scaleQueryEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, err := e.Embed(ctx, t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

type scaleChunkRecord struct {
	chunk model.VectorChunk
}

type tierStats struct {
	label          string
	sourceKinds    []string
	activeCount    int
	ratioPct       float64
	p50Ms          float64
	p95Ms          float64
	avgRecallAt10  float64
	incompleteErrs int
}

// scale10KP50LimitMs returns the 10K unfiltered p50 latency budget.
// Local/dedicated runs enforce the strict 15ms SLA; shared CI runners running
// full `go test ./...` concurrently allow 60ms to avoid OS scheduler preemption
// flakes while still catching real algorithmic regressions (override with
// CKV_STRICT_LATENCY=1).
func scale10KP50LimitMs() float64 {
	if os.Getenv("CI") != "" && os.Getenv("CKV_STRICT_LATENCY") != "1" {
		return 60.0
	}
	return 15.0
}

func TestScaleQuantizationPareto_10K(t *testing.T) {
	runScaleQuantizationPareto(t, 10_000, !raceDetectorEnabled)
}

func TestScaleQuantizationPareto_50K(t *testing.T) {
	if os.Getenv("CKV_SCALE_50K") != "1" {
		t.Skip("set CKV_SCALE_50K=1 to run 50K scale & quantization Pareto stress test")
	}
	runScaleQuantizationPareto(t, 50_000, false)
}

func runScaleQuantizationPareto(t *testing.T, totalChunks int, enforce10KBudget bool) {
	t.Helper()
	ctx := context.Background()

	rng := rand.New(rand.NewSource(20261208))
	centroids := make([][]float32, scaleNumClusters)
	for c := 0; c < scaleNumClusters; c++ {
		centroids[c] = generateUnitGaussianVec(rng, scaleDims)
	}

	records := make([]scaleChunkRecord, totalChunks)
	kindCounts := map[string]int{}
	for i := 0; i < totalChunks; i++ {
		kind := assignScaleSourceKind(i)
		kindIdx := kindCounts[kind]
		kindCounts[kind] = kindIdx + 1

		// Spread every source_kind round-robin across all clusters.
		clusterID := kindIdx % scaleNumClusters
		centroid := centroids[clusterID]
		noiseWeight := 0.35 + 0.25*float64(i%7)/6.0
		vec := generateClusteredVec(rng, centroid, 0.85, noiseWeight)
		qInt8, qScale := vector.QuantizeInt8(vec)

		records[i] = scaleChunkRecord{
			chunk: model.VectorChunk{
				ChunkID:       fmt.Sprintf("scale:%06d", i),
				SourceKind:    kind,
				Language:      "go",
				Title:         fmt.Sprintf("ScaleChunk %06d %s", i, kind),
				BodyText:      fmt.Sprintf("scale benchmark chunk %d kind %s cluster %d", i, kind, clusterID),
				Verified:      i%2 == 0,
				CreatedAt:     1700000000 + int64(i),
				EmbedModel:    "scale-bench-512",
				Dims:          scaleDims,
				VecF32:        vec,
				VecInt8:       qInt8,
				VecScale:      qScale,
				SearchTokens:  fmt.Sprintf("scale benchmark chunk %d %s", i, kind),
				SourcePath:    fmt.Sprintf("pkg/mod%02d/file%03d.go", i%20, i%200),
				ValidFrom:     1700000000,
				RecordedAt:    1700000000,
				AuthorType:    "deterministic",
				DriftStatus:   "fresh",
				RationaleSlot: kind,
			},
		}
	}

	// Prepare query suite (30 queries distributed across clusters).
	const numUnfilteredQueries = 30
	const numTierQueries = 15
	queryVecs := make(map[string][]float32, numUnfilteredQueries)
	queryNames := make([]string, numUnfilteredQueries)
	for q := 0; q < numUnfilteredQueries; q++ {
		name := fmt.Sprintf("scale_query_%02d", q)
		queryNames[q] = name
		queryVecs[name] = generateClusteredVec(rng, centroids[q%scaleNumClusters], 0.88, 0.30)
	}

	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	seedStart := time.Now()
	if err := bulkSeedVectorChunks(store, records); err != nil {
		t.Fatalf("bulkSeedVectorChunks(%d): %v", totalChunks, err)
	}
	seedElapsed := time.Since(seedStart)

	embedder := &scaleQueryEmbedder{dims: scaleDims, queries: queryVecs}
	br := vector.NewBridge(store, embedder)

	// Measure cold slab load + first query.
	coldStart := time.Now()
	coldHits, err := br.SearchVectorKNN(ctx, queryNames[0], vector.SearchOptions{
		TopK:        scaleTopK,
		Stage1Limit: scaleStage1Limit,
	})
	coldElapsed := time.Since(coldStart)
	if err != nil {
		t.Fatalf("cold SearchVectorKNN: %v", err)
	}
	if len(coldHits) != scaleTopK {
		t.Fatalf("cold SearchVectorKNN hits = %d, want %d", len(coldHits), scaleTopK)
	}

	// Measure unfiltered Stage-1 INT8 (top-64) + Stage-2 FP32 rescore across 30 queries.
	unfilteredStats := measureTier(t, ctx, br, records, queryNames, queryVecs, "unfiltered (100%)", nil, totalChunks)
	if unfilteredStats.incompleteErrs != 0 {
		t.Fatalf("unfiltered SearchIncomplete/error count = %d, want 0", unfilteredStats.incompleteErrs)
	}
	if unfilteredStats.avgRecallAt10 < 0.98 {
		t.Fatalf("unfiltered Recall@10 = %.4f, want >= 0.98", unfilteredStats.avgRecallAt10)
	}
	p50LimitMs := scale10KP50LimitMs()
	if enforce10KBudget && unfilteredStats.p50Ms > p50LimitMs {
		t.Fatalf("10K p50 latency = %.3f ms, want <= %.1f ms", unfilteredStats.p50Ms, p50LimitMs)
	}

	// Filter selectivity stress across 0.5%, 5%, and 50% active source_kind ratios.
	tiers := []struct {
		label string
		kind  string
	}{
		{label: "filter 0.5% (incident)", kind: "incident"},
		{label: "filter 5.0% (adr)", kind: "adr"},
		{label: "filter 50.0% (code)", kind: "code"},
	}

	cliffMultiplier := 2.0
	if os.Getenv("CI") != "" && os.Getenv("CKV_STRICT_LATENCY") != "1" {
		cliffMultiplier = 2.5
	}

	tierResults := make([]tierStats, 0, len(tiers))
	for _, tier := range tiers {
		st := measureTier(t, ctx, br, records, queryNames[:numTierQueries], queryVecs, tier.label, []string{tier.kind}, kindCounts[tier.kind])
		if st.incompleteErrs != 0 {
			t.Fatalf("%s incomplete/error count = %d, want 0", tier.label, st.incompleteErrs)
		}
		if st.avgRecallAt10 < 0.98 {
			t.Fatalf("%s Recall@10 = %.4f, want >= 0.98", tier.label, st.avgRecallAt10)
		}
		cliffLimit := math.Max(p50LimitMs, unfilteredStats.p50Ms*cliffMultiplier)
		if st.p50Ms > cliffLimit {
			t.Fatalf("%s p50 latency = %.3f ms exceeded N+1 cliff guard (%.3f ms)", tier.label, st.p50Ms, cliffLimit)
		}
		tierResults = append(tierResults, st)
	}

	// Verify SearchHybrid also operates cleanly across all 3 selectivity tiers without errors.
	for _, tier := range tiers {
		hRes, err := br.SearchHybrid(ctx, queryNames[0], vector.HybridSearchOptions{
			TopK:        scaleTopK,
			SourceKinds: []string{tier.kind},
		})
		if err != nil {
			t.Fatalf("SearchHybrid(%s): %v", tier.label, err)
		}
		if len(hRes.Hits) == 0 {
			t.Fatalf("SearchHybrid(%s) returned 0 hits", tier.label)
		}
		for _, h := range hRes.Hits {
			if h.Chunk.SourceKind != tier.kind {
				t.Fatalf("SearchHybrid(%s) leaked source_kind %q", tier.label, h.Chunk.SourceKind)
			}
		}
	}

	// Memory & storage footprint verification.
	const int8BytesPerVec = scaleDims + 4 // 512 int8 + 4B float32 VecScale = 516 B/vec
	const fp32_1024Bytes = 1024 * 4       // 4096 B/vec
	const fp32_2560Bytes = 2560 * 4       // 10240 B/vec
	redVs1024 := float64(fp32_1024Bytes) / float64(int8BytesPerVec)
	redVs2560 := float64(fp32_2560Bytes) / float64(int8BytesPerVec)
	if int8BytesPerVec != 516 || redVs1024 < 7.9 || redVs2560 < 19.8 {
		t.Fatalf("unexpected footprint metrics: int8=%d red1024=%.2fx red2560=%.2fx", int8BytesPerVec, redVs1024, redVs2560)
	}

	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat dbPath: %v", err)
	}
	slabMemMB := float64(int64(totalChunks)*int8BytesPerVec) / (1024.0 * 1024.0)
	fp1024MemMB := float64(int64(totalChunks)*fp32_1024Bytes) / (1024.0 * 1024.0)
	fp2560MemMB := float64(int64(totalChunks)*fp32_2560Bytes) / (1024.0 * 1024.0)
	dbSizeMB := float64(dbInfo.Size()) / (1024.0 * 1024.0)

	var md strings.Builder
	fmt.Fprintf(&md, "\n### Scenario S7 — %dK Scale, Quantization & Selectivity Pareto Report\n\n", totalChunks/1000)
	fmt.Fprintf(&md, "- Corpus: **%d chunks** (`dims=%d`, `clusters=%d`, `Stage1Limit=%d`, `TopK=%d`)\n",
		totalChunks, scaleDims, scaleNumClusters, scaleStage1Limit, scaleTopK)
	fmt.Fprintf(&md, "- Seed time: **%s** | Cold slab load + query: **%.2f ms** | SQLite DB size: **%.2f MiB**\n\n",
		seedElapsed.Round(time.Millisecond), float64(coldElapsed.Microseconds())/1000.0, dbSizeMB)

	md.WriteString("| Tier | Active Rows | Selectivity | p50 (ms) | p95 (ms) | Recall@10 vs FP32 | Incomplete/Errors |\n")
	md.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	allStats := append([]tierStats{unfilteredStats}, tierResults...)
	for _, st := range allStats {
		fmt.Fprintf(&md, "| %s | %d | %.1f%% | %.3f | %.3f | %.4f | %d |\n",
			st.label, st.activeCount, st.ratioPct, st.p50Ms, st.p95Ms, st.avgRecallAt10, st.incompleteErrs)
	}

	md.WriteString("\n| Vector Representation | Bytes / Vec | Total Vector RAM | Reduction vs FP32-1024d | Reduction vs FP32-2560d |\n")
	md.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	fmt.Fprintf(&md, "| INT8 512d Slab (+4B scale) | %d B | %.2f MiB | %.2fx (~8x) | %.2fx (~20x) |\n",
		int8BytesPerVec, slabMemMB, redVs1024, redVs2560)
	fmt.Fprintf(&md, "| FP32 1024d Baseline | %d B | %.2f MiB | 1.00x | %.2fx |\n",
		fp32_1024Bytes, fp1024MemMB, float64(fp32_2560Bytes)/float64(fp32_1024Bytes))
	fmt.Fprintf(&md, "| FP32 2560d Baseline | %d B | %.2f MiB | %.2fx | 1.00x |\n",
		fp32_2560Bytes, fp2560MemMB, float64(fp32_1024Bytes)/float64(fp32_2560Bytes))

	t.Logf("%s", md.String())
}

func TestScaleCache_ZeroHTTPHits(t *testing.T) {
	const modelName = "qwen3-embedding:0.6b"
	const fakeDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const repeatHits = 50

	var tagsCalls atomic.Int32
	var embedCalls atomic.Int32
	var mu sync.Mutex
	var embedInputs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			tagsCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": modelName, "digest": fakeDigest},
				},
			})
		case "/api/embed":
			embedCalls.Add(1)
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			embedInputs = append(embedInputs, req.Input...)
			mu.Unlock()

			embeddings := make([][]float32, len(req.Input))
			for i, txt := range req.Input {
				vec := make([]float32, 1024)
				for j := range vec {
					vec[j] = float32(((len(txt)+i+1)*(j+5))%23 + 1)
				}
				embeddings[i] = vec
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":      modelName,
				"embeddings": embeddings,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter, err := vector.NewOllamaEmbedderAdapter(vector.OllamaOptions{
		Endpoint:  srv.URL,
		ModelName: modelName,
		TargetDim: 512,
		CacheSize: 2048,
		VerifyTTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewOllamaEmbedderAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	ctx := context.Background()
	const query = "verify zero HTTP round-trips on repeated LRU cache hits"

	tagsAfterInit := tagsCalls.Load()
	embedAfterInit := embedCalls.Load()

	// 1. Cold miss: 1 /api/embed call.
	firstVec, err := adapter.EmbedQuery(ctx, query)
	if err != nil {
		t.Fatalf("EmbedQuery miss: %v", err)
	}
	if len(firstVec) != 512 {
		t.Fatalf("firstVec dim = %d, want 512", len(firstVec))
	}

	tagsAfterMiss := tagsCalls.Load()
	embedAfterMiss := embedCalls.Load()
	if got := embedAfterMiss - embedAfterInit; got != 1 {
		t.Fatalf("post-init /api/embed count on initial miss = %d, want 1", got)
	}

	// 2. Repeat 50 times: ZERO /api/tags and ZERO /api/embed HTTP round-trips.
	for i := 0; i < repeatHits; i++ {
		hitVec, err := adapter.EmbedQuery(ctx, query)
		if err != nil {
			t.Fatalf("EmbedQuery hit #%d: %v", i+1, err)
		}
		if !slices.Equal(hitVec, firstVec) {
			t.Fatalf("cache hit #%d returned mismatched vector", i+1)
		}
	}

	tagsOnHits := tagsCalls.Load() - tagsAfterMiss
	embedOnHits := embedCalls.Load() - embedAfterMiss
	totalEmbedPostInit := embedCalls.Load() - embedAfterInit

	if tagsOnHits > 1 || tagsOnHits != 0 {
		t.Fatalf("expected 0 (<= 1) /api/tags HTTP calls on 50 cache hits, got %d", tagsOnHits)
	}
	if totalEmbedPostInit != 1 {
		t.Fatalf("expected /api/embed count == 1 across 1 miss + %d hits, got %d", repeatHits, totalEmbedPostInit)
	}
	if embedOnHits != 0 {
		t.Fatalf("expected 0 /api/embed calls during %d cache hits, got %d", repeatHits, embedOnHits)
	}

	hits, miss, size := adapter.CacheStats()
	if hits != repeatHits || miss != 1 || size != 1 {
		t.Fatalf("CacheStats = (hits=%d, miss=%d, size=%d), want (%d, 1, 1)", hits, miss, size, repeatHits)
	}
	mu.Lock()
	recordedInputs := len(embedInputs)
	mu.Unlock()
	if recordedInputs != 2 {
		t.Fatalf("expected 2 total /api/embed inputs (1 Open probe + 1 cache miss), got %d", recordedInputs)
	}

	t.Logf("\n### Scenario S7 — LRU Cache Zero-HTTP-Hit Report\n\n"+
		"| Metric | Measured |\n"+
		"| --- | ---: |\n"+
		"| Init `/api/tags` calls | %d |\n"+
		"| Init `/api/embed` calls | %d |\n"+
		"| Cache Miss `/api/embed` calls (1st query) | %d |\n"+
		"| Cache Hit `/api/tags` calls (%d repeats) | %d |\n"+
		"| Cache Hit `/api/embed` calls (%d repeats) | %d |\n"+
		"| Total Post-Init `/api/embed` calls | %d |\n"+
		"| LRU Stats (hits / miss / entries) | %d / %d / %d |\n",
		tagsAfterInit, embedAfterInit,
		embedAfterMiss-embedAfterInit,
		repeatHits, tagsOnHits,
		repeatHits, embedOnHits,
		totalEmbedPostInit,
		hits, miss, size,
	)
}

func measureTier(
	t *testing.T,
	ctx context.Context,
	br *vector.Bridge,
	records []scaleChunkRecord,
	queryNames []string,
	queryVecs map[string][]float32,
	label string,
	sourceKinds []string,
	activeCount int,
) tierStats {
	t.Helper()

	latenciesMs := make([]float64, 0, len(queryNames))
	var recallSum float64
	var incompleteErrs int

	var kindSet map[string]struct{}
	if len(sourceKinds) > 0 {
		kindSet = make(map[string]struct{}, len(sourceKinds))
		for _, k := range sourceKinds {
			kindSet[k] = struct{}{}
		}
	}

	for _, qName := range queryNames {
		qVec := queryVecs[qName]

		start := time.Now()
		hits, err := br.SearchVectorKNN(ctx, qName, vector.SearchOptions{
			TopK:        scaleTopK,
			Stage1Limit: scaleStage1Limit,
			SourceKinds: sourceKinds,
		})
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		latenciesMs = append(latenciesMs, elapsedMs)

		if err != nil {
			incompleteErrs++
			continue
		}
		if len(hits) != scaleTopK {
			t.Fatalf("%s query %s returned %d hits, want %d", label, qName, len(hits), scaleTopK)
		}
		if kindSet != nil {
			for _, h := range hits {
				if _, ok := kindSet[h.Chunk.SourceKind]; !ok {
					t.Fatalf("%s query %s leaked source_kind %q", label, qName, h.Chunk.SourceKind)
				}
			}
		}

		oracleTop := bruteForceFP32TopK(records, qVec, kindSet, scaleTopK)
		recallSum += recallAtK(hits, oracleTop, scaleTopK)
	}

	sort.Float64s(latenciesMs)
	return tierStats{
		label:          label,
		sourceKinds:    sourceKinds,
		activeCount:    activeCount,
		ratioPct:       100.0 * float64(activeCount) / float64(len(records)),
		p50Ms:          percentileSorted(latenciesMs, 0.50),
		p95Ms:          percentileSorted(latenciesMs, 0.95),
		avgRecallAt10:  recallSum / float64(len(queryNames)),
		incompleteErrs: incompleteErrs,
	}
}

func bruteForceFP32TopK(records []scaleChunkRecord, qVec []float32, kindSet map[string]struct{}, k int) map[string]struct{} {
	type cand struct {
		id       string
		score    float64
		verified bool
	}
	top := make([]cand, 0, k+1)
	for i := range records {
		ch := &records[i].chunk
		if kindSet != nil {
			if _, ok := kindSet[ch.SourceKind]; !ok {
				continue
			}
		}
		s := float64(vector.CosineSimilarity(qVec, ch.VecF32))
		c := cand{id: ch.ChunkID, score: s, verified: ch.Verified}
		if len(top) < k {
			top = append(top, c)
			sort.Slice(top, func(a, b int) bool {
				if top[a].score != top[b].score {
					return top[a].score > top[b].score
				}
				if top[a].verified != top[b].verified {
					return top[a].verified
				}
				return top[a].id < top[b].id
			})
			continue
		}
		last := top[k-1]
		better := c.score > last.score ||
			(c.score == last.score && c.verified && !last.verified) ||
			(c.score == last.score && c.verified == last.verified && c.id < last.id)
		if !better {
			continue
		}
		top[k-1] = c
		sort.Slice(top, func(a, b int) bool {
			if top[a].score != top[b].score {
				return top[a].score > top[b].score
			}
			if top[a].verified != top[b].verified {
				return top[a].verified
			}
			return top[a].id < top[b].id
		})
	}
	out := make(map[string]struct{}, len(top))
	for _, c := range top {
		out[c.id] = struct{}{}
	}
	return out
}

func recallAtK(hits []vector.VectorHit, oracle map[string]struct{}, k int) float64 {
	if k <= 0 || len(oracle) == 0 {
		return 0
	}
	matched := 0
	limit := k
	if len(hits) < limit {
		limit = len(hits)
	}
	for i := 0; i < limit; i++ {
		if _, ok := oracle[hits[i].Chunk.ChunkID]; ok {
			matched++
		}
	}
	return float64(matched) / float64(k)
}

func percentileSorted(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func assignScaleSourceKind(i int) string {
	slot := i % 200
	switch {
	case slot == 0:
		return "incident" // 0.5%
	case slot <= 10:
		return "adr" // 5.0%
	case slot <= 110:
		return "code" // 50.0%
	default:
		return "commit" // 44.5%
	}
}

func generateUnitGaussianVec(rng *rand.Rand, dims int) []float32 {
	v := make([]float32, dims)
	var sumSq float64
	for i := 0; i < dims; i++ {
		x := rng.NormFloat64()
		v[i] = float32(x)
		sumSq += x * x
	}
	normalizeVec(v, sumSq)
	return v
}

func generateClusteredVec(rng *rand.Rand, centroid []float32, signalWeight, noiseWeight float64) []float32 {
	dims := len(centroid)
	noise := generateUnitGaussianVec(rng, dims)
	v := make([]float32, dims)
	var sumSq float64
	for i := 0; i < dims; i++ {
		val := signalWeight*float64(centroid[i]) + noiseWeight*float64(noise[i])
		v[i] = float32(val)
		sumSq += val * val
	}
	normalizeVec(v, sumSq)
	return v
}

func normalizeVec(v []float32, sumSq float64) {
	if sumSq <= 0 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sumSq))
	for i := range v {
		v[i] *= inv
	}
}

func bulkSeedVectorChunks(store *sqlite.Store, records []scaleChunkRecord) error {
	db := store.DB()
	for start := 0; start < len(records); start += scaleBatchSize {
		end := start + scaleBatchSize
		if end > len(records) {
			end = len(records)
		}
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin batch %d: %w", start, err)
		}
		chunkStmt, err := tx.Prepare(`INSERT INTO vector_chunks (
			chunk_id, source_kind, language, title, body_text, verified, created_at,
			embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
			commit_sha, pr_number, valid_from, valid_until, superseded_by, recorded_at,
			author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("prepare chunk insert: %w", err)
		}
		ftsStmt, err := tx.Prepare(`INSERT INTO vector_chunks_fts (
			chunk_id, source_kind, title, context_prefix, search_tokens
		) VALUES (?,?,?,?,?)`)
		if err != nil {
			_ = chunkStmt.Close()
			_ = tx.Rollback()
			return fmt.Errorf("prepare fts insert: %w", err)
		}

		for i := start; i < end; i++ {
			ch := &records[i].chunk
			verified := 0
			if ch.Verified {
				verified = 1
			}
			vecF32Blob := vector.EncodeFloat32s(ch.VecF32)
			vecInt8Blob := vector.EncodeInt8s(ch.VecInt8)
			if _, err := chunkStmt.Exec(
				ch.ChunkID, ch.SourceKind, ch.Language, ch.Title, ch.BodyText,
				verified, ch.CreatedAt, ch.EmbedModel, ch.Dims, vecF32Blob,
				ch.ContextPrefix, ch.SearchTokens, ch.SourcePath,
				ch.CommitSHA, nil, ch.ValidFrom, nil, nil, ch.RecordedAt,
				ch.AuthorType, ch.RationaleSlot, ch.LinkedCodeHash, ch.DriftStatus,
				vecInt8Blob, float64(ch.VecScale),
			); err != nil {
				_ = ftsStmt.Close()
				_ = chunkStmt.Close()
				_ = tx.Rollback()
				return fmt.Errorf("insert chunk %q: %w", ch.ChunkID, err)
			}
			if _, err := ftsStmt.Exec(ch.ChunkID, ch.SourceKind, ch.Title, ch.ContextPrefix, ch.SearchTokens); err != nil {
				_ = ftsStmt.Close()
				_ = chunkStmt.Close()
				_ = tx.Rollback()
				return fmt.Errorf("insert fts %q: %w", ch.ChunkID, err)
			}
		}

		if err := ftsStmt.Close(); err != nil {
			_ = chunkStmt.Close()
			_ = tx.Rollback()
			return err
		}
		if err := chunkStmt.Close(); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit batch %d: %w", start, err)
		}
	}
	return nil
}
