package vector_test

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func openTestBridge(t *testing.T) (*sqlite.Store, *vector.Bridge) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}
	return st, vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
}

func TestEncodeDecodeFloat32sAndCosineSimilarity(t *testing.T) {
	orig := []float32{0.0, 0.25, -0.75, 1.5, float32(math.Pi)}
	encoded := vector.EncodeFloat32s(orig)
	if len(encoded) != len(orig)*4 {
		t.Fatalf("EncodeFloat32s len = %d, want %d", len(encoded), len(orig)*4)
	}
	decoded := vector.DecodeFloat32s(encoded)
	if len(decoded) != len(orig) {
		t.Fatalf("DecodeFloat32s len = %d, want %d", len(decoded), len(orig))
	}
	for i := range orig {
		if decoded[i] != orig[i] {
			t.Fatalf("decoded[%d] = %v, want %v", i, decoded[i], orig[i])
		}
	}

	if got := vector.DecodeFloat32s(vector.EncodeFloat32s(nil)); len(got) != 0 {
		t.Fatalf("expected empty decode for nil, got %v", got)
	}

	if sim := vector.CosineSimilarity([]float32{1, 0}, []float32{1, 0}); math.Abs(float64(sim-1.0)) > 1e-6 {
		t.Fatalf("identical cosine = %f, want 1.0", sim)
	}
	if sim := vector.CosineSimilarity([]float32{1, 0}, []float32{0, 1}); math.Abs(float64(sim)) > 1e-6 {
		t.Fatalf("orthogonal cosine = %f, want 0.0", sim)
	}
	if sim := vector.CosineSimilarity([]float32{1, 0}, []float32{-1, 0}); math.Abs(float64(sim+1.0)) > 1e-6 {
		t.Fatalf("opposite cosine = %f, want -1.0", sim)
	}
	if sim := vector.CosineSimilarity([]float32{1}, []float32{1, 2}); sim != 0 {
		t.Fatalf("mismatched dims cosine = %f, want 0", sim)
	}
	if sim := vector.CosineSimilarity([]float32{0, 0}, []float32{1, 2}); sim != 0 {
		t.Fatalf("zero vector cosine = %f, want 0", sim)
	}
}

func TestBridge_IndexAndGetConstraintsForSymbols(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	reorgSym := "go:eval/golden/fixtures/go/pkg/secrat:(*TxPool).ReorgReset"

	// Insert multiple chunks with different verification & roles to test ordering:
	// verified DESC, role priority (constrains > motivates > changes > defines), weight DESC.
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:txpool:defines",
		SourceKind: "doc",
		Language:   "go",
		Title:      "TxPool ReorgReset Overview",
		BodyText:   "ReorgReset handles chain reorganizations.",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{SymbolID: reorgSym, Role: "defines", Weight: 1.0, Provenance: "deterministic"},
	}); err != nil {
		t.Fatalf("IndexChunk defines: %v", err)
	}

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "pr:#74",
		SourceKind: "pr",
		Language:   "go",
		Title:      "Preserve nonce ordering under reorg",
		BodyText:   "PR #74 preserves deterministic nonce ordering before promoting queued txs.",
		Verified:   false,
	}, []model.ChunkSymbolLink{
		{SymbolID: reorgSym, Role: "changes", Weight: 0.9, Provenance: "git_hunk"},
	}); err != nil {
		t.Fatalf("IndexChunk pr#74: %v", err)
	}

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "domain:#132",
		SourceKind: "invariant",
		Language:   "go",
		Title:      "Domain Constraint #132",
		BodyText:   "tipCache MUST be preserved across normal re-injections during reorg; NEVER delete tipCache unconditionally.",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{SymbolID: reorgSym, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("IndexChunk domain:#132: %v", err)
	}

	// Also insert a 'tests' link that should NOT be returned by GetConstraintsForSymbols.
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "test:reorg",
		SourceKind: "code",
		Language:   "go",
		Title:      "TestReorgReset",
		BodyText:   "Tests ReorgReset",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{SymbolID: reorgSym, Role: "tests", Weight: 1.0, Provenance: "deterministic"},
	}); err != nil {
		t.Fatalf("IndexChunk test: %v", err)
	}

	got, err := br.GetConstraintsForSymbols([]string{reorgSym})
	if err != nil {
		t.Fatalf("GetConstraintsForSymbols: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(GetConstraintsForSymbols) = %d, want 3 (got %+v)", len(got), got)
	}
	if got[0].Chunk.ChunkID != "domain:#132" || got[0].Link.Role != "constrains" || !got[0].Chunk.Verified {
		t.Fatalf("top rationale = (%s, %s, verified=%v), want (domain:#132, constrains, true)",
			got[0].Chunk.ChunkID, got[0].Link.Role, got[0].Chunk.Verified)
	}
	if got[1].Chunk.ChunkID != "doc:txpool:defines" || got[1].Link.Role != "defines" {
		t.Fatalf("second rationale = (%s, %s), want (doc:txpool:defines, defines)", got[1].Chunk.ChunkID, got[1].Link.Role)
	}
	if got[2].Chunk.ChunkID != "pr:#74" || got[2].Link.Role != "changes" {
		t.Fatalf("third rationale = (%s, %s), want (pr:#74, changes)", got[2].Chunk.ChunkID, got[2].Link.Role)
	}
}

func TestExtractDocConstraintsFromSource_TxPoolFixture(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	fixtureRel := filepath.Join("eval", "golden", "fixtures", "go", "pkg", "secrat", "txpool.go")
	fixturePath := filepath.Join("..", "..", "..", fixtureRel)
	content, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}

	txPoolSym := model.Symbol{
		SymPK:         101,
		SymbolID:      "go:github.com/0xmhha/knowledge-system/eval/golden/fixtures/go/pkg/secrat:TxPool",
		Language:      "go",
		Kind:          "type",
		Name:          "TxPool",
		QualifiedName: "secrat.TxPool",
		StartLine:     9,
		EndLine:       11,
		Layer:         model.LayerProduction,
	}
	reorgSym := model.Symbol{
		SymPK:         102,
		SymbolID:      "go:github.com/0xmhha/knowledge-system/eval/golden/fixtures/go/pkg/secrat:(*TxPool).ReorgReset",
		Language:      "go",
		Kind:          "callable",
		Name:          "ReorgReset",
		QualifiedName: "secrat.(*TxPool).ReorgReset",
		StartLine:     32,
		EndLine:       40,
		Layer:         model.LayerProduction,
	}

	chunks, links := vector.ExtractDocConstraintsFromSource(fixtureRel, content, []model.Symbol{txPoolSym, reorgSym})
	if len(chunks) == 0 {
		t.Fatalf("expected extracted constraint chunks from txpool.go, got 0")
	}

	var found132 *model.VectorChunk
	for i := range chunks {
		if chunks[i].ChunkID == "domain:#132" {
			found132 = &chunks[i]
			break
		}
	}
	if found132 == nil {
		t.Fatalf("expected domain:#132 chunk, got %+v", chunks)
	}
	if !found132.Verified || found132.SourceKind != "invariant" {
		t.Fatalf("domain:#132 metadata = (verified=%v, kind=%s), want (true, invariant)", found132.Verified, found132.SourceKind)
	}
	if !strings.Contains(found132.BodyText, "NEVER delete") || !strings.Contains(found132.BodyText, "tipCache") {
		t.Fatalf("unexpected domain:#132 body text: %q", found132.BodyText)
	}

	// Index extracted chunk & links into SQLite bridge and verify reverse Graph->Vector lookup.
	for _, ch := range chunks {
		var chLinks []model.ChunkSymbolLink
		for _, l := range links {
			if l.ChunkID == ch.ChunkID {
				chLinks = append(chLinks, l)
			}
		}
		if err := br.IndexChunk(ctx, ch, chLinks); err != nil {
			t.Fatalf("IndexChunk(%s): %v", ch.ChunkID, err)
		}
	}

	rationales, err := br.GetConstraintsForSymbols([]string{reorgSym.SymbolID})
	if err != nil {
		t.Fatalf("GetConstraintsForSymbols: %v", err)
	}
	if len(rationales) != 1 || rationales[0].Chunk.ChunkID != "domain:#132" {
		t.Fatalf("expected [domain:#132] for ReorgReset, got %+v", rationales)
	}
}

