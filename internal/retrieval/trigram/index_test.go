package trigram

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"
)

func TestZeroFalseNegativesAcrossPatterns(t *testing.T) {
	docs := []string{
		"package txpool\nfunc PromoteTx(tx *Transaction) error { return nil }",
		"package txpool\nfunc demoteTx(tx *Transaction) error { return nil }",
		"package rpc\nfunc HandleDeposit(ctx context.Context, amt uint64) {}",
		"package rpc\nfunc handleWithdraw(ctx context.Context) { FooBar() }",
		"package util\nvar ab = 1",
		"package util\nvar x = \"ſend_unicode_fold\"", // U+017F Latin small letter long s
		"package vm\nfunc ExecuteCall(gas uint64) { if gas == 0 { panic(\"oog\") } }",
		"package consensus\nfunc VerifyQuorum(sigs [][]byte) bool { return len(sigs) > 0 }",
		"package db\nfunc OpenReadOnly(path string) {}",
		"package math\nfunc AddUint256(a, b uint64) uint64 { return a + b }",
		"package alpha\nconst MaxPendingSlots = 4096",
		"package beta\ntype TxPoolConfig struct { PriceLimit uint64 }",
		"package gamma\nfunc SendMessage(msg string) { send(msg) }",
		"package delta\nfunc foobar() { foo(); bar(); fOo() }",
		"package eps\nfunc (s *Service) RenderHTML() string { return \"<div/>\" }",
	}

	idx := New()
	for i, d := range docs {
		idx.Add(uint32(i), d)
	}

	patterns := []struct {
		name           string
		pattern        string
		expectPrefilt  bool
	}{
		{"exact literal", `PromoteTx`, true},
		{"lowercase literal miss", `NoSuchIdentifierAnywhere`, true},
		{"alternation", `PromoteTx|HandleDeposit`, true},
		{"alternation with missing branch", `ExecuteCall|DoesNotExist`, true},
		{"alternation with short branch", `ExecuteCall|ab`, false},
		{"anchored start", `^func\s+Promote`, true},
		{"multiline anchored", `(?m)^func\s+HandleDeposit`, true},
		{"case insensitive", `(?i)txpool`, true},
		{"case insensitive mixed", `(?i)TxPoolConfig`, true},
		{"case insensitive with s fold", `(?i)send`, true},
		{"short 2-char literal", `ab`, false},
		{"short 1-char literal", `x`, false},
		{"pure wildcard", `.*`, false},
		{"word boundary", `\bVerifyQuorum\b`, true},
		{"plus quantifier", `foo+`, true},
		{"concat groups", `(Open)(ReadOnly)`, true},
		{"tiny char class", `f[oO]o`, true},
		{"dot wildcard inside", `Add.*256`, true},
		{"optional middle", `MaxPending(Extra)?Slots`, true},
		{"repeat exact", `MaxPending`, true},
		{"anchored end", `4096$`, true},
		{"quoted meta", `\*Transaction`, true},
		{"char class + literal", `[A-Z]andleDeposit`, true},
		{"unicode fold k", `(?i)panic`, true},
	}

	for _, tc := range patterns {
		t.Run(tc.name, func(t *testing.T) {
			rx := regexp.MustCompile(tc.pattern)
			cands, exact := idx.QueryRegex(tc.pattern)
			if exact != tc.expectPrefilt {
				t.Errorf("QueryRegex(%q) exactPrefilter = %v, want %v", tc.pattern, exact, tc.expectPrefilt)
			}
			candSet := make(map[uint32]bool, len(cands))
			for _, id := range cands {
				candSet[id] = true
			}
			for docID, text := range docs {
				if rx.MatchString(text) && !candSet[uint32(docID)] {
					t.Fatalf("FALSE NEGATIVE for pattern %q on doc %d (%q): candidates=%v", tc.pattern, docID, text, cands)
				}
			}
			if !slices.IsSorted(cands) {
				t.Errorf("candidates not sorted: %v", cands)
			}
		})
	}
}

