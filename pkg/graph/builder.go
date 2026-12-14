package graph

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

const defaultChurnThreshold = 0.40

// Option configures a Builder instance.
type Option func(*Builder)

// BuildReport summarizes the generation, file counts, graph size, and latency
// produced by Builder.BuildCold or Builder.SyncIncremental.
type BuildReport struct {
	ViewGen        int64
	ParentGen      int64
	Incremental    bool
	FilesTotal     int
	FilesRebuilt   int
	Symbols        int
	Edges          int
	StmtFacts      int
	ReachEntries   int
	CrossLangEdges int
	Warnings       []string
	Duration       time.Duration
}

// Builder constructs and incrementally synchronizes versioned code graphs
// strictly against L0 Hexagonal SPI ports (spi.GraphStore, spi.LanguageFrontend,
// spi.ScopeExtractor, spi.CrossLangLinker, and spi.ScopePolicy).
type Builder struct {
	store          spi.GraphStore
	registry       *spi.Registry
	frontends      []spi.LanguageFrontend
	extractors     []spi.ScopeExtractor
	linkers        []spi.CrossLangLinker
	policies       []spi.ScopePolicy
	churnThreshold float64
	maxFileBytes   int64
}

// WithStore sets the required spi.GraphStore persistence backend.
func WithStore(s spi.GraphStore) Option {
	return func(b *Builder) {
		b.store = s
	}
}

// WithRegistry sets a pre-populated spi.Registry. Additional providers supplied
// via WithFrontend, WithScopeExtractor, or WithCrossLangLinker are registered
// into this registry.
func WithRegistry(r *spi.Registry) Option {
	return func(b *Builder) {
		b.registry = r
	}
}

// WithFrontend registers a LanguageFrontend (and OnDemandAnalyzer if implemented).
func WithFrontend(fe spi.LanguageFrontend) Option {
	return func(b *Builder) {
		if fe != nil {
			b.frontends = append(b.frontends, fe)
		}
	}
}

// WithScopeExtractor registers a ScopeExtractor for build-scope discovery.
func WithScopeExtractor(ext spi.ScopeExtractor) Option {
	return func(b *Builder) {
		if ext != nil {
			b.extractors = append(b.extractors, ext)
		}
	}
}

// WithCrossLangLinker registers a CrossLangLinker invoked across enriched units.
func WithCrossLangLinker(l spi.CrossLangLinker) Option {
	return func(b *Builder) {
		if l != nil {
			b.linkers = append(b.linkers, l)
		}
	}
}

// WithScopePolicy appends a ScopePolicy filter. Multiple WithScopePolicy calls
// are chained in registration order prior to indexing.
func WithScopePolicy(p spi.ScopePolicy) Option {
	return func(b *Builder) {
		if p != nil {
			b.policies = append(b.policies, p)
		}
	}
}

// WithChurnThreshold sets the file-churn fraction in (0, 1] above which
// SyncIncremental falls back to a full cold rebuild (default 0.40).
func WithChurnThreshold(ratio float64) Option {
	return func(b *Builder) {
		if ratio > 0 && ratio <= 1.0 {
			b.churnThreshold = ratio
		}
	}
}

// WithMaxSourceFileBytes sets the per-file byte limit enforced when reading
// repository source files into the graph store (defaults to
// safefs.DefaultMaxSourceFileBytes when n <= 0).
func WithMaxSourceFileBytes(n int64) Option {
	return func(b *Builder) {
		if n > 0 {
			b.maxFileBytes = n
		}
	}
}

func (b *Builder) maxSourceFileBytes() int64 {
	if b != nil && b.maxFileBytes > 0 {
		return b.maxFileBytes
	}
	return safefs.DefaultMaxSourceFileBytes
}

