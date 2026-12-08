package facade_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/internal/mcp/wire"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/retrieval/trigram"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

func buildCompatV2TestServer(t *testing.T) (*server.MCPServer, *composer.Engine, string) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "compat-v1-test", false)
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

	// 3NF change history across two timestamps for before_unix anti-leakage tests.
	pr100 := 100
	pr200 := 200
	if err := st.InsertChangeRequests([]model.ChangeRequest{
		{CRID: "pr:100", Repo: "app", PRNumber: &pr100, Title: "PR #100 early tipCache guard", IntentSummary: "preserve tipCache on shallow reorgs", IntentSource: "pr", AuthorRole: "human", CommittedAt: 1000},
		{CRID: "pr:200", Repo: "app", PRNumber: &pr200, Title: "PR #200 future_leak_cr", IntentSummary: "future epoch change after cutoff", IntentSource: "pr", AuthorRole: "human", CommittedAt: 2500},
	}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}
	if err := st.InsertSymbolChanges([]model.SymbolChange{
		{SymbolID: idReorg, CRID: "pr:100", ChangeKind: "modified", LinesDelta: 4},
		{SymbolID: idReorg, CRID: "pr:200", ChangeKind: "modified", LinesDelta: 9},
	}); err != nil {
		t.Fatalf("InsertSymbolChanges: %v", err)
	}

	// Bi-temporal vector chunks + N:M chunk_symbol_links.
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	biTemporalChunks := []struct {
		chunk model.VectorChunk
		links []model.ChunkSymbolLink
	}{
		{
			chunk: model.VectorChunk{
				ChunkID:     "adr:reorg-v1",
				SourceKind:  "adr",
				Language:    "markdown",
				Title:       "TipCache Reorg Policy v1",
				BodyText:    "Preserve tipCache unless baseFeeChanged is true during reorg reset",
				SourcePath:  "docs/adr-reorg-v1.md",
				Verified:    true,
				ValidFrom:   1000,
				RecordedAt:  1000,
				AuthorType:  "human_verified",
				DriftStatus: "fresh",
			},
			links: []model.ChunkSymbolLink{
				{SymbolID: idReorg, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
			},
		},
		{
			chunk: model.VectorChunk{
				ChunkID:     "adr:reorg-v2",
				SourceKind:  "adr",
				Language:    "markdown",
				Title:       "TipCache Reorg Policy v2 future_v2_marker",
				BodyText:    "TipCache reorg policy v2 after epoch 2000",
				SourcePath:  "docs/adr-reorg-v2.md",
				Verified:    true,
				ValidFrom:   2000,
				RecordedAt:  2000,
				AuthorType:  "human_verified",
				DriftStatus: "fresh",
			},
			links: []model.ChunkSymbolLink{
				{SymbolID: idReorg, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
			},
		},
		{
			chunk: model.VectorChunk{
				ChunkID:     "adr:reorg-future",
				SourceKind:  "adr",
				Language:    "markdown",
				Title:       "TipCache Reorg Policy v3 future_v3_marker",
				BodyText:    "TipCache reorg policy future epoch 3000",
				SourcePath:  "docs/adr-reorg-v3.md",
				Verified:    true,
				ValidFrom:   3000,
				RecordedAt:  3000,
				AuthorType:  "human_verified",
				DriftStatus: "fresh",
			},
			links: []model.ChunkSymbolLink{
				{SymbolID: idReorg, Role: "warns_against", Weight: 1.0, Provenance: "human_verified"},
			},
		},
	}
	for _, item := range biTemporalChunks {
		if err := br.IndexChunk(ctx, item.chunk, item.links); err != nil {
			t.Fatalf("IndexChunk(%s): %v", item.chunk.ChunkID, err)
		}
	}
	if err := st.SupersedeVectorChunk("adr:reorg-v1", "adr:reorg-v2", 2000); err != nil {
		t.Fatalf("SupersedeVectorChunk: %v", err)
	}
	br.InvalidateSlab()

	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2800})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-v2-compat-test", "2.0.0")
	facade.Register(srv, eng, facade.Options{})
	facade.RegisterCompatV1Tools(srv, eng, facade.Options{})
	return srv, eng, dbPath
}

