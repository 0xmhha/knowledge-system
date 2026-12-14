// Package rust implements the Rust SPI LanguageFrontend, OnDemandAnalyzer,
// and LanguageVerifier featuring a brace-aware Rust lexer/structural parser,
// trait-impl canonical identity (<Type as Trait>::method), macro invocation
// token scanning, deterministic safety/liveness rules, and optional SCIP/LSP
// Tier-B enrichment.
package rust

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
	rustscope "github.com/0xmhha/knowledge-system/pkg/scope/rust"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// Option configures a Rust Frontend.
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

// Frontend implements spi.LanguageFrontend and spi.OnDemandAnalyzer for Rust.
type Frontend struct {
	lspRouter  *lspbridge.Router
	ownsRouter bool
}

// NewFrontend returns a Rust LanguageFrontend with LSP enrichment disabled by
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

// Language returns "rs".
func (*Frontend) Language() string {
	return identity.LangRust
}

// Extensions returns [".rs"].
func (*Frontend) Extensions() []string {
	return []string{".rs"}
}

// ExtractFast extracts Tier-A structural declarations, trait impls, macro-scanned
// calls, imports, and StmtFacts from a single Rust source file.
func (*Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/rust: empty file path")
	}

	pf := parseRustFile(file, content)
	byPath := map[string]*parsedRustFile{pf.file.Path: pf}
	byMod := map[string]*parsedRustFile{pf.modPath: pf}
	idx := buildRustProjectIndex([]*parsedRustFile{pf})
	edges := resolveRustFileEdges(pf, byPath, byMod, idx, nil)

	return spi.FastUnit{
		File:           file,
		Package:        pf.modPath,
		Imports:        pf.rawImports,
		Symbols:        pf.symbols,
		Edges:          edges,
		StmtFacts:      pf.stmtFacts,
		UnresolvedRefs: pf.unresolved,
	}, nil
}

// Dependencies returns file -> imported/declared module dependency file paths in scope.
func (*Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	parsed := make([]*parsedRustFile, 0, len(scope.Files))
	byPath := make(map[string]*parsedRustFile, len(scope.Files))
	byMod := make(map[string]*parsedRustFile, len(scope.Files))
	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content, err := readRustScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		pf := parseRustFile(sf, content)
		parsed = append(parsed, pf)
		byPath[pf.file.Path] = pf
		byMod[pf.modPath] = pf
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

		// 1. `mod foo;` declarations.
		for _, modName := range pf.modDecls {
			for _, cand := range resolveModDeclPaths(pf.file.Path, modName) {
				if _, ok := byPath[cand]; ok {
					addDep(cand)
				}
			}
		}

		// 2. `use crate::...` / `use super::...` / `use other_crate::...` imports.
		for _, usePath := range pf.rawImports {
			resolved := resolveRustUsePath(pf.modPath, pf.crateName, usePath)
			for _, candidateMod := range modPrefixes(resolved) {
				if targetPF, ok := byMod[candidateMod]; ok {
					addDep(targetPF.file.Path)
				}
			}
		}

		sort.Strings(out)
		deps[pf.file.Path] = out
	}
	return deps, nil
}

// EnrichSemantic performs cross-file Rust trait/method/macro resolution,
// deterministic safety/liveness checks, and optional SCIP/LSP Tier-B overlay.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}

	parsedList := make([]*parsedRustFile, 0, len(scope.Files))
	byPath := make(map[string]*parsedRustFile, len(scope.Files))
	byMod := make(map[string]*parsedRustFile, len(scope.Files))
	rawByPath := make(map[string][]byte, len(scope.Files))

	for _, sf := range scope.Files {
		if err := ctx.Err(); err != nil {
			return spi.SemanticUnit{}, err
		}
		content, err := readRustScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/rust: read %s: %w", sf.Path, err)
		}
		pf := parseRustFile(sf, content)
		parsedList = append(parsedList, pf)
		byPath[pf.file.Path] = pf
		byMod[pf.modPath] = pf
		rawByPath[pf.file.Path] = content
	}

	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}

	idx := buildRustProjectIndex(parsedList)

	// Optional Tier-B SCIP overlay if <root>/index.scip exists.
	var scipUnit *spi.SemanticUnit
	scipPath := filepath.Join(scope.Root, "index.scip")
	if info, err := os.Lstat(scipPath); err == nil && info.Mode().IsRegular() {
		if u, err := scipbridge.ImportSCIPFile(scipPath, scope); err == nil {
			scipUnit = &u
		}
	}

	unit := spi.SemanticUnit{
		Language:     identity.LangRust,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	symSet := make(map[string]model.Symbol)
	outsideSyms := make(map[string]model.Symbol)
	pkgSet := make(map[string]bool)
	var allEdges []spi.EdgeSpec

	for _, pf := range parsedList {
		pkgSet[pf.modPath] = true
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		for _, s := range pf.symbols {
			symSet[s.SymbolID] = s
		}
		edges := resolveRustFileEdges(pf, byPath, byMod, idx, outsideSyms)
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

	unit.Findings = runRustRules(parsedList, changedSet)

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

	unit.Edges = dedupSortRustEdges(allEdges)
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

// BuildCFG constructs an intraprocedural CFG for a Rust function/method snippet.
func (*Frontend) BuildCFG(src []byte, startLine int) (*spi.CFG, error) {
	return cfg.BuildStructuralCFG(identity.LangRust, src, startLine)
}

// ReachingDefs computes intraprocedural reaching definitions on c.
func (*Frontend) ReachingDefs(c *spi.CFG) (*spi.DefUseResult, error) {
	return cfg.ReachingDefs(c), nil
}

// AnalyzeSafetyLiveness runs deterministic Rust safety/liveness rules on src.
func (*Frontend) AnalyzeSafetyLiveness(ctx context.Context, sym spi.SymbolRef, src []byte, _ []spi.StmtFact) ([]spi.DiagnosticFinding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sf := spi.ScopedFile{
		Path:     sym.FilePath,
		Language: identity.LangRust,
		Layer:    model.LayerProduction,
	}
	if sf.Path == "" {
		sf.Path = "src/snippet.rs"
	}
	pf := parseRustFile(sf, src)
	findings := runRustRules([]*parsedRustFile{pf}, nil)
	if sym.StartLine > 1 {
		for i := range findings {
			findings[i].FileLine += sym.StartLine - 1
		}
	}
	return findings, nil
}

// --- LanguageVerifier ---

// Verifier implements spi.LanguageVerifier independently for Rust.
type Verifier struct {
	fe *Frontend
}

// NewVerifier returns a Rust LanguageVerifier.
func NewVerifier(opts ...Option) *Verifier {
	return &Verifier{fe: NewFrontend(opts...)}
}

// Language returns "rs".
func (*Verifier) Language() string {
	return identity.LangRust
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
	parsedList []*parsedRustFile,
	rawByPath map[string][]byte,
	changedSet map[string]bool,
	symSet map[string]model.Symbol,
) {
	client, err := f.lspRouter.Session(ctx, identity.LangRust, scope.Root)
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
		_ = client.DidOpen(lspCtx, uri, "rust", 1, string(rawByPath[pf.file.Path]))
	}

	for _, pf := range parsedList {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		docSyms, err := client.DocumentSymbol(lspCtx, uriByRel[pf.file.Path])
		if err != nil || len(docSyms) == 0 {
			continue
		}
		upgradeRustSymbolsFromLSP(symSet, pf.file.Path, docSyms)
	}
}

func upgradeRustSymbolsFromLSP(symSet map[string]model.Symbol, relPath string, docSyms []lspbridge.DocumentSymbol) {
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
// declarations and resolved static/trait calls.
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

// --- Rust Lexer ---

type rsTokKind uint8

const (
	rsTokIdent rsTokKind = iota + 1
	rsTokLifetime
	rsTokString
	rsTokNumber
	rsTokPunct
)

type rsToken struct {
	kind      rsTokKind
	text      string
	line      int
	startByte int
	endByte   int
}

func lexRust(src []byte) []rsToken {
	n := len(src)
	tokens := make([]rsToken, 0, n/6+8)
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
		// Whitespace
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

		// Nested block comment /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			continue
		}

		// Raw strings: r"...", r#"..."#, br#"..."#, cr#"..."#
		if rawEnd, ok := matchRawString(src, i); ok {
			tokLine := line
			advanceLines(i, rawEnd)
			tokens = append(tokens, rsToken{
				kind:      rsTokString,
				text:      string(src[i:rawEnd]),
				line:      tokLine,
				startByte: i,
				endByte:   rawEnd,
			})
			i = rawEnd
			continue
		}

		// Byte/C string literals b"...", c"..."
		if (c == 'b' || c == 'c') && i+1 < n && src[i+1] == '"' {
			tokLine := line
			end := scanNormalString(src, i+1)
			advanceLines(i, end)
			tokens = append(tokens, rsToken{
				kind:      rsTokString,
				text:      string(src[i:end]),
				line:      tokLine,
				startByte: i,
				endByte:   end,
			})
			i = end
			continue
		}

		// Byte char literal b'x'
		if c == 'b' && i+1 < n && src[i+1] == '\'' {
			tokLine := line
			end := scanCharLiteral(src, i+1)
			advanceLines(i, end)
			tokens = append(tokens, rsToken{
				kind:      rsTokString,
				text:      string(src[i:end]),
				line:      tokLine,
				startByte: i,
				endByte:   end,
			})
			i = end
			continue
		}

		// Normal string literal "..."
		if c == '"' {
			tokLine := line
			end := scanNormalString(src, i)
			advanceLines(i, end)
			tokens = append(tokens, rsToken{
				kind:      rsTokString,
				text:      string(src[i:end]),
				line:      tokLine,
				startByte: i,
				endByte:   end,
			})
			i = end
			continue
		}

		// Char literal vs lifetime ('a vs 'a' vs '\n')
		if c == '\'' {
			tokLine := line
			if isCharLiteral(src, i) {
				end := scanCharLiteral(src, i)
				advanceLines(i, end)
				tokens = append(tokens, rsToken{
					kind:      rsTokString,
					text:      string(src[i:end]),
					line:      tokLine,
					startByte: i,
					endByte:   end,
				})
				i = end
				continue
			}
			// Lifetime token `'ident` or `'_`
			j := i + 1
			for j < n && isIdentPart(src[j]) {
				j++
			}
			if j > i+1 {
				tokens = append(tokens, rsToken{
					kind:      rsTokLifetime,
					text:      string(src[i:j]),
					line:      tokLine,
					startByte: i,
					endByte:   j,
				})
				i = j
				continue
			}
			tokens = append(tokens, rsToken{
				kind:      rsTokPunct,
				text:      "'",
				line:      tokLine,
				startByte: i,
				endByte:   i + 1,
			})
			i++
			continue
		}

		// Numbers
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isIdentPart(src[i]) || (src[i] == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9')) {
				i++
			}
			tokens = append(tokens, rsToken{
				kind:      rsTokNumber,
				text:      string(src[start:i]),
				line:      line,
				startByte: start,
				endByte:   i,
			})
			continue
		}

		// Identifiers (including raw identifiers r#ident)
		if c == 'r' && i+2 < n && src[i+1] == '#' && isIdentStart(src[i+2]) {
			start := i
			i += 2
			for i < n && isIdentPart(src[i]) {
				i++
			}
			tokens = append(tokens, rsToken{
				kind:      rsTokIdent,
				text:      string(src[start:i]),
				line:      line,
				startByte: start,
				endByte:   i,
			})
			continue
		}
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentPart(src[i]) {
				i++
			}
			tokens = append(tokens, rsToken{
				kind:      rsTokIdent,
				text:      string(src[start:i]),
				line:      line,
				startByte: start,
				endByte:   i,
			})
			continue
		}

		// Multi-char punctuation
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "->", "=>", "..", "==", "!=", "<=", ">=", "&&", "||", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<", ">>":
				if two == ".." && i+2 < n && src[i+2] == '=' {
					tokens = append(tokens, rsToken{
						kind:      rsTokPunct,
						text:      "..=",
						line:      line,
						startByte: i,
						endByte:   i + 3,
					})
					i += 3
					continue
				}
				tokens = append(tokens, rsToken{
					kind:      rsTokPunct,
					text:      two,
					line:      line,
					startByte: i,
					endByte:   i + 2,
				})
				i += 2
				continue
			}
		}

		tokens = append(tokens, rsToken{
			kind:      rsTokPunct,
			text:      string(src[i : i+1]),
			line:      line,
			startByte: i,
			endByte:   i + 1,
		})
		i++
	}
	return tokens
}

