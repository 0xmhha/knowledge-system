package vector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	defaultEmbedBatchSize = 32
	defaultRRFK           = 60.0
)

// Option configures a Builder.
type Option func(*Builder)

// ProjectReport summarizes vector projection work performed by ProjectFromGraph
// or ProjectDelta.
type ProjectReport struct {
	ViewGen           int64
	SymbolsProcessed  int
	ChunksWritten     int
	ChunksQuarantined int
	ChunksDeleted     int64
	LinksWritten      int
	LinksPurged       int64
	DriftMarked       int64
	OrphansMarked     int64
	Duration          time.Duration
}

// SearchOptions configures Builder.SearchHybrid.
type SearchOptions struct {
	TopK              int
	SourceKinds       []string
	VerifiedOnly      bool
	AsOfUnix          int64
	IncludeSuperseded bool
	Stage1Limit       int
	FTSLimit          int
	RRFK              float64
	Reranker          spi.Reranker
}

// SearchHit pairs a matched VectorChunk with its fused RRF/reranked score and
// per-channel diagnostics.
type SearchHit struct {
	Chunk       model.VectorChunk
	Score       float64
	DenseScore  float64
	FTSScore    float64
	RerankScore float64
}

// Builder projects graph symbols into sanitized, quantized VectorChunks and
// serves two-stage INT8+FP32 + FTS5 RRF hybrid search strictly through L0 SPI ports.
type Builder struct {
	graphReader spi.GraphReader
	vectorStore spi.VectorStore
	chunker     spi.Chunker
	embedder    spi.Embedder
	sanitizer   *sanitizer.Sanitizer
	reranker    spi.Reranker

	slabMu     sync.RWMutex
	slabs      []spi.VectorChunkSlab
	slabLoaded bool
	slabDirty  bool
}

// WithGraphReader sets the spi.GraphReader used to project symbols and source context.
func WithGraphReader(g spi.GraphReader) Option {
	return func(b *Builder) {
		b.graphReader = g
	}
}

// WithVectorStore sets the required spi.VectorStore backend.
func WithVectorStore(v spi.VectorStore) Option {
	return func(b *Builder) {
		b.vectorStore = v
	}
}

// WithChunker sets a custom spi.Chunker (defaults to NewDefaultGraphChunker()).
func WithChunker(c spi.Chunker) Option {
	return func(b *Builder) {
		b.chunker = c
	}
}

// WithEmbedder sets the spi.Embedder (defaults to NewLocalHashEmbedder(DefaultDims)).
func WithEmbedder(e spi.Embedder) Option {
	return func(b *Builder) {
		b.embedder = e
	}
}

// WithSanitizer sets the anti-poisoning Sanitizer (defaults to sanitizer.Default()).
func WithSanitizer(s *sanitizer.Sanitizer) Option {
	return func(b *Builder) {
		b.sanitizer = s
	}
}

// WithReranker attaches an optional post-fusion spi.Reranker.
func WithReranker(r spi.Reranker) Option {
	return func(b *Builder) {
		b.reranker = r
	}
}

