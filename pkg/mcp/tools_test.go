package mcp

import (
	"slices"
	"testing"
)

func TestToolNameConstants(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{name: "ToolLocate", got: ToolLocate, want: "code_locate"},
		{name: "ToolContext", got: ToolContext, want: "code_context"},
		{name: "ToolFlow", got: ToolFlow, want: "code_flow"},
		{name: "ToolImpact", got: ToolImpact, want: "code_impact"},
		{name: "ToolVerifyLogic", got: ToolVerifyLogic, want: "code_verify_logic"},
		{name: "ToolRationale", got: ToolRationale, want: "code_rationale"},
		{name: "ToolWorkspace", got: ToolWorkspace, want: "code_workspace"},
		{name: "ToolOntologyLookup", got: ToolOntologyLookup, want: "ontology_lookup"},
		{name: "ToolOntologyAssertions", got: ToolOntologyAssertions, want: "ontology_assertions"},
		{name: "ToolRecordDecision", got: ToolRecordDecision, want: "code_record_decision"},
		{name: "ToolCheckIntentConflict", got: ToolCheckIntentConflict, want: "code_check_intent_conflict"},
		{name: "ToolPrepareCommitRationale", got: ToolPrepareCommitRationale, want: "code_prepare_commit_rationale"},
	}

	seen := make(map[string]string, len(cases))
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
		if prev, dup := seen[tc.got]; dup {
			t.Errorf("duplicate tool string %q for %s and %s", tc.got, prev, tc.name)
		}
		seen[tc.got] = tc.name
	}
}

func TestToolNameLists_ExactAndFreshSlice(t *testing.T) {
	cases := []struct {
		name string
		fn   func() []string
		want []string
	}{
		{
			name: "CoreToolNames",
			fn:   CoreToolNames,
			want: []string{
				"code_locate",
				"code_context",
				"code_flow",
				"code_impact",
				"code_verify_logic",
				"code_rationale",
				"code_workspace",
			},
		},
		{
			name: "GraphToolNames",
			fn:   GraphToolNames,
			want: []string{
				"code_locate",
				"code_context",
				"code_flow",
				"code_impact",
				"code_verify_logic",
				"code_workspace",
			},
		},
		{
			name: "VectorToolNames",
			fn:   VectorToolNames,
			want: []string{
				"code_locate",
				"code_context",
				"code_rationale",
				"code_workspace",
			},
		},
		{
			name: "OntologyToolNames",
			fn:   OntologyToolNames,
			want: []string{
				"ontology_lookup",
				"ontology_assertions",
			},
		},
		{
			name: "GovernanceToolNames",
			fn:   GovernanceToolNames,
			want: []string{
				"code_record_decision",
				"code_check_intent_conflict",
				"code_prepare_commit_rationale",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.fn()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s() = %v, want %v", tc.name, got, tc.want)
			}
			// Mutate returned slice and ensure subsequent calls are unaffected.
			got[0] = "mutated"
			gotAgain := tc.fn()
			if !slices.Equal(gotAgain, tc.want) {
				t.Fatalf("%s() shared backing array after mutation: %v", tc.name, gotAgain)
			}
		})
	}
}
