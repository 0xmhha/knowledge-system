// Package v2build implements the unified CKS v2 cold and incremental
// build/reindex pipeline shared by `ckg build --v2` and `cks reindex --v2`.
//
// It orchestrates Hexagonal SPI graph construction (`merge.Orchestrator`),
// incremental knowledge/doc/Git DAG synchronization (`knowledge`), and
// embedding backend resolution without importing any legacy v1 engine
// internals (`internal/graph`, `internal/vector`, `internal/system`).
package v2build

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/model"
	pkgscope "github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

const (
	// ModeHybrid builds both the structural graph and knowledge/vector index.
	ModeHybrid = "cks"
	// ModeGraph builds only the structural graph with zero embedder or network calls.
	ModeGraph = "ckg"
	// ModeVector builds or projects only the vector/knowledge index.
	ModeVector = "ckv"

	standaloneDocsBatchSize = 32
)

var gitCommitRunner = execguard.NewRunner()

// Options configures a CKS v2 cold build or in-place incremental reindex.
type Options struct {
	SrcRoot          string
	DBPath           string          // explicit path to graph_v2.db; overrides OutDir when set
	OutDir           string          // directory containing graph_v2.db when DBPath is empty
	Mode             string          // "" | "cks" (hybrid) | "ckg" (graph-only) | "ckv" (vector-only)
	FromGraph        bool            // for ckv: project vectors from existing Graph-DB without rebuilding Graph
	StandaloneDocs   bool            // for ckv: index a docs-only directory into vector_chunks without Graph symbols
	Scope            *spi.BuildScope // optional pre-resolved scope (e.g., from `ckg --scope`)
	ScopeFile        string          // optional path to build-scope.json produced by `cks filelist`
	ExtraDocs        []string        // optional extra markdown/doc files or directories ingested with Verified=false
	Languages        []string
	BuildTags        []string
	SkipTests        bool
	UseWalkFallback  bool // explicit opt-in for raw tree walk instead of pkg/scope.Resolver
	ForceCold        bool // remove existing graph_v2.db and rebuild from scratch
	Incremental      bool // run in-place BuildIncremental + SyncWorkspaceIncremental when DB exists
	WithKnowledge    bool
	Embedder         string // "auto", "ollama", "hash", or ""
	DefaultEmbedder  string // fallback when Embedder is ""/"auto" and DB has no vector chunks ("ollama" or "hash")
	EmbedModel       string
	EmbedDim         int
	OllamaURL        string
	MaxGitCommits    int
	EmbedderExplicit bool
	EmbedModelSet    bool
	EmbedDimSet      bool

	// LSP selects whether LSP-capable frontends may launch installed
	// language servers during the build. The zero value, lspbridge.ModeOff,
	// launches none; see RegistryOptions.LSP.
	LSP lspbridge.Mode

	// GraphStore optionally injects a pre-opened spi.GraphStore (e.g., memory
	// or postgres) for graph-only builds without creating a SQLite DB on disk.
	// Callers retain ownership of GraphStore.Close().
	GraphStore spi.GraphStore
}

// Result summarizes a completed CKS v2 build or incremental reindex.
type Result struct {
	DBPath           string                           `json:"db_path"`
	DBBytes          int64                            `json:"db_bytes"`
	BuildReport      merge.BuildReport                `json:"build_report"`
	FullIngest       *knowledge.IngestReport          `json:"full_ingest,omitempty"`
	IncrementalSync  *knowledge.IncrementalSyncReport `json:"incremental_sync,omitempty"`
	ResolvedEmbedder string                           `json:"embedder,omitempty"`
	ResolvedModel    string                           `json:"embed_model,omitempty"`
	ResolvedDim      int                              `json:"embed_dim,omitempty"`
	SkippedFiles     int                              `json:"skipped_files"`
	UnreadableFiles  int                              `json:"unreadable_files"`
	Warnings         []string                         `json:"warnings,omitempty"`
	Duration         time.Duration                    `json:"duration"`
}

type scopeSkipReport struct {
	skippedFiles    int
	unreadableFiles int
	warnings        []string
	seenPaths       map[string]bool
	seenWarnings    map[string]bool
}

func (r *scopeSkipReport) markPath(path string) bool {
	norm := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(path), "./"))
	if norm == "" || norm == "." {
		norm = path
	}
	if r.seenPaths == nil {
		r.seenPaths = make(map[string]bool)
	}
	if r.seenPaths[norm] {
		return false
	}
	r.seenPaths[norm] = true
	return true
}

func (r *scopeSkipReport) addWarning(msg string) {
	if msg == "" {
		return
	}
	if r.seenWarnings == nil {
		r.seenWarnings = make(map[string]bool)
	}
	if !r.seenWarnings[msg] {
		r.seenWarnings[msg] = true
		r.warnings = append(r.warnings, msg)
	}
}

