package viewerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

type seededViewerFixture struct {
	graph      spi.GraphReader
	vector     spi.VectorReader
	ontology   spi.OntologyStore
	governance spi.GovernanceStore
	embedder   spi.QueryEmbedder
	sqliteDB   *sqlite.Store
	symA       string
	symB       string
	symC       string
	chunk1     string
	chunk2     string
	quarChunk  string
}

func seedSQLiteFixture(t *testing.T) seededViewerFixture {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "knowledge.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	srcCode := "package engine\n\nfunc HandleOrder(id string) error {\n\treturn validateOrder(id)\n}\n\nfunc validateOrder(id string) error {\n\treturn nil\n}\n"
	if err := st.InsertFileBlobs([]model.FileBlob{{
		FileID:    1,
		ViewGen:   vg,
		FilePath:  "pkg/engine/order.go",
		Language:  "go",
		Layer:     model.LayerProduction,
		SHA256:    "abc",
		ByteLen:   len(srcCode),
		LineCount: 9,
		Content:   []byte(srcCode),
	}}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	symA := "go:mod:pkg/engine/order.go#HandleOrder"
	symB := "go:mod:pkg/engine/order.go#validateOrder"
	symC := "go:mod:pkg/engine/order.go#OrderSpec"

	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK: 101, ViewGen: vg, SymbolID: symA, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "HandleOrder", SimpleName: "HandleOrder", QualifiedName: "pkg/engine.HandleOrder",
			FileID: 1, FilePath: "pkg/engine/order.go", StartLine: 3, EndLine: 5,
			Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			InDegree: 0, OutDegree: 1, Authority: 0.9, Hub: 0.8, IsReachable: true,
			Signature: "func HandleOrder(id string) error", DocSummary: "HandleOrder processes orders.",
		},
		{
			SymPK: 102, ViewGen: vg, SymbolID: symB, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "validateOrder", SimpleName: "validateOrder", QualifiedName: "pkg/engine.validateOrder",
			FileID: 1, FilePath: "pkg/engine/order.go", StartLine: 7, EndLine: 9,
			Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			InDegree: 1, OutDegree: 0, Authority: 0.6, Hub: 0.4, IsReachable: true,
			Signature: "func validateOrder(id string) error", DocSummary: "validateOrder validates input.",
		},
		{
			SymPK: 103, ViewGen: vg, SymbolID: symC, Language: "go", Kind: "type", LangKind: "Struct",
			Name: "OrderSpec", SimpleName: "OrderSpec", QualifiedName: "pkg/engine.OrderSpec",
			FileID: 1, FilePath: "pkg/engine/order.go", StartLine: 1, EndLine: 2,
			Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			InDegree: 1, OutDegree: 0, Authority: 0.5, Hub: 0.2, IsReachable: true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	if err := st.InsertEdges([]model.Edge{
		{ViewGen: vg, SrcPK: 101, DstPK: 102, KindID: model.EdgeCalls, Line: 4, Count: 1, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: 101, DstPK: 103, KindID: model.EdgeUsesType, Line: 3, Count: 1, Provenance: model.TierCompilerVerified},
	}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	emb := vector.NewLocalHashEmbedder(64)
	ctx := context.Background()
	v1, _ := emb.Embed(ctx, "HandleOrder processes incoming orders and delegates validation")
	v2, _ := emb.Embed(ctx, "validateOrder checks order identifiers and invariants")
	v3, _ := emb.Embed(ctx, "OrderSpec defines order schema fields")
	vQ, _ := emb.Embed(ctx, "quarantined secret leak chunk")
	q1, s1 := vector.QuantizeINT8(v1)
	q2, s2 := vector.QuantizeINT8(v2)
	q3, s3 := vector.QuantizeINT8(v3)
	qQ, sQ := vector.QuantizeINT8(vQ)

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID: "chunk-order-handle", SourceKind: "code", Language: "go", Title: "HandleOrder",
			BodyText: "func HandleOrder processes incoming orders", Verified: true, EmbedModel: emb.ModelName(), Dims: 64,
			VecF32: v1, VecInt8: q1, VecScale: s1, SourcePath: "pkg/engine/order.go", DriftStatus: "fresh", AuthorType: "deterministic", ValidFrom: 1,
		},
		{
			ChunkID: "chunk-order-validate", SourceKind: "code", Language: "go", Title: "validateOrder",
			BodyText: "func validateOrder checks order invariants", Verified: true, EmbedModel: emb.ModelName(), Dims: 64,
			VecF32: v2, VecInt8: q2, VecScale: s2, SourcePath: "pkg/engine/order.go", DriftStatus: "suspect_drift", AuthorType: "deterministic", ValidFrom: 1,
		},
		{
			ChunkID: "chunk-order-spec", SourceKind: "doc", Language: "markdown", Title: "OrderSpec",
			BodyText: "OrderSpec architecture specification document", Verified: true, EmbedModel: emb.ModelName(), Dims: 64,
			VecF32: v3, VecInt8: q3, VecScale: s3, SourcePath: "docs/order.md", DriftStatus: "fresh", AuthorType: "deterministic", ValidFrom: 1,
		},
		{
			ChunkID: "chunk-quarantined", SourceKind: "decision", Language: "en", Title: "Quarantined",
			BodyText: "HandleOrder quarantined untrusted payload", Verified: false, EmbedModel: emb.ModelName(), Dims: 64,
			VecF32: vQ, VecInt8: qQ, VecScale: sQ, SourcePath: "docs/untrusted.md", DriftStatus: "quarantined_untrusted", AuthorType: "quarantined_untrusted", ValidFrom: 1,
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := st.RebuildVectorChunksFTS(); err != nil {
		t.Fatalf("RebuildVectorChunksFTS: %v", err)
	}

	if err := st.UpsertConcept(spi.OntologyConcept{
		ConceptID: "order-settlement", Name: "Order Settlement", Kind: "process",
		Description: "Validates and settles an order", PackID: "domain", PackVersion: "1.0.0", Status: "verified",
	}); err != nil {
		t.Fatalf("UpsertConcept: %v", err)
	}
	if err := st.UpsertTerm(spi.OntologyTerm{
		TermID: "term-order-en", ConceptID: "order-settlement", Lang: "en", Value: "Order Settlement", Preferred: true,
	}); err != nil {
		t.Fatalf("UpsertTerm: %v", err)
	}
	if err := st.UpsertRequirement(spi.OntologyRequirement{
		RequirementID: "REQ-01", PackID: "domain", Title: "Validate Order ID",
		Statement: "Every order must be validated before settlement.", Status: "verified", ConceptIDsJSON: `["order-settlement"]`,
	}); err != nil {
		t.Fatalf("UpsertRequirement: %v", err)
	}
	if err := st.UpsertEvidenceSpan(spi.OntologyEvidenceSpan{
		EvidenceID: "ev-1", Kind: "code", Path: "pkg/engine/order.go", StartLine: 7, EndLine: 9, SymbolID: symB,
	}); err != nil {
		t.Fatalf("UpsertEvidenceSpan: %v", err)
	}
	if err := st.UpsertAssertion(spi.OntologyAssertion{
		AssertionID: "assert-1", ConceptID: "order-settlement", SymbolID: symB, Predicate: "IMPLEMENTED_BY",
		Confidence: 0.95, Provenance: "human_verified", EvidenceID: "ev-1", Status: "verified", DriftStatus: "suspect_drift",
	}); err != nil {
		t.Fatalf("UpsertAssertion: %v", err)
	}

	if err := st.ProposeDecision(spi.GovernanceProposal{
		DecisionID: "dec-001", Title: "Adopt strict order validation", BodyText: "Require non-empty ID",
		RationaleSlot: "constraint", Proposer: "architect", ContentSHA256: "sha-1", CreatedAt: 1000,
	}); err != nil {
		t.Fatalf("ProposeDecision: %v", err)
	}
	if err := st.ProposeDecision(spi.GovernanceProposal{
		DecisionID: "dec-002", Title: "Legacy order fallback", BodyText: "Approved fallback rule",
		RationaleSlot: "goal", Proposer: "architect", ContentSHA256: "sha-2", CreatedAt: 1001,
	}); err != nil {
		t.Fatalf("ProposeDecision 2: %v", err)
	}
	if err := st.ApprovePendingDecision("dec-002", "reviewer1", "looks good", 1002); err != nil {
		t.Fatalf("ApprovePendingDecision: %v", err)
	}

	ro, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	return seededViewerFixture{
		graph:      ro.Graph(),
		vector:     ro.Vector(),
		ontology:   ro.Ontology(),
		governance: ro.Governance(),
		embedder:   emb,
		sqliteDB:   st,
		symA:       symA,
		symB:       symB,
		symC:       symC,
		chunk1:     "chunk-order-handle",
		chunk2:     "chunk-order-validate",
		quarChunk:  "chunk-quarantined",
	}
}

func doViewerReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Host = "127.0.0.1:8080"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestViewerAPI_V2EndpointsAndLegacyAliases(t *testing.T) {
	fix := seedSQLiteFixture(t)
	srv, err := New(Config{
		Graph:         fix.graph,
		Vector:        fix.vector,
		Ontology:      fix.ontology,
		Governance:    fix.governance,
		QueryEmbedder: fix.embedder,
		DBLabel:       "/Users/secret-owner/repo/knowledge.db",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// 1. Manifest
	rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/manifest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var manifest map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatal(err)
	}
	if int(manifest["nodes"].(float64)) != 3 || int(manifest["edges"].(float64)) != 2 {
		t.Fatalf("unexpected manifest counts: %+v", manifest)
	}
	if int(manifest["concepts"].(float64)) != 1 || int(manifest["assertions"].(float64)) != 1 {
		t.Fatalf("unexpected manifest ontology counts: %+v", manifest)
	}
	if strings.Contains(rec.Body.String(), "/Users/secret-owner") {
		t.Fatalf("manifest leaked host path: %s", rec.Body.String())
	}

	// 2. Graph nodes (GET filters + POST ids)
	recNodes := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/nodes?top=pagerank&exclude=type&limit=10", nil)
	if recNodes.Code != http.StatusOK {
		t.Fatalf("nodes status = %d", recNodes.Code)
	}
	var nodesResp struct {
		Nodes []graphNodeDTO `json:"nodes"`
		Total int            `json:"total"`
	}
	if err := json.Unmarshal(recNodes.Body.Bytes(), &nodesResp); err != nil {
		t.Fatal(err)
	}
	if nodesResp.Total != 2 || nodesResp.Nodes[0].ID != fix.symA {
		t.Fatalf("unexpected top/exclude nodes response: %+v", nodesResp)
	}

	recNodesPost := doViewerReq(t, srv, http.MethodPost, "/api/v2/graph/nodes", map[string]any{"ids": []string{fix.symB}})
	if recNodesPost.Code != http.StatusOK || !strings.Contains(recNodesPost.Body.String(), fix.symB) {
		t.Fatalf("POST /api/v2/graph/nodes failed: %d %s", recNodesPost.Code, recNodesPost.Body.String())
	}

	// 3. Edges & Counts
	recEdges := doViewerReq(t, srv, http.MethodPost, "/api/v2/graph/edges", map[string]any{"node_ids": []string{fix.symA}})
	if recEdges.Code != http.StatusOK || !strings.Contains(recEdges.Body.String(), "calls") {
		t.Fatalf("POST /api/v2/graph/edges failed: %d %s", recEdges.Code, recEdges.Body.String())
	}
	recCounts := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/edges/counts", nil)
	if recCounts.Code != http.StatusOK || !strings.Contains(recCounts.Body.String(), `"calls":1`) {
		t.Fatalf("GET /api/v2/graph/edges/counts failed: %d %s", recCounts.Code, recCounts.Body.String())
	}

	// 4. Impact & Flow & Blob
	recImpact := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/impact?seed_qname=pkg/engine.validateOrder&depth=2", nil)
	if recImpact.Code != http.StatusOK || !strings.Contains(recImpact.Body.String(), "HandleOrder") {
		t.Fatalf("GET /api/v2/graph/impact failed: %d %s", recImpact.Code, recImpact.Body.String())
	}
	recFlow := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/flow?seed=pkg/engine.HandleOrder&depth=2", nil)
	if recFlow.Code != http.StatusOK || !strings.Contains(recFlow.Body.String(), "validateOrder") {
		t.Fatalf("GET /api/v2/graph/flow failed: %d %s", recFlow.Code, recFlow.Body.String())
	}
	recBlob := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/blob/"+url.PathEscape(fix.symA), nil)
	if recBlob.Code != http.StatusOK || !strings.Contains(recBlob.Body.String(), "func HandleOrder") {
		t.Fatalf("GET /api/v2/graph/blob failed: %d %s", recBlob.Code, recBlob.Body.String())
	}
	recBlobQ := doViewerReq(t, srv, http.MethodGet, "/api/blob?id="+url.QueryEscape(fix.symA), nil)
	if recBlobQ.Code != http.StatusOK || !strings.Contains(recBlobQ.Body.String(), "func HandleOrder") {
		t.Fatalf("GET /api/blob?id= failed: %d %s", recBlobQ.Code, recBlobQ.Body.String())
	}

	// 5. Atlas PCA Projection + Caching
	recAtlas := doViewerReq(t, srv, http.MethodGet, "/api/v2/vector/atlas-projection", nil)
	if recAtlas.Code != http.StatusOK {
		t.Fatalf("atlas-projection status = %d %s", recAtlas.Code, recAtlas.Body.String())
	}
	var atlas struct {
		N             int              `json:"n"`
		Dims          int              `json:"dims"`
		XYZ           []float64        `json:"xyz"`
		EVR           []float64        `json:"evr"`
		ClusterLabels []string         `json:"cluster_labels"`
		AxisPoles     []axisPole       `json:"axis_poles"`
		Meta          []atlasMetaTuple `json:"meta"`
	}
	if err := json.Unmarshal(recAtlas.Body.Bytes(), &atlas); err != nil {
		t.Fatal(err)
	}
	// Quarantined chunk must be excluded (3 valid chunks, not 4).
	if atlas.N != 3 || len(atlas.XYZ) != 9 || atlas.Dims != 64 {
		t.Fatalf("unexpected atlas projection: n=%d xyz=%d dims=%d", atlas.N, len(atlas.XYZ), atlas.Dims)
	}
	for i, v := range atlas.XYZ {
		if v < -1.0001 || v > 1.0001 {
			t.Fatalf("xyz[%d] = %v out of [-1, 1]", i, v)
		}
	}
	if len(atlas.AxisPoles) != 3 || len(atlas.ClusterLabels) == 0 {
		t.Fatalf("missing axis poles or cluster labels: %+v", atlas)
	}
	for _, m := range atlas.Meta {
		if m[0] == fix.quarChunk {
			t.Fatalf("quarantined chunk leaked into atlas projection!")
		}
	}
	// Second call hits cache with identical output.
	recAtlas2 := doViewerReq(t, srv, http.MethodGet, "/api/v2/vector/atlas-projection", nil)
	if recAtlas2.Body.String() != recAtlas.Body.String() {
		t.Fatalf("expected deterministic cached PCA output")
	}

	// 6. Vector search (hybrid with QueryEmbedder) + Similarity matrix
	recSearch := doViewerReq(t, srv, http.MethodGet, "/api/v2/vector/search?q=HandleOrder&k=5", nil)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("vector search failed: %d %s", recSearch.Code, recSearch.Body.String())
	}
	var searchResp struct {
		Hits     []vectorSearchHitDTO `json:"hits"`
		QueryXYZ []float64            `json:"query_xyz"`
		Sim      [][]*float64         `json:"sim"`
		Metadata map[string]any       `json:"metadata"`
	}
	if err := json.Unmarshal(recSearch.Body.Bytes(), &searchResp); err != nil {
		t.Fatal(err)
	}
	if len(searchResp.Hits) == 0 || len(searchResp.QueryXYZ) != 3 || len(searchResp.Sim) != len(searchResp.Hits) {
		t.Fatalf("unexpected hybrid search response: %+v", searchResp)
	}
	for _, h := range searchResp.Hits {
		if h.ChunkID == fix.quarChunk {
			t.Fatalf("quarantined chunk leaked into vector search!")
		}
	}

	recSim := doViewerReq(t, srv, http.MethodGet, "/api/v2/vector/similarity-matrix?ids="+fix.chunk1+","+fix.chunk2+","+fix.quarChunk, nil)
	if recSim.Code != http.StatusOK {
		t.Fatalf("similarity-matrix failed: %d", recSim.Code)
	}
	var simResp struct {
		IDs []string     `json:"ids"`
		Sim [][]*float64 `json:"sim"`
	}
	if err := json.Unmarshal(recSim.Body.Bytes(), &simResp); err != nil {
		t.Fatal(err)
	}
	if len(simResp.IDs) != 2 || len(simResp.Sim) != 2 {
		t.Fatalf("expected 2 non-quarantined IDs in similarity matrix, got %+v", simResp)
	}

	// 7. Ontology endpoints
	for _, path := range []string{
		"/api/v2/ontology/concepts",
		"/api/v2/ontology/requirements",
		"/api/v2/ontology/assertions",
		"/api/v2/ontology/drift",
	} {
		recOnt := doViewerReq(t, srv, http.MethodGet, path, nil)
		if recOnt.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, recOnt.Code, recOnt.Body.String())
		}
	}
	recDrift := doViewerReq(t, srv, http.MethodGet, "/api/v2/ontology/drift", nil)
	if !strings.Contains(recDrift.Body.String(), "assert-1") || !strings.Contains(recDrift.Body.String(), "ev-1") {
		t.Fatalf("drift endpoint missing drifted assertion or evidence span: %s", recDrift.Body.String())
	}

	// 8. Governance endpoints
	recPend := doViewerReq(t, srv, http.MethodGet, "/api/v2/governance/pending", nil)
	if recPend.Code != http.StatusOK || !strings.Contains(recPend.Body.String(), "dec-001") {
		t.Fatalf("governance pending failed: %d %s", recPend.Code, recPend.Body.String())
	}
	recAudit := doViewerReq(t, srv, http.MethodGet, "/api/v2/governance/audit-log", nil)
	if recAudit.Code != http.StatusOK || !strings.Contains(recAudit.Body.String(), `"chain_valid":true`) {
		t.Fatalf("governance audit-log failed: %d %s", recAudit.Code, recAudit.Body.String())
	}

	// 9. Legacy aliases
	for _, legacyPath := range []string{
		"/api/manifest",
		"/api/hierarchy",
		"/api/nodes",
		"/api/nodes/top?metric=pagerank",
		"/api/edges/counts",
		"/api/search?q=HandleOrder",
		"/api/impact?seed_qname=pkg/engine.validateOrder",
		"/api/nodes/ambiguous",
		"/api/tickets",
		"/api/evidence?intent=order",
		"/data/points.json",
		"/config",
		"/query?q=HandleOrder",
	} {
		r := doViewerReq(t, srv, http.MethodGet, legacyPath, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("legacy GET %s = %d %s", legacyPath, r.Code, r.Body.String())
		}
	}
}

