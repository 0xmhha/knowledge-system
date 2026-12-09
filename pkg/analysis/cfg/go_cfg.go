package cfg

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"regexp"
	"strings"
	"unicode"

	gocfg "golang.org/x/tools/go/cfg"
)

// BuildGoCFG builds an intraprocedural CFG for a parsed Go function
// declaration using golang.org/x/tools/go/cfg and go/ast.
func BuildGoCFG(fset *token.FileSet, fn *ast.FuncDecl) *CFG {
	if fn == nil || fn.Body == nil {
		return &CFG{Language: "go"}
	}
	if fset == nil {
		fset = token.NewFileSet()
	}

	g := gocfg.New(fn.Body, goCallMayReturn)
	exitID := len(g.Blocks)
	c := &CFG{
		Language: "go",
		FuncName: fn.Name.Name,
		Blocks:   make([]*Block, len(g.Blocks)+1),
		Entry:    0,
		Exit:     exitID,
	}

	for i, gb := range g.Blocks {
		blk := &Block{
			ID:      i,
			Live:    gb.Live,
			Returns: gb.Return() != nil,
		}
		for _, node := range gb.Nodes {
			si := extractGoStmtInfo(fset, node)
			if si.Line > 0 {
				if blk.StartLine == 0 || si.Line < blk.StartLine {
					blk.StartLine = si.Line
				}
				if si.Line > blk.EndLine {
					blk.EndLine = si.Line
				}
			}
			blk.Stmts = append(blk.Stmts, si)
		}
		c.Blocks[i] = blk
	}

	// Prepend parameter and named-return definitions into the Entry block so
	// reaching-definitions tracks parameter flow into the function body.
	if len(c.Blocks) > 0 && fn.Type != nil {
		paramDefs := extractParamDefs(fn.Type)
		if len(paramDefs) > 0 {
			entryLine := posLine(fset, fn.Pos())
			paramStmt := StmtInfo{
				Line: entryLine,
				Kind: "param",
				Defs: paramDefs,
			}
			c.Blocks[0].Stmts = append([]StmtInfo{paramStmt}, c.Blocks[0].Stmts...)
			if c.Blocks[0].StartLine == 0 || (entryLine > 0 && entryLine < c.Blocks[0].StartLine) {
				c.Blocks[0].StartLine = entryLine
			}
		}
	}

	exitBlk := &Block{
		ID:     exitID,
		Live:   true,
		IsExit: true,
	}
	c.Blocks[exitID] = exitBlk

	for i, gb := range g.Blocks {
		blk := c.Blocks[i]
		for _, succ := range gb.Succs {
			c.AddEdge(i, int(succ.Index))
		}
		if gb.Live && len(gb.Succs) == 0 {
			if gb.Return() != nil || !endsWithNoReturnCall(gb.Nodes) {
				blk.Returns = true
				c.AddEdge(i, exitID)
			}
		}
	}

	return c
}

// BuildGoCFGFromSource parses Go source code (a complete file, standalone
// function declaration, or function body snippet) and builds an intraprocedural
// CFG. Line numbers are shifted so line 1 of src maps to startLine (default 1).
func BuildGoCFGFromSource(src []byte, startLine int) (*CFG, error) {
	if len(strings.TrimSpace(string(src))) == 0 {
		return nil, fmt.Errorf("empty Go source")
	}
	if startLine <= 0 {
		startLine = 1
	}

	fset := token.NewFileSet()
	var file *ast.File
	var err error
	headerLines := 0

	// 1. Try as complete Go source file.
	file, err = parser.ParseFile(fset, "snippet.go", src, 0)
	if err != nil || firstFuncDecl(file) == nil {
		// 2. Try wrapping as package + function declaration.
		wrapped := append([]byte("package p\n"), src...)
		fset = token.NewFileSet()
		file, err = parser.ParseFile(fset, "snippet.go", wrapped, 0)
		if err == nil && firstFuncDecl(file) != nil {
			headerLines = 1
		} else {
			// 3. Try wrapping as a function body.
			wrappedBody := append([]byte("package p\nfunc _fn() {\n"), src...)
			wrappedBody = append(wrappedBody, []byte("\n}")...)
			fset = token.NewFileSet()
			file, err = parser.ParseFile(fset, "snippet.go", wrappedBody, 0)
			if err != nil {
				return nil, fmt.Errorf("parse Go snippet: %w", err)
			}
			headerLines = 2
		}
	}

	fn := firstFuncDecl(file)
	if fn == nil || fn.Body == nil {
		return nil, fmt.Errorf("no Go function with body found")
	}

	c := BuildGoCFG(fset, fn)
	shift := (startLine - 1) - headerLines
	if shift != 0 {
		shiftCFGLines(c, shift)
	}
	return c, nil
}

func firstFuncDecl(file *ast.File) *ast.FuncDecl {
	if file == nil {
		return nil
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			return fn
		}
	}
	return nil
}

