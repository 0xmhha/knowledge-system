package viewerapi

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	maxPostIDs      = 256
	maxFlowBFSDepth = 8
	maxFlowBFSNodes = 500
)

func validatePostIDs(w http.ResponseWriter, ids []string) bool {
	if len(ids) > maxPostIDs {
		writeClientError(w, http.StatusBadRequest, "too_many_ids", fmt.Sprintf("too many IDs (%d > max %d)", len(ids), maxPostIDs))
		return false
	}
	return true
}

type graphNodeDTO struct {
	ID            string  `json:"id"`
	SymPK         int64   `json:"sym_pk,omitempty"`
	SymbolID      string  `json:"symbol_id,omitempty"`
	Type          string  `json:"type"`
	Kind          string  `json:"kind,omitempty"`
	LangKind      string  `json:"lang_kind,omitempty"`
	Name          string  `json:"name"`
	SimpleName    string  `json:"simple_name,omitempty"`
	QualifiedName string  `json:"qualified_name"`
	FilePath      string  `json:"file_path,omitempty"`
	StartLine     int     `json:"start_line,omitempty"`
	EndLine       int     `json:"end_line,omitempty"`
	Language      string  `json:"language,omitempty"`
	Layer         string  `json:"layer,omitempty"`
	Confidence    string  `json:"confidence,omitempty"`
	Provenance    string  `json:"provenance,omitempty"`
	Signature     string  `json:"signature,omitempty"`
	DocComment    string  `json:"doc_comment,omitempty"`
	InDegree      int     `json:"in_degree"`
	OutDegree     int     `json:"out_degree"`
	UsageScore    float64 `json:"usage_score"`
	Pagerank      float64 `json:"pagerank"`
	Authority     float64 `json:"authority"`
	Hub           float64 `json:"hub"`
}

type graphEdgeDTO struct {
	Src          string `json:"src"`
	Dst          string `json:"dst"`
	Type         string `json:"type"`
	Line         int    `json:"line,omitempty"`
	Count        int    `json:"count,omitempty"`
	Provenance   string `json:"provenance,omitempty"`
	IsCrossLayer bool   `json:"is_cross_layer,omitempty"`
}

func symbolToDTO(sym model.Symbol) graphNodeDTO {
	pr := sym.Authority
	if pr == 0 && (sym.InDegree > 0 || sym.OutDegree > 0) {
		pr = float64(sym.InDegree)
	}
	usage := sym.Hub
	if usage == 0 && (sym.InDegree > 0 || sym.OutDegree > 0) {
		usage = float64(sym.InDegree + sym.OutDegree)
	}
	return graphNodeDTO{
		ID:            sym.SymbolID,
		SymPK:         sym.SymPK,
		SymbolID:      sym.SymbolID,
		Type:          sym.Kind,
		Kind:          sym.Kind,
		LangKind:      sym.LangKind,
		Name:          sym.Name,
		SimpleName:    sym.SimpleName,
		QualifiedName: sym.QualifiedName,
		FilePath:      sym.FilePath,
		StartLine:     sym.StartLine,
		EndLine:       sym.EndLine,
		Language:      sym.Language,
		Layer:         string(sym.Layer),
		Confidence:    "EXTRACTED",
		Provenance:    sym.Provenance.String(),
		Signature:     sym.Signature,
		DocComment:    sym.DocSummary,
		InDegree:      sym.InDegree,
		OutDegree:     sym.OutDegree,
		UsageScore:    usage,
		Pagerank:      pr,
		Authority:     sym.Authority,
		Hub:           sym.Hub,
	}
}

func (s *Server) activeViewGen() (int64, error) {
	if s.cfg.Graph == nil {
		return 0, nil
	}
	return s.cfg.Graph.ActiveViewGen()
}

