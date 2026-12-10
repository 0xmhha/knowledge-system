package treesitter

import (
	"context"
	"testing"
)

func TestShimReexports(t *testing.T) {
	pool := NewPool(DefaultPoolOptions())
	defer pool.Close()

	err := pool.ParseWith(context.Background(), "ts", []byte("export function ok(): number { return 1; }\n"), func(tree *Tree) error {
		if tree.RootNode() == nil {
			t.Fatal("nil root node")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ParseWith: %v", err)
	}
	res := ElideBody("go", "func f() {\n\treturn\n}", 1, DefaultElideOptions())
	if res.OriginalLines != 3 {
		t.Fatalf("OriginalLines = %d, want 3", res.OriginalLines)
	}
}
