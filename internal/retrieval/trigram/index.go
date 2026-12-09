// Package trigram re-exports the 3-byte trigram inverted index from
// github.com/0xmhha/knowledge-system/pkg/trigram for backward compatibility
// with internal callers.
package trigram

import pkgtrigram "github.com/0xmhha/knowledge-system/pkg/trigram"

// Trigram packs 3 consecutive bytes into the lower 24 bits of a uint32.
type Trigram = pkgtrigram.Trigram

// Index maps 3-byte exact and case-folded trigrams to sorted, deduplicated
// docID posting lists.
type Index = pkgtrigram.Index

// ErrInvalidPostings indicates a corrupt or truncated delta-varint posting stream.
var ErrInvalidPostings = pkgtrigram.ErrInvalidPostings

// MakeTrigram packs three bytes (b0, b1, b2) into a Trigram.
func MakeTrigram(b0, b1, b2 byte) Trigram {
	return pkgtrigram.MakeTrigram(b0, b1, b2)
}

// New returns an empty trigram Index.
func New() *Index {
	return pkgtrigram.New()
}

// Intersect returns the sorted intersection of sorted slices a and b.
func Intersect(a, b []uint32) []uint32 {
	return pkgtrigram.Intersect(a, b)
}

// Union returns the sorted deduplicated union of sorted slices a and b.
func Union(a, b []uint32) []uint32 {
	return pkgtrigram.Union(a, b)
}

// EncodePostings encodes a sorted ascending []uint32 posting list.
func EncodePostings(ids []uint32) []byte {
	return pkgtrigram.EncodePostings(ids)
}

// DecodePostings decodes a posting list produced by EncodePostings.
func DecodePostings(data []byte) ([]uint32, error) {
	return pkgtrigram.DecodePostings(data)
}