func TestIntersectAndUnion(t *testing.T) {
	a := []uint32{1, 3, 5, 7, 9, 100}
	b := []uint32{2, 3, 6, 7, 100, 200}

	if got := Intersect(a, b); !reflect.DeepEqual(got, []uint32{3, 7, 100}) {
		t.Errorf("Intersect = %v, want [3 7 100]", got)
	}
	if got := Union(a, b); !reflect.DeepEqual(got, []uint32{1, 2, 3, 5, 6, 7, 9, 100, 200}) {
		t.Errorf("Union = %v, want [1 2 3 5 6 7 9 100 200]", got)
	}

	// Skewed galloping intersection.
	small := []uint32{5, 999, 1500}
	large := make([]uint32, 2000)
	for i := range large {
		large[i] = uint32(i)
	}
	if got := Intersect(small, large); !reflect.DeepEqual(got, []uint32{5, 999, 1500}) {
		t.Errorf("skewed Intersect = %v", got)
	}
}

func TestPostingsDeltaVarintRoundTrip(t *testing.T) {
	cases := [][]uint32{
		nil,
		{0},
		{42},
		{1, 2, 3, 10, 128, 129, 16384, 1<<24 + 7},
	}
	for _, want := range cases {
		enc := EncodePostings(want)
		got, err := DecodePostings(enc)
		if err != nil {
			t.Fatalf("DecodePostings(%v): %v", want, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("round-trip got %v, want %v", got, want)
		}
	}

	// Corrupt payloads must fail cleanly.
	if _, err := DecodePostings([]byte{0x80}); err == nil {
		t.Error("expected error on truncated varint count")
	}
	if _, err := DecodePostings([]byte{0x05, 0x01}); err == nil {
		t.Error("expected error when count exceeds payload bytes")
	}
}

func TestOutOfOrderAndDuplicateAdds(t *testing.T) {
	idx := New()
	idx.Add(10, "PromoteTx PromoteTx")
	idx.Add(2, "PromoteTx")
	idx.Add(5, "ab") // < 3 bytes: still tracked in docs

	if idx.DocCount() != 3 {
		t.Fatalf("DocCount = %d, want 3", idx.DocCount())
	}
	cands, exact := idx.QueryRegex(`PromoteTx`)
	if !exact || !reflect.DeepEqual(cands, []uint32{2, 10}) {
		t.Errorf("QueryRegex(PromoteTx) = %v, exact=%v, want [2 10], true", cands, exact)
	}
	all, exactAll := idx.QueryRegex(`ab`)
	if exactAll || !reflect.DeepEqual(all, []uint32{2, 5, 10}) {
		t.Errorf("QueryRegex(ab) = %v, exact=%v, want [2 5 10], false", all, exactAll)
	}
}

func TestQueryRegexLatency1000DocsUnder5ms(t *testing.T) {
	idx := buildBenchIndex(1500)
	start := time.Now()
	cands, exact := idx.QueryRegex(`PromoteTx|VerifyQuorum`)
	elapsed := time.Since(start)
	if !exact || len(cands) == 0 || len(cands) >= 1500 {
		t.Fatalf("unexpected candidates: len=%d exact=%v", len(cands), exact)
	}
	if elapsed > 5*time.Millisecond {
		t.Errorf("QueryRegex over 1500 docs took %v, want <5ms", elapsed)
	}
	t.Logf("1500 docs QueryRegex elapsed=%v candidates=%d", elapsed, len(cands))
}

func buildBenchIndex(n int) *Index {
	idx := New()
	for i := 0; i < n; i++ {
		var body string
		switch i % 50 {
		case 0:
			body = fmt.Sprintf("func PromoteTx%d(tx *Transaction) error { return pool.submit(tx) }", i)
		case 25:
			body = fmt.Sprintf("func VerifyQuorum%d(sigs [][]byte) bool { return len(sigs) >= 2 }", i)
		default:
			body = fmt.Sprintf("func WorkerMethod%d(ctx context.Context, val int) int { return val + %d }", i, i)
		}
		idx.Add(uint32(i), body)
	}
	return idx
}

func BenchmarkQueryRegex(b *testing.B) {
	idx := buildBenchIndex(2000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cands, _ := idx.QueryRegex(`PromoteTx|VerifyQuorum`)
		if len(cands) == 0 {
			b.Fatal("empty candidates")
		}
	}
}