func TestSearchVectorKNN_KoreanSymptomAndFilters(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	symTip := "go:pkg/secrat:(*TxPool).ReorgReset"
	symLock := "go:pkg/concur:(*Ledger).Transfer"
	symAuth := "go:pkg/auth:TokenManager.Verify"

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "adr:reorg-tipcache",
		SourceKind: "invariant",
		Language:   "go",
		Title:      "체인 재구성(reorg) 시 트랜잭션 팁 캐시(tipCache) 보존 규칙",
		BodyText:   "재구성 과정에서 tipCache를 무조건 삭제하면 O(N) 재계산 병목이 발생하므로 baseFeeChanged가 true일 때만 무효화한다.",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{SymbolID: symTip, Role: "constrains", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk 1: %v", err)
	}

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:deadlock",
		SourceKind: "doc",
		Language:   "go",
		Title:      "계좌 간 이체 시 뮤텍스 데드락 방지",
		BodyText:   "두 계좌의 락을 획득할 때 항상 계좌 ID 오름차순으로 Lock을 잡아야 교착 상태(deadlock)를 예방할 수 있다.",
		Verified:   false,
	}, []model.ChunkSymbolLink{
		{SymbolID: symLock, Role: "describes", Weight: 0.9},
	}); err != nil {
		t.Fatalf("IndexChunk 2: %v", err)
	}

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:jwt-verify",
		SourceKind: "doc",
		Language:   "go",
		Title:      "JWT 서명 검증 만료 처리",
		BodyText:   "Verify validates token signature and expiration timestamp.",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{SymbolID: symAuth, Role: "defines", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk 3: %v", err)
	}

	// Korean symptom query: should rank reorg tipCache invariant #1 and expand LinkedSymbolIDs.
	hits, err := br.SearchVectorKNN(ctx, "체인 재구성할 때 팁 캐시 삭제 문제", vector.SearchOptions{TopK: 3})
	if err != nil {
		t.Fatalf("SearchVectorKNN: %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("expected non-empty KNN hits for Korean query")
	}
	if hits[0].Chunk.ChunkID != "adr:reorg-tipcache" {
		t.Fatalf("top hit = %q (score=%.4f), want adr:reorg-tipcache", hits[0].Chunk.ChunkID, hits[0].Score)
	}
	if len(hits[0].LinkedSymbolIDs) != 1 || hits[0].LinkedSymbolIDs[0] != symTip {
		t.Fatalf("expected LinkedSymbolIDs=[%s], got %v", symTip, hits[0].LinkedSymbolIDs)
	}

	// VerifiedOnly + SourceKinds filter.
	filtered, err := br.SearchVectorKNN(ctx, "데드락 뮤텍스 락", vector.SearchOptions{
		TopK:         5,
		VerifiedOnly: true,
		SourceKinds:  []string{"doc"},
	})
	if err != nil {
		t.Fatalf("SearchVectorKNN filtered: %v", err)
	}
	for _, h := range filtered {
		if !h.Chunk.Verified || h.Chunk.SourceKind != "doc" {
			t.Fatalf("filter violated by hit %+v", h.Chunk)
		}
		if h.Chunk.ChunkID == "doc:deadlock" {
			t.Fatalf("unverified doc:deadlock must be excluded by VerifiedOnly=true")
		}
	}
}

func TestFuseHybridContinuousAlpha_ExactVsNLAndDiversityCap(t *testing.T) {
	lexical := map[string]float64{
		"sym:exact":   10.0,
		"sym:nl":      1.0,
		"sym:fileA_1": 9.0,
		"sym:fileA_2": 8.0,
		"sym:fileA_3": 7.0,
		"sym:fileA_4": 6.0,
	}
	vec := map[string]float64{
		"sym:exact":   0.1,
		"sym:nl":      0.95,
		"sym:fileA_1": 0.2,
		"sym:fileA_2": 0.2,
		"sym:fileA_3": 0.2,
		"sym:fileA_4": 0.2,
	}
	graph := map[string]float64{
		"sym:exact": 0.5,
		"sym:nl":    0.5,
	}

	exactRanked := vector.FuseHybridContinuousAlpha(lexical, vec, graph, "exact")
	if len(exactRanked) < 2 {
		t.Fatalf("expected fused candidates, got %d", len(exactRanked))
	}
	if math.Abs(exactRanked[0].Alpha-0.85) > 1e-9 {
		t.Fatalf("exact query Alpha = %.2f, want 0.85", exactRanked[0].Alpha)
	}
	if exactRanked[0].ID != "sym:exact" {
		t.Fatalf("expected sym:exact first for exact query, got %s", exactRanked[0].ID)
	}

	// For Korean/NL symptom query (alpha=0.30), sym:nl (high vector) must beat sym:exact (high lexical)
	// when comparing those two candidates directly.
	nlRanked := vector.FuseHybridContinuousAlpha(
		map[string]float64{"sym:exact": 10.0, "sym:nl": 1.0},
		map[string]float64{"sym:exact": 0.1, "sym:nl": 0.95},
		map[string]float64{"sym:exact": 0.5, "sym:nl": 0.5},
		"korean",
	)
	if math.Abs(nlRanked[0].Alpha-0.30) > 1e-9 {
		t.Fatalf("korean query Alpha = %.2f, want 0.30", nlRanked[0].Alpha)
	}
	if nlRanked[0].ID != "sym:nl" {
		t.Fatalf("expected sym:nl first for Korean NL query, got %s (scores: %+v)", nlRanked[0].ID, nlRanked)
	}

	// Test per-file diversity cap (MaxPerFile=2) and verified boost.
	meta := map[string]vector.CandidateMeta{
		"sym:fileA_1": {FilePath: "pkg/a.go", Provenance: model.TierCompilerVerified, Verified: false},
		"sym:fileA_2": {FilePath: "pkg/a.go", Provenance: model.TierCompilerVerified, Verified: false},
		"sym:fileA_3": {FilePath: "pkg/a.go", Provenance: model.TierCompilerVerified, Verified: false},
		"sym:fileA_4": {FilePath: "pkg/a.go", Provenance: model.TierCompilerVerified, Verified: false},
		"sym:nl":      {FilePath: "pkg/b.go", Provenance: model.TierCompilerVerified, Verified: true},
	}
	capped := vector.FuseHybridWithMeta(lexical, vec, graph, "exact", meta, vector.FusionOptions{MaxPerFile: 2})
	aCount := 0
	for _, c := range capped {
		if c.FilePath == "pkg/a.go" {
			aCount++
		}
	}
	if aCount != 2 {
		t.Fatalf("expected per-file cap=2 for pkg/a.go, got %d (%+v)", aCount, capped)
	}
}

func TestFuseCalibratedWithMeta_DualGateAbstentionAndNoInflation(t *testing.T) {
	// 1. Single low-score noise candidate (raw cos=0.05) triggers abstention,
	// unlike legacy minMaxNormalize which inflated span==0 to 1.0.
	legacy := vector.FuseHybridWithMeta(
		nil,
		map[string]float64{"noise:1": 0.05},
		nil,
		"nl",
		nil,
		vector.FusionOptions{},
	)
	if len(legacy) != 1 || legacy[0].VectorNorm != 1.0 {
		t.Fatalf("expected legacy minMaxNormalize inflation to 1.0, got %+v", legacy)
	}

	abstained := vector.FuseCalibratedWithMeta(
		nil,
		map[string]float64{"noise:1": 0.05},
		nil,
		"nl",
		nil,
		vector.CalibratedFusionOptions{},
	)
	if !abstained.Abstained {
		t.Fatalf("expected Abstained=true for raw cos=0.05, got %+v", abstained)
	}
	if abstained.Confidence != "none" {
		t.Fatalf("Confidence = %q, want \"none\"", abstained.Confidence)
	}
	if abstained.AbstainReason != "below_calibrated_signal_floor" {
		t.Fatalf("AbstainReason = %q, want \"below_calibrated_signal_floor\"", abstained.AbstainReason)
	}
	if abstained.Candidates != nil {
		t.Fatalf("expected nil Candidates on abstention, got %+v", abstained.Candidates)
	}
	if math.Abs(abstained.RawMaxVec-0.05) > 1e-9 || abstained.RawMaxLex != 0 {
		t.Fatalf("unexpected raw maxima: vec=%v lex=%v", abstained.RawMaxVec, abstained.RawMaxLex)
	}

	// 2. Both vec and lex below floor abstains.
	bothLow := vector.FuseCalibratedWithMeta(
		map[string]float64{"noise:2": 0.30},
		map[string]float64{"noise:2": 0.31},
		nil,
		"nl",
		nil,
		vector.CalibratedFusionOptions{},
	)
	if !bothLow.Abstained || bothLow.Confidence != "none" {
		t.Fatalf("expected abstention when both vec<0.32 and lex<0.35, got %+v", bothLow)
	}

	// 3. Exact symbol bypasses abstention without inflating 0.05 noise to 1.0.
	bypass := vector.FuseCalibratedWithMeta(
		nil,
		map[string]float64{"sym:exact": 0.05},
		nil,
		"exact",
		nil,
		vector.CalibratedFusionOptions{HasExactSymbol: true},
	)
	if bypass.Abstained {
		t.Fatalf("expected HasExactSymbol to bypass abstention, got %+v", bypass)
	}
	if len(bypass.Candidates) != 1 {
		t.Fatalf("expected 1 candidate on bypass, got %d", len(bypass.Candidates))
	}
	if bypass.Candidates[0].VectorNorm != 0 {
		t.Fatalf("expected VectorNorm=0 for raw cos=0.05 below VecFloor, got %v", bypass.Candidates[0].VectorNorm)
	}
	if bypass.Confidence != "low" {
		t.Fatalf("expected Confidence=\"low\" for zero-signal bypass, got %q", bypass.Confidence)
	}

	// 4. High-score candidate passes with Confidence="high".
	high := vector.FuseCalibratedWithMeta(
		map[string]float64{"sym:high": 8.0, "sym:other": 1.0},
		map[string]float64{"sym:high": 0.85, "sym:other": 0.30},
		map[string]float64{"sym:high": 0.80},
		"mixed",
		map[string]vector.CandidateMeta{
			"sym:high":  {FilePath: "pkg/high.go", Verified: true, Provenance: model.TierCompilerVerified},
			"sym:other": {FilePath: "pkg/other.go"},
		},
		vector.CalibratedFusionOptions{},
	)
	if high.Abstained {
		t.Fatalf("expected high-score query not to abstain, got %+v", high)
	}
	if high.Confidence != "high" {
		t.Fatalf("Confidence = %q, want \"high\" (top score=%v)", high.Confidence, high.Candidates[0].Score)
	}
	if high.Candidates[0].ID != "sym:high" {
		t.Fatalf("top candidate = %q, want sym:high", high.Candidates[0].ID)
	}
	if math.Abs(high.Candidates[0].VectorNorm-1.0) > 1e-9 {
		t.Fatalf("VectorNorm = %v, want 1.0", high.Candidates[0].VectorNorm)
	}
	if math.Abs(high.Candidates[0].LexicalNorm-(8.0/12.0)) > 1e-9 {
		t.Fatalf("LexicalNorm = %v, want %v", high.Candidates[0].LexicalNorm, 8.0/12.0)
	}
	if math.Abs(high.RawMaxVec-0.85) > 1e-9 || math.Abs(high.RawMaxLex-8.0) > 1e-9 {
		t.Fatalf("unexpected raw maxima: vec=%v lex=%v", high.RawMaxVec, high.RawMaxLex)
	}

	// 5. Medium-score candidate passes with Confidence="medium".
	med := vector.FuseCalibratedWithMeta(
		map[string]float64{"sym:med": 2.0},
		map[string]float64{"sym:med": 0.55},
		nil,
		"nl",
		nil,
		vector.CalibratedFusionOptions{},
	)
	if med.Abstained || med.Confidence != "medium" {
		t.Fatalf("expected non-abstained medium confidence, got %+v", med)
	}
}