func matchRawString(src []byte, i int) (int, bool) {
	n := len(src)
	pos := i
	if pos < n && (src[pos] == 'b' || src[pos] == 'c') {
		pos++
	}
	if pos >= n || src[pos] != 'r' {
		return 0, false
	}
	pos++
	hashes := 0
	for pos < n && src[pos] == '#' {
		hashes++
		pos++
	}
	if pos >= n || src[pos] != '"' {
		return 0, false
	}
	pos++
	for pos < n {
		if src[pos] == '"' {
			matched := true
			for k := 0; k < hashes; k++ {
				if pos+1+k >= n || src[pos+1+k] != '#' {
					matched = false
					break
				}
			}
			if matched {
				return pos + 1 + hashes, true
			}
		}
		pos++
	}
	return n, true
}

func scanNormalString(src []byte, quoteIdx int) int {
	n := len(src)
	i := quoteIdx + 1
	for i < n {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '"' {
			return i + 1
		}
		i++
	}
	return n
}

func isCharLiteral(src []byte, idx int) bool {
	n := len(src)
	if idx+2 >= n {
		return false
	}
	if src[idx+1] == '\\' {
		return true
	}
	if src[idx+1] != '\'' && src[idx+2] == '\'' {
		return true
	}
	return false
}

func scanCharLiteral(src []byte, quoteIdx int) int {
	n := len(src)
	i := quoteIdx + 1
	if i < n && src[i] == '\\' {
		i += 2
		for i < n && src[i] != '\'' && src[i] != '\n' {
			i++
		}
		if i < n && src[i] == '\'' {
			return i + 1
		}
		return i
	}
	if i+1 < n && src[i+1] == '\'' {
		return i + 2
	}
	return i
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// --- Rust Structural Parser Representation ---

type rsCallSite struct {
	callee        string // raw callee: "foo", "crate::a::b", "Type::fn", "recv.method"
	recv          string // for method calls: receiver expression head ("self", "codec", etc.)
	method        string // for method calls: method name
	lockRecvChain []string
	isMethod      bool
	isMacro       bool
	inMacro       bool
	isAwaited     bool
	isLockCall    bool
	line          int
}

type rsImplDecl struct {
	typeName    string
	traitName   string
	isTraitImpl bool
	line        int
}

type rsParsedFunc struct {
	sym            model.Symbol
	modPath        string
	isAsync        bool
	isUnsafe       bool
	implType       string
	implTrait      string
	bodyTokens     []rsToken
	paramTypes     map[string]string
	varTypes       map[string]string
	asyncMutexVars map[string]bool
	calls          []rsCallSite
	macroCalls     []string
}

type parsedRustFile struct {
	file         spi.ScopedFile
	src          []byte
	tokens       []rsToken
	crateName    string
	modPath      string
	moduleSymID  string
	symbols      []model.Symbol
	declBySimple map[string]model.Symbol
	declByPath   map[string]model.Symbol // symbolPath -> symbol
	useBindings  map[string]string       // localName -> full use path
	rawImports   []string
	modDecls     []string
	impls        []rsImplDecl
	fieldTypes   map[string]string // "Struct.field" -> type
	functions    []*rsParsedFunc
	stmtFacts    []spi.StmtFactSpec
	unresolved   []spi.UnresolvedRefSpec
}

func parseRustFile(sf spi.ScopedFile, content []byte) *parsedRustFile {
	rel := filepath.ToSlash(sf.Path)
	sf.Path = rel
	if sf.Layer == "" {
		sf.Layer = model.LayerProduction
	}

	modPath := sf.Package
	if modPath == "" {
		modPath = rustscope.CrateModulePath(rel, "", "crate")
	}
	crateName := modPath
	if idx := strings.Index(modPath, "::"); idx > 0 {
		crateName = modPath[:idx]
	}

	tokens := lexRust(content)
	totalLines := countRustLines(content)

	modSymID := identity.Format(identity.Parts{
		Lang:       identity.LangRust,
		ModuleID:   modPath,
		SymbolPath: "<module>",
	})
	modSym := model.Symbol{
		SymbolID:      modSymID,
		Language:      identity.LangRust,
		Kind:          "module",
		LangKind:      "mod",
		Name:          filepath.Base(rel),
		SimpleName:    filepath.Base(rel),
		QualifiedName: modPath,
		FilePath:      rel,
		StartLine:     1,
		EndLine:       totalLines,
		StartByte:     0,
		EndByte:       len(content),
		Layer:         sf.Layer,
		Provenance:    spi.TierASTStructural,
		IsReachable:   true,
	}

	pf := &parsedRustFile{
		file:         sf,
		src:          content,
		tokens:       tokens,
		crateName:    crateName,
		modPath:      modPath,
		moduleSymID:  modSymID,
		symbols:      []model.Symbol{modSym},
		declBySimple: make(map[string]model.Symbol),
		declByPath:   make(map[string]model.Symbol),
		useBindings:  make(map[string]string),
		fieldTypes:   make(map[string]string),
	}

	p := &rustParser{
		pf:      pf,
		toks:    tokens,
		seenSym: map[string]bool{modSymID: true},
	}
	p.parseBlockItems(0, len(tokens), modPath, sf.Layer, "", "")
	return pf
}

type rustParser struct {
	pf      *parsedRustFile
	toks    []rsToken
	seenSym map[string]bool
}

func (p *rustParser) addSym(s model.Symbol) {
	if p.seenSym[s.SymbolID] {
		return
	}
	p.seenSym[s.SymbolID] = true
	p.pf.symbols = append(p.pf.symbols, s)
	p.pf.declBySimple[s.SimpleName] = s
	if parsed, err := identity.Parse(s.SymbolID); err == nil {
		p.pf.declByPath[parsed.SymbolPath] = s
	}
}

func (p *rustParser) parseBlockItems(start, end int, modPath string, layer model.Layer, implType, implTrait string) {
	i := start
	for i < end {
		// Collect attributes #[...] / #![...]
		itemLayer := layer
		hasCfgTest := false
		for i < end && p.toks[i].text == "#" {
			attrStart := i
			if i+1 < end && p.toks[i+1].text == "!" {
				i++
			}
			if i+1 < end && p.toks[i+1].text == "[" {
				closeBracket := findMatchingBracket(p.toks, i+1, end, "[", "]")
				attrText := joinTokensText(p.toks[attrStart : closeBracket+1])
				if strings.Contains(attrText, "cfg") && strings.Contains(attrText, "test") {
					hasCfgTest = true
				}
				i = closeBracket + 1
				continue
			}
			break
		}
		if hasCfgTest {
			itemLayer = model.LayerTest
		}
		if i >= end {
			break
		}

		// Consume visibility / qualifiers
		isPub := false
		isAsync := false
		isUnsafe := false
		isConst := false
		consumedModifier := true
		for i < end && consumedModifier {
			tok := p.toks[i].text
			switch tok {
			case "pub":
				isPub = true
				i++
				if i < end && p.toks[i].text == "(" {
					i = findMatchingBracket(p.toks, i, end, "(", ")") + 1
				}
			case "async":
				isAsync = true
				i++
			case "unsafe":
				isUnsafe = true
				i++
			case "const":
				// Distinguish `const fn` vs `const NAME: T = ...`
				if i+1 < end && (p.toks[i+1].text == "fn" || p.toks[i+1].text == "unsafe" || p.toks[i+1].text == "extern") {
					isConst = true
					i++
				} else {
					consumedModifier = false
				}
			case "default":
				i++
			case "extern":
				i++
				if i < end && p.toks[i].kind == rsTokString {
					i++
				}
			default:
				consumedModifier = false
			}
		}
		_ = isPub
		_ = isConst
		if i >= end {
			break
		}

		kw := p.toks[i].text
		switch kw {
		case ";":
			i++
			continue

		case "use":
			semi := findNextTopPunct(p.toks, i+1, end, ";")
			p.parseUseStmt(i+1, semi)
			i = semi + 1
			continue

		case "mod":
			if i+1 < end && p.toks[i+1].kind == rsTokIdent {
				modName := p.toks[i+1].text
				startLine := p.toks[i].line
				startByte := p.toks[i].startByte
				if i+2 < end && p.toks[i+2].text == ";" {
					p.pf.modDecls = append(p.pf.modDecls, modName)
					i += 3
					continue
				}
				if i+2 < end && p.toks[i+2].text == "{" {
					closeBrace := findMatchingBracket(p.toks, i+2, end, "{", "}")
					subModPath := modPath + "::" + modName
					endLine := p.toks[closeBrace].line
					endByte := p.toks[closeBrace].endByte
					symID := identity.Format(identity.Parts{
						Lang:       identity.LangRust,
						ModuleID:   modPath,
						SymbolPath: modName,
					})
					p.addSym(model.Symbol{
						SymbolID:      symID,
						Language:      identity.LangRust,
						Kind:          "module",
						LangKind:      "mod",
						Name:          modName,
						SimpleName:    modName,
						QualifiedName: subModPath,
						FilePath:      p.pf.file.Path,
						StartLine:     startLine,
						EndLine:       endLine,
						StartByte:     startByte,
						EndByte:       endByte,
						Layer:         itemLayer,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					})
					p.parseBlockItems(i+3, closeBrace, subModPath, itemLayer, "", "")
					i = closeBrace + 1
					continue
				}
			}
			i++

		case "struct", "enum", "trait", "union":
			if i+1 < end && p.toks[i+1].kind == rsTokIdent {
				name := p.toks[i+1].text
				startLine := p.toks[i].line
				startByte := p.toks[i].startByte
				j := skipGenericsAndWhereToBodyOrSemi(p.toks, i+2, end)
				endLine := startLine
				endByte := p.toks[i+1].endByte
				kind := kw
				langKind := kw
				if kw == "trait" {
					kind = "interface"
				}
				if j < end && p.toks[j].text == "{" {
					closeBrace := findMatchingBracket(p.toks, j, end, "{", "}")
					endLine = p.toks[closeBrace].line
					endByte = p.toks[closeBrace].endByte
					symID := identity.Format(identity.Parts{
						Lang:       identity.LangRust,
						ModuleID:   modPath,
						SymbolPath: name,
					})
					p.addSym(model.Symbol{
						SymbolID:      symID,
						Language:      identity.LangRust,
						Kind:          kind,
						LangKind:      langKind,
						Name:          name,
						SimpleName:    name,
						QualifiedName: modPath + "::" + name,
						FilePath:      p.pf.file.Path,
						StartLine:     startLine,
						EndLine:       endLine,
						StartByte:     startByte,
						EndByte:       endByte,
						Layer:         itemLayer,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					})
					switch kw {
					case "struct":
						p.parseStructFields(j+1, closeBrace, name, modPath, itemLayer)
					case "trait":
						p.parseBlockItems(j+1, closeBrace, modPath, itemLayer, name, "")
					}
					i = closeBrace + 1
					continue
				}
				if j < end && p.toks[j].text == "(" {
					closeParen := findMatchingBracket(p.toks, j, end, "(", ")")
					semi := findNextTopPunct(p.toks, closeParen+1, end, ";")
					if semi < end {
						endLine = p.toks[semi].line
						endByte = p.toks[semi].endByte
					}
					symID := identity.Format(identity.Parts{
						Lang:       identity.LangRust,
						ModuleID:   modPath,
						SymbolPath: name,
					})
					p.addSym(model.Symbol{
						SymbolID:      symID,
						Language:      identity.LangRust,
						Kind:          kind,
						LangKind:      langKind,
						Name:          name,
						SimpleName:    name,
						QualifiedName: modPath + "::" + name,
						FilePath:      p.pf.file.Path,
						StartLine:     startLine,
						EndLine:       endLine,
						StartByte:     startByte,
						EndByte:       endByte,
						Layer:         itemLayer,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					})
					i = semi + 1
					continue
				}
				if j < end && p.toks[j].text == ";" {
					endLine = p.toks[j].line
					endByte = p.toks[j].endByte
					j++
				}
				symID := identity.Format(identity.Parts{
					Lang:       identity.LangRust,
					ModuleID:   modPath,
					SymbolPath: name,
				})
				p.addSym(model.Symbol{
					SymbolID:      symID,
					Language:      identity.LangRust,
					Kind:          kind,
					LangKind:      langKind,
					Name:          name,
					SimpleName:    name,
					QualifiedName: modPath + "::" + name,
					FilePath:      p.pf.file.Path,
					StartLine:     startLine,
					EndLine:       endLine,
					StartByte:     startByte,
					EndByte:       endByte,
					Layer:         itemLayer,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
				i = j
				continue
			}
			i++

		case "type", "const", "static":
			// Handle `type Alias = ...;`, `const X: T = ...;`, `static Y: T = ...;`
			j := i + 1
			if kw == "static" && j < end && p.toks[j].text == "mut" {
				j++
			}
			if j < end && p.toks[j].kind == rsTokIdent {
				name := p.toks[j].text
				startLine := p.toks[i].line
				startByte := p.toks[i].startByte
				semi := findNextTopPunct(p.toks, j+1, end, ";")
				endLine := startLine
				endByte := p.toks[j].endByte
				if semi < end {
					endLine = p.toks[semi].line
					endByte = p.toks[semi].endByte
				}
				kind := "constant"
				switch kw {
				case "type":
					kind = "type"
				case "static":
					kind = "variable"
				}
				symID := identity.Format(identity.Parts{
					Lang:       identity.LangRust,
					ModuleID:   modPath,
					SymbolPath: name,
				})
				p.addSym(model.Symbol{
					SymbolID:      symID,
					Language:      identity.LangRust,
					Kind:          kind,
					LangKind:      kw,
					Name:          name,
					SimpleName:    name,
					QualifiedName: modPath + "::" + name,
					FilePath:      p.pf.file.Path,
					StartLine:     startLine,
					EndLine:       endLine,
					StartByte:     startByte,
					EndByte:       endByte,
					Layer:         itemLayer,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
				i = semi + 1
				continue
			}
			i++

		case "impl":
			// impl<T> Trait for Type<T> where ... { ... } OR impl<T> Type<T> { ... }
			implLine := p.toks[i].line
			j := i + 1
			if j < end && p.toks[j].text == "<" {
				j = findMatchingBracket(p.toks, j, end, "<", ">") + 1
			}
			brace := findImplBodyBrace(p.toks, j, end)
			if brace < end && p.toks[brace].text == "{" {
				headerToks := p.toks[j:brace]
				trName, tyName, isTraitImpl := parseImplHeader(headerToks)
				if tyName != "" {
					if isTraitImpl && trName != "" {
						p.pf.impls = append(p.pf.impls, rsImplDecl{
							typeName:    tyName,
							traitName:   trName,
							isTraitImpl: true,
							line:        implLine,
						})
					}
					closeBrace := findMatchingBracket(p.toks, brace, end, "{", "}")
					p.parseBlockItems(brace+1, closeBrace, modPath, itemLayer, tyName, trName)
					i = closeBrace + 1
					continue
				}
			}
			i++

		case "fn":
			if i+1 < end && p.toks[i+1].kind == rsTokIdent {
				fnName := p.toks[i+1].text
				startLine := p.toks[i].line
				startByte := p.toks[i].startByte
				j := i + 2
				if j < end && p.toks[j].text == "<" {
					j = findMatchingBracket(p.toks, j, end, "<", ">") + 1
				}
				paramTypes := make(map[string]string)
				asyncVars := make(map[string]bool)
				sigEnd := j
				if j < end && p.toks[j].text == "(" {
					closeParen := findMatchingBracket(p.toks, j, end, "(", ")")
					paramTypes = parseRustParams(p.toks[j+1:closeParen], asyncVars)
					j = closeParen + 1
					sigEnd = closeParen + 1
				}
				// Scan until `{` or `;` at bracket depth 0
				bodyTokIdx := findBodyBraceOrSemi(p.toks, j, end)
				sig := strings.TrimSpace(string(p.pf.src[startByte:p.toks[minInt(sigEnd-1, len(p.toks)-1)].endByte]))
				if bodyTokIdx < end && p.toks[bodyTokIdx].text == "{" {
					closeBrace := findMatchingBracket(p.toks, bodyTokIdx, end, "{", "}")
					endLine := p.toks[closeBrace].line
					endByte := p.toks[closeBrace].endByte

					symPath, kind := buildRustFuncPath(fnName, implType, implTrait)
					langKind := "fn"
					if isAsync {
						langKind = "async fn"
					}
					symID := identity.Format(identity.Parts{
						Lang:       identity.LangRust,
						ModuleID:   modPath,
						SymbolPath: symPath,
					})
					sym := model.Symbol{
						SymbolID:      symID,
						Language:      identity.LangRust,
						Kind:          kind,
						LangKind:      langKind,
						Name:          fnName,
						SimpleName:    fnName,
						QualifiedName: modPath + "::" + symPath,
						FilePath:      p.pf.file.Path,
						StartLine:     startLine,
						EndLine:       endLine,
						StartByte:     startByte,
						EndByte:       endByte,
						Layer:         itemLayer,
						Signature:     sig,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					}
					p.addSym(sym)

					bodyToks := p.toks[bodyTokIdx : closeBrace+1]
					varTypes := copyStrMap(paramTypes)
					if varTypes == nil {
						varTypes = make(map[string]string)
					}
					collectRustLocalVarTypes(bodyToks, varTypes, asyncVars)
					calls, macroCalls, facts := scanRustBodyTokens(symID, bodyToks)
					p.pf.stmtFacts = append(p.pf.stmtFacts, facts...)
					p.pf.functions = append(p.pf.functions, &rsParsedFunc{
						sym:            sym,
						modPath:        modPath,
						isAsync:        isAsync,
						isUnsafe:       isUnsafe,
						implType:       implType,
						implTrait:      implTrait,
						bodyTokens:     bodyToks,
						paramTypes:     paramTypes,
						varTypes:       varTypes,
						asyncMutexVars: asyncVars,
						calls:          calls,
						macroCalls:     macroCalls,
					})

					i = closeBrace + 1
					continue
				}
				if bodyTokIdx < end && p.toks[bodyTokIdx].text == ";" {
					symPath, kind := buildRustFuncPath(fnName, implType, implTrait)
					symID := identity.Format(identity.Parts{
						Lang:       identity.LangRust,
						ModuleID:   modPath,
						SymbolPath: symPath,
					})
					p.addSym(model.Symbol{
						SymbolID:      symID,
						Language:      identity.LangRust,
						Kind:          kind,
						LangKind:      "fn",
						Name:          fnName,
						SimpleName:    fnName,
						QualifiedName: modPath + "::" + symPath,
						FilePath:      p.pf.file.Path,
						StartLine:     startLine,
						EndLine:       p.toks[bodyTokIdx].line,
						StartByte:     startByte,
						EndByte:       p.toks[bodyTokIdx].endByte,
						Layer:         itemLayer,
						Signature:     sig,
						Provenance:    spi.TierASTStructural,
						IsReachable:   true,
					})
					i = bodyTokIdx + 1
					continue
				}
			}
			i++

		case "macro_rules":
			// macro_rules! foo { ... }
			if i+2 < end && p.toks[i+1].text == "!" && p.toks[i+2].kind == rsTokIdent {
				name := p.toks[i+2].text
				startLine := p.toks[i].line
				startByte := p.toks[i].startByte
				if i+3 < end {
					openTok := p.toks[i+3].text
					closeTok := matchingCloseFor(openTok)
					if closeTok != "" {
						closeIdx := findMatchingBracket(p.toks, i+3, end, openTok, closeTok)
						symID := identity.Format(identity.Parts{
							Lang:       identity.LangRust,
							ModuleID:   modPath,
							SymbolPath: name,
						})
						p.addSym(model.Symbol{
							SymbolID:      symID,
							Language:      identity.LangRust,
							Kind:          "macro",
							LangKind:      "macro_rules",
							Name:          name,
							SimpleName:    name,
							QualifiedName: modPath + "::" + name,
							FilePath:      p.pf.file.Path,
							StartLine:     startLine,
							EndLine:       p.toks[closeIdx].line,
							StartByte:     startByte,
							EndByte:       p.toks[closeIdx].endByte,
							Layer:         itemLayer,
							Provenance:    spi.TierASTStructural,
							IsReachable:   true,
						})
						i = closeIdx + 1
						continue
					}
				}
			}
			i++

		default:
			// Top-level macro invocation: `ident!(...)` or `path::macro!(...)`
			if mEnd, mCalls, mNames, ok := tryScanTopMacro(p.toks, i, end); ok {
				if len(mCalls) > 0 || len(mNames) > 0 {
					p.pf.functions = append(p.pf.functions, &rsParsedFunc{
						sym:        p.pf.symbols[0], // module symbol
						modPath:    modPath,
						calls:      mCalls,
						macroCalls: mNames,
					})
				}
				i = mEnd
				continue
			}
			if p.toks[i].text == "{" {
				i = findMatchingBracket(p.toks, i, end, "{", "}") + 1
				continue
			}
			i++
		}
	}
}

func (p *rustParser) parseStructFields(start, end int, structName, modPath string, layer model.Layer) {
	i := start
	for i < end {
		// Skip attributes #[...]
		for i < end && p.toks[i].text == "#" && i+1 < end && p.toks[i+1].text == "[" {
			i = findMatchingBracket(p.toks, i+1, end, "[", "]") + 1
		}
		if i < end && p.toks[i].text == "pub" {
			i++
			if i < end && p.toks[i].text == "(" {
				i = findMatchingBracket(p.toks, i, end, "(", ")") + 1
			}
		}
		if i+2 < end && p.toks[i].kind == rsTokIdent && p.toks[i+1].text == ":" {
			fieldName := p.toks[i].text
			line := p.toks[i].line
			startByte := p.toks[i].startByte
			comma := findNextTopPunct(p.toks, i+2, end, ",")
			typeToks := p.toks[i+2 : comma]
			fieldType := extractOuterRustType(typeToks)
			if fieldType != "" {
				p.pf.fieldTypes[structName+"."+fieldName] = fieldType
			}
			endByte := p.toks[i].endByte
			if comma-1 >= i+2 && comma-1 < len(p.toks) {
				endByte = p.toks[comma-1].endByte
			}
			symID := identity.Format(identity.Parts{
				Lang:       identity.LangRust,
				ModuleID:   modPath,
				SymbolPath: structName + "::" + fieldName,
			})
			p.addSym(model.Symbol{
				SymbolID:      symID,
				Language:      identity.LangRust,
				Kind:          "field",
				LangKind:      "field",
				Name:          fieldName,
				SimpleName:    fieldName,
				QualifiedName: modPath + "::" + structName + "::" + fieldName,
				FilePath:      p.pf.file.Path,
				StartLine:     line,
				EndLine:       line,
				StartByte:     startByte,
				EndByte:       endByte,
				Layer:         layer,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			i = comma + 1
			continue
		}
		i++
	}
}

func (p *rustParser) parseUseStmt(start, end int) {
	if start >= end {
		return
	}
	var paths []useItem
	parseUseTree(p.toks[start:end], "", &paths)
	for _, item := range paths {
		if item.fullPath == "" {
			continue
		}
		p.pf.rawImports = append(p.pf.rawImports, item.fullPath)
		if item.localName != "" && item.localName != "*" {
			p.pf.useBindings[item.localName] = item.fullPath
		}
	}
}

type useItem struct {
	fullPath  string
	localName string
}

func parseUseTree(toks []rsToken, prefix string, out *[]useItem) {
	if len(toks) == 0 {
		return
	}
	// Find top-level commas separating sibling use trees.
	depthBrace, depthParen, depthBracket := 0, 0, 0
	segStart := 0
	for i := 0; i <= len(toks); i++ {
		split := i == len(toks)
		if !split {
			switch toks[i].text {
			case "{":
				depthBrace++
			case "}":
				depthBrace--
			case "(":
				depthParen++
			case ")":
				depthParen--
			case "[":
				depthBracket++
			case "]":
				depthBracket--
			case ",":
				if depthBrace == 0 && depthParen == 0 && depthBracket == 0 {
					split = true
				}
			}
		}
		if split {
			seg := toks[segStart:i]
			parseSingleUseTree(seg, prefix, out)
			segStart = i + 1
		}
	}
}

func parseSingleUseTree(toks []rsToken, prefix string, out *[]useItem) {
	if len(toks) == 0 {
		return
	}
	// Check for `{ ... }` group at the end
	for i, tok := range toks {
		if tok.text == "{" {
			closeIdx := findMatchingBracket(toks, i, len(toks), "{", "}")
			subPrefix := joinUsePrefix(prefix, toks[:i])
			parseUseTree(toks[i+1:closeIdx], subPrefix, out)
			return
		}
	}
	// Check for `as Alias`
	asIdx := -1
	for i, tok := range toks {
		if tok.text == "as" {
			asIdx = i
			break
		}
	}
	pathToks := toks
	alias := ""
	if asIdx >= 0 {
		pathToks = toks[:asIdx]
		if asIdx+1 < len(toks) {
			alias = toks[asIdx+1].text
		}
	}
	full := joinUsePrefix(prefix, pathToks)
	full = strings.TrimSuffix(full, "::self")
	if full == "" || full == "self" {
		full = prefix
	}
	if full == "" {
		return
	}
	localName := alias
	if localName == "" {
		if idx := strings.LastIndex(full, "::"); idx >= 0 {
			localName = full[idx+2:]
		} else {
			localName = full
		}
	}
	*out = append(*out, useItem{fullPath: full, localName: localName})
}

func joinUsePrefix(prefix string, toks []rsToken) string {
	var segs []string
	if prefix != "" {
		segs = append(segs, prefix)
	}
	for _, t := range toks {
		if t.text == "::" {
			continue
		}
		segs = append(segs, t.text)
	}
	return strings.Join(segs, "::")
}

func buildRustFuncPath(fnName, implType, implTrait string) (string, string) {
	if implType != "" && implTrait != "" {
		return fmt.Sprintf("<%s as %s>::%s", implType, implTrait, fnName), "method"
	}
	if implType != "" {
		return implType + "::" + fnName, "method"
	}
	return fnName, "function"
}

func parseImplHeader(toks []rsToken) (traitName, typeName string, isTraitImpl bool) {
	// Split at `for` at bracket/angle depth 0, stopping before `where`.
	end := len(toks)
	depth := 0
	forIdx := -1
	for i, t := range toks {
		switch t.text {
		case "<", "(", "[":
			depth++
		case ">", ")", "]":
			if depth > 0 {
				depth--
			}
		case "where":
			if depth == 0 {
				end = i
			}
		case "for":
			if depth == 0 && forIdx < 0 {
				forIdx = i
			}
		}
		if end < len(toks) {
			break
		}
	}
	if forIdx >= 0 {
		tr := extractLastPathIdent(toks[:forIdx])
		ty := extractLastPathIdent(toks[forIdx+1 : end])
		return tr, ty, true
	}
	return "", extractLastPathIdent(toks[:end]), false
}

func extractLastPathIdent(toks []rsToken) string {
	// Strip trailing generic args `<...>` before reading final identifier.
	depth := 0
	lastIdent := ""
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.text == "<" || t.text == "(" || t.text == "[" {
			depth++
			continue
		}
		if t.text == ">" || t.text == ")" || t.text == "]" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && t.kind == rsTokIdent && t.text != "dyn" && t.text != "impl" && t.text != "mut" {
			lastIdent = t.text
		}
	}
	return lastIdent
}

func extractOuterRustType(toks []rsToken) string {
	// For `Arc<Mutex<FrameCodec>>` or `&mut FrameCodec` or `FrameCodec`, find the
	// meaningful user type (unwrap `&`, `mut`, `Box`, `Arc`, `Rc`, `Option`, `Result`).
	var idents []string
	i := 0
	for i < len(toks) {
		t := toks[i]
		if t.text == "&" || t.kind == rsTokLifetime || t.text == "mut" || t.text == "dyn" || t.text == "impl" {
			i++
			continue
		}
		if t.kind == rsTokIdent {
			name := t.text
			switch name {
			case "Arc", "Rc", "Box", "Option", "Vec", "Mutex", "RwLock", "RefCell", "Cell", "Pin":
				if i+1 < len(toks) && toks[i+1].text == "<" {
					i += 2
					continue
				}
			}
			idents = append(idents, name)
		}
		if t.text == "<" {
			break
		}
		i++
	}
	if len(idents) == 0 {
		return ""
	}
	return idents[len(idents)-1]
}

func parseRustParams(toks []rsToken, asyncVars map[string]bool) map[string]string {
	out := make(map[string]string)
	depth := 0
	segStart := 0
	for i := 0; i <= len(toks); i++ {
		split := i == len(toks)
		if !split {
			switch toks[i].text {
			case "<", "(", "[", "{":
				depth++
			case ">", ")", "]", "}":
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
			for k := 0; k < len(seg); k++ {
				if seg[k].text == ":" && k > 0 {
					pName := seg[k-1].text
					if pName == "self" {
						continue
					}
					typeSlice := seg[k+1:]
					if isAsyncMutexTypeTokens(typeSlice) && asyncVars != nil {
						asyncVars[pName] = true
					}
					if ty := extractOuterRustType(typeSlice); ty != "" {
						out[pName] = ty
					}
					break
				}
			}
			segStart = i + 1
		}
	}
	return out
}

func isAsyncMutexTypeTokens(toks []rsToken) bool {
	joined := joinTokensText(toks)
	return strings.Contains(joined, "tokio::sync::") ||
		strings.Contains(joined, "futures::lock::") ||
		strings.Contains(joined, "async_std::sync::") ||
		strings.Contains(joined, "async_lock::")
}

func collectRustLocalVarTypes(toks []rsToken, varTypes map[string]string, asyncVars map[string]bool) {
	for i := 0; i+3 < len(toks); i++ {
		if toks[i].text != "let" {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].text == "mut" {
			j++
		}
		if j >= len(toks) || toks[j].kind != rsTokIdent {
			continue
		}
		varName := toks[j].text
		j++
		if j < len(toks) && toks[j].text == ":" {
			eq := findNextTopPunct(toks, j+1, len(toks), "=")
			semi := findNextTopPunct(toks, j+1, len(toks), ";")
			endTy := eq
			if semi < endTy {
				endTy = semi
			}
			typeSlice := toks[j+1 : endTy]
			if isAsyncMutexTypeTokens(typeSlice) && asyncVars != nil {
				asyncVars[varName] = true
			}
			if ty := extractOuterRustType(typeSlice); ty != "" {
				varTypes[varName] = ty
			}
			continue
		}
		if j < len(toks) && toks[j].text == "=" {
			semi := findNextTopPunct(toks, j+1, len(toks), ";")
			rhs := toks[j+1 : semi]
			if isAsyncMutexTypeTokens(rhs) && asyncVars != nil {
				asyncVars[varName] = true
			}
			if len(rhs) >= 3 && rhs[0].kind == rsTokIdent && (rhs[1].text == "::" || rhs[1].text == "{") {
				// e.g. `let codec = FrameCodec::new(...)` or `let c = FrameCodec { ... }`
				if isRustTypeName(rhs[0].text) {
					varTypes[varName] = rhs[0].text
				} else if rhs[0].text == "Arc" || rhs[0].text == "Box" || rhs[0].text == "Rc" {
					// Look inside Arc::new(Type::...)
					for k := 1; k+1 < len(rhs); k++ {
						if rhs[k].kind == rsTokIdent && isRustTypeName(rhs[k].text) && rhs[k].text != "Arc" && rhs[k].text != "Box" && rhs[k].text != "Rc" {
							varTypes[varName] = rhs[k].text
							break
						}
					}
				}
			}
		}
	}
}

func isRustTypeName(s string) bool {
	if s == "" {
		return false
	}
	r := rune(s[0])
	return unicode.IsUpper(r)
}

func tryScanTopMacro(toks []rsToken, start, end int) (int, []rsCallSite, []string, bool) {
	// Match optional path `a::b::macro!(...)`
	i := start
	if i >= end || toks[i].kind != rsTokIdent {
		return start, nil, nil, false
	}
	var pathSegs []string
	pathSegs = append(pathSegs, toks[i].text)
	i++
	for i+1 < end && toks[i].text == "::" && toks[i+1].kind == rsTokIdent {
		pathSegs = append(pathSegs, toks[i+1].text)
		i += 2
	}
	if i+1 >= end || toks[i].text != "!" {
		return start, nil, nil, false
	}
	openTok := toks[i+1].text
	closeTok := matchingCloseFor(openTok)
	if closeTok == "" {
		return start, nil, nil, false
	}
	closeIdx := findMatchingBracket(toks, i+1, end, openTok, closeTok)
	macroName := strings.Join(pathSegs, "::")
	var calls []rsCallSite
	var macros []string
	macros = append(macros, macroName)
	scanTokenSliceCalls(toks[i+2:closeIdx], true, &calls, &macros)
	next := closeIdx + 1
	if next < end && toks[next].text == ";" {
		next++
	}
	return next, calls, macros, true
}

func scanRustBodyTokens(ownerSymID string, bodyToks []rsToken) ([]rsCallSite, []string, []spi.StmtFactSpec) {
	var calls []rsCallSite
	var macroCalls []string
	var facts []spi.StmtFactSpec
	ord := 0

	scanTokenSliceCalls(bodyToks, false, &calls, &macroCalls)

	for i, tok := range bodyToks {
		switch tok.text {
		case "if":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactIf,
				StartLine:     tok.line,
				EndLine:       tok.line,
			})
		case "for", "while", "loop":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactLoop,
				StartLine:     tok.line,
				EndLine:       tok.line,
			})
		case "match":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactSwitchSelect,
				StartLine:     tok.line,
				EndLine:       tok.line,
			})
		case "return":
			ord++
			facts = append(facts, spi.StmtFactSpec{
				OwnerSymbolID: ownerSymID,
				StmtOrd:       ord,
				FactKind:      model.FactJumpReturn,
				StartLine:     tok.line,
				EndLine:       tok.line,
			})
		case "lock", "read", "write":
			if i > 0 && bodyToks[i-1].text == "." && i+1 < len(bodyToks) && bodyToks[i+1].text == "(" {
				ord++
				facts = append(facts, spi.StmtFactSpec{
					OwnerSymbolID: ownerSymID,
					StmtOrd:       ord,
					FactKind:      model.FactLockAcq,
					StartLine:     tok.line,
					EndLine:       tok.line,
					MetaTag:       tok.text,
				})
			}
		case "spawn":
			if i+1 < len(bodyToks) && bodyToks[i+1].text == "(" {
				ord++
				facts = append(facts, spi.StmtFactSpec{
					OwnerSymbolID: ownerSymID,
					StmtOrd:       ord,
					FactKind:      model.FactGoSpawn,
					StartLine:     tok.line,
					EndLine:       tok.line,
				})
			}
		}
	}
	for _, c := range calls {
		ord++
		meta := ""
		if c.inMacro {
			meta = "macro_call"
		}
		facts = append(facts, spi.StmtFactSpec{
			OwnerSymbolID: ownerSymID,
			StmtOrd:       ord,
			FactKind:      model.FactCallSite,
			StartLine:     c.line,
			EndLine:       c.line,
			MetaTag:       meta,
		})
	}
	return calls, macroCalls, facts
}

// scanTokenSliceCalls scans Rust tokens (including recursively inside macro
// invocation token trees `macro!(...)`, `macro![...]`, `macro!{...}`) for
// free calls, qualified path calls, and method calls.
func scanTokenSliceCalls(toks []rsToken, inMacro bool, calls *[]rsCallSite, macros *[]string) {
	n := len(toks)
	for i := 0; i < n; i++ {
		tok := toks[i]

		// Macro invocation: `path::macro!(...)` / `macro![...]` / `macro!{...}`
		if tok.text == "!" && i > 0 && toks[i-1].kind == rsTokIdent && i+1 < n {
			openTok := toks[i+1].text
			closeTok := matchingCloseFor(openTok)
			if closeTok != "" {
				// Reconstruct macro path backwards.
				mPath := collectBackwardPath(toks, i-1)
				*macros = append(*macros, mPath)
				*calls = append(*calls, rsCallSite{
					callee:  mPath,
					isMacro: true,
					inMacro: inMacro,
					line:    toks[i-1].line,
				})
				closeIdx := findMatchingBracket(toks, i+1, n, openTok, closeTok)
				// Recursively scan inside the macro invocation token tree!
				scanTokenSliceCalls(toks[i+2:closeIdx], true, calls, macros)
				i = closeIdx
				continue
			}
		}

		// Method call: `.<method>(` or `.<method>::<...>( `
		if tok.text == "." && i+1 < n && toks[i+1].kind == rsTokIdent {
			methodName := toks[i+1].text
			callParen := i + 2
			if callParen < n && toks[callParen].text == "::" && callParen+1 < n && toks[callParen+1].text == "<" {
				callParen = findMatchingBracket(toks, callParen+1, n, "<", ">") + 1
			}
			if callParen < n && toks[callParen].text == "(" {
				closeParen := findMatchingBracket(toks, callParen, n, "(", ")")
				isAwaited := closeParen+2 < n && toks[closeParen+1].text == "." && toks[closeParen+2].text == "await"
				isZeroArg := callParen+1 < n && toks[callParen+1].text == ")"
				isLockCall := isZeroArg && (methodName == "lock" || methodName == "read" || methodName == "write")
				recv := ""
				if i-1 >= 0 && toks[i-1].kind == rsTokIdent {
					recv = toks[i-1].text
				}
				var lockChain []string
				if isLockCall {
					lockChain = collectBackwardDotChain(toks, i-1)
				}
				*calls = append(*calls, rsCallSite{
					callee:        recv + "." + methodName,
					recv:          recv,
					method:        methodName,
					lockRecvChain: lockChain,
					isMethod:      true,
					inMacro:       inMacro,
					isAwaited:     isAwaited,
					isLockCall:    isLockCall,
					line:          toks[i+1].line,
				})
			}
			continue
		}

		// Free / qualified path call: `foo(` or `a::b::foo(` or `foo::<T>(`
		if tok.kind == rsTokIdent {
			// Skip if preceded by `.` (already handled as method call) or `fn` declaration.
			if i > 0 && (toks[i-1].text == "." || toks[i-1].text == "fn" || toks[i-1].text == "::") {
				continue
			}
			// Consume `::seg` chain
			endPath := i
			for endPath+2 < n && toks[endPath+1].text == "::" && toks[endPath+2].kind == rsTokIdent {
				endPath += 2
			}
			after := endPath + 1
			// Handle turbofish `::<T>`
			if after+1 < n && toks[after].text == "::" && toks[after+1].text == "<" {
				after = findMatchingBracket(toks, after+1, n, "<", ">") + 1
			}
			if after < n && toks[after].text == "(" {
				// Exclude control-flow / Rust value constructors if single ident
				if endPath == i && isIgnoredRustCallIdent(tok.text) {
					continue
				}
				closeParen := findMatchingBracket(toks, after, n, "(", ")")
				isAwaited := closeParen+2 < n && toks[closeParen+1].text == "." && toks[closeParen+2].text == "await"
				callee := collectPathRange(toks, i, endPath)
				*calls = append(*calls, rsCallSite{
					callee:    callee,
					inMacro:   inMacro,
					isAwaited: isAwaited,
					line:      tok.line,
				})
				i = endPath
			}
		}
	}
}

func collectBackwardDotChain(toks []rsToken, idx int) []string {
	if idx < 0 || idx >= len(toks) || toks[idx].kind != rsTokIdent {
		return nil
	}
	chain := []string{toks[idx].text}
	k := idx - 1
	for k >= 1 && toks[k].text == "." && toks[k-1].kind == rsTokIdent {
		chain = append([]string{toks[k-1].text}, chain...)
		k -= 2
	}
	return chain
}

func isIgnoredRustCallIdent(name string) bool {
	switch name {
	case "if", "while", "for", "match", "return", "Some", "None", "Ok", "Err", "sizeof", "alignof":
		return true
	}
	return false
}

func collectBackwardPath(toks []rsToken, idx int) string {
	segs := []string{toks[idx].text}
	k := idx - 1
	for k >= 1 && toks[k].text == "::" && toks[k-1].kind == rsTokIdent {
		segs = append([]string{toks[k-1].text}, segs...)
		k -= 2
	}
	return strings.Join(segs, "::")
}

func collectPathRange(toks []rsToken, start, end int) string {
	var segs []string
	for k := start; k <= end; k++ {
		if toks[k].text != "::" {
			segs = append(segs, toks[k].text)
		}
	}
	return strings.Join(segs, "::")
}

// --- Cross-file Index & Edge Resolution ---

type rustProjectIndex struct {
	symByID       map[string]model.Symbol
	byModAndPath  map[string]map[string]model.Symbol // modPath -> (symbolPath -> sym)
	bySimple      map[string][]model.Symbol
	traitImpls    map[string][]string // "Trait::method" -> []concreteMethodSymID
	typeBySimple  map[string][]model.Symbol
	traitBySimple map[string][]model.Symbol
	fieldTypes    map[string]string
}

func buildRustProjectIndex(files []*parsedRustFile) *rustProjectIndex {
	idx := &rustProjectIndex{
		symByID:       make(map[string]model.Symbol),
		byModAndPath:  make(map[string]map[string]model.Symbol),
		bySimple:      make(map[string][]model.Symbol),
		traitImpls:    make(map[string][]string),
		typeBySimple:  make(map[string][]model.Symbol),
		traitBySimple: make(map[string][]model.Symbol),
		fieldTypes:    make(map[string]string),
	}
	for _, pf := range files {
		for k, v := range pf.fieldTypes {
			idx.fieldTypes[k] = v
		}
		for _, s := range pf.symbols {
			idx.symByID[s.SymbolID] = s
			if s.Kind == "module" {
				continue
			}
			parts, err := identity.Parse(s.SymbolID)
			if err == nil {
				if idx.byModAndPath[parts.ModuleID] == nil {
					idx.byModAndPath[parts.ModuleID] = make(map[string]model.Symbol)
				}
				idx.byModAndPath[parts.ModuleID][parts.SymbolPath] = s
			}
			idx.bySimple[s.SimpleName] = append(idx.bySimple[s.SimpleName], s)
			switch s.Kind {
			case "struct", "enum", "type":
				idx.typeBySimple[s.SimpleName] = append(idx.typeBySimple[s.SimpleName], s)
			case "interface":
				idx.traitBySimple[s.SimpleName] = append(idx.traitBySimple[s.SimpleName], s)
			}
		}
		for _, fn := range pf.functions {
			if fn.implType != "" && fn.implTrait != "" {
				key := fn.implTrait + "::" + fn.sym.SimpleName
				idx.traitImpls[key] = append(idx.traitImpls[key], fn.sym.SymbolID)
			}
		}
	}
	return idx
}

func resolveRustFileEdges(
	pf *parsedRustFile,
	byPath map[string]*parsedRustFile,
	byMod map[string]*parsedRustFile,
	idx *rustProjectIndex,
	outsideSyms map[string]model.Symbol,
) []spi.EdgeSpec {
	var edges []spi.EdgeSpec
	addOutside := func(modID, symPath, kind, simple string) string {
		id := identity.Format(identity.Parts{
			Lang:       identity.LangRust,
			ModuleID:   modID,
			SymbolPath: symPath,
		})
		if _, exists := idx.symByID[id]; exists {
			return id
		}
		if outsideSyms != nil {
			if _, exists := outsideSyms[id]; !exists {
				outsideSyms[id] = model.Symbol{
					SymbolID:      id,
					Language:      identity.LangRust,
					Kind:          kind,
					LangKind:      kind,
					Name:          simple,
					SimpleName:    simple,
					QualifiedName: modID + "::" + symPath,
					Layer:         model.LayerOutside,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				}
			}
		}
		return id
	}

	// 1. Module import edges from `mod foo;` and `use ...;`
	for _, modName := range pf.modDecls {
		for _, cand := range resolveModDeclPaths(pf.file.Path, modName) {
			if target, ok := byPath[cand]; ok {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: pf.moduleSymID,
					DstSymbolID: target.moduleSymID,
					KindID:      model.EdgeImports,
					Line:        1,
					Provenance:  spi.TierASTStructural,
				})
			}
		}
	}
	for _, usePath := range pf.rawImports {
		resolved := resolveRustUsePath(pf.modPath, pf.crateName, usePath)
		if targetSym, ok := resolveRustFullPath(resolved, pf, byMod, idx); ok {
			edges = append(edges, spi.EdgeSpec{
				SrcSymbolID: pf.moduleSymID,
				DstSymbolID: targetSym.SymbolID,
				KindID:      model.EdgeImports,
				Line:        1,
				Provenance:  spi.TierASTStructural,
			})
			continue
		}
		for _, candMod := range modPrefixes(resolved) {
			if targetPF, ok := byMod[candMod]; ok && targetPF.file.Path != pf.file.Path {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: pf.moduleSymID,
					DstSymbolID: targetPF.moduleSymID,
					KindID:      model.EdgeImports,
					Line:        1,
					Provenance:  spi.TierASTStructural,
				})
				break
			}
		}
	}

	// 2. Trait implementation edges (`impl Trait for Type` -> EdgeImplements)
	for _, imp := range pf.impls {
		typeSym, okType := resolveRustTypeOrTrait(imp.typeName, pf, byMod, idx, true)
		traitSym, okTrait := resolveRustTypeOrTrait(imp.traitName, pf, byMod, idx, false)
		srcID := ""
		dstID := ""
		if okType {
			srcID = typeSym.SymbolID
		}
		if okTrait {
			dstID = traitSym.SymbolID
		} else if useFull, ok := pf.useBindings[imp.traitName]; ok {
			resolved := resolveRustUsePath(pf.modPath, pf.crateName, useFull)
			modPart, symPart := splitRustModuleAndSymbol(resolved)
			dstID = addOutside(modPart, symPart, "interface", imp.traitName)
		} else if imp.traitName != "" {
			dstID = addOutside("std", imp.traitName, "interface", imp.traitName)
		}
		if srcID != "" && dstID != "" {
			edges = append(edges, spi.EdgeSpec{
				SrcSymbolID:  srcID,
				DstSymbolID:  dstID,
				KindID:       model.EdgeImplements,
				Line:         imp.line,
				Provenance:   spi.TierASTStructural,
				DispatchKind: "trait_impl",
			})
		}
	}

	// 3. Call & dispatch edges inside functions, trait methods, and macro invocations.
	for _, fn := range pf.functions {
		// If this function is a trait impl method, emit EdgeImplements to the trait method if present.
		if fn.implTrait != "" {
			if traitSym, ok := resolveRustTypeOrTrait(fn.implTrait, pf, byMod, idx, false); ok {
				if parsed, err := identity.Parse(traitSym.SymbolID); err == nil {
					if traitMeth, ok := idx.byModAndPath[parsed.ModuleID][fn.implTrait+"::"+fn.sym.SimpleName]; ok {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID:  fn.sym.SymbolID,
							DstSymbolID:  traitMeth.SymbolID,
							KindID:       model.EdgeImplements,
							Line:         fn.sym.StartLine,
							Provenance:   spi.TierASTStructural,
							DispatchKind: "trait_impl",
						})
					}
				}
			}
		}

		for _, c := range fn.calls {
			if c.isMacro {
				if targetSym, ok := resolveRustCallPath(c.callee, pf, byMod, idx); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  targetSym.SymbolID,
						KindID:       model.EdgeCalls,
						Line:         c.line,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "macro",
					})
					if c.isAwaited {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID:  fn.sym.SymbolID,
							DstSymbolID:  targetSym.SymbolID,
							KindID:       model.EdgeAwaits,
							Line:         c.line,
							Provenance:   spi.TierASTStructural,
							DispatchKind: "rust_await",
						})
					}
				}
				continue
			}

			if c.isMethod {
				if c.isLockCall && fn.sym.Kind != "module" && len(c.lockRecvChain) > 0 {
					if lockID := resolveRustLockTarget(fn, c.lockRecvChain, pf, byMod, idx, addOutside); lockID != "" {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID:  fn.sym.SymbolID,
							DstSymbolID:  lockID,
							KindID:       model.EdgeAcquiresLock,
							Line:         c.line,
							Provenance:   spi.TierASTStructural,
							DispatchKind: "rust_lock",
						})
					}
				}
				dispatchKind := ""
				if c.inMacro {
					dispatchKind = "macro_call"
				}
				if targetID, ok := resolveRustMethodCall(fn, c, pf, byMod, idx); ok {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  targetID,
						KindID:       model.EdgeCalls,
						Line:         c.line,
						Provenance:   spi.TierASTStructural,
						DispatchKind: dispatchKind,
					})
					if c.isAwaited {
						edges = append(edges, spi.EdgeSpec{
							SrcSymbolID:  fn.sym.SymbolID,
							DstSymbolID:  targetID,
							KindID:       model.EdgeAwaits,
							Line:         c.line,
							Provenance:   spi.TierASTStructural,
							DispatchKind: "rust_await",
						})
					}
				}
				continue
			}

			// Path or free call (including calls scanned inside macro invocations).
			if targetSym, ok := resolveRustCallPath(c.callee, pf, byMod, idx); ok {
				dk := ""
				if c.inMacro {
					dk = "macro_call"
				}
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID:  fn.sym.SymbolID,
					DstSymbolID:  targetSym.SymbolID,
					KindID:       model.EdgeCalls,
					Line:         c.line,
					Provenance:   spi.TierASTStructural,
					DispatchKind: dk,
				})
				if c.isAwaited {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  targetSym.SymbolID,
						KindID:       model.EdgeAwaits,
						Line:         c.line,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "rust_await",
					})
				}
				continue
			}

			// Check outside crate call (e.g., `tokio::spawn`, `std::mem::drop`, imported external).
			if extID, ok := resolveExternalRustCall(c.callee, pf, addOutside); ok {
				edges = append(edges, spi.EdgeSpec{
					SrcSymbolID: fn.sym.SymbolID,
					DstSymbolID: extID,
					KindID:      model.EdgeCalls,
					Line:        c.line,
					Provenance:  spi.TierASTStructural,
				})
				if c.isAwaited {
					edges = append(edges, spi.EdgeSpec{
						SrcSymbolID:  fn.sym.SymbolID,
						DstSymbolID:  extID,
						KindID:       model.EdgeAwaits,
						Line:         c.line,
						Provenance:   spi.TierASTStructural,
						DispatchKind: "rust_await",
					})
				}
			}
		}
	}

	return dedupSortRustEdges(edges)
}

