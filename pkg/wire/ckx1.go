// Package wire implements the CKX1 compact tab-delimited wire encoder and
// decoder for CKS v2 Single-Turn Senior Engineer Cards.
//
// CKX1 replaces duplicated JSON payloads with a single TextContent stream
// combining:
//   - a compact key=value header,
//   - tab-delimited typed sections with reversible escaping,
//   - line-anchored verbatim code bodies (`<line>| <src>`), and
//   - an explicit `# UNKNOWNS:` audit footer.
package wire

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	ckx1Prefix     = "CKX1 "
	bodyPrefix     = "--- BODY "
	bodySuffix     = " ---"
	unknownsPrefix = "# UNKNOWNS: "
	emptyRowMarker = `\e`
)

// Header holds the top-level metadata line of a CKX1 document.
type Header struct {
	Tool         string
	Mode         string
	Layer        string
	Config       string
	BudgetTokens int
	UsedTokens   int
	Hash         string
	Extra        map[string]string
}

// Section represents one typed tab-delimited table in a CKX1 document.
type Section struct {
	Name    string
	Comment string
	Fields  []string
	Rows    [][]string
}

// BodyLine is a single 1-based line-anchored source line inside a BodyBlock.
type BodyLine struct {
	Line int
	Text string
}

// BodyBlock represents a contiguous line-anchored code block.
type BodyBlock struct {
	File      string
	StartLine int
	EndLine   int
	Lines     []BodyLine
}

// Document is the complete in-memory representation of a CKX1 wire payload.
type Document struct {
	Header   Header
	Sections []Section
	Bodies   []BodyBlock
	Unknowns []string
}

// CoreSymbol describes a primary symbol row in the "core" section.
type CoreSymbol struct {
	ID         string
	Kind       string
	QName      string
	File       string
	Span       string
	StartLine  int
	EndLine    int
	Authority  float64
	Provenance string
	Match      string
}

// Relation describes a neighbor edge row in the "relations" section.
type Relation struct {
	Dir           string
	Edge          string
	Provenance    string
	FromLine      int
	FromLines     []int
	SrcQName      string
	TargetQName   string
	File          string
	Span          string
	ElidedSummary string
}

// Alert describes a deterministic safety/liveness/logic finding in "alerts".
type Alert struct {
	Severity string
	Category string
	RuleID   string
	FileLine string
	Evidence string
}

// Constraint describes a design rationale or invariant link in "constraints".
type Constraint struct {
	SourceID string
	Role     string
	Verified string
	Trust    string
	Summary  string
}

// RelatedTest describes an isolated test symbol in "related_tests".
type RelatedTest struct {
	QName string
	File  string
	Line  int
}

// Card is the high-level input for building a Single-Turn Senior Engineer Card.
type Card struct {
	Header       Header
	Core         []CoreSymbol
	Bodies       []BodyBlock
	Relations    []Relation
	Alerts       []Alert
	Constraints  []Constraint
	RelatedTests []RelatedTest
	Unknowns     []string
	Compact      bool
}

// AnchorBody constructs a BodyBlock from raw source text starting at startLine.
func AnchorBody(file string, startLine int, src string) BodyBlock {
	if startLine <= 0 {
		startLine = 1
	}
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" {
		return BodyBlock{File: file, StartLine: startLine, EndLine: startLine}
	}
	rawLines := strings.Split(norm, "\n")
	lines := make([]BodyLine, len(rawLines))
	for i, l := range rawLines {
		lines[i] = BodyLine{Line: startLine + i, Text: l}
	}
	return BodyBlock{
		File:      file,
		StartLine: startLine,
		EndLine:   startLine + len(rawLines) - 1,
		Lines:     lines,
	}
}

func sectionComment(compact bool, comment string) string {
	if compact {
		return ""
	}
	return comment
}

func formatCoreSpan(c CoreSymbol) string {
	if c.Span != "" || c.StartLine <= 0 {
		return c.Span
	}
	end := c.EndLine
	if end < c.StartLine {
		end = c.StartLine
	}
	return fmt.Sprintf("%d-%d", c.StartLine, end)
}

func formatCoreLine(c CoreSymbol) string {
	if c.StartLine > 0 {
		return strconv.Itoa(c.StartLine)
	}
	if c.Span != "" {
		if before, _, ok := strings.Cut(c.Span, "-"); ok {
			return before
		}
		return c.Span
	}
	return ""
}

