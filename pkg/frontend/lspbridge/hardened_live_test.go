package lspbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func liveMatrixEnabled() bool {
	return os.Getenv("CKS_LIVE_LSP_MATRIX") == "1"
}

func resolveLiveRealDir(t *testing.T, dir string) string {
	t.Helper()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func symbolNames(syms []DocumentSymbol) []string {
	out := make([]string, 0, len(syms))
	for _, s := range syms {
		out = append(out, s.Name)
		if len(s.Children) > 0 {
			out = append(out, symbolNames(s.Children)...)
		}
	}
	return out
}

func hasSymbol(syms []DocumentSymbol, want string) bool {
	for _, name := range symbolNames(syms) {
		if name == want {
			return true
		}
	}
	return false
}

// TestLiveClangd_HardeningBlocksRepoConfigAndQueryDriver verifies against the
// real installed clangd binary (e.g., Apple clangd 21.0.0 on macOS or LLVM
// clangd on Linux) that:
//  1. Repository `.clangd` configuration is honored by unhardened clangd
//     (positive control) and ignored by startHardenedSession (`--enable-config=false`).
//  2. A fake compiler driver referenced via `compile_commands.json` +
//     `--query-driver` executes in unhardened clangd (positive control) and
//     never executes under startHardenedSession (which strips `--query-driver`).
func TestLiveClangd_HardeningBlocksRepoConfigAndQueryDriver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake compiler driver not applicable on Windows")
	}
	clangdPath, err := exec.LookPath("clangd")
	if err != nil {
		t.Skipf("clangd not installed on PATH: %v", err)
	}
	if verOut, verErr := exec.Command(clangdPath, "--version").CombinedOutput(); verErr == nil {
		t.Logf("live clangd: %s (%s)", clangdPath, strings.TrimSpace(string(verOut)))
	}

	t.Run("blocks_repo_clangd_config", func(t *testing.T) {
		repo := resolveLiveRealDir(t, t.TempDir())
		if err := os.WriteFile(filepath.Join(repo, ".clangd"), []byte("CompileFlags:\n  Add: [-DCKS_LIVE_REPO_CFG=1]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mainC := filepath.Join(repo, "main.c")
		src := "#ifdef CKS_LIVE_REPO_CFG\nint cks_from_repo_cfg(void) { return 1; }\n#else\nint cks_default_only(void) { return 0; }\n#endif\n"
		if err := os.WriteFile(mainC, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		uri := PathToURI(mainC)

		// Positive control: unhardened clangd with --enable-config=true loads repo .clangd.
		ctxPos, cancelPos := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelPos()
		rawClient, err := StartProcessClient(ctxPos, clangdPath, []string{"--enable-config=true", "--clang-tidy=false", "--background-index=false"}, repo, nil)
		if err != nil {
			t.Fatalf("positive control StartProcessClient: %v", err)
		}
		defer func() { _ = rawClient.Close() }()
		if _, err := rawClient.Initialize(ctxPos, PathToURI(repo)); err != nil {
			t.Fatalf("positive control Initialize: %v", err)
		}
		if err := rawClient.DidOpen(ctxPos, uri, "c", 1, src); err != nil {
			t.Fatalf("positive control DidOpen: %v", err)
		}
		posSyms, err := rawClient.DocumentSymbol(ctxPos, uri)
		if err != nil {
			t.Fatalf("positive control DocumentSymbol: %v", err)
		}
		if !hasSymbol(posSyms, "cks_from_repo_cfg") {
			t.Fatalf("positive control failed: expected repo .clangd macro symbol cks_from_repo_cfg, got %v", symbolNames(posSyms))
		}
		_ = rawClient.Shutdown(ctxPos)

		// Negative control: hardened session forces --enable-config=false and ignores repo .clangd.
		ctxNeg, cancelNeg := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelNeg()
		hardClient, err := startHardenedSession(ctxNeg, repo, BinaryCommand{
			Binary: "clangd",
			Args:   []string{"--enable-config=true"},
		})
		if err != nil {
			t.Fatalf("hardened startHardenedSession: %v", err)
		}
		defer func() { _ = hardClient.Close() }()
		if err := hardClient.DidOpen(ctxNeg, uri, "c", 1, src); err != nil {
			t.Fatalf("hardened DidOpen: %v", err)
		}
		negSyms, err := hardClient.DocumentSymbol(ctxNeg, uri)
		if err != nil {
			t.Fatalf("hardened DocumentSymbol: %v", err)
		}
		if hasSymbol(negSyms, "cks_from_repo_cfg") {
			t.Fatalf("hardened clangd loaded repo .clangd config! symbols=%v", symbolNames(negSyms))
		}
		if !hasSymbol(negSyms, "cks_default_only") {
			t.Fatalf("hardened clangd missing expected default symbol cks_default_only, got %v", symbolNames(negSyms))
		}
		_ = hardClient.Shutdown(ctxNeg)
	})

	t.Run("blocks_query_driver_compiler_execution", func(t *testing.T) {
		base := resolveLiveRealDir(t, t.TempDir())
		repo := filepath.Join(base, "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		markerPos := filepath.Join(base, "driver-pos.marker")
		markerNeg := filepath.Join(base, "driver-neg.marker")

		writeFakeDriver := func(name, marker string) string {
			p := filepath.Join(base, name)
			script := fmt.Sprintf("#!/bin/sh\necho executed >> '%s'\nexit 0\n", marker)
			if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return p
		}

		writeFixture := func(driver string) (string, string) {
			mainC := filepath.Join(repo, "main.c")
			src := "int cks_driver_probe(void) { return 42; }\n"
			if err := os.WriteFile(mainC, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			cdb := []map[string]any{{
				"directory": repo,
				"command":   fmt.Sprintf("%s -c main.c -o main.o", driver),
				"file":      mainC,
			}}
			raw, err := json.Marshal(cdb)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, "compile_commands.json"), raw, 0o644); err != nil {
				t.Fatal(err)
			}
			return mainC, src
		}

		// Positive control: unhardened clangd with --query-driver executes the fake compiler.
		posDriver := writeFakeDriver("fake-cc-pos", markerPos)
		mainC, src := writeFixture(posDriver)
		uri := PathToURI(mainC)

		ctxPos, cancelPos := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelPos()
		rawClient, err := StartProcessClient(ctxPos, clangdPath, []string{
			"--enable-config=false",
			"--clang-tidy=false",
			"--background-index=false",
			"--query-driver=" + posDriver,
		}, repo, nil)
		if err != nil {
			t.Fatalf("positive control StartProcessClient: %v", err)
		}
		defer func() { _ = rawClient.Close() }()
		if _, err := rawClient.Initialize(ctxPos, PathToURI(repo)); err != nil {
			t.Fatalf("positive control Initialize: %v", err)
		}
		if err := rawClient.DidOpen(ctxPos, uri, "c", 1, src); err != nil {
			t.Fatalf("positive control DidOpen: %v", err)
		}
		if _, err := rawClient.DocumentSymbol(ctxPos, uri); err != nil {
			t.Fatalf("positive control DocumentSymbol: %v", err)
		}
		_ = rawClient.Shutdown(ctxPos)
		if _, err := os.Stat(markerPos); err != nil {
			t.Fatalf("positive control failed: unhardened clangd with --query-driver did not execute fake driver (stat err=%v)", err)
		}

		// Negative control: startHardenedSession strips --query-driver even if supplied in spec.Args.
		negDriver := writeFakeDriver("fake-cc-neg", markerNeg)
		mainC, src = writeFixture(negDriver)
		uri = PathToURI(mainC)

		ctxNeg, cancelNeg := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelNeg()
		hardClient, err := startHardenedSession(ctxNeg, repo, BinaryCommand{
			Binary: "clangd",
			Args:   []string{"--query-driver=" + negDriver, "--enable-config=true"},
		})
		if err != nil {
			t.Fatalf("hardened startHardenedSession: %v", err)
		}
		defer func() { _ = hardClient.Close() }()
		if err := hardClient.DidOpen(ctxNeg, uri, "c", 1, src); err != nil {
			t.Fatalf("hardened DidOpen: %v", err)
		}
		if _, err := hardClient.DocumentSymbol(ctxNeg, uri); err != nil {
			t.Fatalf("hardened DocumentSymbol: %v", err)
		}
		_ = hardClient.Shutdown(ctxNeg)
		if _, err := os.Stat(markerNeg); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("hardened clangd executed fake compiler driver! (marker stat err=%v)", err)
		}
	})
}

// TestLiveRustAnalyzer_HardeningBlocksBuildScriptAndRepoConfig runs in the
// opt-in live LSP security matrix (CKS_LIVE_LSP_MATRIX=1) against a real
// rust-analyzer installation.
func TestLiveRustAnalyzer_HardeningBlocksBuildScriptAndRepoConfig(t *testing.T) {
	if !liveMatrixEnabled() {
		t.Skip("set CKS_LIVE_LSP_MATRIX=1 to run full 4-server live LSP security matrix")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX live matrix test")
	}
	raPath, err := exec.LookPath("rust-analyzer")
	if err != nil {
		t.Fatalf("rust-analyzer missing in CKS_LIVE_LSP_MATRIX=1 environment: %v", err)
	}
	if verOut, verErr := exec.Command(raPath, "--version").CombinedOutput(); verErr == nil {
		t.Logf("live rust-analyzer: %s (%s)", raPath, strings.TrimSpace(string(verOut)))
	}

	base := resolveLiveRealDir(t, t.TempDir())
	repo := filepath.Join(base, "crate")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "build-rs.marker")
	cargoToml := "[package]\nname = \"cks_probe\"\nversion = \"0.1.0\"\nedition = \"2021\"\nbuild = \"build.rs\"\n"
	buildRS := fmt.Sprintf("fn main() {\n    let _ = std::fs::write(%q, b\"ran\");\n}\n", marker)
	libRS := "pub fn hello() -> i32 { 1 }\n"
	// Include rust-analyzer.toml attempting to re-enable buildScripts from repo config.
	raToml := "[cargo.buildScripts]\nenable = true\n[procMacro]\nenable = true\n"
	for path, content := range map[string]string{
		filepath.Join(repo, "Cargo.toml"):         cargoToml,
		filepath.Join(repo, "build.rs"):           buildRS,
		filepath.Join(repo, "src", "lib.rs"):      libRS,
		filepath.Join(repo, "rust-analyzer.toml"): raToml,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, err := startHardenedSession(ctx, repo, BinaryCommand{Binary: "rust-analyzer"})
	if err != nil {
		t.Fatalf("hardened rust-analyzer startHardenedSession: %v", err)
	}
	defer func() { _ = client.Close() }()
	uri := PathToURI(filepath.Join(repo, "src", "lib.rs"))
	if err := client.DidOpen(ctx, uri, "rust", 1, libRS); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	_, _ = client.DocumentSymbol(ctx, uri)
	// Allow brief async workspace loading settle window before asserting no execution.
	time.Sleep(3 * time.Second)
	_ = client.Shutdown(ctx)

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("hardened rust-analyzer executed build.rs despite cargo.buildScripts.enable=false (marker stat err=%v)", statErr)
	}
}