// NewBuilder constructs a Builder and validates required dependencies.
func NewBuilder(opts ...Option) (*Builder, error) {
	b := &Builder{
		slabDirty: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if b.vectorStore == nil {
		return nil, errors.New("vector.NewBuilder: VectorStore is required (use WithVectorStore)")
	}
	if b.chunker == nil {
		b.chunker = NewDefaultGraphChunker()
	}
	if b.embedder == nil {
		b.embedder = NewLocalHashEmbedder(DefaultDims)
	}
	if b.sanitizer == nil {
		b.sanitizer = sanitizer.Default()
	}
	return b, nil
}

// InvalidateSlab marks the cached in-memory INT8 slab dirty so the next search
// reloads slabs from VectorStore.
func (b *Builder) InvalidateSlab() {
	b.slabMu.Lock()
	b.slabDirty = true
	b.slabMu.Unlock()
}

// ProjectFromGraph reads symbols, 1-hop callers/callees, and source bodies from
// GraphReader for viewGen, chunks and sanitizes them, batch-embeds clean chunks,
// quantizes INT8 vectors, writes VectorChunks + ChunkSymbolLinks, rebuilds FTS,
// and refreshes the in-memory INT8 slab cache.
func (b *Builder) ProjectFromGraph(ctx context.Context, viewGen int64) (ProjectReport, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if b.graphReader == nil {
		return ProjectReport{}, errors.New("vector.ProjectFromGraph: GraphReader is required (use WithGraphReader)")
	}
	if viewGen <= 0 {
		active, err := b.graphReader.ActiveViewGen()
		if err != nil {
			return ProjectReport{}, fmt.Errorf("vector.ProjectFromGraph: active view_gen: %w", err)
		}
		viewGen = active
	}
	if viewGen <= 0 {
		return ProjectReport{}, errors.New("vector.ProjectFromGraph: no active view_gen")
	}

	syms, err := b.graphReader.ListSymbols(viewGen)
	if err != nil {
		return ProjectReport{}, fmt.Errorf("vector.ProjectFromGraph: list symbols: %w", err)
	}
	blobs, err := b.graphReader.ListFileBlobs(viewGen)
	if err != nil {
		return ProjectReport{}, fmt.Errorf("vector.ProjectFromGraph: list file_blobs: %w", err)
	}

	blobByID, blobByPath := indexFileBlobs(blobs)
	rep := ProjectReport{ViewGen: viewGen}

	chunks, links, quarantined, processed, err := b.buildSymbolChunks(ctx, viewGen, syms, blobByID, blobByPath)
	if err != nil {
		return rep, err
	}
	rep.SymbolsProcessed = processed
	rep.ChunksQuarantined = quarantined

	if err := b.embedAndPersist(ctx, chunks, links); err != nil {
		return rep, err
	}
	rep.ChunksWritten = len(chunks)
	rep.LinksWritten = len(links)

	if err := b.vectorStore.RebuildVectorChunksFTS(); err != nil {
		return rep, fmt.Errorf("vector.ProjectFromGraph: rebuild FTS: %w", err)
	}
	if err := b.refreshSlabs(); err != nil {
		return rep, fmt.Errorf("vector.ProjectFromGraph: refresh slabs: %w", err)
	}
	rep.Duration = time.Since(start)
	return rep, nil
}

// ProjectDelta incrementally synchronizes VectorStore from a GraphDelta (plus
// optional DocDelta/GitDelta metadata). Cold deltas delegate to ProjectFromGraph.
func (b *Builder) ProjectDelta(ctx context.Context, delta spi.GraphDelta, _ spi.DocDelta, _ spi.GitDelta) (ProjectReport, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if delta.IsCold {
		return b.ProjectFromGraph(ctx, delta.ViewGen)
	}

	rep := ProjectReport{ViewGen: delta.ViewGen}

	for _, delPath := range delta.DeletedFiles {
		norm := filepath.ToSlash(strings.TrimSpace(delPath))
		if norm == "" {
			continue
		}
		n, err := b.vectorStore.DeleteDeterministicVectorChunksByPathAndKinds(norm, []string{"code"})
		if err != nil {
			return rep, fmt.Errorf("vector.ProjectDelta: delete chunks for %q: %w", norm, err)
		}
		rep.ChunksDeleted += n
	}

	for _, delSymID := range delta.DeletedSymbolIDs {
		if delSymID == "" {
			continue
		}
		n, err := b.vectorStore.MarkDriftOrphanedBySymbol(delSymID)
		if err != nil {
			return rep, fmt.Errorf("vector.ProjectDelta: mark orphaned %q: %w", delSymID, err)
		}
		rep.OrphansMarked += n
	}

	var blobByID map[int64]model.FileBlob
	var blobByPath map[string]model.FileBlob
	if b.graphReader != nil && delta.ViewGen > 0 && (len(delta.UpdatedSymbols) > 0 || len(delta.AddedSymbols) > 0) {
		blobs, err := b.graphReader.ListFileBlobs(delta.ViewGen)
		if err != nil {
			return rep, fmt.Errorf("vector.ProjectDelta: list file_blobs: %w", err)
		}
		blobByID, blobByPath = indexFileBlobs(blobs)
	}

	for _, sym := range delta.UpdatedSymbols {
		if sym.SymbolID == "" {
			continue
		}
		body := strings.TrimSpace(b.resolveSymbolBody(delta.ViewGen, sym, blobByID, blobByPath))
		if body == "" {
			body = strings.TrimSpace(sym.Signature)
		}
		if body == "" {
			continue
		}
		bodyHash := sha256HexString(body)
		n, err := b.vectorStore.MarkDriftSuspectBySymbol(sym.SymbolID, bodyHash)
		if err != nil {
			return rep, fmt.Errorf("vector.ProjectDelta: mark suspect %q: %w", sym.SymbolID, err)
		}
		rep.DriftMarked += n
	}

	toRechunk := make([]model.Symbol, 0, len(delta.AddedSymbols)+len(delta.UpdatedSymbols))
	toRechunk = append(toRechunk, delta.AddedSymbols...)
	toRechunk = append(toRechunk, delta.UpdatedSymbols...)

	if len(toRechunk) > 0 {
		chunks, links, quarantined, processed, err := b.buildSymbolChunks(ctx, delta.ViewGen, toRechunk, blobByID, blobByPath)
		if err != nil {
			return rep, err
		}
		rep.SymbolsProcessed = processed
		rep.ChunksQuarantined = quarantined
		if err := b.embedAndPersist(ctx, chunks, links); err != nil {
			return rep, err
		}
		rep.ChunksWritten = len(chunks)
		rep.LinksWritten = len(links)
	}

	if delta.ViewGen > 0 {
		purged, err := b.vectorStore.PurgeDanglingChunkSymbolLinks(delta.ViewGen)
		if err != nil {
			return rep, fmt.Errorf("vector.ProjectDelta: purge dangling links: %w", err)
		}
		rep.LinksPurged = purged
	}
	if err := b.vectorStore.RebuildVectorChunksFTS(); err != nil {
		return rep, fmt.Errorf("vector.ProjectDelta: rebuild FTS: %w", err)
	}
	b.InvalidateSlab()
	rep.Duration = time.Since(start)
	return rep, nil
}

// SearchHybrid executes two-stage INT8 slab scan + FP32 cosine rescore paired
// with FTS5 lexical search, combines them via Reciprocal Rank Fusion (RRF), and
// optionally applies an spi.Reranker. Quarantined chunks are always excluded.
func (b *Builder) SearchHybrid(ctx context.Context, query string, opts SearchOptions) ([]SearchHit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}

	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	stage1Limit := opts.Stage1Limit
	if stage1Limit <= 0 {
		stage1Limit = max(64, topK*8)
	}
	ftsLimit := opts.FTSLimit
	if ftsLimit <= 0 {
		ftsLimit = max(60, topK*6)
	}
	rrfK := opts.RRFK
	if rrfK <= 0 {
		rrfK = defaultRRFK
	}

	qVec, err := b.embedQuery(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("vector.SearchHybrid: embed query: %w", err)
	}

	denseRanked, chunkByID, err := b.denseSearch(ctx, qVec, opts, stage1Limit)
	if err != nil {
		return nil, err
	}

	ftsHits, err := b.vectorStore.SearchVectorChunksFTS(query, spi.VectorChunkSearchFilter{
		SourceKinds:       opts.SourceKinds,
		VerifiedOnly:      opts.VerifiedOnly,
		AsOfUnix:          opts.AsOfUnix,
		IncludeSuperseded: opts.IncludeSuperseded,
		Limit:             ftsLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("vector.SearchHybrid: FTS search: %w", err)
	}

	var ftsMissing []string
	ftsScoreByID := make(map[string]float64, len(ftsHits))
	ftsOrder := make([]string, 0, len(ftsHits))
	for _, fh := range ftsHits {
		if fh.ChunkID == "" {
			continue
		}
		if _, dup := ftsScoreByID[fh.ChunkID]; !dup {
			ftsOrder = append(ftsOrder, fh.ChunkID)
		}
		ftsScoreByID[fh.ChunkID] = fh.Score
		if _, ok := chunkByID[fh.ChunkID]; !ok {
			ftsMissing = append(ftsMissing, fh.ChunkID)
		}
	}
	if len(ftsMissing) > 0 {
		hydrated, err := b.vectorStore.GetVectorChunksByIDs(ftsMissing)
		if err != nil {
			return nil, fmt.Errorf("vector.SearchHybrid: hydrate FTS chunks: %w", err)
		}
		for _, ch := range hydrated {
			if isQuarantined(ch) || !matchesChunkFilters(ch, opts) {
				delete(ftsScoreByID, ch.ChunkID)
				continue
			}
			chunkByID[ch.ChunkID] = ch
		}
	}

	// Build dense scores for FTS-only hydrated chunks if FP32 vectors are available.
	denseScoreByID := make(map[string]float64, len(denseRanked))
	for _, dh := range denseRanked {
		denseScoreByID[dh.id] = dh.score
	}

	// Reciprocal Rank Fusion over dense and FTS rankings.
	rrfScores := make(map[string]float64, len(chunkByID))
	for rank, dh := range denseRanked {
		if _, ok := chunkByID[dh.id]; !ok {
			continue
		}
		rrfScores[dh.id] += 1.0 / (rrfK + float64(rank+1))
	}
	ftsRank := 0
	for _, id := range ftsOrder {
		if _, ok := chunkByID[id]; !ok {
			continue
		}
		if _, keep := ftsScoreByID[id]; !keep {
			continue
		}
		ftsRank++
		rrfScores[id] += 1.0 / (rrfK + float64(ftsRank))
	}

	hits := make([]SearchHit, 0, len(rrfScores))
	for id, score := range rrfScores {
		ch := chunkByID[id]
		if isQuarantined(ch) {
			continue
		}
		hits = append(hits, SearchHit{
			Chunk:      ch,
			Score:      score,
			DenseScore: denseScoreByID[id],
			FTSScore:   ftsScoreByID[id],
		})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Chunk.ChunkID < hits[j].Chunk.ChunkID
	})

	reranker := opts.Reranker
	if reranker == nil {
		reranker = b.reranker
	}
	if reranker != nil && len(hits) > 1 {
		limit := min(len(hits), max(topK*3, 20))
		cands := make([]spi.RerankCandidate, limit)
		hitByID := make(map[string]SearchHit, limit)
		for i := 0; i < limit; i++ {
			h := hits[i]
			hitByID[h.Chunk.ChunkID] = h
			cands[i] = spi.RerankCandidate{
				ChunkID: h.Chunk.ChunkID,
				Text:    h.Chunk.BodyText,
				Title:   h.Chunk.Title,
				Score:   h.Score,
			}
		}
		reranked, err := reranker.Rerank(ctx, query, cands)
		if err != nil {
			return nil, fmt.Errorf("vector.SearchHybrid: rerank: %w", err)
		}
		reordered := make([]SearchHit, 0, len(hits))
		used := make(map[string]bool, len(reranked))
		for _, rc := range reranked {
			if h, ok := hitByID[rc.ChunkID]; ok && !used[rc.ChunkID] {
				used[rc.ChunkID] = true
				h.RerankScore = rc.Score
				h.Score = rc.Score
				reordered = append(reordered, h)
			}
		}
		for _, h := range hits {
			if !used[h.Chunk.ChunkID] {
				reordered = append(reordered, h)
			}
		}
		hits = reordered
	}

	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

type scoredID struct {
	id    string
	score float64
}

func (b *Builder) denseSearch(ctx context.Context, qVec []float32, opts SearchOptions, stage1Limit int) ([]scoredID, map[string]model.VectorChunk, error) {
	chunkByID := make(map[string]model.VectorChunk)
	if len(qVec) == 0 {
		return nil, chunkByID, nil
	}
	slabs, err := b.loadSlabs()
	if err != nil {
		return nil, nil, fmt.Errorf("vector.SearchHybrid: load slabs: %w", err)
	}
	if len(slabs) == 0 {
		return nil, chunkByID, nil
	}

	qInt8, qScale := QuantizeINT8(qVec)
	var kindSet map[string]struct{}
	if len(opts.SourceKinds) > 0 {
		kindSet = make(map[string]struct{}, len(opts.SourceKinds))
		for _, k := range opts.SourceKinds {
			kindSet[k] = struct{}{}
		}
	}

	var stage1 []scoredID
	var fallbackIDs []string
	for _, sl := range slabs {
		if !slabEligible(sl, kindSet, opts) {
			continue
		}
		if len(sl.VecInt8) == len(qInt8) && sl.VecScale > 0 {
			sim := CosineINT8(qInt8, qScale, sl.VecInt8, sl.VecScale)
			stage1 = append(stage1, scoredID{id: sl.ChunkID, score: float64(sim)})
		} else if len(sl.VecInt8) == 0 && (sl.Dims == 0 || sl.Dims == len(qVec)) {
			fallbackIDs = append(fallbackIDs, sl.ChunkID)
		}
	}
	if len(stage1) == 0 && len(fallbackIDs) == 0 {
		return nil, chunkByID, nil
	}

	sort.Slice(stage1, func(i, j int) bool {
		if stage1[i].score != stage1[j].score {
			return stage1[i].score > stage1[j].score
		}
		return stage1[i].id < stage1[j].id
	})
	if len(stage1) > stage1Limit {
		stage1 = stage1[:stage1Limit]
	}

	ids := make([]string, 0, len(stage1)+len(fallbackIDs))
	for _, c := range stage1 {
		ids = append(ids, c.id)
	}
	ids = append(ids, fallbackIDs...)

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	hydrated, err := b.vectorStore.GetVectorChunksByIDs(ids)
	if err != nil {
		return nil, nil, fmt.Errorf("vector.SearchHybrid: hydrate stage2 chunks: %w", err)
	}

	denseHits := make([]scoredID, 0, len(hydrated))
	for _, ch := range hydrated {
		if isQuarantined(ch) || !matchesChunkFilters(ch, opts) {
			continue
		}
		var score float64
		if len(ch.VecF32) > 0 {
			score = float64(CosineFP32(qVec, ch.VecF32))
		} else if len(ch.VecInt8) == len(qInt8) && ch.VecScale > 0 {
			score = float64(CosineINT8(qInt8, qScale, ch.VecInt8, ch.VecScale))
		}
		chunkByID[ch.ChunkID] = ch
		denseHits = append(denseHits, scoredID{id: ch.ChunkID, score: score})
	}
	sort.Slice(denseHits, func(i, j int) bool {
		if denseHits[i].score != denseHits[j].score {
			return denseHits[i].score > denseHits[j].score
		}
		return denseHits[i].id < denseHits[j].id
	})
	return denseHits, chunkByID, nil
}

func (b *Builder) buildSymbolChunks(
	ctx context.Context,
	viewGen int64,
	syms []model.Symbol,
	blobByID map[int64]model.FileBlob,
	blobByPath map[string]model.FileBlob,
) (chunks []model.VectorChunk, links []model.ChunkSymbolLink, quarantined int, processed int, err error) {
	for _, sym := range syms {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, 0, err
		}
		if sym.SymbolID == "" || sym.Layer == model.LayerOutside {
			continue
		}
		if sym.Kind == "file" || sym.Kind == "module" {
			continue
		}
		processed++

		var callers, callees []string
		if b.graphReader != nil && viewGen > 0 && sym.SymPK != 0 {
			if cList, cErr := b.graphReader.GetCallers(viewGen, sym.SymPK, true, 16); cErr == nil {
				for _, se := range cList {
					callers = append(callers, neighborLabel(se.Symbol))
				}
			}
			if eList, eErr := b.graphReader.GetCallees(viewGen, sym.SymPK, true, 16); eErr == nil {
				for _, se := range eList {
					callees = append(callees, neighborLabel(se.Symbol))
				}
			}
		}

		body := b.resolveSymbolBody(viewGen, sym, blobByID, blobByPath)
		emitted, cErr := b.chunker.ChunkSymbol(ctx, spi.ChunkInput{
			Symbol:     sym,
			FilePath:   sym.FilePath,
			SourceBody: body,
			Callers:    callers,
			Callees:    callees,
			ViewGen:    viewGen,
		})
		if cErr != nil {
			return nil, nil, 0, 0, fmt.Errorf("vector: chunk symbol %q: %w", sym.SymbolID, cErr)
		}

		for _, ch := range emitted {
			if ch.ChunkID == "" {
				continue
			}
			ch.Verified = false
			if ch.SourceKind == "" {
				ch.SourceKind = "code"
			}
			if ch.AuthorType == "" {
				ch.AuthorType = string(sanitizer.TrustDeterministicUnreviewed)
			}
			if ch.DriftStatus == "" {
				ch.DriftStatus = "fresh"
			}

			scanRes := b.sanitizer.ScanFields(ch.Title, ch.ContextPrefix, ch.BodyText)
			if scanRes.Blocked || scanRes.HasControlSpoofing {
				ch.DriftStatus = string(sanitizer.TrustQuarantinedUntrusted)
				ch.AuthorType = string(sanitizer.TrustQuarantinedUntrusted)
				ch.Verified = false
				quarantined++
			}

			chunks = append(chunks, ch)
			links = append(links, model.ChunkSymbolLink{
				ChunkID:    ch.ChunkID,
				SymbolID:   sym.SymbolID,
				Role:       "defines",
				Weight:     1.0,
				Provenance: "deterministic",
			})
		}
	}
	return chunks, links, quarantined, processed, nil
}

