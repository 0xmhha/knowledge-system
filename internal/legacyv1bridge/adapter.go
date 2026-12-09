// Package legacyv1bridge provides the Strangler bridge from legacy Schema 1.x
// graph.db storage and reader interfaces (persist.StoreReader, persist.TestFileReader)
// to the normalized SQLite v2.0 Store.
package legacyv1bridge

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

// Compile-time checks that LegacyReaderAdapter implements persist.StoreReader
// and persist.TestFileReader.
var (
	_ persist.StoreReader    = (*LegacyReaderAdapter)(nil)
	_ persist.TestFileReader = (*LegacyReaderAdapter)(nil)
)

const symbolSelectCols = `
	s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
	s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
	s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
	s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
	s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')`

// LegacyReaderAdapter exposes a SQLite v2 Store through the legacy
// persist.StoreReader contract (Strangler pattern).
type LegacyReaderAdapter struct {
	store    *sqlite.Store
	fixedGen int64
}

// NewReader returns a Strangler adapter implementing persist.StoreReader
// over the active generation of store.
func NewReader(store *sqlite.Store) *LegacyReaderAdapter {
	return &LegacyReaderAdapter{store: store}
}

// NewReaderForGen returns a Strangler adapter pinned to a specific viewGen.
func NewReaderForGen(store *sqlite.Store, viewGen int64) *LegacyReaderAdapter {
	return &LegacyReaderAdapter{store: store, fixedGen: viewGen}
}

func (a *LegacyReaderAdapter) viewGen() (int64, error) {
	if a.fixedGen > 0 {
		return a.fixedGen, nil
	}
	return a.store.ActiveViewGen()
}

// Close closes the underlying v2 Store.
func (a *LegacyReaderAdapter) Close() error {
	return a.store.Close()
}

// GetManifest reads manifest rows and decodes them into persist.Manifest.
func (a *LegacyReaderAdapter) GetManifest() (persist.Manifest, error) {
	kv, err := a.store.GetManifest()
	if err != nil {
		return persist.Manifest{}, err
	}
	m := persist.Manifest{
		SchemaVersion:       kv["schema_version"],
		ProjectID:           kv["project_id"],
		SnapshotID:          kv["snapshot_id"],
		DatasetID:           kv["dataset_id"],
		FileManifestDigest:  kv["file_manifest_digest"],
		CapturePolicyDigest: kv["capture_policy_digest"],
		SourceMode:          kv["source_mode"],
		Engine:              kv["engine"],
		BuilderVersion:      kv["builder_version"],
		CKGVersion:          kv["ckg_version"],
		BuildTimestamp:      kv["build_timestamp"],
		SrcRoot:             kv["src_root"],
		SrcRelPath:          kv["src_rel_path"],
		SrcCommit:           kv["src_commit"],
		GoBuild:             kv["go_build"],
		StalenessMethod:     kv["staleness_method"],
		ClusteringStatus:    kv["clustering_status"],
		GraphDigest:         kv["graph_digest"],
		EnrichDigest:        kv["enrich_digest"],
	}
	if m.BuilderVersion == "" {
		m.BuilderVersion = m.CKGVersion
	}
	if m.CKGVersion == "" {
		m.CKGVersion = m.BuilderVersion
	}
	for _, j := range []struct {
		k   string
		dst any
	}{
		{"staleness_files", &m.StalenessFiles},
		{"staleness_mtime_sum", &m.StalenessMTimeSum},
		{"languages", &m.Languages},
		{"stats", &m.Stats},
		{"ckgignore", &m.CKGIgnore},
		{"parse_errors_count", &m.ParseErrorsCount},
		{"unresolved_refs_count", &m.UnresolvedRefsCount},
		{"go_load_errors_count", &m.GoLoadErrorsCount},
		{"history", &m.History},
		{"files", &m.Files},
		{"optional_inputs", &m.OptionalInputs},
	} {
		if raw := kv[j.k]; raw != "" && raw != "null" {
			_ = json.Unmarshal([]byte(raw), j.dst)
		}
	}
	return m, nil
}

// LoadHierarchy derives package hierarchy from EdgeDefines between module/file symbols.
func (a *LegacyReaderAdapter) LoadHierarchy(kind string) ([]persist.HierarchyRow, error) {
	if kind == "topic" {
		return nil, nil
	}
	if kind != "pkg" {
		return nil, fmt.Errorf("unknown hierarchy kind %q", kind)
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT e.src_pk, e.dst_pk FROM edges e
		 JOIN symbols s ON s.sym_pk = e.src_pk
		 WHERE e.view_gen = ? AND e.kind_id = ? AND s.kind = 'module'
		 ORDER BY e.src_pk, e.dst_pk`,
		vg, int(model.EdgeDefines),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []persist.HierarchyRow
	for rows.Next() {
		var srcPK, dstPK int64
		if err := rows.Scan(&srcPK, &dstPK); err != nil {
			return nil, err
		}
		out = append(out, persist.HierarchyRow{
			ParentID: formatLegacyID(srcPK),
			ChildID:  formatLegacyID(dstPK),
			Level:    1,
		})
	}
	return out, rows.Err()
}

// GetNode fetches a node by its 16-hex legacy ID or canonical SymbolID.
func (a *LegacyReaderAdapter) GetNode(id string) (types.Node, error) {
	vg, err := a.viewGen()
	if err != nil {
		return types.Node{}, err
	}
	pk, ok, err := a.resolveSymPK(vg, id)
	if err != nil {
		return types.Node{}, err
	}
	if !ok {
		return types.Node{}, sql.ErrNoRows
	}
	sym, found, err := a.store.GetSymbolByPK(pk)
	if err != nil {
		return types.Node{}, err
	}
	if !found {
		return types.Node{}, sql.ErrNoRows
	}
	return symbolToLegacyNode(sym), nil
}

// FindSymbol implements persist.StoreReader.FindSymbol over SQLite v2.
func (a *LegacyReaderAdapter) FindSymbol(name string, exact bool, opts persist.FindSymbolOptions) ([]types.Node, error) {
	if name == "" {
		return nil, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit == 0 {
		limit = persist.DefaultFindSymbolLimit
	}

	var b strings.Builder
	args := []any{}
	b.WriteString(`SELECT ` + symbolSelectCols + `
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?`)
	args = append(args, vg)

	if exact {
		b.WriteString(` AND s.qualified_name = ?`)
		args = append(args, name)
	} else {
		sameCase, suffixCollation := ` AND simple_name = ?`, ``
		if opts.IgnoreCase {
			sameCase, suffixCollation = ``, ` COLLATE NOCASE`
		}
		b.WriteString(` AND s.sym_pk IN (
			SELECT sym_pk FROM symbols WHERE view_gen = ? AND qualified_name = ?
			UNION SELECT sym_pk FROM symbols WHERE view_gen = ? AND layer IN ('production','test','generated','outside') AND simple_name = ? COLLATE NOCASE` + sameCase)
		args = append(args, vg, name, vg, name)
		if !opts.IgnoreCase {
			args = append(args, name)
		}
		if i := strings.LastIndexByte(name, '.'); i > 0 && i < len(name)-1 {
			b.WriteString(`
			UNION SELECT sym_pk FROM symbols WHERE view_gen = ? AND layer IN ('production','test','generated','outside') AND simple_name = ? COLLATE NOCASE` + sameCase + `
				AND substr(qualified_name, -?) = ?` + suffixCollation)
			args = append(args, vg, name[i+1:])
			if !opts.IgnoreCase {
				args = append(args, name[i+1:])
			}
			args = append(args, len(name)+1, "."+name)
		}
		b.WriteString(`)`)
	}

	if opts.Language != "" {
		b.WriteString(` AND s.language = ?`)
		args = append(args, opts.Language)
	}
	if len(opts.Kinds) > 0 {
		cond, kArgs := buildLegacyKindFilter("s", opts.Kinds)
		b.WriteString(` AND ` + cond)
		args = append(args, kArgs...)
	}
	b.WriteString(` ORDER BY s.qualified_name ASC, s.sym_pk ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := a.store.DB().Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("legacy FindSymbol %q: %w", name, err)
	}
	defer func() { _ = rows.Close() }()

	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	nodes := symbolsToLegacyNodes(syms)
	for i, sym := range syms {
		if cid := legacyGoCanonicalID(sym); cid != "" {
			nodes[i].CanonicalID = cid
		}
		if nodes[i].Type == types.NodeExternal && nodes[i].FilePath == "" {
			nodes[i].FilePath = types.ExternalFilePath
		}
	}
	return nodes, nil
}

