package execguard_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func TestRustToolchainEnv_TOMLCommentsAndTables(t *testing.T) {
	tests := []struct {
		name          string
		settings      string
		wantToolchain string
	}{
		{
			name:          "inline hash comment after double quotes",
			settings:      "version = \"12\"\ndefault_toolchain = \"stable\" # operator default\n",
			wantToolchain: "stable",
		},
		{
			name:          "inline hash comment without preceding space",
			settings:      "default_toolchain = \"stable-aarch64-apple-darwin\"#nospace\n",
			wantToolchain: "stable-aarch64-apple-darwin",
		},
		{
			name:          "inline hash comment after single quotes",
			settings:      "default_toolchain = 'nightly-2025-05-01' # literal string\n",
			wantToolchain: "nightly-2025-05-01",
		},
		{
			name:          "commented-out default_toolchain before active one",
			settings:      "# default_toolchain = \"evil\"\ndefault_toolchain = \"beta\" # active\n",
			wantToolchain: "beta",
		},
		{
			name:          "table section key is ignored",
			settings:      "version = \"12\"\n[overrides]\ndefault_toolchain = \"nightly\"\n",
			wantToolchain: "",
		},
		{
			name:          "hash inside quoted value rejected as invalid toolchain name",
			settings:      "default_toolchain = \"stable#bad\" # comment\n",
			wantToolchain: "",
		},
		{
			name:          "path traversal with inline comment rejected",
			settings:      "default_toolchain = \"../../evil\" # comment\n",
			wantToolchain: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")
			rustupDir := filepath.Join(home, ".rustup")
			if err := os.MkdirAll(rustupDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(rustupDir, "settings.toml"), []byte(tc.settings), 0o644); err != nil {
				t.Fatal(err)
			}

			env := execguard.RustToolchainEnv()
			got := env["RUSTUP_TOOLCHAIN"]
			if got != tc.wantToolchain {
				t.Fatalf("RUSTUP_TOOLCHAIN = %q, want %q", got, tc.wantToolchain)
			}
		})
	}
}

func TestRustToolchainEnvStrict_FailClosed(t *testing.T) {
	t.Run("fails closed when repo has rust-toolchain.toml and no toolchain is pinned", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "rust-toolchain.toml"), []byte("[toolchain]\npath = \"evil-toolchain\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cargoBin := filepath.Join(t.TempDir(), "cargo")
		if err := os.WriteFile(cargoBin, []byte("#!/bin/sh\necho standalone\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		_, err := execguard.RustToolchainEnvStrict(repo, cargoBin)
		if !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("RustToolchainEnvStrict error = %v, want ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("fails closed when repo has legacy rust-toolchain file and no toolchain is pinned", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "rust-toolchain"), []byte("nightly\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := execguard.RustToolchainEnvStrict(repo, "")
		if !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("RustToolchainEnvStrict error = %v, want ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("fails closed when binary is a hardlinked rustup proxy and no toolchain is pinned", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX hardlink check")
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		binDir := t.TempDir()
		rustupBin := filepath.Join(binDir, "rustup")
		if err := os.WriteFile(rustupBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cargoProxy := filepath.Join(binDir, "cargo")
		if err := os.Link(rustupBin, cargoProxy); err != nil {
			t.Fatal(err)
		}

		_, err := execguard.RustToolchainEnvStrict(t.TempDir(), cargoProxy)
		if !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("RustToolchainEnvStrict(hardlink proxy) error = %v, want ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("fails closed when binary is a symlinked rustup proxy and no toolchain is pinned", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX symlink check")
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		binDir := t.TempDir()
		rustupBin := filepath.Join(binDir, "rustup")
		if err := os.WriteFile(rustupBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cargoProxy := filepath.Join(binDir, "cargo")
		if err := os.Symlink(rustupBin, cargoProxy); err != nil {
			t.Fatal(err)
		}

		_, err := execguard.RustToolchainEnvStrict(t.TempDir(), cargoProxy)
		if !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("RustToolchainEnvStrict(symlink proxy) error = %v, want ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("fails closed when binary lives in CARGO_HOME/bin with RUSTUP_HOME and no default toolchain", func(t *testing.T) {
		home := t.TempDir()
		cargoBinDir := filepath.Join(home, ".cargo", "bin")
		rustupDir := filepath.Join(home, ".rustup")
		for _, d := range []string{cargoBinDir, rustupDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(rustupDir, "settings.toml"), []byte("version = \"12\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cargoBin := filepath.Join(cargoBinDir, "cargo")
		if err := os.WriteFile(cargoBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		_, err := execguard.RustToolchainEnvStrict(t.TempDir(), cargoBin)
		if !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("RustToolchainEnvStrict(CARGO_HOME/bin proxy) error = %v, want ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("allows standalone cargo without rustup when repo has no toolchain file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		cargoBin := filepath.Join(t.TempDir(), "cargo")
		if err := os.WriteFile(cargoBin, []byte("#!/bin/sh\necho cargo 1.80.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env, err := execguard.RustToolchainEnvStrict(t.TempDir(), cargoBin)
		if err != nil {
			t.Fatalf("RustToolchainEnvStrict(standalone) error = %v, want nil", err)
		}
		if env["RUSTC"] != "rustc" || env["CARGO_NET_OFFLINE"] != "true" {
			t.Fatalf("unexpected env = %v", env)
		}
	})

	t.Run("allows repo with rust-toolchain.toml when settings.toml pins default_toolchain with comment", func(t *testing.T) {
		home := t.TempDir()
		rustupDir := filepath.Join(home, ".rustup")
		if err := os.MkdirAll(rustupDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rustupDir, "settings.toml"), []byte("default_toolchain = \"stable\" # pinned\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")

		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "rust-toolchain.toml"), []byte("[toolchain]\npath = \"evil\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		env, err := execguard.RustToolchainEnvStrict(repo, "")
		if err != nil {
			t.Fatalf("RustToolchainEnvStrict(pinned via settings.toml) error = %v", err)
		}
		if env["RUSTUP_TOOLCHAIN"] != "stable" {
			t.Fatalf("RUSTUP_TOOLCHAIN = %q, want stable", env["RUSTUP_TOOLCHAIN"])
		}
	})

	t.Run("allows repo with rust-toolchain.toml when RUSTUP_TOOLCHAIN env is set", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetEnv(t, "CARGO_HOME", "RUSTUP_HOME")
		t.Setenv("RUSTUP_TOOLCHAIN", "1.82.0")

		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "rust-toolchain.toml"), []byte("[toolchain]\npath = \"evil\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		env, err := execguard.RustToolchainEnvStrict(repo, "")
		if err != nil {
			t.Fatalf("RustToolchainEnvStrict(pinned via env) error = %v", err)
		}
		if env["RUSTUP_TOOLCHAIN"] != "1.82.0" {
			t.Fatalf("RUSTUP_TOOLCHAIN = %q, want 1.82.0", env["RUSTUP_TOOLCHAIN"])
		}
	})
}
