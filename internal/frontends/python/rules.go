package python

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

const (
	RuleAsyncBlockingCallInEventLoop = "ASYNC_BLOCKING_CALL_IN_EVENT_LOOP"
	RuleTaintSQLiOrUnsafeDeser       = "TAINT_SQLI_OR_UNSAFE_DESERIALIZATION"
)

var (
	pyAssignRe    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*(.+)$`)
	pyCallRe      = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)\s*\(`)
	pyIdentRe     = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)
	pyFStringRe   = regexp.MustCompile(`(?i)\b[frb]*f["']`)
	pyPercentFmt  = regexp.MustCompile(`["'][^"']*["']\s*%`)
	pyDotFormatRe = regexp.MustCompile(`["'][^"']*["']\s*\.format\s*\(`)
)

func runPythonRules(files []*parsedPyFile, targetFiles map[string]bool) []spi.DiagnosticFinding {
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
		if pf == nil {
			continue
		}
		if len(targetFiles) > 0 && !targetFiles[pf.file.Path] {
			continue
		}
		for _, fn := range pf.functions {
			if fn.isAsync {
				checkAsyncBlockingCalls(pf, fn, addFinding)
			}
			checkPythonTaintSecurity(pf, fn, addFinding)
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

func checkAsyncBlockingCalls(pf *parsedPyFile, fn *parsedPyFunc, emit func(spi.DiagnosticFinding)) {
	for _, stmt := range fn.stmts {
		txt := strings.TrimSpace(stmt.text)
		if txt == "" {
			continue
		}
		// Offloading via asyncio.to_thread / run_in_executor is safe.
		if strings.Contains(txt, "to_thread(") ||
			strings.Contains(txt, "run_in_executor(") ||
			strings.Contains(txt, "run_sync(") {
			continue
		}

		for _, m := range pyCallRe.FindAllStringSubmatch(txt, -1) {
			callee := m[1]
			if isBlockingSyncIOCall(callee, pf.imports) {
				emit(spi.DiagnosticFinding{
					SymbolID:    fn.sym.SymbolID,
					SymbolQName: fn.sym.QualifiedName,
					Category:    "liveness",
					RuleID:      RuleAsyncBlockingCallInEventLoop,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    stmt.line,
					Evidence:    fmt.Sprintf("blocking synchronous call `%s(...)` inside `async def %s` at %s:%d stalls the event loop", callee, fn.sym.SimpleName, filepath.Base(pf.file.Path), stmt.line),
					Witness:     []string{fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}
	}
}

func isBlockingSyncIOCall(callee string, imports map[string]string) bool {
	switch callee {
	case "time.sleep",
		"requests.get", "requests.post", "requests.put", "requests.delete", "requests.patch", "requests.head", "requests.request",
		"urllib.request.urlopen", "urlopen",
		"open",
		"subprocess.run", "subprocess.call", "subprocess.check_output", "subprocess.Popen",
		"os.system",
		"sqlite3.connect", "psycopg2.connect", "socket.create_connection":
		return true
	}
	// Resolve imported aliases like `from time import sleep` or `from requests import get`.
	if target, ok := imports[callee]; ok {
		switch target {
		case "time.sleep", "requests.get", "requests.post", "requests.put", "requests.delete", "requests.request", "urllib.request.urlopen", "os.system", "subprocess.run":
			return true
		}
	}
	return false
}

func checkPythonTaintSecurity(pf *parsedPyFile, fn *parsedPyFunc, emit func(spi.DiagnosticFinding)) {
	tainted := make(map[string]string)
	for _, p := range fn.params {
		if p == "self" || p == "cls" {
			continue
		}
		if isUntrustedPyParam(p) {
			tainted[p] = "param:" + p
		}
	}

	for _, stmt := range fn.stmts {
		txt := strings.TrimSpace(stmt.text)
		if txt == "" {
			continue
		}

		// Propagate taint across assignments.
		if m := pyAssignRe.FindStringSubmatch(txt); len(m) == 3 {
			lhs := m[1]
			rhs := m[2]
			if srcLabel, ok := pyExprTainted(rhs, tainted); ok {
				tainted[lhs] = srcLabel
			} else {
				delete(tainted, lhs)
			}
		}

		// 1. SQL Injection via cursor.execute / session.execute / db.execute
		if idx := strings.Index(txt, ".execute"); idx >= 0 {
			argText := extractFirstCallArg(txt[idx:])
			if argText != "" {
				// Parameterized query with static SQL literal & params tuple/list is safe ONLY if SQL part isn't interpolated.
				sqlArg := firstPositionalArg(argText)
				if isDynamicSQLFormat(sqlArg) {
					if srcLabel, ok := pyExprTainted(sqlArg, tainted); ok {
						emit(spi.DiagnosticFinding{
							SymbolID:    fn.sym.SymbolID,
							SymbolQName: fn.sym.QualifiedName,
							Category:    "security",
							RuleID:      RuleTaintSQLiOrUnsafeDeser,
							Severity:    "critical",
							FilePath:    pf.file.Path,
							FileLine:    stmt.line,
							Evidence:    fmt.Sprintf("tainted input (%s) interpolated into SQL query in `.execute(...)` at %s:%d", srcLabel, filepath.Base(pf.file.Path), stmt.line),
							Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
							Provenance:  spi.TierStaticFlow,
						})
					}
				} else if isSimplePyIdent(sqlArg) {
					if srcLabel, ok := tainted[sqlArg]; ok {
						emit(spi.DiagnosticFinding{
							SymbolID:    fn.sym.SymbolID,
							SymbolQName: fn.sym.QualifiedName,
							Category:    "security",
							RuleID:      RuleTaintSQLiOrUnsafeDeser,
							Severity:    "critical",
							FilePath:    pf.file.Path,
							FileLine:    stmt.line,
							Evidence:    fmt.Sprintf("tainted query variable `%s` (%s) passed directly to `.execute(...)`", sqlArg, srcLabel),
							Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
							Provenance:  spi.TierStaticFlow,
						})
					}
				}
			}
		}

		// 2. Unsafe deserialization: pickle.loads / pickle.load / cPickle.loads / marshal.loads / yaml.load without SafeLoader
		for _, sink := range []string{"pickle.loads", "pickle.load", "cPickle.loads", "marshal.loads"} {
			if pos := strings.Index(txt, sink+"("); pos >= 0 {
				arg := extractFirstCallArg(txt[pos:])
				if srcLabel, ok := pyExprTainted(arg, tainted); ok {
					emit(spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt.line,
						Evidence:    fmt.Sprintf("untrusted input (%s) passed to unsafe deserializer `%s(...)`", srcLabel, sink),
						Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}
		}
		if pos := strings.Index(txt, "yaml.load("); pos >= 0 {
			arg := extractFirstCallArg(txt[pos:])
			if !strings.Contains(arg, "SafeLoader") && !strings.Contains(arg, "CSafeLoader") {
				if srcLabel, ok := pyExprTainted(arg, tainted); ok {
					emit(spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt.line,
						Evidence:    fmt.Sprintf("untrusted input (%s) passed to `yaml.load(...)` without SafeLoader", srcLabel),
						Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}
		}

		// 3. eval(...) / exec(...) / subprocess(..., shell=True) / os.system(...)
		for _, sink := range []string{"eval", "exec", "os.system"} {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(sink) + `\s*\(`)
			if loc := re.FindStringIndex(txt); loc != nil {
				arg := extractFirstCallArg(txt[loc[0]:])
				if srcLabel, ok := pyExprTainted(arg, tainted); ok {
					emit(spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt.line,
						Evidence:    fmt.Sprintf("tainted input (%s) passed to code/command execution sink `%s(...)`", srcLabel, sink),
						Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}
		}
		if strings.Contains(txt, "subprocess.") && strings.Contains(txt, "shell=True") {
			if pos := strings.Index(txt, "subprocess."); pos >= 0 {
				arg := extractFirstCallArg(txt[pos:])
				if srcLabel, ok := pyExprTainted(arg, tainted); ok {
					emit(spi.DiagnosticFinding{
						SymbolID:    fn.sym.SymbolID,
						SymbolQName: fn.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt.line,
						Evidence:    fmt.Sprintf("tainted input (%s) passed to `subprocess(..., shell=True)`", srcLabel),
						Witness:     []string{srcLabel, fmt.Sprintf("%s:%d: %s", pf.file.Path, stmt.line, txt)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}
		}
	}
}

func isUntrustedPyParam(name string) bool {
	low := strings.ToLower(name)
	for _, tok := range []string{"user", "query", "payload", "data", "raw", "body", "req", "request", "input", "cmd", "sql", "blob", "token", "name"} {
		if low == tok || strings.HasPrefix(low, tok+"_") || strings.HasSuffix(low, "_"+tok) || strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func pyExprTainted(expr string, tainted map[string]string) (string, bool) {
	for _, srcPat := range []string{
		"request.args", "request.form", "request.json", "request.data", "request.values",
		"request.GET", "request.POST", "sys.argv", "input(",
	} {
		if strings.Contains(expr, srcPat) {
			return "source:" + srcPat, true
		}
	}
	// Strip plain non-f-string quotes? Actually check identifiers outside plain string literals,
	// while keeping f-string `{var}` interpolations!
	for _, id := range pyIdentRe.FindAllString(expr, -1) {
		if label, ok := tainted[id]; ok {
			return label, true
		}
	}
	return "", false
}

func isDynamicSQLFormat(sqlExpr string) bool {
	if pyFStringRe.MatchString(sqlExpr) {
		return true
	}
	if pyPercentFmt.MatchString(sqlExpr) || pyDotFormatRe.MatchString(sqlExpr) {
		return true
	}
	return strings.Contains(sqlExpr, "+")
}

func extractFirstCallArg(s string) string {
	open := strings.IndexByte(s, '(')
	if open < 0 {
		return ""
	}
	depth := 0
	inSq := false
	inDq := false
	escaped := false
	for i := open; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if (inSq || inDq) && c == '\\' {
			escaped = true
			continue
		}
		if !inDq && c == '\'' {
			inSq = !inSq
			continue
		}
		if !inSq && c == '"' {
			inDq = !inDq
			continue
		}
		if inSq || inDq {
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return strings.TrimSpace(s[open+1 : i])
			}
		}
	}
	return strings.TrimSpace(s[open+1:])
}

func firstPositionalArg(args string) string {
	depth := 0
	inSq := false
	inDq := false
	escaped := false
	for i := 0; i < len(args); i++ {
		c := args[i]
		if escaped {
			escaped = false
			continue
		}
		if (inSq || inDq) && c == '\\' {
			escaped = true
			continue
		}
		if !inDq && c == '\'' {
			inSq = !inSq
			continue
		}
		if !inSq && c == '"' {
			inDq = !inDq
			continue
		}
		if inSq || inDq {
			continue
		}
		switch c {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				return strings.TrimSpace(args[:i])
			}
		}
	}
	return strings.TrimSpace(args)
}

func isSimplePyIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}
