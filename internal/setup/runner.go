package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/0xmhha/knowledge-system/internal/toolenv"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

// Event is one machine-readable progress record. The setup CLI serializes
// these as one JSON object per line under --progress=json; the MCP job
// surface returns the tail of the same stream.
type Event struct {
	Time      time.Time       `json:"time"`
	Step      string          `json:"step"`
	Type      string          `json:"type"` // "start" | "output" | "warning" | "done" | "error"
	Message   string          `json:"message,omitempty"`
	Resources *ResourceStatus `json:"resources,omitempty"`
}

// Runner executes one step. The default is SubprocessRunner; tests substitute
// their own to exercise plan orchestration without real engine binaries.
type Runner interface {
	Run(ctx context.Context, s Step, emit func(Event)) error
}

// SubprocessRunner runs command steps as child processes, streaming combined
// output line-by-line as Events, and runs internal steps in-process.
//
// Children get a PATH that is guaranteed to contain the build toolchain,
// resolved from this machine rather than inherited — see toolchainEnv. Without
// it, a server launchd started has no `go` to hand the graph build, and the
// failure surfaces deep inside go/packages instead of here.
type SubprocessRunner struct{ GuardianBinary string }

// RunGuardedCommand runs an operator-configured check with the same owner
// socket/deadline/process-group supervision as build steps. It accepts no shell
// text, keeps no output and does not resolve a build toolchain first. Callers
// must bind argv/executable bytes and provide a bounded context.
func RunGuardedCommand(ctx context.Context, guardian string, argv, env []string) error {
	if guardian == "" || len(argv) == 0 || argv[0] == "" {
		return fmt.Errorf("guarded check requires guardian and argv")
	}
	ctx = context.WithValue(ctx, commandGuardianKey{}, guardian)
	cmd := setupCommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(cmd.Environ(), env...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return err
	}
	return ctx.Err()
}

// toolchainTools are what a build subprocess shells out to: go/packages runs
// `go list`, and indexing records each chunk's commit.
var toolchainTools = []string{toolenv.ToolGo, toolenv.ToolGit}

// toolchainEnv resolves the build toolchain once per process. Resolution can
// cost a login-shell round trip, and a plan runs many steps, so the answer is
// computed on first use and reused; nothing about it changes mid-run.
var toolchainEnv = sync.OnceValue(func() toolchainResolution {
	ctx, cancel := context.WithTimeout(context.Background(), toolchainResolveTimeout)
	defer cancel()

	r := toolenv.New()
	res, err := r.Resolve(ctx, toolchainTools...)

	extra := resolveToolchainExtra(os.Getenv, func(name string) string {
		return r.Var(ctx, name)
	})
	return toolchainResolution{
		env:     toolenv.ChildEnv(os.Getenv(envPathKey), res, extra),
		summary: strings.Join(toolenv.Describe(res), " "),
		err:     err,
	}
})

func resolveToolchainExtra(getenv func(string) string, resolveVar func(string) string) map[string]string {
	// Values that are machine state rather than tool locations. Each is set
	// only when the inherited environment leaves it unset, so an operator
	// who chose one keeps it: GOPATH points a child at the module cache the
	// operator's own builds already filled instead of defaulting to ~/go, while
	// GOTOOLCHAIN=local and GOPROXY=off prevent untrusted repositories from
	// triggering network toolchain or module downloads unless opted in.
	extra := map[string]string{}
	if getenv("GOPATH") == "" && resolveVar != nil {
		extra["GOPATH"] = resolveVar("GOPATH")
	}
	if getenv("GOTOOLCHAIN") == "" {
		extra["GOTOOLCHAIN"] = "local"
	}
	if getenv("GOPROXY") == "" {
		extra["GOPROXY"] = "off"
	}
	return extra
}

// toolchainResolveTimeout bounds the whole resolution, login shell included.
const toolchainResolveTimeout = 15 * time.Second

type toolchainResolution struct {
	env     []string
	summary string
	err     error
}

