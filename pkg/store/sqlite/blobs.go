package sqlite

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	blobMagic = "CKB1"

	// BlobCodecRaw stores uncompressed payload bytes (used for empty or tiny blobs).
	BlobCodecRaw byte = 0
	// BlobCodecZlib stores RFC 1950 zlib-compressed payload bytes.
	BlobCodecZlib byte = 1

	blobHeaderLen = 5 // 4-byte magic ("CKB1") + 1-byte codec

	// maxDecompressedBlobBytes bounds zlib decompression (RR-B31) comfortably
	// above safefs.DefaultMaxSourceFileBytes (16 MiB) while blocking zlib bombs.
	maxDecompressedBlobBytes int64 = 32 << 20
)

var (
	// ErrInvalidBlobHeader indicates missing or malformed CKB1 framing bytes.
	ErrInvalidBlobHeader = errors.New("sqlite: invalid CKB1 blob header")
	// ErrUnknownBlobCodec indicates an unsupported CKB1 compression codec byte.
	ErrUnknownBlobCodec = errors.New("sqlite: unknown CKB1 blob codec")
	// ErrBlobTooLarge indicates a blob exceeds maxDecompressedBlobBytes.
	ErrBlobTooLarge = errors.New("sqlite: decompressed blob exceeds maximum size")
)

// CompressBlob compresses raw file content with zlib and prefixes a CKB1 framing
// header ("CKB1" + codec byte).
func CompressBlob(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		out := make([]byte, blobHeaderLen)
		copy(out[:4], blobMagic)
		out[4] = BlobCodecRaw
		return out, nil
	}

	var buf bytes.Buffer
	buf.Grow(blobHeaderLen + len(raw)/2)
	buf.WriteString(blobMagic)
	buf.WriteByte(BlobCodecZlib)

	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, fmt.Errorf("compress blob: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("close zlib writer: %w", err)
	}
	return buf.Bytes(), nil
}

// DecompressBlob decodes a CKB1-framed blob back into raw file bytes.
func DecompressBlob(blob []byte) ([]byte, error) {
	if len(blob) < blobHeaderLen || string(blob[:4]) != blobMagic {
		return nil, ErrInvalidBlobHeader
	}
	codec := blob[4]
	payload := blob[blobHeaderLen:]
	switch codec {
	case BlobCodecRaw:
		if int64(len(payload)) > maxDecompressedBlobBytes {
			return nil, ErrBlobTooLarge
		}
		out := make([]byte, len(payload))
		copy(out, payload)
		return out, nil
	case BlobCodecZlib:
		zr, err := zlib.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("open zlib reader: %w", err)
		}
		defer func() { _ = zr.Close() }()
		out, err := io.ReadAll(io.LimitReader(zr, maxDecompressedBlobBytes+1))
		if err != nil {
			return nil, fmt.Errorf("decompress blob: %w", err)
		}
		if int64(len(out)) > maxDecompressedBlobBytes {
			return nil, ErrBlobTooLarge
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: %d", ErrUnknownBlobCodec, codec)
	}
}

// ComputeLineOffsets returns the 0-based byte offset of the start of each line
// in content (1-indexed line N starts at offsets[N-1]).
func ComputeLineOffsets(content []byte) []uint32 {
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

// EncodeLineOffsets computes per-line byte offsets of content and encodes them
// as a length-prefixed delta-varint byte stream.
func EncodeLineOffsets(content []byte) []byte {
	offsets := ComputeLineOffsets(content)
	if len(offsets) == 0 {
		return []byte{}
	}
	buf := make([]byte, 0, 2+len(offsets)*2)
	buf = binary.AppendUvarint(buf, uint64(len(offsets)))
	var prev uint32
	for _, off := range offsets {
		delta := uint64(off - prev)
		buf = binary.AppendUvarint(buf, delta)
		prev = off
	}
	return buf
}

// DecodeLineOffsets decodes a delta-varint byte stream produced by EncodeLineOffsets.
// Returns nil on empty or malformed input.
func DecodeLineOffsets(blob []byte) []uint32 {
	if len(blob) == 0 {
		return nil
	}
	count, n := binary.Uvarint(blob)
	if n <= 0 || count == 0 {
		return nil
	}
	off := n
	if count > uint64(len(blob)-off) {
		return nil
	}
	out := make([]uint32, 0, count)
	var prev uint32
	for i := uint64(0); i < count; i++ {
		delta, m := binary.Uvarint(blob[off:])
		if m <= 0 {
			return nil
		}
		off += m
		prev += uint32(delta)
		out = append(out, prev)
	}
	return out
}

// SliceLines returns lines [startLine, endLine] (1-based inclusive) from content
// using pre-decoded line offsets, without splitting the entire file.
func SliceLines(content []byte, offsets []uint32, startLine, endLine int) string {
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

// SliceBytes returns content[startByte:endByte] safely clamped to content bounds.
func SliceBytes(content []byte, startByte, endByte int) string {
	if len(content) == 0 {
		return ""
	}
	if startByte < 0 {
		startByte = 0
	}
	if endByte > len(content) {
		endByte = len(content)
	}
	if startByte >= endByte || startByte >= len(content) {
		return ""
	}
	return string(content[startByte:endByte])
}
