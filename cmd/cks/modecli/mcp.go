package modecli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	mcpgoServer "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	v2composer "github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	v2vector "github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	pkgmcp "github.com/0xmhha/knowledge-system/pkg/mcp"
	pkgmcpserver "github.com/0xmhha/knowledge-system/pkg/mcpserver"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	pkgsqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// V2ServeOptions configures a v2 MCP server instance.
type V2ServeOptions struct {
	Version               string
	DefaultInstanceName   string
	NameOverride          string
	Mode                  string
	DBPath                string
	V2DBPath              string
	DatasetDir            string
	CKGPath               string
	HTTPAddr              string
	Port                  string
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

// NewV2MCPCmd builds a pure v2-only `mcp` subcommand backed by the v2 composer,
// mode-gated facade, and pkg/mcpserver transports.
func NewV2MCPCmd(version string, defaultMode cks.EngineMode) *cobra.Command {
	normDefault := defaultMode.Normalized()
	var (
		modeFlag              string
		nameOverride          string
		httpAddrOverride      string
		portOverride          string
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
	)
	modeFlag = normDefault.String()

	mcpCmd := &cobra.Command{
		Use:     "mcp",
		Aliases: []string{"serve"},
		Short:   "Serve the CKS v2 knowledge MCP server (stdio or loopback HTTP/SSE)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if portOverride != "" && httpAddrOverride != "" {
				return fmt.Errorf("--port and --http-addr are mutually exclusive (--http-addr already carries a port)")
			}
			effectiveDB, err := ResolveDBAlias(dbPath, v2DBPath)
			if err != nil {
				return err
			}
			mode, err := ResolveCommandMode(cmd, modeFlag, normDefault)
			if err != nil {
				return err
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return RunV2(ctx, V2ServeOptions{
				Version:               version,
				DefaultInstanceName:   pkgmcp.Root("", normDefault.String()),
				NameOverride:          nameOverride,
				Mode:                  mode.String(),
				DBPath:                effectiveDB,
				V2DBPath:              effectiveDB,
				DatasetDir:            datasetDir,
				CKGPath:               ckgPath,
				HTTPAddr:              httpAddrOverride,
				Port:                  portOverride,
				Embedder:              embedderKind,
				EmbedModel:            embedModel,
				OllamaModel:           ollamaModel,
				EmbedDim:              embedDim,
				OllamaURL:             ollamaURL,
				CompatV1Tools:         compatV1Tools,
				EnableGovernanceTools: enableGovernanceTools,
				EnableOntologyTools:   enableOntologyTools,
				OllamaSet:             cmd.Flags().Changed("ollama-model"),
				EmbedderSet:           cmd.Flags().Changed("embedder"),
				EmbedModelSet:         cmd.Flags().Changed("embed-model"),
			}, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}

	mcpCmd.Flags().StringVar(&modeFlag, "mode", modeFlag, "engine mode: cks (hybrid graph+vector), ckg (graph-only, offline), or ckv (vector-only)")
	mcpCmd.Flags().StringVar(&nameOverride, "name", "", "override MCP instance name")
	mcpCmd.Flags().StringVar(&portOverride, "port", "", "serve Streamable HTTP/SSE on 127.0.0.1:<port>")
	mcpCmd.Flags().StringVar(&httpAddrOverride, "http-addr", "", "serve Streamable HTTP/SSE on a loopback host:port (e.g. 127.0.0.1:8080)")
	mcpCmd.Flags().StringVar(&dbPath, "db", "", "path to unified graph_v2.db (or directory containing it)")
	mcpCmd.Flags().StringVar(&v2DBPath, "v2-db", "", "alias for --db (path to unified graph_v2.db)")
	mcpCmd.Flags().StringVar(&datasetDir, "dataset", "", "dataset directory (<dataset>/graph_v2.db)")
	mcpCmd.Flags().StringVar(&ckgPath, "ckg", "", "fallback path to graph_v2.db or directory")
	mcpCmd.Flags().StringVar(&embedderKind, "embedder", "auto", "dense embedder backend (auto|hash|ollama; ckg never calls an embedder)")
	mcpCmd.Flags().StringVar(&embedModel, "embed-model", v2vector.DefaultOllamaModel, "Ollama embedding model name")
	mcpCmd.Flags().StringVar(&ollamaModel, "ollama-model", "", "Ollama model name (implies --embedder=ollama unless --embedder is explicitly set)")
	mcpCmd.Flags().IntVar(&embedDim, "embed-dim", 0, "embedding dimension (0 = native Ollama dim or 256 for hash)")
	mcpCmd.Flags().StringVar(&ollamaURL, "ollama-url", v2vector.DefaultOllamaEndpoint, "Ollama API base URL when --embedder=ollama")
	mcpCmd.Flags().BoolVar(&compatV1Tools, "compat-v1-tools", false, "also register legacy cks.context.* compatibility shims over v2")
	mcpCmd.Flags().BoolVar(&enableGovernanceTools, "enable-governance-tools", false, "also register opt-in knowledge governance tools over v2 (opens DB read-write)")
	mcpCmd.Flags().BoolVar(&enableOntologyTools, "enable-ontology-tools", false, "also register opt-in read-only ontology tools (ontology_lookup, ontology_assertions) over v2")

	return mcpCmd
}

// ResolveCommandMode resolves the effective EngineMode from local --mode, an
// ancestor persistent --mode flag, or defaultMode.
func ResolveCommandMode(cmd *cobra.Command, localValue string, defaultMode cks.EngineMode) (cks.EngineMode, error) {
	if cmd != nil && cmd.Flags().Changed("mode") {
		return cks.ParseMode(localValue)
	}
	if cmd != nil {
		for p := cmd.Parent(); p != nil; p = p.Parent() {
			if pf := p.PersistentFlags().Lookup("mode"); pf != nil && pf.Changed {
				return cks.ParseMode(pf.Value.String())
			}
		}
	}
	return cks.ParseMode(defaultMode.Normalized().String())
}

// IsModeExplicitlySet reports whether --mode was explicitly supplied on cmd or
// on an ancestor persistent flag.
func IsModeExplicitlySet(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	if cmd.Flags().Changed("mode") {
		return true
	}
	for p := cmd.Parent(); p != nil; p = p.Parent() {
		if pf := p.PersistentFlags().Lookup("mode"); pf != nil && pf.Changed {
			return true
		}
	}
	return false
}

// ResolveDBAlias validates and merges --db and --v2-db, returning an error if
// both are set to different paths.
func ResolveDBAlias(dbPath, v2DBPath string) (string, error) {
	cleanDB := strings.TrimSpace(dbPath)
	cleanV2DB := strings.TrimSpace(v2DBPath)
	if cleanDB != "" && cleanV2DB != "" && filepath.Clean(cleanDB) != filepath.Clean(cleanV2DB) {
		return "", fmt.Errorf("--db (%q) and --v2-db (%q) cannot specify different paths", dbPath, v2DBPath)
	}
	if cleanDB != "" {
		return cleanDB, nil
	}
	return cleanV2DB, nil
}

// ResolveV2HTTPAddr computes and validates the loopback HTTP listen address
// from --http-addr and --port overrides, returning "" when stdio should be used.
func ResolveV2HTTPAddr(httpAddrOverride, portOverride string) (string, error) {
	if strings.TrimSpace(portOverride) != "" && strings.TrimSpace(httpAddrOverride) != "" {
		return "", fmt.Errorf("--port and --http-addr are mutually exclusive (--http-addr already carries a port)")
	}
	var addr string
	if raw := strings.TrimSpace(httpAddrOverride); raw != "" {
		addr = raw
	} else if port := strings.TrimSpace(portOverride); port != "" {
		addr = net.JoinHostPort("127.0.0.1", strings.TrimPrefix(port, ":"))
	}
	if addr == "" {
		return "", nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil || !httpguard.IsLoopbackHost(addr) {
		return "", fmt.Errorf("mcpserver: HTTP addr %q must be a strictly loopback host:port (e.g. 127.0.0.1:0)", addr)
	}
	return addr, nil
}

// ResolveV2DBPath resolves the SQLite database path from --db, --v2-db,
// --dataset, or --ckg.
func ResolveV2DBPath(opts V2ServeOptions) (string, error) {
	dbAlias, err := ResolveDBAlias(opts.DBPath, opts.V2DBPath)
	if err != nil {
		return "", err
	}
	if dbAlias != "" {
		p := filepath.Clean(dbAlias)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, "graph_v2.db"), nil
		}
		return p, nil
	}
	if opts.DatasetDir != "" {
		root := filepath.Clean(opts.DatasetDir)
		candidates := []string{
			filepath.Join(root, "graph_v2.db"),
			filepath.Join(root, "current", "graph_v2.db"),
			filepath.Join(root, "graph", "graph_v2.db"),
		}
		for _, cand := range candidates {
			if resolved, rerr := filepath.EvalSymlinks(cand); rerr == nil {
				if info, serr := os.Stat(resolved); serr == nil && !info.IsDir() {
					return resolved, nil
				}
			}
			if info, serr := os.Stat(cand); serr == nil && !info.IsDir() {
				return cand, nil
			}
		}
		return filepath.Join(root, "graph_v2.db"), nil
	}
	if opts.CKGPath != "" {
		p := filepath.Clean(opts.CKGPath)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, "graph_v2.db"), nil
		}
		if filepath.Base(p) == "graph_v2.db" {
			return p, nil
		}
		sibling := filepath.Join(filepath.Dir(p), "graph_v2.db")
		if _, err := os.Stat(sibling); err == nil {
			return sibling, nil
		}
		return p, nil
	}
	return "", fmt.Errorf("--engine=v2 requires --v2-db, --db, --dataset, or --ckg pointing to graph_v2.db")
}

