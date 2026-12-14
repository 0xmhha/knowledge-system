package viewerapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func assertSecurityHeaders(t *testing.T, resp *http.Response, label string) {
	t.Helper()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("%s: unexpected Content-Security-Policy %q", label, csp)
	}
	if !strings.Contains(csp, "object-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "base-uri 'self'") {
		t.Fatalf("%s: missing strict directives in Content-Security-Policy %q", label, csp)
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("%s: Content-Security-Policy must not allow unsafe-eval: %q", label, csp)
	}
	for _, part := range strings.Split(csp, ";") {
		p := strings.TrimSpace(part)
		if strings.HasPrefix(p, "script-src") && strings.Contains(p, "unsafe-inline") {
			t.Fatalf("%s: script-src must not allow unsafe-inline: %q", label, csp)
		}
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", label, got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("%s: X-Frame-Options = %q, want DENY", label, got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("%s: Referrer-Policy = %q, want no-referrer", label, got)
	}
}

// TestTS20_StaticPathTraversalAndSymlinkEscape verifies that os.OpenRoot blocks
// path traversal, sibling-prefix bypasses, and symlinks pointing outside StaticDir.
func TestTS20_StaticPathTraversalAndSymlinkEscape(t *testing.T) {
	parent := t.TempDir()
	staticDir := filepath.Join(parent, "data")
	siblingSecretDir := filepath.Join(parent, "data_secret")
	if err := os.MkdirAll(staticDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(siblingSecretDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const secretMarker = "SUPER_SECRET_TOKEN_DO_NOT_LEAK"
	if err := os.WriteFile(filepath.Join(parent, "secret.txt"), []byte(secretMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingSecretDir, "a.json"), []byte(`{"secret":"`+secretMarker+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(parent, "secret.txt"), filepath.Join(staticDir, "escape_link.txt")); err != nil {
			t.Fatal(err)
		}
	}

	srv, err := New(Config{StaticDir: staticDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Disable automatic redirect following to verify raw 403/404 status on traversal.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Valid static file works.
	respOK, err := client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	bodyOK, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK || !strings.Contains(string(bodyOK), "<html>ok</html>") {
		t.Fatalf("GET / = %d %q, want 200 ok", respOK.StatusCode, string(bodyOK))
	}
	assertSecurityHeaders(t, respOK, "GET /")

	attackPaths := []string{
		"/data/../secret.txt",
		"/../secret.txt",
		"/%2e%2e/secret.txt",
		"/data_secret/a.json",
		"/..\\secret.txt",
	}
	if runtime.GOOS != "windows" {
		attackPaths = append(attackPaths, "/escape_link.txt")
	}

	for _, p := range attackPaths {
		t.Run(p, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, ts.URL+p, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "127.0.0.1:8080"
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request %s: %v", p, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
				t.Fatalf("attack %s returned status %d, want 403 or 404 (body=%q)", p, resp.StatusCode, string(body))
			}
			if strings.Contains(string(body), secretMarker) {
				t.Fatalf("attack %s leaked secret bytes!", p)
			}
			assertSecurityHeaders(t, resp, p)
		})
	}
}

// TestTS21_DNSRebindingOriginAndSecurityHeaders verifies Host validation,
// Origin validation, and strict security headers across 200/403/404 responses.
func TestTS21_DNSRebindingOriginAndSecurityHeaders(t *testing.T) {
	srv, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Non-loopback Host -> 403 Forbidden + security headers.
	reqHost, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqHost.Host = "evil.attacker.com"
	respHost, err := http.DefaultClient.Do(reqHost)
	if err != nil {
		t.Fatal(err)
	}
	_ = respHost.Body.Close()
	if respHost.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host status = %d, want 403", respHost.StatusCode)
	}
	assertSecurityHeaders(t, respHost, "evil Host 403")

	// 2. Non-loopback Origin -> 403 Forbidden + security headers.
	reqOrigin, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqOrigin.Host = "127.0.0.1:8080"
	reqOrigin.Header.Set("Origin", "https://evil.attacker.com")
	respOrigin, err := http.DefaultClient.Do(reqOrigin)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOrigin.Body.Close()
	if respOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Origin status = %d, want 403", respOrigin.StatusCode)
	}
	assertSecurityHeaders(t, respOrigin, "evil Origin 403")

	// 3. Valid static, API, and 404 responses all carry security headers.
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/", http.StatusOK},
		{"/atlas/", http.StatusOK},
		{"/ontology/", http.StatusOK},
		{"/governance/", http.StatusOK},
		{"/ontology/ontology.js", http.StatusNotFound},
		{"/governance/governance.js", http.StatusNotFound},
		{"/api/v2/manifest", http.StatusOK},
		{"/does-not-exist-anywhere.json", http.StatusNotFound},
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+tc.path, nil)
		req.Host = "127.0.0.1:8080"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("GET %s status = %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
		assertSecurityHeaders(t, resp, tc.path)
	}
}

