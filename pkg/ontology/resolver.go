package ontology

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const defaultResolverLoadLimit = 100000

// MatchedTerm records a single term hit produced during query expansion.
type MatchedTerm struct {
	TermID    string  `json:"term_id"`
	ConceptID string  `json:"concept_id"`
	Lang      string  `json:"lang"`
	Value     string  `json:"value"`
	Preferred bool    `json:"preferred"`
	MatchKind string  `json:"match_kind"` // "exact" | "phrase" | "token"
	Score     float64 `json:"score"`
}

// Expansion holds the concepts, verified assertions, and anchored code symbols
// resolved from a multilingual query.
type Expansion struct {
	Query              string                  `json:"query"`
	NormalizedQuery    string                  `json:"normalized_query"`
	MatchedTerms       []MatchedTerm           `json:"matched_terms"`
	Concepts           []spi.OntologyConcept   `json:"concepts"`
	AnchoredSymbolIDs  []string                `json:"anchored_symbol_ids"`
	VerifiedAssertions []spi.OntologyAssertion `json:"verified_assertions"`
	Duration           time.Duration           `json:"duration"`
}

type indexedTerm struct {
	term    spi.OntologyTerm
	norm    string
	compact string
	tokens  []string
	runeLen int
}

// Resolver performs fast, thread-safe in-memory multilingual term lookup and
// verified-assertion expansion backed by an spi.OntologyStore.
type Resolver struct {
	store spi.OntologyStore

	mu                  sync.RWMutex
	loaded              bool
	concepts            map[string]spi.OntologyConcept
	terms               []indexedTerm
	assertionsByConcept map[string][]spi.OntologyAssertion
}

// NewResolver constructs a Resolver backed by store. Call Refresh() to warm the
// in-memory term index ahead of queries, or rely on lazy initialization in Expand.
func NewResolver(store spi.OntologyStore) *Resolver {
	return &Resolver{
		store:               store,
		concepts:            make(map[string]spi.OntologyConcept),
		assertionsByConcept: make(map[string][]spi.OntologyAssertion),
	}
}

// Refresh reloads all ontology concepts, multilingual terms, and verified
// assertions from the backing store into the in-memory normalized term index.
func (r *Resolver) Refresh() error {
	if r == nil || r.store == nil {
		return errors.New("ontology.Resolver.Refresh: ontology store is required")
	}

	conceptList, err := r.store.ListConcepts("", defaultResolverLoadLimit)
	if err != nil {
		return err
	}
	termList, err := r.store.ListAllTerms()
	if err != nil {
		return err
	}
	verifiedList, err := r.store.ListAssertions(string(StatusVerified), defaultResolverLoadLimit)
	if err != nil {
		return err
	}

	concepts := make(map[string]spi.OntologyConcept, len(conceptList))
	for _, c := range conceptList {
		concepts[c.ConceptID] = c
	}

	indexed := make([]indexedTerm, 0, len(termList))
	for _, t := range termList {
		norm := normalizeQuery(t.Value)
		if norm == "" {
			continue
		}
		indexed = append(indexed, indexedTerm{
			term:    t,
			norm:    norm,
			compact: strings.ReplaceAll(norm, " ", ""),
			tokens:  strings.Fields(norm),
			runeLen: utf8.RuneCountInString(norm),
		})
	}

	byConcept := make(map[string][]spi.OntologyAssertion)
	for _, a := range verifiedList {
		// Defense-in-depth quarantine: only verified assertions may enter active expansion.
		if !strings.EqualFold(strings.TrimSpace(a.Status), string(StatusVerified)) {
			continue
		}
		byConcept[a.ConceptID] = append(byConcept[a.ConceptID], a)
	}
	for cid, list := range byConcept {
		sort.Slice(list, func(i, j int) bool {
			pi, pj := predicateRank(list[i].Predicate), predicateRank(list[j].Predicate)
			if pi != pj {
				return pi < pj
			}
			if list[i].Confidence != list[j].Confidence {
				return list[i].Confidence > list[j].Confidence
			}
			return list[i].AssertionID < list[j].AssertionID
		})
		byConcept[cid] = list
	}

	r.mu.Lock()
	r.concepts = concepts
	r.terms = indexed
	r.assertionsByConcept = byConcept
	r.loaded = true
	r.mu.Unlock()
	return nil
}

