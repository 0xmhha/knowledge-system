package setup

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/githistory"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestSetupGitCommand_ResolvesGitOutsideRepositories plants a git binary in
// the source repository and puts the repository ahead of the real git on
// PATH. Setup must run the real git, also in a copy it made from the
// source, and must give the child a PATH without the repository or ".".
func TestSetupGitCommand_ResolvesGitOutsideRepositories(t *testing.T) {
	realGit, err := exec.LookPath(gitToolName)
	if err != nil {
		t.Skip("git binary not available")
	}
	tools := execguardtest.NewTools(t)
	tools.Plant(gitToolName)
	t.Setenv(envPathKey, tools.HostilePath(filepath.Dir(realGit)))
	tools.RequireReachable(gitToolName)
	copyDir := t.TempDir()
	args := []string{"rev-parse", "--is-inside-work-tree"}

	// Control: a copy guarded only by its own directory still reaches the
	// source's planted git through PATH, which is why copies name their
	// source.
	ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
	defer cancel()
	out, _ := setupGitCommandContext(ctx, copyDir, args).CombinedOutput()
	if len(tools.Fired()) == 0 {
		t.Fatalf("control: copy guarded by itself ran no planted git (output %q)", out)
	}
	tools.ClearMarkers()

	cases := []struct {
		name string
		cmd  func(context.Context) *managedCommand
	}{
		{name: "source", cmd: func(ctx context.Context) *managedCommand {
			return setupGitCommandContext(ctx, tools.Repo, args)
		}},
		{name: "copy", cmd: func(ctx context.Context) *managedCommand {
			return setupGitCopyCommandContext(ctx, tools.Repo, copyDir, args)
		}},
		{name: "copy named on context", cmd: func(ctx context.Context) *managedCommand {
			return setupGitCommandContext(execguard.WithUntrustedRoots(ctx, tools.Repo), copyDir, args)
		}},
	}
	guard := execguard.NewRepoGuard(copyDir, tools.Repo)
	for _, tc := range cases {
		t.Run(tc.name+"/command", func(t *testing.T) {
			cmd := tc.cmd(context.Background())
			defer cmd.release()
			if cmd.Path != realGit {
				t.Errorf("git binary = %s, want %s", cmd.Path, realGit)
			}
			pathList, ok := lastEnvValue(cmd.Env, envPathKey)
			if !ok {
				t.Fatalf("child env has no %s", envPathKey)
			}
			for _, entry := range filepath.SplitList(pathList) {
				if entry == "" || !filepath.IsAbs(entry) || guard.Contains(entry) {
					t.Errorf("child %s keeps untrusted entry %q in %q", envPathKey, entry, pathList)
				}
			}
		})
		for _, mode := range commandModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				out, _ := tc.cmd(mode.ctx(ctx)).CombinedOutput()
				if execguardtest.IsPlantedOutput(string(out)) {
					t.Fatalf("setup ran the planted git: %q", out)
				}
				if fired := tools.Fired(); len(fired) != 0 {
					t.Fatalf("planted git ran: %v", fired)
				}
				if !strings.Contains(string(out), "not a git repository") {
					t.Fatalf("real git did not answer: %q", out)
				}
			})
		}
	}
}

// TestRecoveryCommitIDs_UntrustedRootsFromContext covers the restored
// history copy: githistory runs git through execguard with the copy as its
// repository, so only the roots Reindex puts on the context keep the
// original's planted git out.
func TestRecoveryCommitIDs_UntrustedRootsFromContext(t *testing.T) {
	realGit, err := exec.LookPath(gitToolName)
	if err != nil {
		t.Skip("git binary not available")
	}
	tools := execguardtest.NewTools(t)
	tools.Plant(gitToolName)
	t.Setenv(envPathKey, tools.HostilePath(filepath.Dir(realGit)))
	tools.RequireReachable(gitToolName)
	copyDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
	defer cancel()

	_, _ = githistory.RecoveryCommitIDsContext(ctx, copyDir, 0)
	if len(tools.Fired()) == 0 {
		t.Fatal("control: githistory on the copy ran no planted git")
	}
	tools.ClearMarkers()

	if _, err := githistory.RecoveryCommitIDsContext(execguard.WithUntrustedRoots(ctx, tools.Repo), copyDir, 0); err != nil {
		t.Fatalf("RecoveryCommitIDsContext: %v", err)
	}
	if fired := tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted git ran: %v", fired)
	}
}

// TestSubprocessRunner_DropsUntrustedPath runs a build step whose PATH puts
// the original source first. With the source on the context, the step must
// receive a PATH without it.
func TestSubprocessRunner_DropsUntrustedPath(t *testing.T) {
	tools := execguardtest.NewTools(t)
	script := tools.Trusted("print-path", "printf 'PATH=%s\\n' \"$PATH\"\n")
	hostile := tools.HostilePath()
	step := Step{ID: "print-path", Cmd: []string{script}, Env: []string{envPathKey + "=" + hostile}}
	run := func(ctx context.Context) string {
		t.Helper()
		var lines []string
		emit := func(e Event) {
			if e.Step == step.ID && e.Type == "output" {
				lines = append(lines, e.Message)
			}
		}
		ctx, cancel := context.WithTimeout(ctx, isolationTimeout)
		defer cancel()
		if err := (SubprocessRunner{}).Run(ctx, step, emit); err != nil {
			t.Fatalf("Run: %v", err)
		}
		for _, line := range lines {
			if v, ok := strings.CutPrefix(line, "PATH="); ok {
				return v
			}
		}
		t.Fatalf("step printed no PATH: %q", lines)
		return ""
	}

	if got := run(context.Background()); got != hostile {
		t.Fatalf("control: step PATH = %q, want the step's own %q", got, hostile)
	}
	got := run(execguard.WithUntrustedRoots(context.Background(), tools.Repo))
	guard := execguard.NewRepoGuard(tools.Repo)
	for _, entry := range filepath.SplitList(got) {
		if !filepath.IsAbs(entry) || guard.Contains(entry) {
			t.Errorf("step PATH keeps untrusted entry %q in %q", entry, got)
		}
	}
	if !slices.Contains(filepath.SplitList(got), tools.Bin) {
		t.Errorf("step PATH %q lost the trusted entry %s", got, tools.Bin)
	}
}
