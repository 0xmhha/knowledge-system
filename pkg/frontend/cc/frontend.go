package cc

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/analysis/cfg"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Option configures a C or C++ Frontend.
type Option func(*Frontend)

// WithEnableLSP enables or disables live clangd LSP Tier-B enrichment.
func WithEnableLSP(enabled bool) Option {
	return func(f *Frontend) {
		f.enableLSP = enabled
		f.enableLSPSet = true
	}
}

// WithLSPRouter injects a custom lspbridge.Router (useful for testing or shared routers).
// The caller retains ownership; Frontend.Close will not close it.
func WithLSPRouter(r *lspbridge.Router) Option {
	return func(f *Frontend) {
		if r != nil {
			f.lspRouter = r
			f.ownsRouter = false
		}
	}
}

// Frontend implements spi.LanguageFrontend and spi.OnDemandAnalyzer for C or C++.
type Frontend struct {
	lang         string
	enableLSP    bool
	enableLSPSet bool
	lspRouter    *lspbridge.Router
	ownsRouter   bool
}

// NewCFrontend returns a LanguageFrontend for C ("c") with LSP enrichment
// disabled by default; pass WithLSPRouter or WithEnableLSP(true) to opt in.
func NewCFrontend(opts ...Option) *Frontend {
	return newFrontend(identity.LangC, opts...)
}

// NewCPPFrontend returns a LanguageFrontend for C++ ("cpp") with LSP enrichment
// disabled by default; pass WithLSPRouter or WithEnableLSP(true) to opt in.
func NewCPPFrontend(opts ...Option) *Frontend {
	return newFrontend(identity.LangCPP, opts...)
}

func newFrontend(lang string, opts ...Option) *Frontend {
	f := &Frontend{
		lang: lang,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.lspRouter == nil {
		if f.enableLSP {
			f.lspRouter = lspbridge.NewRouter(lspbridge.RouterOptions{MaxSessions: lspbridge.DefaultMaxSessions})
		} else {
			f.lspRouter = lspbridge.NewDisabledRouter()
		}
		f.ownsRouter = true
	} else if !f.enableLSPSet {
		f.enableLSP = f.lspRouter.Mode() == lspbridge.ModeOn
	}
	return f
}

// Close shuts down any owned clangd LSP sessions held by this Frontend (implementing io.Closer).
func (f *Frontend) Close() error {
	if f != nil && f.lspRouter != nil && f.ownsRouter {
		return f.lspRouter.Close()
	}
	return nil
}

// Language returns "c" or "cpp".
func (f *Frontend) Language() string {
	return f.lang
}

// Extensions returns the file extensions handled by this Frontend.
func (f *Frontend) Extensions() []string {
	if f.lang == identity.LangCPP {
		return []string{".cc", ".cpp", ".cxx", ".c++", ".hpp", ".hh", ".hxx"}
	}
	return []string{".c", ".h"}
}

// ExtractFast parses a single C or C++ file after running the offset-preserving
// #ifdef PreParser and returns a Tier-A FastUnit.
func (f *Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/cc: empty file path")
	}
	lang := file.Language
	if lang == "" {
		lang = f.lang
	}
	file.Language = lang

	pf := parseCCFile(file, content)
	edges := resolveCCEdges([]*parsedCCFile{pf}, nil, nil)

	var imports []string
	for _, inc := range pf.includes {
		imports = append(imports, inc.target)
	}

	return spi.FastUnit{
		File:           file,
		Package:        pf.pkg,
		Imports:        imports,
		Symbols:        pf.allSymbolsForFast(),
		Edges:          edges,
		StmtFacts:      pf.stmtFacts,
		UnresolvedRefs: pf.unresolved,
	}, nil
}

// Dependencies returns file -> included header file paths within scope,
// evaluating #ifdef guards before scanning #include directives so inactive
// platform includes do not create spurious invalidation edges.
func (f *Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	inScope := make(map[string]bool, len(scope.Files))
	byBase := make(map[string][]string)
	for _, sf := range scope.Files {
		rel := filepath.ToSlash(sf.Path)
		inScope[rel] = true
		base := filepath.Base(rel)
		byBase[base] = append(byBase[base], rel)
	}
	for k := range byBase {
		sort.Strings(byBase[k])
	}

	deps := make(map[string][]string, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := filepath.ToSlash(sf.Path)
		raw, err := readCCScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		pp := Preparse(raw, DefinesFromCompileArgs(sf.CompileArgs))
		includes := extractIncludes(pp.Output)
		incDirs := includeDirsFromCompileArgs(sf.CompileArgs)

		seen := make(map[string]bool)
		var resolved []string
		for _, inc := range includes {
			if target := resolveIncludePath(rel, inc.target, inc.isSystem, incDirs, inScope, byBase); target != "" && target != rel && !seen[target] {
				seen[target] = true
				resolved = append(resolved, target)
			}
		}
		sort.Strings(resolved)
		deps[rel] = resolved
	}
	return deps, nil
}

// EnrichSemantic performs project-wide C/C++ symbol linking (C internal static
// TU isolation vs extern linkage, C++ overload/template/virtual override resolution),
// deterministic safety/liveness/security rules, optional SCIP import, and optional
// live clangd LSP Tier-B enrichment.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}

	parsedList := make([]*parsedCCFile, 0, len(scope.Files))
	byPath := make(map[string]*parsedCCFile, len(scope.Files))
	rawByPath := make(map[string][]byte, len(scope.Files))

	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return spi.SemanticUnit{}, err
		}
		raw, err := readCCScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/cc: read %s: %w", sf.Path, err)
		}
		if sf.Language == "" {
			sf.Language = f.lang
		}
		pf := parseCCFile(sf, raw)
		parsedList = append(parsedList, pf)
		byPath[pf.relPath] = pf
		rawByPath[pf.relPath] = raw
	}

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}

	unit := spi.SemanticUnit{
		Language:     f.lang,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	symSet := make(map[string]model.Symbol)
	outsideSyms := make(map[string]model.Symbol)
	pkgSet := make(map[string]bool)

	// Merge symbols across all parsed files, preferring full definitions over
	// forward declarations / header prototypes.
	for _, pf := range parsedList {
		pkgSet[pf.pkg] = true
		if len(changedSet) > 0 && !changedSet[pf.relPath] {
			continue
		}
		for _, s := range pf.symbols {
			mergePreferredSymbol(symSet, s)
		}
		unit.StmtFacts = append(unit.StmtFacts, pf.stmtFacts...)
		unit.UnresolvedRefs = append(unit.UnresolvedRefs, pf.unresolved...)
	}

	allEdges := resolveCCEdges(parsedList, changedSet, outsideSyms)

	// Optional Tier-B SCIP overlay if <root>/index.scip exists.
	scipPath := filepath.Join(scope.Root, "index.scip")
	if info, err := os.Lstat(scipPath); err == nil && info.Mode().IsRegular() {
		if scipUnit, err := scipbridge.ImportSCIPFile(scipPath, scope); err == nil {
			applySCIPOverlay(symSet, &allEdges, scipUnit, changedSet)
		}
	}

	// Optional Tier-B live clangd LSP enrichment (gracefully degrades when absent).
	if f.enableLSP && scope.Root != "" && f.lspRouter != nil {
		f.enrichWithClangd(ctx, scope, parsedList, rawByPath, changedSet, symSet, &allEdges)
	}

	// Deterministic safety/liveness/security rules on C/C++ units.
	unit.Findings = runCCRules(parsedList, changedSet)

	for _, s := range symSet {
		unit.Symbols = append(unit.Symbols, s)
	}
	for id, osym := range outsideSyms {
		if _, exists := symSet[id]; !exists {
			unit.Symbols = append(unit.Symbols, osym)
		}
	}
	sort.Slice(unit.Symbols, func(i, j int) bool {
		return unit.Symbols[i].SymbolID < unit.Symbols[j].SymbolID
	})

	unit.Edges = dedupSortCCEdges(allEdges)
	for p := range pkgSet {
		unit.Packages = append(unit.Packages, p)
	}
	sort.Strings(unit.Packages)

	if dm, err := f.Dependencies(ctx, scope); err == nil {
		unit.Dependencies = dm
	}
	return unit, nil
}

// --- OnDemandAnalyzer ---

// BuildCFG constructs an intraprocedural CFG for a C or C++ function snippet.
func (f *Frontend) BuildCFG(src []byte, startLine int) (*spi.CFG, error) {
	return cfg.BuildStructuralCFG(f.lang, src, startLine)
}

// ReachingDefs computes intraprocedural reaching definitions on c.
func (*Frontend) ReachingDefs(c *spi.CFG) (*spi.DefUseResult, error) {
	return cfg.ReachingDefs(c), nil
}

// AnalyzeSafetyLiveness executes deterministic C/C++ rules on a snippet.
func (f *Frontend) AnalyzeSafetyLiveness(ctx context.Context, sym spi.SymbolRef, src []byte, _ []spi.StmtFact) ([]spi.DiagnosticFinding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := sym.FilePath
	if path == "" {
		if f.lang == identity.LangCPP {
			path = "snippet.cpp"
		} else {
			path = "snippet.c"
		}
	}
	sf := spi.ScopedFile{
		Path:     path,
		Language: f.lang,
		Layer:    model.LayerProduction,
	}
	pf := parseCCFile(sf, src)
	findings := runCCRules([]*parsedCCFile{pf}, nil)
	if sym.StartLine > 1 {
		for i := range findings {
			findings[i].FileLine += sym.StartLine - 1
		}
	}
	return findings, nil
}

// --- LanguageVerifier ---

// Verifier implements spi.LanguageVerifier for C or C++.
type Verifier struct {
	fe *Frontend
}

// NewCVerifier returns a C LanguageVerifier.
func NewCVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewCFrontend(opts...)}
}

// NewCPPVerifier returns a C++ LanguageVerifier.
func NewCPPVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewCPPFrontend(opts...)}
}

// Language returns "c" or "cpp".
func (v *Verifier) Language() string {
	return v.fe.Language()
}

// Close releases resources owned by the underlying Frontend.
func (v *Verifier) Close() error {
	if v == nil || v.fe == nil {
		return nil
	}
	return v.fe.Close()
}

// ComputeTruth independently parses scope and yields TruthFacts for declarations
// and resolved calls/overrides.
func (v *Verifier) ComputeTruth(ctx context.Context, scope spi.BuildScope) (iter.Seq[spi.TruthFact], error) {
	unit, err := v.fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		return nil, err
	}
	var facts []spi.TruthFact
	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symByID[s.SymbolID] = s
		if s.Layer == model.LayerOutside || s.Kind == "module" {
			continue
		}
		facts = append(facts, spi.TruthFact{
			Kind:     spi.TruthFactDecl,
			SymbolID: s.SymbolID,
			DeclKind: s.Kind,
			FilePath: s.FilePath,
			Line:     s.StartLine,
			EndLine:  s.EndLine,
			Layer:    s.Layer,
		})
	}
	for _, e := range unit.Edges {
		if e.KindID != model.EdgeCalls {
			continue
		}
		srcSym := symByID[e.SrcSymbolID]
		dstSym := symByID[e.DstSymbolID]
		kind := spi.TruthFactStaticCall
		if dstSym.Layer == model.LayerOutside {
			kind = spi.TruthFactOutsideCall
		}
		facts = append(facts, spi.TruthFact{
			Kind:     kind,
			SymbolID: e.SrcSymbolID,
			TargetID: e.DstSymbolID,
			FilePath: srcSym.FilePath,
			Line:     e.Line,
			Layer:    srcSym.Layer,
			EdgeKind: e.KindID,
		})
	}
	return func(yield func(spi.TruthFact) bool) {
		for _, fact := range facts {
			if !yield(fact) {
				return
			}
		}
	}, nil
}

