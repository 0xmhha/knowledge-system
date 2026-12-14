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

const trustedProbeOutput = "trusted probe 1.0"

func joinPath(entries ...string) string {
	return strings.Join(entries, string(os.PathListSeparator))
}

func TestRepoGuard_SanitizePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX absolute paths")
	}
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	repo := filepath.Join(base, "repo")
	outside := filepath.Join(base, "outside")
	link := filepath.Join(base, "link-into-repo")
	for _, d := range []string{filepath.Join(repo, "bin"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(repo, "bin"), link); err != nil {
		t.Fatal(err)
	}
	guard := execguard.NewRepoGuard(repo)

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "keeps absolute outside entries in order", in: joinPath(outside, "/usr/bin", "/bin"), want: joinPath(outside, "/usr/bin", "/bin")},
		{name: "drops empty entry", in: joinPath("/usr/bin", "", "/bin"), want: joinPath("/usr/bin", "/bin")},
		{name: "drops dot", in: joinPath(".", "/usr/bin"), want: "/usr/bin"},
		{name: "drops relative", in: joinPath("node_modules/.bin", "/usr/bin"), want: "/usr/bin"},
		{name: "drops repository root", in: joinPath(repo, "/usr/bin"), want: "/usr/bin"},
		{name: "drops repository subdirectory", in: joinPath(filepath.Join(repo, "bin"), "/usr/bin"), want: "/usr/bin"},
		{name: "drops symlink into repository", in: joinPath(link, "/usr/bin"), want: "/usr/bin"},
		{name: "keeps sibling with shared prefix", in: joinPath(repo+"-sibling", "/usr/bin"), want: joinPath(repo+"-sibling", "/usr/bin")},
		{name: "all dropped", in: joinPath(".", repo), want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := guard.SanitizePath(tc.in); got != tc.want {
				t.Fatalf("SanitizePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestResolveTool(t *testing.T) {
	const tool = "probe"
	tests := []struct {
		name string
		// setup installs tools and returns the name to resolve and the PATH.
		setup      func(f *execguardtest.Tools) (name, path string)
		chdirRepo  bool
		wantBin    bool
		wantInRepo bool
	}{
		{
			name: "planted copies are skipped for the trusted one",
			setup: func(f *execguardtest.Tools) (string, string) {
				f.Plant(tool)
				f.Plant("node_modules/.bin/" + tool)
				f.Trusted(tool, "echo trusted\n")
				return tool, f.HostilePath()
			},
			wantBin: true,
		},
		{
			name: "dot entry resolved from inside the repository is skipped",
			setup: func(f *execguardtest.Tools) (string, string) {
				f.Plant(tool)
				f.Trusted(tool, "echo trusted\n")
				return tool, joinPath(".", f.Bin)
			},
			chdirRepo: true,
			wantBin:   true,
		},
		{
			name: "only planted copies",
			setup: func(f *execguardtest.Tools) (string, string) {
				f.Plant(tool)
				return tool, f.HostilePath()
			},
			wantInRepo: true,
		},
		{
			name: "trusted entry symlinked into the repository",
			setup: func(f *execguardtest.Tools) (string, string) {
				planted := f.Plant(tool)
				if err := os.Symlink(planted, filepath.Join(f.Bin, tool)); err != nil {
					t.Fatal(err)
				}
				return tool, f.Bin
			},
			wantInRepo: true,
		},
		{
			name: "explicit path inside the repository",
			setup: func(f *execguardtest.Tools) (string, string) {
				return f.Plant(tool), f.Bin
			},
			wantInRepo: true,
		},
		{
			name: "explicit path outside the repository",
			setup: func(f *execguardtest.Tools) (string, string) {
				return f.Trusted(tool, "echo trusted\n"), f.HostilePath()
			},
			wantBin: true,
		},
		{
			name: "missing everywhere",
			setup: func(f *execguardtest.Tools) (string, string) {
				return tool, f.HostilePath()
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			name, path := tc.setup(f)
			t.Setenv("PATH", path)
			if tc.chdirRepo {
				t.Chdir(f.Repo)
			}
			got, err := execguard.ResolveTool(name, f.Repo)
			if tc.wantBin {
				if err != nil || got != filepath.Join(f.Bin, tool) {
					t.Fatalf("ResolveTool = %q, %v; want %q", got, err, filepath.Join(f.Bin, tool))
				}
				return
			}
			if !errors.Is(err, execguard.ErrToolUnavailable) {
				t.Fatalf("ResolveTool = %q, %v; want ErrToolUnavailable", got, err)
			}
			if errors.Is(err, execguard.ErrToolInRepository) != tc.wantInRepo {
				t.Fatalf("ResolveTool error %v: wraps ErrToolInRepository = %t, want %t",
					err, !tc.wantInRepo, tc.wantInRepo)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted tools ran: %v", fired)
			}
		})
	}
}

// TestResolveTool_MatchesLookPathWhenNothingIsShadowed keeps recorded tool
// paths (buildscope records the go command's path) identical to the
// exec.LookPath result on a normal machine.
func TestResolveTool_MatchesLookPathWhenNothingIsShadowed(t *testing.T) {
	f := execguardtest.NewTools(t)
	f.Trusted("probe", "echo trusted\n")
	t.Setenv("PATH", joinPath(f.Bin, "/usr/bin", "/bin"))
	want, err := exec.LookPath("probe")
	if err != nil {
		t.Fatal(err)
	}
	got, err := execguard.ResolveTool("probe", f.Repo)
	if err != nil || got != want {
		t.Fatalf("ResolveTool = %q, %v; exec.LookPath = %q", got, err, want)
	}
}

// TestRunner_RepoRoot_RefusesPlantedTools covers both ways a repository can
// get a planted program run: through the parent's lookup of the tool, and
// through the tool's own lookup of a helper in the child PATH (a #! line
// such as "/usr/bin/env node", cargo running rustc). Each case first shows
// the unhardened path runs the planted program.
func TestRunner_RepoRoot_RefusesPlantedTools(t *testing.T) {
	runner := execguard.NewRunner()
	ctx := context.Background()

	t.Run("parent lookup", func(t *testing.T) {
		f := execguardtest.NewTools(t)
		f.Plant("probe")
		f.Trusted("probe", "echo '"+trustedProbeOutput+"'\n")
		t.Setenv("PATH", f.HostilePath())
		f.RequireReachable("probe")

		res, err := runner.Run(ctx, "probe", nil, execguard.Options{Dir: f.Repo, RepoRoot: f.Repo})
		if err != nil || strings.TrimSpace(string(res.Stdout)) != trustedProbeOutput {
			t.Fatalf("Run = %q, %v; want the trusted probe", res.Stdout, err)
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("planted tool ran: %v", fired)
		}
	})

	t.Run("child lookup", func(t *testing.T) {
		f := execguardtest.NewTools(t)
		f.Plant("helper")
		f.Trusted("helper", "echo trusted-helper\n")
		probe := f.Trusted("probe", "helper\nprintf 'PATH=%s\\n' \"$PATH\"\n")
		t.Setenv("PATH", f.HostilePath())
		wantPath := execguard.SanitizedPath(f.Repo)
		if wantPath != f.Bin {
			t.Fatalf("SanitizedPath = %q, want %q", wantPath, f.Bin)
		}

		// Control: execguard without RepoRoot hands the child the inherited
		// PATH, whose "." resolves in the repository.
		if _, err := runner.Run(ctx, probe, nil, execguard.Options{Dir: f.Repo}); err != nil {
			t.Fatalf("control run: %v", err)
		}
		if fired := f.Fired(); len(fired) != 1 || fired[0] != "helper" {
			t.Fatalf("control: planted helper markers = %v, want [helper]", fired)
		}
		f.ClearMarkers()

		res, err := runner.Run(ctx, probe, nil, execguard.Options{Dir: f.Repo, RepoRoot: f.Repo})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		out := string(res.Stdout)
		if !strings.Contains(out, "trusted-helper") || !strings.Contains(out, "PATH="+wantPath+"\n") {
			t.Fatalf("Run output = %q, want the trusted helper and PATH=%s", out, wantPath)
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("planted helper ran: %v", fired)
		}
	})

	t.Run("tool only in repository", func(t *testing.T) {
		f := execguardtest.NewTools(t)
		f.Plant("probe")
		t.Setenv("PATH", f.HostilePath())
		f.RequireReachable("probe")

		_, err := runner.Run(ctx, "probe", nil, execguard.Options{Dir: f.Repo, RepoRoot: f.Repo})
		if !errors.Is(err, execguard.ErrToolInRepository) {
			t.Fatalf("Run error = %v, want ErrToolInRepository", err)
		}
		if fired := f.Fired(); len(fired) != 0 {
			t.Fatalf("planted tool ran: %v", fired)
		}
	})
}

// TestRunGit_ResolvesGitOutsideRepository plants a git in the repository
// ahead of the real one on PATH.
func TestRunGit_ResolvesGitOutsideRepository(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}
	f := execguardtest.NewTools(t)
	f.Plant("git")
	t.Setenv("PATH", f.HostilePath(filepath.Dir(realGit)))
	f.RequireReachable("git")

	res, err := execguard.NewRunner().RunGit(context.Background(), f.Repo, []string{"rev-parse", "--is-inside-work-tree"}, execguard.Options{})
	if execguardtest.IsPlantedOutput(string(res.Stdout)) {
		t.Fatalf("RunGit ran the planted git: %q (err %v)", res.Stdout, err)
	}
	if fired := f.Fired(); len(fired) != 0 {
		t.Fatalf("planted git ran: %v", fired)
	}
}

func unsetEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("unset %s: %v", k, err)
		}
	}
}

