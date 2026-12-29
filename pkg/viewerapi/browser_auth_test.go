package viewerapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const testViewerToken = "test-token"

// stubBackend is the server behind the proxy; it records what it receives.
type stubBackend struct {
	status     int
	earlyHints bool // send an informational response first
	got        http.Header
}

func (b *stubBackend) RoundTrip(r *http.Request) (*http.Response, error) {
	b.got = r.Header.Clone()
	if b.earlyHints {
		trace := httptrace.ContextClientTrace(r.Context())
		if err := trace.Got1xxResponse(http.StatusEarlyHints, textproto.MIMEHeader{}); err != nil {
			return nil, err
		}
	}
	h := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"max-age=60"}}
	if b.status == http.StatusUnauthorized {
		h.Set("WWW-Authenticate", `Basic realm="backend"`)
	}
	return &http.Response{StatusCode: b.status, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

func TestProxyCredentialBoundary(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name          string
		viewerToken   string
		backendStatus int
		wantStatus    int
		wantForwarded bool
		wantChallenge bool
		wantCache     string
	}{
		{"token on: own credential stays here", testViewerToken, 200, 200, false, false, "no-store"},
		{"token on: backend 401 becomes 502 without a prompt", testViewerToken, 401, 502, false, false, "no-store"},
		{"token off: credential passes through", "", 200, 200, true, false, "max-age=60"},
		{"token off: backend challenge reaches the browser", "", 401, 401, true, true, "max-age=60"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &stubBackend{status: tc.backendStatus}
			h, err := newProxyHandlerWithTransportAndAuth(base, "", tc.viewerToken, backend)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v2/manifest", nil)
			req.Host = "127.0.0.1:8080"
			req.SetBasicAuth("cks", testViewerToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := backend.got.Get("Authorization") != ""; got != tc.wantForwarded {
				t.Errorf("credential forwarded to backend = %t, want %t", got, tc.wantForwarded)
			}
			if got := rec.Header().Get("WWW-Authenticate") != ""; got != tc.wantChallenge {
				t.Errorf("backend challenge forwarded = %t, want %t", got, tc.wantChallenge)
			}
			if got := rec.Header().Values("Cache-Control"); !slices.Equal(got, []string{tc.wantCache}) {
				t.Errorf("Cache-Control = %q, want only %q", got, tc.wantCache)
			}
			if tc.wantStatus == http.StatusBadGateway && !strings.Contains(rec.Body.String(), "proxy_upstream_auth") {
				t.Errorf("body = %q, want proxy_upstream_auth", rec.Body.String())
			}
		})
	}
}

// finalResponseRecorder skips informational responses, which
// httptest.ResponseRecorder would record as the final one.
type finalResponseRecorder struct{ *httptest.ResponseRecorder }

func (r finalResponseRecorder) WriteHeader(code int) {
	if code >= http.StatusOK {
		r.ResponseRecorder.WriteHeader(code)
	}
}

// The reverse proxy clears the response headers after each informational
// response, so no-store has to survive that.
func TestProxyNoStoreAfterInformationalResponse(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	for _, backendStatus := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(backendStatus), func(t *testing.T) {
			backend := &stubBackend{status: backendStatus, earlyHints: true}
			h, err := newProxyHandlerWithTransportAndAuth(base, "", testViewerToken, backend)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v2/manifest", nil)
			req.Host = "127.0.0.1:8080"
			req.SetBasicAuth("cks", testViewerToken)
			rec := finalResponseRecorder{httptest.NewRecorder()}
			h.ServeHTTP(rec, req)
			if got := rec.Header().Values("Cache-Control"); !slices.Equal(got, []string{"no-store"}) {
				t.Fatalf("Cache-Control = %q, want only no-store", got)
			}
		})
	}
}

func TestTokenModeResponses(t *testing.T) {
	cases := []struct {
		name  string
		token string
		login bool
		path  string
		site  string
		want  int
	}{
		{"page without login", testViewerToken, false, "/", "", 401},
		{"data without login", testViewerToken, false, "/api/v2/manifest", "", 401},
		{"page after login", testViewerToken, true, "/", "none", 200},
		{"data from the dashboard", testViewerToken, true, "/api/v2/manifest", "same-origin", 200},
		{"data from a typed address", testViewerToken, true, "/api/v2/manifest", "none", 200},
		{"data from a command-line client", testViewerToken, true, "/api/v2/manifest", "", 200},
		{"data from another port", testViewerToken, true, "/api/v2/manifest", "same-site", 403},
		{"data from another site", testViewerToken, true, "/api/v2/manifest", "cross-site", 403},
		{"config from another site", testViewerToken, true, "/config", "cross-site", 403},
		{"query from another site", testViewerToken, true, "/query?q=a", "cross-site", 403},
		{"points from another site", testViewerToken, true, "/data/points.json", "cross-site", 403},
		{"link from another site opens the page", testViewerToken, true, "/", "cross-site", 200},
		{"token off is unchanged", "", false, "/api/v2/manifest", "cross-site", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := New(Config{AuthToken: tc.token})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = srv.Close() }()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = "127.0.0.1:8080"
			if tc.login {
				req.SetBasicAuth("cks", testViewerToken)
			}
			if tc.site != "" {
				req.Header.Set("Sec-Fetch-Site", tc.site)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if got, want := rec.Header().Get("Cache-Control") == "no-store", tc.token != ""; got != want {
				t.Fatalf("no-store = %t, want %t", got, want)
			}
		})
	}
}
