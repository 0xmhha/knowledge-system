package lspbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

// The hardened launch path. Language servers index untrusted repositories,
// and several of them run repository code by default (rust-analyzer runs
// build.rs and proc-macros, jdtls imports Gradle/Maven builds,
// typescript-language-server prefers the repository's own tsserver). Each
// launch therefore gets:
//
//   - an allowlisted environment with no inherited secrets and a PATH without
//     relative or in-repository entries,
//   - a private HOME, XDG and TMPDIR tree that is removed on Close,
//   - a working directory inside that tree instead of the repository root,
//   - its own process group, killed on Close or cancellation,
//   - a bounded initialize handshake (DefaultInitializeTimeout) and the
//     32 MiB frame cap of ReadFrame, with stderr discarded,
//   - server settings that switch off build scripts, project imports, plugin
//     loading and type acquisition (hardenedProfileFor).
//
// execguard.Runner covers run-to-completion commands only; a language server
// is a long-lived stdio process, so this file reuses execguard's environment
// primitives and applies the same isolation to a streaming process.

const (
	// DefaultInitializeTimeout bounds the initialize handshake of a launched
	// language server so a hung server cannot stall a build.
	DefaultInitializeTimeout = 60 * time.Second

	methodWorkspaceConfiguration = "workspace/configuration"

	sessionDirPattern = "cks-lsp-*"
	privateDirPerm    = 0o700
	processWaitDelay  = 2 * time.Second

	// maxRustupSettingsBytes caps the rustup settings file read when pinning
	// the toolchain; the real file is a few hundred bytes.
	maxRustupSettingsBytes = 64 << 10

	nodeModulesDir = "node_modules"

	// envRustc and rustcProgram pin the compiler cargo runs; see hardeningEnv.
	envRustc     = "RUSTC"
	rustcProgram = "rustc"
)

// Server binary names that have a hardened launch profile.
const (
	binRustAnalyzer     = "rust-analyzer"
	binJDTLS            = "jdtls"
	binClangd           = "clangd"
	binTSGo             = "tsgo"
	binTSLanguageServer = "typescript-language-server"
)

// hardenedPassthroughEnvKeys name toolchain install locations a server needs
// to find its runtime. They hold directory paths or toolchain names, never
// credentials.
var hardenedPassthroughEnvKeys = []string{
	"JAVA_HOME",
	"CARGO_HOME",
	"RUSTUP_HOME",
	"RUSTUP_TOOLCHAIN",
	"GOROOT",
	"NVM_DIR",
	"PYENV_ROOT",
	"VIRTUAL_ENV",
	"CONDA_PREFIX",
}

// homeRelativeToolchainDirs are toolchain homes whose default location is
// under the real HOME. The server gets a private HOME, so when the parent
// leaves one unset it is pinned to its real default location.
var homeRelativeToolchainDirs = map[string]string{
	"CARGO_HOME":  ".cargo",
	"RUSTUP_HOME": ".rustup",
	"PYENV_ROOT":  ".pyenv",
}

// clangdHardeningArgs turn off .clangd project/user config and clang-tidy.
// clangd runs a compiler driver only when it matches --query-driver, which
// hardenClangdArgs always strips, so no compiler from compile_commands.json
// is executed.
var clangdHardeningArgs = []string{
	"--enable-config=false",
	"--clang-tidy=false",
	"--background-index=false",
}

// hardeningEnv switches off code-execution hooks a repository can reach
// through files it ships: .cargo/config.toml rustc wrappers, toolchain
// installs named by rust-toolchain.toml, cwd-relative Python imports, npm
// lifecycle scripts, and git hooks or fsmonitor commands in .git/config.
func hardeningEnv() map[string]string {
	env := map[string]string{
		// An empty value overrides build.rustc-wrapper and
		// build.rustc-workspace-wrapper from any .cargo/config.toml.
		"RUSTC_WRAPPER":           "",
		"RUSTC_WORKSPACE_WRAPPER": "",
		// A bare name overrides build.rustc, which a repository could point
		// at its own program; cargo metadata runs rustc for target info.
		// Cargo resolves a bare name through the sanitized PATH.
		envRustc:              rustcProgram,
		"RUSTUP_AUTO_INSTALL": "0",
		// Python 3.11+: keep the working directory off sys.path, so a
		// server's interpreter probe (python -c) cannot import repo files.
		"PYTHONSAFEPATH":            "1",
		"PYTHONNOUSERSITE":          "1",
		"PYTHONDONTWRITEBYTECODE":   "1",
		"NPM_CONFIG_IGNORE_SCRIPTS": "true",
	}
	maps.Copy(env, execguard.CargoIsolatedEnv())
	maps.Copy(env, execguard.GitIsolatedEnv())
	return env
}

