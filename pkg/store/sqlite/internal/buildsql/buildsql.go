// Package buildsql implements narrow SQLite queries backing spi.GraphBuildPort
// and spi.VectorMaintenancePort.
package buildsql

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// GetBuildConfig retrieves build_configs by config_bit.
func GetBuildConfig(db *sql.DB, configBit int) (model.BuildConfig, bool, error) {
	var cfg model.BuildConfig
	err := db.QueryRow(
		`SELECT config_bit, config_id, build_system, target_triple, toolchain_hash, scope_digest
		 FROM build_configs WHERE config_bit = ?`,
		configBit,
	).Scan(&cfg.ConfigBit, &cfg.ConfigID, &cfg.BuildSystem, &cfg.TargetTriple, &cfg.ToolchainHash, &cfg.ScopeDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return model.BuildConfig{}, false, nil
	}
	if err != nil {
		return model.BuildConfig{}, false, fmt.Errorf("sqlite: get build_config %d: %w", configBit, err)
	}
	return cfg, true, nil
}

// AbortViewGen removes an uncommitted ('building') shadow view_generation and
// its generation-scoped rows. Active or retired generations are never modified.
func AbortViewGen(db *sql.DB, viewGen int64) error {
	if viewGen <= 0 || db == nil {
		return nil
	}
	var state string
	err := db.QueryRow(`SELECT state FROM view_generations WHERE view_gen = ?`, viewGen).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sqlite: check view_gen %d state: %w", viewGen, err)
	}
	if state != "building" {
		return nil
	}
	stmts := []string{
		`DELETE FROM symbol_fts WHERE view_gen = ?`,
		`DELETE FROM safety_findings WHERE view_gen = ?`,
		`DELETE FROM reach_index WHERE view_gen = ?`,
		`DELETE FROM unresolved_refs WHERE view_gen = ?`,
		`DELETE FROM edges WHERE view_gen = ?`,
		`DELETE FROM stmt_facts WHERE owner_pk IN (SELECT sym_pk FROM symbols WHERE view_gen = ?)`,
		`DELETE FROM symbols WHERE view_gen = ?`,
		`DELETE FROM file_trigrams WHERE view_gen = ?`,
		`DELETE FROM file_deps WHERE view_gen = ?`,
		`DELETE FROM file_blobs WHERE view_gen = ?`,
		`DELETE FROM view_generations WHERE view_gen = ? AND state = 'building'`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt, viewGen); err != nil {
			return fmt.Errorf("sqlite: abort view_gen %d: %w", viewGen, err)
		}
	}
	return nil
}

