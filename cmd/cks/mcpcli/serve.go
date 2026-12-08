// Command cks-mcp serves the cks composer pipeline over an MCP (Model
// Context Protocol) stdio transport.
//
// The server registers the agent-facing cks.context.* and cks.ops.* tools.
// See internal/system/mcp for handler details.
//
// Backend wiring:
//   - ckg: if config.Backends.CKG.Path is set, the binary opens a real
//     ckg SQLite store via ckgclient.NewReal. When empty, it falls back
//     to the Smart Dummy.
//   - ckv: if config.Backends.CKV.Path is set, the binary opens the index
//     in-process via ckvclient.NewReal (pkg/ckv + an Ollama bge-m3 embedder
//     constructed here and shared with the intent classifier) — no
//     subprocess. When the path is empty, or Ollama is unreachable, it
//     falls back to the Smart Dummy and cks.ops.health reports "degraded".
//
// The swap surface is intentionally a constructor choice in this file,
// not a composer change: the composer depends on the ckg/ckv Client
// interfaces, not on their implementations.
//
// Usage:
//
//	cks-mcp -config ./policies/cks.yaml.example
//
// If -config is omitted, config.Default() supplies sane defaults; the
// sanitize ruleset is still loaded from disk when SanitizeConfig.RulesPath
// is set (the policies/sanitization_rules.yaml baseline is required for
// any non-trivial use).
package mcpcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	v2composer "github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/setup"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	v2vector "github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/system/backendmeasure"
	"github.com/0xmhha/knowledge-system/internal/system/ckgclient"
	"github.com/0xmhha/knowledge-system/internal/system/ckvclient"
	"github.com/0xmhha/knowledge-system/internal/system/composer"
	"github.com/0xmhha/knowledge-system/internal/system/composer/budget"
	"github.com/0xmhha/knowledge-system/internal/system/composer/intent"
	"github.com/0xmhha/knowledge-system/internal/system/composer/sanitize"
	"github.com/0xmhha/knowledge-system/internal/system/composer/stage1"
	"github.com/0xmhha/knowledge-system/internal/system/composer/stage2"
	"github.com/0xmhha/knowledge-system/internal/system/composer/stage3"
	"github.com/0xmhha/knowledge-system/internal/system/config"
	"github.com/0xmhha/knowledge-system/internal/system/debugtrace"
	"github.com/0xmhha/knowledge-system/internal/system/embedder"
	"github.com/0xmhha/knowledge-system/internal/system/footprint"
	"github.com/0xmhha/knowledge-system/internal/system/maintenance"
	cksmcp "github.com/0xmhha/knowledge-system/internal/system/mcp"
	"github.com/0xmhha/knowledge-system/internal/system/netutil"
	"github.com/0xmhha/knowledge-system/internal/system/vocab"
	"github.com/0xmhha/knowledge-system/pkg/sourcepath"
	"github.com/0xmhha/knowledge-system/pkg/vector/embed/ollama"
	ckvtypes "github.com/0xmhha/knowledge-system/pkg/vector/types"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

// builderVersion is stamped into the MCP server name/version handshake and
// into cks.ops.health responses. The canonical copy lives in package main
// (cmd/cks) so the historical -X main.builderVersion ldflags injection keeps
// working; NewCmd copies it here.
var builderVersion = "cks-mcp/0.0.1-dev"

