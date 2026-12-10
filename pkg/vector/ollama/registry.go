package ollama

import (
	"fmt"
	"sort"
)

// qwen3CodeInstruct is the query-side task description for Qwen3-Embedding on
// software engineering corpora. Queries are wrapped with
// "Instruct: {task}\nQuery: {q}" while passages are embedded raw.
const qwen3CodeInstruct = "Given a software engineering question in any language (Korean, Japanese, Chinese, or English), retrieve the most relevant source code symbols, design rationales, ADRs, incident causes, and git history."

// ModelConfig captures static metadata for known embedding models used by the
// Pure-Go Ollama adapter (context window, MRL ladder, asymmetric query prefix).
type ModelConfig struct {
	Name          string
	Dim           int
	MaxInput      int
	Normalize     string
	QueryInstruct string
	KnownDims     []int
}

var modelCatalog = map[string]ModelConfig{
	"bge-large-en-v1.5": {
		Name:      "bge-large-en-v1.5",
		Dim:       1024,
		MaxInput:  512,
		Normalize: "l2",
	},
	"bge-m3": {
		Name:      "bge-m3",
		Dim:       1024,
		MaxInput:  8192,
		Normalize: "l2",
	},
	"embeddinggemma-300m": {
		Name:      "embeddinggemma-300m",
		Dim:       768,
		MaxInput:  2048,
		Normalize: "l2",
	},
	"bge-code-v1": {
		Name:      "bge-code-v1",
		Dim:       1536,
		MaxInput:  32768,
		Normalize: "l2",
	},
	"qwen3-embedding:0.6b": {
		Name:          "qwen3-embedding:0.6b",
		Dim:           1024,
		MaxInput:      32768,
		Normalize:     "l2",
		QueryInstruct: qwen3CodeInstruct,
		KnownDims:     []int{256, 512, 1024},
	},
	"qwen3-embedding:4b": {
		Name:          "qwen3-embedding:4b",
		Dim:           2560,
		MaxInput:      32768,
		Normalize:     "l2",
		QueryInstruct: qwen3CodeInstruct,
		KnownDims:     []int{512, 1024, 2560},
	},
	"qwen3-embedding:8b": {
		Name:          "qwen3-embedding:8b",
		Dim:           4096,
		MaxInput:      32768,
		Normalize:     "l2",
		QueryInstruct: qwen3CodeInstruct,
		KnownDims:     []int{512, 1024, 2048, 4096},
	},
	"snowflake-arctic-embed2": {
		Name:      "snowflake-arctic-embed2",
		Dim:       1024,
		MaxInput:  8192,
		Normalize: "l2",
		KnownDims: []int{256, 1024},
	},
}

// LookupModel returns the registered metadata for name or an error if unknown.
func LookupModel(name string) (ModelConfig, error) {
	cfg, ok := modelCatalog[name]
	if !ok {
		return ModelConfig{}, fmt.Errorf("unknown model %q (known: %v)", name, ModelNames())
	}
	return cfg, nil
}

// ModelNames returns the sorted list of registered model names.
func ModelNames() []string {
	names := make([]string, 0, len(modelCatalog))
	for k := range modelCatalog {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// KnownDims returns a copy of the standard MRL truncation dimensions for
// modelName (ascending, native dim last), or nil when no ladder is defined.
func KnownDims(modelName string) []int {
	cfg, err := LookupModel(modelName)
	if err != nil || len(cfg.KnownDims) == 0 {
		return nil
	}
	out := make([]int, len(cfg.KnownDims))
	copy(out, cfg.KnownDims)
	return out
}

// QueryInstruct returns a model's asymmetric query-side task instruction, or
// "" when the model embeds queries and passages symmetrically.
func QueryInstruct(modelName string) string {
	cfg, err := LookupModel(modelName)
	if err != nil {
		return ""
	}
	return cfg.QueryInstruct
}
