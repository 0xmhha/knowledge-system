package java

import (
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

// Deterministic Java static rule IDs.
const (
	RuleSynchronizedBlockingIO     = "SYNCHRONIZED_BLOCKING_IO"
	RuleTaintSQLiOrUnsafeDeser     = "TAINT_SQLI_OR_UNSAFE_DESERIALIZATION"
)

func runJavaRules(files []*parsedJavaFile, changedSet map[string]bool) []spi.DiagnosticFinding {
	var out []spi.DiagnosticFinding
	for _, pf := range files {
		if len(changedSet) > 0 && !changedSet[pf.file.Path] {
			continue
		}
		for _, jm := range pf.methods {
			if len(jm.bodyTokens) == 0 {
				continue
			}
			out = append(out, checkSynchronizedBlockingIO(pf, jm)...)
			out = append(out, checkTaintSQLiAndDeser(pf, jm)...)
		}
	}
	return out
}

func checkSynchronizedBlockingIO(pf *parsedJavaFile, jm *jvMethod) []spi.DiagnosticFinding {
	toks := jm.bodyTokens
	n := len(toks)
	var findings []spi.DiagnosticFinding
	reportedLines := make(map[int]bool)

	syncDepth := 0
	if jm.isSynchronized {
		syncDepth = 1
	}
	braceDepth := 0
	var syncBlockStarts []int
	pendingSyncBlock := false

	for i := 0; i < n; i++ {
		tok := toks[i]

		if tok.text == "synchronized" && i+1 < n && toks[i+1].text == "(" {
			closeP := findMatchingJavaBracket(toks, i+1, n, "(", ")")
			if closeP+1 < n && toks[closeP+1].text == "{" {
				pendingSyncBlock = true
				i = closeP
				continue
			}
		}

		if tok.text == "{" {
			braceDepth++
			if pendingSyncBlock {
				syncBlockStarts = append(syncBlockStarts, braceDepth)
				syncDepth++
				pendingSyncBlock = false
			}
			continue
		}
		if tok.text == "}" {
			if len(syncBlockStarts) > 0 && syncBlockStarts[len(syncBlockStarts)-1] == braceDepth {
				syncBlockStarts = syncBlockStarts[:len(syncBlockStarts)-1]
				if syncDepth > 0 {
					syncDepth--
				}
			}
			braceDepth--
			continue
		}

		if syncDepth <= 0 {
			continue
		}

		// Check blocking I/O / sleep / future-wait inside synchronized region.
		if reason, ok := detectBlockingIOCall(toks, i, jm); ok {
			if !reportedLines[tok.line] {
				reportedLines[tok.line] = true
				findings = append(findings, spi.DiagnosticFinding{
					SymbolID:    jm.sym.SymbolID,
					SymbolQName: jm.sym.QualifiedName,
					Category:    "liveness",
					RuleID:      RuleSynchronizedBlockingIO,
					Severity:    "high",
					FilePath:    pf.file.Path,
					FileLine:    tok.line,
					Evidence:    fmt.Sprintf("blocking I/O or sleep (%s) inside synchronized region risks virtual-thread carrier pinning and deadlock", reason),
					Witness:     []string{fmt.Sprintf("sync_io:%d", tok.line)},
					Provenance:  spi.TierStaticFlow,
				})
			}
		}
	}
	return findings
}

func detectBlockingIOCall(toks []jvToken, i int, jm *jvMethod) (string, bool) {
	n := len(toks)
	tok := toks[i]

	// 1. `new Socket(...)` / `new ServerSocket(...)`
	if tok.text == "new" && i+2 < n && (toks[i+1].text == "Socket" || toks[i+1].text == "ServerSocket") && toks[i+2].text == "(" {
		return "new " + toks[i+1].text + "()", true
	}

	// 2. Method calls `recv.method(args)`
	if tok.text == "." && i+2 < n && toks[i+1].kind == jvTokIdent && toks[i+2].text == "(" {
		method := toks[i+1].text
		recv := ""
		if i > 0 && toks[i-1].kind == jvTokIdent {
			recv = toks[i-1].text
		}
		recvType := jm.varTypes[recv]
		closeP := findMatchingJavaBracket(toks, i+2, n, "(", ")")
		argCount := countTopLevelArgs(toks[i+3 : closeP])

		lowRecv := strings.ToLower(recv)
		lowType := strings.ToLower(recvType)

		switch {
		case recv == "Thread" && method == "sleep":
			return "Thread.sleep()", true
		case method == "send" && (strings.Contains(lowType, "httpclient") || strings.Contains(lowRecv, "httpclient") || strings.Contains(lowRecv, "http")):
			return recv + ".send()", true
		case (method == "openConnection" || method == "openStream" || method == "getResponseCode" || method == "getInputStream") &&
			(strings.Contains(lowType, "url") || strings.Contains(lowType, "httpurlconnection") || strings.Contains(lowRecv, "conn") || strings.Contains(lowRecv, "url") || strings.Contains(lowRecv, "socket")):
			return recv + "." + method + "()", true
		case (method == "connect" || method == "accept") &&
			(strings.Contains(lowType, "socket") || strings.Contains(lowRecv, "socket")):
			return recv + "." + method + "()", true
		case strings.Contains(lowType, "resttemplate") || strings.Contains(lowRecv, "resttemplate"):
			switch method {
			case "getForObject", "getForEntity", "postForObject", "postForEntity", "exchange", "execute", "put", "delete":
				return recv + "." + method + "()", true
			}
		case method == "block" || method == "blockFirst" || method == "blockLast":
			if argCount <= 1 {
				return recv + "." + method + "()", true
			}
		case method == "get":
			// Only flag Future.get() / CompletableFuture.get() — NEVER Map.get(key) or List.get(0) or Optional.get().
			if strings.Contains(lowType, "future") || strings.Contains(lowRecv, "future") || argCount == 2 {
				return recv + ".get()", true
			}
		}
	}
	return "", false
}

// --- Rule 2: TAINT_SQLI_OR_UNSAFE_DESERIALIZATION ---

func checkTaintSQLiAndDeser(pf *parsedJavaFile, jm *jvMethod) []spi.DiagnosticFinding {
	toks := jm.bodyTokens
	n := len(toks)
	var findings []spi.DiagnosticFinding
	reportedLines := make(map[int]bool)

	// Track tainted variables & ObjectInputFilter presence.
	tainted := make(map[string]bool)
	for _, prm := range jm.params {
		tainted[prm.name] = true
	}
	hasObjectInputFilter := false

	// Check statement-by-statement for taint propagation, ObjectInputFilter, and sinks.
	i := 0
	for i < n {
		tok := toks[i]
		if tok.text == "{" || tok.text == "}" || tok.text == ";" {
			i++
			continue
		}

		stmtEnd := findJavaStmtEnd(toks, i, n)
		stmt := toks[i:stmtEnd]

		// Track ObjectInputFilter setup before readObject().
		stmtStr := joinJavaTokensForCheck(stmt)
		if strings.Contains(stmtStr, "setObjectInputFilter") ||
			strings.Contains(stmtStr, "ObjectInputFilter") ||
			strings.Contains(stmtStr, "ValidatingObjectInputStream") {
			hasObjectInputFilter = true
		}

		// Track taint sources and assignments: `var = <expr>` or `String var = <expr>`
		updateJavaTaintFromStmt(stmt, tainted)

		// Scan statement for sinks:
		for k := 0; k < len(stmt); k++ {
			if stmt[k].text != "." || k+2 >= len(stmt) || stmt[k+1].kind != jvTokIdent || stmt[k+2].text != "(" {
				continue
			}
			method := stmt[k+1].text
			recv := ""
			if k > 0 && stmt[k-1].kind == jvTokIdent {
				recv = stmt[k-1].text
			}
			recvType := jm.varTypes[recv]
			closeP := findMatchingJavaBracket(stmt, k+2, len(stmt), "(", ")")
			args := splitJavaCommaArgs(stmt[k+3 : closeP])

			// Sink A: Unsafe Deserialization (`ObjectInputStream.readObject` / `readUnshared` without ObjectInputFilter)
			if method == "readObject" || method == "readUnshared" {
				isOIS := strings.Contains(strings.ToLower(recvType), "objectinputstream") ||
					strings.Contains(strings.ToLower(recv), "ois") ||
					strings.Contains(strings.ToLower(recv), "objectinput") ||
					strings.Contains(stmtStr, "ObjectInputStream")
				if isOIS && !hasObjectInputFilter && !reportedLines[stmt[k+1].line] {
					reportedLines[stmt[k+1].line] = true
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    jm.sym.SymbolID,
						SymbolQName: jm.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt[k+1].line,
						Evidence:    fmt.Sprintf("unsafe Java deserialization via %s.%s() without ObjectInputFilter", recv, method),
						Witness:     []string{fmt.Sprintf("deser:%d", stmt[k+1].line)},
						Provenance:  spi.TierStaticFlow,
					})
				}
				continue
			}

			// Sink B: SQL Injection (`Statement.executeQuery/execute/executeUpdate`, `createNativeQuery`, `jdbcTemplate.*`, or concatenated `prepareStatement`)
			if isSQLSinkCall(recv, recvType, method) && len(args) > 0 {
				sqlArg := args[0]
				if isTaintedOrDynamicSQL(sqlArg, tainted) && !reportedLines[stmt[k+1].line] {
					reportedLines[stmt[k+1].line] = true
					findings = append(findings, spi.DiagnosticFinding{
						SymbolID:    jm.sym.SymbolID,
						SymbolQName: jm.sym.QualifiedName,
						Category:    "security",
						RuleID:      RuleTaintSQLiOrUnsafeDeser,
						Severity:    "critical",
						FilePath:    pf.file.Path,
						FileLine:    stmt[k+1].line,
						Evidence:    fmt.Sprintf("SQL injection: tainted/concatenated SQL expression passed to %s.%s()", recv, method),
						Witness:     []string{fmt.Sprintf("sqli:%d", stmt[k+1].line)},
						Provenance:  spi.TierStaticFlow,
					})
				}
			}
		}

		if stmtEnd < n && toks[stmtEnd].text == ";" {
			i = stmtEnd + 1
		} else if stmtEnd > i {
			i = stmtEnd
		} else {
			i++
		}
	}
	return findings
}