func (r *scopeSkipReport) recordUnreadable(path string, err error) {
	if !r.markPath(path) {
		return
	}
	r.unreadableFiles++
	r.skippedFiles++
	slog.Warn("v2build: skipped unreadable path", "path", path, "error", err)
	r.addWarning(fmt.Sprintf("skipped unreadable %s: %v", path, err))
}

func (r *scopeSkipReport) recordSkipped(path string, err error) {
	if !r.markPath(path) {
		return
	}
	r.skippedFiles++
	slog.Warn("v2build: skipped unsafe or oversized scoped file", "path", path, "error", err)
	r.addWarning(fmt.Sprintf("skipped %s: %v", path, err))
}

func (r *scopeSkipReport) merge(other scopeSkipReport) {
	for p := range other.seenPaths {
		r.markPath(p)
	}
	r.skippedFiles += other.skippedFiles
	r.unreadableFiles += other.unreadableFiles
	for _, w := range other.warnings {
		r.addWarning(w)
	}
}

func isPermissionError(err error) bool {
	return err != nil && (errors.Is(err, fs.ErrPermission) || os.IsPermission(err))
}

func verifySourceRootReadable(absSrc string) error {
	if strings.TrimSpace(absSrc) == "" {
		return fmt.Errorf("source root path is empty")
	}
	info, err := os.Stat(absSrc)
	if err != nil {
		return fmt.Errorf("stat source root %s: %w", absSrc, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source root %s is not a directory", absSrc)
	}
	f, err := os.Open(absSrc)
	if err != nil {
		return fmt.Errorf("read source root %s: %w", absSrc, err)
	}
	_, readErr := f.Readdirnames(1)
	_ = f.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("read source root %s: %w", absSrc, readErr)
	}
	return nil
}

func resolveBuildScope(ctx context.Context, reg *spi.Registry, absSrc string, opts Options) (spi.BuildScope, scopeSkipReport, error) {
	var (
		scope   spi.BuildScope
		skipRep scopeSkipReport
		err     error
	)
	switch {
	case opts.Scope != nil:
		scope = *opts.Scope
	case opts.UseWalkFallback:
		scope, skipRep, err = walkBuildScopeWithReport(reg, absSrc, opts.Languages)
		if err != nil {
			return spi.BuildScope{}, skipRep, err
		}
	default:
		resolver := pkgscope.NewResolver(reg)
		scope, err = resolver.Resolve(ctx, absSrc, pkgscope.ResolveOptions{
			Languages: opts.Languages,
			BuildTags: opts.BuildTags,
			SkipTests: opts.SkipTests,
		})
		if err != nil {
			if !isPermissionError(err) {
				return spi.BuildScope{}, skipRep, err
			}
			slog.Warn("v2build: scope resolver hit permission error, falling back to partial walk", "root", absSrc, "error", err)
			scope, skipRep, err = walkBuildScopeWithReport(reg, absSrc, opts.Languages)
			if err != nil {
				return spi.BuildScope{}, skipRep, err
			}
		}
	}

	if strings.TrimSpace(opts.ScopeFile) != "" {
		var sfRep scopeSkipReport
		scope, sfRep, err = applyScopeFileFilter(reg, absSrc, scope, opts)
		if err != nil {
			return spi.BuildScope{}, skipRep, err
		}
		skipRep.merge(sfRep)
	} else {
		var filterRep scopeSkipReport
		scope, filterRep = filterUnsafeScopedFilesWithReport(scope)
		skipRep.merge(filterRep)
		if opts.Scope == nil && !opts.UseWalkFallback {
			scanWorkspaceSkips(reg, absSrc, opts.Languages, opts.SkipTests, &skipRep)
		}
	}

	if len(scope.Files) == 0 && skipRep.unreadableFiles > 0 {
		return spi.BuildScope{}, skipRep, fmt.Errorf("no readable source files in %s (%d unreadable, %d skipped)", absSrc, skipRep.unreadableFiles, skipRep.skippedFiles)
	}
	return scope, skipRep, nil
}

// ResolveDBPath resolves the target graph_v2.db file path from DBPath or OutDir.
func ResolveDBPath(dbPath, outDir string) (string, error) {
	dbPath = strings.TrimSpace(dbPath)
	outDir = strings.TrimSpace(outDir)
	if dbPath != "" {
		if info, err := os.Stat(dbPath); err == nil && info.IsDir() {
			return filepath.Join(dbPath, "graph_v2.db"), nil
		}
		return dbPath, nil
	}
	if outDir != "" {
		return filepath.Join(outDir, "graph_v2.db"), nil
	}
	return "", fmt.Errorf("either --db or --out is required")
}

