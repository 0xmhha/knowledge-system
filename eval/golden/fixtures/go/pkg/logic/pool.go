package logic

import "errors"

// SubPool validates queued transactions prior to re-injection.
type SubPool struct {
	MinSize int
}

// Validate checks transaction structural validity.
func (s *SubPool) Validate(tx []byte) error {
	if len(tx) < s.MinSize {
		return errors.New("transaction too small")
	}
	return nil
}

// Pool manages pending transactions during chain reorgs.
type Pool struct {
	sub     *SubPool
	pending [][]byte
}

// NewPool constructs a Pool backed by sub.
func NewPool(sub *SubPool) *Pool {
	return &Pool{sub: sub}
}

// Reorg re-validates transactions and enqueues them into pending.
// BUG (GT-GO-20): silently discards the error returned by subPool.Validate(tx).
func (p *Pool) Reorg(txs [][]byte) {
	for _, tx := range txs {
		p.sub.Validate(tx)
		p.pending = append(p.pending, tx)
	}
}

// PendingCount returns the number of pending transactions.
func (p *Pool) PendingCount() int {
	return len(p.pending)
}
