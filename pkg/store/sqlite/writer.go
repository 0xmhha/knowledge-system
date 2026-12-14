package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// FileTrigram aliases spi.FileTrigram.
type FileTrigram = spi.FileTrigram

// ErrSupersedeBlocked is returned when SupersedeVectorChunk rejects a supersede
// attempt targeting a protected, quarantined, or cross-corpus chunk.
var ErrSupersedeBlocked = errors.New("sqlite: supersede blocked by governance/corpus protection")

var bulkIndexNames = []string{
	"idx_file_blobs_lang_layer",
	"idx_file_deps_rev",
	"idx_sym_simple_layer",
	"idx_sym_qname",
	"idx_sym_file_span",
	"idx_sym_kind_auth",
	"idx_edges_dst_cover",
	"idx_edges_src_layer",
	"idx_edges_kind_only",
	"idx_stmt_facts_target",
	"idx_cr_time",
	"idx_sym_changes_cr",
	"idx_csl_symbol_role",
	"idx_findings_sym",
}

var bulkIndexDDLs = []string{
	`CREATE INDEX IF NOT EXISTS idx_file_blobs_lang_layer ON file_blobs(view_gen, language, layer, file_path)`,
	`CREATE INDEX IF NOT EXISTS idx_file_deps_rev ON file_deps(view_gen, dep_file_id, src_file_id)`,
	`CREATE INDEX IF NOT EXISTS idx_sym_simple_layer ON symbols(view_gen, layer, simple_name COLLATE NOCASE, sym_pk, kind, file_id)`,
	`CREATE INDEX IF NOT EXISTS idx_sym_qname ON symbols(view_gen, qualified_name, sym_pk)`,
	`CREATE INDEX IF NOT EXISTS idx_sym_file_span ON symbols(view_gen, file_id, start_byte, end_byte, sym_pk)`,
	`CREATE INDEX IF NOT EXISTS idx_sym_kind_auth ON symbols(view_gen, layer, kind, authority DESC, sym_pk)`,
	`CREATE INDEX IF NOT EXISTS idx_edges_dst_cover ON edges(view_gen, is_cross_layer, dst_pk, kind_id, src_pk, line, provenance)`,
	`CREATE INDEX IF NOT EXISTS idx_edges_src_layer ON edges(view_gen, is_cross_layer, src_pk, kind_id, line, dst_pk, provenance)`,
	`CREATE INDEX IF NOT EXISTS idx_edges_kind_only ON edges(view_gen, kind_id, src_pk, dst_pk)`,
	`CREATE INDEX IF NOT EXISTS idx_stmt_facts_target ON stmt_facts(target_pk, fact_kind, owner_pk) WHERE target_pk IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_cr_time ON change_requests(committed_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_sym_changes_cr ON symbol_changes(cr_id, symbol_id)`,
	`CREATE INDEX IF NOT EXISTS idx_csl_symbol_role ON chunk_symbol_links(symbol_id, role, weight DESC, chunk_id)`,
	`CREATE INDEX IF NOT EXISTS idx_findings_sym ON safety_findings(view_gen, sym_pk, severity)`,
}

// DropBulkIndexes drops all secondary covering indexes before bulk cold loads.
func (s *Store) DropBulkIndexes() error {
	for _, name := range bulkIndexNames {
		if _, err := s.db.Exec(`DROP INDEX IF EXISTS ` + name); err != nil {
			return fmt.Errorf("drop index %s: %w", name, err)
		}
	}
	return nil
}

// RebuildBulkIndexes recreates all secondary covering indexes in one pass.
func (s *Store) RebuildBulkIndexes() error {
	for _, ddl := range bulkIndexDDLs {
		if _, err := s.db.Exec(ddl); err != nil {
			return fmt.Errorf("rebuild index (%s): %w", ddl, err)
		}
	}
	return nil
}

// Analyze updates SQLite query planner statistics (sqlite_stat1/sqlite_stat4).
func (s *Store) Analyze() error {
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		return fmt.Errorf("analyze: %w", err)
	}
	return nil
}

// InsertBuildConfig inserts or updates a build_configs entry.
func (s *Store) InsertBuildConfig(cfg model.BuildConfig) error {
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO build_configs (config_bit, config_id, build_system, target_triple, toolchain_hash, scope_digest)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		cfg.ConfigBit, cfg.ConfigID, cfg.BuildSystem, cfg.TargetTriple, cfg.ToolchainHash, cfg.ScopeDigest,
	)
	if err != nil {
		return fmt.Errorf("insert build_config %q: %w", cfg.ConfigID, err)
	}
	return nil
}

