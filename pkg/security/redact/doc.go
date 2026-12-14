// Package redact scrubs sensitive host details, secret tokens, and internal
// SQLite diagnostics from text and error values before crossing trust
// boundaries.
//
// RedactText replaces bearer tokens, AWS/GitHub/API key literals, Unix and
// Windows filesystem paths, and SQLite schema/constraint diagnostics with fixed
// redaction placeholders. SanitizeError maps context, filesystem, and typed
// public errors into structured PublicError values carrying a stable
// machine-readable PublicCode without leaking raw internal error strings.
//
// This package uses only the Go standard library and belongs to architectural
// Layer 0 (L0) with zero internal dependencies.
package redact
