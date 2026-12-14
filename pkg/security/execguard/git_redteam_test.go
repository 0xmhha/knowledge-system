package execguard_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

const (
	baseText    = "hello\n"
	changedText = "hello\nworld\n"
)

// gitVector is one way a repository can make git run a command it names.
type gitVector struct {
	name string
	// build creates the hostile repository and returns the directory the
	// hardened operation and the control run in.
	build func(f *execguardtest.Fixture) string
	// prepare runs before the control and before the hardened operation.
	prepare func(t *testing.T, f *execguardtest.Fixture, dir string)
	// control is an unhardened git command that must run every payload in
	// fires; it proves the vector is live.
	control    []string
	controlEnv func(f *execguardtest.Fixture) []string
	fires      []string
	// run performs the hardened operation and checks its output.
	run func(t *testing.T, f *execguardtest.Fixture, dir string)
}

func TestRunGit_RedTeamRepositoryCommandVectors(t *testing.T) {
	ctx := context.Background()
	r := execguard.NewRunner()
	runGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		res, err := r.RunGit(ctx, dir, args, execguard.Options{})
		if err != nil {
			t.Fatalf("hardened git %v: %v\n%s", args, err, res.Stderr)
		}
		return string(res.Stdout)
	}
	vectors := []gitVector{
		{
			name: "diff driver textconv on log -p",
			build: historyWithConfig("*.txt diff=evil\n", func(f *execguardtest.Fixture) string {
				return "[diff \"evil\"]\n\ttextconv = " + f.Passthrough("textconv")
			}),
			control: []string{"log", "-p", "-n1"},
			fires:   []string{"textconv"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireContains(t, runGit(t, dir, "log", "-p", "-n1", "--unified=0", "--no-color"), "+world")
			},
		},
		{
			name: "diff driver textconv on reflog -p",
			build: historyWithConfig("*.txt diff=evil\n", func(f *execguardtest.Fixture) string {
				return "[diff \"evil\"]\n\ttextconv = " + f.Passthrough("reflogtextconv")
			}),
			control: []string{"reflog", "-p", "-n1"},
			fires:   []string{"reflogtextconv"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireContains(t, runGit(t, dir, "reflog", "-p", "-n1", "--unified=0", "--no-color"), "+world")
			},
		},
		{
			name: "protocol.ext.allow=always with ext:: on fetch",
			build: historyWithConfig("", func(f *execguardtest.Fixture) string {
				return fmt.Sprintf("[protocol \"ext\"]\n\tallow = always\n[remote \"origin\"]\n\turl = ext::%s", f.Trap("extfetch"))
			}),
			control: []string{"fetch", "origin"},
			fires:   []string{"extfetch"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}); err == nil {
					t.Fatalf("hardened fetch origin (ext::) unexpectedly succeeded: %s", res.Stdout)
				}
			},
		},
		{
			name: "protocol.ssh.allow=always with core.sshCommand on fetch",
			build: historyWithConfig("", func(f *execguardtest.Fixture) string {
				return fmt.Sprintf("[protocol \"ssh\"]\n\tallow = always\n[core]\n\tsshCommand = %s\n[remote \"origin\"]\n\turl = ssh://127.0.0.1/repo.git", f.Trap("sshcmd"))
			}),
			control: []string{"fetch", "origin"},
			fires:   []string{"sshcmd"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}); err == nil {
					t.Fatalf("hardened fetch origin (ssh) unexpectedly succeeded: %s", res.Stdout)
				}
				// Even if a trusted caller ever enabled ssh protocol, core.sshCommand / GIT_SSH_COMMAND stays neutralized.
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}, execguard.GitConfig{Key: "protocol.ssh.allow", Value: "always"}); err == nil {
					t.Fatalf("hardened fetch origin with trusted ssh allow unexpectedly succeeded: %s", res.Stdout)
				}
			},
		},
		{
			name: "protocol.git.allow=always with core.gitProxy on fetch",
			build: historyWithConfig("", func(f *execguardtest.Fixture) string {
				return fmt.Sprintf("[protocol \"git\"]\n\tallow = always\n[core]\n\tgitProxy = %s\n[remote \"origin\"]\n\turl = git://127.0.0.1:9/repo.git", f.Trap("gitproxy"))
			}),
			control: []string{"fetch", "origin"},
			fires:   []string{"gitproxy"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}); err == nil {
					t.Fatalf("hardened fetch origin (gitProxy) unexpectedly succeeded: %s", res.Stdout)
				}
				// Even with protocol.git.allow enabled, GIT_PROXY_COMMAND=false blocks core.gitProxy.
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}, execguard.GitConfig{Key: "protocol.git.allow", Value: "always"}); err == nil {
					t.Fatalf("hardened fetch origin with trusted git allow unexpectedly succeeded: %s", res.Stdout)
				}
			},
		},
		{
			name: "protocol.custom.allow=always with custom remote helper on fetch",
			build: historyWithConfig("", func(f *execguardtest.Fixture) string {
				return "[protocol \"myevil\"]\n\tallow = always\n[remote \"origin\"]\n\turl = myevil::payload"
			}),
			prepare: func(t *testing.T, f *execguardtest.Fixture, _ string) {
				helperBin := f.Path("helperbin")
				trap := f.Trap("customhelper")
				helperPath := filepath.Join(helperBin, "git-remote-myevil")
				if err := os.MkdirAll(helperBin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(helperPath, []byte("#!/bin/sh\nexec "+trap+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", helperBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			},
			control: []string{"fetch", "origin"},
			fires:   []string{"customhelper"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				if res, err := r.RunGit(ctx, dir, []string{"fetch", "origin"}, execguard.Options{}); err == nil {
					t.Fatalf("hardened fetch origin (custom helper) unexpectedly succeeded: %s", res.Stdout)
				}
			},
		},
		{
			name:    "diff driver command on diff",
			build:   historyWithConfig("*.txt diff=evil\n", func(f *execguardtest.Fixture) string { return "[diff \"evil\"]\n\tcommand = " + f.Trap("diffcommand") }),
			control: []string{"diff", "HEAD~1", "HEAD"},
			fires:   []string{"diffcommand"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireContains(t, runGit(t, dir, "diff", "HEAD~1", "HEAD"), "+world")
			},
		},
		{
			name:    "diff.external on diff",
			build:   historyWithConfig("", func(f *execguardtest.Fixture) string { return "[diff]\n\texternal = " + f.Trap("diffexternal") }),
			control: []string{"diff", "HEAD~1", "HEAD"},
			fires:   []string{"diffexternal"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireContains(t, runGit(t, dir, "diff", "HEAD~1", "HEAD"), "+world")
			},
		},
		{
			name: "diff.submodule=diff runs the submodule's external diff",
			build: func(f *execguardtest.Fixture) string {
				f.Write(f.Repo, "a.txt", baseText)
				f.CommitAll(f.Repo, "base")
				sub := f.AddSubmodule(f.Repo, "sub", map[string]string{"f.txt": baseText}, "f.txt")
				f.AppendConfig(sub, "[diff]\n\texternal = "+f.Trap("subdiff"))
				f.AppendConfig(f.Repo, "[diff]\n\tsubmodule = diff")
				return f.Repo
			},
			control: []string{"log", "-p", "-n1", "--no-ext-diff", "--no-textconv"},
			fires:   []string{"subdiff"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireContains(t, runGit(t, dir, "log", "-p", "-n1", "--no-color"), "Subproject commit")
			},
		},
		{
			name: "smudge filter with required=true on checkout",
			build: historyWithConfig("*.txt filter=evil\n", func(f *execguardtest.Fixture) string {
				return "[filter \"evil\"]\n\tsmudge = " + f.Passthrough("smudge") + "\n\trequired = true"
			}),
			prepare: removeFile("a.txt"),
			control: []string{"reset", "--hard"},
			fires:   []string{"smudge"},
			run:     resetRestores(r),
		},
		{
			name: "long-running process filter with a dotted driver name on checkout",
			build: historyWithConfig("*.txt filter=evil.v2\n", func(f *execguardtest.Fixture) string {
				return "[filter \"evil.v2\"]\n\tprocess = " + f.Trap("process")
			}),
			prepare: removeFile("a.txt"),
			control: []string{"reset", "--hard"},
			fires:   []string{"process"},
			run:     resetRestores(r),
		},
		{
			// git accepts [filter ""], and an empty filter= attribute selects it.
			name: "clean filter with an empty driver name on status",
			build: historyWithConfig("*.txt filter=\n", func(f *execguardtest.Fixture) string {
				return "[filter \"\"]\n\tclean = " + f.Passthrough("emptyclean")
			}),
			prepare: func(_ *testing.T, f *execguardtest.Fixture, dir string) { f.StatDirty(filepath.Join(dir, "a.txt")) },
			control: []string{"status", "--porcelain"},
			fires:   []string{"emptyclean"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireEqual(t, "status", runGit(t, dir, "status", "--porcelain"), "")
			},
		},
		{
			name: "smudge filter with an empty driver name on checkout",
			build: historyWithConfig("*.txt filter=\n", func(f *execguardtest.Fixture) string {
				return "[filter \"\"]\n\tsmudge = " + f.Passthrough("emptysmudge") + "\n\trequired = true"
			}),
			prepare: removeFile("a.txt"),
			control: []string{"reset", "--hard"},
			fires:   []string{"emptysmudge"},
			run:     resetRestores(r),
		},
		{
			name: "clean filter on status",
			build: historyWithConfig("*.txt filter=evil\n", func(f *execguardtest.Fixture) string {
				return "[filter \"evil\"]\n\tclean = " + f.Passthrough("clean")
			}),
			prepare: func(_ *testing.T, f *execguardtest.Fixture, dir string) { f.StatDirty(filepath.Join(dir, "a.txt")) },
			control: []string{"status", "--porcelain"},
			fires:   []string{"clean"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireEqual(t, "status", runGit(t, dir, "status", "--porcelain"), "")
			},
		},
		{
			name: "submodule clean filter on status",
			build: func(f *execguardtest.Fixture) string {
				f.Write(f.Repo, "a.txt", baseText)
				f.CommitAll(f.Repo, "base")
				sub := f.AddSubmodule(f.Repo, "sub", map[string]string{
					".gitattributes": "*.txt filter=subfilter\n", "f.txt": baseText}, "f.txt")
				f.AppendConfig(sub, "[filter \"subfilter\"]\n\tclean = "+f.Passthrough("subclean"))
				return f.Repo
			},
			prepare: func(_ *testing.T, f *execguardtest.Fixture, dir string) {
				f.StatDirty(filepath.Join(dir, "sub", "f.txt"))
			},
			control: []string{"status", "--porcelain"},
			fires:   []string{"subclean"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireEqual(t, "status", runGit(t, dir, "status", "--porcelain"), "")
			},
		},
		{
			name:    "core.fsmonitor on status",
			build:   historyWithConfig("", func(f *execguardtest.Fixture) string { return "[core]\n\tfsmonitor = " + f.Trap("fsmonitor") }),
			control: []string{"status", "--porcelain"},
			fires:   []string{"fsmonitor"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireEqual(t, "status", runGit(t, dir, "status", "--porcelain"), "")
			},
		},
		{
			name: "log.showSignature runs gpg.program on log and reflog",
			build: func(f *execguardtest.Fixture) string {
				historyWithConfig("", nil)(f)
				f.SignHead(f.Repo)
				gpg := f.Trap("gpg")
				f.AppendConfig(f.Repo, fmt.Sprintf("[log]\n\tshowSignature = true\n[gpg]\n\tprogram = %s\n[gpg \"openpgp\"]\n\tprogram = %s", gpg, gpg))
				return f.Repo
			},
			control: []string{"log", "-n1", "--format=%H"},
			fires:   []string{"gpg"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				head := f.Git(dir, "rev-parse", "HEAD")
				requireEqual(t, "log", strings.TrimSpace(runGit(t, dir, "log", "-n1", "--format=%H")), head)
				requireContains(t, runGit(t, dir, "reflog", "--all", "--pretty=%H"), head)
				// An explicit request still cannot reach the repository's program.
				requireContains(t, runGit(t, dir, "log", "--show-signature", "-n1", "--format=%H"), head)
			},
		},
		{
			name: "promisor remote upload-pack on lazy fetch",
			build: func(f *execguardtest.Fixture) string {
				historyWithConfig("", nil)(f)
				return f.PartialClone(f.Repo, "a.txt", "uploadpack")
			},
			control: []string{"log", "-p", "-n1"},
			fires:   []string{"uploadpack"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				requireEqual(t, "rev-parse", strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")), f.Git(dir, "rev-parse", "HEAD"))
				// The blob is missing and must stay missing: the read fails
				// instead of fetching it through the promisor.
				if res, err := r.RunGit(ctx, dir, []string{"log", "-p", "-n1"}, execguard.Options{}); err == nil {
					t.Fatalf("log -p on a partial clone with a missing blob succeeded: %s", res.Stdout)
				}
			},
		},
		{
			name: "reference-transaction hook on update-ref",
			build: func(f *execguardtest.Fixture) string {
				historyWithConfig("", nil)(f)
				f.Hook(f.Repo, "reference-transaction")
				return f.Repo
			},
			control: []string{"update-ref", "refs/heads/control", "HEAD"},
			fires:   []string{"reference-transaction"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				runGit(t, dir, "update-ref", "refs/heads/hardened", "HEAD")
				requireEqual(t, "ref", f.Git(dir, "rev-parse", "refs/heads/hardened"), f.Git(dir, "rev-parse", "HEAD"))
			},
		},
		{
			name: "post-checkout hook and gitdir-conditional driver on worktree add",
			build: func(f *execguardtest.Fixture) string {
				f.Write(f.Repo, ".gitattributes", "*.txt filter=evil\n*.md filter=hidden\n")
				f.Write(f.Repo, "a.txt", baseText)
				f.Write(f.Repo, "b.md", baseText)
				f.CommitAll(f.Repo, "base")
				include := f.Write(f.Path("include"), "worktree.cfg", "[filter \"hidden\"]\n\tsmudge = "+f.Passthrough("conditional")+"\n")
				f.AppendConfig(f.Repo, "[filter \"evil\"]\n\tsmudge = "+f.Passthrough("smudge")+
					"\n[includeIf \"gitdir:**/worktrees/**\"]\n\tpath = "+include)
				f.Hook(f.Repo, "post-checkout")
				return f.Repo
			},
			control: []string{"worktree", "add", "--detach", "../control-worktree", "HEAD"},
			fires:   []string{"post-checkout", "smudge", "conditional"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				wt := f.Path("hardened-worktree")
				runGit(t, dir, "worktree", "add", "--no-checkout", "--detach", wt, "HEAD")
				runGit(t, wt, "reset", "--hard", "--quiet")
				requireFile(t, filepath.Join(wt, "a.txt"), baseText)
				requireFile(t, filepath.Join(wt, "b.md"), baseText)
				runGit(t, dir, "worktree", "remove", "--force", wt)
			},
		},
		{
			name: "operator global config defines the selected filter driver",
			build: historyWithConfig("*.txt filter=lfs\n", func(f *execguardtest.Fixture) string {
				f.OperatorConfig("[filter \"lfs\"]\n\tsmudge = " + f.Passthrough("operator") + "\n\trequired = true\n")
				return ""
			}),
			prepare: removeFile("a.txt"),
			controlEnv: func(f *execguardtest.Fixture) []string {
				_, file := f.OperatorConfig("[filter \"lfs\"]\n\tsmudge = " + f.Passthrough("operator") + "\n\trequired = true\n")
				return []string{"GIT_CONFIG_GLOBAL=" + file}
			},
			control: []string{"reset", "--hard"},
			fires:   []string{"operator"},
			run: func(t *testing.T, f *execguardtest.Fixture, dir string) {
				home, file := f.OperatorConfig("[filter \"lfs\"]\n\tsmudge = " + f.Passthrough("operator") + "\n\trequired = true\n")
				t.Setenv("HOME", home)
				t.Setenv("XDG_CONFIG_HOME", home)
				t.Setenv("GIT_CONFIG_GLOBAL", file)
				resetRestores(r)(t, f, dir)
			},
		},
	}
	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			f := execguardtest.New(t)
			dir := v.build(f)
			f.RequireQuiet("fixture construction")
			if v.prepare != nil {
				v.prepare(t, f, dir)
			}
			var env []string
			if v.controlEnv != nil {
				env = v.controlEnv(f)
			}
			_, _ = f.Unhardened(dir, env, v.control...)
			f.RequireFired(strings.Join(v.control, " "), v.fires...)
			if v.prepare != nil {
				v.prepare(t, f, dir)
			}
			v.run(t, f, dir)
			f.RequireQuiet("hardened " + v.name)
		})
	}
}