// BuildCardDocument converts a Card into a CKX1 Document following the canonical
// section layout (core + bodies at top, relations in middle, alerts/constraints/tests at bottom).
func BuildCardDocument(card Card) Document {
	doc := Document{
		Header:   card.Header,
		Bodies:   append([]BodyBlock(nil), card.Bodies...),
		Unknowns: append([]string(nil), card.Unknowns...),
	}
	if len(card.Core) > 0 {
		rows := make([][]string, len(card.Core))
		var fields []string
		switch {
		case card.Compact && card.Header.Mode == "regex":
			fields = []string{"file", "line", "qname", "match"}
			for i, c := range card.Core {
				rows[i] = []string{c.File, formatCoreLine(c), compactRegexQName(c.QName), c.Match}
			}
		case card.Compact && card.Header.Mode == "ambiguous":
			fields = []string{"id", "kind", "file", "span"}
			for i, c := range card.Core {
				rows[i] = []string{c.ID, c.Kind, c.File, formatCoreSpan(c)}
			}
		case card.Compact:
			fields = []string{"id", "kind", "qname", "file", "span"}
			for i, c := range card.Core {
				rows[i] = []string{c.ID, c.Kind, c.QName, c.File, formatCoreSpan(c)}
			}
		default:
			fields = []string{"id", "kind", "qname", "file", "span", "authority", "provenance"}
			for i, c := range card.Core {
				rows[i] = []string{
					c.ID,
					c.Kind,
					c.QName,
					c.File,
					formatCoreSpan(c),
					fmt.Sprintf("%.2f", c.Authority),
					c.Provenance,
				}
			}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "core",
			Comment: sectionComment(card.Compact, "CORE_SYMBOLS (Line-Anchored Full Bodies — cite exact file:line verbatim)"),
			Fields:  fields,
			Rows:    rows,
		})
	}
	if len(card.Relations) > 0 {
		hasSrcQName := false
		hasElidedSummary := false
		hasMultiLines := false
		for _, r := range card.Relations {
			if r.SrcQName != "" {
				hasSrcQName = true
			}
			if r.ElidedSummary != "" {
				hasElidedSummary = true
			}
			if len(r.FromLines) > 1 {
				hasMultiLines = true
			}
		}
		fields := make([]string, 0, 10)
		fields = append(fields, "dir", "edge", "provenance", "from_line")
		if hasSrcQName {
			fields = append(fields, "src_qname")
		}
		fields = append(fields, "target_qname", "file", "span")
		if hasElidedSummary {
			fields = append(fields, "elided_summary")
		}
		if hasMultiLines {
			fields = append(fields, "lines")
		}

		rows := make([][]string, len(card.Relations))
		for i, r := range card.Relations {
			row := make([]string, 0, len(fields))
			row = append(row, r.Dir, r.Edge, r.Provenance, strconv.Itoa(r.FromLine))
			if hasSrcQName {
				row = append(row, r.SrcQName)
			}
			row = append(row, r.TargetQName, r.File, r.Span)
			if hasElidedSummary {
				row = append(row, r.ElidedSummary)
			}
			if hasMultiLines {
				row = append(row, formatFromLines(r.FromLines))
			}
			rows[i] = row
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "relations",
			Comment: sectionComment(card.Compact, "SURROUNDING_GRAPH (AST-Elided Neighbors — signatures & relevant control/lock/write lines only)"),
			Fields:  fields,
			Rows:    rows,
		})
	}
	if len(card.Alerts) > 0 {
		rows := make([][]string, len(card.Alerts))
		for i, a := range card.Alerts {
			rows[i] = []string{a.Severity, a.Category, a.RuleID, a.FileLine, a.Evidence}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "alerts",
			Comment: sectionComment(card.Compact, "SAFETY_LIVENESS_LOGIC_ALERTS (Deterministic Static Findings)"),
			Fields:  []string{"severity", "category", "rule_id", "file_line", "evidence"},
			Rows:    rows,
		})
	}
	if len(card.Constraints) > 0 {
		hasTrust := false
		for _, c := range card.Constraints {
			if c.Trust != "" {
				hasTrust = true
				break
			}
		}
		var fields []string
		if hasTrust {
			fields = []string{"source_id", "role", "verified", "trust", "summary"}
		} else {
			fields = []string{"source_id", "role", "verified", "summary"}
		}
		rows := make([][]string, len(card.Constraints))
		for i, c := range card.Constraints {
			if hasTrust {
				rows[i] = []string{c.SourceID, c.Role, c.Verified, c.Trust, c.Summary}
			} else {
				rows[i] = []string{c.SourceID, c.Role, c.Verified, c.Summary}
			}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "constraints",
			Comment: sectionComment(card.Compact, "DESIGN_CONSTRAINTS_AND_RATIONALE (Bidirectional Graph->Vector N:M Join — DO NOT VIOLATE)"),
			Fields:  fields,
			Rows:    rows,
		})
	}
	if len(card.RelatedTests) > 0 {
		rows := make([][]string, len(card.RelatedTests))
		for i, rt := range card.RelatedTests {
			rows[i] = []string{rt.QName, rt.File, strconv.Itoa(rt.Line)}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "related_tests",
			Comment: sectionComment(card.Compact, "RELATED_TESTS (Isolated Test Layer — excluded from primary ranking)"),
			Fields:  []string{"qname", "file", "line"},
			Rows:    rows,
		})
	}
	return doc
}

func formatFromLines(lines []int) string {
	if len(lines) <= 1 {
		return ""
	}
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(l))
	}
	return b.String()
}

// FormatCard encodes a Single-Turn Senior Engineer Card directly to CKX1 wire text.
func FormatCard(card Card) string {
	return Encode(BuildCardDocument(card))
}

// Encode serializes a CKX1 Document to its compact, lossless wire representation.
func Encode(doc Document) string {
	secs, secOpts, modPrefix := compressSections(doc)

	var b strings.Builder
	encodeHeader(&b, doc.Header, modPrefix)

	bodiesEmitted := false
	hasCore := false
	for _, s := range secs {
		if s.Name == "core" {
			hasCore = true
			break
		}
	}

	for i, sec := range secs {
		if i > 0 || sec.Comment != "" {
			// Visual blank line before subsequent sections keeps cards readable.
			if i > 0 {
				b.WriteByte('\n')
			}
		}
		encodeSection(&b, sec, secOpts[i])
		if sec.Name == "core" && !bodiesEmitted && len(doc.Bodies) > 0 {
			for _, body := range doc.Bodies {
				encodeBody(&b, body)
			}
			bodiesEmitted = true
		}
	}

	if !hasCore && !bodiesEmitted {
		for _, body := range doc.Bodies {
			encodeBody(&b, body)
		}
	}

	for _, u := range doc.Unknowns {
		b.WriteString(unknownsPrefix)
		b.WriteString(escapeCell(u))
		b.WriteByte('\n')
	}

	return b.String()
}

