// Package sanitizer provides evasion-resistant content normalization, pattern
// scanning, and provenance trust tiers for knowledge ingestion and retrieval.
//
// Normalize strips zero-width and bidirectional override runes, applies Unicode
// NFKC normalization, and folds common Cyrillic/Greek/punctuation homoglyphs to
// ASCII equivalents. Sanitizer.Scan and Sanitizer.ScanFields evaluate prompt
// injection, command injection, secret leakage, delimiter smuggling, and BiDi
// spoofing rules across plain and Base64-encoded payloads. TrustTier classifies
// knowledge provenance (TrustHumanVerified through TrustQuarantinedUntrusted)
// for ranking and active-retrieval gating.
//
// This package belongs to architectural Layer 0 (L0) with zero internal
// dependencies.
package sanitizer