// rootGuard reports whether a path lies inside the indexed repository,
// comparing both the lexical and the symlink-resolved form of each side.
type rootGuard struct {
	roots []string
}

func newRootGuard(root string) rootGuard {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = filepath.Clean(root)
	}
	roots := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		roots = append(roots, real)
	}
	return rootGuard{roots: roots}
}

func (g rootGuard) contains(path string) bool {
	candidates := []string{filepath.Clean(path)}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		candidates = append(candidates, real)
	}
	for _, root := range g.roots {
		for _, cand := range candidates {
			if isWithin(cand, root) {
				return true
			}
		}
	}
	return false
}

func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// sessionDirs is the private directory tree of one launched server.
type sessionDirs struct {
	root      string
	home      string
	config    string
	cache     string
	data      string
	state     string
	tmp       string
	work      string
	jdtlsData string
}

func newSessionDirs() (sessionDirs, error) {
	root, err := os.MkdirTemp("", sessionDirPattern)
	if err != nil {
		return sessionDirs{}, fmt.Errorf("lspbridge: create session dir: %w", err)
	}
	d := sessionDirs{
		root:      root,
		home:      filepath.Join(root, "home"),
		config:    filepath.Join(root, "config"),
		cache:     filepath.Join(root, "cache"),
		data:      filepath.Join(root, "data"),
		state:     filepath.Join(root, "state"),
		tmp:       filepath.Join(root, "tmp"),
		work:      filepath.Join(root, "work"),
		jdtlsData: filepath.Join(root, "jdtls-data"),
	}
	for _, dir := range []string{d.home, d.config, d.cache, d.data, d.state, d.tmp, d.work, d.jdtlsData} {
		if err := os.MkdirAll(dir, privateDirPerm); err != nil {
			d.remove()
			return sessionDirs{}, fmt.Errorf("lspbridge: create session dir: %w", err)
		}
	}
	return d, nil
}

func (d sessionDirs) remove() {
	if d.root != "" {
		_ = os.RemoveAll(d.root)
	}
}

