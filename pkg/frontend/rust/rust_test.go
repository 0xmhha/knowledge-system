package rust_test

import (
	"context"
	"os"
	"path/filepath"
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