// Decode parses a CKX1 wire payload back into a Document, returning an error
// if the header, section directives, row column counts, or body blocks are malformed.
func Decode(raw string) (Document, error) {
	if strings.TrimSpace(raw) == "" {
		return Document{}, errors.New("ckx1: empty document")
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	lines := strings.Split(norm, "\n")

	var doc Document
	idx := 0
	for idx < len(lines) && lines[idx] == "" {
		idx++
	}
	if idx >= len(lines) || !strings.HasPrefix(lines[idx], ckx1Prefix) {
		return Document{}, errors.New("ckx1: missing CKX1 header line")
	}
	hdr, modPrefix, err := parseHeader(lines[idx])
	if err != nil {
		return Document{}, err
	}
	doc.Header = hdr
	idx++

	var pendingComment string
	var secOpts []sectionWireOpts
	inSection := false
	inBody := false

	for idx < len(lines) {
		line := lines[idx]
		idx++

		if inBody {
			if bl, ok := parseBodyLine(line); ok {
				last := &doc.Bodies[len(doc.Bodies)-1]
				last.Lines = append(last.Lines, bl)
				continue
			}
			inBody = false
		}

		if line == "" {
			continue
		}

		if strings.HasPrefix(line, unknownsPrefix) {
			inSection = false
			pendingComment = ""
			doc.Unknowns = append(doc.Unknowns, unescapeCell(strings.TrimPrefix(line, unknownsPrefix)))
			continue
		}

		if strings.HasPrefix(line, bodyPrefix) && strings.HasSuffix(line, bodySuffix) {
			inSection = false
			pendingComment = ""
			bb, err := parseBodyHeader(line)
			if err != nil {
				return Document{}, err
			}
			doc.Bodies = append(doc.Bodies, bb)
			inBody = true
			continue
		}

		if strings.HasPrefix(line, ckx1Prefix) {
			sec, opt, err := parseSectionHeader(line, pendingComment)
			if err != nil {
				return Document{}, err
			}
			pendingComment = ""
			doc.Sections = append(doc.Sections, sec)
			secOpts = append(secOpts, opt)
			inSection = true
			continue
		}

		if strings.HasPrefix(line, "# ") {
			inSection = false
			pendingComment = unescapeCell(strings.TrimPrefix(line, "# "))
			continue
		}
		if line == "#" {
			inSection = false
			pendingComment = ""
			continue
		}

		if !inSection {
			return Document{}, fmt.Errorf("ckx1: unexpected line outside section/body: %q", line)
		}

		cur := &doc.Sections[len(doc.Sections)-1]
		row, err := decodeRow(line, len(cur.Fields))
		if err != nil {
			return Document{}, fmt.Errorf("ckx1 section %q: %w", cur.Name, err)
		}
		cur.Rows = append(cur.Rows, row)
	}

	decompressSections(&doc, secOpts, modPrefix)
	return doc, nil
}

func encodeHeader(b *strings.Builder, h Header, modPrefix string) {
	b.WriteString("CKX1")
	writeKV := func(k, v string) {
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(escapeHeaderVal(v))
	}
	if h.Tool != "" {
		writeKV("tool", h.Tool)
	}
	if h.Mode != "" {
		writeKV("mode", h.Mode)
	}
	if h.Layer != "" {
		writeKV("layer", h.Layer)
	}
	if h.Config != "" {
		writeKV("config", h.Config)
	}
	if h.BudgetTokens != 0 {
		writeKV("budget_tokens", strconv.Itoa(h.BudgetTokens))
	}
	if h.UsedTokens != 0 {
		writeKV("used_tokens", strconv.Itoa(h.UsedTokens))
	}
	if h.Hash != "" {
		writeKV("hash", h.Hash)
	}
	_, hasExtraMod := h.Extra["mod"]
	if modPrefix != "" && !hasExtraMod {
		writeKV("mod", modPrefix)
	}
	if hasExtraMod {
		if _, collision := h.Extra["ckx1_raw_mod"]; !collision {
			writeKV("ckx1_raw_mod", "1")
		}
	}
	if len(h.Extra) > 0 {
		keys := make([]string, 0, len(h.Extra))
		for k := range h.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeKV(k, h.Extra[k])
		}
	}
	b.WriteByte('\n')
}