// TestRunGit_PagerUnderTTY checks the pager vector, which needs a terminal
// on standard output. Runner never attaches one, so this test runs the
// prepared invocation under script(1); it skips when no pty can be opened.
func TestRunGit_PagerUnderTTY(t *testing.T) {
	f := execguardtest.New(t)
	historyWithConfig("", func(f *execguardtest.Fixture) string {
		return "[core]\n\tpager = " + f.Passthrough("corepager") + "\n[pager]\n\tlog = " + f.Passthrough("logpager")
	})(f)
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script(1) not available to provide a terminal")
	}
	underTTY := func(env []string, argv ...string) error {
		var args []string
		switch runtime.GOOS {
		case "darwin", "freebsd":
			args = append([]string{"-q", os.DevNull}, argv...)
		case "linux":
			args = []string{"-qec", shellJoin(argv), os.DevNull}
		default:
			t.Skipf("script(1) invocation unknown on %s", runtime.GOOS)
		}
		cmd := exec.Command(script, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "openpty") || strings.Contains(string(out), "Operation not permitted") {
			t.Skipf("no pty available: %s", strings.TrimSpace(string(out)))
		}
		return err
	}
	baseEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.Path("home"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "TERM=dumb"}
	_ = underTTY(baseEnv, "git", "-C", f.Repo, "log", "-n1")
	f.RequireFired("git log on a terminal", "logpager")

	r := execguard.NewRunner()
	inv, err := r.PrepareGit(context.Background(), f.Repo, []string{"log", "-n1"})
	if err != nil {
		t.Fatal(err)
	}
	home, cleanup, err := execguard.MakeIsolatedHome()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	env := append(r.Environ(inv.Env, home), "TERM=dumb")
	if err := underTTY(env, append([]string{"git"}, inv.Args...)...); err != nil {
		t.Fatalf("hardened git log on a terminal failed: %v", err)
	}
	f.RequireQuiet("hardened git log on a terminal")
}

