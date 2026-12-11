package setup

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"sync"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

const (
	// gitToolName is the tool every setup git command runs.
	gitToolName = "git"
	// envPathKey is the environment key a child resolves programs through.
	envPathKey = "PATH"
)

// setupGitRunner prepares every git command setup runs against a source
// root. The source is untrusted, so the command line and environment come
// from execguard rather than from the current process.
var setupGitRunner = execguard.NewRunner()

// setupGitCommandContext returns `git -C repoDir args...` for the untrusted
// repository at repoDir. It is setupGitCopyCommandContext with no separate
// source.
func setupGitCommandContext(ctx context.Context, repoDir string, args []string, trusted ...execguard.GitConfig) *managedCommand {
	return setupGitCopyCommandContext(ctx, "", repoDir, args, trusted...)
}

// setupGitCopyCommandContext returns `git -C repoDir args...` with execguard's
// hardening, an isolated HOME and the setup process-group lifecycle. source,
// when not empty, is the untrusted repository whose trees repoDir holds: a
// worktree, seed or restored repository setup made from it. git is resolved
// outside repoDir, source and the roots execguard.WithUntrustedRoots put on
// ctx, and the child's PATH keeps no empty, relative or in-repository entry,
// so none of them chooses the git binary or a program git starts by name. A preparation error is reported by Start.
// Call release when the command is abandoned before Start; Wait and a failed
// Start release it already.
func setupGitCopyCommandContext(ctx context.Context, source, repoDir string, args []string, trusted ...execguard.GitConfig) *managedCommand {
	inv, err := setupGitRunner.PrepareGit(ctx, repoDir, args, trusted...)
	if err != nil {
		return failedCommand(ctx, err)
	}
	guard := execguard.NewRepoGuard(repoDir, append([]string{source}, execguard.UntrustedRoots(ctx)...)...)
	gitBin, err := guard.ResolveTool(gitToolName)
	if err != nil {
		return failedCommand(ctx, err)
	}
	env := maps.Clone(inv.Env)
	if env == nil {
		env = make(map[string]string, 1)
	}
	if pathList, ok := os.LookupEnv(envPathKey); ok {
		env[envPathKey] = guard.SanitizePath(pathList)
	}
	home, removeHome, err := execguard.MakeIsolatedHome()
	if err != nil {
		return failedCommand(ctx, err)
	}
	cmd := setupCommandContextEnv(ctx, setupGitRunner.Environ(env, home), gitBin, inv.Args...)
	previous := cmd.cleanup
	var once sync.Once
	cmd.cleanup = func() {
		if previous != nil {
			previous()
		}
		once.Do(removeHome)
	}
	return cmd
}

// failedCommand is a command whose Start returns err without running.
func failedCommand(ctx context.Context, err error) *managedCommand {
	cmd := exec.CommandContext(ctx, gitToolName)
	cmd.Err = err
	return &managedCommand{Cmd: cmd}
}

// release frees resources of a command that will never be started.
func (c *managedCommand) release() {
	if c.cleanup != nil {
		c.cleanup()
	}
}