func parseHeader(line string) (Header, string, error) {
	rest := strings.TrimPrefix(line, "CKX1")
	rest = strings.TrimSpace(rest)
	var h Header
	if rest == "" {
		return h, "", nil
	}
	var modVal string
	hasModAttr := false
	rawMod := false
	parts := strings.Fields(rest)
	for _, p := range parts {
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return Header{}, "", fmt.Errorf("ckx1: malformed header attribute %q", p)
		}
		k := p[:eq]
		v := unescapeHeaderVal(p[eq+1:])
		switch k {
		case "tool":
			h.Tool = v
		case "mode":
			h.Mode = v
		case "layer":
			h.Layer = v
		case "config":
			h.Config = v
		case "budget_tokens":
			n, err := strconv.Atoi(v)
			if err != nil {
				return Header{}, "", fmt.Errorf("ckx1: invalid budget_tokens %q: %w", v, err)
			}
			h.BudgetTokens = n
		case "used_tokens":
			n, err := strconv.Atoi(v)
			if err != nil {
				return Header{}, "", fmt.Errorf("ckx1: invalid used_tokens %q: %w", v, err)
			}
			h.UsedTokens = n
		case "hash":
			h.Hash = v
		case "mod":
			modVal = v
			hasModAttr = true
		case "ckx1_raw_mod":
			if v == "1" {
				rawMod = true
			} else {
				if h.Extra == nil {
					h.Extra = make(map[string]string)
				}
				h.Extra[k] = v
			}
		default:
			if h.Extra == nil {
				h.Extra = make(map[string]string)
			}
			h.Extra[k] = v
		}
	}
	if hasModAttr {
		if rawMod {
			if h.Extra == nil {
				h.Extra = make(map[string]string)
			}
			h.Extra["mod"] = modVal
			return h, "", nil
		}
		return h, modVal, nil
	}
	return h, "", nil
}

func encodeSection(b *strings.Builder, sec Section, opt sectionWireOpts) {
	if sec.Comment != "" {
		b.WriteString("# ")
		b.WriteString(escapeCell(sec.Comment))
		b.WriteByte('\n')
	}
	wroteCompact := false
	if sec.Comment == "" && !opt.hasDisableFlags() {
		if tag, ok := canonicalCompactTag(sec.Name, sec.Fields); ok {
			b.WriteString("CKX1 ")
			b.WriteString(tag)
			b.WriteByte('\n')
			wroteCompact = true
		}
	}
	if !wroteCompact {
		b.WriteString("CKX1 section=")
		b.WriteString(escapeHeaderVal(sec.Name))
		b.WriteString(" fields=")
		for i, f := range sec.Fields {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(escapeHeaderVal(f))
		}
		if opt.disableQRef {
			b.WriteString(" qref=0")
		}
		if opt.disableTRef {
			b.WriteString(" tref=0")
		}
		if opt.disableProv {
			b.WriteString(" prov=0")
		}
		if opt.disableFRef {
			b.WriteString(" fref=0")
		}
		b.WriteByte('\n')
	}

	for _, row := range sec.Rows {
		if len(row) == 1 && row[0] == "" {
			b.WriteString(emptyRowMarker)
			b.WriteByte('\n')
			continue
		}
		var lineBuf strings.Builder
		for i, cell := range row {
			if i > 0 {
				lineBuf.WriteByte('\t')
			}
			lineBuf.WriteString(escapeCell(cell))
		}
		encodedLine := lineBuf.String()
		// Disambiguate a data row whose unindented prefix could collide with a directive.
		if strings.HasPrefix(encodedLine, "#") ||
			strings.HasPrefix(encodedLine, ckx1Prefix) ||
			strings.HasPrefix(encodedLine, bodyPrefix) {
			b.WriteByte('\\')
		}
		b.WriteString(encodedLine)
		b.WriteByte('\n')
	}
}

func parseSectionHeader(line, comment string) (Section, sectionWireOpts, error) {
	rest := strings.TrimSpace(strings.TrimPrefix(line, ckx1Prefix))
	if strings.HasPrefix(rest, "@") {
		for _, spec := range canonicalCompactSections {
			if rest == spec.tag {
				fields := make([]string, len(spec.fields))
				copy(fields, spec.fields)
				return Section{
					Name:    spec.name,
					Comment: comment,
					Fields:  fields,
				}, sectionWireOpts{}, nil
			}
		}
		return Section{}, sectionWireOpts{}, fmt.Errorf("ckx1: unknown compact section directive %q", line)
	}
	parts := strings.Fields(rest)
	var name string
	var fields []string
	var opt sectionWireOpts
	seenSection := false
	seenFields := false
	for _, p := range parts {
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return Section{}, sectionWireOpts{}, fmt.Errorf("ckx1: malformed section attribute %q", p)
		}
		k, v := p[:eq], p[eq+1:]
		switch k {
		case "section":
			name = unescapeHeaderVal(v)
			seenSection = true
		case "fields":
			seenFields = true
			if v != "" {
				rawFields := strings.Split(v, ",")
				fields = make([]string, len(rawFields))
				for i, rf := range rawFields {
					fields[i] = unescapeHeaderVal(rf)
				}
			}
		case "qref":
			if v == "0" {
				opt.disableQRef = true
			}
		case "tref":
			if v == "0" {
				opt.disableTRef = true
			}
		case "prov":
			if v == "0" {
				opt.disableProv = true
			}
		case "fref":
			if v == "0" {
				opt.disableFRef = true
			}
		}
	}
	if !seenSection || !seenFields {
		return Section{}, sectionWireOpts{}, fmt.Errorf("ckx1: section directive missing section or fields: %q", line)
	}
	return Section{
		Name:    name,
		Comment: comment,
		Fields:  fields,
	}, opt, nil
}

func decodeRow(line string, expectedCols int) ([]string, error) {
	if line == emptyRowMarker {
		if expectedCols > 1 {
			return nil, fmt.Errorf("expected %d columns, got 1 (empty row)", expectedCols)
		}
		return []string{""}, nil
	}
	parts := strings.Split(line, "\t")
	if expectedCols > 0 && len(parts) != expectedCols {
		return nil, fmt.Errorf("expected %d columns, got %d", expectedCols, len(parts))
	}
	row := make([]string, len(parts))
	for i, p := range parts {
		row[i] = unescapeCell(p)
	}
	return row, nil
}

