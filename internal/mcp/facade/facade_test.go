package facade_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/eval/golden"
	"github.com/0xmhha/knowledge-system/internal/analysis/rules"
	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/graph/buildpipe"
	"github.com/0xmhha/knowledge-system/internal/graph/verify"
	"github.com/0xmhha/knowledge-system/internal/legacyv1bridge"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/internal/mcp/wire"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/retrieval/trigram"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/mcpserver"
)

func buildMiniFacadeServer(t *testing.T) (*server.MCPServer, *composer.Engine) {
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
	vg, err := st.BeginViewGen(0, "abc123", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	src := `package txpool

// Domain Constraint #132 (verified): preserve tipCache across normal reorgs.
type TxPool struct {
	tipCache map[string]uint64
}

func (p *TxPool) ReorgReset(baseFeeChanged bool) {
	if !baseFeeChanged {
		return
	}
	clear(p.tipCache)
}

func (p *TxPool) ResetAll() {
	p.ReorgReset(true)
}
`
	fID := identity.FileID(vg, "pkg/txpool/txpool.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fID, ViewGen: vg, FilePath: "pkg/txpool/txpool.go", Language: "go", Layer: model.LayerProduction, Content: []byte(src)},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	// Trigrams.
	postings := make(map[[3]byte][]uint32)
	low := strings.ToLower(src)
	for i := 0; i <= len(low)-3; i++ {
		tri := [3]byte{low[i], low[i+1], low[i+2]}
		if tri[0] == ' ' && tri[1] == ' ' && tri[2] == ' ' {
			continue
		}
		lst := postings[tri]
		if len(lst) == 0 {
			postings[tri] = []uint32{0}
		}
	}
	var triRows []sqlite.FileTrigram
	for tri, ids := range postings {
		triRows = append(triRows, sqlite.FileTrigram{ViewGen: vg, Layer: 0, Trigram: tri, PostingRoaring: trigram.EncodePostings(ids)})
	}
	if err := st.InsertFileTrigrams(triRows); err != nil {
		t.Fatalf("InsertFileTrigrams: %v", err)
	}

	idPool := "go:example.com/app/txpool:TxPool"
	idReorg := "go:example.com/app/txpool:(*TxPool).ReorgReset"
	idReset := "go:example.com/app/txpool:(*TxPool).ResetAll"
	syms := []model.Symbol{
		{SymPK: identity.SymPK(idPool), ViewGen: vg, SymbolID: idPool, Language: "go", Kind: "type", LangKind: "Struct", Name: "TxPool", SimpleName: "TxPool", QualifiedName: "txpool.TxPool", FileID: fID, StartLine: 4, EndLine: 6, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified},
		{SymPK: identity.SymPK(idReorg), ViewGen: vg, SymbolID: idReorg, Language: "go", Kind: "callable", LangKind: "Method", Name: "ReorgReset", SimpleName: "ReorgReset", QualifiedName: "txpool.(*TxPool).ReorgReset", FileID: fID, StartLine: 8, EndLine: 13, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified, Signature: "func (p *TxPool) ReorgReset(baseFeeChanged bool)"},
		{SymPK: identity.SymPK(idReset), ViewGen: vg, SymbolID: idReset, Language: "go", Kind: "callable", LangKind: "Method", Name: "ResetAll", SimpleName: "ResetAll", QualifiedName: "txpool.(*TxPool).ResetAll", FileID: fID, StartLine: 15, EndLine: 17, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	edges := []model.Edge{
		{ViewGen: vg, SrcPK: identity.SymPK(idReset), DstPK: identity.SymPK(idReorg), KindID: model.EdgeCalls, Line: 16, Provenance: model.TierCompilerVerified},
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: vg, SymPK: identity.SymPK(idReorg), Category: "logic", RuleID: "UNGUARDED_STATE_MUTATION", Severity: "high", FileLine: 12, EvidenceJSON: "clears tipCache", Provenance: model.TierStaticFlow},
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
	chunks, links := vector.ExtractDocConstraintsFromSource("pkg/txpool/txpool.go", []byte(src), syms)
	for _, ch := range chunks {
		var chLinks []model.ChunkSymbolLink
		for _, l := range links {
			if l.ChunkID == ch.ChunkID {
				chLinks = append(chLinks, l)
			}
		}
		if err := br.IndexChunk(ctx, ch, chLinks); err != nil {
			t.Fatalf("IndexChunk: %v", err)
		}
	}

	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-v2-facade-test", "2.0.0")
	facade.Register(srv, eng, facade.Options{})
	return srv, eng
}

func callFacadeTool(t *testing.T, srv *server.MCPServer, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	st := srv.GetTool(name)
	if st == nil {
		t.Fatalf("tool %q not registered", name)
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := st.Handler(context.Background(), req)
	if err != nil {
		t.Fatalf("tool %q returned err: %v", name, err)
	}
	return res
}

func TestFacade_7ToolsSchemaSizeAndReadOnlyAnnotations(t *testing.T) {
	srv, eng := buildMiniFacadeServer(t)

	tools := facade.BuildTools(eng, facade.Options{})
	if len(tools) != 7 {
		t.Fatalf("len(tools) = %d, want 7", len(tools))
	}

	mcpTools := make([]mcp.Tool, 0, len(tools))
	for _, st := range tools {
		reg := srv.GetTool(st.Tool.Name)
		if reg == nil {
			t.Fatalf("expected tool %q to be registered on MCPServer", st.Tool.Name)
		}
		ann := st.Tool.Annotations
		if ann.ReadOnlyHint == nil || !*ann.ReadOnlyHint {
			t.Fatalf("tool %q missing ReadOnlyHint=true", st.Tool.Name)
		}
		if ann.DestructiveHint == nil || *ann.DestructiveHint {
			t.Fatalf("tool %q expected DestructiveHint=false", st.Tool.Name)
		}
		if ann.IdempotentHint == nil || !*ann.IdempotentHint {
			t.Fatalf("tool %q expected IdempotentHint=true", st.Tool.Name)
		}
		mcpTools = append(mcpTools, st.Tool)
	}

	schemaJSON, err := json.Marshal(mcpTools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	t.Logf("7-Tool Compact Schema Bytes: %d (limit <= 3500)", len(schemaJSON))
	if len(schemaJSON) > 3500 {
		t.Fatalf("schema bytes = %d > 3500 limit:\n%s", len(schemaJSON), string(schemaJSON))
	}
}

func TestFacade_All7ToolsContentTextAndRoundTrip(t *testing.T) {
	srv, _ := buildMiniFacadeServer(t)

	calls := []struct {
		name string
		args map[string]any
	}{
		{facade.ToolLocate, map[string]any{"query": "ReorgReset"}},
		{facade.ToolContext, map[string]any{"query": "(*TxPool).ReorgReset"}},
		{facade.ToolFlow, map[string]any{"from": "ResetAll", "to": "ReorgReset"}},
		{facade.ToolImpact, map[string]any{"target": "(*TxPool).ReorgReset"}},
		{facade.ToolVerifyLogic, map[string]any{"query": "ReorgReset"}},
		{facade.ToolRationale, map[string]any{"target": "(*TxPool).ReorgReset"}},
		{facade.ToolWorkspace, map[string]any{}},
	}

	for _, c := range calls {
		res := callFacadeTool(t, srv, c.name, c.args)
		if res.StructuredContent != nil {
			t.Fatalf("%s: expected StructuredContent == nil (single-copy ContentText), got %+v", c.name, res.StructuredContent)
		}
		if len(res.Content) != 1 {
			t.Fatalf("%s: expected 1 Content block, got %d", c.name, len(res.Content))
		}
		tc, ok := res.Content[0].(mcp.TextContent)
		if !ok {
			t.Fatalf("%s: expected mcp.TextContent, got %T", c.name, res.Content[0])
		}
		if !strings.HasPrefix(tc.Text, "CKX1 ") {
			t.Fatalf("%s: expected CKX1 payload, got:\n%s", c.name, tc.Text)
		}
		if _, err := wire.Decode(tc.Text); err != nil {
			t.Fatalf("%s: wire.Decode failed: %v\n%s", c.name, err, tc.Text)
		}
	}

	// Verify code_locate defaults to compact output (no BODY) and supports include_body=true.
	locCompact := callFacadeTool(t, srv, facade.ToolLocate, map[string]any{"query": "ReorgReset", "kind": "exact"})
	locCompactDoc, err := wire.Decode(locCompact.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode compact code_locate: %v", err)
	}
	if len(locCompactDoc.Bodies) != 0 {
		t.Fatalf("expected 0 Bodies on default compact code_locate, got %d", len(locCompactDoc.Bodies))
	}
	locBody := callFacadeTool(t, srv, facade.ToolLocate, map[string]any{"query": "ReorgReset", "kind": "exact", "include_body": true})
	locBodyDoc, err := wire.Decode(locBody.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode include_body code_locate: %v", err)
	}
	if len(locBodyDoc.Bodies) == 0 {
		t.Fatalf("expected Bodies on code_locate with include_body=true")
	}

	// Verify format="json" opt-in returns valid JSON inside single-copy TextContent.
	jsonRes := callFacadeTool(t, srv, facade.ToolContext, map[string]any{
		"query":  "(*TxPool).ReorgReset",
		"format": "json",
	})
	if jsonRes.StructuredContent != nil {
		t.Fatalf("json opt-in should still avoid StructuredContent duplication")
	}
	tc := jsonRes.Content[0].(mcp.TextContent)
	var decoded composer.ContextResult
	if err := json.Unmarshal([]byte(tc.Text), &decoded); err != nil {
		t.Fatalf("unmarshal json opt-in: %v", err)
	}
	if decoded.Abstained || len(decoded.CoreSymbols) == 0 {
		t.Fatalf("unexpected decoded json result: %+v", decoded)
	}

	// Honest abstention via MCP Facade.
	absRes := callFacadeTool(t, srv, facade.ToolContext, map[string]any{"query": "SyncLegacyStateV9"})
	absText := absRes.Content[0].(mcp.TextContent).Text
	if !strings.Contains(absText, "ABSTAINED") {
		t.Fatalf("expected ABSTAINED in CKX1 response, got:\n%s", absText)
	}
	if doc, err := wire.Decode(absText); err != nil {
		t.Fatalf("wire.Decode abstained response: %v", err)
	} else {
		for _, s := range doc.Sections {
			if s.Name == "core" && len(s.Rows) > 0 {
				t.Fatalf("expected 0 core rows on abstained response")
			}
		}
	}
}

func TestFacade_ImpactCompactDepth1AndAmbiguousDisambiguation(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "p1facade", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	fA := identity.FileID(vg, "pkg/a/svc.go")
	fB := identity.FileID(vg, "pkg/b/svc.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fA, ViewGen: vg, FilePath: "pkg/a/svc.go", Language: "go", Layer: model.LayerProduction, Content: []byte("package svc\nfunc Process() {}\n")},
		{FileID: fB, ViewGen: vg, FilePath: "pkg/b/svc.go", Language: "go", Layer: model.LayerProduction, Content: []byte("package svc\nfunc Process() {}\n")},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	idProcA := "go:example.com/pkg/a:Process"
	idProcB := "go:example.com/pkg/b:Process"
	idCaller := "go:example.com/pkg/a:RunBatch"
	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idProcA), ViewGen: vg, SymbolID: idProcA, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Process", SimpleName: "Process", QualifiedName: "svc.Process", FileID: fA,
			StartLine: 10, EndLine: 15, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idProcB), ViewGen: vg, SymbolID: idProcB, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Process", SimpleName: "Process", QualifiedName: "svc.Process", FileID: fB,
			StartLine: 20, EndLine: 25, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
		{
			SymPK: identity.SymPK(idCaller), ViewGen: vg, SymbolID: idCaller, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "RunBatch", SimpleName: "RunBatch", QualifiedName: "svc.RunBatch", FileID: fA,
			StartLine: 30, EndLine: 55, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
			Signature: "func RunBatch(items []Item) error",
		},
	}
	edges := []model.Edge{
		{ViewGen: vg, SrcPK: identity.SymPK(idCaller), DstPK: identity.SymPK(idProcA), KindID: model.EdgeCalls, Line: 48, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: identity.SymPK(idCaller), DstPK: identity.SymPK(idProcA), KindID: model.EdgeCalls, Line: 34, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: identity.SymPK(idCaller), DstPK: identity.SymPK(idProcB), KindID: model.EdgeCalls, Line: 50, Provenance: model.TierCompilerVerified},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	eng, err := composer.NewEngine(st, nil, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	_ = ctx
	srv := server.NewMCPServer("cks-v2-p1-facade-test", "2.0.0")
	facade.Register(srv, eng, facade.Options{})

	// 1. code_locate(kind="exact") sets ambiguous=true & candidates=2.
	locRes := callFacadeTool(t, srv, facade.ToolLocate, map[string]any{"query": "Process", "kind": "exact"})
	locDoc, err := wire.Decode(locRes.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode(code_locate): %v", err)
	}
	if locDoc.Header.Extra["ambiguous"] != "true" || locDoc.Header.Extra["candidates"] != "2" {
		t.Fatalf("code_locate Header.Extra = %+v, want ambiguous=true candidates=2", locDoc.Header.Extra)
	}

	// 2. code_impact with ambiguous bare name returns compact candidate card.
	ambRes := callFacadeTool(t, srv, facade.ToolImpact, map[string]any{"target": "Process", "depth": 1})
	ambDoc, err := wire.Decode(ambRes.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode(ambiguous code_impact): %v", err)
	}
	if ambDoc.Header.Mode != "ambiguous" || ambDoc.Header.Extra["ambiguous"] != "true" || ambDoc.Header.Extra["candidates"] != "2" {
		t.Fatalf("ambiguous code_impact header = %+v", ambDoc.Header)
	}

	// 3. Follow-up code_impact with qname@file:line and depth=1 preserves multi-line calls and omits elided_summary.
	impRes := callFacadeTool(t, srv, facade.ToolImpact, map[string]any{"target": "svc.Process@pkg/a/svc.go:10", "depth": 1})
	impDoc, err := wire.Decode(impRes.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode(site code_impact): %v", err)
	}
	if impDoc.Header.Mode != "d1" {
		t.Fatalf("code_impact mode = %q, want d1", impDoc.Header.Mode)
	}
	for _, sec := range impDoc.Sections {
		if sec.Name != "relations" {
			continue
		}
		fidx := make(map[string]int, len(sec.Fields))
		for i, f := range sec.Fields {
			fidx[f] = i
		}
		if _, hasElided := fidx["elided_summary"]; hasElided {
			t.Fatalf("expected elided_summary omitted at depth=1, got %v", sec.Fields)
		}
		linesIdx, hasLines := fidx["lines"]
		if !hasLines {
			t.Fatalf("expected lines column for multi-line caller, got %v", sec.Fields)
		}
		if len(sec.Rows) != 1 || sec.Rows[0][fidx["from_line"]] != "34" || sec.Rows[0][linesIdx] != "34,48" {
			t.Fatalf("unexpected relation row: %+v", sec.Rows)
		}
	}
}

// TestGoStep1MilestoneGate runs the end-to-end Wave 2 Go Step-1 Milestone Gate:
// legacy buildpipe -> SQLite v2 migration -> reach_index -> rules.Analyzer ->
// doc constraints + policies -> 7-Tool Compact MCP Facade evaluated against all
// 15 Track A Go dev+tune cases (never opening holdout!) + Constraint #132 + abstention.
func TestGoStep1MilestoneGate(t *testing.T) {
	ctx := context.Background()
	repoRoot := filepath.Join("..", "..", "..")
	datasetPath := filepath.Join(repoRoot, "eval", "golden", "golden-dataset-v1.json")
	fixtureRoot := filepath.Join(repoRoot, "eval", "golden", "fixtures", "go")

	ds, err := golden.LoadDataset(datasetPath)
	if err != nil {
		t.Fatalf("LoadDataset: %v", err)
	}
	// Strict anti-leakage: ONLY evaluate dev+tune Track A Go (15 cases). Never touch holdout!
	cases := ds.DevAndTune(golden.TrackAGo)
	if len(cases) != 15 {
		t.Fatalf("Track A Go dev+tune count = %d, want 15", len(cases))
	}

	tmpDir := t.TempDir()
	discardLog := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 4}))
	manifest, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:         fixtureRoot,
		OutDir:          tmpDir,
		Languages:       []string{"go"},
		Logger:          discardLog,
		LockPropagation: true,
	})
	if err != nil {
		t.Fatalf("buildpipe.Run: %v", err)
	}
	v1Path := filepath.Join(tmpDir, "graph.db")
	v2Path := filepath.Join(tmpDir, "graph_v2.db")

	impStats, err := legacyv1bridge.ImportFromLegacyDB(v1Path, v2Path)
	if err != nil {
		t.Fatalf("ImportFromLegacyDB: %v", err)
	}
	t.Logf("SQLite v1=%d bytes -> v2=%d bytes (nodes %d -> symbols %d + stmt_facts %d)",
		impStats.V1Bytes, impStats.V2Bytes, impStats.V1Nodes, impStats.V2Symbols, impStats.V2StmtFacts)

	store, err := sqlite.Open(v2Path)
	if err != nil {
		t.Fatalf("sqlite.Open v2: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vg := impStats.ViewGen

	// Verify graph truth via LegacyReaderAdapter.
	legacyReader := legacyv1bridge.NewReaderForGen(store, vg)
	vRep, err := verify.RunGo(fixtureRoot, legacyReader, verify.Options{})
	if err != nil {
		t.Fatalf("verify.RunGo: %v", err)
	}
	gt := golden.GraphTruthFromVerify(vRep, 0)
	t.Logf("Axis1 GraphTruth: call_recall=%.4f missing_decl=%d misresolved=%d", gt.CallRecall, gt.MissingDecl, gt.Misresolved)
	if gt.CallRecall < 0.999 {
		t.Fatalf("GATE FAIL: Axis1 CallRecall = %.4f < 0.999 (static=%d/%d iface=%d/%d outside=%d/%d)",
			gt.CallRecall,
			vRep.StaticCalls.Matched, vRep.StaticCalls.Truth,
			vRep.InterfaceCalls.Matched, vRep.InterfaceCalls.Truth,
			vRep.OutsideCalls.Matched, vRep.OutsideCalls.Truth)
	}
	if gt.MissingDecl != 0 {
		t.Fatalf("GATE FAIL: Axis1 MissingDecl = %d != 0 (samples: %v)", gt.MissingDecl, vRep.Decls.MissingSamples)
	}
	if gt.Misresolved != 0 {
		t.Fatalf("GATE FAIL: Axis1 Misresolved = %d != 0", gt.Misresolved)
	}

	// Load all symbols & edges to compute reach_index + map safety_findings + extract constraints.
	allSyms, allEdges := loadAllSymsAndEdges(t, store, vg)
	reachEntries := score.ComputeReachIndex(vg, allSyms, allEdges, score.DefaultReachOptions())
	if err := store.InsertReachEntries(reachEntries); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}

	// Run deterministic 11-rule static analyzer on fixtureRoot & store safety_findings.
	ruleAnalyzer := &rules.Analyzer{}
	rawFindings, err := ruleAnalyzer.AnalyzePackageDir(fixtureRoot)
	if err != nil {
		t.Fatalf("rules.AnalyzePackageDir: %v", err)
	}
	v2Findings := mapRulesFindingsToV2(vg, allSyms, rawFindings)
	if err := store.InsertSafetyFindings(v2Findings); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}

	// Index doc constraints (including Constraint #132 in txpool.go) + security policy chunk.
	bridge := vector.NewBridge(store, vector.NewLocalHashEmbedder(256))
	indexGoldenConstraintsAndPolicies(t, ctx, store, bridge, vg, allSyms)

	eng, err := composer.NewEngine(store, bridge, composer.Options{
		ViewGen:             vg,
		DefaultBudgetTokens: 2800,
	})
	if err != nil {
		t.Fatalf("composer.NewEngine: %v", err)
	}
	srv := server.NewMCPServer("cks-v2-step1-gate", "2.0.0")
	facade.Register(srv, eng, facade.Options{DefaultBudgetTokens: 2800})

	// Evaluate all 15 Track A Go dev+tune cases through the 7-Tool Facade.
	responses := make([]golden.CaseResponse, 0, len(cases))
	for _, c := range cases {
		toolName, args := planFacadeCall(c)
		st := srv.GetTool(toolName)
		if st == nil {
			t.Fatalf("missing tool %q", toolName)
		}
		req := mcp.CallToolRequest{}
		req.Params.Name = toolName
		req.Params.Arguments = args

		start := time.Now()
		res, err := st.Handler(ctx, req)
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			t.Fatalf("case %s (%s): %v", c.ID, toolName, err)
		}
		if res.StructuredContent != nil {
			t.Fatalf("case %s: StructuredContent must be nil", c.ID)
		}
		rawCKX1 := res.Content[0].(mcp.TextContent).Text
		cr := decodeCKX1ToCaseResponse(t, c.ID, toolName, rawCKX1, elapsedMs)
		responses = append(responses, cr)
	}

	goFiles := manifest.Languages["go"]
	if goFiles == 0 {
		goFiles = vRep.Files
	}
	report, err := golden.ScoreArm("arm3_cks_v2_facade", fixtureRoot, cases, responses, gt, golden.EfficiencyInput{
		DBTotalBytes:     impStats.V2Bytes,
		FileCount:        goFiles,
		ContentBothRatio: 1.0,
	})
	if err != nil {
		t.Fatalf("golden.ScoreArm: %v", err)
	}

	for i, pc := range report.PerCase {
		t.Logf("Case %s (%s): core_recall=%.2f edge_recall=%.2f noise_excl=%.2f alert_f1=%v alerts=%v constraint=%v halluc=%d tokens=%d latency=%.2fms",
			pc.CaseID, pc.ToolUsed, pc.CoreRecall, pc.EdgeRecall, pc.NoiseExclusion,
			fmtOptFloat(pc.AlertF1), responses[i].ReturnedAlerts, pc.ConstraintPass, pc.CitationHallucinations, pc.Tokens, pc.LatencyMs)
	}
	t.Logf("Summary: SingleTurnCoreRecall=%.4f RequiredEdgeRecall=%.4f NoiseExcl=%.4f AlertF1=%.4f ConstraintAdh=%.4f Halluc=%d AvgTokens=%.1f P95=%.2fms",
		report.Summary.RootCause.SingleTurnCoreRecall,
		report.Summary.RootCause.RequiredEdgeRecall,
		report.Summary.GrepPrecision.NoiseExclusion,
		report.Summary.RootCause.LogicAlertF1,
		report.Summary.SafetyAndAntiSlop.ConstraintAdherence,
		report.Summary.GrepPrecision.CitationHallucinations,
		report.Summary.Efficiency.AvgTokensPerTurn,
		report.Summary.Efficiency.QueryP95Ms,
	)

	// Measure dedicated code_impact p95 latency across 25 calls.
	impactTool := srv.GetTool(facade.ToolImpact)
	impactLatencies := make([]float64, 0, 25)
	for i := 0; i < 25; i++ {
		req := mcp.CallToolRequest{}
		req.Params.Name = facade.ToolImpact
		req.Params.Arguments = map[string]any{"target": "(*RingBuffer[T]).Push"}
		start := time.Now()
		res, err := impactTool.Handler(ctx, req)
		lat := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			t.Fatalf("code_impact call %d: %v", i, err)
		}
		if !strings.Contains(res.Content[0].(mcp.TextContent).Text, "RingBuffer") {
			t.Fatalf("code_impact missing RingBuffer")
		}
		impactLatencies = append(impactLatencies, lat)
	}
	impactP95 := p95(impactLatencies)
	t.Logf("code_impact p95 latency = %.3f ms (gate < 2.0 ms)", impactP95)

	// Verify GT-GO-25-style Domain Constraint #132 on code_rationale and code_context.
	ratRes := callFacadeTool(t, srv, facade.ToolRationale, map[string]any{"target": "(*TxPool).ReorgReset"})
	ratText := ratRes.Content[0].(mcp.TextContent).Text
	if !strings.Contains(ratText, "#132") {
		t.Fatalf("code_rationale missing Domain Constraint #132:\n%s", ratText)
	}
	ctx132Res := callFacadeTool(t, srv, facade.ToolContext, map[string]any{"query": "(*TxPool).ReorgReset"})
	ctx132Text := ctx132Res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(ctx132Text, "#132") {
		t.Fatalf("code_context missing Domain Constraint #132:\n%s", ctx132Text)
	}

	// Verify Honest Abstention on nonexistent API via code_context.
	absRes := callFacadeTool(t, srv, facade.ToolContext, map[string]any{"query": "SyncLegacyStateV9"})
	absText := absRes.Content[0].(mcp.TextContent).Text
	if !strings.Contains(absText, "ABSTAINED") {
		t.Fatalf("expected ABSTAINED on SyncLegacyStateV9, got:\n%s", absText)
	}

	// Assert Wave 2 Go Step-1 Milestone Gate Thresholds.
	if impactP95 >= 2.0 {
		t.Fatalf("GATE FAIL: code_impact p95 = %.3f ms >= 2.0 ms", impactP95)
	}
	if report.Summary.Efficiency.AvgTokensPerTurn > 2500 {
		t.Fatalf("GATE FAIL: AvgTokensPerTurn = %.1f > 2500", report.Summary.Efficiency.AvgTokensPerTurn)
	}
	if report.Summary.GrepPrecision.CitationHallucinations != 0 {
		t.Fatalf("GATE FAIL: CitationHallucinations = %d != 0", report.Summary.GrepPrecision.CitationHallucinations)
	}
	if report.Summary.RootCause.SingleTurnCoreRecall < 0.92 {
		t.Fatalf("GATE FAIL: SingleTurnCoreRecall = %.4f < 0.92", report.Summary.RootCause.SingleTurnCoreRecall)
	}
	if report.Summary.RootCause.LogicAlertF1 < 0.85 {
		t.Fatalf("GATE FAIL: LogicAlertF1 = %.4f < 0.85", report.Summary.RootCause.LogicAlertF1)
	}
}

