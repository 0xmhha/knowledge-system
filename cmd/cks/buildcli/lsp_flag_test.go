package buildcli_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/buildcli"
	"github.com/0xmhha/knowledge-system/cmd/cks/reindexcli"
	"github.com/0xmhha/knowledge-system/pkg/cks"
)

const versionProbeArg = "--version"

func lspFlagCommands() map[string]func() *cobra.Command {
	return map[string]func() *cobra.Command{
		"build":     buildcli.NewCmd,
		"ckg build": func() *cobra.Command { return buildcli.NewCmdWithDefaultMode(cks.ModeGraphOnly) },
		"reindex":   reindexcli.NewCmd,
		"ckv reindex": func() *cobra.Command {
			return reindexcli.NewCmdWithDefaultMode(cks.ModeVectorOnly)
		},
	}
}

func TestBuildCLI_LSPFlag_DefaultsOffAndRejectsUnknownValues(t *testing.T) {
	for name, newCmd := range lspFlagCommands() {
		t.Run(name, func(t *testing.T) {
			flag := newCmd().Flags().Lookup(buildcli.LSPFlagName)
			if flag == nil {
				t.Fatalf("%s has no --%s flag", name, buildcli.LSPFlagName)
			}
			if flag.DefValue != "off" || flag.Value.String() != "off" {
				t.Fatalf("--%s default = %q (value %q), want off", buildcli.LSPFlagName, flag.DefValue, flag.Value.String())
			}

			on := newCmd()
			if err := on.ParseFlags([]string{"--lsp=on"}); err != nil {
				t.Fatalf("--lsp=on: %v", err)
			}
			if got := on.Flags().Lookup(buildcli.LSPFlagName).Value.String(); got != "on" {
				t.Fatalf("--lsp=on parsed as %q", got)
			}

			for _, bad := range []string{"--lsp=auto", "--lsp=true", "--lsp="} {
				if err := newCmd().ParseFlags([]string{bad}); err == nil {
					t.Errorf("%s accepted", bad)
				}
			}
		})
	}
}

// TestBuildCLI_LSPFlag_GatesServerLaunch_TS22 runs the real build command with
// every language server binary first on PATH and checks that only --lsp=on
// starts any of them.
func TestBuildCLI_LSPFlag_GatesServerLaunch_TS22(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake language servers are POSIX shell scripts")
	}
	repoDir := t.TempDir()
	writeTestFile(t, repoDir, "src/lib.rs", "pub fn helper() -> i32 { 1 }\npub fn entry() -> i32 { helper() }\n")
	writeTestFile(t, repoDir, "src/app.py", "def helper():\n    return 1\n\n\ndef entry():\n    return helper()\n")
	writeTestFile(t, repoDir, "src/App.java", "class App { int helper() { return 1; } int entry() { return helper(); } }\n")
	writeTestFile(t, repoDir, "src/main.c", "int helper(void) { return 1; }\nint entry(void) { return helper(); }\n")
	writeTestFile(t, repoDir, "src/app.ts", "export function helper(): number { return 1; }\nexport function entry(): number { return helper(); }\n")

	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "starts.log")
	servers := []string{"rust-analyzer", "pyright-langserver", "basedpyright-langserver", "jdtls", "clangd", "tsgo", "typescript-language-server"}
	for _, name := range servers {
		script := "#!/bin/sh\nprintf '%s %s\\n' \"${0##*/}\" \"$*\" >> '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	build := func(extra ...string) {
		t.Helper()
		args := append([]string{"--mode", "ckg", "--src", repoDir, "--db", filepath.Join(t.TempDir(), "graph_v2.db")}, extra...)
		if _, stderr, err := runBuildCLI(t, buildcli.NewCmd(), args...); err != nil {
			t.Fatalf("build %v: %v\nstderr=%s", extra, err, stderr)
		}
	}

	build()
	if started := serverLaunches(t, marker); len(started) != 0 {
		t.Fatalf("build without --lsp started servers: %v", started)
	}

	build("--lsp=on")
	started := serverLaunches(t, marker)
	for _, want := range []string{"rust-analyzer", "pyright-langserver", "jdtls", "clangd", "tsgo"} {
		if !slices.Contains(started, want) {
			t.Errorf("build --lsp=on did not start %s; started %v", want, started)
		}
	}
}

// serverLaunches returns the names of fake servers started as servers. The
// C/C++ scope extractor fingerprints the toolchain with "clangd --version"
// through execguard whatever --lsp says; that probe is not a server session
// and is left out.
func serverLaunches(t *testing.T, marker string) []string {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", marker, err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, args, _ := strings.Cut(line, " ")
		if name == "" || strings.TrimSpace(args) == versionProbeArg {
			continue
		}
		out = append(out, name)
	}
	return out
}
