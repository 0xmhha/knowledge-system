// Package ollama provides a Pure-Go Ollama HTTP embedding client with model
// digest pinning, query-prefix asymmetry, Matryoshka Representation Learning
// (MRL) L2-normalized truncation, TTL-verified LRU caching, and HTTP telemetry.
package ollama

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// EmbeddingIdentity describes the vector space an Embedder produces so index
// metadata and query-side embedder configurations can be compared for
// compatibility.
type EmbeddingIdentity struct {
	Provider             string
	Model                string
	Dim                  int
	Pooling              string
	Normalize            string
	Version              int    `json:"version,omitempty"`
	ModelDigest          string `json:"model_digest,omitempty"`
	NativeDim            int    `json:"native_dim,omitempty"`
	DimensionMethod      string `json:"dimension_method,omitempty"`
	PassageTransform     string `json:"passage_transform,omitempty"`
	QueryTransform       string `json:"query_transform,omitempty"`
	TruncatePolicy       string `json:"truncate_policy,omitempty"`
	RuntimeContextTokens int    `json:"runtime_context_tokens,omitempty"`
	RuntimeBatchTokens   int    `json:"runtime_batch_tokens,omitempty"`
	ChunkBudgetBytes     int    `json:"chunk_budget_bytes,omitempty"`
}

// Checksum returns a stable identity fingerprint for the embedding space.
// Version >= 2 hashes all identity fields; Version < 2 formats the legacy
// semicolon-delimited string.
func (id EmbeddingIdentity) Checksum() string {
	if id.Version >= 2 {
		payload, _ := json.Marshal(id)
		sum := sha256.Sum256(payload)
		return "v2:sha256:" + hex.EncodeToString(sum[:])
	}
	return fmt.Sprintf("provider=%s;model=%s;dim=%d;pooling=%s;normalize=%s",
		id.Provider, id.Model, id.Dim, id.Pooling, id.Normalize)
}

// Embedder encodes text batches into dense float32 vectors.
type Embedder interface {
	Identity() EmbeddingIdentity
	Name() string
	Dimension() int
	MaxInputTokens() int
	Embed(ctx context.Context, batch []string) ([][]float32, error)
}

// IdentityVerifier verifies that an external model tag and digest still match
// the pinned identity.
type IdentityVerifier interface {
	VerifyIdentity(context.Context) error
}

// EmbeddingProber executes a live inference probe bypassing any cached vectors.
type EmbeddingProber interface {
	ProbeEmbedding(context.Context) error
}

// QueryEmbedder extends Embedder for asymmetric embedding models whose query
// representation differs from passage representation.
type QueryEmbedder interface {
	Embedder
	EmbedQuery(ctx context.Context, queries []string) ([][]float32, error)
}
