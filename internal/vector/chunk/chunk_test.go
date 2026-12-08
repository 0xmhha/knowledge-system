package chunk

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/internal/vector/parse"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

func TestByteBudgetPreservesLongMarkdownAndOneLineFunction(t *testing.T) {
	const budget = 6144
	for _, tc := range []struct {
		name, file, language string
		kind                 types.SymbolKind
		text                 string
		wantKind             types.ChunkKind
	}{
		{"markdown", "docs/long.md", "markdown", types.KindDocSection,
			"# Decision\n" + strings.Repeat("정책과 근거를 보존한다.\n", 1800) + "TAIL_EVIDENCE", types.ChunkDoc},
		{"one-line function", "x.go", "go", types.KindFunction,
			"func Huge() { /* " + strings.Repeat("계약", 2500) + " */ }", types.ChunkFunctionSplit},
		{"long type", "x.go", "go", types.KindStruct,
			"type Huge struct {\n" + strings.Repeat(" Field string\n", 900) + "}", types.ChunkSymbol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := parse.SymbolSpan{Name: "Huge", Kind: tc.kind, StartLine: 10,
				EndLine: 10 + strings.Count(tc.text, "\n"), Text: tc.text}
			chunks := New(Options{MaxInputTokens: 8192, MaxTextBytes: budget}).Chunk(Input{
				File: tc.file, Language: tc.language, Source: []byte(tc.text), Spans: []parse.SymbolSpan{sp},
			})
			var joined strings.Builder
			seen := map[string]bool{}
			count := 0
			for _, c := range chunks {
				if c.ParentID == "" {
					continue // file header is supplementary
				}
				count++
				if c.ChunkKind != tc.wantKind || len(c.Text) > budget || !utf8.ValidString(c.Text) {
					t.Errorf("invalid child: kind=%s bytes=%d validUTF8=%v", c.ChunkKind, len(c.Text), utf8.ValidString(c.Text))
				}
				if c.StartLine < sp.StartLine || c.EndLine > sp.EndLine || c.PartOrdinal != count || seen[c.ID] {
					t.Errorf("invalid citation/order/ID in child %d: %+v", count, c)
				}
				seen[c.ID] = true
				joined.WriteString(c.Text)
			}
			if count < 2 || joined.String() != tc.text {
				t.Fatalf("split failed to preserve source: children=%d, source=%d bytes, joined=%d bytes", count, len(tc.text), joined.Len())
			}
		})
	}
}

func TestByteBudgetTruncatedSupplementaryChunkRemainsUTF8(t *testing.T) {
	text := strings.Repeat("계약", 100)
	chunker := New(Options{MaxInputTokens: 8192, MaxTextBytes: 65, IncludeFileFull: true})
	got := chunker.maybeTruncate(text)
	if len(got) > 65 || !utf8.ValidString(got) || !strings.HasSuffix(got, "[CKV-TRUNCATED]") {
		t.Fatalf("invalid UTF-8 supplementary truncation: bytes=%d text=%q", len(got), got)
	}
	for _, c := range chunker.Chunk(Input{File: "x.go", Language: "go", Source: []byte(text)}) {
		if c.ContentSHA256 != types.ContentSHA256(c.Text) {
			t.Errorf("%s hash does not match stored text", c.ChunkKind)
		}
	}
}

func TestSummarizeDoesNotCountMarkerInsideSourceLiteral(t *testing.T) {
	chunks := []types.Chunk{
		{Text: `func Example() string { return "[CKV-TRUNCATED]" }`},
		{Text: "head\n// ... [CKV-TRUNCATED]"},
	}
	if got := Summarize(chunks).Truncated; got != 1 {
		t.Fatalf("truncated count = %d, want only the appended marker", got)
	}
}

