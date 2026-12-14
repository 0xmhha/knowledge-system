// Package python implements the Python SPI LanguageFrontend, OnDemandAnalyzer,
// and LanguageVerifier featuring an indentation-aware structural parser, C3 MRO
// inheritance linearization, decorator binding, deterministic async/security
// rules, and optional SCIP/LSP Tier-B enrichment.
package python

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

	"github.com/0xmhha/knowledge-system/pkg/analysis/cfg"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	pyscope "github.com/0xmhha/knowledge-system/pkg/scope/python"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

var (
	pyDefRe   = regexp.MustCompile(`^(async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\((.*)\)\s*(?:->\s*([^:]+))?:`)
	pyClassRe = regexp.MustCompile(`^class\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:\((.*)\))?\s*:`)
)

// Option configures a Python Frontend.
type Option func(*Frontend)

// WithLSPRouter injects a shared lspbridge.Router (e.g., from toolchain.Pool).
// The caller retains ownership; Frontend.Close will not close it.
func WithLSPRouter(r *lspbridge.Router) Option {
	return func(f *Frontend) {
		if r != nil {
			f.lspRouter = r
			f.ownsRouter = false
		}
	}
}

// Frontend implements spi.LanguageFrontend and spi.OnDemandAnalyzer for Python.
type Frontend struct {
	lspRouter  *lspbridge.Router
	ownsRouter bool
}

// NewFrontend returns a Python LanguageFrontend with LSP enrichment disabled by
// default; pass WithLSPRouter to opt into an external language server.
func NewFrontend(opts ...Option) *Frontend {
	f := &Frontend{}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.lspRouter == nil {
		f.lspRouter = lspbridge.NewDisabledRouter()
		f.ownsRouter = true
	}
	return f
}

// Close releases any owned LSP sessions held by the router (implementing io.Closer).
func (f *Frontend) Close() error {
	if f != nil && f.lspRouter != nil && f.ownsRouter {
		return f.lspRouter.Close()
	}
	return nil
}

// Language returns "py".
func (*Frontend) Language() string {
	return identity.LangPython
}

// Extensions returns [".py", ".pyi"].
func (*Frontend) Extensions() []string {
	return []string{".py", ".pyi"}
}

// ExtractFast parses a single Python source file via the indentation-aware
// structural parser and returns a Tier-A FastUnit.
func (*Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/python: empty file path")
	}

	pf := parsePythonFile(file, content, false)
	localByPath := map[string]*parsedPyFile{pf.file.Path: pf}
	localByMod := map[string]*parsedPyFile{pf.dottedMod: pf}
	edges := resolvePythonFileEdges(pf, localByPath, localByMod, nil, nil, nil, nil)

	return spi.FastUnit{
		File:           file,
		Package:        pf.dottedMod,
		Imports:        pf.rawImportMods,
		Symbols:        pf.symbols,
		Edges:          edges,
		StmtFacts:      pf.stmtFacts,
		UnresolvedRefs: pf.unresolved,
	}, nil
}

