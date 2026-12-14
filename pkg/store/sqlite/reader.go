package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

// Shared storage DTO aliases from pkg/spi.
type (
	SymbolSearchHit         = spi.SymbolSearchHit
	SymbolEdge              = spi.SymbolEdge
	SymbolChangeWithCR      = spi.SymbolChangeWithCR
	LinkedChunk             = spi.LinkedChunk
	VectorChunkSearchFilter = spi.VectorChunkSearchFilter
	VectorChunkFTSHit       = spi.VectorChunkFTSHit
	VectorChunkSlab         = spi.VectorChunkSlab
	StoreStats              = spi.StoreStats
)

const symbolSelectCols = `
	s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
	s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
	s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
	s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
	s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSymbol(sc rowScanner) (model.Symbol, error) {
	var sym model.Symbol
	var layer string
	var prov int
	var reachable int
	err := sc.Scan(
		&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
		&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
		&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
		&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
		&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reachable, &sym.AttrsJSON,
	)
	if err != nil {
		return sym, err
	}
	sym.Layer = model.Layer(layer)
	sym.Provenance = model.ProvenanceTier(prov)
	sym.IsReachable = reachable != 0
	return sym, nil
}

func scanSymbols(rows *sql.Rows) ([]model.Symbol, error) {
	var out []model.Symbol
	for rows.Next() {
		sym, err := scanSymbol(rows)
		if err != nil {
			return nil, fmt.Errorf("scan symbol: %w", err)
		}
		out = append(out, sym)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate symbols: %w", err)
	}
	return out, nil
}

func scanEdges(rows *sql.Rows) ([]model.Edge, error) {
	var out []model.Edge
	for rows.Next() {
		var e model.Edge
		var kindID, prov, cross int
		if err := rows.Scan(
			&e.ViewGen, &e.SrcPK, &e.DstPK, &kindID, &e.Line, &e.Count,
			&prov, &e.DispatchKind, &e.ConfigMask, &cross,
		); err != nil {
			return nil, fmt.Errorf("scan edge: %w", err)
		}
		e.KindID = model.EdgeKindID(kindID)
		e.Provenance = model.ProvenanceTier(prov)
		e.IsCrossLayer = cross != 0
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate edges: %w", err)
	}
	return out, nil
}

// GetSymbolByID fetches a single symbol by (viewGen, symbolID).
func (s *Store) GetSymbolByID(viewGen int64, symbolID string) (model.Symbol, bool, error) {
	if symbolID == "" {
		return model.Symbol{}, false, nil
	}
	st, err := s.prepareCached(`SELECT ` + symbolSelectCols + `
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ? AND s.symbol_id = ? LIMIT 1`)
	if err != nil {
		return model.Symbol{}, false, err
	}
	sym, err := scanSymbol(st.QueryRow(viewGen, symbolID))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Symbol{}, false, nil
	}
	if err != nil {
		return model.Symbol{}, false, fmt.Errorf("get symbol by id %q: %w", symbolID, err)
	}
	return sym, true, nil
}

// GetSymbolByPK fetches a single symbol by its 64-bit surrogate PK.
func (s *Store) GetSymbolByPK(symPK int64) (model.Symbol, bool, error) {
	st, err := s.prepareCached(`SELECT ` + symbolSelectCols + `
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.sym_pk = ? LIMIT 1`)
	if err != nil {
		return model.Symbol{}, false, err
	}
	sym, err := scanSymbol(st.QueryRow(symPK))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Symbol{}, false, nil
	}
	if err != nil {
		return model.Symbol{}, false, fmt.Errorf("get symbol by pk %d: %w", symPK, err)
	}
	return sym, true, nil
}

// ListSymbols returns all symbols in viewGen ordered by sym_pk ascending.
func (s *Store) ListSymbols(viewGen int64) ([]model.Symbol, error) {
	rows, err := s.db.Query(`SELECT `+symbolSelectCols+`
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?
		ORDER BY s.sym_pk ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("list symbols view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()
	return scanSymbols(rows)
}

