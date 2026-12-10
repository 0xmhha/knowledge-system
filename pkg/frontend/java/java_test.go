package java_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/java"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestJavaFrontend_PurePkg(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	javaPath := filepath.Join(root, "Main.java")
	src := []byte(`package demo;

public class Main {
    public int add(int a, int b) {
        return a + b;
    }
}
`)
	if err := os.WriteFile(javaPath, src, 0o644); err != nil {
		t.Fatalf("write Main.java: %v", err)
	}

	fe := java.NewFrontend()
	defer func() { _ = fe.Close() }()
	fu, err := fe.ExtractFast(ctx, spi.ScopedFile{
		Path:     "Main.java",
		AbsPath:  javaPath,
		Package:  "demo",
		Language: identity.LangJava,
		Layer:    model.LayerProduction,
	}, src)
	if err != nil {
		t.Fatalf("ExtractFast: %v", err)
	}
	if len(fu.Symbols) == 0 {
		t.Fatal("expected Java symbols from ExtractFast")
	}
}