// RunV2 initializes and serves a CKS v2 MCP server over loopback HTTP/SSE
// (when HTTPAddr or Port is set) or stdio.
func RunV2(ctx context.Context, opts V2ServeOptions, in io.Reader, out io.Writer) error {
	listenAddr, err := ResolveV2HTTPAddr(opts.HTTPAddr, opts.Port)
	if err != nil {
		return err
	}
	srv, cleanup, err := InitV2Server(opts)
	if err != nil {
		return err
	}
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	return ServeV2(ctx, srv, listenAddr, in, out)
}

// ServeV2 serves srv over loopback Streamable HTTP/SSE when listenAddr is
// non-empty, or over stdio otherwise.
func ServeV2(ctx context.Context, srv *mcpgoServer.MCPServer, listenAddr string, in io.Reader, out io.Writer) error {
	if listenAddr != "" {
		return pkgmcpserver.ServeHTTP(ctx, srv, pkgmcpserver.HTTPConfig{Addr: listenAddr})
	}
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	return pkgmcpserver.ServeStdio(ctx, srv, in, out)
}

// InitV2Server opens the v2 SQLite store, wires mode-gated embedder/bridge and
// composer engine, and registers the compact MCP facade.
func InitV2Server(opts V2ServeOptions) (*mcpgoServer.MCPServer, func() error, error) {
	mode, err := cks.ParseMode(opts.Mode)
	if err != nil {
		return nil, nil, err
	}
	dbPath, err := ResolveV2DBPath(opts)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("v2 db unavailable at %s: %w", dbPath, err)
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("v2 db path %q is a directory, expected graph_v2.db file", dbPath)
	}

	var v2Store *pkgsqlite.Store
	if opts.EnableGovernanceTools {
		v2Store, err = pkgsqlite.Open(dbPath)
		if err == nil {
			if merr := v2Store.Migrate(); merr != nil {
				_ = v2Store.Close()
				return nil, nil, fmt.Errorf("migrate graph_v2.db for governance: %w", merr)
			}
		}
	} else {
		v2Store, err = pkgsqlite.OpenReadOnly(dbPath)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open graph_v2.db: %w", err)
	}

	var (
		emb      v2vector.Embedder
		embClose func() error
	)
	if mode != cks.ModeGraphOnly {
		emb, embClose, err = BuildV2Embedder(v2Store, opts)
		if err != nil {
			_ = v2Store.Close()
			return nil, nil, err
		}
	}

	cleanup := func() error {
		var errs []error
		if embClose != nil {
			if cerr := embClose(); cerr != nil {
				errs = append(errs, cerr)
			}
		}
		if cerr := v2Store.Close(); cerr != nil {
			errs = append(errs, cerr)
		}
		return errors.Join(errs...)
	}

	instanceName := strings.TrimSpace(opts.NameOverride)
	if instanceName == "" {
		instanceName = strings.TrimSpace(opts.DefaultInstanceName)
	}
	if instanceName == "" {
		instanceName = pkgmcp.Root("", mode.String())
	}

	var bridge *v2vector.Bridge
	if mode != cks.ModeGraphOnly {
		bridge = v2vector.NewBridge(v2Store, emb)
	}
	engine, err := v2composer.NewEngine(v2Store, bridge, v2composer.Options{
		ConfigName: instanceName,
	})
	if err != nil {
		_ = cleanup()
		return nil, nil, fmt.Errorf("init v2 composer engine: %w", err)
	}

	instructions := modeInstructions(mode, opts.CompatV1Tools, opts.EnableGovernanceTools, opts.EnableOntologyTools)
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "cks-mcp/0.0.1-dev"
	}

	srv := mcpgoServer.NewMCPServer(instanceName, ver, mcpgoServer.WithInstructions(instructions))
	facade.Register(srv, engine, facade.Options{Mode: mode})
	if opts.CompatV1Tools {
		facade.RegisterCompatV1Tools(srv, engine, facade.Options{Mode: mode})
	}
	if opts.EnableGovernanceTools {
		gov, gerr := knowledge.NewGovernanceEngine(v2Store, bridge, knowledge.GovernanceOptions{})
		if gerr != nil {
			_ = cleanup()
			return nil, nil, fmt.Errorf("init v2 governance engine: %w", gerr)
		}
		facade.RegisterGovernanceTools(srv, gov)
	}
	if opts.EnableOntologyTools {
		facade.RegisterOntologyTools(srv, v2Store.Ontology(), facade.Options{Mode: mode})
	}
	return srv, cleanup, nil
}

