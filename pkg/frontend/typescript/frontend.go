// Package typescript implements the TypeScript/JavaScript SPI LanguageFrontend,
// OnDemandAnalyzer, and LanguageVerifier using Pure-Go CST parsing (via
// treesitter.Pool), tsconfig.json path alias & barrel re-export resolution,
// deterministic safety/security rules, and optional SCIP/LSP Tier-B enrichment.
package typescript

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/analysis/cfg"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	tsscope "github.com/0xmhha/knowledge-system/pkg/scope/typescript"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Option configures a TypeScript or JavaScript Frontend.
type Option func(*Frontend)

// WithLSPRouter injects a shared lspbridge.Router (such as one managed by
// toolchain.Pool). The caller retains ownership; Frontend.Close will not close it.
func WithLSPRouter(r *lspbridge.Router) Option {
	return func(f *Frontend) {
		if r != nil {
			f.lspRouter = r
			f.ownsRouter = false
		}
	}
}

// WithPool injects a shared treesitter.Pool. The caller retains ownership;
// Frontend.Close will not close it.
func WithPool(p *treesitter.Pool) Option {
	return func(f *Frontend) {
		if p != nil {
			f.pool = p
			f.ownsPool = false
		}
	}
}

// Frontend implements spi.LanguageFrontend and spi.OnDemandAnalyzer for TS or JS.
type Frontend struct {
	lang       string
	exts       []string
	pool       *treesitter.Pool
	ownsPool   bool
	lspRouter  *lspbridge.Router
	ownsRouter bool
}

// NewFrontend constructs a TypeScript Frontend ("ts") handling .ts, .tsx, .mts,
// and .cts files, backed by a crash-isolated treesitter.Pool and a disabled LSP
// router by default; pass WithLSPRouter to opt into an external language server.
func NewFrontend(opts ...Option) *Frontend {
	return newFrontend(identity.LangTS, []string{".ts", ".tsx", ".mts", ".cts"}, opts...)
}

// NewJSFrontend constructs a JavaScript Frontend ("js") handling .js, .jsx,
// .mjs, and .cjs files, emitting Symbol.Language = "js" and js:-prefixed IDs.
// LSP enrichment is disabled by default; pass WithLSPRouter to opt in.
func NewJSFrontend(opts ...Option) *Frontend {
	return newFrontend(identity.LangJS, []string{".js", ".jsx", ".mjs", ".cjs"}, opts...)
}

func newFrontend(lang string, exts []string, opts ...Option) *Frontend {
	f := &Frontend{
		lang: lang,
		exts: append([]string(nil), exts...),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.pool == nil {
		f.pool = treesitter.NewPool(treesitter.DefaultPoolOptions())
		f.ownsPool = true
	}
	if f.lspRouter == nil {
		f.lspRouter = lspbridge.NewDisabledRouter()
		f.ownsRouter = true
	}
	return f
}

// Close releases owned Tree-sitter parsers and owned LSP sessions (implementing io.Closer).
func (f *Frontend) Close() error {
	if f == nil {
		return nil
	}
	if f.pool != nil && f.ownsPool {
		f.pool.Close()
	}
	if f.lspRouter != nil && f.ownsRouter {
		return f.lspRouter.Close()
	}
	return nil
}

// Language returns "ts" or "js".
func (f *Frontend) Language() string {
	if f == nil || f.lang == "" {
		return identity.LangTS
	}
	return f.lang
}

// Extensions returns the file extensions handled by this Frontend.
func (f *Frontend) Extensions() []string {
	if f == nil || len(f.exts) == 0 {
		return []string{".ts", ".tsx", ".mts", ".cts"}
	}
	return append([]string(nil), f.exts...)
}

// ExtractFast extracts Tier-A structural declarations (with full body spans),
// direct calls, imports, barrel re-exports, and StmtFacts from a single file.
func (f *Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/typescript: empty file path")
	}
	if treesitter.IsMinifiedOrGenerated(file.Path, content) && isMinifiedOnly(file.Path, content) {
		return spi.FastUnit{File: file, Package: file.Package}, nil
	}

	pf, err := f.parseOneFile(ctx, file, content)
	if err != nil {
		return spi.FastUnit{}, err
	}
	defer pf.close()

	unit := spi.FastUnit{
		File:           file,
		Package:        pf.file.Package,
		Imports:        pf.rawImports,
		Symbols:        pf.symbols,
		StmtFacts:      pf.stmtFacts,
		UnresolvedRefs: pf.unresolved,
	}

	// Intra-file edges and structural import edges.
	localIndex := map[string]*parsedFile{pf.file.Path: pf}
	edges := resolveFileEdges(pf, localIndex, tsscope.TSConfig{}, nil)
	unit.Edges = edges
	return unit, nil
}

// Dependencies returns file -> imported/re-exported dependency file paths in scope.
func (f *Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tsCfg, _ := tsscope.ParseTSConfig(scope.Root)
	inScope := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, sf := range scope.Files {
		inScope[filepath.ToSlash(sf.Path)] = sf
	}

	deps := make(map[string][]string, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := filepath.ToSlash(sf.Path)
		content, err := readScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		pf, err := f.parseOneFile(ctx, sf, content)
		if err != nil {
			continue
		}
		var fileDeps []string
		seen := make(map[string]bool)
		for _, imp := range pf.imports {
			if resolved := resolveImportPath(rel, imp.source, tsCfg, inScope); resolved != "" && resolved != rel && !seen[resolved] {
				seen[resolved] = true
				fileDeps = append(fileDeps, resolved)
			}
		}
		for _, re := range pf.reexports {
			if resolved := resolveImportPath(rel, re.source, tsCfg, inScope); resolved != "" && resolved != rel && !seen[resolved] {
				seen[resolved] = true
				fileDeps = append(fileDeps, resolved)
			}
		}
		pf.close()
		sort.Strings(fileDeps)
		deps[rel] = fileDeps
	}
	return deps, nil
}

