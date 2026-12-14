package setupcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/setup"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func TestRollbackHelpShowsForwardedSetupFlags(t *testing.T) {
	cmd := NewRollbackCmd()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "--config") || !strings.Contains(output.String(), "--out") {
		t.Fatalf("rollback help omitted accepted flags: %s", output.String())
	}
}

// gitOutput is a test helper wrapping gitOutputContext with a background context.
func gitOutput(dir string, args ...string) (string, error) {
	return gitOutputContext(context.Background(), dir, args...)
}

// gitRepo creates a committed single-file git repository and returns its
// path and HEAD commit hash.
func gitRepo(t *testing.T) (dir, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("`git` not in PATH")
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "x"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, head
}

func TestResolveAutoVersion(t *testing.T) {
	src, head := gitRepo(t)
	ctx := context.Background()

	// Without a filelist config the name is the commit prefix alone.
	v, err := resolveAutoVersionContext(ctx, "", src, "", "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if v != head[:8] {
		t.Errorf("version = %q, want %q", v, head[:8])
	}

	// With a filelist config the config hash is appended.
	cfg := filepath.Join(t.TempDir(), "filelist.yaml")
	body := []byte("build_roots: [./cmd/app]\n")
	if err := os.WriteFile(cfg, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	want := head[:8] + "-" + hex.EncodeToString(sum[:])[:8]
	if v, err = resolveAutoVersionContext(ctx, "", src, cfg, ""); err != nil {
		t.Fatalf("resolve with config: %v", err)
	}
	if v != want {
		t.Errorf("version = %q, want %q", v, want)
	}
	corpus := t.TempDir()
	corpusManifest := []byte(`{"schema_version":1,"snapshot":{"commit":"example"}}`)
	if err := os.WriteFile(filepath.Join(corpus, "manifest.json"), corpusManifest, 0600); err != nil {
		t.Fatal(err)
	}
	corpusHash := sha256.Sum256(corpusManifest)
	if v, err = resolveAutoVersionContext(ctx, "", src, "", corpus); err != nil || v != head[:8]+"-s"+hex.EncodeToString(corpusHash[:])[:8] {
		t.Fatalf("semantic corpus omitted from version identity: %q, %v", v, err)
	}

	// An existing version directory under out is refused.
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, want), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAutoVersionContext(ctx, out, src, cfg, ""); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing version dir not refused: %v", err)
	}

	// CKV indexes eligible untracked files, so commit-named versions must
	// reject them rather than aliasing different bytes at the same HEAD.
	if err := os.WriteFile(filepath.Join(src, "untracked.go"), []byte("package fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAutoVersionContext(ctx, "", src, "", ""); err == nil || !strings.Contains(err.Error(), "tracked or untracked") {
		t.Errorf("untracked indexable source was accepted: %v", err)
	}
	if err := runSetup([]string{"--src", src, "--out", t.TempDir(), "--version", "named"}); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Errorf("explicit version indexed an untracked source: %v", err)
	}
	if err := runSetup([]string{"--src", src, "--out", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Errorf("unversioned setup indexed an untracked source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAutoVersionContext(ctx, "", src, "", ""); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Errorf("dirty tracked tree not refused: %v", err)
	}

	// A non-repo src fails closed.
	if _, err := resolveAutoVersionContext(ctx, "", t.TempDir(), "", ""); err == nil {
		t.Error("non-git src not refused")
	}
	if _, err := resolveAutoVersionContext(ctx, "", "", "", ""); err == nil {
		t.Error("empty src not refused")
	}
}

func TestResolveAutoVersionRejectsGitIgnoredIndexableSource(t *testing.T) {
	src, _ := gitRepo(t)
	if err := os.WriteFile(filepath.Join(src, ".gitignore"), []byte("*.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", src, "add", ".gitignore")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	cmd = exec.Command("git", "-C", src, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit", "-qm", "ignore")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(src, "ignored.go"), []byte("package fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, err := gitOutput(src, "status", "--porcelain")
	if err != nil || status != "" {
		t.Fatalf("ignored fixture not clean in Git: %q, %v", status, err)
	}
	if _, err := resolveAutoVersionContext(context.Background(), "", src, "", ""); err == nil || !strings.Contains(err.Error(), "Git-ignored") {
		t.Fatalf("Git-ignored Go source accepted under commit version: %v", err)
	}
}

func TestVersionedSetupRefusesSkipVectorBeforeCapture(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "dataset")
	for _, args := range [][]string{
		{"--src", src, "--out", out, "--version", "g1", "--skip-vector"},
		{"--src", src, "--out", out, "--version", "g1", "--skip-vector", "--project-id", "p-0123456789abcdef0123456789abcdef"},
	} {
		err := runSetup(args)
		if err == nil || !strings.Contains(err.Error(), "skip_vector_unversioned") {
			t.Fatalf("runSetup(%v) = %v, want skip_vector_unversioned", args, err)
		}
	}
	// Refused before anything is written: no dataset or version directory.
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("refused setup left %s behind: %v", out, err)
	}
}

func TestSetupV2FlagsAndValidation(t *testing.T) {
	src, _ := gitRepo(t)
	out := filepath.Join(t.TempDir(), "v2-ds")

	// Invalid --engine is rejected before touching out.
	if err := runSetup([]string{
		"--engine", "v99",
		"--src", src,
		"--out", out,
	}); err == nil || !strings.Contains(err.Error(), "invalid engine") {
		t.Fatalf("expected invalid engine error, got %v", err)
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("invalid engine should not create %s", out)
	}

	// Negative --max-git-commits is rejected.
	if err := runSetup([]string{
		"--engine", "v2",
		"--max-git-commits", "-5",
		"--src", src,
		"--out", out,
	}); err == nil || !strings.Contains(err.Error(), "max-git-commits") {
		t.Fatalf("expected negative max-git-commits error, got %v", err)
	}

	// Config file with invalid engine fails closed.
	badCfg := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badCfg, []byte("engine: v99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{"--config", badCfg}); err == nil || !strings.Contains(err.Error(), "invalid engine") {
		t.Fatalf("expected invalid engine config error, got %v", err)
	}

	// Valid v2 config with versioned --skip-vector is refused before capture.
	cfgPath := filepath.Join(t.TempDir(), "setup.yaml")
	cfgYAML := "engine: v2\nsrc: " + src + "\nout: " + out + "\nembedder: hash\nmax_git_commits: 25\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{"--config", cfgPath, "--version", "v1", "--skip-vector"}); err == nil || !strings.Contains(err.Error(), "skip_vector_unversioned") {
		t.Fatalf("expected skip_vector_unversioned for v2 config, got %v", err)
	}
}

