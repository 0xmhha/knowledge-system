//go:build unix

package toolenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeFakeShell(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-shell.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake shell: %v", err)
	}
	return path
}

func waitForPIDGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d still alive after %v", pid, timeout)
}

func TestExecLoginShell_CapsOutput(t *testing.T) {
	shell := writeFakeShell(t, `
dd if=/dev/zero bs=1024 count=1536 2>/dev/null | tr '\000' 'a'
dd if=/dev/zero bs=1024 count=512 2>/dev/null | tr '\000' 'e' >&2
exit 0
`)
	t.Setenv("SHELL", shell)

	out, err := execLoginShell(context.Background(), "ignored")
	if err != nil {
		t.Fatalf("execLoginShell: %v", err)
	}
	if len(out) != maxLoginShellOutputBytes {
		t.Fatalf("len(out) = %d, want %d", len(out), maxLoginShellOutputBytes)
	}
}

func TestExecLoginShell_TimeoutAndProcessGroupKill(t *testing.T) {
	t.Run("timeout kills shell and grandchild holding stdout", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		tmpPID := pidFile + ".tmp"
		shell := writeFakeShell(t, `
sleep 30 &
printf '%s\n' "$!" > `+tmpPID+` && mv `+tmpPID+` `+pidFile+`
wait
`)
		t.Setenv("SHELL", shell)

		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := execLoginShell(ctx, "ignored")
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected timeout error from hanging login shell")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("execLoginShell took %v to abort", elapsed)
		}

		raw, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			t.Fatalf("read pid file: %v", readErr)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if convErr != nil || pid <= 0 {
			t.Fatalf("invalid child pid %q: %v", raw, convErr)
		}
		waitForPIDGone(t, pid, 2*time.Second)
	})

	t.Run("normal exit kills escaped background process group", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "bg.pid")
		shell := writeFakeShell(t, `
sleep 30 >/dev/null 2>&1 &
printf '%s\n' "$!" > `+pidFile+`
printf 'ok\n'
exit 0
`)
		t.Setenv("SHELL", shell)

		out, err := execLoginShell(context.Background(), "ignored")
		if err != nil {
			t.Fatalf("execLoginShell: %v", err)
		}
		if out != "ok\n" {
			t.Fatalf("out = %q, want ok\\n", out)
		}
		raw, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			t.Fatalf("read pid file: %v", readErr)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if convErr != nil || pid <= 0 {
			t.Fatalf("invalid child pid %q: %v", raw, convErr)
		}
		waitForPIDGone(t, pid, 2*time.Second)
	})
}

func TestExecLoginShell_ScrubsSensitiveEnvVars(t *testing.T) {
	home := t.TempDir()
	shell := writeFakeShell(t, `
printf 'AWS=%s\nOPENAI=%s\nBASH_ENV=%s\nHOME=%s\nUSER=%s\nPATH=%s\nTERM=%s\nSHELL=%s\n' \
  "${AWS_SECRET_ACCESS_KEY:-}" "${OPENAI_API_KEY:-}" "${BASH_ENV:-}" \
  "${HOME:-}" "${USER:-}" "${PATH:-}" "${TERM:-}" "${SHELL:-}"
`)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret-aws")
	t.Setenv("OPENAI_API_KEY", "sk-secret-openai")
	t.Setenv("BASH_ENV", "/tmp/evil-bash-env")
	t.Setenv("HOME", home)
	t.Setenv("USER", "alice")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("SHELL", shell)

	out, err := execLoginShell(context.Background(), "ignored")
	if err != nil {
		t.Fatalf("execLoginShell: %v", err)
	}
	for _, leaked := range []string{"super-secret-aws", "sk-secret-openai", "/tmp/evil-bash-env"} {
		if strings.Contains(out, leaked) {
			t.Errorf("sensitive env leaked into login shell: %q in %q", leaked, out)
		}
	}
	for _, want := range []string{
		"AWS=\n",
		"OPENAI=\n",
		"BASH_ENV=\n",
		"HOME=" + home + "\n",
		"USER=alice\n",
		"PATH=/usr/bin:/bin\n",
		"TERM=xterm-256color\n",
		"SHELL=" + shell + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing expected line %q in output:\n%s", want, out)
		}
	}
}