// Run executes a CKS v2 cold build or in-place incremental reindex.
//
// When graph_v2.db already exists and opts.Incremental is true (and !opts.ForceCold),
// Run preserves existing pending_decisions, human_verified decision chunks,
// decision_audit_log, and unchanged vector chunks while incrementally updating
// the graph generation, changed code/constraint/doc chunks, new Git commits,
// and drift/zombie state.
func Run(ctx context.Context, opts Options) (*Result, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}

	mode, withKnowledge, err := resolveBuildMode(opts)
	if err != nil {
		return nil, err
	}

	if opts.GraphStore != nil && !withKnowledge {
		return runInjectedGraphStore(ctx, start, opts)
	}

	dbPath, err := ResolveDBPath(opts.DBPath, opts.OutDir)
	if err != nil {
		return nil, err
	}

	var absSrc string
	if strings.TrimSpace(opts.SrcRoot) != "" || mode != ModeVector {
		absSrc, err = ResolveAbsRoot(opts.SrcRoot)
		if err != nil {
			return nil, err
		}
	}

	dbExists := fileExists(dbPath)
	if dbExists && opts.ForceCold {
		if mode == ModeVector && opts.FromGraph {
			return nil, fmt.Errorf("force-cold cannot be combined with from-graph in ckv mode")
		}
		if err := removeSQLiteFiles(dbPath); err != nil {
			return nil, fmt.Errorf("remove existing graph_v2.db: %w", err)
		}
		dbExists = false
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create output dir %s: %w", filepath.Dir(dbPath), err)
	}

	if mode == ModeVector {
		return runVectorOnly(ctx, start, dbPath, absSrc, opts)
	}

	if err := verifySourceRootReadable(absSrc); err != nil {
		return nil, err
	}

	reg, err := NewRegistry(absSrc, RegistryOptions{LSP: opts.LSP})
	if err != nil {
		return nil, err
	}
	defer func() { _ = reg.Close() }()

	scope, skipRep, err := resolveBuildScope(ctx, reg, absSrc, opts)
	if err != nil {
		return nil, err
	}

	v2Store, err := v2sqlite.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open v2 store: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = v2Store.Close()
		}
	}()

	if err := v2Store.Migrate(); err != nil {
		return nil, fmt.Errorf("migrate v2 schema: %w", err)
	}

	var orchOpts []merge.Option
	if sha, shaErr := srcCommitHash(ctx, absSrc); shaErr == nil && sha != "" {
		orchOpts = append(orchOpts, merge.WithCommitSHA(sha))
	}
	orch := merge.NewOrchestrator(v2Store, reg, orchOpts...)

	var (
		buildRep merge.BuildReport
		usedInc  bool
	)
	if dbExists && opts.Incremental {
		prevGen, gErr := v2Store.ActiveViewGen()
		if gErr == nil && prevGen > 0 {
			buildRep, err = orch.BuildIncremental(ctx, scope, prevGen)
			if err != nil {
				return nil, fmt.Errorf("v2 build incremental: %w", err)
			}
			usedInc = true
		}
	}
	if !usedInc {
		buildRep, err = orch.BuildCold(ctx, scope)
		if err != nil {
			return nil, fmt.Errorf("v2 build cold: %w", err)
		}
	}

	for _, w := range buildRep.Warnings {
		if skipRep.seenWarnings == nil || !skipRep.seenWarnings[w] {
			skipRep.skippedFiles++
		}
		skipRep.addWarning(w)
	}
	res := &Result{
		DBPath:          dbPath,
		BuildReport:     buildRep,
		SkippedFiles:    skipRep.skippedFiles,
		UnreadableFiles: skipRep.unreadableFiles,
		Warnings:        skipRep.warnings,
	}

	if withKnowledge {
		if err := populateKnowledge(ctx, v2Store, absSrc, buildRep, usedInc, opts, res); err != nil {
			return nil, err
		}
	}

	if err := v2Store.Close(); err != nil {
		return nil, fmt.Errorf("close v2 store: %w", err)
	}
	closed = true

	if info, statErr := os.Stat(dbPath); statErr == nil {
		res.DBBytes = info.Size()
	}
	res.Duration = time.Since(start)
	return res, nil
}

