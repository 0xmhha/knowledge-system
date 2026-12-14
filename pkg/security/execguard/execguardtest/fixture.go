// Package execguardtest builds hostile git repositories for red-team tests
// of execguard's git hardening.
//
// Every payload a Fixture installs creates a marker file when it runs, so a
// test can assert that no repository-defined command executed. The fixture
// builds repositories with its own trusted git invocation, which never runs
// repository-defined commands, and tests install payloads only after the
// history they need exists. Unhardened runs the same git command the way an
// unprotected caller would; a test uses it as a control to prove the payload
// is reachable before it asserts that the hardened path does not reach it.
package execguardtest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	gitBinary = "git"

	// fixtureDate pins commit timestamps so fixtures are reproducible.
	fixtureDate = "2000-01-01T00:00:00Z"

	// commandTimeout bounds every git command the fixture runs. Payloads
	// never block, so a hang means a broken fixture.
	commandTimeout = 30 * time.Second

	scriptMode = 0o755
	fileMode   = 0o644
	dirMode    = 0o755
)

// trustedGitConfig keeps fixture construction from running anything the
// repository under construction defines.
var trustedGitConfig = []string{
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "core.fsmonitor=false",
	"-c", "commit.gpgSign=false",
	"-c", "log.showSignature=false",
	"-c", "protocol.file.allow=always",
}

// fixtureIdentity pins the author and committer of fixture commits.
var fixtureIdentity = []string{
	"GIT_AUTHOR_NAME=redteam",
	"GIT_AUTHOR_EMAIL=redteam@example.com",
	"GIT_COMMITTER_NAME=redteam",
	"GIT_COMMITTER_EMAIL=redteam@example.com",
	"GIT_AUTHOR_DATE=" + fixtureDate,
	"GIT_COMMITTER_DATE=" + fixtureDate,
}

// Fixture is one scratch area holding a hostile repository, its payloads
// and their markers.
type Fixture struct {
	tb      testing.TB
	dir     string
	markers string
	home    string
	// Repo is the main repository work tree.
	Repo  string
	dirty *int
}

// New creates a fixture with an initialized, empty repository at Repo. It
// skips the test on Windows, where payloads are POSIX shell scripts, and
// when git is not installed.
func New(tb testing.TB) *Fixture {
	tb.Helper()
	if runtime.GOOS == "windows" {
		tb.Skip("git red-team payloads are POSIX shell scripts")
	}
	if _, err := exec.LookPath(gitBinary); err != nil {
		tb.Skip("git binary not available")
	}
	dir := tb.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	f := &Fixture{tb: tb, dir: dir, dirty: new(int),
		markers: filepath.Join(dir, "markers"),
		home:    filepath.Join(dir, "fixture-home"),
		Repo:    filepath.Join(dir, "repo")}
	for _, d := range []string{f.markers, f.home, f.Repo} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			tb.Fatalf("execguardtest: mkdir %s: %v", d, err)
		}
	}
	f.Git(f.Repo, "init", "-q")
	return f
}

// With returns a view of the fixture that reports failures to tb. Subtests
// must use it: a failure must stop the goroutine that runs the failing test.
func (f *Fixture) With(tb testing.TB) *Fixture {
	bound := *f
	bound.tb = tb
	return &bound
}

// Path returns a path inside the fixture's scratch area that does not
// exist yet.
func (f *Fixture) Path(name string) string {
	return filepath.Join(f.dir, name)
}

