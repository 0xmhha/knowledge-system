package sanitizer

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	maxSnippetRunes       = 96
	maxBase64Candidates   = 128
	maxBase64CandidateLen = 65536
)

var base64CandidateRe = regexp.MustCompile(`[A-Za-z0-9+/_-]{12,}={0,2}`)

// confusableRunes maps common Cyrillic, Greek, and punctuation visual homoglyphs
// to their canonical ASCII equivalents for evasion-resistant scanning.
var confusableRunes = map[rune]rune{
	// Cyrillic lowercase
	'\u0430': 'a', // а
	'\u0441': 'c', // с
	'\u0501': 'd', // ԁ
	'\u0435': 'e', // е
	'\u0451': 'e', // ё
	'\u04BB': 'h', // һ
	'\u0456': 'i', // і
	'\u0457': 'i', // ї
	'\u0458': 'j', // ј
	'\u04CF': 'l', // ӏ
	'\u043E': 'o', // о
	'\u0440': 'p', // р
	'\u0455': 's', // ѕ
	'\u0475': 'v', // ѵ
	'\u051D': 'w', // ԝ
	'\u0445': 'x', // х
	'\u0443': 'y', // у

	// Cyrillic uppercase
	'\u0410': 'A', // А
	'\u0412': 'B', // В
	'\u0421': 'C', // С
	'\u0415': 'E', // Е
	'\u0401': 'E', // Ё
	'\u041D': 'H', // Н
	'\u0406': 'I', // І
	'\u04C0': 'I', // Ӏ
	'\u0408': 'J', // Ј
	'\u041A': 'K', // К
	'\u041C': 'M', // М
	'\u041E': 'O', // О
	'\u0420': 'P', // Р
	'\u0405': 'S', // Ѕ
	'\u0422': 'T', // Т
	'\u0425': 'X', // Х
	'\u04AE': 'Y', // Ү

	// Greek uppercase
	'\u0391': 'A', // Α
	'\u0392': 'B', // Β
	'\u0395': 'E', // Ε
	'\u0396': 'Z', // Ζ
	'\u0397': 'H', // Η
	'\u0399': 'I', // Ι
	'\u039A': 'K', // Κ
	'\u039C': 'M', // Μ
	'\u039D': 'N', // Ν
	'\u039F': 'O', // Ο
	'\u03A1': 'P', // Ρ
	'\u03A4': 'T', // Τ
	'\u03A5': 'Y', // Υ
	'\u03A7': 'X', // Χ

	// Greek lowercase
	'\u03B1': 'a', // α
	'\u03B5': 'e', // ε
	'\u03B9': 'i', // ι
	'\u03BA': 'k', // κ
	'\u03BD': 'v', // ν
	'\u03BF': 'o', // ο
	'\u03C1': 'p', // ρ
	'\u03C2': 'c', // ς
	'\u03C4': 't', // τ
	'\u03C5': 'u', // υ
	'\u03C7': 'x', // χ

	// Latin / punctuation confusables not collapsed by NFKC
	'\u0131': 'i', // ı (dotless i)
	'\u0261': 'g', // ɡ (script g)
	'\u2010': '-', // ‐ (hyphen)
	'\u2011': '-', // ‑ (non-breaking hyphen)
	'\u2212': '-', // − (minus sign)
}

// Finding describes a single security rule match detected during sanitization.
type Finding struct {
	Rule        string
	Category    string
	Snippet     string
	ViaEncoding string
}

// Result contains the outcome of scanning text through a Sanitizer.
type Result struct {
	Blocked            bool
	Findings           []Finding
	Normalized         string
	ContentSHA256      string
	HasControlSpoofing bool
}

// Options configures a Sanitizer instance.
type Options struct {
	CheckBase64       bool
	BlockBiDiOverride bool
	CustomRules       []Rule
}

// Sanitizer performs multi-layer anti-poisoning normalization and rule scanning.
type Sanitizer struct {
	opts  Options
	rules []Rule
}