// EnrichSemantic performs project-wide tsconfig alias resolution, barrel
// re-export chaining, cross-file call/heritage resolution, deterministic rules
// (UNAWAITED_PROMISE_RACE, TAINT_PROTOTYPE_POLLUTION_XSS), and optional
// SCIP/LSP Tier-B enrichment.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}

	tsCfg, _ := tsscope.ParseTSConfig(scope.Root)
	inScope := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, sf := range scope.Files {
		inScope[filepath.ToSlash(sf.Path)] = sf
	}

	parsedList := make([]*parsedFile, 0, len(scope.Files))
	defer func() {
		for _, pf := range parsedList {
			pf.close()
		}
	}()
	parsedByPath := make(map[string]*parsedFile, len(scope.Files))
	rawByPath := make(map[string][]byte, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return spi.SemanticUnit{}, err
		}
		content, err := readScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/typescript: read %s: %w", sf.Path, err)
		}
		if treesitter.IsMinifiedOrGenerated(sf.Path, content) && isMinifiedOnly(sf.Path, content) {
			continue
		}
		pf, err := f.parseOneFile(ctx, sf, content)
		if err != nil {
			return spi.SemanticUnit{}, err
		}
		parsedList = append(parsedList, pf)
		parsedByPath[pf.file.Path] = pf
		rawByPath[pf.file.Path] = content
	}

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}

	// Build project-wide async function index for UNAWAITED_PROMISE_RACE.
	asyncIdx := buildAsyncIndex(parsedList)

	// Optional Tier-B SCIP overlay if <root>/index.scip exists.
	var scipUnit *spi.SemanticUnit
	scipPath := filepath.Join(scope.Root, "index.scip")
	if info, err := os.Lstat(scipPath); err == nil && info.Mode().IsRegular() {
		if u, err := scipbridge.ImportSCIPFile(scipPath, scope); err == nil {
			scipUnit = &u
		}
	}

	unit := spi.SemanticUnit{
		Language:     f.Language(),
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	pkgSet := make(map[string]bool)
	outsideSyms := make(map[string]model.Symbol)
	symSet := make(map[string]model.Symbol)
	var allEdges []spi.EdgeSpec

	for _, pf := range parsedList {
		if pf.file.Package != "" {
			pkgSet[pf.file.Package] = true
		}
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		for _, s := range pf.symbols {
			symSet[s.SymbolID] = s
		}
		edges := resolveFileEdges(pf, parsedByPath, tsCfg, outsideSyms)
		allEdges = append(allEdges, edges...)
		unit.StmtFacts = append(unit.StmtFacts, pf.stmtFacts...)
		unit.UnresolvedRefs = append(unit.UnresolvedRefs, pf.unresolved...)
	}

	// Optional SCIP Tier-B enrichment overlay.
	if scipUnit != nil {
		scipSymsByID := make(map[string]model.Symbol, len(scipUnit.Symbols))
		for _, s := range scipUnit.Symbols {
			scipSymsByID[s.SymbolID] = s
		}
		for id, sym := range symSet {
			if ss, ok := scipSymsByID[id]; ok {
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
			allEdges = append(allEdges, e)
		}
	}

	// Optional live LSP Tier-B enrichment (queries f.lspRouter under f.Language()
	// and degrades gracefully to TierASTStructural when unavailable).
	if f.lspRouter != nil && scope.Root != "" && len(parsedList) > 0 {
		f.enrichWithLSP(ctx, scope, parsedList, rawByPath, changedSet, symSet)
	}

	// Deterministic static rules.
	unit.Findings = runTypeScriptRules(parsedList, changedSet, asyncIdx)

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

	unit.Edges = dedupSortEdges(allEdges)
	for p := range pkgSet {
		unit.Packages = append(unit.Packages, p)
	}
	sort.Strings(unit.Packages)

	depsMap, err := f.Dependencies(ctx, scope)
	if err == nil {
		unit.Dependencies = depsMap
	}
	return unit, nil
}

// --- OnDemandAnalyzer ---

// BuildCFG constructs an intraprocedural CFG for a TypeScript/JavaScript snippet.
func (f *Frontend) BuildCFG(src []byte, startLine int) (*spi.CFG, error) {
	return cfg.BuildStructuralCFG(f.Language(), src, startLine)
}

// ReachingDefs computes intraprocedural reaching definitions on c.
func (*Frontend) ReachingDefs(c *spi.CFG) (*spi.DefUseResult, error) {
	return cfg.ReachingDefs(c), nil
}

// AnalyzeSafetyLiveness runs deterministic TypeScript/JavaScript safety/liveness/security
// rules on src and returns matching DiagnosticFindings.
func (f *Frontend) AnalyzeSafetyLiveness(ctx context.Context, sym spi.SymbolRef, src []byte, _ []spi.StmtFact) ([]spi.DiagnosticFinding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lang := f.Language()
	sf := spi.ScopedFile{
		Path:     sym.FilePath,
		Language: lang,
		Layer:    model.LayerProduction,
	}
	if sf.Path == "" {
		if lang == identity.LangJS {
			sf.Path = "snippet.js"
		} else {
			sf.Path = "snippet.ts"
		}
	}
	pf, err := f.parseOneFile(ctx, sf, src)
	if err != nil {
		return nil, err
	}
	defer pf.close()
	asyncIdx := buildAsyncIndex([]*parsedFile{pf})
	findings := runTypeScriptRules([]*parsedFile{pf}, nil, asyncIdx)
	if sym.StartLine > 1 {
		for i := range findings {
			findings[i].FileLine += sym.StartLine - 1
		}
	}
	return findings, nil
}

// --- LanguageVerifier ---

// Verifier implements spi.LanguageVerifier independently for TypeScript/JS.
type Verifier struct {
	fe *Frontend
}

// NewVerifier returns a TypeScript LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewFrontend(opts...)}
}

// NewJSVerifier returns a JavaScript LanguageVerifier.
func NewJSVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewJSFrontend(opts...)}
}

// Language returns "ts" or "js".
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

// ComputeTruth independently parses scope and yields TruthFacts for all
// declarations and resolved static/cross-file calls.
func (v *Verifier) ComputeTruth(ctx context.Context, scope spi.BuildScope) (iter.Seq[spi.TruthFact], error) {
	unit, err := v.fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		return nil, err
	}
	var facts []spi.TruthFact
	for _, s := range unit.Symbols {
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
	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symByID[s.SymbolID] = s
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
		for _, f := range facts {
			if !yield(f) {
				return
			}
		}
	}, nil
}

// --- Internal CST representation & parser ---

type importSpec struct {
	source    string
	defaultAs string
	nsAs      string
	named     map[string]string // localName -> exportedName
}

type reexportSpec struct {
	source string
	star   bool
	named  map[string]string // exportedName -> originalNameInSource
}

type callSite struct {
	callee string
	line   int
}

type heritageRef struct {
	kind       model.EdgeKindID // EdgeExtends or EdgeImplements
	targetName string
	line       int
}

type parsedFunc struct {
	sym                      model.Symbol
	isAsync                  bool
	returnsPromise           bool
	params                   []string
	bodyNode                 *treesitter.Node
	calls                    []callSite
	varTypes                 map[string]string // varName -> ClassName
	fieldWrites              []callSite        // callee field = fieldName
	callTargetsByLineAndName map[string]string // "line|callee" -> resolved Target SymbolID
}

type parsedFile struct {
	file          spi.ScopedFile
	langPrefix    string // "ts" or "js"
	src           []byte
	tree          *treesitter.Tree // closed immediately after parsing? No, rules walk bodyNode, so keep until EnrichSemantic finishes OR parse synchronously in Callback!
	root          *treesitter.Node
	moduleSymID   string
	symbols       []model.Symbol
	declByName    map[string]model.Symbol
	exports       map[string]string // exportedName -> localName
	defaultExp    string
	imports       []importSpec
	rawImports    []string
	reexports     []reexportSpec
	functions     []*parsedFunc
	classHeritage map[string][]heritageRef // classSymID -> heritage
	stmtFacts     []spi.StmtFactSpec
	unresolved    []spi.UnresolvedRefSpec
}

func (f *Frontend) parseOneFile(ctx context.Context, sf spi.ScopedFile, content []byte) (*parsedFile, error) {
	rel := filepath.ToSlash(sf.Path)
	sf.Path = rel
	if sf.Layer == "" {
		sf.Layer = model.LayerProduction
	}

	grammar, langPrefix := grammarForPath(rel)
	// Note: parseOneFile keeps tree alive ONLY if caller needs rules, wait — better:
	// we can run rules inside ParseWith OR close trees after EnrichSemantic!
	// Wait: to guarantee zero C-memory leaks even on errors, let's copy tree-less data
	// for ExtractFast/Dependencies, OR let parsedFile hold tree with a helper Close()
	// called via defer inside EnrichSemantic! Let's check: ParseWith is safer for ExtractFast,
	// and for EnrichSemantic we only keep trees when running rules? Even simpler:
	// run checkUnawaitedPromises / checkTaint inside ParseWith for each file AFTER
	// collecting project-wide asyncIdx, OR parse via pool.Parse + defer tree.Close()!
	// Wait: let's look at ExtractFast & Dependencies: they don't need tree after return.
	// Using pool.Parse + defer tree.Close() inside ExtractFast/Dependencies and inside
	// EnrichSemantic (closing all trees via defer) is completely leak-free AND panics are
	// isolated in pool! Wait: what if `tree` is returned from `pool.Parse`? `pool.Parse`
	// isolates C parsing panics! And `EnrichSemantic` defers `pf.close()`.
	tree, err := f.pool.Parse(ctx, grammar, content)
	if err != nil {
		return nil, err
	}

	pf := &parsedFile{
		file:          sf,
		langPrefix:    langPrefix,
		src:           content,
		tree:          tree,
		root:          tree.RootNode(),
		declByName:    make(map[string]model.Symbol),
		exports:       make(map[string]string),
		classHeritage: make(map[string][]heritageRef),
	}

	// Module symbol spanning the whole file.
	totalLines := countLines(content)
	pf.moduleSymID = identity.Format(identity.Parts{
		Lang:       langPrefix,
		ModuleID:   rel,
		SymbolPath: "<module>",
	})
	modSym := model.Symbol{
		SymbolID:      pf.moduleSymID,
		Language:      langPrefix,
		Kind:          "module",
		LangKind:      "Module",
		Name:          filepath.Base(rel),
		SimpleName:    filepath.Base(rel),
		QualifiedName: rel,
		FilePath:      rel,
		StartLine:     1,
		EndLine:       totalLines,
		StartByte:     0,
		EndByte:       len(content),
		Layer:         sf.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}
	pf.symbols = append(pf.symbols, modSym)

	pf.extractProgram()
	return pf, nil
}

func (pf *parsedFile) close() {
	if pf != nil && pf.tree != nil {
		pf.tree.Close()
		pf.tree = nil
		pf.root = nil
	}
}

func (pf *parsedFile) extractProgram() {
	if pf.root == nil {
		return
	}
	seenSym := map[string]bool{pf.moduleSymID: true}
	addSym := func(s model.Symbol) {
		if seenSym[s.SymbolID] {
			return
		}
		seenSym[s.SymbolID] = true
		pf.symbols = append(pf.symbols, s)
		pf.declByName[s.SimpleName] = s
	}

	for i := uint(0); i < pf.root.ChildCount(); i++ {
		ch := pf.root.Child(i)
		if ch == nil {
			continue
		}
		pf.extractTopLevelNode(ch, false, ch, addSym)
	}
}