// --- Live clangd LSP Enrichment ---

func (f *Frontend) enrichWithClangd(
	ctx context.Context,
	scope spi.BuildScope,
	parsedList []*parsedCCFile,
	rawByPath map[string][]byte,
	changedSet map[string]bool,
	symSet map[string]model.Symbol,
	allEdges *[]spi.EdgeSpec,
) {
	client, err := f.lspRouter.Session(ctx, f.lang, scope.Root)
	if err != nil {
		return
	}

	lspCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	absByRel := make(map[string]string, len(parsedList))
	uriByRel := make(map[string]string, len(parsedList))
	relByAbs := make(map[string]string, len(parsedList))
	for _, pf := range parsedList {
		absPath := pf.file.AbsPath
		if absPath == "" {
			absPath = filepath.Join(scope.Root, filepath.FromSlash(pf.relPath))
		}
		if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
			absPath = resolved
		}
		absByRel[pf.relPath] = absPath
		relByAbs[absPath] = pf.relPath
		uriByRel[pf.relPath] = lspbridge.PathToURI(absPath)
	}

	langID := "c"
	if f.lang == identity.LangCPP {
		langID = "cpp"
	}

	// Open all in-scope files so clangd has full TU + header visibility.
	for _, pf := range parsedList {
		uri := uriByRel[pf.relPath]
		_ = client.DidOpen(lspCtx, uri, langID, 1, string(rawByPath[pf.relPath]))
	}

	// Build file+line lookup for target definitions in scope.
	defsByFile := make(map[string][]model.Symbol)
	for _, s := range symSet {
		if s.FilePath != "" && s.Layer != model.LayerOutside {
			defsByFile[s.FilePath] = append(defsByFile[s.FilePath], s)
		}
	}

	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.relPath] {
			continue
		}
		uri := uriByRel[pf.relPath]
		docSyms, err := client.DocumentSymbol(lspCtx, uri)
		if err == nil && len(docSyms) > 0 {
			upgradeSymbolsFromLSPDocSymbols(symSet, pf.relPath, docSyms)
		}

		// Query textDocument/definition for call sites to verify cross-file targets.
		for _, fn := range pf.functions {
			for _, cs := range fn.calls {
				if cs.col < 0 || cs.line <= 0 {
					continue
				}
				locs, err := client.Definition(lspCtx, uri, cs.line-1, cs.col)
				if err != nil || len(locs) == 0 {
					continue
				}
				for _, loc := range locs {
					targetAbs := lspbridge.URIToPath(loc.URI)
					if resolved, err := filepath.EvalSymlinks(targetAbs); err == nil {
						targetAbs = resolved
					}
					targetRel, ok := relByAbs[targetAbs]
					if !ok {
						if rel, err := filepath.Rel(scope.Root, targetAbs); err == nil && !strings.HasPrefix(rel, "..") {
							targetRel = filepath.ToSlash(rel)
						}
					}
					if targetRel == "" {
						continue
					}
					targetLine := loc.Range.Start.Line + 1
					targetSym, found := findSymbolAtLine(defsByFile[targetRel], targetLine, cs.calleeSimple)
					if !found {
						// clangd may jump to a header prototype; match against any definition in symSet by name.
						targetSym, found = findDefinitionBySimpleName(symSet, cs.calleeSimple, pf.relPath)
					}
					if !found || targetSym.SymbolID == fn.sym.SymbolID {
						continue
					}
					*allEdges = append(*allEdges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  targetSym.SymbolID,
						KindID:       model.EdgeCalls,
						Line:         cs.line,
						Provenance:   spi.TierCompilerVerified,
						DispatchKind: "clangd_lsp",
					})
				}
			}
		}
	}
}

func upgradeSymbolsFromLSPDocSymbols(symSet map[string]model.Symbol, relPath string, docSyms []lspbridge.DocumentSymbol) {
	var flat []lspbridge.DocumentSymbol
	var flatten func([]lspbridge.DocumentSymbol)
	flatten = func(items []lspbridge.DocumentSymbol) {
		for _, item := range items {
			flat = append(flat, item)
			if len(item.Children) > 0 {
				flatten(item.Children)
			}
		}
	}
	flatten(docSyms)

	for id, sym := range symSet {
		if sym.FilePath != relPath {
			continue
		}
		for _, ds := range flat {
			dsLine := ds.SelectionRange.Start.Line + 1
			if dsLine <= 0 {
				dsLine = ds.Range.Start.Line + 1
			}
			baseName := ds.Name
			if idx := strings.IndexByte(baseName, '('); idx > 0 {
				baseName = baseName[:idx]
			}
			if (baseName == sym.SimpleName || baseName == sym.Name) && dsLine >= sym.StartLine-1 && dsLine <= sym.EndLine+1 {
				sym.Provenance = spi.TierCompilerVerified
				symSet[id] = sym
				break
			}
		}
	}
}

func findSymbolAtLine(syms []model.Symbol, line int, hint string) (model.Symbol, bool) {
	var best model.Symbol
	bestSpan := int(1e9)
	for _, s := range syms {
		if line >= s.StartLine && line <= s.EndLine {
			if hint != "" && s.SimpleName == hint {
				return s, true
			}
			span := s.EndLine - s.StartLine
			if span < bestSpan {
				best = s
				bestSpan = span
			}
		}
	}
	return best, best.SymbolID != ""
}

func findDefinitionBySimpleName(symSet map[string]model.Symbol, name, callerRelPath string) (model.Symbol, bool) {
	if name == "" {
		return model.Symbol{}, false
	}
	var cands []model.Symbol
	for _, s := range symSet {
		if s.Kind == "callable" && s.SimpleName == name && s.Layer != model.LayerOutside {
			cands = append(cands, s)
		}
	}
	if len(cands) == 0 {
		return model.Symbol{}, false
	}
	sort.Slice(cands, func(i, j int) bool {
		// Prefer non-header definition, then same file, then lexical ID.
		iHdr := strings.HasSuffix(cands[i].FilePath, ".h") || strings.HasSuffix(cands[i].FilePath, ".hpp")
		jHdr := strings.HasSuffix(cands[j].FilePath, ".h") || strings.HasSuffix(cands[j].FilePath, ".hpp")
		if iHdr != jHdr {
			return !iHdr
		}
		if (cands[i].FilePath == callerRelPath) != (cands[j].FilePath == callerRelPath) {
			return cands[i].FilePath == callerRelPath
		}
		return cands[i].SymbolID < cands[j].SymbolID
	})
	return cands[0], true
}

func applySCIPOverlay(symSet map[string]model.Symbol, allEdges *[]spi.EdgeSpec, scipUnit spi.SemanticUnit, changedSet map[string]bool) {
	byID := make(map[string]model.Symbol, len(scipUnit.Symbols))
	byPathLine := make(map[string]model.Symbol, len(scipUnit.Symbols))
	for _, s := range scipUnit.Symbols {
		byID[s.SymbolID] = s
		if s.FilePath != "" && s.StartLine > 0 {
			byPathLine[fmt.Sprintf("%s:%d", s.FilePath, s.StartLine)] = s
		}
	}
	for id, sym := range symSet {
		if ss, ok := byID[id]; ok {
			sym.Provenance = spi.TierCompilerVerified
			if sym.Signature == "" && ss.Signature != "" {
				sym.Signature = ss.Signature
			}
			symSet[id] = sym
		} else if ss, ok := byPathLine[fmt.Sprintf("%s:%d", sym.FilePath, sym.StartLine)]; ok {
			sym.Provenance = spi.TierCompilerVerified
			if sym.Signature == "" && ss.Signature != "" {
				sym.Signature = ss.Signature
			}
			symSet[id] = sym
		}
	}
	for _, e := range scipUnit.Edges {
		if len(changedSet) > 0 {
			if srcSym, ok := symSet[e.SrcSymbolID]; !ok || !changedSet[srcSym.FilePath] {
				continue
			}
		}
		*allEdges = append(*allEdges, e)
	}
}

// --- C & C++ Structural Parser (operating on offset-preserved Preparsed source) ---

type parsedInclude struct {
	target   string
	isSystem bool
	line     int
}

type ccCallSite struct {
	rawExpr      string
	receiver     string
	calleeSimple string
	argCount     int
	argExprs     []string
	line         int
	col          int
	isIndirect   bool
}

type ccParsedFunc struct {
	sym         model.Symbol
	rawBody     string
	sanitized   string
	bodyStart   int
	bodyEnd     int
	bodyLine    int
	name        string
	qualName    string
	nsPrefix    string
	ownerClass  string
	overloadSig string
	returnType  string
	params      []ccParam
	paramTypes  map[string]string
	varTypes    map[string]string
	isStatic    bool
	isVirtual   bool
	isOverride  bool
	isDeclOnly  bool
	isTemplate  bool
	calls       []ccCallSite
	lockAcqs    []ccLockOp
	lockRels    []ccLockOp
	fnPtrRegs   []ccFnPtrReg
}

type ccParam struct {
	typeName string
	varName  string
}

type ccLockOp struct {
	expr   string
	target string
	field  string
	line   int
}

type ccFnPtrReg struct {
	targetFn string
	line     int
}

type ccParsedClass struct {
	sym        model.Symbol
	name       string
	qualName   string
	nsPrefix   string
	bases      []string
	fields     map[string]model.Symbol
	methods    []*ccParsedFunc
	isStruct   bool
	isTemplate bool
}

type parsedCCFile struct {
	file         spi.ScopedFile
	relPath      string
	pkg          string
	lang         string
	raw          []byte
	preparsed    []byte
	sanitized    []byte
	lineStarts   []int
	includes     []parsedInclude
	symbols      []model.Symbol
	prototypes   []*ccParsedFunc
	classes      []*ccParsedClass
	functions    []*ccParsedFunc
	funcByID     map[string]*ccParsedFunc
	staticByName map[string]*ccParsedFunc
	classByQual  map[string]*ccParsedClass
	stmtFacts    []spi.StmtFactSpec
	unresolved   []spi.UnresolvedRefSpec
}

func (pf *parsedCCFile) allSymbolsForFast() []model.Symbol {
	out := make([]model.Symbol, 0, len(pf.symbols)+len(pf.prototypes))
	seen := make(map[string]bool, len(pf.symbols))
	for _, s := range pf.symbols {
		seen[s.SymbolID] = true
		out = append(out, s)
	}
	for _, p := range pf.prototypes {
		if !seen[p.sym.SymbolID] {
			seen[p.sym.SymbolID] = true
			out = append(out, p.sym)
		}
	}
	return out
}

