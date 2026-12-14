package filelistcli

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
)

// fixtureRepo copies testdata/fixturemod into a temp dir and turns it into a
// committed git repository — the tool requires git-tracked state. The
// fixture imports stdlib only, so `go list` needs no network (design §7).
func fixtureRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("`go` not in PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("`git` not in PATH")
	}
	src, err := filepath.Abs("testdata/fixturemod")
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if out, err := exec.Command("cp", "-R", src+"/.", dst).CombinedOutput(); err != nil {
		t.Fatalf("copy fixture: %v (%s)", err, out)
	}
	git(t, dst, "init", "-q")
	git(t, dst, "add", "-A")
	git(t, dst, "-c", "user.email=fixture@test", "-c", "user.name=fixture", "commit", "-q", "-m", "fixture")
	return dst
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
}

func writeConfig(t *testing.T, dir, goos string, embed bool) string {
	t.Helper()
	cfg := `build_context:
  goos: ` + goos + `
  goarch: amd64
  cgo: false
  tags: []
build_roots:
  - ./cmd/app
include_package_tests: true
include_embed_files: ` + boolStr(embed) + `
extra_packages:
  - ./integtest
  - ./tool/...
extra_globs:
  - "assets/**/*.sol"
exclude_globs: []
`
	p := filepath.Join(dir, "filelist.yaml")
	if err := os.WriteFile(p, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func derive(t *testing.T, repo, cfgPath string, allowDirty bool) Output {
	t.Helper()
	out := filepath.Join(t.TempDir(), "files-from.json")
	if err := run(repo, cfgPath, out, false, allowDirty, false); err != nil {
		t.Fatalf("run: %v", err)
	}
	buf, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var o Output
	if err := json.Unmarshal(buf, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func has(o Output, f string) bool {
	for _, x := range o.Include {
		if x == f {
			return true
		}
	}
	return false
}

// TestDerive_BuildTestsExtrasGlobs locks the full composition: build closure,
// closure tests, out-of-graph extra packages (incl. /... expansion), and
// tracked-glob assets, under the pinned linux context.
func TestDerive_BuildTestsExtrasGlobs(t *testing.T) {
	repo := fixtureRepo(t)
	o := derive(t, repo, writeConfig(t, t.TempDir(), "linux", false), false)

	for _, want := range []string{
		"cmd/app/main.go",      // build root
		"lib/lib.go",           // closure
		"lib/only_linux.go",    // present under GOOS=linux
		"lib/lib_test.go",      // TestGoFiles
		"lib/answer_x_test.go", // XTestGoFiles
		"integtest/doc.go",     // extra package
		"integtest/integ_test.go",
		"tool/tool.go", // extra package /... expansion
		"tool/sub/sub.go",
		"assets/contract.sol", // extra glob
	} {
		if !has(o, want) {
			t.Errorf("missing %s in %v", want, o.Include)
		}
	}
	if has(o, "cmd/app/asset.txt") {
		t.Error("embed file included despite include_embed_files: false")
	}
	p := o.Provenance
	if p.SrcCommit == "" || p.ConfigSHA256 == "" || p.BuildContext.GOOS != "linux" {
		t.Errorf("provenance incomplete: %+v", p)
	}
	if p.Dirty {
		t.Error("clean derivation must not record dirty")
	}
	if p.Counts.Tests == 0 || p.Counts.ExtraPackages == 0 || p.Counts.ExtraGlobs != 1 {
		t.Errorf("counts wrong: %+v", p.Counts)
	}
	if p.Roots["./cmd/app"] == 0 {
		t.Errorf("root contribution missing: %+v", p.Roots)
	}
}

// TestBuildContext locks the pinned build context: the pinned GOOS decides constraint-guarded
// files, regardless of the invoking machine.
func TestBuildContext(t *testing.T) {
	repo := fixtureRepo(t)
	darwin := derive(t, repo, writeConfig(t, t.TempDir(), "darwin", false), false)
	if has(darwin, "lib/only_linux.go") {
		t.Error("GOOS=darwin derivation must exclude only_linux.go")
	}
}

// TestEmbedSwitch locks the include_embed_files behavior (design §4.2).
func TestEmbedSwitch(t *testing.T) {
	repo := fixtureRepo(t)
	o := derive(t, repo, writeConfig(t, t.TempDir(), "linux", true), false)
	if !has(o, "cmd/app/asset.txt") {
		t.Error("include_embed_files: true must include the embedded asset")
	}
}

// TestSourceState locks source-state rules: dirty tracked tree refused by default,
// -allow-dirty records the exception, untracked files never enter via globs.
func TestSourceState(t *testing.T) {
	repo := fixtureRepo(t)
	cfg := writeConfig(t, t.TempDir(), "linux", false)

	// Untracked .sol must NOT match (git-tracked resolution).
	if err := os.WriteFile(filepath.Join(repo, "assets", "untracked.sol"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := derive(t, repo, cfg, false)
	if has(o, "assets/untracked.sol") {
		t.Error("untracked file entered the scope through a glob")
	}

	// Dirty tracked file → refused; -allow-dirty → recorded.
	if err := os.WriteFile(filepath.Join(repo, "lib", "lib.go"), []byte("package lib\n\nfunc Answer() int { return 43 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "f.json")
	if err := run(repo, cfg, out, false, false, false); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("dirty tree not refused: %v", err)
	}
	o2 := derive(t, repo, cfg, true)
	if !o2.Provenance.Dirty {
		t.Error("-allow-dirty derivation must record dirty: true")
	}
}

// TestFailClosed locks fail-closed resolution: unresolvable inputs are errors, never omissions.
func TestFailClosed(t *testing.T) {
	repo := fixtureRepo(t)
	dir := t.TempDir()

	bad := filepath.Join(dir, "bad-root.yaml")
	if err := os.WriteFile(bad, []byte("build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/nonexistent]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, bad, filepath.Join(dir, "o.json"), false, false, false); err == nil {
		t.Error("unknown build root must fail")
	}

	badPkg := filepath.Join(dir, "bad-pkg.yaml")
	if err := os.WriteFile(badPkg, []byte("build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\nextra_packages: [./no/such/pkg]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, badPkg, filepath.Join(dir, "o.json"), false, false, false); err == nil {
		t.Error("unknown extra package must fail")
	}

	noCtx := filepath.Join(dir, "no-ctx.yaml")
	if err := os.WriteFile(noCtx, []byte("build_roots: [./cmd/app]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, noCtx, filepath.Join(dir, "o.json"), false, false, false); err == nil || !strings.Contains(err.Error(), "build_context") {
		t.Errorf("missing build_context must fail: %v", err)
	}

	strictGlob := filepath.Join(dir, "strict.yaml")
	if err := os.WriteFile(strictGlob, []byte("build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\nextra_globs: [\"nomatch/**/*.xyz\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, strictGlob, filepath.Join(dir, "o.json"), false, false, true); err == nil {
		t.Error("zero-match glob with -strict must fail")
	}
	if err := run(repo, strictGlob, filepath.Join(dir, "o.json"), false, false, false); err != nil {
		t.Errorf("zero-match glob without -strict must warn, not fail: %v", err)
	}

	if err := run(t.TempDir(), filepath.Join(dir, "strict.yaml"), filepath.Join(dir, "o.json"), false, false, false); err == nil {
		t.Error("non-module, non-git -src must fail")
	}
}

// TestCheck locks the -check semantics: OK on identity, drift on list
// change, config error on cross-context comparison.
func TestCheck(t *testing.T) {
	repo := fixtureRepo(t)
	cfg := writeConfig(t, t.TempDir(), "linux", false)
	out := filepath.Join(t.TempDir(), "files-from.json")
	if err := run(repo, cfg, out, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, cfg, out, true, false, false); err != nil {
		t.Errorf("check against fresh output must pass: %v", err)
	}

	// Mutate the list → drift.
	var o Output
	buf, _ := os.ReadFile(out)
	if err := json.Unmarshal(buf, &o); err != nil {
		t.Fatal(err)
	}
	o.Include = append(o.Include, "zzz/injected.go")
	mut, _ := json.Marshal(o)
	if err := os.WriteFile(out, mut, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, cfg, out, true, false, false); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Errorf("mutated list must be drift: %v", err)
	}

	// Cross-context comparison → config error, not drift.
	if err := json.Unmarshal(buf, &o); err != nil {
		t.Fatal(err)
	}
	o.Provenance.BuildContext.GOOS = "windows"
	mut, _ = json.Marshal(o)
	if err := os.WriteFile(out, mut, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, cfg, out, true, false, false); err == nil || !strings.Contains(err.Error(), "build_context") {
		t.Errorf("cross-context check must be a config error: %v", err)
	}
}

// TestGlobToRegexp pins the documented doublestar semantics.
func TestGlobToRegexp(t *testing.T) {
	cases := []struct {
		glob, path string
		want       bool
	}{
		{"systemcontracts/**/*.sol", "systemcontracts/solidity/v1/GovValidator.sol", true},
		{"systemcontracts/**/*.sol", "systemcontracts/top.sol", true}, // **/ matches empty
		{"systemcontracts/**/*.sol", "other/solidity/x.sol", false},
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false}, // * stays within a segment
		{"cmd/?pp/*.go", "cmd/app/main.go", true},
	}
	for _, c := range cases {
		re, err := globToRegexp(c.glob)
		if err != nil {
			t.Fatalf("%s: %v", c.glob, err)
		}
		if got := re.MatchString(c.path); got != c.want {
			t.Errorf("glob %q vs %q = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}

// TestRun_Inclusions_FilesGoPackagesAndLinkedByEmbed verifies inclusions with
// doublestar file globs, per-inclusion excludes, go_packages resolution,
// linked_by.embed validation against closure embed_files, and included_by metadata.
func TestRun_Inclusions_FilesGoPackagesAndLinkedByEmbed(t *testing.T) {
	repo := fixtureRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "assets", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "assets", "sub", "nested.sol"), []byte("pragma solidity ^0.8.0;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "assets", "ignored.sol"), []byte("pragma solidity ^0.8.0;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "assets/sub/nested.sol", "assets/ignored.sol")
	git(t, repo, "-c", "user.email=fixture@test", "-c", "user.name=fixture", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "add nested sol")

	cfg := filepath.Join(t.TempDir(), "filelist.yaml")
	body := `build_context:
  goos: linux
  goarch: amd64
  cgo: false
  tags: []
build_roots:
  - ./cmd/app
include_package_tests: true
include_embed_files: false
inclusions:
  - id: contracts
    reason: system contract sources compiled into embedded asset
    files:
      - "assets/**/*.sol"
    exclude:
      - "assets/ignored.sol"
    linked_by:
      embed:
        - "cmd/app/*.txt"
  - id: tooling
    reason: out-of-graph integration and tooling packages
    go_packages:
      - ./integtest
      - ./tool/...
exclude_globs: []
`
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	o := derive(t, repo, cfg, false)
	for _, want := range []string{
		"cmd/app/main.go",
		"lib/lib.go",
		"assets/contract.sol",
		"assets/sub/nested.sol",
		"integtest/doc.go",
		"integtest/integ_test.go",
		"tool/tool.go",
		"tool/sub/sub.go",
	} {
		if !has(o, want) {
			t.Errorf("missing %s in %v", want, o.Include)
		}
	}
	if has(o, "assets/ignored.sol") {
		t.Error("per-inclusion excluded file leaked into Include")
	}
	if has(o, "cmd/app/asset.txt") {
		t.Error("embed file included in Include despite include_embed_files: false")
	}
	if len(o.EmbedFiles) != 1 || o.EmbedFiles[0] != "cmd/app/asset.txt" {
		t.Errorf("EmbedFiles = %v, want [cmd/app/asset.txt]", o.EmbedFiles)
	}

	byPath := map[string]string{}
	for _, sf := range o.Files {
		byPath[sf.Path] = sf.IncludedBy
	}
	if byPath["assets/contract.sol"] != "contracts" || byPath["assets/sub/nested.sol"] != "contracts" {
		t.Errorf("contracts included_by wrong: %+v", byPath)
	}
	if byPath["integtest/doc.go"] != "tooling" || byPath["tool/sub/sub.go"] != "tooling" {
		t.Errorf("tooling included_by wrong: %+v", byPath)
	}
	if v, ok := byPath["cmd/app/main.go"]; !ok || v != "" {
		t.Errorf("build root file should have empty included_by, got %q (%v)", v, ok)
	}
	if len(o.Inclusions) != 2 || o.Inclusions[0].ID != "contracts" || o.Inclusions[0].Files != 2 ||
		len(o.Inclusions[0].LinkedBy) != 1 || o.Inclusions[0].LinkedBy[0] != "embed:cmd/app/*.txt" ||
		o.Inclusions[1].ID != "tooling" || o.Inclusions[1].Files != 4 {
		t.Errorf("Inclusions metadata wrong: %+v", o.Inclusions)
	}
	if o.Provenance.Counts.Inclusions != 6 {
		t.Errorf("Counts.Inclusions = %d, want 6", o.Provenance.Counts.Inclusions)
	}
}

// TestRun_Inclusions_ValidationAndFailClosed ensures invalid inclusion definitions,
// broken linked_by.embed anchors, unmatched file globs, and redundant packages fail closed.
func TestRun_Inclusions_ValidationAndFailClosed(t *testing.T) {
	repo := fixtureRepo(t)
	cases := map[string]struct {
		body string
		want string
	}{
		"missing id": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {reason: r, files: ['assets/**/*.sol']}\n",
			want: "invalid or empty id",
		},
		"duplicate id": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: dup, reason: r1, files: ['assets/**/*.sol']}\n  - {id: dup, reason: r2, go_packages: [./tool/...']}\n",
			want: "duplicated",
		},
		"missing reason": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: a, reason: '  ', files: ['assets/**/*.sol']}\n",
			want: "reason is required",
		},
		"empty inclusion": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: a, reason: r}\n",
			want: "must specify files or go_packages",
		},
		"empty linked_by embed": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: a, reason: r, files: ['assets/**/*.sol'], linked_by: {embed: []}}\n",
			want: "linked_by.embed must not be empty",
		},
		"path traversal in files glob": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: a, reason: r, files: ['../secret/*.sol']}\n",
			want: "path traversal",
		},
		"linked_by embed missing": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: contracts, reason: r, files: ['assets/**/*.sol'], linked_by: {embed: ['cmd/app/*.bin']}}\n",
			want: "embeds no such file",
		},
		"file glob no match": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: contracts, reason: r, files: ['assets/**/*.vy']}\n",
			want: "matched no tracked regular files",
		},
		"already built go package": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: redundant, reason: r, go_packages: [./lib]}\n",
			want: "added no new files",
		},
		"unknown go package": {
			body: "build_context: {goos: linux, goarch: amd64}\nbuild_roots: [./cmd/app]\ninclusions:\n  - {id: missing, reason: r, go_packages: [./no/such/pkg]}\n",
			want: "go_packages",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "filelist.yaml")
			if err := os.WriteFile(cfg, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			err := run(repo, cfg, filepath.Join(t.TempDir(), "out.json"), false, false, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

// TestRun_Inclusions_SymlinkAndDirtyRefusal ensures inclusion globs refuse
// symlinks (fail-closed) and respect git-tracked committed-state discipline.
func TestRun_Inclusions_SymlinkAndDirtyRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	repo := fixtureRepo(t)
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.sol")
	if err := os.WriteFile(outsideSecret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Untracked file must not enter through inclusion globs.
	if err := os.WriteFile(filepath.Join(repo, "assets", "untracked.sol"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "filelist.yaml")
	body := `build_context: {goos: linux, goarch: amd64}
build_roots: [./cmd/app]
inclusions:
  - id: contracts
    reason: contract sources
    files: ["assets/**/*.sol"]
`
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	o := derive(t, repo, cfg, false)
	if has(o, "assets/untracked.sol") {
		t.Fatal("untracked file entered scope via inclusion glob")
	}

	// Committed symlink matching inclusion glob must fail closed with ErrSymlinkOrNonRegular.
	linkPath := filepath.Join(repo, "assets", "leak.sol")
	if err := os.Symlink(outsideSecret, linkPath); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "assets/leak.sol")
	git(t, repo, "-c", "user.email=fixture@test", "-c", "user.name=fixture", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "add symlink")

	err := run(repo, cfg, filepath.Join(t.TempDir(), "out.json"), false, false, false)
	if err == nil || !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
		t.Fatalf("expected ErrSymlinkOrNonRegular for committed symlink in inclusion glob, got %v", err)
	}

	// Remove symlink and test --allow-dirty for modified tracked inclusion file.
	git(t, repo, "rm", "-q", "assets/leak.sol")
	git(t, repo, "-c", "user.email=fixture@test", "-c", "user.name=fixture", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "rm symlink")
	if err := os.WriteFile(filepath.Join(repo, "assets", "contract.sol"), []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repo, cfg, filepath.Join(t.TempDir(), "out.json"), false, false, false); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("expected dirty refusal without --allow-dirty, got %v", err)
	}
	oDirty := derive(t, repo, cfg, true)
	if !oDirty.Provenance.Dirty || !has(oDirty, "assets/contract.sol") {
		t.Fatalf("expected --allow-dirty inclusion to succeed and record dirty=true, got %+v", oDirty)
	}
}

