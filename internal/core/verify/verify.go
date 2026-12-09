// Package verify implements language-independent compiler truth verification
// (VerifyGeneration) and incremental-vs-cold canonical graph equivalence
// checking (CompareCold) over SQLite v2 snapshots.
package verify

import (
	"context"
	"fmt"
	"sort"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

// VerifyReport summarizes declaration completeness and static call resolution
// accuracy of a SQLite v2 generation compared against a LanguageVerifier.
type VerifyReport struct {
	ViewGen            int64
	Language           string
	DeclsTruth         int
	DeclsMatched       int
	MissingDecls       []string
	StaticCallsTruth   int
	StaticCallsMatched int
	MissingCalls       []string
	CallRecall         float64
	Misresolved        int
	MisresolvedCalls   []string
}

// ColdDiff summarizes canonical differences between an incremental generation
// and a fresh cold-built generation, independent of ephemeral view_gen or sym_pk.
type ColdDiff struct {
	MissingSymbols []string
	ExtraSymbols   []string
	MissingEdges   []string
	ExtraEdges     []string
	TotalDiff      int
}

// VerifyGeneration runs verifier.ComputeTruth(ctx, scope) and compares the
// resulting declarations and static/interface calls against store at viewGen.
func VerifyGeneration(
	ctx context.Context,
	store *sqlite.Store,
	viewGen int64,
	scope spi.BuildScope,
	verifier spi.LanguageVerifier,
) (VerifyReport, error) {
	rep := VerifyReport{
		ViewGen: viewGen,
	}
	if store == nil || verifier == nil {
		return rep, fmt.Errorf("verify: store and verifier must be non-nil")
	}
	rep.Language = verifier.Language()

	seq, err := verifier.ComputeTruth(ctx, scope)
	if err != nil {
		return rep, fmt.Errorf("verify: compute truth: %w", err)
	}

	snap, err := loadCanonicalSnapshot(store, viewGen)
	if err != nil {
		return rep, err
	}

	symIDSet := make(map[string]bool, len(snap.symIDs))
	for id := range snap.symIDs {
		symIDSet[id] = true
	}

	edgeNoLine := make(map[string]bool, len(snap.rawEdges))
	callAtLine := make(map[string]map[string]bool)
	for _, re := range snap.rawEdges {
		edgeNoLine[fmt.Sprintf("%s|%d|%s", re.srcID, re.kindID, re.dstID)] = true
		if re.kindID == model.EdgeCalls || re.kindID == model.EdgeInvokes {
			lk := fmt.Sprintf("%s|%d", re.srcID, re.line)
			if callAtLine[lk] == nil {
				callAtLine[lk] = make(map[string]bool)
			}
			callAtLine[lk][re.dstID] = true
		}
	}

	for fact := range seq {
		switch fact.Kind {
		case spi.TruthFactDecl:
			rep.DeclsTruth++
			if symIDSet[fact.SymbolID] {
				rep.DeclsMatched++
			} else {
				rep.MissingDecls = append(rep.MissingDecls, fact.SymbolID)
			}
		case spi.TruthFactStaticCall, spi.TruthFactInterfaceCall, spi.TruthFactOutsideCall:
			rep.StaticCallsTruth++
			key := fmt.Sprintf("%s|%d|%s", fact.SymbolID, fact.EdgeKind, fact.TargetID)
			if edgeNoLine[key] {
				rep.StaticCallsMatched++
			} else {
				rep.MissingCalls = append(rep.MissingCalls, fmt.Sprintf("%s -> %s (%s:%d)", fact.SymbolID, fact.TargetID, fact.FilePath, fact.Line))
			}
			lk := fmt.Sprintf("%s|%d", fact.SymbolID, fact.Line)
			if targets := callAtLine[lk]; len(targets) > 0 && !targets[fact.TargetID] {
				rep.Misresolved++
				rep.MisresolvedCalls = append(rep.MisresolvedCalls, fmt.Sprintf("%s@%d: expected %s", fact.SymbolID, fact.Line, fact.TargetID))
			}
		}
	}

	sort.Strings(rep.MissingDecls)
	sort.Strings(rep.MissingCalls)
	sort.Strings(rep.MisresolvedCalls)

	if rep.StaticCallsTruth == 0 {
		rep.CallRecall = 1.0
	} else {
		rep.CallRecall = float64(rep.StaticCallsMatched) / float64(rep.StaticCallsTruth)
	}
	return rep, nil
}

// CompareCold canonicalizes both (incStore, incGen) and (coldStore, coldGen)
// by (SymbolID, Kind, Layer, StartLine, EndLine) and (SrcSymbolID, EdgeKind,
// DstSymbolID, Line, DispatchKind) and returns any discrepancies.
func CompareCold(incStore *sqlite.Store, incGen int64, coldStore *sqlite.Store, coldGen int64) (ColdDiff, error) {
	if incStore == nil || coldStore == nil {
		return ColdDiff{}, fmt.Errorf("verify: incStore and coldStore must be non-nil")
	}
	incSnap, err := loadCanonicalSnapshot(incStore, incGen)
	if err != nil {
		return ColdDiff{}, fmt.Errorf("verify: load inc gen %d: %w", incGen, err)
	}
	coldSnap, err := loadCanonicalSnapshot(coldStore, coldGen)
	if err != nil {
		return ColdDiff{}, fmt.Errorf("verify: load cold gen %d: %w", coldGen, err)
	}

	var diff ColdDiff
	for k := range coldSnap.symKeys {
		if !incSnap.symKeys[k] {
			diff.MissingSymbols = append(diff.MissingSymbols, k)
		}
	}
	for k := range incSnap.symKeys {
		if !coldSnap.symKeys[k] {
			diff.ExtraSymbols = append(diff.ExtraSymbols, k)
		}
	}
	for k := range coldSnap.edgeKeys {
		if !incSnap.edgeKeys[k] {
			diff.MissingEdges = append(diff.MissingEdges, k)
		}
	}
	for k := range incSnap.edgeKeys {
		if !coldSnap.edgeKeys[k] {
			diff.ExtraEdges = append(diff.ExtraEdges, k)
		}
	}

	sort.Strings(diff.MissingSymbols)
	sort.Strings(diff.ExtraSymbols)
	sort.Strings(diff.MissingEdges)
	sort.Strings(diff.ExtraEdges)
	diff.TotalDiff = len(diff.MissingSymbols) + len(diff.ExtraSymbols) + len(diff.MissingEdges) + len(diff.ExtraEdges)
	return diff, nil
}

type canonicalEdge struct {
	srcID        string
	kindID       model.EdgeKindID
	dstID        string
	line         int
	dispatchKind string
}

type canonicalSnapshot struct {
	symIDs   map[string]bool
	symKeys  map[string]bool
	edgeKeys map[string]bool
	rawEdges []canonicalEdge
}

func loadCanonicalSnapshot(store *sqlite.Store, viewGen int64) (canonicalSnapshot, error) {
	snap := canonicalSnapshot{
		symIDs:   make(map[string]bool),
		symKeys:  make(map[string]bool),
		edgeKeys: make(map[string]bool),
	}
	db := store.DB()

	symIDByPK := make(map[int64]string)
	symRows, err := db.Query(
		`SELECT sym_pk, symbol_id, kind, layer, start_line, end_line FROM symbols WHERE view_gen = ?`,
		viewGen,
	)
	if err != nil {
		return snap, fmt.Errorf("verify: query symbols view_gen=%d: %w", viewGen, err)
	}
	for symRows.Next() {
		var pk int64
		var id, kind, layer string
		var startLine, endLine int
		if err := symRows.Scan(&pk, &id, &kind, &layer, &startLine, &endLine); err != nil {
			_ = symRows.Close()
			return snap, fmt.Errorf("verify: scan symbol: %w", err)
		}
		symIDByPK[pk] = id
		snap.symIDs[id] = true
		key := fmt.Sprintf("%s|%s|%s|%d|%d", id, kind, layer, startLine, endLine)
		snap.symKeys[key] = true
	}
	if err := symRows.Err(); err != nil {
		_ = symRows.Close()
		return snap, fmt.Errorf("verify: iterate symbols: %w", err)
	}
	_ = symRows.Close()

	edgeRows, err := db.Query(
		`SELECT src_pk, kind_id, dst_pk, line, dispatch_kind FROM edges WHERE view_gen = ?`,
		viewGen,
	)
	if err != nil {
		return snap, fmt.Errorf("verify: query edges view_gen=%d: %w", viewGen, err)
	}
	for edgeRows.Next() {
		var srcPK, dstPK int64
		var kindID, line int
		var dk string
		if err := edgeRows.Scan(&srcPK, &kindID, &dstPK, &line, &dk); err != nil {
			_ = edgeRows.Close()
			return snap, fmt.Errorf("verify: scan edge: %w", err)
		}
		srcID := symIDByPK[srcPK]
		dstID := symIDByPK[dstPK]
		if srcID == "" || dstID == "" {
			continue
		}
		ek := fmt.Sprintf("%s|%s|%s|%d|%s", srcID, model.EdgeKindID(kindID).String(), dstID, line, dk)
		snap.edgeKeys[ek] = true
		snap.rawEdges = append(snap.rawEdges, canonicalEdge{
			srcID:        srcID,
			kindID:       model.EdgeKindID(kindID),
			dstID:        dstID,
			line:         line,
			dispatchKind: dk,
		})
	}
	if err := edgeRows.Err(); err != nil {
		_ = edgeRows.Close()
		return snap, fmt.Errorf("verify: iterate edges: %w", err)
	}
	_ = edgeRows.Close()

	return snap, nil
}