func (pf *parsedFile) extractTopLevelNode(
	node *treesitter.Node,
	exported bool,
	spanNode *treesitter.Node,
	addSym func(model.Symbol),
) {
	switch node.Kind() {
	case "import_statement":
		pf.parseImportStatement(node)

	case "export_statement":
		pf.parseExportStatement(node, addSym)

	case "function_declaration", "generator_function_declaration":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nodeSlice(nameNode, pf.src)
		if exported {
			pf.exports[name] = name
		}
		pf.addCallableSymbol(name, "", node, spanNode, exported, addSym)

	case "class_declaration", "abstract_class_declaration":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		clsName := nodeSlice(nameNode, pf.src)
		if exported {
			pf.exports[clsName] = clsName
		}
		clsID := pf.makeSymbolID(clsName)
		sl, el, sb, eb := spanOf(spanNode)
		addSym(model.Symbol{
			SymbolID:      clsID,
			Language:      pf.langPrefix,
			Kind:          "type",
			LangKind:      "Class",
			Name:          clsName,
			SimpleName:    clsName,
			QualifiedName: pf.file.Path + ":" + clsName,
			FilePath:      pf.file.Path,
			StartLine:     sl,
			EndLine:       el,
			StartByte:     sb,
			EndByte:       eb,
			Layer:         pf.file.Layer,
			Visibility:    visibilityStr(exported),
			Signature:     firstLineSig(node, pf.src),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})
		pf.extractClassHeritage(clsID, node)
		if body := node.ChildByFieldName("body"); body != nil {
			pf.extractClassMembers(clsName, clsID, body, addSym)
		}

	case "interface_declaration":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nodeSlice(nameNode, pf.src)
		if exported {
			pf.exports[name] = name
		}
		sl, el, sb, eb := spanOf(spanNode)
		ifaceID := pf.makeSymbolID(name)
		addSym(model.Symbol{
			SymbolID:      ifaceID,
			Language:      pf.langPrefix,
			Kind:          "interface",
			LangKind:      "Interface",
			Name:          name,
			SimpleName:    name,
			QualifiedName: pf.file.Path + ":" + name,
			FilePath:      pf.file.Path,
			StartLine:     sl,
			EndLine:       el,
			StartByte:     sb,
			EndByte:       eb,
			Layer:         pf.file.Layer,
			Visibility:    visibilityStr(exported),
			Signature:     firstLineSig(node, pf.src),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})
		if body := node.ChildByFieldName("body"); body != nil {
			pf.extractInterfaceMembers(name, body, addSym)
		}

	case "type_alias_declaration":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nodeSlice(nameNode, pf.src)
		if exported {
			pf.exports[name] = name
		}
		sl, el, sb, eb := spanOf(spanNode)
		addSym(model.Symbol{
			SymbolID:      pf.makeSymbolID(name),
			Language:      pf.langPrefix,
			Kind:          "type",
			LangKind:      "TypeAlias",
			Name:          name,
			SimpleName:    name,
			QualifiedName: pf.file.Path + ":" + name,
			FilePath:      pf.file.Path,
			StartLine:     sl,
			EndLine:       el,
			StartByte:     sb,
			EndByte:       eb,
			Layer:         pf.file.Layer,
			Visibility:    visibilityStr(exported),
			Signature:     firstLineSig(node, pf.src),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})

	case "enum_declaration":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		name := nodeSlice(nameNode, pf.src)
		if exported {
			pf.exports[name] = name
		}
		sl, el, sb, eb := spanOf(spanNode)
		addSym(model.Symbol{
			SymbolID:      pf.makeSymbolID(name),
			Language:      pf.langPrefix,
			Kind:          "type",
			LangKind:      "Enum",
			Name:          name,
			SimpleName:    name,
			QualifiedName: pf.file.Path + ":" + name,
			FilePath:      pf.file.Path,
			StartLine:     sl,
			EndLine:       el,
			StartByte:     sb,
			EndByte:       eb,
			Layer:         pf.file.Layer,
			Visibility:    visibilityStr(exported),
			Signature:     firstLineSig(node, pf.src),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})

	case "internal_module", "module":
		nameNode := node.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		nsName := unquoteString(nodeSlice(nameNode, pf.src))
		if exported {
			pf.exports[nsName] = nsName
		}
		sl, el, sb, eb := spanOf(spanNode)
		addSym(model.Symbol{
			SymbolID:      pf.makeSymbolID(nsName),
			Language:      pf.langPrefix,
			Kind:          "type",
			LangKind:      "Namespace",
			Name:          nsName,
			SimpleName:    nsName,
			QualifiedName: pf.file.Path + ":" + nsName,
			FilePath:      pf.file.Path,
			StartLine:     sl,
			EndLine:       el,
			StartByte:     sb,
			EndByte:       eb,
			Layer:         pf.file.Layer,
			Visibility:    visibilityStr(exported),
			Signature:     firstLineSig(node, pf.src),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})
		if body := node.ChildByFieldName("body"); body != nil {
			for i := uint(0); i < body.ChildCount(); i++ {
				if ch := body.Child(i); ch != nil {
					pf.extractTopLevelNode(ch, exported, ch, addSym)
				}
			}
		}

	case "lexical_declaration", "variable_declaration":
		for i := uint(0); i < node.ChildCount(); i++ {
			decl := node.Child(i)
			if decl == nil || decl.Kind() != "variable_declarator" {
				continue
			}
			nameNode := decl.ChildByFieldName("name")
			valNode := decl.ChildByFieldName("value")
			if nameNode == nil {
				continue
			}
			if valNode != nil && pf.parseRequireDeclarator(nameNode, valNode) {
				continue
			}
			if nameNode.Kind() != "identifier" {
				continue
			}
			name := nodeSlice(nameNode, pf.src)
			if exported {
				pf.exports[name] = name
			}
			if valNode != nil && (valNode.Kind() == "arrow_function" || valNode.Kind() == "function_expression") {
				pf.addCallableSymbol(name, "", valNode, spanNode, exported, addSym)
			} else {
				sl, el, sb, eb := spanOf(spanNode)
				addSym(model.Symbol{
					SymbolID:      pf.makeSymbolID(name),
					Language:      pf.langPrefix,
					Kind:          "constant",
					LangKind:      "Variable",
					Name:          name,
					SimpleName:    name,
					QualifiedName: pf.file.Path + ":" + name,
					FilePath:      pf.file.Path,
					StartLine:     sl,
					EndLine:       el,
					StartByte:     sb,
					EndByte:       eb,
					Layer:         pf.file.Layer,
					Visibility:    visibilityStr(exported),
					Signature:     firstLineSig(node, pf.src),
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
				if valNode != nil && valNode.Kind() == "object" {
					pf.extractObjectLiteralMethods(name, valNode, exported, addSym)
				}
			}
		}

	case "expression_statement":
		pf.parseCommonJSStatement(node, addSym)
	}
}

func (pf *parsedFile) addCallableSymbol(
	name string,
	className string,
	fnNode *treesitter.Node,
	spanNode *treesitter.Node,
	exported bool,
	addSym func(model.Symbol),
) {
	symPath := name
	langKind := "Function"
	if className != "" {
		symPath = className + "." + name
		langKind = "Method"
	}
	symID := pf.makeSymbolID(symPath)
	sl, el, sb, eb := spanOf(spanNode)
	isAsync := hasAsyncModifier(fnNode, pf.src)
	retType := ""
	if rt := fnNode.ChildByFieldName("return_type"); rt != nil {
		retType = nodeSlice(rt, pf.src)
	}
	returnsPromise := isAsync || strings.Contains(retType, "Promise<") || strings.Contains(retType, "Promise ")

	sym := model.Symbol{
		SymbolID:      symID,
		Language:      pf.langPrefix,
		Kind:          "callable",
		LangKind:      langKind,
		Name:          name,
		SimpleName:    name,
		QualifiedName: pf.file.Path + ":" + symPath,
		FilePath:      pf.file.Path,
		StartLine:     sl,
		EndLine:       el,
		StartByte:     sb,
		EndByte:       eb,
		Layer:         pf.file.Layer,
		Visibility:    visibilityStr(exported),
		Signature:     firstLineSig(spanNode, pf.src),
		SearchTokens:  strings.ReplaceAll(symPath, ".", " "),
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}
	addSym(sym)
	if className != "" {
		pf.declByName[symPath] = sym
	}

	bodyNode := fnNode.ChildByFieldName("body")
	params, paramTypes := extractParamsAndTypes(fnNode, pf.src)
	pfunc := &parsedFunc{
		sym:                      sym,
		isAsync:                  isAsync,
		returnsPromise:           returnsPromise,
		params:                   params,
		bodyNode:                 bodyNode,
		varTypes:                 paramTypes,
		callTargetsByLineAndName: make(map[string]string),
	}
	if bodyNode != nil {
		pf.scanFuncBody(pfunc, bodyNode)
	}
	pf.functions = append(pf.functions, pfunc)
}

func (pf *parsedFile) scanFuncBody(pfunc *parsedFunc, body *treesitter.Node) {
	ord := 0
	var walk func(n *treesitter.Node, parentOrd int, flags uint32)
	walk = func(n *treesitter.Node, parentOrd int, flags uint32) {
		if n == nil {
			return
		}
		if n != body && isFunctionNodeKind(n.Kind()) {
			return
		}
		curOrd := parentOrd
		curFlags := flags
		line := int(n.StartPosition().Row) + 1
		endLine := int(n.EndPosition().Row) + 1

		switch n.Kind() {
		case "if_statement":
			ord++
			curOrd = ord
			pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID: pfunc.sym.SymbolID,
				StmtOrd:       curOrd,
				ParentOrd:     parentOrd,
				FactKind:      model.FactIf,
				StartLine:     line,
				EndLine:       endLine,
				Flags:         flags,
			})
		case "for_statement", "for_in_statement", "while_statement", "do_statement":
			ord++
			curOrd = ord
			curFlags |= model.FactFlagInLoop
			pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID: pfunc.sym.SymbolID,
				StmtOrd:       curOrd,
				ParentOrd:     parentOrd,
				FactKind:      model.FactLoop,
				StartLine:     line,
				EndLine:       endLine,
				Flags:         curFlags,
			})
		case "return_statement":
			ord++
			pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID: pfunc.sym.SymbolID,
				StmtOrd:       ord,
				ParentOrd:     parentOrd,
				FactKind:      model.FactJumpReturn,
				StartLine:     line,
				EndLine:       endLine,
				Flags:         flags,
			})
		case "variable_declarator":
			nameNode := n.ChildByFieldName("name")
			valNode := n.ChildByFieldName("value")
			if nameNode != nil && nameNode.Kind() == "identifier" && valNode != nil {
				vname := nodeSlice(nameNode, pf.src)
				if valNode.Kind() == "new_expression" {
					if ctor := valNode.ChildByFieldName("constructor"); ctor != nil {
						pfunc.varTypes[vname] = nodeSlice(ctor, pf.src)
					}
				}
			}
		case "assignment_expression":
			left := n.ChildByFieldName("left")
			if left != nil && left.Kind() == "member_expression" {
				obj := left.ChildByFieldName("object")
				prop := left.ChildByFieldName("property")
				if obj != nil && prop != nil {
					objName := nodeSlice(obj, pf.src)
					propName := nodeSlice(prop, pf.src)
					pfunc.fieldWrites = append(pfunc.fieldWrites, callSite{
						callee: objName + "." + propName,
						line:   line,
					})
					ord++
					pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
						OwnerSymbolID: pfunc.sym.SymbolID,
						StmtOrd:       ord,
						ParentOrd:     parentOrd,
						FactKind:      model.FactFieldWrite,
						StartLine:     line,
						EndLine:       endLine,
						Flags:         flags,
						MetaTag:       propName,
					})
				}
			}
		case "call_expression":
			fnNode := n.ChildByFieldName("function")
			if fnNode != nil && fnNode.Kind() == "import" {
				if args := n.ChildByFieldName("arguments"); args != nil {
					for i := uint(0); i < args.ChildCount(); i++ {
						if arg := args.Child(i); arg != nil && arg.Kind() == "string" {
							if source := unquoteString(nodeSlice(arg, pf.src)); source != "" {
								pf.rawImports = append(pf.rawImports, source)
								pf.imports = append(pf.imports, importSpec{source: source, named: make(map[string]string)})
							}
							break
						}
					}
				}
			}
			callee := extractCalleeText(fnNode, pf.src)
			if callee != "" {
				pfunc.calls = append(pfunc.calls, callSite{callee: callee, line: line})
				ord++
				pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
					OwnerSymbolID: pfunc.sym.SymbolID,
					StmtOrd:       ord,
					ParentOrd:     parentOrd,
					FactKind:      model.FactCallSite,
					StartLine:     line,
					EndLine:       endLine,
					Flags:         flags,
					MetaTag:       callee,
				})
			}
		case "jsx_opening_element", "jsx_self_closing_element":
			if nameNode := n.ChildByFieldName("name"); nameNode != nil {
				tag := nodeSlice(nameNode, pf.src)
				if tag != "" && tag[0] >= 'A' && tag[0] <= 'Z' {
					pfunc.calls = append(pfunc.calls, callSite{callee: tag, line: line})
					ord++
					pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
						OwnerSymbolID: pfunc.sym.SymbolID,
						StmtOrd:       ord,
						ParentOrd:     parentOrd,
						FactKind:      model.FactCallSite,
						StartLine:     line,
						EndLine:       endLine,
						Flags:         flags,
						MetaTag:       tag,
					})
				}
			}
		}

		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i), curOrd, curFlags)
		}
	}
	walk(body, 0, 0)
}

