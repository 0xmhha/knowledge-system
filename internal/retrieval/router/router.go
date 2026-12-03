// Package router implements deterministic query classification and symbol
// extraction for CKS v2 hybrid retrieval.
package router

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
)

// QueryKind categorizes the retrieval and reasoning strategy for a query.
type QueryKind string

const (
	KindExact     QueryKind = "exact"
	KindRegex     QueryKind = "regex"
	KindNL        QueryKind = "nl"
	KindMultiHop  QueryKind = "multi_hop"
	KindRootCause QueryKind = "root_cause"
	KindSecurity  QueryKind = "security"
	KindRationale QueryKind = "rationale"
)

// Classification captures the deterministic routing decision for a user query.
type Classification struct {
	Kind             QueryKind `json:"kind"`
	Alpha            float64   `json:"alpha"`
	NeedsSafetyCheck bool      `json:"needs_safety_check"`
	NeedsRationale   bool      `json:"needs_rationale"`
	ExtractedSymbols []string  `json:"extracted_symbols,omitempty"`
	IsRegex          bool      `json:"is_regex"`
	RegexPattern     string    `json:"regex_pattern,omitempty"`
}

var (
	reCanonicalID = regexp.MustCompile(`\b(?:go|py|ts|js|rs|c|cpp|java|sol|proto):[A-Za-z0-9_./:-]+(?:\(\*?[A-Za-z0-9_\[\]]+\)\.[A-Za-z0-9_]+)?(?:#[^\s]+)?(?:@[^\s]+)?`)
	reGoRecvMeth  = regexp.MustCompile(`(?:[A-Za-z_][A-Za-z0-9_./]*\.)?\(\*?[A-Za-z_][A-Za-z0-9_]*(?:\[[^\]]+\])?\)\.[A-Za-z_][A-Za-z0-9_]*`)
	reScopePath   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:::[A-Za-z_][A-Za-z0-9_]*)+`)
	reDottedIdent = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:/[A-Za-z_][A-Za-z0-9_]*)*(?:\.[A-Za-z_][A-Za-z0-9_]*)+`)
	reWordToken   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

// proseStopWords are common English capitalized/lowercase words in natural
// language prompts that must not be mistaken for standalone code identifiers.
var proseStopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"audit": true, "be": true, "becomes": true, "before": true, "between": true,
	"bug": true, "by": true, "called": true, "can": true, "changing": true,
	"check": true, "checking": true, "code": true, "concrete": true, "concurrent": true,
	"constraint": true, "constraints": true, "data": true, "deadlock": true,
	"design": true, "does": true, "during": true, "empty": true, "error": true,
	"errors": true, "even": true, "explain": true, "fail": true, "fails": true,
	"find": true, "flow": true, "flows": true, "for": true, "from": true,
	"function": true, "generic": true, "handler": true, "hardfork": true,
	"how": true, "http": true, "if": true, "impact": true, "implementation": true,
	"in": true, "into": true, "invoked": true, "is": true, "it": true, "its": true,
	"key": true, "leak": true, "load": true, "log": true, "logs": true,
	"material": true, "method": true, "must": true, "mutates": true, "new": true,
	"nil": true, "no": true, "not": true, "of": true, "on": true, "or": true,
	"parameter": true, "path": true, "private": true, "production": true,
	"query": true, "race": true, "rationale": true, "reason": true, "registered": true,
	"return": true, "returns": true, "root": true, "rpc": true, "runs": true,
	"safety": true, "search": true, "security": true, "set": true, "show": true,
	"shutdown": true, "signature": true, "sql": true, "structured": true,
	"symbol": true, "system": true, "the": true, "this": true, "threshold": true,
	"to": true, "trace": true, "under": true, "unexpectedly": true, "unprotected": true,
	"unsanitized": true, "upgrade": true, "user": true, "validator": true,
	"what": true, "when": true, "where": true, "whether": true, "which": true,
	"why": true, "with": true, "without": true, "writes": true,
}

