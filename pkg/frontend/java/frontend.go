// Package java implements the Java SPI LanguageFrontend, OnDemandAnalyzer,
// and LanguageVerifier featuring a brace-aware Java structural parser,
// canonical overload SymbolIDs (java:<pkg>.<Class>:<method>#(<paramTypes>)),
// @Override and Spring/CDI DI dispatch resolution (@Service/@Autowired),
// deterministic liveness/security rules, and optional SCIP/LSP Tier-B overlay.
package java

import (
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/analysis/cfg"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	javascope "github.com/0xmhha/knowledge-system/pkg/scope/java"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Option configures a Java Frontend.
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

// Frontend implements spi.LanguageFrontend and spi.OnDemandAnalyzer for Java.
type Frontend struct {
	lspRouter  *lspbridge.Router
	ownsRouter bool
}

// NewFrontend returns a Java LanguageFrontend with LSP enrichment disabled by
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

// Language returns "java".
func (*Frontend) Language() string {
	return identity.LangJava
}

// Extensions returns [".java"].
func (*Frontend) Extensions() []string {
	return []string{".java"}
}

// ExtractFast extracts Tier-A structural declarations (with canonical overload
// signatures), inheritance/DI hints, direct calls, imports, and StmtFacts.
func (*Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/java: empty file path")
	}

	pf := parseJavaFile(file, content)
	idx := buildJavaProjectIndex([]*parsedJavaFile{pf})
	edges := resolveJavaFileEdges(pf, idx, nil)

	return spi.FastUnit{
		File:           file,
		Package:        pf.pkgName,
		Imports:        pf.rawImports,
		Symbols:        pf.symbols,
		Edges:          edges,
		StmtFacts:      pf.stmtFacts,
		UnresolvedRefs: pf.unresolved,
	}, nil
}

// Dependencies returns file -> imported and same-package Java dependency file paths.
func (*Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	parsed := make([]*parsedJavaFile, 0, len(scope.Files))
	byFQN := make(map[string]string)
	byPkg := make(map[string][]string)
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content, err := readJavaScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		pf := parseJavaFile(sf, content)
		parsed = append(parsed, pf)
		byPkg[pf.pkgName] = append(byPkg[pf.pkgName], pf.file.Path)
		for _, t := range pf.types {
			byFQN[t.fqn] = pf.file.Path
		}
	}

	deps := make(map[string][]string, len(parsed))
	for _, pf := range parsed {
		seen := make(map[string]bool)
		var out []string
		addDep := func(p string) {
			if p != "" && p != pf.file.Path && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}

		// Same-package peer files (implicit visibility in Java).
		for _, peer := range byPkg[pf.pkgName] {
			addDep(peer)
		}

		// Explicit imports (`import com.acme.Foo;` or `import static com.acme.Foo.bar;`).
		for _, imp := range pf.rawImports {
			if target, ok := byFQN[imp]; ok {
				addDep(target)
			}
			// Static member import: strip last segment
			if dot := strings.LastIndexByte(imp, '.'); dot > 0 {
				if target, ok := byFQN[imp[:dot]]; ok {
					addDep(target)
				}
			}
		}
		// Wildcard package imports (`import com.acme.*;`).
		for _, wpkg := range pf.wildcardPkgs {
			for _, peer := range byPkg[wpkg] {
				addDep(peer)
			}
		}

		sort.Strings(out)
		deps[pf.file.Path] = out
	}
	return deps, nil
}

// EnrichSemantic performs cross-file Java overload resolution, @Override linking,
// Spring/CDI DI dispatch resolution, deterministic liveness/security checks,
// and optional SCIP/LSP Tier-B overlay.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}

	parsedList := make([]*parsedJavaFile, 0, len(scope.Files))
	rawByPath := make(map[string][]byte, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return spi.SemanticUnit{}, err
		}
		content, err := readJavaScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/java: read %s: %w", sf.Path, err)
		}
		parsedList = append(parsedList, parseJavaFile(sf, content))
		rawByPath[filepath.ToSlash(sf.Path)] = content
	}

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}

	idx := buildJavaProjectIndex(parsedList)

	// Optional Tier-B SCIP overlay if <root>/index.scip exists.
	var scipUnit *spi.SemanticUnit
	scipPath := filepath.Join(scope.Root, "index.scip")
	if info, err := os.Lstat(scipPath); err == nil && info.Mode().IsRegular() {
		if u, err := scipbridge.ImportSCIPFile(scipPath, scope); err == nil {
			scipUnit = &u
		}
	}

	unit := spi.SemanticUnit{
		Language:     identity.LangJava,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	symSet := make(map[string]model.Symbol)
	outsideSyms := make(map[string]model.Symbol)
	pkgSet := make(map[string]bool)
	var allEdges []spi.EdgeSpec

	for _, pf := range parsedList {
		pkgSet[pf.pkgName] = true
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		for _, s := range pf.symbols {
			symSet[s.SymbolID] = s
		}
		edges := resolveJavaFileEdges(pf, idx, outsideSyms)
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

	unit.Findings = runJavaRules(parsedList, changedSet)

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

	unit.Edges = dedupSortJavaEdges(allEdges)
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

// BuildCFG constructs an intraprocedural CFG for a Java method snippet.
func (*Frontend) BuildCFG(src []byte, startLine int) (*spi.CFG, error) {
	return cfg.BuildStructuralCFG(identity.LangJava, src, startLine)
}

// ReachingDefs computes intraprocedural reaching definitions on c.
func (*Frontend) ReachingDefs(c *spi.CFG) (*spi.DefUseResult, error) {
	return cfg.ReachingDefs(c), nil
}

// AnalyzeSafetyLiveness runs deterministic Java liveness/security rules on src
// (handling both full Java classes and standalone method snippets).
func (*Frontend) AnalyzeSafetyLiveness(ctx context.Context, sym spi.SymbolRef, src []byte, _ []spi.StmtFact) ([]spi.DiagnosticFinding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sf := spi.ScopedFile{
		Path:     sym.FilePath,
		Language: identity.LangJava,
		Layer:    model.LayerProduction,
	}
	if sf.Path == "" {
		sf.Path = "src/main/java/Snippet.java"
	}

	trimmed := strings.TrimSpace(string(src))
	wrappedOffset := 0
	parseSrc := src
	if !containsJavaTypeKeyword(trimmed) {
		parseSrc = append([]byte("class _Snippet {\n"), src...)
		parseSrc = append(parseSrc, []byte("\n}")...)
		wrappedOffset = 1
	}

	pf := parseJavaFile(sf, parseSrc)
	findings := runJavaRules([]*parsedJavaFile{pf}, nil)
	for i := range findings {
		findings[i].FileLine -= wrappedOffset
		if sym.StartLine > 1 {
			findings[i].FileLine += sym.StartLine - 1
		}
		if findings[i].FileLine < 1 {
			findings[i].FileLine = 1
		}
	}
	return findings, nil
}

// --- LanguageVerifier ---

// Verifier implements spi.LanguageVerifier independently for Java.
type Verifier struct {
	fe *Frontend
}

// NewVerifier returns a Java LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewFrontend(opts...)}
}

// Language returns "java".
func (*Verifier) Language() string {
	return identity.LangJava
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
	parsedList []*parsedJavaFile,
	rawByPath map[string][]byte,
	changedSet map[string]bool,
	symSet map[string]model.Symbol,
) {
	client, err := f.lspRouter.Session(ctx, identity.LangJava, scope.Root)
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
		_ = client.DidOpen(lspCtx, uri, "java", 1, string(rawByPath[pf.file.Path]))
	}

	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		docSyms, err := client.DocumentSymbol(lspCtx, uriByRel[pf.file.Path])
		if err != nil || len(docSyms) == 0 {
			continue
		}
		upgradeJavaSymbolsFromLSP(symSet, pf.file.Path, docSyms)
	}
}

