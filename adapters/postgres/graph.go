package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
	"github.com/jackc/pgx/v5"
)

func (s *Store) ActiveViewGen() (int64, error) {
	var vg int64
	err := s.pool.QueryRow(s.ctx, `SELECT COALESCE(MAX(view_gen), 0) FROM view_generations WHERE state = 'active'`).Scan(&vg)
	return vg, err
}

func (s *Store) GetViewGen(viewGen int64) (model.ViewGeneration, error) {
	var vg model.ViewGeneration
	var parentGen *int64
	err := s.pool.QueryRow(s.ctx,
		`SELECT view_gen, parent_gen, commit_sha, state, is_incremental, created_at FROM view_generations WHERE view_gen = $1`,
		viewGen,
	).Scan(&vg.ViewGen, &parentGen, &vg.CommitSHA, &vg.State, &vg.IsIncremental, &vg.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ViewGeneration{}, fmt.Errorf("view_gen %d not found", viewGen)
	}
	if err != nil {
		return model.ViewGeneration{}, err
	}
	vg.ParentGen = parentGen
	return vg, nil
}

func (s *Store) BeginViewGen(parentGen int64, commitSHA string, incremental bool) (int64, error) {
	var parent *int64
	if parentGen > 0 {
		parent = &parentGen
	}
	var vg int64
	err := s.pool.QueryRow(s.ctx,
		`INSERT INTO view_generations (parent_gen, commit_sha, state, is_incremental, created_at)
		 VALUES ($1, $2, 'building', $3, $4) RETURNING view_gen`,
		parent, commitSHA, incremental, time.Now().UTC().Unix(),
	).Scan(&vg)
	return vg, err
}

func (s *Store) PublishViewGen(viewGen int64) error {
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	var exists bool
	if err := tx.QueryRow(s.ctx, `SELECT EXISTS(SELECT 1 FROM view_generations WHERE view_gen = $1)`, viewGen).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("view_gen %d not found", viewGen)
	}
	if _, err := tx.Exec(s.ctx, `UPDATE view_generations SET state = 'retired' WHERE state = 'active' AND view_gen <> $1`, viewGen); err != nil {
		return err
	}
	if _, err := tx.Exec(s.ctx, `UPDATE view_generations SET state = 'active' WHERE view_gen = $1`, viewGen); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

func (s *Store) InsertBuildConfig(cfg model.BuildConfig) error {
	_, err := s.pool.Exec(s.ctx,
		`INSERT INTO build_configs (config_bit, config_id, build_system, target_triple, toolchain_hash, scope_digest)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT(config_bit) DO UPDATE SET
		   config_id = excluded.config_id, build_system = excluded.build_system,
		   target_triple = excluded.target_triple, toolchain_hash = excluded.toolchain_hash,
		   scope_digest = excluded.scope_digest`,
		cfg.ConfigBit, cfg.ConfigID, cfg.BuildSystem, cfg.TargetTriple, cfg.ToolchainHash, cfg.ScopeDigest,
	)
	return err
}

