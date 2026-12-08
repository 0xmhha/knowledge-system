package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/0xmhha/knowledge-system/internal/vector/build"
	"github.com/0xmhha/knowledge-system/internal/vector/embed/mock"
	"github.com/0xmhha/knowledge-system/internal/vector/query"
	"github.com/0xmhha/knowledge-system/internal/vector/store/sqlitevec"
)

// buildSample mirrors the helper in internal/query: it indexes
// testdata/sample with the mock embedder so MCP handlers have a real
// engine to talk to.
func buildSample(t *testing.T) *query.Engine {
	t.Helper()
	srcAbs, err := filepath.Abs(filepath.Join("..", "..", "..", "vector", "testdata", "sample"))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	if _, err := build.Run(context.Background(), build.Options{
		SrcRoot:  srcAbs,
		OutDir:   outDir,
		Embedder: mock.Default(),
		Now:      func() time.Time { return time.Unix(0, 0).UTC() },
	}); err != nil {
		t.Fatalf("build: %v", err)
	}
	eng, err := query.Open(outDir, mock.Default())
	if err != nil {
		t.Fatalf("query.Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func callRequest(name string, args map[string]any) mcpgo.CallToolRequest {
	return mcpgo.CallToolRequest{
		Params: mcpgo.CallToolParams{Name: name, Arguments: args},
	}
}

// textContent extracts the first text content from a CallToolResult.
// The result's Content slice is []mcp.Content (interface); for our
// jsonResult helper the entry is *mcp.TextContent.
func textContent(t *testing.T, res *mcpgo.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("nil result")
	}
	if len(res.Content) == 0 {
		t.Fatal("empty result content")
	}
	tc, ok := res.Content[0].(mcpgo.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestSemanticSearchHandlerReturnsJSON(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	res, err := s.handleSemanticSearch(context.Background(),
		callRequest("cks.context.semantic_search", map[string]any{
			"intent": "TCP socket bind on port",
			"k":      float64(3),
		}))
	if err != nil {
		t.Fatalf("handleSemanticSearch: %v", err)
	}
	body := textContent(t, res)

	var decoded query.Response
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("decode response: %v\n%s", err, body)
	}
	if len(decoded.Hits) == 0 {
		t.Fatal("expected at least one hit")
	}
	// Acceptance signal: server.go appears in the citations.
	var found bool
	for _, h := range decoded.Hits {
		if h.Citation.File == "server.go" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected server.go in hits, got: %+v", decoded.Hits)
	}
}

func TestSemanticSearchHandlerRequiresIntent(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	res, err := s.handleSemanticSearch(context.Background(),
		callRequest("cks.context.semantic_search", map[string]any{}))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if !res.IsError {
		t.Errorf("expected IsError=true for missing intent")
	}
}

func TestLegacySearchErrorsHaveStableCompletionCodes(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"candidate limit", "incomplete", fmt.Errorf("store search: %w", sqlitevec.ErrSearchIncomplete)},
		{"missing vector", "incomplete", fmt.Errorf("store search: %w", sqlitevec.ErrIncompleteIndex)},
		{"timeout", "incomplete", context.DeadlineExceeded},
		{"cancel", "cancelled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := searchErrorResult("semantic_search", tc.err)
			if !res.IsError || !strings.HasPrefix(textContent(t, res), "code="+tc.code+" ") {
				t.Fatalf("legacy consumer could mistake failure for success: %+v", res)
			}
		})
	}
}

func TestVectorSearchHandlerRejectsCancelledRequest(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := s.handleVectorSearch(ctx,
		callRequest("cks.context.vector_search", map[string]any{"vector_json": "[1,0,0,0]"}))
	if err != nil || !res.IsError || !strings.HasPrefix(textContent(t, res), "code=cancelled ") {
		t.Fatalf("cancelled MCP search looked complete: result=%+v err=%v", res, err)
	}
}

