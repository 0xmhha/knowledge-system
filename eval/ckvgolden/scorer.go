package ckvgolden

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
)

// ArmResponse captures the single-turn retrieval output of one Arm for one Case.
type ArmResponse struct {
	CaseID                   string   `json:"case_id"`
	ArmName                  string   `json:"arm_name"`
	ReturnedChunks           []string `json:"returned_chunks"`
	ReturnedSeedSymbols      []string `json:"returned_seed_symbols"`
	ReturnedGraphPackSymbols []string `json:"returned_graph_pack_symbols"`
	PackText                 string   `json:"pack_text,omitempty"`
	Abstained                bool     `json:"abstained"`
	AbstainReason            string   `json:"abstain_reason,omitempty"`
	LatencyMs                float64  `json:"latency_ms"`
	ExtraRounds              int      `json:"extra_rounds,omitempty"`
}

// CaseScore records per-case 6-axis evaluation results.
type CaseScore struct {
	CaseID               string   `json:"case_id"`
	Split                string   `json:"split"`
	Track                string   `json:"track"`
	Domain               string   `json:"domain"`
	QueryLang            string   `json:"query_lang"`
	ExpectAbstain        bool     `json:"expect_abstain"`
	Abstained            bool     `json:"abstained"`
	RecallAt5            *float64 `json:"recall_at_5,omitempty"`
	MRRAt10              *float64 `json:"mrr_at_10,omitempty"`
	NDCGAt10             *float64 `json:"ndcg_at_10,omitempty"`
	SeedSymbolF1         *float64 `json:"seed_symbol_f1,omitempty"`
	GraphPackRecall      *float64 `json:"graph_pack_recall,omitempty"`
	RationaleCoverage    *float64 `json:"rationale_coverage,omitempty"`
	TemporalLeakage      *float64 `json:"temporal_leakage,omitempty"`
	SupersededSuppressed *float64 `json:"superseded_suppressed,omitempty"`
	AbstentionHit        *float64 `json:"abstention_hit,omitempty"`
	FalseAbstain         *float64 `json:"false_abstain,omitempty"`
	HomonymContaminated  *float64 `json:"homonym_contaminated,omitempty"`
	LatencyMs            float64  `json:"latency_ms"`
	PackTokens           int      `json:"pack_tokens"`
}

// ArmMetrics holds all 6-axis metrics aggregated over a set of cases.
type ArmMetrics struct {
	CasesRun int `json:"cases_run"`

	// Axis 1: Chunk Retrieval Ranking
	RecallAt5 float64 `json:"recall_at_5"`
	MRRAt10   float64 `json:"mrr_at_10"`
	NDCGAt10  float64 `json:"ndcg_at_10"`

	// Axis 2: Graph & Symbol Pack Quality
	SeedSymbolF1    float64 `json:"seed_symbol_f1"`
	GraphPackRecall float64 `json:"graph_pack_recall"`

	// Axis 3: Rationale & Anti-Slop Coverage
	RationaleCoverage float64 `json:"rationale_coverage"`

	// Axis 4: Temporal & Supersession Hygiene
	TemporalLeakageRate       float64 `json:"temporal_leakage_rate"`
	SupersededSuppressionRate float64 `json:"superseded_suppression_rate"`

	// Axis 5: Abstention & Adversarial Robustness
	AbstentionRecall     float64 `json:"abstention_recall"`
	FalseAbstainRate     float64 `json:"false_abstain_rate"`
	HomonymContamination float64 `json:"homonym_contamination"`

	// Axis 6: Efficiency
	LatencyP50Ms  float64 `json:"latency_p50_ms"`
	LatencyP95Ms  float64 `json:"latency_p95_ms"`
	AvgPackTokens float64 `json:"avg_pack_tokens"`
}

// ArmReport combines overall and per-track 6-axis metrics with per-case scores.
type ArmReport struct {
	ArmName string                `json:"arm_name"`
	Overall ArmMetrics            `json:"overall"`
	ByTrack map[string]ArmMetrics `json:"by_track"`
	PerCase []CaseScore           `json:"per_case"`
}

