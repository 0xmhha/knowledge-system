package tsparser_test

import (
	"context"
	"errors"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter/cst"
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter/tsparser"
)

func TestPureGoTSBackend_ParsesAllGrammars(t *testing.T) {
	backend := tsparser.NewBackend()
	for _, lang := range []string{"ts", "tsx", "js", "jsx"} {
		if !backend.Supports(lang) {
			t.Fatalf("expected backend to support %q", lang)
		}
		p, err := backend.NewParser(lang)
		if err != nil {
			t.Fatalf("NewParser(%q): %v", lang, err)
		}
		tree, err := p.Parse(context.Background(), []byte("export function hello() { return 1; }\n"))
		if err != nil {
			p.Close()
			t.Fatalf("Parse(%q): %v", lang, err)
		}
		if tree.RootNode() == nil || tree.RootNode().ChildCount() == 0 {
			tree.Close()
			p.Close()
			t.Fatalf("expected non-empty CST for %q", lang)
		}
		tree.Close()
		p.Reset()
		p.Close()
	}

	if backend.Supports("python") {
		t.Fatal("did not expect TS backend to support python")
	}
	if _, err := backend.NewParser("python"); !errors.Is(err, cst.ErrUnsupportedGrammar) {
		t.Fatalf("expected ErrUnsupportedGrammar, got %v", err)
	}
}