func TestSearchHandlersRejectOversizedKInsteadOfUsingDefault(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	for _, tc := range []struct {
		name string
		call func() (*mcpgo.CallToolResult, error)
	}{
		{"semantic", func() (*mcpgo.CallToolResult, error) {
			return s.handleSemanticSearch(context.Background(), callRequest("cks.context.semantic_search",
				map[string]any{"intent": "alpha", "k": float64(1e100)}))
		}},
		{"vector", func() (*mcpgo.CallToolResult, error) {
			return s.handleVectorSearch(context.Background(), callRequest("cks.context.vector_search",
				map[string]any{"vector_json": "[1,0,0,0]", "k": float64(1e100)}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.call()
			if err != nil || !res.IsError || !strings.HasPrefix(textContent(t, res), "code=incomplete ") {
				t.Fatalf("oversized K became normal search: result=%+v err=%v", res, err)
			}
		})
	}
}

func TestHealthHandlerReportsManifest(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	res, err := s.handleHealth(context.Background(),
		callRequest("cks.ops.health", nil))
	if err != nil {
		t.Fatalf("handleHealth: %v", err)
	}
	body := textContent(t, res)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	if m["server"] != "ckv" {
		t.Errorf("expected server=ckv, got %v", m["server"])
	}
	// chunk_count comes from manifest; should be > 0 after a build.
	if v, _ := m["chunk_count"].(float64); v <= 0 {
		t.Errorf("expected chunk_count > 0, got %v", m["chunk_count"])
	}
	if v, _ := m["embedding_model"].(string); v == "" {
		t.Errorf("expected embedding_model populated, got %q", v)
	}
}

func TestHealthHandlerReportsEmbedderStatus(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	res, err := s.handleHealth(context.Background(),
		callRequest("cks.ops.health", nil))
	if err != nil {
		t.Fatalf("handleHealth: %v", err)
	}
	body := textContent(t, res)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}

	// embedder object (CKV-6 expansion): name + dimension + status.
	emb, ok := m["embedder"].(map[string]any)
	if !ok {
		t.Fatalf("embedder block missing or wrong shape: %v", m["embedder"])
	}
	if name, _ := emb["name"].(string); name == "" {
		t.Errorf("embedder.name should not be empty")
	}
	if dim, _ := emb["dimension"].(float64); dim <= 0 {
		t.Errorf("embedder.dimension should be >0, got %v", emb["dimension"])
	}
	// buildSample uses the mock embedder → status should be "stub" so
	// cks can render a degraded indicator without inspecting the name.
	if got, _ := emb["status"].(string); got != "stub" {
		t.Errorf("embedder.status: got %q, want %q for mock embedder", got, "stub")
	}
	// provider and model_dir are optional; they only appear for
	// embedders that implement the duck-typed interfaces. Mock does
	// not, so both should be absent (or empty string).
	if v, present := emb["provider"]; present {
		if s, _ := v.(string); s != "" {
			t.Errorf("embedder.provider should be empty for mock, got %q", s)
		}
	}

	// index object: chunk_count + last_built_at duplicated from manifest
	// so cks can read everything index-side under one key.
	idx, ok := m["index"].(map[string]any)
	if !ok {
		t.Fatalf("index block missing or wrong shape: %v", m["index"])
	}
	if c, _ := idx["chunk_count"].(float64); c <= 0 {
		t.Errorf("index.chunk_count should be >0, got %v", idx["chunk_count"])
	}
}

func TestGetFreshnessHandlerExecutes(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	res, err := s.handleGetFreshness(context.Background(),
		callRequest("cks.ops.get_freshness", nil))
	if err != nil {
		t.Fatalf("handleGetFreshness: %v", err)
	}
	body := textContent(t, res)
	// The handler may return a warning when src_root isn't a git repo;
	// what matters here is that it returns a parseable JSON payload
	// with the expected shape.
	var report map[string]any
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	if _, ok := report["indexed_head"]; !ok {
		t.Errorf("freshness response missing indexed_head: %s", body)
	}
}

// CKV-7: every tool response must carry a top-level schema_version
// string so downstream consumers (cks) can detect breaking changes
// instead of silently misparsing.
func TestAllToolResponsesCarrySchemaVersion(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	ctx := context.Background()

	cases := []struct {
		name string
		call func() (*mcpgo.CallToolResult, error)
	}{
		{"semantic_search", func() (*mcpgo.CallToolResult, error) {
			return s.handleSemanticSearch(ctx, callRequest("cks.context.semantic_search",
				map[string]any{"intent": "schema check"}))
		}},
		{"health", func() (*mcpgo.CallToolResult, error) {
			return s.handleHealth(ctx, callRequest("cks.ops.health", nil))
		}},
		{"warmup", func() (*mcpgo.CallToolResult, error) {
			return s.handleWarmup(ctx, callRequest("cks.ops.warmup", nil))
		}},
		{"get_freshness", func() (*mcpgo.CallToolResult, error) {
			return s.handleGetFreshness(ctx, callRequest("cks.ops.get_freshness", nil))
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.call()
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			body := textContent(t, res)
			var m map[string]any
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				t.Fatalf("decode: %v: %s", err, body)
			}
			sv, ok := m["schema_version"].(string)
			if !ok || sv == "" {
				t.Errorf("schema_version missing or empty in %s response: %s", tc.name, body)
			}
			if sv != ResponseSchemaVersion {
				t.Errorf("%s schema_version=%q, want %q", tc.name, sv, ResponseSchemaVersion)
			}
		})
	}
}