func upgradeJavaSymbolsFromLSP(symSet map[string]model.Symbol, relPath string, docSyms []lspbridge.DocumentSymbol) {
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

// ComputeTruth independently parses scope and yields TruthFacts for all
// declarations and resolved static/DI calls.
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

// --- Java Lexer ---

type jvTokKind uint8

const (
	jvTokIdent jvTokKind = iota + 1
	jvTokString
	jvTokNumber
	jvTokPunct
)

type jvToken struct {
	kind      jvTokKind
	text      string
	line      int
	startByte int
	endByte   int
}

func lexJava(src []byte) []jvToken {
	n := len(src)
	tokens := make([]rsTokenOrJava, 0)
	_ = tokens
	out := make([]jvToken, 0, n/6+8)
	line := 1
	i := 0

	advanceLines := func(from, to int) {
		for k := from; k < to; k++ {
			if src[k] == '\n' {
				line++
			}
		}
	}

	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if c == '\n' {
				line++
			}
			i++
			continue
		}

		// Line comment
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i < n {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// Text block """ ... """
		if c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			tokLine := line
			j := i + 3
			for j < n {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '"' && j+2 < n && src[j+1] == '"' && src[j+2] == '"' {
					j += 3
					break
				}
				j++
			}
			advanceLines(i, j)
			out = append(out, jvToken{
				kind:      jvTokString,
				text:      string(src[i:j]),
				line:      tokLine,
				startByte: i,
				endByte:   j,
			})
			i = j
			continue
		}

		// String literal "..."
		if c == '"' {
			tokLine := line
			j := i + 1
			for j < n && src[j] != '\n' {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '"' {
					j++
					break
				}
				j++
			}
			out = append(out, jvToken{
				kind:      jvTokString,
				text:      string(src[i:j]),
				line:      tokLine,
				startByte: i,
				endByte:   j,
			})
			i = j
			continue
		}

		// Char literal '...'
		if c == '\'' {
			tokLine := line
			j := i + 1
			for j < n && src[j] != '\n' {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '\'' {
					j++
					break
				}
				j++
			}
			out = append(out, jvToken{
				kind:      jvTokString,
				text:      string(src[i:j]),
				line:      tokLine,
				startByte: i,
				endByte:   j,
			})
			i = j
			continue
		}

		// Numbers
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isJavaIdentPart(src[i]) || (src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9')) {
				i++
			}
			out = append(out, jvToken{
				kind:      jvTokNumber,
				text:      string(src[start:i]),
				line:      line,
				startByte: start,
				endByte:   i,
			})
			continue
		}

		// Identifiers
		if isJavaIdentStart(c) {
			start := i
			i++
			for i < n && isJavaIdentPart(src[i]) {
				i++
			}
			out = append(out, jvToken{
				kind:      jvTokIdent,
				text:      string(src[start:i]),
				line:      line,
				startByte: start,
				endByte:   i,
			})
			continue
		}

		// Multi-char punctuation
		if i+2 < n && string(src[i:i+3]) == "..." {
			out = append(out, jvToken{
				kind:      jvTokPunct,
				text:      "...",
				line:      line,
				startByte: i,
				endByte:   i + 3,
			})
			i += 3
			continue
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", "==", "!=", "<=", ">=", "&&", "||", "+=", "-=", "*=", "/=", "%=", "++", "--":
				out = append(out, jvToken{
					kind:      jvTokPunct,
					text:      two,
					line:      line,
					startByte: i,
					endByte:   i + 2,
				})
				i += 2
				continue
			}
		}

		out = append(out, jvToken{
			kind:      jvTokPunct,
			text:      string(src[i : i+1]),
			line:      line,
			startByte: i,
			endByte:   i + 1,
		})
		i++
	}
	return out
}

type rsTokenOrJava struct{}

func isJavaIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isJavaIdentPart(c byte) bool {
	return isJavaIdentStart(c) || (c >= '0' && c <= '9')
}

// --- Java Structural Parser Representation ---

type jvAnnotation struct {
	name string // simple name, e.g. "Override", "Service", "Autowired"
	arg  string // first string literal arg if any, e.g. @Qualifier("stripe")
	line int
}

type jvParam struct {
	name          string
	rawType       string
	canonicalType string
	annotations   []jvAnnotation
}

type jvCallSite struct {
	recv     string // e.g. "gateway", "this", "super", "Thread", ""
	method   string
	argCount int
	line     int
}

type jvField struct {
	sym           model.Symbol
	name          string
	rawType       string
	canonicalType string
	isInjected    bool
	qualifier     string
	line          int
}

type jvMethod struct {
	sym            model.Symbol
	ownerTypeFQN   string
	name           string
	isConstructor  bool
	isSynchronized bool
	hasOverride    bool
	returnType     string
	params         []jvParam
	overloadSig    string
	bodyTokens     []jvToken
	varTypes       map[string]string // varName -> raw simple/canonical type
	calls          []jvCallSite
}

type jvType struct {
	sym          model.Symbol
	name         string // simple name or Outer.Inner
	fqn          string // pkg.Outer.Inner
	kind         string // "class", "interface", "enum", "record"
	extendsNames []string
	implNames    []string
	isDIBean     bool
	isPrimary    bool
	beanName     string
	fields       []*jvField
	fieldTypes   map[string]string
	injected     map[string]string // field/paramName -> injected rawType
	methods      []*jvMethod
	line         int
}

type parsedJavaFile struct {
	file         spi.ScopedFile
	src          []byte
	tokens       []jvToken
	pkgName      string
	moduleSymID  string
	imports      map[string]string // simpleName -> FQN
	wildcardPkgs []string
	rawImports   []string
	symbols      []model.Symbol
	types        []*jvType
	methods      []*jvMethod
	stmtFacts    []spi.StmtFactSpec
	unresolved   []spi.UnresolvedRefSpec
}

func parseJavaFile(sf spi.ScopedFile, content []byte) *parsedJavaFile {
	rel := filepath.ToSlash(sf.Path)
	sf.Path = rel
	if sf.Layer == "" {
		sf.Layer = model.LayerProduction
	}

	pkgName := sf.Package
	if pkgName == "" {
		pkgName = javascope.ExtractJavaPackage(content, rel)
	}

	tokens := lexJava(content)
	totalLines := countJavaLines(content)

	modSymID := identity.Format(identity.Parts{
		Lang:       identity.LangJava,
		ModuleID:   pkgName,
		SymbolPath: "<file:" + filepath.Base(rel) + ">",
	})
	modSym := model.Symbol{
		SymbolID:      modSymID,
		Language:      identity.LangJava,
		Kind:          "module",
		LangKind:      "compilation_unit",
		Name:          filepath.Base(rel),
		SimpleName:    filepath.Base(rel),
		QualifiedName: pkgName + ":" + rel,
		FilePath:      rel,
		StartLine:     1,
		EndLine:       totalLines,
		StartByte:     0,
		EndByte:       len(content),
		Layer:         sf.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}

	pf := &parsedJavaFile{
		file:        sf,
		src:         content,
		tokens:      tokens,
		pkgName:     pkgName,
		moduleSymID: modSymID,
		imports:     make(map[string]string),
		symbols:     []model.Symbol{modSym},
	}

	p := &javaParser{
		pf:      pf,
		toks:    tokens,
		seenSym: map[string]bool{modSymID: true},
	}
	p.parseTopLevel()
	return pf
}

