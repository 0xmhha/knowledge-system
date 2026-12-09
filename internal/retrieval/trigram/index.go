// Package trigram implements a Russ-Cox-style 3-byte trigram inverted index
// for accelerating regular expression searches over code declarations with zero
// false negatives.
package trigram

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Trigram packs 3 consecutive bytes into the lower 24 bits of a uint32.
type Trigram uint32

// MakeTrigram packs three bytes (b0, b1, b2) into a Trigram.
func MakeTrigram(b0, b1, b2 byte) Trigram {
	return Trigram(uint32(b0)<<16 | uint32(b1)<<8 | uint32(b2))
}

// String formats the trigram as a 3-byte string for debugging.
func (t Trigram) String() string {
	b := [3]byte{byte(t >> 16), byte(t >> 8), byte(t)}
	return string(b[:])
}

// Index maps 3-byte exact and case-folded trigrams to sorted, deduplicated
// docID posting lists.
type Index struct {
	postings map[Trigram][]uint32
	docs     []uint32
}

// New returns an empty trigram Index.
func New() *Index {
	return &Index{
		postings: make(map[Trigram][]uint32),
	}
}

// DocCount returns the number of distinct documents indexed.
func (idx *Index) DocCount() int {
	return len(idx.docs)
}

// TrigramCount returns the number of distinct trigrams in the index.
func (idx *Index) TrigramCount() int {
	return len(idx.postings)
}

// Add indexes all 3-byte trigrams of text under docID, deduplicating per
// document. Both exact bytes and case-folded bytes are indexed so both
// case-sensitive and (?i) regular expressions can be prefiltered without
// false negatives.
func (idx *Index) Add(docID uint32, text string) {
	if idx.postings == nil {
		idx.postings = make(map[Trigram][]uint32)
	}
	idx.addDocID(docID)

	if len(text) < 3 {
		return
	}

	hasASCIIUpper := false
	hasNonASCII := false
	for i := 0; i <= len(text)-3; i++ {
		b0, b1, b2 := text[i], text[i+1], text[i+2]
		idx.addPosting(MakeTrigram(b0, b1, b2), docID)
		if isASCIIUpper(b0) || isASCIIUpper(b1) || isASCIIUpper(b2) {
			hasASCIIUpper = true
		}
		if b0 >= 0x80 || b1 >= 0x80 || b2 >= 0x80 {
			hasNonASCII = true
		}
	}
	// Check the trailing 2 bytes in case only they had uppercase/non-ASCII.
	for i := max(0, len(text)-2); i < len(text); i++ {
		b := text[i]
		if isASCIIUpper(b) {
			hasASCIIUpper = true
		}
		if b >= 0x80 {
			hasNonASCII = true
		}
	}

	if hasNonASCII {
		lower := strings.ToLower(text)
		if lower != text {
			for i := 0; i <= len(lower)-3; i++ {
				idx.addPosting(MakeTrigram(lower[i], lower[i+1], lower[i+2]), docID)
			}
		}
		return
	}

	if hasASCIIUpper {
		for i := 0; i <= len(text)-3; i++ {
			b0, b1, b2 := text[i], text[i+1], text[i+2]
			if isASCIIUpper(b0) || isASCIIUpper(b1) || isASCIIUpper(b2) {
				idx.addPosting(MakeTrigram(lowerASCII(b0), lowerASCII(b1), lowerASCII(b2)), docID)
			}
		}
	}
}

func (idx *Index) addDocID(docID uint32) {
	n := len(idx.docs)
	if n == 0 || docID > idx.docs[n-1] {
		idx.docs = append(idx.docs, docID)
		return
	}
	if idx.docs[n-1] == docID {
		return
	}
	pos, found := slices.BinarySearch(idx.docs, docID)
	if !found {
		idx.docs = slices.Insert(idx.docs, pos, docID)
	}
}

func (idx *Index) addPosting(tri Trigram, docID uint32) {
	list := idx.postings[tri]
	n := len(list)
	if n == 0 || docID > list[n-1] {
		idx.postings[tri] = append(list, docID)
		return
	}
	if list[n-1] == docID {
		return
	}
	pos, found := slices.BinarySearch(list, docID)
	if !found {
		idx.postings[tri] = slices.Insert(list, pos, docID)
	}
}

func isASCIIUpper(b byte) bool {
	return b >= 'A' && b <= 'Z'
}