// hardenedEnv builds the environment of a launched server from the execguard
// baseline, the toolchain passthrough keys, the private session tree and
// hardeningEnv. Nothing else from the parent environment is inherited.
func hardenedEnv(guard rootGuard, dirs sessionDirs) []string {
	env := make(map[string]string)
	for _, k := range execguard.DefaultAllowedEnvKeys() {
		if v, ok := os.LookupEnv(k); ok && k != "" {
			env[k] = v
		}
	}
	for _, k := range hardenedPassthroughEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	if realHome, err := os.UserHomeDir(); err == nil && realHome != "" {
		for key, rel := range homeRelativeToolchainDirs {
			if _, set := env[key]; set {
				continue
			}
			if dir := filepath.Join(realHome, rel); isDir(dir) {
				env[key] = dir
			}
		}
	}
	if _, set := env["RUSTUP_TOOLCHAIN"]; !set {
		// Pinning the user's default toolchain makes rustup ignore a
		// rust-toolchain.toml in the repository, which may name a toolchain
		// to install or point at an arbitrary local toolchain path.
		if tc := rustupDefaultToolchain(env["RUSTUP_HOME"]); tc != "" {
			env["RUSTUP_TOOLCHAIN"] = tc
		}
	}
	if pathVal, ok := env["PATH"]; ok {
		env["PATH"] = sanitizePathList(pathVal, guard)
	}

	env["HOME"] = dirs.home
	env["XDG_CONFIG_HOME"] = dirs.config
	env["XDG_CACHE_HOME"] = dirs.cache
	env["XDG_DATA_HOME"] = dirs.data
	env["XDG_STATE_HOME"] = dirs.state
	env["TMPDIR"] = dirs.tmp
	// The JVM takes user.home from the password database, not $HOME, so
	// jdtls would otherwise read and write the real ~/.m2 and ~/.gradle.
	if !strings.ContainsAny(dirs.home, " \t\n\"'") {
		env["JDK_JAVA_OPTIONS"] = "-Duser.home=" + dirs.home
	}
	hardening := hardeningEnv()
	maps.Copy(env, hardening)
	// Defense in depth: only hardeningEnv may set a blocked key, and only to
	// its neutral value.
	for k := range blockedLSPEnvKeys {
		if _, neutral := hardening[k]; !neutral {
			delete(env, k)
		}
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// sanitizePathList drops empty, relative, and in-repository entries from a
// PATH value so neither the server nor a #! interpreter lookup (for example
// "/usr/bin/env node") can resolve a program shipped by the repository.
func sanitizePathList(pathVal string, guard rootGuard) string {
	var kept []string
	for _, entry := range filepath.SplitList(pathVal) {
		if entry == "" || !filepath.IsAbs(entry) || guard.contains(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// rustupDefaultToolchain returns default_toolchain from rustup's settings
// file, or "" when it cannot be read or does not look like a toolchain name.
func rustupDefaultToolchain(rustupHome string) string {
	if rustupHome == "" {
		return ""
	}
	path := filepath.Join(rustupHome, "settings.toml")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRustupSettingsBytes {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(io.LimitReader(f, maxRustupSettingsBytes))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), "=")
		if !ok || strings.TrimSpace(key) != "default_toolchain" {
			continue
		}
		name := strings.Trim(strings.TrimSpace(val), `"'`)
		if isToolchainName(name) {
			return name
		}
		return ""
	}
	return ""
}

func isToolchainName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return false
		}
	}
	return true
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// resolveServerBinary finds binary on PATH and refuses one that lives inside
// the indexed repository.
func resolveServerBinary(binary string, guard rootGuard) (string, error) {
	resolved, err := exec.LookPath(binary)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrServerUnavailable, binary)
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrServerUnavailable, binary, err)
	}
	if guard.contains(abs) {
		return "", fmt.Errorf("%w: %s resolves inside the indexed repository", ErrServerUnavailable, binary)
	}
	return abs, nil
}

// hardenedProfile is the per-server part of a hardened launch.
type hardenedProfile struct {
	args        []string
	initOptions map[string]any
	settings    map[string]any
}

