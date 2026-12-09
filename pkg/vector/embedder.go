package vector

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	// DefaultDims is the default embedding dimensionality for LocalHashEmbedder.
	DefaultDims = 256

	// DefaultOllamaEndpoint is the default local Ollama HTTP API address.
	DefaultOllamaEndpoint = "http://127.0.0.1:11434"

	// DefaultOllamaModel is the default Ollama embedding model.
	DefaultOllamaModel = "qwen3-embedding:0.6b"

	// RecommendedHighPrecisionModel is the recommended high-precision Ollama
	// embedding model, paired with RecommendedHighPrecisionDim (MRL 512d).
	RecommendedHighPrecisionModel = "qwen3-embedding:4b"

	// RecommendedHighPrecisionDim is the MRL truncation dimension for
	// RecommendedHighPrecisionModel.
	RecommendedHighPrecisionDim = 512

	// DefaultOllamaTimeout bounds each HTTP /api/embed request.
	DefaultOllamaTimeout = 60 * time.Second

	// DefaultOllamaCacheSize is the default LRU embedding cache capacity.
	DefaultOllamaCacheSize = 2048

	// defaultQwen3QueryInstruct is prepended to queries for asymmetric Qwen3 models.
	defaultQwen3QueryInstruct = "Given a software engineering question in any language (Korean, Japanese, Chinese, or English), retrieve the most relevant source code symbols, design rationales, ADRs, incident causes, and git history."
)

// ---------------------------------------------------------------------------
// LocalHashEmbedder (offline Pure-Go deterministic embedder)
// ---------------------------------------------------------------------------

// LocalHashEmbedder is a zero-external-service deterministic embedder using
// signed feature hashing over code-aware tokens, character 3-grams, and
// Hangul/CJK n-grams, L2-normalized to unit length.
type LocalHashEmbedder struct {
	dims int
}

var _ spi.QueryEmbedder = (*LocalHashEmbedder)(nil)

// NewLocalHashEmbedder constructs a LocalHashEmbedder with the given
// dimensionality (defaults to DefaultDims=256 when dims <= 0).
func NewLocalHashEmbedder(dims int) *LocalHashEmbedder {
	if dims <= 0 {
		dims = DefaultDims
	}
	return &LocalHashEmbedder{dims: dims}
}

// ModelName returns the deterministic embedder identifier.
func (e *LocalHashEmbedder) ModelName() string {
	return fmt.Sprintf("local-hash-%d", e.dims)
}

// Dims returns the output vector dimensionality.
func (e *LocalHashEmbedder) Dims() int {
	return e.dims
}

// Embed encodes text into an L2-normalized float32 vector of length e.Dims().
func (e *LocalHashEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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

		if len(subs) > 1 {
			emitRuneNGrams(vec, runes, 3, 0.75)
			if hasCJK {
				emitRuneNGrams(vec, runes, 2, 0.70)
			}
		}
	}

	L2Normalize(vec)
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

// EmbedQuery implements spi.QueryEmbedder (symmetric for LocalHashEmbedder).
func (e *LocalHashEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	return e.Embed(ctx, query)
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

// ---------------------------------------------------------------------------
// OllamaEmbedder (100% Pure-Go net/http /api/embed client with MRL & LRU cache)
// ---------------------------------------------------------------------------

// OllamaOption configures an OllamaEmbedder.
type OllamaOption func(*OllamaEmbedder)

// WithEndpoint sets the Ollama HTTP base URL (default DefaultOllamaEndpoint).
func WithEndpoint(endpoint string) OllamaOption {
	return func(e *OllamaEmbedder) {
		if trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/"); trimmed != "" {
			e.endpoint = trimmed
		}
	}
}

// WithModel sets the Ollama embedding model tag (default DefaultOllamaModel).
func WithModel(model string) OllamaOption {
	return func(e *OllamaEmbedder) {
		if trimmed := strings.TrimSpace(model); trimmed != "" {
			e.model = trimmed
			e.instructSet = false
		}
	}
}

// WithDim configures Matryoshka Representation Learning (MRL) truncation to dim
// followed by L2 renormalization. Values <= 0 preserve the model's native dim.
func WithDim(dim int) OllamaOption {
	return func(e *OllamaEmbedder) {
		if dim > 0 {
			e.dim = dim
		}
	}
}

// WithTimeout sets the HTTP client timeout (default DefaultOllamaTimeout).
func WithTimeout(timeout time.Duration) OllamaOption {
	return func(e *OllamaEmbedder) {
		if timeout > 0 {
			e.timeout = timeout
		}
	}
}

