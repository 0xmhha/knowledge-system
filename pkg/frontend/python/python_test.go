package python_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

func TestPythonNewFrontend_DefaultNeverLaunchesLSPOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script marker")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "py-lsp.started")
	for _, bin := range []string{"pyright-langserver", "basedpyright-langserver"} {
		script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, bin), []byte(script), 0o755); err != nil {
			t.Fatalf("write %s: %v", bin, err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	pyPath := filepath.Join(root, "app.py")
	if err := os.WriteFile(pyPath, []byte("def f():\n    return 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope := spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "app.py", AbsPath: pyPath, Language: identity.LangPython, Layer: model.LayerProduction}},
	}

	fe := python.NewFrontend()
	defer func() { _ = fe.Close() }()
	if _, err := fe.EnrichSemantic(context.Background(), scope, nil); err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewFrontend() with no options launched fake Python LSP on PATH (marker stat err=%v)", err)
	}
}