func TestCompatV1Tools_RegistrationAndAnnotations(t *testing.T) {
	srv, eng, _ := buildCompatV2TestServer(t)

	if got := len(facade.ToolNames()); got != 7 {
		t.Fatalf("facade.ToolNames() len = %d, want 7", got)
	}
	if got := len(facade.CompatV1ToolNames()); got != 3 {
		t.Fatalf("facade.CompatV1ToolNames() len = %d, want 3", got)
	}
	if got := len(srv.ListTools()); got != 10 {
		t.Fatalf("registered tools = %d, want 10 (7 compact + 3 compat)", got)
	}

	for _, st := range facade.BuildCompatV1Tools(eng, facade.Options{}) {
		ann := st.Tool.Annotations
		if ann.ReadOnlyHint == nil || !*ann.ReadOnlyHint {
			t.Fatalf("compat tool %q missing ReadOnlyHint=true", st.Tool.Name)
		}
		if ann.DestructiveHint == nil || *ann.DestructiveHint {
			t.Fatalf("compat tool %q expected DestructiveHint=false", st.Tool.Name)
		}
		if ann.IdempotentHint == nil || !*ann.IdempotentHint {
			t.Fatalf("compat tool %q expected IdempotentHint=true", st.Tool.Name)
		}
	}
}

func TestCompatV1Tools_GetForTaskV2(t *testing.T) {
	srv, _, _ := buildCompatV2TestServer(t)

	// Missing argument returns tool error.
	errRes := callFacadeTool(t, srv, facade.CompatToolGetForTaskV2, map[string]any{})
	if !errRes.IsError {
		t.Fatalf("expected IsError on empty task")
	}

	// Grounded task query via "prompt" alias + "max_tokens".
	res := callFacadeTool(t, srv, facade.CompatToolGetForTaskV2, map[string]any{
		"prompt":     "(*TxPool).ReorgReset",
		"max_tokens": float64(2400),
	})
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res.Content)
	}
	var payload struct {
		SchemaVersion string                    `json:"schema_version"`
		Engine        string                    `json:"engine"`
		CKX1          string                    `json:"ckx1"`
		Abstained     bool                      `json:"abstained"`
		QueryKind     string                    `json:"query_kind"`
		CoreSymbols   []model.Symbol            `json:"core_symbols"`
		Edges         []composer.EdgeSummary    `json:"edges"`
		Alerts        []composer.AlertItem      `json:"alerts"`
		Constraints   []composer.ConstraintItem `json:"constraints"`
		UsedTokens    int                       `json:"used_tokens"`
	}
	raw := res.Content[0].(mcp.TextContent).Text
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("unmarshal get_for_task_v2 JSON: %v\n%s", err, raw)
	}
	if payload.SchemaVersion != facade.CompatSchemaVersion || payload.Engine != "v2" {
		t.Fatalf("unexpected schema_version/engine: %+v", payload)
	}
	if payload.Abstained {
		t.Fatalf("expected grounded non-abstained response")
	}
	if !strings.HasPrefix(payload.CKX1, "CKX1 ") {
		t.Fatalf("expected valid CKX1 prefix, got: %q", payload.CKX1)
	}
	if _, err := wire.Decode(payload.CKX1); err != nil {
		t.Fatalf("wire.Decode(ckx1): %v", err)
	}
	if len(payload.CoreSymbols) == 0 || len(payload.Edges) == 0 || len(payload.Alerts) == 0 || len(payload.Constraints) == 0 {
		t.Fatalf("expected non-empty core_symbols/edges/alerts/constraints, got core=%d edges=%d alerts=%d constraints=%d",
			len(payload.CoreSymbols), len(payload.Edges), len(payload.Alerts), len(payload.Constraints))
	}
	if payload.UsedTokens <= 0 {
		t.Fatalf("expected used_tokens > 0, got %d", payload.UsedTokens)
	}

	// Anti-leakage with before_unix=1500: future CR pr:200 and future chunks adr:reorg-v2 / adr:reorg-future must NOT leak.
	pastRes := callFacadeTool(t, srv, facade.CompatToolGetForTaskV2, map[string]any{
		"task":        "(*TxPool).ReorgReset",
		"before_unix": float64(1500),
	})
	pastRaw := pastRes.Content[0].(mcp.TextContent).Text
	if strings.Contains(pastRaw, "pr:200") || strings.Contains(pastRaw, "future_leak_cr") ||
		strings.Contains(pastRaw, "adr:reorg-v2") || strings.Contains(pastRaw, "adr:reorg-future") {
		t.Fatalf("before_unix=1500 leaked future records:\n%s", pastRaw)
	}
	if !strings.Contains(pastRaw, "adr:reorg-v1") || !strings.Contains(pastRaw, "pr:100") {
		t.Fatalf("before_unix=1500 missing historical records adr:reorg-v1 / pr:100:\n%s", pastRaw)
	}
}