// ListFileBlobMeta returns file_blobs metadata ordered by file_id ascending
// without decompressing file contents or line offsets.
func ListFileBlobMeta(db *sql.DB, viewGen int64) ([]model.FileBlob, error) {
	rows, err := db.Query(
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count
		 FROM file_blobs WHERE view_gen = ? ORDER BY file_id ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list file_blobs meta view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.FileBlob
	for rows.Next() {
		var fb model.FileBlob
		var layer string
		if err := rows.Scan(&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer, &fb.SHA256, &fb.ByteLen, &fb.LineCount); err != nil {
			return nil, fmt.Errorf("sqlite: scan file_blob meta: %w", err)
		}
		fb.Layer = model.Layer(layer)
		out = append(out, fb)
	}
	return out, rows.Err()
}

// ListReachEntries returns all precomputed reach_index entries for viewGen.
func ListReachEntries(db *sql.DB, viewGen int64) ([]model.ReachEntry, error) {
	rows, err := db.Query(
		`SELECT view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev
		 FROM reach_index WHERE view_gen = ? ORDER BY target_pk ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list reach_index view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.ReachEntry
	for rows.Next() {
		var re model.ReachEntry
		var d1, d2, lmFwd, lmRev []byte
		var trunc int
		if err := rows.Scan(&re.ViewGen, &re.TargetPK, &d1, &d2, &re.D3Count, &trunc, &lmFwd, &lmRev); err != nil {
			return nil, fmt.Errorf("sqlite: scan reach_index: %w", err)
		}
		re.D1PKs = unpackInt64s(d1)
		re.D2PKs = unpackInt64s(d2)
		re.Truncated = trunc != 0
		re.LandmarkFwd = unpackUint16s(lmFwd)
		re.LandmarkRev = unpackUint16s(lmRev)
		out = append(out, re)
	}
	return out, rows.Err()
}

func unpackInt64s(b []byte) []int64 {
	if len(b) < 8 {
		return nil
	}
	n := len(b) / 8
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = int64(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return out
}

func unpackUint16s(b []byte) []uint16 {
	if len(b) < 2 {
		return nil
	}
	n := len(b) / 2
	out := make([]uint16, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return out
}

// ListStmtFacts returns all stmt_facts owned by symbols in viewGen.
func ListStmtFacts(db *sql.DB, viewGen int64) ([]model.StmtFact, error) {
	rows, err := db.Query(
		`SELECT sf.owner_pk, sf.stmt_ord, sf.parent_ord, sf.fact_kind,
		        sf.start_line, sf.end_line, COALESCE(sf.target_pk, 0), sf.flags, sf.meta_tag
		 FROM stmt_facts sf JOIN symbols s ON s.sym_pk = sf.owner_pk
		 WHERE s.view_gen = ?
		 ORDER BY sf.owner_pk ASC, sf.stmt_ord ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list stmt_facts view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.StmtFact
	for rows.Next() {
		var f model.StmtFact
		var kind int
		var flags uint32
		if err := rows.Scan(&f.OwnerPK, &f.StmtOrd, &f.ParentOrd, &kind, &f.StartLine, &f.EndLine, &f.TargetPK, &flags, &f.MetaTag); err != nil {
			return nil, fmt.Errorf("sqlite: scan stmt_fact: %w", err)
		}
		f.FactKind = model.FactKindID(kind)
		f.Flags = flags
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListUnresolvedRefs returns all unresolved_refs for viewGen.
func ListUnresolvedRefs(db *sql.DB, viewGen int64) ([]model.UnresolvedRef, error) {
	rows, err := db.Query(
		`SELECT view_gen, src_pk, line, written_target, reason
		 FROM unresolved_refs WHERE view_gen = ?
		 ORDER BY src_pk ASC, line ASC, written_target ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list unresolved_refs view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.UnresolvedRef
	for rows.Next() {
		var r model.UnresolvedRef
		if err := rows.Scan(&r.ViewGen, &r.SrcPK, &r.Line, &r.WrittenTarget, &r.Reason); err != nil {
			return nil, fmt.Errorf("sqlite: scan unresolved_ref: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSafetyFindings returns all safety_findings for viewGen.
func ListSafetyFindings(db *sql.DB, viewGen int64) ([]model.SafetyFinding, error) {
	rows, err := db.Query(
		`SELECT finding_id, view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		 FROM safety_findings WHERE view_gen = ?
		 ORDER BY sym_pk ASC, file_line ASC, rule_id ASC`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list safety_findings view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.SafetyFinding
	for rows.Next() {
		var f model.SafetyFinding
		var prov int
		if err := rows.Scan(&f.FindingID, &f.ViewGen, &f.SymPK, &f.Category, &f.RuleID, &f.Severity, &f.FileLine, &f.EvidenceJSON, &prov); err != nil {
			return nil, fmt.Errorf("sqlite: scan safety_finding: %w", err)
		}
		f.Provenance = model.ProvenanceTier(prov)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListChunkLinksByChunkIDs hydrates chunk_symbol_links for chunkIDs.
func ListChunkLinksByChunkIDs(ctx context.Context, db *sql.DB, chunkIDs []string) ([]model.ChunkSymbolLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := dedupNonEmpty(chunkIDs)
	if len(clean) == 0 {
		return nil, nil
	}
	const batchSize = 400
	var out []model.ChunkSymbolLink
	for start := 0; start < len(clean); start += batchSize {
		end := start + batchSize
		if end > len(clean) {
			end = len(clean)
		}
		batch := clean[start:end]
		args := make([]any, len(batch))
		phs := make([]string, len(batch))
		for i, id := range batch {
			args[i] = id
			phs[i] = "?"
		}
		query := `SELECT chunk_id, symbol_id, role, weight, provenance
			FROM chunk_symbol_links
			WHERE chunk_id IN (` + strings.Join(phs, ",") + `)
			ORDER BY weight DESC, symbol_id ASC, role ASC`
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list chunk_symbol_links: %w", err)
		}
		for rows.Next() {
			var l model.ChunkSymbolLink
			if err := rows.Scan(&l.ChunkID, &l.SymbolID, &l.Role, &l.Weight, &l.Provenance); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("sqlite: scan chunk_symbol_link: %w", err)
			}
			out = append(out, l)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListDeterministicSourcePaths returns distinct non-empty source_path values
// for deterministic vector_chunks matching sourceKinds.
func ListDeterministicSourcePaths(db *sql.DB, sourceKinds []string) ([]string, error) {
	kinds := dedupNonEmpty(sourceKinds)
	if len(kinds) == 0 {
		return nil, nil
	}
	args := make([]any, len(kinds))
	phs := make([]string, len(kinds))
	for i, k := range kinds {
		args[i] = k
		phs[i] = "?"
	}
	rows, err := db.Query(
		`SELECT DISTINCT source_path FROM vector_chunks
		 WHERE author_type = 'deterministic'
		   AND source_kind IN (`+strings.Join(phs, ",")+`)
		   AND source_path <> ''
		 ORDER BY source_path ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list deterministic source paths: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("sqlite: scan deterministic source path: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListDeterministicDocFingerprints returns deterministic markdown/empty-language
// document chunk fingerprints for sourceKinds.
func ListDeterministicDocFingerprints(db *sql.DB, sourceKinds []string) ([]spi.DeterministicDocFingerprint, error) {
	kinds := dedupNonEmpty(sourceKinds)
	if len(kinds) == 0 {
		return nil, nil
	}
	var out []spi.DeterministicDocFingerprint
	for _, kind := range kinds {
		rows, err := db.Query(`SELECT
			chunk_id, source_kind, source_path, title, body_text, context_prefix, valid_from, valid_until
			FROM vector_chunks
			WHERE source_kind = ?
			  AND author_type = 'deterministic'
			  AND (language = 'markdown' OR language = '')
			  AND source_path <> ''`, kind)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list deterministic doc fingerprints (kind=%s): %w", kind, err)
		}
		for rows.Next() {
			var fp spi.DeterministicDocFingerprint
			var vu sql.NullInt64
			if err := rows.Scan(&fp.ChunkID, &fp.SourceKind, &fp.SourcePath, &fp.Title, &fp.BodyText, &fp.ContextPrefix, &fp.ValidFrom, &vu); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("sqlite: scan deterministic doc fingerprint: %w", err)
			}
			if vu.Valid {
				v := vu.Int64
				fp.ValidUntil = &v
			}
			out = append(out, fp)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListDanglingLinkedSymbolIDs returns sorted symbol_ids referenced in
// chunk_symbol_links that do not exist in symbols for viewGen.
func ListDanglingLinkedSymbolIDs(db *sql.DB, viewGen int64) ([]string, error) {
	rows, err := db.Query(`SELECT DISTINCT csl.symbol_id
		FROM chunk_symbol_links csl
		WHERE NOT EXISTS (
			SELECT 1 FROM symbols s
			WHERE s.view_gen = ? AND s.symbol_id = csl.symbol_id
		)
		ORDER BY csl.symbol_id ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list dangling linked symbol_ids view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sqlite: scan dangling symbol_id: %w", err)
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func dedupNonEmpty(in []string) []string {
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