func TestChunkSymbolAndFileHeader(t *testing.T) {
	src := []byte(`package x

import "fmt"

func A() { fmt.Println("a") }
func B() { fmt.Println("b") }
`)
	in := Input{
		File:       "x.go",
		Language:   "go",
		CommitHash: "abc",
		Source:     src,
		Spans: []parse.SymbolSpan{
			{Name: "A", Kind: types.KindFunction, StartLine: 5, EndLine: 5, Text: `func A() { fmt.Println("a") }`},
			{Name: "B", Kind: types.KindFunction, StartLine: 6, EndLine: 6, Text: `func B() { fmt.Println("b") }`},
		},
	}
	chunks := New(Options{}).Chunk(in)
	stats := Summarize(chunks)
	if stats.Total != 3 || stats.Symbol != 2 || stats.FileHeader != 1 {
		t.Fatalf("expected 1 file_header + 2 symbol chunks, got %+v", stats)
	}
}

func TestIncludeFileFullEmitsCoarseChunk(t *testing.T) {
	src := []byte(`package x

import "fmt"

func A() { fmt.Println("a") }
func B() { fmt.Println("b") }
`)
	in := Input{
		File:       "x.go",
		Language:   "go",
		CommitHash: "abc",
		Source:     src,
		Spans: []parse.SymbolSpan{
			{Name: "A", Kind: types.KindFunction, StartLine: 5, EndLine: 5, Text: `func A() { fmt.Println("a") }`},
			{Name: "B", Kind: types.KindFunction, StartLine: 6, EndLine: 6, Text: `func B() { fmt.Println("b") }`},
		},
	}

	// Off by default: no file_full chunk.
	for _, c := range New(Options{}).Chunk(in) {
		if c.ChunkKind == types.ChunkFileFull {
			t.Fatal("file_full emitted without IncludeFileFull")
		}
	}

	// On: exactly one additive file_full chunk spanning the whole file, with a
	// distinct ID from the file_header chunk (so both coexist in the store).
	chunks := New(Options{IncludeFileFull: true}).Chunk(in)
	var full, header *types.Chunk
	for i := range chunks {
		switch chunks[i].ChunkKind {
		case types.ChunkFileFull:
			if full != nil {
				t.Fatal("more than one file_full chunk")
			}
			full = &chunks[i]
		case types.ChunkFileHeader:
			header = &chunks[i]
		}
	}
	if full == nil || header == nil {
		t.Fatalf("want both file_full and file_header, got full=%v header=%v", full != nil, header != nil)
	}
	if full.Text != string(src) {
		t.Errorf("file_full text should be the whole file")
	}
	if full.ID == header.ID {
		t.Errorf("file_full and file_header must have distinct IDs")
	}
}

func TestFileChunksDoNotCitePhantomLineAfterFinalNewline(t *testing.T) {
	for _, source := range []string{"package x\n\nfunc Alpha() {}\n", "package x\n\nfunc Alpha() {}", "package x\n\nfunc Alpha() {}\n\n"} {
		in := Input{File: "main.go", Language: "go", CommitHash: "fixture", Source: []byte(source)}
		chunks := New(Options{IncludeFileFull: true}).Chunk(in)
		want := len(strings.Split(strings.TrimSuffix(source, "\n"), "\n"))
		seen := 0
		for _, chunk := range chunks {
			if chunk.ChunkKind != types.ChunkFileFull && chunk.ChunkKind != types.ChunkFileHeader {
				continue
			}
			seen++
			if chunk.StartLine != 1 || chunk.EndLine != want {
				t.Fatalf("%s source=%q cites %d-%d; source has %d physical lines", chunk.ChunkKind, source, chunk.StartLine, chunk.EndLine, want)
			}
		}
		if seen != 2 {
			t.Fatalf("expected full and header chunks, got %d", seen)
		}
	}
}

func TestFileHeaderLineLimitPreservesPhysicalSpan(t *testing.T) {
	for _, source := range []string{"package x\nfunc A() {}\n", "package x\nfunc A() {}\nfunc B() {}\n", "package x\nfunc A() {}\nfunc B() {}"} {
		in := Input{File: "main.go", Language: "go", Source: []byte(source)}
		chunks := New(Options{FileHeaderLines: 2}).Chunk(in)
		if len(chunks) != 1 || chunks[0].StartLine != 1 || chunks[0].EndLine != 2 || chunks[0].Text != "package x\nfunc A() {}" {
			t.Fatalf("header limit source=%q: %+v", source, chunks)
		}
	}
}

