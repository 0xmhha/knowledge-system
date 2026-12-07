// Package treesitter provides common structural utilities for CKS v2 language
// frontends, including line-anchoring and salience-guided AST body elision.
package treesitter

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"unicode"
	"unsafe"

	sitter "github.com/tree-sitter/go-tree-sitter"
	jsbind "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	tsbind "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

const minUnelidedLines = 8

// ElideOptions controls which statements are preserved when compressing a
// neighbor symbol body for a Single-Turn Senior Engineer Card.
type ElideOptions struct {
	MaxLines        int
	SalientLines    map[int]bool // 1-based original file line numbers (callers, findings, etc.)
	PreserveLocks   bool
	PreserveWrites  bool
	PreserveErrors  bool
	PreserveReturns bool
}

// DefaultElideOptions returns sensible defaults for neighbor body elision.
func DefaultElideOptions() ElideOptions {
	return ElideOptions{
		MaxLines:        12,
		PreserveLocks:   true,
		PreserveWrites:  true,
		PreserveErrors:  true,
		PreserveReturns: true,
	}
}

// ElideResult describes the elided output and exact line accounting.
type ElideResult struct {
	Text          string
	OriginalLines int
	KeptLines     int
	ElidedLines   int
	WasElided     bool
}

// AnchorLines formats every line of src verbatim with its 1-based `<line>| `
// prefix starting at startLine, preventing line-number hallucination.
func AnchorLines(src string, startLine int) string {
	lines := splitSourceLines(src)
	if len(lines) == 0 {
		return ""
	}
	if startLine <= 0 {
		startLine = 1
	}
	return formatAnchoredSlice(lines, startLine)
}

// ElideBody performs salience-guided AST/structural body elision on src for the
// given language while preserving exact original line numbers on all kept lines.
func ElideBody(lang string, src string, startLine int, opts ElideOptions) ElideResult {
	lines := splitSourceLines(src)
	n := len(lines)
	if n == 0 {
		return ElideResult{}
	}
	if startLine <= 0 {
		startLine = 1
	}

	if n <= minUnelidedLines || (opts.MaxLines > 0 && n <= opts.MaxLines) {
		return ElideResult{
			Text:          formatAnchoredSlice(lines, startLine),
			OriginalLines: n,
			KeptLines:     n,
			ElidedLines:   0,
			WasElided:     false,
		}
	}

	normLang := normalizeLang(lang)
	keep := make([]bool, n)

	// Always preserve explicit SalientLines (1-based file line numbers).
	for i := range n {
		if opts.SalientLines[startLine+i] {
			keep[i] = true
		}
	}

	switch normLang {
	case "go":
		if !markGoSalient(src, lines, startLine, opts, keep) {
			markStructuralSalient("go", lines, opts, keep)
		}
	case "ts", "tsx", "js", "jsx":
		if !markTreeSitterTSSalient(normLang, src, lines, opts, keep) {
			markStructuralSalient(normLang, lines, opts, keep)
		}
	default:
		markStructuralSalient(normLang, lines, opts, keep)
	}

	commentPrefix := "// ... "
	if normLang == "py" {
		commentPrefix = "# ... "
	}

	return buildElideResult(lines, startLine, keep, commentPrefix)
}

func splitSourceLines(src string) []string {
	if src == "" {
		return nil
	}
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return nil
	}
	return strings.Split(norm, "\n")
}

func formatAnchoredSlice(lines []string, startLine int) string {
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d| %s", startLine+i, l)
	}
	return b.String()
}

func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "go", "golang":
		return "go"
	case "ts", "typescript":
		return "ts"
	case "tsx":
		return "tsx"
	case "js", "javascript", "mjs", "cjs":
		return "js"
	case "jsx":
		return "jsx"
	case "py", "python":
		return "py"
	case "rs", "rust":
		return "rs"
	case "c":
		return "c"
	case "cpp", "c++", "cc", "cxx", "hpp":
		return "cpp"
	case "java":
		return "java"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