func runInjectedGraphStore(ctx context.Context, start time.Time, opts Options) (*Result, error) {
	absSrc, err := ResolveAbsRoot(opts.SrcRoot)
	if err != nil {
		return nil, err
	}
	if err := verifySourceRootReadable(absSrc); err != nil {
		return nil, err
	}
	reg, err := NewRegistry(absSrc, RegistryOptions{LSP: opts.LSP})
	if err != nil {
		return nil, err
	}
	defer func() { _ = reg.Close() }()

	scope, skipRep, err := resolveBuildScope(ctx, reg, absSrc, opts)
	if err != nil {
		return nil, err
	}

	var orchOpts []merge.Option
	if sha, shaErr := srcCommitHash(ctx, absSrc); shaErr == nil && sha != "" {
		orchOpts = append(orchOpts, merge.WithCommitSHA(sha))
	}
	orch := merge.NewOrchestrator(opts.GraphStore, reg, orchOpts...)

	var (
		buildRep merge.BuildReport
		usedInc  bool
	)
	if opts.Incremental && !opts.ForceCold {
		prevGen, gErr := opts.GraphStore.ActiveViewGen()
		if gErr == nil && prevGen > 0 {
			buildRep, err = orch.BuildIncremental(ctx, scope, prevGen)
			if err != nil {
				return nil, fmt.Errorf("v2 build incremental: %w", err)
			}
			usedInc = true
		}
	}
	if !usedInc {
		buildRep, err = orch.BuildCold(ctx, scope)
		if err != nil {
			return nil, fmt.Errorf("v2 build cold: %w", err)
		}
	}

	for _, w := range buildRep.Warnings {
		if skipRep.seenWarnings == nil || !skipRep.seenWarnings[w] {
			skipRep.skippedFiles++
		}
		skipRep.addWarning(w)
	}
	return &Result{
		BuildReport:     buildRep,
		SkippedFiles:    skipRep.skippedFiles,
		UnreadableFiles: skipRep.unreadableFiles,
		Warnings:        skipRep.warnings,
		Duration:        time.Since(start),
	}, nil
}

func resolveBuildMode(opts Options) (mode string, withKnowledge bool, err error) {
	mode = strings.ToLower(strings.TrimSpace(opts.Mode))
	switch mode {
	case "":
		return "", opts.WithKnowledge, nil
	case ModeHybrid:
		return ModeHybrid, true, nil
	case ModeGraph:
		return ModeGraph, false, nil
	case ModeVector:
		return ModeVector, true, nil
	default:
		return "", false, fmt.Errorf("unsupported build mode %q (expected cks, ckg, or ckv)", opts.Mode)
	}
}

func populateKnowledge(
	ctx context.Context,
	v2Store *v2sqlite.Store,
	absSrc string,
	buildRep merge.BuildReport,
	usedInc bool,
	opts Options,
	res *Result,
) error {
	backend, modelName, dim, err := ResolveEmbedConfig(v2Store, opts)
	if err != nil {
		return err
	}
	emb, closeEmb, err := NewEmbedder(backend, modelName, dim, opts.OllamaURL)
	if err != nil {
		return fmt.Errorf("init v2 embedder: %w", err)
	}
	if closeEmb != nil {
		defer func() { _ = closeEmb() }()
	}
	res.ResolvedEmbedder = backend
	res.ResolvedModel = emb.ModelName()
	res.ResolvedDim = emb.Dims()

	bridge := vector.NewBridge(v2Store, emb)

	if usedInc {
		syncRep, err := knowledge.SyncWorkspaceIncremental(ctx, v2Store, bridge, knowledge.IncrementalSyncOptions{
			Root:           absSrc,
			ViewGen:        buildRep.ViewGen,
			ChangedFiles:   buildRep.ChangedFiles,
			DeletedFiles:   buildRep.DeletedFiles,
			RefreshAllCode: buildRep.Route == "cold_fallback",
			MaxGitCommits:  opts.MaxGitCommits,
		})
		if err != nil {
			return fmt.Errorf("v2 incremental knowledge sync: %w", err)
		}
		extraStats, err := ingestExtraDocs(ctx, v2Store, bridge, absSrc, buildRep.ViewGen, opts.ExtraDocs)
		if err != nil {
			return fmt.Errorf("v2 incremental extra-docs ingest: %w", err)
		}
		syncRep.DocChunksUpdated += extraStats.chunks
		syncRep.LinksWritten += extraStats.links
		syncRep.SupersededApplied += extraStats.superseded
		res.IncrementalSync = syncRep

		if buildRep.Route != "clean" ||
			syncRep.BootstrappedFull ||
			syncRep.CodeChunksUpdated > 0 ||
			syncRep.CodeChunksDeleted > 0 ||
			syncRep.DocChunksUpdated > 0 ||
			syncRep.DocChunksDeleted > 0 ||
			syncRep.CommitChunksAdded > 0 ||
			extraStats.links > 0 ||
			extraStats.superseded > 0 {
			if err := v2Store.Analyze(); err != nil {
				return fmt.Errorf("analyze v2 store after incremental sync: %w", err)
			}
		}
		return nil
	}

	ingestRep, err := knowledge.IngestWorkspace(ctx, v2Store, bridge, knowledge.IngestOptions{
		Root:          absSrc,
		ViewGen:       buildRep.ViewGen,
		MaxGitCommits: opts.MaxGitCommits,
	})
	if err != nil {
		return fmt.Errorf("v2 knowledge ingest: %w", err)
	}
	extraStats, err := ingestExtraDocs(ctx, v2Store, bridge, absSrc, buildRep.ViewGen, opts.ExtraDocs)
	if err != nil {
		return fmt.Errorf("v2 extra-docs ingest: %w", err)
	}
	ingestRep.DocChunks += extraStats.chunks
	ingestRep.LinksWritten += extraStats.links
	ingestRep.SupersededApplied += extraStats.superseded
	res.FullIngest = ingestRep
	if err := v2Store.Analyze(); err != nil {
		return fmt.Errorf("analyze v2 store after knowledge ingest: %w", err)
	}
	return nil
}