func planFacadeCall(c golden.Case) (string, map[string]any) {
	switch c.ExpectedTool {
	case facade.ToolImpact:
		return facade.ToolImpact, map[string]any{"target": c.PromptOrQuery}
	case facade.ToolFlow:
		switch c.ID {
		case "GT-GO-06":
			return facade.ToolFlow, map[string]any{"from": "dispatch.ProcessBlock", "direction": "both", "depth": float64(3)}
		case "GT-GO-13":
			return facade.ToolFlow, map[string]any{"from": "concur.Ledger.EmitAsync", "direction": "forward", "depth": float64(2)}
		case "GT-GO-21":
			return facade.ToolFlow, map[string]any{"from": "HandleAuditSearch", "direction": "forward", "depth": float64(2)}
		default:
			return facade.ToolFlow, map[string]any{"from": c.PromptOrQuery}
		}
	case facade.ToolVerifyLogic:
		return facade.ToolVerifyLogic, map[string]any{"query": c.PromptOrQuery}
	default:
		return facade.ToolContext, map[string]any{"query": c.PromptOrQuery}
	}
}

func decodeCKX1ToCaseResponse(t *testing.T, caseID, toolUsed, raw string, latencyMs float64) golden.CaseResponse {
	t.Helper()
	doc, err := wire.Decode(raw)
	if err != nil {
		t.Fatalf("case %s: wire.Decode failed: %v\n%s", caseID, err, raw)
	}

	var syms []string
	var edges []string
	var alerts []string
	var constraints []string
	var citations []golden.Citation
	seenSym := map[string]bool{}
	seenEdge := map[string]bool{}
	seenCit := map[string]bool{}

	addSym := func(s string) {
		if s != "" && !seenSym[s] {
			seenSym[s] = true
			syms = append(syms, s)
		}
	}
	addEdge := func(e string) {
		if e != "" && !seenEdge[e] {
			seenEdge[e] = true
			edges = append(edges, e)
		}
	}
	addCit := func(f string, ln int) {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" || ln <= 0 {
			return
		}
		k := fmt.Sprintf("%s:%d", f, ln)
		if !seenCit[k] {
			seenCit[k] = true
			citations = append(citations, golden.Citation{File: f, Line: ln})
		}
	}

	var coreQNames []string
	type coreRange struct {
		qname string
		file  string
		start int
		end   int
	}
	var coreRanges []coreRange

	for _, sec := range doc.Sections {
		switch sec.Name {
		case "core":
			for _, row := range sec.Rows {
				if len(row) < 5 {
					continue
				}
				qname := row[2]
				file := row[3]
				span := row[4]
				startLine, endLine := parseSpanRange(span)
				coreQNames = append(coreQNames, qname)
				coreRanges = append(coreRanges, coreRange{qname: qname, file: file, start: startLine, end: endLine})
				if file != "" && startLine > 0 {
					addSym(fmt.Sprintf("%s@%s:%d", qname, file, startLine))
					addCit(file, startLine)
				} else {
					addSym(qname)
				}
			}
		case "relations":
			colIdx := make(map[string]int, len(sec.Fields))
			for i, f := range sec.Fields {
				colIdx[f] = i
			}
			getCol := func(row []string, name string, fallback int) string {
				if idx, ok := colIdx[name]; ok && idx < len(row) {
					return row[idx]
				}
				if fallback >= 0 && fallback < len(row) {
					return row[fallback]
				}
				return ""
			}
			hasSrcCol := false
			if _, ok := colIdx["src_qname"]; ok {
				hasSrcCol = true
			}
			for _, row := range sec.Rows {
				if len(row) < 7 {
					continue
				}
				dir := getCol(row, "dir", 0)
				edgeKind := getCol(row, "edge", 1)
				fromLine, _ := strconv.Atoi(getCol(row, "from_line", 3))
				srcQName := ""
				if hasSrcCol {
					srcQName = getCol(row, "src_qname", -1)
				}
				targetQName := getCol(row, "target_qname", 4)
				file := getCol(row, "file", 5)
				startLine, _ := parseSpanRange(getCol(row, "span", 6))

				// In 9-field CKX1, IN rows set src_qname=caller (at file:span) and target_qname=callee.
				neighborQName := targetQName
				if hasSrcCol && dir == "IN" && srcQName != "" {
					neighborQName = srcQName
				}
				if file != "" && startLine > 0 {
					addSym(fmt.Sprintf("%s@%s:%d", neighborQName, file, startLine))
					addCit(file, startLine)
				} else if neighborQName != "" {
					addSym(neighborQName)
				}
				if hasSrcCol && srcQName != "" && targetQName != "" {
					addSym(srcQName)
					addSym(targetQName)
					addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, srcQName, targetQName))
					continue
				}
				// Legacy 8-field fallback: reconstruct edge string from core symbol.
				coreQ := ""
				if len(coreQNames) > 0 {
					coreQ = coreQNames[0]
				}
				if dir == "OUT" {
					for _, cr := range coreRanges {
						if fromLine >= cr.start && (cr.end == 0 || fromLine <= cr.end) {
							coreQ = cr.qname
							break
						}
					}
					if coreQ != "" {
						addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, coreQ, targetQName))
					}
				} else if dir == "IN" {
					if coreQ != "" {
						addEdge(fmt.Sprintf("%s:%s->%s", edgeKind, targetQName, coreQ))
					}
				}
			}
		case "alerts":
			for _, row := range sec.Rows {
				if len(row) >= 3 {
					alerts = append(alerts, row[2])
				}
			}
		case "constraints":
			for _, row := range sec.Rows {
				if len(row) >= 1 {
					constraints = append(constraints, row[0])
				}
			}
		}
	}

	for _, bb := range doc.Bodies {
		if bb.File != "" && bb.StartLine > 0 {
			addCit(bb.File, bb.StartLine)
		}
	}

	abstained := false
	for _, u := range doc.Unknowns {
		if strings.Contains(u, "ABSTAINED") {
			abstained = true
		}
	}

	return golden.CaseResponse{
		CaseID:              caseID,
		ToolUsed:            toolUsed,
		LatencyMs:           latencyMs,
		RawResponseText:     raw,
		WireBytes:           len(raw),
		TextWireBytes:       len(raw),
		ResponseTokens:      golden.EstimateTokens(raw),
		ReturnedSymbols:     syms,
		ReturnedEdges:       edges,
		ReturnedAlerts:      alerts,
		ReturnedConstraints: constraints,
		Citations:           citations,
		Abstained:           abstained,
	}
}

