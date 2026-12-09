// Package router implements deterministic query classification and symbol
// extraction for CKS v2 hybrid retrieval.
package router

import (
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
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
	NegatedTerms     []string  `json:"negated_terms,omitempty"`
	IsRegex          bool      `json:"is_regex"`
	RegexPattern     string    `json:"regex_pattern,omitempty"`
}

var (
	reCanonicalID = regexp.MustCompile(`\b(?:go|py|ts|js|rs|c|cpp|java|sol|proto):[A-Za-z0-9_./:-]+(?:\(\*?[A-Za-z0-9_\[\]]+\)\.[A-Za-z0-9_]+)?(?:#[A-Za-z0-9_./:+-]+)?(?:@[A-Za-z0-9_./:+-]+)?`)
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
		"セキュリティ", "脆弱性", "インジェクション", "秘密鍵", "認証情報", "パスワード", "漏洩", "オーバーフロー", "汚染", "サニタイズ",
		"安全漏洞", "安全性", "安全审计", "安全", "注入", "私钥", "凭据", "密码", "泄漏", "泄露", "溢出", "污点",
	}
	safetyKeywords = []string{
		"deadlock", "lock", "mutex", "race", "unprotected", "concurrent",
		"goroutine", "leak", "blocking", "accumulate", "shadow", "shadowed",
		"return nil", "fails", "panic", "overflow", "taint", "injection",
		"sql", "secret", "private key", "exposure", "security", "audit",
		"mutates", "mutation", "quorum", "unguarded", "safety", "liveness",
		"데드락", "교착", "레이스", "동시성", "뮤텍스", "고루틴", "누수", "블로킹",
		"보안", "취약", "인젝션", "비밀키", "노출", "실패", "오류", "버그", "안전성",
		"デッドロック", "ロック", "ミューテックス", "レース", "競合", "並行", "ゴルーチン", "リーク", "ブロッキング",
		"パニック", "オーバーフロー", "セキュリティ", "脆弱性", "失敗", "エラー", "バグ", "安全性", "障害",
		"死锁", "锁", "互斥", "竞态", "并发", "协程", "泄漏", "阻塞", "崩溃", "溢出", "安全", "漏洞", "失败", "错误", "故障", "安全性",
	}
	rootCauseKeywords = []string{
		"root cause", "deadlock", "intermittently", "unprotected", "accumulate",
		"unboundedly", "return nil", "fails", "mutates", "unexpectedly",
		"becomes empty", "without checking", " bug", "crash", " hangs", " hanging",
		"데드락", "교착", "원인", "왜 ", "실패", "누수", "반환", "버그",
		"根本原因", "原因", "障害", "デッドロック", "レース", "リーク", "失敗", "クラッシュ", "ハング", "バグ", "なぜ",
		"故障", "死锁", "竞态", "泄漏", "失败", "崩溃", "挂起", "卡死", "为什么",
	}
	rationaleKeywords = []string{
		"rationale", "design constraint", "constraint", "invariant", "policy",
		"adr", "intentional", "intentionally", "preserved", "never delete",
		"do not delete", "why was", "why is", "설계", "의도", "제약", "불변", "정책",
		"なぜ", "理由", "制約", "設計", "意図", "不変", "方針", "ポリシー", "経緯", "歴史", "過去",
		"为什么", "为何", "约束", "设计", "意图", "不变", "策略", "政策", "历史", "过去",
	}
	multiHopKeywords = []string{
		"which concrete", "implementation runs", "dispatches", "execution flow",
		"call path", "trace flow", "trace from ", "flow from ", "call path from ",
		"where must", "be registered",
		"how does", "실행 흐름", "호출 경로", "구현체", "어디에 등록",
		"どの実装", "実行フロー", "呼び出し経路", "コールパス", "ディスパッチ", "どこに登録", "どのように動作",
		"哪个实现", "具体实现", "执行流", "调用链", "调用路径", "分发", "在哪里注册", "如何工作",
	}
)

