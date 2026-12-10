// Package cc re-exports the C and C++ LanguageFrontend, offset-preserving
// preprocessor preparser, and LanguageVerifier from
// github.com/0xmhha/knowledge-system/pkg/frontend/cc for backward
// compatibility with internal callers.
package cc

import (
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	pkgcc "github.com/0xmhha/knowledge-system/pkg/frontend/cc"
)

// Rule IDs re-exported from pkg/frontend/cc.
const (
	RuleGotoCleanupResourceLeak       = pkgcc.RuleGotoCleanupResourceLeak
	RuleBufferOverflowOrUAF           = pkgcc.RuleBufferOverflowOrUAF
	RuleCPPRaiiLockScopeOrABBA        = pkgcc.RuleCPPRaiiLockScopeOrABBA
	RuleCPPDanglingViewOrUseAfterMove = pkgcc.RuleCPPDanglingViewOrUseAfterMove
)

// Type aliases re-exported from pkg/frontend/cc.
type (
	Option         = pkgcc.Option
	Frontend       = pkgcc.Frontend
	Verifier       = pkgcc.Verifier
	PreparseResult = pkgcc.PreparseResult
)

// WithEnableLSP enables or disables live clangd LSP Tier-B enrichment.
func WithEnableLSP(enabled bool) Option {
	return pkgcc.WithEnableLSP(enabled)
}

// WithLSPRouter injects a custom lspbridge.Router.
func WithLSPRouter(r *lspbridge.Router) Option {
	return pkgcc.WithLSPRouter(r)
}

// NewCFrontend constructs a C Frontend ("c").
func NewCFrontend(opts ...Option) *Frontend {
	return pkgcc.NewCFrontend(opts...)
}

// NewCPPFrontend constructs a C++ Frontend ("cpp").
func NewCPPFrontend(opts ...Option) *Frontend {
	return pkgcc.NewCPPFrontend(opts...)
}

// NewCVerifier returns a C LanguageVerifier.
func NewCVerifier(opts ...Option) *Verifier {
	return pkgcc.NewCVerifier(opts...)
}

// NewCPPVerifier returns a C++ LanguageVerifier.
func NewCPPVerifier(opts ...Option) *Verifier {
	return pkgcc.NewCPPVerifier(opts...)
}

// DefinesFromCompileArgs extracts -D macro definitions from compile_commands args.
func DefinesFromCompileArgs(args []string) map[string]string {
	return pkgcc.DefinesFromCompileArgs(args)
}

// Preparse evaluates #ifdef/#ifndef/#elif/#else/#endif keeping exact byte offsets.
func Preparse(src []byte, defines map[string]string) PreparseResult {
	return pkgcc.Preparse(src, defines)
}
