package merge_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestOrchestrator_SkipsSymlinksTraversalAndOversizedWithWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.go")
	if err := os.WriteFile(secretPath, []byte("package app\nconst secret = \"secret_token_do_not_leak\"\n"), 0o644); err != nil {
		t.Fatalf("write secret.go: %v", err)
	}

	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/mergesec\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc SafeFn() {}\nfunc main() { SafeFn() }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.Symlink(secretPath, filepath.Join(repo, "leak.go")); err != nil {
		t.Fatalf("symlink leak.go: %v", err)
	}
	giantLine := []byte("// oversized merge source line\n")
	giantBuf := bytes.Repeat(giantLine, int((safefs.DefaultMaxSourceFileBytes+64)/int64(len(giantLine)))+1)
	if err := os.WriteFile(filepath.Join(repo, "giant.go"), giantBuf, 0o644); err != nil {
		t.Fatalf("write giant.go: %v", err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	dbPath := filepath.Join(t.TempDir(), "merge_sec.db")
	store := openTestStore(t, dbPath)
	reg := newTestRegistry()
	orch := merge.NewOrchestrator(store, reg)

	crafted := spi.BuildScope{
		Root:        repo,
		BuildSystem: "go",
		ConfigID:    "default",
		Files: []spi.ScopedFile{
			{Path: "main.go", AbsPath: filepath.Join(repo, "main.go"), Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
			{Path: "leak.go", AbsPath: filepath.Join(repo, "leak.go"), Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
			{Path: "../secret.go", AbsPath: secretPath, Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
			{Path: "giant.go", AbsPath: filepath.Join(repo, "giant.go"), Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
		},
	}

	rep, err := orch.BuildCold(context.Background(), crafted)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if rep.FilesTotal != 1 || rep.FilesProcessed != 1 {
		t.Fatalf("expected 1 safe file processed, got FilesTotal=%d FilesProcessed=%d", rep.FilesTotal, rep.FilesProcessed)
	}
	if len(rep.Warnings) != 3 {
		t.Fatalf("expected 3 skip warnings (leak.go, ../secret.go, giant.go), got %v", rep.Warnings)
	}
	if !strings.Contains(logBuf.String(), "giant.go") || !strings.Contains(logBuf.String(), "leak.go") {
		t.Fatalf("expected slog warnings, got %q", logBuf.String())
	}

	blobs, err := store.ListFileBlobs(rep.ViewGen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	if len(blobs) != 1 || blobs[0].FilePath != "main.go" {
		t.Fatalf("unexpected file_blobs: %+v", blobs)
	}
	for _, fb := range blobs {
		if strings.Contains(string(fb.Content), "secret_token_do_not_leak") {
			t.Fatalf("secret leaked into file_blobs: %s", fb.FilePath)
		}
	}

	// Incremental build introducing a new symlink must also skip cleanly with warning.
	if err := os.Symlink(secretPath, filepath.Join(repo, "inc_leak.go")); err != nil {
		t.Fatalf("symlink inc_leak.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc SafeFn() {}\nfunc SafeFn2() {}\nfunc main() { SafeFn(); SafeFn2() }\n"), 0o644); err != nil {
		t.Fatalf("update main.go: %v", err)
	}
	incScope := spi.BuildScope{
		Root:        repo,
		BuildSystem: "go",
		ConfigID:    "default",
		Files: []spi.ScopedFile{
			{Path: "main.go", AbsPath: filepath.Join(repo, "main.go"), Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
			{Path: "inc_leak.go", AbsPath: filepath.Join(repo, "inc_leak.go"), Language: "go", Package: "example.com/mergesec", Layer: model.LayerProduction},
		},
	}
	repInc, err := orch.BuildIncremental(context.Background(), incScope, rep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if len(repInc.Warnings) == 0 || !strings.Contains(strings.Join(repInc.Warnings, "\n"), "inc_leak.go") {
		t.Fatalf("expected inc_leak.go warning in incremental report, got %v", repInc.Warnings)
	}
	blobsInc, err := store.ListFileBlobs(repInc.ViewGen)
	if err != nil {
		t.Fatalf("ListFileBlobs(inc): %v", err)
	}
	if len(blobsInc) != 1 || blobsInc[0].FilePath != "main.go" {
		t.Fatalf("unexpected file_blobs after incremental: %+v", blobsInc)
	}
}
