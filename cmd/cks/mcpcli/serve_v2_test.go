package mcpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	v2vector "github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

func buildTempV2DB(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "graph_v2.db")
	st, err := v2sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("v2sqlite.Open(%s): %v", dbPath, err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "serve-v2-test", false)
	if err != nil {
		_ = st.Close()
		t.Fatalf("BeginViewGen: %v", err)
	}

	src := "package demo\n\nfunc ServeCheck() int { return 42 }\n"
	fID := identity.FileID(vg, "pkg/demo/serve.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fID, ViewGen: vg, FilePath: "pkg/demo/serve.go", Language: "go", Layer: model.LayerProduction, Content: []byte(src)},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	postings := make(map[[3]byte][]uint32)
	low := strings.ToLower(src)
	for i := 0; i <= len(low)-3; i++ {
		tri := [3]byte{low[i], low[i+1], low[i+2]}
		if len(postings[tri]) == 0 {
			postings[tri] = []uint32{0}
		}
	}
	var triRows []v2sqlite.FileTrigram
	for tri, ids := range postings {
		triRows = append(triRows, v2sqlite.FileTrigram{ViewGen: vg, Layer: 0, Trigram: tri, PostingRoaring: trigram.EncodePostings(ids)})
	}
	if err := st.InsertFileTrigrams(triRows); err != nil {
		_ = st.Close()
		t.Fatalf("InsertFileTrigrams: %v", err)
	}

	symID := "go:example.com/demo:ServeCheck"
	syms := []model.Symbol{
		{
			SymPK: identity.SymPK(symID), ViewGen: vg, SymbolID: symID,
			Language: "go", Kind: "callable", LangKind: "Function",
			Name: "ServeCheck", SimpleName: "ServeCheck", QualifiedName: "demo.ServeCheck",
			FileID: fID, StartLine: 3, EndLine: 3, Layer: model.LayerProduction,
			Provenance: model.TierCompilerVerified, Signature: "func ServeCheck() int",
		},
	}
	if err := st.InsertSymbols(syms); err != nil {
		_ = st.Close()
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertReachEntries(graph.ComputeReachIndex(vg, syms, nil, graph.DefaultReachOptions())); err != nil {
		_ = st.Close()
		t.Fatalf("InsertReachEntries: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		_ = st.Close()
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		_ = st.Close()
		t.Fatalf("PublishViewGen: %v", err)
	}

	br := v2vector.NewBridge(st, v2vector.NewLocalHashEmbedder(256))
	if err := br.IndexChunk(context.Background(), model.VectorChunk{
		ChunkID:     "doc:serve-check",
		SourceKind:  "doc",
		Language:    "go",
		Title:       "ServeCheck invariant",
		BodyText:    "ServeCheck must always return 42",
		SourcePath:  "pkg/demo/serve.go",
		Verified:    true,
		ValidFrom:   100,
		RecordedAt:  100,
		AuthorType:  "human_verified",
		DriftStatus: "fresh",
	}, []model.ChunkSymbolLink{
		{SymbolID: symID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("IndexChunk: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close writable v2 db: %v", err)
	}
	return dbPath
}

func TestServeV2_FlagDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	cmd := NewCmd("test-ver")

	if got, err := cmd.Flags().GetString("engine"); err != nil || got != "v2" {
		t.Fatalf("default --engine = %q, err=%v; want v2", got, err)
	}
	if got, err := cmd.Flags().GetString("mode"); err != nil || got != "cks" {
		t.Fatalf("default --mode = %q, err=%v; want cks", got, err)
	}
	if got, err := cmd.Flags().GetBool("compat-v1-tools"); err != nil || got {
		t.Fatalf("default --compat-v1-tools = %v, err=%v; want false", got, err)
	}
	if got, err := cmd.Flags().GetString("embedder"); err != nil || got != "auto" {
		t.Fatalf("default --embedder = %q, err=%v; want auto", got, err)
	}
	if got, err := cmd.Flags().GetString("embed-model"); err != nil || got != v2vector.DefaultOllamaModel {
		t.Fatalf("default --embed-model = %q, err=%v; want %q", got, err, v2vector.DefaultOllamaModel)
	}
	if got, err := cmd.Flags().GetInt("embed-dim"); err != nil || got != 0 {
		t.Fatalf("default --embed-dim = %d, err=%v; want 0", got, err)
	}
	if got, err := cmd.Flags().GetString("ollama-url"); err != nil || got != v2vector.DefaultOllamaEndpoint {
		t.Fatalf("default --ollama-url = %q, err=%v; want %q", got, err, v2vector.DefaultOllamaEndpoint)
	}

	// Reject invalid --engine values cleanly.
	badEngineCmd := NewCmd("")
	badEngineCmd.SetArgs([]string{"--engine=v3"})
	err := badEngineCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid --engine") {
		t.Fatalf("expected invalid --engine error, got %v", err)
	}

	// Reject invalid --mode values cleanly.
	badModeCmd := NewCmd("")
	badModeCmd.SetArgs([]string{"--mode=bogus"})
	err = badModeCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "unsupported engine mode") {
		t.Fatalf("expected unsupported engine mode error, got %v", err)
	}

	// Reject default (v2) without any DB path.
	noDBCmd := NewCmd("")
	noDBCmd.SetArgs([]string{})
	err = noDBCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "requires --v2-db") {
		t.Fatalf("expected missing db error, got %v", err)
	}

	// Reject conflicting --db and --v2-db paths.
	dbPath := buildTempV2DB(t, t.TempDir())
	conflictDBCmd := NewCmd("")
	conflictDBCmd.SetArgs([]string{"--db=" + dbPath, "--v2-db=/tmp/other_graph_v2.db"})
	err = conflictDBCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "cannot specify different paths") {
		t.Fatalf("expected conflicting --db/--v2-db error, got %v", err)
	}

	// Reject invalid --embedder on v2.
	badEmbCmd := NewCmd("")
	badEmbCmd.SetArgs([]string{"--db=" + dbPath, "--embedder=bogus"})
	err = badEmbCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid --embedder") {
		t.Fatalf("expected invalid --embedder error, got %v", err)
	}
}