// serverName returns the spec binary name without directory or extension.
func serverName(binary string) string {
	base := filepath.Base(binary)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// hardenedProfileFor returns the arguments and settings that turn off code
// execution for the server named by spec. Servers without a dedicated
// profile (pyright, basedpyright, custom specs) run with the shared hardened
// environment only.
func hardenedProfileFor(spec BinaryCommand, binaryPath string, guard rootGuard, dirs sessionDirs) (hardenedProfile, error) {
	args := append([]string(nil), spec.Args...)
	switch serverName(spec.Binary) {
	case binRustAnalyzer:
		return hardenedProfile{
			args:        args,
			initOptions: rustAnalyzerSettings(),
			settings:    map[string]any{binRustAnalyzer: rustAnalyzerSettings()},
		}, nil
	case binJDTLS:
		return hardenedProfile{
			args:        withJDTLSDataDir(args, dirs.jdtlsData),
			initOptions: map[string]any{"settings": map[string]any{"java": jdtlsJavaSettings()}},
			settings:    map[string]any{"java": jdtlsJavaSettings()},
		}, nil
	case binClangd:
		return hardenedProfile{args: hardenClangdArgs(args)}, nil
	case binTSLanguageServer:
		tsserver, err := resolveBundledTSServer(binaryPath, guard)
		if err != nil {
			return hardenedProfile{}, err
		}
		return hardenedProfile{
			args:        args,
			initOptions: tsLanguageServerInitOptions(tsserver),
			settings:    typescriptSettings(),
		}, nil
	case binTSGo:
		return hardenedProfile{args: args, settings: typescriptSettings()}, nil
	default:
		return hardenedProfile{args: args}, nil
	}
}

// rustAnalyzerSettings turns off build.rs execution, proc-macro expansion,
// cargo check on save and manifest-triggered reloads, and clears rustc
// wrappers for every cargo invocation rust-analyzer makes.
func rustAnalyzerSettings() map[string]any {
	return map[string]any{
		"cargo": map[string]any{
			"buildScripts": map[string]any{"enable": false},
			"autoreload":   false,
			"extraEnv": map[string]any{
				"RUSTC_WRAPPER":           "",
				"RUSTC_WORKSPACE_WRAPPER": "",
				envRustc:                  rustcProgram,
				"CARGO_NET_OFFLINE":       "true",
			},
		},
		"procMacro":   map[string]any{"enable": false},
		"checkOnSave": false,
	}
}

// jdtlsJavaSettings turns off Gradle and Maven project import (which runs
// build scripts and wrapper downloads), annotation processing and autobuild.
func jdtlsJavaSettings() map[string]any {
	return map[string]any{
		"import": map[string]any{
			"gradle": map[string]any{
				"enabled":              false,
				"wrapper":              map[string]any{"enabled": false},
				"offline":              map[string]any{"enabled": true},
				"annotationProcessing": map[string]any{"enabled": false},
			},
			"maven": map[string]any{
				"enabled": false,
				"offline": map[string]any{"enabled": true},
			},
		},
		"autobuild":     map[string]any{"enabled": false},
		"configuration": map[string]any{"updateBuildConfiguration": "disabled"},
	}
}

// typescriptSettings turns off automatic type acquisition, which installs
// @types packages with npm, under both the current and the legacy key.
func typescriptSettings() map[string]any {
	return map[string]any{
		"js/ts": map[string]any{
			"tsserver": map[string]any{
				"automaticTypeAcquisition": map[string]any{"enabled": false},
			},
		},
		"typescript": map[string]any{"disableAutomaticTypeAcquisition": true},
	}
}

// tsLanguageServerInitOptions pins tsserver to an install outside the
// repository (typescript-language-server otherwise prefers the workspace's
// node_modules/typescript, which is repository code), loads no global
// plugins and turns off automatic type acquisition.
func tsLanguageServerInitOptions(tsserverPath string) map[string]any {
	return map[string]any{
		"disableAutomaticTypingAcquisition": true,
		"plugins":                           []any{},
		"tsserver":                          map[string]any{"path": tsserverPath},
	}
}

// resolveBundledTSServer finds the tsserver.js that Node would resolve for
// require("typescript") from the server's own install, skipping any copy
// inside the repository.
func resolveBundledTSServer(binaryPath string, guard rootGuard) (string, error) {
	real := binaryPath
	if r, err := filepath.EvalSymlinks(binaryPath); err == nil {
		real = r
	}
	dir := filepath.Dir(real)
	for {
		if filepath.Base(dir) != nodeModulesDir {
			cand := filepath.Join(dir, nodeModulesDir, "typescript", "lib", "tsserver.js")
			if isRegularFile(cand) && !guard.contains(cand) {
				return cand, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("%w: %s has no TypeScript install outside the repository", ErrServerUnavailable, binTSLanguageServer)
}

// hardenClangdArgs removes any --query-driver, config or clang-tidy flag from
// args and appends clangdHardeningArgs.
func hardenClangdArgs(args []string) []string {
	out := make([]string, 0, len(args)+len(clangdHardeningArgs))
	skipValue := false
	for _, a := range args {
		if skipValue {
			skipValue = false
			continue
		}
		name, hasValue := flagName(a)
		switch name {
		case "query-driver":
			skipValue = !hasValue
			continue
		case "enable-config", "clang-tidy", "background-index":
			continue
		}
		out = append(out, a)
	}
	return append(out, clangdHardeningArgs...)
}

// flagName returns the option name of a "-name", "--name" or "--name=value"
// argument and whether the value is attached.
func flagName(arg string) (string, bool) {
	if !strings.HasPrefix(arg, "-") {
		return "", false
	}
	trimmed := strings.TrimLeft(arg, "-")
	name, _, hasValue := strings.Cut(trimmed, "=")
	return name, hasValue
}

// withJDTLSDataDir replaces any -data argument with dataDir so the Eclipse
// workspace metadata lands in the private session tree.
func withJDTLSDataDir(args []string, dataDir string) []string {
	out := make([]string, 0, len(args)+2)
	skipValue := false
	for _, a := range args {
		if skipValue {
			skipValue = false
			continue
		}
		if name, hasValue := flagName(a); name == "data" {
			skipValue = !hasValue
			continue
		}
		out = append(out, a)
	}
	return append(out, "-data", dataDir)
}

// configurationResult answers a workspace/configuration request with one
// entry per requested item, looked up in settings by section.
func configurationResult(settings map[string]any, params json.RawMessage) []any {
	var req struct {
		Items []struct {
			Section string `json:"section"`
		} `json:"items"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return []any{}
	}
	out := make([]any, len(req.Items))
	for i, item := range req.Items {
		out[i] = lookupSection(settings, item.Section)
	}
	return out
}

// lookupSection returns the value at section, trying the whole section as a
// key first (sections such as "js/ts" are literal keys) and then as a
// dot-separated path. It returns nil when nothing matches.
func lookupSection(settings map[string]any, section string) any {
	if section == "" {
		return settings
	}
	if v, ok := settings[section]; ok {
		return v
	}
	var cur any = settings
	for _, part := range strings.Split(section, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		if cur, ok = m[part]; !ok {
			return nil
		}
	}
	return cur
}

// startHardenedSession launches spec for root through the hardened launch
// path and completes the initialize handshake within DefaultInitializeTimeout.
func startHardenedSession(ctx context.Context, root string, spec BinaryCommand) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	guard := newRootGuard(root)
	binaryPath, err := resolveServerBinary(spec.Binary, guard)
	if err != nil {
		return nil, err
	}
	dirs, err := newSessionDirs()
	if err != nil {
		return nil, err
	}
	profile, err := hardenedProfileFor(spec, binaryPath, guard, dirs)
	if err != nil {
		dirs.remove()
		return nil, err
	}
	client, err := startHardenedProcess(binaryPath, profile, guard, dirs)
	if err != nil {
		dirs.remove()
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, DefaultInitializeTimeout)
	defer cancel()
	if _, err := client.Initialize(initCtx, PathToURI(root)); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("lspbridge: initialize %s: %w", spec.Binary, err)
	}
	return client, nil
}

// startHardenedProcess starts binaryPath in its own process group with the
// hardened environment and the session work directory, and attaches a Client
// whose Close kills the group and removes the session tree.
func startHardenedProcess(binaryPath string, profile hardenedProfile, guard rootGuard, dirs sessionDirs) (*Client, error) {
	// The process outlives the request that launched it; Router.Close, LRU
	// eviction and Client.Close own its lifetime through cancelProc.
	procCtx, cancelProc := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, binaryPath, profile.args...)
	configureLSPProcessGroup(cmd)
	cmd.WaitDelay = processWaitDelay
	cmd.Dir = dirs.work
	cmd.Env = hardenedEnv(guard, dirs)
	cmd.Stderr = io.Discard

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancelProc()
		return nil, fmt.Errorf("lspbridge: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancelProc()
		_ = stdin.Close()
		return nil, fmt.Errorf("lspbridge: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancelProc()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("lspbridge: start %s: %w", binaryPath, err)
	}

	c := newClient(stdin, stdout, cmd, launchConfig{
		initOptions: profile.initOptions,
		settings:    profile.settings,
		cleanup: func() {
			cancelProc()
			dirs.remove()
		},
	})
	go func() {
		c.procDone <- cmd.Wait()
		close(c.procDone)
	}()
	return c, nil
}
