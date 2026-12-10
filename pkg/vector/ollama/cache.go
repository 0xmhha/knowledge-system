package ollama

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"time"
)

// DefaultCacheSize is the default LRU capacity when size <= 0.
const DefaultCacheSize = 1024

// MaxCacheSize bounds explicitly configured process-local embedding caches.
const MaxCacheSize = 65536

// DefaultVerifyTTL is how long a successful VerifyIdentity check remains valid
// before re-querying the underlying IdentityVerifier.
const DefaultVerifyTTL = 5 * time.Minute

// ValidateCacheSize validates an explicit cache size bound (0..MaxCacheSize).
func ValidateCacheSize(size int) error {
	if size < 0 || size > MaxCacheSize {
		return fmt.Errorf("embedding cache entries must be 0..%d", MaxCacheSize)
	}
	return nil
}

// Cached wraps an Embedder with a thread-safe in-memory LRU cache and optional
// TTL caching for model identity verification on hot-path reads.
type Cached struct {
	inner Embedder
	size  int

	mu   sync.Mutex
	keys []string
	data map[string][]float32
	hits int
	miss int

	verifyMu     sync.Mutex
	verifyTTL    time.Duration
	verified     bool
	lastVerified time.Time
	now          func() time.Time
}

var _ QueryEmbedder = (*Cached)(nil)
var _ IdentityVerifier = (*Cached)(nil)
var _ EmbeddingProber = (*Cached)(nil)

// NewCache wraps emb with an LRU cache. size <= 0 uses DefaultCacheSize.
func NewCache(emb Embedder, size int) *Cached {
	return NewCacheWithVerifyTTL(emb, size, 0)
}

// NewCacheWithVerifyTTL wraps emb with an LRU cache and caches successful
// hot-path identity checks for ttl. Explicit VerifyIdentity and ProbeEmbedding
// calls always bypass the TTL.
func NewCacheWithVerifyTTL(emb Embedder, size int, ttl time.Duration) *Cached {
	if size <= 0 {
		size = DefaultCacheSize
	}
	return &Cached{
		inner:     emb,
		size:      size,
		data:      make(map[string][]float32, size),
		verifyTTL: ttl,
		now:       time.Now,
	}
}

// SetVerifyTTL configures how long a successful VerifyIdentity check is cached.
func (c *Cached) SetVerifyTTL(ttl time.Duration) {
	c.verifyMu.Lock()
	c.verifyTTL = ttl
	c.verifyMu.Unlock()
}

// Name returns the wrapped embedder's model name.
func (c *Cached) Name() string { return c.inner.Name() }

// Dimension returns the wrapped embedder's output vector dimensionality.
func (c *Cached) Dimension() int { return c.inner.Dimension() }

// MaxInputTokens returns the wrapped embedder's token context limit.
func (c *Cached) MaxInputTokens() int { return c.inner.MaxInputTokens() }

// Capacity reports the configured LRU entry bound.
func (c *Cached) Capacity() int { return c.size }

// Identity forwards the wrapped embedder's EmbeddingIdentity.
func (c *Cached) Identity() EmbeddingIdentity { return c.inner.Identity() }

// VerifyIdentity performs an uncached live verification of the underlying
// model identity.
func (c *Cached) VerifyIdentity(ctx context.Context) error {
	return c.verifyIdentity(ctx, true)
}

