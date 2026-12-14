package doctorcli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/setup"
)

func TestInitWritesLoadableProjectConfigWithoutOverwrite(t *testing.T) {
	root, _ := doctorRepo(t)
	other := t.TempDir()
	dataset := filepath.Join(other, "datasets", "project-a")
	configPath := filepath.Join(other, "configs", "setup.yaml")
	result, err := Init(root, dataset, configPath, "mock", "")
	if err != nil || !strings.HasSuffix(result.Dataset, filepath.Join("datasets", "project-a")) {
		t.Fatalf("init: %+v, %v", result, err)
	}
	loaded, err := setup.LoadConfig(configPath)
	if err != nil || loaded.Src != result.SourceRoot || loaded.Out != result.Dataset || loaded.Embedder != "mock" || loaded.ProjectID != result.ProjectID || !strings.HasPrefix(result.ProjectID, "p-") {
		t.Fatalf("setup config not loadable: %+v, %v", loaded, err)
	}
	second, err := Init(root, filepath.Join(other, "datasets", "project-b"), filepath.Join(other, "configs", "second.yaml"), "mock", "")
	if err != nil || second.ProjectID == result.ProjectID {
		t.Fatalf("same source name reused project ID: %+v, %v", second, err)
	}
	explicit, err := InitWithProjectID(root, filepath.Join(other, "datasets", "project-c"), filepath.Join(other, "configs", "explicit.yaml"), "mock", "", "team.alpha")
	if err != nil || explicit.ProjectID != "team.alpha" {
		t.Fatalf("explicit project ID: %+v, %v", explicit, err)
	}
	if _, err := InitWithProjectID(root, dataset, filepath.Join(other, "invalid-id.yaml"), "mock", "", "../escape"); err == nil {
		t.Fatal("unsafe project ID accepted")
	}
	if _, err := Init(root, dataset, configPath, "mock", ""); err == nil || !strings.Contains(err.Error(), "without replacing") {
		t.Fatalf("existing config overwritten: %v", err)
	}
	if _, err := Init(root, filepath.Join(root, "data"), filepath.Join(other, "inside.yaml"), "mock", ""); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("dataset inside source accepted: %v", err)
	}
	if _, err := Init(root, dataset, filepath.Join(other, "real.yaml"), "ollama", ""); err == nil || !strings.Contains(err.Error(), "model-name") {
		t.Fatalf("unspecified real model accepted: %v", err)
	}
	if _, err := Init(root, dataset, filepath.Join(other, "invalid.yaml"), "unknown", "x"); err == nil {
		t.Fatal("unknown embedder accepted")
	}
}

func TestInitRejectsDatasetSymlinkIntoSource(t *testing.T) {
	root, _ := doctorRepo(t)
	other := t.TempDir()
	alias := filepath.Join(other, "source-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(root, filepath.Join(alias, "data"), filepath.Join(other, "setup.yaml"), "mock", ""); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("symlink into source accepted: %v", err)
	}
}

func TestInitNonGitDefaultsToSnapshotOnly(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := Init(root, filepath.Join(other, "dataset"), filepath.Join(other, "setup.yaml"), "mock", "")
	if err != nil || result.SourceMode != "snapshot-only" {
		t.Fatalf("non-Git init: %+v %v", result, err)
	}
	loaded, err := setup.LoadConfig(result.ConfigPath)
	if err != nil || loaded.SourceMode != "snapshot-only" || loaded.ProjectID != result.ProjectID {
		t.Fatalf("non-Git config lost mode: %+v %v", loaded, err)
	}
}

