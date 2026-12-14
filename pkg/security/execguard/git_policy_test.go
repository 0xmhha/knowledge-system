package execguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestPrepareGit_ArgumentPolicy(t *testing.T) {
	if _, err := exec.LookPath(gitBinary); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	cases := []struct {
		name     string
		args     []string
		wantArgs []string // expected argv after "-C <repo>"
		wantErr  bool
	}{
		{name: "log gets diff-driver guards", args: []string{"log", "-p", "-n1"},
			wantArgs: []string{"log", "--no-ext-diff", "--no-textconv", "--submodule=short", "-p", "-n1"}},
		{name: "reflog gets diff-driver guards", args: []string{"reflog", "--all", "--pretty=%H"},
			wantArgs: []string{"reflog", "--no-ext-diff", "--no-textconv", "--submodule=short", "--all", "--pretty=%H"}},
		{name: "status ignores submodule worktrees", args: []string{"status", "--porcelain"},
			wantArgs: []string{"status", "--ignore-submodules=dirty", "--porcelain"}},
		{name: "reset does not recurse", args: []string{"reset", "--hard"},
			wantArgs: []string{"reset", "--no-recurse-submodules", "--hard"}},
		{name: "read-only plumbing is unchanged", args: []string{"rev-parse", "HEAD"},
			wantArgs: []string{"rev-parse", "HEAD"}},
		{name: "config set value is allowed", args: []string{"config", "core.logAllRefUpdates", "always"},
			wantArgs: []string{"config", "core.logAllRefUpdates", "always"}},
		{name: "config --get-regexp edit is allowed", args: []string{"config", "--get-regexp", "edit"},
			wantArgs: []string{"config", "--get-regexp", "edit"}},
		{name: "pathspec after -- is not an option", args: []string{"log", "--", "--textconv"},
			wantArgs: []string{"log", "--no-ext-diff", "--no-textconv", "--submodule=short", "--", "--textconv"}},
		{name: "worktree add without checkout", args: []string{"worktree", "add", "--no-checkout", "--detach", "p", "HEAD"},
			wantArgs: []string{"worktree", "add", "--no-checkout", "--detach", "p", "HEAD"}},
		{name: "empty", args: nil, wantErr: true},
		{name: "global option first", args: []string{"-c", "core.pager=x", "log"}, wantErr: true},
		{name: "unreviewed subcommand", args: []string{"blame", "a.txt"}, wantErr: true},
		{name: "cat-file can run filters", args: []string{"cat-file", "--filters", "HEAD:a"}, wantErr: true},
		{name: "textconv re-enabled", args: []string{"log", "-p", "--textconv"}, wantErr: true},
		{name: "reflog textconv re-enabled", args: []string{"reflog", "-p", "--textconv"}, wantErr: true},
		{name: "external diff re-enabled", args: []string{"diff", "--ext-diff"}, wantErr: true},
		{name: "submodule recursion", args: []string{"checkout", "--recurse-submodules", "HEAD"}, wantErr: true},
		{name: "submodule recursion with value", args: []string{"fetch", "--recurse-submodules=yes", "x"}, wantErr: true},
		{name: "submodule diff", args: []string{"show", "--submodule=diff"}, wantErr: true},
		{name: "status ignore-submodules=none", args: []string{"status", "--ignore-submodules=none"}, wantErr: true},
		{name: "status ignore-submodules bare", args: []string{"status", "--ignore-submodules"}, wantErr: true},
		{name: "status no-ignore-submodules", args: []string{"status", "--no-ignore-submodules"}, wantErr: true},
		{name: "config -e", args: []string{"config", "-e"}, wantErr: true},
		{name: "config --edit", args: []string{"config", "--edit"}, wantErr: true},
		{name: "config --edit=true", args: []string{"config", "--edit=true"}, wantErr: true},
		{name: "config bundled -ze", args: []string{"config", "-ze"}, wantErr: true},
		{name: "config edit subcommand", args: []string{"config", "edit"}, wantErr: true},
		{name: "config --local edit subcommand", args: []string{"config", "--local", "edit"}, wantErr: true},
		{name: "worktree add with checkout", args: []string{"worktree", "add", "--detach", "p", "HEAD"}, wantErr: true},
		{name: "worktree remove without force", args: []string{"worktree", "remove", "p"}, wantErr: true},
		{name: "worktree move", args: []string{"worktree", "move", "a", "b"}, wantErr: true},
	}
	r := NewRunner()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := r.PrepareGit(context.Background(), repo, tc.args)
			if tc.wantErr {
				if !errors.Is(err, ErrUnsafeGitArgs) {
					t.Fatalf("PrepareGit(%v) error = %v, want ErrUnsafeGitArgs", tc.args, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareGit(%v): %v", tc.args, err)
			}
			want := slices.Concat([]string{"--no-pager", "-C", repo}, tc.wantArgs)
			if !slices.Equal(inv.Args, want) {
				t.Fatalf("args = %q, want %q", inv.Args, want)
			}
			requireHardenedEnv(t, inv.Env)
		})
	}
	if _, err := r.PrepareGit(context.Background(), " ", []string{"status"}); !errors.Is(err, ErrUnsafeGitArgs) {
		t.Fatalf("empty repository directory accepted: %v", err)
	}
}

