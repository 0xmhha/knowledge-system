package typescript

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/frontends/treesitter"
)

const (
	RuleUnawaitedPromiseRace       = "UNAWAITED_PROMISE_RACE"
	RuleTaintPrototypePollutionXSS = "TAINT_PROTOTYPE_POLLUTION_XSS"
)

// asyncIndex indexes known async / Promise-returning callables across the scope.
type asyncIndex struct {
	bySymbolID map[string]bool
	bySimple   map[string]bool // simple name -> true only if unambiguous or explicitly local
}

func runTypeScriptRules(
	files []*parsedFile,
	targetFiles map[string]bool,
	asyncIdx asyncIndex,
) []spi.DiagnosticFinding {
	var findings []spi.DiagnosticFinding
	seen := make(map[string]bool)

	addFinding := func(f spi.DiagnosticFinding) {
		key := fmt.Sprintf("%s|%s|%d|%s", f.RuleID, f.FilePath, f.FileLine, f.SymbolID)
		if seen[key] {
			return
		}
		seen[key] = true
		findings = append(findings, f)
	}

	for _, pf := range files {
		if pf == nil || pf.root == nil {
			continue
		}
		if len(targetFiles) > 0 && !targetFiles[pf.file.Path] {
			continue
		}
		for _, fn := range pf.functions {
			checkUnawaitedPromises(pf, fn, asyncIdx, addFinding)
			checkTaintAndProtoPollution(pf, fn, addFinding)
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].FilePath != findings[j].FilePath {
			return findings[i].FilePath < findings[j].FilePath
		}
		if findings[i].FileLine != findings[j].FileLine {
			return findings[i].FileLine < findings[j].FileLine
		}
		if findings[i].RuleID != findings[j].RuleID {
			return findings[i].RuleID < findings[j].RuleID
		}
		return findings[i].SymbolID < findings[j].SymbolID
	})
	return findings
}