func resolveRustLockTarget(
	fn *rsParsedFunc,
	chain []string,
	pf *parsedRustFile,
	byMod map[string]*parsedRustFile,
	idx *rustProjectIndex,
	addOutside func(modID, symPath, kind, simple string) string,
) string {
	if len(chain) == 0 {
		return ""
	}
	fnSymPath := fn.sym.SimpleName
	if p, err := identity.Parse(fn.sym.SymbolID); err == nil && p.SymbolPath != "" {
		fnSymPath = p.SymbolPath
	}

	if len(chain) >= 2 {
		curType := ""
		switch chain[0] {
		case "self", "Self":
			curType = fn.implType
		default:
			if ty, ok := fn.varTypes[chain[0]]; ok {
				curType = ty
			} else if fn.implType != "" {
				curType = idx.fieldTypes[fn.implType+"."+chain[0]]
			}
		}
		for _, seg := range chain[1 : len(chain)-1] {
			if curType == "" {
				break
			}
			curType = idx.fieldTypes[curType+"."+seg]
		}
		fieldName := chain[len(chain)-1]
		if curType != "" {
			fieldPath := curType + "::" + fieldName
			if s, ok := lookupMethodAcrossModules(fieldPath, curType, pf, byMod, idx); ok {
				return s.SymbolID
			}
			return addOutside(fn.modPath, fieldPath, "field", fieldName)
		}
		// Fallback to unique in-project struct field with matching name.
		var fieldCands []model.Symbol
		for _, s := range idx.bySimple[fieldName] {
			if s.Kind == "field" {
				fieldCands = append(fieldCands, s)
			}
		}
		if len(fieldCands) == 1 {
			return fieldCands[0].SymbolID
		}
		return addOutside(fn.modPath, fnSymPath+"::"+strings.Join(chain, "."), "mutex", fieldName)
	}

	// Single identifier receiver: e.g. `GLOBAL_LOCK.lock()` or `mu.lock()`.
	ident := chain[0]
	if s, ok := pf.declByPath[ident]; ok && (s.Kind == "variable" || s.Kind == "constant") {
		return s.SymbolID
	}
	if useFull, ok := pf.useBindings[ident]; ok {
		resolved := resolveRustUsePath(pf.modPath, pf.crateName, useFull)
		if s, ok := resolveRustFullPath(resolved, pf, byMod, idx); ok {
			return s.SymbolID
		}
	}
	return addOutside(fn.modPath, fnSymPath+"::"+ident, "mutex", ident)
}

