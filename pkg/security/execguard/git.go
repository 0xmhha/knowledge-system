package execguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// gitBinary is resolved through the allowlisted PATH.
	gitBinary = "git"

	// maxGitFilterDrivers bounds the overrides one invocation carries. Each
	// driver adds four environment entries, and the setup guardian protocol
	// carries the environment in a 64 KiB payload.
	maxGitFilterDrivers = 64

	// maxGitConfigListBytes caps the driver inventory output.
	maxGitConfigListBytes int64 = 1 << 20

	gitConfigCountKey  = "GIT_CONFIG_COUNT"
	gitConfigKeyPrefix = "GIT_CONFIG_KEY_"
	gitConfigValPrefix = "GIT_CONFIG_VALUE_"

	gitFilterSection = "filter."
	gitWorktreeKey   = "core.worktree"
	gitConfigNoMatch = 1
)

// ErrUnsafeGitArgs is returned when a git command line asks for a subcommand
// or option that PrepareGit cannot run safely against an untrusted repository.
var ErrUnsafeGitArgs = errors.New("execguard: unsafe git arguments")

// GitConfig is one trusted git configuration override. Overrides are passed
// with command-line scope, so they take precedence over repository-local
// configuration for single-valued keys.
type GitConfig struct {
	Key   string
	Value string
}

// GitInvocation is a hardened git command line and the environment it needs.
type GitInvocation struct {
	// Args follow the git binary: global options, -C <repo>, the
	// subcommand, its safety flags, then the caller's arguments.
	Args []string
	// Env holds overrides to merge over the allowlisted base environment.
	Env map[string]string
}

// gitIsolatedVars are set for every git child. Each disables a source of
// configuration or a side channel that the repository or the operator's
// account could otherwise feed into the subprocess.
var gitIsolatedVars = map[string]string{
	"GIT_CONFIG_NOSYSTEM": "1",
	"GIT_CONFIG_GLOBAL":   os.DevNull,
	"GIT_ATTR_NOSYSTEM":   "1",
	"GIT_TERMINAL_PROMPT": "0",
	"GIT_LFS_SKIP_SMUDGE": "1",
	// A partial clone fetches missing objects from its promisor remote,
	// which runs the remote's configured upload-pack command.
	"GIT_NO_LAZY_FETCH": "1",
	// Read-only commands must not rewrite the index of the inspected repo.
	"GIT_OPTIONAL_LOCKS": "0",
	// Overrides core.pager and pager.<cmd>; "cat" disables paging.
	"GIT_PAGER": "cat",
	// Override environment and repository-local SSH, proxy, askpass, and
	// editor channels. GIT_PROXY_COMMAND overrides core.gitProxy, which
	// ignores GIT_CONFIG overrides.
	"GIT_SSH_COMMAND":   "false",
	"GIT_SSH":           "false",
	"GIT_PROXY_COMMAND": "false",
	"GIT_ASKPASS":       "",
	"SSH_ASKPASS":       "",
	"GIT_EDITOR":        "false",
}

// gitHardeningConfig neutralizes configuration keys whose value is a command
// git may run on its own. Repository-local configuration cannot be switched
// off with the environment, so each key is overridden explicitly.
var gitHardeningConfig = []GitConfig{
	{Key: "core.fsmonitor", Value: "false"},
	{Key: "core.hooksPath", Value: os.DevNull},
	{Key: "core.pager", Value: "cat"},
	{Key: "core.editor", Value: "false"},
	{Key: "core.sshCommand", Value: "false"},
	{Key: "core.gitProxy", Value: ""},
	{Key: "core.askPass", Value: ""},
	{Key: "core.alternateRefsCommand", Value: ""},
	{Key: "credential.helper", Value: ""},
	{Key: "uploadpack.packObjectsHook", Value: ""},
	{Key: "log.showSignature", Value: "false"},
	{Key: "gpg.program", Value: os.DevNull},
	{Key: "gpg.openpgp.program", Value: os.DevNull},
	{Key: "gpg.x509.program", Value: os.DevNull},
	{Key: "gpg.ssh.program", Value: os.DevNull},
	{Key: "protocol.file.allow", Value: "never"},
	{Key: "protocol.ext.allow", Value: "never"},
	{Key: "protocol.ssh.allow", Value: "never"},
	{Key: "protocol.git.allow", Value: "never"},
	{Key: "protocol.http.allow", Value: "never"},
	{Key: "protocol.https.allow", Value: "never"},
	{Key: "submodule.recurse", Value: "false"},
	{Key: "gc.auto", Value: "0"},
	{Key: "maintenance.auto", Value: "false"},
}