var includeLineRe = regexp.MustCompile(`^\s*#\s*include\s*(?:"([^"]+)"|<([^>]+)>)`)

func extractIncludes(preparsed []byte) []parsedInclude {
	var out []parsedInclude
	lines := strings.Split(string(preparsed), "\n")
	for i, line := range lines {
		m := includeLineRe.FindStringSubmatch(line)
		if len(m) == 0 {
			continue
		}
		if m[1] != "" {
			out = append(out, parsedInclude{target: m[1], isSystem: false, line: i + 1})
		} else if m[2] != "" {
			out = append(out, parsedInclude{target: m[2], isSystem: true, line: i + 1})
		}
	}
	return out
}

func includeDirsFromCompileArgs(args []string) []string {
	var dirs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-I" && i+1 < len(args) {
			i++
			dirs = append(dirs, filepath.ToSlash(args[i]))
		} else if strings.HasPrefix(arg, "-I") && len(arg) > 2 {
			dirs = append(dirs, filepath.ToSlash(arg[2:]))
		}
	}
	return dirs
}

func resolveIncludePath(callerRel, incTarget string, isSystem bool, incDirs []string, inScope map[string]bool, byBase map[string][]string) string {
	incSlash := filepath.ToSlash(filepath.Clean(incTarget))
	callerDir := filepath.ToSlash(filepath.Dir(callerRel))
	if !isSystem {
		cand := filepath.ToSlash(filepath.Clean(filepath.Join(callerDir, incSlash)))
		if inScope[cand] {
			return cand
		}
	}
	for _, dir := range incDirs {
		cand := filepath.ToSlash(filepath.Clean(filepath.Join(dir, incSlash)))
		if inScope[cand] {
			return cand
		}
	}
	if inScope[incSlash] {
		return incSlash
	}
	if !isSystem {
		if cands := byBase[filepath.Base(incSlash)]; len(cands) == 1 {
			return cands[0]
		}
	}
	return ""
}

func parseCCFile(sf spi.ScopedFile, raw []byte) *parsedCCFile {
	rel := filepath.ToSlash(sf.Path)
	lang := sf.Language
	if lang == "" {
		lang = identity.LangC
	}
	pkg := sf.Package
	if pkg == "" {
		pkg = filepath.ToSlash(filepath.Dir(rel))
		if pkg == "." {
			pkg = "root"
		}
	}

	pp := Preparse(raw, DefinesFromCompileArgs(sf.CompileArgs))
	san := sanitizeCCCommentsAndStrings(pp.Output)
	lineStarts := computeLineStartOffsets(raw)

	pf := &parsedCCFile{
		file:         sf,
		relPath:      rel,
		pkg:          pkg,
		lang:         lang,
		raw:          raw,
		preparsed:    pp.Output,
		sanitized:    san,
		lineStarts:   lineStarts,
		includes:     extractIncludes(pp.Output),
		funcByID:     make(map[string]*ccParsedFunc),
		staticByName: make(map[string]*ccParsedFunc),
		classByQual:  make(map[string]*ccParsedClass),
	}

	pf.parseTopLevel(0, len(san), nil, nil, false)
	return pf
}

// sanitizeCCCommentsAndStrings replaces comments and string/char literal
// contents with spaces while strictly preserving byte length and '\n'/'\r'.
func sanitizeCCCommentsAndStrings(src []byte) []byte {
	out := make([]byte, len(src))
	copy(out, src)
	n := len(out)
	inBlock := false
	inLine := false
	inSq := false
	inDq := false

	for i := 0; i < n; i++ {
		c := out[i]
		if c == '\n' || c == '\r' {
			inLine = false
			continue
		}
		if inLine {
			out[i] = ' '
			continue
		}
		if inBlock {
			if c == '*' && i+1 < n && out[i+1] == '/' {
				out[i] = ' '
				out[i+1] = ' '
				inBlock = false
				i++
				continue
			}
			out[i] = ' '
			continue
		}
		if inSq {
			if c == '\\' && i+1 < n && out[i+1] != '\n' {
				out[i] = ' '
				out[i+1] = ' '
				i++
				continue
			}
			out[i] = ' '
			if c == '\'' {
				inSq = false
			}
			continue
		}
		if inDq {
			if c == '\\' && i+1 < n && out[i+1] != '\n' {
				out[i] = ' '
				out[i+1] = ' '
				i++
				continue
			}
			out[i] = ' '
			if c == '"' {
				inDq = false
			}
			continue
		}
		if c == '/' && i+1 < n {
			if out[i+1] == '/' {
				out[i] = ' '
				out[i+1] = ' '
				inLine = true
				i++
				continue
			}
			if out[i+1] == '*' {
				out[i] = ' '
				out[i+1] = ' '
				inBlock = true
				i++
				continue
			}
		}
		if c == '"' {
			out[i] = ' '
			inDq = true
			continue
		}
		if c == '\'' {
			out[i] = ' '
			inSq = true
			continue
		}
	}
	return out
}