// NewCmd builds the `cks mcp` command group: the fused MCP server in the
// foreground, its supervised-instance verbs (up/down/reload/...), and the
// config helpers (gen-config, client-config). version is the build stamp
// injected into package main.
func NewCmd(version string) *cobra.Command {
	if version != "" {
		builderVersion = version
	}

	var (
		configPath            string
		nameOverride          string
		httpAddrOverride      string
		portOverride          string
		engineVersion         string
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
	)
	mcpCmd := &cobra.Command{
		Use:     "mcp",
		Aliases: []string{"serve"},
		Short:   "Serve the fused knowledge MCP server (foreground)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			if portOverride != "" && httpAddrOverride != "" {
				return fmt.Errorf("--port and --http-addr are mutually exclusive (--http-addr already carries a port)")
			}
			eng := strings.ToLower(strings.TrimSpace(engineVersion))
			if eng == "" {
				eng = "v1"
			}
			switch eng {
			case "v1":
				return run(ctx, configPath, nameOverride, httpAddrOverride, portOverride)
			case "v2":
				if portOverride != "" || httpAddrOverride != "" {
					return fmt.Errorf("--engine=v2 supports stdio transport only (--port and --http-addr are only valid with --engine=v1)")
				}
				return runV2(ctx, v2ServeOptions{
					ConfigPath:            configPath,
					NameOverride:          nameOverride,
					V2DBPath:              v2DBPath,
					DatasetDir:            datasetDir,
					CKGPath:               ckgPath,
					Embedder:              embedderKind,
					EmbedModel:            embedModel,
					OllamaModel:           ollamaModel,
					EmbedDim:              embedDim,
					OllamaURL:             ollamaURL,
					CompatV1Tools:         compatV1Tools,
					EnableGovernanceTools: enableGovernanceTools,
					OllamaSet:             cmd.Flags().Changed("ollama-model"),
					EmbedderSet:           cmd.Flags().Changed("embedder"),
					EmbedModelSet:         cmd.Flags().Changed("embed-model"),
				}, cmd.InOrStdin(), cmd.OutOrStdout())
			default:
				return fmt.Errorf("invalid --engine %q (supported: v1, v2)", engineVersion)
			}
		},
	}
	mcpCmd.Flags().StringVar(&configPath, "config", "", "path to cks.yaml (optional; falls back to defaults)")
	mcpCmd.Flags().StringVar(&nameOverride, "name", "", "override config name (MCP instance name) — for running several instances")
	mcpCmd.Flags().StringVar(&portOverride, "port", "", "serve on this port instead of the configured one; the host is kept (or 127.0.0.1 when the config names none)")
	mcpCmd.Flags().StringVar(&httpAddrOverride, "http-addr", "", "full host:port override when you need to name the interface yourself; prefer --port")
	mcpCmd.Flags().StringVar(&engineVersion, "engine", "v1", "retrieval engine version (v1|v2)")
	mcpCmd.Flags().StringVar(&v2DBPath, "v2-db", "", "path to unified graph_v2.db (or directory containing it) when --engine=v2")
	mcpCmd.Flags().StringVar(&datasetDir, "dataset", "", "dataset directory (<dataset>/graph_v2.db) when --engine=v2")
	mcpCmd.Flags().StringVar(&ckgPath, "ckg", "", "fallback path to graph_v2.db or graph directory when --engine=v2")
	mcpCmd.Flags().StringVar(&embedderKind, "embedder", "hash", "dense embedder backend for --engine=v2 (hash|ollama|auto; defaults to ollama when --ollama-model is set)")
	mcpCmd.Flags().StringVar(&embedModel, "embed-model", v2vector.DefaultOllamaModel, "Ollama embedding model name for --engine=v2 (default: qwen3-embedding:0.6b; recommended high-precision: qwen3-embedding:4b with --embed-dim 512)")
	mcpCmd.Flags().StringVar(&ollamaModel, "ollama-model", "", "Ollama model name (implies --embedder=ollama unless --embedder is explicitly set)")
	mcpCmd.Flags().IntVar(&embedDim, "embed-dim", 0, "embedding dimension (0 = native Ollama dim or 256 for hash; recommended high-precision: 512 with qwen3-embedding:4b)")
	mcpCmd.Flags().StringVar(&ollamaURL, "ollama-url", v2vector.DefaultOllamaEndpoint, "Ollama API base URL for --engine=v2 --embedder=ollama")
	mcpCmd.Flags().BoolVar(&compatV1Tools, "compat-v1-tools", false, "also register the 3 legacy cks.context.* compatibility shims over v2")
	mcpCmd.Flags().BoolVar(&enableGovernanceTools, "enable-governance-tools", false, "also register the 3 opt-in knowledge governance tools over v2 (opens graph_v2.db read-write)")

	// The daemon verbs (supervised HTTP instances of this same binary) and the
	// config helpers keep their existing pflag-based run functions and tests;
	// DisableFlagParsing hands the raw args through unchanged.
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
	// service: this instance as a launchd agent (macOS), its watchdog, and the
	// recovery routine both the watchdog and a remote operator call.
	mcpCmd.AddCommand(newServiceCmd())
	mcpCmd.AddCommand(newComparisonCmd())
	mcpCmd.AddCommand(&cobra.Command{
		Use:                "client-config",
		Short:              "Print a ready-to-paste MCP client entry for a --config'd instance",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPrintMCPConfig(args, cmd.OutOrStdout())
		},
	})
	return mcpCmd
}