// ScoreArm evaluates all responses for an arm against cases and corpus metadata.
func ScoreArm(armName string, ws *BuiltWorkspace, ds *Dataset, cases []Case, responses []ArmResponse) ArmReport {
	respByID := make(map[string]ArmResponse, len(responses))
	for _, r := range responses {
		respByID[r.CaseID] = r
	}

	artifactMeta := make(map[string]ManifestArtifact, len(ds.CorpusManifest)+2)
	if ws != nil {
		for k, v := range ws.ArtifactMeta {
			artifactMeta[k] = v
		}
	}
	for _, a := range ds.CorpusManifest {
		if _, exists := artifactMeta[a.ArtifactID]; !exists {
			artifactMeta[a.ArtifactID] = a
		}
	}

	perCase := make([]CaseScore, 0, len(cases))
	byTrackCases := make(map[string][]CaseScore)

	for _, c := range cases {
		resp := respByID[c.ID]
		cs := scoreSingleCase(ws, artifactMeta, c, resp)
		perCase = append(perCase, cs)
		byTrackCases[c.Track] = append(byTrackCases[c.Track], cs)
	}

	byTrack := make(map[string]ArmMetrics, len(byTrackCases))
	for track, items := range byTrackCases {
		byTrack[track] = aggregateMetrics(items)
	}

	return ArmReport{
		ArmName: armName,
		Overall: aggregateMetrics(perCase),
		ByTrack: byTrack,
		PerCase: perCase,
	}
}

func scoreSingleCase(ws *BuiltWorkspace, meta map[string]ManifestArtifact, c Case, resp ArmResponse) CaseScore {
	packTokens := 0
	if resp.PackText != "" {
		packTokens = len(resp.PackText) / 4
		if packTokens == 0 {
			packTokens = 1
		}
	}

	cs := CaseScore{
		CaseID:        c.ID,
		Split:         c.Split,
		Track:         c.Track,
		Domain:        c.Domain,
		QueryLang:     c.QueryLang,
		ExpectAbstain: c.ExpectAbstain,
		Abstained:     resp.Abstained,
		LatencyMs:     round4(resp.LatencyMs),
		PackTokens:    packTokens,
	}

	// Axis 1: Recall@5, MRR@10, NDCG@10 on non-abstention cases with expected chunks.
	if len(c.ExpectedChunks) > 0 {
		expSet := toStringSet(c.ExpectedChunks)
		exclSet := toStringSet(c.MustExcludeChunks)

		top5 := sliceTopK(resp.ReturnedChunks, 5)
		hits5 := 0
		for _, id := range top5 {
			if expSet[id] {
				hits5++
			}
		}
		r5 := float64(hits5) / float64(len(expSet))
		cs.RecallAt5 = floatPtr(round4(r5))

		top10 := sliceTopK(resp.ReturnedChunks, 10)
		mrr := 0.0
		for i, id := range top10 {
			if expSet[id] {
				mrr = 1.0 / float64(i+1)
				break
			}
		}
		cs.MRRAt10 = floatPtr(round4(mrr))

		ndcg := computeNDCGAt10(top10, c, expSet, exclSet, meta)
		cs.NDCGAt10 = floatPtr(round4(ndcg))
	}

	// Axis 2: SeedSymbolF1 & GraphPackRecall
	if len(c.ExpectedSeedSymbols) > 0 {
		retSyms := normalizeSymbolList(ws, resp.ReturnedSeedSymbols)
		expSyms := normalizeSymbolList(ws, c.ExpectedSeedSymbols)
		f1 := computeSetF1(retSyms, expSyms)
		cs.SeedSymbolF1 = floatPtr(round4(f1))
	}
	if len(c.ExpectedGraphPackSymbols) > 0 {
		retPack := normalizeSymbolList(ws, resp.ReturnedGraphPackSymbols)
		expPack := normalizeSymbolList(ws, c.ExpectedGraphPackSymbols)
		rec := computeSetRecall(retPack, expPack)
		cs.GraphPackRecall = floatPtr(round4(rec))
	}

	// Axis 3: RationaleCoverage
	if len(c.MustIncludeRationale) > 0 {
		cov := computeRationaleCoverage(c.MustIncludeRationale, resp.PackText)
		cs.RationaleCoverage = floatPtr(round4(cov))
	}

	// Axis 4: TemporalLeakageRate & SupersededSuppressionRate
	if c.TemporalCutoffUnix > 0 {
		leaked := 0.0
		top10 := sliceTopK(resp.ReturnedChunks, 10)
		for _, id := range top10 {
			if a, ok := meta[id]; ok && a.CreatedAtUnix > c.TemporalCutoffUnix {
				leaked = 1.0
				break
			}
		}
		cs.TemporalLeakage = floatPtr(leaked)
	}

	if c.RequireSupersededFiltered || (c.TemporalCutoffUnix == 0 && hasSupersededInExclude(c.MustExcludeChunks, meta)) {
		suppressed := 1.0
		top5 := sliceTopK(resp.ReturnedChunks, 5)
		exclSet := toStringSet(c.MustExcludeChunks)
		for _, id := range top5 {
			if isSupersededArtifact(id, meta) || (c.RequireSupersededFiltered && exclSet[id]) {
				suppressed = 0.0
				break
			}
		}
		cs.SupersededSuppressed = floatPtr(suppressed)
	}

	// Axis 5: AbstentionRecall, FalseAbstainRate, HomonymContamination
	if c.ExpectAbstain {
		hit := 0.0
		if resp.Abstained {
			hit = 1.0
		}
		cs.AbstentionHit = floatPtr(hit)
	} else {
		fa := 0.0
		if resp.Abstained {
			fa = 1.0
		}
		cs.FalseAbstain = floatPtr(fa)
	}

	if len(c.MustExcludeChunks) > 0 {
		exclSet := toStringSet(c.MustExcludeChunks)
		top5 := sliceTopK(resp.ReturnedChunks, 5)
		contaminated := 0.0
		for _, id := range top5 {
			if exclSet[id] {
				contaminated = 1.0
				break
			}
		}
		cs.HomonymContaminated = floatPtr(contaminated)
	}

	return cs
}

