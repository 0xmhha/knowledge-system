package sqlite

import (
	"context"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite/internal/buildsql"
)

var (
	_ spi.GraphBuildPort        = (*Store)(nil)
	_ spi.BulkIndexController   = (*Store)(nil)
	_ spi.ChangeHistoryWriter   = (*Store)(nil)
	_ spi.VectorMaintenancePort = (*Store)(nil)
	_ spi.GraphBuildPort        = (*graphPort)(nil)
	_ spi.BulkIndexController   = (*graphPort)(nil)
	_ spi.ChangeHistoryWriter   = (*graphPort)(nil)
	_ spi.VectorMaintenancePort = (*vectorPort)(nil)
)

// GetBuildConfig retrieves a persisted build_configs entry by config_bit.
func (s *Store) GetBuildConfig(configBit int) (model.BuildConfig, bool, error) {
	return buildsql.GetBuildConfig(s.db, configBit)
}

// AbortViewGen removes an uncommitted ('building') shadow generation.
func (s *Store) AbortViewGen(viewGen int64) error {
	return buildsql.AbortViewGen(s.db, viewGen)
}

// ListFileBlobMeta returns file_blobs metadata for viewGen ordered by file_id ascending
// without decompressing file contents.
func (s *Store) ListFileBlobMeta(viewGen int64) ([]model.FileBlob, error) {
	return buildsql.ListFileBlobMeta(s.db, viewGen)
}

// ListReachEntries returns all precomputed reach_index entries for viewGen.
func (s *Store) ListReachEntries(viewGen int64) ([]model.ReachEntry, error) {
	return buildsql.ListReachEntries(s.db, viewGen)
}

// ListStmtFacts returns all stmt_facts owned by symbols in viewGen.
func (s *Store) ListStmtFacts(viewGen int64) ([]model.StmtFact, error) {
	return buildsql.ListStmtFacts(s.db, viewGen)
}

// ListUnresolvedRefs returns all unresolved_refs for viewGen.
func (s *Store) ListUnresolvedRefs(viewGen int64) ([]model.UnresolvedRef, error) {
	return buildsql.ListUnresolvedRefs(s.db, viewGen)
}

// ListSafetyFindings returns all safety_findings for viewGen.
func (s *Store) ListSafetyFindings(viewGen int64) ([]model.SafetyFinding, error) {
	return buildsql.ListSafetyFindings(s.db, viewGen)
}

// ListChunkLinksByChunkIDs hydrates chunk_symbol_links for chunkIDs.
func (s *Store) ListChunkLinksByChunkIDs(ctx context.Context, chunkIDs []string) ([]model.ChunkSymbolLink, error) {
	return buildsql.ListChunkLinksByChunkIDs(ctx, s.db, chunkIDs)
}

// ListDeterministicSourcePaths lists distinct non-empty source_path values for deterministic chunks.
func (s *Store) ListDeterministicSourcePaths(sourceKinds []string) ([]string, error) {
	return buildsql.ListDeterministicSourcePaths(s.db, sourceKinds)
}

// ListDeterministicDocFingerprints lists deterministic markdown/empty-language document fingerprints.
func (s *Store) ListDeterministicDocFingerprints(sourceKinds []string) ([]spi.DeterministicDocFingerprint, error) {
	return buildsql.ListDeterministicDocFingerprints(s.db, sourceKinds)
}

// ListDanglingLinkedSymbolIDs lists symbol_ids in chunk_symbol_links absent from symbols(viewGen).
func (s *Store) ListDanglingLinkedSymbolIDs(viewGen int64) ([]string, error) {
	return buildsql.ListDanglingLinkedSymbolIDs(s.db, viewGen)
}
