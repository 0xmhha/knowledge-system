package composer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

const defaultBudgetTokens = 2800

func formatCardWithSections(card wire.Card, extraSections []wire.Section) string {
	if len(extraSections) == 0 {
		return wire.FormatCard(card)
	}
	doc := wire.BuildCardDocument(card)
	doc.Sections = append(doc.Sections, extraSections...)
	return wire.Encode(doc)
}

func renderBudgetedCard(card wire.Card, budgetTokens int) (string, wire.Card, int) {
	return renderBudgetedCardWithSections(card, nil, budgetTokens)
}

func renderBudgetedCardWithSections(card wire.Card, extraSections []wire.Section, budgetTokens int) (string, wire.Card, int) {
	budgetTokens = normalizeBudget(budgetTokens, defaultBudgetTokens)
	card.Header.BudgetTokens = budgetTokens
	if card.Header.Layer == "" {
		card.Header.Layer = string(model.LayerProduction)
	}
	if card.Header.Extra != nil {
		card.Header.Extra = cloneHeaderExtra(card.Header.Extra)
	}
	if card.Compact {
		return renderCompactBudgetedCardWithSections(card, extraSections, budgetTokens, len(card.Relations), false)
	}

	// Account for hash and used_tokens header attributes during trimming so
	// finalizing the header does not push the encoded card over budgetTokens.
	card.Header.Hash = "sha256:a1b2c3"
	card.Header.UsedTokens = budgetTokens
	encoded := formatCardWithSections(card, extraSections)
	used := EstimateTokens(encoded)

	for used > budgetTokens {
		if !trimCardStep(&card) {
			break
		}
		encoded = formatCardWithSections(card, extraSections)
		used = EstimateTokens(encoded)
	}

	for {
		card.Header.Hash = ""
		card.Header.UsedTokens = 0
		baseEncoded := formatCardWithSections(card, extraSections)
		sum := sha256.Sum256([]byte(baseEncoded))
		card.Header.Hash = "sha256:" + hex.EncodeToString(sum[:3])
		card.Header.UsedTokens = used
		encoded = formatCardWithSections(card, extraSections)
		used = EstimateTokens(encoded)
		if used != card.Header.UsedTokens {
			card.Header.UsedTokens = used
			encoded = formatCardWithSections(card, extraSections)
			used = EstimateTokens(encoded)
		}
		if used <= budgetTokens || !trimCardStep(&card) {
			break
		}
	}
	return encoded, card, used
}

