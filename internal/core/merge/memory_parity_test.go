package merge_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/golang"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func TestOrchestrator_MemoryStoreColdAndIncrementalParity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/memparity\n\ngo 1.24\n")
	writeFile("a.go", "package demo\n\nfunc Alpha() int { return Beta() }\n")
	writeFile("b.go", "package demo\n\nfunc Beta() int { return 1 }\n")

	scope := spi.BuildScope{
		Root:        root,
		ConfigID:    "default",
		BuildSystem: "go",
		Files: []spi.ScopedFile{
			{Path: "a.go", AbsPath: filepath.Join(root, "a.go"), Language: "go", Layer: model.LayerProduction},
			{Path: "b.go", AbsPath: filepath.Join(root, "b.go"), Language: "go", Layer: model.LayerProduction},
		},
	}

	newReg := func() *spi.Registry {
		r := spi.NewRegistry()
		r.RegisterFrontend(golang.NewFrontend())
		return r
	}

	memStore := memory.New()
	sqlStore, err := sqlite.Open(filepath.Join(t.TempDir(), "parity.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = sqlStore.Close() }()
	if err := sqlStore.Migrate(); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}

	memOrch := merge.NewOrchestrator(memStore.Graph(), newReg())
	sqlOrch := merge.NewOrchestrator(sqlStore.Graph(), newReg())

	memCold, err := memOrch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("mem BuildCold: %v", err)
	}
	sqlCold, err := sqlOrch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("sql BuildCold: %v", err)
	}
	if memCold.SymbolsWritten != sqlCold.SymbolsWritten || memCold.EdgesWritten != sqlCold.EdgesWritten {
		t.Fatalf("cold parity mismatch: mem=(syms=%d,edges=%d) sql=(syms=%d,edges=%d)",
			memCold.SymbolsWritten, memCold.EdgesWritten, sqlCold.SymbolsWritten, sqlCold.EdgesWritten)
	}
	if memCold.SymbolsWritten < 2 || memCold.EdgesWritten < 1 {
		t.Fatalf("expected >=2 symbols and >=1 edge, got syms=%d edges=%d", memCold.SymbolsWritten, memCold.EdgesWritten)
	}

	// Incremental build after modifying b.go and adding c.go.
	writeFile("b.go", "package demo\n\nfunc Beta() int { return Gamma() }\n")
	writeFile("c.go", "package demo\n\nfunc Gamma() int { return 42 }\n")
	scope2 := scope
	scope2.Files = append(append([]spi.ScopedFile(nil), scope.Files...), spi.ScopedFile{
		Path: "c.go", AbsPath: filepath.Join(root, "c.go"), Language: "go", Layer: model.LayerProduction,
	})

	memInc, err := memOrch.BuildIncremental(ctx, scope2, memCold.ViewGen)
	if err != nil {
		t.Fatalf("mem BuildIncremental: %v", err)
	}
	sqlInc, err := sqlOrch.BuildIncremental(ctx, scope2, sqlCold.ViewGen)
	if err != nil {
		t.Fatalf("sql BuildIncremental: %v", err)
	}
	if memInc.SymbolsWritten != sqlInc.SymbolsWritten || memInc.EdgesWritten != sqlInc.EdgesWritten {
		t.Fatalf("incremental parity mismatch: mem=(syms=%d,edges=%d) sql=(syms=%d,edges=%d)",
			memInc.SymbolsWritten, memInc.EdgesWritten, sqlInc.SymbolsWritten, sqlInc.EdgesWritten)
	}
}
