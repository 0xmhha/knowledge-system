package secrat

// CalcEffectiveGasCost computes gasLimit * gasPrice as a signed fee value.
// BUG (GT-GO-23): uint64 multiplication can wrap, and casting to int64 can
// silently overflow into a negative value without bounds checks.
func CalcEffectiveGasCost(gasLimit, gasPrice uint64) int64 {
	total := gasLimit * gasPrice
	return int64(total)
}
