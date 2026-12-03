package mcphandlers

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/graph/store"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

// nPlusOneOnlyReader wraps store.Reader without forwarding BatchAllCode,
// forcing buildCodeIndex to take the N+1 fallback path for parity testing.
type nPlusOneOnlyReader struct {
	store.Reader
}

func (n *nPlusOneOnlyReader) TestFileRoles() (map[string]bool, bool, error) {
	if tr, ok := n.Reader.(store.TestFileReader); ok {
		return tr.TestFileRoles()
	}
	return nil, false, nil
}

func TestBuildCodeIndex_BatchParity(t *testing.T) {
	st := newFixtureStore(t)

	batchIdx, err := buildCodeIndex(safeReader(st))
	if err != nil {
		t.Fatalf("buildCodeIndex(batch): %v", err)
	}
	n1Idx, err := buildCodeIndex(safeReader(&nPlusOneOnlyReader{Reader: st}))
	if err != nil {
		t.Fatalf("buildCodeIndex(n+1): %v", err)
	}

	if len(batchIdx.decls) == 0 {
		t.Fatal("batchIdx has 0 declarations")
	}
	if len(batchIdx.decls) != len(n1Idx.decls) {
		t.Fatalf("decl count mismatch: batch=%d n+1=%d", len(batchIdx.decls), len(n1Idx.decls))
	}

	byKey := func(idx *codeIndex) map[string]codeDecl {
		m := make(map[string]codeDecl, len(idx.decls))
		for _, d := range idx.decls {
			m[d.node.ID] = d
		}
		return m
	}

	bMap := byKey(batchIdx)
	nMap := byKey(n1Idx)
	if len(bMap) != len(nMap) {
		t.Fatalf("unique node ID count mismatch: batch=%d n+1=%d", len(bMap), len(nMap))
	}
	for id, bd := range bMap {
		nd, ok := nMap[id]
		if !ok {
			t.Fatalf("missing node ID %s in n+1 index", id)
		}
		if !reflect.DeepEqual(bd.node, nd.node) {
			t.Errorf("node %s mismatch:\nbatch: %+v\nn+1:   %+v", id, bd.node, nd.node)
		}
		if !reflect.DeepEqual(bd.lines, nd.lines) || bd.header != nd.header || bd.test != nd.test {
			t.Errorf("decl %s content mismatch", id)
		}
		if !reflect.DeepEqual(bd.full, nd.full) || !reflect.DeepEqual(bd.guard, nd.guard) || !reflect.DeepEqual(bd.lateCalls, nd.lateCalls) {
			t.Errorf("decl %s metadata mismatch", id)
		}
	}
}

