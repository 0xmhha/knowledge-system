// Package spi defines the Hexagonal Core Service Provider Interfaces (SPI)
// connecting the language-agnostic graph core to build-scope extractors,
// 3-tier language frontends, on-demand analyzers, compiler-backed verifiers,
// cross-language linkers, and storage/vector ports.
//
// Packages under pkg/spi depend ONLY on pkg/model and the Go standard library;
// they MUST NEVER import any internal/ or language-specific package.
package spi

import (
	"context"
	"errors"
	"io"
	"iter"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

// ProvenanceTier aliases model.ProvenanceTier so SPI implementations and core
// ranking share a single evidentiary strength taxonomy.
type ProvenanceTier = model.ProvenanceTier

const (
	TierTypeHierarchy    ProvenanceTier = model.TierTypeHierarchy
	TierASTStructural    ProvenanceTier = model.TierASTStructural
	TierRuntimeObserved  ProvenanceTier = model.TierRuntimeObserved
	TierStaticFlow       ProvenanceTier = model.TierStaticFlow
	TierCompilerVerified ProvenanceTier = model.TierCompilerVerified
)

// CFG, DefUseResult, and StmtFact reuse the language-agnostic pkg/model types.
type (
	CFG          = model.CFG
	DefUseResult = model.DefUseResult
	StmtFact     = model.StmtFact
)

// BuildScope captures the exact snapshot of files, build flags, layers, and
// external module boundaries compiled by a build configuration.
type BuildScope struct {
	Root           string
	BuildSystem    string
	ConfigID       string
	TargetTriple   string
	ToolchainHash  string
	ScopeDigest    string
	Env            map[string]string
	BuildTags      []string
	Files          []ScopedFile
	EntryPoints    []string
	OutsideModules []ExternalModule
	Inclusions     []ExplicitInclude
}

// ScopedFile describes a single source file belonging to a BuildScope.
type ScopedFile struct {
	Path        string
	AbsPath     string
	Language    string
	Package     string
	Layer       model.Layer
	CompileArgs []string
	SHA256      string
}

// ExternalModule records a third-party or outside module boundary whose
// declarations may be referenced without indexing its internal implementation.
type ExternalModule struct {
	Name      string
	Version   string
	LocalPath string
	Replace   string
}

// ExplicitInclude records a non-compiled file explicitly included in scope
// (e.g. .proto, .sol, schema files) along with the reason.
type ExplicitInclude struct {
	Path     string
	Language string
	Reason   string
}

// ScopeOptions configures ScopeExtractor.Extract.
type ScopeOptions struct {
	ConfigID    string
	EntryPoints []string
	BuildTags   []string
	Env         map[string]string
	SkipTests   bool
	GoBinary    string
}

// EdgeSpec describes a directed symbol relation keyed by canonical SymbolIDs
// before generation-scoped SymPK assignment.
type EdgeSpec struct {
	SrcSymbolID  string
	DstSymbolID  string
	KindID       model.EdgeKindID
	Line         int
	Count        int
	Provenance   ProvenanceTier
	DispatchKind string
	ConfigMask   int64
	IsCrossLayer bool
}

// StmtFactSpec describes a compact statement/execution-order fact keyed by
// canonical SymbolIDs before generation-scoped SymPK assignment.
type StmtFactSpec struct {
	OwnerSymbolID  string
	StmtOrd        int
	ParentOrd      int
	FactKind       model.FactKindID
	StartLine      int
	EndLine        int
	TargetSymbolID string
	Flags          uint32
	MetaTag        string
}

// UnresolvedRefSpec records an unresolved call/reference keyed by canonical
// source SymbolID before generation-scoped SymPK assignment.
type UnresolvedRefSpec struct {
	SrcSymbolID   string
	Line          int
	WrittenTarget string
	Reason        string
}

// FastUnit holds Tier A structural declarations, direct call/control facts, and
// imports extracted from a single file in milliseconds.
type FastUnit struct {
	File           ScopedFile
	Package        string
	Imports        []string
	Symbols        []model.Symbol
	Edges          []EdgeSpec
	StmtFacts      []StmtFactSpec
	UnresolvedRefs []UnresolvedRefSpec
}

// SemanticUnit holds Tier B compiler/LSP/SCIP-enriched declarations, resolved
// relations, execution facts, and static safety/liveness/logic diagnostics.
type SemanticUnit struct {
	Language       string
	ConfigID       string
	Packages       []string
	Symbols        []model.Symbol
	Edges          []EdgeSpec
	StmtFacts      []StmtFactSpec
	UnresolvedRefs []UnresolvedRefSpec
	Findings       []DiagnosticFinding
	Dependencies   map[string][]string
}

// SymbolRef identifies a symbol passed to an OnDemandAnalyzer.
type SymbolRef struct {
	SymbolID      string
	SymPK         int64
	Language      string
	Kind          string
	QualifiedName string
	FilePath      string
	StartLine     int
	EndLine       int
}

// DiagnosticFinding represents a deterministic safety, liveness, logic,
// resource, or security diagnostic emitted by a frontend or analyzer.
type DiagnosticFinding struct {
	SymbolID    string
	SymbolQName string
	Category    string
	RuleID      string
	Severity    string
	FilePath    string
	FileLine    int
	Evidence    string
	Witness     []string
	Provenance  ProvenanceTier
}

// TruthFact canonicalizes an independent compiler ground-truth declaration or
// relation emitted by a LanguageVerifier.
type TruthFact struct {
	Kind     string // "decl" | "static_call" | "interface_call" | "outside_call"
	SymbolID string
	TargetID string
	DeclKind string
	FilePath string
	Line     int
	EndLine  int
	Layer    model.Layer
	EdgeKind model.EdgeKindID
}

// Canonical TruthFact kinds.
const (
	TruthFactDecl          = "decl"
	TruthFactStaticCall    = "static_call"
	TruthFactInterfaceCall = "interface_call"
	TruthFactOutsideCall   = "outside_call"
)

// ScopeExtractor discovers and extracts the exact build scope for a build system.
type ScopeExtractor interface {
	BuildSystem() string
	Detect(root string) bool
	Extract(ctx context.Context, root string, opts ScopeOptions) (BuildScope, error)
}

// LanguageFrontend encapsulates Tier A fast structural parsing and Tier B
// compiler-grade semantic enrichment for a single programming language.
type LanguageFrontend interface {
	Language() string
	Extensions() []string
	// ExtractFast extracts a single file's structural skeleton (Tier A) in milliseconds.
	ExtractFast(ctx context.Context, file ScopedFile, content []byte) (FastUnit, error)
	// EnrichSemantic performs compiler/LSP/SCIP semantic enrichment (Tier B) over scope.
	// When changedFiles is non-empty, frontends may limit heavy enrichment to the
	// affected packages/units while returning exact results for those files.
	EnrichSemantic(ctx context.Context, scope BuildScope, changedFiles []string) (SemanticUnit, error)
	// Dependencies returns file -> dependency files used to compute incremental invalidation closures.
	Dependencies(ctx context.Context, scope BuildScope) (map[string][]string, error)
}

// OnDemandAnalyzer performs deep intraprocedural CFG, reaching-definitions,
// and safety/liveness checks at query time without bloating the graph DB.
type OnDemandAnalyzer interface {
	Language() string
	BuildCFG(src []byte, startLine int) (*CFG, error)
	ReachingDefs(c *CFG) (*DefUseResult, error)
	AnalyzeSafetyLiveness(ctx context.Context, sym SymbolRef, src []byte, facts []StmtFact) ([]DiagnosticFinding, error)
}

// LanguageVerifier independently computes compiler-verified ground-truth facts
// to mechanically validate graph completeness and call resolution accuracy.
type LanguageVerifier interface {
	Language() string
	ComputeTruth(ctx context.Context, scope BuildScope) (iter.Seq[TruthFact], error)
}

// CrossLangLinker synthesizes cross-language edges (e.g., Proto<->Go, HTTP/gRPC,
// CGo/FFI, Solidity ABI) across enriched SemanticUnits.
type CrossLangLinker interface {
	Name() string
	Link(ctx context.Context, units []SemanticUnit) ([]model.Edge, error)
}

// Registry stores registered ScopeExtractor, LanguageFrontend, OnDemandAnalyzer,
// LanguageVerifier, and CrossLangLinker providers indexed by build system,
// language, file extension, and linker name.
type Registry struct {
	mu          sync.RWMutex
	extractors  map[string]ScopeExtractor
	frontends   map[string]LanguageFrontend
	extFrontend map[string]LanguageFrontend
	analyzers   map[string]OnDemandAnalyzer
	verifiers   map[string]LanguageVerifier
	linkers     map[string]CrossLangLinker
	closers     []io.Closer
}

// NewRegistry returns an initialized empty SPI Registry.
func NewRegistry() *Registry {
	return &Registry{
		extractors:  make(map[string]ScopeExtractor),
		frontends:   make(map[string]LanguageFrontend),
		extFrontend: make(map[string]LanguageFrontend),
		analyzers:   make(map[string]OnDemandAnalyzer),
		verifiers:   make(map[string]LanguageVerifier),
		linkers:     make(map[string]CrossLangLinker),
	}
}

// RegisterScopeExtractor registers a ScopeExtractor by its BuildSystem name.
func (r *Registry) RegisterScopeExtractor(ext ScopeExtractor) {
	if r == nil || ext == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.extractors[strings.ToLower(ext.BuildSystem())] = ext
}

// RegisterFrontend registers a LanguageFrontend by Language and all Extensions.
func (r *Registry) RegisterFrontend(fe LanguageFrontend) {
	if r == nil || fe == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	lang := strings.ToLower(fe.Language())
	r.frontends[lang] = fe
	for _, ext := range fe.Extensions() {
		norm := normalizeExt(ext)
		if norm != "" {
			r.extFrontend[norm] = fe
		}
	}
}

// RegisterAnalyzer registers an OnDemandAnalyzer by Language.
func (r *Registry) RegisterAnalyzer(a OnDemandAnalyzer) {
	if r == nil || a == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.analyzers[strings.ToLower(a.Language())] = a
}

// RegisterVerifier registers a LanguageVerifier by Language.
func (r *Registry) RegisterVerifier(v LanguageVerifier) {
	if r == nil || v == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.verifiers[strings.ToLower(v.Language())] = v
}

// RegisterLinker registers a CrossLangLinker by Name.
func (r *Registry) RegisterLinker(l CrossLangLinker) {
	if r == nil || l == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.linkers[l.Name()] = l
}

// RegisterCloser attaches an auxiliary io.Closer resource (such as a shared
// process-wide ToolchainPool) to the Registry so Close() shuts it down cleanly
// alongside registered providers.
func (r *Registry) RegisterCloser(c io.Closer) {
	if r == nil || c == nil {
		return
	}
	rv := reflect.ValueOf(c)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closers = append(r.closers, c)
}

// ScopeExtractor looks up a registered ScopeExtractor by build system name.
func (r *Registry) ScopeExtractor(buildSystem string) (ScopeExtractor, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	ext, ok := r.extractors[strings.ToLower(buildSystem)]
	return ext, ok
}

// DetectScopeExtractor returns the first registered ScopeExtractor (in sorted
// build-system order) whose Detect(root) returns true.
func (r *Registry) DetectScopeExtractor(root string) (ScopeExtractor, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.extractors))
	for k := range r.extractors {
		names = append(names, k)
	}
	sort.Strings(names)
	candidates := make([]ScopeExtractor, 0, len(names))
	for _, k := range names {
		candidates = append(candidates, r.extractors[k])
	}
	r.mu.RUnlock()

	for _, ext := range candidates {
		if ext.Detect(root) {
			return ext, true
		}
	}
	return nil, false
}

