// Package merge implements the Hexagonal Build Orchestrator, coordinating
// BuildScope extraction, Tier-A ExtractFast, Tier-B EnrichSemantic,
// CrossLangLinkers, provenance-weighted HITS, ReachIndex, file_trigrams,
// FTS5, and dependency-tracked incremental shadow-generation rebuilds.
//
// This package depends ONLY on pkg/model, pkg/identity, pkg/spi, pkg/graph,
// pkg/security/safefs, pkg/store/sqlite, pkg/trigram, and Go stdlib. It MUST NEVER
// import any language-specific frontend or scope package.
package merge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

const defaultChurnThreshold = 0.40

// Option configures an Orchestrator.
type Option func(*Orchestrator)

// WithChurnThreshold sets the file-churn fraction above which BuildIncremental
// falls back to a full BuildCold (default 0.40).
func WithChurnThreshold(ratio float64) Option {
	return func(o *Orchestrator) {
		if ratio > 0 && ratio <= 1.0 {
			o.churnThreshold = ratio
		}
	}
}

// WithCommitSHA sets the commit SHA recorded in view_generations.
func WithCommitSHA(sha string) Option {
	return func(o *Orchestrator) {
		o.commitSHA = sha
	}
}

// WithAsyncHeavyPass registers an optional asynchronous background hook invoked
// after an incremental generation is atomically published.
func WithAsyncHeavyPass(fn func(ctx context.Context, viewGen int64, scope spi.BuildScope)) Option {
	return func(o *Orchestrator) {
		o.asyncHeavyPass = fn
	}
}

// BuildReport summarizes the execution route, affected files, row counts, and
// phase latencies of BuildCold or BuildIncremental.
type BuildReport struct {
	ViewGen          int64
	ParentGen        int64
	Route            string // "cold" | "clean" | "incremental" | "cold_fallback"
	ChangedFiles     []string
	DeletedFiles     []string
	DirtyClosure     []string
	FilesTotal       int
	FilesProcessed   int
	SymbolsWritten   int
	EdgesWritten     int
	StmtFactsWritten int
	FindingsWritten  int
	Warnings         []string
	Duration         time.Duration
	PhaseTimings     map[string]time.Duration
}

// Orchestrator drives cold and dependency-tracked incremental graph builds
// over SQLite v2 using only the Hexagonal Core SPI.
type Orchestrator struct {
	store          *sqlite.Store
	registry       *spi.Registry
	churnThreshold float64
	commitSHA      string
	asyncHeavyPass func(ctx context.Context, viewGen int64, scope spi.BuildScope)

	asyncWG sync.WaitGroup
}

