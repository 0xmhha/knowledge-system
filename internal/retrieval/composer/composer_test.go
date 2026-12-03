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