func TestPrepareGit_NeutralizesRepositoryFilterDrivers(t *testing.T) {
	if _, err := exec.LookPath(gitBinary); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	r := NewRunner()
	if res, err := r.Run(context.Background(), gitBinary, []string{"init", "-q", repo}, Options{IsolatedHome: true, ExtraEnv: GitIsolatedEnv()}); err != nil {
		t.Fatalf("git init: %v %s", err, res.Stderr)
	}
	cfg := "\n[filter \"lfs\"]\n\tsmudge = x\n[filter \"Mixed.Case v2\"]\n\tprocess = y\n[diff \"d\"]\n\ttextconv = z\n"
	appendFile(t, repo+"/.git/config", cfg)

	inv, err := r.PrepareGit(context.Background(), repo, []string{"status"})
	if err != nil {
		t.Fatal(err)
	}
	got := configPairs(t, inv.Env)
	for _, driver := range []string{"lfs", "Mixed.Case v2"} {
		for _, key := range []string{"clean", "smudge", "process"} {
			requirePair(t, got, "filter."+driver+"."+key, "")
		}
		requirePair(t, got, "filter."+driver+".required", "false")
	}

	// A read-only subcommand does not pay for the inventory.
	inv, err = r.PrepareGit(context.Background(), repo, []string{"rev-parse", "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	for key := range configPairs(t, inv.Env) {
		if strings.HasPrefix(key, "filter.") {
			t.Fatalf("rev-parse carries a driver override %q", key)
		}
	}

	// Trusted overrides come last and win.
	inv, err = r.PrepareGit(context.Background(), repo, []string{"fetch", "x"}, GitConfig{Key: "protocol.file.allow", Value: "always"})
	if err != nil {
		t.Fatal(err)
	}
	if v := lastValue(t, inv.Env, "protocol.file.allow"); v != "always" {
		t.Fatalf("trusted override lost: protocol.file.allow = %q", v)
	}
	if v := inv.Env["GIT_ALLOW_PROTOCOL"]; v != "file" {
		t.Fatalf("GIT_ALLOW_PROTOCOL = %q, want %q", v, "file")
	}

	// Without trusted protocol overrides, GIT_ALLOW_PROTOCOL blocks all transports.
	inv, err = r.PrepareGit(context.Background(), repo, []string{"fetch", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := inv.Env["GIT_ALLOW_PROTOCOL"]; !ok || v != "" {
		t.Fatalf("GIT_ALLOW_PROTOCOL = %q (ok=%v), want empty string", v, ok)
	}
}

func TestPrepareGit_RefusesUnboundedDriverInventory(t *testing.T) {
	if _, err := exec.LookPath(gitBinary); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	r := NewRunner()
	if res, err := r.Run(context.Background(), gitBinary, []string{"init", "-q", repo}, Options{IsolatedHome: true, ExtraEnv: GitIsolatedEnv()}); err != nil {
		t.Fatalf("git init: %v %s", err, res.Stderr)
	}
	var cfg strings.Builder
	for i := 0; i <= maxGitFilterDrivers; i++ {
		fmt.Fprintf(&cfg, "[filter \"d%d\"]\n\tsmudge = x\n", i)
	}
	appendFile(t, repo+"/.git/config", cfg.String())
	if _, err := r.PrepareGit(context.Background(), repo, []string{"status"}); !errors.Is(err, ErrUnsafeGitArgs) {
		t.Fatalf("driver inventory above the limit accepted: %v", err)
	}
}

func TestParseFilterDriverNames(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want []string
	}{
		{name: "none", out: "", want: []string{}},
		{name: "dedupe and sort", out: "filter.b.smudge\x00filter.a.clean\x00filter.b.process\x00", want: []string{"a", "b"}},
		{name: "dotted and spaced names keep their bytes", out: "filter.Evil.V2 x.smudge\x00", want: []string{"Evil.V2 x"}},
		{name: "no subsection is not a driver", out: "filter.smudge\x00", want: []string{}},
		{name: "empty driver name is a driver", out: "filter..clean\x00filter..smudge\x00filter.a.clean\x00", want: []string{"", "a"}},
		{name: "other sections ignored", out: "diff.x.textconv\x00core.fsmonitor\x00", want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFilterDriverNames([]byte(tc.out))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("drivers = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGitIsolatedEnv_Contract(t *testing.T) {
	env := GitIsolatedEnv()
	requireHardenedEnv(t, env)
	if _, ok := configPairs(t, env)["protocol.allow"]; ok {
		t.Fatal("GitIsolatedEnv must not block every protocol: go commands share it")
	}
}

func TestParseRepoConfigInventoryAndAllowedProtocols(t *testing.T) {
	raw := []byte("filter.evil.smudge\nx\x00core.worktree\n../wt\x00filter..clean\ny\x00")
	drivers, worktrees, err := parseRepoConfigInventory(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(drivers, []string{"", "evil"}) {
		t.Fatalf("drivers = %q, want [\"\" evil]", drivers)
	}
	if !slices.Equal(worktrees, []string{"../wt"}) {
		t.Fatalf("worktrees = %q, want [../wt]", worktrees)
	}

	// Valueless core.worktree is recorded as empty and rejected by verifyWorktreesWithinRepo.
	_, wtEmpty, err := parseRepoConfigInventory([]byte("core.worktree\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(wtEmpty, []string{""}) {
		t.Fatalf("wtEmpty = %q, want [\"\"]", wtEmpty)
	}

	// allowedGitProtocols ignores protocol.allow and honors last-write-wins per scheme.
	got := allowedGitProtocols([]GitConfig{
		{Key: "protocol.allow", Value: "always"},
		{Key: "protocol.file.allow", Value: "always"},
		{Key: "protocol.https.allow", Value: "always"},
		{Key: "protocol.https.allow", Value: "never"},
	})
	if got != "file" {
		t.Fatalf("allowedGitProtocols = %q, want %q", got, "file")
	}
}

// requireHardenedEnv checks the invariants every git child relies on.
func requireHardenedEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_NO_LAZY_FETCH": "1",
		"GIT_PAGER": "cat", "GIT_OPTIONAL_LOCKS": "0", "GIT_TERMINAL_PROMPT": "0",
		"GIT_SSH_COMMAND": "false", "GIT_SSH": "false", "GIT_PROXY_COMMAND": "false",
		"GIT_ASKPASS": "", "SSH_ASKPASS": "", "GIT_EDITOR": "false",
	} {
		got, ok := env[k]
		if !ok || got != v {
			t.Fatalf("%s = %q (set=%v), want %q", k, got, ok, v)
		}
	}
	pairs := configPairs(t, env)
	for _, kv := range gitHardeningConfig {
		requirePair(t, pairs, kv.Key, kv.Value)
	}
}

func configPairs(t *testing.T, env map[string]string) map[string]string {
	t.Helper()
	n, err := strconv.Atoi(env[gitConfigCountKey])
	if err != nil {
		t.Fatalf("GIT_CONFIG_COUNT = %q", env[gitConfigCountKey])
	}
	pairs := make(map[string]string, n)
	for i := range n {
		key, ok := env[gitConfigKeyPrefix+strconv.Itoa(i)]
		if !ok {
			t.Fatalf("GIT_CONFIG_KEY_%d missing", i)
		}
		pairs[key] = env[gitConfigValPrefix+strconv.Itoa(i)]
	}
	return pairs
}

func lastValue(t *testing.T, env map[string]string, key string) string {
	t.Helper()
	return configPairs(t, env)[key]
}

func requirePair(t *testing.T, pairs map[string]string, key, want string) {
	t.Helper()
	got, ok := pairs[key]
	if !ok || got != want {
		t.Fatalf("config %s = %q (set=%v), want %q", key, got, ok, want)
	}
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.WriteString(text)
	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatal(err)
	}
}