func TestInitV2WritesLoadableEngineConfig(t *testing.T) {
	root, _ := doctorRepo(t)
	other := t.TempDir()

	// 1. Offline hash mode (and mock alias accepted in v2).
	hashCfg := filepath.Join(other, "v2-hash.yaml")
	resHash, err := InitWithOptions(InitOptions{
		Src:        root,
		Dataset:    filepath.Join(other, "ds-v2-hash"),
		ConfigPath: hashCfg,
		Engine:     "v2",
		Embedder:   "hash",
	})
	if err != nil {
		t.Fatalf("InitWithOptions v2 hash: %v", err)
	}
	if resHash.Engine != "v2" {
		t.Fatalf("resHash.Engine = %q, want v2", resHash.Engine)
	}
	loaded, err := setup.LoadConfigStrict(hashCfg)
	if err != nil {
		t.Fatalf("LoadConfigStrict v2 hash: %v", err)
	}
	if !loaded.IsV2() || loaded.Embedder != "hash" {
		t.Fatalf("unexpected v2 hash config: %+v", loaded)
	}
	mockCfg := filepath.Join(other, "v2-mock.yaml")
	if _, err := InitWithOptions(InitOptions{
		Src:        root,
		Dataset:    filepath.Join(other, "ds-v2-mock"),
		ConfigPath: mockCfg,
		Engine:     "v2",
		Embedder:   "mock",
	}); err != nil {
		t.Fatalf("InitWithOptions v2 mock alias: %v", err)
	}

	// 2. High-precision Ollama MRL 512d mode.
	ollamaCfg := filepath.Join(other, "v2-ollama.yaml")
	resOllama, err := InitWithOptions(InitOptions{
		Src:        root,
		Dataset:    filepath.Join(other, "ds-v2-ollama"),
		ConfigPath: ollamaCfg,
		Engine:     "v2",
		Embedder:   "ollama",
		ModelName:  "qwen3-embedding:4b",
		EmbedDim:   512,
	})
	if err != nil {
		t.Fatalf("InitWithOptions v2 ollama: %v", err)
	}
	loaded, err = setup.LoadConfigStrict(resOllama.ConfigPath)
	if err != nil {
		t.Fatalf("LoadConfigStrict v2 ollama: %v", err)
	}
	if !loaded.IsV2() || loaded.Embedder != "ollama" || loaded.ModelName != "qwen3-embedding:4b" || loaded.EmbedDim != 512 {
		t.Fatalf("unexpected v2 ollama config: %+v", loaded)
	}

	// 3. Reject invalid engine, negative embed_dim, and unsupported v2 embedder.
	if _, err := InitWithOptions(InitOptions{
		Src: root, Dataset: filepath.Join(other, "ds-bad-eng"), ConfigPath: filepath.Join(other, "bad-eng.yaml"),
		Engine: "v9", Embedder: "hash",
	}); err == nil {
		t.Fatal("expected invalid engine to fail")
	}
	if _, err := InitWithOptions(InitOptions{
		Src: root, Dataset: filepath.Join(other, "ds-bad-dim"), ConfigPath: filepath.Join(other, "bad-dim.yaml"),
		Engine: "v2", Embedder: "hash", EmbedDim: -1,
	}); err == nil {
		t.Fatal("expected negative embed_dim to fail")
	}
	if _, err := InitWithOptions(InitOptions{
		Src: root, Dataset: filepath.Join(other, "ds-bad-emb"), ConfigPath: filepath.Join(other, "bad-emb.yaml"),
		Engine: "v2", Embedder: "openai", ModelName: "text-embedding-3-small",
	}); err == nil {
		t.Fatal("expected unsupported v2 embedder openai to fail")
	}
}

func TestInitDefaultsToV2RejectsV1AndBuildsValidSetupPlan(t *testing.T) {
	root, _ := doctorRepo(t)
	other := t.TempDir()

	// 1. Default `--engine` on NewInitCmd() is v2 and omits needing --engine on CLI.
	cmd := NewInitCmd()
	if got := cmd.Flag("engine").DefValue; got != setup.EngineV2 {
		t.Fatalf("NewInitCmd --engine default = %q, want %q", got, setup.EngineV2)
	}
	cfgPath := filepath.Join(other, "cli-default", "setup.yaml")
	dsPath := filepath.Join(other, "ds-cli-default")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"--src", root,
		"--dataset", dsPath,
		"--config-out", cfgPath,
		"--embedder", "hash",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cks init default execute: %v", err)
	}

	// Generated config must load strictly as v2 and produce a valid cks setup plan.
	loaded, err := setup.LoadConfigStrict(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigStrict(cli default): %v", err)
	}
	if loaded.Engine != setup.EngineV2 || !loaded.IsV2() {
		t.Fatalf("loaded engine = %q (IsV2=%v), want v2", loaded.Engine, loaded.IsV2())
	}
	plan, err := setup.BuildPlan(loaded)
	if err != nil {
		t.Fatalf("setup.BuildPlan(loaded from cks init): %v", err)
	}
	if len(plan.Steps) == 0 {
		t.Fatal("expected non-empty setup plan from cks init config")
	}

	// 2. Explicit --engine v1 is rejected with ErrEngineRemoved / engine_removed.
	v1Cmd := NewInitCmd()
	v1Cmd.SetArgs([]string{
		"--engine", "v1",
		"--src", root,
		"--dataset", filepath.Join(other, "ds-v1"),
		"--config-out", filepath.Join(other, "v1-setup.yaml"),
		"--embedder", "hash",
	})
	err = v1Cmd.Execute()
	if !errors.Is(err, setup.ErrEngineRemoved) {
		t.Fatalf("--engine v1 error = %v, want ErrEngineRemoved", err)
	}
	if !strings.Contains(err.Error(), "engine_removed") {
		t.Fatalf("--engine v1 error = %q, expected engine_removed code", err.Error())
	}

	// 3. Removed v1 bgeonnx embedder is rejected cleanly even when engine is omitted.
	if _, err := Init(root, filepath.Join(other, "ds-bge"), filepath.Join(other, "bge.yaml"), "bgeonnx", "bge-m3"); err == nil || !strings.Contains(err.Error(), "unknown v2 embedder") {
		t.Fatalf("Init with bgeonnx error = %v, want unknown v2 embedder", err)
	}
}
