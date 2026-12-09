package vector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
)

// DefaultMaxPerFile caps candidates from any single file during hybrid fusion
// when file paths are known, preserving result diversity.
const DefaultMaxPerFile = 3

var defaultRationaleRoles = []string{
	"constrains",
	"motivates",
	"fixes_regression",
	"warns_against",
	"changes",
	"defines",
}

// Bridge coordinates vector embeddings, SQLite v2 vector_chunks storage,
// bidirectional N:M chunk_symbol_links lookups, an in-memory INT8 Stage-1 slab
// index, and calibrated hybrid fusion.
type Bridge struct {
	store    *sqlite.Store
	embedder Embedder

	rerankerMu sync.RWMutex
	reranker   Reranker

	slabMu     sync.RWMutex
	slabs      []sqlite.VectorChunkSlab
	slabLoaded bool
	slabDirty  bool
}

// NewBridge creates a Vector-Graph Bridge backed by store and embedder.
// When embedder is nil, a 256-dim LocalHashEmbedder is used.
func NewBridge(store *sqlite.Store, embedder Embedder) *Bridge {
	if embedder == nil {
		embedder = NewLocalHashEmbedder(DefaultDims)
	}
	return &Bridge{
		store:     store,
		embedder:  embedder,
		slabDirty: true,
	}
}

// Embedder returns the configured Embedder.
func (b *Bridge) Embedder() Embedder { return b.embedder }

// Store returns the underlying SQLite v2 store.
func (b *Bridge) Store() *sqlite.Store { return b.store }

// SetReranker attaches an optional post-fusion Reranker to Bridge.
func (b *Bridge) SetReranker(r Reranker) {
	b.rerankerMu.Lock()
	b.reranker = r
	b.rerankerMu.Unlock()
}

// Reranker returns the configured post-fusion Reranker, or nil if unset.
func (b *Bridge) Reranker() Reranker {
	b.rerankerMu.RLock()
	r := b.reranker
	b.rerankerMu.RUnlock()
	return r
}

// InvalidateSlab marks the cached in-memory INT8 vector slab dirty so the next
// vector search reloads slabs from SQLite.
func (b *Bridge) InvalidateSlab() {
	b.slabMu.Lock()
	b.slabDirty = true
	b.slabMu.Unlock()
}

func (b *Bridge) loadSlabs() ([]sqlite.VectorChunkSlab, error) {
	b.slabMu.RLock()
	if b.slabLoaded && !b.slabDirty {
		slabs := b.slabs
		b.slabMu.RUnlock()
		return slabs, nil
	}
	b.slabMu.RUnlock()

	b.slabMu.Lock()
	defer b.slabMu.Unlock()
	if b.slabLoaded && !b.slabDirty {
		return b.slabs, nil
	}
	slabs, err := b.store.ListVectorChunkSlabs()
	if err != nil {
		return nil, err
	}
	b.slabs = slabs
	b.slabLoaded = true
	b.slabDirty = false
	return b.slabs, nil
}

// LinkedRationale represents a rationale/constraint chunk resolved via the
// Graph -> Vector reverse N:M join over chunk_symbol_links.
type LinkedRationale struct {
	Chunk     model.VectorChunk
	Link      model.ChunkSymbolLink
	SymbolIDs []string
}

// SearchOptions configures SearchVectorKNN.
type SearchOptions struct {
	TopK              int
	SourceKinds       []string
	VerifiedOnly      bool
	MinScore          float64
	AsOfUnix          int64
	IncludeSuperseded bool
	Stage1Limit       int
}

// VectorHit pairs a matched VectorChunk with its cosine similarity score and
// N:M linked symbol IDs.
type VectorHit struct {
	Chunk           model.VectorChunk
	Score           float64
	LinkedSymbolIDs []string
	Links           []model.ChunkSymbolLink
}

// HybridSearchOptions configures Bridge.SearchHybrid.
type HybridSearchOptions struct {
	TopK                  int
	QueryKind             string
	SourceKinds           []string
	VerifiedOnly          bool
	AsOfUnix              int64
	IncludeSuperseded     bool
	NegatedTerms          []string
	GraphScores           map[string]float64
	HasExactSymbol        bool
	RationaleReserveSlots int     // default 2; < 0 disables
	VecAbstainFloor       float64 // default 0.32
	LexAbstainFloor       float64 // default 0.35
	OverrideAlpha         *float64
	MaxPerFile            int
	DisableFileCap        bool
	MMRLambda             float64
	FTSLimit              int      // default max(60, TopK*6)
	DenseLimit            int      // default max(30, TopK*3)
	Reranker              Reranker // optional per-query reranker overriding Bridge.Reranker()
	EnableDefaultRerank   bool     // when true and no explicit reranker is configured, uses CrossFeatureReranker
}

// HybridHit pairs a matched VectorChunk with its calibrated hybrid score,
// channel breakdown, and N:M linked symbol IDs.
type HybridHit struct {
	Chunk           model.VectorChunk
	Score           float64
	LexicalNorm     float64
	VectorNorm      float64
	GraphNorm       float64
	Alpha           float64
	LinkedSymbolIDs []string
	Links           []model.ChunkSymbolLink
}

// HybridSearchResult holds the ranked hybrid hits alongside calibrated
// abstention and confidence telemetry.
type HybridSearchResult struct {
	Hits          []HybridHit
	Abstained     bool
	Confidence    string // "high", "medium", "low", or "none"
	AbstainReason string
	RawMaxVec     float64
	RawMaxLex     float64
}

// CandidateMeta supplies optional symbol metadata for verification/provenance
// boosting, per-file diversity capping, negated-term demotion, and rationale
// reservation in hybrid fusion.
type CandidateMeta struct {
	FilePath       string
	Provenance     model.ProvenanceTier
	Verified       bool
	SourceKind     string
	Text           string
	HasNegatedTerm bool
}

// FusionOptions configures FuseHybridWithMeta.
type FusionOptions struct {
	MaxPerFile      int     // <= 0 disables cap when FilePath is empty; defaults to DefaultMaxPerFile when 0
	GraphWeight     float64 // share allocated to graphScores in [0, 1]; default 0.20
	VerifiedBoost   float64 // additive boost for verified constraints; default 0.05
	ProvenanceBoost float64 // max additive provenance boost; default 0.03
	DisableFileCap  bool
	OverrideAlpha   *float64
}

// CalibratedFusionOptions configures FuseCalibratedWithMeta with reference-anchored
// channel scaling, dual-gate honest abstention, MMR diversification, and rationale
// slot reservation.
type CalibratedFusionOptions struct {
	FusionOptions
	VecFloor              float64  // reference cosine floor; default 0.25
	VecCeil               float64  // reference cosine ceiling; default 0.85
	LexSaturation         float64  // lexical saturation constant k in v/(v+k); default 4.0
	VecAbstainFloor       float64  // raw max vector floor for dual-gate abstention; default 0.32
	LexAbstainFloor       float64  // raw max lexical floor for dual-gate abstention; default 0.35
	HasExactSymbol        bool     // bypasses dual-gate abstention when query targets an exact symbol
	MMRLambda             float64  // MMR relevance-vs-redundancy trade-off in (0, 1]; default 0.75
	RationaleReserveSlots int      // protected top-K slots for rationale/policy/adr/incident/pr/commit chunks; default 2 (<0 disables)
	TopK                  int      // optional top-K cap (<= 0 returns all candidates while protecting top-5 horizon)
	NegatedTerms          []string // explicitly negated homonym terms; matching candidates are demoted
	PositiveTerms         []string // optional positive query terms; demotion is strongest when none match
	NegatedPenalty        float64  // score reduction factor in (0, 1] when negated terms match; default 0.85
}

// CalibratedFusionResult holds calibrated hybrid candidates alongside abstention
// and confidence signals derived from pre-normalization channel maxima.
type CalibratedFusionResult struct {
	Candidates    []FusedCandidate
	Abstained     bool
	Confidence    string // "high", "medium", "low", or "none"
	AbstainReason string
	RawMaxVec     float64
	RawMaxLex     float64
}

// FusedCandidate holds a ranked hybrid search candidate with normalized channel breakdown.
type FusedCandidate struct {
	ID          string
	Score       float64
	LexicalNorm float64
	VectorNorm  float64
	GraphNorm   float64
	Alpha       float64
	FilePath    string
	SourceKind  string
}

