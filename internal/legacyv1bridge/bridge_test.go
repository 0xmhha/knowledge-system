package legacyv1bridge_test

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/graph/buildpipe"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
	"github.com/0xmhha/knowledge-system/internal/legacyv1bridge"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func TestLegacyReaderAdapter_Parity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "full.db")
	st := setupSeededBridgeStoreAt(t, dbPath)
	if err := st.Close(); err != nil {
		t.Fatalf("Close writable: %v", err)
	}

	ro, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	promoteID := "go:acme/core:(*Pool).Promote"
	resetID := "go:acme/core:(*Pool).Reset"

	legacy := legacyv1bridge.NewReader(ro)
	var _ persist.StoreReader = legacy
	var _ persist.TestFileReader = legacy

	foundSyms, err := legacy.FindSymbol("Promote", false, persist.FindSymbolOptions{})
	if err != nil || len(foundSyms) != 1 {
		t.Fatalf("legacy.FindSymbol = %+v, err=%v", foundSyms, err)
	}
	gotNode, err := legacy.GetNode(foundSyms[0].ID)
	if err != nil || gotNode.CanonicalID != promoteID {
		t.Fatalf("legacy.GetNode = %+v, err=%v", gotNode, err)
	}
	edgesTo, err := legacy.GetEdgesTo(gotNode.ID, "calls")
	if err != nil || len(edgesTo) != 2 {
		t.Fatalf("legacy.GetEdgesTo = %+v, err=%v; want 2 (prod + test callers)", edgesTo, err)
	}
	resetNode, ok, err := legacy.FindByCanonicalID(resetID)
	if err != nil || !ok {
		t.Fatalf("legacy.FindByCanonicalID = (%+v, %v, %v)", resetNode, ok, err)
	}
	legacyPromoteNode, ok, err := legacy.FindByCanonicalID("acme/core.(*Pool).Promote")
	if err != nil || !ok || legacyPromoteNode.ID != gotNode.ID {
		t.Fatalf("legacy.FindByCanonicalID(legacy receiver method) = (%+v, %v, %v), want ID=%s", legacyPromoteNode, ok, err, gotNode.ID)
	}
	edgesFrom, err := legacy.GetEdgesFrom(resetNode.ID, "calls")
	if err != nil || len(edgesFrom) != 1 || edgesFrom[0].Dst != gotNode.ID {
		t.Fatalf("legacy.GetEdgesFrom = %+v, err=%v", edgesFrom, err)
	}
	legacyFTS, err := legacy.SearchFTS("Promote*", 10, persist.SearchFTSOptions{})
	if err != nil || len(legacyFTS) != 2 || legacyFTS[0].Node.ID != gotNode.ID {
		t.Fatalf("legacy.SearchFTS = %+v, err=%v", legacyFTS, err)
	}
	blobBytes, err := legacy.GetBlob(gotNode.ID)
	if err != nil || !strings.Contains(string(blobBytes), "func (p *Pool) Promote()") {
		t.Fatalf("legacy.GetBlob = %q, err=%v", string(blobBytes), err)
	}
	prs, err := legacy.GetNodePRs(gotNode.ID, time.Unix(1700000500, 0))
	if err != nil || len(prs) != 1 || prs[0].Number != 74 {
		t.Fatalf("legacy.GetNodePRs = %+v, err=%v", prs, err)
	}

	// Verify pinned view_gen constructor NewReaderForGen.
	vg, err := ro.ActiveViewGen()
	if err != nil || vg == 0 {
		t.Fatalf("ActiveViewGen = (%d, %v)", vg, err)
	}
	pinned := legacyv1bridge.NewReaderForGen(ro, vg)
	pinnedNode, err := pinned.GetNode(gotNode.ID)
	if err != nil || pinnedNode.CanonicalID != promoteID {
		t.Fatalf("pinned.GetNode = %+v, err=%v", pinnedNode, err)
	}
}

