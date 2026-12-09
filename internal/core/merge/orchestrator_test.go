package merge_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	gofrontend "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func copyFixtureDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture %s -> %s: %v", src, dst, err)
	}
}

func newTestRegistry() *spi.Registry {
	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(goscope.NewExtractor())
	reg.RegisterFrontend(gofrontend.NewFrontend())
	reg.RegisterVerifier(gofrontend.NewVerifier())
	return reg
}

func openTestStore(t *testing.T, dbPath string) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("migrate sqlite %s: %v", dbPath, err)
	}
	return st
}

func TestOrchestrator_ColdAndIncrementalLifecycle(t *testing.T) {
	ctx := context.Background()
	srcRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	workRoot := filepath.Join(t.TempDir(), "repo")
	copyFixtureDir(t, srcRoot, workRoot)

	dbPath := filepath.Join(t.TempDir(), "graph.db")
	store := openTestStore(t, dbPath)
	reg := newTestRegistry()
	ext := goscope.NewExtractor()

	var asyncCalled atomic.Int32
	orch := merge.NewOrchestrator(store, reg, merge.WithAsyncHeavyPass(func(_ context.Context, viewGen int64, _ spi.BuildScope) {
		if viewGen > 0 {
			asyncCalled.Add(1)
		}
	}))

	scopeOpts := spi.ScopeOptions{Env: map[string]string{"CGO_ENABLED": "1"}}
	scope1, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract initial scope: %v", err)
	}

	// 1. Cold Build.
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	t.Logf("BuildCold: gen=%d duration=%v symbols=%d edges=%d facts=%d findings=%d",
		coldRep.ViewGen, coldRep.Duration, coldRep.SymbolsWritten, coldRep.EdgesWritten, coldRep.StmtFactsWritten, coldRep.FindingsWritten)
	if coldRep.Route != "cold" || coldRep.ViewGen != 1 {
		t.Fatalf("unexpected BuildCold report: %+v", coldRep)
	}
	if active, err := store.ActiveViewGen(); err != nil || active != 1 {
		t.Fatalf("ActiveViewGen = %d (err=%v), want 1", active, err)
	}

	// Under contended shared CI runners executing `go test ./...` across 129
	// packages concurrently, `packages.Load` wall-clock latency scales with
	// runner load (e.g. BuildCold 4.7s vs 0.5s locally). Keep the strict 2.0s
	// gate for local uncontended runs and scale the ceiling on CI relative to
	// the runner's own cold build time.
	incGate := 2 * time.Second
	if os.Getenv("CI") != "" {
		incGate = max(10*time.Second, 3*coldRep.Duration)
	}

	// 2. Clean incremental (0 changes).
	cleanRep, err := orch.BuildIncremental(ctx, scope1, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(clean): %v", err)
	}
	t.Logf("BuildIncremental(clean): gen=%d route=%s duration=%v", cleanRep.ViewGen, cleanRep.Route, cleanRep.Duration)
	if cleanRep.Route != "clean" || cleanRep.ViewGen != coldRep.ViewGen {
		t.Fatalf("expected clean reuse of gen %d, got %+v", coldRep.ViewGen, cleanRep)
	}

	// 3. 1-file body edit (pkg/concur/ledger.go).
	ledgerPath := filepath.Join(workRoot, "pkg", "concur", "ledger.go")
	ledgerSrc, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger.go: %v", err)
	}
	edited := strings.Replace(string(ledgerSrc), "l.balance += amt", "l.balance += amt + 1", 1)
	if edited == string(ledgerSrc) {
		t.Fatalf("failed to mutate ledger.go")
	}
	if err := os.WriteFile(ledgerPath, []byte(edited), 0o644); err != nil {
		t.Fatalf("write ledger.go: %v", err)
	}

	scope2, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract after edit: %v", err)
	}
	incEditRep, err := orch.BuildIncremental(ctx, scope2, cleanRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(edit): %v", err)
	}
	t.Logf("BuildIncremental(1-file edit): gen=%d route=%s dirty=%d duration=%v phases=%v",
		incEditRep.ViewGen, incEditRep.Route, len(incEditRep.DirtyClosure), incEditRep.Duration, incEditRep.PhaseTimings)
	if incEditRep.Route != "incremental" {
		t.Fatalf("expected route=incremental, got %q", incEditRep.Route)
	}
	if !raceDetectorEnabled && incEditRep.Duration > incGate {
		t.Fatalf("1-file incremental edit took %v > %v gate", incEditRep.Duration, incGate)
	}

	// 4. 1-file rename (pkg/disambig/metrics/registry.go -> metrics_registry.go).
	oldReg := filepath.Join(workRoot, "pkg", "disambig", "metrics", "registry.go")
	newReg := filepath.Join(workRoot, "pkg", "disambig", "metrics", "metrics_registry.go")
	if err := os.Rename(oldReg, newReg); err != nil {
		t.Fatalf("rename registry.go: %v", err)
	}
	scope3, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract after rename: %v", err)
	}
	incRenameRep, err := orch.BuildIncremental(ctx, scope3, incEditRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(rename): %v", err)
	}
	t.Logf("BuildIncremental(1-file rename): gen=%d route=%s dirty=%d duration=%v",
		incRenameRep.ViewGen, incRenameRep.Route, len(incRenameRep.DirtyClosure), incRenameRep.Duration)
	if incRenameRep.Route != "incremental" {
		t.Fatalf("expected route=incremental on rename, got %q", incRenameRep.Route)
	}
	if !raceDetectorEnabled && incRenameRep.Duration > incGate {
		t.Fatalf("1-file rename incremental took %v > %v gate", incRenameRep.Duration, incGate)
	}

	// 5. 1-file deletion (pkg/disambig/metrics/init_registry.go).
	delPath := filepath.Join(workRoot, "pkg", "disambig", "metrics", "init_registry.go")
	if err := os.Remove(delPath); err != nil {
		t.Fatalf("remove init_registry.go: %v", err)
	}
	scope4, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract after delete: %v", err)
	}
	incDelRep, err := orch.BuildIncremental(ctx, scope4, incRenameRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(delete): %v", err)
	}
	t.Logf("BuildIncremental(1-file delete): gen=%d route=%s dirty=%d duration=%v",
		incDelRep.ViewGen, incDelRep.Route, len(incDelRep.DirtyClosure), incDelRep.Duration)
	if incDelRep.Route != "incremental" {
		t.Fatalf("expected route=incremental on delete, got %q", incDelRep.Route)
	}
	if !raceDetectorEnabled && incDelRep.Duration > incGate {
		t.Fatalf("1-file delete incremental took %v > %v gate", incDelRep.Duration, incGate)
	}

	orch.WaitAsync()
	if asyncCalled.Load() != 3 {
		t.Fatalf("AsyncHeavyPass called %d times, want 3", asyncCalled.Load())
	}

	// Verify active generation stats intact.
	activeGen, err := store.ActiveViewGen()
	if err != nil || activeGen != incDelRep.ViewGen {
		t.Fatalf("ActiveViewGen = %d (err=%v), want %d", activeGen, err, incDelRep.ViewGen)
	}
}

