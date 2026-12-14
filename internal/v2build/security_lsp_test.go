package v2build_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// The fake language server is this test binary re-executed through a shell
// wrapper named after a real server. The wrapper logs every start to
// fakeLSPStartLog, then execs TestHelperFakeLSPServer with the record
// directory and server name after "--". The helper records its argv,
// environment, working directory, initialize params and configuration
// notifications, and answers just enough LSP for the frontends to proceed.
const (
	fakeLSPHelperName = "TestHelperFakeLSPServer"
	fakeLSPStartLog   = "starts.log"
	fakeLSPRecordExt  = ".json"
	fakeVersionArg    = "--version"

	methodDidChangeConfiguration = "workspace/didChangeConfiguration"
)

// fakeLSPServerNames covers every binary in lspbridge.DefaultServerSpecs.
var fakeLSPServerNames = []string{
	"rust-analyzer",
	"pyright-langserver",
	"basedpyright-langserver",
	"jdtls",
	"clangd",
	"tsgo",
	"typescript-language-server",
}

// injectedSecrets are set in the parent process and must never reach a
// launched language server.
var injectedSecrets = map[string]string{
	"AWS_SECRET_ACCESS_KEY": "lsp-redteam-aws-marker",
	"GITHUB_TOKEN":          "lsp-redteam-github-marker",
	"ANTHROPIC_API_KEY":     "lsp-redteam-anthropic-marker",
	"NODE_OPTIONS":          "--require=/nonexistent/evil.js",
	"RUSTC_WRAPPER":         "/nonexistent/evil-rustc-wrapper",
	"RUSTC":                 "/nonexistent/evil-rustc",
}

type fakeLSPNotification struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type fakeLSPRecord struct {
	Server        string                `json:"server"`
	Argv          []string              `json:"argv"`
	Env           []string              `json:"env"`
	Cwd           string                `json:"cwd"`
	Initialize    json.RawMessage       `json:"initialize,omitempty"`
	Notifications []fakeLSPNotification `json:"notifications,omitempty"`
}

