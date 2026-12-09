package rules

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

func (a *Analyzer) checkSecurityRules(funcs []funcInfo) []Finding {
	var findings []Finding
	findings = append(findings, detectTaintSQLInjection(funcs)...)
	for _, fn := range funcs {
		findings = append(findings, detectSecretExposureLog(fn)...)
		findings = append(findings, detectIntegerOverflowUncheckedCast(fn)...)
	}
	return findings
}

// ---------------------------------------------------------------------------
// Rule 9: TAINT_SQL_INJECTION
// ---------------------------------------------------------------------------

func detectTaintSQLInjection(funcs []funcInfo) []Finding {
	// Phase 1: Interprocedural param -> return taint summary (fixed point).
	paramTaintSummary := computeParamToReturnTaint(funcs)

	// Phase 2: Intraprocedural taint tracking using summaries into SQL / Exec sinks.
	var findings []Finding
	for _, fn := range funcs {
		if fn.pkg == nil || fn.pkg.TypesInfo == nil || fn.decl.Body == nil {
			continue
		}
		taintedVars := make(map[types.Object]string) // obj -> taint source description

		// Seed HTTP request parameters (`r *http.Request`).
		if fn.decl.Type != nil && fn.decl.Type.Params != nil {
			for _, f := range fn.decl.Type.Params.List {
				if isHTTPRequestType(fn.pkg.TypesInfo.TypeOf(f.Type)) {
					for _, id := range f.Names {
						if obj := fn.pkg.TypesInfo.Defs[id]; obj != nil {
							taintedVars[obj] = fmt.Sprintf("HTTP request param `%s`", id.Name)
						}
					}
				}
			}
		}

		// Multi-pass within function body to propagate through local assignments.
		for pass := 0; pass < 3; pass++ {
			changed := false
			ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
					id, ok := as.Lhs[i].(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					obj := fn.pkg.TypesInfo.ObjectOf(id)
					if obj == nil {
						continue
					}
					if src, tainted := exprTaintSource(fn.pkg, as.Rhs[i], taintedVars, paramTaintSummary); tainted {
						if _, exists := taintedVars[obj]; !exists {
							taintedVars[obj] = src
							changed = true
						}
					}
				}
				return true
			})
			if !changed {
				break
			}
		}

		// Inspect sink calls.
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sinkKind, argIdx := classifyInjectionSink(fn.pkg, call)
			if sinkKind == "" || argIdx < 0 || argIdx >= len(call.Args) {
				return true
			}
			if src, tainted := exprTaintSource(fn.pkg, call.Args[argIdx], taintedVars, paramTaintSummary); tainted {
				line := posLine(fn.pkg.Fset, call.Pos())
				sinkName := callDisplayName(call.Fun)
				findings = append(findings, Finding{
					RuleID:      "TAINT_SQL_INJECTION",
					Category:    "security",
					Severity:    "critical",
					SymbolQName: fn.qname,
					FilePath:    fn.filePath,
					FileLine:    line,
					Evidence:    fmt.Sprintf("untrusted input (%s) flows into %s sink `%s` without parameterization", src, sinkKind, sinkName),
					Witness:     []string{fmt.Sprintf("%s -> %s at %s:%d", src, sinkName, fn.qname, line)},
					Provenance:  ProvenanceStatic,
				})
			}
			return true
		})
	}
	return findings
}