func encodeBody(b *strings.Builder, body BodyBlock) {
	fmt.Fprintf(b, "%s%s:%d-%d%s\n", bodyPrefix, escapeHeaderVal(body.File), body.StartLine, body.EndLine, bodySuffix)
	for _, l := range body.Lines {
		fmt.Fprintf(b, "%d| %s\n", l.Line, l.Text)
	}
}

func parseBodyHeader(line string) (BodyBlock, error) {
	inner := strings.TrimPrefix(line, bodyPrefix)
	inner = strings.TrimSuffix(inner, bodySuffix)
	colon := strings.LastIndexByte(inner, ':')
	if colon <= 0 {
		return BodyBlock{}, fmt.Errorf("ckx1: malformed body header %q", line)
	}
	file := unescapeHeaderVal(inner[:colon])
	span := inner[colon+1:]
	dash := strings.IndexByte(span, '-')
	if dash <= 0 {
		return BodyBlock{}, fmt.Errorf("ckx1: malformed body span %q", span)
	}
	start, err := strconv.Atoi(span[:dash])
	if err != nil {
		return BodyBlock{}, fmt.Errorf("ckx1: invalid body start line %q: %w", span[:dash], err)
	}
	end, err := strconv.Atoi(span[dash+1:])
	if err != nil {
		return BodyBlock{}, fmt.Errorf("ckx1: invalid body end line %q: %w", span[dash+1:], err)
	}
	return BodyBlock{
		File:      file,
		StartLine: start,
		EndLine:   end,
	}, nil
}

func parseBodyLine(line string) (BodyLine, bool) {
	pipe := strings.Index(line, "| ")
	if pipe <= 0 {
		return BodyLine{}, false
	}
	num, err := strconv.Atoi(line[:pipe])
	if err != nil {
		return BodyLine{}, false
	}
	return BodyLine{
		Line: num,
		Text: line[pipe+2:],
	}, true
}

