package execguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"time"
)

const (
	// DefaultTimeout is the default maximum execution duration for Runner.
	DefaultTimeout = 60 * time.Second
	// DefaultMaxOutputBytes is the default per-stream capture cap (16 MiB).
	DefaultMaxOutputBytes int64 = 16 * 1024 * 1024

	isolatedHomePattern = "execguard-home-*"
)

var baselineAllowedEnvKeys = []string{
	"PATH",
	"LANG",
	"LC_ALL",
	"TZ",
	"TMPDIR",
	"TERM",
	"USER",
	"SYSTEMROOT",
	"COMSPEC",
}

// DefaultAllowedEnvKeys returns a copy of the safe baseline environment keys.
func DefaultAllowedEnvKeys() []string {
	out := make([]string, len(baselineAllowedEnvKeys))
	copy(out, baselineAllowedEnvKeys)
	return out
}

// Runner executes external commands with environment sanitization, process-group
// isolation, bounded output capture, and strict timeouts.
type Runner struct {
	DefaultTimeout time.Duration
	MaxOutputBytes int64
	AllowedEnvKeys []string
}

// NewRunner returns a Runner configured with safe production defaults.
func NewRunner() *Runner {
	return &Runner{
		DefaultTimeout: DefaultTimeout,
		MaxOutputBytes: DefaultMaxOutputBytes,
		AllowedEnvKeys: DefaultAllowedEnvKeys(),
	}
}

// Options configures a single command invocation.
type Options struct {
	Dir            string
	Timeout        time.Duration
	MaxOutputBytes int64
	ExtraEnv       map[string]string
	IsolatedHome   bool
	Stdin          io.Reader
	// RepoRoot is the untrusted repository the command works on. When it
	// is set, Run resolves the binary with ResolveTool, so a binary inside
	// RepoRoot is never started, and gives the child a PATH without empty,
	// relative or in-repository entries (see RepoGuard.SanitizePath), so
	// the tool cannot re-resolve a program into the repository either.
	// Roots attached with WithUntrustedRoots are guarded the same way, also
	// when RepoRoot is empty.
	RepoRoot string
}

// Result holds the captured output and exit status of a command execution.
type Result struct {
	Stdout    []byte
	Stderr    []byte
	ExitCode  int
	Truncated bool
}

// Run executes binary with args under the configured security guardrails.
func (r *Runner) Run(ctx context.Context, binary string, args []string, opts Options) (Result, error) {
	if binary == "" {
		return Result{ExitCode: -1}, errors.New("execguard: binary must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	timeout := r.effectiveTimeout(opts.Timeout)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	maxBytes := r.effectiveMaxOutputBytes(opts.MaxOutputBytes)

	var guard *RepoGuard
	if g, ok := contextGuard(ctx, opts.RepoRoot); ok {
		resolved, err := g.ResolveTool(binary)
		if err != nil {
			return Result{ExitCode: -1}, err
		}
		binary = resolved
		guard = &g
	}

	homeDir := ""
	if opts.IsolatedHome {
		dir, cleanup, err := MakeIsolatedHome()
		if err != nil {
			return Result{ExitCode: -1}, err
		}
		defer cleanup()
		homeDir = dir
	}

	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Dir = opts.Dir
	cmd.Stdin = opts.Stdin
	cmd.Env = r.environ(opts.ExtraEnv, homeDir, guard)
	configureProcessGroup(cmd)
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}
	cmd.WaitDelay = 2 * time.Second

	stdoutBuf := &cappedBuffer{limit: maxBytes}
	stderrBuf := &cappedBuffer{limit: maxBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()

	res := Result{
		Stdout:    stdoutBuf.Bytes(),
		Stderr:    stderrBuf.Bytes(),
		ExitCode:  0,
		Truncated: stdoutBuf.truncated || stderrBuf.truncated,
	}

	if err != nil {
		res.ExitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		}
		if ctxErr := runCtx.Err(); ctxErr != nil {
			return res, fmt.Errorf("execguard: %w", ctxErr)
		}
		return res, err
	}

	return res, nil
}

func (r *Runner) effectiveTimeout(override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if r != nil && r.DefaultTimeout > 0 {
		return r.DefaultTimeout
	}
	return DefaultTimeout
}

func (r *Runner) effectiveMaxOutputBytes(override int64) int64 {
	if override > 0 {
		return override
	}
	if r != nil && r.MaxOutputBytes > 0 {
		return r.MaxOutputBytes
	}
	return DefaultMaxOutputBytes
}

// MakeIsolatedHome creates an empty, private directory to use as HOME and
// XDG_CONFIG_HOME for one subprocess. The caller must call cleanup after the
// subprocess has exited.
func MakeIsolatedHome() (dir string, cleanup func(), err error) {
	dir, err = os.MkdirTemp("", isolatedHomePattern)
	if err != nil {
		return "", nil, fmt.Errorf("execguard: create isolated home: %w", err)
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

// Environ returns the subprocess environment Run would use: the allowlisted
// keys of the current process, then overrides, then HOME and XDG_CONFIG_HOME
// set to home when home is not empty. It is for callers that manage their own
// process lifecycle but must apply the same environment policy. Entries are
// sorted by key.
func (r *Runner) Environ(overrides map[string]string, home string) []string {
	return r.environ(overrides, home, nil)
}

// environ is Environ that, with a non-nil guard, also drops the PATH
// entries guard.SanitizePath rejects from the final PATH value.
func (r *Runner) environ(overrides map[string]string, home string, guard *RepoGuard) []string {
	envMap := r.buildBaseEnv()
	for k, v := range overrides {
		if k == "" {
			continue
		}
		envMap[k] = v
	}
	if home != "" {
		envMap["HOME"] = home
		envMap["XDG_CONFIG_HOME"] = home
	}
	if pathVal, ok := envMap[envPath]; ok && guard != nil {
		envMap[envPath] = guard.SanitizePath(pathVal)
	}
	return flattenEnv(envMap)
}

func (r *Runner) buildBaseEnv() map[string]string {
	keys := baselineAllowedEnvKeys
	if r != nil && r.AllowedEnvKeys != nil {
		keys = r.AllowedEnvKeys
	}
	envMap := make(map[string]string, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	return envMap
}

func flattenEnv(envMap map[string]string) []string {
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+envMap[k])
	}
	return env
}

// GoIsolatedEnv returns environment overrides that neutralize inherited Go flags
// and workspace files.
func GoIsolatedEnv() map[string]string {
	return map[string]string{
		"GOFLAGS": "",
		"GOWORK":  "off",
	}
}

// CargoIsolatedEnv returns environment overrides that keep Cargo offline.
func CargoIsolatedEnv() map[string]string {
	return map[string]string{
		"CARGO_NET_OFFLINE": "true",
	}
}

// cappedBuffer captures up to limit bytes while discarding excess output without
// returning write errors to the subprocess pipe.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if b.limit <= 0 {
		b.truncated = true
		return n, nil
	}
	remaining := b.limit - int64(b.buf.Len())
	if remaining <= 0 {
		b.truncated = true
		return n, nil
	}
	if int64(n) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return n, nil
	}
	b.buf.Write(p)
	return n, nil
}

func (b *cappedBuffer) Bytes() []byte {
	if b.buf.Len() == 0 {
		return nil
	}
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out
}
