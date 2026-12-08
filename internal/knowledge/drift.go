package knowledge

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

// DriftReport summarizes zombie link/chunk purging and drift-suspect marking
// performed by SyncDriftAndZombies.
type DriftReport struct {
	ViewGen               int64
	PurgedLinksAndZombies int64
	SymbolsChecked        int
	ChunksMarkedSuspect   int64
}

// SyncDriftAndZombies removes dangling chunk_symbol_links and zombie code
// vector_chunks for viewGen, recomputes symbol body SHA-256 hashes for any
// symbols in changedFiles, marks stale linked rationale/PR/ADR chunks as
// drift_status='suspect_drift', and invalidates the bridge's in-memory slab.
func SyncDriftAndZombies(store *sqlite.Store, bridge *vector.Bridge, viewGen int64, changedFiles map[string][]byte) (DriftReport, error) {
	var rep DriftReport
	if store == nil {
		return rep, errors.New("knowledge.SyncDriftAndZombies: nil sqlite store")
	}
	if viewGen <= 0 {
		active, err := store.ActiveViewGen()
		if err != nil {
			return rep, fmt.Errorf("resolve active view_gen: %w", err)
		}
		viewGen = active
	}
	if viewGen <= 0 {
		return rep, errors.New("knowledge.SyncDriftAndZombies: no active view_gen")
	}
	rep.ViewGen = viewGen

	purged, err := store.PurgeDanglingChunkSymbolLinks(viewGen)
	if err != nil {
		return rep, fmt.Errorf("purge dangling chunk_symbol_links: %w", err)
	}
	rep.PurgedLinksAndZombies = purged

	if len(changedFiles) > 0 {
		paths := make([]string, 0, len(changedFiles))
		normMap := make(map[string][]byte, len(changedFiles))
		for p, content := range changedFiles {
			norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(p), "./"))
			if norm == "" {
				continue
			}
			if _, exists := normMap[norm]; !exists {
				paths = append(paths, norm)
			}
			normMap[norm] = content
		}
		sort.Strings(paths)

		for _, relPath := range paths {
			content := normMap[relPath]
			if len(content) == 0 {
				continue
			}
			syms, err := loadSymbolsByFilePath(store, viewGen, relPath)
			if err != nil {
				return rep, err
			}
			if len(syms) == 0 {
				continue
			}
			offsets := sqlite.ComputeLineOffsets(content)
			for _, sym := range syms {
				if sym.SymbolID == "" || sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
					continue
				}
				newHash := SymbolBodyHash(content, offsets, sym)
				if newHash == "" {
					continue
				}
				rep.SymbolsChecked++
				marked, err := store.MarkDriftSuspectBySymbol(sym.SymbolID, newHash)
				if err != nil {
					return rep, err
				}
				rep.ChunksMarkedSuspect += marked
			}
		}
	}

	if bridge != nil {
		bridge.InvalidateSlab()
	}
	return rep, nil
}

func loadSymbolsByFilePath(store *sqlite.Store, viewGen int64, filePath string) ([]model.Symbol, error) {
	rows, err := store.DB().Query(`SELECT
		s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
		s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')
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
	return scanSymbolRows(rows)
}

func scanSymbolRows(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]model.Symbol, error) {
	var out []model.Symbol
	for rows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reachable int
		if err := rows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reachable, &sym.AttrsJSON,
		); err != nil {
			return nil, fmt.Errorf("scan symbol: %w", err)
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		out = append(out, sym)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate symbols: %w", err)
	}
	return out, nil
}
