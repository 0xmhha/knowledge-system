package scope_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/scope"
	goscope "github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

func TestIsArchiveOrIgnoredPath_And_DefaultPolicy(t *testing.T) {
	ignored := []string{
		".git/config",
		".hg/store",
		".svn/entries",
		".ckg/graph.db",
		".cks/graph_v2.db",
		"vendor/github.com/foo/bar.go",
		"node_modules/pkg/index.js",
		".next/server/app.js",
		"dist/bundle.js",
		".venv/lib/site.py",
		"pkg/__pycache__/mod.cpython-312.pyc",
		".cache/go-build/00",
		".tox/py312/lib.py",
		"target/debug/app",
		"archive/dead.go",
		"legacy/archive/old.go",
		"testdata/sample.go",
		"svc/testdata/fixture.go",
		"system/eval/snapshot/old.go",
		"system/archive/v1/legacy.go",
		"system/benchmarks/bench.go",
		"system/testdata/fake.go",
	}
	for _, p := range ignored {
		if !scope.IsArchiveOrIgnoredPath(p) {
			t.Errorf("IsArchiveOrIgnoredPath(%q) = false, want true", p)
		}
	}

	preserved := []string{
		"main.go",
		"svc/order.go",
		"pkg/archive_helper.go",
		"pkg/target_resolver.go",
		"system/auth/handler.go",
		"system/engine.go",
		"pkg/system/testpath/testpath.go",
		"docs/adr/ADR-001.md",
	}
	for _, p := range preserved {
		if scope.IsArchiveOrIgnoredPath(p) {
			t.Errorf("IsArchiveOrIgnoredPath(%q) = true, want false", p)
		}
	}

	pol := scope.DefaultArchiveExclusions()
	filtered := pol.Filter(spi.BuildScope{
		Files: []spi.ScopedFile{
			{Path: "main.go", Layer: model.LayerProduction},
			{Path: "system/auth/handler.go", Layer: model.LayerProduction},
			{Path: "archive/dead.go", Layer: model.LayerProduction},
			{Path: "system/eval/snapshot/old.go", Layer: model.LayerProduction},
			{Path: "svc/testdata/sample.go", Layer: model.LayerTest},
		},
		Inclusions: []spi.ExplicitInclude{
			{Path: "contracts/Vault.sol"},
			{Path: "archive/old.sol"},
		},
	})
	if len(filtered.Files) != 2 {
		t.Fatalf("filtered.Files len = %d, want 2 (%+v)", len(filtered.Files), filtered.Files)
	}
	if len(filtered.Inclusions) != 1 || filtered.Inclusions[0].Path != "contracts/Vault.sol" {
		t.Fatalf("filtered.Inclusions = %+v, want [contracts/Vault.sol]", filtered.Inclusions)
	}
}