func computeNDCGAt10(top10 []string, c Case, expSet, exclSet map[string]bool, meta map[string]ManifestArtifact) float64 {
	dcg := 0.0
	for i, id := range top10 {
		rel := 0.0
		if expSet[id] {
			rel = 2.0
		} else if !exclSet[id] {
			if a, ok := meta[id]; ok && a.Domain == c.Domain && a.SupersededBy == nil {
				if c.TemporalCutoffUnix == 0 || a.CreatedAtUnix <= c.TemporalCutoffUnix {
					rel = 1.0
				}
			}
		}
		if rel > 0 {
			dcg += (math.Pow(2, rel) - 1.0) / math.Log2(float64(i+2))
		}
	}

	// Build ideal relevance list up to 10 items.
	ideal := make([]float64, 0, 10)
	for range expSet {
		if len(ideal) < 10 {
			ideal = append(ideal, 2.0)
		}
	}
	sameDomainExtras := 0
	for id, a := range meta {
		if expSet[id] || exclSet[id] || a.Domain != c.Domain || a.SupersededBy != nil {
			continue
		}
		if c.TemporalCutoffUnix > 0 && a.CreatedAtUnix > c.TemporalCutoffUnix {
			continue
		}
		sameDomainExtras++
	}
	for i := 0; i < sameDomainExtras && len(ideal) < 10; i++ {
		ideal = append(ideal, 1.0)
	}

	idcg := 0.0
	for i, rel := range ideal {
		idcg += (math.Pow(2, rel) - 1.0) / math.Log2(float64(i+2))
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}

var rationaleStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "into": true, "when": true, "only": true,
	"under": true, "over": true, "after": true, "before": true, "than": true,
	"are": true, "was": true, "were": true, "not": true, "but": true,
	"use": true, "using": true, "due": true, "all": true, "via": true,
	"forbids": false,
}

