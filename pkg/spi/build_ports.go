package spi

import (
	"context"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

// GraphBuildPort provides narrow build-orchestration reads and shadow-generation
// cleanup over a GraphStore so build/merge pipelines never require raw SQL.
type GraphBuildPort interface {
	GetBuildConfig(configBit int) (model.BuildConfig, bool, error)
	AbortViewGen(viewGen int64) error
	ListFileBlobMeta(viewGen int64) ([]model.FileBlob, error)
	ListReachEntries(viewGen int64) ([]model.ReachEntry, error)
	ListStmtFacts(viewGen int64) ([]model.StmtFact, error)
	ListUnresolvedRefs(viewGen int64) ([]model.UnresolvedRef, error)
	ListSafetyFindings(viewGen int64) ([]model.SafetyFinding, error)
}

// BulkIndexController is an optional performance port implemented by backends
// (such as SQLite) that can drop and rebuild secondary indexes around bulk
// generation writes and refresh planner statistics.
type BulkIndexController interface {
	DropBulkIndexes() error
	RebuildBulkIndexes() error
	Analyze() error
}

// ChangeHistoryWriter persists commit/change-request and symbol-change records.
type ChangeHistoryWriter interface {
	InsertChangeRequests(crs []model.ChangeRequest) error
	InsertSymbolChanges(changes []model.SymbolChange) error
}

// DeterministicDocFingerprint summarizes a deterministic document chunk for
// incremental change detection without hydrating embedding payloads.
type DeterministicDocFingerprint struct {
	ChunkID       string
	SourceKind    string
	SourcePath    string
	Title         string
	BodyText      string
	ContextPrefix string
	ValidFrom     int64
	ValidUntil    *int64
}

// VectorMaintenancePort provides batch link hydration, deterministic path/doc
// discovery, and dangling-symbol detection over a VectorStore.
type VectorMaintenancePort interface {
	ListChunkLinksByChunkIDs(ctx context.Context, chunkIDs []string) ([]model.ChunkSymbolLink, error)
	ListDeterministicSourcePaths(sourceKinds []string) ([]string, error)
	ListDeterministicDocFingerprints(sourceKinds []string) ([]DeterministicDocFingerprint, error)
	ListDanglingLinkedSymbolIDs(viewGen int64) ([]string, error)
}
