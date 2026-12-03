package cfg

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestBuildGoCFG_BranchLoopDeferEarlyReturn(t *testing.T) {
	src := `package demo

func Compute(items []int, flag bool) int {
	total := 0
	if flag {
		total = 10
		return total
	}
	defer finalize()
	for _, v := range items {
		total += v
	}
	return total
}

func finalize() {}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "demo.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Compute" {
			fn = fd
			break
		}
	}
	if fn == nil {
		t.Fatal("Compute function not found")
	}

	c := BuildGoCFG(fset, fn)
	if c.Language != "go" || c.FuncName != "Compute" {
		t.Fatalf("unexpected header: lang=%q func=%q", c.Language, c.FuncName)
	}
	if len(c.Blocks) < 5 {
		t.Fatalf("expected >= 5 blocks (branch + loop + exit), got %d", len(c.Blocks))
	}

	var hasDefer, hasReturn, hasExitPred bool
	var returnCount int
	for _, b := range c.Blocks {
		if !b.Live {
			continue
		}
		if b.Returns {
			returnCount++
			hasReturn = true
		}
		for _, st := range b.Stmts {
			if st.HasDefer {
				hasDefer = true
			}
		}
	}
	exitBlk := c.BlockByID(c.Exit)
	if exitBlk == nil || !exitBlk.IsExit {
		t.Fatalf("missing valid Exit block: %+v", exitBlk)
	}
	if len(exitBlk.Preds) >= 2 {
		hasExitPred = true
	}

	if !hasDefer {
		t.Fatal("expected at least one statement with HasDefer=true")
	}
	if !hasReturn || returnCount < 2 {
		t.Fatalf("expected >= 2 returning blocks, got %d", returnCount)
	}
	if !hasExitPred {
		t.Fatalf("expected Exit block to have >= 2 predecessors, got %v", exitBlk.Preds)
	}
}

func TestBuildGoCFGFromSource_StartLineOffset(t *testing.T) {
	snippet := `func Check(x int) int {
	y := x + 1
	if y > 10 {
		return y
	}
	return 0
}`
	c, err := BuildGoCFGFromSource([]byte(snippet), 100)
	if err != nil {
		t.Fatalf("BuildGoCFGFromSource: %v", err)
	}
	if c.FuncName != "Check" {
		t.Fatalf("FuncName = %q, want Check", c.FuncName)
	}
	entry := c.BlockByID(c.Entry)
	if entry == nil || entry.StartLine != 100 {
		t.Fatalf("entry.StartLine = %d, want 100", entry.StartLine)
	}
	foundReturn103 := false
	for _, b := range c.Blocks {
		if b.Returns && b.StartLine >= 103 && b.StartLine <= 105 {
			foundReturn103 = true
		}
	}
	if !foundReturn103 {
		t.Fatal("expected return block line numbers shifted into [103, 105]")
	}
}

func TestReachingDefs_DiamondAndKillAndLoop(t *testing.T) {
	src := `func Flow(cond bool, items []int) int {
	x := 1
	x = 2
	y := x
	if cond {
		y = 10
	} else {
		y = 20
	}
	sum := y
	for _, v := range items {
		sum = sum + v
	}
	return sum
}`
	c, err := BuildGoCFGFromSource([]byte(src), 1)
	if err != nil {
		t.Fatalf("BuildGoCFGFromSource: %v", err)
	}
	du := ReachingDefs(c)
	if du.Iterations == 0 {
		t.Fatal("expected ReachingDefs iterations > 0")
	}

	// Verify intra-block kill: `y := x` (line 4) should ONLY see `x = 2` (line 3), NOT `x := 1` (line 2).
	var foundYUse bool
	for u, defs := range du.UseToDefs {
		if u.Var == "x" && u.Line == 4 {
			foundYUse = true
			if len(defs) != 1 || defs[0].Line != 3 {
				t.Fatalf("at line 4 use of x: got defs %+v, want single def at line 3", defs)
			}
		}
	}
	if !foundYUse {
		t.Fatal("expected def-use entry for x at line 4")
	}

	// Verify diamond join: `sum := y` (line 10) should see BOTH `y = 10` (line 6) AND `y = 20` (line 8).
	var foundSumUse bool
	for u, defs := range du.UseToDefs {
		if u.Var == "y" && u.Line == 10 {
			foundSumUse = true
			lines := map[int]bool{}
			for _, d := range defs {
				lines[d.Line] = true
			}
			if !lines[6] || !lines[8] || len(lines) != 2 {
				t.Fatalf("at line 10 use of y: got def lines %v, want {6, 8}", lines)
			}
		}
	}
	if !foundSumUse {
		t.Fatal("expected def-use entry for y at line 10")
	}

	// Verify loop back-edge: `return sum` (line 14) should see BOTH `sum := y` (line 10)
	// and `sum = sum + v` (line 12).
	var foundRetUse bool
	for u, defs := range du.UseToDefs {
		if u.Var == "sum" && u.Line == 14 {
			foundRetUse = true
			lines := map[int]bool{}
			for _, d := range defs {
				lines[d.Line] = true
			}
			if !lines[10] || !lines[12] {
				t.Fatalf("at return sum (line 14): got def lines %v, want both 10 and 12", lines)
			}
		}
	}
	if !foundRetUse {
		t.Fatal("expected def-use entry for sum at line 14")
	}
}

func TestPostdominatorsAndHasPathWithout_EarlyReturnLeak(t *testing.T) {
	leakySrc := `func Leaky(ok1, ok2 bool) int {
	res := openRes()
	if !ok1 {
		return -1
	}
	if !ok2 {
		return -2
	}
	defer closeRes(res)
	return 0
}`
	c, err := BuildGoCFGFromSource([]byte(leakySrc), 1)
	if err != nil {
		t.Fatalf("BuildGoCFGFromSource leaky: %v", err)
	}
	pdom := Postdominators(c)

	var acqBlock, deferBlock int = -1, -1
	for _, b := range c.Blocks {
		for _, st := range b.Stmts {
			for _, call := range st.Calls {
				if call == "openRes" {
					acqBlock = b.ID
				}
			}
			if st.HasDefer {
				deferBlock = b.ID
			}
		}
	}
	if acqBlock < 0 || deferBlock < 0 {
		t.Fatalf("missing acqBlock (%d) or deferBlock (%d)", acqBlock, deferBlock)
	}
	if pdom[acqBlock][deferBlock] {
		t.Fatalf("expected deferBlock %d NOT to postdominate acqBlock %d", deferBlock, acqBlock)
	}
	hasLeakPath := HasPathWithout(c, acqBlock,
		func(b *Block) bool { return b.ID == deferBlock },
		func(b *Block) bool { return b.Returns },
	)
	if !hasLeakPath {
		t.Fatal("expected HasPathWithout to find early return path bypassing deferBlock")
	}

	cleanSrc := `func Clean(ok1 bool) int {
	res := openRes()
	defer closeRes(res)
	if !ok1 {
		return -1
	}
	return 0
}`
	c2, err := BuildGoCFGFromSource([]byte(cleanSrc), 1)
	if err != nil {
		t.Fatalf("BuildGoCFGFromSource clean: %v", err)
	}
	pdom2 := Postdominators(c2)
	var acq2, defer2 int = -1, -1
	for _, b := range c2.Blocks {
		for _, st := range b.Stmts {
			for _, call := range st.Calls {
				if call == "openRes" {
					acq2 = b.ID
				}
			}
			if st.HasDefer {
				defer2 = b.ID
			}
		}
	}
	if acq2 != defer2 && !pdom2[acq2][defer2] {
		t.Fatalf("expected defer2 (%d) to postdominate acq2 (%d)", defer2, acq2)
	}
	if HasPathWithout(c2, acq2, func(b *Block) bool { return b.ID == defer2 }, func(b *Block) bool { return b.Returns }) {
		t.Fatal("clean function should have NO path bypassing defer2")
	}
}

func TestBuildStructuralCFG_MultiLanguage(t *testing.T) {
	cases := []struct {
		lang string
		src  string
	}{
		{
			lang: "python",
			src: `def process(items, flag):
    total = 0
    if flag:
        return -1
    for x in items:
        total += x
    return total
`,
		},
		{
			lang: "typescript",
			src: `function process(items: number[], flag: boolean): number {
  let total = 0;
  if (flag) {
    return -1;
  }
  for (const x of items) {
    total = total + x;
  }
  return total;
}`,
		},
		{
			lang: "rust",
			src: `fn process(items: &[i64], flag: bool) -> i64 {
    let mut total = 0;
    if flag {
        return -1;
    }
    for x in items {
        total += x;
    }
    return total;
}`,
		},
		{
			lang: "c",
			src: `int process(int n, int flag) {
    int total = 0;
    if (flag) {
        return -1;
    }
    for (int i = 0; i < n; i++) {
        total += i;
    }
    return total;
}`,
		},
		{
			lang: "cpp",
			src: `int process(int n, bool flag) {
    std::lock_guard<std::mutex> g(mu);
    int total = 0;
    if (flag) {
        return -1;
    }
    while (n > 0) {
        total += n;
        n = n - 1;
    }
    return total;
}`,
		},
		{
			lang: "java",
			src: `int process(int[] items, boolean flag) {
    int total = 0;
    if (flag) {
        return -1;
    }
    for (int x : items) {
        total += x;
    }
    return total;
}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			c, err := BuildStructuralCFG(tc.lang, []byte(tc.src), 10)
			if err != nil {
				t.Fatalf("BuildStructuralCFG(%s): %v", tc.lang, err)
			}
			if len(c.LiveBlocks()) < 4 {
				t.Fatalf("%s: expected >= 4 live blocks, got %d", tc.lang, len(c.LiveBlocks()))
			}
			exitBlk := c.BlockByID(c.Exit)
			if exitBlk == nil || len(exitBlk.Preds) < 2 {
				t.Fatalf("%s: expected Exit block to have >= 2 preds, got %+v", tc.lang, exitBlk)
			}
			du := ReachingDefs(c)
			if len(du.Defs) == 0 {
				t.Fatalf("%s: expected ReachingDefs to extract definitions", tc.lang)
			}
			pdom := Postdominators(c)
			if len(pdom) == 0 {
				t.Fatalf("%s: expected non-empty Postdominators", tc.lang)
			}
		})
	}
}