func (pf *parsedFile) extractClassHeritage(clsID string, clsNode *treesitter.Node) {
	line := int(clsNode.StartPosition().Row) + 1
	for i := uint(0); i < clsNode.ChildCount(); i++ {
		ch := clsNode.Child(i)
		if ch == nil || ch.Kind() != "class_heritage" {
			continue
		}
		for j := uint(0); j < ch.ChildCount(); j++ {
			clause := ch.Child(j)
			if clause == nil {
				continue
			}
			switch clause.Kind() {
			case "extends_clause":
				if val := clause.ChildByFieldName("value"); val != nil {
					pf.classHeritage[clsID] = append(pf.classHeritage[clsID], heritageRef{
						kind:       model.EdgeExtends,
						targetName: stripGenericArgs(nodeSlice(val, pf.src)),
						line:       line,
					})
				} else {
					for k := uint(0); k < clause.ChildCount(); k++ {
						sub := clause.Child(k)
						if sub != nil && (sub.Kind() == "identifier" || sub.Kind() == "type_identifier") {
							pf.classHeritage[clsID] = append(pf.classHeritage[clsID], heritageRef{
								kind:       model.EdgeExtends,
								targetName: nodeSlice(sub, pf.src),
								line:       line,
							})
						}
					}
				}
			case "implements_clause":
				for k := uint(0); k < clause.ChildCount(); k++ {
					sub := clause.Child(k)
					if sub != nil && (sub.Kind() == "type_identifier" || sub.Kind() == "identifier" || sub.Kind() == "generic_type") {
						pf.classHeritage[clsID] = append(pf.classHeritage[clsID], heritageRef{
							kind:       model.EdgeImplements,
							targetName: stripGenericArgs(nodeSlice(sub, pf.src)),
							line:       line,
						})
					}
				}
			}
		}
	}
}

