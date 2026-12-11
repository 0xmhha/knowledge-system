package v2build_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/v2build"
	pkgscope "github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

func createTS09Workspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeTestFile(t, root, "go.mod", "module example.com/v2buildts09\n\ngo 1.25\n")
	writeTestFile(t, root, "main.go", `package main

import "example.com/v2buildts09/svc"

func main() {
	_ = svc.ProcessOrder("100")
}
`)
	writeTestFile(t, root, "svc/order.go", `package svc

// ProcessOrder handles an incoming order.
// Invariant: must always validate order id before dispatching.
func ProcessOrder(id string) string {
	return FormatOrder(id)
}

func FormatOrder(id string) string {
	return "order:" + id
}
`)
	writeTestFile(t, root, "svc/order_test.go", `package svc

import "testing"

func TestProcessOrder(t *testing.T) {
	if got := ProcessOrder("1"); got != "order:1" {
		t.Fatalf("got %s", got)
	}
}
`)
	writeTestFile(t, root, "system/auth/auth.go", `package auth

func CheckAuth(tok string) bool {
	return tok != ""
}
`)
	writeTestFile(t, root, "svc/only_plan9.go", `//go:build plan9

package svc

func Plan9DeadFunc() string {
	return "plan9"
}
`)
	writeTestFile(t, root, "archive/dead.go", `package archive

func ArchiveDeadFunc() {}
`)
	writeTestFile(t, root, "testdata/sample.go", `package testdata

func TestdataSampleFunc() {}
`)
	writeTestFile(t, root, "system/eval/snapshot/old.go", `package snapshot

func EvalSnapshotOldFunc() {}
`)
	writeTestFile(t, root, "docs/adr/ADR-001.md", `# ADR-001: Order Invariant

Linked-Symbols: ProcessOrder

ProcessOrder must remain deterministic and call FormatOrder.
`)
	return root
}

func TestRun_ScopeExtractorWiring_TS09_And_CKGOfflineMode(t *testing.T) {
	root := createTS09Workspace(t)
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")

	// Mock Ollama endpoint that fails immediately if ckg touches the network.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP call in ckg offline mode: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:       root,
		DBPath:        dbPath,
		Mode:          v2build.ModeGraph,
		WithKnowledge: true, // must be forced false by Mode="ckg"
		Embedder:      "ollama",
		OllamaURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("v2build.Run(ckg): %v", err)
	}
	if res.FullIngest != nil || res.IncrementalSync != nil || res.ResolvedEmbedder != "" {
		t.Fatalf("expected zero knowledge/embedder activity in ckg mode, got %+v", res)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, err := st.ActiveViewGen()
	if err != nil || gen <= 0 {
		t.Fatalf("ActiveViewGen() = (%d, %v), want > 0", gen, err)
	}
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.Edges == 0 {
		t.Fatalf("expected populated graph symbols and edges, got %+v", stats)
	}
	if stats.VectorChunks != 0 {
		t.Fatalf("expected 0 vector_chunks in ckg mode, got %d", stats.VectorChunks)
	}

	blobs, err := st.ListFileBlobs(gen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	blobPaths := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		blobPaths[b.FilePath] = true
	}

	for _, want := range []string{"main.go", "svc/order.go", "svc/order_test.go", "system/auth/auth.go"} {
		if !blobPaths[want] {
			t.Errorf("expected %s in file_blobs, got %v", want, blobPaths)
		}
	}
	for _, excluded := range []string{
		"svc/only_plan9.go",
		"archive/dead.go",
		"testdata/sample.go",
		"system/eval/snapshot/old.go",
	} {
		if blobPaths[excluded] {
			t.Errorf("forbidden path %s leaked into graph file_blobs", excluded)
		}
	}
}

func TestRun_CKVMode_FromGraph(t *testing.T) {
	root := createTS09Workspace(t)
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")

	// 1. Build graph-only DB via Mode="ckg".
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot: root,
		DBPath:  dbPath,
		Mode:    v2build.ModeGraph,
	}); err != nil {
		t.Fatalf("seed ckg build: %v", err)
	}

	// 2. Project vectors from existing Graph-DB via Mode="ckv", FromGraph=true.
	ckvRes, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:   root,
		DBPath:    dbPath,
		Mode:      v2build.ModeVector,
		FromGraph: true,
		Embedder:  "hash",
		EmbedDim:  64,
	})
	if err != nil {
		t.Fatalf("v2build.Run(ckv from-graph): %v", err)
	}
	if ckvRes.BuildReport.Route != "from_graph" {
		t.Fatalf("Route = %q, want from_graph", ckvRes.BuildReport.Route)
	}
	if ckvRes.FullIngest == nil || ckvRes.FullIngest.CodeChunks == 0 || ckvRes.FullIngest.DocChunks == 0 {
		t.Fatalf("expected code & doc chunks from graph projection, got %+v", ckvRes.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, _ := st.ActiveViewGen()
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.VectorChunks == 0 || stats.ChunkSymbolLinks == 0 {
		t.Fatalf("expected graph + projected vector stats, got %+v", stats)
	}

	slabs, err := st.ListVectorChunkSlabs()
	if err != nil || len(slabs) == 0 {
		t.Fatalf("ListVectorChunkSlabs = (%d, %v), want > 0", len(slabs), err)
	}
	ftsHits, err := st.SearchVectorChunksFTS("ProcessOrder", spi.VectorChunkSearchFilter{Limit: 10})
	if err != nil || len(ftsHits) == 0 {
		t.Fatalf("SearchVectorChunksFTS(ProcessOrder) = (%d, %v), want > 0", len(ftsHits), err)
	}

	// FromGraph on a fresh DB without view_gen must fail clearly.
	emptyDB := filepath.Join(t.TempDir(), "empty.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		DBPath:    emptyDB,
		Mode:      v2build.ModeVector,
		FromGraph: true,
		Embedder:  "hash",
	}); err == nil {
		t.Fatalf("expected error when FromGraph=true on empty DB without graph view_gen")
	}
}

