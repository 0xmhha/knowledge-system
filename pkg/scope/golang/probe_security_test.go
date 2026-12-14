package golang

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// TestExtract_IgnoresRepositoryGo plants go in the repository, ahead of the
// real go on PATH with "." first, and checks that the scope's go env, go
// version and go list never run it.
func TestExtract_IgnoresRepositoryGo(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not available")
	}
	tests := []struct {
		name    string
		tail    []string
		wantErr error
	}{
		{name: "uses the go outside the repository", tail: []string{filepath.Dir(realGo)}},
		{name: "fails when only the planted go exists", wantErr: execguard.ErrToolInRepository},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			f.Plant("go")
			writeProbeFile(t, filepath.Join(f.Repo, "go.mod"), "module example.com/demo\n\ngo 1.21\n")
			writeProbeFile(t, filepath.Join(f.Repo, "main.go"), "package main\n\nfunc main() {}\n")
			t.Setenv("PATH", f.HostilePath(tc.tail...))
			f.RequireReachable("go", "version")

			scope, err := NewExtractor().Extract(context.Background(), f.Repo, spi.ScopeOptions{})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Extract error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil || len(scope.Files) != 1 {
				t.Fatalf("Extract = %d files, %v; want main.go", len(scope.Files), err)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted go ran: %v", fired)
			}
		})
	}
}

func writeProbeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