type javaParser struct {
	pf      *parsedJavaFile
	toks    []jvToken
	seenSym map[string]bool
}

func (p *javaParser) addSym(s model.Symbol) {
	if p.seenSym[s.SymbolID] {
		return
	}
	p.seenSym[s.SymbolID] = true
	p.pf.symbols = append(p.pf.symbols, s)
}

func (p *javaParser) parseTopLevel() {
	n := len(p.toks)
	i := 0
	for i < n {
		// Parse `package foo.bar;`
		if p.toks[i].text == "package" {
			semi := findNextTopJavaPunct(p.toks, i+1, n, ";")
			pkg := joinJavaDotted(p.toks[i+1 : semi])
			if pkg != "" {
				p.pf.pkgName = pkg
			}
			i = semi + 1
			continue
		}
		// Parse `import [static] foo.bar.Baz;` or `import foo.bar.*;`
		if p.toks[i].text == "import" {
			semi := findNextTopJavaPunct(p.toks, i+1, n, ";")
			j := i + 1
			if j < semi && p.toks[j].text == "static" {
				j++
			}
			imp := joinJavaDotted(p.toks[j:semi])
			if strings.HasSuffix(imp, ".*") {
				wpkg := strings.TrimSuffix(imp, ".*")
				p.pf.wildcardPkgs = append(p.pf.wildcardPkgs, wpkg)
				p.pf.rawImports = append(p.pf.rawImports, imp)
			} else if imp != "" {
				p.pf.rawImports = append(p.pf.rawImports, imp)
				if dot := strings.LastIndexByte(imp, '.'); dot >= 0 {
					p.pf.imports[imp[dot+1:]] = imp
				} else {
					p.pf.imports[imp] = imp
				}
			}
			i = semi + 1
			continue
		}

		// Collect annotations & modifiers before type declaration.
		anns, nextIdx := p.consumeAnnotationsAndModifiers(i, n)
		if nextIdx >= n {
			break
		}
		kw := p.toks[nextIdx].text
		if kw == "class" || kw == "interface" || kw == "enum" || kw == "record" {
			i = p.parseTypeDecl(nextIdx, n, anns, "")
			continue
		}
		if p.toks[nextIdx].text == "@" && nextIdx+1 < n && p.toks[nextIdx+1].text == "interface" {
			i = p.parseTypeDecl(nextIdx+1, n, anns, "")
			continue
		}
		i++
	}
}

func (p *javaParser) parseTypeDecl(kwIdx, limit int, anns []jvAnnotation, outerClass string) int {
	kw := p.toks[kwIdx].text
	if kwIdx+1 >= limit || p.toks[kwIdx+1].kind != jvTokIdent {
		return kwIdx + 1
	}
	simpleName := p.toks[kwIdx+1].text
	startLine := p.toks[kwIdx].line
	startByte := p.toks[kwIdx].startByte

	classPath := simpleName
	if outerClass != "" {
		classPath = outerClass + "." + simpleName
	}
	fqn := classPath
	if p.pf.pkgName != "" && p.pf.pkgName != "default" {
		fqn = p.pf.pkgName + "." + classPath
	}

	j := kwIdx + 2
	if j < limit && p.toks[j].text == "<" {
		j = findMatchingJavaBracket(p.toks, j, limit, "<", ">") + 1
	}

	// Handle Java 16+ record components `record Name(String a, int b)`
	var recordFields []jvParam
	if kw == "record" && j < limit && p.toks[j].text == "(" {
		closeP := findMatchingJavaBracket(p.toks, j, limit, "(", ")")
		recordFields = p.parseParams(p.toks[j+1 : closeP])
		j = closeP + 1
	}

	// Scan `extends ...` and `implements ...` until `{`
	brace := findJavaBodyBrace(p.toks, j, limit)
	if brace >= limit || p.toks[brace].text != "{" {
		return brace
	}
	extendsList, implList := parseJavaHeritage(p.toks[j:brace], kw == "interface")
	closeBrace := findMatchingJavaBracket(p.toks, brace, limit, "{", "}")
	endLine := p.toks[closeBrace].line
	endByte := p.toks[closeBrace].endByte

	isDIBean := false
	isPrimary := false
	beanName := ""
	for _, a := range anns {
		switch a.name {
		case "Service", "Component", "Repository", "Controller", "RestController":
			isDIBean = true
			if a.arg != "" {
				beanName = a.arg
			}
		case "Primary":
			isPrimary = true
		case "Qualifier":
			if a.arg != "" {
				beanName = a.arg
			}
		}
	}

	symID := identity.Format(identity.Parts{
		Lang:       identity.LangJava,
		ModuleID:   p.pf.pkgName,
		SymbolPath: classPath,
	})
	sym := model.Symbol{
		SymbolID:      symID,
		Language:      identity.LangJava,
		Kind:          kw,
		LangKind:      kw,
		Name:          simpleName,
		SimpleName:    simpleName,
		QualifiedName: fqn,
		FilePath:      p.pf.file.Path,
		StartLine:     startLine,
		EndLine:       endLine,
		StartByte:     startByte,
		EndByte:       endByte,
		Layer:         p.pf.file.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}
	p.addSym(sym)

	jt := &jvType{
		sym:          sym,
		name:         classPath,
		fqn:          fqn,
		kind:         kw,
		extendsNames: extendsList,
		implNames:    implList,
		isDIBean:     isDIBean,
		isPrimary:    isPrimary,
		beanName:     beanName,
		fieldTypes:   make(map[string]string),
		injected:     make(map[string]string),
		line:         startLine,
	}
	for _, rf := range recordFields {
		fSymID := identity.Format(identity.Parts{
			Lang:       identity.LangJava,
			ModuleID:   fqn,
			SymbolPath: rf.name,
		})
		fsym := model.Symbol{
			SymbolID:      fSymID,
			Language:      identity.LangJava,
			Kind:          "field",
			LangKind:      "record_component",
			Name:          rf.name,
			SimpleName:    rf.name,
			QualifiedName: fqn + "." + rf.name,
			FilePath:      p.pf.file.Path,
			StartLine:     startLine,
			EndLine:       startLine,
			Layer:         p.pf.file.Layer,
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		}
		p.addSym(fsym)
		jt.fieldTypes[rf.name] = rf.rawType
	}
	p.pf.types = append(p.pf.types, jt)

	p.parseTypeBody(brace+1, closeBrace, jt, simpleName)
	return closeBrace + 1
}