func TestCompatV1Tools_SemanticSearch_And_BeforeUnix(t *testing.T) {
	srv, _, _ := buildCompatV2TestServer(t)

	errRes := callFacadeTool(t, srv, facade.CompatToolSemanticSearch, map[string]any{})
	if !errRes.IsError {
		t.Fatalf("expected IsError on empty intent")
	}

	decodeSearch := func(args map[string]any) struct {
		SchemaVersion string `json:"schema_version"`
		Engine        string `json:"engine"`
		Hits          []struct {
			ChunkID         string   `json:"chunk_id"`
			SourceKind      string   `json:"source_kind"`
			Title           string   `json:"title"`
			SourcePath      string   `json:"source_path"`
			Score           float64  `json:"score"`
			LinkedSymbolIDs []string `json:"linked_symbol_ids"`
			DriftStatus     string   `json:"drift_status"`
		} `json:"hits"`
		Abstained  bool   `json:"abstained"`
		Confidence string `json:"confidence"`
	} {
		res := callFacadeTool(t, srv, facade.CompatToolSemanticSearch, args)
		if res.IsError {
			t.Fatalf("semantic_search error: %+v", res.Content)
		}
		var out struct {
			SchemaVersion string `json:"schema_version"`
			Engine        string `json:"engine"`
			Hits          []struct {
				ChunkID         string   `json:"chunk_id"`
				SourceKind      string   `json:"source_kind"`
				Title           string   `json:"title"`
				SourcePath      string   `json:"source_path"`
				Score           float64  `json:"score"`
				LinkedSymbolIDs []string `json:"linked_symbol_ids"`
				DriftStatus     string   `json:"drift_status"`
			} `json:"hits"`
			Abstained  bool   `json:"abstained"`
			Confidence string `json:"confidence"`
		}
		raw := res.Content[0].(mcp.TextContent).Text
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal semantic_search: %v\n%s", err, raw)
		}
		return out
	}

	// At t=1500: adr:reorg-v1 is active, adr:reorg-v2 and adr:reorg-future must NOT leak.
	past := decodeSearch(map[string]any{
		"intent":      "tipCache reorg policy",
		"k":           float64(5),
		"before_unix": float64(1500),
	})
	if past.Abstained || len(past.Hits) == 0 {
		t.Fatalf("expected non-abstained hits at before_unix=1500, got %+v", past)
	}
	seenPast := map[string]bool{}
	for _, h := range past.Hits {
		seenPast[h.ChunkID] = true
		if h.SourceKind == "" || h.Title == "" || h.SourcePath == "" || h.DriftStatus == "" || h.Score <= 0 {
			t.Fatalf("incomplete semantic hit fields: %+v", h)
		}
		if len(h.LinkedSymbolIDs) == 0 {
			t.Fatalf("expected linked_symbol_ids on %s", h.ChunkID)
		}
	}
	if !seenPast["adr:reorg-v1"] || seenPast["adr:reorg-v2"] || seenPast["adr:reorg-future"] {
		t.Fatalf("before_unix=1500 temporal leakage/mismatch: %v", seenPast)
	}

	// At t=2500: adr:reorg-v2 is active, superseded v1 and future v3 are excluded.
	mid := decodeSearch(map[string]any{
		"query":       "tipCache reorg policy",
		"limit":       float64(5),
		"before_unix": float64(2500),
	})
	seenMid := map[string]bool{}
	for _, h := range mid.Hits {
		seenMid[h.ChunkID] = true
	}
	if seenMid["adr:reorg-v1"] || !seenMid["adr:reorg-v2"] || seenMid["adr:reorg-future"] {
		t.Fatalf("before_unix=2500 expected only adr:reorg-v2, got: %v", seenMid)
	}
}

