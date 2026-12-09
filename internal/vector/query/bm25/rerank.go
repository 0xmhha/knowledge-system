// Package bm25 provides candidate-set BM25 rerank + RRF fusion for the
// vector engine's query path. The Okapi scorer and code-aware tokenizer come
// from the shared core package (root pkg/bm25); this package layers the
// CKV-specific candidate-set Rerank on top. CKV remains dense-only at the
// schema layer; this is a candidate-rerank overlay measured for impact
// alongside the vector-only baseline.
package bm25

import (
	core "github.com/0xmhha/knowledge-system/pkg/bm25"

	"fmt"
	"math"
	"sort"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

// DefaultRRFK is the canonical RRF k constant (Cormack, Clarke, Buettcher
// 2009 — "Reciprocal Rank Fusion outperforms Condorcet and individual
// rank learning methods"). 60 is the value the original paper proposed
// and the value Elasticsearch / OpenSearch default to.
const DefaultRRFK = 60

// MaxCorpusBytes bounds how many bytes BuildCorpusText includes per
// candidate so long function bodies / ADRs contribute to BM25 reranking
// without unbounded tokenization cost.
const MaxCorpusBytes = 4096

const (
	// minLexicalFloor keeps strong lexical matches safely above the
	// default threshold (0.4) when their raw dense vector score is low.
	minLexicalFloor  = 0.45
	lexicalFloorSpan = 0.05
	lowDenseCutoff   = 0.50
)

// Candidate pairs a vector-retrieved Hit with the BM25 corpus text for
// that candidate. CKV's caller (engine.Search) builds Corpus via
// BuildCorpusText (chunk.SymbolName + full chunk.Text capped at
// MaxCorpusBytes) so function bodies, comments, and ADRs participate.
type Candidate struct {
	Hit    types.Hit
	Corpus string
}

// Result is one row in the reordered output. Hit.Score has BM25Score and
// HybridRank populated; the wrapping fields duplicate them for callers
// that prefer the rerank-package shape (e.g. footprint summarization).
type Result struct {
	Hit         types.Hit
	BM25Score   float64
	HybridRank  int // 1-based, after RRF
	OriginalIdx int // 0-based position in the input (= vector rank - 1)
}

// Stats summarizes the rerank effect for footprint logging. Designed for
// single-fingerprint log lines: every field is a scalar an operator can
// grep / aggregate without joining multiple log entries.
type Stats struct {
	CandidatesIn   int     // = len(input)
	CandidatesOut  int     // = len(output); should equal input
	RankChanges    int     // count of candidates whose HybridRank != OriginalIdx+1
	Top1ScoreDelta float64 // Normalized score: final top-1 minus original top-1; positive when BM25 pulled a still-strong vector match to top, negative when it demoted vector
	Top1ChunkID    string  // first 12 hex chars of new top-1 chunk_id, for fingerprint drift detection
	BM25Disabled   bool    // true when Rerank was a no-op (empty input / empty intent / no query tokens)
}

// Rerank applies candidate-set BM25 to the input hits and combines with
// the existing vector ordering via Reciprocal Rank Fusion. Inputs are
// assumed already sorted by vector score descending (the contract the
// store layer satisfies); each input's vector rank is taken as its
// position + 1.
//
// The IDF in this BM25 is computed over the candidate set only, not the
// global chunk corpus — this is a candidate-set bias by design. The
// signal is still useful as a *rerank within candidates* because IDF
// rewards terms that vary across the local set, which is what
// differentiates one candidate from another.
//
// On empty input, empty intent, or zero query tokens the function
// returns the input unchanged (each result carries its original index
// as HybridRank, BM25Score = 0). Callers can detect the no-op via
// Stats.BM25Disabled.
func Rerank(candidates []Candidate, intent string) ([]Result, Stats) {
	n := len(candidates)
	stats := Stats{CandidatesIn: n, CandidatesOut: n}
	out := make([]Result, n)
	for i, c := range candidates {
		out[i] = Result{Hit: c.Hit, OriginalIdx: i, HybridRank: i + 1}
	}
	if n == 0 || intent == "" {
		stats.BM25Disabled = true
		if n > 0 {
			stats.Top1ChunkID = firstChunkIDPrefix(out[0].Hit)
		}
		return out, stats
	}
	queryTokens := core.Tokenize(intent)
	if len(queryTokens) == 0 {
		stats.BM25Disabled = true
		stats.Top1ChunkID = firstChunkIDPrefix(out[0].Hit)
		return out, stats
	}

	// Build the candidate-set BM25 corpus. The doc IDs are derived from
	// the candidate's position so we can map back unambiguously when the
	// caller's Corpus strings collide (which they shouldn't for distinct
	// chunks, but defending the contract is cheap).
	docs := make([]core.Document, n)
	docIDOf := func(i int) string { return fmt.Sprintf("c%d", i) }
	for i, c := range candidates {
		docs[i] = core.Document{ID: docIDOf(i), Tokens: core.Tokenize(c.Corpus)}
	}
	scorer := core.NewOkapi()
	scorer.Index(docs)

	// Score each candidate. We need both the score (for BM25Score field
	// + the top1_score_delta fingerprint) and the BM25 rank (for RRF
	// fusion). Stable-sort the BM25 ranks so candidates with identical
	// scores (very common when the query misses most candidates) retain
	// their vector ordering.
	type ranked struct {
		idx  int
		bm25 float64
	}
	bm25Sorted := make([]ranked, n)
	for i := range candidates {
		bm25Sorted[i] = ranked{idx: i, bm25: scorer.Score(queryTokens, docIDOf(i))}
	}
	sort.SliceStable(bm25Sorted, func(i, j int) bool {
		if bm25Sorted[i].bm25 != bm25Sorted[j].bm25 {
			return bm25Sorted[i].bm25 > bm25Sorted[j].bm25
		}
		return bm25Sorted[i].idx < bm25Sorted[j].idx
	})
	bm25RankByIdx := make([]int, n)
	bm25ScoreByIdx := make([]float64, n)
	for rank, r := range bm25Sorted {
		bm25RankByIdx[r.idx] = rank + 1
		bm25ScoreByIdx[r.idx] = r.bm25
	}

	// RRF fusion. vector_rank is i+1 (input order); bm25_rank from the
	// table above. Tiebreak on original idx keeps the vector ordering
	// when fusion scores collide.
	type fused struct {
		idx    int
		fusion float64
	}
	fusedRank := make([]fused, n)
	for i := 0; i < n; i++ {
		vectorRank := i + 1
		bm25Rank := bm25RankByIdx[i]
		fusedRank[i] = fused{
			idx:    i,
			fusion: 1.0/float64(DefaultRRFK+vectorRank) + 1.0/float64(DefaultRRFK+bm25Rank),
		}
	}
	sort.SliceStable(fusedRank, func(i, j int) bool {
		if fusedRank[i].fusion != fusedRank[j].fusion {
			return fusedRank[i].fusion > fusedRank[j].fusion
		}
		return fusedRank[i].idx < fusedRank[j].idx
	})

	// Emit the reordered result. We mutate a copy of the Hit so the
	// caller's input slice is untouched (Hit contains Chunk which is
	// large; we only copy the small Score struct field).
	reordered := make([]Result, n)
	rankChanges := 0
	for newRank, f := range fusedRank {
		h := candidates[f.idx].Hit
		h.Score.BM25Score = bm25ScoreByIdx[f.idx]
		h.Score.HybridRank = newRank + 1
		reordered[newRank] = Result{
			Hit:         h,
			BM25Score:   bm25ScoreByIdx[f.idx],
			HybridRank:  newRank + 1,
			OriginalIdx: f.idx,
		}
		if newRank != f.idx {
			rankChanges++
		}
	}

	maxBM25 := 0.0
	if n > 0 {
		maxBM25 = bm25Sorted[0].bm25
	}
	if maxBM25 > 0 {
		applyLexicalScoreFloor(reordered, bm25RankByIdx, maxBM25)
	}

	stats.RankChanges = rankChanges
	if n > 0 {
		stats.Top1ChunkID = firstChunkIDPrefix(reordered[0].Hit)
		stats.Top1ScoreDelta = reordered[0].Hit.Score.Normalized - candidates[0].Hit.Score.Normalized
	}
	return reordered, stats
}

// applyLexicalScoreFloor ensures strong lexical matches with a low raw
// dense score (< lowDenseCutoff) are floored above the default vector
// threshold while preserving descending Score.Normalized ordering across
// promoted winners and following hits. Hits whose dense score is already
// high (>= lowDenseCutoff) are left untouched.
func applyLexicalScoreFloor(reordered []Result, bm25RankByIdx []int, maxBM25 float64) {
	n := len(reordered)
	if n == 0 || maxBM25 <= 0 {
		return
	}
	maxFollowing := 0.0
	for i := n - 1; i >= 0; i-- {
		bm25Score := reordered[i].BM25Score
		origIdx := reordered[i].OriginalIdx
		bm25Rank := bm25RankByIdx[origIdx]
		promoted := i < origIdx
		ratio := bm25Score / maxBM25
		strongLexical := bm25Score > 0 && (bm25Rank == 1 || promoted || ratio >= 0.5)

		if strongLexical && reordered[i].Hit.Score.Normalized < lowDenseCutoff {
			floor := minLexicalFloor + lexicalFloorSpan*ratio
			if reordered[i].Hit.Score.Normalized < floor {
				reordered[i].Hit.Score.Normalized = floor
			}
			if i < n-1 && reordered[i].Hit.Score.Normalized <= maxFollowing {
				reordered[i].Hit.Score.Normalized = math.Min(1.0, maxFollowing+1e-4)
			}
		}
		if reordered[i].Hit.Score.Normalized > maxFollowing {
			maxFollowing = reordered[i].Hit.Score.Normalized
		}
	}
}

// BuildCorpusText is the canonical BM25 corpus shape: symbol_name +
// full chunk text (capped at MaxCorpusBytes on a UTF-8 rune boundary).
// Centralized so engine.Search and tests don't drift on the spec.
func BuildCorpusText(h types.Hit) string {
	sym := trimSpace(h.Chunk.SymbolName)
	text := trimSpace(h.Chunk.Text)
	if text == "" {
		return sym
	}
	if sym == "" {
		return truncateUTF8(text, MaxCorpusBytes)
	}
	budget := MaxCorpusBytes - len(sym) - 1
	if budget <= 0 {
		return truncateUTF8(sym, MaxCorpusBytes)
	}
	return sym + " " + truncateUTF8(text, budget)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func firstChunkIDPrefix(h types.Hit) string {
	id := h.Chunk.ID
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
