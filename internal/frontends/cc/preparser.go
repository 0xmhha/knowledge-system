// Package cc implements the C and C++ 3-Tier SPI LanguageFrontend,
// OnDemandAnalyzer, LanguageVerifier, offset-preserving #ifdef PreParser,
// live clangd LSP enrichment hook, and deterministic safety/liveness/security
// static rules.
package cc

import (
	"strconv"
	"strings"
	"unicode"
)

// PreparseResult holds the offset-preserving preprocessed source bytes and
// per-line activation metadata produced by Preparse.
type PreparseResult struct {
	Output      []byte
	ActiveLines []bool // 1-indexed by source line number
	Defines     map[string]string
}

type ppFrame struct {
	parentActive bool
	branchActive bool
	branchTaken  bool
	seenElse     bool
}

// DefinesFromCompileArgs extracts -D<MACRO>[=<VAL>] and -U<MACRO> definitions
// from compiler flags.
func DefinesFromCompileArgs(args []string) map[string]string {
	defs := make(map[string]string)
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		switch {
		case arg == "-D" && i+1 < len(args):
			i++
			addDefineSpec(defs, args[i])
		case strings.HasPrefix(arg, "-D") && len(arg) > 2:
			addDefineSpec(defs, arg[2:])
		case arg == "-U" && i+1 < len(args):
			i++
			delete(defs, strings.TrimSpace(args[i]))
		case strings.HasPrefix(arg, "-U") && len(arg) > 2:
			delete(defs, strings.TrimSpace(arg[2:]))
		}
	}
	return defs
}

func addDefineSpec(defs map[string]string, spec string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return
	}
	if eq := strings.IndexByte(spec, '='); eq > 0 {
		name := strings.TrimSpace(spec[:eq])
		val := strings.TrimSpace(spec[eq+1:])
		if name != "" {
			defs[name] = val
		}
		return
	}
	defs[spec] = "1"
}

// Preparse evaluates #ifdef, #ifndef, #if, #elif, #else, #endif, #define, and
// #undef directives using defines while strictly preserving byte length and
// line numbers:
//
//	len(result.Output) == len(src)
//	every '\n' and '\r' byte remains at its exact original offset
//	inactive conditional branch bytes (except '\r' and '\n') are replaced with ' '
//
// This guarantees zero line or byte-offset drift for every active symbol.
func Preparse(src []byte, defines map[string]string) PreparseResult {
	out := make([]byte, len(src))
	copy(out, src)

	defs := make(map[string]string, len(defines))
	for k, v := range defines {
		defs[k] = v
	}

	lineStarts, lineEnds := splitLineSpans(src)
	activeLines := make([]bool, len(lineStarts)+1)

	var stack []ppFrame
	isActive := func() bool {
		if len(stack) == 0 {
			return true
		}
		return stack[len(stack)-1].branchActive
	}

	inBlockComment := false

	for idx := 0; idx < len(lineStarts); idx++ {
		lineNo := idx + 1
		start := lineStarts[idx]
		end := lineEnds[idx]
		lineBytes := src[start:end]

		// Track whether line starts inside a /* ... */ block comment.
		if inBlockComment {
			activeLines[lineNo] = isActive()
			if !activeLines[lineNo] {
				blankSpanSpaces(out, start, end)
			}
			inBlockComment = advanceCommentState(lineBytes, inBlockComment)
			continue
		}

		trimmed := strings.TrimSpace(string(lineBytes))
		if strings.HasPrefix(trimmed, "#") {
			// Gather backslash-continued logical directive lines.
			logical := stripLineCommentsForDirective(trimmed)
			lastIdx := idx
			for strings.HasSuffix(logical, "\\") && lastIdx+1 < len(lineStarts) {
				logical = strings.TrimSpace(strings.TrimSuffix(logical, "\\"))
				lastIdx++
				nextStr := stripLineCommentsForDirective(strings.TrimSpace(string(src[lineStarts[lastIdx]:lineEnds[lastIdx]])))
				if logical != "" && nextStr != "" {
					logical += " " + nextStr
				} else {
					logical += nextStr
				}
			}

			dir, arg := parseDirective(logical)
			parentAct := isActive()
			blankDirectiveLine := false

			switch dir {
			case "ifdef":
				_, ok := defs[firstIdent(arg)]
				taken := parentAct && ok
				stack = append(stack, ppFrame{
					parentActive: parentAct,
					branchActive: taken,
					branchTaken:  taken,
				})
				blankDirectiveLine = !parentAct
			case "ifndef":
				_, ok := defs[firstIdent(arg)]
				taken := parentAct && !ok
				stack = append(stack, ppFrame{
					parentActive: parentAct,
					branchActive: taken,
					branchTaken:  taken,
				})
				blankDirectiveLine = !parentAct
			case "if":
				cond := false
				if parentAct {
					cond = evalPPExpr(arg, defs)
				}
				taken := parentAct && cond
				stack = append(stack, ppFrame{
					parentActive: parentAct,
					branchActive: taken,
					branchTaken:  taken,
				})
				blankDirectiveLine = !parentAct
			case "elif":
				if len(stack) > 0 {
					top := &stack[len(stack)-1]
					if !top.seenElse && top.parentActive && !top.branchTaken && evalPPExpr(arg, defs) {
						top.branchActive = true
						top.branchTaken = true
					} else {
						top.branchActive = false
					}
					blankDirectiveLine = !top.parentActive
				}
			case "else":
				if len(stack) > 0 {
					top := &stack[len(stack)-1]
					top.seenElse = true
					if top.parentActive && !top.branchTaken {
						top.branchActive = true
						top.branchTaken = true
					} else {
						top.branchActive = false
					}
					blankDirectiveLine = !top.parentActive
				}
			case "endif":
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					blankDirectiveLine = !top.parentActive
				}
			case "define":
				if parentAct {
					name, val := parseDefineBody(arg)
					if name != "" {
						defs[name] = val
					}
				} else {
					blankDirectiveLine = true
				}
			case "undef":
				if parentAct {
					if name := firstIdent(arg); name != "" {
						delete(defs, name)
					}
				} else {
					blankDirectiveLine = true
				}
			default:
				blankDirectiveLine = !parentAct
			}

			for k := idx; k <= lastIdx; k++ {
				activeLines[k+1] = !blankDirectiveLine
				if blankDirectiveLine {
					blankSpanSpaces(out, lineStarts[k], lineEnds[k])
				}
			}
			idx = lastIdx
			continue
		}

		act := isActive()
		activeLines[lineNo] = act
		if !act {
			blankSpanSpaces(out, start, end)
		} else {
			inBlockComment = advanceCommentState(lineBytes, inBlockComment)
		}
	}

	return PreparseResult{
		Output:      out,
		ActiveLines: activeLines,
		Defines:     defs,
	}
}

