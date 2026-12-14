package lspenrich

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestDedupSortEdges(t *testing.T) {
	in := []spi.EdgeSpec{
		// Dropped: empty src, empty dst, self-loop.
		{SrcSymbolID: "", DstSymbolID: "dst", KindID: model.EdgeCalls},
		{SrcSymbolID: "src", DstSymbolID: "", KindID: model.EdgeCalls},
		{SrcSymbolID: "same", DstSymbolID: "same", KindID: model.EdgeCalls},

		// Duplicate key with lower provenance first, higher provenance second -> keep higher.
		{
			SrcSymbolID:  "py:mod:b",
			DstSymbolID:  "py:mod:z",
			KindID:       model.EdgeCalls,
			Line:         12,
			Count:        0,
			Provenance:   spi.TierASTStructural,
			DispatchKind: "static",
		},
		{
			SrcSymbolID:  "py:mod:b",
			DstSymbolID:  "py:mod:z",
			KindID:       model.EdgeCalls,
			Line:         12,
			Count:        2,
			Provenance:   spi.TierStaticFlow,
			DispatchKind: "static",
		},
		// Duplicate key with lower provenance second -> keep earlier higher provenance.
		{
			SrcSymbolID:  "py:mod:a",
			DstSymbolID:  "py:mod:x",
			KindID:       model.EdgeCalls,
			Line:         5,
			Provenance:   spi.TierCompilerVerified,
			DispatchKind: "virtual",
		},
		{
			SrcSymbolID:  "py:mod:a",
			DstSymbolID:  "py:mod:x",
			KindID:       model.EdgeCalls,
			Line:         5,
			Provenance:   spi.TierASTStructural,
			DispatchKind: "virtual",
		},
		// Tie-breakers across DispatchKind, Line, DstSymbolID, KindID.
		{SrcSymbolID: "py:mod:a", DstSymbolID: "py:mod:x", KindID: model.EdgeCalls, Line: 5, DispatchKind: "cha"},
		{SrcSymbolID: "py:mod:a", DstSymbolID: "py:mod:x", KindID: model.EdgeCalls, Line: 3, DispatchKind: "virtual"},
		{SrcSymbolID: "py:mod:a", DstSymbolID: "py:mod:w", KindID: model.EdgeCalls, Line: 5, DispatchKind: "virtual"},
		{SrcSymbolID: "py:mod:a", DstSymbolID: "py:mod:y", KindID: model.EdgeImplements, Line: 1, DispatchKind: ""},
	}

	got := DedupSortEdges(in)
	if len(got) != 6 {
		t.Fatalf("DedupSortEdges len = %d, want 6: %+v", len(got), got)
	}

	// Verify normalized defaults on first element (KindID=EdgeImplements < EdgeCalls or sorted by KindID numeric order).
	for i, e := range got {
		if e.Count <= 0 {
			t.Errorf("got[%d].Count = %d, want >= 1", i, e.Count)
		}
		if e.Provenance == 0 {
			t.Errorf("got[%d].Provenance = 0, want default >= TierASTStructural", i)
		}
	}

	// Verify deterministic ordering by checking each adjacent pair.
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		less := prev.SrcSymbolID < cur.SrcSymbolID ||
			(prev.SrcSymbolID == cur.SrcSymbolID && prev.KindID < cur.KindID) ||
			(prev.SrcSymbolID == cur.SrcSymbolID && prev.KindID == cur.KindID && prev.DstSymbolID < cur.DstSymbolID) ||
			(prev.SrcSymbolID == cur.SrcSymbolID && prev.KindID == cur.KindID && prev.DstSymbolID == cur.DstSymbolID && prev.Line < cur.Line) ||
			(prev.SrcSymbolID == cur.SrcSymbolID && prev.KindID == cur.KindID && prev.DstSymbolID == cur.DstSymbolID && prev.Line == cur.Line && prev.DispatchKind < cur.DispatchKind)
		if !less {
			t.Fatalf("edges out of order at %d: %+v vs %+v", i, prev, cur)
		}
	}

	// Verify highest provenance kept for both duplicate pairs.
	foundB := false
	foundA := false
	for _, e := range got {
		if e.SrcSymbolID == "py:mod:b" && e.DstSymbolID == "py:mod:z" {
			foundB = true
			if e.Provenance != spi.TierStaticFlow || e.Count != 2 {
				t.Fatalf("py:mod:b edge = %+v, want TierStaticFlow & Count=2", e)
			}
		}
		if e.SrcSymbolID == "py:mod:a" && e.DstSymbolID == "py:mod:x" && e.Line == 5 && e.DispatchKind == "virtual" {
			foundA = true
			if e.Provenance != spi.TierCompilerVerified {
				t.Fatalf("py:mod:a edge = %+v, want TierCompilerVerified", e)
			}
		}
	}
	if !foundB || !foundA {
		t.Fatalf("missing expected deduplicated edges: foundB=%v foundA=%v", foundB, foundA)
	}
}