// NewBuilder constructs a Builder and validates that a GraphStore was supplied.
func NewBuilder(opts ...Option) (*Builder, error) {
	b := &Builder{
		churnThreshold: defaultChurnThreshold,
		maxFileBytes:   safefs.DefaultMaxSourceFileBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if b.store == nil {
		return nil, errors.New("graph.NewBuilder: GraphStore is required (use WithStore)")
	}
	if b.registry == nil {
		b.registry = spi.NewRegistry()
	}
	for _, ext := range b.extractors {
		b.registry.RegisterScopeExtractor(ext)
	}
	for _, fe := range b.frontends {
		b.registry.RegisterFrontend(fe)
		if oda, ok := fe.(spi.OnDemandAnalyzer); ok {
			b.registry.RegisterAnalyzer(oda)
		}
	}
	for _, l := range b.linkers {
		b.registry.RegisterLinker(l)
	}
	return b, nil
}

// Close releases resources held by Builder's registered SPI providers via
// Registry.Close(). It does NOT close the caller-owned spi.GraphStore passed to
// WithStore.
func (b *Builder) Close() error {
	if b == nil || b.registry == nil {
		return nil
	}
	return b.registry.Close()
}

// BuildCold executes a full cold graph build for root (or scopeOverride[0] when
// provided), runs Tier-A ExtractFast, Tier-B EnrichSemantic, all registered
// CrossLangLinkers, HITS, ReachIndex, and file trigrams, and atomically
// publishes the new ViewGen.
func (b *Builder) BuildCold(ctx context.Context, root string, scopeOverride ...spi.BuildScope) (BuildReport, spi.GraphDelta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	scope, err := b.resolveScope(ctx, root, scopeOverride...)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	return b.buildColdWithScope(ctx, scope, 0, nil, nil)
}

// SyncIncremental diffs current scoped files against the active generation's
// FileBlobs. If no active generation exists or file churn exceeds
// churnThreshold, it performs a full cold rebuild; otherwise it computes the
// reverse-dependency dirty closure, rebuilds only dirty files, carries forward
// clean slices, publishes a new ViewGen, and returns an accurate GraphDelta.
func (b *Builder) SyncIncremental(ctx context.Context, root string, scopeOverride ...spi.BuildScope) (BuildReport, spi.GraphDelta, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}

	parentGen, err := b.store.ActiveViewGen()
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: active view_gen: %w", err)
	}
	if parentGen <= 0 {
		return b.BuildCold(ctx, root, scopeOverride...)
	}

	scope, err := b.resolveScope(ctx, root, scopeOverride...)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	prevBlobs, err := b.store.ListFileBlobs(parentGen)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: list file_blobs for gen %d: %w", parentGen, err)
	}
	if len(prevBlobs) == 0 {
		return b.buildColdWithScope(ctx, scope, parentGen, nil, nil)
	}

	prevByPath := make(map[string]model.FileBlob, len(prevBlobs))
	prevPathByID := make(map[int64]string, len(prevBlobs))
	for _, fb := range prevBlobs {
		prevByPath[fb.FilePath] = fb
		prevPathByID[fb.FileID] = fb.FilePath
	}

	maxBytes := b.maxSourceFileBytes()
	var warnings []string
	activeFiles := make([]spi.ScopedFile, 0, len(scope.Files))
	scopeByPath := make(map[string]spi.ScopedFile, len(scope.Files))
	diskContents := make(map[string][]byte)
	var addedFiles, modifiedFiles, deletedFiles []string

	for i := range scope.Files {
		sf := scope.Files[i]
		sha := sf.SHA256
		if sha == "" {
			raw, rErr := readScopedFileBounded(scope.Root, sf, maxBytes)
			if rErr != nil {
				if isSkippedSourceError(rErr) {
					warnings = append(warnings, formatSkipWarning(sf.Path, rErr))
					slog.Warn("graph: skipped unsafe or oversized source file", "path", sf.Path, "error", rErr)
					continue
				}
				return BuildReport{}, spi.GraphDelta{}, rErr
			}
			diskContents[sf.Path] = raw
			sha = sha256HexBytes(raw)
			sf.SHA256 = sha
		}
		activeFiles = append(activeFiles, sf)
		scopeByPath[sf.Path] = sf
		prev, exists := prevByPath[sf.Path]
		if !exists {
			addedFiles = append(addedFiles, sf.Path)
			continue
		}
		if prev.SHA256 != sha || prev.Layer != sf.Layer || prev.Language != sf.Language {
			modifiedFiles = append(modifiedFiles, sf.Path)
		}
	}
	scope.Files = activeFiles
	for p := range prevByPath {
		if _, exists := scopeByPath[p]; !exists {
			deletedFiles = append(deletedFiles, p)
		}
	}
	sort.Strings(addedFiles)
	sort.Strings(modifiedFiles)
	sort.Strings(deletedFiles)

	if len(addedFiles) == 0 && len(modifiedFiles) == 0 && len(deletedFiles) == 0 {
		rep := BuildReport{
			ViewGen:     parentGen,
			ParentGen:   parentGen,
			Incremental: true,
			FilesTotal:  len(scope.Files),
			Warnings:    warnings,
			Duration:    time.Since(start),
		}
		delta := spi.GraphDelta{
			ViewGen:   parentGen,
			ParentGen: parentGen,
		}
		return rep, delta, nil
	}

	denom := len(prevBlobs)
	if len(scope.Files) > denom {
		denom = len(scope.Files)
	}
	if denom == 0 {
		denom = 1
	}
	churn := float64(len(addedFiles)+len(modifiedFiles)+len(deletedFiles)) / float64(denom)
	if churn > b.churnThreshold {
		prevSyms, sErr := b.store.ListSymbols(parentGen)
		if sErr != nil {
			return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: list symbols for gen %d: %w", parentGen, sErr)
		}
		rep, delta, err := b.buildColdWithScope(ctx, scope, parentGen, diskContents, warnings)
		if err != nil {
			return rep, delta, err
		}
		delta.AddedFiles = addedFiles
		delta.ModifiedFiles = modifiedFiles
		delta.DeletedFiles = deletedFiles
		delta.AddedSymbols = nil
		newSyms, err := b.store.ListSymbols(rep.ViewGen)
		if err != nil {
			return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: list symbols for gen %d: %w", rep.ViewGen, err)
		}
		populateSymbolDelta(&delta, prevSyms, newSyms, nil)
		return rep, delta, nil
	}

	newDepsMap, err := b.computeDependenciesMap(ctx, scope)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	dirtyFiles, err := b.computeDirtyClosure(parentGen, prevByPath, prevPathByID, newDepsMap, scopeByPath, modifiedFiles, addedFiles, deletedFiles)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	var dirtyInScope []spi.ScopedFile
	var dirtyPaths []string
	for _, sf := range scope.Files {
		if dirtyFiles[sf.Path] {
			dirtyInScope = append(dirtyInScope, sf)
			dirtyPaths = append(dirtyPaths, sf.Path)
		}
	}
	sort.Strings(dirtyPaths)

	prevSyms, err := b.store.ListSymbols(parentGen)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: list prev symbols: %w", err)
	}
	prevEdges, err := b.store.ListEdges(parentGen)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: list prev edges: %w", err)
	}

	newGen, err := b.store.BeginViewGen(parentGen, "", true)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: begin incremental view_gen: %w", err)
	}
	if err := b.upsertBuildConfig(scope); err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	cleanSlice, cleanBlobs, err := b.extractCleanSlice(newGen, prevBlobs, prevSyms, prevEdges, prevPathByID, scopeByPath, dirtyFiles)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	dirtyContents := make(map[string][]byte, len(dirtyInScope))
	dirtyBlobs := make([]model.FileBlob, 0, len(dirtyInScope))
	activeDirty := make([]spi.ScopedFile, 0, len(dirtyInScope))
	activeDirtyPaths := make([]string, 0, len(dirtyPaths))
	skippedDirty := make(map[string]bool)
	for _, sf := range dirtyInScope {
		raw, ok := diskContents[sf.Path]
		if !ok {
			raw, err = readScopedFileBounded(scope.Root, sf, maxBytes)
			if err != nil {
				if isSkippedSourceError(err) {
					warnings = append(warnings, formatSkipWarning(sf.Path, err))
					slog.Warn("graph: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
					skippedDirty[sf.Path] = true
					continue
				}
				return BuildReport{}, spi.GraphDelta{}, err
			}
		}
		activeDirty = append(activeDirty, sf)
		activeDirtyPaths = append(activeDirtyPaths, sf.Path)
		dirtyContents[sf.Path] = raw
		dirtyBlobs = append(dirtyBlobs, buildFileBlob(newGen, sf, raw))
	}
	if len(skippedDirty) > 0 {
		scope.Files = filterSkippedScopedFiles(scope.Files, skippedDirty)
		addedFiles = filterSkippedStrings(addedFiles, skippedDirty)
		modifiedFiles = filterSkippedStrings(modifiedFiles, skippedDirty)
	}

	fastByLang, err := b.runExtractFast(ctx, activeDirty, dirtyContents)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	semUnits, _, err := b.runSemanticAndDeps(ctx, scope, activeDirtyPaths)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	linkerEdges, err := b.runCrossLangLinkers(ctx, newGen, semUnits, fastByLang, cleanSlice)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	allBlobs := make([]model.FileBlob, 0, len(cleanBlobs)+len(dirtyBlobs))
	allBlobs = append(allBlobs, cleanBlobs...)
	allBlobs = append(allBlobs, dirtyBlobs...)

	assembled, err := assembleGenerationGraph(newGen, allBlobs, newDepsMap, fastByLang, semUnits, linkerEdges, cleanSlice)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	if err := b.persistAndPublish(newGen, assembled); err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	rep := BuildReport{
		ViewGen:        newGen,
		ParentGen:      parentGen,
		Incremental:    true,
		FilesTotal:     len(scope.Files),
		FilesRebuilt:   len(activeDirty),
		Symbols:        len(assembled.symbols),
		Edges:          len(assembled.edges),
		StmtFacts:      len(assembled.stmtFacts),
		ReachEntries:   len(assembled.reach),
		CrossLangEdges: assembled.crossLangEdges,
		Warnings:       warnings,
		Duration:       time.Since(start),
	}
	delta := spi.GraphDelta{
		ViewGen:       newGen,
		ParentGen:     parentGen,
		AddedFiles:    addedFiles,
		ModifiedFiles: modifiedFiles,
		DeletedFiles:  deletedFiles,
		IsCold:        false,
	}
	populateSymbolDelta(&delta, prevSyms, assembled.symbols, dirtyFiles)
	return rep, delta, nil
}

