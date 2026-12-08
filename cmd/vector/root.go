package main

import (
	"github.com/spf13/cobra"
)

// Version is set via -ldflags at build time. Default "dev" works for `go run`.
var Version = "dev"

// rootFlags holds CLI flags that apply to every subcommand. They are
// set via PersistentFlags so any leaf command can read them.
type rootFlags struct {
	noFootprint           bool
	embedder              string // mock | bgeonnx | ollama | coreml
	modelDir              string // override default model cache directory
	modelName             string // model name for backends that support multiple models (ollama)
	coreMLTokenizer       string
	coreMLMaxSeq          int
	embedDim              int    // >0 → MRL-truncate ollama embeddings to this dimension (0 = native)
	queryPrefixPolicy     string // registry | none
	logLevel              string // debug | info | warn | error; empty → $CKV_LOG_LEVEL → info
	profile               string // path to write profile.json on Close (empty = disabled)
	embeddingCacheEntries int    // process-local LRU; zero disables
}

var globalFlags rootFlags

func newRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "ckv",
		Short:         "Code Knowledge Vector — semantic code retrieval over your repo",
		Long:          rootLong,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}

	cmd.PersistentFlags().BoolVar(&globalFlags.noFootprint, "no-footprint", false,
		"disable the JSONL footprint log written to <out>/footprint.jsonl")
	cmd.PersistentFlags().StringVar(&globalFlags.embedder, "embedder", "ollama",
		"embedder backend: mock | bgeonnx | ollama | coreml")
	cmd.PersistentFlags().StringVar(&globalFlags.coreMLTokenizer, "coreml-tokenizer", "", "CoreML tokenizer.json override (default beside the selected model)")
	cmd.PersistentFlags().IntVar(&globalFlags.coreMLMaxSeq, "coreml-max-seq", 512, "CoreML exported sequence length (positive; must match the model)")
	cmd.PersistentFlags().StringVar(&globalFlags.modelDir, "model-dir", "",
		"override the model cache directory")
	cmd.PersistentFlags().StringVar(&globalFlags.modelName, "model-name", "",
		"model name (for ollama: default qwen3-embedding:0.6b, recommended high-precision qwen3-embedding:4b with --embed-dim=512, also bge-m3; for bgeonnx: overrides default; CoreML requires an explicit registered CLS model)")
	cmd.PersistentFlags().IntVar(&globalFlags.embedDim, "embed-dim", 0,
		"MRL-truncate ollama embeddings to this dimension (0 = model native; recommended high-precision: 512 with qwen3-embedding:4b; supported — qwen3:4b 512|1024|2560, qwen3:0.6b 256|512|1024)")
	cmd.PersistentFlags().StringVar(&globalFlags.queryPrefixPolicy, "query-prefix-policy", "registry",
		"Ollama query transformation: registry | none (recorded in embedding identity)")
	cmd.PersistentFlags().StringVar(&globalFlags.logLevel, "log-level", "",
		"slog minimum level: debug | info | warn | error (default info; falls back to $CKV_LOG_LEVEL)")
	cmd.PersistentFlags().StringVar(&globalFlags.profile, "profile", "",
		"write per-event latency profile (count + p50/p95/sum ms) to this path on exit; empty = disabled")
	cmd.PersistentFlags().IntVar(&globalFlags.embeddingCacheEntries, "embedding-cache-entries", 0,
		"process-local embedding LRU entries (0 disables; maximum 65536)")

	cmd.AddCommand(
		newBuildCmd(),
		newIdentityCmd(),
		newReindexCmd(),
		newPromoteCmd(),
		newQueryCmd(),
		newMCPCmd(),
		newFreshnessCmd(),
		newModelCmd(),
		newEvalCmd(),
		newGlossaryCmd(),
		newMigrateCmd(),
	)

	return cmd
}

const rootLong = `ckv indexes a code repository as embedding vectors and serves semantic
search over CLI and MCP. Designed to be paired with code-knowledge-graph (CKG)
for hybrid retrieval.

Quickstart:
  ckv build --src=. --out=./ckv-data
  ckv query "connection pool initialization"
  ckv mcp
`