// IndexChunk auto-embeds chunk (when VecF32 is empty), populates symmetric INT8
// quantization if missing, persists chunk and its N:M symbol links atomically
// into vector_chunks and chunk_symbol_links, and invalidates the in-memory slab cache.
func (b *Bridge) IndexChunk(ctx context.Context, chunk model.VectorChunk, links []model.ChunkSymbolLink) error {
	if b.store == nil {
		return errors.New("vector.Bridge: nil sqlite store")
	}
	if chunk.ChunkID == "" {
		return errors.New("vector.Bridge.IndexChunk: empty ChunkID")
	}
	if len(chunk.VecF32) == 0 {
		text := strings.TrimSpace(chunk.Title + "\n" + chunk.BodyText)
		vec, err := b.embedder.Embed(ctx, text)
		if err != nil {
			return fmt.Errorf("embed chunk %q: %w", chunk.ChunkID, err)
		}
		chunk.VecF32 = vec
		chunk.Dims = len(vec)
		if chunk.EmbedModel == "" {
			chunk.EmbedModel = b.embedder.ModelName()
		}
	}
	if chunk.Dims == 0 {
		chunk.Dims = len(chunk.VecF32)
	}
	if chunk.EmbedModel == "" {
		chunk.EmbedModel = b.embedder.ModelName()
	}
	if len(chunk.VecInt8) == 0 && len(chunk.VecF32) > 0 {
		chunk.VecInt8, chunk.VecScale = QuantizeInt8(chunk.VecF32)
	}

	if err := b.store.InsertVectorChunks([]model.VectorChunk{chunk}); err != nil {
		return err
	}
	b.InvalidateSlab()
	if len(links) == 0 {
		return nil
	}

	normLinks := make([]model.ChunkSymbolLink, len(links))
	for i, l := range links {
		if l.ChunkID == "" {
			l.ChunkID = chunk.ChunkID
		}
		if l.Weight == 0 {
			l.Weight = 1.0
		}
		if l.Provenance == "" {
			l.Provenance = "deterministic"
		}
		normLinks[i] = l
	}
	return b.store.InsertChunkSymbolLinks(normLinks)
}

// IndexChunks batch-embeds chunks lacking VecF32 via Embedder.EmbedBatch,
// populates symmetric INT8 quantization, persists chunks and N:M symbol links
// in single SQLite transactions, and invalidates the in-memory slab cache once
// on success.
func (b *Bridge) IndexChunks(ctx context.Context, chunks []model.VectorChunk, links []model.ChunkSymbolLink) error {
	if b.store == nil {
		return errors.New("vector.Bridge: nil sqlite store")
	}
	if len(chunks) == 0 && len(links) == 0 {
		return nil
	}

	var prepared []model.VectorChunk
	if len(chunks) > 0 {
		prepared = make([]model.VectorChunk, len(chunks))
		var needEmbedIdx []int
		var needEmbedTexts []string
		for i, ch := range chunks {
			if ch.ChunkID == "" {
				return fmt.Errorf("vector.Bridge.IndexChunks: empty ChunkID at index %d", i)
			}
			prepared[i] = ch
			if len(ch.VecF32) == 0 {
				needEmbedIdx = append(needEmbedIdx, i)
				needEmbedTexts = append(needEmbedTexts, strings.TrimSpace(ch.Title+"\n"+ch.BodyText))
			}
		}

		if len(needEmbedTexts) > 0 {
			vecs, err := b.embedder.EmbedBatch(ctx, needEmbedTexts)
			if err != nil {
				return fmt.Errorf("batch embed %d chunks: %w", len(needEmbedTexts), err)
			}
			if len(vecs) != len(needEmbedIdx) {
				return fmt.Errorf("batch embed returned %d vectors for %d chunks", len(vecs), len(needEmbedIdx))
			}
			for j, idx := range needEmbedIdx {
				prepared[idx].VecF32 = vecs[j]
				prepared[idx].Dims = len(vecs[j])
				if prepared[idx].EmbedModel == "" {
					prepared[idx].EmbedModel = b.embedder.ModelName()
				}
			}
		}

		for i := range prepared {
			if prepared[i].Dims == 0 {
				prepared[i].Dims = len(prepared[i].VecF32)
			}
			if prepared[i].EmbedModel == "" {
				prepared[i].EmbedModel = b.embedder.ModelName()
			}
			if len(prepared[i].VecInt8) == 0 && len(prepared[i].VecF32) > 0 {
				prepared[i].VecInt8, prepared[i].VecScale = QuantizeInt8(prepared[i].VecF32)
			}
		}

		if err := b.store.InsertVectorChunks(prepared); err != nil {
			return err
		}
	}

	if len(links) > 0 {
		normLinks := make([]model.ChunkSymbolLink, len(links))
		for i, l := range links {
			if l.ChunkID == "" && len(prepared) == 1 {
				l.ChunkID = prepared[0].ChunkID
			}
			if l.Weight == 0 {
				l.Weight = 1.0
			}
			if l.Provenance == "" {
				l.Provenance = "deterministic"
			}
			normLinks[i] = l
		}
		if err := b.store.InsertChunkSymbolLinks(normLinks); err != nil {
			if len(prepared) > 0 {
				b.InvalidateSlab()
			}
			return err
		}
	}

	if len(prepared) > 0 {
		b.InvalidateSlab()
	}
	return nil
}

// GetConstraintsForSymbols performs the active Graph -> Vector reverse N:M
// lookup for symbolIDs over chunk_symbol_links (excluding superseded chunks),
// ordered by verified DESC, role priority, weight DESC, chunk_id ASC.
func (b *Bridge) GetConstraintsForSymbols(symbolIDs []string) ([]LinkedRationale, error) {
	return b.GetConstraintsForSymbolsAt(symbolIDs, 0, false)
}

