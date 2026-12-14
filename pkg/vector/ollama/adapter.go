package ollama

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

// DefaultEndpoint is the default Ollama API base URL.
// Override with Options.Endpoint or CKV_OLLAMA_ENDPOINT.
const DefaultEndpoint = "http://localhost:11434"

// DefaultModel is the project-wide default Ollama embedding model for
// indexing and retrieval (native 1024d, 32K context).
const DefaultModel = "qwen3-embedding:0.6b"

// RecommendedHighPrecisionModel is the recommended high-precision Ollama
// embedding model, intended to be paired with RecommendedHighPrecisionDim
// (Matryoshka 512d truncation).
const RecommendedHighPrecisionModel = "qwen3-embedding:4b"

// RecommendedHighPrecisionDim is the recommended MRL output dimension for
// RecommendedHighPrecisionModel.
const RecommendedHighPrecisionDim = 512

// DefaultTimeout bounds every request to the Ollama daemon.
const DefaultTimeout = 60 * time.Second

// DefaultMaxInputTokens is the fallback context limit for an Ollama model not
// present in the built-in catalog.
const DefaultMaxInputTokens = 8192

const (
	bgeM3ChunkBudgetBytes = 6144
	qwen3ChunkBudgetBytes = 24576
)

// Adapter implements Embedder and QueryEmbedder via Ollama's /api/embed API.
type Adapter struct {
	endpoint       string
	allowRemote    bool
	modelName      string
	modelDigest    string
	dim            int
	nativeDim      int
	targetDim      int
	queryInstruct  string
	maxInput       int
	chunkBudget    int
	runtimeOptions *embedRuntimeOptions
	client         *http.Client

	verifyTTL    time.Duration
	verifyMu     sync.Mutex
	verified     bool
	lastVerified time.Time
	now          func() time.Time
}

var _ QueryEmbedder = (*Adapter)(nil)
var _ IdentityVerifier = (*Adapter)(nil)

// Options configures the Ollama adapter.
type Options struct {
	// ObserveHTTP is optional telemetry, excluded from embedding identity.
	ObserveHTTP HTTPObserver
	// Endpoint is the Ollama API base URL (default: http://localhost:11434).
	Endpoint string
	// AllowRemote permits non-loopback Endpoint URLs (also enabled when
	// CKV_ALLOW_REMOTE_ENDPOINT=1).
	AllowRemote bool
	// ModelName is the Ollama model tag (e.g. "qwen3-embedding:0.6b").
	ModelName string
	// Timeout bounds per-request HTTP calls (default: DefaultTimeout).
	Timeout time.Duration
	// VerifyTTL caches successful internal model identity checks for this
	// duration around Embed calls. Explicit VerifyIdentity always queries live.
	VerifyTTL time.Duration
	// TargetDim (>0 and < nativeDim) enables Matryoshka L2-normalized truncation.
	TargetDim int
	// QueryPrefixPolicy is "registry" (default) or "none".
	QueryPrefixPolicy string
	// ChunkBudgetBytes (>0) overrides the model's default raw chunk byte limit.
	ChunkBudgetBytes int
}

// ValidateEndpointURL validates that rawURL uses http or https and targets a
// loopback host unless allowRemote is true or CKV_ALLOW_REMOTE_ENDPOINT=1.
func ValidateEndpointURL(rawURL string, allowRemote bool) error {
	return httpguard.ValidateEndpointURL(rawURL, allowRemote)
}