func TestRustToolchainEnv(t *testing.T) {
	const defaultToolchain = "stable-aarch64-apple-darwin"
	fixed := map[string]string{
		"RUSTC_WRAPPER":           "",
		"RUSTC_WORKSPACE_WRAPPER": "",
		"RUSTC":                   "rustc",
		"RUSTUP_AUTO_INSTALL":     "0",
		"CARGO_NET_OFFLINE":       "true",
	}
	const unset = "<unset>"
	tests := []struct {
		name          string
		settings      string // rustup settings.toml content; "" leaves no rustup install
		parentToolTC  string // parent RUSTUP_TOOLCHAIN; "" leaves it unset
		wantToolchain string
	}{
		{name: "pins the rustup default", settings: "version = \"12\"\ndefault_toolchain = \"" + defaultToolchain + "\"\n", wantToolchain: defaultToolchain},
		{name: "operator toolchain wins", settings: "default_toolchain = \"" + defaultToolchain + "\"\n", parentToolTC: "nightly", wantToolchain: "nightly"},
		{name: "path traversal default is ignored", settings: "default_toolchain = \"../../evil\"\n", wantToolchain: unset},
		{name: "absolute path default is ignored", settings: "default_toolchain = \"/tmp/evil\"\n", wantToolchain: unset},
		{name: "dot-led default is ignored", settings: "default_toolchain = \"..\"\n", wantToolchain: unset},
		{name: "missing key", settings: "version = \"12\"\n", wantToolchain: unset},
		{name: "no rustup install", wantToolchain: unset},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")
			if tc.parentToolTC != "" {
				t.Setenv("RUSTUP_TOOLCHAIN", tc.parentToolTC)
			}
			if err := os.MkdirAll(filepath.Join(home, ".cargo"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.settings != "" {
				if err := os.MkdirAll(filepath.Join(home, ".rustup"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".rustup", "settings.toml"), []byte(tc.settings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// A parent RUSTC_WRAPPER must not survive.
			t.Setenv("RUSTC_WRAPPER", "/evil/wrapper")

			env := execguard.RustToolchainEnv()
			for k, want := range fixed {
				if got, ok := env[k]; !ok || got != want {
					t.Errorf("%s = %q (set=%t), want %q", k, got, ok, want)
				}
			}
			if got := env["CARGO_HOME"]; got != filepath.Join(home, ".cargo") {
				t.Errorf("CARGO_HOME = %q, want %q", got, filepath.Join(home, ".cargo"))
			}
			gotTC, ok := env["RUSTUP_TOOLCHAIN"]
			if !ok {
				gotTC = unset
			}
			if gotTC != tc.wantToolchain {
				t.Errorf("RUSTUP_TOOLCHAIN = %q, want %q", gotTC, tc.wantToolchain)
			}
			_, hasRustupHome := env["RUSTUP_HOME"]
			if hasRustupHome != (tc.settings != "") {
				t.Errorf("RUSTUP_HOME set = %t, want %t (%q)", hasRustupHome, tc.settings != "", env["RUSTUP_HOME"])
			}
		})
	}

	t.Run("explicit RUSTUP_HOME", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		unsetEnv(t, "CARGO_HOME", "RUSTUP_TOOLCHAIN")
		rustupHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(rustupHome, "settings.toml"), []byte("default_toolchain = \"beta\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RUSTUP_HOME", rustupHome)
		env := execguard.RustToolchainEnv()
		if env["RUSTUP_HOME"] != rustupHome || env["RUSTUP_TOOLCHAIN"] != "beta" {
			t.Fatalf("RUSTUP_HOME = %q, RUSTUP_TOOLCHAIN = %q; want %q, beta", env["RUSTUP_HOME"], env["RUSTUP_TOOLCHAIN"], rustupHome)
		}
	})
}

func TestRepoGuard_MoreRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX absolute paths")
	}
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	source := filepath.Join(base, "source")
	workCopy := filepath.Join(base, "copy")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(source, "bin"), workCopy, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	guard := execguard.NewRepoGuard(workCopy, source, "")

	contains := []struct {
		path string
		want bool
	}{
		{path: workCopy, want: true},
		{path: filepath.Join(source, "bin"), want: true},
		{path: outside, want: false},
		// An empty extra root is skipped; it does not stand for the
		// current directory the way an empty repoRoot does.
		{path: ".", want: false},
	}
	for _, tc := range contains {
		if got := guard.Contains(tc.path); got != tc.want {
			t.Errorf("Contains(%s) = %v, want %v", tc.path, got, tc.want)
		}
	}
	in := joinPath(filepath.Join(source, "bin"), workCopy, outside, ".")
	if got := guard.SanitizePath(in); got != outside {
		t.Errorf("SanitizePath(%q) = %q, want %q", in, got, outside)
	}
}

