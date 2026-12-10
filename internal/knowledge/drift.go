package knowledge

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

const driftDetectorActor = "system:drift_detector"

// DriftReport summarizes zombie link/chunk purging and drift-suspect/orphan
// marking performed by SyncDriftAndZombies.
type DriftReport struct {
	ViewGen               int64
	PurgedLinksAndZombies int64
	SymbolsChecked        int
	ChunksMarkedSuspect   int64
	ChunksMarkedOrphaned  int64
}

type orphanDecisionCandidate struct {
	decisionID    string
	contentSHA256 string
	deletedSyms   []string
}

// SyncDriftAndZombies marks non-code chunks anchored to deleted symbols as
// drift_status='orphaned_drift' (and logs hash-chained audit entries for
// decisions), removes dangling chunk_symbol_links and zombie code vector_chunks
// for viewGen, recomputes symbol body SHA-256 hashes for any symbols in
// changedFiles, marks stale linked rationale/PR/ADR chunks as
// drift_status='suspect_drift', rebuilds FTS5 when zombies were purged, and
// invalidates the bridge's in-memory slab.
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

	// 1. Before purging dangling links, mark non-code chunks anchored to deleted
	// symbols as orphaned_drift (preserving human_verified decisions) and record
	// hash-chained audit events in decision_audit_log.
	danglingSyms, err := findDanglingLinkedSymbolIDs(store, viewGen)
	if err != nil {
		return rep, err
	}
	if len(danglingSyms) > 0 {
		orphanCandidates, err := collectOrphanDecisionCandidates(store, danglingSyms)
		if err != nil {
			return rep, err
		}
		for _, symID := range danglingSyms {
			marked, err := store.MarkDriftOrphanedBySymbol(symID)
			if err != nil {
				return rep, err
			}
			rep.ChunksMarkedOrphaned += marked
		}
		if len(orphanCandidates) > 0 && rep.ChunksMarkedOrphaned > 0 {
			if err := recordOrphanedDriftAuditEntries(store, orphanCandidates); err != nil {
				return rep, err
			}
		}
	}

	purged, err := store.PurgeDanglingChunkSymbolLinks(viewGen)
	if err != nil {
		return rep, fmt.Errorf("purge dangling chunk_symbol_links: %w", err)
	}
	rep.PurgedLinksAndZombies = purged
	if purged > 0 {
		if err := store.RebuildVectorChunksFTS(); err != nil {
			return rep, fmt.Errorf("rebuild vector_chunks_fts after purge: %w", err)
		}
	}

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

func findDanglingLinkedSymbolIDs(store *sqlite.Store, viewGen int64) ([]string, error) {
	rows, err := store.DB().Query(`SELECT DISTINCT csl.symbol_id
		FROM chunk_symbol_links csl
		WHERE NOT EXISTS (
			SELECT 1 FROM symbols s
			WHERE s.view_gen = ? AND s.symbol_id = csl.symbol_id
		)
		ORDER BY csl.symbol_id ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("find dangling linked symbol_ids (view_gen=%d): %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var symID string
		if err := rows.Scan(&symID); err != nil {
			return nil, fmt.Errorf("scan dangling symbol_id: %w", err)
		}
		if symID != "" {
			out = append(out, symID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dangling symbol_ids: %w", err)
	}
	return out, nil
}

func collectOrphanDecisionCandidates(store *sqlite.Store, danglingSyms []string) ([]orphanDecisionCandidate, error) {
	byDecision := make(map[string]*orphanDecisionCandidate)
	for _, symID := range danglingSyms {
		rows, err := store.DB().Query(`SELECT pd.decision_id, pd.content_sha256
			FROM vector_chunks vc
			INNER JOIN pending_decisions pd ON ('decision:' || pd.decision_id) = vc.chunk_id
			WHERE vc.chunk_id LIKE 'decision:%'
			  AND vc.source_kind <> 'code'
			  AND (vc.superseded_by IS NULL OR vc.superseded_by = '')
			  AND vc.valid_until IS NULL
			  AND vc.drift_status NOT IN ('superseded', 'quarantined_untrusted', 'orphaned_drift')
			  AND vc.author_type <> 'quarantined_untrusted'
			  AND vc.chunk_id IN (SELECT chunk_id FROM chunk_symbol_links WHERE symbol_id = ?)
			ORDER BY pd.decision_id ASC`, symID)
		if err != nil {
			return nil, fmt.Errorf("query orphaned decisions for symbol %q: %w", symID, err)
		}
		for rows.Next() {
			var decID, contentSHA string
			if err := rows.Scan(&decID, &contentSHA); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan orphaned decision candidate: %w", err)
			}
			cand, exists := byDecision[decID]
			if !exists {
				cand = &orphanDecisionCandidate{
					decisionID:    decID,
					contentSHA256: contentSHA,
				}
				byDecision[decID] = cand
			}
			cand.deletedSyms = appendUniqueString(cand.deletedSyms, symID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate orphaned decision candidates: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close orphaned decision candidates: %w", err)
		}
	}

	if len(byDecision) == 0 {
		return nil, nil
	}
	out := make([]orphanDecisionCandidate, 0, len(byDecision))
	for _, cand := range byDecision {
		sort.Strings(cand.deletedSyms)
		out = append(out, *cand)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].decisionID < out[j].decisionID
	})
	return out, nil
}

func recordOrphanedDriftAuditEntries(store *sqlite.Store, candidates []orphanDecisionCandidate) error {
	if len(candidates) == 0 {
		return nil
	}
	tx, err := store.DB().Begin()
	if err != nil {
		return fmt.Errorf("begin orphaned_drift audit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Unix()
	for _, cand := range candidates {
		reason := "linked symbol(s) deleted: " + strings.Join(cand.deletedSyms, ", ")
		if err := insertHashedAuditLog(tx, cand.decisionID, "orphaned_drift", driftDetectorActor, reason, cand.contentSHA256, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit orphaned_drift audit entries: %w", err)
	}
	return nil
}
