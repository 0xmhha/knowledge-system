// Package viewerapi provides the Pure-Go L4 HTTP API and static asset server
// for the CKS knowledge dashboard, backed strictly by narrow read-only SPI
// ports and protected by pkg/security/httpguard and pkg/security/redact.
package viewerapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	maxRequestBodyBytes             = 1 << 20 // 1 MiB
	defaultProxyDialTimeout         = 5 * time.Second
	defaultProxyTLSHandshakeTimeout = 5 * time.Second
	defaultProxyRespHeaderTimeout   = 30 * time.Second
	defaultProxyIdleConnTimeout     = 60 * time.Second
	defaultProxyMaxIdleConns        = 32
	defaultProxyMaxIdleConnsPerHost = 16
)

// Config configures a read-only viewerapi Server.
type Config struct {
	Graph         spi.GraphReader
	Vector        spi.VectorReader
	Ontology      spi.OntologyStore
	Governance    spi.GovernanceStore
	QueryEmbedder spi.QueryEmbedder // optional: live query projection for vector search
	StaticDir     string            // optional: serve static assets safely via os.OpenRoot
	AssetsFS      fs.FS             // optional: override embedded assets when StaticDir is empty
	DBLabel       string            // optional: sanitized display label (never raw host path)
	AuthToken     string            // optional: bearer token or browser login password required when non-empty
}

// Options aliases Config for callers preferring Options naming.
type Options = Config

// Server exposes the unified /api/v2/* read-only HTTP API, backward-compatible
// legacy endpoints, and hardened static dashboard assets.
type Server struct {
	cfg     Config
	mux     *http.ServeMux
	handler http.Handler
	root    *os.Root
	csp     string

	pcaMu    sync.RWMutex
	pcaCache *cachedPCA
}

// New constructs a hardened viewerapi Server from cfg.
func New(cfg Config) (*Server, error) {
	s := &Server{
		cfg: cfg,
		mux: http.NewServeMux(),
	}
	assetFS, err := s.mountStatic()
	if err != nil {
		return nil, err
	}
	s.csp = computeStaticCSP(assetFS)
	s.registerRoutes()
	s.handler = httpguard.WrapLocalServerWithCSP(s.csp, protectWithToken(cfg.AuthToken, pathTraversalGuard(s.mux)))
	return s, nil
}

// NewHandler constructs a ready-to-serve http.Handler from cfg.
func NewHandler(cfg Config) (http.Handler, error) {
	return New(cfg)
}

// NewProxyHandler constructs a hardened static-asset handler that reverse-proxies
// /api/*, /data/*, /config, and /query to apiBase (validated as loopback unless
// explicitly allowed by the caller prior to calling NewProxyHandler).
func NewProxyHandler(apiBase *url.URL, staticDir string) (http.Handler, error) {
	return NewProxyHandlerWithAuth(apiBase, staticDir, "")
}

// NewProxyHandlerWithAuth constructs a hardened static-asset proxy handler that
// requires authToken when it is non-empty. The token protects this server only:
// it is never forwarded, and a backend that asks for its own credentials is
// reported as 502 Bad Gateway.
func NewProxyHandlerWithAuth(apiBase *url.URL, staticDir, authToken string) (http.Handler, error) {
	return newProxyHandlerWithTransportAndAuth(apiBase, staticDir, authToken, newProxyTransport(defaultProxyRespHeaderTimeout))
}

func newProxyTransport(responseHeaderTimeout time.Duration) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   defaultProxyDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   defaultProxyTLSHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		IdleConnTimeout:       defaultProxyIdleConnTimeout,
		MaxIdleConns:          defaultProxyMaxIdleConns,
		MaxIdleConnsPerHost:   defaultProxyMaxIdleConnsPerHost,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func newProxyHandlerWithTransport(apiBase *url.URL, staticDir string, transport http.RoundTripper) (http.Handler, error) {
	return newProxyHandlerWithTransportAndAuth(apiBase, staticDir, "", transport)
}

