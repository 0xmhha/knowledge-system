package composer

import (
	"math"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

const (
	// ConfidenceHighThreshold is the minimum top fused score for high confidence.
	ConfidenceHighThreshold = 0.70
	// ConfidenceMediumThreshold is the minimum top fused score for medium confidence.
	ConfidenceMediumThreshold = 0.35

	scoreRoundScale = 1e12
)

// ScoringWeights centralizes retrieval channel blending alphas, confidence
// thresholds, and ranking weights used across Composer tools.
type ScoringWeights struct {
	ConfidenceHigh             float64
	ConfidenceMedium           float64
	ExactAlpha                 float64
	SemanticAlpha              float64
	NLAlpha                    float64
	MultiHopAlpha              float64
	SemanticCategoryAlpha      float64
	SemanticVectorMin          float64
	LocalHashVectorMin         float64
	RegexExactLexical          float64
	FTSLexicalBase             float64
	FTSLexicalWeight           float64
	HybridLexicalMinGate       float64
	HybridScoreFloor           float64
	HybridLexicalFallbackScale float64
	VerifiedChunkBoost         float64
	CanonicalIDExactScore      float64
	ExactBaseScore             float64
	ExactQualPriorityBoost     float64
	ExactQualMatchBoost        float64
	PromotedBaseTypeBoost      float64
	PromotedTargetBoost        float64
	PromotedAliasPenalty       float64
	ProdActivityBoost          float64
	TokenOverlapBase           float64
	TokenOverlapCovWeight      float64
	TokenOverlapMultiHitBonus  float64
	BodyTokenBase              float64
	BodyTokenLineWeight        float64
	BodyTokenFileWeight        float64
	SafetyFindingBase          float64
	SafetyFindingMatchWeight   float64
	PPRSeedBias                float64
	CorePPRWeight              float64
	CoreExactBoost             float64
	CoreExactProdActivityBoost float64
	CoreSafetyFindingBoost     float64
	CoreNeighborPPRWeight      float64
	RelOutSafetyBoost          float64
	RelOutSalientBoost         float64
	RelExtendsBoost            float64
	CoWriterBaseBoost          float64
	CoWriterFindingBoost       float64
	RelInBaseBoost             float64
	RelInSafetyBoost           float64
	RelInSalientBoost          float64
	VectorRationaleMinScore    float64
	FastTargetMatchBoost       float64
	DisambigFileMatchBoost     float64
	DisambigUnconnectedScale   float64
	DisambigOverloadMatchBoost float64
	EdgeImpactSalientBoost     float64
	StandaloneFTSScoreFallback float64
}

// DefaultScoringWeights holds the calibrated production defaults for Composer ranking.
var DefaultScoringWeights = ScoringWeights{
	ConfidenceHigh:             ConfidenceHighThreshold,
	ConfidenceMedium:           ConfidenceMediumThreshold,
	ExactAlpha:                 0.85,
	SemanticAlpha:              0.25,
	NLAlpha:                    0.30,
	MultiHopAlpha:              0.55,
	SemanticCategoryAlpha:      0.45,
	SemanticVectorMin:          0.15,
	LocalHashVectorMin:         0.22,
	RegexExactLexical:          1.0,
	FTSLexicalBase:             0.45,
	FTSLexicalWeight:           0.40,
	HybridLexicalMinGate:       0.50,
	HybridScoreFloor:           0.25,
	HybridLexicalFallbackScale: 0.50,
	VerifiedChunkBoost:         0.15,
	CanonicalIDExactScore:      1.5,
	ExactBaseScore:             1.0,
	ExactQualPriorityBoost:     0.55,
	ExactQualMatchBoost:        0.35,
	PromotedBaseTypeBoost:      0.10,
	PromotedTargetBoost:        0.30,
	PromotedAliasPenalty:       0.05,
	ProdActivityBoost:          0.15,
	TokenOverlapBase:           0.25,
	TokenOverlapCovWeight:      0.65,
	TokenOverlapMultiHitBonus:  0.15,
	BodyTokenBase:              0.20,
	BodyTokenLineWeight:        0.35,
	BodyTokenFileWeight:        0.15,
	SafetyFindingBase:          0.30,
	SafetyFindingMatchWeight:   0.15,
	PPRSeedBias:                0.05,
	CorePPRWeight:              0.35,
	CoreExactBoost:             0.35,
	CoreExactProdActivityBoost: 0.15,
	CoreSafetyFindingBoost:     0.25,
	CoreNeighborPPRWeight:      0.30,
	RelOutSafetyBoost:          0.45,
	RelOutSalientBoost:         0.25,
	RelExtendsBoost:            0.20,
	CoWriterBaseBoost:          0.40,
	CoWriterFindingBoost:       0.25,
	RelInBaseBoost:             0.15,
	RelInSafetyBoost:           0.35,
	RelInSalientBoost:          0.20,
	VectorRationaleMinScore:    0.25,
	FastTargetMatchBoost:       0.60,
	DisambigFileMatchBoost:     0.45,
	DisambigUnconnectedScale:   0.40,
	DisambigOverloadMatchBoost: 0.50,
	EdgeImpactSalientBoost:     0.20,
	StandaloneFTSScoreFallback: 0.5,
}

func confidenceForScore(score float64) string {
	if score >= DefaultScoringWeights.ConfidenceHigh {
		return "high"
	}
	if score >= DefaultScoringWeights.ConfidenceMedium {
		return "medium"
	}
	return "low"
}

func roundScore12(v float64) float64 {
	return math.Round(v*scoreRoundScale) / scoreRoundScale
}

func toWireCoreSymbol(vc *viewCache, sym model.Symbol) wire.CoreSymbol {
	return wire.CoreSymbol{
		ID: sym.SymbolID, Kind: sym.Kind, QName: canonicalDisplayQName(sym),
		File: sym.FilePath, Span: formatSpan(sym),
		StartLine: sym.StartLine, EndLine: sym.EndLine,
		Authority: vc.hitsEffectiveScore(sym), Provenance: sym.Provenance.String(),
	}
}

func toStandaloneWireCoreSymbol(sym model.Symbol, authority float64) wire.CoreSymbol {
	return wire.CoreSymbol{
		ID: sym.SymbolID, Kind: sym.Kind, QName: sym.QualifiedName,
		File: sym.FilePath, Span: "1-1", StartLine: 1, EndLine: 1,
		Authority: authority, Provenance: sym.Provenance.String(),
	}
}

func buildSeedWeights(vc *viewCache, ranked []vector.FusedCandidate, maxSeeds int) map[int64]float64 {
	weights := make(map[int64]float64)
	for i, c := range ranked {
		if i >= maxSeeds {
			break
		}
		if sym, ok := vc.byID[c.ID]; ok && isProdScope(sym.Layer) {
			weights[sym.SymPK] = c.Score + DefaultScoringWeights.PPRSeedBias
		}
	}
	return weights
}

func effectiveHybridHitScore(hh vector.HybridHit) float64 {
	sc := math.Max(hh.Score, hh.VectorNorm)
	if hh.LexicalNorm > DefaultScoringWeights.HybridLexicalMinGate && sc < DefaultScoringWeights.HybridScoreFloor {
		sc = math.Max(sc, hh.LexicalNorm*DefaultScoringWeights.HybridLexicalFallbackScale)
	}
	return sc
}

func resolveLocalHashVectorFloor(bridge *vector.Bridge, baseFloor float64) float64 {
	if baseFloor <= 0 && bridge != nil && bridge.Embedder() != nil {
		if _, isHash := bridge.Embedder().(*vector.LocalHashEmbedder); isHash {
			return DefaultScoringWeights.LocalHashVectorMin
		}
	}
	return baseFloor
}