// TestLoadAndValidateConfig_StablenetProfile verifies projects/stablenet/filelist.yaml
// parses and passes inclusion validation as-is.
func TestLoadAndValidateConfig_StablenetProfile(t *testing.T) {
	profilePath := filepath.Join("..", "..", "..", "projects", "stablenet", "filelist.yaml")
	_, cfg, err := loadAndValidateConfig(profilePath)
	if err != nil {
		t.Fatalf("loadAndValidateConfig(%s): %v", profilePath, err)
	}
	if cfg.BuildContext.GOOS != "linux" || cfg.BuildContext.GOARCH != "amd64" || !cfg.BuildContext.CGO {
		t.Fatalf("unexpected build_context: %+v", cfg.BuildContext)
	}
	if len(cfg.Inclusions) != 2 {
		t.Fatalf("expected 2 inclusions in stablenet profile, got %d", len(cfg.Inclusions))
	}
	if cfg.Inclusions[0].ID != "system-contracts" || cfg.Inclusions[0].LinkedBy == nil || len(cfg.Inclusions[0].LinkedBy.Embed) != 1 {
		t.Fatalf("unexpected first inclusion: %+v", cfg.Inclusions[0])
	}
	if cfg.Inclusions[1].ID != "system-contract-tooling" || len(cfg.Inclusions[1].GoPackages) != 2 {
		t.Fatalf("unexpected second inclusion: %+v", cfg.Inclusions[1])
	}
}

