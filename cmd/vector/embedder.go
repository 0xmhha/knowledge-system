package main

import (
	"errors"
	"fmt"

	"github.com/0xmhha/knowledge-system/internal/vector/embed/bgeonnx"
	"github.com/0xmhha/knowledge-system/internal/vector/embed/coreml"
	"github.com/0xmhha/knowledge-system/internal/vector/embed/mock"
	"github.com/0xmhha/knowledge-system/pkg/vector/embed/cache"
	"github.com/0xmhha/knowledge-system/pkg/vector/embed/ollama"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

// resolveEmbedder picks the embedder backend for build/query/mcp/eval
// from the per-command --embedder flag. ollama/qwen3-embedding:0.6b is the
// default (recommended high-precision: qwen3-embedding:4b with --embed-dim=512)
// — requires a running `ollama serve` with the model pulled. mock works
// with no system dependencies and matches the eval baseline.
// bgeonnx requires the model + libonnxruntime; see docs/d1-onnx-poc.md.
//
// modelDir is the user-supplied --model-dir (passed through to bgeonnx).
// Empty modelDir lets bgeonnx fall back to its conventional cache
// location (~/.cache/ckv/models/<name>).
func resolveEmbedder(name, modelDir string) (types.Embedder, func(), error) {
	if err := cache.ValidateSize(globalFlags.embeddingCacheEntries); err != nil {
		return nil, func() {}, err
	}
	emb, cleanup, err := resolveUncachedEmbedder(name, modelDir)
	if err != nil || globalFlags.embeddingCacheEntries == 0 {
		return emb, cleanup, err
	}
	return cache.New(emb, globalFlags.embeddingCacheEntries), cleanup, nil
}

func resolveUncachedEmbedder(name, modelDir string) (types.Embedder, func(), error) {
	noop := func() {}
	switch name {
	case "", "mock":
		return mock.Default(), noop, nil
	case "bgeonnx":
		// Forward --model-name so `--embedder=bgeonnx --model-name=X` selects X
		// (registry lookup); empty falls back to bgeonnx's default. Mirrors the
		// ollama case below, which already forwards globalFlags.modelName.
		a, err := bgeonnx.Open(bgeonnx.Options{ModelDir: modelDir, ModelName: globalFlags.modelName})
		if err != nil {
			return nil, noop, fmt.Errorf("embedder bgeonnx: %w", err)
		}
		return a, func() { _ = a.Close() }, nil
	case "coreml":
		if !coreml.Available() {
			return nil, noop, fmt.Errorf("embedder coreml: requires macOS, CGO, and a build with the tokenizers tag")
		}
		opts, err := coreMLOptions(modelDir, globalFlags.modelName, globalFlags.coreMLTokenizer, globalFlags.coreMLMaxSeq, globalFlags.embedDim)
		if err != nil {
			return nil, noop, err
		}
		a, err := coreml.Open(opts)
		if err != nil {
			return nil, noop, fmt.Errorf("embedder coreml: %w", err)
		}
		return a, func() { _ = a.Close() }, nil
	case "ollama":
		modelName := globalFlags.modelName
		if modelName == "" {
			modelName = ollama.DefaultModel
		}
		a, err := ollama.Open(ollama.Options{ModelName: modelName, TargetDim: globalFlags.embedDim, QueryPrefixPolicy: globalFlags.queryPrefixPolicy})
		if err != nil {
			return nil, noop, fmt.Errorf("embedder ollama: %w", err)
		}
		return a, func() { _ = a.Close() }, nil
	default:
		return nil, noop, errors.New("unknown --embedder " + name + " (supported: mock, bgeonnx, ollama, coreml)")
	}
}