type stubEnricher struct {
	unit spi.SemanticUnit
	err  error
}

func (s stubEnricher) EnrichSemantic(context.Context, spi.BuildScope, []string) (spi.SemanticUnit, error) {
	return s.unit, s.err
}

func TestComputeTruth(t *testing.T) {
	ctx := context.Background()

	if _, err := ComputeTruth(ctx, nil, spi.BuildScope{}); err == nil {
		t.Fatal("ComputeTruth(nil) = nil err, want error")
	}
	wantErr := errors.New("boom")
	if _, err := ComputeTruth(ctx, stubEnricher{err: wantErr}, spi.BuildScope{}); !errors.Is(err, wantErr) {
		t.Fatalf("ComputeTruth(err) = %v, want %v", err, wantErr)
	}

	unit := spi.SemanticUnit{
		Symbols: []model.Symbol{
			{SymbolID: "py:mod:pkg", Kind: "module", Layer: model.LayerProduction, FilePath: "mod.py"},
			{SymbolID: "py:mod:caller", Kind: "callable", Layer: model.LayerProduction, FilePath: "mod.py", StartLine: 10, EndLine: 20},
			{SymbolID: "py:mod:callee", Kind: "callable", Layer: model.LayerProduction, FilePath: "mod.py", StartLine: 1, EndLine: 5},
			{SymbolID: "py:stdlib:print", Kind: "callable", Layer: model.LayerOutside, FilePath: ""},
		},
		Edges: []spi.EdgeSpec{
			{SrcSymbolID: "py:mod:caller", DstSymbolID: "py:mod:callee", KindID: model.EdgeCalls, Line: 12},
			{SrcSymbolID: "py:mod:caller", DstSymbolID: "py:stdlib:print", KindID: model.EdgeCalls, Line: 15},
			{SrcSymbolID: "py:mod:caller", DstSymbolID: "py:mod:callee", KindID: model.EdgeReferences, Line: 16},
		},
	}

	seq, err := ComputeTruth(ctx, stubEnricher{unit: unit}, spi.BuildScope{})
	if err != nil {
		t.Fatalf("ComputeTruth: %v", err)
	}
	got := slices.Collect(seq)

	want := []spi.TruthFact{
		{Kind: spi.TruthFactDecl, SymbolID: "py:mod:caller", DeclKind: "callable", FilePath: "mod.py", Line: 10, EndLine: 20, Layer: model.LayerProduction},
		{Kind: spi.TruthFactDecl, SymbolID: "py:mod:callee", DeclKind: "callable", FilePath: "mod.py", Line: 1, EndLine: 5, Layer: model.LayerProduction},
		{Kind: spi.TruthFactStaticCall, SymbolID: "py:mod:caller", TargetID: "py:mod:callee", FilePath: "mod.py", Line: 12, Layer: model.LayerProduction, EdgeKind: model.EdgeCalls},
		{Kind: spi.TruthFactOutsideCall, SymbolID: "py:mod:caller", TargetID: "py:stdlib:print", FilePath: "mod.py", Line: 15, Layer: model.LayerProduction, EdgeKind: model.EdgeCalls},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ComputeTruth() =\n%+v\nwant:\n%+v", got, want)
	}

	// Verify early yield stop works cleanly without panic.
	count := 0
	for range seq {
		count++
		if count == 2 {
			break
		}
	}
	if count != 2 {
		t.Fatalf("early stop count = %d, want 2", count)
	}
}