func TestChunkIDsDeterministic(t *testing.T) {
	in := Input{
		File:       "x.go",
		Language:   "go",
		CommitHash: "abc",
		Source:     []byte("package x\n\nfunc A() {}\n"),
		Spans: []parse.SymbolSpan{
			{Name: "A", Kind: types.KindFunction, StartLine: 3, EndLine: 3, Text: "func A() {}"},
		},
	}
	a := New(Options{}).Chunk(in)
	b := New(Options{}).Chunk(in)
	if len(a) != len(b) {
		t.Fatalf("chunk count differs: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Errorf("chunk %d id differs: %s vs %s", i, a[i].ID, b[i].ID)
		}
	}
}

func TestLongMarkdownSectionKeepsTailAndLineCitations(t *testing.T) {
	text := "# Decision\n\n" + strings.Repeat("A short opening paragraph.\n", 8) +
		"\nThe final requirement is QUORUM_TAIL.\n"
	in := Input{
		File: "docs/decision.md", Language: "markdown", CommitHash: "abc",
		Source: []byte(text),
		Spans: []parse.SymbolSpan{{Name: "decision", Kind: types.KindDocSection,
			StartLine: 1, EndLine: strings.Count(text, "\n"), Text: text,
			HeadingPath: []string{"Architecture", "Decision"}}},
	}
	chunks := New(Options{MaxInputTokens: 20}).Chunk(in)
	if len(chunks) < 2 {
		t.Fatalf("long section was not split: %d chunks", len(chunks))
	}
	var combined strings.Builder
	parentID := chunks[0].ParentID
	for i, ch := range chunks {
		if ch.ChunkKind != types.ChunkDoc {
			t.Fatalf("unexpected kind: %s", ch.ChunkKind)
		}
		if len(ch.Text) > 20*charsPerToken {
			t.Fatalf("child too long: %d", len(ch.Text))
		}
		if parentID == "" || ch.ParentID != parentID || ch.ParentStartLine != 1 || ch.ParentEndLine != in.Spans[0].EndLine || ch.PartOrdinal != i+1 {
			t.Fatalf("invalid parent/ordinal metadata: %+v", ch)
		}
		if len(ch.HeadingPath) != 2 || ch.HeadingPath[1] != "Decision" {
			t.Fatalf("heading path lost: %+v", ch.HeadingPath)
		}
		combined.WriteString(ch.Text)
	}
	if combined.String() != text {
		t.Fatalf("section content changed or lost")
	}
	last := chunks[len(chunks)-1]
	if !strings.Contains(last.Text, "QUORUM_TAIL") || last.EndLine != in.Spans[0].EndLine {
		t.Fatalf("tail missing or cited at wrong line: %+v", last)
	}
}

func TestLongSingleMarkdownLineHasDistinctChildIDs(t *testing.T) {
	text := "# Heading\n" + strings.Repeat("A", 160) + "\n"
	in := Input{File: "long.md", Language: "markdown", CommitHash: "abc", Source: []byte(text),
		Spans: []parse.SymbolSpan{{Name: "heading", Kind: types.KindDocSection, StartLine: 1, EndLine: 2, Text: text}}}
	chunks := New(Options{MaxInputTokens: 20}).Chunk(in)
	seen := map[string]bool{}
	var joined strings.Builder
	for _, ch := range chunks {
		if seen[ch.ID] {
			t.Fatalf("duplicate ID for repeated fragment: %s", ch.ID)
		}
		seen[ch.ID] = true
		joined.WriteString(ch.Text)
	}
	if joined.String() != text {
		t.Fatalf("single-line split lost source text")
	}
}