func run(ctx context.Context, configPath, nameOverride, httpAddrOverride, portOverride string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return fmt.Errorf("config_invalid: load config: %w", err)
	}
	// Launch-time overrides let one dataset config back several instances,
	// each on its own port + name, without editing the file. The effective
	// name is always echoed in cks.ops.health, so which instance a caller
	// reached stays unambiguous.
	if nameOverride != "" {
		cfg.Name = nameOverride
	}
	// An empty name defaults to the deployment namespace root, so the instance
	// reports a stable identity (in cks.ops.health, /healthz, and the log) instead
	// of a blank name — matching the documented default and the tool namespace.
	if cfg.Name == "" {
		cfg.Name = cksmcp.DefaultInstanceName()
	}
	if err := overrideListen(cfg, portOverride, httpAddrOverride); err != nil {
		return err
	}

	// Resolve dataset symlinks once at startup so the instance pins a concrete immutable version for its whole lifetime
	// (the `current` pointer may move underneath; we never re-resolve). The
	// resolved paths are what health reports — identity stays provable.
	datasetVersion := resolveDatasetPaths(cfg)
	leases, err := pinDatasetReaders(cfg)
	if err != nil {
		return fmt.Errorf("pin dataset readers: %w", err)
	}
	defer func() {
		for _, lease := range leases {
			_ = lease.Close()
		}
	}()

	// Single source of truth for the indexed tree: when the config leaves
	// source_root empty, derive it from the graph manifest's src_root (baked in
	// at build time). This removes the config↔dataset duplication that would
	// otherwise need a consistency assertion; staleness (tree moved past the
	// indexed commit) is still surfaced by the startup alignment check.
	if derived := deriveSourceRoot(cfg); derived != "" {
		log.Printf("cks-mcp: source_root derived from graph manifest: %s", derived)
	}
	var evidenceVersionDir string
	var retainedReader sourcepath.Reader
	graphDir := filepath.Dir(cfg.Backends.CKG.Path)
	if filepath.Base(graphDir) == "graph" && filepath.Clean(cfg.Backends.CKV.Path) == filepath.Join(filepath.Dir(graphDir), "vector") {
		evidenceVersionDir = filepath.Dir(graphDir)
		if _, statErr := os.Lstat(filepath.Join(evidenceVersionDir, "sources")); statErr == nil {
			retainedReader, err = setup.OpenRetainedSourceReader(ctx, evidenceVersionDir)
			if err != nil {
				return fmt.Errorf("mount retained source: %w", err)
			}
		}
	}

	ruleset, err := loadRuleset(cfg.Sanitize.RulesPath)
	if err != nil {
		return fmt.Errorf("config_invalid: load sanitize ruleset: %w", err)
	}

	be, err := buildBackends(ctx, cfg, retainedReader)
	if err != nil {
		return err
	}
	defer be.close()

	// Startup alignment assert (Q4): ckg↔ckv coordinates must match or the
	// instance serves health-only (serviceable=false, fail-loud).
	alignment := computeStartupAlignment(ctx, cfg, be, datasetVersion)
	if alignment != nil && !alignment.OK {
		log.Printf("cks-mcp: ALIGNMENT FAILED — serving non-serviceable for diagnosis: %s", alignment.Reason)
	} else if alignment != nil {
		for _, w := range alignment.Warnings {
			log.Printf("cks-mcp: alignment warning: %s", w)
		}
	}

	fp, fpCloser, err := buildFootprint(cfg.Logging)
	if err != nil {
		return fmt.Errorf("build footprint: %w", err)
	}
	defer func() { _ = fpCloser() }()

	// Pinned datasets read verified archive bytes directly. Legacy datasets
	// still resolve cited lines against the configured source/document roots;
	// those trees must match the indexed commit.
	// DocsRoots (from the ckv index manifest) let the fetcher resolve
	// doc/markdown corpus citations, which live outside SourceRoot. Only
	// the Real ckv backend has a manifest; Dummy/Degraded contribute none.
	var docsRoots []string
	if rv, ok := be.ckv.(*ckvclient.Real); ok {
		docsRoots = rv.DocsRoots()
	}
	fetcher := &budget.FilesystemFetcher{Root: cfg.Backends.CKG.SourceRoot, DocsRoots: docsRoots, ReadSource: retainedReader}

	vocabResolver, err := buildVocabResolver(cfg.Vocab.GlossaryPath)
	if err != nil {
		return fmt.Errorf("vocab.Load: %w", err)
	}

	var measurements *backendmeasure.Recorder
	composerCtx := ctx
	var startupScope *backendmeasure.Scope
	if cfg.Logging.MeasureBackendCalls {
		measurements = &backendmeasure.Recorder{Emit: func(ctx context.Context, summary backendmeasure.Summary) {
			fp.Event(ctx, "measurement.backend_calls", zap.Any("summary", summary))
		}}
		be.ckv = backendmeasure.WrapCKV(be.ckv)
		be.ckg = backendmeasure.WrapCKG(be.ckg)
		be.intentEmb = backendmeasure.WrapIntent(be.intentEmb)
		composerCtx, startupScope = measurements.Begin(ctx, "", "startup.intent_anchors")
	}
	c, err := buildComposer(composerCtx, be.ckg, be.ckv, be.intentEmb, fetcher, ruleset, vocabResolver, fp,
		cfg.Semantic.OntologyMode != "", cfg.Retrieval.EffectiveRecallK(),
		ontologyOptions(cfg.Semantic, evidenceVersionDir, cfg.Backends.CKG.SourceRoot, be.ckv, cfg.Retrieval.EffectiveRecallK())...)
	if startupScope != nil {
		outcome := "returned"
		if err != nil {
			outcome = "startup_error"
		}
		startupScope.Finish(outcome)
	}
	if err != nil {
		return fmt.Errorf("build composer: %w", err)
	}
	evidenceSanitizer, err := sanitize.New(ruleset)
	if err != nil {
		return fmt.Errorf("build evidence sanitizer: %w", err)
	}

	// Own the async job registry so its in-flight builds are cancelled on
	// shutdown rather than orphaned as detached subprocesses.
	jobs := setup.NewJobs(nil)
	defer jobs.Shutdown()

	deps := cksmcp.Deps{
		BackendMeasurements:  measurements,
		Composer:             c,
		EvidenceVersionDir:   evidenceVersionDir,
		EvidenceSanitizer:    evidenceSanitizer,
		SemanticStorePath:    cfg.Semantic.StorePath,
		SemanticOntologyMode: cfg.Semantic.OntologyMode,
		SemanticBudgetMS:     cfg.Semantic.OntologyBudgetMS,
		EvidenceSourceRoot:   cfg.Backends.CKG.SourceRoot,
		TypeNeighbors:        cfg.Retrieval.TypeNeighbors,
		CKG:                  be.ckg,
		CKV:                  be.ckv,
		Vocab:                vocabResolver,
		BuilderVersion:       builderVersion,
		Alignment:            alignment,
		InstanceName:         cfg.Name,
		InstanceDescription:  cfg.Description,
		Embed:                be.cap,
		Index: cksmcp.IndexConfig{
			CKVBinary:        cfg.Backends.CKV.BinaryPath,
			CKGBinary:        cfg.Backends.CKG.BinaryPath,
			CKVDataPath:      cfg.Backends.CKV.Path,
			CKGDataPath:      cfg.Backends.CKG.Path,
			SourceRoot:       cfg.Backends.CKG.SourceRoot,
			EmbedModel:       cfg.Backends.CKV.EmbedModel,
			OllamaURL:        cfg.Backends.CKV.OllamaURL,
			CKGPolicyFile:    cfg.Backends.CKG.PolicyFile,
			CKGBuildProfile:  cfg.Backends.CKG.BuildProfile,
			DomainProjectDir: cfg.Domain.ProjectDir,
			DomainCorpusDir:  cfg.Domain.CorpusDir,
		},
		Setup: cksmcp.SetupConfig{
			GraphBinary:  cfg.Backends.CKG.BinaryPath,
			VectorBinary: cfg.Backends.CKV.BinaryPath,
			OllamaURL:    cfg.Backends.CKV.OllamaURL,
			Jobs:         jobs,
		},
	}
	collections, err := buildCollection(ctx, cfg, ruleset, evidenceSanitizer, fp)
	if err != nil {
		return fmt.Errorf("config_invalid: collection backends could not be verified: %w", err)
	}
	if collections != nil {
		defer func() { _ = collections.Close() }()
		deps.Collection = collections
	}
	if len(cfg.Maintenance.Profiles) > 0 {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("config_invalid: maintenance executable unavailable")
		}
		service, err := maintenance.New(cfg.Maintenance.Profiles, self)
		if err != nil {
			return fmt.Errorf("config_invalid: maintenance profiles could not be verified: %w", err)
		}
		defer service.Close()
		deps.Maintenance = service
	}
	if cfg.Listen.ResolvedTransport() == "http" {
		name := cfg.Name // already defaulted to the namespace root above
		log.Printf("cks-mcp[%s]: serving Streamable HTTP on %s (allow_remote=%v, allowed_cidrs=%v)",
			name, cfg.Listen.HTTPAddr, cfg.Listen.AllowRemote, cfg.Listen.AllowedCIDRs)
		// Advertise a client-reachable URL: when bound to a wildcard address,
		// resolve this host's LAN IP so a remote agent knows where to connect.
		log.Printf("cks-mcp[%s]: reachable at http://%s/mcp", name, netutil.AdvertiseHostPort(cfg.Listen.HTTPAddr))
		return cksmcp.RunHTTP(ctx, deps, cfg.Listen.HTTPAddr, cksmcp.HTTPPolicy{
			AllowRemote:  cfg.Listen.AllowRemote,
			AllowedCIDRs: cfg.Listen.AllowedCIDRs,
		})
	}
	return cksmcp.Run(ctx, deps)
}

