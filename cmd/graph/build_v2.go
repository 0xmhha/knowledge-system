package main

import (
	"context"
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

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/buildscope"
	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	ccfe "github.com/0xmhha/knowledge-system/internal/frontends/cc"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	javafe "github.com/0xmhha/knowledge-system/internal/frontends/java"
	"github.com/0xmhha/knowledge-system/internal/frontends/linkers"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	rsfe "github.com/0xmhha/knowledge-system/internal/frontends/rust"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	"github.com/0xmhha/knowledge-system/internal/graph/detect"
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

type buildV2Options struct {
	SrcRoot       string
	OutDir        string
	ScopePath     string
	Languages     []string
	Force         bool
	NoCache       bool
	WithKnowledge bool
	Embedder      string
	EmbedModel    string
	EmbedDim      int
	OllamaURL     string
	MaxGitCommits int
}

// runBuildV2 executes a native CKS v2 cold build into <OutDir>/graph_v2.db.
func runBuildV2(ctx context.Context, opts buildV2Options) error {
	start := time.Now()
	dbPath := filepath.Join(opts.OutDir, "graph_v2.db")

	if fileExists(dbPath) {
		if !opts.Force && !opts.NoCache {
			_, _ = fmt.Fprintf(os.Stderr, "ckg: graph_v2 already exists at %s (use --force to rebuild)\n", dbPath)
			return nil
		}
		if err := removeSQLiteFiles(dbPath); err != nil {
			return fmt.Errorf("remove existing graph_v2.db: %w", err)
		}
	}

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", opts.OutDir, err)
	}

	absSrc, err := resolveAbsRoot(opts.SrcRoot)
	if err != nil {
		return err
	}

	reg := newV2Registry(absSrc)

	var scope spi.BuildScope
	if opts.ScopePath != "" {
		var goBuild *detect.GoBuild
		scope, goBuild, err = buildScopeFromFile(reg, absSrc, opts.ScopePath)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(os.Stderr, "ckg: scope %s: %d files for %s/%s cgo=%s\n",
			scope.ConfigID, len(scope.Files), goBuild.GOOS, goBuild.GOARCH, goBuild.CGOEnabled)
	} else {
		scope, err = walkBuildScope(reg, absSrc, opts.Languages)
		if err != nil {
			return err
		}
	}

	v2Store, err := v2sqlite.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open v2 store: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = v2Store.Close()
		}
	}()

	if err := v2Store.Migrate(); err != nil {
		return fmt.Errorf("migrate v2 schema: %w", err)
	}

	var orchOpts []merge.Option
	if sha, shaErr := srcCommitHash(absSrc); shaErr == nil && sha != "" {
		orchOpts = append(orchOpts, merge.WithCommitSHA(sha))
	}
	report, err := merge.NewOrchestrator(v2Store, reg, orchOpts...).BuildCold(ctx, scope)
	if err != nil {
		return fmt.Errorf("v2 build cold: %w", err)
	}

	var ingestRep *knowledge.IngestReport
	if opts.WithKnowledge {
		emb, closeEmb, err := newV2Embedder(opts.Embedder, opts.EmbedModel, opts.EmbedDim, opts.OllamaURL)
		if err != nil {
			return fmt.Errorf("init v2 embedder: %w", err)
		}
		if closeEmb != nil {
			defer func() { _ = closeEmb() }()
		}
		bridge := vector.NewBridge(v2Store, emb)
		ingestRep, err = knowledge.IngestWorkspace(ctx, v2Store, bridge, knowledge.IngestOptions{
			Root:          absSrc,
			ViewGen:       report.ViewGen,
			MaxGitCommits: opts.MaxGitCommits,
		})
		if err != nil {
			return fmt.Errorf("v2 knowledge ingest: %w", err)
		}
		if err := v2Store.Analyze(); err != nil {
			return fmt.Errorf("analyze v2 store after knowledge ingest: %w", err)
		}
	}

	if err := v2Store.Close(); err != nil {
		return fmt.Errorf("close v2 store: %w", err)
	}
	closed = true

	var dbBytes int64
	if info, statErr := os.Stat(dbPath); statErr == nil {
		dbBytes = info.Size()
	}

	_, _ = fmt.Fprintf(os.Stderr,
		"ckg: built v2 graph %s in %.2fs (%d bytes, view_gen=%d, files=%d, symbols=%d, edges=%d, facts=%d, findings=%d)\n",
		dbPath, time.Since(start).Seconds(), dbBytes, report.ViewGen,
		report.FilesProcessed, report.SymbolsWritten, report.EdgesWritten,
		report.StmtFactsWritten, report.FindingsWritten)
	if ingestRep != nil {
		_, _ = fmt.Fprintf(os.Stderr,
			"ckg: ingested v2 knowledge (code=%d, constraints=%d, docs=%d, commits=%d, crs=%d, links=%d, superseded=%d)\n",
			ingestRep.CodeChunks, ingestRep.ConstraintChunks, ingestRep.DocChunks,
			ingestRep.CommitChunks, ingestRep.ChangeRequests, ingestRep.LinksWritten,
			ingestRep.SupersededApplied)
	}
	return nil
}