func (s *Store) InsertFileBlobs(blobs []model.FileBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, b := range blobs {
		fid := b.FileID
		if fid == 0 {
			fid = identity.FileID(b.ViewGen, b.FilePath)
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
		offsets := b.LineOffsets
		if len(offsets) == 0 && len(b.Content) > 0 {
			offsets = computeLineOffsets(b.Content)
		}
		lineCount := b.LineCount
		if lineCount == 0 && len(offsets) > 0 {
			lineCount = len(offsets)
		}
		layer := string(b.Layer)
		if layer == "" {
			layer = string(model.LayerProduction)
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO file_blobs (file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_raw, line_offsets)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			 ON CONFLICT(file_id) DO UPDATE SET
			   view_gen = excluded.view_gen, file_path = excluded.file_path, language = excluded.language,
			   layer = excluded.layer, sha256 = excluded.sha256, byte_len = excluded.byte_len,
			   line_count = excluded.line_count, content_raw = excluded.content_raw, line_offsets = excluded.line_offsets`,
			fid, b.ViewGen, b.FilePath, b.Language, layer, sha, byteLen, lineCount, b.Content, encodeUint32Slice(offsets),
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetFileBlob(viewGen, fileID int64) (model.FileBlob, bool, error) {
	row := s.pool.QueryRow(s.ctx,
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_raw, line_offsets
		 FROM file_blobs WHERE view_gen = $1 AND file_id = $2`, viewGen, fileID,
	)
	return scanFileBlob(row)
}

func (s *Store) GetFileBlobByPath(viewGen int64, filePath string) (model.FileBlob, bool, error) {
	row := s.pool.QueryRow(s.ctx,
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_raw, line_offsets
		 FROM file_blobs WHERE view_gen = $1 AND file_path = $2`, viewGen, filePath,
	)
	return scanFileBlob(row)
}

func (s *Store) ListFileBlobs(viewGen int64) ([]model.FileBlob, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_raw, line_offsets
		 FROM file_blobs WHERE view_gen = $1 ORDER BY file_id ASC`, viewGen,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.FileBlob
	for rows.Next() {
		fb, ok, err := scanFileBlob(rows)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, fb)
		}
	}
	return out, rows.Err()
}

func (s *Store) GetFileLines(viewGen, fileID int64, startLine, endLine int) (string, error) {
	fb, ok, err := s.GetFileBlob(viewGen, fileID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("file_blob (%d, %d) not found", viewGen, fileID)
	}
	return sliceLines(fb.Content, fb.LineOffsets, startLine, endLine), nil
}

func (s *Store) InsertFileDeps(deps []model.FileDep) error {
	if len(deps) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, d := range deps {
		kind := d.DepKind
		if kind == "" {
			kind = "import"
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO file_deps (view_gen, src_file_id, dep_file_id, dep_kind) VALUES ($1, $2, $3, $4)
			 ON CONFLICT(view_gen, src_file_id, dep_file_id) DO UPDATE SET dep_kind = excluded.dep_kind`,
			d.ViewGen, d.SrcFileID, d.DepFileID, kind,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetFileDeps(viewGen, srcFileID int64) ([]model.FileDep, error) {
	return s.queryFileDeps(`SELECT view_gen, src_file_id, dep_file_id, dep_kind FROM file_deps WHERE view_gen = $1 AND src_file_id = $2 ORDER BY dep_file_id ASC`, viewGen, srcFileID)
}

func (s *Store) GetReverseFileDeps(viewGen, depFileID int64) ([]model.FileDep, error) {
	return s.queryFileDeps(`SELECT view_gen, src_file_id, dep_file_id, dep_kind FROM file_deps WHERE view_gen = $1 AND dep_file_id = $2 ORDER BY src_file_id ASC`, viewGen, depFileID)
}

func (s *Store) queryFileDeps(q string, vg, fid int64) ([]model.FileDep, error) {
	rows, err := s.pool.Query(s.ctx, q, vg, fid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.FileDep
	for rows.Next() {
		var d model.FileDep
		if err := rows.Scan(&d.ViewGen, &d.SrcFileID, &d.DepFileID, &d.DepKind); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) InsertFileTrigrams(rows []spi.FileTrigram) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, r := range rows {
		tri := r.Trigram[:]
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO file_trigrams (view_gen, trigram, layer, posting_roaring) VALUES ($1, $2, $3, $4)
			 ON CONFLICT(view_gen, layer, trigram) DO UPDATE SET posting_roaring = excluded.posting_roaring`,
			r.ViewGen, tri, r.Layer, r.PostingRoaring,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetTrigramPostings(viewGen int64, layer int, tri [3]byte) ([]uint32, error) {
	var blob []byte
	err := s.pool.QueryRow(s.ctx,
		`SELECT posting_roaring FROM file_trigrams WHERE view_gen = $1 AND layer = $2 AND trigram = $3`,
		viewGen, layer, tri[:],
	).Scan(&blob)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return trigram.DecodePostings(blob)
}

func (s *Store) InsertSymbols(syms []model.Symbol) error {
	if len(syms) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, sym := range syms {
		pk := sym.SymPK
		if pk == 0 {
			pk = identity.SymPKForGen(sym.ViewGen, sym.SymbolID)
		}
		layer := string(sym.Layer)
		if layer == "" {
			layer = string(model.LayerProduction)
		}
		prov := int(sym.Provenance)
		if prov == 0 {
			prov = int(model.TierCompilerVerified)
		}
		cfgMask := sym.ConfigMask
		if cfgMask == 0 {
			cfgMask = 1
		}
		var fileID *int64
		if sym.FileID > 0 {
			fid := sym.FileID
			fileID = &fid
		}
		var attrs *string
		if sym.AttrsJSON != "" {
			a := sym.AttrsJSON
			attrs = &a
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO symbols (
				sym_pk, view_gen, symbol_id, language, kind, lang_kind, sub_kind,
				name, simple_name, qualified_name, file_id, start_line, end_line,
				start_byte, end_byte, layer, config_mask, visibility, signature,
				doc_summary, search_tokens, provenance, in_degree, out_degree,
				authority, hub, is_reachable, attrs_json
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28)
			ON CONFLICT(sym_pk) DO UPDATE SET
				view_gen = excluded.view_gen, symbol_id = excluded.symbol_id, language = excluded.language,
				kind = excluded.kind, lang_kind = excluded.lang_kind, sub_kind = excluded.sub_kind,
				name = excluded.name, simple_name = excluded.simple_name, qualified_name = excluded.qualified_name,
				file_id = excluded.file_id, start_line = excluded.start_line, end_line = excluded.end_line,
				start_byte = excluded.start_byte, end_byte = excluded.end_byte, layer = excluded.layer,
				config_mask = excluded.config_mask, visibility = excluded.visibility, signature = excluded.signature,
				doc_summary = excluded.doc_summary, search_tokens = excluded.search_tokens, provenance = excluded.provenance,
				in_degree = excluded.in_degree, out_degree = excluded.out_degree, authority = excluded.authority,
				hub = excluded.hub, is_reachable = excluded.is_reachable, attrs_json = excluded.attrs_json`,
			pk, sym.ViewGen, sym.SymbolID, sym.Language, sym.Kind, sym.LangKind, sym.SubKind,
			sym.Name, sym.SimpleName, sym.QualifiedName, fileID, sym.StartLine, sym.EndLine,
			sym.StartByte, sym.EndByte, layer, cfgMask, sym.Visibility, sym.Signature,
			sym.DocSummary, sym.SearchTokens, prov, sym.InDegree, sym.OutDegree,
			sym.Authority, sym.Hub, sym.IsReachable, attrs,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

const symbolSelectCols = `
	s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
	s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
	s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
	s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
	s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')`

func (s *Store) GetSymbolByID(viewGen int64, symbolID string) (model.Symbol, bool, error) {
	row := s.pool.QueryRow(s.ctx,
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = $1 AND s.symbol_id = $2`, viewGen, symbolID,
	)
	return scanSymbol(row)
}

func (s *Store) GetSymbolByPK(symPK int64) (model.Symbol, bool, error) {
	row := s.pool.QueryRow(s.ctx,
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.sym_pk = $1`, symPK,
	)
	return scanSymbol(row)
}

func (s *Store) ListSymbols(viewGen int64) ([]model.Symbol, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = $1 ORDER BY s.sym_pk ASC`, viewGen,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectSymbols(rows)
}

func (s *Store) FindSymbolsBySimpleName(viewGen int64, simpleName string, layer model.Layer, ignoreCase bool, limit int) ([]model.Symbol, error) {
	limit = normLimit(limit, 100)
	cond := `s.simple_name = $2`
	if ignoreCase {
		cond = `lower(s.simple_name) = lower($2)`
	}
	args := []any{viewGen, simpleName}
	layerClause := ""
	if layer != "" {
		layerClause = fmt.Sprintf(` AND s.layer = $%d`, len(args)+1)
		args = append(args, string(layer))
	}
	args = append(args, limit)
	q := fmt.Sprintf(
		`SELECT %s FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = $1 AND %s%s ORDER BY s.authority DESC, s.sym_pk ASC LIMIT $%d`,
		symbolSelectCols, cond, layerClause, len(args),
	)
	rows, err := s.pool.Query(s.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectSymbols(rows)
}

func (s *Store) FindSymbolsByQName(viewGen int64, qname string, limit int) ([]model.Symbol, error) {
	limit = normLimit(limit, 100)
	rows, err := s.pool.Query(s.ctx,
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = $1 AND s.qualified_name = $2 ORDER BY s.authority DESC, s.sym_pk ASC LIMIT $3`,
		viewGen, qname, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectSymbols(rows)
}

func (s *Store) RebuildSymbolFTS(_ int64) error { return nil } // Maintained via GENERATED STORED tsvector

func (s *Store) SearchSymbolFTS(viewGen int64, query string, layer model.Layer, limit int) ([]spi.SymbolSearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	limit = normLimit(limit, 20)
	args := []any{viewGen, q}
	layerClause := ""
	if layer != "" {
		layerClause = ` AND s.layer = $3`
		args = append(args, string(layer))
	}
	args = append(args, limit)
	sqlQ := fmt.Sprintf(
		`SELECT %s, ts_rank_cd(s.fts_tsv, plainto_tsquery('simple', $2)) AS rank
		 FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = $1 AND s.fts_tsv @@ plainto_tsquery('simple', $2)%s
		 ORDER BY rank DESC, s.authority DESC, s.sym_pk ASC LIMIT $%d`,
		symbolSelectCols, layerClause, len(args),
	)
	rows, err := s.pool.Query(s.ctx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []spi.SymbolSearchHit
	var maxRank float64
	for rows.Next() {
		sym, rank, err := scanSymbolWithRank(rows)
		if err != nil {
			return nil, err
		}
		if rank <= 0 {
			rank = 0.01
		}
		if rank > maxRank {
			maxRank = rank
		}
		hits = append(hits, spi.SymbolSearchHit{Symbol: sym, RawScore: rank})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range hits {
		if maxRank > 0 {
			hits[i].Score = hits[i].RawScore / maxRank
		}
	}
	return hits, nil
}

func (s *Store) InsertEdges(edges []model.Edge) error {
	if len(edges) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, e := range edges {
		cnt := e.Count
		if cnt <= 0 {
			cnt = 1
		}
		prov := int(e.Provenance)
		if prov == 0 {
			prov = int(model.TierCompilerVerified)
		}
		cfgMask := e.ConfigMask
		if cfgMask == 0 {
			cfgMask = 1
		}
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO edges (view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			 ON CONFLICT(view_gen, src_pk, kind_id, dst_pk, line, dispatch_kind) DO UPDATE SET
			   count = excluded.count, provenance = excluded.provenance, config_mask = excluded.config_mask, is_cross_layer = excluded.is_cross_layer`,
			e.ViewGen, e.SrcPK, e.DstPK, int(e.KindID), e.Line, cnt, prov, e.DispatchKind, cfgMask, e.IsCrossLayer,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) ListEdges(viewGen int64) ([]model.Edge, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		 FROM edges WHERE view_gen = $1 ORDER BY src_pk ASC, kind_id ASC, dst_pk ASC`, viewGen,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEdges(rows)
}

func (s *Store) GetEdgesBySrc(viewGen, srcPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesFiltered(true, viewGen, srcPK, kinds, includeCrossLayer)
}

func (s *Store) GetEdgesByDst(viewGen, dstPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesFiltered(false, viewGen, dstPK, kinds, includeCrossLayer)
}

func (s *Store) getEdgesFiltered(bySrc bool, viewGen, pk int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	col := "dst_pk"
	if bySrc {
		col = "src_pk"
	}
	args := []any{viewGen, pk}
	crossClause := ""
	if !includeCrossLayer {
		crossClause = " AND is_cross_layer = FALSE"
	}
	kindClause := ""
	if len(kinds) > 0 {
		intKinds := make([]int, len(kinds))
		for i, k := range kinds {
			intKinds[i] = int(k)
		}
		kindClause = fmt.Sprintf(" AND kind_id = ANY($%d)", len(args)+1)
		args = append(args, intKinds)
	}
	q := fmt.Sprintf(
		`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		 FROM edges WHERE view_gen = $1 AND %s = $2%s%s ORDER BY line ASC, src_pk ASC, dst_pk ASC`,
		col, crossClause, kindClause,
	)
	rows, err := s.pool.Query(s.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEdges(rows)
}

func (s *Store) GetCallers(viewGen, dstPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	return s.getCallNeighbors(true, viewGen, dstPK, includeCrossLayer, limit)
}

func (s *Store) GetCallees(viewGen, srcPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	return s.getCallNeighbors(false, viewGen, srcPK, includeCrossLayer, limit)
}

func (s *Store) getCallNeighbors(reverse bool, viewGen, pk int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	limit = normLimit(limit, 50)
	matchCol, joinCol := "e.src_pk", "e.dst_pk"
	if reverse {
		matchCol, joinCol = "e.dst_pk", "e.src_pk"
	}
	crossClause := ""
	if !includeCrossLayer {
		crossClause = " AND e.is_cross_layer = FALSE"
	}
	q := fmt.Sprintf(
		`SELECT %s, e.view_gen, e.src_pk, e.dst_pk, e.kind_id, e.line, e.count, e.provenance, e.dispatch_kind, e.config_mask, e.is_cross_layer
		 FROM edges e
		 JOIN symbols s ON s.sym_pk = %s
		 LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE e.view_gen = $1 AND %s = $2 AND e.kind_id = ANY($3)%s
		 ORDER BY e.provenance DESC, e.line ASC LIMIT $4`,
		symbolSelectCols, joinCol, matchCol, crossClause,
	)
	callKinds := []int{int(model.EdgeCalls), int(model.EdgeInvokes), int(model.EdgeDispatchesTo)}
	rows, err := s.pool.Query(s.ctx, q, viewGen, pk, callKinds, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []spi.SymbolEdge
	for rows.Next() {
		se, err := scanSymbolEdge(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, se)
	}
	return out, rows.Err()
}

func (s *Store) InsertStmtFacts(facts []model.StmtFact) error {
	if len(facts) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, f := range facts {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO stmt_facts (owner_pk, stmt_ord, parent_ord, fact_kind, start_line, end_line, target_pk, flags, meta_tag)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			 ON CONFLICT(owner_pk, stmt_ord) DO UPDATE SET
			   parent_ord = excluded.parent_ord, fact_kind = excluded.fact_kind, start_line = excluded.start_line,
			   end_line = excluded.end_line, target_pk = excluded.target_pk, flags = excluded.flags, meta_tag = excluded.meta_tag`,
			f.OwnerPK, f.StmtOrd, f.ParentOrd, int(f.FactKind), f.StartLine, f.EndLine, f.TargetPK, f.Flags, f.MetaTag,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetStmtFacts(ownerPK int64) ([]model.StmtFact, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT owner_pk, stmt_ord, parent_ord, fact_kind, start_line, end_line, target_pk, flags, meta_tag
		 FROM stmt_facts WHERE owner_pk = $1 ORDER BY stmt_ord ASC`, ownerPK,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.StmtFact
	for rows.Next() {
		var f model.StmtFact
		var fk int
		if err := rows.Scan(&f.OwnerPK, &f.StmtOrd, &f.ParentOrd, &fk, &f.StartLine, &f.EndLine, &f.TargetPK, &f.Flags, &f.MetaTag); err != nil {
			return nil, err
		}
		f.FactKind = model.FactKindID(fk)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) InsertUnresolvedRefs(refs []model.UnresolvedRef) error {
	if len(refs) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, r := range refs {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO unresolved_refs (view_gen, src_pk, line, written_target, reason) VALUES ($1,$2,$3,$4,$5)
			 ON CONFLICT(view_gen, src_pk, line, written_target) DO UPDATE SET reason = excluded.reason`,
			r.ViewGen, r.SrcPK, r.Line, r.WrittenTarget, r.Reason,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetUnresolvedRefs(viewGen, srcPK int64) ([]model.UnresolvedRef, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT view_gen, src_pk, line, written_target, reason FROM unresolved_refs WHERE view_gen = $1 AND src_pk = $2 ORDER BY line ASC`,
		viewGen, srcPK,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.UnresolvedRef
	for rows.Next() {
		var r model.UnresolvedRef
		if err := rows.Scan(&r.ViewGen, &r.SrcPK, &r.Line, &r.WrittenTarget, &r.Reason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) InsertReachEntries(entries []model.ReachEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, e := range entries {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO reach_index (view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			 ON CONFLICT(view_gen, target_pk) DO UPDATE SET
			   d1_pks = excluded.d1_pks, d2_pks = excluded.d2_pks, d3_count = excluded.d3_count,
			   truncated = excluded.truncated, landmark_fwd = excluded.landmark_fwd, landmark_rev = excluded.landmark_rev`,
			e.ViewGen, e.TargetPK, encodeInt64Slice(e.D1PKs), encodeInt64Slice(e.D2PKs), e.D3Count, e.Truncated,
			encodeUint16Slice(e.LandmarkFwd), encodeUint16Slice(e.LandmarkRev),
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetReach(viewGen, targetPK int64) (model.ReachEntry, bool, error) {
	var e model.ReachEntry
	var d1, d2, lFwd, lRev []byte
	err := s.pool.QueryRow(s.ctx,
		`SELECT view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev
		 FROM reach_index WHERE view_gen = $1 AND target_pk = $2`, viewGen, targetPK,
	).Scan(&e.ViewGen, &e.TargetPK, &d1, &d2, &e.D3Count, &e.Truncated, &lFwd, &lRev)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ReachEntry{}, false, nil
	}
	if err != nil {
		return model.ReachEntry{}, false, err
	}
	e.D1PKs = decodeInt64Slice(d1)
	e.D2PKs = decodeInt64Slice(d2)
	e.LandmarkFwd = decodeUint16Slice(lFwd)
	e.LandmarkRev = decodeUint16Slice(lRev)
	return e, true, nil
}

func (s *Store) InsertSafetyFindings(findings []model.SafetyFinding) error {
	if len(findings) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()

	for _, f := range findings {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO safety_findings (view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			f.ViewGen, f.SymPK, f.Category, f.RuleID, f.Severity, f.FileLine, f.EvidenceJSON, int(f.Provenance),
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) GetSafetyFindings(viewGen, symPK int64) ([]model.SafetyFinding, error) {
	rows, err := s.pool.Query(s.ctx,
		`SELECT finding_id, view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		 FROM safety_findings WHERE view_gen = $1 AND sym_pk = $2 ORDER BY finding_id ASC`,
		viewGen, symPK,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SafetyFinding
	for rows.Next() {
		var f model.SafetyFinding
		var prov int
		if err := rows.Scan(&f.FindingID, &f.ViewGen, &f.SymPK, &f.Category, &f.RuleID, &f.Severity, &f.FileLine, &f.EvidenceJSON, &prov); err != nil {
			return nil, err
		}
		f.Provenance = model.ProvenanceTier(prov)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) GetSymbolChanges(symbolID string, beforeUnix int64, limit int) ([]spi.SymbolChangeWithCR, error) {
	limit = normLimit(limit, 50)
	args := []any{symbolID}
	timeClause := ""
	if beforeUnix > 0 {
		timeClause = ` AND cr.committed_at < $2`
		args = append(args, beforeUnix)
	}
	args = append(args, limit)
	q := fmt.Sprintf(
		`SELECT sc.symbol_id, sc.cr_id, sc.change_kind, sc.lines_delta,
		        cr.cr_id, cr.repo, cr.pr_number, cr.title, cr.intent_summary, cr.intent_source, cr.author_role, cr.committed_at
		 FROM symbol_changes sc
		 JOIN change_requests cr ON cr.cr_id = sc.cr_id
		 WHERE sc.symbol_id = $1%s
		 ORDER BY cr.committed_at DESC LIMIT $%d`,
		timeClause, len(args),
	)
	rows, err := s.pool.Query(s.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []spi.SymbolChangeWithCR
	for rows.Next() {
		var item spi.SymbolChangeWithCR
		if err := rows.Scan(
			&item.Change.SymbolID, &item.Change.CRID, &item.Change.ChangeKind, &item.Change.LinesDelta,
			&item.Request.CRID, &item.Request.Repo, &item.Request.PRNumber, &item.Request.Title,
			&item.Request.IntentSummary, &item.Request.IntentSource, &item.Request.AuthorRole, &item.Request.CommittedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ListChangeRequestIDs() (map[string]struct{}, error) {
	rows, err := s.pool.Query(s.ctx, `SELECT cr_id FROM change_requests`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func (s *Store) SetManifest(kv map[string]string) error {
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()
	for k, v := range kv {
		if _, err := tx.Exec(s.ctx,
			`INSERT INTO manifest (key, value) VALUES ($1, $2) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v,
		); err != nil {
			return err
		}
	}
	return tx.Commit(s.ctx)
}

func (s *Store) SetManifestKey(key, value string) error {
	_, err := s.pool.Exec(s.ctx,
		`INSERT INTO manifest (key, value) VALUES ($1, $2) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value,
	)
	return err
}

func (s *Store) GetManifest() (map[string]string, error) {
	rows, err := s.pool.Query(s.ctx, `SELECT key, value FROM manifest`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *Store) GetManifestKey(key string) (string, bool, error) {
	var val string
	err := s.pool.QueryRow(s.ctx, `SELECT value FROM manifest WHERE key = $1`, key).Scan(&val)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

func (s *Store) Stats(viewGen int64) (spi.StoreStats, error) {
	st := spi.StoreStats{
		ViewGen:        viewGen,
		SymbolsByLayer: make(map[model.Layer]int),
	}
	queries := []struct {
		sql  string
		args []any
		dst  *int
	}{
		{`SELECT COUNT(*) FROM file_blobs WHERE view_gen = $1`, []any{viewGen}, &st.FileBlobs},
		{`SELECT COUNT(*) FROM file_deps WHERE view_gen = $1`, []any{viewGen}, &st.FileDeps},
		{`SELECT COUNT(*) FROM file_trigrams WHERE view_gen = $1`, []any{viewGen}, &st.FileTrigrams},
		{`SELECT COUNT(*) FROM symbols WHERE view_gen = $1`, []any{viewGen}, &st.Symbols},
		{`SELECT COUNT(*) FROM edges WHERE view_gen = $1`, []any{viewGen}, &st.Edges},
		{`SELECT COUNT(*) FROM stmt_facts sf JOIN symbols sy ON sy.sym_pk = sf.owner_pk WHERE sy.view_gen = $1`, []any{viewGen}, &st.StmtFacts},
		{`SELECT COUNT(*) FROM unresolved_refs WHERE view_gen = $1`, []any{viewGen}, &st.UnresolvedRefs},
		{`SELECT COUNT(*) FROM reach_index WHERE view_gen = $1`, []any{viewGen}, &st.ReachEntries},
		{`SELECT COUNT(*) FROM change_requests`, nil, &st.ChangeRequests},
		{`SELECT COUNT(*) FROM symbol_changes`, nil, &st.SymbolChanges},
		{`SELECT COUNT(*) FROM vector_chunks`, nil, &st.VectorChunks},
		{`SELECT COUNT(*) FROM chunk_symbol_links`, nil, &st.ChunkSymbolLinks},
		{`SELECT COUNT(*) FROM safety_findings WHERE view_gen = $1`, []any{viewGen}, &st.SafetyFindings},
	}
	for _, q := range queries {
		if err := s.pool.QueryRow(s.ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			return spi.StoreStats{}, err
		}
	}
	rows, err := s.pool.Query(s.ctx, `SELECT layer, COUNT(*) FROM symbols WHERE view_gen = $1 GROUP BY layer`, viewGen)
	if err != nil {
		return spi.StoreStats{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var layer string
		var cnt int
		if err := rows.Scan(&layer, &cnt); err != nil {
			return spi.StoreStats{}, err
		}
		st.SymbolsByLayer[model.Layer(layer)] = cnt
	}
	return st, rows.Err()
}

type pgRowScanner interface {
	Scan(dest ...any) error
}

func scanFileBlob(sc pgRowScanner) (model.FileBlob, bool, error) {
	var fb model.FileBlob
	var layer string
	var offsetsRaw []byte
	err := sc.Scan(&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer, &fb.SHA256, &fb.ByteLen, &fb.LineCount, &fb.Content, &offsetsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.FileBlob{}, false, nil
	}
	if err != nil {
		return model.FileBlob{}, false, err
	}
	fb.Layer = model.Layer(layer)
	fb.LineOffsets = decodeUint32Slice(offsetsRaw)
	return fb, true, nil
}

func scanSymbol(sc pgRowScanner) (model.Symbol, bool, error) {
	var sym model.Symbol
	var layer string
	var prov int
	err := sc.Scan(
		&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
		&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
		&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
		&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
		&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &sym.IsReachable, &sym.AttrsJSON,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Symbol{}, false, nil
	}
	if err != nil {
		return model.Symbol{}, false, err
	}
	sym.Layer = model.Layer(layer)
	sym.Provenance = model.ProvenanceTier(prov)
	return sym, true, nil
}

func scanSymbolWithRank(sc pgRowScanner) (model.Symbol, float64, error) {
	var sym model.Symbol
	var layer string
	var prov int
	var rank float64
	err := sc.Scan(
		&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
		&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
		&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
		&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
		&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &sym.IsReachable, &sym.AttrsJSON, &rank,
	)
	if err != nil {
		return model.Symbol{}, 0, err
	}
	sym.Layer = model.Layer(layer)
	sym.Provenance = model.ProvenanceTier(prov)
	return sym, rank, nil
}

func collectSymbols(rows pgx.Rows) ([]model.Symbol, error) {
	var out []model.Symbol
	for rows.Next() {
		sym, ok, err := scanSymbol(rows)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, sym)
		}
	}
	return out, rows.Err()
}

func collectEdges(rows pgx.Rows) ([]model.Edge, error) {
	var out []model.Edge
	for rows.Next() {
		var e model.Edge
		var kindID, prov int
		if err := rows.Scan(&e.ViewGen, &e.SrcPK, &e.DstPK, &kindID, &e.Line, &e.Count, &prov, &e.DispatchKind, &e.ConfigMask, &e.IsCrossLayer); err != nil {
			return nil, err
		}
		e.KindID = model.EdgeKindID(kindID)
		e.Provenance = model.ProvenanceTier(prov)
		out = append(out, e)
	}
	return out, rows.Err()
}

func scanSymbolEdge(sc pgRowScanner) (spi.SymbolEdge, error) {
	var se spi.SymbolEdge
	var layer string
	var sProv, eKind, eProv int
	err := sc.Scan(
		&se.Symbol.SymPK, &se.Symbol.ViewGen, &se.Symbol.SymbolID, &se.Symbol.Language, &se.Symbol.Kind, &se.Symbol.LangKind, &se.Symbol.SubKind,
		&se.Symbol.Name, &se.Symbol.SimpleName, &se.Symbol.QualifiedName, &se.Symbol.FileID, &se.Symbol.FilePath,
		&se.Symbol.StartLine, &se.Symbol.EndLine, &se.Symbol.StartByte, &se.Symbol.EndByte, &layer, &se.Symbol.ConfigMask,
		&se.Symbol.Visibility, &se.Symbol.Signature, &se.Symbol.DocSummary, &se.Symbol.SearchTokens, &sProv,
		&se.Symbol.InDegree, &se.Symbol.OutDegree, &se.Symbol.Authority, &se.Symbol.Hub, &se.Symbol.IsReachable, &se.Symbol.AttrsJSON,
		&se.Edge.ViewGen, &se.Edge.SrcPK, &se.Edge.DstPK, &eKind, &se.Edge.Line, &se.Edge.Count, &eProv, &se.Edge.DispatchKind, &se.Edge.ConfigMask, &se.Edge.IsCrossLayer,
	)
	if err != nil {
		return spi.SymbolEdge{}, err
	}
	se.Symbol.Layer = model.Layer(layer)
	se.Symbol.Provenance = model.ProvenanceTier(sProv)
	se.Edge.KindID = model.EdgeKindID(eKind)
	se.Edge.Provenance = model.ProvenanceTier(eProv)
	return se, nil
}

func normLimit(limit, dflt int) int {
	if limit <= 0 {
		return dflt
	}
	return limit
}

func computeLineOffsets(content []byte) []uint32 {
	if len(content) == 0 {
		return nil
	}
	offsets := make([]uint32, 1, 1+bytes.Count(content, []byte{'\n'}))
	offsets[0] = 0
	for i, b := range content {
		if b == '\n' && i+1 < len(content) {
			offsets = append(offsets, uint32(i+1))
		}
	}
	return offsets
}

func sliceLines(content []byte, offsets []uint32, startLine, endLine int) string {
	if len(content) == 0 || len(offsets) == 0 || endLine < 1 || endLine < startLine {
		return ""
	}
	if startLine < 1 {
		startLine = 1
	}
	if startLine > len(offsets) {
		return ""
	}
	if endLine > len(offsets) {
		endLine = len(offsets)
	}
	start := int(offsets[startLine-1])
	end := len(content)
	if endLine < len(offsets) {
		end = int(offsets[endLine])
	}
	return strings.TrimSuffix(string(content[start:end]), "\n")
}

func encodeUint32Slice(vals []uint32) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], v)
	}
	return buf
}

func decodeUint32Slice(b []byte) []uint32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	out := make([]uint32, len(b)/4)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(b[i*4:])
	}
	return out
}

func encodeInt64Slice(vals []int64) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*8)
	for i, v := range vals {
		binary.LittleEndian.PutUint64(buf[i*8:], uint64(v))
	}
	return buf
}

func decodeInt64Slice(b []byte) []int64 {
	if len(b) == 0 || len(b)%8 != 0 {
		return nil
	}
	out := make([]int64, len(b)/8)
	for i := range out {
		out[i] = int64(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return out
}

func encodeUint16Slice(vals []uint16) []byte {
	if len(vals) == 0 {
		return nil
	}
	buf := make([]byte, len(vals)*2)
	for i, v := range vals {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return buf
}

func decodeUint16Slice(b []byte) []uint16 {
	if len(b) == 0 || len(b)%2 != 0 {
		return nil
	}
	out := make([]uint16, len(b)/2)
	for i := range out {
		out[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return out
}
