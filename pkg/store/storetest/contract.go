// Package storetest provides a backend-agnostic contract test suite verifying
// semantic parity across all spi.GraphStore, spi.VectorStore, and
// spi.GovernanceStore implementations (TS-04).
package storetest

import (
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

// StoreBundle groups the three narrow storage ports and a cleanup hook for a
// single backend instance under contract verification.
type StoreBundle struct {
	Graph      spi.GraphStore
	Vector     spi.VectorStore
	Governance spi.GovernanceStore
	Close      func() error
}

// RunContractSuite executes the full TS-04 backend parity contract suite against
// stores constructed by newStore.
func RunContractSuite(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()

	t.Run("GraphLifecycleAndQueries", func(t *testing.T) {
		runGraphContract(t, newStore)
	})
	t.Run("VectorQuarantineDriftAndBiTemporal", func(t *testing.T) {
		runVectorContract(t, newStore)
	})
	t.Run("GovernanceLifecycleAndAuditChain", func(t *testing.T) {
		runGovernanceContract(t, newStore)
	})
}

func openBundle(t *testing.T, newStore func(t *testing.T) StoreBundle) StoreBundle {
	t.Helper()
	b := newStore(t)
	t.Cleanup(func() {
		if b.Graph != nil {
			_ = b.Graph.Close()
		}
		if b.Vector != nil {
			_ = b.Vector.Close()
		}
		if b.Governance != nil {
			_ = b.Governance.Close()
		}
		if b.Close != nil {
			_ = b.Close()
		}
	})
	return b
}

func runGraphContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()
	b := openBundle(t, newStore)
	g := b.Graph

	if active, err := g.ActiveViewGen(); err != nil || active != 0 {
		t.Fatalf("initial ActiveViewGen = (%d, %v); want (0, nil)", active, err)
	}
	if _, err := g.GetViewGen(99999); err == nil {
		t.Fatalf("expected error for missing GetViewGen(99999)")
	}
	if err := g.PublishViewGen(99999); err == nil {
		t.Fatalf("expected error for missing PublishViewGen(99999)")
	}

	g1, err := g.BeginViewGen(0, "commit-1", false)
	if err != nil {
		t.Fatalf("BeginViewGen g1: %v", err)
	}
	if active, err := g.ActiveViewGen(); err != nil || active != 0 {
		t.Fatalf("ActiveViewGen while g1 building = (%d, %v); want (0, nil)", active, err)
	}
	if err := g.PublishViewGen(g1); err != nil {
		t.Fatalf("PublishViewGen g1: %v", err)
	}
	if active, err := g.ActiveViewGen(); err != nil || active != g1 {
		t.Fatalf("ActiveViewGen after publish g1 = (%d, %v); want %d", active, err, g1)
	}

	g2, err := g.BeginViewGen(g1, "commit-2", true)
	if err != nil {
		t.Fatalf("BeginViewGen g2: %v", err)
	}
	if err := g.InsertBuildConfig(model.BuildConfig{
		ConfigBit:   0,
		ConfigID:    "go-linux-amd64",
		BuildSystem: "go",
		ScopeDigest: "digest-1",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	appSrc := []byte("package app\n\nfunc Alpha() int {\n\treturn 42\n}\nfunc Beta() int {\n\treturn Alpha()\n}\n")
	testSrc := []byte("package app\n\nimport \"testing\"\nfunc TestAlpha(t *testing.T) { _ = Alpha() }\n")

	appFileID := identity.FileID(g2, "pkg/app/app.go")
	testFileID := identity.FileID(g2, "pkg/app/app_test.go")

	if err := g.InsertFileBlobs([]model.FileBlob{
		{FileID: appFileID, ViewGen: g2, FilePath: "pkg/app/app.go", Language: "go", Layer: model.LayerProduction, Content: appSrc},
		{FileID: testFileID, ViewGen: g2, FilePath: "pkg/app/app_test.go", Language: "go", Layer: model.LayerTest, Content: testSrc},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	fb, ok, err := g.GetFileBlob(g2, appFileID)
	if err != nil || !ok || fb.FilePath != "pkg/app/app.go" || string(fb.Content) != string(appSrc) {
		t.Fatalf("GetFileBlob = (%+v, %v, %v)", fb, ok, err)
	}
	fbByPath, ok, err := g.GetFileBlobByPath(g2, "pkg/app/app_test.go")
	if err != nil || !ok || fbByPath.FileID != testFileID {
		t.Fatalf("GetFileBlobByPath = (%+v, %v, %v)", fbByPath, ok, err)
	}
	blobs, err := g.ListFileBlobs(g2)
	if err != nil || len(blobs) != 2 {
		t.Fatalf("ListFileBlobs = len %d, err=%v; want 2", len(blobs), err)
	}
	lines, err := g.GetFileLines(g2, appFileID, 3, 5)
	if err != nil || !strings.Contains(lines, "func Alpha() int") {
		t.Fatalf("GetFileLines = %q, err=%v", lines, err)
	}
	if _, err := g.GetFileLines(g2, 999999, 1, 1); err == nil {
		t.Fatalf("expected error from GetFileLines on missing file")
	}

	if err := g.InsertFileDeps([]model.FileDep{
		{ViewGen: g2, SrcFileID: testFileID, DepFileID: appFileID, DepKind: "package_peer"},
	}); err != nil {
		t.Fatalf("InsertFileDeps: %v", err)
	}
	fwdDeps, err := g.GetFileDeps(g2, testFileID)
	if err != nil || len(fwdDeps) != 1 || fwdDeps[0].DepFileID != appFileID {
		t.Fatalf("GetFileDeps = (%+v, %v)", fwdDeps, err)
	}
	revDeps, err := g.GetReverseFileDeps(g2, appFileID)
	if err != nil || len(revDeps) != 1 || revDeps[0].SrcFileID != testFileID {
		t.Fatalf("GetReverseFileDeps = (%+v, %v)", revDeps, err)
	}

	tri := [3]byte{'A', 'l', 'p'}
	if err := g.InsertFileTrigrams([]spi.FileTrigram{
		{ViewGen: g2, Layer: 0, Trigram: tri, PostingRoaring: trigram.EncodePostings([]uint32{1, 7, 42})},
	}); err != nil {
		t.Fatalf("InsertFileTrigrams: %v", err)
	}
	postings, err := g.GetTrigramPostings(g2, 0, tri)
	if err != nil || len(postings) != 3 || postings[1] != 7 {
		t.Fatalf("GetTrigramPostings = (%+v, %v)", postings, err)
	}
	missingPostings, err := g.GetTrigramPostings(g2, 0, [3]byte{'Z', 'Z', 'Z'})
	if err != nil || len(missingPostings) != 0 {
		t.Fatalf("GetTrigramPostings(missing) = (%+v, %v)", missingPostings, err)
	}

	alphaID := "go:acme/app:Alpha"
	betaID := "go:acme/app:Beta"
	testSymID := "go:acme/app:TestAlpha"
	alphaPK := identity.SymPKForGen(g2, alphaID)
	betaPK := identity.SymPKForGen(g2, betaID)
	testPK := identity.SymPKForGen(g2, testSymID)

	if err := g.InsertSymbols([]model.Symbol{
		{
			SymPK: alphaPK, ViewGen: g2, SymbolID: alphaID, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Alpha", SimpleName: "Alpha", QualifiedName: "app.Alpha", FileID: appFileID,
			StartLine: 3, EndLine: 5, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Authority: 0.9, IsReachable: true, DocSummary: "Computes primary answer",
		},
		{
			SymPK: betaPK, ViewGen: g2, SymbolID: betaID, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Beta", SimpleName: "Beta", QualifiedName: "app.Beta", FileID: appFileID,
			StartLine: 6, EndLine: 8, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Authority: 0.5, IsReachable: true,
		},
		{
			SymPK: testPK, ViewGen: g2, SymbolID: testSymID, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "TestAlpha", SimpleName: "TestAlpha", QualifiedName: "app.TestAlpha", FileID: testFileID,
			StartLine: 4, EndLine: 4, Layer: model.LayerTest, Provenance: model.TierCompilerVerified,
			IsReachable: true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	symByID, ok, err := g.GetSymbolByID(g2, alphaID)
	if err != nil || !ok || symByID.SymPK != alphaPK || symByID.FilePath != "pkg/app/app.go" {
		t.Fatalf("GetSymbolByID = (%+v, %v, %v)", symByID, ok, err)
	}
	symByPK, ok, err := g.GetSymbolByPK(betaPK)
	if err != nil || !ok || symByPK.SymbolID != betaID {
		t.Fatalf("GetSymbolByPK = (%+v, %v, %v)", symByPK, ok, err)
	}
	allSyms, err := g.ListSymbols(g2)
	if err != nil || len(allSyms) != 3 {
		t.Fatalf("ListSymbols = len %d, err=%v; want 3", len(allSyms), err)
	}
	bySimpleCI, err := g.FindSymbolsBySimpleName(g2, "alpha", model.LayerProduction, true, 10)
	if err != nil || len(bySimpleCI) != 1 || bySimpleCI[0].SymPK != alphaPK {
		t.Fatalf("FindSymbolsBySimpleName(ci) = (%+v, %v)", bySimpleCI, err)
	}
	bySimpleCS, err := g.FindSymbolsBySimpleName(g2, "alpha", model.LayerProduction, false, 10)
	if err != nil || len(bySimpleCS) != 0 {
		t.Fatalf("FindSymbolsBySimpleName(cs) = (%+v, %v); want empty", bySimpleCS, err)
	}
	byQName, err := g.FindSymbolsByQName(g2, "app.Beta", 10)
	if err != nil || len(byQName) != 1 || byQName[0].SymPK != betaPK {
		t.Fatalf("FindSymbolsByQName = (%+v, %v)", byQName, err)
	}

	if err := g.RebuildSymbolFTS(g2); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	ftsHits, err := g.SearchSymbolFTS(g2, "Alpha", model.LayerProduction, 10)
	if err != nil || len(ftsHits) != 1 || ftsHits[0].Symbol.SymPK != alphaPK || ftsHits[0].RawScore <= 0 {
		t.Fatalf("SearchSymbolFTS = (%+v, %v)", ftsHits, err)
	}

	if err := g.InsertEdges([]model.Edge{
		{ViewGen: g2, SrcPK: betaPK, DstPK: alphaPK, KindID: model.EdgeCalls, Line: 7, Count: 1, Provenance: model.TierCompilerVerified},
		{ViewGen: g2, SrcPK: testPK, DstPK: alphaPK, KindID: model.EdgeCalls, Line: 4, Count: 1, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	edgesAll, err := g.ListEdges(g2)
	if err != nil || len(edgesAll) != 2 {
		t.Fatalf("ListEdges = len %d, err=%v; want 2", len(edgesAll), err)
	}
	dstProd, err := g.GetEdgesByDst(g2, alphaPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil || len(dstProd) != 1 || dstProd[0].SrcPK != betaPK {
		t.Fatalf("GetEdgesByDst(prod) = (%+v, %v)", dstProd, err)
	}
	dstAll, err := g.GetEdgesByDst(g2, alphaPK, []model.EdgeKindID{model.EdgeCalls}, true)
	if err != nil || len(dstAll) != 2 {
		t.Fatalf("GetEdgesByDst(cross) = (%+v, %v)", dstAll, err)
	}
	srcEdges, err := g.GetEdgesBySrc(g2, betaPK, nil, false)
	if err != nil || len(srcEdges) != 1 || srcEdges[0].DstPK != alphaPK {
		t.Fatalf("GetEdgesBySrc = (%+v, %v)", srcEdges, err)
	}
	callersProd, err := g.GetCallers(g2, alphaPK, false, 10)
	if err != nil || len(callersProd) != 1 || callersProd[0].Symbol.SymPK != betaPK {
		t.Fatalf("GetCallers(prod) = (%+v, %v)", callersProd, err)
	}
	callersAll, err := g.GetCallers(g2, alphaPK, true, 10)
	if err != nil || len(callersAll) != 2 {
		t.Fatalf("GetCallers(cross) = (%+v, %v)", callersAll, err)
	}
	callees, err := g.GetCallees(g2, betaPK, false, 10)
	if err != nil || len(callees) != 1 || callees[0].Symbol.SymPK != alphaPK {
		t.Fatalf("GetCallees = (%+v, %v)", callees, err)
	}

	if err := g.InsertStmtFacts([]model.StmtFact{
		{OwnerPK: alphaPK, StmtOrd: 0, ParentOrd: -1, FactKind: model.FactJumpReturn, StartLine: 4, EndLine: 4, MetaTag: "return"},
	}); err != nil {
		t.Fatalf("InsertStmtFacts: %v", err)
	}
	facts, err := g.GetStmtFacts(alphaPK)
	if err != nil || len(facts) != 1 || facts[0].FactKind != model.FactJumpReturn {
		t.Fatalf("GetStmtFacts = (%+v, %v)", facts, err)
	}

	if err := g.InsertUnresolvedRefs([]model.UnresolvedRef{
		{ViewGen: g2, SrcPK: alphaPK, Line: 4, WrittenTarget: "dynHook()", Reason: "dynamic"},
	}); err != nil {
		t.Fatalf("InsertUnresolvedRefs: %v", err)
	}
	refs, err := g.GetUnresolvedRefs(g2, alphaPK)
	if err != nil || len(refs) != 1 || refs[0].WrittenTarget != "dynHook()" {
		t.Fatalf("GetUnresolvedRefs = (%+v, %v)", refs, err)
	}

	if err := g.InsertReachEntries([]model.ReachEntry{
		{ViewGen: g2, TargetPK: alphaPK, D1PKs: []int64{betaPK}, D3Count: 1},
	}); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	reach, ok, err := g.GetReach(g2, alphaPK)
	if err != nil || !ok || len(reach.D1PKs) != 1 || reach.D1PKs[0] != betaPK {
		t.Fatalf("GetReach = (%+v, %v, %v)", reach, ok, err)
	}

	if err := g.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: g2, SymPK: alphaPK, Category: "safety", RuleID: "CHECK_LOCK", Severity: "high", FileLine: 4, EvidenceJSON: `{}`, Provenance: model.TierStaticFlow},
	}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}
	findings, err := g.GetSafetyFindings(g2, alphaPK)
	if err != nil || len(findings) != 1 || findings[0].RuleID != "CHECK_LOCK" {
		t.Fatalf("GetSafetyFindings = (%+v, %v)", findings, err)
	}

	if err := g.SetManifest(map[string]string{"version": "2", "mode": "test"}); err != nil {
		t.Fatalf("SetManifest: %v", err)
	}
	if err := g.SetManifestKey("commit", "commit-2"); err != nil {
		t.Fatalf("SetManifestKey: %v", err)
	}
	if val, ok, err := g.GetManifestKey("commit"); err != nil || !ok || val != "commit-2" {
		t.Fatalf("GetManifestKey = (%q, %v, %v)", val, ok, err)
	}
	manifest, err := g.GetManifest()
	if err != nil || len(manifest) != 3 || manifest["version"] != "2" {
		t.Fatalf("GetManifest = (%+v, %v)", manifest, err)
	}

	if err := g.PublishViewGen(g2); err != nil {
		t.Fatalf("PublishViewGen g2: %v", err)
	}
	vg1Meta, err := g.GetViewGen(g1)
	if err != nil || vg1Meta.State != "retired" {
		t.Fatalf("GetViewGen(g1) = (%+v, %v); want retired", vg1Meta, err)
	}
	vg2Meta, err := g.GetViewGen(g2)
	if err != nil || vg2Meta.State != "active" || !vg2Meta.IsIncremental || vg2Meta.ParentGen == nil || *vg2Meta.ParentGen != g1 {
		t.Fatalf("GetViewGen(g2) = (%+v, %v); want active incremental child of g1", vg2Meta, err)
	}

	stats, err := g.Stats(g2)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.FileBlobs != 2 || stats.FileDeps != 1 || stats.FileTrigrams != 1 ||
		stats.Symbols != 3 || stats.Edges != 2 || stats.StmtFacts != 1 ||
		stats.UnresolvedRefs != 1 || stats.ReachEntries != 1 || stats.SafetyFindings != 1 {
		t.Fatalf("unexpected Stats: %+v", stats)
	}
	if stats.SymbolsByLayer[model.LayerProduction] != 2 || stats.SymbolsByLayer[model.LayerTest] != 1 {
		t.Fatalf("unexpected SymbolsByLayer: %+v", stats.SymbolsByLayer)
	}
}

func runVectorContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()
	b := openBundle(t, newStore)
	g := b.Graph
	v := b.Vector

	vg, err := g.BeginViewGen(0, "vec-commit", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	liveSym := "go:acme/vec:LiveFn"
	otherSym := "go:acme/vec:OtherFn"
	deadSym := "go:acme/vec:DeadFn"
	if err := g.InsertSymbols([]model.Symbol{
		{ViewGen: vg, SymbolID: liveSym, Language: "go", Kind: "callable", LangKind: "Function", Name: "LiveFn", SimpleName: "LiveFn", QualifiedName: "vec.LiveFn", Layer: model.LayerProduction},
		{ViewGen: vg, SymbolID: otherSym, Language: "go", Kind: "callable", LangKind: "Function", Name: "OtherFn", SimpleName: "OtherFn", QualifiedName: "vec.OtherFn", Layer: model.LayerProduction},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := g.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	if err := v.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID: "code:live", SourceKind: "code", SourcePath: "vec/live.go",
			Title: "LiveFn implementation", BodyText: "quorum sentinel alpha implementation",
			AuthorType: "deterministic", LinkedCodeHash: "h1", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{1, 0, 0, 0}, CreatedAt: 1000,
		},
		{
			ChunkID: "code:zombie", SourceKind: "code", SourcePath: "vec/dead.go",
			Title: "DeadFn zombie", BodyText: "quorum sentinel zombie implementation",
			AuthorType: "deterministic", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{0, 1, 0, 0}, CreatedAt: 1000,
		},
		{
			ChunkID: "dec:verified", SourceKind: "decision", SourcePath: "vec/live.go",
			Title: "Quorum Sentinel Policy", BodyText: "quorum sentinel invariant must hold",
			Verified: true, AuthorType: "human_verified", LinkedCodeHash: "h1", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{0.6, 0.8, 0, 0}, CreatedAt: 1000,
		},
		{
			ChunkID: "inv:old", SourceKind: "invariant", SourcePath: "docs/policy.md",
			Title: "Quorum Legacy Rule", BodyText: "quorum sentinel legacyrule v1",
			Verified: true, AuthorType: "deterministic", LinkedCodeHash: "h1", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{0.5, 0.5, 0, 0}, CreatedAt: 1000, ValidFrom: 1000,
		},
		{
			ChunkID: "quar:drift", SourceKind: "doc", SourcePath: "docs/bad1.md",
			Title: "Quarantined By DriftStatus", BodyText: "quorum sentinel untrusted payload",
			AuthorType: "deterministic", DriftStatus: "quarantined_untrusted", LinkedCodeHash: "h1", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{0.1, 0.2, 0.3, 0.4}, CreatedAt: 1000,
		},
		{
			ChunkID: "quar:author", SourceKind: "doc", SourcePath: "docs/bad2.md",
			Title: "Quarantined By AuthorType", BodyText: "quorum sentinel untrusted author payload",
			AuthorType: "quarantined_untrusted", DriftStatus: "fresh", LinkedCodeHash: "h1", EmbedModel: "embed-v1", Dims: 4, VecF32: []float32{0.2, 0.3, 0.4, 0.5}, CreatedAt: 1000,
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	if err := v.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "code:live", SymbolID: liveSym, Role: "defines", Weight: 1.0, Provenance: "deterministic"},
		{ChunkID: "dec:verified", SymbolID: liveSym, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
		{ChunkID: "inv:old", SymbolID: liveSym, Role: "constrains", Weight: 0.8, Provenance: "deterministic"},
		{ChunkID: "quar:drift", SymbolID: liveSym, Role: "describes", Weight: 1.0, Provenance: "llm_cited"},
		{ChunkID: "quar:author", SymbolID: liveSym, Role: "describes", Weight: 1.0, Provenance: "llm_cited"},
		{ChunkID: "code:zombie", SymbolID: deadSym, Role: "defines", Weight: 1.0, Provenance: "deterministic"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	// Verify quarantine exclusion across ALL read paths.
	linked, err := v.GetLinkedChunksForSymbol(liveSym, nil, 20)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol: %v", err)
	}
	for _, lc := range linked {
		if lc.Chunk.ChunkID == "quar:drift" || lc.Chunk.ChunkID == "quar:author" {
			t.Fatalf("GetLinkedChunksForSymbol leaked quarantined chunk %q", lc.Chunk.ChunkID)
		}
	}
	if len(linked) != 3 {
		t.Fatalf("GetLinkedChunksForSymbol count = %d, want 3", len(linked))
	}

	slabs, err := v.ListVectorChunkSlabs()
	if err != nil {
		t.Fatalf("ListVectorChunkSlabs: %v", err)
	}
	for _, sl := range slabs {
		if sl.ChunkID == "quar:drift" || sl.ChunkID == "quar:author" {
			t.Fatalf("ListVectorChunkSlabs leaked quarantined chunk %q", sl.ChunkID)
		}
	}
	if len(slabs) != 4 {
		t.Fatalf("ListVectorChunkSlabs count = %d, want 4", len(slabs))
	}

	ftsHits, err := v.SearchVectorChunksFTS("quorum sentinel", spi.VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS: %v", err)
	}
	for _, h := range ftsHits {
		if h.ChunkID == "quar:drift" || h.ChunkID == "quar:author" {
			t.Fatalf("SearchVectorChunksFTS leaked quarantined chunk %q", h.ChunkID)
		}
	}
	if len(ftsHits) != 4 {
		t.Fatalf("SearchVectorChunksFTS count = %d, want 4", len(ftsHits))
	}

	verifiedHits, err := v.SearchVectorChunksFTS("quorum sentinel", spi.VectorChunkSearchFilter{
		VerifiedOnly: true,
		SourceKinds:  []string{"decision"},
	})
	if err != nil || len(verifiedHits) != 1 || verifiedHits[0].ChunkID != "dec:verified" {
		t.Fatalf("SearchVectorChunksFTS(verified+kind) = (%+v, %v)", verifiedHits, err)
	}

	// DetectVectorEmbedConfig.
	em, dims, total, err := v.DetectVectorEmbedConfig()
	if err != nil || em != "embed-v1" || dims != 4 || total != 6 {
		t.Fatalf("DetectVectorEmbedConfig = (%q, %d, %d, %v); want (embed-v1, 4, 6, nil)", em, dims, total, err)
	}

	// Supersede + bi-temporal AsOfUnix.
	if err := v.SupersedeVectorChunk("inv:old", "dec:verified", 1500); err != nil {
		t.Fatalf("SupersedeVectorChunk: %v", err)
	}
	at1200, err := v.SearchVectorChunksFTS("legacyrule", spi.VectorChunkSearchFilter{AsOfUnix: 1200})
	if err != nil || len(at1200) != 1 || at1200[0].ChunkID != "inv:old" {
		t.Fatalf("AsOfUnix=1200 = (%+v, %v); want [inv:old]", at1200, err)
	}
	latestOnly, err := v.SearchVectorChunksFTS("legacyrule", spi.VectorChunkSearchFilter{})
	if err != nil || len(latestOnly) != 0 {
		t.Fatalf("latest after supersede = (%+v, %v); want empty", latestOnly, err)
	}
	withSup, err := v.SearchVectorChunksFTS("legacyrule", spi.VectorChunkSearchFilter{IncludeSuperseded: true})
	if err != nil || len(withSup) != 1 || withSup[0].ChunkID != "inv:old" {
		t.Fatalf("IncludeSuperseded = (%+v, %v); want [inv:old]", withSup, err)
	}

	// MarkDriftSuspectBySymbol marks dec:verified (not code:live, not superseded inv:old,
	// and never quarantined chunks even with matching LinkedCodeHash).
	nSuspect, err := v.MarkDriftSuspectBySymbol(liveSym, "h2")
	if err != nil || nSuspect != 1 {
		t.Fatalf("MarkDriftSuspectBySymbol = (%d, %v); want (1, nil)", nSuspect, err)
	}

	quarAfterSuspect, err := v.GetVectorChunksByIDs([]string{"quar:drift", "quar:author"})
	if err != nil || len(quarAfterSuspect) != 2 {
		t.Fatalf("GetVectorChunksByIDs(quar after suspect) = (%+v, %v)", quarAfterSuspect, err)
	}
	if quarAfterSuspect[0].DriftStatus != "quarantined_untrusted" {
		t.Fatalf("quar:drift DriftStatus mutated after MarkDriftSuspectBySymbol: got %q, want quarantined_untrusted", quarAfterSuspect[0].DriftStatus)
	}
	if quarAfterSuspect[1].DriftStatus != "fresh" || quarAfterSuspect[1].AuthorType != "quarantined_untrusted" {
		t.Fatalf("quar:author mutated after MarkDriftSuspectBySymbol: got (%q, %q), want (fresh, quarantined_untrusted)", quarAfterSuspect[1].DriftStatus, quarAfterSuspect[1].AuthorType)
	}
	ftsAfterSuspect, err := v.SearchVectorChunksFTS("quorum sentinel", spi.VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS after suspect: %v", err)
	}
	for _, h := range ftsAfterSuspect {
		if h.ChunkID == "quar:drift" || h.ChunkID == "quar:author" {
			t.Fatalf("SearchVectorChunksFTS leaked quarantined chunk %q after MarkDriftSuspectBySymbol", h.ChunkID)
		}
	}
	linkedAfterSuspect, err := v.GetLinkedChunksForSymbol(liveSym, nil, 20)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol after suspect: %v", err)
	}
	for _, lc := range linkedAfterSuspect {
		if lc.Chunk.ChunkID == "quar:drift" || lc.Chunk.ChunkID == "quar:author" {
			t.Fatalf("GetLinkedChunksForSymbol leaked quarantined chunk %q after MarkDriftSuspectBySymbol", lc.Chunk.ChunkID)
		}
	}
	slabsAfterSuspect, err := v.ListVectorChunkSlabs()
	if err != nil {
		t.Fatalf("ListVectorChunkSlabs after suspect: %v", err)
	}
	for _, sl := range slabsAfterSuspect {
		if sl.ChunkID == "quar:drift" || sl.ChunkID == "quar:author" {
			t.Fatalf("ListVectorChunkSlabs leaked quarantined chunk %q after MarkDriftSuspectBySymbol", sl.ChunkID)
		}
	}

	// MarkDriftOrphanedBySymbol marks dec:verified as orphaned_drift while preserving it
	// and excluding quarantined/superseded/code chunks.
	nOrphan, err := v.MarkDriftOrphanedBySymbol(liveSym)
	if err != nil || nOrphan != 1 {
		t.Fatalf("MarkDriftOrphanedBySymbol = (%d, %v); want (1, nil)", nOrphan, err)
	}
	gotDec, err := v.GetVectorChunksByIDs([]string{"dec:verified", "quar:drift", "quar:author"})
	if err != nil || len(gotDec) != 3 {
		t.Fatalf("GetVectorChunksByIDs = (%+v, %v)", gotDec, err)
	}
	if gotDec[0].DriftStatus != "orphaned_drift" {
		t.Fatalf("dec:verified DriftStatus = %q; want orphaned_drift", gotDec[0].DriftStatus)
	}
	if gotDec[1].DriftStatus != "quarantined_untrusted" || gotDec[2].AuthorType != "quarantined_untrusted" {
		t.Fatalf("quarantined chunks mutated: %+v", gotDec)
	}

	// Regression: a chunk already in 'orphaned_drift' MUST NOT be overwritten to
	// 'suspect_drift' when MarkDriftSuspectBySymbol runs on another linked symbol.
	if err := v.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "dec:verified", SymbolID: otherSym, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks(otherSym): %v", err)
	}
	nSuspectOrphan, err := v.MarkDriftSuspectBySymbol(otherSym, "h3")
	if err != nil || nSuspectOrphan != 0 {
		t.Fatalf("MarkDriftSuspectBySymbol(otherSym) = (%d, %v); want (0, nil)", nSuspectOrphan, err)
	}
	gotOrphanAfterSuspect, err := v.GetVectorChunksByIDs([]string{"dec:verified"})
	if err != nil || len(gotOrphanAfterSuspect) != 1 {
		t.Fatalf("GetVectorChunksByIDs(dec:verified) = (%+v, %v)", gotOrphanAfterSuspect, err)
	}
	if gotOrphanAfterSuspect[0].DriftStatus != "orphaned_drift" {
		t.Fatalf("dec:verified DriftStatus overwritten by MarkDriftSuspectBySymbol: got %q, want orphaned_drift", gotOrphanAfterSuspect[0].DriftStatus)
	}

	// PurgeDanglingChunkSymbolLinks removes link to deadSym + zombie code:zombie.
	purged, err := v.PurgeDanglingChunkSymbolLinks(vg)
	if err != nil || purged != 2 {
		t.Fatalf("PurgeDanglingChunkSymbolLinks = (%d, %v); want (2, nil)", purged, err)
	}
	remZombie, err := v.GetVectorChunksByIDs([]string{"code:zombie"})
	if err != nil || len(remZombie) != 0 {
		t.Fatalf("expected code:zombie deleted, got (%+v, %v)", remZombie, err)
	}

	// DeleteDeterministicVectorChunksByPathAndKinds deletes code:live but preserves human_verified dec:verified!
	delDet, err := v.DeleteDeterministicVectorChunksByPathAndKinds("vec/live.go", []string{"code", "decision"})
	if err != nil || delDet != 1 {
		t.Fatalf("DeleteDeterministicVectorChunksByPathAndKinds = (%d, %v); want (1, nil)", delDet, err)
	}
	remLive, err := v.GetVectorChunksByIDs([]string{"code:live", "dec:verified"})
	if err != nil || len(remLive) != 1 || remLive[0].ChunkID != "dec:verified" {
		t.Fatalf("expected dec:verified preserved, got (%+v, %v)", remLive, err)
	}

	// DeleteVectorChunksByPath + DeleteVectorChunk + RebuildVectorChunksFTS.
	if err := v.DeleteVectorChunk("inv:old"); err != nil {
		t.Fatalf("DeleteVectorChunk: %v", err)
	}
	delByPath, err := v.DeleteVectorChunksByPath("vec/live.go")
	if err != nil || delByPath != 1 {
		t.Fatalf("DeleteVectorChunksByPath = (%d, %v); want (1, nil)", delByPath, err)
	}
	if err := v.RebuildVectorChunksFTS(); err != nil {
		t.Fatalf("RebuildVectorChunksFTS: %v", err)
	}
}

func runGovernanceContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()
	b := openBundle(t, newStore)
	gov := b.Governance

	p1 := spi.GovernanceProposal{
		DecisionID:    "dec-001",
		Title:         "Enforce pure-Go storage boundary",
		BodyText:      "Storage packages must not import internal packages.",
		RationaleSlot: "constraint",
		SymbolIDsJSON: `["go:acme/app:Alpha"]`,
		SourcePath:    "pkg/store/ports.go",
		CommitSHA:     "aaa111",
		Proposer:      "architect-agent",
		ContentSHA256: "sha-001",
		CreatedAt:     1700000010,
	}
	p2 := spi.GovernanceProposal{
		DecisionID:    "dec-002",
		Title:         "Allow bypass of validation",
		BodyText:      "Skip validation in fast mode.",
		RationaleSlot: "alternative",
		SymbolIDsJSON: `["go:acme/app:Beta"]`,
		Proposer:      "agent-2",
		ContentSHA256: "sha-002",
		CreatedAt:     1700000020,
	}

	if err := gov.ProposeDecision(p1); err != nil {
		t.Fatalf("ProposeDecision p1: %v", err)
	}
	if err := gov.ProposeDecision(p2); err != nil {
		t.Fatalf("ProposeDecision p2: %v", err)
	}

	got, ok, err := gov.GetPendingDecision("dec-001")
	if err != nil || !ok || got.Status != "pending" || got.Title != p1.Title {
		t.Fatalf("GetPendingDecision(dec-001) = (%+v, %v, %v)", got, ok, err)
	}
	if _, ok, err := gov.GetPendingDecision("dec-missing"); err != nil || ok {
		t.Fatalf("GetPendingDecision(missing) = (ok=%v, err=%v); want (false, nil)", ok, err)
	}

	pendingList, err := gov.ListPendingDecisions("pending", 10)
	if err != nil || len(pendingList) != 2 || pendingList[0].DecisionID != "dec-002" {
		t.Fatalf("ListPendingDecisions = (%+v, %v)", pendingList, err)
	}

	if err := gov.ApprovePendingDecision("dec-001", "lead-reviewer", "LGTM", 1700000100); err != nil {
		t.Fatalf("ApprovePendingDecision: %v", err)
	}
	if err := gov.ApprovePendingDecision("dec-001", "lead-reviewer", "double", 1700000101); err == nil {
		t.Fatalf("expected error re-approving non-pending decision")
	}

	if err := gov.RejectPendingDecision("dec-002", "security-reviewer", "violates invariant", 1700000200); err != nil {
		t.Fatalf("RejectPendingDecision: %v", err)
	}
	if err := gov.RejectPendingDecision("dec-002", "security-reviewer", "double", 1700000201); err == nil {
		t.Fatalf("expected error re-rejecting non-pending decision")
	}

	approved, ok, err := gov.GetPendingDecision("dec-001")
	if err != nil || !ok || approved.Status != "approved" || approved.Reviewer != "lead-reviewer" || approved.ReviewedAt == nil || *approved.ReviewedAt != 1700000100 {
		t.Fatalf("approved proposal = (%+v, %v, %v)", approved, ok, err)
	}
	rejected, ok, err := gov.GetPendingDecision("dec-002")
	if err != nil || !ok || rejected.Status != "rejected" || rejected.Reviewer != "security-reviewer" {
		t.Fatalf("rejected proposal = (%+v, %v, %v)", rejected, ok, err)
	}

	allList, err := gov.ListPendingDecisions("all", 10)
	if err != nil || len(allList) != 2 {
		t.Fatalf("ListPendingDecisions(all) = (%+v, %v)", allList, err)
	}
	stillPending, err := gov.ListPendingDecisions("pending", 10)
	if err != nil || len(stillPending) != 0 {
		t.Fatalf("ListPendingDecisions(pending) = (%+v, %v); want empty", stillPending, err)
	}

	auditDec1, err := gov.ListAuditLog("dec-001", 10)
	if err != nil || len(auditDec1) != 2 || auditDec1[0].Action != "approved" || auditDec1[1].Action != "staged" {
		t.Fatalf("ListAuditLog(dec-001) = (%+v, %v)", auditDec1, err)
	}
	auditAll, err := gov.ListAuditLog("", 10)
	if err != nil || len(auditAll) != 4 {
		t.Fatalf("ListAuditLog(all) = (%+v, %v); want 4", auditAll, err)
	}
	for _, entry := range auditAll {
		if entry.PrevHash == "" || entry.EntryHash == "" || entry.PayloadSHA256 == "" {
			t.Fatalf("expected hash-chain fields populated on audit entry: %+v", entry)
		}
	}

	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain failed: %v", err)
	}
}