// gitRepoConfig applies only to direct repository operations. It is not in
// GitIsolatedEnv because go commands share that environment and may fetch
// modules over https.
var gitRepoConfig = []GitConfig{
	{Key: "protocol.allow", Value: "never"},
	{Key: "protocol.ftp.allow", Value: "never"},
	{Key: "protocol.ftps.allow", Value: "never"},
	{Key: "protocol.fd.allow", Value: "never"},
}

// gitPolicy says how PrepareGit hardens one subcommand.
type gitPolicy struct {
	// flags are inserted right after the subcommand name.
	flags []string
	// convertsContent marks subcommands that can pass file content through
	// filter drivers. PrepareGit neutralizes every driver the repository
	// defines before running them.
	convertsContent bool
}

var (
	// A repository can select a diff driver through .gitattributes and
	// define its textconv or external command, and diff.submodule=diff runs
	// a child diff under the submodule's own configuration.
	gitNoDiffDrivers = []string{"--no-ext-diff", "--no-textconv", "--submodule=short"}
	// A child git in a submodule reads that submodule's configuration,
	// which the parent's overrides do not cover.
	gitNoSubmoduleRecursion = []string{"--no-recurse-submodules"}
)

// gitPolicies is the allowlist of subcommands PrepareGit runs. A subcommand
// that is not listed is refused rather than run without review.
var gitPolicies = map[string]gitPolicy{
	"bundle":     {},
	"config":     {},
	"fsck":       {},
	"init":       {},
	"reflog":     {flags: gitNoDiffDrivers},
	"rev-list":   {},
	"rev-parse":  {},
	"update-ref": {},
	"log":        {flags: gitNoDiffDrivers},
	"show":       {flags: gitNoDiffDrivers},
	"diff":       {flags: gitNoDiffDrivers, convertsContent: true},
	"fetch":      {flags: gitNoSubmoduleRecursion},
	"checkout":   {flags: gitNoSubmoduleRecursion, convertsContent: true},
	"reset":      {flags: gitNoSubmoduleRecursion, convertsContent: true},
	"ls-files":   {convertsContent: true},
	"status":     {flags: []string{"--ignore-submodules=dirty"}, convertsContent: true},
	"worktree":   {convertsContent: true},
}

// gitUnsafeArgs re-enable what the policy flags disable.
var gitUnsafeArgs = map[string]struct{}{
	"--ext-diff":             {},
	"--textconv":             {},
	"--filters":              {},
	"--recurse-submodules":   {},
	"--submodule=diff":       {},
	"--ignore-submodules":    {},
	"--no-ignore-submodules": {},
}

// GitIsolatedEnv returns environment overrides for any process that may run
// git against an untrusted repository: system and global configuration are
// ignored, prompts, pagers, lazy fetches and LFS smudging are disabled, and
// configuration keys that name commands (hooks, fsmonitor, signature
// programs, credential helpers, askpass) are overridden. It cannot cover
// drivers whose names the repository chooses; use PrepareGit or RunGit for
// direct git invocations.
func GitIsolatedEnv() map[string]string {
	env := maps.Clone(gitIsolatedVars)
	maps.Copy(env, gitConfigEnv(gitHardeningConfig))
	return env
}