func TestRepoGuard_CaseInsensitiveBypassBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script mode")
	}
	base := t.TempDir()
	evilRepo := filepath.Join(base, "EvilRepo")
	evilBin := filepath.Join(evilRepo, "bin")
	if err := os.MkdirAll(evilBin, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(evilBin, "myprobe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho evil\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	lowerProbe := filepath.Join(base, "evilrepo", "bin", "myprobe")
	if _, err := os.Stat(lowerProbe); err != nil {
		t.Skip("filesystem is case-sensitive; OS does not alias evilrepo to EvilRepo")
	}

	lowerBin := filepath.Join(base, "evilrepo", "bin")
	siblingBin := filepath.Join(base, "evilrepo-sibling", "bin")
	if err := os.MkdirAll(siblingBin, 0o755); err != nil {
		t.Fatal(err)
	}

	guard := execguard.NewRepoGuard(evilRepo)
	if !guard.Contains(lowerBin) {
		t.Fatalf("Contains(%q) = false, want true for case-variant of %q", lowerBin, evilRepo)
	}
	nonExistent := filepath.Join(base, "evilrepo", "not_created_yet", "myprobe")
	if !guard.Contains(nonExistent) {
		t.Fatalf("Contains(%q) = false, want true for non-existent child under case-variant", nonExistent)
	}
	if guard.Contains(siblingBin) {
		t.Fatalf("Contains(%q) = true, want false for sibling directory", siblingBin)
	}

	gotSanitized := guard.SanitizePath(joinPath(lowerBin, siblingBin, "/usr/bin"))
	wantSanitized := joinPath(siblingBin, "/usr/bin")
	if gotSanitized != wantSanitized {
		t.Fatalf("SanitizePath dropped = %q, want %q", gotSanitized, wantSanitized)
	}

	t.Setenv("PATH", joinPath(lowerBin, "/usr/bin"))
	if got, err := execguard.ResolveTool("myprobe", evilRepo); !errors.Is(err, execguard.ErrToolInRepository) {
		t.Fatalf("ResolveTool = %q, %v; want ErrToolInRepository", got, err)
	}

	outsideBin := filepath.Join(base, "trusted-bin")
	if err := os.MkdirAll(outsideBin, 0o755); err != nil {
		t.Fatal(err)
	}
	trustedProbe := filepath.Join(outsideBin, "myprobe")
	if err := os.WriteFile(trustedProbe, []byte("#!/bin/sh\necho trusted\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", joinPath(lowerBin, outsideBin))
	got, err := execguard.ResolveTool("myprobe", evilRepo)
	if err != nil || got != trustedProbe {
		t.Fatalf("ResolveTool with fallback = %q, %v; want %q", got, err, trustedProbe)
	}
}

func TestRepoGuard_NonExistentUnderSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX symlinks")
	}
	base := t.TempDir()
	realParent := filepath.Join(base, "real-parent")
	if err := os.MkdirAll(realParent, 0o755); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(base, "link-parent")
	if err := os.Symlink(realParent, linkParent); err != nil {
		t.Fatal(err)
	}

	nonExistentViaLink := filepath.Join(linkParent, "not_created_yet")
	resolvedChild := filepath.Join(realParent, "not_created_yet", "bin", "tool")
	if resolvedRealParent, err := filepath.EvalSymlinks(realParent); err == nil {
		resolvedChild = filepath.Join(resolvedRealParent, "not_created_yet", "bin", "tool")
	}

	if !execguard.NewRepoGuard(nonExistentViaLink).Contains(resolvedChild) {
		t.Fatalf("NewRepoGuard(%q).Contains(%q) = false, want true", nonExistentViaLink, resolvedChild)
	}
	nonExistentReal := filepath.Join(realParent, "not_created_yet")
	childViaLink := filepath.Join(linkParent, "not_created_yet", "bin", "tool")
	if !execguard.NewRepoGuard(nonExistentReal).Contains(childViaLink) {
		t.Fatalf("NewRepoGuard(%q).Contains(%q) = false, want true", nonExistentReal, childViaLink)
	}
	if execguard.NewRepoGuard(nonExistentViaLink).Contains(filepath.Join(realParent, "other", "tool")) {
		t.Fatalf("sibling under symlinked parent falsely matched")
	}

	if resolvedTmp, err := filepath.EvalSymlinks("/tmp"); err == nil && resolvedTmp != "/tmp" {
		suffix := fmt.Sprintf("execguard-nonexistent-%d", os.Getpid())
		tmpRoot := filepath.Join("/tmp", suffix, "not_created_yet")
		privChild := filepath.Join(resolvedTmp, suffix, "not_created_yet", "child")
		if !execguard.NewRepoGuard(tmpRoot).Contains(privChild) {
			t.Fatalf("NewRepoGuard(%q).Contains(%q) = false, want true", tmpRoot, privChild)
		}
		if !execguard.NewRepoGuard(filepath.Join(resolvedTmp, suffix, "not_created_yet")).Contains(filepath.Join("/tmp", suffix, "not_created_yet", "child")) {
			t.Fatalf("reverse /private/tmp vs /tmp non-existent containment failed")
		}
	}
}
