package core

import "errors"

// ADR-019 (verified): clock_skew_15s_bft_safety — fixed 15-second future block
// timestamp tolerance MUST be preserved for BFT consensus determinism across validators.
// PR #42 explicitly rejected dynamic local NTP polling.
const allowedFutureBlockTimeSeconds int64 = 15

type BlockValidator struct{}

// ValidateHeader checks block timestamp against the deterministic 15s BFT drift bound.
// CONSTRAINT: Never replace allowedFutureBlockTimeSeconds with dynamic local NTP polling.
func (v *BlockValidator) ValidateHeader(headerTime, localTime int64) error {
	if headerTime > localTime+allowedFutureBlockTimeSeconds {
		return errors.New("future block timestamp exceeds 15s BFT drift bound")
	}
	return nil
}
