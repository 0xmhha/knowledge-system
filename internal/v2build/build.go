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
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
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
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

// Options configures a CKS v2 cold build or in-place incremental reindex.
type Options struct {
	SrcRoot          string
	DBPath           string          // explicit path to graph_v2.db; overrides OutDir when set
	OutDir           string          // directory containing graph_v2.db when DBPath is empty
	Scope            *spi.BuildScope // optional pre-resolved scope (e.g., from `ckg --scope`)
	Languages        []string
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

	dbPath, err := ResolveDBPath(opts.DBPath, opts.OutDir)
	if err != nil {
		return nil, err
	}

	absSrc, err := ResolveAbsRoot(opts.SrcRoot)
	if err != nil {
		return nil, err
	}

	dbExists := fileExists(dbPath)
	if dbExists && opts.ForceCold {
		if err := removeSQLiteFiles(dbPath); err != nil {
			return nil, fmt.Errorf("remove existing graph_v2.db: %w", err)
		}
		dbExists = false
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create output dir %s: %w", filepath.Dir(dbPath), err)
	}

	reg := NewRegistry(absSrc)

	var scope spi.BuildScope
	if opts.Scope != nil {
		scope = *opts.Scope
	} else {
		scope, err = WalkBuildScope(reg, absSrc, opts.Languages)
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
	if sha, shaErr := srcCommitHash(absSrc); shaErr == nil && sha != "" {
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

	if opts.WithKnowledge {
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
				return nil, fmt.Errorf("v2 incremental knowledge sync: %w", err)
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
					return nil, fmt.Errorf("analyze v2 store after incremental sync: %w", err)
				}
			}
		} else {
			ingestRep, err := knowledge.IngestWorkspace(ctx, v2Store, bridge, knowledge.IngestOptions{
				Root:          absSrc,
				ViewGen:       buildRep.ViewGen,
				MaxGitCommits: opts.MaxGitCommits,
			})
			if err != nil {
				return nil, fmt.Errorf("v2 knowledge ingest: %w", err)
			}
			res.FullIngest = ingestRep
			if err := v2Store.Analyze(); err != nil {
				return nil, fmt.Errorf("analyze v2 store after knowledge ingest: %w", err)
			}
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

// NewRegistry registers all available v2 language frontends, on-demand
// analyzers, scope extractors, and cross-language linkers into a fresh SPI Registry.
func NewRegistry(root string) *spi.Registry {
	reg := spi.NewRegistry()

	reg.RegisterScopeExtractor(goscope.NewExtractor())
	reg.RegisterScopeExtractor(tsscope.NewExtractor())
	reg.RegisterScopeExtractor(pyscope.NewExtractor())
	reg.RegisterScopeExtractor(rsscope.NewExtractor())
	reg.RegisterScopeExtractor(javascope.NewExtractor())
	reg.RegisterScopeExtractor(ccscope.NewExtractor())

	frontends := []spi.LanguageFrontend{
		gofe.NewFrontend(),
		tsfe.NewFrontend(),
		pyfe.NewFrontend(),
		rsfe.NewFrontend(),
		javafe.NewFrontend(),
		ccfe.NewCFrontend(ccfe.WithEnableLSP(false)),
		ccfe.NewCPPFrontend(ccfe.WithEnableLSP(false)),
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
			if p != absSrc && shouldSkipWalkDir(d.Name()) {
				return filepath.SkipDir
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
			case "typescript", "javascript", "js":
				p = "ts"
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

func shouldSkipWalkDir(name string) bool {
	switch name {
	case ".git", ".hg", ".svn", ".ckg", ".cks", "vendor", "node_modules", ".next", "dist", ".venv", "__pycache__", ".cache", ".tox":
		return true
	default:
		return false
	}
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

func srcCommitHash(srcRoot string) (string, error) {
	cmd := exec.Command("git", "-C", srcRoot, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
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