var (
	securityKeywords = []string{
		"taint", "injection", "sqli", "sql query", "unsanitized", "sanitize",
		"exec.command", "secret", "private key", "credential", "password",
		"exposure", "leak into", "overflow", "security", "audit whether",
		"보안", "취약", "인젝션", "비밀키", "노출", "유출", "오버플로우",
	}
	safetyKeywords = []string{
		"deadlock", "lock", "mutex", "race", "unprotected", "concurrent",
		"goroutine", "leak", "blocking", "accumulate", "shadow", "shadowed",
		"return nil", "fails", "panic", "overflow", "taint", "injection",
		"sql", "secret", "private key", "exposure", "security", "audit",
		"mutates", "mutation", "quorum", "unguarded", "safety", "liveness",
		"데드락", "교착", "레이스", "동시성", "뮤텍스", "고루틴", "누수", "블로킹",
		"보안", "취약", "인젝션", "비밀키", "노출", "실패", "오류", "버그", "안전성",
	}
	rootCauseKeywords = []string{
		"root cause", "deadlock", "intermittently", "unprotected", "accumulate",
		"unboundedly", "return nil", "fails", "mutates", "unexpectedly",
		"becomes empty", "without checking", " bug", "crash", " hangs", " hanging",
		"데드락", "교착", "원인", "왜 ", "실패", "누수", "반환", "버그",
	}
	rationaleKeywords = []string{
		"rationale", "design constraint", "constraint", "invariant", "policy",
		"adr", "intentional", "intentionally", "preserved", "never delete",
		"do not delete", "why was", "why is", "설계", "의도", "제약", "불변", "정책",
	}
	multiHopKeywords = []string{
		"which concrete", "implementation runs", "dispatches", "execution flow",
		"call path", "trace flow", "from ", "where must", "be registered",
		"how does", "실행 흐름", "호출 경로", "구현체", "어디에 등록",
	}
)

// Classify deterministically classifies query into a QueryKind, continuous
// lexical weight Alpha in [0.30, 0.85], safety/rationale flags, regex state,
// and extracted symbol identifiers.
func Classify(query string) Classification {
	q := strings.TrimSpace(query)
	if q == "" {
		return Classification{Kind: KindNL, Alpha: 0.30}
	}

	if pat, ok := detectRegex(q); ok {
		return Classification{
			Kind:         KindRegex,
			Alpha:        0.85,
			IsRegex:      true,
			RegexPattern: pat,
		}
	}

	syms := extractSymbols(q)
	lower := strings.ToLower(q)

	needsSafety := containsAny(lower, safetyKeywords)
	needsRationale := containsAny(lower, rationaleKeywords) ||
		strings.Contains(lower, "why ") ||
		strings.HasPrefix(lower, "why") ||
		strings.Contains(q, "왜")

	// Exact symbol or impact-of-symbol query without symptom/security/rationale prose.
	if isPureSymbolQuery(q, syms) {
		return Classification{
			Kind:             KindExact,
			Alpha:            0.85,
			NeedsSafetyCheck: needsSafety,
			NeedsRationale:   needsRationale,
			ExtractedSymbols: syms,
		}
	}

	var kind QueryKind
	switch {
	case strings.Contains(lower, "impact of") && len(syms) > 0:
		kind = KindExact
	case containsAny(lower, securityKeywords):
		kind = KindSecurity
		needsSafety = true
	case containsAny(lower, rationaleKeywords) && !containsAny(lower, rootCauseSymptomOnly):
		kind = KindRationale
		needsRationale = true
	case containsAny(lower, rootCauseKeywords):
		kind = KindRootCause
		needsSafety = true
	case containsAny(lower, multiHopKeywords):
		kind = KindMultiHop
	default:
		if len(syms) > 0 && len(strings.Fields(q)) <= 3 && !strings.HasSuffix(q, "?") {
			kind = KindExact
		} else {
			kind = KindNL
		}
	}

	alpha := computeAlpha(kind, syms)
	return Classification{
		Kind:             kind,
		Alpha:            alpha,
		NeedsSafetyCheck: needsSafety,
		NeedsRationale:   needsRationale,
		ExtractedSymbols: syms,
	}
}

var rootCauseSymptomOnly = []string{
	"deadlock", "intermittently", "fails", "return nil", "accumulate",
	"mutates", "unexpectedly", "becomes empty", "crash", "bug",
	"데드락", "실패", "누수", "버그",
}

func computeAlpha(kind QueryKind, syms []string) float64 {
	switch kind {
	case KindExact, KindRegex:
		return 0.85
	case KindMultiHop:
		if len(syms) > 0 {
			return 0.60
		}
		return 0.45
	case KindSecurity, KindRationale, KindRootCause:
		if len(syms) > 0 {
			return 0.55
		}
		return 0.30
	case KindNL:
		if len(syms) > 0 {
			return 0.60
		}
		return 0.30
	default:
		return 0.55
	}
}

