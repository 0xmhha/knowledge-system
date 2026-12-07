package composer_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/mcp/wire"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/retrieval/trigram"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

func buildSyntheticWorkspace(t *testing.T) (*sqlite.Store, *vector.Bridge, *composer.Engine) {
	t.Helper()
	ctx := context.Background()

	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	if err := st.InsertBuildConfig(model.BuildConfig{
		ConfigBit:   0,
		ConfigID:    "linux-amd64-test",
		BuildSystem: "go",
		ScopeDigest: "v1",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	txpoolSrc := `package txpool

import "sync"

// TxPool maintains cached priority tips.
// Domain Constraint #132 (verified): NEVER delete tipCache unconditionally on reset.
type TxPool struct {
	mu      sync.Mutex
	tipCache map[string]uint64
	hooks   []func()
}

// ReorgReset updates tipCache on chain reorganization.
func (p *TxPool) ReorgReset(baseFeeChanged bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !baseFeeChanged {
		return
	}
	for _, h := range p.hooks {
		h()
	}
}

func (p *TxPool) PromoteExecutables() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ReorgReset(false)
}
`
	dispatchSrc := `package dispatch

type Engine interface {
	VerifyHeader(h uint64) error
}

type LiveBFT struct{}

func (LiveBFT) VerifyHeader(h uint64) error {
	return nil
}

type UnusedMockEngine struct{}

func (UnusedMockEngine) VerifyHeader(h uint64) error {
	return nil
}

func ProcessBlock(eng Engine, h uint64) error {
	return eng.VerifyHeader(h)
}
`
	testSrc := `package txpool_test

import "testing"

func TestTxPoolReorgReset(t *testing.T) {
	// calls ReorgReset in test layer
}
`

	fTx := identity.FileID(vg, "pkg/txpool/txpool.go")
	fDisp := identity.FileID(vg, "pkg/dispatch/engine.go")
	fTest := identity.FileID(vg, "pkg/txpool/txpool_test.go")

	blobs := []model.FileBlob{
		{FileID: fTx, ViewGen: vg, FilePath: "pkg/txpool/txpool.go", Language: "go", Layer: model.LayerProduction, Content: []byte(txpoolSrc)},
		{FileID: fDisp, ViewGen: vg, FilePath: "pkg/dispatch/engine.go", Language: "go", Layer: model.LayerProduction, Content: []byte(dispatchSrc)},
		{FileID: fTest, ViewGen: vg, FilePath: "pkg/txpool/txpool_test.go", Language: "go", Layer: model.LayerTest, Content: []byte(testSrc)},
	}
	if err := st.InsertFileBlobs(blobs); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	// Build lowercased ASCII file_trigrams ordered by file_id ASC per layer (matching migrate_from_v1.go).
	buildLayerTrigrams := func(layer int, list []model.FileBlob) {
		sorted := append([]model.FileBlob(nil), list...)
		if len(sorted) == 2 && sorted[0].FileID > sorted[1].FileID {
			sorted[0], sorted[1] = sorted[1], sorted[0]
		}
		postings := make(map[[3]byte][]uint32)
		for docID, fb := range sorted {
			low := strings.ToLower(string(fb.Content))
			for i := 0; i <= len(low)-3; i++ {
				tri := [3]byte{low[i], low[i+1], low[i+2]}
				if tri[0] == ' ' && tri[1] == ' ' && tri[2] == ' ' {
					continue
				}
				lst := postings[tri]
				if len(lst) == 0 || lst[len(lst)-1] != uint32(docID) {
					postings[tri] = append(lst, uint32(docID))
				}
			}
		}
		var rows []sqlite.FileTrigram
		for tri, ids := range postings {
			rows = append(rows, sqlite.FileTrigram{
				ViewGen:        vg,
				Layer:          layer,
				Trigram:        tri,
				PostingRoaring: trigram.EncodePostings(ids),
			})
		}
		if err := st.InsertFileTrigrams(rows); err != nil {
			t.Fatalf("InsertFileTrigrams: %v", err)
		}
	}
	buildLayerTrigrams(0, blobs[:2])
	buildLayerTrigrams(1, blobs[2:])

	// Symbols.
	idPool := "go:example.com/app/pkg/txpool:TxPool"
	idReorg := "go:example.com/app/pkg/txpool:(*TxPool).ReorgReset"
	idPromote := "go:example.com/app/pkg/txpool:(*TxPool).PromoteExecutables"
	idIface := "go:example.com/app/pkg/dispatch:Engine.VerifyHeader"
	idLive := "go:example.com/app/pkg/dispatch:(LiveBFT).VerifyHeader"
	idMock := "go:example.com/app/pkg/dispatch:(UnusedMockEngine).VerifyHeader"
	idProc := "go:example.com/app/pkg/dispatch:ProcessBlock"
	idTest := "go:example.com/app/pkg/txpool_test:TestTxPoolReorgReset"

	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idPool), ViewGen: vg, SymbolID: idPool, Language: "go", Kind: "type", LangKind: "Struct",
			Name: "TxPool", SimpleName: "TxPool", QualifiedName: "txpool.TxPool", FileID: fTx,
			StartLine: 7, EndLine: 11, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idReorg), ViewGen: vg, SymbolID: idReorg, Language: "go", Kind: "callable", LangKind: "Method",
			Name: "ReorgReset", SimpleName: "ReorgReset", QualifiedName: "txpool.(*TxPool).ReorgReset", FileID: fTx,
			StartLine: 14, EndLine: 24, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func (p *TxPool) ReorgReset(baseFeeChanged bool)", DocSummary: "ReorgReset updates tipCache on chain reorganization.",
		},
		{
			SymPK: identity.SymPK(idPromote), ViewGen: vg, SymbolID: idPromote, Language: "go", Kind: "callable", LangKind: "Method",
			Name: "PromoteExecutables", SimpleName: "PromoteExecutables", QualifiedName: "txpool.(*TxPool).PromoteExecutables", FileID: fTx,
			StartLine: 26, EndLine: 30, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func (p *TxPool) PromoteExecutables()",
		},
		{
			SymPK: identity.SymPK(idIface), ViewGen: vg, SymbolID: idIface, Language: "go", Kind: "callable", LangKind: "InterfaceMethod",
			Name: "VerifyHeader", SimpleName: "VerifyHeader", QualifiedName: "dispatch.Engine.VerifyHeader", FileID: fDisp,
			StartLine: 4, EndLine: 4, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idLive), ViewGen: vg, SymbolID: idLive, Language: "go", Kind: "callable", LangKind: "Method",
			Name: "VerifyHeader", SimpleName: "VerifyHeader", QualifiedName: "dispatch.(LiveBFT).VerifyHeader", FileID: fDisp,
			StartLine: 9, EndLine: 11, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idMock), ViewGen: vg, SymbolID: idMock, Language: "go", Kind: "callable", LangKind: "Method",
			Name: "VerifyHeader", SimpleName: "VerifyHeader", QualifiedName: "dispatch.(UnusedMockEngine).VerifyHeader", FileID: fDisp,
			StartLine: 15, EndLine: 17, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idProc), ViewGen: vg, SymbolID: idProc, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "ProcessBlock", SimpleName: "ProcessBlock", QualifiedName: "dispatch.ProcessBlock", FileID: fDisp,
			StartLine: 19, EndLine: 21, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idTest), ViewGen: vg, SymbolID: idTest, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "TestTxPoolReorgReset", SimpleName: "TestTxPoolReorgReset", QualifiedName: "txpool_test.TestTxPoolReorgReset", FileID: fTest,
			StartLine: 5, EndLine: 7, Layer: model.LayerTest, Provenance: model.TierCompilerVerified,
		},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	edges := []model.Edge{
		{ViewGen: vg, SrcPK: identity.SymPK(idPromote), DstPK: identity.SymPK(idReorg), KindID: model.EdgeCalls, Line: 29, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: identity.SymPK(idTest), DstPK: identity.SymPK(idReorg), KindID: model.EdgeTests, Line: 6, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
		{ViewGen: vg, SrcPK: identity.SymPK(idProc), DstPK: identity.SymPK(idIface), KindID: model.EdgeInvokes, Line: 20, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: identity.SymPK(idIface), DstPK: identity.SymPK(idLive), KindID: model.EdgeDispatchesTo, Line: 4, Provenance: model.TierStaticFlow, DispatchKind: "vta"},
		{ViewGen: vg, SrcPK: identity.SymPK(idIface), DstPK: identity.SymPK(idMock), KindID: model.EdgeDispatchesTo, Line: 4, Provenance: model.TierTypeHierarchy, DispatchKind: "type_hierarchy"},
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}

	// Precompute reach_index.
	reach := score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())
	if err := st.InsertReachEntries(reach); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}

	// Safety findings & unresolved refs.
	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{
			ViewGen: vg, SymPK: identity.SymPK(idReorg), Category: "logic",
			RuleID: "UNGUARDED_STATE_MUTATION", Severity: "high", FileLine: 17,
			EvidenceJSON: "missing baseFeeChanged cache invalidation", Provenance: model.TierStaticFlow,
		},
	}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}
	if err := st.InsertUnresolvedRefs([]model.UnresolvedRef{
		{ViewGen: vg, SrcPK: identity.SymPK(idReorg), Line: 21, WrittenTarget: "p.hooks", Reason: "dynamic"},
	}); err != nil {
		t.Fatalf("InsertUnresolvedRefs: %v", err)
	}

	// 3NF ChangeRequest + SymbolChange.
	prNum := 74
	if err := st.InsertChangeRequests([]model.ChangeRequest{
		{
			CRID: "pr:app#74", Repo: "app", PRNumber: &prNum,
			Title: "Preserve deterministic nonce ordering under reorg",
			IntentSummary: "Retain per-tx tips across normal re-injections.",
			IntentSource: "pr", CommittedAt: 1700000000,
		},
	}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}
	if err := st.InsertSymbolChanges([]model.SymbolChange{
		{SymbolID: idReorg, CRID: "pr:app#74", ChangeKind: "modified", LinesDelta: 8},
	}); err != nil {
		t.Fatalf("InsertSymbolChanges: %v", err)
	}

	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	bridge := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	// Extract doc constraints (Domain Constraint #132) from txpoolSrc.
	chunks, links := vector.ExtractDocConstraintsFromSource("pkg/txpool/txpool.go", []byte(txpoolSrc), syms[:3])
	if len(chunks) == 0 {
		t.Fatalf("expected ExtractDocConstraintsFromSource to extract Domain Constraint #132")
	}
	for _, ch := range chunks {
		var chLinks []model.ChunkSymbolLink
		for _, l := range links {
			if l.ChunkID == ch.ChunkID {
				chLinks = append(chLinks, l)
			}
		}
		if err := bridge.IndexChunk(ctx, ch, chLinks); err != nil {
			t.Fatalf("IndexChunk: %v", err)
		}
	}

	eng, err := composer.NewEngine(st, bridge, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return st, bridge, eng
}

