package vector

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/vector/embed/cache"
	"github.com/0xmhha/knowledge-system/pkg/vector/embed/ollama"
)

const (
	// DefaultOllamaEndpoint is the default local Ollama HTTP API address.
	DefaultOllamaEndpoint = "http://127.0.0.1:11434"
	// DefaultOllamaModel is the default Ollama embedding model for vector-db.
	DefaultOllamaModel = ollama.DefaultModel
	// RecommendedHighPrecisionOllamaModel is the recommended high-precision
	// Ollama embedding model, paired with RecommendedHighPrecisionOllamaDim
	// (Matryoshka 512d truncation).
	RecommendedHighPrecisionOllamaModel = ollama.RecommendedHighPrecisionModel
	// RecommendedHighPrecisionOllamaDim is the MRL truncation dimension for
	// RecommendedHighPrecisionOllamaModel.
	RecommendedHighPrecisionOllamaDim = ollama.RecommendedHighPrecisionDim
	// DefaultOllamaCacheSize is the default LRU embedding cache capacity.
	DefaultOllamaCacheSize = 2048
	// DefaultOllamaVerifyTTL is the TTL for caching successful model identity checks.
	DefaultOllamaVerifyTTL = cache.DefaultVerifyTTL
)

// OllamaOptions configures OllamaEmbedderAdapter.
type OllamaOptions struct {
	Endpoint          string              // Ollama API base URL (default: http://127.0.0.1:11434)
	ModelName         string              // Ollama model tag (default: "qwen3-embedding:0.6b")
	TargetDim         int                 // Optional MRL truncation dimension (e.g. 512); 0 keeps native
	CacheSize         int                 // LRU cache entries (default: 2048)
	VerifyTTL         time.Duration       // Model identity check TTL (default: 5m)
	Timeout           time.Duration       // Per-request HTTP timeout (default: ollama.DefaultTimeout)
	QueryPrefixPolicy string              // "registry" (default) or "none"
	ChunkBudgetBytes  int                 // Optional raw chunk byte limit override
	ObserveHTTP       ollama.HTTPObserver // Optional HTTP telemetry callback
}

// OllamaEmbedderAdapter wraps pkg/vector/embed/ollama.Adapter and an LRU cache
// with TTL-cached identity verification so repeated queries and cache hits incur
// zero /api/tags HTTP round-trips.
type OllamaEmbedderAdapter struct {
	cached    *cache.Cached
	inner     *ollama.Adapter
	targetDim int
}

var _ QueryEmbedder = (*OllamaEmbedderAdapter)(nil)

// NewOllamaEmbedderAdapter opens an Ollama embedding client and wraps it with a
// TTL-verified LRU cache.
func NewOllamaEmbedderAdapter(opts OllamaOptions) (*OllamaEmbedderAdapter, error) {
	endpoint := strings.TrimSpace(opts.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("CKV_OLLAMA_ENDPOINT"))
	}
	if endpoint == "" {
		endpoint = DefaultOllamaEndpoint
	}

	modelName := strings.TrimSpace(opts.ModelName)
	if modelName == "" {
		modelName = DefaultOllamaModel
	}

	cacheSize := opts.CacheSize
	if cacheSize <= 0 {
		cacheSize = DefaultOllamaCacheSize
	}

	verifyTTL := opts.VerifyTTL
	if verifyTTL <= 0 {
		verifyTTL = DefaultOllamaVerifyTTL
	}

	raw, err := ollama.Open(ollama.Options{
		Endpoint:          endpoint,
		ModelName:         modelName,
		TargetDim:         opts.TargetDim,
		Timeout:           opts.Timeout,
		QueryPrefixPolicy: opts.QueryPrefixPolicy,
		ChunkBudgetBytes:  opts.ChunkBudgetBytes,
		ObserveHTTP:       opts.ObserveHTTP,
		VerifyTTL:         verifyTTL,
	})
	if err != nil {
		return nil, err
	}

	cached := cache.NewWithVerifyTTL(raw, cacheSize, verifyTTL)
	return &OllamaEmbedderAdapter{
		cached:    cached,
		inner:     raw,
		targetDim: opts.TargetDim,
	}, nil
}

// ModelName returns the canonical Ollama model identifier.
func (a *OllamaEmbedderAdapter) ModelName() string {
	if a.cached == nil {
		return ""
	}
	return a.cached.Name()
}

// Dims returns the effective output vector dimensionality (reflecting TargetDim
// when MRL truncation is configured).
func (a *OllamaEmbedderAdapter) Dims() int {
	if a.cached == nil {
		return a.targetDim
	}
	d := a.cached.Dimension()
	if a.targetDim > 0 && (d == 0 || a.targetDim < d) {
		return a.targetDim
	}
	return d
}

// Embed encodes a passage/document into an L2-normalized float32 vector.
func (a *OllamaEmbedderAdapter) Embed(ctx context.Context, text string) ([]float32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	vecs, err := a.cached.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("ollama adapter: expected 1 embedding, got %d", len(vecs))
	}
	return a.postProcess(vecs[0]), nil
}

// EmbedBatch encodes a slice of passages into L2-normalized float32 vectors.
func (a *OllamaEmbedderAdapter) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	vecs, err := a.cached.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("ollama adapter: expected %d embeddings, got %d", len(texts), len(vecs))
	}
	out := make([][]float32, len(vecs))
	for i, v := range vecs {
		out[i] = a.postProcess(v)
	}
	return out, nil
}

// EmbedQuery encodes a retrieval query using the model's asymmetric query
// instruction (when applicable, e.g. Qwen3-Embedding) and L2-normalizes the output.
func (a *OllamaEmbedderAdapter) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	vecs, err := a.cached.EmbedQuery(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("ollama adapter: expected 1 query embedding, got %d", len(vecs))
	}
	return a.postProcess(vecs[0]), nil
}

// CacheStats returns the underlying LRU cache hit, miss, and entry counts.
func (a *OllamaEmbedderAdapter) CacheStats() (hits, miss, size int) {
	if a.cached == nil {
		return 0, 0, 0
	}
	return a.cached.Stats()
}

// VerifyIdentity forces an uncached identity check against the Ollama daemon.
func (a *OllamaEmbedderAdapter) VerifyIdentity(ctx context.Context) error {
	if a.cached == nil {
		return fmt.Errorf("ollama adapter: uninitialized")
	}
	return a.cached.VerifyIdentity(ctx)
}

// Close releases resources held by the underlying Ollama adapter.
func (a *OllamaEmbedderAdapter) Close() error {
	if a.inner != nil {
		return a.inner.Close()
	}
	return nil
}

func (a *OllamaEmbedderAdapter) postProcess(v []float32) []float32 {
	if len(v) == 0 {
		return nil
	}
	if a.targetDim > 0 && a.targetDim < len(v) {
		return TruncateMRL(v, a.targetDim)
	}
	out := make([]float32, len(v))
	copy(out, v)
	l2NormalizeFloat32(out)
	return out
}
