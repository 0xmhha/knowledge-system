package composer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

func TestComputeImpactPagination_OverflowAndBounds(t *testing.T) {
	cases := []struct {
		name      string
		totalRels int
		offset    int
		limit     int
		wantOff   int
		wantEnd   int
	}{
		{name: "normal page", totalRels: 12, offset: 4, limit: 4, wantOff: 4, wantEnd: 8},
		{name: "limit zero unbounded", totalRels: 12, offset: 0, limit: 0, wantOff: 0, wantEnd: 12},
		{name: "limit MaxInt with offset 1", totalRels: 12, offset: 1, limit: math.MaxInt, wantOff: 1, wantEnd: 12},
		{name: "offset MaxInt limit MaxInt", totalRels: 12, offset: math.MaxInt, limit: math.MaxInt, wantOff: 12, wantEnd: 12},
		{name: "offset MaxInt limit 5", totalRels: 12, offset: math.MaxInt, limit: 5, wantOff: 12, wantEnd: 12},
		{name: "negative offset and limit", totalRels: 12, offset: -5, limit: -10, wantOff: 0, wantEnd: 12},
		{name: "large slice caps limit at 500", totalRels: 1000, offset: 1, limit: math.MaxInt, wantOff: 1, wantEnd: 501},
		{name: "very large slice caps offset at 100000 and limit at 500", totalRels: 200000, offset: math.MaxInt, limit: math.MaxInt, wantOff: 100000, wantEnd: 100500},
		{name: "zero totalRels", totalRels: 0, offset: 5, limit: 5, wantOff: 0, wantEnd: 0},
		{name: "negative totalRels", totalRels: -3, offset: 1, limit: 1, wantOff: 0, wantEnd: 0},
		{name: "MinInt offset and limit", totalRels: 12, offset: math.MinInt, limit: math.MinInt, wantOff: 0, wantEnd: 12},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			off, end := computeImpactPagination(tc.totalRels, tc.offset, tc.limit)
			if off != tc.wantOff || end != tc.wantEnd {
				t.Fatalf("computeImpactPagination(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tc.totalRels, tc.offset, tc.limit, off, end, tc.wantOff, tc.wantEnd)
			}
			if tc.totalRels >= 0 && (off < 0 || off > end || end > tc.totalRels) {
				t.Fatalf("invalid slice bounds [%d:%d] for len=%d", off, end, tc.totalRels)
			}
		})
	}
}

func FuzzImpactPagination(f *testing.F) {
	seeds := [][3]int{
		{12, 1, math.MaxInt},
		{12, math.MaxInt, math.MaxInt},
		{1000, -5, 500},
		{0, 0, 0},
		{200000, 100000, 501},
		{5, math.MinInt, math.MinInt},
		{-1, 10, 20},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1], s[2])
	}
	f.Fuzz(func(t *testing.T, totalRels, reqOffset, reqLimit int) {
		off, end := computeImpactPagination(totalRels, reqOffset, reqLimit)
		if totalRels <= 0 {
			if off != 0 || end != 0 {
				t.Fatalf("expected (0, 0) for totalRels=%d, got (%d, %d)", totalRels, off, end)
			}
			return
		}
		if off < 0 || off > end || end > totalRels {
			t.Fatalf("out-of-bounds [%d:%d] for totalRels=%d", off, end, totalRels)
		}
		if off > maxPaginationOffset {
			t.Fatalf("offset %d exceeded maxPaginationOffset %d", off, maxPaginationOffset)
		}
		if reqLimit > 0 && end-off > maxResultLimit {
			t.Fatalf("page size %d exceeded maxResultLimit %d", end-off, maxResultLimit)
		}
	})
}