func shiftCFGLines(c *CFG, delta int) {
	for _, b := range c.Blocks {
		if b.StartLine > 0 {
			b.StartLine += delta
			if b.StartLine < 1 {
				b.StartLine = 1
			}
		}
		if b.EndLine > 0 {
			b.EndLine += delta
			if b.EndLine < 1 {
				b.EndLine = 1
			}
		}
		for i := range b.Stmts {
			if b.Stmts[i].Line > 0 {
				b.Stmts[i].Line += delta
				if b.Stmts[i].Line < 1 {
					b.Stmts[i].Line = 1
				}
			}
		}
	}
}

func goCallMayReturn(call *ast.CallExpr) bool {
	if call == nil {
		return true
	}
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		if fn.Name == "panic" {
			return false
		}
	case *ast.SelectorExpr:
		if id, ok := fn.X.(*ast.Ident); ok {
			if id.Name == "os" && fn.Sel.Name == "Exit" {
				return false
			}
			if (id.Name == "log" || id.Name == "t") && strings.HasPrefix(fn.Sel.Name, "Fatal") {
				return false
			}
		}
	}
	return true
}

func endsWithNoReturnCall(nodes []ast.Node) bool {
	if len(nodes) == 0 {
		return false
	}
	last := nodes[len(nodes)-1]
	es, ok := last.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := es.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	return !goCallMayReturn(call)
}

func posLine(fset *token.FileSet, pos token.Pos) int {
	if fset == nil || !pos.IsValid() {
		return 0
	}
	return fset.Position(pos).Line
}

func extractParamDefs(ft *ast.FuncType) []string {
	var defs []string
	appendFieldList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, name := range f.Names {
				if name.Name != "" && name.Name != "_" {
					defs = append(defs, name.Name)
				}
			}
		}
	}
	appendFieldList(ft.Params)
	appendFieldList(ft.Results)
	return defs
}

func extractGoStmtInfo(fset *token.FileSet, node ast.Node) StmtInfo {
	si := StmtInfo{
		Line: posLine(fset, node.Pos()),
		Text: renderASTCompact(fset, node),
	}

	var defs, uses, calls []string
	defSeen := make(map[string]bool)
	useSeen := make(map[string]bool)
	callSeen := make(map[string]bool)

	addDef := func(name string) {
		if name != "" && name != "_" && !defSeen[name] {
			defSeen[name] = true
			defs = append(defs, name)
		}
	}
	addUse := func(name string) {
		if name != "" && name != "_" && !useSeen[name] {
			useSeen[name] = true
			uses = append(uses, name)
		}
	}
	addCall := func(name string) {
		if name != "" && !callSeen[name] {
			callSeen[name] = true
			calls = append(calls, name)
		}
		if isLockAcquireName(name) {
			si.IsLockAcq = true
		}
		if isLockReleaseName(name) {
			si.IsLockRel = true
		}
	}

	switch n := node.(type) {
	case *ast.AssignStmt:
		if n.Tok == token.DEFINE {
			si.Kind = "define"
		} else {
			si.Kind = "assign"
		}
		for _, lhs := range n.Lhs {
			target := exprSymbolName(lhs)
			if target != "" {
				addDef(target)
				if n.Tok != token.ASSIGN && n.Tok != token.DEFINE {
					addUse(target)
				}
			}
			// Index/deref subexpressions on LHS are reads (e.g., m[k] = v).
			collectExprIndexUses(lhs, addUse, addCall)
		}
		for _, rhs := range n.Rhs {
			collectExprUsesAndCalls(rhs, addUse, addCall)
		}

	case *ast.DeclStmt:
		si.Kind = "decl"
		if gd, ok := n.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range vs.Names {
						addDef(name.Name)
					}
					for _, val := range vs.Values {
						collectExprUsesAndCalls(val, addUse, addCall)
					}
				}
			}
		}

	case *ast.IncDecStmt:
		si.Kind = "assign"
		target := exprSymbolName(n.X)
		addDef(target)
		addUse(target)

	case *ast.DeferStmt:
		si.Kind = "defer"
		si.HasDefer = true
		if n.Call != nil {
			addCall(exprSymbolName(n.Call.Fun))
			collectExprUsesAndCalls(n.Call, addUse, addCall)
		}

	case *ast.ReturnStmt:
		si.Kind = "return"
		si.IsReturn = true
		for _, res := range n.Results {
			collectExprUsesAndCalls(res, addUse, addCall)
		}

	case *ast.SendStmt:
		si.Kind = "send"
		collectExprUsesAndCalls(n.Chan, addUse, addCall)
		collectExprUsesAndCalls(n.Value, addUse, addCall)

	case *ast.GoStmt:
		si.Kind = "go"
		if n.Call != nil {
			addCall(exprSymbolName(n.Call.Fun))
			collectExprUsesAndCalls(n.Call, addUse, addCall)
		}

	case *ast.ExprStmt:
		if call, ok := n.X.(*ast.CallExpr); ok {
			si.Kind = "call"
			addCall(exprSymbolName(call.Fun))
		} else {
			si.Kind = "expr"
		}
		collectExprUsesAndCalls(n.X, addUse, addCall)

	case *ast.RangeStmt:
		si.Kind = "range"
		if n.Key != nil {
			addDef(exprSymbolName(n.Key))
		}
		if n.Value != nil {
			addDef(exprSymbolName(n.Value))
		}
		collectExprUsesAndCalls(n.X, addUse, addCall)

	case *ast.BranchStmt:
		si.Kind = "branch"

	case ast.Expr:
		si.Kind = "cond"
		collectExprUsesAndCalls(n, addUse, addCall)

	default:
		si.Kind = "stmt"
		ast.Inspect(node, func(sub ast.Node) bool {
			if call, ok := sub.(*ast.CallExpr); ok {
				addCall(exprSymbolName(call.Fun))
			}
			return true
		})
	}

	si.Defs = defs
	si.Uses = uses
	si.Calls = calls
	return si
}

