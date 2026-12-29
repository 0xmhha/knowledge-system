package cks_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/retrieval/router"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

func TestBackendParity_SQLiteVsMemory_RouterAndLocate(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	goMod := "module example.com/paritydemo\n\ngo 1.24\n"
	goSrc := `package paritydemo

// HandlePayment processes an incoming payment request.
func HandlePayment(amount int) error {
	return verifyAmount(amount)
}

func verifyAmount(amount int) error {
	if amount <= 0 {
		return nil
	}
	return nil
}
`
	if err := os.WriteFile(filepath.Join(srcRoot, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "payment.go"), []byte(goSrc), 0o600); err != nil {
		t.Fatalf("write payment.go: %v", err)
	}

	sqlEng, err := cks.Open(ctx, cks.Config{
		Mode:            cks.ModeHybrid,
		DBPath:          filepath.Join(t.TempDir(), "parity.db"),
		EmbedderBackend: "hash",
	})
	if err != nil {
		t.Fatalf("cks.Open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlEng.Close() })

	mem := memory.New()
	t.Cleanup(func() { _ = mem.Close() })
	memEng, err := cks.Open(ctx, cks.Config{
		Mode:            cks.ModeHybrid,
		GraphStore:      mem.Graph(),
		VectorStore:     mem.Vector(),
		GovernanceStore: mem.Governance(),
		OntologyStore:   mem.Ontology(),
		EmbedderBackend: "hash",
	})
	if err != nil {
		t.Fatalf("cks.Open memory: %v", err)
	}
	t.Cleanup(func() { _ = memEng.Close() })

	if sqlEng.OntologyStore() == nil || memEng.OntologyStore() == nil {
		t.Fatalf("expected non-nil OntologyStore on both sqlite and memory engines")
	}

	sqlBuild, err := sqlEng.Build(ctx, cks.BuildOptions{SrcRoot: srcRoot})
	if err != nil {
		t.Fatalf("sqlite Build: %v", err)
	}
	memBuild, err := memEng.Build(ctx, cks.BuildOptions{SrcRoot: srcRoot})
	if err != nil {
		t.Fatalf("memory Build: %v", err)
	}
	if sqlBuild.GraphReport.Symbols != memBuild.GraphReport.Symbols || sqlBuild.GraphReport.Edges != memBuild.GraphReport.Edges {
		t.Fatalf("build parity mismatch: sqlite=(syms=%d,edges=%d) memory=(syms=%d,edges=%d)",
			sqlBuild.GraphReport.Symbols, sqlBuild.GraphReport.Edges,
			memBuild.GraphReport.Symbols, memBuild.GraphReport.Edges)
	}

	// Exact auto-routed lookup parity.
	sqlLoc, err := sqlEng.Locate(ctx, cks.LocateRequest{Query: "HandlePayment"})
	if err != nil {
		t.Fatalf("sqlite Locate exact: %v", err)
	}
	memLoc, err := memEng.Locate(ctx, cks.LocateRequest{Query: "HandlePayment"})
	if err != nil {
		t.Fatalf("memory Locate exact: %v", err)
	}
	if sqlLoc.QueryKind != router.KindExact || memLoc.QueryKind != router.KindExact {
		t.Fatalf("expected router.KindExact, got sqlite=%s memory=%s", sqlLoc.QueryKind, memLoc.QueryKind)
	}
	if len(sqlLoc.Symbols) == 0 || len(memLoc.Symbols) == 0 || sqlLoc.Symbols[0].SymbolID != memLoc.Symbols[0].SymbolID {
		t.Fatalf("exact locate parity mismatch: sqlite=%+v memory=%+v", sqlLoc.Symbols, memLoc.Symbols)
	}

	// Auto-detected regex lookup routed via shared pkg/retrieval/router.
	sqlRegex, err := sqlEng.Locate(ctx, cks.LocateRequest{Query: `verifyAmount\(`})
	if err != nil {
		t.Fatalf("sqlite Locate auto-regex: %v", err)
	}
	memRegex, err := memEng.Locate(ctx, cks.LocateRequest{Query: `verifyAmount\(`})
	if err != nil {
		t.Fatalf("memory Locate auto-regex: %v", err)
	}
	if sqlRegex.QueryKind != router.KindRegex || memRegex.QueryKind != router.KindRegex {
		t.Fatalf("expected router.KindRegex, got sqlite=%s memory=%s", sqlRegex.QueryKind, memRegex.QueryKind)
	}
	if len(sqlRegex.RegexHits) == 0 || len(memRegex.RegexHits) == 0 || len(sqlRegex.RegexHits) != len(memRegex.RegexHits) {
		t.Fatalf("auto-regex locate parity mismatch: sqlite=%d memory=%d", len(sqlRegex.RegexHits), len(memRegex.RegexHits))
	}

	// Flow + Impact parity using resolved canonical SymbolIDs.
	verifyLoc, err := sqlEng.Locate(ctx, cks.LocateRequest{Query: "verifyAmount", Mode: cks.LocateExact})
	if err != nil || len(verifyLoc.Symbols) == 0 {
		t.Fatalf("resolve verifyAmount symbol: syms=%d err=%v", len(verifyLoc.Symbols), err)
	}
	srcSymID := sqlLoc.Symbols[0].SymbolID
	dstSymID := verifyLoc.Symbols[0].SymbolID

	sqlFlow, err := sqlEng.Flow(ctx, srcSymID, dstSymID, 3)
	if err != nil {
		t.Fatalf("sqlite Flow: %v", err)
	}
	memFlow, err := memEng.Flow(ctx, srcSymID, dstSymID, 3)
	if err != nil {
		t.Fatalf("memory Flow: %v", err)
	}
	if !sqlFlow.Found || !memFlow.Found || len(sqlFlow.Symbols) != len(memFlow.Symbols) {
		t.Fatalf("flow parity mismatch: sqlite=(found=%v,syms=%d) memory=(found=%v,syms=%d)",
			sqlFlow.Found, len(sqlFlow.Symbols), memFlow.Found, len(memFlow.Symbols))
	}

	sqlImp, err := sqlEng.Impact(ctx, dstSymID, 3)
	if err != nil {
		t.Fatalf("sqlite Impact: %v", err)
	}
	memImp, err := memEng.Impact(ctx, dstSymID, 3)
	if err != nil {
		t.Fatalf("memory Impact: %v", err)
	}
	if len(sqlImp.Impacted) == 0 || len(sqlImp.Impacted) != len(memImp.Impacted) {
		t.Fatalf("impact parity mismatch: sqlite=%d memory=%d", len(sqlImp.Impacted), len(memImp.Impacted))
	}
}
