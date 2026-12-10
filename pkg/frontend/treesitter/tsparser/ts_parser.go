// Package tsparser implements the Pure-Go TypeScript/TSX/JavaScript/JSX
// Concrete Syntax Tree parser backend for pkg/frontend/treesitter.
package tsparser

import (
	"context"
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter/cst"
	"strings"
	"unicode"
	"unicode/utf8"
)

type pureGoTSBackend struct{}

// NewPureGoTSBackend returns the built-in Pure-Go CSTBackend supporting
// TypeScript ("ts"), TSX ("tsx"), JavaScript ("js"), and JSX ("jsx").
func NewPureGoTSBackend() cst.CSTBackend {
	return pureGoTSBackend{}
}

// NewBackend returns the built-in Pure-Go TypeScript/JavaScript CSTBackend.
func NewBackend() cst.CSTBackend {
	return NewPureGoTSBackend()
}

func (pureGoTSBackend) Supports(lang string) bool {
	switch cst.NormalizeGrammar(lang) {
	case "ts", "tsx", "js", "jsx":
		return true
	default:
		return false
	}
}

func (pureGoTSBackend) NewParser(lang string) (cst.CSTParser, error) {
	norm := cst.NormalizeGrammar(lang)
	switch norm {
	case "ts", "tsx", "js", "jsx":
		return &pureGoTSParser{
			isTS:  norm == "ts" || norm == "tsx",
			isJSX: norm == "tsx" || norm == "jsx",
		}, nil
	default:
		return nil, cst.ErrUnsupportedGrammar
	}
}

type pureGoTSParser struct {
	isTS  bool
	isJSX bool
}

func (p *pureGoTSParser) Parse(ctx context.Context, src []byte) (*cst.Tree, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := parseTSSource(ctx, src, p.isTS, p.isJSX)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cst.NewTree(root, nil), nil
}

func (p *pureGoTSParser) Reset() {}
func (p *pureGoTSParser) Close() {}

// --- Lexer ---

type tokKind uint8

const (
	tokEOF tokKind = iota
	tokIdent
	tokNumber
	tokString
	tokTemplateFull
	tokTemplateHead
	tokTemplateMid
	tokTemplateTail
	tokRegex
	tokPunct
	tokError
)

type tsToken struct {
	kind      tokKind
	lit       string
	start     uint
	end       uint
	lineBreak bool
}

type lexerState struct {
	pos       int
	lastEnd   uint
	canRegex  bool
	tmplStack []int
	cur       tsToken
	hasCur    bool
}

type tsLexer struct {
	ctx        context.Context
	src        []byte
	lineStarts []int
	pos        int
	lastEnd    uint
	canRegex   bool
	tmplStack  []int
	cur        tsToken
	hasCur     bool
	steps      int
}

func newTSLexer(ctx context.Context, src []byte) *tsLexer {
	lineStarts := make([]int, 1, 64)
	lineStarts[0] = 0
	for i, b := range src {
		if b == '\n' {
			lineStarts = append(lineStarts, i+1)
		}
	}
	return &tsLexer{
		ctx:        ctx,
		src:        src,
		lineStarts: lineStarts,
		canRegex:   true,
	}
}

func (l *tsLexer) pointAt(offset uint) cst.Point {
	off := int(offset)
	if off < 0 {
		off = 0
	}
	if off > len(l.src) {
		off = len(l.src)
	}
	// Binary search for line index.
	lo, hi := 0, len(l.lineStarts)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if l.lineStarts[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return cst.Point{
		Row:    uint(lo),
		Column: uint(off - l.lineStarts[lo]),
	}
}

func (l *tsLexer) save() lexerState {
	var stackCopy []int
	if len(l.tmplStack) > 0 {
		stackCopy = make([]int, len(l.tmplStack))
		copy(stackCopy, l.tmplStack)
	}
	return lexerState{
		pos:       l.pos,
		lastEnd:   l.lastEnd,
		canRegex:  l.canRegex,
		tmplStack: stackCopy,
		cur:       l.cur,
		hasCur:    l.hasCur,
	}
}

func (l *tsLexer) restore(st lexerState) {
	l.pos = st.pos
	l.lastEnd = st.lastEnd
	l.canRegex = st.canRegex
	l.tmplStack = st.tmplStack
	l.cur = st.cur
	l.hasCur = st.hasCur
}

func (l *tsLexer) peek() tsToken {
	if !l.hasCur {
		l.cur = l.scanNext()
		l.hasCur = true
	}
	return l.cur
}

func (l *tsLexer) next() tsToken {
	tok := l.peek()
	l.hasCur = false
	if tok.kind != tokEOF {
		l.lastEnd = tok.end
	}
	return tok
}

func (l *tsLexer) skipWhitespaceAndComments() bool {
	sawNL := false
	n := len(l.src)
	for l.pos < n {
		c := l.src[l.pos]
		switch c {
		case ' ', '\t', '\r', '\v', '\f':
			l.pos++
		case '\n':
			sawNL = true
			l.pos++
		case '/':
			if l.pos+1 < n {
				if l.src[l.pos+1] == '/' {
					l.pos += 2
					for l.pos < n && l.src[l.pos] != '\n' {
						l.pos++
					}
					continue
				}
				if l.src[l.pos+1] == '*' {
					l.pos += 2
					for l.pos+1 < n && (l.src[l.pos] != '*' || l.src[l.pos+1] != '/') {
						if l.src[l.pos] == '\n' {
							sawNL = true
						}
						l.pos++
					}
					if l.pos+1 < n {
						l.pos += 2
					} else {
						l.pos = n
					}
					continue
				}
			}
			return sawNL
		default:
			if c >= 0x80 {
				r, w := utf8.DecodeRune(l.src[l.pos:])
				if unicode.IsSpace(r) {
					if r == '\n' || r == '\u2028' || r == '\u2029' {
						sawNL = true
					}
					l.pos += w
					continue
				}
			}
			return sawNL
		}
	}
	return sawNL
}

func (l *tsLexer) scanNext() tsToken {
	l.steps++
	if l.steps&0x3ff == 0 && l.ctx != nil && l.ctx.Err() != nil {
		return tsToken{kind: tokEOF, start: uint(l.pos), end: uint(l.pos)}
	}

	lineBreak := l.skipWhitespaceAndComments()
	n := len(l.src)
	if l.pos >= n {
		return tsToken{kind: tokEOF, start: uint(n), end: uint(n), lineBreak: lineBreak}
	}

	start := l.pos
	c := l.src[l.pos]

	// String literal
	if c == '\'' || c == '"' {
		tok := l.scanString(c, lineBreak)
		l.canRegex = false
		return tok
	}

	// Template literal
	if c == '`' {
		tok := l.scanTemplate(start, false, lineBreak)
		l.canRegex = tok.kind == tokTemplateHead
		return tok
	}

	// Closing brace may resume template literal
	if c == '}' && len(l.tmplStack) > 0 {
		top := len(l.tmplStack) - 1
		if l.tmplStack[top] == 0 {
			tok := l.scanTemplate(start, true, lineBreak)
			l.canRegex = tok.kind == tokTemplateMid
			return tok
		}
		l.tmplStack[top]--
		l.pos++
		l.canRegex = false
		return tsToken{kind: tokPunct, lit: "}", start: uint(start), end: uint(l.pos), lineBreak: lineBreak}
	}

	if c == '{' && len(l.tmplStack) > 0 {
		l.tmplStack[len(l.tmplStack)-1]++
		l.pos++
		l.canRegex = true
		return tsToken{kind: tokPunct, lit: "{", start: uint(start), end: uint(l.pos), lineBreak: lineBreak}
	}

	// Regex literal vs '/' / '/='
	if c == '/' && l.canRegex {
		if tok, ok := l.tryScanRegex(lineBreak); ok {
			l.canRegex = false
			return tok
		}
	}

	// Numeric literal
	if (c >= '0' && c <= '9') || (c == '.' && l.pos+1 < n && l.src[l.pos+1] >= '0' && l.src[l.pos+1] <= '9') {
		tok := l.scanNumber(lineBreak)
		l.canRegex = false
		return tok
	}

	// Identifier or keyword (including private #ident)
	if isIdentStartByte(c) || (c >= 0x80 && isIdentStartRune(l.src[l.pos:])) || (c == '#' && l.pos+1 < n && isIdentStartByte(l.src[l.pos+1])) {
		tok := l.scanIdent(lineBreak)
		l.canRegex = canRegexAfterKeyword(tok.lit)
		return tok
	}

	// Punctuators (longest match)
	tok := l.scanPunct(lineBreak)
	l.canRegex = canRegexAfterPunct(tok.lit)
	return tok
}

func (l *tsLexer) scanString(quote byte, lineBreak bool) tsToken {
	start := l.pos
	l.pos++
	n := len(l.src)
	closed := false
	for l.pos < n {
		c := l.src[l.pos]
		if c == '\\' {
			l.pos += 2
			continue
		}
		if c == quote {
			l.pos++
			closed = true
			break
		}
		if c == '\n' {
			break
		}
		l.pos++
	}
	if l.pos > n {
		l.pos = n
	}
	kind := tokString
	if !closed {
		kind = tokError
	}
	return tsToken{
		kind:      kind,
		lit:       string(l.src[start:l.pos]),
		start:     uint(start),
		end:       uint(l.pos),
		lineBreak: lineBreak,
	}
}

func (l *tsLexer) scanTemplate(start int, resuming, lineBreak bool) tsToken {
	l.pos++ // skip opening '`' or '}'
	n := len(l.src)
	for l.pos < n {
		c := l.src[l.pos]
		if c == '\\' {
			l.pos += 2
			continue
		}
		if c == '$' && l.pos+1 < n && l.src[l.pos+1] == '{' {
			l.pos += 2
			l.tmplStack = append(l.tmplStack, 0)
			kind := tokTemplateHead
			if resuming {
				// Replace already-popped or keep stack balanced: we already had top==0,
				// popping wasn't done yet, so keep 0 at top.
				l.tmplStack = l.tmplStack[:len(l.tmplStack)-1]
				kind = tokTemplateMid
			}
			return tsToken{kind: kind, lit: string(l.src[start:l.pos]), start: uint(start), end: uint(l.pos), lineBreak: lineBreak}
		}
		if c == '`' {
			l.pos++
			kind := tokTemplateFull
			if resuming {
				l.tmplStack = l.tmplStack[:len(l.tmplStack)-1]
				kind = tokTemplateTail
			}
			return tsToken{kind: kind, lit: string(l.src[start:l.pos]), start: uint(start), end: uint(l.pos), lineBreak: lineBreak}
		}
		l.pos++
	}
	if l.pos > n {
		l.pos = n
	}
	if resuming && len(l.tmplStack) > 0 {
		l.tmplStack = l.tmplStack[:len(l.tmplStack)-1]
	}
	return tsToken{kind: tokError, lit: string(l.src[start:l.pos]), start: uint(start), end: uint(l.pos), lineBreak: lineBreak}
}

func (l *tsLexer) tryScanRegex(lineBreak bool) (tsToken, bool) {
	start := l.pos
	p := l.pos + 1
	n := len(l.src)
	inClass := false
	for p < n {
		c := l.src[p]
		if c == '\n' || c == '\r' {
			return tsToken{}, false
		}
		if c == '\\' {
			if p+1 < n && l.src[p+1] != '\n' {
				p += 2
				continue
			}
			return tsToken{}, false
		}
		if c == '[' {
			inClass = true
			p++
			continue
		}
		if c == ']' {
			inClass = false
			p++
			continue
		}
		if c == '/' && !inClass {
			p++
			for p < n && ((l.src[p] >= 'a' && l.src[p] <= 'z') || (l.src[p] >= 'A' && l.src[p] <= 'Z')) {
				p++
			}
			l.pos = p
			return tsToken{
				kind:      tokRegex,
				lit:       string(l.src[start:p]),
				start:     uint(start),
				end:       uint(p),
				lineBreak: lineBreak,
			}, true
		}
		p++
	}
	return tsToken{}, false
}

func (l *tsLexer) scanNumber(lineBreak bool) tsToken {
	start := l.pos
	n := len(l.src)
	for l.pos < n {
		c := l.src[l.pos]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '.' {
			if (c == 'e' || c == 'E') && l.pos+1 < n && (l.src[l.pos+1] == '+' || l.src[l.pos+1] == '-') {
				l.pos += 2
				continue
			}
			l.pos++
			continue
		}
		break
	}
	return tsToken{
		kind:      tokNumber,
		lit:       string(l.src[start:l.pos]),
		start:     uint(start),
		end:       uint(l.pos),
		lineBreak: lineBreak,
	}
}

func (l *tsLexer) scanIdent(lineBreak bool) tsToken {
	start := l.pos
	n := len(l.src)
	if l.src[l.pos] == '#' {
		l.pos++
	}
	for l.pos < n {
		c := l.src[l.pos]
		if isIdentPartByte(c) {
			l.pos++
			continue
		}
		if c >= 0x80 {
			r, w := utf8.DecodeRune(l.src[l.pos:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' {
				l.pos += w
				continue
			}
		}
		break
	}
	return tsToken{
		kind:      tokIdent,
		lit:       string(l.src[start:l.pos]),
		start:     uint(start),
		end:       uint(l.pos),
		lineBreak: lineBreak,
	}
}

var multiCharPuncts = []string{
	">>>=", "===", "!==", ">>>", "...", "??=", "&&=", "||=", "<<=", ">>=", "**=",
	"=>", "?.", "??", "&&", "||", "==", "!=", "<=", ">=", "++", "--", "**", "<<", ">>",
	"+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=",
}

func (l *tsLexer) scanPunct(lineBreak bool) tsToken {
	start := l.pos
	rem := string(l.src[start:])
	for _, p := range multiCharPuncts {
		if strings.HasPrefix(rem, p) {
			// Avoid treating `?.1` ternary + decimal as `?.`
			if p == "?." && len(rem) >= 3 && rem[2] >= '0' && rem[2] <= '9' {
				continue
			}
			l.pos += len(p)
			return tsToken{
				kind:      tokPunct,
				lit:       p,
				start:     uint(start),
				end:       uint(l.pos),
				lineBreak: lineBreak,
			}
		}
	}
	l.pos++
	return tsToken{
		kind:      tokPunct,
		lit:       string(l.src[start:l.pos]),
		start:     uint(start),
		end:       uint(l.pos),
		lineBreak: lineBreak,
	}
}

func isIdentStartByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentPartByte(c byte) bool {
	return isIdentStartByte(c) || (c >= '0' && c <= '9')
}

func isIdentStartRune(b []byte) bool {
	r, _ := utf8.DecodeRune(b)
	return unicode.IsLetter(r) || r == '_' || r == '$'
}

func canRegexAfterKeyword(kw string) bool {
	switch kw {
	case "return", "throw", "case", "default", "typeof", "void", "delete",
		"await", "yield", "in", "of", "instanceof", "new", "else", "do", "export":
		return true
	default:
		return false
	}
}

func canRegexAfterPunct(p string) bool {
	switch p {
	case ")", "]", "}", "++", "--":
		return false
	default:
		return true
	}
}

// --- Parser ---

const maxJSXDepth = 128

type tsParser struct {
	ctx      context.Context
	lex      *tsLexer
	src      []byte
	isTS     bool
	isJSX    bool
	jsxDepth int
}

func parseTSSource(ctx context.Context, src []byte, isTS, isJSX bool) *cst.Node {
	lex := newTSLexer(ctx, src)
	p := &tsParser{
		ctx:   ctx,
		lex:   lex,
		src:   src,
		isTS:  isTS,
		isJSX: isJSX,
	}
	root := p.node("program", true, 0, uint(len(src)))
	for p.lex.peek().kind != tokEOF {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		before := p.lex.peek().start
		stmt := p.parseTopLevelItem()
		if stmt != nil {
			root.AddChild(stmt, "")
		}
		// Guarantee forward progress.
		if p.lex.peek().kind != tokEOF && p.lex.peek().start == before {
			errTok := p.lex.next()
			root.AddChild(p.errNode(errTok.start, errTok.end), "")
		}
	}
	return root
}

func (p *tsParser) node(kind string, named bool, start, end uint) *cst.Node {
	if end < start {
		end = start
	}
	return cst.NewNode(kind, named, false, start, end, p.lex.pointAt(start), p.lex.pointAt(end))
}

func (p *tsParser) tokNode(kind string, named bool, t tsToken) *cst.Node {
	n := p.node(kind, named, t.start, t.end)
	if t.kind == tokError {
		n.SetHasError(true)
	}
	return n
}

func (p *tsParser) errNode(start, end uint) *cst.Node {
	n := p.node("ERROR", true, start, end)
	n.SetHasError(true)
	return n
}

func (p *tsParser) consumeSemicolon() {
	if p.lex.peek().lit == ";" {
		p.lex.next()
	}
}

func (p *tsParser) isASI() bool {
	tok := p.lex.peek()
	return tok.kind == tokEOF || tok.lit == ";" || tok.lit == "}" || tok.lineBreak
}

func (p *tsParser) skipDecorators() {
	for p.lex.peek().lit == "@" {
		p.lex.next()
		p.parseExpr(16)
	}
}

func (p *tsParser) parseTopLevelItem() *cst.Node {
	p.skipDecorators()
	tok := p.lex.peek()
	if tok.kind == tokEOF {
		return nil
	}

	if tok.kind == tokIdent {
		switch tok.lit {
		case "import":
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if nxt.lit != "(" && nxt.lit != "." {
				return p.parseImportStatement()
			}
		case "export":
			return p.parseExportStatement()
		}
	}
	return p.parseStatement()
}

func (p *tsParser) parseStatement() *cst.Node {
	p.skipDecorators()
	tok := p.lex.peek()
	if tok.kind == tokEOF {
		return nil
	}
	if tok.lit == ";" {
		t := p.lex.next()
		return p.tokNode("empty_statement", true, t)
	}
	if tok.lit == "{" {
		return p.parseBlock()
	}

	if tok.kind == tokIdent {
		switch tok.lit {
		case "declare":
			if p.isTS {
				declTok := p.lex.next()
				inner := p.parseStatement()
				if inner != nil {
					inner.SetStartByte(declTok.start)
					inner.SetStartPos(p.lex.pointAt(declTok.start))
				}
				return inner
			}
		case "async":
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if nxt.kind == tokIdent && nxt.lit == "function" && !nxt.lineBreak {
				return p.parseFunctionDeclaration()
			}
		case "function":
			return p.parseFunctionDeclaration()
		case "abstract":
			if p.isTS {
				st := p.lex.save()
				p.lex.next()
				nxt := p.lex.peek()
				p.lex.restore(st)
				if nxt.kind == tokIdent && nxt.lit == "class" {
					return p.parseClassDeclaration(true)
				}
			}
		case "class":
			return p.parseClassDeclaration(false)
		case "interface":
			if p.isTS && p.looksLikeDeclAfterKeyword() {
				return p.parseInterfaceDeclaration()
			}
		case "type":
			if p.isTS && p.looksLikeTypeAlias() {
				return p.parseTypeAliasDeclaration()
			}
		case "enum":
			if p.isTS && p.looksLikeDeclAfterKeyword() {
				return p.parseEnumDeclaration(false)
			}
		case "namespace", "module":
			if p.isTS && p.looksLikeDeclAfterKeyword() {
				return p.parseNamespaceDeclaration()
			}
		case "const":
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if p.isTS && nxt.kind == tokIdent && nxt.lit == "enum" {
				p.lex.next() // const
				return p.parseEnumDeclaration(true)
			}
			return p.parseVariableDeclaration("lexical_declaration")
		case "let":
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if nxt.kind == tokIdent || nxt.lit == "{" || nxt.lit == "[" {
				return p.parseVariableDeclaration("lexical_declaration")
			}
		case "var":
			return p.parseVariableDeclaration("variable_declaration")
		case "if":
			return p.parseIfStatement()
		case "for":
			return p.parseForStatement()
		case "while":
			return p.parseWhileStatement()
		case "do":
			return p.parseDoStatement()
		case "switch":
			return p.parseSwitchStatement()
		case "try":
			return p.parseTryStatement()
		case "return":
			return p.parseReturnStatement()
		case "throw":
			return p.parseThrowStatement()
		case "break", "continue":
			start := tok.start
			p.lex.next()
			if !p.isASI() && p.lex.peek().kind == tokIdent {
				p.lex.next()
			}
			end := p.lastConsumedEnd(tok.end)
			p.consumeSemicolon()
			return p.node(tok.lit+"_statement", true, start, end)
		case "debugger":
			t := p.lex.next()
			p.consumeSemicolon()
			return p.tokNode("debugger_statement", true, t)
		}
	}

	// Check labelled statement `label: stmt`
	if tok.kind == tokIdent {
		st := p.lex.save()
		p.lex.next()
		if p.lex.peek().lit == ":" {
			p.lex.next()
			inner := p.parseStatement()
			end := tok.end
			if inner != nil {
				end = inner.EndByte()
			}
			n := p.node("labeled_statement", true, tok.start, end)
			if inner != nil {
				n.AddChild(inner, "body")
			}
			return n
		}
		p.lex.restore(st)
	}

	return p.parseExpressionStatement()
}

func (p *tsParser) looksLikeDeclAfterKeyword() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	p.lex.next()
	nxt := p.lex.peek()
	return nxt.kind == tokIdent || nxt.kind == tokString
}

func (p *tsParser) looksLikeTypeAlias() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	p.lex.next() // type
	name := p.lex.next()
	if name.kind != tokIdent {
		return false
	}
	nxt := p.lex.peek()
	return nxt.lit == "=" || nxt.lit == "<"
}

