package cc

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

// Deterministic C and C++ rule IDs.
const (
	RuleGotoCleanupResourceLeak       = "GOTO_CLEANUP_RESOURCE_LEAK"
	RuleBufferOverflowOrUAF           = "BUFFER_OVERFLOW_OR_UAF"
	RuleCPPRaiiLockScopeOrABBA        = "CPP_RAII_LOCK_SCOPE_OR_ABBA"
	RuleCPPDanglingViewOrUseAfterMove = "CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE"
)

var (
	cAllocAssignRe    = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:\([^)]+\)\s*)?(malloc|calloc|realloc|strdup|open|fopen|socket)\s*\(`)
	cFreeCallRe       = regexp.MustCompile(`\bfree\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`)
	cCloseCallRe      = regexp.MustCompile(`\b(?:close|fclose)\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`)
	cLabelRe          = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*:`)
	cFixedArrayRe     = regexp.MustCompile(`\b(?:char|uint8_t|unsigned\s+char|int8_t|byte)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\[\s*(\d+)\s*\]`)
	cUnsafeStrFuncRe  = regexp.MustCompile(`\b(gets|strcpy|strcat|sprintf|vsprintf)\s*\(`)
	cMemcpyCallRe     = regexp.MustCompile(`\b(memcpy|memmove)\s*\(\s*([^,]+),\s*([^,]+),\s*([^)]+)\)`)
	cppUnnamedRaiiRe  = regexp.MustCompile(`std::(?:lock_guard|unique_lock|shared_lock|scoped_lock)\s*(?:<[^>]+>)?\s*\([^)]+\)\s*;`)
	cppScopedLockRe   = regexp.MustCompile(`std::(?:scoped_lock|lock)\s*(?:<[^>]+>)?\s*(?:[A-Za-z_][A-Za-z0-9_]*)?\s*\(`)
	cppAddrOrderRe    = regexp.MustCompile(`&\s*([A-Za-z_][A-Za-z0-9_]*)\s*[<>]=?\s*&\s*([A-Za-z_][A-Za-z0-9_]*)`)
	cppLocalStringRe  = regexp.MustCompile(`^(?:const\s+)?std::string\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	cppLocalViewAlias = regexp.MustCompile(`^(?:const\s+)?std::string_view\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*([A-Za-z_][A-Za-z0-9_]*)`)
	cppMoveRe         = regexp.MustCompile(`std::move\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)`)
)

func runCCRules(parsedList []*parsedCCFile, changedSet map[string]bool) []spi.DiagnosticFinding {
	var findings []spi.DiagnosticFinding

	// Collect per-function lock acquisition sequences across the project for AB-BA detection.
	type lockSeqEntry struct {
		pf  *parsedCCFile
		fn  *ccParsedFunc
		seq []ccLockOp
	}
	var allLockSeqs []lockSeqEntry

	for _, pf := range parsedList {
		for _, fn := range pf.functions {
			if fn.isDeclOnly || fn.sanitized == "" {
				continue
			}
			if len(fn.lockAcqs) >= 2 {
				allLockSeqs = append(allLockSeqs, lockSeqEntry{pf: pf, fn: fn, seq: fn.lockAcqs})
			}
			if len(changedSet) > 0 && !changedSet[pf.relPath] {
				continue
			}
			findings = append(findings, checkGotoCleanupLeak(pf, fn)...)
			findings = append(findings, checkBufferOverflowOrUAF(pf, fn)...)
			if pf.lang == "cpp" || strings.Contains(fn.sanitized, "std::") {
				findings = append(findings, checkCPPRaiiAndSelfABBA(pf, fn)...)
				findings = append(findings, checkCPPDanglingViewOrUseAfterMove(pf, fn)...)
			}
		}
	}

	// Cross-function AB-BA lock order inversion check.
	type pairKey struct {
		a, b string
	}
	pairOrder := make(map[pairKey]lockSeqEntry)
	for _, ent := range allLockSeqs {
		if cppScopedLockRe.MatchString(ent.fn.sanitized) || cppAddrOrderRe.MatchString(ent.fn.sanitized) {
			continue
		}
		for i := 0; i < len(ent.seq); i++ {
			for j := i + 1; j < len(ent.seq); j++ {
				la := canonicalLockKey(ent.fn, ent.seq[i])
				lb := canonicalLockKey(ent.fn, ent.seq[j])
				if la == "" || lb == "" || la == lb {
					continue
				}
				if rev, ok := pairOrder[pairKey{a: lb, b: la}]; ok && rev.fn.sym.SymbolID != ent.fn.sym.SymbolID {
					if len(changedSet) == 0 || changedSet[ent.pf.relPath] {
						findings = append(findings, spi.DiagnosticFinding{
							SymbolID:    ent.fn.sym.SymbolID,
							SymbolQName: ent.fn.sym.QualifiedName,
							Category:    "liveness",
							RuleID:      RuleCPPRaiiLockScopeOrABBA,
							Severity:    "high",
							FilePath:    ent.pf.relPath,
							FileLine:    ent.seq[j].line,
							Evidence:    fmt.Sprintf("LOCK_ORDER_INVERSION: acquires %s then %s (reverse order in %s)", la, lb, rev.fn.sym.QualifiedName),
							Witness:     []string{ent.fn.sym.SymbolID, rev.fn.sym.SymbolID, la, lb},
							Provenance:  spi.TierStaticFlow,
						})
					}
				} else {
					pairOrder[pairKey{a: la, b: lb}] = ent
				}
			}
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].FilePath != findings[j].FilePath {
			return findings[i].FilePath < findings[j].FilePath
		}
		if findings[i].FileLine != findings[j].FileLine {
			return findings[i].FileLine < findings[j].FileLine
		}
		return findings[i].RuleID < findings[j].RuleID
	})
	return dedupFindings(findings)
}

func checkGotoCleanupLeak(pf *parsedCCFile, fn *ccParsedFunc) []spi.DiagnosticFinding {
	lines := strings.Split(fn.sanitized, "\n")
	hasCleanupLabel := false
	cleanupLabelLine := 1 << 30
	hasAnyRelease := len(fn.lockRels) > 0 || cFreeCallRe.MatchString(fn.sanitized) || cCloseCallRe.MatchString(fn.sanitized)

	for i, l := range lines {
		trim := strings.TrimSpace(l)
		if m := cLabelRe.FindStringSubmatch(trim); len(m) == 2 {
			lbl := strings.ToLower(m[1])
			if lbl == "cleanup" || lbl == "err" || lbl == "error" || lbl == "out" || lbl == "fail" || lbl == "unlock" || strings.HasPrefix(lbl, "err_") {
				hasCleanupLabel = true
				if i < cleanupLabelLine {
					cleanupLabelLine = i
				}
			}
		}
	}
	if !hasCleanupLabel && !hasAnyRelease {
		return nil
	}

	heldAllocs := make(map[string]int) // var -> line
	heldLocks := make(map[string]int)  // expr -> line
	var findings []spi.DiagnosticFinding

	for idx, rawLine := range lines {
		lineNo := fn.bodyLine + idx
		if idx >= cleanupLabelLine {
			break // Inside cleanup block itself.
		}
		trim := strings.TrimSpace(rawLine)
		if trim == "" {
			continue
		}

		// Track resource acquisitions.
		if m := cAllocAssignRe.FindStringSubmatch(trim); len(m) == 3 {
			heldAllocs[m[1]] = lineNo
		}
		for _, lq := range fn.lockAcqs {
			if lq.line == lineNo {
				heldLocks[lq.expr] = lineNo
			}
		}

		// Track inline releases before any return on the same or subsequent lines.
		for _, fm := range cFreeCallRe.FindAllStringSubmatch(trim, -1) {
			delete(heldAllocs, fm[1])
		}
		for _, cm := range cCloseCallRe.FindAllStringSubmatch(trim, -1) {
			delete(heldAllocs, cm[1])
		}
		for _, lr := range fn.lockRels {
			if lr.line == lineNo {
				delete(heldLocks, lr.expr)
			}
		}

		// Check early return bypassing cleanup / release.
		if strings.HasPrefix(trim, "return ") || trim == "return;" {
			// Returning the allocated pointer itself on success without holding a lock is ownership transfer, not a leak.
			retExpr := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trim, "return"), ";"))
			if len(heldLocks) == 0 && len(heldAllocs) == 1 && heldAllocs[retExpr] > 0 {
				continue
			}
			// Also ignore `if (buf == NULL) return -1;` when checking failed allocation of `buf`
			// ONLY if no other resources are held.
			if len(heldLocks) == 0 && len(heldAllocs) == 0 {
				continue
			}

			var leaked []string
			for v := range heldAllocs {
				if v != retExpr {
					leaked = append(leaked, v)
				}
			}
			for lk := range heldLocks {
				leaked = append(leaked, lk)
			}
			if len(leaked) > 0 {
				sort.Strings(leaked)
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "resource",
					RuleID:      RuleGotoCleanupResourceLeak,
					Severity:    "high",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    fmt.Sprintf("LOCK_AND_MEMORY_LEAK_ON_ERROR_PATH: early return bypasses cleanup while holding [%s]", strings.Join(leaked, ", ")),
					Witness:     append([]string{fn.sym.SymbolID}, leaked...),
					Provenance:  spi.TierStaticFlow,
				})
			}
		}
	}
	return findings
}

func checkBufferOverflowOrUAF(pf *parsedCCFile, fn *ccParsedFunc) []spi.DiagnosticFinding {
	var findings []spi.DiagnosticFinding
	lines := strings.Split(fn.sanitized, "\n")

	// 1. Collect fixed-size local buffer capacities.
	bufSizes := make(map[string]int)
	for _, m := range cFixedArrayRe.FindAllStringSubmatch(fn.sanitized, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil && n > 0 {
			bufSizes[m[1]] = n
		}
	}

	// 2. Scan for unbounded copies, unchecked memcpy, and Use-After-Free.
	freedAtLine := make(map[string]int)
	branchDepth := 0
	var branchFreedStack []map[string]bool

	for idx, rawLine := range lines {
		lineNo := fn.bodyLine + idx
		trim := strings.TrimSpace(rawLine)
		if trim == "" {
			continue
		}

		// Track brace depth for branch-local free + immediate return.
		opens := strings.Count(trim, "{")
		closes := strings.Count(trim, "}")
		for k := 0; k < opens; k++ {
			branchDepth++
			branchFreedStack = append(branchFreedStack, make(map[string]bool))
		}

		// Unsafe unbounded string/input calls (strcpy, strcat, sprintf, gets).
		if m := cUnsafeStrFuncRe.FindStringSubmatch(trim); len(m) == 2 {
			findings = append(findings, spi.DiagnosticFinding{
				SymbolID:    fn.sym.SymbolID,
				SymbolQName: fn.sym.QualifiedName,
				Category:    "security",
				RuleID:      RuleBufferOverflowOrUAF,
				Severity:    "critical",
				FilePath:    pf.relPath,
				FileLine:    lineNo,
				Evidence:    fmt.Sprintf("BUFFER_OVERFLOW_UNBOUNDED_CALL: unsafe unbounded function %s()", m[1]),
				Witness:     []string{fn.sym.SymbolID, m[1]},
				Provenance:  spi.TierStaticFlow,
			})
		}

		// Unbounded memcpy/memmove into fixed-size local buffer.
		for _, mm := range cMemcpyCallRe.FindAllStringSubmatch(trim, -1) {
			dst := strings.TrimSpace(mm[2])
			lenExpr := strings.TrimSpace(mm[4])
			dstSize, isFixedLocal := bufSizes[dst]
			if !isFixedLocal {
				continue
			}
			// Constant size <= dstSize is safe.
			if n, err := strconv.Atoi(strings.TrimRight(lenExpr, "uUlL")); err == nil && n <= dstSize {
				continue
			}
			if !hasBoundsCheckBefore(lines, idx, dst, dstSize, lenExpr) {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "security",
					RuleID:      RuleBufferOverflowOrUAF,
					Severity:    "critical",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    fmt.Sprintf("BUFFER_OVERFLOW_UNBOUNDED_MEMCPY: %s(%s, ..., %s) copies into %d-byte stack buffer without upper-bound check", mm[1], dst, lenExpr, dstSize),
					Witness:     []string{fn.sym.SymbolID, dst, lenExpr},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}

		// Check Use-After-Free BEFORE recording new free/reassignments on this line.
		for freedVar, fLine := range freedAtLine {
			if fLine == lineNo {
				continue
			}
			// Reassignment `ptr = ...` (including `ptr = NULL;` or `ptr = malloc(...)`) clears UAF state.
			if isVarReassignedOnLine(trim, freedVar) {
				delete(freedAtLine, freedVar)
				continue
			}
			if isVarDereferencedOrUsed(trim, freedVar) {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "security",
					RuleID:      RuleBufferOverflowOrUAF,
					Severity:    "critical",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    fmt.Sprintf("USE_AFTER_FREE: pointer %q used at line %d after free() at line %d", freedVar, lineNo, fLine),
					Witness:     []string{fn.sym.SymbolID, freedVar},
					Provenance:  spi.TierStaticFlow,
				})
				delete(freedAtLine, freedVar)
			}
		}

		// Record free(ptr) unless ptr is set to NULL on the same line.
		for _, fm := range cFreeCallRe.FindAllStringSubmatch(trim, -1) {
			v := fm[1]
			if isVarReassignedOnLine(trim, v) {
				delete(freedAtLine, v)
				continue
			}
			if _, already := freedAtLine[v]; already {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "security",
					RuleID:      RuleBufferOverflowOrUAF,
					Severity:    "critical",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    fmt.Sprintf("DOUBLE_FREE: pointer %q freed again at line %d", v, lineNo),
					Witness:     []string{fn.sym.SymbolID, v},
					Provenance:  spi.TierStaticFlow,
				})
			} else {
				freedAtLine[v] = lineNo
				if len(branchFreedStack) > 0 {
					branchFreedStack[len(branchFreedStack)-1][v] = true
				}
			}
		}

		// If this branch executes return/goto right after freeing inside a block,
		// clear block-local frees when the block closes.
		terminatesBranch := strings.HasPrefix(trim, "return ") || trim == "return;" || strings.HasPrefix(trim, "goto ")
		if terminatesBranch && len(branchFreedStack) > 0 {
			for v := range branchFreedStack[len(branchFreedStack)-1] {
				delete(freedAtLine, v)
			}
		}

		for k := 0; k < closes; k++ {
			if len(branchFreedStack) > 0 {
				branchFreedStack = branchFreedStack[:len(branchFreedStack)-1]
			}
			if branchDepth > 0 {
				branchDepth--
			}
		}
	}
	return findings
}

func hasBoundsCheckBefore(lines []string, targetIdx int, dst string, dstSize int, lenExpr string) bool {
	sizeLit := strconv.Itoa(dstSize)
	sizeofExpr := "sizeof(" + dst + ")"
	sizeofSpaced := "sizeof (" + dst + ")"
	for i := 0; i <= targetIdx; i++ {
		l := lines[i]
		if !strings.Contains(l, lenExpr) {
			continue
		}
		if strings.Contains(l, sizeofExpr) || strings.Contains(l, sizeofSpaced) || strings.Contains(l, sizeLit) {
			if strings.Contains(l, "<") || strings.Contains(l, ">") || strings.Contains(l, "min(") || strings.Contains(l, "MIN(") {
				return true
			}
		}
	}
	return false
}

func isVarReassignedOnLine(trim, v string) bool {
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\s*=\s*[^=]`)
	return re.MatchString(trim)
}

