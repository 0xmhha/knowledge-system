package viewerapi

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
)

func assertSecurityHeaders(t *testing.T, resp *http.Response, label string) {
	t.Helper()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("%s: unexpected Content-Security-Policy %q", label, csp)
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
		{"/ontology/", http.StatusOK},
		{"/ontology/ontology.js", http.StatusOK},
		{"/governance/", http.StatusOK},
		{"/governance/governance.js", http.StatusOK},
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
