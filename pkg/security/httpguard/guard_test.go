package httpguard

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func assertSecurityHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	want := map[string]string{
		"Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
	}
	for k, v := range want {
		if got := resp.Header.Get(k); got != v {
			t.Fatalf("header %s = %q, want %q", k, got, v)
		}
	}
}

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		hostport string
		want     bool
	}{
		{"localhost", true},
		{"localhost:8080", true},
		{"LOCALHOST:3000", true},
		{"127.0.0.1", true},
		{"127.0.0.1:8080", true},
		{"127.0.1.5:9000", true},
		{"::1", true},
		{"[::1]", true},
		{"[::1]:8080", true},
		{"evil.attacker.com", false},
		{"evil.attacker.com:8080", false},
		{"localhost.evil.com", false},
		{"169.254.169.254", false},
		{"10.0.0.1:8080", false},
		{"192.168.1.1", false},
		{"0.0.0.0:8080", false},
		{"127.0.0.1:", false},
		{"127.0.0.1:notaport", false},
		{"", false},
		{" 127.0.0.1", false},
	}

	for _, tc := range cases {
		if got := IsLoopbackHost(tc.hostport); got != tc.want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", tc.hostport, got, tc.want)
		}
	}
}

func TestWrapLocalServer_HostOriginAndHeaders(t *testing.T) {
	handler := WrapLocalServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	allowedHosts := []string{
		"127.0.0.1:8080",
		"localhost:8080",
		"[::1]:8080",
	}
	for _, host := range allowedHosts {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		resp := rec.Result()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Host %q: status = %d, want 200", host, resp.StatusCode)
		}
		assertSecurityHeaders(t, resp)
	}

	// Non-loopback Host -> 403 + security headers still present.
	reqEvilHost := httptest.NewRequest(http.MethodGet, "http://evil.attacker.com/", nil)
	reqEvilHost.Host = "evil.attacker.com"
	recEvilHost := httptest.NewRecorder()
	handler.ServeHTTP(recEvilHost, reqEvilHost)
	if recEvilHost.Code != http.StatusForbidden {
		t.Fatalf("evil Host status = %d, want 403", recEvilHost.Code)
	}
	assertSecurityHeaders(t, recEvilHost.Result())

	// Cross-origin Origin -> 403 + security headers still present.
	reqEvilOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api", nil)
	reqEvilOrigin.Host = "127.0.0.1:8080"
	reqEvilOrigin.Header.Set("Origin", "https://evil.com")
	recEvilOrigin := httptest.NewRecorder()
	handler.ServeHTTP(recEvilOrigin, reqEvilOrigin)
	if recEvilOrigin.Code != http.StatusForbidden {
		t.Fatalf("evil Origin status = %d, want 403", recEvilOrigin.Code)
	}
	assertSecurityHeaders(t, recEvilOrigin.Result())

	// Null Origin -> 403.
	reqNullOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api", nil)
	reqNullOrigin.Host = "127.0.0.1:8080"
	reqNullOrigin.Header.Set("Origin", "null")
	recNullOrigin := httptest.NewRecorder()
	handler.ServeHTTP(recNullOrigin, reqNullOrigin)
	if recNullOrigin.Code != http.StatusForbidden {
		t.Fatalf("null Origin status = %d, want 403", recNullOrigin.Code)
	}
	assertSecurityHeaders(t, recNullOrigin.Result())

	// Loopback Origin -> 200.
	reqGoodOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api", nil)
	reqGoodOrigin.Host = "127.0.0.1:8080"
	reqGoodOrigin.Header.Set("Origin", "http://localhost:3000")
	recGoodOrigin := httptest.NewRecorder()
	handler.ServeHTTP(recGoodOrigin, reqGoodOrigin)
	if recGoodOrigin.Code != http.StatusOK {
		t.Fatalf("loopback Origin status = %d, want 200", recGoodOrigin.Code)
	}
	assertSecurityHeaders(t, recGoodOrigin.Result())
}

