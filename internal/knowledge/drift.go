package knowledge

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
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
	return store.ListSymbolsByFilePath(viewGen, filePath)
}

func findDanglingLinkedSymbolIDs(store *sqlite.Store, viewGen int64) ([]string, error) {
	return store.ListDanglingLinkedSymbolIDs(viewGen)
}

func collectOrphanDecisionCandidates(store *sqlite.Store, danglingSyms []string) ([]orphanDecisionCandidate, error) {
	byDecision := make(map[string]*orphanDecisionCandidate)
	for _, symID := range danglingSyms {
		linked, err := store.GetLinkedChunksForSymbol(symID, nil, 10000)
		if err != nil {
			return nil, fmt.Errorf("query orphaned decisions for symbol %q: %w", symID, err)
		}
		for _, lc := range linked {
			ch := lc.Chunk
			if !strings.HasPrefix(ch.ChunkID, "decision:") || ch.SourceKind == "code" {
				continue
			}
			if ch.SupersededBy != "" || ch.ValidUntil != nil {
				continue
			}
			if ch.AuthorType == "quarantined_untrusted" ||
				ch.DriftStatus == "superseded" ||
				ch.DriftStatus == "quarantined_untrusted" ||
				ch.DriftStatus == "orphaned_drift" {
				continue
			}
			decID := strings.TrimPrefix(ch.ChunkID, "decision:")
			prop, found, err := store.GetPendingDecision(decID)
			if err != nil {
				return nil, fmt.Errorf("get pending_decision %q: %w", decID, err)
			}
			if !found {
				continue
			}
			cand, exists := byDecision[decID]
			if !exists {
				cand = &orphanDecisionCandidate{
					decisionID:    decID,
					contentSHA256: prop.ContentSHA256,
				}
				byDecision[decID] = cand
			}
			cand.deletedSyms = appendUniqueString(cand.deletedSyms, symID)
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
	now := time.Now().UTC().Unix()
	ctx := context.Background()
	for _, cand := range candidates {
		reason := "linked symbol(s) deleted: " + strings.Join(cand.deletedSyms, ", ")
		if err := store.AppendAuditEvent(ctx, spi.GovernanceAuditEntry{
			DecisionID:    cand.decisionID,
			Action:        "orphaned_drift",
			Actor:         driftDetectorActor,
			Reason:        reason,
			ContentSHA256: cand.contentSHA256,
			CreatedAt:     now,
		}); err != nil {
			return fmt.Errorf("append orphaned_drift audit entry %q: %w", cand.decisionID, err)
		}
	}
	return nil
}
