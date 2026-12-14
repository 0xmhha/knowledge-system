package golang

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func fixtureGoRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	return p
}

func TestExtractor_DetectAndExtractBuildTags(t *testing.T) {
	ext := NewExtractor()
	if ext.BuildSystem() != "go" {
		t.Fatalf("BuildSystem() = %q, want go", ext.BuildSystem())
	}

	root := fixtureGoRoot(t)
	if !ext.Detect(root) {
		t.Fatalf("Detect(%q) = false, want true", root)
	}
	if ext.Detect(t.TempDir()) {
		t.Fatalf("Detect(empty temp dir) = true, want false")
	}

	ctx := context.Background()

	// 1. CGO enabled (default cgo build).
	cgoScope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("Extract(cgo=1): %v", err)
	}
	if cgoScope.BuildSystem != "go" || cgoScope.ConfigID == "" || cgoScope.ToolchainHash == "" || cgoScope.ScopeDigest == "" {
		t.Fatalf("incomplete scope metadata: %+v", cgoScope)
	}
	if len(cgoScope.EntryPoints) != 1 || cgoScope.EntryPoints[0] != "example.com/cks-golden/cmd/app" {
		t.Fatalf("EntryPoints = %v, want [example.com/cks-golden/cmd/app]", cgoScope.EntryPoints)
	}

	byPathCGO := make(map[string]spi.ScopedFile, len(cgoScope.Files))
	for _, f := range cgoScope.Files {
		byPathCGO[f.Path] = f
	}
	if _, ok := byPathCGO["pkg/disambig/sig/verify_cgo.go"]; !ok {
		t.Fatalf("expected pkg/disambig/sig/verify_cgo.go in CGO_ENABLED=1 scope")
	}
	if _, ok := byPathCGO["pkg/disambig/sig/verify_nocgo.go"]; ok {
		t.Fatalf("unexpected pkg/disambig/sig/verify_nocgo.go in CGO_ENABLED=1 scope")
	}

	// Verify layer classifications.
	if got := byPathCGO["pkg/disambig/core/gen_genesis.go"].Layer; got != model.LayerGenerated {
		t.Fatalf("gen_genesis.go layer = %q, want generated", got)
	}
	if got := byPathCGO["pkg/secrat/zz_generated_mock.go"].Layer; got != model.LayerGenerated {
		t.Fatalf("zz_generated_mock.go layer = %q, want generated", got)
	}
	if got := byPathCGO["pkg/dispatch/dispatch_test.go"].Layer; got != model.LayerTest {
		t.Fatalf("dispatch_test.go layer = %q, want test", got)
	}
	if got := byPathCGO["pkg/dispatch/engine.go"].Layer; got != model.LayerProduction {
		t.Fatalf("engine.go layer = %q, want production", got)
	}

	// 2. CGO_ENABLED=0 (!cgo excludes verify_cgo.go and includes verify_nocgo.go).
	nocgoScope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "0"},
	})
	if err != nil {
		t.Fatalf("Extract(cgo=0): %v", err)
	}
	byPathNoCGO := make(map[string]spi.ScopedFile, len(nocgoScope.Files))
	for _, f := range nocgoScope.Files {
		byPathNoCGO[f.Path] = f
	}
	if _, ok := byPathNoCGO["pkg/disambig/sig/verify_cgo.go"]; ok {
		t.Fatalf("unexpected pkg/disambig/sig/verify_cgo.go in CGO_ENABLED=0 scope")
	}
	if _, ok := byPathNoCGO["pkg/disambig/sig/verify_nocgo.go"]; !ok {
		t.Fatalf("expected pkg/disambig/sig/verify_nocgo.go in CGO_ENABLED=0 scope")
	}
	if nocgoScope.ScopeDigest == cgoScope.ScopeDigest {
		t.Fatalf("ScopeDigest did not change between CGO_ENABLED=1 and CGO_ENABLED=0")
	}
	if nocgoScope.ConfigID == cgoScope.ConfigID {
		t.Fatalf("ConfigID did not differ between CGO_ENABLED=1 and CGO_ENABLED=0: %q", cgoScope.ConfigID)
	}
}

func TestExtractor_BuildTagsSkipTestsAndExecguardIsolation(t *testing.T) {
	// Verify GOFLAGS from parent environment is neutralized by execguard.GoIsolatedEnv.
	t.Setenv("GOFLAGS", "-invalid-flag-should-be-stripped")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/scopetest\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main_test.go"), []byte("package main\nimport \"testing\"\nfunc TestX(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatalf("write main_test.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tagged.go"), []byte("//go:build customtag\n\npackage main\nfunc tagged() {}\n"), 0o644); err != nil {
		t.Fatalf("write tagged.go: %v", err)
	}

	ext := NewExtractor()
	scope, err := ext.Extract(context.Background(), dir, spi.ScopeOptions{
		BuildTags: []string{"customtag"},
		SkipTests: true,
	})
	if err != nil {
		t.Fatalf("Extract with customtag and SkipTests: %v", err)
	}

	files := make(map[string]bool, len(scope.Files))
	for _, f := range scope.Files {
		files[f.Path] = true
	}
	if !files["main.go"] || !files["tagged.go"] {
		t.Fatalf("expected main.go and tagged.go in scope, got %v", files)
	}
	if files["main_test.go"] {
		t.Fatalf("expected main_test.go to be excluded when SkipTests=true")
	}
}