func TestLoopbackHostOnly_ForwardedHostRejection(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	wrapped := WrapLocalServer(inner)
	wrappedCSP := WrapLocalServerWithCSP("default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'", inner)
	direct := LoopbackHostOnly(inner)

	cases := []struct {
		name       string
		headers    map[string][]string
		wantStatus int
	}{
		{
			name:       "rejects X-Forwarded-Host evil.example",
			headers:    map[string][]string{"X-Forwarded-Host": {"evil.example"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "rejects X-Forwarded-Host loopback smuggling",
			headers:    map[string][]string{"X-Forwarded-Host": {"127.0.0.1:3001"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "rejects multiple X-Forwarded-Host with non-empty entry",
			headers:    map[string][]string{"X-Forwarded-Host": {"", "127.0.0.1:3001"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "allows empty X-Forwarded-Host",
			headers:    map[string][]string{"X-Forwarded-Host": {""}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "rejects Forwarded with host=evil.example",
			headers:    map[string][]string{"Forwarded": {"for=192.0.2.1; host=evil.example"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "rejects Forwarded with uppercase HOST loopback",
			headers:    map[string][]string{"Forwarded": {"for=127.0.0.1; HOST=\"127.0.0.1:3001\""}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "rejects Forwarded with comma-separated element containing host=",
			headers:    map[string][]string{"Forwarded": {"for=127.0.0.1, proto=http;host=127.0.0.1:3001"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "allows Forwarded without host=",
			headers:    map[string][]string{"Forwarded": {"for=127.0.0.1; proto=http; by=127.0.0.1"}},
			wantStatus: http.StatusOK,
		},
		{
			name:       "allows quoted value containing semicolon host= inside for param",
			headers:    map[string][]string{"Forwarded": {"for=\"proxy;host=evil\"; proto=http"}},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, h := range map[string]http.Handler{
				"WrapLocalServer":        wrapped,
				"WrapLocalServerWithCSP": wrappedCSP,
				"LoopbackHostOnly":       direct,
			} {
				req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v2/manifest", nil)
				req.Host = "127.0.0.1:8080"
				for k, vals := range tc.headers {
					for _, v := range vals {
						req.Header.Add(k, v)
					}
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				resp := rec.Result()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("%s: status = %d, want %d", name, resp.StatusCode, tc.wantStatus)
				}
				if name != "LoopbackHostOnly" {
					assertSecurityHeaders(t, resp)
				}
			}
		})
	}
}

func TestValidateLoopbackURL(t *testing.T) {
	validLoopback := []string{
		"http://127.0.0.1:8081",
		"http://127.0.0.1:8081/v1/embeddings",
		"http://localhost:11434/api/tags",
		"https://[::1]:8443/health",
	}
	for _, raw := range validLoopback {
		u, err := ValidateLoopbackURL(raw, false)
		if err != nil {
			t.Fatalf("ValidateLoopbackURL(%q, false) unexpected error: %v", raw, err)
		}
		if u == nil {
			t.Fatalf("ValidateLoopbackURL(%q, false) returned nil URL", raw)
		}
	}

	nonLoopbackRejected := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1:8080/",
		"http://192.168.1.10/",
		"https://example.com/api",
	}
	for _, raw := range nonLoopbackRejected {
		_, err := ValidateLoopbackURL(raw, false)
		if !errors.Is(err, ErrNonLoopbackURL) {
			t.Fatalf("ValidateLoopbackURL(%q, false) = %v, want ErrNonLoopbackURL", raw, err)
		}
	}

	// Remote allowed only when allowRemote == true.
	if _, err := ValidateLoopbackURL("https://api.example.com/v1", true); err != nil {
		t.Fatalf("ValidateLoopbackURL remote allowed failed: %v", err)
	}

	alwaysRejected := []string{
		"file:///etc/passwd",
		"gopher://127.0.0.1:8080/",
		"http://user:pass@127.0.0.1:8080",
		"http:///nohost",
		"",
	}
	for _, raw := range alwaysRejected {
		if _, err := ValidateLoopbackURL(raw, false); err == nil {
			t.Fatalf("ValidateLoopbackURL(%q, false) unexpectedly succeeded", raw)
		}
		if _, err := ValidateLoopbackURL(raw, true); err == nil {
			t.Fatalf("ValidateLoopbackURL(%q, true) unexpectedly succeeded", raw)
		}
	}
}

func TestContentSecurityPolicyWithScriptHashes(t *testing.T) {
	sum := sha256.Sum256([]byte("self.__next_f.push([0])"))
	validHash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"

	csp := ContentSecurityPolicyWithScriptHashes([]string{
		validHash,
		validHash, // duplicate ignored
		"'unsafe-inline'",
		"'unsafe-eval'",
		"'sha256-invalid; script-src *'",
		"'sha256-not32bytes'",
	})

	if !strings.Contains(csp, "script-src 'self' "+validHash+";") {
		t.Fatalf("unexpected script-src in CSP: %q", csp)
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("CSP must never contain unsafe-eval: %q", csp)
	}
	if strings.Count(csp, "unsafe-inline") != 1 || !strings.Contains(csp, "style-src 'self' 'unsafe-inline'") {
		t.Fatalf("script-src must not allow unsafe-inline: %q", csp)
	}
	if !strings.Contains(csp, "object-src 'none'") {
		t.Fatalf("CSP must restrict object-src 'none': %q", csp)
	}

	h := WrapLocalServerWithCSP(csp, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	req.Host = "127.0.0.1:8080"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Security-Policy"); got != csp {
		t.Fatalf("CSP header = %q, want %q", got, csp)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
}
