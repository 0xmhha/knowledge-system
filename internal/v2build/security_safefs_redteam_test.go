package v2build_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func TestV2Build_RedTeamSymlinksDoNotLeakIntoDB(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	type langCase struct {
		name           string
		manifestRel    string
		manifestBody   string
		safeRel        string
		safeBody       string
		symlinkFileRel string
		symlinkDirRel  string
		secretExt      string
		secretBody     string
	}

	cases := []langCase{
		{
			name:           "python",
			manifestRel:    "pyproject.toml",
			manifestBody:   "[project]\nname = \"redteam-py\"\n",
			safeRel:        "app/service.py",
			safeBody:       "def process_safe(x):\n    return x + 1\n",
			symlinkFileRel: "app/leak.py",
			symlinkDirRel:  "app/escape_dir",
			secretExt:      ".py",
			secretBody:     "API_KEY = \"secret_token_do_not_leak\"\ndef leaked_fn():\n    return API_KEY\n",
		},
		{
			name:           "rust",
			manifestRel:    "Cargo.toml",
			manifestBody:   "[package]\nname = \"redteam_rs\"\nversion = \"0.1.0\"\n",
			safeRel:        "src/lib.rs",
			safeBody:       "pub fn safe_rust_fn() -> i32 { 42 }\n",
			symlinkFileRel: "src/leak.rs",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".rs",
			secretBody:     "pub const SECRET: &str = \"secret_token_do_not_leak\";\npub fn leaked_rust() {}\n",
		},
		{
			name:           "java",
			manifestRel:    "pom.xml",
			manifestBody:   "<project><modelVersion>4.0.0</modelVersion></project>\n",
			safeRel:        "src/main/java/com/acme/SafeService.java",
			safeBody:       "package com.acme;\npublic class SafeService { public int ok() { return 1; } }\n",
			symlinkFileRel: "src/main/java/com/acme/LeakService.java",
			symlinkDirRel:  "src/main/java/escape_dir",
			secretExt:      ".java",
			secretBody:     "package com.acme;\npublic class LeakService { String k = \"secret_token_do_not_leak\"; }\n",
		},
		{
			name:           "cc",
			manifestRel:    "CMakeLists.txt",
			manifestBody:   "cmake_minimum_required(VERSION 3.20)\nproject(redteam_cc)\n",
			safeRel:        "src/safe.c",
			safeBody:       "int safe_c_add(int a, int b) { return a + b; }\n",
			symlinkFileRel: "src/leak.c",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".c",
			secretBody:     "const char *leaked_c(void) { return \"secret_token_do_not_leak\"; }\n",
		},
		{
			name:           "typescript",
			manifestRel:    "package.json",
			manifestBody:   "{\"name\":\"redteam-ts\"}\n",
			safeRel:        "src/safe.ts",
			safeBody:       "export function safeTsFn(): number { return 1; }\n",
			symlinkFileRel: "src/leak.ts",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".ts",
			secretBody:     "export const secret = \"secret_token_do_not_leak\";\n",
		},
		{
			name:           "go",
			manifestRel:    "go.mod",
			manifestBody:   "module example.com/redteamgo\n\ngo 1.25\n",
			safeRel:        "main.go",
			safeBody:       "package main\n\nfunc SafeGoFn() int { return 1 }\nfunc main() { _ = SafeGoFn() }\n",
			symlinkFileRel: "leak.go",
			symlinkDirRel:  "escape_pkg",
			secretExt:      ".go",
			secretBody:     "package main\n\nconst secretGo = \"secret_token_do_not_leak\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outside := t.TempDir()
			secretSrc := filepath.Join(outside, "secret"+tc.secretExt)
			writeTestFile(t, outside, "secret"+tc.secretExt, tc.secretBody)
			writeTestFile(t, outside, "sub/nested"+tc.secretExt, tc.secretBody)
			secretDoc := filepath.Join(outside, "secret.md")
			writeTestFile(t, outside, "secret.md", "# Secret Note\n\nsecret_token_do_not_leak\n")

			repo := t.TempDir()
			writeTestFile(t, repo, tc.manifestRel, tc.manifestBody)
			writeTestFile(t, repo, tc.safeRel, tc.safeBody)
			writeTestFile(t, repo, "docs/README.md", "# Safe Readme\n\nSafe documentation.\n")

			linkFile := filepath.Join(repo, filepath.FromSlash(tc.symlinkFileRel))
			if err := os.MkdirAll(filepath.Dir(linkFile), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.Symlink(secretSrc, linkFile); err != nil {
				t.Fatalf("symlink file: %v", err)
			}
			if err := os.Symlink(filepath.Join(outside, "sub"), filepath.Join(repo, filepath.FromSlash(tc.symlinkDirRel))); err != nil {
				t.Fatalf("symlink dir: %v", err)
			}
			if err := os.Symlink(secretDoc, filepath.Join(repo, "docs", "leak.md")); err != nil {
				t.Fatalf("symlink doc: %v", err)
			}

			dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
			res, err := v2build.Run(context.Background(), v2build.Options{
				SrcRoot:  repo,
				DBPath:   dbPath,
				Mode:     v2build.ModeHybrid,
				Embedder: "hash",
				EmbedDim: 64,
			})
			if err != nil {
				t.Fatalf("v2build.Run(%s): %v", tc.name, err)
			}
			if res.BuildReport.FilesTotal == 0 {
				t.Fatalf("expected safe files indexed for %s", tc.name)
			}

			assertNoSecretInDB(t, dbPath, tc.safeRel, tc.symlinkFileRel, tc.symlinkDirRel)
		})
	}
}