// NewOrchestrator constructs a Build Orchestrator bound to store and registry.
func NewOrchestrator(store *sqlite.Store, registry *spi.Registry, opts ...Option) *Orchestrator {
	o := &Orchestrator{
		store:          store,
		registry:       registry,
		churnThreshold: defaultChurnThreshold,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	return o
}

// WaitAsync waits for any in-flight AsyncHeavyPass background goroutines.
func (o *Orchestrator) WaitAsync() {
	o.asyncWG.Wait()
}

// BuildCold executes a full cold build into a new shadow view_gen and
// atomically publishes it upon completion. If any phase fails, the previous
// active generation remains untouched.
func (o *Orchestrator) BuildCold(ctx context.Context, scope spi.BuildScope) (BuildReport, error) {
	return o.buildColdInternal(ctx, scope, 0, "cold")
}

func (o *Orchestrator) buildColdInternal(ctx context.Context, scope spi.BuildScope, parentGen int64, route string) (BuildReport, error) {
	start := time.Now()
	report := BuildReport{
		ParentGen:    parentGen,
		Route:        route,
		FilesTotal:   len(scope.Files),
		PhaseTimings: make(map[string]time.Duration),
	}
	if o.store == nil || o.registry == nil {
		return report, fmt.Errorf("merge: store and registry must be non-nil")
	}

	newGen, err := o.store.BeginViewGen(parentGen, o.commitSHA, false)
	if err != nil {
		return report, fmt.Errorf("merge: begin view_gen: %w", err)
	}
	report.ViewGen = newGen

	committed := false
	defer func() {
		if !committed {
			_ = o.cleanupShadowGen(newGen)
		}
	}()

	if err := o.upsertBuildConfig(scope); err != nil {
		return report, err
	}

	tDrop := time.Now()
	if err := o.store.DropBulkIndexes(); err != nil {
		return report, fmt.Errorf("merge: drop bulk indexes: %w", err)
	}
	report.PhaseTimings["drop_indexes"] = time.Since(tDrop)

	// 1. Read file contents and run Tier-A ExtractFast per file.
	tFast := time.Now()
	fileContents, fileBlobs, activeScope, loadWarnings, err := loadScopeFileBlobsBounded(newGen, scope, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return report, err
	}
	scope = activeScope
	report.FilesTotal = len(scope.Files)
	report.Warnings = append(report.Warnings, loadWarnings...)
	fastByLang, err := o.runExtractFast(ctx, scope.Files, fileContents)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["extract_fast"] = time.Since(tFast)
	report.FilesProcessed = len(scope.Files)

	// 2. Run Tier-B EnrichSemantic and Dependencies per language.
	tSem := time.Now()
	semUnits, depsMap, err := o.runSemanticAndDeps(ctx, scope, nil)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["enrich_semantic"] = time.Since(tSem)

	// 3. Run CrossLangLinkers across enriched semantic units.
	tLink := time.Now()
	linkerEdges, err := o.runCrossLangLinkers(ctx, semUnits)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["cross_lang_link"] = time.Since(tLink)

	// 4. Assemble merged generation graph, HITS, ReachIndex, and file_trigrams.
	tMerge := time.Now()
	assembled, err := assembleGenerationGraph(
		newGen,
		fileBlobs,
		depsMap,
		fastByLang,
		semUnits,
		linkerEdges,
		nil,
	)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["assemble_score"] = time.Since(tMerge)

	// 5. Persist generation tables and rebuild indexes + FTS5.
	tWrite := time.Now()
	if err := o.persistGeneration(newGen, assembled); err != nil {
		return report, err
	}
	report.PhaseTimings["persist"] = time.Since(tWrite)

	tIdx := time.Now()
	if err := o.store.RebuildSymbolFTS(newGen); err != nil {
		return report, fmt.Errorf("merge: rebuild symbol_fts: %w", err)
	}
	if err := o.store.RebuildBulkIndexes(); err != nil {
		return report, fmt.Errorf("merge: rebuild bulk indexes: %w", err)
	}
	if err := o.store.Analyze(); err != nil {
		return report, fmt.Errorf("merge: analyze: %w", err)
	}
	report.PhaseTimings["rebuild_indexes"] = time.Since(tIdx)

	if err := o.store.PublishViewGen(newGen); err != nil {
		return report, fmt.Errorf("merge: publish view_gen %d: %w", newGen, err)
	}
	committed = true

	report.SymbolsWritten = len(assembled.symbols)
	report.EdgesWritten = len(assembled.edges)
	report.StmtFactsWritten = len(assembled.stmtFacts)
	report.FindingsWritten = len(assembled.findings)
	report.Duration = time.Since(start)
	return report, nil
}

// BuildIncremental diffs scope against prevGen's file_blobs:
//   - 0 changes -> 0ms clean reuse of prevGen ("clean")
//   - config change or >40% file churn -> BuildCold fallback ("cold_fallback")
//   - 1..N changes <=40% churn -> reverse dependency closure via file_deps,
//     incremental ExtractFast + scoped EnrichSemantic into shadow newGen,
//     delta merge + HITS/Reach/Trigrams/FTS5 + atomic PublishViewGen ("incremental").
func (o *Orchestrator) BuildIncremental(ctx context.Context, scope spi.BuildScope, prevGen int64) (BuildReport, error) {
	start := time.Now()
	report := BuildReport{
		ParentGen:    prevGen,
		FilesTotal:   len(scope.Files),
		PhaseTimings: make(map[string]time.Duration),
	}
	if o.store == nil || o.registry == nil {
		return report, fmt.Errorf("merge: store and registry must be non-nil")
	}

	if prevGen <= 0 {
		active, err := o.store.ActiveViewGen()
		if err != nil {
			return report, fmt.Errorf("merge: lookup active view_gen: %w", err)
		}
		prevGen = active
	}
	if prevGen <= 0 {
		return o.buildColdInternal(ctx, scope, 0, "cold_fallback")
	}
	report.ParentGen = prevGen

	// Check whether build configuration / target / toolchain changed.
	if cfgChanged, err := o.buildConfigChanged(scope); err != nil {
		return report, err
	} else if cfgChanged {
		return o.buildColdInternal(ctx, scope, prevGen, "cold_fallback")
	}

	// 1. Diff scope.Files against prevGen file_blobs metadata.
	tDiff := time.Now()
	prevMeta, err := o.loadPrevFileBlobMeta(prevGen)
	if err != nil {
		return report, err
	}
	if len(prevMeta) == 0 {
		return o.buildColdInternal(ctx, scope, prevGen, "cold_fallback")
	}

	var warnings []string
	activeFiles := make([]spi.ScopedFile, 0, len(scope.Files))
	scopeByPath := make(map[string]spi.ScopedFile, len(scope.Files))
	var modified, added, deleted []string
	diskContents := make(map[string][]byte)

	for _, sf := range scope.Files {
		sha := sf.SHA256
		if sha == "" {
			raw, err := readScopedFile(scope.Root, sf)
			if err != nil {
				if isSkippedSourceError(err) {
					warnings = append(warnings, formatSkipWarning(sf.Path, err))
					slog.Warn("merge: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
					continue
				}
				return report, err
			}
			diskContents[sf.Path] = raw
			sha = sha256Hex(raw)
		}
		activeFiles = append(activeFiles, sf)
		scopeByPath[sf.Path] = sf
		prev, exists := prevMeta[sf.Path]
		if !exists {
			added = append(added, sf.Path)
			continue
		}
		if prev.SHA256 != sha || prev.Layer != sf.Layer || prev.Language != sf.Language {
			modified = append(modified, sf.Path)
		}
	}
	scope.Files = activeFiles
	report.FilesTotal = len(scope.Files)
	for path := range prevMeta {
		if _, exists := scopeByPath[path]; !exists {
			deleted = append(deleted, path)
		}
	}
	sort.Strings(modified)
	sort.Strings(added)
	sort.Strings(deleted)
	report.PhaseTimings["scope_diff"] = time.Since(tDiff)

	if len(modified) == 0 && len(added) == 0 && len(deleted) == 0 {
		report.ViewGen = prevGen
		report.Route = "clean"
		report.Warnings = warnings
		report.Duration = time.Since(start)
		return report, nil
	}

	changedAll := make([]string, 0, len(modified)+len(added))
	changedAll = append(changedAll, modified...)
	changedAll = append(changedAll, added...)
	sort.Strings(changedAll)
	report.ChangedFiles = changedAll
	report.DeletedFiles = deleted

	denom := len(prevMeta)
	if len(scope.Files) > denom {
		denom = len(scope.Files)
	}
	if denom == 0 {
		denom = 1
	}
	churn := float64(len(modified)+len(added)+len(deleted)) / float64(denom)
	if churn > o.churnThreshold {
		rep, err := o.buildColdInternal(ctx, scope, prevGen, "cold_fallback")
		rep.ChangedFiles = changedAll
		rep.DeletedFiles = deleted
		if len(warnings) > 0 {
			rep.Warnings = append(warnings, rep.Warnings...)
		}
		return rep, err
	}

	// 2. Compute exact reverse dependency closure via prevGen file_deps + newScope Dependencies().
	tClosure := time.Now()
	newDepsMap, err := o.computeDependenciesMap(ctx, scope)
	if err != nil {
		return report, err
	}
	dirtyFiles, err := o.computeDirtyClosure(prevGen, prevMeta, newDepsMap, scopeByPath, modified, added, deleted)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["dirty_closure"] = time.Since(tClosure)

	var dirtyInScope []spi.ScopedFile
	var dirtyPaths []string
	for _, sf := range scope.Files {
		if dirtyFiles[sf.Path] {
			dirtyInScope = append(dirtyInScope, sf)
			dirtyPaths = append(dirtyPaths, sf.Path)
		}
	}
	sort.Strings(dirtyPaths)
	report.DirtyClosure = dirtyPaths
	report.FilesProcessed = len(dirtyInScope)

	// 3. Begin shadow incremental view_gen.
	newGen, err := o.store.BeginViewGen(prevGen, o.commitSHA, true)
	if err != nil {
		return report, fmt.Errorf("merge: begin incremental view_gen: %w", err)
	}
	report.ViewGen = newGen
	report.Route = "incremental"

	committed := false
	defer func() {
		if !committed {
			_ = o.cleanupShadowGen(newGen)
		}
	}()

	if err := o.upsertBuildConfig(scope); err != nil {
		return report, err
	}

	// 4. Load clean blobs & graph slice from prevGen.
	tLoadPrev := time.Now()
	cleanPrevFileIDs := make(map[int64]string)
	for path, meta := range prevMeta {
		if _, inScope := scopeByPath[path]; inScope && !dirtyFiles[path] {
			cleanPrevFileIDs[meta.FileID] = path
		}
	}
	cleanSlice, cleanBlobs, err := o.loadCleanPrevSlice(prevGen, newGen, cleanPrevFileIDs)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["load_clean_prev"] = time.Since(tLoadPrev)

	// 5. Parse & enrich ONLY dirty files.
	tFast := time.Now()
	dirtyContents := make(map[string][]byte, len(dirtyInScope))
	dirtyBlobs := make([]model.FileBlob, 0, len(dirtyInScope))
	activeDirty := make([]spi.ScopedFile, 0, len(dirtyInScope))
	activeDirtyPaths := make([]string, 0, len(dirtyPaths))
	skippedDirty := make(map[string]bool)
	for _, sf := range dirtyInScope {
		raw, ok := diskContents[sf.Path]
		if !ok {
			raw, err = readScopedFile(scope.Root, sf)
			if err != nil {
				if isSkippedSourceError(err) {
					warnings = append(warnings, formatSkipWarning(sf.Path, err))
					slog.Warn("merge: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
					skippedDirty[sf.Path] = true
					continue
				}
				return report, err
			}
		}
		activeDirty = append(activeDirty, sf)
		activeDirtyPaths = append(activeDirtyPaths, sf.Path)
		dirtyContents[sf.Path] = raw
		dirtyBlobs = append(dirtyBlobs, buildFileBlob(newGen, sf, raw))
	}
	if len(skippedDirty) > 0 {
		scope.Files = filterSkippedScopedFiles(scope.Files, skippedDirty)
		report.FilesTotal = len(scope.Files)
		report.ChangedFiles = filterSkippedStrings(report.ChangedFiles, skippedDirty)
		report.DirtyClosure = activeDirtyPaths
	}
	report.FilesProcessed = len(activeDirty)
	report.Warnings = warnings
	fastByLang, err := o.runExtractFast(ctx, activeDirty, dirtyContents)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["extract_fast"] = time.Since(tFast)

	tSem := time.Now()
	semUnits, _, err := o.runSemanticAndDeps(ctx, scope, activeDirtyPaths)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["enrich_semantic"] = time.Since(tSem)

	tLink := time.Now()
	linkerEdges, err := o.runCrossLangLinkers(ctx, semUnits)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["cross_lang_link"] = time.Since(tLink)

	// 6. Merge clean prevGen slice + dirty units, recompute HITS/Reach/Trigrams.
	tMerge := time.Now()
	allBlobs := make([]model.FileBlob, 0, len(cleanBlobs)+len(dirtyBlobs))
	allBlobs = append(allBlobs, cleanBlobs...)
	allBlobs = append(allBlobs, dirtyBlobs...)

	assembled, err := assembleGenerationGraph(
		newGen,
		allBlobs,
		newDepsMap,
		fastByLang,
		semUnits,
		linkerEdges,
		cleanSlice,
	)
	if err != nil {
		return report, err
	}
	report.PhaseTimings["assemble_score"] = time.Since(tMerge)

	// 7. Write shadow generation, update FTS5, and atomically publish.
	tWrite := time.Now()
	if err := o.persistGeneration(newGen, assembled); err != nil {
		return report, err
	}
	if err := o.store.RebuildSymbolFTS(newGen); err != nil {
		return report, fmt.Errorf("merge: rebuild incremental symbol_fts: %w", err)
	}
	report.PhaseTimings["persist"] = time.Since(tWrite)

	if err := o.store.PublishViewGen(newGen); err != nil {
		return report, fmt.Errorf("merge: publish incremental view_gen %d: %w", newGen, err)
	}
	committed = true

	if o.asyncHeavyPass != nil {
		fn := o.asyncHeavyPass
		o.asyncWG.Add(1)
		go func() {
			defer o.asyncWG.Done()
			fn(ctx, newGen, scope)
		}()
	}

	report.SymbolsWritten = len(assembled.symbols)
	report.EdgesWritten = len(assembled.edges)
	report.StmtFactsWritten = len(assembled.stmtFacts)
	report.FindingsWritten = len(assembled.findings)
	report.Duration = time.Since(start)
	return report, nil
}

type prevFileMeta struct {
	FileID   int64
	FilePath string
	Language string
	Layer    model.Layer
	SHA256   string
}

type cleanGraphSlice struct {
	dirtyFiles  map[string]bool
	symbols     []model.Symbol
	outsideByID map[string]model.Symbol
	edges       []spi.EdgeSpec
	stmtFacts   []spi.StmtFactSpec
	unresolved  []spi.UnresolvedRefSpec
	findings    []spi.DiagnosticFinding
}

type assembledGraph struct {
	blobs      []model.FileBlob
	deps       []model.FileDep
	trigrams   []sqlite.FileTrigram
	symbols    []model.Symbol
	edges      []model.Edge
	stmtFacts  []model.StmtFact
	unresolved []model.UnresolvedRef
	reach      []model.ReachEntry
	findings   []model.SafetyFinding
}

func (o *Orchestrator) upsertBuildConfig(scope spi.BuildScope) error {
	cfgID := scope.ConfigID
	if cfgID == "" {
		cfgID = "default"
	}
	bs := scope.BuildSystem
	if bs == "" {
		bs = "unknown"
	}
	return o.store.InsertBuildConfig(model.BuildConfig{
		ConfigBit:     0,
		ConfigID:      cfgID,
		BuildSystem:   bs,
		TargetTriple:  scope.TargetTriple,
		ToolchainHash: scope.ToolchainHash,
		ScopeDigest:   scope.ScopeDigest,
	})
}

func (o *Orchestrator) buildConfigChanged(scope spi.BuildScope) (bool, error) {
	var cfgID, bs, triple, tcHash string
	err := o.store.DB().QueryRow(
		`SELECT config_id, build_system, target_triple, toolchain_hash FROM build_configs WHERE config_bit = 0`,
	).Scan(&cfgID, &bs, &triple, &tcHash)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("merge: query build_configs: %w", err)
	}
	wantID := scope.ConfigID
	if wantID == "" {
		wantID = "default"
	}
	wantBS := scope.BuildSystem
	if wantBS == "" {
		wantBS = "unknown"
	}
	if cfgID != wantID || bs != wantBS || triple != scope.TargetTriple || tcHash != scope.ToolchainHash {
		return true, nil
	}
	return false, nil
}

func (o *Orchestrator) loadPrevFileBlobMeta(viewGen int64) (map[string]prevFileMeta, error) {
	rows, err := o.store.DB().Query(
		`SELECT file_id, file_path, language, layer, sha256 FROM file_blobs WHERE view_gen = ?`,
		viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("merge: query prev file_blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]prevFileMeta)
	for rows.Next() {
		var m prevFileMeta
		var layer string
		if err := rows.Scan(&m.FileID, &m.FilePath, &m.Language, &layer, &m.SHA256); err != nil {
			return nil, fmt.Errorf("merge: scan prev file_blob meta: %w", err)
		}
		m.Layer = model.Layer(layer)
		out[m.FilePath] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("merge: iterate prev file_blob meta: %w", err)
	}
	return out, nil
}

func (o *Orchestrator) computeDependenciesMap(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	byLang := groupFilesByLanguage(scope.Files)
	merged := make(map[string][]string, len(scope.Files))
	for lang, files := range byLang {
		fe, ok := o.registry.Frontend(lang)
		if !ok {
			continue
		}
		subScope := scope
		subScope.Files = files
		dmap, err := fe.Dependencies(ctx, subScope)
		if err != nil {
			return nil, fmt.Errorf("merge: dependencies(%s): %w", lang, err)
		}
		for k, v := range dmap {
			merged[k] = v
		}
	}
	return merged, nil
}

func (o *Orchestrator) computeDirtyClosure(
	prevGen int64,
	prevMeta map[string]prevFileMeta,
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

	// Build reverse map from newDepsMap (dep -> []dependents).
	newRevDeps := make(map[string][]string)
	for src, deps := range newDepsMap {
		for _, dep := range deps {
			newRevDeps[dep] = append(newRevDeps[dep], src)
		}
	}

	// Also ensure any added file invalidates peers sharing its package in scope.
	pkgFiles := make(map[string][]string)
	for path, sf := range scopeByPath {
		if sf.Package != "" {
			pkgFiles[sf.Package] = append(pkgFiles[sf.Package], path)
		}
	}

	prevPathByID := make(map[int64]string, len(prevMeta))
	for path, m := range prevMeta {
		prevPathByID[m.FileID] = path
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
		// 1. Traverse prevGen file_deps reverse edges.
		if meta, ok := prevMeta[cur]; ok {
			revDeps, err := o.store.GetReverseFileDeps(prevGen, meta.FileID)
			if err != nil {
				return nil, fmt.Errorf("merge: get reverse file_deps for %s: %w", cur, err)
			}
			for _, rd := range revDeps {
				if srcPath, exists := prevPathByID[rd.SrcFileID]; exists && !dirty[srcPath] {
					dirty[srcPath] = true
					queue = append(queue, srcPath)
				}
			}
		}
		// 2. Traverse newScope reverse dependencies.
		for _, dependent := range newRevDeps[cur] {
			if !dirty[dependent] {
				dirty[dependent] = true
				queue = append(queue, dependent)
			}
		}
	}
	return dirty, nil
}

func (o *Orchestrator) loadCleanPrevSlice(prevGen, newGen int64, cleanPrevFileIDs map[int64]string) (*cleanGraphSlice, []model.FileBlob, error) {
	db := o.store.DB()
	slice := &cleanGraphSlice{
		dirtyFiles:  make(map[string]bool),
		outsideByID: make(map[string]model.Symbol),
	}

	// 1. Load clean file_blobs and re-key to newGen.
	blobRows, err := db.Query(
		`SELECT file_id, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		 FROM file_blobs WHERE view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load clean file_blobs: %w", err)
	}
	var cleanBlobs []model.FileBlob
	for blobRows.Next() {
		var prevFID int64
		var path, lang, layerStr, sha string
		var byteLen, lineCount int
		var compressed, offsetsBlob []byte
		if err := blobRows.Scan(&prevFID, &path, &lang, &layerStr, &sha, &byteLen, &lineCount, &compressed, &offsetsBlob); err != nil {
			_ = blobRows.Close()
			return nil, nil, fmt.Errorf("merge: scan clean file_blob: %w", err)
		}
		if _, isClean := cleanPrevFileIDs[prevFID]; !isClean {
			continue
		}
		raw, err := sqlite.DecompressBlob(compressed)
		if err != nil {
			_ = blobRows.Close()
			return nil, nil, fmt.Errorf("merge: decompress clean file_blob %s: %w", path, err)
		}
		cleanBlobs = append(cleanBlobs, model.FileBlob{
			FileID:      identity.FileID(newGen, path),
			ViewGen:     newGen,
			FilePath:    path,
			Language:    lang,
			Layer:       model.Layer(layerStr),
			SHA256:      sha,
			ByteLen:     byteLen,
			LineCount:   lineCount,
			Content:     raw,
			LineOffsets: sqlite.DecodeLineOffsets(offsetsBlob),
		})
	}
	if err := blobRows.Err(); err != nil {
		_ = blobRows.Close()
		return nil, nil, fmt.Errorf("merge: iterate clean file_blobs: %w", err)
	}
	_ = blobRows.Close()

	// 2. Load symbols for prevGen, separating clean in-scope symbols vs outside symbols.
	symRows, err := db.Query(
		`SELECT sym_pk, symbol_id, language, kind, lang_kind, sub_kind,
		        name, simple_name, qualified_name, COALESCE(file_id, 0),
		        start_line, end_line, start_byte, end_byte, layer, config_mask,
		        visibility, signature, doc_summary, search_tokens, provenance,
		        is_reachable, COALESCE(attrs_json, '')
		 FROM symbols WHERE view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load prev symbols: %w", err)
	}
	prevSymIDByPK := make(map[int64]string)
	cleanSymPKs := make(map[int64]bool)
	outsideSymPKs := make(map[int64]model.Symbol)

	for symRows.Next() {
		var sym model.Symbol
		var layerStr string
		var prov, reachable int
		if err := symRows.Scan(
			&sym.SymPK, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layerStr, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&reachable, &sym.AttrsJSON,
		); err != nil {
			_ = symRows.Close()
			return nil, nil, fmt.Errorf("merge: scan prev symbol: %w", err)
		}
		sym.Layer = model.Layer(layerStr)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reachable != 0
		prevSymIDByPK[sym.SymPK] = sym.SymbolID

		if sym.FileID != 0 {
			if path, isClean := cleanPrevFileIDs[sym.FileID]; isClean {
				cleanSymPKs[sym.SymPK] = true
				sym.FilePath = path
				sym.ViewGen = newGen
				sym.FileID = identity.FileID(newGen, path)
				sym.SymPK = 0 // reassigned during assembly
				slice.symbols = append(slice.symbols, sym)
			}
		} else if sym.Layer == model.LayerOutside {
			sym.ViewGen = newGen
			sym.SymPK = 0
			outsideSymPKs[sym.SymPK] = sym
			// Note: outsideSymPKs keyed by old PK before clearing SymPK:
		}
	}
	if err := symRows.Err(); err != nil {
		_ = symRows.Close()
		return nil, nil, fmt.Errorf("merge: iterate prev symbols: %w", err)
	}
	_ = symRows.Close()

	// Re-query outside PK map cleanly (since sym.SymPK was zeroed above).
	outsideByOldPK := make(map[int64]model.Symbol)
	{
		rows, err := db.Query(
			`SELECT sym_pk, symbol_id, language, kind, lang_kind, sub_kind,
			        name, simple_name, qualified_name, layer, config_mask,
			        visibility, signature, doc_summary, search_tokens, provenance,
			        is_reachable, COALESCE(attrs_json, '')
			 FROM symbols WHERE view_gen = ? AND layer = 'outside'`,
			prevGen,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("merge: load prev outside symbols: %w", err)
		}
		for rows.Next() {
			var oldPK int64
			var sym model.Symbol
			var layerStr string
			var prov, reachable int
			if err := rows.Scan(
				&oldPK, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
				&sym.Name, &sym.SimpleName, &sym.QualifiedName, &layerStr, &sym.ConfigMask,
				&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
				&reachable, &sym.AttrsJSON,
			); err != nil {
				_ = rows.Close()
				return nil, nil, fmt.Errorf("merge: scan prev outside symbol: %w", err)
			}
			sym.Layer = model.Layer(layerStr)
			sym.Provenance = model.ProvenanceTier(prov)
			sym.IsReachable = reachable != 0
			sym.ViewGen = newGen
			outsideByOldPK[oldPK] = sym
		}
		_ = rows.Close()
	}
	_ = outsideSymPKs

	// 3. Load clean edges (both endpoints in cleanSymPKs or outsideByOldPK).
	edgeRows, err := db.Query(
		`SELECT src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask
		 FROM edges WHERE view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load prev edges: %w", err)
	}
	for edgeRows.Next() {
		var srcPK, dstPK, cfgMask int64
		var kindID, line, count, prov int
		var dk string
		if err := edgeRows.Scan(&srcPK, &dstPK, &kindID, &line, &count, &prov, &dk, &cfgMask); err != nil {
			_ = edgeRows.Close()
			return nil, nil, fmt.Errorf("merge: scan prev edge: %w", err)
		}
		srcClean := cleanSymPKs[srcPK]
		dstClean := cleanSymPKs[dstPK]
		_, dstOutside := outsideByOldPK[dstPK]
		if !srcClean || (!dstClean && !dstOutside) {
			continue
		}
		srcID := prevSymIDByPK[srcPK]
		dstID := prevSymIDByPK[dstPK]
		if srcID == "" || dstID == "" {
			continue
		}
		if dstOutside {
			slice.outsideByID[dstID] = outsideByOldPK[dstPK]
		}
		slice.edges = append(slice.edges, spi.EdgeSpec{
			SrcSymbolID:  srcID,
			DstSymbolID:  dstID,
			KindID:       model.EdgeKindID(kindID),
			Line:         line,
			Count:        count,
			Provenance:   model.ProvenanceTier(prov),
			DispatchKind: dk,
			ConfigMask:   cfgMask,
		})
	}
	if err := edgeRows.Err(); err != nil {
		_ = edgeRows.Close()
		return nil, nil, fmt.Errorf("merge: iterate prev edges: %w", err)
	}
	_ = edgeRows.Close()

	// 4. Load clean stmt_facts.
	sfRows, err := db.Query(
		`SELECT sf.owner_pk, sf.stmt_ord, sf.parent_ord, sf.fact_kind, sf.start_line, sf.end_line, COALESCE(sf.target_pk, 0), sf.flags, sf.meta_tag
		 FROM stmt_facts sf JOIN symbols s ON s.sym_pk = sf.owner_pk
		 WHERE s.view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load prev stmt_facts: %w", err)
	}
	for sfRows.Next() {
		var ownerPK, targetPK, flags int64
		var stmtOrd, parentOrd, kind, startLine, endLine int
		var meta string
		if err := sfRows.Scan(&ownerPK, &stmtOrd, &parentOrd, &kind, &startLine, &endLine, &targetPK, &flags, &meta); err != nil {
			_ = sfRows.Close()
			return nil, nil, fmt.Errorf("merge: scan prev stmt_fact: %w", err)
		}
		if !cleanSymPKs[ownerPK] {
			continue
		}
		targetID := ""
		if targetPK != 0 {
			if tid, ok := prevSymIDByPK[targetPK]; ok {
				if cleanSymPKs[targetPK] {
					targetID = tid
				} else if osym, ok := outsideByOldPK[targetPK]; ok {
					targetID = tid
					slice.outsideByID[tid] = osym
				}
			}
		}
		slice.stmtFacts = append(slice.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID:  prevSymIDByPK[ownerPK],
			StmtOrd:        stmtOrd,
			ParentOrd:      parentOrd,
			FactKind:       model.FactKindID(kind),
			StartLine:      startLine,
			EndLine:        endLine,
			TargetSymbolID: targetID,
			Flags:          uint32(flags),
			MetaTag:        meta,
		})
	}
	_ = sfRows.Close()

	// 5. Load clean unresolved_refs.
	unresRows, err := db.Query(
		`SELECT src_pk, line, written_target, reason FROM unresolved_refs WHERE view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load prev unresolved_refs: %w", err)
	}
	for unresRows.Next() {
		var srcPK int64
		var line int
		var target, reason string
		if err := unresRows.Scan(&srcPK, &line, &target, &reason); err != nil {
			_ = unresRows.Close()
			return nil, nil, fmt.Errorf("merge: scan prev unresolved_ref: %w", err)
		}
		if !cleanSymPKs[srcPK] {
			continue
		}
		slice.unresolved = append(slice.unresolved, spi.UnresolvedRefSpec{
			SrcSymbolID:   prevSymIDByPK[srcPK],
			Line:          line,
			WrittenTarget: target,
			Reason:        reason,
		})
	}
	_ = unresRows.Close()

	// 6. Load clean safety_findings.
	findRows, err := db.Query(
		`SELECT sym_pk, category, rule_id, severity, file_line, evidence_json, provenance
		 FROM safety_findings WHERE view_gen = ?`,
		prevGen,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("merge: load prev safety_findings: %w", err)
	}
	for findRows.Next() {
		var symPK int64
		var cat, ruleID, sev, evJSON string
		var line, prov int
		if err := findRows.Scan(&symPK, &cat, &ruleID, &sev, &line, &evJSON, &prov); err != nil {
			_ = findRows.Close()
			return nil, nil, fmt.Errorf("merge: scan prev safety_finding: %w", err)
		}
		if !cleanSymPKs[symPK] {
			continue
		}
		var ev struct {
			FilePath    string   `json:"file_path"`
			SymbolQName string   `json:"symbol_qname"`
			Evidence    string   `json:"evidence"`
			Witness     []string `json:"witness"`
		}
		_ = json.Unmarshal([]byte(evJSON), &ev)
		slice.findings = append(slice.findings, spi.DiagnosticFinding{
			SymbolID:    prevSymIDByPK[symPK],
			SymbolQName: ev.SymbolQName,
			Category:    cat,
			RuleID:      ruleID,
			Severity:    sev,
			FilePath:    ev.FilePath,
			FileLine:    line,
			Evidence:    ev.Evidence,
			Witness:     ev.Witness,
			Provenance:  model.ProvenanceTier(prov),
		})
	}
	_ = findRows.Close()

	return slice, cleanBlobs, nil
}

func (o *Orchestrator) runExtractFast(ctx context.Context, files []spi.ScopedFile, contents map[string][]byte) (map[string][]spi.FastUnit, error) {
	out := make(map[string][]spi.FastUnit)
	for _, sf := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fe, ok := o.registry.Frontend(sf.Language)
		if !ok {
			fe, ok = o.registry.FrontendForPath(sf.Path)
			if !ok {
				continue
			}
		}
		unit, err := fe.ExtractFast(ctx, sf, contents[sf.Path])
		if err != nil {
			return nil, fmt.Errorf("merge: ExtractFast(%s): %w", sf.Path, err)
		}
		out[sf.Language] = append(out[sf.Language], unit)
	}
	return out, nil
}

func (o *Orchestrator) runSemanticAndDeps(ctx context.Context, scope spi.BuildScope, changedFiles []string) ([]spi.SemanticUnit, map[string][]string, error) {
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
		fe, ok := o.registry.Frontend(lang)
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
			return nil, nil, fmt.Errorf("merge: EnrichSemantic(%s): %w", lang, err)
		}
		units = append(units, unit)

		if len(changedFiles) == 0 {
			dm, err := fe.Dependencies(ctx, subScope)
			if err != nil {
				return nil, nil, fmt.Errorf("merge: Dependencies(%s): %w", lang, err)
			}
			for k, v := range dm {
				depsMap[k] = v
			}
		}
	}
	return units, depsMap, nil
}

func (o *Orchestrator) runCrossLangLinkers(ctx context.Context, units []spi.SemanticUnit) ([]spi.EdgeSpec, error) {
	linkers := o.registry.Linkers()
	if len(linkers) == 0 || len(units) == 0 {
		return nil, nil
	}
	// Map gen-0 SymPK back to SymbolID so CrossLangLinker's []model.Edge
	// can be remapped cleanly to any target view_gen.
	symIDByGen0PK := make(map[int64]string)
	for _, u := range units {
		for _, s := range u.Symbols {
			symIDByGen0PK[identity.SymPK(s.SymbolID)] = s.SymbolID
		}
	}
	var out []spi.EdgeSpec
	for _, l := range linkers {
		edges, err := l.Link(ctx, units)
		if err != nil {
			return nil, fmt.Errorf("merge: CrossLangLinker(%s): %w", l.Name(), err)
		}
		for _, e := range edges {
			srcID := symIDByGen0PK[e.SrcPK]
			dstID := symIDByGen0PK[e.DstPK]
			if srcID == "" || dstID == "" {
				continue
			}
			out = append(out, spi.EdgeSpec{
				SrcSymbolID:  srcID,
				DstSymbolID:  dstID,
				KindID:       e.KindID,
				Line:         e.Line,
				Count:        e.Count,
				Provenance:   e.Provenance,
				DispatchKind: e.DispatchKind,
				ConfigMask:   e.ConfigMask,
				IsCrossLayer: e.IsCrossLayer,
			})
		}
	}
	return out, nil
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

	// Build file_deps rows.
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

	// 1. Clean symbols from prevGen (in-scope take precedence over outside).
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

	// 2. FastUnit symbols (structural baseline for newly parsed/dirty files).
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

	// 3. SemanticUnit symbols override FastUnit symbols with compiler-verified metadata.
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

	// Collect all EdgeSpecs.
	var allEdgeSpecs []spi.EdgeSpec
	if cleanSlice != nil {
		allEdgeSpecs = append(allEdgeSpecs, cleanSlice.edges...)
	}
	for _, su := range semUnits {
		allEdgeSpecs = append(allEdgeSpecs, su.Edges...)
	}
	allEdgeSpecs = append(allEdgeSpecs, fallbackEdges...)
	allEdgeSpecs = append(allEdgeSpecs, linkerEdges...)

	// Ensure referenced outside symbols are promoted into final symbol table.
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

	// Resolve & deduplicate edges.
	edgeMap := make(map[string]model.Edge, len(allEdgeSpecs))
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
		cross := !isProdScope(srcSym.Layer) || !isProdScope(dstSym.Layer)
		key := fmt.Sprintf("%d|%d|%d|%d|%s", srcSym.SymPK, es.KindID, dstSym.SymPK, es.Line, es.DispatchKind)
		if prev, dup := edgeMap[key]; dup {
			if prov > prev.Provenance {
				prev.Provenance = prov
				edgeMap[key] = prev
			}
			continue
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

	// Materialize symbols slice, compute HITS & ReachIndex.
	symbols := make([]model.Symbol, 0, len(finalSyms))
	for _, s := range finalSyms {
		s.InDegree = inDeg[s.SymPK]
		s.OutDegree = outDeg[s.SymPK]
		symbols = append(symbols, s)
	}
	sort.Slice(symbols, func(i, j int) bool {
		return symbols[i].SymbolID < symbols[j].SymbolID
	})

	hits := graph.ComputeHITS(symbols, edges, 30)
	for i := range symbols {
		pk := symbols[i].SymPK
		symbols[i].Authority = hits.Authority[pk]
		symbols[i].Hub = hits.Hub[pk]
	}
	reachEntries := graph.ComputeReachIndex(viewGen, symbols, edges, graph.DefaultReachOptions())

	// Resolve StmtFacts.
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

	// Resolve UnresolvedRefs.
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

	// Resolve SafetyFindings.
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
		blobs:      blobs,
		deps:       fileDeps,
		trigrams:   trigrams,
		symbols:    symbols,
		edges:      edges,
		stmtFacts:  stmtFacts,
		unresolved: unresolved,
		reach:      reachEntries,
		findings:   findings,
	}, nil
}

func (o *Orchestrator) persistGeneration(viewGen int64, g assembledGraph) error {
	if err := o.store.InsertFileBlobs(g.blobs); err != nil {
		return fmt.Errorf("merge: insert file_blobs: %w", err)
	}
	if err := o.store.InsertFileDeps(g.deps); err != nil {
		return fmt.Errorf("merge: insert file_deps: %w", err)
	}
	if err := o.store.InsertFileTrigrams(g.trigrams); err != nil {
		return fmt.Errorf("merge: insert file_trigrams: %w", err)
	}
	if err := o.store.InsertSymbols(g.symbols); err != nil {
		return fmt.Errorf("merge: insert symbols: %w", err)
	}
	if err := o.store.InsertEdges(g.edges); err != nil {
		return fmt.Errorf("merge: insert edges: %w", err)
	}
	if err := o.store.InsertStmtFacts(g.stmtFacts); err != nil {
		return fmt.Errorf("merge: insert stmt_facts: %w", err)
	}
	if err := o.store.InsertUnresolvedRefs(g.unresolved); err != nil {
		return fmt.Errorf("merge: insert unresolved_refs: %w", err)
	}
	if err := o.store.InsertReachEntries(g.reach); err != nil {
		return fmt.Errorf("merge: insert reach_index: %w", err)
	}
	if err := o.store.InsertSafetyFindings(g.findings); err != nil {
		return fmt.Errorf("merge: insert safety_findings: %w", err)
	}
	_ = viewGen
	return nil
}

func (o *Orchestrator) cleanupShadowGen(viewGen int64) error {
	if viewGen <= 0 || o.store == nil || o.store.DB() == nil {
		return nil
	}
	db := o.store.DB()
	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM symbol_fts WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM safety_findings WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM reach_index WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM unresolved_refs WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM edges WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM symbols WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM file_trigrams WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM file_deps WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM file_blobs WHERE view_gen = ?`, []any{viewGen}},
		{`DELETE FROM view_generations WHERE view_gen = ? AND state = 'building'`, []any{viewGen}},
	}
	for _, st := range stmts {
		_, _ = db.Exec(st.sql, st.args...)
	}
	return nil
}

func loadScopeFileBlobsBounded(viewGen int64, scope spi.BuildScope, maxBytes int64) (map[string][]byte, []model.FileBlob, spi.BuildScope, []string, error) {
	contents := make(map[string][]byte, len(scope.Files))
	blobs := make([]model.FileBlob, 0, len(scope.Files))
	activeFiles := make([]spi.ScopedFile, 0, len(scope.Files))
	var warnings []string
	for _, sf := range scope.Files {
		raw, err := readScopedFileBounded(scope.Root, sf, maxBytes)
		if err != nil {
			if isSkippedSourceError(err) {
				warnings = append(warnings, formatSkipWarning(sf.Path, err))
				slog.Warn("merge: skipped unsafe or oversized source file", "path", sf.Path, "error", err)
				continue
			}
			return nil, nil, scope, warnings, err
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
		sha = sha256Hex(raw)
	}
	layer := sf.Layer
	if layer == "" {
		layer = model.LayerProduction
	}
	offsets := computeSafeLineOffsets(raw)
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

func computeSafeLineOffsets(content []byte) []uint32 {
	if len(content) == 0 {
		return nil
	}
	if int64(len(content)) <= math.MaxUint32 {
		return sqlite.ComputeLineOffsets(content)
	}
	offsets := []uint32{0}
	for i, b := range content {
		if b == '\n' && i+1 < len(content) {
			if int64(i+1) > math.MaxUint32 {
				break
			}
			offsets = append(offsets, uint32(i+1))
		}
	}
	return offsets
}

func readScopedFile(root string, sf spi.ScopedFile) ([]byte, error) {
	return readScopedFileBounded(root, sf, safefs.DefaultMaxSourceFileBytes)
}

func readScopedFileBounded(root string, sf spi.ScopedFile, maxBytes int64) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		raw, err := safefs.ReadRegularFileUnderRoot(root, target, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("merge: read %s: %w", target, err)
		}
		return raw, nil
	}
	raw, err := safefs.ReadRegularFileBounded(target, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("merge: read %s: %w", target, err)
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

func buildFileTrigrams(viewGen int64, blobs []model.FileBlob) []sqlite.FileTrigram {
	byLayer := make(map[int][]model.FileBlob)
	for _, b := range blobs {
		li := b.Layer.Int()
		if li < 0 || li > 2 {
			continue
		}
		byLayer[li] = append(byLayer[li], b)
	}
	var rows []sqlite.FileTrigram
	for layerInt, list := range byLayer {
		sort.Slice(list, func(i, j int) bool { return list[i].FileID < list[j].FileID })
		postings := make(map[trigram.Trigram][]uint32)
		for idx, fb := range list {
			docID := uint32(idx)
			extractLowerASCIITrigrams(docID, fb.Content, postings)
		}
		for tri, ids := range postings {
			rows = append(rows, sqlite.FileTrigram{
				ViewGen:        viewGen,
				Layer:          layerInt,
				Trigram:        [3]byte{byte(tri >> 16), byte(tri >> 8), byte(tri)},
				PostingRoaring: trigram.EncodePostings(ids),
			})
		}
	}
	return rows
}

func extractLowerASCIITrigrams(docID uint32, content []byte, postings map[trigram.Trigram][]uint32) {
	if len(content) < 3 {
		return
	}
	for i := 0; i <= len(content)-3; i++ {
		b0, b1, b2 := lowerASCII(content[i]), lowerASCII(content[i+1]), lowerASCII(content[i+2])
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

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isProdScope(l model.Layer) bool {
	return l == model.LayerProduction || l == model.LayerGenerated
}