// buildCKGClient picks the real adapter when a path is configured and
// falls back to the Smart Dummy otherwise. The Dummy records each
// would-have-been ckg call on the Composer's instruction collector so
// the upstream LLM can fulfil the request via skills against the
// go-stablenet source tree. The returned closer should be deferred by
// the caller; the Dummy's closer is a no-op.
func buildCKGClient(path, sourceRoot string) (ckgclient.Client, func() error, error) {
	if path == "" {
		d := ckgclient.NewDummy()
		if sourceRoot != "" {
			d.SourcePath = sourceRoot
		}
		return d, d.Close, nil
	}
	real, err := ckgclient.NewReal(path)
	if err != nil {
		return nil, func() error { return nil }, err
	}
	return real, real.Close, nil
}

// buildVocabResolver loads the project glossary at the configured path
// and wraps it in a vocab.Resolver. An empty path skips loading and
// returns (nil, nil) — Stage 1 treats a nil resolver as "no expansion"
// and continues with the verbatim prompt, so vocab is strictly opt-in.
// A path that points at a missing or malformed file is fatal here; we
// would rather refuse to start than silently lose the expansion the
// operator asked for.
func buildVocabResolver(path string) (*vocab.Resolver, error) {
	if path == "" {
		return nil, nil
	}
	return vocab.Load(path)
}

// buildCKVClient picks the in-process ckv adapter (pkg/ckv imported
// directly, no subprocess) when a data path AND a working embedder are
// available, and falls back to the Smart Dummy otherwise. The fallback never
// errors — a configured-but-unavailable ckv degrades (Smart Dummy +
// degraded health) rather than crashing the server. The Dummy records
// each would-have-been ckv call on the Composer's instruction collector so
// the upstream LLM can fulfil the request via skills against go-stablenet.
func buildCKVClient(ctx context.Context, cfg config.CKVConfig, emb ckvtypes.Embedder, degradedReason, sourceRoot string, reader sourcepath.Reader) (ckvclient.Client, func() error, error) {
	withSource := func(d *ckvclient.Dummy) *ckvclient.Dummy {
		if sourceRoot != "" {
			d.SourcePath = sourceRoot
		}
		return d
	}
	if cfg.Path == "" {
		d := withSource(ckvclient.NewDummy())
		return d, d.Close, nil
	}
	if emb == nil {
		// Configured but the embedder couldn't be built (Ollama down).
		d := withSource(ckvclient.NewDegradedDummy(degradedReason))
		return d, d.Close, nil
	}
	real, err := ckvclient.NewReal(ctx, ckvclient.RealOpts{DataPath: cfg.Path, Embedder: emb,
		SourceRoot: sourceRoot, RetainedSource: reader != nil, SourceReader: reader})
	if err != nil {
		// ckv.Open failed (index identity mismatch, missing files): degrade
		// instead of crashing, and surface why via health.
		log.Printf("cks-mcp: ckv.Open failed (%v) — degraded mode", err)
		d := withSource(ckvclient.NewDegradedDummy(err.Error()))
		return d, d.Close, nil
	}
	return real, real.Close, nil
}

// backends bundles the assembled ckg/ckv clients, the intent embedder, and the
// embedding Capability, with a single composite closer. buildBackends is the
// one place the degrade-vs-crash policy lives: ckg failure is fatal (no graph,
// no citations), while an embedder/ckv failure degrades to the Smart Dummy and
// a non-serviceable health status rather than crashing.
type backends struct {
	ckg       ckgclient.Client
	ckv       ckvclient.Client
	intentEmb intent.Embedder
	cap       embedder.Capability
	close     func()
}