// Open pins an exact model tag and SHA-256 digest via /api/tags, then probes
// /api/embed to discover the native dimension and validate MRL TargetDim.
func Open(opts Options) (*Adapter, error) {
	endpoint := strings.TrimSpace(opts.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("CKV_OLLAMA_ENDPOINT"))
	}
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	if err := ValidateEndpointURL(endpoint, opts.AllowRemote); err != nil {
		return nil, fmt.Errorf("ollama: invalid endpoint: %w", err)
	}
	if opts.ModelName == "" {
		return nil, fmt.Errorf("ollama: model name is required (--model-name)")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	policy := opts.QueryPrefixPolicy
	if policy == "" {
		policy = "registry"
		if os.Getenv("CKV_DISABLE_QUERY_PREFIX") == "1" {
			policy = "none"
		}
	}
	if policy != "registry" && policy != "none" {
		return nil, fmt.Errorf("ollama: invalid query prefix policy %q", policy)
	}

	chunkBudget := opts.ChunkBudgetBytes
	if chunkBudget == 0 {
		if v := os.Getenv("CKV_CHUNK_BUDGET_BYTES"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("ollama: invalid CKV_CHUNK_BUDGET_BYTES %q", v)
			}
			chunkBudget = n
		}
	}
	if chunkBudget < 0 {
		return nil, fmt.Errorf("ollama: invalid chunk budget %d", chunkBudget)
	}

	queryInstruct := QueryInstruct(opts.ModelName)
	if policy == "none" {
		queryInstruct = ""
	}
	a := &Adapter{
		endpoint:       strings.TrimRight(endpoint, "/"),
		allowRemote:    opts.AllowRemote,
		modelName:      opts.ModelName,
		queryInstruct:  queryInstruct,
		maxInput:       resolveMaxInput(opts.ModelName),
		chunkBudget:    chunkBudget,
		runtimeOptions: resolveRuntimeOptions(opts.ModelName),
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("ollama: stopped after 10 redirects")
				}
				return ValidateEndpointURL(req.URL.String(), opts.AllowRemote)
			},
		},
		verifyTTL: opts.VerifyTTL,
		now:       time.Now,
	}
	if opts.ObserveHTTP != nil {
		a.client.Transport = &observedTransport{base: http.DefaultTransport, observe: opts.ObserveHTTP}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	canonicalName, digest, err := a.resolveModel(ctx)
	if err != nil {
		return nil, fmt.Errorf("ollama: model identity: %w", err)
	}
	a.modelName, a.modelDigest = canonicalName, digest
	if a.verifyTTL > 0 {
		a.verifyMu.Lock()
		a.verified = true
		a.lastVerified = a.now()
		a.verifyMu.Unlock()
	}

	vecs, err := a.Embed(ctx, []string{"dimension probe"})
	if err != nil {
		return nil, fmt.Errorf("ollama: connectivity check failed: %w", err)
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, fmt.Errorf("ollama: model %q returned empty embedding", opts.ModelName)
	}
	nativeDim := len(vecs[0])
	a.dim = nativeDim
	a.nativeDim = nativeDim

	if err := validateTargetDim(opts.ModelName, opts.TargetDim, nativeDim); err != nil {
		return nil, err
	}
	if opts.TargetDim > 0 {
		a.targetDim = opts.TargetDim
		a.dim = opts.TargetDim
	}
	if err := a.VerifyIdentity(ctx); err != nil {
		return nil, fmt.Errorf("ollama: model changed during probe: %w", err)
	}

	return a, nil
}

func (a *Adapter) httpClient() *http.Client {
	if a.client != nil {
		return a.client
	}
	return &http.Client{Timeout: DefaultTimeout}
}

// Name returns the canonical Ollama model name.
func (a *Adapter) Name() string { return a.modelName }

// Dimension returns the effective output dimension (post-MRL truncation if configured).
func (a *Adapter) Dimension() int { return a.dim }

// MaxInputTokens returns the model's context token limit.
func (a *Adapter) MaxInputTokens() int {
	if a.maxInput > 0 {
		return a.maxInput
	}
	return DefaultMaxInputTokens
}

func resolveMaxInput(modelName string) int {
	if cfg, err := LookupModel(modelName); err == nil && cfg.MaxInput > 0 {
		return cfg.MaxInput
	}
	return DefaultMaxInputTokens
}

func resolveRuntimeOptions(modelName string) *embedRuntimeOptions {
	if strings.SplitN(modelName, ":", 2)[0] == "bge-m3" {
		return &embedRuntimeOptions{NumCtx: 8192, NumBatch: 8192}
	}
	return nil
}

// Identity returns the pinned EmbeddingIdentity for this adapter.
func (a *Adapter) Identity() EmbeddingIdentity {
	queryTransform := "raw:v1"
	if a.queryInstruct != "" {
		sum := sha256.Sum256([]byte(a.queryInstruct))
		queryTransform = "qwen3-instruct:v1:sha256:" + hex.EncodeToString(sum[:])
	}
	method := "native:v1"
	if a.targetDim > 0 {
		method = "mrl-prefix-l2:v1"
	}
	return EmbeddingIdentity{
		Provider:             "ollama",
		Model:                a.modelName,
		Dim:                  a.dim,
		Version:              2,
		ModelDigest:          a.modelDigest,
		NativeDim:            a.nativeDim,
		DimensionMethod:      method,
		PassageTransform:     "raw:v1",
		QueryTransform:       queryTransform,
		TruncatePolicy:       "budget-truncate:v1",
		RuntimeContextTokens: a.runtimeContextTokens(),
		RuntimeBatchTokens:   a.runtimeBatchTokens(),
		ChunkBudgetBytes:     a.chunkBudgetBytes(),
	}
}