func runVectorOnly(ctx context.Context, start time.Time, dbPath, absSrc string, opts Options) (*Result, error) {
	v2Store, err := v2sqlite.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open v2 store: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = v2Store.Close()
		}
	}()

	if err := v2Store.Migrate(); err != nil {
		return nil, fmt.Errorf("migrate v2 schema: %w", err)
	}

	backend, modelName, dim, err := ResolveEmbedConfig(v2Store, opts)
	if err != nil {
		return nil, err
	}
	emb, closeEmb, err := NewEmbedder(backend, modelName, dim, opts.OllamaURL)
	if err != nil {
		return nil, fmt.Errorf("init v2 embedder: %w", err)
	}
	if closeEmb != nil {
		defer func() { _ = closeEmb() }()
	}

	res := &Result{
		DBPath:           dbPath,
		ResolvedEmbedder: backend,
		ResolvedModel:    emb.ModelName(),
		ResolvedDim:      emb.Dims(),
	}
	bridge := vector.NewBridge(v2Store, emb)

	activeGen, genErr := v2Store.ActiveViewGen()
	useGraphProjection := !opts.StandaloneDocs && (opts.FromGraph || (genErr == nil && activeGen > 0))
	usedInc := false
	if useGraphProjection {
		if genErr != nil || activeGen <= 0 {
			return nil, fmt.Errorf("ckv from-graph requires an existing graph_v2.db with an active view_gen in %s", dbPath)
		}
		res.BuildReport = merge.BuildReport{
			ViewGen: activeGen,
			Route:   "from_graph",
		}
		_, _, existingChunks, detErr := v2Store.DetectVectorEmbedConfig()
		if opts.Incremental && detErr == nil && existingChunks > 0 {
			usedInc = true
			syncRep, err := knowledge.SyncWorkspaceIncremental(ctx, v2Store, bridge, knowledge.IncrementalSyncOptions{
				Root:           absSrc,
				ViewGen:        activeGen,
				RefreshAllCode: true,
				MaxGitCommits:  opts.MaxGitCommits,
			})
			if err != nil {
				return nil, fmt.Errorf("v2 ckv incremental projection: %w", err)
			}
			res.IncrementalSync = syncRep
		} else {
			ingestRep, err := knowledge.IngestWorkspace(ctx, v2Store, bridge, knowledge.IngestOptions{
				Root:          absSrc,
				ViewGen:       activeGen,
				MaxGitCommits: opts.MaxGitCommits,
			})
			if err != nil {
				return nil, fmt.Errorf("v2 ckv graph projection: %w", err)
			}
			res.FullIngest = ingestRep
		}
	} else {
		if absSrc == "" {
			return nil, fmt.Errorf("ckv standalone docs mode requires --src")
		}
		if err := verifySourceRootReadable(absSrc); err != nil {
			return nil, err
		}
		var docSkipRep scopeSkipReport
		scanStandaloneDocSkips(absSrc, &docSkipRep)
		ingestRep, err := ingestStandaloneDocs(ctx, v2Store, bridge, absSrc)
		if err != nil {
			return nil, err
		}
		if ingestRep.DocChunks == 0 && docSkipRep.unreadableFiles > 0 {
			return nil, fmt.Errorf("no readable markdown documents in %s (%d unreadable, %d skipped)", absSrc, docSkipRep.unreadableFiles, docSkipRep.skippedFiles)
		}
		res.BuildReport = merge.BuildReport{
			ViewGen:  0,
			Route:    "standalone_docs",
			Warnings: docSkipRep.warnings,
		}
		res.FullIngest = ingestRep
		res.SkippedFiles = docSkipRep.skippedFiles
		res.UnreadableFiles = docSkipRep.unreadableFiles
		res.Warnings = docSkipRep.warnings
	}

	extraStats, err := ingestExtraDocs(ctx, v2Store, bridge, absSrc, res.BuildReport.ViewGen, opts.ExtraDocs)
	if err != nil {
		return nil, fmt.Errorf("v2 ckv extra-docs ingest: %w", err)
	}
	if usedInc {
		res.IncrementalSync.DocChunksUpdated += extraStats.chunks
		res.IncrementalSync.LinksWritten += extraStats.links
		res.IncrementalSync.SupersededApplied += extraStats.superseded
	} else {
		res.FullIngest.DocChunks += extraStats.chunks
		res.FullIngest.LinksWritten += extraStats.links
		res.FullIngest.SupersededApplied += extraStats.superseded
	}

	if err := v2Store.Analyze(); err != nil {
		return nil, fmt.Errorf("analyze v2 store after ckv build: %w", err)
	}

	if err := v2Store.Close(); err != nil {
		return nil, fmt.Errorf("close v2 store: %w", err)
	}
	closed = true

	if info, statErr := os.Stat(dbPath); statErr == nil {
		res.DBBytes = info.Size()
	}
	res.Duration = time.Since(start)
	return res, nil
}