func resolveRustMethodCall(
	fn *rsParsedFunc,
	c rsCallSite,
	pf *parsedRustFile,
	byMod map[string]*parsedRustFile,
	idx *rustProjectIndex,
) (string, bool) {
	recvType := ""
	switch c.recv {
	case "self", "Self":
		recvType = fn.implType
	default:
		if ty, ok := fn.varTypes[c.recv]; ok {
			recvType = ty
		} else if fn.implType != "" {
			if ft, ok := idx.fieldTypes[fn.implType+"."+c.recv]; ok {
				recvType = ft
			}
		}
	}

	if recvType != "" {
		// 1. Try inherent method `<Type>::<method>`
		inherentPath := recvType + "::" + c.method
		if sym, ok := lookupMethodAcrossModules(inherentPath, recvType, pf, byMod, idx); ok {
			return sym.SymbolID, true
		}
		// 2. Try trait impl `<Type as Trait>::<method>`
		prefix := "<" + recvType + " as "
		suffix := ">::" + c.method
		for _, candidate := range idx.bySimple[c.method] {
			if p, err := identity.Parse(candidate.SymbolID); err == nil {
				if strings.HasPrefix(p.SymbolPath, prefix) && strings.HasSuffix(p.SymbolPath, suffix) {
					return candidate.SymbolID, true
				}
			}
		}
		// 3. If recvType is a trait (e.g. `T: Trait` or `&dyn Trait`), check trait method & impls
		if sym, ok := lookupMethodAcrossModules(recvType+"::"+c.method, recvType, pf, byMod, idx); ok {
			return sym.SymbolID, true
		}
		if impls := idx.traitImpls[recvType+"::"+c.method]; len(impls) > 0 {
			return impls[0], true
		}
	}

	// Fallback: unique simple method name in same file or project.
	if localSym, ok := pf.declBySimple[c.method]; ok && (localSym.Kind == "method" || localSym.Kind == "function") {
		return localSym.SymbolID, true
	}
	return "", false
}