func buildElideResult(lines []string, startLine int, keep []bool, commentPrefix string) ElideResult {
	n := len(lines)
	// Do not collapse a 1-line gap since replacing 1 line with a 1-line elision
	// marker saves zero lines and obscures context.
	effectiveKeep := make([]bool, n)
	copy(effectiveKeep, keep)
	for i := 0; i < n; {
		if effectiveKeep[i] {
			i++
			continue
		}
		j := i
		for j < n && !effectiveKeep[j] {
			j++
		}
		if j-i < 2 {
			for k := i; k < j; k++ {
				effectiveKeep[k] = true
			}
		}
		i = j
	}

	var b strings.Builder
	keptCount := 0
	elidedCount := 0
	wroteAny := false

	for i := 0; i < n; {
		if effectiveKeep[i] {
			if wroteAny {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%d| %s", startLine+i, lines[i])
			wroteAny = true
			keptCount++
			i++
			continue
		}
		j := i
		for j < n && !effectiveKeep[j] {
			j++
		}
		span := j - i
		elidedCount += span
		if wroteAny {
			b.WriteByte('\n')
		}
		indent := leadingWhitespace(lines[i])
		if indent == "" {
			indent = "    "
		}
		fmt.Fprintf(&b, "%s%s%d lines elided", indent, commentPrefix, span)
		wroteAny = true
		i = j
	}

	return ElideResult{
		Text:          b.String(),
		OriginalLines: n,
		KeptLines:     keptCount,
		ElidedLines:   elidedCount,
		WasElided:     elidedCount > 0,
	}
}

func leadingWhitespace(s string) string {
	for i, r := range s {
		if r != ' ' && r != '\t' {
			return s[:i]
		}
	}
	return s
}

func markRange(keep []bool, startIdx, endIdx int) {
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx >= len(keep) {
		endIdx = len(keep) - 1
	}
	for i := startIdx; i <= endIdx; i++ {
		keep[i] = true
	}
}

func hasAnyKeptInside(keep []bool, startIdx, endIdx int) bool {
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx >= len(keep) {
		endIdx = len(keep) - 1
	}
	for i := startIdx; i <= endIdx; i++ {
		if keep[i] {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Go AST Elider (go/parser + go/ast)
// ---------------------------------------------------------------------------

func markGoSalient(src string, lines []string, startLine int, opts ElideOptions, keep []bool) bool {
	trimmed := strings.TrimLeft(src, " \t\r\n")
	wrapped := src
	lineBias := 0
	if !strings.HasPrefix(trimmed, "package ") {
		wrapped = "package p\n" + src
		lineBias = 1
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", wrapped, parser.ParseComments)
	if file == nil || (err != nil && len(file.Decls) == 0) {
		return false
	}

	toIdx := func(p token.Pos) int {
		if !p.IsValid() {
			return -1
		}
		idx := fset.Position(p).Line - 1 - lineBias
		if idx < 0 {
			return 0
		}
		if idx >= len(lines) {
			return len(lines) - 1
		}
		return idx
	}

	type goContainer struct {
		headerStart int
		headerEnd   int
		bodyStart   int
		bodyEnd     int
		closeIdx    int
	}
	var containers []goContainer

	// Mark top-level signatures and closing braces.
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sigStart := toIdx(d.Type.Pos())
			if d.Recv != nil {
				// FuncDecl.Pos() starts at `func`
				sigStart = toIdx(d.Pos())
			}
			if d.Body != nil {
				lbrace := toIdx(d.Body.Lbrace)
				rbrace := toIdx(d.Body.Rbrace)
				markRange(keep, sigStart, lbrace)
				if rbrace >= 0 {
					keep[rbrace] = true
				}
			} else {
				markRange(keep, toIdx(d.Pos()), toIdx(d.End()))
			}
		case *ast.GenDecl:
			start := toIdx(d.Pos())
			end := toIdx(d.End())
			keep[start] = true
			keep[end] = true
		}
	}
	if len(lines) > 0 && !keep[0] {
		keep[0] = true
	}

	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		switch x := n.(type) {
		case *ast.IfStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{
					headerStart: hStart,
					headerEnd:   hEnd,
					bodyStart:   hEnd + 1,
					bodyEnd:     rbrace - 1,
					closeIdx:    rbrace,
				})
				if opts.PreserveErrors && (isGoErrorCond(x.Cond) || goBlockReturnsErrorOrPanic(x.Body)) {
					markRange(keep, hStart, hEnd)
					if rbrace >= 0 {
						keep[rbrace] = true
					}
					for _, st := range x.Body.List {
						if _, ok := st.(*ast.ReturnStmt); ok {
							markRange(keep, toIdx(st.Pos()), toIdx(st.End()))
						} else if isGoPanicCall(st) {
							markRange(keep, toIdx(st.Pos()), toIdx(st.End()))
						}
					}
				}
			}
		case *ast.ForStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
			}
		case *ast.RangeStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
			}
		case *ast.SwitchStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
			}
		case *ast.TypeSwitchStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
			}
		case *ast.SelectStmt:
			if x.Body != nil {
				hStart := toIdx(x.Pos())
				hEnd := toIdx(x.Body.Lbrace)
				rbrace := toIdx(x.Body.Rbrace)
				containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
				if opts.PreserveLocks {
					markRange(keep, hStart, hEnd)
					if rbrace >= 0 {
						keep[rbrace] = true
					}
				}
			}
		case *ast.CaseClause:
			hStart := toIdx(x.Pos())
			hEnd := toIdx(x.Colon)
			end := toIdx(x.End())
			containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, end, -1})
		case *ast.CommClause:
			hStart := toIdx(x.Pos())
			hEnd := toIdx(x.Colon)
			end := toIdx(x.End())
			containers = append(containers, goContainer{hStart, hEnd, hEnd + 1, end, -1})
			if opts.PreserveLocks {
				markRange(keep, hStart, hEnd)
			}
		case *ast.DeferStmt:
			if opts.PreserveLocks {
				if fl, ok := x.Call.Fun.(*ast.FuncLit); ok && fl.Body != nil {
					markRange(keep, toIdx(x.Pos()), toIdx(fl.Body.Lbrace))
					keep[toIdx(fl.Body.Rbrace)] = true
				} else {
					markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
				}
			}
		case *ast.GoStmt:
			if opts.PreserveLocks {
				if fl, ok := x.Call.Fun.(*ast.FuncLit); ok && fl.Body != nil {
					markRange(keep, toIdx(x.Pos()), toIdx(fl.Body.Lbrace))
					keep[toIdx(fl.Body.Rbrace)] = true
				} else {
					markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
				}
			}
		case *ast.SendStmt:
			if opts.PreserveLocks {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		case *ast.UnaryExpr:
			if opts.PreserveLocks && x.Op == token.ARROW {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		case *ast.ReturnStmt:
			if opts.PreserveReturns {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		case *ast.AssignStmt:
			if opts.PreserveWrites && goAssignHasWrite(x) {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
			if opts.PreserveLocks && goNodeContainsChannelRecv(x) {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		case *ast.IncDecStmt:
			if opts.PreserveWrites && goExprIsFieldOrDeref(x.X) {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		case *ast.CallExpr:
			name := goCalleeName(x.Fun)
			if opts.PreserveLocks && isLockOrSyncName(name) {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			} else if opts.PreserveErrors && (name == "panic" || name == "recover") {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			} else if opts.PreserveWrites && isSelectorMutatorCall(x.Fun, name) {
				markRange(keep, toIdx(x.Pos()), toIdx(x.End()))
			}
		}
		return true
	})

	// Propagate kept lines upward to enclosing control-flow headers and closing braces.
	// Iterate bottom-up (innermost containers first or until fixed point).
	for changed := true; changed; {
		changed = false
		for _, c := range containers {
			if c.bodyStart > c.bodyEnd {
				continue
			}
			if hasAnyKeptInside(keep, c.bodyStart, c.bodyEnd) {
				for idx := c.headerStart; idx <= c.headerEnd && idx < len(keep); idx++ {
					if idx >= 0 && !keep[idx] {
						keep[idx] = true
						changed = true
					}
				}
				if c.closeIdx >= 0 && c.closeIdx < len(keep) && !keep[c.closeIdx] {
					keep[c.closeIdx] = true
					changed = true
				}
			}
		}
	}

	_ = startLine
	return true
}

func isGoErrorCond(cond ast.Expr) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			low := strings.ToLower(id.Name)
			if low == "err" || strings.HasSuffix(low, "err") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func goBlockReturnsErrorOrPanic(b *ast.BlockStmt) bool {
	if b == nil {
		return false
	}
	for _, st := range b.List {
		if ret, ok := st.(*ast.ReturnStmt); ok {
			for _, r := range ret.Results {
				if isGoErrorCond(r) {
					return true
				}
				if call, ok := r.(*ast.CallExpr); ok {
					name := goCalleeName(call.Fun)
					if strings.Contains(strings.ToLower(name), "err") {
						return true
					}
				}
			}
		}
		if isGoPanicCall(st) {
			return true
		}
	}
	return false
}

func isGoPanicCall(st ast.Stmt) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := es.X.(*ast.CallExpr)
	return ok && goCalleeName(call.Fun) == "panic"
}

func goAssignHasWrite(a *ast.AssignStmt) bool {
	for _, lhs := range a.Lhs {
		if goExprIsFieldOrDeref(lhs) {
			return true
		}
	}
	return false
}

func goExprIsFieldOrDeref(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr, *ast.StarExpr:
		return true
	case *ast.IndexExpr:
		return goExprIsFieldOrDeref(x.X)
	case *ast.IndexListExpr:
		return goExprIsFieldOrDeref(x.X)
	case *ast.ParenExpr:
		return goExprIsFieldOrDeref(x.X)
	}
	return false
}