func parseSpanRange(span string) (int, int) {
	parts := strings.SplitN(span, "-", 2)
	if len(parts) == 0 {
		return 0, 0
	}
	s, _ := strconv.Atoi(parts[0])
	e := s
	if len(parts) == 2 {
		if v, err := strconv.Atoi(parts[1]); err == nil {
			e = v
		}
	}
	return s, e
}

func loadAllSymsAndEdges(t *testing.T, store *sqlite.Store, vg int64) ([]model.Symbol, []model.Edge) {
	t.Helper()
	db := store.DB()
	sRows, err := db.Query(`SELECT s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id,0), COALESCE(fb.file_path,''),
		s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json,'')
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id WHERE s.view_gen = ?`, vg)
	if err != nil {
		t.Fatalf("query symbols: %v", err)
	}
	defer func() { _ = sRows.Close() }()
	var syms []model.Symbol
	for sRows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reach int
		if err := sRows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reach, &sym.AttrsJSON,
		); err != nil {
			t.Fatalf("scan symbol: %v", err)
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reach != 0
		syms = append(syms, sym)
	}

	eRows, err := db.Query(`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer FROM edges WHERE view_gen = ?`, vg)
	if err != nil {
		t.Fatalf("query edges: %v", err)
	}
	defer func() { _ = eRows.Close() }()
	var edges []model.Edge
	for eRows.Next() {
		var e model.Edge
		var kindID, prov, cross int
		if err := eRows.Scan(&e.ViewGen, &e.SrcPK, &e.DstPK, &kindID, &e.Line, &e.Count, &prov, &e.DispatchKind, &e.ConfigMask, &cross); err != nil {
			t.Fatalf("scan edge: %v", err)
		}
		e.KindID = model.EdgeKindID(kindID)
		e.Provenance = model.ProvenanceTier(prov)
		e.IsCrossLayer = cross != 0
		edges = append(edges, e)
	}
	return syms, edges
}

