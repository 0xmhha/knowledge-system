package model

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

// AddEdge adds a directed CFG edge from -> to while avoiding duplicates.
func (c *CFG) AddEdge(from, to int) {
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

// Def identifies a single variable definition point inside a CFG.
type Def struct {
	ID      int
	Var     string
	BlockID int
	StmtIdx int
	Line    int
}

// Use identifies a single variable read/use point inside a CFG.
type Use struct {
	Var     string
	BlockID int
	StmtIdx int
	Line    int
}

// DefUseChain links a Def to all Uses it reaches.
type DefUseChain struct {
	Def  Def
	Uses []Use
}

// DefUseResult holds converged reaching-definitions sets and def-use chains.
type DefUseResult struct {
	Defs       []Def
	BlockIn    map[int]map[int]bool // blockID -> set of Def.ID reaching entry of block
	BlockOut   map[int]map[int]bool // blockID -> set of Def.ID reaching exit of block
	Chains     []DefUseChain
	UseToDefs  map[Use][]Def
	Iterations int
}

// DefsAtBlockIn returns all definitions of varName reaching the entry of blockID.
func (r *DefUseResult) DefsAtBlockIn(blockID int, varName string) []Def {
	if r == nil {
		return nil
	}
	inSet := r.BlockIn[blockID]
	if len(inSet) == 0 {
		return nil
	}
	var out []Def
	for _, d := range r.Defs {
		if d.Var == varName && inSet[d.ID] {
			out = append(out, d)
		}
	}
	return out
}

// DefsForUse returns all definitions reaching the given (blockID, stmtIdx, varName).
func (r *DefUseResult) DefsForUse(blockID, stmtIdx int, varName string) []Def {
	if r == nil {
		return nil
	}
	var out []Def
	for u, defs := range r.UseToDefs {
		if u.BlockID == blockID && u.StmtIdx == stmtIdx && u.Var == varName {
			out = append(out, defs...)
		}
	}
	return out
}