func TestComposeContext_SingleTurnCardAndConstraints(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	ctx := context.Background()

	res, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query:        "(*TxPool).ReorgReset",
		BudgetTokens: 2800,
	})
	if err != nil {
		t.Fatalf("ComposeContext: %v", err)
	}
	if res.Abstained {
		t.Fatalf("unexpected abstention: %s", res.AbstainReason)
	}
	if len(res.CoreSymbols) == 0 || res.CoreSymbols[0].SimpleName != "ReorgReset" {
		t.Fatalf("CoreSymbols = %+v, want ReorgReset first", res.CoreSymbols)
	}
	if len(res.Alerts) == 0 || res.Alerts[0].RuleID != "UNGUARDED_STATE_MUTATION" {
		t.Fatalf("expected safety finding alert, got %+v", res.Alerts)
	}
	if len(res.Constraints) == 0 {
		t.Fatalf("expected Constraint #132 + PR #74, got none")
	}
	has132 := false
	for _, c := range res.Constraints {
		if strings.Contains(c.SourceID, "#132") || strings.Contains(c.Summary, "#132") {
			has132 = true
		}
	}
	if !has132 {
		t.Fatalf("expected Constraint #132 in %+v", res.Constraints)
	}
	if len(res.RelatedTests) != 1 || res.RelatedTests[0].QName == "" {
		t.Fatalf("expected isolated related_tests, got %+v", res.RelatedTests)
	}
	// Verify test symbol does NOT pollute core or relations.
	for _, cs := range res.CoreSymbols {
		if cs.Layer == model.LayerTest {
			t.Fatalf("test symbol leaked into core: %+v", cs)
		}
	}
	// Verify line-anchored body & CKX1 round-trip decode.
	if !strings.Contains(res.CKX1, "14| func (p *TxPool) ReorgReset") {
		t.Fatalf("missing line-anchored body in CKX1:\n%s", res.CKX1)
	}
	if !strings.Contains(res.CKX1, "p.hooks") {
		t.Fatalf("expected unresolved_refs in # UNKNOWNS:\n%s", res.CKX1)
	}
	doc, err := wire.Decode(res.CKX1)
	if err != nil {
		t.Fatalf("wire.Decode CKX1 failed: %v\n%s", err, res.CKX1)
	}
	if len(doc.Bodies) == 0 {
		t.Fatalf("expected Bodies in decoded CKX1")
	}
	if res.UsedTokens > 2800 {
		t.Fatalf("UsedTokens = %d > 2800", res.UsedTokens)
	}
}

func TestComposeContext_HonestAbstentionGate(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	res, err := eng.ComposeContext(context.Background(), composer.ContextRequest{
		Query: "SyncLegacyStateV9",
	})
	if err != nil {
		t.Fatalf("ComposeContext: %v", err)
	}
	if !res.Abstained {
		t.Fatalf("expected Abstained=true for nonexistent API SyncLegacyStateV9, got core=%+v", res.CoreSymbols)
	}
	if len(res.CoreSymbols) != 0 {
		t.Fatalf("expected 0 core symbols on abstention, got %+v", res.CoreSymbols)
	}
	if !strings.Contains(res.CKX1, "ABSTAINED") {
		t.Fatalf("expected ABSTAINED notice in CKX1, got:\n%s", res.CKX1)
	}
}

func TestLocate_TrigramRegexPrefilterAndCaseFold(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	res, err := eng.Locate(context.Background(), composer.LocateRequest{
		Query: `regex:Reorg[A-Z][a-z]+`,
	})
	if err != nil {
		t.Fatalf("Locate regex: %v", err)
	}
	if res.Abstained || len(res.Matches) == 0 {
		t.Fatalf("expected regex matches via file_trigrams, got abstained=%v matches=%d", res.Abstained, len(res.Matches))
	}
	foundTxPool := false
	for _, m := range res.Matches {
		if strings.Contains(m.Symbol.FilePath, "txpool.go") {
			foundTxPool = true
		}
	}
	if !foundTxPool {
		t.Fatalf("expected match in pkg/txpool/txpool.go, got %+v", res.Matches)
	}
}

func TestTraceFlow_VTADispatchExcludesCHA(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	res, err := eng.TraceFlow(context.Background(), composer.FlowRequest{
		From:      "dispatch.ProcessBlock",
		Direction: "forward",
		Depth:     3,
	})
	if err != nil {
		t.Fatalf("TraceFlow: %v", err)
	}
	if res.Abstained {
		t.Fatalf("unexpected abstention")
	}
	hasLive := false
	for _, e := range res.Edges {
		if strings.Contains(e.DstQName, "UnusedMockEngine") {
			t.Fatalf("CHA decoy UnusedMockEngine must be excluded when VTA exists: %+v", e)
		}
		if strings.Contains(e.DstQName, "LiveBFT") {
			hasLive = true
		}
	}
	if !hasLive {
		t.Fatalf("expected VTA dispatch target LiveBFT, got edges=%+v", res.Edges)
	}
}

