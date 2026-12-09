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

	envMap := r.buildBaseEnv()
	for k, v := range opts.ExtraEnv {
		if k == "" {
			continue
		}
		envMap[k] = v
	}

	if opts.IsolatedHome {
		homeDir, err := os.MkdirTemp("", "execguard-home-*")
		if err != nil {
			return Result{ExitCode: -1}, fmt.Errorf("execguard: create isolated home: %w", err)
		}
		defer func() {
			_ = os.RemoveAll(homeDir)
		}()
		envMap["HOME"] = homeDir
		envMap["XDG_CONFIG_HOME"] = homeDir
	}

	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Dir = opts.Dir
	cmd.Stdin = opts.Stdin
	cmd.Env = flattenEnv(envMap)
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

// GitIsolatedEnv returns environment overrides that disable global/system git
// configs, terminal prompts, LFS smudge filters, and malicious repo-local hooks
// or fsmonitor commands.
func GitIsolatedEnv() map[string]string {
	return map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_LFS_SKIP_SMUDGE": "1",
		"GIT_ATTR_NOSYSTEM":   "1",
		"GIT_CONFIG_COUNT":    "2",
		"GIT_CONFIG_KEY_0":    "core.fsmonitor",
		"GIT_CONFIG_VALUE_0":  "false",
		"GIT_CONFIG_KEY_1":    "core.hooksPath",
		"GIT_CONFIG_VALUE_1":  os.DevNull,
	}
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
