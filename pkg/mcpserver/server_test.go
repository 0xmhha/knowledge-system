package mcpserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpgoServer "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/mcpserver"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

func TestAllowedToolsForMode_And_IsToolAllowed(t *testing.T) {
	cases := []struct {
		mode       cks.EngineMode
		wantCount  int
		wantAllow  []string
		wantDenied []string
	}{
		{
			mode:       "",
			wantCount:  7,
			wantAllow:  []string{"code_locate", "code_context", "code_flow", "code_impact", "code_verify_logic", "code_rationale", "code_workspace"},
			wantDenied: []string{"unknown_tool", ""},
		},
		{
			mode:       cks.ModeHybrid,
			wantCount:  7,
			wantAllow:  []string{"code_locate", "code_context", "code_flow", "code_impact", "code_verify_logic", "code_rationale", "code_workspace"},
			wantDenied: []string{"unknown_tool"},
		},
		{
			mode:       cks.ModeGraphOnly,
			wantCount:  6,
			wantAllow:  []string{"code_locate", "code_context", "code_flow", "code_impact", "code_verify_logic", "code_workspace"},
			wantDenied: []string{"code_rationale", "unknown_tool"},
		},
		{
			mode:       cks.ModeVectorOnly,
			wantCount:  4,
			wantAllow:  []string{"code_locate", "code_context", "code_rationale", "code_workspace"},
			wantDenied: []string{"code_flow", "code_impact", "code_verify_logic", "unknown_tool"},
		},
	}

	for _, tc := range cases {
		got := mcpserver.AllowedToolsForMode(tc.mode)
		if len(got) != tc.wantCount {
			t.Fatalf("AllowedToolsForMode(%q) len = %d, want %d (%v)", tc.mode, len(got), tc.wantCount, got)
		}
		for _, tool := range tc.wantAllow {
			if !mcpserver.IsToolAllowed(tc.mode, tool) {
				t.Fatalf("IsToolAllowed(%q, %q) = false, want true", tc.mode, tool)
			}
		}
		for _, tool := range tc.wantDenied {
			if mcpserver.IsToolAllowed(tc.mode, tool) {
				t.Fatalf("IsToolAllowed(%q, %q) = true, want false", tc.mode, tool)
			}
		}
	}
}

func newTestMCPServer() *mcpgoServer.MCPServer {
	srv := mcpgoServer.NewMCPServer("mcpserver-test", "1.0.0")
	srv.AddTool(
		mcp.NewTool("echo",
			mcp.WithDescription("Echo input text"),
			mcp.WithString("msg", mcp.Required()),
		),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("echo:" + req.GetString("msg", "")), nil
		},
	)
	return srv
}

func TestStartHTTP_RejectsNonLoopbackAddr(t *testing.T) {
	srv := newTestMCPServer()
	invalidAddrs := []string{
		"0.0.0.0:8080",
		":8080",
		"[::]:8080",
		"10.0.0.1:8080",
		"192.168.1.10:8080",
		"evil.attacker.com:8080",
		"127.0.0.1",
	}

	for _, addr := range invalidAddrs {
		ctx, cancel := context.WithCancel(context.Background())
		hs, err := mcpserver.StartHTTP(ctx, srv, mcpserver.HTTPConfig{Addr: addr})
		cancel()
		if err == nil {
			_ = hs.Shutdown(context.Background())
			t.Fatalf("StartHTTP(%q) unexpectedly succeeded", addr)
		}
	}
}

