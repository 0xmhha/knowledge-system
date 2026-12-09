package golang

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func fixtureGoRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	return p
}

func TestExtractor_DetectAndExtractBuildTags(t *testing.T) {
	ext := NewExtractor()
	if ext.BuildSystem() != "go" {
		t.Fatalf("BuildSystem() = %q, want go", ext.BuildSystem())
	}

	root := fixtureGoRoot(t)
	if !ext.Detect(root) {
		t.Fatalf("Detect(%q) = false, want true", root)
	}
	if ext.Detect(t.TempDir()) {
		t.Fatalf("Detect(empty temp dir) = true, want false")
	}

	ctx := context.Background()

	// 1. CGO enabled (default cgo build).
	cgoScope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("Extract(cgo=1): %v", err)
	}
	if cgoScope.BuildSystem != "go" || cgoScope.ConfigID == "" || cgoScope.ToolchainHash == "" || cgoScope.ScopeDigest == "" {
		t.Fatalf("incomplete scope metadata: %+v", cgoScope)
	}
	if len(cgoScope.EntryPoints) != 1 || cgoScope.EntryPoints[0] != "example.com/cks-golden/cmd/app" {
		t.Fatalf("EntryPoints = %v, want [example.com/cks-golden/cmd/app]", cgoScope.EntryPoints)
	}

	byPathCGO := make(map[string]spi.ScopedFile, len(cgoScope.Files))
	for _, f := range cgoScope.Files {
		byPathCGO[f.Path] = f
	}
	if _, ok := byPathCGO["pkg/disambig/sig/verify_cgo.go"]; !ok {
		t.Fatalf("expected pkg/disambig/sig/verify_cgo.go in CGO_ENABLED=1 scope")
	}
	if _, ok := byPathCGO["pkg/disambig/sig/verify_nocgo.go"]; ok {
		t.Fatalf("unexpected pkg/disambig/sig/verify_nocgo.go in CGO_ENABLED=1 scope")
	}

	// Verify layer classifications.
	if got := byPathCGO["pkg/disambig/core/gen_genesis.go"].Layer; got != model.LayerGenerated {
		t.Fatalf("gen_genesis.go layer = %q, want generated", got)
	}
	if got := byPathCGO["pkg/secrat/zz_generated_mock.go"].Layer; got != model.LayerGenerated {
		t.Fatalf("zz_generated_mock.go layer = %q, want generated", got)
	}
	if got := byPathCGO["pkg/dispatch/dispatch_test.go"].Layer; got != model.LayerTest {
		t.Fatalf("dispatch_test.go layer = %q, want test", got)
	}
	if got := byPathCGO["pkg/dispatch/engine.go"].Layer; got != model.LayerProduction {
		t.Fatalf("engine.go layer = %q, want production", got)
	}

	// 2. CGO_ENABLED=0 (!cgo excludes verify_cgo.go and includes verify_nocgo.go).
	nocgoScope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "0"},
	})
	if err != nil {
		t.Fatalf("Extract(cgo=0): %v", err)
	}
	byPathNoCGO := make(map[string]spi.ScopedFile, len(nocgoScope.Files))
	for _, f := range nocgoScope.Files {
		byPathNoCGO[f.Path] = f
	}
	if _, ok := byPathNoCGO["pkg/disambig/sig/verify_cgo.go"]; ok {
		t.Fatalf("unexpected pkg/disambig/sig/verify_cgo.go in CGO_ENABLED=0 scope")
	}
	if _, ok := byPathNoCGO["pkg/disambig/sig/verify_nocgo.go"]; !ok {
		t.Fatalf("expected pkg/disambig/sig/verify_nocgo.go in CGO_ENABLED=0 scope")
	}
	if nocgoScope.ScopeDigest == cgoScope.ScopeDigest {
		t.Fatalf("ScopeDigest did not change between CGO_ENABLED=1 and CGO_ENABLED=0")
	}
	if nocgoScope.ConfigID == cgoScope.ConfigID {
		t.Fatalf("ConfigID did not differ between CGO_ENABLED=1 and CGO_ENABLED=0: %q", cgoScope.ConfigID)
	}
}

func TestExtractor_BuildTagsSkipTestsAndExecguardIsolation(t *testing.T) {
	// Verify GOFLAGS from parent environment is neutralized by execguard.GoIsolatedEnv.
	t.Setenv("GOFLAGS", "-invalid-flag-should-be-stripped")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/scopetest\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte("package main\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatalf("write main_test.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tagged.go"), []byte("//go:build customtag\n\npackage main\nfunc tagged() {}\n"), 0o644); err != nil {
		t.Fatalf("write tagged.go: %v", err)
	}

	ext := NewExtractor()
	scope, err := ext.Extract(context.Background(), dir, spi.ScopeOptions{
		BuildTags: []string{"customtag"},
		SkipTests: true,
	})
	if err != nil {
		t.Fatalf("Extract with customtag and SkipTests: %v", err)
	}

	files := make(map[string]bool, len(scope.Files))
	for _, f := range scope.Files {
		files[f.Path] = true
	}
	if !files["main.go"] || !files["tagged.go"] {
		t.Fatalf("expected main.go and tagged.go in scope, got %v", files)
	}
	if files["main_test.go"] {
		t.Fatalf("expected main_test.go to be excluded when SkipTests=true")
	}
}
