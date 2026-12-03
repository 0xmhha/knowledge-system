package rules

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/analysis/cfg"
	"golang.org/x/tools/go/packages"
)

func (a *Analyzer) checkLogicAndResourceRules(funcs []funcInfo) []Finding {
	var findings []Finding
	for _, fn := range funcs {
		findings = append(findings, detectShadowedErr(fn)...)
		findings = append(findings, detectResourceLeakEarlyReturn(fn)...)
		findings = append(findings, detectDiscardedErrorReturn(fn)...)
	}
	findings = append(findings, detectUnguardedStateMutations(funcs)...)
	return findings
}

// ---------------------------------------------------------------------------
// Rule 5: SHADOWED_ERR
// ---------------------------------------------------------------------------

func detectShadowedErr(fn funcInfo) []Finding {
	pkg := fn.pkg
	decl := fn.decl
	if pkg == nil || pkg.TypesInfo == nil || decl.Body == nil {
		return nil
	}

	type outerErrInfo struct {
		obj          types.Object
		name         string
		isNamedRet   bool
		declaredLine int
	}

	outerErrs := make(map[string]outerErrInfo)
	if decl.Type != nil && decl.Type.Results != nil {
		for _, field := range decl.Type.Results.List {
			for _, id := range field.Names {
				if obj := pkg.TypesInfo.Defs[id]; obj != nil && typeImplementsError(obj.Type()) {
					outerErrs[id.Name] = outerErrInfo{
						obj:          obj,
						name:         id.Name,
						isNamedRet:   true,
						declaredLine: posLine(pkg.Fset, id.Pos()),
					}
				}
			}
		}
	}

	// Also collect top-level error variables declared directly in function body.
	for _, st := range decl.Body.List {
		switch s := st.(type) {
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						if obj := pkg.TypesInfo.Defs[id]; obj != nil && typeImplementsError(obj.Type()) {
							if _, exists := outerErrs[id.Name]; !exists {
								outerErrs[id.Name] = outerErrInfo{
									obj:          obj,
									name:         id.Name,
									isNamedRet:   false,
									declaredLine: posLine(pkg.Fset, id.Pos()),
								}
							}
						}
					}
				}
			}
		case *ast.DeclStmt:
			if gd, ok := s.Decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					if vs, ok := sp.(*ast.ValueSpec); ok {
						for _, id := range vs.Names {
							if obj := pkg.TypesInfo.Defs[id]; obj != nil && typeImplementsError(obj.Type()) {
								if _, exists := outerErrs[id.Name]; !exists {
									outerErrs[id.Name] = outerErrInfo{
										obj:          obj,
										name:         id.Name,
										isNamedRet:   false,
										declaredLine: posLine(pkg.Fset, id.Pos()),
									}
								}
							}
						}
					}
				}
			}
		}
	}

	if len(outerErrs) == 0 {
		return nil
	}

	var findings []Finding
	stmts := decl.Body.List

	for idx, topStmt := range stmts {
		if !isCompoundBlockStmt(topStmt) {
			continue
		}
		// If the nested block unconditionally returns on every path, execution cannot
		// fall through to a subsequent outer `return err`.
		if stmtAlwaysReturns(topStmt) {
			continue
		}

		// Find inner `:=` or `var` declarations shadowing an outer error variable.
		type shadowHit struct {
			outer outerErrInfo
			line  int
			name  string
		}
		var hits []shadowHit
		var inspectNested func(n ast.Node)
		inspectNested = func(n ast.Node) {
			if n == nil {
				return
			}
			ast.Inspect(n, func(sub ast.Node) bool {
				switch x := sub.(type) {
				case *ast.FuncLit:
					return false
				case *ast.AssignStmt:
					if x.Tok != token.DEFINE {
						return true
					}
					for _, lhs := range x.Lhs {
						id, ok := lhs.(*ast.Ident)
						if !ok {
							continue
						}
						outer, ok := outerErrs[id.Name]
						if !ok {
							continue
						}
						innerObj := pkg.TypesInfo.Defs[id]
						if innerObj != nil && innerObj != outer.obj && typeImplementsError(innerObj.Type()) {
							hits = append(hits, shadowHit{
								outer: outer,
								line:  posLine(pkg.Fset, id.Pos()),
								name:  id.Name,
							})
						}
					}
				case *ast.ValueSpec:
					for _, id := range x.Names {
						outer, ok := outerErrs[id.Name]
						if !ok {
							continue
						}
						innerObj := pkg.TypesInfo.Defs[id]
						if innerObj != nil && innerObj != outer.obj && typeImplementsError(innerObj.Type()) {
							hits = append(hits, shadowHit{
								outer: outer,
								line:  posLine(pkg.Fset, id.Pos()),
								name:  id.Name,
							})
						}
					}
				}
				return true
			})
		}
		inspectNested(topStmt)

		if len(hits) == 0 {
			continue
		}

		for _, hit := range hits {
			// Skip if outer variable wasn't declared yet at this point.
			if !hit.outer.isNamedRet && hit.outer.declaredLine > hit.line {
				continue
			}
			// Check whether subsequent statements at the outer level return outer.obj
			// without reassigning it first.
			if retLine, ok := subsequentReturnUsesOuter(pkg, stmts[idx+1:], hit.outer.obj, hit.outer.isNamedRet); ok {
				findings = append(findings, Finding{
					RuleID:      "SHADOWED_ERR",
					Category:    "logic",
					Severity:    "medium",
					SymbolQName: fn.qname,
					FilePath:    fn.filePath,
					FileLine:    hit.line,
					Evidence:    fmt.Sprintf("inner `%s := ...` at line %d shadows outer `%s` returned at line %d", hit.name, hit.line, hit.name, retLine),
					Witness:     []string{fmt.Sprintf("shadowed at line %d -> outer return at line %d", hit.line, retLine)},
					Provenance:  ProvenanceCompiler,
				})
			}
		}
	}

	return findings
}