// FindByCanonicalID implements persist.StoreReader.FindByCanonicalID.
func (a *LegacyReaderAdapter) FindByCanonicalID(canonicalID string) (types.Node, bool, error) {
	if canonicalID == "" {
		return types.Node{}, false, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return types.Node{}, false, err
	}
	sym, ok, err := a.store.GetSymbolByID(vg, canonicalID)
	if err != nil {
		return types.Node{}, false, err
	}
	if ok {
		return symbolToLegacyNode(sym), true, nil
	}
	if v2ID := legacyGoIDToSymbolID(canonicalID); v2ID != "" && v2ID != canonicalID {
		if sym2, ok2, err2 := a.store.GetSymbolByID(vg, v2ID); err2 != nil {
			return types.Node{}, false, err2
		} else if ok2 {
			return symbolToLegacyNode(sym2), true, nil
		}
	}
	return types.Node{}, false, nil
}

// NodesByIDs implements persist.StoreReader.NodesByIDs.
func (a *LegacyReaderAdapter) NodesByIDs(ids []string) ([]types.Node, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	pks, canonIDs := splitIDs(ids)
	seen := make(map[int64]types.Node, len(ids))

	for start := 0; start < len(pks); start += 400 {
		chunk := pks[start:min(start+400, len(pks))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, vg)
		for _, pk := range chunk {
			args = append(args, pk)
		}
		rows, err := a.store.DB().Query(
			`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
			 WHERE s.view_gen = ? AND s.sym_pk IN (`+placeholders(len(chunk))+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		syms, scanErr := scanSymbols(rows)
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, sym := range syms {
			seen[sym.SymPK] = symbolToLegacyNode(sym)
		}
	}
	for _, cid := range canonIDs {
		sym, ok, err := a.store.GetSymbolByID(vg, cid)
		if err != nil {
			return nil, err
		}
		if ok {
			seen[sym.SymPK] = symbolToLegacyNode(sym)
		}
	}
	out := make([]types.Node, 0, len(seen))
	for _, n := range seen {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// QueryNodes implements persist.StoreReader.QueryNodes.
func (a *LegacyReaderAdapter) QueryNodes(parent string, limit int) ([]types.Node, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	var rows *sql.Rows
	if parent == "" {
		rows, err = a.store.DB().Query(
			`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
			 WHERE s.view_gen = ? AND s.kind = 'module' ORDER BY s.sym_pk LIMIT ?`,
			vg, limit,
		)
	} else {
		parentPK, ok, errPK := a.resolveSymPK(vg, parent)
		if errPK != nil {
			return nil, errPK
		}
		if !ok {
			return nil, nil
		}
		rows, err = a.store.DB().Query(
			`SELECT `+symbolSelectCols+` FROM symbols s
			 JOIN edges e ON e.dst_pk = s.sym_pk
			 LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
			 WHERE e.view_gen = ? AND e.src_pk = ? AND e.kind_id = ?
			 ORDER BY s.sym_pk LIMIT ?`,
			vg, parentPK, int(model.EdgeDefines), limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	nodes := symbolsToLegacyNodes(syms)
	for i, sym := range syms {
		if cid := legacyGoCanonicalID(sym); cid != "" {
			nodes[i].CanonicalID = cid
		}
		if nodes[i].Type == types.NodeExternal && nodes[i].FilePath == "" {
			nodes[i].FilePath = types.ExternalFilePath
		}
	}
	return nodes, nil
}

// TopNodes implements persist.StoreReader.TopNodes.
func (a *LegacyReaderAdapter) TopNodes(metric string, limit int, excludeTypes ...string) ([]types.Node, error) {
	var orderCol string
	switch metric {
	case "pagerank":
		orderCol = "s.authority"
	case "usage":
		orderCol = "s.in_degree"
	default:
		return nil, persist.ErrInvalidMetric
	}
	if limit <= 0 {
		limit = 200
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	args := []any{vg}
	b.WriteString(`SELECT ` + symbolSelectCols + ` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id WHERE s.view_gen = ?`)
	if len(excludeTypes) > 0 {
		b.WriteString(` AND s.lang_kind NOT IN (` + placeholders(len(excludeTypes)) + `)`)
		for _, t := range excludeTypes {
			args = append(args, t)
		}
	}
	b.WriteString(` ORDER BY ` + orderCol + ` DESC, s.sym_pk ASC LIMIT ?`)
	args = append(args, limit)

	rows, err := a.store.DB().Query(b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	nodes := symbolsToLegacyNodes(syms)
	for i, sym := range syms {
		if cid := legacyGoCanonicalID(sym); cid != "" {
			nodes[i].CanonicalID = cid
		}
		if nodes[i].Type == types.NodeExternal && nodes[i].FilePath == "" {
			nodes[i].FilePath = types.ExternalFilePath
		}
	}
	return nodes, nil
}

// DistinctFilePaths implements persist.StoreReader.DistinctFilePaths.
func (a *LegacyReaderAdapter) DistinctFilePaths(language string) ([]string, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT DISTINCT file_path FROM file_blobs WHERE view_gen = ? AND language = ? AND file_path != '' ORDER BY file_path`,
		vg, language,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueryEdgesByType implements persist.StoreReader.QueryEdgesByType.
func (a *LegacyReaderAdapter) QueryEdgesByType(t string) ([]types.Edge, error) {
	kindID, ok := model.ParseEdgeKindID(t)
	if !ok {
		return nil, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		 FROM edges WHERE view_gen = ? AND kind_id = ?`,
		vg, int(kindID),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	es, err := scanEdges(rows)
	if err != nil {
		return nil, err
	}
	return edgesToLegacyEdges(es), nil
}

// QueryEdgesForNodes implements persist.StoreReader.QueryEdgesForNodes.
func (a *LegacyReaderAdapter) QueryEdgesForNodes(ids []string) ([]types.Edge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	pks, err := a.resolveSymPKs(vg, ids)
	if err != nil || len(pks) == 0 {
		return nil, err
	}
	type edgeKey struct {
		src, dst int64
		kind     model.EdgeKindID
		line     int
		dispatch string
	}
	seen := make(map[edgeKey]struct{})
	var out []types.Edge

	for start := 0; start < len(pks); start += 400 {
		chunk := pks[start:min(start+400, len(pks))]
		ph := placeholders(len(chunk))
		args := make([]any, 0, 1+2*len(chunk))
		args = append(args, vg)
		for _, pk := range chunk {
			args = append(args, pk)
		}
		for _, pk := range chunk {
			args = append(args, pk)
		}
		rows, err := a.store.DB().Query(
			`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
			 FROM edges WHERE view_gen = ? AND (src_pk IN (`+ph+`) OR dst_pk IN (`+ph+`))`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		es, scanErr := scanEdges(rows)
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, e := range es {
			k := edgeKey{e.SrcPK, e.DstPK, e.KindID, e.Line, e.DispatchKind}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, edgeToLegacyEdge(e))
		}
	}
	return out, nil
}

// GetEdgesFrom returns outgoing edges from node id (16-hex sym_pk or SymbolID).
func (a *LegacyReaderAdapter) GetEdgesFrom(id string, edgeTypes ...string) ([]types.Edge, error) {
	return a.getEdgesEndpoint(false, id, edgeTypes...)
}

// GetEdgesTo returns incoming edges to node id (16-hex sym_pk or SymbolID).
func (a *LegacyReaderAdapter) GetEdgesTo(id string, edgeTypes ...string) ([]types.Edge, error) {
	return a.getEdgesEndpoint(true, id, edgeTypes...)
}

func (a *LegacyReaderAdapter) getEdgesEndpoint(reverse bool, id string, edgeTypes ...string) ([]types.Edge, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	pk, ok, err := a.resolveSymPK(vg, id)
	if err != nil || !ok {
		return nil, err
	}
	kinds := parseEdgeKinds(edgeTypes)
	if len(edgeTypes) > 0 && len(kinds) == 0 {
		return nil, nil
	}
	var es []model.Edge
	if reverse {
		es, err = a.store.GetEdgesByDst(vg, pk, kinds, true)
	} else {
		es, err = a.store.GetEdgesBySrc(vg, pk, kinds, true)
	}
	if err != nil {
		return nil, err
	}
	return edgesToLegacyEdges(es), nil
}

// EdgeCountsByType implements persist.StoreReader.EdgeCountsByType.
func (a *LegacyReaderAdapter) EdgeCountsByType() (map[string]int, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(`SELECT kind_id, COUNT(*) FROM edges WHERE view_gen = ? GROUP BY kind_id`, vg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]int)
	for rows.Next() {
		var kindID, cnt int
		if err := rows.Scan(&kindID, &cnt); err != nil {
			return nil, err
		}
		if name := model.EdgeKindName(model.EdgeKindID(kindID)); name != "" {
			out[name] = cnt
		}
	}
	return out, rows.Err()
}

// NeighborhoodByQname implements persist.StoreReader.NeighborhoodByQname.
func (a *LegacyReaderAdapter) NeighborhoodByQname(qname string, depth int, reverse bool, edgeTypes ...string) ([]types.Node, []types.Edge, error) {
	roots, err := a.FindSymbol(qname, true, persist.FindSymbolOptions{})
	if err != nil {
		return nil, nil, err
	}
	return a.neighborhoodFrom(roots, depth, reverse, edgeTypes)
}

// NeighborhoodByIDs implements persist.StoreReader.NeighborhoodByIDs.
func (a *LegacyReaderAdapter) NeighborhoodByIDs(ids []string, depth int, reverse bool, edgeTypes ...string) ([]types.Node, []types.Edge, error) {
	roots, err := a.NodesByIDs(ids)
	if err != nil {
		return nil, nil, err
	}
	return a.neighborhoodFrom(roots, depth, reverse, edgeTypes)
}

func (a *LegacyReaderAdapter) neighborhoodFrom(roots []types.Node, depth int, reverse bool, edgeTypes []string) ([]types.Node, []types.Edge, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, nil, err
	}
	kinds := parseEdgeKinds(edgeTypes)
	if len(edgeTypes) > 0 && len(kinds) == 0 {
		return roots, nil, nil
	}
	seen := make(map[string]types.Node, len(roots))
	frontier := make([]int64, 0, len(roots))
	for _, r := range roots {
		seen[r.ID] = r
		if pk, ok := parseHexPK(r.ID); ok {
			frontier = append(frontier, pk)
		}
	}
	var allEdges []types.Edge
	for d := 0; d < depth && len(frontier) > 0; d++ {
		var es []model.Edge
		for _, pk := range frontier {
			var part []model.Edge
			if reverse {
				part, err = a.store.GetEdgesByDst(vg, pk, kinds, true)
			} else {
				part, err = a.store.GetEdgesBySrc(vg, pk, kinds, true)
			}
			if err != nil {
				return nil, nil, err
			}
			es = append(es, part...)
		}
		var nextIDs []string
		for _, e := range es {
			le := edgeToLegacyEdge(e)
			allEdges = append(allEdges, le)
			nextID := le.Dst
			if reverse {
				nextID = le.Src
			}
			if _, ok := seen[nextID]; !ok {
				nextIDs = append(nextIDs, nextID)
			}
		}
		ns, err := a.NodesByIDs(nextIDs)
		if err != nil {
			return nil, nil, err
		}
		frontier = frontier[:0]
		for _, n := range ns {
			if _, ok := seen[n.ID]; !ok {
				seen[n.ID] = n
				if pk, ok := parseHexPK(n.ID); ok {
					frontier = append(frontier, pk)
				}
			}
		}
	}
	out := make([]types.Node, 0, len(seen))
	for _, n := range seen {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, allEdges, nil
}

// SubgraphByQname implements persist.StoreReader.SubgraphByQname.
func (a *LegacyReaderAdapter) SubgraphByQname(qname string, depth int) ([]types.Node, []types.Edge, error) {
	fwdN, fwdE, err := a.NeighborhoodByQname(qname, depth, false)
	if err != nil {
		return nil, nil, err
	}
	revN, revE, err := a.NeighborhoodByQname(qname, depth, true)
	if err != nil {
		return nil, nil, err
	}
	merged := make(map[string]types.Node, len(fwdN)+len(revN))
	for _, n := range fwdN {
		merged[n.ID] = n
	}
	for _, n := range revN {
		merged[n.ID] = n
	}
	out := make([]types.Node, 0, len(merged))
	for _, n := range merged {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, append(fwdE, revE...), nil
}

// Search implements persist.StoreReader.Search.
func (a *LegacyReaderAdapter) Search(q string, limit int) ([]types.Node, error) {
	return a.SearchWithOpts(q, limit, persist.SearchFTSOptions{})
}

// SearchWithOpts implements persist.StoreReader.SearchWithOpts.
func (a *LegacyReaderAdapter) SearchWithOpts(q string, limit int, opts persist.SearchFTSOptions) ([]types.Node, error) {
	if hasNonASCII(q) {
		vg, err := a.viewGen()
		if err != nil {
			return nil, err
		}
		if limit <= 0 {
			limit = 50
		}
		pat := "%" + q + "%"
		rows, err := a.store.DB().Query(
			`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
			 WHERE s.view_gen = ? AND (s.name LIKE ? OR s.qualified_name LIKE ?) LIMIT ?`,
			vg, pat, pat, limit,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		syms, err := scanSymbols(rows)
		if err != nil {
			return nil, err
		}
		return symbolsToLegacyNodes(syms), nil
	}
	hits, err := a.SearchFTS(sanitizeFTSQuery(q), limit, opts)
	if err != nil {
		return nil, err
	}
	out := make([]types.Node, len(hits))
	for i, h := range hits {
		out[i] = h.Node
	}
	return out, nil
}

// SearchFTS implements persist.StoreReader.SearchFTS using declaration-only symbol_fts.
func (a *LegacyReaderAdapter) SearchFTS(q string, limit int, opts persist.SearchFTSOptions) ([]persist.SearchHit, error) {
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	effectiveLimit := limit
	if opts.Mode == "and" {
		effectiveLimit = max(limit*3, 30)
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}

	kinds := opts.NodeKinds
	if len(kinds) == 0 {
		kinds = types.SymbolNodeTypes()
	}

	var b strings.Builder
	args := []any{q, vg}
	b.WriteString(`SELECT ` + symbolSelectCols + `, -bm25(symbol_fts) AS raw_score
		FROM symbol_fts f
		JOIN symbols s ON s.sym_pk = f.sym_pk
		LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE symbol_fts MATCH ? AND f.view_gen = ?`)
	if opts.Language != "" {
		b.WriteString(` AND s.language = ?`)
		args = append(args, opts.Language)
	}
	kindCond, kindArgs := buildLegacyKindFilter("s", kinds)
	b.WriteString(` AND ` + kindCond)
	args = append(args, kindArgs...)
	b.WriteString(` ORDER BY raw_score DESC, s.sym_pk ASC LIMIT ?`)
	args = append(args, effectiveLimit)

	rows, err := a.store.DB().Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("legacy SearchFTS %q: %w", q, err)
	}
	defer func() { _ = rows.Close() }()

	var hits []persist.SearchHit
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
			return nil, fmt.Errorf("scan legacy fts hit: %w", err)
		}
		sym.Layer = model.Layer(symLayer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		hits = append(hits, persist.SearchHit{
			Node:     symbolToLegacyNode(sym),
			RawScore: raw,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if opts.Mode == "and" {
		tokens := tokenizeAndTokens(q)
		if len(tokens) > 1 {
			filtered := hits[:0]
			for _, h := range hits {
				hay := strings.ToLower(h.Node.Name + " " + h.Node.QualifiedName + " " + h.Node.Signature + " " + h.Node.DocComment)
				ok := true
				for _, tok := range tokens {
					if !strings.Contains(hay, tok) {
						ok = false
						break
					}
				}
				if ok {
					filtered = append(filtered, h)
				}
			}
			hits = filtered
		}
		if len(hits) > limit {
			hits = hits[:limit]
		}
	}
	normalizeLegacySearchHits(hits)
	return hits, nil
}

// GetBlob slices the deduplicated file_blobs content to the symbol's byte span.
func (a *LegacyReaderAdapter) GetBlob(id string) ([]byte, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	pk, ok, err := a.resolveSymPK(vg, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, sql.ErrNoRows
	}
	sym, found, err := a.store.GetSymbolByPK(pk)
	if err != nil {
		return nil, err
	}
	if !found || sym.FileID == 0 {
		return nil, sql.ErrNoRows
	}
	fb, fbOK, err := a.store.GetFileBlob(vg, sym.FileID)
	if err != nil {
		return nil, err
	}
	if !fbOK {
		return nil, sql.ErrNoRows
	}
	if sym.Kind == "file" || (sym.StartByte == 0 && sym.EndByte == 0) {
		return fb.Content, nil
	}
	return []byte(sqlite.SliceBytes(fb.Content, sym.StartByte, sym.EndByte)), nil
}

// NodesByFilePath implements persist.StoreReader.NodesByFilePath.
func (a *LegacyReaderAdapter) NodesByFilePath(path string) ([]types.Node, error) {
	if path == "" {
		return nil, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT `+symbolSelectCols+` FROM symbols s
		 JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = ? AND fb.file_path = ?
		 ORDER BY s.start_line ASC, s.sym_pk ASC`,
		vg, path,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	nodes := symbolsToLegacyNodes(syms)
	for i, sym := range syms {
		if cid := legacyGoCanonicalID(sym); cid != "" {
			nodes[i].CanonicalID = cid
		}
		if nodes[i].Type == types.NodeExternal && nodes[i].FilePath == "" {
			nodes[i].FilePath = types.ExternalFilePath
		}
	}
	return nodes, nil
}

// BlobsByFilePath reads the single deduplicated file_blob for path once and
// slices every symbol's source span in memory.
func (a *LegacyReaderAdapter) BlobsByFilePath(path string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if path == "" {
		return out, nil
	}
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	fb, ok, err := a.store.GetFileBlobByPath(vg, path)
	if err != nil || !ok {
		return out, err
	}
	nodes, err := a.NodesByFilePath(path)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.Type == types.NodeFile || (n.StartByte == 0 && n.EndByte == 0) {
			out[n.ID] = fb.Content
		} else {
			out[n.ID] = []byte(sqlite.SliceBytes(fb.Content, n.StartByte, n.EndByte))
		}
	}
	return out, nil
}

// ExportChunked writes static JSON chunks compatible with the legacy viewer.
func (a *LegacyReaderAdapter) ExportChunked(outDir string, nodeChunkSize, edgeChunkSize int) error {
	if nodeChunkSize <= 0 {
		nodeChunkSize = 5000
	}
	if edgeChunkSize <= 0 {
		edgeChunkSize = 10000
	}
	for _, sub := range []string{"nodes", "edges", "hierarchy", "blobs"} {
		if err := os.MkdirAll(filepath.Join(outDir, sub), 0o755); err != nil {
			return err
		}
	}
	m, err := a.GetManifest()
	if err != nil {
		return err
	}
	if err := writeJSONFile(filepath.Join(outDir, "manifest.json"), m); err != nil {
		return err
	}
	pkgRows, _ := a.LoadHierarchy("pkg")
	if err := writeJSONFile(filepath.Join(outDir, "hierarchy", "pkg_tree.json"), pkgRows); err != nil {
		return err
	}
	if err := writeJSONFile(filepath.Join(outDir, "hierarchy", "topic_tree.json"), []persist.HierarchyRow{}); err != nil {
		return err
	}

	nodes, err := a.AllNodes()
	if err != nil {
		return err
	}
	for i, idx := 0, 0; i < len(nodes); i, idx = i+nodeChunkSize, idx+1 {
		end := min(i+nodeChunkSize, len(nodes))
		if err := writeJSONFile(filepath.Join(outDir, "nodes", fmt.Sprintf("chunk_%04d.json", idx)), nodes[i:end]); err != nil {
			return err
		}
	}
	edges, err := a.AllEdges()
	if err != nil {
		return err
	}
	for i, idx := 0, 0; i < len(edges); i, idx = i+edgeChunkSize, idx+1 {
		end := min(i+edgeChunkSize, len(edges))
		if err := writeJSONFile(filepath.Join(outDir, "edges", fmt.Sprintf("chunk_%04d.json", idx)), edges[i:end]); err != nil {
			return err
		}
	}
	return nil
}

func writeJSONFile(path string, v any) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, buf, 0o644)
}

// AmbiguousMetaNodes returns nil because SQLite v2 keeps history metadata out of symbols.
func (a *LegacyReaderAdapter) AmbiguousMetaNodes() ([]types.Node, error) {
	return nil, nil
}

// AllNodes implements persist.StoreReader.AllNodes.
func (a *LegacyReaderAdapter) AllNodes() ([]types.Node, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id WHERE s.view_gen = ? ORDER BY s.sym_pk`,
		vg,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	nodes := symbolsToLegacyNodes(syms)
	for i, sym := range syms {
		if cid := legacyGoCanonicalID(sym); cid != "" {
			nodes[i].CanonicalID = cid
		}
		if nodes[i].Type == types.NodeExternal && nodes[i].FilePath == "" {
			nodes[i].FilePath = types.ExternalFilePath
		}
	}
	return nodes, nil
}

// AllEdges implements persist.StoreReader.AllEdges.
func (a *LegacyReaderAdapter) AllEdges() ([]types.Edge, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	rows, err := a.store.DB().Query(
		`SELECT view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer
		 FROM edges WHERE view_gen = ?`,
		vg,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	es, err := scanEdges(rows)
	if err != nil {
		return nil, err
	}
	return edgesToLegacyEdges(es), nil
}

// GetNodePRs implements persist.StoreReader.GetNodePRs via 3NF symbol_changes + change_requests.
func (a *LegacyReaderAdapter) GetNodePRs(nodeID string, cutoff time.Time) ([]types.PRRef, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, err
	}
	symbolID := nodeID
	if pk, ok, err := a.resolveSymPK(vg, nodeID); err != nil {
		return nil, err
	} else if ok {
		if sym, found, err := a.store.GetSymbolByPK(pk); err == nil && found {
			symbolID = sym.SymbolID
		}
	}
	var beforeUnix int64
	if !cutoff.IsZero() {
		beforeUnix = cutoff.UTC().Unix()
	}
	changes, err := a.store.GetSymbolChanges(symbolID, beforeUnix, 200)
	if err != nil {
		return nil, err
	}
	out := make([]types.PRRef, 0, len(changes))
	for _, ch := range changes {
		if ch.Request.PRNumber == nil && ch.Request.IntentSource != "pr" {
			continue
		}
		prNum := 0
		if ch.Request.PRNumber != nil {
			prNum = *ch.Request.PRNumber
		}
		out = append(out, types.PRRef{
			Number:      prNum,
			Title:       ch.Request.Title,
			Summary:     ch.Request.IntentSummary,
			MergedAtUTC: time.Unix(ch.Request.CommittedAt, 0).UTC(),
			Repo:        ch.Request.Repo,
		})
	}
	return out, nil
}

// Review implements persist.StoreReader.Review over SQLite v2 tables.
func (a *LegacyReaderAdapter) Review(qname string, opts persist.ReviewOptions) (persist.Review, error) {
	if opts.CallerDepth <= 0 || opts.CallerDepth > 5 {
		opts.CallerDepth = 5
	}
	if opts.MaxPaths <= 0 {
		opts.MaxPaths = 12
	}
	if opts.MaxItems <= 0 {
		opts.MaxItems = 40
	}
	vg, err := a.viewGen()
	if err != nil {
		return persist.Review{}, err
	}

	var seed model.Symbol
	row := a.store.DB().QueryRow(
		`SELECT `+symbolSelectCols+` FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		 WHERE s.view_gen = ? AND s.qualified_name = ? AND s.kind = 'callable' AND s.layer = 'production'
		 ORDER BY fb.file_path, s.start_line LIMIT 1`,
		vg, qname,
	)
	seed, err = scanSymbol(row)
	if errors.Is(err, sql.ErrNoRows) {
		return persist.Review{}, persist.ErrReviewSeedNotFound
	}
	if err != nil {
		return persist.Review{}, err
	}

	r := persist.Review{
		Seed: persist.ReviewSymbol{
			ID:            formatLegacyID(seed.SymPK),
			QualifiedName: seed.QualifiedName,
			Type:          string(langKindToNodeType(seed.Kind, seed.LangKind)),
			FilePath:      seed.FilePath,
			StartLine:     seed.StartLine,
			EndLine:       seed.EndLine,
		},
		Signature:             seed.Signature,
		Control:               make(map[string]int),
		InterfaceImplementers: make(map[string][]string),
	}

	outEdges, err := a.store.GetEdgesBySrc(vg, seed.SymPK, nil, false)
	if err != nil {
		return persist.Review{}, err
	}
	byKind := make(map[model.EdgeKindID][]int64)
	for _, e := range outEdges {
		byKind[e.KindID] = append(byKind[e.KindID], e.DstPK)
	}
	loadSyms := func(pks []int64) ([]persist.ReviewSymbol, error) {
		if len(pks) == 0 {
			return nil, nil
		}
		seen := make(map[int64]bool, len(pks))
		var out []persist.ReviewSymbol
		for _, pk := range pks {
			if seen[pk] {
				continue
			}
			seen[pk] = true
			sym, ok, err := a.store.GetSymbolByPK(pk)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, symbolToReviewSymbol(sym))
			}
			if len(out) >= opts.MaxItems {
				break
			}
		}
		return out, nil
	}

	if r.UsesTypes, err = loadSyms(byKind[model.EdgeUsesType]); err != nil {
		return persist.Review{}, err
	}
	if r.Instantiates, err = loadSyms(byKind[model.EdgeInstantiates]); err != nil {
		return persist.Review{}, err
	}
	if r.WritesFields, err = loadSyms(byKind[model.EdgeWritesField]); err != nil {
		return persist.Review{}, err
	}
	if r.Goroutines, err = loadSyms(byKind[model.EdgeSpawns]); err != nil {
		return persist.Review{}, err
	}
	if r.SendsTo, err = loadSyms(byKind[model.EdgeSendsTo]); err != nil {
		return persist.Review{}, err
	}
	if r.RecvsFrom, err = loadSyms(byKind[model.EdgeRecvsFrom]); err != nil {
		return persist.Review{}, err
	}
	if r.AcquiresLocks, err = loadSyms(byKind[model.EdgeAcquiresLock]); err != nil {
		return persist.Review{}, err
	}
	if r.ReleasesLocks, err = loadSyms(byKind[model.EdgeReleasesLock]); err != nil {
		return persist.Review{}, err
	}
	if r.TimeoutPaths, err = loadSyms(byKind[model.EdgeTimeoutPath]); err != nil {
		return persist.Review{}, err
	}
	if r.CancellationPaths, err = loadSyms(byKind[model.EdgeCancellationPath]); err != nil {
		return persist.Review{}, err
	}
	calleePKs := append(append([]int64{}, byKind[model.EdgeCalls]...), byKind[model.EdgeInvokes]...)
	if r.Callees, err = loadSyms(calleePKs); err != nil {
		return persist.Review{}, err
	}

	facts, err := a.store.GetStmtFacts(seed.SymPK)
	if err != nil {
		return persist.Review{}, err
	}
	var fb model.FileBlob
	if seed.FileID != 0 {
		fb, _, _ = a.store.GetFileBlob(vg, seed.FileID)
	}
	for _, f := range facts {
		switch f.FactKind {
		case model.FactCallSite:
			r.CallSitesTotal++
			if len(r.CallSites) < opts.MaxItems {
				txt := ""
				if len(fb.Content) > 0 {
					txt = strings.TrimSpace(sqlite.SliceLines(fb.Content, fb.LineOffsets, f.StartLine, f.StartLine))
				}
				r.CallSites = append(r.CallSites, persist.ReviewCallSite{Line: f.StartLine, Text: txt})
			}
		case model.FactJumpReturn:
			if f.MetaTag == "return" || f.MetaTag == "" {
				r.ReturnStatements++
			}
		case model.FactIf:
			r.Control["IfStmt"]++
		case model.FactLoop:
			r.Control["LoopStmt"]++
		case model.FactSwitchSelect:
			r.Control["SwitchStmt"]++
		}
	}

	callers, err := a.store.GetCallers(vg, seed.SymPK, false, opts.MaxItems)
	if err != nil {
		return persist.Review{}, err
	}
	for _, c := range callers {
		r.Callers = append(r.Callers, symbolToReviewSymbol(c.Symbol))
	}

	testCallers, err := a.store.GetCallers(vg, seed.SymPK, true, opts.MaxItems*2)
	if err != nil {
		return persist.Review{}, err
	}
	for _, c := range testCallers {
		if c.Symbol.Layer == model.LayerTest {
			r.TestCallersTotal++
			if len(r.TestCallers) < opts.MaxItems {
				r.TestCallers = append(r.TestCallers, symbolToReviewSymbol(c.Symbol))
			}
		}
	}

	changes, err := a.store.GetSymbolChanges(seed.SymbolID, 0, opts.MaxItems)
	if err != nil {
		return persist.Review{}, err
	}
	r.CommitsTotal = len(changes)
	for _, ch := range changes {
		r.Commits = append(r.Commits, persist.ReviewCommit{
			SHA:     ch.Request.CRID,
			Time:    ch.Request.CommittedAt,
			Subject: ch.Request.Title,
		})
	}
	return r, nil
}

// TestFileRoles implements persist.TestFileReader.
func (a *LegacyReaderAdapter) TestFileRoles() (map[string]bool, bool, error) {
	vg, err := a.viewGen()
	if err != nil {
		return nil, false, err
	}
	rows, err := a.store.DB().Query(`SELECT file_path, layer FROM file_blobs WHERE view_gen = ? AND file_path != ''`, vg)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()

	roles := make(map[string]bool)
	for rows.Next() {
		var fp, layer string
		if err := rows.Scan(&fp, &layer); err != nil {
			return nil, false, err
		}
		roles[fp] = layer == string(model.LayerTest)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return roles, len(roles) > 0, nil
}

func (a *LegacyReaderAdapter) resolveSymPK(viewGen int64, id string) (int64, bool, error) {
	if id == "" {
		return 0, false, nil
	}
	if pk, ok := parseHexPK(id); ok {
		var exists int
		err := a.store.DB().QueryRow(`SELECT 1 FROM symbols WHERE sym_pk = ? LIMIT 1`, pk).Scan(&exists)
		if err == nil {
			return pk, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	sym, ok, err := a.store.GetSymbolByID(viewGen, id)
	if err != nil || !ok {
		return 0, false, err
	}
	return sym.SymPK, true, nil
}

func (a *LegacyReaderAdapter) resolveSymPKs(viewGen int64, ids []string) ([]int64, error) {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		pk, ok, err := a.resolveSymPK(viewGen, id)
		if err != nil {
			return nil, err
		}
		if ok && !seen[pk] {
			seen[pk] = true
			out = append(out, pk)
		}
	}
	return out, nil
}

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

func sanitizeFTSQuery(q string) string {
	q = strings.TrimSpace(q)
	if strings.Contains(q, "*") {
		return q
	}
	if strings.HasPrefix(q, `"`) && strings.HasSuffix(q, `"`) && len(q) >= 2 {
		return q
	}
	fields := strings.FieldsFunc(q, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '.', '"', '-', '/', ':', ',', ';',
			'(', ')', '[', ']', '{', '}', '<', '>':
			return true
		}
		return false
	})
	if len(fields) == 0 {
		return q
	}
	if len(fields) == 1 {
		tok := trimFTSToken(fields[0])
		if len(tok) >= 2 {
			return tok + "*"
		}
		return q
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		tok := trimFTSToken(f)
		if len(tok) < 2 {
			continue
		}
		lower := strings.ToLower(tok)
		if lower == "and" || lower == "or" || lower == "not" || lower == "near" {
			continue
		}
		parts = append(parts, tok+"*")
	}
	if len(parts) == 0 {
		return q
	}
	return strings.Join(parts, " OR ")
}

func trimFTSToken(t string) string {
	return strings.TrimFunc(t, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_'
	})
}

func splitIDs(ids []string) (pks []int64, canonIDs []string) {
	for _, id := range ids {
		if pk, ok := parseHexPK(id); ok {
			pks = append(pks, pk)
		} else if id != "" {
			canonIDs = append(canonIDs, id)
		}
	}
	return pks, canonIDs
}

func formatLegacyID(symPK int64) string {
	return fmt.Sprintf("%016x", uint64(symPK))
}

func parseHexPK(id string) (int64, bool) {
	if len(id) != 16 {
		return 0, false
	}
	v, err := strconv.ParseUint(id, 16, 64)
	if err != nil || v == 0 || v > uint64(^uint64(0)>>1) {
		return 0, false
	}
	return int64(v), true
}

func parseEdgeKinds(edgeTypes []string) []model.EdgeKindID {
	var kinds []model.EdgeKindID
	for _, t := range edgeTypes {
		if k, ok := model.ParseEdgeKindID(t); ok {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

func buildLegacyKindFilter(alias string, kinds []types.NodeType) (string, []any) {
	langKinds := make([]string, 0, len(kinds))
	seen := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		s := string(k)
		if !seen[s] {
			seen[s] = true
			langKinds = append(langKinds, s)
		}
	}
	v2Kinds := make([]string, 0, len(kinds))
	seenV2 := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		vk := legacyNodeTypeToV2Kind(k)
		if !seenV2[vk] {
			seenV2[vk] = true
			v2Kinds = append(v2Kinds, vk)
		}
	}
	args := make([]any, 0, len(langKinds)+len(v2Kinds))
	for _, lk := range langKinds {
		args = append(args, lk)
	}
	for _, vk := range v2Kinds {
		args = append(args, vk)
	}
	cond := `(` + alias + `.lang_kind IN (` + placeholders(len(langKinds)) + `) OR (` + alias + `.lang_kind = '' AND ` + alias + `.kind IN (` + placeholders(len(v2Kinds)) + `)))`
	return cond, args
}

func symbolToLegacyNode(sym model.Symbol) types.Node {
	n := types.Node{
		ID:            formatLegacyID(sym.SymPK),
		Type:          langKindToNodeType(sym.Kind, sym.LangKind),
		Name:          sym.Name,
		QualifiedName: sym.QualifiedName,
		CanonicalID:   sym.SymbolID,
		FilePath:      sym.FilePath,
		StartLine:     sym.StartLine,
		EndLine:       sym.EndLine,
		StartByte:     sym.StartByte,
		EndByte:       sym.EndByte,
		Language:      sym.Language,
		Visibility:    sym.Visibility,
		Signature:     sym.Signature,
		DocComment:    sym.DocSummary,
		InDegree:      sym.InDegree,
		OutDegree:     sym.OutDegree,
		PageRank:      sym.Authority,
		UsageScore:    float64(sym.InDegree),
		Confidence:    tierToConfidence(sym.Provenance),
		SubKind:       sym.SubKind,
	}
	if n.Type == types.NodeExternal && n.FilePath == "" {
		n.FilePath = types.ExternalFilePath
	}
	if sym.AttrsJSON != "" {
		unmarshalLegacyAttrs(sym.AttrsJSON, &n)
	}
	return n
}

// legacyGoCanonicalID converts Universal SymbolID v2 (go:<mod>[@<ver>]:<path>[@<disamb>])
// back to the Go compiler CanonicalID expected by verify.RunGo (<mod>.<path>[@<line>]).
func legacyGoCanonicalID(sym model.Symbol) string {
	if sym.SymbolID == "" {
		return ""
	}
	if sym.Language != "" && sym.Language != identity.LangGo && !strings.HasPrefix(sym.SymbolID, "go:") {
		return sym.SymbolID
	}
	p, err := identity.Parse(sym.SymbolID)
	if err != nil || p.Lang != identity.LangGo {
		return sym.SymbolID
	}
	mod := p.ModuleID
	if at := strings.IndexByte(mod, '@'); at > 0 {
		mod = mod[:at]
	}

	var cid string
	switch {
	case p.SymbolPath == "builtin.error.Error":
		cid = p.SymbolPath
	case mod == "builtin" && !strings.HasPrefix(p.SymbolPath, "builtin."):
		cid = "builtin." + p.SymbolPath
	case mod == "root" && strings.Contains(p.SymbolPath, "."):
		cid = p.SymbolPath
	case strings.HasPrefix(p.SymbolPath, mod+"."):
		cid = p.SymbolPath
	case mod != "" && mod != "root":
		cid = mod + "." + p.SymbolPath
	default:
		cid = p.SymbolPath
	}

	if sym.Name == "init" && sym.StartLine > 0 {
		cid = fmt.Sprintf("%s@%d", cid, sym.StartLine)
	}
	return cid
}

func legacyGoIDToSymbolID(legacyID string) string {
	if legacyID == "" || strings.Contains(legacyID, ":") {
		return legacyID
	}
	if idx := strings.Index(legacyID, ".("); idx > 0 {
		return "go:" + legacyID[:idx] + ":" + legacyID[idx+1:]
	}
	if idx := strings.LastIndexByte(legacyID, '.'); idx > 0 {
		prefix := legacyID[:idx]
		rest := legacyID[idx+1:]
		if strings.Contains(prefix, "/") {
			return "go:" + prefix + ":" + rest
		}
		return "go:root:" + legacyID
	}
	return ""
}

func symbolsToLegacyNodes(syms []model.Symbol) []types.Node {
	out := make([]types.Node, len(syms))
	for i, s := range syms {
		out[i] = symbolToLegacyNode(s)
	}
	return out
}

func symbolToReviewSymbol(sym model.Symbol) persist.ReviewSymbol {
	return persist.ReviewSymbol{
		ID:            formatLegacyID(sym.SymPK),
		QualifiedName: sym.QualifiedName,
		Type:          string(langKindToNodeType(sym.Kind, sym.LangKind)),
		FilePath:      sym.FilePath,
		StartLine:     sym.StartLine,
		EndLine:       sym.EndLine,
	}
}

func edgeToLegacyEdge(e model.Edge) types.Edge {
	return types.Edge{
		Src:          formatLegacyID(e.SrcPK),
		Dst:          formatLegacyID(e.DstPK),
		Type:         types.EdgeType(model.EdgeKindName(e.KindID)),
		Line:         e.Line,
		Count:        e.Count,
		Confidence:   tierToConfidence(e.Provenance),
		DispatchKind: e.DispatchKind,
	}
}

func edgesToLegacyEdges(es []model.Edge) []types.Edge {
	out := make([]types.Edge, len(es))
	for i, e := range es {
		out[i] = edgeToLegacyEdge(e)
	}
	return out
}

func tierToConfidence(p model.ProvenanceTier) types.Confidence {
	switch {
	case p >= model.TierCompilerVerified:
		return types.ConfExtracted
	case p >= model.TierRuntimeObserved:
		return types.ConfInferred
	default:
		return types.ConfAmbiguous
	}
}

func langKindToNodeType(kind, langKind string) types.NodeType {
	if langKind != "" {
		// Handle prefixed forms like "Go Struct" or exact NodeType strings like "Struct".
		if idx := strings.LastIndexByte(langKind, ' '); idx >= 0 {
			langKind = langKind[idx+1:]
		}
		return types.NodeType(langKind)
	}
	switch kind {
	case "module":
		return types.NodePackage
	case "file":
		return types.NodeFile
	case "type":
		return types.NodeStruct
	case "interface":
		return types.NodeInterface
	case "callable":
		return types.NodeFunction
	case "field":
		return types.NodeField
	case "variable":
		return types.NodeVariable
	case "constant":
		return types.NodeConstant
	case "service":
		return types.NodeEndpoint
	case "message":
		return types.NodeMessageType
	case "external":
		return types.NodeExternal
	case "policy":
		return types.NodePolicy
	default:
		return types.NodeFunction
	}
}

func legacyNodeTypeToV2Kind(nt types.NodeType) string {
	switch nt {
	case types.NodePackage:
		return "module"
	case types.NodeFile:
		return "file"
	case types.NodeStruct, types.NodeClass, types.NodeTypeAlias, types.NodeEnum, types.NodeContract, types.NodeError:
		return "type"
	case types.NodeInterface:
		return "interface"
	case types.NodeFunction, types.NodeMethod, types.NodeModifier, types.NodeConstructor:
		return "callable"
	case types.NodeField, types.NodeMapping:
		return "field"
	case types.NodeVariable, types.NodeParameter, types.NodeLocalVariable, types.NodeGoroutine, types.NodeChannel, types.NodeMutex:
		return "variable"
	case types.NodeConstant:
		return "constant"
	case types.NodeEndpoint:
		return "service"
	case types.NodeMessageType, types.NodeEvent:
		return "message"
	case types.NodeExternal:
		return "external"
	case types.NodePolicy, types.NodeSecurityPattern:
		return "policy"
	default:
		return "callable"
	}
}

type legacyAttrsPayload struct {
	Annotation                    *types.AnnotationPayload `json:"annotation,omitempty"`
	SlotIndex                     *int                     `json:"slot_index,omitempty"`
	HasAssembly                   bool                     `json:"has_assembly,omitempty"`
	HasLowLevelCall               bool                     `json:"has_low_level_call,omitempty"`
	HasValueTransfer              bool                     `json:"has_value_transfer,omitempty"`
	YulBuiltins                   []string                 `json:"yul_builtins,omitempty"`
	IsFunctionTyped               bool                     `json:"is_function_typed,omitempty"`
	HasFunctionTypedVar           bool                     `json:"has_function_typed_var,omitempty"`
	HasFunctionPointerCall        bool                     `json:"has_function_pointer_call,omitempty"`
	HasExternalCall               bool                     `json:"has_external_call,omitempty"`
	HasInheritanceMROFallback     bool                     `json:"has_inheritance_mro_fallback,omitempty"`
	HasFunctionPointerPropagation bool                     `json:"has_function_pointer_propagation,omitempty"`
	HasSelfReentrantCall          bool                     `json:"has_self_reentrant_call,omitempty"`
	HasSelfDelegatecallDead       bool                     `json:"has_self_delegatecall_dead,omitempty"`
	External                      *types.ExternalPackage   `json:"external,omitempty"`
	Commit                        *types.CommitMeta        `json:"commit,omitempty"`
	SyncUnknown                   []types.SyncUnknown      `json:"sync_unknown,omitempty"`
}

func unmarshalLegacyAttrs(raw string, n *types.Node) {
	var a legacyAttrsPayload
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return
	}
	n.Annotation = a.Annotation
	if a.SlotIndex != nil {
		n.SlotIndex = *a.SlotIndex
		n.HasStorageSlot = true
	}
	n.HasAssembly = a.HasAssembly
	n.HasLowLevelCall = a.HasLowLevelCall
	n.HasValueTransfer = a.HasValueTransfer
	n.YulBuiltins = a.YulBuiltins
	n.IsFunctionTyped = a.IsFunctionTyped
	n.HasFunctionTypedVar = a.HasFunctionTypedVar
	n.HasFunctionPointerCall = a.HasFunctionPointerCall
	n.HasExternalCall = a.HasExternalCall
	n.HasInheritanceMROFallback = a.HasInheritanceMROFallback
	n.HasFunctionPointerPropagation = a.HasFunctionPointerPropagation
	n.HasSelfReentrantCall = a.HasSelfReentrantCall
	n.HasSelfDelegatecallDead = a.HasSelfDelegatecallDead
	n.External = a.External
	n.Commit = a.Commit
	n.SyncUnknown = a.SyncUnknown
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func tokenizeAndTokens(q string) []string {
	fields := strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '.' || r == '"'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		t := strings.ToLower(trimFTSToken(f))
		if t == "" || t == "or" || t == "and" || t == "not" {
			continue
		}
		out = append(out, t)
	}
	return out
}

func normalizeLegacySearchHits(hits []persist.SearchHit) {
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