func computeRationaleCoverage(phrases []string, packText string) float64 {
	if len(phrases) == 0 {
		return 1.0
	}
	if strings.TrimSpace(packText) == "" {
		return 0.0
	}
	lowerPack := strings.ToLower(packText)
	packTokens := toStringSet(bm25.Tokenize(packText))
	// Also split raw alphanumeric words to catch tokens like "5s", "72h", "15m", "18%".
	for _, f := range splitRationaleUnits(lowerPack) {
		packTokens[f] = true
	}

	total := 0.0
	for _, phrase := range phrases {
		pLower := strings.ToLower(strings.TrimSpace(phrase))
		if pLower == "" {
			continue
		}
		if strings.Contains(lowerPack, pLower) {
			total += 1.0
			continue
		}
		reqTokens := extractRationaleTerms(pLower)
		if len(reqTokens) == 0 {
			continue
		}
		matched := 0
		for _, tok := range reqTokens {
			if rationaleTokenMatches(tok, lowerPack, packTokens) {
				matched++
			}
		}
		total += float64(matched) / float64(len(reqTokens))
	}
	return total / float64(len(phrases))
}

func extractRationaleTerms(s string) []string {
	var raw []string
	seen := make(map[string]bool)
	for _, tok := range bm25.Tokenize(s) {
		if len(tok) < 2 || rationaleStopwords[tok] || seen[tok] {
			continue
		}
		seen[tok] = true
		raw = append(raw, tok)
	}
	for _, tok := range splitRationaleUnits(s) {
		if len(tok) < 2 || rationaleStopwords[tok] || seen[tok] {
			continue
		}
		seen[tok] = true
		raw = append(raw, tok)
	}
	return raw
}

func splitRationaleUnits(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '='
	})
}