type failingFrontend struct {
	spi.LanguageFrontend
}

func (f failingFrontend) EnrichSemantic(context.Context, spi.BuildScope, []string) (spi.SemanticUnit, error) {
	return spi.SemanticUnit{}, errors.New("simulated semantic failure")
}

func TestOrchestrator_QuarantinePreservesActiveGenAndChurnFallback(t *testing.T) {
	ctx := context.Background()
	srcRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	workRoot := filepath.Join(t.TempDir(), "repo")
	copyFixtureDir(t, srcRoot, workRoot)

	store := openTestStore(t, filepath.Join(t.TempDir(), "quarantine.db"))
	reg := newTestRegistry()
	ext := goscope.NewExtractor()
	orch := merge.NewOrchestrator(store, reg, merge.WithChurnThreshold(0.10))

	scopeOpts := spi.ScopeOptions{Env: map[string]string{"CGO_ENABLED": "1"}}
	scope1, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	origStats, err := store.Stats(coldRep.ViewGen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}

	// Mutate 1 file and force failure during shadow build -> active gen must remain intact.
	busPath := filepath.Join(workRoot, "pkg", "concur", "bus.go")
	busSrc, err := os.ReadFile(busPath)
	if err != nil {
		t.Fatalf("read bus.go: %v", err)
	}
	if err := os.WriteFile(busPath, append(busSrc, []byte("\n// touch\n")...), 0o644); err != nil {
		t.Fatalf("write bus.go: %v", err)
	}
	scope2, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract 2: %v", err)
	}

	badReg := spi.NewRegistry()
	badReg.RegisterScopeExtractor(goscope.NewExtractor())
	badReg.RegisterFrontend(failingFrontend{LanguageFrontend: gofrontend.NewFrontend()})
	badOrch := merge.NewOrchestrator(store, badReg)

	if _, err := badOrch.BuildIncremental(ctx, scope2, coldRep.ViewGen); err == nil {
		t.Fatalf("expected error from failing frontend during BuildIncremental")
	}

	activeAfterFail, err := store.ActiveViewGen()
	if err != nil || activeAfterFail != coldRep.ViewGen {
		t.Fatalf("Quarantine failed: ActiveViewGen=%d (err=%v), want %d", activeAfterFail, err, coldRep.ViewGen)
	}
	afterStats, err := store.Stats(coldRep.ViewGen)
	if err != nil {
		t.Fatalf("Stats after failure: %v", err)
	}
	if afterStats.Symbols != origStats.Symbols || afterStats.Edges != origStats.Edges {
		t.Fatalf("Quarantine corrupted active generation: before=%+v after=%+v", origStats, afterStats)
	}

	// Test churn fallback (>10% churn threshold configured above).
	for i, sf := range scope2.Files {
		if i >= 6 {
			break
		}
		raw, err := os.ReadFile(sf.AbsPath)
		if err != nil {
			t.Fatalf("read %s: %v", sf.AbsPath, err)
		}
		if err := os.WriteFile(sf.AbsPath, append(raw, []byte("\n// bulk edit\n")...), 0o644); err != nil {
			t.Fatalf("write %s: %v", sf.AbsPath, err)
		}
	}
	scope3, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract 3: %v", err)
	}
	fbRep, err := orch.BuildIncremental(ctx, scope3, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(churn fallback): %v", err)
	}
	if fbRep.Route != "cold_fallback" {
		t.Fatalf("expected route=cold_fallback for >10%% churn, got %q", fbRep.Route)
	}
}