func (s *Server) handleManifest(w http.ResponseWriter, _ *http.Request) {
	type modelInfo struct {
		Name        string `json:"name,omitempty"`
		Dims        int    `json:"dims,omitempty"`
		TotalChunks int64  `json:"total_chunks"`
	}
	type manifestResponse struct {
		ViewGen          int64               `json:"view_gen"`
		CommitSHA        string              `json:"commit_sha,omitempty"`
		SrcCommit        string              `json:"src_commit,omitempty"`
		CurrentCommit    string              `json:"current_commit,omitempty"`
		SrcRoot          string              `json:"src_root,omitempty"`
		GraphStale       bool                `json:"graph_stale"`
		Nodes            int                 `json:"nodes"`
		Symbols          int                 `json:"symbols"`
		Edges            int                 `json:"edges"`
		FileBlobs        int                 `json:"file_blobs"`
		Chunks           int                 `json:"chunks"`
		VectorChunks     int                 `json:"vector_chunks"`
		Concepts         int                 `json:"concepts"`
		Requirements     int                 `json:"requirements"`
		Assertions       int                 `json:"assertions"`
		PendingDecisions int                 `json:"pending_decisions"`
		Languages        []string            `json:"languages"`
		LanguageCounts   map[string]int      `json:"language_counts"`
		SymbolsByLayer   map[model.Layer]int `json:"symbols_by_layer,omitempty"`
		Model            modelInfo           `json:"model"`
	}

	resp := manifestResponse{
		Languages:      []string{},
		LanguageCounts: map[string]int{},
	}

	if s.cfg.Graph != nil {
		viewGen, err := s.cfg.Graph.ActiveViewGen()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "manifest", err)
			return
		}
		resp.ViewGen = viewGen
		if viewGen > 0 {
			if vg, err := s.cfg.Graph.GetViewGen(viewGen); err == nil {
				resp.CommitSHA = vg.CommitSHA
				resp.SrcCommit = vg.CommitSHA
			}
			if stats, err := s.cfg.Graph.Stats(viewGen); err == nil {
				resp.Nodes = stats.Symbols
				resp.Symbols = stats.Symbols
				resp.Edges = stats.Edges
				resp.FileBlobs = stats.FileBlobs
				resp.Chunks = stats.VectorChunks
				resp.VectorChunks = stats.VectorChunks
				resp.SymbolsByLayer = stats.SymbolsByLayer
			}
			if syms, err := s.cfg.Graph.ListSymbols(viewGen); err == nil {
				for _, sym := range syms {
					if sym.Language != "" {
						resp.LanguageCounts[sym.Language]++
					}
				}
				for lang := range resp.LanguageCounts {
					resp.Languages = append(resp.Languages, lang)
				}
				sort.Strings(resp.Languages)
			}
		}
		if kv, err := s.cfg.Graph.GetManifest(); err == nil {
			if sr := kv["src_root"]; sr != "" {
				resp.SrcRoot = redact.RedactText(sr)
			}
			if resp.SrcCommit == "" && kv["commit_sha"] != "" {
				resp.SrcCommit = kv["commit_sha"]
				resp.CommitSHA = kv["commit_sha"]
			}
		}
	}
	if resp.SrcRoot == "" && s.cfg.DBLabel != "" {
		resp.SrcRoot = redact.RedactText(s.cfg.DBLabel)
	}

	if s.cfg.Vector != nil {
		mName, dims, total, err := s.cfg.Vector.DetectVectorEmbedConfig()
		if err == nil {
			resp.Model = modelInfo{Name: mName, Dims: dims, TotalChunks: total}
			if resp.Chunks == 0 {
				resp.Chunks = int(total)
				resp.VectorChunks = int(total)
			}
		}
	}
	if resp.Model.Name == "" && s.cfg.QueryEmbedder != nil {
		resp.Model.Name = s.cfg.QueryEmbedder.ModelName()
		resp.Model.Dims = s.cfg.QueryEmbedder.Dims()
	}

	if s.cfg.Ontology != nil {
		if list, err := s.cfg.Ontology.ListConcepts("", 10000); err == nil {
			resp.Concepts = len(list)
		}
		if list, err := s.cfg.Ontology.ListRequirements("", 10000); err == nil {
			resp.Requirements = len(list)
		}
		if list, err := s.cfg.Ontology.ListAssertions("", 10000); err == nil {
			resp.Assertions = len(list)
		}
	}

	if s.cfg.Governance != nil {
		if list, err := s.cfg.Governance.ListPendingDecisions("pending", 10000); err == nil {
			resp.PendingDecisions = len(list)
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

type nodeQueryParams struct {
	q       string
	kind    string
	parent  string
	top     string
	limit   int
	exclude map[string]struct{}
	ids     []string
}

func parseNodeQueryParams(r *http.Request) nodeQueryParams {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100000 {
		limit = 5000
	}
	top := strings.TrimSpace(q.Get("top"))
	if top == "" {
		top = strings.TrimSpace(q.Get("metric"))
	}
	exclRaw := q.Get("exclude")
	if exclRaw == "" {
		exclRaw = q.Get("excludeTypes")
	}
	exclude := make(map[string]struct{})
	for _, part := range strings.Split(exclRaw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			exclude[p] = struct{}{}
		}
	}
	var ids []string
	if rawIDs := strings.TrimSpace(q.Get("ids")); rawIDs != "" {
		for _, id := range strings.Split(rawIDs, ",") {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				ids = append(ids, trimmed)
			}
		}
	}
	return nodeQueryParams{
		q:       strings.TrimSpace(q.Get("q")),
		kind:    strings.TrimSpace(q.Get("kind")),
		parent:  strings.TrimSpace(q.Get("parent")),
		top:     top,
		limit:   limit,
		exclude: exclude,
		ids:     ids,
	}
}