func TestServeV2_InitServer_7And10Tools(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := buildTempV2DB(t, dir)

	// 1. Without --compat-v1-tools: exactly 7 compact CKX1 tools via --v2-db.
	srv7, cleanup7, err := initV2Server(v2ServeOptions{
		V2DBPath: dbPath,
		Embedder: "hash",
	})
	if err != nil {
		t.Fatalf("initV2Server(7 tools): %v", err)
	}
	defer func() {
		if cerr := cleanup7(); cerr != nil {
			t.Errorf("cleanup7: %v", cerr)
		}
	}()
	if got := len(srv7.ListTools()); got != 7 {
		t.Fatalf("7-tool mode registered %d tools, want 7", got)
	}
	for _, name := range facade.ToolNames() {
		if srv7.GetTool(name) == nil {
			t.Fatalf("missing compact tool %q", name)
		}
	}
	for _, cname := range facade.CompatV1ToolNames() {
		if srv7.GetTool(cname) != nil {
			t.Fatalf("compat tool %q should NOT be registered when --compat-v1-tools=false", cname)
		}
	}

	// 2. With --compat-v1-tools via --dataset fallback: 10 tools (7 + 3).
	srv10, cleanup10, err := initV2Server(v2ServeOptions{
		DatasetDir:    dir,
		Embedder:      "hash",
		CompatV1Tools: true,
	})
	if err != nil {
		t.Fatalf("initV2Server(10 tools via --dataset): %v", err)
	}
	defer func() {
		if cerr := cleanup10(); cerr != nil {
			t.Errorf("cleanup10: %v", cerr)
		}
	}()
	if got := len(srv10.ListTools()); got != 10 {
		t.Fatalf("compat mode registered %d tools, want 10", got)
	}
	for _, cname := range facade.CompatV1ToolNames() {
		if srv10.GetTool(cname) == nil {
			t.Fatalf("missing compat tool %q", cname)
		}
	}

	// 3. --ckg fallback pointing to graph_v2.db works as well.
	srvCKG, cleanupCKG, err := initV2Server(v2ServeOptions{
		CKGPath:  dbPath,
		Embedder: "hash",
	})
	if err != nil {
		t.Fatalf("initV2Server(--ckg fallback): %v", err)
	}
	if err := cleanupCKG(); err != nil {
		t.Fatalf("cleanupCKG: %v", err)
	}
	if len(srvCKG.ListTools()) != 7 {
		t.Fatalf("expected 7 tools via --ckg fallback")
	}

	// Execute a compat tool on srv10 to verify end-to-end query execution.
	req := mcp.CallToolRequest{}
	req.Params.Name = facade.CompatToolGetForTaskV2
	req.Params.Arguments = map[string]any{"task": "ServeCheck"}
	res, err := srv10.GetTool(facade.CompatToolGetForTaskV2).Handler(context.Background(), req)
	if err != nil || res.IsError {
		t.Fatalf("compat get_for_task_v2 failed: err=%v res=%+v", err, res)
	}
	txt := res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(txt, "ServeCheck") || !strings.Contains(txt, `"engine":"v2"`) {
		t.Fatalf("unexpected get_for_task_v2 payload: %s", txt)
	}
}

func TestServeV2_CommandFlagParsingAndStdioRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := buildTempV2DB(t, dir)

	// Send MCP initialize + tools/list over stdio pipes to NewCmd with --engine=v2 --compat-v1-tools.
	inReader, inWriter := io.Pipe()
	var outBuf bytes.Buffer

	cmd := NewCmd("v2-test")
	cmd.SetIn(inReader)
	cmd.SetOut(&outBuf)
	cmd.SetArgs([]string{
		"--engine=v2",
		"--v2-db=" + dbPath,
		"--embedder=hash",
		"--compat-v1-tools",
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(context.Background())
	}()

	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}` + "\n"
	listReq := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n"
	if _, err := io.WriteString(inWriter, initReq+listReq); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = inWriter.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("cmd.ExecuteContext: %v", err)
	}

	scanner := bufio.NewScanner(&outBuf)
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	foundList := false
	for scanner.Scan() {
		line := scanner.Bytes()
		var probe struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(line, &probe); err == nil && probe.ID == 2 {
			if err := json.Unmarshal(line, &listResp); err != nil {
				t.Fatalf("unmarshal tools/list response: %v", err)
			}
			foundList = true
		}
	}
	if !foundList {
		t.Fatalf("did not receive tools/list response; stdout:\n%s", outBuf.String())
	}
	if len(listResp.Result.Tools) != 10 {
		t.Fatalf("tools/list count = %d, want 10", len(listResp.Result.Tools))
	}
}

func TestServeV2_EnableGovernanceTools_StdioRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := buildTempV2DB(t, dir)

	inReader, inWriter := io.Pipe()
	var outBuf bytes.Buffer

	cmd := NewCmd("v2-gov-test")
	cmd.SetIn(inReader)
	cmd.SetOut(&outBuf)
	cmd.SetArgs([]string{
		"--engine=v2",
		"--v2-db=" + dbPath,
		"--embedder=hash",
		"--enable-governance-tools",
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(context.Background())
	}()

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_check_intent_conflict","arguments":{"symbol_ids":["go:example.com/demo:ServeCheck"],"proposed_summary":"change ServeCheck return value from 42"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_record_decision","arguments":{"title":"Quarantined ServeCheck ABI rule","body_text":"ServeCheck must keep returning 42 for ABI stability.","rationale_slot":"constraint","symbol_ids":["go:example.com/demo:ServeCheck"],"proposer":"stdio-test"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_rationale","arguments":{"target":"ServeCheck","format":"json"}}}`,
	}
	if _, err := io.WriteString(inWriter, strings.Join(reqs, "\n")+"\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = inWriter.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("cmd.ExecuteContext: %v", err)
	}

	type rpcToolCallResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	byID := make(map[int][]byte)
	scanner := bufio.NewScanner(&outBuf)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		var probe struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(line, &probe); err == nil && probe.ID != 0 {
			byID[probe.ID] = line
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan stdout: %v", err)
	}

	// Verify id=2 tools/list returns 10 tools (7 read-only + 3 governance).
	listLine, ok := byID[2]
	if !ok {
		t.Fatalf("missing tools/list response; stdout:\n%s", outBuf.String())
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listLine, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 10 {
		t.Fatalf("tools/list count = %d, want 10", len(listResp.Result.Tools))
	}
	toolSet := make(map[string]bool, len(listResp.Result.Tools))
	for _, tl := range listResp.Result.Tools {
		toolSet[tl.Name] = true
	}
	for _, want := range append(facade.ToolNames(), facade.GovernanceToolNames()...) {
		if !toolSet[want] {
			t.Fatalf("tools/list missing expected tool %q (got=%v)", want, toolSet)
		}
	}

	// Verify id=3 code_check_intent_conflict finds doc:serve-check warning.
	conflictLine, ok := byID[3]
	if !ok {
		t.Fatalf("missing code_check_intent_conflict response; stdout:\n%s", outBuf.String())
	}
	var conflictRPC rpcToolCallResp
	if err := json.Unmarshal(conflictLine, &conflictRPC); err != nil {
		t.Fatalf("unmarshal conflict rpc: %v", err)
	}
	if conflictRPC.Error != nil || conflictRPC.Result.IsError || len(conflictRPC.Result.Content) == 0 {
		t.Fatalf("code_check_intent_conflict failed: %s", string(conflictLine))
	}
	var conflictPayload struct {
		ConflictCount int `json:"conflict_count"`
		Warnings      []struct {
			ChunkID string `json:"chunk_id"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(conflictRPC.Result.Content[0].Text), &conflictPayload); err != nil {
		t.Fatalf("unmarshal conflict payload: %v", err)
	}
	if conflictPayload.ConflictCount == 0 || conflictPayload.Warnings[0].ChunkID != "doc:serve-check" {
		t.Fatalf("expected doc:serve-check conflict warning, got %+v", conflictPayload)
	}

	// Verify id=4 code_record_decision stages in quarantine (pending, active_in_retrieval=false).
	recLine, ok := byID[4]
	if !ok {
		t.Fatalf("missing code_record_decision response; stdout:\n%s", outBuf.String())
	}
	var recRPC rpcToolCallResp
	if err := json.Unmarshal(recLine, &recRPC); err != nil {
		t.Fatalf("unmarshal record_decision rpc: %v", err)
	}
	if recRPC.Error != nil || recRPC.Result.IsError || len(recRPC.Result.Content) == 0 {
		t.Fatalf("code_record_decision failed: %s", string(recLine))
	}
	var recPayload struct {
		DecisionID        string `json:"decision_id"`
		Status            string `json:"status"`
		Quarantined       bool   `json:"quarantined"`
		ActiveInRetrieval bool   `json:"active_in_retrieval"`
	}
	if err := json.Unmarshal([]byte(recRPC.Result.Content[0].Text), &recPayload); err != nil {
		t.Fatalf("unmarshal record_decision payload: %v", err)
	}
	if recPayload.DecisionID == "" || recPayload.Status != "pending" || !recPayload.Quarantined || recPayload.ActiveInRetrieval {
		t.Fatalf("unexpected quarantine payload: %+v", recPayload)
	}

	// Verify id=5 code_rationale does NOT leak the quarantined decision before human approval.
	ratLine, ok := byID[5]
	if !ok {
		t.Fatalf("missing code_rationale response; stdout:\n%s", outBuf.String())
	}
	var ratRPC rpcToolCallResp
	if err := json.Unmarshal(ratLine, &ratRPC); err != nil {
		t.Fatalf("unmarshal code_rationale rpc: %v", err)
	}
	if ratRPC.Error != nil || ratRPC.Result.IsError || len(ratRPC.Result.Content) == 0 {
		t.Fatalf("code_rationale failed: %s", string(ratLine))
	}
	if strings.Contains(ratRPC.Result.Content[0].Text, recPayload.DecisionID) {
		t.Fatalf("quarantined decision %q leaked into code_rationale before approval", recPayload.DecisionID)
	}
}

func TestServeV2_AutoEmbedderAndCurrentSymlink(t *testing.T) {
	t.Parallel()
	ds := t.TempDir()
	verDir := filepath.Join(ds, "v1")
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantDB := buildTempV2DB(t, verDir)
	if err := os.Symlink("v1", filepath.Join(ds, "current")); err != nil {
		t.Fatal(err)
	}

	resolved, _, err := resolveV2DBPath(v2ServeOptions{DatasetDir: ds})
	if err != nil {
		t.Fatalf("resolveV2DBPath(current symlink): %v", err)
	}
	evalWant, _ := filepath.EvalSymlinks(wantDB)
	if resolved != evalWant {
		t.Fatalf("resolved = %q, want %q", resolved, evalWant)
	}

	// Serve via --dataset <ds> and --embedder auto: auto-detects local-hash-v1 (256d)
	// and serves code_workspace over stdio cleanly.
	var inBuf bytes.Buffer
	inBuf.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"auto-test","version":"1.0"}}}` + "\n")
	inBuf.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	inBuf.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_workspace","arguments":{"format":"json"}}}` + "\n")

	var outBuf bytes.Buffer
	if err := runV2(context.Background(), v2ServeOptions{
		DatasetDir:  ds,
		Embedder:    "auto",
		EmbedderSet: true,
	}, &inBuf, &outBuf); err != nil {
		t.Fatalf("runV2(--embedder=auto, --dataset=current): %v", err)
	}

	found := false
	sc := bufio.NewScanner(&outBuf)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var env struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(line, &env); err == nil && env.ID == 2 {
			if !strings.Contains(string(env.Result), `"view_gen":1`) && !strings.Contains(string(env.Result), `\"view_gen\":1`) {
				t.Fatalf("expected view_gen 1 in code_workspace result, got %s", string(env.Result))
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing code_workspace reply; stdout:\n%s", outBuf.String())
	}
}

func buildHybridGoRepoDB(t *testing.T) string {
	t.Helper()
	repoDir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/tsdemo\n\ngo 1.25.0\n",
		"main.go": `package main

import "example.com/tsdemo/svc"

func main() {
	_ = svc.RunTask("ok")
}
`,
		"svc/task.go": `package svc

// RunTask executes a task and calls FormatTask.
func RunTask(id string) string {
	return FormatTask(id)
}

func FormatTask(id string) string {
	return "task:" + id
}
`,
		"docs/ADR-001.md": `# ADR-001: Task Invariant

Linked-Symbols: RunTask

RunTask must always delegate formatting to FormatTask.
`,
	}
	for rel, content := range files {
		abs := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", abs, err)
		}
	}

	dbPath := filepath.Join(t.TempDir(), "hybrid.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:       repoDir,
		DBPath:        dbPath,
		Mode:          cks.ModeHybrid.String(),
		Languages:     []string{"go"},
		ForceCold:     true,
		WithKnowledge: true,
		Embedder:      "hash",
		EmbedDim:      64,
	}); err != nil {
		t.Fatalf("v2build.Run(hybrid): %v", err)
	}
	return dbPath
}