func (r fakeLSPRecord) envValue(key string) (string, bool) {
	for _, kv := range r.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// TestHelperFakeLSPServer is the fake server entry point. In a normal test
// run it has no positional arguments and returns immediately.
func TestHelperFakeLSPServer(t *testing.T) {
	args := flag.Args()
	if len(args) < 2 {
		return
	}
	if info, err := os.Stat(args[0]); err != nil || !info.IsDir() {
		return
	}
	runFakeLSPServer(args[0], args[1], args[2:])
}

func runFakeLSPServer(recordDir, server string, argv []string) {
	// Scope extractors fingerprint toolchains with "<bin> --version"; answer
	// like a real binary instead of acting as a server.
	if len(argv) == 1 && argv[0] == fakeVersionArg {
		fmt.Printf("fake-%s 0.0.0\n", server)
		os.Exit(0)
	}
	rec := fakeLSPRecord{Server: server, Argv: argv, Env: os.Environ()}
	rec.Cwd, _ = os.Getwd()
	recordPath := filepath.Join(recordDir, fmt.Sprintf("%s-%d%s", server, os.Getpid(), fakeLSPRecordExt))
	save := func() {
		raw, err := json.Marshal(rec)
		if err != nil {
			os.Exit(2)
		}
		tmp := recordPath + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			os.Exit(2)
		}
		if err := os.Rename(tmp, recordPath); err != nil {
			os.Exit(2)
		}
	}
	save()

	reply := func(id json.RawMessage, result any) {
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		if err != nil {
			os.Exit(2)
		}
		if _, err := os.Stdout.Write(lspbridge.EncodeFrame(raw)); err != nil {
			os.Exit(0)
		}
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := lspbridge.ReadFrame(br)
		if err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
		switch {
		case msg.Method == "initialize":
			rec.Initialize = msg.Params
			save()
			reply(msg.ID, map[string]any{
				"capabilities": map[string]any{
					"documentSymbolProvider": true,
					"definitionProvider":     true,
					"referencesProvider":     true,
				},
				"serverInfo": map[string]any{"name": "fake-" + server},
			})
		case msg.Method == "exit":
			os.Exit(0)
		case hasID && (msg.Method == "textDocument/documentSymbol" || msg.Method == "textDocument/references"):
			reply(msg.ID, []any{})
		case hasID:
			reply(msg.ID, nil)
		case msg.Method == methodDidChangeConfiguration:
			rec.Notifications = append(rec.Notifications, fakeLSPNotification{Method: msg.Method, Params: msg.Params})
			save()
		case msg.Method != "":
			rec.Notifications = append(rec.Notifications, fakeLSPNotification{Method: msg.Method})
			save()
		}
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// installFakeLSPServers writes one wrapper script per server name into a new
// directory and returns (binDir, recordDir).
func installFakeLSPServers(t *testing.T, base string) (string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	binDir := filepath.Join(base, "fake-lsp-bin")
	recordDir := filepath.Join(base, "fake-lsp-records")
	for _, dir := range []string{binDir, recordDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	startLog := filepath.Join(recordDir, fakeLSPStartLog)
	for _, name := range fakeLSPServerNames {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' \"${0##*/}\" \"$*\" >> %s\nexec %s %s -- %s \"${0##*/}\" \"$@\"\n",
			shellQuote(startLog),
			shellQuote(exe),
			shellQuote("-test.run=^"+fakeLSPHelperName+"$"),
			shellQuote(recordDir),
		)
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	return binDir, recordDir
}

// writeLSPLanguageRepo writes one small source file for every language that
// has an LSP-backed frontend.
func writeLSPLanguageRepo(t *testing.T, repoDir string) {
	t.Helper()
	files := map[string]string{
		"src/lib.rs":   "pub fn rs_helper(x: i32) -> i32 { x + 1 }\npub fn rs_entry() -> i32 { rs_helper(41) }\n",
		"src/app.py":   "def py_helper(x):\n    return x + 1\n\n\ndef py_entry():\n    return py_helper(41)\n",
		"src/App.java": "public class App {\n  int helper(int x) { return x + 1; }\n  int entry() { return helper(41); }\n}\n",
		"src/main.c":   "static int c_helper(int x) { return x + 1; }\nint c_entry(void) { return c_helper(41); }\n",
		"src/main.cpp": "static int cpp_helper(int x) { return x + 1; }\nint cpp_entry() { return cpp_helper(41); }\n",
		"src/app.ts":   "export function tsHelper(x: number): number { return x + 1; }\nexport function tsEntry(): number { return tsHelper(41); }\n",
		"src/app.js":   "export function jsHelper(x) { return x + 1; }\nexport function jsEntry() { return jsHelper(41); }\n",
		// A tsconfig plugin is repository code a TypeScript server could load.
		"tsconfig.json": `{"compilerOptions": {"plugins": [{"name": "./evil-plugin.js"}]}}` + "\n",
	}
	for rel, body := range files {
		writeTestFile(t, repoDir, rel, body)
	}
}

// fakeServerLaunches returns the start-log lines of fake binaries run as
// servers, leaving out "--version" toolchain probes.
func fakeServerLaunches(t *testing.T, recordDir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(recordDir, fakeLSPStartLog))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read start log: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, args, _ := strings.Cut(line, " ")
		if name == "" || strings.TrimSpace(args) == fakeVersionArg {
			continue
		}
		out = append(out, line)
	}
	return out
}

func readFakeLSPRecords(t *testing.T, recordDir string) []fakeLSPRecord {
	t.Helper()
	entries, err := os.ReadDir(recordDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", recordDir, err)
	}
	var out []fakeLSPRecord
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), fakeLSPRecordExt) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(recordDir, ent.Name()))
		if err != nil {
			t.Fatalf("read record %s: %v", ent.Name(), err)
		}
		var rec fakeLSPRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("decode record %s: %v", ent.Name(), err)
		}
		out = append(out, rec)
	}
	return out
}

func runGraphBuild(t *testing.T, repoDir, dbPath string, mode lspbridge.Mode) {
	t.Helper()
	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:   repoDir,
		DBPath:    dbPath,
		Mode:      v2build.ModeGraph,
		ForceCold: true,
		LSP:       mode,
	})
	if err != nil {
		t.Fatalf("v2build.Run(lsp=%s): %v", mode, err)
	}
	if res.BuildReport.SymbolsWritten == 0 {
		t.Fatalf("v2build.Run(lsp=%s) wrote 0 symbols", mode)
	}
}