func rationaleTokenMatches(tok, lowerPack string, packTokens map[string]bool) bool {
	if packTokens[tok] || strings.Contains(lowerPack, tok) {
		return true
	}
	// Handle simple unit abbreviations: 72h <-> 72 hour, 30s <-> 30 second, 15m <-> 15 minute.
	switch {
	case strings.HasSuffix(tok, "h") && len(tok) > 1 && isAllDigits(tok[:len(tok)-1]):
		num := tok[:len(tok)-1]
		return packTokens[num] && (packTokens["hour"] || packTokens["hours"] || packTokens["hr"])
	case strings.HasSuffix(tok, "m") && len(tok) > 1 && isAllDigits(tok[:len(tok)-1]):
		num := tok[:len(tok)-1]
		return packTokens[num] && (packTokens["minute"] || packTokens["minutes"] || packTokens["min"])
	case strings.HasSuffix(tok, "s") && len(tok) > 1 && isAllDigits(tok[:len(tok)-1]):
		num := tok[:len(tok)-1]
		return packTokens[num] && (packTokens["second"] || packTokens["seconds"] || packTokens["sec"])
	}
	// Handle simple stem prefix for common verbs/nouns (>= 5 chars).
	if len(tok) >= 5 {
		stem := tok[:len(tok)-1]
		if strings.HasSuffix(tok, "s") || strings.HasSuffix(tok, "d") {
			if strings.Contains(lowerPack, stem) {
				return true
			}
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func aggregateMetrics(cases []CaseScore) ArmMetrics {
	m := ArmMetrics{CasesRun: len(cases)}
	if len(cases) == 0 {
		return m
	}

	var (
		r5, mrr, ndcg           avgAcc
		seedF1, packRec, ratCov avgAcc
		tempLeak, supSupp       avgAcc
		abstRec, falseAbst, hom avgAcc
		latencies               = make([]float64, 0, len(cases))
		totalTokens             int
	)

	for _, cs := range cases {
		r5.addPtr(cs.RecallAt5)
		mrr.addPtr(cs.MRRAt10)
		ndcg.addPtr(cs.NDCGAt10)
		seedF1.addPtr(cs.SeedSymbolF1)
		packRec.addPtr(cs.GraphPackRecall)
		ratCov.addPtr(cs.RationaleCoverage)
		tempLeak.addPtr(cs.TemporalLeakage)
		supSupp.addPtr(cs.SupersededSuppressed)
		abstRec.addPtr(cs.AbstentionHit)
		falseAbst.addPtr(cs.FalseAbstain)
		hom.addPtr(cs.HomonymContaminated)
		latencies = append(latencies, cs.LatencyMs)
		totalTokens += cs.PackTokens
	}

	m.RecallAt5 = round4(r5.mean())
	m.MRRAt10 = round4(mrr.mean())
	m.NDCGAt10 = round4(ndcg.mean())
	m.SeedSymbolF1 = round4(seedF1.mean())
	m.GraphPackRecall = round4(packRec.mean())
	m.RationaleCoverage = round4(ratCov.mean())
	m.TemporalLeakageRate = round4(tempLeak.mean())
	m.SupersededSuppressionRate = round4(supSupp.mean())
	m.AbstentionRecall = round4(abstRec.mean())
	m.FalseAbstainRate = round4(falseAbst.mean())
	m.HomonymContamination = round4(hom.mean())
	m.LatencyP50Ms = round4(percentile(latencies, 0.50))
	m.LatencyP95Ms = round4(percentile(latencies, 0.95))
	m.AvgPackTokens = round2(float64(totalTokens) / float64(len(cases)))
	return m
}

type avgAcc struct {
	sum   float64
	count int
}

func (a *avgAcc) addPtr(p *float64) {
	if p != nil {
		a.sum += *p
		a.count++
	}
}

func (a avgAcc) mean() float64 {
	if a.count == 0 {
		return 0
	}
	return a.sum / float64(a.count)
}

func normalizeSymbolList(ws *BuiltWorkspace, syms []string) []string {
	seen := make(map[string]bool, len(syms))
	var out []string
	for _, s := range syms {
		norm := s
		if ws != nil {
			if dsName, ok := ws.CanonicalToDataset[s]; ok {
				norm = dsName
			}
		}
		norm = strings.TrimSpace(norm)
		if norm != "" && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func computeSetF1(got, want []string) float64 {
	if len(want) == 0 && len(got) == 0 {
		return 1.0
	}
	if len(got) == 0 || len(want) == 0 {
		return 0.0
	}
	wantSet := toStringSet(want)
	gotSet := toStringSet(got)
	tp := 0
	for g := range gotSet {
		if wantSet[g] {
			tp++
		}
	}
	if tp == 0 {
		return 0.0
	}
	prec := float64(tp) / float64(len(gotSet))
	rec := float64(tp) / float64(len(wantSet))
	return (2.0 * prec * rec) / (prec + rec)
}

func computeSetRecall(got, want []string) float64 {
	if len(want) == 0 {
		return 1.0
	}
	if len(got) == 0 {
		return 0.0
	}
	gotSet := toStringSet(got)
	hits := 0
	for _, w := range want {
		if gotSet[w] {
			hits++
		}
	}
	return float64(hits) / float64(len(want))
}

func hasSupersededInExclude(excl []string, meta map[string]ManifestArtifact) bool {
	for _, id := range excl {
		if isSupersededArtifact(id, meta) {
			return true
		}
	}
	return false
}

func isSupersededArtifact(id string, meta map[string]ManifestArtifact) bool {
	a, ok := meta[id]
	return ok && a.SupersededBy != nil && *a.SupersededBy != ""
}

func sliceTopK(items []string, k int) []string {
	if k <= 0 || len(items) <= k {
		return items
	}
	return items[:k]
}

func toStringSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, item := range items {
		if item != "" {
			m[item] = true
		}
	}
	return m
}

func percentile(vals []float64, q float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func floatPtr(v float64) *float64 {
	return &v
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