func (a *Adapter) chunkBudgetBytes() int {
	if a.chunkBudget > 0 {
		return a.chunkBudget
	}
	switch strings.SplitN(a.modelName, ":", 2)[0] {
	case "bge-m3":
		return bgeM3ChunkBudgetBytes
	case "qwen3-embedding":
		return qwen3ChunkBudgetBytes
	default:
		return 0
	}
}

func (a *Adapter) safeInputByteLimit() int {
	if budget := a.chunkBudgetBytes(); budget > 0 {
		return budget
	}
	return a.MaxInputTokens() * 3 / 4
}

func (a *Adapter) prepareBatch(batch []string) ([]string, bool) {
	limit := a.safeInputByteLimit()
	if limit <= 0 {
		return batch, false
	}
	var guarded []string
	for i, text := range batch {
		if len(text) <= limit {
			continue
		}
		if guarded == nil {
			guarded = make([]string, len(batch))
			copy(guarded, batch)
		}
		guarded[i] = truncateUTF8(text, limit)
	}
	if guarded == nil {
		return batch, false
	}
	return guarded, true
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (a *Adapter) runtimeContextTokens() int {
	if a.runtimeOptions != nil {
		return a.runtimeOptions.NumCtx
	}
	return 0
}

func (a *Adapter) runtimeBatchTokens() int {
	if a.runtimeOptions != nil {
		return a.runtimeOptions.NumBatch
	}
	return 0
}

// Close releases resources held by the adapter.
func (a *Adapter) Close() error { return nil }

// Embed calls Ollama's /api/embed endpoint with batch input.
func (a *Adapter) Embed(ctx context.Context, batch []string) ([][]float32, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	if err := ValidateEndpointURL(a.endpoint, a.allowRemote); err != nil {
		return nil, fmt.Errorf("ollama: invalid endpoint: %w", err)
	}
	if a.modelDigest != "" {
		if err := a.verifyIdentityForEmbed(ctx); err != nil {
			return nil, err
		}
	}

	guardedBatch, allowTruncate := a.prepareBatch(batch)
	reqBody := embedRequest{
		Model:    a.modelName,
		Input:    guardedBatch,
		Truncate: allowTruncate,
		Options:  a.runtimeOptions,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("ollama: marshal request: %w", err)
	}

	url := a.endpoint + "/api/embed"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("ollama: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama: HTTP request to %s failed: %w", req.URL.Redacted(), err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama: HTTP %d from embedding endpoint", resp.StatusCode)
	}

	const maxEmbedResponseBytes = 64 << 20
	var result embedResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEmbedResponseBytes)).Decode(&result); err != nil {
		return nil, fmt.Errorf("ollama: decode response: %w", err)
	}

	if len(result.Embeddings) != len(batch) {
		return nil, fmt.Errorf("ollama: embedding count mismatch: got %d for %d inputs from %s",
			len(result.Embeddings), len(batch), req.URL.Redacted())
	}
	if a.modelDigest != "" && result.Model != a.modelName {
		return nil, fmt.Errorf("ollama: embedding response model mismatch: expected %q, got %q", a.modelName, result.Model)
	}
	for i, vec := range result.Embeddings {
		if len(vec) == 0 || (a.nativeDim > 0 && len(vec) != a.nativeDim) {
			return nil, fmt.Errorf("ollama: embedding %d dimension mismatch: got %d, expected %d", i, len(vec), a.nativeDim)
		}
		for _, v := range vec {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return nil, fmt.Errorf("ollama: embedding %d contains a non-finite value", i)
			}
		}
	}

	if a.targetDim > 0 {
		for i := range result.Embeddings {
			result.Embeddings[i] = truncateNormalize(result.Embeddings[i], a.targetDim)
		}
	}
	if a.modelDigest != "" {
		if err := a.verifyIdentityForEmbed(ctx); err != nil {
			return nil, err
		}
	}

	return result.Embeddings, nil
}

// EmbedQuery embeds retrieval queries, wrapping asymmetric models in their
// configured instruction prompt while leaving passages raw.
func (a *Adapter) EmbedQuery(ctx context.Context, queries []string) ([][]float32, error) {
	if a.queryInstruct == "" || len(queries) == 0 {
		return a.Embed(ctx, queries)
	}
	wrapped := make([]string, len(queries))
	for i, q := range queries {
		wrapped[i] = qwen3QueryText(a.queryInstruct, q)
	}
	return a.Embed(ctx, wrapped)
}