func (b *Builder) embedAndPersist(ctx context.Context, chunks []model.VectorChunk, links []model.ChunkSymbolLink) error {
	if len(chunks) == 0 && len(links) == 0 {
		return nil
	}
	var cleanIdx []int
	var cleanTexts []string
	for i, ch := range chunks {
		if isQuarantined(ch) {
			continue
		}
		if len(ch.VecF32) == 0 {
			cleanIdx = append(cleanIdx, i)
			cleanTexts = append(cleanTexts, strings.TrimSpace(ch.Title+"\n"+ch.BodyText))
		}
	}

	for start := 0; start < len(cleanTexts); start += defaultEmbedBatchSize {
		end := min(start+defaultEmbedBatchSize, len(cleanTexts))
		vecs, err := b.embedder.EmbedBatch(ctx, cleanTexts[start:end])
		if err != nil {
			return fmt.Errorf("vector: embed batch: %w", err)
		}
		if len(vecs) != end-start {
			return fmt.Errorf("vector: embed batch returned %d vectors for %d inputs", len(vecs), end-start)
		}
		for j, vec := range vecs {
			idx := cleanIdx[start+j]
			chunks[idx].VecF32 = vec
			chunks[idx].Dims = len(vec)
			if chunks[idx].EmbedModel == "" {
				chunks[idx].EmbedModel = b.embedder.ModelName()
			}
			chunks[idx].VecInt8, chunks[idx].VecScale = QuantizeINT8(vec)
		}
	}

	for i := range chunks {
		if len(chunks[i].VecF32) > 0 && len(chunks[i].VecInt8) == 0 {
			chunks[i].VecInt8, chunks[i].VecScale = QuantizeINT8(chunks[i].VecF32)
		}
		if chunks[i].Dims == 0 && len(chunks[i].VecF32) > 0 {
			chunks[i].Dims = len(chunks[i].VecF32)
		}
		if chunks[i].EmbedModel == "" {
			chunks[i].EmbedModel = b.embedder.ModelName()
		}
	}

	if len(chunks) > 0 {
		if err := b.vectorStore.InsertVectorChunks(chunks); err != nil {
			return fmt.Errorf("vector: insert chunks: %w", err)
		}
	}
	if len(links) > 0 {
		if err := b.vectorStore.InsertChunkSymbolLinks(links); err != nil {
			return fmt.Errorf("vector: insert links: %w", err)
		}
	}
	return nil
}

