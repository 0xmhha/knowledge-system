package evalcli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/eval/golden"
)

func newGoldenCmd() *cobra.Command {
	var (
		datasetPath string
		fixturesDir string
		splitsRaw   string
		repeats     int
		outputPath  string
	)

	cmd := &cobra.Command{
		Use:   "golden",
		Short: "Run the 50-case 4-arm multi-language golden dataset evaluation",
		RunE: func(cmd *cobra.Command, args []string) error {
			var splits []string
			for _, part := range strings.Split(splitsRaw, ",") {
				trimmed := strings.TrimSpace(part)
				if trimmed != "" {
					splits = append(splits, trimmed)
				}
			}
			if len(splits) == 0 {
				splits = []string{"all"}
			}

			runnerOutPath := ""
			if outputPath != "" && outputPath != "-" {
				runnerOutPath = outputPath
			}

			report, err := golden.RunMultiLangEval(cmd.Context(), golden.MultiLangOptions{
				DatasetPath: datasetPath,
				FixturesDir: fixturesDir,
				Splits:      splits,
				Repeats:     repeats,
				OutPath:     runnerOutPath,
			})
			if err != nil {
				return fmt.Errorf("run golden evaluation: %w", err)
			}

			if runnerOutPath == "" {
				w, closeFn, err := openOutput("")
				if err != nil {
					return err
				}
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					_ = closeFn()
					return fmt.Errorf("encode golden report: %w", err)
				}
				if err := closeFn(); err != nil {
					return err
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&datasetPath, "dataset", "eval/golden/golden-dataset-v1.json", "path to golden dataset JSON")
	cmd.Flags().StringVar(&fixturesDir, "fixtures", "eval/golden/fixtures", "path to multi-language golden fixtures directory")
	cmd.Flags().StringVar(&splitsRaw, "splits", "all", "comma-separated dataset splits to evaluate (all, dev, tune, holdout)")
	cmd.Flags().IntVar(&repeats, "repeats", 3, "number of repeats per arm")
	cmd.Flags().StringVar(&outputPath, "output", "-", "output JSON file path ('-' for stdout)")

	return cmd
}