// FindSymbolsBySimpleName finds symbols matching simpleName using idx_sym_simple_layer.
func (s *Store) FindSymbolsBySimpleName(viewGen int64, simpleName string, layer model.Layer, ignoreCase bool, limit int) ([]model.Symbol, error) {
	if simpleName == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	var b strings.Builder
	args := []any{viewGen}
	b.WriteString(`SELECT ` + symbolSelectCols + `
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?`)
	if layer != "" {
		b.WriteString(` AND s.layer = ?`)
		args = append(args, string(layer))
	} else {
		// Allows SQLite to use idx_sym_simple_layer via IN-list seek across layers.
		b.WriteString(` AND s.layer IN ('production', 'test', 'generated', 'outside')`)
	}
	b.WriteString(` AND s.simple_name = ? COLLATE NOCASE`)
	args = append(args, simpleName)
	if !ignoreCase {
		b.WriteString(` AND s.simple_name = ?`)
		args = append(args, simpleName)
	}
	b.WriteString(` ORDER BY s.authority DESC, s.sym_pk ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("find symbols by simple_name %q: %w", simpleName, err)
	}
	defer func() { _ = rows.Close() }()
	return scanSymbols(rows)
}

// FindSymbolsByQName finds symbols matching qualified_name using idx_sym_qname.
func (s *Store) FindSymbolsByQName(viewGen int64, qname string, limit int) ([]model.Symbol, error) {
	if qname == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+symbolSelectCols+`
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ? AND s.qualified_name = ?
		ORDER BY s.sym_pk ASC LIMIT ?`, viewGen, qname, limit)
	if err != nil {
		return nil, fmt.Errorf("find symbols by qname %q: %w", qname, err)
	}
	defer func() { _ = rows.Close() }()
	return scanSymbols(rows)
}

// SearchSymbolFTS runs a full-text search against declaration-only symbol_fts.
func (s *Store) SearchSymbolFTS(viewGen int64, query string, layer model.Layer, limit int) ([]SymbolSearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	ftsQuery := sanitizeFTSQuery(query)
	if ftsQuery == "" {
		return nil, nil
	}
	var b strings.Builder
	args := []any{ftsQuery, viewGen}
	b.WriteString(`SELECT ` + symbolSelectCols + `, -bm25(symbol_fts) AS raw_score
		FROM symbol_fts f
		JOIN symbols s ON s.sym_pk = f.sym_pk
		LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE symbol_fts MATCH ? AND f.view_gen = ?`)
	if layer != "" {
		b.WriteString(` AND f.layer = ?`)
		args = append(args, string(layer))
	}
	b.WriteString(` ORDER BY raw_score DESC, s.sym_pk ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search symbol_fts %q: %w", query, err)
	}
	defer func() { _ = rows.Close() }()

	var hits []SymbolSearchHit
	for rows.Next() {
		var sym model.Symbol
		var symLayer string
		var prov, reachable int
		var raw float64
		if err := rows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &symLayer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reachable, &sym.AttrsJSON,
			&raw,
		); err != nil {
			return nil, fmt.Errorf("scan symbol_fts hit: %w", err)
		}
		sym.Layer = model.Layer(symLayer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		hits = append(hits, SymbolSearchHit{Symbol: sym, RawScore: raw})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate symbol_fts hits: %w", err)
	}
	normalizeSymbolHits(hits)
	return hits, nil
}

func normalizeSymbolHits(hits []SymbolSearchHit) {
	if len(hits) == 0 {
		return
	}
	minR, maxR := hits[0].RawScore, hits[0].RawScore
	for _, h := range hits[1:] {
		if h.RawScore < minR {
			minR = h.RawScore
		}
		if h.RawScore > maxR {
			maxR = h.RawScore
		}
	}
	span := maxR - minR
	if span == 0 {
		for i := range hits {
			hits[i].Score = 1.0
		}
		return
	}
	for i := range hits {
		hits[i].Score = (hits[i].RawScore - minR) / span
	}
}

const maxFTSSymbolTokens = 32

func sanitizeFTSQuery(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return ""
	}
	fields := strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	if len(fields) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(fields))
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		tok := trimFTSToken(f)
		if utf8.RuneCountInString(tok) < 2 || !hasFTSAlnum(tok) {
			continue
		}
		lower := strings.ToLower(tok)
		if lower == "and" || lower == "or" || lower == "not" || lower == "near" {
			continue
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		parts = append(parts, `"`+escaped+`"*`)
		if len(parts) >= maxFTSSymbolTokens {
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " OR ")
}