func qwen3QueryText(instruct, query string) string {
	return "Instruct: " + instruct + "\nQuery: " + query
}

func validateTargetDim(modelName string, targetDim, nativeDim int) error {
	if targetDim <= 0 {
		return nil
	}
	if targetDim > nativeDim {
		return fmt.Errorf("ollama: target dim %d exceeds model %q native dim %d",
			targetDim, modelName, nativeDim)
	}
	if known := KnownDims(modelName); len(known) > 0 && !slices.Contains(known, targetDim) {
		return fmt.Errorf("ollama: --embed-dim %d is not a supported truncation dim for %q; use one of %v",
			targetDim, modelName, known)
	}
	return nil
}

// TruncateNormalize returns the first dim components of v, re-normalized to
// unit L2 length (Matryoshka Representation Learning). Values dim <= 0 or
// dim >= len(v) return v unchanged.
func TruncateNormalize(v []float32, dim int) []float32 {
	return truncateNormalize(v, dim)
}

func truncateNormalize(v []float32, dim int) []float32 {
	if dim <= 0 || dim >= len(v) {
		return v
	}
	out := make([]float32, dim)
	var sum float64
	for i := 0; i < dim; i++ {
		out[i] = v[i]
		sum += float64(v[i]) * float64(v[i])
	}
	if sum > 0 {
		inv := float32(1.0 / math.Sqrt(sum))
		for i := range out {
			out[i] *= inv
		}
	}
	return out
}

type embedRequest struct {
	Model    string               `json:"model"`
	Input    []string             `json:"input"`
	Truncate bool                 `json:"truncate"`
	Options  *embedRuntimeOptions `json:"options,omitempty"`
}

type embedRuntimeOptions struct {
	NumCtx   int `json:"num_ctx"`
	NumBatch int `json:"num_batch"`
}

type embedResponse struct {
	Model      string      `json:"model"`
	Embeddings [][]float32 `json:"embeddings"`
}

var digestPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func (a *Adapter) resolveModel(ctx context.Context) (string, string, error) {
	if err := ValidateEndpointURL(a.endpoint, a.allowRemote); err != nil {
		return "", "", fmt.Errorf("invalid endpoint: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.endpoint+"/api/tags", nil)
	if err != nil {
		return "", "", err
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("model list unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("model list HTTP %d", resp.StatusCode)
	}
	var tags struct {
		Models []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&tags); err != nil {
		return "", "", fmt.Errorf("invalid model list: %w", err)
	}
	var name, digest string
	for _, model := range tags.Models {
		if model.Name != a.modelName && (model.Name != a.modelName+":latest" || strings.Contains(a.modelName, ":")) {
			continue
		}
		if name != "" {
			return "", "", fmt.Errorf("ambiguous model name %q", a.modelName)
		}
		name, digest = model.Name, model.Digest
	}
	if name == "" {
		return "", "", fmt.Errorf("model %q not found", a.modelName)
	}
	if !digestPattern.MatchString(digest) {
		return "", "", fmt.Errorf("model %q has no valid SHA-256 digest", name)
	}
	return name, strings.ToLower(digest), nil
}

// VerifyIdentity queries /api/tags live and ensures the model tag and digest
// still match the pinned identity.
func (a *Adapter) VerifyIdentity(ctx context.Context) error {
	return a.verifyIdentity(ctx, true)
}

func (a *Adapter) verifyIdentityForEmbed(ctx context.Context) error {
	return a.verifyIdentity(ctx, a.verifyTTL <= 0)
}

func (a *Adapter) verifyIdentity(ctx context.Context, bypassTTL bool) error {
	if a.modelDigest == "" {
		return fmt.Errorf("ollama: model digest is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	a.verifyMu.Lock()
	defer a.verifyMu.Unlock()

	nowFn := a.now
	if nowFn == nil {
		nowFn = time.Now
	}
	if !bypassTTL && a.verifyTTL > 0 && a.verified && nowFn().Sub(a.lastVerified) < a.verifyTTL {
		return nil
	}

	name, digest, err := a.resolveModel(ctx)
	if err != nil {
		a.verified = false
		return fmt.Errorf("ollama: verify model identity: %w", err)
	}
	if name != a.modelName || digest != a.modelDigest {
		a.verified = false
		return fmt.Errorf("ollama: model_changed: model digest changed; reindex required")
	}
	a.verified = true
	a.lastVerified = nowFn()
	return nil
}