func (b *Builder) buildColdWithScope(ctx context.Context, scope spi.BuildScope, parentGen int64, cachedContents map[string][]byte, priorWarnings []string) (BuildReport, spi.GraphDelta, error) {
	start := time.Now()
	newGen, err := b.store.BeginViewGen(parentGen, "", false)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, fmt.Errorf("graph: begin view_gen: %w", err)
	}
	if err := b.upsertBuildConfig(scope); err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	fileContents, fileBlobs, activeScope, loadWarnings, err := loadScopeFileBlobsBounded(newGen, scope, cachedContents, b.maxSourceFileBytes())
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	warnings := make([]string, 0, len(priorWarnings)+len(loadWarnings))
	warnings = append(warnings, priorWarnings...)
	warnings = append(warnings, loadWarnings...)

	fastByLang, err := b.runExtractFast(ctx, activeScope.Files, fileContents)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	semUnits, depsMap, err := b.runSemanticAndDeps(ctx, activeScope, nil)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	linkerEdges, err := b.runCrossLangLinkers(ctx, newGen, semUnits, fastByLang, nil)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	assembled, err := assembleGenerationGraph(newGen, fileBlobs, depsMap, fastByLang, semUnits, linkerEdges, nil)
	if err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}
	if err := b.persistAndPublish(newGen, assembled); err != nil {
		return BuildReport{}, spi.GraphDelta{}, err
	}

	addedFiles := make([]string, 0, len(activeScope.Files))
	for _, sf := range activeScope.Files {
		addedFiles = append(addedFiles, sf.Path)
	}
	sort.Strings(addedFiles)

	addedSyms := make([]model.Symbol, 0, len(assembled.symbols))
	for _, s := range assembled.symbols {
		if s.Layer != model.LayerOutside {
			addedSyms = append(addedSyms, s)
		}
	}

	rep := BuildReport{
		ViewGen:        newGen,
		ParentGen:      parentGen,
		Incremental:    false,
		FilesTotal:     len(activeScope.Files),
		FilesRebuilt:   len(activeScope.Files),
		Symbols:        len(assembled.symbols),
		Edges:          len(assembled.edges),
		StmtFacts:      len(assembled.stmtFacts),
		ReachEntries:   len(assembled.reach),
		CrossLangEdges: assembled.crossLangEdges,
		Warnings:       warnings,
		Duration:       time.Since(start),
	}
	delta := spi.GraphDelta{
		ViewGen:      newGen,
		ParentGen:    parentGen,
		AddedFiles:   addedFiles,
		AddedSymbols: addedSyms,
		IsCold:       true,
	}
	return rep, delta, nil
}

func (b *Builder) resolveScope(ctx context.Context, root string, scopeOverride ...spi.BuildScope) (spi.BuildScope, error) {
	var scope spi.BuildScope
	if len(scopeOverride) > 0 {
		scope = scopeOverride[0]
		if scope.Root == "" && root != "" {
			scope.Root = root
		}
	} else {
		absRoot := root
		if absRoot != "" {
			if abs, err := filepath.Abs(absRoot); err == nil {
				absRoot = abs
			}
		}
		if ext, ok := b.registry.DetectScopeExtractor(absRoot); ok {
			extracted, err := ext.Extract(ctx, absRoot, spi.ScopeOptions{})
			if err != nil {
				return spi.BuildScope{}, fmt.Errorf("graph: extract scope (%s): %w", ext.BuildSystem(), err)
			}
			scope = extracted
			if scope.Root == "" {
				scope.Root = absRoot
			}
		} else {
			walked, err := b.walkBuildScope(absRoot)
			if err != nil {
				return spi.BuildScope{}, err
			}
			scope = walked
		}
	}

	for _, pol := range b.policies {
		if pol != nil {
			scope = pol.Filter(scope)
		}
	}

	for i := range scope.Files {
		if scope.Files[i].Language == "" {
			if fe, ok := b.registry.FrontendForPath(scope.Files[i].Path); ok {
				scope.Files[i].Language = fe.Language()
			}
		}
		if scope.Files[i].Layer == "" {
			scope.Files[i].Layer = classifyFileLayer(scope.Files[i].Path)
		}
	}
	return scope, nil
}

func (b *Builder) walkBuildScope(absRoot string) (spi.BuildScope, error) {
	if strings.TrimSpace(absRoot) == "" {
		return spi.BuildScope{}, errors.New("graph: root path is required when no scopeOverride is provided")
	}
	var files []spi.ScopedFile
	err := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		if d.IsDir() {
			if p != absRoot && shouldSkipWalkDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		relFS, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relFS)
		fe, ok := b.registry.FrontendForPath(rel)
		if !ok {
			return nil
		}
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  p,
			Language: fe.Language(),
			Layer:    classifyFileLayer(rel),
		})
		return nil
	})
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("graph: walk scope %s: %w", absRoot, err)
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return spi.BuildScope{
		Root:         absRoot,
		BuildSystem:  "auto",
		ConfigID:     "default",
		TargetTriple: runtime.GOOS + "/" + runtime.GOARCH,
		Files:        files,
	}, nil
}

func (b *Builder) upsertBuildConfig(scope spi.BuildScope) error {
	cfgID := scope.ConfigID
	if cfgID == "" {
		cfgID = "default"
	}
	bs := scope.BuildSystem
	if bs == "" {
		bs = "unknown"
	}
	return b.store.InsertBuildConfig(model.BuildConfig{
		ConfigBit:     0,
		ConfigID:      cfgID,
		BuildSystem:   bs,
		TargetTriple:  scope.TargetTriple,
		ToolchainHash: scope.ToolchainHash,
		ScopeDigest:   scope.ScopeDigest,
	})
}

func (b *Builder) runExtractFast(ctx context.Context, files []spi.ScopedFile, contents map[string][]byte) (map[string][]spi.FastUnit, error) {
	out := make(map[string][]spi.FastUnit)
	for _, sf := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fe, ok := b.registry.Frontend(sf.Language)
		if !ok {
			fe, ok = b.registry.FrontendForPath(sf.Path)
			if !ok {
				continue
			}
		}
		unit, err := fe.ExtractFast(ctx, sf, contents[sf.Path])
		if err != nil {
			return nil, fmt.Errorf("graph: ExtractFast(%s): %w", sf.Path, err)
		}
		out[sf.Language] = append(out[sf.Language], unit)
	}
	return out, nil
}

func (b *Builder) runSemanticAndDeps(ctx context.Context, scope spi.BuildScope, changedFiles []string) ([]spi.SemanticUnit, map[string][]string, error) {
	byLang := groupFilesByLanguage(scope.Files)
	langs := make([]string, 0, len(byLang))
	for lang := range byLang {
		langs = append(langs, lang)
	}
	sort.Strings(langs)

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[cf] = true
		}
	}

	var units []spi.SemanticUnit
	depsMap := make(map[string][]string)
	for _, lang := range langs {
		fe, ok := b.registry.Frontend(lang)
		if !ok {
			continue
		}
		subScope := scope
		subScope.Files = byLang[lang]

		var langChanged []string
		if changedSet != nil {
			for _, sf := range subScope.Files {
				if changedSet[sf.Path] {
					langChanged = append(langChanged, sf.Path)
				}
			}
			if len(langChanged) == 0 {
				continue
			}
		}

		unit, err := fe.EnrichSemantic(ctx, subScope, langChanged)
		if err != nil {
			return nil, nil, fmt.Errorf("graph: EnrichSemantic(%s): %w", lang, err)
		}
		units = append(units, unit)

		if len(changedFiles) == 0 {
			dm, err := fe.Dependencies(ctx, subScope)
			if err != nil {
				return nil, nil, fmt.Errorf("graph: Dependencies(%s): %w", lang, err)
			}
			for k, v := range dm {
				depsMap[k] = v
			}
		}
	}
	return units, depsMap, nil
}

