package spi

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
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

func (stubAnalyzer) Language() string                         { return "go" }
func (stubAnalyzer) BuildCFG([]byte, int) (*CFG, error)       { return &CFG{}, nil }
func (stubAnalyzer) ReachingDefs(*CFG) (*DefUseResult, error) { return &DefUseResult{}, nil }
func (stubAnalyzer) AnalyzeSafetyLiveness(context.Context, SymbolRef, []byte, []StmtFact) ([]DiagnosticFinding, error) {
	return nil, nil
}

type stubLinker struct{ name string }

func (l stubLinker) Name() string { return l.name }
func (l stubLinker) Link(context.Context, []SemanticUnit) ([]model.Edge, error) {
	return nil, nil
}

type closableSharedProvider struct {
	name       string
	closeCount atomic.Int32
	closeErr   error
}

func (p *closableSharedProvider) BuildSystem() string     { return p.name }
func (p *closableSharedProvider) Detect(root string) bool { return root != "" }
func (p *closableSharedProvider) Extract(context.Context, string, ScopeOptions) (BuildScope, error) {
	return BuildScope{}, nil
}
func (p *closableSharedProvider) Language() string     { return p.name }
func (p *closableSharedProvider) Extensions() []string { return []string{".shared"} }
func (p *closableSharedProvider) ExtractFast(context.Context, ScopedFile, []byte) (FastUnit, error) {
	return FastUnit{}, nil
}
func (p *closableSharedProvider) EnrichSemantic(context.Context, BuildScope, []string) (SemanticUnit, error) {
	return SemanticUnit{}, nil
}
func (p *closableSharedProvider) Dependencies(context.Context, BuildScope) (map[string][]string, error) {
	return nil, nil
}
func (p *closableSharedProvider) BuildCFG([]byte, int) (*CFG, error) { return &CFG{}, nil }
func (p *closableSharedProvider) ReachingDefs(*CFG) (*DefUseResult, error) {
	return &DefUseResult{}, nil
}
func (p *closableSharedProvider) AnalyzeSafetyLiveness(context.Context, SymbolRef, []byte, []StmtFact) ([]DiagnosticFinding, error) {
	return nil, nil
}
func (p *closableSharedProvider) ComputeTruth(context.Context, BuildScope) (iter.Seq[TruthFact], error) {
	return func(func(TruthFact) bool) {}, nil
}
func (p *closableSharedProvider) Name() string {
	if p == nil {
		return "typed-nil"
	}
	return p.name
}
func (p *closableSharedProvider) Link(context.Context, []SemanticUnit) ([]model.Edge, error) {
	return nil, nil
}
func (p *closableSharedProvider) Close() error {
	p.closeCount.Add(1)
	return p.closeErr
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

func TestRegistry_Close_DeduplicatesAndJoinsErrors(t *testing.T) {
	var nilReg *Registry
	if err := nilReg.Close(); err != nil {
		t.Fatalf("nil Registry.Close() returned error: %v", err)
	}

	errA := errors.New("close-a")
	errB := errors.New("close-b")

	shared := &closableSharedProvider{name: "shared", closeErr: errA}
	other := &closableSharedProvider{name: "other", closeErr: errB}
	clean := &closableSharedProvider{name: "clean"}

	reg := NewRegistry()
	// Register shared under every role to verify pointer-identity deduplication.
	reg.RegisterScopeExtractor(shared)
	reg.RegisterFrontend(shared)
	reg.RegisterAnalyzer(shared)
	reg.RegisterVerifier(shared)
	reg.RegisterLinker(shared)

	reg.RegisterFrontend(other)
	reg.RegisterAnalyzer(clean)
	// Also register non-closer and typed-nil pointer to verify safety.
	reg.RegisterScopeExtractor(stubScope{})
	var typedNil *closableSharedProvider
	reg.RegisterLinker(typedNil)

	err := reg.Close()
	if !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("Registry.Close() error = %v, want both %v and %v", err, errA, errB)
	}
	if got := shared.closeCount.Load(); got != 1 {
		t.Fatalf("shared provider Close() called %d times, want 1", got)
	}
	if got := other.closeCount.Load(); got != 1 {
		t.Fatalf("other provider Close() called %d times, want 1", got)
	}
	if got := clean.closeCount.Load(); got != 1 {
		t.Fatalf("clean provider Close() called %d times, want 1", got)
	}
}

type standaloneCloser struct {
	closeCount atomic.Int32
	closeErr   error
}

func (c *standaloneCloser) Close() error {
	c.closeCount.Add(1)
	return c.closeErr
}

func TestRegistry_RegisterCloser_DeduplicatesAndCloses(t *testing.T) {
	var nilReg *Registry
	nilReg.RegisterCloser(&standaloneCloser{})

	errPool := errors.New("pool-close-err")
	pool := &standaloneCloser{closeErr: errPool}
	shared := &closableSharedProvider{name: "shared-with-closer"}

	reg := NewRegistry()
	reg.RegisterFrontend(shared)
	// Registering the same shared provider via RegisterCloser and registering
	// the pool twice must deduplicate by pointer identity.
	reg.RegisterCloser(shared)
	reg.RegisterCloser(pool)
	reg.RegisterCloser(pool)
	// Nil and typed-nil closers must be ignored safely.
	reg.RegisterCloser(nil)
	var typedNil *standaloneCloser
	reg.RegisterCloser(typedNil)

	err := reg.Close()
	if !errors.Is(err, errPool) {
		t.Fatalf("Registry.Close() error = %v, want %v", err, errPool)
	}
	if got := pool.closeCount.Load(); got != 1 {
		t.Fatalf("pool Close() called %d times, want 1", got)
	}
	if got := shared.closeCount.Load(); got != 1 {
		t.Fatalf("shared provider Close() called %d times, want 1", got)
	}
}
