package rust

import (
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

// Deterministic Rust static rule IDs.
const (
	RuleMutexGuardHeldAcrossAwait = "MUTEX_GUARD_HELD_ACROSS_AWAIT"
	RuleUnsafeRawPtrOrBounds      = "UNSAFE_RAW_POINTER_OR_UNCHECKED_BOUNDS"
)

func runRustRules(files []*parsedRustFile, changedSet map[string]bool) []spi.DiagnosticFinding {
	var out []spi.DiagnosticFinding
	for _, pf := range files {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		fileAsyncKind := detectFileMutexMode(pf)
		for _, fn := range pf.functions {
			if fn.sym.Kind == "module" || len(fn.bodyTokens) == 0 {
				continue
			}
			out = append(out, checkMutexAcrossAwait(pf, fn, fileAsyncKind)...)
			out = append(out, checkUnsafeRawPtrAndBounds(pf, fn)...)
		}
	}
	return out
}

type mutexMode uint8

const (
	mutexModeUnknown mutexMode = iota
	mutexModeSync
	mutexModeAsyncSafe
)

func detectFileMutexMode(pf *parsedRustFile) mutexMode {
	hasAsync := false
	hasSync := false
	for _, u := range pf.rawImports {
		low := strings.ToLower(u)
		if strings.Contains(low, "tokio::sync::mutex") ||
			strings.Contains(low, "tokio::sync::rwlock") ||
			strings.Contains(low, "futures::lock::mutex") ||
			strings.Contains(low, "async_std::sync::mutex") ||
			strings.Contains(low, "async_lock::mutex") {
			hasAsync = true
		}
		if strings.Contains(low, "std::sync::mutex") ||
			strings.Contains(low, "std::sync::rwlock") ||
			strings.Contains(low, "parking_lot::mutex") ||
			strings.Contains(low, "parking_lot::rwlock") {
			hasSync = true
		}
	}
	if hasSync {
		return mutexModeSync
	}
	if hasAsync {
		return mutexModeAsyncSafe
	}
	return mutexModeUnknown
}

type activeGuard struct {
	name       string
	line       int
	scopeDepth int
	expr       string
}

func checkMutexAcrossAwait(pf *parsedRustFile, fn *rsParsedFunc, fileMode mutexMode) []spi.DiagnosticFinding {
	toks := fn.bodyTokens
	n := len(toks)
	if n == 0 {
		return nil
	}

	var findings []spi.DiagnosticFinding
	reportedAwaitLines := make(map[int]bool)

	// Track active lexical scopes and async context depths.
	var guards []activeGuard
	scopeDepth := 0
	var asyncBlockDepths []int
	if fn.isAsync {
		asyncBlockDepths = append(asyncBlockDepths, 0)
	}

	inAsync := func() bool {
		return len(asyncBlockDepths) > 0
	}

	dropScope := func(depth int) {
		kept := guards[:0]
		for _, g := range guards {
			if g.scopeDepth < depth {
				kept = append(kept, g)
			}
		}
		guards = kept
	}

	dropVarAtScope := func(name string, currentDepth int) {
		kept := guards[:0]
		dropped := false
		for _, g := range guards {
			// Drop if matching variable name and we are in the same scope as the guard
			// (unconditional drop before .await) or at a non-branching drop.
			if g.name == name && g.scopeDepth == currentDepth {
				dropped = true
				continue
			}
			kept = append(kept, g)
		}
		if !dropped {
			// Also allow dropping from enclosing scope if not inside an early-return branch?
			// Check: if currentDepth > guard.scopeDepth, only drop if it's NOT inside `if ...`
			// handled via unconditional drop heuristic; kept simple: remove by name if found.
			kept2 := kept[:0]
			for _, g := range kept {
				if g.name == name {
					continue
				}
				kept2 = append(kept2, g)
			}
			guards = kept2
			return
		}
		guards = kept
	}

	isAsyncStmtLock := func(stmtToks []rsToken) bool {
		joined := joinTokensText(stmtToks)
		if strings.Contains(joined, "tokio::sync::") ||
			strings.Contains(joined, "futures::lock::") ||
			strings.Contains(joined, "async_std::sync::") ||
			strings.Contains(joined, "async_lock::") {
			return true
		}
		if strings.Contains(joined, "std::sync::") || strings.Contains(joined, "parking_lot::") {
			return false
		}
		for _, st := range stmtToks {
			if st.kind == rsTokIdent && fn.asyncMutexVars[st.text] {
				return true
			}
		}
		return fileMode == mutexModeAsyncSafe
	}

	// Scan statements/tokens carefully.
	for i := 0; i < n; i++ {
		tok := toks[i]

		// Track async { ... } / async move { ... } blocks inside sync functions.
		if tok.text == "async" && i+1 < n {
			nextIdx := i + 1
			if toks[nextIdx].text == "move" {
				nextIdx++
			}
			if nextIdx < n && toks[nextIdx].text == "{" {
				asyncBlockDepths = append(asyncBlockDepths, scopeDepth+1)
			}
		}

		if tok.text == "{" {
			scopeDepth++
			continue
		}
		if tok.text == "}" {
			dropScope(scopeDepth)
			if len(asyncBlockDepths) > 0 && asyncBlockDepths[len(asyncBlockDepths)-1] == scopeDepth {
				asyncBlockDepths = asyncBlockDepths[:len(asyncBlockDepths)-1]
			}
			scopeDepth--
			continue
		}

		// Explicit `drop(guard)` / `std::mem::drop(guard)` / `mem::drop(guard)`
		if tok.text == "drop" && i+2 < n && toks[i+1].text == "(" {
			// Ensure it is a standalone drop call (not `foo.drop()`).
			if i == 0 || toks[i-1].text != "." {
				closeP := findMatchingBracket(toks, i+1, n, "(", ")")
				if closeP == i+3 && toks[i+2].kind == rsTokIdent {
					dropVarAtScope(toks[i+2].text, scopeDepth)
				}
			}
		}

		// Detect `let [mut] g = <expr>.lock()...;` or `if let Ok(g) = <expr>.lock()... {`
		if tok.text == "let" {
			guardName, eqIdx, bindDepth := parseLetGuardBinding(toks, i, n, scopeDepth)
			if guardName != "" && eqIdx > i {
				stmtEnd := findStmtOrBlockOpen(toks, eqIdx+1, n)
				rhs := toks[eqIdx+1 : stmtEnd]
				if hasSyncLockCall(rhs) && !isAsyncStmtLock(rhs) {
					// Check if RHS itself contains `.await` AND doesn't return guard across it?
					// If RHS awaits on the lock itself (tokio::sync::Mutex::lock().await), that's async-safe.
					if !rhsDirectlyAwaitsLock(rhs) {
						guards = append(guards, activeGuard{
							name:       guardName,
							line:       tok.line,
							scopeDepth: bindDepth,
							expr:       guardName,
						})
					}
				}
			}
		}

		// Detect `.await` while holding any sync guard OR holding an inline temporary guard on same statement.
		if tok.text == "." && i+1 < n && toks[i+1].text == "await" && inAsync() {
			awaitLine := toks[i+1].line
			if !reportedAwaitLines[awaitLine] {
				if len(guards) > 0 {
					reportedAwaitLines[awaitLine] = true
					g := guards[len(guards)-1]
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "liveness",
						RuleID:      RuleMutexGuardHeldAcrossAwait,
						Severity:    "high",
						FilePath:    pf.file.Path,
						FileLine:    awaitLine,
						Evidence: fmt.Sprintf("std::sync Mutex/RwLock guard %q acquired at line %d is still held across .await at line %d (blocks executor / risks deadlock)",
							g.name, g.line, awaitLine),
						Witness:    []string{fmt.Sprintf("acquire:%d", g.line), fmt.Sprintf("await:%d", awaitLine)},
						Provenance: spi.TierStaticFlow,
					})
				} else if hasInlineTempLockInCurrentStmt(toks, i, fn.asyncMutexVars) && fileMode != mutexModeAsyncSafe {
					reportedAwaitLines[awaitLine] = true
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "liveness",
						RuleID:      RuleMutexGuardHeldAcrossAwait,
						Severity:    "high",
						FilePath:    pf.file.Path,
						FileLine:    awaitLine,
						Evidence: fmt.Sprintf("temporary std::sync Mutex/RwLock guard in expression at line %d lives across .await",
							awaitLine),
						Witness:    []string{fmt.Sprintf("await:%d", awaitLine)},
						Provenance: spi.TierStaticFlow,
					})
				}
			}
		}
	}
	return findings
}