func TestV2Build_RedTeamOversizedFilesAndWalkFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretGo := filepath.Join(outside, "secret.go")
	writeTestFile(t, outside, "secret.go", "package main\nconst secret = \"secret_token_do_not_leak\"\n")

	repo := t.TempDir()
	writeTestFile(t, repo, "go.mod", "module example.com/oversized\n\ngo 1.25\n")
	writeTestFile(t, repo, "main.go", "package main\nfunc SafeMain() {}\nfunc main() { SafeMain() }\n")
	writeTestFile(t, repo, "docs/ok.md", "# Safe Doc\n\nSafe markdown content.\n")

	// Oversized Go file and Markdown doc (> 16 MiB).
	giantCode := bytes.Repeat([]byte("// oversized source padding line\n"), int((safefs.DefaultMaxSourceFileBytes+64)/33)+1)
	if err := os.WriteFile(filepath.Join(repo, "giant.go"), giantCode, 0o644); err != nil {
		t.Fatalf("write giant.go: %v", err)
	}
	giantDoc := bytes.Repeat([]byte("oversized markdown doc line\n"), int((safefs.DefaultMaxSourceFileBytes+64)/28)+1)
	if err := os.WriteFile(filepath.Join(repo, "docs", "giant.md"), giantDoc, 0o644); err != nil {
		t.Fatalf("write giant.md: %v", err)
	}
	if err := os.Symlink(secretGo, filepath.Join(repo, "leak.go")); err != nil {
		t.Fatalf("symlink leak.go: %v", err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// 1. Standard resolver build.
	db1 := filepath.Join(t.TempDir(), "std.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:  repo,
		DBPath:   db1,
		Mode:     v2build.ModeHybrid,
		Embedder: "hash",
		EmbedDim: 64,
	}); err != nil {
		t.Fatalf("v2build.Run(std): %v", err)
	}
	assertNoSecretInDB(t, db1, "main.go", "giant.go", "leak.go")
	if !strings.Contains(logBuf.String(), "giant.go") || !strings.Contains(logBuf.String(), "giant.md") {
		t.Fatalf("expected warnings for giant.go and giant.md, got:\n%s", logBuf.String())
	}

	// 2. WalkBuildScope fallback build.
	logBuf.Reset()
	db2 := filepath.Join(t.TempDir(), "walk.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:         repo,
		DBPath:          db2,
		Mode:            v2build.ModeHybrid,
		UseWalkFallback: true,
		Embedder:        "hash",
		EmbedDim:        64,
	}); err != nil {
		t.Fatalf("v2build.Run(UseWalkFallback): %v", err)
	}
	assertNoSecretInDB(t, db2, "main.go", "giant.go", "leak.go")
	if !strings.Contains(logBuf.String(), "giant.go") || !strings.Contains(logBuf.String(), "giant.md") {
		t.Fatalf("expected warnings in walk fallback for giant.go and giant.md, got:\n%s", logBuf.String())
	}

	// 3. Explicit Scope override with symlinked ScopedFile must also be sanitized.
	logBuf.Reset()
	db3 := filepath.Join(t.TempDir(), "override.db")
	craftedScope := spi.BuildScope{
		Root:        repo,
		BuildSystem: "go",
		ConfigID:    "default",
		Files: []spi.ScopedFile{
			{Path: "main.go", AbsPath: filepath.Join(repo, "main.go"), Language: "go", Layer: model.LayerProduction},
			{Path: "leak.go", AbsPath: filepath.Join(repo, "leak.go"), Language: "go", Layer: model.LayerProduction},
			{Path: "giant.go", AbsPath: filepath.Join(repo, "giant.go"), Language: "go", Layer: model.LayerProduction},
		},
	}
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot: repo,
		DBPath:  db3,
		Mode:    v2build.ModeGraph,
		Scope:   &craftedScope,
	}); err != nil {
		t.Fatalf("v2build.Run(Scope override): %v", err)
	}
	assertNoSecretInDB(t, db3, "main.go", "giant.go", "leak.go")
	if !strings.Contains(logBuf.String(), "leak.go") || !strings.Contains(logBuf.String(), "giant.go") {
		t.Fatalf("expected warnings for leak.go and giant.go in Scope override, got:\n%s", logBuf.String())
	}
}

