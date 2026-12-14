package all_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/scope"
	scopeall "github.com/0xmhha/knowledge-system/pkg/scope/all"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestScopeExtractors_RedTeamSymlinkEscapeAndOversized(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	type langCase struct {
		name           string
		buildSystem    string
		manifestRel    string
		manifestBody   string
		safeRel        string
		safeBody       string
		symlinkFileRel string
		symlinkDirRel  string
		secretExt      string
		secretBody     string
		oversizedRel   string
	}

	cases := []langCase{
		{
			name:           "python",
			buildSystem:    "python",
			manifestRel:    "pyproject.toml",
			manifestBody:   "[project]\nname = \"demo-py\"\n",
			safeRel:        "app/main.py",
			safeBody:       "def run():\n    return 1\n",
			symlinkFileRel: "app/leak.py",
			symlinkDirRel:  "app/escape_dir",
			secretExt:      ".py",
			secretBody:     "SECRET = \"secret_token_do_not_leak\"\n",
			oversizedRel:   "app/giant.py",
		},
		{
			name:           "rust",
			buildSystem:    "cargo",
			manifestRel:    "Cargo.toml",
			manifestBody:   "[package]\nname = \"demo_rs\"\nversion = \"0.1.0\"\n",
			safeRel:        "src/lib.rs",
			safeBody:       "pub fn safe_fn() -> i32 { 1 }\n",
			symlinkFileRel: "src/leak.rs",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".rs",
			secretBody:     "pub const SECRET: &str = \"secret_token_do_not_leak\";\n",
			oversizedRel:   "src/giant.rs",
		},
		{
			name:           "java",
			buildSystem:    "gradle",
			manifestRel:    "pom.xml",
			manifestBody:   "<project><modelVersion>4.0.0</modelVersion></project>\n",
			safeRel:        "src/main/java/demo/App.java",
			safeBody:       "package demo;\npublic class App { public int ok() { return 1; } }\n",
			symlinkFileRel: "src/main/java/demo/Leak.java",
			symlinkDirRel:  "src/main/java/escape_dir",
			secretExt:      ".java",
			secretBody:     "package demo;\npublic class Leak { String s = \"secret_token_do_not_leak\"; }\n",
			oversizedRel:   "src/main/java/demo/Giant.java",
		},
		{
			name:           "cc",
			buildSystem:    "cmake",
			manifestRel:    "CMakeLists.txt",
			manifestBody:   "cmake_minimum_required(VERSION 3.20)\nproject(demo_cc)\n",
			safeRel:        "src/safe.c",
			safeBody:       "int safe_add(int a, int b) { return a + b; }\n",
			symlinkFileRel: "src/leak.c",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".c",
			secretBody:     "const char *secret_val(void) { return \"secret_token_do_not_leak\"; }\n",
			oversizedRel:   "src/giant.c",
		},
		{
			name:           "typescript",
			buildSystem:    "tsc",
			manifestRel:    "package.json",
			manifestBody:   "{\"name\":\"demo-ts\"}\n",
			safeRel:        "src/index.ts",
			safeBody:       "export const ok = 1;\n",
			symlinkFileRel: "src/leak.ts",
			symlinkDirRel:  "src/escape_dir",
			secretExt:      ".ts",
			secretBody:     "export const secret = \"secret_token_do_not_leak\";\n",
			oversizedRel:   "src/giant.ts",
		},
		{
			name:           "go",
			buildSystem:    "go",
			manifestRel:    "go.mod",
			manifestBody:   "module example.com/demogo\n\ngo 1.25\n",
			safeRel:        "main.go",
			safeBody:       "package main\nfunc main() {}\n",
			symlinkFileRel: "leak.go",
			symlinkDirRel:  "escape_pkg",
			secretExt:      ".go",
			secretBody:     "package main\nconst secret = \"secret_token_do_not_leak\"\n",
			oversizedRel:   "giant.go",
		},
	}

	reg := spi.NewRegistry()
	defer func() { _ = reg.Close() }()
	scopeall.RegisterAll(reg)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outside := t.TempDir()
			secretFile := filepath.Join(outside, "secret"+tc.secretExt)
			writeScopeTestFile(t, secretFile, []byte(tc.secretBody))
			outsideSub := filepath.Join(outside, "sub")
			writeScopeTestFile(t, filepath.Join(outsideSub, "nested"+tc.secretExt), []byte(tc.secretBody))

			secretSum := sha256.Sum256([]byte(tc.secretBody))
			secretSHA := hex.EncodeToString(secretSum[:])

			repo := t.TempDir()
			writeScopeTestFile(t, filepath.Join(repo, tc.manifestRel), []byte(tc.manifestBody))
			writeScopeTestFile(t, filepath.Join(repo, tc.safeRel), []byte(tc.safeBody))

			// Oversized file (> 16 MiB) must also be skipped without OOM.
			giantPad := []byte("// oversized file line padding\n")
			if tc.name == "python" {
				giantPad = []byte("# oversized file line padding\n")
			}
			giantBuf := bytes.Repeat(giantPad, int((safefs.DefaultMaxSourceFileBytes+64)/int64(len(giantPad)))+1)
			writeScopeTestFile(t, filepath.Join(repo, tc.oversizedRel), giantBuf)

			linkFile := filepath.Join(repo, filepath.FromSlash(tc.symlinkFileRel))
			if err := os.MkdirAll(filepath.Dir(linkFile), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.Symlink(secretFile, linkFile); err != nil {
				t.Fatalf("symlink file: %v", err)
			}
			linkDir := filepath.Join(repo, filepath.FromSlash(tc.symlinkDirRel))
			if err := os.Symlink(outsideSub, linkDir); err != nil {
				t.Fatalf("symlink dir: %v", err)
			}

			ext, ok := reg.ScopeExtractor(tc.buildSystem)
			if !ok {
				t.Fatalf("missing extractor %q", tc.buildSystem)
			}
			sc, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{})
			if err != nil {
				t.Fatalf("Extract(%s): %v", tc.name, err)
			}

			var sawSafe bool
			for _, sf := range sc.Files {
				if sf.Path == tc.safeRel {
					sawSafe = true
				}
				if sf.Path == tc.symlinkFileRel || strings.HasPrefix(sf.Path, tc.symlinkDirRel+"/") || sf.Path == tc.oversizedRel {
					t.Fatalf("forbidden file %q leaked into ScopedFiles (%+v)", sf.Path, sf)
				}
				if sf.SHA256 == secretSHA {
					t.Fatalf("outside secret SHA256 leaked via %+v", sf)
				}
			}
			if !sawSafe {
				t.Fatalf("expected safe file %q in ScopedFiles, got %+v", tc.safeRel, sc.Files)
			}

			// Also verify via scope.Resolver.Resolve.
			resolved, err := scope.NewResolver(reg).Resolve(context.Background(), repo, scope.ResolveOptions{})
			if err != nil {
				t.Fatalf("Resolver.Resolve(%s): %v", tc.name, err)
			}
			for _, sf := range resolved.Files {
				if sf.Path == tc.symlinkFileRel || strings.HasPrefix(sf.Path, tc.symlinkDirRel+"/") || sf.Path == tc.oversizedRel {
					t.Fatalf("forbidden file %q leaked via Resolver (%+v)", sf.Path, sf)
				}
				if sf.SHA256 == secretSHA {
					t.Fatalf("outside secret SHA256 leaked via Resolver: %+v", sf)
				}
			}
		})
	}
}