func TestOrchestrator_GeneratedLayerCrossFlagAndSelfRecursiveEdge(t *testing.T) {
	ctx := context.Background()
	workRoot := filepath.Join(t.TempDir(), "repo")
	pkgDir := filepath.Join(workRoot, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workRoot, "go.mod"), []byte("module example.com/p2test\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod.go"), []byte(`package pkg

func ProdLeaf(x int) int {
	return x + 1
}

func Run() int {
	return GenHelper(3)
}

func Recurse(n int) int {
	if n <= 0 {
		return 0
	}
	return Recurse(n - 1)
}
`), 0o644); err != nil {
		t.Fatalf("write prod.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "gen_codec.go"), []byte(`// Code generated by test; DO NOT EDIT.
package pkg

func GenHelper(x int) int {
	return ProdLeaf(x)
}
`), 0o644); err != nil {
		t.Fatalf("write gen_codec.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod_test.go"), []byte(`package pkg

import "testing"

func TestRun(t *testing.T) {
	_ = Run()
}
`), 0o644); err != nil {
		t.Fatalf("write prod_test.go: %v", err)
	}

	store := openTestStore(t, filepath.Join(t.TempDir(), "p2.db"))
	reg := newTestRegistry()
	ext := goscope.NewExtractor()
	orch := merge.NewOrchestrator(store, reg)

	scope, err := ext.Extract(ctx, workRoot, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	vg := rep.ViewGen

	findOne := func(name string) model.Symbol {
		t.Helper()
		syms, err := store.FindSymbolsBySimpleName(vg, name, "", false, 10)
		if err != nil || len(syms) == 0 {
			t.Fatalf("FindSymbolsBySimpleName(%q) failed: len=%d err=%v", name, len(syms), err)
		}
		return syms[0]
	}

	runSym := findOne("Run")
	genSym := findOne("GenHelper")
	leafSym := findOne("ProdLeaf")
	recurseSym := findOne("Recurse")
	testSym := findOne("TestRun")

	if runSym.Layer != model.LayerProduction {
		t.Fatalf("Run.Layer = %q, want production", runSym.Layer)
	}
	if genSym.Layer != model.LayerGenerated {
		t.Fatalf("GenHelper.Layer = %q, want generated", genSym.Layer)
	}
	if testSym.Layer != model.LayerTest {
		t.Fatalf("TestRun.Layer = %q, want test", testSym.Layer)
	}

	// Verify production <-> generated edge has IsCrossLayer=false.
	genIncoming, err := store.GetEdgesByDst(vg, genSym.SymPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(GenHelper): %v", err)
	}
	foundRunToGen := false
	for _, e := range genIncoming {
		if e.SrcPK == runSym.SymPK && !e.IsCrossLayer {
			foundRunToGen = true
		}
	}
	if !foundRunToGen {
		t.Fatalf("expected non-cross-layer Run -> GenHelper edge, got %+v", genIncoming)
	}

	leafIncoming, err := store.GetEdgesByDst(vg, leafSym.SymPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(ProdLeaf): %v", err)
	}
	foundGenToLeaf := false
	for _, e := range leafIncoming {
		if e.SrcPK == genSym.SymPK && !e.IsCrossLayer {
			foundGenToLeaf = true
		}
	}
	if !foundGenToLeaf {
		t.Fatalf("expected non-cross-layer GenHelper -> ProdLeaf edge, got %+v", leafIncoming)
	}

	// Verify test -> production edge remains cross-layer.
	runProdIn, err := store.GetEdgesByDst(vg, runSym.SymPK, []model.EdgeKindID{model.EdgeCalls, model.EdgeTests}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(Run, non-cross): %v", err)
	}
	for _, e := range runProdIn {
		if e.SrcPK == testSym.SymPK {
			t.Fatalf("expected TestRun -> Run to be marked cross-layer, got %+v", e)
		}
	}

	// Verify reach_index includes LayerGenerated parity.
	reachGen, okReach, err := store.GetReach(vg, genSym.SymPK)
	if err != nil || !okReach {
		t.Fatalf("GetReach(GenHelper) ok=%v err=%v", okReach, err)
	}
	foundInReach := false
	for _, pk := range reachGen.D1PKs {
		if pk == runSym.SymPK {
			foundInReach = true
		}
	}
	if !foundInReach {
		t.Fatalf("expected Run in GenHelper reach_index D1PKs, got %v", reachGen.D1PKs)
	}

	// Verify self-recursive call edge on Recurse is preserved (Line > 0 && Line != StartLine),
	// while reach_index remains cycle-free.
	recIn, err := store.GetEdgesByDst(vg, recurseSym.SymPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(Recurse): %v", err)
	}
	foundSelf := false
	for _, e := range recIn {
		if e.SrcPK == recurseSym.SymPK && e.DstPK == recurseSym.SymPK && e.Line > 0 && e.Line != recurseSym.StartLine {
			foundSelf = true
		}
	}
	if !foundSelf {
		t.Fatalf("expected preserved self-recursive edge on Recurse (StartLine=%d), got %+v", recurseSym.StartLine, recIn)
	}
	reachRec, okRecReach, err := store.GetReach(vg, recurseSym.SymPK)
	if err != nil || !okRecReach {
		t.Fatalf("GetReach(Recurse) ok=%v err=%v", okRecReach, err)
	}
	for _, pk := range reachRec.D1PKs {
		if pk == recurseSym.SymPK {
			t.Fatalf("expected cycle-free reach_index without self-loop PK=%d in D1PKs", recurseSym.SymPK)
		}
	}
}
