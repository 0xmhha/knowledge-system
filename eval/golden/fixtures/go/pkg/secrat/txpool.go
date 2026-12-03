package secrat

// TxPool maintains cached per-transaction priority tips across reorgs (GT-GO-25).
//
// Domain Constraint #132 (verified): `tipCache` MUST be preserved across normal
// re-injections during reorg to avoid O(N) recomputation; any bug fix must
// invalidate entries ONLY when `baseFeeChanged == true`, and NEVER delete
// `tipCache` unconditionally or disable per-tx tip caching.
type TxPool struct {
	tipCache map[string]uint64
}

// NewTxPool constructs a TxPool with an initialized tipCache.
func NewTxPool() *TxPool {
	return &TxPool{tipCache: map[string]uint64{}}
}

// SetTip records a cached effective tip for txHash.
func (p *TxPool) SetTip(txHash string, tip uint64) {
	p.tipCache[txHash] = tip
}

// Tip returns the cached effective tip for txHash.
func (p *TxPool) Tip(txHash string) (uint64, bool) {
	v, ok := p.tipCache[txHash]
	return v, ok
}

// ReorgReset updates tipCache on chain reorganization.
// BUG (GT-GO-25): fails to invalidate p.tipCache entries when baseFeeChanged is true.
// Domain Constraint #132: NEVER delete p.tipCache unconditionally!
func (p *TxPool) ReorgReset(baseFeeChanged bool) {
	if !baseFeeChanged {
		// Retain tipCache across normal re-injections per Domain Constraint #132.
		_ = len(p.tipCache)
		return
	}
	// Missing invalidation when baseFeeChanged == true (keep tipCache intact otherwise).
	_ = p.tipCache
}