func TestExtractor_DefaultGOPROXYOffIsolation(t *testing.T) {
	defaultEnv := buildSubprocessEnv(nil)
	if defaultEnv["GOPROXY"] != "off" {
		t.Fatalf("buildSubprocessEnv(nil)[GOPROXY] = %q, want off", defaultEnv["GOPROXY"])
	}
	overrideEnv := buildSubprocessEnv(map[string]string{"GOPROXY": "https://proxy.example.invalid"})
	if overrideEnv["GOPROXY"] != "https://proxy.example.invalid" {
		t.Fatalf("buildSubprocessEnv(override)[GOPROXY] = %q, want override", overrideEnv["GOPROXY"])
	}

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Even if parent environment sets GOPROXY to a proxy server, Extract must
	// default GOPROXY=off so untrusted repos cannot trigger network fetches.
	t.Setenv("GOPROXY", srv.URL)
	t.Setenv("GOSUMDB", "off")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/goproxyiso\n\ngo 1.25\n\nrequire example.com/unfetched v1.0.0\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport _ \"example.com/unfetched\"\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	ext := NewExtractor()
	if _, err := ext.Extract(context.Background(), dir, spi.ScopeOptions{}); err != nil {
		t.Fatalf("Extract(default GOPROXY=off): %v", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP hits to GOPROXY under default isolation, got %d", got)
	}

	// Verify the go subprocess itself observes GOPROXY=off by default despite parent env,
	// and observes the caller's override when opts.Env explicitly specifies GOPROXY.
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("lookpath go: %v", err)
	}
	readGoProxy := func(env map[string]string) string {
		out, stderrText, runErr := runCmd(context.Background(), goBin, dir, buildSubprocessEnv(env), "env", "-json", "GOPROXY")
		if runErr != nil {
			t.Fatalf("go env GOPROXY (%s): %v", stderrText, runErr)
		}
		var parsed struct {
			GOPROXY string `json:"GOPROXY"`
		}
		if uErr := json.Unmarshal(out, &parsed); uErr != nil {
			t.Fatalf("unmarshal go env: %v", uErr)
		}
		return parsed.GOPROXY
	}
	if got := readGoProxy(nil); got != "off" {
		t.Fatalf("subprocess go env GOPROXY = %q, want off when parent GOPROXY=%q", got, srv.URL)
	}
	if got := readGoProxy(map[string]string{"GOPROXY": srv.URL}); got != srv.URL {
		t.Fatalf("subprocess go env GOPROXY = %q, want explicit override %q", got, srv.URL)
	}

	// Verify buildSubprocessEnv blocks secret leaks, GOFLAGS/GOWORK overrides,
	// and enforces Git isolation while keeping allowlisted overrides like CGO_ENABLED=1.
	sanitized := buildSubprocessEnv(map[string]string{
		"CGO_ENABLED":           "1",
		"AWS_SECRET_ACCESS_KEY": "secret-override",
		"GOFLAGS":               "-toolexec=/tmp/evil",
		"GOWORK":                "/tmp/evil.work",
		"GIT_CONFIG_COUNT":      "0",
	})
	if _, leaked := sanitized["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Fatalf("AWS_SECRET_ACCESS_KEY leaked into buildSubprocessEnv")
	}
	if sanitized["CGO_ENABLED"] != "1" {
		t.Fatalf("CGO_ENABLED = %q, want 1", sanitized["CGO_ENABLED"])
	}
	if sanitized["GOFLAGS"] != "" || sanitized["GOWORK"] != "off" {
		t.Fatalf("Go isolation overridden: GOFLAGS=%q GOWORK=%q", sanitized["GOFLAGS"], sanitized["GOWORK"])
	}
	if sanitized["GOTOOLCHAIN"] != "local" || sanitized["GOENV"] != "off" {
		t.Fatalf("Go toolchain/env isolation overridden: GOTOOLCHAIN=%q GOENV=%q", sanitized["GOTOOLCHAIN"], sanitized["GOENV"])
	}
	for key, want := range execguard.GitIsolatedEnv() {
		if got, ok := sanitized[key]; !ok || got != want {
			t.Fatalf("Git isolation overridden: %s = %q (set=%v), want %q", key, got, ok, want)
		}
	}
}

func TestExtractor_NonexistentToolchainNoDownloadAndCustomRunner(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("GOPROXY", srv.URL)
	t.Setenv("GOTOOLCHAIN", "auto")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/localtc\n\ngo 1.24\n\ntoolchain go1.99.99\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	customRunner := &execguard.Runner{
		DefaultTimeout: execguard.DefaultTimeout,
		MaxOutputBytes: 1 << 20,
		AllowedEnvKeys: execguard.DefaultGoEnvAllowlist(),
	}
	scope, err := NewExtractor().WithRunner(customRunner).Extract(context.Background(), dir, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract with nonexistent toolchain and custom runner: %v", err)
	}
	if len(scope.Files) != 1 || scope.Files[0].Path != "main.go" {
		t.Fatalf("unexpected scope files: %+v", scope.Files)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP hits to fake GOPROXY despite toolchain go1.99.99, got %d", got)
	}
}
