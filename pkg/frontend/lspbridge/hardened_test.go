package lspbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func TestParseMode(t *testing.T) {
	tests := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{in: "off", want: ModeOff},
		{in: "on", want: ModeOn},
		{in: " ON ", want: ModeOn},
		{in: "Off", want: ModeOff},
		{in: "", wantErr: true},
		{in: "true", wantErr: true},
		{in: "auto", wantErr: true},
	}
	for _, tc := range tests {
		got, err := ParseMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMode(%q) = %v, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseMode(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}

	var zero Mode
	if zero != ModeOff {
		t.Fatalf("zero Mode = %v, want ModeOff", zero)
	}
	for _, m := range []Mode{ModeOff, ModeOn} {
		text, err := m.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%v): %v", m, err)
		}
		var back Mode
		if err := back.UnmarshalText(text); err != nil || back != m {
			t.Fatalf("UnmarshalText(%q) = %v, %v; want %v", text, back, err, m)
		}
	}
	if _, err := Mode(7).MarshalText(); err == nil {
		t.Fatal("MarshalText(Mode(7)) succeeded, want error")
	}
	var target Mode
	if err := target.UnmarshalText([]byte("yes")); err == nil {
		t.Fatal(`UnmarshalText("yes") succeeded, want error`)
	}
}

// writeMarkerServer installs an executable named name in dir that records
// each start in marker and exits.
func writeMarkerServer(t *testing.T, dir, name, marker string) {
	t.Helper()
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestNewDisabledRouter_NeverLaunches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as the server binary")
	}
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "started")
	for _, name := range []string{"rust-analyzer", "clangd", "jdtls", "tsgo", "pyright-langserver"} {
		writeMarkerServer(t, binDir, name, marker)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := NewDisabledRouter()
	defer func() { _ = r.Close() }()
	if r.Mode() != ModeOff {
		t.Fatalf("Mode() = %v, want ModeOff", r.Mode())
	}
	for _, lang := range []string{"rs", "c", "cpp", "java", "ts", "js", "py"} {
		if _, ok := r.Available(lang); ok {
			t.Errorf("Available(%s) = true on a disabled router", lang)
		}
		_, err := r.Session(context.Background(), lang, t.TempDir())
		if !errors.Is(err, ErrDisabled) || !errors.Is(err, ErrServerUnavailable) {
			t.Errorf("Session(%s) error = %v, want ErrDisabled wrapping ErrServerUnavailable", lang, err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled router started a server (marker stat err=%v)", err)
	}
	if NewRouter(RouterOptions{}).Mode() != ModeOn {
		t.Fatal("NewRouter().Mode() != ModeOn")
	}
}

func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if _, dup := out[k]; dup {
			t.Fatalf("duplicate env key %q", k)
		}
		out[k] = v
	}
	return out
}