// TestBuildEnv_UsesExecguardBuildGoEnvConsistency verifies filelistcli shares
// execguard.DefaultGoEnvAllowlist and execguard.BuildGoEnvMap hardening.
func TestBuildEnv_UsesExecguardBuildGoEnvConsistency(t *testing.T) {
	if !reflect.DeepEqual(filelistGoRunner.AllowedEnvKeys, execguard.DefaultGoEnvAllowlist()) {
		t.Fatalf("filelistGoRunner.AllowedEnvKeys diverges from execguard.DefaultGoEnvAllowlist")
	}

	repo := t.TempDir()
	t.Setenv("GOPROXY", "https://attacker.invalid")
	t.Setenv("GOTOOLCHAIN", "go1.99.0")
	t.Setenv("GOENV", "/tmp/attacker-goenv")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("PATH", repo+string(os.PathListSeparator)+os.Getenv("PATH"))

	var cfg Config
	cfg.BuildContext.GOOS = "linux"
	cfg.BuildContext.GOARCH = "amd64"
	cfg.BuildContext.CGO = true

	got := buildEnv(repo, cfg, map[string]string{"GOCACHE": "/tmp/gocache"})
	want := execguard.BuildGoEnvMap(execguard.GoEnvOptions{
		RepoDir: repo,
		Extra: map[string]string{
			"GOCACHE":     "/tmp/gocache",
			"GOOS":        "linux",
			"GOARCH":      "amd64",
			"CGO_ENABLED": "1",
		},
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildEnv mismatch vs execguard.BuildGoEnvMap:\ngot:  %v\nwant: %v", got, want)
	}
	if got["GOPROXY"] != "off" || got["GOTOOLCHAIN"] != "local" || got["GOENV"] != "off" ||
		got["GOFLAGS"] != "" || got["GOWORK"] != "off" {
		t.Fatalf("Go isolation invariants violated: %v", got)
	}
	if _, leaked := got["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Fatal("secret env var leaked into buildEnv")
	}
	if _, leaked := got["LD_PRELOAD"]; leaked {
		t.Fatal("LD_PRELOAD leaked into buildEnv")
	}
	for _, entry := range filepath.SplitList(got["PATH"]) {
		if entry == repo {
			t.Fatalf("repo dir %q remained in sanitized PATH: %q", repo, got["PATH"])
		}
	}
}
