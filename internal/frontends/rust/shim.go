// Package rust re-exports the Rust LanguageFrontend and LanguageVerifier from
// github.com/0xmhha/knowledge-system/pkg/frontend/rust for backward
// compatibility with internal callers.
package rust

import (
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	pkgrs "github.com/0xmhha/knowledge-system/pkg/frontend/rust"
)

// Rule IDs re-exported from pkg/frontend/rust.
const (
	RuleMutexGuardHeldAcrossAwait = pkgrs.RuleMutexGuardHeldAcrossAwait
	RuleUnsafeRawPtrOrBounds      = pkgrs.RuleUnsafeRawPtrOrBounds
)

// Type aliases re-exported from pkg/frontend/rust.
type (
	Option   = pkgrs.Option
	Frontend = pkgrs.Frontend
	Verifier = pkgrs.Verifier
)

// WithLSPRouter injects a shared lspbridge.Router.
func WithLSPRouter(r *lspbridge.Router) Option {
	return pkgrs.WithLSPRouter(r)
}

// NewFrontend constructs a Rust Frontend.
func NewFrontend(opts ...Option) *Frontend {
	return pkgrs.NewFrontend(opts...)
}

// NewVerifier returns a Rust LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return pkgrs.NewVerifier(opts...)
}
