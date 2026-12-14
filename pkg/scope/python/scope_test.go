package python

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestExtractor_DetectExclusionsAndLayers(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "pyproject.toml"), `[project]
name = "acme-py"
dependencies = [
  "fastapi>=0.110.0",
  "requests==2.31.0",
]
`)
	writeFile(t, filepath.Join(root, "app/__init__.py"), "")
	writeFile(t, filepath.Join(root, "app/main.py"), "from app.services.auth import TokenManager\n")
	writeFile(t, filepath.Join(root, "app/services/auth.py"), "class TokenManager:\n    pass\n")
	writeFile(t, filepath.Join(root, "app/proto/msg_pb2.py"), "# generated\n")
	writeFile(t, filepath.Join(root, "tests/test_auth.py"), "def test_verify():\n    assert True\n")
	writeFile(t, filepath.Join(root, "app/auth_test.py"), "def test_inline():\n    assert True\n")
	writeFile(t, filepath.Join(root, ".venv/lib/python3.11/site-packages/pkg/mod.py"), "x = 1\n")
	writeFile(t, filepath.Join(root, "app/__pycache__/auth.cpython-311.py"), "x = 1\n")

	ext := NewExtractor()
	if ext.BuildSystem() != "python" {
		t.Fatalf("BuildSystem() = %q, want python", ext.BuildSystem())
	}
	if !ext.Detect(root) {
		t.Fatalf("Detect(%q) = false, want true", root)
	}
	if ext.Detect(t.TempDir()) {
		t.Fatalf("Detect(empty) = true, want false")
	}

	scope, err := ext.Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	byPath := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, f := range scope.Files {
		byPath[f.Path] = f
	}

	if sf, ok := byPath["app/services/auth.py"]; !ok || sf.Layer != model.LayerProduction || sf.Package != "app.services.auth" {
		t.Fatalf("unexpected auth.py ScopedFile: %+v (ok=%v)", sf, ok)
	}
	if sf, ok := byPath["app/proto/msg_pb2.py"]; !ok || sf.Layer != model.LayerGenerated {
		t.Fatalf("unexpected msg_pb2.py ScopedFile: %+v (ok=%v)", sf, ok)
	}
	for _, tp := range []string{"tests/test_auth.py", "app/auth_test.py"} {
		if sf, ok := byPath[tp]; !ok || sf.Layer != model.LayerTest {
			t.Fatalf("%s layer = %+v (ok=%v), want LayerTest", tp, sf, ok)
		}
	}
	for _, excl := range []string{
		".venv/lib/python3.11/site-packages/pkg/mod.py",
		"app/__pycache__/auth.cpython-311.py",
	} {
		if _, ok := byPath[excl]; ok {
			t.Fatalf("excluded file %q unexpectedly in scope", excl)
		}
	}

	if len(scope.OutsideModules) != 2 {
		t.Fatalf("OutsideModules = %+v, want 2 entries", scope.OutsideModules)
	}
	if len(scope.EntryPoints) != 1 || scope.EntryPoints[0] != "app/main.py" {
		t.Fatalf("EntryPoints = %v, want [app/main.py]", scope.EntryPoints)
	}
}

func TestExtractor_WithCustomRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script shim")
	}
	root := t.TempDir()
	binDir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "py-env.log")
	writeFile(t, filepath.Join(root, "main.py"), "def main():\n    return 1\n")
	if err := os.WriteFile(filepath.Join(binDir, "python3"), []byte("#!/bin/sh\nenv >> '"+envLog+"'\necho 'Python 3.12.0-custom'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOM_PY_MARKER", "active")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	customRunner := &execguard.Runner{
		AllowedEnvKeys: append(execguard.DefaultAllowedEnvKeys(), "CUSTOM_PY_MARKER"),
	}
	scope, err := NewExtractor().WithRunner(customRunner).Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract with custom runner: %v", err)
	}
	if scope.ToolchainHash != sha256Hex([]byte("Python 3.12.0-custom")) {
		t.Fatalf("ToolchainHash = %q, want hash of custom version", scope.ToolchainHash)
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "CUSTOM_PY_MARKER=active") {
		t.Fatalf("expected custom runner to forward CUSTOM_PY_MARKER, got:\n%s", string(envBytes))
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
