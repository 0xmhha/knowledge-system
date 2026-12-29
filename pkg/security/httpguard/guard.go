package httpguard

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

// AllowRemoteEndpointEnv is the explicit opt-in environment variable that
// permits non-loopback endpoint URLs in ValidateEndpointURL.
const AllowRemoteEndpointEnv = "CKV_ALLOW_REMOTE_ENDPOINT"

// ErrNonLoopbackURL is returned by ValidateLoopbackURL when a URL targets a
// non-loopback host while allowRemote is false.
var ErrNonLoopbackURL = errors.New("httpguard: non-loopback URL")

// IsLoopbackHost reports whether hostport (with or without a port) names a
// loopback host: localhost, 127.0.0.0/8, ::1, or bracketed IPv6 [::1].
func IsLoopbackHost(hostport string) bool {
	if hostport == "" || strings.TrimSpace(hostport) != hostport {
		return false
	}

	host := hostport
	if h, port, err := net.SplitHostPort(hostport); err == nil {
		if !isValidPort(port) {
			return false
		}
		host = h
	} else if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		host = hostport[1 : len(hostport)-1]
	}

	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") || strings.EqualFold(host, "localhost.") {
		return true
	}

	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isValidPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 0 && p <= 65535
}

// LoopbackHostOnly rejects requests whose Host header is not a loopback host
// or that carry forwarded-host headers (X-Forwarded-Host or Forwarded host=)
// with HTTP 403 Forbidden (preventing DNS rebinding and proxy-host smuggling).
func LoopbackHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsLoopbackHost(r.Host) {
			http.Error(w, "forbidden: non-loopback Host", http.StatusForbidden)
			return
		}
		if hasForwardedHostHeader(r.Header) {
			http.Error(w, "forbidden: forwarded host header not allowed", http.StatusForbidden)
			return
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

func hasForwardedHostHeader(h http.Header) bool {
	for _, v := range h.Values("X-Forwarded-Host") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	for _, v := range h.Values("Forwarded") {
		if forwardedHasHostParam(v) {
			return true
		}
	}
	return false
}

func forwardedHasHostParam(raw string) bool {
	for _, param := range splitForwardedParams(raw) {
		eq := strings.IndexByte(param, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(param[:eq])
		if strings.EqualFold(key, "host") {
			return true
		}
	}
	return false
}

func splitForwardedParams(raw string) []string {
	var params []string
	var cur strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if inQuote {
			if c == '\\' {
				cur.WriteByte(c)
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = false
			}
			cur.WriteByte(c)
			continue
		}
		if c == '"' {
			inQuote = true
			cur.WriteByte(c)
			continue
		}
		if c == ',' || c == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				params = append(params, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		params = append(params, s)
	}
	return params
}

// LoopbackOriginOnly rejects requests that include a non-loopback or malformed
// Origin header with HTTP 403 Forbidden. Requests without an Origin header are
// permitted.
func LoopbackOriginOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) != 1 || !isAllowedLoopbackOrigin(origins[0]) {
				http.Error(w, "forbidden: non-loopback Origin", http.StatusForbidden)
				return
			}
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

func isAllowedLoopbackOrigin(rawOrigin string) bool {
	if rawOrigin == "" {
		return false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if u.User != nil {
		return false
	}
	return IsLoopbackHost(u.Host)
}

// ApplySecurityHeaders enforces strict browser-hardening response headers on h.
func ApplySecurityHeaders(h http.Header) {
	ApplySecurityHeadersWithCSP(h, contentSecurityPolicy)
}

// ApplySecurityHeadersWithCSP enforces strict browser-hardening response
// headers on h using the provided Content-Security-Policy (falling back to the
// default strict policy when csp is empty or contains header-control bytes).
func ApplySecurityHeadersWithCSP(h http.Header, csp string) {
	if h == nil {
		return
	}
	if strings.TrimSpace(csp) == "" || strings.ContainsAny(csp, "\r\n") {
		csp = contentSecurityPolicy
	}
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

// ContentSecurityPolicyWithScriptHashes constructs a strict CSP policy string
// that permits 'self' plus validated SHA-256 inline script hashes (without
// 'unsafe-inline' in script-src or 'unsafe-eval').
func ContentSecurityPolicyWithScriptHashes(hashes []string) string {
	scriptSrc := make([]string, 0, 1+len(hashes))
	scriptSrc = append(scriptSrc, "'self'")
	seen := make(map[string]struct{}, len(hashes))
	for _, raw := range hashes {
		h := strings.TrimSpace(raw)
		if !isValidCSPSha256Source(h) {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		scriptSrc = append(scriptSrc, h)
	}
	return "default-src 'self'; script-src " + strings.Join(scriptSrc, " ") +
		"; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"
}

func isValidCSPSha256Source(s string) bool {
	if !strings.HasPrefix(s, "'sha256-") || !strings.HasSuffix(s, "'") {
		return false
	}
	b64 := s[len("'sha256-") : len(s)-1]
	if b64 == "" || strings.ContainsAny(b64, " \t\r\n;,'\"") {
		return false
	}
	digest, err := base64.StdEncoding.DecodeString(b64)
	return err == nil && len(digest) == 32
}

// SecurityHeaders attaches strict browser-hardening response headers to every
// HTTP response.
func SecurityHeaders(next http.Handler) http.Handler {
	return SecurityHeadersWithCSP(contentSecurityPolicy, next)
}

// SecurityHeadersWithCSP attaches strict browser-hardening response headers
// with a custom Content-Security-Policy to every HTTP response.
func SecurityHeadersWithCSP(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ApplySecurityHeadersWithCSP(w.Header(), csp)
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

// WrapLocalServer composes SecurityHeaders, LoopbackHostOnly, and
// LoopbackOriginOnly so that every response (including 403 rejections) carries
// security headers.
func WrapLocalServer(next http.Handler) http.Handler {
	return SecurityHeaders(LoopbackHostOnly(LoopbackOriginOnly(next)))
}

// WrapLocalServerWithCSP composes SecurityHeadersWithCSP, LoopbackHostOnly,
// and LoopbackOriginOnly so that every response carries the configured CSP and
// security headers.
func WrapLocalServerWithCSP(csp string, next http.Handler) http.Handler {
	return SecurityHeadersWithCSP(csp, LoopbackHostOnly(LoopbackOriginOnly(next)))
}

// ValidateLoopbackURL parses rawURL and verifies that it uses http or https,
// has a non-empty host without userinfo, and targets a loopback address unless
// allowRemote is true.
func ValidateLoopbackURL(rawURL string, allowRemote bool) (*url.URL, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("httpguard: empty URL")
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("httpguard: parse URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("httpguard: unsupported URL scheme %q", u.Scheme)
	}

	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("httpguard: URL missing host")
	}

	if u.User != nil {
		return nil, errors.New("httpguard: URL userinfo is not allowed")
	}

	if !allowRemote && !IsLoopbackHost(u.Host) {
		return nil, fmt.Errorf("%w: %s", ErrNonLoopbackURL, u.Hostname())
	}

	return u, nil
}

// ValidateEndpointURL validates that rawURL uses http or https and targets a
// loopback host unless allowRemote is true or CKV_ALLOW_REMOTE_ENDPOINT=1.
func ValidateEndpointURL(rawURL string, allowRemote bool) error {
	effectiveAllow := allowRemote || strings.TrimSpace(os.Getenv(AllowRemoteEndpointEnv)) == "1"
	_, err := ValidateLoopbackURL(strings.TrimSpace(rawURL), effectiveAllow)
	return err
}

// BearerTokenAuth returns HTTP middleware enforcing "Authorization: Bearer <token>"
// using constant-time comparison. When token is empty it returns a pass-through
// middleware so default zero-config loopback operation stays unchanged.
func BearerTokenAuth(token string) func(http.Handler) http.Handler {
	if token == "" {
		return func(next http.Handler) http.Handler {
			return next
		}
	}
	expected := []byte(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !hasValidBearerToken(r.Header, expected) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if next != nil {
				next.ServeHTTP(w, r)
			}
		})
	}
}

func hasValidBearerToken(h http.Header, expected []byte) bool {
	vals := h.Values("Authorization")
	if len(vals) != 1 {
		return false
	}
	const prefix = "Bearer "
	auth := vals[0]
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	provided := auth[len(prefix):]
	if provided == "" || strings.ContainsAny(provided, " \t\r\n") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), expected) == 1
}

