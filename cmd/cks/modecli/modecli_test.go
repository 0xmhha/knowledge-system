package modecli_test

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/buildcli"
	"github.com/0xmhha/knowledge-system/cmd/cks/modecli"
	"github.com/0xmhha/knowledge-system/cmd/cks/reindexcli"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/pkg/cks"
)

func createGoRepoFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/modeclitest\n\ngo 1.25.0\n",
		"main.go": `package main

import "example.com/modeclitest/svc"

func main() {
	_ = svc.Process("100")
}
`,
		"svc/process.go": `package svc

// Process runs deterministic validation and delegates to Format.
func Process(id string) string {
	return Format(id)
}

func Format(id string) string {
	return "fmt:" + id
}
`,
		"docs/ADR-001.md": `# ADR-001: Deterministic Formatting

Linked-Symbols: Process

Process must always delegate formatting to Format.
`,
	}
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", abs, err)
		}
	}
	return root
}

func createDocsFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	doc := filepath.Join(dir, "GUIDE.md")
	content := `# Vector Retrieval Guide

## Quorum Invariant

Deterministic quorum certification prevents split-brain commits across shards.
`
	if err := os.WriteFile(doc, []byte(content), 0o644); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	return dir
}

type rpcResponse struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func runCLI(t *testing.T, cmd *cobra.Command, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func runStdioMCP(t *testing.T, cmd *cobra.Command, args []string, reqs []string) map[int]rpcResponse {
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

	if _, err := io.WriteString(inW, strings.Join(reqs, "\n")+"\n"); err != nil {
		t.Fatalf("write stdio: %v", err)
	}
	_ = inW.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("ExecuteContext(%v): %v", args, err)
	}

	resps := make(map[int]rpcResponse)
	sc := bufio.NewScanner(&outBuf)
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r rpcResponse
		if err := json.Unmarshal(line, &r); err == nil && r.ID != 0 {
			resps[r.ID] = r
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stdout: %v", err)
	}
	return resps
}

func parseToolList(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v (raw=%s)", err, string(raw))
	}
	names := make([]string, 0, len(list.Tools))
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func parseToolCallText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal tools/call: %v (raw=%s)", err, string(raw))
	}
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("tool call error/empty: %s", string(raw))
	}
	return res.Content[0].Text
}

