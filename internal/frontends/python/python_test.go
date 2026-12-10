package python_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	pyscope "github.com/0xmhha/knowledge-system/internal/scope/python"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func TestComputeC3MRO_DiamondAndClassicOrder(t *testing.T) {
	// Classic diamond: D(B, C), B(A), C(A) -> [D, B, C, A]
	bases := map[string][]string{
		"A": nil,
		"B": {"A"},
		"C": {"A"},
		"D": {"B", "C"},
	}
	mro := pyfe.ComputeC3MRO(bases)
	want := []string{"D", "B", "C", "A"}
	if !reflect.DeepEqual(mro["D"], want) {
		t.Fatalf("MRO[D] = %v, want %v", mro["D"], want)
	}

	// Non-trivial Python C3 example: Z(K1, K2, K3), K1(A, B), K2(B, C), K3(C, A)...
	// Use standard solvable example: F(D, E), D(A, B), E(B, C) -> [F, D, A, E, B, C]
	bases2 := map[string][]string{
		"A": nil,
		"B": nil,
		"C": nil,
		"D": {"A", "B"},
		"E": {"B", "C"},
		"F": {"D", "E"},
	}
	mro2 := pyfe.ComputeC3MRO(bases2)
	want2 := []string{"F", "D", "A", "E", "B", "C"}
	if !reflect.DeepEqual(mro2["F"], want2) {
		t.Fatalf("MRO[F] = %v, want %v", mro2["F"], want2)
	}
}

func createPythonFixtureRepo(t *testing.T, root string) {
	t.Helper()
	writePyFile(t, filepath.Join(root, "pyproject.toml"), `[project]
name = "py-golden"
dependencies = ["requests>=2.31"]
`)
	writePyFile(t, filepath.Join(root, "app/__init__.py"), "")

	writePyFile(t, filepath.Join(root, "app/decorators.py"), `from functools import wraps

def audit(fn):
    @wraps(fn)
    def wrapper(*args, **kwargs):
        return fn(*args, **kwargs)
    return wrapper
`)

	writePyFile(t, filepath.Join(root, "app/hierarchy.py"), `class BaseHandler:
    def process(self, payload: str) -> str:
        return payload

class LeftMixin(BaseHandler):
    pass

class RightMixin(BaseHandler):
    def process(self, payload: str) -> str:
        return "right:" + payload

class FinalHandler(LeftMixin, RightMixin):
    """Multi-line docstring
    should not break indentation spans.
    """
    def run(self, item: str) -> str:
        return super().process(item)
`)

	writePyFile(t, filepath.Join(root, "app/service.py"), `import asyncio
import time
import pickle
import yaml
import requests
from app.decorators import audit
from app.hierarchy import FinalHandler

@audit
def dispatch(item: str) -> str:
    h = FinalHandler()
    return h.run(item)

async def bad_async_worker(url: str):
    time.sleep(0.5)
    resp = requests.get(url)
    return resp.status_code

async def clean_async_worker(url: str):
    await asyncio.sleep(0.1)
    resp = await asyncio.to_thread(requests.get, url)
    return resp

def unsafe_handlers(cursor, user_id: str, raw_blob: bytes, yaml_payload: str):
    cursor.execute(f"SELECT * FROM users WHERE id = '{user_id}'")
    obj = pickle.loads(raw_blob)
    cfg = yaml.load(yaml_payload)
    return obj, cfg

def safe_handlers(cursor, user_id: str, yaml_payload: str):
    cursor.execute("SELECT * FROM users WHERE id = ?", (user_id,))
    cfg1 = yaml.safe_load(yaml_payload)
    cfg2 = yaml.load(yaml_payload, Loader=yaml.SafeLoader)
    return cfg1, cfg2
`)
}