func TestFuseCalibratedWithMeta_ScalingAndGraphBypass(t *testing.T) {
	// Graph score > 1 uses v/(v+1) and non-empty graph bypasses abstention.
	res := vector.FuseCalibratedWithMeta(
		map[string]float64{"a": 4.0},
		map[string]float64{"a": 0.55},
		map[string]float64{"a": 3.0, "b": 0.6},
		"nl",
		nil,
		vector.CalibratedFusionOptions{MMRLambda: 1.0},
	)
	if res.Abstained {
		t.Fatalf("expected non-abstention with graph scores")
	}
	byID := make(map[string]vector.FusedCandidate, len(res.Candidates))
	for _, c := range res.Candidates {
		byID[c.ID] = c
	}
	if math.Abs(byID["a"].VectorNorm-0.5) > 1e-9 {
		t.Fatalf("VectorNorm(0.55) = %v, want 0.5", byID["a"].VectorNorm)
	}
	if math.Abs(byID["a"].LexicalNorm-0.5) > 1e-9 {
		t.Fatalf("LexicalNorm(4.0) = %v, want 0.5", byID["a"].LexicalNorm)
	}
	if math.Abs(byID["a"].GraphNorm-0.75) > 1e-9 {
		t.Fatalf("GraphNorm(3.0) = %v, want 0.75", byID["a"].GraphNorm)
	}
	if math.Abs(byID["b"].GraphNorm-0.6) > 1e-9 {
		t.Fatalf("GraphNorm(0.6) = %v, want 0.6", byID["b"].GraphNorm)
	}
}

func TestFuseCalibratedWithMeta_RationaleReserveAndFileCap(t *testing.T) {
	lexical := map[string]float64{
		"code:a1":    12.0,
		"code:a2":    11.0,
		"code:a3":    10.0,
		"code:a4":    9.0,
		"code:b1":    8.5,
		"code:b2":    8.0,
		"adr:1":      2.0,
		"incident:1": 1.8,
	}
	vec := map[string]float64{
		"code:a1":    0.85,
		"code:a2":    0.82,
		"code:a3":    0.80,
		"code:a4":    0.78,
		"code:b1":    0.76,
		"code:b2":    0.74,
		"adr:1":      0.45,
		"incident:1": 0.42,
	}
	meta := map[string]vector.CandidateMeta{
		"code:a1":    {FilePath: "pkg/a.go", SourceKind: "code"},
		"code:a2":    {FilePath: "pkg/a.go", SourceKind: "code"},
		"code:a3":    {FilePath: "pkg/a.go", SourceKind: "code"},
		"code:a4":    {FilePath: "pkg/a.go", SourceKind: "code"},
		"code:b1":    {FilePath: "pkg/b.go", SourceKind: "code"},
		"code:b2":    {FilePath: "pkg/b.go", SourceKind: "code"},
		"adr:1":      {FilePath: "docs/adr-001.md", SourceKind: "adr"},
		"incident:1": {FilePath: "docs/inc-009.md", SourceKind: "incident"},
	}

	res := vector.FuseCalibratedWithMeta(lexical, vec, nil, "mixed", meta, vector.CalibratedFusionOptions{
		FusionOptions:         vector.FusionOptions{MaxPerFile: 2},
		RationaleReserveSlots: 2,
		TopK:                  5,
	})
	if res.Abstained {
		t.Fatalf("unexpected abstention: %+v", res)
	}
	if len(res.Candidates) != 5 {
		t.Fatalf("expected 5 candidates for TopK=5, got %d", len(res.Candidates))
	}

	// Verify file cap MaxPerFile=2 and that both ADR and incident chunks are protected in top-5.
	fileCounts := make(map[string]int)
	foundADR := false
	foundIncident := false
	for _, c := range res.Candidates {
		fileCounts[c.FilePath]++
		if c.ID == "adr:1" {
			foundADR = true
		}
		if c.ID == "incident:1" {
			foundIncident = true
		}
	}
	if fileCounts["pkg/a.go"] > 2 || fileCounts["pkg/b.go"] > 2 {
		t.Fatalf("file cap violated: %+v", fileCounts)
	}
	if !foundADR || !foundIncident {
		t.Fatalf("expected adr:1 and incident:1 protected in top-5, got %+v", res.Candidates)
	}

	// Disabling rationale reservation allows code chunks to crowd out ADR/incident in TopK=4.
	disabled := vector.FuseCalibratedWithMeta(lexical, vec, nil, "mixed", meta, vector.CalibratedFusionOptions{
		FusionOptions:         vector.FusionOptions{MaxPerFile: 2},
		RationaleReserveSlots: -1,
		TopK:                  4,
		MMRLambda:             1.0,
	})
	for _, c := range disabled.Candidates {
		if c.ID == "adr:1" || c.ID == "incident:1" {
			t.Fatalf("did not expect rationale chunk in top-4 when RationaleReserveSlots=-1, got %+v", disabled.Candidates)
		}
	}
}

func normalizeTestVec(v []float32) []float32 {
	out := make([]float32, len(v))
	copy(out, v)
	var sum float64
	for _, x := range out {
		sum += float64(x) * float64(x)
	}
	if sum > 0 {
		inv := float32(1.0 / math.Sqrt(sum))
		for i := range out {
			out[i] *= inv
		}
	}
	return out
}

func randomUnitVec(rng *rand.Rand, dims int) []float32 {
	v := make([]float32, dims)
	for i := range v {
		v[i] = float32(rng.NormFloat64())
	}
	return normalizeTestVec(v)
}

func TestQuantizeInt8_DotUnrolled8_MRL_AndMAE(t *testing.T) {
	rng := rand.New(rand.NewSource(42))

	// Encode/Decode round-trip + empty edge cases.
	if got := vector.DecodeInt8s(vector.EncodeInt8s(nil)); len(got) != 0 {
		t.Fatalf("expected empty decode for nil, got %v", got)
	}
	origQ := []int8{-127, -42, 0, 17, 127}
	decQ := vector.DecodeInt8s(vector.EncodeInt8s(origQ))
	if len(decQ) != len(origQ) {
		t.Fatalf("DecodeInt8s len = %d, want %d", len(decQ), len(origQ))
	}
	for i := range origQ {
		if decQ[i] != origQ[i] {
			t.Fatalf("decQ[%d] = %d, want %d", i, decQ[i], origQ[i])
		}
	}

	// DotInt8Unrolled8 parity across sizes including tail elements.
	for _, n := range []int{0, 1, 7, 8, 9, 15, 16, 17, 256, 512, 1024} {
		a := make([]int8, n)
		b := make([]int8, n)
		var want int32
		for i := 0; i < n; i++ {
			a[i] = int8(rng.Intn(255) - 127)
			b[i] = int8(rng.Intn(255) - 127)
			want += int32(a[i]) * int32(b[i])
		}
		got := vector.DotInt8Unrolled8(a, b)
		if got != want {
			t.Fatalf("DotInt8Unrolled8(n=%d) = %d, want %d", n, got, want)
		}
	}
	if got := vector.DotInt8Unrolled8([]int8{1, 2}, []int8{1}); got != 0 {
		t.Fatalf("mismatched length dot = %d, want 0", got)
	}

	// TruncateMRL truncates and L2-renormalizes.
	v1024 := randomUnitVec(rng, 1024)
	mrl512 := vector.TruncateMRL(v1024, 512)
	if len(mrl512) != 512 {
		t.Fatalf("TruncateMRL len = %d, want 512", len(mrl512))
	}
	var normSq float64
	for _, x := range mrl512 {
		normSq += float64(x) * float64(x)
	}
	if math.Abs(math.Sqrt(normSq)-1.0) > 1e-5 {
		t.Fatalf("TruncateMRL norm = %f, want 1.0", math.Sqrt(normSq))
	}

	// QuantizeInt8 + CosineInt8 MAE < 0.015 across dims 256, 512, 1024.
	for _, dim := range []int{256, 512, 1024} {
		var absErrSum float64
		const pairs = 100
		for i := 0; i < pairs; i++ {
			va := randomUnitVec(rng, dim)
			vb := randomUnitVec(rng, dim)
			exact := float64(vector.CosineSimilarity(va, vb))
			qa, sa := vector.QuantizeInt8(va)
			qb, sb := vector.QuantizeInt8(vb)
			approx := float64(vector.CosineInt8(qa, sa, qb, sb))
			absErrSum += math.Abs(exact - approx)
		}
		mae := absErrSum / pairs
		if mae >= 0.015 {
			t.Fatalf("dim=%d QuantizeInt8+CosineInt8 MAE = %.6f, want < 0.015", dim, mae)
		}
	}
}

