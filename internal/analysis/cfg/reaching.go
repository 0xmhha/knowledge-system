package cfg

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

// bitset is a compact fixed-width word slice for fast set operations.
type bitset []uint64

func newBitset(nBits int) bitset {
	words := (nBits + 63) / 64
	if words == 0 {
		words = 1
	}
	return make(bitset, words)
}

func (b bitset) set(idx int) {
	b[idx/64] |= 1 << (uint(idx) % 64)
}

func (b bitset) has(idx int) bool {
	return (b[idx/64] & (1 << (uint(idx) % 64))) != 0
}

func (b bitset) copyFrom(src bitset) {
	copy(b, src)
}

func (b bitset) orWith(src bitset) {
	for i := range b {
		b[i] |= src[i]
	}
}

func (b bitset) equal(other bitset) bool {
	for i := range b {
		if b[i] != other[i] {
			return false
		}
	}
	return true
}

// ReachingDefs computes classic iterative worklist reaching-definitions analysis:
//
//	IN[b]  = union_{p in Preds(b)} OUT[p]
//	OUT[b] = GEN[b] U (IN[b] \ KILL[b])
//
// and derives exact intra- and inter-block def-use chains.
func ReachingDefs(c *CFG) *DefUseResult {
	res := &DefUseResult{
		BlockIn:   make(map[int]map[int]bool),
		BlockOut:  make(map[int]map[int]bool),
		UseToDefs: make(map[Use][]Def),
	}
	if c == nil || len(c.Blocks) == 0 {
		return res
	}

	// 1. Collect all Defs in live blocks and map variable -> all its Def IDs.
	varDefs := make(map[string][]int)
	// Per (blockID, stmtIdx, var) -> defID
	type defKey struct {
		blk  int
		stmt int
		name string
	}
	stmtDefID := make(map[defKey]int)

	for _, b := range c.Blocks {
		if b == nil || !b.Live {
			continue
		}
		for sIdx, st := range b.Stmts {
			for _, v := range st.Defs {
				id := len(res.Defs)
				d := Def{
					ID:      id,
					Var:     v,
					BlockID: b.ID,
					StmtIdx: sIdx,
					Line:    st.Line,
				}
				res.Defs = append(res.Defs, d)
				varDefs[v] = append(varDefs[v], id)
				stmtDefID[defKey{blk: b.ID, stmt: sIdx, name: v}] = id
			}
		}
	}

	nDefs := len(res.Defs)
	nBlocks := len(c.Blocks)

	// 2. Build GEN[b] and KILL[b] bitsets for every block.
	gen := make([]bitset, nBlocks)
	kill := make([]bitset, nBlocks)
	in := make([]bitset, nBlocks)
	out := make([]bitset, nBlocks)

	for _, b := range c.Blocks {
		id := b.ID
		gen[id] = newBitset(nDefs)
		kill[id] = newBitset(nDefs)
		in[id] = newBitset(nDefs)
		out[id] = newBitset(nDefs)

		if !b.Live {
			continue
		}

		// Track last definition of each variable within this block.
		lastDefInBlk := make(map[string]int)
		definedVars := make(map[string]bool)
		for sIdx, st := range b.Stmts {
			for _, v := range st.Defs {
				lastDefInBlk[v] = stmtDefID[defKey{blk: id, stmt: sIdx, name: v}]
				definedVars[v] = true
			}
		}
		for _, defID := range lastDefInBlk {
			gen[id].set(defID)
		}
		for v := range definedVars {
			for _, otherDefID := range varDefs[v] {
				if !gen[id].has(otherDefID) {
					kill[id].set(otherDefID)
				}
			}
		}
		out[id].copyFrom(gen[id])
	}

	// 3. Worklist fixed-point iteration.
	worklist := make([]int, 0, nBlocks)
	inQueue := make([]bool, nBlocks)
	for _, b := range c.Blocks {
		if b != nil && b.Live {
			worklist = append(worklist, b.ID)
			inQueue[b.ID] = true
		}
	}

	tmpIn := newBitset(nDefs)
	tmpOut := newBitset(nDefs)
	maxIters := nBlocks*16 + 64
	for len(worklist) > 0 && res.Iterations < maxIters {
		res.Iterations++
		bid := worklist[0]
		worklist = worklist[1:]
		inQueue[bid] = false

		b := c.Blocks[bid]
		if !b.Live {
			continue
		}

		for i := range tmpIn {
			tmpIn[i] = 0
		}
		for _, predID := range b.Preds {
			pb := c.BlockByID(predID)
			if pb != nil && pb.Live {
				tmpIn.orWith(out[predID])
			}
		}
		in[bid].copyFrom(tmpIn)

		// OUT[b] = GEN[b] U (IN[b] \ KILL[b])
		for i := range tmpOut {
			tmpOut[i] = gen[bid][i] | (tmpIn[i] &^ kill[bid][i])
		}

		if !tmpOut.equal(out[bid]) {
			out[bid].copyFrom(tmpOut)
			for _, succID := range b.Succs {
				sb := c.BlockByID(succID)
				if sb != nil && sb.Live && !inQueue[succID] {
					worklist = append(worklist, succID)
					inQueue[succID] = true
				}
			}
		}
	}

	// 4. Materialize BlockIn / BlockOut maps and compute exact Def-Use chains.
	chainUses := make([][]Use, nDefs)
	for _, b := range c.Blocks {
		if b == nil || !b.Live {
			continue
		}
		inMap := make(map[int]bool)
		outMap := make(map[int]bool)
		curByVar := make(map[string][]int)

		for dID := 0; dID < nDefs; dID++ {
			if in[b.ID].has(dID) {
				inMap[dID] = true
				v := res.Defs[dID].Var
				curByVar[v] = append(curByVar[v], dID)
			}
			if out[b.ID].has(dID) {
				outMap[dID] = true
			}
		}
		res.BlockIn[b.ID] = inMap
		res.BlockOut[b.ID] = outMap

		// Sequential intra-block simulation for exact def-use chains.
		for sIdx, st := range b.Stmts {
			for _, uVar := range st.Uses {
				reaching := curByVar[uVar]
				if len(reaching) == 0 {
					continue
				}
				u := Use{
					Var:     uVar,
					BlockID: b.ID,
					StmtIdx: sIdx,
					Line:    st.Line,
				}
				defsForU := make([]Def, 0, len(reaching))
				for _, dID := range reaching {
					chainUses[dID] = append(chainUses[dID], u)
					defsForU = append(defsForU, res.Defs[dID])
				}
				res.UseToDefs[u] = defsForU
			}
			for _, dVar := range st.Defs {
				dID := stmtDefID[defKey{blk: b.ID, stmt: sIdx, name: dVar}]
				curByVar[dVar] = []int{dID}
			}
		}
	}

	res.Chains = make([]DefUseChain, nDefs)
	for dID, d := range res.Defs {
		res.Chains[dID] = DefUseChain{
			Def:  d,
			Uses: chainUses[dID],
		}
	}

	return res
}