func lookupMethodAcrossModules(symPath, typeName string, pf *parsedRustFile, byMod map[string]*parsedRustFile, idx *rustProjectIndex) (model.Symbol, bool) {
	if s, ok := pf.declByPath[symPath]; ok {
		return s, true
	}
	if typeSym, ok := resolveRustTypeOrTrait(typeName, pf, byMod, idx, true); ok {
		if p, err := identity.Parse(typeSym.SymbolID); err == nil {
			if s, ok := idx.byModAndPath[p.ModuleID][symPath]; ok {
				return s, true
			}
		}
	}
	for _, s := range idx.bySimple[identity.SimpleName(symPath)] {
		if p, err := identity.Parse(s.SymbolID); err == nil && p.SymbolPath == symPath {
			return s, true
		}
	}
	return model.Symbol{}, false
}

func resolveRustCallPath(callee string, pf *parsedRustFile, byMod map[string]*parsedRustFile, idx *rustProjectIndex) (model.Symbol, bool) {
	if !strings.Contains(callee, "::") {
		if s, ok := pf.declBySimple[callee]; ok {
			return s, true
		}
		if useFull, ok := pf.useBindings[callee]; ok {
			resolved := resolveRustUsePath(pf.modPath, pf.crateName, useFull)
			if s, ok := resolveRustFullPath(resolved, pf, byMod, idx); ok {
				return s, true
			}
		}
		// Check same-crate functions by simple name if unambiguous.
		cands := idx.bySimple[callee]
		if len(cands) == 1 {
			return cands[0], true
		}
		return model.Symbol{}, false
	}

	resolved := resolveRustUsePath(pf.modPath, pf.crateName, callee)
	if s, ok := resolveRustFullPath(resolved, pf, byMod, idx); ok {
		return s, true
	}
	// Try first segment as imported alias: e.g. `FrameCodec::decode` or `codec::decode`
	if sep := strings.Index(callee, "::"); sep > 0 {
		head := callee[:sep]
		tail := callee[sep+2:]
		if useFull, ok := pf.useBindings[head]; ok {
			base := resolveRustUsePath(pf.modPath, pf.crateName, useFull)
			if s, ok := resolveRustFullPath(base+"::"+tail, pf, byMod, idx); ok {
				return s, true
			}
		}
		// Associated function `Type::method` in same file or trait impl
		if s, ok := pf.declByPath[callee]; ok {
			return s, true
		}
		if s, ok := lookupMethodAcrossModules(callee, head, pf, byMod, idx); ok {
			return s, true
		}
		// Trait impl `<Type as Trait>::method` when called via `Type::method`
		prefix := "<" + head + " as "
		suffix := ">::" + tail
		for _, candidate := range idx.bySimple[tail] {
			if p, err := identity.Parse(candidate.SymbolID); err == nil {
				if strings.HasPrefix(p.SymbolPath, prefix) && strings.HasSuffix(p.SymbolPath, suffix) {
					return candidate, true
				}
			}
		}
	}
	return model.Symbol{}, false
}