func (p *javaParser) parseTypeBody(start, end int, jt *jvType, simpleClassName string) {
	i := start
	for i < end {
		// Skip static/instance initializer blocks `static { ... }` or `{ ... }`
		if p.toks[i].text == "{" {
			i = findMatchingJavaBracket(p.toks, i, end, "{", "}") + 1
			continue
		}
		if p.toks[i].text == "static" && i+1 < end && p.toks[i+1].text == "{" {
			i = findMatchingJavaBracket(p.toks, i+1, end, "{", "}") + 1
			continue
		}
		if p.toks[i].text == ";" {
			i++
			continue
		}

		// Enum constants before `;` inside enum
		anns, modToks, idx := p.consumeMemberHeader(i, end)
		if idx >= end {
			break
		}
		if p.toks[idx].text == "{" {
			i = findMatchingJavaBracket(p.toks, idx, end, "{", "}") + 1
			continue
		}
		if p.toks[idx].text == ";" {
			i = idx + 1
			continue
		}

		kw := p.toks[idx].text
		if kw == "class" || kw == "interface" || kw == "enum" || kw == "record" {
			i = p.parseTypeDecl(idx, end, anns, jt.name)
			continue
		}
		if kw == "@" && idx+1 < end && p.toks[idx+1].text == "interface" {
			i = p.parseTypeDecl(idx+1, end, anns, jt.name)
			continue
		}

		// Find where this member ends: `;` or `(` (method/ctor) or `{` (inner block)
		// First check if it's a method/constructor vs field.
		memberStartLine := p.toks[i].line
		if len(anns) > 0 {
			memberStartLine = anns[0].line
		}
		memberStartByte := p.toks[i].startByte

		// Scan forward to `(` or `;` or `=` at depth 0
		scan := idx
		depthAngle := 0
		parenIdx := -1
		semiIdx := -1
		eqIdx := -1
		for scan < end {
			t := p.toks[scan].text
			if depthAngle == 0 {
				if t == "(" && parenIdx < 0 {
					parenIdx = scan
					break
				}
				if t == "=" && eqIdx < 0 {
					eqIdx = scan
				}
				if t == ";" {
					semiIdx = scan
					break
				}
				if t == "{" {
					// e.g. enum body or unexpected block
					break
				}
			}
			switch t {
			case "<":
				depthAngle++
			case ">":
				if depthAngle > 0 {
					depthAngle--
				}
			}
			scan++
		}

		// Method or Constructor: `parenIdx >= 0` and not preceded by `=` (field initializer with call!)
		if parenIdx > idx && eqIdx < 0 {
			// Token immediately before `(` is method/constructor name.
			nameIdx := parenIdx - 1
			if nameIdx >= idx && p.toks[nameIdx].kind == jvTokIdent {
				methName := p.toks[nameIdx].text
				isCtor := methName == simpleClassName && nameIdx == idx
				retType := ""
				if !isCtor {
					retType = extractReturnType(p.toks[idx:nameIdx])
				}

				closeP := findMatchingJavaBracket(p.toks, parenIdx, end, "(", ")")
				params := p.parseParams(p.toks[parenIdx+1 : closeP])
				overloadSig := formatOverloadSig(params)

				afterP := closeP + 1
				// Skip `throws A, B` or `default ...`
				bodyBrace := findMethodBodyOrSemi(p.toks, afterP, end)
				endLine := p.toks[closeP].line
				endByte := p.toks[closeP].endByte
				var bodyToks []jvToken
				if bodyBrace < end && p.toks[bodyBrace].text == "{" {
					closeBrace := findMatchingJavaBracket(p.toks, bodyBrace, end, "{", "}")
					endLine = p.toks[closeBrace].line
					endByte = p.toks[closeBrace].endByte
					bodyToks = p.toks[bodyBrace : closeBrace+1]
					i = closeBrace + 1
				} else if bodyBrace < end && p.toks[bodyBrace].text == ";" {
					endLine = p.toks[bodyBrace].line
					endByte = p.toks[bodyBrace].endByte
					i = bodyBrace + 1
				} else {
					i = closeP + 1
				}

				symName := methName
				kind := "method"
				if isCtor {
					symName = "<init>"
					kind = "constructor"
				}
				symID := identity.Format(identity.Parts{
					Lang:        identity.LangJava,
					ModuleID:    jt.fqn,
					SymbolPath:  symName,
					OverloadSig: overloadSig,
				})

				isSync := false
				for _, m := range modToks {
					if m == "synchronized" {
						isSync = true
					}
				}
				hasOverride := false
				hasAutowired := false
				for _, a := range anns {
					if a.name == "Override" {
						hasOverride = true
					}
					if a.name == "Autowired" || a.name == "Inject" {
						hasAutowired = true
					}
				}

				sig := strings.TrimSpace(string(p.pf.src[p.toks[idx].startByte:p.toks[closeP].endByte]))
				sym := model.Symbol{
					SymbolID:      symID,
					Language:      identity.LangJava,
					Kind:          kind,
					LangKind:      kind,
					Name:          symName,
					SimpleName:    symName,
					QualifiedName: jt.fqn + "." + symName + "#" + overloadSig,
					FilePath:      p.pf.file.Path,
					StartLine:     memberStartLine,
					EndLine:       endLine,
					StartByte:     memberStartByte,
					EndByte:       endByte,
					Layer:         p.pf.file.Layer,
					Signature:     sig,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				}
				p.addSym(sym)

				varTypes := make(map[string]string)
				for k, v := range jt.fieldTypes {
					varTypes[k] = v
				}
				for _, prm := range params {
					varTypes[prm.name] = prm.rawType
					if isCtor && (jt.isDIBean || hasAutowired) && !isJavaPrimitiveOrStdValue(prm.rawType) {
						jt.injected[prm.name] = prm.rawType
					}
				}
				collectJavaLocalVarTypes(bodyToks, varTypes)
				calls, facts := scanJavaBodyTokens(symID, bodyToks)
				p.pf.stmtFacts = append(p.pf.stmtFacts, facts...)

				jm := &jvMethod{
					sym:            sym,
					ownerTypeFQN:   jt.fqn,
					name:           symName,
					isConstructor:  isCtor,
					isSynchronized: isSync,
					hasOverride:    hasOverride,
					returnType:     retType,
					params:         params,
					overloadSig:    overloadSig,
					bodyTokens:     bodyToks,
					varTypes:       varTypes,
					calls:          calls,
				}
				jt.methods = append(jt.methods, jm)
				p.pf.methods = append(p.pf.methods, jm)
				continue
			}
		}

		// Field declaration (`Type fieldName [= ...];`)
		if semiIdx >= 0 || eqIdx >= 0 {
			stmtEnd := findNextTopJavaPunct(p.toks, idx, end, ";")
			declEnd := stmtEnd
			if eqIdx > idx && eqIdx < declEnd {
				declEnd = eqIdx
			}
			if declEnd >= idx+2 {
				fieldName := p.toks[declEnd-1].text
				if p.toks[declEnd-1].kind == jvTokIdent {
					rawTy := extractLastTypeName(p.toks[idx : declEnd-1])
					canonTy := p.canonicalizeType(p.toks[idx : declEnd-1])
					isInjected := false
					qual := ""
					for _, a := range anns {
						if a.name == "Autowired" || a.name == "Inject" || a.name == "Resource" {
							isInjected = true
						}
						if a.name == "Qualifier" && a.arg != "" {
							qual = a.arg
						}
					}
					endLine := p.toks[idx].line
					endByte := p.toks[idx].endByte
					if stmtEnd < len(p.toks) {
						endLine = p.toks[stmtEnd].line
						endByte = p.toks[stmtEnd].endByte
					}
					fSymID := identity.Format(identity.Parts{
						Lang:       identity.LangJava,
						ModuleID:   jt.fqn,
						SymbolPath: fieldName,
					})
					fsym := model.Symbol{
						SymbolID:      fSymID,
						Language:      identity.LangJava,
						Kind:          "field",
						LangKind:      "field",
						Name:          fieldName,
						SimpleName:    fieldName,
						QualifiedName: jt.fqn + "." + fieldName,
						FilePath:      p.pf.file.Path,
						StartLine:     memberStartLine,
						EndLine:       endLine,
						StartByte:     memberStartByte,
						EndByte:       endByte,
						Layer:         p.pf.file.Layer,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					}
					p.addSym(fsym)
					jf := &jvField{
						sym:           fsym,
						name:          fieldName,
						rawType:       rawTy,
						canonicalType: canonTy,
						isInjected:    isInjected,
						qualifier:     qual,
						line:          memberStartLine,
					}
					jt.fields = append(jt.fields, jf)
					if rawTy != "" {
						jt.fieldTypes[fieldName] = rawTy
						if isInjected {
							jt.injected[fieldName] = rawTy
						}
					}
				}
			}
			i = stmtEnd + 1
			continue
		}

		// Enum constants or unrecognized tokens: advance safely past `;` or `,` or `{...}`
		if scan < end && p.toks[scan].text == "{" {
			i = findMatchingJavaBracket(p.toks, scan, end, "{", "}") + 1
		} else {
			i = idx + 1
		}
	}
}

