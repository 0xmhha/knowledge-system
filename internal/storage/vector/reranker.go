package vector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

// DefaultHTTPRerankerTimeout is the per-request timeout used by HTTPReranker
// when no explicit Timeout is configured.
const DefaultHTTPRerankerTimeout = 10 * time.Second

// RerankCandidate represents a retrieved candidate passed into a Reranker.
type RerankCandidate struct {
	ID           string
	Title        string
	Body         string
	BaseScore    float64
	SourceKind   string
	NegatedTerms []string
}

// Reranker reorders and rescores a candidate slice against a query.
type Reranker interface {
	Name() string
	Rerank(ctx context.Context, query string, candidates []RerankCandidate, topK int) ([]RerankCandidate, error)
}

// NoopReranker is a pass-through Reranker that preserves candidate order and scores.
type NoopReranker struct{}

var _ Reranker = (*NoopReranker)(nil)

// NewNoopReranker constructs a NoopReranker.
func NewNoopReranker() *NoopReranker { return &NoopReranker{} }

// Name returns "noop".
func (*NoopReranker) Name() string { return "noop" }

// Rerank returns a copy of candidates unchanged (optionally capped to topK when topK > 0).
func (*NoopReranker) Rerank(ctx context.Context, _ string, candidates []RerankCandidate, topK int) ([]RerankCandidate, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	n := len(candidates)
	if topK > 0 && topK < n {
		n = topK
	}
	out := make([]RerankCandidate, n)
	copy(out, candidates[:n])
	return out, nil
}

// CrossFeatureReranker is a deterministic zero-dependency reranker combining
// bm25.Tokenize query-token coverage (with 2.0x title boost), exact identifier
// matching, rationale/constraint alignment for "why"/constraint queries, and
// negated-term homonym penalties, blended as 0.72*BaseScore + 0.28*crossFeature.
type CrossFeatureReranker struct{}

var _ Reranker = (*CrossFeatureReranker)(nil)

// NewCrossFeatureReranker constructs a CrossFeatureReranker.
func NewCrossFeatureReranker() *CrossFeatureReranker { return &CrossFeatureReranker{} }

// Name returns "cross-feature".
func (*CrossFeatureReranker) Name() string { return "cross-feature" }

// Rerank rescores and reorders candidates deterministically using cross-features.
func (*CrossFeatureReranker) Rerank(ctx context.Context, query string, candidates []RerankCandidate, topK int) ([]RerankCandidate, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	rawAllTokens := bm25.Tokenize(query)
	rawTokenCounts := make(map[string]int, len(rawAllTokens))
	for _, t := range rawAllTokens {
		rawTokenCounts[t]++
	}
	rawQTokens := dedupNonEmptyStrings(rawAllTokens)
	fallbackNegTerms := extractNegatedCueTerms(query)
	qIdents := extractRerankIdentifiers(query)
	isRationaleQ := isRationaleIntentQuery(query)

	type negPlan struct {
		matcher  compiledTermMatcher
		posTerms []string
		qTokens  []string
	}
	planCache := make(map[string]negPlan)
	getPlan := func(negTerms []string) negPlan {
		key := strings.Join(negTerms, "\x00")
		if p, ok := planCache[key]; ok {
			return p
		}
		// Exclude shared homonym headwords that appear in both the positive query
		// and the negated clause (e.g., "OAuth token ... not fencing token" keeps
		// only "fencing" in distinctNegTerms, never penalizing "token").
		negCounts := make(map[string]int, len(negTerms))
		for _, nt := range negTerms {
			for _, tok := range bm25.Tokenize(nt) {
				negCounts[tok]++
			}
		}
		distinctNeg := make([]string, 0, len(negTerms))
		for _, nt := range negTerms {
			toks := bm25.Tokenize(nt)
			if len(toks) == 0 {
				continue
			}
			sharedHeadword := true
			for _, tok := range toks {
				if rawTokenCounts[tok] <= negCounts[tok] {
					sharedHeadword = false
					break
				}
			}
			if !sharedHeadword {
				distinctNeg = append(distinctNeg, nt)
			}
		}
		matcher := newTermMatcher(distinctNeg)
		posTerms := derivePositiveTerms(query, distinctNeg)
		qTokens := filterTokensExcluding(rawQTokens, matcher.tokens)
		p := negPlan{
			matcher:  matcher,
			posTerms: posTerms,
			qTokens:  qTokens,
		}
		planCache[key] = p
		return p
	}

	type scored struct {
		cand  RerankCandidate
		index int
	}
	ranked := make([]scored, len(candidates))
	for i, c := range candidates {
		negTerms := c.NegatedTerms
		if len(negTerms) == 0 {
			negTerms = fallbackNegTerms
		}
		var plan negPlan
		qTokens := rawQTokens
		if len(negTerms) > 0 {
			plan = getPlan(negTerms)
			if len(plan.qTokens) > 0 {
				qTokens = plan.qTokens
			}
		}

		cf := computeCrossFeatureScore(c, qTokens, qIdents, isRationaleQ)
		updated := c
		updated.BaseScore = 0.78*c.BaseScore + 0.22*cf
		if len(negTerms) > 0 && !plan.matcher.empty() {
			updated.BaseScore = applyRerankNegationPenalty(updated.BaseScore, c, plan.matcher, plan.posTerms)
		}
		ranked[i] = scored{cand: updated, index: i}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].cand.BaseScore != ranked[j].cand.BaseScore {
			return ranked[i].cand.BaseScore > ranked[j].cand.BaseScore
		}
		return ranked[i].index < ranked[j].index
	})

	n := len(ranked)
	if topK > 0 && topK < n {
		n = topK
	}
	out := make([]RerankCandidate, n)
	for i := 0; i < n; i++ {
		out[i] = ranked[i].cand
	}
	return out, nil
}