func lowerASCII(b byte) byte {
	if isASCIIUpper(b) {
		return b + ('a' - 'A')
	}
	return b
}

func (idx *Index) allDocsCopy() []uint32 {
	if len(idx.docs) == 0 {
		return nil
	}
	out := make([]uint32, len(idx.docs))
	copy(out, idx.docs)
	return out
}

// Intersect returns the sorted intersection of sorted slices a and b.
func Intersect(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	// Ensure a is the smaller slice for galloping/capacity sizing.
	if len(a) > len(b) {
		a, b = b, a
	}
	out := make([]uint32, 0, min(len(a), len(b)))
	// Use binary search when the size ratio is highly skewed.
	if len(b) > 16*len(a) {
		j := 0
		for _, v := range a {
			pos, found := slices.BinarySearch(b[j:], v)
			j += pos
			if found {
				out = append(out, v)
				j++
			}
			if j >= len(b) {
				break
			}
		}
		return out
	}

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		va, vb := a[i], b[j]
		switch {
		case va == vb:
			out = append(out, va)
			i++
			j++
		case va < vb:
			i++
		default:
			j++
		}
	}
	return out
}

// Union returns the sorted deduplicated union of sorted slices a and b.
func Union(a, b []uint32) []uint32 {
	if len(a) == 0 {
		if len(b) == 0 {
			return nil
		}
		out := make([]uint32, len(b))
		copy(out, b)
		return out
	}
	if len(b) == 0 {
		out := make([]uint32, len(a))
		copy(out, a)
		return out
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		va, vb := a[i], b[j]
		switch {
		case va < vb:
			if len(out) == 0 || out[len(out)-1] != va {
				out = append(out, va)
			}
			i++
		case vb < va:
			if len(out) == 0 || out[len(out)-1] != vb {
				out = append(out, vb)
			}
			j++
		default:
			if len(out) == 0 || out[len(out)-1] != va {
				out = append(out, va)
			}
			i++
			j++
		}
	}
	for ; i < len(a); i++ {
		if len(out) == 0 || out[len(out)-1] != a[i] {
			out = append(out, a[i])
		}
	}
	for ; j < len(b); j++ {
		if len(out) == 0 || out[len(out)-1] != b[j] {
			out = append(out, b[j])
		}
	}
	return out
}

// ErrInvalidPostings indicates a corrupt or truncated delta-varint posting stream.
var ErrInvalidPostings = errors.New("trigram: invalid encoded postings")

// EncodePostings encodes a sorted ascending []uint32 posting list using
// length-prefixed delta-varint compression.
func EncodePostings(ids []uint32) []byte {
	if len(ids) == 0 {
		return nil
	}
	buf := make([]byte, 0, 1+len(ids)*2)
	buf = binary.AppendUvarint(buf, uint64(len(ids)))
	buf = binary.AppendUvarint(buf, uint64(ids[0]))
	prev := ids[0]
	for i := 1; i < len(ids); i++ {
		delta := uint64(ids[i] - prev)
		if ids[i] < prev {
			delta = 0
		}
		buf = binary.AppendUvarint(buf, delta)
		prev = ids[i]
	}
	return buf
}

// DecodePostings decodes a posting list produced by EncodePostings.
func DecodePostings(data []byte) ([]uint32, error) {
	if len(data) == 0 {
		return nil, nil
	}
	count, n := binary.Uvarint(data)
	if n <= 0 {
		return nil, fmt.Errorf("%w: count", ErrInvalidPostings)
	}
	off := n
	if count == 0 {
		return nil, nil
	}
	// Each varint takes at least 1 byte.
	if count > uint64(len(data)-off) {
		return nil, fmt.Errorf("%w: count %d exceeds payload %d", ErrInvalidPostings, count, len(data)-off)
	}
	out := make([]uint32, 0, count)
	first, n := binary.Uvarint(data[off:])
	if n <= 0 || first > math.MaxUint32 {
		return nil, fmt.Errorf("%w: first docID", ErrInvalidPostings)
	}
	off += n
	prev := uint32(first)
	out = append(out, prev)
	for i := uint64(1); i < count; i++ {
		delta, n := binary.Uvarint(data[off:])
		if n <= 0 || uint64(prev)+delta > math.MaxUint32 {
			return nil, fmt.Errorf("%w: delta at %d", ErrInvalidPostings, i)
		}
		off += n
		prev += uint32(delta)
		out = append(out, prev)
	}
	return out, nil
}
