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
		for i, c := range card.Core {
			span := c.Span
			if span == "" && c.StartLine > 0 {
				end := c.EndLine
				if end < c.StartLine {
					end = c.StartLine
				}
				span = fmt.Sprintf("%d-%d", c.StartLine, end)
			}
			rows[i] = []string{
				c.ID,
				c.Kind,
				c.QName,
				c.File,
				span,
				fmt.Sprintf("%.2f", c.Authority),
				c.Provenance,
			}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "core",
			Comment: "CORE_SYMBOLS (Line-Anchored Full Bodies — cite exact file:line verbatim)",
			Fields:  []string{"id", "kind", "qname", "file", "span", "authority", "provenance"},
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
			Comment: "SURROUNDING_GRAPH (AST-Elided Neighbors — signatures & relevant control/lock/write lines only)",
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
			Comment: "SAFETY_LIVENESS_LOGIC_ALERTS (Deterministic Static Findings)",
			Fields:  []string{"severity", "category", "rule_id", "file_line", "evidence"},
			Rows:    rows,
		})
	}
	if len(card.Constraints) > 0 {
		rows := make([][]string, len(card.Constraints))
		for i, c := range card.Constraints {
			rows[i] = []string{c.SourceID, c.Role, c.Verified, c.Summary}
		}
		doc.Sections = append(doc.Sections, Section{
			Name:    "constraints",
			Comment: "DESIGN_CONSTRAINTS_AND_RATIONALE (Bidirectional Graph->Vector N:M Join — DO NOT VIOLATE)",
			Fields:  []string{"source_id", "role", "verified", "summary"},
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
			Comment: "RELATED_TESTS (Isolated Test Layer — excluded from primary ranking)",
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
	var b strings.Builder
	encodeHeader(&b, doc.Header)

	bodiesEmitted := false
	hasCore := false
	for _, s := range doc.Sections {
		if s.Name == "core" {
			hasCore = true
			break
		}
	}

	for i, sec := range doc.Sections {
		if i > 0 || sec.Comment != "" {
			// Visual blank line before subsequent sections keeps cards readable.
			if i > 0 {
				b.WriteByte('\n')
			}
		}
		encodeSection(&b, sec)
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
	hdr, err := parseHeader(lines[idx])
	if err != nil {
		return Document{}, err
	}
	doc.Header = hdr
	idx++

	var pendingComment string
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
			sec, err := parseSectionHeader(line, pendingComment)
			if err != nil {
				return Document{}, err
			}
			pendingComment = ""
			doc.Sections = append(doc.Sections, sec)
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

	return doc, nil
}

func encodeHeader(b *strings.Builder, h Header) {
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

func parseHeader(line string) (Header, error) {
	rest := strings.TrimPrefix(line, "CKX1")
	rest = strings.TrimSpace(rest)
	var h Header
	if rest == "" {
		return h, nil
	}
	parts := strings.Fields(rest)
	for _, p := range parts {
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return Header{}, fmt.Errorf("ckx1: malformed header attribute %q", p)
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
				return Header{}, fmt.Errorf("ckx1: invalid budget_tokens %q: %w", v, err)
			}
			h.BudgetTokens = n
		case "used_tokens":
			n, err := strconv.Atoi(v)
			if err != nil {
				return Header{}, fmt.Errorf("ckx1: invalid used_tokens %q: %w", v, err)
			}
			h.UsedTokens = n
		case "hash":
			h.Hash = v
		default:
			if h.Extra == nil {
				h.Extra = make(map[string]string)
			}
			h.Extra[k] = v
		}
	}
	return h, nil
}

func encodeSection(b *strings.Builder, sec Section) {
	if sec.Comment != "" {
		b.WriteString("# ")
		b.WriteString(escapeCell(sec.Comment))
		b.WriteByte('\n')
	}
	b.WriteString("CKX1 section=")
	b.WriteString(escapeHeaderVal(sec.Name))
	b.WriteString(" fields=")
	for i, f := range sec.Fields {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(escapeHeaderVal(f))
	}
	b.WriteByte('\n')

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

func parseSectionHeader(line, comment string) (Section, error) {
	rest := strings.TrimSpace(strings.TrimPrefix(line, ckx1Prefix))
	parts := strings.Fields(rest)
	var name string
	var fields []string
	seenSection := false
	seenFields := false
	for _, p := range parts {
		eq := strings.IndexByte(p, '=')
		if eq <= 0 {
			return Section{}, fmt.Errorf("ckx1: malformed section attribute %q", p)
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
		}
	}
	if !seenSection || !seenFields {
		return Section{}, fmt.Errorf("ckx1: section directive missing section or fields: %q", line)
	}
	return Section{
		Name:    name,
		Comment: comment,
		Fields:  fields,
	}, nil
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
	fmt.Fprintf(b, "%s%s:%d-%d%s\n", bodyPrefix, body.File, body.StartLine, body.EndLine, bodySuffix)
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
	file := inner[:colon]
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
