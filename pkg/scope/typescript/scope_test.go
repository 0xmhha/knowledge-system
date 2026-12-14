package typescript

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestExtractor_DetectTSConfigExclusionsAndLayers(t *testing.T) {
	root := t.TempDir()

	tsconfig := `{
  // JSONC comment should parse cleanly
  "compilerOptions": {
    "baseUrl": ".",
    "paths": {
      "@api/*": ["src/api/*"],
    },
    "outDir": "dist",
  },
  "include": ["src/**/*", "tests/**/*"],
  "exclude": ["node_modules", "dist"],
}`
	writeTestFile(t, filepath.Join(root, "tsconfig.json"), tsconfig)
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"web","main":"src/index.ts","dependencies":{"lodash":"^4.17.21"}}`)
	writeTestFile(t, filepath.Join(root, "src/index.ts"), `export { fetchUser } from "@api/index";`)
	writeTestFile(t, filepath.Join(root, "src/api/user.ts"), `export async function fetchUser(id: string) { return { id }; }`)
	writeTestFile(t, filepath.Join(root, "src/api/types.d.ts"), `export declare interface User { id: string; }`)
	writeTestFile(t, filepath.Join(root, "src/api/client.gen.ts"), `export const API_VER = 1;`)
	writeTestFile(t, filepath.Join(root, "src/api/openapi.ts"), "// @generated\nexport const GEN = true;\n")
	writeTestFile(t, filepath.Join(root, "src/vendor.min.js"), `var x=1;`)
	writeTestFile(t, filepath.Join(root, "src/app.bundle.js"), `console.log(1);`)
	writeTestFile(t, filepath.Join(root, "src/packed.js"), `var s="`+strings.Repeat("a", 5000)+`";`)
	writeTestFile(t, filepath.Join(root, "tests/user.test.ts"), `import { fetchUser } from "@api/index";`)
	writeTestFile(t, filepath.Join(root, "node_modules/pkg/index.ts"), `export const bad = 1;`)
	writeTestFile(t, filepath.Join(root, "dist/index.js"), `exports.x = 1;`)

	ext := NewExtractor()
	if ext.BuildSystem() != "tsc" {
		t.Fatalf("BuildSystem() = %q, want tsc", ext.BuildSystem())
	}
	if !ext.Detect(root) {
		t.Fatalf("Detect(%q) = false, want true", root)
	}
	if ext.Detect(t.TempDir()) {
		t.Fatalf("Detect(empty) = true, want false")
	}

	cfg, err := ParseTSConfig(root)
	if err != nil {
		t.Fatalf("ParseTSConfig: %v", err)
	}
	if cfg.CompilerOptions.BaseURL != "." || len(cfg.CompilerOptions.Paths["@api/*"]) != 1 {
		t.Fatalf("unexpected parsed tsconfig: %+v", cfg)
	}

	scope, err := ext.Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	byPath := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, f := range scope.Files {
		byPath[f.Path] = f
	}

	// Production files present
	for _, want := range []string{"src/index.ts", "src/api/user.ts"} {
		sf, ok := byPath[want]
		if !ok {
			t.Fatalf("missing production file %q; got %v", want, byPath)
		}
		if sf.Layer != model.LayerProduction {
			t.Fatalf("%s layer = %q, want production", want, sf.Layer)
		}
	}

	// Generated files classified as LayerGenerated
	for _, gen := range []string{"src/api/client.gen.ts", "src/api/openapi.ts"} {
		sf, ok := byPath[gen]
		if !ok {
			t.Fatalf("missing generated file %q", gen)
		}
		if sf.Layer != model.LayerGenerated {
			t.Fatalf("%s layer = %q, want generated", gen, sf.Layer)
		}
	}

	// Test files classified as LayerTest
	if sf, ok := byPath["tests/user.test.ts"]; !ok || sf.Layer != model.LayerTest {
		t.Fatalf("tests/user.test.ts = %+v (ok=%v), want LayerTest", sf, ok)
	}

	// Bloat / minified / .d.ts / node_modules / dist excluded
	for _, excluded := range []string{
		"src/api/types.d.ts",
		"src/vendor.min.js",
		"src/app.bundle.js",
		"src/packed.js",
		"node_modules/pkg/index.ts",
		"dist/index.js",
	} {
		if _, ok := byPath[excluded]; ok {
			t.Fatalf("unexpectedly included excluded file %q", excluded)
		}
	}

	if len(scope.OutsideModules) != 1 || scope.OutsideModules[0].Name != "lodash" {
		t.Fatalf("OutsideModules = %+v, want [lodash]", scope.OutsideModules)
	}
}

func TestExtractor_TagsJSvsTSLanguages(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"mixed-ts-js"}`)
	writeTestFile(t, filepath.Join(root, "src/app.ts"), `export const a: number = 1;`)
	writeTestFile(t, filepath.Join(root, "src/view.tsx"), `export const V = () => null;`)
	writeTestFile(t, filepath.Join(root, "src/mod.mts"), `export const m = 1;`)
	writeTestFile(t, filepath.Join(root, "src/cjs.cts"), `export const c = 1;`)
	writeTestFile(t, filepath.Join(root, "src/legacy.js"), `exports.x = 1;`)
	writeTestFile(t, filepath.Join(root, "src/widget.jsx"), `export function Widget() { return null; }`)
	writeTestFile(t, filepath.Join(root, "src/esm.mjs"), `export function greet() { return "hi"; }`)
	writeTestFile(t, filepath.Join(root, "src/helper.cjs"), `module.exports = { help: () => 1 };`)

	scope, err := NewExtractor().Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	got := make(map[string]string, len(scope.Files))
	for _, f := range scope.Files {
		got[f.Path] = f.Language
	}
	want := map[string]string{
		"src/app.ts":     "ts",
		"src/view.tsx":   "ts",
		"src/mod.mts":    "ts",
		"src/cjs.cts":    "ts",
		"src/legacy.js":  "js",
		"src/widget.jsx": "js",
		"src/esm.mjs":    "js",
		"src/helper.cjs": "js",
	}
	for p, wantLang := range want {
		if got[p] != wantLang {
			t.Errorf("%s Language = %q, want %q (all=%v)", p, got[p], wantLang, got)
		}
	}
}