func exprSymbolName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		prefix := exprSymbolName(v.X)
		if prefix != "" {
			return prefix + "." + v.Sel.Name
		}
		return v.Sel.Name
	case *ast.ParenExpr:
		return exprSymbolName(v.X)
	case *ast.StarExpr:
		return exprSymbolName(v.X)
	default:
		return ""
	}
}

func collectExprIndexUses(lhs ast.Expr, addUse func(string), addCall func(string)) {
	switch v := lhs.(type) {
	case *ast.IndexExpr:
		collectExprUsesAndCalls(v.X, addUse, addCall)
		collectExprUsesAndCalls(v.Index, addUse, addCall)
	case *ast.IndexListExpr:
		collectExprUsesAndCalls(v.X, addUse, addCall)
		for _, idx := range v.Indices {
			collectExprUsesAndCalls(idx, addUse, addCall)
		}
	case *ast.StarExpr:
		collectExprUsesAndCalls(v.X, addUse, addCall)
	case *ast.SelectorExpr:
		// If writing x.f, x itself is read (dereferenced) unless x is a bare identifier.
		if _, ok := v.X.(*ast.Ident); !ok {
			collectExprUsesAndCalls(v.X, addUse, addCall)
		}
	}
}

func collectExprUsesAndCalls(e ast.Expr, addUse func(string), addCall func(string)) {
	if e == nil {
		return
	}
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			// Do not pull closure internals into enclosing block uses/calls.
			return false
		case *ast.CallExpr:
			addCall(exprSymbolName(x.Fun))
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				collectExprUsesAndCalls(sel.X, addUse, addCall)
			} else if _, ok := x.Fun.(*ast.Ident); !ok {
				collectExprUsesAndCalls(x.Fun, addUse, addCall)
			}
			for _, arg := range x.Args {
				collectExprUsesAndCalls(arg, addUse, addCall)
			}
			return false
		case *ast.SelectorExpr:
			if name := exprSymbolName(x); name != "" {
				addUse(name)
			}
			if root := rootIdentName(x.X); root != "" {
				addUse(root)
			}
			return false
		case *ast.Ident:
			if !isGoPredeclaredOrConst(x.Name) {
				addUse(x.Name)
			}
			return false
		}
		return true
	})
}

func rootIdentName(e ast.Expr) string {
	for {
		switch v := e.(type) {
		case *ast.Ident:
			return v.Name
		case *ast.SelectorExpr:
			e = v.X
		case *ast.ParenExpr:
			e = v.X
		default:
			return ""
		}
	}
}

func isGoPredeclaredOrConst(name string) bool {
	switch name {
	case "true", "false", "nil", "iota", "_":
		return true
	}
	return false
}

func isLockAcquireName(callName string) bool {
	return strings.HasSuffix(callName, ".Lock") ||
		strings.HasSuffix(callName, ".RLock") ||
		callName == "Lock" || callName == "RLock"
}

func isLockReleaseName(callName string) bool {
	return strings.HasSuffix(callName, ".Unlock") ||
		strings.HasSuffix(callName, ".RUnlock") ||
		callName == "Unlock" || callName == "RUnlock"
}

func renderASTCompact(fset *token.FileSet, node ast.Node) string {
	if node == nil || fset == nil {
		return ""
	}
	var sb strings.Builder
	if err := printer.Fprint(&sb, fset, node); err != nil {
		return ""
	}
	s := strings.Join(strings.Fields(sb.String()), " ")
	if len(s) > 120 {
		return s[:117] + "..."
	}
	return s
}

// ---------------------------------------------------------------------------
// Multi-language Structural CFG Builder (Wave 4 foundation)
// ---------------------------------------------------------------------------