func TestRun_CKVMode_StandaloneDocsOnly(t *testing.T) {
	docsRoot := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "docs_only.db")

	writeTestFile(t, docsRoot, "adr/ADR-002-consensus.md", `# ADR-002: Consensus Safety

Quorum signatures must be verified deterministically before commit.
`)
	writeTestFile(t, docsRoot, "policy/security-policy.md", `# Security Policy

Never bypass execguard isolation for external git commands.
`)
	// Archived docs under archive/ and system/eval/ must be skipped by doc_ingestor walk.
	writeTestFile(t, docsRoot, "archive/legacy-adr.md", `# Legacy Archived ADR

Deprecated archived note that must be excluded.
`)
	writeTestFile(t, docsRoot, "system/eval/eval-report.md", `# Old Eval Snapshot

Old evaluation snapshot that must be excluded.
`)

	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:        docsRoot,
		DBPath:         dbPath,
		Mode:           v2build.ModeVector,
		StandaloneDocs: true,
		Embedder:       "hash",
		EmbedDim:       64,
	})
	if err != nil {
		t.Fatalf("v2build.Run(ckv standalone docs): %v", err)
	}
	if res.BuildReport.Route != "standalone_docs" {
		t.Fatalf("Route = %q, want standalone_docs", res.BuildReport.Route)
	}
	if res.FullIngest == nil || res.FullIngest.DocChunks != 2 {
		t.Fatalf("expected exactly 2 active DocChunks (excluding archive & system/eval), got %+v", res.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	if gen, err := st.ActiveViewGen(); err != nil || gen != 0 {
		t.Fatalf("expected ActiveViewGen=0 for standalone docs DB, got (%d, %v)", gen, err)
	}
	slabs, err := st.ListVectorChunkSlabs()
	if err != nil || len(slabs) != 2 {
		t.Fatalf("ListVectorChunkSlabs len = %d (err=%v), want 2", len(slabs), err)
	}
	hits, err := st.SearchVectorChunksFTS("consensus", spi.VectorChunkSearchFilter{Limit: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchVectorChunksFTS(consensus) = (%d, %v), want >= 1", len(hits), err)
	}
	archHits, err := st.SearchVectorChunksFTS("Deprecated", spi.VectorChunkSearchFilter{Limit: 5})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(Deprecated): %v", err)
	}
	if len(archHits) != 0 {
		t.Fatalf("expected 0 hits for excluded archive doc, got %+v", archHits)
	}
}

func TestRun_CKSMode_DefaultHybrid_And_Validation(t *testing.T) {
	root := createTS09Workspace(t)
	dbPath := filepath.Join(t.TempDir(), "hybrid.db")

	res, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot:  root,
		DBPath:   dbPath,
		Mode:     v2build.ModeHybrid,
		Embedder: "hash",
		EmbedDim: 64,
	})
	if err != nil {
		t.Fatalf("v2build.Run(cks): %v", err)
	}
	if res.FullIngest == nil || res.FullIngest.CodeChunks == 0 || res.FullIngest.DocChunks == 0 {
		t.Fatalf("expected full hybrid ingest report, got %+v", res.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, _ := st.ActiveViewGen()
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.Edges == 0 || stats.VectorChunks == 0 || stats.ChunkSymbolLinks == 0 {
		t.Fatalf("expected populated hybrid graph+vector stats, got %+v", stats)
	}

	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot: root,
		DBPath:  filepath.Join(t.TempDir(), "invalid.db"),
		Mode:    "invalid-mode",
	}); err == nil {
		t.Fatalf("expected error for unsupported build mode")
	}
}

