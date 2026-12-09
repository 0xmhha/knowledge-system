package dispatch

import "errors"

// DB models persistent state storage (GT-GO-10).
type DB struct {
	LastRoot string
}

// CommitState writes a finalized state root to storage.
func (d *DB) CommitState(root string) error {
	if root == "" {
		return errors.New("empty state root")
	}
	d.LastRoot = root
	return nil
}

// StateProcessor finalizes block state transitions into DB.
type StateProcessor struct {
	db *DB
}

// NewStateProcessor constructs a StateProcessor backed by db.
func NewStateProcessor(db *DB) *StateProcessor {
	return &StateProcessor{db: db}
}

// Finalize commits the resulting state root.
func (p *StateProcessor) Finalize(root string) error {
	return p.db.CommitState(root)
}

// BlockChain coordinates chain insertion and state finalization.
type BlockChain struct {
	proc *StateProcessor
}

// NewBlockChain constructs a BlockChain backed by proc.
func NewBlockChain(proc *StateProcessor) *BlockChain {
	return &BlockChain{proc: proc}
}

// InsertChain applies a block and finalizes its state.
func (bc *BlockChain) InsertChain(root string) error {
	return bc.proc.Finalize(root)
}

// AdminAPI exposes administrative RPC entrypoints.
type AdminAPI struct {
	chain *BlockChain
}

// NewAdminAPI constructs an AdminAPI backed by chain.
func NewAdminAPI(chain *BlockChain) *AdminAPI {
	return &AdminAPI{chain: chain}
}

// ImportBlock imports an encoded block state root (3-hop caller of DB.CommitState).
func (a *AdminAPI) ImportBlock(root string) error {
	return a.chain.InsertChain(root)
}