func isCompoundBlockStmt(s ast.Stmt) bool {
	switch s.(type) {
	case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.BlockStmt:
		return true
	}
	return false
}

func stmtAlwaysReturns(s ast.Stmt) bool {
	if s == nil {
		return false
	}
	switch x := s.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BlockStmt:
		for _, sub := range x.List {
			if stmtAlwaysReturns(sub) {
				return true
			}
		}
		return false
	case *ast.IfStmt:
		if x.Else == nil {
			return false
		}
		return stmtAlwaysReturns(x.Body) && stmtAlwaysReturns(x.Else)
	}
	return false
}

func subsequentReturnUsesOuter(pkg *packages.Package, tail []ast.Stmt, outerObj types.Object, isNamedRet bool) (int, bool) {
	for _, st := range tail {
		// If outerObj is explicitly reassigned at the top level before return, it's not stale.
		if as, ok := st.(*ast.AssignStmt); ok {
			reassigned := false
			for _, lhs := range as.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && pkg.TypesInfo.ObjectOf(id) == outerObj {
					reassigned = true
				}
			}
			if reassigned {
				return 0, false
			}
		}
		if rs, ok := st.(*ast.ReturnStmt); ok {
			retLine := posLine(pkg.Fset, rs.Pos())
			if len(rs.Results) == 0 && isNamedRet {
				return retLine, true
			}
			for _, res := range rs.Results {
				if id, ok := unwrapParens(res).(*ast.Ident); ok {
					if pkg.TypesInfo.Uses[id] == outerObj {
						return retLine, true
					}
				}
			}
			return 0, false
		}
		// Check nested returns inside tail blocks that use outerObj without shadowing.
		var nestedLine int
		ast.Inspect(st, func(n ast.Node) bool {
			if nestedLine > 0 {
				return false
			}
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			if rs, ok := n.(*ast.ReturnStmt); ok {
				if len(rs.Results) == 0 && isNamedRet {
					nestedLine = posLine(pkg.Fset, rs.Pos())
					return false
				}
				for _, res := range rs.Results {
					if id, ok := unwrapParens(res).(*ast.Ident); ok && pkg.TypesInfo.Uses[id] == outerObj {
						nestedLine = posLine(pkg.Fset, rs.Pos())
						return false
					}
				}
			}
			return true
		})
		if nestedLine > 0 {
			return nestedLine, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Rule 6: RESOURCE_LEAK_EARLY_RETURN (CFG + Postdominators + HasPathWithout)
// ---------------------------------------------------------------------------

type resourceAcq struct {
	resObj      types.Object
	resName     string
	errObj      types.Object
	errName     string
	isHTTPResp  bool
	callName    string
	line        int
}

func detectResourceLeakEarlyReturn(fn funcInfo) []Finding {
	pkg := fn.pkg
	if pkg == nil || pkg.TypesInfo == nil || fn.decl.Body == nil {
		return nil
	}

	acqs := findResourceAcquisitions(pkg, fn.decl.Body)
	if len(acqs) == 0 {
		return nil
	}

	c := cfg.BuildGoCFG(pkg.Fset, fn.decl)
	if c == nil || len(c.Blocks) == 0 {
		return nil
	}
	pdom := cfg.Postdominators(c)

	var findings []Finding
	for _, acq := range acqs {
		acqBlkID, acqStmtIdx := findAcqCFGBlock(c, acq)
		if acqBlkID < 0 {
			continue
		}
		acqBlk := c.BlockByID(acqBlkID)

		// If cleanup (`defer res.Close()` or `res.Close()`) already happens inside
		// acqBlk AFTER the acquisition statement, all paths from acqBlk are clean.
		if blockHasCleanupAfter(acqBlk, acqStmtIdx+1, acq) {
			continue
		}

		// Determine start block(s) for leak reachability: if acqBlk ends with an
		// `err != nil` (or `err == nil`) check for this open call, skip the open-failed
		// branch where the resource was never opened.
		startBlocks := resolveSuccessStartBlocks(acqBlk, acq)
		if len(startBlocks) == 0 {
			continue
		}

		hasCleanup := func(b *cfg.Block) bool {
			if b.ID == acqBlkID {
				return blockHasCleanupAfter(b, acqStmtIdx+1, acq)
			}
			return blockHasCleanupAfter(b, 0, acq)
		}
		isLeakReturn := func(b *cfg.Block) bool {
			return b.Returns && !blockReturnsResource(b, acq)
		}

		var leakedAtLine int
		var deferBlkID int = -1
		for _, b := range c.Blocks {
			if hasCleanup(b) {
				deferBlkID = b.ID
				break
			}
		}

		for _, sb := range startBlocks {
			if cfg.HasPathWithout(c, sb, hasCleanup, isLeakReturn) {
				// Confirm with postdominators if a cleanup block exists later.
				if deferBlkID >= 0 && pdom[sb][deferBlkID] {
					continue
				}
				leakedAtLine = findFirstLeakReturnLine(c, sb, hasCleanup, isLeakReturn)
				break
			}
		}

		if leakedAtLine > 0 {
			findings = append(findings, Finding{
				RuleID:      "RESOURCE_LEAK_EARLY_RETURN",
				Category:    "resource",
				Severity:    "high",
				SymbolQName: fn.qname,
				FilePath:    fn.filePath,
				FileLine:    acq.line,
				Evidence:    fmt.Sprintf("resource `%s` acquired via %s at line %d leaks on early return at line %d without Close()", acq.resName, acq.callName, acq.line, leakedAtLine),
				Witness:     []string{fmt.Sprintf("acquired %s@%d -> early return without Close@%d", acq.resName, acq.line, leakedAtLine)},
				Provenance:  ProvenanceStatic,
			})
		}
	}
	return findings
}

func findResourceAcquisitions(pkg *packages.Package, body *ast.BlockStmt) []resourceAcq {
	var out []resourceAcq
	seenObj := make(map[types.Object]bool)

	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 {
			return true
		}
		call, ok := unwrapParens(as.Rhs[0]).(*ast.CallExpr)
		if !ok {
			return true
		}
		// Ignore type conversions and non-closer in-memory constructors.
		if tv, ok := pkg.TypesInfo.Types[call.Fun]; ok && tv.IsType() {
			return true
		}
		callName := callDisplayName(call.Fun)
		if isIgnoredCloserConstructor(callName) {
			return true
		}

		if len(as.Lhs) == 0 {
			return true
		}
		resID, ok := as.Lhs[0].(*ast.Ident)
		if !ok || resID.Name == "_" {
			return true
		}
		resObj := pkg.TypesInfo.ObjectOf(resID)
		if resObj == nil || seenObj[resObj] {
			return true
		}
		resType := pkg.TypesInfo.TypeOf(resID)
		isCloser := implementsCloser(resType)
		isHTTPResp := isHTTPResponseType(resType)
		if !isCloser && !isHTTPResp {
			return true
		}

		var errObj types.Object
		var errName string
		if len(as.Lhs) >= 2 {
			if errID, ok := as.Lhs[1].(*ast.Ident); ok && errID.Name != "_" {
				eObj := pkg.TypesInfo.ObjectOf(errID)
				if eObj != nil && typeImplementsError(eObj.Type()) {
					errObj = eObj
					errName = errID.Name
				}
			}
		}

		seenObj[resObj] = true
		out = append(out, resourceAcq{
			resObj:     resObj,
			resName:    resID.Name,
			errObj:     errObj,
			errName:    errName,
			isHTTPResp: isHTTPResp,
			callName:   callName,
			line:       posLine(pkg.Fset, as.Pos()),
		})
		return true
	})

	return out
}