func computeLineStartOffsets(src []byte) []int {
	starts := []int{0}
	for i, c := range src {
		if c == '\n' && i+1 <= len(src) {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func (pf *parsedCCFile) lineAndColAt(offset int) (line, col int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(pf.raw) {
		offset = len(pf.raw)
	}
	// Binary search lineStarts.
	lo, hi := 0, len(pf.lineStarts)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		if pf.lineStarts[mid] <= offset {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	idx := hi
	if idx < 0 {
		idx = 0
	}
	return idx + 1, offset - pf.lineStarts[idx]
}

func (pf *parsedCCFile) lineAt(offset int) int {
	l, _ := pf.lineAndColAt(offset)
	return l
}

func (pf *parsedCCFile) parseTopLevel(start, end int, nsStack []string, ownerClass *ccParsedClass, inAnonNS bool) {
	i := start
	stmtStart := start
	pendingTemplate := false

	for i < end {
		// Skip whitespace.
		if isSpaceByte(pf.sanitized[i]) {
			i++
			continue
		}

		// Skip preprocessor directive lines (e.g. #include, #define, #ifdef).
		if pf.sanitized[i] == '#' && isAtLinePrefixSpace(pf.sanitized, i) {
			i = skipLogicalDirective(pf.sanitized, i, end)
			stmtStart = i
			continue
		}

		// Look for statement / declaration boundaries: ';', '{', or EOF.
		if pf.sanitized[i] == ';' {
			declBytes := pf.sanitized[stmtStart:i]
			pf.handleSimpleDecl(declBytes, stmtStart, i+1, nsStack, ownerClass, inAnonNS, pendingTemplate)
			pendingTemplate = false
			i++
			stmtStart = i
			continue
		}

		if pf.sanitized[i] == '{' {
			braceEnd := findMatchingBrace(pf.sanitized, i, end)
			header := strings.TrimSpace(string(pf.sanitized[stmtStart:i]))
			if header == "" {
				// Standalone block or initializer.
				i = braceEnd + 1
				stmtStart = i
				pendingTemplate = false
				continue
			}

			if nsName, isAnon, ok := matchNamespaceHeader(header); ok {
				nextNS := append([]string(nil), nsStack...)
				if !isAnon && nsName != "" {
					for _, seg := range strings.Split(nsName, "::") {
						seg = strings.TrimSpace(seg)
						if seg != "" {
							nextNS = append(nextNS, seg)
						}
					}
				}
				pf.parseTopLevel(i+1, braceEnd, nextNS, nil, inAnonNS || isAnon)
				i = braceEnd + 1
				stmtStart = i
				pendingTemplate = false
				continue
			}

			if enumName, ok := matchEnumHeader(header); ok {
				// Check trailing typedef name after closing brace: typedef enum ... { ... } Name;
				tailEnd := braceEnd + 1
				alias := ""
				if strings.Contains(header, "typedef") {
					alias, tailEnd = readTrailingTypedefName(pf.sanitized, braceEnd+1, end)
				} else if semi := skipWSAndMatch(pf.sanitized, braceEnd+1, end, ';'); semi >= 0 {
					tailEnd = semi + 1
				}
				name := alias
				if name == "" {
					name = enumName
				}
				if name != "" {
					pf.recordEnumSymbol(name, stmtStart, tailEnd, nsStack, ownerClass)
				}
				i = tailEnd
				stmtStart = i
				pendingTemplate = false
				continue
			}

			if clsName, isStruct, bases, isTypedef, ok := matchClassOrStructHeader(header); ok {
				tailEnd := braceEnd + 1
				alias := ""
				if isTypedef {
					alias, tailEnd = readTrailingTypedefName(pf.sanitized, braceEnd+1, end)
				} else if semi := skipWSAndMatch(pf.sanitized, braceEnd+1, end, ';'); semi >= 0 {
					tailEnd = semi + 1
				}
				effectiveName := clsName
				if effectiveName == "" {
					effectiveName = alias
				}
				var cls *ccParsedClass
				if effectiveName != "" {
					cls = pf.recordClassSymbol(effectiveName, isStruct, bases, stmtStart, tailEnd, nsStack, ownerClass, pendingTemplate)
					if alias != "" && alias != effectiveName {
						pf.recordTypedefSymbol(alias, stmtStart, tailEnd, nsStack, ownerClass)
					}
				}
				pf.parseTopLevel(i+1, braceEnd, nsStack, cls, inAnonNS)
				i = tailEnd
				stmtStart = i
				pendingTemplate = false
				continue
			}

			// Check for `extern "C" { ... }` linkage block.
			if strings.HasPrefix(header, "extern") && !strings.Contains(header, "(") {
				pf.parseTopLevel(i+1, braceEnd, nsStack, ownerClass, inAnonNS)
				i = braceEnd + 1
				stmtStart = i
				pendingTemplate = false
				continue
			}

			// Check if header is a function/method definition or constructor initializer.
			if sig, ok := parseFuncHeader(header); ok {
				pf.recordFunctionDef(sig, stmtStart, i, braceEnd+1, nsStack, ownerClass, inAnonNS, pendingTemplate)
				i = braceEnd + 1
				stmtStart = i
				pendingTemplate = false
				continue
			}

			// Otherwise skip braces (e.g. global array/struct initializer).
			i = braceEnd + 1
			stmtStart = i
			pendingTemplate = false
			continue
		}

		// Track template<...> header prefixes without breaking on '>' inside '<...>'.
		if strings.HasPrefix(string(pf.sanitized[i:]), "template") && (i+8 >= end || !isIdentChar(pf.sanitized[i+8], false)) {
			pendingTemplate = true
			if lt := indexCharSkippingWS(pf.sanitized, i+8, end, '<'); lt >= 0 {
				gt := findMatchingAngle(pf.sanitized, lt, end)
				if gt > lt {
					i = gt + 1
					continue
				}
			}
		}

		// Skip balanced parentheses so ';' inside `for(...)` or attributes doesn't split.
		if pf.sanitized[i] == '(' {
			i = findMatchingParen(pf.sanitized, i, end) + 1
			continue
		}

		i++
	}
}

func (pf *parsedCCFile) handleSimpleDecl(declBytes []byte, startOff, endOff int, nsStack []string, ownerClass *ccParsedClass, inAnonNS, isTemplate bool) {
	txt := strings.TrimSpace(string(declBytes))
	if txt == "" {
		return
	}
	// Strip access specifiers like "public:" or "private:" inside class body.
	txt = stripLeadingAccessSpecifier(txt)
	if txt == "" {
		return
	}
	if strings.HasPrefix(txt, "using ") || strings.HasPrefix(txt, "friend ") || strings.HasPrefix(txt, "static_assert") {
		return
	}
	if strings.HasPrefix(txt, "typedef ") {
		if alias := extractTypedefAlias(txt); alias != "" {
			pf.recordTypedefSymbol(alias, startOff, endOff, nsStack, ownerClass)
		}
		return
	}
	// Function prototype or pure virtual method declaration (ends with ';' and has '(...)').
	if sig, ok := parseFuncHeader(txt); ok {
		pf.recordFunctionDecl(sig, startOff, endOff, nsStack, ownerClass, inAnonNS, isTemplate)
		return
	}
	// Struct/class member field declaration.
	if ownerClass != nil {
		pf.recordFieldDecls(txt, startOff, endOff, ownerClass)
	}
}

type parsedFuncSig struct {
	name       string
	qualPrefix string
	returnType string
	paramsRaw  string
	isStatic   bool
	isVirtual  bool
	isOverride bool
	isPureVirt bool
}

var funcDisallowNames = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "switch": true,
	"catch": true, "return": true, "sizeof": true, "alignof": true, "decltype": true,
	"typeof": true, "__attribute__": true, "requires": true, "noexcept": true,
}

func parseFuncHeader(header string) (parsedFuncSig, bool) {
	h := strings.TrimSpace(header)
	h = stripLeadingAccessSpecifier(h)
	// Strip template<...> prefix if attached inside header string.
	if strings.HasPrefix(h, "template") {
		if lt := strings.IndexByte(h, '<'); lt >= 0 {
			if gt := findMatchingAngleString(h, lt); gt > lt {
				h = strings.TrimSpace(h[gt+1:])
			}
		}
	}
	if h == "" || strings.Contains(h, "=") && !strings.HasSuffix(strings.TrimSpace(h), "= 0") && !strings.HasSuffix(strings.TrimSpace(h), "=0") && !strings.HasSuffix(strings.TrimSpace(h), "= default") && !strings.HasSuffix(strings.TrimSpace(h), "= delete") {
		// Variable assignment like `int x = foo(1)` is NOT a function header.
		// Check if '=' appears before the parameter list '('.
		eq := indexTopLevelInStr(h, '=')
		paren := indexTopLevelInStr(h, '(')
		if eq >= 0 && (paren < 0 || eq < paren) {
			return parsedFuncSig{}, false
		}
	}

	// Find constructor member initializer list `Foo(int a) : a_(a)` -> trim `: ...` outside parens.
	openParen, closeParen := findFunctionParamParens(h)
	if openParen <= 0 || closeParen <= openParen {
		return parsedFuncSig{}, false
	}

	beforeParen := strings.TrimSpace(h[:openParen])
	paramsRaw := strings.TrimSpace(h[openParen+1 : closeParen])
	afterParen := strings.TrimSpace(h[closeParen+1:])

	// Reject macro invocations or variable declarations like `std::vector<int> v(10)`
	// where beforeParen has no spaces and isn't a constructor/destructor or qualified name,
	// Wait: `v(10)` has `std::vector<int>` then `v`, so beforeParen has space, while `foo(10)` at top-level without return type has no space!
	// Exception: C++ constructors/destructors have no return type (`Router(...)`, `~Router()`, `Router::Router(...)`).
	toks := splitDeclTokens(beforeParen)
	if len(toks) == 0 {
		return parsedFuncSig{}, false
	}
	rawName := toks[len(toks)-1]
	// Handle pointer/ref stuck to name like `*parse_frame` or `&get_ref`.
	rawName = strings.TrimLeft(rawName, "*&")
	if rawName == "" {
		return parsedFuncSig{}, false
	}

	// Extract namespace/class qualifier from `net::Router::dispatch`
	qualPrefix := ""
	name := rawName
	if idx := strings.LastIndex(rawName, "::"); idx >= 0 {
		qualPrefix = rawName[:idx]
		name = rawName[idx+2:]
	}
	cleanName := strings.TrimPrefix(name, "~")
	if !isSimpleCCIdent(cleanName) || funcDisallowNames[cleanName] {
		return parsedFuncSig{}, false
	}

	// If len(toks) == 1 and no `::` and not destructor `~`, it could be a macro call like `DEFINE_TEST(foo)`
	// unless it's a constructor inside a class (handled when caller checks context) or has `::`.
	// Reject obvious non-decl macro calls like `EXPECT_EQ(a, b)` when params are literals/expressions.
	if len(toks) == 1 && qualPrefix == "" && !strings.HasPrefix(name, "~") {
		// In C/C++, constructors inside class match class name, or free functions always have a return type.
		// Still allow if inside class; otherwise reject if params look like non-type expressions.
		if paramsRaw != "" && !looksLikeParamList(paramsRaw) {
			return parsedFuncSig{}, false
		}
	}

	isStatic := false
	isVirtual := false
	for _, t := range toks[:len(toks)-1] {
		switch t {
		case "static":
			isStatic = true
		case "virtual":
			isVirtual = true
		}
	}
	retType := strings.TrimSpace(strings.Join(toks[:len(toks)-1], " "))

	isOverride := hasWord(afterParen, "override")
	isPureVirt := strings.Contains(afterParen, "= 0") || strings.Contains(afterParen, "=0")

	return parsedFuncSig{
		name:       name,
		qualPrefix: qualPrefix,
		returnType: retType,
		paramsRaw:  paramsRaw,
		isStatic:   isStatic,
		isVirtual:  isVirtual,
		isOverride: isOverride,
		isPureVirt: isPureVirt,
	}, true
}

func findFunctionParamParens(h string) (openIdx, closeIdx int) {
	// Skip constructor initializer `: member(val)` by finding the FIRST top-level `(`
	// that is preceded by an identifier (not `operator()` edge case, handled simply).
	depthAngle := 0
	for i := 0; i < len(h); i++ {
		switch h[i] {
		case '<':
			depthAngle++
		case '>':
			if depthAngle > 0 {
				depthAngle--
			}
		case '(':
			if depthAngle == 0 {
				end := findMatchingParenString(h, i)
				if end > i {
					// Check that trailing text after ')' only has valid function qualifiers or initializer list.
					tail := strings.TrimSpace(h[end+1:])
					if tail == "" || startsWithFuncTail(tail) {
						return i, end
					}
					return i, end
				}
			}
		}
	}
	return -1, -1
}

func startsWithFuncTail(tail string) bool {
	for _, kw := range []string{"const", "volatile", "noexcept", "override", "final", "->", ":", "="} {
		if strings.HasPrefix(tail, kw) {
			return true
		}
	}
	return false
}

func looksLikeParamList(params string) bool {
	parts := splitTopLevelCommasStr(params)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "void" || p == "..." {
			continue
		}
		if len(strings.Fields(p)) < 1 {
			return false
		}
		if p[0] >= '0' && p[0] <= '9' {
			return false
		}
	}
	return true
}

func (pf *parsedCCFile) buildSymbolID(nsStack []string, ownerClass *ccParsedClass, qualPrefix, name, overloadSig string, isStatic, isAnonNS bool) (symID, qname, symPath string) {
	if pf.lang == identity.LangC {
		symPath = name
		if ownerClass != nil {
			symPath = ownerClass.name + "." + name
		}
		if isStatic {
			mod := "tu:" + pf.relPath
			return identity.Format(identity.Parts{
				Lang:       identity.LangC,
				ModuleID:   mod,
				SymbolPath: symPath,
			}), mod + ":" + symPath, symPath
		}
		return identity.Format(identity.Parts{
			Lang:       identity.LangC,
			ModuleID:   "extern",
			SymbolPath: symPath,
		}), "extern:" + symPath, symPath
	}

	// C++ canonical SymbolID: cpp:<ns>::<Class>::<method>#(<canonicalParams>)
	var parts []string
	parts = append(parts, nsStack...)
	if ownerClass != nil {
		// ownerClass.qualName already includes nsStack if constructed inside namespace.
		parts = strings.Split(ownerClass.qualName, "::")
	} else if qualPrefix != "" {
		// Out-of-line definition `Router::dispatch` inside `namespace net` or `net::Router::dispatch` at global scope.
		qp := strings.Split(qualPrefix, "::")
		if len(nsStack) > 0 && len(qp) > 0 && qp[0] == nsStack[0] {
			parts = qp
		} else {
			parts = append(parts, qp...)
		}
	}
	parts = append(parts, name)
	fullPath := strings.Join(parts, "::")
	if overloadSig != "" {
		fullPath += "#" + overloadSig
	}

	// TU-private static free function or anonymous namespace -> isolate by tu:<relPath>
	if isAnonNS || (isStatic && ownerClass == nil && qualPrefix == "") {
		id := fmt.Sprintf("cpp:tu:%s:%s", pf.relPath, fullPath)
		return id, fullPath, strings.Join(parts, "::")
	}
	return "cpp:" + fullPath, fullPath, strings.Join(parts, "::")
}

func (pf *parsedCCFile) recordFunctionDef(sig parsedFuncSig, startOff, bodyStart, endOff int, nsStack []string, ownerClass *ccParsedClass, inAnonNS, isTemplate bool) {
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	if endLine < startLine {
		endLine = startLine
	}

	params, paramTypes, overloadSig := parseCCParams(sig.paramsRaw)
	ov := ""
	if pf.lang == identity.LangCPP {
		ov = overloadSig
	}
	symID, qname, _ := pf.buildSymbolID(nsStack, ownerClass, sig.qualPrefix, sig.name, ov, sig.isStatic, inAnonNS)

	langKind := "Function"
	if ownerClass != nil || sig.qualPrefix != "" {
		langKind = "Method"
	}
	vis := "external"
	if sig.isStatic && ownerClass == nil {
		vis = "static"
	}

	rawHeader := strings.TrimSpace(string(pf.raw[startOff:bodyStart]))
	sym := model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "callable",
		LangKind:      langKind,
		Name:          sig.name,
		SimpleName:    sig.name,
		QualifiedName: qname,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		Visibility:    vis,
		Signature:     compactWS(rawHeader),
		SearchTokens:  strings.ReplaceAll(strings.ReplaceAll(qname, "::", " "), ".", " "),
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}

	varQualName := sig.name
	if ownerClass != nil {
		varQualName = ownerClass.qualName + "::" + sig.name
	} else if sig.qualPrefix != "" {
		varQualName = sig.qualPrefix + "::" + sig.name
	} else if len(nsStack) > 0 {
		varQualName = strings.Join(nsStack, "::") + "::" + sig.name
	}

	bodySan := string(pf.sanitized[bodyStart:endOff])
	bodyRaw := string(pf.raw[bodyStart:endOff])
	fn := &ccParsedFunc{
		sym:         sym,
		rawBody:     bodyRaw,
		sanitized:   bodySan,
		bodyStart:   bodyStart,
		bodyEnd:     endOff,
		bodyLine:    pf.lineAt(bodyStart),
		name:        sig.name,
		qualName:    varQualName,
		nsPrefix:    strings.Join(nsStack, "::"),
		overloadSig: overloadSig,
		returnType:  sig.returnType,
		params:      params,
		paramTypes:  paramTypes,
		varTypes:    copyCCStrMap(paramTypes),
		isStatic:    sig.isStatic,
		isVirtual:   sig.isVirtual,
		isOverride:  sig.isOverride,
		isTemplate:  isTemplate,
	}
	if ownerClass != nil {
		fn.ownerClass = ownerClass.sym.SymbolID
		ownerClass.methods = append(ownerClass.methods, fn)
	} else if sig.qualPrefix != "" {
		clsQual := sig.qualPrefix
		if len(nsStack) > 0 && !strings.HasPrefix(clsQual, nsStack[0]+"::") && clsQual != nsStack[0] {
			clsQual = strings.Join(nsStack, "::") + "::" + clsQual
		}
		fn.ownerClass = "cpp:" + clsQual
	}

	pf.scanFunctionBody(fn)
	pf.symbols = append(pf.symbols, sym)
	pf.functions = append(pf.functions, fn)
	pf.funcByID[symID] = fn
	if sig.isStatic && pf.lang == identity.LangC {
		pf.staticByName[sig.name] = fn
	}
}

func (pf *parsedCCFile) recordFunctionDecl(sig parsedFuncSig, startOff, endOff int, nsStack []string, ownerClass *ccParsedClass, inAnonNS, isTemplate bool) {
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	if endLine < startLine {
		endLine = startLine
	}
	params, paramTypes, overloadSig := parseCCParams(sig.paramsRaw)
	ov := ""
	if pf.lang == identity.LangCPP {
		ov = overloadSig
	}
	symID, qname, _ := pf.buildSymbolID(nsStack, ownerClass, sig.qualPrefix, sig.name, ov, sig.isStatic, inAnonNS)

	langKind := "Function"
	if ownerClass != nil || sig.qualPrefix != "" {
		langKind = "Method"
	}
	rawSig := strings.TrimSpace(string(pf.raw[startOff:endOff]))
	sym := model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "callable",
		LangKind:      langKind,
		Name:          sig.name,
		SimpleName:    sig.name,
		QualifiedName: qname,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		Signature:     compactWS(rawSig),
		SearchTokens:  strings.ReplaceAll(strings.ReplaceAll(qname, "::", " "), ".", " "),
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}

	fn := &ccParsedFunc{
		sym:         sym,
		name:        sig.name,
		qualName:    qname,
		nsPrefix:    strings.Join(nsStack, "::"),
		overloadSig: overloadSig,
		returnType:  sig.returnType,
		params:      params,
		paramTypes:  paramTypes,
		isStatic:    sig.isStatic,
		isVirtual:   sig.isVirtual,
		isOverride:  sig.isOverride,
		isDeclOnly:  true,
		isTemplate:  isTemplate,
	}
	if ownerClass != nil {
		fn.ownerClass = ownerClass.sym.SymbolID
		ownerClass.methods = append(ownerClass.methods, fn)
	}
	// Virtual/override declarations inside C++ classes (including pure virtual `= 0`)
	// are primary symbols; C header prototypes are kept in prototypes so .c definitions win.
	if pf.lang == identity.LangCPP && ownerClass != nil {
		pf.symbols = append(pf.symbols, sym)
		pf.functions = append(pf.functions, fn)
		pf.funcByID[symID] = fn
	} else {
		pf.prototypes = append(pf.prototypes, fn)
	}
}

