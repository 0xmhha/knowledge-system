package java

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestDetectJavacVersion_IgnoresRepositoryJavac plants javac in the
// repository, ahead of the trusted directory on PATH (with "." first), and
// checks that the probe never runs it.
func TestDetectJavacVersion_IgnoresRepositoryJavac(t *testing.T) {
	tests := []struct {
		name    string
		trusted map[string]string
		want    string
	}{
		{name: "uses the javac outside the repository", trusted: map[string]string{"javac": "echo 'javac 99.0.1'\n"}, want: "javac 99.0.1"},
		{name: "falls back when only the planted javac exists", want: "fallback-walker"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			f.Plant("javac")
			for name, body := range tc.trusted {
				f.Trusted(name, body)
			}
			t.Setenv("PATH", f.HostilePath())
			f.RequireReachable("javac", "-version")

			if got := detectJavacVersion(context.Background(), f.Repo); got != tc.want {
				t.Fatalf("detectJavacVersion = %q, want %q", got, tc.want)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted javac ran: %v", fired)
			}
		})
	}
}