func buildBackends(ctx context.Context, cfg *config.Config, reader sourcepath.Reader) (*backends, error) {
	sourceRoot := cfg.Backends.CKG.SourceRoot

	ckg, ckgCloser, err := buildCKGClient(cfg.Backends.CKG.Path, sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("build ckg client: %w", err)
	}

	// Construct the embedding backend once and share it between the ckv
	// adapter and the intent classifier (one model space). The Capability
	// is captured even on failure so health can report the intended model.
	var (
		ckvEmb         ckvtypes.Embedder
		cap            embedder.Capability
		degradedReason string
	)
	if cfg.Backends.CKV.Path != "" {
		var observer ollama.HTTPObserver
		if cfg.Logging.MeasureBackendCalls {
			observer = backendmeasure.BeginHTTP
		}
		emb, c, embErr := embedder.OpenWithCache(cfg.Backends.CKV.Provider, cfg.Backends.CKV.EmbedModel, cfg.Backends.CKV.OllamaURL, cfg.Backends.CKV.EmbedDim, cfg.Backends.CKV.QueryPrefixPolicy, cfg.Backends.CKV.EmbeddingCacheEntries, observer)
		cap = c
		if embErr != nil {
			degradedReason = embErr.Error()
			log.Printf("cks-mcp: ckv embedder unavailable (%v) — degraded mode", embErr)
		} else {
			ckvEmb = emb
		}
	} else {
		cap = embedder.Capability{
			Provider: cfg.Backends.CKV.Provider,
			Model:    cfg.Backends.CKV.EmbedModel,
			Endpoint: cfg.Backends.CKV.OllamaURL,
		}
	}

	ckv, ckvCloser, err := buildCKVClient(ctx, cfg.Backends.CKV, ckvEmb, degradedReason, sourceRoot,
		reader)
	if err != nil {
		_ = ckgCloser()
		return nil, fmt.Errorf("build ckv client: %w", err)
	}

	// Intent embedder: the shared adapter when available; otherwise a fake so
	// the pipeline still constructs. The serviceability gate refuses real work
	// in this state, so the fake only keeps the wiring valid — it never serves
	// a degraded pack. Dim matches the model so downstream assumptions hold.
	var intentEmb intent.Embedder
	if ckvEmb != nil {
		intentEmb = intentEmbedderAdapter{e: ckvEmb}
	} else {
		dim := cap.Dim
		if dim == 0 {
			dim = 1024
		}
		intentEmb = &intent.FakeEmbedder{Dim: dim}
	}

	return &backends{
		ckg:       ckg,
		ckv:       ckv,
		intentEmb: intentEmb,
		cap:       cap,
		close:     func() { _ = ckvCloser(); _ = ckgCloser() },
	}, nil
}

// intentEmbedderAdapter bridges a ckv types.Embedder (batch API) to the
// intent package's single-text Embedder, so one Ollama adapter serves both
// the ckv chunk space and the intent anchor space.
type intentEmbedderAdapter struct{ e ckvtypes.Embedder }

var _ intent.BatchEmbedder = intentEmbedderAdapter{}

// EmbedBatch uses the existing passage API, exactly as scalar intent embedding
// does. Only a declared raw transform and physical batch budget permit grouping.
// Unknown capabilities retain one-input requests; errors never cause retries.
func (a intentEmbedderAdapter) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	id := a.e.Identity()
	budget := id.RuntimeBatchTokens
	dim := a.e.Dimension()
	group := id.PassageTransform == "raw:v1" && budget > 4
	result := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + 1
		if group && len(texts[start]) <= budget-4 {
			// Raw UTF-8 bytes conservatively bound input tokens; reserve four
			// additional tokens per input for encoder boundary markers.
			used := len(texts[start]) + 4
			for end < len(texts) && len(texts[end]) <= budget-4 && len(texts[end])+4 <= budget-used {
				used += len(texts[end]) + 4
				end++
			}
		}
		vecs, err := a.e.Embed(ctx, append([]string(nil), texts[start:end]...))
		if err != nil {
			return nil, err
		}
		if len(vecs) != end-start {
			return nil, fmt.Errorf("intent batch returned %d vectors for %d texts", len(vecs), end-start)
		}
		for _, vec := range vecs {
			if len(vec) == 0 || (dim > 0 && len(vec) != dim) {
				return nil, fmt.Errorf("intent batch returned dimension %d, expected %d", len(vec), dim)
			}
			result = append(result, append([]float32(nil), vec...))
		}
		start = end
	}
	return result, nil
}

func (a intentEmbedderAdapter) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := a.e.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, fmt.Errorf("ckv embedder returned empty vector for intent text")
	}
	return vecs[0], nil
}

// overrideListen applies the launch-time address overrides. Asking to serve
// somewhere implies HTTP transport: multi-instance callers move a
// stdio-defaulted config onto a reachable port without editing the file.
//
// --port keeps the configured host and moves only the port, so a config bound
// to a LAN address stays reachable there; --http-addr names the whole
// host:port. Only a config with no address at all falls back to loopback.
//
// The one thing this must never do is quietly serve somewhere other than
// where the operator said. An empty host is the wildcard form (":8930", every
// interface) and is preserved as-is; an address that does not parse is
// reported, because guessing at it is how a LAN deployment comes back up
// answering only itself.
func overrideListen(cfg *config.Config, port, httpAddr string) error {
	if port != "" {
		host, err := hostForPortOverride(cfg.Listen.HTTPAddr)
		if err != nil {
			return err
		}
		cfg.Listen.HTTPAddr = net.JoinHostPort(host, port)
		cfg.Listen.Transport = "http"
	}
	if httpAddr != "" {
		cfg.Listen.HTTPAddr = httpAddr
		cfg.Listen.Transport = "http"
	}
	return nil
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
	return host, nil // "" here is the wildcard form, preserved as-is
}