func (pf *parsedCCFile) recordClassSymbol(name string, isStruct bool, bases []string, startOff, endOff int, nsStack []string, ownerClass *ccParsedClass, isTemplate bool) *ccParsedClass {
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	if endLine < startLine {
		endLine = startLine
	}

	var qualParts []string
	qualParts = append(qualParts, nsStack...)
	if ownerClass != nil {
		qualParts = append(qualParts, strings.Split(ownerClass.qualName, "::")...)
	}
	qualParts = append(qualParts, name)
	qualName := strings.Join(qualParts, "::")

	var symID string
	if pf.lang == identity.LangC {
		symID = identity.Format(identity.Parts{
			Lang:       identity.LangC,
			ModuleID:   "tu:" + pf.relPath,
			SymbolPath: name,
		})
	} else {
		symID = "cpp:" + qualName
	}

	langKind := "Class"
	if isStruct {
		langKind = "Struct"
	}
	if isTemplate {
		langKind = "Template" + langKind
	}

	sym := model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "type",
		LangKind:      langKind,
		Name:          name,
		SimpleName:    name,
		QualifiedName: qualName,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		SearchTokens:  strings.ReplaceAll(qualName, "::", " "),
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}
	pf.symbols = append(pf.symbols, sym)
	cls := &ccParsedClass{
		sym:        sym,
		name:       name,
		qualName:   qualName,
		nsPrefix:   strings.Join(nsStack, "::"),
		bases:      bases,
		fields:     make(map[string]model.Symbol),
		isStruct:   isStruct,
		isTemplate: isTemplate,
	}
	pf.classes = append(pf.classes, cls)
	pf.classByQual[qualName] = cls
	return cls
}

func (pf *parsedCCFile) recordEnumSymbol(name string, startOff, endOff int, nsStack []string, ownerClass *ccParsedClass) {
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	qual := name
	if ownerClass != nil {
		qual = ownerClass.qualName + "::" + name
	} else if len(nsStack) > 0 {
		qual = strings.Join(nsStack, "::") + "::" + name
	}
	var symID string
	if pf.lang == identity.LangC {
		symID = identity.Format(identity.Parts{Lang: identity.LangC, ModuleID: "tu:" + pf.relPath, SymbolPath: name})
	} else {
		symID = "cpp:" + qual
	}
	pf.symbols = append(pf.symbols, model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "type",
		LangKind:      "Enum",
		Name:          name,
		SimpleName:    name,
		QualifiedName: qual,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	})
}

func (pf *parsedCCFile) recordTypedefSymbol(name string, startOff, endOff int, nsStack []string, ownerClass *ccParsedClass) {
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	qual := name
	if ownerClass != nil {
		qual = ownerClass.qualName + "::" + name
	} else if len(nsStack) > 0 {
		qual = strings.Join(nsStack, "::") + "::" + name
	}
	var symID string
	if pf.lang == identity.LangC {
		symID = identity.Format(identity.Parts{Lang: identity.LangC, ModuleID: "tu:" + pf.relPath, SymbolPath: name})
	} else {
		symID = "cpp:" + qual
	}
	pf.symbols = append(pf.symbols, model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "type",
		LangKind:      "Typedef",
		Name:          name,
		SimpleName:    name,
		QualifiedName: qual,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	})
}

func (pf *parsedCCFile) recordFieldDecls(txt string, startOff, endOff int, ownerClass *ccParsedClass) {
	// Support comma-separated field declarations such as `pthread_mutex_t mu;` or `int a, b;`.
	// Strip initializer `= ...` first.
	if eq := indexTopLevelInStr(txt, '='); eq >= 0 {
		txt = strings.TrimSpace(txt[:eq])
	}
	if txt == "" {
		return
	}
	// Function pointer field: `int (*handler)(int a, int b)`
	if fp := regexp.MustCompile(`\(\s*\*\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`).FindStringSubmatch(txt); len(fp) == 2 {
		pf.addFieldSymbol(fp[1], txt, startOff, endOff, ownerClass)
		return
	}
	parts := splitTopLevelCommasStr(txt)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// Strip array dimensions `[...]` or bitfields `: N`.
		if col := strings.IndexByte(p, ':'); col >= 0 && !strings.Contains(p, "::") {
			p = strings.TrimSpace(p[:col])
		}
		if br := strings.IndexByte(p, '['); br >= 0 {
			p = strings.TrimSpace(p[:br])
		}
		toks := strings.Fields(p)
		if len(toks) == 0 {
			continue
		}
		fname := strings.TrimLeft(toks[len(toks)-1], "*&")
		if isSimpleCCIdent(fname) {
			pf.addFieldSymbol(fname, txt, startOff, endOff, ownerClass)
		}
	}
}

func (pf *parsedCCFile) addFieldSymbol(fname, sig string, startOff, endOff int, ownerClass *ccParsedClass) {
	if _, exists := ownerClass.fields[fname]; exists {
		return
	}
	startLine := pf.lineAt(startOff)
	endLine := pf.lineAt(endOff - 1)
	var symID, qname string
	if pf.lang == identity.LangC {
		symPath := ownerClass.name + "." + fname
		symID = identity.Format(identity.Parts{
			Lang:       identity.LangC,
			ModuleID:   "tu:" + pf.relPath,
			SymbolPath: symPath,
		})
		qname = ownerClass.name + "." + fname
	} else {
		qname = ownerClass.qualName + "::" + fname
		symID = "cpp:" + qname
	}
	sym := model.Symbol{
		SymbolID:      symID,
		Language:      pf.lang,
		Kind:          "field",
		LangKind:      "Field",
		Name:          fname,
		SimpleName:    fname,
		QualifiedName: qname,
		FilePath:      pf.relPath,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startOff,
		EndByte:       endOff,
		Layer:         pf.file.Layer,
		Signature:     compactWS(sig),
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}
	ownerClass.fields[fname] = sym
	pf.symbols = append(pf.symbols, sym)
}

var (
	ccCallSiteRe      = regexp.MustCompile(`([A-Za-z_~][A-Za-z0-9_]*(?:(?:::|\.|->)[A-Za-z_~][A-Za-z0-9_]*)*)\s*\(`)
	ccLocalVarDeclRe  = regexp.MustCompile(`^(?:const\s+|volatile\s+|struct\s+|class\s+|enum\s+)?([A-Za-z_][A-Za-z0-9_:]*(?:\s*<[^;{}]+>)?)\s*[*&\s]*([A-Za-z_][A-Za-z0-9_]*)\s*(?:[=({;\[])`)
	ccFnPtrAssignRe   = regexp.MustCompile(`(?:\.[A-Za-z_][A-Za-z0-9_]*|->[A-Za-z_][A-Za-z0-9_]*)\s*=\s*&?([A-Za-z_][A-Za-z0-9_]*)`)
	ccLockGuardDeclRe = regexp.MustCompile(`std::(?:lock_guard|unique_lock|shared_lock|scoped_lock)\s*(?:<[^>]+>)?\s+[A-Za-z_][A-Za-z0-9_]*\s*\(([^)]+)\)`)
)