// Classify deterministically classifies query into a QueryKind, continuous
// lexical weight Alpha in [0.22, 0.85], safety/rationale flags, regex state,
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

	negSpans := detectNegationSpans(q)
	negTerms := extractNegatedTermsFromSpans(q, negSpans)
	syms := extractSymbols(q, negSpans)
	lower := strings.ToLower(q)
	hasCJK := containsCJKOrHangul(q)

	needsSafety := containsAnyWordBoundary(lower, safetyKeywords)
	hasRationaleKW := containsAnyWordBoundary(lower, rationaleKeywords)
	needsRationale := hasRationaleKW ||
		containsWithWordBoundary(lower, "why") ||
		strings.Contains(q, "왜") ||
		strings.Contains(q, "なぜ") ||
		strings.Contains(q, "どうして") ||
		strings.Contains(q, "为什么") ||
		strings.Contains(q, "为何")

	// Exact symbol or impact-of-symbol query without symptom/security/rationale prose.
	if isPureSymbolQuery(q, syms) {
		return Classification{
			Kind:             KindExact,
			Alpha:            0.85,
			NeedsSafetyCheck: needsSafety,
			NeedsRationale:   needsRationale,
			ExtractedSymbols: syms,
			NegatedTerms:     negTerms,
		}
	}

	var kind QueryKind
	switch {
	case strings.Contains(lower, "impact of") && len(syms) > 0:
		kind = KindExact
	case containsAnyWordBoundary(lower, securityKeywords):
		kind = KindSecurity
		needsSafety = true
	case hasRationaleKW && !containsAny(lower, rootCauseSymptomOnly):
		kind = KindRationale
		needsRationale = true
	case containsAnyWordBoundary(lower, rootCauseKeywords):
		kind = KindRootCause
		needsSafety = true
	case containsAny(lower, multiHopKeywords):
		kind = KindMultiHop
	default:
		if !hasCJK && len(syms) > 0 && len(strings.Fields(q)) <= 3 && !strings.HasSuffix(q, "?") {
			kind = KindExact
		} else {
			kind = KindNL
		}
	}

	alpha := computeAlpha(q, kind, syms)
	return Classification{
		Kind:             kind,
		Alpha:            alpha,
		NeedsSafetyCheck: needsSafety,
		NeedsRationale:   needsRationale,
		ExtractedSymbols: syms,
		NegatedTerms:     negTerms,
	}
}

var rootCauseSymptomOnly = []string{
	"deadlock", "intermittently", "fails", "return nil", "accumulate",
	"mutates", "unexpectedly", "becomes empty", "crash", "bug",
	"데드락", "실패", "누수", "버그",
	"デッドロック", "障害", "失敗", "リーク", "クラッシュ", "バグ", "ハング",
	"死锁", "故障", "失败", "泄漏", "崩溃", "挂起", "卡死",
}

