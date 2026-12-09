package memory

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

// InsertFileBlobs persists file-level blobs and computes line offsets.
func (s *Store) InsertFileBlobs(blobs []model.FileBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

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
		offsets := computeLineOffsets(b.Content)
		lineCount := b.LineCount
		if lineCount == 0 && len(b.Content) > 0 {
			lineCount = len(offsets)
		}
		contentCopy := make([]byte, len(b.Content))
		copy(contentCopy, b.Content)

		// Enforce UNIQUE (view_gen, file_path) and PRIMARY KEY file_id.
		pkKey := filePathKey{viewGen: b.ViewGen, filePath: b.FilePath}
		if oldID, exists := s.fileBlobsByPath[pkKey]; exists && oldID != fileID {
			delete(s.fileBlobs, fileKey{viewGen: b.ViewGen, fileID: oldID})
		}
		if prev, exists := s.fileBlobs[fileKey{viewGen: b.ViewGen, fileID: fileID}]; exists && prev.FilePath != b.FilePath {
			delete(s.fileBlobsByPath, filePathKey{viewGen: b.ViewGen, filePath: prev.FilePath})
		}

		s.fileBlobs[fileKey{viewGen: b.ViewGen, fileID: fileID}] = model.FileBlob{
			FileID:      fileID,
			ViewGen:     b.ViewGen,
			FilePath:    b.FilePath,
			Language:    b.Language,
			Layer:       layer,
			SHA256:      sha,
			ByteLen:     byteLen,
			LineCount:   lineCount,
			Content:     contentCopy,
			LineOffsets: offsets,
		}
		s.fileBlobsByPath[pkKey] = fileID
	}
	return nil
}

// GetFileBlob fetches a file blob by (viewGen, fileID).
func (s *Store) GetFileBlob(viewGen int64, fileID int64) (model.FileBlob, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	fb, ok := s.fileBlobs[fileKey{viewGen: viewGen, fileID: fileID}]
	if !ok {
		return model.FileBlob{}, false, nil
	}
	return cloneFileBlob(fb), true, nil
}

// GetFileBlobByPath fetches a file blob by (viewGen, filePath).
func (s *Store) GetFileBlobByPath(viewGen int64, filePath string) (model.FileBlob, bool, error) {
	if filePath == "" {
		return model.FileBlob{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	fileID, ok := s.fileBlobsByPath[filePathKey{viewGen: viewGen, filePath: filePath}]
	if !ok {
		return model.FileBlob{}, false, nil
	}
	fb, ok := s.fileBlobs[fileKey{viewGen: viewGen, fileID: fileID}]
	if !ok {
		return model.FileBlob{}, false, nil
	}
	return cloneFileBlob(fb), true, nil
}

// ListFileBlobs returns all file blobs for viewGen ordered by file_id ascending.
func (s *Store) ListFileBlobs(viewGen int64) ([]model.FileBlob, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.FileBlob
	for k, fb := range s.fileBlobs {
		if k.viewGen == viewGen {
			out = append(out, cloneFileBlob(fb))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].FileID < out[j].FileID
	})
	return out, nil
}

// GetFileLines slices lines [startLine, endLine] (1-based inclusive) of fileID.
func (s *Store) GetFileLines(viewGen int64, fileID int64, startLine, endLine int) (string, error) {
	s.mu.RLock()
	fb, ok := s.fileBlobs[fileKey{viewGen: viewGen, fileID: fileID}]
	s.mu.RUnlock()
	if !ok {
		return "", sql.ErrNoRows
	}
	return sliceLines(fb.Content, fb.LineOffsets, startLine, endLine), nil
}

// InsertFileDeps inserts file-level dependency edges.
func (s *Store) InsertFileDeps(deps []model.FileDep) error {
	if len(deps) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, d := range deps {
		kind := d.DepKind
		if kind == "" {
			kind = "import"
		}
		d.DepKind = kind
		s.fileDeps[fileDepKey{viewGen: d.ViewGen, srcFileID: d.SrcFileID, depFileID: d.DepFileID}] = d
	}
	return nil
}

// GetFileDeps returns direct forward dependencies of srcFileID.
func (s *Store) GetFileDeps(viewGen int64, srcFileID int64) ([]model.FileDep, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.FileDep
	for k, d := range s.fileDeps {
		if k.viewGen == viewGen && k.srcFileID == srcFileID {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].DepFileID < out[j].DepFileID
	})
	return out, nil
}

