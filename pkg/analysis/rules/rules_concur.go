package rules

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

type heldLock struct {
	key   string
	label string
	line  int
}

type lockAcqEvent struct {
	lockKey   string
	lockLabel string
	line      int
	held      []heldLock
}

type callLockEvent struct {
	callee *types.Func
	line   int
	held   []heldLock
}

type fieldWriteEvent struct {
	fn         funcInfo
	fieldVar   *types.Var
	fieldLabel string
	line       int
	held       []heldLock
}

type funcConcurrencySummary struct {
	fn          funcInfo
	lockAcqs    []lockAcqEvent
	callSites   []callLockEvent
	fieldWrites []fieldWriteEvent
}

func (a *Analyzer) checkConcurrencyRules(funcs []funcInfo) []Finding {
	summaries := make(map[*types.Func]*funcConcurrencySummary, len(funcs))
	ordered := make([]*funcConcurrencySummary, 0, len(funcs))
	for _, fn := range funcs {
		sum := analyzeFuncConcurrency(fn)
		ordered = append(ordered, sum)
		if fn.obj != nil {
			summaries[fn.obj] = sum
		}
	}

	var findings []Finding
	findings = append(findings, detectLockOrderInversions(ordered, summaries)...)
	findings = append(findings, detectUnprotectedSharedWrites(ordered, summaries)...)
	for _, fn := range funcs {
		findings = append(findings, detectGoroutineBlockingSend(fn)...)
		findings = append(findings, detectDeferUnlockInLoop(fn)...)
	}
	return findings
}

type lockSimState struct {
	held     map[string]heldLock
	deferred map[string]bool
}

func (s *lockSimState) clone() *lockSimState {
	c := &lockSimState{
		held:     make(map[string]heldLock, len(s.held)),
		deferred: make(map[string]bool, len(s.deferred)),
	}
	for k, v := range s.held {
		c.held[k] = v
	}
	for k, v := range s.deferred {
		c.deferred[k] = v
	}
	return c
}

func (s *lockSimState) heldSlice() []heldLock {
	if len(s.held) == 0 {
		return nil
	}
	out := make([]heldLock, 0, len(s.held))
	for _, h := range s.held {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].label < out[j].label
	})
	return out
}

func intersectLockStates(a, b *lockSimState) *lockSimState {
	out := &lockSimState{
		held:     make(map[string]heldLock),
		deferred: make(map[string]bool),
	}
	for k, va := range a.held {
		if _, ok := b.held[k]; ok {
			out.held[k] = va
		}
	}
	for k := range a.deferred {
		if b.deferred[k] {
			out.deferred[k] = true
		}
	}
	return out
}