func (pf *parsedCCFile) scanFunctionBody(fn *ccParsedFunc) {
	body := fn.sanitized
	baseOff := fn.bodyStart
	stmtOrd := 0

	pushFact := func(kind model.FactKindID, line int, meta string, flags uint32) {
		stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       stmtOrd,
			ParentOrd:     -1,
			FactKind:      kind,
			StartLine:     line,
			EndLine:       line,
			Flags:         flags,
			MetaTag:       meta,
		})
	}

	// Scan statements line-by-line for local variable types, control flow facts,
	// RAII locks, and function-pointer registrations.
	lines := strings.Split(body, "\n")
	curOff := baseOff
	for _, rawLine := range lines {
		lineNo := pf.lineAt(curOff)
		trim := strings.TrimSpace(rawLine)
		curOff += len(rawLine) + 1
		if trim == "" {
			continue
		}

		if strings.HasPrefix(trim, "if ") || strings.HasPrefix(trim, "if(") {
			pushFact(model.FactIf, lineNo, "if", 0)
		} else if strings.HasPrefix(trim, "for ") || strings.HasPrefix(trim, "for(") || strings.HasPrefix(trim, "while ") || strings.HasPrefix(trim, "while(") {
			pushFact(model.FactLoop, lineNo, "loop", model.FactFlagInLoop)
		} else if strings.HasPrefix(trim, "switch ") || strings.HasPrefix(trim, "switch(") {
			pushFact(model.FactSwitchSelect, lineNo, "switch", 0)
		} else if strings.HasPrefix(trim, "return ") || trim == "return;" || strings.HasPrefix(trim, "goto ") {
			pushFact(model.FactJumpReturn, lineNo, "jump_return", 0)
		}

		// Local variable type tracking.
		if m := ccLocalVarDeclRe.FindStringSubmatch(trim); len(m) == 3 {
			typ := strings.TrimSpace(m[1])
			vname := m[2]
			if !funcDisallowNames[typ] && !funcDisallowNames[vname] {
				fn.varTypes[vname] = normalizeCCBaseType(typ)
			}
		}

		// Function-pointer assignment `.handle = my_handler` or `ops->cb = fn`.
		for _, fm := range ccFnPtrAssignRe.FindAllStringSubmatch(trim, -1) {
			if len(fm) == 2 && isSimpleCCIdent(fm[1]) && fm[1] != "NULL" && fm[1] != "nullptr" {
				fn.fnPtrRegs = append(fn.fnPtrRegs, ccFnPtrReg{targetFn: fm[1], line: lineNo})
			}
		}

		// C++ RAII lock_guard/unique_lock/scoped_lock acquisitions.
		for _, lm := range ccLockGuardDeclRe.FindAllStringSubmatch(trim, -1) {
			if len(lm) == 2 {
				for _, arg := range splitTopLevelCommasStr(lm[1]) {
					arg = strings.TrimSpace(arg)
					arg = strings.TrimPrefix(arg, "&")
					if arg == "" || strings.HasPrefix(arg, "std::") {
						continue
					}
					target, field := splitMemberExpr(arg)
					fn.lockAcqs = append(fn.lockAcqs, ccLockOp{expr: arg, target: target, field: field, line: lineNo})
					pushFact(model.FactLockAcq, lineNo, arg, model.FactFlagUnderLock)
				}
			}
		}
	}

	// Scan all call sites using regex + balanced argument parsing on sanitized body.
	for _, m := range ccCallSiteRe.FindAllStringSubmatchIndex(body, -1) {
		expr := body[m[2]:m[3]]
		// Skip if preceded by identifier/dot/:: already part of a larger token.
		if m[2] > 0 && (isIdentChar(body[m[2]-1], false) || body[m[2]-1] == ':') {
			continue
		}
		absOff := baseOff + m[2]
		lineNo, col := pf.lineAndColAt(absOff)

		openIdx := m[1] - 1
		closeIdx := findMatchingParenString(body, openIdx)
		var args []string
		if closeIdx > openIdx {
			argSlice := strings.TrimSpace(body[openIdx+1 : closeIdx])
			if argSlice != "" {
				args = splitTopLevelCommasStr(argSlice)
			}
		}

		recv, simple := splitCalleeParts(expr)
		if funcDisallowNames[simple] || simple == "" {
			continue
		}
		// Skip template/type constructor casts like `static_cast<int>(x)`? Keep real calls.
		isIndirect := strings.Contains(expr, "->") || strings.Contains(expr, ".")
		fn.calls = append(fn.calls, ccCallSite{
			rawExpr:      expr,
			receiver:     recv,
			calleeSimple: simple,
			argCount:     len(args),
			argExprs:     args,
			line:         lineNo,
			col:          col,
			isIndirect:   isIndirect,
		})
		pushFact(model.FactCallSite, lineNo, expr, 0)

		// Track pthread_mutex_lock / pthread_mutex_unlock / std::mutex::lock.
		if (simple == "pthread_mutex_lock" || simple == "pthread_mutex_trylock") && len(args) > 0 {
			arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(args[0]), "&"))
			target, field := splitMemberExpr(arg)
			fn.lockAcqs = append(fn.lockAcqs, ccLockOp{expr: arg, target: target, field: field, line: lineNo})
			pushFact(model.FactLockAcq, lineNo, arg, model.FactFlagUnderLock)
		} else if simple == "pthread_mutex_unlock" && len(args) > 0 {
			arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(args[0]), "&"))
			target, field := splitMemberExpr(arg)
			fn.lockRels = append(fn.lockRels, ccLockOp{expr: arg, target: target, field: field, line: lineNo})
			pushFact(model.FactLockRel, lineNo, arg, 0)
		} else if simple == "lock" && recv != "" {
			target, field := splitMemberExpr(recv)
			fn.lockAcqs = append(fn.lockAcqs, ccLockOp{expr: recv, target: target, field: field, line: lineNo})
			pushFact(model.FactLockAcq, lineNo, recv, model.FactFlagUnderLock)
		} else if simple == "unlock" && recv != "" {
			target, field := splitMemberExpr(recv)
			fn.lockRels = append(fn.lockRels, ccLockOp{expr: recv, target: target, field: field, line: lineNo})
			pushFact(model.FactLockRel, lineNo, recv, 0)
		}
	}
}

// --- Cross-File C & C++ Resolution ---

func resolveCCEdges(parsedList []*parsedCCFile, changedSet map[string]bool, outsideSyms map[string]model.Symbol) []spi.EdgeSpec {
	var edges []spi.EdgeSpec

	// Index classes and functions across all parsed files in scope.
	classesByQual := make(map[string]*ccParsedClass)
	classesBySimple := make(map[string][]*ccParsedClass)
	externFuncsByName := make(map[string][]*ccParsedFunc)
	cppFuncsByName := make(map[string][]*ccParsedFunc)
	cppMethodsByClass := make(map[string]map[string][]*ccParsedFunc)

	for _, pf := range parsedList {
		for _, cls := range pf.classes {
			classesByQual[cls.qualName] = cls
			classesBySimple[cls.name] = append(classesBySimple[cls.name], cls)
		}
		for _, fn := range pf.functions {
			if pf.lang == identity.LangC {
				if !fn.isStatic {
					externFuncsByName[fn.name] = append(externFuncsByName[fn.name], fn)
				}
			} else {
				cppFuncsByName[fn.name] = append(cppFuncsByName[fn.name], fn)
				if fn.ownerClass != "" {
					if cppMethodsByClass[fn.ownerClass] == nil {
						cppMethodsByClass[fn.ownerClass] = make(map[string][]*ccParsedFunc)
					}
					cppMethodsByClass[fn.ownerClass][fn.name] = append(cppMethodsByClass[fn.ownerClass][fn.name], fn)
				}
			}
		}
		for _, proto := range pf.prototypes {
			if pf.lang == identity.LangC && !proto.isStatic {
				if len(externFuncsByName[proto.name]) == 0 {
					externFuncsByName[proto.name] = append(externFuncsByName[proto.name], proto)
				}
			}
		}
	}

	// Resolve C++ inheritance (EdgeExtends) and virtual overrides (EdgeOverrides).
	overrideTargets := make(map[string][]string) // baseMethodID -> []derivedMethodID
	for _, pf := range parsedList {
		for _, cls := range pf.classes {
			var resolvedBases []*ccParsedClass
			for _, b := range cls.bases {
				bcls := lookupCCClass(b, cls.nsPrefix, classesByQual, classesBySimple)
				if bcls != nil && bcls.sym.SymbolID != cls.sym.SymbolID {
					resolvedBases = append(resolvedBases, bcls)
					if len(changedSet) == 0 || changedSet[pf.relPath] {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID: cls.sym.SymbolID,
							DstSymbolID: bcls.sym.SymbolID,
							KindID:      model.EdgeExtends,
							Line:        cls.sym.StartLine,
							Provenance:  spi.TierASTStructural,
						})
					}
				}
			}
			for _, m := range cls.methods {
				for _, bcls := range resolvedBases {
					for _, bm := range cppMethodsByClass[bcls.sym.SymbolID][m.name] {
						if bm.overloadSig == m.overloadSig {
							overrideTargets[bm.sym.SymbolID] = append(overrideTargets[bm.sym.SymbolID], m.sym.SymbolID)
							if len(changedSet) == 0 || changedSet[pf.relPath] {
								edges = append(edges, spi.EdgeSpec{
									SrcSymbolID:  m.sym.SymbolID,
									DstSymbolID:  bm.sym.SymbolID,
									KindID:       model.EdgeOverrides,
									Line:         m.sym.StartLine,
									Provenance:   spi.TierASTStructural,
									DispatchKind: "virtual",
								})
							}
						}
					}
				}
			}
		}
	}

	ensureOutside := func(lang, id, name string) string {
		if outsideSyms == nil {
			return id
		}
		if _, exists := outsideSyms[id]; !exists {
			outsideSyms[id] = model.Symbol{
				SymbolID:      id,
				Language:      lang,
				Kind:          "callable",
				LangKind:      "ExternalFunction",
				Name:          name,
				SimpleName:    name,
				QualifiedName: id,
				Layer:         model.LayerOutside,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
		}
		return id
	}

	// Resolve calls, lock acquisitions/releases, and function pointer registrations.
	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.relPath] {
			continue
		}
		for _, fn := range pf.functions {
			// Function pointer registrations.
			for _, reg := range fn.fnPtrRegs {
				targetID := resolveCCCallee(pf, fn, ccCallSite{calleeSimple: reg.targetFn}, externFuncsByName, cppFuncsByName, cppMethodsByClass, classesByQual, classesBySimple)
				if targetID != "" && targetID != fn.sym.SymbolID {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  targetID,
						KindID:       model.EdgeRegisters,
						Line:         reg.line,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "func_pointer",
					})
				}
			}

			// Lock acquisitions & releases.
			for _, lq := range fn.lockAcqs {
				if dst := resolveLockFieldSymbol(pf, fn, lq, classesByQual, classesBySimple); dst != "" {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID: fn.sym.SymbolID,
						DstSymbolID: dst,
						KindID:      model.EdgeAcquiresLock,
						Line:        lq.line,
						Provenance:  spi.TierASTStructural,
					})
				}
			}
			for _, lr := range fn.lockRels {
				if dst := resolveLockFieldSymbol(pf, fn, lr, classesByQual, classesBySimple); dst != "" {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID: fn.sym.SymbolID,
						DstSymbolID: dst,
						KindID:      model.EdgeReleasesLock,
						Line:        lr.line,
						Provenance:  spi.TierASTStructural,
					})
				}
			}

			// Calls & dynamic dispatches.
			for _, cs := range fn.calls {
				targetID := resolveCCCallee(pf, fn, cs, externFuncsByName, cppFuncsByName, cppMethodsByClass, classesByQual, classesBySimple)
				if targetID == "" {
					// Record standard/external C/C++ function calls as outside symbols when unambiguous.
					if cs.receiver == "" && isSimpleCCIdent(cs.calleeSimple) && outsideSyms != nil {
						extID := fmt.Sprintf("%s:extern:%s", pf.lang, cs.calleeSimple)
						if pf.lang == identity.LangCPP {
							extID = fmt.Sprintf("cpp:extern:%s", cs.calleeSimple)
						}
						targetID = ensureOutside(pf.lang, extID, cs.calleeSimple)
					} else {
						continue
					}
				}
				if targetID == fn.sym.SymbolID {
					continue
				}
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: fn.sym.SymbolID,
					DstSymbolID: targetID,
					KindID:      model.EdgeCalls,
					Line:        cs.line,
					Provenance:  spi.TierASTStructural,
				})
				// Emit virtual dispatch edges from call site if target is overridden.
				for _, derID := range overrideTargets[targetID] {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  derID,
						KindID:       model.EdgeDispatchesTo,
						Line:         cs.line,
						Provenance:   spi.TierTypeHierarchy,
						DispatchKind: "cha_virtual",
					})
				}
			}
		}
	}

	return dedupSortCCEdges(edges)
}