// PrepareGit builds a git command line for repoDir that does not run
// commands named by the repository's own configuration. args must start with
// the subcommand; git global options are refused. The returned Env must be
// used with an isolated HOME (see MakeIsolatedHome).
//
// For subcommands that can convert file content, PrepareGit lists the filter
// drivers the repository defines, in the same hardened environment and the
// same -C context as the command, and overrides each driver's commands with
// an empty value. trusted overrides are applied last.
//
// The returned error wraps ErrUnsafeGitArgs when the subcommand or one of
// its options is not allowed.
func (r *Runner) PrepareGit(ctx context.Context, repoDir string, args []string, trusted ...GitConfig) (GitInvocation, error) {
	if strings.TrimSpace(repoDir) == "" {
		return GitInvocation{}, fmt.Errorf("%w: empty repository directory", ErrUnsafeGitArgs)
	}
	policy, err := gitPolicyFor(args)
	if err != nil {
		return GitInvocation{}, err
	}
	config := slices.Concat(gitHardeningConfig, gitRepoConfig)
	if policy.convertsContent {
		drivers, worktrees, err := r.repoConfigInventory(ctx, repoDir)
		if err != nil {
			return GitInvocation{}, err
		}
		if err := r.verifyWorktreesWithinRepo(ctx, repoDir, worktrees); err != nil {
			return GitInvocation{}, err
		}
		config = append(config, neutralizeFilterDrivers(drivers)...)
	}
	config = append(config, trusted...)

	env := maps.Clone(gitIsolatedVars)
	maps.Copy(env, gitConfigEnv(config))
	env["GIT_ALLOW_PROTOCOL"] = allowedGitProtocols(trusted)

	argv := make([]string, 0, 4+len(policy.flags)+len(args))
	argv = append(argv, "--no-pager", "-C", repoDir, args[0])
	argv = append(argv, policy.flags...)
	argv = append(argv, args[1:]...)
	return GitInvocation{Args: argv, Env: env}, nil
}

// RunGit runs git against repoDir with PrepareGit's hardening and an
// isolated HOME. opts.ExtraEnv is applied before the git overrides, which
// win on conflict. opts.RepoRoot defaults to repoDir, so git itself is
// resolved outside the repository and runs with a sanitized PATH.
func (r *Runner) RunGit(ctx context.Context, repoDir string, args []string, opts Options, trusted ...GitConfig) (Result, error) {
	inv, err := r.PrepareGit(ctx, repoDir, args, trusted...)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	extra := make(map[string]string, len(opts.ExtraEnv)+len(inv.Env))
	maps.Copy(extra, opts.ExtraEnv)
	maps.Copy(extra, inv.Env)
	opts.ExtraEnv = extra
	opts.IsolatedHome = true
	if opts.RepoRoot == "" {
		opts.RepoRoot = repoDir
	}
	return r.Run(ctx, gitBinary, inv.Args, opts)
}

func gitPolicyFor(args []string) (gitPolicy, error) {
	if len(args) == 0 {
		return gitPolicy{}, fmt.Errorf("%w: missing subcommand", ErrUnsafeGitArgs)
	}
	sub := args[0]
	policy, ok := gitPolicies[sub]
	if !ok {
		return gitPolicy{}, fmt.Errorf("%w: subcommand %q is not allowed", ErrUnsafeGitArgs, sub)
	}
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		if _, bad := gitUnsafeArgs[arg]; bad ||
			strings.HasPrefix(arg, "--recurse-submodules=") ||
			strings.HasPrefix(arg, "--ignore-submodules=") {
			return gitPolicy{}, fmt.Errorf("%w: option %q", ErrUnsafeGitArgs, arg)
		}
	}
	switch sub {
	case "config":
		if err := checkConfigArgs(args[1:]); err != nil {
			return gitPolicy{}, err
		}
	case "worktree":
		if err := checkWorktreeArgs(args[1:]); err != nil {
			return gitPolicy{}, err
		}
	}
	return policy, nil
}

// checkConfigArgs refuses editor invocations (-e, --edit, bundled short flags
// with 'e', and the Git 2.46+ "config edit" subcommand) so core.editor and
// GIT_EDITOR cannot be reached through PrepareGit.
func checkConfigArgs(args []string) error {
	skipNext := false
	hasActionFlag := false
	seenPositional := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if arg == "--" {
			break
		}
		switch arg {
		case "-f", "--file", "-t", "--type", "--value", "--default", "--blob":
			skipNext = true
			continue
		case "-e", "--edit":
			return fmt.Errorf("%w: option %q", ErrUnsafeGitArgs, arg)
		case "-l", "--list", "--get", "--get-all", "--get-regexp", "--get-urlmatch",
			"--get-color", "--get-colorbool", "--unset", "--unset-all",
			"--replace-all", "--add", "--rename-section", "--remove-section":
			hasActionFlag = true
			continue
		}
		if strings.HasPrefix(arg, "--edit=") {
			return fmt.Errorf("%w: option %q", ErrUnsafeGitArgs, arg)
		}
		if strings.HasPrefix(arg, "-") {
			if !strings.HasPrefix(arg, "--") &&
				!strings.HasPrefix(arg, "-f") &&
				!strings.HasPrefix(arg, "-t") &&
				strings.ContainsRune(arg[1:], 'e') {
				return fmt.Errorf("%w: option %q", ErrUnsafeGitArgs, arg)
			}
			continue
		}
		if !seenPositional {
			seenPositional = true
			if !hasActionFlag && arg == "edit" {
				return fmt.Errorf("%w: config subcommand %q is not allowed", ErrUnsafeGitArgs, arg)
			}
		}
	}
	return nil
}