func TestServerConstructs(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	if s == nil || s.Underlying() == nil {
		t.Fatal("NewServer must produce a non-nil server with a non-nil MCPServer")
	}
}

func TestWarmupHandlerReportsReadyAndDuration(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	res, err := s.handleWarmup(context.Background(),
		callRequest("cks.ops.warmup", nil))
	if err != nil {
		t.Fatalf("handleWarmup: %v", err)
	}
	body := textContent(t, res)
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	if ready, _ := m["ready"].(bool); !ready {
		t.Errorf("ready should be true on mock embedder, got %v (body=%s)", m["ready"], body)
	}
	if _, ok := m["duration_ms"]; !ok {
		t.Error("expected duration_ms in warmup response")
	}
	if _, ok := m["embedder"].(map[string]any); !ok {
		t.Errorf("expected embedder object in warmup response, got %T", m["embedder"])
	}
	if _, hasErr := m["error"]; hasErr {
		t.Errorf("error key should be absent on success, got %v", m["error"])
	}
}

// CKV-4: a panic inside a tool handler must not crash the process.
// Without WithRecovery, the panic would unwind past the MCP dispatcher
// and ServeStdio, the OS would close stdout, and cks (subprocess
// caller) would see "transport closed" mid-eval. With WithRecovery
// installed in NewServer, the same panic surfaces as a normal MCP
// error response and the server stays alive.
func TestServerRecoversFromHandlerPanic(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)

	// Register a tool that always panics. Uses Underlying() because
	// ckv's own handlers do nil checks and won't panic on bad input —
	// we need a deliberate panic to exercise the recovery path.
	s.Underlying().AddTool(
		mcpgo.NewTool("test.panic"),
		func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			panic("intentional panic for CKV-4 verification")
		},
	)

	resp := s.Underlying().HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {"name": "test.panic"}
	}`))

	errResp, ok := resp.(mcpgo.JSONRPCError)
	if !ok {
		t.Fatalf("expected JSONRPCError on panicking handler, got %T (%v)", resp, resp)
	}
	if !strings.Contains(errResp.Error.Message, "panic recovered") {
		t.Errorf("expected message to contain 'panic recovered', got %q", errResp.Error.Message)
	}
	if !strings.Contains(errResp.Error.Message, "intentional panic") {
		t.Errorf("expected message to relay the panic value, got %q", errResp.Error.Message)
	}

	// Sanity: a second call (on an unrelated tool) should still work,
	// confirming the server didn't terminate.
	follow := s.Underlying().HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0",
		"id": 2,
		"method": "tools/call",
		"params": {"name": "cks.ops.health"}
	}`))
	if _, isErr := follow.(mcpgo.JSONRPCError); isErr {
		t.Errorf("post-panic health call returned error, server may have been disturbed: %v", follow)
	}
}