func TestResolver_Resolve_TS09_BuildTagsAndArchiveExclusions(t *testing.T) {
	root := t.TempDir()

	writeFixtureFile(t, root, "go.mod", "module example.com/ts09\n\ngo 1.25\n")
	writeFixtureFile(t, root, "main.go", `package main

import "example.com/ts09/svc"

func main() {
	_ = svc.ProcessOrder("ord-1")
}
`)
	writeFixtureFile(t, root, "svc/order.go", `package svc

func ProcessOrder(id string) string {
	return "ok:" + id
}
`)
	writeFixtureFile(t, root, "svc/order_test.go", `package svc

import "testing"

func TestProcessOrder(t *testing.T) {
	if got := ProcessOrder("1"); got != "ok:1" {
		t.Fatalf("unexpected %s", got)
	}
}
`)
	writeFixtureFile(t, root, "system/auth/auth.go", `package auth

func VerifyToken(tok string) bool {
	return tok != ""
}
`)
	// Inactive OS build-tag file (plan9 is universally inactive on darwin/linux/windows).
	writeFixtureFile(t, root, "svc/only_plan9.go", `//go:build plan9

package svc

func Plan9Only() string {
	return "plan9"
}
`)
	// Archive and fixture files that must be 100% excluded.
	writeFixtureFile(t, root, "archive/dead.go", `package archive

func DeadCode() {}
`)
	writeFixtureFile(t, root, "svc/archive/legacy.go", `package archive

func LegacyCode() {}
`)
	writeFixtureFile(t, root, "testdata/sample.go", `package testdata

func Sample() {}
`)
	writeFixtureFile(t, root, "svc/testdata/fixture.go", `package testdata

func Fixture() {}
`)
	writeFixtureFile(t, root, "system/eval/snapshot/old.go", `package snapshot

func OldEval() {}
`)
	writeFixtureFile(t, root, "system/archive/old_v1.go", `package archive

func OldArchive() {}
`)
	writeFixtureFile(t, root, "system/benchmarks/bench.go", `package benchmarks

func OldBench() {}
`)
	writeFixtureFile(t, root, "system/testdata/fake.go", `package testdata

func Fake() {}
`)

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(goscope.NewExtractor())

	resolver := scope.NewResolver(reg)
	ctx := context.Background()

	// 1. Default resolution: production + test active files, zero archive/testdata/inactive build-tag files.
	resolved, err := resolver.Resolve(ctx, root, scope.ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve(default): %v", err)
	}
	if resolved.BuildSystem != "go" {
		t.Fatalf("BuildSystem = %q, want go", resolved.BuildSystem)
	}
	if resolved.ScopeDigest == "" {
		t.Fatalf("ScopeDigest is empty")
	}

	gotLayers := make(map[string]model.Layer, len(resolved.Files))
	for _, f := range resolved.Files {
		if f.AbsPath == "" {
			t.Errorf("file %s missing AbsPath", f.Path)
		}
		gotLayers[f.Path] = f.Layer
	}

	wantLayers := map[string]model.Layer{
		"main.go":             model.LayerProduction,
		"svc/order.go":        model.LayerProduction,
		"svc/order_test.go":   model.LayerTest,
		"system/auth/auth.go": model.LayerProduction,
	}
	if len(gotLayers) != len(wantLayers) {
		t.Fatalf("FilesTotal = %d (%v), want exact %d (%v)", len(gotLayers), gotLayers, len(wantLayers), wantLayers)
	}
	for path, wantLayer := range wantLayers {
		if got, ok := gotLayers[path]; !ok || got != wantLayer {
			t.Errorf("file %s: got (%v, %v), want %v", path, got, ok, wantLayer)
		}
	}

	forbidden := []string{
		"svc/only_plan9.go",
		"archive/dead.go",
		"svc/archive/legacy.go",
		"testdata/sample.go",
		"svc/testdata/fixture.go",
		"system/eval/snapshot/old.go",
		"system/archive/old_v1.go",
		"system/benchmarks/bench.go",
		"system/testdata/fake.go",
	}
	for _, path := range forbidden {
		if _, exists := gotLayers[path]; exists {
			t.Errorf("forbidden file %s leaked into BuildScope", path)
		}
	}

	// Deterministic ScopeDigest on repeated resolve.
	resolved2, err := resolver.Resolve(ctx, root, scope.ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve(repeat): %v", err)
	}
	if resolved2.ScopeDigest != resolved.ScopeDigest {
		t.Fatalf("ScopeDigest not deterministic: %s != %s", resolved2.ScopeDigest, resolved.ScopeDigest)
	}

	// 2. SkipTests: true excludes svc/order_test.go.
	noTests, err := resolver.Resolve(ctx, root, scope.ResolveOptions{SkipTests: true})
	if err != nil {
		t.Fatalf("Resolve(SkipTests): %v", err)
	}
	if len(noTests.Files) != 3 {
		t.Fatalf("SkipTests FilesTotal = %d, want 3 (%+v)", len(noTests.Files), noTests.Files)
	}
	for _, f := range noTests.Files {
		if f.Path == "svc/order_test.go" || f.Layer == model.LayerTest {
			t.Errorf("unexpected test file %s when SkipTests=true", f.Path)
		}
	}
	if noTests.ScopeDigest == resolved.ScopeDigest {
		t.Fatalf("expected ScopeDigest to change when SkipTests=true")
	}

	// 3. Activating plan9 build tag includes svc/only_plan9.go.
	plan9Scope, err := resolver.Resolve(ctx, root, scope.ResolveOptions{
		BuildTags: []string{"plan9"},
		SkipTests: true,
	})
	if err != nil {
		t.Fatalf("Resolve(plan9): %v", err)
	}
	hasPlan9 := false
	for _, f := range plan9Scope.Files {
		if f.Path == "svc/only_plan9.go" {
			hasPlan9 = true
			break
		}
	}
	if !hasPlan9 {
		t.Fatalf("expected svc/only_plan9.go when BuildTags=[plan9]")
	}
}

