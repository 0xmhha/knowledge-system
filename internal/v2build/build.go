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
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	ccfe "github.com/0xmhha/knowledge-system/internal/frontends/cc"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	javafe "github.com/0xmhha/knowledge-system/internal/frontends/java"
	"github.com/0xmhha/knowledge-system/internal/frontends/linkers"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	rsfe "github.com/0xmhha/knowledge-system/internal/frontends/rust"
	"github.com/0xmhha/knowledge-system/internal/frontends/treesitter"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	ccscope "github.com/0xmhha/knowledge-system/internal/scope/cc"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
	javascope "github.com/0xmhha/knowledge-system/internal/scope/java"
	pyscope "github.com/0xmhha/knowledge-system/internal/scope/python"
	rsscope "github.com/0xmhha/knowledge-system/internal/scope/rust"
	tsscope "github.com/0xmhha/knowledge-system/internal/scope/typescript"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/frontend/toolchain"
	pkgscope "github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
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
	Duration         time.Duration                    `json:"duration"`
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

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create output dir %s: %w", filepath.Dir(dbPath), err)
	}

	if mode == ModeVector {
		return runVectorOnly(ctx, start, dbPath, absSrc, opts)
	}

	reg := NewRegistry(absSrc)
	defer func() { _ = reg.Close() }()

	var scope spi.BuildScope
	if opts.Scope != nil {
		scope = *opts.Scope
	} else if opts.UseWalkFallback {
		scope, err = WalkBuildScope(reg, absSrc, opts.Languages)
		if err != nil {
			return nil, err
		}
	} else {
		resolver := pkgscope.NewResolver(reg)
		scope, err = resolver.Resolve(ctx, absSrc, pkgscope.ResolveOptions{
			Languages: opts.Languages,
			BuildTags: opts.BuildTags,
			SkipTests: opts.SkipTests,
		})
		if err != nil {
			return nil, err
		}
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

	res := &Result{
		DBPath:      dbPath,
		BuildReport: buildRep,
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
		res.IncrementalSync = syncRep

		if buildRep.Route != "clean" ||
			syncRep.BootstrappedFull ||
			syncRep.CodeChunksUpdated > 0 ||
			syncRep.CodeChunksDeleted > 0 ||
			syncRep.DocChunksUpdated > 0 ||
			syncRep.DocChunksDeleted > 0 ||
			syncRep.CommitChunksAdded > 0 {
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
		ingestRep, err := ingestStandaloneDocs(ctx, v2Store, bridge, absSrc)
		if err != nil {
			return nil, err
		}
		res.BuildReport = merge.BuildReport{
			ViewGen: 0,
			Route:   "standalone_docs",
		}
		res.FullIngest = ingestRep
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

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// NewRegistry registers all available v2 language frontends, on-demand
// analyzers, scope extractors, and cross-language linkers into a fresh SPI Registry
// backed by a shared process-wide bounded ToolchainPool. Callers must invoke reg.Close().
func NewRegistry(root string) *spi.Registry {
	pool := toolchain.NewPool(toolchain.Options{
		MaxSessions: toolchain.DefaultMaxSessions,
		IdleTTL:     toolchain.DefaultIdleTTL,
	})
	return NewRegistryWithPool(root, pool)
}

// NewRegistryWithPool registers all available v2 language frontends, on-demand
// analyzers, scope extractors, and cross-language linkers into a fresh SPI Registry
// sharing pool across all LSP-capable frontends. Callers must invoke reg.Close().
func NewRegistryWithPool(root string, pool *toolchain.Pool) *spi.Registry {
	reg := spi.NewRegistry()
	if pool == nil {
		pool = toolchain.NewPool(toolchain.Options{
			MaxSessions: toolchain.DefaultMaxSessions,
			IdleTTL:     toolchain.DefaultIdleTTL,
		})
	}
	reg.RegisterCloser(pool)

	tsPool := treesitter.NewPool(treesitter.DefaultPoolOptions())
	reg.RegisterCloser(closerFunc(func() error {
		tsPool.Close()
		return nil
	}))

	reg.RegisterScopeExtractor(goscope.NewExtractor())
	reg.RegisterScopeExtractor(tsscope.NewExtractor())
	reg.RegisterScopeExtractor(pyscope.NewExtractor())
	reg.RegisterScopeExtractor(rsscope.NewExtractor())
	reg.RegisterScopeExtractor(javascope.NewExtractor())
	reg.RegisterScopeExtractor(ccscope.NewExtractor())

	router := pool.Router()
	frontends := []spi.LanguageFrontend{
		gofe.NewFrontend(),
		tsfe.NewFrontend(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		tsfe.NewJSFrontend(tsfe.WithLSPRouter(router), tsfe.WithPool(tsPool)),
		pyfe.NewFrontend(pyfe.WithLSPRouter(router)),
		rsfe.NewFrontend(rsfe.WithLSPRouter(router)),
		javafe.NewFrontend(javafe.WithLSPRouter(router)),
		ccfe.NewCFrontend(ccfe.WithLSPRouter(router), ccfe.WithEnableLSP(true)),
		ccfe.NewCPPFrontend(ccfe.WithLSPRouter(router), ccfe.WithEnableLSP(true)),
		linkers.NewProtoFrontend(),
		linkers.NewSolidityFrontend(),
	}
	for _, fe := range frontends {
		reg.RegisterFrontend(fe)
		if oda, ok := fe.(spi.OnDemandAnalyzer); ok {
			reg.RegisterAnalyzer(oda)
		}
	}

	reg.RegisterLinker(linkers.NewProtoGRPCLinker())
	reg.RegisterLinker(linkers.NewSolidityABILinker())
	reg.RegisterLinker(linkers.NewCGoFFILinker(linkers.WithCGoWorkspaceRoot(root)))

	return reg
}

// WalkBuildScope discovers supported source files under absSrc matching langs.
func WalkBuildScope(reg *spi.Registry, absSrc string, langs []string) (spi.BuildScope, error) {
	langFilter := buildLangFilter(langs)
	goModPath := readGoModModulePath(filepath.Join(absSrc, "go.mod"))

	var files []spi.ScopedFile
	err := filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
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
		if !d.Type().IsRegular() {
			return nil
		}
		relFS, err := filepath.Rel(absSrc, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relFS)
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
		pkg := inferWalkPackage(lang, p, rel, goModPath)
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
		return spi.BuildScope{}, fmt.Errorf("walk source tree %s: %w", absSrc, err)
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
	}, nil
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

func readGoModModulePath(goModFile string) string {
	raw, err := os.ReadFile(goModFile)
	if err != nil {
		return ""
	}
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

func inferWalkPackage(lang, absFile, relPath, goModPath string) string {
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
		if f, err := parser.ParseFile(fset, absFile, nil, parser.PackageClauseOnly); err == nil && f.Name != nil {
			if strings.HasSuffix(f.Name.Name, "_test") && !strings.HasSuffix(pkg, "_test") {
				pkg += "_test"
			}
		}
	}
	return pkg
}

func srcCommitHash(ctx context.Context, srcRoot string) (string, error) {
	if strings.TrimSpace(srcRoot) == "" {
		return "", nil
	}
	res, err := gitCommitRunner.Run(ctx, "git", []string{"-C", srcRoot, "rev-parse", "HEAD"}, execguard.Options{
		ExtraEnv:     execguard.GitIsolatedEnv(),
		IsolatedHome: true,
	})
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
