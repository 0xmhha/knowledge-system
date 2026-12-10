// Command ckv is a thin CLI wrapper around `cks --mode=ckv` (vector-only knowledge engine).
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
//	go build -ldflags "-X main.builderVersion=ckv/0.1.0"
var builderVersion = "ckv/0.0.1-dev"

func newRootCmd() *cobra.Command {
	return modecli.NewRootCmd(
		"ckv",
		"Vector-only knowledge engine (thin wrapper over cks --mode=ckv)",
		cks.ModeVectorOnly,
		builderVersion,
	)
}

func main() {
	if err := newRootCmd().Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "ckv:", err)
		os.Exit(1)
	}
}