func buildStandaloneDocsDB(t *testing.T) string {
	t.Helper()
	docsDir := t.TempDir()
	docPath := filepath.Join(docsDir, "ARCHITECTURE.md")
	docContent := `# System Architecture

## Consensus Safety

Consensus finality requires deterministic quorum verification before committing state.
`
	if err := os.WriteFile(docPath, []byte(docContent), 0o644); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "docs.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:        docsDir,
		DBPath:         dbPath,
		Mode:           cks.ModeVectorOnly.String(),
		StandaloneDocs: true,
		ForceCold:      true,
		WithKnowledge:  true,
		Embedder:       "hash",
		EmbedDim:       64,
	}); err != nil {
		t.Fatalf("v2build.Run(standalone docs): %v", err)
	}
	return dbPath
}

type stdioRPCResp struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func executeStdioRequests(t *testing.T, cmd *cobra.Command, args []string, reqs []string) map[int]stdioRPCResp {
	t.Helper()
	inR, inW := io.Pipe()
	var outBuf bytes.Buffer
	cmd.SetIn(inR)
	cmd.SetOut(&outBuf)
	cmd.SetArgs(args)

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(context.Background())
	}()

	payload := strings.Join(reqs, "\n") + "\n"
	if _, err := io.WriteString(inW, payload); err != nil {
		t.Fatalf("write stdio requests: %v", err)
	}
	_ = inW.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("cmd.ExecuteContext(%v): %v", args, err)
	}

	out := make(map[int]stdioRPCResp)
	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var resp stdioRPCResp
		if err := json.Unmarshal(line, &resp); err == nil && resp.ID != 0 {
			out[resp.ID] = resp
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stdout: %v", err)
	}
	return out
}