func (p *javaParser) consumeAnnotationsAndModifiers(start, limit int) ([]jvAnnotation, int) {
	anns, _, idx := p.consumeMemberHeader(start, limit)
	return anns, idx
}

func (p *javaParser) consumeMemberHeader(start, limit int) ([]jvAnnotation, []string, int) {
	var anns []jvAnnotation
	var mods []string
	i := start
	for i < limit {
		if p.toks[i].text == "@" && i+1 < limit && p.toks[i+1].text != "interface" {
			annLine := p.toks[i].line
			j := i + 1
			var nameParts []string
			for j < limit && p.toks[j].kind == jvTokIdent {
				nameParts = append(nameParts, p.toks[j].text)
				if j+1 < limit && p.toks[j+1].text == "." {
					j += 2
				} else {
					j++
					break
				}
			}
			annName := ""
			if len(nameParts) > 0 {
				annName = nameParts[len(nameParts)-1]
			}
			arg := ""
			if j < limit && p.toks[j].text == "(" {
				closeP := findMatchingJavaBracket(p.toks, j, limit, "(", ")")
				for k := j + 1; k < closeP; k++ {
					if p.toks[k].kind == jvTokString {
						arg = strings.Trim(p.toks[k].text, `"`)
						break
					}
				}
				j = closeP + 1
			}
			anns = append(anns, jvAnnotation{name: annName, arg: arg, line: annLine})
			i = j
			continue
		}
		if isJavaModifier(p.toks[i].text) {
			mods = append(mods, p.toks[i].text)
			i++
			continue
		}
		break
	}
	return anns, mods, i
}

func (p *javaParser) parseParams(toks []jvToken) []jvParam {
	var out []jvParam
	depth := 0
	segStart := 0
	for i := 0; i <= len(toks); i++ {
		split := i == len(toks)
		if !split {
			switch toks[i].text {
			case "<", "(", "[":
				depth++
			case ">", ")", "]":
				if depth > 0 {
					depth--
				}
			case ",":
				if depth == 0 {
					split = true
				}
			}
		}
		if split {
			seg := toks[segStart:i]
			segStart = i + 1
			anns, _, typeStart := p.consumeSegmentAnnotations(seg)
			if typeStart >= len(seg) {
				continue
			}
			core := seg[typeStart:]
			if len(core) < 2 {
				continue
			}
			paramName := core[len(core)-1].text
			typeToks := core[:len(core)-1]
			// Handle C-style array brackets `String args[]`
			if paramName == "]" {
				// Find ident before `[]`
				for k := len(core) - 1; k >= 0; k-- {
					if core[k].kind == jvTokIdent {
						paramName = core[k].text
						typeToks = core[:k]
						break
					}
				}
			}
			rawTy := extractLastTypeName(typeToks)
			canonTy := p.canonicalizeType(typeToks)
			out = append(out, jvParam{
				name:          paramName,
				rawType:       rawTy,
				canonicalType: canonTy,
				annotations:   anns,
			})
		}
	}
	return out
}

func (p *javaParser) consumeSegmentAnnotations(seg []jvToken) ([]jvAnnotation, []string, int) {
	var anns []jvAnnotation
	var mods []string
	i := 0
	for i < len(seg) {
		if seg[i].text == "@" && i+1 < len(seg) {
			j := i + 1
			annName := seg[j].text
			j++
			if j < len(seg) && seg[j].text == "(" {
				j = findMatchingJavaBracket(seg, j, len(seg), "(", ")") + 1
			}
			anns = append(anns, jvAnnotation{name: annName, line: seg[i].line})
			i = j
			continue
		}
		if seg[i].text == "final" {
			mods = append(mods, "final")
			i++
			continue
		}
		break
	}
	return anns, mods, i
}

func (p *javaParser) canonicalizeType(toks []jvToken) string {
	// Strip generic `<...>` arguments (type erasure), keep array `[]` and varargs `...` -> `[]`.
	var baseParts []string
	var suffix strings.Builder
	depthAngle := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i].text
		if t == "<" {
			depthAngle++
			continue
		}
		if t == ">" {
			if depthAngle > 0 {
				depthAngle--
			}
			continue
		}
		if depthAngle > 0 {
			continue
		}
		if t == "[" || t == "]" {
			suffix.WriteString(t)
			continue
		}
		if t == "..." {
			suffix.WriteString("[]")
			continue
		}
		if t == "." || toks[i].kind == jvTokIdent {
			baseParts = append(baseParts, t)
		}
	}
	base := strings.Join(baseParts, "")
	if base == "" {
		return "java.lang.Object"
	}
	if !strings.Contains(base, ".") {
		if fqn, ok := p.pf.imports[base]; ok {
			base = fqn
		} else if isJavaLangBuiltin(base) {
			base = "java.lang." + base
		}
		// Keep simple name for unimported classes and primitives: keeping canonical
		// resolution consistent across ExtractFast and EnrichSemantic is crucial for
		// CompareCold, so base resolution must depend only on file imports, java.lang, and primitives.
	}
	return base + suffix.String()
}

func formatOverloadSig(params []jvParam) string {
	if len(params) == 0 {
		return "()"
	}
	types := make([]string, len(params))
	for i, pr := range params {
		types[i] = pr.canonicalType
	}
	return "(" + strings.Join(types, ",") + ")"
}

func parseJavaHeritage(toks []jvToken, isInterface bool) (extendsList, implList []string) {
	mode := ""
	depthAngle := 0
	var cur strings.Builder
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if s == "" {
			return
		}
		if dot := strings.LastIndexByte(s, '.'); dot >= 0 {
			s = s[dot+1:]
		}
		switch mode {
		case "extends":
			extendsList = append(extendsList, s)
		case "implements":
			implList = append(implList, s)
		}
	}
	for _, t := range toks {
		if t.text == "<" {
			depthAngle++
			continue
		}
		if t.text == ">" {
			if depthAngle > 0 {
				depthAngle--
			}
			continue
		}
		if depthAngle > 0 {
			continue
		}
		switch t.text {
		case "extends":
			flush()
			mode = "extends"
		case "implements":
			flush()
			mode = "implements"
		case "permits":
			flush()
			mode = ""
		case ",":
			flush()
		default:
			if mode != "" && (t.kind == jvTokIdent || t.text == ".") {
				cur.WriteString(t.text)
			}
		}
	}
	flush()
	_ = isInterface
	return extendsList, implList
}

