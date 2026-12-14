package execguard

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrRustToolchainNotPinned reports that neither RUSTUP_TOOLCHAIN nor rustup's
// default_toolchain is set, so running a rustup-managed tool or a repository
// with a rust-toolchain override file would execute an untrusted toolchain.
var ErrRustToolchainNotPinned = errors.New("execguard: rustup toolchain is not pinned")

const (
	envCargoHome       = "CARGO_HOME"
	envRustupHome      = "RUSTUP_HOME"
	envRustupToolchain = "RUSTUP_TOOLCHAIN"

	// rustcProgram is the bare compiler name cargo is pinned to. Cargo
	// resolves it through the child's PATH, which Runner sanitizes when
	// Options.RepoRoot is set.
	rustcProgram = "rustc"

	rustupSettingsFile = "settings.toml"
	rustupDefaultKey   = "default_toolchain"

	// maxRustupSettingsBytes caps the rustup settings file read when pinning
	// the toolchain; the real file is a few hundred bytes.
	maxRustupSettingsBytes = 64 << 10
)

var rustToolchainOverrideFiles = []string{
	"rust-toolchain.toml",
	"rust-toolchain",
}

// rustHomeDefaults are the toolchain homes rustup and cargo use when the
// variable is unset, relative to the real HOME. A child with an isolated
// HOME would otherwise look for them in the empty private directory.
var rustHomeDefaults = map[string]string{
	envCargoHome:  ".cargo",
	envRustupHome: ".rustup",
}

// rustHardeningEnv overrides the commands a repository can name in the
// files it ships.
var rustHardeningEnv = map[string]string{
	// An empty value overrides build.rustc-wrapper and
	// build.rustc-workspace-wrapper from any .cargo/config.toml.
	"RUSTC_WRAPPER":           "",
	"RUSTC_WORKSPACE_WRAPPER": "",
	// A bare name overrides build.rustc, which a repository could point at
	// its own program; cargo metadata runs rustc for target information.
	"RUSTC": rustcProgram,
	// rustup must not install a toolchain a repository names.
	"RUSTUP_AUTO_INSTALL": "0",
}

// RustToolchainEnv returns environment overrides for cargo and rustc runs
// against an untrusted repository. It keeps cargo offline, clears rustc
// wrappers, pins RUSTC to a bare "rustc" so build.rustc in the
// repository's .cargo/config.toml is ignored, turns off rustup toolchain
// installs, and sets RUSTUP_TOOLCHAIN to the operator's choice (the
// parent's RUSTUP_TOOLCHAIN, else default_toolchain from rustup's
// settings.toml) so a rust-toolchain.toml in the repository cannot select
// a toolchain, including a local toolchain path. RUSTUP_TOOLCHAIN stays
// unset when neither exists, for example without rustup. CARGO_HOME and
// RUSTUP_HOME are set to the parent's values or their default directories
// under the real HOME, so rustup proxies find the installed toolchain when
// the child runs with an isolated HOME.
func RustToolchainEnv() map[string]string {
	env := CargoIsolatedEnv()
	maps.Copy(env, rustHardeningEnv)
	realHome, _ := os.UserHomeDir()
	for key, rel := range rustHomeDefaults {
		if v := os.Getenv(key); v != "" {
			env[key] = v
			continue
		}
		if realHome == "" {
			continue
		}
		if dir := filepath.Join(realHome, rel); isDirectory(dir) {
			env[key] = dir
		}
	}
	toolchain := strings.TrimSpace(os.Getenv(envRustupToolchain))
	if toolchain == "" {
		toolchain = rustupDefaultToolchain(env[envRustupHome])
	}
	if toolchain != "" {
		env[envRustupToolchain] = toolchain
	}
	return env
}

// RustToolchainEnvStrict behaves like RustToolchainEnv and additionally fails
// closed with ErrRustToolchainNotPinned when no operator toolchain is pinned
// (neither RUSTUP_TOOLCHAIN nor rustup's default_toolchain) and either repoDir
// contains a rust-toolchain override file or binaryPath is a rustup proxy.
func RustToolchainEnvStrict(repoDir, binaryPath string) (map[string]string, error) {
	env := RustToolchainEnv()
	if err := CheckRustToolchainSafety(repoDir, binaryPath, env); err != nil {
		return nil, err
	}
	return env, nil
}