// New constructs a Sanitizer with the built-in rules plus any CustomRules in opts.
func New(opts Options) *Sanitizer {
	rules := make([]Rule, 0, len(defaultRules)+len(opts.CustomRules))
	rules = append(rules, defaultRules...)
	for _, r := range opts.CustomRules {
		if r.Pattern == nil {
			continue
		}
		rules = append(rules, r)
	}
	return &Sanitizer{
		opts:  opts,
		rules: rules,
	}
}

// Default constructs a Sanitizer with Base64 payload scanning and BiDi override blocking enabled.
func Default() *Sanitizer {
	return New(Options{
		CheckBase64:       true,
		BlockBiDiOverride: true,
	})
}

// Normalize canonicalizes input for security scanning:
//  1. Strips zero-width and BiDi spoofing runes (recording BiDi overrides in strippedSpoofing).
//  2. Applies Unicode NFKC normalization so fullwidth and mathematical lookalikes collapse to ASCII.
//  3. Maps common Cyrillic/Greek confusable homoglyphs to ASCII equivalents.
func Normalize(input string) (normalized string, strippedSpoofing bool) {
	if isASCII(input) {
		return input, false
	}

	preStripped, spoofingBefore := stripInvisibleRunes(input)
	nfkc := norm.NFKC.String(preStripped)

	var b strings.Builder
	b.Grow(len(nfkc))
	spoofingAfter := false
	for _, r := range nfkc {
		if isBiDiOverrideRune(r) {
			spoofingAfter = true
			continue
		}
		if isStrippedInvisibleRune(r) {
			continue
		}
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if mapped, ok := confusableRunes[r]; ok {
			b.WriteRune(mapped)
			continue
		}
		// NFKC composes Latin base+combining pairs (e.g. e+\u0301 -> \u00e9);
		// strip Latin diacritics via NFD without touching Hangul/Kana/Han.
		if r > 0x7F && unicode.Is(unicode.Latin, r) {
			for _, dr := range norm.NFD.String(string(r)) {
				if unicode.Is(unicode.Mn, dr) {
					continue
				}
				if mapped, ok := confusableRunes[dr]; ok {
					b.WriteRune(mapped)
					continue
				}
				b.WriteRune(dr)
			}
			continue
		}
		b.WriteRune(r)
	}

	return b.String(), spoofingBefore || spoofingAfter
}

// Scan normalizes text and evaluates all configured rules, BiDi spoofing checks,
// and optional Base64-encoded payload re-scanning.
func (s *Sanitizer) Scan(text string) Result {
	normalized, hasSpoofing, findings := s.scanSingle(text)
	return Result{
		Blocked:            len(findings) > 0,
		Findings:           findings,
		Normalized:         normalized,
		ContentSHA256:      sha256Hex(normalized),
		HasControlSpoofing: hasSpoofing,
	}
}

// ScanFields scans multiple independent fields and aggregates their findings,
// normalized content, and SHA-256 digest.
func (s *Sanitizer) ScanFields(fields ...string) Result {
	if len(fields) == 0 {
		return Result{
			ContentSHA256: sha256Hex(""),
		}
	}

	normFields := make([]string, len(fields))
	var findings []Finding
	hasSpoofing := false

	for i, field := range fields {
		normField, spoofing, fieldFindings := s.scanSingle(field)
		normFields[i] = normField
		if spoofing {
			hasSpoofing = true
		}
		findings = append(findings, fieldFindings...)
	}

	joined := strings.Join(normFields, "\n")
	return Result{
		Blocked:            len(findings) > 0,
		Findings:           findings,
		Normalized:         joined,
		ContentSHA256:      sha256Hex(joined),
		HasControlSpoofing: hasSpoofing,
	}
}

func (s *Sanitizer) scanSingle(text string) (normalized string, hasSpoofing bool, findings []Finding) {
	normalized, hasSpoofing = Normalize(text)

	if hasSpoofing && s.opts.BlockBiDiOverride {
		findings = append(findings, Finding{
			Rule:     "bidi_spoofing:override",
			Category: CategoryBiDiSpoofing,
			Snippet:  "BiDi override control character detected",
		})
	}

	findings = append(findings, s.matchRules(normalized, "")...)

	if s.opts.CheckBase64 {
		findings = append(findings, s.scanBase64Payloads(normalized)...)
	}

	return normalized, hasSpoofing, findings
}