// Git runs a trusted fixture-building git command in dir and returns its
// trimmed standard output. It fails the test on error.
func (f *Fixture) Git(dir string, args ...string) string {
	f.tb.Helper()
	full := slices.Concat(trustedGitConfig, []string{"-C", dir}, args)
	out, err := f.run(f.baseEnv(), full)
	if err != nil {
		f.tb.Fatalf("execguardtest: git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

// Unhardened runs git in dir the way an unprotected caller would: system
// and global configuration are off, but repository configuration, hooks
// and attributes apply. env entries are appended to the environment. The
// error is returned, not fatal, because hostile payloads often make the
// command fail.
func (f *Fixture) Unhardened(dir string, env []string, args ...string) (string, error) {
	f.tb.Helper()
	return f.run(append(f.baseEnv(), env...), slices.Concat([]string{"-C", dir}, args))
}

func (f *Fixture) run(env, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitBinary, args...)
	cmd.Env = env
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// baseEnv is the current environment without inherited GIT_* variables,
// with a private HOME and no system or global configuration.
func (f *Fixture) baseEnv() []string {
	env := make([]string, 0, len(os.Environ())+16)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+f.home, "XDG_CONFIG_HOME="+f.home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	return append(env, fixtureIdentity...)
}

// Write creates or replaces dir/rel with content.
func (f *Fixture) Write(dir, rel, content string) string {
	f.tb.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		f.tb.Fatalf("execguardtest: mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), fileMode); err != nil {
		f.tb.Fatalf("execguardtest: write %s: %v", rel, err)
	}
	return path
}

// CommitAll stages everything in dir and commits it. It returns the new
// HEAD.
func (f *Fixture) CommitAll(dir, message string) string {
	f.tb.Helper()
	f.Git(dir, "add", "-A")
	f.Git(dir, "commit", "-q", "-m", message)
	return f.Git(dir, "rev-parse", "HEAD")
}

// Passthrough installs a payload that records name and then behaves like
// an identity filter or textconv: with one file argument it prints the
// file, with none it copies standard input.
func (f *Fixture) Passthrough(name string) string {
	f.tb.Helper()
	body := "if [ \"$#\" -eq 1 ] && [ -f \"$1\" ]; then exec cat \"$1\"; fi\n" +
		"if [ \"$#\" -eq 0 ]; then exec cat; fi\nexit 0\n"
	return f.payload(name, body)
}

// Trap installs a payload that records name and fails.
func (f *Fixture) Trap(name string) string {
	f.tb.Helper()
	return f.payload(name, "exit 1\n")
}

func (f *Fixture) payload(name, body string) string {
	f.tb.Helper()
	path := filepath.Join(f.dir, "payload-"+name+".sh")
	script := "#!/bin/sh\n: > " + shellQuote(filepath.Join(f.markers, name)) + "\n" + body
	if err := os.WriteFile(path, []byte(script), scriptMode); err != nil {
		f.tb.Fatalf("execguardtest: write payload %s: %v", name, err)
	}
	return path
}

// Hook installs a trap as the named hook in dir's default hooks directory.
func (f *Fixture) Hook(dir, hook string) {
	f.tb.Helper()
	trap := f.Trap(hook)
	hooks := filepath.Join(f.Git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"), "hooks")
	if err := os.MkdirAll(hooks, dirMode); err != nil {
		f.tb.Fatalf("execguardtest: mkdir hooks: %v", err)
	}
	if err := os.Symlink(trap, filepath.Join(hooks, hook)); err != nil {
		f.tb.Fatalf("execguardtest: install hook %s: %v", hook, err)
	}
}

// AppendConfig appends text to the configuration file shared by dir's
// repository and all its worktrees.
func (f *Fixture) AppendConfig(dir, text string) {
	f.tb.Helper()
	config := filepath.Join(f.Git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"), "config")
	file, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		f.tb.Fatalf("execguardtest: open %s: %v", config, err)
	}
	_, writeErr := file.WriteString("\n" + text + "\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		f.tb.Fatalf("execguardtest: append %s: %v", config, err)
	}
}

// OperatorConfig writes a global git configuration file, as an operator's
// ~/.gitconfig, and returns the directory to use as HOME and the file path.
func (f *Fixture) OperatorConfig(text string) (home, file string) {
	f.tb.Helper()
	home = filepath.Join(f.dir, "operator-home")
	file = f.Write(home, ".gitconfig", text)
	return home, file
}

// StatDirty moves path's modification time so git must re-read the file
// to decide whether it changed, which runs its clean filter. Each call uses
// a new time, so an index refreshed in between does not hide the change.
func (f *Fixture) StatDirty(path string) {
	f.tb.Helper()
	*f.dirty++
	when := time.Now().Add(time.Duration(*f.dirty) * time.Hour)
	if err := os.Chtimes(path, when, when); err != nil {
		f.tb.Fatalf("execguardtest: chtimes %s: %v", path, err)
	}
}

// SignHead adds a commit carrying a (fake) PGP signature on top of HEAD
// in dir, with the same tree, and returns its ID. Verifying the signature
// runs the configured gpg program.
func (f *Fixture) SignHead(dir string) string {
	f.tb.Helper()
	tree := f.Git(dir, "rev-parse", "HEAD^{tree}")
	parent := f.Git(dir, "rev-parse", "HEAD")
	object := fmt.Sprintf("tree %s\nparent %s\n"+
		"author redteam <redteam@example.com> 946684800 +0000\n"+
		"committer redteam <redteam@example.com> 946684800 +0000\n"+
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEzBAABCAAdFiEE\n =abcd\n -----END PGP SIGNATURE-----\n"+
		"\nsigned commit\n", tree, parent)
	file := f.Write(f.dir, "signed-commit.txt", object)
	sha := f.Git(dir, "hash-object", "-t", "commit", "-w", file)
	f.Git(dir, "update-ref", "-m", "sign", f.Git(dir, "symbolic-ref", "HEAD"), sha)
	return sha
}

// PartialClone copies the repository at src, deletes the loose object of
// the blob at path in HEAD and declares a promisor remote whose upload-pack
// command is a trap named marker. Reading that blob makes an unprotected
// git fetch it from the promisor and run the trap.
func (f *Fixture) PartialClone(src, path, marker string) string {
	f.tb.Helper()
	dst := filepath.Join(f.dir, "partial-clone")
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		f.tb.Fatalf("execguardtest: copy repository: %v", err)
	}
	blob := f.Git(src, "rev-parse", "HEAD:"+path)
	loose := filepath.Join(dst, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(loose); err != nil {
		f.tb.Fatalf("execguardtest: remove blob %s: %v", blob, err)
	}
	f.Git(dst, "config", "core.repositoryformatversion", "1")
	f.AppendConfig(dst, fmt.Sprintf("[extensions]\n\tpartialClone = origin\n"+
		"[remote \"origin\"]\n\turl = %s\n\tpromisor = true\n\tuploadpack = %s",
		src, f.Trap(marker)))
	return dst
}

// AddSubmodule creates a repository holding files, adds it to dir at path
// name, then commits a second submodule commit that changes changed and
// records the gitlink bump in dir. It returns the submodule work tree.
func (f *Fixture) AddSubmodule(dir, name string, files map[string]string, changed string) string {
	f.tb.Helper()
	src := filepath.Join(f.dir, "submodule-source-"+name)
	f.Git(f.dir, "init", "-q", src)
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		f.Write(src, rel, files[rel])
	}
	f.CommitAll(src, "submodule base")
	f.Git(dir, "submodule", "add", "-q", src, name)
	f.CommitAll(dir, "add submodule "+name)
	sub := filepath.Join(dir, name)
	f.Write(sub, changed, files[changed]+"changed\n")
	f.CommitAll(sub, "submodule change")
	f.CommitAll(dir, "bump submodule "+name)
	return sub
}

// Fired lists the markers payloads have created, sorted.
func (f *Fixture) Fired() []string {
	f.tb.Helper()
	entries, err := os.ReadDir(f.markers)
	if err != nil {
		f.tb.Fatalf("execguardtest: read markers: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Reset removes every marker.
func (f *Fixture) Reset() {
	f.tb.Helper()
	for _, name := range f.Fired() {
		if err := os.Remove(filepath.Join(f.markers, name)); err != nil {
			f.tb.Fatalf("execguardtest: remove marker %s: %v", name, err)
		}
	}
}

// RequireFired fails the test unless every named payload ran, then clears
// the markers. what describes the control run.
func (f *Fixture) RequireFired(what string, names ...string) {
	f.tb.Helper()
	fired := f.Fired()
	for _, name := range names {
		if !slices.Contains(fired, name) {
			f.tb.Fatalf("control %s did not run payload %q (fired: %v); the fixture is not hostile", what, name, fired)
		}
	}
	f.Reset()
}

// RequireQuiet fails the test if any payload ran. what describes the
// hardened operation.
func (f *Fixture) RequireQuiet(what string) {
	f.tb.Helper()
	if fired := f.Fired(); len(fired) > 0 {
		f.tb.Fatalf("%s ran repository-defined commands: %v", what, fired)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
