package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/buildscope"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/score"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/graph/detect"
	"github.com/0xmhha/knowledge-system/internal/legacyv1bridge"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/v2build"
)

type buildV2Options struct {
	SrcRoot          string
	OutDir           string
	ScopePath        string
	Languages        []string
	Force            bool
	NoCache          bool
	WithKnowledge    bool
	Embedder         string
	EmbedModel       string
	EmbedDim         int
	OllamaURL        string
	MaxGitCommits    int
	EmbedderExplicit bool
	EmbedModelSet    bool
	EmbedDimSet      bool
}

// runBuildV2 executes a native CKS v2 cold build (or in-place incremental
// refresh when graph_v2.db already exists and neither --force nor --no-cache
// is set) into <OutDir>/graph_v2.db.
func runBuildV2(ctx context.Context, opts buildV2Options) error {
	absSrc, err := v2build.ResolveAbsRoot(opts.SrcRoot)
	if err != nil {
		return err
	}

	var explicitScope *spi.BuildScope
	if opts.ScopePath != "" {
		reg := v2build.NewRegistry(absSrc)
		s, goBuild, sErr := buildScopeFromFile(reg, absSrc, opts.ScopePath)
		if sErr != nil {
			return sErr
		}
		_, _ = fmt.Fprintf(os.Stderr, "ckg: scope %s: %d files for %s/%s cgo=%s\n",
			s.ConfigID, len(s.Files), goBuild.GOOS, goBuild.GOARCH, goBuild.CGOEnabled)
		explicitScope = &s
	}

	embedderArg := opts.Embedder
	if !opts.EmbedderExplicit {
		embedderArg = "auto"
	}

	res, err := v2build.Run(ctx, v2build.Options{
		SrcRoot:          absSrc,
		OutDir:           opts.OutDir,
		Scope:            explicitScope,
		Languages:        opts.Languages,
		ForceCold:        opts.Force || opts.NoCache,
		Incremental:      !opts.Force && !opts.NoCache,
		WithKnowledge:    opts.WithKnowledge,
		Embedder:         embedderArg,
		DefaultEmbedder:  "hash",
		EmbedModel:       opts.EmbedModel,
		EmbedDim:         opts.EmbedDim,
		OllamaURL:        opts.OllamaURL,
		MaxGitCommits:    opts.MaxGitCommits,
		EmbedderExplicit: opts.EmbedderExplicit,
		EmbedModelSet:    opts.EmbedModelSet,
		EmbedDimSet:      opts.EmbedDimSet,
	})
	if err != nil {
		return err
	}

	report := res.BuildReport
	_, _ = fmt.Fprintf(os.Stderr,
		"ckg: built v2 graph %s in %.2fs (route=%s, %d bytes, view_gen=%d, files=%d, changed=%d, deleted=%d, symbols=%d, edges=%d, facts=%d, findings=%d)\n",
		res.DBPath, res.Duration.Seconds(), report.Route, res.DBBytes, report.ViewGen,
		report.FilesProcessed, len(report.ChangedFiles), len(report.DeletedFiles),
		report.SymbolsWritten, report.EdgesWritten,
		report.StmtFactsWritten, report.FindingsWritten)
	if res.FullIngest != nil {
		ingestRep := res.FullIngest
		_, _ = fmt.Fprintf(os.Stderr,
			"ckg: ingested v2 knowledge (code=%d, constraints=%d, docs=%d, commits=%d, crs=%d, links=%d, superseded=%d)\n",
			ingestRep.CodeChunks, ingestRep.ConstraintChunks, ingestRep.DocChunks,
			ingestRep.CommitChunks, ingestRep.ChangeRequests, ingestRep.LinksWritten,
			ingestRep.SupersededApplied)
	} else if res.IncrementalSync != nil {
		syncRep := res.IncrementalSync
		_, _ = fmt.Fprintf(os.Stderr,
			"ckg: synced v2 knowledge incrementally (bootstrapped=%t, code_updated=%d, code_deleted=%d, constraints=%d, docs_updated=%d, docs_unchanged=%d, docs_deleted=%d, commits_added=%d, crs_added=%d, drift_suspect=%d, purged=%d)\n",
			syncRep.BootstrappedFull, syncRep.CodeChunksUpdated, syncRep.CodeChunksDeleted,
			syncRep.ConstraintChunks, syncRep.DocChunksUpdated, syncRep.DocChunksUnchanged,
			syncRep.DocChunksDeleted, syncRep.CommitChunksAdded, syncRep.ChangeRequestsAdded,
			syncRep.DriftReport.ChunksMarkedSuspect, syncRep.DriftReport.PurgedLinksAndZombies)
	}
	return nil
}

func newV2Embedder(backend, modelName string, dim int, ollamaURL string) (vector.Embedder, func() error, error) {
	return v2build.NewEmbedder(backend, modelName, dim, ollamaURL)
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
			stats, err := legacyv1bridge.ImportFromLegacyDB(inPath, outPath)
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
