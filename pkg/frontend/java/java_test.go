package java_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestJavaNewFrontend_DefaultNeverLaunchesLSPOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script marker")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "java-lsp.started")
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "jdtls"), []byte(script), 0o755); err != nil {
		t.Fatalf("write jdtls: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	javaPath := filepath.Join(root, "Main.java")
	if err := os.WriteFile(javaPath, []byte("package demo;\npublic class Main { public int add(int a, int b) { return a + b; } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope := spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "Main.java", AbsPath: javaPath, Package: "demo", Language: identity.LangJava, Layer: model.LayerProduction}},
	}

	fe := java.NewFrontend()
	defer func() { _ = fe.Close() }()
	if _, err := fe.EnrichSemantic(context.Background(), scope, nil); err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewFrontend() with no options launched fake jdtls on PATH (marker stat err=%v)", err)
	}
}