func resolveRustFullPath(full string, pf *parsedRustFile, byMod map[string]*parsedRustFile, idx *rustProjectIndex) (model.Symbol, bool) {
	// Try splitting at last `::` or last two `::` (for `Type::method`).
	segs := strings.Split(full, "::")
	if len(segs) >= 2 {
		modPart := strings.Join(segs[:len(segs)-1], "::")
		symPart := segs[len(segs)-1]
		if m := idx.byModAndPath[modPart]; m != nil {
			if s, ok := m[symPart]; ok {
				return s, true
			}
		}
	}
	if len(segs) >= 3 {
		modPart := strings.Join(segs[:len(segs)-2], "::")
		symPart := segs[len(segs)-2] + "::" + segs[len(segs)-1]
		if m := idx.byModAndPath[modPart]; m != nil {
			if s, ok := m[symPart]; ok {
				return s, true
			}
		}
	}
	_ = pf
	_ = byMod
	return model.Symbol{}, false
}

func resolveRustTypeOrTrait(name string, pf *parsedRustFile, byMod map[string]*parsedRustFile, idx *rustProjectIndex, isType bool) (model.Symbol, bool) {
	if s, ok := pf.declByPath[name]; ok {
		return s, true
	}
	if useFull, ok := pf.useBindings[name]; ok {
		resolved := resolveRustUsePath(pf.modPath, pf.crateName, useFull)
		if s, ok := resolveRustFullPath(resolved, pf, byMod, idx); ok {
			return s, true
		}
	}
	if isType {
		if list := idx.typeBySimple[name]; len(list) > 0 {
			return list[0], true
		}
	} else {
		if list := idx.traitBySimple[name]; len(list) > 0 {
			return list[0], true
		}
	}
	return model.Symbol{}, false
}