func (s *Server) queryGraphNodes(p nodeQueryParams) (int64, []graphNodeDTO, error) {
	if s.cfg.Graph == nil {
		return 0, []graphNodeDTO{}, nil
	}
	viewGen, err := s.cfg.Graph.ActiveViewGen()
	if err != nil {
		return 0, nil, err
	}
	if viewGen <= 0 {
		return 0, []graphNodeDTO{}, nil
	}

	var syms []model.Symbol
	switch {
	case len(p.ids) > 0:
		seen := make(map[string]struct{}, len(p.ids))
		for _, id := range p.ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			if sym, ok, err := s.cfg.Graph.GetSymbolByID(viewGen, id); err == nil && ok {
				syms = append(syms, sym)
			}
		}
	case p.q != "":
		ftsHits, ftsErr := s.cfg.Graph.SearchSymbolFTS(viewGen, p.q, "", p.limit)
		if ftsErr == nil && len(ftsHits) > 0 {
			for _, h := range ftsHits {
				syms = append(syms, h.Symbol)
			}
		} else {
			all, err := s.cfg.Graph.ListSymbols(viewGen)
			if err != nil {
				return 0, nil, err
			}
			needle := strings.ToLower(p.q)
			for _, sym := range all {
				if strings.Contains(strings.ToLower(sym.Name), needle) ||
					strings.Contains(strings.ToLower(sym.QualifiedName), needle) ||
					strings.Contains(strings.ToLower(sym.SimpleName), needle) {
					syms = append(syms, sym)
				}
			}
		}
	default:
		all, err := s.cfg.Graph.ListSymbols(viewGen)
		if err != nil {
			return 0, nil, err
		}
		syms = all
	}

	kindFilter := make(map[string]struct{})
	if p.kind != "" {
		for _, k := range strings.Split(p.kind, ",") {
			if kt := strings.ToLower(strings.TrimSpace(k)); kt != "" {
				kindFilter[kt] = struct{}{}
			}
		}
	}

	filtered := make([]model.Symbol, 0, len(syms))
	for _, sym := range syms {
		lk := strings.ToLower(sym.Kind)
		lt := strings.ToLower(sym.LangKind)
		if _, skip := p.exclude[lk]; skip {
			continue
		}
		if _, skip := p.exclude[lt]; skip {
			continue
		}
		if len(kindFilter) > 0 {
			_, okK := kindFilter[lk]
			_, okL := kindFilter[lt]
			if !okK && !okL {
				continue
			}
		}
		if p.parent != "" {
			if !matchesParentFilter(sym, p.parent) {
				continue
			}
		}
		filtered = append(filtered, sym)
	}

	if p.top != "" {
		sortSymbolsByMetric(filtered, p.top)
	}
	if len(filtered) > p.limit {
		filtered = filtered[:p.limit]
	}

	out := make([]graphNodeDTO, 0, len(filtered))
	for _, sym := range filtered {
		out = append(out, symbolToDTO(sym))
	}
	return viewGen, out, nil
}

