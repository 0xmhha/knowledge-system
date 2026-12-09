// Package cfg provides on-demand intraprocedural control-flow graphs,
// reaching-definitions dataflow analysis, and postdominator queries for Go
// and structural multi-language source snippets.
package cfg

import "github.com/0xmhha/knowledge-system/pkg/model"

// Type aliases re-exported from github.com/0xmhha/knowledge-system/pkg/model.
type (
	StmtInfo = model.StmtInfo
	Block    = model.Block
	CFG      = model.CFG
)
