package wbft

import "fmt"

type RoundChangeMsg struct {
	Round  uint64
	Sender string
}

type validatorSet struct {
	validators []string
}

func (vs *validatorSet) QuorumSize() int {
	return (2*len(vs.validators))/3 + 1
}

type roundChangeSet struct {
	bySender map[string]uint64
}

func (s *roundChangeSet) Add(sender string, round uint64) int {
	if s.bySender == nil {
		s.bySender = make(map[string]uint64)
	}
	// Duplicate round-change messages from the same validator overwrite without
	// advancing state; quorum check uses unique sender count.
	s.bySender[sender] = round
	return len(s.bySender)
}

type core struct {
	valSet *validatorSet
	rcs    *roundChangeSet
}

func NewCore(vals []string) *core {
	return &core{
		valSet: &validatorSet{validators: vals},
		rcs:    &roundChangeSet{bySender: make(map[string]uint64)},
	}
}

func (c *core) handleRoundChange(msg RoundChangeMsg) error {
	count := c.rcs.Add(msg.Sender, msg.Round)
	quorum := c.valSet.QuorumSize()
	if count < quorum {
		return fmt.Errorf("quorum not reached: have %d need %d", count, quorum)
	}
	return nil
}
