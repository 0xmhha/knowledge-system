// Package mcpcli implements the `cks mcp` command group: the Pure-Go v2 MCP
// server over stdio or Streamable HTTP, supervised-instance controls
// (up/down/reload/start/stop/restart/status/list), launchd service helpers, and
// config generators.
package mcpcli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/modecli"
	v2vector "github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	pkgmcpserver "github.com/0xmhha/knowledge-system/pkg/mcpserver"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

// builderVersion is stamped into the MCP server name/version handshake. The
// canonical copy lives in package main (cmd/cks) so -ldflags injection works;
// NewCmd copies it here.
var builderVersion = "cks-mcp/0.0.1-dev"

// NewCmd builds the `cks mcp` command group with default hybrid mode (`cks`):
// the v2 MCP server in the foreground, its supervised-instance verbs
// (up/down/reload/...), and the config helpers (gen-config, client-config).
func NewCmd(version string) *cobra.Command {
	return NewCmdWithDefaultMode(version, cks.ModeHybrid)
}

type serveFlags struct {
	configPath            string
	nameOverride          string
	httpAddrOverride      string
	portOverride          string
	authTokenFile         string
	engineVersion         string
	modeFlag              string
	dbPath                string
	v2DBPath              string
	datasetDir            string
	ckgPath               string
	embedderKind          string
	embedModel            string
	ollamaModel           string
	embedDim              int
	ollamaURL             string
	compatV1Tools         bool
	enableGovernanceTools bool
	enableOntologyTools   bool
}

// NewCmdWithDefaultMode builds the `cks mcp` command group with a caller-supplied
// default EngineMode.
func NewCmdWithDefaultMode(version string, defaultMode cks.EngineMode) *cobra.Command {
	effectiveVersion := strings.TrimSpace(version)
	if effectiveVersion == "" {
		effectiveVersion = builderVersion
	}
	normDefault := defaultMode.Normalized()
	f := &serveFlags{modeFlag: normDefault.String()}

	mcpCmd := &cobra.Command{
		Use:     "mcp",
		Aliases: []string{"serve"},
		Short:   "Serve the fused knowledge MCP server (foreground)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return executeServeCmd(cmd, effectiveVersion, normDefault, f)
		},
	}
	registerServeFlags(mcpCmd, f)
	addServeSubcommands(mcpCmd)
	return mcpCmd
}

func executeServeCmd(cmd *cobra.Command, effectiveVersion string, normDefault cks.EngineMode, f *serveFlags) error {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if f.portOverride != "" && f.httpAddrOverride != "" {
		return fmt.Errorf("--port and --http-addr are mutually exclusive (--http-addr already carries a port)")
	}
	effectiveDB, err := modecli.ResolveDBAlias(f.dbPath, f.v2DBPath)
	if err != nil {
		return err
	}
	eng := strings.ToLower(strings.TrimSpace(f.engineVersion))
	if eng == "" {
		eng = "v2"
	}
	if eng != "v1" && eng != "v2" {
		return fmt.Errorf("invalid --engine %q (supported: v1, v2)", f.engineVersion)
	}

	modeExplicit := modecli.IsModeExplicitlySet(cmd)
	// Seamless legacy v1 YAML detection: when --engine was not explicitly
	// passed and --config is used without v2 DB flags or explicit --mode,
	// validate legacy v1 YAML unless the config locates graph_v2.db.
	if eng == "v2" && !cmd.Flags().Changed("engine") &&
		strings.TrimSpace(f.configPath) != "" &&
		strings.TrimSpace(f.dbPath) == "" &&
		strings.TrimSpace(f.v2DBPath) == "" &&
		strings.TrimSpace(f.datasetDir) == "" &&
		strings.TrimSpace(f.ckgPath) == "" &&
		!modeExplicit {
		if !hasExistingV2DBFromConfig(f.configPath) {
			eng = "v1"
		}
	}

	if eng == "v1" {
		if modeExplicit {
			if _, merr := modecli.ResolveCommandMode(cmd, f.modeFlag, normDefault); merr != nil {
				return merr
			}
		}
		return validateLegacyConfig(f.configPath)
	}

	mode, err := modecli.ResolveCommandMode(cmd, f.modeFlag, normDefault)
	if err != nil {
		return err
	}
	return runV2(ctx, v2ServeOptions{
		Version:               effectiveVersion,
		ConfigPath:            f.configPath,
		NameOverride:          f.nameOverride,
		Mode:                  mode.String(),
		DBPath:                effectiveDB,
		V2DBPath:              effectiveDB,
		DatasetDir:            f.datasetDir,
		CKGPath:               f.ckgPath,
		HTTPAddr:              f.httpAddrOverride,
		Port:                  f.portOverride,
		AuthTokenFile:         f.authTokenFile,
		Embedder:              f.embedderKind,
		EmbedModel:            f.embedModel,
		OllamaModel:           f.ollamaModel,
		EmbedDim:              f.embedDim,
		OllamaURL:             f.ollamaURL,
		CompatV1Tools:         f.compatV1Tools,
		EnableGovernanceTools: f.enableGovernanceTools,
		EnableOntologyTools:   f.enableOntologyTools,
		OllamaSet:             cmd.Flags().Changed("ollama-model"),
		EmbedderSet:           cmd.Flags().Changed("embedder"),
		EmbedModelSet:         cmd.Flags().Changed("embed-model"),
	}, cmd.InOrStdin(), cmd.OutOrStdout())
}

