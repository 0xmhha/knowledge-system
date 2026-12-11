package memory

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

type vectorFTSIndex struct {
	scorer *bm25.Okapi
}

// InsertVectorChunks persists vector chunks with bi-temporal metadata and INT8 quantization.
func (s *Store) InsertVectorChunks(chunks []model.VectorChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.insertVectorChunksLocked(chunks)
	return nil
}

// insertVectorChunksLocked normalizes and stores chunks; s.mu must be held.
func (s *Store) insertVectorChunksLocked(chunks []model.VectorChunk) {
	nowUnix := time.Now().UTC().Unix()
	for _, ch := range chunks {
		cp := cloneVectorChunk(ch)
		if cp.Dims == 0 {
			cp.Dims = len(cp.VecF32)
			if cp.Dims == 0 {
				cp.Dims = len(cp.VecInt8)
			}
		}
		if cp.AuthorType == "" {
			cp.AuthorType = "deterministic"
		}
		if cp.DriftStatus == "" {
			cp.DriftStatus = "fresh"
		}
		if cp.ValidFrom == 0 {
			cp.ValidFrom = cp.CreatedAt
		}
		if cp.RecordedAt == 0 {
			if cp.CreatedAt != 0 {
				cp.RecordedAt = cp.CreatedAt
			} else {
				cp.RecordedAt = nowUnix
			}
		}
		cp.SearchTokens = mergeVectorChunkFTSTokens(cp)
		if len(cp.VecInt8) == 0 && len(cp.VecF32) > 0 {
			cp.VecInt8, cp.VecScale = quantizeVecF32ToInt8(cp.VecF32)
		}
		s.vectorChunks[cp.ChunkID] = cp
	}
	s.vectorFTSDirty = true
}

// DeleteVectorChunk deletes a single vector_chunk and its symbol links.
func (s *Store) DeleteVectorChunk(chunkID string) error {
	if chunkID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.deleteVectorChunkLocked(chunkID)
	return nil
}

// deleteVectorChunkLocked removes chunkID and its symbol links; s.mu must be held.
func (s *Store) deleteVectorChunkLocked(chunkID string) {
	delete(s.vectorChunks, chunkID)
	for k := range s.chunkLinks {
		if k.chunkID == chunkID {
			delete(s.chunkLinks, k)
		}
	}
	s.vectorFTSDirty = true
}

// DeleteVectorChunksByPath deletes all vector_chunks (and links) matching sourcePath.
func (s *Store) DeleteVectorChunksByPath(sourcePath string) (int64, error) {
	if sourcePath == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var deleted int64
	deadChunks := make(map[string]struct{})
	for id, ch := range s.vectorChunks {
		if ch.SourcePath == sourcePath {
			deadChunks[id] = struct{}{}
			delete(s.vectorChunks, id)
			deleted++
		}
	}
	if deleted > 0 {
		for k := range s.chunkLinks {
			if _, dead := deadChunks[k.chunkID]; dead {
				delete(s.chunkLinks, k)
			}
		}
		s.vectorFTSDirty = true
	}
	return deleted, nil
}