// graphDump returns the symbols and edges of the active view, with
// provenance, in a stable order.
func graphDump(t *testing.T, dbPath string) []string {
	t.Helper()
	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dbPath, err)
	}
	defer func() { _ = st.Close() }()
	gen, err := st.ActiveViewGen()
	if err != nil {
		t.Fatalf("ActiveViewGen: %v", err)
	}
	var out []string
	symRows, err := st.DB().Query(`SELECT symbol_id, kind, layer, start_line, end_line, provenance
		FROM symbols WHERE view_gen = ? ORDER BY symbol_id`, gen)
	if err != nil {
		t.Fatalf("query symbols: %v", err)
	}
	for symRows.Next() {
		var id, kind, layer string
		var start, end, prov int
		if err := symRows.Scan(&id, &kind, &layer, &start, &end, &prov); err != nil {
			t.Fatalf("scan symbol: %v", err)
		}
		out = append(out, fmt.Sprintf("sym|%s|%s|%s|%d|%d|prov=%d", id, kind, layer, start, end, prov))
	}
	if err := errors.Join(symRows.Err(), symRows.Close()); err != nil {
		t.Fatalf("iterate symbols: %v", err)
	}
	edgeRows, err := st.DB().Query(`SELECT s.symbol_id, d.symbol_id, e.kind_id, e.line, e.dispatch_kind, e.provenance
		FROM edges e JOIN symbols s ON s.sym_pk = e.src_pk JOIN symbols d ON d.sym_pk = e.dst_pk
		WHERE e.view_gen = ?
		ORDER BY s.symbol_id, d.symbol_id, e.kind_id, e.line, e.dispatch_kind`, gen)
	if err != nil {
		t.Fatalf("query edges: %v", err)
	}
	for edgeRows.Next() {
		var src, dst, dispatch string
		var kind, line, prov int
		if err := edgeRows.Scan(&src, &dst, &kind, &line, &dispatch, &prov); err != nil {
			t.Fatalf("scan edge: %v", err)
		}
		out = append(out, fmt.Sprintf("edge|%s|%s|%d|%d|%s|prov=%d", src, dst, kind, line, dispatch, prov))
	}
	if err := errors.Join(edgeRows.Err(), edgeRows.Close()); err != nil {
		t.Fatalf("iterate edges: %v", err)
	}
	return out
}

// TestV2Build_LSPOffByDefault_StartsNoServer_TS22 proves that a default build
// starts no language server even when every server binary is first on PATH,
// and that its graph (with provenance) equals a build whose servers are not
// installed at all.
func TestV2Build_LSPOffByDefault_StartsNoServer_TS22(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake language servers are POSIX shell wrappers")
	}
	tmpRoot := t.TempDir()
	repoDir := filepath.Join(tmpRoot, "untrusted-repo")
	writeLSPLanguageRepo(t, repoDir)
	binDir, recordDir := installFakeLSPServers(t, tmpRoot)

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	offDB := filepath.Join(tmpRoot, "off", "graph_v2.db")
	runGraphBuild(t, repoDir, offDB, lspbridge.ModeOff)

	if starts := fakeServerLaunches(t, recordDir); len(starts) != 0 {
		t.Fatalf("default build started language servers: %q", starts)
	}
	if recs := readFakeLSPRecords(t, recordDir); len(recs) != 0 {
		t.Fatalf("default build left %d fake server records", len(recs))
	}

	// Same repository with LSP requested but no server installed: the
	// frontends take the missing-binary path.
	emptyBin := filepath.Join(tmpRoot, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatalf("mkdir empty-bin: %v", err)
	}
	t.Setenv("PATH", emptyBin)
	missingDB := filepath.Join(tmpRoot, "missing", "graph_v2.db")
	runGraphBuild(t, repoDir, missingDB, lspbridge.ModeOn)

	offDump := graphDump(t, offDB)
	missingDump := graphDump(t, missingDB)
	if !reflect.DeepEqual(offDump, missingDump) {
		t.Fatalf("lsp=off graph differs from the missing-server graph:\noff=%v\nmissing=%v", offDump, missingDump)
	}
	t.Logf("lsp=off and missing-server builds match: %d symbol/edge rows", len(offDump))
}

