package facade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

func TestClampIntArg_Table(t *testing.T) {
	cases := []struct {
		name               string
		val                float64
		def, min, max, out int
	}{
		{name: "normal in range", val: 4, def: 3, min: 1, max: 8, out: 4},
		{name: "zero at min 0", val: 0, def: 0, min: 0, max: 500, out: 0},
		{name: "negative below min", val: -5, def: 3, min: 1, max: 8, out: 1},
		{name: "huge positive 1e30", val: 1e30, def: 3, min: 1, max: 8, out: 8},
		{name: "huge negative -1e30", val: -1e30, def: 3, min: 1, max: 8, out: 1},
		{name: "float64 MaxInt64 boundary", val: float64(math.MaxInt64), def: 0, min: 0, max: 500, out: 500},
		{name: "float64 MinInt64 boundary", val: float64(math.MinInt64), def: 0, min: 0, max: 500, out: 0},
		{name: "NaN falls back to default", val: math.NaN(), def: 3, min: 1, max: 8, out: 3},
		{name: "+Inf falls back to default", val: math.Inf(1), def: 3, min: 1, max: 8, out: 3},
		{name: "-Inf falls back to default", val: math.Inf(-1), def: 3, min: 1, max: 8, out: 3},
		{name: "fractional below 1 clamps to min", val: 0.5, def: 3, min: 1, max: 8, out: 1},
		{name: "maxVal MaxInt with MaxInt64 float", val: float64(math.MaxInt64), def: 0, min: 0, max: math.MaxInt, out: math.MaxInt},
		{name: "maxVal MaxInt with huge float", val: 1e30, def: 0, min: 0, max: math.MaxInt, out: math.MaxInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := clampIntArg(tc.val, tc.def, tc.min, tc.max)
			if got != tc.out {
				t.Fatalf("clampIntArg(%v, %d, %d, %d) = %d, want %d", tc.val, tc.def, tc.min, tc.max, got, tc.out)
			}
		})
	}
}