func loadConfig(path string) (*config.Config, error) {
	if path == "" {
		c := config.Default()
		if err := c.Validate(); err != nil {
			return nil, err
		}
		return c, nil
	}
	return config.Load(path)
}

func loadRuleset(path string) (*config.SanitizeRuleset, error) {
	if path == "" {
		// Minimal NOOP ruleset for dev. Production deployments MUST point
		// Sanitize.RulesPath at the project baseline.
		rs := &config.SanitizeRuleset{
			Version: 1,
			Rules: []config.SanitizeRule{{
				ID: "NOOP", Pattern: `__no_match__`, Action: "drop", Severity: config.SeverityLow,
			}},
		}
		if err := rs.Validate(); err != nil {
			return nil, err
		}
		return rs, nil
	}
	return config.LoadSanitizeRuleset(path)
}

func buildComposer(
	ctx context.Context,
	ckg ckgclient.Client,
	ckv ckvclient.Client,
	embedder intent.Embedder,
	fetcher budget.BodyFetcher,
	ruleset *config.SanitizeRuleset,
	vocabResolver *vocab.Resolver,
	fp *footprint.Logger,
	rawQueryFirst bool,
	recallK int,
	stage2Options ...stage2.Option,
) (*composer.Composer, error) {
	intentOpts, err := intent.OptionsFromEnv()
	if err != nil {
		return nil, err
	}
	ic, err := intent.New(ctx, embedder, append([]intent.Option{intent.WithFootprint(fp)}, intentOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("intent.New: %w", err)
	}
	stage1Config := stage1.DefaultConfig()
	stage1Config.InitialK = recallK
	stage1Opts := []stage1.Option{stage1.WithFootprint(fp), stage1.WithConfig(stage1Config)}
	if rawQueryFirst {
		stage1Opts = append(stage1Opts, stage1.WithRawQueryFirst())
	}
	if vocabResolver != nil {
		stage1Opts = append(stage1Opts, stage1.WithVocab(vocabResolver))
	}
	s1, err := stage1.New(ckv, ckg, stage1Opts...)
	if err != nil {
		return nil, fmt.Errorf("stage1.New: %w", err)
	}
	s2, err := stage2.New(ckg, append([]stage2.Option{stage2.WithFootprint(fp)}, stage2Options...)...)
	if err != nil {
		return nil, fmt.Errorf("stage2.New: %w", err)
	}
	s3, err := stage3.New(ckg, stage3.WithFootprint(fp))
	if err != nil {
		return nil, fmt.Errorf("stage3.New: %w", err)
	}
	// Evaluation runs set CKS_PACK_MAX_BODIES to compare pack sizes on the
	// same index.
	budgetOpts, err := budget.OptionsFromEnv()
	if err != nil {
		return nil, err
	}
	b, err := budget.New(fetcher, append(budgetOpts, budget.WithFootprint(fp))...)
	if err != nil {
		return nil, fmt.Errorf("budget.New: %w", err)
	}
	san, err := sanitize.New(ruleset, sanitize.WithFootprint(fp))
	if err != nil {
		return nil, fmt.Errorf("sanitize.New: %w", err)
	}
	opts := []composer.Option{
		composer.WithBuilderVersion(builderVersion),
		composer.WithFootprint(fp),
	}
	// Evaluation runs set CKS_DEBUG_TRACE to a JSONL path to record every
	// retrieval algorithm's input and output per compose call.
	if path := os.Getenv(debugtrace.EnvPath); path != "" {
		opts = append(opts, composer.WithDebugTrace(debugtrace.SharedFileSink(path)))
	}
	return composer.New(ic, s1, s2, s3, b, san, opts...)
}

// buildFootprint constructs a footprint.Logger based on logging config.
//
// Output policy: when LoggingConfig.FootprintDir is set, events go to
// <dir>/cks-mcp.jsonl (rotation deferred to ops). When empty, events go
// to stderr — MCP stdio reserves stdout for JSON-RPC frames, so stderr
// is the only safe in-band sink.
//
// Returns a Logger plus a closer the caller defers; the closer flushes
// any buffered records and closes the file when applicable.
func buildFootprint(cfg config.LoggingConfig) (*footprint.Logger, func() error, error) {
	mode := footprint.ModeProd
	if cfg.Mode == "dev" {
		mode = footprint.ModeDev
	}
	level := footprint.Level(cfg.Level)
	if level == "" {
		level = footprint.LevelInfo
	}

	var (
		writer     io.Writer = os.Stderr
		fileCloser io.Closer
	)
	if cfg.FootprintDir != "" {
		if err := os.MkdirAll(cfg.FootprintDir, 0o755); err != nil {
			return nil, func() error { return nil }, fmt.Errorf("mkdir %q: %w", cfg.FootprintDir, err)
		}
		f, err := os.OpenFile(filepath.Join(cfg.FootprintDir, "cks-mcp.jsonl"),
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, func() error { return nil }, err
		}
		writer = f
		fileCloser = f
	}

	fp, err := footprint.New(footprint.Config{
		Writer: writer,
		Mode:   mode,
		Level:  level,
	})
	if err != nil {
		if fileCloser != nil {
			_ = fileCloser.Close()
		}
		return nil, func() error { return nil }, err
	}
	closer := func() error {
		err := fp.Sync()
		if fileCloser != nil {
			if cerr := fileCloser.Close(); err == nil {
				err = cerr
			}
		}
		return err
	}
	return fp, closer, nil
}

// resolveDatasetPaths resolves symlinks in the two dataset paths ONCE and
// rewrites cfg in place, so the instance pins a concrete immutable version
// even when the config points at a moving `current` pointer (blue-green
// reindex). Returns the "@<ver>" dataset-version label
// when the resolved path uses the versioned layout ("" for legacy layouts).
func resolveDatasetPaths(cfg *config.Config) string {
	version := ""
	resolve := func(p string) string {
		if p == "" {
			return p
		}
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			return p // missing paths surface later via backend open errors
		}
		return r
	}
	cfg.Backends.CKG.Path = resolve(cfg.Backends.CKG.Path)
	cfg.Backends.CKV.Path = resolve(cfg.Backends.CKV.Path)
	for _, p := range []string{cfg.Backends.CKG.Path, cfg.Backends.CKV.Path} {
		for _, seg := range strings.Split(p, string(filepath.Separator)) {
			if i := strings.Index(seg, "@"); i > 0 {
				version = seg[i+1:]
			}
		}
	}
	return version
}

