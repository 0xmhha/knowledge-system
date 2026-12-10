// Package python re-exports the Python LanguageFrontend, C3 MRO helpers, and
// LanguageVerifier from github.com/0xmhha/knowledge-system/pkg/frontend/python
// for backward compatibility with internal callers.
package python

import (
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	pkgpy "github.com/0xmhha/knowledge-system/pkg/frontend/python"
)

// Rule IDs re-exported from pkg/frontend/python.
const (
	RuleAsyncBlockingCallInEventLoop = pkgpy.RuleAsyncBlockingCallInEventLoop
	RuleTaintSQLiOrUnsafeDeser       = pkgpy.RuleTaintSQLiOrUnsafeDeser
)

// Type aliases re-exported from pkg/frontend/python.
type (
	Option   = pkgpy.Option
	Frontend = pkgpy.Frontend
	Verifier = pkgpy.Verifier
)

// WithLSPRouter injects a shared lspbridge.Router.
func WithLSPRouter(r *lspbridge.Router) Option {
	return pkgpy.WithLSPRouter(r)
}

// NewFrontend constructs a Python Frontend.
func NewFrontend(opts ...Option) *Frontend {
	return pkgpy.NewFrontend(opts...)
}

// NewVerifier returns a Python LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return pkgpy.NewVerifier(opts...)
}

// ComputeC3MRO computes Python C3 linearization for basesOf.
func ComputeC3MRO(basesOf map[string][]string) map[string][]string {
	return pkgpy.ComputeC3MRO(basesOf)
}

// ResolveMethodMRO resolves Class.method along C3 MRO starting at startOffset.
func ResolveMethodMRO(
	mro []string,
	startOffset int,
	methodName string,
	classMethods map[string]map[string]model.Symbol,
) (model.Symbol, bool) {
	return pkgpy.ResolveMethodMRO(mro, startOffset, methodName, classMethods)
}
