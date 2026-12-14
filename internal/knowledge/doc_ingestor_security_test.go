package knowledge

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
)

func TestIngestMarkdownKnowledge_SkipsSymlinksAndOversizedDocsWithWarning(t *testing.T) {
	outside := t.TempDir()
	secretDoc := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(secretDoc, []byte("# Secret ADR\n\nsecret_token_do_not_leak\n"), 0o644); err != nil {
		t.Fatalf("write secret.md: %v", err)
	}
	outsideSub := filepath.Join(outside, "nested")
	if err := os.MkdirAll(outsideSub, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideSub, "nested.md"), []byte("# Nested\n\nsecret_token_do_not_leak\n"), 0o644); err != nil {
		t.Fatalf("write nested.md: %v", err)
	}

	root := t.TempDir()
	safeDoc := filepath.Join(root, "docs", "ADR-001.md")
	if err := os.MkdirAll(filepath.Dir(safeDoc), 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(safeDoc, []byte("# ADR-001: Safe Doc\n\nNormal documented architecture decision.\n"), 0o644); err != nil {
		t.Fatalf("write ADR-001.md: %v", err)
	}

	// Write a > 16 MiB markdown document exceeding DefaultMaxSourceFileBytes.
	giantLine := []byte("Repeated markdown body line for size test.\n")
	giantBuf := bytes.Repeat(giantLine, int((safefs.DefaultMaxSourceFileBytes+64)/int64(len(giantLine)))+1)
	if err := os.WriteFile(filepath.Join(root, "docs", "giant.md"), giantBuf, 0o644); err != nil {
		t.Fatalf("write giant.md: %v", err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink(secretDoc, filepath.Join(root, "docs", "leak.md")); err != nil {
			t.Fatalf("symlink leak.md: %v", err)
		}
		if err := os.Symlink(safeDoc, filepath.Join(root, "docs", "internal_alias.md")); err != nil {
			t.Fatalf("symlink internal_alias.md: %v", err)
		}
		if err := os.Symlink(outsideSub, filepath.Join(root, "docs", "escape_dir")); err != nil {
			t.Fatalf("symlink escape_dir: %v", err)
		}
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	chunks, _, _ := IngestMarkdownKnowledge(root, nil)
	if len(chunks) != 1 || chunks[0].SourcePath != "docs/ADR-001.md" {
		t.Fatalf("expected only docs/ADR-001.md chunk, got %+v", chunks)
	}
	for _, ch := range chunks {
		if strings.Contains(ch.BodyText, "secret_token_do_not_leak") || strings.Contains(ch.Title, "Secret") {
			t.Fatalf("secret leaked into VectorChunk: %+v", ch)
		}
	}
	if !strings.Contains(logBuf.String(), "giant.md") {
		t.Fatalf("expected warning logged for oversized giant.md, got %q", logBuf.String())
	}

	// Also verify configurable limit helper skips docs above a tight limit.
	logBuf.Reset()
	smallDocs := scanMarkdownDocsWithLimit(root, 16)
	if len(smallDocs) != 0 {
		t.Fatalf("expected 0 docs under 16-byte limit, got %+v", smallDocs)
	}
	if !strings.Contains(logBuf.String(), "ADR-001.md") {
		t.Fatalf("expected warning logged for ADR-001.md under tight limit, got %q", logBuf.String())
	}
}