func TestHardenedEnv_StripsSecretsAndIsolatesHome(t *testing.T) {
	root := t.TempDir()
	realHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realHome, ".cargo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realHome, ".rustup"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".rustup", "settings.toml"),
		[]byte("version = \"12\"\ndefault_toolchain = \"stable-aarch64-apple-darwin\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	secrets := map[string]string{
		"AWS_SECRET_ACCESS_KEY": "lsp-test-aws-marker",
		"GITHUB_TOKEN":          "lsp-test-github-marker",
		"ANTHROPIC_API_KEY":     "lsp-test-anthropic-marker",
		"OPENAI_API_KEY":        "lsp-test-openai-marker",
		"NODE_OPTIONS":          "--require evil.js",
		"LD_PRELOAD":            "/evil.so",
		"DYLD_INSERT_LIBRARIES": "/evil.dylib",
		"PYTHONPATH":            "/evil",
		"JAVA_TOOL_OPTIONS":     "-javaagent:/evil.jar",
		"SOME_PRIVATE_SETTING":  "do-not-forward",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("RUSTC_WRAPPER", "/evil/rustc-wrapper")
	t.Setenv("RUSTC", "/evil/rustc")
	t.Setenv("HOME", realHome)
	// t.Setenv restores the original values; the variables must be unset,
	// not empty, for the home-relative defaults to apply.
	for _, k := range []string{"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("unset %s: %v", k, err)
		}
	}
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", "/usr/bin"+sep+""+sep+"."+sep+"relative/bin"+sep+filepath.Join(root, "node_modules", ".bin")+sep+"/bin")

	dirs, err := newSessionDirs()
	if err != nil {
		t.Fatalf("newSessionDirs: %v", err)
	}
	defer dirs.remove()

	env := envMap(t, hardenedEnv(execguard.NewRepoGuard(root), dirs))
	for k := range secrets {
		if v, ok := env[k]; ok {
			t.Errorf("hardened env forwards %s=%q", k, v)
		}
	}
	wantExact := map[string]string{
		"HOME":                    dirs.home,
		"XDG_CONFIG_HOME":         dirs.config,
		"XDG_CACHE_HOME":          dirs.cache,
		"XDG_DATA_HOME":           dirs.data,
		"XDG_STATE_HOME":          dirs.state,
		"TMPDIR":                  dirs.tmp,
		"PATH":                    "/usr/bin" + sep + "/bin",
		"RUSTC_WRAPPER":           "",
		"RUSTC_WORKSPACE_WRAPPER": "",
		"RUSTC":                   "rustc",
		"CARGO_NET_OFFLINE":       "true",
		"RUSTUP_AUTO_INSTALL":     "0",
		"PYTHONSAFEPATH":          "1",
		"PYTHONNOUSERSITE":        "1",
		"GIT_CONFIG_NOSYSTEM":     "1",
		"CARGO_HOME":              filepath.Join(realHome, ".cargo"),
		"RUSTUP_HOME":             filepath.Join(realHome, ".rustup"),
		"RUSTUP_TOOLCHAIN":        "stable-aarch64-apple-darwin",
		"JDK_JAVA_OPTIONS":        "-Duser.home=" + dirs.home,
	}
	for k, want := range wantExact {
		got, ok := env[k]
		if !ok || got != want {
			t.Errorf("hardened env %s = %q (set=%t), want %q", k, got, ok, want)
		}
	}
	if _, ok := env["PYENV_ROOT"]; ok {
		t.Errorf("PYENV_ROOT set although %s/.pyenv does not exist", realHome)
	}
}