func (pf *parsedFile) extractClassMembers(clsName, clsID string, body *treesitter.Node, addSym func(model.Symbol)) {
	for i := uint(0); i < body.ChildCount(); i++ {
		mem := body.Child(i)
		if mem == nil {
			continue
		}
		switch mem.Kind() {
		case "method_definition":
			nameNode := mem.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			mName := nodeSlice(nameNode, pf.src)
			pf.addCallableSymbol(mName, clsName, mem, mem, true, addSym)
		case "public_field_definition", "field_definition", "property_signature":
			nameNode := mem.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			fName := nodeSlice(nameNode, pf.src)
			if val := mem.ChildByFieldName("value"); val != nil && (val.Kind() == "arrow_function" || val.Kind() == "function_expression") {
				pf.addCallableSymbol(fName, clsName, val, mem, true, addSym)
				_ = clsID
				continue
			}
			sl, el, sb, eb := spanOf(mem)
			fPath := clsName + "." + fName
			sym := model.Symbol{
				SymbolID:      pf.makeSymbolID(fPath),
				Language:      pf.langPrefix,
				Kind:          "field",
				LangKind:      "Field",
				Name:          fName,
				SimpleName:    fName,
				QualifiedName: pf.file.Path + ":" + fPath,
				FilePath:      pf.file.Path,
				StartLine:     sl,
				EndLine:       el,
				StartByte:     sb,
				EndByte:       eb,
				Layer:         pf.file.Layer,
				Signature:     firstLineSig(mem, pf.src),
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
			addSym(sym)
			pf.declByName[fPath] = sym
			_ = clsID
		}
	}
}

func (pf *parsedFile) extractInterfaceMembers(ifaceName string, body *treesitter.Node, addSym func(model.Symbol)) {
	for i := uint(0); i < body.ChildCount(); i++ {
		mem := body.Child(i)
		if mem == nil {
			continue
		}
		if mem.Kind() == "property_signature" || mem.Kind() == "method_signature" {
			nameNode := mem.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			mName := nodeSlice(nameNode, pf.src)
			sl, el, sb, eb := spanOf(mem)
			mPath := ifaceName + "." + mName
			kind := "field"
			langKind := "Property"
			if mem.Kind() == "method_signature" {
				kind = "callable"
				langKind = "MethodSignature"
			}
			sym := model.Symbol{
				SymbolID:      pf.makeSymbolID(mPath),
				Language:      pf.langPrefix,
				Kind:          kind,
				LangKind:      langKind,
				Name:          mName,
				SimpleName:    mName,
				QualifiedName: pf.file.Path + ":" + mPath,
				FilePath:      pf.file.Path,
				StartLine:     sl,
				EndLine:       el,
				StartByte:     sb,
				EndByte:       eb,
				Layer:         pf.file.Layer,
				Signature:     firstLineSig(mem, pf.src),
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
			addSym(sym)
			pf.declByName[mPath] = sym
		}
	}
}

func (pf *parsedFile) extractObjectLiteralMethods(objName string, objNode *treesitter.Node, exported bool, addSym func(model.Symbol)) {
	for i := uint(0); i < objNode.ChildCount(); i++ {
		ch := objNode.Child(i)
		if ch == nil {
			continue
		}
		switch ch.Kind() {
		case "method_definition":
			if nameNode := ch.ChildByFieldName("name"); nameNode != nil {
				mName := unquoteString(nodeSlice(nameNode, pf.src))
				if mName != "" {
					pf.addCallableSymbol(mName, objName, ch, ch, exported, addSym)
				}
			}
		case "pair":
			key := ch.ChildByFieldName("key")
			val := ch.ChildByFieldName("value")
			if key != nil && val != nil && (val.Kind() == "arrow_function" || val.Kind() == "function_expression") {
				mName := unquoteString(nodeSlice(key, pf.src))
				if mName != "" {
					pf.addCallableSymbol(mName, objName, val, ch, exported, addSym)
				}
			}
		}
	}
}

func (pf *parsedFile) parseImportStatement(node *treesitter.Node) {
	srcNode := node.ChildByFieldName("source")
	if srcNode == nil {
		return
	}
	source := unquoteString(nodeSlice(srcNode, pf.src))
	if source == "" {
		return
	}
	pf.rawImports = append(pf.rawImports, source)
	imp := importSpec{
		source: source,
		named:  make(map[string]string),
	}
	for i := uint(0); i < node.ChildCount(); i++ {
		ch := node.Child(i)
		if ch == nil || ch.Kind() != "import_clause" {
			continue
		}
		for j := uint(0); j < ch.ChildCount(); j++ {
			sub := ch.Child(j)
			if sub == nil {
				continue
			}
			switch sub.Kind() {
			case "identifier":
				imp.defaultAs = nodeSlice(sub, pf.src)
			case "namespace_import":
				for k := uint(0); k < sub.ChildCount(); k++ {
					id := sub.Child(k)
					if id != nil && id.Kind() == "identifier" {
						imp.nsAs = nodeSlice(id, pf.src)
					}
				}
			case "named_imports":
				for k := uint(0); k < sub.ChildCount(); k++ {
					spec := sub.Child(k)
					if spec == nil || spec.Kind() != "import_specifier" {
						continue
					}
					orig := spec.ChildByFieldName("name")
					alias := spec.ChildByFieldName("alias")
					if orig == nil {
						continue
					}
					origName := nodeSlice(orig, pf.src)
					localName := origName
					if alias != nil {
						localName = nodeSlice(alias, pf.src)
					}
					imp.named[localName] = origName
				}
			}
		}
	}
	pf.imports = append(pf.imports, imp)
}

func (pf *parsedFile) parseExportStatement(node *treesitter.Node, addSym func(model.Symbol)) {
	if decl := node.ChildByFieldName("declaration"); decl != nil {
		pf.extractTopLevelNode(decl, true, node, addSym)
		return
	}
	srcNode := node.ChildByFieldName("source")
	if srcNode != nil {
		source := unquoteString(nodeSlice(srcNode, pf.src))
		if source != "" {
			pf.rawImports = append(pf.rawImports, source)
			re := reexportSpec{
				source: source,
				named:  make(map[string]string),
			}
			hasStar := false
			for i := uint(0); i < node.ChildCount(); i++ {
				ch := node.Child(i)
				if ch == nil {
					continue
				}
				if ch.Kind() == "*" || nodeSlice(ch, pf.src) == "*" {
					hasStar = true
				}
				if ch.Kind() == "export_clause" {
					for j := uint(0); j < ch.ChildCount(); j++ {
						spec := ch.Child(j)
						if spec == nil || spec.Kind() != "export_specifier" {
							continue
						}
						orig := spec.ChildByFieldName("name")
						alias := spec.ChildByFieldName("alias")
						if orig == nil {
							continue
						}
						origName := nodeSlice(orig, pf.src)
						expName := origName
						if alias != nil {
							expName = nodeSlice(alias, pf.src)
						}
						re.named[expName] = origName
					}
				}
			}
			re.star = hasStar
			pf.reexports = append(pf.reexports, re)
		}
		return
	}

	// Local `export { foo, bar as baz }` or `export default foo`.
	isDefault := strings.HasPrefix(strings.TrimSpace(nodeSlice(node, pf.src)), "export default")
	for i := uint(0); i < node.ChildCount(); i++ {
		ch := node.Child(i)
		if ch == nil {
			continue
		}
		if isDefault {
			if ch.Kind() == "function_declaration" || ch.Kind() == "class_declaration" ||
				ch.Kind() == "function_expression" || ch.Kind() == "arrow_function" {
				if nameNode := ch.ChildByFieldName("name"); nameNode != nil {
					pf.defaultExp = nodeSlice(nameNode, pf.src)
				}
				pf.extractTopLevelNode(ch, true, node, addSym)
				return
			}
			if ch.Kind() == "identifier" {
				pf.defaultExp = nodeSlice(ch, pf.src)
				return
			}
		}
		if ch.Kind() == "export_clause" {
			for j := uint(0); j < ch.ChildCount(); j++ {
				spec := ch.Child(j)
				if spec == nil || spec.Kind() != "export_specifier" {
					continue
				}
				orig := spec.ChildByFieldName("name")
				alias := spec.ChildByFieldName("alias")
				if orig == nil {
					continue
				}
				origName := nodeSlice(orig, pf.src)
				expName := origName
				if alias != nil {
					expName = nodeSlice(alias, pf.src)
				}
				pf.exports[expName] = origName
			}
		}
	}
}

func (pf *parsedFile) makeSymbolID(symPath string) string {
	return identity.Format(identity.Parts{
		Lang:       pf.langPrefix,
		ModuleID:   pf.file.Path,
		SymbolPath: symPath,
	})
}

// --- Cross-file import, alias, barrel re-export, and call resolution ---

func resolveFileEdges(
	pf *parsedFile,
	byPath map[string]*parsedFile,
	tsCfg tsscope.TSConfig,
	outsideSyms map[string]model.Symbol,
) []spi.EdgeSpec {
	var edges []spi.EdgeSpec

	inScope := make(map[string]spi.ScopedFile, len(byPath))
	for p, f := range byPath {
		inScope[p] = f.file
	}

	// Map imported local identifier -> target SymbolID (following barrel re-exports).
	importedSym := make(map[string]string)
	importedNS := make(map[string]*parsedFile)

	for _, imp := range pf.imports {
		targetPath := resolveImportPath(pf.file.Path, imp.source, tsCfg, inScope)
		if targetPath == "" {
			if outsideSyms != nil {
				extModSym := ensureOutsideModuleSym(pf.langPrefix, imp.source, outsideSyms)
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: pf.moduleSymID,
					DstSymbolID: extModSym,
					KindID:      model.EdgeImports,
					Line:        1,
					Provenance:  spi.TierASTStructural,
				})
			}
			continue
		}
		targetPF := byPath[targetPath]
		if targetPF == nil {
			continue
		}
		edges = append(edges, spi.EdgeSpec{
			SrcSymbolID: pf.moduleSymID,
			DstSymbolID: targetPF.moduleSymID,
			KindID:      model.EdgeImports,
			Line:        1,
			Provenance:  spi.TierASTStructural,
		})
		if imp.nsAs != "" {
			importedNS[imp.nsAs] = targetPF
		}
		if imp.defaultAs != "" {
			if defSym, ok := resolveExportedSymbol(targetPF, "default", byPath, tsCfg, inScope, map[string]bool{}); ok {
				importedSym[imp.defaultAs] = defSym.SymbolID
			}
		}
		for localName, origName := range imp.named {
			if targetSym, ok := resolveExportedSymbol(targetPF, origName, byPath, tsCfg, inScope, map[string]bool{}); ok {
				importedSym[localName] = targetSym.SymbolID
			}
		}
	}

	// Barrel re-exports: emit EdgeExports(DispatchKind="re_exports") + EdgeImports.
	for _, re := range pf.reexports {
		targetPath := resolveImportPath(pf.file.Path, re.source, tsCfg, inScope)
		if targetPath == "" {
			continue
		}
		targetPF := byPath[targetPath]
		if targetPF == nil {
			continue
		}
		edges = append(edges,
			spi.EdgeSpec{
				SrcSymbolID:  pf.moduleSymID,
				DstSymbolID:  targetPF.moduleSymID,
				KindID:       model.EdgeImports,
				Line:         1,
				Provenance:   spi.TierASTStructural,
				DispatchKind: "re_exports",
			},
			spi.EdgeSpec{
				SrcSymbolID:  pf.moduleSymID,
				DstSymbolID:  targetPF.moduleSymID,
				KindID:       model.EdgeExports,
				Line:         1,
				Provenance:   spi.TierASTStructural,
				DispatchKind: "re_exports",
			},
		)
		if !re.star {
			for expName, origName := range re.named {
				if targetSym, ok := resolveExportedSymbol(targetPF, origName, byPath, tsCfg, inScope, map[string]bool{}); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  pf.moduleSymID,
						DstSymbolID:  targetSym.SymbolID,
						KindID:       model.EdgeExports,
						Line:         1,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "re_exports:" + expName,
					})
				}
			}
		} else {
			for expName := range targetPF.exports {
				if targetSym, ok := resolveExportedSymbol(targetPF, expName, byPath, tsCfg, inScope, map[string]bool{}); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  pf.moduleSymID,
						DstSymbolID:  targetSym.SymbolID,
						KindID:       model.EdgeExports,
						Line:         1,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "re_exports:" + expName,
					})
				}
			}
		}
	}

	// Containment edges from module to top-level symbols.
	for _, sym := range pf.symbols {
		if sym.SymbolID == pf.moduleSymID {
			continue
		}
		edges = append(edges, spi.EdgeSpec{
			SrcSymbolID: pf.moduleSymID,
			DstSymbolID: sym.SymbolID,
			KindID:      model.EdgeContains,
			Line:        sym.StartLine,
			Provenance:  spi.TierASTStructural,
		})
	}

	// Class heritage edges (extends / implements).
	for clsID, refs := range pf.classHeritage {
		for _, h := range refs {
			dstID := ""
			if localSym, ok := pf.declByName[h.targetName]; ok {
				dstID = localSym.SymbolID
			} else if impID, ok := importedSym[h.targetName]; ok {
				dstID = impID
			}
			if dstID != "" {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: clsID,
					DstSymbolID: dstID,
					KindID:      h.kind,
					Line:        h.line,
					Provenance:  spi.TierASTStructural,
				})
			}
		}
	}

	// Resolve calls and field writes inside functions/methods.
	for _, fn := range pf.functions {
		clsPrefix := ""
		if idx := strings.IndexByte(fn.sym.QualifiedName, ':'); idx >= 0 {
			symPath := fn.sym.QualifiedName[idx+1:]
			if dot := strings.LastIndexByte(symPath, '.'); dot > 0 {
				clsPrefix = symPath[:dot]
			}
		}

		for _, fw := range fn.fieldWrites {
			parts := strings.SplitN(fw.callee, ".", 2)
			if len(parts) != 2 {
				continue
			}
			recv, field := parts[0], parts[1]
			if recv == "this" && clsPrefix != "" {
				if fieldSym, ok := pf.declByName[clsPrefix+"."+field]; ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID: fn.sym.SymbolID,
						DstSymbolID: fieldSym.SymbolID,
						KindID:      model.EdgeWritesField,
						Line:        fw.line,
						Provenance:  spi.TierASTStructural,
					})
				}
			} else if clsName, ok := fn.varTypes[recv]; ok {
				if fieldSym, ok := findSymbolInFileOrImports(clsName+"."+field, pf, importedSym, byPath); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID: fn.sym.SymbolID,
						DstSymbolID: fieldSym,
						KindID:      model.EdgeWritesField,
						Line:        fw.line,
						Provenance:  spi.TierASTStructural,
					})
				}
			}
		}

		for _, cs := range fn.calls {
			dstID := resolveCallTarget(cs.callee, clsPrefix, fn, pf, importedSym, importedNS, byPath, tsCfg, inScope)
			if dstID != "" {
				fn.callTargetsByLineAndName[fmt.Sprintf("%d|%s", cs.line, cs.callee)] = dstID
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: fn.sym.SymbolID,
					DstSymbolID: dstID,
					KindID:      model.EdgeCalls,
					Line:        cs.line,
					Provenance:  spi.TierASTStructural,
				})
			}
		}
	}

	return dedupSortEdges(edges)
}

