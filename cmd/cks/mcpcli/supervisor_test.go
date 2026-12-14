package mcpcli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSupervisorHelperProcess(t *testing.T) {
	if os.Getenv("CKS_SUPERVISOR_HELPER") != "1" {
		return
	}
	for {
		time.Sleep(5 * time.Second)
	}
}

func TestSupervisor_StartStopAndStrictPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process/permission test")
	}
	baseDir := t.TempDir()
	t.Chdir(baseDir)

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	sup := &supervisor{
		RunDir:     "rel-run",
		Binary:     self,
		Env:        []string{"CKS_SUPERVISOR_HELPER=1"},
		StartGrace: 50 * time.Millisecond,
		Args: func(_, _, _ string) []string {
			return []string{"-test.run=^TestSupervisorHelperProcess$"}
		},
	}

	inst, err := sup.Start("alpha", "cks.yaml", "127.0.0.1:18999")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = sup.Stop("alpha")
	})
	if !inst.Running || inst.PID <= 0 {
		t.Fatalf("unexpected started instance: %+v", inst)
	}

	absRunDir := filepath.Join(baseDir, "rel-run")
	dirInfo, err := os.Stat(absRunDir)
	if err != nil {
		t.Fatalf("stat runDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("runDir perm = %04o, want 0700", dirInfo.Mode().Perm())
	}

	for _, path := range []string{sup.pidfile("alpha"), sup.logfile("alpha"), sup.addrfile("alpha")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %04o, want 0600", filepath.Base(path), info.Mode().Perm())
		}
	}

	pidBytes, err := os.ReadFile(sup.pidfile("alpha"))
	if err != nil {
		t.Fatalf("read pidfile: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(pidBytes)), "\n")
	if len(lines) < 2 || lines[0] != strconv.Itoa(inst.PID) {
		t.Fatalf("unexpected pidfile contents: %q", string(pidBytes))
	}

	if err := sup.Stop("alpha"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if processAlive(inst.PID) {
		t.Fatalf("expected managed process %d to be stopped", inst.PID)
	}
}

func TestSupervisor_StopRefusesToKillNonCKSProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ps/signal test")
	}

	sleepCmd := exec.Command("sleep", "30")
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("start sleep helper: %v", err)
	}
	t.Cleanup(func() {
		if sleepCmd.Process != nil {
			_ = sleepCmd.Process.Kill()
			_, _ = sleepCmd.Process.Wait()
		}
	})

	runDir := t.TempDir()
	sup := &supervisor{
		RunDir: runDir,
		Binary: "/usr/local/bin/cks",
	}

	// Case 1: Plain legacy pidfile containing non-cks sleep PID.
	if err := os.WriteFile(sup.pidfile("foreign"), []byte(strconv.Itoa(sleepCmd.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := sup.Stop("foreign")
	if err == nil {
		t.Fatal("expected Stop() to refuse signaling non-cks process")
	}
	if !processAlive(sleepCmd.Process.Pid) {
		t.Fatalf("non-cks sleep process %d was killed!", sleepCmd.Process.Pid)
	}

	// Case 2: Spoofed metadata claiming binary=cks pointing to the sleep PID.
	spoofed := formatPIDRecord(sleepCmd.Process.Pid, "/usr/local/bin/cks", "spoofed")
	if err := os.WriteFile(sup.pidfile("spoofed"), []byte(spoofed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sup.Stop("spoofed"); err == nil {
		t.Fatal("expected Stop() to refuse signaling spoofed non-cks process")
	}
	if !processAlive(sleepCmd.Process.Pid) {
		t.Fatalf("non-cks sleep process %d was killed on spoofed pidfile!", sleepCmd.Process.Pid)
	}
}

func TestMatchesExpectedBinary(t *testing.T) {
	cases := []struct {
		name    string
		cmdline string
		recBin  string
		supBin  string
		want    bool
	}{
		{
			name:    "cks binary path",
			cmdline: "/usr/local/bin/cks mcp --config cks.yaml --name alpha",
			supBin:  "/usr/local/bin/cks",
			want:    true,
		},
		{
			name:    "cks-mcp binary",
			cmdline: "cks-mcp --name beta",
			want:    true,
		},
		{
			name:    "unrelated sleep with cks in comment/arg",
			cmdline: "/bin/sleep 30 # cks",
			supBin:  "/usr/local/bin/cks",
			want:    false,
		},
		{
			name:    "python process passing cks argument",
			cmdline: "/usr/bin/python3 -c cks",
			supBin:  "/usr/local/bin/cks",
			want:    false,
		},
		{
			name:    "empty cmdline rejected",
			cmdline: "",
			supBin:  "/usr/local/bin/cks",
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesExpectedBinary(tc.cmdline, tc.recBin, tc.supBin); got != tc.want {
				t.Fatalf("matchesExpectedBinary(%q, %q, %q) = %v, want %v",
					tc.cmdline, tc.recBin, tc.supBin, got, tc.want)
			}
		})
	}
}