func extractToolNames(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var payload struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal tools/list result: %v (raw=%s)", err, string(raw))
	}
	names := make([]string, 0, len(payload.Tools))
	for _, tl := range payload.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func extractToolText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var payload struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal tools/call result: %v (raw=%s)", err, string(raw))
	}
	if payload.IsError || len(payload.Content) == 0 {
		t.Fatalf("tool call returned error or empty content: %s", string(raw))
	}
	return payload.Content[0].Text
}

func TestServeV2_TS05_DefaultV2HybridViaDBFlag(t *testing.T) {
	t.Parallel()
	dbPath := buildHybridGoRepoDB(t)

	// No --engine and no --mode passed: defaults to engine=v2, mode=cks (7 tools).
	resps := executeStdioRequests(t, NewCmd("ts05-test"), []string{"--db=" + dbPath}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ts05","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"RunTask","kind":"exact","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_rationale","arguments":{"target":"RunTask","format":"json"}}}`,
	})

	tools := extractToolNames(t, resps[2].Result)
	if len(tools) != 7 {
		t.Fatalf("TS-05 tools/list count = %d, want 7 (%v)", len(tools), tools)
	}
	if txt := extractToolText(t, resps[3].Result); !strings.Contains(txt, "RunTask") {
		t.Fatalf("TS-05 code_locate missing RunTask: %s", txt)
	}
	if txt := extractToolText(t, resps[4].Result); !strings.Contains(txt, "FormatTask") {
		t.Fatalf("TS-05 code_rationale missing FormatTask: %s", txt)
	}
}

func TestServeV2_TS06_GraphOnlyMode_ZeroNetworkAnd6Tools(t *testing.T) {
	t.Parallel()
	dbPath := buildHybridGoRepoDB(t)

	var networkHits atomic.Int32
	deadOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		networkHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer deadOllama.Close()

	// Even with --embedder=ollama and a counting server, ckg mode makes 0 network calls.
	resps := executeStdioRequests(t, NewCmd("ts06-test"), []string{
		"--mode=ckg",
		"--db=" + dbPath,
		"--embedder=ollama",
		"--ollama-url=" + deadOllama.URL,
	}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ts06","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"RunTask","kind":"exact","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_flow","arguments":{"from":"RunTask","to":"FormatTask","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_impact","arguments":{"target":"FormatTask","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_verify_logic","arguments":{"query":"RunTask","format":"json"}}}`,
	})

	if got := networkHits.Load(); got != 0 {
		t.Fatalf("TS-06 ckg mode made %d embedder HTTP calls, want 0", got)
	}

	tools := extractToolNames(t, resps[2].Result)
	if len(tools) != 6 {
		t.Fatalf("TS-06 tools/list count = %d, want 6 (%v)", len(tools), tools)
	}
	for _, name := range tools {
		if name == facade.ToolRationale {
			t.Fatalf("TS-06 ckg mode must not expose %s", facade.ToolRationale)
		}
	}

	if txt := extractToolText(t, resps[3].Result); !strings.Contains(txt, "RunTask") {
		t.Fatalf("TS-06 code_locate missing RunTask: %s", txt)
	}
	if txt := extractToolText(t, resps[4].Result); !strings.Contains(txt, "FormatTask") {
		t.Fatalf("TS-06 code_flow missing FormatTask: %s", txt)
	}
	if txt := extractToolText(t, resps[5].Result); !strings.Contains(txt, "RunTask") {
		t.Fatalf("TS-06 code_impact missing RunTask: %s", txt)
	}
	_ = extractToolText(t, resps[6].Result)
}

