// Package stage1 implements the composer pipeline's Stage 1: turn a
// natural-language vibe prompt into a short list of precise keywords that
// the ckg BM25 search (Stage 2) can use to locate exact code.
//
// Strategy (RAG-style iterative retrieval + rerank):
//
//  1. Broad recall via ckv.SemanticSearch — surfaces semantically related
//     code chunks regardless of exact wording.
//  2. Candidate keyword extraction — combine identifiers parsed from the
//     prompt itself with file basenames of the hit citations.
//  3. BM25 rerank via ckg — score each candidate by how strongly it hits
//     real code in the graph backend. Zero-score candidates are dropped.
//  4. Confidence gate — if top-1 BM25 score dominates the candidates,
//     accept; otherwise augment the prompt with the top reranked keywords
//     and loop (bounded by MaxRounds).
//  5. Stage 2 hand-off — only keywords from the prompt itself go to
//     Stage 2 by default; names mined from hits served steps 3 and 4
//     only (see Config.KeepHitKeywords).
//
// The strategy mirrors what coding agents like Cursor do internally: when
// the first search is ambiguous, refine the query with what was learned
// and try again. Multi-round retrieval is bounded so latency is predictable.
//
// All decisions surface on the composer.stage1_extracted footprint event
// so debugging "why was this keyword picked" stays cheap.
package stage1

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/0xmhha/knowledge-system/internal/system/ckgclient"
	"github.com/0xmhha/knowledge-system/internal/system/ckvclient"
	"github.com/0xmhha/knowledge-system/internal/system/debugtrace"
	"github.com/0xmhha/knowledge-system/internal/system/footprint"
	"github.com/0xmhha/knowledge-system/internal/system/vocab"
	"github.com/0xmhha/knowledge-system/pkg/system/contract"
)

// Default tuning values; to be revisited with real-prompt data.
const (
	DefaultInitialK      = 20  // ckv recall breadth per round
	DefaultRerankPerKW   = 5   // ckg BM25 K per keyword
	DefaultMaxRounds     = 2   // initial + 1 refinement
	DefaultMinConfidence = 0.5 // stop iterating above this
	DefaultMaxKeywords   = 8   // final keyword count cap
	DefaultAugmentTopN   = 3   // how many top keywords feed back into the augmented query
)

// Config tunes the extractor's retrieval behavior.
type Config struct {
	// KnowledgeK is the top-K for the knowledge pass — one extra ckv
	// search scoped to knowledge chunk kinds (invariant, convention).
	// Domain rules never outrank 14k code chunks in a generic query
	// (measured: the PR-77 pack carried zero invariants), so they get a
	// kind-scoped retrieval of their own. 0 disables the pass.
	KnowledgeK int

	// InitialK is how many candidates ckv returns per recall round.
	InitialK int
	// RerankPerKW is how many ckg BM25 hits to fetch per candidate keyword.
	RerankPerKW int
	// MaxRounds caps the number of recall-rerank iterations
	// (always >= 1; the first call counts as round 1).
	MaxRounds int
	// MinConfidence is the BM25 concentration threshold below which the
	// extractor augments the prompt and runs another round.
	MinConfidence float64
	// MaxKeywords caps the final Keywords slice length.
	MaxKeywords int
	// AugmentTopN is how many top-reranked keywords to splice into the
	// augmented query for the next round.
	AugmentTopN int
	// KeepHitKeywords forces keywords mined from ckv hits (hit symbols and
	// file basenames) to remain in the Keywords handed to Stage 2 for all
	// prompts. When false (default), hit-mined keywords are dropped ONLY for
	// English-only prompts that already yield >= 2 ASCII identifiers and at
	// least one surviving prompt keyword; prompts containing non-ASCII/CJK
	// text, fewer than 2 ASCII identifiers, or zero surviving prompt keywords
	// automatically preserve hit-mined keywords into Stage 2 so Korean/JA/ZH
	// and sparse prompts retain CKV hit symbols.
	// Hit keywords still feed the recall-round query augmentation and the
	// confidence gate in all cases.
	KeepHitKeywords bool
}

// DefaultConfig returns the baseline tuning.
func DefaultConfig() Config {
	return Config{
		KnowledgeK:    6,
		InitialK:      DefaultInitialK,
		RerankPerKW:   DefaultRerankPerKW,
		MaxRounds:     DefaultMaxRounds,
		MinConfidence: DefaultMinConfidence,
		MaxKeywords:   DefaultMaxKeywords,
		AugmentTopN:   DefaultAugmentTopN,
	}
}

