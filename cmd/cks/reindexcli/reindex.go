// Package reindexcli implements `cks reindex`: the unified CKS v2 in-place
// incremental graph + knowledge + Git history DAG refresh command.
package reindexcli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/buildcli"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
)

// NewCmd builds the `cks reindex` command with default hybrid mode (`cks`).
func NewCmd() *cobra.Command {
	return NewCmdWithDefaultMode(cks.ModeHybrid)
}

// NewCmdWithDefaultMode builds the `reindex` command with a caller-supplied
// default EngineMode so thin `ckg`/`ckv` wrappers can reuse the exact same command.
func NewCmdWithDefaultMode(defaultMode cks.EngineMode) *cobra.Command {
	normDefault := defaultMode.Normalized()
	var (
		v2            bool
		modeFlag      string
		srcRoot       string
		dbPath        string
		outDir        string
		langs         []string
		withKnowledge bool
		embedder      string
		embedModel    string
		embedDim      int
		ollamaURL     string
		maxGitCommits int
		force         bool
		jsonOut       bool
		lspMode       lspbridge.Mode
	)
	modeFlag = normDefault.String()

	cmd := &cobra.Command{
		Use:   "reindex",
		Short: "Incrementally reindex a unified CKS v2 graph_v2.db (graph + vector knowledge + Git DAG + drift)",
		Long: `Incrementally refresh a CKS v2 unified SQLite database (graph_v2.db) in place.

When graph_v2.db already exists (and --force is not set):
  1. Runs dependency-tracked incremental graph rebuild (BuildIncremental).
  2. Re-embeds only changed code/constraint/markdown chunks and new Git commits
     (preserving cross-batch parent CR links).
  3. Purges deleted-symbol zombies and marks stale ADRs and human-approved
     decisions as suspect_drift without deleting pending_decisions,
     decision:* chunks, or decision_audit_log.
  4. When --embedder=auto (default), reuses the existing database's stored
     embedding model and dimension automatically.

No language server is started by default (--lsp=off). --lsp=on adds
language-server enrichment from installed servers, launched with a private
HOME, no inherited secrets and settings that turn off build scripts, project
imports and plugins.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !v2 {
				return fmt.Errorf("cks reindex targets CKS v2 (graph_v2.db); for legacy v1 blue-green reindex use `cks setup --version`")
			}
			if strings.TrimSpace(srcRoot) == "" {
				return fmt.Errorf("--src is required")
			}
			if strings.TrimSpace(dbPath) == "" && strings.TrimSpace(outDir) == "" {
				return fmt.Errorf("either --db or --out is required")
			}

			mode, err := resolveMode(cmd, modeFlag, normDefault)
			if err != nil {
				return err
			}
			effectiveWithKnowledge := withKnowledge
			buildMode := mode.String()
			if mode == cks.ModeGraphOnly {
				effectiveWithKnowledge = false
			} else if mode == cks.ModeHybrid && !withKnowledge {
				// Preserve legacy --with-knowledge=false behavior in hybrid mode.
				buildMode = ""
			}

			res, err := v2build.Run(cmd.Context(), v2build.Options{
				SrcRoot:          srcRoot,
				DBPath:           dbPath,
				OutDir:           outDir,
				Mode:             buildMode,
				Languages:        langs,
				ForceCold:        force,
				Incremental:      !force,
				WithKnowledge:    effectiveWithKnowledge,
				Embedder:         embedder,
				DefaultEmbedder:  "ollama",
				EmbedModel:       embedModel,
				EmbedDim:         embedDim,
				OllamaURL:        ollamaURL,
				MaxGitCommits:    maxGitCommits,
				EmbedderExplicit: cmd.Flags().Changed("embedder"),
				EmbedModelSet:    cmd.Flags().Changed("embed-model"),
				EmbedDimSet:      cmd.Flags().Changed("embed-dim"),
				LSP:              lspMode,
			})
			if err != nil {
				return err
			}

			if jsonOut {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(res)
			}

			rep := res.BuildReport
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"cks reindex: %s in %.2fs (route=%s, view_gen=%d, files=%d, changed=%d, deleted=%d, symbols=%d, edges=%d)\n",
				res.DBPath, res.Duration.Seconds(), rep.Route, rep.ViewGen,
				rep.FilesProcessed, len(rep.ChangedFiles), len(rep.DeletedFiles),
				rep.SymbolsWritten, rep.EdgesWritten)
			if res.FullIngest != nil {
				ing := res.FullIngest
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"cks reindex: full knowledge ingest (embedder=%s, model=%s, dim=%d, code=%d, constraints=%d, docs=%d, commits=%d, crs=%d, links=%d)\n",
					res.ResolvedEmbedder, res.ResolvedModel, res.ResolvedDim,
					ing.CodeChunks, ing.ConstraintChunks, ing.DocChunks,
					ing.CommitChunks, ing.ChangeRequests, ing.LinksWritten)
			} else if res.IncrementalSync != nil {
				s := res.IncrementalSync
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"cks reindex: incremental knowledge sync (embedder=%s, model=%s, dim=%d, bootstrapped=%t, code_updated=%d, code_deleted=%d, constraints=%d, docs_updated=%d, docs_unchanged=%d, docs_deleted=%d, commits_added=%d, crs_added=%d, drift_suspect=%d, purged=%d)\n",
					res.ResolvedEmbedder, res.ResolvedModel, res.ResolvedDim,
					s.BootstrappedFull, s.CodeChunksUpdated, s.CodeChunksDeleted,
					s.ConstraintChunks, s.DocChunksUpdated, s.DocChunksUnchanged,
					s.DocChunksDeleted, s.CommitChunksAdded, s.ChangeRequestsAdded,
					s.DriftReport.ChunksMarkedSuspect, s.DriftReport.PurgedLinksAndZombies)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&v2, "v2", true, "run unified CKS v2 incremental reindex on graph_v2.db")
	cmd.Flags().StringVar(&modeFlag, "mode", modeFlag, "engine mode: cks (hybrid graph+vector), ckg (graph-only, offline), or ckv (vector-only)")
	cmd.Flags().StringVar(&srcRoot, "src", "", "source repository root (required)")
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified graph_v2.db file (or directory containing it)")
	cmd.Flags().StringVar(&outDir, "out", "", "dataset directory holding graph_v2.db (alternative to --db)")
	cmd.Flags().StringSliceVar(&langs, "lang", []string{"auto"}, "languages: auto|go,ts,py,rs,java,c,cpp,proto,sol")
	cmd.Flags().BoolVar(&withKnowledge, "with-knowledge", true, "incrementally sync code chunks, doc constraints, ADRs, Git DAG, and drift detection")
	cmd.Flags().StringVar(&embedder, "embedder", "auto", "embedding backend: auto|ollama|hash (auto reuses existing DB embedding config, else ollama)")
	cmd.Flags().StringVar(&embedModel, "embed-model", vector.DefaultOllamaModel, "Ollama embedding model name when --embedder=ollama (default: qwen3-embedding:0.6b; recommended high-precision: qwen3-embedding:4b with --embed-dim 512)")
	cmd.Flags().IntVar(&embedDim, "embed-dim", 0, "embedding vector dimension (0 = auto/native; recommended high-precision: 512 with qwen3-embedding:4b)")
	cmd.Flags().StringVar(&ollamaURL, "ollama-url", vector.DefaultOllamaEndpoint, "Ollama HTTP API base URL when --embedder=ollama")
	cmd.Flags().IntVar(&maxGitCommits, "max-git-commits", 200, "maximum recent git commits to check for incremental history ingestion")
	cmd.Flags().BoolVar(&force, "force", false, "force a cold rebuild from scratch (recreates graph_v2.db and clears pending/approved decisions)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON reindex summary to stdout")
	buildcli.RegisterLSPFlag(cmd.Flags(), &lspMode)
	_ = cmd.MarkFlagRequired("src")
	return cmd
}

func resolveMode(cmd *cobra.Command, localValue string, defaultMode cks.EngineMode) (cks.EngineMode, error) {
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