func (b *Builder) runCrossLangLinkers(
	ctx context.Context,
	viewGen int64,
	units []spi.SemanticUnit,
	fastByLang map[string][]spi.FastUnit,
	cleanSlice *cleanGraphSlice,
) ([]spi.EdgeSpec, error) {
	linkers := b.registry.Linkers()
	if len(linkers) == 0 {
		return nil, nil
	}

	allUnits := mergeUnitsWithCleanSymbols(units, cleanSlice)

	symIDByPK := make(map[int64]string)
	registerSym := func(s model.Symbol) {
		if s.SymbolID == "" {
			return
		}
		symIDByPK[identity.SymPK(s.SymbolID)] = s.SymbolID
		if viewGen != 0 {
			symIDByPK[identity.SymPKForGen(viewGen, s.SymbolID)] = s.SymbolID
		}
		if s.SymPK != 0 {
			if _, exists := symIDByPK[s.SymPK]; !exists {
				symIDByPK[s.SymPK] = s.SymbolID
			}
		}
	}
	for _, u := range allUnits {
		for _, s := range u.Symbols {
			registerSym(s)
		}
	}
	for _, fuList := range fastByLang {
		for _, fu := range fuList {
			for _, s := range fu.Symbols {
				registerSym(s)
			}
		}
	}
	if cleanSlice != nil {
		for _, s := range cleanSlice.symbols {
			registerSym(s)
		}
	}

	// Track clean-to-clean edges already preserved in cleanSlice.edges so
	// re-running cross-language linkers over merged units does not duplicate them.
	cleanEdgeProv := make(map[string]model.ProvenanceTier)
	if cleanSlice != nil {
		for _, ce := range cleanSlice.edges {
			k := edgeSpecKey(ce)
			prov := ce.Provenance
			if prov == 0 {
				prov = model.TierCompilerVerified
			}
			if prev, exists := cleanEdgeProv[k]; !exists || prov > prev {
				cleanEdgeProv[k] = prov
			}
		}
	}

	var out []spi.EdgeSpec
	outIdxByKey := make(map[string]int)
	for _, l := range linkers {
		edges, err := l.Link(ctx, allUnits)
		if err != nil {
			return nil, fmt.Errorf("graph: CrossLangLinker(%s): %w", l.Name(), err)
		}
		for _, e := range edges {
			srcID := symIDByPK[e.SrcPK]
			dstID := symIDByPK[e.DstPK]
			if srcID == "" || dstID == "" {
				continue
			}
			spec := spi.EdgeSpec{
				SrcSymbolID:  srcID,
				DstSymbolID:  dstID,
				KindID:       e.KindID,
				Line:         e.Line,
				Count:        e.Count,
				Provenance:   e.Provenance,
				DispatchKind: e.DispatchKind,
				ConfigMask:   e.ConfigMask,
				IsCrossLayer: e.IsCrossLayer,
			}
			k := edgeSpecKey(spec)
			prov := spec.Provenance
			if prov == 0 {
				prov = model.TierCompilerVerified
			}
			if cProv, inClean := cleanEdgeProv[k]; inClean && cProv >= prov {
				continue
			}
			if idx, dup := outIdxByKey[k]; dup {
				prevProv := out[idx].Provenance
				if prevProv == 0 {
					prevProv = model.TierCompilerVerified
				}
				if prov > prevProv {
					out[idx].Provenance = spec.Provenance
				}
				continue
			}
			outIdxByKey[k] = len(out)
			out = append(out, spec)
		}
	}
	return out, nil
}

// mergeUnitsWithCleanSymbols returns a non-mutating copy of units augmented
// with carried-forward symbols from cleanSlice so CrossLangLinker.Link sees
// both newly enriched dirty-side symbols and clean-side symbols without
// duplicating any SymbolID.
func mergeUnitsWithCleanSymbols(units []spi.SemanticUnit, cleanSlice *cleanGraphSlice) []spi.SemanticUnit {
	if cleanSlice == nil || len(cleanSlice.symbols) == 0 {
		return units
	}

	seenSymIDs := make(map[string]bool)
	unitIdxByLang := make(map[string]int, len(units))
	merged := make([]spi.SemanticUnit, len(units))
	for i, u := range units {
		cp := u
		if len(u.Symbols) > 0 {
			cp.Symbols = make([]model.Symbol, len(u.Symbols))
			copy(cp.Symbols, u.Symbols)
			for _, s := range cp.Symbols {
				if s.SymbolID != "" {
					seenSymIDs[s.SymbolID] = true
				}
			}
		}
		merged[i] = cp
		lang := strings.ToLower(u.Language)
		if lang != "" {
			if _, exists := unitIdxByLang[lang]; !exists {
				unitIdxByLang[lang] = i
			}
		}
	}

	var extraLangs []string
	extraByLang := make(map[string][]model.Symbol)
	for _, s := range cleanSlice.symbols {
		if s.SymbolID == "" || s.Layer == model.LayerOutside {
			continue
		}
		if seenSymIDs[s.SymbolID] {
			continue
		}
		seenSymIDs[s.SymbolID] = true
		lang := strings.ToLower(s.Language)
		if idx, exists := unitIdxByLang[lang]; exists {
			merged[idx].Symbols = append(merged[idx].Symbols, s)
			continue
		}
		if _, exists := extraByLang[lang]; !exists {
			extraLangs = append(extraLangs, lang)
		}
		extraByLang[lang] = append(extraByLang[lang], s)
	}

	sort.Strings(extraLangs)
	for _, lang := range extraLangs {
		merged = append(merged, spi.SemanticUnit{
			Language: lang,
			Symbols:  extraByLang[lang],
		})
	}
	return merged
}

func edgeSpecKey(e spi.EdgeSpec) string {
	return fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
}

func (b *Builder) computeDependenciesMap(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	byLang := groupFilesByLanguage(scope.Files)
	merged := make(map[string][]string, len(scope.Files))
	for lang, files := range byLang {
		fe, ok := b.registry.Frontend(lang)
		if !ok {
			continue
		}
		subScope := scope
		subScope.Files = files
		dmap, err := fe.Dependencies(ctx, subScope)
		if err != nil {
			return nil, fmt.Errorf("graph: Dependencies(%s): %w", lang, err)
		}
		for k, v := range dmap {
			merged[k] = v
		}
	}
	return merged, nil
}

func (b *Builder) computeDirtyClosure(
	parentGen int64,
	prevByPath map[string]model.FileBlob,
	prevPathByID map[int64]string,
	newDepsMap map[string][]string,
	scopeByPath map[string]spi.ScopedFile,
	modified, added, deleted []string,
) (map[string]bool, error) {
	dirty := make(map[string]bool, len(modified)+len(added)+len(deleted))
	for _, p := range modified {
		dirty[p] = true
	}
	for _, p := range added {
		dirty[p] = true
	}
	for _, p := range deleted {
		dirty[p] = true
	}

	newRevDeps := make(map[string][]string)
	for src, deps := range newDepsMap {
		for _, dep := range deps {
			newRevDeps[dep] = append(newRevDeps[dep], src)
		}
	}

	pkgFiles := make(map[string][]string)
	for p, sf := range scopeByPath {
		if sf.Package != "" {
			pkgFiles[sf.Package] = append(pkgFiles[sf.Package], p)
		}
	}

	queue := make([]string, 0, len(dirty)*2)
	for p := range dirty {
		queue = append(queue, p)
	}
	for _, p := range added {
		if sf, ok := scopeByPath[p]; ok && sf.Package != "" {
			for _, peer := range pkgFiles[sf.Package] {
				if !dirty[peer] {
					dirty[peer] = true
					queue = append(queue, peer)
				}
			}
		}
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if prevBlob, ok := prevByPath[cur]; ok {
			revDeps, err := b.store.GetReverseFileDeps(parentGen, prevBlob.FileID)
			if err != nil {
				return nil, fmt.Errorf("graph: reverse file_deps(%s): %w", cur, err)
			}
			for _, rd := range revDeps {
				if srcPath, exists := prevPathByID[rd.SrcFileID]; exists && !dirty[srcPath] {
					dirty[srcPath] = true
					queue = append(queue, srcPath)
				}
			}
		}
		for _, dependent := range newRevDeps[cur] {
			if !dirty[dependent] {
				dirty[dependent] = true
				queue = append(queue, dependent)
			}
		}
	}
	return dirty, nil
}