// WithCacheSize sets the in-memory LRU cache capacity (default DefaultOllamaCacheSize).
// Values < 0 disable caching.
func WithCacheSize(size int) OllamaOption {
	return func(e *OllamaEmbedder) {
		e.cacheSize = size
		e.cacheSet = true
	}
}

// WithQueryInstruction sets an explicit asymmetric query instruction prefix
// (formatted as "Instruct: <instruct>\nQuery: <query>"). Passing "" disables
// the prefix.
func WithQueryInstruction(instruct string) OllamaOption {
	return func(e *OllamaEmbedder) {
		e.queryInstruct = instruct
		e.instructSet = true
	}
}

// WithHTTPClient injects a custom *http.Client for /api/embed calls.
func WithHTTPClient(client *http.Client) OllamaOption {
	return func(e *OllamaEmbedder) {
		if client != nil {
			e.client = client
		}
	}
}

// OllamaEmbedder calls Ollama's /api/embed endpoint over Pure-Go net/http with
// MRL dimension truncation, L2 renormalization, asymmetric Qwen3 query
// instruction support, and a thread-safe LRU cache.
type OllamaEmbedder struct {
	endpoint      string
	model         string
	dim           int
	timeout       time.Duration
	cacheSize     int
	cacheSet      bool
	queryInstruct string
	instructSet   bool
	client        *http.Client

	dimMu       sync.RWMutex
	observedDim int
	cache       *embedLRU
}

var _ spi.QueryEmbedder = (*OllamaEmbedder)(nil)

// NewOllamaEmbedder constructs a Pure-Go Ollama /api/embed client with the given
// functional options.
func NewOllamaEmbedder(opts ...OllamaOption) *OllamaEmbedder {
	e := &OllamaEmbedder{
		endpoint:  DefaultOllamaEndpoint,
		model:     DefaultOllamaModel,
		timeout:   DefaultOllamaTimeout,
		cacheSize: DefaultOllamaCacheSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if !e.cacheSet {
		e.cacheSize = DefaultOllamaCacheSize
	}
	if !e.instructSet && isQwen3EmbeddingModel(e.model) {
		e.queryInstruct = defaultQwen3QueryInstruct
	}
	if e.client == nil {
		e.client = &http.Client{Timeout: e.timeout}
	}
	if e.cacheSize > 0 {
		e.cache = newEmbedLRU(e.cacheSize)
	}
	return e
}

// ModelName returns the configured Ollama model tag.
func (e *OllamaEmbedder) ModelName() string {
	return e.model
}

// Dims returns the configured MRL dimension, observed dimension, or known
// native dimension for standard models.
func (e *OllamaEmbedder) Dims() int {
	if e.dim > 0 {
		return e.dim
	}
	e.dimMu.RLock()
	obs := e.observedDim
	e.dimMu.RUnlock()
	if obs > 0 {
		return obs
	}
	return knownNativeModelDim(e.model)
}

// CacheStats returns the LRU cache hit, miss, and current entry counts.
func (e *OllamaEmbedder) CacheStats() (hits, misses, size int) {
	if e.cache == nil {
		return 0, 0, 0
	}
	return e.cache.stats()
}

// Embed encodes a single passage into an L2-normalized float32 vector.
func (e *OllamaEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.embedBatchInternal(ctx, []string{text}, false)
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("vector.OllamaEmbedder: expected 1 vector, got %d", len(vecs))
	}
	return vecs[0], nil
}

// EmbedBatch encodes a slice of passages into L2-normalized float32 vectors.
func (e *OllamaEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	return e.embedBatchInternal(ctx, texts, false)
}

// EmbedQuery encodes a retrieval query using the model's asymmetric query
// instruction (for Qwen3-Embedding models) and L2-normalizes the output.
func (e *OllamaEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	vecs, err := e.embedBatchInternal(ctx, []string{query}, true)
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("vector.OllamaEmbedder: expected 1 query vector, got %d", len(vecs))
	}
	return vecs[0], nil
}

func (e *OllamaEmbedder) embedBatchInternal(ctx context.Context, texts []string, isQuery bool) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	inputs := make([]string, len(texts))
	mode := "passage"
	if isQuery && e.queryInstruct != "" {
		mode = "query"
		for i, t := range texts {
			inputs[i] = "Instruct: " + e.queryInstruct + "\nQuery: " + t
		}
	} else {
		copy(inputs, texts)
	}

	out := make([][]float32, len(inputs))
	var missIdx []int
	var missTexts []string
	var missKeys []string

	for i, text := range inputs {
		key := fmt.Sprintf("%s|%d|%s|%s", e.model, e.dim, mode, text)
		if e.cache != nil {
			if cached, ok := e.cache.get(key); ok {
				out[i] = cached
				continue
			}
		}
		missIdx = append(missIdx, i)
		missTexts = append(missTexts, text)
		missKeys = append(missKeys, key)
	}

	if len(missTexts) == 0 {
		return out, nil
	}

	vecs, err := e.callEmbedAPI(ctx, missTexts)
	if err != nil {
		return nil, err
	}
	for j, idx := range missIdx {
		proc := e.postProcess(vecs[j])
		out[idx] = proc
		if e.cache != nil {
			e.cache.put(missKeys[j], proc)
		}
	}
	return out, nil
}