func TestEmbeddedAssetsAndCopyAssetsTo(t *testing.T) {
	dst := t.TempDir()
	if err := CopyAssetsTo(dst); err != nil {
		t.Fatalf("CopyAssetsTo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "index.html")); err != nil {
		t.Fatalf("expected index.html in exported dir: %v", err)
	}

	active, err := activeAssets(fstest.MapFS{
		"index.html":     {Data: []byte("stub")},
		"app/index.html": {Data: []byte("built")},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := fs.ReadFile(active, "index.html")
	if err != nil || string(got) != "built" {
		t.Fatalf("activeAssets = %q, %v; want built", string(got), err)
	}

	if _, err := activeAssets(fstest.MapFS{
		"index.html":     {Data: []byte("stub")},
		"app/index.html": {Mode: fs.ModeDir},
	}); err == nil {
		t.Fatal("expected error for directory app/index.html")
	}

	if _, err := New(Config{StaticDir: filepath.Join(t.TempDir(), "missing")}); err == nil || errors.Is(err, nil) {
		t.Fatal("expected error opening missing StaticDir")
	}
}

func TestComputeStaticCSP_ExtractsInlineScriptHashes(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": {Data: []byte(`<html><head><script src="/_next/static/app.js"></script><script>self.__next_f.push([0])</script></head><body><script data-x=">">console.log("hi")</script></body></html>`)},
	}
	csp := computeStaticCSP(fsys)
	if strings.Count(csp, "'sha256-") != 2 {
		t.Fatalf("expected 2 inline script hashes in CSP, got: %q", csp)
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("CSP must not contain unsafe-eval: %q", csp)
	}
}

// TestNewProxyHandler_EnforcesSecurityHeadersOverUpstream verifies that
// NewProxyHandler overwrites weak or hostile upstream headers via
// proxy.ModifyResponse with httpguard's strict browser-hardening headers and
// rejects non-loopback Host/Origin requests with 403 Forbidden.
func TestNewProxyHandler_EnforcesSecurityHeadersOverUpstream(t *testing.T) {
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Set("X-Frame-Options", "ALLOWALL")
		w.Header().Set("X-Content-Type-Options", "invalid")
		w.Header().Set("Referrer-Policy", "unsafe-url")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	apiBase, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}

	staticDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html><body>proxy-ok</body></html>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	handler, err := NewProxyHandler(apiBase, staticDir)
	if err != nil {
		t.Fatalf("NewProxyHandler: %v", err)
	}
	if c, ok := handler.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}

	ts := httptest.NewServer(handler)
	defer ts.Close()

	// 1. Proxied routes overwrite hostile upstream headers with httpguard's strict headers.
	for _, p := range []string{"/api/v2/manifest", "/data/graph.json", "/config", "/query"} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+p, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", p, err)
		}
		req.Host = "127.0.0.1:8080"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%q)", p, resp.StatusCode, string(body))
		}
		assertSecurityHeaders(t, resp, "proxy "+p)
		cspVals := resp.Header.Values("Content-Security-Policy")
		if len(cspVals) == 0 {
			t.Fatalf("GET %s missing Content-Security-Policy", p)
		}
		for _, v := range cspVals {
			if strings.Contains(v, "default-src *") || !strings.Contains(v, "default-src 'self'") || !strings.Contains(v, "object-src 'none'") {
				t.Fatalf("GET %s Content-Security-Policy was not overwritten: %v", p, cspVals)
			}
		}
		xfoVals := resp.Header.Values("X-Frame-Options")
		if len(xfoVals) == 0 {
			t.Fatalf("GET %s missing X-Frame-Options", p)
		}
		for _, v := range xfoVals {
			if v != "DENY" {
				t.Fatalf("GET %s X-Frame-Options = %v, want all DENY", p, xfoVals)
			}
		}
		for _, v := range resp.Header.Values("X-Content-Type-Options") {
			if v != "nosniff" {
				t.Fatalf("GET %s X-Content-Type-Options = %v, want all nosniff", p, resp.Header.Values("X-Content-Type-Options"))
			}
		}
		for _, v := range resp.Header.Values("Referrer-Policy") {
			if v != "no-referrer" {
				t.Fatalf("GET %s Referrer-Policy = %v, want all no-referrer", p, resp.Header.Values("Referrer-Policy"))
			}
		}
	}

	hitsBeforeReject := upstreamHits.Load()

	// 2. Non-loopback Host is rejected with 403 Forbidden before reaching upstream.
	reqHost, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqHost.Host = "evil.attacker.com"
	respHost, err := http.DefaultClient.Do(reqHost)
	if err != nil {
		t.Fatalf("evil Host request: %v", err)
	}
	_ = respHost.Body.Close()
	if respHost.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host status = %d, want 403", respHost.StatusCode)
	}
	assertSecurityHeaders(t, respHost, "proxy evil Host 403")

	// 3. Non-loopback Origin is rejected with 403 Forbidden before reaching upstream.
	reqOrigin, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqOrigin.Host = "127.0.0.1:8080"
	reqOrigin.Header.Set("Origin", "https://evil.attacker.com")
	respOrigin, err := http.DefaultClient.Do(reqOrigin)
	if err != nil {
		t.Fatalf("evil Origin request: %v", err)
	}
	_ = respOrigin.Body.Close()
	if respOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Origin status = %d, want 403", respOrigin.StatusCode)
	}
	assertSecurityHeaders(t, respOrigin, "proxy evil Origin 403")

	if upstreamHits.Load() != hitsBeforeReject {
		t.Fatalf("rejected Host/Origin requests reached upstream (%d -> %d)", hitsBeforeReject, upstreamHits.Load())
	}

	// 4. X-Forwarded-Host and Forwarded host= smuggling are rejected before upstream.
	for _, tc := range []struct {
		header string
		value  string
	}{
		{"X-Forwarded-Host", "evil.example"},
		{"X-Forwarded-Host", "127.0.0.1:3001"},
		{"Forwarded", "for=127.0.0.1; host=127.0.0.1:3001"},
	} {
		reqFwd, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
		reqFwd.Host = "127.0.0.1:8080"
		reqFwd.Header.Set(tc.header, tc.value)
		respFwd, err := http.DefaultClient.Do(reqFwd)
		if err != nil {
			t.Fatalf("%s=%q request: %v", tc.header, tc.value, err)
		}
		_ = respFwd.Body.Close()
		if respFwd.StatusCode != http.StatusForbidden {
			t.Fatalf("%s=%q status = %d, want 403", tc.header, tc.value, respFwd.StatusCode)
		}
		assertSecurityHeaders(t, respFwd, "proxy "+tc.header+" 403")
	}
	if upstreamHits.Load() != hitsBeforeReject {
		t.Fatalf("forwarded-host requests reached upstream (%d -> %d)", hitsBeforeReject, upstreamHits.Load())
	}
}

