// Package cks provides the Pure-Go L3 unified knowledge engine SDK supporting
// hybrid (cks), graph-only (ckg), and vector-only (ckv) execution modes over
// L0 SPI ports and L1/L2 packages.
package cks

import (
	"errors"
	"fmt"
	"strings"
)

// EngineMode selects the active subsystem surface and lifecycle behavior of an Engine.
type EngineMode string

const (
	// ModeHybrid enables both the Graph-DB and Vector-DB engines (default).
	ModeHybrid EngineMode = "cks"
	// ModeGraphOnly enables only the deterministic Graph-DB engine without any
	// vector store writes or embedder initialization.
	ModeGraphOnly EngineMode = "ckg"
	// ModeVectorOnly enables only the Vector-DB semantic/FTS engine and allows
	// standalone document indexing or projection from an existing Graph-DB.
	ModeVectorOnly EngineMode = "ckv"
)

// ErrModeUnsupported indicates that an operation is disallowed in the Engine's
// active EngineMode.
var ErrModeUnsupported = errors.New("cks: operation not supported in current engine mode")

var (
	hybridMCPTools = []string{
		"code_locate",
		"code_context",
		"code_flow",
		"code_impact",
		"code_verify_logic",
		"code_rationale",
		"code_workspace",
	}
	graphOnlyMCPTools = []string{
		"code_locate",
		"code_context",
		"code_flow",
		"code_impact",
		"code_verify_logic",
		"code_workspace",
	}
	vectorOnlyMCPTools = []string{
		"code_locate",
		"code_context",
		"code_rationale",
		"code_workspace",
	}
)

// ParseMode parses a raw mode identifier or alias into a canonical EngineMode.
// Empty input defaults to ModeHybrid ("cks").
func ParseMode(raw string) (EngineMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "cks", "hybrid":
		return ModeHybrid, nil
	case "ckg", "graph", "graph_only":
		return ModeGraphOnly, nil
	case "ckv", "vector", "vector_only":
		return ModeVectorOnly, nil
	default:
		return "", fmt.Errorf("cks: unsupported engine mode %q (supported modes: cks, ckg, ckv)", raw)
	}
}

// Normalized returns the canonical EngineMode, defaulting empty values to ModeHybrid.
func (m EngineMode) Normalized() EngineMode {
	if strings.TrimSpace(string(m)) == "" {
		return ModeHybrid
	}
	if parsed, err := ParseMode(string(m)); err == nil {
		return parsed
	}
	return m
}

// String implements fmt.Stringer.
func (m EngineMode) String() string {
	return string(m.Normalized())
}

// Capabilities describes the enabled subsystems and MCP tool surface for an EngineMode.
type Capabilities struct {
	Mode            EngineMode
	GraphEnabled    bool
	VectorEnabled   bool
	NeedsEmbedder   bool
	AllowedMCPTools []string
}

// Capabilities returns the capability descriptor for m (empty defaults to ModeHybrid).
func (m EngineMode) Capabilities() Capabilities {
	norm := m.Normalized()
	switch norm {
	case ModeGraphOnly:
		return Capabilities{
			Mode:            ModeGraphOnly,
			GraphEnabled:    true,
			VectorEnabled:   false,
			NeedsEmbedder:   false,
			AllowedMCPTools: append([]string(nil), graphOnlyMCPTools...),
		}
	case ModeVectorOnly:
		return Capabilities{
			Mode:            ModeVectorOnly,
			GraphEnabled:    false,
			VectorEnabled:   true,
			NeedsEmbedder:   true,
			AllowedMCPTools: append([]string(nil), vectorOnlyMCPTools...),
		}
	default:
		return Capabilities{
			Mode:            ModeHybrid,
			GraphEnabled:    true,
			VectorEnabled:   true,
			NeedsEmbedder:   true,
			AllowedMCPTools: append([]string(nil), hybridMCPTools...),
		}
	}
}
