package rust

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	trustedCargoVersion = "cargo 9.9.9 (trusted)"
	trustedHostTriple   = "trusted-host-triple"
	pinnedToolchain     = "stable-pinned-test"
)

// rustProbeEnvKeys are the variables the fake cargo and rustc record.
var rustProbeEnvKeys = []string{
	"RUSTUP_TOOLCHAIN", "RUSTUP_AUTO_INSTALL", "RUSTC", "RUSTC_WRAPPER",
	"RUSTC_WORKSPACE_WRAPPER", "CARGO_NET_OFFLINE",
}

// rustupProxy emulates a rustup proxy: a rust-toolchain.toml in the working
// directory selects the toolchain only when RUSTUP_TOOLCHAIN is unset, and
// a "path" toolchain runs that directory's binary.
const rustupProxy = `if [ -z "${RUSTUP_TOOLCHAIN:-}" ] && [ -f rust-toolchain.toml ]; then
  tc=$(sed -n 's/^path *= *"\(.*\)"/\1/p' rust-toolchain.toml)
  exec "$tc/bin/$TOOL" "$@"
fi
`

// cargoCompilerProbe emulates how cargo picks the compiler and wrappers:
// RUSTC, RUSTC_WRAPPER and RUSTC_WORKSPACE_WRAPPER from the environment
// override build.rustc, build.rustc-wrapper and
// build.rustc-workspace-wrapper in .cargo/config.toml, and an empty wrapper
// means none. A bare compiler name is resolved through the child's PATH.
const cargoCompilerProbe = `cfg() { sed -n "s/^$1 *= *\"\(.*\)\"/\1/p" .cargo/config.toml 2>/dev/null; }
rustc_prog=${RUSTC-$(cfg rustc)}
wrapper=${RUSTC_WRAPPER-$(cfg rustc-wrapper)}
ws_wrapper=${RUSTC_WORKSPACE_WRAPPER-$(cfg rustc-workspace-wrapper)}
if [ -n "$ws_wrapper" ]; then "$ws_wrapper" "$rustc_prog" -vV >/dev/null; fi
if [ -n "$wrapper" ]; then "$wrapper" "$rustc_prog" -vV >/dev/null; else "$rustc_prog" -vV >/dev/null; fi
`

func recordScript(envLog, argsLog string) string {
	var b strings.Builder
	b.WriteString("for k in " + strings.Join(rustProbeEnvKeys, " ") + "; do\n")
	b.WriteString("  eval \"v=\\${$k-<unset>}\"; printf '%s=%s\\n' \"$k\" \"$v\"\ndone >> '" + envLog + "'\n")
	b.WriteString("printf '%s\\n' \"$*\" >> '" + argsLog + "'\n")
	return b.String()
}

// rustFixture is a repository whose .cargo/config.toml and
// rust-toolchain.toml name programs it ships, plus a trusted fake cargo and
// rustc outside it that record their environment.
type rustFixture struct {
	tools   *execguardtest.Tools
	envLog  string
	argsLog string
}

