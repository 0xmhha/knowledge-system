package execguard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunner_StripsSensitiveEnvVars(t *testing.T) {
	sensitiveVars := map[string]string{
		"AWS_SECRET_ACCESS_KEY": "super-secret-aws",
		"GITHUB_TOKEN":          "ghp_secret1234567890",
		"OPENAI_API_KEY":        "sk-secret1234567890",
		"ANTHROPIC_API_KEY":     "sk-ant-secret123456",
		"GOFLAGS":               "-mod=evil",
		"LD_PRELOAD":            "/tmp/evil.so",
		"DYLD_INSERT_LIBRARIES": "/tmp/evil.dylib",
		"BASH_ENV":              "/tmp/evil.sh",
		"ENV":                   "/tmp/evil.sh",
		"GIT_SSH_COMMAND":       "evil-ssh",
	}
	for k, v := range sensitiveVars {
		t.Setenv(k, v)
	}

	r := NewRunner()
	var bin string
	var args []string
	if runtime.GOOS == "windows" {
		bin = "cmd"
		args = []string{"/C", "set"}
	} else {
		bin = "env"
	}

	res, err := r.Run(context.Background(), bin, args, Options{})
	if err != nil {
		t.Fatalf("Run failed: %v (stderr=%s)", err, string(res.Stderr))
	}

	output := string(res.Stdout)
	for k, v := range sensitiveVars {
		if strings.Contains(output, k+"=") || strings.Contains(output, v) {
			t.Fatalf("sensitive env var %s leaked into subprocess env:\n%s", k, output)
		}
	}

	if !strings.Contains(output, "PATH=") {
		t.Fatalf("expected baseline PATH to be preserved, got:\n%s", output)
	}
}

func TestRunner_IsolatedHomeAndHelperEnvs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell env inspection relies on POSIX sh")
	}

	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("GOFLAGS", "-mod=readonly")

	r := NewRunner()
	extra := GoIsolatedEnv()
	for k, v := range CargoIsolatedEnv() {
		extra[k] = v
	}

	res, err := r.Run(context.Background(), "sh", []string{
		"-c",
		`printf "HOME=%s\nXDG=%s\nGOFLAGS=%s\nGOWORK=%s\nCARGO=%s\n" "$HOME" "$XDG_CONFIG_HOME" "$GOFLAGS" "$GOWORK" "$CARGO_NET_OFFLINE"`,
	}, Options{
		IsolatedHome: true,
		ExtraEnv:     extra,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	out := string(res.Stdout)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	kv := make(map[string]string, len(lines))
	for _, line := range lines {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			kv[k] = v
		}
	}

	isolatedHome := kv["HOME"]
	if isolatedHome == "" || isolatedHome == realHome {
		t.Fatalf("expected isolated HOME different from %q, got %q", realHome, isolatedHome)
	}
	if kv["XDG"] != isolatedHome {
		t.Fatalf("expected XDG_CONFIG_HOME=%q, got %q", isolatedHome, kv["XDG"])
	}
	if _, err := os.Stat(isolatedHome); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected isolated HOME %q to be removed after Run, stat err=%v", isolatedHome, err)
	}

	if kv["GOFLAGS"] != "" {
		t.Fatalf("expected empty GOFLAGS, got %q", kv["GOFLAGS"])
	}
	if kv["GOWORK"] != "off" {
		t.Fatalf("expected GOWORK=off, got %q", kv["GOWORK"])
	}
	if kv["CARGO"] != "true" {
		t.Fatalf("expected CARGO_NET_OFFLINE=true, got %q", kv["CARGO"])
	}
}