func TestComputeImpact_Sub2msPrecomputedReach(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	ctx := context.Background()

	// Warm cache once, then measure 20 iterations.
	if _, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "(*TxPool).ReorgReset"}); err != nil {
		t.Fatalf("warm ComputeImpact: %v", err)
	}

	start := time.Now()
	const iters = 20
	var last *composer.ImpactResult
	for i := 0; i < iters; i++ {
		res, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "(*TxPool).ReorgReset"})
		if err != nil {
			t.Fatalf("ComputeImpact: %v", err)
		}
		last = res
	}
	avgMs := float64(time.Since(start).Microseconds()) / 1000.0 / iters
	if avgMs >= 2.0 {
		t.Fatalf("average ComputeImpact latency = %.3f ms, want < 2.0 ms", avgMs)
	}
	if len(last.D1Callers) == 0 || last.D1Callers[0].SimpleName != "PromoteExecutables" {
		t.Fatalf("expected D1 caller PromoteExecutables, got %+v", last.D1Callers)
	}
}

func TestVerifyLogic_GetRationale_WorkspaceInfo(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	ctx := context.Background()

	vres, err := eng.VerifyLogic(ctx, composer.VerifyLogicRequest{Query: "ReorgReset"})
	if err != nil {
		t.Fatalf("VerifyLogic: %v", err)
	}
	if len(vres.Alerts) == 0 || vres.Alerts[0].RuleID != "UNGUARDED_STATE_MUTATION" {
		t.Fatalf("VerifyLogic alerts = %+v", vres.Alerts)
	}

	rres, err := eng.GetRationale(ctx, composer.RationaleRequest{Target: "(*TxPool).ReorgReset", IncludeHistory: true})
	if err != nil {
		t.Fatalf("GetRationale: %v", err)
	}
	if len(rres.Constraints) == 0 || len(rres.History) == 0 {
		t.Fatalf("expected both constraints and history, got constraints=%+v history=%+v", rres.Constraints, rres.History)
	}

	rresNoHist, err := eng.GetRationale(ctx, composer.RationaleRequest{Target: "(*TxPool).ReorgReset", IncludeHistory: false})
	if err != nil {
		t.Fatalf("GetRationale(IncludeHistory=false): %v", err)
	}
	if len(rresNoHist.Constraints) == 0 {
		t.Fatalf("expected constraints when IncludeHistory=false, got none")
	}
	if len(rresNoHist.History) != 0 {
		t.Fatalf("expected 0 history items when IncludeHistory=false, got %+v", rresNoHist.History)
	}

	wres, err := eng.WorkspaceInfo(ctx)
	if err != nil {
		t.Fatalf("WorkspaceInfo: %v", err)
	}
	if wres.ViewGen <= 0 || wres.Stats.Symbols == 0 || wres.Stats.ReachEntries == 0 {
		t.Fatalf("unexpected WorkspaceInfo: %+v", wres)
	}
	if _, err := wire.Decode(wres.CKX1); err != nil {
		t.Fatalf("decode WorkspaceInfo CKX1: %v", err)
	}
}

func TestAbstention_TraceFlow_VerifyLogic_GetRationale_ValidCKX1(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	ctx := context.Background()

	// Both unknown API and test-only symbol (which yields empty production coreSyms) must
	// return Abstained=true with non-empty valid CKX1 passing wire.Decode.
	for _, query := range []string{"SyncLegacyStateV9", "TestTxPoolReorgReset", "no such symbol xyz999"} {
		fRes, err := eng.TraceFlow(ctx, composer.FlowRequest{From: query})
		if err != nil {
			t.Fatalf("TraceFlow(%s): %v", query, err)
		}
		if !fRes.Abstained || fRes.CKX1 == "" {
			t.Fatalf("TraceFlow(%s) expected Abstained=true and non-empty CKX1, got %+v", query, fRes)
		}
		if _, err := wire.Decode(fRes.CKX1); err != nil {
			t.Fatalf("TraceFlow(%s) wire.Decode: %v\n%s", query, err, fRes.CKX1)
		}

		vRes, err := eng.VerifyLogic(ctx, composer.VerifyLogicRequest{Query: query})
		if err != nil {
			t.Fatalf("VerifyLogic(%s): %v", query, err)
		}
		if !vRes.Abstained || vRes.CKX1 == "" {
			t.Fatalf("VerifyLogic(%s) expected Abstained=true and non-empty CKX1, got %+v", query, vRes)
		}
		if _, err := wire.Decode(vRes.CKX1); err != nil {
			t.Fatalf("VerifyLogic(%s) wire.Decode: %v\n%s", query, err, vRes.CKX1)
		}

		rRes, err := eng.GetRationale(ctx, composer.RationaleRequest{Target: query})
		if err != nil {
			t.Fatalf("GetRationale(%s): %v", query, err)
		}
		if !rRes.Abstained || rRes.CKX1 == "" {
			t.Fatalf("GetRationale(%s) expected Abstained=true and non-empty CKX1, got %+v", query, rRes)
		}
		if _, err := wire.Decode(rRes.CKX1); err != nil {
			t.Fatalf("GetRationale(%s) wire.Decode: %v\n%s", query, err, rRes.CKX1)
		}
	}
}

func TestImpactIncludeTestsFlag_And_LocateFTSSemanticKinds(t *testing.T) {
	_, _, eng := buildSyntheticWorkspace(t)
	ctx := context.Background()

	impNoTests, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "(*TxPool).ReorgReset", IncludeTests: false})
	if err != nil {
		t.Fatalf("ComputeImpact(IncludeTests=false): %v", err)
	}
	if len(impNoTests.RelatedTests) != 0 {
		t.Fatalf("expected 0 related_tests when IncludeTests=false, got %+v", impNoTests.RelatedTests)
	}

	impWithTests, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "(*TxPool).ReorgReset", IncludeTests: true})
	if err != nil {
		t.Fatalf("ComputeImpact(IncludeTests=true): %v", err)
	}
	if len(impWithTests.RelatedTests) == 0 {
		t.Fatalf("expected non-empty related_tests when IncludeTests=true")
	}

	ftsRes, err := eng.Locate(ctx, composer.LocateRequest{Query: "chain reorganization", Kind: "fts"})
	if err != nil {
		t.Fatalf("Locate(kind=fts): %v", err)
	}
	if ftsRes.Abstained || len(ftsRes.Matches) == 0 {
		t.Fatalf("expected FTS matches, got %+v", ftsRes)
	}

	semRes, err := eng.Locate(ctx, composer.LocateRequest{Query: "preserve priority tip cache across reorg", Kind: "semantic"})
	if err != nil {
		t.Fatalf("Locate(kind=semantic): %v", err)
	}
	if semRes.Abstained || len(semRes.Matches) == 0 {
		t.Fatalf("expected semantic matches, got %+v", semRes)
	}

	testLocateRes, err := eng.Locate(ctx, composer.LocateRequest{Query: "TestTxPoolReorgReset", Layer: "test"})
	if err != nil {
		t.Fatalf("Locate(layer=test): %v", err)
	}
	if testLocateRes.Abstained || len(testLocateRes.Matches) == 0 {
		t.Fatalf("expected non-abstained test-layer match for TestTxPoolReorgReset, got %+v", testLocateRes)
	}
}