func TestSearchCode_TrigramZeroFalseNegativesAndSpeedup(t *testing.T) {
	st := newFixtureStore(t)
	idx, err := buildCodeIndex(safeReader(st))
	if err != nil {
		t.Fatalf("buildCodeIndex: %v", err)
	}

	// Build a second identical index WITHOUT trigram prefiltering by comparing
	// against direct searchCode results across diverse searchCodeArgs.
	queries := []searchCodeArgs{
		{pattern: `current|Limit`, in: "body", tests: "exclude", resolve: true},
		{pattern: `current`, fixed: true, in: "body", tests: "exclude"},
		{pattern: `Current`, ignoreCase: true, in: "both", tests: "exclude"},
		{pattern: `Greet`, word: true, in: "both", tests: "exclude"},
		{pattern: `func \w*Current\(`, in: "name", tests: "exclude"},
		{pattern: `arm|fire`, in: "body", tests: "include"},
		{pattern: `ab`, in: "body", tests: "exclude"}, // <3-char fallback
		{pattern: `.`, in: "body", tests: "exclude"},  // wildcard fallback
	}

	for _, args := range queries {
		// Force trigram warm-up and run prefiltered query.
		withTri, err := searchCode(st, idx, args)
		if err != nil {
			t.Fatalf("searchCode(%+v) with trigram: %v", args, err)
		}

		// Run equivalent brute-force index (fresh codeIndex with pre-populated empty-trigram bypass?
		// Better: verify every hit matches and compare against a clean scan using a fresh codeIndex
		// where trigramOnce was already done with nil trigrams).
		brute := &codeIndex{
			decls:  idx.decls,
			byFile: idx.byFile,
			isTest: idx.isTest,
		}
		brute.trigramOnce.Do(func() { brute.trigrams = nil })

		withoutTri, err := searchCode(st, brute, args)
		if err != nil {
			t.Fatalf("searchCode(%+v) brute: %v", args, err)
		}

		if !reflect.DeepEqual(withTri, withoutTri) {
			t.Errorf("searchCode mismatch for %+v:\nwithTrigram: %v\nbruteForce:  %v", args, withTri, withoutTri)
		}
	}

	// Synthetic 1,500-decl scale check to verify trigram prefilter speedup.
	large := &codeIndex{byFile: map[string][]int{}, isTest: func(string) bool { return false }}
	for i := 0; i < 1500; i++ {
		body := fmt.Sprintf("func Worker%d(ctx context.Context) int { return %d }", i, i)
		if i == 777 || i == 1234 {
			body = fmt.Sprintf("func PromoteTx%d(tx *Tx) error { return submit(tx) }", i)
		}
		large.decls = append(large.decls, codeDecl{
			node: types.Node{
				ID:            fmt.Sprintf("id_%013d", i),
				Type:          types.NodeFunction,
				Name:          fmt.Sprintf("Fn%d", i),
				QualifiedName: fmt.Sprintf("pkg.Fn%d", i),
				FilePath:      fmt.Sprintf("pkg/f%d.go", i/20),
				StartLine:     1,
				EndLine:       1,
				Language:      "go",
				Confidence:    types.ConfExtracted,
			},
			lines:  []string{body},
			header: body,
		})
	}
	// Warm up trigram index once.
	_ = large.trigramIndex()

	start := time.Now()
	res, err := searchCode(st, large, searchCodeArgs{pattern: `PromoteTx`, in: "body", tests: "exclude"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("large searchCode: %v", err)
	}
	if res["total_declarations"] != 2 {
		t.Fatalf("total_declarations = %v, want 2", res["total_declarations"])
	}
	if elapsed > 10*time.Millisecond {
		t.Errorf("prefiltered searchCode over 1500 decls took %v, want <10ms", elapsed)
	}
	t.Logf("1500-decl searchCode elapsed=%v", elapsed)
}

func TestSearchCode_ProductionFirstAndRelatedTests(t *testing.T) {
	st := newFixtureStore(t)
	idx, err := buildCodeIndex(safeReader(st))
	if err != nil {
		t.Fatalf("buildCodeIndex: %v", err)
	}

	// Default search_code (tests="exclude") never emits test hits.
	prodOnly, err := searchCode(st, idx, searchCodeArgs{pattern: `arm|fire`, in: "body", tests: "exclude"})
	if err != nil {
		t.Fatalf("searchCode(exclude): %v", err)
	}
	for _, h := range prodOnly["hits"].([]map[string]any) {
		if h["test"] == true {
			t.Errorf("production search returned test hit %v", h["qname"])
		}
	}

	// Mixed search (tests="include") always places every production hit before every test hit.
	mixed, err := searchCode(st, idx, searchCodeArgs{pattern: `arm`, in: "both", tests: "include"})
	if err != nil {
		t.Fatalf("searchCode(include): %v", err)
	}
	seenTest := false
	prodCount, testCount := 0, 0
	var prodIDs []string
	for _, h := range mixed["hits"].([]map[string]any) {
		if h["test"] == true {
			seenTest = true
			testCount++
		} else {
			if seenTest {
				t.Errorf("production hit %v appeared after a test hit", h["qname"])
			}
			prodCount++
		}
	}
	if prodCount == 0 || testCount == 0 {
		t.Fatalf("expected both prod and test hits for `arm`, got prod=%d test=%d", prodCount, testCount)
	}
	for _, d := range idx.decls {
		if !d.test && d.node.Name != "" {
			prodIDs = append(prodIDs, d.node.ID)
		}
	}
	rel := relatedTestsForHits(st, idx, prodIDs, 5)
	for _, r := range rel {
		if f, _ := r["file"].(string); !idx.isTest(f) {
			t.Errorf("relatedTestsForHits returned non-test file %q", f)
		}
	}
}