func analyzeFuncConcurrency(fn funcInfo) *funcConcurrencySummary {
	sum := &funcConcurrencySummary{fn: fn}
	freshLocalVars := collectFreshAllocVars(fn.pkg, fn.decl.Body)

	state := &lockSimState{
		held:     make(map[string]heldLock),
		deferred: make(map[string]bool),
	}

	var walkStmts func(stmts []ast.Stmt, st *lockSimState) (bool, *lockSimState)
	var walkStmt func(s ast.Stmt, st *lockSimState) (bool, *lockSimState)

	inspectCallsAndWrites := func(node ast.Node, st *lockSimState) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if key, label, op := resolveLockOp(fn.pkg, x); op != "" {
					ln := posLine(fn.pkg.Fset, x.Pos())
					switch op {
					case "acq":
						sum.lockAcqs = append(sum.lockAcqs, lockAcqEvent{
							lockKey:   key,
							lockLabel: label,
							line:      ln,
							held:      st.heldSlice(),
						})
						st.held[key] = heldLock{key: key, label: label, line: ln}
					case "rel":
						delete(st.held, key)
					}
				} else if callee := resolveCalledFunc(fn.pkg, x); callee != nil {
					sum.callSites = append(sum.callSites, callLockEvent{
						callee: callee,
						line:   posLine(fn.pkg.Fset, x.Pos()),
						held:   st.heldSlice(),
					})
				}
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if fw, ok := extractFieldWrite(fn, lhs, freshLocalVars, st.heldSlice(), posLine(fn.pkg.Fset, lhs.Pos())); ok {
						sum.fieldWrites = append(sum.fieldWrites, fw)
					}
				}
			case *ast.IncDecStmt:
				if fw, ok := extractFieldWrite(fn, x.X, freshLocalVars, st.heldSlice(), posLine(fn.pkg.Fset, x.Pos())); ok {
					sum.fieldWrites = append(sum.fieldWrites, fw)
				}
			}
			return true
		})
	}

	walkStmt = func(s ast.Stmt, st *lockSimState) (bool, *lockSimState) {
		if s == nil {
			return true, st
		}
		switch stmt := s.(type) {
		case *ast.BlockStmt:
			return walkStmts(stmt.List, st)

		case *ast.ReturnStmt:
			for _, res := range stmt.Results {
				inspectCallsAndWrites(res, st)
			}
			return false, st

		case *ast.DeferStmt:
			if stmt.Call != nil {
				if key, _, op := resolveLockOp(fn.pkg, stmt.Call); op == "rel" {
					st.deferred[key] = true
					return true, st
				}
				inspectCallsAndWrites(stmt.Call, st)
			}
			return true, st

		case *ast.IfStmt:
			if stmt.Init != nil {
				_, st = walkStmt(stmt.Init, st)
			}
			inspectCallsAndWrites(stmt.Cond, st)
			thenSurv, thenSt := walkStmts(stmt.Body.List, st.clone())
			var elseSurv bool
			var elseSt *lockSimState
			if stmt.Else != nil {
				elseSurv, elseSt = walkStmt(stmt.Else, st.clone())
			} else {
				elseSurv, elseSt = true, st.clone()
			}
			switch {
			case !thenSurv && !elseSurv:
				return false, st
			case thenSurv && !elseSurv:
				return true, thenSt
			case !thenSurv && elseSurv:
				return true, elseSt
			default:
				return true, intersectLockStates(thenSt, elseSt)
			}

		case *ast.ForStmt:
			if stmt.Init != nil {
				_, st = walkStmt(stmt.Init, st)
			}
			inspectCallsAndWrites(stmt.Cond, st)
			if stmt.Body != nil {
				walkStmts(stmt.Body.List, st.clone())
			}
			if stmt.Post != nil {
				inspectCallsAndWrites(stmt.Post, st)
			}
			return true, st

		case *ast.RangeStmt:
			inspectCallsAndWrites(stmt.X, st)
			if stmt.Body != nil {
				walkStmts(stmt.Body.List, st.clone())
			}
			return true, st

		case *ast.SwitchStmt:
			if stmt.Init != nil {
				_, st = walkStmt(stmt.Init, st)
			}
			inspectCallsAndWrites(stmt.Tag, st)
			if stmt.Body != nil {
				for _, c := range stmt.Body.List {
					if cc, ok := c.(*ast.CaseClause); ok {
						walkStmts(cc.Body, st.clone())
					}
				}
			}
			return true, st

		case *ast.TypeSwitchStmt:
			if stmt.Init != nil {
				_, st = walkStmt(stmt.Init, st)
			}
			if stmt.Body != nil {
				for _, c := range stmt.Body.List {
					if cc, ok := c.(*ast.CaseClause); ok {
						walkStmts(cc.Body, st.clone())
					}
				}
			}
			return true, st

		case *ast.SelectStmt:
			if stmt.Body != nil {
				for _, c := range stmt.Body.List {
					if cc, ok := c.(*ast.CommClause); ok {
						walkStmts(cc.Body, st.clone())
					}
				}
			}
			return true, st

		case *ast.BranchStmt:
			if stmt.Tok == token.BREAK || stmt.Tok == token.CONTINUE || stmt.Tok == token.GOTO {
				return false, st
			}
			return true, st

		default:
			inspectCallsAndWrites(stmt, st)
			return true, st
		}
	}

	walkStmts = func(stmts []ast.Stmt, st *lockSimState) (bool, *lockSimState) {
		cur := st
		for _, s := range stmts {
			surv, next := walkStmt(s, cur)
			cur = next
			if !surv {
				return false, cur
			}
		}
		return true, cur
	}

	walkStmts(fn.decl.Body.List, state)
	return sum
}

func collectFreshAllocVars(pkg *packages.Package, body *ast.BlockStmt) map[types.Object]bool {
	fresh := make(map[types.Object]bool)
	if pkg == nil || pkg.TypesInfo == nil || body == nil {
		return fresh
	}
	ast.Inspect(body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE {
			return true
		}
		for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
			id, ok := as.Lhs[i].(*ast.Ident)
			if !ok {
				continue
			}
			if isFreshStructLiteral(as.Rhs[i]) {
				if obj := pkg.TypesInfo.Defs[id]; obj != nil {
					fresh[obj] = true
				}
			}
		}
		return true
	})
	return fresh
}

