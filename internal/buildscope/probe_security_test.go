package buildscope

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestExtractGo_IgnoresRepositoryGo plants go in the repository, ahead of
// the real go on PATH with "." first, and checks that ExtractGo and the go
// lookup of CheckBinary never run it, and that the recorded toolchain path
// is the real go's.
func TestExtractGo_IgnoresRepositoryGo(t *testing.T) {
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
			for path, content := range map[string]string{
				"go.mod":  "module example.com/demo\n\ngo 1.21\n",
				"main.go": "package main\n\nfunc main() {}\n",
			} {
				if err := os.WriteFile(filepath.Join(f.Repo, path), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", f.HostilePath(tc.tail...))
			f.RequireReachable("go", "version")

			scope, err := ExtractGo(context.Background(), GoConfig{Root: f.Repo, EntryPoints: []string{"."}})
			_, lookErr := lookGo("", f.Repo)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || !errors.Is(lookErr, tc.wantErr) {
					t.Fatalf("ExtractGo error = %v, lookGo error = %v; want %v", err, lookErr, tc.wantErr)
				}
			} else {
				if err != nil || lookErr != nil {
					t.Fatalf("ExtractGo error = %v, lookGo error = %v", err, lookErr)
				}
				if got := scope.Toolchains[0].Path; got != realGo {
					t.Fatalf("toolchain path = %q, want %q", got, realGo)
				}
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted go ran: %v", fired)
			}
		})
	}
}