func TestResolver_FallbackWalk_And_PolicyChaining(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, "api/service.proto", "syntax = \"proto3\";\n")
	writeFixtureFile(t, root, "contracts/Vault.sol", "pragma solidity ^0.8.0;\n")
	writeFixtureFile(t, root, "archive/old.proto", "syntax = \"proto3\";\n")
	writeFixtureFile(t, root, "system/eval/old.sol", "pragma solidity ^0.8.0;\n")
	writeFixtureFile(t, root, "system/core/main.go", "package core\n")

	resolver := scope.NewResolver(spi.NewRegistry())
	sc, err := resolver.Resolve(context.Background(), root, scope.ResolveOptions{
		FallbackExtensions: []string{".proto", ".sol"},
	})
	if err != nil {
		t.Fatalf("Resolve(fallback): %v", err)
	}
	if len(sc.Files) != 2 {
		t.Fatalf("expected 2 fallback files (.proto and .sol), got %d: %+v", len(sc.Files), sc.Files)
	}

	// Custom user policy chained after default policies.
	filtered, err := resolver.Resolve(context.Background(), root, scope.ResolveOptions{
		FallbackExtensions: []string{".proto", ".sol"},
		Policies: []spi.ScopePolicy{
			spi.ExcludePatternsPolicy("**/*.sol"),
		},
	})
	if err != nil {
		t.Fatalf("Resolve(custom policy): %v", err)
	}
	if len(filtered.Files) != 1 || filtered.Files[0].Path != "api/service.proto" {
		t.Fatalf("expected only api/service.proto after custom policy, got %+v", filtered.Files)
	}
}

type stubExtractor struct {
	bs       string
	detected bool
	files    []spi.ScopedFile
}

func (s *stubExtractor) BuildSystem() string  { return s.bs }
func (s *stubExtractor) Detect(_ string) bool { return s.detected }
func (s *stubExtractor) Extract(_ context.Context, root string, _ spi.ScopeOptions) (spi.BuildScope, error) {
	return spi.BuildScope{
		Root:        root,
		BuildSystem: s.bs,
		ConfigID:    s.bs + "-cfg",
		Files:       append([]spi.ScopedFile(nil), s.files...),
	}, nil
}