func computeParamToReturnTaint(funcs []funcInfo) map[*types.Func]map[int]bool {
	summaries := make(map[*types.Func]map[int]bool)

	for iter := 0; iter < 5; iter++ {
		changed := false
		for _, fn := range funcs {
			if fn.obj == nil || fn.decl.Body == nil || fn.decl.Type == nil || fn.decl.Type.Params == nil {
				continue
			}
			// Map each param *types.Object to its 0-based parameter index.
			paramIdxByObj := make(map[types.Object]int)
			idx := 0
			for _, f := range fn.decl.Type.Params.List {
				if len(f.Names) == 0 {
					idx++
					continue
				}
				for _, id := range f.Names {
					if obj := fn.pkg.TypesInfo.Defs[id]; obj != nil {
						paramIdxByObj[obj] = idx
					}
					idx++
				}
			}
			if len(paramIdxByObj) == 0 {
				continue
			}

			// Propagate param taint within function body.
			localParamTaint := make(map[types.Object]map[int]bool)
			for obj, pIdx := range paramIdxByObj {
				localParamTaint[obj] = map[int]bool{pIdx: true}
			}
			for pass := 0; pass < 3; pass++ {
				ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
					as, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
						id, ok := as.Lhs[i].(*ast.Ident)
						if !ok {
							continue
						}
						obj := fn.pkg.TypesInfo.ObjectOf(id)
						if obj == nil {
							continue
						}
						pSet := collectExprParamIndices(fn.pkg, as.Rhs[i], localParamTaint, summaries)
						if len(pSet) > 0 {
							if localParamTaint[obj] == nil {
								localParamTaint[obj] = make(map[int]bool)
							}
							for p := range pSet {
								localParamTaint[obj][p] = true
							}
						}
					}
					return true
				})
			}

			// Check all return expressions.
			retParams := make(map[int]bool)
			ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
				rs, ok := n.(*ast.ReturnStmt)
				if !ok || len(rs.Results) == 0 {
					return true
				}
				for _, r := range rs.Results {
					for p := range collectExprParamIndices(fn.pkg, r, localParamTaint, summaries) {
						retParams[p] = true
					}
				}
				return true
			})

			if len(retParams) > 0 {
				prev := summaries[fn.obj]
				if prev == nil {
					prev = make(map[int]bool)
					summaries[fn.obj] = prev
				}
				for p := range retParams {
					if !prev[p] {
						prev[p] = true
						changed = true
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	return summaries
}

func collectExprParamIndices(pkg *packages.Package, e ast.Expr, local map[types.Object]map[int]bool, summaries map[*types.Func]map[int]bool) map[int]bool {
	out := make(map[int]bool)
	if e == nil || pkg == nil || pkg.TypesInfo == nil {
		return out
	}
	if isSanitizingConversion(pkg, e) {
		return out
	}
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[x]; obj != nil {
				for p := range local[obj] {
					out[p] = true
				}
			}
		case *ast.CallExpr:
			if isSanitizingConversion(pkg, x) {
				return false
			}
			callee := resolveCalledFunc(pkg, x)
			if callee != nil && summaries[callee] != nil {
				for argIdx := range summaries[callee] {
					if argIdx < len(x.Args) {
						for p := range collectExprParamIndices(pkg, x.Args[argIdx], local, summaries) {
							out[p] = true
						}
					}
				}
				return false
			}
		}
		return true
	})
	return out
}

func exprTaintSource(pkg *packages.Package, e ast.Expr, taintedVars map[types.Object]string, summaries map[*types.Func]map[int]bool) (string, bool) {
	if e == nil || pkg == nil || pkg.TypesInfo == nil {
		return "", false
	}
	// Constant literals are never tainted.
	if tv, ok := pkg.TypesInfo.Types[e]; ok && tv.Value != nil {
		return "", false
	}
	if isSanitizingConversion(pkg, e) {
		return "", false
	}

	switch x := unwrapParens(e).(type) {
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[x]; obj != nil {
			if src, ok := taintedVars[obj]; ok {
				return src, true
			}
		}
		return "", false

	case *ast.BinaryExpr:
		if src, ok := exprTaintSource(pkg, x.X, taintedVars, summaries); ok {
			return src, true
		}
		return exprTaintSource(pkg, x.Y, taintedVars, summaries)

	case *ast.CallExpr:
		// Direct HTTP taint source?
		if src := classifyDirectTaintSource(pkg, x, taintedVars); src != "" {
			return src, true
		}
		// Helper function propagating taint from argument to return?
		if callee := resolveCalledFunc(pkg, x); callee != nil {
			if paramMap := summaries[callee]; len(paramMap) > 0 {
				for argIdx := range paramMap {
					if argIdx < len(x.Args) {
						if src, ok := exprTaintSource(pkg, x.Args[argIdx], taintedVars, summaries); ok {
							return fmt.Sprintf("%s via %s", src, callee.Name()), true
						}
					}
				}
			}
		}
		// Standard string formatters/transformers (`fmt.Sprintf`, `strings.*`).
		if isStringPropagator(pkg, x) {
			for _, arg := range x.Args {
				if src, ok := exprTaintSource(pkg, arg, taintedVars, summaries); ok {
					return src, true
				}
			}
		}
		return "", false

	case *ast.SelectorExpr:
		if isTaintedHTTPField(pkg, x, taintedVars) {
			return callDisplayName(x), true
		}
		return exprTaintSource(pkg, x.X, taintedVars, summaries)

	case *ast.IndexExpr:
		return exprTaintSource(pkg, x.X, taintedVars, summaries)
	}
	return "", false
}