func implementsCloser(t types.Type) bool {
	if t == nil {
		return false
	}
	// Require a method `Close() error` (io.Closer).
	ms := types.NewMethodSet(t)
	sel := ms.Lookup(nil, "Close")
	if sel == nil {
		if _, isPtr := t.(*types.Pointer); !isPtr {
			ms = types.NewMethodSet(types.NewPointer(t))
			sel = ms.Lookup(nil, "Close")
		}
	}
	if sel == nil {
		return false
	}
	sig, ok := sel.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	return typeImplementsError(sig.Results().At(0).Type())
}

func isHTTPResponseType(t types.Type) bool {
	if t == nil {
		return false
	}
	return strings.HasSuffix(t.String(), "net/http.Response")
}

func isIgnoredCloserConstructor(name string) bool {
	return name == "io.NopCloser" || name == "ioutil.NopCloser"
}

func callDisplayName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if p := callDisplayName(f.X); p != "" {
			return p + "." + f.Sel.Name
		}
		return f.Sel.Name
	}
	return ""
}

func findAcqCFGBlock(c *cfg.CFG, acq resourceAcq) (int, int) {
	for _, b := range c.Blocks {
		if !b.Live {
			continue
		}
		for idx, st := range b.Stmts {
			if st.Line == acq.line {
				for _, d := range st.Defs {
					if d == acq.resName {
						return b.ID, idx
					}
				}
			}
		}
	}
	return -1, -1
}