func TestStartHTTP_SecurityHeaders_DNSRebinding_And_Healthz(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hs, err := mcpserver.StartHTTP(ctx, newTestMCPServer(), mcpserver.HTTPConfig{
		Addr:           "127.0.0.1:0",
		AllowedOrigins: []string{"http://localhost:3000"},
	})
	if err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	defer func() {
		shutdownCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()

	baseURL := "http://" + hs.BoundAddr()
	httpClient := &http.Client{Timeout: 2 * time.Second}

	assertSecHeaders := func(t *testing.T, resp *http.Response) {
		t.Helper()
		if got := resp.Header.Get("Content-Security-Policy"); got == "" {
			t.Fatalf("missing Content-Security-Policy header")
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("X-Frame-Options = %q, want DENY", got)
		}
	}

	// 1. /healthz returns 200 OK JSON {"status":"ok"} with security headers.
	resp, err := httpClient.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}
	assertSecHeaders(t, resp)
	var health map[string]string
	if err := json.Unmarshal(bodyBytes, &health); err != nil || health["status"] != "ok" {
		t.Fatalf("/healthz body = %q, want {\"status\":\"ok\"}", string(bodyBytes))
	}

	// 2. DNS Rebinding attack: Host: evil.attacker.com -> HTTP 403 + security headers.
	reqEvilHost, err := http.NewRequest(http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	reqEvilHost.Host = "evil.attacker.com"
	respEvilHost, err := httpClient.Do(reqEvilHost)
	if err != nil {
		t.Fatalf("Do(evil host): %v", err)
	}
	_ = respEvilHost.Body.Close()
	if respEvilHost.StatusCode != http.StatusForbidden {
		t.Fatalf("Host=evil.attacker.com status = %d, want 403", respEvilHost.StatusCode)
	}
	assertSecHeaders(t, respEvilHost)

	// 3. Disallowed Origin -> HTTP 403 + security headers.
	reqEvilOrigin, err := http.NewRequest(http.MethodPost, hs.EndpointURL(), strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	reqEvilOrigin.Header.Set("Origin", "https://evil.com")
	reqEvilOrigin.Header.Set("Content-Type", "application/json")
	respEvilOrigin, err := httpClient.Do(reqEvilOrigin)
	if err != nil {
		t.Fatalf("Do(evil origin): %v", err)
	}
	_ = respEvilOrigin.Body.Close()
	if respEvilOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin=https://evil.com status = %d, want 403", respEvilOrigin.StatusCode)
	}
	assertSecHeaders(t, respEvilOrigin)

	// 4. Loopback Origin not in AllowedOrigins -> HTTP 403 + security headers.
	reqDisallowedLocal, err := http.NewRequest(http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	reqDisallowedLocal.Header.Set("Origin", "http://localhost:9999")
	respDisallowedLocal, err := httpClient.Do(reqDisallowedLocal)
	if err != nil {
		t.Fatalf("Do(disallowed local origin): %v", err)
	}
	_ = respDisallowedLocal.Body.Close()
	if respDisallowedLocal.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed local Origin status = %d, want 403", respDisallowedLocal.StatusCode)
	}
	assertSecHeaders(t, respDisallowedLocal)

	// 5. Allowed loopback Origin -> 200 OK.
	reqGoodOrigin, err := http.NewRequest(http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	reqGoodOrigin.Header.Set("Origin", "http://localhost:3000")
	respGoodOrigin, err := httpClient.Do(reqGoodOrigin)
	if err != nil {
		t.Fatalf("Do(good origin): %v", err)
	}
	_ = respGoodOrigin.Body.Close()
	if respGoodOrigin.StatusCode != http.StatusOK {
		t.Fatalf("allowed Origin status = %d, want 200", respGoodOrigin.StatusCode)
	}
	assertSecHeaders(t, respGoodOrigin)
}

func TestStartHTTP_StreamableHTTP_And_GracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	hs, err := mcpserver.StartHTTP(ctx, newTestMCPServer(), mcpserver.HTTPConfig{
		Addr:            "127.0.0.1:0",
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		cancel()
		t.Fatalf("StartHTTP: %v", err)
	}

	c, err := client.NewStreamableHttpClient(hs.EndpointURL())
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
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test-client", Version: "1.0.0"}
	if _, err := c.Initialize(callCtx, initReq); err != nil {
		cancel()
		t.Fatalf("Initialize: %v", err)
	}

	toolsRes, err := c.ListTools(callCtx, mcp.ListToolsRequest{})
	if err != nil {
		cancel()
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != "echo" {
		cancel()
		t.Fatalf("ListTools = %+v, want [echo]", toolsRes.Tools)
	}

	callReq := mcp.CallToolRequest{}
	callReq.Params.Name = "echo"
	callReq.Params.Arguments = map[string]any{"msg": "hello-http"}
	callRes, err := c.CallTool(callCtx, callReq)
	if err != nil {
		cancel()
		t.Fatalf("CallTool: %v", err)
	}
	if len(callRes.Content) != 1 {
		cancel()
		t.Fatalf("CallTool content len = %d, want 1", len(callRes.Content))
	}
	tc, ok := callRes.Content[0].(mcp.TextContent)
	if !ok || tc.Text != "echo:hello-http" {
		cancel()
		t.Fatalf("CallTool content = %+v, want echo:hello-http", callRes.Content[0])
	}
	_ = c.Close()

	// Cancel ctx and verify graceful shutdown completes in < 2s.
	start := time.Now()
	cancel()
	if err := hs.Wait(); err != nil {
		t.Fatalf("Wait after cancel: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("graceful shutdown took %v (>= 2s)", elapsed)
	}
}

func TestServeStdio_PipeRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- mcpserver.ServeStdio(ctx, newTestMCPServer(), inR, outW)
	}()

	scanner := bufio.NewScanner(outR)
	writeLine := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write pipe: %v", err)
		}
	}
	readResp := func() map[string]any {
		t.Helper()
		if !scanner.Scan() {
			t.Fatalf("scanner failed: %v", scanner.Err())
		}
		var out map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal resp: %v", err)
		}
		return out
	}

	writeLine(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "stdio-test", "version": "1.0.0"},
		},
	})
	_ = readResp()

	writeLine(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})

	writeLine(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "echo",
			"arguments": map[string]any{"msg": "hello-stdio"},
		},
	})
	resp := readResp()
	result, _ := resp["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("unexpected stdio content: %+v", resp)
	}
	item, _ := content[0].(map[string]any)
	if item["text"] != "echo:hello-stdio" {
		t.Fatalf("stdio text = %v, want echo:hello-stdio", item["text"])
	}

	_ = inW.Close()
	cancel()
	_ = outR.Close()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeStdio returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ServeStdio did not exit within 2s")
	}
}

