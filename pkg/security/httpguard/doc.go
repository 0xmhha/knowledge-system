// Package httpguard provides HTTP transport, host/origin, browser-header, and
// bearer-token hardening primitives for local CKS servers and outbound endpoint
// validation.
//
// It enforces five defense-in-depth controls:
//   - DNS rebinding and proxy-host smuggling protection: IsLoopbackHost,
//     LoopbackHostOnly, and LoopbackOriginOnly restrict requests to loopback
//     Host/Origin values and reject X-Forwarded-Host or Forwarded host= headers.
//   - Outbound SSRF protection: ValidateLoopbackURL and ValidateEndpointURL
//     require http/https URLs without userinfo targeting loopback hosts unless
//     explicitly opted in (allowRemote or CKV_ALLOW_REMOTE_ENDPOINT=1).
//   - Strict browser-hardening response headers: ApplySecurityHeaders,
//     ApplySecurityHeadersWithCSP, SecurityHeaders, WrapLocalServer, and
//     ContentSecurityPolicyWithScriptHashes attach CSP, X-Content-Type-Options,
//     X-Frame-Options, and Referrer-Policy headers.
//   - Constant-time bearer authentication: BearerTokenAuth verifies
//     Authorization: Bearer tokens via subtle.ConstantTimeCompare, and
//     LoadOrCreateTokenFile persists random tokens with strict 0600 mode.
//   - Browser login for read-only UIs: BrowserTokenAuth also accepts the token as
//     an HTTP Basic password, and SameOriginFetchOnly rejects requests that
//     another origin starts with the browser's stored credentials.
//
// This package uses only the Go standard library and belongs to architectural
// Layer 0 (L0) with zero internal dependencies.
package httpguard
