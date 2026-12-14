package cks_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

func TestCKSEngine_DocsIngestSkipsSymlinksAndOversizedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretDoc := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(secretDoc, []byte("# Secret Doc\n\nsecret_token_do_not_leak_cks\n"), 0o644); err != nil {
		t.Fatalf("write secret.md: %v", err)
	}
	outsideSub := filepath.Join(outside, "nested")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideSub, "nested.md"), []byte("# Nested\n\nsecret_token_do_not_leak_cks\n"), 0o644); err != nil {
		t.Fatalf("write nested.md: %v", err)
	}

	srcDir := writeSampleGoProject(t)
	docsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(docsDir, "safe.md"), []byte("# Safe Guide\n\nNormal documented architecture note.\n"), 0o644); err != nil {
		t.Fatalf("write safe.md: %v", err)
	}
	if err := os.Symlink(secretDoc, filepath.Join(docsDir, "leak.md")); err != nil {
		t.Fatalf("symlink leak.md: %v", err)
	}
	if err := os.Symlink(outsideSub, filepath.Join(docsDir, "escape_dir")); err != nil {
		t.Fatalf("symlink escape_dir: %v", err)
	}

	giantLine := []byte("Repeated cks markdown body line.\n")
	giantBuf := bytes.Repeat(giantLine, int((safefs.DefaultMaxSourceFileBytes+64)/int64(len(giantLine)))+1)
	if err := os.WriteFile(filepath.Join(docsDir, "giant.md"), giantBuf, 0o644); err != nil {
		t.Fatalf("write giant.md: %v", err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cks_sec.db")
	eng, err := cks.Open(ctx, cks.Config{
		DBPath:          dbPath,
		Mode:            cks.ModeHybrid,
		EmbedderBackend: "hash",
		EmbedDim:        64,
	})
	if err != nil {
		t.Fatalf("cks.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res, err := eng.Build(ctx, cks.BuildOptions{
		SrcRoot:  srcDir,
		DocsRoot: docsDir,
	})
	if err != nil {
		t.Fatalf("eng.Build: %v", err)
	}
	if res.DocsIndexed != 1 {
		t.Fatalf("DocsIndexed = %d, want 1 (only safe.md)", res.DocsIndexed)
	}
	if !strings.Contains(logBuf.String(), "giant.md") {
		t.Fatalf("expected warning logged for giant.md, got %q", logBuf.String())
	}

	hits, err := eng.SearchSemantic(ctx, "secret_token_do_not_leak_cks", vector.SearchOptions{TopK: 10})
	if err != nil {
		t.Fatalf("SearchSemantic: %v", err)
	}
	for _, h := range hits {
		if strings.Contains(h.Chunk.BodyText, "secret_token_do_not_leak_cks") || strings.Contains(h.Chunk.SourcePath, "leak.md") || strings.Contains(h.Chunk.SourcePath, "giant.md") {
			t.Fatalf("forbidden doc leaked into SearchSemantic: %+v", h.Chunk)
		}
	}
}