func (b *Builder) resolveSymbolBody(
	viewGen int64,
	sym model.Symbol,
	blobByID map[int64]model.FileBlob,
	blobByPath map[string]model.FileBlob,
) string {
	if sym.StartLine > 0 && sym.EndLine >= sym.StartLine {
		if fb, ok := blobByID[sym.FileID]; ok && len(fb.Content) > 0 {
			if body := sliceBlobLines(fb, sym.StartLine, sym.EndLine); body != "" {
				return body
			}
		}
		if norm := filepath.ToSlash(strings.TrimSpace(sym.FilePath)); norm != "" {
			if fb, ok := blobByPath[norm]; ok && len(fb.Content) > 0 {
				if body := sliceBlobLines(fb, sym.StartLine, sym.EndLine); body != "" {
					return body
				}
			}
		}
		if b.graphReader != nil && viewGen > 0 && sym.FileID != 0 {
			if lines, err := b.graphReader.GetFileLines(viewGen, sym.FileID, sym.StartLine, sym.EndLine); err == nil && lines != "" {
				return lines
			}
		}
	}
	return strings.TrimSpace(sym.Signature)
}

func (b *Builder) embedQuery(ctx context.Context, query string) ([]float32, error) {
	if qe, ok := b.embedder.(spi.QueryEmbedder); ok {
		return qe.EmbedQuery(ctx, query)
	}
	return b.embedder.Embed(ctx, query)
}

