package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

func createTinyGoModule(t *testing.T) string {
	t.Helper()
	modDir := t.TempDir()

	files := map[string]string{
		"go.mod": "module example.com/tinycalc\n\ngo 1.22\n",
		"pkg/calc/calc.go": `package calc

// Add returns the sum of two integers.
func Add(a, b int) int {
	return a + b
}

// Double returns 2*x by calling Add.
func Double(x int) int {
	return Add(x, x)
}
`,
		"pkg/calc/calc_test.go": `package calc

import "testing"

func TestDouble(t *testing.T) {
	if got := Double(3); got != 6 {
		t.Fatalf("got %d, want 6", got)
	}
}
`,
	}

	for rel, content := range files {
		abs := filepath.Join(modDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", abs, err)
		}
	}
	return modDir
}

func runCLIArgs(args ...string) error {
	cmd := newRootCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func assertV2EngineQueries(t *testing.T, dbPath string, expectReach bool) {
	t.Helper()
	ctx := context.Background()

	store, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("v2sqlite.OpenReadOnly(%s): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bridge := vector.NewBridge(store, nil)
	eng, err := composer.NewEngine(store, bridge, composer.Options{})
	if err != nil {
		t.Fatalf("composer.NewEngine: %v", err)
	}

	ws, err := eng.WorkspaceInfo(ctx)
	if err != nil {
		t.Fatalf("WorkspaceInfo: %v", err)
	}
	if ws.ViewGen <= 0 || ws.Stats.Symbols == 0 || ws.Stats.Edges == 0 {
		t.Fatalf("unexpected WorkspaceInfo stats: view_gen=%d stats=%+v", ws.ViewGen, ws.Stats)
	}
	if expectReach && ws.Stats.ReachEntries == 0 {
		t.Fatalf("expected non-zero ReachEntries, got 0")
	}
	if !expectReach && ws.Stats.ReachEntries != 0 {
		t.Fatalf("expected 0 ReachEntries with --skip-reach, got %d", ws.Stats.ReachEntries)
	}

	loc, err := eng.Locate(ctx, composer.LocateRequest{Query: "Double"})
	if err != nil {
		t.Fatalf("Locate(Double): %v", err)
	}
	if loc.Abstained || len(loc.Matches) == 0 {
		t.Fatalf("expected Locate(Double) matches, got abstained=%v matches=%d", loc.Abstained, len(loc.Matches))
	}

	imp, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: "Add"})
	if err != nil {
		t.Fatalf("ComputeImpact(Add): %v", err)
	}
	if imp.Abstained {
		t.Fatalf("ComputeImpact(Add) unexpectedly abstained: %+v", imp.Card.Unknowns)
	}
	foundDouble := false
	for _, caller := range imp.D1Callers {
		if caller.SimpleName == "Double" {
			foundDouble = true
			break
		}
	}
	if !foundDouble {
		t.Fatalf("expected Double in D1Callers of Add, got %+v", imp.D1Callers)
	}
}

func TestBuildV2_EndToEnd(t *testing.T) {
	modDir := createTinyGoModule(t)
	outDir := filepath.Join(t.TempDir(), "ckg-out")
	dbPath := filepath.Join(outDir, "graph_v2.db")

	if err := runCLIArgs("build", "--v2", "--src", modDir, "--out", outDir); err != nil {
		t.Fatalf("ckg build --v2: %v", err)
	}
	info, err := os.Stat(dbPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty graph_v2.db at %s: err=%v", dbPath, err)
	}

	// Second run without --force should skip cleanly without failing.
	if err := runCLIArgs("build", "--v2", "--src", modDir, "--out", outDir); err != nil {
		t.Fatalf("ckg build --v2 skip: %v", err)
	}
	// Run with --force should rebuild cleanly.
	if err := runCLIArgs("build", "--v2", "--force", "--src", modDir, "--out", outDir); err != nil {
		t.Fatalf("ckg build --v2 --force: %v", err)
	}

	assertV2EngineQueries(t, dbPath, true)
}

func TestBuildV2_WithScope(t *testing.T) {
	modDir := createTinyGoModule(t)
	scopePath := filepath.Join(t.TempDir(), "scope.json")
	outDir := filepath.Join(t.TempDir(), "ckg-scope-out")
	dbPath := filepath.Join(outDir, "graph_v2.db")

	if err := runCLIArgs("scope", "--src", modDir, "--entry", "./...", "--out", scopePath); err != nil {
		t.Fatalf("ckg scope: %v", err)
	}
	if err := runCLIArgs("build", "--v2", "--src", modDir, "--scope", scopePath, "--out", outDir); err != nil {
		t.Fatalf("ckg build --v2 --scope: %v", err)
	}
	if !fileExists(dbPath) {
		t.Fatalf("expected graph_v2.db at %s", dbPath)
	}

	assertV2EngineQueries(t, dbPath, true)
}

func TestMigrateV2_EndToEnd(t *testing.T) {
	modDir := createTinyGoModule(t)
	v1OutDir := filepath.Join(t.TempDir(), "v1-out")

	// Produce a real legacy v1 graph.db via unmodified v1 build.
	if err := runCLIArgs("build", "--src", modDir, "--out", v1OutDir); err != nil {
		t.Fatalf("ckg build v1: %v", err)
	}
	v1Path := filepath.Join(v1OutDir, "graph.db")
	if !fileExists(v1Path) {
		t.Fatalf("expected legacy graph.db at %s", v1Path)
	}

	// Migrate using --graph directory shortcut.
	if err := runCLIArgs("migrate-v2", "--graph", v1OutDir); err != nil {
		t.Fatalf("ckg migrate-v2 --graph: %v", err)
	}
	v2Path := filepath.Join(v1OutDir, "graph_v2.db")
	if !fileExists(v2Path) {
		t.Fatalf("expected migrated graph_v2.db at %s", v2Path)
	}

	assertV2EngineQueries(t, v2Path, true)

	// Without --force, overwriting an existing output must fail.
	err := runCLIArgs("migrate-v2", "--graph", v1OutDir)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected already-exists error without --force, got: %v", err)
	}

	// With --force, overwrite succeeds.
	if err := runCLIArgs("migrate-v2", "--graph", v1OutDir, "--force"); err != nil {
		t.Fatalf("ckg migrate-v2 --force: %v", err)
	}

	// --skip-reach leaves reach_index empty while preserving Locate & WorkspaceInfo.
	skipOut := filepath.Join(t.TempDir(), "skip_reach_v2.db")
	if err := runCLIArgs("migrate-v2", "--in", v1Path, "--out", skipOut, "--skip-reach"); err != nil {
		t.Fatalf("ckg migrate-v2 --skip-reach: %v", err)
	}
	assertV2EngineQueries(t, skipOut, false)
}