func isHTTPRequestType(t types.Type) bool {
	if t == nil {
		return false
	}
	return strings.HasSuffix(t.String(), "net/http.Request")
}

func classifyDirectTaintSource(pkg *packages.Package, call *ast.CallExpr, taintedVars map[types.Object]string) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	name := sel.Sel.Name
	// Check `r.FormValue`, `r.PostFormValue`, `r.Cookie`, `r.Header.Get`, `r.URL.Query().Get`
	full := callDisplayName(call)
	if name == "FormValue" || name == "PostFormValue" || name == "Cookie" || name == "UserAgent" || name == "Referer" {
		if isHTTPRequestExpr(pkg, sel.X, taintedVars) {
			return callDisplayName(call.Fun)
		}
	}
	if name == "Get" {
		if subCall, ok := sel.X.(*ast.CallExpr); ok {
			if subSel, ok := subCall.Fun.(*ast.SelectorExpr); ok && subSel.Sel.Name == "Query" {
				return callDisplayName(call.Fun)
			}
		}
		if subSel, ok := sel.X.(*ast.SelectorExpr); ok && (subSel.Sel.Name == "Header" || subSel.Sel.Name == "Trailer") {
			if isHTTPRequestExpr(pkg, subSel.X, taintedVars) {
				return full
			}
		}
	}
	if name == "ReadAll" {
		for _, arg := range call.Args {
			if s, ok := arg.(*ast.SelectorExpr); ok && s.Sel.Name == "Body" && isHTTPRequestExpr(pkg, s.X, taintedVars) {
				return "io.ReadAll(r.Body)"
			}
		}
	}
	return ""
}

func isHTTPRequestExpr(pkg *packages.Package, e ast.Expr, taintedVars map[types.Object]string) bool {
	if t := pkg.TypesInfo.TypeOf(e); isHTTPRequestType(t) {
		return true
	}
	if id, ok := unwrapParens(e).(*ast.Ident); ok {
		if obj := pkg.TypesInfo.Uses[id]; obj != nil {
			_, ok := taintedVars[obj]
			return ok
		}
	}
	return false
}

func isTaintedHTTPField(pkg *packages.Package, sel *ast.SelectorExpr, taintedVars map[types.Object]string) bool {
	if sel.Sel.Name == "RawQuery" || sel.Sel.Name == "Path" || sel.Sel.Name == "RawPath" || sel.Sel.Name == "RequestURI" || sel.Sel.Name == "Host" {
		if t := pkg.TypesInfo.TypeOf(sel.X); t != nil && strings.Contains(t.String(), "net/url.URL") {
			return true
		}
		return isHTTPRequestExpr(pkg, sel.X, taintedVars)
	}
	return false
}

func isStringPropagator(pkg *packages.Package, call *ast.CallExpr) bool {
	fn := resolveCalledFunc(pkg, call)
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	p := fn.Pkg().Path()
	n := fn.Name()
	if p == "fmt" && (n == "Sprintf" || n == "Sprint" || n == "Sprintln") {
		return true
	}
	if p == "strings" || p == "path" || p == "path/filepath" {
		return true
	}
	return false
}

func isSanitizingConversion(pkg *packages.Package, e ast.Expr) bool {
	call, ok := unwrapParens(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	fn := resolveCalledFunc(pkg, call)
	if fn != nil && fn.Pkg() != nil {
		p := fn.Pkg().Path()
		n := fn.Name()
		if p == "strconv" && (n == "Atoi" || strings.HasPrefix(n, "Parse") || strings.HasPrefix(n, "Format")) {
			return true
		}
		if p == "encoding/hex" || p == "encoding/base64" {
			return true
		}
	}
	return false
}

func classifyInjectionSink(pkg *packages.Package, call *ast.CallExpr) (kind string, argIdx int) {
	fn := resolveCalledFunc(pkg, call)
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return "", -1
	}
	name := sel.Sel.Name

	if fn != nil && fn.Pkg() != nil {
		pkgPath := fn.Pkg().Path()
		if pkgPath == "database/sql" {
			switch name {
			case "Query", "QueryRow", "Exec":
				return "SQL", 0
			case "QueryContext", "QueryRowContext", "ExecContext":
				return "SQL", 1
			}
		}
		if pkgPath == "os/exec" {
			if name == "Command" {
				return "command", 0
			}
			if name == "CommandContext" {
				return "command", 1
			}
		}
	}
	return "", -1
}