func resolveExternalRustCall(callee string, pf *parsedRustFile, addOutside func(modID, symPath, kind, simple string) string) (string, bool) {
	full := callee
	if !strings.Contains(callee, "::") {
		if useFull, ok := pf.useBindings[callee]; ok {
			full = useFull
		} else {
			return "", false
		}
	} else if sep := strings.Index(callee, "::"); sep > 0 {
		head := callee[:sep]
		if useFull, ok := pf.useBindings[head]; ok {
			full = useFull + callee[sep:]
		}
	}
	if strings.HasPrefix(full, "crate::") || strings.HasPrefix(full, "super::") || strings.HasPrefix(full, "self::") {
		return "", false
	}
	if strings.HasPrefix(full, pf.crateName+"::") {
		return "", false
	}
	modID, symPath := splitRustModuleAndSymbol(full)
	if modID == "" || symPath == "" {
		return "", false
	}
	return addOutside(modID, symPath, "function", identity.SimpleName(symPath)), true
}

func splitRustModuleAndSymbol(full string) (string, string) {
	idx := strings.LastIndex(full, "::")
	if idx <= 0 {
		return "extern", full
	}
	return full[:idx], full[idx+2:]
}

func resolveRustUsePath(curMod, crateName, usePath string) string {
	switch {
	case strings.HasPrefix(usePath, "crate::"):
		return crateName + "::" + strings.TrimPrefix(usePath, "crate::")
	case usePath == "crate":
		return crateName
	case strings.HasPrefix(usePath, "self::"):
		return curMod + "::" + strings.TrimPrefix(usePath, "self::")
	case strings.HasPrefix(usePath, "super::"):
		parent := curMod
		rest := usePath
		for strings.HasPrefix(rest, "super::") {
			rest = strings.TrimPrefix(rest, "super::")
			if idx := strings.LastIndex(parent, "::"); idx > 0 {
				parent = parent[:idx]
			}
		}
		if rest == "" {
			return parent
		}
		return parent + "::" + rest
	default:
		return usePath
	}
}