func parseLetGuardBinding(toks []rsToken, letIdx, end, currentDepth int) (varName string, eqIdx int, bindDepth int) {
	isIfLet := letIdx > 0 && toks[letIdx-1].text == "if"
	j := letIdx + 1
	if j < end && toks[j].text == "mut" {
		j++
	}
	if j >= end {
		return "", -1, currentDepth
	}
	if toks[j].kind == rsTokIdent && j+1 < end && (toks[j+1].text == "=" || toks[j+1].text == ":") {
		eq := findNextTopPunct(toks, j+1, end, "=")
		return toks[j].text, eq, currentDepth
	}
	// Pattern like `if let Ok(g) = mu.lock()` or `if let Some(g) = mu.try_lock()`
	if (toks[j].text == "Ok" || toks[j].text == "Some") && j+3 < end && toks[j+1].text == "(" {
		k := j + 2
		if toks[k].text == "mut" && k+1 < end {
			k++
		}
		if toks[k].kind == rsTokIdent {
			eq := findNextTopPunct(toks, k+1, end, "=")
			depth := currentDepth
			if isIfLet {
				depth = currentDepth + 1
			}
			return toks[k].text, eq, depth
		}
	}
	return "", -1, currentDepth
}

func findStmtOrBlockOpen(toks []rsToken, start, end int) int {
	depthParen, depthBracket := 0, 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthParen == 0 && depthBracket == 0 && (t == ";" || t == "{") {
			return i
		}
		switch t {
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

func hasSyncLockCall(rhs []rsToken) bool {
	for i := 0; i < len(rhs); i++ {
		if rhs[i].text == "." && i+2 < len(rhs) && rhs[i+2].text == "(" {
			m := rhs[i+1].text
			switch m {
			case "lock", "try_lock":
				return true
			case "read", "write", "try_read", "try_write":
				// RwLock::read()/write() takes 0 args; AsyncReadExt::read(&mut buf) takes >=1 arg.
				if i+3 < len(rhs) && rhs[i+3].text == ")" {
					return true
				}
			}
		}
	}
	return false
}

func rhsDirectlyAwaitsLock(rhs []rsToken) bool {
	// e.g. `mu.lock().await` -> tokio::sync::Mutex::lock returns a Future, not a MutexGuard.
	for i := 0; i+4 < len(rhs); i++ {
		if rhs[i].text == "." && (rhs[i+1].text == "lock" || rhs[i+1].text == "read" || rhs[i+1].text == "write") &&
			rhs[i+2].text == "(" && rhs[i+3].text == ")" && rhs[i+4].text == "." && i+5 < len(rhs) && rhs[i+5].text == "await" {
			return true
		}
	}
	return false
}

func hasInlineTempLockInCurrentStmt(toks []rsToken, dotAwaitIdx int, asyncMutexVars map[string]bool) bool {
	// If `.await` immediately follows `.lock()` / `.read()` / `.write()` (e.g. `mu.lock().await`),
	// it is awaiting an async mutex Future, not holding a sync MutexGuard across an await point.
	if dotAwaitIdx >= 4 &&
		toks[dotAwaitIdx-1].text == ")" &&
		toks[dotAwaitIdx-2].text == "(" &&
		toks[dotAwaitIdx-4].text == "." {
		m := toks[dotAwaitIdx-3].text
		if m == "lock" || m == "read" || m == "write" {
			return false
		}
	}
	// Walk backwards to `;`, `{`, `}` on current statement.
	start := dotAwaitIdx - 1
	for start >= 0 {
		t := toks[start].text
		if t == ";" || t == "{" || t == "}" {
			start++
			break
		}
		start--
	}
	if start < 0 {
		start = 0
	}
	stmt := toks[start:dotAwaitIdx]
	joined := joinTokensText(stmt)
	if strings.Contains(joined, "tokio::sync::") || strings.Contains(joined, "futures::lock::") {
		return false
	}
	for _, st := range stmt {
		if st.kind == rsTokIdent && asyncMutexVars[st.text] {
			return false
		}
	}
	if hasSyncLockCall(stmt) {
		return true
	}
	return false
}

// --- Rule 2: UNSAFE_RAW_POINTER_OR_UNCHECKED_BOUNDS ---

func checkUnsafeRawPtrAndBounds(pf *parsedRustFile, fn *rsParsedFunc) []spi.DiagnosticFinding {
	toks := fn.bodyTokens
	n := len(toks)
	if n == 0 {
		return nil
	}

	var findings []spi.DiagnosticFinding
	reportedLines := make(map[int]bool)

	unsafeDepth := 0
	if fn.isUnsafe {
		unsafeDepth = 1
	}
	braceDepth := 0
	var unsafeBlockStarts []int

	for i := 0; i < n; i++ {
		tok := toks[i]

		if tok.text == "unsafe" && i+1 < n && toks[i+1].text == "{" {
			unsafeBlockStarts = append(unsafeBlockStarts, braceDepth+1)
			unsafeDepth++
			continue
		}
		if tok.text == "{" {
			braceDepth++
			continue
		}
		if tok.text == "}" {
			if len(unsafeBlockStarts) > 0 && unsafeBlockStarts[len(unsafeBlockStarts)-1] == braceDepth {
				unsafeBlockStarts = unsafeBlockStarts[:len(unsafeBlockStarts)-1]
				if unsafeDepth > 0 {
					unsafeDepth--
				}
			}
			braceDepth--
			continue
		}

		if unsafeDepth <= 0 {
			continue
		}

		// 1. Unchecked slice/string operations: get_unchecked / get_unchecked_mut / from_raw_parts / from_utf8_unchecked
		if tok.kind == rsTokIdent && (tok.text == "get_unchecked" || tok.text == "get_unchecked_mut") &&
			i > 0 && toks[i-1].text == "." && i+1 < n && toks[i+1].text == "(" {
			closeP := findMatchingBracket(toks, i+1, n, "(", ")")
			idxExpr := joinTokensText(toks[i+2 : closeP])
			recv := ""
			if i >= 2 && toks[i-2].kind == rsTokIdent {
				recv = toks[i-2].text
			}
			if !hasPrecedingBoundsGuard(toks[:i], recv, idxExpr) && !reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleUnsafeRawPtrOrBounds,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("unchecked bounds access .%s(%s) inside unsafe block without preceding bounds guard", tok.text, idxExpr),
					Witness:     []string{fmt.Sprintf("unsafe_bounds:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
			continue
		}

		if tok.kind == rsTokIdent && (tok.text == "from_raw_parts" || tok.text == "from_raw_parts_mut") && i+1 < n && toks[i+1].text == "(" {
			closeP := findMatchingBracket(toks, i+1, n, "(", ")")
			args := splitTopCommaArgs(toks[i+2 : closeP])
			ptrExpr, lenExpr := "", ""
			if len(args) >= 1 {
				ptrExpr = firstIdentInSlice(args[0])
			}
			if len(args) >= 2 {
				lenExpr = joinTokensText(args[1])
			}
			hasNull := hasPrecedingNullGuard(toks[:i], ptrExpr)
			hasBounds := hasPrecedingBoundsGuard(toks[:i], "", lenExpr)
			if (!hasNull || !hasBounds) && !reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleUnsafeRawPtrOrBounds,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("std::slice::%s(%s, %s) inside unsafe block without null and length bounds verification", tok.text, ptrExpr, lenExpr),
					Witness:     []string{fmt.Sprintf("from_raw_parts:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
			continue
		}

		// 2. Raw pointer arithmetic: .add(n), .sub(n), .offset(n)
		if tok.kind == rsTokIdent && (tok.text == "add" || tok.text == "sub" || tok.text == "offset") &&
			i > 0 && toks[i-1].text == "." && i+1 < n && toks[i+1].text == "(" {
			closeP := findMatchingBracket(toks, i+1, n, "(", ")")
			offsetExpr := joinTokensText(toks[i+2 : closeP])
			ptrName := ""
			if i >= 2 && toks[i-2].kind == rsTokIdent {
				ptrName = toks[i-2].text
			}
			if !hasPrecedingBoundsGuard(toks[:i], "", offsetExpr) && !reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleUnsafeRawPtrOrBounds,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("unchecked raw pointer arithmetic %s.%s(%s) inside unsafe block without bounds guard", ptrName, tok.text, offsetExpr),
					Witness:     []string{fmt.Sprintf("ptr_arith:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
			continue
		}

		// 3. Raw pointer dereference: unary `*ptr` or `*(...)` or `ptr.read()` / `ptr.write()`
		if tok.text == "*" && isUnaryDeref(toks, i) && i+1 < n {
			ptrName := ""
			if toks[i+1].kind == rsTokIdent {
				ptrName = toks[i+1].text
			} else if toks[i+1].text == "(" {
				closeP := findMatchingBracket(toks, i+1, n, "(", ")")
				ptrName = firstIdentInSlice(toks[i+2 : closeP])
			}
			// Do not flag `*(slice.get_unchecked(...))` twice or non-pointer patterns like `*const`/`*mut`
			if ptrName != "" && ptrName != "const" && ptrName != "mut" &&
				!isGetUncheckedExpr(toks, i+1) &&
				!hasPrecedingNullGuard(toks[:i], ptrName) &&
				!reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleUnsafeRawPtrOrBounds,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("raw pointer dereference *%s inside unsafe block without preceding is_null() guard", ptrName),
					Witness:     []string{fmt.Sprintf("raw_deref:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
			continue
		}

		if tok.kind == rsTokIdent && (tok.text == "read" || tok.text == "write" || tok.text == "read_volatile" || tok.text == "write_volatile") &&
			i > 0 && toks[i-1].text == "." && i+1 < n && toks[i+1].text == "(" {
			ptrName := ""
			if i >= 2 && toks[i-2].kind == rsTokIdent {
				ptrName = toks[i-2].text
			}
			if ptrName != "" && !hasPrecedingNullGuard(toks[:i], ptrName) && !reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleUnsafeRawPtrOrBounds,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("raw pointer %s.%s() inside unsafe block without preceding is_null() guard", ptrName, tok.text),
					Witness:     []string{fmt.Sprintf("raw_ptr_op:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}
	}
	return findings
}

func isUnaryDeref(toks []rsToken, starIdx int) bool {
	if starIdx == 0 {
		return true
	}
	prev := toks[starIdx-1]
	// Type positions like `: *const T` or `as *mut T` are not dereferences.
	if starIdx+1 < len(toks) && (toks[starIdx+1].text == "const" || toks[starIdx+1].text == "mut") {
		return false
	}
	switch prev.text {
	case "{", "(", "[", ",", ";", "=", ":", "&", "!", "+", "-", "*", "/", "%", "return", "=>", "==", "!=", "<", ">", "<=", ">=", "&&", "||":
		return true
	}
	return false
}

func isGetUncheckedExpr(toks []rsToken, start int) bool {
	if start >= len(toks) {
		return false
	}
	limit := start + 8
	if limit > len(toks) {
		limit = len(toks)
	}
	for i := start; i < limit; i++ {
		if toks[i].text == "get_unchecked" || toks[i].text == "get_unchecked_mut" {
			return true
		}
		if toks[i].text == ";" || toks[i].text == "}" {
			break
		}
	}
	return false
}

func hasPrecedingNullGuard(prefix []rsToken, ptrName string) bool {
	if ptrName == "" {
		return false
	}
	for i := 0; i+2 < len(prefix); i++ {
		if prefix[i].text == ptrName && prefix[i+1].text == "." && prefix[i+2].text == "is_null" {
			// Either `!ptr.is_null()` or `if ptr.is_null() { return/Err/... }` or `assert!(!ptr.is_null())`
			if i > 0 && prefix[i-1].text == "!" {
				return true
			}
			// Check if `if ptr.is_null() { ... return ... }`
			if i >= 1 && prefix[i-1].text == "if" {
				return true
			}
		}
		if prefix[i].text == "NonNull" && i+2 < len(prefix) && prefix[i+1].text == "::" && prefix[i+2].text == "new" {
			return true
		}
	}
	return false
}

func hasPrecedingBoundsGuard(prefix []rsToken, recv, idxExpr string) bool {
	idxIdent := firstIdentInString(idxExpr)
	joined := joinTokensText(prefix)
	// Look for `if <idx> < ...` or `if <idx> >= ... { return ... }` or `assert!(<idx> < ...)` or `.len()` comparison
	if idxIdent != "" {
		if strings.Contains(joined, idxIdent+"<") ||
			strings.Contains(joined, idxIdent+"<=") ||
			strings.Contains(joined, idxIdent+">=") ||
			strings.Contains(joined, idxIdent+">") {
			if strings.Contains(joined, ".len()") || strings.Contains(joined, "len") || strings.Contains(joined, "cap") || strings.Contains(joined, "max") || strings.Contains(joined, "assert") || strings.Contains(joined, "if") {
				return true
			}
		}
	}
	if recv != "" && strings.Contains(joined, recv+".len()") {
		return true
	}
	return false
}

func splitTopCommaArgs(toks []rsToken) [][]rsToken {
	var out [][]rsToken
	depth := 0
	start := 0
	for i := 0; i <= len(toks); i++ {
		split := i == len(toks)
		if !split {
			switch toks[i].text {
			case "(", "[", "{", "<":
				depth++
			case ")", "]", "}", ">":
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
			if i > start {
				out = append(out, toks[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func firstIdentInSlice(toks []rsToken) string {
	for _, t := range toks {
		if t.kind == rsTokIdent && t.text != "mut" && t.text != "const" {
			return t.text
		}
	}
	return ""
}

func firstIdentInString(s string) string {
	for i := 0; i < len(s); i++ {
		if isIdentStart(s[i]) {
			j := i + 1
			for j < len(s) && isIdentPart(s[j]) {
				j++
			}
			return s[i:j]
		}
	}
	return ""
}