// ---------------------------------------------------------------------------
// Rule 10: SECRET_EXPOSURE_LOG
// ---------------------------------------------------------------------------

func detectSecretExposureLog(fn funcInfo) []Finding {
	pkg := fn.pkg
	if pkg == nil || pkg.TypesInfo == nil || fn.decl.Body == nil {
		return nil
	}

	// Track local variables assigned from secret-named variables/fields.
	secretObjs := make(map[types.Object]string)
	if fn.decl.Type != nil && fn.decl.Type.Params != nil {
		for _, f := range fn.decl.Type.Params.List {
			for _, id := range f.Names {
				if obj := pkg.TypesInfo.Defs[id]; obj != nil && isSecretIdentName(id.Name, obj.Type()) {
					secretObjs[obj] = id.Name
				}
			}
		}
	}

	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
			id, ok := as.Lhs[i].(*ast.Ident)
			if !ok || id.Name == "_" {
				continue
			}
			obj := pkg.TypesInfo.ObjectOf(id)
			if obj == nil {
				continue
			}
			if isSecretIdentName(id.Name, obj.Type()) {
				secretObjs[obj] = id.Name
			} else if sName, ok := exprContainsSecret(pkg, as.Rhs[i], secretObjs); ok {
				secretObjs[obj] = sName
			}
		}
		return true
	})

	var findings []Finding
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if !isLogOrOutputSink(pkg, call) {
			return true
		}
		for _, arg := range call.Args {
			if secName, ok := exprContainsSecret(pkg, arg, secretObjs); ok {
				line := posLine(pkg.Fset, call.Pos())
				sinkName := callDisplayName(call.Fun)
				findings = append(findings, Finding{
					RuleID:      "SECRET_EXPOSURE_LOG",
					Category:    "security",
					Severity:    "high",
					SymbolQName: fn.qname,
					FilePath:    fn.filePath,
					FileLine:    line,
					Evidence:    fmt.Sprintf("secret material `%s` passed directly to logging/output sink `%s`", secName, sinkName),
					Witness:     []string{fmt.Sprintf("%s logged via %s at %s:%d", secName, sinkName, fn.qname, line)},
					Provenance:  ProvenanceStatic,
				})
				break
			}
		}
		return true
	})

	return findings
}

func isSecretIdentName(name string, t types.Type) bool {
	if t != nil {
		ts := t.String()
		if strings.Contains(ts, "go/token.") || strings.Contains(ts, "context.Context") {
			return false
		}
	}
	low := strings.ToLower(name)
	// Exclude benign metadata/digest/length identifiers.
	for _, safeSuffix := range []string{"hash", "digest", "len", "length", "size", "count", "masked", "redacted", "expected"} {
		if strings.HasSuffix(low, safeSuffix) {
			return false
		}
	}
	if strings.HasPrefix(low, "is") || strings.HasPrefix(low, "has") || strings.HasPrefix(low, "num") || strings.HasPrefix(low, "max") || strings.HasPrefix(low, "budget") {
		return false
	}

	for _, kw := range []string{
		"privkey", "privatekey", "private_key", "rawprivkey", "raw_priv_key",
		"secret", "password", "passwd", "apikey", "api_key",
		"mnemonic", "seedphrase", "seed_phrase",
		"authtoken", "accesstoken", "refreshtoken", "bearertoken",
		"signingkey", "encryptionkey", "masterkey", "credentials",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}

	// Standalone `token` or `seed` only when typed as string or []byte (secret value).
	if (low == "token" || low == "seed" || strings.HasSuffix(low, "_token") || strings.HasSuffix(low, "_seed")) && isStringOrBytes(t) {
		return true
	}
	return false
}