func TestNormalizeHelpers(t *testing.T) {
	if got := normalizeBudget(0, 2800); got != 2800 {
		t.Fatalf("normalizeBudget(0, 2800) = %d, want 2800", got)
	}
	if got := normalizeBudget(-5, 2800); got != 2800 {
		t.Fatalf("normalizeBudget(-5, 2800) = %d, want 2800", got)
	}
	if got := normalizeBudget(200, 2800); got != 200 {
		t.Fatalf("normalizeBudget(200, 2800) = %d, want 200", got)
	}
	if got := normalizeBudget(math.MaxInt, 2800); got != maxBudgetTokens {
		t.Fatalf("normalizeBudget(MaxInt, 2800) = %d, want %d", got, maxBudgetTokens)
	}

	if got := normalizeDepth(0, 3); got != 3 {
		t.Fatalf("normalizeDepth(0, 3) = %d, want 3", got)
	}
	if got := normalizeDepth(-5, 3); got != 3 {
		t.Fatalf("normalizeDepth(-5, 3) = %d, want 3", got)
	}
	if got := normalizeDepth(1, 3); got != 1 {
		t.Fatalf("normalizeDepth(1, 3) = %d, want 1", got)
	}
	if got := normalizeDepth(math.MaxInt, 3); got != maxTraversalDepth {
		t.Fatalf("normalizeDepth(MaxInt, 3) = %d, want %d", got, maxTraversalDepth)
	}

	if got := normalizeLimit(0, 20); got != 20 {
		t.Fatalf("normalizeLimit(0, 20) = %d, want 20", got)
	}
	if got := normalizeLimit(-5, 20); got != 20 {
		t.Fatalf("normalizeLimit(-5, 20) = %d, want 20", got)
	}
	if got := normalizeLimit(5, 20); got != 5 {
		t.Fatalf("normalizeLimit(5, 20) = %d, want 5", got)
	}
	if got := normalizeLimit(math.MaxInt, 20); got != maxResultLimit {
		t.Fatalf("normalizeLimit(MaxInt, 20) = %d, want %d", got, maxResultLimit)
	}
}