func TestNewProxyHandler_TransportTimeoutsAndStalledUpstream(t *testing.T) {
	tr := newProxyTransport(defaultProxyRespHeaderTimeout)
	if tr.DialContext == nil {
		t.Fatal("expected non-nil DialContext on proxy transport")
	}
	if tr.TLSHandshakeTimeout != 5*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 5s", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 30s", tr.ResponseHeaderTimeout)
	}
	if tr.IdleConnTimeout != 60*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 60s", tr.IdleConnTimeout)
	}
	if tr.MaxIdleConns != 32 || tr.MaxIdleConnsPerHost != 16 {
		t.Fatalf("idle conn limits = (%d, %d), want (32, 16)", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}

	release := make(chan struct{})
	defer close(release)

	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer stalled.Close()

	apiBase, err := url.Parse(stalled.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}

	staticDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	handler, err := newProxyHandlerWithTransport(apiBase, staticDir, newProxyTransport(50*time.Millisecond))
	if err != nil {
		t.Fatalf("newProxyHandlerWithTransport: %v", err)
	}
	if c, ok := handler.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}

	ts := httptest.NewServer(handler)
	defer ts.Close()

	start := time.Now()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "127.0.0.1:8080"

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed instead of returning 502: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("stalled upstream took %v, expected prompt ResponseHeaderTimeout", elapsed)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("stalled upstream status = %d, want 502 (body=%q)", resp.StatusCode, string(body))
	}
	assertSecurityHeaders(t, resp, "stalled upstream 502")
}