func updateJavaTaintFromStmt(stmt []jvToken, tainted map[string]bool) {
	// Look for `lhs = rhs`
	eqIdx := -1
	for i, t := range stmt {
		if t.text == "=" {
			eqIdx = i
			break
		}
	}
	if eqIdx > 0 {
		lhs := stmt[eqIdx-1]
		if lhs.kind == jvTokIdent {
			rhs := stmt[eqIdx+1:]
			if exprIsTainted(rhs, tainted) {
				tainted[lhs.text] = true
			}
		}
	}
	// StringBuilder.append(tainted)
	for i := 0; i+3 < len(stmt); i++ {
		if stmt[i].kind == jvTokIdent && stmt[i+1].text == "." && stmt[i+2].text == "append" && stmt[i+3].text == "(" {
			closeP := findMatchingJavaBracket(stmt, i+3, len(stmt), "(", ")")
			if exprIsTainted(stmt[i+4:closeP], tainted) {
				tainted[stmt[i].text] = true
			}
		}
	}
}

func exprIsTainted(expr []jvToken, tainted map[string]bool) bool {
	// Check taint sources (e.g. request.getParameter, getHeader, readLine) or references to tainted variables.
	for i, t := range expr {
		if t.kind == jvTokIdent {
			if tainted[t.text] {
				return true
			}
			if (t.text == "getParameter" || t.text == "getHeader" || t.text == "getQueryString" || t.text == "nextLine" || t.text == "readLine") &&
				i+1 < len(expr) && expr[i+1].text == "(" {
				return true
			}
		}
	}
	return false
}