func computeAlpha(q string, kind QueryKind, syms []string) float64 {
	if kind == KindExact || kind == KindRegex {
		return 0.85
	}

	if containsCJKOrHangul(q) {
		totalTokens := countQueryTokensWithCJK(q, syms)
		rCode := 0.0
		if totalTokens > 0 {
			rCode = float64(len(syms)) / float64(totalTokens)
			if rCode > 1.0 {
				rCode = 1.0
			}
		}
		hasExactSym := 0.0
		if len(syms) > 0 {
			hasExactSym = 1.0
		}
		alpha := 0.22 + 0.63*rCode + 0.15*hasExactSym
		if alpha < 0.22 {
			return 0.22
		}
		if alpha > 0.85 {
			return 0.85
		}
		return alpha
	}

	switch kind {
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
	if len(syms) == 0 || containsCJKOrHangul(q) {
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

func extractSymbols(q string, negSpans [][2]int) []string {
	var out []string
	seen := make(map[string]bool)
	record := func(s string, inNeg bool) {
		s = strings.Trim(s, " ,;?!\"'`")
		if s == "" || inNeg || seen[s] {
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
			record(tok, isRangeInSpans(loc[0], loc[1], negSpans))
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
	isSingleToken := len(fields) == 1 && !strings.HasSuffix(q, "?")

	for _, loc := range reWordToken.FindAllStringIndex(q, -1) {
		if isRangeClaimed(claimed, loc[0], loc[1]) {
			continue
		}
		tok := q[loc[0]:loc[1]]
		singlePascal := isSingleToken && loc[0] == 0 && loc[1] == len(q)
		allowCap := singlePascal || isAdjacentToCJKOrHangul(q, loc[0], loc[1])
		if isCodeIdentifier(tok, allowCap, singlePascal) {
			record(tok, isRangeInSpans(loc[0], loc[1], negSpans))
		}
	}
	return out
}

func isRangeInSpans(start, end int, spans [][2]int) bool {
	for _, sp := range spans {
		if start >= sp[0] && end <= sp[1] {
			return true
		}
	}
	return false
}

func isRangeClaimed(claimed []bool, start, end int) bool {
	for i := start; i < end; i++ {
		if claimed[i] {
			return true
		}
	}
	return false
}

func isCodeIdentifier(tok string, allowSimpleCapitalized, allowStopWordPascal bool) bool {
	if len(tok) <= 1 {
		return false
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
	isPascalStopWord := allowStopWordPascal && unicode.IsUpper(rune(tok[0])) && hasLower
	if !isPascalStopWord && proseStopWords[strings.ToLower(tok)] {
		return false
	}
	if strings.ContainsRune(tok, '_') {
		return true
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

func containsAnyWordBoundary(s string, patterns []string) bool {
	for _, p := range patterns {
		if containsWithWordBoundary(s, p) {
			return true
		}
	}
	return false
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsWithWordBoundary(s, pat string) bool {
	if pat == "" {
		return false
	}
	needLeft := isASCIIWordByte(pat[0])
	needRight := isASCIIWordByte(pat[len(pat)-1])
	offset := 0
	for {
		idx := strings.Index(s[offset:], pat)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(pat)
		leftOK := !needLeft || start == 0 || !isASCIIWordByte(s[start-1])
		rightOK := !needRight || end == len(s) || !isASCIIWordByte(s[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func containsHangul(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

func containsCJKOrHangul(s string) bool {
	if containsHangul(s) {
		return true
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) ||
			unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Hangul, r) ||
		unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r)
}

func isAdjacentToCJKOrHangul(q string, start, end int) bool {
	adjacent := false
	if start > 0 {
		if r, _ := utf8.DecodeLastRuneInString(q[:start]); r != utf8.RuneError && isCJKRune(r) {
			adjacent = true
		}
	}
	if !adjacent && end < len(q) {
		if r, _ := utf8.DecodeRuneInString(q[end:]); r != utf8.RuneError && isCJKRune(r) {
			adjacent = true
		}
	}
	if !adjacent {
		return false
	}
	// Do not treat pure uppercase 2-4 letter acronyms (or all-caps tokens)
	// adjacent to CJK as extracted code symbols; require length >= 5 and non-all-caps.
	tok := q[start:end]
	if len(tok) < 5 {
		return false
	}
	for _, r := range tok {
		if unicode.IsLower(r) {
			return true
		}
	}
	return false
}

type scriptClass uint8

const (
	scriptOther scriptClass = iota
	scriptASCII
	scriptHangul
	scriptHan
	scriptHiragana
	scriptKatakana
)

func classifyRuneScript(r rune) scriptClass {
	switch {
	case unicode.Is(unicode.Hangul, r):
		return scriptHangul
	case unicode.Is(unicode.Han, r):
		return scriptHan
	case unicode.Is(unicode.Hiragana, r):
		return scriptHiragana
	case unicode.Is(unicode.Katakana, r) || r == '\u30fc':
		return scriptKatakana
	case r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'):
		return scriptASCII
	default:
		return scriptOther
	}
}

// countQueryTokensWithCJK counts total tokens in a CJK/code-switching query,
// treating each extracted code symbol as 1 token and segmenting remaining
// unspaced Han/Hiragana/Katakana runs by script transitions and 2-char Han words.
func countQueryTokensWithCJK(q string, syms []string) int {
	total := len(syms)
	remaining := q
	if len(syms) > 0 {
		sortedSyms := make([]string, len(syms))
		copy(sortedSyms, syms)
		sort.Slice(sortedSyms, func(i, j int) bool {
			return len(sortedSyms[i]) > len(sortedSyms[j])
		})
		for _, sym := range sortedSyms {
			remaining = strings.ReplaceAll(remaining, sym, " ")
		}
	}

	for _, field := range strings.Fields(remaining) {
		cleaned := strings.Trim(field, " ,.:;?!\"'`()[]{}")
		if cleaned == "" {
			continue
		}
		total += countFieldTokens(cleaned)
	}
	if total < len(syms) {
		return len(syms)
	}
	return total
}

func countFieldTokens(field string) int {
	tokens := 0
	var curScript scriptClass
	curRunes := 0
	flush := func() {
		if curRunes == 0 || curScript == scriptOther {
			curRunes = 0
			return
		}
		switch curScript {
		case scriptHan:
			// Unspaced Chinese/Kanji phrases average ~2 characters per lexical word.
			tokens += (curRunes + 1) / 2
		default:
			tokens++
		}
		curRunes = 0
	}

	for _, r := range field {
		sc := classifyRuneScript(r)
		if sc == scriptOther {
			flush()
			curScript = scriptOther
			continue
		}
		if curRunes > 0 && sc != curScript {
			flush()
		}
		curScript = sc
		curRunes++
	}
	flush()
	return tokens
}

var negationStopWords = map[string]bool{
	// English
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "been": true, "being": true, "but": true, "by": true,
	"etc": true, "excluding": true, "for": true, "from": true, "had": true,
	"has": true, "have": true, "in": true, "instead": true, "into": true,
	"is": true, "it": true, "its": true, "not": true, "of": true, "on": true,
	"only": true, "or": true, "that": true, "the": true, "their": true,
	"this": true, "to": true, "was": true, "were": true, "which": true,
	"with": true, "without": true,
	// Korean
	"및": true, "등": true, "것": true, "수": true,
	"말고": true, "아님": true, "제외": true, "제외하고": true, "제외한": true,
	// Japanese
	"から": true, "まで": true, "より": true, "など": true, "こと": true,
	"もの": true, "ため": true, "よう": true, "する": true, "した": true,
	"して": true, "いる": true, "ある": true, "ない": true,
	"ではなく": true, "ではなくて": true, "以外": true,
	// Chinese
	"的": true, "了": true, "在": true, "是": true, "和": true,
	"与": true, "或": true, "等": true, "不是": true, "而非": true,
}

func extractNegatedTermsFromSpans(q string, spans [][2]int) []string {
	if len(spans) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, sp := range spans {
		if sp[0] >= sp[1] || sp[0] < 0 || sp[1] > len(q) {
			continue
		}
		for _, tok := range tokenizeNegatedClause(q[sp[0]:sp[1]]) {
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	return out
}

func tokenizeNegatedClause(clause string) []string {
	var tokens []string
	var buf strings.Builder
	curScript := scriptOther

	flush := func() {
		if buf.Len() == 0 || curScript == scriptOther {
			buf.Reset()
			return
		}
		tok := buf.String()
		buf.Reset()
		switch curScript {
		case scriptASCII:
			tok = strings.ToLower(tok)
			if len(tok) < 2 || negationStopWords[tok] {
				return
			}
		case scriptHiragana, scriptKatakana:
			if utf8.RuneCountInString(tok) < 2 || negationStopWords[tok] {
				return
			}
		case scriptHangul, scriptHan:
			if negationStopWords[tok] {
				return
			}
		}
		tokens = append(tokens, tok)
	}

	for _, r := range clause {
		sc := classifyRuneScript(r)
		if sc == scriptOther {
			flush()
			curScript = scriptOther
			continue
		}
		if buf.Len() > 0 && sc != curScript {
			flush()
		}
		curScript = sc
		buf.WriteRune(r)
	}
	flush()
	return tokens
}

func detectNegationSpans(q string) [][2]int {
	type postMarker struct {
		text string
		isKO bool
		isJA bool
	}
	postMarkers := []postMarker{
		{text: "제외하고", isKO: true},
		{text: "제외한", isKO: true},
		{text: "제외", isKO: true},
		{text: "말고", isKO: true},
		{text: "아님", isKO: true},
		{text: "ではなくて", isJA: true},
		{text: "ではなく", isJA: true},
		{text: "以外の", isJA: true},
		{text: "以外で", isJA: true},
		{text: "以外を", isJA: true},
		{text: "以外に", isJA: true},
		{text: "以外は", isJA: true},
		{text: "以外が", isJA: true},
		{text: "以外", isJA: true},
	}

	var spans [][2]int

	// 1. Scan post-positional negation markers (KO, JA).
	for i := 0; i < len(q); {
		matched := false
		for _, pm := range postMarkers {
			if !strings.HasPrefix(q[i:], pm.text) {
				continue
			}
			mStart := i
			mEnd := i + len(pm.text)
			if mStart == 0 {
				continue
			}
			if pm.isKO && mEnd < len(q) {
				if nr, _ := utf8.DecodeRuneInString(q[mEnd:]); unicode.Is(unicode.Hangul, nr) {
					continue
				}
			}
			if pm.isJA && mEnd < len(q) && pm.text == "以外" {
				if nr, _ := utf8.DecodeRuneInString(q[mEnd:]); unicode.Is(unicode.Han, nr) {
					continue
				}
			}
			start, end := findPostNegClauseBounds(q, mStart, mEnd)
			if start < end {
				spans = append(spans, [2]int{start, end})
			}
			i = mEnd
			matched = true
			break
		}
		if !matched {
			_, size := utf8.DecodeRuneInString(q[i:])
			if size <= 0 {
				break
			}
			i += size
		}
	}

	// 2. Scan pre-positional negation markers (EN, ZH).
	for i := 0; i < len(q); {
		if hasASCIIPrefixFold(q[i:], "instead of ") && (i == 0 || !isASCIIWordByte(q[i-1])) {
			mEnd := i + len("instead of ")
			start, end := findPreNegClauseBounds(q, i, mEnd)
			if start < end {
				spans = append(spans, [2]int{start, end})
				i = end
				continue
			}
		}
		if hasASCIIPrefixFold(q[i:], "excluding ") && (i == 0 || !isASCIIWordByte(q[i-1])) {
			mEnd := i + len("excluding ")
			start, end := findPreNegClauseBounds(q, i, mEnd)
			if start < end {
				spans = append(spans, [2]int{start, end})
				i = end
				continue
			}
		}
		if hasASCIIPrefixFold(q[i:], "not ") && isScopingNotPrefix(q, i) {
			mEnd := i + len("not ")
			if !hasASCIIPrefixFold(q[mEnd:], "only ") {
				start, end := findPreNegClauseBounds(q, i, mEnd)
				if start < end {
					spans = append(spans, [2]int{start, end})
					i = end
					continue
				}
			}
		}
		if strings.HasPrefix(q[i:], "不是") && !strings.HasSuffix(q[:i], "是") {
			mEnd := i + len("不是")
			start, end := findPreNegClauseBounds(q, i, mEnd)
			if start < end {
				spans = append(spans, [2]int{start, end})
				i = end
				continue
			}
		}
		if strings.HasPrefix(q[i:], "而非") {
			mEnd := i + len("而非")
			start, end := findPreNegClauseBounds(q, i, mEnd)
			if start < end {
				spans = append(spans, [2]int{start, end})
				i = end
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(q[i:])
		if size <= 0 {
			break
		}
		i += size
	}

	return spans
}

func findPostNegClauseBounds(q string, mStart, mEnd int) (int, int) {
	// Check if immediately closed by a paren/bracket after the marker.
	rest := strings.TrimLeft(q[mEnd:], " \t")
	var matchOpen rune
	if strings.HasPrefix(rest, ")") {
		matchOpen = '('
	} else if strings.HasPrefix(rest, "）") {
		matchOpen = '（'
	} else if strings.HasPrefix(rest, "]") {
		matchOpen = '['
	}

	clauseStart := 0
	if matchOpen != 0 {
		for pos := mStart; pos > 0; {
			r, size := utf8.DecodeLastRuneInString(q[:pos])
			if r == matchOpen {
				clauseStart = pos
				break
			}
			pos -= size
		}
	} else {
		for pos := mStart; pos > 0; {
			r, size := utf8.DecodeLastRuneInString(q[:pos])
			if isClauseLeftDelimiter(q, pos, r) {
				clauseStart = pos
				break
			}
			pos -= size
		}
	}
	return trimSpaceBounds(q, clauseStart, mStart)
}

func findPreNegClauseBounds(q string, mStart, mEnd int) (int, int) {
	// Check if preceded by an opening paren/bracket before the marker.
	var matchClose rune
	pos := mStart
	for pos > 0 {
		r, size := utf8.DecodeLastRuneInString(q[:pos])
		if unicode.IsSpace(r) {
			pos -= size
			continue
		}
		switch r {
		case '(':
			matchClose = ')'
		case '（':
			matchClose = '）'
		case '[':
			matchClose = ']'
		}
		break
	}

	clauseEnd := len(q)
	if matchClose != 0 {
		for p := mEnd; p < len(q); {
			r, size := utf8.DecodeRuneInString(q[p:])
			if r == matchClose {
				clauseEnd = p
				break
			}
			p += size
		}
	} else {
		for p := mEnd; p < len(q); {
			r, size := utf8.DecodeRuneInString(q[p:])
			if isClauseRightDelimiter(q, p, r, size) {
				clauseEnd = p
				break
			}
			p += size
		}
	}
	return trimSpaceBounds(q, mEnd, clauseEnd)
}

func isClauseLeftDelimiter(q string, posAfter int, r rune) bool {
	switch r {
	case '(', '（', '[', '{', ',', '，', '、', ';', '；', ':', '：', '—', '\n':
		return true
	case ' ':
		// Stop on " - " separator without breaking hyphenated words like e-commerce.
		if posAfter >= 3 && q[posAfter-3:posAfter] == " - " {
			return true
		}
	}
	return false
}

func isClauseRightDelimiter(q string, pos int, r rune, size int) bool {
	switch r {
	case ')', '）', ']', '}', ',', '，', '、', ';', '；', '。', '?', '？', '!', '！', '—', '\n':
		return true
	case '.':
		// Stop on sentence-ending period (followed by whitespace or EOF), not pkg.Symbol.
		next := pos + size
		if next == len(q) {
			return true
		}
		if nr, _ := utf8.DecodeRuneInString(q[next:]); unicode.IsSpace(nr) {
			return true
		}
	case ' ':
		if strings.HasPrefix(q[pos:], " - ") {
			return true
		}
	}
	return false
}

func isScopingNotPrefix(q string, idx int) bool {
	pos := idx
	for pos > 0 {
		r, size := utf8.DecodeLastRuneInString(q[:pos])
		if unicode.IsSpace(r) {
			pos -= size
			continue
		}
		switch r {
		case '(', '（', '[', ',', '，', '、', ';', '；', ':', '：', '—', '\n':
			return true
		case '-':
			// Allow " - not ..." when hyphen is preceded by space or start.
			before := pos - size
			if before == 0 {
				return true
			}
			br, _ := utf8.DecodeLastRuneInString(q[:before])
			return unicode.IsSpace(br)
		default:
			return false
		}
	}
	return true
}

func trimSpaceBounds(q string, start, end int) (int, int) {
	for start < end {
		r, size := utf8.DecodeRuneInString(q[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		start += size
	}
	for start < end {
		r, size := utf8.DecodeLastRuneInString(q[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return start, end
}

func hasASCIIPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		a := s[i]
		b := prefix[i]
		if a == b {
			continue
		}
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}
