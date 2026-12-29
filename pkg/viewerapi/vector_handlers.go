package viewerapi

import (
	"context"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// maxSnippetBytes is the length at which the text of a hit is cut.
const maxSnippetBytes = 320

type vectorHitScore struct {
	Normalized float64 `json:"normalized"`
	Raw        float64 `json:"raw"`
	Dense      float64 `json:"dense,omitempty"`
	FTS        float64 `json:"fts,omitempty"`
}

// vectorHitCitation points at the source of a hit. The lines are left out when
// they are unknown, for example for commits and documents.
type vectorHitCitation struct {
	File      string `json:"file"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

type vectorSearchHitDTO struct {
	ChunkID    string            `json:"chunk_id"`
	Symbol     string            `json:"symbol,omitempty"`
	Title      string            `json:"title,omitempty"`
	Language   string            `json:"language,omitempty"`
	SourceKind string            `json:"source_kind,omitempty"`
	Category   string            `json:"category,omitempty"`
	Score      vectorHitScore    `json:"score"`
	Citation   vectorHitCitation `json:"citation"`
	Snippet    string            `json:"snippet,omitempty"`
}

func (s *Server) dbDisplayLabel() string {
	if s.cfg.DBLabel != "" {
		return redact.RedactText(filepath.Base(s.cfg.DBLabel))
	}
	return "knowledge.db"
}

// projectsQueries reports whether searches return a query position in the PCA
// space: it needs both indexed points and an embedder for the query text.
func (s *Server) projectsQueries(pca *cachedPCA) bool {
	return pca.n > 0 && s.cfg.QueryEmbedder != nil
}

func (s *Server) handleAtlasProjection(w http.ResponseWriter, _ *http.Request) {
	pca, err := s.getOrComputePCA()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "atlas_projection", err)
		return
	}
	modelName := pca.modelName
	if modelName == "" && s.cfg.QueryEmbedder != nil {
		modelName = s.cfg.QueryEmbedder.ModelName()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"view_gen":       pca.viewGen,
		"n":              pca.n,
		"dims":           pca.dims,
		"dim":            pca.dims,
		"model":          modelName,
		"db":             s.dbDisplayLabel(),
		"projection":     s.projectsQueries(pca),
		"evr":            pca.evr[:],
		"axes":           pca.axes,
		"axis_poles":     pca.axes,
		"xyz":            pca.xyz,
		"meta":           pca.meta,
		"cluster_labels": pca.clusterLabels,
	})
}

func (s *Server) handleLegacyPointsJSON(w http.ResponseWriter, _ *http.Request) {
	pca, err := s.getOrComputePCA()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "points_json", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"n":              pca.n,
		"xyz":            pca.xyz,
		"meta":           pca.meta,
		"cluster_labels": pca.clusterLabels,
	})
}

func (s *Server) handleLegacyConfig(w http.ResponseWriter, _ *http.Request) {
	pca, err := s.getOrComputePCA()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "vector_config", err)
		return
	}
	modelName := pca.modelName
	if modelName == "" && s.cfg.QueryEmbedder != nil {
		modelName = s.cfg.QueryEmbedder.ModelName()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dim":        pca.dims,
		"evr":        pca.evr[:],
		"db":         s.dbDisplayLabel(),
		"model":      modelName,
		"projection": s.projectsQueries(pca),
		"axes":       pca.axes,
	})
}

func (s *Server) handleVectorSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	k, _ := strconv.Atoi(r.URL.Query().Get("k"))
	if k <= 0 {
		k = 20
	}
	if k > 100 {
		k = 100
	}
	lang := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lang")))

	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"hits":      []vectorSearchHitDTO{},
			"query_xyz": nil,
			"sim":       nil,
			"metadata":  map[string]any{"mode": "empty", "tokens_used": 0},
		})
		return
	}
	if s.cfg.Vector == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"hits":      []vectorSearchHitDTO{},
			"query_xyz": nil,
			"sim":       nil,
			"metadata":  map[string]any{"mode": "unavailable", "tokens_used": 0},
		})
		return
	}

	hits, chunks, queryXYZ, mode, err := s.searchVectorChunks(r.Context(), q, k, lang)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "vector_search", err)
		return
	}

	sim := computeSimilarityMatrix(chunks)
	writeJSON(w, http.StatusOK, map[string]any{
		"hits":      hits,
		"query_xyz": queryXYZ,
		"sim":       sim,
		"metadata": map[string]any{
			"mode":        mode,
			"tokens_used": len(strings.Fields(q)),
		},
	})
}

func (s *Server) searchVectorChunks(
	ctx context.Context,
	query string,
	k int,
	langFilter string,
) ([]vectorSearchHitDTO, []model.VectorChunk, []float64, string, error) {
	ftsLimit := max(60, k*6)
	ftsHits, err := s.cfg.Vector.SearchVectorChunksFTS(query, spi.VectorChunkSearchFilter{
		Limit: ftsLimit,
	})
	if err != nil {
		return nil, nil, nil, "", err
	}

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
	}

	mode := "fts"
	var qVec []float32
	var queryXYZ []float64
	if s.cfg.QueryEmbedder != nil {
		if emb, embErr := s.cfg.QueryEmbedder.EmbedQuery(ctx, query); embErr == nil && len(emb) > 0 {
			qVec = emb
			mode = "hybrid"
			if pca, pcaErr := s.getOrComputePCA(); pcaErr == nil {
				queryXYZ = pca.projectQuery(qVec)
			}
		}
	}

	type denseCand struct {
		id    string
		score float64
	}
	var denseRanked []denseCand
	chunkByID := make(map[string]model.VectorChunk)

	if len(qVec) > 0 {
		slabs, err := s.cfg.Vector.ListVectorChunkSlabs()
		if err != nil {
			return nil, nil, nil, "", err
		}
		qInt8, qScale := vector.QuantizeINT8(qVec)
		stage1Limit := max(64, k*8)
		var stage1 []denseCand
		var fallbackIDs []string
		for _, sl := range slabs {
			if sl.DriftStatus == "quarantined_untrusted" {
				continue
			}
			if len(sl.VecInt8) == len(qInt8) && sl.VecScale > 0 {
				sim := vector.CosineINT8(qInt8, qScale, sl.VecInt8, sl.VecScale)
				stage1 = append(stage1, denseCand{id: sl.ChunkID, score: float64(sim)})
			} else if len(sl.VecInt8) == 0 && (sl.Dims == 0 || sl.Dims == len(qVec)) {
				fallbackIDs = append(fallbackIDs, sl.ChunkID)
			}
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
		hydrateIDs := make([]string, 0, len(stage1)+len(fallbackIDs))
		for _, c := range stage1 {
			hydrateIDs = append(hydrateIDs, c.id)
		}
		hydrateIDs = append(hydrateIDs, fallbackIDs...)
		if len(hydrateIDs) > 0 {
			hydrated, err := s.cfg.Vector.GetVectorChunksByIDs(hydrateIDs)
			if err != nil {
				return nil, nil, nil, "", err
			}
			for _, ch := range hydrated {
				if isQuarantinedChunk(ch) {
					continue
				}
				if langFilter != "" && strings.ToLower(ch.Language) != langFilter {
					continue
				}
				var ds float64
				if len(ch.VecF32) == len(qVec) {
					ds = float64(vector.CosineFP32(qVec, ch.VecF32))
				} else if len(ch.VecInt8) == len(qInt8) && ch.VecScale > 0 {
					ds = float64(vector.CosineINT8(qInt8, qScale, ch.VecInt8, ch.VecScale))
				}
				chunkByID[ch.ChunkID] = ch
				denseRanked = append(denseRanked, denseCand{id: ch.ChunkID, score: ds})
			}
			sort.Slice(denseRanked, func(i, j int) bool {
				if denseRanked[i].score != denseRanked[j].score {
					return denseRanked[i].score > denseRanked[j].score
				}
				return denseRanked[i].id < denseRanked[j].id
			})
		}
	}

	var ftsMissing []string
	for _, id := range ftsOrder {
		if _, ok := chunkByID[id]; !ok {
			ftsMissing = append(ftsMissing, id)
		}
	}
	if len(ftsMissing) > 0 {
		hydrated, err := s.cfg.Vector.GetVectorChunksByIDs(ftsMissing)
		if err != nil {
			return nil, nil, nil, "", err
		}
		for _, ch := range hydrated {
			if isQuarantinedChunk(ch) {
				delete(ftsScoreByID, ch.ChunkID)
				continue
			}
			if langFilter != "" && strings.ToLower(ch.Language) != langFilter {
				delete(ftsScoreByID, ch.ChunkID)
				continue
			}
			chunkByID[ch.ChunkID] = ch
		}
	}

	denseScoreByID := make(map[string]float64, len(denseRanked))
	for _, d := range denseRanked {
		denseScoreByID[d.id] = d.score
	}

	const rrfK = 60.0
	rrfScores := make(map[string]float64, len(chunkByID))
	for rank, d := range denseRanked {
		if _, ok := chunkByID[d.id]; ok {
			rrfScores[d.id] += 1.0 / (rrfK + float64(rank+1))
		}
	}
	ftsRank := 0
	for _, id := range ftsOrder {
		if _, ok := chunkByID[id]; !ok {
			continue
		}
		if _, ok := ftsScoreByID[id]; !ok {
			continue
		}
		ftsRank++
		rrfScores[id] += 1.0 / (rrfK + float64(ftsRank))
	}

	type scoredChunk struct {
		chunk model.VectorChunk
		raw   float64
		dense float64
		fts   float64
	}
	ranked := make([]scoredChunk, 0, len(rrfScores))
	for id, raw := range rrfScores {
		ch, ok := chunkByID[id]
		if !ok {
			continue
		}
		ranked = append(ranked, scoredChunk{
			chunk: ch,
			raw:   raw,
			dense: denseScoreByID[id],
			fts:   ftsScoreByID[id],
		})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].raw != ranked[j].raw {
			return ranked[i].raw > ranked[j].raw
		}
		return ranked[i].chunk.ChunkID < ranked[j].chunk.ChunkID
	})
	if len(ranked) > k {
		ranked = ranked[:k]
	}

	maxRaw := 0.0
	for _, r := range ranked {
		if r.raw > maxRaw {
			maxRaw = r.raw
		}
	}

	viewGen, err := s.activeViewGen()
	if err != nil {
		return nil, nil, nil, "", err
	}
	hits := make([]vectorSearchHitDTO, 0, len(ranked))
	chunks := make([]model.VectorChunk, 0, len(ranked))
	for _, item := range ranked {
		ch := item.chunk
		norm := 0.0
		if maxRaw > 0 {
			norm = item.raw / maxRaw
		}
		if item.dense > 0 && mode == "hybrid" {
			// Keep normalized score bounded in [0, 1] combining RRF rank and cosine affinity.
			norm = 0.5*norm + 0.5*max(0, min(1, item.dense))
		}
		lines, err := s.findChunkLines(viewGen, ch)
		if err != nil {
			return nil, nil, nil, "", err
		}
		hits = append(hits, newVectorSearchHit(ch, lines, vectorHitScore{
			Normalized: norm,
			Raw:        item.raw,
			Dense:      item.dense,
			FTS:        item.fts,
		}))
		chunks = append(chunks, ch)
	}
	return hits, chunks, queryXYZ, mode, nil
}

// newVectorSearchHit describes ch as a search result.
func newVectorSearchHit(ch model.VectorChunk, lines lineRange, score vectorHitScore) vectorSearchHitDTO {
	snippet := ch.BodyText
	if len(snippet) > maxSnippetBytes {
		snippet = snippet[:maxSnippetBytes] + "..."
	}
	sym := ch.Title
	if sym == "" {
		sym = ch.ChunkID
	}
	cat := ch.RationaleSlot
	if cat == "" {
		cat = ch.SourceKind
	}
	return vectorSearchHitDTO{
		ChunkID:    ch.ChunkID,
		Symbol:     sym,
		Title:      ch.Title,
		Language:   ch.Language,
		SourceKind: ch.SourceKind,
		Category:   cat,
		Score:      score,
		Citation: vectorHitCitation{
			File:      ch.SourcePath,
			StartLine: lines.start,
			EndLine:   lines.end,
		},
		Snippet: snippet,
	}
}

func (s *Server) handleSimilarityMatrix(w http.ResponseWriter, r *http.Request) {
	ids := parseCSVParam(r.URL.Query().Get("ids"))
	if len(ids) == 0 {
		writeClientError(w, http.StatusBadRequest, "missing_ids", "ids query parameter is required")
		return
	}
	if len(ids) > 64 {
		ids = ids[:64]
	}
	if s.cfg.Vector == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ids":    []string{},
			"sim":    [][]*float64{},
			"matrix": [][]*float64{},
		})
		return
	}

	rawChunks, err := s.cfg.Vector.GetVectorChunksByIDs(ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "similarity_matrix", err)
		return
	}
	chunks := make([]model.VectorChunk, 0, len(rawChunks))
	outIDs := make([]string, 0, len(rawChunks))
	for _, ch := range rawChunks {
		if isQuarantinedChunk(ch) {
			continue
		}
		chunks = append(chunks, ch)
		outIDs = append(outIDs, ch.ChunkID)
	}
	sim := computeSimilarityMatrix(chunks)
	writeJSON(w, http.StatusOK, map[string]any{
		"ids":    outIDs,
		"sim":    sim,
		"matrix": sim,
	})
}

func computeSimilarityMatrix(chunks []model.VectorChunk) [][]*float64 {
	n := len(chunks)
	if n == 0 {
		return nil
	}
	vecs := make([][]float32, n)
	for i, ch := range chunks {
		if len(ch.VecF32) > 0 {
			vecs[i] = ch.VecF32
		} else if len(ch.VecInt8) > 0 && ch.VecScale > 0 {
			f := make([]float32, len(ch.VecInt8))
			for j, q := range ch.VecInt8 {
				f[j] = float32(q) * ch.VecScale
			}
			vecs[i] = f
		}
	}

	mat := make([][]*float64, n)
	for i := 0; i < n; i++ {
		mat[i] = make([]*float64, n)
		for j := 0; j < n; j++ {
			if len(vecs[i]) == 0 || len(vecs[i]) != len(vecs[j]) {
				continue
			}
			v := float64(vector.CosineFP32(vecs[i], vecs[j]))
			mat[i][j] = &v
		}
	}
	return mat
}
