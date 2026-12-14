package setup

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func collectFlagValues(argv []string, flag string) []string {
	var out []string
	for i := 0; i < len(argv); i++ {
		if argv[i] == flag && i+1 < len(argv) {
			out = append(out, argv[i+1])
			i++
		}
	}
	return out
}

func stepByID(t *testing.T, p Plan, id string) Step {
	t.Helper()
	for _, s := range p.Steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("plan missing step %q", id)
	return Step{}
}

func TestBuildPlan_PassesScopeFileAndExtraDocsToV2Build(t *testing.T) {
	tmp := t.TempDir()
	docA := filepath.Join(tmp, "docs-a")
	docB := filepath.Join(tmp, "docs-b")
	semDir := filepath.Join(tmp, "semantic")
	domainDir := filepath.Join(tmp, "domain-knowledge")
	flowFile := filepath.Join(tmp, "flow", "corpus.jsonl")

	plan, err := BuildPlan(Options{
		Src:                     filepath.Join(tmp, "src"),
		Out:                     filepath.Join(tmp, "out"),
		CksBin:                  "cks",
		Embedder:                "hash",
		FilelistConfig:          filepath.Join(tmp, "filelist.yaml"),
		DomainKnowledge:         domainDir,
		RetainedCorporaPrepared: true,
		SemanticCorpus:          semDir,
		DocumentCorpora:         []string{docA, docB},
		FlowCorpus:              flowFile,
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}

	buildStep := stepByID(t, plan, "v2-build")
	wantScope := filepath.Join(tmp, "out", "build-scope.json")
	if got := collectFlagValues(buildStep.Cmd, "--scope-file"); !reflect.DeepEqual(got, []string{wantScope}) {
		t.Fatalf("--scope-file = %v, want [%s]", got, wantScope)
	}

	wantDocs := []string{
		filepath.Join(tmp, "generated", "domain-corpus"),
		semDir,
		docA,
		docB,
		filepath.Dir(flowFile),
	}
	if got := collectFlagValues(buildStep.Cmd, "--extra-docs"); !reflect.DeepEqual(got, wantDocs) {
		t.Fatalf("--extra-docs = %v, want %v", got, wantDocs)
	}

	// Unprepared DomainKnowledge corpus is included if exported on disk, skipped if absent.
	unpreparedPlan, err := BuildPlan(Options{
		Src:             filepath.Join(tmp, "src"),
		Out:             filepath.Join(tmp, "out2"),
		Embedder:        "hash",
		DomainKnowledge: domainDir,
	})
	if err != nil {
		t.Fatalf("BuildPlan unprepared: %v", err)
	}
	if got := collectFlagValues(stepByID(t, unpreparedPlan, "v2-build").Cmd, "--extra-docs"); len(got) != 0 {
		t.Fatalf("expected no --extra-docs before domain export exists, got %v", got)
	}

	exportedDomainDir := filepath.Join(tmp, "generated", "domain-corpus")
	if err := os.MkdirAll(exportedDomainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingPlan, err := BuildPlan(Options{
		Src:             filepath.Join(tmp, "src"),
		Out:             filepath.Join(tmp, "out2"),
		Embedder:        "hash",
		DomainKnowledge: domainDir,
	})
	if err != nil {
		t.Fatalf("BuildPlan existing domain corpus: %v", err)
	}
	if got := collectFlagValues(stepByID(t, existingPlan, "v2-build").Cmd, "--extra-docs"); !reflect.DeepEqual(got, []string{exportedDomainDir}) {
		t.Fatalf("--extra-docs with existing domain corpus = %v, want [%s]", got, exportedDomainDir)
	}

	// SkipVector still forwards --scope-file to ckg build, and skips --extra-docs.
	ckgPlan, err := BuildPlan(Options{
		Src:             filepath.Join(tmp, "src"),
		Out:             filepath.Join(tmp, "out3"),
		SkipVector:      true,
		FilelistConfig:  filepath.Join(tmp, "filelist.yaml"),
		SemanticCorpus:  semDir,
		DocumentCorpora: []string{docA},
	})
	if err != nil {
		t.Fatalf("BuildPlan SkipVector: %v", err)
	}
	ckgBuild := stepByID(t, ckgPlan, "v2-build")
	wantCKGScope := filepath.Join(tmp, "out3", "build-scope.json")
	if got := collectFlagValues(ckgBuild.Cmd, "--scope-file"); !reflect.DeepEqual(got, []string{wantCKGScope}) {
		t.Fatalf("ckg --scope-file = %v, want [%s]", got, wantCKGScope)
	}
	if got := collectFlagValues(ckgBuild.Cmd, "--extra-docs"); len(got) != 0 {
		t.Fatalf("ckg plan should not pass --extra-docs, got %v", got)
	}
}