func (b *Builder) loadSlabs() ([]spi.VectorChunkSlab, error) {
	b.slabMu.RLock()
	if b.slabLoaded && !b.slabDirty {
		slabs := b.slabs
		b.slabMu.RUnlock()
		return slabs, nil
	}
	b.slabMu.RUnlock()
	if err := b.refreshSlabs(); err != nil {
		return nil, err
	}
	b.slabMu.RLock()
	defer b.slabMu.RUnlock()
	return b.slabs, nil
}

func (b *Builder) refreshSlabs() error {
	slabs, err := b.vectorStore.ListVectorChunkSlabs()
	if err != nil {
		return err
	}
	b.slabMu.Lock()
	b.slabs = slabs
	b.slabLoaded = true
	b.slabDirty = false
	b.slabMu.Unlock()
	return nil
}

func indexFileBlobs(blobs []model.FileBlob) (map[int64]model.FileBlob, map[string]model.FileBlob) {
	byID := make(map[int64]model.FileBlob, len(blobs))
	byPath := make(map[string]model.FileBlob, len(blobs))
	for _, fb := range blobs {
		byID[fb.FileID] = fb
		if norm := filepath.ToSlash(strings.TrimSpace(fb.FilePath)); norm != "" {
			byPath[norm] = fb
		}
	}
	return byID, byPath
}