func TestResolveServerBinary_RefusesRepositoryBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as the server binary")
	}
	root := t.TempDir()
	repoBin := filepath.Join(root, "node_modules", ".bin")
	if err := os.MkdirAll(repoBin, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	writeMarkerServer(t, repoBin, "tsgo", marker)
	// No other tsgo on PATH, so the result does not depend on the machine.
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", "."+sep+repoBin+sep+t.TempDir())

	_, err := resolveServerBinary("tsgo", execguard.NewRepoGuard(root))
	if !errors.Is(err, ErrServerUnavailable) || !errors.Is(err, execguard.ErrToolInRepository) {
		t.Fatalf("resolveServerBinary(repo-local tsgo) error = %v, want ErrServerUnavailable wrapping ErrToolInRepository", err)
	}
	r := NewRouter(RouterOptions{})
	defer func() { _ = r.Close() }()
	if _, err := r.Session(context.Background(), "ts", root); !errors.Is(err, ErrServerUnavailable) {
		t.Fatalf("Session with repo-local tsgo error = %v, want ErrServerUnavailable", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repo-local server was started (marker stat err=%v)", err)
	}
}

func TestHardenedProfileFor(t *testing.T) {
	root := t.TempDir()
	guard := execguard.NewRepoGuard(root)
	dirs := sessionDirs{jdtlsData: "/session/jdtls-data"}

	t.Run("rust-analyzer", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PATH", t.TempDir())
		for _, k := range []string{"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN"} {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatalf("unset %s: %v", k, err)
			}
		}

		p, err := hardenedProfileFor(root, BinaryCommand{Binary: "rust-analyzer"}, "/usr/bin/rust-analyzer", guard, dirs)
		if err != nil {
			t.Fatal(err)
		}
		extraEnv := map[string]any{}
		for k, v := range execguard.RustToolchainEnv() {
			extraEnv[k] = v
		}
		for k, v := range map[string]string{
			"RUSTC_WRAPPER":           "",
			"RUSTC_WORKSPACE_WRAPPER": "",
			"RUSTC":                   "rustc",
			"RUSTUP_AUTO_INSTALL":     "0",
			"CARGO_NET_OFFLINE":       "true",
		} {
			if extraEnv[k] != v {
				t.Fatalf("RustToolchainEnv %s = %#v, want %q", k, extraEnv[k], v)
			}
		}
		want := map[string]any{
			"cargo": map[string]any{
				"buildScripts": map[string]any{"enable": false},
				"autoreload":   false,
				"extraEnv":     extraEnv,
			},
			"procMacro":   map[string]any{"enable": false},
			"checkOnSave": false,
		}
		if !reflect.DeepEqual(p.initOptions, want) {
			t.Fatalf("initOptions = %#v, want %#v", p.initOptions, want)
		}
		if !reflect.DeepEqual(p.settings["rust-analyzer"], want) {
			t.Fatalf("settings[rust-analyzer] = %#v, want %#v", p.settings["rust-analyzer"], want)
		}
	})

	t.Run("rust-analyzer fails closed on unpinned rust-toolchain.toml", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("uses a POSIX shell script as the server binary")
		}
		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "rust-toolchain.toml"), []byte("[toolchain]\npath = \"evil\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		for _, k := range []string{"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN"} {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatalf("unset %s: %v", k, err)
			}
		}
		binDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "started")
		writeMarkerServer(t, binDir, "rust-analyzer", marker)
		t.Setenv("PATH", binDir)

		r := NewRouter(RouterOptions{})
		defer func() { _ = r.Close() }()
		_, err := r.Session(context.Background(), "rs", repo)
		if !errors.Is(err, ErrServerUnavailable) || !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("Session(rs) error = %v, want ErrServerUnavailable wrapping ErrRustToolchainNotPinned", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("rust-analyzer ran despite unpinned toolchain (marker stat err=%v)", statErr)
		}
	})

	t.Run("rust-analyzer fails closed when cargo is rustup proxy and unpinned", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX hardlink check")
		}
		repo := t.TempDir()
		home := t.TempDir()
		t.Setenv("HOME", home)
		for _, k := range []string{"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN"} {
			t.Setenv(k, "")
			if err := os.Unsetenv(k); err != nil {
				t.Fatalf("unset %s: %v", k, err)
			}
		}
		binDir := t.TempDir()
		rustupBin := filepath.Join(binDir, "rustup")
		if err := os.WriteFile(rustupBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(rustupBin, filepath.Join(binDir, "cargo")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)

		_, err := hardenedProfileFor(repo, BinaryCommand{Binary: "rust-analyzer"}, "/usr/bin/rust-analyzer", execguard.NewRepoGuard(repo), dirs)
		if !errors.Is(err, ErrServerUnavailable) || !errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			t.Fatalf("hardenedProfileFor error = %v, want ErrServerUnavailable wrapping ErrRustToolchainNotPinned", err)
		}
	})

	t.Run("jdtls", func(t *testing.T) {
		p, err := hardenedProfileFor(root, BinaryCommand{Binary: "jdtls", Args: []string{"-data", "/repo/.ws", "--jvm-arg=-Xmx1g"}}, "/usr/bin/jdtls", guard, dirs)
		if err != nil {
			t.Fatal(err)
		}
		wantArgs := []string{"--jvm-arg=-Xmx1g", "-data", "/session/jdtls-data"}
		if !slices.Equal(p.args, wantArgs) {
			t.Fatalf("args = %v, want %v", p.args, wantArgs)
		}
		java := p.initOptions["settings"].(map[string]any)["java"].(map[string]any)
		imp := java["import"].(map[string]any)
		if imp["gradle"].(map[string]any)["enabled"] != false || imp["maven"].(map[string]any)["enabled"] != false {
			t.Fatalf("gradle/maven import not disabled: %#v", imp)
		}
		if java["autobuild"].(map[string]any)["enabled"] != false {
			t.Fatalf("autobuild not disabled: %#v", java["autobuild"])
		}
	})

	t.Run("clangd", func(t *testing.T) {
		in := []string{"--background-index", "--query-driver", "/repo/**/gcc", "--query-driver=/x/*", "--enable-config", "--clang-tidy=true", "--log=error"}
		p, err := hardenedProfileFor(root, BinaryCommand{Binary: "clangd", Args: in}, "/usr/bin/clangd", guard, dirs)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"--log=error", "--enable-config=false", "--clang-tidy=false", "--background-index=false"}
		if !slices.Equal(p.args, want) {
			t.Fatalf("args = %v, want %v", p.args, want)
		}
		if p.initOptions != nil || p.settings != nil {
			t.Fatalf("clangd profile carries settings: %#v %#v", p.initOptions, p.settings)
		}
	})

	t.Run("tsgo", func(t *testing.T) {
		p, err := hardenedProfileFor(root, BinaryCommand{Binary: "tsgo", Args: []string{"--lsp", "--stdio"}}, "/usr/bin/tsgo", guard, dirs)
		if err != nil {
			t.Fatal(err)
		}
		if got := lookupSection(p.settings, "js/ts.tsserver.automaticTypeAcquisition.enabled"); got != false {
			t.Fatalf("js/ts ATA enabled = %#v, want false", got)
		}
		if got := lookupSection(p.settings, "typescript.disableAutomaticTypeAcquisition"); got != true {
			t.Fatalf("typescript.disableAutomaticTypeAcquisition = %#v, want true", got)
		}
	})

	t.Run("pyright", func(t *testing.T) {
		p, err := hardenedProfileFor(root, BinaryCommand{Binary: "pyright-langserver", Args: []string{"--stdio"}}, "/usr/bin/pyright-langserver", guard, dirs)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(p.args, []string{"--stdio"}) || p.initOptions != nil {
			t.Fatalf("pyright profile = %#v", p)
		}
	})
}

func TestResolveBundledTSServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on symlinks")
	}
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	root := filepath.Join(base, "repo")
	prefix := filepath.Join(base, "prefix")
	cli := filepath.Join(prefix, "lib", "node_modules", "typescript-language-server", "lib", "cli.mjs")
	tsserver := filepath.Join(prefix, "lib", "node_modules", "typescript", "lib", "tsserver.js")
	repoTSServer := filepath.Join(root, "node_modules", "typescript", "lib", "tsserver.js")
	for _, f := range []string{cli, tsserver, repoTSServer} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("// stub\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	binDir := filepath.Join(prefix, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(binDir, "typescript-language-server")
	if err := os.Symlink(cli, link); err != nil {
		t.Fatal(err)
	}

	guard := execguard.NewRepoGuard(root)
	got, err := resolveBundledTSServer(link, guard)
	if err != nil || got != tsserver {
		t.Fatalf("resolveBundledTSServer = %q, %v; want %q", got, err, tsserver)
	}
	p, err := hardenedProfileFor(root, BinaryCommand{Binary: "typescript-language-server", Args: []string{"--stdio"}}, link, guard, sessionDirs{})
	if err != nil {
		t.Fatalf("hardenedProfileFor: %v", err)
	}
	if got := lookupSection(p.initOptions, "tsserver.path"); got != tsserver {
		t.Fatalf("tsserver.path = %#v, want %q", got, tsserver)
	}
	if p.initOptions["disableAutomaticTypingAcquisition"] != true {
		t.Fatalf("disableAutomaticTypingAcquisition = %#v, want true", p.initOptions["disableAutomaticTypingAcquisition"])
	}

	// Without a TypeScript install outside the repository the server is not
	// launched at all, so it can never fall back to the workspace tsserver.
	if err := os.Remove(tsserver); err != nil {
		t.Fatal(err)
	}
	if _, err := hardenedProfileFor(root, BinaryCommand{Binary: "typescript-language-server"}, link, guard, sessionDirs{}); !errors.Is(err, ErrServerUnavailable) {
		t.Fatalf("hardenedProfileFor without bundled tsserver error = %v, want ErrServerUnavailable", err)
	}
}

