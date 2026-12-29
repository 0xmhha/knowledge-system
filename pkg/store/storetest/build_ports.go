package storetest

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// RunBuildPortContract verifies spi.GraphBuildPort, spi.ChangeHistoryWriter,
// and spi.VectorMaintenancePort semantics identically across storage backends.
func RunBuildPortContract(t *testing.T, newStore func(t *testing.T) StoreBundle) {
	t.Helper()

	t.Run("GraphBuildAndVectorMaintenancePorts", func(t *testing.T) {
		b := newStore(t)
		t.Cleanup(func() {
			if b.Close != nil {
				_ = b.Close()
			}
		})

		activeGen := assertGraphBuildPortContract(t, b.Graph)
		assertVectorMaintenancePortContract(t, b.Vector, activeGen)
		assertChangeHistoryWriterContract(t, b.Graph)
	})
}

func assertGraphBuildPortContract(t *testing.T, g spi.GraphStore) int64 {
	t.Helper()
	gbp, ok := g.(spi.GraphBuildPort)
	if !ok {
		t.Fatalf("GraphStore does not implement spi.GraphBuildPort")
	}

	wantCfg := model.BuildConfig{
		ConfigBit:     0,
		ConfigID:      "default-build",
		BuildSystem:   "go",
		TargetTriple:  "darwin/arm64",
		ToolchainHash: "tc-sha-1",
		ScopeDigest:   "scope-sha-1",
	}
	if err := g.InsertBuildConfig(wantCfg); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}
	gotCfg, found, err := gbp.GetBuildConfig(0)
	if err != nil || !found || gotCfg.ConfigID != wantCfg.ConfigID || gotCfg.ToolchainHash != wantCfg.ToolchainHash {
		t.Fatalf("GetBuildConfig(0) = (%+v, %v, %v), want %+v", gotCfg, found, err, wantCfg)
	}

	activeGen := seedActiveBuildGen(t, g)
	assertBatchBuildListings(t, gbp, activeGen, identity.SymPK("go:main:A"))
	assertAbortViewGenSemantics(t, g, gbp, activeGen)
	return activeGen
}

