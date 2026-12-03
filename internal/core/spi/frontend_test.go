package spi

import (
	"context"
	"iter"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/model"
)

type stubScope struct{}

func (stubScope) BuildSystem() string     { return "stub" }
func (stubScope) Detect(root string) bool { return root != "" }
func (stubScope) Extract(context.Context, string, ScopeOptions) (BuildScope, error) {
	return BuildScope{BuildSystem: "stub"}, nil
}

type stubFrontend struct{}

func (stubFrontend) Language() string     { return "Go" }
func (stubFrontend) Extensions() []string { return []string{".go", "GOX"} }
func (stubFrontend) ExtractFast(context.Context, ScopedFile, []byte) (FastUnit, error) {
	return FastUnit{}, nil
}
func (stubFrontend) EnrichSemantic(context.Context, BuildScope, []string) (SemanticUnit, error) {
	return SemanticUnit{}, nil
}
func (stubFrontend) Dependencies(context.Context, BuildScope) (map[string][]string, error) {
	return nil, nil
}

type stubVerifier struct{}

func (stubVerifier) Language() string { return "go" }
func (stubVerifier) ComputeTruth(context.Context, BuildScope) (iter.Seq[TruthFact], error) {
	return func(func(TruthFact) bool) {}, nil
}

type stubAnalyzer struct{}

func (stubAnalyzer) Language() string                          { return "go" }
func (stubAnalyzer) BuildCFG([]byte, int) (*CFG, error)        { return &CFG{}, nil }
func (stubAnalyzer) ReachingDefs(*CFG) (*DefUseResult, error)  { return &DefUseResult{}, nil }
func (stubAnalyzer) AnalyzeSafetyLiveness(context.Context, SymbolRef, []byte, []StmtFact) ([]DiagnosticFinding, error) {
	return nil, nil
}

type stubLinker struct{ name string }

func (l stubLinker) Name() string { return l.name }
func (l stubLinker) Link(context.Context, []SemanticUnit) ([]model.Edge, error) {
	return nil, nil
}

func TestRegistry_RegistrationAndLookup(t *testing.T) {
	reg := NewRegistry()
	reg.RegisterScopeExtractor(stubScope{})
	reg.RegisterFrontend(stubFrontend{})
	reg.RegisterVerifier(stubVerifier{})
	reg.RegisterAnalyzer(stubAnalyzer{})
	reg.RegisterLinker(stubLinker{name: "z-linker"})
	reg.RegisterLinker(stubLinker{name: "a-linker"})

	if ext, ok := reg.ScopeExtractor("STUB"); !ok || ext.BuildSystem() != "stub" {
		t.Fatalf("ScopeExtractor lookup failed: ok=%v", ok)
	}
	if ext, ok := reg.DetectScopeExtractor("/tmp/proj"); !ok || ext.BuildSystem() != "stub" {
		t.Fatalf("DetectScopeExtractor failed: ok=%v", ok)
	}
	if _, ok := reg.DetectScopeExtractor(""); ok {
		t.Fatalf("DetectScopeExtractor(\"\") should be false")
	}

	if fe, ok := reg.Frontend("go"); !ok || fe.Language() != "Go" {
		t.Fatalf("Frontend lookup failed: ok=%v", ok)
	}
	if fe, ok := reg.FrontendForPath("pkg/main.go"); !ok || fe.Language() != "Go" {
		t.Fatalf("FrontendForPath(.go) failed: ok=%v", ok)
	}
	if fe, ok := reg.FrontendForExt("gox"); !ok || fe.Language() != "Go" {
		t.Fatalf("FrontendForExt(gox) failed: ok=%v", ok)
	}
	if _, ok := reg.FrontendForPath("pkg/main.py"); ok {
		t.Fatalf("unexpected frontend match for .py")
	}

	if v, ok := reg.Verifier("GO"); !ok || v.Language() != "go" {
		t.Fatalf("Verifier lookup failed: ok=%v", ok)
	}
	if a, ok := reg.Analyzer("GO"); !ok || a.Language() != "go" {
		t.Fatalf("Analyzer lookup failed: ok=%v", ok)
	}

	linkers := reg.Linkers()
	if len(linkers) != 2 || linkers[0].Name() != "a-linker" || linkers[1].Name() != "z-linker" {
		t.Fatalf("Linkers() order/count wrong: %+v", linkers)
	}

	langs := reg.Languages()
	if len(langs) != 1 || langs[0] != "go" {
		t.Fatalf("Languages() = %v, want [go]", langs)
	}
}
