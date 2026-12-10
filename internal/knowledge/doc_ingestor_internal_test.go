package knowledge

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
)

func resolveMarkdownSymbolsBruteForce(explicitRefs []string, text string, idx symbolMentionIndex) []matchedSymbol {
	seen := make(map[string]int)
	var out []matchedSymbol
	add := func(sym model.Symbol, explicit bool) {
		if sym.SymbolID == "" {
			return
		}
		if pos, ok := seen[sym.SymbolID]; ok {
			if explicit {
				out[pos].explicit = true
			}
			return
		}
		seen[sym.SymbolID] = len(out)
		out = append(out, matchedSymbol{sym: sym, explicit: explicit})
	}
	for _, ref := range explicitRefs {
		if sym, ok := idx.byID[ref]; ok {
			add(sym, true)
			continue
		}
		for _, sym := range idx.byQName[ref] {
			add(sym, true)
		}
		for _, sym := range idx.bySimple[ref] {
			add(sym, true)
		}
	}
	for _, name := range idx.names {
		isQName := strings.ContainsAny(name, ".:/")
		isBackticked := strings.Contains(text, "`"+name+"`")
		if !isQName && !isBareAutoMentionAllowed(name, isBackticked, idx.pureIdentTopLevel[name]) {
			continue
		}
		if !containsIdentifier(text, name) {
			continue
		}
		for _, sym := range idx.autoByQName[name] {
			add(sym, false)
		}
		if !isQName {
			for _, sym := range idx.autoBySimple[name] {
				add(sym, false)
			}
		}
	}
	return out
}

func TestResolveMarkdownSymbols_ExactEquivalenceWithBruteForce(t *testing.T) {
	syms := []model.Symbol{
		{SymbolID: "go:a:OpenReadOnly", SimpleName: "OpenReadOnly", QualifiedName: "github.com/example/knowledge-system/internal/storage/sqlite:(*Store).OpenReadOnly", Kind: "callable"},
		{SymbolID: "go:a:Get", SimpleName: "Get", QualifiedName: "github.com/example/knowledge-system/internal/storage/sqlite:(*Store).Get", Kind: "callable"},
		{SymbolID: "go:a:ID", SimpleName: "ID", QualifiedName: "pkg.ID", Kind: "field"},
		{SymbolID: "go:a:ok", SimpleName: "ok", QualifiedName: "pkg.ok", Kind: "var"},
		{SymbolID: "go:a:op", SimpleName: "++", QualifiedName: "++", Kind: "callable"},
		{SymbolID: "go:a:dash", SimpleName: "a-b", QualifiedName: "a-b", Kind: "callable"},
		{SymbolID: "go:a:shortdash", SimpleName: "-x", QualifiedName: "-x", Kind: "callable"},
		{SymbolID: "go:a:Promote", SimpleName: "Promote", QualifiedName: "core.(*TxPool).Promote", Kind: "callable"},
		{SymbolID: "go:a:Promote2", SimpleName: "Promote", QualifiedName: "setup.Promote", Kind: "callable"},
	}
	idx := buildSymbolMentionIndex(syms)

	docs := []struct {
		name     string
		explicit []string
		text     string
	}{
		{
			name:     "composite_qname_and_backtick_short",
			explicit: []string{"OpenReadOnly"},
			text:     "See `ID` and github.com/example/knowledge-system/internal/storage/sqlite:(*Store).Get plus `++` and `-x` and a-b.",
		},
		{
			name: "short_unbackticked_ignored_and_prefix_suffix_not_matched",
			text: "ID ok myOpenReadOnly OpenReadOnly2 core.(*TxPool).Promote2 mycore.(*TxPool).Promote",
		},
		{
			name: "exact_qualified_match_with_multiple_simple_matches",
			text: "Calls core.(*TxPool).Promote() and setup.Promote; also checks `ok` and Get.",
		},
	}

	for _, tc := range docs {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveMarkdownSymbols(tc.explicit, tc.text, idx)
			want := resolveMarkdownSymbolsBruteForce(tc.explicit, tc.text, idx)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, want)
			}
		})
	}
}

