package execguard_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

func TestWithUntrustedRoots(t *testing.T) {
	ctx := execguard.WithUntrustedRoots(context.Background(), "/a", "", "/b")
	ctx = execguard.WithUntrustedRoots(ctx, "/b", "/c")
	if got, want := execguard.UntrustedRoots(ctx), []string{"/a", "/b", "/c"}; !slices.Equal(got, want) {
		t.Fatalf("UntrustedRoots = %v, want %v", got, want)
	}
	if got := execguard.UntrustedRoots(context.Background()); got != nil {
		t.Fatalf("UntrustedRoots(empty ctx) = %v, want nil", got)
	}
}

// TestRunner_UntrustedRootsFromContext runs a probe against a copy of a
// repository while the original, which ships a planted probe, comes first
// on PATH. The copy's own guard trusts the original; the roots on the
// context must not.
func TestRunner_UntrustedRootsFromContext(t *testing.T) {
	runner := execguard.NewRunner()
	f := execguardtest.NewTools(t)
	f.Plant("probe")
	f.Trusted("probe", "printf 'PATH=%s\\n' \"$PATH\"\n")
	t.Setenv("PATH", f.HostilePath())
	f.RequireReachable("probe")
	workCopy := t.TempDir()

	// Control: guarding the copy alone still runs the original's probe.
	res, _ := runner.Run(context.Background(), "probe", nil, execguard.Options{Dir: workCopy, RepoRoot: workCopy})
	if len(f.Fired()) == 0 {
		t.Fatalf("control: copy guard alone ran no planted probe (output %q)", res.Stdout)
	}
	f.ClearMarkers()

	tests := []struct {
		name     string
		repoRoot string
	}{
		{name: "with repo root", repoRoot: workCopy},
		{name: "without repo root", repoRoot: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := execguard.WithUntrustedRoots(context.Background(), f.Repo)
			res, err := runner.Run(ctx, "probe", nil, execguard.Options{Dir: workCopy, RepoRoot: tc.repoRoot})
			if err != nil {
				t.Fatalf("Run: %v (output %q)", err, res.Stdout)
			}
			if fired := f.Fired(); len(fired) != 0 {
				t.Fatalf("planted probe ran: %v", fired)
			}
			out := strings.TrimSpace(string(res.Stdout))
			pathList, ok := strings.CutPrefix(out, "PATH=")
			if !ok {
				t.Fatalf("trusted probe did not run: %q", out)
			}
			guard := execguard.NewRepoGuard(f.Repo)
			for _, entry := range filepath.SplitList(pathList) {
				if !filepath.IsAbs(entry) || guard.Contains(entry) {
					t.Errorf("child PATH keeps untrusted entry %q in %q", entry, pathList)
				}
			}
		})
	}
}