func buildExtendedTestWorkspace(t *testing.T) *composer.Engine {
	t.Helper()
	ctx := context.Background()

	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "cafebabe", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	if err := st.InsertBuildConfig(model.BuildConfig{ConfigBit: 0, ConfigID: "multi-lang", BuildSystem: "mixed"}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	// Large Go function (> 60 lines) to test budget trimming & <= 2000 line caps.
	var longBody strings.Builder
	longBody.WriteString("package vault\n\nimport \"sync\"\n\ntype Vault struct {\n\tmu sync.Mutex\n\tbalance uint64\n}\n\n")
	longBody.WriteString("func (v *Vault) SafeDeposit(amt uint64) {\n\tv.mu.Lock()\n\tdefer v.mu.Unlock()\n")
	for i := 0; i < 65; i++ {
		longBody.WriteString("\tv.balance += 1\n")
	}
	longBody.WriteString("}\n\nfunc (v *Vault) UnsafeSweep() {\n\tv.balance = 0\n")
	for i := 0; i < 28; i++ {
		longBody.WriteString("\tv.balance += 0\n")
	}
	longBody.WriteString("}\n\n")
	for i := 0; i < 8; i++ {
		longBody.WriteString("func (v *Vault) Helper")
		longBody.WriteString(string(rune('A' + i)))
		longBody.WriteString("() { /* helper step with enough text to test elision summary compaction */ }\n")
	}

	rxSrc := "static int parse_frame(const char* buf) {\n\treturn buf[0];\n}\n"
	txSrc := "static int parse_frame(const char* buf) {\n\treturn buf[1];\n}\n"
	cppSrc := "void Handle(const Request& req, Response& resp) {}\nvoid Handle(int code) {}\n"
	javaSrc := "@Service class StripeGateway implements Gateway { public void charge(String k, long amt) {} }\nclass InMemoryMockGateway implements Gateway { public void charge(String k, long amt) {} }\nclass LedgerService { Gateway gw; void transfer(String k, long a) { gw.charge(k, a); } }\n"
	embedSrc := "package exec\ntype BaseExecutor struct{}\nfunc (b *BaseExecutor) Apply() {}\ntype FastExecutor struct { BaseExecutor }\n"
	flowSrc := "package pipe\nfunc Entry() { Emit() }\nfunc Emit() { OnEvent() }\nfunc OnEvent() {}\nfunc RegHook() {}\n"
	protoSrc := "message TxReq { uint64 amount = 1; }\nservice TxSvc { rpc Submit(TxReq) returns (TxReq); }\n"
	tsSrc := "export function formatAmt(v: number) { return String(v); }\nexport { formatAmt } from './util';\nexport function App() { return formatAmt(1); }\n"

	files := []model.FileBlob{
		{FileID: identity.FileID(vg, "pkg/vault/vault.go"), ViewGen: vg, FilePath: "pkg/vault/vault.go", Language: "go", Layer: model.LayerProduction, Content: []byte(longBody.String())},
		{FileID: identity.FileID(vg, "net/rx.c"), ViewGen: vg, FilePath: "net/rx.c", Language: "c", Layer: model.LayerProduction, Content: []byte(rxSrc)},
		{FileID: identity.FileID(vg, "net/tx.c"), ViewGen: vg, FilePath: "net/tx.c", Language: "c", Layer: model.LayerProduction, Content: []byte(txSrc)},
		{FileID: identity.FileID(vg, "svc/router.cpp"), ViewGen: vg, FilePath: "svc/router.cpp", Language: "cpp", Layer: model.LayerProduction, Content: []byte(cppSrc)},
		{FileID: identity.FileID(vg, "java/Pay.java"), ViewGen: vg, FilePath: "java/Pay.java", Language: "java", Layer: model.LayerProduction, Content: []byte(javaSrc)},
		{FileID: identity.FileID(vg, "pkg/exec/exec.go"), ViewGen: vg, FilePath: "pkg/exec/exec.go", Language: "go", Layer: model.LayerProduction, Content: []byte(embedSrc)},
		{FileID: identity.FileID(vg, "pkg/pipe/pipe.go"), ViewGen: vg, FilePath: "pkg/pipe/pipe.go", Language: "go", Layer: model.LayerProduction, Content: []byte(flowSrc)},
		{FileID: identity.FileID(vg, "api/tx.proto"), ViewGen: vg, FilePath: "api/tx.proto", Language: "proto", Layer: model.LayerProduction, Content: []byte(protoSrc)},
		{FileID: identity.FileID(vg, "web/util.ts"), ViewGen: vg, FilePath: "web/util.ts", Language: "ts", Layer: model.LayerProduction, Content: []byte(tsSrc)},
		{FileID: identity.FileID(vg, "pkg/vault/vault_test.go"), ViewGen: vg, FilePath: "pkg/vault/vault_test.go", Language: "go", Layer: model.LayerTest, Content: []byte("package vault\nfunc TestA() {}\nfunc TestB() {}\nfunc TestC() {}\nfunc TestD() {}\n")},
	}
	if err := st.InsertFileBlobs(files); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	var syms []model.Symbol
	addSym := func(id, lang, kind, name, qname, file string, start, end int, sig string, layer model.Layer) model.Symbol {
		s := model.Symbol{
			SymPK:         identity.SymPK(id),
			ViewGen:       vg,
			SymbolID:      id,
			Language:      lang,
			Kind:          kind,
			Name:          name,
			SimpleName:    name,
			QualifiedName: qname,
			FileID:        identity.FileID(vg, file),
			FilePath:      file,
			StartLine:     start,
			EndLine:       end,
			Layer:         layer,
			Signature:     sig,
			Provenance:    model.TierCompilerVerified,
		}
		syms = append(syms, s)
		return s
	}

	// Vault + co-writers
	sBalance := addSym("go:app/vault:Vault.balance", "go", "field", "balance", "vault.Vault.balance", "pkg/vault/vault.go", 7, 7, "balance uint64", model.LayerProduction)
	sMu := addSym("go:app/vault:Vault.mu", "go", "field", "mu", "vault.Vault.mu", "pkg/vault/vault.go", 6, 6, "mu sync.Mutex", model.LayerProduction)
	sSafe := addSym("go:app/vault:(*Vault).SafeDeposit", "go", "callable", "SafeDeposit", "vault.(*Vault).SafeDeposit", "pkg/vault/vault.go", 10, 78, "func (v *Vault) SafeDeposit(amt uint64)", model.LayerProduction)
	sUnsafe := addSym("go:app/vault:(*Vault).UnsafeSweep", "go", "callable", "UnsafeSweep", "vault.(*Vault).UnsafeSweep", "pkg/vault/vault.go", 80, 110, "func (v *Vault) UnsafeSweep()", model.LayerProduction)
	var helperSyms []model.Symbol
	for i := 0; i < 8; i++ {
		hName := "Helper" + string(rune('A'+i))
		helperSyms = append(helperSyms, addSym("go:app/vault:(*Vault)."+hName, "go", "callable", hName, "vault.(*Vault)."+hName, "pkg/vault/vault.go", 112+i, 112+i, "func (v *Vault) "+hName+"()", model.LayerProduction))
	}
	for i, tn := range []string{"TestA", "TestB", "TestC", "TestD"} {
		addSym("go:app/vault_test:"+tn, "go", "callable", tn, "vault_test."+tn, "pkg/vault/vault_test.go", 2+i, 2+i, "func "+tn+"()", model.LayerTest)
	}

	// C static TU siblings
	sRxParse := addSym("c:tu:net/rx.c:parse_frame", "c", "callable", "parse_frame", "net/rx.c::parse_frame", "net/rx.c", 1, 3, "static int parse_frame(const char* buf)", model.LayerProduction)
	_ = addSym("c:tu:net/tx.c:parse_frame", "c", "callable", "parse_frame", "net/tx.c::parse_frame", "net/tx.c", 1, 3, "static int parse_frame(const char* buf)", model.LayerProduction)

	// C++ & Java overloads
	sCppReq := addSym("cpp:svc:Router::Handle#(const Request&,Response&)", "cpp", "callable", "Handle", "Router::Handle#(const Request&,Response&)", "svc/router.cpp", 1, 1, "void Handle(const Request& req, Response& resp)", model.LayerProduction)
	_ = addSym("cpp:svc:Router::Handle#(int)", "cpp", "callable", "Handle", "Router::Handle#(int)", "svc/router.cpp", 2, 2, "void Handle(int code)", model.LayerProduction)

	// Java DI vs mock decoy
	sGw := addSym("java:com.acme:Gateway", "java", "interface", "Gateway", "com.acme.Gateway", "java/Pay.java", 1, 1, "interface Gateway", model.LayerProduction)
	sGwCharge := addSym("java:com.acme:Gateway.charge#(java.lang.String,long)", "java", "callable", "charge", "com.acme.Gateway.charge#(java.lang.String,long)", "java/Pay.java", 1, 1, "void charge(String k, long amt)", model.LayerProduction)
	sStripe := addSym("java:com.acme:StripeGateway", "java", "type", "StripeGateway", "com.acme.StripeGateway", "java/Pay.java", 1, 1, "class StripeGateway", model.LayerProduction)
	sStripe.AttrsJSON = `{"decorators":["@Service"]}`
	syms[len(syms)-1] = sStripe
	sStripeCharge := addSym("java:com.acme:StripeGateway.charge#(java.lang.String,long)", "java", "callable", "charge", "com.acme.StripeGateway.charge#(java.lang.String,long)", "java/Pay.java", 1, 1, "public void charge(String k, long amt)", model.LayerProduction)
	sMockGw := addSym("java:com.acme:InMemoryMockGateway", "java", "type", "InMemoryMockGateway", "com.acme.InMemoryMockGateway", "java/Pay.java", 2, 2, "class InMemoryMockGateway", model.LayerProduction)
	sMockCharge := addSym("java:com.acme:InMemoryMockGateway.charge#(java.lang.String,long)", "java", "callable", "charge", "com.acme.InMemoryMockGateway.charge#(java.lang.String,long)", "java/Pay.java", 2, 2, "public void charge(String k, long amt)", model.LayerProduction)
	sLedgerTransfer := addSym("java:com.acme:LedgerService.transfer#(java.lang.String,long)", "java", "callable", "transfer", "com.acme.LedgerService.transfer#(java.lang.String,long)", "java/Pay.java", 3, 3, "void transfer(String k, long a)", model.LayerProduction)

	// Embedded promoted method
	sBase := addSym("go:app/exec:BaseExecutor", "go", "type", "BaseExecutor", "exec.BaseExecutor", "pkg/exec/exec.go", 2, 2, "type BaseExecutor struct{}", model.LayerProduction)
	sBaseApply := addSym("go:app/exec:(*BaseExecutor).Apply", "go", "callable", "Apply", "exec.(*BaseExecutor).Apply", "pkg/exec/exec.go", 3, 3, "func (b *BaseExecutor) Apply()", model.LayerProduction)
	sFast := addSym("go:app/exec:FastExecutor", "go", "type", "FastExecutor", "exec.FastExecutor", "pkg/exec/exec.go", 4, 4, "type FastExecutor struct { BaseExecutor }", model.LayerProduction)

	// Multi-edge flow
	sEntry := addSym("go:app/pipe:Entry", "go", "callable", "Entry", "pipe.Entry", "pkg/pipe/pipe.go", 2, 2, "func Entry()", model.LayerProduction)
	sEmit := addSym("go:app/pipe:Emit", "go", "callable", "Emit", "pipe.Emit", "pkg/pipe/pipe.go", 3, 3, "func Emit()", model.LayerProduction)
	sOnEvt := addSym("go:app/pipe:OnEvent", "go", "callable", "OnEvent", "pipe.OnEvent", "pkg/pipe/pipe.go", 4, 4, "func OnEvent()", model.LayerProduction)
	sReg := addSym("go:app/pipe:RegHook", "go", "callable", "RegHook", "pipe.RegHook", "pkg/pipe/pipe.go", 5, 5, "func RegHook()", model.LayerProduction)

	// Proto 2-hop impact & TS barrel 2-hop impact
	sProtoField := addSym("proto:api/tx.proto:TxReq.amount", "proto", "field", "amount", "TxReq.amount", "api/tx.proto", 1, 1, "uint64 amount = 1;", model.LayerProduction)
	sProtoMsg := addSym("proto:api/tx.proto:TxReq", "proto", "type", "TxReq", "TxReq", "api/tx.proto", 1, 1, "message TxReq", model.LayerProduction)
	sProtoRPC := addSym("proto:api/tx.proto:TxSvc.Submit", "proto", "callable", "Submit", "TxSvc.Submit", "api/tx.proto", 2, 2, "rpc Submit(TxReq)", model.LayerProduction)

	sTsUtil := addSym("ts:web/util.ts:formatAmt", "ts", "callable", "formatAmt", "web/util.ts:formatAmt", "web/util.ts", 1, 1, "export function formatAmt(v: number)", model.LayerProduction)
	sTsBarrel := addSym("ts:web/index.ts:<module>", "ts", "module", "index", "web/index.ts:<module>", "web/util.ts", 2, 2, "", model.LayerProduction)
	sTsApp := addSym("ts:web/App.tsx:App", "ts", "callable", "App", "web/App.tsx:App", "web/util.ts", 3, 3, "export function App()", model.LayerProduction)

	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	edges := []model.Edge{
		// Vault co-writers + lock + helpers
		{ViewGen: vg, SrcPK: sSafe.SymPK, DstPK: sMu.SymPK, KindID: model.EdgeAcquiresLock, Line: 11, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: sSafe.SymPK, DstPK: sBalance.SymPK, KindID: model.EdgeWritesField, Line: 14, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: sUnsafe.SymPK, DstPK: sBalance.SymPK, KindID: model.EdgeWritesField, Line: 81, Provenance: model.TierCompilerVerified},
		// C static TU edge so rx.c parse_frame has production activity
		{ViewGen: vg, SrcPK: sRxParse.SymPK, DstPK: sEntry.SymPK, KindID: model.EdgeCalls, Line: 2, Provenance: model.TierASTStructural},
		// C++ overload activity
		{ViewGen: vg, SrcPK: sCppReq.SymPK, DstPK: sEntry.SymPK, KindID: model.EdgeCalls, Line: 1, Provenance: model.TierASTStructural},
		// Java DI vs mock decoy
		{ViewGen: vg, SrcPK: sLedgerTransfer.SymPK, DstPK: sGwCharge.SymPK, KindID: model.EdgeCalls, Line: 3, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sLedgerTransfer.SymPK, DstPK: sStripeCharge.SymPK, KindID: model.EdgeDispatchesTo, Line: 3, Provenance: model.TierStaticFlow, DispatchKind: "di"},
		{ViewGen: vg, SrcPK: sGwCharge.SymPK, DstPK: sStripeCharge.SymPK, KindID: model.EdgeDispatchesTo, Line: 1, Provenance: model.TierStaticFlow, DispatchKind: "di"},
		{ViewGen: vg, SrcPK: sGwCharge.SymPK, DstPK: sMockCharge.SymPK, KindID: model.EdgeDispatchesTo, Line: 1, Provenance: model.TierTypeHierarchy, DispatchKind: "type_hierarchy"},
		{ViewGen: vg, SrcPK: sStripe.SymPK, DstPK: sGw.SymPK, KindID: model.EdgeImplements, Line: 1, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sMockGw.SymPK, DstPK: sGw.SymPK, KindID: model.EdgeImplements, Line: 2, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sStripeCharge.SymPK, DstPK: sGwCharge.SymPK, KindID: model.EdgeOverrides, Line: 1, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sMockCharge.SymPK, DstPK: sGwCharge.SymPK, KindID: model.EdgeOverrides, Line: 2, Provenance: model.TierASTStructural},
		// Embedded promoted method
		{ViewGen: vg, SrcPK: sFast.SymPK, DstPK: sBase.SymPK, KindID: model.EdgeExtends, Line: 4, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: sBaseApply.SymPK, DstPK: sBase.SymPK, KindID: model.EdgeReferences, Line: 3, Provenance: model.TierCompilerVerified},
		// Multi-edge flow
		{ViewGen: vg, SrcPK: sEntry.SymPK, DstPK: sEmit.SymPK, KindID: model.EdgeCalls, Line: 2, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: sEmit.SymPK, DstPK: sOnEvt.SymPK, KindID: model.EdgeSendsTo, Line: 3, Provenance: model.TierStaticFlow},
		{ViewGen: vg, SrcPK: sOnEvt.SymPK, DstPK: sReg.SymPK, KindID: model.EdgeTriggers, Line: 4, Provenance: model.TierStaticFlow},
		{ViewGen: vg, SrcPK: sReg.SymPK, DstPK: sOnEvt.SymPK, KindID: model.EdgeRegisters, Line: 5, Provenance: model.TierASTStructural},
		// Proto & TS barrel 2-hop impact
		{ViewGen: vg, SrcPK: sProtoMsg.SymPK, DstPK: sProtoField.SymPK, KindID: model.EdgeContains, Line: 1, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sProtoRPC.SymPK, DstPK: sProtoMsg.SymPK, KindID: model.EdgeUsesType, Line: 2, Provenance: model.TierASTStructural},
		{ViewGen: vg, SrcPK: sTsBarrel.SymPK, DstPK: sTsUtil.SymPK, KindID: model.EdgeExports, Line: 2, Provenance: model.TierASTStructural, DispatchKind: "re_exports:formatAmt"},
		{ViewGen: vg, SrcPK: sTsApp.SymPK, DstPK: sTsBarrel.SymPK, KindID: model.EdgeCalls, Line: 3, Provenance: model.TierASTStructural},
	}
	for _, hs := range helperSyms {
		edges = append(edges, model.Edge{ViewGen: vg, SrcPK: sSafe.SymPK, DstPK: hs.SymPK, KindID: model.EdgeCalls, Line: 15, Provenance: model.TierCompilerVerified})
	}
	for _, tn := range []string{"TestA", "TestB", "TestC", "TestD"} {
		edges = append(edges, model.Edge{ViewGen: vg, SrcPK: identity.SymPK("go:app/vault_test:" + tn), DstPK: sSafe.SymPK, KindID: model.EdgeTests, Line: 2, Provenance: model.TierCompilerVerified, IsCrossLayer: true})
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: vg, SymPK: sUnsafe.SymPK, Category: "safety", RuleID: "UNPROTECTED_SHARED_WRITE", Severity: "high", FileLine: 81, EvidenceJSON: "writes Vault.balance without holding Vault.mu", Provenance: model.TierStaticFlow},
		{ViewGen: vg, SymPK: sSafe.SymPK, Category: "logic", RuleID: "DISCARDED_ERROR_RETURN", Severity: "low", FileLine: 16, EvidenceJSON: "minor low finding", Provenance: model.TierASTStructural},
	}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	// Index a verified constraint on Vault
	_ = br.IndexChunk(ctx, model.VectorChunk{
		ChunkID: "domain:#900", SourceKind: "invariant", Language: "go",
		Title: "Vault.balance lock invariant", BodyText: "All writes to Vault.balance MUST hold Vault.mu.", Verified: true,
	}, []model.ChunkSymbolLink{
		{ChunkID: "domain:#900", SymbolID: sSafe.SymbolID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	})
	_ = br.IndexChunk(ctx, model.VectorChunk{
		ChunkID: "doc:unverified", SourceKind: "doc", Language: "go",
		Title: "Optional note", BodyText: "Supplementary doc note.", Verified: false,
	}, []model.ChunkSymbolLink{
		{ChunkID: "doc:unverified", SymbolID: sSafe.SymbolID, Role: "describes", Weight: 0.5, Provenance: "deterministic"},
	})

	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func TestComposer_BudgetTrimmingOrderPreservesRelationsAndTopCore(t *testing.T) {
	eng := buildExtendedTestWorkspace(t)
	ctx := context.Background()

	// At budget 2000 with MaxCore=2: Top-1 body is capped <= 45 lines and secondary body <= 25 lines.
	res2000, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query:        "SafeDeposit",
		Mode:         "root_cause",
		MaxCore:      2,
		BudgetTokens: 2000,
	})
	if err != nil {
		t.Fatalf("ComposeContext(2000): %v", err)
	}
	if res2000.Abstained || len(res2000.Card.Bodies) == 0 {
		t.Fatalf("expected non-abstained body at budget 2000, got %d bodies (abstained=%v)", len(res2000.Card.Bodies), res2000.Abstained)
	}
	if len(res2000.Card.Bodies[0].Lines) > 45 {
		t.Fatalf("expected Body[0] capped <= 45 lines when budget <= 2000, got %d", len(res2000.Card.Bodies[0].Lines))
	}
	if len(res2000.Card.Bodies) >= 2 && len(res2000.Card.Bodies[1].Lines) > 25 {
		t.Fatalf("expected Body[1] capped <= 25 lines when budget <= 2000, got %d", len(res2000.Card.Bodies[1].Lines))
	}

	// Tighter budget (1550, MaxCore=3): trims RelatedTests > 2 and secondary Bodies BEFORE dropping Relations,
	// compacts ElidedSummary, and never drops Core[0], High Alerts, or Verified Constraints.
	res, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query:        "SafeDeposit",
		Mode:         "root_cause",
		MaxCore:      3,
		BudgetTokens: 1550,
	})
	if err != nil {
		t.Fatalf("ComposeContext(1550): %v", err)
	}
	if res.Abstained {
		t.Fatalf("unexpected abstention")
	}
	if res.UsedTokens > 1550 {
		t.Fatalf("UsedTokens = %d > budget 1550", res.UsedTokens)
	}
	if len(res.Card.Core) == 0 || len(res.Card.Bodies) == 0 {
		t.Fatalf("Core Top-1 and Body[0] must never be dropped, got core=%d bodies=%d", len(res.Card.Core), len(res.Card.Bodies))
	}
	if len(res.Card.Bodies) > 1 {
		t.Fatalf("expected secondary Bodies trimmed before Relations under tight budget, got %d bodies (used=%d)", len(res.Card.Bodies), res.UsedTokens)
	}
	if len(res.Card.Relations) < 4 {
		t.Fatalf("expected Relations preserved under tight budget (got %d, used=%d)", len(res.Card.Relations), res.UsedTokens)
	}
	for _, r := range res.Card.Relations {
		if r.SrcQName == "" || r.TargetQName == "" {
			t.Fatalf("expected SrcQName and TargetQName populated on every relation, got %+v", r)
		}
	}
	hasHighAlert := false
	for _, a := range res.Card.Alerts {
		if a.Severity == "HIGH" && a.RuleID == "UNPROTECTED_SHARED_WRITE" {
			hasHighAlert = true
		}
	}
	if !hasHighAlert {
		t.Fatalf("expected HIGH alert from co-writer preserved, got %+v", res.Card.Alerts)
	}
	hasVerified := false
	for _, c := range res.Card.Constraints {
		if c.Verified == "verified" {
			hasVerified = true
		}
	}
	if !hasVerified {
		t.Fatalf("expected verified constraint preserved, got %+v", res.Card.Constraints)
	}
	if _, err := wire.Decode(res.CKX1); err != nil {
		t.Fatalf("wire.Decode failed: %v", err)
	}
}

