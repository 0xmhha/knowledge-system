// Command ckg is a thin CLI wrapper around `cks --mode=ckg` (graph-only knowledge engine).
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/modecli"
	"github.com/0xmhha/knowledge-system/pkg/cks"
)

// builderVersion is stamped into the MCP server handshake. Override at build time:
//
//	go build -ldflags "-X main.builderVersion=ckg/0.1.0"
var builderVersion = "ckg/0.0.1-dev"

func newRootCmd() *cobra.Command {
	return modecli.NewRootCmd(
		"ckg",
		"Graph-only knowledge engine (thin wrapper over cks --mode=ckg)",
		cks.ModeGraphOnly,
		builderVersion,
	)
}

func main() {
	if err := newRootCmd().Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "ckg:", err)
		os.Exit(1)
	}
}