func splitLineSpans(src []byte) (starts, ends []int) {
	if len(src) == 0 {
		return nil, nil
	}
	start := 0
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			end := i
			if end > start && src[end-1] == '\r' {
				end--
			}
			starts = append(starts, start)
			ends = append(ends, end)
			start = i + 1
		}
	}
	if start < len(src) {
		end := len(src)
		if end > start && src[end-1] == '\r' {
			end--
		}
		starts = append(starts, start)
		ends = append(ends, end)
	}
	return starts, ends
}

func blankSpanSpaces(out []byte, start, end int) {
	for i := start; i < end; i++ {
		if out[i] != '\r' && out[i] != '\n' {
			out[i] = ' '
		}
	}
}

func advanceCommentState(line []byte, inBlock bool) bool {
	inSq, inDq := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inBlock {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if !inDq && c == '\'' {
			if i == 0 || line[i-1] != '\\' {
				inSq = !inSq
			}
			continue
		}
		if !inSq && c == '"' {
			if i == 0 || line[i-1] != '\\' {
				inDq = !inDq
			}
			continue
		}
		if inSq || inDq {
			continue
		}
		if c == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				return false
			}
			if line[i+1] == '*' {
				inBlock = true
				i++
			}
		}
	}
	return inBlock
}

func stripLineCommentsForDirective(s string) string {
	// Strip trailing // or /* ... */ comment on a directive line while keeping strings intact.
	inDq := false
	for i := 0; i < len(s); i++ {
		if s[i] == '"' && (i == 0 || s[i-1] != '\\') {
			inDq = !inDq
			continue
		}
		if inDq {
			continue
		}
		if s[i] == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				return strings.TrimSpace(s[:i])
			}
			if s[i+1] == '*' {
				if end := strings.Index(s[i+2:], "*/"); end >= 0 {
					s = s[:i] + " " + s[i+2+end+2:]
					i--
					continue
				}
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func parseDirective(trimmed string) (dir, arg string) {
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))
	if rest == "" {
		return "", ""
	}
	i := 0
	for i < len(rest) && (unicode.IsLetter(rune(rest[i])) || unicode.IsDigit(rune(rest[i])) || rest[i] == '_') {
		i++
	}
	return strings.ToLower(rest[:i]), strings.TrimSpace(rest[i:])
}

func firstIdent(s string) string {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && isIdentChar(s[i], i == 0) {
		i++
	}
	return s[:i]
}

func parseDefineBody(arg string) (name, val string) {
	name = firstIdent(arg)
	if name == "" {
		return "", ""
	}
	rest := arg[len(name):]
	// Function-like macro #define FOO(x) ... -> store "1" as defined.
	if strings.HasPrefix(rest, "(") {
		return name, "1"
	}
	val = strings.TrimSpace(rest)
	if val == "" {
		val = "1"
	}
	return name, val
}

func isIdentChar(c byte, first bool) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
		return true
	}
	return !first && c >= '0' && c <= '9'
}

// --- Preprocessor #if / #elif constant expression evaluator ---

type ppParser struct {
	expr string
	pos  int
	defs map[string]string
}

func evalPPExpr(expr string, defs map[string]string) bool {
	p := &ppParser{expr: expr, defs: defs}
	return p.parseOr() != 0
}