func matchesParentFilter(sym model.Symbol, parent string) bool {
	if sym.FilePath == parent || path.Dir(sym.FilePath) == parent {
		return true
	}
	if strings.HasPrefix(sym.FilePath, strings.TrimSuffix(parent, "/")+"/") {
		return true
	}
	if strings.HasPrefix(sym.QualifiedName, parent+".") || sym.QualifiedName == parent {
		return true
	}
	return false
}

func sortSymbolsByMetric(syms []model.Symbol, metric string) {
	m := strings.ToLower(strings.TrimSpace(metric))
	sort.Slice(syms, func(i, j int) bool {
		a, b := syms[i], syms[j]
		switch m {
		case "usage", "hub":
			ua := a.Hub
			if ua == 0 {
				ua = float64(a.InDegree + a.OutDegree)
			}
			ub := b.Hub
			if ub == 0 {
				ub = float64(b.InDegree + b.OutDegree)
			}
			if ua != ub {
				return ua > ub
			}
		default: // pagerank / authority
			if a.Authority != b.Authority {
				return a.Authority > b.Authority
			}
			if a.InDegree != b.InDegree {
				return a.InDegree > b.InDegree
			}
		}
		return a.SymbolID < b.SymbolID
	})
}

func (s *Server) handleGraphNodes(w http.ResponseWriter, r *http.Request) {
	p := parseNodeQueryParams(r)
	if !validatePostIDs(w, p.ids) {
		return
	}
	viewGen, nodes, err := s.queryGraphNodes(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "graph_nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"view_gen": viewGen,
		"nodes":    nodes,
		"total":    len(nodes),
	})
}

func (s *Server) handleGraphNodesByIDs(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if !decodeLimitedJSON(w, r, &body) {
		return
	}
	if !validatePostIDs(w, body.IDs) {
		return
	}
	viewGen, nodes, err := s.queryGraphNodes(nodeQueryParams{ids: body.IDs, limit: len(body.IDs) + 1})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "graph_nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"view_gen": viewGen,
		"nodes":    nodes,
		"total":    len(nodes),
	})
}

func (s *Server) handleLegacyNodes(w http.ResponseWriter, r *http.Request) {
	p := parseNodeQueryParams(r)
	_, nodes, err := s.queryGraphNodes(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleLegacyTopNodes(w http.ResponseWriter, r *http.Request) {
	p := parseNodeQueryParams(r)
	if p.top == "" {
		p.top = "pagerank"
	}
	_, nodes, err := s.queryGraphNodes(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "top_nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleLegacyNodesByIDs(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if !decodeLimitedJSON(w, r, &body) {
		return
	}
	if !validatePostIDs(w, body.IDs) {
		return
	}
	if len(body.IDs) == 0 {
		writeJSON(w, http.StatusOK, []graphNodeDTO{})
		return
	}
	_, nodes, err := s.queryGraphNodes(nodeQueryParams{ids: body.IDs, limit: len(body.IDs) + 1})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "nodes_by_ids", err)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleLegacySearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, []graphNodeDTO{})
		return
	}
	_, nodes, err := s.queryGraphNodes(nodeQueryParams{q: q, limit: 20})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "search", err)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleLegacyHierarchy(w http.ResponseWriter, _ *http.Request) {
	type hierarchyRow struct {
		ParentID   string `json:"parent_id"`
		ChildID    string `json:"child_id"`
		Resolution int    `json:"resolution"`
	}
	if s.cfg.Graph == nil {
		writeJSON(w, http.StatusOK, []hierarchyRow{})
		return
	}
	viewGen, err := s.cfg.Graph.ActiveViewGen()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "hierarchy", err)
		return
	}
	if viewGen <= 0 {
		writeJSON(w, http.StatusOK, []hierarchyRow{})
		return
	}
	syms, err := s.cfg.Graph.ListSymbols(viewGen)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "hierarchy", err)
		return
	}
	rows := make([]hierarchyRow, 0, len(syms))
	for _, sym := range syms {
		if sym.FilePath == "" {
			continue
		}
		dir := path.Dir(sym.FilePath)
		if dir == "." {
			dir = ""
		}
		rows = append(rows, hierarchyRow{
			ParentID: dir,
			ChildID:  sym.SymbolID,
		})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handleGraphEdges(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var body struct {
			NodeIDs []string `json:"node_ids"`
			IDs     []string `json:"ids"`
		}
		if !decodeLimitedJSON(w, r, &body) {
			return
		}
		if !validatePostIDs(w, body.NodeIDs) || !validatePostIDs(w, body.IDs) {
			return
		}
		ids := body.NodeIDs
		if len(ids) == 0 {
			ids = body.IDs
		}
		viewGen, edges, err := s.queryEdgesForIDs(ids, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "graph_edges", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"view_gen": viewGen,
			"edges":    edges,
			"total":    len(edges),
		})
		return
	}

	ids := parseCSVParam(r.URL.Query().Get("node_ids"))
	if len(ids) == 0 {
		ids = parseCSVParam(r.URL.Query().Get("ids"))
	}
	if !validatePostIDs(w, ids) {
		return
	}
	viewGen, edges, err := s.queryEdgesForIDs(ids, len(ids) == 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "graph_edges", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"view_gen": viewGen,
		"edges":    edges,
		"total":    len(edges),
	})
}

