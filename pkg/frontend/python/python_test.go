package python_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/python"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestPythonFrontendAndC3MRO_PurePkg(t *testing.T) {
	bases := map[string][]string{
		"A": nil,
		"B": {"A"},
		"C": {"A"},
		"D": {"B", "C"},
	}
	mro := python.ComputeC3MRO(bases)
	want := []string{"D", "B", "C", "A"}
	if !reflect.DeepEqual(mro["D"], want) {
		t.Fatalf("MRO[D] = %v, want %v", mro["D"], want)
	}

	ctx := context.Background()
	root := t.TempDir()
	pyPath := filepath.Join(root, "app.py")
	src := []byte(`def helper(x: int) -> int:
    return x + 1

def main() -> int:
    return helper(1)
`)
	if err := os.WriteFile(pyPath, src, 0o644); err != nil {
		t.Fatalf("write app.py: %v", err)
	}

	fe := python.NewFrontend()
	defer func() { _ = fe.Close() }()
	fu, err := fe.ExtractFast(ctx, spi.ScopedFile{
		Path:     "app.py",
		AbsPath:  pyPath,
		Language: identity.LangPython,
		Layer:    model.LayerProduction,
	}, src)
	if err != nil {
		t.Fatalf("ExtractFast: %v", err)
	}
	if len(fu.Symbols) < 2 {
		t.Fatalf("expected >= 2 Python symbols, got %d", len(fu.Symbols))
	}
}
