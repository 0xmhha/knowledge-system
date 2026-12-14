package vector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestHTTPReranker_EndpointValidationAndOptIn(t *testing.T) {
	t.Setenv(httpguard.AllowRemoteEndpointEnv, "")

	for _, u := range []string{
		"http://127.0.0.1:11434",
		"http://localhost:11434",
		"http://[::1]:11434",
	} {
		if err := ValidateEndpointURL(u, false); err != nil {
			t.Fatalf("ValidateEndpointURL(%q, false) unexpected error: %v", u, err)
		}
	}

	cands := []RerankCandidate{
		{ID: "a", Title: "A", Body: "alpha", BaseScore: 0.5},
	}

	// Non-loopback endpoints are rejected by default before any HTTP call.
	for _, bad := range []string{
		"http://evil.example:11434",
		"http://169.254.169.254",
		"http://169.254.169.254/latest/meta-data/",
	} {
		called := false
		hr := NewHTTPReranker(HTTPRerankerOptions{
			Endpoint: bad,
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					called = true
					return nil, errors.New("network should not be reached")
				}),
			},
		})
		_, err := hr.Rerank(context.Background(), "alpha", cands, 1)
		if !errors.Is(err, httpguard.ErrNonLoopbackURL) {
			t.Fatalf("Rerank(%q) = %v, want ErrNonLoopbackURL", bad, err)
		}
		if called {
			t.Fatalf("Rerank(%q) attempted network call for rejected endpoint", bad)
		}
	}

	// Explicit AllowRemote: true permits remote endpoints.
	mockClient := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"results":[{"index":0,"relevance_score":0.9}]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	hrAllowed := NewHTTPReranker(HTTPRerankerOptions{
		Endpoint:    "http://evil.example:11434",
		AllowRemote: true,
		HTTPClient:  mockClient,
	})
	out, err := hrAllowed.Rerank(context.Background(), "alpha", cands, 1)
	if err != nil || len(out) != 1 || out[0].BaseScore != 0.9 {
		t.Fatalf("AllowRemote Rerank failed: out=%+v err=%v", out, err)
	}

	// CKV_ALLOW_REMOTE_ENDPOINT=1 permits remote endpoints.
	t.Setenv(httpguard.AllowRemoteEndpointEnv, "1")
	hrEnv := NewHTTPReranker(HTTPRerankerOptions{
		Endpoint:   "http://evil.example:11434",
		HTTPClient: mockClient,
	})
	outEnv, err := hrEnv.Rerank(context.Background(), "alpha", cands, 1)
	if err != nil || len(outEnv) != 1 || outEnv[0].BaseScore != 0.9 {
		t.Fatalf("env opt-in Rerank failed: out=%+v err=%v", outEnv, err)
	}

	// Non-http/https schemes remain rejected even with CKV_ALLOW_REMOTE_ENDPOINT=1.
	hrScheme := NewHTTPReranker(HTTPRerankerOptions{
		Endpoint:   "file:///etc/passwd",
		HTTPClient: mockClient,
	})
	if _, err := hrScheme.Rerank(context.Background(), "alpha", cands, 1); err == nil {
		t.Fatal("expected file:// scheme to be rejected even with env opt-in")
	}
}

func TestHTTPReranker_BlocksRedirectSSRF(t *testing.T) {
	t.Setenv(httpguard.AllowRemoteEndpointEnv, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	hr := NewHTTPReranker(HTTPRerankerOptions{
		Endpoint: srv.URL,
		Timeout:  time.Second,
	})
	_, err := hr.Rerank(context.Background(), "q", []RerankCandidate{{ID: "a", Body: "x"}}, 1)
	if !errors.Is(err, httpguard.ErrNonLoopbackURL) {
		t.Fatalf("redirect SSRF = %v, want ErrNonLoopbackURL", err)
	}
}