func TestComposer_FileTUQualifierAndOverloadDisambiguation(t *testing.T) {
	eng := buildExtendedTestWorkspace(t)
	ctx := context.Background()

	// 1. File/TU qualifier filtering: C static sibling in net/tx.c must be excluded.
	cRes, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query: "In net/rx.c, why does parse_frame fail?",
	})
	if err != nil {
		t.Fatalf("ComposeContext(net/rx.c): %v", err)
	}
	if cRes.Abstained || len(cRes.CoreSymbols) == 0 {
		t.Fatalf("expected non-abstained result for net/rx.c parse_frame")
	}
	for _, cs := range cRes.CoreSymbols {
		if strings.Contains(cs.SymbolID, "net/tx.c") {
			t.Fatalf("foreign TU static symbol leaked into CoreSymbols: %+v", cs)
		}
	}
	if !strings.Contains(cRes.CoreSymbols[0].SymbolID, "net/rx.c") {
		t.Fatalf("expected net/rx.c:parse_frame as Core[0], got %+v", cRes.CoreSymbols[0])
	}

	// 2. Signature / Overload matching: C++ Handle(const Request&, Response&) excludes Handle(int).
	ovRes, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query: "Router::Handle(const Request&, Response&)",
	})
	if err != nil {
		t.Fatalf("ComposeContext(overload): %v", err)
	}
	if ovRes.Abstained || len(ovRes.CoreSymbols) == 0 {
		t.Fatalf("expected non-abstained overload match")
	}
	for _, cs := range ovRes.CoreSymbols {
		if strings.Contains(cs.SymbolID, "#(int)") {
			t.Fatalf("non-matching overload Handle#(int) leaked into CoreSymbols: %+v", cs)
		}
	}
	if !strings.Contains(ovRes.CoreSymbols[0].SymbolID, "Request") {
		t.Fatalf("expected Request overload as Core[0], got %+v", ovRes.CoreSymbols[0])
	}
}