func (s *Server) handleLegacyEdges(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeIDs []string `json:"node_ids"`
		IDs     []string `json:"ids"`
	}
	if !decodeLimitedJSON(w, r, &body) {
		return
	}
	if !validatePostIDs(w, body.NodeIDs) || !validatePostIDs(w, body.IDs) {
		return
	}
	ids := body.NodeIDs
	if len(ids) == 0 {
		ids = body.IDs
	}
	_, edges, err := s.queryEdgesForIDs(ids, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "edges", err)
		return
	}
	writeJSON(w, http.StatusOK, edges)
}

func (s *Server) queryEdgesForIDs(reqIDs []string, listAllWhenEmpty bool) (int64, []graphEdgeDTO, error) {
	if s.cfg.Graph == nil {
		return 0, []graphEdgeDTO{}, nil
	}
	viewGen, err := s.cfg.Graph.ActiveViewGen()
	if err != nil {
		return 0, nil, err
	}
	if viewGen <= 0 || (!listAllWhenEmpty && len(reqIDs) == 0) {
		return viewGen, []graphEdgeDTO{}, nil
	}

	syms, err := s.cfg.Graph.ListSymbols(viewGen)
	if err != nil {
		return 0, nil, err
	}
	idByPK := make(map[int64]string, len(syms))
	pkByID := make(map[string]int64, len(syms))
	for _, sym := range syms {
		idByPK[sym.SymPK] = sym.SymbolID
		pkByID[sym.SymbolID] = sym.SymPK
	}

	var rawEdges []model.Edge
	if len(reqIDs) == 0 {
		rawEdges, err = s.cfg.Graph.ListEdges(viewGen)
		if err != nil {
			return 0, nil, err
		}
	} else {
		type edgeKey struct {
			src, dst int64
			kind     model.EdgeKindID
			line     int
		}
		seen := make(map[edgeKey]struct{})
		for _, id := range reqIDs {
			pk, ok := pkByID[id]
			if !ok {
				continue
			}
			out, err := s.cfg.Graph.GetEdgesBySrc(viewGen, pk, nil, true)
			if err != nil {
				return 0, nil, err
			}
			in, err := s.cfg.Graph.GetEdgesByDst(viewGen, pk, nil, true)
			if err != nil {
				return 0, nil, err
			}
			for _, e := range append(out, in...) {
				k := edgeKey{e.SrcPK, e.DstPK, e.KindID, e.Line}
				if _, dup := seen[k]; dup {
					continue
				}
				seen[k] = struct{}{}
				rawEdges = append(rawEdges, e)
			}
		}
	}

	const maxEdges = 50000
	if len(rawEdges) > maxEdges {
		rawEdges = rawEdges[:maxEdges]
	}

	out := make([]graphEdgeDTO, 0, len(rawEdges))
	for _, e := range rawEdges {
		srcID := idByPK[e.SrcPK]
		dstID := idByPK[e.DstPK]
		if srcID == "" || dstID == "" {
			continue
		}
		out = append(out, graphEdgeDTO{
			Src:          srcID,
			Dst:          dstID,
			Type:         e.KindID.String(),
			Line:         e.Line,
			Count:        e.Count,
			Provenance:   e.Provenance.String(),
			IsCrossLayer: e.IsCrossLayer,
		})
	}
	return viewGen, out, nil
}