func isFreshStructLiteral(e ast.Expr) bool {
	e = unwrapParens(e)
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = unwrapParens(u.X)
	}
	_, ok := e.(*ast.CompositeLit)
	return ok
}

func extractFieldWrite(fn funcInfo, lhs ast.Expr, freshVars map[types.Object]bool, held []heldLock, line int) (fieldWriteEvent, bool) {
	lhs = unwrapParens(lhs)
	// Strip map/slice index on LHS (`l.entries[k] = v` writes field `entries`).
	for {
		if idx, ok := lhs.(*ast.IndexExpr); ok {
			lhs = unwrapParens(idx.X)
			continue
		}
		break
	}
	sel, ok := lhs.(*ast.SelectorExpr)
	if !ok {
		return fieldWriteEvent{}, false
	}

	// Skip fresh local struct literals.
	if rootID, ok := rootBaseIdent(sel.X); ok {
		if obj := fn.pkg.TypesInfo.Uses[rootID]; obj != nil && freshVars[obj] {
			return fieldWriteEvent{}, false
		}
	}

	selection := fn.pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.FieldVal {
		return fieldWriteEvent{}, false
	}
	fieldVar, ok := selection.Obj().(*types.Var)
	if !ok || !fieldVar.IsField() {
		return fieldWriteEvent{}, false
	}

	// Skip mutex and atomic fields themselves.
	ftStr := fieldVar.Type().String()
	if strings.Contains(ftStr, "sync.Mutex") || strings.Contains(ftStr, "sync.RWMutex") || strings.Contains(ftStr, "sync/atomic.") {
		return fieldWriteEvent{}, false
	}

	ownerName := shortTypeName(selection.Recv())
	label := fieldVar.Name()
	if ownerName != "" {
		label = ownerName + "." + fieldVar.Name()
	}

	return fieldWriteEvent{
		fn:         fn,
		fieldVar:   fieldVar,
		fieldLabel: label,
		line:       line,
		held:       held,
	}, true
}

func rootBaseIdent(e ast.Expr) (*ast.Ident, bool) {
	for {
		switch v := e.(type) {
		case *ast.Ident:
			return v, true
		case *ast.SelectorExpr:
			e = v.X
		case *ast.ParenExpr:
			e = v.X
		default:
			return nil, false
		}
	}
}

func resolveLockOp(pkg *packages.Package, call *ast.CallExpr) (lockKey string, lockLabel string, op string) {
	if pkg == nil || pkg.TypesInfo == nil || call == nil {
		return "", "", ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", "", ""
	}
	switch sel.Sel.Name {
	case "Lock", "RLock":
		op = "acq"
	case "Unlock", "RUnlock":
		op = "rel"
	default:
		return "", "", ""
	}

	recvType := pkg.TypesInfo.TypeOf(sel.X)
	if !isMutexLikeType(recvType, sel.Sel.Name) {
		return "", "", ""
	}

	switch rx := unwrapParens(sel.X).(type) {
	case *ast.SelectorExpr:
		if s := pkg.TypesInfo.Selections[rx]; s != nil {
			if fieldVar, ok := s.Obj().(*types.Var); ok {
				owner := shortTypeName(s.Recv())
				label := fieldVar.Name()
				if owner != "" {
					label = owner + "." + fieldVar.Name()
				}
				return fmt.Sprintf("field:%p", fieldVar), label, op
			}
		}
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[rx]; obj != nil {
			// Check if rx is a struct embedding sync.Mutex directly (`l.Lock()`).
			if s := pkg.TypesInfo.Selections[sel]; s != nil && len(s.Index()) > 1 {
				return fmt.Sprintf("type:%s.%s", shortTypeName(recvType), "Mutex"), shortTypeName(recvType) + ".Mutex", op
			}
			return fmt.Sprintf("var:%p", obj), obj.Name(), op
		}
	}
	return "", "", ""
}