func TestRun_PolyglotSubprojectAndCrossLang_TS09(t *testing.T) {
	root := createTS09Workspace(t)

	// Add polyglot subproject & DSL files with no root manifest.
	writeTestFile(t, root, "tools/viewer/package.json", "{\"name\":\"viewer\"}\n")
	writeTestFile(t, root, "tools/viewer/tsconfig.json", "{}\n")
	writeTestFile(t, root, "tools/viewer/app/page.tsx", `export function ViewerPage() {
	return "viewer";
}
`)
	writeTestFile(t, root, "tools/viewer/src/api.ts", `export function fetchOrder(id: string): string {
	return id;
}
`)
	writeTestFile(t, root, "proto/api.proto", `syntax = "proto3";
package api;

message OrderRequest {
	string id = 1;
}

service OrderAPI {
	rpc GetOrder(OrderRequest) returns (OrderRequest);
}
`)
	writeTestFile(t, root, "contracts/Token.sol", `pragma solidity ^0.8.0;

contract Token {
	function balanceOf(address owner) public pure returns (uint256) {
		return 0;
	}
}
`)
	// Archive / ignored polyglot files that must remain excluded.
	writeTestFile(t, root, "archive/old.tsx", "export function OldDeadComponent() { return null; }\n")
	writeTestFile(t, root, "system/eval/snapshot.proto", "syntax = \"proto3\";\npackage eval;\n")
	writeTestFile(t, root, "tools/viewer/node_modules/pkg/index.js", "export function VendorStub() {}\n")

	dbPath := filepath.Join(t.TempDir(), "polyglot.db")
	if _, err := v2build.Run(context.Background(), v2build.Options{
		SrcRoot: root,
		DBPath:  dbPath,
		Mode:    v2build.ModeGraph,
	}); err != nil {
		t.Fatalf("v2build.Run(polyglot ckg): %v", err)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, err := st.ActiveViewGen()
	if err != nil || gen <= 0 {
		t.Fatalf("ActiveViewGen() = (%d, %v), want > 0", gen, err)
	}
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.Edges == 0 {
		t.Fatalf("expected populated symbols and edges, got %+v", stats)
	}
	blobs, err := st.ListFileBlobs(gen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	blobPaths := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		blobPaths[b.FilePath] = true
	}

	for _, want := range []string{
		"main.go",
		"svc/order.go",
		"svc/order_test.go",
		"system/auth/auth.go",
		"tools/viewer/app/page.tsx",
		"tools/viewer/src/api.ts",
		"proto/api.proto",
		"contracts/Token.sol",
	} {
		if !blobPaths[want] {
			t.Errorf("expected %s in file_blobs, got %v", want, blobPaths)
		}
	}

	for _, excluded := range []string{
		"svc/only_plan9.go",
		"archive/dead.go",
		"archive/old.tsx",
		"testdata/sample.go",
		"system/eval/snapshot/old.go",
		"system/eval/snapshot.proto",
		"tools/viewer/node_modules/pkg/index.js",
	} {
		if blobPaths[excluded] {
			t.Errorf("forbidden path %s leaked into graph file_blobs", excluded)
		}
	}
}

func TestResolver_KnowledgeSystemRepoEmpiric(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "tools", "viewer", "app", "page.tsx")); err != nil {
		t.Skipf("knowledge-system repo layout not present at %s: %v", repoRoot, err)
	}

	reg, err := v2build.NewRegistry(repoRoot, v2build.RegistryOptions{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	defer func() { _ = reg.Close() }()
	resolver := pkgscope.NewResolver(reg)
	sc, err := resolver.Resolve(context.Background(), repoRoot, pkgscope.ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve(knowledge-system): %v", err)
	}

	byLang := make(map[string]int)
	hasViewerPage := false
	for _, f := range sc.Files {
		byLang[f.Language]++
		if f.Path == "tools/viewer/app/page.tsx" {
			hasViewerPage = true
		}
		if strings.HasPrefix(f.Path, "system/eval/") ||
			strings.HasPrefix(f.Path, "system/archive/") ||
			strings.HasPrefix(f.Path, "system/benchmarks/") ||
			strings.HasPrefix(f.Path, "system/testdata/") {
			t.Errorf("forbidden path %s leaked into resolved scope", f.Path)
		}
		for _, seg := range strings.Split(f.Path, "/") {
			switch seg {
			case "testdata", "archive", "node_modules", ".next", "dist":
				t.Errorf("forbidden segment %q in path %s leaked into resolved scope", seg, f.Path)
			}
		}
	}

	t.Logf("knowledge-system BuildSystem=%q Files=%d ByLang=%v", sc.BuildSystem, len(sc.Files), byLang)

	if !hasViewerPage {
		t.Errorf("expected tools/viewer/app/page.tsx in resolved scope")
	}
	for _, wantLang := range []string{"go", "py", "ts", "proto", "sol", "c", "cpp", "java", "rs"} {
		if byLang[wantLang] == 0 {
			t.Errorf("expected non-zero files for language %q, got counts %v", wantLang, byLang)
		}
	}
}