func (c *Cached) verifyIdentity(ctx context.Context, bypassTTL bool) error {
	if ctx == nil {
		return fmt.Errorf("embedding cache: context required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	verifier, ok := c.inner.(IdentityVerifier)
	if !ok {
		return nil
	}

	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()

	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	if !bypassTTL && c.verifyTTL > 0 && c.verified && now.Sub(c.lastVerified) < c.verifyTTL {
		return nil
	}
	if err := verifier.VerifyIdentity(ctx); err != nil {
		c.verified = false
		return err
	}
	c.verified = true
	c.lastVerified = nowFn()
	return nil
}

// ProbeEmbedding runs a live provider probe bypassing cached vectors.
func (c *Cached) ProbeEmbedding(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("embedding cache: context required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.VerifyIdentity(ctx); err != nil {
		return err
	}
	if probe, ok := c.inner.(EmbeddingProber); ok {
		if err := probe.ProbeEmbedding(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.VerifyIdentity(ctx)
	}
	vectors, err := c.inner.Embed(ctx, []string{"liveness probe"})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateVectors(vectors, 1, c.Dimension()); err != nil {
		return err
	}
	return c.VerifyIdentity(ctx)
}

func validateVectors(vectors [][]float32, count, dim int) error {
	if len(vectors) != count {
		return fmt.Errorf("embedding cache: provider returned %d vectors for %d texts", len(vectors), count)
	}
	for _, vector := range vectors {
		if len(vector) != dim || len(vector) == 0 {
			return fmt.Errorf("embedding cache: provider dimension %d, want %d", len(vector), dim)
		}
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return fmt.Errorf("embedding cache: provider returned nonfinite value")
			}
		}
	}
	return nil
}

// Embed checks the cache for each batch entry, calls the inner embedder only
// for misses, and stores all results before returning.
func (c *Cached) Embed(ctx context.Context, batch []string) ([][]float32, error) {
	return c.embed(ctx, batch, "document", c.inner.Embed)
}

// EmbedQuery preserves asymmetric query preprocessing and keeps query vectors
// separate from passage vectors.
func (c *Cached) EmbedQuery(ctx context.Context, batch []string) ([][]float32, error) {
	if query, ok := c.inner.(QueryEmbedder); ok {
		return c.embed(ctx, batch, "query", query.EmbedQuery)
	}
	return c.Embed(ctx, batch)
}

func (c *Cached) embed(ctx context.Context, batch []string, namespace string, embed func(context.Context, []string) ([][]float32, error)) ([][]float32, error) {
	if ctx == nil {
		return nil, fmt.Errorf("embedding cache: context required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.verifyIdentity(ctx, false); err != nil {
		return nil, err
	}
	out := make([][]float32, len(batch))
	var (
		missTexts []string
		missKeys  []string
	)
	missPositions := map[string][]int{}

	c.mu.Lock()
	for i, t := range batch {
		k := cacheKey(namespace + "\x00" + t)
		if v, ok := c.data[k]; ok {
			out[i] = append([]float32(nil), v...)
			c.touch(k)
			c.hits++
		} else {
			if len(missPositions[k]) == 0 {
				missTexts = append(missTexts, t)
				missKeys = append(missKeys, k)
			}
			missPositions[k] = append(missPositions[k], i)
			c.miss++
		}
	}
	c.mu.Unlock()

	if len(missTexts) == 0 {
		if err := c.verifyIdentity(ctx, false); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vecs, err := embed(ctx, missTexts)
	if err != nil {
		return nil, err
	}
	if err := validateVectors(vecs, len(missTexts), c.Dimension()); err != nil {
		return nil, err
	}
	if err := c.verifyIdentity(ctx, false); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for j, v := range vecs {
		k := missKeys[j]
		c.put(k, append([]float32(nil), v...))
		for _, i := range missPositions[k] {
			out[i] = append([]float32(nil), v...)
		}
	}
	return out, nil
}

// Stats returns cache hit, miss, and current entry counts.
func (c *Cached) Stats() (hits, miss, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.miss, len(c.data)
}

func cacheKey(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func (c *Cached) touch(k string) {
	for i, x := range c.keys {
		if x == k {
			c.keys = append(c.keys[:i], c.keys[i+1:]...)
			break
		}
	}
	c.keys = append(c.keys, k)
}

func (c *Cached) put(k string, v []float32) {
	if _, ok := c.data[k]; ok {
		c.data[k] = v
		c.touch(k)
		return
	}
	if len(c.data) >= c.size {
		oldest := c.keys[0]
		c.keys = c.keys[1:]
		delete(c.data, oldest)
	}
	c.keys = append(c.keys, k)
	c.data[k] = v
}