// Stage1Output captures the result of one Extract call. The composer
// pipeline's Stage 2 consumes Keywords; everything else is provenance and
// observability data for debugging and evaluation.
type Stage1Output struct {
	// Keywords are the final, BM25-validated terms Stage 2 should send to
	// ckg. Order is from highest BM25 score (most precise) to lowest.
	Keywords []string

	// Hits are the union of ckv search results across all rounds. The
	// composer's evidence assembler uses these as citation candidates.
	Hits []contract.Hit

	// KnowledgeHits counts how many hits the kind-scoped knowledge pass
	// (invariant/convention) contributed to Hits. Observability only.
	KnowledgeHits int

	// Confidence is the BM25 concentration of the final round
	// (top1_score / total_score). 1.0 = single dominant keyword,
	// 1/N = uniform distribution across candidates.
	Confidence float64

	// Rounds is the number of recall-rerank iterations actually run
	// (>=1, <=Config.MaxRounds).
	Rounds int

	// AugmentedQueries records the actual query strings sent to ckv in
	// each round. Round 0 is the raw prompt; later entries are
	// prompt + " " + top reranked keywords.
	AugmentedQueries []string

	// VocabExpanded reports whether the vocabulary resolver matched at
	// least one glossary entry against the original prompt. False means
	// either no resolver was wired or no alias hit; in both cases the
	// ckv query and the prompt match verbatim.
	VocabExpanded bool

	// VocabKeywords are the code keywords appended to the original prompt
	// by the vocabulary resolver. Empty when VocabExpanded is false.
	// Stage 2 can union these into its keyword candidate set so BM25
	// search lands on identifiers the prompt itself never mentioned.
	VocabKeywords []string
}

// Extractor runs Stage 1 of the composer pipeline.
type Extractor struct {
	ckv           ckvclient.Client
	ckg           ckgclient.Client
	vocab         *vocab.Resolver
	rawQueryFirst bool
	fp            *footprint.Logger
	config        Config
}

// Option configures an Extractor.
type Option func(*Extractor)

// WithFootprint attaches a footprint.Logger; Extract emits a
// composer.stage1_extracted event on completion.
func WithFootprint(fp *footprint.Logger) Option {
	return func(e *Extractor) { e.fp = fp }
}

// WithConfig overrides the default tuning.
func WithConfig(cfg Config) Option {
	return func(e *Extractor) { e.config = cfg }
}

// WithVocab attaches a vocabulary resolver. When set, Extract expands the
// incoming prompt with project-specific code keywords (e.g., "쿼럼 미달"
// -> "QuorumSize F() WBFTPrepares") before issuing the ckv semantic
// search, so retrieval lands on the right symbols even when the user
// types Korean or domain-vague English. nil resolver is a no-op:
// vocab.Resolver.Resolve already returns the input unchanged when the
// glossary is empty or the receiver is nil.
func WithVocab(r *vocab.Resolver) Option {
	return func(e *Extractor) { e.vocab = r }
}

// WithRawQueryFirst preserves the original query for the first retrieval.
// Later rounds may still use the configured glossary augmentation.
func WithRawQueryFirst() Option {
	return func(e *Extractor) { e.rawQueryFirst = true }
}