func registerServeFlags(mcpCmd *cobra.Command, f *serveFlags) {
	mcpCmd.Flags().StringVar(&f.configPath, "config", "", "path to cks.yaml (optional; falls back to defaults)")
	mcpCmd.Flags().StringVar(&f.nameOverride, "name", "", "override config name (MCP instance name) — for running several instances")
	mcpCmd.Flags().StringVar(&f.portOverride, "port", "", "serve on this port instead of the configured one (v2 binds 127.0.0.1:<port>)")
	mcpCmd.Flags().StringVar(&f.httpAddrOverride, "http-addr", "", "full host:port override (v2 requires a loopback host:port; prefer --port)")
	mcpCmd.Flags().StringVar(&f.authTokenFile, "auth-token-file", "", "optional path to 0600 bearer-token file protecting Streamable HTTP endpoints")
	mcpCmd.Flags().StringVar(&f.engineVersion, "engine", "v2", "retrieval engine version (v2)")
	mcpCmd.Flags().StringVar(&f.modeFlag, "mode", f.modeFlag, "engine mode: cks (hybrid graph+vector), ckg (graph-only, offline), or ckv (vector-only)")
	mcpCmd.Flags().StringVar(&f.dbPath, "db", "", "path to unified graph_v2.db (or directory containing it) when --engine=v2")
	mcpCmd.Flags().StringVar(&f.v2DBPath, "v2-db", "", "alias for --db: path to unified graph_v2.db (or directory containing it) when --engine=v2")
	mcpCmd.Flags().StringVar(&f.datasetDir, "dataset", "", "dataset directory (<dataset>/graph_v2.db) when --engine=v2")
	mcpCmd.Flags().StringVar(&f.ckgPath, "ckg", "", "fallback path to graph_v2.db or graph directory when --engine=v2")
	mcpCmd.Flags().StringVar(&f.embedderKind, "embedder", "auto", "dense embedder backend for --engine=v2 (auto|hash|ollama; defaults to ollama when --ollama-model is set)")
	mcpCmd.Flags().StringVar(&f.embedModel, "embed-model", v2vector.DefaultOllamaModel, "Ollama embedding model name for --engine=v2 (default: qwen3-embedding:0.6b; recommended high-precision: qwen3-embedding:4b with --embed-dim 512)")
	mcpCmd.Flags().StringVar(&f.ollamaModel, "ollama-model", "", "Ollama model name (implies --embedder=ollama unless --embedder is explicitly set)")
	mcpCmd.Flags().IntVar(&f.embedDim, "embed-dim", 0, "embedding dimension (0 = native Ollama dim or 256 for hash; recommended high-precision: 512 with qwen3-embedding:4b)")
	mcpCmd.Flags().StringVar(&f.ollamaURL, "ollama-url", v2vector.DefaultOllamaEndpoint, "Ollama API base URL for --engine=v2 --embedder=ollama")
	mcpCmd.Flags().BoolVar(&f.compatV1Tools, "compat-v1-tools", false, "also register the 3 legacy cks.context.* compatibility shims over v2")
	mcpCmd.Flags().BoolVar(&f.enableGovernanceTools, "enable-governance-tools", false, "also register the 3 opt-in knowledge governance tools over v2 (opens graph_v2.db read-write)")
	mcpCmd.Flags().BoolVar(&f.enableOntologyTools, "enable-ontology-tools", false, "also register the 2 opt-in read-only ontology tools (ontology_lookup, ontology_assertions) over v2")
}