func TestOllamaEmbedderAdapter_HTTPTagsZeroOnCacheHit_AndQueryInstruct(t *testing.T) {
	const modelName = "qwen3-embedding:0.6b"
	const fakeDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	var tagsCalls atomic.Int32
	var embedCalls atomic.Int32
	var mu sync.Mutex
	var seenInputs []string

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
			seenInputs = append(seenInputs, req.Input...)
			mu.Unlock()

			// Return 1024-dim unnormalized vectors so adapter MRL+L2 normalization is exercised.
			embeddings := make([][]float32, len(req.Input))
			for i, txt := range req.Input {
				vec := make([]float32, 1024)
				for j := range vec {
					vec[j] = float32(((len(txt)+i+1)*(j+3))%17 + 1)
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

	if adapter.ModelName() != modelName {
		t.Fatalf("ModelName() = %q, want %q", adapter.ModelName(), modelName)
	}
	if adapter.Dims() != 512 {
		t.Fatalf("Dims() = %d, want 512", adapter.Dims())
	}

	ctx := context.Background()

	// 1. EmbedQuery wraps query with Qwen3 Instruct prompt and L2-normalizes to 512 dims.
	qVec1, err := adapter.EmbedQuery(ctx, "how does reorg reset tipCache?")
	if err != nil {
		t.Fatalf("EmbedQuery 1: %v", err)
	}
	if len(qVec1) != 512 {
		t.Fatalf("qVec1 len = %d, want 512", len(qVec1))
	}
	var qNorm float64
	for _, x := range qVec1 {
		qNorm += float64(x) * float64(x)
	}
	if math.Abs(math.Sqrt(qNorm)-1.0) > 1e-5 {
		t.Fatalf("qVec1 L2 norm = %f, want 1.0", math.Sqrt(qNorm))
	}

	mu.Lock()
	lastQueryInput := seenInputs[len(seenInputs)-1]
	mu.Unlock()
	if !strings.HasPrefix(lastQueryInput, "Instruct: ") || !strings.Contains(lastQueryInput, "\nQuery: how does reorg reset tipCache?") {
		t.Fatalf("expected Qwen3 Instruct query prompt, got %q", lastQueryInput)
	}

	// 2. Embed embeds raw passage text (no Instruct prefix) and L2-normalizes.
	pVec1, err := adapter.Embed(ctx, "ReorgReset preserves tipCache when baseFee is unchanged.")
	if err != nil {
		t.Fatalf("Embed passage: %v", err)
	}
	if len(pVec1) != 512 {
		t.Fatalf("pVec1 len = %d, want 512", len(pVec1))
	}
	mu.Lock()
	lastPassageInput := seenInputs[len(seenInputs)-1]
	mu.Unlock()
	if strings.HasPrefix(lastPassageInput, "Instruct: ") {
		t.Fatalf("passage Embed must not apply query Instruct prefix, got %q", lastPassageInput)
	}

	// 3. Repeated calls hit LRU cache with ZERO /api/tags and ZERO /api/embed HTTP calls.
	tagsBefore := tagsCalls.Load()
	embedBefore := embedCalls.Load()

	qVec2, err := adapter.EmbedQuery(ctx, "how does reorg reset tipCache?")
	if err != nil {
		t.Fatalf("EmbedQuery 2 (cache hit): %v", err)
	}
	pVec2, err := adapter.Embed(ctx, "ReorgReset preserves tipCache when baseFee is unchanged.")
	if err != nil {
		t.Fatalf("Embed 2 (cache hit): %v", err)
	}

	if tagsCalls.Load() != tagsBefore {
		t.Fatalf("expected 0 /api/tags HTTP round-trips on cache hits, got %d", tagsCalls.Load()-tagsBefore)
	}
	if embedCalls.Load() != embedBefore {
		t.Fatalf("expected 0 /api/embed HTTP round-trips on cache hits, got %d", embedCalls.Load()-embedBefore)
	}
	for i := range qVec1 {
		if qVec1[i] != qVec2[i] || pVec1[i] != pVec2[i] {
			t.Fatalf("cached vector mismatch at index %d", i)
		}
	}

	hits, miss, sz := adapter.CacheStats()
	if hits < 2 || miss < 2 || sz != 2 {
		t.Fatalf("unexpected CacheStats: hits=%d miss=%d size=%d", hits, miss, sz)
	}
}

func TestTwoStageSlabSearch_ParityAcross500SyntheticChunks(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	rng := rand.New(rand.NewSource(2026))
	const total = 500
	const dims = 256

	chunkVecs := make(map[string][]float32, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("chunk:%04d", i)
		vec := randomUnitVec(rng, dims)
		chunkVecs[id] = vec
		if err := br.IndexChunk(ctx, model.VectorChunk{
			ChunkID:    id,
			SourceKind: "code",
			Language:   "go",
			Title:      fmt.Sprintf("SyntheticChunk%04d", i),
			BodyText:   fmt.Sprintf("Synthetic body %d", i),
			Verified:   i%2 == 0,
			EmbedModel: "synthetic-256",
			Dims:       dims,
			VecF32:     vec,
		}, nil); err != nil {
			t.Fatalf("IndexChunk(%s): %v", id, err)
		}
	}

	// Pick a query whose embedding is generated by LocalHashEmbedder, and verify
	// two-stage INT8+FP32 search matches exact brute-force top-10 cosine parity.
	query := "SyntheticChunk0042 body 42"
	qVec, err := br.Embedder().Embed(ctx, query)
	if err != nil {
		t.Fatalf("embed query: %v", err)
	}

	type bfEntry struct {
		id       string
		score    float64
		verified bool
	}
	bf := make([]bfEntry, 0, total)
	for id, v := range chunkVecs {
		bf = append(bf, bfEntry{
			id:       id,
			score:    float64(vector.CosineSimilarity(qVec, v)),
			verified: strings.HasSuffix(id, "0") || strings.HasSuffix(id, "2") || strings.HasSuffix(id, "4") || strings.HasSuffix(id, "6") || strings.HasSuffix(id, "8"),
		})
	}
	// Sort brute-force using exact same tie-breaking as SearchVectorKNN.
	for i := 0; i < len(bf); i++ {
		for j := i + 1; j < len(bf); j++ {
			swap := false
			if bf[j].score != bf[i].score {
				swap = bf[j].score > bf[i].score
			} else if bf[j].verified != bf[i].verified {
				swap = bf[j].verified
			} else {
				swap = bf[j].id < bf[i].id
			}
			if swap {
				bf[i], bf[j] = bf[j], bf[i]
			}
		}
	}

	// Run concurrent readers under -race + check exact top-10 parity.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hits, err := br.SearchVectorKNN(ctx, query, vector.SearchOptions{TopK: 10})
			if err != nil {
				t.Errorf("SearchVectorKNN: %v", err)
				return
			}
			if len(hits) != 10 {
				t.Errorf("len(hits) = %d, want 10", len(hits))
				return
			}
			for i := 0; i < 10; i++ {
				if hits[i].Chunk.ChunkID != bf[i].id {
					t.Errorf("rank %d: got %s (score=%.6f), brute-force want %s (score=%.6f)",
						i, hits[i].Chunk.ChunkID, hits[i].Score, bf[i].id, bf[i].score)
				}
				if math.Abs(hits[i].Score-bf[i].score) > 1e-6 {
					t.Errorf("rank %d score = %.8f, brute-force want %.8f", i, hits[i].Score, bf[i].score)
				}
			}
		}()
	}
	wg.Wait()
}