// Dependencies returns file -> imported local Python module file paths in scope.
func (*Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hasSrcLayout := detectSrcLayout(scope)
	modToPath := make(map[string]string, len(scope.Files))
	for _, sf := range scope.Files {
		rel := filepath.ToSlash(sf.Path)
		mod := sf.Package
		if mod == "" {
			mod = pyscope.DottedModuleName(rel, hasSrcLayout)
		}
		modToPath[mod] = rel
	}

	deps := make(map[string][]string, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := filepath.ToSlash(sf.Path)
		content, err := readPyScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		pf := parsePythonFile(sf, content, hasSrcLayout)
		seen := make(map[string]bool)
		var out []string
		for _, mod := range pf.rawImportMods {
			resolvedMod := resolveRelativeModule(pf.dottedMod, pf.file.Path, mod)
			if p, ok := modToPath[resolvedMod]; ok && p != rel && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		// Also resolve `from pkg.mod import submod` where `pkg.mod.submod` is a module file.
		for _, target := range pf.imports {
			if dot := strings.LastIndexByte(target, '.'); dot > 0 {
				modPart := target
				if p, ok := modToPath[modPart]; ok && p != rel && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
				pkgPart := target[:dot]
				if p, ok := modToPath[pkgPart]; ok && p != rel && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
		sort.Strings(out)
		deps[rel] = out
	}
	return deps, nil
}

// EnrichSemantic performs project-wide import binding, C3 MRO linearization,
// decorator binding, async/taint static analysis, and optional SCIP/LSP Tier-B
// enrichment.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}

	hasSrcLayout := detectSrcLayout(scope)
	parsedList := make([]*parsedPyFile, 0, len(scope.Files))
	byPath := make(map[string]*parsedPyFile, len(scope.Files))
	byMod := make(map[string]*parsedPyFile, len(scope.Files))
	rawByPath := make(map[string][]byte, len(scope.Files))

	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return spi.SemanticUnit{}, err
		}
		content, err := readPyScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/python: read %s: %w", sf.Path, err)
		}
		pf := parsePythonFile(sf, content, hasSrcLayout)
		parsedList = append(parsedList, pf)
		byPath[pf.file.Path] = pf
		byMod[pf.dottedMod] = pf
		rawByPath[pf.file.Path] = content
	}

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}

	// Build project-wide class bases & methods map for C3 MRO linearization.
	classInfoByKey := make(map[string]*parsedPyClass)
	classMethods := make(map[string]map[string]model.Symbol)
	basesOf := make(map[string][]string)
	for _, pf := range parsedList {
		for _, cls := range pf.classes {
			clsKey := cls.sym.SymbolID
			classInfoByKey[clsKey] = cls
			methMap := make(map[string]model.Symbol)
			for _, m := range cls.methods {
				methMap[m.sym.SimpleName] = m.sym
			}
			classMethods[clsKey] = methMap
		}
	}
	for _, pf := range parsedList {
		for _, cls := range pf.classes {
			var resolvedBases []string
			for _, baseExpr := range cls.bases {
				if baseSymID, ok := resolveClassName(baseExpr, pf, byMod); ok {
					resolvedBases = append(resolvedBases, baseSymID)
				}
			}
			basesOf[cls.sym.SymbolID] = resolvedBases
		}
	}
	mroByClass := ComputeC3MRO(basesOf)

	// Optional Tier-B SCIP overlay if <root>/index.scip exists.
	var scipUnit *spi.SemanticUnit
	scipPath := filepath.Join(scope.Root, "index.scip")
	if info, err := os.Lstat(scipPath); err == nil && info.Mode().IsRegular() {
		if u, err := scipbridge.ImportSCIPFile(scipPath, scope); err == nil {
			scipUnit = &u
		}
	}

	unit := spi.SemanticUnit{
		Language:     identity.LangPython,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	symSet := make(map[string]model.Symbol)
	outsideSyms := make(map[string]model.Symbol)
	pkgSet := make(map[string]bool)
	var allEdges []spi.EdgeSpec

	for _, pf := range parsedList {
		pkgSet[pf.dottedMod] = true
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		for _, s := range pf.symbols {
			symSet[s.SymbolID] = s
		}
		edges := resolvePythonFileEdges(pf, byPath, byMod, mroByClass, classMethods, classInfoByKey, outsideSyms)
		allEdges = append(allEdges, edges...)
		unit.StmtFacts = append(unit.StmtFacts, pf.stmtFacts...)
		unit.UnresolvedRefs = append(unit.UnresolvedRefs, pf.unresolved...)
	}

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

	// Optional live LSP Tier-B enrichment (degrades gracefully when unavailable).
	if f.lspRouter != nil && scope.Root != "" && len(parsedList) > 0 {
		f.enrichWithLSP(ctx, scope, parsedList, rawByPath, changedSet, symSet)
	}

	unit.Findings = runPythonRules(parsedList, changedSet)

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

	unit.Edges = dedupSortPyEdges(allEdges)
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

// BuildCFG builds an intraprocedural CFG for a Python function/method snippet.
func (*Frontend) BuildCFG(src []byte, startLine int) (*spi.CFG, error) {
	return cfg.BuildStructuralCFG("py", src, startLine)
}

// ReachingDefs computes intraprocedural reaching definitions on c.
func (*Frontend) ReachingDefs(c *spi.CFG) (*spi.DefUseResult, error) {
	return cfg.ReachingDefs(c), nil
}

// AnalyzeSafetyLiveness runs deterministic Python rules on src.
func (*Frontend) AnalyzeSafetyLiveness(ctx context.Context, sym spi.SymbolRef, src []byte, _ []spi.StmtFact) ([]spi.DiagnosticFinding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sf := spi.ScopedFile{
		Path:     sym.FilePath,
		Language: identity.LangPython,
		Layer:    model.LayerProduction,
	}
	if sf.Path == "" {
		sf.Path = "snippet.py"
	}
	pf := parsePythonFile(sf, src, false)
	findings := runPythonRules([]*parsedPyFile{pf}, nil)
	if sym.StartLine > 1 {
		for i := range findings {
			findings[i].FileLine += sym.StartLine - 1
		}
	}
	return findings, nil
}

// --- LanguageVerifier ---

// Verifier implements spi.LanguageVerifier for Python.
type Verifier struct {
	fe *Frontend
}

// NewVerifier returns a Python LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewFrontend(opts...)}
}

// Language returns "py".
func (*Verifier) Language() string {
	return identity.LangPython
}

// Close releases resources owned by the underlying Frontend.
func (v *Verifier) Close() error {
	if v == nil || v.fe == nil {
		return nil
	}
	return v.fe.Close()
}

func (f *Frontend) enrichWithLSP(
	ctx context.Context,
	scope spi.BuildScope,
	parsedList []*parsedPyFile,
	rawByPath map[string][]byte,
	changedSet map[string]bool,
	symSet map[string]model.Symbol,
) {
	client, err := f.lspRouter.Session(ctx, identity.LangPython, scope.Root)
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
		_ = client.DidOpen(lspCtx, uri, "python", 1, string(rawByPath[pf.file.Path]))
	}

	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		docSyms, err := client.DocumentSymbol(lspCtx, uriByRel[pf.file.Path])
		if err != nil || len(docSyms) == 0 {
			continue
		}
		upgradePySymbolsFromLSP(symSet, pf.file.Path, docSyms)
	}
}