func addServeSubcommands(mcpCmd *cobra.Command) {
	for _, verb := range []string{"up", "down", "reload", "start", "stop", "restart", "status", "list"} {
		v := verb
		mcpCmd.AddCommand(&cobra.Command{
			Use:                v,
			Short:              "Manage supervised MCP instances (" + v + ")",
			DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				return runDaemon(append([]string{v}, args...), cmd.OutOrStdout())
			},
		})
	}
	mcpCmd.AddCommand(&cobra.Command{
		Use:                "gen-config",
		Short:              "Write a runtime config YAML from flags",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGenConfig(args, cmd.OutOrStdout())
		},
	})
	mcpCmd.AddCommand(newServiceCmd())
	mcpCmd.AddCommand(&cobra.Command{
		Use:                "client-config",
		Short:              "Print a ready-to-paste MCP client entry for a --config'd instance",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPrintMCPConfig(args, cmd.OutOrStdout())
		},
	})
}

// validateLegacyConfig validates legacy YAML config settings and surfaces a
// clear config_invalid error because the retired v1 engine is no longer
// compiled into cks.
func validateLegacyConfig(configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return fmt.Errorf("config_invalid: load config: %w", err)
	}
	if cfg.Sanitize.RulesPath != "" {
		if _, err := os.Stat(cfg.Sanitize.RulesPath); err != nil {
			return fmt.Errorf("config_invalid: load ruleset %q: %w", cfg.Sanitize.RulesPath, err)
		}
	}
	return fmt.Errorf("config_invalid: v1 engine has been retired; pass --db/--dataset pointing to graph_v2.db or configure backends.ckg.path with graph_v2.db")
}

// hostForPortOverride returns the host --port must keep. An unset address
// means the config named no interface, so loopback is the safe default; a
// set-but-unparseable one is an error rather than a silent relocation.
func hostForPortOverride(configured string) (string, error) {
	if configured == "" {
		return "127.0.0.1", nil
	}
	host, _, err := net.SplitHostPort(configured)
	if err != nil {
		return "", fmt.Errorf("--port: cannot keep the host of listen.http_addr %q: %w "+
			"(use --http-addr to name the whole address)", configured, err)
	}
	return host, nil
}

type v2ServeOptions struct {
	Version               string
	ConfigPath            string
	NameOverride          string
	Mode                  string
	DBPath                string
	V2DBPath              string
	DatasetDir            string
	CKGPath               string
	HTTPAddr              string
	Port                  string
	AuthTokenFile         string
	Embedder              string
	EmbedModel            string
	OllamaModel           string
	EmbedDim              int
	OllamaURL             string
	CompatV1Tools         bool
	EnableGovernanceTools bool
	EnableOntologyTools   bool
	OllamaSet             bool
	EmbedderSet           bool
	EmbedModelSet         bool
}