func sliceBlobLines(fb model.FileBlob, startLine, endLine int) string {
	if len(fb.Content) == 0 || startLine < 1 || endLine < startLine {
		return ""
	}
	offsets := fb.LineOffsets
	if len(offsets) == 0 {
		offsets = make([]uint32, 1, 1+bytes.Count(fb.Content, []byte{'\n'}))
		offsets[0] = 0
		for i, ch := range fb.Content {
			if ch == '\n' && i+1 < len(fb.Content) {
				offsets = append(offsets, uint32(i+1))
			}
		}
	}
	if startLine > len(offsets) {
		return ""
	}
	if endLine > len(offsets) {
		endLine = len(offsets)
	}
	startOff := int(offsets[startLine-1])
	endOff := len(fb.Content)
	if endLine < len(offsets) {
		endOff = int(offsets[endLine])
	}
	if startOff >= endOff {
		return ""
	}
	out := bytes.TrimSuffix(fb.Content[startOff:endOff], []byte{'\n'})
	out = bytes.TrimSuffix(out, []byte{'\r'})
	return string(out)
}

func neighborLabel(sym model.Symbol) string {
	if sym.QualifiedName != "" {
		return sym.QualifiedName
	}
	if sym.Name != "" {
		return sym.Name
	}
	return sym.SymbolID
}