func isStringOrBytes(t types.Type) bool {
	if t == nil {
		return false
	}
	if b, ok := t.Underlying().(*types.Basic); ok && b.Kind() == types.String {
		return true
	}
	if sl, ok := t.Underlying().(*types.Slice); ok {
		if b, ok := sl.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Byte {
			return true
		}
	}
	return false
}

func exprContainsSecret(pkg *packages.Package, e ast.Expr, secretObjs map[types.Object]string) (string, bool) {
	if e == nil {
		return "", false
	}
	switch x := unwrapParens(e).(type) {
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[x]; obj != nil {
			if name, ok := secretObjs[obj]; ok {
				return name, true
			}
			if isSecretIdentName(x.Name, obj.Type()) {
				return x.Name, true
			}
		}
		return "", false

	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[x]; sel != nil {
			if isSecretIdentName(x.Sel.Name, sel.Type()) {
				return x.Sel.Name, true
			}
		}
		if isSecretIdentName(x.Sel.Name, pkg.TypesInfo.TypeOf(x)) {
			return x.Sel.Name, true
		}
		return "", false

	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			if s, ok := exprContainsSecret(pkg, x.X, secretObjs); ok {
				return s, true
			}
			return exprContainsSecret(pkg, x.Y, secretObjs)
		}
		return "", false

	case *ast.CallExpr:
		// Safe transformations (`len(sec)`, `redact(sec)`, `hash(sec)`, etc.) do not leak raw secret.
		fnName := strings.ToLower(callDisplayName(x.Fun))
		if strings.HasSuffix(fnName, "sprintf") || strings.HasSuffix(fnName, "sprint") || fnName == "string" {
			for _, arg := range x.Args {
				if s, ok := exprContainsSecret(pkg, arg, secretObjs); ok {
					return s, true
				}
			}
		}
		return "", false
	}
	return "", false
}

func isLogOrOutputSink(pkg *packages.Package, call *ast.CallExpr) bool {
	fn := resolveCalledFunc(pkg, call)
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	p := fn.Pkg().Path()
	n := fn.Name()
	switch p {
	case "log/slog":
		return n == "Debug" || n == "Info" || n == "Warn" || n == "Error" || n == "Log" || n == "LogAttrs" ||
			n == "DebugContext" || n == "InfoContext" || n == "WarnContext" || n == "ErrorContext"
	case "log":
		return strings.HasPrefix(n, "Print") || strings.HasPrefix(n, "Fatal") || strings.HasPrefix(n, "Panic")
	case "go.uber.org/zap":
		return strings.HasPrefix(n, "Debug") || strings.HasPrefix(n, "Info") || strings.HasPrefix(n, "Warn") ||
			strings.HasPrefix(n, "Error") || strings.HasPrefix(n, "DPanic") || strings.HasPrefix(n, "Panic") || strings.HasPrefix(n, "Fatal")
	case "fmt":
		return strings.HasPrefix(n, "Print") || strings.HasPrefix(n, "Fprint")
	}
	return false
}

// ---------------------------------------------------------------------------
// Rule 11: INTEGER_OVERFLOW_UNCHECKED_CAST
// ---------------------------------------------------------------------------

