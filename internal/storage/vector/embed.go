// Package vector implements local deterministic embeddings, binary float32
// vector serialization, vector KNN search, continuous-alpha hybrid fusion,
// doc-comment constraint extraction, and bidirectional N:M Graph<->Vector
// rationale lookup over SQLite v2.
package vector

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

const (
	// DefaultDims is the default embedding dimensionality for LocalHashEmbedder.
	DefaultDims = 256
)

// Embedder produces dense float32 embeddings for text and code snippets.
// External embedders (Ollama BGE-M3, ONNX MiniLM, etc.) implement this interface.
type Embedder interface {
	ModelName() string
	Dims() int
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// QueryEmbedder is an optional Embedder extension for asymmetric embedding
// models (such as Qwen3-Embedding) whose query representation uses an instruct
// prompt while passages are embedded raw via Embed.
type QueryEmbedder interface {
	Embedder
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// LocalHashEmbedder is a zero-external-service deterministic embedder using
// signed feature hashing over code-aware tokens, character 3-grams, and
// Hangul/CJK n-grams, L2-normalized to unit length.
type LocalHashEmbedder struct {
	dims int
}

// NewLocalHashEmbedder constructs a LocalHashEmbedder with the given
// dimensionality (defaults to DefaultDims=256 when dims <= 0).
func NewLocalHashEmbedder(dims int) *LocalHashEmbedder {
	if dims <= 0 {
		dims = DefaultDims
	}
	return &LocalHashEmbedder{dims: dims}
}

// ModelName returns the deterministic embedder identifier stored in vector_chunks.embed_model.
func (e *LocalHashEmbedder) ModelName() string {
	return fmt.Sprintf("local-hash-%d", e.dims)
}

// Dims returns the output vector dimensionality.
func (e *LocalHashEmbedder) Dims() int {
	return e.dims
}

// Embed encodes text into an L2-normalized float32 vector of length e.Dims().
func (e *LocalHashEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vec := make([]float32, e.dims)
	if strings.TrimSpace(text) == "" {
		return vec, nil
	}

	rawTokens := splitSeparators(text)
	for _, raw := range rawTokens {
		if raw == "" {
			continue
		}
		lower := strings.ToLower(raw)
		runes := []rune(lower)
		hasCJK := containsHangulOrCJK(runes)

		if len(runes) >= 2 || hasCJK {
			addHashedFeature(vec, "tok:"+lower, 2.0)
		}

		// Code-aware camelCase/snake_case/digit decomposition.
		subs := splitCodeSubtokens(raw)
		for _, sub := range subs {
			subLower := strings.ToLower(sub)
			subRunes := []rune(subLower)
			if subLower != lower && (len(subRunes) >= 2 || containsHangulOrCJK(subRunes)) {
				addHashedFeature(vec, "sub:"+subLower, 1.5)
			}
			emitRuneNGrams(vec, subRunes, 3, 1.0)
			if containsHangulOrCJK(subRunes) {
				emitRuneNGrams(vec, subRunes, 2, 0.85)
			}
		}

		// Also emit 3-grams on the joined token when it differs from single subtoken.
		if len(subs) > 1 {
			emitRuneNGrams(vec, runes, 3, 0.75)
			if hasCJK {
				emitRuneNGrams(vec, runes, 2, 0.70)
			}
		}
	}

	l2NormalizeFloat32(vec)
	return vec, nil
}

// EmbedBatch embeds a slice of texts in order.
func (e *LocalHashEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v, err := e.Embed(ctx, text)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// EncodeFloat32s encodes a float32 slice as little-endian IEEE-754 bytes,
// matching the vector_chunks.vec_f32 BLOB schema.
func EncodeFloat32s(vals []float32) []byte {
	if len(vals) == 0 {
		return []byte{}
	}
	buf := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

// DecodeFloat32s decodes little-endian IEEE-754 float32 bytes back into a slice.
func DecodeFloat32s(b []byte) []float32 {
	n := len(b) / 4
	if n == 0 {
		return nil
	}
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// CosineSimilarity computes the cosine similarity in [-1, 1] between a and b.
// Returns 0 when either vector is empty, lengths differ, or a norm is zero.
func CosineSimilarity(a, b []float32) float32 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		va := float64(a[i])
		vb := float64(b[i])
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
}

func emitRuneNGrams(vec []float32, runes []rune, n int, weight float32) {
	if len(runes) == 0 || n <= 0 {
		return
	}
	padded := make([]rune, 0, len(runes)+2)
	padded = append(padded, '^')
	padded = append(padded, runes...)
	padded = append(padded, '$')
	if len(padded) < n {
		return
	}
	for i := 0; i <= len(padded)-n; i++ {
		addHashedFeature(vec, "ng:"+string(padded[i:i+n]), weight)
	}
}

func addHashedFeature(vec []float32, feat string, weight float32) {
	h1 := fnv64a(feat, 0)
	h2 := fnv64a(feat, 1)
	idx := int(h1 % uint64(len(vec)))
	sign := float32(1.0)
	if h2&1 == 1 {
		sign = -1.0
	}
	vec[idx] += sign * weight
}

func fnv64a(s string, salt byte) uint64 {
	h := fnv.New64a()
	var sb [1]byte
	sb[0] = salt
	_, _ = h.Write(sb[:])
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func l2NormalizeFloat32(v []float32) {
	var sumSq float64
	for _, x := range v {
		sumSq += float64(x) * float64(x)
	}
	if sumSq <= 0 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sumSq))
	for i := range v {
		v[i] *= inv
	}
}

func containsHangulOrCJK(runes []rune) bool {
	for _, r := range runes {
		if unicode.In(r, unicode.Hangul, unicode.Han, unicode.Hiragana, unicode.Katakana) {
			return true
		}
	}
	return false
}

func splitSeparators(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '.', '/', '\\', '#', ':', ';', ',',
			'(', ')', '[', ']', '{', '}', '<', '>',
			'"', '\'', '`', '!', '?', '=', '+', '*', '|', '&', '^', '~':
			return true
		}
		return false
	})
}

func splitCodeSubtokens(s string) []string {
	if s == "" {
		return nil
	}
	runes := []rune(s)
	out := make([]string, 0, 4)
	start := 0
	emit := func(end int) {
		if end > start {
			out = append(out, string(runes[start:end]))
		}
	}

	for i := 1; i < len(runes); i++ {
		c := runes[i]
		prev := runes[i-1]
		if c == '_' || c == '-' {
			emit(i)
			start = i + 1
			continue
		}
		if unicode.IsUpper(c) && unicode.IsLower(prev) {
			emit(i)
			start = i
			continue
		}
		if unicode.IsUpper(c) && unicode.IsUpper(prev) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
			emit(i)
			start = i
			continue
		}
		if (unicode.IsDigit(c) && unicode.IsLetter(prev)) || (unicode.IsLetter(c) && unicode.IsDigit(prev)) {
			emit(i)
			start = i
			continue
		}
	}
	emit(len(runes))
	return out
}