func resolveCallTarget(
	callee string,
	clsPrefix string,
	fn *parsedFunc,
	pf *parsedFile,
	importedSym map[string]string,
	importedNS map[string]*parsedFile,
	byPath map[string]*parsedFile,
	tsCfg tsscope.TSConfig,
	inScope map[string]spi.ScopedFile,
) string {
	if !strings.Contains(callee, ".") {
		if localSym, ok := pf.declByName[callee]; ok {
			return localSym.SymbolID
		}
		if id, ok := importedSym[callee]; ok {
			return id
		}
		return ""
	}
	parts := strings.SplitN(callee, ".", 2)
	recv, meth := parts[0], parts[1]
	if recv == "this" && clsPrefix != "" {
		if s, ok := pf.declByName[clsPrefix+"."+meth]; ok {
			return s.SymbolID
		}
	}
	if nsPF, ok := importedNS[recv]; ok {
		if sym, ok := resolveExportedSymbol(nsPF, meth, byPath, tsCfg, inScope, map[string]bool{}); ok {
			return sym.SymbolID
		}
	}
	if clsName, ok := fn.varTypes[recv]; ok {
		if id, ok := findSymbolInFileOrImports(clsName+"."+meth, pf, importedSym, byPath); ok {
			return id
		}
	}
	if s, ok := pf.declByName[callee]; ok {
		return s.SymbolID
	}
	return ""
}

func findSymbolInFileOrImports(
	memberPath string,
	pf *parsedFile,
	importedSym map[string]string,
	byPath map[string]*parsedFile,
) (string, bool) {
	if s, ok := pf.declByName[memberPath]; ok {
		return s.SymbolID, true
	}
	dot := strings.IndexByte(memberPath, '.')
	if dot <= 0 {
		return "", false
	}
	clsName := memberPath[:dot]
	methName := memberPath[dot+1:]
	if clsID, ok := importedSym[clsName]; ok {
		if parts, err := identity.Parse(clsID); err == nil {
			if targetPF := byPath[parts.ModuleID]; targetPF != nil {
				if s, ok := targetPF.declByName[clsName+"."+methName]; ok {
					return s.SymbolID, true
				}
			}
		}
	}
	return "", false
}

func resolveExportedSymbol(
	pf *parsedFile,
	exportName string,
	byPath map[string]*parsedFile,
	tsCfg tsscope.TSConfig,
	inScope map[string]spi.ScopedFile,
	visited map[string]bool,
) (model.Symbol, bool) {
	if pf == nil {
		return model.Symbol{}, false
	}
	visitKey := pf.file.Path + ":" + exportName
	if visited[visitKey] {
		return model.Symbol{}, false
	}
	visited[visitKey] = true

	if exportName == "default" && pf.defaultExp != "" {
		if s, ok := pf.declByName[pf.defaultExp]; ok {
			return s, true
		}
	}
	if localName, ok := pf.exports[exportName]; ok {
		if s, ok := pf.declByName[localName]; ok {
			return s, true
		}
	}

	for _, re := range pf.reexports {
		targetPath := resolveImportPath(pf.file.Path, re.source, tsCfg, inScope)
		if targetPath == "" {
			continue
		}
		targetPF := byPath[targetPath]
		if targetPF == nil {
			continue
		}
		if !re.star {
			if origName, ok := re.named[exportName]; ok {
				if s, ok := resolveExportedSymbol(targetPF, origName, byPath, tsCfg, inScope, visited); ok {
					return s, true
				}
			}
		} else {
			if s, ok := resolveExportedSymbol(targetPF, exportName, byPath, tsCfg, inScope, visited); ok {
				return s, true
			}
		}
	}
	return model.Symbol{}, false
}