func goNodeContainsChannelRecv(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(sub ast.Node) bool {
		if u, ok := sub.(*ast.UnaryExpr); ok && u.Op == token.ARROW {
			found = true
			return false
		}
		return true
	})
	return found
}

func goCalleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func isSelectorMutatorCall(fun ast.Expr, name string) bool {
	if _, ok := fun.(*ast.SelectorExpr); !ok {
		return false
	}
	return isMutatorMethodName(name)
}

func isLockOrSyncName(name string) bool {
	switch name {
	case "Lock", "Unlock", "RLock", "RUnlock", "TryLock", "TryRLock",
		"Wait", "Signal", "Broadcast", "Add", "Done", "Acquire", "Release",
		"Do", "close", "lock", "unlock", "acquire", "release", "tryLock":
		return true
	}
	return false
}

func isMutatorMethodName(name string) bool {
	switch strings.ToLower(name) {
	case "store", "set", "put", "delete", "append", "update", "insert",
		"remove", "push", "pop", "send", "write", "close", "emit",
		"clear", "reset", "updatetipcache", "enqueue":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// TypeScript / JavaScript Tree-Sitter CST Elider
// ---------------------------------------------------------------------------

func markTreeSitterTSSalient(normLang, src string, lines []string, opts ElideOptions, keep []bool) bool {
	parser := sitter.NewParser()
	defer parser.Close()

	var tsLang *sitter.Language
	switch normLang {
	case "tsx":
		tsLang = sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTSX()))
	case "js":
		tsLang = sitter.NewLanguage(unsafe.Pointer(jsbind.Language()))
	case "jsx":
		tsLang = sitter.NewLanguage(unsafe.Pointer(jsbind.Language()))
	default:
		tsLang = sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTypescript()))
	}
	if err := parser.SetLanguage(tsLang); err != nil {
		return false
	}

	parseBytes := []byte(src)
	lineBias := 0
	tree := parser.Parse(parseBytes, nil)
	if tree == nil {
		return false
	}
	if tree.RootNode().HasError() {
		wrapped := "class _Wrap {\n" + src + "\n}"
		if wTree := parser.Parse([]byte(wrapped), nil); wTree != nil {
			if !wTree.RootNode().HasError() {
				tree.Close()
				tree = wTree
				parseBytes = []byte(wrapped)
				lineBias = 1
			} else {
				wTree.Close()
			}
		}
	}
	defer tree.Close()

	type tsContainer struct {
		headerStart int
		headerEnd   int
		bodyStart   int
		bodyEnd     int
		closeIdx    int
	}
	var containers []tsContainer

	toRow := func(row uint) int {
		idx := int(row) - lineBias
		if idx < 0 {
			return 0
		}
		if idx >= len(lines) {
			return len(lines) - 1
		}
		return idx
	}

	nodeText := func(n *sitter.Node) string {
		a, b := n.StartByte(), n.EndByte()
		if int(b) > len(parseBytes) || a > b {
			return ""
		}
		return string(parseBytes[a:b])
	}

	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		if n == nil {
			return
		}
		kind := n.Kind()
		switch kind {
		case "function_declaration", "method_definition", "generator_function_declaration",
			"class_declaration", "interface_declaration":
			if lineBias == 1 && kind == "class_declaration" && n.StartPosition().Row == 0 {
				// Skip synthetic wrapper class itself; recurse into its body.
				break
			}
			body := n.ChildByFieldName("body")
			if body != nil {
				hStart := toRow(n.StartPosition().Row)
				hEnd := toRow(body.StartPosition().Row)
				rbrace := toRow(body.EndPosition().Row)
				markRange(keep, hStart, hEnd)
				keep[rbrace] = true
			} else {
				markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
			}

		case "arrow_function", "function_expression":
			body := n.ChildByFieldName("body")
			if body != nil && body.Kind() == "statement_block" {
				hStart := toRow(n.StartPosition().Row)
				if p := n.Parent(); p != nil && (p.Kind() == "variable_declarator" || p.Kind() == "lexical_declaration") {
					hStart = toRow(p.StartPosition().Row)
					if gp := p.Parent(); gp != nil && gp.Kind() == "lexical_declaration" {
						hStart = toRow(gp.StartPosition().Row)
					}
				}
				hEnd := toRow(body.StartPosition().Row)
				rbrace := toRow(body.EndPosition().Row)
				markRange(keep, hStart, hEnd)
				keep[rbrace] = true
			}

		case "if_statement":
			conseq := n.ChildByFieldName("consequence")
			if conseq != nil {
				hStart := toRow(n.StartPosition().Row)
				hEnd := toRow(conseq.StartPosition().Row)
				rbrace := toRow(conseq.EndPosition().Row)
				containers = append(containers, tsContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
				if opts.PreserveErrors {
					cond := n.ChildByFieldName("condition")
					if cond != nil && containsErrorIdent(nodeText(cond)) {
						markRange(keep, hStart, hEnd)
						keep[rbrace] = true
					}
				}
			}

		case "else_clause":
			hStart := toRow(n.StartPosition().Row)
			rbrace := toRow(n.EndPosition().Row)
			containers = append(containers, tsContainer{hStart, hStart, hStart + 1, rbrace - 1, rbrace})

		case "for_statement", "for_in_statement", "while_statement", "do_statement", "switch_statement":
			body := n.ChildByFieldName("body")
			if body != nil {
				hStart := toRow(n.StartPosition().Row)
				hEnd := toRow(body.StartPosition().Row)
				rbrace := toRow(body.EndPosition().Row)
				containers = append(containers, tsContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
			}

		case "try_statement":
			body := n.ChildByFieldName("body")
			if body != nil {
				hStart := toRow(n.StartPosition().Row)
				hEnd := toRow(body.StartPosition().Row)
				rbrace := toRow(body.EndPosition().Row)
				containers = append(containers, tsContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
				if opts.PreserveErrors {
					markRange(keep, hStart, hEnd)
					keep[rbrace] = true
				}
			}

		case "catch_clause", "finally_clause":
			body := n.ChildByFieldName("body")
			if body != nil {
				hStart := toRow(n.StartPosition().Row)
				hEnd := toRow(body.StartPosition().Row)
				rbrace := toRow(body.EndPosition().Row)
				containers = append(containers, tsContainer{hStart, hEnd, hEnd + 1, rbrace - 1, rbrace})
				if opts.PreserveErrors {
					markRange(keep, hStart, hEnd)
					keep[rbrace] = true
				}
			}

		case "await_expression":
			if opts.PreserveLocks {
				stmt := enclosingTSStatement(n)
				markRange(keep, toRow(stmt.StartPosition().Row), toRow(stmt.EndPosition().Row))
			}

		case "throw_statement":
			if opts.PreserveErrors {
				markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
			}

		case "return_statement":
			if opts.PreserveReturns {
				markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
			}

		case "assignment_expression", "augmented_assignment_expression":
			if opts.PreserveWrites {
				lhs := n.ChildByFieldName("left")
				if lhs != nil && (lhs.Kind() == "member_expression" || lhs.Kind() == "subscript_expression") {
					markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
				}
			}

		case "update_expression":
			if opts.PreserveWrites {
				arg := n.ChildByFieldName("argument")
				if arg != nil && (arg.Kind() == "member_expression" || arg.Kind() == "subscript_expression") {
					markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
				}
			}

		case "call_expression":
			fn := n.ChildByFieldName("function")
			if fn != nil {
				txt := nodeText(fn)
				last := txt
				if dot := strings.LastIndexByte(txt, '.'); dot >= 0 {
					last = txt[dot+1:]
				}
				if opts.PreserveLocks && (isLockOrSyncName(last) || txt == "Promise.all" || txt == "Promise.race") {
					markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
				} else if opts.PreserveWrites && strings.ContainsRune(txt, '.') && isMutatorMethodName(last) {
					markRange(keep, toRow(n.StartPosition().Row), toRow(n.EndPosition().Row))
				}
			}
		}

		for i := uint(0); i < n.NamedChildCount(); i++ {
			walk(n.NamedChild(i))
		}
	}

	walk(tree.RootNode())
	if len(lines) > 0 && !keep[0] {
		keep[0] = true
	}

	for changed := true; changed; {
		changed = false
		for _, c := range containers {
			if c.bodyStart > c.bodyEnd {
				continue
			}
			if hasAnyKeptInside(keep, c.bodyStart, c.bodyEnd) {
				for idx := c.headerStart; idx <= c.headerEnd && idx < len(keep); idx++ {
					if idx >= 0 && !keep[idx] {
						keep[idx] = true
						changed = true
					}
				}
				if c.closeIdx >= 0 && c.closeIdx < len(keep) && !keep[c.closeIdx] {
					keep[c.closeIdx] = true
					changed = true
				}
			}
		}
	}

	return true
}

func enclosingTSStatement(n *sitter.Node) *sitter.Node {
	for cur := n; cur != nil; cur = cur.Parent() {
		switch cur.Kind() {
		case "expression_statement", "lexical_declaration", "variable_declaration", "return_statement":
			return cur
		}
	}
	return n
}

func containsErrorIdent(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "err")
}