func detectIntegerOverflowUncheckedCast(fn funcInfo) []Finding {
	pkg := fn.pkg
	if pkg == nil || pkg.TypesInfo == nil || fn.decl.Body == nil {
		return nil
	}

	// Track arithmetic-originating variables (e.g. `total := a * b`).
	arithExprVars := make(map[types.Object]string)
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
			id, ok := as.Lhs[i].(*ast.Ident)
			if !ok {
				continue
			}
			if be, ok := unwrapParens(as.Rhs[i]).(*ast.BinaryExpr); ok {
				if be.Op == token.MUL || be.Op == token.ADD || be.Op == token.SHL {
					if obj := pkg.TypesInfo.ObjectOf(id); obj != nil {
						arithExprVars[obj] = be.Op.String()
					}
				}
			}
		}
		return true
	})

	// Track line numbers where each variable is bounds-checked in an `if` condition.
	boundsCheckedLine := make(map[types.Object]int)
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Cond == nil {
			return true
		}
		condLine := posLine(pkg.Fset, ifs.Pos())
		ast.Inspect(ifs.Cond, func(sub ast.Node) bool {
			be, ok := sub.(*ast.BinaryExpr)
			if !ok {
				return true
			}
			if be.Op != token.LSS && be.Op != token.LEQ && be.Op != token.GTR && be.Op != token.GEQ && be.Op != token.NEQ {
				return true
			}
			markBoundsVar := func(e ast.Expr) {
				if id, ok := unwrapParens(e).(*ast.Ident); ok {
					if obj := pkg.TypesInfo.Uses[id]; obj != nil {
						if prev, exists := boundsCheckedLine[obj]; !exists || condLine < prev {
							boundsCheckedLine[obj] = condLine
						}
					}
				}
			}
			markBoundsVar(be.X)
			markBoundsVar(be.Y)
			return true
		})
		return true
	})

	var findings []Finding
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		tvFun, ok := pkg.TypesInfo.Types[call.Fun]
		if !ok || !tvFun.IsType() {
			return true
		}
		arg := unwrapParens(call.Args[0])
		tvArg, ok := pkg.TypesInfo.Types[arg]
		if !ok || tvArg.Value != nil {
			// Skip constant expressions.
			return true
		}

		// Skip masked bit expressions like `uint8(x & 0xff)`.
		if be, ok := arg.(*ast.BinaryExpr); ok && be.Op == token.AND {
			return true
		}

		srcBasic, ok1 := tvArg.Type.Underlying().(*types.Basic)
		dstBasic, ok2 := tvFun.Type.Underlying().(*types.Basic)
		if !ok1 || !ok2 {
			return true
		}
		if srcBasic.Info()&types.IsInteger == 0 || dstBasic.Info()&types.IsInteger == 0 {
			return true
		}
		if srcBasic.Kind() == types.Uintptr || dstBasic.Kind() == types.Uintptr {
			return true
		}

		srcWidth, srcUnsigned := intWidthAndSign(srcBasic.Kind())
		dstWidth, dstUnsigned := intWidthAndSign(dstBasic.Kind())
		if srcWidth == 0 || dstWidth == 0 {
			return true
		}

		unsignedToSigned := srcUnsigned && !dstUnsigned && srcWidth >= dstWidth
		narrowing := dstWidth < srcWidth
		if !unsignedToSigned && !narrowing {
			return true
		}

		castLine := posLine(pkg.Fset, call.Pos())
		var varName string
		if id, ok := arg.(*ast.Ident); ok {
			varName = id.Name
			if obj := pkg.TypesInfo.Uses[id]; obj != nil {
				if chkLine, ok := boundsCheckedLine[obj]; ok && chkLine < castLine {
					return true
				}
			}
		}

		reason := fmt.Sprintf("narrowing conversion %s -> %s", srcBasic.Name(), dstBasic.Name())
		if unsignedToSigned {
			reason = fmt.Sprintf("unsigned-to-signed conversion %s -> %s", srcBasic.Name(), dstBasic.Name())
		}
		if id, ok := arg.(*ast.Ident); ok {
			if obj := pkg.TypesInfo.Uses[id]; obj != nil {
				if op := arithExprVars[obj]; op != "" {
					reason += fmt.Sprintf(" on `%s` (from `%s` arithmetic)", varName, op)
				}
			}
		}

		findings = append(findings, Finding{
			RuleID:      "INTEGER_OVERFLOW_UNCHECKED_CAST",
			Category:    "security",
			Severity:    "medium",
			SymbolQName: fn.qname,
			FilePath:    fn.filePath,
			FileLine:    castLine,
			Evidence:    fmt.Sprintf("unchecked %s without preceding bounds check", reason),
			Witness:     []string{fmt.Sprintf("%s at %s:%d", reason, fn.qname, castLine)},
			Provenance:  ProvenanceCompiler,
		})
		return true
	})

	return findings
}

func intWidthAndSign(k types.BasicKind) (width int, unsigned bool) {
	switch k {
	case types.Int8:
		return 8, false
	case types.Uint8:
		return 8, true
	case types.Int16:
		return 16, false
	case types.Uint16:
		return 16, true
	case types.Int32:
		return 32, false
	case types.Uint32:
		return 32, true
	case types.Int64, types.Int:
		return 64, false
	case types.Uint64, types.Uint:
		return 64, true
	default:
		return 0, false
	}
}