func TestPythonFrontend_MRODecoratorsRulesAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	createPythonFixtureRepo(t, root)

	ext := pyscope.NewExtractor()
	fe := pyfe.NewFrontend()
	defer func() { _ = fe.Close() }()
	ver := pyfe.NewVerifier()
	defer func() { _ = ver.Close() }()

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	incStore, err := sqlite.Open(filepath.Join(t.TempDir(), "py_inc.db"))
	if err != nil {
		t.Fatalf("open inc store: %v", err)
	}
	defer func() { _ = incStore.Close() }()
	if err := incStore.Migrate(); err != nil {
		t.Fatalf("migrate inc store: %v", err)
	}

	orch := merge.NewOrchestrator(incStore, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if coldRep.SymbolsWritten == 0 || coldRep.EdgesWritten == 0 {
		t.Fatalf("unexpected empty Python cold build: %+v", coldRep)
	}

	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(semUnit.Symbols))
	for _, s := range semUnit.Symbols {
		symByID[s.SymbolID] = s
	}

	// Verify full body spans.
	if s, ok := symByID["py:app.hierarchy:FinalHandler"]; !ok || s.StartLine != 12 || s.EndLine < 17 {
		t.Fatalf("FinalHandler span = %+v (ok=%v), want 12..17+", s, ok)
	}
	if s, ok := symByID["py:app.service:bad_async_worker"]; !ok || s.StartLine != 14 || s.EndLine < 17 {
		t.Fatalf("bad_async_worker span = %+v (ok=%v), want 14..17", s, ok)
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string, dispatch string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if dispatch == "" || e.DispatchKind == dispatch {
					return true
				}
			}
		}
		return false
	}

	// Verify C3 MRO resolution: FinalHandler.run -> super().process() MUST resolve to RightMixin.process (NOT BaseHandler.process!)
	if !hasEdge("py:app.hierarchy:FinalHandler.run", model.EdgeCalls, "py:app.hierarchy:RightMixin.process", "c3_mro") {
		t.Fatalf("missing C3 MRO super().process() -> RightMixin.process edge; edges=%+v", semUnit.Edges)
	}

	// Verify decorator binding: dispatch -> @audit (EdgeHasDecorator & EdgeCalls)
	if !hasEdge("py:app.service:dispatch", model.EdgeHasDecorator, "py:app.decorators:audit", "") {
		t.Fatalf("missing EdgeHasDecorator dispatch -> audit")
	}
	if !hasEdge("py:app.service:dispatch", model.EdgeCalls, "py:app.decorators:audit", "") {
		t.Fatalf("missing EdgeCalls dispatch -> audit")
	}
	// Verify instance method call dispatch -> FinalHandler.run via C3 MRO
	if !hasEdge("py:app.service:dispatch", model.EdgeCalls, "py:app.hierarchy:FinalHandler.run", "c3_mro") {
		t.Fatalf("missing C3 MRO instance call dispatch -> FinalHandler.run")
	}

	// Verify deterministic rules: findings ONLY on bad_async_worker & unsafe_handlers, 0 FP on clean_async_worker & safe_handlers!
	var asyncFindings, secFindings int
	for _, f := range semUnit.Findings {
		if f.SymbolQName == "app.service:clean_async_worker" || f.SymbolQName == "app.service:safe_handlers" {
			t.Fatalf("false positive finding on clean function %s: %+v", f.SymbolQName, f)
		}
		switch f.RuleID {
		case pyfe.RuleAsyncBlockingCallInEventLoop:
			asyncFindings++
		case pyfe.RuleTaintSQLiOrUnsafeDeser:
			secFindings++
		}
	}
	if asyncFindings != 2 {
		t.Fatalf("ASYNC_BLOCKING_CALL_IN_EVENT_LOOP count = %d, want 2 (time.sleep + requests.get); findings=%+v", asyncFindings, semUnit.Findings)
	}
	if secFindings != 3 {
		t.Fatalf("TAINT_SQLI_OR_UNSAFE_DESERIALIZATION count = %d, want 3 (sqli + pickle + yaml.load); findings=%+v", secFindings, semUnit.Findings)
	}

	// Verify Verifier passes with 0 discrepancies.
	verRep, err := verify.VerifyGeneration(ctx, incStore, coldRep.ViewGen, scope1, ver)
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	if len(verRep.MissingDecls) != 0 || len(verRep.MissingCalls) != 0 || verRep.Misresolved != 0 {
		t.Fatalf("unexpected verify discrepancies: %+v", verRep)
	}

	// Incremental edit to app/hierarchy.py -> invalidates app/service.py -> CompareCold.TotalDiff == 0!
	hierPath := filepath.Join(root, "app/hierarchy.py")
	origHier, err := os.ReadFile(hierPath)
	if err != nil {
		t.Fatalf("read hierarchy.py: %v", err)
	}
	writePyFile(t, hierPath, string(origHier)+"\n    def ping(self) -> str:\n        return 'pong'\n")

	scope2, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract after edit: %v", err)
	}
	incRep, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if incRep.Route != "incremental" {
		t.Fatalf("expected Route=incremental, got %q", incRep.Route)
	}

	freshStore, err := sqlite.Open(filepath.Join(t.TempDir(), "py_fresh.db"))
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	if err := freshStore.Migrate(); err != nil {
		t.Fatalf("migrate fresh store: %v", err)
	}
	freshOrch := merge.NewOrchestrator(freshStore, reg)
	freshRep, err := freshOrch.BuildCold(ctx, scope2)
	if err != nil {
		t.Fatalf("fresh BuildCold: %v", err)
	}

	diff, err := verify.CompareCold(incStore, incRep.ViewGen, freshStore, freshRep.ViewGen)
	if err != nil {
		t.Fatalf("CompareCold: %v", err)
	}
	t.Logf("Python CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("CompareCold diff != 0: %+v", diff)
	}

	// OnDemandAnalyzer check.
	snippet := []byte(`async def fetch_data(payload: bytes):
    time.sleep(1)
    return pickle.loads(payload)
`)
	c, err := fe.BuildCFG(snippet, 20)
	if err != nil {
		t.Fatalf("BuildCFG: %v", err)
	}
	du, err := fe.ReachingDefs(c)
	if err != nil || du == nil {
		t.Fatalf("ReachingDefs: %v", err)
	}
	findings, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "app/snippet.py", StartLine: 20}, snippet, nil)
	if err != nil {
		t.Fatalf("AnalyzeSafetyLiveness: %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("expected 2 OnDemandAnalyzer findings, got %d: %+v", len(findings), findings)
	}
}

func writePyFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