// Expand normalizes query (NFKC + lowercase), matches multilingual terms
// across Korean/English/Japanese/Chinese without requiring whitespace
// boundaries, and expands matched concepts solely through verified assertions.
func (r *Resolver) Expand(ctx context.Context, query string) (Expansion, error) {
	if r == nil || r.store == nil {
		return Expansion{}, errors.New("ontology.Resolver.Expand: ontology store is required")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Expansion{}, err
		}
	}

	start := time.Now()
	if err := r.ensureLoaded(); err != nil {
		return Expansion{}, err
	}

	normQ := normalizeQuery(query)
	out := Expansion{
		Query:           query,
		NormalizedQuery: normQ,
	}
	if normQ == "" {
		out.Duration = time.Since(start)
		return out, nil
	}

	qTokens := strings.Fields(normQ)
	qCompact := strings.ReplaceAll(normQ, " ", "")
	qRuneLen := utf8.RuneCountInString(normQ)

	r.mu.RLock()
	matchedTerms := make([]MatchedTerm, 0, 8)
	conceptScores := make(map[string]float64)

	for _, it := range r.terms {
		kind, score := scoreTermMatch(it, normQ, qCompact, qTokens, qRuneLen)
		if score <= 0 {
			continue
		}
		if it.term.Preferred {
			score += 0.02
		}
		matchedTerms = append(matchedTerms, MatchedTerm{
			TermID:    it.term.TermID,
			ConceptID: it.term.ConceptID,
			Lang:      it.term.Lang,
			Value:     it.term.Value,
			Preferred: it.term.Preferred,
			MatchKind: kind,
			Score:     score,
		})
		if score > conceptScores[it.term.ConceptID] {
			conceptScores[it.term.ConceptID] = score
		}
	}

	if len(conceptScores) == 0 {
		r.mu.RUnlock()
		out.Duration = time.Since(start)
		return out, nil
	}

	sort.Slice(matchedTerms, func(i, j int) bool {
		if matchedTerms[i].Score != matchedTerms[j].Score {
			return matchedTerms[i].Score > matchedTerms[j].Score
		}
		if matchedTerms[i].Preferred != matchedTerms[j].Preferred {
			return matchedTerms[i].Preferred
		}
		return matchedTerms[i].TermID < matchedTerms[j].TermID
	})

	conceptIDs := make([]string, 0, len(conceptScores))
	for cid := range conceptScores {
		conceptIDs = append(conceptIDs, cid)
	}
	sort.Slice(conceptIDs, func(i, j int) bool {
		si, sj := conceptScores[conceptIDs[i]], conceptScores[conceptIDs[j]]
		if si != sj {
			return si > sj
		}
		return conceptIDs[i] < conceptIDs[j]
	})

	concepts := make([]spi.OntologyConcept, 0, len(conceptIDs))
	type scoredAssertion struct {
		assertion    spi.OntologyAssertion
		conceptScore float64
	}
	var scoredAssertions []scoredAssertion

	for _, cid := range conceptIDs {
		if c, ok := r.concepts[cid]; ok {
			concepts = append(concepts, c)
		}
		cScore := conceptScores[cid]
		for _, a := range r.assertionsByConcept[cid] {
			if !strings.EqualFold(strings.TrimSpace(a.Status), string(StatusVerified)) {
				continue
			}
			scoredAssertions = append(scoredAssertions, scoredAssertion{
				assertion:    a,
				conceptScore: cScore,
			})
		}
	}
	r.mu.RUnlock()

	sort.Slice(scoredAssertions, func(i, j int) bool {
		if scoredAssertions[i].conceptScore != scoredAssertions[j].conceptScore {
			return scoredAssertions[i].conceptScore > scoredAssertions[j].conceptScore
		}
		pi := predicateRank(scoredAssertions[i].assertion.Predicate)
		pj := predicateRank(scoredAssertions[j].assertion.Predicate)
		if pi != pj {
			return pi < pj
		}
		if scoredAssertions[i].assertion.Confidence != scoredAssertions[j].assertion.Confidence {
			return scoredAssertions[i].assertion.Confidence > scoredAssertions[j].assertion.Confidence
		}
		return scoredAssertions[i].assertion.AssertionID < scoredAssertions[j].assertion.AssertionID
	})

	verifiedAssertions := make([]spi.OntologyAssertion, 0, len(scoredAssertions))
	seenAssertions := make(map[string]struct{}, len(scoredAssertions))
	anchoredSymbols := make([]string, 0, len(scoredAssertions))
	seenSymbols := make(map[string]struct{}, len(scoredAssertions))

	for _, sa := range scoredAssertions {
		a := sa.assertion
		if _, dup := seenAssertions[a.AssertionID]; !dup {
			seenAssertions[a.AssertionID] = struct{}{}
			verifiedAssertions = append(verifiedAssertions, a)
		}
		symID := resolveAnchoredSymbolID(a)
		if symID == "" {
			continue
		}
		if _, dup := seenSymbols[symID]; !dup {
			seenSymbols[symID] = struct{}{}
			anchoredSymbols = append(anchoredSymbols, symID)
		}
	}

	out.MatchedTerms = matchedTerms
	out.Concepts = concepts
	out.VerifiedAssertions = verifiedAssertions
	out.AnchoredSymbolIDs = anchoredSymbols
	out.Duration = time.Since(start)
	return out, nil
}

