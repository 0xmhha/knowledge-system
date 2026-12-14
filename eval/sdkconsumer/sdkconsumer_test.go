package sdkconsumer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/ext"
	gofe "github.com/0xmhha/knowledge-system/pkg/frontend/golang"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	goscope "github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

func openMigratedSQLite(t *testing.T, name string) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("sqlite.Open(%s): %v", name, err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("st.Migrate(%s): %v", name, err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func writeProjectFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(abs), err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", abs, err)
		}
	}
}

func mustLocateSingleSymbol(t *testing.T, ctx context.Context, q *graph.Querier, query string) model.Symbol {
	t.Helper()
	syms, err := q.LocateExact(ctx, query, 10)
	if err != nil {
		t.Fatalf("LocateExact(%q): %v", query, err)
	}
	if len(syms) == 0 {
		t.Fatalf("LocateExact(%q): expected at least 1 symbol, got 0", query)
	}
	for _, s := range syms {
		if s.Layer != model.LayerOutside && s.Kind == "callable" {
			return s
		}
	}
	return syms[0]
}

// ---------------------------------------------------------------------------
// TS-01: External Consumer Builds Graph As-Is via Public pkg/ APIs
// ---------------------------------------------------------------------------

func TestTS01_ExternalGraphBuildAsIs(t *testing.T) {
	sampleRoot := t.TempDir()
	writeProjectFiles(t, sampleRoot, map[string]string{
		"go.mod": "module example.com/ordersvc\n\ngo 1.25\n",
		"main.go": `package main

import (
	"fmt"

	"example.com/ordersvc/service"
)

func runCheckout() error {
	repo := service.NewMemoryOrderStore()
	svc := service.NewOrderService(repo)
	return svc.PlaceOrder("ord-100", 3)
}

func main() {
	if err := runCheckout(); err != nil {
		fmt.Println("checkout failed:", err)
	}
}
`,
		"service/order.go": `package service

type OrderService struct {
	store OrderStore
}

func NewOrderService(store OrderStore) *OrderService {
	return &OrderService{store: store}
}

func (svc *OrderService) PlaceOrder(id string, qty int) error {
	total := computeOrderTotal(qty)
	return svc.store.SaveOrder(id, total)
}

func computeOrderTotal(qty int) int {
	return qty * 100
}
`,
		"service/repo.go": `package service

type OrderStore interface {
	SaveOrder(id string, total int) error
}

type MemoryOrderStore struct {
	saved map[string]int
}

func NewMemoryOrderStore() *MemoryOrderStore {
	return &MemoryOrderStore{saved: make(map[string]int)}
}

func (s *MemoryOrderStore) SaveOrder(id string, total int) error {
	return persistRecord(s.saved, id, total)
}

func persistRecord(dst map[string]int, id string, total int) error {
	dst[id] = total
	return nil
}
`,
	})

	st := openMigratedSQLite(t, "ts01_graph.db")
	builder, err := graph.NewBuilder(
		graph.WithStore(st.Graph()),
		graph.WithScopeExtractor(goscope.NewExtractor()),
		graph.WithFrontend(gofe.NewFrontend()),
	)
	if err != nil {
		t.Fatalf("graph.NewBuilder: %v", err)
	}
	defer func() {
		if err := builder.Close(); err != nil {
			t.Errorf("builder.Close: %v", err)
		}
	}()

	ctx := context.Background()
	report, delta, err := builder.BuildCold(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if report.ViewGen <= 0 || report.Incremental {
		t.Fatalf("unexpected BuildReport lifecycle: %+v", report)
	}
	if report.Symbols <= 0 || report.Edges <= 0 || report.ReachEntries <= 0 {
		t.Fatalf("expected positive Symbols, Edges, and ReachEntries, got %+v", report)
	}
	if !delta.IsCold || len(delta.AddedFiles) != 3 || len(delta.AddedSymbols) == 0 {
		t.Fatalf("unexpected cold GraphDelta: %+v", delta)
	}

	querier := graph.NewQuerier(st.Graph())

	placeOrderSym := mustLocateSingleSymbol(t, ctx, querier, "PlaceOrder")
	persistSym := mustLocateSingleSymbol(t, ctx, querier, "persistRecord")
	runCheckoutSym := mustLocateSingleSymbol(t, ctx, querier, "runCheckout")
	totalSym := mustLocateSingleSymbol(t, ctx, querier, "computeOrderTotal")

	// Verify LocateExact also resolves by canonical SymbolID and QualifiedName.
	byID, err := querier.LocateExact(ctx, placeOrderSym.SymbolID, 5)
	if err != nil || len(byID) != 1 || byID[0].SymbolID != placeOrderSym.SymbolID {
		t.Fatalf("LocateExact(SymbolID) = (%+v, %v)", byID, err)
	}
	byQName, err := querier.LocateExact(ctx, totalSym.QualifiedName, 5)
	if err != nil || len(byQName) == 0 || byQName[0].SymbolID != totalSym.SymbolID {
		t.Fatalf("LocateExact(QualifiedName) = (%+v, %v)", byQName, err)
	}

	// Verify trigram-accelerated LocateRegex.
	regexHits, err := querier.LocateRegex(ctx, `func\s+computeOrderTotal`, 10)
	if err != nil || len(regexHits) != 1 || regexHits[0].FilePath != "service/order.go" {
		t.Fatalf("LocateRegex = (%+v, %v)", regexHits, err)
	}

	// Verify Impact over interface dispatch & helper chain targeting persistRecord.
	impact, err := querier.Impact(ctx, persistSym.SymbolID, 5)
	if err != nil {
		t.Fatalf("Impact(persistRecord): %v", err)
	}
	if impact.TotalImpacted == 0 {
		t.Fatalf("expected non-zero TotalImpacted for persistRecord, got %+v", impact)
	}
	impactedIDs := make(map[string]bool, len(impact.Impacted))
	for _, imp := range impact.Impacted {
		impactedIDs[imp.Symbol.SymbolID] = true
	}
	if !impactedIDs[placeOrderSym.SymbolID] {
		t.Fatalf("expected PlaceOrder (%s) in Impact of persistRecord, got %+v", placeOrderSym.SymbolID, impact.Impacted)
	}

	// Verify Flow from runCheckout -> PlaceOrder and PlaceOrder -> persistRecord (interface dispatch + helper).
	flowToService, err := querier.Flow(ctx, runCheckoutSym.SymbolID, placeOrderSym.SymbolID, 4)
	if err != nil {
		t.Fatalf("Flow(runCheckout -> PlaceOrder): %v", err)
	}
	if !flowToService.Found || flowToService.Depth < 1 {
		t.Fatalf("expected Flow runCheckout -> PlaceOrder, got %+v", flowToService)
	}

	flowToRepo, err := querier.Flow(ctx, placeOrderSym.SymbolID, persistSym.SymbolID, 6)
	if err != nil {
		t.Fatalf("Flow(PlaceOrder -> persistRecord): %v", err)
	}
	if !flowToRepo.Found || flowToRepo.Depth < 2 {
		t.Fatalf("expected multi-hop Flow PlaceOrder -> persistRecord via SaveOrder, got %+v", flowToRepo)
	}

	// Verify SyncIncremental on modifying 1 of 3 files (33.3% <= 40% churn threshold).
	writeProjectFiles(t, sampleRoot, map[string]string{
		"service/repo.go": `package service

type OrderStore interface {
	SaveOrder(id string, total int) error
}

type MemoryOrderStore struct {
	saved map[string]int
}

func NewMemoryOrderStore() *MemoryOrderStore {
	return &MemoryOrderStore{saved: make(map[string]int)}
}

func (s *MemoryOrderStore) SaveOrder(id string, total int) error {
	return persistRecord(s.saved, id, total, "v2")
}

func persistRecord(dst map[string]int, id string, total int, tag string) error {
	_ = tag
	dst[id] = total
	return nil
}
`,
	})

	incReport, incDelta, err := builder.SyncIncremental(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("SyncIncremental: %v", err)
	}
	if !incReport.Incremental || incReport.ViewGen != report.ViewGen+1 || incReport.ParentGen != report.ViewGen {
		t.Fatalf("unexpected incremental BuildReport: %+v", incReport)
	}
	if incDelta.IsCold {
		t.Fatalf("expected incremental GraphDelta.IsCold=false, got %+v", incDelta)
	}
	if !slices.Equal(incDelta.ModifiedFiles, []string{"service/repo.go"}) {
		t.Fatalf("ModifiedFiles = %v, want [service/repo.go]", incDelta.ModifiedFiles)
	}
	updatedIDs := make(map[string]bool, len(incDelta.UpdatedSymbols))
	for _, s := range incDelta.UpdatedSymbols {
		updatedIDs[s.SymbolID] = true
	}
	if !updatedIDs[persistSym.SymbolID] {
		t.Fatalf("expected UpdatedSymbols to contain %s, got %+v", persistSym.SymbolID, incDelta.UpdatedSymbols)
	}
}

// ---------------------------------------------------------------------------
// TS-02: Custom ScopePolicy + CrossLangLinker Extension Points
// ---------------------------------------------------------------------------

type protoRPCFrontend struct{}

var _ spi.LanguageFrontend = (*protoRPCFrontend)(nil)

func (*protoRPCFrontend) Language() string     { return "proto" }
func (*protoRPCFrontend) Extensions() []string { return []string{".proto"} }

func (*protoRPCFrontend) ExtractFast(_ context.Context, file spi.ScopedFile, _ []byte) (spi.FastUnit, error) {
	symID := identity.Format(identity.Parts{
		Lang:       identity.LangProto,
		ModuleID:   "orders",
		SymbolPath: "CreateOrderRPC",
	})
	return spi.FastUnit{
		File:    file,
		Package: "orders",
		Symbols: []model.Symbol{
			{
				SymbolID:      symID,
				Language:      "proto",
				Kind:          "callable",
				LangKind:      "Protobuf RPC",
				Name:          "CreateOrderRPC",
				SimpleName:    "CreateOrderRPC",
				QualifiedName: "orders.CreateOrderRPC",
				FilePath:      file.Path,
				StartLine:     1,
				EndLine:       1,
				Layer:         model.LayerProduction,
				Visibility:    "public",
				Signature:     "rpc CreateOrderRPC(OrderReq) returns (OrderResp)",
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			},
		},
	}, nil
}

func (p *protoRPCFrontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, _ []string) (spi.SemanticUnit, error) {
	unit := spi.SemanticUnit{
		Language: "proto",
		ConfigID: scope.ConfigID,
		Packages: []string{"orders"},
	}
	for _, sf := range scope.Files {
		fu, err := p.ExtractFast(ctx, sf, nil)
		if err != nil {
			return spi.SemanticUnit{}, err
		}
		unit.Symbols = append(unit.Symbols, fu.Symbols...)
	}
	return unit, nil
}

func (*protoRPCFrontend) Dependencies(_ context.Context, _ spi.BuildScope) (map[string][]string, error) {
	return map[string][]string{}, nil
}

type syntheticRPCLinker struct {
	invoked atomic.Int32
}

var _ spi.CrossLangLinker = (*syntheticRPCLinker)(nil)

func (*syntheticRPCLinker) Name() string { return "synthetic-rpc-linker" }

func (l *syntheticRPCLinker) Link(_ context.Context, units []spi.SemanticUnit) ([]model.Edge, error) {
	l.invoked.Add(1)
	var goHandlers []model.Symbol
	var protoRPCs []model.Symbol
	for _, u := range units {
		for _, s := range u.Symbols {
			switch {
			case u.Language == "go" && s.SimpleName == "HandleCreateOrder":
				goHandlers = append(goHandlers, s)
			case u.Language == "proto" && s.SimpleName == "CreateOrderRPC":
				protoRPCs = append(protoRPCs, s)
			}
		}
	}
	var edges []model.Edge
	for _, h := range goHandlers {
		for _, rpc := range protoRPCs {
			edges = append(edges, model.Edge{
				SrcPK:        identity.SymPK(h.SymbolID),
				DstPK:        identity.SymPK(rpc.SymbolID),
				KindID:       model.EdgeRPCCalls,
				Line:         h.StartLine,
				Count:        1,
				Provenance:   spi.TierStaticFlow,
				DispatchKind: "custom_rpc",
			})
		}
	}
	return edges, nil
}

func TestTS02_ExternalGraphCustomLinkerAndScopePolicy(t *testing.T) {
	sampleRoot := t.TempDir()
	writeProjectFiles(t, sampleRoot, map[string]string{
		"go.mod": "module example.com/rpcapp\n\ngo 1.25\n",
		"handler/rpc.go": `package handler

func HandleCreateOrder(orderID string) string {
	return "ok:" + orderID
}
`,
		"ignored/legacy.go": `package ignored

func LegacyExcludedHandler() string {
	return "legacy"
}
`,
		"api/order.proto": "rpc CreateOrderRPC(OrderReq) returns (OrderResp);\n",
	})

	// Custom ScopePolicy excludes ignored/** and injects the non-Go .proto IDL file.
	excludeIgnored := spi.ExcludePatternsPolicy("ignored/**")
	injectProtoPolicy := spi.ScopePolicyFunc(func(scope spi.BuildScope) spi.BuildScope {
		protoRel := "api/order.proto"
		protoAbs := filepath.Join(scope.Root, filepath.FromSlash(protoRel))
		if raw, err := os.ReadFile(protoAbs); err == nil {
			sum := sha256.Sum256(raw)
			scope.Files = append(scope.Files, spi.ScopedFile{
				Path:     protoRel,
				AbsPath:  protoAbs,
				Language: "proto",
				Package:  "orders",
				Layer:    model.LayerProduction,
				SHA256:   hex.EncodeToString(sum[:]),
			})
		}
		return scope
	})

	linker := &syntheticRPCLinker{}
	st := openMigratedSQLite(t, "ts02_custom.db")
	builder, err := graph.NewBuilder(
		graph.WithStore(st.Graph()),
		graph.WithScopeExtractor(goscope.NewExtractor()),
		graph.WithFrontend(gofe.NewFrontend()),
		graph.WithFrontend(&protoRPCFrontend{}),
		graph.WithScopePolicy(excludeIgnored),
		graph.WithScopePolicy(injectProtoPolicy),
		graph.WithCrossLangLinker(linker),
	)
	if err != nil {
		t.Fatalf("graph.NewBuilder: %v", err)
	}
	defer func() { _ = builder.Close() }()

	ctx := context.Background()
	report, _, err := builder.BuildCold(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if linker.invoked.Load() == 0 {
		t.Fatal("expected custom CrossLangLinker to be invoked")
	}
	if report.CrossLangEdges != 1 {
		t.Fatalf("CrossLangEdges = %d, want 1", report.CrossLangEdges)
	}

	querier := graph.NewQuerier(st.Graph())

	// Excluded file symbols must not be indexed.
	excludedSyms, err := querier.LocateExact(ctx, "LegacyExcludedHandler", 10)
	if err != nil {
		t.Fatalf("LocateExact(LegacyExcludedHandler): %v", err)
	}
	if len(excludedSyms) != 0 {
		t.Fatalf("expected 0 matches for excluded file symbol, got %+v", excludedSyms)
	}

	handlerSym := mustLocateSingleSymbol(t, ctx, querier, "HandleCreateOrder")
	rpcSym := mustLocateSingleSymbol(t, ctx, querier, "CreateOrderRPC")

	// Verify Querier.EdgesFrom returns the synthetic RPC edge with TierStaticFlow.
	edges, err := querier.EdgesFrom(ctx, handlerSym.SymbolID, model.EdgeRPCCalls)
	if err != nil {
		t.Fatalf("EdgesFrom: %v", err)
	}
	if len(edges) != 1 || edges[0].DstPK != rpcSym.SymPK || edges[0].Provenance != spi.TierStaticFlow {
		t.Fatalf("unexpected EdgesFrom(EdgeRPCCalls): %+v", edges)
	}

	// Verify Querier.Flow traverses the custom linker edge and preserves ProvenanceTier.
	flow, err := querier.Flow(ctx, handlerSym.SymbolID, rpcSym.SymbolID, 4)
	if err != nil {
		t.Fatalf("Flow: %v", err)
	}
	if !flow.Found || flow.Depth != 1 || len(flow.Edges) != 1 {
		t.Fatalf("unexpected Flow result: %+v", flow)
	}
	if flow.Edges[0].KindID != model.EdgeRPCCalls || flow.Edges[0].Provenance != spi.TierStaticFlow {
		t.Fatalf("unexpected Flow edge provenance/kind: %+v", flow.Edges[0])
	}

	// Verify Querier.Impact surfaces the handler as an impacted cross-language caller.
	impact, err := querier.Impact(ctx, rpcSym.SymbolID, 3)
	if err != nil {
		t.Fatalf("Impact: %v", err)
	}
	if impact.TotalImpacted != 1 || impact.Impacted[0].Symbol.SymbolID != handlerSym.SymbolID {
		t.Fatalf("unexpected Impact.Impacted: %+v", impact.Impacted)
	}
	if impact.Impacted[0].Provenance != spi.TierStaticFlow || impact.Impacted[0].EdgeKind != model.EdgeRPCCalls {
		t.Fatalf("unexpected Impact provenance/kind: %+v", impact.Impacted[0])
	}
	if len(impact.CrossLangCallers) != 1 || impact.CrossLangCallers[0].Symbol.SymbolID != handlerSym.SymbolID {
		t.Fatalf("unexpected CrossLangCallers: %+v", impact.CrossLangCallers)
	}
}

// ---------------------------------------------------------------------------
// TS-03: Custom Vector Chunker, Embedder, Hybrid Search & ProjectDelta Drift
// ---------------------------------------------------------------------------

type domainDecoratingChunker struct {
	base  *vector.DefaultGraphChunker
	calls atomic.Int32
}

var _ spi.Chunker = (*domainDecoratingChunker)(nil)

func (c *domainDecoratingChunker) ChunkSymbol(ctx context.Context, in spi.ChunkInput) ([]model.VectorChunk, error) {
	c.calls.Add(1)
	chunks, err := c.base.ChunkSymbol(ctx, in)
	if err != nil {
		return nil, err
	}
	for i := range chunks {
		chunks[i].Title = "[domain:billing] " + chunks[i].Title
		chunks[i].ContextPrefix = "[domain:billing] " + chunks[i].ContextPrefix
		chunks[i].BodyText = chunks[i].ContextPrefix + "\n" + in.SourceBody
	}
	return chunks, nil
}

type deterministicKeywordEmbedder struct {
	dims       int
	batchCalls atomic.Int32
	embedCalls atomic.Int32
}

var _ spi.Embedder = (*deterministicKeywordEmbedder)(nil)

func (*deterministicKeywordEmbedder) ModelName() string { return "custom-billing-embedder-v1" }
func (e *deterministicKeywordEmbedder) Dims() int       { return e.dims }

func (e *deterministicKeywordEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.embedCalls.Add(1)
	return e.encode(text), nil
}

func (e *deterministicKeywordEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	e.batchCalls.Add(1)
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = e.encode(text)
	}
	return out, nil
}

func (e *deterministicKeywordEmbedder) encode(text string) []float32 {
	vec := make([]float32, e.dims)
	lower := strings.ToLower(text)
	keywords := []string{
		"calculateinvoicetax", "tax", "invoice",
		"applyseasonaldiscount", "discount", "seasonal",
		"archiveledgerentry", "ledger", "archive",
		"main",
	}
	for idx, kw := range keywords {
		if idx < e.dims && strings.Contains(lower, kw) {
			vec[idx] += 4.0
		}
	}
	// Deterministic base signal so every non-empty text has unit norm.
	vec[e.dims-1] = 0.25
	var sumSq float64
	for _, x := range vec {
		sumSq += float64(x) * float64(x)
	}
	norm := float32(math.Sqrt(sumSq))
	if norm > 0 {
		for i := range vec {
			vec[i] /= norm
		}
	}
	return vec
}

func TestTS03_ExternalVectorCustomChunkerAndEmbedder(t *testing.T) {
	// Verify recommended Ollama model constants exported by pkg/vector.
	if vector.DefaultOllamaModel != "qwen3-embedding:0.6b" {
		t.Fatalf("DefaultOllamaModel = %q, want qwen3-embedding:0.6b", vector.DefaultOllamaModel)
	}
	if vector.RecommendedHighPrecisionModel != "qwen3-embedding:4b" {
		t.Fatalf("RecommendedHighPrecisionModel = %q, want qwen3-embedding:4b", vector.RecommendedHighPrecisionModel)
	}
	if vector.RecommendedHighPrecisionDim != 512 {
		t.Fatalf("RecommendedHighPrecisionDim = %d, want 512", vector.RecommendedHighPrecisionDim)
	}

	sampleRoot := t.TempDir()
	writeProjectFiles(t, sampleRoot, map[string]string{
		"go.mod": "module example.com/billingapp\n\ngo 1.25\n",
		"main.go": `package main

import "example.com/billingapp/billing"

func main() {
	_ = billing.CalculateInvoiceTax(1000)
	_ = billing.ApplySeasonalDiscount(500)
}
`,
		"billing/invoice.go": `package billing

func CalculateInvoiceTax(amount int) int {
	return amount * 10 / 100
}
`,
		"billing/discount.go": `package billing

func ApplySeasonalDiscount(price int) int {
	return price - 50
}
`,
		"ledger/ledger.go": `package ledger

func ArchiveLedgerEntry(entryID string) string {
	return "archived:" + entryID
}
`,
	})

	st := openMigratedSQLite(t, "ts03_vector.db")
	gb, err := graph.NewBuilder(
		graph.WithStore(st.Graph()),
		graph.WithScopeExtractor(goscope.NewExtractor()),
		graph.WithFrontend(gofe.NewFrontend()),
	)
	if err != nil {
		t.Fatalf("graph.NewBuilder: %v", err)
	}
	defer func() { _ = gb.Close() }()

	ctx := context.Background()
	rep1, _, err := gb.BuildCold(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	querier := graph.NewQuerier(st.Graph())
	taxSym := mustLocateSingleSymbol(t, ctx, querier, "CalculateInvoiceTax")
	ledgerSym := mustLocateSingleSymbol(t, ctx, querier, "ArchiveLedgerEntry")

	chunker := &domainDecoratingChunker{base: vector.NewDefaultGraphChunker()}
	embedder := &deterministicKeywordEmbedder{dims: 32}

	vb, err := vector.NewBuilder(
		vector.WithGraphReader(st.Graph()),
		vector.WithVectorStore(st.Vector()),
		vector.WithChunker(chunker),
		vector.WithEmbedder(embedder),
		vector.WithSanitizer(sanitizer.Default()),
	)
	if err != nil {
		t.Fatalf("vector.NewBuilder: %v", err)
	}

	projRep, err := vb.ProjectFromGraph(ctx, rep1.ViewGen)
	if err != nil {
		t.Fatalf("ProjectFromGraph: %v", err)
	}
	if chunker.calls.Load() == 0 || embedder.batchCalls.Load() == 0 {
		t.Fatalf("expected custom chunker & embedder calls > 0, got chunker=%d embedBatch=%d",
			chunker.calls.Load(), embedder.batchCalls.Load())
	}
	if projRep.SymbolsProcessed == 0 || projRep.ChunksWritten == 0 || projRep.LinksWritten == 0 {
		t.Fatalf("unexpected ProjectReport: %+v", projRep)
	}

	// Verify chunk_symbol_links exist and carry custom chunker decoration.
	linked, err := st.Vector().GetLinkedChunksForSymbol(taxSym.SymbolID, nil, 10)
	if err != nil || len(linked) != 1 {
		t.Fatalf("GetLinkedChunksForSymbol(%s) = (%+v, %v); want 1", taxSym.SymbolID, linked, err)
	}
	if !strings.HasPrefix(linked[0].Chunk.Title, "[domain:billing] ") {
		t.Fatalf("expected decorated title, got %q", linked[0].Chunk.Title)
	}

	// Verify FTS5 search works over projected chunks.
	ftsHits, err := st.Vector().SearchVectorChunksFTS("CalculateInvoiceTax", spi.VectorChunkSearchFilter{Limit: 5})
	if err != nil || len(ftsHits) == 0 {
		t.Fatalf("SearchVectorChunksFTS = (%+v, %v); want non-empty", ftsHits, err)
	}

	// Verify INT8 quantized slabs exist.
	slabs, err := st.Vector().ListVectorChunkSlabs()
	if err != nil || len(slabs) == 0 {
		t.Fatalf("ListVectorChunkSlabs = (len=%d, err=%v); want >0", len(slabs), err)
	}
	for _, sl := range slabs {
		if sl.Dims != 32 || len(sl.VecInt8) != 32 || sl.VecScale <= 0 {
			t.Fatalf("unexpected INT8 slab quantization: %+v", sl)
		}
	}

	// Verify SearchHybrid ranks CalculateInvoiceTax #1.
	hits, err := vb.SearchHybrid(ctx, "CalculateInvoiceTax", vector.SearchOptions{TopK: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchHybrid = (%+v, %v); want hits", hits, err)
	}
	wantTaxChunkID := "code:" + taxSym.SymbolID
	if hits[0].Chunk.ChunkID != wantTaxChunkID {
		t.Fatalf("SearchHybrid top hit = %q, want %q (all=%+v)", hits[0].Chunk.ChunkID, wantTaxChunkID, hits)
	}

	// Seed human_verified decision chunks linked to CalculateInvoiceTax and ArchiveLedgerEntry.
	taxVec := embedder.encode("Tax rounding invariant for CalculateInvoiceTax")
	ledgerVec := embedder.encode("Ledger retention invariant for ArchiveLedgerEntry")
	if err := st.Vector().InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID:        "dec:tax-rounding",
			SourceKind:     "decision",
			Language:       "go",
			Title:          "Tax rounding rule",
			BodyText:       "CalculateInvoiceTax truncates fractional cents.",
			Verified:       true,
			AuthorType:     string(sanitizer.TrustHumanVerified),
			RationaleSlot:  "constraint",
			SourcePath:     "billing/invoice.go",
			LinkedCodeHash: "old-tax-hash-v1",
			DriftStatus:    "fresh",
			EmbedModel:     embedder.ModelName(),
			Dims:           32,
			VecF32:         taxVec,
			CreatedAt:      1700000000,
		},
		{
			ChunkID:        "dec:ledger-retention",
			SourceKind:     "decision",
			Language:       "go",
			Title:          "Ledger retention rule",
			BodyText:       "ArchiveLedgerEntry writes immutable archive records.",
			Verified:       true,
			AuthorType:     string(sanitizer.TrustHumanVerified),
			RationaleSlot:  "constraint",
			SourcePath:     "ledger/ledger.go",
			LinkedCodeHash: "old-ledger-hash-v1",
			DriftStatus:    "fresh",
			EmbedModel:     embedder.ModelName(),
			Dims:           32,
			VecF32:         ledgerVec,
			CreatedAt:      1700000000,
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks(human_verified): %v", err)
	}
	if err := st.Vector().InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "dec:tax-rounding", SymbolID: taxSym.SymbolID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
		{ChunkID: "dec:ledger-retention", SymbolID: ledgerSym.SymbolID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks(human_verified): %v", err)
	}

	// Step 1 of ProjectDelta: update billing/invoice.go (1/4 = 25% <= 40% churn) -> marks dec:tax-rounding suspect_drift without deleting it.
	writeProjectFiles(t, sampleRoot, map[string]string{
		"billing/invoice.go": `package billing

func CalculateInvoiceTax(amount int) int {
	return amount * 12 / 100
}
`,
	})
	_, deltaUpdate, err := gb.SyncIncremental(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("SyncIncremental(update invoice): %v", err)
	}
	if deltaUpdate.IsCold {
		t.Fatalf("expected incremental GraphDelta for invoice update, got %+v", deltaUpdate)
	}

	deltaRep1, err := vb.ProjectDelta(ctx, deltaUpdate, spi.DocDelta{}, spi.GitDelta{})
	if err != nil {
		t.Fatalf("ProjectDelta(update): %v", err)
	}
	if deltaRep1.DriftMarked != 1 {
		t.Fatalf("DriftMarked = %d, want 1", deltaRep1.DriftMarked)
	}
	taxDecision, err := st.Vector().GetVectorChunksByIDs([]string{"dec:tax-rounding"})
	if err != nil || len(taxDecision) != 1 {
		t.Fatalf("expected dec:tax-rounding preserved, got (%+v, %v)", taxDecision, err)
	}
	if taxDecision[0].DriftStatus != "suspect_drift" || !taxDecision[0].Verified {
		t.Fatalf("expected dec:tax-rounding suspect_drift & verified=true, got %+v", taxDecision[0])
	}

	// Step 2 of ProjectDelta: delete ArchiveLedgerEntry from ledger/ledger.go -> marks dec:ledger-retention orphaned_drift and purges dangling links.
	writeProjectFiles(t, sampleRoot, map[string]string{
		"ledger/ledger.go": `package ledger

func CurrentLedgerVersion() int {
	return 2
}
`,
	})
	_, deltaDelete, err := gb.SyncIncremental(ctx, sampleRoot)
	if err != nil {
		t.Fatalf("SyncIncremental(delete symbol): %v", err)
	}
	if deltaDelete.IsCold || !slices.Contains(deltaDelete.DeletedSymbolIDs, ledgerSym.SymbolID) {
		t.Fatalf("expected incremental GraphDelta with DeletedSymbolIDs containing %s, got %+v", ledgerSym.SymbolID, deltaDelete)
	}

	deltaRep2, err := vb.ProjectDelta(ctx, deltaDelete, spi.DocDelta{}, spi.GitDelta{})
	if err != nil {
		t.Fatalf("ProjectDelta(delete): %v", err)
	}
	if deltaRep2.OrphansMarked != 1 {
		t.Fatalf("OrphansMarked = %d, want 1", deltaRep2.OrphansMarked)
	}
	if deltaRep2.LinksPurged < 1 {
		t.Fatalf("LinksPurged = %d, want >= 1", deltaRep2.LinksPurged)
	}

	ledgerDecision, err := st.Vector().GetVectorChunksByIDs([]string{"dec:ledger-retention"})
	if err != nil || len(ledgerDecision) != 1 {
		t.Fatalf("expected dec:ledger-retention preserved after symbol deletion, got (%+v, %v)", ledgerDecision, err)
	}
	if ledgerDecision[0].DriftStatus != "orphaned_drift" {
		t.Fatalf("expected dec:ledger-retention DriftStatus=orphaned_drift, got %q", ledgerDecision[0].DriftStatus)
	}

	danglingLinks, err := st.Vector().GetLinkedChunksForSymbol(ledgerSym.SymbolID, nil, 10)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol(deleted): %v", err)
	}
	if len(danglingLinks) != 0 {
		t.Fatalf("expected dangling chunk_symbol_links purged for %s, got %+v", ledgerSym.SymbolID, danglingLinks)
	}
}

// ---------------------------------------------------------------------------
// TS-04: Store Backend Parity (SQLite vs In-Memory)
// ---------------------------------------------------------------------------

func TestTS04_StoreBackendParity_SQLiteVsMemory(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		storetest.RunContractSuite(t, func(t *testing.T) storetest.StoreBundle {
			t.Helper()
			st, err := sqlite.Open(filepath.Join(t.TempDir(), "parity.db"))
			if err != nil {
				t.Fatalf("sqlite.Open: %v", err)
			}
			if err := st.Migrate(); err != nil {
				_ = st.Close()
				t.Fatalf("st.Migrate: %v", err)
			}
			return storetest.StoreBundle{
				Graph:      st.Graph(),
				Vector:     st.Vector(),
				Governance: st.Governance(),
				Ontology:   st.Ontology(),
				Close:      st.Close,
			}
		})
	})

	t.Run("Memory", func(t *testing.T) {
		storetest.RunContractSuite(t, func(t *testing.T) storetest.StoreBundle {
			t.Helper()
			st := memory.New()
			return storetest.StoreBundle{
				Graph:      st.Graph(),
				Vector:     st.Vector(),
				Governance: st.Governance(),
				Ontology:   st.Ontology(),
				Close:      st.Close,
			}
		})
	})
}