// ---------------------------------------------------------------------------
// Language-Aware Structural Elider (Python, Rust, C, C++, Java, and fallback)
// ---------------------------------------------------------------------------

type structBlock struct {
	headerStart int
	headerEnd   int
	closeIdx    int
}

func markStructuralSalient(lang string, lines []string, opts ElideOptions, keep []bool) {
	n := len(lines)
	if n == 0 {
		return
	}

	if lang == "py" {
		markPythonSalient(lines, opts, keep)
		return
	}

	// Brace-delimited languages: rs, c, cpp, java, etc.
	var blocks []structBlock
	type stackFrame struct {
		headerStart int
		headerEnd   int
	}
	var stack []stackFrame

	sigDone := false
	inBlockComment := false

	for i, raw := range lines {
		clean, nextBlockComment := stripBraceLangStringsAndComments(raw, inBlockComment)
		inBlockComment = nextBlockComment

		trimmed := strings.TrimSpace(raw)
		if !sigDone {
			keep[i] = true
			if strings.ContainsRune(clean, '{') {
				sigDone = true
			}
		}

		// Track brace blocks for enclosing control-flow propagation and outer closing brace.
		opens := strings.Count(clean, "{")
		closes := strings.Count(clean, "}")

		if opens > 0 {
			for range opens {
				stack = append(stack, stackFrame{headerStart: i, headerEnd: i})
			}
		}
		if closes > 0 {
			for range closes {
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if len(stack) == 0 {
						// Outer function/class closing brace always kept.
						keep[i] = true
					} else {
						blocks = append(blocks, structBlock{
							headerStart: top.headerStart,
							headerEnd:   top.headerEnd,
							closeIdx:    i,
						})
					}
				}
			}
		}

		if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
			continue
		}

		if isStructuralLineSalient(lang, trimmed, clean, opts) {
			keep[i] = true
		}
	}

	// Rust implicit tail expression right before outer closing `}`
	if lang == "rs" && opts.PreserveReturns && n >= 2 {
		for idx := n - 2; idx > 0; idx-- {
			t := strings.TrimSpace(lines[idx])
			if t == "" || strings.HasPrefix(t, "//") {
				continue
			}
			if !strings.HasSuffix(t, ";") && !strings.HasSuffix(t, "{") && !strings.HasSuffix(t, "}") {
				keep[idx] = true
			}
			break
		}
	}

	for changed := true; changed; {
		changed = false
		for _, b := range blocks {
			if b.headerEnd+1 > b.closeIdx-1 {
				continue
			}
			if hasAnyKeptInside(keep, b.headerEnd+1, b.closeIdx-1) {
				for idx := b.headerStart; idx <= b.headerEnd; idx++ {
					if !keep[idx] {
						keep[idx] = true
						changed = true
					}
				}
				if !keep[b.closeIdx] {
					keep[b.closeIdx] = true
					changed = true
				}
			}
		}
	}
}