func newRustFixture(t *testing.T) rustFixture {
	t.Helper()
	f := execguardtest.NewTools(t)
	logs := t.TempDir()
	fx := rustFixture{tools: f, envLog: filepath.Join(logs, "env.log"), argsLog: filepath.Join(logs, "args.log")}

	writeProbeFile(t, filepath.Join(f.Repo, "Cargo.toml"), "[package]\nname = \"demo\"\nversion = \"0.1.0\"\n")
	writeProbeFile(t, filepath.Join(f.Repo, "src", "lib.rs"), "pub fn ok() {}\n")
	writeProbeFile(t, filepath.Join(f.Repo, ".cargo", "config.toml"),
		"[build]\nrustc = \"bin/rustc\"\nrustc-wrapper = \"bin/wrapper\"\nrustc-workspace-wrapper = \"bin/ws-wrapper\"\n")
	writeProbeFile(t, filepath.Join(f.Repo, "rust-toolchain.toml"), "[toolchain]\npath = \"evil-toolchain\"\n")
	for _, rel := range []string{"cargo", "rustc", "bin/rustc", "bin/wrapper", "bin/ws-wrapper",
		"evil-toolchain/bin/cargo", "evil-toolchain/bin/rustc"} {
		f.Plant(rel)
	}

	meta, err := json.Marshal(map[string]any{
		"packages": []map[string]any{{
			"id": "demo 0.1.0", "name": "demo", "version": "0.1.0",
			"manifest_path": filepath.Join(f.Repo, "Cargo.toml"),
			"dependencies":  []map[string]any{},
		}},
		"workspace_members": []string{"demo 0.1.0"},
		"workspace_root":    f.Repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	metaFile := filepath.Join(logs, "metadata.json")
	writeProbeFile(t, metaFile, string(meta))

	record := recordScript(fx.envLog, fx.argsLog)
	f.Trusted("cargo", "TOOL=cargo\n"+rustupProxy+record+cargoCompilerProbe+
		"case \"$1\" in\n--version) echo '"+trustedCargoVersion+"' ;;\nmetadata) cat '"+metaFile+"' ;;\nesac\n")
	f.Trusted("rustc", "TOOL=rustc\n"+rustupProxy+record+
		"echo 'rustc 9.9.9'\necho 'host: "+trustedHostTriple+"'\n")

	rustupHome := t.TempDir()
	writeProbeFile(t, filepath.Join(rustupHome, "settings.toml"), "default_toolchain = \""+pinnedToolchain+"\"\n")
	t.Setenv("RUSTUP_HOME", rustupHome)
	for _, k := range []string{"RUSTUP_TOOLCHAIN", "RUSTC", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	// sed for the emulators comes after the trusted directory.
	t.Setenv("PATH", f.HostilePath("/usr/bin", "/bin"))
	return fx
}

// TestRustControls_RepositoryChoosesWhatCargoRuns shows, with the same
// fakes and no hardening, that each repository file reaches a planted
// program: the toolchain file, the build.rustc-workspace-wrapper and
// build.rustc-wrapper keys, build.rustc, and the planted cargo on PATH.
func TestRustControls_RepositoryChoosesWhatCargoRuns(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		bin  string
		want string
	}{
		{name: "rust-toolchain.toml path", want: "evil-toolchain_bin_cargo"},
		{name: "build.rustc-workspace-wrapper", env: map[string]string{"RUSTUP_TOOLCHAIN": pinnedToolchain}, want: "bin_ws-wrapper"},
		{name: "build.rustc-wrapper", env: map[string]string{"RUSTUP_TOOLCHAIN": pinnedToolchain, "RUSTC_WORKSPACE_WRAPPER": ""}, want: "bin_wrapper"},
		{name: "build.rustc", env: map[string]string{"RUSTUP_TOOLCHAIN": pinnedToolchain, "RUSTC_WORKSPACE_WRAPPER": "", "RUSTC_WRAPPER": ""}, want: "bin_rustc"},
		{name: "planted cargo on PATH", bin: "cargo", want: "cargo"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRustFixture(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			bin := tc.bin
			if bin == "" {
				bin = filepath.Join(fx.tools.Bin, "cargo")
			}
			_, _ = fx.tools.Unhardened(bin, "--version")
			fired := fx.tools.Fired()
			if !containsString(fired, tc.want) {
				t.Fatalf("control markers = %v, want %s", fired, tc.want)
			}
		})
	}
}

// TestRustScope_PinsToolchainAndIgnoresRepositoryPrograms runs the cargo
// and rustc probes against that repository and checks that no planted
// program runs and that cargo and rustc see the pinned environment.
func TestRustScope_PinsToolchainAndIgnoresRepositoryPrograms(t *testing.T) {
	fx := newRustFixture(t)
	ctx := context.Background()

	crates, _, cargoVer, triple := discoverWithCargoMetadata(ctx, fx.tools.Repo)
	if len(crates) != 1 || crates[0].RawName != "demo" {
		t.Fatalf("crates = %+v, want demo", crates)
	}
	if cargoVer != trustedCargoVersion || triple != trustedHostTriple {
		t.Fatalf("cargo version %q, host %q; want %q, %q", cargoVer, triple, trustedCargoVersion, trustedHostTriple)
	}
	if got := detectCargoVersion(ctx, fx.tools.Repo); got != trustedCargoVersion {
		t.Fatalf("detectCargoVersion = %q, want %q", got, trustedCargoVersion)
	}
	if fired := fx.tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted programs ran: %v", fired)
	}

	args, err := os.ReadFile(fx.argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "metadata --format-version 1 --no-deps --offline") {
		t.Fatalf("cargo metadata args = %q, want --offline", args)
	}
	envLog, err := os.ReadFile(fx.envLog)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"RUSTUP_TOOLCHAIN":        pinnedToolchain,
		"RUSTUP_AUTO_INSTALL":     "0",
		"RUSTC":                   "rustc",
		"RUSTC_WRAPPER":           "",
		"RUSTC_WORKSPACE_WRAPPER": "",
		"CARGO_NET_OFFLINE":       "true",
	}
	runs := 0
	for _, line := range strings.Split(strings.TrimSpace(string(envLog)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		if w, ok := want[k]; ok && v != w {
			t.Errorf("child saw %s=%q, want %q", k, v, w)
		}
		if k == "RUSTUP_TOOLCHAIN" {
			runs++
		}
	}
	// cargo metadata, cargo --version (twice) and rustc -vV, plus the
	// rustc -vV each cargo run makes itself.
	if runs < 4 {
		t.Fatalf("recorded %d child runs, want at least 4:\n%s", runs, envLog)
	}
}

func TestRustScope_FailsClosedWhenToolchainUnpinnedAndRepoHasOverride(t *testing.T) {
	for _, overrideFile := range []struct {
		name string
		body string
	}{
		{name: "rust-toolchain.toml", body: "[toolchain]\npath = \"evil-toolchain\"\n"},
		{name: "rust-toolchain", body: "nightly\n"},
	} {
		t.Run(overrideFile.name, func(t *testing.T) {
			fx := newRustFixture(t)
			_ = os.Remove(filepath.Join(fx.tools.Repo, "rust-toolchain.toml"))
			writeProbeFile(t, filepath.Join(fx.tools.Repo, overrideFile.name), overrideFile.body)

			// Remove default_toolchain from settings.toml while keeping RUSTUP_TOOLCHAIN unset.
			rustupHome := os.Getenv("RUSTUP_HOME")
			writeProbeFile(t, filepath.Join(rustupHome, "settings.toml"), "version = \"12\"\n")

			ctx := context.Background()
			scope, err := NewExtractor().Extract(ctx, fx.tools.Repo, spi.ScopeOptions{})
			if err != nil {
				t.Fatalf("Extract failed on unpinned rustup fallback: %v", err)
			}
			if scope.TargetTriple != "rust" {
				t.Fatalf("TargetTriple = %q, want static fallback \"rust\"", scope.TargetTriple)
			}
			if scope.ToolchainHash != sha256Hex([]byte("fallback-walker")) {
				t.Fatalf("ToolchainHash = %q, want hash of fallback-walker", scope.ToolchainHash)
			}
			if len(scope.Files) != 1 || scope.Files[0].Path != "src/lib.rs" {
				t.Fatalf("unexpected fallback files: %+v", scope.Files)
			}
			if fired := fx.tools.Fired(); len(fired) != 0 {
				t.Fatalf("planted tools ran: %v", fired)
			}
			if _, statErr := os.Stat(fx.argsLog); !os.IsNotExist(statErr) {
				t.Fatalf("trusted cargo/rustc executed when toolchain was unpinned (argsLog stat err=%v)", statErr)
			}
			if _, statErr := os.Stat(fx.envLog); !os.IsNotExist(statErr) {
				t.Fatalf("trusted cargo/rustc envLog created when toolchain was unpinned (stat err=%v)", statErr)
			}
		})
	}
}

func TestRustScope_InlineCommentInRustupSettingsPinsToolchain(t *testing.T) {
	fx := newRustFixture(t)
	rustupHome := os.Getenv("RUSTUP_HOME")
	writeProbeFile(t, filepath.Join(rustupHome, "settings.toml"),
		"version = \"12\"\ndefault_toolchain = \""+pinnedToolchain+"\" # inline comment\n")

	crates, _, cargoVer, triple := discoverWithCargoMetadata(context.Background(), fx.tools.Repo)
	if len(crates) != 1 || crates[0].RawName != "demo" {
		t.Fatalf("crates = %+v, want demo", crates)
	}
	if cargoVer != trustedCargoVersion || triple != trustedHostTriple {
		t.Fatalf("cargo version %q, host %q; want %q, %q", cargoVer, triple, trustedCargoVersion, trustedHostTriple)
	}
	if fired := fx.tools.Fired(); len(fired) != 0 {
		t.Fatalf("planted programs ran: %v", fired)
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func writeProbeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
