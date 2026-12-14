package typescript

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// trustedTSC stands in for a global tsc: like the real one (#!/usr/bin/env
// node) it runs node by bare name, so a "." or repository entry in the
// child's PATH would run the repository's node.
const trustedTSC = `node
case "$1" in
--version) echo 'Version 9.9.9' ;;
--noEmit) echo "$PWD/src/index.ts" ;;
*) exit 1 ;;
esac
`

// TestExtract_IgnoresRepositoryTSC plants tsc (top level and
// node_modules/.bin) and node in the repository, ahead of the trusted
// directory on PATH (with "." first), and checks that neither the tsc
// lookup nor tsc's own node lookup reaches them.
func TestExtract_IgnoresRepositoryTSC(t *testing.T) {
	tests := []struct {
		name        string
		trusted     map[string]string
		wantVersion string
	}{
		{name: "uses the tsc and node outside the repository",
			trusted:     map[string]string{"tsc": trustedTSC, "node": "exit 0\n"},
			wantVersion: "Version 9.9.9"},
		{name: "falls back when only the planted tsc exists", wantVersion: "fallback-walker"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			f.Plant("tsc")
			f.Plant("node_modules/.bin/tsc")
			f.Plant("node")
			for name, body := range tc.trusted {
				f.Trusted(name, body)
			}
			writeProbeFile(t, filepath.Join(f.Repo, "tsconfig.json"), `{"include":["src/**/*"]}`)
			writeProbeFile(t, filepath.Join(f.Repo, "src", "index.ts"), "export const ok = true;\n")
			t.Setenv("PATH", f.HostilePath())
			f.RequireReachable("tsc", "--version")
			if _, ok := tc.trusted["tsc"]; ok {
				// The trusted tsc, run without a sanitized PATH, reaches the
				// repository's node through ".".
				f.RequireReachable(filepath.Join(f.Bin, "tsc"), "--version")
			}

			scope, err := NewExtractor().Extract(context.Background(), f.Repo, spi.ScopeOptions{})
			if err != nil {
				t.Fatalf("Extract: %v", err)
			}
			if want := sha256Hex([]byte(tc.wantVersion)); scope.ToolchainHash != want {
				t.Fatalf("ToolchainHash = %s, want hash of %q", scope.ToolchainHash, tc.wantVersion)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted tools ran: %v", fired)
			}
		})
	}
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