func isMutexLikeType(t types.Type, methodName string) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := t.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
		pkgPath := named.Obj().Pkg().Path()
		name := named.Obj().Name()
		if pkgPath == "sync" && (name == "Mutex" || name == "RWMutex") {
			return true
		}
	}
	// Embedded mutex or custom Locker: verify zero-arg zero-result method exists.
	ms := types.NewMethodSet(types.NewPointer(t))
	if sel := ms.Lookup(nil, methodName); sel != nil {
		if sig, ok := sel.Type().(*types.Signature); ok {
			if sig.Params().Len() == 0 && sig.Results().Len() == 0 {
				// Check if it has a matching Unlock or is sync.Locker.
				if strings.HasSuffix(methodName, "Lock") {
					return ms.Lookup(nil, strings.Replace(methodName, "Lock", "Unlock", 1)) != nil
				}
				return true
			}
		}
	}
	return false
}

type lockOrderEdge struct {
	fromKey   string
	fromLabel string
	toKey     string
	toLabel   string
	fn        funcInfo
	line      int
	witness   string
}

type transitiveLockAcq struct {
	key   string
	label string
	chain string
}

func detectLockOrderInversions(ordered []*funcConcurrencySummary, summaries map[*types.Func]*funcConcurrencySummary) []Finding {
	// Precompute transitive lock acquisitions per function.
	memo := make(map[*types.Func][]transitiveLockAcq)
	var getTransitive func(fn *types.Func, visiting map[*types.Func]bool) []transitiveLockAcq
	getTransitive = func(fn *types.Func, visiting map[*types.Func]bool) []transitiveLockAcq {
		if fn == nil {
			return nil
		}
		if cached, ok := memo[fn]; ok {
			return cached
		}
		if visiting[fn] {
			return nil
		}
		visiting[fn] = true
		defer delete(visiting, fn)

		sum := summaries[fn]
		if sum == nil {
			return nil
		}
		seen := make(map[string]bool)
		var res []transitiveLockAcq
		for _, acq := range sum.lockAcqs {
			if !seen[acq.lockKey] {
				seen[acq.lockKey] = true
				res = append(res, transitiveLockAcq{
					key:   acq.lockKey,
					label: acq.lockLabel,
					chain: fmt.Sprintf("%s acquires %s@%d", fn.Name(), acq.lockLabel, acq.line),
				})
			}
		}
		for _, cs := range sum.callSites {
			for _, sub := range getTransitive(cs.callee, visiting) {
				if !seen[sub.key] {
					seen[sub.key] = true
					res = append(res, transitiveLockAcq{
						key:   sub.key,
						label: sub.label,
						chain: fmt.Sprintf("calls %s@%d -> %s", cs.callee.Name(), cs.line, sub.chain),
					})
				}
			}
		}
		memo[fn] = res
		return res
	}

	graph := make(map[string][]lockOrderEdge)
	edgeSeen := make(map[string]bool)
	addEdge := func(e lockOrderEdge) {
		if e.fromKey == e.toKey {
			return
		}
		sig := fmt.Sprintf("%s->%s@%s:%d", e.fromKey, e.toKey, e.fn.qname, e.line)
		if edgeSeen[sig] {
			return
		}
		edgeSeen[sig] = true
		graph[e.fromKey] = append(graph[e.fromKey], e)
	}

	for _, sum := range ordered {
		for _, acq := range sum.lockAcqs {
			for _, h := range acq.held {
				addEdge(lockOrderEdge{
					fromKey:   h.key,
					fromLabel: h.label,
					toKey:     acq.lockKey,
					toLabel:   acq.lockLabel,
					fn:        sum.fn,
					line:      acq.line,
					witness:   fmt.Sprintf("%s holds %s@%d -> acquires %s@%d", sum.fn.qname, h.label, h.line, acq.lockLabel, acq.line),
				})
			}
		}
		for _, cs := range sum.callSites {
			if len(cs.held) == 0 {
				continue
			}
			calleeLocks := getTransitive(cs.callee, make(map[*types.Func]bool))
			for _, h := range cs.held {
				for _, cl := range calleeLocks {
					addEdge(lockOrderEdge{
						fromKey:   h.key,
						fromLabel: h.label,
						toKey:     cl.key,
						toLabel:   cl.label,
						fn:        sum.fn,
						line:      cs.line,
						witness:   fmt.Sprintf("%s holds %s@%d -> %s", sum.fn.qname, h.label, h.line, cl.chain),
					})
				}
			}
		}
	}

	// Deterministic node ordering for cycle detection.
	nodes := make([]string, 0, len(graph))
	for k := range graph {
		nodes = append(nodes, k)
	}
	sort.Strings(nodes)

	var findings []Finding
	emittedCycles := make(map[string]bool)

	for _, start := range nodes {
		var path []lockOrderEdge
		onPath := map[string]bool{start: true}

		var dfs func(cur string)
		dfs = func(cur string) {
			edges := graph[cur]
			for _, e := range edges {
				if e.toKey == start {
					cycle := append(append([]lockOrderEdge{}, path...), e)
					canon := canonicalCycleKey(cycle)
					if !emittedCycles[canon] {
						emittedCycles[canon] = true
						findings = append(findings, buildCycleFinding(cycle))
					}
					continue
				}
				if !onPath[e.toKey] && len(path) < 8 && e.toKey > start {
					onPath[e.toKey] = true
					path = append(path, e)
					dfs(e.toKey)
					path = path[:len(path)-1]
					delete(onPath, e.toKey)
				}
			}
		}
		dfs(start)
	}

	return findings
}

