package mcpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/internal/retrieval/trigram"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	v2vector "github.com/0xmhha/knowledge-system/internal/storage/vector"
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
	if err := st.InsertReachEntries(score.ComputeReachIndex(vg, syms, nil, score.DefaultReachOptions())); err != nil {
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

	if got, err := cmd.Flags().GetString("engine"); err != nil || got != "v1" {
		t.Fatalf("default --engine = %q, err=%v; want v1", got, err)
	}
	if got, err := cmd.Flags().GetBool("compat-v1-tools"); err != nil || got {
		t.Fatalf("default --compat-v1-tools = %v, err=%v; want false", got, err)
	}
	if got, err := cmd.Flags().GetString("embedder"); err != nil || got != "hash" {
		t.Fatalf("default --embedder = %q, err=%v; want hash", got, err)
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

	// Reject --engine=v2 without any DB path.
	noDBCmd := NewCmd("")
	noDBCmd.SetArgs([]string{"--engine=v2"})
	err = noDBCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "requires --v2-db") {
		t.Fatalf("expected missing db error, got %v", err)
	}

	// Reject invalid --embedder on v2.
	dbPath := buildTempV2DB(t, t.TempDir())
	badEmbCmd := NewCmd("")
	badEmbCmd.SetArgs([]string{"--engine=v2", "--v2-db=" + dbPath, "--embedder=bogus"})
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