func resolveCCCallee(
	pf *parsedCCFile,
	caller *ccParsedFunc,
	cs ccCallSite,
	externFuncsByName map[string][]*ccParsedFunc,
	cppFuncsByName map[string][]*ccParsedFunc,
	cppMethodsByClass map[string]map[string][]*ccParsedFunc,
	classesByQual map[string]*ccParsedClass,
	classesBySimple map[string][]*ccParsedClass,
) string {
	if pf.lang == identity.LangC {
		// 1. Internal linkage static function in SAME translation unit ALWAYS wins.
		if st, ok := pf.staticByName[cs.calleeSimple]; ok {
			return st.sym.SymbolID
		}
		// 2. External linkage function in scope.
		if cands := externFuncsByName[cs.calleeSimple]; len(cands) > 0 {
			return cands[0].sym.SymbolID
		}
		return ""
	}

	// C++ resolution:
	// 1. Qualified call `ns::func(...)` or `Class::method(...)`
	if strings.Contains(cs.rawExpr, "::") && !strings.Contains(cs.rawExpr, ".") && !strings.Contains(cs.rawExpr, "->") {
		idx := strings.LastIndex(cs.rawExpr, "::")
		prefix := cs.rawExpr[:idx]
		name := cs.rawExpr[idx+2:]
		if cls := lookupCCClass(prefix, caller.nsPrefix, classesByQual, classesBySimple); cls != nil {
			if best := pickBestOverload(cppMethodsByClass[cls.sym.SymbolID][name], caller, cs); best != nil {
				return best.sym.SymbolID
			}
		}
		var nsCands []*ccParsedFunc
		for _, c := range cppFuncsByName[name] {
			if c.nsPrefix == prefix || strings.HasSuffix(c.qualName, prefix+"::"+name) {
				nsCands = append(nsCands, c)
			}
		}
		if best := pickBestOverload(nsCands, caller, cs); best != nil {
			return best.sym.SymbolID
		}
	}

	// 2. Receiver method call `obj.method(...)` or `ptr->method(...)`
	if cs.receiver != "" && (strings.Contains(cs.rawExpr, ".") || strings.Contains(cs.rawExpr, "->")) {
		recvType := caller.varTypes[cs.receiver]
		if recvType == "" && cs.receiver == "this" && caller.ownerClass != "" {
			recvType = strings.TrimPrefix(caller.ownerClass, "cpp:")
		}
		if recvType != "" {
			if cls := lookupCCClass(recvType, caller.nsPrefix, classesByQual, classesBySimple); cls != nil {
				if best := pickBestOverload(cppMethodsByClass[cls.sym.SymbolID][cs.calleeSimple], caller, cs); best != nil {
					return best.sym.SymbolID
				}
				// Walk base classes for inherited methods.
				for _, b := range cls.bases {
					if bcls := lookupCCClass(b, cls.nsPrefix, classesByQual, classesBySimple); bcls != nil {
						if best := pickBestOverload(cppMethodsByClass[bcls.sym.SymbolID][cs.calleeSimple], caller, cs); best != nil {
							return best.sym.SymbolID
						}
					}
				}
			}
		}
	}

	// 3. Same-class method call (implicit `this->method(...)`)
	if caller.ownerClass != "" {
		if best := pickBestOverload(cppMethodsByClass[caller.ownerClass][cs.calleeSimple], caller, cs); best != nil {
			return best.sym.SymbolID
		}
	}

	// 4. Same-namespace or global function with overload matching.
	var sameNS []*ccParsedFunc
	for _, c := range cppFuncsByName[cs.calleeSimple] {
		if c.nsPrefix == caller.nsPrefix {
			sameNS = append(sameNS, c)
		}
	}
	if best := pickBestOverload(sameNS, caller, cs); best != nil {
		return best.sym.SymbolID
	}
	if best := pickBestOverload(cppFuncsByName[cs.calleeSimple], caller, cs); best != nil {
		return best.sym.SymbolID
	}
	return ""
}

func pickBestOverload(cands []*ccParsedFunc, caller *ccParsedFunc, cs ccCallSite) *ccParsedFunc {
	if len(cands) == 0 {
		return nil
	}
	if len(cands) == 1 {
		return cands[0]
	}
	best := cands[0]
	bestScore := -1
	for _, c := range cands {
		score := 0
		if len(c.params) == cs.argCount {
			score += 10
		}
		for i := 0; i < len(c.params) && i < len(cs.argExprs); i++ {
			argExpr := strings.TrimSpace(cs.argExprs[i])
			argType := inferSimpleArgType(argExpr, caller)
			paramType := normalizeCCBaseType(c.params[i].typeName)
			if argType != "" && paramType != "" {
				if argType == paramType || strings.Contains(paramType, argType) || strings.Contains(argType, paramType) {
					score += 5
				}
			}
		}
		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	return best
}

func inferSimpleArgType(argExpr string, caller *ccParsedFunc) string {
	if argExpr == "" {
		return ""
	}
	if t, ok := caller.varTypes[argExpr]; ok {
		return t
	}
	if argExpr[0] >= '0' && argExpr[0] <= '9' {
		return "int"
	}
	return ""
}

func resolveLockFieldSymbol(pf *parsedCCFile, fn *ccParsedFunc, op ccLockOp, classesByQual map[string]*ccParsedClass, classesBySimple map[string][]*ccParsedClass) string {
	if op.field == "" {
		return ""
	}
	var typeName string
	if op.target != "" {
		typeName = fn.varTypes[op.target]
		if typeName == "" && (op.target == "this" || op.target == "self") && fn.ownerClass != "" {
			typeName = strings.TrimPrefix(fn.ownerClass, "cpp:")
		}
	} else if fn.ownerClass != "" {
		typeName = strings.TrimPrefix(fn.ownerClass, "cpp:")
	}

	if typeName != "" {
		if cls := lookupCCClass(typeName, fn.nsPrefix, classesByQual, classesBySimple); cls != nil {
			if fsym, ok := cls.fields[op.field]; ok {
				return fsym.SymbolID
			}
		}
	}
	// Fallback: search classes in same file first, then across scope, for field name.
	for _, cls := range pf.classes {
		if fsym, ok := cls.fields[op.field]; ok {
			return fsym.SymbolID
		}
	}
	for _, cls := range classesByQual {
		if fsym, ok := cls.fields[op.field]; ok {
			return fsym.SymbolID
		}
	}
	return ""
}

func lookupCCClass(name, nsPrefix string, byQual map[string]*ccParsedClass, bySimple map[string][]*ccParsedClass) *ccParsedClass {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if cls, ok := byQual[name]; ok {
		return cls
	}
	if nsPrefix != "" {
		if cls, ok := byQual[nsPrefix+"::"+name]; ok {
			return cls
		}
	}
	if cands := bySimple[name]; len(cands) > 0 {
		return cands[0]
	}
	return nil
}

// --- Parameter Canonicalization & Parsing Helpers ---

func parseCCParams(paramsRaw string) ([]ccParam, map[string]string, string) {
	trimmed := strings.TrimSpace(paramsRaw)
	if trimmed == "" || trimmed == "void" {
		return nil, map[string]string{}, "()"
	}
	parts := splitTopLevelCommasStr(trimmed)
	params := make([]ccParam, 0, len(parts))
	ptypes := make(map[string]string, len(parts))
	canonParts := make([]string, 0, len(parts))

	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "void" {
			continue
		}
		if p == "..." {
			canonParts = append(canonParts, "...")
			continue
		}
		// Strip default value `= ...`
		if eq := indexTopLevelInStr(p, '='); eq >= 0 {
			p = strings.TrimSpace(p[:eq])
		}
		typStr, varName := splitParamTypeAndName(p)
		canonType := canonicalizeTypeStr(typStr)
		canonParts = append(canonParts, canonType)
		params = append(params, ccParam{typeName: canonType, varName: varName})
		if varName != "" {
			ptypes[varName] = normalizeCCBaseType(canonType)
		}
	}
	return params, ptypes, "(" + strings.Join(canonParts, ",") + ")"
}

func splitParamTypeAndName(p string) (typStr, varName string) {
	// Handle array suffix `int buf[16]`
	if br := strings.IndexByte(p, '['); br >= 0 {
		prefix := strings.TrimSpace(p[:br])
		suffix := strings.TrimSpace(p[br:])
		baseType, name := splitParamTypeAndName(prefix)
		return baseType + suffix, name
	}
	// Tokenize respecting angle brackets `<...>`
	toks := splitDeclTokens(p)
	if len(toks) <= 1 {
		return p, ""
	}
	last := toks[len(toks)-1]
	// If last token is a type qualifier/modifier or ends with '*' / '&' / '>', there is no var name.
	if strings.HasSuffix(last, "*") || strings.HasSuffix(last, "&") || strings.HasSuffix(last, ">") || isCTypeKeyword(last) {
		return p, ""
	}
	// Handle `const Request& req` or `const Request &req` -> `last` may start with `*`/`&`.
	cleanLast := strings.TrimLeft(last, "*&")
	leadPtrs := last[:len(last)-len(cleanLast)]
	if cleanLast != "" && isSimpleCCIdent(cleanLast) {
		typePrefix := strings.Join(toks[:len(toks)-1], " ")
		if leadPtrs != "" {
			typePrefix += leadPtrs
		}
		return typePrefix, cleanLast
	}
	return p, ""
}

func canonicalizeTypeStr(s string) string {
	toks := splitDeclTokens(strings.TrimSpace(s))
	if len(toks) == 0 {
		return ""
	}
	var b strings.Builder
	for i, tok := range toks {
		if tok == "*" || tok == "&" || tok == "&&" {
			b.WriteString(tok)
			continue
		}
		if i > 0 && b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(tok)
	}
	res := b.String()
	res = strings.ReplaceAll(res, " *", "*")
	res = strings.ReplaceAll(res, " &", "&")
	res = strings.ReplaceAll(res, " ,", ",")
	res = strings.ReplaceAll(res, ", ", ",")
	return res
}