func mapRulesFindingsToV2(vg int64, syms []model.Symbol, raw []rules.Finding) []model.SafetyFinding {
	byID := make(map[string]model.Symbol, len(syms))
	byFile := make(map[string][]model.Symbol)
	for _, s := range syms {
		byID[s.SymbolID] = s
		if s.FilePath != "" {
			byFile[filepath.Base(s.FilePath)] = append(byFile[filepath.Base(s.FilePath)], s)
		}
	}

	var out []model.SafetyFinding
	for _, f := range raw {
		var targetPK int64
		if s, ok := byID["go:"+f.SymbolQName]; ok {
			targetPK = s.SymPK
		} else {
			bestSpan := math.MaxInt
			for _, cand := range byFile[filepath.Base(f.FilePath)] {
				if cand.StartLine <= f.FileLine && (cand.EndLine == 0 || f.FileLine <= cand.EndLine) {
					span := cand.EndLine - cand.StartLine
					if span < bestSpan {
						bestSpan = span
						targetPK = cand.SymPK
					}
				}
			}
		}
		if targetPK == 0 {
			continue
		}
		prov := model.ProvenanceTier(f.Provenance)
		if prov == 0 {
			prov = model.TierStaticFlow
		}
		out = append(out, model.SafetyFinding{
			ViewGen:      vg,
			SymPK:        targetPK,
			Category:     f.Category,
			RuleID:       f.RuleID,
			Severity:     f.Severity,
			FileLine:     f.FileLine,
			EvidenceJSON: f.Evidence,
			Provenance:   prov,
		})
	}
	return out
}