func TestLongMarkdownSplitPrefersFenceAndListBoundaries(t *testing.T) {
	if got := docBoundaryCut([]string{"```go\n", "alpha\n", "\n", "beta\n", "```\n", "tail\n"}); got != 5 {
		t.Fatalf("split inside fenced code block at %d", got)
	}
	if got := docBoundaryCut([]string{"- first\n", "  continuation\n", "- second\n"}); got != 2 {
		t.Fatalf("split inside list item at %d", got)
	}
	text := "# Guide\n" + "```go\n" + strings.Repeat("fmt.Println(1)\n", 5) + "```\n" +
		"- first item\n" + "  continuation\n" + "- second item\n" + strings.Repeat("tail line\n", 8)
	in := Input{File: "guide.md", Language: "markdown", CommitHash: "abc", Source: []byte(text),
		Spans: []parse.SymbolSpan{{Name: "guide", Kind: types.KindDocSection, StartLine: 1,
			EndLine: strings.Count(text, "\n"), Text: text}}}
	chunks := New(Options{MaxInputTokens: 30}).Chunk(in)
	if len(chunks) < 2 {
		t.Fatalf("expected split, got %d", len(chunks))
	}
	var combined strings.Builder
	for _, part := range chunks {
		if len(part.Text) > 30*charsPerToken {
			t.Fatalf("child exceeds embedding cap: %d bytes", len(part.Text))
		}
		combined.WriteString(part.Text)
	}
	if combined.String() != text {
		t.Fatal("split did not preserve fenced/list source bytes")
	}
}

func TestTruncationKeepsHeadAndMarker(t *testing.T) {
	long := strings.Repeat("a", 1000)
	in := Input{
		File:       "x.go",
		Language:   "go",
		CommitHash: "abc",
		Source:     []byte("package x\n"),
		Spans: []parse.SymbolSpan{
			{Name: "Big", Kind: types.KindFunction, StartLine: 1, EndLine: 1, Text: long},
		},
	}
	// MaxInputTokens=50 → ~200 chars
	chunks := New(Options{MaxInputTokens: 50}).Chunk(in)
	// Find the symbol chunk (not file_header).
	var bigChunk types.Chunk
	for _, c := range chunks {
		if c.ChunkKind == types.ChunkSymbol {
			bigChunk = c
			break
		}
	}
	if len(bigChunk.Text) > 50*charsPerToken {
		t.Errorf("text not truncated: len=%d", len(bigChunk.Text))
	}
	if !strings.Contains(bigChunk.Text, "[CKV-TRUNCATED]") {
		t.Errorf("truncation marker missing: %q", bigChunk.Text)
	}
	if !strings.HasPrefix(bigChunk.Text, "aaa") {
		t.Errorf("head not preserved: %q", bigChunk.Text)
	}
}