// Pin each concrete version before opening backends or retained source. Backend
// and temporary source cleanup defers run before these reader leases close.
func pinDatasetReaders(cfg *config.Config) ([]*setup.ReaderLease, error) {
	if err := validatePinnedBackendPair(cfg); err != nil {
		return nil, err
	}
	leases := []*setup.ReaderLease{}
	seen := map[string]bool{}
	for _, path := range []string{cfg.Backends.CKG.Path, cfg.Backends.CKV.Path, cfg.Semantic.StorePath} {
		if path == "" {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = resolved
		}
		for dir := absolute; dir != ""; dir = filepath.Dir(dir) {
			if info, err := os.Lstat(filepath.Join(dir, "dataset-identity.json")); err == nil && info.Mode().IsRegular() {
				if !seen[dir] {
					lease, err := setup.PinVersionReader(dir)
					if err != nil {
						// Error path: releasing already-acquired read leases is
						// best-effort; the PinVersionReader error is what we report.
						for _, l := range leases {
							_ = l.Close()
						}
						return nil, err
					}
					if lease != nil {
						leases = append(leases, lease)
					}
					seen[dir] = true
				}
				break
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return leases, nil
}

// deriveSourceRoot fills cfg.Backends.CKG.SourceRoot from the graph manifest's
// src_root when the config leaves it empty, making the dataset (built against a
// known tree, recorded in its manifest) the single source of truth. The config
// then need not duplicate source_root — which is what would otherwise require a
// config↔dataset consistency check. Returns the value it set, or "" when
// source_root was already configured or the manifest could not be read.
// Call after resolveDatasetPaths so the graph path is the resolved concrete one.
func deriveSourceRoot(cfg *config.Config) string {
	if cfg.Backends.CKG.SourceRoot != "" || cfg.Backends.CKG.Path == "" {
		return ""
	}
	buf, err := os.ReadFile(filepath.Join(filepath.Dir(cfg.Backends.CKG.Path), "manifest.json"))
	if err != nil {
		return ""
	}
	var m struct {
		SrcRoot string `json:"src_root"`
	}
	if err := json.Unmarshal(buf, &m); err != nil || m.SrcRoot == "" {
		return ""
	}
	cfg.Backends.CKG.SourceRoot = m.SrcRoot
	return m.SrcRoot
}

// computeStartupAlignment gathers the ckg/ckv coordinates and evaluates the
// two-tier alignment assert (Q4). Best-effort on inputs: a missing manifest
// or unavailable git degrade to warnings inside ComputeAlignment, never a
// startup failure — fail-loud happens through serviceable=false, not a crash.
func computeStartupAlignment(ctx context.Context, cfg *config.Config, be *backends, datasetVersion string) *cksmcp.AlignmentReport {
	in := cksmcp.AlignmentInputs{
		ConfigSourceRoot: cfg.Backends.CKG.SourceRoot,
		DatasetVersion:   datasetVersion,
	}
	if h, err := be.ckg.Health(ctx); err == nil {
		in.CKGSrcCommit = h.IndexedHead
		in.CKGSchema = h.SchemaVersion
		in.CKGDigest = h.GraphDigest // empty on pre-digest graphs; assert stays commit-only
	}
	if cfg.Backends.CKG.Path != "" {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(cfg.Backends.CKG.Path), "manifest.json")); err == nil {
			in.CKGManifest = raw
		}
	}
	if cfg.Backends.CKV.Path != "" {
		in.CKVConfigured = true
		if raw, err := os.ReadFile(filepath.Join(cfg.Backends.CKV.Path, "manifest.json")); err == nil {
			in.CKVManifest = raw
		}
	}
	if rv, ok := be.ckv.(*ckvclient.Real); ok {
		missing, err := rv.UnretainedFiles(ctx)
		if err != nil {
			log.Printf("cks-mcp: retained source coverage check failed: %v", err)
		}
		in.UnretainedFiles = missing
	}
	if cfg.Backends.CKG.SourceRoot != "" {
		out, err := exec.CommandContext(ctx, "git", "-C", cfg.Backends.CKG.SourceRoot,
			"rev-parse", "HEAD").Output()
		if err == nil {
			in.SourceHead = strings.TrimSpace(string(out))
		}
	}
	return cksmcp.ComputeAlignment(in)
}

type v2ServeOptions struct {
	ConfigPath            string
	NameOverride          string
	V2DBPath              string
	DatasetDir            string
	CKGPath               string
	Embedder              string
	EmbedModel            string
	OllamaModel           string
	EmbedDim              int
	OllamaURL             string
	CompatV1Tools         bool
	EnableGovernanceTools bool
	OllamaSet             bool
	EmbedderSet           bool
	EmbedModelSet         bool
}

func runV2(ctx context.Context, opts v2ServeOptions, in io.Reader, out io.Writer) error {
	srv, cleanup, err := initV2Server(opts)
	if err != nil {
		return err
	}
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	return serveV2Stdio(ctx, srv, in, out)
}

func initV2Server(opts v2ServeOptions) (*mcpserver.MCPServer, func() error, error) {
	dbPath, cfgName, err := resolveV2DBPath(opts)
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

	var v2Store *v2sqlite.Store
	if opts.EnableGovernanceTools {
		v2Store, err = v2sqlite.Open(dbPath)
		if err == nil {
			if merr := v2Store.Migrate(); merr != nil {
				_ = v2Store.Close()
				return nil, nil, fmt.Errorf("migrate graph_v2.db for governance: %w", merr)
			}
		}
	} else {
		v2Store, err = v2sqlite.OpenReadOnly(dbPath)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open graph_v2.db: %w", err)
	}

	emb, embClose, err := buildV2Embedder(v2Store, opts)
	if err != nil {
		_ = v2Store.Close()
		return nil, nil, err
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
		instanceName = strings.TrimSpace(cfgName)
	}
	if instanceName == "" {
		instanceName = cksmcp.DefaultInstanceName()
	}

	bridge := v2vector.NewBridge(v2Store, emb)
	engine, err := v2composer.NewEngine(v2Store, bridge, v2composer.Options{
		ConfigName: instanceName,
	})
	if err != nil {
		_ = cleanup()
		return nil, nil, fmt.Errorf("init v2 composer engine: %w", err)
	}

	instructions := "CKS v2 7-tool compact read-only facade (CKX1 wire format by default; pass format=\"json\" for JSON)."
	if opts.CompatV1Tools {
		instructions += " Legacy cks.context.* compatibility tools are also enabled."
	}
	if opts.EnableGovernanceTools {
		instructions += " Opt-in governance tools (code_record_decision, code_check_intent_conflict, code_prepare_commit_rationale) are enabled; staged decisions remain quarantined until human approval."
	}

	srv := mcpserver.NewMCPServer(instanceName, builderVersion, mcpserver.WithInstructions(instructions))
	facade.Register(srv, engine, facade.Options{})
	if opts.CompatV1Tools {
		facade.RegisterCompatV1Tools(srv, engine, facade.Options{})
	}
	if opts.EnableGovernanceTools {
		gov, gerr := knowledge.NewGovernanceEngine(v2Store, bridge, knowledge.GovernanceOptions{})
		if gerr != nil {
			_ = cleanup()
			return nil, nil, fmt.Errorf("init v2 governance engine: %w", gerr)
		}
		facade.RegisterGovernanceTools(srv, gov)
	}
	return srv, cleanup, nil
}

func resolveV2DBPath(opts v2ServeOptions) (string, string, error) {
	var cfgName string
	if opts.V2DBPath != "" {
		p := filepath.Clean(opts.V2DBPath)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, "graph_v2.db"), cfgName, nil
		}
		return p, cfgName, nil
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
					return resolved, cfgName, nil
				}
			}
			if info, serr := os.Stat(cand); serr == nil && !info.IsDir() {
				return cand, cfgName, nil
			}
		}
		return filepath.Join(root, "graph_v2.db"), cfgName, nil
	}
	if opts.CKGPath != "" {
		p := filepath.Clean(opts.CKGPath)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, "graph_v2.db"), cfgName, nil
		}
		if filepath.Base(p) == "graph_v2.db" {
			return p, cfgName, nil
		}
		sibling := filepath.Join(filepath.Dir(p), "graph_v2.db")
		if _, err := os.Stat(sibling); err == nil {
			return sibling, cfgName, nil
		}
		return p, cfgName, nil
	}
	if opts.ConfigPath != "" {
		cfg, err := loadConfig(opts.ConfigPath)
		if err != nil {
			return "", "", fmt.Errorf("config_invalid: load config: %w", err)
		}
		cfgName = cfg.Name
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
		return "", cfgName, fmt.Errorf("config %q does not locate a graph_v2.db; pass --v2-db or --dataset", opts.ConfigPath)
	}
	return "", "", fmt.Errorf("--engine=v2 requires --v2-db, --dataset, or --ckg pointing to graph_v2.db")
}

func buildV2Embedder(store *v2sqlite.Store, opts v2ServeOptions) (v2vector.Embedder, func() error, error) {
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

func serveV2Stdio(ctx context.Context, srv *mcpserver.MCPServer, in io.Reader, out io.Writer) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	err := mcpserver.NewStdioServer(srv).Listen(sessionCtx, in, out)
	if err != nil && (ctx.Err() == nil || !errors.Is(err, ctx.Err())) {
		return fmt.Errorf("mcp v2: serve stdio: %w", err)
	}
	return nil
}