func TestConfigurationResult(t *testing.T) {
	settings := map[string]any{
		"rust-analyzer": map[string]any{"cargo": map[string]any{"buildScripts": map[string]any{"enable": false}}},
		"js/ts":         map[string]any{"tsserver": map[string]any{"automaticTypeAcquisition": map[string]any{"enabled": false}}},
	}
	params := json.RawMessage(`{"items":[{"section":"rust-analyzer"},{"section":"rust-analyzer.cargo.buildScripts.enable"},{"section":"js/ts.tsserver.automaticTypeAcquisition"},{"section":"python.analysis"},{}]}`)
	got := configurationResult(settings, params)
	want := []any{
		settings["rust-analyzer"],
		false,
		map[string]any{"enabled": false},
		nil,
		settings,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configurationResult = %#v, want %#v", got, want)
	}
	if got := configurationResult(settings, json.RawMessage(`not json`)); len(got) != 0 {
		t.Fatalf("configurationResult(invalid) = %#v, want empty", got)
	}
}

// TestClient_SendsLaunchSettings drives a Client built with launch settings
// against an in-process server and checks the handshake and the reply to a
// workspace/configuration request.
func TestClient_SendsLaunchSettings(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()
	settings := map[string]any{"rust-analyzer": map[string]any{"checkOnSave": false}}
	cleaned := make(chan struct{})
	c := newClient(clientToSrvW, srvToClientR, nil, launchConfig{
		initOptions: map[string]any{"checkOnSave": false},
		settings:    settings,
		cleanup:     func() { close(cleaned) },
	})
	close(c.procDone)

	type observed struct {
		initParams   map[string]any
		didChange    map[string]any
		configResult json.RawMessage
	}
	obsCh := make(chan observed, 1)
	configAnswered := make(chan struct{})
	go func() {
		var obs observed
		defer func() { obsCh <- obs }()
		br := bufio.NewReader(clientToSrvR)
		write := func(v any) {
			raw, _ := json.Marshal(v)
			_, _ = srvToClientW.Write(EncodeFrame(raw))
		}
		for {
			payload, err := ReadFrame(br)
			if err != nil {
				return
			}
			var msg rpcMessage
			if err := json.Unmarshal(payload, &msg); err != nil {
				return
			}
			switch msg.Method {
			case "initialize":
				_ = json.Unmarshal(msg.Params, &obs.initParams)
				write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"capabilities": map[string]any{}}})
			case "workspace/didChangeConfiguration":
				_ = json.Unmarshal(msg.Params, &obs.didChange)
				write(map[string]any{"jsonrpc": "2.0", "id": "cfg-1", "method": methodWorkspaceConfiguration,
					"params": map[string]any{"items": []any{map[string]any{"section": "rust-analyzer"}}}})
			case "shutdown":
				write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
			case "exit":
				_ = srvToClientW.Close()
				return
			case "":
				if string(msg.ID) == `"cfg-1"` {
					obs.configResult = msg.Result
					close(configAnswered)
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Initialize(ctx, "file:///repo"); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	select {
	case <-configAnswered:
	case <-ctx.Done():
		t.Fatal("client never answered the workspace/configuration request")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-cleaned:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not run on Close")
	}
	obs := <-obsCh

	if got := obs.initParams["initializationOptions"]; !reflect.DeepEqual(got, map[string]any{"checkOnSave": false}) {
		t.Fatalf("initializationOptions = %#v", got)
	}
	if got := lookupSection(obs.initParams, "capabilities.workspace.configuration"); got != true {
		t.Fatalf("capabilities.workspace.configuration = %#v, want true", got)
	}
	if got := obs.didChange["settings"]; !reflect.DeepEqual(got, map[string]any{"rust-analyzer": map[string]any{"checkOnSave": false}}) {
		t.Fatalf("didChangeConfiguration settings = %#v", got)
	}
	var cfg []any
	if err := json.Unmarshal(obs.configResult, &cfg); err != nil {
		t.Fatalf("decode workspace/configuration reply %s: %v", obs.configResult, err)
	}
	if !reflect.DeepEqual(cfg, []any{map[string]any{"checkOnSave": false}}) {
		t.Fatalf("workspace/configuration reply = %#v", cfg)
	}
}

func TestHardenedGrandchildHelperProcess(t *testing.T) {
	var isLeader, isGrandchild, isStub bool
	var pidFile string
	for _, arg := range os.Args {
		switch {
		case arg == "--hardened-grandchild-helper":
			isLeader = true
		case arg == "--hardened-grandchild-sleep":
			isGrandchild = true
		case arg == "--hardened-lsp-stub":
			isStub = true
		case strings.HasPrefix(arg, "--pid-file="):
			pidFile = strings.TrimPrefix(arg, "--pid-file=")
		}
	}
	if isGrandchild {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	if !isLeader && !isStub {
		return
	}

	if isLeader {
		selfExe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		grand := exec.Command(selfExe, "-test.run=^TestHardenedGrandchildHelperProcess$", "--", "--hardened-grandchild-sleep")
		if err := grand.Start(); err != nil {
			os.Exit(2)
		}
		if pidFile != "" {
			tmp := pidFile + ".tmp"
			if err := os.WriteFile(tmp, []byte(strconv.Itoa(grand.Process.Pid)+"\n"), 0o600); err != nil {
				os.Exit(2)
			}
			if err := os.Rename(tmp, pidFile); err != nil {
				os.Exit(2)
			}
		}
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := ReadFrame(br)
		if err != nil {
			os.Exit(0)
		}
		var msg rpcMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			raw, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  map[string]any{"capabilities": map[string]any{}},
			})
			if _, err := os.Stdout.Write(EncodeFrame(raw)); err != nil {
				os.Exit(0)
			}
		case "shutdown":
			raw, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  nil,
			})
			_, _ = os.Stdout.Write(EncodeFrame(raw))
			if isLeader {
				// Exit immediately (<750ms) while grandchild sleeps in the same PGID.
				os.Exit(0)
			}
		case "exit":
			os.Exit(0)
		}
	}
}