// TestLongFunctionSplitsIntoMultipleChunks verifies that a multi-line
// function body exceeding MaxInputTokens gets split into N
// ChunkFunctionSplit chunks instead of being head-truncated.
func TestLongFunctionSplitsIntoMultipleChunks(t *testing.T) {
	// 60 distinct lines, each ~20 chars → ~1200 chars total.
	bodyLines := []string{}
	for range 60 {
		bodyLines = append(bodyLines, "  doWork(stepNum)  ")
	}
	long := "func Big() {\n" + strings.Join(bodyLines, "\n") + "\n}"

	// MaxInputTokens=50 → ~200 char cap. Body is ~1200 chars → must split.
	chunks := New(Options{MaxInputTokens: 50}).Chunk(Input{
		File:       "x.go",
		Language:   "go",
		CommitHash: "abc",
		Source:     []byte("package x\n"),
		Spans: []parse.SymbolSpan{
			{Name: "Big", Kind: types.KindFunction, StartLine: 10, EndLine: 71, Text: long},
		},
	})

	// Find every function_split chunk.
	splits := []types.Chunk{}
	for _, c := range chunks {
		if c.ChunkKind == types.ChunkFunctionSplit {
			splits = append(splits, c)
		}
	}
	if len(splits) < 2 {
		t.Fatalf("expected ≥2 function_split chunks; got %d (chunks=%d)", len(splits), len(chunks))
	}

	// Every split must carry the :chunk:N suffix and a distinct line range.
	seenLines := map[int]bool{}
	for i, c := range splits {
		want := "Big:chunk:" + itoa(i+1)
		if c.SymbolName != want {
			t.Errorf("splits[%d].SymbolName = %q, want %q", i, c.SymbolName, want)
		}
		if c.SymbolKind != types.KindFunction {
			t.Errorf("splits[%d].SymbolKind = %q, want Function", i, c.SymbolKind)
		}
		if c.StartLine < 10 || c.EndLine > 71 {
			t.Errorf("splits[%d] line range out of span: %d-%d (span 10-71)", i, c.StartLine, c.EndLine)
		}
		if seenLines[c.StartLine] {
			t.Errorf("splits[%d] StartLine=%d duplicated; windows must be disjoint", i, c.StartLine)
		}
		seenLines[c.StartLine] = true
		if c.ID == "" {
			t.Errorf("splits[%d] missing chunk_id", i)
		}
	}
	// Splits must be ordered by start_line so reassembly is trivial.
	for i := 1; i < len(splits); i++ {
		if splits[i].StartLine <= splits[i-1].StartLine {
			t.Errorf("splits not in line order: [%d].StartLine=%d ≤ [%d].StartLine=%d",
				i, splits[i].StartLine, i-1, splits[i-1].StartLine)
		}
	}
}

// TestShortFunctionNotSplit verifies the threshold side: a function
// comfortably under MaxInputTokens still goes through the regular
// single-chunk path (ChunkSymbol, no :chunk:N suffix).
func TestShortFunctionNotSplit(t *testing.T) {
	short := "func Small() {\n  return 1\n}"
	chunks := New(Options{MaxInputTokens: 50}).Chunk(Input{
		File: "x.go", Language: "go", CommitHash: "abc",
		Source: []byte("package x\n"),
		Spans: []parse.SymbolSpan{
			{Name: "Small", Kind: types.KindFunction, StartLine: 1, EndLine: 3, Text: short},
		},
	})
	for _, c := range chunks {
		if c.ChunkKind == types.ChunkFunctionSplit {
			t.Errorf("short function should not split; got %+v", c)
		}
		if strings.Contains(c.SymbolName, ":chunk:") {
			t.Errorf("short function should not carry chunk suffix; got %q", c.SymbolName)
		}
	}
}

// TestSplitOnlyForFunctionLikeKinds verifies splitting is restricted
// to Function/Method. Types, structs, interfaces, contracts, and
// markdown sections fall back to truncation — splitting prose loses
// structure and Solidity/TS types are typically short anyway.
func TestSplitOnlyForFunctionLikeKinds(t *testing.T) {
	long := "struct Big {\n" + strings.Repeat("  field T\n", 60) + "}"
	chunks := New(Options{MaxInputTokens: 50}).Chunk(Input{
		File: "x.go", Language: "go", CommitHash: "abc",
		Source: []byte("package x\n"),
		Spans: []parse.SymbolSpan{
			{Name: "BigStruct", Kind: types.KindStruct, StartLine: 1, EndLine: 62, Text: long},
		},
	})
	for _, c := range chunks {
		if c.ChunkKind == types.ChunkFunctionSplit {
			t.Errorf("non-function kind should not split; got %+v", c)
		}
	}
}

// TestSplitChunkIDsAreDistinct ensures every split gets a unique
// chunk_id. Critical for the store's PRIMARY KEY constraint and for
// incremental reindex (DeleteByFile + Upsert sequence).
func TestSplitChunkIDsAreDistinct(t *testing.T) {
	bodyLines := []string{}
	for range 80 {
		bodyLines = append(bodyLines, "  step()")
	}
	long := "func Big() {\n" + strings.Join(bodyLines, "\n") + "\n}"
	chunks := New(Options{MaxInputTokens: 30}).Chunk(Input{
		File: "x.go", Language: "go", CommitHash: "abc",
		Source: []byte("package x\n"),
		Spans: []parse.SymbolSpan{
			{Name: "Big", Kind: types.KindFunction, StartLine: 1, EndLine: 82, Text: long},
		},
	})
	ids := map[string]bool{}
	for _, c := range chunks {
		if ids[c.ID] {
			t.Errorf("duplicate chunk_id: %s", c.ID)
		}
		ids[c.ID] = true
	}
}