func cloneHeaderExtra(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func prepareCompactWireCard(card wire.Card, budgetTokens int, trimmed bool, used int, hash string, initialRelCount int) wire.Card {
	wc := card
	wc.Header.Extra = cloneHeaderExtra(card.Header.Extra)
	if !trimmed {
		if wc.Header.Layer == "" || wc.Header.Layer == string(model.LayerProduction) {
			wc.Header.Layer = ""
		}
		if wc.Header.Config == "" || wc.Header.Config == "default" {
			wc.Header.Config = ""
		}
		wc.Header.BudgetTokens = 0
		wc.Header.UsedTokens = 0
		wc.Header.Hash = ""
		return wc
	}
	wc.Header.BudgetTokens = budgetTokens
	wc.Header.UsedTokens = used
	wc.Header.Hash = hash
	if wc.Header.Extra == nil {
		wc.Header.Extra = make(map[string]string)
	}
	wc.Header.Extra["truncated"] = "true"
	if initialRelCount > 0 || len(wc.Relations) > 0 {
		wc.Header.Extra["shown"] = strconv.Itoa(len(wc.Relations))
	}
	return wc
}

func renderCompactBudgetedCard(card wire.Card, budgetTokens, initialRelCount int, forceTrimmed bool) (string, wire.Card, int) {
	return renderCompactBudgetedCardWithSections(card, nil, budgetTokens, initialRelCount, forceTrimmed)
}

func renderCompactBudgetedCardWithSections(card wire.Card, extraSections []wire.Section, budgetTokens, initialRelCount int, forceTrimmed bool) (string, wire.Card, int) {
	if !forceTrimmed {
		wc := prepareCompactWireCard(card, budgetTokens, false, 0, "", initialRelCount)
		encoded := formatCardWithSections(wc, extraSections)
		used := EstimateTokens(encoded)
		if used <= budgetTokens {
			card.Header.UsedTokens = used
			return encoded, card, used
		}
	}

	trimmed := forceTrimmed
	wc := prepareCompactWireCard(card, budgetTokens, true, budgetTokens, "sha256:a1b2c3", initialRelCount)
	encoded := formatCardWithSections(wc, extraSections)
	used := EstimateTokens(encoded)
	for used > budgetTokens {
		if !trimCardStep(&card) {
			break
		}
		trimmed = true
		wc = prepareCompactWireCard(card, budgetTokens, true, budgetTokens, "sha256:a1b2c3", initialRelCount)
		encoded = formatCardWithSections(wc, extraSections)
		used = EstimateTokens(encoded)
	}
	if !trimmed {
		wc = prepareCompactWireCard(card, budgetTokens, false, 0, "", initialRelCount)
		encoded = formatCardWithSections(wc, extraSections)
		used = EstimateTokens(encoded)
		card.Header.UsedTokens = used
		return encoded, card, used
	}

	for {
		baseWC := prepareCompactWireCard(card, budgetTokens, true, 0, "", initialRelCount)
		baseEncoded := formatCardWithSections(baseWC, extraSections)
		sum := sha256.Sum256([]byte(baseEncoded))
		hash := "sha256:" + hex.EncodeToString(sum[:3])

		wc = prepareCompactWireCard(card, budgetTokens, true, used, hash, initialRelCount)
		encoded = formatCardWithSections(wc, extraSections)
		used = EstimateTokens(encoded)
		if used != wc.Header.UsedTokens {
			wc = prepareCompactWireCard(card, budgetTokens, true, used, hash, initialRelCount)
			encoded = formatCardWithSections(wc, extraSections)
			used = EstimateTokens(encoded)
		}
		if used <= budgetTokens || !trimCardStep(&card) {
			card.Header.Hash = hash
			card.Header.UsedTokens = used
			card.Header.Extra = wc.Header.Extra
			break
		}
	}
	return encoded, card, used
}

func trimCardStep(card *wire.Card) bool {
	switch {
	case len(card.RelatedTests) > 2:
		card.RelatedTests = card.RelatedTests[:len(card.RelatedTests)-1]
		return true
	case len(card.Bodies) > 1:
		card.Bodies = card.Bodies[:len(card.Bodies)-1]
		return true
	case compactOneRelationSummary(card, 64):
		return true
	case compactOneRelationSummary(card, 0):
		return true
	case len(card.Relations) > 6:
		card.Relations = card.Relations[:len(card.Relations)-1]
		return true
	case len(card.Relations) > 2:
		card.Relations = card.Relations[:len(card.Relations)-1]
		return true
	case len(card.Relations) > 0:
		card.Relations = card.Relations[:len(card.Relations)-1]
		return true
	case trimOneUnverifiedConstraint(card):
		return true
	case trimOneLowAlert(card):
		return true
	case len(card.RelatedTests) > 0:
		card.RelatedTests = card.RelatedTests[:len(card.RelatedTests)-1]
		return true
	case trimTopBodyTail(card, 20):
		return true
	}
	return false
}

func compactOneRelationSummary(card *wire.Card, maxChars int) bool {
	bestIdx := -1
	bestLen := maxChars
	for i, r := range card.Relations {
		if len(r.ElidedSummary) > bestLen {
			bestLen = len(r.ElidedSummary)
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return false
	}
	if maxChars <= 0 {
		card.Relations[bestIdx].ElidedSummary = ""
		return true
	}
	card.Relations[bestIdx].ElidedSummary = shrinkSummaryToStub(card.Relations[bestIdx].ElidedSummary, maxChars)
	return true
}

func shrinkSummaryToStub(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxChars {
		return s
	}
	for _, sep := range []string{"{", " ; "} {
		if idx := strings.Index(s, sep); idx >= 10 && idx <= maxChars {
			return strings.TrimSpace(s[:idx])
		}
	}
	if maxChars <= 3 {
		return ""
	}
	return s[:maxChars-3] + "..."
}

func trimTopBodyTail(card *wire.Card, minLines int) bool {
	if len(card.Bodies) == 0 || len(card.Bodies[0].Lines) <= minLines {
		return false
	}
	b := &card.Bodies[0]
	newLen := len(b.Lines) - 10
	if newLen < minLines {
		newLen = minLines
	}
	b.Lines = b.Lines[:newLen]
	b.EndLine = b.Lines[newLen-1].Line
	return true
}

func anchoredBodyLineCap(index, budgetTokens, defaultFirst, defaultRest int) int {
	if budgetTokens > 0 && budgetTokens <= 2000 {
		if index == 0 {
			if defaultFirst > 45 {
				return 45
			}
			return defaultFirst
		}
		if defaultRest > 25 {
			return 25
		}
		return defaultRest
	}
	if index == 0 {
		return defaultFirst
	}
	return defaultRest
}

func trimOneUnverifiedConstraint(card *wire.Card) bool {
	for i := len(card.Constraints) - 1; i >= 0; i-- {
		if card.Constraints[i].Verified != "verified" {
			card.Constraints = append(card.Constraints[:i], card.Constraints[i+1:]...)
			return true
		}
	}
	return false
}

func trimOneLowAlert(card *wire.Card) bool {
	for i := len(card.Alerts) - 1; i >= 0; i-- {
		sev := strings.ToLower(card.Alerts[i].Severity)
		if sev != "critical" && sev != "high" {
			card.Alerts = append(card.Alerts[:i], card.Alerts[i+1:]...)
			return true
		}
	}
	return false
}

func buildAnchoredBody(vc *viewCache, store spi.GraphReader, sym model.Symbol, maxLines int) (wire.BodyBlock, bool) {
	if sym.FileID == 0 || sym.StartLine <= 0 {
		return wire.BodyBlock{}, false
	}
	fb, ok, err := vc.getFileBlob(store, sym.FileID)
	if err != nil || !ok || len(fb.Content) == 0 {
		return wire.BodyBlock{}, false
	}
	endLine := sym.EndLine
	if endLine < sym.StartLine {
		endLine = sym.StartLine
	}
	if maxLines > 0 && endLine-sym.StartLine+1 > maxLines {
		endLine = sym.StartLine + maxLines - 1
	}
	src := sqlite.SliceLines(fb.Content, fb.LineOffsets, sym.StartLine, endLine)
	if src == "" {
		return wire.BodyBlock{}, false
	}
	return wire.AnchorBody(sym.FilePath, sym.StartLine, src), true
}

func buildElidedSummary(vc *viewCache, store spi.GraphReader, sym model.Symbol, salientLine int) string {
	if sym.FileID == 0 || sym.StartLine <= 0 {
		if sym.Signature != "" {
			return sym.Signature
		}
		return canonicalDisplayQName(sym)
	}
	fb, ok, err := vc.getFileBlob(store, sym.FileID)
	if err != nil || !ok || len(fb.Content) == 0 {
		if sym.Signature != "" {
			return sym.Signature
		}
		return canonicalDisplayQName(sym)
	}
	endLine := sym.EndLine
	if endLine < sym.StartLine {
		endLine = sym.StartLine
	}
	if endLine-sym.StartLine+1 > 80 {
		endLine = sym.StartLine + 79
	}
	src := sqlite.SliceLines(fb.Content, fb.LineOffsets, sym.StartLine, endLine)
	if src == "" {
		return sym.Signature
	}

	opts := treesitter.DefaultElideOptions()
	opts.MaxLines = 6
	if salientLine > 0 {
		opts.SalientLines = map[int]bool{salientLine: true}
	}
	elided := treesitter.ElideBody(sym.Language, src, sym.StartLine, opts)
	compact := compactElidedText(elided.Text, 180)
	if compact == "" && sym.Signature != "" {
		return sym.Signature
	}
	return compact
}

func compactElidedText(text string, maxChars int) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		parts = append(parts, t)
	}
	joined := strings.Join(parts, " ; ")
	if maxChars > 0 && len(joined) > maxChars {
		return joined[:maxChars-3] + "..."
	}
	return joined
}