func (b *Builder) extractCleanSlice(
	newGen int64,
	prevBlobs []model.FileBlob,
	prevSyms []model.Symbol,
	prevEdges []model.Edge,
	prevPathByID map[int64]string,
	scopeByPath map[string]spi.ScopedFile,
	dirtyFiles map[string]bool,
) (*cleanGraphSlice, []model.FileBlob, error) {
	slice := &cleanGraphSlice{
		outsideByID: make(map[string]model.Symbol),
	}

	cleanPrevFileIDs := make(map[int64]string)
	var cleanBlobs []model.FileBlob
	for _, fb := range prevBlobs {
		if _, inScope := scopeByPath[fb.FilePath]; !inScope || dirtyFiles[fb.FilePath] {
			continue
		}
		cleanPrevFileIDs[fb.FileID] = fb.FilePath
		rekeyed := fb
		rekeyed.ViewGen = newGen
		rekeyed.FileID = identity.FileID(newGen, fb.FilePath)
		if len(rekeyed.LineOffsets) == 0 && len(rekeyed.Content) > 0 {
			rekeyed.LineOffsets = computeLineOffsets(rekeyed.Content)
		}
		cleanBlobs = append(cleanBlobs, rekeyed)
	}

	prevSymByPK := make(map[int64]model.Symbol, len(prevSyms))
	cleanSymPKs := make(map[int64]bool)
	outsideByOldPK := make(map[int64]model.Symbol)

	for _, sym := range prevSyms {
		prevSymByPK[sym.SymPK] = sym
		filePath := sym.FilePath
		if filePath == "" && sym.FileID != 0 {
			filePath = prevPathByID[sym.FileID]
		}
		if sym.FileID != 0 {
			if p, isClean := cleanPrevFileIDs[sym.FileID]; isClean {
				cleanSymPKs[sym.SymPK] = true
				carried := sym
				carried.FilePath = p
				carried.ViewGen = newGen
				carried.FileID = identity.FileID(newGen, p)
				carried.SymPK = 0
				slice.symbols = append(slice.symbols, carried)
			}
		} else if sym.Layer == model.LayerOutside {
			carried := sym
			carried.ViewGen = newGen
			carried.SymPK = 0
			outsideByOldPK[sym.SymPK] = carried
		} else if filePath != "" {
			if _, inScope := scopeByPath[filePath]; inScope && !dirtyFiles[filePath] {
				cleanSymPKs[sym.SymPK] = true
				carried := sym
				carried.FilePath = filePath
				carried.ViewGen = newGen
				carried.FileID = identity.FileID(newGen, filePath)
				carried.SymPK = 0
				slice.symbols = append(slice.symbols, carried)
			}
		}
	}

	for _, e := range prevEdges {
		srcClean := cleanSymPKs[e.SrcPK]
		dstClean := cleanSymPKs[e.DstPK]
		outSym, dstOutside := outsideByOldPK[e.DstPK]
		if !srcClean || (!dstClean && !dstOutside) {
			continue
		}
		srcSym := prevSymByPK[e.SrcPK]
		dstSym := prevSymByPK[e.DstPK]
		if srcSym.SymbolID == "" || dstSym.SymbolID == "" {
			continue
		}
		if dstOutside {
			slice.outsideByID[dstSym.SymbolID] = outSym
		}
		slice.edges = append(slice.edges, spi.EdgeSpec{
			SrcSymbolID:  srcSym.SymbolID,
			DstSymbolID:  dstSym.SymbolID,
			KindID:       e.KindID,
			Line:         e.Line,
			Count:        e.Count,
			Provenance:   e.Provenance,
			DispatchKind: e.DispatchKind,
			ConfigMask:   e.ConfigMask,
			IsCrossLayer: e.IsCrossLayer,
		})
	}

	for oldPK := range cleanSymPKs {
		ownerSym := prevSymByPK[oldPK]
		facts, err := b.store.GetStmtFacts(oldPK)
		if err != nil {
			return nil, nil, fmt.Errorf("graph: get clean stmt_facts(%d): %w", oldPK, err)
		}
		for _, f := range facts {
			targetID := ""
			if f.TargetPK != 0 {
				if ts, ok := prevSymByPK[f.TargetPK]; ok {
					if cleanSymPKs[f.TargetPK] {
						targetID = ts.SymbolID
					} else if osym, ok := outsideByOldPK[f.TargetPK]; ok {
						targetID = ts.SymbolID
						slice.outsideByID[targetID] = osym
					}
				}
			}
			slice.stmtFacts = append(slice.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID:  ownerSym.SymbolID,
				StmtOrd:        f.StmtOrd,
				ParentOrd:      f.ParentOrd,
				FactKind:       f.FactKind,
				StartLine:      f.StartLine,
				EndLine:        f.EndLine,
				TargetSymbolID: targetID,
				Flags:          f.Flags,
				MetaTag:        f.MetaTag,
			})
		}

		unres, err := b.store.GetUnresolvedRefs(ownerSym.ViewGen, oldPK)
		if err != nil {
			return nil, nil, fmt.Errorf("graph: get clean unresolved_refs(%d): %w", oldPK, err)
		}
		for _, u := range unres {
			slice.unresolved = append(slice.unresolved, spi.UnresolvedRefSpec{
				SrcSymbolID:   ownerSym.SymbolID,
				Line:          u.Line,
				WrittenTarget: u.WrittenTarget,
				Reason:        u.Reason,
			})
		}

		findings, err := b.store.GetSafetyFindings(ownerSym.ViewGen, oldPK)
		if err != nil {
			return nil, nil, fmt.Errorf("graph: get clean safety_findings(%d): %w", oldPK, err)
		}
		for _, sf := range findings {
			var ev struct {
				FilePath    string   `json:"file_path"`
				SymbolQName string   `json:"symbol_qname"`
				Evidence    string   `json:"evidence"`
				Witness     []string `json:"witness"`
			}
			_ = json.Unmarshal([]byte(sf.EvidenceJSON), &ev)
			slice.findings = append(slice.findings, spi.DiagnosticFinding{
				SymbolID:    ownerSym.SymbolID,
				SymbolQName: ev.SymbolQName,
				Category:    sf.Category,
				RuleID:      sf.RuleID,
				Severity:    sf.Severity,
				FilePath:    ev.FilePath,
				FileLine:    sf.FileLine,
				Evidence:    ev.Evidence,
				Witness:     ev.Witness,
				Provenance:  sf.Provenance,
			})
		}
	}

	return slice, cleanBlobs, nil
}