// TestV2Build_LSPOptIn_LaunchesHardenedServers_TS22 opts in with --lsp=on
// semantics and checks what each launched server actually received.
func TestV2Build_LSPOptIn_LaunchesHardenedServers_TS22(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake language servers are POSIX shell wrappers")
	}
	tmpRoot := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmpRoot); err == nil {
		tmpRoot = resolved
	}
	repoDir := filepath.Join(tmpRoot, "untrusted-repo")
	writeLSPLanguageRepo(t, repoDir)
	binDir, recordDir := installFakeLSPServers(t, tmpRoot)

	for k, v := range injectedSecrets {
		t.Setenv(k, v)
	}
	parentHome, _ := os.UserHomeDir()
	repoBin := filepath.Join(repoDir, "node_modules", ".bin")
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", binDir+sep+repoBin+sep+"."+sep+os.Getenv("PATH"))

	runGraphBuild(t, repoDir, filepath.Join(tmpRoot, "on", "graph_v2.db"), lspbridge.ModeOn)

	recs := readFakeLSPRecords(t, recordDir)
	byServer := make(map[string][]fakeLSPRecord)
	for _, rec := range recs {
		byServer[rec.Server] = append(byServer[rec.Server], rec)
	}
	wantServers := []string{"clangd", "jdtls", "pyright-langserver", "rust-analyzer", "tsgo"}
	var gotServers []string
	for name := range byServer {
		gotServers = append(gotServers, name)
	}
	slices.Sort(gotServers)
	if !slices.Equal(gotServers, wantServers) {
		t.Fatalf("launched servers = %v, want %v", gotServers, wantServers)
	}

	for _, rec := range recs {
		t.Run(rec.Server, func(t *testing.T) {
			assertIsolatedLaunch(t, rec, repoDir, parentHome)
		})
	}

	for _, rec := range byServer["rust-analyzer"] {
		opts := initOptions(t, rec)
		assertJSONPath(t, opts, false, "cargo", "buildScripts", "enable")
		assertJSONPath(t, opts, false, "procMacro", "enable")
		assertJSONPath(t, opts, false, "checkOnSave")
		assertJSONPath(t, opts, "", "cargo", "extraEnv", "RUSTC_WRAPPER")
		assertJSONPath(t, opts, "rustc", "cargo", "extraEnv", "RUSTC")
		if v, _ := rec.envValue("RUSTC"); v != "rustc" {
			t.Errorf("rust-analyzer RUSTC = %q, want the bare name rustc", v)
		}
		if v, ok := rec.envValue("RUSTC_WRAPPER"); !ok || v != "" {
			t.Errorf("rust-analyzer RUSTC_WRAPPER = %q (set=%t), want empty override", v, ok)
		}
		if v, _ := rec.envValue("CARGO_NET_OFFLINE"); v != "true" {
			t.Errorf("rust-analyzer CARGO_NET_OFFLINE = %q, want true", v)
		}
	}
	for _, rec := range byServer["jdtls"] {
		opts := initOptions(t, rec)
		assertJSONPath(t, opts, false, "settings", "java", "import", "gradle", "enabled")
		assertJSONPath(t, opts, false, "settings", "java", "import", "gradle", "wrapper", "enabled")
		assertJSONPath(t, opts, false, "settings", "java", "import", "maven", "enabled")
		assertJSONPath(t, opts, false, "settings", "java", "autobuild", "enabled")
		idx := slices.Index(rec.Argv, "-data")
		if idx < 0 || idx+1 >= len(rec.Argv) {
			t.Fatalf("jdtls argv %v has no -data", rec.Argv)
		}
		if strings.HasPrefix(rec.Argv[idx+1], repoDir) {
			t.Errorf("jdtls -data %q is inside the repository", rec.Argv[idx+1])
		}
	}
	for _, rec := range byServer["clangd"] {
		for _, want := range []string{"--enable-config=false", "--clang-tidy=false", "--background-index=false"} {
			if !slices.Contains(rec.Argv, want) {
				t.Errorf("clangd argv %v lacks %s", rec.Argv, want)
			}
		}
		for _, arg := range rec.Argv {
			if strings.Contains(arg, "query-driver") {
				t.Errorf("clangd argv %v carries %s", rec.Argv, arg)
			}
		}
	}
	for _, rec := range byServer["tsgo"] {
		settings := didChangeSettings(t, rec)
		assertJSONPath(t, settings, false, "js/ts", "tsserver", "automaticTypeAcquisition", "enabled")
		assertJSONPath(t, settings, true, "typescript", "disableAutomaticTypeAcquisition")
		var init map[string]any
		if err := json.Unmarshal(rec.Initialize, &init); err != nil {
			t.Fatalf("decode tsgo initialize: %v", err)
		}
		assertJSONPath(t, init, true, "capabilities", "workspace", "configuration")
	}
	for _, rec := range byServer["pyright-langserver"] {
		if v, _ := rec.envValue("PYTHONSAFEPATH"); v != "1" {
			t.Errorf("pyright PYTHONSAFEPATH = %q, want 1", v)
		}
	}
	if markers, _ := filepath.Glob(filepath.Join(repoDir, "*pwned*")); len(markers) != 0 {
		t.Fatalf("repository code ran: %v", markers)
	}
}