func (p *ppParser) skipWS() {
	for p.pos < len(p.expr) && (p.expr[p.pos] == ' ' || p.expr[p.pos] == '\t') {
		p.pos++
	}
}

func (p *ppParser) matchStr(s string) bool {
	p.skipWS()
	if strings.HasPrefix(p.expr[p.pos:], s) {
		p.pos += len(s)
		return true
	}
	return false
}

func (p *ppParser) parseOr() int64 {
	v := p.parseAnd()
	for p.matchStr("||") {
		rhs := p.parseAnd()
		if v != 0 || rhs != 0 {
			v = 1
		} else {
			v = 0
		}
	}
	return v
}

func (p *ppParser) parseAnd() int64 {
	v := p.parseEq()
	for p.matchStr("&&") {
		rhs := p.parseEq()
		if v != 0 && rhs != 0 {
			v = 1
		} else {
			v = 0
		}
	}
	return v
}

func (p *ppParser) parseEq() int64 {
	v := p.parseRel()
	for {
		switch {
		case p.matchStr("=="):
			rhs := p.parseRel()
			if v == rhs {
				v = 1
			} else {
				v = 0
			}
		case p.matchStr("!="):
			rhs := p.parseRel()
			if v != rhs {
				v = 1
			} else {
				v = 0
			}
		default:
			return v
		}
	}
}

func (p *ppParser) parseRel() int64 {
	v := p.parseAdd()
	for {
		switch {
		case p.matchStr("<="):
			rhs := p.parseAdd()
			if v <= rhs {
				v = 1
			} else {
				v = 0
			}
		case p.matchStr(">="):
			rhs := p.parseAdd()
			if v >= rhs {
				v = 1
			} else {
				v = 0
			}
		case p.matchStr("<"):
			rhs := p.parseAdd()
			if v < rhs {
				v = 1
			} else {
				v = 0
			}
		case p.matchStr(">"):
			rhs := p.parseAdd()
			if v > rhs {
				v = 1
			} else {
				v = 0
			}
		default:
			return v
		}
	}
}

func (p *ppParser) parseAdd() int64 {
	v := p.parseUnary()
	for {
		switch {
		case p.matchStr("+"):
			v += p.parseUnary()
		case p.matchStr("-"):
			v -= p.parseUnary()
		default:
			return v
		}
	}
}

func (p *ppParser) parseUnary() int64 {
	p.skipWS()
	if strings.HasPrefix(p.expr[p.pos:], "!") && !strings.HasPrefix(p.expr[p.pos:], "!=") {
		p.pos++
		if p.parseUnary() == 0 {
			return 1
		}
		return 0
	}
	if p.matchStr("+") {
		return p.parseUnary()
	}
	if p.matchStr("-") {
		return -p.parseUnary()
	}
	return p.parsePrimary()
}

func (p *ppParser) parsePrimary() int64 {
	p.skipWS()
	if p.pos >= len(p.expr) {
		return 0
	}
	if p.expr[p.pos] == '(' {
		p.pos++
		v := p.parseOr()
		p.matchStr(")")
		return v
	}

	// Numeric literal (decimal, hex, octal, with U/L suffixes).
	if p.expr[p.pos] >= '0' && p.expr[p.pos] <= '9' {
		start := p.pos
		for p.pos < len(p.expr) && (unicode.IsLetter(rune(p.expr[p.pos])) || unicode.IsDigit(rune(p.expr[p.pos])) || p.expr[p.pos] == '_') {
			p.pos++
		}
		tok := strings.TrimRight(p.expr[start:p.pos], "uUlL")
		n, err := strconv.ParseInt(tok, 0, 64)
		if err != nil {
			return 0
		}
		return n
	}

	// Identifier or `defined(...)` / `defined IDENT`.
	if isIdentChar(p.expr[p.pos], true) {
		start := p.pos
		for p.pos < len(p.expr) && isIdentChar(p.expr[p.pos], false) {
			p.pos++
		}
		ident := p.expr[start:p.pos]
		if ident == "defined" {
			p.skipWS()
			hasParen := p.matchStr("(")
			p.skipWS()
			idStart := p.pos
			for p.pos < len(p.expr) && isIdentChar(p.expr[p.pos], p.pos == idStart) {
				p.pos++
			}
			target := p.expr[idStart:p.pos]
			if hasParen {
				p.matchStr(")")
			}
			if _, ok := p.defs[target]; ok {
				return 1
			}
			return 0
		}
		return resolveMacroInt(ident, p.defs, 0)
	}

	p.pos++
	return 0
}

func resolveMacroInt(name string, defs map[string]string, depth int) int64 {
	if depth > 16 {
		return 0
	}
	val, ok := defs[name]
	if !ok {
		return 0
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return 1
	}
	trimmed := strings.TrimRight(val, "uUlL")
	if n, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
		return n
	}
	if val != name && isIdentChar(val[0], true) && firstIdent(val) == val {
		return resolveMacroInt(val, defs, depth+1)
	}
	// Non-numeric non-empty macro expansion (e.g. string) treated as truthy 1 unless empty.
	return 1
}