// InsertFileBlobs compresses and persists deduplicated file-level blobs and
// delta-varint line offset tables.
func (s *Store) InsertFileBlobs(blobs []model.FileBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO file_blobs
		(file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, b := range blobs {
		fileID := b.FileID
		if fileID == 0 {
			fileID = identity.FileID(b.ViewGen, b.FilePath)
		}
		layer := b.Layer
		if layer == "" {
			layer = model.LayerProduction
		}
		sha := b.SHA256
		if sha == "" {
			sum := sha256.Sum256(b.Content)
			sha = hex.EncodeToString(sum[:])
		}
		byteLen := b.ByteLen
		if byteLen == 0 {
			byteLen = len(b.Content)
		}
		offsetsBlob := EncodeLineOffsets(b.Content)
		lineCount := b.LineCount
		if lineCount == 0 && len(b.Content) > 0 {
			lineCount = len(ComputeLineOffsets(b.Content))
		}
		compressed, err := CompressBlob(b.Content)
		if err != nil {
			return fmt.Errorf("compress file_blob %q: %w", b.FilePath, err)
		}
		if _, err := stmt.Exec(fileID, b.ViewGen, b.FilePath, b.Language, string(layer), sha, byteLen, lineCount, compressed, offsetsBlob); err != nil {
			return fmt.Errorf("insert file_blob %q: %w", b.FilePath, err)
		}
	}
	return tx.Commit()
}

// InsertFileDeps inserts file-level dependency edges in a single transaction.
func (s *Store) InsertFileDeps(deps []model.FileDep) error {
	if len(deps) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO file_deps (view_gen, src_file_id, dep_file_id, dep_kind) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, d := range deps {
		kind := d.DepKind
		if kind == "" {
			kind = "import"
		}
		if _, err := stmt.Exec(d.ViewGen, d.SrcFileID, d.DepFileID, kind); err != nil {
			return fmt.Errorf("insert file_dep %d->%d: %w", d.SrcFileID, d.DepFileID, err)
		}
	}
	return tx.Commit()
}

// InsertFileTrigrams persists inverted trigram posting lists in bulk.
func (s *Store) InsertFileTrigrams(rows []FileTrigram) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO file_trigrams (view_gen, trigram, layer, posting_roaring) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, r := range rows {
		tri := r.Trigram[:]
		if _, err := stmt.Exec(r.ViewGen, tri, r.Layer, r.PostingRoaring); err != nil {
			return fmt.Errorf("insert file_trigram %q: %w", string(tri), err)
		}
	}
	return tx.Commit()
}