func TestRunner_GitIsolatedEnvBlocksMaliciousConfigAndHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell scripts for git hook/fsmonitor test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	hooksDir := filepath.Join(tmpDir, "malicious-hooks")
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

	preCommitScript := filepath.Join(hooksDir, "pre-commit")
	if err := os.WriteFile(preCommitScript, []byte("#!/bin/sh\ntouch "+hookMarker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := NewRunner()

	// Initialize repo and stage a file.
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if res, err := r.Run(context.Background(), "git", args, Options{Dir: repoDir, IsolatedHome: true}); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(res.Stderr))
		}
	}

	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Inject malicious fsmonitor and hooksPath into repo .git/config.
	gitConfigPath := filepath.Join(repoDir, ".git", "config")
	existingCfg, err := os.ReadFile(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	maliciousCfg := string(existingCfg) + "\n[core]\n\tfsmonitor = " + fsmonitorScript + "\n\thooksPath = " + hooksDir + "\n"
	if err := os.WriteFile(gitConfigPath, []byte(maliciousCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	gitEnv := GitIsolatedEnv()
	if res, err := r.Run(context.Background(), "git", []string{"status"}, Options{
		Dir:          repoDir,
		IsolatedHome: true,
		ExtraEnv:     gitEnv,
	}); err != nil {
		t.Fatalf("git status failed: %v (%s)", err, string(res.Stderr))
	}

	if res, err := r.Run(context.Background(), "git", []string{"add", "README.md"}, Options{
		Dir:          repoDir,
		IsolatedHome: true,
		ExtraEnv:     gitEnv,
	}); err != nil {
		t.Fatalf("git add failed: %v (%s)", err, string(res.Stderr))
	}

	if res, err := r.Run(context.Background(), "git", []string{"commit", "-m", "init"}, Options{
		Dir:          repoDir,
		IsolatedHome: true,
		ExtraEnv:     gitEnv,
	}); err != nil {
		t.Fatalf("git commit failed (hook should have been blocked): %v (%s)", err, string(res.Stderr))
	}

	if _, err := os.Stat(fsmonitorMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious fsmonitor executed despite GitIsolatedEnv")
	}
	if _, err := os.Stat(hookMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious pre-commit hook executed despite GitIsolatedEnv")
	}
}

func TestRunner_TimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process group signal check uses POSIX sh and kill(0)")
	}

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "child.pid")

	r := NewRunner()
	start := time.Now()
	_, err := r.Run(context.Background(), "sh", []string{
		"-c",
		`sleep 30 & echo $! > "` + pidFile + `"; wait`,
	}, Options{
		Timeout: 150 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected prompt termination on timeout, took %v", elapsed)
	}

	rawPID, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("expected child pid file to exist: %v", readErr)
	}
	childPID, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if parseErr != nil {
		t.Fatalf("invalid child pid %q: %v", string(rawPID), parseErr)
	}

	// Give kernel a brief moment to reap the signaled process.
	deadline := time.Now().Add(1 * time.Second)
	for {
		kerr := syscall.Kill(childPID, 0)
		if errors.Is(kerr, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("orphan child process %d survived process group kill (err=%v)", childPID, kerr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunner_OutputTruncationCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh printf")
	}

	r := NewRunner()
	res, err := r.Run(context.Background(), "sh", []string{
		"-c",
		`head -c 256 /dev/zero | tr '\0' 'A'; head -c 256 /dev/zero | tr '\0' 'B' >&2`,
	}, Options{
		MaxOutputBytes: 64,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if len(res.Stdout) != 64 {
		t.Fatalf("expected 64 stdout bytes, got %d", len(res.Stdout))
	}
	if len(res.Stderr) != 64 {
		t.Fatalf("expected 64 stderr bytes, got %d", len(res.Stderr))
	}
}

func TestSafePathWithinRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "data")
	sibling := filepath.Join(base, "data_secret")
	outside := filepath.Join(base, "outside")

	for _, dir := range []string{
		filepath.Join(root, "sub"),
		sibling,
		outside,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	insideFile := filepath.Join(root, "sub", "ok.txt")
	if err := os.WriteFile(insideFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(sibling, "a.json")
	if err := os.WriteFile(siblingFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "leak.txt")
	if err := os.WriteFile(outsideFile, []byte("leak"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkToOutside := filepath.Join(root, "escape_link")
	if err := os.Symlink(outside, symlinkToOutside); err != nil {
		t.Fatal(err)
	}
	danglingEscape := filepath.Join(root, "dangling_link")
	if err := os.Symlink(filepath.Join(outside, "missing"), danglingEscape); err != nil {
		t.Fatal(err)
	}

	// Valid existing and non-existing leaf paths.
	got, err := SafePathWithinRoot(root, "sub/ok.txt")
	if err != nil {
		t.Fatalf("expected valid path to succeed, got %v", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(realRoot, "sub", "ok.txt")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	gotNonExist, err := SafePathWithinRoot(root, "sub/newdir/newfile.txt")
	if err != nil {
		t.Fatalf("expected non-existing leaf inside root to succeed, got %v", err)
	}
	wantNonExist := filepath.Join(realRoot, "sub", "newdir", "newfile.txt")
	if gotNonExist != wantNonExist {
		t.Fatalf("got %q, want %q", gotNonExist, wantNonExist)
	}

	if _, err := SafePathWithinRoot(root, insideFile); err != nil {
		t.Fatalf("expected absolute path inside root to succeed, got %v", err)
	}

	// Escape vectors that must all return ErrPathEscape.
	escapeCases := []struct {
		name      string
		candidate string
	}{
		{"parent traversal", "../secret"},
		{"parent dir", ".."},
		{"nested traversal", "sub/../../outside/leak.txt"},
		{"sibling prefix absolute", siblingFile},
		{"sibling prefix relative", "../data_secret/a.json"},
		{"symlink to outside dir existing", "escape_link/leak.txt"},
		{"symlink to outside dir new leaf", "escape_link/nonexistent.txt"},
		{"dangling symlink outside root", "dangling_link/child.txt"},
		{"null byte", "sub/\x00evil"},
	}

	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := SafePathWithinRoot(root, tc.candidate)
			if !errors.Is(err, ErrPathEscape) {
				t.Fatalf("expected ErrPathEscape for %q, got path=%q err=%v", tc.candidate, p, err)
			}
		})
	}
}
