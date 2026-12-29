package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/jackc/pgx/v5"
)

var (
	_ spi.GraphBuildPort        = (*Store)(nil)
	_ spi.ChangeHistoryWriter   = (*Store)(nil)
	_ spi.VectorMaintenancePort = (*Store)(nil)
	_ spi.GraphBuildPort        = (*graphPort)(nil)
	_ spi.ChangeHistoryWriter   = (*graphPort)(nil)
	_ spi.VectorMaintenancePort = (*vectorPort)(nil)
)

// GetBuildConfig retrieves a build_configs entry by config_bit.
func (s *Store) GetBuildConfig(configBit int) (model.BuildConfig, bool, error) {
	var cfg model.BuildConfig
	err := s.pool.QueryRow(s.ctx,
		`SELECT config_bit, config_id, build_system, target_triple, toolchain_hash, scope_digest
		 FROM build_configs WHERE config_bit = $1`,
		configBit,
	).Scan(&cfg.ConfigBit, &cfg.ConfigID, &cfg.BuildSystem, &cfg.TargetTriple, &cfg.ToolchainHash, &cfg.ScopeDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.BuildConfig{}, false, nil
	}
	if err != nil {
		return model.BuildConfig{}, false, fmt.Errorf("postgres: get build_config %d: %w", configBit, err)
	}
	return cfg, true, nil
}

// AbortViewGen removes an uncommitted ('building') shadow view_generation and
// its generation-scoped rows. Active or retired generations are never modified.
func (s *Store) AbortViewGen(viewGen int64) error {
	if viewGen <= 0 || s == nil || s.pool == nil {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin abort view_gen %d: %w", viewGen, err)
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	var state string
	err = tx.QueryRow(s.ctx, `SELECT state FROM view_generations WHERE view_gen = $1 FOR UPDATE`, viewGen).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("postgres: check view_gen %d state: %w", viewGen, err)
	}
	if state != "building" {
		return nil
	}

	stmts := []string{
		`DELETE FROM safety_findings WHERE view_gen = $1`,
		`DELETE FROM reach_index WHERE view_gen = $1`,
		`DELETE FROM unresolved_refs WHERE view_gen = $1`,
		`DELETE FROM edges WHERE view_gen = $1`,
		`DELETE FROM stmt_facts WHERE owner_pk IN (SELECT sym_pk FROM symbols WHERE view_gen = $1)`,
		`DELETE FROM symbols WHERE view_gen = $1`,
		`DELETE FROM file_trigrams WHERE view_gen = $1`,
		`DELETE FROM file_deps WHERE view_gen = $1`,
		`DELETE FROM file_blobs WHERE view_gen = $1`,
		`DELETE FROM view_generations WHERE view_gen = $1 AND state = 'building'`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(s.ctx, stmt, viewGen); err != nil {
			return fmt.Errorf("postgres: abort view_gen %d: %w", viewGen, err)
		}
	}
	return tx.Commit(s.ctx)
}

// ListFileBlobMeta returns file_blobs metadata ordered by file_id ascending without content payload.
func (s *Store) ListFileBlobMeta(viewGen int64) ([]model.FileBlob, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count
		 FROM file_blobs WHERE view_gen = $1 ORDER BY file_id ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list file_blobs meta view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []model.FileBlob
	for rows.Next() {
		var fb model.FileBlob
		var layer string
		if err := rows.Scan(&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer, &fb.SHA256, &fb.ByteLen, &fb.LineCount); err != nil {
			return nil, fmt.Errorf("postgres: scan file_blob meta: %w", err)
		}
		fb.Layer = model.Layer(layer)
		out = append(out, fb)
	}
	return out, rows.Err()
}