func verifyHTTPParity(t *testing.T, newRoot func() *cobra.Command, dbPath string, wantTools int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := newRoot()
	cmd.SetArgs([]string{"mcp", "--db=" + dbPath, "--http-addr=" + addr})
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
		t.Fatalf("HTTP server did not become ready on %s (err=%v)", addr, <-errCh)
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
	initReq.Params.ClientInfo = mcp.Implementation{Name: "modecli-http-test", Version: "1.0"}
	if _, err := c.Initialize(callCtx, initReq); err != nil {
		cancel()
		t.Fatalf("Initialize: %v", err)
	}
	listRes, err := c.ListTools(callCtx, mcp.ListToolsRequest{})
	if err != nil {
		cancel()
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != wantTools {
		cancel()
		t.Fatalf("HTTP tools/list count = %d, want %d", len(listRes.Tools), wantTools)
	}
	_ = c.Close()

	cancel()
	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			t.Fatalf("HTTP server exited with error: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("HTTP server shutdown timed out")
	}
}

func TestModeCLI_CKG_EndToEnd_ZeroNetwork_6Tools_And_HTTP(t *testing.T) {
	t.Parallel()
	repoDir := createGoRepoFixture(t)
	dbPath := filepath.Join(t.TempDir(), "ckg.db")

	var networkHits atomic.Int32
	deadOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		networkHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer deadOllama.Close()

	newCKG := func() *cobra.Command {
		return modecli.NewRootCmd("ckg", "Graph-only", cks.ModeGraphOnly, "test-ver")
	}

	if _, _, err := runCLI(t, newCKG(), "build", "--src", repoDir, "--db", dbPath, "--ollama-url", deadOllama.URL, "--json"); err != nil {
		t.Fatalf("ckg build failed: %v", err)
	}
	if hits := networkHits.Load(); hits != 0 {
		t.Fatalf("ckg build made %d network calls, want 0", hits)
	}

	resps := runStdioMCP(t, newCKG(), []string{"mcp", "--db", dbPath, "--ollama-url", deadOllama.URL}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ckg-e2e","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"Process","kind":"exact","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_flow","arguments":{"from":"Process","to":"Format","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_impact","arguments":{"target":"Format","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_verify_logic","arguments":{"query":"Process","format":"json"}}}`,
	})
	if hits := networkHits.Load(); hits != 0 {
		t.Fatalf("ckg mcp made %d network calls, want 0", hits)
	}

	tools := parseToolList(t, resps[2].Result)
	if len(tools) != 6 {
		t.Fatalf("ckg tools/list count = %d, want 6 (%v)", len(tools), tools)
	}
	for _, tl := range tools {
		if tl == facade.ToolRationale {
			t.Fatalf("ckg must not expose %s", facade.ToolRationale)
		}
	}
	if txt := parseToolCallText(t, resps[3].Result); !strings.Contains(txt, "Process") {
		t.Fatalf("ckg code_locate missing Process: %s", txt)
	}
	if txt := parseToolCallText(t, resps[4].Result); !strings.Contains(txt, "Format") {
		t.Fatalf("ckg code_flow missing Format: %s", txt)
	}
	if txt := parseToolCallText(t, resps[5].Result); !strings.Contains(txt, "Process") {
		t.Fatalf("ckg code_impact missing Process: %s", txt)
	}
	_ = parseToolCallText(t, resps[6].Result)

	verifyHTTPParity(t, newCKG, dbPath, 6)
}

func TestModeCLI_CKV_EndToEnd_FromGraph_StandaloneDocs_And_HTTP(t *testing.T) {
	t.Parallel()
	repoDir := createGoRepoFixture(t)
	graphDB := filepath.Join(t.TempDir(), "graph_only.db")

	newCKG := func() *cobra.Command {
		return modecli.NewRootCmd("ckg", "Graph-only", cks.ModeGraphOnly, "test-ver")
	}
	newCKV := func() *cobra.Command {
		return modecli.NewRootCmd("ckv", "Vector-only", cks.ModeVectorOnly, "test-ver")
	}

	// 1. From-graph projection workflow: ckg build -> ckv build --from-graph -> ckv mcp.
	if _, _, err := runCLI(t, newCKG(), "build", "--src", repoDir, "--db", graphDB, "--json"); err != nil {
		t.Fatalf("ckg build failed: %v", err)
	}
	if _, _, err := runCLI(t, newCKV(), "build", "--from-graph", graphDB, "--embedder", "hash", "--embed-dim", "64", "--json"); err != nil {
		t.Fatalf("ckv build --from-graph failed: %v", err)
	}

	fromGraphResps := runStdioMCP(t, newCKV(), []string{"mcp", "--db", graphDB}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ckv-fg","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_rationale","arguments":{"target":"Process","format":"json"}}}`,
	})
	fgTools := parseToolList(t, fromGraphResps[2].Result)
	if len(fgTools) != 4 {
		t.Fatalf("ckv(from-graph) tools/list count = %d, want 4 (%v)", len(fgTools), fgTools)
	}
	if txt := parseToolCallText(t, fromGraphResps[3].Result); !strings.Contains(txt, "Format") {
		t.Fatalf("ckv(from-graph) code_rationale missing Format: %s", txt)
	}

	// 2. Standalone docs workflow: ckv build --src <docs-dir> --db <docs-db> -> ckv mcp.
	docsDir := createDocsFixture(t)
	docsDB := filepath.Join(t.TempDir(), "docs_only.db")
	if _, _, err := runCLI(t, newCKV(), "build", "--src", docsDir, "--db", docsDB, "--embedder", "hash", "--embed-dim", "64", "--json"); err != nil {
		t.Fatalf("ckv build (standalone docs) failed: %v", err)
	}

	docsResps := runStdioMCP(t, newCKV(), []string{"mcp", "--db", docsDB}, []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ckv-docs","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"quorum certification","kind":"semantic","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_locate","arguments":{"query":"split-brain commits","kind":"fts","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_context","arguments":{"query":"quorum invariant","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_rationale","arguments":{"target":"quorum","format":"json"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"code_workspace","arguments":{"format":"json"}}}`,
	})
	docTools := parseToolList(t, docsResps[2].Result)
	if len(docTools) != 4 {
		t.Fatalf("ckv(docs) tools/list count = %d, want 4 (%v)", len(docTools), docTools)
	}
	for _, tl := range docTools {
		if tl == facade.ToolFlow || tl == facade.ToolImpact || tl == facade.ToolVerifyLogic {
			t.Fatalf("ckv must not expose %s", tl)
		}
	}
	if txt := parseToolCallText(t, docsResps[3].Result); !strings.Contains(txt, "GUIDE.md") {
		t.Fatalf("ckv(docs) code_locate(semantic) missing GUIDE.md: %s", txt)
	}
	if txt := parseToolCallText(t, docsResps[4].Result); !strings.Contains(txt, "GUIDE.md") {
		t.Fatalf("ckv(docs) code_locate(fts) missing GUIDE.md: %s", txt)
	}
	if txt := parseToolCallText(t, docsResps[5].Result); !strings.Contains(txt, "Quorum") {
		t.Fatalf("ckv(docs) code_context missing Quorum: %s", txt)
	}
	if txt := parseToolCallText(t, docsResps[6].Result); !strings.Contains(txt, "quorum") {
		t.Fatalf("ckv(docs) code_rationale missing quorum: %s", txt)
	}
	_ = parseToolCallText(t, docsResps[7].Result)

	// 3. HTTP/SSE parity and non-loopback rejection.
	verifyHTTPParity(t, newCKV, docsDB, 4)
	if _, _, err := runCLI(t, newCKV(), "mcp", "--db", docsDB, "--http-addr", "0.0.0.0:9999"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected non-loopback error, got %v", err)
	}
}

func TestResolveCommandMode_UnifiedParity(t *testing.T) {
	t.Parallel()

	// 1. Nil cmd fallback across default modes.
	for _, tc := range []struct {
		defaultMode cks.EngineMode
		want        cks.EngineMode
	}{
		{defaultMode: "", want: cks.ModeHybrid},
		{defaultMode: cks.ModeHybrid, want: cks.ModeHybrid},
		{defaultMode: cks.ModeGraphOnly, want: cks.ModeGraphOnly},
		{defaultMode: cks.ModeVectorOnly, want: cks.ModeVectorOnly},
	} {
		gotBuild, errBuild := buildcli.ResolveCommandMode(nil, "", tc.defaultMode)
		gotMode, errMode := modecli.ResolveCommandMode(nil, "", tc.defaultMode)
		if errBuild != nil || errMode != nil || gotBuild != tc.want || gotMode != tc.want {
			t.Fatalf("nil cmd default=%q: build=(%q,%v) mode=(%q,%v), want %q",
				tc.defaultMode, gotBuild, errBuild, gotMode, errMode, tc.want)
		}
	}

	// 2. Unified flag precedence and validation across mcp, build, and reindex commands.
	subcommands := []struct {
		name string
		make func(cks.EngineMode) *cobra.Command
	}{
		{name: "mcp", make: func(m cks.EngineMode) *cobra.Command { return modecli.NewV2MCPCmd("test", m) }},
		{name: "build", make: buildcli.NewCmdWithDefaultMode},
		{name: "reindex", make: reindexcli.NewCmdWithDefaultMode},
	}

	cases := []struct {
		name        string
		defaultMode cks.EngineMode
		setParent   bool
		parentFlag  string
		setLocal    bool
		localFlag   string
		want        cks.EngineMode
		wantErr     bool
	}{
		{name: "empty_default_to_cks", defaultMode: "", want: cks.ModeHybrid},
		{name: "default_ckg", defaultMode: cks.ModeGraphOnly, want: cks.ModeGraphOnly},
		{name: "default_ckv", defaultMode: cks.ModeVectorOnly, want: cks.ModeVectorOnly},
		{name: "local_empty_to_cks", defaultMode: cks.ModeGraphOnly, setLocal: true, localFlag: "", want: cks.ModeHybrid},
		{name: "local_cks", defaultMode: cks.ModeGraphOnly, setLocal: true, localFlag: "cks", want: cks.ModeHybrid},
		{name: "local_ckg", defaultMode: cks.ModeHybrid, setLocal: true, localFlag: "ckg", want: cks.ModeGraphOnly},
		{name: "local_ckv", defaultMode: cks.ModeHybrid, setLocal: true, localFlag: "ckv", want: cks.ModeVectorOnly},
		{name: "local_alias_graph", defaultMode: cks.ModeHybrid, setLocal: true, localFlag: "graph", want: cks.ModeGraphOnly},
		{name: "parent_empty_to_cks", defaultMode: cks.ModeGraphOnly, setParent: true, parentFlag: "", want: cks.ModeHybrid},
		{name: "parent_persistent_overrides_default", defaultMode: cks.ModeHybrid, setParent: true, parentFlag: "ckv", want: cks.ModeVectorOnly},
		{name: "local_overrides_parent_persistent", defaultMode: cks.ModeHybrid, setParent: true, parentFlag: "ckv", setLocal: true, localFlag: "ckg", want: cks.ModeGraphOnly},
		{name: "local_empty_overrides_parent", defaultMode: cks.ModeGraphOnly, setParent: true, parentFlag: "ckg", setLocal: true, localFlag: "", want: cks.ModeHybrid},
		{name: "invalid_local_mode", defaultMode: cks.ModeHybrid, setLocal: true, localFlag: "bogus", wantErr: true},
		{name: "invalid_parent_mode", defaultMode: cks.ModeHybrid, setParent: true, parentFlag: "bogus", wantErr: true},
	}

	for _, sc := range subcommands {
		for _, tc := range cases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				root := &cobra.Command{Use: "root"}
				root.PersistentFlags().String("mode", tc.defaultMode.Normalized().String(), "")
				child := sc.make(tc.defaultMode)
				root.AddCommand(child)

				if tc.setParent {
					if err := root.PersistentFlags().Set("mode", tc.parentFlag); err != nil {
						t.Fatalf("set parent mode: %v", err)
					}
				}
				localVal := tc.defaultMode.Normalized().String()
				if tc.setLocal {
					if err := child.Flags().Set("mode", tc.localFlag); err != nil {
						t.Fatalf("set local mode: %v", err)
					}
					localVal = tc.localFlag
				}

				gotBuild, errBuild := buildcli.ResolveCommandMode(child, localVal, tc.defaultMode)
				gotMode, errMode := modecli.ResolveCommandMode(child, localVal, tc.defaultMode)
				if tc.wantErr {
					if errBuild == nil || errMode == nil {
						t.Fatalf("expected error, got build=(%q,%v) mode=(%q,%v)", gotBuild, errBuild, gotMode, errMode)
					}
					return
				}
				if errBuild != nil || errMode != nil {
					t.Fatalf("unexpected error: build=%v mode=%v", errBuild, errMode)
				}
				if gotBuild != tc.want || gotMode != tc.want {
					t.Fatalf("got build=%q mode=%q, want %q", gotBuild, gotMode, tc.want)
				}
			})
		}
	}
}
