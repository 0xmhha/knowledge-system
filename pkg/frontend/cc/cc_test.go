package cc_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/cc"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestCCPreparseAndFrontends_PurePkg(t *testing.T) {
	src := []byte("#ifdef USE_A\nint f() { return 1; }\n#else\nint f() { return 2; }\n#endif\n")
	res := cc.Preparse(src, map[string]string{"USE_A": "1"})
	if len(res.Output) != len(src) {
		t.Fatalf("Preparse length = %d, want %d", len(res.Output), len(src))
	}
	if !bytes.Contains(res.Output, []byte("return 1")) || bytes.Contains(res.Output, []byte("return 2")) {
		t.Fatalf("unexpected Preparse output: %q", string(res.Output))
	}

	ctx := context.Background()
	root := t.TempDir()
	cPath := filepath.Join(root, "calc.c")
	cSrc := []byte("int add(int a, int b) { return a + b; }\n")
	if err := os.WriteFile(cPath, cSrc, 0o644); err != nil {
		t.Fatalf("write calc.c: %v", err)
	}

	cfe := cc.NewCFrontend(cc.WithEnableLSP(false))
	defer func() { _ = cfe.Close() }()
	fu, err := cfe.ExtractFast(ctx, spi.ScopedFile{
		Path:     "calc.c",
		AbsPath:  cPath,
		Language: identity.LangC,
		Layer:    model.LayerProduction,
	}, cSrc)
	if err != nil {
		t.Fatalf("ExtractFast(c): %v", err)
	}
	if len(fu.Symbols) == 0 {
		t.Fatal("expected C symbols from ExtractFast")
	}
}