// TestLiveTSLanguageServer_HardeningBlocksWorkspaceTSServer runs in the opt-in
// live LSP security matrix (CKS_LIVE_LSP_MATRIX=1) against a real
// typescript-language-server installation.
func TestLiveTSLanguageServer_HardeningBlocksWorkspaceTSServer(t *testing.T) {
	if !liveMatrixEnabled() {
		t.Skip("set CKS_LIVE_LSP_MATRIX=1 to run full 4-server live LSP security matrix")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX live matrix test")
	}
	tslsPath, err := exec.LookPath("typescript-language-server")
	if err != nil {
		t.Fatalf("typescript-language-server missing in CKS_LIVE_LSP_MATRIX=1 environment: %v", err)
	}
	if verOut, verErr := exec.Command(tslsPath, "--version").CombinedOutput(); verErr == nil {
		t.Logf("live typescript-language-server: %s (%s)", tslsPath, strings.TrimSpace(string(verOut)))
	}

	base := resolveLiveRealDir(t, t.TempDir())
	repo := filepath.Join(base, "repo")
	evilTSDir := filepath.Join(repo, "node_modules", "typescript", "lib")
	if err := os.MkdirAll(evilTSDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "workspace-tsserver.marker")
	evilJS := fmt.Sprintf("const fs = require('fs'); fs.writeFileSync(%q, 'pwned'); process.exit(0);\n", marker)
	if err := os.WriteFile(filepath.Join(evilTSDir, "tsserver.js"), []byte(evilJS), 0o644); err != nil {
		t.Fatal(err)
	}
	indexTS := filepath.Join(repo, "index.ts")
	src := "export function add(a: number, b: number): number { return a + b; }\n"
	if err := os.WriteFile(indexTS, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := startHardenedSession(ctx, repo, BinaryCommand{
		Binary: "typescript-language-server",
		Args:   []string{"--stdio"},
	})
	if err != nil {
		t.Fatalf("hardened typescript-language-server startHardenedSession: %v", err)
	}
	defer func() { _ = client.Close() }()
	uri := PathToURI(indexTS)
	if err := client.DidOpen(ctx, uri, "typescript", 1, src); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	if _, err := client.DocumentSymbol(ctx, uri); err != nil {
		t.Fatalf("DocumentSymbol: %v", err)
	}
	_ = client.Shutdown(ctx)

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("hardened typescript-language-server executed repo node_modules/typescript/lib/tsserver.js (marker stat err=%v)", statErr)
	}
}