func canonicalCycleKey(cycle []lockOrderEdge) string {
	keys := make([]string, len(cycle))
	for i, e := range cycle {
		keys[i] = e.fromKey + "->" + e.toKey
	}
	sort.Strings(keys)
	return strings.Join(keys, "|")
}

func buildCycleFinding(cycle []lockOrderEdge) Finding {
	anchor := cycle[0]
	for _, e := range cycle[1:] {
		if e.fn.filePath < anchor.fn.filePath || (e.fn.filePath == anchor.fn.filePath && e.line < anchor.line) {
			anchor = e
		}
	}
	labels := make([]string, 0, len(cycle)+1)
	witness := make([]string, 0, len(cycle))
	for _, e := range cycle {
		labels = append(labels, e.fromLabel)
		witness = append(witness, e.witness)
	}
	labels = append(labels, cycle[0].fromLabel)

	return Finding{
		RuleID:      "LOCK_ORDER_INVERSION",
		Category:    "liveness",
		Severity:    "high",
		SymbolQName: anchor.fn.qname,
		FilePath:    anchor.fn.filePath,
		FileLine:    anchor.line,
		Evidence:    fmt.Sprintf("lock order inversion cycle (%s): %s", strings.Join(labels, " -> "), strings.Join(witness, "; ")),
		Witness:     witness,
		Provenance:  ProvenanceStatic,
	}
}

func detectUnprotectedSharedWrites(ordered []*funcConcurrencySummary, summaries map[*types.Func]*funcConcurrencySummary) []Finding {
	// Build caller map to recognize unexported *Locked helpers called exclusively under lock.
	callersByFunc := make(map[*types.Func][]callLockEvent)
	for _, sum := range ordered {
		for _, cs := range sum.callSites {
			callersByFunc[cs.callee] = append(callersByFunc[cs.callee], cs)
		}
	}

	allCallersHoldLock := func(fn *types.Func) bool {
		if fn == nil || fn.Exported() {
			return false
		}
		callers := callersByFunc[fn]
		if len(callers) == 0 {
			return false
		}
		for _, c := range callers {
			if len(c.held) == 0 {
				return false
			}
		}
		return true
	}

	type fieldTracker struct {
		label       string
		protected   []fieldWriteEvent
		unprotected []fieldWriteEvent
	}
	byField := make(map[*types.Var]*fieldTracker)
	var fieldOrder []*types.Var

	for _, sum := range ordered {
		if isConstructorName(sum.fn.decl.Name.Name) {
			continue
		}
		// Only inspect methods on a struct type (shared state via receiver).
		if sum.fn.decl.Recv == nil {
			continue
		}
		for _, fw := range sum.fieldWrites {
			tr := byField[fw.fieldVar]
			if tr == nil {
				tr = &fieldTracker{label: fw.fieldLabel}
				byField[fw.fieldVar] = tr
				fieldOrder = append(fieldOrder, fw.fieldVar)
			}
			if len(fw.held) > 0 || allCallersHoldLock(sum.fn.obj) {
				tr.protected = append(tr.protected, fw)
			} else {
				tr.unprotected = append(tr.unprotected, fw)
			}
		}
	}

	var findings []Finding
	for _, fv := range fieldOrder {
		tr := byField[fv]
		if len(tr.protected) == 0 || len(tr.unprotected) == 0 {
			continue
		}
		prot := tr.protected[0]
		lockNames := make([]string, 0, len(prot.held))
		for _, h := range prot.held {
			lockNames = append(lockNames, h.label)
		}
		if len(lockNames) == 0 {
			lockNames = append(lockNames, "caller-held lock")
		}
		witnessStr := fmt.Sprintf("%s writes %s at line %d under %s", prot.fn.qname, tr.label, prot.line, strings.Join(lockNames, ","))

		for _, uw := range tr.unprotected {
			findings = append(findings, Finding{
				RuleID:      "UNPROTECTED_SHARED_WRITE",
				Category:    "safety",
				Severity:    "high",
				SymbolQName: uw.fn.qname,
				FilePath:    uw.fn.filePath,
				FileLine:    uw.line,
				Evidence:    fmt.Sprintf("writes %s without holding protecting mutex (%s)", tr.label, witnessStr),
				Witness:     []string{witnessStr},
				Provenance:  ProvenanceStatic,
			})
		}
	}
	return findings
}