func modPrefixes(mod string) []string {
	var out []string
	cur := mod
	for cur != "" {
		out = append(out, cur)
		idx := strings.LastIndex(cur, "::")
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
	}
	return out
}

func resolveModDeclPaths(curRelPath, modName string) []string {
	dir := filepath.ToSlash(filepath.Dir(curRelPath))
	base := filepath.Base(curRelPath)
	if base == "lib.rs" || base == "main.rs" || base == "mod.rs" {
		if dir == "." || dir == "" {
			return []string{modName + ".rs", modName + "/mod.rs"}
		}
		return []string{dir + "/" + modName + ".rs", dir + "/" + modName + "/mod.rs"}
	}
	stem := strings.TrimSuffix(base, ".rs")
	if dir == "." || dir == "" {
		return []string{stem + "/" + modName + ".rs", stem + "/" + modName + "/mod.rs"}
	}
	return []string{dir + "/" + stem + "/" + modName + ".rs", dir + "/" + stem + "/" + modName + "/mod.rs"}
}

// --- Token & Slice Helpers ---

func findMatchingBracket(toks []rsToken, openIdx, end int, openStr, closeStr string) int {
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

func findNextTopPunct(toks []rsToken, start, end int, target string) int {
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

func skipGenericsAndWhereToBodyOrSemi(toks []rsToken, start, end int) int {
	depthAngle, depthParen, depthBracket := 0, 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthAngle == 0 && depthParen == 0 && depthBracket == 0 {
			if t == "{" || t == ";" || t == "(" {
				return i
			}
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

func findImplBodyBrace(toks []rsToken, start, end int) int {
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

func findBodyBraceOrSemi(toks []rsToken, start, end int) int {
	depthAngle, depthParen, depthBracket := 0, 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthAngle == 0 && depthParen == 0 && depthBracket == 0 && (t == "{" || t == ";") {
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

func matchingCloseFor(open string) string {
	switch open {
	case "(":
		return ")"
	case "[":
		return "]"
	case "{":
		return "}"
	default:
		return ""
	}
}

func joinTokensText(toks []rsToken) string {
	var b strings.Builder
	for _, t := range toks {
		b.WriteString(t.text)
	}
	return b.String()
}

func readRustScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func countRustLines(content []byte) int {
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

func dedupSortRustEdges(in []spi.EdgeSpec) []spi.EdgeSpec {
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

func copyStrMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