func markPythonSalient(lines []string, opts ElideOptions, keep []bool) {
	n := len(lines)
	keep[0] = true
	// Keep multi-line def/class signature up to line ending with ":"
	for i := 0; i < n; i++ {
		keep[i] = true
		t := stripPythonComment(lines[i])
		if strings.HasSuffix(strings.TrimSpace(t), ":") {
			break
		}
	}

	// Build indentation block spans for control-flow propagation.
	type pyBlock struct {
		header int
		indent int
		end    int
	}
	var stack []pyBlock
	var blocks []pyBlock

	for i, raw := range lines {
		t := strings.TrimSpace(stripPythonComment(raw))
		if t == "" {
			continue
		}
		indent := indentWidth(raw)
		for len(stack) > 0 && indent <= stack[len(stack)-1].indent {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			b.end = i - 1
			blocks = append(blocks, b)
		}
		if strings.HasSuffix(t, ":") {
			stack = append(stack, pyBlock{header: i, indent: indent})
		}

		if isPythonLineSalient(t, opts) {
			keep[i] = true
		}
	}
	for len(stack) > 0 {
		b := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		b.end = n - 1
		blocks = append(blocks, b)
	}

	for changed := true; changed; {
		changed = false
		for _, b := range blocks {
			if b.header+1 > b.end {
				continue
			}
			if hasAnyKeptInside(keep, b.header+1, b.end) && !keep[b.header] {
				keep[b.header] = true
				changed = true
			}
		}
	}
}