// itoa is a tiny helper kept local so the test file doesn't pull in
// strconv just for one call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	out := []byte{}
	for n > 0 {
		out = append([]byte{byte('0' + n%10)}, out...)
		n /= 10
	}
	return string(out)
}

func TestEmptyFileNoHeader(t *testing.T) {
	chunks := New(Options{}).Chunk(Input{File: "empty.go", Language: "go", CommitHash: "x", Source: nil})
	if len(chunks) != 0 {
		t.Errorf("empty file should produce no chunks, got %d", len(chunks))
	}
}

// Markdown inputs skip the file_header chunk because every heading
// section is already its own chunk — emitting a leading-N-lines chunk
// on top would duplicate the first section verbatim and inflate
// retrieval noise.
func TestMarkdownSkipsFileHeader(t *testing.T) {
	src := []byte("# Title\n\nbody\n\n## Sub\n\nmore\n")
	in := Input{
		File:       "x.md",
		Language:   "markdown",
		CommitHash: "abc",
		Source:     src,
		Spans: []parse.SymbolSpan{
			{Name: "title", Kind: types.KindDocSection, StartLine: 1, EndLine: 4, Text: "# Title\n\nbody\n\n"},
			{Name: "sub", Kind: types.KindDocSection, StartLine: 5, EndLine: 7, Text: "## Sub\n\nmore\n"},
		},
	}
	chunks := New(Options{}).Chunk(in)
	stats := Summarize(chunks)
	if stats.FileHeader != 0 {
		t.Errorf("markdown should not produce file_header chunks, got %d", stats.FileHeader)
	}
	if stats.Symbol != 0 {
		t.Errorf("DocSection spans should not produce symbol chunks (got %d) — chunk_kind=doc is the new classification", stats.Symbol)
	}
	if stats.Doc != 2 {
		t.Errorf("expected 2 doc chunks, got %d", stats.Doc)
	}
	for _, c := range chunks {
		if c.ChunkKind != types.ChunkDoc {
			t.Errorf("expected ChunkDoc for %s, got %s", c.SymbolName, c.ChunkKind)
		}
	}
}

// TestSummarize_CanonicalAndFlow covers the added counters: canonical_id
// coverage and the flow-corpus chunk kinds.
func TestSummarize_CanonicalAndFlow(t *testing.T) {
	chunks := []types.Chunk{
		{ChunkKind: types.ChunkSymbol, CanonicalID: "pkg.A", StartLine: 1},
		{ChunkKind: types.ChunkSymbol}, // unaligned: no canonical_id
		{ChunkKind: types.ChunkFlowStep, CanonicalID: "pkg.B"},
		{ChunkKind: types.ChunkFlowSpine},
		{ChunkKind: types.ChunkFileHeader, CanonicalID: "pkg.C"},
		{ChunkKind: types.ChunkFunctionSplit, CanonicalID: "pkg.D", StartLine: 2},
	}
	s := Summarize(chunks)
	if s.CanonicalID != 2 {
		t.Errorf("CanonicalID = %d, want 2", s.CanonicalID)
	}
	if s.FlowStep != 1 || s.FlowSpine != 1 {
		t.Errorf("flow counts = step %d / spine %d, want 1 / 1", s.FlowStep, s.FlowSpine)
	}
	if s.Symbol != 3 || s.Total != 6 {
		t.Errorf("symbol=%d total=%d, want 3 / 6", s.Symbol, s.Total)
	}
}

