package v2build_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func TestRun_PluggableMemoryGraphStore(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/v2mem\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc Hello() int { return 7 }\nfunc main() { _ = Hello() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mem := memory.New()
	res1, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:    root,
		Mode:       v2build.ModeGraph,
		GraphStore: mem.Graph(),
	})
	if err != nil {
		t.Fatalf("v2build.Run cold on memory.Store: %v", err)
	}
	if res1.BuildReport.ViewGen <= 0 || res1.BuildReport.SymbolsWritten < 2 || res1.BuildReport.EdgesWritten < 1 {
		t.Fatalf("unexpected cold build report: %+v", res1.BuildReport)
	}

	// Incremental no-op reuse on memory.Store.
	res2, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:     root,
		Mode:        v2build.ModeGraph,
		Incremental: true,
		GraphStore:  mem.Graph(),
	})
	if err != nil {
		t.Fatalf("v2build.Run incremental clean on memory.Store: %v", err)
	}
	if res2.BuildReport.Route != "clean" || res2.BuildReport.ViewGen != res1.BuildReport.ViewGen {
		t.Fatalf("expected clean reuse of gen %d, got route=%s gen=%d", res1.BuildReport.ViewGen, res2.BuildReport.Route, res2.BuildReport.ViewGen)
	}
}
