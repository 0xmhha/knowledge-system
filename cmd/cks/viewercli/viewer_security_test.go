package viewercli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/viewerapi"
)

func TestViewerCLI_RejectsSSRFApiURLs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want error
	}{
		{
			name: "cloud metadata SSRF rejected by default",
			args: []string{"--api-url", "http://169.254.169.254/latest/meta-data/"},
			want: httpguard.ErrNonLoopbackURL,
		},
		{
			name: "private network SSRF rejected by default",
			args: []string{"--api-url", "http://10.0.0.1:8081/"},
			want: httpguard.ErrNonLoopbackURL,
		},
		{
			name: "file scheme rejected by default",
			args: []string{"--api-url", "file:///etc/passwd"},
		},
		{
			name: "file scheme still rejected with --allow-remote-api",
			args: []string{"--api-url", "file:///etc/passwd", "--allow-remote-api"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.args)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("expected error wrapping %v, got %v", tc.want, err)
			}
		})
	}

	// Verify --allow-remote-api flag exists and defaults to false.
	flag := NewCmd().Flags().Lookup("allow-remote-api")
	if flag == nil {
		t.Fatal("expected --allow-remote-api flag on viewer command")
	}
	if flag.DefValue != "false" {
		t.Fatalf("--allow-remote-api default = %q, want %q", flag.DefValue, "false")
	}

	// Verify runViewerWithOptions rejects SSRF before launching anything.
	err := runViewerWithOptions(context.Background(), "", "http://169.254.169.254/latest/meta-data/", 0, false, false, io.Discard)
	if !errors.Is(err, httpguard.ErrNonLoopbackURL) {
		t.Fatalf("runViewerWithOptions non-loopback error = %v, want %v", err, httpguard.ErrNonLoopbackURL)
	}
}

func TestViewerHandler_HostOriginAndSecurityHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()

	baseURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	h, err := viewerapi.NewProxyHandler(baseURL, "")
	if err != nil {
		t.Fatalf("viewerapi.NewProxyHandler: %v", err)
	}

	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. Reject non-loopback Host header (DNS rebinding protection).
	reqEvilHost, err := http.NewRequest(http.MethodGet, ts.URL+"/api/manifest", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqEvilHost.Host = "evil.attacker.com"
	respEvilHost, err := http.DefaultClient.Do(reqEvilHost)
	if err != nil {
		t.Fatalf("evil Host request failed: %v", err)
	}
	_ = respEvilHost.Body.Close()
	if respEvilHost.StatusCode != http.StatusForbidden {
		t.Fatalf("Host evil.attacker.com status = %d, want %d", respEvilHost.StatusCode, http.StatusForbidden)
	}

	// 2. Reject cross-origin Origin header.
	reqEvilOrigin, err := http.NewRequest(http.MethodGet, ts.URL+"/api/manifest", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqEvilOrigin.Host = "127.0.0.1:8080"
	reqEvilOrigin.Header.Set("Origin", "https://evil.com")
	respEvilOrigin, err := http.DefaultClient.Do(reqEvilOrigin)
	if err != nil {
		t.Fatalf("evil Origin request failed: %v", err)
	}
	_ = respEvilOrigin.Body.Close()
	if respEvilOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin https://evil.com status = %d, want %d", respEvilOrigin.StatusCode, http.StatusForbidden)
	}

	// 3. Valid loopback request succeeds and carries strict security headers.
	for _, path := range []string{"/", "/api/manifest"} {
		reqOK, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqOK.Host = "127.0.0.1:8080"
		respOK, err := http.DefaultClient.Do(reqOK)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		_ = respOK.Body.Close()
		if respOK.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want %d", path, respOK.StatusCode, http.StatusOK)
		}
		if csp := respOK.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
			t.Fatalf("GET %s missing/weak Content-Security-Policy: %q", path, csp)
		}
		if got := respOK.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := respOK.Header.Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("GET %s X-Frame-Options = %q, want DENY", path, got)
		}
		if got := respOK.Header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("GET %s Referrer-Policy = %q, want no-referrer", path, got)
		}
	}
}

func TestViewerCLI_HTTPTimeoutsAndAuthTokenFile(t *testing.T) {
	srv := newViewerHTTPServer(http.NewServeMux())
	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 5s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 30*time.Second {
		t.Fatalf("ReadTimeout = %v, want 30s", srv.ReadTimeout)
	}
	if srv.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %v, want 120s", srv.IdleTimeout)
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer backend.Close()

	tokFile := filepath.Join(t.TempDir(), "viewercli.token")
	h, cleanup, _, err := buildViewerHandler(viewerConfig{
		apiURL:        backend.URL,
		authTokenFile: tokFile,
	})
	if err != nil {
		t.Fatalf("buildViewerHandler: %v", err)
	}
	defer cleanup()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokFile)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %04o, want 0600", info.Mode().Perm())
		}
	}
	tokBytes, err := os.ReadFile(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(string(tokBytes))

	ts := httptest.NewServer(h)
	defer ts.Close()

	reqNoAuth, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/manifest", nil)
	reqNoAuth.Host = "127.0.0.1:8080"
	respNoAuth, err := http.DefaultClient.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", respNoAuth.StatusCode)
	}

	reqOK, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/manifest", nil)
	reqOK.Host = "127.0.0.1:8080"
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("valid auth status = %d, want 200", respOK.StatusCode)
	}
}

func TestViewerCLI_LoginNotice(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "viewer.token")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // print the startup lines, then shut down at once

	for _, tc := range []struct {
		name, tokenFile string
		wantNotice      bool
	}{{"token on", tokFile, true}, {"token off", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			err := runViewerWithConfig(ctx, viewerConfig{apiURL: "http://127.0.0.1:9", authTokenFile: tc.tokenFile}, &stderr)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			out := stderr.String()
			if got := strings.Contains(out, "password"); got != tc.wantNotice {
				t.Fatalf("login notice present = %t, want %t: %s", got, tc.wantNotice, strings.ReplaceAll(out, dir, "<dir>"))
			}
			if !tc.wantNotice {
				return
			}
			raw, err := os.ReadFile(tokFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, strings.TrimSpace(string(raw))) {
				t.Fatal("startup output contains the token")
			}
			if !strings.Contains(out, tokFile) {
				t.Fatal("startup output does not name the token file")
			}
		})
	}
}