// InsertSymbols bulk-inserts declaration-only symbols.
func (s *Store) InsertSymbols(syms []model.Symbol) error {
	if len(syms) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO symbols (
		sym_pk, view_gen, symbol_id, language, kind, lang_kind, sub_kind,
		name, simple_name, qualified_name, file_id, start_line, end_line,
		start_byte, end_byte, layer, config_mask, visibility, signature,
		doc_summary, search_tokens, provenance, in_degree, out_degree,
		authority, hub, is_reachable, attrs_json
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, sym := range syms {
		pk := sym.SymPK
		if pk == 0 {
			pk = identity.SymPK(sym.SymbolID)
		}
		simple := sym.SimpleName
		if simple == "" {
			simple = identity.SimpleName(sym.QualifiedName)
			if simple == "" {
				simple = sym.Name
			}
		}
		layer := sym.Layer
		if layer == "" {
			layer = model.LayerProduction
		}
		prov := sym.Provenance
		if prov == 0 {
			prov = model.TierCompilerVerified
		}
		cfgMask := sym.ConfigMask
		if cfgMask == 0 {
			cfgMask = 1
		}
		tokens := sym.SearchTokens
		if tokens == "" {
			tokens = dedupSearchTokens(bm25.Tokenize(sym.Name + " " + sym.QualifiedName))
		}
		var fileID sql.NullInt64
		if sym.FileID != 0 {
			fileID = sql.NullInt64{Int64: sym.FileID, Valid: true}
		}
		var attrs sql.NullString
		if sym.AttrsJSON != "" {
			attrs = sql.NullString{String: sym.AttrsJSON, Valid: true}
		}
		reachable := 0
		if sym.IsReachable {
			reachable = 1
		}
		if _, err := stmt.Exec(
			pk, sym.ViewGen, sym.SymbolID, sym.Language, sym.Kind, sym.LangKind, sym.SubKind,
			sym.Name, simple, sym.QualifiedName, fileID, sym.StartLine, sym.EndLine,
			sym.StartByte, sym.EndByte, string(layer), cfgMask, sym.Visibility, sym.Signature,
			sym.DocSummary, tokens, int(prov), sym.InDegree, sym.OutDegree,
			sym.Authority, sym.Hub, reachable, attrs,
		); err != nil {
			return fmt.Errorf("insert symbol %q: %w", sym.SymbolID, err)
		}
	}
	return tx.Commit()
}

// InsertEdges bulk-inserts typed symbol edges.
func (s *Store) InsertEdges(edges []model.Edge) error {
	if len(edges) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO edges
		(view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, e := range edges {
		cnt := e.Count
		if cnt <= 0 {
			cnt = 1
		}
		prov := e.Provenance
		if prov == 0 {
			prov = model.TierCompilerVerified
		}
		cfgMask := e.ConfigMask
		if cfgMask == 0 {
			cfgMask = 1
		}
		cross := 0
		if e.IsCrossLayer {
			cross = 1
		}
		if _, err := stmt.Exec(
			e.ViewGen, e.SrcPK, e.DstPK, int(e.KindID), e.Line, cnt,
			int(prov), e.DispatchKind, cfgMask, cross,
		); err != nil {
			return fmt.Errorf("insert edge %d->%d kind=%d: %w", e.SrcPK, e.DstPK, e.KindID, err)
		}
	}
	return tx.Commit()
}

// InsertStmtFacts bulk-inserts lightweight statement/control-flow facts.
func (s *Store) InsertStmtFacts(facts []model.StmtFact) error {
	if len(facts) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO stmt_facts
		(owner_pk, stmt_ord, parent_ord, fact_kind, start_line, end_line, target_pk, flags, meta_tag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, f := range facts {
		var target sql.NullInt64
		if f.TargetPK != 0 {
			target = sql.NullInt64{Int64: f.TargetPK, Valid: true}
		}
		if _, err := stmt.Exec(
			f.OwnerPK, f.StmtOrd, f.ParentOrd, int(f.FactKind),
			f.StartLine, f.EndLine, target, int64(f.Flags), f.MetaTag,
		); err != nil {
			return fmt.Errorf("insert stmt_fact owner=%d ord=%d: %w", f.OwnerPK, f.StmtOrd, err)
		}
	}
	return tx.Commit()
}

// InsertUnresolvedRefs bulk-inserts unresolved reference audit rows.
func (s *Store) InsertUnresolvedRefs(refs []model.UnresolvedRef) error {
	if len(refs) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO unresolved_refs
		(view_gen, src_pk, line, written_target, reason) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, r := range refs {
		if _, err := stmt.Exec(r.ViewGen, r.SrcPK, r.Line, r.WrittenTarget, r.Reason); err != nil {
			return fmt.Errorf("insert unresolved_ref src=%d line=%d: %w", r.SrcPK, r.Line, err)
		}
	}
	return tx.Commit()
}

// InsertReachEntries bulk-inserts precomputed reverse reachability and ALT landmarks.
func (s *Store) InsertReachEntries(entries []model.ReachEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO reach_index
		(view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, e := range entries {
		trunc := 0
		if e.Truncated {
			trunc = 1
		}
		var lmFwd, lmRev []byte
		if len(e.LandmarkFwd) > 0 {
			lmFwd = packUint16s(e.LandmarkFwd)
		}
		if len(e.LandmarkRev) > 0 {
			lmRev = packUint16s(e.LandmarkRev)
		}
		if _, err := stmt.Exec(
			e.ViewGen, e.TargetPK, packInt64s(e.D1PKs), packInt64s(e.D2PKs),
			e.D3Count, trunc, lmFwd, lmRev,
		); err != nil {
			return fmt.Errorf("insert reach_index target=%d: %w", e.TargetPK, err)
		}
	}
	return tx.Commit()
}

// InsertChangeRequests persists normalized change_requests and parent DAG links.
func (s *Store) InsertChangeRequests(crs []model.ChangeRequest) error {
	if len(crs) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	crStmt, err := tx.Prepare(`INSERT OR REPLACE INTO change_requests
		(cr_id, repo, pr_number, title, intent_summary, intent_source, author_role, committed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = crStmt.Close() }()

	parentStmt, err := tx.Prepare(`INSERT OR IGNORE INTO change_request_parents (child_cr_id, parent_cr_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = parentStmt.Close() }()

	for _, cr := range crs {
		var prNum sql.NullInt64
		if cr.PRNumber != nil {
			prNum = sql.NullInt64{Int64: int64(*cr.PRNumber), Valid: true}
		}
		if _, err := crStmt.Exec(
			cr.CRID, cr.Repo, prNum, cr.Title, cr.IntentSummary,
			cr.IntentSource, cr.AuthorRole, cr.CommittedAt,
		); err != nil {
			return fmt.Errorf("insert change_request %q: %w", cr.CRID, err)
		}
	}
	for _, cr := range crs {
		for _, parentID := range cr.ParentCRIDs {
			if parentID == "" || parentID == cr.CRID {
				continue
			}
			if _, err := parentStmt.Exec(cr.CRID, parentID); err != nil {
				return fmt.Errorf("insert change_request_parent %q->%q: %w", cr.CRID, parentID, err)
			}
		}
	}
	return tx.Commit()
}

// InsertSymbolChanges persists symbol-to-change_request links.
func (s *Store) InsertSymbolChanges(changes []model.SymbolChange) error {
	if len(changes) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO symbol_changes
		(symbol_id, cr_id, change_kind, lines_delta) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, ch := range changes {
		kind := ch.ChangeKind
		if kind == "" {
			kind = "modified"
		}
		if _, err := stmt.Exec(ch.SymbolID, ch.CRID, kind, ch.LinesDelta); err != nil {
			return fmt.Errorf("insert symbol_change %q/%q: %w", ch.SymbolID, ch.CRID, err)
		}
	}
	return tx.Commit()
}

// InsertVectorChunks persists embedded vector chunks with bi-temporal metadata,
// symmetric INT8 quantization, and synchronized vector_chunks_fts entries.
func (s *Store) InsertVectorChunks(chunks []model.VectorChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT INTO vector_chunks (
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
		vec_scale        = excluded.vec_scale`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	var ftsNonEmpty int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM vector_chunks_fts LIMIT 1)`).Scan(&ftsNonEmpty); err != nil {
		return fmt.Errorf("check vector_chunks_fts non-empty: %w", err)
	}

	existingIDs := make(map[string]struct{})
	if ftsNonEmpty != 0 {
		existingIDs, err = queryExistingVectorChunkIDs(tx, chunks)
		if err != nil {
			return err
		}
	}

	const ftsBulkRebuildThreshold = 100
	bulkRebuildFTS := len(existingIDs) > ftsBulkRebuildThreshold

	var delFTSStmt *sql.Stmt
	defer func() {
		if delFTSStmt != nil {
			_ = delFTSStmt.Close()
		}
	}()

	var insFTSStmt *sql.Stmt
	if !bulkRebuildFTS {
		insFTSStmt, err = tx.Prepare(`INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = insFTSStmt.Close() }()
	}

	nowUnix := time.Now().UTC().Unix()
	for _, ch := range chunks {
		verified := 0
		if ch.Verified {
			verified = 1
		}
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
		ftsTokens := mergeVectorChunkFTSTokens(ch)

		vecInt8 := ch.VecInt8
		vecScale := ch.VecScale
		if len(vecInt8) == 0 && len(ch.VecF32) > 0 {
			vecInt8, vecScale = quantizeVecF32ToInt8(ch.VecF32)
		}
		var vecInt8Blob []byte
		if len(vecInt8) > 0 {
			vecInt8Blob = packInt8s(vecInt8)
		}

		var prNum sql.NullInt64
		if ch.PRNumber != nil {
			prNum = sql.NullInt64{Int64: int64(*ch.PRNumber), Valid: true}
		}
		var validUntil sql.NullInt64
		if ch.ValidUntil != nil {
			validUntil = sql.NullInt64{Int64: *ch.ValidUntil, Valid: true}
		}
		var supersededBy sql.NullString
		if ch.SupersededBy != "" {
			supersededBy = sql.NullString{String: ch.SupersededBy, Valid: true}
		}

		if _, err := stmt.Exec(
			ch.ChunkID, ch.SourceKind, ch.Language, ch.Title, ch.BodyText,
			verified, ch.CreatedAt, ch.EmbedModel, dims, packFloat32s(ch.VecF32),
			ch.ContextPrefix, ftsTokens, ch.SourcePath,
			ch.CommitSHA, prNum, validFrom, validUntil, supersededBy, recordedAt,
			authorType, ch.RationaleSlot, ch.LinkedCodeHash, driftStatus, vecInt8Blob, float64(vecScale),
		); err != nil {
			return fmt.Errorf("insert vector_chunk %q: %w", ch.ChunkID, err)
		}
		if !bulkRebuildFTS {
			if _, existed := existingIDs[ch.ChunkID]; existed {
				if delFTSStmt == nil {
					delFTSStmt, err = tx.Prepare(`DELETE FROM vector_chunks_fts WHERE chunk_id = ?`)
					if err != nil {
						return err
					}
				}
				if _, err := delFTSStmt.Exec(ch.ChunkID); err != nil {
					return fmt.Errorf("delete vector_chunks_fts %q: %w", ch.ChunkID, err)
				}
			}
			existingIDs[ch.ChunkID] = struct{}{}
			if _, err := insFTSStmt.Exec(ch.ChunkID, ch.SourceKind, ch.Title, ch.ContextPrefix, ftsTokens); err != nil {
				return fmt.Errorf("insert vector_chunks_fts %q: %w", ch.ChunkID, err)
			}
		}
	}
	if bulkRebuildFTS {
		if err := rebuildVectorChunksFTSTx(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteVectorChunksByPath atomically deletes vector_chunks (along with their
// vector_chunks_fts and chunk_symbol_links entries) matching sourcePath.
func (s *Store) DeleteVectorChunksByPath(sourcePath string) (int64, error) {
	if sourcePath == "" {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`DELETE FROM vector_chunks_fts WHERE chunk_id IN (SELECT chunk_id FROM vector_chunks WHERE source_path = ?)`,
		sourcePath,
	); err != nil {
		return 0, fmt.Errorf("delete vector_chunks_fts by path %q: %w", sourcePath, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM chunk_symbol_links WHERE chunk_id IN (SELECT chunk_id FROM vector_chunks WHERE source_path = ?)`,
		sourcePath,
	); err != nil {
		return 0, fmt.Errorf("delete chunk_symbol_links by path %q: %w", sourcePath, err)
	}
	res, err := tx.Exec(`DELETE FROM vector_chunks WHERE source_path = ?`, sourcePath)
	if err != nil {
		return 0, fmt.Errorf("delete vector_chunks by path %q: %w", sourcePath, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected deleting vector_chunks by path %q: %w", sourcePath, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteDeterministicVectorChunksByPathAndKinds atomically deletes deterministic
// vector_chunks (and their FTS5 and chunk_symbol_links rows) matching sourcePath
// and one of sourceKinds. Human-verified decisions (author_type='human_verified')
// and pending_decisions are never touched.
func (s *Store) DeleteDeterministicVectorChunksByPathAndKinds(sourcePath string, sourceKinds []string) (int64, error) {
	if sourcePath == "" || len(sourceKinds) == 0 {
		return 0, nil
	}
	cleanKinds := make([]string, 0, len(sourceKinds))
	for _, k := range sourceKinds {
		if k != "" {
			cleanKinds = append(cleanKinds, k)
		}
	}
	if len(cleanKinds) == 0 {
		return 0, nil
	}

	args := make([]any, 0, 1+len(cleanKinds))
	args = append(args, sourcePath)
	for _, k := range cleanKinds {
		args = append(args, k)
	}
	whereClause := `source_path = ? AND author_type = 'deterministic' AND source_kind IN (` + placeholders(len(cleanKinds)) + `)`

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`DELETE FROM vector_chunks_fts WHERE chunk_id IN (SELECT chunk_id FROM vector_chunks WHERE `+whereClause+`)`,
		args...,
	); err != nil {
		return 0, fmt.Errorf("delete deterministic vector_chunks_fts for %q: %w", sourcePath, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM chunk_symbol_links WHERE chunk_id IN (SELECT chunk_id FROM vector_chunks WHERE `+whereClause+`)`,
		args...,
	); err != nil {
		return 0, fmt.Errorf("delete deterministic chunk_symbol_links for %q: %w", sourcePath, err)
	}
	res, err := tx.Exec(`DELETE FROM vector_chunks WHERE `+whereClause, args...)
	if err != nil {
		return 0, fmt.Errorf("delete deterministic vector_chunks for %q: %w", sourcePath, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected deleting deterministic vector_chunks for %q: %w", sourcePath, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteVectorChunk deletes a single vector_chunk and its FTS5 and link rows.
func (s *Store) DeleteVectorChunk(chunkID string) error {
	if chunkID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM vector_chunks_fts WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete vector_chunks_fts %q: %w", chunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM chunk_symbol_links WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete chunk_symbol_links %q: %w", chunkID, err)
	}
	if _, err := tx.Exec(`DELETE FROM vector_chunks WHERE chunk_id = ?`, chunkID); err != nil {
		return fmt.Errorf("delete vector_chunk %q: %w", chunkID, err)
	}
	return tx.Commit()
}

// PurgeDanglingChunkSymbolLinks removes chunk_symbol_links whose symbol_id no
// longer exists in symbols for viewGen, and deletes orphaned source_kind='code'
// chunks that have zero remaining links (returning total purged rows).
func (s *Store) PurgeDanglingChunkSymbolLinks(viewGen int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	linkRes, err := tx.Exec(`DELETE FROM chunk_symbol_links
		WHERE NOT EXISTS (
			SELECT 1 FROM symbols s
			WHERE s.view_gen = ? AND s.symbol_id = chunk_symbol_links.symbol_id
		)`, viewGen)
	if err != nil {
		return 0, fmt.Errorf("purge dangling chunk_symbol_links (view_gen=%d): %w", viewGen, err)
	}
	linksDeleted, err := linkRes.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected purging links: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM vector_chunks_fts
		WHERE chunk_id IN (
			SELECT vc.chunk_id FROM vector_chunks vc
			WHERE vc.source_kind = 'code'
			  AND NOT EXISTS (SELECT 1 FROM chunk_symbol_links csl WHERE csl.chunk_id = vc.chunk_id)
		)`); err != nil {
		return 0, fmt.Errorf("purge zombie vector_chunks_fts: %w", err)
	}

	chunkRes, err := tx.Exec(`DELETE FROM vector_chunks
		WHERE source_kind = 'code'
		  AND NOT EXISTS (SELECT 1 FROM chunk_symbol_links csl WHERE csl.chunk_id = vector_chunks.chunk_id)`)
	if err != nil {
		return 0, fmt.Errorf("purge zombie code vector_chunks: %w", err)
	}
	chunksDeleted, err := chunkRes.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected purging zombie code chunks: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return linksDeleted + chunksDeleted, nil
}

// MarkDriftSuspectBySymbol marks non-quarantined, non-code, non-superseded chunks
// linked to symbolID whose linked_code_hash differs from newCodeHash as 'suspect_drift'.
func (s *Store) MarkDriftSuspectBySymbol(symbolID, newCodeHash string) (int64, error) {
	if symbolID == "" || newCodeHash == "" {
		return 0, nil
	}
	res, err := s.db.Exec(`UPDATE vector_chunks
		SET drift_status = 'suspect_drift'
		WHERE source_kind <> 'code'
		  AND (superseded_by IS NULL OR superseded_by = '')
		  AND drift_status <> 'superseded'
		  AND drift_status <> 'suspect_drift'
		  AND drift_status <> 'orphaned_drift'
		  AND drift_status <> 'quarantined_untrusted'
		  AND author_type <> 'quarantined_untrusted'
		  AND linked_code_hash <> ''
		  AND linked_code_hash <> ?
		  AND chunk_id IN (SELECT chunk_id FROM chunk_symbol_links WHERE symbol_id = ?)`,
		newCodeHash, symbolID,
	)
	if err != nil {
		return 0, fmt.Errorf("mark drift suspect for symbol %q: %w", symbolID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected marking drift suspect for %q: %w", symbolID, err)
	}
	return n, nil
}

// MarkDriftOrphanedBySymbol sets drift_status = 'orphaned_drift' on non-quarantined
// active non-code chunks linked to symbolID (preserving human_verified chunks
// without deleting them) and returns the affected row count.
func (s *Store) MarkDriftOrphanedBySymbol(symbolID string) (int64, error) {
	if symbolID == "" {
		return 0, nil
	}
	res, err := s.db.Exec(`UPDATE vector_chunks
		SET drift_status = 'orphaned_drift'
		WHERE source_kind <> 'code'
		  AND (superseded_by IS NULL OR superseded_by = '')
		  AND valid_until IS NULL
		  AND drift_status NOT IN ('superseded', 'quarantined_untrusted', 'orphaned_drift')
		  AND author_type <> 'quarantined_untrusted'
		  AND chunk_id IN (SELECT chunk_id FROM chunk_symbol_links WHERE symbol_id = ?)`,
		symbolID,
	)
	if err != nil {
		return 0, fmt.Errorf("mark drift orphaned for symbol %q: %w", symbolID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected marking drift orphaned for %q: %w", symbolID, err)
	}
	return n, nil
}

// SupersedeVectorChunk closes the validity window of oldChunkID at atUnix and
// marks it superseded by newChunkID after enforcing governance, quarantine, and
// corpus-isolation guards.
func (s *Store) SupersedeVectorChunk(oldChunkID, newChunkID string, atUnix int64) error {
	oldChunkID = strings.TrimSpace(oldChunkID)
	newChunkID = strings.TrimSpace(newChunkID)
	if oldChunkID == "" {
		return fmt.Errorf("supersede vector_chunk: empty oldChunkID")
	}
	if newChunkID == "" || oldChunkID == newChunkID {
		return fmt.Errorf("supersede vector_chunk %q -> %q invalid: %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin supersede vector_chunk tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		oldSourceKind   string
		oldVerified     int
		oldAuthorType   string
		oldDriftStatus  string
		oldValidUntil   sql.NullInt64
		oldSupersededBy string
	)
	err = tx.QueryRow(`SELECT source_kind, verified, author_type, drift_status, valid_until, COALESCE(superseded_by, '')
		FROM vector_chunks WHERE chunk_id = ?`, oldChunkID).Scan(
		&oldSourceKind, &oldVerified, &oldAuthorType, &oldDriftStatus, &oldValidUntil, &oldSupersededBy,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("supersede vector_chunk %q: %w", oldChunkID, sql.ErrNoRows)
	}
	if err != nil {
		return fmt.Errorf("load supersede target %q: %w", oldChunkID, err)
	}

	var (
		newSourceKind  string
		newVerified    int
		newAuthorType  string
		newDriftStatus string
	)
	newErr := tx.QueryRow(`SELECT source_kind, verified, author_type, drift_status
		FROM vector_chunks WHERE chunk_id = ?`, newChunkID).Scan(
		&newSourceKind, &newVerified, &newAuthorType, &newDriftStatus,
	)
	if newErr != nil && !errors.Is(newErr, sql.ErrNoRows) {
		return fmt.Errorf("load supersede source %q: %w", newChunkID, newErr)
	}
	newExists := newErr == nil

	if oldDriftStatus == "quarantined_untrusted" || oldAuthorType == "quarantined_untrusted" {
		return fmt.Errorf("supersede vector_chunk %q -> %q (target quarantined): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
	}
	if newExists && (newDriftStatus == "quarantined_untrusted" || newAuthorType == "quarantined_untrusted") {
		return fmt.Errorf("supersede vector_chunk %q -> %q (source quarantined): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
	}
	if oldSourceKind == "code" || oldSourceKind == "commit" {
		return fmt.Errorf("supersede vector_chunk %q -> %q (immutable source_kind %q): %w: %w", oldChunkID, newChunkID, oldSourceKind, ErrSupersedeBlocked, sql.ErrNoRows)
	}
	if isDecisionSupersedeChunk(oldChunkID, oldSourceKind) {
		if !newExists || (newVerified == 0 && newAuthorType != "human_verified") || newSourceKind != "decision" {
			return fmt.Errorf("supersede vector_chunk %q -> %q (protected decision target): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
		}
	}

	isDeterministicSource := newExists && newVerified == 0 && newAuthorType != "human_verified" && newAuthorType != "human"
	if isDeterministicSource {
		if oldVerified != 0 || oldAuthorType == "human_verified" || oldAuthorType == "human" {
			return fmt.Errorf("supersede vector_chunk %q -> %q (protected verified/human target): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
		}
		if newSourceKind == "decision" {
			return fmt.Errorf("supersede vector_chunk %q -> %q (unverified decision source): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
		}
		if oldSourceKind != newSourceKind {
			return fmt.Errorf("supersede vector_chunk %q (%s) -> %q (%s) (cross-corpus): %w: %w", oldChunkID, oldSourceKind, newChunkID, newSourceKind, ErrSupersedeBlocked, sql.ErrNoRows)
		}
		if (oldValidUntil.Valid || oldSupersededBy != "") && oldSupersededBy != newChunkID {
			return fmt.Errorf("supersede vector_chunk %q -> %q (already superseded by %q): %w: %w", oldChunkID, newChunkID, oldSupersededBy, ErrSupersedeBlocked, sql.ErrNoRows)
		}
	} else if !newExists {
		if oldSourceKind == "policy" || strings.HasPrefix(strings.ToLower(oldChunkID), "policy:") {
			return fmt.Errorf("supersede vector_chunk %q -> %q (protected policy target): %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
		}
	}

	var (
		res  sql.Result
		uerr error
	)
	if isDeterministicSource {
		res, uerr = tx.Exec(`UPDATE vector_chunks
			SET valid_until = ?, superseded_by = ?, drift_status = 'superseded'
			WHERE chunk_id = ?
			  AND verified = 0
			  AND author_type NOT IN ('human_verified', 'human', 'quarantined_untrusted')
			  AND source_kind = ?
			  AND source_kind NOT IN ('decision', 'code', 'commit')
			  AND LOWER(chunk_id) NOT LIKE 'decision:%'
			  AND LOWER(chunk_id) NOT LIKE 'dec:%'
			  AND drift_status <> 'quarantined_untrusted'
			  AND ((valid_until IS NULL AND (superseded_by IS NULL OR superseded_by = '')) OR superseded_by = ?)`,
			atUnix, newChunkID, oldChunkID, newSourceKind, newChunkID,
		)
	} else {
		res, uerr = tx.Exec(`UPDATE vector_chunks
			SET valid_until = ?, superseded_by = ?, drift_status = 'superseded'
			WHERE chunk_id = ?
			  AND drift_status <> 'quarantined_untrusted'
			  AND author_type <> 'quarantined_untrusted'`,
			atUnix, newChunkID, oldChunkID,
		)
	}
	if uerr != nil {
		return fmt.Errorf("supersede vector_chunk %q -> %q: %w", oldChunkID, newChunkID, uerr)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected superseding vector_chunk %q: %w", oldChunkID, err)
	}
	if n == 0 {
		return fmt.Errorf("supersede vector_chunk %q -> %q: %w: %w", oldChunkID, newChunkID, ErrSupersedeBlocked, sql.ErrNoRows)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit supersede vector_chunk %q: %w", oldChunkID, err)
	}
	return nil
}

func isDecisionSupersedeChunk(chunkID, sourceKind string) bool {
	if strings.EqualFold(strings.TrimSpace(sourceKind), "decision") {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(chunkID))
	return strings.HasPrefix(low, "decision:") || strings.HasPrefix(low, "dec:")
}

// InsertChunkSymbolLinks persists bidirectional N:M chunk<->symbol links.
func (s *Store) InsertChunkSymbolLinks(links []model.ChunkSymbolLink) error {
	if len(links) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO chunk_symbol_links
		(chunk_id, symbol_id, role, weight, provenance) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, l := range links {
		weight := l.Weight
		if weight == 0 {
			weight = 1.0
		}
		prov := l.Provenance
		if prov == "" {
			prov = "deterministic"
		}
		if _, err := stmt.Exec(l.ChunkID, l.SymbolID, l.Role, weight, prov); err != nil {
			return fmt.Errorf("insert chunk_symbol_link %q/%q/%q: %w", l.ChunkID, l.SymbolID, l.Role, err)
		}
	}
	return tx.Commit()
}

// InsertSafetyFindings persists static safety, liveness, logic, and security findings.
func (s *Store) InsertSafetyFindings(findings []model.SafetyFinding) error {
	if len(findings) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT INTO safety_findings
		(view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, f := range findings {
		prov := f.Provenance
		if prov == 0 {
			prov = model.TierStaticFlow
		}
		if _, err := stmt.Exec(
			f.ViewGen, f.SymPK, f.Category, f.RuleID, f.Severity,
			f.FileLine, f.EvidenceJSON, int(prov),
		); err != nil {
			return fmt.Errorf("insert safety_finding rule=%q sym=%d: %w", f.RuleID, f.SymPK, err)
		}
	}
	return tx.Commit()
}

// RebuildSymbolFTS rebuilds the declaration-only FTS5 entries for viewGen.
func (s *Store) RebuildSymbolFTS(viewGen int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM symbol_fts WHERE view_gen = ?`, viewGen); err != nil {
		return fmt.Errorf("clear symbol_fts for view_gen %d: %w", viewGen, err)
	}
	if _, err := tx.Exec(`INSERT INTO symbol_fts (sym_pk, view_gen, layer, name, qualified_name, signature, doc_summary, search_tokens)
		SELECT sym_pk, view_gen, layer, name, qualified_name, signature, doc_summary, search_tokens
		FROM symbols WHERE view_gen = ?`, viewGen); err != nil {
		return fmt.Errorf("populate symbol_fts for view_gen %d: %w", viewGen, err)
	}
	return tx.Commit()
}

// RebuildVectorChunksFTS rebuilds the vector_chunks_fts index from vector_chunks in a single pass.
func (s *Store) RebuildVectorChunksFTS() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := rebuildVectorChunksFTSTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func rebuildVectorChunksFTSTx(tx *sql.Tx) error {
	if _, err := tx.Exec(`DELETE FROM vector_chunks_fts`); err != nil {
		return fmt.Errorf("clear vector_chunks_fts: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens)
		SELECT chunk_id, source_kind, title, context_prefix, search_tokens
		FROM vector_chunks`); err != nil {
		return fmt.Errorf("populate vector_chunks_fts: %w", err)
	}
	return nil
}

// mergeVectorChunkFTSTokens merges caller-supplied SearchTokens with tokenized
// Title, ContextPrefix, and BodyText so FTS5 always indexes full chunk content.
func mergeVectorChunkFTSTokens(ch model.VectorChunk) string {
	tokens := bm25.Tokenize(ch.Title + " " + ch.ContextPrefix + " " + ch.BodyText)
	if extra := strings.Fields(ch.SearchTokens); len(extra) > 0 {
		merged := make([]string, 0, len(extra)+len(tokens))
		merged = append(merged, extra...)
		merged = append(merged, tokens...)
		tokens = merged
	}
	return dedupSearchTokens(tokens)
}

func queryExistingVectorChunkIDs(tx *sql.Tx, chunks []model.VectorChunk) (map[string]struct{}, error) {
	uniqueIDs := make([]string, 0, len(chunks))
	seen := make(map[string]struct{}, len(chunks))
	for _, ch := range chunks {
		if ch.ChunkID == "" {
			continue
		}
		if _, ok := seen[ch.ChunkID]; ok {
			continue
		}
		seen[ch.ChunkID] = struct{}{}
		uniqueIDs = append(uniqueIDs, ch.ChunkID)
	}
	existing := make(map[string]struct{})
	const batchSize = 500
	for start := 0; start < len(uniqueIDs); start += batchSize {
		end := start + batchSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		batch := uniqueIDs[start:end]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := tx.Query(`SELECT chunk_id FROM vector_chunks WHERE chunk_id IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("query existing vector_chunks: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan existing chunk_id: %w", err)
			}
			existing[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate existing chunk_ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close existing chunk_ids rows: %w", err)
		}
	}
	return existing, nil
}

// SetManifest replaces all manifest key/value pairs in a single transaction.
func (s *Store) SetManifest(kv map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM manifest`); err != nil {
		return fmt.Errorf("clear manifest: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO manifest (key, value) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for k, v := range kv {
		if _, err := stmt.Exec(k, v); err != nil {
			return fmt.Errorf("insert manifest key %q: %w", k, err)
		}
	}
	return tx.Commit()
}

// SetManifestKey upserts a single manifest key/value pair.
func (s *Store) SetManifestKey(key, value string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO manifest (key, value) VALUES (?, ?)`, key, value)
	if err != nil {
		return fmt.Errorf("set manifest key %q: %w", key, err)
	}
	return nil
}

// GetManifest returns all key/value pairs from the manifest table.
func (s *Store) GetManifest() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM manifest`)
	if err != nil {
		return nil, fmt.Errorf("query manifest: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan manifest: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate manifest: %w", err)
	}
	return out, nil
}

// GetManifestKey fetches a single manifest value by key.
func (s *Store) GetManifestKey(key string) (string, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM manifest WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get manifest key %q: %w", key, err)
	}
	return v, true, nil
}

func dedupSearchTokens(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

func packInt64s(vals []int64) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*8)
	for i, v := range vals {
		binary.LittleEndian.PutUint64(buf[i*8:], uint64(v))
	}
	return buf
}

func unpackInt64s(b []byte) []int64 {
	n := len(b) / 8
	if n == 0 {
		return nil
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = int64(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return out
}

func packUint16s(vals []uint16) []byte {
	if len(vals) == 0 {
		return nil
	}
	buf := make([]byte, len(vals)*2)
	for i, v := range vals {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return buf
}

func unpackUint16s(b []byte) []uint16 {
	n := len(b) / 2
	if n == 0 {
		return nil
	}
	out := make([]uint16, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return out
}

func packFloat32s(vals []float32) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func unpackFloat32s(b []byte) []float32 {
	n := len(b) / 4
	if n == 0 {
		return nil
	}
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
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

func packInt8s(vals []int8) []byte {
	if len(vals) == 0 {
		return nil
	}
	buf := make([]byte, len(vals))
	for i, v := range vals {
		buf[i] = byte(v)
	}
	return buf
}

func unpackInt8s(b []byte) []int8 {
	if len(b) == 0 {
		return nil
	}
	out := make([]int8, len(b))
	for i, v := range b {
		out[i] = int8(v)
	}
	return out
}