func TestSearchHybrid_FTS5_Dense_BiTemporal_Superseded_Negated_Abstention(t *testing.T) {
	ctx := context.Background()
	st, br := openTestBridge(t)

	const symJWT = "go:pkg/auth:(*TokenManager).Verify"
	const symReorg = "go:pkg/pool:(*TxPool).ReorgReset"
	const symOAuth = "go:pkg/oauth:(*OAuthClient).Refresh"

	// 1. Active JWT verification chunk (matches positive query & dense).
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:jwt-verify",
		SourceKind: "doc",
		Language:   "go",
		Title:      "JWT signature verification expiration check",
		BodyText:   "TokenManager.Verify validates JWT signature and expiration timestamp.",
		SourcePath: "pkg/auth/jwt.go",
		Verified:   true,
		ValidFrom:  1000,
	}, []model.ChunkSymbolLink{
		{SymbolID: symJWT, Role: "defines", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk jwt: %v", err)
	}

	// 2. FTS5-only lexical hit: give it an orthogonal VecF32 so dense cosine is ~0,
	// while its unique identifier token ensures FTS5 BM25 recalls it.
	orthoVec := make([]float32, 256)
	orthoVec[255] = 1.0
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:      "code:fts-only-anchor",
		SourceKind:   "code",
		Language:     "go",
		Title:        "XylophoneNonceLedgerAnchor",
		BodyText:     "XylophoneNonceLedgerAnchor enforces monotonic nonce ordering.",
		SearchTokens: "xylophonenonceledgeranchor xylophone nonce ledger anchor monotonic ordering",
		SourcePath:   "pkg/pool/nonce.go",
		Verified:     true,
		ValidFrom:    1000,
		EmbedModel:   "local-hash-256",
		Dims:         256,
		VecF32:       orthoVec,
	}, []model.ChunkSymbolLink{
		{SymbolID: symReorg, Role: "defines", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk fts-only: %v", err)
	}

	// 3. Homonym chunk matching negated term "oauth" (sharing "token" + "verification" words).
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:oauth-homonym",
		SourceKind: "doc",
		Language:   "go",
		Title:      "OAuth token verification refresh endpoint",
		BodyText:   "OAuth client token verification and refresh flow for external providers.",
		SourcePath: "pkg/oauth/client.go",
		Verified:   true,
		ValidFrom:  1000,
	}, []model.ChunkSymbolLink{
		{SymbolID: symOAuth, Role: "defines", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk oauth: %v", err)
	}

	// 4. Superseded ADR (valid_from=500, superseded at 1500) + Replacement ADR (valid_from=1500).
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "adr:reorg-v1",
		SourceKind: "adr",
		Language:   "go",
		Title:      "ADR-001 Reorg cache flush policy v1",
		BodyText:   "Always clear tipCache unconditionally during reorg.",
		SourcePath: "docs/adr-001.md",
		Verified:   true,
		ValidFrom:  500,
	}, []model.ChunkSymbolLink{
		{SymbolID: symReorg, Role: "constrains", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk adr-v1: %v", err)
	}
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "adr:reorg-v2",
		SourceKind: "adr",
		Language:   "go",
		Title:      "ADR-002 Reorg cache preservation policy v2",
		BodyText:   "Preserve tipCache across reorg unless baseFee changes.",
		SourcePath: "docs/adr-002.md",
		Verified:   true,
		ValidFrom:  1500,
	}, []model.ChunkSymbolLink{
		{SymbolID: symReorg, Role: "constrains", Weight: 1.0},
	}); err != nil {
		t.Fatalf("IndexChunk adr-v2: %v", err)
	}
	if err := st.SupersedeVectorChunk("adr:reorg-v1", "adr:reorg-v2", 1500); err != nil {
		t.Fatalf("SupersedeVectorChunk: %v", err)
	}
	br.InvalidateSlab()

	// 5. Future ADR (valid_from=3000) to verify zero temporal leakage at AsOfUnix=2000.
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "adr:reorg-future",
		SourceKind: "adr",
		Language:   "go",
		Title:      "ADR-003 Future reorg policy",
		BodyText:   "Future policy for reorg tipCache.",
		SourcePath: "docs/adr-003.md",
		Verified:   true,
		ValidFrom:  3000,
	}, nil); err != nil {
		t.Fatalf("IndexChunk adr-future: %v", err)
	}

	// 6. Unrelated background chunks so FTS5 IDF reflects a realistic multi-document corpus.
	for i := 0; i < 6; i++ {
		if err := br.IndexChunk(ctx, model.VectorChunk{
			ChunkID:    fmt.Sprintf("code:bg-%d", i),
			SourceKind: "code",
			Language:   "go",
			Title:      fmt.Sprintf("BackgroundWorker%d", i),
			BodyText:   fmt.Sprintf("BackgroundWorker%d handles periodic metrics flush and checkpointing.", i),
			SourcePath: fmt.Sprintf("pkg/worker/w%d.go", i),
			Verified:   true,
			ValidFrom:  1000,
		}, nil); err != nil {
			t.Fatalf("IndexChunk bg-%d: %v", i, err)
		}
	}

	// A. FTS5-only lexical hit + N:M link expansion.
	ftsRes, err := br.SearchHybrid(ctx, "XylophoneNonceLedgerAnchor", vector.HybridSearchOptions{
		TopK:                  5,
		QueryKind:             "exact",
		RationaleReserveSlots: -1,
	})
	if err != nil {
		t.Fatalf("SearchHybrid FTS-only: %v", err)
	}
	if ftsRes.Abstained || len(ftsRes.Hits) == 0 {
		t.Fatalf("expected non-abstained hit for XylophoneNonceLedgerAnchor, got %+v", ftsRes)
	}
	if ftsRes.Hits[0].Chunk.ChunkID != "code:fts-only-anchor" {
		t.Fatalf("top hit = %q, want code:fts-only-anchor", ftsRes.Hits[0].Chunk.ChunkID)
	}
	if len(ftsRes.Hits[0].LinkedSymbolIDs) != 1 || ftsRes.Hits[0].LinkedSymbolIDs[0] != symReorg {
		t.Fatalf("expected LinkedSymbolIDs=[%s] on FTS-only hit, got %v", symReorg, ftsRes.Hits[0].LinkedSymbolIDs)
	}

	// B. NegatedTerms homonym demotion: "token verification" with NegatedTerms=["oauth"]
	// must rank doc:jwt-verify above doc:oauth-homonym.
	negRes, err := br.SearchHybrid(ctx, "JWT signature token verification", vector.HybridSearchOptions{
		TopK:                  5,
		QueryKind:             "mixed",
		NegatedTerms:          []string{"oauth"},
		RationaleReserveSlots: -1,
	})
	if err != nil {
		t.Fatalf("SearchHybrid negated: %v", err)
	}
	if negRes.Abstained || len(negRes.Hits) < 1 {
		t.Fatalf("expected hits for negated query, got %+v", negRes)
	}
	if negRes.Hits[0].Chunk.ChunkID != "doc:jwt-verify" {
		t.Fatalf("expected doc:jwt-verify #1 when oauth negated, got %q (hits=%+v)", negRes.Hits[0].Chunk.ChunkID, negRes.Hits)
	}

	// C. Bi-temporal AsOfUnix=1200 anti-leakage: sees adr:reorg-v1, excludes adr:reorg-v2 & adr:reorg-future.
	pastRes, err := br.SearchHybrid(ctx, "reorg tipCache policy", vector.HybridSearchOptions{
		TopK:        10,
		QueryKind:   "mixed",
		SourceKinds: []string{"adr"},
		AsOfUnix:    1200,
	})
	if err != nil {
		t.Fatalf("SearchHybrid AsOfUnix=1200: %v", err)
	}
	pastIDs := make(map[string]bool)
	for _, h := range pastRes.Hits {
		pastIDs[h.Chunk.ChunkID] = true
	}
	if !pastIDs["adr:reorg-v1"] || pastIDs["adr:reorg-v2"] || pastIDs["adr:reorg-future"] {
		t.Fatalf("temporal leakage/mismatch at AsOfUnix=1200: got IDs %v", pastIDs)
	}

	// D. Default active search suppresses adr:reorg-v1; AsOfUnix=2000 also excludes adr:reorg-future.
	activeRes, err := br.SearchHybrid(ctx, "reorg tipCache policy", vector.HybridSearchOptions{
		TopK:        10,
		QueryKind:   "mixed",
		SourceKinds: []string{"adr"},
		AsOfUnix:    2000,
	})
	if err != nil {
		t.Fatalf("SearchHybrid AsOfUnix=2000: %v", err)
	}
	activeIDs := make(map[string]bool)
	for _, h := range activeRes.Hits {
		activeIDs[h.Chunk.ChunkID] = true
	}
	if activeIDs["adr:reorg-v1"] || !activeIDs["adr:reorg-v2"] || activeIDs["adr:reorg-future"] {
		t.Fatalf("expected only adr:reorg-v2 at AsOfUnix=2000, got IDs %v", activeIDs)
	}

	// E. Default AsOfUnix=0, IncludeSuperseded=false excludes superseded adr:reorg-v1.
	defaultRes, err := br.SearchHybrid(ctx, "reorg tipCache policy", vector.HybridSearchOptions{
		TopK:        10,
		QueryKind:   "mixed",
		SourceKinds: []string{"adr"},
	})
	if err != nil {
		t.Fatalf("SearchHybrid default: %v", err)
	}
	for _, h := range defaultRes.Hits {
		if h.Chunk.ChunkID == "adr:reorg-v1" {
			t.Fatalf("superseded adr:reorg-v1 must be excluded by default")
		}
	}

	// F. Out-of-domain noise abstains honestly.
	noiseRes, err := br.SearchHybrid(ctx, "zxqvbnm plokijuhy qwertyuiop", vector.HybridSearchOptions{
		TopK:      5,
		QueryKind: "nl",
	})
	if err != nil {
		t.Fatalf("SearchHybrid noise: %v", err)
	}
	if !noiseRes.Abstained || noiseRes.Confidence != "none" || len(noiseRes.Hits) != 0 {
		t.Fatalf("expected Abstained=true Confidence=none for noise query, got %+v", noiseRes)
	}
}