func newV2Embedder(backend, modelName string, dim int, ollamaURL string) (vector.Embedder, func() error, error) {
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

// newV2Registry registers all available frontends, analyzers, scope extractors,
// and cross-language linkers into a fresh SPI Registry.
func newV2Registry(root string) *spi.Registry {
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

func buildScopeFromFile(reg *spi.Registry, absSrc, scopePath string) (spi.BuildScope, *detect.GoBuild, error) {
	s, b, _, err := loadScope(scopePath)
	if err != nil {
		return spi.BuildScope{}, nil, err
	}

	env := make(map[string]string)
	if b.GOOS != "" {
		env["GOOS"] = b.GOOS
	}
	if b.GOARCH != "" {
		env["GOARCH"] = b.GOARCH
	}
	if b.CGOEnabled != "" {
		env["CGO_ENABLED"] = b.CGOEnabled
	}

	triple := ""
	if b.GOOS != "" && b.GOARCH != "" {
		triple = b.GOOS + "/" + b.GOARCH
	} else if b.GOOS != "" {
		triple = b.GOOS
	} else if b.GOARCH != "" {
		triple = b.GOARCH
	}

	configID := s.ConfigID
	if configID == "" {
		configID = "default"
	}

	outside := make([]spi.ExternalModule, 0, len(s.OutsideModules))
	for _, m := range s.OutsideModules {
		outside = append(outside, spi.ExternalModule{
			Name:      m.Path,
			Version:   m.Version,
			LocalPath: m.Dir,
			Replace:   m.Replace,
		})
	}

	files := make([]spi.ScopedFile, 0, len(s.Files))
	for _, f := range s.Files {
		rel := filepath.ToSlash(f.Path)
		layer := model.LayerProduction
		if f.Role == buildscope.RoleTest {
			layer = model.LayerTest
		}
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  filepath.Join(absSrc, filepath.FromSlash(rel)),
			Language: resolveScopeFileLang(reg, f.Language, rel),
			Package:  f.Package,
			Layer:    layer,
		})
	}

	scope := spi.BuildScope{
		Root:           absSrc,
		BuildSystem:    "go",
		ConfigID:       configID,
		TargetTriple:   triple,
		Env:            env,
		BuildTags:      append([]string(nil), b.Tags...),
		Files:          files,
		EntryPoints:    append([]string(nil), s.EntryPoints...),
		OutsideModules: outside,
	}
	return scope, b, nil
}

func walkBuildScope(reg *spi.Registry, absSrc string, langs []string) (spi.BuildScope, error) {
	langFilter := buildLangFilter(reg, langs)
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

func resolveScopeFileLang(reg *spi.Registry, rawLang, relPath string) string {
	norm := strings.ToLower(strings.TrimSpace(rawLang))
	if norm != "" {
		if _, ok := reg.Frontend(norm); ok {
			return norm
		}
	}
	if fe, ok := reg.FrontendForPath(relPath); ok {
		return fe.Language()
	}
	return norm
}

func buildLangFilter(reg *spi.Registry, langs []string) map[string]bool {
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
			if _, ok := reg.Frontend(p); ok {
				filter[p] = true
			} else {
				filter[p] = true
			}
		}
	}
	if len(filter) == 0 {
		return nil
	}
	return filter
}

