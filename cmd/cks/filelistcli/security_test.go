package filelistcli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

const hostileConfig = `build_context:
  goos: linux
  goarch: amd64
  cgo: false
  tags: []
build_roots:
  - ./cmd/app
include_package_tests: true
include_embed_files: false
extra_packages: []
extra_globs: []
exclude_globs: []
`

// hostileGoRepo builds a committed Go module whose repository-local git
// configuration runs an fsmonitor command and a clean filter on every
// *.go file, with a tracked file whose stat data changed so that git status
// must run the filter.
func hostileGoRepo(t *testing.T) (*execguardtest.Fixture, string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary not available")
	}
	f := execguardtest.New(t)
	f.Write(f.Repo, "go.mod", "module example.com/demo\n\ngo 1.21\n")
	f.Write(f.Repo, "cmd/app/main.go", "package main\n\nfunc main() {}\n")
	f.Write(f.Repo, ".gitattributes", "*.go filter=evil\n")
	f.CommitAll(f.Repo, "init")
	f.AppendConfig(f.Repo, "[core]\n\tfsmonitor = "+f.Trap("fsmonitor")+
		"\n[filter \"evil\"]\n\tclean = "+f.Passthrough("filter-clean")+"\n")
	f.StatDirty(filepath.Join(f.Repo, "cmd", "app", "main.go"))
	cfg := filepath.Join(t.TempDir(), "filelist.yaml")
	if err := os.WriteFile(cfg, []byte(hostileConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	return f, cfg
}

// TestRun_GoListRunsNoRepositoryGitCommand: go's VCS stamping runs git
// status in the repository, which runs its fsmonitor and filter commands.
// The control shows a plain go list does; filelist's go list must not.
func TestRun_GoListRunsNoRepositoryGitCommand(t *testing.T) {
	t.Run("control: plain go list", func(t *testing.T) {
		f, _ := hostileGoRepo(t)
		cmd := exec.Command("go", "list", "-deps", "-json", "./cmd/app")
		cmd.Dir = f.Repo
		cmd.Env = append(os.Environ(), "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go list: %v\n%s", err, out)
		}
		if fired := f.Fired(); len(fired) == 0 {
			t.Fatal("control: plain go list ran no repository git command; the payload is unreachable")
		}
	})
	t.Run("filelist", func(t *testing.T) {
		f, cfg := hostileGoRepo(t)
		out := filepath.Join(t.TempDir(), "files-from.json")
		if err := run(f.Repo, cfg, out, false, false, false); err != nil {
			t.Fatalf("run: %v", err)
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("repository git commands ran: %v", fired)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "cmd/app/main.go") {
			t.Fatalf("output lacks cmd/app/main.go:\n%s", data)
		}
	})
}

// TestRun_IgnoresRepositoryGo plants a go binary in the repository, ahead
// of the real one on PATH with "." first.
func TestRun_IgnoresRepositoryGo(t *testing.T) {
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
			f, cfg := hostileGoRepo(t)
			planted := filepath.Join(f.Repo, "go")
			marker := f.Path(filepath.Join("markers", "planted-go"))
			if err := os.WriteFile(planted, []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := append([]string{".", f.Repo}, tc.tail...)
			path = append(path, gitOnlyDir(t))
			path = append(path, pathWithout(t, "go")...)
			t.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))

			// Control: plain resolution picks the planted go.
			if got, _ := exec.LookPath("go"); got != planted {
				t.Fatalf("control: exec.LookPath(go) = %q, want the planted %q", got, planted)
			}

			err := run(f.Repo, cfg, filepath.Join(t.TempDir(), "files-from.json"), false, false, false)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("run: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error = %v, want %v", err, tc.wantErr)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("repository programs ran: %v", fired)
			}
		})
	}
}

// gitOnlyDir returns a directory that holds only a link to the git found on
// PATH. pathWithout(t, "go") drops every directory that also holds go, such
// as GOROOT/bin that go test puts first on PATH, or /usr/bin on hosts where go
// and git share it; this directory keeps git reachable in that case.
func gitOnlyDir(t *testing.T) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}
	realGit, err = filepath.Abs(realGit)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(dir, "git")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// pathWithout returns the PATH entries that hold no executable named name,
// so a test controls where name is found. Pair it with gitOnlyDir when git
// must stay reachable.
func pathWithout(t *testing.T, name string) []string {
	t.Helper()
	var kept []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			continue
		}
		kept = append(kept, dir)
	}
	return kept
}
