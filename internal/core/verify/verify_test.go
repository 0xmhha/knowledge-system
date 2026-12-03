package verify_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	gofrontend "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func copyDir(t *testing.T, src, dst string) {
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
		t.Fatalf("copyDir %s -> %s: %v", src, dst, err)
	}
}

func newRegistry() *spi.Registry {
	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(goscope.NewExtractor())
	reg.RegisterFrontend(gofrontend.NewFrontend())
	reg.RegisterVerifier(gofrontend.NewVerifier())
	return reg
}

func openMigratedStore(t *testing.T, path string) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("migrate sqlite %s: %v", path, err)
	}
	return st
}

func TestVerifyGeneration_GoGolden(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	store := openMigratedStore(t, filepath.Join(t.TempDir(), "verify.db"))
	reg := newRegistry()
	ext := goscope.NewExtractor()
	scope, err := ext.Extract(ctx, root, spi.ScopeOptions{Env: map[string]string{"CGO_ENABLED": "1"}})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	vrep, err := verify.VerifyGeneration(ctx, store, rep.ViewGen, scope, gofrontend.NewVerifier())
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	t.Logf("VerifyGeneration: decls=%d/%d calls=%d/%d recall=%.4f misresolved=%d",
		vrep.DeclsMatched, vrep.DeclsTruth, vrep.StaticCallsMatched, vrep.StaticCallsTruth, vrep.CallRecall, vrep.Misresolved)

	if len(vrep.MissingDecls) > 0 {
		t.Fatalf("MissingDecls (%d): %v", len(vrep.MissingDecls), vrep.MissingDecls)
	}
	if vrep.CallRecall < 0.999 {
		t.Fatalf("CallRecall %.4f < 0.999; missing=%v", vrep.CallRecall, vrep.MissingCalls)
	}
	if vrep.Misresolved != 0 {
		t.Fatalf("Misresolved = %d: %v", vrep.Misresolved, vrep.MisresolvedCalls)
	}
}

// TestCompareCold_IncrementalEqualsCold implements the GT-XL-07 gate ensuring
// that body edit, new function + caller edit, file rename, and file deletion
// produce canonical graphs identical to a fresh cold build (TotalDiff == 0).
func TestCompareCold_IncrementalEqualsCold(t *testing.T) {
	ctx := context.Background()
	srcRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	workRoot := filepath.Join(t.TempDir(), "repo")
	copyDir(t, srcRoot, workRoot)

	reg := newRegistry()
	ext := goscope.NewExtractor()
	scopeOpts := spi.ScopeOptions{Env: map[string]string{"CGO_ENABLED": "1"}}

	incStore := openMigratedStore(t, filepath.Join(t.TempDir(), "inc.db"))
	incOrch := merge.NewOrchestrator(incStore, reg)

	scope0, err := ext.Extract(ctx, workRoot, scopeOpts)
	if err != nil {
		t.Fatalf("Extract initial: %v", err)
	}
	cold0, err := incOrch.BuildCold(ctx, scope0)
	if err != nil {
		t.Fatalf("BuildCold initial: %v", err)
	}
	curGen := cold0.ViewGen

	assertCompareColdZero := func(scenario string) {
		t.Helper()
		scope, err := ext.Extract(ctx, workRoot, scopeOpts)
		if err != nil {
			t.Fatalf("%s: Extract: %v", scenario, err)
		}
		incRep, err := incOrch.BuildIncremental(ctx, scope, curGen)
		if err != nil {
			t.Fatalf("%s: BuildIncremental: %v", scenario, err)
		}
		if incRep.Route != "incremental" {
			t.Fatalf("%s: expected route=incremental, got %q", scenario, incRep.Route)
		}
		curGen = incRep.ViewGen

		coldStore := openMigratedStore(t, filepath.Join(t.TempDir(), "cold_"+scenario+".db"))
		coldOrch := merge.NewOrchestrator(coldStore, reg)
		coldRep, err := coldOrch.BuildCold(ctx, scope)
		if err != nil {
			t.Fatalf("%s: BuildCold: %v", scenario, err)
		}

		diff, err := verify.CompareCold(incStore, incRep.ViewGen, coldStore, coldRep.ViewGen)
		if err != nil {
			t.Fatalf("%s: CompareCold: %v", scenario, err)
		}
		t.Logf("GT-XL-07 [%s]: inc=%v cold=%v TotalDiff=%d (missingSym=%d extraSym=%d missingEdge=%d extraEdge=%d)",
			scenario, incRep.Duration, coldRep.Duration, diff.TotalDiff,
			len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))

		if diff.TotalDiff != 0 {
			t.Fatalf("%s: CompareCold TotalDiff=%d != 0\nmissingSyms=%v\nextraSyms=%v\nmissingEdges=%v\nextraEdges=%v",
				scenario, diff.TotalDiff, diff.MissingSymbols, diff.ExtraSymbols, diff.MissingEdges, diff.ExtraEdges)
		}
	}

	// (a) Body edit in pkg/concur/ledger.go.
	ledgerPath := filepath.Join(workRoot, "pkg", "concur", "ledger.go")
	ledgerRaw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger.go: %v", err)
	}
	bodyEdited := strings.Replace(string(ledgerRaw), "l.balance += amt", "l.balance += amt + 1", 1)
	if bodyEdited == string(ledgerRaw) {
		t.Fatalf("body edit did not apply")
	}
	if err := os.WriteFile(ledgerPath, []byte(bodyEdited), 0o644); err != nil {
		t.Fatalf("write ledger.go: %v", err)
	}
	assertCompareColdZero("body_edit")

	// (b) New function in pkg/concur/ledger.go + caller edit in cmd/app/main.go.
	ledgerWithNewFunc := bodyEdited + "\n// AuditBalance returns a snapshot of the ledger balance.\nfunc (l *Ledger) AuditBalance() int64 {\n\treturn l.Reconcile()\n}\n"
	if err := os.WriteFile(ledgerPath, []byte(ledgerWithNewFunc), 0o644); err != nil {
		t.Fatalf("write ledger.go with new func: %v", err)
	}
	mainPath := filepath.Join(workRoot, "cmd", "app", "main.go")
	mainRaw, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	mainEdited := strings.Replace(string(mainRaw), "_ = ledger.Reconcile()", "_ = ledger.Reconcile()\n\t_ = ledger.AuditBalance()", 1)
	if mainEdited == string(mainRaw) {
		t.Fatalf("main.go caller edit did not apply")
	}
	if err := os.WriteFile(mainPath, []byte(mainEdited), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	assertCompareColdZero("new_func_and_caller")

	// (c) File rename: pkg/disambig/metrics/registry.go -> metrics_registry.go.
	oldReg := filepath.Join(workRoot, "pkg", "disambig", "metrics", "registry.go")
	newReg := filepath.Join(workRoot, "pkg", "disambig", "metrics", "metrics_registry.go")
	if err := os.Rename(oldReg, newReg); err != nil {
		t.Fatalf("rename registry.go: %v", err)
	}
	assertCompareColdZero("file_rename")

	// (d) File deletion: pkg/disambig/metrics/init_registry.go.
	delPath := filepath.Join(workRoot, "pkg", "disambig", "metrics", "init_registry.go")
	if err := os.Remove(delPath); err != nil {
		t.Fatalf("remove init_registry.go: %v", err)
	}
	assertCompareColdZero("file_delete")
}

