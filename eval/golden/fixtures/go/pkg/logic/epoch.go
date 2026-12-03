package logic

import "errors"

// EpochState holds the active validator set for the current epoch.
type EpochState struct {
	validators []string
}

// Validators returns a snapshot of the active validators.
func (s *EpochState) Validators() []string {
	return s.validators
}

// EpochManager coordinates validator set updates.
type EpochManager struct {
	state  *EpochState
	quorum int
}

// NewEpochManager constructs an EpochManager with minimum quorum threshold.
func NewEpochManager(quorum int) *EpochManager {
	return &EpochManager{
		state:  &EpochState{},
		quorum: quorum,
	}
}

func (m *EpochManager) checkQuorum(vals []string) bool {
	return len(vals) >= m.quorum
}

// CommitEpoch updates validators only after checkQuorum passes.
func (m *EpochManager) CommitEpoch(vals []string) error {
	if !m.checkQuorum(vals) {
		return errors.New("quorum threshold not met")
	}
	m.state.validators = vals
	return nil
}

// ApplyOverride writes EpochState.validators without checking checkQuorum (GT-GO-18).
func (m *EpochManager) ApplyOverride(vals []string) {
	m.state.validators = vals
}
