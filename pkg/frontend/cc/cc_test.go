package cc_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestCCNewFrontend_DefaultNeverLaunchesLSPOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script marker")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "clangd.started")
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "clangd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write clangd: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	cPath := filepath.Join(root, "calc.c")
	cppPath := filepath.Join(root, "calc.cpp")
	if err := os.WriteFile(cPath, []byte("int add(int a, int b) { return a + b; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cppPath, []byte("int sub(int a, int b) { return a - b; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfe := cc.NewCFrontend()
	defer func() { _ = cfe.Close() }()
	if _, err := cfe.EnrichSemantic(context.Background(), spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "calc.c", AbsPath: cPath, Language: identity.LangC, Layer: model.LayerProduction}},
	}, nil); err != nil {
		t.Fatalf("C EnrichSemantic: %v", err)
	}

	cppfe := cc.NewCPPFrontend()
	defer func() { _ = cppfe.Close() }()
	if _, err := cppfe.EnrichSemantic(context.Background(), spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "calc.cpp", AbsPath: cppPath, Language: identity.LangCPP, Layer: model.LayerProduction}},
	}, nil); err != nil {
		t.Fatalf("CPP EnrichSemantic: %v", err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewCFrontend()/NewCPPFrontend() with no options launched fake clangd on PATH (marker stat err=%v)", err)
	}
}