// TestSetupRejectsRemovedV1EngineBeforeWork pins the fail-fast contract: an
// explicit v1 selection, from the flag or from setup.yaml, is refused before
// any source capture or output directory exists, and is never mapped to v2.
func TestSetupRejectsRemovedV1EngineBeforeWork(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "dataset")
	cfgDir := t.TempDir()
	v1Config := filepath.Join(cfgDir, "v1.yaml")
	v2Config := filepath.Join(cfgDir, "v2.yaml")
	for path, engine := range map[string]string{v1Config: "v1", v2Config: "v2"} {
		body := "engine: " + engine + "\nsrc: " + src + "\nout: " + out + "\nembedder: hash\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, args := range map[string][]string{
		"flag":                {"--engine", "v1", "--src", src, "--out", out, "--embedder", "hash"},
		"flag versioned":      {"--engine", "V1", "--src", src, "--out", out, "--embedder", "hash", "--version", "g1"},
		"config":              {"--config", v1Config},
		"flag over v2 config": {"--config", v2Config, "--engine", "v1"},
	} {
		err := runSetup(args)
		if !errors.Is(err, setup.ErrEngineRemoved) || !strings.Contains(err.Error(), "engine_removed") {
			t.Fatalf("%s: runSetup = %v, want engine_removed", name, err)
		}
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("refused setup left %s behind: %v", out, err)
	}
	// v1-only build target options are refused the same way.
	err := runSetup([]string{"--src", src, "--out", out, "--embedder", "hash",
		"--filelist", filepath.Join(src, "filelist.yaml"), "--build-goos", "linux"})
	if err == nil || !strings.Contains(err.Error(), "build tags only") {
		t.Fatalf("--build-goos = %v, want rejection", err)
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("refused setup left %s behind: %v", out, err)
	}
}

func TestSetupCLI_CanonicalizesRelativeSrcAtParseTime(t *testing.T) {
	parent := t.TempDir()
	if real, err := filepath.EvalSymlinks(parent); err == nil {
		parent = real
	}
	repoDir := filepath.Join(parent, "relrepo")
	cfgDir := filepath.Join(parent, "cfg")
	for _, dir := range []string{repoDir, cfgDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(cfgDir, "setup.yaml")
	if err := os.WriteFile(cfgPath, []byte("engine: v2\nsrc: ../relrepo\nout: ../dataset\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(parent)

	parsedFlag, err := parseSetupCLIOptions([]string{"--src", "./relrepo", "--out", filepath.Join(parent, "out")})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions flag: %v", err)
	}
	if !filepath.IsAbs(parsedFlag.opts.Src) || parsedFlag.opts.Src != repoDir {
		t.Fatalf("flag --src = %q, want %q", parsedFlag.opts.Src, repoDir)
	}

	parsedConfig, err := parseSetupCLIOptions([]string{"--config", "./cfg/setup.yaml"})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions config: %v", err)
	}
	if !filepath.IsAbs(parsedConfig.opts.Src) || parsedConfig.opts.Src != repoDir {
		t.Fatalf("config src = %q, want %q", parsedConfig.opts.Src, repoDir)
	}

	parsedUnset, err := parseSetupCLIOptions([]string{"--rollback", "v1", "--out", filepath.Join(parent, "out")})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions unset: %v", err)
	}
	if parsedUnset.opts.Src != "" {
		t.Fatalf("unset --src = %q, want empty", parsedUnset.opts.Src)
	}
}