func TestSplitLongSpan_OverlapAndContextHeader(t *testing.T) {
	var body strings.Builder
	body.WriteString("// ValidateBlock checks block invariants before commit.\n")
	body.WriteString("func ValidateBlock(ctx context.Context, b *Block) error {\n")
	for i := 1; i <= 40; i++ {
		if i%10 == 0 {
			body.WriteString("\tif err := checkStep(); err != nil {\n")
			body.WriteString("\t\treturn err\n")
			body.WriteString("\t}\n\n")
			continue
		}
		body.WriteString("\tstep_" + itoa(i) + "_work()\n")
	}
	body.WriteString("\treturn nil\n}")
	text := body.String()
	endLine := 10 + strings.Count(text, "\n")

	const budget = 420
	in := Input{
		File:       "consensus/validate.go",
		Language:   "go",
		CommitHash: "deadbeef",
		Source:     []byte("package consensus\n"),
		Spans: []parse.SymbolSpan{
			{
				Name:      "ValidateBlock",
				Kind:      types.KindFunction,
				StartLine: 10,
				EndLine:   endLine,
				Text:      text,
			},
		},
	}

	chunksA := filterSplits(New(Options{MaxInputTokens: 8192, MaxTextBytes: budget}).Chunk(in))
	chunksB := filterSplits(New(Options{MaxInputTokens: 8192, MaxTextBytes: budget}).Chunk(in))
	if len(chunksA) < 3 {
		t.Fatalf("expected at least 3 split chunks, got %d", len(chunksA))
	}

	// Deterministic ChunkIDs and shared ParentID across all parts.
	parentID := chunksA[0].ParentID
	if parentID == "" {
		t.Fatal("expected ParentID to be populated")
	}
	total := len(chunksA)
	for i, c := range chunksA {
		if c.ID != chunksB[i].ID {
			t.Errorf("part %d ChunkID not deterministic: %s vs %s", i+1, c.ID, chunksB[i].ID)
		}
		if c.ChunkKind != types.ChunkFunctionSplit {
			t.Errorf("part %d ChunkKind = %s, want function_split", i+1, c.ChunkKind)
		}
		if len(c.Text) > budget {
			t.Errorf("part %d bytes = %d exceeds MaxTextBytes %d", i+1, len(c.Text), budget)
		}
		if !utf8.ValidString(c.Text) {
			t.Errorf("part %d is not valid UTF-8", i+1)
		}
		if c.ParentID != parentID || c.ParentStartLine != 10 || c.ParentEndLine != endLine || c.PartOrdinal != i+1 {
			t.Errorf("part %d metadata mismatch: %+v", i+1, c)
		}
		if i == 0 {
			if strings.HasPrefix(c.Text, "// [context:") {
				t.Errorf("part 1 should not carry context header, got %q", c.Text)
			}
		} else {
			wantHeader := "// [context: consensus/validate.go | func ValidateBlock(ctx context.Context, b *Block) error | part " + itoa(i+1) + "/" + itoa(total) + "]\n"
			if !strings.HasPrefix(c.Text, wantHeader) {
				t.Errorf("part %d missing expected context header %q; got %q", i+1, wantHeader, c.Text)
			}
		}
	}

	// Verify consecutive parts have line overlap (StartLine of part k <= EndLine of part k-1)
	// and shared source lines in their bodies.
	overlapCount := 0
	for i := 1; i < len(chunksA); i++ {
		if chunksA[i].StartLine <= chunksA[i-1].EndLine {
			overlapCount++
		}
		if chunksA[i].StartLine <= chunksA[i-1].StartLine {
			t.Errorf("part %d StartLine=%d must strictly exceed part %d StartLine=%d", i+1, chunksA[i].StartLine, i, chunksA[i-1].StartLine)
		}
	}
	if overlapCount == 0 {
		t.Fatalf("expected consecutive split parts to overlap in line ranges; got %+v", chunksA)
	}
}

