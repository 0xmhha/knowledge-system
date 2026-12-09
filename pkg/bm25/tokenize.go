package bm25

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tokenize converts an arbitrary string into BM25 tokens with code-aware
// and multilingual (Korean/Japanese/Chinese) splitting. The output preserves
// the joined identifier (lowercased) AND its sub-words so a query for either
// form scores. Concretely:
//
//   - "parseFile"          → ["parsefile", "parse", "file"]
//   - "HTTPServer"         → ["httpserver", "http", "server"]
//   - "read_file"          → ["read_file", "read", "file"]
//   - "pkg.Type.Method"    → ["pkg", "type", "method"]
//   - "json-rpc/v1"        → ["json", "rpc", "v1"]
//   - "TxPool에서"          → ["txpool", "tx", "pool", "에서"]
//   - "검증하는"            → ["검증하는", "검증", "증하", "하는"]
//   - "policyEvaluatorのロール" → ["policyevaluator", "policy", "evaluator", "ロール", "ロー", "ール"]
//
// All Latin tokens are lowercased. Single-rune ASCII/Hangul/Kana tokens are
// dropped to reduce particle/noise clutter, while >= 2-rune tokens and 1-rune
// Han (CJK ideograph) morphemes are preserved. Caller-supplied tokens across
// separate words are not deduped — repetition is meaningful to BM25's TF term.
func Tokenize(s string) []string {
	if s == "" {
		return nil
	}
	out := make([]string, 0, 8)
	for _, raw := range splitOnSeparators(s) {
		if raw == "" {
			continue
		}
		for _, seg := range splitByScript(raw) {
			switch seg.kind {
			case scriptHangul, scriptHan, scriptHiragana, scriptKatakana:
				out = appendCJKTokens(out, seg)
			default:
				lower := strings.ToLower(seg.text)
				if shouldKeepToken(lower) {
					out = append(out, lower)
				}
				for _, sub := range splitCamelOrSnake(seg.text) {
					sl := strings.ToLower(sub)
					if shouldKeepToken(sl) && sl != lower {
						out = append(out, sl)
					}
				}
			}
		}
	}
	return out
}

type scriptKind uint8

const (
	scriptOther scriptKind = iota
	scriptCode
	scriptHangul
	scriptHan
	scriptHiragana
	scriptKatakana
)

type scriptSegment struct {
	text string
	kind scriptKind
}

func classifyRune(r rune, prev scriptKind) scriptKind {
	switch {
	case r == 'ー':
		if prev == scriptHiragana {
			return scriptHiragana
		}
		return scriptKatakana
	case r == '々':
		return scriptHan
	case unicode.Is(unicode.Hangul, r):
		return scriptHangul
	case unicode.Is(unicode.Han, r):
		return scriptHan
	case unicode.Is(unicode.Hiragana, r):
		return scriptHiragana
	case unicode.Is(unicode.Katakana, r):
		return scriptKatakana
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') || r == '_' || r == '-' ||
		unicode.Is(unicode.Latin, r):
		return scriptCode
	default:
		return scriptOther
	}
}

// splitByScript splits a separator-free token on script boundaries
// (Latin/code identifiers vs Hangul vs Han vs Hiragana vs Katakana).
func splitByScript(s string) []scriptSegment {
	var segs []scriptSegment
	var prevKind scriptKind
	start := 0
	for i, r := range s {
		k := classifyRune(r, prevKind)
		if i == 0 {
			prevKind = k
			continue
		}
		if k != prevKind {
			segs = append(segs, scriptSegment{text: s[start:i], kind: prevKind})
			start = i
			prevKind = k
		}
	}
	if start < len(s) {
		segs = append(segs, scriptSegment{text: s[start:], kind: prevKind})
	}
	return segs
}

// koreanSuffixes lists common Korean nominal postpositions and verbal
// endings, ordered longest-first so "에서"/"으로" match before "에"/"로".
var koreanSuffixes = [][]rune{
	[]rune("에서"), []rune("으로"), []rune("부터"), []rune("까지"),
	[]rune("처럼"), []rune("보다"), []rune("에게"), []rune("한테"),
	[]rune("하는"), []rune("되는"), []rune("했던"), []rune("하고"),
	[]rune("되며"), []rune("해서"), []rune("인지"), []rune("인가"),
	[]rune("은"), []rune("는"), []rune("이"), []rune("가"),
	[]rune("을"), []rune("를"), []rune("의"), []rune("에"),
	[]rune("로"), []rune("와"), []rune("과"), []rune("도"),
	[]rune("만"),
}