func ingestStandaloneDocs(ctx context.Context, v2Store *v2sqlite.Store, bridge *vector.Bridge, absSrc string) (*knowledge.IngestReport, error) {
	docChunks, docLinks, supEdges := knowledge.IngestMarkdownKnowledge(absSrc, nil)
	for start := 0; start < len(docChunks); start += standaloneDocsBatchSize {
		end := start + standaloneDocsBatchSize
		if end > len(docChunks) {
			end = len(docChunks)
		}
		var batchLinks []model.ChunkSymbolLink
		if end == len(docChunks) {
			batchLinks = docLinks
		}
		if err := bridge.IndexChunks(ctx, docChunks[start:end], batchLinks); err != nil {
			return nil, fmt.Errorf("index standalone doc chunks [%d:%d]: %w", start, end, err)
		}
	}
	if len(docChunks) == 0 && len(docLinks) > 0 {
		if err := bridge.IndexChunks(ctx, nil, docLinks); err != nil {
			return nil, fmt.Errorf("index standalone doc links: %w", err)
		}
	}

	supApplied := 0
	for _, edge := range supEdges {
		if err := v2Store.SupersedeVectorChunk(edge.OldChunkID, edge.NewChunkID, edge.AtUnix); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("supersede %q -> %q: %w", edge.OldChunkID, edge.NewChunkID, err)
		}
		supApplied++
	}

	return &knowledge.IngestReport{
		ViewGen:           0,
		DocChunks:         len(docChunks),
		LinksWritten:      len(docLinks),
		SupersededApplied: supApplied,
	}, nil
}

// ResolveEmbedConfig determines the effective (backend, model, dim) triple.
// When the caller uses "auto" (or leaves --embedder unset) on an existing
// database containing vector_chunks, it reuses the stored embedding model and
// dimension so incremental refreshes never mix incompatible embedding spaces.
func ResolveEmbedConfig(store *v2sqlite.Store, opts Options) (backend, modelName string, dim int, err error) {
	backend = strings.ToLower(strings.TrimSpace(opts.Embedder))
	modelName = strings.TrimSpace(opts.EmbedModel)
	dim = opts.EmbedDim

	useAuto := (!opts.EmbedderExplicit && (backend == "" || backend == "auto")) || backend == "auto"
	if useAuto && store != nil {
		storedModel, storedDim, total, detErr := store.DetectVectorEmbedConfig()
		if detErr != nil {
			return "", "", 0, detErr
		}
		if total > 0 && storedModel != "" {
			if strings.HasPrefix(storedModel, "local-hash") {
				backend = "hash"
				if !opts.EmbedDimSet && storedDim > 0 {
					dim = storedDim
				}
				return backend, "", dim, nil
			}
			backend = "ollama"
			if !opts.EmbedModelSet {
				modelName = storedModel
			}
			if !opts.EmbedDimSet && storedDim > 0 {
				dim = storedDim
			}
			return backend, modelName, dim, nil
		}
	}

	if backend == "" || backend == "auto" {
		if def := strings.ToLower(strings.TrimSpace(opts.DefaultEmbedder)); def != "" {
			backend = def
		} else {
			backend = "hash"
		}
	}
	if backend == "ollama" && modelName == "" {
		modelName = vector.DefaultOllamaModel
	}
	return backend, modelName, dim, nil
}

// NewEmbedder constructs a CKS v2 vector.Embedder for backend ("hash" or "ollama").
func NewEmbedder(backend, modelName string, dim int, ollamaURL string) (vector.Embedder, func() error, error) {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "hash":
		return vector.NewLocalHashEmbedder(dim), nil, nil
	case "ollama":
		adapter, err := vector.NewOllamaEmbedderAdapter(vector.OllamaOptions{
			Endpoint:  ollamaURL,
			ModelName: modelName,
			TargetDim: dim,
		})
		if err != nil {
			return nil, nil, err
		}
		return adapter, adapter.Close, nil
	default:
		return nil, nil, fmt.Errorf("unsupported embedder %q (expected hash or ollama)", backend)
	}
}