// GetConstraintsForSymbolsAt performs a bi-temporal Graph -> Vector reverse N:M
// lookup for symbolIDs over chunk_symbol_links, hydrating all v2.5 columns.
// When asOfUnix > 0, only chunks valid at asOfUnix are returned; otherwise when
// includeSuperseded is false, superseded and closed-window chunks are excluded.
func (b *Bridge) GetConstraintsForSymbolsAt(symbolIDs []string, asOfUnix int64, includeSuperseded bool) ([]LinkedRationale, error) {
	if b.store == nil {
		return nil, errors.New("vector.Bridge: nil sqlite store")
	}
	cleanIDs := dedupNonEmptyStrings(symbolIDs)
	if len(cleanIDs) == 0 {
		return nil, nil
	}

	var q strings.Builder
	args := make([]any, 0, len(cleanIDs)+len(defaultRationaleRoles)+2)
	q.WriteString(`SELECT csl.chunk_id, csl.symbol_id, csl.role, csl.weight, csl.provenance,
		vc.source_kind, vc.language, vc.title, vc.body_text, vc.verified, vc.created_at,
		vc.embed_model, vc.dims, vc.vec_f32, vc.context_prefix, vc.search_tokens,
		vc.source_path, vc.commit_sha, vc.pr_number, vc.valid_from, vc.valid_until,
		COALESCE(vc.superseded_by, ''), vc.recorded_at, vc.author_type, vc.rationale_slot,
		vc.linked_code_hash, vc.drift_status, vc.vec_int8, vc.vec_scale
		FROM chunk_symbol_links csl
		JOIN vector_chunks vc ON vc.chunk_id = csl.chunk_id
		WHERE csl.symbol_id IN (` + sqlPlaceholders(len(cleanIDs)) + `)`)
	for _, id := range cleanIDs {
		args = append(args, id)
	}
	q.WriteString(` AND csl.role IN (` + sqlPlaceholders(len(defaultRationaleRoles)) + `)`)
	for _, r := range defaultRationaleRoles {
		args = append(args, r)
	}
	q.WriteString(` AND vc.drift_status <> 'quarantined_untrusted' AND vc.author_type <> 'quarantined_untrusted'`)
	if asOfUnix > 0 {
		q.WriteString(` AND vc.valid_from <= ? AND (vc.valid_until IS NULL OR vc.valid_until > ?)`)
		args = append(args, asOfUnix, asOfUnix)
	} else if !includeSuperseded {
		q.WriteString(` AND (vc.superseded_by IS NULL OR vc.superseded_by = '') AND vc.valid_until IS NULL`)
	}
	q.WriteString(` ORDER BY vc.verified DESC,
		CASE csl.role
			WHEN 'constrains' THEN 1
			WHEN 'warns_against' THEN 2
			WHEN 'fixes_regression' THEN 3
			WHEN 'motivates' THEN 4
			WHEN 'changes' THEN 5
			WHEN 'defines' THEN 6
			ELSE 7
		END ASC,
		csl.weight DESC,
		vc.chunk_id ASC,
		csl.symbol_id ASC`)

	rows, err := b.store.DB().Query(q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get constraints for symbols: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type groupKey struct {
		chunkID string
		role    string
	}
	byKey := make(map[groupKey]int)
	var out []LinkedRationale

	for rows.Next() {
		var link model.ChunkSymbolLink
		var chunk model.VectorChunk
		var verified int
		var vecBlob, vecInt8Blob []byte
		var prNum, validUntil sql.NullInt64
		var vecScale float64
		if err := rows.Scan(
			&link.ChunkID, &link.SymbolID, &link.Role, &link.Weight, &link.Provenance,
			&chunk.SourceKind, &chunk.Language, &chunk.Title, &chunk.BodyText,
			&verified, &chunk.CreatedAt, &chunk.EmbedModel, &chunk.Dims, &vecBlob,
			&chunk.ContextPrefix, &chunk.SearchTokens, &chunk.SourcePath, &chunk.CommitSHA,
			&prNum, &chunk.ValidFrom, &validUntil, &chunk.SupersededBy, &chunk.RecordedAt,
			&chunk.AuthorType, &chunk.RationaleSlot, &chunk.LinkedCodeHash, &chunk.DriftStatus,
			&vecInt8Blob, &vecScale,
		); err != nil {
			return nil, fmt.Errorf("scan constraint rationale: %w", err)
		}
		chunk.ChunkID = link.ChunkID
		chunk.Verified = verified != 0
		if isQuarantinedChunk(chunk) {
			continue
		}
		chunk.VecF32 = DecodeFloat32s(vecBlob)
		chunk.VecInt8 = DecodeInt8s(vecInt8Blob)
		chunk.VecScale = float32(vecScale)
		if prNum.Valid {
			n := int(prNum.Int64)
			chunk.PRNumber = &n
		}
		if validUntil.Valid {
			v := validUntil.Int64
			chunk.ValidUntil = &v
		}

		k := groupKey{chunkID: link.ChunkID, role: link.Role}
		if idx, exists := byKey[k]; exists {
			out[idx].SymbolIDs = appendUnique(out[idx].SymbolIDs, link.SymbolID)
			continue
		}
		byKey[k] = len(out)
		out = append(out, LinkedRationale{
			Chunk:     chunk,
			Link:      link,
			SymbolIDs: []string{link.SymbolID},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate constraint rationales: %w", err)
	}
	return out, nil
}

func (b *Bridge) embedQuery(ctx context.Context, query string) ([]float32, error) {
	if qe, ok := b.embedder.(QueryEmbedder); ok {
		return qe.EmbedQuery(ctx, query)
	}
	return b.embedder.Embed(ctx, query)
}

// SearchVectorKNN runs a two-stage pure-Go INT8 slab + exact FP32 rescore KNN
// search over vector_chunks with optional SourceKinds, VerifiedOnly, and
// bi-temporal filters, then expands N:M linked symbol_ids.
func (b *Bridge) SearchVectorKNN(ctx context.Context, query string, opts SearchOptions) ([]VectorHit, error) {
	if b.store == nil {
		return nil, errors.New("vector.Bridge: nil sqlite store")
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	qVec, err := b.embedQuery(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed search query: %w", err)
	}
	if len(qVec) == 0 {
		return nil, nil
	}
	return b.searchVectorKNNWithVec(ctx, qVec, opts)
}

func (b *Bridge) searchVectorKNNWithVec(ctx context.Context, qVec []float32, opts SearchOptions) ([]VectorHit, error) {
	if len(qVec) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	stage1Limit := opts.Stage1Limit
	if stage1Limit <= 0 {
		stage1Limit = topK * 8
		if stage1Limit < 64 {
			stage1Limit = 64
		}
	}

	slabs, err := b.loadSlabs()
	if err != nil {
		return nil, fmt.Errorf("load vector slabs: %w", err)
	}
	if len(slabs) == 0 {
		return nil, nil
	}

	var kindSet map[string]struct{}
	if len(opts.SourceKinds) > 0 {
		kindSet = make(map[string]struct{}, len(opts.SourceKinds))
		for _, sk := range opts.SourceKinds {
			kindSet[sk] = struct{}{}
		}
	}

	qInt8, qScale := QuantizeInt8(qVec)

	type stage1Cand struct {
		chunkID string
		score   float32
	}
	stage1 := make([]stage1Cand, 0, len(slabs))
	var fallbackIDs []string

	for _, sl := range slabs {
		if sl.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) {
			continue
		}
		if kindSet != nil {
			if _, ok := kindSet[sl.SourceKind]; !ok {
				continue
			}
		}
		if opts.VerifiedOnly && !sl.Verified {
			continue
		}
		if opts.AsOfUnix > 0 {
			if sl.ValidFrom > opts.AsOfUnix {
				continue
			}
			if sl.ValidUntil != nil && *sl.ValidUntil <= opts.AsOfUnix {
				continue
			}
		} else if !opts.IncludeSuperseded {
			if sl.SupersededBy != "" || sl.ValidUntil != nil {
				continue
			}
		}

		if len(sl.VecInt8) == len(qInt8) && sl.VecScale > 0 {
			score := CosineInt8(qInt8, qScale, sl.VecInt8, sl.VecScale)
			stage1 = append(stage1, stage1Cand{chunkID: sl.ChunkID, score: score})
		} else if len(sl.VecInt8) == 0 && (sl.Dims == 0 || sl.Dims == len(qVec)) {
			// Legacy row without quantized INT8 slab; hydrate directly in Stage 2.
			fallbackIDs = append(fallbackIDs, sl.ChunkID)
		}
	}

	if len(stage1) == 0 && len(fallbackIDs) == 0 {
		return nil, nil
	}

	sort.Slice(stage1, func(i, j int) bool {
		if stage1[i].score != stage1[j].score {
			return stage1[i].score > stage1[j].score
		}
		return stage1[i].chunkID < stage1[j].chunkID
	})
	if len(stage1) > stage1Limit {
		stage1 = stage1[:stage1Limit]
	}

	stage1IDs := make([]string, 0, len(stage1)+len(fallbackIDs))
	for _, c := range stage1 {
		stage1IDs = append(stage1IDs, c.chunkID)
	}
	stage1IDs = append(stage1IDs, fallbackIDs...)

	chunks, err := b.store.GetVectorChunksByIDs(stage1IDs)
	if err != nil {
		return nil, fmt.Errorf("hydrate stage2 vector_chunks: %w", err)
	}

	hits := make([]VectorHit, 0, len(chunks))
	for _, ch := range chunks {
		if isQuarantinedChunk(ch) {
			continue
		}
		var score float64
		if len(ch.VecF32) > 0 {
			score = float64(CosineSimilarity(qVec, ch.VecF32))
		} else if len(ch.VecInt8) == len(qInt8) && ch.VecScale > 0 {
			score = float64(CosineInt8(qInt8, qScale, ch.VecInt8, ch.VecScale))
		}
		if opts.MinScore > 0 && score < opts.MinScore {
			continue
		}
		hits = append(hits, VectorHit{
			Chunk: ch,
			Score: score,
		})
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Chunk.Verified != hits[j].Chunk.Verified {
			return hits[i].Chunk.Verified
		}
		return hits[i].Chunk.ChunkID < hits[j].Chunk.ChunkID
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}

	if err := b.populateChunkLinks(ctx, hits); err != nil {
		return nil, err
	}
	return hits, nil
}

// SearchHybrid executes parallel full-corpus recall combining Two-Stage INT8+FP32
// dense KNN and SQLite FTS5 BM25 (both honoring SourceKinds, VerifiedOnly,
// AsOfUnix, and IncludeSuperseded), applies optional NegatedTerms homonym
// demotion, fuses candidates via FuseCalibratedWithMeta, and populates N:M links.
func (b *Bridge) SearchHybrid(ctx context.Context, query string, opts HybridSearchOptions) (HybridSearchResult, error) {
	if b.store == nil {
		return HybridSearchResult{}, errors.New("vector.Bridge: nil sqlite store")
	}
	if strings.TrimSpace(query) == "" {
		return HybridSearchResult{
			Abstained:     true,
			Confidence:    "none",
			AbstainReason: "empty_query",
		}, nil
	}

	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	denseLimit := opts.DenseLimit
	if denseLimit <= 0 {
		denseLimit = topK * 3
		if denseLimit < 30 {
			denseLimit = 30
		}
	}
	ftsLimit := opts.FTSLimit
	if ftsLimit <= 0 {
		ftsLimit = topK * 6
		if ftsLimit < 60 {
			ftsLimit = 60
		}
	}

	var (
		qVec      []float32
		denseHits []VectorHit
		denseErr  error
		ftsHits   []sqlite.VectorChunkFTSHit
		ftsErr    error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		qVec, denseErr = b.embedQuery(ctx, query)
		if denseErr != nil || len(qVec) == 0 {
			return
		}
		denseHits, denseErr = b.searchVectorKNNWithVec(ctx, qVec, SearchOptions{
			TopK:              denseLimit,
			SourceKinds:       opts.SourceKinds,
			VerifiedOnly:      opts.VerifiedOnly,
			AsOfUnix:          opts.AsOfUnix,
			IncludeSuperseded: opts.IncludeSuperseded,
		})
	}()
	go func() {
		defer wg.Done()
		ftsHits, ftsErr = b.store.SearchVectorChunksFTS(query, sqlite.VectorChunkSearchFilter{
			SourceKinds:       opts.SourceKinds,
			VerifiedOnly:      opts.VerifiedOnly,
			AsOfUnix:          opts.AsOfUnix,
			IncludeSuperseded: opts.IncludeSuperseded,
			Limit:             ftsLimit,
		})
	}()
	wg.Wait()

	if denseErr != nil {
		return HybridSearchResult{}, fmt.Errorf("hybrid dense search: %w", denseErr)
	}
	if ftsErr != nil {
		return HybridSearchResult{}, fmt.Errorf("hybrid fts search: %w", ftsErr)
	}

	chunkByID := make(map[string]model.VectorChunk, len(denseHits)+len(ftsHits))
	linksByID := make(map[string][]model.ChunkSymbolLink, len(denseHits))
	symIDsByID := make(map[string][]string, len(denseHits))
	vecScores := make(map[string]float64, len(denseHits))
	lexScores := make(map[string]float64, len(ftsHits))

	for _, h := range denseHits {
		id := h.Chunk.ChunkID
		chunkByID[id] = h.Chunk
		linksByID[id] = h.Links
		symIDsByID[id] = h.LinkedSymbolIDs
		vecScores[id] = h.Score
	}

	var ftsOnlyIDs []string
	for _, fh := range ftsHits {
		if fh.ChunkID == "" {
			continue
		}
		if fh.Score > 0 {
			lexScores[fh.ChunkID] = fh.Score
		} else {
			lexScores[fh.ChunkID] = 0
		}
		if _, exists := chunkByID[fh.ChunkID]; !exists {
			ftsOnlyIDs = append(ftsOnlyIDs, fh.ChunkID)
		}
	}

	if len(ftsOnlyIDs) > 0 {
		hydrated, err := b.store.GetVectorChunksByIDs(ftsOnlyIDs)
		if err != nil {
			return HybridSearchResult{}, fmt.Errorf("hydrate fts-only chunks: %w", err)
		}
		for _, ch := range hydrated {
			if isQuarantinedChunk(ch) {
				delete(lexScores, ch.ChunkID)
				continue
			}
			// Enforce consistent closed-window exclusion when AsOfUnix == 0 && !IncludeSuperseded.
			if opts.AsOfUnix == 0 && !opts.IncludeSuperseded && (ch.SupersededBy != "" || ch.ValidUntil != nil) {
				delete(lexScores, ch.ChunkID)
				continue
			}
			chunkByID[ch.ChunkID] = ch
			if len(qVec) > 0 && len(ch.VecF32) == len(qVec) {
				vecScores[ch.ChunkID] = float64(CosineSimilarity(qVec, ch.VecF32))
			}
		}
	}

	// Scale-invariant lexical coverage guard: dampen single-stray-token FTS5 hits
	// on multi-token queries so a lone keyword coincidence in a large corpus
	// cannot override dense abstention.
	dampenStrayFTS5Scores(query, lexScores, chunkByID)

	meta := make(map[string]CandidateMeta, len(chunkByID))
	for id, ch := range chunkByID {
		meta[id] = CandidateMeta{
			FilePath:   ch.SourcePath,
			Provenance: authorTypeToProvenance(ch.AuthorType),
			Verified:   ch.Verified,
			SourceKind: ch.SourceKind,
			Text:       strings.TrimSpace(ch.Title + " " + ch.ContextPrefix + " " + ch.BodyText + " " + ch.SearchTokens),
		}
	}

	positiveTerms := derivePositiveTerms(query, opts.NegatedTerms)
	queryKind := opts.QueryKind
	if strings.TrimSpace(queryKind) == "" {
		queryKind = "mixed"
	}

	// Calibrate default LexAbstainFloor inside SearchHybrid for SQLite FTS5
	// -bm25(vector_chunks_fts) scores (higher magnitude than [0,1] normalized
	// scores used by standalone FuseCalibratedWithMeta).
	lexAbstainFloor := opts.LexAbstainFloor
	if lexAbstainFloor == 0 {
		lexAbstainFloor = 9.0
	}

	activeReranker := opts.Reranker
	if activeReranker == nil {
		activeReranker = b.Reranker()
	}
	if activeReranker == nil && opts.EnableDefaultRerank {
		activeReranker = NewCrossFeatureReranker()
	}
	fuseTopK := topK
	if activeReranker != nil && fuseTopK < 30 {
		fuseTopK = 30
	}

	fused := FuseCalibratedWithMeta(
		lexScores,
		vecScores,
		opts.GraphScores,
		queryKind,
		meta,
		CalibratedFusionOptions{
			FusionOptions: FusionOptions{
				MaxPerFile:     opts.MaxPerFile,
				DisableFileCap: opts.DisableFileCap,
				OverrideAlpha:  opts.OverrideAlpha,
			},
			VecAbstainFloor:       opts.VecAbstainFloor,
			LexAbstainFloor:       lexAbstainFloor,
			HasExactSymbol:        opts.HasExactSymbol,
			MMRLambda:             opts.MMRLambda,
			RationaleReserveSlots: opts.RationaleReserveSlots,
			TopK:                  fuseTopK,
			NegatedTerms:          opts.NegatedTerms,
			PositiveTerms:         positiveTerms,
		},
	)

	if fused.Abstained {
		return HybridSearchResult{
			Hits:          nil,
			Abstained:     true,
			Confidence:    fused.Confidence,
			AbstainReason: fused.AbstainReason,
			RawMaxVec:     fused.RawMaxVec,
			RawMaxLex:     fused.RawMaxLex,
		}, nil
	}

	if activeReranker != nil && len(fused.Candidates) > 1 {
		rrLimit := 30
		if len(fused.Candidates) < rrLimit {
			rrLimit = len(fused.Candidates)
		}
		rrInput := make([]RerankCandidate, 0, rrLimit)
		candByID := make(map[string]FusedCandidate, rrLimit)
		for _, cand := range fused.Candidates[:rrLimit] {
			candByID[cand.ID] = cand
			ch := chunkByID[cand.ID]
			rrInput = append(rrInput, RerankCandidate{
				ID:           cand.ID,
				Title:        ch.Title,
				Body:         strings.TrimSpace(ch.ContextPrefix + "\n" + ch.BodyText),
				BaseScore:    cand.Score,
				SourceKind:   ch.SourceKind,
				NegatedTerms: opts.NegatedTerms,
			})
		}
		rrOut, rrErr := activeReranker.Rerank(ctx, query, rrInput, rrLimit)
		if rrErr != nil {
			if errors.Is(rrErr, context.Canceled) {
				return HybridSearchResult{}, rrErr
			}
		} else if len(rrOut) > 0 {
			reranked := make([]FusedCandidate, 0, len(fused.Candidates))
			used := make(map[string]bool, len(rrOut))
			for _, rc := range rrOut {
				if fc, ok := candByID[rc.ID]; ok && !used[rc.ID] {
					fc.Score = rc.BaseScore
					reranked = append(reranked, fc)
					used[rc.ID] = true
				}
			}
			for _, fc := range fused.Candidates[:rrLimit] {
				if !used[fc.ID] {
					reranked = append(reranked, fc)
				}
			}
			if len(fused.Candidates) > rrLimit {
				reranked = append(reranked, fused.Candidates[rrLimit:]...)
			}
			fused.Candidates = reranked
		}
	}
	if topK > 0 && len(fused.Candidates) > topK {
		fused.Candidates = fused.Candidates[:topK]
	}

	var missingLinkIDs []string
	for _, cand := range fused.Candidates {
		if _, ok := linksByID[cand.ID]; !ok {
			if _, hasChunk := chunkByID[cand.ID]; hasChunk {
				missingLinkIDs = append(missingLinkIDs, cand.ID)
			}
		}
	}
	if len(missingLinkIDs) > 0 {
		loadedLinks, loadedSymIDs, err := b.loadChunkLinksByIDs(ctx, missingLinkIDs)
		if err != nil {
			return HybridSearchResult{}, err
		}
		for id, ls := range loadedLinks {
			linksByID[id] = ls
		}
		for id, sids := range loadedSymIDs {
			symIDsByID[id] = sids
		}
	}

	hits := make([]HybridHit, 0, len(fused.Candidates))
	for _, cand := range fused.Candidates {
		ch, ok := chunkByID[cand.ID]
		if !ok {
			continue
		}
		hits = append(hits, HybridHit{
			Chunk:           ch,
			Score:           cand.Score,
			LexicalNorm:     cand.LexicalNorm,
			VectorNorm:      cand.VectorNorm,
			GraphNorm:       cand.GraphNorm,
			Alpha:           cand.Alpha,
			LinkedSymbolIDs: symIDsByID[cand.ID],
			Links:           linksByID[cand.ID],
		})
	}

	return HybridSearchResult{
		Hits:          hits,
		Abstained:     false,
		Confidence:    fused.Confidence,
		AbstainReason: fused.AbstainReason,
		RawMaxVec:     fused.RawMaxVec,
		RawMaxLex:     fused.RawMaxLex,
	}, nil
}

func (b *Bridge) populateChunkLinks(ctx context.Context, hits []VectorHit) error {
	if len(hits) == 0 {
		return nil
	}
	ids := make([]string, len(hits))
	chunkIdx := make(map[string]int, len(hits))
	for i, h := range hits {
		ids[i] = h.Chunk.ChunkID
		chunkIdx[h.Chunk.ChunkID] = i
	}
	linksByID, symIDsByID, err := b.loadChunkLinksByIDs(ctx, ids)
	if err != nil {
		return err
	}
	for id, idx := range chunkIdx {
		if ls := linksByID[id]; len(ls) > 0 {
			hits[idx].Links = ls
		}
		if sids := symIDsByID[id]; len(sids) > 0 {
			hits[idx].LinkedSymbolIDs = sids
		}
	}
	return nil
}

func (b *Bridge) loadChunkLinksByIDs(ctx context.Context, chunkIDs []string) (map[string][]model.ChunkSymbolLink, map[string][]string, error) {
	cleanIDs := dedupNonEmptyStrings(chunkIDs)
	if len(cleanIDs) == 0 {
		return nil, nil, nil
	}
	args := make([]any, len(cleanIDs))
	for i, id := range cleanIDs {
		args[i] = id
	}
	query := `SELECT chunk_id, symbol_id, role, weight, provenance
		FROM chunk_symbol_links
		WHERE chunk_id IN (` + sqlPlaceholders(len(args)) + `)
		ORDER BY weight DESC, symbol_id ASC, role ASC`
	rows, err := b.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("expand chunk_symbol_links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	linksByID := make(map[string][]model.ChunkSymbolLink, len(cleanIDs))
	symIDsByID := make(map[string][]string, len(cleanIDs))
	for rows.Next() {
		var l model.ChunkSymbolLink
		if err := rows.Scan(&l.ChunkID, &l.SymbolID, &l.Role, &l.Weight, &l.Provenance); err != nil {
			return nil, nil, fmt.Errorf("scan chunk_symbol_link: %w", err)
		}
		linksByID[l.ChunkID] = append(linksByID[l.ChunkID], l)
		symIDsByID[l.ChunkID] = appendUnique(symIDsByID[l.ChunkID], l.SymbolID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate chunk_symbol_links: %w", err)
	}
	return linksByID, symIDsByID, nil
}

func authorTypeToProvenance(authorType string) model.ProvenanceTier {
	switch strings.ToLower(strings.TrimSpace(authorType)) {
	case "human_verified":
		return model.TierCompilerVerified
	case "deterministic":
		return model.TierStaticFlow
	case "llm_captured":
		return model.TierASTStructural
	default:
		return 0
	}
}

func derivePositiveTerms(query string, negatedTerms []string) []string {
	negSet := make(map[string]struct{}, len(negatedTerms)*2+48)
	for _, neg := range negatedTerms {
		for _, tok := range bm25.Tokenize(neg) {
			negSet[tok] = struct{}{}
		}
		if low := strings.ToLower(strings.TrimSpace(neg)); low != "" {
			negSet[low] = struct{}{}
		}
	}
	multilingualNegMarkers := []string{
		"not", "without", "except", "excluding", "instead", "rather",
		"말고", "아님", "제외", "제외하고", "제외한", "아니라",
		"ではなく", "ではなくて", "ではない", "以外",
		"不是", "而非", "除了",
	}
	for _, marker := range multilingualNegMarkers {
		negSet[marker] = struct{}{}
		for _, tok := range bm25.Tokenize(marker) {
			negSet[tok] = struct{}{}
		}
	}
	for _, stop := range []string{
		"the", "and", "for", "with", "from", "that", "this", "are", "was", "were",
		"what", "why", "how", "when", "where", "which", "who", "does", "did",
		"can", "could", "should", "would", "into", "about", "use", "using", "than", "but",
		"에서", "으로", "부터", "까지", "하는", "되는", "하고",
		"です", "ます", "する", "から", "まで",
	} {
		negSet[stop] = struct{}{}
	}
	qTokens := bm25.Tokenize(query)
	out := make([]string, 0, len(qTokens))
	seen := make(map[string]struct{}, len(qTokens))
	for _, tok := range qTokens {
		if _, isNeg := negSet[tok]; isNeg {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

var lexCoverageStopwords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true,
	"for": true, "with": true, "from": true, "that": true, "this": true,
	"these": true, "those": true, "are": true, "is": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "am": true,
	"in": true, "on": true, "of": true, "to": true, "at": true, "by": true,
	"as": true, "it": true, "its": true, "into": true, "over": true,
	"under": true, "about": true, "than": true, "what": true, "why": true,
	"how": true, "when": true, "where": true, "which": true, "who": true,
	"whom": true, "whose": true, "does": true, "did": true, "do": true,
	"can": true, "could": true, "should": true, "would": true, "will": true,
	"shall": true, "may": true, "might": true, "must": true, "have": true,
	"has": true, "had": true, "if": true, "so": true, "no": true, "not": true,
	"without": true, "except": true, "excluding": true, "instead": true,
	"rather": true, "use": true, "using": true,
	"에서": true, "으로": true, "부터": true, "까지": true, "하는": true,
	"되는": true, "하고": true, "입니다": true, "있습니다": true,
	"말고": true, "아님": true, "제외": true, "제외하고": true, "제외한": true, "아니라": true,
	"です": true, "ます": true, "する": true, "から": true, "まで": true,
	"ではなく": true, "ではなくて": true, "ではない": true, "以外": true,
	"不是": true, "而非": true, "除了": true,
}

// dampenStrayFTS5Scores dampens single-stray-token FTS5 hits on multi-token
// ASCII queries (>= 4 meaningful tokens) by 0.25x so a lone keyword coincidence
// in a large corpus cannot override dense abstention, without penalizing
// cross-lingual CJK queries that match a single English code identifier.
func dampenStrayFTS5Scores(query string, lexScores map[string]float64, chunkByID map[string]model.VectorChunk) {
	if len(lexScores) == 0 || containsHangulOrCJK([]rune(query)) {
		return
	}
	rawTokens := bm25.Tokenize(query)
	meaningful := make([]string, 0, len(rawTokens))
	seen := make(map[string]struct{}, len(rawTokens))
	for _, tok := range rawTokens {
		if tok == "" || lexCoverageStopwords[tok] {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		meaningful = append(meaningful, tok)
	}
	if len(meaningful) < 4 {
		return
	}

	for id, score := range lexScores {
		if score <= 0 {
			continue
		}
		ch, ok := chunkByID[id]
		if !ok {
			continue
		}
		chunkText := strings.TrimSpace(ch.Title + " " + ch.ContextPrefix + " " + ch.BodyText + " " + ch.SearchTokens)
		chunkTokSet := tokenSet(bm25.Tokenize(chunkText))
		matched := 0
		for _, qt := range meaningful {
			if _, has := chunkTokSet[qt]; has {
				matched++
			}
		}
		if matched <= 1 {
			lexScores[id] = score * 0.25
		}
	}
}

// AlphaForQueryKind returns the continuous lexical-vs-vector blending weight
// alpha in [0.30, 0.85] for the given queryKind.
func AlphaForQueryKind(queryKind string) float64 {
	switch strings.ToLower(strings.TrimSpace(queryKind)) {
	case "exact", "identifier", "regex", "code", "symbol":
		return 0.85
	case "mixed", "semi_structured", "symbol_nl":
		return 0.60
	case "nl", "natural_language", "symptom", "korean", "japanese", "chinese", "cjk", "root_cause":
		return 0.30
	default:
		return 0.55
	}
}

// FuseHybridContinuousAlpha performs continuous-alpha hybrid fusion across
// lexical, vector, and graph scores using adaptive alpha(queryKind) and
// min-max normalization.
func FuseHybridContinuousAlpha(lexicalScores, vectorScores, graphScores map[string]float64, queryKind string) []FusedCandidate {
	return FuseHybridWithMeta(lexicalScores, vectorScores, graphScores, queryKind, nil, FusionOptions{})
}

// FuseHybridWithMeta performs continuous-alpha hybrid fusion with optional
// per-candidate provenance/verification boosts and per-file diversity capping.
func FuseHybridWithMeta(
	lexicalScores, vectorScores, graphScores map[string]float64,
	queryKind string,
	meta map[string]CandidateMeta,
	opts FusionOptions,
) []FusedCandidate {
	ids := collectCandidateIDs(lexicalScores, vectorScores, graphScores)
	if len(ids) == 0 {
		return nil
	}

	normLex := minMaxNormalize(lexicalScores)
	normVec := minMaxNormalize(vectorScores)
	normGraph := minMaxNormalize(graphScores)

	alpha, graphWeight, verifiedBoost, provBoost, maxPerFile := resolveFusionParams(queryKind, opts)
	candidates := scoreAndSortCandidates(ids, normLex, normVec, normGraph, alpha, graphWeight, verifiedBoost, provBoost, meta, nil, nil, 0)
	return applyFileDiversityCap(candidates, opts.DisableFileCap, maxPerFile)
}

// FuseCalibratedWithMeta performs reference-anchored hybrid fusion with dual-gate
// honest abstention, MMR diversification, per-file diversity capping, and rationale
// slot reservation so ADR/policy/incident/PR/commit chunks are not crowded out.
func FuseCalibratedWithMeta(
	lexicalScores, vectorScores, graphScores map[string]float64,
	queryKind string,
	meta map[string]CandidateMeta,
	opts CalibratedFusionOptions,
) CalibratedFusionResult {
	vecFloor := opts.VecFloor
	if vecFloor <= 0 {
		vecFloor = 0.25
	}
	vecCeil := opts.VecCeil
	if vecCeil <= 0 {
		vecCeil = 0.85
	}
	lexSat := opts.LexSaturation
	if lexSat <= 0 {
		lexSat = 4.0
	}
	vecAbstain := opts.VecAbstainFloor
	if vecAbstain <= 0 {
		vecAbstain = 0.32
	}
	lexAbstain := opts.LexAbstainFloor
	if lexAbstain <= 0 {
		lexAbstain = 0.35
	}
	mmrLambda := opts.MMRLambda
	if mmrLambda <= 0 || mmrLambda > 1 {
		mmrLambda = 0.75
	}
	rationaleSlots := opts.RationaleReserveSlots
	if rationaleSlots == 0 {
		rationaleSlots = 2
	} else if rationaleSlots < 0 {
		rationaleSlots = 0
	}
	negPenalty := opts.NegatedPenalty
	if negPenalty <= 0 || negPenalty > 1 {
		negPenalty = 0.85
	}

	rawMaxVec := maxMapScore(vectorScores)
	rawMaxLex := maxMapScore(lexicalScores)

	if !opts.HasExactSymbol && rawMaxVec < vecAbstain && rawMaxLex < lexAbstain && len(graphScores) == 0 {
		return CalibratedFusionResult{
			Candidates:    nil,
			Abstained:     true,
			Confidence:    "none",
			AbstainReason: "below_calibrated_signal_floor",
			RawMaxVec:     rawMaxVec,
			RawMaxLex:     rawMaxLex,
		}
	}

	ids := collectCandidateIDs(lexicalScores, vectorScores, graphScores)
	if len(ids) == 0 {
		return CalibratedFusionResult{
			Candidates:    nil,
			Abstained:     true,
			Confidence:    "none",
			AbstainReason: "no_candidates",
			RawMaxVec:     rawMaxVec,
			RawMaxLex:     rawMaxLex,
		}
	}

	normLex := make(map[string]float64, len(lexicalScores))
	for k, v := range lexicalScores {
		normLex[k] = scaleLexicalScore(v, lexSat)
	}
	normVec := make(map[string]float64, len(vectorScores))
	for k, v := range vectorScores {
		normVec[k] = scaleVectorScore(v, vecFloor, vecCeil)
	}
	normGraph := make(map[string]float64, len(graphScores))
	for k, v := range graphScores {
		normGraph[k] = scaleGraphScore(v)
	}

	alpha, graphWeight, verifiedBoost, provBoost, maxPerFile := resolveFusionParams(queryKind, opts.FusionOptions)
	candidates := scoreAndSortCandidates(
		ids, normLex, normVec, normGraph,
		alpha, graphWeight, verifiedBoost, provBoost, meta,
		opts.NegatedTerms, opts.PositiveTerms, negPenalty,
	)

	mmrCap := opts.TopK * 5
	if mmrCap < 100 {
		mmrCap = 100
	}
	candidates = applyMMRRerank(candidates, mmrLambda, mmrCap)
	candidates = applyFileDiversityCap(candidates, opts.DisableFileCap, maxPerFile)
	candidates = reserveRationaleSlots(candidates, rationaleSlots, opts.TopK)

	return CalibratedFusionResult{
		Candidates: candidates,
		Abstained:  false,
		Confidence: calibrateConfidence(candidates, rawMaxVec, rawMaxLex),
		RawMaxVec:  rawMaxVec,
		RawMaxLex:  rawMaxLex,
	}
}

func resolveFusionParams(queryKind string, opts FusionOptions) (alpha, graphWeight, verifiedBoost, provBoost float64, maxPerFile int) {
	alpha = AlphaForQueryKind(queryKind)
	if opts.OverrideAlpha != nil {
		alpha = clamp01(*opts.OverrideAlpha)
	}
	graphWeight = opts.GraphWeight
	if graphWeight <= 0 || graphWeight >= 1 {
		graphWeight = 0.20
	}
	verifiedBoost = opts.VerifiedBoost
	if verifiedBoost == 0 {
		verifiedBoost = 0.05
	}
	provBoost = opts.ProvenanceBoost
	if provBoost == 0 {
		provBoost = 0.03
	}
	maxPerFile = opts.MaxPerFile
	if maxPerFile <= 0 {
		maxPerFile = DefaultMaxPerFile
	}
	return alpha, graphWeight, verifiedBoost, provBoost, maxPerFile
}

type compiledTermMatcher struct {
	phrases []string
	tokens  map[string]struct{}
}

func newTermMatcher(terms []string) compiledTermMatcher {
	m := compiledTermMatcher{}
	if len(terms) == 0 {
		return m
	}
	m.tokens = make(map[string]struct{}, len(terms)*2)
	for _, raw := range terms {
		low := strings.ToLower(strings.TrimSpace(raw))
		if low == "" {
			continue
		}
		toks := bm25.Tokenize(low)
		if len(toks) > 1 {
			m.phrases = append(m.phrases, low)
		}
		for _, tok := range toks {
			m.tokens[tok] = struct{}{}
		}
		if len(toks) == 0 {
			m.phrases = append(m.phrases, low)
		}
	}
	return m
}

func (m compiledTermMatcher) empty() bool {
	return len(m.tokens) == 0 && len(m.phrases) == 0
}

func (m compiledTermMatcher) matches(textLower string, textTokens map[string]struct{}) bool {
	if m.empty() {
		return false
	}
	for _, phrase := range m.phrases {
		if strings.Contains(textLower, phrase) {
			return true
		}
	}
	for tok := range m.tokens {
		if _, ok := textTokens[tok]; ok {
			return true
		}
	}
	return false
}

func scoreAndSortCandidates(
	ids []string,
	normLex, normVec, normGraph map[string]float64,
	alpha, graphWeight, verifiedBoost, provBoost float64,
	meta map[string]CandidateMeta,
	negatedTerms, positiveTerms []string,
	negPenalty float64,
) []FusedCandidate {
	negMatcher := newTermMatcher(negatedTerms)
	posMatcher := newTermMatcher(positiveTerms)

	candidates := make([]FusedCandidate, 0, len(ids))
	for _, id := range ids {
		lx := normLex[id]
		vx := normVec[id]
		gx := normGraph[id]

		textScore := alpha*lx + (1.0-alpha)*vx
		score := (1.0-graphWeight)*textScore + graphWeight*gx

		var fp, sk string
		if m, ok := meta[id]; ok {
			fp = m.FilePath
			sk = m.SourceKind
			if m.Verified {
				score += verifiedBoost
			}
			if m.Provenance > 0 {
				score += provBoost * (float64(m.Provenance) / float64(model.TierCompilerVerified))
			}

			if m.HasNegatedTerm || (!negMatcher.empty() && m.Text != "") {
				textLower := strings.ToLower(m.Text)
				var textTokSet map[string]struct{}
				if m.Text != "" {
					toks := bm25.Tokenize(m.Text)
					textTokSet = make(map[string]struct{}, len(toks))
					for _, tok := range toks {
						textTokSet[tok] = struct{}{}
					}
				}
				matchedNeg := m.HasNegatedTerm || negMatcher.matches(textLower, textTokSet)
				if matchedNeg {
					matchedPos := !posMatcher.empty() && posMatcher.matches(textLower, textTokSet)
					if !matchedPos {
						score *= 1.0 - negPenalty
					} else {
						// Candidate mentions both positive and negated terms (e.g. contrast note):
						// apply a milder demotion than a pure homonym mismatch.
						score *= 1.0 - (negPenalty * 0.6)
					}
				}
			}
		}

		candidates = append(candidates, FusedCandidate{
			ID:          id,
			Score:       score,
			LexicalNorm: lx,
			VectorNorm:  vx,
			GraphNorm:   gx,
			Alpha:       alpha,
			FilePath:    fp,
			SourceKind:  sk,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		return candidates[i].ID < candidates[j].ID
	})
	return candidates
}

func applyFileDiversityCap(candidates []FusedCandidate, disable bool, maxPerFile int) []FusedCandidate {
	if disable || maxPerFile <= 0 {
		return candidates
	}
	fileCounts := make(map[string]int)
	filtered := make([]FusedCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.FilePath != "" {
			if fileCounts[c.FilePath] >= maxPerFile {
				continue
			}
			fileCounts[c.FilePath]++
		}
		filtered = append(filtered, c)
	}
	return filtered
}

func applyMMRRerank(candidates []FusedCandidate, lambda float64, maxItems int) []FusedCandidate {
	if len(candidates) <= 1 || lambda >= 1.0 {
		return candidates
	}
	headLen := len(candidates)
	if maxItems > 0 && headLen > maxItems {
		headLen = maxItems
	}
	remaining := make([]FusedCandidate, headLen)
	copy(remaining, candidates[:headLen])
	selected := make([]FusedCandidate, 0, len(candidates))
	selected = append(selected, remaining[0])
	remaining = remaining[1:]

	for len(remaining) > 0 {
		bestIdx := 0
		bestMMR := -1e18
		for i, cand := range remaining {
			maxSim := 0.0
			for _, sel := range selected {
				if sim := candidateSimilarity(cand, sel); sim > maxSim {
					maxSim = sim
				}
			}
			mmr := lambda*cand.Score - (1.0-lambda)*maxSim
			if mmr > bestMMR || (mmr == bestMMR && cand.ID < remaining[bestIdx].ID) {
				bestMMR = mmr
				bestIdx = i
			}
		}
		selected = append(selected, remaining[bestIdx])
		remaining = append(remaining[:bestIdx], remaining[bestIdx+1:]...)
	}
	if headLen < len(candidates) {
		selected = append(selected, candidates[headLen:]...)
	}
	return selected
}

func candidateSimilarity(a, b FusedCandidate) float64 {
	sim := 0.0
	if a.FilePath != "" && b.FilePath != "" {
		if a.FilePath == b.FilePath {
			sim = 0.85
		} else {
			dirA := filepath.Dir(a.FilePath)
			dirB := filepath.Dir(b.FilePath)
			if dirA != "." && dirA == dirB {
				sim = 0.30
			}
		}
	}
	if a.SourceKind != "" && strings.EqualFold(a.SourceKind, b.SourceKind) {
		sim += 0.15
	}
	if sim > 1.0 {
		return 1.0
	}
	return sim
}

func isRationaleSourceKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "rationale", "policy", "adr", "incident", "pr", "commit", "invariant", "decision":
		return true
	default:
		return false
	}
}

func reserveRationaleSlots(candidates []FusedCandidate, reserveSlots, topK int) []FusedCandidate {
	if len(candidates) == 0 {
		return candidates
	}
	if reserveSlots <= 0 {
		if topK > 0 && len(candidates) > topK {
			return candidates[:topK]
		}
		return candidates
	}

	// Protect rationale/policy/adr/incident/pr/commit chunks strictly inside
	// min(horizon, 5) so Recall@5 and compact context packs always retain active
	// constraints and rationales even when TopK is 10+.
	horizon := topK
	if horizon <= 0 || horizon > 5 {
		horizon = 5
	}
	if horizon > len(candidates) {
		horizon = len(candidates)
	}
	effectiveReserve := reserveSlots
	if effectiveReserve > horizon {
		effectiveReserve = horizon
	}

	inHorizon := 0
	for i := 0; i < horizon; i++ {
		if isRationaleSourceKind(candidates[i].SourceKind) {
			inHorizon++
		}
	}
	if inHorizon >= effectiveReserve {
		if topK > 0 && len(candidates) > topK {
			return candidates[:topK]
		}
		return candidates
	}

	needed := effectiveReserve - inHorizon
	promotedIdx := make(map[int]bool, needed)
	promoted := make([]FusedCandidate, 0, needed)
	for i := horizon; i < len(candidates) && len(promoted) < needed; i++ {
		if isRationaleSourceKind(candidates[i].SourceKind) {
			promotedIdx[i] = true
			promoted = append(promoted, candidates[i])
		}
	}
	if len(promoted) == 0 {
		if topK > 0 && len(candidates) > topK {
			return candidates[:topK]
		}
		return candidates
	}

	// Evict the lowest-ranked non-rationale items from the top horizon to make room.
	evictIdx := make(map[int]bool, len(promoted))
	toEvict := len(promoted)
	for i := horizon - 1; i >= 0 && toEvict > 0; i-- {
		if !isRationaleSourceKind(candidates[i].SourceKind) {
			evictIdx[i] = true
			toEvict--
		}
	}

	out := make([]FusedCandidate, 0, len(candidates))
	var evicted []FusedCandidate
	for i := 0; i < horizon; i++ {
		if evictIdx[i] {
			evicted = append(evicted, candidates[i])
			continue
		}
		out = append(out, candidates[i])
	}
	out = append(out, promoted...)
	out = append(out, evicted...)
	for i := horizon; i < len(candidates); i++ {
		if !promotedIdx[i] {
			out = append(out, candidates[i])
		}
	}
	if topK > 0 && len(out) > topK {
		return out[:topK]
	}
	return out
}

func calibrateConfidence(candidates []FusedCandidate, rawMaxVec, rawMaxLex float64) string {
	if len(candidates) == 0 {
		return "none"
	}
	top := candidates[0]
	maxChan := top.VectorNorm
	if top.LexicalNorm > maxChan {
		maxChan = top.LexicalNorm
	}
	if top.GraphNorm > maxChan {
		maxChan = top.GraphNorm
	}
	if top.Score >= 0.50 || (top.Score >= 0.40 && maxChan >= 0.65) || (rawMaxVec >= 0.75 && rawMaxLex >= 4.0) {
		return "high"
	}
	if top.Score >= 0.22 || maxChan >= 0.35 || rawMaxVec >= 0.50 || rawMaxLex >= 2.0 {
		return "medium"
	}
	return "low"
}

func maxMapScore(scores map[string]float64) float64 {
	if len(scores) == 0 {
		return 0
	}
	first := true
	var maxVal float64
	for _, v := range scores {
		if first || v > maxVal {
			maxVal = v
			first = false
		}
	}
	return maxVal
}

func scaleVectorScore(v, floor, ceil float64) float64 {
	if ceil <= floor {
		if v >= ceil {
			return 1.0
		}
		return 0.0
	}
	return clamp01((v - floor) / (ceil - floor))
}

func scaleLexicalScore(v, sat float64) float64 {
	if v <= 0 {
		return 0.0
	}
	if sat <= 0 {
		return 1.0
	}
	return v / (v + sat)
}

func scaleGraphScore(v float64) float64 {
	if v <= 0 {
		return 0.0
	}
	if v <= 1.0 {
		return v
	}
	return v / (v + 1.0)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

var (
	reConstraintNum = regexp.MustCompile(`(?i)(?:domain\s+)?(?:constraint|invariant)\s*#(\d+)`)
	reADRNum        = regexp.MustCompile(`(?i)\bADR[-#\s]*(\d+)`)
	reMarker        = regexp.MustCompile(`(?i)\b(constraint|invariant|do\s+not\s+delete|never\s+delete|must\s+not|do\s+not\s+remove|rationale|adr[-\s#]*\d+)\b|(?:주의|금지|제약|불변|이유|절대|制約|禁止|理由|注意|约束|原因)`)
)

type commentBlock struct {
	startLine int
	endLine   int
	text      string
}

// ExtractDocConstraintsFromSource scans source content for explicit CONSTRAINT,
// INVARIANT, DO NOT DELETE / NEVER DELETE, RATIONALE, and ADR doc-comment
// blocks, linking them to adjacent or enclosing symbols with role="constrains"
// and verified=true.
func ExtractDocConstraintsFromSource(filePath string, content []byte, symbols []model.Symbol) ([]model.VectorChunk, []model.ChunkSymbolLink) {
	if len(content) == 0 || len(symbols) == 0 {
		return nil, nil
	}
	blocks := parseCommentBlocks(string(content))
	if len(blocks) == 0 {
		return nil, nil
	}

	lang := detectLanguage(filePath, symbols)
	chunkMap := make(map[string]*model.VectorChunk)
	var chunkOrder []string
	linkSeen := make(map[string]struct{})
	var links []model.ChunkSymbolLink

	for _, blk := range blocks {
		if !reMarker.MatchString(blk.text) {
			continue
		}
		matchedSyms := matchSymbolsForComment(blk, symbols)
		if len(matchedSyms) == 0 {
			continue
		}

		chunkID, title, sourceKind := deriveConstraintIdentity(filePath, blk)
		ch, exists := chunkMap[chunkID]
		if !exists {
			ch = &model.VectorChunk{
				ChunkID:    chunkID,
				SourceKind: sourceKind,
				Language:   lang,
				Title:      title,
				BodyText:   blk.text,
				Verified:   true,
			}
			chunkMap[chunkID] = ch
			chunkOrder = append(chunkOrder, chunkID)
		} else {
			ch.BodyText = mergeUniqueTextLines(ch.BodyText, blk.text)
		}

		for _, sym := range matchedSyms {
			if sym.SymbolID == "" {
				continue
			}
			key := chunkID + "\x00" + sym.SymbolID + "\x00constrains"
			if _, dup := linkSeen[key]; dup {
				continue
			}
			linkSeen[key] = struct{}{}
			links = append(links, model.ChunkSymbolLink{
				ChunkID:    chunkID,
				SymbolID:   sym.SymbolID,
				Role:       "constrains",
				Weight:     1.0,
				Provenance: "deterministic",
			})
		}
	}

	chunks := make([]model.VectorChunk, 0, len(chunkOrder))
	for _, id := range chunkOrder {
		chunks = append(chunks, *chunkMap[id])
	}
	return chunks, links
}

func parseCommentBlocks(src string) []commentBlock {
	lines := strings.Split(src, "\n")
	var blocks []commentBlock

	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])

		// Single-line comment run (// or #).
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
			prefix := "//"
			if strings.HasPrefix(trimmed, "#") {
				prefix = "#"
			}
			start := i + 1
			var body []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !strings.HasPrefix(t, prefix) {
					break
				}
				cleaned := strings.TrimSpace(strings.TrimPrefix(t, prefix))
				if cleaned != "" {
					body = append(body, cleaned)
				}
				i++
			}
			if len(body) > 0 {
				blocks = append(blocks, commentBlock{
					startLine: start,
					endLine:   i,
					text:      strings.Join(body, "\n"),
				})
			}
			continue
		}

		// Block comment /* ... */.
		if idx := strings.Index(trimmed, "/*"); idx >= 0 {
			start := i + 1
			var body []string
			for i < len(lines) {
				line := lines[i]
				if start == i+1 {
					if pos := strings.Index(line, "/*"); pos >= 0 {
						line = line[pos+2:]
					}
				}
				endPos := strings.Index(line, "*/")
				if endPos >= 0 {
					line = line[:endPos]
				}
				cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
				if cleaned != "" {
					body = append(body, cleaned)
				}
				i++
				if endPos >= 0 {
					break
				}
			}
			if len(body) > 0 {
				blocks = append(blocks, commentBlock{
					startLine: start,
					endLine:   i,
					text:      strings.Join(body, "\n"),
				})
			}
			continue
		}

		i++
	}
	return blocks
}

func matchSymbolsForComment(blk commentBlock, symbols []model.Symbol) []model.Symbol {
	// 1. Doc comment immediately preceding symbol start line (allowing up to 1 blank/annotation line).
	var preceded []model.Symbol
	bestDist := 3
	for _, s := range symbols {
		if s.StartLine <= 0 {
			continue
		}
		dist := s.StartLine - blk.endLine
		if dist >= 1 && dist <= 2 {
			if dist < bestDist {
				bestDist = dist
				preceded = []model.Symbol{s}
			} else if dist == bestDist {
				preceded = append(preceded, s)
			}
		}
	}
	if len(preceded) > 0 {
		return preceded
	}

	// 2. Inline or body comment enclosed inside symbol [StartLine, EndLine];
	// pick the narrowest enclosing symbol so method comments attach to the method.
	var enclosing []model.Symbol
	bestSpan := int(^uint(0) >> 1)
	for _, s := range symbols {
		if s.StartLine <= 0 || s.EndLine < s.StartLine {
			continue
		}
		if blk.startLine >= s.StartLine && blk.endLine <= s.EndLine {
			span := s.EndLine - s.StartLine
			if span < bestSpan {
				bestSpan = span
				enclosing = []model.Symbol{s}
			} else if span == bestSpan {
				enclosing = append(enclosing, s)
			}
		}
	}
	return enclosing
}

func deriveConstraintIdentity(filePath string, blk commentBlock) (chunkID, title, sourceKind string) {
	if m := reConstraintNum.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "domain:#" + num, "Domain Constraint #" + num, "invariant"
	}
	if m := reADRNum.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "adr:#" + num, "ADR #" + num, "adr"
	}
	cleanPath := filepath.ToSlash(strings.TrimSpace(filePath))
	if cleanPath == "" {
		cleanPath = "source"
	}
	firstLine := strings.SplitN(blk.text, "\n", 2)[0]
	if len(firstLine) > 80 {
		firstLine = firstLine[:80]
	}
	return fmt.Sprintf("invariant:%s:%d", cleanPath, blk.startLine), firstLine, "invariant"
}

func detectLanguage(filePath string, symbols []model.Symbol) string {
	for _, s := range symbols {
		if s.Language != "" {
			return s.Language
		}
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return "go"
	case ".py":
		return "py"
	case ".ts", ".tsx":
		return "ts"
	case ".js", ".jsx":
		return "js"
	case ".rs":
		return "rs"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	case ".sol":
		return "sol"
	default:
		return ""
	}
}

func mergeUniqueTextLines(existing, addition string) string {
	seen := make(map[string]struct{})
	var merged []string
	for _, src := range []string{existing, addition} {
		for _, line := range strings.Split(src, "\n") {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			merged = append(merged, line)
		}
	}
	return strings.Join(merged, "\n")
}

func collectCandidateIDs(maps ...map[string]float64) []string {
	seen := make(map[string]struct{})
	var ids []string
	for _, m := range maps {
		for id := range m {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func minMaxNormalize(scores map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(scores))
	if len(scores) == 0 {
		return out
	}
	first := true
	var minVal, maxVal float64
	for _, v := range scores {
		if first {
			minVal, maxVal = v, v
			first = false
			continue
		}
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	span := maxVal - minVal
	if span == 0 {
		for k, v := range scores {
			if v > 0 {
				out[k] = 1.0
			} else {
				out[k] = 0.0
			}
		}
		return out
	}
	for k, v := range scores {
		out[k] = (v - minVal) / span
	}
	return out
}

func dedupNonEmptyStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func appendUnique(slice []string, item string) []string {
	for _, existing := range slice {
		if existing == item {
			return slice
		}
	}
	return append(slice, item)
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	out := make([]byte, 0, 2*n-1)
	out = append(out, '?')
	for i := 1; i < n; i++ {
		out = append(out, ',', '?')
	}
	return string(out)
}

func isQuarantinedChunk(ch model.VectorChunk) bool {
	return ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) ||
		ch.AuthorType == string(sanitizer.TrustQuarantinedUntrusted)
}