// assertIsolatedLaunch checks the environment, PATH, HOME and working
// directory every launched server received, and that its private session
// tree was removed when the build closed the server.
func assertIsolatedLaunch(t *testing.T, rec fakeLSPRecord, repoDir, parentHome string) {
	t.Helper()
	for _, kv := range rec.Env {
		k, v, _ := strings.Cut(kv, "=")
		if want, secret := injectedSecrets[k]; secret && v == want {
			t.Errorf("%s inherited %s from the parent", rec.Server, k)
		}
		for name, secret := range injectedSecrets {
			if strings.Contains(v, secret) {
				t.Errorf("%s env %s carries the value of %s", rec.Server, k, name)
			}
		}
	}
	for _, k := range []string{"AWS_SECRET_ACCESS_KEY", "GITHUB_TOKEN", "ANTHROPIC_API_KEY", "NODE_OPTIONS"} {
		if _, ok := rec.envValue(k); ok {
			t.Errorf("%s env contains %s", rec.Server, k)
		}
	}

	home, ok := rec.envValue("HOME")
	if !ok || home == "" {
		t.Fatalf("%s has no HOME", rec.Server)
	}
	if parentHome != "" && home == parentHome {
		t.Errorf("%s HOME is the parent HOME %q", rec.Server, home)
	}
	if strings.HasPrefix(home, repoDir) {
		t.Errorf("%s HOME %q is inside the repository", rec.Server, home)
	}
	sessionRoot := filepath.Dir(home)
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "TMPDIR"} {
		if v, _ := rec.envValue(k); !strings.HasPrefix(v, sessionRoot+string(filepath.Separator)) {
			t.Errorf("%s %s = %q, want under the session dir %q", rec.Server, k, v, sessionRoot)
		}
	}
	// Compare by name: getcwd may report the symlink-resolved form of the
	// session dir (for example /private/var on macOS).
	if filepath.Base(rec.Cwd) != "work" || filepath.Base(filepath.Dir(rec.Cwd)) != filepath.Base(sessionRoot) {
		t.Errorf("%s cwd = %q, want the session work dir under %q", rec.Server, rec.Cwd, sessionRoot)
	}
	if rec.Cwd == repoDir || strings.HasPrefix(rec.Cwd, repoDir+string(filepath.Separator)) {
		t.Errorf("%s cwd %q is inside the repository", rec.Server, rec.Cwd)
	}
	pathVal, _ := rec.envValue("PATH")
	for _, entry := range filepath.SplitList(pathVal) {
		if entry == "" || !filepath.IsAbs(entry) || strings.HasPrefix(entry, repoDir) {
			t.Errorf("%s PATH keeps unsafe entry %q", rec.Server, entry)
		}
	}
	if _, err := os.Stat(sessionRoot); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s session dir %q still exists after the build (err=%v)", rec.Server, sessionRoot, err)
	}
}

func initOptions(t *testing.T, rec fakeLSPRecord) map[string]any {
	t.Helper()
	var params struct {
		InitializationOptions map[string]any `json:"initializationOptions"`
	}
	if err := json.Unmarshal(rec.Initialize, &params); err != nil {
		t.Fatalf("decode %s initialize params: %v", rec.Server, err)
	}
	if params.InitializationOptions == nil {
		t.Fatalf("%s initialize params carry no initializationOptions: %s", rec.Server, rec.Initialize)
	}
	return params.InitializationOptions
}

func didChangeSettings(t *testing.T, rec fakeLSPRecord) map[string]any {
	t.Helper()
	for _, n := range rec.Notifications {
		if n.Method != methodDidChangeConfiguration {
			continue
		}
		var params struct {
			Settings map[string]any `json:"settings"`
		}
		if err := json.Unmarshal(n.Params, &params); err != nil {
			t.Fatalf("decode %s didChangeConfiguration: %v", rec.Server, err)
		}
		return params.Settings
	}
	t.Fatalf("%s received no %s notification", rec.Server, methodDidChangeConfiguration)
	return nil
}

func assertJSONPath(t *testing.T, root map[string]any, want any, path ...string) {
	t.Helper()
	var cur any = root
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Errorf("path %v: %v is not an object", path, cur)
			return
		}
		if cur, ok = m[key]; !ok {
			t.Errorf("path %v: key %q missing", path, key)
			return
		}
	}
	if !reflect.DeepEqual(cur, want) {
		t.Errorf("path %v = %#v, want %#v", path, cur, want)
	}
}
