package v2build_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// TestV2Build_RedTeamRepositoryGitCommands extends the untrusted-repository
// red-team with the git vectors a knowledge build reaches through history
// ingest and recovery: a diff textconv driver, signature verification, a
// filter clean driver, fsmonitor and hooks. The build must run none of them
// and still store the repository's commits.
func TestV2Build_RedTeamRepositoryGitCommands(t *testing.T) {
	f := execguardtest.New(t)
	f.Write(f.Repo, "go.mod", "module example.com/untrusted\n\ngo 1.25\n")
	f.Write(f.Repo, ".gitattributes", "*.go diff=evil filter=evil\n")
	f.Write(f.Repo, "main.go", "package untrusted\n\nfunc UntrustedGoFn() int { return 1 }\n")
	f.CommitAll(f.Repo, "base")
	f.Write(f.Repo, "main.go", "package untrusted\n\nfunc UntrustedGoFn() int { return 2 }\n")
	f.CommitAll(f.Repo, "change")
	f.SignHead(f.Repo)
	f.AppendConfig(f.Repo, fmt.Sprintf("[diff \"evil\"]\n\ttextconv = %s\n[filter \"evil\"]\n\tclean = %s\n"+
		"[log]\n\tshowSignature = true\n[gpg]\n\tprogram = %s\n[core]\n\tfsmonitor = %s",
		f.Passthrough("textconv"), f.Passthrough("clean"), f.Trap("gpg"), f.Trap("fsmonitor")))
	f.Hook(f.Repo, "reference-transaction")
	f.RequireQuiet("fixture construction")

	_, _ = f.Unhardened(f.Repo, nil, "log", "-p", "-n3")
	f.StatDirty(filepath.Join(f.Repo, "main.go"))
	_, _ = f.Unhardened(f.Repo, nil, "status", "--porcelain")
	f.RequireFired("git log -p and git status", "textconv", "gpg", "fsmonitor", "clean")

	f.StatDirty(filepath.Join(f.Repo, "main.go"))
	dbPath := filepath.Join(f.Path("out"), "graph_v2.db")
	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:       f.Repo,
		DBPath:        dbPath,
		Mode:          v2build.ModeHybrid,
		WithKnowledge: true,
		Embedder:      "hash",
		EmbedDim:      64,
		MaxGitCommits: 10,
	})
	f.RequireQuiet("knowledge build")
	if err != nil {
		t.Fatalf("v2build.Run: %v", err)
	}
	if res.BuildReport.SymbolsWritten == 0 {
		t.Fatal("no symbols indexed")
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var commits int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM change_requests WHERE title IN ('base', 'change', 'signed commit')`).Scan(&commits); err != nil {
		t.Fatal(err)
	}
	if commits != 3 {
		t.Fatalf("stored %d of 3 commits", commits)
	}
}
