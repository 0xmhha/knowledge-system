package setup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// These red-team tests run setup's own git call sites against repositories
// whose configuration names commands. Each test first runs the same git
// operation unhardened to prove the payloads are reachable, then requires
// that the setup path runs none of them and still returns the right answer.

const (
	isolationBase    = "hello\n"
	isolationTimeout = 2 * time.Minute
)

// commandModes runs a setup path directly and through the guardian child,
// which receives the hardened environment over its protocol.
var commandModes = []struct {
	name string
	ctx  func(context.Context) context.Context
}{
	{name: "direct", ctx: func(ctx context.Context) context.Context { return ctx }},
	{name: "guardian", ctx: guardianContext},
}

func TestSetupGitRedTeam_TestGateStatus(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, ".gitattributes", "*.txt filter=evil\n")
	f.Write(f.Repo, "a.txt", isolationBase)
	f.CommitAll(f.Repo, "base")
	sub := f.AddSubmodule(f.Repo, "sub", map[string]string{
		".gitattributes": "*.txt filter=subfilter\n", "f.txt": isolationBase}, "f.txt")
	head := f.Git(f.Repo, "rev-parse", "HEAD")
	f.AppendConfig(f.Repo, "[filter \"evil\"]\n\tclean = "+f.Passthrough("clean")+
		"\n[core]\n\tfsmonitor = "+f.Trap("fsmonitor"))
	f.AppendConfig(sub, "[filter \"subfilter\"]\n\tclean = "+f.Passthrough("subclean"))
	f.RequireQuiet("fixture construction")
	dirty := func(f *execguardtest.Fixture) {
		f.StatDirty(filepath.Join(f.Repo, "a.txt"))
		f.StatDirty(filepath.Join(sub, "f.txt"))
	}

	dirty(f)
	_, _ = f.Unhardened(f.Repo, nil, "status", "--porcelain")
	f.RequireFired("git status", "clean", "fsmonitor", "subclean")

	for _, mode := range commandModes {
		t.Run(mode.name, func(t *testing.T) {
			f := f.With(t)
			ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
			defer cancel()
			dirty(f)
			clean, err := testGateSourceCleanContext(mode.ctx(ctx), f.Repo, head)
			if err != nil || !clean {
				t.Fatalf("test gate on an unchanged source = %v, %v; want clean", clean, err)
			}
			f.RequireQuiet("test gate source check")
		})
	}
}

func TestSetupGitRedTeam_CaptureListings(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, ".gitignore", "ignored/\n")
	f.Write(f.Repo, "a.txt", isolationBase)
	head := f.CommitAll(f.Repo, "base")
	f.Write(f.Repo, "ignored/x.go", "package x\n")
	f.AppendConfig(f.Repo, "[core]\n\tfsmonitor = "+f.Trap("fsmonitor"))
	f.RequireQuiet("fixture construction")

	_, _ = f.Unhardened(f.Repo, nil, "ls-files", "-z", "--cached", "--stage")
	f.RequireFired("git ls-files", "fsmonitor")

	for _, mode := range commandModes {
		t.Run(mode.name, func(t *testing.T) {
			f := f.With(t)
			ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
			defer cancel()
			ctx = mode.ctx(ctx)
			if got, err := captureHeadContext(ctx, f.Repo); err != nil || got != head {
				t.Fatalf("captureHead = %q, %v; want %q", got, err, head)
			}
			paths, links, err := captureModeEntriesContext(ctx, f.Repo, "committed", 0)
			if err != nil || !slices.Equal(paths, []string{".gitignore", "a.txt"}) || len(links) != 0 {
				t.Fatalf("committed entries = %q %v, %v", paths, links, err)
			}
			if n, err := CountIgnoredIndexableContext(ctx, f.Repo); err != nil || n != 1 {
				t.Fatalf("ignored indexable = %d, %v; want 1", n, err)
			}
			f.RequireQuiet("capture listings")
		})
	}
}