// ListReachEntries returns all precomputed reach_index rows for viewGen.
func (s *Store) ListReachEntries(viewGen int64) ([]model.ReachEntry, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev
		 FROM reach_index WHERE view_gen = $1 ORDER BY target_pk ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list reach_index view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []model.ReachEntry
	for rows.Next() {
		var e model.ReachEntry
		var d1, d2, lFwd, lRev []byte
		if err := rows.Scan(&e.ViewGen, &e.TargetPK, &d1, &d2, &e.D3Count, &e.Truncated, &lFwd, &lRev); err != nil {
			return nil, fmt.Errorf("postgres: scan reach_index: %w", err)
		}
		e.D1PKs = decodeInt64Slice(d1)
		e.D2PKs = decodeInt64Slice(d2)
		e.LandmarkFwd = decodeUint16Slice(lFwd)
		e.LandmarkRev = decodeUint16Slice(lRev)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListStmtFacts returns all stmt_facts owned by symbols in viewGen.
func (s *Store) ListStmtFacts(viewGen int64) ([]model.StmtFact, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT sf.owner_pk, sf.stmt_ord, sf.parent_ord, sf.fact_kind,
		        sf.start_line, sf.end_line, COALESCE(sf.target_pk, 0), sf.flags, sf.meta_tag
		 FROM stmt_facts sf JOIN symbols sym ON sym.sym_pk = sf.owner_pk
		 WHERE sym.view_gen = $1
		 ORDER BY sf.owner_pk ASC, sf.stmt_ord ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list stmt_facts view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []model.StmtFact
	for rows.Next() {
		var f model.StmtFact
		var kind int
		var flags uint32
		if err := rows.Scan(&f.OwnerPK, &f.StmtOrd, &f.ParentOrd, &kind, &f.StartLine, &f.EndLine, &f.TargetPK, &flags, &f.MetaTag); err != nil {
			return nil, fmt.Errorf("postgres: scan stmt_fact: %w", err)
		}
		f.FactKind = model.FactKindID(kind)
		f.Flags = flags
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListUnresolvedRefs returns all unresolved_refs for viewGen.
func (s *Store) ListUnresolvedRefs(viewGen int64) ([]model.UnresolvedRef, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT view_gen, src_pk, line, written_target, reason
		 FROM unresolved_refs WHERE view_gen = $1
		 ORDER BY src_pk ASC, line ASC, written_target ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list unresolved_refs view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []model.UnresolvedRef
	for rows.Next() {
		var r model.UnresolvedRef
		if err := rows.Scan(&r.ViewGen, &r.SrcPK, &r.Line, &r.WrittenTarget, &r.Reason); err != nil {
			return nil, fmt.Errorf("postgres: scan unresolved_ref: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSafetyFindings returns all safety_findings for viewGen.
func (s *Store) ListSafetyFindings(viewGen int64) ([]model.SafetyFinding, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT finding_id, view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		 FROM safety_findings WHERE view_gen = $1
		 ORDER BY sym_pk ASC, file_line ASC, rule_id ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list safety_findings view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []model.SafetyFinding
	for rows.Next() {
		var f model.SafetyFinding
		var prov int
		if err := rows.Scan(&f.FindingID, &f.ViewGen, &f.SymPK, &f.Category, &f.RuleID, &f.Severity, &f.FileLine, &f.EvidenceJSON, &prov); err != nil {
			return nil, fmt.Errorf("postgres: scan safety_finding: %w", err)
		}
		f.Provenance = model.ProvenanceTier(prov)
		out = append(out, f)
	}
	return out, rows.Err()
}

// InsertChangeRequests upserts normalized commit/PR change_requests and parent links.
func (s *Store) InsertChangeRequests(crs []model.ChangeRequest) error {
	if len(crs) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin insert change_requests: %w", err)
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, cr := range crs {
		src := cr.IntentSource
		if src == "" {
			src = "commit_msg"
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO change_requests (cr_id, repo, pr_number, title, intent_summary, intent_source, author_role, committed_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT (cr_id) DO UPDATE SET
			   repo=EXCLUDED.repo, pr_number=EXCLUDED.pr_number, title=EXCLUDED.title,
			   intent_summary=EXCLUDED.intent_summary, intent_source=EXCLUDED.intent_source,
			   author_role=EXCLUDED.author_role, committed_at=EXCLUDED.committed_at`,
			cr.CRID, cr.Repo, cr.PRNumber, cr.Title, cr.IntentSummary, src, cr.AuthorRole, cr.CommittedAt,
		); err != nil {
			return fmt.Errorf("postgres: insert change_request %s: %w", cr.CRID, err)
		}
	}
	for _, cr := range crs {
		for _, parent := range cr.ParentCRIDs {
			if parent == "" || parent == cr.CRID {
				continue
			}
			if _, err := tx.Exec(s.ctx,
				`INSERT INTO change_request_parents (child_cr_id, parent_cr_id)
				 SELECT $1, $2 WHERE EXISTS (SELECT 1 FROM change_requests WHERE cr_id = $2)
				 ON CONFLICT (child_cr_id, parent_cr_id) DO NOTHING`,
				cr.CRID, parent,
			); err != nil {
				return fmt.Errorf("postgres: insert change_request_parent %s->%s: %w", cr.CRID, parent, err)
			}
		}
	}
	return tx.Commit(s.ctx)
}

// InsertSymbolChanges upserts symbol_changes records.
func (s *Store) InsertSymbolChanges(changes []model.SymbolChange) error {
	if len(changes) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin insert symbol_changes: %w", err)
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, ch := range changes {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO symbol_changes (symbol_id, cr_id, change_kind, lines_delta)
			 VALUES ($1,$2,$3,$4)
			 ON CONFLICT (symbol_id, cr_id) DO UPDATE SET
			   change_kind=EXCLUDED.change_kind, lines_delta=EXCLUDED.lines_delta`,
			ch.SymbolID, ch.CRID, ch.ChangeKind, ch.LinesDelta,
		); err != nil {
			return fmt.Errorf("postgres: insert symbol_change (%s,%s): %w", ch.SymbolID, ch.CRID, err)
		}
	}
	return tx.Commit(s.ctx)
}

// ListChunkLinksByChunkIDs hydrates chunk_symbol_links for chunkIDs.
func (s *Store) ListChunkLinksByChunkIDs(ctx context.Context, chunkIDs []string) ([]model.ChunkSymbolLink, error) {
	if ctx == nil {
		ctx = s.ctx
	}
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT chunk_id, symbol_id, role, weight, provenance
		 FROM chunk_symbol_links
		 WHERE chunk_id = ANY($1)
		 ORDER BY weight DESC, symbol_id ASC, role ASC`,
		chunkIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list chunk_symbol_links: %w", err)
	}
	defer rows.Close()

	var out []model.ChunkSymbolLink
	for rows.Next() {
		var l model.ChunkSymbolLink
		if err := rows.Scan(&l.ChunkID, &l.SymbolID, &l.Role, &l.Weight, &l.Provenance); err != nil {
			return nil, fmt.Errorf("postgres: scan chunk_symbol_link: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListDeterministicSourcePaths returns sorted distinct non-empty source paths
// for deterministic vector_chunks matching sourceKinds.
func (s *Store) ListDeterministicSourcePaths(sourceKinds []string) ([]string, error) {
	if len(sourceKinds) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(s.ctx,
		`SELECT DISTINCT source_path FROM vector_chunks
		 WHERE author_type = 'deterministic'
		   AND source_kind = ANY($1)
		   AND source_path <> ''
		 ORDER BY source_path ASC`,
		sourceKinds,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list deterministic source paths: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("postgres: scan deterministic source path: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListDeterministicDocFingerprints returns deterministic markdown/empty-language
// document chunk fingerprints for sourceKinds.
func (s *Store) ListDeterministicDocFingerprints(sourceKinds []string) ([]spi.DeterministicDocFingerprint, error) {
	if len(sourceKinds) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(s.ctx,
		`SELECT chunk_id, source_kind, source_path, title, body_text, context_prefix, valid_from, valid_until
		 FROM vector_chunks
		 WHERE source_kind = ANY($1)
		   AND author_type = 'deterministic'
		   AND (language = 'markdown' OR language = '')
		   AND source_path <> ''
		 ORDER BY chunk_id ASC`,
		sourceKinds,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list deterministic doc fingerprints: %w", err)
	}
	defer rows.Close()

	var out []spi.DeterministicDocFingerprint
	for rows.Next() {
		var fp spi.DeterministicDocFingerprint
		var vu sql.NullInt64
		if err := rows.Scan(&fp.ChunkID, &fp.SourceKind, &fp.SourcePath, &fp.Title, &fp.BodyText, &fp.ContextPrefix, &fp.ValidFrom, &vu); err != nil {
			return nil, fmt.Errorf("postgres: scan deterministic doc fingerprint: %w", err)
		}
		if vu.Valid {
			v := vu.Int64
			fp.ValidUntil = &v
		}
		out = append(out, fp)
	}
	return out, rows.Err()
}

// ListDanglingLinkedSymbolIDs returns sorted symbol_ids in chunk_symbol_links
// absent from symbols(viewGen).
func (s *Store) ListDanglingLinkedSymbolIDs(viewGen int64) ([]string, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT DISTINCT csl.symbol_id
		 FROM chunk_symbol_links csl
		 WHERE NOT EXISTS (
		   SELECT 1 FROM symbols sym
		   WHERE sym.view_gen = $1 AND sym.symbol_id = csl.symbol_id
		 )
		 ORDER BY csl.symbol_id ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list dangling linked symbol_ids view_gen=%d: %w", viewGen, err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("postgres: scan dangling symbol_id: %w", err)
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}
