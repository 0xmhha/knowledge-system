// Package sqlite re-exports the pure-Go SQLite v2 storage engine from
// github.com/0xmhha/knowledge-system/pkg/store/sqlite for backward compatibility
// with internal callers.
package sqlite

import pkgsqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"

const (
	// BlobCodecRaw stores uncompressed payload bytes.
	BlobCodecRaw = pkgsqlite.BlobCodecRaw
	// BlobCodecZlib stores RFC 1950 zlib-compressed payload bytes.
	BlobCodecZlib = pkgsqlite.BlobCodecZlib
)

var (
	// ErrViewGenNotFound is returned when PublishViewGen or GetViewGen targets a
	// non-existent view_gen.
	ErrViewGenNotFound = pkgsqlite.ErrViewGenNotFound
	// ErrInvalidBlobHeader indicates missing or malformed CKB1 framing bytes.
	ErrInvalidBlobHeader = pkgsqlite.ErrInvalidBlobHeader
	// ErrUnknownBlobCodec indicates an unsupported CKB1 compression codec byte.
	ErrUnknownBlobCodec = pkgsqlite.ErrUnknownBlobCodec
)

// Type aliases for Store and shared storage DTOs.
type (
	Store                   = pkgsqlite.Store
	SymbolSearchHit         = pkgsqlite.SymbolSearchHit
	SymbolEdge              = pkgsqlite.SymbolEdge
	SymbolChangeWithCR      = pkgsqlite.SymbolChangeWithCR
	LinkedChunk             = pkgsqlite.LinkedChunk
	VectorChunkSearchFilter = pkgsqlite.VectorChunkSearchFilter
	VectorChunkFTSHit       = pkgsqlite.VectorChunkFTSHit
	VectorChunkSlab         = pkgsqlite.VectorChunkSlab
	StoreStats              = pkgsqlite.StoreStats
	FileTrigram             = pkgsqlite.FileTrigram
)

// Open opens or creates a SQLite v2.0 database at path.
func Open(path string) (*Store, error) {
	return pkgsqlite.Open(path)
}

// OpenReadOnly opens an existing SQLite v2.0 database in concurrent-safe read-only mode.
func OpenReadOnly(path string) (*Store, error) {
	return pkgsqlite.OpenReadOnly(path)
}

// OpenImmutableReadOnly opens an existing SQLite v2.0 database using
// mode=ro&immutable=1 when no non-empty -wal sidecar is present. ONLY for
// short-lived, sidecar-free CLI/bridge probes.
func OpenImmutableReadOnly(path string) (*Store, error) {
	return pkgsqlite.OpenImmutableReadOnly(path)
}

// CompressBlob compresses raw file content with zlib and prefixes a CKB1 framing header.
func CompressBlob(raw []byte) ([]byte, error) {
	return pkgsqlite.CompressBlob(raw)
}

// DecompressBlob decodes a CKB1-framed blob back into raw file bytes.
func DecompressBlob(blob []byte) ([]byte, error) {
	return pkgsqlite.DecompressBlob(blob)
}

// ComputeLineOffsets returns the 0-based byte offset of the start of each line in content.
func ComputeLineOffsets(content []byte) []uint32 {
	return pkgsqlite.ComputeLineOffsets(content)
}

// EncodeLineOffsets computes per-line byte offsets and encodes them as delta-varint bytes.
func EncodeLineOffsets(content []byte) []byte {
	return pkgsqlite.EncodeLineOffsets(content)
}

// DecodeLineOffsets decodes a delta-varint byte stream produced by EncodeLineOffsets.
func DecodeLineOffsets(blob []byte) []uint32 {
	return pkgsqlite.DecodeLineOffsets(blob)
}

// SliceLines returns lines [startLine, endLine] (1-based inclusive) from content.
func SliceLines(content []byte, offsets []uint32, startLine, endLine int) string {
	return pkgsqlite.SliceLines(content, offsets, startLine, endLine)
}

// SliceBytes returns content[startByte:endByte] safely clamped to content bounds.
func SliceBytes(content []byte, startByte, endByte int) string {
	return pkgsqlite.SliceBytes(content, startByte, endByte)
}
