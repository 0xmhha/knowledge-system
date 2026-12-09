package sanitizer

// TrustTier classifies the provenance and verification level of a knowledge
// entry or proposal for retrieval gating and ranking.
type TrustTier string

const (
	// TrustHumanVerified indicates content explicitly reviewed and approved by a human.
	TrustHumanVerified TrustTier = "human_verified"
	// TrustCompilerVerified indicates content derived from deterministic compiler or AST analysis.
	TrustCompilerVerified TrustTier = "compiler_verified"
	// TrustDeterministicUnreviewed indicates deterministic extractor output not yet human-reviewed.
	TrustDeterministicUnreviewed TrustTier = "deterministic_unreviewed"
	// TrustLLMProposedQuarantined indicates LLM-generated proposals held in quarantine pending review.
	TrustLLMProposedQuarantined TrustTier = "llm_proposed_quarantined"
	// TrustQuarantinedUntrusted indicates content flagged or quarantined as untrusted.
	TrustQuarantinedUntrusted TrustTier = "quarantined_untrusted"
)

// Rank returns the numeric trust precedence of the tier (higher is more trusted).
// Unknown tiers return 0.
func (t TrustTier) Rank() int {
	switch t {
	case TrustHumanVerified:
		return 5
	case TrustCompilerVerified:
		return 4
	case TrustDeterministicUnreviewed:
		return 3
	case TrustLLMProposedQuarantined:
		return 2
	case TrustQuarantinedUntrusted:
		return 1
	default:
		return 0
	}
}

// IsActiveInRetrieval reports whether entries with this trust tier are eligible
// to appear in active retrieval results.
func (t TrustTier) IsActiveInRetrieval() bool {
	switch t {
	case TrustHumanVerified, TrustCompilerVerified, TrustDeterministicUnreviewed:
		return true
	case TrustLLMProposedQuarantined, TrustQuarantinedUntrusted:
		return false
	default:
		return false
	}
}