func TestResolver_PolyglotMerge_And_IncludeUnused(t *testing.T) {
	root := t.TempDir()
	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(&stubExtractor{
		bs:       "go",
		detected: true,
		files: []spi.ScopedFile{
			{Path: "main.go", Language: "go", Layer: model.LayerProduction},
			{Path: "outside.go", Language: "go", Layer: model.LayerOutside},
			{Path: "archive/dead.go", Language: "go", Layer: model.LayerProduction},
		},
	})
	reg.RegisterScopeExtractor(&stubExtractor{
		bs:       "tsc",
		detected: true,
		files: []spi.ScopedFile{
			{Path: "web/app.ts", Language: "ts", Layer: model.LayerProduction},
			{Path: "web/app.test.ts", Language: "ts", Layer: model.LayerTest},
		},
	})

	resolver := scope.NewResolver(reg)

	defaultScope, err := resolver.Resolve(context.Background(), root, scope.ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve(polyglot default): %v", err)
	}
	if defaultScope.BuildSystem != "go+tsc" {
		t.Fatalf("BuildSystem = %q, want go+tsc", defaultScope.BuildSystem)
	}
	if len(defaultScope.Files) != 3 {
		t.Fatalf("expected 3 active files (outside & archive dropped), got %+v", defaultScope.Files)
	}

	withUnused, err := resolver.Resolve(context.Background(), root, scope.ResolveOptions{IncludeUnused: true})
	if err != nil {
		t.Fatalf("Resolve(IncludeUnused): %v", err)
	}
	if len(withUnused.Files) != 5 {
		t.Fatalf("expected all 5 files when IncludeUnused=true, got %+v", withUnused.Files)
	}
}

func TestResolver_PolyglotAutoWalk_SubprojectsAndExclusions(t *testing.T) {
	root := t.TempDir()

	writeFixtureFile(t, root, "go.mod", "module example.com/polyglot\n\ngo 1.25\n")
	writeFixtureFile(t, root, "main.go", "package main\n\nimport \"example.com/polyglot/svc\"\n\nfunc main() { _ = svc.Run() }\n")
	writeFixtureFile(t, root, "svc/order.go", "package svc\n\nfunc Run() string { return \"ok\" }\n")
	writeFixtureFile(t, root, "svc/only_plan9.go", "//go:build plan9\n\npackage svc\n\nfunc Plan9Only() string { return \"plan9\" }\n")

	// Uncovered subproject and DSL languages that have no root manifest.
	writeFixtureFile(t, root, "tools/viewer/package.json", "{\"name\":\"viewer\"}\n")
	writeFixtureFile(t, root, "tools/viewer/tsconfig.json", "{}\n")
	writeFixtureFile(t, root, "tools/viewer/app/page.tsx", "export default function Page() { return null; }\n")
	writeFixtureFile(t, root, "tools/viewer/src/api.ts", "export function fetchGraph() { return []; }\n")
	writeFixtureFile(t, root, "proto/api.proto", "syntax = \"proto3\";\npackage api;\nservice OrderService {}\n")
	writeFixtureFile(t, root, "contracts/Token.sol", "pragma solidity ^0.8.0;\ncontract Token {}\n")

	// Archive and ignored paths that must remain excluded.
	writeFixtureFile(t, root, "archive/old.tsx", "export const dead = 1;\n")
	writeFixtureFile(t, root, "testdata/fixture.sol", "pragma solidity ^0.8.0;\ncontract Fixture {}\n")
	writeFixtureFile(t, root, "system/eval/old.proto", "syntax = \"proto3\";\n")
	writeFixtureFile(t, root, "tools/viewer/node_modules/pkg/index.js", "module.exports = {};\n")
	writeFixtureFile(t, root, "tools/viewer/.next/server/app.js", "module.exports = {};\n")

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(goscope.NewExtractor())

	resolver := scope.NewResolver(reg)
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		langs []string
	}{
		{name: "default_auto", langs: nil},
		{name: "explicit_auto", langs: []string{"auto"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, err := resolver.Resolve(ctx, root, scope.ResolveOptions{Languages: tc.langs})
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.name, err)
			}

			got := make(map[string]string, len(sc.Files))
			for _, f := range sc.Files {
				got[f.Path] = f.Language
			}

			wantIncluded := map[string]string{
				"main.go":                   "go",
				"svc/order.go":              "go",
				"tools/viewer/app/page.tsx": "ts",
				"tools/viewer/src/api.ts":   "ts",
				"proto/api.proto":           "proto",
				"contracts/Token.sol":       "sol",
			}
			for path, wantLang := range wantIncluded {
				if lang, ok := got[path]; !ok || lang != wantLang {
					t.Errorf("expected %s (%s) in scope, got (%q, %v); all=%v", path, wantLang, lang, ok, got)
				}
			}

			forbidden := []string{
				"svc/only_plan9.go",
				"archive/old.tsx",
				"testdata/fixture.sol",
				"system/eval/old.proto",
				"tools/viewer/node_modules/pkg/index.js",
				"tools/viewer/.next/server/app.js",
			}
			for _, path := range forbidden {
				if _, exists := got[path]; exists {
					t.Errorf("forbidden path %s leaked into BuildScope", path)
				}
			}
		})
	}

	// Explicit single-language request (--lang=go) must not walk uncovered languages.
	goOnly, err := resolver.Resolve(ctx, root, scope.ResolveOptions{Languages: []string{"go"}})
	if err != nil {
		t.Fatalf("Resolve(go only): %v", err)
	}
	for _, f := range goOnly.Files {
		if f.Language != "go" {
			t.Errorf("expected only go files when Languages=[go], got %s (%s)", f.Path, f.Language)
		}
	}
}

