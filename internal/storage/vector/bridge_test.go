package vector_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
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