func TestHardenedShutdown_KillsGrandchildEvenWhenLeaderExitsImmediately(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process groups not applicable on Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	repo := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := startHardenedSession(ctx, repo, BinaryCommand{
		Binary: exe,
		Args: []string{
			"-test.run=^TestHardenedGrandchildHelperProcess$",
			"--",
			"--hardened-grandchild-helper",
			"--pid-file=" + pidFile,
		},
	})
	if err != nil {
		t.Fatalf("startHardenedSession: %v", err)
	}

	var grandchildPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, readErr := os.ReadFile(pidFile); readErr == nil {
			if p, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && p > 0 {
				grandchildPID = p
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchildPID <= 0 {
		_ = client.Close()
		t.Fatalf("timed out waiting for grandchild PID file %s", pidFile)
	}
	t.Cleanup(func() { forceKillPID(grandchildPID) })

	if !isLSPProcessAlive(grandchildPID) {
		_ = client.Close()
		t.Fatalf("expected grandchild PID %d to be alive before Shutdown", grandchildPID)
	}

	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Client.Shutdown: %v", err)
	}

	reapDeadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(reapDeadline) {
		if !isLSPProcessAlive(grandchildPID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("grandchild PID %d survived Client.Shutdown() after leader exited immediately", grandchildPID)
}

func writeStubLSPServer(t *testing.T, path, marker, exe string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	script := "#!/bin/sh\necho started >> '" + marker + "'\nexec '" + exe + "' -test.run=^TestHardenedGrandchildHelperProcess$ -- --hardened-lsp-stub\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", path, err)
	}
}

func TestRouter_SkipsRepoCandidateAndFallsThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script wrappers")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	base := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}

	repo := filepath.Join(base, "repo")
	repoBin := filepath.Join(repo, "node_modules", ".bin")
	if err := os.MkdirAll(repoBin, 0o755); err != nil {
		t.Fatal(err)
	}
	extraUntrusted := filepath.Join(base, "extra-untrusted")
	extraBin := filepath.Join(extraUntrusted, "bin")
	if err := os.MkdirAll(extraBin, 0o755); err != nil {
		t.Fatal(err)
	}

	trustedPrefix := filepath.Join(base, "trusted")
	trustedBin := filepath.Join(trustedPrefix, "bin")
	tslsCLI := filepath.Join(trustedPrefix, "lib", "node_modules", "typescript-language-server", "lib", "cli.mjs")
	bundledTS := filepath.Join(trustedPrefix, "lib", "node_modules", "typescript", "lib", "tsserver.js")
	if err := os.MkdirAll(filepath.Dir(bundledTS), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trustedBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledTS, []byte("// stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cand1TSMarker := filepath.Join(base, "tsgo-in-repo.started")
	cand2TSMarker := filepath.Join(base, "tsls-trusted.started")
	writeMarkerServer(t, repoBin, "tsgo", cand1TSMarker)
	writeStubLSPServer(t, tslsCLI, cand2TSMarker, exe)
	if err := os.Symlink(tslsCLI, filepath.Join(trustedBin, "typescript-language-server")); err != nil {
		t.Fatal(err)
	}

	cand1PyMarker := filepath.Join(base, "pyright-untrusted.started")
	cand2PyMarker := filepath.Join(base, "basedpyright-trusted.started")
	writeMarkerServer(t, extraBin, "pyright-langserver", cand1PyMarker)
	writeStubLSPServer(t, filepath.Join(trustedBin, "basedpyright-langserver"), cand2PyMarker, exe)

	sep := string(os.PathListSeparator)
	t.Setenv("PATH", repoBin+sep+extraBin+sep+trustedBin)

	ctx := execguard.WithUntrustedRoots(context.Background(), extraUntrusted)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	r := NewRouter(RouterOptions{MaxSessions: 4})
	defer func() { _ = r.Close() }()

	if _, err := r.Session(ctx, "ts", repo); err != nil {
		t.Fatalf("Session(ts) with repo-local candidate #1 and trusted candidate #2 failed: %v", err)
	}
	if _, statErr := os.Stat(cand1TSMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("in-repo candidate #1 (tsgo) executed (stat err=%v)", statErr)
	}
	if _, statErr := os.Stat(cand2TSMarker); statErr != nil {
		t.Fatalf("trusted candidate #2 (typescript-language-server) did not launch: %v", statErr)
	}

	if _, err := r.Session(ctx, "py", repo); err != nil {
		t.Fatalf("Session(py) with untrusted-root candidate #1 and trusted candidate #2 failed: %v", err)
	}
	if _, statErr := os.Stat(cand1PyMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("untrusted-root candidate #1 (pyright-langserver) executed (stat err=%v)", statErr)
	}
	if _, statErr := os.Stat(cand2PyMarker); statErr != nil {
		t.Fatalf("trusted candidate #2 (basedpyright-langserver) did not launch: %v", statErr)
	}
}
