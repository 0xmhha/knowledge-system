package githistory

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func TestRecoveryCommitIDs_ExecGuardBlocksMaliciousGitConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script for fsmonitor/hooks test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	hooksDir := filepath.Join(tmpDir, "evil-hooks")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fsmonitorMarker := filepath.Join(tmpDir, "fsmonitor_ran")
	hookMarker := filepath.Join(tmpDir, "hook_ran")
	fsmonitorScript := filepath.Join(tmpDir, "fsmonitor.sh")
	if err := os.WriteFile(fsmonitorScript, []byte("#!/bin/sh\ntouch "+fsmonitorMarker+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte("#!/bin/sh\ntouch "+hookMarker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	runner := execguard.NewRunner()
	runGit := func(args ...string) {
		t.Helper()
		res, err := runner.Run(ctx, "git", args, execguard.Options{
			Dir:          repoDir,
			IsolatedHome: true,
			ExtraEnv:     execguard.GitIsolatedEnv(),
		})
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(res.Stderr))
		}
	}

	runGit("init")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-m", "init")

	// Inject malicious fsmonitor and hooksPath into .git/config.
	cfgPath := filepath.Join(repoDir, ".git", "config")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(string(rawCfg)+"\n[core]\n\tfsmonitor = "+fsmonitorScript+"\n\thooksPath = "+hooksDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ids, err := RecoveryCommitIDsContext(ctx, repoDir, 10)
	if err != nil {
		t.Fatalf("RecoveryCommitIDsContext: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("expected 0 unreachable recovery commits, got %v", ids)
	}
	if _, err := os.Stat(fsmonitorMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious core.fsmonitor executed during RecoveryCommitIDsContext")
	}
	if _, err := os.Stat(hookMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious core.hooksPath executed during RecoveryCommitIDsContext")
	}

	// Non-git directory returns nil, nil cleanly.
	nonGit := t.TempDir()
	nonGitIDs, err := RecoveryCommitIDsContext(ctx, nonGit, 10)
	if err != nil || nonGitIDs != nil {
		t.Fatalf("non-git RecoveryCommitIDsContext = (%v, %v), want (nil, nil)", nonGitIDs, err)
	}
}