func (b *Builder) persistAndPublish(viewGen int64, g assembledGraph) error {
	if err := b.store.InsertFileBlobs(g.blobs); err != nil {
		return fmt.Errorf("graph: insert file_blobs: %w", err)
	}
	if err := b.store.InsertFileDeps(g.deps); err != nil {
		return fmt.Errorf("graph: insert file_deps: %w", err)
	}
	if err := b.store.InsertFileTrigrams(g.trigrams); err != nil {
		return fmt.Errorf("graph: insert file_trigrams: %w", err)
	}
	if err := b.store.InsertSymbols(g.symbols); err != nil {
		return fmt.Errorf("graph: insert symbols: %w", err)
	}
	if err := b.store.InsertEdges(g.edges); err != nil {
		return fmt.Errorf("graph: insert edges: %w", err)
	}
	if err := b.store.InsertStmtFacts(g.stmtFacts); err != nil {
		return fmt.Errorf("graph: insert stmt_facts: %w", err)
	}
	if err := b.store.InsertUnresolvedRefs(g.unresolved); err != nil {
		return fmt.Errorf("graph: insert unresolved_refs: %w", err)
	}
	if err := b.store.InsertReachEntries(g.reach); err != nil {
		return fmt.Errorf("graph: insert reach_index: %w", err)
	}
	if err := b.store.InsertSafetyFindings(g.findings); err != nil {
		return fmt.Errorf("graph: insert safety_findings: %w", err)
	}
	if err := b.store.RebuildSymbolFTS(viewGen); err != nil {
		return fmt.Errorf("graph: rebuild symbol_fts: %w", err)
	}
	if err := b.store.PublishViewGen(viewGen); err != nil {
		return fmt.Errorf("graph: publish view_gen %d: %w", viewGen, err)
	}
	return nil
}

type cleanGraphSlice struct {
	symbols     []model.Symbol
	outsideByID map[string]model.Symbol
	edges       []spi.EdgeSpec
	stmtFacts   []spi.StmtFactSpec
	unresolved  []spi.UnresolvedRefSpec
	findings    []spi.DiagnosticFinding
}

type assembledGraph struct {
	blobs          []model.FileBlob
	deps           []model.FileDep
	trigrams       []spi.FileTrigram
	symbols        []model.Symbol
	edges          []model.Edge
	stmtFacts      []model.StmtFact
	unresolved     []model.UnresolvedRef
	reach          []model.ReachEntry
	findings       []model.SafetyFinding
	crossLangEdges int
}

