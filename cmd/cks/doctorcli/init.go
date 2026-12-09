package doctorcli

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type InitResult struct {
	Engine     string `json:"engine,omitempty"`
	ProjectID  string `json:"project_id"`
	SourceMode string `json:"source_mode"`
	ConfigPath string `json:"config_path"`
	SourceRoot string `json:"source_root"`
	Dataset    string `json:"dataset"`
	Embedder   string `json:"embedder"`
	EmbedDim   int    `json:"embed_dim,omitempty"`
}

// InitOptions parameterizes `cks init` when configuring optional v2 settings.
type InitOptions struct {
	Engine     string
	Src        string
	Dataset    string
	ConfigPath string
	Embedder   string
	ModelName  string
	EmbedDim   int
	ProjectID  string
}

func NewInitCmd() *cobra.Command {
	var src, dataset, configPath, embedder, model, projectID, engine string
	var embedDim int
	cmd := &cobra.Command{Use: "init", Short: "Write a project-specific setup config without indexing",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := InitWithOptions(InitOptions{
				Engine:     engine,
				Src:        src,
				Dataset:    dataset,
				ConfigPath: configPath,
				Embedder:   embedder,
				ModelName:  model,
				EmbedDim:   embedDim,
				ProjectID:  projectID,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&engine, "engine", "", "dataset engine: v1 (default) | v2 (unified graph_v2.db)")
	cmd.Flags().StringVar(&src, "src", "", "Git source repository")
	cmd.Flags().StringVar(&dataset, "dataset", "", "dataset root outside the source tree")
	cmd.Flags().StringVar(&configPath, "config-out", "", "new setup YAML path; existing files are never overwritten")
	cmd.Flags().StringVar(&embedder, "embedder", "", "embedding backend: ollama, bgeonnx, hash (v2), or mock (test only)")
	cmd.Flags().StringVar(&model, "model-name", "", "embedding model name (required for real backends)")
	cmd.Flags().IntVar(&embedDim, "embed-dim", 0, "optional embedding vector dimension (e.g. 512 for qwen3-embedding:4b MRL)")
	cmd.Flags().StringVar(&projectID, "project-id", "", "stable project ID; generated once when omitted")
	for _, flag := range []string{"src", "dataset", "config-out", "embedder"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}

// Init writes only the setup config. The user chooses a model explicitly;
// a mock backend is accepted solely when selected by name for structural tests.
func Init(src, dataset, configPath, embedder, model string) (InitResult, error) {
	return InitWithProjectID(src, dataset, configPath, embedder, model, "")
}

var projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// InitWithProjectID preserves a caller-supplied project identity or generates
// one from cryptographic randomness. It never derives identity from a path,
// repository name, or remote URL, which can change or collide.
func InitWithProjectID(src, dataset, configPath, embedder, model, projectID string) (InitResult, error) {
	return InitWithOptions(InitOptions{
		Src:        src,
		Dataset:    dataset,
		ConfigPath: configPath,
		Embedder:   embedder,
		ModelName:  model,
		ProjectID:  projectID,
	})
}

// InitWithOptions writes a setup YAML config supporting both v1 (default) and
// unified CKS v2 (`--engine v2`) datasets.
func InitWithOptions(opts InitOptions) (InitResult, error) {
	eng := strings.ToLower(strings.TrimSpace(opts.Engine))
	if eng != "" && eng != "v1" && eng != "v2" {
		return InitResult{}, fmt.Errorf("init: invalid engine %q (supported: v1, v2)", opts.Engine)
	}
	embedder := opts.Embedder
	model := opts.ModelName
	if eng == "v2" {
		if embedder != "ollama" && embedder != "hash" && embedder != "mock" {
			return InitResult{}, fmt.Errorf("init: unknown v2 embedder %q (supported: ollama, hash, mock)", embedder)
		}
		if embedder == "ollama" && model == "" {
			return InitResult{}, fmt.Errorf("init: --model-name is required for %s", embedder)
		}
	} else {
		if embedder != "ollama" && embedder != "bgeonnx" && embedder != "mock" {
			return InitResult{}, fmt.Errorf("init: unknown embedder %q", embedder)
		}
		if embedder != "mock" && model == "" {
			return InitResult{}, fmt.Errorf("init: --model-name is required for %s", embedder)
		}
	}
	if opts.EmbedDim < 0 {
		return InitResult{}, fmt.Errorf("init: --embed-dim must be nonnegative")
	}
	projectID := opts.ProjectID
	if projectID == "" {
		var entropy [16]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return InitResult{}, fmt.Errorf("init: create project ID: %w", err)
		}
		projectID = fmt.Sprintf("p-%x", entropy)
	}
	if !projectIDPattern.MatchString(projectID) {
		return InitResult{}, fmt.Errorf("init: invalid project ID %q", projectID)
	}
	report, err := Inspect(opts.Src, "")
	if err != nil {
		return InitResult{}, err
	}
	dataset, err := resolvedFuturePath(opts.Dataset)
	if err != nil {
		return InitResult{}, err
	}
	rel, err := filepath.Rel(report.SourceRoot, dataset)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return InitResult{}, fmt.Errorf("init: dataset must be outside the source tree")
	}
	configPath, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return InitResult{}, err
	}
	config := struct {
		Engine     string `yaml:"engine,omitempty"`
		ProjectID  string `yaml:"project_id"`
		SourceMode string `yaml:"source_mode,omitempty"`
		Src        string `yaml:"src"`
		Out        string `yaml:"out"`
		Embedder   string `yaml:"embedder"`
		ModelName  string `yaml:"model_name,omitempty"`
		EmbedDim   int    `yaml:"embed_dim,omitempty"`
	}{Engine: eng, ProjectID: projectID, SourceMode: report.SourceMode, Src: report.SourceRoot, Out: dataset, Embedder: embedder, ModelName: model, EmbedDim: opts.EmbedDim}
	buf, err := yaml.Marshal(config)
	if err != nil {
		return InitResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return InitResult{}, err
	}
	file, err := os.OpenFile(configPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return InitResult{}, fmt.Errorf("init: create config without replacing existing file: %w", err)
	}
	if _, err := file.Write(buf); err != nil {
		_ = file.Close()
		_ = os.Remove(configPath) // best-effort cleanup; the write error is returned
		return InitResult{}, err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(configPath) // best-effort cleanup; the close error is returned
		return InitResult{}, err
	}
	return InitResult{Engine: eng, ProjectID: projectID, SourceMode: report.SourceMode, ConfigPath: configPath, SourceRoot: report.SourceRoot, Dataset: dataset, Embedder: embedder, EmbedDim: opts.EmbedDim}, nil
}

func resolvedFuturePath(path string) (string, error) {
	current, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}
