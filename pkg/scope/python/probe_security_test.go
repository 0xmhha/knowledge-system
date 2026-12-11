package python

import (
	"context"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestDetectPythonVersion_IgnoresRepositoryInterpreters plants python3 and
// python in the repository, ahead of the trusted directory on PATH (with
// "." first), and checks that the probe never runs them.
func TestDetectPythonVersion_IgnoresRepositoryInterpreters(t *testing.T) {
	tests := []struct {
		name    string
		trusted map[string]string
		want    string
	}{
		{name: "uses the python3 outside the repository", trusted: map[string]string{"python3": "echo 'Python 3.99.0'\n"}, want: "Python 3.99.0"},
		{name: "reports structural when only planted interpreters exist", want: "python-structural"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.NewTools(t)
			f.Plant("python3")
			f.Plant("python")
			for name, body := range tc.trusted {
				f.Trusted(name, body)
			}
			t.Setenv("PATH", f.HostilePath())
			f.RequireReachable("python3", "--version")

			if got := detectPythonVersion(context.Background(), f.Repo); got != tc.want {
				t.Fatalf("detectPythonVersion = %q, want %q", got, tc.want)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted interpreters ran: %v", fired)
			}
		})
	}
}