// TestCoreHasZeroFrontendImports enforces the Hexagonal Core architectural
// boundary: no package under internal/core/... may directly or transitively
// import internal/frontends/..., internal/scope/..., or internal/graph/parse/...
func TestCoreHasZeroFrontendImports(t *testing.T) {
	modRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("abs module root: %v", err)
	}
	cmd := exec.Command("go", "list", "-json", "./internal/core/...")
	cmd.Dir = modRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -json ./internal/core/... failed (%s): %v", stderr.String(), err)
	}

	directForbidden := []string{
		"github.com/0xmhha/knowledge-system/internal/frontends",
		"github.com/0xmhha/knowledge-system/internal/frontends/",
		"github.com/0xmhha/knowledge-system/internal/scope",
		"github.com/0xmhha/knowledge-system/internal/scope/",
		"github.com/0xmhha/knowledge-system/internal/graph/parse",
		"github.com/0xmhha/knowledge-system/internal/graph/parse/",
	}
	transitiveForbidden := []string{
		"github.com/0xmhha/knowledge-system/internal/frontends",
		"github.com/0xmhha/knowledge-system/internal/frontends/",
		"github.com/0xmhha/knowledge-system/internal/scope",
		"github.com/0xmhha/knowledge-system/internal/scope/",
		"github.com/0xmhha/knowledge-system/internal/graph/parse/",
	}

	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	pkgCount := 0
	for {
		var pkg struct {
			ImportPath string   `json:"ImportPath"`
			Imports    []string `json:"Imports"`
			Deps       []string `json:"Deps"`
		}
		if err := dec.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode go list json: %v", err)
		}
		pkgCount++
		checkList := func(kind string, list, forbidden []string) {
			for _, dep := range list {
				for _, prefix := range forbidden {
					if strings.HasSuffix(prefix, "/") {
						if strings.HasPrefix(dep, prefix) {
							t.Fatalf("ARCHITECTURE VIOLATION: core package %s (%s) imports forbidden package %s", pkg.ImportPath, kind, dep)
						}
					} else if dep == prefix {
						t.Fatalf("ARCHITECTURE VIOLATION: core package %s (%s) imports forbidden package %s", pkg.ImportPath, kind, dep)
					}
				}
			}
		}
		checkList("direct", pkg.Imports, directForbidden)
		checkList("transitive", pkg.Deps, transitiveForbidden)
		t.Logf("boundary ok: %s (%d direct, %d transitive deps)", pkg.ImportPath, len(pkg.Imports), len(pkg.Deps))
	}
	if pkgCount == 0 {
		t.Fatalf("go list returned 0 packages under ./internal/core/...")
	}
}
