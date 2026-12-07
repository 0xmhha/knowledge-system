package wire

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func TestEncodeDecode_LosslessRoundTrip_EdgeCases(t *testing.T) {
	doc := Document{
		Header: Header{
			Tool:         "code_context",
			Mode:         "root_cause",
			Layer:        "production",
			Config:       "linux-amd64-cgo",
			BudgetTokens: 2800,
			UsedTokens:   1420,
			Hash:         "sha256:9f2a4c",
			Extra: map[string]string{
				"notes": "space and,comma=ok",
				"empty": "",
			},
		},
		Sections: []Section{
			{
				Name:    "core",
				Comment: "CORE_SYMBOLS (Line-Anchored Full Bodies — cite exact file:line verbatim)",
				Fields:  []string{"id", "kind", "qname", "notes"},
				Rows: [][]string{
					{"sym:1", "method", `core.(*TxPool).Promote`, "normal text with \"quotes\" and 'single'"},
					{"sym:2", "func", "pkg.Korean한글", "한글 설계 의도:\t탭과\n줄바꿈\\백슬래시\r캐리지리턴"},
					{"# comment-like", "var", "", `leading # and \e and \n`},
					{"CKX1 fake_directive", "type", "T", ""},
					{"--- BODY fake:1-2 ---", "const", "C", `\\double\\backslash`},
				},
			},
			{
				Name:   "single_col",
				Fields: []string{"item"},
				Rows: [][]string{
					{"first"},
					{""},
					{`\e`},
					{"#"},
					{"last"},
				},
			},
			{
				Name:    "empty_rows_section",
				Comment: "EMPTY_OK",
				Fields:  []string{"a", "b"},
			},
		},
		Bodies: []BodyBlock{
			{
				File:      "pkg:mod/core/txpool.go",
				StartLine: 10,
				EndLine:   13,
				Lines: []BodyLine{
					{Line: 10, Text: "func Promote() {"},
					{Line: 11, Text: ""},
					{Line: 12, Text: "\t// # UNKNOWNS: inside comment is still a body line"},
					{Line: 13, Text: "}"},
				},
			},
		},
		Unknowns: []string{
			"1 dynamic callback via pool.hooks (unresolved_dynamic@852)",
			"multiline unknown:\nsecond line with \\ slash",
		},
	}

	encoded := Encode(doc)
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode failed: %v\nencoded:\n%s", err, encoded)
	}
	if !reflect.DeepEqual(decoded, doc) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v\nencoded:\n%s", decoded, doc, encoded)
	}
}