func hasExistingV2DBFromConfig(configPath string) bool {
	p, _, err := resolveV2DBPath(v2ServeOptions{ConfigPath: configPath})
	if err != nil || p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func runV2(ctx context.Context, opts v2ServeOptions, in io.Reader, out io.Writer) error {
	listenAddr, err := modecli.ResolveV2HTTPAddr(opts.HTTPAddr, opts.Port)
	if err != nil {
		return err
	}
	tokFile := strings.TrimSpace(opts.AuthTokenFile)
	if tokFile != "" && listenAddr == "" {
		return fmt.Errorf("--auth-token-file requires HTTP transport (--port or --http-addr)")
	}
	srv, cleanup, err := initV2Server(opts)
	if err != nil {
		return err
	}
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	if tokFile != "" {
		authToken, err := httpguard.LoadOrCreateTokenFile(tokFile)
		if err != nil {
			return fmt.Errorf("--auth-token-file: %w", err)
		}
		return pkgmcpserver.ServeHTTP(ctx, srv, pkgmcpserver.HTTPConfig{
			Addr:      listenAddr,
			AuthToken: authToken,
		})
	}
	return modecli.ServeV2(ctx, srv, listenAddr, in, out)
}

func initV2Server(opts v2ServeOptions) (*mcpserver.MCPServer, func() error, error) {
	dbPath, cfgName, err := resolveV2DBPath(opts)
	if err != nil {
		return nil, nil, err
	}
	defaultName := strings.TrimSpace(cfgName)
	if defaultName == "" {
		defaultName = defaultInstanceName()
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = builderVersion
	}
	return modecli.InitV2Server(modecli.V2ServeOptions{
		Version:               ver,
		DefaultInstanceName:   defaultName,
		NameOverride:          opts.NameOverride,
		Mode:                  opts.Mode,
		DBPath:                dbPath,
		V2DBPath:              dbPath,
		HTTPAddr:              opts.HTTPAddr,
		Port:                  opts.Port,
		Embedder:              opts.Embedder,
		EmbedModel:            opts.EmbedModel,
		OllamaModel:           opts.OllamaModel,
		EmbedDim:              opts.EmbedDim,
		OllamaURL:             opts.OllamaURL,
		CompatV1Tools:         opts.CompatV1Tools,
		EnableGovernanceTools: opts.EnableGovernanceTools,
		EnableOntologyTools:   opts.EnableOntologyTools,
		OllamaSet:             opts.OllamaSet,
		EmbedderSet:           opts.EmbedderSet,
		EmbedModelSet:         opts.EmbedModelSet,
	})
}

func resolveV2DBPath(opts v2ServeOptions) (string, string, error) {
	if opts.DBPath != "" || opts.V2DBPath != "" || opts.DatasetDir != "" || opts.CKGPath != "" {
		dbPath, err := modecli.ResolveV2DBPath(modecli.V2ServeOptions{
			DBPath:     opts.DBPath,
			V2DBPath:   opts.V2DBPath,
			DatasetDir: opts.DatasetDir,
			CKGPath:    opts.CKGPath,
		})
		return dbPath, "", err
	}
	if opts.ConfigPath != "" {
		cfg, err := loadConfig(opts.ConfigPath)
		if err != nil {
			return "", "", fmt.Errorf("config_invalid: load config: %w", err)
		}
		cfgName := cfg.Name
		if ckg := strings.TrimSpace(cfg.Backends.CKG.Path); ckg != "" {
			if resolved, rerr := filepath.EvalSymlinks(ckg); rerr == nil {
				ckg = resolved
			}
			if filepath.Base(ckg) == "graph_v2.db" {
				return ckg, cfgName, nil
			}
			sibling := filepath.Join(filepath.Dir(ckg), "graph_v2.db")
			if _, err := os.Stat(sibling); err == nil {
				return sibling, cfgName, nil
			}
			parent := filepath.Join(filepath.Dir(filepath.Dir(ckg)), "graph_v2.db")
			if _, err := os.Stat(parent); err == nil {
				return parent, cfgName, nil
			}
		}
		return "", cfgName, fmt.Errorf("config %q does not locate a graph_v2.db; pass --db, --v2-db, or --dataset", opts.ConfigPath)
	}
	return "", "", fmt.Errorf("--engine=v2 requires --v2-db, --db, --dataset, or --ckg pointing to graph_v2.db")
}
