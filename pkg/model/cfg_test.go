package model

import "testing"

func TestCFG_BlockHelpersAndEdges(t *testing.T) {
	var nilCFG *CFG
	if nilCFG.BlockByID(0) != nil {
		t.Fatal("nil CFG BlockByID should return nil")
	}
	if nilCFG.LiveBlocks() != nil {
		t.Fatal("nil CFG LiveBlocks should return nil")
	}

	c := &CFG{
		Language: "go",
		FuncName: "Demo",
		Blocks: []*Block{
			{ID: 0, Live: true},
			{ID: 1, Live: false},
			{ID: 2, Live: true, IsExit: true},
		},
		Entry: 0,
		Exit:  2,
	}

	if c.BlockByID(-1) != nil || c.BlockByID(3) != nil {
		t.Fatal("out-of-range BlockByID should return nil")
	}
	if got := c.BlockByID(1); got == nil || got.ID != 1 {
		t.Fatalf("BlockByID(1) = %+v", got)
	}

	live := c.LiveBlocks()
	if len(live) != 2 || live[0].ID != 0 || live[1].ID != 2 {
		t.Fatalf("LiveBlocks() = %+v", live)
	}

	c.AddEdge(0, 2)
	c.AddEdge(0, 2) // duplicate must be ignored
	c.AddEdge(0, 99)
	if len(c.Blocks[0].Succs) != 1 || c.Blocks[0].Succs[0] != 2 {
		t.Fatalf("unexpected Succs: %v", c.Blocks[0].Succs)
	}
	if len(c.Blocks[2].Preds) != 1 || c.Blocks[2].Preds[0] != 0 {
		t.Fatalf("unexpected Preds: %v", c.Blocks[2].Preds)
	}
}

func TestDefUseResult_Lookups(t *testing.T) {
	var nilRes *DefUseResult
	if nilRes.DefsAtBlockIn(0, "x") != nil {
		t.Fatal("nil DefUseResult DefsAtBlockIn should return nil")
	}
	if nilRes.DefsForUse(0, 0, "x") != nil {
		t.Fatal("nil DefUseResult DefsForUse should return nil")
	}

	d0 := Def{ID: 0, Var: "x", BlockID: 0, StmtIdx: 0, Line: 1}
	d1 := Def{ID: 1, Var: "y", BlockID: 0, StmtIdx: 1, Line: 2}
	u := Use{Var: "x", BlockID: 1, StmtIdx: 0, Line: 3}

	res := &DefUseResult{
		Defs: []Def{d0, d1},
		BlockIn: map[int]map[int]bool{
			1: {0: true, 1: true},
		},
		UseToDefs: map[Use][]Def{
			u: {d0},
		},
	}

	inX := res.DefsAtBlockIn(1, "x")
	if len(inX) != 1 || inX[0] != d0 {
		t.Fatalf("DefsAtBlockIn = %+v, want [%+v]", inX, d0)
	}
	useX := res.DefsForUse(1, 0, "x")
	if len(useX) != 1 || useX[0] != d0 {
		t.Fatalf("DefsForUse = %+v, want [%+v]", useX, d0)
	}
}