func TestFormatCard_SpecLayoutAndRoundTrip(t *testing.T) {
	bodySrc := "func (pool *TxPool) PromoteExecutables(accounts []common.Address) []*types.Transaction {\n" +
		"\tpool.mu.Lock()\n" +
		"\tdefer pool.mu.Unlock()\n" +
		"\tpool.pending[addr].UpdateTipCache(tx) // [CONSTRAINT #132]\n" +
		"}"

	card := Card{
		Header: Header{
			Tool:         "code_context",
			Mode:         "root_cause",
			Layer:        "production",
			Config:       "linux-amd64-cgo",
			BudgetTokens: 2800,
			UsedTokens:   1420,
			Hash:         "sha256:9f2a4c",
		},
		Core: []CoreSymbol{
			{
				ID:         "sym:4821",
				Kind:       "method",
				QName:      "core.(*TxPool).PromoteExecutables",
				File:       "core/txpool/txpool.go",
				Span:       "812-816",
				Authority:  0.94,
				Provenance: "compiler_verified",
			},
		},
		Bodies: []BodyBlock{
			AnchorBody("core/txpool/txpool.go", 812, bodySrc),
		},
		Relations: []Relation{
			{
				Dir:           "IN",
				Edge:          "calls",
				Provenance:    "compiler_verified",
				FromLine:      402,
				TargetQName:   "core.(*TxPool).reset",
				File:          "core/txpool/txpool.go",
				Span:          "380-435",
				ElidedSummary: "func reset(oldHead, newHead *Header) { /* 52 lines; calls PromoteExecutables@402 under no-lock */ }",
			},
			{
				Dir:           "OUT",
				Edge:          "writes_field",
				Provenance:    "compiler_verified",
				FromLine:      841,
				TargetQName:   "core.TxPool.pending",
				File:          "core/txpool/txpool.go",
				Span:          "142-142",
				ElidedSummary: "pending map[common.Address]*txList",
			},
		},
		Alerts: []Alert{
			{
				Severity: "HIGH",
				Category: "LIVENESS",
				RuleID:   "LOCK_ORDER_INVERSION",
				FileLine: "core/txpool/txpool.go:848",
				Evidence: "holds pool.mu@813 -> calls Enqueue which acquires subpool.mu@615",
			},
		},
		Constraints: []Constraint{
			{
				SourceID: "domain:#132",
				Role:     "constrains",
				Verified: "verified",
				Summary:  "Per-tx tip cache is intentionally retained across re-injections; do NOT delete on reset (PR #77 rationale).",
			},
		},
		RelatedTests: []RelatedTest{
			{
				QName: "core.TestTxPoolPromoteReorg",
				File:  "core/txpool/txpool_test.go",
				Line:  512,
			},
		},
		Unknowns: []string{
			"1 dynamic callback via pool.hooks (unresolved_dynamic@852); 0 dropped production edges.",
		},
	}

	wireText := FormatCard(card)

	for _, wantSubstr := range []string{
		"CKX1 tool=code_context mode=root_cause layer=production config=linux-amd64-cgo budget_tokens=2800 used_tokens=1420 hash=sha256:9f2a4c",
		"CKX1 section=core fields=id,kind,qname,file,span,authority,provenance",
		"--- BODY core/txpool/txpool.go:812-816 ---",
		"812| func (pool *TxPool) PromoteExecutables(",
		"813| \tpool.mu.Lock()",
		"CKX1 section=relations fields=dir,edge,provenance,from_line,target_qname,file,span,elided_summary",
		"CKX1 section=alerts fields=severity,category,rule_id,file_line,evidence",
		"CKX1 section=constraints fields=source_id,role,verified,summary",
		"CKX1 section=related_tests fields=qname,file,line",
		"# UNKNOWNS: 1 dynamic callback via pool.hooks (unresolved_dynamic@852); 0 dropped production edges.",
	} {
		if !strings.Contains(wireText, wantSubstr) {
			t.Errorf("FormatCard output missing %q\nfull output:\n%s", wantSubstr, wireText)
		}
	}

	decoded, err := Decode(wireText)
	if err != nil {
		t.Fatalf("Decode(FormatCard) failed: %v", err)
	}
	wantDoc := BuildCardDocument(card)
	if !reflect.DeepEqual(decoded, wantDoc) {
		t.Fatalf("card round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, wantDoc)
	}
}

func TestDecode_Errors(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", "   \n "},
		{"missing_header", "not a ckx1 header\n"},
		{"bad_budget", "CKX1 tool=x budget_tokens=abc\n"},
		{"missing_fields", "CKX1 tool=x\nCKX1 section=core\n"},
		{"col_mismatch", "CKX1 tool=x\nCKX1 section=core fields=a,b,c\n1\t2\n"},
		{"bad_body_header", "CKX1 tool=x\n--- BODY no_span ---\n"},
		{"unexpected_line", "CKX1 tool=x\nstray_row\t1\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Decode(tc.raw); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

// estimateTokens approximates LLM BPE token counts by splitting identifiers,
// numbers, whitespace-separated words, and punctuation runs.
func estimateTokens(s string) int {
	tokens := 0
	inWord := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			inWord = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			if !inWord {
				tokens++
				inWord = true
			}
		} else {
			inWord = false
			tokens++
		}
	}
	return tokens
}

func TestCKX1_TokenAndByteSavingsVsCompactJSON(t *testing.T) {
	type jsonRelRow struct {
		Dir           string `json:"dir"`
		Edge          string `json:"edge"`
		Provenance    string `json:"provenance"`
		FromLine      int    `json:"from_line"`
		TargetQName   string `json:"target_qname"`
		File          string `json:"file"`
		Span          string `json:"span"`
		ElidedSummary string `json:"elided_summary"`
	}
	type jsonPayload struct {
		Tool      string       `json:"tool"`
		Mode      string       `json:"mode"`
		Layer     string       `json:"layer"`
		Config    string       `json:"config"`
		Relations []jsonRelRow `json:"relations"`
	}

	var rels []Relation
	var jsonRels []jsonRelRow
	for i := range 20 {
		dir := "IN"
		edge := "calls"
		if i%2 == 1 {
			dir = "OUT"
			edge = "dispatches_to"
		}
		qname := fmt.Sprintf("core.(*TxPool).ProcessBatch%02d", i)
		file := fmt.Sprintf("core/txpool/batch_%02d.go", i%5)
		span := fmt.Sprintf("%d-%d", 100+i*12, 130+i*12)
		summary := fmt.Sprintf("func ProcessBatch%02d(ctx context.Context, txs []*Transaction) error { /* 28 lines; acquires pool.mu */ }", i)
		rels = append(rels, Relation{
			Dir:           dir,
			Edge:          edge,
			Provenance:    "compiler_verified",
			FromLine:      400 + i*3,
			TargetQName:   qname,
			File:          file,
			Span:          span,
			ElidedSummary: summary,
		})
		jsonRels = append(jsonRels, jsonRelRow{
			Dir:           dir,
			Edge:          edge,
			Provenance:    "compiler_verified",
			FromLine:      400 + i*3,
			TargetQName:   qname,
			File:          file,
			Span:          span,
			ElidedSummary: summary,
		})
	}

	ckx1Str := FormatCard(Card{
		Header: Header{
			Tool:   "code_context",
			Mode:   "root_cause",
			Layer:  "production",
			Config: "linux-amd64-cgo",
		},
		Relations: rels,
	})
	jsonBytes, err := json.Marshal(jsonPayload{
		Tool:      "code_context",
		Mode:      "root_cause",
		Layer:     "production",
		Config:    "linux-amd64-cgo",
		Relations: jsonRels,
	})
	if err != nil {
		t.Fatal(err)
	}

	byteReduction := 1.0 - float64(len(ckx1Str))/float64(len(jsonBytes))
	ckxTokens := estimateTokens(ckx1Str)
	jsonTokens := estimateTokens(string(jsonBytes))
	tokenReduction := 1.0 - float64(ckxTokens)/float64(jsonTokens)

	t.Logf("20-row table: compactJSON=%d bytes (%d est. tokens), CKX1=%d bytes (%d est. tokens), byte_reduction=%.1f%%, token_reduction=%.1f%%",
		len(jsonBytes), jsonTokens, len(ckx1Str), ckxTokens, byteReduction*100, tokenReduction*100)

	if byteReduction < 0.25 {
		t.Fatalf("CKX1 byte reduction = %.1f%%, want >= 25.0%%", byteReduction*100)
	}
	if tokenReduction < 0.25 {
		t.Fatalf("CKX1 token reduction = %.1f%%, want >= 25.0%%", tokenReduction*100)
	}
}

func TestFormatCard_NineFieldRelationsRoundTripAndSavings(t *testing.T) {
	type jsonRelRow9 struct {
		Dir           string `json:"dir"`
		Edge          string `json:"edge"`
		Provenance    string `json:"provenance"`
		FromLine      int    `json:"from_line"`
		SrcQName      string `json:"src_qname"`
		TargetQName   string `json:"target_qname"`
		File          string `json:"file"`
		Span          string `json:"span"`
		ElidedSummary string `json:"elided_summary"`
	}
	type jsonPayload9 struct {
		Tool      string        `json:"tool"`
		Mode      string        `json:"mode"`
		Layer     string        `json:"layer"`
		Config    string        `json:"config"`
		Relations []jsonRelRow9 `json:"relations"`
	}

	var rels []Relation
	var jsonRels []jsonRelRow9
	for i := range 20 {
		dir := "OUT"
		edge := "calls"
		srcQ := fmt.Sprintf("core.(*Router).Dispatch%02d", i)
		dstQ := fmt.Sprintf("core.(*Handler).Execute%02d", i)
		if i%2 == 1 {
			dir = "IN"
			edge = "dispatches_to"
			srcQ, dstQ = dstQ, srcQ
		}
		// Include one row with empty ElidedSummary and one with special characters.
		summary := fmt.Sprintf("func Execute%02d(ctx context.Context) error { /* 24 lines */ }", i)
		if i == 0 {
			summary = ""
		} else if i == 3 {
			summary = "line1\twith_tab\nand\\slash"
		}
		file := fmt.Sprintf("core/router/handler_%02d.go", i%5)
		span := fmt.Sprintf("%d-%d", 50+i*10, 75+i*10)
		rels = append(rels, Relation{
			Dir:           dir,
			Edge:          edge,
			Provenance:    "static_flow:vta",
			FromLine:      100 + i*3,
			SrcQName:      srcQ,
			TargetQName:   dstQ,
			File:          file,
			Span:          span,
			ElidedSummary: summary,
		})
		jsonRels = append(jsonRels, jsonRelRow9{
			Dir:           dir,
			Edge:          edge,
			Provenance:    "static_flow:vta",
			FromLine:      100 + i*3,
			SrcQName:      srcQ,
			TargetQName:   dstQ,
			File:          file,
			Span:          span,
			ElidedSummary: summary,
		})
	}

	card := Card{
		Header: Header{
			Tool:   "code_flow",
			Mode:   "both",
			Layer:  "production",
			Config: "linux-amd64",
		},
		Relations: rels,
	}

	wireText := FormatCard(card)
	wantHeader := "CKX1 section=relations fields=dir,edge,provenance,from_line,src_qname,target_qname,file,span,elided_summary"
	if !strings.Contains(wireText, wantHeader) {
		t.Fatalf("missing 9-field relations header %q\noutput:\n%s", wantHeader, wireText)
	}

	decoded, err := Decode(wireText)
	if err != nil {
		t.Fatalf("Decode 9-field wire failed: %v\n%s", err, wireText)
	}
	wantDoc := BuildCardDocument(card)
	if !reflect.DeepEqual(decoded, wantDoc) {
		t.Fatalf("9-field round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, wantDoc)
	}

	jsonBytes, err := json.Marshal(jsonPayload9{
		Tool:      "code_flow",
		Mode:      "both",
		Layer:     "production",
		Config:    "linux-amd64",
		Relations: jsonRels,
	})
	if err != nil {
		t.Fatal(err)
	}
	byteReduction := 1.0 - float64(len(wireText))/float64(len(jsonBytes))
	ckxTokens := estimateTokens(wireText)
	jsonTokens := estimateTokens(string(jsonBytes))
	tokenReduction := 1.0 - float64(ckxTokens)/float64(jsonTokens)
	t.Logf("20-row 9-field table: compactJSON=%d bytes (%d est. tokens), CKX1=%d bytes (%d est. tokens), byte_reduction=%.1f%%, token_reduction=%.1f%%",
		len(jsonBytes), jsonTokens, len(wireText), ckxTokens, byteReduction*100, tokenReduction*100)
	if byteReduction < 0.25 {
		t.Fatalf("9-field CKX1 byte reduction = %.1f%%, want >= 25.0%%", byteReduction*100)
	}
	if tokenReduction < 0.25 {
		t.Fatalf("9-field CKX1 token reduction = %.1f%%, want >= 25.0%%", tokenReduction*100)
	}
}

func TestBuildCardDocument_RelationsConditionalColumns(t *testing.T) {
	t.Run("multi_lines_trailing_column_and_pure_from_line_roundtrip", func(t *testing.T) {
		card := Card{
			Header: Header{Tool: "code_context", Mode: "summary"},
			Relations: []Relation{
				{
					Dir:           "OUT",
					Edge:          "calls",
					Provenance:    "compiler_verified",
					FromLine:      12,
					FromLines:     []int{12, 45, 78},
					SrcQName:      "pkg.Caller",
					TargetQName:   "pkg.Callee",
					File:          "pkg/a.go",
					Span:          "10-80",
					ElidedSummary: "func Callee()",
				},
				{
					Dir:           "IN",
					Edge:          "calls",
					Provenance:    "compiler_verified",
					FromLine:      99,
					FromLines:     []int{99},
					SrcQName:      "pkg.Other",
					TargetQName:   "pkg.Caller",
					File:          "pkg/b.go",
					Span:          "90-105",
					ElidedSummary: "",
				},
			},
		}

		doc := BuildCardDocument(card)
		if len(doc.Sections) != 1 {
			t.Fatalf("got %d sections, want 1", len(doc.Sections))
		}
		sec := doc.Sections[0]
		wantFields := []string{"dir", "edge", "provenance", "from_line", "src_qname", "target_qname", "file", "span", "elided_summary", "lines"}
		if !reflect.DeepEqual(sec.Fields, wantFields) {
			t.Fatalf("Fields = %v, want %v", sec.Fields, wantFields)
		}
		if sec.Fields[3] != "from_line" {
			t.Fatalf("Fields[3] = %q, want %q", sec.Fields[3], "from_line")
		}
		for i, row := range sec.Rows {
			if _, err := strconv.Atoi(row[3]); err != nil {
				t.Fatalf("row %d from_line %q is not a pure integer: %v", i, row[3], err)
			}
		}
		if got, want := sec.Rows[0][9], "12,45,78"; got != want {
			t.Fatalf("row 0 lines = %q, want %q", got, want)
		}
		if got := sec.Rows[1][9]; got != "" {
			t.Fatalf("row 1 lines = %q, want empty", got)
		}

		wireText := FormatCard(card)
		decoded, err := Decode(wireText)
		if err != nil {
			t.Fatalf("Decode failed: %v\nwire:\n%s", err, wireText)
		}
		if !reflect.DeepEqual(decoded, doc) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, doc)
		}
	})

	t.Run("omit_elided_summary_when_all_empty", func(t *testing.T) {
		card := Card{
			Header: Header{Tool: "code_context", Mode: "summary"},
			Relations: []Relation{
				{
					Dir:         "OUT",
					Edge:        "calls",
					Provenance:  "compiler_verified",
					FromLine:    15,
					TargetQName: "pkg.TargetA",
					File:        "pkg/a.go",
					Span:        "10-20",
				},
				{
					Dir:         "IN",
					Edge:        "reads_field",
					Provenance:  "compiler_verified",
					FromLine:    25,
					TargetQName: "pkg.TargetB",
					File:        "pkg/b.go",
					Span:        "20-30",
				},
			},
		}

		doc := BuildCardDocument(card)
		sec := doc.Sections[0]
		wantFields := []string{"dir", "edge", "provenance", "from_line", "target_qname", "file", "span"}
		if !reflect.DeepEqual(sec.Fields, wantFields) {
			t.Fatalf("Fields = %v, want %v", sec.Fields, wantFields)
		}

		wireText := FormatCard(card)
		if strings.Contains(wireText, "elided_summary") {
			t.Fatalf("unexpected elided_summary column in wire output:\n%s", wireText)
		}
		decoded, err := Decode(wireText)
		if err != nil {
			t.Fatalf("Decode failed: %v\nwire:\n%s", err, wireText)
		}
		if !reflect.DeepEqual(decoded, doc) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, doc)
		}
	})

	t.Run("omit_elided_summary_keep_lines_when_multi_line_without_summaries", func(t *testing.T) {
		card := Card{
			Header: Header{Tool: "code_flow", Mode: "both"},
			Relations: []Relation{
				{
					Dir:         "OUT",
					Edge:        "calls",
					Provenance:  "compiler_verified",
					FromLine:    12,
					FromLines:   []int{12, 34},
					SrcQName:    "pkg.Src",
					TargetQName: "pkg.Dst",
					File:        "pkg/flow.go",
					Span:        "10-40",
				},
			},
		}

		doc := BuildCardDocument(card)
		sec := doc.Sections[0]
		wantFields := []string{"dir", "edge", "provenance", "from_line", "src_qname", "target_qname", "file", "span", "lines"}
		if !reflect.DeepEqual(sec.Fields, wantFields) {
			t.Fatalf("Fields = %v, want %v", sec.Fields, wantFields)
		}
		wireText := FormatCard(card)
		decoded, err := Decode(wireText)
		if err != nil {
			t.Fatalf("Decode failed: %v\nwire:\n%s", err, wireText)
		}
		if !reflect.DeepEqual(decoded, doc) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, doc)
		}
	})

	t.Run("keep_elided_summary_when_any_row_has_summary_and_omit_lines_when_single_or_empty", func(t *testing.T) {
		card := Card{
			Header: Header{Tool: "code_context", Mode: "summary"},
			Relations: []Relation{
				{
					Dir:           "OUT",
					Edge:          "calls",
					Provenance:    "compiler_verified",
					FromLine:      42,
					FromLines:     []int{42},
					TargetQName:   "pkg.A",
					File:          "pkg/a.go",
					Span:          "40-50",
					ElidedSummary: "",
				},
				{
					Dir:           "OUT",
					Edge:          "calls",
					Provenance:    "compiler_verified",
					FromLine:      55,
					TargetQName:   "pkg.B",
					File:          "pkg/b.go",
					Span:          "50-60",
					ElidedSummary: "func B()",
				},
			},
		}

		doc := BuildCardDocument(card)
		sec := doc.Sections[0]
		wantFields := []string{"dir", "edge", "provenance", "from_line", "target_qname", "file", "span", "elided_summary"}
		if !reflect.DeepEqual(sec.Fields, wantFields) {
			t.Fatalf("Fields = %v, want %v", sec.Fields, wantFields)
		}
		wireText := FormatCard(card)
		if strings.Contains(wireText, ",lines") {
			t.Fatalf("unexpected lines column when hasMultiLines=false:\n%s", wireText)
		}
		decoded, err := Decode(wireText)
		if err != nil {
			t.Fatalf("Decode failed: %v\nwire:\n%s", err, wireText)
		}
		if !reflect.DeepEqual(decoded, doc) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", decoded, doc)
		}
	})
}