// Frontend looks up a registered LanguageFrontend by language identifier.
func (r *Registry) Frontend(language string) (LanguageFrontend, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	fe, ok := r.frontends[strings.ToLower(language)]
	return fe, ok
}

// FrontendForPath looks up a registered LanguageFrontend by file extension.
func (r *Registry) FrontendForPath(path string) (LanguageFrontend, bool) {
	return r.FrontendForExt(filepath.Ext(path))
}

// FrontendForExt looks up a registered LanguageFrontend by extension (with or
// without leading dot).
func (r *Registry) FrontendForExt(ext string) (LanguageFrontend, bool) {
	if r == nil {
		return nil, false
	}
	norm := normalizeExt(ext)
	if norm == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	fe, ok := r.extFrontend[norm]
	return fe, ok
}

// Analyzer looks up a registered OnDemandAnalyzer by language identifier.
func (r *Registry) Analyzer(language string) (OnDemandAnalyzer, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.analyzers[strings.ToLower(language)]
	return a, ok
}

// Verifier looks up a registered LanguageVerifier by language identifier.
func (r *Registry) Verifier(language string) (LanguageVerifier, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.verifiers[strings.ToLower(language)]
	return v, ok
}

// Linkers returns all registered CrossLangLinkers sorted deterministically by Name().
func (r *Registry) Linkers() []CrossLangLinker {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.linkers))
	for k := range r.linkers {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]CrossLangLinker, 0, len(names))
	for _, k := range names {
		out = append(out, r.linkers[k])
	}
	return out
}

