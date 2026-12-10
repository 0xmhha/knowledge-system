package postgres

import (
	"fmt"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

const pgNotQuarantinedExpr = `drift_status <> 'quarantined_untrusted' AND author_type <> 'quarantined_untrusted'`

func (s *Store) InsertVectorChunks(chunks []model.VectorChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	nowUnix := time.Now().UTC().Unix()
	for _, ch := range chunks {
		dims := ch.Dims
		if dims == 0 {
			dims = len(ch.VecF32)
			if dims == 0 {
				dims = len(ch.VecInt8)
			}
		}
		authorType := ch.AuthorType
		if authorType == "" {
			authorType = "deterministic"
		}
		driftStatus := ch.DriftStatus
		if driftStatus == "" {
			driftStatus = "fresh"
		}
		validFrom := ch.ValidFrom
		if validFrom == 0 {
			validFrom = ch.CreatedAt
		}
		recordedAt := ch.RecordedAt
		if recordedAt == 0 {
			if ch.CreatedAt != 0 {
				recordedAt = ch.CreatedAt
			} else {
				recordedAt = nowUnix
			}
		}
		searchTokens := ch.SearchTokens
		if strings.TrimSpace(searchTokens) == "" {
			searchTokens = strings.Join(bm25.Tokenize(ch.Title+" "+ch.ContextPrefix+" "+ch.BodyText), " ")
		}
		vecInt8 := ch.VecInt8
		vecScale := ch.VecScale
		if len(vecInt8) == 0 && len(ch.VecF32) > 0 {
			vecInt8, vecScale = vector.QuantizeINT8(ch.VecF32)
		}
		var supBy *string
		if ch.SupersededBy != "" {
			v := ch.SupersededBy
			supBy = &v
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO vector_chunks (
				chunk_id, source_kind, language, title, body_text, verified, created_at,
				embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
				commit_sha, pr_number, valid_from, valid_until, superseded_by, recorded_at,
				author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)
			ON CONFLICT(chunk_id) DO UPDATE SET
				source_kind = excluded.source_kind, language = excluded.language, title = excluded.title,
				body_text = excluded.body_text, verified = excluded.verified, created_at = excluded.created_at,
				embed_model = excluded.embed_model, dims = excluded.dims, vec_f32 = excluded.vec_f32,
				context_prefix = excluded.context_prefix, search_tokens = excluded.search_tokens,
				source_path = excluded.source_path, commit_sha = excluded.commit_sha, pr_number = excluded.pr_number,
				valid_from = excluded.valid_from, valid_until = excluded.valid_until, superseded_by = excluded.superseded_by,
				recorded_at = excluded.recorded_at, author_type = excluded.author_type, rationale_slot = excluded.rationale_slot,
				linked_code_hash = excluded.linked_code_hash, drift_status = excluded.drift_status,
				vec_int8 = excluded.vec_int8, vec_scale = excluded.vec_scale`,
			ch.ChunkID, ch.SourceKind, ch.Language, ch.Title, ch.BodyText, ch.Verified, ch.CreatedAt,
			ch.EmbedModel, dims, vector.EncodeFloat32s(ch.VecF32), ch.ContextPrefix, searchTokens, ch.SourcePath,
			ch.CommitSHA, ch.PRNumber, validFrom, ch.ValidUntil, supBy, recordedAt,
			authorType, ch.RationaleSlot, ch.LinkedCodeHash, driftStatus, vector.EncodeInt8s(vecInt8), float64(vecScale),
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) DeleteVectorChunk(chunkID string) error {
	if chunkID == "" {
		return nil
	}
	_, err := s.pool.Exec(s.ctx, `DELETE FROM vector_chunks WHERE chunk_id = $1`, chunkID)
	return err
}

func (s *Store) DeleteVectorChunksByPath(sourcePath string) (int64, error) {
	if sourcePath == "" {
		return 0, nil
	}
	tag, err := s.pool.Exec(s.ctx, `DELETE FROM vector_chunks WHERE source_path = $1`, sourcePath)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) DeleteDeterministicVectorChunksByPathAndKinds(sourcePath string, sourceKinds []string) (int64, error) {
	if sourcePath == "" || len(sourceKinds) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(s.ctx,
		`DELETE FROM vector_chunks WHERE source_path = $1 AND author_type = 'deterministic' AND source_kind = ANY($2)`,
		sourcePath, sourceKinds,
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) InsertChunkSymbolLinks(links []model.ChunkSymbolLink) error {
	if len(links) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, l := range links {
		weight := l.Weight
		if weight == 0 {
			weight = 1.0
		}
		prov := l.Provenance
		if prov == "" {
			prov = "deterministic"
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role, weight, provenance) VALUES ($1,$2,$3,$4,$5)
			 ON CONFLICT(chunk_id, symbol_id, role) DO UPDATE SET weight = excluded.weight, provenance = excluded.provenance`,
			l.ChunkID, l.SymbolID, l.Role, weight, prov,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) PurgeDanglingChunkSymbolLinks(viewGen int64) (int64, error) {
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	t1, err := tx.Exec(s.ctx,
		`DELETE FROM chunk_symbol_links WHERE symbol_id NOT IN (SELECT symbol_id FROM symbols WHERE view_gen = $1)`,
		viewGen,
	)
	if err != nil {
		return 0, err
	}
	t2, err := tx.Exec(s.ctx,
		`DELETE FROM vector_chunks WHERE source_kind = 'code' AND chunk_id NOT IN (SELECT chunk_id FROM chunk_symbol_links)`,
	)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(s.ctx); err != nil {
		return 0, err
	}
	return t1.RowsAffected() + t2.RowsAffected(), nil
}

func (s *Store) MarkDriftSuspectBySymbol(symbolID, newCodeHash string) (int64, error) {
	if symbolID == "" || newCodeHash == "" {
		return 0, nil
	}
	tag, err := s.pool.Exec(s.ctx,
		`UPDATE vector_chunks SET drift_status = 'suspect_drift'
		 WHERE chunk_id IN (SELECT chunk_id FROM chunk_symbol_links WHERE symbol_id = $1)
		   AND source_kind <> 'code'
		   AND (superseded_by IS NULL OR superseded_by = '')
		   AND `+pgNotQuarantinedExpr+`
		   AND drift_status NOT IN ('superseded', 'suspect_drift', 'orphaned_drift')
		   AND linked_code_hash <> '' AND linked_code_hash <> $2`,
		symbolID, newCodeHash,
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) MarkDriftOrphanedBySymbol(symbolID string) (int64, error) {
	if symbolID == "" {
		return 0, nil
	}
	tag, err := s.pool.Exec(s.ctx,
		`UPDATE vector_chunks SET drift_status = 'orphaned_drift'
		 WHERE chunk_id IN (SELECT chunk_id FROM chunk_symbol_links WHERE symbol_id = $1)
		   AND source_kind <> 'code'
		   AND (superseded_by IS NULL OR superseded_by = '')
		   AND `+pgNotQuarantinedExpr+`
		   AND drift_status NOT IN ('superseded', 'orphaned_drift')`,
		symbolID,
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) SupersedeVectorChunk(oldChunkID, newChunkID string, atUnix int64) error {
	_, err := s.pool.Exec(s.ctx,
		`UPDATE vector_chunks SET valid_until = $1, superseded_by = $2, drift_status = 'superseded' WHERE chunk_id = $3`,
		atUnix, newChunkID, oldChunkID,
	)
	return err
}

func (s *Store) RebuildVectorChunksFTS() error { return nil }

func (s *Store) GetLinkedChunksForSymbol(symbolID string, roles []string, limit int) ([]spi.LinkedChunk, error) {
	if symbolID == "" {
		return nil, nil
	}
	limit = normLimit(limit, 50)
	args := []any{symbolID}
	roleClause := ""
	if len(roles) > 0 {
		roleClause = ` AND l.role = ANY($2)`
		args = append(args, roles)
	}
	args = append(args, limit)
	q := fmt.Sprintf(
		`SELECT l.chunk_id, l.symbol_id, l.role, l.weight, l.provenance,
		        vc.chunk_id, vc.source_kind, vc.language, vc.title, vc.body_text, vc.verified, vc.created_at,
		        vc.embed_model, vc.dims, vc.vec_f32, vc.context_prefix, vc.search_tokens, vc.source_path,
		        vc.commit_sha, vc.pr_number, vc.valid_from, vc.valid_until, COALESCE(vc.superseded_by, ''), vc.recorded_at,
		        vc.author_type, vc.rationale_slot, vc.linked_code_hash, vc.drift_status, vc.vec_int8, vc.vec_scale
		 FROM chunk_symbol_links l
		 JOIN vector_chunks vc ON vc.chunk_id = l.chunk_id
		 WHERE l.symbol_id = $1 AND vc.drift_status <> 'quarantined_untrusted' AND vc.author_type <> 'quarantined_untrusted'%s
		 ORDER BY vc.verified DESC, l.weight DESC, vc.chunk_id ASC LIMIT $%d`,
		roleClause, len(args),
	)
	rows, err := s.pool.Query(s.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.LinkedChunk
	for rows.Next() {
		var lc spi.LinkedChunk
		var vecF32Raw, vecInt8Raw []byte
		var scale float64
		if err := rows.Scan(
			&lc.Link.ChunkID, &lc.Link.SymbolID, &lc.Link.Role, &lc.Link.Weight, &lc.Link.Provenance,
			&lc.Chunk.ChunkID, &lc.Chunk.SourceKind, &lc.Chunk.Language, &lc.Chunk.Title, &lc.Chunk.BodyText,
			&lc.Chunk.Verified, &lc.Chunk.CreatedAt, &lc.Chunk.EmbedModel, &lc.Chunk.Dims, &vecF32Raw,
			&lc.Chunk.ContextPrefix, &lc.Chunk.SearchTokens, &lc.Chunk.SourcePath, &lc.Chunk.CommitSHA,
			&lc.Chunk.PRNumber, &lc.Chunk.ValidFrom, &lc.Chunk.ValidUntil, &lc.Chunk.SupersededBy,
			&lc.Chunk.RecordedAt, &lc.Chunk.AuthorType, &lc.Chunk.RationaleSlot, &lc.Chunk.LinkedCodeHash,
			&lc.Chunk.DriftStatus, &vecInt8Raw, &scale,
		); err != nil {
			return nil, err
		}
		lc.Chunk.VecF32 = vector.DecodeFloat32s(vecF32Raw)
		lc.Chunk.VecInt8 = vector.DecodeInt8s(vecInt8Raw)
		lc.Chunk.VecScale = float32(scale)
		out = append(out, lc)
	}
	return out, rows.Err()
}

func (s *Store) SearchVectorChunksFTS(query string, f spi.VectorChunkSearchFilter) ([]spi.VectorChunkFTSHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	limit := normLimit(f.Limit, 20)
	args := []any{q}
	var conds []string
	conds = append(conds, `fts_tsv @@ plainto_tsquery('simple', $1)`, pgNotQuarantinedExpr)
	if len(f.SourceKinds) > 0 {
		args = append(args, f.SourceKinds)
		conds = append(conds, fmt.Sprintf(`source_kind = ANY($%d)`, len(args)))
	}
	if f.VerifiedOnly {
		conds = append(conds, `verified = TRUE`)
	}
	if f.AsOfUnix > 0 {
		args = append(args, f.AsOfUnix)
		p := len(args)
		conds = append(conds, fmt.Sprintf(`valid_from <= $%d AND (valid_until IS NULL OR valid_until > $%d)`, p, p))
	} else if !f.IncludeSuperseded {
		conds = append(conds, `(superseded_by IS NULL OR superseded_by = '') AND valid_until IS NULL`)
	}
	args = append(args, limit)
	sqlQ := fmt.Sprintf(
		`SELECT chunk_id, ts_rank_cd(fts_tsv, plainto_tsquery('simple', $1)) AS rank
		 FROM vector_chunks WHERE %s ORDER BY rank DESC, chunk_id ASC LIMIT $%d`,
		strings.Join(conds, " AND "), len(args),
	)
	rows, err := s.pool.Query(s.ctx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.VectorChunkFTSHit
	for rows.Next() {
		var h spi.VectorChunkFTSHit
		if err := rows.Scan(&h.ChunkID, &h.Score); err != nil {
			return nil, err
		}
		if h.Score <= 0 {
			h.Score = 0.01
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) GetVectorChunksByIDs(chunkIDs []string) ([]model.VectorChunk, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(s.ctx,
		`SELECT chunk_id, source_kind, language, title, body_text, verified, created_at,
		        embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
		        commit_sha, pr_number, valid_from, valid_until, COALESCE(superseded_by, ''), recorded_at,
		        author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
		 FROM vector_chunks WHERE chunk_id = ANY($1)`, chunkIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[string]model.VectorChunk, len(chunkIDs))
	for rows.Next() {
		var ch model.VectorChunk
		var vecF32Raw, vecInt8Raw []byte
		var scale float64
		if err := rows.Scan(
			&ch.ChunkID, &ch.SourceKind, &ch.Language, &ch.Title, &ch.BodyText, &ch.Verified, &ch.CreatedAt,
			&ch.EmbedModel, &ch.Dims, &vecF32Raw, &ch.ContextPrefix, &ch.SearchTokens, &ch.SourcePath,
			&ch.CommitSHA, &ch.PRNumber, &ch.ValidFrom, &ch.ValidUntil, &ch.SupersededBy, &ch.RecordedAt,
			&ch.AuthorType, &ch.RationaleSlot, &ch.LinkedCodeHash, &ch.DriftStatus, &vecInt8Raw, &scale,
		); err != nil {
			return nil, err
		}
		ch.VecF32 = vector.DecodeFloat32s(vecF32Raw)
		ch.VecInt8 = vector.DecodeInt8s(vecInt8Raw)
		ch.VecScale = float32(scale)
		byID[ch.ChunkID] = ch
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]model.VectorChunk, 0, len(byID))
	for _, id := range chunkIDs {
		if ch, ok := byID[id]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}

func (s *Store) ListVectorChunkSlabs() ([]spi.VectorChunkSlab, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT chunk_id, source_kind, verified, valid_from, valid_until, COALESCE(superseded_by, ''),
		        drift_status, source_path, vec_int8, vec_scale, dims
		 FROM vector_chunks WHERE `+pgNotQuarantinedExpr+` ORDER BY chunk_id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.VectorChunkSlab
	for rows.Next() {
		var sl spi.VectorChunkSlab
		var vecInt8Raw []byte
		var scale float64
		if err := rows.Scan(
			&sl.ChunkID, &sl.SourceKind, &sl.Verified, &sl.ValidFrom, &sl.ValidUntil, &sl.SupersededBy,
			&sl.DriftStatus, &sl.SourcePath, &vecInt8Raw, &scale, &sl.Dims,
		); err != nil {
			return nil, err
		}
		sl.VecInt8 = vector.DecodeInt8s(vecInt8Raw)
		sl.VecScale = float32(scale)
		out = append(out, sl)
	}
	return out, rows.Err()
}

func (s *Store) DetectVectorEmbedConfig() (string, int, int64, error) {
	var total int64
	if err := s.pool.QueryRow(s.ctx, `SELECT COUNT(*) FROM vector_chunks`).Scan(&total); err != nil {
		return "", 0, 0, err
	}
	var embedModel string
	var dims int
	rows, err := s.pool.Query(s.ctx, `SELECT embed_model, dims FROM vector_chunks WHERE embed_model <> '' LIMIT 1`)
	if err != nil {
		return "", 0, total, err
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&embedModel, &dims); err != nil {
			return "", 0, total, err
		}
	}
	return embedModel, dims, total, rows.Err()
}