func escapeCell(s string) string {
	if !strings.ContainsAny(s, "\\\t\n\r") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unescapeCell(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case '\\':
				b.WriteByte('\\')
			case 't':
				b.WriteByte('\t')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			default:
				// Preserves disambiguated leading characters (\#, \C, \-)
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func escapeHeaderVal(s string) string {
	if !strings.ContainsAny(s, "\\ \t\n\r,") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case ' ':
			b.WriteString(`\s`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case ',':
			b.WriteString(`\c`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unescapeHeaderVal(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case '\\':
				b.WriteByte('\\')
			case 's':
				b.WriteByte(' ')
			case 't':
				b.WriteByte('\t')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 'c':
				b.WriteByte(',')
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

type sectionWireOpts struct {
	disableQRef bool
	disableTRef bool
	disableProv bool
	disableFRef bool
}

func (o sectionWireOpts) hasDisableFlags() bool {
	return o.disableQRef || o.disableTRef || o.disableProv || o.disableFRef
}

type canonicalSectionSpec struct {
	tag    string
	name   string
	fields []string
}

var canonicalCompactSections = []canonicalSectionSpec{
	{tag: "@core", name: "core", fields: []string{"id", "kind", "qname", "file", "span"}},
	{tag: "@core4", name: "core", fields: []string{"id", "kind", "file", "span"}},
	{tag: "@hits", name: "core", fields: []string{"file", "line", "qname", "match"}},
	{tag: "@rel", name: "relations", fields: []string{"dir", "edge", "provenance", "from_line", "src_qname", "target_qname", "file", "span"}},
	{tag: "@rel+l", name: "relations", fields: []string{"dir", "edge", "provenance", "from_line", "src_qname", "target_qname", "file", "span", "lines"}},
	{tag: "@rel7", name: "relations", fields: []string{"dir", "edge", "provenance", "from_line", "target_qname", "file", "span"}},
}

func compactRegexQName(qname string) string {
	if qname == "" {
		return ""
	}
	if slash := strings.LastIndexByte(qname, '/'); slash >= 0 && slash+1 < len(qname) {
		return qname[slash+1:]
	}
	return qname
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func canonicalCompactTag(name string, fields []string) (string, bool) {
	for _, spec := range canonicalCompactSections {
		if spec.name == name && slicesEqual(spec.fields, fields) {
			return spec.tag, true
		}
	}
	return "", false
}

var provenanceTierPairs = []struct {
	long  string
	short string
}{
	{"compiler_verified", "T5"},
	{"static_flow", "T4"},
	{"runtime_observed", "T3"},
	{"ast_structural", "T2"},
	{"type_hierarchy", "T1"},
}

func findFieldIndex(fields []string, target string) int {
	for i, f := range fields {
		if f == target {
			return i
		}
	}
	return -1
}

func findPrimaryQName(sections []Section) string {
	return findFirstNonEmptyField(sections, "core", "qname")
}

func findPrimaryFile(sections []Section) string {
	return findFirstNonEmptyField(sections, "core", "file")
}

func findFirstNonEmptyField(sections []Section, sectionName, fieldName string) string {
	for _, sec := range sections {
		if sec.Name != sectionName {
			continue
		}
		col := findFieldIndex(sec.Fields, fieldName)
		if col < 0 {
			continue
		}
		for _, row := range sec.Rows {
			if col < len(row) && row[col] != "" {
				return row[col]
			}
		}
	}
	return ""
}

func isShortProvenance(s string) bool {
	for _, p := range provenanceTierPairs {
		if s == p.short || strings.HasPrefix(s, p.short+":") {
			return true
		}
	}
	return false
}

func encodeProvenance(s string) string {
	for _, p := range provenanceTierPairs {
		if s == p.long {
			return p.short
		}
		if strings.HasPrefix(s, p.long+":") {
			return p.short + s[len(p.long):]
		}
	}
	return s
}

func decodeProvenance(s string) string {
	for _, p := range provenanceTierPairs {
		if s == p.short {
			return p.long
		}
		if strings.HasPrefix(s, p.short+":") {
			return p.long + s[len(p.short):]
		}
	}
	return s
}

func cloneSections(in []Section) []Section {
	out := make([]Section, len(in))
	for i, sec := range in {
		out[i] = sec
		if sec.Rows != nil {
			rows := make([][]string, len(sec.Rows))
			for r, row := range sec.Rows {
				if row != nil {
					cp := make([]string, len(row))
					copy(cp, row)
					rows[r] = cp
				}
			}
			out[i].Rows = rows
		}
	}
	return out
}

func compressSections(doc Document) ([]Section, []sectionWireOpts, string) {
	secs := cloneSections(doc.Sections)
	opts := make([]sectionWireOpts, len(secs))
	primaryQName := findPrimaryQName(doc.Sections)

	for si := range secs {
		sec := &secs[si]
		switch sec.Name {
		case "core":
			idCol := findFieldIndex(sec.Fields, "id")
			qCol := findFieldIndex(sec.Fields, "qname")
			if idCol >= 0 && qCol >= 0 {
				hasLiteralQRef := false
				for _, row := range sec.Rows {
					if qCol < len(row) && (row[qCol] == "=" || row[qCol] == "=.") {
						hasLiteralQRef = true
						break
					}
				}
				if hasLiteralQRef {
					opts[si].disableQRef = true
				} else {
					for _, row := range sec.Rows {
						if idCol < len(row) && qCol < len(row) && row[qCol] != "" {
							if colon := strings.IndexByte(row[idCol], ':'); colon > 0 {
								afterLang := row[idCol][colon+1:]
								if afterLang == row[qCol] {
									row[qCol] = "="
								} else if c := strings.IndexByte(afterLang, ':'); c > 0 && afterLang[:c]+"."+afterLang[c+1:] == row[qCol] {
									row[qCol] = "=."
								}
							}
						}
					}
				}
			}
			compressSectionProvenance(sec, &opts[si])

		case "relations":
			targetCol := findFieldIndex(sec.Fields, "target_qname")
			if targetCol >= 0 {
				hasLiteralCaret := false
				for _, row := range sec.Rows {
					if targetCol < len(row) && row[targetCol] == "^" {
						hasLiteralCaret = true
						break
					}
				}
				if hasLiteralCaret {
					opts[si].disableTRef = true
				} else if primaryQName != "" && primaryQName != "^" {
					for _, row := range sec.Rows {
						if targetCol < len(row) && row[targetCol] == primaryQName {
							row[targetCol] = "^"
						}
					}
				}
			}
			compressSectionProvenance(sec, &opts[si])
		}
	}

	modPrefix := applyModPrefixHoisting(doc.Header, doc.Sections, secs, opts)
	applyFileRefCompression(doc.Sections, secs, opts)
	return secs, opts, modPrefix
}

func compressSectionProvenance(sec *Section, opt *sectionWireOpts) {
	provCol := findFieldIndex(sec.Fields, "provenance")
	if provCol < 0 {
		return
	}
	for _, row := range sec.Rows {
		if provCol < len(row) && isShortProvenance(row[provCol]) {
			opt.disableProv = true
			return
		}
	}
	for _, row := range sec.Rows {
		if provCol < len(row) {
			row[provCol] = encodeProvenance(row[provCol])
		}
	}
}

type modTargetCell struct {
	secIdx int
	rowIdx int
	colIdx int
	lang   string
	rest   string
	mod    string
}

func splitIDLangPrefix(v string) (lang, rest string) {
	colon := strings.IndexByte(v, ':')
	if colon > 0 && !strings.ContainsRune(v[:colon], '/') {
		return v[:colon+1], v[colon+1:]
	}
	return "", v
}

func modulePart(rest string) string {
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		return rest[:colon]
	}
	return rest
}

func hasTildeSlashInTargets(sections []Section) bool {
	for _, sec := range sections {
		var cols []int
		switch sec.Name {
		case "core":
			cols = []int{findFieldIndex(sec.Fields, "id"), findFieldIndex(sec.Fields, "qname")}
		case "relations":
			cols = []int{findFieldIndex(sec.Fields, "src_qname"), findFieldIndex(sec.Fields, "target_qname")}
		default:
			continue
		}
		for _, row := range sec.Rows {
			for _, col := range cols {
				if col >= 0 && col < len(row) && strings.Contains(row[col], "~/") {
					return true
				}
			}
		}
	}
	return false
}

func applyModPrefixHoisting(hdr Header, origSections, secs []Section, opts []sectionWireOpts) string {
	if _, exists := hdr.Extra["mod"]; exists {
		return ""
	}
	if hasTildeSlashInTargets(origSections) {
		return ""
	}

	var emitted []modTargetCell
	addCell := func(si, ri, col int, isID bool) {
		val := secs[si].Rows[ri][col]
		var lang, rest string
		if isID {
			lang, rest = splitIDLangPrefix(val)
		} else {
			rest = val
		}
		emitted = append(emitted, modTargetCell{
			secIdx: si,
			rowIdx: ri,
			colIdx: col,
			lang:   lang,
			rest:   rest,
			mod:    modulePart(rest),
		})
	}

	for si, sec := range secs {
		switch sec.Name {
		case "core":
			idCol := findFieldIndex(sec.Fields, "id")
			qCol := findFieldIndex(sec.Fields, "qname")
			for ri, row := range sec.Rows {
				if idCol >= 0 && idCol < len(row) {
					addCell(si, ri, idCol, true)
				}
				if qCol >= 0 && qCol < len(row) {
					if !opts[si].disableQRef && (row[qCol] == "=" || row[qCol] == "=.") {
						continue
					}
					addCell(si, ri, qCol, false)
				}
			}
		case "relations":
			srcCol := findFieldIndex(sec.Fields, "src_qname")
			targetCol := findFieldIndex(sec.Fields, "target_qname")
			for ri, row := range sec.Rows {
				if srcCol >= 0 && srcCol < len(row) {
					addCell(si, ri, srcCol, false)
				}
				if targetCol >= 0 && targetCol < len(row) {
					if !opts[si].disableTRef && row[targetCol] == "^" {
						continue
					}
					addCell(si, ri, targetCol, false)
				}
			}
		}
	}

	if len(emitted) < 2 {
		return ""
	}

	candCounts := make(map[string]int)
	for _, c := range emitted {
		for pos := 0; pos < len(c.mod); pos++ {
			if c.mod[pos] != '/' {
				continue
			}
			cand := c.mod[:pos+1]
			if len(cand) < 12 || strings.Count(cand, "/") < 2 || strings.ContainsAny(cand, " \t\n\r") {
				continue
			}
			candCounts[cand]++
		}
	}

	bestPrefix := ""
	bestSaving := 0
	for cand, count := range candCounts {
		netSaving := count*(len(cand)-2) - (len(" mod=") + len(escapeHeaderVal(cand)))
		if netSaving <= 0 {
			continue
		}
		if netSaving > bestSaving ||
			(netSaving == bestSaving && (len(cand) > len(bestPrefix) || (len(cand) == len(bestPrefix) && cand < bestPrefix))) {
			bestSaving = netSaving
			bestPrefix = cand
		}
	}

	if bestPrefix == "" {
		return ""
	}

	for _, c := range emitted {
		if strings.HasPrefix(c.mod, bestPrefix) {
			secs[c.secIdx].Rows[c.rowIdx][c.colIdx] = c.lang + "~/" + c.rest[len(bestPrefix):]
		}
	}
	return bestPrefix
}

func hasReservedFileRef(sections []Section) bool {
	for _, sec := range sections {
		if sec.Name != "core" && sec.Name != "relations" {
			continue
		}
		fileCol := findFieldIndex(sec.Fields, "file")
		if fileCol < 0 {
			continue
		}
		for _, row := range sec.Rows {
			if fileCol < len(row) && (row[fileCol] == "^" || strings.HasPrefix(row[fileCol], "./")) {
				return true
			}
		}
	}
	return false
}

func extractRowPkgDir(wireSymRef string, isID bool) string {
	s := wireSymRef
	if isID {
		i := strings.IndexByte(s, ':')
		if i <= 0 {
			return ""
		}
		s = s[i+1:]
	}
	s = strings.TrimPrefix(s, "~/")
	if at := strings.IndexByte(s, '@'); at >= 0 {
		s = s[:at]
	}
	var pkgDir string
	if c := strings.IndexByte(s, ':'); c > 0 {
		pkgDir = s[:c]
	} else {
		slash := strings.LastIndexByte(s, '/')
		if dot := strings.IndexByte(s[slash+1:], '.'); dot > 0 {
			pkgDir = s[:slash+1+dot]
		}
	}
	if len(pkgDir) < 2 ||
		strings.HasPrefix(pkgDir, "/") ||
		strings.HasSuffix(pkgDir, "/") ||
		strings.Contains(pkgDir, "..") ||
		strings.ContainsAny(pkgDir, " \t\r\n") {
		return ""
	}
	return pkgDir
}

func applyFileRefCompression(origSections, secs []Section, opts []sectionWireOpts) {
	if hasReservedFileRef(origSections) {
		for si := range secs {
			if (secs[si].Name == "core" || secs[si].Name == "relations") && findFieldIndex(secs[si].Fields, "file") >= 0 {
				opts[si].disableFRef = true
			}
		}
		return
	}

	primaryFile := findPrimaryFile(origSections)
	for si := range secs {
		sec := &secs[si]
		if sec.Name != "core" && sec.Name != "relations" {
			continue
		}
		fileCol := findFieldIndex(sec.Fields, "file")
		if fileCol < 0 {
			continue
		}
		switch sec.Name {
		case "core":
			idCol := findFieldIndex(sec.Fields, "id")
			if idCol < 0 {
				continue
			}
			for _, row := range sec.Rows {
				if fileCol >= len(row) || idCol >= len(row) {
					continue
				}
				if pkgDir := extractRowPkgDir(row[idCol], true); pkgDir != "" && strings.HasPrefix(row[fileCol], pkgDir+"/") {
					row[fileCol] = "./" + row[fileCol][len(pkgDir)+1:]
				}
			}
		case "relations":
			srcCol := findFieldIndex(sec.Fields, "src_qname")
			for _, row := range sec.Rows {
				if fileCol >= len(row) {
					continue
				}
				if primaryFile != "" && primaryFile != "^" && row[fileCol] == primaryFile {
					row[fileCol] = "^"
					continue
				}
				if srcCol >= 0 && srcCol < len(row) {
					if pkgDir := extractRowPkgDir(row[srcCol], false); pkgDir != "" && strings.HasPrefix(row[fileCol], pkgDir+"/") {
						row[fileCol] = "./" + row[fileCol][len(pkgDir)+1:]
					}
				}
			}
		}
	}
}

func decompressSections(doc *Document, opts []sectionWireOpts, modPrefix string) {
	for si := range doc.Sections {
		sec := &doc.Sections[si]
		if sec.Name != "core" {
			continue
		}
		var opt sectionWireOpts
		if si < len(opts) {
			opt = opts[si]
		}
		if opt.disableFRef {
			continue
		}
		fileCol := findFieldIndex(sec.Fields, "file")
		idCol := findFieldIndex(sec.Fields, "id")
		if fileCol < 0 || idCol < 0 {
			continue
		}
		for _, row := range sec.Rows {
			if fileCol < len(row) && idCol < len(row) && strings.HasPrefix(row[fileCol], "./") {
				if pkgDir := extractRowPkgDir(row[idCol], true); pkgDir != "" {
					row[fileCol] = pkgDir + "/" + strings.TrimPrefix(row[fileCol], "./")
				}
			}
		}
	}

	primaryFile := findPrimaryFile(doc.Sections)

	for si := range doc.Sections {
		sec := &doc.Sections[si]
		if sec.Name != "relations" {
			continue
		}
		var opt sectionWireOpts
		if si < len(opts) {
			opt = opts[si]
		}
		if opt.disableFRef {
			continue
		}
		fileCol := findFieldIndex(sec.Fields, "file")
		if fileCol < 0 {
			continue
		}
		srcCol := findFieldIndex(sec.Fields, "src_qname")
		for _, row := range sec.Rows {
			if fileCol >= len(row) {
				continue
			}
			if row[fileCol] == "^" && primaryFile != "" {
				row[fileCol] = primaryFile
			} else if strings.HasPrefix(row[fileCol], "./") && srcCol >= 0 && srcCol < len(row) {
				if pkgDir := extractRowPkgDir(row[srcCol], false); pkgDir != "" {
					row[fileCol] = pkgDir + "/" + strings.TrimPrefix(row[fileCol], "./")
				}
			}
		}
	}

	if modPrefix != "" {
		for si := range doc.Sections {
			sec := &doc.Sections[si]
			var cols []int
			switch sec.Name {
			case "core":
				cols = []int{findFieldIndex(sec.Fields, "id"), findFieldIndex(sec.Fields, "qname")}
			case "relations":
				cols = []int{findFieldIndex(sec.Fields, "src_qname"), findFieldIndex(sec.Fields, "target_qname")}
			default:
				continue
			}
			for _, row := range sec.Rows {
				for _, col := range cols {
					if col >= 0 && col < len(row) && strings.Contains(row[col], "~/") {
						row[col] = strings.ReplaceAll(row[col], "~/", modPrefix)
					}
				}
			}
		}
	}

	for si := range doc.Sections {
		sec := &doc.Sections[si]
		if sec.Name != "core" {
			continue
		}
		var opt sectionWireOpts
		if si < len(opts) {
			opt = opts[si]
		}
		if !opt.disableQRef {
			idCol := findFieldIndex(sec.Fields, "id")
			qCol := findFieldIndex(sec.Fields, "qname")
			if idCol >= 0 && qCol >= 0 {
				for _, row := range sec.Rows {
					if qCol < len(row) && idCol < len(row) {
						switch row[qCol] {
						case "=":
							if colon := strings.IndexByte(row[idCol], ':'); colon > 0 {
								row[qCol] = row[idCol][colon+1:]
							}
						case "=.":
							if colon := strings.IndexByte(row[idCol], ':'); colon > 0 {
								afterLang := row[idCol][colon+1:]
								if c := strings.IndexByte(afterLang, ':'); c > 0 {
									row[qCol] = afterLang[:c] + "." + afterLang[c+1:]
								}
							}
						}
					}
				}
			}
		}
		if !opt.disableProv {
			if provCol := findFieldIndex(sec.Fields, "provenance"); provCol >= 0 {
				for _, row := range sec.Rows {
					if provCol < len(row) {
						row[provCol] = decodeProvenance(row[provCol])
					}
				}
			}
		}
	}

	primaryQName := findPrimaryQName(doc.Sections)

	for si := range doc.Sections {
		sec := &doc.Sections[si]
		if sec.Name != "relations" {
			continue
		}
		var opt sectionWireOpts
		if si < len(opts) {
			opt = opts[si]
		}
		if !opt.disableTRef && primaryQName != "" {
			if targetCol := findFieldIndex(sec.Fields, "target_qname"); targetCol >= 0 {
				for _, row := range sec.Rows {
					if targetCol < len(row) && row[targetCol] == "^" {
						row[targetCol] = primaryQName
					}
				}
			}
		}
		if !opt.disableProv {
			if provCol := findFieldIndex(sec.Fields, "provenance"); provCol >= 0 {
				for _, row := range sec.Rows {
					if provCol < len(row) {
						row[provCol] = decodeProvenance(row[provCol])
					}
				}
			}
		}
	}
}