func seedActiveBuildGen(t *testing.T, g spi.GraphStore) int64 {
	t.Helper()
	activeGen, err := g.BeginViewGen(0, "abc123", false)
	if err != nil {
		t.Fatalf("BeginViewGen active: %v", err)
	}
	fid := identity.FileID(activeGen, "main.go")
	if err := g.InsertFileBlobs([]model.FileBlob{{
		FileID: fid, ViewGen: activeGen, FilePath: "main.go", Language: "go",
		Layer: model.LayerProduction, SHA256: "sha-main", ByteLen: 20, LineCount: 2,
		Content: []byte("package main\nfunc A(){}\n"),
	}}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	symPK := identity.SymPK("go:main:A")
	if err := g.InsertSymbols([]model.Symbol{{
		SymPK: symPK, ViewGen: activeGen, SymbolID: "go:main:A", Language: "go",
		Kind: "function", LangKind: "func", Name: "A", SimpleName: "A", QualifiedName: "main.A",
		FileID: fid, FilePath: "main.go", StartLine: 2, EndLine: 2, Layer: model.LayerProduction,
		ConfigMask: 1, Provenance: model.TierCompilerVerified, IsReachable: true,
	}}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := g.InsertStmtFacts([]model.StmtFact{{
		OwnerPK: symPK, StmtOrd: 0, ParentOrd: -1, FactKind: model.FactKindID(1),
		StartLine: 2, EndLine: 2, MetaTag: "branch",
	}}); err != nil {
		t.Fatalf("InsertStmtFacts: %v", err)
	}
	if err := g.InsertUnresolvedRefs([]model.UnresolvedRef{{
		ViewGen: activeGen, SrcPK: symPK, Line: 2, WrittenTarget: "dynCall", Reason: "dynamic",
	}}); err != nil {
		t.Fatalf("InsertUnresolvedRefs: %v", err)
	}
	if err := g.InsertSafetyFindings([]model.SafetyFinding{{
		ViewGen: activeGen, SymPK: symPK, Category: "security", RuleID: "R1",
		Severity: "low", FileLine: 2, EvidenceJSON: `{"evidence":"demo"}`, Provenance: model.TierStaticFlow,
	}}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}
	if err := g.InsertReachEntries([]model.ReachEntry{{
		ViewGen: activeGen, TargetPK: symPK, D1PKs: []int64{symPK}, D2PKs: []int64{symPK + 1},
		D3Count: 2, Truncated: false, LandmarkFwd: []uint16{1, 2}, LandmarkRev: []uint16{3, 4},
	}}); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := g.PublishViewGen(activeGen); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}
	return activeGen
}

func assertBatchBuildListings(t *testing.T, gbp spi.GraphBuildPort, activeGen, symPK int64) {
	t.Helper()
	if meta, err := gbp.ListFileBlobMeta(activeGen); err != nil || len(meta) != 1 || meta[0].FilePath != "main.go" {
		t.Fatalf("ListFileBlobMeta = (%v, %v), want 1 row for main.go", meta, err)
	}
	if reach, err := gbp.ListReachEntries(activeGen); err != nil || len(reach) != 1 || reach[0].TargetPK != symPK || len(reach[0].D1PKs) != 1 || len(reach[0].LandmarkFwd) != 2 {
		t.Fatalf("ListReachEntries = (%v, %v), want 1 row for symPK", reach, err)
	}
	if facts, err := gbp.ListStmtFacts(activeGen); err != nil || len(facts) != 1 || facts[0].OwnerPK != symPK {
		t.Fatalf("ListStmtFacts = (%v, %v), want 1 row", facts, err)
	}
	if refs, err := gbp.ListUnresolvedRefs(activeGen); err != nil || len(refs) != 1 || refs[0].WrittenTarget != "dynCall" {
		t.Fatalf("ListUnresolvedRefs = (%v, %v), want 1 row", refs, err)
	}
	if finds, err := gbp.ListSafetyFindings(activeGen); err != nil || len(finds) != 1 || finds[0].RuleID != "R1" {
		t.Fatalf("ListSafetyFindings = (%v, %v), want 1 row", finds, err)
	}
}

func assertAbortViewGenSemantics(t *testing.T, g spi.GraphStore, gbp spi.GraphBuildPort, activeGen int64) {
	t.Helper()
	if err := gbp.AbortViewGen(activeGen); err != nil {
		t.Fatalf("AbortViewGen(active): %v", err)
	}
	if syms, err := g.ListSymbols(activeGen); err != nil || len(syms) != 1 {
		t.Fatalf("AbortViewGen unexpectedly mutated active gen: syms=%d err=%v", len(syms), err)
	}

	shadowGen, err := g.BeginViewGen(activeGen, "def456", true)
	if err != nil {
		t.Fatalf("BeginViewGen shadow: %v", err)
	}
	shadowFID := identity.FileID(shadowGen, "shadow.go")
	if err := g.InsertFileBlobs([]model.FileBlob{{
		FileID: shadowFID, ViewGen: shadowGen, FilePath: "shadow.go", Language: "go",
		Layer: model.LayerProduction, SHA256: "sha-shadow", ByteLen: 10, LineCount: 1,
		Content: []byte("package s\n"),
	}}); err != nil {
		t.Fatalf("InsertFileBlobs shadow: %v", err)
	}
	if err := gbp.AbortViewGen(shadowGen); err != nil {
		t.Fatalf("AbortViewGen(shadow): %v", err)
	}
	if blobs, err := g.ListFileBlobs(shadowGen); err != nil || len(blobs) != 0 {
		t.Fatalf("shadow file_blobs still present after AbortViewGen: len=%d err=%v", len(blobs), err)
	}
}

func assertVectorMaintenancePortContract(t *testing.T, v spi.VectorStore, activeGen int64) {
	t.Helper()
	vmp, ok := v.(spi.VectorMaintenancePort)
	if !ok {
		t.Fatalf("VectorStore does not implement spi.VectorMaintenancePort")
	}

	if err := v.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID: "code:bp:main:A", SourceKind: "code", Language: "go",
			Title: "A", BodyText: "func A(){}", Verified: true, EmbedModel: "hash", Dims: 4,
			VecF32: []float32{1, 0, 0, 0}, SourcePath: "bp_main.go", AuthorType: "deterministic",
			DriftStatus: "fresh",
		},
		{
			ChunkID: "adr:bp-001", SourceKind: "adr", Language: "markdown",
			Title: "ADR BP 1", BodyText: "Use SPI", Verified: true, EmbedModel: "hash", Dims: 4,
			VecF32: []float32{0, 1, 0, 0}, SourcePath: "docs/bp-adr-001.md", AuthorType: "deterministic",
			DriftStatus: "fresh",
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := v.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "code:bp:main:A", SymbolID: "go:main:A", Role: "defines", Weight: 1.0, Provenance: "deterministic"},
		{ChunkID: "adr:bp-001", SymbolID: "go:main:DeletedBP", Role: "constrains", Weight: 0.9, Provenance: "deterministic"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	paths, err := vmp.ListDeterministicSourcePaths([]string{"code", "invariant", "constraint"})
	if err != nil || !containsStr(paths, "bp_main.go") {
		t.Fatalf("ListDeterministicSourcePaths = (%v, %v), want to contain bp_main.go", paths, err)
	}
	fps, err := vmp.ListDeterministicDocFingerprints([]string{"adr"})
	if err != nil || !containsDocFP(fps, "adr:bp-001") {
		t.Fatalf("ListDeterministicDocFingerprints = (%v, %v), want to contain adr:bp-001", fps, err)
	}
	links, err := vmp.ListChunkLinksByChunkIDs(context.Background(), []string{"code:bp:main:A", "adr:bp-001"})
	if err != nil || len(links) != 2 {
		t.Fatalf("ListChunkLinksByChunkIDs = (%v, %v), want 2 links", links, err)
	}
	dangling, err := vmp.ListDanglingLinkedSymbolIDs(activeGen)
	if err != nil || !containsStr(dangling, "go:main:DeletedBP") {
		t.Fatalf("ListDanglingLinkedSymbolIDs = (%v, %v), want to contain go:main:DeletedBP", dangling, err)
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func containsDocFP(list []spi.DeterministicDocFingerprint, wantChunkID string) bool {
	for _, fp := range list {
		if fp.ChunkID == wantChunkID {
			return true
		}
	}
	return false
}

func assertChangeHistoryWriterContract(t *testing.T, g spi.GraphStore) {
	t.Helper()
	chw, ok := g.(spi.ChangeHistoryWriter)
	if !ok {
		return
	}
	if err := chw.InsertChangeRequests([]model.ChangeRequest{{
		CRID: "cr-1", Repo: "demo", Title: "init", IntentSource: "commit_msg", CommittedAt: 100,
	}}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}
	if err := chw.InsertSymbolChanges([]model.SymbolChange{{
		SymbolID: "go:main:A", CRID: "cr-1", ChangeKind: "added", LinesDelta: 2,
	}}); err != nil {
		t.Fatalf("InsertSymbolChanges: %v", err)
	}
	ids, err := g.ListChangeRequestIDs()
	if err != nil {
		t.Fatalf("ListChangeRequestIDs: %v", err)
	}
	if _, ok := ids["cr-1"]; !ok {
		t.Fatalf("expected cr-1 in ListChangeRequestIDs, got %v", ids)
	}
}