func TestFuseCalibratedWithMeta_MMRPreCapAndRationaleTop5Horizon(t *testing.T) {
	// 1. Test TopK=10 with RationaleReserveSlots=2 where rationale chunks start at
	// ranks 7 and 9: they MUST be placed inside top-5 (indices 0..4), not ranks 8-10!
	lexical := make(map[string]float64, 12)
	vec := make(map[string]float64, 12)
	meta := make(map[string]vector.CandidateMeta, 12)

	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("code:%02d", i)
		lexical[id] = 12.0 - float64(i)*0.5
		vec[id] = 0.85 - float64(i)*0.02
		meta[id] = vector.CandidateMeta{
			FilePath:   fmt.Sprintf("pkg/file%02d/mod.go", i),
			SourceKind: "code",
		}
	}
	lexical["adr:7"] = 2.0
	vec["adr:7"] = 0.45
	meta["adr:7"] = vector.CandidateMeta{FilePath: "docs/adr-7.md", SourceKind: "adr"}

	lexical["incident:9"] = 1.5
	vec["incident:9"] = 0.42
	meta["incident:9"] = vector.CandidateMeta{FilePath: "docs/inc-9.md", SourceKind: "incident"}

	res := vector.FuseCalibratedWithMeta(lexical, vec, nil, "mixed", meta, vector.CalibratedFusionOptions{
		MMRLambda:             1.0,
		RationaleReserveSlots: 2,
		TopK:                  10,
	})
	if res.Abstained || len(res.Candidates) != 10 {
		t.Fatalf("expected 10 non-abstained candidates, got abstained=%v len=%d", res.Abstained, len(res.Candidates))
	}

	top5 := make(map[string]bool, 5)
	for i := 0; i < 5; i++ {
		top5[res.Candidates[i].ID] = true
	}
	if !top5["adr:7"] || !top5["incident:9"] {
		t.Fatalf("expected adr:7 and incident:9 inside top-5 horizon, got top-5=%v", res.Candidates[:5])
	}

	// 2. Large input (250 candidates) with MMR enabled must complete rapidly due to
	// max(TopK*5, 100) pre-cap and preserve all candidates when TopK <= 0.
	largeLex := make(map[string]float64, 250)
	largeVec := make(map[string]float64, 250)
	largeMeta := make(map[string]vector.CandidateMeta, 250)
	for i := 0; i < 250; i++ {
		id := fmt.Sprintf("item:%03d", i)
		largeLex[id] = 10.0 - float64(i)*0.02
		largeVec[id] = 0.80 - float64(i)*0.001
		largeMeta[id] = vector.CandidateMeta{
			FilePath:   fmt.Sprintf("pkg/p%d/f%d.go", i%20, i),
			SourceKind: "code",
		}
	}
	largeRes := vector.FuseCalibratedWithMeta(largeLex, largeVec, nil, "mixed", largeMeta, vector.CalibratedFusionOptions{
		FusionOptions: vector.FusionOptions{DisableFileCap: true},
		MMRLambda:     0.75,
		TopK:          0,
	})
	if len(largeRes.Candidates) != 250 {
		t.Fatalf("expected all 250 candidates preserved when TopK=0, got %d", len(largeRes.Candidates))
	}
}

func TestGetConstraintsForSymbols_ExcludesSupersededAndHydratesDriftAndV25(t *testing.T) {
	ctx := context.Background()
	st, br := openTestBridge(t)

	symID := "go:pkg/pool:(*TxPool).Promote"

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:        "inc:old-promote",
		SourceKind:     "incident",
		Language:       "go",
		Title:          "Old Promote incident",
		BodyText:       "Old mitigation for Promote.",
		Verified:       true,
		SourcePath:     "docs/inc-old.md",
		CommitSHA:      "aaaa1111",
		ValidFrom:      1000,
		AuthorType:     "human_verified",
		RationaleSlot:  "incident",
		LinkedCodeHash: "hash_v1",
	}, []model.ChunkSymbolLink{
		{SymbolID: symID, Role: "fixes_regression", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("IndexChunk inc:old: %v", err)
	}

	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:        "warn:promote-v2",
		SourceKind:     "invariant",
		Language:       "go",
		Title:          "Promote lock invariant",
		BodyText:       "Never acquire pool.mu inside Promote callback.",
		Verified:       true,
		SourcePath:     "pkg/pool/promote.go",
		CommitSHA:      "bbbb2222",
		ValidFrom:      2000,
		AuthorType:     "human_verified",
		RationaleSlot:  "constraint",
		LinkedCodeHash: "hash_v1",
	}, []model.ChunkSymbolLink{
		{SymbolID: symID, Role: "warns_against", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("IndexChunk warn: %v", err)
	}

	if err := st.SupersedeVectorChunk("inc:old-promote", "warn:promote-v2", 2000); err != nil {
		t.Fatalf("SupersedeVectorChunk: %v", err)
	}
	if _, err := st.MarkDriftSuspectBySymbol(symID, "hash_v2"); err != nil {
		t.Fatalf("MarkDriftSuspectBySymbol: %v", err)
	}

	// Default GetConstraintsForSymbols excludes superseded inc:old-promote and hydrates v2.5 fields + suspect_drift.
	active, err := br.GetConstraintsForSymbols([]string{symID})
	if err != nil {
		t.Fatalf("GetConstraintsForSymbols: %v", err)
	}
	if len(active) != 1 || active[0].Chunk.ChunkID != "warn:promote-v2" {
		t.Fatalf("expected only warn:promote-v2, got %+v", active)
	}
	ch := active[0].Chunk
	if ch.DriftStatus != "suspect_drift" {
		t.Fatalf("DriftStatus = %q, want suspect_drift", ch.DriftStatus)
	}
	if ch.SourcePath != "pkg/pool/promote.go" || ch.CommitSHA != "bbbb2222" ||
		ch.AuthorType != "human_verified" || ch.RationaleSlot != "constraint" ||
		ch.LinkedCodeHash != "hash_v1" || ch.ValidFrom != 2000 {
		t.Fatalf("v2.5 fields not hydrated properly: %+v", ch)
	}

	// Point-in-time query at 1500 returns inc:old-promote and excludes warn:promote-v2.
	at1500, err := br.GetConstraintsForSymbolsAt([]string{symID}, 1500, false)
	if err != nil {
		t.Fatalf("GetConstraintsForSymbolsAt(1500): %v", err)
	}
	if len(at1500) != 1 || at1500[0].Chunk.ChunkID != "inc:old-promote" {
		t.Fatalf("expected only inc:old-promote at t=1500, got %+v", at1500)
	}

	// IncludeSuperseded=true returns both.
	all, err := br.GetConstraintsForSymbolsAt([]string{symID}, 0, true)
	if err != nil {
		t.Fatalf("GetConstraintsForSymbolsAt(includeSuperseded=true): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 rationales with includeSuperseded=true, got %d", len(all))
	}
}

func TestCrossFeatureReranker(t *testing.T) {
	ctx := context.Background()
	rr := vector.NewCrossFeatureReranker()
	if rr.Name() != "cross-feature" {
		t.Fatalf("Name() = %q, want cross-feature", rr.Name())
	}

	// 1. Title 2.0x boost & exact identifier match promotes relevant candidate over higher BaseScore distractor.
	cands := []vector.RerankCandidate{
		{
			ID:         "c1",
			Title:      "Generic Storage Helper",
			Body:       "Reads records from disk cache.",
			BaseScore:  0.80,
			SourceKind: "code",
		},
		{
			ID:         "c2",
			Title:      "ReorgReset tipCache guard",
			Body:       "ReorgReset preserves tipCache on reorg.",
			BaseScore:  0.72,
			SourceKind: "code",
		},
	}
	out, err := rr.Rerank(ctx, "ReorgReset tipCache", cands, 2)
	if err != nil {
		t.Fatalf("CrossFeatureReranker.Rerank: %v", err)
	}
	if len(out) != 2 || out[0].ID != "c2" {
		t.Fatalf("expected c2 ranked #1 due to title+identifier coverage, got %+v", out)
	}

	// 2. Rationale alignment when query asks "why" or Korean "제약".
	ratCands := []vector.RerankCandidate{
		{
			ID:         "code:1",
			Title:      "tipCache reset",
			Body:       "resets tipCache map",
			BaseScore:  0.75,
			SourceKind: "code",
		},
		{
			ID:         "adr:1",
			Title:      "tipCache reset constraint",
			Body:       "tipCache reset must preserve pending nonces",
			BaseScore:  0.70,
			SourceKind: "adr",
		},
	}
	for _, q := range []string{"why must tipCache be preserved", "tipCache 제약 이유"} {
		rout, err := rr.Rerank(ctx, q, ratCands, 1)
		if err != nil {
			t.Fatalf("Rerank(%q): %v", q, err)
		}
		if len(rout) != 1 || rout[0].ID != "adr:1" {
			t.Fatalf("Rerank(%q) expected adr:1 #1 (topK=1), got %+v", q, rout)
		}
	}

	// 3. NoopReranker preserves order and scores.
	noop := vector.NewNoopReranker()
	nout, err := noop.Rerank(ctx, "anything", cands, 0)
	if err != nil {
		t.Fatalf("NoopReranker: %v", err)
	}
	if len(nout) != 2 || nout[0].ID != "c1" || nout[0].BaseScore != 0.80 {
		t.Fatalf("NoopReranker altered candidates: %+v", nout)
	}
}