func blockHasCleanupAfter(b *cfg.Block, startIdx int, acq resourceAcq) bool {
	if b == nil || !b.Live {
		return false
	}
	targetClose := acq.resName + ".Close"
	targetBodyClose := acq.resName + ".Body.Close"
	for i := startIdx; i < len(b.Stmts); i++ {
		st := b.Stmts[i]
		for _, call := range st.Calls {
			if call == targetClose || (acq.isHTTPResp && call == targetBodyClose) {
				return true
			}
		}
		if st.HasDefer {
			for _, u := range st.Uses {
				if u == acq.resName && strings.Contains(st.Text, ".Close") {
					return true
				}
			}
		}
	}
	return blockReturnsResource(b, acq)
}

func blockReturnsResource(b *cfg.Block, acq resourceAcq) bool {
	if b == nil || !b.Returns {
		return false
	}
	for _, st := range b.Stmts {
		if !st.IsReturn {
			continue
		}
		for _, u := range st.Uses {
			if u == acq.resName {
				return true
			}
		}
	}
	return false
}

func resolveSuccessStartBlocks(acqBlk *cfg.Block, acq resourceAcq) []int {
	if acqBlk == nil {
		return nil
	}
	if acq.errName != "" && len(acqBlk.Succs) == 2 && len(acqBlk.Stmts) > 0 {
		last := acqBlk.Stmts[len(acqBlk.Stmts)-1]
		if last.Kind == "cond" {
			compact := strings.ReplaceAll(last.Text, " ", "")
			if strings.Contains(compact, acq.errName+"!=nil") || strings.Contains(compact, "nil!="+acq.errName) {
				// Succs[0] is the `if err != nil` (failure) branch; Succs[1] is continuation (success).
				return []int{acqBlk.Succs[1]}
			}
			if strings.Contains(compact, acq.errName+"==nil") || strings.Contains(compact, "nil=="+acq.errName) {
				return []int{acqBlk.Succs[0]}
			}
		}
	}
	if acqBlk.Returns {
		return []int{acqBlk.ID}
	}
	return acqBlk.Succs
}