func TestResolver_SeparateJSAndTSIdentity(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, "src/app.ts", "export const a: number = 1;\n")
	writeFixtureFile(t, root, "src/comp.tsx", "export const Comp = () => null;\n")
	writeFixtureFile(t, root, "src/mod.mts", "export const m = 1;\n")
	writeFixtureFile(t, root, "src/cjs.cts", "export const c = 1;\n")
	writeFixtureFile(t, root, "src/legacy.js", "module.exports = { x: 1 };\n")
	writeFixtureFile(t, root, "src/view.jsx", "export function View() { return null; }\n")
	writeFixtureFile(t, root, "src/esm.mjs", "export function hello() { return 'hi'; }\n")
	writeFixtureFile(t, root, "src/common.cjs", "exports.run = () => 42;\n")

	resolver := scope.NewResolver(spi.NewRegistry())
	ctx := context.Background()

	sc, err := resolver.Resolve(ctx, root, scope.ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve(all): %v", err)
	}
	got := make(map[string]string, len(sc.Files))
	for _, f := range sc.Files {
		got[f.Path] = f.Language
	}
	want := map[string]string{
		"src/app.ts":     "ts",
		"src/comp.tsx":   "ts",
		"src/mod.mts":    "ts",
		"src/cjs.cts":    "ts",
		"src/legacy.js":  "js",
		"src/view.jsx":   "js",
		"src/esm.mjs":    "js",
		"src/common.cjs": "js",
	}
	for path, wantLang := range want {
		if got[path] != wantLang {
			t.Errorf("%s language = %q, want %q", path, got[path], wantLang)
		}
	}

	jsOnly, err := resolver.Resolve(ctx, root, scope.ResolveOptions{Languages: []string{"javascript"}})
	if err != nil {
		t.Fatalf("Resolve(javascript): %v", err)
	}
	if len(jsOnly.Files) != 4 {
		t.Fatalf("Languages=[javascript] returned %d files, want 4: %+v", len(jsOnly.Files), jsOnly.Files)
	}
	for _, f := range jsOnly.Files {
		if f.Language != "js" {
			t.Errorf("expected Language=js for %s, got %q", f.Path, f.Language)
		}
	}

	tsOnly, err := resolver.Resolve(ctx, root, scope.ResolveOptions{Languages: []string{"typescript"}})
	if err != nil {
		t.Fatalf("Resolve(typescript): %v", err)
	}
	if len(tsOnly.Files) != 4 {
		t.Fatalf("Languages=[typescript] returned %d files, want 4: %+v", len(tsOnly.Files), tsOnly.Files)
	}
	for _, f := range tsOnly.Files {
		if f.Language != "ts" {
			t.Errorf("expected Language=ts for %s, got %q", f.Path, f.Language)
		}
	}
}