func TestSetupCLI_RelativeSrcBlocksPlantedGitAfterChdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("planted shell scripts are POSIX")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not available")
	}

	parent := t.TempDir()
	if real, err := filepath.EvalSymlinks(parent); err == nil {
		parent = real
	}
	repoDir := filepath.Join(parent, "relrepo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x"},
	} {
		cmd := exec.Command(realGit, args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	if _, err := gitOutput(repoDir, "rev-parse", "HEAD"); err != nil {
		t.Fatal(err)
	}

	// Plant a hostile git inside the repo's committed tools/ directory and commit it
	// so the repository stays clean for committedSourceCommitContext.
	marker := filepath.Join(t.TempDir(), "planted-git.fired")
	toolsDir := filepath.Join(repoDir, "tools")
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "git"), []byte("#!/bin/sh\n: > "+marker+"\necho planted git\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "tools/git"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "tools"},
	} {
		cmd := exec.Command(realGit, args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	wantHead, err := gitOutput(repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(parent)
	parsed, err := parseSetupCLIOptions([]string{"--src", "./relrepo", "--out", filepath.Join(parent, "out")})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions: %v", err)
	}
	if parsed.opts.Src != repoDir {
		t.Fatalf("parsed.opts.Src = %q, want %q", parsed.opts.Src, repoDir)
	}

	// Move cwd elsewhere before exercising execguard and setup git helpers.
	otherDir := t.TempDir()
	t.Chdir(otherDir)
	t.Setenv("PATH", strings.Join([]string{".", toolsDir, filepath.Dir(realGit)}, string(os.PathListSeparator)))

	// Unhardened control: LookPath finds planted git in toolsDir.
	if lp, lookErr := exec.LookPath("git"); lookErr != nil || lp != filepath.Join(toolsDir, "git") {
		t.Fatalf("control LookPath(git) = (%q, %v), want %q", lp, lookErr, filepath.Join(toolsDir, "git"))
	}

	gotHead, err := committedSourceCommitContext(context.Background(), parsed.opts.Src)
	if err != nil || gotHead != wantHead {
		t.Fatalf("committedSourceCommitContext = (%q, %v), want %q", gotHead, err, wantHead)
	}
	// Using parsed.opts.Src as an untrusted root while running in otherDir still
	// blocks the planted git inside relrepo even though cwd moved.
	res, err := setupGitRunner.RunGit(execguard.WithUntrustedRoots(context.Background(), parsed.opts.Src), otherDir, []string{"rev-parse", "--is-inside-work-tree"}, execguard.Options{})
	if err == nil || !strings.Contains(string(res.Stderr), "not a git repository") {
		t.Fatalf("RunGit in non-git dir = (%q, %v), want real git error", res.Stderr, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("planted git executed when canonicalized --src was guarded")
	}
}

func TestSetupRefusesLegacyV1DatasetWithRebuildGuidance(t *testing.T) {
	src, _ := gitRepo(t)

	writeV1Manifests := func(dir string) {
		t.Helper()
		for _, sub := range []string{"graph", "vector"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, sub, "manifest.json"), []byte(`{"src_commit":"abc"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Flat legacy v1 dataset directory (no graph_v2.db / v2-manifest.json) is refused
	// with actionable rebuild guidance for both unversioned and --version builds.
	flatV1 := t.TempDir()
	writeV1Manifests(flatV1)
	for _, args := range [][]string{
		{"--src", src, "--out", flatV1, "--embedder", "hash"},
		{"--src", src, "--out", flatV1, "--version", "v2", "--embedder", "hash"},
	} {
		err := runSetup(args)
		if err == nil {
			t.Fatalf("runSetup(%v) succeeded on flat legacy v1 dataset, want refusal", args)
		}
		for _, want := range []string{"requires_v2", "graph_v2.db", "v2-manifest.json", "v1 dataset digests are retired", "fresh --out", "cks setup"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("runSetup(%v) error %q missing %q", args, err.Error(), want)
			}
		}
	}

	// 2. Blue-green legacy v1 dataset root (current -> v1) is refused for unversioned setup.
	bgV1 := t.TempDir()
	writeV1Manifests(filepath.Join(bgV1, "v1"))
	if err := os.Symlink("v1", filepath.Join(bgV1, "current")); err != nil {
		t.Fatal(err)
	}
	err := runSetup([]string{"--src", src, "--out", bgV1, "--embedder", "hash"})
	if err == nil {
		t.Fatal("unversioned runSetup succeeded on legacy v1 current target, want refusal")
	}
	for _, want := range []string{"requires_v2", "v1 dataset digests are retired", "fresh --out", "cks setup"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("blue-green legacy unversioned error %q missing %q", err.Error(), want)
		}
	}

	// 3. Explicit --engine v1 also includes rebuild guidance.
	err = runSetup([]string{"--engine", "v1", "--src", src, "--out", t.TempDir(), "--embedder", "hash"})
	if err == nil || !strings.Contains(err.Error(), "fresh --out") || !strings.Contains(err.Error(), "v1 dataset digests are retired") {
		t.Fatalf("--engine v1 error %q missing rebuild guidance", err)
	}

	// 4. False-positive controls: a v2 directory, a fresh --out directory, and
	// --rollback / --version against a blue-green root must not trigger v1 refusal.
	v2Dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(v2Dir, setup.V2DBFilename), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyV1DatasetTarget(v2Dir, "", ""); err != nil {
		t.Fatalf("v2 directory wrongly refused as legacy v1: %v", err)
	}
	if err := checkLegacyV1DatasetTarget(bgV1, "v2", ""); err != nil {
		t.Fatalf("blue-green --version v2 wrongly refused: %v", err)
	}
	if err := checkLegacyV1DatasetTarget(bgV1, "", "v1"); err != nil {
		t.Fatalf("blue-green --rollback v1 wrongly refused: %v", err)
	}
}

func TestSetupGraphBinHelpAndV2Planning(t *testing.T) {
	fs, _ := newSetupFlagSet()
	flag := fs.Lookup("graph-bin")
	if flag == nil {
		t.Fatal("missing --graph-bin flag")
	}
	for _, want := range []string{"engine-ckg", "digest", "backward-compatible", "dataset IDs", "not executed"} {
		if !strings.Contains(flag.Usage, want) {
			t.Fatalf("--graph-bin usage %q missing %q", flag.Usage, want)
		}
	}
	if !strings.Contains(fs.FlagUsages(), "--graph-bin") || !strings.Contains(fs.FlagUsages(), "engine-ckg") {
		t.Fatalf("FlagUsages missing --graph-bin engine-ckg documentation:\n%s", fs.FlagUsages())
	}

	// Changing --graph-bin must not break or alter v2 build planning steps.
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "v2-ds")
	p1, err := parseSetupCLIOptions([]string{"--src", src, "--out", out, "--cks-bin", "/bin/cks", "--graph-bin", "/opt/bin/ckg-a"})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions #1: %v", err)
	}
	p2, err := parseSetupCLIOptions([]string{"--src", src, "--out", out, "--cks-bin", "/bin/cks", "--graph-bin", "/nonexistent/ckg-b"})
	if err != nil {
		t.Fatalf("parseSetupCLIOptions #2: %v", err)
	}
	plan1, err := setup.BuildPlan(p1.opts)
	if err != nil {
		t.Fatalf("BuildPlan #1: %v", err)
	}
	plan2, err := setup.BuildPlan(p2.opts)
	if err != nil {
		t.Fatalf("BuildPlan #2: %v", err)
	}
	if len(plan1.Steps) != len(plan2.Steps) || len(plan1.Steps) == 0 {
		t.Fatalf("plan step counts differ: %d vs %d", len(plan1.Steps), len(plan2.Steps))
	}
	for i := range plan1.Steps {
		if plan1.Steps[i].ID != plan2.Steps[i].ID {
			t.Fatalf("step[%d].ID = %q vs %q", i, plan1.Steps[i].ID, plan2.Steps[i].ID)
		}
		if strings.Join(plan1.Steps[i].Cmd, " ") != strings.Join(plan2.Steps[i].Cmd, " ") {
			t.Fatalf("step[%d].Cmd changed with --graph-bin: %v vs %v", i, plan1.Steps[i].Cmd, plan2.Steps[i].Cmd)
		}
		if strings.Contains(strings.Join(plan1.Steps[i].Cmd, " "), "ckg-a") {
			t.Fatalf("v2 plan executed --graph-bin: %v", plan1.Steps[i].Cmd)
		}
	}
}