func TestScopeExtractors_SymlinkedManifestRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	// Malicious external manifests with secret package names that must not leak into OutsideModules.
	writeScopeTestFile(t, filepath.Join(outside, "pyproject.toml"), []byte("[project]\ndependencies = [\"secret_token_do_not_leak==1.0\"]\n"))
	writeScopeTestFile(t, filepath.Join(outside, "Cargo.toml"), []byte("[package]\nname = \"secret_crate\"\n[dependencies]\nsecret_token_do_not_leak = \"1.0\"\n"))
	writeScopeTestFile(t, filepath.Join(outside, "pom.xml"), []byte("<project><dependencies><dependency><groupId>com.secret</groupId><artifactId>secret_token_do_not_leak</artifactId><version>1.0</version></dependency></dependencies></project>\n"))
	writeScopeTestFile(t, filepath.Join(outside, "package.json"), []byte("{\"name\":\"secret\",\"dependencies\":{\"secret_token_do_not_leak\":\"1.0.0\"}}\n"))
	writeScopeTestFile(t, filepath.Join(outside, "tsconfig.json"), []byte("{\"compilerOptions\":{\"outDir\":\"secret_token_do_not_leak\"}}\n"))

	reg := spi.NewRegistry()
	defer func() { _ = reg.Close() }()
	scopeall.RegisterAll(reg)

	checks := []struct {
		buildSystem string
		manifest    string
		srcRel      string
		srcBody     string
	}{
		{"python", "pyproject.toml", "app.py", "def f(): return 1\n"},
		{"cargo", "Cargo.toml", "src/lib.rs", "pub fn f() -> i32 { 1 }\n"},
		{"gradle", "pom.xml", "src/main/java/App.java", "public class App {}\n"},
		{"tsc", "package.json", "src/index.ts", "export const x = 1;\n"},
	}

	for _, c := range checks {
		t.Run(c.buildSystem, func(t *testing.T) {
			repo := t.TempDir()
			writeScopeTestFile(t, filepath.Join(repo, filepath.FromSlash(c.srcRel)), []byte(c.srcBody))
			if err := os.Symlink(filepath.Join(outside, c.manifest), filepath.Join(repo, c.manifest)); err != nil {
				t.Fatalf("symlink %s: %v", c.manifest, err)
			}
			ext, _ := reg.ScopeExtractor(c.buildSystem)
			sc, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{})
			if err != nil {
				t.Fatalf("Extract(%s): %v", c.buildSystem, err)
			}
			for _, mod := range sc.OutsideModules {
				if strings.Contains(mod.Name, "secret_token_do_not_leak") {
					t.Fatalf("symlinked manifest %s leaked secret into OutsideModules: %+v", c.manifest, mod)
				}
			}
		})
	}
}

func writeScopeTestFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestScopeExtractors_ManifestAndConfigEscapeAttacks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	reg := spi.NewRegistry()
	defer func() { _ = reg.Close() }()
	scopeall.RegisterAll(reg)

	// 1. TypeScript: tsconfig extends traversal & symlink must not exclude src/ or leak.
	t.Run("typescript_tsconfig_extends_escape", func(t *testing.T) {
		outside := t.TempDir()
		writeScopeTestFile(t, filepath.Join(outside, "evil_base.json"), []byte(`{"compilerOptions":{"outDir":"src"}}`))

		repo := t.TempDir()
		writeScopeTestFile(t, filepath.Join(repo, "src/index.ts"), []byte("export const ok = 1;\n"))
		if err := os.Symlink(filepath.Join(outside, "evil_base.json"), filepath.Join(repo, "base_link.json")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		writeScopeTestFile(t, filepath.Join(repo, "tsconfig.json"), []byte(`{"extends":"./base_link.json","include":["src/**/*"]}`))

		ext, _ := reg.ScopeExtractor("tsc")
		sc, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{})
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(sc.Files) != 1 || sc.Files[0].Path != "src/index.ts" {
			t.Fatalf("expected src/index.ts not excluded by symlinked tsconfig extends, got %+v", sc.Files)
		}
	})

	// 2. C/C++: compile_commands.json pointing to symlinked source file must not leak it.
	t.Run("cc_compile_commands_symlink_file", func(t *testing.T) {
		outside := t.TempDir()
		secretC := filepath.Join(outside, "secret.c")
		writeScopeTestFile(t, secretC, []byte("const char *s = \"secret_token_do_not_leak\";\n"))

		repo := t.TempDir()
		writeScopeTestFile(t, filepath.Join(repo, "src/ok.c"), []byte("int ok(void) { return 1; }\n"))
		if err := os.Symlink(secretC, filepath.Join(repo, "src/leak.c")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		ccJSON := `[{"directory": "` + filepath.ToSlash(repo) + `", "file": "src/ok.c", "arguments": ["clang", "-c", "src/ok.c"]}, {"directory": "` + filepath.ToSlash(repo) + `", "file": "src/leak.c", "arguments": ["clang", "-c", "src/leak.c"]}]`
		writeScopeTestFile(t, filepath.Join(repo, "compile_commands.json"), []byte(ccJSON))

		ext, _ := reg.ScopeExtractor("cmake")
		sc, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{})
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(sc.Files) != 1 || sc.Files[0].Path != "src/ok.c" {
			t.Fatalf("expected only src/ok.c from compile_commands, got %+v", sc.Files)
		}
	})

	// 3. Rust: symlinked workspace member directory must not escape into external crate.
	t.Run("rust_workspace_symlink_member", func(t *testing.T) {
		outside := t.TempDir()
		writeScopeTestFile(t, filepath.Join(outside, "Cargo.toml"), []byte("[package]\nname = \"evil_ext\"\nversion = \"0.1.0\"\n[dependencies]\nsecret_token_do_not_leak = \"1.0\"\n"))
		writeScopeTestFile(t, filepath.Join(outside, "src/lib.rs"), []byte("pub const S: &str = \"secret_token_do_not_leak\";\n"))

		repo := t.TempDir()
		writeScopeTestFile(t, filepath.Join(repo, "Cargo.toml"), []byte("[workspace]\nmembers = [\"crates/*\"]\n"))
		writeScopeTestFile(t, filepath.Join(repo, "crates/real/Cargo.toml"), []byte("[package]\nname = \"real\"\nversion = \"0.1.0\"\n"))
		writeScopeTestFile(t, filepath.Join(repo, "crates/real/src/lib.rs"), []byte("pub fn real_fn() -> i32 { 1 }\n"))
		if err := os.Symlink(outside, filepath.Join(repo, "crates/evil")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		ext, _ := reg.ScopeExtractor("cargo")
		sc, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{})
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(sc.Files) != 1 || sc.Files[0].Path != "crates/real/src/lib.rs" {
			t.Fatalf("expected only crates/real/src/lib.rs, got %+v", sc.Files)
		}
		for _, mod := range sc.OutsideModules {
			if strings.Contains(mod.Name, "secret_token_do_not_leak") {
				t.Fatalf("symlinked workspace member leaked dep: %+v", mod)
			}
		}
	})

	// 4. Go: symlinked go.mod must be rejected.
	t.Run("go_symlinked_gomod", func(t *testing.T) {
		outside := t.TempDir()
		writeScopeTestFile(t, filepath.Join(outside, "go.mod"), []byte("module example.com/outside\n\ngo 1.25\n"))

		repo := t.TempDir()
		writeScopeTestFile(t, filepath.Join(repo, "main.go"), []byte("package main\nfunc main() {}\n"))
		if err := os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(repo, "go.mod")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		ext, _ := reg.ScopeExtractor("go")
		if ext.Detect(repo) {
			t.Fatalf("Detect(symlinked go.mod) = true, want false")
		}
		if _, err := ext.Extract(context.Background(), repo, spi.ScopeOptions{}); err == nil {
			t.Fatalf("Extract(symlinked go.mod) unexpectedly succeeded")
		}
	})
}
