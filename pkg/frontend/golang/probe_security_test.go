package golang

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// TestLoadGoPackages_RefusesRepositoryGo: go/packages starts "go" through
// os/exec against this process's PATH, so a go binary the repository ships
// on a PATH entry ahead of the real one would run. loadGoPackages refuses
// that, and loads normally when the real go comes first.
func TestLoadGoPackages_RefusesRepositoryGo(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not available")
	}
	sep := string(os.PathListSeparator)
	tests := []struct {
		name    string
		path    func(f *execguardtest.Tools) string
		wantErr error
	}{
		{name: "planted go ahead of the real one",
			path:    func(f *execguardtest.Tools) string { return f.HostilePath(filepath.Dir(realGo)) },
			wantErr: execguard.ErrToolInRepository},
		{name: "real go ahead of the planted one",
			path: func(f *execguardtest.Tools) string { return filepath.Dir(realGo) + sep + f.HostilePath() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			f.Plant("go")
			for name, content := range map[string]string{
				"go.mod":  "module example.com/demo\n\ngo 1.21\n",
				"main.go": "package main\n\nfunc main() {}\n",
			} {
				if err := os.WriteFile(filepath.Join(f.Repo, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", tc.path(f))
			if tc.wantErr != nil {
				f.RequireReachable("go", "version")
			}

			pkgs, err := loadGoPackages(context.Background(), spi.BuildScope{Root: f.Repo}, []string{"./..."}, false)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("loadGoPackages error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil || len(pkgs) != 1 {
				t.Fatalf("loadGoPackages = %d packages, %v; want 1", len(pkgs), err)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted go ran: %v", fired)
			}
		})
	}
}

func TestSanitizeEnvPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX absolute paths")
	}
	root := t.TempDir()
	sep := string(os.PathListSeparator)
	env := []string{"GOFLAGS=", "PATH=." + sep + root + sep + "/usr/bin", "HOME=/h"}
	got := sanitizeEnvPath(env, execguard.NewRepoGuard(root))
	want := []string{"GOFLAGS=", "PATH=/usr/bin", "HOME=/h"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sanitizeEnvPath = %q, want %q", got, want)
	}
}

func TestLoadGoPackages_BlocksNonexistentToolchainDownload(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary not available")
	}
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("GOPROXY", srv.URL)
	t.Setenv("GOTOOLCHAIN", "auto")

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/fegotc\n\ngo 1.24\n\ntoolchain go1.99.99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pkgs, err := loadGoPackages(context.Background(), spi.BuildScope{Root: root}, []string{"./..."}, false)
	if err != nil || len(pkgs) != 1 {
		t.Fatalf("loadGoPackages = %d pkgs, %v; want 1", len(pkgs), err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP hits to fake GOPROXY despite toolchain go1.99.99, got %d", got)
	}
}

func TestEnrichSemantic_UntrustedGoRefusalAndOptionalASTFallback(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not available")
	}

	f := execguardtest.NewTools(t)
	f.Plant("go")
	for name, content := range map[string]string{
		"go.mod":  "module example.com/demo\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc Greet() string { return \"hi\" }\n\nfunc main() { _ = Greet() }\n",
	} {
		if err := os.WriteFile(filepath.Join(f.Repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.HostilePath(filepath.Dir(realGo)))
	f.RequireReachable("go", "version")

	scope := spi.BuildScope{
		Root: f.Repo,
		Files: []spi.ScopedFile{
			{
				Path:     "main.go",
				AbsPath:  filepath.Join(f.Repo, "main.go"),
				Package:  "example.com/demo",
				Language: "go",
			},
		},
	}

	t.Run("default_strict_refusal", func(t *testing.T) {
		for _, fe := range []*Frontend{NewFrontend(), NewFrontend(WithSkipOnUntrustedGo(false))} {
			_, err := fe.EnrichSemantic(context.Background(), scope, nil)
			if !errors.Is(err, execguard.ErrToolInRepository) || !errors.Is(err, ErrToolInRepository) {
				t.Fatalf("EnrichSemantic error = %v, want wrapping execguard.ErrToolInRepository and golang.ErrToolInRepository", err)
			}
			if !strings.Contains(err.Error(), ErrCodeToolInRepository) {
				t.Fatalf("EnrichSemantic error = %q, want structured code %q", err.Error(), ErrCodeToolInRepository)
			}
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("planted go ran during default refusal: %v", fired)
		}
	})

	t.Run("opt_in_skip_falls_back_to_ast_with_warning", func(t *testing.T) {
		var logBuf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		fe := NewFrontend(WithSkipOnUntrustedGo(true))
		unit, err := fe.EnrichSemantic(context.Background(), scope, nil)
		if err != nil {
			t.Fatalf("EnrichSemantic(WithSkipOnUntrustedGo(true)) error = %v, want AST fallback", err)
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("planted go ran during AST fallback: %v", fired)
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "WARN") || !strings.Contains(logged, ErrCodeToolInRepository) {
			t.Fatalf("expected structured slog.Warn(%q), got %q", ErrCodeToolInRepository, logged)
		}
		var foundGreet bool
		for _, sym := range unit.Symbols {
			if sym.SimpleName == "Greet" {
				foundGreet = true
				if sym.Provenance != spi.TierASTStructural {
					t.Fatalf("Greet provenance = %v, want TierASTStructural", sym.Provenance)
				}
			}
		}
		if !foundGreet {
			t.Fatalf("AST fallback missing expected symbol Greet; got %+v", unit.Symbols)
		}
	})
}