func TestResolveMarkdownSymbols_40KSymbolsScaleLatency(t *testing.T) {
	const numSyms = 40000
	syms := make([]model.Symbol, 0, numSyms)
	for i := 0; i < numSyms; i++ {
		pkg := fmt.Sprintf("github.com/example/knowledge-system/internal/pkg%03d", i%200)
		name := fmt.Sprintf("SymbolFunc%05d", i)
		syms = append(syms, model.Symbol{
			SymbolID:      fmt.Sprintf("go:%s:%s", pkg, name),
			SimpleName:    name,
			QualifiedName: fmt.Sprintf("%s:(*Service%03d).%s", pkg, i%200, name),
			Kind:          "callable",
		})
	}

	idx := buildSymbolMentionIndex(syms)

	var docBuilder strings.Builder
	for i := 0; i < 80; i++ {
		docBuilder.WriteString("The knowledge-system incremental pipeline updates internal storage tables and checks SymbolFunc00042 and SymbolFunc39999.\n")
	}
	docText := docBuilder.String()

	start := time.Now()
	const numDocs = 200
	for i := 0; i < numDocs; i++ {
		matches := resolveMarkdownSymbols(nil, docText, idx)
		if len(matches) != 2 {
			t.Fatalf("expected 2 matched symbols, got %d", len(matches))
		}
	}
	elapsed := time.Since(start)
	t.Logf("40K symbols x %d markdown docs resolved in %v", numDocs, elapsed)
	if elapsed > 3*time.Second {
		t.Fatalf("resolveMarkdownSymbols took %v for 40K symbols x %d docs; expected < 3s", elapsed, numDocs)
	}
}

func TestResolveMarkdownSymbols_NoiseFilterPreservesExplicitAndQualified(t *testing.T) {
	syms := []model.Symbol{
		{SymbolID: "go:app:Record.name", SimpleName: "name", QualifiedName: "example.com/app:Record.name", Kind: "field", LangKind: "Go Field"},
		{SymbolID: "go:app:Record.body", SimpleName: "body", QualifiedName: "example.com/app:Record.body", Kind: "field", LangKind: "Go Field"},
		{SymbolID: "go:app:Record.meta", SimpleName: "meta", QualifiedName: "example.com/app:Record.meta", Kind: "field", LangKind: "Go Field"},
		{SymbolID: "go:app:OrderService.Process", SimpleName: "Process", QualifiedName: "example.com/app:(*OrderService).Process", Kind: "callable"},
		{SymbolID: "go:app:OrderService", SimpleName: "OrderService", QualifiedName: "example.com/app:OrderService", Kind: "type"},
		{SymbolID: "go:app:VerifyAndWriteV2Manifest", SimpleName: "VerifyAndWriteV2Manifest", QualifiedName: "example.com/app:VerifyAndWriteV2Manifest", Kind: "callable"},
		{SymbolID: "go:app:build_scope", SimpleName: "build_scope", QualifiedName: "example.com/app:build_scope", Kind: "callable"},
		// Local and anonymous symbols that must never match bare prose.
		{SymbolID: "go:app:Foo@a.go:12", SimpleName: "DistinctLocalHelper", QualifiedName: "example.com/app:Foo.DistinctLocalHelper@a.go:12", Kind: "callable", LangKind: "LocalVar"},
		{SymbolID: "go:app:Foo.func1", SimpleName: "ClosureHelper", QualifiedName: "example.com/app:Foo.func1", Kind: "callable", LangKind: "Closure"},
		{SymbolID: "go:app:Foo$anon", SimpleName: "AnonSym", QualifiedName: "example.com/app:Foo$anon", Kind: "callable", LangKind: "AnonymousFunc"},
		{SymbolID: "go:app:ParamSym", SimpleName: "ParamDistinct", QualifiedName: "example.com/app:ParamDistinct", Kind: "variable", LangKind: "Parameter"},
	}
	idx := buildSymbolMentionIndex(syms)

	// 1. Prose containing stopwords, short non-top-level lowercase words, and local/anonymous symbol names must produce 0 links.
	proseMatches := resolveMarkdownSymbols(nil, "The name, body, lines, data, error, meta, Process, DistinctLocalHelper, ClosureHelper, AnonSym, and ParamDistinct appear in prose.", idx)
	if len(proseMatches) != 0 {
		t.Fatalf("expected 0 matches from noisy prose, got %+v", proseMatches)
	}

	// 2. Qualified mentions, backticked non-stopwords, and distinctive CamelCase/snake_case symbols must resolve.
	richDoc := "See `OrderService.Process`, `Record.name`, `meta`, VerifyAndWriteV2Manifest, and build_scope."
	richMatches := resolveMarkdownSymbols(nil, richDoc, idx)
	gotIDs := make(map[string]bool, len(richMatches))
	for _, m := range richMatches {
		gotIDs[m.sym.SymbolID] = true
	}
	for _, wantID := range []string{
		"go:app:OrderService.Process",
		"go:app:Record.name",
		"go:app:Record.meta",
		"go:app:VerifyAndWriteV2Manifest",
		"go:app:build_scope",
	} {
		if !gotIDs[wantID] {
			t.Fatalf("expected %q to resolve in richDoc, got %+v", wantID, richMatches)
		}
	}

	// 3. Explicit Linked-Symbols references must ALWAYS resolve even for stopwords and local symbols.
	explicitMatches := resolveMarkdownSymbols([]string{"name", "go:app:Foo@a.go:12"}, "unrelated prose", idx)
	if len(explicitMatches) != 2 || !explicitMatches[0].explicit || !explicitMatches[1].explicit {
		t.Fatalf("expected 2 explicit matches, got %+v", explicitMatches)
	}
}
