// Package cfg re-exports intraprocedural control-flow graph, reaching-definitions
// dataflow, and postdominator helpers from
// github.com/0xmhha/knowledge-system/pkg/analysis/cfg for backward
// compatibility with internal callers.
package cfg

import (
	"go/ast"
	"go/token"

	pkgcfg "github.com/0xmhha/knowledge-system/pkg/analysis/cfg"
)

// Type aliases re-exported from pkg/analysis/cfg.
type (
	StmtInfo     = pkgcfg.StmtInfo
	Block        = pkgcfg.Block
	CFG          = pkgcfg.CFG
	Def          = pkgcfg.Def
	Use          = pkgcfg.Use
	DefUseChain  = pkgcfg.DefUseChain
	DefUseResult = pkgcfg.DefUseResult
)

// BuildGoCFG builds an intraprocedural CFG for a parsed Go function declaration.
func BuildGoCFG(fset *token.FileSet, fn *ast.FuncDecl) *CFG {
	return pkgcfg.BuildGoCFG(fset, fn)
}

// BuildGoCFGFromSource parses Go source code and builds an intraprocedural CFG.
func BuildGoCFGFromSource(src []byte, startLine int) (*CFG, error) {
	return pkgcfg.BuildGoCFGFromSource(src, startLine)
}

// BuildStructuralCFG builds a structural intraprocedural CFG for non-Go source snippets.
func BuildStructuralCFG(lang string, src []byte, startLine int) (*CFG, error) {
	return pkgcfg.BuildStructuralCFG(lang, src, startLine)
}

// ReachingDefs computes classic iterative worklist reaching-definitions analysis.
func ReachingDefs(c *CFG) *DefUseResult {
	return pkgcfg.ReachingDefs(c)
}

// Postdominators computes postdominator sets for all live blocks of c.
func Postdominators(c *CFG) map[int]map[int]bool {
	return pkgcfg.Postdominators(c)
}

// HasPathWithout reports whether there is a directed path from fromBlock to a
// block satisfying target without passing through any block satisfying mustAvoid.
func HasPathWithout(c *CFG, fromBlock int, mustAvoid func(*Block) bool, target func(*Block) bool) bool {
	return pkgcfg.HasPathWithout(c, fromBlock, mustAvoid, target)
}
