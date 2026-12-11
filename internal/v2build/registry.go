package v2build

import (
	"fmt"

	frontendall "github.com/0xmhha/knowledge-system/pkg/frontend/all"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/toolchain"
	scopeall "github.com/0xmhha/knowledge-system/pkg/scope/all"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// RegistryOptions configures NewRegistry.
type RegistryOptions struct {
	// LSP selects whether LSP-capable frontends may launch installed language
	// servers. The zero value, lspbridge.ModeOff, launches none: every
	// frontend stays on its Tier-A/AST path and records the same provenance
	// as when no server is installed. lspbridge.ModeOn launches servers
	// through the hardened lspbridge launch path.
	LSP lspbridge.Mode

	// Pool optionally supplies the bounded LSP session pool used when LSP is
	// lspbridge.ModeOn. When nil a default pool is created. The registry
	// closes the pool either way.
	Pool *toolchain.Pool
}

// NewRegistry registers the built-in scope extractors, language frontends,
// on-demand analyzers, verifiers and cross-language linkers into a fresh SPI
// Registry, using the same registration as the public SDK
// (pkg/scope/all and pkg/frontend/all). Callers must invoke reg.Close().
func NewRegistry(root string, opts RegistryOptions) (*spi.Registry, error) {
	reg := spi.NewRegistry()
	scopeall.RegisterAll(reg)
	if _, err := frontendall.RegisterAll(reg, frontendall.Options{
		WorkspaceRoot: root,
		ToolchainPool: opts.Pool,
		LSP:           opts.LSP,
	}); err != nil {
		_ = reg.Close()
		return nil, fmt.Errorf("register frontends: %w", err)
	}
	return reg, nil
}