type zeroPaddingReader struct {
	prefix    []byte
	remaining int64
}

func (r *zeroPaddingReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = ' '
	}
	r.remaining -= int64(n)
	return n, nil
}

func TestStartHTTP_RejectsOversizedBody(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hs, err := mcpserver.StartHTTP(ctx, newTestMCPServer(), mcpserver.HTTPConfig{
		Addr:            "127.0.0.1:0",
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	defer func() {
		shutdownCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()

	httpClient := &http.Client{Timeout: 5 * time.Second}
	const overLimit = (16 << 20) + 1024

	// Case 1: Known Content-Length exceeding 16 MiB -> HTTP 413.
	knownPrefix := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	reqKnownLen, err := http.NewRequest(http.MethodPost, hs.EndpointURL(), &zeroPaddingReader{
		prefix:    knownPrefix,
		remaining: overLimit - int64(len(knownPrefix)),
	})
	if err != nil {
		t.Fatalf("NewRequest(known len): %v", err)
	}
	reqKnownLen.ContentLength = overLimit
	reqKnownLen.Header.Set("Content-Type", "application/json")
	respKnown, err := httpClient.Do(reqKnownLen)
	if err != nil {
		t.Fatalf("Do(known len): %v", err)
	}
	_ = respKnown.Body.Close()
	if respKnown.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized Content-Length status = %d, want %d", respKnown.StatusCode, http.StatusRequestEntityTooLarge)
	}

	// Case 2: Chunked body (ContentLength = -1) exceeding 16 MiB -> rejected via MaxBytesReader (400 or 413).
	reqChunked, err := http.NewRequest(http.MethodPost, hs.EndpointURL(), &zeroPaddingReader{
		prefix:    []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":`),
		remaining: overLimit,
	})
	if err != nil {
		t.Fatalf("NewRequest(chunked): %v", err)
	}
	reqChunked.ContentLength = -1
	reqChunked.Header.Set("Content-Type", "application/json")
	respChunked, err := httpClient.Do(reqChunked)
	if err != nil {
		t.Fatalf("Do(chunked): %v", err)
	}
	_ = respChunked.Body.Close()
	if respChunked.StatusCode != http.StatusRequestEntityTooLarge && respChunked.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized chunked body status = %d, want 413 or 400", respChunked.StatusCode)
	}
}

func TestStartHTTP_ConcurrencyLimitRejectsExcessStreams(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hs, err := mcpserver.StartHTTP(ctx, newTestMCPServer(), mcpserver.HTTPConfig{
		Addr:            "127.0.0.1:0",
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	defer func() {
		shutdownCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()

	const defaultLimit = 64
	streams := make([]*http.Response, 0, defaultLimit)
	defer func() {
		for _, resp := range streams {
			_ = resp.Body.Close()
		}
	}()

	sseClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: defaultLimit + 8,
		},
	}

	// Open 64 concurrent active SSE streams (GET /mcp stays open until closed).
	for i := 0; i < defaultLimit; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, hs.EndpointURL(), nil)
		if err != nil {
			t.Fatalf("NewRequest(%d): %v", i, err)
		}
		resp, err := sseClient.Do(req)
		if err != nil {
			t.Fatalf("open stream %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			t.Fatalf("stream %d status = %d, want 200", i, resp.StatusCode)
		}
		streams = append(streams, resp)
	}

	// The 65th concurrent request must be rejected with 429 Too Many Requests.
	shortClient := &http.Client{Timeout: 2 * time.Second}
	respExcess, err := shortClient.Get("http://" + hs.BoundAddr() + "/healthz")
	if err != nil {
		t.Fatalf("GET excess: %v", err)
	}
	_ = respExcess.Body.Close()
	if respExcess.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("excess request status = %d, want 429", respExcess.StatusCode)
	}
	if got := respExcess.Header.Get("Retry-After"); got == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}

	// Closing one active stream frees a slot so subsequent requests succeed.
	_ = streams[0].Body.Close()
	streams = streams[1:]

	var recovered bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		respOK, err := shortClient.Get("http://" + hs.BoundAddr() + "/healthz")
		if err == nil {
			_ = respOK.Body.Close()
			if respOK.StatusCode == http.StatusOK {
				recovered = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !recovered {
		t.Fatal("server did not free concurrency slot after closing SSE stream")
	}
}

func TestStartHTTP_OptInBearerTokenAuth(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "mcp.token")
	tok, err := httpguard.LoadOrCreateTokenFile(tokFile)
	if err != nil {
		t.Fatalf("LoadOrCreateTokenFile: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokFile)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %04o, want 0600", info.Mode().Perm())
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hs, err := mcpserver.StartHTTP(ctx, newTestMCPServer(), mcpserver.HTTPConfig{
		Addr:            "127.0.0.1:0",
		ShutdownTimeout: 2 * time.Second,
		AuthToken:       tok,
	})
	if err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	defer func() {
		shutdownCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		if err := hs.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()

	httpClient := &http.Client{Timeout: 2 * time.Second}
	target := "http://" + hs.BoundAddr() + "/healthz"

	// Missing token -> 401.
	respMissing, err := httpClient.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	_ = respMissing.Body.Close()
	if respMissing.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", respMissing.StatusCode)
	}
	if got := respMissing.Header.Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
	}

	// Wrong token -> 401.
	reqWrong, _ := http.NewRequest(http.MethodGet, target, nil)
	reqWrong.Header.Set("Authorization", "Bearer wrong-token")
	respWrong, err := httpClient.Do(reqWrong)
	if err != nil {
		t.Fatal(err)
	}
	_ = respWrong.Body.Close()
	if respWrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", respWrong.StatusCode)
	}

	// Valid Bearer token -> 200.
	reqOK, _ := http.NewRequest(http.MethodGet, target, nil)
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	respOK, err := httpClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200", respOK.StatusCode)
	}
}