func TestViewerAPI_FTSFallbackWithoutEmbedderAndMemoryStore(t *testing.T) {
	mem := memory.New()
	defer func() { _ = mem.Close() }()

	vg, err := mem.BeginViewGen(0, "c1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.InsertSymbols([]model.Symbol{{
		SymPK: 1, ViewGen: vg, SymbolID: "go:m:f.go#Alpha", Language: "go", Kind: "callable",
		Name: "Alpha", SimpleName: "Alpha", QualifiedName: "m.Alpha", Layer: model.LayerProduction,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := mem.PublishViewGen(vg); err != nil {
		t.Fatal(err)
	}
	if err := mem.InsertVectorChunks([]model.VectorChunk{{
		ChunkID: "c-alpha", SourceKind: "code", Language: "go", Title: "Alpha",
		BodyText: "Alpha payment handler", Verified: true, DriftStatus: "fresh", AuthorType: "deterministic", ValidFrom: 1,
	}}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		Graph:         mem.Graph(),
		Vector:        mem.Vector(),
		Ontology:      mem.Ontology(),
		Governance:    mem.Governance(),
		QueryEmbedder: nil, // No embedder: must degrade cleanly to FTS/BM25
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/vector/search?q=Alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("FTS fallback failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Hits     []vectorSearchHitDTO `json:"hits"`
		QueryXYZ []float64            `json:"query_xyz"`
		Metadata map[string]any       `json:"metadata"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Hits) != 1 || resp.QueryXYZ != nil || resp.Metadata["mode"] != "fts" {
		t.Fatalf("unexpected FTS fallback response: %+v", resp)
	}
}

type failingGraphReader struct {
	spi.GraphReader
	err error
}

func (f failingGraphReader) ActiveViewGen() (int64, error) {
	return 0, f.err
}

func TestViewerAPI_SanitizesInternalErrors_TS25(t *testing.T) {
	rawErr := errors.New("SQLITE_CORRUPT: database /Users/alice/private/knowledge.db: no such table: internal_secret")
	srv, err := New(Config{
		Graph: failingGraphReader{err: rawErr},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/manifest", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, leaked := range []string{"/Users/alice", "SQLITE_CORRUPT", "no such table", "internal_secret"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("error response leaked internal diagnostic %q in %s", leaked, body)
		}
	}
}

type tamperedGovStore struct {
	spi.GovernanceStore
}

func (t tamperedGovStore) VerifyAuditChain() error {
	return errors.New("governance: audit chain broken at audit_id 1")
}

func TestViewerAPI_AuditChainTamperReported(t *testing.T) {
	fix := seedSQLiteFixture(t)
	srv, err := New(Config{Governance: tamperedGovStore{GovernanceStore: fix.governance}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/governance/audit-log", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit-log status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"chain_valid":false`) {
		t.Fatalf("expected chain_valid=false on tampered audit log, got %s", rec.Body.String())
	}
}