func assembleGenerationGraph(
	viewGen int64,
	blobs []model.FileBlob,
	depsMap map[string][]string,
	fastByLang map[string][]spi.FastUnit,
	semUnits []spi.SemanticUnit,
	linkerEdges []spi.EdgeSpec,
	cleanSlice *cleanGraphSlice,
) (assembledGraph, error) {
	fileIDByPath := make(map[string]int64, len(blobs))
	for i := range blobs {
		blobs[i].ViewGen = viewGen
		if blobs[i].FileID == 0 {
			blobs[i].FileID = identity.FileID(viewGen, blobs[i].FilePath)
		}
		fileIDByPath[blobs[i].FilePath] = blobs[i].FileID
	}

	var fileDeps []model.FileDep
	depSeen := make(map[string]bool)
	for srcPath, deps := range depsMap {
		srcID, okS := fileIDByPath[srcPath]
		if !okS {
			continue
		}
		for _, depPath := range deps {
			depID, okD := fileIDByPath[depPath]
			if !okD || srcID == depID {
				continue
			}
			key := fmt.Sprintf("%d|%d", srcID, depID)
			if depSeen[key] {
				continue
			}
			depSeen[key] = true
			fileDeps = append(fileDeps, model.FileDep{
				ViewGen:   viewGen,
				SrcFileID: srcID,
				DepFileID: depID,
				DepKind:   "import",
			})
		}
	}

	inScopeSyms := make(map[string]model.Symbol)
	outsideCandidates := make(map[string]model.Symbol)

	if cleanSlice != nil {
		for _, s := range cleanSlice.symbols {
			s.ViewGen = viewGen
			s.FileID = fileIDByPath[s.FilePath]
			inScopeSyms[s.SymbolID] = s
		}
		for id, osym := range cleanSlice.outsideByID {
			osym.ViewGen = viewGen
			outsideCandidates[id] = osym
		}
	}

	semFiles := make(map[string]bool)
	for _, su := range semUnits {
		for _, s := range su.Symbols {
			if s.FilePath != "" && s.Layer != model.LayerOutside {
				semFiles[s.FilePath] = true
			}
		}
	}

	var fallbackEdges []spi.EdgeSpec
	var fallbackFacts []spi.StmtFactSpec
	var fallbackUnres []spi.UnresolvedRefSpec
	for _, units := range fastByLang {
		for _, fu := range units {
			for _, s := range fu.Symbols {
				s.ViewGen = viewGen
				s.FileID = fileIDByPath[s.FilePath]
				if _, exists := inScopeSyms[s.SymbolID]; !exists {
					inScopeSyms[s.SymbolID] = s
				}
			}
			if !semFiles[fu.File.Path] {
				fallbackEdges = append(fallbackEdges, fu.Edges...)
				fallbackFacts = append(fallbackFacts, fu.StmtFacts...)
				fallbackUnres = append(fallbackUnres, fu.UnresolvedRefs...)
			}
		}
	}

	for _, su := range semUnits {
		for _, s := range su.Symbols {
			s.ViewGen = viewGen
			if s.Layer == model.LayerOutside {
				if _, exists := inScopeSyms[s.SymbolID]; !exists {
					outsideCandidates[s.SymbolID] = s
				}
				continue
			}
			s.FileID = fileIDByPath[s.FilePath]
			inScopeSyms[s.SymbolID] = s
		}
	}

	var allEdgeSpecs []spi.EdgeSpec
	if cleanSlice != nil {
		allEdgeSpecs = append(allEdgeSpecs, cleanSlice.edges...)
	}
	for _, su := range semUnits {
		allEdgeSpecs = append(allEdgeSpecs, su.Edges...)
	}
	allEdgeSpecs = append(allEdgeSpecs, fallbackEdges...)
	allEdgeSpecs = append(allEdgeSpecs, linkerEdges...)

	finalSyms := make(map[string]model.Symbol, len(inScopeSyms)+len(outsideCandidates))
	for id, s := range inScopeSyms {
		s.SymPK = identity.SymPKForGen(viewGen, id)
		finalSyms[id] = s
	}
	ensureSym := func(id string) (model.Symbol, bool) {
		if s, ok := finalSyms[id]; ok {
			return s, true
		}
		if osym, ok := outsideCandidates[id]; ok {
			osym.ViewGen = viewGen
			osym.SymPK = identity.SymPKForGen(viewGen, id)
			osym.FileID = 0
			finalSyms[id] = osym
			return osym, true
		}
		return model.Symbol{}, false
	}

	edgeMap := make(map[string]model.Edge, len(allEdgeSpecs))
	crossLangCount := 0
	for _, es := range allEdgeSpecs {
		srcSym, okS := ensureSym(es.SrcSymbolID)
		dstSym, okD := ensureSym(es.DstSymbolID)
		if !okS || !okD {
			continue
		}
		if srcSym.SymPK == dstSym.SymPK && (es.Line <= 0 || es.Line == srcSym.StartLine) {
			continue
		}
		cnt := es.Count
		if cnt <= 0 {
			cnt = 1
		}
		cfgMask := es.ConfigMask
		if cfgMask == 0 {
			cfgMask = 1
		}
		prov := es.Provenance
		if prov == 0 {
			prov = model.TierCompilerVerified
		}
		cross := es.IsCrossLayer || !isProdScope(srcSym.Layer) || !isProdScope(dstSym.Layer)
		key := fmt.Sprintf("%d|%d|%d|%d|%s", srcSym.SymPK, es.KindID, dstSym.SymPK, es.Line, es.DispatchKind)
		if prev, dup := edgeMap[key]; dup {
			if prov > prev.Provenance {
				prev.Provenance = prov
				edgeMap[key] = prev
			}
			continue
		}
		if srcSym.Language != "" && dstSym.Language != "" && srcSym.Language != dstSym.Language {
			crossLangCount++
		}
		edgeMap[key] = model.Edge{
			ViewGen:      viewGen,
			SrcPK:        srcSym.SymPK,
			DstPK:        dstSym.SymPK,
			KindID:       es.KindID,
			Line:         es.Line,
			Count:        cnt,
			Provenance:   prov,
			DispatchKind: es.DispatchKind,
			ConfigMask:   cfgMask,
			IsCrossLayer: cross,
		}
	}

	edges := make([]model.Edge, 0, len(edgeMap))
	inDeg := make(map[int64]int)
	outDeg := make(map[int64]int)
	for _, e := range edgeMap {
		edges = append(edges, e)
		outDeg[e.SrcPK]++
		inDeg[e.DstPK]++
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].SrcPK != edges[j].SrcPK {
			return edges[i].SrcPK < edges[j].SrcPK
		}
		if edges[i].KindID != edges[j].KindID {
			return edges[i].KindID < edges[j].KindID
		}
		if edges[i].DstPK != edges[j].DstPK {
			return edges[i].DstPK < edges[j].DstPK
		}
		if edges[i].Line != edges[j].Line {
			return edges[i].Line < edges[j].Line
		}
		return edges[i].DispatchKind < edges[j].DispatchKind
	})

	symbols := make([]model.Symbol, 0, len(finalSyms))
	for _, s := range finalSyms {
		s.InDegree = inDeg[s.SymPK]
		s.OutDegree = outDeg[s.SymPK]
		symbols = append(symbols, s)
	}
	sort.Slice(symbols, func(i, j int) bool {
		return symbols[i].SymbolID < symbols[j].SymbolID
	})

	hits := ComputeHITS(symbols, edges, 30)
	for i := range symbols {
		pk := symbols[i].SymPK
		symbols[i].Authority = hits.Authority[pk]
		symbols[i].Hub = hits.Hub[pk]
	}
	reachEntries := ComputeReachIndex(viewGen, symbols, edges, DefaultReachOptions())

	var allFactSpecs []spi.StmtFactSpec
	if cleanSlice != nil {
		allFactSpecs = append(allFactSpecs, cleanSlice.stmtFacts...)
	}
	for _, su := range semUnits {
		allFactSpecs = append(allFactSpecs, su.StmtFacts...)
	}
	allFactSpecs = append(allFactSpecs, fallbackFacts...)

	factSeen := make(map[string]bool, len(allFactSpecs))
	stmtFacts := make([]model.StmtFact, 0, len(allFactSpecs))
	for _, fs := range allFactSpecs {
		ownerSym, ok := finalSyms[fs.OwnerSymbolID]
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d|%d", ownerSym.SymPK, fs.StmtOrd)
		if factSeen[key] {
			continue
		}
		factSeen[key] = true
		var targetPK int64
		if fs.TargetSymbolID != "" {
			if ts, ok := ensureSym(fs.TargetSymbolID); ok {
				targetPK = ts.SymPK
			}
		}
		stmtFacts = append(stmtFacts, model.StmtFact{
			OwnerPK:   ownerSym.SymPK,
			StmtOrd:   fs.StmtOrd,
			ParentOrd: fs.ParentOrd,
			FactKind:  fs.FactKind,
			StartLine: fs.StartLine,
			EndLine:   fs.EndLine,
			TargetPK:  targetPK,
			Flags:     fs.Flags,
			MetaTag:   fs.MetaTag,
		})
	}

	var allUnresSpecs []spi.UnresolvedRefSpec
	if cleanSlice != nil {
		allUnresSpecs = append(allUnresSpecs, cleanSlice.unresolved...)
	}
	for _, su := range semUnits {
		allUnresSpecs = append(allUnresSpecs, su.UnresolvedRefs...)
	}
	allUnresSpecs = append(allUnresSpecs, fallbackUnres...)

	unresSeen := make(map[string]bool, len(allUnresSpecs))
	unresolved := make([]model.UnresolvedRef, 0, len(allUnresSpecs))
	for _, us := range allUnresSpecs {
		srcSym, ok := finalSyms[us.SrcSymbolID]
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d|%d|%s", srcSym.SymPK, us.Line, us.WrittenTarget)
		if unresSeen[key] {
			continue
		}
		unresSeen[key] = true
		unresolved = append(unresolved, model.UnresolvedRef{
			ViewGen:       viewGen,
			SrcPK:         srcSym.SymPK,
			Line:          us.Line,
			WrittenTarget: us.WrittenTarget,
			Reason:        us.Reason,
		})
	}

	var allFindings []spi.DiagnosticFinding
	if cleanSlice != nil {
		allFindings = append(allFindings, cleanSlice.findings...)
	}
	for _, su := range semUnits {
		allFindings = append(allFindings, su.Findings...)
	}
	findings := make([]model.SafetyFinding, 0, len(allFindings))
	findingSeen := make(map[string]bool, len(allFindings))
	for _, df := range allFindings {
		sym, ok := finalSyms[df.SymbolID]
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d|%s|%d|%s", sym.SymPK, df.RuleID, df.FileLine, df.Evidence)
		if findingSeen[key] {
			continue
		}
		findingSeen[key] = true
		evPayload, _ := json.Marshal(struct {
			FilePath    string   `json:"file_path"`
			SymbolQName string   `json:"symbol_qname"`
			Evidence    string   `json:"evidence"`
			Witness     []string `json:"witness,omitempty"`
		}{
			FilePath:    df.FilePath,
			SymbolQName: df.SymbolQName,
			Evidence:    df.Evidence,
			Witness:     df.Witness,
		})
		prov := df.Provenance
		if prov == 0 {
			prov = model.TierStaticFlow
		}
		findings = append(findings, model.SafetyFinding{
			ViewGen:      viewGen,
			SymPK:        sym.SymPK,
			Category:     df.Category,
			RuleID:       df.RuleID,
			Severity:     df.Severity,
			FileLine:     df.FileLine,
			EvidenceJSON: string(evPayload),
			Provenance:   prov,
		})
	}

	trigrams := buildFileTrigrams(viewGen, blobs)

	return assembledGraph{
		blobs:          blobs,
		deps:           fileDeps,
		trigrams:       trigrams,
		symbols:        symbols,
		edges:          edges,
		stmtFacts:      stmtFacts,
		unresolved:     unresolved,
		reach:          reachEntries,
		findings:       findings,
		crossLangEdges: crossLangCount,
	}, nil
}

func populateSymbolDelta(delta *spi.GraphDelta, prevSyms, newSyms []model.Symbol, dirtyFiles map[string]bool) {
	prevByID := make(map[string]model.Symbol, len(prevSyms))
	for _, s := range prevSyms {
		if s.Layer == model.LayerOutside || s.SymbolID == "" {
			continue
		}
		prevByID[s.SymbolID] = s
	}

	newByID := make(map[string]model.Symbol, len(newSyms))
	for _, s := range newSyms {
		if s.Layer == model.LayerOutside || s.SymbolID == "" {
			continue
		}
		newByID[s.SymbolID] = s
		prev, existed := prevByID[s.SymbolID]
		if !existed {
			delta.AddedSymbols = append(delta.AddedSymbols, s)
			continue
		}
		if (dirtyFiles != nil && dirtyFiles[s.FilePath]) || symbolChanged(prev, s) {
			delta.UpdatedSymbols = append(delta.UpdatedSymbols, s)
		}
	}

	for id := range prevByID {
		if _, exists := newByID[id]; !exists {
			delta.DeletedSymbolIDs = append(delta.DeletedSymbolIDs, id)
		}
	}
	sort.Strings(delta.DeletedSymbolIDs)
}