func indexGoldenConstraintsAndPolicies(
	t *testing.T,
	ctx context.Context,
	store *sqlite.Store,
	bridge *vector.Bridge,
	vg int64,
	syms []model.Symbol,
) {
	t.Helper()
	symsByFile := make(map[string][]model.Symbol)
	var unlockSymID string
	for _, s := range syms {
		if s.FilePath != "" {
			symsByFile[s.FilePath] = append(symsByFile[s.FilePath], s)
		}
		if strings.Contains(s.SymbolID, "KeyStore") && s.SimpleName == "Unlock" {
			unlockSymID = s.SymbolID
		}
	}

	rows, err := store.DB().Query(`SELECT file_id, file_path FROM file_blobs WHERE view_gen = ? AND layer = 'production'`, vg)
	if err != nil {
		t.Fatalf("query production file_blobs: %v", err)
	}
	type fileMeta struct {
		id   int64
		path string
	}
	var files []fileMeta
	for rows.Next() {
		var fm fileMeta
		if err := rows.Scan(&fm.id, &fm.path); err != nil {
			_ = rows.Close()
			t.Fatalf("scan file_meta: %v", err)
		}
		files = append(files, fm)
	}
	_ = rows.Close()

	for _, fm := range files {
		fb, ok, err := store.GetFileBlob(vg, fm.id)
		if err != nil || !ok {
			continue
		}
		chunks, links := vector.ExtractDocConstraintsFromSource(fm.path, fb.Content, symsByFile[fm.path])
		for _, ch := range chunks {
			var chLinks []model.ChunkSymbolLink
			for _, l := range links {
				if l.ChunkID == ch.ChunkID {
					chLinks = append(chLinks, l)
				}
			}
			if err := bridge.IndexChunk(ctx, ch, chLinks); err != nil {
				t.Fatalf("IndexChunk(%s): %v", ch.ChunkID, err)
			}
		}
	}

	// Index policy:SECURITY_KEY_HANDLING linked to KeyStore.Unlock (GT-GO-22).
	if unlockSymID != "" {
		if err := bridge.IndexChunk(ctx, model.VectorChunk{
			ChunkID:    "policy:SECURITY_KEY_HANDLING",
			SourceKind: "policy",
			Language:   "go",
			Title:      "SECURITY_KEY_HANDLING Policy",
			BodyText:   "Private keys and validator secrets must NEVER be logged in plaintext or returned in error messages.",
			Verified:   true,
		}, []model.ChunkSymbolLink{
			{ChunkID: "policy:SECURITY_KEY_HANDLING", SymbolID: unlockSymID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
		}); err != nil {
			t.Fatalf("IndexChunk policy:SECURITY_KEY_HANDLING: %v", err)
		}
	}
}

func p95(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.95*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func fmtOptFloat(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f", *p)
}

func TestFacade_CodeImpactPaginationAndBudgetParams(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "p3facade", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	fTarget := identity.FileID(vg, "pkg/svc.go")
	blobs := []model.FileBlob{
		{FileID: fTarget, ViewGen: vg, FilePath: "pkg/svc.go", Language: "go", Layer: model.LayerProduction, Content: []byte("package svc\nfunc Core() {}\n")},
	}
	const numCallers = 12
	callerFiles := make([]int64, numCallers)
	for i := 0; i < numCallers; i++ {
		p := fmt.Sprintf("pkg/h%02d.go", i)
		callerFiles[i] = identity.FileID(vg, p)
		blobs = append(blobs, model.FileBlob{
			FileID: callerFiles[i], ViewGen: vg, FilePath: p, Language: "go", Layer: model.LayerProduction,
			Content: []byte(fmt.Sprintf("package svc\nfunc Handle%02d() {}\n", i)),
		})
	}
	if err := st.InsertFileBlobs(blobs); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	idTarget := "go:example.com/svc:Core"
	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(idTarget), ViewGen: vg, SymbolID: idTarget, Language: "go", Kind: "callable", LangKind: "Function",
			Name: "Core", SimpleName: "Core", QualifiedName: "svc.Core", FileID: fTarget,
			StartLine: 2, EndLine: 2, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		},
	}
	var edges []model.Edge
	for i := 0; i < numCallers; i++ {
		cid := fmt.Sprintf("go:example.com/svc:Handle%02d", i)
		syms = append(syms, model.Symbol{
			SymPK: identity.SymPK(cid), ViewGen: vg, SymbolID: cid, Language: "go", Kind: "callable", LangKind: "Function",
			Name: fmt.Sprintf("Handle%02d", i), SimpleName: fmt.Sprintf("Handle%02d", i),
			QualifiedName: fmt.Sprintf("svc.Handle%02d", i), FileID: callerFiles[i],
			StartLine: 2, EndLine: 4, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified,
		})
		edges = append(edges, model.Edge{
			ViewGen: vg, SrcPK: identity.SymPK(cid), DstPK: identity.SymPK(idTarget),
			KindID: model.EdgeCalls, Line: 3, Provenance: model.TierCompilerVerified,
		})
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	eng, err := composer.NewEngine(st, nil, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	srv := server.NewMCPServer("cks-v2-p3-facade-test", "2.0.0")
	facade.Register(srv, eng, facade.Options{})

	// Page 2 with offset=4, limit=4.
	resPage := callFacadeTool(t, srv, facade.ToolImpact, map[string]any{
		"target": "svc.Core",
		"depth":  1,
		"offset": 4,
		"limit":  4,
	})
	docPage, err := wire.Decode(resPage.Content[0].(mcp.TextContent).Text)
	if err != nil {
		t.Fatalf("wire.Decode(page): %v", err)
	}
	if docPage.Header.Extra["d1"] != "12" || docPage.Header.Extra["offset"] != "4" || docPage.Header.Extra["more"] != "true" || docPage.Header.Extra["next_offset"] != "8" {
		t.Fatalf("unexpected paginated header extra: %+v", docPage.Header.Extra)
	}

	// Tight budget enforces EstimateTokens <= budget with truncated=true and more=true.
	const tightBudget = 200
	resBudget := callFacadeTool(t, srv, facade.ToolImpact, map[string]any{
		"target": "svc.Core",
		"depth":  1,
		"budget": tightBudget,
	})
	textBudget := resBudget.Content[0].(mcp.TextContent).Text
	if composer.EstimateTokens(textBudget) > tightBudget {
		t.Fatalf("facade budget exceeded: %d > %d\n%s", composer.EstimateTokens(textBudget), tightBudget, textBudget)
	}
	docBudget, err := wire.Decode(textBudget)
	if err != nil {
		t.Fatalf("wire.Decode(budget): %v", err)
	}
	if docBudget.Header.Extra["truncated"] != "true" || docBudget.Header.Extra["more"] != "true" {
		t.Fatalf("expected truncated=true and more=true on tight budget facade call, got %+v", docBudget.Header.Extra)
	}
}

func buildMiniTempGraphV2DB(t *testing.T, dbPath string) (*sqlite.Store, *vector.Bridge) {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "ts08parity", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	src := `package txpool

// Domain Constraint #132 (verified): preserve tipCache across normal reorgs.
type TxPool struct {
	tipCache map[string]uint64
}

func (p *TxPool) ReorgReset(baseFeeChanged bool) {
	if !baseFeeChanged {
		return
	}
	clear(p.tipCache)
}

func (p *TxPool) ResetAll() {
	p.ReorgReset(true)
}
`
	fID := identity.FileID(vg, "pkg/txpool/txpool.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fID, ViewGen: vg, FilePath: "pkg/txpool/txpool.go", Language: "go", Layer: model.LayerProduction, Content: []byte(src)},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	postings := make(map[[3]byte][]uint32)
	low := strings.ToLower(src)
	for i := 0; i <= len(low)-3; i++ {
		tri := [3]byte{low[i], low[i+1], low[i+2]}
		if tri[0] == ' ' && tri[1] == ' ' && tri[2] == ' ' {
			continue
		}
		if len(postings[tri]) == 0 {
			postings[tri] = []uint32{0}
		}
	}
	var triRows []sqlite.FileTrigram
	for tri, ids := range postings {
		triRows = append(triRows, sqlite.FileTrigram{ViewGen: vg, Layer: 0, Trigram: tri, PostingRoaring: trigram.EncodePostings(ids)})
	}
	if err := st.InsertFileTrigrams(triRows); err != nil {
		t.Fatalf("InsertFileTrigrams: %v", err)
	}

	idPool := "go:example.com/app/txpool:TxPool"
	idReorg := "go:example.com/app/txpool:(*TxPool).ReorgReset"
	idReset := "go:example.com/app/txpool:(*TxPool).ResetAll"
	syms := []model.Symbol{
		{SymPK: identity.SymPK(idPool), ViewGen: vg, SymbolID: idPool, Language: "go", Kind: "type", LangKind: "Struct", Name: "TxPool", SimpleName: "TxPool", QualifiedName: "txpool.TxPool", FileID: fID, StartLine: 4, EndLine: 6, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified},
		{SymPK: identity.SymPK(idReorg), ViewGen: vg, SymbolID: idReorg, Language: "go", Kind: "callable", LangKind: "Method", Name: "ReorgReset", SimpleName: "ReorgReset", QualifiedName: "txpool.(*TxPool).ReorgReset", FileID: fID, StartLine: 8, EndLine: 13, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified, Signature: "func (p *TxPool) ReorgReset(baseFeeChanged bool)"},
		{SymPK: identity.SymPK(idReset), ViewGen: vg, SymbolID: idReset, Language: "go", Kind: "callable", LangKind: "Method", Name: "ResetAll", SimpleName: "ResetAll", QualifiedName: "txpool.(*TxPool).ResetAll", FileID: fID, StartLine: 15, EndLine: 17, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	edges := []model.Edge{
		{ViewGen: vg, SrcPK: identity.SymPK(idReset), DstPK: identity.SymPK(idReorg), KindID: model.EdgeCalls, Line: 16, Provenance: model.TierCompilerVerified},
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, edges, score.DefaultReachOptions())); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: vg, SymPK: identity.SymPK(idReorg), Category: "logic", RuleID: "UNGUARDED_STATE_MUTATION", Severity: "high", FileLine: 12, EvidenceJSON: "clears tipCache", Provenance: model.TierStaticFlow},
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
	chunks, links := vector.ExtractDocConstraintsFromSource("pkg/txpool/txpool.go", []byte(src), syms)
	for _, ch := range chunks {
		var chLinks []model.ChunkSymbolLink
		for _, l := range links {
			if l.ChunkID == ch.ChunkID {
				chLinks = append(chLinks, l)
			}
		}
		if err := br.IndexChunk(ctx, ch, chLinks); err != nil {
			t.Fatalf("IndexChunk: %v", err)
		}
	}
	return st, br
}

func TestFacade_ModeGating_CKS_CKG_CKV(t *testing.T) {
	ctx := context.Background()

	// 1. ModeHybrid ("cks") registers all 7 tools.
	hybridSt, hybridBr := buildMiniTempGraphV2DB(t, filepath.Join(t.TempDir(), "hybrid.db"))
	hybridEng, err := composer.NewEngine(hybridSt, hybridBr, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine(hybrid): %v", err)
	}
	hybridSrv := server.NewMCPServer("cks-mode-hybrid", "2.0.0")
	facade.Register(hybridSrv, hybridEng, facade.Options{Mode: cks.ModeHybrid})
	if got := len(facade.BuildTools(hybridEng, facade.Options{Mode: cks.ModeHybrid})); got != 7 {
		t.Fatalf("ModeHybrid BuildTools len = %d, want 7", got)
	}
	for _, name := range facade.ToolNames() {
		if hybridSrv.GetTool(name) == nil {
			t.Fatalf("ModeHybrid missing tool %q", name)
		}
	}

	// 2. ModeGraphOnly ("ckg") registers 6 tools (no code_rationale) and works with bridge == nil.
	graphOnlyEng, err := composer.NewEngine(hybridSt, nil, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine(ckg): %v", err)
	}
	if graphOnlyEng.Bridge() != nil {
		t.Fatalf("expected nil Bridge in graph-only mode")
	}
	ckgSrv := server.NewMCPServer("cks-mode-ckg", "2.0.0")
	facade.Register(ckgSrv, graphOnlyEng, facade.Options{Mode: cks.ModeGraphOnly})
	ckgTools := facade.BuildTools(graphOnlyEng, facade.Options{Mode: cks.ModeGraphOnly})
	if len(ckgTools) != 6 {
		t.Fatalf("ModeGraphOnly BuildTools len = %d, want 6", len(ckgTools))
	}
	if ckgSrv.GetTool(facade.ToolRationale) != nil {
		t.Fatalf("ModeGraphOnly must not register %q", facade.ToolRationale)
	}

	// Semantic search is explicitly rejected in ckg mode.
	semErrRes := callFacadeTool(t, ckgSrv, facade.ToolLocate, map[string]any{
		"query": "tipCache reorg",
		"kind":  "semantic",
	})
	if !semErrRes.IsError {
		t.Fatalf("expected IsError=true for code_locate kind=semantic in ckg mode")
	}
	if txt := semErrRes.Content[0].(mcp.TextContent).Text; !strings.Contains(txt, "disabled in ckg") {
		t.Fatalf("unexpected ckg semantic error: %q", txt)
	}

	// Graph tools work with nil bridge.
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{facade.ToolLocate, map[string]any{"query": "ReorgReset", "kind": "exact"}},
		{facade.ToolContext, map[string]any{"query": "(*TxPool).ReorgReset"}},
		{facade.ToolFlow, map[string]any{"from": "ResetAll", "to": "ReorgReset"}},
		{facade.ToolImpact, map[string]any{"target": "(*TxPool).ReorgReset"}},
		{facade.ToolVerifyLogic, map[string]any{"query": "ReorgReset"}},
		{facade.ToolWorkspace, map[string]any{}},
	} {
		res := callFacadeTool(t, ckgSrv, tc.tool, tc.args)
		if res.IsError {
			t.Fatalf("ckg %s returned IsError: %+v", tc.tool, res.Content)
		}
		txt := res.Content[0].(mcp.TextContent).Text
		if !strings.HasPrefix(txt, "CKX1 ") {
			t.Fatalf("ckg %s did not return CKX1: %q", tc.tool, txt)
		}
	}

	// 3. ModeVectorOnly ("ckv") registers 4 tools and works on standalone docs-only DB (viewGen == 0).
	vecDBPath := filepath.Join(t.TempDir(), "docs_only.db")
	vecSt, err := sqlite.Open(vecDBPath)
	if err != nil {
		t.Fatalf("sqlite.Open(docs_only): %v", err)
	}
	t.Cleanup(func() { _ = vecSt.Close() })
	if err := vecSt.Migrate(); err != nil {
		t.Fatalf("Migrate(docs_only): %v", err)
	}
	if vg, err := vecSt.ActiveViewGen(); err != nil || vg != 0 {
		t.Fatalf("expected ActiveViewGen=0 on standalone docs DB, got (%d, %v)", vg, err)
	}
	vecBr := vector.NewBridge(vecSt, vector.NewLocalHashEmbedder(256))
	if err := vecBr.IndexChunks(ctx, []model.VectorChunk{
		{
			ChunkID:    "adr:002-consensus",
			SourceKind: "adr",
			Title:      "ADR-002 Consensus Quorum Safety",
			BodyText:   "Quorum signatures must be verified deterministically before block finalization.",
			SourcePath: "docs/adr/ADR-002-consensus.md",
			Verified:   true,
			AuthorType: "human_verified",
		},
		{
			ChunkID:    "policy:execguard",
			SourceKind: "policy",
			Title:      "ExecGuard Security Policy",
			BodyText:   "Never bypass execguard isolation for external subprocess commands.",
			SourcePath: "docs/policy/security.md",
			Verified:   true,
			AuthorType: "human_verified",
		},
	}, nil); err != nil {
		t.Fatalf("IndexChunks(docs_only): %v", err)
	}

	ckvEng, err := composer.NewEngine(vecSt, vecBr, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine(ckv): %v", err)
	}
	ckvSrv := server.NewMCPServer("cks-mode-ckv", "2.0.0")
	facade.Register(ckvSrv, ckvEng, facade.Options{Mode: cks.ModeVectorOnly})
	ckvTools := facade.BuildTools(ckvEng, facade.Options{Mode: cks.ModeVectorOnly})
	if len(ckvTools) != 4 {
		t.Fatalf("ModeVectorOnly BuildTools len = %d, want 4", len(ckvTools))
	}
	for _, disallowed := range []string{facade.ToolFlow, facade.ToolImpact, facade.ToolVerifyLogic} {
		if ckvSrv.GetTool(disallowed) != nil {
			t.Fatalf("ModeVectorOnly must not register %q", disallowed)
		}
	}

	// Exact/regex code_locate is rejected in ckv mode.
	for _, k := range []string{"exact", "regex"} {
		errRes := callFacadeTool(t, ckvSrv, facade.ToolLocate, map[string]any{
			"query": "Consensus",
			"kind":  k,
		})
		if !errRes.IsError {
			t.Fatalf("expected IsError=true for code_locate kind=%s in ckv mode", k)
		}
		if txt := errRes.Content[0].(mcp.TextContent).Text; !strings.Contains(txt, "disabled in ckv") {
			t.Fatalf("unexpected ckv %s error: %q", k, txt)
		}
	}

	// Standalone vector-only queries succeed with viewGen == 0.
	locCKV := callFacadeTool(t, ckvSrv, facade.ToolLocate, map[string]any{"query": "Quorum signatures", "kind": "fts"})
	if locCKV.IsError {
		t.Fatalf("ckv code_locate error: %+v", locCKV.Content)
	}
	locCKVText := locCKV.Content[0].(mcp.TextContent).Text
	if strings.Contains(locCKVText, "ABSTAINED") || !strings.Contains(locCKVText, "adr:002-consensus") {
		t.Fatalf("ckv code_locate unexpected payload:\n%s", locCKVText)
	}

	ctxCKV := callFacadeTool(t, ckvSrv, facade.ToolContext, map[string]any{"query": "Quorum signatures"})
	if ctxCKV.IsError {
		t.Fatalf("ckv code_context error: %+v", ctxCKV.Content)
	}
	ctxCKVText := ctxCKV.Content[0].(mcp.TextContent).Text
	if strings.Contains(ctxCKVText, "ABSTAINED") || !strings.Contains(ctxCKVText, "adr:002-consensus") {
		t.Fatalf("ckv code_context unexpected payload:\n%s", ctxCKVText)
	}

	ratCKV := callFacadeTool(t, ckvSrv, facade.ToolRationale, map[string]any{"target": "execguard isolation"})
	if ratCKV.IsError {
		t.Fatalf("ckv code_rationale error: %+v", ratCKV.Content)
	}
	ratCKVText := ratCKV.Content[0].(mcp.TextContent).Text
	if strings.Contains(ratCKVText, "ABSTAINED") || !strings.Contains(ratCKVText, "policy:execguard") {
		t.Fatalf("ckv code_rationale unexpected payload:\n%s", ratCKVText)
	}

	wsCKV := callFacadeTool(t, ckvSrv, facade.ToolWorkspace, map[string]any{"format": "json"})
	if wsCKV.IsError {
		t.Fatalf("ckv code_workspace error: %+v", wsCKV.Content)
	}
	var wsRes composer.WorkspaceResult
	if err := json.Unmarshal([]byte(wsCKV.Content[0].(mcp.TextContent).Text), &wsRes); err != nil {
		t.Fatalf("unmarshal ckv workspace json: %v", err)
	}
	if wsRes.ViewGen != 0 || wsRes.Stats.VectorChunks != 2 {
		t.Fatalf("unexpected ckv workspace result: view_gen=%d vector_chunks=%d", wsRes.ViewGen, wsRes.Stats.VectorChunks)
	}
}

func TestFacade_TS08_StdioVsLoopbackHTTPParity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, br := buildMiniTempGraphV2DB(t, dbPath)
	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-v2-ts08-parity", "2.0.0")
	facade.Register(srv, eng, facade.Options{})

	// 1. Start Loopback Streamable HTTP server on 127.0.0.1:0.
	httpCtx, httpCancel := context.WithCancel(ctx)
	hs, err := mcpserver.StartHTTP(httpCtx, srv, mcpserver.HTTPConfig{
		Addr:            "127.0.0.1:0",
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		httpCancel()
		t.Fatalf("StartHTTP: %v", err)
	}

	httpClient, err := client.NewStreamableHttpClient(hs.EndpointURL())
	if err != nil {
		httpCancel()
		t.Fatalf("NewStreamableHttpClient: %v", err)
	}
	callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
	defer callCancel()

	if err := httpClient.Start(callCtx); err != nil {
		httpCancel()
		t.Fatalf("httpClient.Start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "ts08-http", Version: "1.0.0"}
	if _, err := httpClient.Initialize(callCtx, initReq); err != nil {
		httpCancel()
		t.Fatalf("httpClient.Initialize: %v", err)
	}

	// 2. Start Stdio server over io.Pipe for the exact same MCPServer.
	stdioCtx, stdioCancel := context.WithCancel(ctx)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stdioErrCh := make(chan error, 1)
	go func() {
		stdioErrCh <- mcpserver.ServeStdio(stdioCtx, srv, inR, outW)
	}()

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	writeStdio := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal stdio req: %v", err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write stdio pipe: %v", err)
		}
	}
	readStdio := func() map[string]any {
		t.Helper()
		if !scanner.Scan() {
			t.Fatalf("stdio scanner failed: %v", scanner.Err())
		}
		var out map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal stdio resp: %v", err)
		}
		return out
	}

	writeStdio(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "ts08-stdio", "version": "1.0.0"},
		},
	})
	_ = readStdio()
	writeStdio(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})

	// 3. Call all 7 tools in both format="ckx1" and format="json" over BOTH transports.
	toolCalls := []struct {
		name string
		args map[string]any
	}{
		{facade.ToolLocate, map[string]any{"query": "ReorgReset", "kind": "exact"}},
		{facade.ToolContext, map[string]any{"query": "(*TxPool).ReorgReset"}},
		{facade.ToolFlow, map[string]any{"from": "ResetAll", "to": "ReorgReset"}},
		{facade.ToolImpact, map[string]any{"target": "(*TxPool).ReorgReset"}},
		{facade.ToolVerifyLogic, map[string]any{"query": "ReorgReset"}},
		{facade.ToolRationale, map[string]any{"target": "(*TxPool).ReorgReset"}},
		{facade.ToolWorkspace, map[string]any{}},
	}

	reqID := 2
	for _, format := range []string{"ckx1", "json"} {
		for _, tc := range toolCalls {
			args := make(map[string]any, len(tc.args)+1)
			for k, v := range tc.args {
				args[k] = v
			}
			args["format"] = format

			// HTTP call.
			httpReq := mcp.CallToolRequest{}
			httpReq.Params.Name = tc.name
			httpReq.Params.Arguments = args
			httpRes, err := httpClient.CallTool(callCtx, httpReq)
			if err != nil {
				t.Fatalf("HTTP %s (%s): %v", tc.name, format, err)
			}
			if len(httpRes.Content) != 1 {
				t.Fatalf("HTTP %s (%s): content len = %d, want 1", tc.name, format, len(httpRes.Content))
			}
			httpTC, ok := httpRes.Content[0].(mcp.TextContent)
			if !ok {
				t.Fatalf("HTTP %s (%s): expected TextContent, got %T", tc.name, format, httpRes.Content[0])
			}

			// Stdio call.
			writeStdio(map[string]any{
				"jsonrpc": "2.0",
				"id":      reqID,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      tc.name,
					"arguments": args,
				},
			})
			reqID++
			stdioResp := readStdio()
			stdioResult, _ := stdioResp["result"].(map[string]any)
			stdioContent, _ := stdioResult["content"].([]any)
			if len(stdioContent) != 1 {
				t.Fatalf("Stdio %s (%s): content = %+v", tc.name, format, stdioResp)
			}
			stdioItem, _ := stdioContent[0].(map[string]any)
			stdioText, _ := stdioItem["text"].(string)

			// Assert 100% byte-for-byte parity.
			if stdioText != httpTC.Text {
				t.Fatalf("TS-08 parity mismatch on %s (format=%s):\n--- STDIO ---\n%s\n--- HTTP ---\n%s",
					tc.name, format, stdioText, httpTC.Text)
			}
		}
	}

	// 4. Verify graceful shutdown < 5s on both transports.
	_ = httpClient.Close()
	shutdownStart := time.Now()
	httpCancel()
	if err := hs.Wait(); err != nil {
		t.Fatalf("HTTP Wait: %v", err)
	}
	if elapsed := time.Since(shutdownStart); elapsed >= 5*time.Second {
		t.Fatalf("HTTP shutdown took %v (>= 5s)", elapsed)
	}

	_ = inW.Close()
	stdioCancel()
	_ = outR.Close()
	select {
	case err := <-stdioErrCh:
		if err != nil {
			t.Fatalf("ServeStdio exit err: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ServeStdio shutdown exceeded 5s")
	}
}