// WalkBuildScope discovers supported source files under absSrc matching langs.
func WalkBuildScope(reg *spi.Registry, absSrc string, langs []string) (spi.BuildScope, error) {
	scope, _, err := walkBuildScopeWithReport(reg, absSrc, langs)
	return scope, err
}

func walkBuildScopeWithReport(reg *spi.Registry, absSrc string, langs []string) (spi.BuildScope, scopeSkipReport, error) {
	if resolved, err := ResolveAbsRoot(absSrc); err == nil {
		absSrc = resolved
	}
	if err := verifySourceRootReadable(absSrc); err != nil {
		return spi.BuildScope{}, scopeSkipReport{}, err
	}
	langFilter := buildLangFilter(langs)
	goModPath := readGoModModulePathUnderRoot(absSrc, "go.mod")

	var files []spi.ScopedFile
	var rep scopeSkipReport
	err := filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == absSrc {
				return walkErr
			}
			rel := relPathOrRaw(absSrc, p)
			if isPermissionError(walkErr) {
				if !pkgscope.IsArchiveOrIgnoredPath(rel) {
					rep.recordUnreadable(rel, walkErr)
				}
				return nil
			}
			return walkErr
		}
		if safefs.IsSymlinkDirEntry(d) {
			rel := relPathOrRaw(absSrc, p)
			if !pkgscope.IsArchiveOrIgnoredPath(rel) {
				rep.recordSkipped(rel, safefs.ErrSymlinkOrNonRegular)
			}
			return nil
		}
		if d.IsDir() {
			if p != absSrc {
				if relDir, rErr := filepath.Rel(absSrc, p); rErr == nil {
					if pkgscope.IsArchiveOrIgnoredPath(filepath.ToSlash(relDir)) {
						return filepath.SkipDir
					}
				} else if pkgscope.IsArchiveOrIgnoredPath(d.Name()) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		relFS, err := filepath.Rel(absSrc, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relFS)
		if info, infoErr := d.Info(); infoErr == nil && info.Size() > safefs.DefaultMaxSourceFileBytes {
			rep.recordSkipped(rel, fmt.Errorf("%w (%d > %d)", safefs.ErrFileTooLarge, info.Size(), safefs.DefaultMaxSourceFileBytes))
			return nil
		}
		if pkgscope.IsArchiveOrIgnoredPath(rel) {
			return nil
		}
		fe, ok := reg.FrontendForPath(rel)
		if !ok {
			return nil
		}
		lang := fe.Language()
		if langFilter != nil && !langFilter[lang] {
			return nil
		}

		layer := model.LayerProduction
		if testpath.IsTest(rel) {
			layer = model.LayerTest
		}
		pkg := inferWalkPackage(absSrc, lang, rel, goModPath)
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  p,
			Language: lang,
			Package:  pkg,
			Layer:    layer,
		})
		return nil
	})
	if err != nil {
		return spi.BuildScope{}, rep, fmt.Errorf("walk source tree %s: %w", absSrc, err)
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})

	buildSystem := "auto"
	if goModPath != "" {
		buildSystem = "go"
	}

	return spi.BuildScope{
		Root:         absSrc,
		BuildSystem:  buildSystem,
		ConfigID:     "default",
		TargetTriple: runtime.GOOS + "/" + runtime.GOARCH,
		Files:        files,
	}, rep, nil
}

func relPathOrRaw(absSrc, p string) string {
	if rel, err := filepath.Rel(absSrc, p); err == nil {
		return filepath.ToSlash(rel)
	}
	return p
}

func scanWorkspaceSkips(reg *spi.Registry, absSrc string, langs []string, skipTests bool, rep *scopeSkipReport) {
	langFilter := buildLangFilter(langs)
	_ = filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		rel := relPathOrRaw(absSrc, p)
		if walkErr != nil {
			if p != absSrc && isPermissionError(walkErr) && !pkgscope.IsArchiveOrIgnoredPath(rel) {
				rep.recordUnreadable(rel, walkErr)
			}
			return nil
		}
		if safefs.IsSymlinkDirEntry(d) {
			if !pkgscope.IsArchiveOrIgnoredPath(rel) {
				rep.recordSkipped(rel, safefs.ErrSymlinkOrNonRegular)
			}
			return nil
		}
		if d.IsDir() {
			if p != absSrc && pkgscope.IsArchiveOrIgnoredPath(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) || pkgscope.IsArchiveOrIgnoredPath(rel) {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() > safefs.DefaultMaxSourceFileBytes {
			rep.recordSkipped(rel, fmt.Errorf("%w (%d > %d)", safefs.ErrFileTooLarge, info.Size(), safefs.DefaultMaxSourceFileBytes))
			return nil
		}
		fe, ok := reg.FrontendForPath(rel)
		if !ok {
			return nil
		}
		if langFilter != nil && !langFilter[fe.Language()] {
			return nil
		}
		if skipTests && testpath.IsTest(rel) {
			return nil
		}
		if _, err := safefs.StatRegularFileUnderRoot(absSrc, rel, safefs.DefaultMaxSourceFileBytes); err != nil {
			if isPermissionError(err) {
				rep.recordUnreadable(rel, err)
			} else if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				rep.recordSkipped(rel, err)
			}
		}
		return nil
	})
}