func TestHTTPReranker_AndBridgeIntegration(t *testing.T) {
	ctx := context.Background()

	var gotAuth string
	var gotModel string
	var gotTopN int
	var gotDocsLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		var req struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = req.Model
		gotTopN = req.TopN
		gotDocsLen = len(req.Documents)

		// Score candidate containing "jwt" highest regardless of original position.
		type resItem struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		}
		var results []resItem
		for idx, doc := range req.Documents {
			score := 0.15
			if strings.Contains(strings.ToLower(doc), "jwt") {
				score = 0.96
			}
			results = append(results, resItem{Index: idx, RelevanceScore: score})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer srv.Close()

	hr := vector.NewHTTPReranker(vector.HTTPRerankerOptions{
		Endpoint: srv.URL,
		Model:    "bge-reranker-v2-m3",
		APIKey:   "test-secret",
		Timeout:  2 * time.Second,
	})
	if hr.Name() != "http:bge-reranker-v2-m3" {
		t.Fatalf("Name() = %q", hr.Name())
	}

	cands := []vector.RerankCandidate{
		{ID: "a", Title: "OAuth", Body: "oauth flow", BaseScore: 0.8},
		{ID: "b", Title: "JWT", Body: "jwt signature check", BaseScore: 0.4},
	}
	out, err := hr.Rerank(ctx, "jwt signature", cands, 2)
	if err != nil {
		t.Fatalf("HTTPReranker.Rerank: %v", err)
	}
	if gotAuth != "Bearer test-secret" || gotModel != "bge-reranker-v2-m3" || gotTopN != 2 || gotDocsLen != 2 {
		t.Fatalf("unexpected HTTP payload: auth=%q model=%q topN=%d docs=%d", gotAuth, gotModel, gotTopN, gotDocsLen)
	}
	if len(out) != 2 || out[0].ID != "b" || math.Abs(out[0].BaseScore-0.96) > 1e-6 {
		t.Fatalf("expected b ranked #1 with score 0.96, got %+v", out)
	}

	// Graceful error handling on HTTP 500 and timeout.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "reranker overloaded", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	badHR := vector.NewHTTPReranker(vector.HTTPRerankerOptions{Endpoint: errSrv.URL, Timeout: time.Second})
	if _, err := badHR.Rerank(ctx, "jwt", cands, 2); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected status 500 error, got %v", err)
	}

	// Bridge.SetReranker integration inside SearchHybrid.
	_, br := openTestBridge(t)
	br.SetReranker(hr)
	if br.Reranker() == nil {
		t.Fatal("expected non-nil Bridge.Reranker()")
	}
	if err := br.IndexChunks(ctx, []model.VectorChunk{
		{ChunkID: "doc:other", SourceKind: "doc", Language: "go", Title: "Token cache", BodyText: "Token cache expiration policy", Verified: true},
		{ChunkID: "doc:jwt", SourceKind: "doc", Language: "go", Title: "JWT token validation", BodyText: "JWT token expiration and signature check", Verified: true},
	}, nil); err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}
	res, err := br.SearchHybrid(ctx, "token expiration", vector.HybridSearchOptions{
		TopK:            2,
		QueryKind:       "nl",
		VecAbstainFloor: 0.15,
	})
	if err != nil {
		t.Fatalf("SearchHybrid with HTTPReranker: %v", err)
	}
	if res.Abstained || len(res.Hits) == 0 || res.Hits[0].Chunk.ChunkID != "doc:jwt" {
		t.Fatalf("expected doc:jwt promoted to #1 by HTTPReranker, got %+v", res)
	}
}

type batchCountingEmbedder struct {
	inner      vector.Embedder
	embedCalls atomic.Int32
	batchCalls atomic.Int32
}

func (e *batchCountingEmbedder) ModelName() string { return e.inner.ModelName() }
func (e *batchCountingEmbedder) Dims() int         { return e.inner.Dims() }
func (e *batchCountingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	e.embedCalls.Add(1)
	return e.inner.Embed(ctx, text)
}
func (e *batchCountingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	e.batchCalls.Add(1)
	return e.inner.EmbedBatch(ctx, texts)
}

func TestBridge_IndexChunks_UsesEmbedBatchAndSingleSlabInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	cntEmb := &batchCountingEmbedder{inner: vector.NewLocalHashEmbedder(256)}
	br := vector.NewBridge(st, cntEmb)

	chunks := []model.VectorChunk{
		{ChunkID: "batch:1", SourceKind: "doc", Language: "go", Title: "Consensus finality", BodyText: "BFT finality requires 2/3 quorum.", Verified: true},
		{ChunkID: "batch:2", SourceKind: "doc", Language: "go", Title: "TxPool eviction", BodyText: "Evict lowest tip fee transactions first.", Verified: true},
		{ChunkID: "batch:3", SourceKind: "adr", Language: "go", Title: "ADR-010 Gas floor", BodyText: "Never drop below base fee floor.", Verified: true},
	}
	links := []model.ChunkSymbolLink{
		{ChunkID: "batch:1", SymbolID: "go:pkg/bft:Commit", Role: "constrains"},
		{ChunkID: "batch:3", SymbolID: "go:pkg/pool:ValidateTx", Role: "constrains"},
	}

	if err := br.IndexChunks(ctx, chunks, links); err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}
	if cntEmb.batchCalls.Load() != 1 || cntEmb.embedCalls.Load() != 0 {
		t.Fatalf("expected 1 EmbedBatch call and 0 single Embed calls, got batch=%d single=%d",
			cntEmb.batchCalls.Load(), cntEmb.embedCalls.Load())
	}

	hits, err := br.SearchVectorKNN(ctx, "BFT finality quorum", vector.SearchOptions{TopK: 3})
	if err != nil {
		t.Fatalf("SearchVectorKNN: %v", err)
	}
	if len(hits) == 0 || hits[0].Chunk.ChunkID != "batch:1" {
		t.Fatalf("expected batch:1 #1 after IndexChunks, got %+v", hits)
	}

	cons, err := br.GetConstraintsForSymbols([]string{"go:pkg/pool:ValidateTx"})
	if err != nil || len(cons) != 1 || cons[0].Chunk.ChunkID != "batch:3" {
		t.Fatalf("expected linked constraint batch:3, got %+v err=%v", cons, err)
	}
}

func TestBridge_MultilingualNegationAndCJKConstraintMarkers(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	// 1. Multilingual negation markers (말고 / ではなく / 不是) must not pollute positive terms.
	if err := br.IndexChunks(ctx, []model.VectorChunk{
		{ChunkID: "doc:jwt-ko", SourceKind: "doc", Language: "go", Title: "JWT 서명 검증", BodyText: "JWT 토큰 서명과 만료 시간을 검증합니다.", Verified: true},
		{ChunkID: "doc:oauth-ko", SourceKind: "doc", Language: "go", Title: "OAuth 리프레시 토큰", BodyText: "OAuth 외부 인증 토큰 흐름. 말고 아님 제외", Verified: true},
	}, nil); err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}

	res, err := br.SearchHybrid(ctx, "OAuth 말고 JWT 서명 검증", vector.HybridSearchOptions{
		TopK:            2,
		QueryKind:       "mixed",
		NegatedTerms:    []string{"oauth"},
		VecAbstainFloor: 0.15,
	})
	if err != nil {
		t.Fatalf("SearchHybrid Korean negation: %v", err)
	}
	if res.Abstained || len(res.Hits) == 0 || res.Hits[0].Chunk.ChunkID != "doc:jwt-ko" {
		t.Fatalf("expected doc:jwt-ko #1 when oauth negated via 말고, got %+v", res)
	}

	// 2. Korean/Japanese/Chinese constraint markers in ExtractDocConstraintsFromSource (LC-05).
	src := `package pool

// 주의: Reorg 시 tipCache를 절대 삭제하지 마세요 (제약 사항).
func KeepTipCache() {}

// 制約: 署名検証をスキップ禁止。
func VerifySig() {}

// 约束: 禁止绕过权限检查。
func CheckPerm() {}
`
	syms := []model.Symbol{
		{SymbolID: "go:pool:KeepTipCache", Language: "go", StartLine: 4, EndLine: 4},
		{SymbolID: "go:pool:VerifySig", Language: "go", StartLine: 7, EndLine: 7},
		{SymbolID: "go:pool:CheckPerm", Language: "go", StartLine: 10, EndLine: 10},
	}
	chunks, links := vector.ExtractDocConstraintsFromSource("pkg/pool/guard.go", []byte(src), syms)
	if len(chunks) != 3 || len(links) != 3 {
		t.Fatalf("expected 3 CJK constraint chunks & 3 links, got chunks=%d links=%d", len(chunks), len(links))
	}
}

