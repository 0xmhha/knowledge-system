package typescript_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	tsscope "github.com/0xmhha/knowledge-system/internal/scope/typescript"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func createTSFixtureRepo(t *testing.T, root string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "tsconfig.json"), `{
  "compilerOptions": {
    "baseUrl": ".",
    "paths": {
      "@api/*": ["src/api/*"]
    }
  }
}`)
	writeFile(t, filepath.Join(root, "package.json"), `{"name":"ts-golden","main":"src/app.ts"}`)

	writeFile(t, filepath.Join(root, "src/api/user.ts"), `export interface User {
  id: string;
  name: string;
}

export async function fetchUser(id: string): Promise<User> {
  return {
    id,
    name: "alice",
  };
}
`)

	writeFile(t, filepath.Join(root, "src/api/client.ts"), `export class HttpClient {
  endpoint: string = "";

  async postAudit(event: string): Promise<void> {
    this.endpoint = event;
  }
}
`)

	// Barrel file re-exporting from ./user and ./client
	writeFile(t, filepath.Join(root, "src/api/index.ts"), `export { fetchUser } from "./user";
export * from "./client";
`)

	// Clean app caller importing via @api/index alias -> barrel -> user.ts + client.ts
	writeFile(t, filepath.Join(root, "src/app.ts"), `import { fetchUser, HttpClient } from "@api/index";

export const loadProfile = async (id: string) => {
  const user = await fetchUser(id);
  const client = new HttpClient();
  await client.postAudit(user.id);
  return user;
};
`)

	// Hazardous file triggering UNAWAITED_PROMISE_RACE and TAINT_PROTOTYPE_POLLUTION_XSS
	writeFile(t, filepath.Join(root, "src/hazards.ts"), `import { fetchUser } from "@api/index";

export async function raceHandler(id: string) {
  fetchUser(id); // BUG: UNAWAITED_PROMISE_RACE
  return "queued";
}

export function renderComment(req: { body: string }, el: HTMLElement) {
  const rawHtml = req.body;
  el.innerHTML = rawHtml; // BUG: TAINT_PROTOTYPE_POLLUTION_XSS (DOM XSS)
}

export function unsafeMerge(target: Record<string, any>, source: Record<string, any>) {
  for (const key in source) {
    target[key] = source[key]; // BUG: TAINT_PROTOTYPE_POLLUTION_XSS (Prototype Pollution)
  }
  return target;
}
`)

	// Clean sanitized & guarded functions (must produce 0 FP!)
	writeFile(t, filepath.Join(root, "src/clean_security.ts"), `import { fetchUser } from "@api/index";

export async function safeHandler(id: string) {
  const u = await fetchUser(id);
  return u;
}

export function safeRender(req: { body: string }, el: HTMLElement, DOMPurify: any) {
  const safeHtml = DOMPurify.sanitize(req.body);
  el.innerHTML = safeHtml;
}

export function safeMerge(target: Record<string, any>, source: Record<string, any>) {
  for (const key of Object.keys(source)) {
    if (key === "__proto__" || key === "constructor" || key === "prototype") {
      continue;
    }
    target[key] = source[key];
  }
  return target;
}
`)

	// Minified vendor file that MUST be excluded
	writeFile(t, filepath.Join(root, "src/vendor.min.js"), `function a(){return 1;}`)
}