func detectGoroutineBlockingSend(fn funcInfo) []Finding {
	// Track locally allocated buffered channels (cap >= 1) in the enclosing function.
	bufferedChans := collectBufferedChanVars(fn.pkg, fn.decl.Body)

	var findings []Finding
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		gs, ok := n.(*ast.GoStmt)
		if !ok || gs.Call == nil {
			return true
		}
		fl, ok := gs.Call.Fun.(*ast.FuncLit)
		if !ok || fl.Body == nil {
			return true
		}
		// Inspect the goroutine body for blocking sends without cancellation select.
		localBuffered := collectBufferedChanVars(fn.pkg, fl.Body)
		for k, v := range bufferedChans {
			localBuffered[k] = v
		}
		sends := findUnguardedSendsInFuncLit(fn.pkg, fl.Body, localBuffered)
		for _, sendStmt := range sends {
			line := posLine(fn.pkg.Fset, sendStmt.Pos())
			findings = append(findings, Finding{
				RuleID:      "GOROUTINE_BLOCKING_SEND_NO_CANCEL",
				Category:    "liveness",
				Severity:    "high",
				SymbolQName: fn.qname,
				FilePath:    fn.filePath,
				FileLine:    line,
				Evidence:    fmt.Sprintf("goroutine performs blocking channel send at line %d without cancellation/timeout select", line),
				Witness:     []string{fmt.Sprintf("go func at line %d -> send at line %d", posLine(fn.pkg.Fset, gs.Pos()), line)},
				Provenance:  ProvenanceAST,
			})
		}
		return true
	})
	return findings
}

func collectBufferedChanVars(pkg *packages.Package, body *ast.BlockStmt) map[types.Object]bool {
	out := make(map[types.Object]bool)
	if pkg == nil || pkg.TypesInfo == nil || body == nil {
		return out
	}
	ast.Inspect(body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
			id, ok := as.Lhs[i].(*ast.Ident)
			if !ok {
				continue
			}
			call, ok := as.Rhs[i].(*ast.CallExpr)
			if !ok {
				continue
			}
			funID, ok := call.Fun.(*ast.Ident)
			if !ok || funID.Name != "make" || len(call.Args) < 2 {
				continue
			}
			if _, isChan := call.Args[0].(*ast.ChanType); !isChan {
				continue
			}
			if tv, ok := pkg.TypesInfo.Types[call.Args[1]]; ok && tv.Value != nil {
				if v, ok := constant.Int64Val(tv.Value); ok && v >= 1 {
					if obj := pkg.TypesInfo.ObjectOf(id); obj != nil {
						out[obj] = true
					}
				}
			}
		}
		return true
	})
	return out
}