func buildMiniBoundsEngine(t *testing.T) (*sqlite.Store, *Engine) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "bounds-test", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	var blobs []model.FileBlob
	fTarget := identity.FileID(vg, "pkg/core.go")
	targetSrc := "package pkg\nfunc Core() {}\n"
	blobs = append(blobs, model.FileBlob{
		FileID: fTarget, ViewGen: vg, FilePath: "pkg/core.go", Language: "go", Layer: model.LayerProduction, Content: []byte(targetSrc),
	})

	idTarget := "go:pkg:Core"
	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idTarget), ViewGen: vg, SymbolID: idTarget, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Core", SimpleName: "Core", QualifiedName: "pkg.Core", FileID: fTarget,
			StartLine: 2, EndLine: 2, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
	}
	var edges []model.Edge
	postings := make(map[[3]byte][]uint32)
	addTrigrams := func(docID uint32, src string) {
		low := strings.ToLower(src)
		for i := 0; i <= len(low)-3; i++ {
			tri := [3]byte{low[i], low[i+1], low[i+2]}
			if tri[0] == ' ' && tri[1] == ' ' && tri[2] == ' ' {
				continue
			}
			lst := postings[tri]
			if len(lst) == 0 || lst[len(lst)-1] != docID {
				postings[tri] = append(lst, docID)
			}
		}
	}
	addTrigrams(0, targetSrc)

	const numCallers = 12
	for i := 0; i < numCallers; i++ {
		p := fmt.Sprintf("pkg/caller%02d.go", i)
		fid := identity.FileID(vg, p)
		cSrc := fmt.Sprintf("package pkg\nfunc Caller%02d() {\n\tCore()\n}\n", i)
		blobs = append(blobs, model.FileBlob{
			FileID: fid, ViewGen: vg, FilePath: p, Language: "go", Layer: model.LayerProduction, Content: []byte(cSrc),
		})
		addTrigrams(uint32(i+1), cSrc)
		cid := fmt.Sprintf("go:pkg:Caller%02d", i)
		syms = append(syms, model.Symbol{
			SymPK: identity.SymPK(cid), ViewGen: vg, SymbolID: cid, Language: "go", Kind: "callable", LangKind: "Function",
			Name: fmt.Sprintf("Caller%02d", i), SimpleName: fmt.Sprintf("Caller%02d", i), QualifiedName: fmt.Sprintf("pkg.Caller%02d", i),
			FileID: fid, StartLine: 2, EndLine: 4, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		})
		edges = append(edges, model.Edge{
			ViewGen: vg, SrcPK: identity.SymPK(cid), DstPK: identity.SymPK(idTarget),
			KindID: model.EdgeCalls, Line: 3, Provenance: model.TierCompilerVerified,
		})
	}

	if err := st.InsertFileBlobs(blobs); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	var triRows []sqlite.FileTrigram
	for tri, ids := range postings {
		triRows = append(triRows, sqlite.FileTrigram{ViewGen: vg, Layer: 0, Trigram: tri, PostingRoaring: trigram.EncodePostings(ids)})
	}
	if err := st.InsertFileTrigrams(triRows); err != nil {
		t.Fatalf("InsertFileTrigrams: %v", err)
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(graph.ComputeReachIndex(vg, syms, edges, graph.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	eng, err := NewEngine(st, nil, Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return st, eng
}

func TestComposerDefensiveBounds_AndValidation(t *testing.T) {
	ctx := context.Background()
	st, eng := buildMiniBoundsEngine(t)

	// Extreme numeric inputs must never panic and must clamp safely.
	impCases := []struct {
		name     string
		req      ImpactRequest
		wantMode string
		wantRels int
	}{
		{
			name:     "limit MaxInt offset 1",
			req:      ImpactRequest{Target: "pkg.Core", Depth: 1, Offset: 1, Limit: math.MaxInt, BudgetTokens: math.MaxInt},
			wantMode: "d1",
			wantRels: 11,
		},
		{
			name:     "offset MaxInt limit MaxInt",
			req:      ImpactRequest{Target: "pkg.Core", Depth: 1, Offset: math.MaxInt, Limit: math.MaxInt},
			wantMode: "d1",
			wantRels: 0,
		},
		{
			name:     "depth 1e9 clamps to d8",
			req:      ImpactRequest{Target: "pkg.Core", Depth: 1_000_000_000, BudgetTokens: 1_000_000},
			wantMode: "d8",
			wantRels: 12,
		},
		{
			name:     "negative depth and negative offset/limit",
			req:      ImpactRequest{Target: "pkg.Core", Depth: -5, Offset: -5, Limit: -5, BudgetTokens: -5},
			wantMode: "d3",
			wantRels: 12,
		},
	}

	for _, tc := range impCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eng.ComputeImpact(ctx, tc.req)
			if err != nil {
				t.Fatalf("ComputeImpact: %v", err)
			}
			if res.Card.Header.Mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", res.Card.Header.Mode, tc.wantMode)
			}
			if len(res.Card.Relations) != tc.wantRels {
				t.Fatalf("relations len = %d, want %d", len(res.Card.Relations), tc.wantRels)
			}
			if res.Card.Header.BudgetTokens > maxBudgetTokens {
				t.Fatalf("budget tokens %d exceeded cap %d", res.Card.Header.BudgetTokens, maxBudgetTokens)
			}
		})
	}

	// ComposeContext with huge MaxCore and BudgetTokens must not overflow or OOM.
	ctxRes, err := eng.ComposeContext(ctx, ContextRequest{
		Query:        "pkg.Core",
		MaxCore:      math.MaxInt,
		BudgetTokens: math.MaxInt,
	})
	if err != nil {
		t.Fatalf("ComposeContext extreme MaxCore/Budget: %v", err)
	}
	if ctxRes.BudgetTokens != maxBudgetTokens {
		t.Fatalf("BudgetTokens = %d, want %d", ctxRes.BudgetTokens, maxBudgetTokens)
	}

	// Locate with huge Limit must not OOM.
	locRes, err := eng.Locate(ctx, LocateRequest{
		Query:        "Core",
		Kind:         "exact",
		Limit:        math.MaxInt,
		BudgetTokens: math.MaxInt,
	})
	if err != nil || locRes.Abstained {
		t.Fatalf("Locate extreme Limit: err=%v abstained=%v", err, locRes.Abstained)
	}

	// TraceFlow with huge Depth must clamp to 8 without panic.
	flowRes, err := eng.TraceFlow(ctx, FlowRequest{
		From:         "pkg.Caller00",
		To:           "pkg.Core",
		Depth:        math.MaxInt,
		BudgetTokens: math.MaxInt,
	})
	if err != nil {
		t.Fatalf("TraceFlow extreme Depth: %v", err)
	}
	if _, err := wire.Decode(flowRes.CKX1); err != nil {
		t.Fatalf("wire.Decode(flow): %v", err)
	}

	// Oversized query/target/from/to/regex inputs must be rejected cleanly.
	tooBigQuery := strings.Repeat("a", maxQueryBytes+1)
	tooBigRegex := strings.Repeat("a", maxRegexPatternBytes+1)
	exactMaxQuery := strings.Repeat("a", maxQueryBytes)
	exactMaxRegex := strings.Repeat("a", maxRegexPatternBytes)

	if _, err := eng.Locate(ctx, LocateRequest{Query: tooBigQuery}); err == nil {
		t.Fatal("expected Locate error for >8192 byte query")
	}
	if _, err := eng.Locate(ctx, LocateRequest{Query: tooBigRegex, Kind: "regex"}); err == nil {
		t.Fatal("expected Locate error for >1024 byte regex pattern")
	}
	if _, err := eng.Locate(ctx, LocateRequest{Query: "regex:" + tooBigRegex}); err == nil {
		t.Fatal("expected Locate error for >1024 byte regex: prefix pattern")
	}
	if _, err := eng.Locate(ctx, LocateRequest{Query: "^" + strings.Repeat("a", maxRegexPatternBytes) + "$"}); err == nil {
		t.Fatal("expected Locate error for >1024 byte auto-detected regex")
	}
	if _, err := eng.Locate(ctx, LocateRequest{Query: exactMaxQuery, Kind: "exact"}); err != nil {
		t.Fatalf("exact 8192-byte non-regex query should not fail validation: %v", err)
	}
	if _, err := eng.Locate(ctx, LocateRequest{Query: exactMaxRegex, Kind: "regex"}); err != nil {
		t.Fatalf("exact 1024-byte regex query should not fail validation: %v", err)
	}

	if _, err := eng.ComposeContext(ctx, ContextRequest{Query: tooBigQuery}); err == nil {
		t.Fatal("expected ComposeContext error for >8192 byte query")
	}
	if _, err := eng.ComposeContext(ctx, ContextRequest{Query: tooBigRegex, Mode: "regex"}); err == nil {
		t.Fatal("expected ComposeContext error for >1024 byte regex")
	}
	if _, err := eng.TraceFlow(ctx, FlowRequest{From: tooBigQuery}); err == nil {
		t.Fatal("expected TraceFlow error for >8192 byte from")
	}
	if _, err := eng.TraceFlow(ctx, FlowRequest{From: "pkg.Caller00", To: tooBigQuery}); err == nil {
		t.Fatal("expected TraceFlow error for >8192 byte to")
	}
	if _, err := eng.ComputeImpact(ctx, ImpactRequest{Target: tooBigQuery}); err == nil {
		t.Fatal("expected ComputeImpact error for >8192 byte target")
	}
	if _, err := eng.VerifyLogic(ctx, VerifyLogicRequest{Query: tooBigQuery}); err == nil {
		t.Fatal("expected VerifyLogic error for >8192 byte query")
	}
	if _, err := eng.GetRationale(ctx, RationaleRequest{Target: tooBigQuery}); err == nil {
		t.Fatal("expected GetRationale error for >8192 byte target")
	}

	// Regex trigram path and warmed Engine methods must respect context cancellation/deadline.
	vc, err := eng.getCache(ctx)
	if err != nil {
		t.Fatalf("getCache: %v", err)
	}
	if _, err := vc.matchRegexViaTrigrams(ctx, st, tooBigRegex, model.LayerProduction, 10); err == nil {
		t.Fatal("expected matchRegexViaTrigrams error for >1024 byte pattern")
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := vc.matchRegexViaTrigrams(canceledCtx, st, "Core", model.LayerProduction, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("matchRegexViaTrigrams canceled err = %v, want context.Canceled", err)
	}

	expiredCtx, expCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer expCancel()
	if _, err := vc.matchRegexViaTrigrams(expiredCtx, st, "Core", model.LayerProduction, 10); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("matchRegexViaTrigrams deadline err = %v, want context.DeadlineExceeded", err)
	}

	if _, err := eng.Locate(canceledCtx, LocateRequest{Query: "Core", Kind: "exact"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Locate canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.ComposeContext(canceledCtx, ContextRequest{Query: "Core"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ComposeContext canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.TraceFlow(canceledCtx, FlowRequest{From: "pkg.Caller00"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("TraceFlow canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.ComputeImpact(canceledCtx, ImpactRequest{Target: "pkg.Core"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ComputeImpact canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.VerifyLogic(canceledCtx, VerifyLogicRequest{Query: "Core"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyLogic canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.GetRationale(canceledCtx, RationaleRequest{Target: "Core"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetRationale canceled err = %v, want context.Canceled", err)
	}
	if _, err := eng.WorkspaceInfo(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WorkspaceInfo canceled err = %v, want context.Canceled", err)
	}
}
