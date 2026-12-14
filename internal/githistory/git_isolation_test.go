package githistory

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

// TestRecoveryCommitIDs_RedTeamSignatureProgram covers the reflog read.
// With log.showSignature set, an unprotected git reflog verifies every
// signed entry with the repository's gpg program. Recovery must run nothing
// and still select the dangling signed commit.
func TestRecoveryCommitIDs_RedTeamSignatureProgram(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, "a.txt", "one\n")
	f.CommitAll(f.Repo, "base")
	f.Write(f.Repo, "a.txt", "two\n")
	f.CommitAll(f.Repo, "change")
	signed := f.SignHead(f.Repo)
	f.Git(f.Repo, "reset", "-q", "--soft", "HEAD~1")
	f.AppendConfig(f.Repo, fmt.Sprintf("[log]\n\tshowSignature = true\n[gpg]\n\tprogram = %s\n[core]\n\tfsmonitor = %s",
		f.Trap("gpg"), f.Trap("fsmonitor")))
	f.Hook(f.Repo, "reference-transaction")
	f.RequireQuiet("fixture construction")

	_, _ = f.Unhardened(f.Repo, nil, "reflog", "--all", "--pretty=%H")
	f.RequireFired("git reflog", "gpg")

	got, err := RecoveryCommitIDsContext(context.Background(), f.Repo, 10)
	f.RequireQuiet("Git recovery scan")
	if err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if !slices.Contains(got, signed) {
		t.Fatalf("recovery = %v, want the dangling signed commit %s", got, signed)
	}
}
