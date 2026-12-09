// Package rules re-exports the 11 deterministic static analysis rules over Go
// AST, go/types, and intraprocedural CFGs from
// github.com/0xmhha/knowledge-system/pkg/analysis/rules for backward
// compatibility with internal callers.
package rules

import pkgrules "github.com/0xmhha/knowledge-system/pkg/analysis/rules"

// Provenance levels matching CKS v2 ProvenanceTier semantics.
const (
	ProvenanceHeuristic = pkgrules.ProvenanceHeuristic
	ProvenanceAST       = pkgrules.ProvenanceAST
	ProvenanceStatic    = pkgrules.ProvenanceStatic
	ProvenanceCompiler  = pkgrules.ProvenanceCompiler
)

// Type aliases re-exported from pkg/analysis/rules.
type (
	Finding  = pkgrules.Finding
	Analyzer = pkgrules.Analyzer
)