// Languages returns all registered frontend language names in sorted order.
func (r *Registry) Languages() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.frontends))
	for k := range r.frontends {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Close closes every registered provider that implements io.Closer,
// deduplicating shared instances by pointer identity so a single instance
// registered under multiple roles is closed only once.
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}

	type ptrKey struct {
		typ reflect.Type
		ptr uintptr
	}

	r.mu.RLock()
	var closers []io.Closer
	seenPtrs := make(map[ptrKey]struct{})

	collect := func(v any) {
		if v == nil {
			return
		}
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return
			}
			key := ptrKey{typ: rv.Type(), ptr: rv.Pointer()}
			if _, ok := seenPtrs[key]; ok {
				return
			}
			seenPtrs[key] = struct{}{}
		}
		if c, ok := v.(io.Closer); ok {
			closers = append(closers, c)
		}
	}

	collectSorted := func(keys []string, get func(string) any) {
		sort.Strings(keys)
		for _, k := range keys {
			collect(get(k))
		}
	}

	extKeys := make([]string, 0, len(r.extractors))
	for k := range r.extractors {
		extKeys = append(extKeys, k)
	}
	collectSorted(extKeys, func(k string) any { return r.extractors[k] })

	feKeys := make([]string, 0, len(r.frontends))
	for k := range r.frontends {
		feKeys = append(feKeys, k)
	}
	collectSorted(feKeys, func(k string) any { return r.frontends[k] })

	anKeys := make([]string, 0, len(r.analyzers))
	for k := range r.analyzers {
		anKeys = append(anKeys, k)
	}
	collectSorted(anKeys, func(k string) any { return r.analyzers[k] })

	verKeys := make([]string, 0, len(r.verifiers))
	for k := range r.verifiers {
		verKeys = append(verKeys, k)
	}
	collectSorted(verKeys, func(k string) any { return r.verifiers[k] })

	lnkKeys := make([]string, 0, len(r.linkers))
	for k := range r.linkers {
		lnkKeys = append(lnkKeys, k)
	}
	collectSorted(lnkKeys, func(k string) any { return r.linkers[k] })

	for _, c := range r.closers {
		collect(c)
	}
	r.mu.RUnlock()

	var errs []error
	for _, c := range closers {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func normalizeExt(ext string) string {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext == "" {
		return ""
	}
	if !strings.HasPrefix(ext, ".") {
		return "." + ext
	}
	return ext
}
