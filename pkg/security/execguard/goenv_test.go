package execguard_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func parseEnvSlice(t *testing.T, env []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		out[k] = v
	}
	return out
}

func TestDefaultGoEnvAllowlist_ReturnsFreshCopy(t *testing.T) {
	a := execguard.DefaultGoEnvAllowlist()
	if len(a) == 0 {
		t.Fatal("DefaultGoEnvAllowlist returned empty slice")
	}
	a[0] = "MUTATED_KEY"
	b := execguard.DefaultGoEnvAllowlist()
	if b[0] == "MUTATED_KEY" {
		t.Fatal("DefaultGoEnvAllowlist shared mutable backing array")
	}
}

func TestBuildGoEnv_DefaultsAndSecretStripping(t *testing.T) {
	repo := t.TempDir()
	base := []string{
		"PATH=" + strings.Join([]string{".", repo, filepath.Join(repo, "bin"), "/usr/bin", "/bin"}, string(os.PathListSeparator)),
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"GITHUB_TOKEN=ghp_secret",
		"OPENAI_API_KEY=sk-secret",
		"LD_PRELOAD=/tmp/evil.so",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib",
		"GOPROXY=https://evil-proxy.example",
		"GOTOOLCHAIN=auto",
		"GOENV=/tmp/evil-goenv",
		"GOFLAGS=-toolexec=/tmp/evil",
		"GOWORK=/tmp/evil.work",
		"GIT_CONFIG_COUNT=0",
		"GOPATH=/custom/gopath",
		"CGO_ENABLED=0",
	}

	env := execguard.BuildGoEnv(execguard.GoEnvOptions{
		RepoDir: repo,
		BaseEnv: base,
		Extra: map[string]string{
			"GOOS":                  "linux",
			"GOARCH":                "amd64",
			"AWS_SECRET_ACCESS_KEY": "extra-secret",
			"GOPROXY":               "https://extra-proxy.example",
			"GOTOOLCHAIN":           "go1.99.99",
			"GOENV":                 "/tmp/extra-goenv",
			"GOFLAGS":               "-mod=readonly",
			"GOWORK":                "/tmp/extra.work",
			"GIT_SSH_COMMAND":       "evil-ssh",
		},
	})
	kv := parseEnvSlice(t, env)

	for _, secret := range []string{"AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN", "OPENAI_API_KEY", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES"} {
		if _, leaked := kv[secret]; leaked {
			t.Fatalf("secret/hook env %s leaked: %q", secret, kv[secret])
		}
	}

	wantExact := map[string]string{
		"GOPROXY":     "off",
		"GOTOOLCHAIN": "local",
		"GOENV":       "off",
		"GOFLAGS":     "",
		"GOWORK":      "off",
		"GOPATH":      "/custom/gopath",
		"CGO_ENABLED": "0",
		"GOOS":        "linux",
		"GOARCH":      "amd64",
	}
	for k, want := range wantExact {
		if got, ok := kv[k]; !ok || got != want {
			t.Errorf("%s = %q (set=%v), want %q", k, got, ok, want)
		}
	}

	for k, want := range execguard.GitIsolatedEnv() {
		if got, ok := kv[k]; !ok || got != want {
			t.Errorf("git isolation %s = %q (set=%v), want %q", k, got, ok, want)
		}
	}

	if runtime.GOOS != "windows" {
		wantPath := strings.Join([]string{"/usr/bin", "/bin"}, string(os.PathListSeparator))
		if kv["PATH"] != wantPath {
			t.Errorf("PATH = %q, want %q", kv["PATH"], wantPath)
		}
	}
}

func TestBuildGoEnv_OptIns(t *testing.T) {
	base := []string{
		"GOPROXY=https://base-proxy.example",
		"GOTOOLCHAIN=go1.25.0",
	}

	env := execguard.BuildGoEnv(execguard.GoEnvOptions{
		BaseEnv:                base,
		AllowNetworkProxy:      true,
		AllowToolchainDownload: true,
		Extra: map[string]string{
			"GOPROXY": "file:///local/cache",
		},
	})
	kv := parseEnvSlice(t, env)
	if kv["GOPROXY"] != "file:///local/cache" {
		t.Errorf("GOPROXY = %q, want file:///local/cache", kv["GOPROXY"])
	}
	if kv["GOTOOLCHAIN"] != "go1.25.0" {
		t.Errorf("GOTOOLCHAIN = %q, want go1.25.0", kv["GOTOOLCHAIN"])
	}
}

func TestBuildGoEnv_BlocksNonexistentToolchainDownload(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not available")
	}

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Host has permissive network proxy & toolchain download enabled, which
	// BuildGoEnv must neutralize by default.
	t.Setenv("GOPROXY", srv.URL)
	t.Setenv("GOTOOLCHAIN", "auto")

	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/tcfixture\n\ngo 1.24\n\ntoolchain go1.99.99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &execguard.Runner{
		DefaultTimeout: execguard.DefaultTimeout,
		MaxOutputBytes: execguard.DefaultMaxOutputBytes,
		AllowedEnvKeys: execguard.DefaultGoEnvAllowlist(),
	}
	res, runErr := r.Run(context.Background(), goBin, []string{"list", "-json", "-e", "-buildvcs=false", "./..."}, execguard.Options{
		Dir:      repo,
		RepoRoot: repo,
		ExtraEnv: execguard.BuildGoEnvMap(execguard.GoEnvOptions{RepoDir: repo}),
	})
	if runErr != nil {
		t.Fatalf("go list with GOTOOLCHAIN=local failed: %v (stderr: %s)", runErr, string(res.Stderr))
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP hits to fake GOPROXY despite toolchain go1.99.99 and host GOTOOLCHAIN=auto, got %d", got)
	}
}
