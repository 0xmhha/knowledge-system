package treesittercgo

import (
	"context"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/frontends/treesitter"
)

func TestBackendAndPoolIntegration(t *testing.T) {
	backend := NewBackend()
	for _, lang := range []string{"ts", "tsx", "js", "jsx"} {
		if !backend.Supports(lang) {
			t.Fatalf("expected backend to support %q", lang)
		}
	}
	if backend.Supports("brainfuck") {
		t.Fatal("did not expect backend to support unknown language")
	}

	pool := treesitter.NewPool(treesitter.PoolOptions{
		MaxParsersPerLang: 2,
		HeavyGateLimit:    1,
		LargeFileBytes:    treesitter.DefaultLargeFileBytes,
		DefaultTimeout:    3 * time.Second,
	}, treesitter.WithCSTBackend(backend))
	defer pool.Close()

	cases := []struct {
		lang string
		src  string
		kind string
	}{
		{
			lang: "ts",
			src:  `export async function fetchUser(id: string): Promise<string> { return id; }`,
			kind: "export_statement",
		},
		{
			lang: "tsx",
			src:  `export const View = () => <div className="ok"><span>hi</span></div>;`,
			kind: "export_statement",
		},
		{
			lang: "js",
			src:  `function add(a, b) { return a + b; }`,
			kind: "function_declaration",
		},
		{
			lang: "jsx",
			src:  `export function Card({ title }) { return <section>{title}</section>; }`,
			kind: "export_statement",
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			err := pool.ParseWith(context.Background(), tc.lang, []byte(tc.src), func(tree *treesitter.Tree) error {
				root := tree.RootNode()
				if root == nil {
					t.Fatal("nil root node")
				}
				if root.HasError() {
					t.Fatalf("unexpected syntax error for %s", tc.lang)
				}
				if root.ChildCount() == 0 || root.Child(0).Kind() != tc.kind {
					t.Fatalf("first child kind = %q, want %q", root.Child(0).Kind(), tc.kind)
				}
				if tc.lang == "js" {
					fn := root.Child(0)
					if fn.ChildByFieldName("name") == nil {
						t.Fatal("expected name field on function_declaration")
					}
					if fn.Parent() != root {
						t.Fatal("expected fn.Parent() == root")
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("ParseWith(%s): %v", tc.lang, err)
			}
		})
	}
}
