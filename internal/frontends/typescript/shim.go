// Package typescript re-exports the TypeScript/JavaScript LanguageFrontend and
// LanguageVerifier from github.com/0xmhha/knowledge-system/pkg/frontend/typescript
// for backward compatibility with internal callers.
package typescript

import (
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	"github.com/0xmhha/knowledge-system/internal/frontends/treesitter"
	pkgts "github.com/0xmhha/knowledge-system/pkg/frontend/typescript"
)

// Rule IDs re-exported from pkg/frontend/typescript.
const (
	RuleUnawaitedPromiseRace       = pkgts.RuleUnawaitedPromiseRace
	RuleTaintPrototypePollutionXSS = pkgts.RuleTaintPrototypePollutionXSS
)

// Type aliases re-exported from pkg/frontend/typescript.
type (
	Option   = pkgts.Option
	Frontend = pkgts.Frontend
	Verifier = pkgts.Verifier
)

// WithLSPRouter injects a shared lspbridge.Router.
func WithLSPRouter(r *lspbridge.Router) Option {
	return pkgts.WithLSPRouter(r)
}

// WithPool injects a shared treesitter.Pool.
func WithPool(p *treesitter.Pool) Option {
	return pkgts.WithPool(p)
}

// NewFrontend constructs a TypeScript Frontend ("ts").
func NewFrontend(opts ...Option) *Frontend {
	return pkgts.NewFrontend(opts...)
}

// NewJSFrontend constructs a JavaScript Frontend ("js").
func NewJSFrontend(opts ...Option) *Frontend {
	return pkgts.NewJSFrontend(opts...)
}

// NewVerifier returns a TypeScript LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return pkgts.NewVerifier(opts...)
}

// NewJSVerifier returns a JavaScript LanguageVerifier.
func NewJSVerifier(opts ...Option) *Verifier {
	return pkgts.NewJSVerifier(opts...)
}