func collectJavaLocalVarTypes(toks []jvToken, varTypes map[string]string) {
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].text == "new" && i+1 < len(toks) && toks[i+1].kind == jvTokIdent {
			// `Type var = new Type(...)`
			if i >= 2 && toks[i-1].text == "=" && toks[i-2].kind == jvTokIdent {
				varTypes[toks[i-2].text] = toks[i+1].text
			}
		}
		// Explicit local var decl `Type varName = ...;` or `Type varName;`
		if i > 0 && isStmtBoundary(toks[i-1].text) && toks[i].kind == jvTokIdent {
			if isJavaKeyword(toks[i].text) {
				continue
			}
			// Skip optional `<...>`
			j := i + 1
			if j < len(toks) && toks[j].text == "<" {
				j = findMatchingJavaBracket(toks, j, len(toks), "<", ">") + 1
			}
			for j+1 < len(toks) && toks[j].text == "[" && toks[j+1].text == "]" {
				j += 2
			}
			if j < len(toks) && toks[j].kind == jvTokIdent && j+1 < len(toks) && (toks[j+1].text == "=" || toks[j+1].text == ";") {
				ty := toks[i].text
				if ty != "var" && unicode.IsUpper(rune(ty[0])) {
					varTypes[toks[j].text] = ty
				}
			}
		}
	}
}

func scanJavaBodyTokens(ownerSymID string, toks []jvToken) ([]jvCallSite, []spi.StmtFactSpec) {
	var calls []jvCallSite
	var facts []spi.StmtFactSpec
	ord := 0
	n := len(toks)

	for i := 0; i < n; i++ {
		t := toks[i]
		switch t.text {
		case "if":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactIf,
				StartLine:     t.line,
				EndLine:       t.line,
			})
		case "for", "while", "do":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactLoop,
				StartLine:     t.line,
				EndLine:       t.line,
			})
		case "switch":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactSwitchSelect,
				StartLine:     t.line,
				EndLine:       t.line,
			})
		case "return":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactJumpReturn,
				StartLine:     t.line,
				EndLine:       t.line,
			})
		case "synchronized":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactLockAcq,
				StartLine:     t.line,
				EndLine:       t.line,
				MetaTag:       "synchronized",
			})
		}

		// Method / constructor calls:
		// 1. `recv.method(args)`
		if t.text == "." && i+2 < n && toks[i+1].kind == jvTokIdent && toks[i+2].text == "(" {
			recv := ""
			if i > 0 && toks[i-1].kind == jvTokIdent {
				// For `this.field.method(...)`, keep `field` as recv.
				recv = toks[i-1].text
			}
			closeP := findMatchingJavaBracket(toks, i+2, n, "(", ")")
			argCnt := countTopLevelArgs(toks[i+3 : closeP])
			calls = append(calls, jvCallSite{
				recv:     recv,
				method:   toks[i+1].text,
				argCount: argCnt,
				line:     toks[i+1].line,
			})
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactCallSite,
				StartLine:     toks[i+1].line,
				EndLine:       toks[i+1].line,
			})
			continue
		}

		// 2. Unqualified call `method(args)` (not `new Type(...)`, not after `.`, not keyword)
		if t.kind == jvTokIdent && i+1 < n && toks[i+1].text == "(" {
			if i > 0 && (toks[i-1].text == "." || toks[i-1].text == "new" || toks[i-1].text == "@") {
				continue
			}
			if isJavaKeyword(t.text) {
				continue
			}
			closeP := findMatchingJavaBracket(toks, i+1, n, "(", ")")
			argCnt := countTopLevelArgs(toks[i+2 : closeP])
			calls = append(calls, jvCallSite{
				recv:     "this",
				method:   t.text,
				argCount: argCnt,
				line:     t.line,
			})
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactCallSite,
				StartLine:     t.line,
				EndLine:       t.line,
			})
		}
	}
	return calls, facts
}

func countTopLevelArgs(toks []jvToken) int {
	if len(toks) == 0 {
		return 0
	}
	count := 1
	depth := 0
	for _, t := range toks {
		switch t.text {
		case "(", "[", "{", "<":
			depth++
		case ")", "]", "}", ">":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				count++
			}
		}
	}
	return count
}

// --- Cross-File Index, Inheritance, @Override & DI Dispatch Resolution ---

type javaProjectIndex struct {
	typesByFQN    map[string]*jvType
	typesBySimple map[string][]*jvType
	symByID       map[string]model.Symbol
	beansByIface  map[string][]*jvType // interface/super FQN -> DI bean types
}

func buildJavaProjectIndex(files []*parsedJavaFile) *javaProjectIndex {
	idx := &javaProjectIndex{
		typesByFQN:    make(map[string]*jvType),
		typesBySimple: make(map[string][]*jvType),
		symByID:       make(map[string]model.Symbol),
		beansByIface:  make(map[string][]*jvType),
	}
	for _, pf := range files {
		for _, s := range pf.symbols {
			idx.symByID[s.SymbolID] = s
		}
		for _, jt := range pf.types {
			idx.typesByFQN[jt.fqn] = jt
			idx.typesBySimple[jt.sym.SimpleName] = append(idx.typesBySimple[jt.sym.SimpleName], jt)
		}
	}

	// Build DI bean mapping (interface/super FQN -> bean types).
	for _, pf := range files {
		for _, jt := range pf.types {
			if !jt.isDIBean {
				continue
			}
			idx.beansByIface[jt.fqn] = append(idx.beansByIface[jt.fqn], jt)
			for _, implName := range jt.implNames {
				if iface := resolveJavaTypeRef(implName, pf, idx); iface != nil {
					idx.beansByIface[iface.fqn] = append(idx.beansByIface[iface.fqn], jt)
				}
			}
			for _, extName := range jt.extendsNames {
				if sup := resolveJavaTypeRef(extName, pf, idx); sup != nil {
					idx.beansByIface[sup.fqn] = append(idx.beansByIface[sup.fqn], jt)
				}
			}
		}
	}
	return idx
}