func TestClampNonNegInt64Arg_Table(t *testing.T) {
	cases := []struct {
		name string
		val  float64
		want int64
	}{
		{name: "zero", val: 0, want: 0},
		{name: "negative", val: -5, want: 0},
		{name: "normal unix", val: 1700000000, want: 1700000000},
		{name: "NaN", val: math.NaN(), want: 0},
		{name: "+Inf", val: math.Inf(1), want: 0},
		{name: "-Inf", val: math.Inf(-1), want: 0},
		{name: "1e30", val: 1e30, want: math.MaxInt64},
		{name: "-1e30", val: -1e30, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampNonNegInt64Arg(tc.val); got != tc.want {
				t.Fatalf("clampNonNegInt64Arg(%v) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}
}

func FuzzClampIntArg(f *testing.F) {
	seeds := []float64{
		0, 1, -1, -5, 0.5, 3.7, 8, 500, 64000, 100000,
		1e9, 1e30, -1e30, 1e308, -1e308,
		math.NaN(), math.Inf(1), math.Inf(-1),
		float64(math.MaxInt), float64(math.MinInt),
	}
	for _, s := range seeds {
		f.Add(s, 3, 1, 8)
		f.Add(s, 0, 0, 500)
		f.Add(s, 0, 0, 100000)
		f.Add(s, 2800, 1, 64000)
	}
	f.Fuzz(func(t *testing.T, val float64, defVal, minVal, maxVal int) {
		if minVal > maxVal {
			minVal, maxVal = maxVal, minVal
		}
		got := clampIntArg(val, defVal, minVal, maxVal)
		if got < minVal || got > maxVal {
			t.Fatalf("clampIntArg(%v, %d, %d, %d) = %d outside [%d, %d]", val, defVal, minVal, maxVal, got, minVal, maxVal)
		}
	})
}

func buildAllToolsBoundsServer(t *testing.T) *server.MCPServer {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "bounds-facade", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	fTarget := identity.FileID(vg, "pkg/svc.go")
	targetSrc := "package svc\nfunc Core() {}\n"
	blobs := []model.FileBlob{
		{FileID: fTarget, ViewGen: vg, FilePath: "pkg/svc.go", Language: "go", Layer: model.LayerProduction, Content: []byte(targetSrc)},
	}
	postings := make(map[[3]byte][]uint32)
	addTri := func(docID uint32, src string) {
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
	addTri(0, targetSrc)

	idTarget := "go:example.com/svc:Core"
	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idTarget), ViewGen: vg, SymbolID: idTarget, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Core", SimpleName: "Core", QualifiedName: "svc.Core", FileID: fTarget,
			StartLine: 2, EndLine: 2, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
	}
	var edges []model.Edge
	for i := 0; i < 12; i++ {
		p := filepath.ToSlash(filepath.Join("pkg", "h"+strconv.Itoa(i)+".go"))
		fid := identity.FileID(vg, p)
		cSrc := "package svc\nfunc Handle" + strconv.Itoa(i) + "() { Core() }\n"
		blobs = append(blobs, model.FileBlob{
			FileID: fid, ViewGen: vg, FilePath: p, Language: "go", Layer: model.LayerProduction, Content: []byte(cSrc),
		})
		addTri(uint32(i+1), cSrc)
		cid := "go:example.com/svc:Handle" + strconv.Itoa(i)
		syms = append(syms, model.Symbol{
			SymPK: identity.SymPK(cid), ViewGen: vg, SymbolID: cid, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Handle" + strconv.Itoa(i), SimpleName: "Handle" + strconv.Itoa(i), QualifiedName: "svc.Handle" + strconv.Itoa(i),
			FileID: fid, StartLine: 2, EndLine: 2, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		})
		edges = append(edges, model.Edge{
			ViewGen: vg, SrcPK: identity.SymPK(cid), DstPK: identity.SymPK(idTarget), KindID: model.EdgeCalls, Line: 2, Provenance: model.TierCompilerVerified,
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

	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(64))
	if err := br.IndexChunk(ctx, model.VectorChunk{
		ChunkID: "adr:core-safe", SourceKind: "adr", Language: "markdown", Title: "Core Safety",
		BodyText: "Core must always validate callers", SourcePath: "docs/adr.md", Verified: true, ValidFrom: 1000, RecordedAt: 1000, AuthorType: "human_verified", DriftStatus: "fresh",
	}, []model.ChunkSymbolLink{
		{SymbolID: idTarget, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("IndexChunk: %v", err)
	}

	pack, err := ontology.ParsePackYAML([]byte(`
pack_id: bounds-onto
version: "1.0.0"
concepts:
  - id: core-op
    name: Core Operation
    kind: process
    status: verified
    terms:
      - lang: en
        value: core operation
        preferred: true
assertions:
  - id: as-core
    concept_id: core-op
    symbol_id: go:example.com/svc:Core
    predicate: IMPLEMENTED_BY
    confidence: 0.99
    provenance: human_verified
    evidence: core handler
    status: verified
`))
	if err != nil {
		t.Fatalf("ParsePackYAML: %v", err)
	}
	if _, err := ontology.MergePack(st.Ontology(), pack); err != nil {
		t.Fatalf("MergePack: %v", err)
	}

	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		t.Fatalf("NewGovernanceEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-bounds-test", "2.0.0")
	Register(srv, eng, Options{})
	RegisterCompatV1Tools(srv, eng, Options{})
	RegisterOntologyTools(srv, st.Ontology(), Options{})
	RegisterGovernanceTools(srv, gov)
	return srv
}

func invokeToolWithCtx(t *testing.T, ctx context.Context, srv *server.MCPServer, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	st := srv.GetTool(name)
	if st == nil {
		t.Fatalf("tool %q not registered", name)
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := st.Handler(ctx, req)
	if err != nil {
		t.Fatalf("tool %q returned protocol error: %v", name, err)
	}
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("tool %q returned empty result", name)
	}
	return res
}

func TestFacade_ImpactAndNumericBoundaryInputs_NoPanics(t *testing.T) {
	srv := buildAllToolsBoundsServer(t)

	impactCases := []struct {
		name     string
		args     map[string]any
		wantMode string
		minRels  int
		maxRels  int
	}{
		{
			name:     "limit 1e30 offset 1",
			args:     map[string]any{"target": "svc.Core", "depth": 1, "limit": 1e30, "offset": 1},
			wantMode: "d1",
			minRels:  11,
			maxRels:  11,
		},
		{
			name:     "limit MaxInt offset 1",
			args:     map[string]any{"target": "svc.Core", "depth": 1, "limit": math.MaxInt, "offset": 1},
			wantMode: "d1",
			minRels:  11,
			maxRels:  11,
		},
		{
			name:     "limit MaxInt offset MaxInt",
			args:     map[string]any{"target": "svc.Core", "depth": 1, "limit": math.MaxInt, "offset": math.MaxInt},
			wantMode: "d1",
			minRels:  0,
			maxRels:  0,
		},
		{
			name:     "depth 1e9 clamps to d8",
			args:     map[string]any{"target": "svc.Core", "depth": 1e9},
			wantMode: "d8",
			minRels:  12,
			maxRels:  12,
		},
		{
			name:     "depth -5 clamps to d1",
			args:     map[string]any{"target": "svc.Core", "depth": -5},
			wantMode: "d1",
			minRels:  12,
			maxRels:  12,
		},
		{
			name:     "budget 1e30 clamps to 64000",
			args:     map[string]any{"target": "svc.Core", "depth": 2, "budget": 1e30},
			wantMode: "d2",
			minRels:  12,
			maxRels:  12,
		},
		{
			name:     "NaN and Inf numeric args fallback safely",
			args:     map[string]any{"target": "svc.Core", "depth": math.NaN(), "offset": math.Inf(-1), "limit": math.Inf(1), "budget": math.NaN()},
			wantMode: "d3",
			minRels:  12,
			maxRels:  12,
		},
		{
			name:     "string encoded NaN and 1e30",
			args:     map[string]any{"target": "svc.Core", "depth": "1e9", "offset": "-5", "limit": "1e30", "budget": "Inf"},
			wantMode: "d8",
			minRels:  12,
			maxRels:  12,
		},
	}

	for _, tc := range impactCases {
		t.Run(tc.name, func(t *testing.T) {
			res := invokeToolWithCtx(t, context.Background(), srv, ToolImpact, tc.args)
			if res.IsError {
				t.Fatalf("unexpected error result: %+v", res.Content)
			}
			txt := res.Content[0].(mcp.TextContent).Text
			doc, err := wire.Decode(txt)
			if err != nil {
				t.Fatalf("wire.Decode: %v", err)
			}
			if doc.Header.Mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", doc.Header.Mode, tc.wantMode)
			}
			if doc.Header.BudgetTokens > maxBudgetTokens {
				t.Fatalf("budget %d > %d", doc.Header.BudgetTokens, maxBudgetTokens)
			}
			relCount := 0
			for _, sec := range doc.Sections {
				if sec.Name == "relations" {
					relCount = len(sec.Rows)
				}
			}
			if relCount < tc.minRels || relCount > tc.maxRels {
				t.Fatalf("relations count = %d, want [%d, %d]", relCount, tc.minRels, tc.maxRels)
			}
		})
	}

	// Verify exact normal-range pagination output parity is preserved (offset=4, limit=4).
	pageRes := invokeToolWithCtx(t, context.Background(), srv, ToolImpact, map[string]any{
		"target": "svc.Core", "depth": 1, "offset": 4, "limit": 4,
	})
	if pageRes.IsError {
		t.Fatalf("normal pagination failed: %+v", pageRes.Content)
	}
	pageDoc, err := wire.Decode(pageRes.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode(page): %v", err)
	}
	if pageDoc.Header.Extra["offset"] != "4" || pageDoc.Header.Extra["next_offset"] != "8" || pageDoc.Header.Extra["more"] != "true" {
		t.Fatalf("normal pagination header altered: %+v", pageDoc.Header.Extra)
	}

	// Verify code_locate, code_context, code_flow, code_rationale, compat_v1 under NaN/Inf/1e30/negative inputs.
	nonPanicCalls := []struct {
		tool string
		args map[string]any
	}{
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": 1e30}},
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": -5}},
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": 0}},
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": math.NaN()}},
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": math.Inf(1)}},
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact", "limit": math.Inf(-1)}},
		{ToolContext, map[string]any{"query": "svc.Core", "budget": 1e30}},
		{ToolContext, map[string]any{"query": "svc.Core", "budget": -5}},
		{ToolContext, map[string]any{"query": "svc.Core", "budget": math.NaN()}},
		{ToolContext, map[string]any{"query": "svc.Core", "budget": math.Inf(1)}},
		{ToolFlow, map[string]any{"from": "svc.Handle00", "to": "svc.Core", "depth": 1e9}},
		{ToolFlow, map[string]any{"from": "svc.Handle00", "depth": -5}},
		{ToolFlow, map[string]any{"from": "svc.Handle00", "depth": math.NaN()}},
		{ToolRationale, map[string]any{"target": "svc.Core", "before_unix": 1e30}},
		{ToolRationale, map[string]any{"target": "svc.Core", "before_unix": math.NaN()}},
		{ToolRationale, map[string]any{"target": "svc.Core", "before_unix": math.Inf(-1)}},
		{CompatToolGetForTaskV2, map[string]any{"task": "svc.Core", "max_tokens": 1e30, "before_unix": math.Inf(1)}},
		{CompatToolGetForTaskV2, map[string]any{"task": "svc.Core", "budget": math.NaN(), "before_unix": -1e30}},
		{CompatToolSemanticSearch, map[string]any{"intent": "Core", "k": 1e30, "before_unix": 1e30}},
		{CompatToolSemanticSearch, map[string]any{"intent": "Core", "limit": math.NaN(), "before_unix": math.NaN()}},
		{CompatToolChangeHistory, map[string]any{"target": "svc.Core", "before_unix": 1e30}},
	}
	for _, tc := range nonPanicCalls {
		res := invokeToolWithCtx(t, context.Background(), srv, tc.tool, tc.args)
		if res.IsError {
			t.Fatalf("%s(%+v) returned unexpected error: %+v", tc.tool, tc.args, res.Content)
		}
	}
}

func TestFacade_StringLengthValidation_AndBoundaries(t *testing.T) {
	srv := buildAllToolsBoundsServer(t)

	tooBigQuery := strings.Repeat("a", maxQueryBytes+1)
	tooBigRegex := strings.Repeat("a", maxRegexPatternBytes+1)
	exactMaxQuery := strings.Repeat("a", maxQueryBytes)
	exactMaxRegex := strings.Repeat("a", maxRegexPatternBytes)

	rejectCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"locate huge query", ToolLocate, map[string]any{"query": tooBigQuery}},
		{"locate huge regex kind", ToolLocate, map[string]any{"query": tooBigRegex, "kind": "regex"}},
		{"locate huge regex prefix", ToolLocate, map[string]any{"query": "regex:" + tooBigRegex}},
		{"locate huge auto regex", ToolLocate, map[string]any{"query": "^" + strings.Repeat("a", maxRegexPatternBytes) + "$"}},
		{"locate huge format", ToolLocate, map[string]any{"query": "Core", "format": strings.Repeat("x", maxShortArgBytes+1)}},
		{"context huge query", ToolContext, map[string]any{"query": tooBigQuery}},
		{"context huge regex", ToolContext, map[string]any{"query": tooBigRegex, "mode": "regex"}},
		{"flow huge from", ToolFlow, map[string]any{"from": tooBigQuery}},
		{"flow huge to", ToolFlow, map[string]any{"from": "svc.Handle00", "to": tooBigQuery}},
		{"impact huge target", ToolImpact, map[string]any{"target": tooBigQuery}},
		{"verify_logic huge query", ToolVerifyLogic, map[string]any{"query": tooBigQuery}},
		{"rationale huge target", ToolRationale, map[string]any{"target": tooBigQuery}},
		{"compat get_for_task huge task", CompatToolGetForTaskV2, map[string]any{"task": tooBigQuery}},
		{"compat semantic huge intent", CompatToolSemanticSearch, map[string]any{"intent": tooBigQuery}},
		{"compat change_history huge target", CompatToolChangeHistory, map[string]any{"target": tooBigQuery}},
		{"ontology_lookup huge query", ToolOntologyLookup, map[string]any{"query": tooBigQuery}},
		{"ontology_assertions huge symbol", ToolOntologyAssertions, map[string]any{"symbol_id": tooBigQuery}},
		{"governance record huge title", GovToolRecordDecision, map[string]any{"title": tooBigQuery, "symbol_ids": []string{"go:example.com/svc:Core"}}},
		{"governance record >500 symbol_ids", GovToolRecordDecision, map[string]any{"title": "T", "symbol_ids": strings.Repeat("x,", maxSliceArgItems+1)}},
		{"governance conflict huge proposed", GovToolCheckIntentConflict, map[string]any{"symbol_ids": []string{"go:example.com/svc:Core"}, "proposed_summary": strings.Repeat("p", maxGovernanceBodyBytes+1)}},
		{"governance prepare huge file", GovToolPrepareCommitRationale, map[string]any{"changed_files": []string{tooBigQuery}}},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			res := invokeToolWithCtx(t, context.Background(), srv, tc.tool, tc.args)
			if !res.IsError {
				t.Fatalf("expected IsError=true for %s", tc.name)
			}
			msg := res.Content[0].(mcp.TextContent).Text
			if !strings.Contains(msg, "exceeds maximum") {
				t.Fatalf("expected clear length validation error, got %q", msg)
			}
			if len(msg) > 512 {
				t.Fatalf("validation error message unexpectedly echoed oversized input (len=%d)", len(msg))
			}
		})
	}

	// Exact max boundary inputs (8192-byte non-regex query, 1024-byte regex) must NOT be rejected.
	okBoundaryCalls := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"locate exact 8192 query", ToolLocate, map[string]any{"query": exactMaxQuery, "kind": "exact"}},
		{"locate exact 1024 regex", ToolLocate, map[string]any{"query": exactMaxRegex, "kind": "regex"}},
		{"locate exact 1024 regex prefix", ToolLocate, map[string]any{"query": "regex:" + exactMaxRegex}},
		{"context exact 8192 query", ToolContext, map[string]any{"query": exactMaxQuery, "mode": "exact"}},
	}
	for _, tc := range okBoundaryCalls {
		t.Run(tc.name, func(t *testing.T) {
			res := invokeToolWithCtx(t, context.Background(), srv, tc.tool, tc.args)
			if res.IsError {
				t.Fatalf("boundary valid input rejected: %s -> %+v", tc.name, res.Content)
			}
		})
	}
}