// BuildStructuralCFG constructs an intraprocedural CFG for a Go or non-Go
// function snippet. Supported languages: "go", "python" ("py"), "typescript"
// ("ts"), "javascript" ("js"), "rust" ("rs"), "c", "cpp" ("c++"), "java".
func BuildStructuralCFG(lang string, src []byte, startLine int) (*CFG, error) {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if startLine <= 0 {
		startLine = 1
	}
	if norm == "" {
		return nil, fmt.Errorf("language is required")
	}
	if norm == "go" {
		c, err := BuildGoCFGFromSource(src, startLine)
		if err == nil {
			return c, nil
		}
		// Fall through to structural parser if Go snippet is partial/malformed.
	}

	switch norm {
	case "python", "py":
		return buildPythonStructuralCFG(src, startLine)
	case "typescript", "ts", "javascript", "js", "rust", "rs", "c", "cpp", "c++", "java", "go":
		return buildBraceStructuralCFG(norm, src, startLine)
	default:
		return nil, fmt.Errorf("unsupported language %q", lang)
	}
}

type structNode struct {
	kind    string // "stmt", "if", "for", "try", "switch"
	line    int
	text    string
	body    []*structNode
	orelse  []*structNode
	catch   []*structNode
	finally []*structNode
}

type sourceLine struct {
	lineNum int
	indent  int
	text    string
}

func buildPythonStructuralCFG(src []byte, startLine int) (*CFG, error) {
	raw := strings.ReplaceAll(string(src), "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	var parsed []sourceLine
	for i, ln := range lines {
		stripped := stripLineComment(ln, "#")
		trimmed := strings.TrimSpace(stripped)
		if trimmed == "" {
			continue
		}
		indent := countLeadingIndent(stripped)
		parsed = append(parsed, sourceLine{
			lineNum: startLine + i,
			indent:  indent,
			text:    trimmed,
		})
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("empty python snippet")
	}

	idx := 0
	// Skip function signature line `def ...:` if present at top level.
	if strings.HasPrefix(parsed[0].text, "def ") || strings.HasPrefix(parsed[0].text, "async def ") {
		idx = 1
	}
	nodes := parsePythonBlock(parsed, &idx, -1)
	return compileStructNodesToCFG("python", nodes), nil
}

func parsePythonBlock(lines []sourceLine, idx *int, minIndent int) []*structNode {
	var out []*structNode
	baseIndent := -1
	for *idx < len(lines) {
		ln := lines[*idx]
		if minIndent >= 0 && ln.indent <= minIndent {
			break
		}
		if baseIndent < 0 {
			baseIndent = ln.indent
		} else if ln.indent < baseIndent {
			break
		}

		txt := ln.text
		switch {
		case strings.HasPrefix(txt, "if ") && strings.HasSuffix(txt, ":"):
			node := &structNode{kind: "if", line: ln.lineNum, text: txt}
			*idx++
			node.body = parsePythonBlock(lines, idx, ln.indent)
			curElseTarget := node
			for *idx < len(lines) && lines[*idx].indent == ln.indent {
				nt := lines[*idx].text
				if strings.HasPrefix(nt, "elif ") && strings.HasSuffix(nt, ":") {
					elifNode := &structNode{kind: "if", line: lines[*idx].lineNum, text: nt}
					*idx++
					elifNode.body = parsePythonBlock(lines, idx, ln.indent)
					curElseTarget.orelse = []*structNode{elifNode}
					curElseTarget = elifNode
				} else if nt == "else:" {
					*idx++
					curElseTarget.orelse = parsePythonBlock(lines, idx, ln.indent)
					break
				} else {
					break
				}
			}
			out = append(out, node)

		case (strings.HasPrefix(txt, "for ") || strings.HasPrefix(txt, "async for ") || strings.HasPrefix(txt, "while ")) && strings.HasSuffix(txt, ":"):
			node := &structNode{kind: "for", line: ln.lineNum, text: txt}
			*idx++
			node.body = parsePythonBlock(lines, idx, ln.indent)
			out = append(out, node)

		case txt == "try:":
			node := &structNode{kind: "try", line: ln.lineNum, text: txt}
			*idx++
			node.body = parsePythonBlock(lines, idx, ln.indent)
			for *idx < len(lines) && lines[*idx].indent == ln.indent {
				nt := lines[*idx].text
				if (strings.HasPrefix(nt, "except") || nt == "else:") && strings.HasSuffix(nt, ":") {
					*idx++
					node.catch = append(node.catch, parsePythonBlock(lines, idx, ln.indent)...)
				} else if nt == "finally:" {
					*idx++
					node.finally = parsePythonBlock(lines, idx, ln.indent)
				} else {
					break
				}
			}
			out = append(out, node)

		case strings.HasPrefix(txt, "with ") && strings.HasSuffix(txt, ":"):
			node := &structNode{kind: "stmt", line: ln.lineNum, text: txt}
			*idx++
			body := parsePythonBlock(lines, idx, ln.indent)
			out = append(out, node)
			out = append(out, body...)

		default:
			*idx++
			out = append(out, &structNode{kind: "stmt", line: ln.lineNum, text: txt})
		}
	}
	return out
}

func buildBraceStructuralCFG(lang string, src []byte, startLine int) (*CFG, error) {
	tokens := tokenizeBraceLines(string(src), startLine)
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty %s snippet", lang)
	}

	// If snippet starts with a function header ending in '{', enter its body.
	idx := 0
	for idx < len(tokens) {
		t := tokens[idx]
		if t.text == "{" {
			idx++
			break
		}
		if strings.HasSuffix(t.text, "{") && !isControlKeywordLine(t.text) {
			idx++
			break
		}
		// Only skip header lines if we actually see a '{' soon (function signature).
		if isControlKeywordLine(t.text) || strings.HasSuffix(t.text, ";") {
			idx = 0
			break
		}
		idx++
	}
	if idx >= len(tokens) {
		idx = 0
	}

	nodes := parseBraceBlock(tokens, &idx)
	return compileStructNodesToCFG(lang, nodes), nil
}

