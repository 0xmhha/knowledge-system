package execguard

import (
	"bufio"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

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
	toolchain := os.Getenv(envRustupToolchain)
	if toolchain == "" {
		toolchain = rustupDefaultToolchain(env[envRustupHome])
	}
	if toolchain != "" {
		env[envRustupToolchain] = toolchain
	}
	return env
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
		key, val, ok := strings.Cut(sc.Text(), "=")
		if !ok || strings.TrimSpace(key) != rustupDefaultKey {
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