func checkUnawaitedPromises(
	pf *parsedFile,
	fn *parsedFunc,
	asyncIdx asyncIndex,
	emit func(spi.DiagnosticFinding),
) {
	if fn == nil || fn.bodyNode == nil {
		return
	}

	// Collect local variable names whose initializer is a Promise-returning call
	// and check whether those variables are later awaited or returned or handled.
	awaitedVars := make(map[string]bool)
	collectHandledPromiseVars(fn.bodyNode, pf.src, awaitedVars)

	var walk func(n *treesitter.Node)
	walk = func(n *treesitter.Node) {
		if n == nil {
			return
		}
		kind := n.Kind()
		// Skip nested function/arrow bodies (they are analyzed as their own parsedFunc).
		if n != fn.bodyNode && isFunctionNodeKind(kind) {
			return
		}

		if kind == "call_expression" {
			calleeNode := n.ChildByFieldName("function")
			calleeName := extractCalleeText(calleeNode, pf.src)
			line := int(n.StartPosition().Row) + 1

			isAsyncTarget := isCallAsync(pf, fn, n, calleeName, asyncIdx)
			if isAsyncTarget && !isCallPromiseHandled(n, pf.src, awaitedVars) {
				emit(spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "liveness",
					RuleID:      RuleUnawaitedPromiseRace,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    line,
					Evidence:    fmt.Sprintf("call to async/Promise-returning `%s` at %s:%d is neither awaited, returned, nor chained with .then/.catch", calleeName, filepath.Base(pf.file.Path), line),
					Witness:     []string{fmt.Sprintf("%s:%d: unawaited %s()", pf.file.Path, line, calleeName)},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}

		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(fn.bodyNode)
}

func collectHandledPromiseVars(body *treesitter.Node, src []byte, handled map[string]bool) {
	var walk func(n *treesitter.Node)
	walk = func(n *treesitter.Node) {
		if n == nil {
			return
		}
		if n != body && isFunctionNodeKind(n.Kind()) {
			return
		}
		switch n.Kind() {
		case "await_expression":
			txt := strings.TrimSpace(nodeSlice(n, src))
			txt = strings.TrimSpace(strings.TrimPrefix(txt, "await"))
			if isSimpleIdent(txt) {
				handled[txt] = true
			}
			// Also handle await Promise.all([p1, p2]) / Promise.allSettled([...])
			if strings.Contains(txt, "Promise.") {
				collectIdentsInNode(n, src, handled)
			}
		case "return_statement":
			for i := uint(0); i < n.ChildCount(); i++ {
				ch := n.Child(i)
				if ch != nil && ch.Kind() == "identifier" {
					handled[nodeSlice(ch, src)] = true
				}
			}
		case "member_expression":
			prop := n.ChildByFieldName("property")
			obj := n.ChildByFieldName("object")
			if prop != nil && obj != nil && obj.Kind() == "identifier" {
				pname := nodeSlice(prop, src)
				if pname == "then" || pname == "catch" || pname == "finally" {
					handled[nodeSlice(obj, src)] = true
				}
			}
		}
		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(body)
}

func collectIdentsInNode(n *treesitter.Node, src []byte, out map[string]bool) {
	if n == nil {
		return
	}
	if n.Kind() == "identifier" {
		out[nodeSlice(n, src)] = true
		return
	}
	for i := uint(0); i < n.ChildCount(); i++ {
		collectIdentsInNode(n.Child(i), src, out)
	}
}

func isCallAsync(pf *parsedFile, fn *parsedFunc, callNode *treesitter.Node, calleeName string, asyncIdx asyncIndex) bool {
	if calleeName == "" {
		return false
	}
	// Check resolved call target in parsedFile.
	line := int(callNode.StartPosition().Row) + 1
	if targetID := fn.callTargetsByLineAndName[fmt.Sprintf("%d|%s", line, calleeName)]; targetID != "" {
		if asyncIdx.bySymbolID[targetID] {
			return true
		}
	}
	// Known Promise-returning web/node APIs.
	switch calleeName {
	case "fetch", "axios.get", "axios.post", "axios.put", "axios.delete", "axios.request",
		"fs.promises.readFile", "fs.promises.writeFile":
		return true
	}
	// Avoid false positives on Promise.resolve / Promise.all itself (must check parent await for those).
	if strings.HasPrefix(calleeName, "Promise.") {
		return true
	}
	if strings.HasSuffix(calleeName, ".then") || strings.HasSuffix(calleeName, ".catch") || strings.HasSuffix(calleeName, ".finally") {
		return false
	}
	simple := calleeName
	if idx := strings.LastIndexByte(simple, '.'); idx >= 0 {
		simple = simple[idx+1:]
	}
	return asyncIdx.bySimple[simple]
}

func isCallPromiseHandled(callNode *treesitter.Node, src []byte, handledVars map[string]bool) bool {
	p := callNode.Parent()
	for p != nil {
		switch p.Kind() {
		case "await_expression", "return_statement", "throw_statement":
			return true
		case "arrow_function":
			// Concise arrow function `() => asyncOp()` implicitly returns the Promise.
			body := p.ChildByFieldName("body")
			if body != nil && body.Kind() != "statement_block" {
				return true
			}
			return false
		case "member_expression":
			// Chained .then(...) / .catch(...) / .finally(...)
			prop := p.ChildByFieldName("property")
			if prop != nil {
				pname := nodeSlice(prop, src)
				if pname == "then" || pname == "catch" || pname == "finally" {
					return true
				}
			}
		case "variable_declarator":
			nameNode := p.ChildByFieldName("name")
			if nameNode != nil && nameNode.Kind() == "identifier" {
				if handledVars[nodeSlice(nameNode, src)] {
					return true
				}
			}
			return false
		case "assignment_expression":
			left := p.ChildByFieldName("left")
			if left != nil && left.Kind() == "identifier" {
				if handledVars[nodeSlice(left, src)] {
					return true
				}
			}
			return false
		case "array", "arguments":
			// e.g. Promise.all([asyncOp()])
			gp := p.Parent()
			for gp != nil {
				if gp.Kind() == "call_expression" {
					txt := extractCalleeText(gp.ChildByFieldName("function"), src)
					if strings.HasPrefix(txt, "Promise.") {
						return isCallPromiseHandled(gp, src, handledVars)
					}
				}
				if gp.Kind() == "statement_block" || gp.Kind() == "program" {
					break
				}
				gp = gp.Parent()
			}
		case "statement_block", "program":
			return false
		}
		p = p.Parent()
	}
	return false
}

func checkTaintAndProtoPollution(
	pf *parsedFile,
	fn *parsedFunc,
	emit func(spi.DiagnosticFinding),
) {
	if fn == nil || fn.bodyNode == nil {
		return
	}

	tainted := make(map[string]string) // var -> source description
	for _, param := range fn.params {
		if isUntrustedParamName(param) {
			tainted[param] = "param:" + param
		}
	}

	// Track prototype-pollution key guards seen in the function.
	fnText := nodeSlice(fn.bodyNode, pf.src)
	hasProtoGuard := strings.Contains(fnText, `"__proto__"`) ||
		strings.Contains(fnText, `'__proto__'`) ||
		strings.Contains(fnText, "Object.hasOwn") ||
		strings.Contains(fnText, "hasOwnProperty")

	var walk func(n *treesitter.Node)
	walk = func(n *treesitter.Node) {
		if n == nil {
			return
		}
		if n != fn.bodyNode && isFunctionNodeKind(n.Kind()) {
			return
		}

		switch n.Kind() {
		case "variable_declarator":
			nameNode := n.ChildByFieldName("name")
			valNode := n.ChildByFieldName("value")
			if nameNode != nil && valNode != nil {
				lhs := nodeSlice(nameNode, pf.src)
				if srcLabel, isTainted := exprTaintSource(valNode, pf.src, tainted); isTainted {
					if nameNode.Kind() == "object_pattern" {
						collectPatternIdents(nameNode, pf.src, srcLabel, tainted)
					} else if isSimpleIdent(lhs) {
						tainted[lhs] = srcLabel
					}
				} else if isSanitizedExpr(valNode, pf.src) && isSimpleIdent(lhs) {
					delete(tainted, lhs)
				}
			}

		case "assignment_expression":
			left := n.ChildByFieldName("left")
			right := n.ChildByFieldName("right")
			if left != nil && right != nil {
				line := int(n.StartPosition().Row) + 1
				leftText := nodeSlice(left, pf.src)
				rightTaint, isRightTainted := exprTaintSource(right, pf.src, tainted)

				// Sink 1: DOM XSS via .innerHTML / .outerHTML
				if left.Kind() == "member_expression" {
					prop := left.ChildByFieldName("property")
					if prop != nil {
						pname := nodeSlice(prop, pf.src)
						if (pname == "innerHTML" || pname == "outerHTML") && isRightTainted && !isSanitizedExpr(right, pf.src) {
							emit(spi.DiagnosticFinding{
								SymbolID:    fn.sym.SymbolID,
								SymbolQName: fn.sym.QualifiedName,
								Category:    "security",
								RuleID:      RuleTaintPrototypePollutionXSS,
								Severity:    "critical",
								FilePath:    pf.file.Path,
								FileLine:    line,
								Evidence:    fmt.Sprintf("tainted input (%s) flows into DOM XSS sink `%s` without sanitization", rightTaint, leftText),
								Witness:     []string{rightTaint, fmt.Sprintf("%s:%d: %s = ...", pf.file.Path, line, leftText)},
								Provenance:  spi.TierStaticFlow,
							})
						}
					}
				}

				// Sink 2: Dynamic property write target[key] = ... without __proto__/constructor/prototype guard
				if left.Kind() == "subscript_expression" {
					idxNode := left.ChildByFieldName("index")
					if idxNode != nil && idxNode.Kind() == "identifier" {
						keyName := nodeSlice(idxNode, pf.src)
						// Flag when inside a loop/merge or key/source is tainted and unguarded.
						if !hasProtoGuard && !isSafeConstantKey(keyName) && (isRightTainted || isInLoopOrMerge(n, fn.sym.Name)) {
							emit(spi.DiagnosticFinding{
								SymbolID:    fn.sym.SymbolID,
								SymbolQName: fn.sym.QualifiedName,
								Category:    "security",
								RuleID:      RuleTaintPrototypePollutionXSS,
								Severity:    "critical",
								FilePath:    pf.file.Path,
								FileLine:    line,
								Evidence:    fmt.Sprintf("unguarded dynamic property write `%s` allows prototype pollution via `__proto__`/`constructor`/`prototype`", leftText),
								Witness:     []string{fmt.Sprintf("%s:%d: %s", pf.file.Path, line, strings.TrimSpace(nodeSlice(n, pf.src)))},
								Provenance:  spi.TierStaticFlow,
							})
						}
					}
				}

				if left.Kind() == "identifier" {
					if isRightTainted && !isSanitizedExpr(right, pf.src) {
						tainted[leftText] = rightTaint
					} else if isSanitizedExpr(right, pf.src) {
						delete(tainted, leftText)
					}
				}
			}

		case "jsx_attribute":
			attrText := nodeSlice(n, pf.src)
			if strings.Contains(attrText, "dangerouslySetInnerHTML") {
				if srcLabel, ok := exprTaintSource(n, pf.src, tainted); ok && !isSanitizedExpr(n, pf.src) {
					line := int(n.StartPosition().Row) + 1
					emit(spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintPrototypePollutionXSS,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    line,
						Evidence:    fmt.Sprintf("tainted input (%s) passed to `dangerouslySetInnerHTML` without sanitization", srcLabel),
						Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: dangerouslySetInnerHTML", pf.file.Path, line)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}

		case "call_expression":
			callee := extractCalleeText(n.ChildByFieldName("function"), pf.src)
			if callee == "eval" || callee == "document.write" || callee == "Function" {
				args := n.ChildByFieldName("arguments")
				if args != nil {
					if srcLabel, ok := exprTaintSource(args, pf.src, tainted); ok && !isSanitizedExpr(args, pf.src) {
						line := int(n.StartPosition().Row) + 1
						emit(spi.DiagnosticFinding{
							SymbolID:    fn.sym.SymbolID,
							SymbolQName: fn.sym.QualifiedName,
							Category:    "security",
							RuleID:      RuleTaintPrototypePollutionXSS,
							Severity:    "critical",
							FilePath:    pf.file.Path,
							FileLine:    line,
							Evidence:    fmt.Sprintf("tainted input (%s) flows into code/DOM sink `%s(...)`", srcLabel, callee),
							Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s(...)", pf.file.Path, line, callee)},
							Provenance:  spi.TierStaticFlow,
						})
					}
				}
			}
		}

		for i := uint(0); i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(fn.bodyNode)
}

func isUntrustedParamName(name string) bool {
	low := strings.ToLower(name)
	for _, tok := range []string{"req", "request", "input", "payload", "body", "query", "params", "html", "untrusted", "raw", "user", "source", "src"} {
		if low == tok || strings.HasPrefix(low, tok) || strings.HasSuffix(low, tok) {
			return true
		}
	}
	return false
}

func exprTaintSource(n *treesitter.Node, src []byte, tainted map[string]string) (string, bool) {
	if n == nil {
		return "", false
	}
	if isSanitizedExpr(n, src) {
		return "", false
	}
	txt := nodeSlice(n, src)
	for _, pat := range []string{
		"req.body", "req.query", "req.params", "req.headers",
		"request.body", "request.query", "request.json",
		"window.location", "location.search", "location.hash", "document.location",
		"URLSearchParams",
	} {
		if strings.Contains(txt, pat) {
			return "source:" + pat, true
		}
	}
	var found string
	var scan func(cur *treesitter.Node)
	scan = func(cur *treesitter.Node) {
		if cur == nil || found != "" {
			return
		}
		if cur.Kind() == "identifier" {
			id := nodeSlice(cur, src)
			if label, ok := tainted[id]; ok {
				found = label
				return
			}
		}
		for i := uint(0); i < cur.ChildCount(); i++ {
			scan(cur.Child(i))
		}
	}
	scan(n)
	if found != "" {
		return found, true
	}
	return "", false
}

func isSanitizedExpr(n *treesitter.Node, src []byte) bool {
	txt := strings.ToLower(nodeSlice(n, src))
	for _, san := range []string{"dompurify.sanitize(", "sanitizehtml(", "escapehtml(", "encodeuricomponent(", "sanitize("} {
		if strings.Contains(txt, san) {
			return true
		}
	}
	return false
}

func collectPatternIdents(n *treesitter.Node, src []byte, label string, tainted map[string]string) {
	if n == nil {
		return
	}
	if n.Kind() == "shorthand_property_identifier_pattern" || n.Kind() == "identifier" {
		id := nodeSlice(n, src)
		if id != "" {
			tainted[id] = label
		}
		return
	}
	for i := uint(0); i < n.ChildCount(); i++ {
		collectPatternIdents(n.Child(i), src, label, tainted)
	}
}

func isSafeConstantKey(keyName string) bool {
	return keyName == "i" || keyName == "idx" || keyName == "index"
}

func isInLoopOrMerge(n *treesitter.Node, fnName string) bool {
	lowName := strings.ToLower(fnName)
	if strings.Contains(lowName, "merge") || strings.Contains(lowName, "assign") || strings.Contains(lowName, "extend") || strings.Contains(lowName, "clone") || strings.Contains(lowName, "set") {
		return true
	}
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Kind() {
		case "for_in_statement", "for_statement", "while_statement", "do_statement":
			return true
		}
	}
	return false
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '$' {
			return false
		}
	}
	return true
}