func appendCJKTokens(out []string, seg scriptSegment) []string {
	emitted := make(map[string]struct{}, 8)
	emit := func(tok string) {
		if !shouldKeepToken(tok) {
			return
		}
		if _, dup := emitted[tok]; dup {
			return
		}
		emitted[tok] = struct{}{}
		out = append(out, tok)
	}

	emit(seg.text)

	runes := []rune(seg.text)
	if seg.kind == scriptHangul && len(runes) >= 3 {
		if stem := stripKoreanSuffix(runes); stem != "" {
			emit(stem)
		}
	}

	if len(runes) >= 2 {
		for i := 0; i+1 < len(runes); i++ {
			emit(string(runes[i : i+2]))
		}
	}
	return out
}

// stripKoreanSuffix returns the longest-match stem (>= 2 runes) for a
// Hangul run (>= 3 runes), or "" if no suffix matches with a valid stem.
func stripKoreanSuffix(runes []rune) string {
	for _, suf := range koreanSuffixes {
		if len(runes)-len(suf) < 2 {
			continue
		}
		match := true
		offset := len(runes) - len(suf)
		for j, sr := range suf {
			if runes[offset+j] != sr {
				match = false
				break
			}
		}
		if match {
			return string(runes[:offset])
		}
	}
	return ""
}

// shouldKeepToken drops 1-rune ASCII/Hangul/Kana noise tokens while keeping
// >= 2-rune tokens and 1-rune Han (CJK ideograph) morphemes.
func shouldKeepToken(tok string) bool {
	n := utf8.RuneCountInString(tok)
	if n >= 2 {
		return true
	}
	if n == 1 {
		r, _ := utf8.DecodeRuneInString(tok)
		return unicode.Is(unicode.Han, r)
	}
	return false
}

// splitOnSeparators splits s on whitespace and punctuation/symbols (including
// CJK punctuation). Underscore and dash are NOT separators here — they are
// part of identifiers and handled by splitCamelOrSnake so the joined
// form (e.g. "read_file") survives as a token.
func splitOnSeparators(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		if r == '_' || r == '-' {
			return false
		}
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
}

// splitCamelOrSnake decomposes a single identifier on camelCase, snake_case,
// kebab-case, and digit boundaries. Returns the constituent words in order.
// Examples:
//
//	"parseFile"   → ["parse", "File"]
//	"HTTPServer"  → ["HTTP", "Server"]
//	"URLParser"   → ["URL", "Parser"]
//	"read_file"   → ["read", "file"]
//	"json-rpc"    → ["json", "rpc"]
//	"v1Beta2"     → ["v", "1", "Beta", "2"]
func splitCamelOrSnake(s string) []string {
	if s == "" {
		return nil
	}
	runes := []rune(s)
	out := []string{}
	start := 0

	emit := func(end int) {
		if end > start {
			out = append(out, string(runes[start:end]))
		}
	}

	for i := 1; i < len(runes); i++ {
		c := runes[i]
		prev := runes[i-1]

		// Underscore / dash separator: emit the segment before, skip the
		// separator. The post-statement (i++) advances past it on the
		// next loop iteration.
		if c == '_' || c == '-' {
			emit(i)
			start = i + 1
			continue
		}

		// camelCase boundary 1: lower → upper. "parseFile" splits at F.
		if unicode.IsUpper(c) && unicode.IsLower(prev) {
			emit(i)
			start = i
			continue
		}

		// camelCase boundary 2: ALL-CAPS run followed by Capital+lower.
		// "URLParser" splits between L and P. Detect when prev is upper,
		// c is upper, and i+1 is lower — c starts the new word.
		if unicode.IsUpper(c) && unicode.IsUpper(prev) &&
			i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
			emit(i)
			start = i
			continue
		}

		// Letter ↔ digit boundary. "v1" → ["v", "1"].
		if unicode.IsDigit(c) && unicode.IsLetter(prev) {
			emit(i)
			start = i
			continue
		}
		if unicode.IsLetter(c) && unicode.IsDigit(prev) {
			emit(i)
			start = i
			continue
		}
	}
	emit(len(runes))
	return out
}