func TestComposer_DIDecoyExclusion_PromotedMethod_CoWriter_Flow_Impact(t *testing.T) {
	eng := buildExtendedTestWorkspace(t)
	ctx := context.Background()

	// 3. DI Decoy Exclusion: LedgerService.transfer -> StripeGateway.charge, excluding InMemoryMockGateway.
	diRes, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query: "LedgerService.transfer",
		Mode:  "multi_hop",
	})
	if err != nil {
		t.Fatalf("ComposeContext(DI): %v", err)
	}
	for _, cs := range diRes.CoreSymbols {
		if strings.Contains(cs.SymbolID, "InMemoryMockGateway") {
			t.Fatalf("mock decoy leaked into CoreSymbols: %+v", cs)
		}
	}
	for _, rel := range diRes.Card.Relations {
		if strings.Contains(rel.SrcQName, "InMemoryMockGateway") || strings.Contains(rel.TargetQName, "InMemoryMockGateway") {
			t.Fatalf("mock decoy leaked into Relations: %+v", rel)
		}
	}

	// 4. Embedded Promoted Method Lookup: FastExecutor.Apply -> BaseExecutor.Apply + FastExecutor + extends.
	embRes, err := eng.ComposeContext(ctx, composer.ContextRequest{
		Query: "(*FastExecutor).Apply",
	})
	if err != nil {
		t.Fatalf("ComposeContext(embedded): %v", err)
	}
	if embRes.Abstained {
		t.Fatalf("expected non-abstained promoted method lookup, got %+v", embRes)
	}
	hasBaseApply, hasFastType := false, false
	for _, cs := range embRes.CoreSymbols {
		if strings.Contains(cs.SymbolID, "BaseExecutor).Apply") {
			hasBaseApply = true
		}
		if strings.Contains(cs.SymbolID, "FastExecutor") {
			hasFastType = true
		}
	}
	if !hasBaseApply || !hasFastType {
		t.Fatalf("expected both BaseExecutor.Apply and FastExecutor in CoreSymbols, got %+v", embRes.CoreSymbols)
	}
	hasExtendsRel := false
	for _, rel := range embRes.Card.Relations {
		if rel.Edge == "extends" && strings.Contains(rel.SrcQName, "FastExecutor") && strings.Contains(rel.TargetQName, "BaseExecutor") {
			hasExtendsRel = true
		}
	}
	if !hasExtendsRel {
		t.Fatalf("expected extends relation FastExecutor -> BaseExecutor, got %+v", embRes.Card.Relations)
	}

	// 5. Shared-field co-writer expansion in VerifyLogic: SafeDeposit surfaces UnsafeSweep + alert + salient edges.
	verRes, err := eng.VerifyLogic(ctx, composer.VerifyLogicRequest{Query: "SafeDeposit"})
	if err != nil {
		t.Fatalf("VerifyLogic(SafeDeposit): %v", err)
	}
	hasCoWriterRel := false
	hasLockRel := false
	for _, rel := range verRes.Card.Relations {
		if rel.SrcQName == "" || rel.TargetQName == "" {
			t.Fatalf("VerifyLogic relation missing SrcQName/TargetQName: %+v", rel)
		}
		if rel.Edge == "writes_field" && strings.Contains(rel.SrcQName, "UnsafeSweep") {
			hasCoWriterRel = true
		}
		if rel.Edge == "acquires_lock" {
			hasLockRel = true
		}
	}
	if !hasCoWriterRel || !hasLockRel {
		t.Fatalf("expected UnsafeSweep co-writer relation and acquires_lock relation, got %+v", verRes.Card.Relations)
	}

	// 6. TraceFlow records every hop with explicit SrcQName & TargetQName (calls, sends_to, triggers, registers).
	flowRes, err := eng.TraceFlow(ctx, composer.FlowRequest{From: "pipe.Entry", Direction: "forward", Depth: 4})
	if err != nil {
		t.Fatalf("TraceFlow: %v", err)
	}
	seenEdgeKinds := map[string]bool{}
	for _, rel := range flowRes.Card.Relations {
		if rel.SrcQName == "" || rel.TargetQName == "" {
			t.Fatalf("TraceFlow relation missing SrcQName/TargetQName: %+v", rel)
		}
		seenEdgeKinds[rel.Edge] = true
	}
	for _, wantKind := range []string{"calls", "sends_to", "triggers", "registers"} {
		if !seenEdgeKinds[wantKind] {
			t.Fatalf("TraceFlow missing hop kind %q in relations: %+v", wantKind, flowRes.Card.Relations)
		}
	}

	// 7. ComputeImpact emits 1-hop & 2-hop chain edges with explicit SrcQName & TargetQName.
	impProto, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "TxReq.amount", Depth: 3})
	if err != nil {
		t.Fatalf("ComputeImpact(TxReq.amount): %v", err)
	}
	hasD1Contains, hasD2UsesType := false, false
	for _, rel := range impProto.Card.Relations {
		if rel.SrcQName == "" || rel.TargetQName == "" {
			t.Fatalf("ComputeImpact relation missing SrcQName/TargetQName: %+v", rel)
		}
		if rel.Edge == "contains" && strings.Contains(rel.SrcQName, "TxReq") && strings.Contains(rel.TargetQName, "TxReq.amount") {
			hasD1Contains = true
		}
		if rel.Edge == "uses_type" && strings.Contains(rel.SrcQName, "TxSvc.Submit") && strings.Contains(rel.TargetQName, "TxReq") {
			hasD2UsesType = true
		}
	}
	if !hasD1Contains || !hasD2UsesType {
		t.Fatalf("expected 1-hop contains & 2-hop uses_type impact chain, got %+v", impProto.Card.Relations)
	}

	impTS, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "formatAmt", Depth: 3})
	if err != nil {
		t.Fatalf("ComputeImpact(formatAmt): %v", err)
	}
	hasExportsChain := false
	for _, rel := range impTS.Card.Relations {
		if rel.Edge == "exports" && strings.Contains(rel.SrcQName, "index.ts") && strings.Contains(rel.TargetQName, "formatAmt") {
			hasExportsChain = true
		}
	}
	if !hasExportsChain {
		t.Fatalf("expected exports impact relation in TS barrel chain, got %+v", impTS.Card.Relations)
	}
}

