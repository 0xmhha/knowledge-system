package rust_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/rust"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestRustFrontend_PurePkg(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	rsPath := filepath.Join(root, "lib.rs")
	src := []byte("pub fn square(x: i32) -> i32 { x * x }\n")
	if err := os.WriteFile(rsPath, src, 0o644); err != nil {
		t.Fatalf("write lib.rs: %v", err)
	}

	fe := rust.NewFrontend()
	defer func() { _ = fe.Close() }()
	fu, err := fe.ExtractFast(ctx, spi.ScopedFile{
		Path:     "lib.rs",
		AbsPath:  rsPath,
		Language: identity.LangRust,
		Layer:    model.LayerProduction,
	}, src)
	if err != nil {
		t.Fatalf("ExtractFast(rs): %v", err)
	}
	if len(fu.Symbols) == 0 {
		t.Fatal("expected Rust symbols from ExtractFast")
	}
}

func TestRustNewFrontend_DefaultNeverLaunchesLSPOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script marker")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "rs-lsp.started")
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "rust-analyzer"), []byte(script), 0o755); err != nil {
		t.Fatalf("write rust-analyzer: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	rsPath := filepath.Join(root, "lib.rs")
	if err := os.WriteFile(rsPath, []byte("pub fn square(x: i32) -> i32 { x * x }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope := spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "lib.rs", AbsPath: rsPath, Language: identity.LangRust, Layer: model.LayerProduction}},
	}

	fe := rust.NewFrontend()
	defer func() { _ = fe.Close() }()
	if _, err := fe.EnrichSemantic(context.Background(), scope, nil); err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewFrontend() with no options launched fake rust-analyzer on PATH (marker stat err=%v)", err)
	}
}
