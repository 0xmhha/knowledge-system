// Package dispatch provides dynamic dispatch, callback registration, generic,
// external-boundary, and multi-hop call chain fixtures (GT-GO-06..10).
package dispatch

import "errors"

// Engine validates consensus block headers.
type Engine interface {
	VerifyHeader(height uint64) error
}

// LiveBFT is the production consensus engine reachable from cmd/app/main.go.
type LiveBFT struct{}

// VerifyHeader checks consensus quorum for height.
func (LiveBFT) VerifyHeader(height uint64) error {
	return checkQuorum(height)
}

// UnusedMockEngine is a CHA decoy implementing Engine that is never instantiated.
type UnusedMockEngine struct{}

// VerifyHeader satisfies Engine for UnusedMockEngine.
func (UnusedMockEngine) VerifyHeader(height uint64) error {
	return nil
}

// ProcessBlock invokes VerifyHeader through the Engine interface.
func ProcessBlock(eng Engine, height uint64) error {
	return eng.VerifyHeader(height)
}

func checkQuorum(height uint64) error {
	if height == 0 {
		return errors.New("genesis height cannot be verified as block")
	}
	return nil
}
