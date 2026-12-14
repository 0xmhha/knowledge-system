package v2build_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
)

func TestV2Build_PrivateDBDirectoryAndFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/permtest\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\n\nfunc MainPerm() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "nested", "private-db")
	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:   srcDir,
		OutDir:    outDir,
		Mode:      v2build.ModeHybrid,
		Embedder:  "hash",
		EmbedDim:  64,
		ForceCold: true,
	})
	if err != nil {
		t.Fatalf("v2build.Run: %v", err)
	}

	dirInfo, err := os.Stat(outDir)
	if err != nil {
		t.Fatalf("Stat(%s): %v", outDir, err)
	}
	if perm := dirInfo.Mode().Perm(); perm&0o077 != 0 || perm != 0o700 {
		t.Errorf("DB directory %s mode = %04o, want 0700", outDir, perm)
	}

	dbInfo, err := os.Stat(res.DBPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", res.DBPath, err)
	}
	if perm := dbInfo.Mode().Perm(); perm&0o077 != 0 || perm != 0o600 {
		t.Errorf("DB file %s mode = %04o, want 0600", res.DBPath, perm)
	}
}