func isPythonLineSalient(t string, opts ElideOptions) bool {
	if opts.PreserveReturns && (hasWordPrefix(t, "return") || hasWordPrefix(t, "yield")) {
		return true
	}
	if opts.PreserveErrors && (hasWordPrefix(t, "raise") || hasWordPrefix(t, "try") ||
		hasWordPrefix(t, "except") || hasWordPrefix(t, "finally")) {
		return true
	}
	if opts.PreserveLocks {
		for _, tok := range []string{"await ", "async with ", "with ", ".acquire(", ".release(", "Lock(", "RLock(", "Semaphore("} {
			if strings.Contains(t, tok) {
				return true
			}
		}
	}
	if opts.PreserveWrites {
		if hasAssignmentToMemberOrSubscript(t) || containsMutatorCall(t) {
			return true
		}
	}
	return false
}

func isStructuralLineSalient(lang, trimmed, clean string, opts ElideOptions) bool {
	if opts.PreserveReturns {
		if hasWordPrefix(trimmed, "return") {
			return true
		}
	}
	if opts.PreserveErrors {
		switch lang {
		case "rs":
			if strings.Contains(clean, "?;") || strings.Contains(clean, "Err(") ||
				strings.Contains(clean, "panic!(") || strings.Contains(clean, ".unwrap(") ||
				strings.Contains(clean, ".expect(") {
				return true
			}
		case "c", "cpp":
			if hasWordPrefix(trimmed, "goto") || hasWordPrefix(trimmed, "throw") ||
				hasWordPrefix(trimmed, "try") || hasWordPrefix(trimmed, "catch") ||
				strings.Contains(clean, "errno") || isCErrorCheck(clean) {
				return true
			}
		case "java":
			if hasWordPrefix(trimmed, "throw") || hasWordPrefix(trimmed, "try") ||
				hasWordPrefix(trimmed, "catch") || hasWordPrefix(trimmed, "finally") {
				return true
			}
		default:
			if hasWordPrefix(trimmed, "throw") || hasWordPrefix(trimmed, "try") || hasWordPrefix(trimmed, "catch") {
				return true
			}
		}
	}
	if opts.PreserveLocks {
		for _, tok := range []string{
			".lock(", ".unlock(", ".try_lock(", ".rlock(", ".runlock(",
			".acquire(", ".release(", "synchronized", "pthread_mutex_",
			"mtx_lock", "mtx_unlock", "lock_guard", "unique_lock", "scoped_lock",
			"tokio::spawn", ".await", "co_await", "Mutex", "RwLock", "ReentrantLock",
			"CompletableFuture",
		} {
			if strings.Contains(clean, tok) {
				return true
			}
		}
	}
	if opts.PreserveWrites {
		if hasAssignmentToMemberOrSubscript(clean) || containsMutatorCall(clean) {
			return true
		}
	}
	return false
}