func resolveJavaFileEdges(pf *parsedJavaFile, idx *javaProjectIndex, outsideSyms map[string]model.Symbol) []spi.EdgeSpec {
	var edges []spi.EdgeSpec
	addOutside := func(modID, symPath, overload, kind, simple string) string {
		id := identity.Format(identity.Parts{
			Lang:        identity.LangJava,
			ModuleID:    modID,
			SymbolPath:  symPath,
			OverloadSig: overload,
		})
		if _, exists := idx.symByID[id]; exists {
			return id
		}
		if outsideSyms != nil {
			if _, exists := outsideSyms[id]; !exists {
				qname := modID + "." + symPath
				if overload != "" {
					qname += "#" + overload
				}
				outsideSyms[id] = model.Symbol{
					SymbolID:      id,
					Language:      identity.LangJava,
					Kind:          kind,
					LangKind:      kind,
					Name:          simple,
					SimpleName:    simple,
					QualifiedName: qname,
					Layer:         model.LayerOutside,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				}
			}
		}
		return id
	}

	// 1. Import edges.
	for _, imp := range pf.rawImports {
		if jt, ok := idx.typesByFQN[imp]; ok {
			edges = append(edges, spi.EdgeSpec{
				SrcSymbolID: pf.moduleSymID,
				DstSymbolID: jt.sym.SymbolID,
				KindID:      model.EdgeImports,
				Line:        1,
				Provenance:  spi.TierASTStructural,
			})
		}
	}

	// 2. Heritage (EdgeExtends, EdgeImplements), @Override (EdgeOverrides), DI (EdgeDispatchesTo), and Calls.
	for _, jt := range pf.types {
		var superTypes []*jvType
		for _, ext := range jt.extendsNames {
			if sup := resolveJavaTypeRef(ext, pf, idx); sup != nil {
				superTypes = append(superTypes, sup)
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: jt.sym.SymbolID,
					DstSymbolID: sup.sym.SymbolID,
					KindID:      model.EdgeExtends,
					Line:        jt.line,
					Provenance:  spi.TierASTStructural,
				})
			}
		}
		for _, imp := range jt.implNames {
			if iface := resolveJavaTypeRef(imp, pf, idx); iface != nil {
				superTypes = append(superTypes, iface)
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: jt.sym.SymbolID,
					DstSymbolID: iface.sym.SymbolID,
					KindID:      model.EdgeImplements,
					Line:        jt.line,
					Provenance:  spi.TierASTStructural,
				})
			}
		}

		// DI field bindings (`@Autowired` / `@Inject` / `@Resource`)
		for _, jf := range jt.fields {
			if !jf.isInjected || jf.rawType == "" {
				continue
			}
			targetType := resolveJavaTypeRef(jf.rawType, pf, idx)
			if targetType == nil {
				continue
			}
			beans := selectMatchingDIBeans(idx.beansByIface[targetType.fqn], jf.qualifier)
			for _, bean := range beans {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID:  jf.sym.SymbolID,
					DstSymbolID:  bean.sym.SymbolID,
					KindID:       model.EdgeDispatchesTo,
					Line:         jf.line,
					Provenance:   spi.TierStaticFlow,
					DispatchKind: "di",
				})
			}
		}

		// Methods: @Override, constructor DI, and calls/DI dispatch
		for _, jm := range jt.methods {
			if jm.isConstructor && len(jt.injected) > 0 {
				for _, prm := range jm.params {
					if _, isInj := jt.injected[prm.name]; !isInj {
						continue
					}
					if targetType := resolveJavaTypeRef(prm.rawType, pf, idx); targetType != nil {
						for _, bean := range selectMatchingDIBeans(idx.beansByIface[targetType.fqn], "") {
							edges = append(edges, spi.EdgeSpec{
								SrcSymbolID:  jm.sym.SymbolID,
								DstSymbolID:  bean.sym.SymbolID,
								KindID:       model.EdgeDispatchesTo,
								Line:         jm.sym.StartLine,
								Provenance:   spi.TierStaticFlow,
								DispatchKind: "di",
							})
						}
					}
				}
			}

			if jm.hasOverride || len(superTypes) > 0 {
				for _, sup := range superTypes {
					if supMeth := findMatchingMethod(sup, jm.name, len(jm.params), jm.overloadSig); supMeth != nil {
						if jm.hasOverride || sup.kind == "class" {
							edges = append(edges, spi.EdgeSpec{
								SrcSymbolID: jm.sym.SymbolID,
								DstSymbolID: supMeth.sym.SymbolID,
								KindID:      model.EdgeOverrides,
								Line:        jm.sym.StartLine,
								Provenance:  spi.TierASTStructural,
							})
						}
						if sup.kind == "interface" {
							edges = append(edges, spi.EdgeSpec{
								SrcSymbolID: jm.sym.SymbolID,
								DstSymbolID: supMeth.sym.SymbolID,
								KindID:      model.EdgeImplements,
								Line:        jm.sym.StartLine,
								Provenance:  spi.TierASTStructural,
							})
						}
					}
				}
			}

			for _, c := range jm.calls {
				targetType, isDI := resolveReceiverType(c.recv, jt, jm, pf, idx)
				if targetType != nil {
					if targetMeth := findMatchingMethod(targetType, c.method, c.argCount, ""); targetMeth != nil {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID: jm.sym.SymbolID,
							DstSymbolID: targetMeth.sym.SymbolID,
							KindID:      model.EdgeCalls,
							Line:        c.line,
							Provenance:  spi.TierASTStructural,
						})
						if targetType.kind == "interface" || isDI {
							beans := idx.beansByIface[targetType.fqn]
							if isDI {
								qual := ""
								for _, jf := range jt.fields {
									if jf.name == c.recv {
										qual = jf.qualifier
										break
									}
								}
								beans = selectMatchingDIBeans(beans, qual)
								for _, bean := range beans {
									if beanMeth := findMatchingMethod(bean, c.method, c.argCount, targetMeth.overloadSig); beanMeth != nil {
										edges = append(edges, spi.EdgeSpec{
											SrcSymbolID:  jm.sym.SymbolID,
											DstSymbolID:  beanMeth.sym.SymbolID,
											KindID:       model.EdgeDispatchesTo,
											Line:         c.line,
											Provenance:   spi.TierStaticFlow,
											DispatchKind: "di",
										})
									}
								}
							}
						}
						continue
					}
				}

				// External JDK / library call via imported receiver or type name
				if c.recv != "" && c.recv != "this" && c.recv != "super" {
					extOwner := c.recv
					if varTy, ok := jm.varTypes[c.recv]; ok && varTy != "" {
						extOwner = varTy
					}
					if fqn, ok := pf.imports[extOwner]; ok {
						extID := addOutside(fqn, c.method, "", "method", c.method)
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID: jm.sym.SymbolID,
							DstSymbolID: extID,
							KindID:      model.EdgeCalls,
							Line:        c.line,
							Provenance:  spi.TierASTStructural,
						})
					} else if isJavaLangBuiltin(extOwner) {
						extID := addOutside("java.lang."+extOwner, c.method, "", "method", c.method)
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID: jm.sym.SymbolID,
							DstSymbolID: extID,
							KindID:      model.EdgeCalls,
							Line:        c.line,
							Provenance:  spi.TierASTStructural,
						})
					}
				}
			}
		}
	}

	return dedupSortJavaEdges(edges)
}

func resolveJavaTypeRef(name string, pf *parsedJavaFile, idx *javaProjectIndex) *jvType {
	if name == "" {
		return nil
	}
	if jt, ok := idx.typesByFQN[name]; ok {
		return jt
	}
	if fqn, ok := pf.imports[name]; ok {
		if jt, ok := idx.typesByFQN[fqn]; ok {
			return jt
		}
	}
	if pf.pkgName != "" && pf.pkgName != "default" {
		if jt, ok := idx.typesByFQN[pf.pkgName+"."+name]; ok {
			return jt
		}
	}
	for _, wpkg := range pf.wildcardPkgs {
		if jt, ok := idx.typesByFQN[wpkg+"."+name]; ok {
			return jt
		}
	}
	if list := idx.typesBySimple[name]; len(list) == 1 {
		return list[0]
	}
	return nil
}