// GetReverseFileDeps returns files directly depending on depFileID.
func (s *Store) GetReverseFileDeps(viewGen int64, depFileID int64) ([]model.FileDep, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.FileDep
	for k, d := range s.fileDeps {
		if k.viewGen == viewGen && k.depFileID == depFileID {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SrcFileID < out[j].SrcFileID
	})
	return out, nil
}

// InsertFileTrigrams persists inverted trigram posting lists.
func (s *Store) InsertFileTrigrams(rows []spi.FileTrigram) error {
	if len(rows) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range rows {
		cp := make([]byte, len(r.PostingRoaring))
		copy(cp, r.PostingRoaring)
		s.fileTrigrams[trigramKey{viewGen: r.ViewGen, layer: r.Layer, trigram: r.Trigram}] = cp
	}
	return nil
}

// GetTrigramPostings fetches and decodes sorted document IDs for a trigram.
func (s *Store) GetTrigramPostings(viewGen int64, layer int, tri [3]byte) ([]uint32, error) {
	s.mu.RLock()
	encoded, ok := s.fileTrigrams[trigramKey{viewGen: viewGen, layer: layer, trigram: tri}]
	s.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	ids, err := trigram.DecodePostings(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode trigram postings %q: %w", string(tri[:]), err)
	}
	return ids, nil
}

// InsertSymbols bulk-inserts declaration-only symbols.
func (s *Store) InsertSymbols(syms []model.Symbol) error {
	if len(syms) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, sym := range syms {
		pk := sym.SymPK
		if pk == 0 {
			pk = identity.SymPK(sym.SymbolID)
		}
		sym.SymPK = pk
		if sym.SimpleName == "" {
			sym.SimpleName = identity.SimpleName(sym.QualifiedName)
			if sym.SimpleName == "" {
				sym.SimpleName = sym.Name
			}
		}
		if sym.Layer == "" {
			sym.Layer = model.LayerProduction
		}
		if sym.Provenance == 0 {
			sym.Provenance = model.TierCompilerVerified
		}
		if sym.ConfigMask == 0 {
			sym.ConfigMask = 1
		}
		if sym.SearchTokens == "" {
			sym.SearchTokens = dedupJoinedTokens(bm25.Tokenize(sym.Name + " " + sym.QualifiedName))
		}

		// Enforce UNIQUE (view_gen, symbol_id) and PRIMARY KEY sym_pk.
		idKey := symIDKey{viewGen: sym.ViewGen, symbolID: sym.SymbolID}
		if oldPK, exists := s.symbolPKByID[idKey]; exists && oldPK != pk {
			delete(s.symbols, oldPK)
		}
		if prev, exists := s.symbols[pk]; exists && (prev.ViewGen != sym.ViewGen || prev.SymbolID != sym.SymbolID) {
			delete(s.symbolPKByID, symIDKey{viewGen: prev.ViewGen, symbolID: prev.SymbolID})
		}
		s.symbols[pk] = sym
		s.symbolPKByID[idKey] = pk
	}
	return nil
}

func (s *Store) hydrateSymbol(sym model.Symbol) model.Symbol {
	if sym.FileID != 0 {
		if fb, ok := s.fileBlobs[fileKey{viewGen: sym.ViewGen, fileID: sym.FileID}]; ok {
			sym.FilePath = fb.FilePath
		}
	}
	return sym
}