func normalizeCCBaseType(typ string) string {
	t := strings.TrimSpace(typ)
	for _, prefix := range []string{"const ", "volatile ", "struct ", "class ", "enum "} {
		t = strings.TrimPrefix(t, prefix)
	}
	t = strings.TrimRight(t, "*& ")
	if lt := strings.IndexByte(t, '<'); lt > 0 {
		t = t[:lt]
	}
	return strings.TrimSpace(t)
}

func isCTypeKeyword(tok string) bool {
	switch tok {
	case "void", "bool", "char", "short", "int", "long", "float", "double",
		"signed", "unsigned", "const", "volatile", "struct", "class", "enum",
		"size_t", "ssize_t", "int8_t", "uint8_t", "int16_t", "uint16_t",
		"int32_t", "uint32_t", "int64_t", "uint64_t", "auto":
		return true
	}
	return false
}

func matchNamespaceHeader(h string) (name string, isAnon, ok bool) {
	if h == "namespace" {
		return "", true, true
	}
	if strings.HasPrefix(h, "namespace ") || strings.HasPrefix(h, "inline namespace") {
		rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(h, "inline"), "namespace"))
		if rest == "" {
			return "", true, true
		}
		// Reject `namespace fs = std::filesystem`
		if strings.Contains(rest, "=") {
			return "", false, false
		}
		return rest, false, true
	}
	return "", false, false
}

func matchEnumHeader(h string) (name string, ok bool) {
	toks := strings.Fields(h)
	for i, t := range toks {
		if t == "enum" {
			if i+1 < len(toks) {
				next := toks[i+1]
				if next == "class" || next == "struct" {
					if i+2 < len(toks) && isSimpleCCIdent(toks[i+2]) {
						return toks[i+2], true
					}
					return "", true
				}
				if isSimpleCCIdent(next) {
					return next, true
				}
			}
			return "", true
		}
	}
	return "", false
}

func matchClassOrStructHeader(h string) (name string, isStruct bool, bases []string, isTypedef bool, ok bool) {
	// Strip template<...> prefix if present.
	if strings.HasPrefix(h, "template") {
		if lt := strings.IndexByte(h, '<'); lt >= 0 {
			if gt := findMatchingAngleString(h, lt); gt > lt {
				h = strings.TrimSpace(h[gt+1:])
			}
		}
	}
	if strings.Contains(h, "(") {
		return "", false, nil, false, false
	}
	isTypedef = strings.HasPrefix(h, "typedef ")
	// Split inheritance `: public Base1, Base2` (skipping `::`!).
	head := h
	var baseClause string
	for i := 0; i < len(h); i++ {
		if h[i] == ':' && (i+1 >= len(h) || h[i+1] != ':') && (i == 0 || h[i-1] != ':') {
			head = strings.TrimSpace(h[:i])
			baseClause = strings.TrimSpace(h[i+1:])
			break
		}
	}
	toks := strings.Fields(head)
	kwIdx := -1
	for i, t := range toks {
		if t == "class" || t == "struct" {
			kwIdx = i
			isStruct = (t == "struct")
			break
		}
	}
	if kwIdx < 0 {
		return "", false, nil, false, false
	}
	if kwIdx+1 < len(toks) {
		cand := toks[kwIdx+1]
		if lt := strings.IndexByte(cand, '<'); lt > 0 {
			cand = cand[:lt]
		}
		if isSimpleCCIdent(cand) {
			name = cand
		}
	}
	if baseClause != "" {
		for _, part := range splitTopLevelCommasStr(baseClause) {
			btoks := strings.Fields(part)
			if len(btoks) == 0 {
				continue
			}
			bname := btoks[len(btoks)-1]
			if bname != "" {
				bases = append(bases, bname)
			}
		}
	}
	return name, isStruct, bases, isTypedef, true
}

func readTrailingTypedefName(san []byte, pos, end int) (alias string, afterSemi int) {
	i := pos
	for i < end && isSpaceByte(san[i]) {
		i++
	}
	idStart := i
	for i < end && isIdentChar(san[i], i == idStart) {
		i++
	}
	alias = string(san[idStart:i])
	for i < end && san[i] != ';' {
		i++
	}
	if i < end && san[i] == ';' {
		i++
	}
	return alias, i
}

func extractTypedefAlias(txt string) string {
	// Handle `typedef void (*handler_fn)(int);`
	if fp := regexp.MustCompile(`\(\s*\*\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`).FindStringSubmatch(txt); len(fp) == 2 {
		return fp[1]
	}
	toks := strings.Fields(txt)
	if len(toks) < 3 {
		return ""
	}
	last := strings.TrimLeft(toks[len(toks)-1], "*&")
	if br := strings.IndexByte(last, '['); br > 0 {
		last = last[:br]
	}
	if isSimpleCCIdent(last) {
		return last
	}
	return ""
}

func stripLeadingAccessSpecifier(txt string) string {
	for _, spec := range []string{"public:", "protected:", "private:"} {
		if strings.HasPrefix(txt, spec) {
			txt = strings.TrimSpace(txt[len(spec):])
		}
	}
	return txt
}

func splitCalleeParts(expr string) (receiver, simple string) {
	if idx := strings.LastIndex(expr, "->"); idx >= 0 {
		return expr[:idx], expr[idx+2:]
	}
	if idx := strings.LastIndexByte(expr, '.'); idx >= 0 {
		return expr[:idx], expr[idx+1:]
	}
	if idx := strings.LastIndex(expr, "::"); idx >= 0 {
		return "", expr[idx+2:]
	}
	return "", expr
}

func splitMemberExpr(expr string) (target, field string) {
	if idx := strings.LastIndex(expr, "->"); idx >= 0 {
		return strings.TrimSpace(expr[:idx]), strings.TrimSpace(expr[idx+2:])
	}
	if idx := strings.LastIndexByte(expr, '.'); idx >= 0 {
		return strings.TrimSpace(expr[:idx]), strings.TrimSpace(expr[idx+1:])
	}
	return "", strings.TrimSpace(expr)
}

func splitDeclTokens(s string) []string {
	var toks []string
	var cur strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '<' {
			depth++
			cur.WriteByte(c)
			continue
		}
		if c == '>' && depth > 0 {
			depth--
			cur.WriteByte(c)
			continue
		}
		if depth == 0 && (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
			if cur.Len() > 0 {
				toks = append(toks, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		toks = append(toks, cur.String())
	}
	return toks
}

func splitTopLevelCommasStr(s string) []string {
	var out []string
	depthParen, depthAngle, depthBracket, depthBrace := 0, 0, 0, 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '<':
			depthAngle++
		case '>':
			if depthAngle > 0 {
				depthAngle--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		case '{':
			depthBrace++
		case '}':
			if depthBrace > 0 {
				depthBrace--
			}
		case ',':
			if depthParen == 0 && depthAngle == 0 && depthBracket == 0 && depthBrace == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func findMatchingBrace(buf []byte, openIdx, end int) int {
	depth := 0
	for i := openIdx; i < end; i++ {
		switch buf[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return end - 1
}

func findMatchingParen(buf []byte, openIdx, end int) int {
	depth := 0
	for i := openIdx; i < end; i++ {
		switch buf[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return end - 1
}

func findMatchingAngle(buf []byte, openIdx, end int) int {
	depth := 0
	for i := openIdx; i < end; i++ {
		switch buf[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingParenString(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingAngleString(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func indexTopLevelInStr(s string, target byte) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '<', '[', '{':
			depth++
		case ')', '>', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if s[i] == target && depth == 0 {
				return i
			}
		}
	}
	return -1
}

func indexCharSkippingWS(buf []byte, start, end int, target byte) int {
	for i := start; i < end; i++ {
		if isSpaceByte(buf[i]) {
			continue
		}
		if buf[i] == target {
			return i
		}
		return -1
	}
	return -1
}

func skipWSAndMatch(buf []byte, pos, end int, target byte) int {
	for i := pos; i < end; i++ {
		if isSpaceByte(buf[i]) {
			continue
		}
		if buf[i] == target {
			return i
		}
		return -1
	}
	return -1
}

func skipLogicalDirective(buf []byte, start, end int) int {
	i := start
	for i < end {
		if buf[i] == '\n' {
			// Check for line continuation `\` before `\n`.
			prev := i - 1
			if prev >= start && buf[prev] == '\r' {
				prev--
			}
			if prev >= start && buf[prev] == '\\' {
				i++
				continue
			}
			return i + 1
		}
		i++
	}
	return end
}

func isAtLinePrefixSpace(buf []byte, pos int) bool {
	for i := pos - 1; i >= 0; i-- {
		if buf[i] == '\n' {
			return true
		}
		if buf[i] != ' ' && buf[i] != '\t' {
			return false
		}
	}
	return true
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isSimpleCCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isIdentChar(s[i], i == 0) {
			return false
		}
	}
	return true
}

func hasWord(s, word string) bool {
	for _, f := range strings.Fields(s) {
		if f == word {
			return true
		}
	}
	return false
}

func compactWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func mergePreferredSymbol(symSet map[string]model.Symbol, sym model.Symbol) {
	prev, exists := symSet[sym.SymbolID]
	if !exists {
		symSet[sym.SymbolID] = sym
		return
	}
	// Prefer source implementation (.c/.cc/.cpp) over header declaration (.h/.hpp),
	// and larger span (full body) over single-line forward declaration.
	prevHdr := isHeaderFile(prev.FilePath)
	newHdr := isHeaderFile(sym.FilePath)
	if prevHdr && !newHdr {
		symSet[sym.SymbolID] = sym
		return
	}
	if !prevHdr && newHdr {
		return
	}
	if (sym.EndLine - sym.StartLine) > (prev.EndLine - prev.StartLine) {
		symSet[sym.SymbolID] = sym
	}
}

func isHeaderFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".h" || ext == ".hpp" || ext == ".hh" || ext == ".hxx"
}

func readCCScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func copyCCStrMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func dedupSortCCEdges(edges []spi.EdgeSpec) []spi.EdgeSpec {
	seen := make(map[string]spi.EdgeSpec, len(edges))
	for _, e := range edges {
		if e.SrcSymbolID == "" || e.DstSymbolID == "" || e.SrcSymbolID == e.DstSymbolID {
			continue
		}
		if e.Count <= 0 {
			e.Count = 1
		}
		if e.Provenance == 0 {
			e.Provenance = spi.TierASTStructural
		}
		key := fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
		if prev, dup := seen[key]; dup {
			if e.Provenance > prev.Provenance {
				seen[key] = e
			}
			continue
		}
		seen[key] = e
	}
	out := make([]spi.EdgeSpec, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrcSymbolID != out[j].SrcSymbolID {
			return out[i].SrcSymbolID < out[j].SrcSymbolID
		}
		if out[i].KindID != out[j].KindID {
			return out[i].KindID < out[j].KindID
		}
		if out[i].DstSymbolID != out[j].DstSymbolID {
			return out[i].DstSymbolID < out[j].DstSymbolID
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].DispatchKind < out[j].DispatchKind
	})
	return out
}

// Unused import guard for unicode if needed by helper.
var _ = unicode.IsLetter