// checkWorktreeArgs admits only the forms whose content conversion runs in
// the caller's -C context. "worktree add" checks out through a child process
// in the new worktree, where conditional includes (includeIf "gitdir:...")
// can define drivers the parent context never saw; callers must add with
// --no-checkout and then run "reset --hard" with -C set to the new worktree.
// "worktree remove" without --force runs "git status" in the worktree.
func checkWorktreeArgs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: worktree needs an action", ErrUnsafeGitArgs)
	}
	switch args[0] {
	case "add":
		if !slices.Contains(args[1:], "--no-checkout") {
			return fmt.Errorf("%w: worktree add requires --no-checkout", ErrUnsafeGitArgs)
		}
	case "remove":
		if !slices.Contains(args[1:], "--force") {
			return fmt.Errorf("%w: worktree remove requires --force", ErrUnsafeGitArgs)
		}
	case "list", "prune":
	default:
		return fmt.Errorf("%w: worktree %q is not allowed", ErrUnsafeGitArgs, args[0])
	}
	return nil
}

// repoConfigInventory lists filter driver names and core.worktree values
// defined by any configuration visible from repoDir, including included files.
func (r *Runner) repoConfigInventory(ctx context.Context, repoDir string) (drivers []string, worktrees []string, err error) {
	res, err := r.Run(ctx, gitBinary, []string{
		"--no-pager", "-C", repoDir, "config", "-z", "--get-regexp", `^(filter\.|core\.worktree$)`,
	}, Options{
		IsolatedHome:   true,
		ExtraEnv:       GitIsolatedEnv(),
		MaxOutputBytes: maxGitConfigListBytes,
		RepoRoot:       repoDir,
	})
	if err != nil {
		if res.ExitCode == gitConfigNoMatch && len(res.Stdout) == 0 && ctx.Err() == nil {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("execguard: list git filter drivers in %s: %w: %s",
			repoDir, err, bytes.TrimSpace(res.Stderr))
	}
	if res.Truncated {
		return nil, nil, fmt.Errorf("execguard: git filter driver list in %s exceeds %d bytes", repoDir, maxGitConfigListBytes)
	}
	return parseRepoConfigInventory(res.Stdout)
}

func (r *Runner) verifyWorktreesWithinRepo(ctx context.Context, repoDir string, worktrees []string) error {
	if len(worktrees) == 0 {
		return nil
	}
	res, err := r.Run(ctx, gitBinary, []string{
		"--no-pager", "-C", repoDir, "rev-parse", "--absolute-git-dir",
	}, Options{
		IsolatedHome:   true,
		ExtraEnv:       GitIsolatedEnv(),
		MaxOutputBytes: maxGitConfigListBytes,
		RepoRoot:       repoDir,
	})
	if err != nil {
		return fmt.Errorf("execguard: resolve git dir in %s: %w: %s",
			repoDir, err, bytes.TrimSpace(res.Stderr))
	}
	gitDir := strings.TrimSpace(string(res.Stdout))
	for _, wt := range worktrees {
		if strings.TrimSpace(wt) == "" {
			return fmt.Errorf("%w: empty %s", ErrUnsafeGitArgs, gitWorktreeKey)
		}
		target := wt
		if !filepath.IsAbs(target) {
			target = filepath.Join(gitDir, target)
		}
		if _, err := SafePathWithinRoot(repoDir, target); err != nil {
			return fmt.Errorf("%w: %s %q escapes repository %s", ErrUnsafeGitArgs, gitWorktreeKey, wt, repoDir)
		}
	}
	return nil
}

// parseRepoConfigInventory parses `git config -z --get-regexp` output for
// filter.* driver names and core.worktree values.
func parseRepoConfigInventory(out []byte) (drivers []string, worktrees []string, err error) {
	var keyRecords []byte
	for _, record := range bytes.Split(out, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		key, val, hasVal := bytes.Cut(record, []byte{'\n'})
		if string(key) == gitWorktreeKey {
			if !hasVal {
				worktrees = append(worktrees, "")
			} else {
				worktrees = append(worktrees, string(val))
			}
			continue
		}
		keyRecords = append(keyRecords, key...)
		keyRecords = append(keyRecords, 0)
	}
	drivers, err = parseFilterDriverNames(keyRecords)
	if err != nil {
		return nil, nil, err
	}
	return drivers, worktrees, nil
}

// parseFilterDriverNames reads `git config -z --name-only` output. Keys are
// canonical: the section and variable are lower-case and the subsection,
// which is the driver name, keeps its bytes and may contain dots. The name
// may also be empty: git accepts [filter ""] (key filter..clean), and an
// empty filter= attribute selects it. Only a key without a subsection is
// not a driver.
func parseFilterDriverNames(out []byte) ([]string, error) {
	seen := make(map[string]struct{})
	for _, record := range bytes.Split(out, []byte{0}) {
		rest, ok := strings.CutPrefix(string(record), gitFilterSection)
		if !ok {
			continue
		}
		dot := strings.LastIndexByte(rest, '.')
		if dot < 0 {
			continue
		}
		seen[rest[:dot]] = struct{}{}
	}
	if len(seen) > maxGitFilterDrivers {
		return nil, fmt.Errorf("%w: repository defines %d filter drivers (limit %d)",
			ErrUnsafeGitArgs, len(seen), maxGitFilterDrivers)
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// allowedGitProtocols builds GIT_ALLOW_PROTOCOL from trusted protocol.<scheme>.allow
// overrides. By default it returns "" so git blocks every transport (including
// custom remote helpers) even when repository config sets protocol.<scheme>.allow=always.
func allowedGitProtocols(trusted []GitConfig) string {
	allowed := make(map[string]bool)
	var order []string
	for _, kv := range trusted {
		key := strings.ToLower(strings.TrimSpace(kv.Key))
		rest, ok := strings.CutPrefix(key, "protocol.")
		if !ok {
			continue
		}
		scheme, ok := strings.CutSuffix(rest, ".allow")
		if !ok || scheme == "" || strings.Contains(scheme, ".") {
			continue
		}
		val := strings.ToLower(strings.TrimSpace(kv.Value))
		enable := val == "always" || val == "user"
		if _, seen := allowed[scheme]; !seen {
			order = append(order, scheme)
		}
		allowed[scheme] = enable
	}
	var schemes []string
	for _, scheme := range order {
		if allowed[scheme] {
			schemes = append(schemes, scheme)
		}
	}
	return strings.Join(schemes, ":")
}

// neutralizeFilterDrivers overrides every command of each driver with an
// empty value, which git treats as "no filter". required=false keeps a
// neutralized driver from failing the command.
func neutralizeFilterDrivers(drivers []string) []GitConfig {
	out := make([]GitConfig, 0, 4*len(drivers))
	for _, name := range drivers {
		prefix := gitFilterSection + name + "."
		out = append(out,
			GitConfig{Key: prefix + "clean", Value: ""},
			GitConfig{Key: prefix + "smudge", Value: ""},
			GitConfig{Key: prefix + "process", Value: ""},
			GitConfig{Key: prefix + "required", Value: "false"},
		)
	}
	return out
}

// gitConfigEnv encodes overrides as GIT_CONFIG_COUNT/KEY/VALUE entries,
// which, unlike -c, keep a key containing '=' intact. Later entries win.
func gitConfigEnv(config []GitConfig) map[string]string {
	env := make(map[string]string, 2*len(config)+1)
	env[gitConfigCountKey] = strconv.Itoa(len(config))
	for i, kv := range config {
		n := strconv.Itoa(i)
		env[gitConfigKeyPrefix+n] = kv.Key
		env[gitConfigValPrefix+n] = kv.Value
	}
	return env
}