// DeleteDeterministicVectorChunksByPathAndKinds deletes deterministic vector_chunks
// matching sourcePath and sourceKinds while preserving human_verified chunks.
func (s *Store) DeleteDeterministicVectorChunksByPathAndKinds(sourcePath string, sourceKinds []string) (int64, error) {
	if sourcePath == "" || len(sourceKinds) == 0 {
		return 0, nil
	}
	kindSet := make(map[string]struct{}, len(sourceKinds))
	for _, k := range sourceKinds {
		if k != "" {
			kindSet[k] = struct{}{}
		}
	}
	if len(kindSet) == 0 {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var deleted int64
	deadChunks := make(map[string]struct{})
	for id, ch := range s.vectorChunks {
		if ch.SourcePath != sourcePath || ch.AuthorType != "deterministic" {
			continue
		}
		if _, ok := kindSet[ch.SourceKind]; !ok {
			continue
		}
		deadChunks[id] = struct{}{}
		delete(s.vectorChunks, id)
		deleted++
	}
	if deleted > 0 {
		for k := range s.chunkLinks {
			if _, dead := deadChunks[k.chunkID]; dead {
				delete(s.chunkLinks, k)
			}
		}
		s.vectorFTSDirty = true
	}
	return deleted, nil
}

// InsertChunkSymbolLinks persists bidirectional N:M chunk<->symbol links.
func (s *Store) InsertChunkSymbolLinks(links []model.ChunkSymbolLink) error {
	if len(links) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.insertChunkSymbolLinksLocked(links)
}

// insertChunkSymbolLinksLocked stores links whose chunks exist; s.mu must be held.
func (s *Store) insertChunkSymbolLinksLocked(links []model.ChunkSymbolLink) error {
	for _, l := range links {
		if _, ok := s.vectorChunks[l.ChunkID]; !ok {
			return fmt.Errorf("insert chunk_symbol_link %q/%q/%q: chunk not found", l.ChunkID, l.SymbolID, l.Role)
		}
		if l.Weight == 0 {
			l.Weight = 1.0
		}
		if l.Provenance == "" {
			l.Provenance = "deterministic"
		}
		s.chunkLinks[chunkLinkKey{chunkID: l.ChunkID, symbolID: l.SymbolID, role: l.Role}] = l
	}
	return nil
}

// PurgeDanglingChunkSymbolLinks removes links whose symbol_id is absent from
// symbols in viewGen and deletes orphaned source_kind='code' chunks with zero remaining links.
func (s *Store) PurgeDanglingChunkSymbolLinks(viewGen int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	liveSymbols := make(map[string]struct{})
	for _, sym := range s.symbols {
		if sym.ViewGen == viewGen {
			liveSymbols[sym.SymbolID] = struct{}{}
		}
	}

	var linksDeleted int64
	for k := range s.chunkLinks {
		if _, ok := liveSymbols[k.symbolID]; !ok {
			delete(s.chunkLinks, k)
			linksDeleted++
		}
	}

	linkedChunks := make(map[string]struct{})
	for k := range s.chunkLinks {
		linkedChunks[k.chunkID] = struct{}{}
	}

	var chunksDeleted int64
	for id, ch := range s.vectorChunks {
		if ch.SourceKind == "code" {
			if _, hasLink := linkedChunks[id]; !hasLink {
				delete(s.vectorChunks, id)
				chunksDeleted++
			}
		}
	}
	if chunksDeleted > 0 {
		s.vectorFTSDirty = true
	}
	return linksDeleted + chunksDeleted, nil
}

// MarkDriftSuspectBySymbol marks non-quarantined active non-code chunks linked to
// symbolID whose linked_code_hash differs from newCodeHash as 'suspect_drift'.
func (s *Store) MarkDriftSuspectBySymbol(symbolID, newCodeHash string) (int64, error) {
	if symbolID == "" || newCodeHash == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	linked := make(map[string]struct{})
	for k := range s.chunkLinks {
		if k.symbolID == symbolID {
			linked[k.chunkID] = struct{}{}
		}
	}

	var updated int64
	for id := range linked {
		ch, ok := s.vectorChunks[id]
		if !ok {
			continue
		}
		if ch.SourceKind == "code" || ch.SupersededBy != "" {
			continue
		}
		if isQuarantinedChunk(ch) {
			continue
		}
		if ch.DriftStatus == "superseded" || ch.DriftStatus == "suspect_drift" || ch.DriftStatus == "orphaned_drift" {
			continue
		}
		if ch.LinkedCodeHash == "" || ch.LinkedCodeHash == newCodeHash {
			continue
		}
		ch.DriftStatus = "suspect_drift"
		s.vectorChunks[id] = ch
		updated++
	}
	return updated, nil
}

// MarkDriftOrphanedBySymbol sets drift_status='orphaned_drift' on non-quarantined
// active non-code chunks linked to symbolID without deleting human_verified chunks.
func (s *Store) MarkDriftOrphanedBySymbol(symbolID string) (int64, error) {
	if symbolID == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	linked := make(map[string]struct{})
	for k := range s.chunkLinks {
		if k.symbolID == symbolID {
			linked[k.chunkID] = struct{}{}
		}
	}

	var updated int64
	for id := range linked {
		ch, ok := s.vectorChunks[id]
		if !ok {
			continue
		}
		if ch.SourceKind == "code" || ch.SupersededBy != "" || ch.ValidUntil != nil {
			continue
		}
		if ch.AuthorType == "quarantined_untrusted" ||
			ch.DriftStatus == "quarantined_untrusted" ||
			ch.DriftStatus == "superseded" ||
			ch.DriftStatus == "orphaned_drift" {
			continue
		}
		ch.DriftStatus = "orphaned_drift"
		s.vectorChunks[id] = ch
		updated++
	}
	return updated, nil
}

// SupersedeVectorChunk closes oldChunkID's validity window at atUnix and marks it superseded.
func (s *Store) SupersedeVectorChunk(oldChunkID, newChunkID string, atUnix int64) error {
	if oldChunkID == "" {
		return fmt.Errorf("supersede vector_chunk: empty oldChunkID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ch, ok := s.vectorChunks[oldChunkID]
	if !ok {
		return fmt.Errorf("supersede vector_chunk %q: %w", oldChunkID, sql.ErrNoRows)
	}
	v := atUnix
	ch.ValidUntil = &v
	ch.SupersededBy = newChunkID
	ch.DriftStatus = "superseded"
	s.vectorChunks[oldChunkID] = ch
	return nil
}

// RebuildVectorChunksFTS rebuilds the in-memory BM25 index over vector_chunks.
func (s *Store) RebuildVectorChunksFTS() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.rebuildVectorFTSLocked()
	return nil
}

func (s *Store) rebuildVectorFTSLocked() {
	docs := make([]bm25.Document, 0, len(s.vectorChunks))
	for id, ch := range s.vectorChunks {
		toks := tokenizeVectorChunkForFTS(ch)
		docs = append(docs, bm25.Document{
			ID:     id,
			Tokens: toks,
		})
	}
	scorer := bm25.NewOkapi()
	scorer.Index(docs)
	s.vectorFTS = &vectorFTSIndex{scorer: scorer}
	s.vectorFTSDirty = false
}

func (s *Store) ensureVectorFTS() *vectorFTSIndex {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.vectorFTS == nil || s.vectorFTSDirty {
		s.rebuildVectorFTSLocked()
	}
	return s.vectorFTS
}

// GetLinkedChunksForSymbol resolves bidirectional Graph->Vector links, strictly
// excluding quarantined_untrusted chunks.
func (s *Store) GetLinkedChunksForSymbol(symbolID string, roles []string, limit int) ([]spi.LinkedChunk, error) {
	if symbolID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	roleSet := make(map[string]struct{}, len(roles))
	for _, r := range roles {
		roleSet[r] = struct{}{}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.LinkedChunk
	for k, link := range s.chunkLinks {
		if k.symbolID != symbolID {
			continue
		}
		if len(roleSet) > 0 {
			if _, ok := roleSet[link.Role]; !ok {
				continue
			}
		}
		ch, ok := s.vectorChunks[link.ChunkID]
		if !ok || isQuarantinedChunk(ch) {
			continue
		}
		out = append(out, spi.LinkedChunk{
			Link:  link,
			Chunk: cloneVectorChunk(ch),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Link.Weight != out[j].Link.Weight {
			return out[i].Link.Weight > out[j].Link.Weight
		}
		return out[i].Link.ChunkID < out[j].Link.ChunkID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SearchVectorChunksFTS executes BM25 search over vector_chunks with quarantine,
// source_kind, verified, and bi-temporal filtering matching pkg/store/sqlite.
func (s *Store) SearchVectorChunksFTS(query string, f spi.VectorChunkSearchFilter) ([]spi.VectorChunkFTSHit, error) {
	qTokens := dedupSlice(bm25.Tokenize(query))
	if len(qTokens) == 0 {
		return nil, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}

	idx := s.ensureVectorFTS()
	kindSet := make(map[string]struct{}, len(f.SourceKinds))
	for _, sk := range f.SourceKinds {
		kindSet[sk] = struct{}{}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var hits []spi.VectorChunkFTSHit
	for id, ch := range s.vectorChunks {
		if isQuarantinedChunk(ch) {
			continue
		}
		if len(kindSet) > 0 {
			if _, ok := kindSet[ch.SourceKind]; !ok {
				continue
			}
		}
		if f.VerifiedOnly && !ch.Verified {
			continue
		}
		if f.AsOfUnix > 0 {
			if ch.ValidFrom > f.AsOfUnix || (ch.ValidUntil != nil && *ch.ValidUntil <= f.AsOfUnix) {
				continue
			}
		} else if !f.IncludeSuperseded {
			if ch.SupersededBy != "" || ch.ValidUntil != nil {
				continue
			}
		}
		score := idx.scorer.Score(qTokens, id)
		if score > 0 {
			hits = append(hits, spi.VectorChunkFTSHit{
				ChunkID: id,
				Score:   score,
			})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ChunkID < hits[j].ChunkID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// GetVectorChunksByIDs hydrates VectorChunk records preserving deduplicated input order.
func (s *Store) GetVectorChunksByIDs(chunkIDs []string) ([]model.VectorChunk, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{}, len(chunkIDs))
	out := make([]model.VectorChunk, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if ch, ok := s.vectorChunks[id]; ok {
			out = append(out, cloneVectorChunk(ch))
		}
	}
	return out, nil
}

// ListVectorChunkSlabs returns compact slabs for all non-quarantined vector_chunks.
func (s *Store) ListVectorChunkSlabs() ([]spi.VectorChunkSlab, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	slabs := make([]spi.VectorChunkSlab, 0, len(s.vectorChunks))
	for _, ch := range s.vectorChunks {
		if isQuarantinedChunk(ch) {
			continue
		}
		var validUntil *int64
		if ch.ValidUntil != nil {
			v := *ch.ValidUntil
			validUntil = &v
		}
		var vecInt8 []int8
		if len(ch.VecInt8) > 0 {
			vecInt8 = make([]int8, len(ch.VecInt8))
			copy(vecInt8, ch.VecInt8)
		}
		slabs = append(slabs, spi.VectorChunkSlab{
			ChunkID:      ch.ChunkID,
			SourceKind:   ch.SourceKind,
			Verified:     ch.Verified,
			ValidFrom:    ch.ValidFrom,
			ValidUntil:   validUntil,
			SupersededBy: ch.SupersededBy,
			DriftStatus:  ch.DriftStatus,
			SourcePath:   ch.SourcePath,
			VecInt8:      vecInt8,
			VecScale:     ch.VecScale,
			Dims:         ch.Dims,
		})
	}
	sort.Slice(slabs, func(i, j int) bool {
		return slabs[i].ChunkID < slabs[j].ChunkID
	})
	return slabs, nil
}

// DetectVectorEmbedConfig returns the dominant (embed_model, dims) pair and total count.
func (s *Store) DetectVectorEmbedConfig() (embedModel string, dims int, totalChunks int64, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	totalChunks = int64(len(s.vectorChunks))
	if totalChunks == 0 {
		return "", 0, 0, nil
	}

	type cfgKey struct {
		model string
		dims  int
	}
	counts := make(map[cfgKey]int64)
	for _, ch := range s.vectorChunks {
		if ch.EmbedModel != "" && ch.Dims > 0 {
			counts[cfgKey{model: ch.EmbedModel, dims: ch.Dims}]++
		}
	}
	if len(counts) == 0 {
		return "", 0, totalChunks, nil
	}

	var bestKey cfgKey
	var bestCnt int64
	for k, cnt := range counts {
		if cnt > bestCnt || (cnt == bestCnt && k.model < bestKey.model) {
			bestKey = k
			bestCnt = cnt
		}
	}
	return bestKey.model, bestKey.dims, totalChunks, nil
}

func isQuarantinedChunk(ch model.VectorChunk) bool {
	return ch.DriftStatus == "quarantined_untrusted" || ch.AuthorType == "quarantined_untrusted"
}

func cloneVectorChunk(ch model.VectorChunk) model.VectorChunk {
	cp := ch
	if ch.VecF32 != nil {
		cp.VecF32 = append([]float32(nil), ch.VecF32...)
	}
	if ch.VecInt8 != nil {
		cp.VecInt8 = append([]int8(nil), ch.VecInt8...)
	}
	if ch.PRNumber != nil {
		n := *ch.PRNumber
		cp.PRNumber = &n
	}
	if ch.ValidUntil != nil {
		v := *ch.ValidUntil
		cp.ValidUntil = &v
	}
	return cp
}

func mergeVectorChunkFTSTokens(ch model.VectorChunk) string {
	tokens := bm25.Tokenize(ch.Title + " " + ch.ContextPrefix + " " + ch.BodyText)
	if extra := strings.Fields(ch.SearchTokens); len(extra) > 0 {
		merged := make([]string, 0, len(extra)+len(tokens))
		merged = append(merged, extra...)
		merged = append(merged, tokens...)
		tokens = merged
	}
	return dedupJoinedTokens(tokens)
}

func tokenizeVectorChunkForFTS(ch model.VectorChunk) []string {
	var tokens []string
	tokens = append(tokens, bm25.Tokenize(ch.Title+" "+ch.ContextPrefix)...)
	tokens = append(tokens, strings.Fields(strings.ToLower(ch.SearchTokens))...)
	return tokens
}

func dedupSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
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

func quantizeVecF32ToInt8(vec []float32) ([]int8, float32) {
	if len(vec) == 0 {
		return nil, 0
	}
	var maxAbs float32
	for _, v := range vec {
		av := float32(math.Abs(float64(v)))
		if av > maxAbs {
			maxAbs = av
		}
	}
	out := make([]int8, len(vec))
	if maxAbs == 0 {
		return out, 0
	}
	scale := maxAbs / 127.0
	for i, v := range vec {
		q := math.Round(float64(v) / float64(scale))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		out[i] = int8(q)
	}
	return out, scale
}