// ---------------------------------------------------------------------------
// TS-05: Multi-Language CKS Engine + Extension Quarantine + Governance Approval
// ---------------------------------------------------------------------------

type externalMultiLangEnricher struct {
	enrichCalls atomic.Int32
	closeCalls  atomic.Int32
	receipt     ext.ProposalReceipt
}

func (*externalMultiLangEnricher) Manifest() ext.ExtensionManifest {
	return ext.ExtensionManifest{
		Name:         "sdk-multilang-enricher",
		Version:      "1.0.0",
		Protocol:     ext.ProtocolCKSEXT1,
		Capabilities: []ext.Capability{ext.CapReadGraph, ext.CapReadVector, ext.CapProposeOnly},
	}
}

func (e *externalMultiLangEnricher) Close() error {
	e.closeCalls.Add(1)
	return nil
}

func (e *externalMultiLangEnricher) Enrich(ctx context.Context, view ext.ReadOnlyKnowledgeView, sink ext.ProposalSink) error {
	e.enrichCalls.Add(1)
	st, err := view.GetStatus(ctx)
	if err != nil {
		return err
	}
	if st.Symbols == 0 {
		return os.ErrInvalid
	}
	hits, err := view.LocateSymbols(ctx, "HandleGoCheckout", 5)
	if err != nil || len(hits) == 0 {
		return os.ErrNotExist
	}

	rec, err := sink.Submit(ctx, "sdk-multilang-enricher", ext.KnowledgeProposal{
		ProposalType:      "decision",
		ActiveInRetrieval: true, // quarantine sink must force false
		Decision: &ext.ProposedDecision{
			DecisionID:    "ts05-ext-dec-001",
			Title:         "Checkout token validation policy",
			BodyText:      "HandleGoCheckout must verify tokens before committing state.",
			RationaleSlot: "constraint",
			SymbolIDs:     []string{hits[0].Symbol.SymbolID},
		},
	})
	if err != nil {
		return err
	}
	e.receipt = rec
	return nil
}