func TestCrossFeatureReranker_NegatedTermsAndHomonymSeparation(t *testing.T) {
	ctx := context.Background()
	rr := vector.NewCrossFeatureReranker()

	// 1. Explicit NegatedTerms on candidates applies 0.45x penalty when positive domain terms are lacking.
	negTerms := []string{"fencing", "cart", "재고", "물류"}
	cands := []vector.RerankCandidate{
		{
			ID:           "homonym",
			Title:        "Fencing cart inventory",
			Body:         "Fencing foil cart and 재고 물류 stock handling.",
			BaseScore:    0.90,
			SourceKind:   "doc",
			NegatedTerms: negTerms,
		},
		{
			ID:           "positive",
			Title:        "JWT authentication token signature",
			Body:         "Validates JWT authentication token signature and expiration.",
			BaseScore:    0.72,
			SourceKind:   "doc",
			NegatedTerms: negTerms,
		},
	}
	out, err := rr.Rerank(ctx, "JWT authentication token signature", cands, 2)
	if err != nil {
		t.Fatalf("Rerank explicit NegatedTerms: %v", err)
	}
	if len(out) != 2 || out[0].ID != "positive" {
		t.Fatalf("expected positive ranked #1 over negated homonym, got %+v", out)
	}
	// Verify crisp 0.45x penalty kept homonym score strictly below 0.45 * (0.72*0.90 + 0.28*1.0).
	maxPenalized := 0.45 * (0.72*0.90 + 0.28*1.0)
	if out[1].BaseScore > maxPenalized+1e-9 {
		t.Fatalf("homonym score = %.4f, expected <= %.4f (0.45x penalty)", out[1].BaseScore, maxPenalized)
	}

	// 2. Fallback negated cue clause extraction when candidate NegatedTerms is empty (EN + KO).
	enCueOut, err := rr.Rerank(ctx, "JWT authentication token, not fencing cart", []vector.RerankCandidate{
		{
			ID:         "homonym-en",
			Title:      "Fencing cart dispatch",
			Body:       "Handles fencing cart checkout.",
			BaseScore:  0.90,
			SourceKind: "code",
		},
		{
			ID:         "positive-en",
			Title:      "JWT authentication token",
			Body:       "Verifies JWT authentication token claims.",
			BaseScore:  0.70,
			SourceKind: "code",
		},
	}, 2)
	if err != nil {
		t.Fatalf("Rerank EN cue: %v", err)
	}
	if len(enCueOut) != 2 || enCueOut[0].ID != "positive-en" {
		t.Fatalf("expected positive-en #1 via EN negated cue extraction, got %+v", enCueOut)
	}

	koCueOut, err := rr.Rerank(ctx, "재고 물류 말고 결제 정산 트랜잭션", []vector.RerankCandidate{
		{
			ID:         "homonym-ko",
			Title:      "재고 물류 창고",
			Body:       "재고 수량과 물류 배차 관리.",
			BaseScore:  0.88,
			SourceKind: "doc",
		},
		{
			ID:         "positive-ko",
			Title:      "결제 정산 트랜잭션",
			Body:       "결제 정산 트랜잭션 무결성 검증.",
			BaseScore:  0.68,
			SourceKind: "doc",
		},
	}, 2)
	if err != nil {
		t.Fatalf("Rerank KO cue: %v", err)
	}
	if len(koCueOut) != 2 || koCueOut[0].ID != "positive-ko" {
		t.Fatalf("expected positive-ko #1 via KO negated cue extraction, got %+v", koCueOut)
	}

	// 3. Contrast doc carrying distinct positive domain terms beats partial-overlap homonym.
	contrastOut, err := rr.Rerank(ctx, "JWT signature verification, not oauth", []vector.RerankCandidate{
		{
			ID:         "homonym-partial",
			Title:      "OAuth verification helper",
			Body:       "OAuth token verification flow.",
			BaseScore:  0.82,
			SourceKind: "doc",
		},
		{
			ID:         "contrast-positive",
			Title:      "JWT signature verification policy",
			Body:       "Use JWT signature verification instead of oauth.",
			BaseScore:  0.76,
			SourceKind: "adr",
		},
	}, 2)
	if err != nil {
		t.Fatalf("Rerank contrast: %v", err)
	}
	if len(contrastOut) != 2 || contrastOut[0].ID != "contrast-positive" {
		t.Fatalf("expected contrast-positive #1 over partial homonym, got %+v", contrastOut)
	}

	// 4. Bridge.SearchHybrid with EnableDefaultRerank=true (keeping NewBridge default reranker == nil).
	_, br := openTestBridge(t)
	if br.Reranker() != nil {
		t.Fatalf("expected NewBridge default Reranker() == nil, got %v", br.Reranker())
	}
	if err := br.IndexChunks(ctx, []model.VectorChunk{
		{
			ChunkID:    "doc:fencing-homonym",
			SourceKind: "doc",
			Language:   "go",
			Title:      "Fencing cart token service",
			BodyText:   "Fencing cart token allocation helper.",
			Verified:   true,
		},
		{
			ChunkID:    "doc:jwt-auth",
			SourceKind: "doc",
			Language:   "go",
			Title:      "JWT signature verification",
			BodyText:   "JWT signature token verification and expiry validation.",
			Verified:   true,
		},
	}, nil); err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}
	hRes, err := br.SearchHybrid(ctx, "JWT signature token verification", vector.HybridSearchOptions{
		TopK:                2,
		QueryKind:           "mixed",
		NegatedTerms:        []string{"fencing", "cart"},
		VecAbstainFloor:     0.15,
		EnableDefaultRerank: true,
	})
	if err != nil {
		t.Fatalf("SearchHybrid EnableDefaultRerank: %v", err)
	}
	if hRes.Abstained || len(hRes.Hits) == 0 || hRes.Hits[0].Chunk.ChunkID != "doc:jwt-auth" {
		t.Fatalf("expected doc:jwt-auth #1 with EnableDefaultRerank=true, got %+v", hRes)
	}
}

func TestSearchHybrid_ScaleInvariantFTS5Abstention(t *testing.T) {
	ctx := context.Background()
	_, br := openTestBridge(t)

	const dims = 256
	orthoVec := make([]float32, dims)
	orthoVec[dims-1] = 1.0

	// Build a 50-chunk corpus with orthogonal dense vectors so lexical FTS5
	// abstention calibration is isolated cleanly.
	chunks := make([]model.VectorChunk, 0, 51)
	for i := 0; i < 49; i++ {
		chunks = append(chunks, model.VectorChunk{
			ChunkID:    fmt.Sprintf("bg:chunk-%02d", i),
			SourceKind: "code",
			Language:   "go",
			Title:      fmt.Sprintf("ConsensusBatchWorker%02d", i),
			BodyText:   fmt.Sprintf("Handles epoch checkpointing and state root persistence #%d.", i),
			SourcePath: fmt.Sprintf("pkg/consensus/worker_%02d.go", i),
			Verified:   true,
			EmbedModel: "local-hash-256",
			Dims:       dims,
			VecF32:     orthoVec,
		})
	}
	// Single stray keyword "stock" repeated to simulate high single-term BM25 in a larger corpus.
	chunks = append(chunks, model.VectorChunk{
		ChunkID:    "stray:stock",
		SourceKind: "doc",
		Language:   "go",
		Title:      "Stock dividend schedule",
		BodyText:   "stock stock stock inventory stock allocation stock ledger",
		SourcePath: "docs/stock.md",
		Verified:   true,
		EmbedModel: "local-hash-256",
		Dims:       dims,
		VecF32:     orthoVec,
	})
	if err := br.IndexChunks(ctx, chunks, nil); err != nil {
		t.Fatalf("IndexChunks 50-chunk corpus: %v", err)
	}

	const longOutOfDomainQuery = "Where is the GraphQL subscription resolver that streams real-time stock ticker candlesticks over WebSocket?"

	// (a) Single stray token ("stock") out of >= 4 meaningful query tokens must be
	// dampened by 0.25x and abstain cleanly under default LexAbstainFloor=9.0.
	abstainRes, err := br.SearchHybrid(ctx, longOutOfDomainQuery, vector.HybridSearchOptions{
		TopK:      5,
		QueryKind: "nl",
	})
	if err != nil {
		t.Fatalf("SearchHybrid stray token: %v", err)
	}
	if !abstainRes.Abstained || abstainRes.Confidence != "none" || len(abstainRes.Hits) != 0 {
		t.Fatalf("expected Abstained=true for single stray token in 50-chunk corpus, got %+v", abstainRes)
	}
	if abstainRes.RawMaxLex >= 9.0 {
		t.Fatalf("expected dampened RawMaxLex < 9.0, got %.4f", abstainRes.RawMaxLex)
	}

	// (b) A genuine 2+ token lexical match in the same 50-chunk corpus clears
	// default abstention (LexAbstainFloor=9.0) cleanly.
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "real:graphql-sub",
		SourceKind: "code",
		Language:   "go",
		Title:      "GraphQL subscription resolver",
		BodyText:   "GraphQL subscription resolver streams real-time stock ticker candlesticks over WebSocket.",
		SourcePath: "pkg/api/subscription.go",
		Verified:   true,
		EmbedModel: "local-hash-256",
		Dims:       dims,
		VecF32:     orthoVec,
	}, nil); err != nil {
		t.Fatalf("IndexChunk genuine match: %v", err)
	}

	hitRes, err := br.SearchHybrid(ctx, longOutOfDomainQuery, vector.HybridSearchOptions{
		TopK:                  5,
		QueryKind:             "nl",
		RationaleReserveSlots: -1,
	})
	if err != nil {
		t.Fatalf("SearchHybrid genuine match: %v", err)
	}
	if hitRes.Abstained || len(hitRes.Hits) == 0 {
		t.Fatalf("expected non-abstained hits for genuine multi-token lexical match, got %+v", hitRes)
	}
	if hitRes.Hits[0].Chunk.ChunkID != "real:graphql-sub" {
		t.Fatalf("top hit = %q, want real:graphql-sub", hitRes.Hits[0].Chunk.ChunkID)
	}
	if hitRes.RawMaxLex < 9.0 {
		t.Fatalf("expected undampened RawMaxLex >= 9.0, got %.4f", hitRes.RawMaxLex)
	}
}

func TestFuseHybridWithMeta_CrossArchFMADeterminism(t *testing.T) {
	alpha := 0.85
	out := vector.FuseHybridWithMeta(
		map[string]float64{"sym:a": 1.15},
		nil,
		map[string]float64{"sym:a": 0.75},
		"exact",
		map[string]vector.CandidateMeta{
			"sym:a": {FilePath: "pkg/a.go", Provenance: model.TierCompilerVerified},
		},
		vector.FusionOptions{
			OverrideAlpha: &alpha,
			MaxPerFile:    6,
		},
	)
	if len(out) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(out))
	}
	// Exact IEEE-754 bit pattern without FMA contraction:
	// float64((1.0-0.20)*float64(0.85*1.0)) + float64(0.20*1.0) + float64(0.03*1.0) = 0x3fed1eb851eb8520.
	const wantBits uint64 = 0x3fed1eb851eb8520
	if gotBits := math.Float64bits(out[0].Score); gotBits != wantBits {
		t.Fatalf("FuseHybridWithMeta Score bits = %#x (%.20g), want %#x (FMA drift detected)", gotBits, out[0].Score, wantBits)
	}
}
