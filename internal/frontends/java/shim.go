// Package java re-exports the Java LanguageFrontend and LanguageVerifier from
// github.com/0xmhha/knowledge-system/pkg/frontend/java for backward
// compatibility with internal callers.
package java

import (
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	pkgjava "github.com/0xmhha/knowledge-system/pkg/frontend/java"
)

// Rule IDs re-exported from pkg/frontend/java.
const (
	RuleSynchronizedBlockingIO = pkgjava.RuleSynchronizedBlockingIO
	RuleTaintSQLiOrUnsafeDeser = pkgjava.RuleTaintSQLiOrUnsafeDeser
)

// Type aliases re-exported from pkg/frontend/java.
type (
	Option   = pkgjava.Option
	Frontend = pkgjava.Frontend
	Verifier = pkgjava.Verifier
)

// WithLSPRouter injects a shared lspbridge.Router.
func WithLSPRouter(r *lspbridge.Router) Option {
	return pkgjava.WithLSPRouter(r)
}

// NewFrontend constructs a Java Frontend.
func NewFrontend(opts ...Option) *Frontend {
	return pkgjava.NewFrontend(opts...)
}

// NewVerifier returns a Java LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return pkgjava.NewVerifier(opts...)
}
