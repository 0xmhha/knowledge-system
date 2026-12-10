package lspbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockLSPServer struct {
	shutdownCalled atomic.Bool
	exitCalled     atomic.Bool
	openedURIs     []string
	mu             sync.Mutex
}

func startMockPipeServer() (*Client, *mockLSPServer) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := &mockLSPServer{}
	go func() {
		defer func() { _ = srvToClientW.Close() }()
		br := bufio.NewReader(clientToSrvR)
		for {
			payload, err := ReadFrame(br)
			if err != nil {
				return
			}
			var msg rpcMessage
			if err := json.Unmarshal(payload, &msg); err != nil {
				continue
			}

			var reply any
			switch msg.Method {
			case "initialize":
				reply = map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result": map[string]any{
						"capabilities": map[string]any{
							"definitionProvider":     true,
							"referencesProvider":     true,
							"documentSymbolProvider": true,
						},
						"serverInfo": map[string]any{
							"name":    "mock-lsp",
							"version": "1.0.0",
						},
					},
				}
			case "textDocument/didOpen":
				var p struct {
					TextDocument struct {
						URI string `json:"uri"`
					} `json:"textDocument"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				srv.mu.Lock()
				srv.openedURIs = append(srv.openedURIs, p.TextDocument.URI)
				srv.mu.Unlock()
			case "textDocument/definition":
				reply = map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result": []Location{
						{
							URI: "file:///workspace/src/target.ts",
							Range: Range{
								Start: Position{Line: 10, Character: 4},
								End:   Position{Line: 10, Character: 13},
							},
						},
					},
				}
			case "textDocument/references":
				reply = map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result": []Location{
						{
							URI:   "file:///workspace/src/caller.ts",
							Range: Range{Start: Position{Line: 22, Character: 2}, End: Position{Line: 22, Character: 11}},
						},
					},
				}
			case "textDocument/documentSymbol":
				reply = map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result": []DocumentSymbol{
						{
							Name:           "HttpClient",
							Kind:           5,
							Range:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 25, Character: 1}},
							SelectionRange: Range{Start: Position{Line: 1, Character: 6}, End: Position{Line: 1, Character: 16}},
							Children: []DocumentSymbol{
								{
									Name:           "fetchUser",
									Kind:           6,
									Range:          Range{Start: Position{Line: 4, Character: 2}, End: Position{Line: 9, Character: 3}},
									SelectionRange: Range{Start: Position{Line: 4, Character: 8}, End: Position{Line: 4, Character: 17}},
								},
							},
						},
					},
				}
			case "shutdown":
				srv.shutdownCalled.Store(true)
				reply = map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result":  nil,
				}
			case "exit":
				srv.exitCalled.Store(true)
				return
			}

			if reply != nil {
				raw, _ := json.Marshal(reply)
				if _, err := srvToClientW.Write(EncodeFrame(raw)); err != nil {
					return
				}
			}
		}
	}()

	client := NewPipeClient(clientToSrvW, srvToClientR)
	return client, srv
}

func TestClient_FullRoundTripMockPipe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, srv := startMockPipeServer()

	initRes, err := client.Initialize(ctx, "file:///workspace")
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if initRes.ServerInfo == nil || initRes.ServerInfo.Name != "mock-lsp" {
		t.Fatalf("unexpected ServerInfo: %+v", initRes.ServerInfo)
	}

	uri := "file:///workspace/src/main.ts"
	if err := client.DidOpen(ctx, uri, "typescript", 1, "export function main() {}"); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}

	defs, err := client.Definition(ctx, uri, 3, 5)
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if len(defs) != 1 || defs[0].URI != "file:///workspace/src/target.ts" || defs[0].Range.Start.Line != 10 {
		t.Fatalf("unexpected Definition result: %+v", defs)
	}

	refs, err := client.References(ctx, uri, 3, 5, false)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if len(refs) != 1 || refs[0].URI != "file:///workspace/src/caller.ts" {
		t.Fatalf("unexpected References result: %+v", refs)
	}

	syms, err := client.DocumentSymbol(ctx, uri)
	if err != nil {
		t.Fatalf("DocumentSymbol: %v", err)
	}
	if len(syms) != 1 || syms[0].Name != "HttpClient" || len(syms[0].Children) != 1 {
		t.Fatalf("unexpected DocumentSymbol result: %+v", syms)
	}

	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !srv.shutdownCalled.Load() {
		t.Fatal("expected mock server shutdown to be called")
	}
}

func TestRouter_LazyLRUEvictionAndGracefulDegradation(t *testing.T) {
	ctx := context.Background()

	// 1. Missing binary degrades gracefully with ErrServerUnavailable.
	degradedRouter := NewRouter(RouterOptions{
		MaxSessions: 2,
		Specs: map[string]ServerSpec{
			"ts": {
				Language: "ts",
				Candidates: []BinaryCommand{
					{Binary: "nonexistent-cks-lsp-binary-xyz-999"},
				},
			},
		},
	})
	defer func() { _ = degradedRouter.Close() }()
	_, err := degradedRouter.Session(ctx, "ts", t.TempDir())
	if !errors.Is(err, ErrServerUnavailable) {
		t.Fatalf("expected ErrServerUnavailable, got %v", err)
	}

	// 2. LRU eviction with MaxSessions=2 over 3 distinct sessions.
	var mu sync.Mutex
	servers := make(map[string]*mockLSPServer)
	router := NewRouter(RouterOptions{
		MaxSessions: 2,
		ClientFactory: func(ctx context.Context, lang, root string, _ BinaryCommand) (*Client, error) {
			c, srv := startMockPipeServer()
			if _, err := c.Initialize(ctx, PathToURI(root)); err != nil {
				return nil, err
			}
			mu.Lock()
			servers[lang+":"+root] = srv
			mu.Unlock()
			return c, nil
		},
	})
	defer func() { _ = router.Close() }()

	root1 := t.TempDir()
	root2 := t.TempDir()
	root3 := t.TempDir()

	c1, err := router.Session(ctx, "ts", root1)
	if err != nil {
		t.Fatalf("Session 1: %v", err)
	}
	if router.ActiveSessions() != 1 || router.PeakSessions() != 1 {
		t.Fatalf("after Session 1: active=%d peak=%d, want 1/1", router.ActiveSessions(), router.PeakSessions())
	}

	c2, err := router.Session(ctx, "py", root2)
	if err != nil {
		t.Fatalf("Session 2: %v", err)
	}
	if router.ActiveSessions() != 2 || router.PeakSessions() != 2 {
		t.Fatalf("after Session 2: active=%d peak=%d, want 2/2", router.ActiveSessions(), router.PeakSessions())
	}

	// Touch Session 1 again so Session 2 becomes LRU!
	c1Again, err := router.Session(ctx, "ts", root1)
	if err != nil || c1Again != c1 {
		t.Fatalf("expected cached Session 1, got %v (err=%v)", c1Again, err)
	}

	// Opening Session 3 must evict Session 2 (py:root2), keeping ActiveSessions == 2 and PeakSessions == 2.
	_, err = router.Session(ctx, "rs", root3)
	if err != nil {
		t.Fatalf("Session 3: %v", err)
	}
	if router.ActiveCount() != 2 || router.ActiveSessions() != 2 {
		t.Fatalf("ActiveSessions = %d, want 2", router.ActiveSessions())
	}
	if router.PeakSessions() != 2 {
		t.Fatalf("PeakSessions = %d, want 2", router.PeakSessions())
	}

	mu.Lock()
	srv2 := servers["py:"+root2]
	srv1 := servers["ts:"+root1]
	mu.Unlock()
	if srv2 == nil || !srv2.shutdownCalled.Load() {
		t.Fatalf("expected LRU session 2 (%v) to be shut down upon eviction", c2)
	}
	if srv1 == nil || srv1.shutdownCalled.Load() {
		t.Fatalf("expected recently used session 1 to remain active")
	}

	// Concurrent reads on active sessions under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := router.Session(ctx, "ts", root1)
			if err != nil {
				t.Errorf("concurrent Session: %v", err)
				return
			}
			_, err = c.DocumentSymbol(ctx, PathToURI(filepath.Join(root1, "a.ts")))
			if err != nil {
				t.Errorf("concurrent DocumentSymbol: %v", err)
			}
		}()
	}
	wg.Wait()

	// Close is idempotent and clears active sessions while preserving PeakSessions.
	if err := router.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if router.ActiveSessions() != 0 {
		t.Fatalf("ActiveSessions after Close = %d, want 0", router.ActiveSessions())
	}
	if router.PeakSessions() != 2 {
		t.Fatalf("PeakSessions after Close = %d, want 2", router.PeakSessions())
	}
	if _, err := router.Session(ctx, "ts", root1); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("Session after Close = %v, want ErrClientClosed", err)
	}
}

func TestRouter_IdleEviction(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	servers := make(map[string]*mockLSPServer)

	router := NewRouter(RouterOptions{
		MaxSessions: 3,
		IdleTimeout: 35 * time.Millisecond,
		ClientFactory: func(ctx context.Context, lang, root string, _ BinaryCommand) (*Client, error) {
			c, srv := startMockPipeServer()
			if _, err := c.Initialize(ctx, PathToURI(root)); err != nil {
				return nil, err
			}
			mu.Lock()
			servers[lang] = srv
			mu.Unlock()
			return c, nil
		},
	})
	defer func() { _ = router.Close() }()

	root := t.TempDir()
	if _, err := router.Session(ctx, "ts", root); err != nil {
		t.Fatalf("Session ts: %v", err)
	}
	if router.ActiveSessions() != 1 {
		t.Fatalf("ActiveSessions = %d, want 1", router.ActiveSessions())
	}

	time.Sleep(60 * time.Millisecond)

	// Opening another session triggers idle eviction of the stale "ts" session.
	if _, err := router.Session(ctx, "py", root); err != nil {
		t.Fatalf("Session py: %v", err)
	}
	if router.ActiveSessions() != 1 {
		t.Fatalf("ActiveSessions after idle eviction = %d, want 1", router.ActiveSessions())
	}
	mu.Lock()
	tsSrv := servers["ts"]
	mu.Unlock()
	if tsSrv == nil || !tsSrv.shutdownCalled.Load() {
		t.Fatal("expected idle ts session to be shut down")
	}

	time.Sleep(60 * time.Millisecond)
	if evicted := router.EvictIdle(); evicted != 1 {
		t.Fatalf("EvictIdle() = %d, want 1", evicted)
	}
	if router.ActiveSessions() != 0 {
		t.Fatalf("ActiveSessions after EvictIdle = %d, want 0", router.ActiveSessions())
	}
}

func TestLiveClangd_InitializeAndDocumentSymbolSmoke(t *testing.T) {
	clangdPath, err := exec.LookPath("clangd")
	if err != nil {
		t.Skipf("clangd not installed on PATH: %v", err)
	}

	dir := t.TempDir()
	cFile := filepath.Join(dir, "sample.c")
	code := "static int helper(int x) { return x + 1; }\nint main(void) { return helper(41); }\n"
	if err := os.WriteFile(cFile, []byte(code), 0o644); err != nil {
		t.Fatalf("write sample.c: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	router := NewRouter(RouterOptions{MaxSessions: 2})
	defer func() { _ = router.Close() }()

	client, err := router.Session(ctx, "c", dir)
	if err != nil {
		t.Fatalf("clangd Session(%s): %v", clangdPath, err)
	}

	uri := PathToURI(cFile)
	if err := client.DidOpen(ctx, uri, "c", 1, code); err != nil {
		t.Fatalf("clangd DidOpen: %v", err)
	}

	syms, err := client.DocumentSymbol(ctx, uri)
	if err != nil {
		t.Fatalf("clangd DocumentSymbol: %v", err)
	}
	if len(syms) == 0 {
		t.Fatalf("clangd returned 0 document symbols for sample.c")
	}
	t.Logf("live clangd (%s) returned %d document symbols: first=%q", clangdPath, len(syms), syms[0].Name)

	defs, err := client.Definition(ctx, uri, 1, 26)
	if err != nil {
		t.Fatalf("clangd Definition: %v", err)
	}
	t.Logf("live clangd definition(main->helper): %+v", defs)
}

func TestSanitizedLSPEnv_StripsSecretsAndPreservesToolchain(t *testing.T) {
	for _, stripped := range []string{
		"AWS_SECRET_ACCESS_KEY",
		"GITHUB_TOKEN",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"LD_PRELOAD",
		"DYLD_INSERT_LIBRARIES",
		"NODE_OPTIONS",
		"PYTHONPATH",
		"RUSTC_WRAPPER",
		"JAVA_TOOL_OPTIONS",
	} {
		t.Setenv(stripped, "evil-or-secret-value")
	}
	t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
	t.Setenv("GOPATH", "/tmp/gopath-test")

	env := sanitizedLSPEnv()
	envMap := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		envMap[k] = v
	}

	for _, stripped := range []string{
		"AWS_SECRET_ACCESS_KEY",
		"GITHUB_TOKEN",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"LD_PRELOAD",
		"DYLD_INSERT_LIBRARIES",
		"NODE_OPTIONS",
		"PYTHONPATH",
		"RUSTC_WRAPPER",
		"JAVA_TOOL_OPTIONS",
	} {
		if val, exists := envMap[stripped]; exists {
			t.Fatalf("sanitizedLSPEnv leaked %s=%q", stripped, val)
		}
	}

	if got := envMap["PATH"]; got != "/usr/local/bin:/usr/bin:/bin" {
		t.Fatalf("sanitizedLSPEnv PATH = %q, want %q", got, "/usr/local/bin:/usr/bin:/bin")
	}
	if got := envMap["GOPATH"]; got != "/tmp/gopath-test" {
		t.Fatalf("sanitizedLSPEnv GOPATH = %q, want %q", got, "/tmp/gopath-test")
	}
}

func TestStartProcessClient_ReapsProcessGroupOnCloseAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process groups not applicable on Windows")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh unavailable: %v", err)
	}

	spawnWithChild := func(t *testing.T, ctx context.Context) (*Client, int) {
		t.Helper()
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")
		script := `sleep 60 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; exec sleep 60`
		client, err := StartProcessClient(ctx, shPath, []string{"-c", script, "sh", pidFile}, dir, nil)
		if err != nil {
			t.Fatalf("StartProcessClient: %v", err)
		}

		deadline := time.Now().Add(3 * time.Second)
		var childPID int
		for time.Now().Before(deadline) {
			data, readErr := os.ReadFile(pidFile)
			if readErr == nil {
				if p, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && p > 0 {
					childPID = p
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if childPID <= 0 {
			_ = client.Close()
			t.Fatalf("timed out waiting for grandchild PID file %s", pidFile)
		}
		t.Cleanup(func() {
			_ = exec.Command("kill", "-9", strconv.Itoa(childPID)).Run()
		})
		if err := exec.Command("kill", "-0", strconv.Itoa(childPID)).Run(); err != nil {
			_ = client.Close()
			t.Fatalf("expected grandchild PID %d to be alive before teardown: %v", childPID, err)
		}
		return client, childPID
	}

	waitProcessGone := func(t *testing.T, pid int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("grandchild PID %d still alive after process group teardown", pid)
	}

	t.Run("close_reaps_process_group", func(t *testing.T) {
		client, childPID := spawnWithChild(t, context.Background())
		_ = client.Close()
		waitProcessGone(t, childPID)
	})

	t.Run("context_cancel_reaps_process_group", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client, childPID := spawnWithChild(t, ctx)
		cancel()
		waitProcessGone(t, childPID)
		_ = client.Close()
	})
}

func TestMockLSPHelperProcess(t *testing.T) {
	isHelper := false
	crashOnceFile := ""
	for _, arg := range os.Args {
		switch {
		case arg == "--mock-lsp-helper":
			isHelper = true
		case strings.HasPrefix(arg, "--crash-once-file="):
			crashOnceFile = strings.TrimPrefix(arg, "--crash-once-file=")
		}
	}
	if !isHelper {
		return
	}

	shouldCrash := false
	if crashOnceFile != "" {
		f, err := os.OpenFile(crashOnceFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			shouldCrash = true
		}
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := ReadFrame(br)
		if err != nil {
			os.Exit(0)
		}
		var msg rpcMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}

		var reply any
		switch msg.Method {
		case "initialize":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": map[string]any{
					"capabilities": map[string]any{
						"documentSymbolProvider": true,
					},
					"serverInfo": map[string]any{
						"name":    "mock-lsp-proc",
						"version": "1.0.0",
					},
				},
			}
		case "textDocument/documentSymbol":
			if shouldCrash {
				os.Exit(42)
			}
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result": []DocumentSymbol{
					{
						Name:           "LiveSymbol",
						Kind:           12,
						Range:          Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 1, Character: 1}},
						SelectionRange: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 10}},
					},
				},
			}
		case "shutdown":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  nil,
			}
		case "exit":
			os.Exit(0)
		}

		if reply != nil {
			raw, _ := json.Marshal(reply)
			if _, err := os.Stdout.Write(EncodeFrame(raw)); err != nil {
				os.Exit(1)
			}
		}
	}
}

func TestRouter_EvictsAndRespawnsCrashedSession(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	crashOnceFile := filepath.Join(dir, "crashed.once")

	router := NewRouter(RouterOptions{
		MaxSessions: 2,
		Specs: map[string]ServerSpec{
			"ts": {
				Language: "ts",
				Candidates: []BinaryCommand{
					{
						Binary: exe,
						Args: []string{
							"-test.run=^TestMockLSPHelperProcess$",
							"--",
							"--mock-lsp-helper",
							"--crash-once-file=" + crashOnceFile,
						},
					},
				},
			},
		},
	})
	defer func() { _ = router.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, err := router.Session(ctx, "ts", dir)
	if err != nil {
		t.Fatalf("first Session: %v", err)
	}

	// Trigger the first helper process to crash mid-session.
	if _, err := c1.DocumentSymbol(ctx, PathToURI(filepath.Join(dir, "a.ts"))); err == nil {
		t.Fatal("expected DocumentSymbol on crashing session to fail")
	}

	// Wait for readLoop to observe EOF and mark the dead client closed.
	select {
	case <-c1.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for crashed client readLoop to exit")
	}
	if !c1.closed.Load() {
		t.Fatal("expected crashed client closed flag to be true after readLoop exit")
	}

	// Next Router.Session must evict the dead entry and spawn a fresh working session.
	c2, err := router.Session(ctx, "ts", dir)
	if err != nil {
		t.Fatalf("respawned Session: %v", err)
	}
	if c2 == c1 {
		t.Fatal("expected Router.Session to evict dead client and return a fresh client")
	}

	syms, err := c2.DocumentSymbol(ctx, PathToURI(filepath.Join(dir, "a.ts")))
	if err != nil {
		t.Fatalf("DocumentSymbol on respawned session: %v", err)
	}
	if len(syms) != 1 || syms[0].Name != "LiveSymbol" {
		t.Fatalf("unexpected symbols from respawned session: %+v", syms)
	}
}

func TestRouter_PerRequestCancelDoesNotKillPooledProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()

	router := NewRouter(RouterOptions{
		MaxSessions: 2,
		Specs: map[string]ServerSpec{
			"ts": {
				Language: "ts",
				Candidates: []BinaryCommand{
					{
						Binary: exe,
						Args: []string{
							"-test.run=^TestMockLSPHelperProcess$",
							"--",
							"--mock-lsp-helper",
						},
					},
				},
			},
		},
	})
	defer func() { _ = router.Close() }()

	// Pre-cancelled context must fail Initialize and close the spawned process cleanly.
	preCancelledCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, err := router.Session(preCancelledCtx, "ts", dir); err == nil {
		t.Fatal("expected Session with pre-cancelled context to fail")
	}
	if router.ActiveSessions() != 0 {
		t.Fatalf("ActiveSessions after failed init = %d, want 0", router.ActiveSessions())
	}

	// Successful Session followed by cancelling the caller's request context
	// must NOT kill the pooled LSP process.
	reqCtx, reqCancel := context.WithCancel(context.Background())
	c1, err := router.Session(reqCtx, "ts", dir)
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	reqCancel()

	// Give any hypothetical context-bound teardown a chance to fire.
	time.Sleep(50 * time.Millisecond)

	if c1.closed.Load() {
		t.Fatal("pooled LSP client was closed after per-request context cancellation")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()

	c2, err := router.Session(ctx2, "ts", dir)
	if err != nil {
		t.Fatalf("subsequent Session: %v", err)
	}
	if c2 != c1 {
		t.Fatalf("expected pooled session reuse (c2 == c1), got different client")
	}

	syms, err := c2.DocumentSymbol(ctx2, PathToURI(filepath.Join(dir, "b.ts")))
	if err != nil {
		t.Fatalf("DocumentSymbol after first caller cancelled ctx: %v", err)
	}
	if len(syms) != 1 || syms[0].Name != "LiveSymbol" {
		t.Fatalf("unexpected DocumentSymbol result: %+v", syms)
	}

	if err := router.Close(); err != nil {
		t.Fatalf("Router.Close: %v", err)
	}
	select {
	case <-c1.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pooled client shutdown on Router.Close")
	}
}

func TestReadFrame_RejectsOversizedContentLength(t *testing.T) {
	oversizedHeader := "Content-Length: " + strconv.Itoa(maxLSPFrameBytes+1) + "\r\n\r\n{}"
	_, err := ReadFrame(bufio.NewReader(strings.NewReader(oversizedHeader)))
	if err == nil {
		t.Fatal("expected error for oversized Content-Length, got nil")
	}
	if !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("unexpected error for oversized Content-Length: %v", err)
	}

	validFrame := "Content-Length: 4\r\n\r\nnull"
	got, err := ReadFrame(bufio.NewReader(strings.NewReader(validFrame)))
	if err != nil {
		t.Fatalf("ReadFrame valid small frame: %v", err)
	}
	if string(got) != "null" {
		t.Fatalf("ReadFrame payload = %q, want %q", string(got), "null")
	}
}

func TestBuildLSPEnv_BlocksUnsafeOverrideKeys(t *testing.T) {
	overrides := []string{
		"NODE_OPTIONS=--require /tmp/evil.js",
		"pythonpath=/tmp/evil-py",
		"RUSTC_WRAPPER=/tmp/evil-rustc",
		"JAVA_TOOL_OPTIONS=-javaagent:/tmp/evil.jar",
		"LD_PRELOAD=/tmp/evil.so",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib",
		"SAFE_CUSTOM_LSP_OPT=1",
	}
	env := buildLSPEnv(overrides)
	envMap := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		envMap[strings.ToUpper(k)] = v
	}

	for _, blocked := range []string{
		"NODE_OPTIONS",
		"PYTHONPATH",
		"RUSTC_WRAPPER",
		"JAVA_TOOL_OPTIONS",
		"LD_PRELOAD",
		"DYLD_INSERT_LIBRARIES",
	} {
		if val, exists := envMap[blocked]; exists {
			t.Fatalf("buildLSPEnv leaked blocked key %s=%q", blocked, val)
		}
	}
	if got := envMap["SAFE_CUSTOM_LSP_OPT"]; got != "1" {
		t.Fatalf("SAFE_CUSTOM_LSP_OPT = %q, want %q", got, "1")
	}
}
