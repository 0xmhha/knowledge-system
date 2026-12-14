package mcp

// Canonical MCP tool names shared across mode capability gating (pkg/cks) and
// MCP server surfaces (internal/mcp/facade).
const (
	ToolLocate      = "code_locate"
	ToolContext     = "code_context"
	ToolFlow        = "code_flow"
	ToolImpact      = "code_impact"
	ToolVerifyLogic = "code_verify_logic"
	ToolRationale   = "code_rationale"
	ToolWorkspace   = "code_workspace"

	ToolOntologyLookup     = "ontology_lookup"
	ToolOntologyAssertions = "ontology_assertions"

	ToolRecordDecision         = "code_record_decision"
	ToolCheckIntentConflict    = "code_check_intent_conflict"
	ToolPrepareCommitRationale = "code_prepare_commit_rationale"
)

// CoreToolNames returns a fresh slice containing the 7 canonical read-only core
// MCP tool names exposed in hybrid (cks) mode.
func CoreToolNames() []string {
	return []string{
		ToolLocate,
		ToolContext,
		ToolFlow,
		ToolImpact,
		ToolVerifyLogic,
		ToolRationale,
		ToolWorkspace,
	}
}

// GraphToolNames returns a fresh slice containing the 6 MCP tool names enabled
// in graph-only (ckg) mode.
func GraphToolNames() []string {
	return []string{
		ToolLocate,
		ToolContext,
		ToolFlow,
		ToolImpact,
		ToolVerifyLogic,
		ToolWorkspace,
	}
}

// VectorToolNames returns a fresh slice containing the 4 MCP tool names enabled
// in vector-only (ckv) mode.
func VectorToolNames() []string {
	return []string{
		ToolLocate,
		ToolContext,
		ToolRationale,
		ToolWorkspace,
	}
}

// OntologyToolNames returns a fresh slice containing the 2 opt-in read-only
// ontology MCP tool names.
func OntologyToolNames() []string {
	return []string{
		ToolOntologyLookup,
		ToolOntologyAssertions,
	}
}

// GovernanceToolNames returns a fresh slice containing the 3 opt-in governance
// and rationale capture MCP tool names.
func GovernanceToolNames() []string {
	return []string{
		ToolRecordDecision,
		ToolCheckIntentConflict,
		ToolPrepareCommitRationale,
	}
}