func shouldSkipWalkDir(name string) bool {
	switch name {
	case ".git", ".hg", ".svn", ".ckg", "vendor", "node_modules", ".next", "dist", ".venv", "__pycache__", ".cache", ".tox":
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

func resolveAbsRoot(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve source path %s: %w", root, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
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

// newMigrateV2Cmd implements `ckg migrate-v2` to convert legacy v1 graph.db to CKS v2 graph_v2.db.
func newMigrateV2Cmd() *cobra.Command {
	var inPath, outPath, graphDir string
	var force, skipReach bool
	cmd := &cobra.Command{
		Use:   "migrate-v2",
		Short: "Migrate a legacy v1 graph.db to CKS v2 graph_v2.db",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if graphDir != "" {
				if inPath == "" {
					inPath = filepath.Join(graphDir, "graph.db")
				}
				if outPath == "" {
					outPath = filepath.Join(graphDir, "graph_v2.db")
				}
			}
			if inPath == "" || outPath == "" {
				return fmt.Errorf("specify --graph <dir> or both --in <graph.db> and --out <graph_v2.db>")
			}
			if !fileExists(inPath) {
				return fmt.Errorf("input v1 graph not found at %s", inPath)
			}
			if info, err := os.Stat(outPath); err == nil {
				if info.IsDir() {
					return fmt.Errorf("output path %s is a directory", outPath)
				}
				if !force {
					return fmt.Errorf("output already exists at %s (use --force to overwrite)", outPath)
				}
				if err := removeSQLiteFiles(outPath); err != nil {
					return fmt.Errorf("remove existing output %s: %w", outPath, err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				return fmt.Errorf("create output directory: %w", err)
			}

			start := time.Now()
			stats, err := v2sqlite.ImportFromLegacyDB(inPath, outPath)
			if err != nil {
				return fmt.Errorf("migrate v1->v2: %w", err)
			}

			var reachRows int
			if !skipReach {
				reachRows, err = ensureMigrateReachIndex(outPath, stats.ViewGen)
				if err != nil {
					return err
				}
			}

			v2Bytes := stats.V2Bytes
			if info, statErr := os.Stat(outPath); statErr == nil {
				v2Bytes = info.Size()
			}
			reductionPct := 0.0
			if stats.V1Bytes > 0 {
				reductionPct = 100.0 * (1.0 - float64(v2Bytes)/float64(stats.V1Bytes))
			}

			_, _ = fmt.Fprintf(os.Stderr,
				"ckg: migrated %s -> %s in %.2fs (v1_bytes=%d, v2_bytes=%d, reduction=%.1f%%, symbols=%d, edges=%d, facts=%d, reach_rows=%d, trigram_rows=%d)\n",
				inPath, outPath, time.Since(start).Seconds(),
				stats.V1Bytes, v2Bytes, reductionPct,
				stats.V2Symbols, stats.V2Edges, stats.V2StmtFacts,
				reachRows, stats.TrigramRows)
			return nil
		},
	}
	cmd.Flags().StringVar(&inPath, "in", "", "path to legacy v1 graph.db")
	cmd.Flags().StringVar(&outPath, "out", "", "path to output v2 graph_v2.db")
	cmd.Flags().StringVar(&graphDir, "graph", "", "directory shortcut (<dir>/graph.db -> <dir>/graph_v2.db)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing output graph_v2.db")
	cmd.Flags().BoolVar(&skipReach, "skip-reach", false, "skip precomputing reach_index for migrated database")
	return cmd
}

func ensureMigrateReachIndex(outPath string, viewGen int64) (int, error) {
	v2Store, err := v2sqlite.Open(outPath)
	if err != nil {
		return 0, fmt.Errorf("open migrated v2 store: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = v2Store.Close()
		}
	}()

	var reachCount int
	if err := v2Store.DB().QueryRow(`SELECT COUNT(*) FROM reach_index WHERE view_gen = ?`, viewGen).Scan(&reachCount); err != nil {
		return 0, fmt.Errorf("count reach_index: %w", err)
	}
	if reachCount > 0 {
		if err := v2Store.Close(); err != nil {
			return 0, fmt.Errorf("close migrated v2 store: %w", err)
		}
		closed = true
		return reachCount, nil
	}

	syms, err := loadSymbolsForReach(v2Store, viewGen)
	if err != nil {
		return 0, err
	}
	edges, err := loadEdgesForReach(v2Store, viewGen)
	if err != nil {
		return 0, err
	}

	entries := score.ComputeReachIndex(viewGen, syms, edges, score.DefaultReachOptions())
	if err := v2Store.InsertReachEntries(entries); err != nil {
		return 0, fmt.Errorf("insert reach_index: %w", err)
	}
	if err := v2Store.Analyze(); err != nil {
		return 0, fmt.Errorf("analyze migrated v2 store: %w", err)
	}
	if err := v2Store.Vacuum(); err != nil {
		return 0, fmt.Errorf("vacuum migrated v2 store: %w", err)
	}
	if err := v2Store.Close(); err != nil {
		return 0, fmt.Errorf("close migrated v2 store: %w", err)
	}
	closed = true
	return len(entries), nil
}

func loadSymbolsForReach(store *v2sqlite.Store, viewGen int64) ([]model.Symbol, error) {
	rows, err := store.DB().Query(
		`SELECT sym_pk, kind, layer FROM symbols WHERE view_gen = ?`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("query symbols for reach: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var syms []model.Symbol
	for rows.Next() {
		var sym model.Symbol
		var layer string
		if err := rows.Scan(&sym.SymPK, &sym.Kind, &layer); err != nil {
			return nil, fmt.Errorf("scan symbol for reach: %w", err)
		}
		sym.Layer = model.Layer(layer)
		syms = append(syms, sym)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate symbols for reach: %w", err)
	}
	return syms, nil
}

func loadEdgesForReach(store *v2sqlite.Store, viewGen int64) ([]model.Edge, error) {
	rows, err := store.DB().Query(
		`SELECT src_pk, dst_pk, kind_id, is_cross_layer FROM edges WHERE view_gen = ?`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("query edges for reach: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var edges []model.Edge
	for rows.Next() {
		var e model.Edge
		var kindID, cross int
		if err := rows.Scan(&e.SrcPK, &e.DstPK, &kindID, &cross); err != nil {
			return nil, fmt.Errorf("scan edge for reach: %w", err)
		}
		e.KindID = model.EdgeKindID(kindID)
		e.IsCrossLayer = cross != 0
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate edges for reach: %w", err)
	}
	return edges, nil
}