// reportToolchain emits the resolution once per process. A missing tool is a
// warning here rather than a hard failure: not every step needs the toolchain,
// and the step that does will fail with its own message. Naming it up front is
// what turns that later failure into something an operator can act on.
var reportToolchain = func() func(emit func(Event)) {
	var once sync.Once
	return func(emit func(Event)) {
		once.Do(func() {
			t := toolchainEnv()
			if t.err != nil {
				emit(Event{Time: time.Now().UTC(), Step: "toolchain", Type: "warning",
					Message: t.err.Error()})
			}
			if t.summary != "" {
				emit(Event{Time: time.Now().UTC(), Step: "toolchain", Type: "output",
					Message: "resolved " + t.summary})
			}
		})
	}
}()

func (runner SubprocessRunner) Run(ctx context.Context, s Step, emit func(Event)) error {
	if s.Cmd == nil {
		if s.VerifyContext != nil {
			return s.VerifyContext(ctx, emit)
		}
		if s.Verify == nil {
			return fmt.Errorf("step %s: neither command nor verify", s.ID)
		}
		return s.Verify(emit)
	}
	reportToolchain(emit)
	if runner.GuardianBinary != "" {
		ctx = context.WithValue(ctx, commandGuardianKey{}, runner.GuardianBinary)
	}
	cmd := setupCommandContext(ctx, s.Cmd[0], s.Cmd[1:]...)
	// Toolchain first, then the step's own env: a step that names a variable
	// outranks the machine-wide resolution (exec keeps the last duplicate).
	cmd.Env = append(cmd.Environ(), toolchainEnv().env...)
	cmd.Env = append(cmd.Env, s.Env...)
	cmd.Env = withUntrustedPathDropped(ctx, cmd.Env)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("step %s: %w", s.ID, err)
	}
	cmd.Stderr = cmd.Stdout // combined stream, in order
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("step %s: start %s: %w", s.ID, s.Cmd[0], err)
	}
	stopPipe := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopPipe()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		emit(Event{Time: time.Now().UTC(), Step: s.ID, Type: "output", Message: sc.Text()})
	}
	scanErr := sc.Err()
	if scanErr != nil {
		_ = cmd.Cancel()
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("step %s: %s: %w", s.ID, s.Cmd[0], err)
	}
	if scanErr != nil {
		return fmt.Errorf("step %s: output: %w", s.ID, scanErr)
	}
	return ctx.Err()
}

// Execute runs the plan sequentially, emitting start/done/error markers
// around each step and stopping at the first failure.
func Execute(ctx context.Context, p Plan, r Runner, emit func(Event)) error {
	if p.checkTarget != nil {
		if err := p.checkTarget(); err != nil {
			return err
		}
	}
	if emit == nil {
		emit = func(Event) {}
	}
	var mu sync.Mutex
	safeEmit := func(e Event) { mu.Lock(); defer mu.Unlock(); emit(e) }
	for _, s := range p.Steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		safeEmit(Event{Time: time.Now().UTC(), Step: s.ID, Type: "start", Message: s.Title})
		if err := r.Run(ctx, s, safeEmit); err != nil {
			safeEmit(Event{Time: time.Now().UTC(), Step: s.ID, Type: "error", Message: err.Error()})
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		safeEmit(Event{Time: time.Now().UTC(), Step: s.ID, Type: "done"})
	}
	return nil
}

// Kill the build command group so descendants cannot keep its output pipe alive
// past cancellation. WaitDelay bounds escaped descendants retaining descriptors.
func buildCommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd
}

// withUntrustedPathDropped appends to env a PATH without the entries that
// lie in the untrusted roots on ctx (execguard.WithUntrustedRoots), or in
// none when it carries none. The child keeps the last PATH, so a build step
// working on a copy of the source cannot reach a program in the original
// through PATH, which the copy's own guard would not reject.
func withUntrustedPathDropped(ctx context.Context, env []string) []string {
	roots := execguard.UntrustedRoots(ctx)
	if len(roots) == 0 {
		return env
	}
	pathList, ok := lastEnvValue(env, envPathKey)
	if !ok {
		return env
	}
	guard := execguard.NewRepoGuard(roots[0], roots[1:]...)
	return append(env, envPathKey+"="+guard.SanitizePath(pathList))
}

// lastEnvValue returns the value exec uses for key in env, a list of
// KEY=VALUE entries in which the last duplicate wins.
func lastEnvValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}
