// Package cfg provides on-demand intraprocedural control-flow graphs,
// reaching-definitions dataflow analysis, and postdominator queries for Go
// and structural multi-language source snippets.
package cfg

// StmtInfo captures lightweight static facts for a single statement or
// condition expression inside a basic block.
type StmtInfo struct {
	Line      int
	Kind      string
	Text      string
	Defs      []string
	Uses      []string
	Calls     []string
	HasDefer  bool
	IsLockAcq bool
	IsLockRel bool
	IsReturn  bool
}

// Block represents a single basic block in an intraprocedural CFG.
type Block struct {
	ID        int
	StartLine int
	EndLine   int
	Stmts     []StmtInfo
	Succs     []int
	Preds     []int
	Returns   bool
	Live      bool
	IsExit    bool
}

// CFG is an intraprocedural control-flow graph with explicit Entry and Exit
// block IDs. Block IDs correspond to indices in Blocks.
type CFG struct {
	Language string
	FuncName string
	Blocks   []*Block
	Entry    int
	Exit     int
}

// BlockByID returns the block with the given ID, or nil if out of range.
func (c *CFG) BlockByID(id int) *Block {
	if c == nil || id < 0 || id >= len(c.Blocks) {
		return nil
	}
	return c.Blocks[id]
}

// LiveBlocks returns all blocks marked Live in block ID order.
func (c *CFG) LiveBlocks() []*Block {
	if c == nil {
		return nil
	}
	out := make([]*Block, 0, len(c.Blocks))
	for _, b := range c.Blocks {
		if b != nil && b.Live {
			out = append(out, b)
		}
	}
	return out
}

// addEdge adds a directed CFG edge from -> to while avoiding duplicates.
func (c *CFG) addEdge(from, to int) {
	fb := c.BlockByID(from)
	tb := c.BlockByID(to)
	if fb == nil || tb == nil {
		return
	}
	for _, s := range fb.Succs {
		if s == to {
			return
		}
	}
	fb.Succs = append(fb.Succs, to)
	tb.Preds = append(tb.Preds, from)
}
