// Package modecli provides the shared thin CLI root builder and v2-only MCP
// command used by the standalone ckg and ckv wrapper binaries and shared with cks.
package modecli

import (
	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/buildcli"
	"github.com/0xmhha/knowledge-system/cmd/cks/reindexcli"
	"github.com/0xmhha/knowledge-system/pkg/cks"
)

// NewRootCmd builds a standalone mode-scoped root command (such as ckg or ckv)
// registering the unified v2 build, reindex, and mcp subcommands with
// defaultMode and a persistent --mode flag.
func NewRootCmd(binaryName, shortDesc string, defaultMode cks.EngineMode, version string) *cobra.Command {
	normDefault := defaultMode.Normalized()
	root := &cobra.Command{
		Use:           binaryName,
		Short:         shortDesc,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().String(
		"mode",
		normDefault.String(),
		"engine mode: cks (hybrid graph+vector), ckg (graph-only), or ckv (vector-only)",
	)
	root.AddCommand(buildcli.NewCmdWithDefaultMode(normDefault))
	root.AddCommand(reindexcli.NewCmdWithDefaultMode(normDefault))
	root.AddCommand(NewV2MCPCmd(version, normDefault))
	return root
}