// resolveImportPath resolves relative imports (`./user`, `../client`) and
// tsconfig.json `baseUrl` / `paths` aliases (`@api/user`) to a file path in scope.
func resolveImportPath(
	fromRel string,
	specifier string,
	tsCfg tsscope.TSConfig,
	inScope map[string]spi.ScopedFile,
) string {
	specifier = strings.TrimSpace(specifier)
	if specifier == "" {
		return ""
	}

	var candidates []string
	if strings.HasPrefix(specifier, "./") || strings.HasPrefix(specifier, "../") || specifier == "." || specifier == ".." {
		base := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(fromRel), specifier)))
		candidates = append(candidates, base)
	} else {
		// Check tsconfig.json paths aliases (e.g. "@api/*" -> ["src/api/*"]).
		baseDir := filepath.ToSlash(filepath.Clean(tsCfg.CompilerOptions.BaseURL))
		if baseDir == "." {
			baseDir = ""
		}
		for pattern, targets := range tsCfg.CompilerOptions.Paths {
			if matched, starVal := matchAliasPattern(pattern, specifier); matched {
				for _, tgt := range targets {
					replaced := strings.ReplaceAll(tgt, "*", starVal)
					if baseDir != "" && !strings.HasPrefix(replaced, baseDir+"/") {
						replaced = filepath.ToSlash(filepath.Clean(filepath.Join(baseDir, replaced)))
					} else {
						replaced = filepath.ToSlash(filepath.Clean(replaced))
					}
					candidates = append(candidates, replaced)
				}
			}
		}
		if baseDir != "" {
			candidates = append(candidates, filepath.ToSlash(filepath.Clean(filepath.Join(baseDir, specifier))))
		}
	}

	exts := []string{
		"", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs",
		"/index.ts", "/index.tsx", "/index.mts", "/index.cts", "/index.js", "/index.jsx", "/index.mjs", "/index.cjs",
	}
	for _, cand := range candidates {
		cand = strings.TrimPrefix(cand, "./")
		// Support ESM TS imports ending in .js pointing to .ts source.
		if strings.HasSuffix(cand, ".js") {
			tsCand := strings.TrimSuffix(cand, ".js") + ".ts"
			if _, ok := inScope[tsCand]; ok {
				return tsCand
			}
		}
		for _, ext := range exts {
			p := cand + ext
			if _, ok := inScope[p]; ok {
				return p
			}
		}
	}
	return ""
}

func matchAliasPattern(pattern, specifier string) (bool, string) {
	if idx := strings.IndexByte(pattern, '*'); idx >= 0 {
		prefix := pattern[:idx]
		suffix := pattern[idx+1:]
		if strings.HasPrefix(specifier, prefix) && strings.HasSuffix(specifier, suffix) && len(specifier) >= len(prefix)+len(suffix) {
			return true, specifier[len(prefix) : len(specifier)-len(suffix)]
		}
		return false, ""
	}
	return pattern == specifier, ""
}

func buildAsyncIndex(files []*parsedFile) asyncIndex {
	idx := asyncIndex{
		bySymbolID: make(map[string]bool),
		bySimple:   make(map[string]bool),
	}
	for _, pf := range files {
		for _, fn := range pf.functions {
			if fn.isAsync || fn.returnsPromise {
				idx.bySymbolID[fn.sym.SymbolID] = true
				idx.bySimple[fn.sym.SimpleName] = true
			}
		}
	}
	return idx
}

func ensureOutsideModuleSym(lang, pkg string, outside map[string]model.Symbol) string {
	if lang == "" {
		lang = identity.LangTS
	}
	id := identity.Format(identity.Parts{
		Lang:       lang,
		ModuleID:   strings.ReplaceAll(pkg, ":", "_"),
		SymbolPath: "<external>",
	})
	if _, exists := outside[id]; !exists {
		outside[id] = model.Symbol{
			SymbolID:      id,
			Language:      lang,
			Kind:          "module",
			LangKind:      "ExternalPackage",
			Name:          pkg,
			SimpleName:    pkg,
			QualifiedName: pkg,
			Layer:         model.LayerOutside,
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		}
	}
	return id
}

// --- CommonJS require(...) & module.exports support ---

func (pf *parsedFile) parseRequireDeclarator(nameNode, valNode *treesitter.Node) bool {
	// Direct `const foo = require("./bar")` or `const { a, b: c } = require("./bar")`
	if source := pf.extractRequireSource(valNode); source != "" {
		pf.rawImports = append(pf.rawImports, source)
		imp := importSpec{
			source: source,
			named:  make(map[string]string),
		}
		switch nameNode.Kind() {
		case "identifier":
			ident := nodeSlice(nameNode, pf.src)
			imp.defaultAs = ident
			imp.nsAs = ident
		case "object_pattern":
			pf.collectRequireDestructure(nameNode, imp.named)
		}
		pf.imports = append(pf.imports, imp)
		return true
	}

	// Member `const foo = require("./bar").foo`
	if valNode.Kind() == "member_expression" && nameNode.Kind() == "identifier" {
		obj := valNode.ChildByFieldName("object")
		prop := valNode.ChildByFieldName("property")
		if source := pf.extractRequireSource(obj); source != "" && prop != nil {
			pf.rawImports = append(pf.rawImports, source)
			pf.imports = append(pf.imports, importSpec{
				source: source,
				named: map[string]string{
					nodeSlice(nameNode, pf.src): nodeSlice(prop, pf.src),
				},
			})
			return true
		}
	}
	return false
}

func (pf *parsedFile) collectRequireDestructure(pat *treesitter.Node, named map[string]string) {
	for i := uint(0); i < pat.ChildCount(); i++ {
		ch := pat.Child(i)
		if ch == nil {
			continue
		}
		switch ch.Kind() {
		case "shorthand_property_identifier_pattern":
			name := nodeSlice(ch, pf.src)
			if name != "" {
				named[name] = name
			}
		case "pair_pattern":
			key := ch.ChildByFieldName("key")
			val := ch.ChildByFieldName("value")
			if key != nil && val != nil && val.Kind() == "identifier" {
				named[nodeSlice(val, pf.src)] = unquoteString(nodeSlice(key, pf.src))
			}
		}
	}
}

func (pf *parsedFile) extractRequireSource(n *treesitter.Node) string {
	if n == nil || n.Kind() != "call_expression" {
		return ""
	}
	fn := n.ChildByFieldName("function")
	if fn == nil || fn.Kind() != "identifier" || nodeSlice(fn, pf.src) != "require" {
		return ""
	}
	args := n.ChildByFieldName("arguments")
	if args == nil {
		return ""
	}
	for i := uint(0); i < args.ChildCount(); i++ {
		arg := args.Child(i)
		if arg != nil && arg.Kind() == "string" {
			return unquoteString(nodeSlice(arg, pf.src))
		}
	}
	return ""
}

func (pf *parsedFile) parseCommonJSStatement(stmt *treesitter.Node, addSym func(model.Symbol)) {
	for i := uint(0); i < stmt.ChildCount(); i++ {
		expr := stmt.Child(i)
		if expr == nil {
			continue
		}
		if expr.Kind() == "call_expression" {
			if source := pf.extractRequireSource(expr); source != "" {
				pf.rawImports = append(pf.rawImports, source)
				pf.imports = append(pf.imports, importSpec{source: source, named: make(map[string]string)})
			}
			continue
		}
		if expr.Kind() != "assignment_expression" {
			continue
		}
		left := expr.ChildByFieldName("left")
		right := expr.ChildByFieldName("right")
		if left == nil || right == nil {
			continue
		}
		leftText := strings.TrimSpace(nodeSlice(left, pf.src))
		switch {
		case leftText == "module.exports":
			pf.parseCommonJSModuleExports(expr, right, addSym)
		case strings.HasPrefix(leftText, "module.exports."):
			expName := strings.TrimPrefix(leftText, "module.exports.")
			if expName != "" && !strings.Contains(expName, ".") {
				pf.bindCommonJSNamedExport(expName, expr, right, addSym)
			}
		case strings.HasPrefix(leftText, "exports."):
			expName := strings.TrimPrefix(leftText, "exports.")
			if expName != "" && !strings.Contains(expName, ".") {
				pf.bindCommonJSNamedExport(expName, expr, right, addSym)
			}
		}
	}
}