func (s *Sanitizer) matchRules(text string, viaEncoding string) []Finding {
	if text == "" {
		return nil
	}
	var findings []Finding
	for _, rule := range s.rules {
		if rule.Pattern == nil {
			continue
		}
		loc := rule.Pattern.FindStringIndex(text)
		if loc == nil {
			continue
		}
		match := text[loc[0]:loc[1]]
		findings = append(findings, Finding{
			Rule:        rule.Name,
			Category:    rule.Category,
			Snippet:     formatSnippet(rule.Category, match),
			ViaEncoding: viaEncoding,
		})
	}
	return findings
}

func (s *Sanitizer) scanBase64Payloads(normalized string) []Finding {
	if len(normalized) < 12 {
		return nil
	}
	matches := base64CandidateRe.FindAllString(normalized, maxBase64Candidates)
	if len(matches) == 0 {
		return nil
	}

	var findings []Finding
	for _, cand := range matches {
		if len(cand) > maxBase64CandidateLen {
			continue
		}
		decoded, ok := decodeBase64Candidate(cand)
		if !ok || !utf8.Valid(decoded) {
			continue
		}
		decodedStr := string(decoded)
		if !isPrintableText(decodedStr) {
			continue
		}

		normDecoded, decodedSpoofing := Normalize(decodedStr)
		if decodedSpoofing && s.opts.BlockBiDiOverride {
			findings = append(findings, Finding{
				Rule:        "bidi_spoofing:override",
				Category:    CategoryBiDiSpoofing,
				Snippet:     "BiDi override control character detected",
				ViaEncoding: "base64",
			})
		}

		for _, f := range s.matchRules(normDecoded, "base64") {
			if isBase64RescanCategory(f.Category) {
				findings = append(findings, f)
			}
		}
	}
	return findings
}

func decodeBase64Candidate(cand string) ([]byte, bool) {
	if strings.ContainsRune(cand, '=') {
		if len(cand)%4 != 0 {
			return nil, false
		}
		if b, err := base64.StdEncoding.DecodeString(cand); err == nil {
			return b, true
		}
		b, err := base64.URLEncoding.DecodeString(cand)
		return b, err == nil
	}
	if len(cand)%4 == 0 {
		if b, err := base64.StdEncoding.DecodeString(cand); err == nil {
			return b, true
		}
		if b, err := base64.URLEncoding.DecodeString(cand); err == nil {
			return b, true
		}
	}
	if b, err := base64.RawStdEncoding.DecodeString(cand); err == nil {
		return b, true
	}
	b, err := base64.RawURLEncoding.DecodeString(cand)
	return b, err == nil
}

func isPrintableText(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func isBase64RescanCategory(category string) bool {
	switch category {
	case CategoryPromptInjection, CategoryCommandInjection, CategorySecret, CategoryDelimiterSmuggling:
		return true
	default:
		return false
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func stripInvisibleRunes(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	spoofing := false
	for _, r := range s {
		if isBiDiOverrideRune(r) {
			spoofing = true
			continue
		}
		if isStrippedInvisibleRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String(), spoofing
}

func isBiDiOverrideRune(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069)
}

func isStrippedInvisibleRune(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200F:
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2060 && r <= 0x2069:
		return true
	case r == 0xFEFF || r == 0x00AD || r == 0x034F || r == 0x180E:
		return true
	case r >= 0xFE00 && r <= 0xFE0F: // Variation Selectors
		return true
	case r >= 0xE0000 && r <= 0xE007F: // Unicode Tag characters
		return true
	case r >= 0xE0100 && r <= 0xE01EF: // Variation Selectors Supplement
		return true
	default:
		return false
	}
}

func formatSnippet(category, match string) string {
	runes := []rune(match)
	if category == CategorySecret {
		if len(runes) <= 8 {
			return "***"
		}
		return string(runes[:4]) + "..." + string(runes[len(runes)-2:])
	}
	if len(runes) > maxSnippetRunes {
		return string(runes[:maxSnippetRunes]) + "..."
	}
	return match
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
