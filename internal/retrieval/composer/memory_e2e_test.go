package composer_test

import (
	"context"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func TestComposerEngineOnMemoryStoreE2E(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	t.Cleanup(func() { _ = mem.Close() })

	if err := mem.InsertBuildConfig(model.BuildConfig{
		ConfigBit: 0, ConfigID: "mem-default", BuildSystem: "go", TargetTriple: "darwin/arm64",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}
	vg, err := mem.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	src := "package svc\n\nfunc HandleOrder(id string) error {\n\treturn validateOrder(id)\n}\n\nfunc validateOrder(id string) error {\n\tif id == \"\" {\n\t\treturn nil\n\t}\n\treturn nil\n}\n"
	fid := identity.FileID(vg, "svc/order.go")
	if err := mem.InsertFileBlobs([]model.FileBlob{{
		FileID: fid, ViewGen: vg, FilePath: "svc/order.go", Language: "go",
		Layer: model.LayerProduction, SHA256: "sha-order", ByteLen: len(src), LineCount: 12,
		Content: []byte(src),
	}}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	handleID := "go:example.com/svc:HandleOrder"
	validateID := "go:example.com/svc:validateOrder"
	handlePK := identity.SymPK(handleID)
	validatePK := identity.SymPK(validateID)

	if err := mem.InsertSymbols([]model.Symbol{
		{
			SymPK: handlePK, ViewGen: vg, SymbolID: handleID, Language: "go",
			Kind: "function", LangKind: "func", Name: "HandleOrder", SimpleName: "HandleOrder",
			QualifiedName: "svc.HandleOrder", FileID: fid, FilePath: "svc/order.go",
			StartLine: 3, EndLine: 5, Layer: model.LayerProduction, ConfigMask: 1,
			Visibility: "public", Signature: "func HandleOrder(id string) error",
			SearchTokens: "handle order validate", Provenance: model.TierCompilerVerified, IsReachable: true,
		},
		{
			SymPK: validatePK, ViewGen: vg, SymbolID: validateID, Language: "go",
			Kind: "function", LangKind: "func", Name: "validateOrder", SimpleName: "validateOrder",
			QualifiedName: "svc.validateOrder", FileID: fid, FilePath: "svc/order.go",
			StartLine: 7, EndLine: 12, Layer: model.LayerProduction, ConfigMask: 1,
			Visibility: "private", Signature: "func validateOrder(id string) error",
			SearchTokens: "validate order check", Provenance: model.TierCompilerVerified, IsReachable: true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := mem.InsertEdges([]model.Edge{{
		ViewGen: vg, SrcPK: handlePK, DstPK: validatePK, KindID: model.EdgeCalls,
		Line: 4, Count: 1, Provenance: model.TierCompilerVerified, ConfigMask: 1,
	}}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := mem.InsertReachEntries([]model.ReachEntry{{
		ViewGen: vg, TargetPK: validatePK, D1PKs: []int64{handlePK}, D3Count: 1,
	}}); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := mem.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := mem.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	emb := vector.NewLocalHashEmbedder(128)
	vec, err := emb.Embed(ctx, "Order Validation Policy HandleOrder must validate every incoming order id before persistence.")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if err := mem.InsertVectorChunks([]model.VectorChunk{{
		ChunkID: "adr:order-validation", SourceKind: "adr", Language: "markdown",
		Title: "Order Validation Policy", BodyText: "HandleOrder must validate every incoming order id before persistence.",
		Verified: true, EmbedModel: emb.ModelName(), Dims: len(vec), VecF32: vec,
		SourcePath: "docs/adr-order.md", AuthorType: "deterministic", DriftStatus: "fresh",
	}}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := mem.InsertChunkSymbolLinks([]model.ChunkSymbolLink{{
		ChunkID: "adr:order-validation", SymbolID: handleID, Role: "constrains", Weight: 1.0, Provenance: "deterministic",
	}}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}
	if err := mem.RebuildVectorChunksFTS(); err != nil {
		t.Fatalf("RebuildVectorChunksFTS: %v", err)
	}
	bridge := vector.NewBridge(mem.Vector(), emb)

	eng, err := composer.NewEngine(mem.Graph(), bridge, composer.Options{
		VectorStore: mem.Vector(),
		Ontology:    mem.Ontology(),
	})
	if err != nil {
		t.Fatalf("NewEngine on memory store: %v", err)
	}
	if eng.Store() != nil {
		t.Fatalf("expected Store() == nil on non-sqlite memory backend")
	}
	if eng.GraphStore() == nil || eng.VectorStore() == nil {
		t.Fatalf("expected non-nil GraphStore and VectorStore ports")
	}

	ws, err := eng.WorkspaceInfo(ctx)
	if err != nil {
		t.Fatalf("WorkspaceInfo: %v", err)
	}
	if ws.ViewGen != vg || ws.Stats.Symbols != 2 || ws.Stats.Edges != 1 {
		t.Fatalf("unexpected WorkspaceInfo: viewGen=%d stats=%+v", ws.ViewGen, ws.Stats)
	}

	loc, err := eng.Locate(ctx, composer.LocateRequest{Query: "HandleOrder", Kind: "exact", Limit: 5})
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if len(loc.Matches) == 0 || loc.Matches[0].Symbol.SymbolID != handleID {
		t.Fatalf("Locate exact = %+v, want %s", loc.Matches, handleID)
	}

	comp, err := eng.ComposeContext(ctx, composer.ContextRequest{Query: "HandleOrder", BudgetTokens: 2000})
	if err != nil {
		t.Fatalf("ComposeContext: %v", err)
	}
	if len(comp.CoreSymbols) == 0 || !strings.Contains(comp.CKX1, "HandleOrder") {
		t.Fatalf("ComposeContext missed HandleOrder: core=%d ckx1=%s", len(comp.CoreSymbols), comp.CKX1)
	}

	flow, err := eng.TraceFlow(ctx, composer.FlowRequest{From: handleID, To: validateID, Direction: "forward", Depth: 2})
	if err != nil {
		t.Fatalf("TraceFlow: %v", err)
	}
	if !strings.Contains(flow.CKX1, "validateOrder") {
		t.Fatalf("TraceFlow missed callee validateOrder: %s", flow.CKX1)
	}

	imp, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: validateID, Depth: 2})
	if err != nil {
		t.Fatalf("ComputeImpact: %v", err)
	}
	if !strings.Contains(imp.CKX1, "HandleOrder") {
		t.Fatalf("ComputeImpact missed caller HandleOrder: %s", imp.CKX1)
	}

	rat, err := eng.GetRationale(ctx, composer.RationaleRequest{Target: handleID})
	if err != nil {
		t.Fatalf("GetRationale: %v", err)
	}
	if !strings.Contains(rat.CKX1, "Order Validation Policy") {
		t.Fatalf("GetRationale missed ADR chunk: %s", rat.CKX1)
	}
}
