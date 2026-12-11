package knowledge_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard/execguardtest"
)

const (
	ingestSymbolID   = "sym-redteam-run"
	ingestChangeText = "change Run"
	ingestMaxCommits = 10
	ingestBase       = "package p\n\nfunc Run() int {\n\treturn 1\n}\n"
	ingestChanged    = "package p\n\nfunc Run() int {\n\treturn 2\n}\n"
)

// TestIngestGitHistory_RedTeamRepositoryCommands runs the knowledge git
// ingest against repositories whose configuration names commands that git
// log -p would run. Each case first proves the payload is reachable with an
// unhardened git log, then requires that the ingest runs nothing and still
// attributes the change to the edited symbol.
func TestIngestGitHistory_RedTeamRepositoryCommands(t *testing.T) {
	cases := []struct {
		name    string
		arm     func(f *execguardtest.Fixture) string
		control []string
		fires   []string
		// wantErr is set when the hardened ingest must fail closed instead
		// of letting the repository fetch data.
		wantErr bool
	}{
		{
			name: "diff driver textconv",
			arm: func(f *execguardtest.Fixture) string {
				f.Write(f.Repo, ".gitattributes", "*.go diff=evil\n")
				f.CommitAll(f.Repo, "attributes")
				f.AppendConfig(f.Repo, "[diff \"evil\"]\n\ttextconv = "+f.Passthrough("textconv"))
				return f.Repo
			},
			control: []string{"log", "-p", "-n3"},
			fires:   []string{"textconv"},
		},
		{
			name: "submodule external diff through diff.submodule",
			arm: func(f *execguardtest.Fixture) string {
				sub := f.AddSubmodule(f.Repo, "sub", map[string]string{"f.txt": "x\n"}, "f.txt")
				f.AppendConfig(sub, "[diff]\n\texternal = "+f.Trap("subdiff"))
				f.AppendConfig(f.Repo, "[diff]\n\tsubmodule = diff")
				return f.Repo
			},
			control: []string{"log", "-p", "-n1", "--no-ext-diff", "--no-textconv"},
			fires:   []string{"subdiff"},
		},
		{
			name: "signature verification program",
			arm: func(f *execguardtest.Fixture) string {
				f.SignHead(f.Repo)
				f.AppendConfig(f.Repo, fmt.Sprintf("[log]\n\tshowSignature = true\n[gpg]\n\tprogram = %s", f.Trap("gpg")))
				return f.Repo
			},
			control: []string{"log", "-n1", "--format=%H"},
			fires:   []string{"gpg"},
		},
		{
			name: "promisor upload-pack on a missing blob",
			arm: func(f *execguardtest.Fixture) string {
				return f.PartialClone(f.Repo, "run.go", "uploadpack")
			},
			control: []string{"log", "-p", "-n1"},
			fires:   []string{"uploadpack"},
			wantErr: true,
		},
	}
	symbols := []model.Symbol{{SymbolID: ingestSymbolID, FilePath: "run.go", Kind: "function",
		Language: "go", QualifiedName: "p.Run", StartLine: 3, EndLine: 5}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := execguardtest.New(t)
			f.Write(f.Repo, "run.go", ingestBase)
			f.CommitAll(f.Repo, "base")
			f.Write(f.Repo, "run.go", ingestChanged)
			change := f.CommitAll(f.Repo, ingestChangeText)
			repo := tc.arm(f)
			f.RequireQuiet("fixture construction")
			_, _ = f.Unhardened(repo, nil, tc.control...)
			f.RequireFired(fmt.Sprint(tc.control), tc.fires...)

			res, err := knowledge.IngestGitHistory(context.Background(), repo, symbols, ingestMaxCommits)
			f.RequireQuiet("knowledge git ingest")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ingest of a partial clone with a missing blob succeeded: %d change requests", len(res.ChangeRequests))
				}
				return
			}
			if err != nil {
				t.Fatalf("ingest: %v", err)
			}
			requireSymbolChange(t, res, change)
		})
	}
}

func requireSymbolChange(t *testing.T, res knowledge.GitIngestResult, commit string) {
	t.Helper()
	crIdx := slices.IndexFunc(res.ChangeRequests, func(cr model.ChangeRequest) bool { return cr.Title == ingestChangeText })
	if crIdx < 0 {
		t.Fatalf("no change request for commit %s among %d", commit, len(res.ChangeRequests))
	}
	crID := res.ChangeRequests[crIdx].CRID
	if !slices.ContainsFunc(res.SymbolChanges, func(sc model.SymbolChange) bool {
		return sc.SymbolID == ingestSymbolID && sc.CRID == crID
	}) {
		t.Fatalf("change %s not attributed to %s: %+v", crID, ingestSymbolID, res.SymbolChanges)
	}
}
