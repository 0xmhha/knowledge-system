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

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
)

// FileTrigram represents one inverted-index posting list row in file_trigrams.
type FileTrigram struct {
	ViewGen        int64
	Layer          int
	Trigram        [3]byte
	PostingRoaring []byte
}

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

// InsertVectorChunks persists embedded vector chunks with little-endian float32 vectors.
func (s *Store) InsertVectorChunks(chunks []model.VectorChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO vector_chunks
		(chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, ch := range chunks {
		verified := 0
		if ch.Verified {
			verified = 1
		}
		dims := ch.Dims
		if dims == 0 {
			dims = len(ch.VecF32)
		}
		if _, err := stmt.Exec(
			ch.ChunkID, ch.SourceKind, ch.Language, ch.Title, ch.BodyText,
			verified, ch.CreatedAt, ch.EmbedModel, dims, packFloat32s(ch.VecF32),
		); err != nil {
			return fmt.Errorf("insert vector_chunk %q: %w", ch.ChunkID, err)
		}
	}
	return tx.Commit()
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
