package cc

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestDetectCCToolchain_IgnoresRepositoryTools plants clangd, clang and gcc
// in the repository, ahead of the trusted directory on PATH (with "."
// first), and checks that the probe never runs them.
func TestDetectCCToolchain_IgnoresRepositoryTools(t *testing.T) {
	tests := []struct {
		name    string
		trusted map[string]string
		want    string
	}{
		{name: "uses the clangd outside the repository", trusted: map[string]string{"clangd": "echo 'trusted clangd 1.0'\n"}, want: "trusted clangd 1.0"},
		{name: "falls through to the gcc outside the repository", trusted: map[string]string{"gcc": "echo 'trusted gcc 1.0'\n"}, want: "trusted gcc 1.0"},
		{name: "reports unknown when only planted tools exist", want: "cc-unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			for _, bin := range []string{"clangd", "clang", "gcc"} {
				f.Plant(bin)
			}
			for name, body := range tc.trusted {
				f.Trusted(name, body)
			}
			t.Setenv("PATH", f.HostilePath())
			f.RequireReachable("clangd", "--version")

			if got := detectCCToolchain(context.Background(), f.Repo); got != tc.want {
				t.Fatalf("detectCCToolchain = %q, want %q", got, tc.want)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted tools ran: %v", fired)
			}
		})
	}
}