func (s *Server) handleGraphEdgeCounts(w http.ResponseWriter, r *http.Request) {
	counts := map[string]int{}
	if s.cfg.Graph != nil {
		viewGen, err := s.cfg.Graph.ActiveViewGen()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "edge_counts", err)
			return
		}
		if viewGen > 0 {
			edges, err := s.cfg.Graph.ListEdges(viewGen)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "edge_counts", err)
				return
			}
			for _, e := range edges {
				counts[e.KindID.String()]++
			}
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/v2/") {
		total := 0
		for _, c := range counts {
			total += c
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"counts": counts,
			"total":  total,
		})
		return
	}
	writeJSON(w, http.StatusOK, counts)
}

func (s *Server) handleGraphImpact(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seed := strings.TrimSpace(q.Get("seed"))
	if seed == "" {
		seed = strings.TrimSpace(q.Get("seed_qname"))
	}
	if seed == "" {
		writeClientError(w, http.StatusBadRequest, "missing_seed", "seed or seed_qname is required")
		return
	}
	if len(seed) > 4096 {
		writeClientError(w, http.StatusBadRequest, "invalid_seed", "seed exceeds maximum length")
		return
	}
	depth, _ := strconv.Atoi(q.Get("depth"))
	if depth <= 0 {
		depth = 2
	}
	if depth > 5 {
		depth = 5
	}

	type impactNode struct {
		ID         string `json:"id"`
		Type       string `json:"type,omitempty"`
		Name       string `json:"name,omitempty"`
		QName      string `json:"qname,omitempty"`
		File       string `json:"file,omitempty"`
		Line       int    `json:"line,omitempty"`
		Depth      int    `json:"depth,omitempty"`
		EdgeKind   string `json:"edge_kind,omitempty"`
		Provenance string `json:"provenance,omitempty"`
	}
	buckets := map[string][]impactNode{
		"callers":          {},
		"interface_impact": {},
		"type_users":       {},
		"distributed":      {},
		"concurrent":       {},
		"other_refs":       {},
	}

	if s.cfg.Graph == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"depth":      depth,
			"not_found":  true,
			"seed_qname": seed,
			"impact":     buckets,
			"totals":     map[string]any{"nodes": 0, "edges": 0, "by_group": map[string]int{}},
		})
		return
	}

	querier := graph.NewQuerier(s.cfg.Graph)
	matches, err := querier.LocateExact(r.Context(), seed, 5)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "impact_locate", err)
		return
	}
	if len(matches) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"depth":      depth,
			"not_found":  true,
			"seed_qname": seed,
			"impact":     buckets,
			"totals":     map[string]any{"nodes": 0, "edges": 0, "by_group": map[string]int{}},
		})
		return
	}

	target := matches[0]
	res, err := querier.Impact(r.Context(), target.SymbolID, depth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "impact", err)
		return
	}

	byGroup := map[string]int{}
	impactedDTOs := make([]impactNode, 0, len(res.Impacted))
	for _, imp := range res.Impacted {
		node := impactNode{
			ID:         imp.Symbol.SymbolID,
			Type:       imp.Symbol.Kind,
			Name:       imp.Symbol.Name,
			QName:      imp.Symbol.QualifiedName,
			File:       imp.Symbol.FilePath,
			Line:       imp.Symbol.StartLine,
			Depth:      imp.Depth,
			EdgeKind:   imp.EdgeKind.String(),
			Provenance: imp.Provenance.String(),
		}
		impactedDTOs = append(impactedDTOs, node)
		grp := impactBucketForEdge(imp.EdgeKind)
		buckets[grp] = append(buckets[grp], node)
		byGroup[grp]++
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"depth": depth,
		"seed": map[string]any{
			"id":         target.SymbolID,
			"type":       target.Kind,
			"name":       target.Name,
			"qname":      target.QualifiedName,
			"file_path":  target.FilePath,
			"start_line": target.StartLine,
		},
		"seed_qname":     target.QualifiedName,
		"impact":         buckets,
		"impacted":       impactedDTOs,
		"total_impacted": res.TotalImpacted,
		"d3_count":       res.D3Count,
		"totals": map[string]any{
			"nodes":    res.TotalImpacted,
			"edges":    res.TotalImpacted,
			"by_group": byGroup,
		},
	})
}