func TestFacade_ContextCancellationAndTimeoutPropagation(t *testing.T) {
	srv := buildAllToolsBoundsServer(t)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	expiredCtx, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expCancel()

	toolCalls := []struct {
		tool string
		args map[string]any
	}{
		{ToolLocate, map[string]any{"query": "Core", "kind": "exact"}},
		{ToolContext, map[string]any{"query": "svc.Core"}},
		{ToolFlow, map[string]any{"from": "svc.Handle00"}},
		{ToolImpact, map[string]any{"target": "svc.Core"}},
		{ToolVerifyLogic, map[string]any{"query": "Core"}},
		{ToolRationale, map[string]any{"target": "svc.Core"}},
		{ToolWorkspace, map[string]any{}},
		{CompatToolGetForTaskV2, map[string]any{"task": "svc.Core"}},
		{CompatToolSemanticSearch, map[string]any{"intent": "Core"}},
		{CompatToolChangeHistory, map[string]any{"target": "svc.Core"}},
		{ToolOntologyLookup, map[string]any{"query": "core operation"}},
		{ToolOntologyAssertions, map[string]any{"symbol_id": "go:example.com/svc:Core"}},
		{GovToolCheckIntentConflict, map[string]any{"symbol_ids": []string{"go:example.com/svc:Core"}, "proposed_summary": "x"}},
		{GovToolPrepareCommitRationale, map[string]any{"symbol_ids": []string{"go:example.com/svc:Core"}}},
	}

	for _, tc := range toolCalls {
		resC := invokeToolWithCtx(t, canceledCtx, srv, tc.tool, tc.args)
		if !resC.IsError {
			t.Fatalf("%s did not return error on canceled context", tc.tool)
		}
		if msg := resC.Content[0].(mcp.TextContent).Text; !strings.Contains(msg, "request canceled") {
			t.Fatalf("%s canceled error = %q, want 'request canceled'", tc.tool, msg)
		}

		resD := invokeToolWithCtx(t, expiredCtx, srv, tc.tool, tc.args)
		if !resD.IsError {
			t.Fatalf("%s did not return error on expired deadline", tc.tool)
		}
		if msg := resD.Content[0].(mcp.TextContent).Text; !strings.Contains(msg, "request timed out") {
			t.Fatalf("%s deadline error = %q, want 'request timed out'", tc.tool, msg)
		}
	}

	// Verify withToolContext preserves tighter caller deadlines and applies default timeout when none set.
	tightCtx, tightCancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer tightCancel()
	gotTight, gotCancel := withToolContext(tightCtx)
	defer gotCancel()
	dlTight, _ := tightCtx.Deadline()
	dlGot, ok := gotTight.Deadline()
	if !ok || !dlGot.Equal(dlTight) {
		t.Fatalf("withToolContext altered caller deadline: got=%v ok=%v want=%v", dlGot, ok, dlTight)
	}

	defCtx, defCancel := withToolContext(context.Background())
	defer defCancel()
	if dl, ok := defCtx.Deadline(); !ok || time.Until(dl) <= 0 {
		t.Fatalf("withToolContext did not attach default deadline when missing: ok=%v dl=%v", ok, dl)
	}

	// Verify JSON format also honors bounded budget/limit.
	jsonRes := invokeToolWithCtx(t, context.Background(), srv, ToolImpact, map[string]any{
		"target": "svc.Core",
		"depth":  1,
		"budget": 1e30,
		"limit":  1e30,
		"format": "json",
	})
	if jsonRes.IsError {
		t.Fatalf("json impact failed: %+v", jsonRes.Content)
	}
	var payload composer.ImpactResult
	if err := json.Unmarshal([]byte(jsonRes.Content[0].(mcp.TextContent).Text), &payload); err != nil {
		t.Fatalf("unmarshal impact json: %v", err)
	}
	if payload.Card.Header.BudgetTokens != maxBudgetTokens {
		t.Fatalf("json impact BudgetTokens = %d, want %d", payload.Card.Header.BudgetTokens, maxBudgetTokens)
	}
}