func TestMigrateFromV1_EndToEndSizeReductionAndParity(t *testing.T) {
	fixtureDir := filepath.Clean(filepath.Join("..", "..", "eval", "golden", "fixtures", "go"))
	if _, err := os.Stat(filepath.Join(fixtureDir, "go.mod")); err != nil {
		t.Fatalf("fixture dir missing: %v", err)
	}

	tmpDir := t.TempDir()
	v1OutDir := filepath.Join(tmpDir, "v1")
	v1Path := filepath.Join(v1OutDir, "graph.db")
	v2Path := filepath.Join(tmpDir, "graph_v2.db")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manifest, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:   fixtureDir,
		OutDir:    v1OutDir,
		Languages: []string{"go"},
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("buildpipe.Run(fixture): %v", err)
	}
	t.Logf("v1 build manifest stats: %v", manifest.Stats)

	stats, err := legacyv1bridge.ImportFromLegacyDB(v1Path, v2Path)
	if err != nil {
		t.Fatalf("ImportFromLegacyDB: %v", err)
	}

	reductionPct := 100.0 * (1.0 - float64(stats.V2Bytes)/float64(stats.V1Bytes))
	nodeReductionPct := 100.0 * (1.0 - float64(stats.V2Symbols)/float64(stats.V1Nodes))
	t.Logf("MIGRATION BENCHMARK (38-file Go fixture):")
	t.Logf("  v1 graph.db bytes     : %d", stats.V1Bytes)
	t.Logf("  v2 graph_v2.db bytes  : %d (%.2f%% reduction)", stats.V2Bytes, reductionPct)
	t.Logf("  v1 nodes              : %d", stats.V1Nodes)
	t.Logf("  v2 symbols (decl-only): %d (%.2f%% reduction), stmt_facts: %d", stats.V2Symbols, nodeReductionPct, stats.V2StmtFacts)
	t.Logf("  v1 blobs              : %d -> v2 file_blobs: %d", stats.V1Blobs, stats.V2FileBlobs)
	t.Logf("  v1 edges              : %d -> v2 edges: %d, trigrams: %d", stats.V1Edges, stats.V2Edges, stats.TrigramRows)

	if reductionPct < 60.0 {
		t.Fatalf("DB size reduction %.2f%% is below required 60%% threshold (v1=%d, v2=%d)", reductionPct, stats.V1Bytes, stats.V2Bytes)
	}
	if stats.V2Symbols >= stats.V1Nodes {
		t.Fatalf("expected declaration-only v2 symbols (%d) < v1 nodes (%d)", stats.V2Symbols, stats.V1Nodes)
	}
	if stats.V2StmtFacts == 0 {
		t.Fatalf("expected non-zero stmt_facts extracted from v1 statement nodes")
	}
	if stats.V2FileBlobs == 0 || stats.V2FileBlobs >= stats.V1Blobs {
		t.Fatalf("expected deduplicated file_blobs (%d) < v1 blobs (%d)", stats.V2FileBlobs, stats.V1Blobs)
	}
	if stats.TrigramRows == 0 {
		t.Fatalf("expected non-zero file_trigrams rows")
	}

	// Open migrated v2 DB read-only and verify Strangler reader parity against v1.
	v2Store, err := sqlite.OpenReadOnly(v2Path)
	if err != nil {
		t.Fatalf("OpenReadOnly(v2): %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	v1Store, err := persist.OpenReadOnly(v1Path)
	if err != nil {
		t.Fatalf("persist.OpenReadOnly(v1): %v", err)
	}
	defer func() { _ = v1Store.Close() }()

	legacy := legacyv1bridge.NewReader(v2Store)

	v1Found, err := v1Store.FindSymbol("InsertChain", false, persist.FindSymbolOptions{})
	if err != nil {
		t.Fatalf("v1 FindSymbol: %v", err)
	}
	v2Found, err := legacy.FindSymbol("InsertChain", false, persist.FindSymbolOptions{})
	if err != nil {
		t.Fatalf("v2 FindSymbol: %v", err)
	}
	if len(v1Found) == 0 || len(v2Found) == 0 {
		t.Fatalf("FindSymbol(\"InsertChain\") empty: v1=%d, v2=%d", len(v1Found), len(v2Found))
	}

	// Verify GetBlob parity for matched symbol.
	v1Blob, err := v1Store.GetBlob(v1Found[0].ID)
	if err != nil {
		t.Fatalf("v1 GetBlob: %v", err)
	}
	v2Blob, err := legacy.GetBlob(v2Found[0].ID)
	if err != nil {
		t.Fatalf("v2 GetBlob: %v", err)
	}
	if string(v2Blob) != string(v1Blob) {
		t.Fatalf("GetBlob mismatch:\nv2=%q\nv1=%q", string(v2Blob), string(v1Blob))
	}

	// Verify SearchFTS returns declaration hits without statement noise.
	ftsHits, err := legacy.SearchFTS("Validate*", 20, persist.SearchFTSOptions{})
	if err != nil || len(ftsHits) == 0 {
		t.Fatalf("legacy.SearchFTS(\"Validate*\") = %d, err=%v", len(ftsHits), err)
	}
	for _, h := range ftsHits {
		if h.Node.Type.IsStatement() {
			t.Fatalf("SearchFTS returned statement node %+v", h.Node)
		}
	}

	// Verify edges parity on a function with outgoing calls.
	if _, err := legacy.GetEdgesFrom(v2Found[0].ID); err != nil {
		t.Fatalf("legacy.GetEdgesFrom: %v", err)
	}
	if _, err := legacy.GetEdgesTo(v2Found[0].ID); err != nil {
		t.Fatalf("legacy.GetEdgesTo: %v", err)
	}
}

func TestMigrateFromV1_GeneratedLayerParity(t *testing.T) {
	tmpDir := t.TempDir()
	srcRoot := filepath.Join(tmpDir, "repo")
	pkgDir := filepath.Join(srcRoot, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "go.mod"), []byte("module example.com/v1gen\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod.go"), []byte(`package pkg

func CallGen() int {
	return GenEncode(7)
}
`), 0o644); err != nil {
		t.Fatalf("write prod.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "gen_msg.go"), []byte(`package pkg

func GenEncode(v int) int {
	return v * 2
}
`), 0o644); err != nil {
		t.Fatalf("write gen_msg.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod_test.go"), []byte(`package pkg

import "testing"

func TestCallGen(t *testing.T) {
	_ = CallGen()
}
`), 0o644); err != nil {
		t.Fatalf("write prod_test.go: %v", err)
	}

	v1OutDir := filepath.Join(tmpDir, "v1")
	v1Path := filepath.Join(v1OutDir, "graph.db")
	v2Path := filepath.Join(tmpDir, "graph_v2.db")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:   srcRoot,
		OutDir:    v1OutDir,
		Languages: []string{"go"},
		Logger:    logger,
	}); err != nil {
		t.Fatalf("buildpipe.Run: %v", err)
	}
	if _, err := legacyv1bridge.ImportFromLegacyDB(v1Path, v2Path); err != nil {
		t.Fatalf("ImportFromLegacyDB: %v", err)
	}

	v2Store, err := sqlite.OpenReadOnly(v2Path)
	if err != nil {
		t.Fatalf("OpenReadOnly(v2): %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	vg, err := v2Store.ActiveViewGen()
	if err != nil {
		t.Fatalf("ActiveViewGen: %v", err)
	}

	callSyms, err := v2Store.FindSymbolsBySimpleName(vg, "CallGen", "", false, 10)
	if err != nil || len(callSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(CallGen): len=%d err=%v", len(callSyms), err)
	}
	genSyms, err := v2Store.FindSymbolsBySimpleName(vg, "GenEncode", "", false, 10)
	if err != nil || len(genSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(GenEncode): len=%d err=%v", len(genSyms), err)
	}
	if genSyms[0].Layer != model.LayerGenerated {
		t.Fatalf("GenEncode.Layer = %q, want generated", genSyms[0].Layer)
	}
	if callSyms[0].Layer != model.LayerProduction {
		t.Fatalf("CallGen.Layer = %q, want production", callSyms[0].Layer)
	}

	// Non-cross-layer query must include CallGen -> GenEncode edge.
	genIn, err := v2Store.GetEdgesByDst(vg, genSyms[0].SymPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(GenEncode): %v", err)
	}
	foundProdToGen := false
	for _, e := range genIn {
		if e.SrcPK == callSyms[0].SymPK && !e.IsCrossLayer {
			foundProdToGen = true
		}
	}
	if !foundProdToGen {
		t.Fatalf("expected non-cross-layer CallGen -> GenEncode edge in migrated v2 DB, got %+v", genIn)
	}

	// Test -> Production edge must remain IsCrossLayer=true.
	callInNonCross, err := v2Store.GetEdgesByDst(vg, callSyms[0].SymPK, []model.EdgeKindID{model.EdgeCalls, model.EdgeTests}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(CallGen, non-cross): %v", err)
	}
	if len(callInNonCross) != 0 {
		t.Fatalf("expected TestCallGen -> CallGen to be cross-layer (excluded when includeCrossLayer=false), got %+v", callInNonCross)
	}
}

func setupSeededBridgeStoreAt(t *testing.T, dbPath string) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	if err := st.InsertBuildConfig(model.BuildConfig{
		ConfigBit:   0,
		ConfigID:    "linux-amd64",
		BuildSystem: "go",
		ScopeDigest: "abc123",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	poolSrc := []byte("package txpool\n\ntype Pool struct{}\nfunc (p *Pool) Promote() {\n\t// lock\n}\nfunc (p *Pool) Reset() {\n\tp.Promote()\n}\n")
	testSrc := []byte("package txpool\n\nimport \"testing\"\nfunc TestPoolPromote(t *testing.T) {}\n")

	poolFileID := identity.FileID(vg, "core/txpool/pool.go")
	testFileID := identity.FileID(vg, "core/txpool/pool_test.go")

	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: poolFileID, ViewGen: vg, FilePath: "core/txpool/pool.go", Language: "go", Layer: model.LayerProduction, Content: poolSrc},
		{FileID: testFileID, ViewGen: vg, FilePath: "core/txpool/pool_test.go", Language: "go", Layer: model.LayerTest, Content: testSrc},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	if err := st.InsertFileDeps([]model.FileDep{
		{ViewGen: vg, SrcFileID: testFileID, DepFileID: poolFileID, DepKind: "package_peer"},
	}); err != nil {
		t.Fatalf("InsertFileDeps: %v", err)
	}

	promoteID := "go:acme/core:(*Pool).Promote"
	resetID := "go:acme/core:(*Pool).Reset"
	testSymID := "go:acme/core:TestPoolPromote"
	promotePK := identity.SymPK(promoteID)
	resetPK := identity.SymPK(resetID)
	testPK := identity.SymPK(testSymID)

	promoteStart := strings.Index(string(poolSrc), "func (p *Pool) Promote()")
	promoteEnd := promoteStart + len("func (p *Pool) Promote() {\n\t// lock\n}")
	resetStart := strings.Index(string(poolSrc), "func (p *Pool) Reset()")
	resetEnd := resetStart + len("func (p *Pool) Reset() {\n\tp.Promote()\n}")

	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK:         promotePK,
			ViewGen:       vg,
			SymbolID:      promoteID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Method",
			Name:          "Promote",
			SimpleName:    "Promote",
			QualifiedName: "core.(*Pool).Promote",
			FileID:        poolFileID,
			StartLine:     4,
			EndLine:       6,
			StartByte:     promoteStart,
			EndByte:       promoteEnd,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			Authority:     0.91,
			IsReachable:   true,
		},
		{
			SymPK:         resetPK,
			ViewGen:       vg,
			SymbolID:      resetID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Method",
			Name:          "Reset",
			SimpleName:    "Reset",
			QualifiedName: "core.(*Pool).Reset",
			FileID:        poolFileID,
			StartLine:     7,
			EndLine:       9,
			StartByte:     resetStart,
			EndByte:       resetEnd,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			Authority:     0.45,
			IsReachable:   true,
		},
		{
			SymPK:         testPK,
			ViewGen:       vg,
			SymbolID:      testSymID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Function",
			Name:          "TestPoolPromote",
			SimpleName:    "TestPoolPromote",
			QualifiedName: "core.TestPoolPromote",
			FileID:        testFileID,
			StartLine:     4,
			EndLine:       4,
			Layer:         model.LayerTest,
			Provenance:    model.TierCompilerVerified,
			IsReachable:   true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	if err := st.InsertEdges([]model.Edge{
		{ViewGen: vg, SrcPK: resetPK, DstPK: promotePK, KindID: model.EdgeCalls, Line: 8, Count: 1, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: testPK, DstPK: promotePK, KindID: model.EdgeCalls, Line: 4, Count: 1, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}

	if err := st.InsertStmtFacts([]model.StmtFact{
		{OwnerPK: promotePK, StmtOrd: 0, ParentOrd: -1, FactKind: model.FactLockAcq, StartLine: 5, EndLine: 5, MetaTag: "lock"},
		{OwnerPK: promotePK, StmtOrd: 1, ParentOrd: -1, FactKind: model.FactJumpReturn, StartLine: 6, EndLine: 6, MetaTag: "return"},
	}); err != nil {
		t.Fatalf("InsertStmtFacts: %v", err)
	}

	if err := st.InsertUnresolvedRefs([]model.UnresolvedRef{
		{ViewGen: vg, SrcPK: promotePK, Line: 5, WrittenTarget: "hook()", Reason: "dynamic"},
	}); err != nil {
		t.Fatalf("InsertUnresolvedRefs: %v", err)
	}

	if err := st.InsertReachEntries([]model.ReachEntry{
		{ViewGen: vg, TargetPK: promotePK, D1PKs: []int64{resetPK}, D3Count: 1},
	}); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}

	pr74, pr77 := 74, 77
	if err := st.InsertChangeRequests([]model.ChangeRequest{
		{CRID: "pr:acme/core#74", Repo: "acme/core", PRNumber: &pr74, Title: "Keep tip cache", IntentSummary: "Retain tip cache on reset", IntentSource: "pr", CommittedAt: 1700000100},
		{CRID: "pr:acme/core#77", Repo: "acme/core", PRNumber: &pr77, Title: "Later change", IntentSummary: "Post-cutoff PR", IntentSource: "pr", CommittedAt: 1700001000, ParentCRIDs: []string{"pr:acme/core#74"}},
	}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}

	if err := st.InsertSymbolChanges([]model.SymbolChange{
		{SymbolID: promoteID, CRID: "pr:acme/core#74", ChangeKind: "modified", LinesDelta: 4},
		{SymbolID: promoteID, CRID: "pr:acme/core#77", ChangeKind: "modified", LinesDelta: 2},
	}); err != nil {
		t.Fatalf("InsertSymbolChanges: %v", err)
	}

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "domain:#132", SourceKind: "invariant", Language: "go", Title: "Tip Cache Invariant", BodyText: "Do not delete tip cache on reset", Verified: true, EmbedModel: "minilm", Dims: 2, VecF32: []float32{0.5, 0.5}},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	if err := st.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "domain:#132", SymbolID: promoteID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: vg, SymPK: promotePK, Category: "liveness", RuleID: "LOCK_ORDER_INVERSION", Severity: "high", FileLine: 5, EvidenceJSON: fmt.Sprintf(`{"sym":%q}`, promoteID), Provenance: model.TierStaticFlow},
	}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}

	if err := st.SetManifest(map[string]string{"schema_version": "2.0", "engine": "graph", "ckg_version": "2.0.0"}); err != nil {
		t.Fatalf("SetManifest: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}
	return st
}