func newProxyHandlerWithTransportAndAuth(apiBase *url.URL, staticDir, authToken string, transport http.RoundTripper) (http.Handler, error) {
	if apiBase == nil {
		return nil, errors.New("viewerapi: apiBase is required")
	}
	s := &Server{
		cfg: Config{StaticDir: staticDir, AuthToken: authToken},
		mux: http.NewServeMux(),
	}
	assetFS, err := s.mountStatic()
	if err != nil {
		return nil, err
	}
	s.csp = computeStaticCSP(assetFS)
	proxy := httputil.NewSingleHostReverseProxy(apiBase)
	if transport != nil {
		proxy.Transport = transport
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if authToken != "" {
			if resp.StatusCode == http.StatusUnauthorized {
				return errBackendAuth
			}
			resp.Header.Set("Cache-Control", noStore)
		}
		httpguard.ApplySecurityHeadersWithCSP(resp.Header, s.csp)
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		op := "proxy_upstream"
		if errors.Is(err, errBackendAuth) {
			op = "proxy_upstream_auth"
		}
		if authToken != "" {
			w.Header().Set("Cache-Control", noStore)
		}
		writeError(w, http.StatusBadGateway, op, err)
	}
	var backend http.Handler = proxy
	if authToken != "" {
		backend = isolateBackend(proxy)
	}
	for _, pattern := range dataPatterns {
		s.mux.Handle(pattern, backend)
	}
	s.handler = httpguard.WrapLocalServerWithCSP(s.csp, protectWithToken(authToken, pathTraversalGuard(s.mux)))
	return s, nil
}

// ServeHTTP dispatches HTTP requests through httpguard and path-traversal guards.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// Close releases any held static root handle. Safe to call multiple times.
func (s *Server) Close() error {
	if s.root != nil {
		err := s.root.Close()
		s.root = nil
		return err
	}
	return nil
}

func (s *Server) mountStatic() (fs.FS, error) {
	if strings.TrimSpace(s.cfg.StaticDir) != "" {
		root, err := os.OpenRoot(s.cfg.StaticDir)
		if err != nil {
			return nil, fmt.Errorf("viewerapi: open static dir: %w", redact.SanitizeError("open_static_dir", err))
		}
		s.root = root
		s.mux.Handle("/", serveStaticRoot(root))
		return root.FS(), nil
	}

	var fsys fs.FS
	if s.cfg.AssetsFS != nil {
		sub, err := activeAssets(s.cfg.AssetsFS)
		if err != nil {
			return nil, err
		}
		fsys = sub
	} else {
		sub, err := EmbeddedAssets()
		if err != nil {
			return nil, err
		}
		fsys = sub
	}
	s.mux.Handle("/", serveStaticFS(fsys))
	return fsys, nil
}

func (s *Server) registerRoutes() {
	// Unified v2 API routes.
	s.mux.HandleFunc("GET /api/v2/manifest", s.handleManifest)
	s.mux.HandleFunc("GET /api/v2/graph/nodes", s.handleGraphNodes)
	s.mux.HandleFunc("POST /api/v2/graph/nodes", s.handleGraphNodesByIDs)
	s.mux.HandleFunc("GET /api/v2/graph/edges", s.handleGraphEdges)
	s.mux.HandleFunc("POST /api/v2/graph/edges", s.handleGraphEdges)
	s.mux.HandleFunc("GET /api/v2/graph/edges/counts", s.handleGraphEdgeCounts)
	s.mux.HandleFunc("GET /api/v2/graph/impact", s.handleGraphImpact)
	s.mux.HandleFunc("GET /api/v2/graph/flow", s.handleGraphFlow)
	s.mux.HandleFunc("GET /api/v2/graph/blob", s.handleGraphBlob)
	s.mux.HandleFunc("GET /api/v2/graph/blob/{id...}", s.handleGraphBlob)

	s.mux.HandleFunc("GET /api/v2/vector/search", s.handleVectorSearch)
	s.mux.HandleFunc("GET /api/v2/vector/atlas-projection", s.handleAtlasProjection)
	s.mux.HandleFunc("GET /api/v2/vector/similarity-matrix", s.handleSimilarityMatrix)

	s.mux.HandleFunc("GET /api/v2/ontology/concepts", s.handleOntologyConcepts)
	s.mux.HandleFunc("GET /api/v2/ontology/requirements", s.handleOntologyRequirements)
	s.mux.HandleFunc("GET /api/v2/ontology/assertions", s.handleOntologyAssertions)
	s.mux.HandleFunc("GET /api/v2/ontology/drift", s.handleOntologyDrift)

	s.mux.HandleFunc("GET /api/v2/governance/pending", s.handleGovernancePending)
	s.mux.HandleFunc("GET /api/v2/governance/audit-log", s.handleGovernanceAuditLog)

	// Backward-compatible legacy route aliases.
	s.mux.HandleFunc("GET /api/manifest", s.handleManifest)
	s.mux.HandleFunc("GET /api/hierarchy", s.handleLegacyHierarchy)
	s.mux.HandleFunc("GET /api/nodes", s.handleLegacyNodes)
	s.mux.HandleFunc("GET /api/nodes/top", s.handleLegacyTopNodes)
	s.mux.HandleFunc("GET /api/nodes/ambiguous", s.handleLegacyEmptyList)
	s.mux.HandleFunc("POST /api/nodes-by-ids", s.handleLegacyNodesByIDs)
	s.mux.HandleFunc("POST /api/edges", s.handleLegacyEdges)
	s.mux.HandleFunc("GET /api/edges/counts", s.handleGraphEdgeCounts)
	s.mux.HandleFunc("GET /api/blob", s.handleGraphBlob)
	s.mux.HandleFunc("GET /api/blob/{id...}", s.handleGraphBlob)
	s.mux.HandleFunc("GET /api/search", s.handleLegacySearch)
	s.mux.HandleFunc("GET /api/impact", s.handleGraphImpact)
	s.mux.HandleFunc("GET /api/tickets", s.handleLegacyEmptyList)
	s.mux.HandleFunc("GET /api/evidence", s.handleLegacyEvidence)

	s.mux.HandleFunc("GET /data/points.json", s.handleLegacyPointsJSON)
	s.mux.HandleFunc("GET /config", s.handleLegacyConfig)
	s.mux.HandleFunc("GET /query", s.handleVectorSearch)
}