func (pf *parsedFile) parseCommonJSModuleExports(spanNode, right *treesitter.Node, addSym func(model.Symbol)) {
	switch right.Kind() {
	case "identifier":
		ident := nodeSlice(right, pf.src)
		if ident != "" {
			pf.defaultExp = ident
			pf.exports[ident] = ident
		}
	case "object":
		for i := uint(0); i < right.ChildCount(); i++ {
			ch := right.Child(i)
			if ch == nil {
				continue
			}
			switch ch.Kind() {
			case "shorthand_property_identifier":
				name := nodeSlice(ch, pf.src)
				if name != "" {
					pf.exports[name] = name
				}
			case "method_definition":
				if nameNode := ch.ChildByFieldName("name"); nameNode != nil {
					mName := unquoteString(nodeSlice(nameNode, pf.src))
					if mName != "" {
						pf.addCallableSymbol(mName, "", ch, ch, true, addSym)
						pf.exports[mName] = mName
					}
				}
			case "pair":
				key := ch.ChildByFieldName("key")
				val := ch.ChildByFieldName("value")
				if key == nil || val == nil {
					continue
				}
				kName := unquoteString(nodeSlice(key, pf.src))
				if kName != "" {
					pf.bindCommonJSNamedExport(kName, ch, val, addSym)
				}
			}
		}
	case "function_expression", "arrow_function":
		expName := "default"
		if nameNode := right.ChildByFieldName("name"); nameNode != nil {
			if n := nodeSlice(nameNode, pf.src); n != "" {
				expName = n
			}
		}
		pf.addCallableSymbol(expName, "", right, spanNode, true, addSym)
		pf.defaultExp = expName
		pf.exports[expName] = expName
	}
}

func (pf *parsedFile) bindCommonJSNamedExport(expName string, spanNode, val *treesitter.Node, addSym func(model.Symbol)) {
	switch val.Kind() {
	case "identifier":
		if localName := nodeSlice(val, pf.src); localName != "" {
			pf.exports[expName] = localName
		}
	case "function_expression", "arrow_function":
		pf.addCallableSymbol(expName, "", val, spanNode, true, addSym)
		pf.exports[expName] = expName
	}
}

// --- Optional Live LSP Tier-B Enrichment ---

func (f *Frontend) enrichWithLSP(
	ctx context.Context,
	scope spi.BuildScope,
	parsedList []*parsedFile,
	rawByPath map[string][]byte,
	changedSet map[string]bool,
	symSet map[string]model.Symbol,
) {
	client, err := f.lspRouter.Session(ctx, f.Language(), scope.Root)
	if err != nil {
		return
	}

	lspCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	uriByRel := make(map[string]string, len(parsedList))
	for _, pf := range parsedList {
		absPath := pf.file.AbsPath
		if absPath == "" {
			absPath = filepath.Join(scope.Root, filepath.FromSlash(pf.file.Path))
		}
		if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
			absPath = resolved
		}
		uri := lspbridge.PathToURI(absPath)
		uriByRel[pf.file.Path] = uri
		_ = client.DidOpen(lspCtx, uri, lspLanguageID(pf.file.Path, f.Language()), 1, string(rawByPath[pf.file.Path]))
	}

	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		docSyms, err := client.DocumentSymbol(lspCtx, uriByRel[pf.file.Path])
		if err != nil || len(docSyms) == 0 {
			continue
		}
		upgradeTSSymbolsFromLSP(symSet, pf.file.Path, docSyms)
	}
}

func lspLanguageID(relPath, lang string) string {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".tsx":
		return "typescriptreact"
	case ".jsx":
		return "javascriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".ts", ".mts", ".cts":
		return "typescript"
	default:
		if lang == identity.LangJS {
			return "javascript"
		}
		return "typescript"
	}
}

func upgradeTSSymbolsFromLSP(symSet map[string]model.Symbol, relPath string, docSyms []lspbridge.DocumentSymbol) {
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

// --- AST / CST helpers ---

func grammarForPath(path string) (grammar, langPrefix string) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".tsx":
		return "tsx", identity.LangTS
	case ".jsx":
		return "jsx", identity.LangJS
	case ".js", ".mjs", ".cjs":
		return "js", identity.LangJS
	default:
		return "ts", identity.LangTS
	}
}

func isMinifiedOnly(path string, content []byte) bool {
	low := strings.ToLower(path)
	if strings.HasSuffix(low, ".min.js") || strings.HasSuffix(low, ".bundle.js") || strings.HasSuffix(low, ".d.ts") {
		return true
	}
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			if i-start > treesitter.MinifiedLineBytes {
				return true
			}
			start = i + 1
		}
	}
	return len(content)-start > treesitter.MinifiedLineBytes
}

func isFunctionNodeKind(kind string) bool {
	switch kind {
	case "function_declaration", "generator_function_declaration", "arrow_function", "function_expression", "method_definition":
		return true
	default:
		return false
	}
}

func hasAsyncModifier(fnNode *treesitter.Node, src []byte) bool {
	for i := uint(0); i < fnNode.ChildCount(); i++ {
		ch := fnNode.Child(i)
		if ch == nil {
			continue
		}
		if ch.Kind() == "async" || (!ch.IsNamed() && nodeSlice(ch, src) == "async") {
			return true
		}
		if ch.Kind() == "formal_parameters" || ch.Kind() == "statement_block" {
			break
		}
	}
	return false
}

func extractParamsAndTypes(fnNode *treesitter.Node, src []byte) ([]string, map[string]string) {
	var params []string
	varTypes := make(map[string]string)
	pnode := fnNode.ChildByFieldName("parameters")
	if pnode == nil {
		if p := fnNode.ChildByFieldName("parameter"); p != nil {
			params = append(params, nodeSlice(p, src))
		}
		return params, varTypes
	}
	for i := uint(0); i < pnode.ChildCount(); i++ {
		ch := pnode.Child(i)
		if ch == nil {
			continue
		}
		switch ch.Kind() {
		case "required_parameter", "optional_parameter":
			pat := ch.ChildByFieldName("pattern")
			typ := ch.ChildByFieldName("type")
			if pat != nil && pat.Kind() == "identifier" {
				pname := nodeSlice(pat, src)
				params = append(params, pname)
				if typ != nil {
					tname := strings.TrimSpace(strings.TrimPrefix(nodeSlice(typ, src), ":"))
					tname = stripGenericArgs(tname)
					if tname != "" {
						varTypes[pname] = tname
					}
				}
			}
		case "identifier":
			params = append(params, nodeSlice(ch, src))
		}
	}
	return params, varTypes
}

func extractCalleeText(n *treesitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	switch n.Kind() {
	case "identifier", "this", "super":
		return nodeSlice(n, src)
	case "member_expression":
		obj := extractCalleeText(n.ChildByFieldName("object"), src)
		prop := n.ChildByFieldName("property")
		if obj != "" && prop != nil {
			return obj + "." + nodeSlice(prop, src)
		}
		if prop != nil {
			return nodeSlice(prop, src)
		}
	}
	return ""
}

func spanOf(n *treesitter.Node) (startLine, endLine, startByte, endByte int) {
	if n == nil {
		return 1, 1, 0, 0
	}
	return int(n.StartPosition().Row) + 1, int(n.EndPosition().Row) + 1, int(n.StartByte()), int(n.EndByte())
}

func nodeSlice(n *treesitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	a, b := int(n.StartByte()), int(n.EndByte())
	if a < 0 || b > len(src) || a > b {
		return ""
	}
	return string(src[a:b])
}

func firstLineSig(n *treesitter.Node, src []byte) string {
	txt := strings.TrimSpace(nodeSlice(n, src))
	if nl := strings.IndexByte(txt, '\n'); nl >= 0 {
		txt = strings.TrimSpace(txt[:nl])
	}
	return strings.TrimSpace(strings.TrimSuffix(txt, "{"))
}

func stripGenericArgs(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '<'); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func unquoteString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '`' && s[len(s)-1] == '`')) {
		return s[1 : len(s)-1]
	}
	return s
}

func visibilityStr(exported bool) string {
	if exported {
		return "public"
	}
	return "internal"
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := 1
	for _, c := range b {
		if c == '\n' {
			n++
		}
	}
	return n
}

func readScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func dedupSortEdges(edges []spi.EdgeSpec) []spi.EdgeSpec {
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