type braceLine struct {
	lineNum int
	text    string
}

func tokenizeBraceLines(src string, startLine int) []braceLine {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	var out []braceLine
	inBlockComment := false
	for i, raw := range lines {
		lnNum := startLine + i
		cleaned, nextInComment := stripCStyleComments(raw, inBlockComment)
		inBlockComment = nextInComment
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" {
			continue
		}
		// Split standalone closing braces like "} else {" cleanly.
		parts := splitBraceTokens(trimmed)
		for _, p := range parts {
			if p != "" {
				out = append(out, braceLine{lineNum: lnNum, text: p})
			}
		}
	}
	return out
}

func splitBraceTokens(s string) []string {
	var parts []string
	var cur strings.Builder
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr != 0 {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if ch == inStr {
				inStr = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inStr = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == '}' {
			if t := strings.TrimSpace(cur.String()); t != "" {
				parts = append(parts, t)
				cur.Reset()
			}
			parts = append(parts, "}")
			continue
		}
		if ch == '{' {
			cur.WriteByte('{')
			if t := strings.TrimSpace(cur.String()); t != "" {
				parts = append(parts, t)
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if t := strings.TrimSpace(cur.String()); t != "" {
		parts = append(parts, t)
	}
	return parts
}

func parseBraceBlock(lines []braceLine, idx *int) []*structNode {
	var out []*structNode
	for *idx < len(lines) {
		ln := lines[*idx]
		txt := ln.text
		if txt == "}" {
			*idx++
			return out
		}
		if txt == "{" {
			*idx++
			inner := parseBraceBlock(lines, idx)
			out = append(out, inner...)
			continue
		}

		switch {
		case startsWithKeyword(txt, "if"):
			node := &structNode{kind: "if", line: ln.lineNum, text: strings.TrimSuffix(txt, "{")}
			*idx++
			if strings.HasSuffix(txt, "{") {
				node.body = parseBraceBlock(lines, idx)
			} else if *idx < len(lines) && lines[*idx].text == "{" {
				*idx++
				node.body = parseBraceBlock(lines, idx)
			} else if *idx < len(lines) {
				node.body = []*structNode{{kind: "stmt", line: lines[*idx].lineNum, text: lines[*idx].text}}
				*idx++
			}
			// Check for else / else if
			if *idx < len(lines) && startsWithKeyword(lines[*idx].text, "else") {
				elseTxt := lines[*idx].text
				*idx++
				if startsWithKeyword(strings.TrimSpace(strings.TrimPrefix(elseTxt, "else")), "if") {
					// Synthetic rewind to parse `if ...` as orelse
					rewound := braceLine{lineNum: ln.lineNum, text: strings.TrimSpace(strings.TrimPrefix(elseTxt, "else"))}
					*idx--
					lines[*idx] = rewound
					node.orelse = parseBraceOneIf(lines, idx)
				} else if strings.HasSuffix(elseTxt, "{") {
					node.orelse = parseBraceBlock(lines, idx)
				} else if *idx < len(lines) && lines[*idx].text == "{" {
					*idx++
					node.orelse = parseBraceBlock(lines, idx)
				}
			}
			out = append(out, node)

		case startsWithKeyword(txt, "for") || startsWithKeyword(txt, "while") || startsWithKeyword(txt, "loop"):
			node := &structNode{kind: "for", line: ln.lineNum, text: strings.TrimSuffix(txt, "{")}
			*idx++
			if strings.HasSuffix(txt, "{") {
				node.body = parseBraceBlock(lines, idx)
			} else if *idx < len(lines) && lines[*idx].text == "{" {
				*idx++
				node.body = parseBraceBlock(lines, idx)
			}
			out = append(out, node)

		case startsWithKeyword(txt, "try"):
			node := &structNode{kind: "try", line: ln.lineNum, text: txt}
			*idx++
			if strings.HasSuffix(txt, "{") {
				node.body = parseBraceBlock(lines, idx)
			}
			for *idx < len(lines) && (startsWithKeyword(lines[*idx].text, "catch") || startsWithKeyword(lines[*idx].text, "finally")) {
				ct := lines[*idx].text
				*idx++
				var sub []*structNode
				if strings.HasSuffix(ct, "{") {
					sub = parseBraceBlock(lines, idx)
				}
				if startsWithKeyword(ct, "finally") {
					node.finally = sub
				} else {
					node.catch = append(node.catch, sub...)
				}
			}
			out = append(out, node)

		default:
			*idx++
			out = append(out, &structNode{kind: "stmt", line: ln.lineNum, text: strings.TrimSuffix(txt, ";")})
		}
	}
	return out
}

func parseBraceOneIf(lines []braceLine, idx *int) []*structNode {
	if *idx >= len(lines) {
		return nil
	}
	ln := lines[*idx]
	node := &structNode{kind: "if", line: ln.lineNum, text: strings.TrimSuffix(ln.text, "{")}
	*idx++
	if strings.HasSuffix(ln.text, "{") {
		node.body = parseBraceBlock(lines, idx)
	}
	if *idx < len(lines) && startsWithKeyword(lines[*idx].text, "else") {
		elseTxt := lines[*idx].text
		*idx++
		if startsWithKeyword(strings.TrimSpace(strings.TrimPrefix(elseTxt, "else")), "if") {
			*idx--
			lines[*idx] = braceLine{lineNum: lines[*idx].lineNum, text: strings.TrimSpace(strings.TrimPrefix(elseTxt, "else"))}
			node.orelse = parseBraceOneIf(lines, idx)
		} else if strings.HasSuffix(elseTxt, "{") {
			node.orelse = parseBraceBlock(lines, idx)
		}
	}
	return []*structNode{node}
}

type structBuilder struct {
	cfg       *CFG
	exitID    int
	loopStack []loopCtx
}

type loopCtx struct {
	header int
	after  int
}

func (sb *structBuilder) newBlock(live bool) int {
	id := len(sb.cfg.Blocks)
	sb.cfg.Blocks = append(sb.cfg.Blocks, &Block{
		ID:   id,
		Live: live,
	})
	return id
}

func (sb *structBuilder) appendStmt(blkID int, si StmtInfo) {
	b := sb.cfg.Blocks[blkID]
	b.Stmts = append(b.Stmts, si)
	if si.Line > 0 {
		if b.StartLine == 0 || si.Line < b.StartLine {
			b.StartLine = si.Line
		}
		if si.Line > b.EndLine {
			b.EndLine = si.Line
		}
	}
}

func compileStructNodesToCFG(lang string, nodes []*structNode) *CFG {
	sb := &structBuilder{
		cfg: &CFG{
			Language: lang,
			Entry:    0,
		},
	}
	entry := sb.newBlock(true)
	sb.exitID = sb.newBlock(true)
	sb.cfg.Blocks[sb.exitID].IsExit = true
	sb.cfg.Exit = sb.exitID

	cur, open := sb.compileSeq(entry, nodes)
	if open && cur >= 0 {
		sb.cfg.Blocks[cur].Returns = true
		sb.cfg.AddEdge(cur, sb.exitID)
	}
	return sb.cfg
}

func (sb *structBuilder) compileSeq(cur int, nodes []*structNode) (int, bool) {
	open := true
	for _, n := range nodes {
		if !open {
			// Dead code after return/throw/break/continue.
			dead := sb.newBlock(false)
			sb.appendStmt(dead, extractStructuralStmtInfo(sb.cfg.Language, n.line, n.text))
			continue
		}
		switch n.kind {
		case "stmt":
			si := extractStructuralStmtInfo(sb.cfg.Language, n.line, n.text)
			sb.appendStmt(cur, si)
			if si.IsReturn {
				sb.cfg.Blocks[cur].Returns = true
				sb.cfg.AddEdge(cur, sb.exitID)
				open = false
			} else if isBreakStmt(n.text) && len(sb.loopStack) > 0 {
				top := sb.loopStack[len(sb.loopStack)-1]
				sb.cfg.AddEdge(cur, top.after)
				open = false
			} else if isContinueStmt(n.text) && len(sb.loopStack) > 0 {
				top := sb.loopStack[len(sb.loopStack)-1]
				sb.cfg.AddEdge(cur, top.header)
				open = false
			}

		case "if":
			condStmt := extractStructuralStmtInfo(sb.cfg.Language, n.line, n.text)
			condStmt.Kind = "cond"
			sb.appendStmt(cur, condStmt)

			thenBlk := sb.newBlock(true)
			sb.cfg.AddEdge(cur, thenBlk)
			thenEnd, thenOpen := sb.compileSeq(thenBlk, n.body)

			joinBlk := sb.newBlock(true)
			if thenOpen {
				sb.cfg.AddEdge(thenEnd, joinBlk)
			}

			if len(n.orelse) > 0 {
				elseBlk := sb.newBlock(true)
				sb.cfg.AddEdge(cur, elseBlk)
				elseEnd, elseOpen := sb.compileSeq(elseBlk, n.orelse)
				if elseOpen {
					sb.cfg.AddEdge(elseEnd, joinBlk)
				}
				if !thenOpen && !elseOpen {
					sb.cfg.Blocks[joinBlk].Live = false
					open = false
				}
			} else {
				sb.cfg.AddEdge(cur, joinBlk)
			}
			cur = joinBlk

		case "for":
			hdrBlk := sb.newBlock(true)
			sb.cfg.AddEdge(cur, hdrBlk)
			condStmt := extractStructuralStmtInfo(sb.cfg.Language, n.line, n.text)
			condStmt.Kind = "loop_cond"
			sb.appendStmt(hdrBlk, condStmt)

			bodyBlk := sb.newBlock(true)
			afterBlk := sb.newBlock(true)
			sb.cfg.AddEdge(hdrBlk, bodyBlk)
			sb.cfg.AddEdge(hdrBlk, afterBlk)

			sb.loopStack = append(sb.loopStack, loopCtx{header: hdrBlk, after: afterBlk})
			bodyEnd, bodyOpen := sb.compileSeq(bodyBlk, n.body)
			sb.loopStack = sb.loopStack[:len(sb.loopStack)-1]

			if bodyOpen {
				sb.cfg.AddEdge(bodyEnd, hdrBlk)
			}
			cur = afterBlk

		case "try":
			tryBlk := sb.newBlock(true)
			sb.cfg.AddEdge(cur, tryBlk)
			tryEnd, tryOpen := sb.compileSeq(tryBlk, n.body)

			afterBlk := sb.newBlock(true)
			if tryOpen {
				sb.cfg.AddEdge(tryEnd, afterBlk)
			}
			if len(n.catch) > 0 {
				catchBlk := sb.newBlock(true)
				sb.cfg.AddEdge(tryBlk, catchBlk)
				catchEnd, catchOpen := sb.compileSeq(catchBlk, n.catch)
				if catchOpen {
					sb.cfg.AddEdge(catchEnd, afterBlk)
				}
				if !tryOpen && !catchOpen {
					sb.cfg.Blocks[afterBlk].Live = false
					open = false
				}
			} else if !tryOpen {
				sb.cfg.Blocks[afterBlk].Live = false
				open = false
			}
			if len(n.finally) > 0 {
				sb.cfg.Blocks[afterBlk].Live = true
				finEnd, finOpen := sb.compileSeq(afterBlk, n.finally)
				cur = finEnd
				open = finOpen
			} else {
				cur = afterBlk
			}
		}
	}
	return cur, open
}

var (
	reIdent = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	reCall  = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*|::[A-Za-z_][A-Za-z0-9_]*)*)\s*\(`)
)

func extractStructuralStmtInfo(lang string, line int, text string) StmtInfo {
	si := StmtInfo{
		Line: line,
		Text: text,
		Kind: "stmt",
	}
	trimmed := strings.TrimSpace(text)

	if isReturnOrThrow(trimmed) {
		si.Kind = "return"
		si.IsReturn = true
	}
	if strings.HasPrefix(trimmed, "defer ") {
		si.HasDefer = true
		si.Kind = "defer"
	}

	// Extract calls.
	callSeen := map[string]bool{}
	for _, m := range reCall.FindAllStringSubmatch(trimmed, -1) {
		if len(m) > 1 {
			c := m[1]
			if !isStructuralKeyword(c) && !callSeen[c] {
				callSeen[c] = true
				si.Calls = append(si.Calls, c)
				low := strings.ToLower(c)
				if strings.HasSuffix(low, ".lock") || strings.HasSuffix(low, ".rlock") || strings.Contains(low, "mutex_lock") || c == "lock" {
					si.IsLockAcq = true
				}
				if strings.HasSuffix(low, ".unlock") || strings.HasSuffix(low, ".runlock") || strings.Contains(low, "mutex_unlock") || c == "unlock" {
					si.IsLockRel = true
				}
			}
		}
	}

	// Split assignment `lhs = rhs` (excluding `==`, `!=`, `<=`, `>=`, `=>`).
	lhs, rhs, hasAssign := splitAssignment(trimmed)
	if hasAssign {
		if si.Kind == "stmt" {
			si.Kind = "assign"
		}
		lhsClean := stripDeclQualifiers(lhs)
		defName := extractLastIdent(lhsClean)
		if defName != "" && !isStructuralKeyword(defName) {
			si.Defs = append(si.Defs, defName)
		}
		si.Uses = extractIdentsExcluding(rhs, callSeen)
	} else {
		// For-loop header `for x in items` or `for (let x of items)`
		if strings.HasPrefix(trimmed, "for ") && strings.Contains(trimmed, " in ") {
			parts := strings.SplitN(strings.TrimPrefix(trimmed, "for "), " in ", 2)
			for _, id := range reIdent.FindAllString(parts[0], -1) {
				if !isStructuralKeyword(id) {
					si.Defs = append(si.Defs, id)
				}
			}
			si.Uses = extractIdentsExcluding(parts[1], callSeen)
		} else {
			si.Uses = extractIdentsExcluding(trimmed, callSeen)
		}
	}
	_ = lang
	return si
}

func splitAssignment(s string) (string, string, bool) {
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == inStr {
				inStr = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inStr = ch
			continue
		}
		if ch == '=' {
			if i > 0 && (s[i-1] == '=' || s[i-1] == '!' || s[i-1] == '<' || s[i-1] == '>') {
				continue
			}
			if i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>') {
				i++
				continue
			}
			lhs := strings.TrimSpace(s[:i])
			if strings.HasSuffix(lhs, ":") || strings.HasSuffix(lhs, "+") || strings.HasSuffix(lhs, "-") || strings.HasSuffix(lhs, "*") || strings.HasSuffix(lhs, "/") {
				lhs = strings.TrimSpace(lhs[:len(lhs)-1])
			}
			return lhs, strings.TrimSpace(s[i+1:]), true
		}
	}
	return "", "", false
}

func stripDeclQualifiers(s string) string {
	for _, kw := range []string{"let mut ", "const ", "let ", "var ", "mut ", "auto ", "int ", "int64_t ", "uint64_t ", "size_t ", "String ", "boolean ", "bool ", "final "} {
		s = strings.TrimPrefix(s, kw)
	}
	return strings.TrimSpace(s)
}

func extractLastIdent(s string) string {
	matches := reIdent.FindAllString(s, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func extractIdentsExcluding(s string, calls map[string]bool) []string {
	// Strip string literals first so words inside strings aren't treated as variable uses.
	cleaned := stripStringLiterals(s)
	seen := map[string]bool{}
	var out []string
	for _, id := range reIdent.FindAllString(cleaned, -1) {
		if isStructuralKeyword(id) || calls[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func stripStringLiterals(s string) string {
	var sb strings.Builder
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == inStr {
				inStr = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inStr = ch
			sb.WriteByte(' ')
			continue
		}
		sb.WriteByte(ch)
	}
	return sb.String()
}

func isReturnOrThrow(s string) bool {
	return s == "return" || strings.HasPrefix(s, "return ") ||
		strings.HasPrefix(s, "throw ") || s == "raise" || strings.HasPrefix(s, "raise ")
}

func isBreakStmt(s string) bool {
	return s == "break" || strings.HasPrefix(s, "break ") || s == "break;"
}

func isContinueStmt(s string) bool {
	return s == "continue" || strings.HasPrefix(s, "continue ") || s == "continue;"
}

func isStructuralKeyword(w string) bool {
	switch w {
	case "if", "else", "elif", "for", "while", "loop", "do", "switch", "match", "case", "default",
		"return", "throw", "raise", "try", "catch", "except", "finally", "with", "as", "in", "of",
		"let", "const", "var", "mut", "fn", "func", "function", "def", "async", "await", "defer",
		"true", "false", "null", "nil", "None", "True", "False", "undefined", "self", "this",
		"and", "or", "not", "new", "return;", "break", "continue", "int", "str", "string", "bool", "void":
		return true
	}
	return false
}

func isControlKeywordLine(s string) bool {
	return startsWithKeyword(s, "if") || startsWithKeyword(s, "for") ||
		startsWithKeyword(s, "while") || startsWithKeyword(s, "loop") ||
		startsWithKeyword(s, "try") || startsWithKeyword(s, "switch") ||
		startsWithKeyword(s, "else")
}

func startsWithKeyword(s, kw string) bool {
	if !strings.HasPrefix(s, kw) {
		return false
	}
	if len(s) == len(kw) {
		return true
	}
	next := rune(s[len(kw)])
	return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_'
}

func countLeadingIndent(s string) int {
	n := 0
	for _, r := range s {
		switch r {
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

func stripLineComment(line, prefix string) string {
	inStr := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inStr != 0 {
			if ch == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if ch == inStr {
				inStr = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inStr = ch
			continue
		}
		if strings.HasPrefix(line[i:], prefix) {
			return line[:i]
		}
	}
	return line
}

func stripCStyleComments(line string, inBlock bool) (string, bool) {
	var sb strings.Builder
	inStr := byte(0)
	for i := 0; i < len(line); i++ {
		if inBlock {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		ch := line[i]
		if inStr != 0 {
			sb.WriteByte(ch)
			if ch == '\\' && i+1 < len(line) {
				i++
				sb.WriteByte(line[i])
				continue
			}
			if ch == inStr {
				inStr = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inStr = ch
			sb.WriteByte(ch)
			continue
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '/' {
			break
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		sb.WriteByte(ch)
	}
	return sb.String(), inBlock
}