type ollamaEmbedRequest struct {
	Model    string   `json:"model"`
	Input    []string `json:"input"`
	Truncate bool     `json:"truncate"`
}

type ollamaEmbedResponse struct {
	Model      string      `json:"model"`
	Embeddings [][]float32 `json:"embeddings"`
}

func (e *OllamaEmbedder) callEmbedAPI(ctx context.Context, inputs []string) ([][]float32, error) {
	payload, err := json.Marshal(ollamaEmbedRequest{
		Model:    e.model,
		Input:    inputs,
		Truncate: true,
	})
	if err != nil {
		return nil, fmt.Errorf("vector.OllamaEmbedder: marshal request: %w", err)
	}

	url := e.endpoint + "/api/embed"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("vector.OllamaEmbedder: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vector.OllamaEmbedder: HTTP POST %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("vector.OllamaEmbedder: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return nil, fmt.Errorf("vector.OllamaEmbedder: HTTP %d: %s", resp.StatusCode, msg)
	}

	var parsed ollamaEmbedResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("vector.OllamaEmbedder: decode response: %w", err)
	}
	if len(parsed.Embeddings) != len(inputs) {
		return nil, fmt.Errorf("vector.OllamaEmbedder: got %d embeddings for %d inputs", len(parsed.Embeddings), len(inputs))
	}
	for i, vec := range parsed.Embeddings {
		if len(vec) == 0 {
			return nil, fmt.Errorf("vector.OllamaEmbedder: empty embedding at index %d", i)
		}
		for _, v := range vec {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return nil, fmt.Errorf("vector.OllamaEmbedder: non-finite value at index %d", i)
			}
		}
	}

	e.dimMu.Lock()
	if e.observedDim == 0 && len(parsed.Embeddings[0]) > 0 {
		if e.dim > 0 && e.dim < len(parsed.Embeddings[0]) {
			e.observedDim = e.dim
		} else {
			e.observedDim = len(parsed.Embeddings[0])
		}
	}
	e.dimMu.Unlock()

	return parsed.Embeddings, nil
}

func (e *OllamaEmbedder) postProcess(v []float32) []float32 {
	if len(v) == 0 {
		return nil
	}
	if e.dim > 0 && e.dim < len(v) {
		return TruncateMRL(v, e.dim)
	}
	out := make([]float32, len(v))
	copy(out, v)
	L2Normalize(out)
	return out
}

func isQwen3EmbeddingModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "qwen3-embedding")
}

func knownNativeModelDim(model string) int {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "qwen3-embedding:0.6b", "bge-m3", "snowflake-arctic-embed2":
		return 1024
	case "qwen3-embedding:4b":
		return 2560
	case "qwen3-embedding:8b":
		return 4096
	default:
		return 0
	}
}

type lruEntry struct {
	key string
	vec []float32
}

type embedLRU struct {
	mu     sync.Mutex
	cap    int
	items  map[string]*list.Element
	order  *list.List
	hits   int
	misses int
}

func newEmbedLRU(capacity int) *embedLRU {
	return &embedLRU{
		cap:   capacity,
		items: make(map[string]*list.Element, capacity),
		order: list.New(),
	}
}

func (c *embedLRU) get(key string) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, false
	}
	c.hits++
	c.order.MoveToFront(el)
	src := el.Value.(*lruEntry).vec
	cp := make([]float32, len(src))
	copy(cp, src)
	return cp, true
}

func (c *embedLRU) put(key string, vec []float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]float32, len(vec))
	copy(cp, vec)
	if el, ok := c.items[key]; ok {
		el.Value.(*lruEntry).vec = cp
		c.order.MoveToFront(el)
		return
	}
	if c.order.Len() >= c.cap {
		oldest := c.order.Back()
		if oldest != nil {
			c.order.Remove(oldest)
			delete(c.items, oldest.Value.(*lruEntry).key)
		}
	}
	el := c.order.PushFront(&lruEntry{key: key, vec: cp})
	c.items[key] = el
}

func (c *embedLRU) stats() (hits, misses, size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.order.Len()
}