func (r *Resolver) ensureLoaded() error {
	r.mu.RLock()
	loaded := r.loaded
	r.mu.RUnlock()
	if loaded {
		return nil
	}
	return r.Refresh()
}

func normalizeQuery(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	normed, _ := sanitizer.Normalize(trimmed)
	return strings.Join(strings.Fields(strings.ToLower(normed)), " ")
}

func scoreTermMatch(it indexedTerm, normQ, qCompact string, qTokens []string, qRuneLen int) (string, float64) {
	if it.norm == normQ {
		return "exact", 1.0
	}
	if it.runeLen >= 2 && strings.Contains(normQ, it.norm) {
		bonus := minFloat(0.08, float64(it.runeLen)*0.004)
		return "phrase", 0.90 + bonus
	}
	if qRuneLen >= 2 && strings.Contains(it.norm, normQ) {
		coverage := float64(qRuneLen) / float64(maxInt(1, it.runeLen))
		return "phrase", 0.72 + 0.12*coverage
	}
	if len(it.tokens) > 1 && it.compact != "" && utf8.RuneCountInString(it.compact) >= 2 && strings.Contains(qCompact, it.compact) {
		bonus := minFloat(0.07, float64(it.runeLen)*0.004)
		return "phrase", 0.86 + bonus
	}
	if len(it.tokens) >= 2 {
		matched := 0
		for _, tok := range it.tokens {
			if tokenAppearsInQuery(tok, normQ, qTokens) {
				matched++
			}
		}
		if matched == len(it.tokens) {
			bonus := minFloat(0.06, float64(it.runeLen)*0.003)
			return "token", 0.82 + bonus
		}
		if matched >= 2 && float64(matched)/float64(len(it.tokens)) >= 0.5 {
			ratio := float64(matched) / float64(len(it.tokens))
			return "token", 0.50 + 0.25*ratio
		}
	}
	return "", 0
}

func tokenAppearsInQuery(tok, normQ string, qTokens []string) bool {
	for _, qt := range qTokens {
		if qt == tok {
			return true
		}
	}
	if utf8.RuneCountInString(tok) >= 2 && strings.Contains(normQ, tok) {
		return true
	}
	return false
}

func resolveAnchoredSymbolID(a spi.OntologyAssertion) string {
	pred, _ := NormalizePredicate(a.Predicate)
	switch pred {
	case PredicateImplementedBy, PredicateConstrains, PredicateCheckedBy, PredicateTestedBy:
		if s := strings.TrimSpace(a.SymbolID); s != "" {
			return s
		}
		return strings.TrimSpace(a.ObjectID)
	default:
		return strings.TrimSpace(a.SymbolID)
	}
}

func predicateRank(raw string) int {
	pred, _ := NormalizePredicate(raw)
	switch pred {
	case PredicateImplementedBy:
		return 0
	case PredicateConstrains:
		return 1
	case PredicateCheckedBy:
		return 2
	case PredicateTestedBy:
		return 3
	case PredicateSupports:
		return 4
	case PredicateAbout:
		return 5
	case PredicateContradicts:
		return 6
	default:
		return 7
	}
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