func isSQLSinkCall(recv, recvType, method string) bool {
	lowRecv := strings.ToLower(recv)
	lowType := strings.ToLower(recvType)
	// Note: PreparedStatement.executeQuery() takes 0 args; if 1 arg is passed to Statement.executeQuery(sql), check it!
	switch method {
	case "executeQuery", "executeUpdate", "execute", "addBatch":
		if strings.Contains(lowType, "statement") || strings.Contains(lowRecv, "stmt") || strings.Contains(lowRecv, "statement") || strings.Contains(lowRecv, "jdbc") {
			return true
		}
	case "prepareStatement":
		return true
	case "createNativeQuery":
		return true
	case "query", "queryForObject", "queryForList", "update":
		if strings.Contains(lowType, "jdbctemplate") || strings.Contains(lowRecv, "jdbc") {
			return true
		}
	}
	return false
}

func isTaintedOrDynamicSQL(arg []jvToken, tainted map[string]bool) bool {
	if len(arg) == 0 {
		return false
	}
	// Pure single string literal e.g. `"SELECT * FROM users WHERE id = ?"` is safe!
	if len(arg) == 1 && arg[0].kind == jvTokString {
		return false
	}
	// Check `+` concatenation involving a non-literal identifier or tainted var.
	hasPlus := false
	hasNonLiteralIdent := false
	hasTaintedVar := false
	hasFormatOrBuilder := false
	for i, t := range arg {
		if t.text == "+" {
			hasPlus = true
		}
		if t.kind == jvTokIdent {
			if tainted[t.text] {
				hasTaintedVar = true
			}
			if t.text == "format" || t.text == "formatted" || t.text == "concat" || t.text == "toString" {
				hasFormatOrBuilder = true
			}
			if i+1 >= len(arg) || arg[i+1].text != "." {
				hasNonLiteralIdent = true
			}
		}
	}
	if hasPlus && (hasTaintedVar || hasNonLiteralIdent) {
		return true
	}
	if hasTaintedVar && (hasFormatOrBuilder || len(arg) == 1) {
		return true
	}
	return false
}

func findJavaStmtEnd(toks []jvToken, start, end int) int {
	depthParen := 0
	for i := start; i < end; i++ {
		t := toks[i].text
		if depthParen == 0 && (t == ";" || t == "{" || t == "}") {
			return i
		}
		switch t {
		case "(":
			depthParen++
		case ")":
			if depthParen > 0 {
				depthParen--
			}
		}
	}
	return end
}

func splitJavaCommaArgs(toks []jvToken) [][]jvToken {
	var out [][]jvToken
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

func joinJavaTokensForCheck(toks []jvToken) string {
	var b strings.Builder
	for _, t := range toks {
		b.WriteString(t.text)
		b.WriteByte(' ')
	}
	return b.String()
}
