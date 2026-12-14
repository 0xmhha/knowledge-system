package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite/internal/decisionlog"
)

// AppendAuditLogTx appends one hash-chained decision_audit_log row inside tx,
// chaining it to the latest entry. Callers that batch audit rows with other
// writes in their own transaction use it so the chain has one implementation.
func AppendAuditLogTx(tx *sql.Tx, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	return decisionlog.AppendAuditLogTx(tx, decisionID, action, actor, reason, contentSHA256, atUnix)
}

// AppendAuditLogTxWithKey appends one hash-chained decision_audit_log row
// inside tx, signing entry_hash as hmac-v2 when len(key) > 0.
func AppendAuditLogTxWithKey(tx *sql.Tx, key []byte, decisionID, action, actor, reason, contentSHA256 string, atUnix int64) error {
	return decisionlog.AppendAuditLogTxWithKey(tx, key, decisionID, action, actor, reason, contentSHA256, atUnix)
}

// upsertPromotedChunkTx writes chunk exactly as given (no defaulting) and
// replaces its vector_chunks_fts row.
func upsertPromotedChunkTx(ctx context.Context, tx *sql.Tx, chunk model.VectorChunk) error {
	verified := 0
	if chunk.Verified {
		verified = 1
	}
	var prNum sql.NullInt64
	if chunk.PRNumber != nil {
		prNum = sql.NullInt64{Int64: int64(*chunk.PRNumber), Valid: true}
	}
	var validUntil sql.NullInt64
	if chunk.ValidUntil != nil {
		validUntil = sql.NullInt64{Int64: *chunk.ValidUntil, Valid: true}
	}
	var supersededBy sql.NullString
	if chunk.SupersededBy != "" {
		supersededBy = sql.NullString{String: chunk.SupersededBy, Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO vector_chunks (
		chunk_id, source_kind, language, title, body_text, verified, created_at,
		embed_model, dims, vec_f32, context_prefix, search_tokens, source_path,
		commit_sha, pr_number, valid_from, valid_until, superseded_by, recorded_at,
		author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(chunk_id) DO UPDATE SET
		source_kind      = excluded.source_kind,
		language         = excluded.language,
		title            = excluded.title,
		body_text        = excluded.body_text,
		verified         = excluded.verified,
		created_at       = excluded.created_at,
		embed_model      = excluded.embed_model,
		dims             = excluded.dims,
		vec_f32          = excluded.vec_f32,
		context_prefix   = excluded.context_prefix,
		search_tokens    = excluded.search_tokens,
		source_path      = excluded.source_path,
		commit_sha       = excluded.commit_sha,
		pr_number        = excluded.pr_number,
		valid_from       = excluded.valid_from,
		valid_until      = excluded.valid_until,
		superseded_by    = excluded.superseded_by,
		recorded_at      = excluded.recorded_at,
		author_type      = excluded.author_type,
		rationale_slot   = excluded.rationale_slot,
		linked_code_hash = excluded.linked_code_hash,
		drift_status     = excluded.drift_status,
		vec_int8         = excluded.vec_int8,
		vec_scale        = excluded.vec_scale`,
		chunk.ChunkID, chunk.SourceKind, chunk.Language, chunk.Title, chunk.BodyText,
		verified, chunk.CreatedAt, chunk.EmbedModel, chunk.Dims, packFloat32s(chunk.VecF32),
		chunk.ContextPrefix, chunk.SearchTokens, chunk.SourcePath,
		chunk.CommitSHA, prNum, chunk.ValidFrom, validUntil, supersededBy, chunk.RecordedAt,
		chunk.AuthorType, chunk.RationaleSlot, chunk.LinkedCodeHash, chunk.DriftStatus, packInt8s(chunk.VecInt8), float64(chunk.VecScale),
	); err != nil {
		return fmt.Errorf("upsert vector_chunk %q: %w", chunk.ChunkID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vector_chunks_fts WHERE chunk_id = ?`, chunk.ChunkID); err != nil {
		return fmt.Errorf("delete vector_chunks_fts %q: %w", chunk.ChunkID, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens) VALUES (?, ?, ?, ?, ?)`,
		chunk.ChunkID, chunk.SourceKind, chunk.Title, chunk.ContextPrefix, chunk.SearchTokens,
	); err != nil {
		return fmt.Errorf("insert vector_chunks_fts %q: %w", chunk.ChunkID, err)
	}
	return nil
}

// ListSymbolsByFilePath returns the symbols of viewGen declared in the file
// stored at filePath, ordered by start line then sym_pk.
func (s *Store) ListSymbolsByFilePath(viewGen int64, filePath string) ([]model.Symbol, error) {
	rows, err := s.db.Query(`SELECT `+symbolSelectCols+`
		FROM symbols s
		JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ? AND fb.file_path = ?
		ORDER BY s.start_line ASC, s.sym_pk ASC`,
		viewGen, filePath,
	)
	if err != nil {
		return nil, fmt.Errorf("query symbols for file %q: %w", filePath, err)
	}
	defer func() { _ = rows.Close() }()
	return scanSymbols(rows)
}