func modeInstructions(mode cks.EngineMode, compatV1, governance, ontologyTools bool) string {
	var base string
	switch mode {
	case cks.ModeGraphOnly:
		base = "CKS v2 graph-only (ckg) 6-tool compact read-only facade (CKX1 wire format by default; pass format=\"json\" for JSON)."
	case cks.ModeVectorOnly:
		base = "CKS v2 vector-only (ckv) 4-tool compact read-only facade (CKX1 wire format by default; pass format=\"json\" for JSON)."
	default:
		base = "CKS v2 hybrid (cks) 7-tool compact read-only facade (CKX1 wire format by default; pass format=\"json\" for JSON)."
	}
	if compatV1 {
		base += " Legacy cks.context.* compatibility tools are also enabled."
	}
	if governance {
		base += " Opt-in governance tools (code_record_decision, code_check_intent_conflict, code_prepare_commit_rationale) are enabled; staged decisions remain quarantined until human approval."
	}
	if ontologyTools {
		base += " Opt-in read-only ontology tools (ontology_lookup, ontology_assertions) are enabled."
	}
	return base
}

// BuildV2Embedder constructs the v2 vector embedder according to opts and
// optionally inspects store metadata when --embedder=auto.
func BuildV2Embedder(store *pkgsqlite.Store, opts V2ServeOptions) (v2vector.Embedder, func() error, error) {
	kind := strings.ToLower(strings.TrimSpace(opts.Embedder))
	if kind == "" {
		kind = "hash"
	}
	if (opts.OllamaSet || strings.TrimSpace(opts.OllamaModel) != "") && !opts.EmbedderSet {
		kind = "ollama"
	}

	if kind == "auto" {
		if store != nil {
			if storedModel, storedDim, total, err := store.DetectVectorEmbedConfig(); err == nil && total > 0 && storedModel != "" {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(storedModel)), "local-hash") {
					dims := storedDim
					if opts.EmbedDim > 0 {
						dims = opts.EmbedDim
					}
					if dims <= 0 {
						dims = v2vector.DefaultDims
					}
					return v2vector.NewLocalHashEmbedder(dims), nil, nil
				}
				endpoint := strings.TrimSpace(opts.OllamaURL)
				if endpoint == "" {
					endpoint = v2vector.DefaultOllamaEndpoint
				}
				targetDim := storedDim
				if opts.EmbedDim > 0 {
					targetDim = opts.EmbedDim
				}
				adapter, err := v2vector.NewOllamaEmbedderAdapter(v2vector.OllamaOptions{
					Endpoint:  endpoint,
					ModelName: storedModel,
					TargetDim: targetDim,
				})
				if err != nil {
					return nil, nil, fmt.Errorf("init v2 ollama embedder (%s): %w", storedModel, err)
				}
				return adapter, adapter.Close, nil
			}
		}
		dims := opts.EmbedDim
		if dims <= 0 {
			dims = v2vector.DefaultDims
		}
		return v2vector.NewLocalHashEmbedder(dims), nil, nil
	}

	switch kind {
	case "hash", "local-hash", "mock":
		dims := opts.EmbedDim
		if dims <= 0 {
			dims = v2vector.DefaultDims
		}
		return v2vector.NewLocalHashEmbedder(dims), nil, nil
	case "ollama":
		modelName := strings.TrimSpace(opts.EmbedModel)
		if !opts.EmbedModelSet && strings.TrimSpace(opts.OllamaModel) != "" {
			modelName = strings.TrimSpace(opts.OllamaModel)
		}
		if modelName == "" {
			modelName = v2vector.DefaultOllamaModel
		}
		endpoint := strings.TrimSpace(opts.OllamaURL)
		if endpoint == "" {
			endpoint = v2vector.DefaultOllamaEndpoint
		}
		adapter, err := v2vector.NewOllamaEmbedderAdapter(v2vector.OllamaOptions{
			Endpoint:  endpoint,
			ModelName: modelName,
			TargetDim: opts.EmbedDim,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("init v2 ollama embedder (%s): %w", modelName, err)
		}
		return adapter, adapter.Close, nil
	default:
		return nil, nil, fmt.Errorf("invalid --embedder %q (supported: hash, ollama, auto)", opts.Embedder)
	}
}