func TestSetupGitRedTeam_MaterializeSharedWorktree(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, ".gitattributes", "*.txt filter=evil\n*.md filter=hidden\n")
	f.Write(f.Repo, "a.txt", isolationBase)
	f.Write(f.Repo, "b.md", isolationBase)
	head := f.CommitAll(f.Repo, "base")
	include := f.Write(f.Path("include"), "worktree.cfg",
		"[filter \"hidden\"]\n\tsmudge = "+f.Passthrough("conditional")+"\n")
	// A failing process filter aborts the checkout before the hook runs, so
	// this fixture uses smudge; execguard's own red-team covers process.
	f.AppendConfig(f.Repo, "[filter \"evil\"]\n\tsmudge = "+f.Passthrough("smudge")+
		"\n[includeIf \"gitdir:**/worktrees/**\"]\n\tpath = "+include)
	f.Hook(f.Repo, "post-checkout")
	f.RequireQuiet("fixture construction")

	_, _ = f.Unhardened(f.Repo, nil, "worktree", "add", "--detach", f.Path("control"), "HEAD")
	f.RequireFired("git worktree add", "post-checkout", "smudge", "conditional")

	// A retained source captured before the archive policy materializes as a
	// worktree of the live source root.
	legacy := CapturedSource{Root: f.Repo, Identity: SourceIdentity{
		SnapshotID: "redteam", SourceMode: "committed", SourceCommit: head}}
	for _, mode := range commandModes {
		t.Run(mode.name, func(t *testing.T) {
			f := f.With(t)
			ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
			defer cancel()
			build := f.Path("build-" + mode.name)
			cleanup, err := legacy.MaterializeBuildTreeContext(mode.ctx(ctx), build)
			if err != nil {
				t.Fatalf("materialize: %v", err)
			}
			requireBytes(t, filepath.Join(build, "a.txt"), isolationBase)
			requireBytes(t, filepath.Join(build, "b.md"), isolationBase)
			if err := cleanup(); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
			if _, err := os.Stat(build); !os.IsNotExist(err) {
				t.Fatalf("temporary worktree survived cleanup: %v", err)
			}
			f.RequireQuiet("shared worktree materialization")
		})
	}
}

func TestSetupGitRedTeam_ArchiveCaptureAndRestore(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, ".gitattributes", "*.txt filter=lfs\n")
	f.Write(f.Repo, "a.txt", isolationBase)
	f.CommitAll(f.Repo, "base")
	head := f.SignHead(f.Repo)
	gpg := f.Trap("gpg")
	f.AppendConfig(f.Repo, "[log]\n\tshowSignature = true\n[gpg]\n\tprogram = "+gpg+
		"\n[core]\n\tfsmonitor = "+f.Trap("fsmonitor"))
	f.Hook(f.Repo, "reference-transaction")
	// The operator's own account defines a driver the repository selects.
	home, global := f.OperatorConfig("[filter \"lfs\"]\n\tsmudge = " + f.Passthrough("operator") + "\n\trequired = true\n")
	f.RequireQuiet("fixture construction")

	_, _ = f.Unhardened(f.Repo, nil, "reflog", "--all", "--pretty=%H")
	_, _ = f.Unhardened(f.Repo, nil, "status", "--porcelain")
	_, _ = f.Unhardened(f.Repo, nil, "update-ref", "refs/heads/control", "HEAD")
	f.RequireFired("git reflog, status and update-ref", "gpg", "fsmonitor", "reference-transaction")
	operatorCheckout := f.Path("operator-checkout")
	f.Git(f.Repo, "worktree", "add", "--no-checkout", "--detach", operatorCheckout, "HEAD")
	_, _ = f.Unhardened(operatorCheckout, []string{"GIT_CONFIG_GLOBAL=" + global}, "reset", "--hard")
	f.RequireFired("git reset --hard with the operator config", "operator")

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
	defer cancel()
	out := f.Path("candidate")
	captured, err := CaptureSourceContext(ctx, CaptureOptions{Root: f.Repo, Out: out,
		ProjectID: "p", SourceMode: "committed", SourceCommit: head})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if captured.GitHistory == nil {
		t.Fatal("committed capture retained no Git history archive")
	}
	f.RequireQuiet("source capture")

	build := f.Path("restored")
	cleanup, err := captured.MaterializeBuildTreeContext(ctx, build)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer func() { _ = cleanup() }()
	requireBytes(t, filepath.Join(build, "a.txt"), isolationBase)
	if clean, err := testGateSourceCleanContext(ctx, build, head); err != nil || !clean {
		t.Fatalf("restored source not clean at %s: %v %v", head, clean, err)
	}
	f.RequireQuiet("archive restore")
}

func requireBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want the raw committed bytes %q", path, got, want)
	}
}