func impactBucketForEdge(kind model.EdgeKindID) string {
	switch kind {
	case model.EdgeCalls, model.EdgeInvokes, model.EdgeDispatchesTo:
		return "callers"
	case model.EdgeImplements, model.EdgeExtends, model.EdgeOverrides:
		return "interface_impact"
	case model.EdgeUsesType, model.EdgeInstantiates, model.EdgeReadsField, model.EdgeWritesField:
		return "type_users"
	case model.EdgeListensOn, model.EdgeHandlesMessage, model.EdgeRPCCalls, model.EdgeHTTPCalls, model.EdgeGRPCListensOn, model.EdgeGRPCCalls, model.EdgeServes, model.EdgeRequests, model.EdgeBindsTo:
		return "distributed"
	case model.EdgeSpawns, model.EdgeSendsTo, model.EdgeRecvsFrom, model.EdgeCloses:
		return "concurrent"
	default:
		return "other_refs"
	}
}

func (s *Server) handleGraphFlow(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seed := strings.TrimSpace(q.Get("seed"))
	if seed == "" {
		seed = strings.TrimSpace(q.Get("seed_qname"))
	}
	if seed == "" {
		writeClientError(w, http.StatusBadRequest, "missing_seed", "seed is required")
		return
	}
	dst := strings.TrimSpace(q.Get("dst"))
	depth, _ := strconv.Atoi(q.Get("depth"))
	if depth <= 0 {
		depth = 4
	}
	if depth > maxFlowBFSDepth {
		depth = maxFlowBFSDepth
	}

	if s.cfg.Graph == nil {
		writeJSON(w, http.StatusOK, map[string]any{"seed": seed, "depth": depth, "nodes": []graphNodeDTO{}, "edges": []graphEdgeDTO{}})
		return
	}

	querier := graph.NewQuerier(s.cfg.Graph)
	matches, err := querier.LocateExact(r.Context(), seed, 5)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "flow_locate", err)
		return
	}
	if len(matches) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"seed": seed, "depth": depth, "not_found": true, "nodes": []graphNodeDTO{}, "edges": []graphEdgeDTO{}})
		return
	}
	seedSym := matches[0]

	if dst != "" {
		dstMatches, err := querier.LocateExact(r.Context(), dst, 5)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "flow_locate_dst", err)
			return
		}
		if len(dstMatches) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"seed": seedSym.SymbolID, "dst": dst, "found": false, "depth": depth, "nodes": []graphNodeDTO{}, "edges": []graphEdgeDTO{}})
			return
		}
		flowRes, err := querier.Flow(r.Context(), seedSym.SymbolID, dstMatches[0].SymbolID, depth)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "flow", err)
			return
		}
		nodes := make([]graphNodeDTO, 0, len(flowRes.Symbols))
		idByPK := make(map[int64]string, len(flowRes.Symbols))
		for _, sym := range flowRes.Symbols {
			nodes = append(nodes, symbolToDTO(sym))
			idByPK[sym.SymPK] = sym.SymbolID
		}
		edges := make([]graphEdgeDTO, 0, len(flowRes.Edges))
		for _, e := range flowRes.Edges {
			edges = append(edges, graphEdgeDTO{
				Src:          idByPK[e.SrcPK],
				Dst:          idByPK[e.DstPK],
				Type:         e.KindID.String(),
				Line:         e.Line,
				Provenance:   e.Provenance.String(),
				IsCrossLayer: e.IsCrossLayer,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"seed":  seedSym.SymbolID,
			"dst":   dstMatches[0].SymbolID,
			"found": flowRes.Found,
			"depth": flowRes.Depth,
			"nodes": nodes,
			"edges": edges,
		})
		return
	}

	viewGen, err := s.cfg.Graph.ActiveViewGen()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "flow_view_gen", err)
		return
	}
	nodes, edges, err := s.forwardFlowBFS(r.Context(), viewGen, seedSym, depth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "flow", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"seed":  seedSym.SymbolID,
		"depth": depth,
		"nodes": nodes,
		"edges": edges,
	})
}