func findUnguardedSendsInFuncLit(pkg *packages.Package, body *ast.BlockStmt, buffered map[types.Object]bool) []*ast.SendStmt {
	var unguarded []*ast.SendStmt

	var walk func(node ast.Node, inLoop bool, guardedSelect bool)
	walk = func(node ast.Node, inLoop bool, guardedSelect bool) {
		if node == nil {
			return
		}
		switch x := node.(type) {
		case *ast.FuncLit:
			return
		case *ast.ForStmt:
			if x.Body != nil {
				walk(x.Body, true, false)
			}
			return
		case *ast.RangeStmt:
			if x.Body != nil {
				walk(x.Body, true, false)
			}
			return
		case *ast.SelectStmt:
			hasCancel := selectHasCancelOrDefaultArm(x)
			if x.Body != nil {
				for _, c := range x.Body.List {
					cc, ok := c.(*ast.CommClause)
					if !ok {
						continue
					}
					if cc.Comm != nil {
						walk(cc.Comm, inLoop, hasCancel)
					}
					for _, s := range cc.Body {
						walk(s, inLoop, false)
					}
				}
			}
			return
		case *ast.SendStmt:
			if guardedSelect {
				return
			}
			if !inLoop {
				if id, ok := unwrapParens(x.Chan).(*ast.Ident); ok {
					if obj := pkg.TypesInfo.Uses[id]; obj != nil && buffered[obj] {
						return
					}
				}
			}
			unguarded = append(unguarded, x)
			return
		case *ast.BlockStmt:
			for _, s := range x.List {
				walk(s, inLoop, guardedSelect)
			}
			return
		}

		ast.Inspect(node, func(sub ast.Node) bool {
			if sub == node {
				return true
			}
			switch sub.(type) {
			case *ast.FuncLit, *ast.ForStmt, *ast.RangeStmt, *ast.SelectStmt, *ast.SendStmt, *ast.BlockStmt:
				walk(sub, inLoop, guardedSelect)
				return false
			}
			return true
		})
	}

	walk(body, false, false)
	return unguarded
}

func selectHasCancelOrDefaultArm(sel *ast.SelectStmt) bool {
	if sel == nil || sel.Body == nil {
		return false
	}
	for _, c := range sel.Body.List {
		cc, ok := c.(*ast.CommClause)
		if !ok {
			continue
		}
		if cc.Comm == nil {
			// `default:` arm prevents blocking
			return true
		}
		// Inspect the comm statement for cancellation / timeout channel receive.
		foundCancel := false
		ast.Inspect(cc.Comm, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok {
					name := strings.ToLower(s.Sel.Name)
					if name == "done" || name == "after" || name == "newtimer" || name == "tick" {
						foundCancel = true
						return false
					}
				}
			case *ast.SelectorExpr:
				name := strings.ToLower(x.Sel.Name)
				if name == "done" || name == "quit" || name == "stop" || name == "cancel" || name == "closed" || name == "shutdown" {
					foundCancel = true
					return false
				}
			case *ast.Ident:
				name := strings.ToLower(x.Name)
				if strings.Contains(name, "done") || strings.Contains(name, "quit") || strings.Contains(name, "stop") || strings.Contains(name, "cancel") {
					foundCancel = true
					return false
				}
			}
			return true
		})
		if foundCancel {
			return true
		}
	}
	return false
}

func detectDeferUnlockInLoop(fn funcInfo) []Finding {
	var findings []Finding

	var walk func(n ast.Node, inLoop bool)
	walk = func(n ast.Node, inLoop bool) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			// A closure inside a loop has its own defer lifetime; reset inLoop.
			if x.Body != nil {
				walk(x.Body, false)
			}
			return
		case *ast.ForStmt:
			if x.Body != nil {
				walk(x.Body, true)
			}
			return
		case *ast.RangeStmt:
			if x.Body != nil {
				walk(x.Body, true)
			}
			return
		case *ast.DeferStmt:
			if !inLoop || x.Call == nil {
				return
			}
			_, lockLabel, op := resolveLockOp(fn.pkg, x.Call)
			isCloser := false
			if op != "rel" {
				if sel, ok := x.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" {
					isCloser = true
					lockLabel = sel.Sel.Name
				}
			}
			if op == "rel" || isCloser {
				line := posLine(fn.pkg.Fset, x.Pos())
				findings = append(findings, Finding{
					RuleID:      "DEFER_UNLOCK_IN_LOOP",
					Category:    "liveness",
					Severity:    "high",
					SymbolQName: fn.qname,
					FilePath:    fn.filePath,
					FileLine:    line,
					Evidence:    fmt.Sprintf("defer %s inside loop body at line %d defers release until enclosing function returns", lockLabel, line),
					Witness:     []string{fmt.Sprintf("defer at %s:%d inside loop", fn.qname, line)},
					Provenance:  ProvenanceAST,
				})
			}
			return
		}

		ast.Inspect(n, func(sub ast.Node) bool {
			if sub == n {
				return true
			}
			switch sub.(type) {
			case *ast.FuncLit, *ast.ForStmt, *ast.RangeStmt, *ast.DeferStmt:
				walk(sub, inLoop)
				return false
			}
			return true
		})
	}

	walk(fn.decl.Body, false)
	return findings
}