func TestToolErrorResult_AllowlistErrorMasking_RRB26(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	maskedCases := []struct {
		name      string
		tool      string
		err       error
		forbidden []string
	}{
		{
			name:      "mnt secret db path",
			tool:      ToolLocate,
			err:       errors.New("open /mnt/secret/db.sqlite: no such file or directory"),
			forbidden: []string{"/mnt/secret/db.sqlite", "no such file"},
		},
		{
			name:      "data private key path",
			tool:      ToolContext,
			err:       errors.New("open /data/private/key.pem: permission denied"),
			forbidden: []string{"/data/private/key.pem", "permission denied"},
		},
		{
			name:      "relative secret path",
			tool:      ToolImpact,
			err:       errors.New("read ../secret/foo.go: unexpected EOF"),
			forbidden: []string{"../secret/foo.go", "unexpected EOF"},
		},
		{
			name:      "wrapped internal token in unclassified error",
			tool:      ToolRationale,
			err:       errors.New("store failure: token=sk-proj-secret1234567890 path=/mnt/secret/db.sqlite"),
			forbidden: []string{"sk-proj-secret1234567890", "/mnt/secret/db.sqlite", "store failure"},
		},
	}

	for _, tc := range maskedCases {
		t.Run("masked_"+tc.name, func(t *testing.T) {
			logBuf.Reset()
			res := toolErrorResult(tc.tool, tc.err)
			msg := extractToolErrorText(t, res)
			want := tc.tool + ": internal error"
			if msg != want {
				t.Fatalf("got %q, want %q", msg, want)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(msg, f) {
					t.Fatalf("masked error leaked %q: %q", f, msg)
				}
			}
			logged := logBuf.String()
			if !strings.Contains(logged, "mcp tool internal error") {
				t.Fatalf("expected server-side slog.Error log, got %q", logged)
			}
			if strings.Contains(logged, "sk-proj-secret1234567890") {
				t.Fatalf("server-side log leaked unredacted secret: %q", logged)
			}
		})
	}

	allowCases := []struct {
		name    string
		tool    string
		err     error
		wantSub string
	}{
		{"canceled", ToolLocate, context.Canceled, "request canceled"},
		{"deadline", ToolLocate, context.DeadlineExceeded, "request timed out"},
		{"invalid_input", GovToolRecordDecision, governance.ErrInvalidInput, governance.ErrInvalidInput.Error()},
		{"poisoning", GovToolRecordDecision, governance.ErrPoisoningDetected, governance.ErrPoisoningDetected.Error()},
		{"rate_limit", GovToolRecordDecision, governance.ErrRateLimitExceeded, governance.ErrRateLimitExceeded.Error()},
		{"duplicate", GovToolRecordDecision, governance.ErrDuplicateDecision, governance.ErrDuplicateDecision.Error()},
		{"supersedes", GovToolRecordDecision, governance.ErrInvalidSupersedesTarget, governance.ErrInvalidSupersedesTarget.Error()},
		{"decision_not_found", GovToolRecordDecision, spi.ErrDecisionNotFound, spi.ErrDecisionNotFound.Error()},
		{"invalid_transition", GovToolRecordDecision, spi.ErrInvalidTransition, spi.ErrInvalidTransition.Error()},
		{"verified_ontology_protected", ToolOntologyAssertions, ext.ErrVerifiedOntologyProtected, ext.ErrVerifiedOntologyProtected.Error()},
	}

	for _, tc := range allowCases {
		t.Run("allowed_"+tc.name, func(t *testing.T) {
			res := toolErrorResult(tc.tool, tc.err)
			msg := extractToolErrorText(t, res)
			if !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("allowlisted error = %q, want substring %q", msg, tc.wantSub)
			}
		})
	}
}
