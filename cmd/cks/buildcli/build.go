// Package buildcli implements `cks build`: the unified CKS v2 build command
// supporting hybrid (cks), graph-only (ckg), and vector-only (ckv) modes.
package buildcli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
)

// LSPFlagName is the flag shared by `build` and `reindex` that opts in to
// language-server enrichment.
const LSPFlagName = "lsp"

const lspFlagUsage = "language-server enrichment `mode`: off starts no language server; " +
	"on starts installed servers (rust-analyzer, jdtls, clangd, tsgo or typescript-language-server, pyright) " +
	"in an isolated environment with build scripts, project imports and plugins turned off"

// RegisterLSPFlag defines --lsp on flags, storing the parsed mode in target.
// The default is lspbridge.ModeOff, so no language server runs unless the
// caller passes --lsp=on.
func RegisterLSPFlag(flags *pflag.FlagSet, target *lspbridge.Mode) {
	flags.TextVar(target, LSPFlagName, lspbridge.ModeOff, lspFlagUsage)
}

type buildOptions struct {
	mode          string
	srcRoot       string
	dbPath        string
	outDir        string
	fromGraph     string
	langs         []string
	skipTests     bool
	buildTags     []string
	embedder      string
	embedModel    string
	embedDim      int
	ollamaURL     string
	maxGitCommits int
	force         bool
	incremental   bool
	jsonOut       bool
	lsp           lspbridge.Mode
}

// NewCmd builds the `cks build` command with default hybrid mode (`cks`).
func NewCmd() *cobra.Command {
	return NewCmdWithDefaultMode(cks.ModeHybrid)
}