// browserAuthChallenge makes a browser show its login prompt.
const browserAuthChallenge = `Basic realm="cks viewer", charset="UTF-8"`

// BrowserTokenAuth returns HTTP middleware that accepts the token either as
// "Authorization: Bearer <token>" or as the password of HTTP Basic credentials,
// so that a browser can log in through its own prompt. The user name and
// whitespace around the password are ignored. When token is empty it returns a
// pass-through middleware.
//
// Use it only for read-only browser UIs: browsers attach Basic credentials to
// later requests on their own, including requests started by other pages. MCP
// and other machine APIs must use BearerTokenAuth.
func BrowserTokenAuth(token string) func(http.Handler) http.Handler {
	if token == "" {
		return func(next http.Handler) http.Handler {
			return next
		}
	}
	expected := []byte(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !hasValidBearerToken(r.Header, expected) && !hasValidBasicPassword(r, expected) {
				w.Header().Add("WWW-Authenticate", "Bearer")
				w.Header().Add("WWW-Authenticate", browserAuthChallenge)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func hasValidBasicPassword(r *http.Request, expected []byte) bool {
	if len(r.Header.Values("Authorization")) != 1 {
		return false
	}
	_, password, ok := r.BasicAuth()
	// Token files end with a newline and password fields keep it when the
	// content is pasted, so trim as LoadOrCreateTokenFile does.
	password = strings.TrimSpace(password)
	return ok && subtle.ConstantTimeCompare([]byte(password), expected) == 1
}

// SameOriginFetchOnly rejects requests that a browser marks as started by
// another origin, including another port of the same host. Requests without a
// Sec-Fetch-Site header, such as those of command-line clients, are permitted.
func SameOriginFetchOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, site := range r.Header.Values("Sec-Fetch-Site") {
			if site != "same-origin" && site != "none" {
				http.Error(w, "forbidden: request from another origin", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// LoadOrCreateTokenFile reads a bearer token from path or creates it with 32
// random bytes (hex-encoded) and strict 0600 permissions if absent. Existing
// files must be regular files (non-symlinks) with strict 0600 permissions.
func LoadOrCreateTokenFile(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", errors.New("httpguard: empty token file path")
	}
	clean := filepath.Clean(trimmed)

	info, err := os.Lstat(clean)
	if err == nil {
		return readValidatedTokenFile(clean, info)
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("httpguard: stat token file: %w", err)
	}
	return createTokenFile(clean)
}

func readValidatedTokenFile(clean string, info os.FileInfo) (string, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("httpguard: token file must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("httpguard: token file must be a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return "", fmt.Errorf("httpguard: token file %s has insecure permissions %04o (want 0600)", filepath.Base(clean), info.Mode().Perm())
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return "", fmt.Errorf("httpguard: read token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("httpguard: token file contains empty or invalid token")
	}
	return token, nil
}

func createTokenFile(clean string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
		return "", fmt.Errorf("httpguard: create token directory: %w", err)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("httpguard: generate random token: %w", err)
	}
	token := hex.EncodeToString(raw[:])

	f, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("httpguard: create token file: %w", err)
	}
	if runtime.GOOS != "windows" {
		if chErr := f.Chmod(0o600); chErr != nil {
			_ = f.Close()
			return "", fmt.Errorf("httpguard: chmod token file: %w", chErr)
		}
	}
	if _, wErr := f.WriteString(token + "\n"); wErr != nil {
		_ = f.Close()
		return "", fmt.Errorf("httpguard: write token file: %w", wErr)
	}
	if cErr := f.Close(); cErr != nil {
		return "", fmt.Errorf("httpguard: close token file: %w", cErr)
	}
	return token, nil
}