func (s *Server) forwardFlowBFS(ctx context.Context, viewGen int64, seed model.Symbol, maxDepth int) ([]graphNodeDTO, []graphEdgeDTO, error) {
	if maxDepth <= 0 {
		maxDepth = 4
	}
	if maxDepth > maxFlowBFSDepth {
		maxDepth = maxFlowBFSDepth
	}
	type qItem struct {
		sym   model.Symbol
		depth int
	}
	visited := map[int64]bool{seed.SymPK: true}
	nodes := []graphNodeDTO{symbolToDTO(seed)}
	var edges []graphEdgeDTO
	queue := []qItem{{sym: seed, depth: 0}}

	for head := 0; head < len(queue) && len(visited) < maxFlowBFSNodes; head++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cur := queue[head]
		if cur.depth >= maxDepth {
			continue
		}
		outEdges, err := s.cfg.Graph.GetEdgesBySrc(viewGen, cur.sym.SymPK, nil, true)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range outEdges {
			if e.DstPK == 0 {
				continue
			}
			dstSym, ok, err := s.cfg.Graph.GetSymbolByPK(e.DstPK)
			if err != nil || !ok {
				continue
			}
			if !visited[dstSym.SymPK] {
				if len(visited) >= maxFlowBFSNodes {
					break
				}
				visited[dstSym.SymPK] = true
				nodes = append(nodes, symbolToDTO(dstSym))
				queue = append(queue, qItem{sym: dstSym, depth: cur.depth + 1})
			}
			edges = append(edges, graphEdgeDTO{
				Src:          cur.sym.SymbolID,
				Dst:          dstSym.SymbolID,
				Type:         e.KindID.String(),
				Line:         e.Line,
				Count:        e.Count,
				Provenance:   e.Provenance.String(),
				IsCrossLayer: e.IsCrossLayer,
			})
		}
	}
	if edges == nil {
		edges = []graphEdgeDTO{}
	}
	return nodes, edges, nil
}

func (s *Server) handleGraphBlob(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Graph == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	if id == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	viewGen, err := s.cfg.Graph.ActiveViewGen()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "blob", err)
		return
	}
	sym, ok, err := s.cfg.Graph.GetSymbolByID(viewGen, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "blob", err)
		return
	}
	if !ok {
		if pk, parseErr := strconv.ParseInt(id, 10, 64); parseErr == nil && pk > 0 {
			sym, ok, err = s.cfg.Graph.GetSymbolByPK(pk)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "blob", err)
				return
			}
		}
	}
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	var text string
	if sym.FileID > 0 && sym.StartLine > 0 {
		endLine := sym.EndLine
		if endLine < sym.StartLine {
			endLine = sym.StartLine
		}
		if loaded, err := s.cfg.Graph.GetFileLines(viewGen, sym.FileID, sym.StartLine, endLine); err == nil {
			text = loaded
		}
	}
	if text == "" && sym.FilePath != "" && sym.StartLine > 0 {
		if fb, fbOK, err := s.cfg.Graph.GetFileBlobByPath(viewGen, sym.FilePath); err == nil && fbOK {
			endLine := sym.EndLine
			if endLine < sym.StartLine {
				endLine = sym.StartLine
			}
			text = sliceBlobLines(string(fb.Content), sym.StartLine, endLine)
		}
	}
	if text == "" {
		if sym.Signature != "" {
			text = sym.Signature
		} else {
			text = sym.DocSummary
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

func sliceBlobLines(content string, startLine, endLine int) string {
	if content == "" || startLine <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if startLine > len(lines) {
		return ""
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	return strings.Join(lines[startLine-1:endLine], "\n")
}

func (s *Server) handleLegacyEmptyList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) handleLegacyEvidence(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"intent": r.URL.Query().Get("intent"),
		"hits":   []any{},
	})
}

func parseCSVParam(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Compile-time check that spi.GraphReader is satisfied where expected.
var _ spi.GraphReader = (spi.GraphReader)(nil)