func resolveReceiverType(recv string, curType *jvType, jm *jvMethod, pf *parsedJavaFile, idx *javaProjectIndex) (*jvType, bool) {
	if recv == "" || recv == "this" {
		return curType, false
	}
	if recv == "super" && len(curType.extendsNames) > 0 {
		return resolveJavaTypeRef(curType.extendsNames[0], pf, idx), false
	}
	if _, isInj := curType.injected[recv]; isInj {
		ty := curType.injected[recv]
		return resolveJavaTypeRef(ty, pf, idx), true
	}
	if ty, ok := jm.varTypes[recv]; ok {
		return resolveJavaTypeRef(ty, pf, idx), false
	}
	if jt := resolveJavaTypeRef(recv, pf, idx); jt != nil {
		return jt, false
	}
	return nil, false
}

func findMatchingMethod(jt *jvType, name string, argCount int, preferSig string) *jvMethod {
	if jt == nil {
		return nil
	}
	var cands []*jvMethod
	for _, m := range jt.methods {
		if m.name == name {
			if preferSig != "" && m.overloadSig == preferSig {
				return m
			}
			cands = append(cands, m)
		}
	}
	for _, m := range cands {
		if len(m.params) == argCount {
			return m
		}
	}
	if len(cands) > 0 {
		return cands[0]
	}
	return nil
}

func selectMatchingDIBeans(beans []*jvType, qualifier string) []*jvType {
	if len(beans) <= 1 {
		return beans
	}
	if qualifier != "" {
		var matched []*jvType
		for _, b := range beans {
			if strings.EqualFold(b.beanName, qualifier) || strings.EqualFold(b.sym.SimpleName, qualifier) {
				matched = append(matched, b)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}
	var primary []*jvType
	for _, b := range beans {
		if b.isPrimary {
			primary = append(primary, b)
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return beans
}

// --- Java Helpers ---

func isJavaModifier(t string) bool {
	switch t {
	case "public", "protected", "private", "static", "final", "abstract",
		"synchronized", "native", "strictfp", "transient", "volatile",
		"default", "sealed", "non-sealed":
		return true
	}
	return false
}

func isJavaKeyword(t string) bool {
	switch t {
	case "if", "else", "for", "while", "do", "switch", "case", "default",
		"try", "catch", "finally", "throw", "throws", "return", "break",
		"continue", "new", "class", "interface", "enum", "record", "extends",
		"implements", "import", "package", "synchronized", "assert", "super",
		"this", "instanceof", "yield", "throw ":
		return true
	}
	return isJavaModifier(t)
}

func isJavaPrimitive(t string) bool {
	switch t {
	case "boolean", "byte", "short", "int", "long", "char", "float", "double", "void":
		return true
	}
	return false
}

func isJavaLangBuiltin(t string) bool {
	switch t {
	case "String", "Object", "Integer", "Long", "Boolean", "Double", "Float",
		"Byte", "Short", "Character", "Void", "Number", "CharSequence",
		"Throwable", "Exception", "RuntimeException", "Error", "Thread",
		"Runnable", "Comparable", "Iterable", "Class", "System", "Math", "StringBuilder":
		return true
	}
	return false
}

func isJavaPrimitiveOrStdValue(t string) bool {
	return isJavaPrimitive(t) || isJavaLangBuiltin(t)
}

func extractReturnType(toks []jvToken) string {
	// Skip leading type parameters `<T, U>` on generic methods.
	i := 0
	if i < len(toks) && toks[i].text == "<" {
		i = findMatchingJavaBracket(toks, i, len(toks), "<", ">") + 1
	}
	return extractLastTypeName(toks[i:])
}

func extractLastTypeName(toks []jvToken) string {
	depthAngle := 0
	last := ""
	for _, t := range toks {
		if t.text == "<" {
			depthAngle++
			continue
		}
		if t.text == ">" {
			if depthAngle > 0 {
				depthAngle--
			}
			continue
		}
		if depthAngle == 0 && t.kind == jvTokIdent && !isJavaModifier(t.text) {
			last = t.text
		}
	}
	return last
}

func joinJavaDotted(toks []jvToken) string {
	var b strings.Builder
	for _, t := range toks {
		if t.kind == jvTokIdent || t.text == "." || t.text == "*" {
			b.WriteString(t.text)
		}
	}
	return b.String()
}

func findMatchingJavaBracket(toks []jvToken, openIdx, end int, openStr, closeStr string) int {
	if openIdx >= end || toks[openIdx].text != openStr {
		return openIdx
	}
	depth := 0
	for i := openIdx; i < end; i++ {
		switch toks[i].text {
		case openStr:
			depth++
		case closeStr:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	if end > 0 {
		return end - 1
	}
	return openIdx
}

func findNextTopJavaPunct(toks []jvToken, start, end int, target string) int {
	depthBrace, depthParen, depthBracket := 0, 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthBrace == 0 && depthParen == 0 && depthBracket == 0 && t == target {
			return i
		}
		switch t {
		case "{":
			depthBrace++
		case "}":
			if depthBrace > 0 {
				depthBrace--
			}
		case "(":
			depthParen++
		case ")":
			if depthParen > 0 {
				depthParen--
			}
		case "[":
			depthBracket++
		case "]":
			if depthBracket > 0 {
				depthBracket--
			}
		}
	}
	return end
}

func findJavaBodyBrace(toks []jvToken, start, end int) int {
	depthAngle, depthParen, depthBracket := 0, 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthAngle == 0 && depthParen == 0 && depthBracket == 0 && t == "{" {
			return i
		}
		switch t {
		case "<":
			depthAngle++
		case ">":
			if depthAngle > 0 {
				depthAngle--
			}
		case "(":
			depthParen++
		case ")":
			if depthParen > 0 {
				depthParen--
			}
		case "[":
			depthBracket++
		case "]":
			if depthBracket > 0 {
				depthBracket--
			}
		}
	}
	return end
}

func findMethodBodyOrSemi(toks []jvToken, start, end int) int {
	depthParen, depthBrace := 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthParen == 0 && depthBrace == 0 && (t == "{" || t == ";") {
			return i
		}
		switch t {
		case "(":
			depthParen++
		case ")":
			if depthParen > 0 {
				depthParen--
			}
		case "{":
			depthBrace++
		case "}":
			if depthBrace > 0 {
				depthBrace--
			}
		}
	}
	return end
}

func isStmtBoundary(t string) bool {
	return t == ";" || t == "{" || t == "}"
}

func containsJavaTypeKeyword(s string) bool {
	return strings.Contains(s, "class ") ||
		strings.Contains(s, "interface ") ||
		strings.Contains(s, "enum ") ||
		strings.Contains(s, "record ")
}

func readJavaScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func countJavaLines(content []byte) int {
	if len(content) == 0 {
		return 1
	}
	n := 1
	for _, b := range content {
		if b == '\n' {
			n++
		}
	}
	if content[len(content)-1] == '\n' && n > 1 {
		n--
	}
	return n
}

func dedupSortJavaEdges(in []spi.EdgeSpec) []spi.EdgeSpec {
	seen := make(map[string]spi.EdgeSpec, len(in))
	for _, e := range in {
		if e.SrcSymbolID == "" || e.DstSymbolID == "" || e.SrcSymbolID == e.DstSymbolID {
			continue
		}
		if e.Count <= 0 {
			e.Count = 1
		}
		if e.Provenance == 0 {
			e.Provenance = spi.TierASTStructural
		}
		k := fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
		if prev, ok := seen[k]; ok {
			if e.Provenance > prev.Provenance {
				seen[k] = e
			}
			continue
		}
		seen[k] = e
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