func compactRegexMatchLine(line string, maxChars int) string {
	s := strings.TrimSpace(strings.ReplaceAll(line, "\t", " "))
	if maxChars > 3 && len(s) > maxChars {
		// Truncate safely on rune boundary.
		runes := []rune(s)
		if len(runes) > maxChars-3 {
			return string(runes[:maxChars-3]) + "..."
		}
	}
	return s
}

func formatSpan(sym model.Symbol) string {
	if sym.StartLine <= 0 {
		return "0-0"
	}
	end := sym.EndLine
	if end < sym.StartLine {
		end = sym.StartLine
	}
	return fmt.Sprintf("%d-%d", sym.StartLine, end)
}

func formatProvenance(e model.Edge) string {
	base := e.Provenance.String()
	if e.DispatchKind != "" {
		return base + ":" + e.DispatchKind
	}
	return base
}

func buildWireConstraints(items []ConstraintItem) []wire.Constraint {
	wireCons := make([]wire.Constraint, len(items))
	for i, it := range items {
		summary := it.Summary
		if it.DriftStatus == "suspect_drift" {
			summary = "[drift:suspect_drift] " + summary
		}
		wireCons[i] = wire.Constraint{
			SourceID: it.SourceID,
			Role:     it.Role,
			Verified: it.Verified,
			Trust:    canonicalTrustTier(it.AuthorType),
			Summary:  summary,
		}
	}
	return wireCons
}

