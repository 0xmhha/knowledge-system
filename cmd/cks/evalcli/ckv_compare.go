package evalcli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/eval/ckvgolden"
	"github.com/0xmhha/knowledge-system/pkg/vector/embed/ollama"
)

func newCKVCompareCmd() *cobra.Command {
	var (
		datasetPath  string
		splitsRaw    string
		armsRaw      string
		embedder     string
		ollamaModel  string
		embedDim     int
		ollamaURL    string
		enableRerank bool
		outputPath   string
		format       string
	)

	cmd := &cobra.Command{
		Use:   "ckv-compare",
		Short: "Run the 60-case multi-domain 6-Arm CKV/CKS golden benchmark comparator",
		RunE: func(cmd *cobra.Command, args []string) error {
			splits, err := ckvgolden.ParseSplits(splitsRaw)
			if err != nil {
				return err
			}

			var arms []string
			for _, part := range strings.Split(armsRaw, ",") {
				trimmed := strings.TrimSpace(part)
				if trimmed != "" {
					arms = append(arms, trimmed)
				}
			}

			report, err := ckvgolden.RunCompare(cmd.Context(), ckvgolden.CompareOptions{
				DatasetPath:  datasetPath,
				Splits:       splits,
				Arms:         arms,
				Embedder:     embedder,
				OllamaModel:  ollamaModel,
				OllamaURL:    ollamaURL,
				EmbedDim:     embedDim,
				EnableRerank: enableRerank,
			})
			if err != nil {
				return fmt.Errorf("run ckv-compare: %w", err)
			}

			outFile := outputPath
			if outFile == "-" {
				outFile = ""
			}
			w, closeFn, err := openOutput(outFile)
			if err != nil {
				return fmt.Errorf("open output: %w", err)
			}
			defer func() { _ = closeFn() }()

			switch strings.ToLower(strings.TrimSpace(format)) {
			case "json":
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return fmt.Errorf("encode ckv-compare report: %w", err)
				}
			case "markdown", "md", "":
				if _, err := fmt.Fprint(w, ckvgolden.FormatMarkdownTable(report)); err != nil {
					return fmt.Errorf("write markdown report: %w", err)
				}
			default:
				return fmt.Errorf("unknown --format %q (want json or markdown)", format)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&datasetPath, "dataset", "eval/ckvgolden/ckv-golden-v1.json", "path to ckv-golden-v1.json dataset")
	cmd.Flags().StringVar(&splitsRaw, "splits", "dev+tune", "splits to evaluate (dev, tune, holdout, dev+tune, all)")
	cmd.Flags().StringVar(&armsRaw, "arms", "all", "comma-separated arms to run (all, arm0_grep, arm1_fts, arm2_dense, arm3_baseline, arm4_ckv_v2, arm5_cks_v2)")
	cmd.Flags().StringVar(&embedder, "embedder", "hash", "dense embedder backend (hash|ollama)")
	cmd.Flags().StringVar(&ollamaModel, "ollama-model", ollama.DefaultModel, "Ollama model name when --embedder=ollama (default: qwen3-embedding:0.6b; recommended high-precision: qwen3-embedding:4b with --embed-dim 512)")
	cmd.Flags().IntVar(&embedDim, "embed-dim", 0, "optional embedding dimension (MRL truncation for Ollama, e.g. 512 for qwen3-embedding:4b, or dim for hash)")
	cmd.Flags().StringVar(&ollamaURL, "ollama-url", "", "Ollama API endpoint URL (empty = default/CKV_OLLAMA_ENDPOINT)")
	cmd.Flags().BoolVar(&enableRerank, "rerank", false, "enable CrossFeatureReranker on arm4_ckv_v2 and arm5_cks_v2")
	cmd.Flags().StringVar(&outputPath, "output", "-", "output file path ('-' for stdout)")
	cmd.Flags().StringVar(&format, "format", "markdown", "output format (json|markdown)")

	return cmd
}