// GetSymbolByID fetches a single symbol by (viewGen, symbolID).
func (s *Store) GetSymbolByID(viewGen int64, symbolID string) (model.Symbol, bool, error) {
	if symbolID == "" {
		return model.Symbol{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	pk, ok := s.symbolPKByID[symIDKey{viewGen: viewGen, symbolID: symbolID}]
	if !ok {
		return model.Symbol{}, false, nil
	}
	sym, ok := s.symbols[pk]
	if !ok {
		return model.Symbol{}, false, nil
	}
	return s.hydrateSymbol(sym), true, nil
}

// GetSymbolByPK fetches a single symbol by its surrogate PK.
func (s *Store) GetSymbolByPK(symPK int64) (model.Symbol, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sym, ok := s.symbols[symPK]
	if !ok {
		return model.Symbol{}, false, nil
	}
	return s.hydrateSymbol(sym), true, nil
}

// ListSymbols returns all symbols in viewGen ordered by sym_pk ascending.
func (s *Store) ListSymbols(viewGen int64) ([]model.Symbol, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Symbol
	for _, sym := range s.symbols {
		if sym.ViewGen == viewGen {
			out = append(out, s.hydrateSymbol(sym))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SymPK < out[j].SymPK
	})
	return out, nil
}

// FindSymbolsBySimpleName finds symbols matching simpleName in viewGen.
func (s *Store) FindSymbolsBySimpleName(viewGen int64, simpleName string, layer model.Layer, ignoreCase bool, limit int) ([]model.Symbol, error) {
	if simpleName == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Symbol
	for _, sym := range s.symbols {
		if sym.ViewGen != viewGen {
			continue
		}
		if layer != "" && sym.Layer != layer {
			continue
		}
		if ignoreCase {
			if !strings.EqualFold(sym.SimpleName, simpleName) {
				continue
			}
		} else if sym.SimpleName != simpleName {
			continue
		}
		out = append(out, s.hydrateSymbol(sym))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Authority != out[j].Authority {
			return out[i].Authority > out[j].Authority
		}
		return out[i].SymPK < out[j].SymPK
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// FindSymbolsByQName finds symbols matching qualified_name in viewGen.
func (s *Store) FindSymbolsByQName(viewGen int64, qname string, limit int) ([]model.Symbol, error) {
	if qname == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Symbol
	for _, sym := range s.symbols {
		if sym.ViewGen == viewGen && sym.QualifiedName == qname {
			out = append(out, s.hydrateSymbol(sym))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SymPK < out[j].SymPK
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type symbolFTSIndex struct {
	scorer  *bm25.Okapi
	allTerm map[string]struct{}
	byPK    map[int64]model.Symbol
}

// RebuildSymbolFTS builds the in-memory BM25 index for declaration-only symbols in viewGen.
func (s *Store) RebuildSymbolFTS(viewGen int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	docs := make([]bm25.Document, 0)
	allTerm := make(map[string]struct{})
	byPK := make(map[int64]model.Symbol)

	for _, sym := range s.symbols {
		if sym.ViewGen != viewGen {
			continue
		}
		hyd := s.hydrateSymbol(sym)
		byPK[sym.SymPK] = hyd
		tokens := tokenizeSymbolForFTS(hyd)
		for _, tok := range tokens {
			allTerm[tok] = struct{}{}
		}
		docs = append(docs, bm25.Document{
			ID:     fmt.Sprintf("%d", sym.SymPK),
			Tokens: tokens,
		})
	}
	scorer := bm25.NewOkapi()
	scorer.Index(docs)
	s.symbolFTS[viewGen] = &symbolFTSIndex{
		scorer:  scorer,
		allTerm: allTerm,
		byPK:    byPK,
	}
	return nil
}

// SearchSymbolFTS runs a full-text search against the indexed symbols of viewGen.
func (s *Store) SearchSymbolFTS(viewGen int64, query string, layer model.Layer, limit int) ([]spi.SymbolSearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}

	s.mu.RLock()
	idx := s.symbolFTS[viewGen]
	if idx == nil {
		s.mu.RUnlock()
		return nil, nil
	}
	// Expand query tokens (prefix-aware to match FTS5 sanitizeFTSQuery behavior).
	qTokens := expandSymbolQueryTokens(query, idx.allTerm)
	if len(qTokens) == 0 {
		s.mu.RUnlock()
		return nil, nil
	}

	var hits []spi.SymbolSearchHit
	for pk, sym := range idx.byPK {
		if layer != "" && sym.Layer != layer {
			continue
		}
		score := idx.scorer.Score(qTokens, fmt.Sprintf("%d", pk))
		if score > 0 {
			hits = append(hits, spi.SymbolSearchHit{
				Symbol:   sym,
				RawScore: score,
			})
		}
	}
	s.mu.RUnlock()

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].RawScore != hits[j].RawScore {
			return hits[i].RawScore > hits[j].RawScore
		}
		return hits[i].Symbol.SymPK < hits[j].Symbol.SymPK
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	normalizeSymbolHits(hits)
	return hits, nil
}

func tokenizeSymbolForFTS(sym model.Symbol) []string {
	raw := sym.Name + " " + sym.QualifiedName + " " + sym.Signature + " " + sym.DocSummary + " " + sym.SearchTokens
	tokens := bm25.Tokenize(raw)
	tokens = append(tokens, strings.Fields(strings.ToLower(sym.SearchTokens))...)
	return tokens
}

func expandSymbolQueryTokens(query string, corpusTerms map[string]struct{}) []string {
	cleaned := strings.ReplaceAll(query, "*", "")
	base := bm25.Tokenize(cleaned)
	if len(base) == 0 {
		for _, f := range strings.Fields(strings.ToLower(cleaned)) {
			if len(f) >= 2 {
				base = append(base, f)
			}
		}
	}
	if len(base) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(base)*2)
	out := make([]string, 0, len(base)*2)
	for _, qt := range base {
		if qt == "and" || qt == "or" || qt == "not" || qt == "near" {
			continue
		}
		if _, ok := corpusTerms[qt]; ok {
			if _, dup := seen[qt]; !dup {
				seen[qt] = struct{}{}
				out = append(out, qt)
			}
		}
		if len(qt) >= 2 {
			for term := range corpusTerms {
				if strings.HasPrefix(term, qt) {
					if _, dup := seen[term]; !dup {
						seen[term] = struct{}{}
						out = append(out, term)
					}
				}
			}
		}
	}
	return out
}

func normalizeSymbolHits(hits []spi.SymbolSearchHit) {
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

// InsertEdges bulk-inserts typed symbol edges.
func (s *Store) InsertEdges(edges []model.Edge) error {
	if len(edges) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, e := range edges {
		if e.Count <= 0 {
			e.Count = 1
		}
		if e.Provenance == 0 {
			e.Provenance = model.TierCompilerVerified
		}
		if e.ConfigMask == 0 {
			e.ConfigMask = 1
		}
		k := edgeKey{
			viewGen:      e.ViewGen,
			srcPK:        e.SrcPK,
			dstPK:        e.DstPK,
			kindID:       e.KindID,
			line:         e.Line,
			dispatchKind: e.DispatchKind,
		}
		s.edges[k] = e
	}
	return nil
}

// GetEdgesBySrc fetches outgoing edges from srcPK.
func (s *Store) GetEdgesBySrc(viewGen int64, srcPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesByEndpoint(true, viewGen, srcPK, kinds, includeCrossLayer), nil
}

// GetEdgesByDst fetches incoming edges to dstPK.
func (s *Store) GetEdgesByDst(viewGen int64, dstPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	return s.getEdgesByEndpoint(false, viewGen, dstPK, kinds, includeCrossLayer), nil
}

func (s *Store) getEdgesByEndpoint(bySrc bool, viewGen int64, pk int64, kinds []model.EdgeKindID, includeCrossLayer bool) []model.Edge {
	kindSet := make(map[model.EdgeKindID]struct{}, len(kinds))
	for _, k := range kinds {
		kindSet[k] = struct{}{}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Edge
	for _, e := range s.edges {
		if e.ViewGen != viewGen {
			continue
		}
		if !includeCrossLayer && e.IsCrossLayer {
			continue
		}
		if bySrc && e.SrcPK != pk {
			continue
		}
		if !bySrc && e.DstPK != pk {
			continue
		}
		if len(kindSet) > 0 {
			if _, ok := kindSet[e.KindID]; !ok {
				continue
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].KindID != out[j].KindID {
			return out[i].KindID < out[j].KindID
		}
		return out[i].Line < out[j].Line
	})
	return out
}

// ListEdges returns all edges in viewGen ordered deterministically.
func (s *Store) ListEdges(viewGen int64) ([]model.Edge, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.Edge
	for _, e := range s.edges {
		if e.ViewGen == viewGen {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrcPK != out[j].SrcPK {
			return out[i].SrcPK < out[j].SrcPK
		}
		if out[i].KindID != out[j].KindID {
			return out[i].KindID < out[j].KindID
		}
		if out[i].DstPK != out[j].DstPK {
			return out[i].DstPK < out[j].DstPK
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].DispatchKind < out[j].DispatchKind
	})
	return out, nil
}

// GetCallers returns incoming call/invoke/dispatch edges and their caller symbols.
func (s *Store) GetCallers(viewGen int64, dstPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	return s.getCallNeighbors(true, viewGen, dstPK, includeCrossLayer, limit), nil
}

// GetCallees returns outgoing call/invoke/dispatch edges and their callee symbols.
func (s *Store) GetCallees(viewGen int64, srcPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	return s.getCallNeighbors(false, viewGen, srcPK, includeCrossLayer, limit), nil
}

func (s *Store) getCallNeighbors(reverse bool, viewGen int64, pk int64, includeCrossLayer bool, limit int) []spi.SymbolEdge {
	if limit <= 0 {
		limit = 200
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.SymbolEdge
	for _, e := range s.edges {
		if e.ViewGen != viewGen {
			continue
		}
		if !includeCrossLayer && e.IsCrossLayer {
			continue
		}
		if e.KindID != model.EdgeCalls && e.KindID != model.EdgeInvokes && e.KindID != model.EdgeDispatchesTo {
			continue
		}
		var neighborPK int64
		if reverse {
			if e.DstPK != pk {
				continue
			}
			neighborPK = e.SrcPK
		} else {
			if e.SrcPK != pk {
				continue
			}
			neighborPK = e.DstPK
		}
		sym, ok := s.symbols[neighborPK]
		if !ok {
			continue
		}
		out = append(out, spi.SymbolEdge{
			Symbol: s.hydrateSymbol(sym),
			Edge:   e,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Edge.Provenance != out[j].Edge.Provenance {
			return out[i].Edge.Provenance > out[j].Edge.Provenance
		}
		if out[i].Edge.Line != out[j].Edge.Line {
			return out[i].Edge.Line < out[j].Edge.Line
		}
		return out[i].Symbol.SymPK < out[j].Symbol.SymPK
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// InsertStmtFacts bulk-inserts statement/control-flow facts.
func (s *Store) InsertStmtFacts(facts []model.StmtFact) error {
	if len(facts) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, f := range facts {
		s.stmtFacts[stmtFactKey{ownerPK: f.OwnerPK, stmtOrd: f.StmtOrd}] = f
	}
	return nil
}

// GetStmtFacts returns statement facts for ownerPK in source order.
func (s *Store) GetStmtFacts(ownerPK int64) ([]model.StmtFact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.StmtFact
	for k, f := range s.stmtFacts {
		if k.ownerPK == ownerPK {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StmtOrd < out[j].StmtOrd
	})
	return out, nil
}

// InsertUnresolvedRefs bulk-inserts unresolved reference audit rows.
func (s *Store) InsertUnresolvedRefs(refs []model.UnresolvedRef) error {
	if len(refs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range refs {
		s.unresolvedRefs[unresolvedKey{
			viewGen:       r.ViewGen,
			srcPK:         r.SrcPK,
			line:          r.Line,
			writtenTarget: r.WrittenTarget,
		}] = r
	}
	return nil
}

// GetUnresolvedRefs returns unresolved reference audit rows for viewGen (optionally filtered by srcPK).
func (s *Store) GetUnresolvedRefs(viewGen int64, srcPK int64) ([]model.UnresolvedRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.UnresolvedRef
	for _, r := range s.unresolvedRefs {
		if r.ViewGen != viewGen {
			continue
		}
		if srcPK != 0 && r.SrcPK != srcPK {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrcPK != out[j].SrcPK {
			return out[i].SrcPK < out[j].SrcPK
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].WrittenTarget < out[j].WrittenTarget
	})
	return out, nil
}

// InsertReachEntries bulk-inserts precomputed reverse reachability and ALT landmarks.
func (s *Store) InsertReachEntries(entries []model.ReachEntry) error {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, e := range entries {
		s.reachEntries[reachKey{viewGen: e.ViewGen, targetPK: e.TargetPK}] = cloneReachEntry(e)
	}
	return nil
}

// GetReach fetches precomputed reverse reachability for targetPK.
func (s *Store) GetReach(viewGen int64, targetPK int64) (model.ReachEntry, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	e, ok := s.reachEntries[reachKey{viewGen: viewGen, targetPK: targetPK}]
	if !ok {
		return model.ReachEntry{}, false, nil
	}
	return cloneReachEntry(e), true, nil
}

// InsertChangeRequests persists normalized change_requests.
func (s *Store) InsertChangeRequests(crs []model.ChangeRequest) error {
	if len(crs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, cr := range crs {
		cp := cr
		if cr.PRNumber != nil {
			n := *cr.PRNumber
			cp.PRNumber = &n
		}
		if len(cr.ParentCRIDs) > 0 {
			cp.ParentCRIDs = append([]string(nil), cr.ParentCRIDs...)
		}
		s.changeRequests[cr.CRID] = cp
	}
	return nil
}

// InsertSymbolChanges persists symbol-to-change_request links.
func (s *Store) InsertSymbolChanges(changes []model.SymbolChange) error {
	if len(changes) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, ch := range changes {
		if ch.ChangeKind == "" {
			ch.ChangeKind = "modified"
		}
		s.symbolChanges[symChangeKey{symbolID: ch.SymbolID, crID: ch.CRID}] = ch
	}
	return nil
}

// ListChangeRequestIDs returns the set of all stored change_request IDs.
func (s *Store) ListChangeRequestIDs() (map[string]struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]struct{}, len(s.changeRequests))
	for id := range s.changeRequests {
		if id != "" {
			out[id] = struct{}{}
		}
	}
	return out, nil
}

// GetSymbolChanges returns change_requests touching symbolID ordered newest first,
// optionally filtered strictly before beforeUnix (when beforeUnix > 0).
func (s *Store) GetSymbolChanges(symbolID string, beforeUnix int64, limit int) ([]spi.SymbolChangeWithCR, error) {
	if symbolID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.SymbolChangeWithCR
	for _, sc := range s.symbolChanges {
		if sc.SymbolID != symbolID {
			continue
		}
		cr, ok := s.changeRequests[sc.CRID]
		if !ok {
			continue
		}
		if beforeUnix > 0 && cr.CommittedAt >= beforeUnix {
			continue
		}
		out = append(out, spi.SymbolChangeWithCR{
			Change:  sc,
			Request: cr,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Request.CommittedAt != out[j].Request.CommittedAt {
			return out[i].Request.CommittedAt > out[j].Request.CommittedAt
		}
		return out[i].Request.CRID < out[j].Request.CRID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// InsertSafetyFindings persists static safety, liveness, logic, and security findings.
func (s *Store) InsertSafetyFindings(findings []model.SafetyFinding) error {
	if len(findings) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, f := range findings {
		if f.Provenance == 0 {
			f.Provenance = model.TierStaticFlow
		}
		if f.FindingID == 0 {
			s.nextFindingID++
			f.FindingID = s.nextFindingID
		} else if f.FindingID > s.nextFindingID {
			s.nextFindingID = f.FindingID
		}
		s.safetyFindings[f.FindingID] = f
	}
	return nil
}

// GetSafetyFindings returns findings for (viewGen, symPK).
func (s *Store) GetSafetyFindings(viewGen int64, symPK int64) ([]model.SafetyFinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.SafetyFinding
	for _, f := range s.safetyFindings {
		if f.ViewGen == viewGen && f.SymPK == symPK {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return out[i].Severity < out[j].Severity
		}
		if out[i].FileLine != out[j].FileLine {
			return out[i].FileLine < out[j].FileLine
		}
		return out[i].FindingID < out[j].FindingID
	})
	return out, nil
}

func cloneFileBlob(fb model.FileBlob) model.FileBlob {
	cp := fb
	if fb.Content != nil {
		cp.Content = make([]byte, len(fb.Content))
		copy(cp.Content, fb.Content)
	}
	if fb.LineOffsets != nil {
		cp.LineOffsets = make([]uint32, len(fb.LineOffsets))
		copy(cp.LineOffsets, fb.LineOffsets)
	}
	return cp
}

func cloneReachEntry(e model.ReachEntry) model.ReachEntry {
	cp := e
	if e.D1PKs != nil {
		cp.D1PKs = append([]int64(nil), e.D1PKs...)
	}
	if e.D2PKs != nil {
		cp.D2PKs = append([]int64(nil), e.D2PKs...)
	}
	if e.LandmarkFwd != nil {
		cp.LandmarkFwd = append([]uint16(nil), e.LandmarkFwd...)
	}
	if e.LandmarkRev != nil {
		cp.LandmarkRev = append([]uint16(nil), e.LandmarkRev...)
	}
	return cp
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
	startOff := int(offsets[startLine-1])
	endOff := len(content)
	if endLine < len(offsets) {
		endOff = int(offsets[endLine])
	}
	if startOff < 0 {
		startOff = 0
	}
	if endOff > len(content) {
		endOff = len(content)
	}
	if startOff >= endOff {
		return ""
	}
	slice := content[startOff:endOff]
	slice = bytes.TrimSuffix(slice, []byte{'\n'})
	slice = bytes.TrimSuffix(slice, []byte{'\r'})
	return string(slice)
}

func dedupJoinedTokens(tokens []string) string {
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