func upgradePySymbolsFromLSP(symSet map[string]model.Symbol, relPath string, docSyms []lspbridge.DocumentSymbol) {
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

// ComputeTruth independently parses scope and yields TruthFacts for declarations
// and resolved static/MRO calls.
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

// --- Indentation-aware Python Structural Parser ---

type pyLine struct {
	line      int
	endLine   int
	indent    int
	text      string
	byteStart int
	byteEnd   int
}

type pyDecorator struct {
	expr string
	line int
}

type pyStmt struct {
	line int
	text string
}

type parsedPyFunc struct {
	sym        model.Symbol
	ownerClass string // SymbolID if method
	className  string
	isAsync    bool
	params     []string
	paramTypes map[string]string
	varTypes   map[string]string
	decorators []pyDecorator
	stmts      []pyStmt
	calls      []struct {
		callee string
		line   int
	}
	fieldWrites []struct {
		field string
		line  int
	}
}

type parsedPyClass struct {
	sym        model.Symbol
	bases      []string
	decorators []pyDecorator
	methods    []*parsedPyFunc
	fields     []model.Symbol
}

type parsedPyFile struct {
	file          spi.ScopedFile
	dottedMod     string
	moduleSymID   string
	symbols       []model.Symbol
	declByName    map[string]model.Symbol
	imports       map[string]string // localName -> target (mod.sym or mod)
	rawImportMods []string          // imported module names
	classes       []*parsedPyClass
	functions     []*parsedPyFunc
	stmtFacts     []spi.StmtFactSpec
	unresolved    []spi.UnresolvedRefSpec
}

func parsePythonFile(sf spi.ScopedFile, content []byte, stripSrc bool) *parsedPyFile {
	rel := filepath.ToSlash(sf.Path)
	sf.Path = rel
	if sf.Layer == "" {
		sf.Layer = model.LayerProduction
	}
	dotted := sf.Package
	if dotted == "" {
		dotted = pyscope.DottedModuleName(rel, stripSrc)
	}

	modSymID := identity.Format(identity.Parts{
		Lang:       identity.LangPython,
		ModuleID:   dotted,
		SymbolPath: rel,
	})

	lines := lexPythonLogicalLines(content)
	totalLines := countLines(content)
	if totalLines == 0 {
		totalLines = 1
	}

	pf := &parsedPyFile{
		file:        sf,
		dottedMod:   dotted,
		moduleSymID: modSymID,
		declByName:  make(map[string]model.Symbol),
		imports:     make(map[string]string),
	}
	pf.symbols = append(pf.symbols, model.Symbol{
		SymbolID:      modSymID,
		Language:      identity.LangPython,
		Kind:          "module",
		LangKind:      "Module",
		Name:          filepath.Base(rel),
		SimpleName:    filepath.Base(rel),
		QualifiedName: dotted,
		FilePath:      rel,
		StartLine:     1,
		EndLine:       totalLines,
		StartByte:     0,
		EndByte:       len(content),
		Layer:         sf.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	})

	seenSym := map[string]bool{modSymID: true}
	addSym := func(s model.Symbol) {
		if seenSym[s.SymbolID] {
			return
		}
		seenSym[s.SymbolID] = true
		pf.symbols = append(pf.symbols, s)
		pf.declByName[s.SimpleName] = s
	}

	type scopeFrame struct {
		indent    int
		cls       *parsedPyClass
		fn        *parsedPyFunc
		lastIdx   int
		stmtOrd   int
		blockKind string
	}

	var stack []scopeFrame
	var pendingDecs []pyDecorator

	closeFrame := func(fr scopeFrame, endIdx int) {
		if endIdx < 0 || endIdx >= len(lines) {
			return
		}
		endLine := lines[endIdx].endLine
		endByte := lines[endIdx].byteEnd
		if fr.cls != nil {
			fr.cls.sym.EndLine = endLine
			fr.cls.sym.EndByte = endByte
			updateSymbolSpan(pf.symbols, fr.cls.sym.SymbolID, endLine, endByte)
		}
		if fr.fn != nil {
			fr.fn.sym.EndLine = endLine
			fr.fn.sym.EndByte = endByte
			updateSymbolSpan(pf.symbols, fr.fn.sym.SymbolID, endLine, endByte)
		}
	}

	for idx, ln := range lines {
		txt := strings.TrimSpace(ln.text)
		if txt == "" {
			continue
		}

		// Close any frames whose indentation is >= current line's indent.
		for len(stack) > 0 && ln.indent <= stack[len(stack)-1].indent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			closeFrame(top, top.lastIdx)
		}
		for i := range stack {
			stack[i].lastIdx = idx
		}

		// Accumulate decorators.
		if strings.HasPrefix(txt, "@") {
			pendingDecs = append(pendingDecs, pyDecorator{
				expr: strings.TrimSpace(strings.TrimPrefix(txt, "@")),
				line: ln.line,
			})
			continue
		}

		// Imports.
		if strings.HasPrefix(txt, "import ") || strings.HasPrefix(txt, "from ") {
			pendingDecs = nil
			pf.parseImportLine(txt)
			continue
		}

		// Class definition.
		if m := pyClassRe.FindStringSubmatch(txt); len(m) >= 2 {
			clsName := m[1]
			var bases []string
			if len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
				for _, b := range splitTopLevelCommas(m[2]) {
					b = strings.TrimSpace(b)
					if b != "" && !strings.Contains(b, "=") {
						bases = append(bases, b)
					}
				}
			}
			clsID := identity.Format(identity.Parts{
				Lang:       identity.LangPython,
				ModuleID:   dotted,
				SymbolPath: clsName,
			})
			sym := model.Symbol{
				SymbolID:      clsID,
				Language:      identity.LangPython,
				Kind:          "type",
				LangKind:      "Class",
				Name:          clsName,
				SimpleName:    clsName,
				QualifiedName: dotted + ":" + clsName,
				FilePath:      rel,
				StartLine:     ln.line,
				EndLine:       ln.endLine,
				StartByte:     ln.byteStart,
				EndByte:       ln.byteEnd,
				Layer:         sf.Layer,
				Signature:     txt,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
			addSym(sym)
			cls := &parsedPyClass{
				sym:        sym,
				bases:      bases,
				decorators: pendingDecs,
			}
			pendingDecs = nil
			pf.classes = append(pf.classes, cls)
			stack = append(stack, scopeFrame{indent: ln.indent, cls: cls, lastIdx: idx, blockKind: "class"})
			continue
		}

		// Function / Method / async def definition.
		if m := pyDefRe.FindStringSubmatch(txt); len(m) >= 3 {
			isAsync := strings.TrimSpace(m[1]) == "async"
			fnName := m[2]
			params, paramTypes := parsePyParams(m[3])

			var ownerClass *parsedPyClass
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].cls != nil {
					ownerClass = stack[i].cls
					break
				}
				if stack[i].fn != nil {
					break
				}
			}

			symPath := fnName
			langKind := "Function"
			ownerClassID := ""
			className := ""
			if ownerClass != nil {
				className = ownerClass.sym.SimpleName
				symPath = className + "." + fnName
				langKind = "Method"
				ownerClassID = ownerClass.sym.SymbolID
			} else if len(stack) > 0 && stack[len(stack)-1].fn != nil {
				// Nested helper/wrapper function inside another function (e.g. decorator wrapper).
				outer := stack[len(stack)-1].fn
				symPath = outer.sym.SimpleName + "." + fnName
			}

			fnID := identity.Format(identity.Parts{
				Lang:       identity.LangPython,
				ModuleID:   dotted,
				SymbolPath: symPath,
			})
			sym := model.Symbol{
				SymbolID:      fnID,
				Language:      identity.LangPython,
				Kind:          "callable",
				LangKind:      langKind,
				Name:          fnName,
				SimpleName:    fnName,
				QualifiedName: dotted + ":" + symPath,
				FilePath:      rel,
				StartLine:     ln.line,
				EndLine:       ln.endLine,
				StartByte:     ln.byteStart,
				EndByte:       ln.byteEnd,
				Layer:         sf.Layer,
				Signature:     txt,
				SearchTokens:  strings.ReplaceAll(symPath, ".", " "),
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
			addSym(sym)
			if ownerClass != nil {
				pf.declByName[symPath] = sym
			}

			pfn := &parsedPyFunc{
				sym:        sym,
				ownerClass: ownerClassID,
				className:  className,
				isAsync:    isAsync,
				params:     params,
				paramTypes: paramTypes,
				varTypes:   copyStrMap(paramTypes),
				decorators: pendingDecs,
			}
			pendingDecs = nil
			pf.functions = append(pf.functions, pfn)
			if ownerClass != nil {
				ownerClass.methods = append(ownerClass.methods, pfn)
			}
			stack = append(stack, scopeFrame{indent: ln.indent, fn: pfn, lastIdx: idx, blockKind: "func"})
			continue
		}

		pendingDecs = nil

		// Inside a function body: record statements, calls, field writes, StmtFacts.
		var curFn *parsedPyFunc
		var fnFrameIdx = -1
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i].fn != nil {
				curFn = stack[i].fn
				fnFrameIdx = i
				break
			}
		}
		if curFn != nil {
			curFn.stmts = append(curFn.stmts, pyStmt{line: ln.line, text: txt})
			pf.recordPyBodyFacts(&stack[fnFrameIdx].stmtOrd, curFn, ln, txt)
		} else if len(stack) > 0 && stack[len(stack)-1].cls != nil {
			// Class attribute definition (e.g. `balance: int = 0` or `name = ""`).
			cls := stack[len(stack)-1].cls
			if am := pyAssignRe.FindStringSubmatch(txt); len(am) >= 2 {
				fName := am[1]
				fPath := cls.sym.SimpleName + "." + fName
				fSym := model.Symbol{
					SymbolID:      identity.Format(identity.Parts{Lang: identity.LangPython, ModuleID: dotted, SymbolPath: fPath}),
					Language:      identity.LangPython,
					Kind:          "field",
					LangKind:      "Field",
					Name:          fName,
					SimpleName:    fName,
					QualifiedName: dotted + ":" + fPath,
					FilePath:      rel,
					StartLine:     ln.line,
					EndLine:       ln.endLine,
					StartByte:     ln.byteStart,
					EndByte:       ln.byteEnd,
					Layer:         sf.Layer,
					Signature:     txt,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				}
				addSym(fSym)
				pf.declByName[fPath] = fSym
				cls.fields = append(cls.fields, fSym)
			}
		}
	}

	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		closeFrame(top, top.lastIdx)
	}

	return pf
}