func TestLocate_ExactShortCircuit_CompactAndDisambiguation(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "p0a0test", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	src := `package pkg

func Foo() string {
	return "foo"
}

func Bar() string {
	return "pkg.Foo helper"
}

func Baz() string {
	// chain reorganization helper
	return "baz"
}

func Sign(msg []byte) []byte {
	return msg
}

func sign(msg []byte) []byte {
	return msg
}
`
	testSrc := `package pkg_test

import "testing"

func TestPkgFoo(t *testing.T) {}
`
	fProd := identity.FileID(vg, "pkg/foo.go")
	fTest := identity.FileID(vg, "pkg/foo_test.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fProd, ViewGen: vg, FilePath: "pkg/foo.go", Language: "go", Layer: model.LayerProduction, Content: []byte(src)},
		{FileID: fTest, ViewGen: vg, FilePath: "pkg/foo_test.go", Language: "go", Layer: model.LayerTest, Content: []byte(testSrc)},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	idFoo := "go:example.com/app/pkg:Foo"
	idFooOutside := "go:external/pkg:Foo"
	idBar := "go:example.com/app/pkg:Bar"
	idBaz := "go:example.com/app/pkg:Baz"
	idSignUpper := "go:example.com/app/pkg:Sign"
	idSignLower := "go:example.com/app/pkg:sign"
	idSignOutside := "go:external/crypto:Sign"
	idTestFoo := "go:example.com/app/pkg_test:TestPkgFoo"

	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idFoo), ViewGen: vg, SymbolID: idFoo, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Foo", SimpleName: "Foo", QualifiedName: "pkg.Foo", FileID: fProd,
			StartLine: 3, EndLine: 5, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func Foo() string",
		},
		{
			SymPK: identity.SymPK(idFooOutside), ViewGen: vg, SymbolID: idFooOutside, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Foo", SimpleName: "Foo", QualifiedName: "pkg.Foo",
			Layer: model.LayerOutside, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idBar), ViewGen: vg, SymbolID: idBar, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Bar", SimpleName: "Bar", QualifiedName: "pkg.Bar", FileID: fProd,
			StartLine: 7, EndLine: 9, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func Bar() string", DocSummary: "pkg Foo wrapper",
		},
		{
			SymPK: identity.SymPK(idBaz), ViewGen: vg, SymbolID: idBaz, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Baz", SimpleName: "Baz", QualifiedName: "pkg.Baz", FileID: fProd,
			StartLine: 11, EndLine: 14, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func Baz() string", DocSummary: "handles chain reorganization cleanup",
		},
		{
			SymPK: identity.SymPK(idSignUpper), ViewGen: vg, SymbolID: idSignUpper, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Sign", SimpleName: "Sign", QualifiedName: "pkg.Sign", FileID: fProd,
			StartLine: 16, EndLine: 18, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func Sign(msg []byte) []byte",
		},
		{
			SymPK: identity.SymPK(idSignLower), ViewGen: vg, SymbolID: idSignLower, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "sign", SimpleName: "sign", QualifiedName: "pkg.sign", FileID: fProd,
			StartLine: 20, EndLine: 22, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func sign(msg []byte) []byte",
		},
		{
			SymPK: identity.SymPK(idSignOutside), ViewGen: vg, SymbolID: idSignOutside, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Sign", SimpleName: "Sign", QualifiedName: "crypto.Sign",
			Layer: model.LayerOutside, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idTestFoo), ViewGen: vg, SymbolID: idTestFoo, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "TestPkgFoo", SimpleName: "TestPkgFoo", QualifiedName: "pkg_test.TestPkgFoo", FileID: fTest,
			StartLine: 5, EndLine: 5, Layer: model.LayerTest, Provenance: model.TierCompilerVerified,
		},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertEdges([]model.Edge{
		{ViewGen: vg, SrcPK: identity.SymPK(idTestFoo), DstPK: identity.SymPK(idFoo), KindID: model.EdgeTests, Line: 5, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	bridge := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	// Index a vector chunk on pkg.Bar mentioning "pkg.Foo" to verify Channel E is skipped on exact short-circuit.
	if err := bridge.IndexChunk(ctx, model.VectorChunk{
		ChunkID:    "doc:pkg-bar",
		SourceKind: "doc",
		Language:   "go",
		Title:      "pkg.Foo helper",
		BodyText:   "pkg.Foo helper implemented by pkg.Bar",
		Verified:   true,
	}, []model.ChunkSymbolLink{
		{ChunkID: "doc:pkg-bar", SymbolID: idBar, Role: "describes", Weight: 1.0, Provenance: "auto"},
	}); err != nil {
		t.Fatalf("IndexChunk: %v", err)
	}

	eng, err := composer.NewEngine(st, bridge, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// (a) Exact short-circuit skips FTS/Vector pollution and defaults to compact output (0 Bodies, 0 RelatedTests).
	res, err := eng.Locate(ctx, composer.LocateRequest{Query: "pkg.Foo", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(pkg.Foo, exact): %v", err)
	}
	if res.Abstained {
		t.Fatalf("unexpected abstention for pkg.Foo: %s", res.AbstainReason)
	}
	if len(res.Matches) != 1 || res.Matches[0].Symbol.SymbolID != idFoo || res.Matches[0].MatchSrc != "exact" {
		t.Fatalf("expected ONLY production pkg.Foo via exact short-circuit, got %+v", res.Matches)
	}
	if len(res.Card.Bodies) != 0 {
		t.Fatalf("expected 0 Bodies by default on Locate, got %d", len(res.Card.Bodies))
	}
	if len(res.Card.RelatedTests) != 0 || len(res.RelatedTests) != 0 {
		t.Fatalf("expected 0 RelatedTests by default on Locate, got card=%+v res=%+v", res.Card.RelatedTests, res.RelatedTests)
	}
	doc, err := wire.Decode(res.CKX1)
	if err != nil {
		t.Fatalf("wire.Decode compact Locate: %v", err)
	}
	if len(doc.Bodies) != 0 {
		t.Fatalf("expected 0 Bodies in decoded CKX1 when IncludeBody=false, got %d", len(doc.Bodies))
	}

	// (b) IncludeBody=true emits anchored Bodies; IncludeTests=true emits RelatedTests.
	resBody, err := eng.Locate(ctx, composer.LocateRequest{Query: "pkg.Foo", Kind: "exact", IncludeBody: true})
	if err != nil {
		t.Fatalf("Locate(IncludeBody=true): %v", err)
	}
	if len(resBody.Card.Bodies) != 1 || len(resBody.Card.Bodies[0].Lines) == 0 {
		t.Fatalf("expected 1 anchored Body when IncludeBody=true, got %+v", resBody.Card.Bodies)
	}
	if len(resBody.RelatedTests) != 0 {
		t.Fatalf("expected 0 RelatedTests when IncludeTests=false, got %+v", resBody.RelatedTests)
	}
	resTests, err := eng.Locate(ctx, composer.LocateRequest{Query: "pkg.Foo", Kind: "exact", IncludeTests: true})
	if err != nil {
		t.Fatalf("Locate(IncludeTests=true): %v", err)
	}
	if len(resTests.RelatedTests) != 1 || !strings.Contains(resTests.RelatedTests[0].QName, "TestPkgFoo") {
		t.Fatalf("expected TestPkgFoo in RelatedTests when IncludeTests=true, got %+v", resTests.RelatedTests)
	}

	// (c) Case-sensitive preference (Sign vs sign) and LayerProduction preference over LayerOutside.
	resSignUpper, err := eng.Locate(ctx, composer.LocateRequest{Query: "Sign", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(Sign): %v", err)
	}
	if len(resSignUpper.Matches) != 1 || resSignUpper.Matches[0].Symbol.SymbolID != idSignUpper {
		t.Fatalf("expected ONLY production Sign (no sign, no outside stub), got %+v", resSignUpper.Matches)
	}
	resSignLower, err := eng.Locate(ctx, composer.LocateRequest{Query: "sign", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(sign): %v", err)
	}
	if len(resSignLower.Matches) != 1 || resSignLower.Matches[0].Symbol.SymbolID != idSignLower {
		t.Fatalf("expected ONLY production sign (no Sign, no outside stub), got %+v", resSignLower.Matches)
	}

	// (d) Fallback to FTS when exact symbol does not exist, while preserving honest abstention on unknown exported symbols.
	resFTSFallback, err := eng.Locate(ctx, composer.LocateRequest{Query: "reorganization", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(reorganization, exact): %v", err)
	}
	if resFTSFallback.Abstained || len(resFTSFallback.Matches) == 0 {
		t.Fatalf("expected FTS fallback match for reorganization, got %+v", resFTSFallback)
	}
	if resFTSFallback.Matches[0].Symbol.SymbolID != idBaz {
		t.Fatalf("expected pkg.Baz from FTS fallback, got %+v", resFTSFallback.Matches)
	}
	resMiss, err := eng.Locate(ctx, composer.LocateRequest{Query: "NoSuchExportedSymbolV2", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(NoSuchExportedSymbolV2, exact): %v", err)
	}
	if !resMiss.Abstained {
		t.Fatalf("expected honest abstention for missing exported symbol, got %+v", resMiss)
	}
}
