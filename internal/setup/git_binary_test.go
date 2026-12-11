package setup

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	}
	guard := execguard.NewRepoGuard(copyDir, tools.Repo)
	for _, tc := range cases {
		t.Run(tc.name+"/command", func(t *testing.T) {
			cmd := tc.cmd(context.Background())
			defer cmd.release()
			if cmd.Path != realGit {
				t.Errorf("git binary = %s, want %s", cmd.Path, realGit)
			}
			pathList, ok := envValue(cmd.Env, envPathKey)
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

// envValue returns the value of key in env, a list of KEY=VALUE entries.
func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}