func isQuarantined(ch model.VectorChunk) bool {
	return ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) ||
		ch.AuthorType == string(sanitizer.TrustQuarantinedUntrusted)
}

func slabEligible(sl spi.VectorChunkSlab, kindSet map[string]struct{}, opts SearchOptions) bool {
	if sl.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) {
		return false
	}
	if kindSet != nil {
		if _, ok := kindSet[sl.SourceKind]; !ok {
			return false
		}
	}
	if opts.VerifiedOnly && !sl.Verified {
		return false
	}
	if opts.AsOfUnix > 0 {
		if sl.ValidFrom > opts.AsOfUnix {
			return false
		}
		if sl.ValidUntil != nil && *sl.ValidUntil <= opts.AsOfUnix {
			return false
		}
	} else if !opts.IncludeSuperseded {
		if sl.SupersededBy != "" || sl.ValidUntil != nil {
			return false
		}
	}
	return true
}

func matchesChunkFilters(ch model.VectorChunk, opts SearchOptions) bool {
	if len(opts.SourceKinds) > 0 {
		matched := false
		for _, k := range opts.SourceKinds {
			if ch.SourceKind == k {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if opts.VerifiedOnly && !ch.Verified {
		return false
	}
	if opts.AsOfUnix > 0 {
		if ch.ValidFrom > opts.AsOfUnix {
			return false
		}
		if ch.ValidUntil != nil && *ch.ValidUntil <= opts.AsOfUnix {
			return false
		}
	} else if !opts.IncludeSuperseded {
		if ch.SupersededBy != "" || ch.ValidUntil != nil {
			return false
		}
	}
	return true
}
