package typescript_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/typescript"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestTypeScriptAndJSFrontend_PurePkg(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeFile := func(rel, content string) string {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		return full
	}

	tsPath := writeFile("src/user.ts", `export function greet(name: string): string {
  return "hi " + name;
}
`)
	jsPath := writeFile("src/app.js", `function helper(x) { return x + 1; }
export function run() { return helper(2); }
`)

	tsFE := typescript.NewFrontend()
	defer func() { _ = tsFE.Close() }()
	if tsFE.Language() != identity.LangTS {
		t.Fatalf("Language() = %q, want %q", tsFE.Language(), identity.LangTS)
	}
	tsSrc, _ := os.ReadFile(tsPath)
	fuTS, err := tsFE.ExtractFast(ctx, spi.ScopedFile{
		Path:     "src/user.ts",
		AbsPath:  tsPath,
		Language: identity.LangTS,
		Layer:    model.LayerProduction,
	}, tsSrc)
	if err != nil {
		t.Fatalf("ExtractFast(ts): %v", err)
	}
	if len(fuTS.Symbols) == 0 {
		t.Fatal("expected symbols from TS ExtractFast")
	}

	jsFE := typescript.NewJSFrontend()
	defer func() { _ = jsFE.Close() }()
	if jsFE.Language() != identity.LangJS {
		t.Fatalf("Language() = %q, want %q", jsFE.Language(), identity.LangJS)
	}
	jsVerifier := typescript.NewJSVerifier()
	defer func() { _ = jsVerifier.Close() }()
	jsScope := spi.BuildScope{
		Root: root,
		Files: []spi.ScopedFile{
			{Path: "src/app.js", AbsPath: jsPath, Language: identity.LangJS, Layer: model.LayerProduction},
		},
	}
	seq, err := jsVerifier.ComputeTruth(ctx, jsScope)
	if err != nil {
		t.Fatalf("ComputeTruth(js): %v", err)
	}
	decls := 0
	for f := range seq {
		if f.Kind == spi.TruthFactDecl {
			decls++
		}
	}
	if decls < 2 {
		t.Fatalf("expected >= 2 JS truth decls, got %d", decls)
	}
}

func TestTypeScriptNewFrontend_DefaultNeverLaunchesLSPOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script marker")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ts-lsp.started")
	for _, bin := range []string{"tsgo", "typescript-language-server"} {
		script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, bin), []byte(script), 0o755); err != nil {
			t.Fatalf("write %s: %v", bin, err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	root := t.TempDir()
	tsPath := filepath.Join(root, "app.ts")
	jsPath := filepath.Join(root, "app.js")
	if err := os.WriteFile(tsPath, []byte("export function f(): number { return 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsPath, []byte("export function g() { return 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tsFE := typescript.NewFrontend()
	defer func() { _ = tsFE.Close() }()
	if _, err := tsFE.EnrichSemantic(context.Background(), spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "app.ts", AbsPath: tsPath, Language: identity.LangTS, Layer: model.LayerProduction}},
	}, nil); err != nil {
		t.Fatalf("TS EnrichSemantic: %v", err)
	}

	jsFE := typescript.NewJSFrontend()
	defer func() { _ = jsFE.Close() }()
	if _, err := jsFE.EnrichSemantic(context.Background(), spi.BuildScope{
		Root:  root,
		Files: []spi.ScopedFile{{Path: "app.js", AbsPath: jsPath, Language: identity.LangJS, Layer: model.LayerProduction}},
	}, nil); err != nil {
		t.Fatalf("JS EnrichSemantic: %v", err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewFrontend()/NewJSFrontend() with no options launched fake TS LSP on PATH (marker stat err=%v)", err)
	}
}