func detectRegex(q string) (string, bool) {
	if strings.HasPrefix(q, "regex:") {
		pat := strings.TrimSpace(strings.TrimPrefix(q, "regex:"))
		if pat == "" {
			return "", false
		}
		return pat, true
	}

	// Never treat Go canonical IDs, receiver methods, or generic instantiations as regexes.
	if reCanonicalID.MatchString(q) && !strings.ContainsAny(q, " \t") {
		return "", false
	}
	if reGoRecvMeth.MatchString(q) && !strings.Contains(q, ".*") && !strings.Contains(q, `\s`) {
		return "", false
	}

	// Natural language questions with spaces and trailing '?' are not regex unless
	// explicit regex escapes or anchors are present.
	hasSpace := strings.ContainsAny(q, " \t")
	hasRegexEscape := strings.Contains(q, `\s`) || strings.Contains(q, `\d`) ||
		strings.Contains(q, `\w`) || strings.Contains(q, `\b`) ||
		strings.Contains(q, `\(`) || strings.Contains(q, `\)`)
	hasQuantifier := strings.Contains(q, ".*") || strings.Contains(q, ".+") ||
		strings.Contains(q, `)+`) || strings.Contains(q, `]*`) || strings.Contains(q, `]+`)
	hasAnchor := (strings.HasPrefix(q, "^") || strings.HasSuffix(q, "$")) && !hasSpace
	hasAlternation := !hasSpace && strings.Contains(q, "|")
	hasCharClass := strings.Contains(q, "[") && strings.Contains(q, "]") &&
		(strings.Contains(q, "-") || strings.Contains(q, "^")) &&
		!reGoRecvMeth.MatchString(q)

	if hasRegexEscape || hasQuantifier || hasAnchor || hasAlternation || hasCharClass {
		if _, err := syntax.Parse(q, syntax.Perl); err == nil {
			return q, true
		}
	}
	return "", false
}

func isPureSymbolQuery(q string, syms []string) bool {
	if len(syms) == 0 {
		return false
	}
	fields := strings.Fields(q)
	if len(fields) == 1 {
		return true
	}
	// Two-token symbol specification (e.g., "TxPool ReorgReset") without question words.
	if len(fields) == 2 && !strings.HasSuffix(q, "?") {
		for _, f := range fields {
			if proseStopWords[strings.ToLower(strings.Trim(f, ",.:;?!()"))] {
				return false
			}
		}
		return true
	}
	return false
}

func extractSymbols(q string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		s = strings.Trim(s, " ,;?!\"'`")
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}

	// Track byte ranges already claimed by structured symbol patterns so we
	// don't emit fragmented substrings of a qualified symbol as separate noise.
	claimed := make([]bool, len(q))
	claimMatches := func(re *regexp.Regexp) {
		for _, loc := range re.FindAllStringIndex(q, -1) {
			if isRangeClaimed(claimed, loc[0], loc[1]) {
				continue
			}
			tok := q[loc[0]:loc[1]]
			add(tok)
			for i := loc[0]; i < loc[1]; i++ {
				claimed[i] = true
			}
		}
	}

	claimMatches(reCanonicalID)
	claimMatches(reGoRecvMeth)
	claimMatches(reScopePath)
	claimMatches(reDottedIdent)

	fields := strings.Fields(q)
	isSingleToken := len(fields) == 1

	for _, loc := range reWordToken.FindAllStringIndex(q, -1) {
		if isRangeClaimed(claimed, loc[0], loc[1]) {
			continue
		}
		tok := q[loc[0]:loc[1]]
		if isCodeIdentifier(tok, isSingleToken) {
			add(tok)
		}
	}
	return out
}

func isRangeClaimed(claimed []bool, start, end int) bool {
	for i := start; i < end; i++ {
		if claimed[i] {
			return true
		}
	}
	return false
}

func isCodeIdentifier(tok string, allowSimpleCapitalized bool) bool {
	if len(tok) <= 1 {
		return false
	}
	if proseStopWords[strings.ToLower(tok)] {
		return false
	}
	if strings.ContainsRune(tok, '_') {
		return true
	}
	hasInternalUpper := false
	hasLower := false
	hasDigit := false
	for i, r := range tok {
		if i > 0 && unicode.IsUpper(r) {
			hasInternalUpper = true
		}
		if unicode.IsLower(r) {
			hasLower = true
		}
		if unicode.IsDigit(r) {
			hasDigit = true
		}
	}
	// CamelCase, PascalCase with internal capital, or alphanumeric API (e.g. V9, BFT).
	if hasInternalUpper && hasLower {
		return true
	}
	if hasDigit && (hasLower || unicode.IsUpper(rune(tok[0]))) {
		return true
	}
	if allowSimpleCapitalized && unicode.IsUpper(rune(tok[0])) {
		return true
	}
	return false
}

func containsAny(s string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}