func isVarDereferencedOrUsed(trim, v string) bool {
	// Guard checks like `if (ptr != NULL)` or `if (ptr == NULL)` are not dereferences.
	if strings.Contains(trim, "NULL") || strings.Contains(trim, "nullptr") {
		if strings.HasPrefix(trim, "if") && !strings.Contains(trim, v+"->") && !strings.Contains(trim, "*"+v) {
			return false
		}
	}
	derefRe := regexp.MustCompile(`(?:\b` + regexp.QuoteMeta(v) + `\s*->|\*\s*` + regexp.QuoteMeta(v) + `\b|\b` + regexp.QuoteMeta(v) + `\s*\[|\([^)]*\b` + regexp.QuoteMeta(v) + `\b[^)]*\))`)
	return derefRe.MatchString(trim)
}

func checkCPPRaiiAndSelfABBA(pf *parsedCCFile, fn *ccParsedFunc) []spi.DiagnosticFinding {
	var findings []spi.DiagnosticFinding
	lines := strings.Split(fn.sanitized, "\n")

	// 1. Unnamed temporary RAII lock guard `std::lock_guard<std::mutex>(mu);`.
	for idx, rawLine := range lines {
		trim := strings.TrimSpace(rawLine)
		if cppUnnamedRaiiRe.MatchString(trim) {
			findings = append(findings, spi.DiagnosticFinding{
				SymbolID:    fn.sym.SymbolID,
				SymbolQName: fn.sym.QualifiedName,
				Category:    "liveness",
				RuleID:      RuleCPPRaiiLockScopeOrABBA,
				Severity:    "high",
				FilePath:    pf.relPath,
				FileLine:    fn.bodyLine + idx,
				Evidence:    "UNNAMED_RAII_LOCK_TEMPORARY: temporary lock_guard/unique_lock destroyed immediately at semicolon; mutex is NOT held",
				Witness:     []string{fn.sym.SymbolID, trim},
				Provenance:  spi.TierStaticFlow,
			})
		}
	}

	// 2. Symmetric parameter AB-BA inversion (e.g. `transfer(Account& from, Account& to)`
	//    acquiring `from.mu_` then `to.mu_` without `std::scoped_lock` or address ordering).
	if len(fn.lockAcqs) >= 2 && !cppScopedLockRe.MatchString(fn.sanitized) && !cppAddrOrderRe.MatchString(fn.sanitized) {
		first := fn.lockAcqs[0]
		second := fn.lockAcqs[1]
		if first.field != "" && first.field == second.field && first.target != "" && second.target != "" && first.target != second.target {
			t1 := fn.paramTypes[first.target]
			t2 := fn.paramTypes[second.target]
			if t1 != "" && t1 == t2 {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "liveness",
					RuleID:      RuleCPPRaiiLockScopeOrABBA,
					Severity:    "high",
					FilePath:    pf.relPath,
					FileLine:    second.line,
					Evidence:    fmt.Sprintf("LOCK_ORDER_INVERSION: acquires %s.%s then %s.%s on symmetric %s parameters without std::scoped_lock or address ordering", first.target, first.field, second.target, second.field, t1),
					Witness:     []string{fn.sym.SymbolID, first.expr, second.expr},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}
	}
	return findings
}

func checkCPPDanglingViewOrUseAfterMove(pf *parsedCCFile, fn *ccParsedFunc) []spi.DiagnosticFinding {
	var findings []spi.DiagnosticFinding
	lines := strings.Split(fn.sanitized, "\n")

	returnsView := strings.Contains(fn.returnType, "string_view") || strings.Contains(fn.returnType, "span<")
	localStrings := make(map[string]int)
	viewAliases := make(map[string]string) // sv -> backing local var
	movedAtLine := make(map[string]int)

	for idx, rawLine := range lines {
		lineNo := fn.bodyLine + idx
		trim := strings.TrimSpace(rawLine)
		if trim == "" {
			continue
		}

		// Track local std::string / char[] declarations and string_view aliases.
		if m := cppLocalStringRe.FindStringSubmatch(trim); len(m) == 2 {
			localStrings[m[1]] = lineNo
		}
		if m := cppLocalViewAlias.FindStringSubmatch(trim); len(m) == 3 {
			if localStrings[m[2]] > 0 {
				viewAliases[m[1]] = m[2]
			}
		}

		// Check Use-After-Move BEFORE new std::move on this line.
		for mvVar, mvLine := range movedAtLine {
			if mvLine == lineNo {
				continue
			}
			// Reassignment (`x = ...`) or `.clear()` / `.reset(...)` restores valid state.
			if isVarReassignedOnLine(trim, mvVar) || strings.Contains(trim, mvVar+".clear(") || strings.Contains(trim, mvVar+".reset(") {
				delete(movedAtLine, mvVar)
				continue
			}
			useRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(mvVar) + `\b`)
			if useRe.MatchString(trim) {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleCPPDanglingViewOrUseAfterMove,
					Severity:    "high",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    fmt.Sprintf("USE_AFTER_MOVE: variable %q used after std::move(%s) at line %d", mvVar, mvVar, mvLine),
					Witness:     []string{fn.sym.SymbolID, mvVar},
					Provenance:  spi.TierStaticFlow,
				})
				delete(movedAtLine, mvVar)
			}
		}

		// Record std::move(x), excluding `return std::move(x);` and `x = fn(std::move(x));`.
		if !strings.HasPrefix(trim, "return ") {
			for _, mm := range cppMoveRe.FindAllStringSubmatch(trim, -1) {
				mvVar := mm[1]
				if isVarReassignedOnLine(trim, mvVar) {
					continue
				}
				movedAtLine[mvVar] = lineNo
			}
		}

		// Dangling std::string_view return check.
		if returnsView && strings.HasPrefix(trim, "return ") {
			retExpr := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trim, "return"), ";"))
			// Direct temporary: `return std::string(...)` or concatenation `a + b`
			if strings.HasPrefix(retExpr, "std::string(") || strings.Contains(retExpr, "+") {
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "safety",
					RuleID:      RuleCPPDanglingViewOrUseAfterMove,
					Severity:    "high",
					FilePath:    pf.relPath,
					FileLine:    lineNo,
					Evidence:    "DANGLING_REFERENCE_LOCAL_LIFETIME: returning std::string_view bound to temporary std::string",
					Witness:     []string{fn.sym.SymbolID, retExpr},
					Provenance:  spi.TierStaticFlow,
				})
				continue
			}

			// Local std::string variable or std::string_view aliased to a local std::string.
			for loc := range localStrings {
				if retExpr == loc || strings.HasPrefix(retExpr, loc+".") || strings.Contains(retExpr, "("+loc+")") {
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "safety",
						RuleID:      RuleCPPDanglingViewOrUseAfterMove,
						Severity:    "high",
						FilePath:    pf.relPath,
						FileLine:    lineNo,
						Evidence:    fmt.Sprintf("DANGLING_REFERENCE_LOCAL_LIFETIME: returning std::string_view bound to local std::string %q", loc),
						Witness:     []string{fn.sym.SymbolID, loc},
						Provenance:  spi.TierStaticFlow,
					})
					break
				}
			}
			for sv, backing := range viewAliases {
				if retExpr == sv || strings.HasPrefix(retExpr, sv+".") {
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "safety",
						RuleID:      RuleCPPDanglingViewOrUseAfterMove,
						Severity:    "high",
						FilePath:    pf.relPath,
						FileLine:    lineNo,
						Evidence:    fmt.Sprintf("DANGLING_REFERENCE_LOCAL_LIFETIME: returning std::string_view %q bound to local std::string %q", sv, backing),
						Witness:     []string{fn.sym.SymbolID, sv, backing},
						Provenance:  spi.TierStaticFlow,
					})
					break
				}
			}
		}
	}

	return findings
}

func canonicalLockKey(fn *ccParsedFunc, op ccLockOp) string {
	if op.target == "" {
		if fn.ownerClass != "" && op.field != "" {
			return strings.TrimPrefix(fn.ownerClass, "cpp:") + "::" + op.field
		}
		return op.field
	}
	if typ := fn.varTypes[op.target]; typ != "" {
		return typ + "::" + op.field
	}
	return op.expr
}

func dedupFindings(in []spi.DiagnosticFinding) []spi.DiagnosticFinding {
	seen := make(map[string]bool, len(in))
	out := make([]spi.DiagnosticFinding, 0, len(in))
	for _, f := range in {
		key := fmt.Sprintf("%s|%s|%d|%s", f.SymbolID, f.RuleID, f.FileLine, f.Evidence)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, f)
	}
	return out
}