func filterTokensExcluding(tokens []string, exclude map[string]struct{}) []string {
	if len(tokens) == 0 || len(exclude) == 0 {
		return tokens
	}
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if _, drop := exclude[tok]; drop {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func applyRerankNegationPenalty(score float64, c RerankCandidate, negMatcher compiledTermMatcher, posTerms []string) float64 {
	candText := strings.TrimSpace(c.Title + "\n" + c.Body)
	if candText == "" {
		return score
	}
	candLower := strings.ToLower(candText)
	candTokSet := tokenSet(bm25.Tokenize(candText))
	if !negMatcher.matches(candLower, candTokSet) {
		return score
	}
	posMatched := 0
	for _, pt := range posTerms {
		if _, ok := candTokSet[pt]; ok {
			posMatched++
		}
	}
	// When a candidate matches negated-exclusive homonym qualifiers and has zero
	// positive domain coverage, apply a crisp 0.45x penalty; otherwise keep a
	// gentler 0.85x demotion so mixed contrast docs aren't crushed.
	if posMatched == 0 {
		return score * 0.45
	}
	return score * 0.85
}

func extractNegatedCueTerms(query string) []string {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	addClause := func(clause string) {
		for _, tok := range bm25.Tokenize(clause) {
			if tok == "" || rerankNegationStopwords[tok] {
				continue
			}
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}

	// 1. Post-positional negation markers (Korean / Japanese).
	postMarkers := []struct {
		text string
		isKO bool
		isJA bool
	}{
		{text: "제외하고", isKO: true},
		{text: "제외한", isKO: true},
		{text: "제외", isKO: true},
		{text: "말고", isKO: true},
		{text: "아님", isKO: true},
		{text: "아니라", isKO: true},
		{text: "ではなくて", isJA: true},
		{text: "ではなく", isJA: true},
		{text: "ではない", isJA: true},
		{text: "以外", isJA: true},
	}
	for i := 0; i < len(query); {
		matched := false
		for _, pm := range postMarkers {
			if !strings.HasPrefix(query[i:], pm.text) {
				continue
			}
			mEnd := i + len(pm.text)
			if i == 0 {
				continue
			}
			if pm.isKO && mEnd < len(query) {
				if nr, _ := utf8.DecodeRuneInString(query[mEnd:]); unicode.Is(unicode.Hangul, nr) {
					continue
				}
			}
			if pm.isJA && mEnd < len(query) && pm.text == "以外" {
				if nr, _ := utf8.DecodeRuneInString(query[mEnd:]); unicode.Is(unicode.Han, nr) {
					continue
				}
			}
			clause := extractPreMarkerClause(query[:i])
			addClause(clause)
			i = mEnd
			matched = true
			break
		}
		if !matched {
			_, size := utf8.DecodeRuneInString(query[i:])
			if size <= 0 {
				break
			}
			i += size
		}
	}

	// 2. Pre-positional negation markers (English / Chinese).
	lower := strings.ToLower(query)
	preMarkers := []struct {
		text    string
		isASCII bool
		isNot   bool
	}{
		{text: "instead of ", isASCII: true},
		{text: "rather than ", isASCII: true},
		{text: "excluding ", isASCII: true},
		{text: "without ", isASCII: true},
		{text: "except ", isASCII: true},
		{text: "not ", isASCII: true, isNot: true},
		{text: "不是"},
		{text: "而非"},
		{text: "除了"},
	}
	for i := 0; i < len(lower); {
		matched := false
		for _, pm := range preMarkers {
			if !strings.HasPrefix(lower[i:], pm.text) {
				continue
			}
			if pm.isASCII && i > 0 && isASCIIAlphaNumOrUnderscore(lower[i-1]) {
				continue
			}
			mEnd := i + len(pm.text)
			if pm.isNot && !isNegationNotContext(lower[:i], lower[mEnd:]) {
				continue
			}
			clause := extractPostMarkerClause(query[mEnd:])
			addClause(clause)
			i = mEnd
			matched = true
			break
		}
		if !matched {
			_, size := utf8.DecodeRuneInString(lower[i:])
			if size <= 0 {
				break
			}
			i += size
		}
	}

	return out
}

func extractPreMarkerClause(before string) string {
	start := 0
	for idx := len(before) - 1; idx >= 0; idx-- {
		c := before[idx]
		if c == ',' || c == ';' || c == '.' || c == '?' || c == '!' || c == '(' || c == '[' || c == ':' {
			start = idx + 1
			break
		}
	}
	sub := strings.TrimSpace(before[start:])
	fields := strings.Fields(sub)
	if len(fields) > 2 {
		// Without an explicit clause delimiter, keep only the immediate noun
		// preceding the post-positional marker (e.g. "JWT 검증 OAuth 말고").
		if start == 0 {
			return fields[len(fields)-1]
		}
		return strings.Join(fields[len(fields)-2:], " ")
	}
	return sub
}

func extractPostMarkerClause(after string) string {
	end := len(after)
	for i, r := range after {
		if r == ',' || r == ';' || r == '.' || r == '?' || r == '!' || r == ')' || r == ']' || r == ':' {
			end = i
			break
		}
	}
	clause := after[:end]
	clauseLower := strings.ToLower(clause)
	for _, stopSep := range []string{
		" and ", " but ", " only ", " use ", " using ",
		" for ", " in ", " on ", " with ", " when ", " where ", " why ", " how ",
	} {
		if idx := strings.Index(clauseLower, stopSep); idx >= 0 && idx < end {
			end = idx
		}
	}
	return strings.TrimSpace(after[:end])
}

func isASCIIAlphaNumOrUnderscore(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isNegationNotContext(beforeLower, afterLower string) bool {
	trimmedBefore := strings.TrimSpace(beforeLower)
	if trimmedBefore != "" {
		fields := strings.Fields(trimmedBefore)
		last := strings.Trim(fields[len(fields)-1], ".,;:!?()[]{}\"'`")
		switch last {
		case "do", "does", "did", "must", "should", "would", "could", "can",
			"will", "is", "are", "was", "were", "has", "have", "had", "may", "might", "why":
			return false
		}
	}
	trimmedAfter := strings.TrimSpace(afterLower)
	for _, auxAfter := range []string{"be ", "been ", "being "} {
		if strings.HasPrefix(trimmedAfter, auxAfter) {
			return false
		}
	}
	return true
}

var rerankNegationStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "are": true, "was": true, "were": true,
	"not": true, "without": true, "except": true, "excluding": true,
	"instead": true, "rather": true, "than": true, "only": true,
	"into": true, "about": true, "use": true, "using": true,
	"말고": true, "아님": true, "제외": true, "제외하고": true, "제외한": true, "아니라": true,
	"ではなく": true, "ではなくて": true, "ではない": true, "以外": true,
	"不是": true, "而非": true, "除了": true,
}

func computeCrossFeatureScore(c RerankCandidate, qTokens, qIdents []string, isRationaleQ bool) float64 {
	var covScore float64
	if len(qTokens) > 0 {
		titleSet := tokenSet(bm25.Tokenize(c.Title))
		bodySet := tokenSet(bm25.Tokenize(c.Body))
		var titleHits, bodyHits int
		for _, qt := range qTokens {
			if _, ok := titleSet[qt]; ok {
				titleHits++
			}
			if _, ok := bodySet[qt]; ok {
				bodyHits++
			}
		}
		titleCov := float64(titleHits) / float64(len(qTokens))
		bodyCov := float64(bodyHits) / float64(len(qTokens))
		// Title coverage carries 2.0x weight relative to body coverage, normalized to [0, 1].
		covScore = (2.0*titleCov + bodyCov) / 3.0
	}

	var identScore float64
	if len(qIdents) > 0 {
		combined := c.Title + "\n" + c.Body
		combinedLower := strings.ToLower(combined)
		var matched float64
		for _, id := range qIdents {
			if strings.Contains(combined, id) {
				matched += 1.0
			} else if strings.Contains(combinedLower, strings.ToLower(id)) {
				matched += 0.7
			}
		}
		identScore = matched / float64(len(qIdents))
	}

	var rationaleScore float64
	if isRationaleQ && isRationaleSourceKind(c.SourceKind) {
		rationaleScore = 1.0
	}

	switch {
	case isRationaleQ && len(qIdents) > 0:
		return 0.55*covScore + 0.20*identScore + 0.25*rationaleScore
	case isRationaleQ:
		return 0.70*covScore + 0.30*rationaleScore
	case len(qIdents) > 0:
		return 0.75*covScore + 0.25*identScore
	default:
		return covScore
	}
}

func tokenSet(tokens []string) map[string]struct{} {
	if len(tokens) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		s[t] = struct{}{}
	}
	return s
}

func extractRerankIdentifiers(query string) []string {
	fields := strings.Fields(query)
	if len(fields) == 0 {
		return nil
	}
	var idents []string
	seen := make(map[string]struct{})
	for _, raw := range fields {
		tok := strings.Trim(raw, ".,;:!?()[]{}\"'`")
		if len(tok) < 3 {
			continue
		}
		hasUpperOrSep := false
		allASCIIIdent := true
		for _, r := range tok {
			if r > unicode.MaxASCII {
				allASCIIIdent = false
				break
			}
			if unicode.IsUpper(r) || r == '_' || r == '.' || r == ':' {
				hasUpperOrSep = true
			} else if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
				allASCIIIdent = false
				break
			}
		}
		if !allASCIIIdent || !hasUpperOrSep {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		idents = append(idents, tok)
	}
	return idents
}

func isRationaleIntentQuery(query string) bool {
	low := strings.ToLower(query)
	for _, kw := range []string{
		"why", "rationale", "constraint", "invariant", "policy", "adr",
		"제약", "이유", "의도", "불변",
		"理由", "制約", "なぜ", "経緯",
		"为什么", "为何", "约束", "原因",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// ValidateEndpointURL validates that rawURL uses http or https and targets a
// loopback host unless allowRemote is true or CKV_ALLOW_REMOTE_ENDPOINT=1.
func ValidateEndpointURL(rawURL string, allowRemote bool) error {
	return httpguard.ValidateEndpointURL(rawURL, allowRemote)
}

// HTTPRerankerOptions configures HTTPReranker.
type HTTPRerankerOptions struct {
	Endpoint    string
	Model       string
	APIKey      string
	Timeout     time.Duration
	HTTPClient  *http.Client
	AllowRemote bool
}

// HTTPReranker implements Reranker over a standard POST /v1/rerank HTTP API
// compatible with llama-server --reranking, vLLM, TEI, Cohere, and Jina servers.
type HTTPReranker struct {
	endpoint    string
	model       string
	apiKey      string
	timeout     time.Duration
	client      *http.Client
	allowRemote bool
}

var _ Reranker = (*HTTPReranker)(nil)

// NewHTTPReranker constructs a POST /v1/rerank HTTP reranker client.
func NewHTTPReranker(opts HTTPRerankerOptions) *HTTPReranker {
	ep := strings.TrimSpace(opts.Endpoint)
	if ep == "" {
		ep = strings.TrimSpace(os.Getenv("CKS_RERANK_ENDPOINT"))
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultHTTPRerankerTimeout
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("http reranker: stopped after 10 redirects")
				}
				return ValidateEndpointURL(req.URL.String(), opts.AllowRemote)
			},
		}
	}
	return &HTTPReranker{
		endpoint:    ep,
		model:       strings.TrimSpace(opts.Model),
		apiKey:      strings.TrimSpace(opts.APIKey),
		timeout:     timeout,
		client:      client,
		allowRemote: opts.AllowRemote,
	}
}

// Name returns the HTTP reranker identifier.
func (r *HTTPReranker) Name() string {
	if r.model != "" {
		return "http:" + r.model
	}
	return "http"
}

type httpRerankRequest struct {
	Model     string   `json:"model,omitempty"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	TopN      int      `json:"top_n"`
}

type httpRerankResultItem struct {
	Index          int      `json:"index"`
	RelevanceScore *float64 `json:"relevance_score,omitempty"`
	Score          *float64 `json:"score,omitempty"`
}

type httpRerankEnvelope struct {
	Results []httpRerankResultItem `json:"results"`
}

// Rerank sends a POST /v1/rerank request and returns candidates ordered by
// server relevance_score descending.
func (r *HTTPReranker) Rerank(ctx context.Context, query string, candidates []RerankCandidate, topK int) ([]RerankCandidate, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if r.endpoint == "" {
		return nil, errors.New("http reranker: empty endpoint")
	}
	if err := ValidateEndpointURL(r.endpoint, r.allowRemote); err != nil {
		return nil, fmt.Errorf("http reranker: invalid endpoint: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	topN := topK
	if topN <= 0 || topN > len(candidates) {
		topN = len(candidates)
	}

	docs := make([]string, len(candidates))
	for i, c := range candidates {
		doc := strings.TrimSpace(c.Title + "\n" + c.Body)
		if doc == "" {
			doc = c.ID
		}
		docs[i] = doc
	}

	payload, err := json.Marshal(httpRerankRequest{
		Model:     r.model,
		Query:     query,
		Documents: docs,
		TopN:      topN,
	})
	if err != nil {
		return nil, fmt.Errorf("http reranker marshal request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	targetURL := resolveRerankURL(r.endpoint)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("http reranker build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http reranker request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("http reranker read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return nil, fmt.Errorf("http reranker status %d: %s", resp.StatusCode, msg)
	}

	items, err := parseHTTPRerankItems(body)
	if err != nil {
		return nil, err
	}

	type scored struct {
		cand  RerankCandidate
		order int
	}
	seen := make(map[int]bool, len(items))
	ranked := make([]scored, 0, len(items))
	for pos, item := range items {
		if item.Index < 0 || item.Index >= len(candidates) || seen[item.Index] {
			continue
		}
		seen[item.Index] = true
		cand := candidates[item.Index]
		switch {
		case item.RelevanceScore != nil:
			cand.BaseScore = *item.RelevanceScore
		case item.Score != nil:
			cand.BaseScore = *item.Score
		}
		ranked = append(ranked, scored{cand: cand, order: pos})
	}
	if len(ranked) == 0 {
		return nil, errors.New("http reranker: empty valid results")
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].cand.BaseScore != ranked[j].cand.BaseScore {
			return ranked[i].cand.BaseScore > ranked[j].cand.BaseScore
		}
		return ranked[i].order < ranked[j].order
	})

	if len(ranked) > topN {
		ranked = ranked[:topN]
	}
	out := make([]RerankCandidate, len(ranked))
	for i, s := range ranked {
		out[i] = s.cand
	}
	return out, nil
}

func resolveRerankURL(endpoint string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if strings.HasSuffix(trimmed, "/v1/rerank") || strings.HasSuffix(trimmed, "/rerank") {
		return trimmed
	}
	return trimmed + "/v1/rerank"
}

func parseHTTPRerankItems(body []byte) ([]httpRerankResultItem, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("http reranker: empty response body")
	}
	if trimmed[0] == '[' {
		var items []httpRerankResultItem
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("http reranker decode array response: %w", err)
		}
		return items, nil
	}
	var env httpRerankEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("http reranker decode response: %w", err)
	}
	return env.Results, nil
}