func scanStandaloneDocSkips(absSrc string, rep *scopeSkipReport) {
	_ = filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		rel := relPathOrRaw(absSrc, p)
		if walkErr != nil {
			if p != absSrc && isPermissionError(walkErr) && !pkgscope.IsArchiveOrIgnoredPath(rel) {
				rep.recordUnreadable(rel, walkErr)
			}
			return nil
		}
		if safefs.IsSymlinkDirEntry(d) {
			if !pkgscope.IsArchiveOrIgnoredPath(rel) {
				rep.recordSkipped(rel, safefs.ErrSymlinkOrNonRegular)
			}
			return nil
		}
		if d.IsDir() {
			if p != absSrc && pkgscope.IsArchiveOrIgnoredPath(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) || pkgscope.IsArchiveOrIgnoredPath(rel) {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".md" && ext != ".markdown" {
			return nil
		}
		if _, err := safefs.StatRegularFileUnderRoot(absSrc, rel, safefs.DefaultMaxSourceFileBytes); err != nil {
			if isPermissionError(err) {
				rep.recordUnreadable(rel, err)
			} else if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				rep.recordSkipped(rel, err)
			}
		}
		return nil
	})
}

// ResolveAbsRoot resolves root to a canonical absolute path.
func ResolveAbsRoot(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve source path %s: %w", root, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func buildLangFilter(langs []string) map[string]bool {
	if len(langs) == 0 {
		return nil
	}
	filter := make(map[string]bool, len(langs))
	for _, raw := range langs {
		for _, part := range strings.Split(raw, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p == "" || p == "auto" {
				return nil
			}
			switch p {
			case "golang":
				p = "go"
			case "python":
				p = "py"
			case "typescript":
				p = "ts"
			case "javascript":
				p = "js"
			case "rust":
				p = "rs"
			case "solidity":
				p = "sol"
			case "c++":
				p = "cpp"
			}
			filter[p] = true
		}
	}
	if len(filter) == 0 {
		return nil
	}
	return filter
}

func filterUnsafeScopedFilesWithReport(scope spi.BuildScope) (spi.BuildScope, scopeSkipReport) {
	var rep scopeSkipReport
	if strings.TrimSpace(scope.Root) == "" || len(scope.Files) == 0 {
		return scope, rep
	}
	filtered := make([]spi.ScopedFile, 0, len(scope.Files))
	for _, sf := range scope.Files {
		target := sf.AbsPath
		if target == "" {
			target = filepath.FromSlash(sf.Path)
		}
		if _, err := safefs.StatRegularFileUnderRoot(scope.Root, target, safefs.DefaultMaxSourceFileBytes); err != nil {
			if isPermissionError(err) {
				rep.recordUnreadable(sf.Path, err)
				continue
			}
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				rep.recordSkipped(sf.Path, err)
				continue
			}
		}
		filtered = append(filtered, sf)
	}
	scope.Files = filtered
	return scope, rep
}

func readGoModModulePathUnderRoot(root, rel string) string {
	raw, err := safefs.ReadRegularFileUnderRoot(root, rel, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return ""
	}
	return parseGoModModulePath(raw)
}

func parseGoModModulePath(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"'`)
		}
	}
	return ""
}

func inferWalkPackage(absRoot, lang, relPath, goModPath string) string {
	if lang != "go" || goModPath == "" {
		return ""
	}
	dir := filepath.ToSlash(filepath.Dir(relPath))
	pkg := goModPath
	if dir != "." && dir != "" {
		pkg = goModPath + "/" + dir
	}
	if strings.HasSuffix(relPath, "_test.go") {
		fset := token.NewFileSet()
		if src, rerr := safefs.ReadRegularFileUnderRoot(absRoot, relPath, safefs.DefaultMaxSourceFileBytes); rerr == nil {
			if f, err := parser.ParseFile(fset, relPath, src, parser.PackageClauseOnly); err == nil && f.Name != nil {
				if strings.HasSuffix(f.Name.Name, "_test") && !strings.HasSuffix(pkg, "_test") {
					pkg += "_test"
				}
			}
		}
	}
	return pkg
}

func srcCommitHash(ctx context.Context, srcRoot string) (string, error) {
	if strings.TrimSpace(srcRoot) == "" {
		return "", nil
	}
	res, err := gitCommitRunner.RunGit(ctx, srcRoot, []string{"rev-parse", "HEAD"}, execguard.Options{})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func removeSQLiteFiles(dbPath string) error {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