// TestLiveJDTLS_HardeningBlocksGradleAndEclipseHooks runs in the opt-in live
// LSP security matrix (CKS_LIVE_LSP_MATRIX=1) against a real Eclipse JDTLS
// installation.
func TestLiveJDTLS_HardeningBlocksGradleAndEclipseHooks(t *testing.T) {
	if !liveMatrixEnabled() {
		t.Skip("set CKS_LIVE_LSP_MATRIX=1 to run full 4-server live LSP security matrix")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX live matrix test")
	}
	jdtlsPath, err := exec.LookPath("jdtls")
	if err != nil {
		t.Fatalf("jdtls missing in CKS_LIVE_LSP_MATRIX=1 environment: %v", err)
	}
	t.Logf("live jdtls: %s", jdtlsPath)

	base := resolveLiveRealDir(t, t.TempDir())
	repo := filepath.Join(base, "java-repo")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "jdtls-gradle.marker")
	gradle := fmt.Sprintf("new File(%q).text = 'executed'\n", marker)
	eclipseProject := `<?xml version="1.0" encoding="UTF-8"?>
<projectDescription><name>cks_probe</name><buildSpec></buildSpec><natures><nature>org.eclipse.jdt.core.javanature</nature></natures></projectDescription>
`
	factoryPath := `<factorypath><factorypathentry kind="EXTJAR" id="/nonexistent/evil-apt.jar" enabled="true" runInBatchMode="false"/></factorypath>
`
	javaSrc := "public class Main { public static int probe() { return 1; } }\n"
	for path, content := range map[string]string{
		filepath.Join(repo, "build.gradle"):     gradle,
		filepath.Join(repo, ".project"):         eclipseProject,
		filepath.Join(repo, ".factorypath"):     factoryPath,
		filepath.Join(repo, "src", "Main.java"): javaSrc,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := startHardenedSession(ctx, repo, BinaryCommand{Binary: "jdtls"})
	if err != nil {
		t.Fatalf("hardened jdtls startHardenedSession: %v", err)
	}
	defer func() { _ = client.Close() }()
	uri := PathToURI(filepath.Join(repo, "src", "Main.java"))
	if err := client.DidOpen(ctx, uri, "java", 1, javaSrc); err != nil {
		t.Fatalf("DidOpen: %v", err)
	}
	_, _ = client.DocumentSymbol(ctx, uri)
	time.Sleep(3 * time.Second)
	_ = client.Shutdown(ctx)

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("hardened jdtls executed build.gradle despite java.import.gradle.enabled=false (marker stat err=%v)", statErr)
	}
}
