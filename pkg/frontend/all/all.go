// Package all aggregates and registers all built-in Pure-Go language
// frontends, on-demand analyzers, language verifiers, and cross-language
// linkers into an SPI Registry while keeping downstream fan-out bounded.
package all

import (
	"errors"

	ccfe "github.com/0xmhha/knowledge-system/pkg/frontend/cc"
	gofe "github.com/0xmhha/knowledge-system/pkg/frontend/golang"
	javafe "github.com/0xmhha/knowledge-system/pkg/frontend/java"
	"github.com/0xmhha/knowledge-system/pkg/frontend/linkers"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	pyfe "github.com/0xmhha/knowledge-system/pkg/frontend/python"
	rsfe "github.com/0xmhha/knowledge-system/pkg/frontend/rust"
	"github.com/0xmhha/knowledge-system/pkg/frontend/toolchain"
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter"
	tsfe "github.com/0xmhha/knowledge-system/pkg/frontend/typescript"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Options configures multi-language frontend, analyzer, verifier, and
// cross-language linker registration.
type Options struct {
	// WorkspaceRoot is passed to CGoFFILinker for resolving CGo headers.
	WorkspaceRoot string

	// ToolchainPool optionally supplies an existing bounded LSP toolchain pool.
	// When nil, RegisterAll creates a default pool and attaches it to
	// reg.RegisterCloser. Its router is handed to the frontends only when LSP
	// is lspbridge.ModeOn.
	ToolchainPool *toolchain.Pool

	// TSPool optionally supplies an existing Tree-sitter CST pool.
	// When nil, RegisterAll creates a default pool and attaches a closer to
	// reg.RegisterCloser.
	TSPool *treesitter.Pool

	// LSP selects whether the TypeScript, JavaScript, Python, Rust, Java, C
	// and C++ frontends and verifiers may launch installed language servers.
	// The zero value, lspbridge.ModeOff, gives them a router that never
	// launches anything, so they stay on their Tier-A/AST path exactly as
	// when no server is installed. lspbridge.ModeOn shares the bounded
	// ToolchainPool router, which launches servers through the hardened
	// launch path.
	LSP lspbridge.Mode
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// RegisterAll registers all built-in language frontends (Go, TypeScript,
// JavaScript, Python, Rust, Java, C, C++, Protobuf, Solidity), their
// OnDemandAnalyzers, all 8 LanguageVerifiers, and all 3 CrossLangLinkers into
// reg, wiring shared bounded ToolchainPool and treesitter.Pool lifecycles.
func RegisterAll(reg *spi.Registry, opts Options) (*toolchain.Pool, error) {
	if reg == nil {
		return nil, errors.New("frontend/all: registry must not be nil")
	}

	pool := opts.ToolchainPool
	if pool == nil {
		pool = toolchain.NewPool(toolchain.Options{
			MaxSessions: toolchain.DefaultMaxSessions,
			IdleTTL:     toolchain.DefaultIdleTTL,
		})
	}
	reg.RegisterCloser(pool)

	tsPool := opts.TSPool
	if tsPool == nil {
		tsPool = treesitter.NewPool(treesitter.DefaultPoolOptions())
		reg.RegisterCloser(closerFunc(func() error {
			tsPool.Close()
			return nil
		}))
	}

	router := lspRouter(opts.LSP, pool)
	ccLSP := ccfe.WithEnableLSP(opts.LSP == lspbridge.ModeOn)
	frontends := []spi.LanguageFrontend{
		gofe.NewFrontend(),
		tsfe.NewFrontend(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		tsfe.NewJSFrontend(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		pyfe.NewFrontend(pyfe.WithLSPRouter(router)),
		rsfe.NewFrontend(rsfe.WithLSPRouter(router)),
		javafe.NewFrontend(javafe.WithLSPRouter(router)),
		ccfe.NewCFrontend(ccfe.WithLSPRouter(router), ccLSP),
		ccfe.NewCPPFrontend(ccfe.WithLSPRouter(router), ccLSP),
		linkers.NewProtoFrontend(),
		linkers.NewSolidityFrontend(),
	}
	for _, fe := range frontends {
		reg.RegisterFrontend(fe)
		if oda, ok := fe.(spi.OnDemandAnalyzer); ok {
			reg.RegisterAnalyzer(oda)
		}
	}

	verifiers := []spi.LanguageVerifier{
		gofe.NewVerifier(),
		tsfe.NewVerifier(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		tsfe.NewJSVerifier(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		pyfe.NewVerifier(pyfe.WithLSPRouter(router)),
		rsfe.NewVerifier(rsfe.WithLSPRouter(router)),
		javafe.NewVerifier(javafe.WithLSPRouter(router)),
		ccfe.NewCVerifier(ccfe.WithLSPRouter(router), ccLSP),
		ccfe.NewCPPVerifier(ccfe.WithLSPRouter(router), ccLSP),
	}
	for _, v := range verifiers {
		reg.RegisterVerifier(v)
	}

	reg.RegisterLinker(linkers.NewProtoGRPCLinker())
	reg.RegisterLinker(linkers.NewSolidityABILinker())
	reg.RegisterLinker(linkers.NewCGoFFILinker(linkers.WithCGoWorkspaceRoot(opts.WorkspaceRoot)))

	return pool, nil
}

// lspRouter returns the pool router for lspbridge.ModeOn and a router that
// never launches a language server for every other mode.
func lspRouter(mode lspbridge.Mode, pool *toolchain.Pool) *lspbridge.Router {
	if mode == lspbridge.ModeOn {
		return pool.Router()
	}
	return lspbridge.NewDisabledRouter()
}
