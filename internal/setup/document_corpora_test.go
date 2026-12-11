package setup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDocumentCorporaConfigSelectsOnlyExplicitRoots(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "setup.yaml")
	if err := os.WriteFile(path, []byte("src: source\nout: dataset\ndocument_corpora: [notes, other]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o, err := LoadConfigStrict(path)
	if err != nil || !reflect.DeepEqual(o.DocumentCorpora, []string{filepath.Join(root, "notes"), filepath.Join(root, "other")}) {
		t.Fatalf("document paths are not config-relative: %+v %v", o, err)
	}
	if err := os.WriteFile(path, []byte("src: source\nout: dataset\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o, err = LoadConfigStrict(path)
	if err != nil || len(o.DocumentCorpora) != 0 {
		t.Fatalf("documents were selected implicitly: %+v %v", o, err)
	}
}

func TestDocumentRootsRefuseAmbiguousSelections(t *testing.T) {
	for name, o := range map[string]Options{
		"blank":         {DocumentCorpora: []string{" "}},
		"duplicate":     {DocumentCorpora: []string{"/notes", "/notes/../notes"}},
		"semantic":      {SemanticCorpus: "/notes", DocumentCorpora: []string{"/notes"}},
		"domain":        {DomainKnowledge: "/pack/domain", DerivedDir: "/derived", DocumentCorpora: []string{"/derived/domain-corpus"}},
		"flow":          {FlowCorpus: "/flows/corpus.jsonl", DocumentCorpora: []string{"/flows"}},
		"relative_flow": {FlowCorpus: "corpus.jsonl", DocumentCorpora: []string{"."}},
		"too_many":      {DocumentCorpora: make([]string, 17)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ExtraDocumentRoots(o); err == nil {
				t.Fatal("ambiguous input was accepted")
			}
		})
	}
}

func TestRetainedDocumentRootsUseExactlyVectorOriginOrder(t *testing.T) {
	o := Options{DomainKnowledge: "/pack/domain", DerivedDir: "/derived", SemanticCorpus: "/semantic", DocumentCorpora: []string{"/manager/notes", "/other/notes"}, FlowCorpus: "/flows/corpus.jsonl"}
	roots, err := RetainedDocumentRoots(o)
	want := []string{"/derived/domain-corpus", "/semantic", "/manager/notes", "/other/notes", "/flows"}
	if err != nil || !reflect.DeepEqual(roots, want) {
		t.Fatalf("retained origins disagree with vector input order: %+v %v", roots, err)
	}
	var calls []Step
	if err := PrepareRetainedCorpora(context.Background(), &o, corpusRecorder{&calls}, nil); err != nil {
		t.Fatal(err)
	}
	for index, root := range roots {
		if o.ExternalOrigins[index].Root != root {
			t.Fatalf("prepared roots changed order: %+v", o.ExternalOrigins)
		}
	}
}

func TestDocumentInputDigestBindsBytesAdditionsDeletionAndRootOrder(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	file := filepath.Join(a, "reviewed.md")
	if err := os.WriteFile(file, []byte("# Actual supplied review\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "other.md"), []byte("# Other input\n"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := func(roots ...string) string {
		t.Helper()
		hash, err := ConfiguredInputDigest(Options{DocumentCorpora: roots})
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	initial := digest(a, b)
	if initial == digest(b, a) {
		t.Fatal("different origin order collapsed")
	}
	if err := os.WriteFile(file, []byte("# Changed supplied review\n"), 0600); err != nil {
		t.Fatal(err)
	}
	changed := digest(a, b)
	if changed == initial {
		t.Fatal("changed review bytes did not change input identity")
	}
	extra := filepath.Join(a, "extra.md")
	if err := os.WriteFile(extra, []byte("# Added\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if digest(a, b) == changed {
		t.Fatal("added document did not change input identity")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	if digest(a, b) != changed {
		t.Fatal("same exact input did not restore its identity")
	}
}
