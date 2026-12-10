package httpguard

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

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
// with HTTP 403 Forbidden (preventing DNS rebinding attacks).
func LoopbackHostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsLoopbackHost(r.Host) {
			http.Error(w, "forbidden: non-loopback Host", http.StatusForbidden)
			return
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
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
	if h == nil {
		return
	}
	h.Set("Content-Security-Policy", contentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

// SecurityHeaders attaches strict browser-hardening response headers to every
// HTTP response.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ApplySecurityHeaders(w.Header())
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