// NewCmdWithDefaultMode builds the `build` command with a caller-supplied
// default EngineMode so thin `ckg`/`ckv` wrappers can reuse the exact same command.
func NewCmdWithDefaultMode(defaultMode cks.EngineMode) *cobra.Command {
	normDefault := defaultMode.Normalized()
	opts := buildOptions{
		mode:          normDefault.String(),
		langs:         []string{"auto"},
		embedder:      "auto",
		embedModel:    vector.DefaultOllamaModel,
		ollamaURL:     vector.DefaultOllamaEndpoint,
		maxGitCommits: 200,
		force:         true,
	}

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a unified CKS v2 graph_v2.db (hybrid, graph-only, or vector-only)",
		Long: `Build a unified CKS v2 SQLite database (graph_v2.db) according to the active engine mode:

  - cks (default): Hybrid Graph-DB + Vector-DB + Git DAG build.
  - ckg:           Deterministic Graph-DB only build with zero embedder or network calls.
  - ckv:           Vector-DB only build, either projecting vectors from an existing
                   Graph-DB (--from-graph) or indexing standalone markdown docs (--src).

By default, cks build performs a cold rebuild (--force=true). Pass --incremental
to preserve existing decisions and update changed files in place. When using
--mode=ckv --from-graph, the existing Graph-DB is never wiped (--force is disabled).

No language server is started by default (--lsp=off): every language is indexed
from its parser (Tier-A/AST) output. --lsp=on adds language-server enrichment
from installed servers, launched with a private HOME, no inherited secrets and
settings that turn off build scripts, project imports and plugins.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBuild(cmd, normDefault, opts)
		},
	}

	cmd.Flags().StringVar(&opts.mode, "mode", normDefault.String(), "engine mode: cks (hybrid graph+vector), ckg (graph-only, offline), or ckv (vector-only)")
	cmd.Flags().StringVar(&opts.srcRoot, "src", "", "source repository or docs root (required unless --mode=ckv --from-graph)")
	cmd.Flags().StringVar(&opts.dbPath, "db", "", "path to unified graph_v2.db file (or directory containing it)")
	cmd.Flags().StringVar(&opts.outDir, "out", "", "output directory holding graph_v2.db (alternative to --db)")
	cmd.Flags().StringVar(&opts.fromGraph, "from-graph", "", "path to existing Graph-DB for --mode=ckv vector projection")
	cmd.Flags().StringSliceVar(&opts.langs, "lang", []string{"auto"}, "languages: auto|go,ts,py,rs,java,c,cpp,proto,sol")
	cmd.Flags().BoolVar(&opts.skipTests, "skip-tests", false, "exclude test files from graph and vector indexing")
	cmd.Flags().StringSliceVar(&opts.buildTags, "build-tags", nil, "Go build tags to apply during scope resolution")
	cmd.Flags().StringVar(&opts.embedder, "embedder", "auto", "embedding backend: auto|ollama|hash (fresh cks/ckv builds default to ollama; ckg never calls an embedder)")
	cmd.Flags().StringVar(&opts.embedModel, "embed-model", vector.DefaultOllamaModel, "Ollama embedding model name when --embedder=ollama")
	cmd.Flags().IntVar(&opts.embedDim, "embed-dim", 0, "embedding vector dimension (0 = auto/native)")
	cmd.Flags().StringVar(&opts.ollamaURL, "ollama-url", vector.DefaultOllamaEndpoint, "Ollama HTTP API base URL when --embedder=ollama")
	cmd.Flags().IntVar(&opts.maxGitCommits, "max-git-commits", 200, "maximum recent git commits to ingest")
	cmd.Flags().BoolVar(&opts.force, "force", true, "force a cold rebuild from scratch (disabled automatically for --incremental or --mode=ckv --from-graph)")
	cmd.Flags().BoolVar(&opts.incremental, "incremental", false, "run incremental graph and knowledge sync when target DB already exists (implies --force=false)")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "emit structured JSON build summary to stdout")
	RegisterLSPFlag(cmd.Flags(), &opts.lsp)
	return cmd
}

func runBuild(cmd *cobra.Command, defaultMode cks.EngineMode, opts buildOptions) error {
	mode, err := resolveCommandMode(cmd, opts.mode, defaultMode)
	if err != nil {
		return err
	}

	hasFromGraph := strings.TrimSpace(opts.fromGraph) != ""
	if strings.TrimSpace(opts.srcRoot) == "" && (mode != cks.ModeVectorOnly || !hasFromGraph) {
		return fmt.Errorf("--src is required (unless --mode=ckv --from-graph is set)")
	}

	forceCold, runIncremental, err := resolveForceAndIncremental(cmd, mode, opts.fromGraph, opts.force, opts.incremental)
	if err != nil {
		return err
	}

	targetDB, err := resolveTargetDB(mode, opts.dbPath, opts.outDir, opts.fromGraph, runIncremental)
	if err != nil {
		return err
	}

	res, err := v2build.Run(cmd.Context(), v2build.Options{
		SrcRoot:          opts.srcRoot,
		DBPath:           targetDB,
		Mode:             mode.String(),
		FromGraph:        mode == cks.ModeVectorOnly && hasFromGraph,
		StandaloneDocs:   mode == cks.ModeVectorOnly && !hasFromGraph,
		Languages:        opts.langs,
		BuildTags:        opts.buildTags,
		SkipTests:        opts.skipTests,
		ForceCold:        forceCold,
		Incremental:      runIncremental,
		WithKnowledge:    mode != cks.ModeGraphOnly,
		Embedder:         opts.embedder,
		DefaultEmbedder:  "ollama",
		EmbedModel:       opts.embedModel,
		EmbedDim:         opts.embedDim,
		OllamaURL:        opts.ollamaURL,
		MaxGitCommits:    opts.maxGitCommits,
		EmbedderExplicit: cmd.Flags().Changed("embedder"),
		EmbedModelSet:    cmd.Flags().Changed("embed-model"),
		EmbedDimSet:      cmd.Flags().Changed("embed-dim"),
		LSP:              opts.lsp,
	})
	if err != nil {
		return err
	}

	if opts.jsonOut {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	printBuildSummary(cmd.ErrOrStderr(), mode, res)
	return nil
}

func resolveCommandMode(cmd *cobra.Command, localValue string, defaultMode cks.EngineMode) (cks.EngineMode, error) {
	if cmd.Flags().Changed("mode") {
		return cks.ParseMode(localValue)
	}
	for p := cmd.Parent(); p != nil; p = p.Parent() {
		if pf := p.PersistentFlags().Lookup("mode"); pf != nil && pf.Changed {
			return cks.ParseMode(pf.Value.String())
		}
	}
	return cks.ParseMode(defaultMode.Normalized().String())
}

func resolveForceAndIncremental(cmd *cobra.Command, mode cks.EngineMode, fromGraph string, force, incremental bool) (forceCold, runIncremental bool, err error) {
	if incremental {
		if cmd.Flags().Changed("force") && force {
			return false, false, fmt.Errorf("--force and --incremental cannot be combined")
		}
		return false, true, nil
	}
	if mode == cks.ModeVectorOnly && strings.TrimSpace(fromGraph) != "" {
		if cmd.Flags().Changed("force") && force {
			return false, false, fmt.Errorf("--force cannot be combined with --from-graph in ckv mode")
		}
		return false, false, nil
	}
	return force, false, nil
}

func resolveTargetDB(mode cks.EngineMode, dbPath, outDir, fromGraph string, incremental bool) (string, error) {
	if strings.TrimSpace(fromGraph) == "" {
		return v2build.ResolveDBPath(dbPath, outDir)
	}
	if mode != cks.ModeVectorOnly {
		return "", fmt.Errorf("--from-graph is only supported with --mode=ckv")
	}

	srcDB, err := v2build.ResolveDBPath(fromGraph, "")
	if err != nil {
		return "", err
	}
	info, err := os.Stat(srcDB)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("--from-graph database not found: %s", srcDB)
	}

	if strings.TrimSpace(dbPath) == "" && strings.TrimSpace(outDir) == "" {
		return srcDB, nil
	}

	dstDB, err := v2build.ResolveDBPath(dbPath, outDir)
	if err != nil {
		return "", err
	}
	if sameCanonicalPath(srcDB, dstDB) {
		return dstDB, nil
	}

	if incremental {
		if dstInfo, statErr := os.Stat(dstDB); statErr == nil && !dstInfo.IsDir() {
			return dstDB, nil
		}
	}

	if err := copySQLiteDatabase(srcDB, dstDB); err != nil {
		return "", fmt.Errorf("copy graph database from %s to %s: %w", srcDB, dstDB, err)
	}
	return dstDB, nil
}

func sameCanonicalPath(a, b string) bool {
	ca := canonicalPath(a)
	cb := canonicalPath(b)
	return ca != "" && ca == cb
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func copySQLiteDatabase(srcDB, dstDB string) error {
	if err := os.MkdirAll(filepath.Dir(dstDB), 0o755); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(dstDB + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := copySingleFile(srcDB, dstDB); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(srcDB + suffix); err == nil {
			if err := copySingleFile(srcDB+suffix, dstDB+suffix); err != nil {
				return err
			}
		}
	}
	return nil
}

func copySingleFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func printBuildSummary(w io.Writer, mode cks.EngineMode, res *v2build.Result) {
	rep := res.BuildReport
	_, _ = fmt.Fprintf(w,
		"cks build (%s): %s in %.2fs (route=%s, view_gen=%d, files=%d, symbols=%d, edges=%d)\n",
		mode, res.DBPath, res.Duration.Seconds(), rep.Route, rep.ViewGen,
		rep.FilesProcessed, rep.SymbolsWritten, rep.EdgesWritten)
	if res.FullIngest != nil {
		ing := res.FullIngest
		_, _ = fmt.Fprintf(w,
			"cks build (%s): knowledge ingest (embedder=%s, model=%s, dim=%d, code=%d, constraints=%d, docs=%d, commits=%d, crs=%d, links=%d)\n",
			mode, res.ResolvedEmbedder, res.ResolvedModel, res.ResolvedDim,
			ing.CodeChunks, ing.ConstraintChunks, ing.DocChunks,
			ing.CommitChunks, ing.ChangeRequests, ing.LinksWritten)
	} else if res.IncrementalSync != nil {
		s := res.IncrementalSync
		_, _ = fmt.Fprintf(w,
			"cks build (%s): incremental knowledge sync (embedder=%s, model=%s, dim=%d, bootstrapped=%t, code_updated=%d, code_deleted=%d, docs_updated=%d, commits_added=%d)\n",
			mode, res.ResolvedEmbedder, res.ResolvedModel, res.ResolvedDim,
			s.BootstrappedFull, s.CodeChunksUpdated, s.CodeChunksDeleted,
			s.DocChunksUpdated, s.CommitChunksAdded)
	}
}