func canonicalTrustTier(authorType string) string {
	switch strings.TrimSpace(authorType) {
	case string(sanitizer.TrustHumanVerified):
		return string(sanitizer.TrustHumanVerified)
	case string(sanitizer.TrustCompilerVerified):
		return string(sanitizer.TrustCompilerVerified)
	case "llm_proposed", string(sanitizer.TrustLLMProposedQuarantined):
		return string(sanitizer.TrustLLMProposedQuarantined)
	case string(sanitizer.TrustQuarantinedUntrusted):
		return string(sanitizer.TrustQuarantinedUntrusted)
	default:
		return string(sanitizer.TrustDeterministicUnreviewed)
	}
}

// EstimateTokens provides a deterministic BPE-approximated token counter tuned
// to cl100k_base characteristics.
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	tokens := 0
	runes := []rune(text)
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case unicode.IsSpace(r):
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) && runes[j] != '\n' {
				j++
			}
			if r == '\n' {
				tokens++
			} else {
				tokens += (j - i + 3) / 4
			}
			i = j
		case unicode.IsDigit(r):
			j := i + 1
			for j < len(runes) && unicode.IsDigit(runes[j]) {
				j++
			}
			tokens += (j - i + 2) / 3
			i = j
		case isASCIILetter(r):
			j := i + 1
			for j < len(runes) && isASCIILetter(runes[j]) {
				if unicode.IsUpper(runes[j]) && unicode.IsLower(runes[j-1]) && j-i >= 2 {
					break
				}
				j++
			}
			tokens += (j - i + 4) / 5
			i = j
		case r > 127:
			if (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0x4E00 && r <= 0x9FFF) {
				tokens += 2
			} else {
				tokens++
			}
			i++
		default:
			if i+1 < len(runes) && isCommonPunctPair(r, runes[i+1]) {
				tokens++
				i += 2
			} else {
				tokens++
				i++
			}
		}
	}
	return tokens
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isCommonPunctPair(a, b rune) bool {
	pairs := [][2]rune{
		{':', '='}, {'-', '>'}, {'<', '-'}, {'=', '='}, {'!', '='},
		{'"', ':'}, {'"', ','}, {'{', '}'}, {'(', ')'}, {'[', ']'},
		{'/', '/'}, {'\r', '\n'},
	}
	for _, p := range pairs {
		if a == p[0] && b == p[1] {
			return true
		}
	}
	return false
}