func findFirstLeakReturnLine(c *cfg.CFG, start int, hasCleanup func(*cfg.Block) bool, isLeakReturn func(*cfg.Block) bool) int {
	visited := map[int]bool{start: true}
	queue := []int{start}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		b := c.BlockByID(id)
		if b == nil || !b.Live || hasCleanup(b) {
			continue
		}
		if isLeakReturn(b) {
			if b.EndLine > 0 {
				return b.EndLine
			}
			return b.StartLine
		}
		for _, s := range b.Succs {
			if !visited[s] {
				visited[s] = true
				queue = append(queue, s)
			}
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// Rule 7: DISCARDED_ERROR_RETURN
// ---------------------------------------------------------------------------

func detectDiscardedErrorReturn(fn funcInfo) []Finding {
	pkg := fn.pkg
	if pkg == nil || pkg.TypesInfo == nil || fn.decl.Body == nil {
		return nil
	}

	var findings []Finding
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		es, ok := n.(*ast.ExprStmt)
		if !ok {
			return true
		}
		call, ok := unwrapParens(es.X).(*ast.CallExpr)
		if !ok {
			return true
		}
		if tv, ok := pkg.TypesInfo.Types[call.Fun]; ok && tv.IsType() {
			return true
		}
		if !callReturnsError(pkg.TypesInfo.TypeOf(call)) {
			return true
		}
		if isIntentionallyIgnoredErrorCall(pkg, call) {
			return true
		}
		line := posLine(pkg.Fset, call.Pos())
		callName := callDisplayName(call.Fun)
		findings = append(findings, Finding{
			RuleID:      "DISCARDED_ERROR_RETURN",
			Category:    "logic",
			Severity:    "medium",
			SymbolQName: fn.qname,
			FilePath:    fn.filePath,
			FileLine:    line,
			Evidence:    fmt.Sprintf("call to `%s` discards returned error value", callName),
			Witness:     []string{fmt.Sprintf("discarded error from %s at %s:%d", callName, fn.qname, line)},
			Provenance:  ProvenanceCompiler,
		})
		return true
	})
	return findings
}

func callReturnsError(t types.Type) bool {
	if t == nil {
		return false
	}
	if typeImplementsError(t) {
		return true
	}
	if tup, ok := t.(*types.Tuple); ok && tup.Len() > 0 {
		last := tup.At(tup.Len() - 1)
		return typeImplementsError(last.Type())
	}
	return false
}

