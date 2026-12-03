package gov

// ProposalQuorum is an unrelated governance voting threshold (distractor for WBFT quorum).
func ProposalQuorum(totalWeight uint64) uint64 {
	return totalWeight / 2
}