func TestTypeScriptFrontend_SpansAliasesBarrelsRulesAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	createTSFixtureRepo(t, root)

	ext := tsscope.NewExtractor()
	fe := tsfe.NewFrontend()
	defer fe.Close()
	ver := tsfe.NewVerifier()

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	for _, f := range scope1.Files {
		if f.Path == "src/vendor.min.js" {
			t.Fatal("vendor.min.js must be excluded from scope")
		}
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	// 1. Cold build via Orchestrator.
	incDBPath := filepath.Join(t.TempDir(), "inc.db")
	incStore, err := sqlite.Open(incDBPath)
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
		t.Fatalf("unexpected empty cold build: %+v", coldRep)
	}

	// Verify full body spans (fixing legacy TS name-only span bug).
	symRows, err := incStore.DB().Query(
		`SELECT symbol_id, start_line, end_line FROM symbols WHERE view_gen = ?`,
		coldRep.ViewGen,
	)
	if err != nil {
		t.Fatalf("query symbols: %v", err)
	}
	spans := make(map[string][2]int)
	for symRows.Next() {
		var id string
		var sl, el int
		if err := symRows.Scan(&id, &sl, &el); err != nil {
			t.Fatalf("scan symbol: %v", err)
		}
		spans[id] = [2]int{sl, el}
	}
	_ = symRows.Close()

	if sp, ok := spans["ts:src/api/user.ts:fetchUser"]; !ok || sp[0] != 6 || sp[1] < 10 {
		t.Fatalf("fetchUser span = %v (ok=%v), want full body 6..11", sp, ok)
	}
	if sp, ok := spans["ts:src/app.ts:loadProfile"]; !ok || sp[0] != 3 || sp[1] < 7 {
		t.Fatalf("arrow function loadProfile span = %v (ok=%v), want full body 3..8", sp, ok)
	}
	if sp, ok := spans["ts:src/api/client.ts:HttpClient"]; !ok || sp[0] != 1 || sp[1] < 7 {
		t.Fatalf("class HttpClient span = %v (ok=%v), want full body 1..7", sp, ok)
	}

	// Verify barrel re-exports & @api/* alias cross-file call edges.
	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	hasEdge := func(src string, kind model.EdgeKindID, dst string, dispatchPrefix string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if dispatchPrefix == "" || len(e.DispatchKind) >= len(dispatchPrefix) && e.DispatchKind[:len(dispatchPrefix)] == dispatchPrefix {
					return true
				}
			}
		}
		return false
	}

	if !hasEdge("ts:src/api/index.ts:<module>", model.EdgeExports, "ts:src/api/user.ts:fetchUser", "re_exports") {
		t.Fatalf("missing barrel re-export edge from index.ts to fetchUser")
	}
	if !hasEdge("ts:src/app.ts:loadProfile", model.EdgeCalls, "ts:src/api/user.ts:fetchUser", "") {
		t.Fatalf("missing @api/* + barrel resolved call edge loadProfile -> fetchUser")
	}
	if !hasEdge("ts:src/app.ts:loadProfile", model.EdgeCalls, "ts:src/api/client.ts:HttpClient.postAudit", "") {
		t.Fatalf("missing class instance method call loadProfile -> HttpClient.postAudit")
	}

	// Verify deterministic rules: findings on hazards.ts, ZERO findings on clean_security.ts / app.ts!
	var raceFindings, taintFindings int
	for _, f := range semUnit.Findings {
		if f.FilePath == "src/clean_security.ts" || f.FilePath == "src/app.ts" {
			t.Fatalf("false positive finding on clean file %s: %+v", f.FilePath, f)
		}
		switch f.RuleID {
		case tsfe.RuleUnawaitedPromiseRace:
			raceFindings++
		case tsfe.RuleTaintPrototypePollutionXSS:
			taintFindings++
		}
	}
	if raceFindings != 1 {
		t.Fatalf("UNAWAITED_PROMISE_RACE findings = %d, want 1; all=%+v", raceFindings, semUnit.Findings)
	}
	if taintFindings != 2 {
		t.Fatalf("TAINT_PROTOTYPE_POLLUTION_XSS findings = %d, want 2 (XSS + ProtoPollution); all=%+v", taintFindings, semUnit.Findings)
	}

	// Verify Verifier passes with 0 missing/misresolved on cold build.
	verRep, err := verify.VerifyGeneration(ctx, incStore, coldRep.ViewGen, scope1, ver)
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	if len(verRep.MissingDecls) != 0 || len(verRep.MissingCalls) != 0 || verRep.Misresolved != 0 {
		t.Fatalf("unexpected verify discrepancies: %+v", verRep)
	}

	// 2. Incremental edit to src/api/user.ts -> must invalidate barrel index.ts + app.ts + hazards.ts + clean_security.ts
	// and match a fresh ColdBuild with CompareCold.TotalDiff == 0!
	userPath := filepath.Join(root, "src/api/user.ts")
	origUser, err := os.ReadFile(userPath)
	if err != nil {
		t.Fatalf("read user.ts: %v", err)
	}
	editedUser := string(origUser) + "\nexport function formatUser(u: User): string { return u.name; }\n"
	writeFile(t, userPath, editedUser)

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

	// Build a fresh cold DB on the mutated repo and compare with CompareCold!
	freshDBPath := filepath.Join(t.TempDir(), "fresh.db")
	freshStore, err := sqlite.Open(freshDBPath)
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
	t.Logf("TypeScript CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("CompareCold diff != 0: %+v", diff)
	}

	// 3. OnDemandAnalyzer smoke check.
	snippet := []byte(`async function f(req: any) {
  doAsync();
  document.body.innerHTML = req.body;
}`)
	c, err := fe.BuildCFG(snippet, 10)
	if err != nil {
		t.Fatalf("BuildCFG: %v", err)
	}
	du, err := fe.ReachingDefs(c)
	if err != nil || du == nil {
		t.Fatalf("ReachingDefs: %v", err)
	}
	onDemandFindings, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "src/snippet.ts", StartLine: 10}, snippet, nil)
	if err != nil {
		t.Fatalf("AnalyzeSafetyLiveness: %v", err)
	}
	if len(onDemandFindings) == 0 {
		t.Fatal("expected OnDemandAnalyzer findings on snippet")
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