func symbolChanged(a, b model.Symbol) bool {
	return a.Signature != b.Signature ||
		a.StartLine != b.StartLine ||
		a.EndLine != b.EndLine ||
		a.Kind != b.Kind ||
		a.FilePath != b.FilePath ||
		a.Layer != b.Layer
}

func loadScopeFileBlobsBounded(viewGen int64, scope spi.BuildScope, cached map[string][]byte, maxBytes int64) (map[string][]byte, []model.FileBlob, spi.BuildScope, []string, error) {
	contents := make(map[string][]byte, len(scope.Files))
	blobs := make([]model.FileBlob, 0, len(scope.Files))
	activeFiles := make([]spi.ScopedFile, 0, len(scope.Files))
	var warnings []string

	for _, sf := range scope.Files {
		var raw []byte
		if cached != nil {
			if c, ok := cached[sf.Path]; ok {
				if int64(len(c)) > maxBytes {
					err := fmt.Errorf("graph: cached %s size %d exceeds limit %d: %w", sf.Path, len(c), maxBytes, safefs.ErrFileTooLarge)
					warnings = append(warnings, formatSkipWarning(sf.Path, err))
					slog.Warn("graph: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
					continue
				}
				raw = c
			}
		}
		if raw == nil {
			var err error
			raw, err = readScopedFileBounded(scope.Root, sf, maxBytes)
			if err != nil {
				if isSkippedSourceError(err) {
					warnings = append(warnings, formatSkipWarning(sf.Path, err))
					slog.Warn("graph: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
					continue
				}
				return nil, nil, scope, warnings, err
			}
		}
		activeFiles = append(activeFiles, sf)
		contents[sf.Path] = raw
		blobs = append(blobs, buildFileBlob(viewGen, sf, raw))
	}
	scope.Files = activeFiles
	return contents, blobs, scope, warnings, nil
}

func isSkippedSourceError(err error) bool {
	return errors.Is(err, safefs.ErrFileTooLarge) ||
		errors.Is(err, safefs.ErrSymlinkOrNonRegular) ||
		errors.Is(err, safefs.ErrPathEscape)
}

func formatSkipWarning(relPath string, err error) string {
	return fmt.Sprintf("skipped %s: %v", relPath, err)
}

func filterSkippedScopedFiles(files []spi.ScopedFile, skipped map[string]bool) []spi.ScopedFile {
	out := make([]spi.ScopedFile, 0, len(files))
	for _, sf := range files {
		if !skipped[sf.Path] {
			out = append(out, sf)
		}
	}
	return out
}

func filterSkippedStrings(items []string, skipped map[string]bool) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !skipped[item] {
			out = append(out, item)
		}
	}
	return out
}

func buildFileBlob(viewGen int64, sf spi.ScopedFile, raw []byte) model.FileBlob {
	sha := sf.SHA256
	if sha == "" {
		sha = sha256HexBytes(raw)
	}
	layer := sf.Layer
	if layer == "" {
		layer = model.LayerProduction
	}
	offsets := computeLineOffsets(raw)
	return model.FileBlob{
		FileID:      identity.FileID(viewGen, sf.Path),
		ViewGen:     viewGen,
		FilePath:    sf.Path,
		Language:    sf.Language,
		Layer:       layer,
		SHA256:      sha,
		ByteLen:     len(raw),
		LineCount:   len(offsets),
		Content:     raw,
		LineOffsets: offsets,
	}
}

func readScopedFileBounded(root string, sf spi.ScopedFile, maxBytes int64) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		raw, err := safefs.ReadRegularFileUnderRoot(root, target, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("graph: read %s: %w", target, err)
		}
		return raw, nil
	}
	raw, err := safefs.ReadRegularFileBounded(target, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("graph: read %s: %w", target, err)
	}
	return raw, nil
}

func groupFilesByLanguage(files []spi.ScopedFile) map[string][]spi.ScopedFile {
	out := make(map[string][]spi.ScopedFile)
	for _, sf := range files {
		lang := strings.ToLower(sf.Language)
		out[lang] = append(out[lang], sf)
	}
	return out
}

func computeLineOffsets(content []byte) []uint32 {
	if len(content) == 0 {
		return nil
	}
	offsets := make([]uint32, 1, 1+bytes.Count(content, []byte{'\n'}))
	offsets[0] = 0
	for i, ch := range content {
		if ch == '\n' && i+1 < len(content) {
			if int64(i+1) > math.MaxUint32 {
				break
			}
			offsets = append(offsets, uint32(i+1))
		}
	}
	return offsets
}

func buildFileTrigrams(viewGen int64, blobs []model.FileBlob) []spi.FileTrigram {
	byLayer := make(map[int][]model.FileBlob)
	for _, fb := range blobs {
		li := fb.Layer.Int()
		if li < 0 || li > 2 {
			continue
		}
		byLayer[li] = append(byLayer[li], fb)
	}

	var rows []spi.FileTrigram
	for layerInt, list := range byLayer {
		sort.Slice(list, func(i, j int) bool { return list[i].FileID < list[j].FileID })
		postings := make(map[trigram.Trigram][]uint32)
		for idx, fb := range list {
			docID := uint32(idx)
			extractLowerASCIITrigrams(docID, fb.Content, postings)
		}
		for tri, ids := range postings {
			rows = append(rows, spi.FileTrigram{
				ViewGen:        viewGen,
				Layer:          layerInt,
				Trigram:        [3]byte{byte(tri >> 16), byte(tri >> 8), byte(tri)},
				PostingRoaring: trigram.EncodePostings(ids),
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Layer != rows[j].Layer {
			return rows[i].Layer < rows[j].Layer
		}
		return bytes.Compare(rows[i].Trigram[:], rows[j].Trigram[:]) < 0
	})
	return rows
}

func extractLowerASCIITrigrams(docID uint32, content []byte, postings map[trigram.Trigram][]uint32) {
	if len(content) < 3 {
		return
	}
	for i := 0; i <= len(content)-3; i++ {
		b0, b1, b2 := lowerASCIIByte(content[i]), lowerASCIIByte(content[i+1]), lowerASCIIByte(content[i+2])
		if isASCIIWhitespace(b0) && isASCIIWhitespace(b1) && isASCIIWhitespace(b2) {
			continue
		}
		tri := trigram.MakeTrigram(b0, b1, b2)
		list := postings[tri]
		if n := len(list); n > 0 && list[n-1] == docID {
			continue
		}
		postings[tri] = append(list, docID)
	}
}

func lowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func shouldSkipWalkDir(name string) bool {
	switch name {
	case ".git", ".hg", ".svn", "node_modules", "vendor", "target", "dist", "build", ".cks", ".idea", ".vscode":
		return true
	default:
		return strings.HasPrefix(name, ".")
	}
}

func classifyFileLayer(relPath string) model.Layer {
	norm := strings.ToLower(filepath.ToSlash(relPath))
	base := filepath.Base(norm)
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasPrefix(base, "test_") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		strings.Contains(norm, "/test/") ||
		strings.Contains(norm, "/tests/") ||
		strings.Contains(norm, "/__tests__/") ||
		strings.HasPrefix(norm, "test/") ||
		strings.HasPrefix(norm, "tests/") {
		return model.LayerTest
	}
	return model.LayerProduction
}