func (pf *parsedPyFile) recordPyBodyFacts(stmtOrd *int, fn *parsedPyFunc, ln pyLine, txt string) {
	// Track constructor assignments `x = ClassName(...)`
	if m := pyAssignRe.FindStringSubmatch(txt); len(m) == 3 {
		lhs, rhs := m[1], strings.TrimSpace(m[2])
		if strings.HasPrefix(lhs, "self.") {
			fieldName := strings.TrimPrefix(lhs, "self.")
			fn.fieldWrites = append(fn.fieldWrites, struct {
				field string
				line  int
			}{field: fieldName, line: ln.line})
			*stmtOrd++
			pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID: fn.sym.SymbolID,
				StmtOrd:       *stmtOrd,
				FactKind:      model.FactFieldWrite,
				StartLine:     ln.line,
				EndLine:       ln.endLine,
				MetaTag:       fieldName,
			})
		} else if open := strings.IndexByte(rhs, '('); open > 0 {
			ctor := strings.TrimSpace(rhs[:open])
			if isSimplePyIdent(ctor) || strings.Contains(ctor, ".") {
				fn.varTypes[lhs] = ctor
			}
		}
	} else if strings.HasPrefix(txt, "self.") && strings.Contains(txt, "=") {
		eq := strings.IndexByte(txt, '=')
		lhs := strings.TrimSpace(txt[:eq])
		if strings.HasPrefix(lhs, "self.") && !strings.ContainsAny(lhs, "()[]") {
			fieldName := strings.TrimPrefix(lhs, "self.")
			fn.fieldWrites = append(fn.fieldWrites, struct {
				field string
				line  int
			}{field: fieldName, line: ln.line})
			*stmtOrd++
			pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
				OwnerSymbolID: fn.sym.SymbolID,
				StmtOrd:       *stmtOrd,
				FactKind:      model.FactFieldWrite,
				StartLine:     ln.line,
				EndLine:       ln.endLine,
				MetaTag:       fieldName,
			})
		}
	}

	switch {
	case strings.HasPrefix(txt, "if ") || strings.HasPrefix(txt, "elif "):
		*stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactIf,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
		})
	case strings.HasPrefix(txt, "for ") || strings.HasPrefix(txt, "async for ") || strings.HasPrefix(txt, "while "):
		*stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactLoop,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
			Flags:         model.FactFlagInLoop,
		})
	case strings.HasPrefix(txt, "with ") || strings.HasPrefix(txt, "async with "):
		*stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactDefer,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
			MetaTag:       "with",
		})
	case strings.HasPrefix(txt, "return") || strings.HasPrefix(txt, "yield") || strings.HasPrefix(txt, "raise"):
		*stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactJumpReturn,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
		})
	}

	// Extract calls (including super().method() and await expr()).
	isAwait := strings.Contains(txt, "await ")
	cleanForCalls := strings.TrimPrefix(txt, "def ")
	cleanForCalls = strings.TrimPrefix(cleanForCalls, "async def ")
	cleanForCalls = strings.TrimPrefix(cleanForCalls, "class ")
	// Handle `super().method()` explicitly
	superRe := regexp.MustCompile(`super\s*\([^)]*\)\s*\.\s*([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	for _, sm := range superRe.FindAllStringSubmatch(cleanForCalls, -1) {
		callee := "super()." + sm[1]
		fn.calls = append(fn.calls, struct {
			callee string
			line   int
		}{callee: callee, line: ln.line})
		*stmtOrd++
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactCallSite,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
			MetaTag:       callee,
		})
	}

	for _, cm := range pyCallRe.FindAllStringSubmatch(cleanForCalls, -1) {
		callee := cm[1]
		if callee == "super" {
			continue
		}
		fn.calls = append(fn.calls, struct {
			callee string
			line   int
		}{callee: callee, line: ln.line})
		*stmtOrd++
		tag := callee
		if isAwait {
			tag = "await:" + callee
		}
		pf.stmtFacts = append(pf.stmtFacts, spi.StmtFactSpec{
			OwnerSymbolID: fn.sym.SymbolID,
			StmtOrd:       *stmtOrd,
			FactKind:      model.FactCallSite,
			StartLine:     ln.line,
			EndLine:       ln.endLine,
			MetaTag:       tag,
		})
	}
}

func (pf *parsedPyFile) parseImportLine(txt string) {
	if strings.HasPrefix(txt, "import ") {
		rest := strings.TrimSpace(strings.TrimPrefix(txt, "import "))
		for _, item := range splitTopLevelCommas(rest) {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			parts := strings.Split(item, " as ")
			mod := strings.TrimSpace(parts[0])
			alias := mod
			if len(parts) == 2 {
				alias = strings.TrimSpace(parts[1])
			}
			pf.rawImportMods = append(pf.rawImportMods, mod)
			pf.imports[alias] = mod
		}
		return
	}
	if strings.HasPrefix(txt, "from ") {
		idx := strings.Index(txt, " import ")
		if idx < 0 {
			return
		}
		modPart := strings.TrimSpace(strings.TrimPrefix(txt[:idx], "from "))
		namesPart := strings.TrimSpace(txt[idx+len(" import "):])
		namesPart = strings.TrimPrefix(namesPart, "(")
		namesPart = strings.TrimSuffix(namesPart, ")")
		resolvedMod := resolveRelativeModule(pf.dottedMod, pf.file.Path, modPart)
		if resolvedMod != "" {
			pf.rawImportMods = append(pf.rawImportMods, modPart)
		}
		for _, item := range splitTopLevelCommas(namesPart) {
			item = strings.TrimSpace(item)
			if item == "" || item == "*" {
				continue
			}
			parts := strings.Split(item, " as ")
			orig := strings.TrimSpace(parts[0])
			local := orig
			if len(parts) == 2 {
				local = strings.TrimSpace(parts[1])
			}
			if resolvedMod != "" {
				pf.imports[local] = resolvedMod + "." + orig
			} else {
				pf.imports[local] = orig
			}
		}
	}
}

// --- Edge & MRO resolution ---

func resolvePythonFileEdges(
	pf *parsedPyFile,
	byPath map[string]*parsedPyFile,
	byMod map[string]*parsedPyFile,
	mroByClass map[string][]string,
	classMethods map[string]map[string]model.Symbol,
	classInfoByKey map[string]*parsedPyClass,
	outsideSyms map[string]model.Symbol,
) []spi.EdgeSpec {
	var edges []spi.EdgeSpec

	// Module -> contained symbols.
	for _, s := range pf.symbols {
		if s.SymbolID == pf.moduleSymID {
			continue
		}
		edges = append(edges, spi.EdgeSpec{
			SrcSymbolID: pf.moduleSymID,
			DstSymbolID: s.SymbolID,
			KindID:      model.EdgeContains,
			Line:        s.StartLine,
			Provenance:  spi.TierASTStructural,
		})
	}

	// Import edges.
	for _, rawMod := range pf.rawImportMods {
		resolvedMod := resolveRelativeModule(pf.dottedMod, pf.file.Path, rawMod)
		if targetPF, ok := byMod[resolvedMod]; ok && targetPF.moduleSymID != pf.moduleSymID {
			edges = append(edges, spi.EdgeSpec{
				SrcSymbolID: pf.moduleSymID,
				DstSymbolID: targetPF.moduleSymID,
				KindID:      model.EdgeImports,
				Line:        1,
				Provenance:  spi.TierASTStructural,
			})
		}
	}

	// Class base inheritance + override edges.
	for _, cls := range pf.classes {
		for _, dec := range cls.decorators {
			edges = append(edges, resolveDecoratorEdges(cls.sym.SymbolID, dec, pf, byMod, outsideSyms)...)
		}
		for _, baseExpr := range cls.bases {
			if baseID, ok := resolveClassName(baseExpr, pf, byMod); ok {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: cls.sym.SymbolID,
					DstSymbolID: baseID,
					KindID:      model.EdgeExtends,
					Line:        cls.sym.StartLine,
					Provenance:  spi.TierASTStructural,
				})
			}
		}
		if mro := mroByClass[cls.sym.SymbolID]; len(mro) > 1 {
			for _, m := range cls.methods {
				if m.sym.SimpleName == "__init__" {
					continue
				}
				if baseSym, ok := ResolveMethodMRO(mro, 1, m.sym.SimpleName, classMethods); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  m.sym.SymbolID,
						DstSymbolID:  baseSym.SymbolID,
						KindID:       model.EdgeOverrides,
						Line:         m.sym.StartLine,
						Provenance:   spi.TierStaticFlow,
						DispatchKind: "c3_mro",
					})
				}
			}
		}
	}

	// Function/method decorators, field writes, and calls (including C3 MRO super() & instance dispatch).
	for _, fn := range pf.functions {
		for _, dec := range fn.decorators {
			edges = append(edges, resolveDecoratorEdges(fn.sym.SymbolID, dec, pf, byMod, outsideSyms)...)
		}

		for _, fw := range fn.fieldWrites {
			if fn.className != "" {
				fPath := fn.className + "." + fw.field
				if fsym, ok := pf.declByName[fPath]; ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID: fn.sym.SymbolID,
						DstSymbolID: fsym.SymbolID,
						KindID:      model.EdgeWritesField,
						Line:        fw.line,
						Provenance:  spi.TierASTStructural,
					})
				}
			}
		}

		for _, cs := range fn.calls {
			dstID, dispatchKind, prov := resolvePyCall(cs.callee, fn, pf, byMod, mroByClass, classMethods, classInfoByKey)
			if dstID != "" {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID:  fn.sym.SymbolID,
					DstSymbolID:  dstID,
					KindID:       model.EdgeCalls,
					Line:         cs.line,
					Provenance:   prov,
					DispatchKind: dispatchKind,
				})
			}
		}
	}

	_ = byPath
	return dedupSortPyEdges(edges)
}

func resolveDecoratorEdges(
	targetSymID string,
	dec pyDecorator,
	pf *parsedPyFile,
	byMod map[string]*parsedPyFile,
	outsideSyms map[string]model.Symbol,
) []spi.EdgeSpec {
	decName := dec.expr
	if open := strings.IndexByte(decName, '('); open >= 0 {
		decName = strings.TrimSpace(decName[:open])
	}
	if decName == "" {
		return nil
	}
	var dstID string
	if sym, ok := resolvePySymbolByName(decName, pf, byMod); ok {
		dstID = sym.SymbolID
	} else if outsideSyms != nil {
		mod := "builtins"
		name := decName
		if impTarget, ok := pf.imports[decName]; ok {
			if dot := strings.LastIndexByte(impTarget, '.'); dot > 0 {
				mod = impTarget[:dot]
				name = impTarget[dot+1:]
			} else {
				mod = impTarget
			}
		} else if dot := strings.LastIndexByte(decName, '.'); dot > 0 {
			prefix := decName[:dot]
			name = decName[dot+1:]
			if impTarget, ok := pf.imports[prefix]; ok {
				mod = impTarget
			} else {
				mod = prefix
			}
		}
		dstID = identity.Format(identity.Parts{
			Lang:       identity.LangPython,
			ModuleID:   strings.ReplaceAll(mod, ":", "_"),
			SymbolPath: strings.ReplaceAll(name, ":", "_"),
		})
		if _, exists := outsideSyms[dstID]; !exists {
			outsideSyms[dstID] = model.Symbol{
				SymbolID:      dstID,
				Language:      identity.LangPython,
				Kind:          "callable",
				LangKind:      "Decorator",
				Name:          decName,
				SimpleName:    identity.SimpleName(name),
				QualifiedName: mod + ":" + name,
				Layer:         model.LayerOutside,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			}
		}
	}
	if dstID == "" {
		return nil
	}
	return []spi.EdgeSpec{
		{
			SrcSymbolID: targetSymID,
			DstSymbolID: dstID,
			KindID:      model.EdgeHasDecorator,
			Line:        dec.line,
			Provenance:  spi.TierASTStructural,
		},
		{
			SrcSymbolID: targetSymID,
			DstSymbolID: dstID,
			KindID:      model.EdgeCalls,
			Line:        dec.line,
			Provenance:  spi.TierASTStructural,
		},
	}
}

func resolvePyCall(
	callee string,
	fn *parsedPyFunc,
	pf *parsedPyFile,
	byMod map[string]*parsedPyFile,
	mroByClass map[string][]string,
	classMethods map[string]map[string]model.Symbol,
	_ map[string]*parsedPyClass,
) (dstID string, dispatchKind string, prov model.ProvenanceTier) {
	// 1. super().method() -> C3 MRO starting at offset 1!
	if strings.HasPrefix(callee, "super().") && fn.ownerClass != "" {
		meth := strings.TrimPrefix(callee, "super().")
		if mro := mroByClass[fn.ownerClass]; len(mro) > 1 {
			if target, ok := ResolveMethodMRO(mro, 1, meth, classMethods); ok {
				return target.SymbolID, "c3_mro", spi.TierStaticFlow
			}
		}
		return "", "", 0
	}

	// 2. Direct call `foo(...)`
	if !strings.Contains(callee, ".") {
		if sym, ok := resolvePySymbolByName(callee, pf, byMod); ok {
			return sym.SymbolID, "", spi.TierASTStructural
		}
		return "", "", 0
	}

	// 3. Qualified / member call `recv.method(...)`
	parts := strings.SplitN(callee, ".", 2)
	recv, meth := parts[0], parts[1]

	// 3a. self.method() -> C3 MRO starting from fn.ownerClass
	if recv == "self" && fn.ownerClass != "" {
		if mro := mroByClass[fn.ownerClass]; len(mro) > 0 {
			if target, ok := ResolveMethodMRO(mro, 0, meth, classMethods); ok {
				return target.SymbolID, "c3_mro", spi.TierStaticFlow
			}
		}
		if s, ok := pf.declByName[fn.className+"."+meth]; ok {
			return s.SymbolID, "", spi.TierASTStructural
		}
	}

	// 3b. Class.method(...) -> C3 MRO starting from Class
	if clsID, ok := resolveClassName(recv, pf, byMod); ok {
		if mro := mroByClass[clsID]; len(mro) > 0 {
			if target, ok := ResolveMethodMRO(mro, 0, meth, classMethods); ok {
				return target.SymbolID, "c3_mro", spi.TierStaticFlow
			}
		}
	}

	// 3c. Tracked variable type `x = SubClass(); x.method()` -> C3 MRO
	if clsExpr, ok := fn.varTypes[recv]; ok {
		if clsID, ok := resolveClassName(clsExpr, pf, byMod); ok {
			if mro := mroByClass[clsID]; len(mro) > 0 {
				if target, ok := ResolveMethodMRO(mro, 0, meth, classMethods); ok {
					return target.SymbolID, "c3_mro", spi.TierStaticFlow
				}
			}
		}
	}

	// 3d. Imported module `mod.func()`
	if targetMod, ok := pf.imports[recv]; ok {
		if targetPF, ok := byMod[targetMod]; ok {
			if s, ok := targetPF.declByName[meth]; ok {
				return s.SymbolID, "", spi.TierASTStructural
			}
		}
	}
	return "", "", 0
}

func resolveClassName(name string, pf *parsedPyFile, byMod map[string]*parsedPyFile) (string, bool) {
	sym, ok := resolvePySymbolByName(name, pf, byMod)
	if !ok {
		return "", false
	}
	if sym.Kind == "type" {
		return sym.SymbolID, true
	}
	return "", false
}

func resolvePySymbolByName(name string, pf *parsedPyFile, byMod map[string]*parsedPyFile) (model.Symbol, bool) {
	if s, ok := pf.declByName[name]; ok {
		return s, true
	}
	if target, ok := pf.imports[name]; ok {
		if dot := strings.LastIndexByte(target, '.'); dot > 0 {
			modName := target[:dot]
			symName := target[dot+1:]
			if targetPF, ok := byMod[modName]; ok {
				if s, ok := targetPF.declByName[symName]; ok {
					return s, true
				}
			}
		}
	}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		prefix := name[:dot]
		member := name[dot+1:]
		if targetMod, ok := pf.imports[prefix]; ok {
			if targetPF, ok := byMod[targetMod]; ok {
				if s, ok := targetPF.declByName[member]; ok {
					return s, true
				}
			}
		}
	}
	return model.Symbol{}, false
}

func resolveRelativeModule(curMod, curRelPath, spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ""
	}
	if !strings.HasPrefix(spec, ".") {
		return spec
	}
	dots := 0
	for dots < len(spec) && spec[dots] == '.' {
		dots++
	}
	rest := spec[dots:]
	parts := strings.Split(curMod, ".")
	// If curRelPath is NOT __init__.py, drop the file module component for single dot `.`
	if !strings.HasSuffix(curRelPath, "__init__.py") && len(parts) > 0 {
		parts = parts[:len(parts)-1]
	}
	up := dots - 1
	if up > len(parts) {
		up = len(parts)
	}
	parts = parts[:len(parts)-up]
	if rest != "" {
		parts = append(parts, strings.Split(rest, ".")...)
	}
	return strings.Join(parts, ".")
}

// --- Python logical line lexer ---

func lexPythonLogicalLines(content []byte) []pyLine {
	src := strings.ReplaceAll(string(content), "\r\n", "\n")
	rawLines := strings.Split(src, "\n")

	// Compute byte offsets for each raw 0-based line.
	lineByteStart := make([]int, len(rawLines))
	lineByteEnd := make([]int, len(rawLines))
	pos := 0
	for i, rl := range rawLines {
		lineByteStart[i] = pos
		lineByteEnd[i] = pos + len(rl)
		pos += len(rl) + 1
	}

	var out []pyLine
	var buf strings.Builder
	parenDepth := 0
	inTriple := byte(0) // '"' or '\''
	logicalStartIdx := -1
	logicalIndent := 0

	for i, rl := range rawLines {
		stripped, nextTriple, deltaParen, hasCode := scanPyLine(rl, inTriple)
		inTriple = nextTriple

		if logicalStartIdx < 0 {
			if !hasCode {
				parenDepth += deltaParen
				if parenDepth < 0 {
					parenDepth = 0
				}
				continue
			}
			logicalStartIdx = i
			logicalIndent = countPyIndent(rl)
			buf.Reset()
		} else if stripped != "" {
			buf.WriteByte(' ')
		}

		buf.WriteString(strings.TrimSpace(stripped))
		parenDepth += deltaParen
		if parenDepth < 0 {
			parenDepth = 0
		}

		contSlash := strings.HasSuffix(strings.TrimRight(stripped, " \t"), "\\")
		if inTriple == 0 && parenDepth == 0 && !contSlash {
			text := strings.TrimSpace(buf.String())
			if text != "" {
				out = append(out, pyLine{
					line:      logicalStartIdx + 1,
					endLine:   i + 1,
					indent:    logicalIndent,
					text:      text,
					byteStart: lineByteStart[logicalStartIdx],
					byteEnd:   lineByteEnd[i],
				})
			}
			logicalStartIdx = -1
		}
	}
	if logicalStartIdx >= 0 {
		text := strings.TrimSpace(buf.String())
		if text != "" {
			last := len(rawLines) - 1
			out = append(out, pyLine{
				line:      logicalStartIdx + 1,
				endLine:   last + 1,
				indent:    logicalIndent,
				text:      text,
				byteStart: lineByteStart[logicalStartIdx],
				byteEnd:   lineByteEnd[last],
			})
		}
	}
	return out
}

func scanPyLine(line string, inTriple byte) (stripped string, nextTriple byte, deltaParen int, hasCode bool) {
	var out strings.Builder
	inQuote := byte(0)
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if inTriple != 0 {
			if c == inTriple && i+2 < len(line) && line[i+1] == inTriple && line[i+2] == inTriple {
				out.WriteByte(c)
				out.WriteByte(c)
				out.WriteByte(c)
				inTriple = 0
				i += 2
			}
			continue
		}
		if inQuote != 0 {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '#' {
			break
		}
		if (c == '"' || c == '\'') && i+2 < len(line) && line[i+1] == c && line[i+2] == c {
			inTriple = c
			out.WriteByte(c)
			out.WriteByte(c)
			out.WriteByte(c)
			i += 2
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			out.WriteByte(c)
			continue
		}
		switch c {
		case '(', '[', '{':
			deltaParen++
		case ')', ']', '}':
			deltaParen--
		}
		out.WriteByte(c)
	}
	s := out.String()
	hasCode = strings.TrimSpace(s) != ""
	return s, inTriple, deltaParen, hasCode
}

func countPyIndent(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func parsePyParams(raw string) ([]string, map[string]string) {
	var params []string
	types := make(map[string]string)
	for _, part := range splitTopLevelCommas(raw) {
		part = strings.TrimSpace(part)
		if part == "" || part == "/" || part == "*" {
			continue
		}
		part = strings.TrimLeft(part, "*")
		// Strip default value `= ...`
		if eq := indexTopLevel(part, '='); eq >= 0 {
			part = strings.TrimSpace(part[:eq])
		}
		// Extract optional type annotation `: Type`
		if col := indexTopLevel(part, ':'); col >= 0 {
			name := strings.TrimSpace(part[:col])
			typ := strings.TrimSpace(part[col+1:])
			if isSimplePyIdent(name) {
				params = append(params, name)
				if typ != "" {
					types[name] = typ
				}
			}
		} else if isSimplePyIdent(part) {
			params = append(params, part)
		}
	}
	return params, types
}

func splitTopLevelCommas(s string) []string {
	var out []string
	depth := 0
	inSq, inDq := false, false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inDq && c == '\'' {
			inSq = !inSq
			continue
		}
		if !inSq && c == '"' {
			inDq = !inDq
			continue
		}
		if inSq || inDq {
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func indexTopLevel(s string, target byte) int {
	depth := 0
	inSq, inDq := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inDq && c == '\'' {
			inSq = !inSq
			continue
		}
		if !inSq && c == '"' {
			inDq = !inDq
			continue
		}
		if inSq || inDq {
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if c == target && depth == 0 {
				return i
			}
		}
	}
	return -1
}

func updateSymbolSpan(syms []model.Symbol, symID string, endLine, endByte int) {
	for i := range syms {
		if syms[i].SymbolID == symID {
			if endLine > syms[i].EndLine {
				syms[i].EndLine = endLine
			}
			if endByte > syms[i].EndByte {
				syms[i].EndByte = endByte
			}
			return
		}
	}
}

func detectSrcLayout(scope spi.BuildScope) bool {
	if scope.Root == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(scope.Root, "src"))
	if err != nil || !info.IsDir() {
		return false
	}
	_, initErr := os.Lstat(filepath.Join(scope.Root, "src", "__init__.py"))
	return initErr != nil
}

func readPyScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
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

func copyStrMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func dedupSortPyEdges(edges []spi.EdgeSpec) []spi.EdgeSpec {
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