func TestServeV2_TS07_VectorOnlyMode_StandaloneDocsAnd4Tools(t *testing.T) {
	t.Parallel()
	docsDB := buildStandaloneDocsDB(t)

	resps := executeStdioRequests(t, NewCmd("ts07-test"), []string{
		"--mode=ckv",
		"--db=" + docsDB,
		"--embedder=hash",
		"--embed-dim=64",
	}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ts07","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"quorum verification","kind":"semantic","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"Consensus finality","kind":"fts","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_context","arguments":{"query":"Consensus safety","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_rationale","arguments":{"target":"Consensus","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"code_workspace","arguments":{"format":"json"}}}`,
	})

	tools := extractToolNames(t, resps[2].Result)
	if len(tools) != 4 {
		t.Fatalf("TS-07 tools/list count = %d, want 4 (%v)", len(tools), tools)
	}
	for _, name := range tools {
		if name == facade.ToolFlow || name == facade.ToolImpact || name == facade.ToolVerifyLogic {
			t.Fatalf("TS-07 ckv mode must not expose %s", name)
		}
	}

	if txt := extractToolText(t, resps[3].Result); !strings.Contains(txt, "ARCHITECTURE.md") {
		t.Fatalf("TS-07 code_locate(semantic) missing doc hit: %s", txt)
	}
	if txt := extractToolText(t, resps[4].Result); !strings.Contains(txt, "ARCHITECTURE.md") {
		t.Fatalf("TS-07 code_locate(fts) missing doc hit: %s", txt)
	}
	if txt := extractToolText(t, resps[5].Result); !strings.Contains(txt, "Consensus") {
		t.Fatalf("TS-07 code_context missing Consensus: %s", txt)
	}
	if txt := extractToolText(t, resps[6].Result); !strings.Contains(txt, "quorum") {
		t.Fatalf("TS-07 code_rationale missing quorum: %s", txt)
	}
	_ = extractToolText(t, resps[7].Result)
}

func TestServeV2_TS08_LoopbackHTTP_And_NonLoopbackRejection(t *testing.T) {
	t.Parallel()
	dbPath := buildHybridGoRepoDB(t)

	// 1. Non-loopback --http-addr must be rejected cleanly.
	badCmd := NewCmd("ts08-bad")
	badCmd.SetArgs([]string{"--db=" + dbPath, "--http-addr=0.0.0.0:9999"})
	if err := badCmd.Execute(); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected non-loopback rejection error, got %v", err)
	}

	// 2. Reserve an ephemeral loopback port and serve over Streamable HTTP/SSE.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := NewCmd("ts08-http")
	cmd.SetArgs([]string{"--db=" + dbPath, "--http-addr=" + addr})
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	httpClient := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, gerr := httpClient.Get("http://" + addr + "/healthz")
		if gerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		cancel()
		t.Fatalf("v2 HTTP server did not become ready on %s (errCh=%v)", addr, <-errCh)
	}

	c, err := client.NewStreamableHttpClient("http://" + addr + "/mcp")
	if err != nil {
		cancel()
		t.Fatalf("NewStreamableHttpClient: %v", err)
	}
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	if err := c.Start(callCtx); err != nil {
		cancel()
		t.Fatalf("client.Start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "ts08-client", Version: "1.0"}
	if _, err := c.Initialize(callCtx, initReq); err != nil {
		cancel()
		t.Fatalf("Initialize: %v", err)
	}
	listRes, err := c.ListTools(callCtx, mcp.ListToolsRequest{})
	if err != nil {
		cancel()
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 7 {
		cancel()
		t.Fatalf("TS-08 HTTP tools/list count = %d, want 7", len(listRes.Tools))
	}
	_ = c.Close()

	cancel()
	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			t.Fatalf("server exited with error: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not gracefully shut down within 5s")
	}
}

func TestServeV2_InheritsRootPersistentModeFlag(t *testing.T) {
	t.Parallel()
	dbPath := buildHybridGoRepoDB(t)

	root := &cobra.Command{Use: "cks"}
	root.PersistentFlags().String("mode", cks.ModeHybrid.String(), "mode")
	root.AddCommand(NewCmd("inherit-test"))

	resps := executeStdioRequests(t, root, []string{"--mode=ckg", "mcp", "--db=" + dbPath}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"inherit","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	})
	tools := extractToolNames(t, resps[2].Result)
	if len(tools) != 6 {
		t.Fatalf("inherited --mode=ckg exposed %d tools, want 6 (%v)", len(tools), tools)
	}
}

func TestServeV2_LegacyV1YAMLAutoCompat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := generateConfig(generateConfigOptions{
		DatasetDir:        filepath.Join(dir, "dataset"),
		SanitizeRulesPath: filepath.Join(dir, "missing", "sanitization_rules.yaml"),
	})
	cfgPath := filepath.Join(dir, "cks.yaml")
	if err := saveConfigNew(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	// Without --engine, a v1 YAML config without graph_v2.db must seamlessly
	// dispatch to legacy v1 run(...) and surface config_invalid for missing ruleset.
	cmd := NewCmd("compat-test")
	cmd.SetArgs([]string{"--config=" + cfgPath})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "config_invalid") {
		t.Fatalf("expected legacy v1 config_invalid error, got %v", err)
	}

	// Explicitly passing --engine=v2 against that same v1 YAML must fail with v2 DB missing error.
	v2Cmd := NewCmd("compat-test")
	v2Cmd.SetArgs([]string{"--engine=v2", "--config=" + cfgPath})
	err = v2Cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "does not locate a graph_v2.db") {
		t.Fatalf("expected explicit --engine=v2 error, got %v", err)
	}
}

func TestServeV2_AuthTokenFileFlag(t *testing.T) {
	t.Parallel()
	dbPath := buildHybridGoRepoDB(t)
	tokFile := filepath.Join(t.TempDir(), "mcp-auth.token")

	// 1. Flag defaults to empty so default localhost UX is preserved.
	if got, err := NewCmd("auth-test").Flags().GetString("auth-token-file"); err != nil || got != "" {
		t.Fatalf("default --auth-token-file = %q, err=%v; want empty", got, err)
	}

	// 2. Rejects --auth-token-file in stdio mode without HTTP transport.
	stdioCmd := NewCmd("auth-test")
	stdioCmd.SetArgs([]string{"--db=" + dbPath, "--auth-token-file=" + tokFile})
	if err := stdioCmd.Execute(); err == nil || !strings.Contains(err.Error(), "HTTP transport") {
		t.Fatalf("expected HTTP transport requirement error, got %v", err)
	}

	// 3. HTTP mode enforces bearer token and creates 0600 token file.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := NewCmd("auth-http")
	cmd.SetArgs([]string{"--db=" + dbPath, "--http-addr=" + addr, "--auth-token-file=" + tokFile})
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	httpClient := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, gerr := httpClient.Get("http://" + addr + "/healthz")
		if gerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		cancel()
		t.Fatalf("auth-protected MCP HTTP server did not start on %s", addr)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokFile)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file perm = %04o, want 0600", info.Mode().Perm())
		}
	}
	rawTok, err := os.ReadFile(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(string(rawTok))

	// Wrong token -> 401.
	reqBad, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong")
	respBad, err := httpClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", respBad.StatusCode)
	}

	// Valid Bearer token -> 200.
	reqOK, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	respOK, err := httpClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200", respOK.StatusCode)
	}

	cancel()
	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			t.Fatalf("server exited with error: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not shut down within 5s")
	}
}
