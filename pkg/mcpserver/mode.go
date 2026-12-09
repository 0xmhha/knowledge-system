// Package mcpserver provides mode-gated MCP tool filtering and Pure-Go stdio
// and loopback-only Streamable HTTP/SSE transports for CKS v2.
package mcpserver

import "github.com/0xmhha/knowledge-system/pkg/cks"

// AllowedToolsForMode returns the canonical list of MCP tool names permitted
// when running in the given EngineMode (empty defaults to ModeHybrid / "cks").
func AllowedToolsForMode(mode cks.EngineMode) []string {
	return mode.Normalized().Capabilities().AllowedMCPTools
}

// IsToolAllowed reports whether toolName is permitted under mode (empty mode
// defaults to ModeHybrid / "cks").
func IsToolAllowed(mode cks.EngineMode, toolName string) bool {
	if toolName == "" {
		return false
	}
	for _, allowed := range AllowedToolsForMode(mode) {
		if allowed == toolName {
			return true
		}
	}
	return false
}