func (p *tsParser) lastConsumedEnd(fallback uint) uint {
	if p.lex.lastEnd > fallback {
		return p.lex.lastEnd
	}
	return fallback
}

func (p *tsParser) parseBlock() *cst.Node {
	openTok := p.lex.next() // '{'
	if openTok.lit != "{" {
		return p.errNode(openTok.start, openTok.end)
	}
	blk := p.node("statement_block", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		before := p.lex.peek().start
		stmt := p.parseStatement()
		if stmt != nil {
			blk.AddChild(stmt, "")
		}
		if p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" && p.lex.peek().start == before {
			errT := p.lex.next()
			blk.AddChild(p.errNode(errT.start, errT.end), "")
		}
	}
	if p.lex.peek().lit == "}" {
		closeTok := p.lex.next()
		blk.SetEndByte(closeTok.end)
		blk.SetEndPos(p.lex.pointAt(closeTok.end))
	} else {
		blk.SetHasError(true)
	}
	return blk
}

// --- Imports & Exports ---

func (p *tsParser) parseImportStatement() *cst.Node {
	impTok := p.lex.next() // "import"
	node := p.node("import_statement", true, impTok.start, impTok.end)

	// Optional `type` modifier
	if p.isTS && p.lex.peek().kind == tokIdent && p.lex.peek().lit == "type" {
		st := p.lex.save()
		p.lex.next()
		nxt := p.lex.peek()
		if nxt.kind == tokIdent && nxt.lit != "from" && nxt.lit != "=" {
			// keep `type` consumed
		} else if nxt.lit == "{" || nxt.lit == "*" {
			// keep `type` consumed
		} else {
			p.lex.restore(st)
		}
	}

	// Side-effect import `import "mod";`
	if p.lex.peek().kind == tokString {
		strTok := p.lex.next()
		srcNode := p.tokNode("string", true, strTok)
		node.AddChild(srcNode, "source")
		node.SetEndByte(strTok.end)
		node.SetEndPos(p.lex.pointAt(strTok.end))
		p.consumeSemicolon()
		return node
	}

	// TypeScript `import foo = require("./bar");`
	if p.isTS && p.lex.peek().kind == tokIdent {
		st := p.lex.save()
		idTok := p.lex.next()
		if p.lex.peek().lit == "=" {
			p.lex.next() // '='
			expr := p.parseExpr(0)
			if expr != nil && expr.Kind() == "call_expression" {
				if args := expr.ChildByFieldName("arguments"); args != nil {
					for i := uint(0); i < args.ChildCount(); i++ {
						if ch := args.Child(i); ch != nil && ch.Kind() == "string" {
							clause := p.node("import_clause", true, idTok.start, idTok.end)
							clause.AddChild(p.tokNode("identifier", true, idTok), "")
							node.AddChild(clause, "")
							node.AddChild(ch, "source")
							break
						}
					}
				}
			}
			end := p.lastConsumedEnd(idTok.end)
			node.SetEndByte(end)
			node.SetEndPos(p.lex.pointAt(end))
			p.consumeSemicolon()
			return node
		}
		p.lex.restore(st)
	}

	clauseStart := p.lex.peek().start
	clause := p.node("import_clause", true, clauseStart, clauseStart)

	if p.lex.peek().kind == tokIdent && p.lex.peek().lit != "from" {
		defTok := p.lex.next()
		clause.AddChild(p.tokNode("identifier", true, defTok), "")
		clause.SetEndByte(defTok.end)
		if p.lex.peek().lit == "," {
			p.lex.next()
		}
	}

	switch p.lex.peek().lit {
	case "*":
		nsStart := p.lex.next().start
		if p.lex.peek().lit == "as" {
			p.lex.next()
		}
		if p.lex.peek().kind == tokIdent {
			idTok := p.lex.next()
			nsNode := p.node("namespace_import", true, nsStart, idTok.end)
			nsNode.AddChild(p.tokNode("identifier", true, idTok), "")
			clause.AddChild(nsNode, "")
			clause.SetEndByte(idTok.end)
		}
	case "{":
		named := p.parseNamedImports()
		clause.AddChild(named, "")
		clause.SetEndByte(named.EndByte())
	}

	clause.SetEndPos(p.lex.pointAt(clause.EndByte()))
	if clause.ChildCount() > 0 {
		node.AddChild(clause, "")
	}

	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "from" {
		p.lex.next()
	}
	if p.lex.peek().kind == tokString {
		strTok := p.lex.next()
		node.AddChild(p.tokNode("string", true, strTok), "source")
		node.SetEndByte(strTok.end)
	} else {
		node.SetHasError(true)
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	p.consumeSemicolon()
	return node
}

func (p *tsParser) parseNamedImports() *cst.Node {
	openTok := p.lex.next() // '{'
	named := p.node("named_imports", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		// Optional `type` specifier prefix inside `{ type Foo }`
		if p.isTS && p.lex.peek().kind == tokIdent && p.lex.peek().lit == "type" {
			st := p.lex.save()
			p.lex.next()
			if p.lex.peek().kind == tokIdent && p.lex.peek().lit != "as" && p.lex.peek().lit != "," && p.lex.peek().lit != "}" {
				// consumed `type`
			} else {
				p.lex.restore(st)
			}
		}
		if p.lex.peek().kind != tokIdent && p.lex.peek().kind != tokString {
			errT := p.lex.next()
			named.AddChild(p.errNode(errT.start, errT.end), "")
			break
		}
		origTok := p.lex.next()
		spec := p.node("import_specifier", true, origTok.start, origTok.end)
		spec.AddChild(p.tokNode("identifier", true, origTok), "name")
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "as" {
			p.lex.next()
			if p.lex.peek().kind == tokIdent {
				aliasTok := p.lex.next()
				spec.AddChild(p.tokNode("identifier", true, aliasTok), "alias")
				spec.SetEndByte(aliasTok.end)
				spec.SetEndPos(p.lex.pointAt(aliasTok.end))
			}
		}
		named.AddChild(spec, "")
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "}" {
			break
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		named.SetEndByte(cTok.end)
		named.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		named.SetHasError(true)
	}
	return named
}

func (p *tsParser) parseExportStatement() *cst.Node {
	expTok := p.lex.next() // "export"
	node := p.node("export_statement", true, expTok.start, expTok.end)

	// Optional `type` modifier (`export type { ... }`, `export type * from ...`, `export type Foo = ...`)
	if p.isTS && p.lex.peek().kind == tokIdent && p.lex.peek().lit == "type" {
		st := p.lex.save()
		p.lex.next()
		nxt := p.lex.peek()
		if nxt.lit == "{" || nxt.lit == "*" {
			// consumed `type` before clause/star
		} else {
			p.lex.restore(st)
		}
	}

	// `export default ...`
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "default" {
		p.lex.next()
		tok := p.lex.peek()
		var inner *cst.Node
		if tok.kind == tokIdent && tok.lit == "async" {
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if nxt.kind == tokIdent && nxt.lit == "function" && !nxt.lineBreak {
				inner = p.parseFunctionDeclaration()
			}
		} else if tok.kind == tokIdent && tok.lit == "function" {
			inner = p.parseFunctionDeclaration()
		} else if tok.kind == tokIdent && tok.lit == "abstract" && p.isTS {
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			p.lex.restore(st)
			if nxt.kind == tokIdent && nxt.lit == "class" {
				inner = p.parseClassDeclaration(true)
			}
		} else if tok.kind == tokIdent && tok.lit == "class" {
			inner = p.parseClassDeclaration(false)
		}
		if inner == nil {
			inner = p.parseExpr(0)
			p.consumeSemicolon()
		}
		if inner != nil {
			node.AddChild(inner, "")
			node.SetEndByte(inner.EndByte())
			node.SetEndPos(inner.EndPosition())
		}
		return node
	}

	// `export * [as ns] from "mod"`
	if p.lex.peek().lit == "*" {
		starTok := p.lex.next()
		node.AddChild(p.tokNode("*", false, starTok), "")
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "as" {
			p.lex.next()
			if p.lex.peek().kind == tokIdent {
				nsTok := p.lex.next()
				node.AddChild(p.tokNode("identifier", true, nsTok), "")
			}
		}
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "from" {
			p.lex.next()
		}
		if p.lex.peek().kind == tokString {
			srcTok := p.lex.next()
			node.AddChild(p.tokNode("string", true, srcTok), "source")
			node.SetEndByte(srcTok.end)
		} else {
			node.SetHasError(true)
		}
		node.SetEndPos(p.lex.pointAt(node.EndByte()))
		p.consumeSemicolon()
		return node
	}

	// `export { a, b as c } [from "mod"]`
	if p.lex.peek().lit == "{" {
		clause := p.parseExportClause()
		node.AddChild(clause, "")
		node.SetEndByte(clause.EndByte())
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "from" {
			p.lex.next()
			if p.lex.peek().kind == tokString {
				srcTok := p.lex.next()
				node.AddChild(p.tokNode("string", true, srcTok), "source")
				node.SetEndByte(srcTok.end)
			} else {
				node.SetHasError(true)
			}
		}
		node.SetEndPos(p.lex.pointAt(node.EndByte()))
		p.consumeSemicolon()
		return node
	}

	// `export = expr;` (CommonJS TS syntax)
	if p.lex.peek().lit == "=" {
		p.lex.next()
		expr := p.parseExpr(0)
		if expr != nil {
			node.AddChild(expr, "")
			node.SetEndByte(expr.EndByte())
			node.SetEndPos(expr.EndPosition())
		}
		p.consumeSemicolon()
		return node
	}

	// `export <declaration>`
	decl := p.parseStatement()
	if decl != nil {
		node.AddChild(decl, "declaration")
		node.SetEndByte(decl.EndByte())
		node.SetEndPos(decl.EndPosition())
	}
	return node
}

func (p *tsParser) parseExportClause() *cst.Node {
	openTok := p.lex.next() // '{'
	clause := p.node("export_clause", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		if p.isTS && p.lex.peek().kind == tokIdent && p.lex.peek().lit == "type" {
			st := p.lex.save()
			p.lex.next()
			if p.lex.peek().kind == tokIdent && p.lex.peek().lit != "as" && p.lex.peek().lit != "," && p.lex.peek().lit != "}" {
				// consumed `type`
			} else {
				p.lex.restore(st)
			}
		}
		if p.lex.peek().kind != tokIdent && p.lex.peek().kind != tokString {
			errT := p.lex.next()
			clause.AddChild(p.errNode(errT.start, errT.end), "")
			break
		}
		origTok := p.lex.next()
		spec := p.node("export_specifier", true, origTok.start, origTok.end)
		spec.AddChild(p.tokNode("identifier", true, origTok), "name")
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "as" {
			p.lex.next()
			if p.lex.peek().kind == tokIdent || p.lex.peek().kind == tokString {
				aliasTok := p.lex.next()
				spec.AddChild(p.tokNode("identifier", true, aliasTok), "alias")
				spec.SetEndByte(aliasTok.end)
				spec.SetEndPos(p.lex.pointAt(aliasTok.end))
			}
		}
		clause.AddChild(spec, "")
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "}" {
			break
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		clause.SetEndByte(cTok.end)
		clause.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		clause.SetHasError(true)
	}
	return clause
}

// --- Declarations ---

func (p *tsParser) parseFunctionDeclaration() *cst.Node {
	startTok := p.lex.peek()
	isAsync := false
	if startTok.kind == tokIdent && startTok.lit == "async" {
		isAsync = true
		p.lex.next()
	}
	fnTok := p.lex.next() // "function"
	isGen := false
	if p.lex.peek().lit == "*" {
		isGen = true
		p.lex.next()
	}
	kind := "function_declaration"
	if isGen {
		kind = "generator_function_declaration"
	}
	node := p.node(kind, true, startTok.start, fnTok.end)
	if isAsync {
		node.AddChild(p.tokNode("async", false, startTok), "")
	}
	if p.lex.peek().kind == tokIdent {
		nameTok := p.lex.next()
		node.AddChild(p.tokNode("identifier", true, nameTok), "name")
	}
	if p.isTS && p.lex.peek().lit == "<" {
		p.skipTypeArgumentsOrParams()
	}
	if p.lex.peek().lit == "(" {
		params := p.parseFormalParameters()
		node.AddChild(params, "parameters")
		node.SetEndByte(params.EndByte())
	}
	if p.isTS && p.lex.peek().lit == ":" {
		retType := p.parseTypeAnnotation()
		node.AddChild(retType, "return_type")
		node.SetEndByte(retType.EndByte())
	}
	if p.lex.peek().lit == "{" {
		body := p.parseBlock()
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	} else {
		// Overload signature without body
		p.consumeSemicolon()
		node.SetEndByte(p.lastConsumedEnd(node.EndByte()))
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseFormalParameters() *cst.Node {
	openTok := p.lex.next() // '('
	params := p.node("formal_parameters", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != ")" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		p.skipDecorators()
		// Skip TS constructor parameter properties (`public`, `private`, `protected`, `readonly`, `override`)
		for p.isTS && p.lex.peek().kind == tokIdent {
			switch p.lex.peek().lit {
			case "public", "private", "protected", "readonly", "override":
				p.lex.next()
				continue
			}
			break
		}
		if p.lex.peek().lit == "..." {
			p.lex.next()
		}
		pStart := p.lex.peek().start
		var pat *cst.Node
		switch p.lex.peek().lit {
		case "{":
			pat = p.parseObjectPattern()
		case "[":
			pat = p.parseArrayPattern()
		default:
			if p.lex.peek().kind == tokIdent {
				idTok := p.lex.next()
				pat = p.tokNode("identifier", true, idTok)
			} else {
				errT := p.lex.next()
				params.AddChild(p.errNode(errT.start, errT.end), "")
				continue
			}
		}
		optional := false
		if p.isTS && p.lex.peek().lit == "?" {
			optional = true
			p.lex.next()
		}
		var typNode *cst.Node
		if p.isTS && p.lex.peek().lit == ":" {
			typNode = p.parseTypeAnnotation()
		}
		if p.lex.peek().lit == "=" {
			p.lex.next()
			p.parseExpr(1) // default value; comma separates params
		}
		end := p.lastConsumedEnd(pat.EndByte())
		paramKind := "required_parameter"
		if optional {
			paramKind = "optional_parameter"
		}
		paramNode := p.node(paramKind, true, pStart, end)
		paramNode.AddChild(pat, "pattern")
		if typNode != nil {
			paramNode.AddChild(typNode, "type")
		}
		params.AddChild(paramNode, "")
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != ")" {
			break
		}
	}
	if p.lex.peek().lit == ")" {
		cTok := p.lex.next()
		params.SetEndByte(cTok.end)
		params.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		params.SetHasError(true)
	}
	return params
}

func (p *tsParser) parseObjectPattern() *cst.Node {
	openTok := p.lex.next() // '{'
	pat := p.node("object_pattern", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		if p.lex.peek().lit == "..." {
			dots := p.lex.next()
			if p.lex.peek().kind == tokIdent {
				idTok := p.lex.next()
				rest := p.node("rest_pattern", true, dots.start, idTok.end)
				rest.AddChild(p.tokNode("identifier", true, idTok), "")
				pat.AddChild(rest, "")
			}
			if p.lex.peek().lit == "," {
				p.lex.next()
			}
			continue
		}
		var keyTok tsToken
		if p.lex.peek().lit == "[" {
			p.skipBalanced("[", "]")
			keyTok = tsToken{start: p.lex.peek().start, end: p.lex.peek().start}
		} else if p.lex.peek().kind == tokIdent || p.lex.peek().kind == tokString || p.lex.peek().kind == tokNumber {
			keyTok = p.lex.next()
		} else {
			errT := p.lex.next()
			pat.AddChild(p.errNode(errT.start, errT.end), "")
			break
		}
		if p.lex.peek().lit == ":" {
			p.lex.next()
			var valNode *cst.Node
			switch p.lex.peek().lit {
			case "{":
				valNode = p.parseObjectPattern()
			case "[":
				valNode = p.parseArrayPattern()
			default:
				if p.lex.peek().kind == tokIdent {
					vTok := p.lex.next()
					valNode = p.tokNode("identifier", true, vTok)
				}
			}
			if p.lex.peek().lit == "=" {
				p.lex.next()
				p.parseExpr(1)
			}
			end := p.lastConsumedEnd(keyTok.end)
			pair := p.node("pair_pattern", true, keyTok.start, end)
			if keyTok.lit != "" {
				pair.AddChild(p.tokNode("property_identifier", true, keyTok), "key")
			}
			if valNode != nil {
				pair.AddChild(valNode, "value")
			}
			pat.AddChild(pair, "")
		} else {
			if p.lex.peek().lit == "=" {
				p.lex.next()
				p.parseExpr(1)
			}
			if keyTok.kind == tokIdent {
				pat.AddChild(p.tokNode("shorthand_property_identifier_pattern", true, keyTok), "")
			}
		}
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "}" {
			break
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		pat.SetEndByte(cTok.end)
		pat.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		pat.SetHasError(true)
	}
	return pat
}

func (p *tsParser) parseArrayPattern() *cst.Node {
	openTok := p.lex.next() // '['
	pat := p.node("array_pattern", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "]" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		if p.lex.peek().lit == "..." {
			p.lex.next()
		}
		switch p.lex.peek().lit {
		case "{":
			pat.AddChild(p.parseObjectPattern(), "")
		case "[":
			pat.AddChild(p.parseArrayPattern(), "")
		default:
			if p.lex.peek().kind == tokIdent {
				pat.AddChild(p.tokNode("identifier", true, p.lex.next()), "")
			} else {
				errT := p.lex.next()
				pat.AddChild(p.errNode(errT.start, errT.end), "")
			}
		}
		if p.lex.peek().lit == "=" {
			p.lex.next()
			p.parseExpr(1)
		}
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "]" {
			break
		}
	}
	if p.lex.peek().lit == "]" {
		cTok := p.lex.next()
		pat.SetEndByte(cTok.end)
		pat.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		pat.SetHasError(true)
	}
	return pat
}

func (p *tsParser) parseClassDeclaration(isAbstract bool) *cst.Node {
	start := p.lex.peek().start
	if isAbstract {
		p.lex.next() // "abstract"
	}
	clsTok := p.lex.next() // "class"
	kind := "class_declaration"
	if isAbstract {
		kind = "abstract_class_declaration"
	}
	clsNode := p.node(kind, true, start, clsTok.end)
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit != "extends" && p.lex.peek().lit != "implements" {
		nameTok := p.lex.next()
		clsNode.AddChild(p.tokNode("type_identifier", true, nameTok), "name")
	}
	if p.isTS && p.lex.peek().lit == "<" {
		p.skipTypeArgumentsOrParams()
	}

	// Heritage (`extends ...`, `implements ...`)
	if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "extends" || p.lex.peek().lit == "implements") {
		heritageStart := p.lex.peek().start
		heritage := p.node("class_heritage", true, heritageStart, heritageStart)
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "extends" {
			extTok := p.lex.next()
			extClause := p.node("extends_clause", true, extTok.start, extTok.end)
			valExpr := p.parseHeritageTarget()
			if valExpr != nil {
				extClause.AddChild(valExpr, "value")
				extClause.SetEndByte(valExpr.EndByte())
				extClause.SetEndPos(valExpr.EndPosition())
			}
			heritage.AddChild(extClause, "")
			heritage.SetEndByte(extClause.EndByte())
		}
		if p.isTS && p.lex.peek().kind == tokIdent && p.lex.peek().lit == "implements" {
			impTok := p.lex.next()
			impClause := p.node("implements_clause", true, impTok.start, impTok.end)
			for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "{" {
				if p.lex.peek().lit == "," {
					p.lex.next()
					continue
				}
				t := p.parseHeritageTarget()
				if t != nil {
					impClause.AddChild(t, "")
					impClause.SetEndByte(t.EndByte())
				} else {
					break
				}
				if p.lex.peek().lit == "," {
					p.lex.next()
				} else {
					break
				}
			}
			impClause.SetEndPos(p.lex.pointAt(impClause.EndByte()))
			heritage.AddChild(impClause, "")
			heritage.SetEndByte(impClause.EndByte())
		}
		heritage.SetEndPos(p.lex.pointAt(heritage.EndByte()))
		clsNode.AddChild(heritage, "")
	}

	if p.lex.peek().lit == "{" {
		body := p.parseClassBody()
		clsNode.AddChild(body, "body")
		clsNode.SetEndByte(body.EndByte())
	} else {
		clsNode.SetHasError(true)
	}
	clsNode.SetEndPos(p.lex.pointAt(clsNode.EndByte()))
	return clsNode
}

func (p *tsParser) parseHeritageTarget() *cst.Node {
	if p.lex.peek().kind != tokIdent {
		return nil
	}
	idTok := p.lex.next()
	cur := p.tokNode("type_identifier", true, idTok)
	for p.lex.peek().lit == "." {
		p.lex.next()
		if p.lex.peek().kind != tokIdent {
			break
		}
		propTok := p.lex.next()
		mem := p.node("member_expression", true, cur.StartByte(), propTok.end)
		mem.AddChild(cur, "object")
		mem.AddChild(p.tokNode("property_identifier", true, propTok), "property")
		cur = mem
	}
	if p.isTS && p.lex.peek().lit == "<" {
		end := p.skipTypeArgumentsOrParams()
		gen := p.node("generic_type", true, cur.StartByte(), end)
		gen.AddChild(cur, "name")
		return gen
	}
	return cur
}

func (p *tsParser) parseClassBody() *cst.Node {
	openTok := p.lex.next() // '{'
	body := p.node("class_body", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == ";" {
			p.lex.next()
			continue
		}
		before := p.lex.peek().start
		mem := p.parseClassMember()
		if mem != nil {
			body.AddChild(mem, "")
		}
		if p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" && p.lex.peek().start == before {
			errT := p.lex.next()
			body.AddChild(p.errNode(errT.start, errT.end), "")
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		body.SetEndByte(cTok.end)
		body.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		body.SetHasError(true)
	}
	return body
}

func (p *tsParser) parseClassMember() *cst.Node {
	p.skipDecorators()
	start := p.lex.peek().start

	// Static initializer block `static { ... }`
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "static" {
		st := p.lex.save()
		p.lex.next()
		if p.lex.peek().lit == "{" {
			blk := p.parseBlock()
			sb := p.node("class_static_block", true, start, blk.EndByte())
			sb.AddChild(blk, "body")
			return sb
		}
		p.lex.restore(st)
	}

	var asyncTok *tsToken
	for p.lex.peek().kind == tokIdent {
		lit := p.lex.peek().lit
		switch lit {
		case "public", "private", "protected", "static", "readonly", "abstract", "override", "declare", "accessor":
			// Ensure modifier is not the member name itself (e.g. `static() {}` or `get() {}`).
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			if nxt.lit == "(" || nxt.lit == ":" || nxt.lit == "=" || nxt.lit == ";" || nxt.lit == "?" || nxt.lit == "}" || nxt.lineBreak {
				p.lex.restore(st)
				goto doneModifiers
			}
			continue
		case "async":
			st := p.lex.save()
			t := p.lex.next()
			nxt := p.lex.peek()
			if nxt.lit == "(" || nxt.lit == ":" || nxt.lit == "=" || nxt.lit == ";" || nxt.lit == "?" || nxt.lit == "}" || nxt.lineBreak {
				p.lex.restore(st)
				goto doneModifiers
			}
			tCopy := t
			asyncTok = &tCopy
			continue
		case "get", "set":
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			if nxt.lit == "(" || nxt.lit == ":" || nxt.lit == "=" || nxt.lit == ";" || nxt.lit == "?" || nxt.lit == "}" || nxt.lineBreak {
				p.lex.restore(st)
				goto doneModifiers
			}
			continue
		}
		break
	}
doneModifiers:
	if p.lex.peek().lit == "*" {
		p.lex.next()
	}

	// Index signature `[key: string]: any;`
	if p.lex.peek().lit == "[" {
		// Could be computed property `[sym]() {}` or index signature `[k: string]: V;`
		st := p.lex.save()
		endBracket := p.skipBalanced("[", "]")
		if p.lex.peek().lit == ":" {
			p.parseTypeAnnotation()
			p.consumeSemicolon()
			return p.node("index_signature", true, start, p.lastConsumedEnd(endBracket))
		}
		p.lex.restore(st)
		endBracket = p.skipBalanced("[", "]")
		nameNode := p.node("computed_property_name", true, start, endBracket)
		return p.parseClassMemberAfterName(start, nameNode, asyncTok)
	}

	if p.lex.peek().kind != tokIdent && p.lex.peek().kind != tokString && p.lex.peek().kind != tokNumber {
		errT := p.lex.next()
		return p.errNode(errT.start, errT.end)
	}
	nameTok := p.lex.next()
	nameNode := p.tokNode("property_identifier", true, nameTok)
	return p.parseClassMemberAfterName(start, nameNode, asyncTok)
}

func (p *tsParser) parseClassMemberAfterName(start uint, nameNode *cst.Node, asyncTok *tsToken) *cst.Node {
	if p.isTS && (p.lex.peek().lit == "?" || p.lex.peek().lit == "!") {
		p.lex.next()
	}

	// Method definition / signature: optional `<T>` followed by `(`
	isMethod := p.lex.peek().lit == "("
	if !isMethod && p.isTS && p.lex.peek().lit == "<" {
		st := p.lex.save()
		p.skipTypeArgumentsOrParams()
		if p.lex.peek().lit == "(" {
			isMethod = true
		} else {
			p.lex.restore(st)
		}
	}

	if isMethod {
		mNode := p.node("method_definition", true, start, nameNode.EndByte())
		if asyncTok != nil {
			mNode.AddChild(p.tokNode("async", false, *asyncTok), "")
		}
		mNode.AddChild(nameNode, "name")
		params := p.parseFormalParameters()
		mNode.AddChild(params, "parameters")
		mNode.SetEndByte(params.EndByte())
		if p.isTS && p.lex.peek().lit == ":" {
			retType := p.parseTypeAnnotation()
			mNode.AddChild(retType, "return_type")
			mNode.SetEndByte(retType.EndByte())
		}
		if p.lex.peek().lit == "{" {
			body := p.parseBlock()
			mNode.AddChild(body, "body")
			mNode.SetEndByte(body.EndByte())
		} else {
			p.consumeSemicolon()
			mNode.SetEndByte(p.lastConsumedEnd(mNode.EndByte()))
		}
		mNode.SetEndPos(p.lex.pointAt(mNode.EndByte()))
		return mNode
	}

	// Field definition
	fNode := p.node("public_field_definition", true, start, nameNode.EndByte())
	fNode.AddChild(nameNode, "name")
	if p.isTS && p.lex.peek().lit == ":" {
		typNode := p.parseTypeAnnotation()
		fNode.AddChild(typNode, "type")
		fNode.SetEndByte(typNode.EndByte())
	}
	if p.lex.peek().lit == "=" {
		p.lex.next()
		val := p.parseExpr(0)
		if val != nil {
			fNode.AddChild(val, "value")
			fNode.SetEndByte(val.EndByte())
		}
	}
	p.consumeSemicolon()
	fNode.SetEndByte(p.lastConsumedEnd(fNode.EndByte()))
	fNode.SetEndPos(p.lex.pointAt(fNode.EndByte()))
	return fNode
}

func (p *tsParser) parseInterfaceDeclaration() *cst.Node {
	kwTok := p.lex.next() // "interface"
	node := p.node("interface_declaration", true, kwTok.start, kwTok.end)
	if p.lex.peek().kind == tokIdent {
		nameTok := p.lex.next()
		node.AddChild(p.tokNode("type_identifier", true, nameTok), "name")
	}
	if p.lex.peek().lit == "<" {
		p.skipTypeArgumentsOrParams()
	}
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "extends" {
		p.lex.next()
		for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "{" {
			p.parseHeritageTarget()
			if p.lex.peek().lit == "," {
				p.lex.next()
			} else {
				break
			}
		}
	}
	if p.lex.peek().lit == "{" {
		body := p.parseInterfaceBody()
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	} else {
		node.SetHasError(true)
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseInterfaceBody() *cst.Node {
	openTok := p.lex.next() // '{'
	body := p.node("interface_body", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == ";" || p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		before := p.lex.peek().start
		mStart := before
		// Optional `readonly`
		if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "readonly" {
			st := p.lex.save()
			p.lex.next()
			nxt := p.lex.peek()
			if nxt.lit == ":" || nxt.lit == "?" || nxt.lit == "(" || nxt.lit == ";" || nxt.lit == "}" {
				p.lex.restore(st)
			}
		}
		// Call / construct / index signature
		if p.lex.peek().lit == "(" || p.lex.peek().lit == "<" || p.lex.peek().lit == "[" ||
			(p.lex.peek().kind == tokIdent && p.lex.peek().lit == "new") {
			if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "new" {
				st := p.lex.save()
				p.lex.next()
				if p.lex.peek().lit != "(" && p.lex.peek().lit != "<" {
					p.lex.restore(st)
					goto memberIdent
				}
			}
			for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" && p.lex.peek().lit != ";" && !p.lex.peek().lineBreak {
				switch p.lex.peek().lit {
				case "(":
					p.skipBalanced("(", ")")
				case "[":
					p.skipBalanced("[", "]")
				case "{":
					p.skipBalanced("{", "}")
				case "<":
					p.skipTypeArgumentsOrParams()
				default:
					p.lex.next()
				}
			}
			p.consumeSemicolon()
			continue
		}
	memberIdent:
		if p.lex.peek().kind == tokIdent || p.lex.peek().kind == tokString || p.lex.peek().kind == tokNumber {
			nameTok := p.lex.next()
			if p.lex.peek().lit == "?" {
				p.lex.next()
			}
			isMethod := p.lex.peek().lit == "(" || p.lex.peek().lit == "<"
			if p.lex.peek().lit == "<" {
				p.skipTypeArgumentsOrParams()
			}
			if p.lex.peek().lit == "(" {
				isMethod = true
				p.skipBalanced("(", ")")
			}
			if p.lex.peek().lit == ":" {
				p.parseTypeAnnotation()
			}
			end := p.lastConsumedEnd(nameTok.end)
			kind := "property_signature"
			if isMethod {
				kind = "method_signature"
			}
			mem := p.node(kind, true, mStart, end)
			mem.AddChild(p.tokNode("property_identifier", true, nameTok), "name")
			body.AddChild(mem, "")
			if p.lex.peek().lit == ";" || p.lex.peek().lit == "," {
				p.lex.next()
			}
			continue
		}
		if p.lex.peek().start == before {
			errT := p.lex.next()
			body.AddChild(p.errNode(errT.start, errT.end), "")
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		body.SetEndByte(cTok.end)
		body.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		body.SetHasError(true)
	}
	return body
}

func (p *tsParser) parseTypeAliasDeclaration() *cst.Node {
	kwTok := p.lex.next() // "type"
	node := p.node("type_alias_declaration", true, kwTok.start, kwTok.end)
	if p.lex.peek().kind == tokIdent {
		nameTok := p.lex.next()
		node.AddChild(p.tokNode("type_identifier", true, nameTok), "name")
		node.SetEndByte(nameTok.end)
	}
	if p.lex.peek().lit == "<" {
		node.SetEndByte(p.skipTypeArgumentsOrParams())
	}
	if p.lex.peek().lit == "=" {
		p.lex.next()
		node.SetEndByte(p.consumeTypeExpr())
	}
	p.consumeSemicolon()
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseEnumDeclaration(isConst bool) *cst.Node {
	start := p.lex.peek().start
	kwTok := p.lex.next() // "enum"
	node := p.node("enum_declaration", true, start, kwTok.end)
	_ = isConst
	if p.lex.peek().kind == tokIdent {
		nameTok := p.lex.next()
		node.AddChild(p.tokNode("identifier", true, nameTok), "name")
		node.SetEndByte(nameTok.end)
	}
	if p.lex.peek().lit == "{" {
		node.SetEndByte(p.skipBalanced("{", "}"))
	} else {
		node.SetHasError(true)
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseNamespaceDeclaration() *cst.Node {
	kwTok := p.lex.next() // "namespace" or "module"
	node := p.node("internal_module", true, kwTok.start, kwTok.end)
	if p.lex.peek().kind == tokIdent || p.lex.peek().kind == tokString {
		nameTok := p.lex.next()
		node.AddChild(p.tokNode("identifier", true, nameTok), "name")
		node.SetEndByte(nameTok.end)
		for p.lex.peek().lit == "." {
			p.lex.next()
			if p.lex.peek().kind == tokIdent {
				subTok := p.lex.next()
				node.SetEndByte(subTok.end)
			}
		}
	}
	if p.lex.peek().lit == "{" {
		body := p.parseBlock()
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	} else {
		p.consumeSemicolon()
		node.SetEndByte(p.lastConsumedEnd(node.EndByte()))
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseVariableDeclaration(declKind string) *cst.Node {
	kwTok := p.lex.next() // const/let/var
	decl := p.node(declKind, true, kwTok.start, kwTok.end)

	for p.lex.peek().kind != tokEOF {
		dStart := p.lex.peek().start
		var nameNode *cst.Node
		switch p.lex.peek().lit {
		case "{":
			nameNode = p.parseObjectPattern()
		case "[":
			nameNode = p.parseArrayPattern()
		default:
			if p.lex.peek().kind == tokIdent {
				nameNode = p.tokNode("identifier", true, p.lex.next())
			} else {
				errT := p.lex.next()
				decl.AddChild(p.errNode(errT.start, errT.end), "")
				goto doneVarDecl
			}
		}
		if p.isTS && p.lex.peek().lit == "!" {
			p.lex.next()
		}
		var typNode *cst.Node
		if p.isTS && p.lex.peek().lit == ":" {
			typNode = p.parseTypeAnnotation()
		}
		var valNode *cst.Node
		if p.lex.peek().lit == "=" {
			p.lex.next()
			valNode = p.parseExpr(1) // stop at comma
		}
		end := p.lastConsumedEnd(nameNode.EndByte())
		declarator := p.node("variable_declarator", true, dStart, end)
		declarator.AddChild(nameNode, "name")
		if typNode != nil {
			declarator.AddChild(typNode, "type")
		}
		if valNode != nil {
			declarator.AddChild(valNode, "value")
			declarator.SetEndByte(valNode.EndByte())
			declarator.SetEndPos(valNode.EndPosition())
		}
		decl.AddChild(declarator, "")
		decl.SetEndByte(declarator.EndByte())
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		break
	}
doneVarDecl:
	p.consumeSemicolon()
	decl.SetEndByte(p.lastConsumedEnd(decl.EndByte()))
	decl.SetEndPos(p.lex.pointAt(decl.EndByte()))
	return decl
}

// --- Control-Flow Statements ---

func (p *tsParser) parseIfStatement() *cst.Node {
	ifTok := p.lex.next() // "if"
	node := p.node("if_statement", true, ifTok.start, ifTok.end)
	if p.lex.peek().lit == "(" {
		cStart := p.lex.next().start
		cond := p.parseExpr(0)
		cEnd := cStart + 1
		if p.lex.peek().lit == ")" {
			cEnd = p.lex.next().end
		} else {
			node.SetHasError(true)
		}
		paren := p.node("parenthesized_expression", true, cStart, cEnd)
		if cond != nil {
			paren.AddChild(cond, "")
		}
		node.AddChild(paren, "condition")
		node.SetEndByte(cEnd)
	}
	conseq := p.parseStatement()
	if conseq != nil {
		node.AddChild(conseq, "consequence")
		node.SetEndByte(conseq.EndByte())
	}
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "else" {
		elseTok := p.lex.next()
		elseStmt := p.parseStatement()
		eEnd := elseTok.end
		if elseStmt != nil {
			eEnd = elseStmt.EndByte()
		}
		elseNode := p.node("else_clause", true, elseTok.start, eEnd)
		if elseStmt != nil {
			elseNode.AddChild(elseStmt, "")
		}
		node.AddChild(elseNode, "alternative")
		node.SetEndByte(eEnd)
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseForStatement() *cst.Node {
	forTok := p.lex.next() // "for"
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "await" {
		p.lex.next()
	}
	kind := "for_statement"
	var children []*cst.Node
	if p.lex.peek().lit == "(" {
		p.lex.next() // '('
		// Parse header until ')' or ';'
		if p.lex.peek().lit != ";" && p.lex.peek().lit != ")" {
			if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "const" || p.lex.peek().lit == "let" || p.lex.peek().lit == "var") {
				declKind := "lexical_declaration"
				if p.lex.peek().lit == "var" {
					declKind = "variable_declaration"
				}
				// Check whether `in` or `of` follows the LHS binding
				kw := p.lex.next()
				decl := p.node(declKind, true, kw.start, kw.end)
				var nameNode *cst.Node
				switch p.lex.peek().lit {
				case "{":
					nameNode = p.parseObjectPattern()
				case "[":
					nameNode = p.parseArrayPattern()
				default:
					if p.lex.peek().kind == tokIdent {
						nameNode = p.tokNode("identifier", true, p.lex.next())
					}
				}
				if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "in" || p.lex.peek().lit == "of") {
					kind = "for_in_statement"
					if nameNode != nil {
						decl.AddChild(nameNode, "")
						decl.SetEndByte(nameNode.EndByte())
						decl.SetEndPos(nameNode.EndPosition())
					}
					children = append(children, decl)
					p.lex.next() // in/of
					right := p.parseExpr(0)
					if right != nil {
						children = append(children, right)
					}
					goto closeForHeader
				}
				// Classic C-style `for (let i = 0; ...)`
				dStart := kw.end
				if nameNode != nil {
					dStart = nameNode.StartByte()
				}
				if p.isTS && p.lex.peek().lit == ":" {
					p.parseTypeAnnotation()
				}
				var valNode *cst.Node
				if p.lex.peek().lit == "=" {
					p.lex.next()
					valNode = p.parseExpr(1)
				}
				declarator := p.node("variable_declarator", true, dStart, p.lastConsumedEnd(dStart))
				if nameNode != nil {
					declarator.AddChild(nameNode, "name")
				}
				if valNode != nil {
					declarator.AddChild(valNode, "value")
				}
				decl.AddChild(declarator, "")
				children = append(children, decl)
				for p.lex.peek().lit == "," {
					p.lex.next()
					p.parseExpr(1)
				}
			} else {
				e := p.parseExpr(0)
				if e != nil {
					children = append(children, e)
				}
				if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "in" || p.lex.peek().lit == "of") {
					kind = "for_in_statement"
					p.lex.next()
					right := p.parseExpr(0)
					if right != nil {
						children = append(children, right)
					}
					goto closeForHeader
				}
			}
		}
		if p.lex.peek().lit == ";" {
			p.lex.next()
		}
		if p.lex.peek().lit != ";" && p.lex.peek().lit != ")" {
			if cond := p.parseExpr(0); cond != nil {
				children = append(children, cond)
			}
		}
		if p.lex.peek().lit == ";" {
			p.lex.next()
		}
		if p.lex.peek().lit != ")" && p.lex.peek().kind != tokEOF {
			if upd := p.parseExpr(0); upd != nil {
				children = append(children, upd)
			}
		}
	closeForHeader:
		if p.lex.peek().lit == ")" {
			p.lex.next()
		}
	}

	node := p.node(kind, true, forTok.start, forTok.end)
	for _, ch := range children {
		node.AddChild(ch, "")
	}
	body := p.parseStatement()
	if body != nil {
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseWhileStatement() *cst.Node {
	wTok := p.lex.next() // "while"
	node := p.node("while_statement", true, wTok.start, wTok.end)
	if p.lex.peek().lit == "(" {
		cStart := p.lex.next().start
		cond := p.parseExpr(0)
		cEnd := cStart + 1
		if p.lex.peek().lit == ")" {
			cEnd = p.lex.next().end
		}
		paren := p.node("parenthesized_expression", true, cStart, cEnd)
		if cond != nil {
			paren.AddChild(cond, "")
		}
		node.AddChild(paren, "condition")
		node.SetEndByte(cEnd)
	}
	body := p.parseStatement()
	if body != nil {
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseDoStatement() *cst.Node {
	dTok := p.lex.next() // "do"
	node := p.node("do_statement", true, dTok.start, dTok.end)
	body := p.parseStatement()
	if body != nil {
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "while" {
		p.lex.next()
		if p.lex.peek().lit == "(" {
			cStart := p.lex.next().start
			cond := p.parseExpr(0)
			cEnd := cStart + 1
			if p.lex.peek().lit == ")" {
				cEnd = p.lex.next().end
			}
			paren := p.node("parenthesized_expression", true, cStart, cEnd)
			if cond != nil {
				paren.AddChild(cond, "")
			}
			node.AddChild(paren, "condition")
			node.SetEndByte(cEnd)
		}
	}
	p.consumeSemicolon()
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseSwitchStatement() *cst.Node {
	sTok := p.lex.next() // "switch"
	node := p.node("switch_statement", true, sTok.start, sTok.end)
	if p.lex.peek().lit == "(" {
		p.lex.next()
		val := p.parseExpr(0)
		if val != nil {
			node.AddChild(val, "value")
		}
		if p.lex.peek().lit == ")" {
			p.lex.next()
		}
	}
	if p.lex.peek().lit == "{" {
		openTok := p.lex.next()
		body := p.node("switch_body", true, openTok.start, openTok.end)
		for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
			before := p.lex.peek().start
			if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "case" || p.lex.peek().lit == "default") {
				kw := p.lex.next()
				caseKind := "switch_case"
				if kw.lit == "default" {
					caseKind = "switch_default"
				}
				cNode := p.node(caseKind, true, kw.start, kw.end)
				if kw.lit == "case" {
					if v := p.parseExpr(0); v != nil {
						cNode.AddChild(v, "value")
					}
				}
				if p.lex.peek().lit == ":" {
					cNode.SetEndByte(p.lex.next().end)
				}
				for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" &&
					(p.lex.peek().kind != tokIdent || (p.lex.peek().lit != "case" && p.lex.peek().lit != "default")) {
					sb := p.lex.peek().start
					if st := p.parseStatement(); st != nil {
						cNode.AddChild(st, "")
						cNode.SetEndByte(st.EndByte())
					}
					if p.lex.peek().start == sb {
						break
					}
				}
				cNode.SetEndPos(p.lex.pointAt(cNode.EndByte()))
				body.AddChild(cNode, "")
				continue
			}
			if st := p.parseStatement(); st != nil {
				body.AddChild(st, "")
			}
			if p.lex.peek().start == before {
				errT := p.lex.next()
				body.AddChild(p.errNode(errT.start, errT.end), "")
			}
		}
		if p.lex.peek().lit == "}" {
			cTok := p.lex.next()
			body.SetEndByte(cTok.end)
			body.SetEndPos(p.lex.pointAt(cTok.end))
		} else {
			body.SetHasError(true)
		}
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseTryStatement() *cst.Node {
	tTok := p.lex.next() // "try"
	node := p.node("try_statement", true, tTok.start, tTok.end)
	if p.lex.peek().lit == "{" {
		body := p.parseBlock()
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "catch" {
		cTok := p.lex.next()
		cNode := p.node("catch_clause", true, cTok.start, cTok.end)
		if p.lex.peek().lit == "(" {
			p.lex.next()
			if p.lex.peek().lit == "{" {
				cNode.AddChild(p.parseObjectPattern(), "parameter")
			} else if p.lex.peek().lit == "[" {
				cNode.AddChild(p.parseArrayPattern(), "parameter")
			} else if p.lex.peek().kind == tokIdent {
				cNode.AddChild(p.tokNode("identifier", true, p.lex.next()), "parameter")
			}
			if p.isTS && p.lex.peek().lit == ":" {
				p.parseTypeAnnotation()
			}
			if p.lex.peek().lit == ")" {
				p.lex.next()
			}
		}
		if p.lex.peek().lit == "{" {
			cb := p.parseBlock()
			cNode.AddChild(cb, "body")
			cNode.SetEndByte(cb.EndByte())
		}
		cNode.SetEndPos(p.lex.pointAt(cNode.EndByte()))
		node.AddChild(cNode, "handler")
		node.SetEndByte(cNode.EndByte())
	}
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "finally" {
		fTok := p.lex.next()
		fNode := p.node("finally_clause", true, fTok.start, fTok.end)
		if p.lex.peek().lit == "{" {
			fb := p.parseBlock()
			fNode.AddChild(fb, "body")
			fNode.SetEndByte(fb.EndByte())
		}
		fNode.SetEndPos(p.lex.pointAt(fNode.EndByte()))
		node.AddChild(fNode, "finalizer")
		node.SetEndByte(fNode.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseReturnStatement() *cst.Node {
	rTok := p.lex.next() // "return"
	node := p.node("return_statement", true, rTok.start, rTok.end)
	if !p.isASI() {
		expr := p.parseExpr(0)
		if expr != nil {
			node.AddChild(expr, "")
			node.SetEndByte(expr.EndByte())
		}
	}
	p.consumeSemicolon()
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseThrowStatement() *cst.Node {
	tTok := p.lex.next() // "throw"
	node := p.node("throw_statement", true, tTok.start, tTok.end)
	if !p.isASI() {
		expr := p.parseExpr(0)
		if expr != nil {
			node.AddChild(expr, "")
			node.SetEndByte(expr.EndByte())
		}
	}
	p.consumeSemicolon()
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseExpressionStatement() *cst.Node {
	start := p.lex.peek().start
	expr := p.parseExpr(0)
	if expr == nil {
		errT := p.lex.next()
		return p.errNode(errT.start, errT.end)
	}
	end := expr.EndByte()
	p.consumeSemicolon()
	stmt := p.node("expression_statement", true, start, end)
	stmt.AddChild(expr, "")
	return stmt
}

// --- Expressions (Pratt parser) ---

func (p *tsParser) parseExpr(minBP int) *cst.Node {
	left := p.parsePrefix()
	if left == nil {
		return nil
	}

	for {
		tok := p.lex.peek()
		if tok.kind == tokEOF {
			break
		}

		// Postfix / infix call, member, subscript, generic instantiation
		switch tok.lit {
		case "(":
			if 18 < minBP {
				return left
			}
			args := p.parseArguments()
			call := p.node("call_expression", true, left.StartByte(), args.EndByte())
			call.AddChild(left, "function")
			call.AddChild(args, "arguments")
			left = call
			continue

		case ".", "?.":
			if 18 < minBP {
				return left
			}
			p.lex.next()
			if tok.lit == "?." && p.lex.peek().lit == "(" {
				args := p.parseArguments()
				call := p.node("call_expression", true, left.StartByte(), args.EndByte())
				call.AddChild(left, "function")
				call.AddChild(args, "arguments")
				left = call
				continue
			}
			if tok.lit == "?." && p.lex.peek().lit == "[" {
				p.lex.next()
				idx := p.parseExpr(0)
				end := p.lastConsumedEnd(left.EndByte())
				if p.lex.peek().lit == "]" {
					end = p.lex.next().end
				}
				sub := p.node("subscript_expression", true, left.StartByte(), end)
				sub.AddChild(left, "object")
				if idx != nil {
					sub.AddChild(idx, "index")
				}
				left = sub
				continue
			}
			if p.lex.peek().kind == tokIdent {
				propTok := p.lex.next()
				mem := p.node("member_expression", true, left.StartByte(), propTok.end)
				mem.AddChild(left, "object")
				mem.AddChild(p.tokNode("property_identifier", true, propTok), "property")
				left = mem
				continue
			}
			// Incomplete member access
			left.SetHasError(true)
			return left

		case "[":
			if 18 < minBP {
				return left
			}
			p.lex.next()
			idx := p.parseExpr(0)
			end := p.lastConsumedEnd(left.EndByte())
			if p.lex.peek().lit == "]" {
				end = p.lex.next().end
			} else {
				left.SetHasError(true)
			}
			sub := p.node("subscript_expression", true, left.StartByte(), end)
			sub.AddChild(left, "object")
			if idx != nil {
				sub.AddChild(idx, "index")
			}
			left = sub
			continue

		case "<":
			// Generic call or tagged template: `fn<T>(...)` or `tag<T>`...``
			if p.isTS && 18 >= minBP && p.looksLikeGenericCall() {
				p.skipTypeArgumentsOrParams()
				continue
			}

		case "++", "--":
			if !tok.lineBreak && 17 >= minBP {
				t := p.lex.next()
				upd := p.node("update_expression", true, left.StartByte(), t.end)
				upd.AddChild(left, "argument")
				left = upd
				continue
			}

		case "!":
			if p.isTS && !tok.lineBreak && 17 >= minBP {
				t := p.lex.next()
				nn := p.node("non_null_expression", true, left.StartByte(), t.end)
				nn.AddChild(left, "")
				left = nn
				continue
			}
		}

		// TypeScript `as Type` / `satisfies Type`
		if p.isTS && !tok.lineBreak && tok.kind == tokIdent && (tok.lit == "as" || tok.lit == "satisfies") {
			if 10 < minBP {
				return left
			}
			kw := p.lex.next()
			end := p.consumeTypeExpr()
			kind := "as_expression"
			if kw.lit == "satisfies" {
				kind = "satisfies_expression"
			}
			n := p.node(kind, true, left.StartByte(), end)
			n.AddChild(left, "")
			left = n
			continue
		}

		// Assignment
		if tok.lit == "=" || isAugmentedAssignOp(tok.lit) {
			if 2 < minBP {
				return left
			}
			op := p.lex.next()
			right := p.parseExpr(2)
			kind := "assignment_expression"
			if op.lit != "=" {
				kind = "augmented_assignment_expression"
			}
			end := op.end
			if right != nil {
				end = right.EndByte()
			}
			asg := p.node(kind, true, left.StartByte(), end)
			asg.AddChild(left, "left")
			if right != nil {
				asg.AddChild(right, "right")
			}
			left = asg
			continue
		}

		// Ternary `? :`
		if tok.lit == "?" {
			if 3 < minBP {
				return left
			}
			p.lex.next()
			cons := p.parseExpr(0)
			if p.lex.peek().lit == ":" {
				p.lex.next()
			}
			alt := p.parseExpr(2)
			end := p.lastConsumedEnd(left.EndByte())
			if alt != nil {
				end = alt.EndByte()
			}
			tern := p.node("ternary_expression", true, left.StartByte(), end)
			tern.AddChild(left, "condition")
			if cons != nil {
				tern.AddChild(cons, "consequence")
			}
			if alt != nil {
				tern.AddChild(alt, "alternative")
			}
			left = tern
			continue
		}

		// Comma sequence expression (only at minBP == 0)
		if tok.lit == "," {
			if 0 < minBP || minBP > 0 {
				return left
			}
			// Wait: only allow comma operator when minBP == 0
			p.lex.next()
			right := p.parseExpr(1)
			end := left.EndByte()
			if right != nil {
				end = right.EndByte()
			}
			seq := p.node("sequence_expression", true, left.StartByte(), end)
			seq.AddChild(left, "")
			if right != nil {
				seq.AddChild(right, "")
			}
			left = seq
			continue
		}

		// Binary operator
		lbp, rbp, ok := binaryOpBP(tok)
		if !ok || lbp < minBP {
			break
		}
		op := p.lex.next()
		right := p.parseExpr(rbp)
		end := op.end
		if right != nil {
			end = right.EndByte()
		}
		bin := p.node("binary_expression", true, left.StartByte(), end)
		bin.AddChild(left, "left")
		if right != nil {
			bin.AddChild(right, "right")
		}
		left = bin
	}

	return left
}

func (p *tsParser) parsePrefix() *cst.Node {
	tok := p.lex.peek()
	if tok.kind == tokEOF {
		return nil
	}

	switch tok.kind {
	case tokNumber:
		return p.tokNode("number", true, p.lex.next())
	case tokString:
		return p.tokNode("string", true, p.lex.next())
	case tokTemplateFull:
		return p.tokNode("template_string", true, p.lex.next())
	case tokTemplateHead:
		return p.parseTemplateString()
	case tokRegex:
		return p.tokNode("regex", true, p.lex.next())
	case tokIdent:
		switch tok.lit {
		case "this":
			return p.tokNode("this", true, p.lex.next())
		case "super":
			return p.tokNode("super", true, p.lex.next())
		case "true", "false":
			return p.tokNode(tok.lit, true, p.lex.next())
		case "null":
			return p.tokNode("null", true, p.lex.next())
		case "async":
			if p.looksLikeAsyncFunctionExpr() {
				return p.parseFunctionExpression()
			}
			if p.looksLikeAsyncArrow() {
				return p.parseArrowFunction(true, false)
			}
		case "function":
			return p.parseFunctionExpression()
		case "class":
			return p.parseClassDeclaration(false)
		case "new":
			return p.parseNewExpression()
		case "await":
			kw := p.lex.next()
			arg := p.parseExpr(15)
			end := kw.end
			if arg != nil {
				end = arg.EndByte()
			}
			aw := p.node("await_expression", true, kw.start, end)
			if arg != nil {
				aw.AddChild(arg, "")
			}
			return aw
		case "yield":
			kw := p.lex.next()
			if p.lex.peek().lit == "*" {
				p.lex.next()
			}
			var arg *cst.Node
			if !p.isASI() && p.lex.peek().lit != ")" && p.lex.peek().lit != "]" && p.lex.peek().lit != "," && p.lex.peek().lit != ";" {
				arg = p.parseExpr(2)
			}
			end := kw.end
			if arg != nil {
				end = arg.EndByte()
			}
			yn := p.node("yield_expression", true, kw.start, end)
			if arg != nil {
				yn.AddChild(arg, "")
			}
			return yn
		case "typeof", "void", "delete":
			kw := p.lex.next()
			arg := p.parseExpr(15)
			end := kw.end
			if arg != nil {
				end = arg.EndByte()
			}
			un := p.node("unary_expression", true, kw.start, end)
			if arg != nil {
				un.AddChild(arg, "argument")
			}
			return un
		case "import":
			kw := p.lex.next()
			if p.lex.peek().lit == "." {
				p.lex.next()
				if p.lex.peek().kind == tokIdent {
					prop := p.lex.next()
					return p.node("meta_property", true, kw.start, prop.end)
				}
			}
			return p.tokNode("import", true, kw)
		}

		// Single-parameter arrow function `x => ...`
		st := p.lex.save()
		_ = p.lex.next()
		if !p.lex.peek().lineBreak && p.lex.peek().lit == "=>" {
			p.lex.restore(st)
			return p.parseArrowFunction(false, false)
		}
		p.lex.restore(st)
		return p.tokNode("identifier", true, p.lex.next())
	}

	switch tok.lit {
	case "(":
		if p.looksLikeArrowParams() {
			return p.parseArrowFunction(false, false)
		}
		openTok := p.lex.next()
		inner := p.parseExpr(0)
		end := openTok.end
		hasErr := false
		if p.lex.peek().lit == ")" {
			end = p.lex.next().end
		} else {
			hasErr = true
		}
		par := p.node("parenthesized_expression", true, openTok.start, end)
		par.SetHasError(hasErr)
		if inner != nil {
			par.AddChild(inner, "")
		}
		return par

	case "[":
		return p.parseArrayLiteral()

	case "{":
		return p.parseObjectLiteral()

	case "<":
		if p.isJSX {
			if p.looksLikeGenericArrow() {
				return p.parseArrowFunction(false, true)
			}
			return p.parseJSXElementOrFragment()
		}
		if p.isTS {
			if p.looksLikeGenericArrow() {
				return p.parseArrowFunction(false, true)
			}
			// Legacy TS `<Type>expr` assertion
			start := tok.start
			p.skipTypeArgumentsOrParams()
			expr := p.parseExpr(15)
			end := p.lastConsumedEnd(start)
			if expr != nil {
				end = expr.EndByte()
			}
			ta := p.node("type_assertion", true, start, end)
			if expr != nil {
				ta.AddChild(expr, "")
			}
			return ta
		}

	case "!", "~", "+", "-":
		op := p.lex.next()
		arg := p.parseExpr(15)
		end := op.end
		if arg != nil {
			end = arg.EndByte()
		}
		un := p.node("unary_expression", true, op.start, end)
		if arg != nil {
			un.AddChild(arg, "argument")
		}
		return un

	case "++", "--":
		op := p.lex.next()
		arg := p.parseExpr(16)
		end := op.end
		if arg != nil {
			end = arg.EndByte()
		}
		upd := p.node("update_expression", true, op.start, end)
		if arg != nil {
			upd.AddChild(arg, "argument")
		}
		return upd

	case "...":
		op := p.lex.next()
		arg := p.parseExpr(1)
		end := op.end
		if arg != nil {
			end = arg.EndByte()
		}
		sp := p.node("spread_element", true, op.start, end)
		if arg != nil {
			sp.AddChild(arg, "")
		}
		return sp
	}

	return nil
}

func (p *tsParser) parseTemplateString() *cst.Node {
	head := p.lex.next() // tokTemplateHead
	node := p.node("template_string", true, head.start, head.end)
	for p.lex.peek().kind != tokEOF {
		subStart := head.end
		expr := p.parseExpr(0)
		if expr != nil {
			subStart = expr.StartByte()
		}
		nxt := p.lex.peek()
		if nxt.kind == tokTemplateMid {
			mid := p.lex.next()
			sub := p.node("template_substitution", true, subStart, mid.start)
			if expr != nil {
				sub.AddChild(expr, "")
			}
			node.AddChild(sub, "")
			node.SetEndByte(mid.end)
			continue
		}
		if nxt.kind == tokTemplateTail {
			tail := p.lex.next()
			sub := p.node("template_substitution", true, subStart, tail.start)
			if expr != nil {
				sub.AddChild(expr, "")
			}
			node.AddChild(sub, "")
			node.SetEndByte(tail.end)
			break
		}
		node.SetHasError(true)
		break
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseNewExpression() *cst.Node {
	newTok := p.lex.next() // "new"
	if p.lex.peek().lit == "." {
		p.lex.next()
		if p.lex.peek().kind == tokIdent {
			prop := p.lex.next()
			return p.node("meta_property", true, newTok.start, prop.end)
		}
	}
	node := p.node("new_expression", true, newTok.start, newTok.end)
	// Parse constructor target (identifier / member_expression / nested new) without consuming call `(`
	var ctor *cst.Node
	if p.lex.peek().kind == tokIdent && p.lex.peek().lit == "new" {
		ctor = p.parseNewExpression()
	} else {
		ctor = p.parsePrefix()
		for {
			if p.lex.peek().lit == "." {
				p.lex.next()
				if p.lex.peek().kind == tokIdent {
					prop := p.lex.next()
					mem := p.node("member_expression", true, ctor.StartByte(), prop.end)
					mem.AddChild(ctor, "object")
					mem.AddChild(p.tokNode("property_identifier", true, prop), "property")
					ctor = mem
					continue
				}
			}
			if p.lex.peek().lit == "[" {
				p.lex.next()
				idx := p.parseExpr(0)
				end := p.lastConsumedEnd(ctor.EndByte())
				if p.lex.peek().lit == "]" {
					end = p.lex.next().end
				}
				sub := p.node("subscript_expression", true, ctor.StartByte(), end)
				sub.AddChild(ctor, "object")
				if idx != nil {
					sub.AddChild(idx, "index")
				}
				ctor = sub
				continue
			}
			if p.isTS && p.lex.peek().lit == "<" && p.looksLikeGenericCall() {
				p.skipTypeArgumentsOrParams()
				continue
			}
			break
		}
	}
	if ctor != nil {
		node.AddChild(ctor, "constructor")
		node.SetEndByte(ctor.EndByte())
	}
	if p.lex.peek().lit == "(" {
		args := p.parseArguments()
		node.AddChild(args, "arguments")
		node.SetEndByte(args.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseArguments() *cst.Node {
	openTok := p.lex.next() // '('
	args := p.node("arguments", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != ")" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		before := p.lex.peek().start
		arg := p.parseExpr(1) // stop at comma
		if arg != nil {
			args.AddChild(arg, "")
		}
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != ")" {
			if p.lex.peek().start == before {
				errT := p.lex.next()
				args.AddChild(p.errNode(errT.start, errT.end), "")
			}
			break
		}
	}
	if p.lex.peek().lit == ")" {
		cTok := p.lex.next()
		args.SetEndByte(cTok.end)
		args.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		args.SetHasError(true)
	}
	return args
}

func (p *tsParser) parseArrayLiteral() *cst.Node {
	openTok := p.lex.next() // '['
	arr := p.node("array", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "]" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		before := p.lex.peek().start
		elem := p.parseExpr(1)
		if elem != nil {
			arr.AddChild(elem, "")
		}
		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "]" {
			if p.lex.peek().start == before {
				errT := p.lex.next()
				arr.AddChild(p.errNode(errT.start, errT.end), "")
			}
			break
		}
	}
	if p.lex.peek().lit == "]" {
		cTok := p.lex.next()
		arr.SetEndByte(cTok.end)
		arr.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		arr.SetHasError(true)
	}
	return arr
}

func (p *tsParser) parseObjectLiteral() *cst.Node {
	openTok := p.lex.next() // '{'
	obj := p.node("object", true, openTok.start, openTok.end)
	for p.lex.peek().kind != tokEOF && p.lex.peek().lit != "}" {
		if p.lex.peek().lit == "," {
			p.lex.next()
			continue
		}
		before := p.lex.peek().start
		if p.lex.peek().lit == "..." {
			obj.AddChild(p.parseExpr(1), "")
			if p.lex.peek().lit == "," {
				p.lex.next()
			}
			continue
		}

		// Method modifier (`async`, `get`, `set`)
		var asyncTok *tsToken
		if p.lex.peek().kind == tokIdent && (p.lex.peek().lit == "async" || p.lex.peek().lit == "get" || p.lex.peek().lit == "set") {
			st := p.lex.save()
			t := p.lex.next()
			nxt := p.lex.peek()
			if nxt.lit == ":" || nxt.lit == "," || nxt.lit == "}" || nxt.lit == "(" {
				p.lex.restore(st)
			} else if t.lit == "async" {
				tCopy := t
				asyncTok = &tCopy
			}
		}
		if p.lex.peek().lit == "*" {
			p.lex.next()
		}

		var keyTok tsToken
		var keyNode *cst.Node
		if p.lex.peek().lit == "[" {
			kStart := p.lex.peek().start
			kEnd := p.skipBalanced("[", "]")
			keyNode = p.node("computed_property_name", true, kStart, kEnd)
			keyTok = tsToken{start: kStart, end: kEnd}
		} else if p.lex.peek().kind == tokIdent || p.lex.peek().kind == tokString || p.lex.peek().kind == tokNumber {
			keyTok = p.lex.next()
			keyNode = p.tokNode("property_identifier", true, keyTok)
		} else {
			errT := p.lex.next()
			obj.AddChild(p.errNode(errT.start, errT.end), "")
			break
		}

		// Method shorthand `{ foo(a) { ... } }`
		if p.lex.peek().lit == "(" || (p.isTS && p.lex.peek().lit == "<") {
			if p.isTS && p.lex.peek().lit == "<" {
				p.skipTypeArgumentsOrParams()
			}
			if p.lex.peek().lit == "(" {
				mNode := p.node("method_definition", true, before, keyTok.end)
				if asyncTok != nil {
					mNode.AddChild(p.tokNode("async", false, *asyncTok), "")
				}
				mNode.AddChild(keyNode, "name")
				params := p.parseFormalParameters()
				mNode.AddChild(params, "parameters")
				mNode.SetEndByte(params.EndByte())
				if p.isTS && p.lex.peek().lit == ":" {
					rt := p.parseTypeAnnotation()
					mNode.AddChild(rt, "return_type")
					mNode.SetEndByte(rt.EndByte())
				}
				if p.lex.peek().lit == "{" {
					body := p.parseBlock()
					mNode.AddChild(body, "body")
					mNode.SetEndByte(body.EndByte())
				}
				mNode.SetEndPos(p.lex.pointAt(mNode.EndByte()))
				obj.AddChild(mNode, "")
				if p.lex.peek().lit == "," {
					p.lex.next()
				}
				continue
			}
		}

		if p.lex.peek().lit == ":" {
			p.lex.next()
			val := p.parseExpr(1)
			end := keyNode.EndByte()
			if val != nil {
				end = val.EndByte()
			}
			pair := p.node("pair", true, keyNode.StartByte(), end)
			pair.AddChild(keyNode, "key")
			if val != nil {
				pair.AddChild(val, "value")
			}
			obj.AddChild(pair, "")
		} else if keyTok.kind == tokIdent {
			obj.AddChild(p.tokNode("shorthand_property_identifier", true, keyTok), "")
		}

		if p.lex.peek().lit == "," {
			p.lex.next()
		} else if p.lex.peek().lit != "}" {
			if p.lex.peek().start == before {
				errT := p.lex.next()
				obj.AddChild(p.errNode(errT.start, errT.end), "")
			}
			break
		}
	}
	if p.lex.peek().lit == "}" {
		cTok := p.lex.next()
		obj.SetEndByte(cTok.end)
		obj.SetEndPos(p.lex.pointAt(cTok.end))
	} else {
		obj.SetHasError(true)
	}
	return obj
}

func (p *tsParser) parseFunctionExpression() *cst.Node {
	startTok := p.lex.peek()
	isAsync := false
	if startTok.kind == tokIdent && startTok.lit == "async" {
		isAsync = true
		p.lex.next()
	}
	fnTok := p.lex.next() // "function"
	if p.lex.peek().lit == "*" {
		p.lex.next()
	}
	node := p.node("function_expression", true, startTok.start, fnTok.end)
	if isAsync {
		node.AddChild(p.tokNode("async", false, startTok), "")
	}
	if p.lex.peek().kind == tokIdent {
		node.AddChild(p.tokNode("identifier", true, p.lex.next()), "name")
	}
	if p.isTS && p.lex.peek().lit == "<" {
		p.skipTypeArgumentsOrParams()
	}
	if p.lex.peek().lit == "(" {
		params := p.parseFormalParameters()
		node.AddChild(params, "parameters")
		node.SetEndByte(params.EndByte())
	}
	if p.isTS && p.lex.peek().lit == ":" {
		rt := p.parseTypeAnnotation()
		node.AddChild(rt, "return_type")
		node.SetEndByte(rt.EndByte())
	}
	if p.lex.peek().lit == "{" {
		body := p.parseBlock()
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

func (p *tsParser) parseArrowFunction(isAsync, hasGeneric bool) *cst.Node {
	start := p.lex.peek().start
	var asyncTok tsToken
	if isAsync {
		asyncTok = p.lex.next() // "async"
	}
	if hasGeneric && p.lex.peek().lit == "<" {
		p.skipTypeArgumentsOrParams()
	}

	node := p.node("arrow_function", true, start, start)
	if isAsync {
		node.AddChild(p.tokNode("async", false, asyncTok), "")
	}

	if p.lex.peek().lit == "(" {
		params := p.parseFormalParameters()
		node.AddChild(params, "parameters")
		if p.isTS && p.lex.peek().lit == ":" {
			rt := p.parseTypeAnnotation()
			node.AddChild(rt, "return_type")
		}
	} else if p.lex.peek().kind == tokIdent {
		idTok := p.lex.next()
		node.AddChild(p.tokNode("identifier", true, idTok), "parameter")
	}

	if p.lex.peek().lit == "=>" {
		p.lex.next()
	} else {
		node.SetHasError(true)
	}

	var body *cst.Node
	if p.lex.peek().lit == "{" {
		body = p.parseBlock()
	} else {
		body = p.parseExpr(1) // stop at comma
	}
	if body != nil {
		node.AddChild(body, "body")
		node.SetEndByte(body.EndByte())
	} else {
		node.SetEndByte(p.lastConsumedEnd(start))
	}
	node.SetEndPos(p.lex.pointAt(node.EndByte()))
	return node
}

// --- Lookahead Helpers ---

func (p *tsParser) looksLikeAsyncFunctionExpr() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	p.lex.next() // "async"
	nxt := p.lex.peek()
	return nxt.kind == tokIdent && nxt.lit == "function" && !nxt.lineBreak
}

func (p *tsParser) looksLikeAsyncArrow() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	p.lex.next() // "async"
	nxt := p.lex.peek()
	if nxt.lineBreak {
		return false
	}
	if nxt.kind == tokIdent {
		p.lex.next()
		return !p.lex.peek().lineBreak && p.lex.peek().lit == "=>"
	}
	if nxt.lit == "(" {
		return p.looksLikeArrowParams()
	}
	if p.isTS && nxt.lit == "<" {
		return p.looksLikeGenericArrow()
	}
	return false
}

func (p *tsParser) looksLikeArrowParams() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	if p.lex.peek().lit != "(" {
		return false
	}
	p.skipBalanced("(", ")")
	if p.isTS && p.lex.peek().lit == ":" {
		p.consumeTypeExprAfterColon()
	}
	return !p.lex.peek().lineBreak && p.lex.peek().lit == "=>"
}

func (p *tsParser) looksLikeGenericArrow() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	if p.lex.peek().lit != "<" {
		return false
	}
	p.skipTypeArgumentsOrParams()
	if p.lex.peek().lit != "(" {
		return false
	}
	p.skipBalanced("(", ")")
	if p.isTS && p.lex.peek().lit == ":" {
		p.consumeTypeExprAfterColon()
	}
	return !p.lex.peek().lineBreak && p.lex.peek().lit == "=>"
}

func (p *tsParser) looksLikeGenericCall() bool {
	st := p.lex.save()
	defer p.lex.restore(st)
	if p.lex.peek().lit != "<" {
		return false
	}
	p.skipTypeArgumentsOrParams()
	nxt := p.lex.peek()
	return nxt.lit == "(" || nxt.kind == tokTemplateFull || nxt.kind == tokTemplateHead
}

// --- TypeScript Type Helpers ---

func (p *tsParser) parseTypeAnnotation() *cst.Node {
	colonTok := p.lex.next() // ':'
	end := p.consumeTypeExpr()
	if end < colonTok.end {
		end = colonTok.end
	}
	return p.node("type_annotation", true, colonTok.start, end)
}

func (p *tsParser) consumeTypeExprAfterColon() uint {
	if p.lex.peek().lit == ":" {
		p.lex.next()
	}
	return p.consumeTypeExpr()
}

func (p *tsParser) consumeTypeExpr() uint {
	end := uint(p.lex.pos)
	expectTypeAtom := true
	for p.lex.peek().kind != tokEOF {
		tok := p.lex.peek()
		switch tok.lit {
		case ";", ",", ")", "]", "}", "=":
			return end
		case "=>":
			return end
		case "{":
			if !expectTypeAtom {
				return end
			}
			end = p.skipBalanced("{", "}")
			expectTypeAtom = false
			continue
		case "(":
			if !expectTypeAtom {
				return end
			}
			end = p.skipBalanced("(", ")")
			if p.lex.peek().lit == "=>" {
				p.lex.next()
				end = p.consumeTypeExpr()
			}
			expectTypeAtom = false
			continue
		case "[":
			// Tuple type `[A, B]` when expectTypeAtom, or array/indexed type `T[]` / `T[K]` when !expectTypeAtom.
			end = p.skipBalanced("[", "]")
			expectTypeAtom = false
			continue
		case "<":
			end = p.skipTypeArgumentsOrParams()
			expectTypeAtom = false
			continue
		case "|", "&", "?":
			end = p.lex.next().end
			expectTypeAtom = true
			continue
		case ":":
			if expectTypeAtom {
				return end
			}
			end = p.lex.next().end
			expectTypeAtom = true
			continue
		case ".":
			end = p.lex.next().end
			expectTypeAtom = true
			continue
		}

		// ASI: stop at newline unless continuing a union/intersection/conditional or expecting a type atom.
		if tok.lineBreak && !expectTypeAtom {
			return end
		}
		if !expectTypeAtom {
			// Two adjacent identifiers/keywords (except `extends`, `is`, `infer`) mean type ended.
			if tok.kind == tokIdent && tok.lit != "extends" && tok.lit != "is" {
				return end
			}
			if tok.kind != tokIdent {
				return end
			}
		}

		t := p.lex.next()
		end = t.end
		if t.kind == tokIdent && (t.lit == "keyof" || t.lit == "typeof" || t.lit == "readonly" || t.lit == "infer" || t.lit == "extends" || t.lit == "is" || t.lit == "unique" || t.lit == "new") {
			expectTypeAtom = true
		} else {
			expectTypeAtom = false
		}
	}
	return end
}

func (p *tsParser) skipTypeArgumentsOrParams() uint {
	if p.lex.peek().lit != "<" {
		return uint(p.lex.pos)
	}
	openTok := p.lex.next()
	end := openTok.end
	depth := 1
	for p.lex.peek().kind != tokEOF && depth > 0 {
		tok := p.lex.peek()
		switch tok.lit {
		case "<":
			depth++
			end = p.lex.next().end
		case ">":
			depth--
			end = p.lex.next().end
		case ">>":
			depth -= 2
			end = p.lex.next().end
		case ">>>":
			depth -= 3
			end = p.lex.next().end
		case "(":
			end = p.skipBalanced("(", ")")
		case "[":
			end = p.skipBalanced("[", "]")
		case "{":
			end = p.skipBalanced("{", "}")
		case ";":
			// Bail out if unclosed `<` hits a statement boundary.
			return end
		default:
			// `type_params` / `type_args` can contain `(x: T) => R` inside parens (handled above)
			// or conditional/fn types directly inside `<...>`: consume token and continue.
			end = p.lex.next().end
		}
	}
	return end
}

func (p *tsParser) skipBalanced(openLit, closeLit string) uint {
	if p.lex.peek().lit != openLit {
		return uint(p.lex.pos)
	}
	end := p.lex.next().end
	depth := 1
	for p.lex.peek().kind != tokEOF && depth > 0 {
		tok := p.lex.next()
		end = tok.end
		switch tok.lit {
		case openLit:
			depth++
		case closeLit:
			depth--
		}
	}
	return end
}

// --- JSX / TSX ---

func (p *tsParser) parseJSXElementOrFragment() *cst.Node {
	openAngle := p.lex.next() // '<'
	if p.lex.peek().lit == ">" {
		p.lex.next() // '>'
		frag := p.node("jsx_fragment", true, openAngle.start, openAngle.end+1)
		p.parseJSXChildren(frag, "")
		return frag
	}

	tagName := ""
	tagStart := openAngle.end
	tagEnd := openAngle.end
	if p.lex.peek().kind == tokIdent {
		idTok := p.lex.next()
		tagStart = idTok.start
		tagEnd = idTok.end
		tagName = idTok.lit
		for p.lex.peek().lit == "." {
			p.lex.next()
			if p.lex.peek().kind == tokIdent {
				prop := p.lex.next()
				tagEnd = prop.end
				tagName += "." + prop.lit
			}
		}
	}

	openElem := p.node("jsx_opening_element", true, openAngle.start, tagEnd)
	if tagName != "" {
		openElem.AddChild(p.node("identifier", true, tagStart, tagEnd), "name")
	}

	selfClosing := false
	for p.lex.peek().kind != tokEOF {
		if p.lex.peek().lit == "/>" || (p.lex.peek().lit == "/" && p.peekSecondLit() == ">") {
			if p.lex.peek().lit == "/" {
				p.lex.next()
			}
			cTok := p.lex.next() // '>'
			selfClosing = true
			openElem.SetEndByte(cTok.end)
			openElem.SetEndPos(p.lex.pointAt(cTok.end))
			break
		}
		if p.lex.peek().lit == ">" {
			cTok := p.lex.next()
			openElem.SetEndByte(cTok.end)
			openElem.SetEndPos(p.lex.pointAt(cTok.end))
			break
		}
		if p.lex.peek().lit == "{" {
			// Spread attribute `{...props}`
			bStart := p.lex.next().start
			expr := p.parseExpr(0)
			bEnd := p.lastConsumedEnd(bStart)
			if p.lex.peek().lit == "}" {
				bEnd = p.lex.next().end
			}
			attr := p.node("jsx_expression", true, bStart, bEnd)
			if expr != nil {
				attr.AddChild(expr, "")
			}
			openElem.AddChild(attr, "")
			continue
		}
		if p.lex.peek().kind == tokIdent {
			attrTok := p.lex.next()
			attr := p.node("jsx_attribute", true, attrTok.start, attrTok.end)
			attr.AddChild(p.tokNode("property_identifier", true, attrTok), "")
			if p.lex.peek().lit == "=" {
				p.lex.next()
				switch p.lex.peek().kind {
				case tokString:
					sTok := p.lex.next()
					attr.AddChild(p.tokNode("string", true, sTok), "")
					attr.SetEndByte(sTok.end)
				default:
					if p.lex.peek().lit == "{" {
						bStart := p.lex.next().start
						expr := p.parseExpr(0)
						bEnd := p.lastConsumedEnd(bStart)
						if p.lex.peek().lit == "}" {
							bEnd = p.lex.next().end
						}
						je := p.node("jsx_expression", true, bStart, bEnd)
						if expr != nil {
							je.AddChild(expr, "")
						}
						attr.AddChild(je, "")
						attr.SetEndByte(bEnd)
					}
				}
			}
			attr.SetEndPos(p.lex.pointAt(attr.EndByte()))
			openElem.AddChild(attr, "")
			continue
		}
		errT := p.lex.next()
		openElem.AddChild(p.errNode(errT.start, errT.end), "")
		break
	}

	if selfClosing {
		openElem.SetKind("jsx_self_closing_element")
		return openElem
	}

	elem := p.node("jsx_element", true, openElem.StartByte(), openElem.EndByte())
	elem.AddChild(openElem, "open_tag")
	p.parseJSXChildren(elem, tagName)
	return elem
}

func (p *tsParser) peekSecondLit() string {
	st := p.lex.save()
	defer p.lex.restore(st)
	p.lex.next()
	return p.lex.peek().lit
}

func (p *tsParser) parseJSXChildren(parent *cst.Node, openTag string) {
	if p.jsxDepth >= maxJSXDepth {
		parent.SetHasError(true)
		return
	}
	p.jsxDepth++
	defer func() { p.jsxDepth-- }()

	n := len(p.src)
	for {
		if p.ctx != nil && p.ctx.Err() != nil {
			parent.SetHasError(true)
			return
		}
		// Reset lexer buffered lookahead so we can scan raw JSX text cleanly from p.lex.pos.
		if p.lex.hasCur {
			p.lex.pos = int(p.lex.cur.start)
			p.lex.hasCur = false
		}
		if p.lex.pos >= n {
			parent.SetHasError(true)
			return
		}
		// Scan raw JSX text up to '<' or '{'
		textStart := p.lex.pos
		for p.lex.pos < n && p.src[p.lex.pos] != '<' && p.src[p.lex.pos] != '{' {
			p.lex.pos++
		}
		if p.lex.pos > textStart {
			txt := strings.TrimSpace(string(p.src[textStart:p.lex.pos]))
			if txt != "" {
				parent.AddChild(p.node("jsx_text", true, uint(textStart), uint(p.lex.pos)), "")
			}
		}
		if p.lex.pos >= n {
			parent.SetHasError(true)
			return
		}
		if p.src[p.lex.pos] == '{' {
			bStart := p.lex.next().start // '{'
			if p.lex.peek().lit != "}" {
				expr := p.parseExpr(0)
				bEnd := p.lastConsumedEnd(bStart)
				if p.lex.peek().lit == "}" {
					bEnd = p.lex.next().end
				}
				je := p.node("jsx_expression", true, bStart, bEnd)
				if expr != nil {
					je.AddChild(expr, "")
				}
				parent.AddChild(je, "")
			} else {
				p.lex.next() // '}'
			}
			continue
		}
		// '</tag>' or '</>' closing element
		if p.lex.pos+1 < n && p.src[p.lex.pos+1] == '/' {
			closeStart := uint(p.lex.pos)
			p.lex.pos += 2 // consume '</' directly without triggering regex scan on '/'
			p.lex.hasCur = false
			p.lex.canRegex = false
			for p.lex.peek().kind != tokEOF && p.lex.peek().lit != ">" {
				p.lex.next()
			}
			closeEnd := closeStart + 2
			if p.lex.peek().lit == ">" {
				closeEnd = p.lex.next().end
			} else {
				parent.SetHasError(true)
			}
			_ = openTag
			closing := p.node("jsx_closing_element", true, closeStart, closeEnd)
			parent.AddChild(closing, "close_tag")
			parent.SetEndByte(closeEnd)
			parent.SetEndPos(p.lex.pointAt(closeEnd))
			return
		}
		childElem := p.parseJSXElementOrFragment()
		if childElem != nil {
			parent.AddChild(childElem, "")
			parent.SetEndByte(childElem.EndByte())
			parent.SetEndPos(childElem.EndPosition())
		}
	}
}

// --- Operator Precedence ---

func isAugmentedAssignOp(op string) bool {
	switch op {
	case "+=", "-=", "*=", "/=", "%=", "**=", "<<=", ">>=", ">>>=", "&=", "|=", "^=", "&&=", "||=", "??=":
		return true
	default:
		return false
	}
}

func binaryOpBP(tok tsToken) (int, int, bool) {
	switch tok.lit {
	case "??", "||":
		return 4, 5, true
	case "&&":
		return 5, 6, true
	case "|":
		return 6, 7, true
	case "^":
		return 7, 8, true
	case "&":
		return 8, 9, true
	case "==", "!=", "===", "!==":
		return 9, 10, true
	case "<", "<=", ">", ">=":
		return 10, 11, true
	case "<<", ">>", ">>>":
		return 11, 12, true
	case "+", "-":
		return 12, 13, true
	case "*", "/", "%":
		return 13, 14, true
	case "**":
		return 14, 14, true // right-associative
	}
	if tok.kind == tokIdent && (tok.lit == "in" || tok.lit == "instanceof") {
		return 10, 11, true
	}
	return 0, 0, false
}