func trimFTSToken(t string) string {
	return strings.TrimFunc(t, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

func hasFTSAlnum(t string) bool {
	for _, r := range t {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// GetEdgesBySrc fetches outgoing edges from srcPK using idx_edges_src_layer.
func (s *Store) GetEdgesBySrc(viewGen int64, srcPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesByEndpoint("src_pk", viewGen, srcPK, kinds, includeCrossLayer)
}

// GetEdgesByDst fetches incoming edges to dstPK using idx_edges_dst_cover.
func (s *Store) GetEdgesByDst(viewGen int64, dstPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesByEndpoint("dst_pk", viewGen, dstPK, kinds, includeCrossLayer)
}

// ListEdges returns all edges in viewGen ordered deterministically by primary key.
func (s *Store) ListEdges(viewGen int64) ([]model.Edge, error) {
	rows, err := s.db.Query(`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		FROM edges WHERE view_gen = ?
		ORDER BY src_pk ASC, kind_id ASC, dst_pk ASC, line ASC, dispatch_kind ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("list edges view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()
	return scanEdges(rows)
}

func (s *Store) getEdgesByEndpoint(col string, viewGen int64, pk int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	var b strings.Builder
	args := []any{viewGen}
	b.WriteString(`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		FROM edges WHERE view_gen = ?`)
	if includeCrossLayer {
		b.WriteString(` AND is_cross_layer IN (0, 1)`)
	} else {
		b.WriteString(` AND is_cross_layer = 0`)
	}
	b.WriteString(` AND ` + col + ` = ?`)
	args = append(args, pk)
	if len(kinds) > 0 {
		b.WriteString(` AND kind_id IN (` + placeholders(len(kinds)) + `)`)
		for _, k := range kinds {
			args = append(args, int(k))
		}
	}
	b.WriteString(` ORDER BY kind_id, line`)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get edges by %s=%d: %w", col, pk, err)
	}
	defer func() { _ = rows.Close() }()
	return scanEdges(rows)
}

// GetCallers returns incoming call/invoke/dispatch edges and their caller symbols.
func (s *Store) GetCallers(viewGen int64, dstPK int64, includeCrossLayer bool, limit int) ([]SymbolEdge, error) {
	return s.getCallNeighbors(true, viewGen, dstPK, includeCrossLayer, limit)
}

// GetCallees returns outgoing call/invoke/dispatch edges and their callee symbols.
func (s *Store) GetCallees(viewGen int64, srcPK int64, includeCrossLayer bool, limit int) ([]SymbolEdge, error) {
	return s.getCallNeighbors(false, viewGen, srcPK, includeCrossLayer, limit)
}

func (s *Store) getCallNeighbors(reverse bool, viewGen int64, pk int64, includeCrossLayer bool, limit int) ([]SymbolEdge, error) {
	if limit <= 0 {
		limit = 200
	}
	filterCol, joinCol := "e.src_pk", "e.dst_pk"
	if reverse {
		filterCol, joinCol = "e.dst_pk", "e.src_pk"
	}
	crossFilter := `e.is_cross_layer = 0`
	if includeCrossLayer {
		crossFilter = `e.is_cross_layer IN (0, 1)`
	}
	query := `SELECT ` + symbolSelectCols + `,
		e.view_gen, e.src_pk, e.dst_pk, e.kind_id, e.line, e.count, e.provenance, e.dispatch_kind, e.config_mask, e.is_cross_layer
		FROM edges e
		JOIN symbols s ON s.sym_pk = ` + joinCol + `
		LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE e.view_gen = ? AND ` + crossFilter + ` AND ` + filterCol + ` = ?
		  AND e.kind_id IN (1, 2, 3)
		ORDER BY e.provenance DESC, e.line ASC, s.sym_pk ASC
		LIMIT ?`

	rows, err := s.db.Query(query, viewGen, pk, limit)
	if err != nil {
		return nil, fmt.Errorf("get call neighbors (reverse=%v, pk=%d): %w", reverse, pk, err)
	}
	defer func() { _ = rows.Close() }()

	var out []SymbolEdge
	for rows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reachable int
		var e model.Edge
		var eKind, eProv, eCross int
		if err := rows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reachable, &sym.AttrsJSON,
			&e.ViewGen, &e.SrcPK, &e.DstPK, &eKind, &e.Line, &e.Count, &eProv, &e.DispatchKind, &e.ConfigMask, &eCross,
		); err != nil {
			return nil, fmt.Errorf("scan call neighbor: %w", err)
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		e.KindID = model.EdgeKindID(eKind)
		e.Provenance = model.ProvenanceTier(eProv)
		e.IsCrossLayer = eCross != 0
		out = append(out, SymbolEdge{Symbol: sym, Edge: e})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate call neighbors: %w", err)
	}
	return out, nil
}

// GetStmtFacts returns all compact statement facts for ownerPK in source order.
func (s *Store) GetStmtFacts(ownerPK int64) ([]model.StmtFact, error) {
	st, err := s.prepareCached(`SELECT owner_pk, stmt_ord, parent_ord, fact_kind, start_line, end_line, COALESCE(target_pk, 0), flags, meta_tag
		FROM stmt_facts WHERE owner_pk = ? ORDER BY stmt_ord ASC`)
	if err != nil {
		return nil, err
	}
	rows, err := st.Query(ownerPK)
	if err != nil {
		return nil, fmt.Errorf("get stmt_facts owner=%d: %w", ownerPK, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.StmtFact
	for rows.Next() {
		var f model.StmtFact
		var kind int
		var flags int64
		if err := rows.Scan(&f.OwnerPK, &f.StmtOrd, &f.ParentOrd, &kind, &f.StartLine, &f.EndLine, &f.TargetPK, &flags, &f.MetaTag); err != nil {
			return nil, fmt.Errorf("scan stmt_fact: %w", err)
		}
		f.FactKind = model.FactKindID(kind)
		f.Flags = uint32(flags)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stmt_facts: %w", err)
	}
	return out, nil
}

// GetUnresolvedRefs returns unresolved reference audit rows for viewGen (and
// optionally a single srcPK when srcPK != 0).
func (s *Store) GetUnresolvedRefs(viewGen int64, srcPK int64) ([]model.UnresolvedRef, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if srcPK != 0 {
		rows, err = s.db.Query(
			`SELECT view_gen, src_pk, line, written_target, reason FROM unresolved_refs WHERE view_gen = ? AND src_pk = ? ORDER BY line, written_target`,
			viewGen, srcPK,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT view_gen, src_pk, line, written_target, reason FROM unresolved_refs WHERE view_gen = ? ORDER BY src_pk, line, written_target`,
			viewGen,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("get unresolved_refs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.UnresolvedRef
	for rows.Next() {
		var r model.UnresolvedRef
		if err := rows.Scan(&r.ViewGen, &r.SrcPK, &r.Line, &r.WrittenTarget, &r.Reason); err != nil {
			return nil, fmt.Errorf("scan unresolved_ref: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unresolved_refs: %w", err)
	}
	return out, nil
}

// GetReach fetches precomputed reverse reachability and ALT landmarks for targetPK.
func (s *Store) GetReach(viewGen int64, targetPK int64) (model.ReachEntry, bool, error) {
	st, err := s.prepareCached(`SELECT view_gen, target_pk, d1_pks, d2_pks, d3_count, truncated, landmark_fwd, landmark_rev
		FROM reach_index WHERE view_gen = ? AND target_pk = ? LIMIT 1`)
	if err != nil {
		return model.ReachEntry{}, false, err
	}
	var e model.ReachEntry
	var d1, d2, lmFwd, lmRev []byte
	var trunc int
	err = st.QueryRow(viewGen, targetPK).Scan(&e.ViewGen, &e.TargetPK, &d1, &d2, &e.D3Count, &trunc, &lmFwd, &lmRev)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ReachEntry{}, false, nil
	}
	if err != nil {
		return model.ReachEntry{}, false, fmt.Errorf("get reach_index target=%d: %w", targetPK, err)
	}
	e.D1PKs = unpackInt64s(d1)
	e.D2PKs = unpackInt64s(d2)
	e.Truncated = trunc != 0
	e.LandmarkFwd = unpackUint16s(lmFwd)
	e.LandmarkRev = unpackUint16s(lmRev)
	return e, true, nil
}

// GetFileBlob fetches and decompresses a deduplicated file_blobs row by fileID.
func (s *Store) GetFileBlob(viewGen int64, fileID int64) (model.FileBlob, bool, error) {
	st, err := s.prepareCached(`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		FROM file_blobs WHERE view_gen = ? AND file_id = ? LIMIT 1`)
	if err != nil {
		return model.FileBlob{}, false, err
	}
	return scanFileBlobRow(st.QueryRow(viewGen, fileID))
}

// GetFileBlobByPath fetches and decompresses a deduplicated file_blobs row by (viewGen, filePath).
func (s *Store) GetFileBlobByPath(viewGen int64, filePath string) (model.FileBlob, bool, error) {
	if filePath == "" {
		return model.FileBlob{}, false, nil
	}
	st, err := s.prepareCached(`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		FROM file_blobs WHERE view_gen = ? AND file_path = ? LIMIT 1`)
	if err != nil {
		return model.FileBlob{}, false, err
	}
	return scanFileBlobRow(st.QueryRow(viewGen, filePath))
}

// ListFileBlobs returns all decompressed file_blobs for viewGen ordered by file_id ascending.
func (s *Store) ListFileBlobs(viewGen int64) ([]model.FileBlob, error) {
	rows, err := s.db.Query(`SELECT file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		FROM file_blobs WHERE view_gen = ? ORDER BY file_id ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("list file_blobs view_gen=%d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.FileBlob
	for rows.Next() {
		fb, ok, err := scanFileBlobScanner(rows)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, fb)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate file_blobs: %w", err)
	}
	return out, nil
}

func scanFileBlobRow(row *sql.Row) (model.FileBlob, bool, error) {
	return scanFileBlobScanner(row)
}

func scanFileBlobScanner(sc rowScanner) (model.FileBlob, bool, error) {
	var fb model.FileBlob
	var layer string
	var compressed, offsetsBlob []byte
	err := sc.Scan(
		&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer,
		&fb.SHA256, &fb.ByteLen, &fb.LineCount, &compressed, &offsetsBlob,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return model.FileBlob{}, false, nil
	}
	if err != nil {
		return model.FileBlob{}, false, fmt.Errorf("scan file_blob: %w", err)
	}
	raw, err := DecompressBlob(compressed)
	if err != nil {
		return model.FileBlob{}, false, fmt.Errorf("decompress file_blob %q: %w", fb.FilePath, err)
	}
	fb.Layer = model.Layer(layer)
	fb.Content = raw
	fb.LineOffsets = DecodeLineOffsets(offsetsBlob)
	return fb, true, nil
}

// GetFileLines fetches a file blob and slices lines [startLine, endLine] (1-based inclusive).
func (s *Store) GetFileLines(viewGen int64, fileID int64, startLine, endLine int) (string, error) {
	fb, ok, err := s.GetFileBlob(viewGen, fileID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", sql.ErrNoRows
	}
	return SliceLines(fb.Content, fb.LineOffsets, startLine, endLine), nil
}

// GetTrigramPostings fetches and decodes the sorted document IDs for a trigram.
func (s *Store) GetTrigramPostings(viewGen int64, layer int, tri [3]byte) ([]uint32, error) {
	st, err := s.prepareCached(`SELECT posting_roaring FROM file_trigrams WHERE view_gen = ? AND layer = ? AND trigram = ? LIMIT 1`)
	if err != nil {
		return nil, err
	}
	var encoded []byte
	err = st.QueryRow(viewGen, layer, tri[:]).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get trigram postings %q: %w", string(tri[:]), err)
	}
	ids, err := trigram.DecodePostings(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode trigram postings %q: %w", string(tri[:]), err)
	}
	return ids, nil
}

// GetFileDeps returns direct forward dependencies of srcFileID.
func (s *Store) GetFileDeps(viewGen int64, srcFileID int64) ([]model.FileDep, error) {
	st, err := s.prepareCached(`SELECT view_gen, src_file_id, dep_file_id, dep_kind FROM file_deps WHERE view_gen = ? AND src_file_id = ? ORDER BY dep_file_id`)
	if err != nil {
		return nil, err
	}
	rows, err := st.Query(viewGen, srcFileID)
	if err != nil {
		return nil, fmt.Errorf("get file_deps src=%d: %w", srcFileID, err)
	}
	defer func() { _ = rows.Close() }()
	return scanFileDeps(rows)
}

// GetReverseFileDeps returns files that directly depend on depFileID using idx_file_deps_rev.
func (s *Store) GetReverseFileDeps(viewGen int64, depFileID int64) ([]model.FileDep, error) {
	st, err := s.prepareCached(`SELECT view_gen, src_file_id, dep_file_id, dep_kind FROM file_deps WHERE view_gen = ? AND dep_file_id = ? ORDER BY src_file_id`)
	if err != nil {
		return nil, err
	}
	rows, err := st.Query(viewGen, depFileID)
	if err != nil {
		return nil, fmt.Errorf("get reverse file_deps dep=%d: %w", depFileID, err)
	}
	defer func() { _ = rows.Close() }()
	return scanFileDeps(rows)
}

func scanFileDeps(rows *sql.Rows) ([]model.FileDep, error) {
	var out []model.FileDep
	for rows.Next() {
		var d model.FileDep
		if err := rows.Scan(&d.ViewGen, &d.SrcFileID, &d.DepFileID, &d.DepKind); err != nil {
			return nil, fmt.Errorf("scan file_dep: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate file_deps: %w", err)
	}
	return out, nil
}

// GetSymbolChanges returns change_requests touching symbolID ordered newest first,
// optionally filtered strictly before beforeUnix (when beforeUnix > 0).
func (s *Store) GetSymbolChanges(symbolID string, beforeUnix int64, limit int) ([]SymbolChangeWithCR, error) {
	if symbolID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	var b strings.Builder
	args := []any{symbolID}
	b.WriteString(`SELECT sc.symbol_id, sc.cr_id, sc.change_kind, sc.lines_delta,
		cr.repo, cr.pr_number, cr.title, cr.intent_summary, cr.intent_source, cr.author_role, cr.committed_at
		FROM symbol_changes sc
		JOIN change_requests cr ON cr.cr_id = sc.cr_id
		WHERE sc.symbol_id = ?`)
	if beforeUnix > 0 {
		b.WriteString(` AND cr.committed_at < ?`)
		args = append(args, beforeUnix)
	}
	b.WriteString(` ORDER BY cr.committed_at DESC, cr.cr_id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get symbol_changes %q: %w", symbolID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []SymbolChangeWithCR
	for rows.Next() {
		var item SymbolChangeWithCR
		var prNum sql.NullInt64
		if err := rows.Scan(
			&item.Change.SymbolID, &item.Change.CRID, &item.Change.ChangeKind, &item.Change.LinesDelta,
			&item.Request.Repo, &prNum, &item.Request.Title, &item.Request.IntentSummary,
			&item.Request.IntentSource, &item.Request.AuthorRole, &item.Request.CommittedAt,
		); err != nil {
			return nil, fmt.Errorf("scan symbol_change: %w", err)
		}
		item.Request.CRID = item.Change.CRID
		if prNum.Valid {
			n := int(prNum.Int64)
			item.Request.PRNumber = &n
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate symbol_changes: %w", err)
	}
	return out, nil
}

// GetSafetyFindings returns safety/liveness/logic/security findings for (viewGen, symPK)
// using idx_findings_sym.
func (s *Store) GetSafetyFindings(viewGen int64, symPK int64) ([]model.SafetyFinding, error) {
	st, err := s.prepareCached(`SELECT finding_id, view_gen, sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		FROM safety_findings WHERE view_gen = ? AND sym_pk = ? ORDER BY severity, file_line, finding_id`)
	if err != nil {
		return nil, err
	}
	rows, err := st.Query(viewGen, symPK)
	if err != nil {
		return nil, fmt.Errorf("get safety_findings sym=%d: %w", symPK, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.SafetyFinding
	for rows.Next() {
		var f model.SafetyFinding
		var prov int
		if err := rows.Scan(&f.FindingID, &f.ViewGen, &f.SymPK, &f.Category, &f.RuleID, &f.Severity, &f.FileLine, &f.EvidenceJSON, &prov); err != nil {
			return nil, fmt.Errorf("scan safety_finding: %w", err)
		}
		f.Provenance = model.ProvenanceTier(prov)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate safety_findings: %w", err)
	}
	return out, nil
}

const vectorChunkSelectCols = `
	vc.chunk_id, vc.source_kind, vc.language, vc.title, vc.body_text, vc.verified, vc.created_at,
	vc.embed_model, vc.dims, vc.vec_f32, vc.context_prefix, vc.search_tokens, vc.source_path,
	vc.commit_sha, vc.pr_number, vc.valid_from, vc.valid_until, COALESCE(vc.superseded_by, ''),
	vc.recorded_at, vc.author_type, vc.rationale_slot, vc.linked_code_hash, vc.drift_status,
	vc.vec_int8, vc.vec_scale`

func scanVectorChunkFields(sc rowScanner, leadDest ...any) (model.VectorChunk, error) {
	var ch model.VectorChunk
	var verified int
	var vecF32Blob, vecInt8Blob []byte
	var prNum, validUntil sql.NullInt64
	var vecScale float64

	dest := make([]any, 0, len(leadDest)+25)
	dest = append(dest, leadDest...)
	dest = append(dest,
		&ch.ChunkID, &ch.SourceKind, &ch.Language, &ch.Title, &ch.BodyText, &verified, &ch.CreatedAt,
		&ch.EmbedModel, &ch.Dims, &vecF32Blob, &ch.ContextPrefix, &ch.SearchTokens, &ch.SourcePath,
		&ch.CommitSHA, &prNum, &ch.ValidFrom, &validUntil, &ch.SupersededBy,
		&ch.RecordedAt, &ch.AuthorType, &ch.RationaleSlot, &ch.LinkedCodeHash, &ch.DriftStatus,
		&vecInt8Blob, &vecScale,
	)
	if err := sc.Scan(dest...); err != nil {
		return ch, err
	}
	ch.Verified = verified != 0
	ch.VecF32 = unpackFloat32s(vecF32Blob)
	ch.VecInt8 = unpackInt8s(vecInt8Blob)
	ch.VecScale = float32(vecScale)
	if prNum.Valid {
		n := int(prNum.Int64)
		ch.PRNumber = &n
	}
	if validUntil.Valid {
		v := validUntil.Int64
		ch.ValidUntil = &v
	}
	return ch, nil
}

// GetLinkedChunksForSymbol resolves bidirectional Graph->Vector links using idx_csl_symbol_role.
func (s *Store) GetLinkedChunksForSymbol(symbolID string, roles []string, limit int) ([]LinkedChunk, error) {
	if symbolID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	var b strings.Builder
	args := []any{symbolID}
	b.WriteString(`SELECT csl.chunk_id, csl.symbol_id, csl.role, csl.weight, csl.provenance, ` + vectorChunkSelectCols + `
		FROM chunk_symbol_links csl
		JOIN vector_chunks vc ON vc.chunk_id = csl.chunk_id
		WHERE csl.symbol_id = ? AND vc.drift_status <> 'quarantined_untrusted' AND vc.author_type <> 'quarantined_untrusted'`)
	if len(roles) > 0 {
		b.WriteString(` AND csl.role IN (` + placeholders(len(roles)) + `)`)
		for _, r := range roles {
			args = append(args, r)
		}
	}
	b.WriteString(` ORDER BY csl.weight DESC, csl.chunk_id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get linked chunks for %q: %w", symbolID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []LinkedChunk
	for rows.Next() {
		var lc LinkedChunk
		ch, err := scanVectorChunkFields(rows,
			&lc.Link.ChunkID, &lc.Link.SymbolID, &lc.Link.Role, &lc.Link.Weight, &lc.Link.Provenance,
		)
		if err != nil {
			return nil, fmt.Errorf("scan linked chunk: %w", err)
		}
		lc.Chunk = ch
		out = append(out, lc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate linked chunks: %w", err)
	}
	return out, nil
}

// SearchVectorChunksFTS executes a code- and multilingual-aware BM25 search over
// vector_chunks_fts joined with vector_chunks for source kind, verification, and
// bi-temporal validity filtering.
func (s *Store) SearchVectorChunksFTS(query string, f VectorChunkSearchFilter) ([]VectorChunkFTSHit, error) {
	ftsQuery := buildVectorFTSQuery(query)
	if ftsQuery == "" {
		return nil, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}

	var b strings.Builder
	args := []any{ftsQuery}
	b.WriteString(`SELECT f.chunk_id, -bm25(vector_chunks_fts) AS score
		FROM vector_chunks_fts f
		JOIN vector_chunks vc ON vc.chunk_id = f.chunk_id
		WHERE vector_chunks_fts MATCH ? AND vc.drift_status <> 'quarantined_untrusted' AND vc.author_type <> 'quarantined_untrusted'`)
	if len(f.SourceKinds) > 0 {
		b.WriteString(` AND vc.source_kind IN (` + placeholders(len(f.SourceKinds)) + `)`)
		for _, sk := range f.SourceKinds {
			args = append(args, sk)
		}
	}
	if f.VerifiedOnly {
		b.WriteString(` AND vc.verified = 1`)
	}
	if f.AsOfUnix > 0 {
		b.WriteString(` AND vc.valid_from <= ? AND (vc.valid_until IS NULL OR vc.valid_until > ?)`)
		args = append(args, f.AsOfUnix, f.AsOfUnix)
	} else if !f.IncludeSuperseded {
		b.WriteString(` AND (vc.superseded_by IS NULL OR vc.superseded_by = '') AND vc.valid_until IS NULL`)
	}
	b.WriteString(` ORDER BY score DESC, f.chunk_id ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search vector_chunks_fts %q: %w", query, err)
	}
	defer func() { _ = rows.Close() }()

	var hits []VectorChunkFTSHit
	for rows.Next() {
		var h VectorChunkFTSHit
		if err := rows.Scan(&h.ChunkID, &h.Score); err != nil {
			return nil, fmt.Errorf("scan vector_chunks_fts hit: %w", err)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vector_chunks_fts hits: %w", err)
	}
	return hits, nil
}

func buildVectorFTSQuery(query string) string {
	tokens := bm25.Tokenize(query)
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tokens))
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		parts = append(parts, `"`+escaped+`"`)
	}
	return strings.Join(parts, " OR ")
}

// GetVectorChunksByIDs hydrates full VectorChunk records for the given chunkIDs,
// preserving the deduplicated input order.
func (s *Store) GetVectorChunksByIDs(chunkIDs []string) ([]model.VectorChunk, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	orderedIDs := make([]string, 0, len(chunkIDs))
	seen := make(map[string]struct{}, len(chunkIDs))
	for _, id := range chunkIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		orderedIDs = append(orderedIDs, id)
	}
	if len(orderedIDs) == 0 {
		return nil, nil
	}

	byID := make(map[string]model.VectorChunk, len(orderedIDs))
	const batchSize = 500
	for start := 0; start < len(orderedIDs); start += batchSize {
		end := start + batchSize
		if end > len(orderedIDs) {
			end = len(orderedIDs)
		}
		batch := orderedIDs[start:end]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		query := `SELECT ` + vectorChunkSelectCols + `
			FROM vector_chunks vc
			WHERE vc.chunk_id IN (` + placeholders(len(batch)) + `)`
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return nil, fmt.Errorf("get vector_chunks by ids: %w", err)
		}
		for rows.Next() {
			ch, err := scanVectorChunkFields(rows)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan vector_chunk by id: %w", err)
			}
			byID[ch.ChunkID] = ch
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate vector_chunks by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close vector_chunks by ids rows: %w", err)
		}
	}

	out := make([]model.VectorChunk, 0, len(byID))
	for _, id := range orderedIDs {
		if ch, ok := byID[id]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}

// ListVectorChunkSlabs loads compact metadata and quantized INT8 vectors for all
// non-quarantined vector_chunks to support fast Stage-1 in-memory ANN scans.
func (s *Store) ListVectorChunkSlabs() ([]VectorChunkSlab, error) {
	rows, err := s.db.Query(`SELECT
		chunk_id, source_kind, verified, valid_from, valid_until,
		COALESCE(superseded_by, ''), drift_status, source_path, vec_int8, vec_scale, dims
		FROM vector_chunks
		WHERE drift_status <> 'quarantined_untrusted' AND author_type <> 'quarantined_untrusted'
		ORDER BY chunk_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list vector_chunk slabs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var slabs []VectorChunkSlab
	for rows.Next() {
		var sl VectorChunkSlab
		var verified int
		var validUntil sql.NullInt64
		var vecInt8Blob []byte
		var vecScale float64
		if err := rows.Scan(
			&sl.ChunkID, &sl.SourceKind, &verified, &sl.ValidFrom, &validUntil,
			&sl.SupersededBy, &sl.DriftStatus, &sl.SourcePath, &vecInt8Blob, &vecScale, &sl.Dims,
		); err != nil {
			return nil, fmt.Errorf("scan vector_chunk slab: %w", err)
		}
		sl.Verified = verified != 0
		if validUntil.Valid {
			v := validUntil.Int64
			sl.ValidUntil = &v
		}
		sl.VecInt8 = unpackInt8s(vecInt8Blob)
		sl.VecScale = float32(vecScale)
		slabs = append(slabs, sl)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vector_chunk slabs: %w", err)
	}
	return slabs, nil
}

// ListChangeRequestIDs returns the set of all change_request IDs currently
// stored in change_requests so incremental Git ingestion can skip already
// ingested commits while preserving cross-batch parent edges.
func (s *Store) ListChangeRequestIDs() (map[string]struct{}, error) {
	rows, err := s.db.Query(`SELECT cr_id FROM change_requests`)
	if err != nil {
		return nil, fmt.Errorf("list change_request ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan change_request id: %w", err)
		}
		if id != "" {
			out[id] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate change_request ids: %w", err)
	}
	return out, nil
}

// DetectVectorEmbedConfig returns the dominant (embed_model, dims) pair and
// total vector_chunks count currently stored in the database so incremental
// reindexing can automatically reuse the existing embedding space.
func (s *Store) DetectVectorEmbedConfig() (embedModel string, dims int, totalChunks int64, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM vector_chunks`).Scan(&totalChunks); err != nil {
		return "", 0, 0, fmt.Errorf("count vector_chunks: %w", err)
	}
	if totalChunks == 0 {
		return "", 0, 0, nil
	}
	var cnt int64
	qErr := s.db.QueryRow(`SELECT embed_model, dims, COUNT(*) AS cnt
		FROM vector_chunks
		WHERE embed_model <> '' AND dims > 0
		GROUP BY embed_model, dims
		ORDER BY cnt DESC, embed_model ASC
		LIMIT 1`).Scan(&embedModel, &dims, &cnt)
	if errors.Is(qErr, sql.ErrNoRows) {
		return "", 0, totalChunks, nil
	}
	if qErr != nil {
		return "", 0, totalChunks, fmt.Errorf("detect vector embed config: %w", qErr)
	}
	return embedModel, dims, totalChunks, nil
}

// Stats returns row counts for the given viewGen (and global history/vector tables).
func (s *Store) Stats(viewGen int64) (StoreStats, error) {
	st := StoreStats{
		ViewGen:        viewGen,
		SymbolsByLayer: make(map[model.Layer]int),
	}
	genQueries := []struct {
		query string
		dst   *int
	}{
		{`SELECT COUNT(*) FROM file_blobs WHERE view_gen = ?`, &st.FileBlobs},
		{`SELECT COUNT(*) FROM file_deps WHERE view_gen = ?`, &st.FileDeps},
		{`SELECT COUNT(*) FROM file_trigrams WHERE view_gen = ?`, &st.FileTrigrams},
		{`SELECT COUNT(*) FROM symbols WHERE view_gen = ?`, &st.Symbols},
		{`SELECT COUNT(*) FROM edges WHERE view_gen = ?`, &st.Edges},
		{`SELECT COUNT(*) FROM unresolved_refs WHERE view_gen = ?`, &st.UnresolvedRefs},
		{`SELECT COUNT(*) FROM reach_index WHERE view_gen = ?`, &st.ReachEntries},
		{`SELECT COUNT(*) FROM safety_findings WHERE view_gen = ?`, &st.SafetyFindings},
	}
	for _, q := range genQueries {
		if err := s.db.QueryRow(q.query, viewGen).Scan(q.dst); err != nil {
			return st, fmt.Errorf("stats query (%s): %w", q.query, err)
		}
	}

	globalQueries := []struct {
		query string
		dst   *int
	}{
		{`SELECT COUNT(*) FROM change_requests`, &st.ChangeRequests},
		{`SELECT COUNT(*) FROM symbol_changes`, &st.SymbolChanges},
		{`SELECT COUNT(*) FROM vector_chunks`, &st.VectorChunks},
		{`SELECT COUNT(*) FROM chunk_symbol_links`, &st.ChunkSymbolLinks},
	}
	for _, q := range globalQueries {
		if err := s.db.QueryRow(q.query).Scan(q.dst); err != nil {
			return st, fmt.Errorf("stats query (%s): %w", q.query, err)
		}
	}

	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM stmt_facts sf JOIN symbols s ON s.sym_pk = sf.owner_pk WHERE s.view_gen = ?`,
		viewGen,
	).Scan(&st.StmtFacts); err != nil {
		return st, fmt.Errorf("stats stmt_facts: %w", err)
	}

	rows, err := s.db.Query(`SELECT layer, COUNT(*) FROM symbols WHERE view_gen = ? GROUP BY layer`, viewGen)
	if err != nil {
		return st, fmt.Errorf("stats symbols by layer: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var layer string
		var cnt int
		if err := rows.Scan(&layer, &cnt); err != nil {
			return st, fmt.Errorf("scan symbol layer count: %w", err)
		}
		st.SymbolsByLayer[model.Layer(layer)] = cnt
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("iterate symbol layer counts: %w", err)
	}
	return st, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	out := make([]byte, 0, 2*n-1)
	out = append(out, '?')
	for i := 1; i < n; i++ {
		out = append(out, ',', '?')
	}
	return string(out)
}