// CheckRustToolchainSafety verifies that running binaryPath against repoDir
// with env cannot silently delegate toolchain selection to an untrusted
// repository's rust-toolchain.toml or rust-toolchain file.
func CheckRustToolchainSafety(repoDir, binaryPath string, env map[string]string) error {
	if strings.TrimSpace(env[envRustupToolchain]) != "" {
		return nil
	}
	if repoHasRustToolchainFile(repoDir) {
		return fmt.Errorf("%w: repository %s defines a rust-toolchain override file", ErrRustToolchainNotPinned, repoDir)
	}
	if isRustupProxy(binaryPath, env) {
		return fmt.Errorf("%w: %s is a rustup proxy", ErrRustToolchainNotPinned, binaryPath)
	}
	return nil
}

func repoHasRustToolchainFile(repoDir string) bool {
	if strings.TrimSpace(repoDir) == "" {
		return false
	}
	for _, name := range rustToolchainOverrideFiles {
		if _, err := os.Lstat(filepath.Join(repoDir, name)); err == nil {
			return true
		}
	}
	return false
}

func isRustupProxy(binaryPath string, env map[string]string) bool {
	if strings.TrimSpace(binaryPath) == "" {
		return false
	}
	realPath, evalErr := filepath.EvalSymlinks(binaryPath)
	if evalErr == nil && isRustupBinaryName(filepath.Base(realPath)) {
		return true
	}
	if binInfo, err := os.Stat(binaryPath); err == nil {
		for _, dir := range proxyCheckDirs(binaryPath, realPath) {
			if rustupInfo, rerr := os.Stat(filepath.Join(dir, rustupBinaryName())); rerr == nil && os.SameFile(binInfo, rustupInfo) {
				return true
			}
		}
	}
	if cargoHome := env[envCargoHome]; cargoHome != "" && env[envRustupHome] != "" {
		cargoBinDir := filepath.Clean(filepath.Join(cargoHome, "bin"))
		if sameDir(filepath.Dir(binaryPath), cargoBinDir) || (realPath != "" && sameDir(filepath.Dir(realPath), cargoBinDir)) {
			return true
		}
	}
	return false
}

func proxyCheckDirs(binaryPath, realPath string) []string {
	d1 := filepath.Dir(binaryPath)
	if realPath == "" {
		return []string{d1}
	}
	d2 := filepath.Dir(realPath)
	if d2 == d1 {
		return []string{d1}
	}
	return []string{d1, d2}
}

func sameDir(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ia, errA := os.Stat(ca)
	ib, errB := os.Stat(cb)
	return errA == nil && errB == nil && ia.IsDir() && ib.IsDir() && os.SameFile(ia, ib)
}

func rustupBinaryName() string {
	if runtime.GOOS == "windows" {
		return "rustup.exe"
	}
	return "rustup"
}

func isRustupBinaryName(base string) bool {
	return strings.EqualFold(strings.TrimSuffix(base, ".exe"), "rustup")
}

// rustupDefaultToolchain returns default_toolchain from rustup's settings
// file, or "" when it cannot be read or does not look like a toolchain name.
func rustupDefaultToolchain(rustupHome string) string {
	if rustupHome == "" {
		return ""
	}
	path := filepath.Join(rustupHome, rustupSettingsFile)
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
		line := strings.TrimSpace(stripTOMLInlineComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// In TOML, top-level keys precede any [table] header.
			break
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != rustupDefaultKey {
			continue
		}
		name := unquoteTOMLValue(val)
		if isToolchainName(name) {
			return name
		}
		return ""
	}
	return ""
}

func stripTOMLInlineComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func unquoteTOMLValue(val string) string {
	s := strings.TrimSpace(val)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// isToolchainName accepts channel and custom toolchain names, never a path
// or a dot-led name such as "..".
func isToolchainName(s string) bool {
	if s == "" || strings.HasPrefix(s, ".") {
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

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