func TestExtractor_TSCExecguardIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script shim")
	}

	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	realHome := t.TempDir()
	binDir := t.TempDir()
	logDir := t.TempDir()
	envLog := filepath.Join(logDir, "tsc-env.log")
	argsLog := filepath.Join(logDir, "tsc-args.log")
	listOut := filepath.Join(logDir, "tsc-files.txt")

	writeTestFile(t, filepath.Join(root, "tsconfig.json"), `{"include":["src/**/*"]}`)
	writeTestFile(t, filepath.Join(root, "src/index.ts"), `export const ok = true;`)
	writeTestFile(t, listOut, filepath.Join(root, "src/index.ts")+"\n")

	tscScript := "#!/bin/sh\n" +
		"env >> '" + envLog + "'\n" +
		"echo \"$*\" >> '" + argsLog + "'\n" +
		"if [ \"$1\" = \"--version\" ]; then\n" +
		"  echo \"Version 5.6.2\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cat '" + listOut + "'\n"
	tscPath := filepath.Join(binDir, "tsc")
	if err := os.WriteFile(tscPath, []byte(tscScript), 0o755); err != nil {
		t.Fatalf("write fake tsc: %v", err)
	}

	secrets := map[string]string{
		"AWS_SECRET_ACCESS_KEY": "aws-secret-value-should-not-leak",
		"GITHUB_TOKEN":          "ghp-secret-value-should-not-leak",
		"CARGO_REGISTRY_TOKEN":  "cargo-secret-value-should-not-leak",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("NODE_OPTIONS", "--require=/tmp/evil.js")
	t.Setenv("HOME", realHome)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	scope, err := NewExtractor().Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(scope.Files) != 1 || scope.Files[0].Path != "src/index.ts" {
		t.Fatalf("unexpected Files = %+v", scope.Files)
	}
	sum := sha256.Sum256([]byte("Version 5.6.2"))
	wantHash := hex.EncodeToString(sum[:])
	if scope.ToolchainHash != wantHash {
		t.Fatalf("ToolchainHash = %q, want %q", scope.ToolchainHash, wantHash)
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read argsLog: %v", err)
	}
	argsText := string(argsBytes)
	if !strings.Contains(argsText, "--version") || !strings.Contains(argsText, "--noEmit --listFilesOnly") {
		t.Fatalf("expected tsc --version and --noEmit --listFilesOnly calls, got:\n%s", argsText)
	}

	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read envLog: %v", err)
	}
	envText := string(envBytes)
	for k, v := range secrets {
		if strings.Contains(envText, k+"=") || strings.Contains(envText, v) {
			t.Fatalf("parent secret %s leaked to tsc subprocess:\n%s", k, envText)
		}
	}
	if strings.Contains(envText, "/tmp/evil.js") {
		t.Fatalf("NODE_OPTIONS leaked to tsc subprocess:\n%s", envText)
	}
	for _, line := range strings.Split(envText, "\n") {
		if line == "HOME="+realHome {
			t.Fatalf("real HOME leaked despite IsolatedHome=true:\n%s", envText)
		}
	}
}

func TestExtractor_WithCustomRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script shim")
	}
	root := t.TempDir()
	binDir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "tsc-env.log")
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"custom-runner"}`)
	writeTestFile(t, filepath.Join(root, "src/index.ts"), "export const ok = true;\n")
	if err := os.WriteFile(filepath.Join(binDir, "tsc"), []byte("#!/bin/sh\nenv >> '"+envLog+"'\necho 'Version 5.99.0-custom'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOM_TSC_MARKER", "active")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	customRunner := &execguard.Runner{
		AllowedEnvKeys: append(execguard.DefaultAllowedEnvKeys(), "CUSTOM_TSC_MARKER"),
	}
	scope, err := NewExtractor().WithRunner(customRunner).Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract with custom runner: %v", err)
	}
	sum := sha256.Sum256([]byte("Version 5.99.0-custom"))
	if scope.ToolchainHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("ToolchainHash = %q, want hash of custom tsc version", scope.ToolchainHash)
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "CUSTOM_TSC_MARKER=active") {
		t.Fatalf("expected custom runner to forward CUSTOM_TSC_MARKER, got:\n%s", string(envBytes))
	}
}

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