func TestCompatV1Tools_ChangeHistory_And_BeforeUnix(t *testing.T) {
	srv, _, _ := buildCompatV2TestServer(t)

	errRes := callFacadeTool(t, srv, facade.CompatToolChangeHistory, map[string]any{})
	if !errRes.IsError {
		t.Fatalf("expected IsError on empty target")
	}

	decodeHistory := func(args map[string]any) (string, struct {
		CKX1        string                    `json:"ckx1"`
		Abstained   bool                      `json:"abstained"`
		Constraints []composer.ConstraintItem `json:"constraints"`
		History     []composer.ConstraintItem `json:"history"`
	}) {
		res := callFacadeTool(t, srv, facade.CompatToolChangeHistory, args)
		if res.IsError {
			t.Fatalf("change_history error: %+v", res.Content)
		}
		raw := res.Content[0].(mcp.TextContent).Text
		var out struct {
			CKX1        string                    `json:"ckx1"`
			Abstained   bool                      `json:"abstained"`
			Constraints []composer.ConstraintItem `json:"constraints"`
			History     []composer.ConstraintItem `json:"history"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal change_history: %v\n%s", err, raw)
		}
		return raw, out
	}

	// Unbounded latest view: pr:100, pr:200, and active adr:reorg-v2 present; superseded adr:reorg-v1 excluded.
	latestRaw, latest := decodeHistory(map[string]any{"target": "(*TxPool).ReorgReset"})
	if latest.Abstained || len(latest.Constraints) == 0 || len(latest.History) < 2 {
		t.Fatalf("unexpected latest change_history: %+v", latest)
	}
	if _, err := wire.Decode(latest.CKX1); err != nil {
		t.Fatalf("wire.Decode(latest.CKX1): %v", err)
	}
	if strings.Contains(latestRaw, "adr:reorg-v1") {
		t.Fatalf("superseded adr:reorg-v1 should not appear in unbounded latest view:\n%s", latestRaw)
	}

	// Bi-temporal anti-leakage at before_unix=1500: pr:100 and adr:reorg-v1 only!
	pastRaw, past := decodeHistory(map[string]any{
		"symbol":      "(*TxPool).ReorgReset",
		"before_unix": float64(1500),
	})
	if past.Abstained {
		t.Fatalf("unexpected abstention at before_unix=1500")
	}
	if strings.Contains(pastRaw, "pr:200") || strings.Contains(pastRaw, "future_leak_cr") ||
		strings.Contains(pastRaw, "adr:reorg-v2") || strings.Contains(pastRaw, "adr:reorg-future") {
		t.Fatalf("before_unix=1500 leaked future constraints/history:\n%s", pastRaw)
	}
	if !strings.Contains(pastRaw, "pr:100") || !strings.Contains(pastRaw, "adr:reorg-v1") {
		t.Fatalf("before_unix=1500 missing pr:100 or adr:reorg-v1:\n%s", pastRaw)
	}
	if _, err := wire.Decode(past.CKX1); err != nil {
		t.Fatalf("wire.Decode(past.CKX1): %v", err)
	}
}