func TestRerankTool(t *testing.T) {
	eng := buildSample(t)
	s := NewServer(eng)
	ctx := context.Background()

	// 1. Validate required parameters & invalid JSON handling.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"missing_intent", map[string]any{"chunk_ids_json": `["a"]`}},
		{"missing_chunk_ids", map[string]any{"intent": "TCP socket"}},
		{"invalid_json", map[string]any{"intent": "TCP socket", "chunk_ids_json": `{not-json`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.handleRerank(ctx, callRequest("cks.context.rerank", tc.args))
			if err != nil {
				t.Fatalf("handleRerank: %v", err)
			}
			if !res.IsError {
				t.Fatalf("expected IsError=true for %s, got %s", tc.name, textContent(t, res))
			}
		})
	}

	// 2. Collect real chunk IDs via keyword_search (some unrelated, some matching "TCP socket bind").
	kwA, err := s.handleKeywordSearch(ctx, callRequest("cks.context.keyword_search", map[string]any{
		"query": "cache",
		"k":     float64(3),
	}))
	if err != nil || kwA.IsError {
		t.Fatalf("keyword_search cache: err=%v res=%+v", err, kwA)
	}
	kwB, err := s.handleKeywordSearch(ctx, callRequest("cks.context.keyword_search", map[string]any{
		"query": "TCP socket",
		"k":     float64(3),
	}))
	if err != nil || kwB.IsError {
		t.Fatalf("keyword_search TCP socket: err=%v res=%+v", err, kwB)
	}

	extractIDs := func(res *mcpgo.CallToolResult) []string {
		var m map[string]any
		if err := json.Unmarshal([]byte(textContent(t, res)), &m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		hits, _ := m["hits"].([]any)
		var out []string
		for _, h := range hits {
			hm, _ := h.(map[string]any)
			if id, _ := hm["chunk_id"].(string); id != "" {
				out = append(out, id)
			}
		}
		return out
	}

	cacheIDs := extractIDs(kwA)
	tcpIDs := extractIDs(kwB)
	if len(cacheIDs) == 0 || len(tcpIDs) == 0 {
		t.Fatalf("expected sample corpus to return hits for cache (%d) and TCP socket (%d)", len(cacheIDs), len(tcpIDs))
	}

	// Put unrelated cache chunk IDs FIRST, and TCP socket chunk IDs LAST to verify BM25 reranking promotes TCP socket chunk!
	var ordered []string
	seen := make(map[string]bool)
	for _, id := range append(append([]string(nil), cacheIDs...), tcpIDs...) {
		if !seen[id] {
			seen[id] = true
			ordered = append(ordered, id)
		}
	}
	idsJSON, _ := json.Marshal(ordered)

	rerankRes, err := s.handleRerank(ctx, callRequest("cks.context.rerank", map[string]any{
		"intent":         "TCP socket bind on port",
		"chunk_ids_json": string(idsJSON),
	}))
	if err != nil {
		t.Fatalf("handleRerank: %v", err)
	}
	if rerankRes.IsError {
		t.Fatalf("handleRerank returned error: %s", textContent(t, rerankRes))
	}

	var decoded struct {
		SchemaVersion string      `json:"schema_version"`
		Intent        string      `json:"intent"`
		Count         int         `json:"count"`
		Hits          []query.Hit `json:"hits"`
	}
	body := textContent(t, rerankRes)
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("decode rerank response: %v\n%s", err, body)
	}
	if decoded.SchemaVersion != ResponseSchemaVersion {
		t.Fatalf("schema_version = %q, want %q", decoded.SchemaVersion, ResponseSchemaVersion)
	}
	if decoded.Count != len(ordered) || len(decoded.Hits) != len(ordered) {
		t.Fatalf("count/hits mismatch: count=%d len=%d want=%d", decoded.Count, len(decoded.Hits), len(ordered))
	}
	if decoded.Hits[0].Score.BM25Score <= 0 {
		t.Fatalf("expected top hit BM25Score > 0, got %+v", decoded.Hits[0].Score)
	}
	if decoded.Hits[0].Score.HybridRank != 1 {
		t.Fatalf("expected top hit HybridRank=1, got %d", decoded.Hits[0].Score.HybridRank)
	}
	// Top hit must be one of the TCP hits (from server.go), not the first-passed cache distractor.
	isTCPTop := false
	for _, id := range tcpIDs {
		if decoded.Hits[0].ChunkID == id {
			isTCPTop = true
			break
		}
	}
	if !isTCPTop {
		t.Fatalf("expected a TCP socket chunk ranked #1 after rerank, got %s (%s)", decoded.Hits[0].ChunkID, decoded.Hits[0].Citation.File)
	}
}