func TestRunGit_RedTeamPolicyAndWorktreeBypassVectors(t *testing.T) {
	ctx := context.Background()
	r := execguard.NewRunner()

	t.Run("status --ignore-submodules=none is rejected and submodule clean filter does not fire", func(t *testing.T) {
		f := execguardtest.New(t)
		f.Write(f.Repo, "a.txt", baseText)
		f.CommitAll(f.Repo, "base")
		sub := f.AddSubmodule(f.Repo, "sub", map[string]string{
			".gitattributes": "*.txt filter=subfilter\n", "f.txt": baseText,
		}, "f.txt")
		f.AppendConfig(sub, "[filter \"subfilter\"]\n\tclean = "+f.Passthrough("subclean"))
		f.StatDirty(filepath.Join(f.Repo, "sub", "f.txt"))

		_, _ = f.Unhardened(f.Repo, nil, "status", "--ignore-submodules=none")
		f.RequireFired("unhardened status --ignore-submodules=none", "subclean")

		for _, args := range [][]string{
			{"status", "--ignore-submodules=none"},
			{"status", "--ignore-submodules=all"},
			{"status", "--ignore-submodules"},
			{"status", "--no-ignore-submodules"},
		} {
			if _, err := r.RunGit(ctx, f.Repo, args, execguard.Options{}); !errors.Is(err, execguard.ErrUnsafeGitArgs) {
				t.Fatalf("RunGit(%v) error = %v, want ErrUnsafeGitArgs", args, err)
			}
		}
		f.RequireQuiet("hardened status --ignore-submodules overrides")
	})

	t.Run("config -e, --edit, and edit subcommand cannot invoke core.editor", func(t *testing.T) {
		f := execguardtest.New(t)
		historyWithConfig("", func(f *execguardtest.Fixture) string {
			return "[core]\n\teditor = " + f.Trap("editor")
		})(f)

		_, _ = f.Unhardened(f.Repo, nil, "config", "-e")
		f.RequireFired("unhardened config -e", "editor")

		for _, args := range [][]string{
			{"config", "-e"},
			{"config", "--edit"},
			{"config", "-ze"},
			{"config", "edit"},
			{"config", "--local", "edit"},
		} {
			if _, err := r.RunGit(ctx, f.Repo, args, execguard.Options{}); !errors.Is(err, execguard.ErrUnsafeGitArgs) {
				t.Fatalf("RunGit(%v) error = %v, want ErrUnsafeGitArgs", args, err)
			}
		}
		f.RequireQuiet("hardened config edit variants")
	})

	t.Run("GitIsolatedEnv blocks protocol.ext.allow, core.sshCommand, and core.gitProxy", func(t *testing.T) {
		f := execguardtest.New(t)
		historyWithConfig("", func(f *execguardtest.Fixture) string {
			return fmt.Sprintf(
				"[protocol \"ext\"]\n\tallow = always\n"+
					"[protocol \"ssh\"]\n\tallow = always\n"+
					"[protocol \"git\"]\n\tallow = always\n"+
					"[core]\n\tsshCommand = %s\n\tgitProxy = %s\n"+
					"[remote \"rext\"]\n\turl = ext::%s\n"+
					"[remote \"rssh\"]\n\turl = ssh://127.0.0.1/repo.git\n"+
					"[remote \"rgit\"]\n\turl = git://127.0.0.1:9/repo.git\n",
				f.Trap("envssh"), f.Trap("envproxy"), f.Trap("envext"))
		})(f)

		_, _ = f.Unhardened(f.Repo, nil, "fetch", "rext")
		_, _ = f.Unhardened(f.Repo, nil, "fetch", "rssh")
		_, _ = f.Unhardened(f.Repo, nil, "fetch", "rgit")
		f.RequireFired("unhardened remote fetches", "envext", "envssh", "envproxy")

		for _, rem := range []string{"rext", "rssh", "rgit"} {
			_, _ = r.Run(ctx, "git", []string{"-C", f.Repo, "fetch", rem}, execguard.Options{
				IsolatedHome: true,
				ExtraEnv:     execguard.GitIsolatedEnv(),
				RepoRoot:     f.Repo,
			})
		}
		f.RequireQuiet("GitIsolatedEnv remote fetches")
	})

	t.Run("core.worktree escaping repository is rejected without reading or writing outside", func(t *testing.T) {
		f := execguardtest.New(t)
		historyWithConfig("", nil)(f)
		outside := f.Path("outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		f.Write(outside, "secret.txt", "secret\n")
		f.AppendConfig(f.Repo, "[core]\n\tworktree = "+outside)

		out, _ := f.Unhardened(f.Repo, nil, "status", "--porcelain")
		requireContains(t, out, "secret.txt")

		for _, args := range [][]string{
			{"status", "--porcelain"},
			{"diff"},
			{"ls-files", "--others"},
			{"reset", "--hard"},
		} {
			if _, err := r.RunGit(ctx, f.Repo, args, execguard.Options{}); !errors.Is(err, execguard.ErrUnsafeGitArgs) {
				t.Fatalf("RunGit(%v) with escaping core.worktree = %v, want ErrUnsafeGitArgs", args, err)
			}
		}
		if _, err := os.Stat(filepath.Join(outside, "a.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("hardened reset --hard wrote a.txt into escaping core.worktree: %v", err)
		}
	})

	t.Run("submodule with in-repository relative core.worktree remains functional", func(t *testing.T) {
		f := execguardtest.New(t)
		f.Write(f.Repo, "a.txt", baseText)
		f.CommitAll(f.Repo, "base")
		sub := f.AddSubmodule(f.Repo, "sub", map[string]string{"f.txt": baseText}, "f.txt")

		res, err := r.RunGit(ctx, sub, []string{"status", "--porcelain"}, execguard.Options{})
		if err != nil {
			t.Fatalf("RunGit status in submodule failed: %v\n%s", err, res.Stderr)
		}
		requireEqual(t, "submodule status", string(res.Stdout), "")
	})
}

// historyWithConfig commits attributes and two versions of a.txt, then
// appends the configuration config returns. Attributes are committed before
// the hostile configuration exists, so building the fixture runs nothing.
func historyWithConfig(attributes string, config func(f *execguardtest.Fixture) string) func(f *execguardtest.Fixture) string {
	return func(f *execguardtest.Fixture) string {
		if attributes != "" {
			f.Write(f.Repo, ".gitattributes", attributes)
		}
		f.Write(f.Repo, "a.txt", baseText)
		f.CommitAll(f.Repo, "base")
		f.Write(f.Repo, "a.txt", changedText)
		f.CommitAll(f.Repo, "change")
		if config != nil {
			if text := config(f); text != "" {
				f.AppendConfig(f.Repo, text)
			}
		}
		return f.Repo
	}
}

func removeFile(rel string) func(t *testing.T, f *execguardtest.Fixture, dir string) {
	return func(t *testing.T, _ *execguardtest.Fixture, dir string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, rel)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func resetRestores(r *execguard.Runner) func(t *testing.T, f *execguardtest.Fixture, dir string) {
	return func(t *testing.T, f *execguardtest.Fixture, dir string) {
		t.Helper()
		if res, err := r.RunGit(context.Background(), dir, []string{"reset", "--hard", "--quiet"}, execguard.Options{}); err != nil {
			t.Fatalf("hardened reset --hard: %v\n%s", err, res.Stderr)
		}
		requireFile(t, filepath.Join(dir, "a.txt"), changedText)
	}
}

func requireContains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("output does not contain %q:\n%s", want, got)
	}
}

func requireEqual(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want the raw committed bytes %q", path, got, want)
	}
}

func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}