// noStore is the Cache-Control value of every token-protected response.
const noStore = "no-store"

// errBackendAuth reports that the proxied backend wants credentials of its own.
var errBackendAuth = errors.New("viewerapi: backend requires its own credentials")

// dataPatterns are the routes that return indexed content rather than assets.
// A trailing slash matches the whole subtree, as in http.ServeMux.
var dataPatterns = []string{"/api/", "/data/", "/config", "/query"}

func isDataPath(path string) bool {
	return slices.ContainsFunc(dataPatterns, func(pattern string) bool {
		if strings.HasSuffix(pattern, "/") {
			return strings.HasPrefix(path, pattern)
		}
		return path == pattern
	})
}

// protectWithToken requires token on every route and keeps responses, which can
// contain source code, out of the browser cache. A browser that has logged in
// sends its credentials with requests from any page, so data routes also reject
// requests started by other origins. An empty token returns next unchanged.
func protectWithToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	authenticated := httpguard.BrowserTokenAuth(token)(next)
	sameOrigin := httpguard.SameOriginFetchOnly(authenticated)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", noStore)
		if isDataPath(r.URL.Path) {
			sameOrigin.ServeHTTP(w, r)
			return
		}
		authenticated.ServeHTTP(w, r)
	})
}

// isolateBackend keeps this server's credential from reaching the reverse proxy
// next. It also leaves Cache-Control to next, which has to set it on the final
// response: httputil.ReverseProxy drops headers set earlier when the backend
// sends an informational response, and otherwise adds its own next to them.
func isolateBackend(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Del("Cache-Control")
		out := r.Clone(r.Context())
		out.Header.Del("Authorization")
		next.ServeHTTP(w, out)
	})
}

// LoginNotice tells the operator how to log in to a token-protected dashboard.
// It names the token file and never contains the token.
func LoginNotice(tokenFile string) string {
	return "login required: any user name, password is the content of " + tokenFile
}

func pathTraversalGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasTraversalSegment(r.URL.Path) || hasTraversalSegment(r.URL.RawPath) || hasTraversalSegment(r.RequestURI) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hasTraversalSegment(raw string) bool {
	if raw == "" {
		return false
	}
	if qIdx := strings.IndexByte(raw, '?'); qIdx >= 0 {
		raw = raw[:qIdx]
	}
	if strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
		return true
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2e%2e") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return true
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("{\"code\":\"encode_error\",\"error\":\"failed to encode response\"}\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(payload, '\n'))
}

func writeError(w http.ResponseWriter, status int, op string, err error) {
	safe := redact.SanitizeError(op, err)
	writeJSON(w, status, map[string]string{
		"code":  safe.Code,
		"error": safe.Message,
	})
}

func writeClientError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{
		"code":  code,
		"error": redact.RedactText(msg),
	})
}

func decodeLimitedJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		writeClientError(w, http.StatusBadRequest, "invalid_json", "request body is required")
		return false
	}
	if r.ContentLength > maxRequestBodyBytes {
		writeClientError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds limit")
		return false
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(dst)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeClientError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds limit")
		return false
	}
	writeClientError(w, http.StatusBadRequest, "invalid_json", "malformed JSON request body")
	return false
}