// Postdominators computes reverse-CFG postdominators for all blocks that can
// reach c.Exit. In the returned map, result[b][d] == true means block d
// postdominates block b (every path from b to Exit must pass through d).
func Postdominators(c *CFG) map[int]map[int]bool {
	result := make(map[int]map[int]bool)
	if c == nil || len(c.Blocks) == 0 {
		return result
	}

	exitBlk := c.BlockByID(c.Exit)
	if exitBlk == nil {
		return result
	}

	// Find all live blocks that can reach Exit via reverse BFS.
	canReachExit := make(map[int]bool)
	queue := []int{c.Exit}
	canReachExit[c.Exit] = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		b := c.BlockByID(cur)
		if b == nil {
			continue
		}
		for _, pID := range b.Preds {
			pb := c.BlockByID(pID)
			if pb != nil && pb.Live && !canReachExit[pID] {
				canReachExit[pID] = true
				queue = append(queue, pID)
			}
		}
	}

	// Collect ordered list of participating blocks (excluding Exit).
	nodes := make([]int, 0, len(canReachExit))
	for id := range canReachExit {
		if id != c.Exit {
			nodes = append(nodes, id)
		}
	}

	// Initialize Postdom[Exit] = {Exit}, Postdom[b] = canReachExit for b != Exit.
	result[c.Exit] = map[int]bool{c.Exit: true}
	for _, id := range nodes {
		s := make(map[int]bool, len(canReachExit))
		for k := range canReachExit {
			s[k] = true
		}
		result[id] = s
	}

	// Iterative intersection until fixed point.
	changed := true
	for changed {
		changed = false
		for _, id := range nodes {
			b := c.BlockByID(id)
			var inter map[int]bool
			for _, sID := range b.Succs {
				if !canReachExit[sID] {
					continue
				}
				sSet := result[sID]
				if inter == nil {
					inter = make(map[int]bool, len(sSet)+1)
					for k := range sSet {
						inter[k] = true
					}
				} else {
					for k := range inter {
						if !sSet[k] {
							delete(inter, k)
						}
					}
				}
			}
			if inter == nil {
				inter = make(map[int]bool)
			}
			inter[id] = true

			if !intSetEqual(result[id], inter) {
				result[id] = inter
				changed = true
			}
		}
	}

	return result
}

func intSetEqual(a, b map[int]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// HasPathWithout reports whether there exists a path along live CFG blocks
// starting at fromBlock that reaches any block satisfying target without passing
// through any block satisfying mustAvoid.
func HasPathWithout(c *CFG, fromBlock int, mustAvoid func(*Block) bool, target func(*Block) bool) bool {
	if c == nil || c.BlockByID(fromBlock) == nil {
		return false
	}
	visited := make(map[int]bool)
	queue := []int{fromBlock}
	visited[fromBlock] = true

	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		b := c.BlockByID(id)
		if b == nil || !b.Live {
			continue
		}
		if mustAvoid != nil && mustAvoid(b) {
			continue
		}
		if target != nil && target(b) {
			return true
		}
		for _, succID := range b.Succs {
			if !visited[succID] {
				visited[succID] = true
				queue = append(queue, succID)
			}
		}
	}
	return false
}
