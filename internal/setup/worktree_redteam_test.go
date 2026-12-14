package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

func TestSetupGitRedTeam_LegacyWorktreePlantedGitAndConfigTraps(t *testing.T) {
	realGit, err := exec.LookPath(gitToolName)
	if err != nil {
		t.Skip("git binary not available")
	}

	f := execguardtest.New(t)
	f.Write(f.Repo, ".gitattributes", "*.txt filter=evil\n*.md filter=hidden\n")
	f.Write(f.Repo, "a.txt", isolationBase)
	f.Write(f.Repo, "b.md", isolationBase)
	f.Write(f.Repo, "tools/git", "#!/bin/sh\n: > "+filepath.Join(f.Path("repo-git-marker"), "fired")+"\necho planted repo git\nexit 1\n")
	if err := os.MkdirAll(f.Path("repo-git-marker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.Repo, "tools", "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	head := f.CommitAll(f.Repo, "base")

	include := f.Write(f.Path("include"), "worktree.cfg",
		"[filter \"hidden\"]\n\tsmudge = "+f.Passthrough("conditional")+"\n")
	f.AppendConfig(f.Repo, "[filter \"evil\"]\n\tsmudge = "+f.Passthrough("smudge")+
		"\n\tclean = "+f.Passthrough("clean")+
		"\n[includeIf \"gitdir:**/worktrees/**\"]\n\tpath = "+include+
		"\n[core]\n\tfsmonitor = "+f.Trap("fsmonitor"))
	f.Hook(f.Repo, "post-checkout")
	hooksDir := filepath.Join(f.Git(f.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir"), "hooks")
	if err := os.Symlink(f.Passthrough("reference-transaction"), filepath.Join(hooksDir, "reference-transaction")); err != nil {
		t.Fatalf("install reference-transaction hook: %v", err)
	}
	f.RequireQuiet("fixture construction")

	// Unhardened control 1: prove repo config traps (hooks/filter/includeIf/fsmonitor) fire.
	controlWT := f.Path("control-worktree")
	_, _ = f.Unhardened(f.Repo, nil, "worktree", "add", "--detach", controlWT, "HEAD")
	f.StatDirty(filepath.Join(f.Repo, "a.txt"))
	_, _ = f.Unhardened(f.Repo, nil, "status", "--porcelain")
	f.RequireFired("unhardened worktree add and status", "reference-transaction", "post-checkout", "smudge", "conditional", "fsmonitor", "clean")
	f.Git(f.Repo, "worktree", "remove", "--force", controlWT)

	// Unhardened control 2: plant hostile git binaries in both an extra untrusted
	// root and f.Repo/tools and put both ahead of realGit on PATH.
	tools := execguardtest.NewTools(t)
	tools.Plant(gitToolName)
	hostilePATH := tools.HostilePath(filepath.Join(f.Repo, "tools"), filepath.Dir(realGit))
	t.Setenv(envPathKey, hostilePATH)
	tools.RequireReachable(gitToolName)
	_ = os.Remove(filepath.Join(f.Path("repo-git-marker"), "fired"))

	blobDir := filepath.Join(f.Path("blobs"))
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wtContent := []byte("working-tree-bytes\n")
	sum := sha256.Sum256(wtContent)
	digest := hex.EncodeToString(sum[:])
	if err := writeCapturedBlob(filepath.Join(blobDir, digest), wtContent); err != nil {
		t.Fatal(err)
	}

	variants := []struct {
		name string
		src  CapturedSource
	}{
		{
			name: "committed",
			src: CapturedSource{
				Root: f.Repo,
				Identity: SourceIdentity{
					SnapshotID:   "redteam-legacy-committed",
					SourceMode:   "committed",
					SourceCommit: head,
				},
			},
		},
		{
			name: "working-tree",
			src: CapturedSource{
				Root:    f.Repo,
				BlobDir: blobDir,
				Identity: SourceIdentity{
					SnapshotID:   "redteam-legacy-wt",
					SourceMode:   "working-tree",
					SourceCommit: head,
				},
				Files: []CapturedFile{{
					OriginID: "repo",
					Path:     "wt.txt",
					Kind:     "regular",
					SHA256:   digest,
					Size:     int64(len(wtContent)),
				}},
			},
		},
	}

	for _, tc := range variants {
		for _, mode := range commandModes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				f := f.With(t)
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				ctx = execguard.WithUntrustedRoots(mode.ctx(ctx), tools.Repo)

				build := f.Path("build-" + tc.name + "-" + mode.name)
				cleanup, err := tc.src.MaterializeBuildTreeContext(ctx, build)
				if err != nil {
					t.Fatalf("MaterializeBuildTreeContext: %v", err)
				}
				if tc.name == "committed" {
					requireBytes(t, filepath.Join(build, "a.txt"), isolationBase)
					requireBytes(t, filepath.Join(build, "b.md"), isolationBase)
				} else {
					requireBytes(t, filepath.Join(build, "wt.txt"), string(wtContent))
				}

				// Cancel ctx before cleanup to verify RR-F4 uses a fresh background
				// context while retaining extra untrusted roots during worktree remove.
				cancel()
				if err := cleanup(); err != nil {
					t.Fatalf("cleanup: %v", err)
				}
				if _, err := os.Stat(build); !os.IsNotExist(err) {
					t.Fatalf("legacy worktree survived cleanup: %v", err)
				}
				if fired := tools.Fired(); len(fired) != 0 {
					t.Fatalf("planted extra-root git ran: %v", fired)
				}
				if _, err := os.Stat(filepath.Join(f.Path("repo-git-marker"), "fired")); !os.IsNotExist(err) {
					t.Fatal("planted repo git ran during legacy worktree flow")
				}
				f.RequireQuiet("legacy worktree materialization and cleanup")
			})
		}
	}
}