func TestTS05_ExternalMultiLangCKSAndExtensionQuarantine(t *testing.T) {
	ctx := context.Background()
	sampleRoot := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(sampleRoot); err == nil {
		sampleRoot = resolved
	}

	writeProjectFiles(t, sampleRoot, map[string]string{
		"go.mod": "module example.com/multilangapp\n\ngo 1.25\n",
		"cmd/server/main.go": `package main

func HandleGoCheckout(token string) bool {
	return token != ""
}

func main() {
	_ = HandleGoCheckout("tok")
}
`,
		"tsconfig.json": `{
  "compilerOptions": {
    "target": "ES2020",
    "allowJs": true
  },
  "include": ["web/**/*"]
}
`,
		"web/auth.ts": `export function verifyTokenTS(token: string): boolean {
  return token.length > 0;
}
`,
		"web/format.js": `export function formatReceiptJS(id) {
  return "rcpt:" + id;
}
`,
		"pyproject.toml": `[project]
name = "multilang-py"
version = "0.1.0"
`,
		"py/worker.py": `def process_job_py(job_id: str) -> str:
    return "done:" + job_id
`,
		"Cargo.toml": `[package]
name = "multilang_rs"
version = "0.1.0"
edition = "2021"
`,
		"src/lib.rs": `pub fn compute_hash_rs(x: i32) -> i32 {
    x + 7
}
`,
	})

	enricher := &externalMultiLangEnricher{}
	dbPath := filepath.Join(t.TempDir(), "ts05_multilang.db")
	eng, err := cks.Open(ctx, cks.Config{
		Mode:            cks.ModeHybrid,
		DBPath:          dbPath,
		EmbedderBackend: "hash",
		EmbedDim:        64,
		Extensions:      []ext.Extension{enricher},
	})
	if err != nil {
		t.Fatalf("cks.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res, err := eng.Build(ctx, cks.BuildOptions{SrcRoot: sampleRoot})
	if err != nil {
		t.Fatalf("eng.Build: %v", err)
	}
	if res.ViewGen <= 0 || res.GraphReport == nil || res.GraphReport.Symbols == 0 ||
		res.VectorReport == nil || res.VectorReport.ChunksWritten == 0 {
		t.Fatalf("unexpected BuildResult: %+v", res)
	}

	// Verify symbols from Go, TypeScript, JavaScript, Python, and Rust are indexed in Graph + Vector.
	expectedLangSyms := []struct {
		name string
		lang string
	}{
		{name: "HandleGoCheckout", lang: "go"},
		{name: "verifyTokenTS", lang: "ts"},
		{name: "formatReceiptJS", lang: "js"},
		{name: "process_job_py", lang: "py"},
		{name: "compute_hash_rs", lang: "rs"},
	}
	for _, want := range expectedLangSyms {
		loc, err := eng.Locate(ctx, cks.LocateRequest{
			Query: want.name,
			Mode:  cks.LocateExact,
			Limit: 10,
		})
		if err != nil {
			t.Fatalf("eng.Locate(%q): %v", want.name, err)
		}
		var matched *model.Symbol
		for i := range loc.Symbols {
			if loc.Symbols[i].Language == want.lang && loc.Symbols[i].SimpleName == want.name {
				matched = &loc.Symbols[i]
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected %s symbol %q in GraphStore, got %+v", want.lang, want.name, loc.Symbols)
		}
		linked, err := eng.VectorStore().GetLinkedChunksForSymbol(matched.SymbolID, nil, 5)
		if err != nil || len(linked) == 0 {
			t.Fatalf("expected vector chunk linked to %s symbol %q (%s), got len=%d err=%v",
				want.lang, want.name, matched.SymbolID, len(linked), err)
		}
	}

	// Verify PostBuildEnricher executed and proposal was quarantined (ActiveInRetrieval=false).
	if enricher.enrichCalls.Load() != 1 {
		t.Fatalf("enrichCalls = %d, want 1", enricher.enrichCalls.Load())
	}
	if enricher.receipt.Status != "pending" || enricher.receipt.ActiveInRetrieval {
		t.Fatalf("expected quarantined pending receipt with ActiveInRetrieval=false, got %+v", enricher.receipt)
	}
	pending, err := eng.GovernanceStore().ListPendingDecisions("pending", 20)
	if err != nil {
		t.Fatalf("ListPendingDecisions: %v", err)
	}
	if len(pending) != 1 || pending[0].DecisionID != "ts05-ext-dec-001" {
		t.Fatalf("expected 1 pending decision ts05-ext-dec-001, got %+v", pending)
	}
	semBefore, err := eng.SearchSemantic(ctx, "verify tokens before committing", vector.SearchOptions{TopK: 10})
	if err != nil {
		t.Fatalf("SearchSemantic before approval: %v", err)
	}
	for _, h := range semBefore {
		if h.Chunk.ChunkID == "decision:ts05-ext-dec-001" {
			t.Fatalf("quarantined extension decision leaked into active SearchSemantic before approval: %+v", h.Chunk)
		}
	}

	// Approve quarantined proposal via pkg/governance.Manager into human_verified + valid audit chain.
	mgr, err := governance.NewManager(
		eng.GovernanceStore(),
		eng.GraphStore(),
		eng.VectorStore(),
		governance.Options{
			Embedder: vector.NewLocalHashEmbedder(64),
		},
	)
	if err != nil {
		t.Fatalf("governance.NewManager: %v", err)
	}
	approved, err := mgr.Approve(ctx, "ts05-ext-dec-001", "sdk-reviewer", "verified polyglot invariant")
	if err != nil {
		t.Fatalf("mgr.Approve: %v", err)
	}
	if !approved.Verified || approved.AuthorType != string(sanitizer.TrustHumanVerified) || approved.ChunkID != "decision:ts05-ext-dec-001" {
		t.Fatalf("unexpected approved VectorChunk: %+v", approved)
	}
	if err := mgr.VerifyAuditChain(); err != nil {
		t.Fatalf("mgr.VerifyAuditChain: %v", err)
	}

	verifiedHits, err := eng.VectorStore().SearchVectorChunksFTS("verify tokens before committing", spi.VectorChunkSearchFilter{
		VerifiedOnly: true,
		Limit:        10,
	})
	if err != nil || len(verifiedHits) == 0 {
		t.Fatalf("expected approved human_verified chunk in SearchVectorChunksFTS, got len=%d err=%v", len(verifiedHits), err)
	}
	foundApproved := false
	for _, h := range verifiedHits {
		if h.ChunkID == "decision:ts05-ext-dec-001" {
			foundApproved = true
			break
		}
	}
	if !foundApproved {
		t.Fatalf("approved chunk decision:ts05-ext-dec-001 missing from verified FTS hits: %+v", verifiedHits)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if enricher.closeCalls.Load() != 1 {
		t.Fatalf("enricher.closeCalls = %d, want 1", enricher.closeCalls.Load())
	}
}

// ---------------------------------------------------------------------------
// TS-17: SDK Locate applies verified ontology expansion like `cks mcp`
// ---------------------------------------------------------------------------

func TestTS17_SDKOntologyAutoExpansion(t *testing.T) {
	const (
		ontologySectionHeader = "CKX1 section=ontology fields=concept_id,term,relation,target,evidence"
		queryKO               = "정산 원장 멱등 기록은 어디서 처리해"
		queryEN               = "idempotent settlement ledger"
		queryProposed         = "미검증 결제 재시도"
	)
	backends := []struct {
		name   string
		config func(t *testing.T) func(exp cks.OntologyExpansion) cks.Config
	}{
		{name: "sqlite", config: func(t *testing.T) func(cks.OntologyExpansion) cks.Config {
			dbPath := filepath.Join(t.TempDir(), "ts17_ontology.db")
			return func(exp cks.OntologyExpansion) cks.Config {
				return cks.Config{Mode: cks.ModeHybrid, DBPath: dbPath, EmbedderBackend: "hash", EmbedDim: 64, OntologyExpansion: exp}
			}
		}},
		{name: "memory", config: func(t *testing.T) func(cks.OntologyExpansion) cks.Config {
			mem := memory.New()
			return func(exp cks.OntologyExpansion) cks.Config {
				return cks.Config{
					Mode: cks.ModeHybrid, GraphStore: mem.Graph(), VectorStore: mem.Vector(),
					GovernanceStore: mem.Governance(), OntologyStore: mem.Ontology(),
					EmbedderBackend: "hash", EmbedDim: 64, OntologyExpansion: exp,
				}
			}
		}},
	}

	for _, bk := range backends {
		t.Run(bk.name, func(t *testing.T) {
			ctx := context.Background()
			srcRoot := t.TempDir()
			writeProjectFiles(t, srcRoot, map[string]string{
				"go.mod": "module example.com/paysvc\n\ngo 1.25\n",
				"pay.go": `package paysvc

// HandlePayment accepts a payment request.
func HandlePayment(id string) error {
	if err := ValidateCard(id); err != nil {
		return err
	}
	return SettleLedger(id)
}

// ValidateCard validates the card token.
func ValidateCard(id string) error {
	return nil
}

// SettleLedger writes the settlement entry exactly once.
func SettleLedger(id string) error {
	return nil
}
`,
			})
			config := bk.config(t)
			open := func(exp cks.OntologyExpansion) *cks.Engine {
				eng, err := cks.Open(ctx, config(exp))
				if err != nil {
					t.Fatalf("cks.Open(%q): %v", exp, err)
				}
				t.Cleanup(func() { _ = eng.Close() })
				return eng
			}
			auto, off := open(cks.OntologyExpansionAuto), open(cks.OntologyExpansionOff)
			if _, err := auto.Build(ctx, cks.BuildOptions{SrcRoot: srcRoot}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			exact, err := auto.Locate(ctx, cks.LocateRequest{Query: "SettleLedger", Mode: cks.LocateExact})
			if err != nil || len(exact.Symbols) == 0 {
				t.Fatalf("LocateExact(SettleLedger): symbols=%d err=%v", len(exact.Symbols), err)
			}
			anchored := exact.Symbols[0].SymbolID

			// Without domain ontology data the SDK output is byte-identical to expansion off.
			for _, q := range []string{queryKO, queryEN, "payment"} {
				got, err := auto.Locate(ctx, cks.LocateRequest{Query: q})
				if err != nil {
					t.Fatalf("Locate(%q): %v", q, err)
				}
				want, err := off.Locate(ctx, cks.LocateRequest{Query: q})
				if err != nil {
					t.Fatalf("Locate off(%q): %v", q, err)
				}
				if got.CKX1 != want.CKX1 || len(got.OntologyHits) != 0 || len(got.Symbols) != len(want.Symbols) {
					t.Fatalf("empty ontology changed Locate(%q):\ngot:\n%s\nwant:\n%s", q, got.CKX1, want.CKX1)
				}
			}

			packPath := filepath.Join(t.TempDir(), "pay-domain.yaml")
			pack := `pack_id: pay-settlement
version: "1.0.0"
concepts:
  - id: idempotent-settlement
    name: Idempotent Settlement
    kind: rule
    status: verified
    terms:
      - lang: ko
        value: 정산 원장 멱등 기록
        preferred: true
      - lang: en
        value: idempotent settlement ledger
        preferred: true
  - id: unreviewed-retry
    name: Unreviewed Retry
    kind: process
    status: proposed
    terms:
      - lang: ko
        value: 미검증 결제 재시도
        preferred: true
assertions:
  - id: as-settle-impl
    concept_id: idempotent-settlement
    symbol_id: ` + anchored + `
    predicate: IMPLEMENTED_BY
    confidence: 0.97
    evidence: SettleLedger writes the settlement entry exactly once
    status: verified
  - id: as-retry-proposed
    concept_id: unreviewed-retry
    symbol_id: ` + anchored + `
    predicate: IMPLEMENTED_BY
    confidence: 0.9
    status: proposed
`
			if err := os.WriteFile(packPath, []byte(pack), 0o600); err != nil {
				t.Fatalf("write pack: %v", err)
			}
			if _, err := auto.LoadOntologyPackWithOptions(ctx, packPath, ontology.PackLoadOptions{TrustPack: true}); err != nil {
				t.Fatalf("LoadOntologyPackWithOptions: %v", err)
			}

			for _, tc := range []struct {
				query    string
				wantTerm string
			}{
				{query: queryKO, wantTerm: "ko:정산 원장 멱등 기록"},
				{query: queryEN, wantTerm: "en:idempotent settlement ledger"},
			} {
				res, err := auto.Locate(ctx, cks.LocateRequest{Query: tc.query})
				if err != nil {
					t.Fatalf("Locate(%q): %v", tc.query, err)
				}
				if len(res.Symbols) == 0 || res.Symbols[0].SymbolID != anchored {
					t.Fatalf("Locate(%q) Hit@1 want %q, got %+v", tc.query, anchored, res.Symbols)
				}
				if len(res.OntologyHits) == 0 {
					t.Fatalf("Locate(%q): expected OntologyHits", tc.query)
				}
				h := res.OntologyHits[0]
				if h.ConceptID != "idempotent-settlement" || h.Relation != "IMPLEMENTED_BY" || h.Target != anchored || h.Term != tc.wantTerm {
					t.Fatalf("Locate(%q) OntologyHits[0] = %+v", tc.query, h)
				}
				if !strings.Contains(res.CKX1, ontologySectionHeader) || !strings.Contains(res.CKX1, "idempotent-settlement\t") {
					t.Fatalf("Locate(%q) CKX1 lacks the ontology section:\n%s", tc.query, res.CKX1)
				}
			}

			// The Korean-only query has no lexical match, so expansion off finds nothing.
			base, err := off.Locate(ctx, cks.LocateRequest{Query: queryKO})
			if err != nil {
				t.Fatalf("Locate off(%q): %v", queryKO, err)
			}
			if len(base.Symbols) > 0 && base.Symbols[0].SymbolID == anchored {
				t.Fatalf("expansion-off engine already ranks %q first; the test does not exercise expansion", anchored)
			}
			if len(base.OntologyHits) != 0 || strings.Contains(base.CKX1, ontologySectionHeader) {
				t.Fatalf("expansion-off engine emitted ontology output:\n%s", base.CKX1)
			}

			// A proposed-only assertion never boosts or surfaces.
			proposed, err := auto.Locate(ctx, cks.LocateRequest{Query: queryProposed})
			if err != nil {
				t.Fatalf("Locate(%q): %v", queryProposed, err)
			}
			if len(proposed.OntologyHits) != 0 || strings.Contains(proposed.CKX1, ontologySectionHeader) {
				t.Fatalf("proposed assertion surfaced: %+v", proposed.OntologyHits)
			}
		})
	}
}