func assertNoSecretInDB(t *testing.T, dbPath, safeRel string, forbiddenPrefixes ...string) {
	t.Helper()
	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dbPath, err)
	}
	defer func() { _ = st.Close() }()

	gen, err := st.ActiveViewGen()
	if err != nil || gen <= 0 {
		t.Fatalf("ActiveViewGen() = (%d, %v)", gen, err)
	}

	blobs, err := st.ListFileBlobs(gen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	var sawSafe bool
	for _, fb := range blobs {
		if fb.FilePath == safeRel {
			sawSafe = true
		}
		for _, pref := range forbiddenPrefixes {
			if fb.FilePath == pref || strings.HasPrefix(fb.FilePath, pref+"/") {
				t.Fatalf("forbidden path %q leaked into file_blobs", fb.FilePath)
			}
		}
		if strings.Contains(string(fb.Content), "secret_token_do_not_leak") {
			t.Fatalf("outside secret leaked into file_blobs (%s)", fb.FilePath)
		}
		if int64(fb.ByteLen) > safefs.DefaultMaxSourceFileBytes {
			t.Fatalf("oversized blob %q stored in file_blobs (%d bytes)", fb.FilePath, fb.ByteLen)
		}
	}
	if !sawSafe {
		t.Fatalf("expected safe file %q in file_blobs, got %d blobs", safeRel, len(blobs))
	}

	rows, err := st.DB().Query(`SELECT chunk_id, source_path, title, body_text FROM vector_chunks`)
	if err != nil {
		t.Fatalf("query vector_chunks: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, srcPath, title, body string
		if err := rows.Scan(&id, &srcPath, &title, &body); err != nil {
			t.Fatalf("scan vector_chunk: %v", err)
		}
		if strings.Contains(body, "secret_token_do_not_leak") || strings.Contains(title, "Secret Note") || strings.Contains(srcPath, "leak.md") || strings.Contains(srcPath, "giant.md") {
			t.Fatalf("forbidden content leaked into vector_chunks: id=%s srcPath=%s title=%s", id, srcPath, title)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate vector_chunks: %v", err)
	}
}
