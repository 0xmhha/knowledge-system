package setup

import (
	"context"
	"os"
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

// TestMaterializeBuildTreeContext_SelfPropagatesUntrustedRoots verifies RR-A7:
// calling MaterializeBuildTreeContext directly (outside Reindex) blocks a
// planted git in the original source path and in retained external origin roots
// during git archive restoration and githistory.RecoveryCommitIDsContext.
func TestMaterializeBuildTreeContext_SelfPropagatesUntrustedRoots(t *testing.T) {
	realGit, err := exec.LookPath(gitToolName)
	if err != nil {
		t.Skip("git binary not available")
	}
	tools := execguardtest.NewTools(t)
	identityGit(t, tools.Repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(tools.Repo, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityGit(t, tools.Repo, "add", ".")
	identityGit(t, tools.Repo, "-c", "commit.gpgsign=false", "-c", "user.email=t@example.org", "-c", "user.name=Test", "commit", "-qm", "base")
	head := identityGit(t, tools.Repo, "rev-parse", "HEAD")

	extOrigin := execguardtest.NewTools(t)
	if err := os.WriteFile(filepath.Join(extOrigin.Repo, "note.md"), []byte("# note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
	defer cancel()
	candidateDir := filepath.Join(t.TempDir(), "candidate")
	captured, err := CaptureSourceContext(ctx, CaptureOptions{
		Root:            tools.Repo,
		Out:             candidateDir,
		ProjectID:       "p",
		SourceMode:      "committed",
		SourceCommit:    head,
		ExternalOrigins: []CaptureOrigin{{ID: "docs:corpus.0", Root: extOrigin.Repo}},
	})
	if err != nil {
		t.Fatalf("CaptureSourceContext: %v", err)
	}

	// Plant hostile git binaries in both the original source root and the
	// external origin root, and put both ahead of realGit on PATH.
	tools.Plant(gitToolName)
	extOrigin.Plant(gitToolName)
	hostilePATH := tools.HostilePath(extOrigin.Repo, filepath.Dir(realGit))
	t.Setenv(envPathKey, hostilePATH)
	tools.RequireReachable(gitToolName)
	extOrigin.ClearMarkers()

	// Call MaterializeBuildTreeContext directly with a bare context (no Reindex).
	build := filepath.Join(t.TempDir(), "build")
	guardedCtx, cleanup, err := captured.MaterializeBuildTreeGuardedContext(ctx, build)
	if err != nil {
		t.Fatalf("MaterializeBuildTreeGuardedContext: %v", err)
	}
	defer func() { _ = cleanup() }()

	if fired := tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted git in original source ran during MaterializeBuildTreeContext: %v", fired)
	}
	if fired := extOrigin.Fired(); len(fired) != 0 {
		t.Fatalf("planted git in external origin ran during MaterializeBuildTreeContext: %v", fired)
	}

	// Also exercise the plain MaterializeBuildTreeContext entrypoint directly.
	build2 := filepath.Join(t.TempDir(), "build2")
	cleanup2, err := captured.MaterializeBuildTreeContext(context.Background(), build2)
	if err != nil {
		t.Fatalf("MaterializeBuildTreeContext: %v", err)
	}
	defer func() { _ = cleanup2() }()
	if fired := tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted git ran during direct MaterializeBuildTreeContext: %v", fired)
	}

	// Guarded context returned by MaterializeBuildTreeGuardedContext keeps blocking
	// the original source's planted git on subsequent repo-copy git commands.
	if clean, err := testGateSourceCleanContext(guardedCtx, build, head); err != nil || !clean {
		t.Fatalf("testGateSourceCleanContext(guardedCtx) = (%v, %v), want (true, nil)", clean, err)
	}
	if fired := tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted git ran during post-materialize guarded call: %v", fired)
	}

	// Verify MaterializeRetainedReadTreeGuardedContext derives src_root from v2-manifest.json
	// and propagates untrusted roots onto its returned context.
	embRaw := []byte(`{"provider":"hash"}`)
	inputDigest := strings.Repeat("i", 64)
	dsID, err := NewDatasetIdentity(captured.Identity, embRaw, inputDigest)
	if err != nil {
		t.Fatalf("NewDatasetIdentity: %v", err)
	}
	if err := writeJSONAtomic(filepath.Join(candidateDir, V2ManifestFilename), V2Manifest{
		SchemaVersion: "2.0", Engine: "v2", DBFile: V2DBFilename, ProjectID: "p",
		SnapshotID: captured.Identity.SnapshotID, DatasetID: dsID.DatasetID,
		FileManifestDigest: captured.Identity.FileManifestDigest, CapturePolicyDigest: captured.Identity.CapturePolicyDigest,
		SourceMode: captured.Identity.SourceMode, SrcRoot: tools.Repo, SrcCommit: head,
		ViewGen: 1, EmbeddingIdentity: embRaw,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishCandidateIdentityV2(candidateDir, captured.Identity, inputDigest); err != nil {
		t.Fatalf("PublishCandidateIdentityV2: %v", err)
	}
	readTree, readCtx, readCleanup, err := MaterializeRetainedReadTreeGuardedContext(context.Background(), candidateDir)
	if err != nil {
		t.Fatalf("MaterializeRetainedReadTreeGuardedContext: %v", err)
	}
	defer readCleanup()
	roots := execguard.UntrustedRoots(readCtx)
	if !slices.Contains(roots, tools.Repo) || !slices.Contains(roots, readTree) {
		t.Fatalf("MaterializeRetainedReadTreeGuardedContext roots = %v, want %q and %q", roots, tools.Repo, readTree)
	}
	if _, err := githistory.RecoveryCommitIDsContext(readCtx, build, 0); err != nil {
		t.Fatalf("RecoveryCommitIDsContext(readCtx): %v", err)
	}
	if fired := tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted git ran using MaterializeRetainedReadTreeGuardedContext: %v", fired)
	}
}