// New constructs an Extractor. Returns an error if either client is nil.
func New(ckv ckvclient.Client, ckg ckgclient.Client, opts ...Option) (*Extractor, error) {
	if ckv == nil {
		return nil, errors.New("stage1: nil ckv client")
	}
	if ckg == nil {
		return nil, errors.New("stage1: nil ckg client")
	}
	e := &Extractor{
		ckv:    ckv,
		ckg:    ckg,
		config: DefaultConfig(),
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.config.MaxRounds < 1 {
		e.config.MaxRounds = 1
	}
	return e, nil
}

// Extract runs the iterative retrieval+rerank pipeline. Intent is used to
// shape candidate extraction (different Intents emphasize different
// identifier patterns); the prompt drives the actual search.
func (e *Extractor) Extract(ctx context.Context, prompt string, intent contract.Intent) (Stage1Output, error) {
	if strings.TrimSpace(prompt) == "" {
		return Stage1Output{}, errors.New("stage1: empty prompt")
	}

	out := Stage1Output{}

	// Vocabulary expansion (pre-round): rewrite the user's prompt by
	// appending project glossary code keywords whose aliases match the
	// prompt text. The expanded query rides into ckv.SemanticSearch so
	// retrieval has the literal identifiers to match against. Nil
	// resolver or empty glossary degrade to a verbatim pass-through.
	expansion := e.vocab.Resolve(prompt)
	currentQuery := expansion.Expanded
	if e.rawQueryFirst {
		currentQuery = prompt
	}
	// A caller-written code query (WithCodeQuery) wins over both: it is the
	// prompt restated in the code's own vocabulary, so it is the first search
	// and the base later rounds augment.
	augmentBase := expansion.Expanded
	codeQuery := CodeQueryFrom(ctx)
	if codeQuery != "" {
		currentQuery = codeQuery
		augmentBase = codeQuery
	}
	out.VocabExpanded = len(expansion.MatchedKeywords) > 0
	out.VocabKeywords = expansion.MatchedKeywords
	rec := debugtrace.From(ctx)
	// origin remembers where each keyword first came from, so the Stage 2
	// hand-off can drop the ones mined from hits (see KeepHitKeywords).
	origin := map[string]string{}
	if rec != nil {
		rec.After("stage1", "vocab_expand", "", map[string]any{
			"prompt": prompt, "expanded": expansion.Expanded, "matched": expansion.MatchedKeywords,
			"code_query": codeQuery, "first_query": currentQuery,
		})
	}

	for round := 1; round <= e.config.MaxRounds; round++ {
		roundKey := strconv.Itoa(round)
		if rec != nil {
			rec.Before("stage1", "ckv_search", roundKey, map[string]any{
				"query": currentQuery, "k": e.config.InitialK, "bm25_rerank": true,
			})
		}
		// Recall: broad ckv semantic search with the current (possibly
		// augmented) query.
		// BM25Rerank: prompts routinely quote exact identifiers; the
		// candidate-set BM25 pass lifts those chunks above look-alike
		// neighbors that pure embedding similarity ranks mid-list.
		hits, err := e.ckv.SemanticSearch(ctx, currentQuery, ckvclient.SearchOpts{K: e.config.InitialK, BM25Rerank: true})
		if err != nil {
			// First-round ckv failure aborts; later-round failures stop
			// iteration but return what we already have.
			if round == 1 {
				return out, fmt.Errorf("stage1: ckv semantic search round %d: %w", round, err)
			}
			break
		}

		if rec != nil {
			rec.After("stage1", "ckv_search", roundKey, map[string]any{"hits": debugtrace.Hits(hits)})
			rec.Before("stage1", "merge_hits", roundKey, map[string]any{"have": len(out.Hits), "incoming": len(hits)})
		}
		out.Hits = mergeHits(out.Hits, hits)
		out.AugmentedQueries = append(out.AugmentedQueries, currentQuery)
		out.Rounds = round
		if rec != nil {
			rec.After("stage1", "merge_hits", roundKey, map[string]any{"hits": debugtrace.Hits(out.Hits)})
		}

		// Extract candidate keywords from the prompt + all hits so far.
		tagged := extractKeywordCandidates(prompt, out.Hits, intent)
		candidates := make([]string, 0, len(tagged))
		for _, c := range tagged {
			if _, ok := origin[c.Keyword]; !ok {
				origin[c.Keyword] = c.Origin
			}
			candidates = append(candidates, c.Keyword)
		}
		if rec != nil {
			rec.After("stage1", "extract_keywords", roundKey, map[string]any{"candidates": tagged})
		}

		// Rerank via ckg BM25.
		scored, dropped := e.rerankScored(ctx, candidates)
		reranked := make([]string, 0, len(scored))
		for _, sk := range scored {
			reranked = append(reranked, sk.Keyword)
		}
		confidence := computeConfidence(scored)
		out.Keywords = reranked
		out.Confidence = confidence
		if rec != nil {
			rec.Before("stage1", "rerank_keywords", roundKey, map[string]any{"candidates": candidates})
			rec.After("stage1", "rerank_keywords", roundKey, map[string]any{
				"kept": scored, "dropped": dropped, "confidence": confidence,
			})
		}

		// Confidence gate: accept if dominant, otherwise augment and loop.
		if confidence >= e.config.MinConfidence || round == e.config.MaxRounds {
			if rec != nil {
				rec.Note("stage1", "confidence_gate", roundKey, map[string]any{
					"confidence": confidence, "min_confidence": e.config.MinConfidence,
					"decision": gateDecision(confidence >= e.config.MinConfidence),
				})
			}
			break
		}
		// Re-augment from the vocab-expanded prompt so subsequent rounds
		// keep the glossary keywords on top of the reranked additions.
		currentQuery = augmentQuery(augmentBase, reranked, e.config.AugmentTopN)
		if rec != nil {
			rec.Note("stage1", "confidence_gate", roundKey, map[string]any{
				"confidence": confidence, "min_confidence": e.config.MinConfidence,
				"decision": "augment", "next_query": currentQuery,
			})
		}
	}

	// Knowledge pass: fetch domain rules by chunk kind. Failure is
	// non-fatal — the pass enriches evidence, it does not gate it.
	if e.config.KnowledgeK > 0 {
		khits, kerr := e.ckv.SemanticSearch(ctx, expansion.Expanded, ckvclient.SearchOpts{
			K:      e.config.KnowledgeK,
			Filter: ckvclient.SearchFilter{ChunkKinds: []string{"invariant", "convention"}},
		})
		if kerr == nil {
			out.Hits = mergeHits(out.Hits, khits)
			out.KnowledgeHits = len(khits)
		}
		if rec != nil {
			data := map[string]any{"k": e.config.KnowledgeK, "hits": debugtrace.Hits(khits)}
			if kerr != nil {
				data["error"] = kerr.Error()
			}
			rec.After("stage1", "knowledge_pass", "", data)
		}
	}

	// Drop hit-mined keywords before the cap when the prompt is English-only
	// with sufficient surviving prompt identifiers; preserve them when the
	// prompt has non-ASCII/CJK text, few ASCII identifiers, or no surviving
	// prompt keywords.
	if !e.config.KeepHitKeywords && !shouldPreserveHitKeywords(prompt, out.Keywords, origin) {
		kept := make([]string, 0, len(out.Keywords))
		var removed []string
		for _, k := range out.Keywords {
			if o := origin[k]; o == originHitSymbol || o == originHitFile {
				removed = append(removed, k)
				continue
			}
			kept = append(kept, k)
		}
		if rec != nil && len(removed) > 0 {
			rec.Note("stage1", "drop_hit_keywords", "", map[string]any{"removed": removed})
		}
		out.Keywords = kept
	}

	// Cap the final keyword count.
	if rec != nil {
		rec.Before("stage1", "keyword_cap", "", map[string]any{"keywords": out.Keywords, "max": e.config.MaxKeywords})
	}
	if len(out.Keywords) > e.config.MaxKeywords {
		if rec != nil {
			rec.Note("stage1", "keyword_cap", "", map[string]any{"dropped": out.Keywords[e.config.MaxKeywords:]})
		}
		out.Keywords = out.Keywords[:e.config.MaxKeywords]
	}
	if rec != nil {
		rec.After("stage1", "keyword_cap", "", map[string]any{"keywords": out.Keywords, "hits": debugtrace.Hits(out.Hits)})
	}

	e.emitFootprint(ctx, intent, out)
	return out, nil
}

func (e *Extractor) emitFootprint(ctx context.Context, intent contract.Intent, out Stage1Output) {
	if e.fp == nil {
		return
	}
	e.fp.Event(ctx, "composer.stage1_extracted",
		zap.String("intent", string(intent)),
		zap.Int("rounds", out.Rounds),
		zap.Int("hit_count", len(out.Hits)),
		zap.Int("knowledge_hits", out.KnowledgeHits),
		zap.Int("keyword_count", len(out.Keywords)),
		zap.Float64("confidence", out.Confidence),
		zap.Strings("keywords", out.Keywords),
		zap.Strings("augmented_queries", out.AugmentedQueries),
		zap.Bool("vocab_expanded", out.VocabExpanded),
		zap.Strings("vocab_keywords", out.VocabKeywords),
	)
}

// shouldPreserveHitKeywords returns true when CKV hit-mined symbols/files
// should be kept in the Stage 2 hand-off even when KeepHitKeywords is false:
// non-ASCII/CJK prompts, prompts with < 2 ASCII identifiers, or cases where
// zero prompt-derived keywords survived BM25 reranking.
func shouldPreserveHitKeywords(prompt string, keywords []string, origin map[string]string) bool {
	if containsNonASCII(prompt) {
		return true
	}
	if len(extractIdentifiers(prompt)) < 2 {
		return true
	}
	for _, k := range keywords {
		o := origin[k]
		if o != originHitSymbol && o != originHitFile {
			return false
		}
	}
	return true
}

func containsNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// gateDecision names the confidence gate's outcome for the debug trace.
func gateDecision(confident bool) string {
	if confident {
		return "accept"
	}
	return "max_rounds"
}

// augmentQuery splices the top N reranked keywords into the original prompt
// to produce a refined query for the next ckv round.
//
// We keep the original prompt as the leading text so the embedder still
// sees the user's intent in natural form; the keywords are appended as
// extra context, the way one might ask a colleague to re-search with
// specific terms in mind.
func augmentQuery(prompt string, reranked []string, topN int) string {
	if len(reranked) == 0 {
		return prompt
	}
	if topN > len(reranked) {
		topN = len(reranked)
	}
	return prompt + " " + strings.Join(reranked[:topN], " ")
}

// mergeHits appends src into dst, deduplicating by Citation.Key.
func mergeHits(dst, src []contract.Hit) []contract.Hit {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst))
	for _, h := range dst {
		seen[h.Citation.Key()] = struct{}{}
	}
	for _, h := range src {
		if _, dup := seen[h.Citation.Key()]; dup {
			continue
		}
		seen[h.Citation.Key()] = struct{}{}
		dst = append(dst, h)
	}
	return dst
}