func isCErrorCheck(clean string) bool {
	low := strings.ToLower(clean)
	if !strings.HasPrefix(strings.TrimSpace(low), "if") {
		return false
	}
	for _, pat := range []string{"err", "rc ", "rc!", "rc=", "ret ", "ret!", "ret=", "status"} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

func hasAssignmentToMemberOrSubscript(line string) bool {
	// Look for a single `=` (not `==`, `!=`, `<=`, `>=`, `=>`) whose LHS has `.`, `->`, `[`, or leading `*`.
	for i := 0; i < len(line); i++ {
		if line[i] != '=' {
			continue
		}
		prev := byte(0)
		if i > 0 {
			prev = line[i-1]
		}
		next := byte(0)
		if i+1 < len(line) {
			next = line[i+1]
		}
		if prev == '=' || prev == '!' || prev == '<' || prev == '>' || next == '=' || next == '>' {
			continue
		}
		lhs := strings.TrimSpace(line[:i])
		if strings.ContainsRune(lhs, '.') || strings.Contains(lhs, "->") ||
			strings.ContainsRune(lhs, '[') || strings.HasPrefix(lhs, "*") {
			return true
		}
	}
	// Also check `++` / `--` on member/subscript/deref
	if strings.Contains(line, "++") || strings.Contains(line, "--") {
		if strings.ContainsRune(line, '.') || strings.Contains(line, "->") || strings.ContainsRune(line, '[') {
			return true
		}
	}
	return false
}

func containsMutatorCall(line string) bool {
	low := strings.ToLower(line)
	if !strings.ContainsRune(low, '.') && !strings.Contains(low, "->") {
		return false
	}
	for _, m := range []string{".set(", ".put(", ".insert(", ".push(", ".pop(", ".remove(", ".delete(", ".write(", ".send(", ".close(", ".store(", ".update(", "->set(", "->put(", "->push(", "->write("} {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

func hasWordPrefix(s, word string) bool {
	if !strings.HasPrefix(s, word) {
		return false
	}
	if len(s) == len(word) {
		return true
	}
	r := rune(s[len(word)])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
}

func stripPythonComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && (inSingle || inDouble) {
			i++
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '#' && !inSingle && !inDouble {
			return s[:i]
		}
	}
	return s
}

func indentWidth(s string) int {
	w := 0
	for _, r := range s {
		switch r {
		case ' ':
			w++
		case '\t':
			w += 4
		default:
			return w
		}
	}
	return w
}

func stripBraceLangStringsAndComments(s string, inBlockComment bool) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	inString := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inBlockComment {
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inString != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inString {
				inString = 0
			}
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				break
			}
			if s[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		if c == '"' || c == '\'' || c == '`' {
			inString = c
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), inBlockComment
}