func TestViewerAPI_PostBoundsAndFlowBFSCaps(t *testing.T) {
	mem := memory.New()
	defer func() { _ = mem.Close() }()

	vg, err := mem.BeginViewGen(0, "bfs-cap", false)
	if err != nil {
		t.Fatal(err)
	}
	const totalNodes = 560
	syms := make([]model.Symbol, totalNodes)
	for i := 0; i < totalNodes; i++ {
		syms[i] = model.Symbol{
			SymPK:         int64(i + 1),
			ViewGen:       vg,
			SymbolID:      fmt.Sprintf("go:m:f.go#S%03d", i),
			Language:      "go",
			Kind:          "callable",
			Name:          fmt.Sprintf("S%03d", i),
			SimpleName:    fmt.Sprintf("S%03d", i),
			QualifiedName: fmt.Sprintf("m.S%03d", i),
			Layer:         model.LayerProduction,
		}
	}
	if err := mem.InsertSymbols(syms); err != nil {
		t.Fatal(err)
	}
	edges := make([]model.Edge, 0, totalNodes-1)
	for i := 1; i < totalNodes; i++ {
		// Connect 0 -> 1..20 -> ... chaining so depth reaches >= 10 and >500 nodes reachable.
		parentPK := int64(1)
		if i > 60 {
			parentPK = int64((i-1)/4 + 1)
		}
		edges = append(edges, model.Edge{
			ViewGen:    vg,
			SrcPK:      parentPK,
			DstPK:      int64(i + 1),
			KindID:     model.EdgeCalls,
			Line:       i,
			Count:      1,
			Provenance: model.TierCompilerVerified,
		})
	}
	if err := mem.InsertEdges(edges); err != nil {
		t.Fatal(err)
	}
	if err := mem.PublishViewGen(vg); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{Graph: mem.Graph()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	// 1. Oversized IDs array (> 256) returns 400 Bad Request across v2 and legacy POST endpoints.
	tooMany := make([]string, maxPostIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("id-%d", i)
	}
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/api/v2/graph/nodes", map[string]any{"ids": tooMany}},
		{"/api/nodes-by-ids", map[string]any{"ids": tooMany}},
		{"/api/v2/graph/edges", map[string]any{"node_ids": tooMany}},
		{"/api/v2/graph/edges", map[string]any{"ids": tooMany}},
		{"/api/edges", map[string]any{"node_ids": tooMany}},
	} {
		rec := doViewerReq(t, srv, http.MethodPost, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s with %d IDs = %d, want 400 (body=%s)", tc.path, len(tooMany), rec.Code, rec.Body.String())
		}
	}

	// Boundary: exactly 256 IDs is accepted (200 OK).
	exactMax := tooMany[:maxPostIDs]
	recOK := doViewerReq(t, srv, http.MethodPost, "/api/v2/graph/nodes", map[string]any{"ids": exactMax})
	if recOK.Code != http.StatusOK {
		t.Fatalf("POST /api/v2/graph/nodes with %d IDs = %d, want 200", len(exactMax), recOK.Code)
	}

	// 2. Oversized POST JSON body (> 1 MiB) returns 413 Request Entity Too Large.
	bigPayload := `{"ids":["` + strings.Repeat("a", maxRequestBodyBytes+1024) + `"]}`
	reqBig := httptest.NewRequest(http.MethodPost, "/api/v2/graph/nodes", strings.NewReader(bigPayload))
	reqBig.Host = "127.0.0.1:8080"
	reqBig.Header.Set("Content-Type", "application/json")
	recBig := httptest.NewRecorder()
	srv.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized JSON body status = %d, want 413 (body=%s)", recBig.Code, recBig.Body.String())
	}

	// Chunked oversized JSON body (ContentLength = -1) also returns 413.
	reqChunked := httptest.NewRequest(http.MethodPost, "/api/v2/graph/nodes", bytes.NewReader([]byte(bigPayload)))
	reqChunked.Host = "127.0.0.1:8080"
	reqChunked.ContentLength = -1
	reqChunked.Header.Set("Content-Type", "application/json")
	recChunked := httptest.NewRecorder()
	srv.ServeHTTP(recChunked, reqChunked)
	if recChunked.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversized JSON body status = %d, want 413", recChunked.Code)
	}

	// 3. Flow BFS depth is clamped <= 8 and visited nodes capped <= 500.
	recFlow := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/flow?seed=m.S000&depth=99", nil)
	if recFlow.Code != http.StatusOK {
		t.Fatalf("flow status = %d, body=%s", recFlow.Code, recFlow.Body.String())
	}
	var flowResp struct {
		Depth int            `json:"depth"`
		Nodes []graphNodeDTO `json:"nodes"`
	}
	if err := json.Unmarshal(recFlow.Body.Bytes(), &flowResp); err != nil {
		t.Fatal(err)
	}
	if flowResp.Depth != maxFlowBFSDepth {
		t.Fatalf("flow depth = %d, want %d", flowResp.Depth, maxFlowBFSDepth)
	}
	if len(flowResp.Nodes) > maxFlowBFSNodes || len(flowResp.Nodes) == 0 {
		t.Fatalf("flow nodes len = %d, want in [1, %d]", len(flowResp.Nodes), maxFlowBFSNodes)
	}
}

func TestViewerAPI_OptInBearerTokenAuth(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "viewer.token")
	tok, err := httpguard.LoadOrCreateTokenFile(tokenPath)
	if err != nil {
		t.Fatalf("LoadOrCreateTokenFile: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %04o, want 0600", info.Mode().Perm())
		}
	}

	srv, err := New(Config{AuthToken: tok})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Missing token -> 401.
	recMissing := doViewerReq(t, srv, http.MethodGet, "/api/v2/manifest", nil)
	if recMissing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", recMissing.Code)
	}
	if got := recMissing.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
	}

	// Wrong token -> 401.
	reqWrong := httptest.NewRequest(http.MethodGet, "/api/v2/manifest", nil)
	reqWrong.Host = "127.0.0.1:8080"
	reqWrong.Header.Set("Authorization", "Bearer wrong-token")
	recWrong := httptest.NewRecorder()
	srv.ServeHTTP(recWrong, reqWrong)
	if recWrong.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", recWrong.Code)
	}

	// Valid Bearer token -> 200.
	reqOK := httptest.NewRequest(http.MethodGet, "/api/v2/manifest", nil)
	reqOK.Host = "127.0.0.1:8080"
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200", recOK.Code)
	}
}