func TestSplitLongSpan_PythonContextPrefix(t *testing.T) {
	var body strings.Builder
	body.WriteString("def process_items(items: list[str]) -> int:\n")
	for i := 0; i < 35; i++ {
		body.WriteString("    total += len(items)\n")
	}
	body.WriteString("    return total")
	text := body.String()

	chunks := filterSplits(New(Options{MaxTextBytes: 350}).Chunk(Input{
		File:     "worker/batch.py",
		Language: "python",
		Source:   []byte(text),
		Spans: []parse.SymbolSpan{
			{Name: "process_items", Kind: types.KindFunction, StartLine: 1, EndLine: 1 + strings.Count(text, "\n"), Text: text},
		},
	}))
	if len(chunks) < 2 {
		t.Fatalf("expected >= 2 chunks, got %d", len(chunks))
	}
	if !strings.HasPrefix(chunks[1].Text, "# [context: worker/batch.py | def process_items(items: list[str]) -> int: | part 2/") {
		t.Errorf("expected python # [context: ...] header on part 2, got %q", chunks[1].Text)
	}
	for i, c := range chunks {
		if len(c.Text) > 350 {
			t.Errorf("part %d len=%d > 350", i+1, len(c.Text))
		}
	}
}

func TestSplitLongSpan_PrefersStructuralBoundary(t *testing.T) {
	// Put a closing brace + blank line right before the target window end
	// so chooseStructuralBoundary prefers splitting cleanly at the block end.
	var lines []string
	lines = append(lines, "func Run() {")
	for i := 0; i < 12; i++ {
		lines = append(lines, "\tif cond() {")
		lines = append(lines, "\t\tdoSomethingLongEnoughToCount()")
		lines = append(lines, "\t}")
		lines = append(lines, "")
	}
	lines = append(lines, "}")
	text := strings.Join(lines, "\n")

	chunks := filterSplits(New(Options{MaxTextBytes: 360}).Chunk(Input{
		File:     "pkg/run.go",
		Language: "go",
		Source:   []byte(text),
		Spans: []parse.SymbolSpan{
			{Name: "Run", Kind: types.KindFunction, StartLine: 1, EndLine: len(lines), Text: text},
		},
	}))
	if len(chunks) < 2 {
		t.Fatalf("expected >= 2 chunks, got %d", len(chunks))
	}
	// First chunk should end on a clean block boundary (blank line or '}'), not mid-if.
	firstLines := strings.Split(chunks[0].Text, "\n")
	last := strings.TrimSpace(firstLines[len(firstLines)-1])
	if last != "" && last != "}" {
		t.Errorf("expected part 1 to split at '}' or blank line boundary, ended with %q", last)
	}
}

func TestSplitLongSpan_TinyBudgetNoInfiniteLoop(t *testing.T) {
	text := "func SmallSteps() {\n" + strings.Repeat("\twork(alpha, beta)\n", 15) + "}"
	for _, budget := range []int{12, 24, 48, 80} {
		chunks := filterSplits(New(Options{MaxTextBytes: budget}).Chunk(Input{
			File:     "a/b/c.go",
			Language: "go",
			Source:   []byte(text),
			Spans: []parse.SymbolSpan{
				{Name: "SmallSteps", Kind: types.KindFunction, StartLine: 1, EndLine: 17, Text: text},
			},
		}))
		if len(chunks) < 2 {
			t.Fatalf("budget=%d: expected split chunks, got %d", budget, len(chunks))
		}
		for i, c := range chunks {
			if len(c.Text) > budget {
				t.Errorf("budget=%d part %d len=%d exceeds budget", budget, i+1, len(c.Text))
			}
			if !utf8.ValidString(c.Text) {
				t.Errorf("budget=%d part %d invalid UTF-8", budget, i+1)
			}
			if i > 0 && c.StartLine <= chunks[i-1].StartLine {
				t.Errorf("budget=%d part %d did not advance StartLine (%d <= %d)", budget, i+1, c.StartLine, chunks[i-1].StartLine)
			}
		}
	}
}

func filterSplits(chunks []types.Chunk) []types.Chunk {
	var out []types.Chunk
	for _, c := range chunks {
		if c.ChunkKind == types.ChunkFunctionSplit {
			out = append(out, c)
		}
	}
	return out
}
