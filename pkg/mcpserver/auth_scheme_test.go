package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// Browsers attach Basic credentials to requests on their own, so the MCP
// endpoint must keep accepting bearer tokens only.
func TestMCPAuthStaysBearerOnly(t *testing.T) {
	const token = "test-token"
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := buildGuardedHTTPHandler(next, "/mcp", HTTPConfig{AuthToken: token})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "127.0.0.1:8080"
	req.SetBasicAuth("cks", token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("basic credentials status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, []string{"Bearer"}) {
		t.Fatalf("WWW-Authenticate = %q, want only Bearer", got)
	}
}
