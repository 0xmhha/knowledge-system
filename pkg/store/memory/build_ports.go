package memory

import (
	"context"
	"sort"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

var (
	_ spi.GraphBuildPort        = (*Store)(nil)
	_ spi.ChangeHistoryWriter   = (*Store)(nil)
	_ spi.VectorMaintenancePort = (*Store)(nil)
	_ spi.GraphBuildPort        = (*graphPort)(nil)
	_ spi.ChangeHistoryWriter   = (*graphPort)(nil)
	_ spi.VectorMaintenancePort = (*vectorPort)(nil)
)

// GetBuildConfig returns the build config for configBit.
func (s *Store) GetBuildConfig(configBit int) (model.BuildConfig, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cfg, ok := s.buildConfigs[configBit]
	return cfg, ok, nil
}

// AbortViewGen removes an uncommitted ('building') shadow view_generation and
// all generation-scoped rows. Active or retired generations are untouched.
func (s *Store) AbortViewGen(viewGen int64) error {
	if viewGen <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	vg, ok := s.viewGens[viewGen]
	if !ok || vg.State != "building" {
		return nil
	}

	delete(s.symbolFTS, viewGen)
	for id, f := range s.safetyFindings {
		if f.ViewGen == viewGen {
			delete(s.safetyFindings, id)
		}
	}
	for k := range s.reachEntries {
		if k.viewGen == viewGen {
			delete(s.reachEntries, k)
		}
	}
	for k := range s.unresolvedRefs {
		if k.viewGen == viewGen {
			delete(s.unresolvedRefs, k)
		}
	}
	for k := range s.edges {
		if k.viewGen == viewGen {
			delete(s.edges, k)
		}
	}
	deadPKs := make(map[int64]struct{})
	for pk, sym := range s.symbols {
		if sym.ViewGen == viewGen {
			deadPKs[pk] = struct{}{}
			delete(s.symbols, pk)
			delete(s.symbolPKByID, symIDKey{viewGen: viewGen, symbolID: sym.SymbolID})
		}
	}
	for k := range s.stmtFacts {
		if _, dead := deadPKs[k.ownerPK]; dead {
			delete(s.stmtFacts, k)
		}
	}
	for k := range s.fileTrigrams {
		if k.viewGen == viewGen {
			delete(s.fileTrigrams, k)
		}
	}
	for k := range s.fileDeps {
		if k.viewGen == viewGen {
			delete(s.fileDeps, k)
		}
	}
	for k, fb := range s.fileBlobs {
		if k.viewGen == viewGen {
			delete(s.fileBlobs, k)
			delete(s.fileBlobsByPath, filePathKey{viewGen: viewGen, filePath: fb.FilePath})
		}
	}
	delete(s.viewGens, viewGen)
	return nil
}

// ListFileBlobMeta returns file_blobs metadata for viewGen ordered by file_id ascending.
func (s *Store) ListFileBlobMeta(viewGen int64) ([]model.FileBlob, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.FileBlob
	for k, fb := range s.fileBlobs {
		if k.viewGen == viewGen {
			out = append(out, model.FileBlob{
				FileID:    fb.FileID,
				ViewGen:   fb.ViewGen,
				FilePath:  fb.FilePath,
				Language:  fb.Language,
				Layer:     fb.Layer,
				SHA256:    fb.SHA256,
				ByteLen:   fb.ByteLen,
				LineCount: fb.LineCount,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FileID < out[j].FileID })
	return out, nil
}

// ListReachEntries returns all precomputed reach_index entries for viewGen.
func (s *Store) ListReachEntries(viewGen int64) ([]model.ReachEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.ReachEntry
	for k, re := range s.reachEntries {
		if k.viewGen == viewGen {
			cp := re
			cp.D1PKs = append([]int64(nil), re.D1PKs...)
			cp.D2PKs = append([]int64(nil), re.D2PKs...)
			cp.LandmarkFwd = append([]uint16(nil), re.LandmarkFwd...)
			cp.LandmarkRev = append([]uint16(nil), re.LandmarkRev...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TargetPK < out[j].TargetPK })
	return out, nil
}

// ListStmtFacts returns all stmt_facts owned by symbols in viewGen.
func (s *Store) ListStmtFacts(viewGen int64) ([]model.StmtFact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.StmtFact
	for _, f := range s.stmtFacts {
		if sym, ok := s.symbols[f.OwnerPK]; ok && sym.ViewGen == viewGen {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OwnerPK != out[j].OwnerPK {
			return out[i].OwnerPK < out[j].OwnerPK
		}
		return out[i].StmtOrd < out[j].StmtOrd
	})
	return out, nil
}

// ListUnresolvedRefs returns all unresolved_refs for viewGen.
func (s *Store) ListUnresolvedRefs(viewGen int64) ([]model.UnresolvedRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.UnresolvedRef
	for k, r := range s.unresolvedRefs {
		if k.viewGen == viewGen {
			out = append(out, r)
		}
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

// ListSafetyFindings returns all safety_findings for viewGen.
func (s *Store) ListSafetyFindings(viewGen int64) ([]model.SafetyFinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.SafetyFinding
	for _, f := range s.safetyFindings {
		if f.ViewGen == viewGen {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SymPK != out[j].SymPK {
			return out[i].SymPK < out[j].SymPK
		}
		if out[i].FileLine != out[j].FileLine {
			return out[i].FileLine < out[j].FileLine
		}
		return out[i].RuleID < out[j].RuleID
	})
	return out, nil
}

// ListChunkLinksByChunkIDs returns chunk_symbol_links for chunkIDs.
func (s *Store) ListChunkLinksByChunkIDs(ctx context.Context, chunkIDs []string) ([]model.ChunkSymbolLink, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	want := make(map[string]struct{}, len(chunkIDs))
	for _, id := range chunkIDs {
		if id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []model.ChunkSymbolLink
	for _, l := range s.chunkLinks {
		if _, ok := want[l.ChunkID]; ok {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Weight != out[j].Weight {
			return out[i].Weight > out[j].Weight
		}
		if out[i].SymbolID != out[j].SymbolID {
			return out[i].SymbolID < out[j].SymbolID
		}
		return out[i].Role < out[j].Role
	})
	return out, nil
}

// ListDeterministicSourcePaths returns sorted distinct non-empty source paths
// for deterministic vector_chunks matching sourceKinds.
func (s *Store) ListDeterministicSourcePaths(sourceKinds []string) ([]string, error) {
	wantKind := make(map[string]struct{}, len(sourceKinds))
	for _, k := range sourceKinds {
		if k != "" {
			wantKind[k] = struct{}{}
		}
	}
	if len(wantKind) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{})
	for _, ch := range s.vectorChunks {
		if ch.AuthorType != "deterministic" || ch.SourcePath == "" {
			continue
		}
		if _, ok := wantKind[ch.SourceKind]; ok {
			seen[ch.SourcePath] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// ListDeterministicDocFingerprints returns deterministic markdown/empty-language
// document chunk fingerprints for sourceKinds.
func (s *Store) ListDeterministicDocFingerprints(sourceKinds []string) ([]spi.DeterministicDocFingerprint, error) {
	wantKind := make(map[string]struct{}, len(sourceKinds))
	for _, k := range sourceKinds {
		if k != "" {
			wantKind[k] = struct{}{}
		}
	}
	if len(wantKind) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []spi.DeterministicDocFingerprint
	for _, ch := range s.vectorChunks {
		if ch.AuthorType != "deterministic" || ch.SourcePath == "" {
			continue
		}
		if ch.Language != "markdown" && ch.Language != "" {
			continue
		}
		if _, ok := wantKind[ch.SourceKind]; !ok {
			continue
		}
		fp := spi.DeterministicDocFingerprint{
			ChunkID:       ch.ChunkID,
			SourceKind:    ch.SourceKind,
			SourcePath:    ch.SourcePath,
			Title:         ch.Title,
			BodyText:      ch.BodyText,
			ContextPrefix: ch.ContextPrefix,
			ValidFrom:     ch.ValidFrom,
		}
		if ch.ValidUntil != nil {
			v := *ch.ValidUntil
			fp.ValidUntil = &v
		}
		out = append(out, fp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChunkID < out[j].ChunkID })
	return out, nil
}

// ListDanglingLinkedSymbolIDs returns sorted symbol_ids present in chunk_symbol_links
// that do not exist in symbols for viewGen.
func (s *Store) ListDanglingLinkedSymbolIDs(viewGen int64) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{})
	for _, l := range s.chunkLinks {
		if l.SymbolID == "" {
			continue
		}
		if _, exists := s.symbolPKByID[symIDKey{viewGen: viewGen, symbolID: l.SymbolID}]; !exists {
			seen[l.SymbolID] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}