func isIntentionallyIgnoredErrorCall(pkg *packages.Package, call *ast.CallExpr) bool {
	fn := resolveCalledFunc(pkg, call)
	if fn != nil && fn.Pkg() != nil {
		pkgPath := fn.Pkg().Path()
		name := fn.Name()
		if pkgPath == "fmt" && (strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fprint")) {
			return true
		}
		if (pkgPath == "bytes" || pkgPath == "strings") && strings.HasPrefix(name, "Write") {
			return true
		}
		if pkgPath == "hash" && name == "Write" {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Rule 8: UNGUARDED_STATE_MUTATION (8a: missing guard check; 8b: shared cache ptr)
// ---------------------------------------------------------------------------

type stateWriteSite struct {
	fn         funcInfo
	fieldVar   *types.Var
	fieldLabel string
	line       int
	guarded    bool
	guardName  string
}

type cacheAccessorInfo struct {
	fn       funcInfo
	elemType types.Type
}

func detectUnguardedStateMutations(funcs []funcInfo) []Finding {
	var findings []Finding
	findings = append(findings, detectMissingGuardStateWrites(funcs)...)
	findings = append(findings, detectSharedCachePointerMutations(funcs)...)
	return findings
}

func detectMissingGuardStateWrites(funcs []funcInfo) []Finding {
	type siteKey struct {
		fnObj *types.Func
	}
	guardedCallers := make(map[*types.Func]bool)
	unguardedCallers := make(map[*types.Func]bool)

	var allWrites []stateWriteSite

	for _, fn := range funcs {
		if isConstructorName(fn.decl.Name.Name) {
			continue
		}
		freshVars := collectFreshAllocVars(fn.pkg, fn.decl.Body)
		sites, callees := analyzeGuardedStateWrites(fn, freshVars)
		allWrites = append(allWrites, sites...)
		for callee, wasGuarded := range callees {
			if wasGuarded {
				guardedCallers[callee] = true
			} else {
				unguardedCallers[callee] = true
			}
		}
	}

	type tracker struct {
		label     string
		guarded   []stateWriteSite
		unguarded []stateWriteSite
	}
	byField := make(map[*types.Var]*tracker)
	var order []*types.Var

	for _, w := range allWrites {
		tr := byField[w.fieldVar]
		if tr == nil {
			tr = &tracker{label: w.fieldLabel}
			byField[w.fieldVar] = tr
			order = append(order, w.fieldVar)
		}
		isGuarded := w.guarded
		if !isGuarded && w.fn.obj != nil && !w.fn.obj.Exported() && guardedCallers[w.fn.obj] && !unguardedCallers[w.fn.obj] {
			isGuarded = true
		}
		if isGuarded {
			tr.guarded = append(tr.guarded, w)
		} else {
			tr.unguarded = append(tr.unguarded, w)
		}
	}

	var findings []Finding
	for _, fv := range order {
		tr := byField[fv]
		if len(tr.guarded) == 0 || len(tr.unguarded) == 0 {
			continue
		}
		ref := tr.guarded[0]
		witness := fmt.Sprintf("%s guards %s via %s at line %d", ref.fn.qname, tr.label, ref.guardName, ref.line)
		for _, uw := range tr.unguarded {
			findings = append(findings, Finding{
				RuleID:      "UNGUARDED_STATE_MUTATION",
				Category:    "logic",
				Severity:    "high",
				SymbolQName: uw.fn.qname,
				FilePath:    uw.fn.filePath,
				FileLine:    uw.line,
				Evidence:    fmt.Sprintf("writes %s at line %d without preceding guard check (%s)", tr.label, uw.line, witness),
				Witness:     []string{witness},
				Provenance:  ProvenanceStatic,
			})
		}
	}
	return findings
}

func analyzeGuardedStateWrites(fn funcInfo, freshVars map[types.Object]bool) ([]stateWriteSite, map[*types.Func]bool) {
	var sites []stateWriteSite
	callees := make(map[*types.Func]bool)
	guardVars := make(map[types.Object]string)

	var walkStmts func(stmts []ast.Stmt, guardName string) (bool, string)
	var walkStmt func(s ast.Stmt, guardName string) (bool, string)

	recordExpr := func(node ast.Node, guardName string) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if c := resolveCalledFunc(fn.pkg, x); c != nil {
					if guardName != "" {
						callees[c] = true
					} else if _, seen := callees[c]; !seen {
						callees[c] = false
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if fw, ok := extractFieldWrite(fn, lhs, freshVars, nil, posLine(fn.pkg.Fset, lhs.Pos())); ok {
						sites = append(sites, stateWriteSite{
							fn:         fn,
							fieldVar:   fw.fieldVar,
							fieldLabel: fw.fieldLabel,
							line:       fw.line,
							guarded:    guardName != "",
							guardName:  guardName,
						})
					}
				}
			case *ast.IncDecStmt:
				if fw, ok := extractFieldWrite(fn, x.X, freshVars, nil, posLine(fn.pkg.Fset, x.Pos())); ok {
					sites = append(sites, stateWriteSite{
						fn:         fn,
						fieldVar:   fw.fieldVar,
						fieldLabel: fw.fieldLabel,
						line:       fw.line,
						guarded:    guardName != "",
						guardName:  guardName,
					})
				}
			}
			return true
		})
	}

	walkStmt = func(s ast.Stmt, guardName string) (bool, string) {
		if s == nil {
			return true, guardName
		}
		switch stmt := s.(type) {
		case *ast.BlockStmt:
			return walkStmts(stmt.List, guardName)
		case *ast.ReturnStmt:
			for _, r := range stmt.Results {
				recordExpr(r, guardName)
			}
			return false, guardName
		case *ast.AssignStmt:
			if len(stmt.Rhs) == 1 {
				if call, ok := unwrapParens(stmt.Rhs[0]).(*ast.CallExpr); ok {
					if gName := extractGuardCallName(call); gName != "" {
						for _, lhs := range stmt.Lhs {
							if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
								if obj := fn.pkg.TypesInfo.ObjectOf(id); obj != nil {
									guardVars[obj] = gName
								}
							}
						}
					}
				}
			}
			recordExpr(stmt, guardName)
			return true, guardName
		case *ast.IfStmt:
			if stmt.Init != nil {
				_, guardName = walkStmt(stmt.Init, guardName)
			}
			gCond := extractGuardFromCond(fn.pkg, stmt.Cond, guardVars)
			thenGuard := guardName
			elseGuard := guardName
			if gCond != "" {
				if isNegatedOrErrCheck(stmt.Cond) {
					// `if !check(...) { return }` -> continuation (else/after) is guarded.
					elseGuard = gCond
				} else {
					// `if check(...) { ... }` -> then-body is guarded.
					thenGuard = gCond
				}
			}
			thenSurv, thenOut := walkStmts(stmt.Body.List, thenGuard)
			var elseSurv bool
			var elseOut string
			if stmt.Else != nil {
				elseSurv, elseOut = walkStmt(stmt.Else, elseGuard)
			} else {
				elseSurv, elseOut = true, elseGuard
			}
			switch {
			case !thenSurv && !elseSurv:
				return false, guardName
			case thenSurv && !elseSurv:
				return true, thenOut
			case !thenSurv && elseSurv:
				return true, elseOut
			default:
				if thenOut != "" && elseOut != "" {
					return true, thenOut
				}
				return true, ""
			}
		case *ast.ForStmt:
			if stmt.Body != nil {
				walkStmts(stmt.Body.List, guardName)
			}
			return true, guardName
		case *ast.RangeStmt:
			if stmt.Body != nil {
				walkStmts(stmt.Body.List, guardName)
			}
			return true, guardName
		default:
			recordExpr(stmt, guardName)
			return true, guardName
		}
	}

	walkStmts = func(stmts []ast.Stmt, guardName string) (bool, string) {
		cur := guardName
		for _, s := range stmts {
			surv, next := walkStmt(s, cur)
			cur = next
			if !surv {
				return false, cur
			}
		}
		return true, cur
	}

	walkStmts(fn.decl.Body.List, "")
	return sites, callees
}

func extractGuardCallName(call *ast.CallExpr) string {
	name := callDisplayName(call.Fun)
	short := name
	if idx := strings.LastIndex(short, "."); idx >= 0 {
		short = short[idx+1:]
	}
	low := strings.ToLower(short)
	for _, prefix := range []string{"check", "verify", "validate", "require", "ensure", "assert", "authorize", "allow", "can", "has"} {
		if strings.HasPrefix(low, prefix) {
			return name
		}
	}
	return ""
}

func extractGuardFromCond(pkg *packages.Package, cond ast.Expr, guardVars map[types.Object]string) string {
	var found string
	ast.Inspect(cond, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			if g := extractGuardCallName(x); g != "" {
				found = g
				return false
			}
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[x]; obj != nil {
				if g := guardVars[obj]; g != "" {
					found = g
					return false
				}
			}
		}
		return true
	})
	return found
}

func isNegatedOrErrCheck(cond ast.Expr) bool {
	cond = unwrapParens(cond)
	if u, ok := cond.(*ast.UnaryExpr); ok && u.Op == token.NOT {
		return true
	}
	if b, ok := cond.(*ast.BinaryExpr); ok && b.Op == token.NEQ {
		return true
	}
	return false
}

// 8(b): Shared cached pointer mutation without copy.
func detectSharedCachePointerMutations(funcs []funcInfo) []Finding {
	accessors := make(map[*types.Func]cacheAccessorInfo)
	for _, fn := range funcs {
		if info, ok := identifyCacheAccessor(fn); ok && fn.obj != nil {
			accessors[fn.obj] = info
		}
	}
	if len(accessors) == 0 {
		return nil
	}

	var findings []Finding
	for _, fn := range funcs {
		if fn.decl.Body == nil || fn.pkg == nil || fn.pkg.TypesInfo == nil {
			continue
		}
		// Track local variables receiving a shared pointer from a cache accessor.
		cachedVars := make(map[types.Object]cacheAccessorInfo)
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 || len(as.Lhs) == 0 {
				return true
			}
			call, ok := unwrapParens(as.Rhs[0]).(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := resolveCalledFunc(fn.pkg, call)
			acc, isCacheAcc := accessors[callee]
			if !isCacheAcc {
				return true
			}
			if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
				if obj := fn.pkg.TypesInfo.ObjectOf(id); obj != nil {
					cachedVars[obj] = acc
				}
			}
			return true
		})

		if len(cachedVars) == 0 {
			continue
		}

		// Detect field mutations through any cached pointer variable.
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			var targets []ast.Expr
			var line int
			switch x := n.(type) {
			case *ast.AssignStmt:
				targets = x.Lhs
				line = posLine(fn.pkg.Fset, x.Pos())
			case *ast.IncDecStmt:
				targets = []ast.Expr{x.X}
				line = posLine(fn.pkg.Fset, x.Pos())
			default:
				return true
			}
			for _, lhs := range targets {
				sel, ok := unwrapParens(lhs).(*ast.SelectorExpr)
				if !ok {
					continue
				}
				rootID, ok := rootBaseIdent(sel.X)
				if !ok {
					continue
				}
				obj := fn.pkg.TypesInfo.Uses[rootID]
				acc, isCached := cachedVars[obj]
				if !isCached {
					continue
				}
				findings = append(findings, Finding{
					RuleID:      "UNGUARDED_STATE_MUTATION",
					Category:    "logic",
					Severity:    "high",
					SymbolQName: fn.qname,
					FilePath:    fn.filePath,
					FileLine:    line,
					Evidence:    fmt.Sprintf("mutates field `%s.%s` on uncloned cached pointer returned by %s", rootID.Name, sel.Sel.Name, acc.fn.qname),
					Witness:     []string{fmt.Sprintf("%s returns internal pointer without copy -> mutated at %s:%d", acc.fn.qname, fn.qname, line)},
					Provenance:  ProvenanceStatic,
				})
			}
			return true
		})
	}
	return findings
}

func identifyCacheAccessor(fn funcInfo) (cacheAccessorInfo, bool) {
	if fn.decl.Recv == nil || fn.decl.Type == nil || fn.decl.Type.Results == nil {
		return cacheAccessorInfo{}, false
	}
	if fn.decl.Type.Results.NumFields() == 0 {
		return cacheAccessorInfo{}, false
	}
	firstResType := fn.pkg.TypesInfo.TypeOf(fn.decl.Type.Results.List[0].Type)
	ptrType, ok := firstResType.(*types.Pointer)
	if !ok {
		return cacheAccessorInfo{}, false
	}
	if _, isStruct := ptrType.Elem().Underlying().(*types.Struct); !isStruct {
		return cacheAccessorInfo{}, false
	}

	// Track local variables assigned directly from indexing a receiver map/slice field.
	aliasedFromFieldIndex := make(map[types.Object]bool)
	returnsDirectIndex := false
	returnsFreshCopy := false

	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 && len(x.Lhs) >= 1 {
				if isRecvFieldIndexExpr(fn.pkg, x.Rhs[0]) {
					if id, ok := x.Lhs[0].(*ast.Ident); ok {
						if obj := fn.pkg.TypesInfo.ObjectOf(id); obj != nil {
							aliasedFromFieldIndex[obj] = true
						}
					}
				}
			}
		case *ast.ReturnStmt:
			if len(x.Results) == 0 {
				return true
			}
			res := unwrapParens(x.Results[0])
			if isFreshStructLiteral(res) {
				returnsFreshCopy = true
				return true
			}
			if isRecvFieldIndexExpr(fn.pkg, res) {
				returnsDirectIndex = true
			} else if id, ok := res.(*ast.Ident); ok {
				if obj := fn.pkg.TypesInfo.Uses[id]; obj != nil && aliasedFromFieldIndex[obj] {
					returnsDirectIndex = true
				}
			}
		}
		return true
	})

	if returnsDirectIndex && !returnsFreshCopy {
		return cacheAccessorInfo{fn: fn, elemType: ptrType.Elem()}, true
	}
	return cacheAccessorInfo{}, false
}

func isRecvFieldIndexExpr(pkg *packages.Package, e ast.Expr) bool {
	idx, ok := unwrapParens(e).(*ast.IndexExpr)
	if !ok {
		return false
	}
	sel, ok := unwrapParens(idx.X).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	selection := pkg.TypesInfo.Selections[sel]
	return selection != nil && selection.Kind() == types.FieldVal
}
