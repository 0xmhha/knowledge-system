package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makePackageWithLines(pkgName string, lines int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n", pkgName)
	for i := 1; i < lines; i++ {
		fmt.Fprintf(&sb, "var V%d = %d\n", i, i)
	}
	return sb.String()
}

func makeFuncWithLines(name string, totalLines int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "func %s() int {\n", name)
	sb.WriteString("\tx := 0\n")
	for i := 0; i < totalLines-4; i++ {
		sb.WriteString("\tx++\n")
	}
	sb.WriteString("\treturn x\n")
	sb.WriteString("}\n")
	return sb.String()
}

func makeFuncWithBranches(name string, ifCount int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "func %s(n int) int {\n", name)
	sb.WriteString("\tx := 0\n")
	for i := 0; i < ifCount; i++ {
		fmt.Fprintf(&sb, "\tif n == %d { x++ }\n", i)
	}
	sb.WriteString("\treturn x\n")
	sb.WriteString("}\n")
	return sb.String()
}

func TestAF06_InternalPackageRatchet(t *testing.T) {
	t.Run("unbaselined internal package at 4500 LOC passes and at 4501 LOC fails", func(t *testing.T) {
		okRoot := t.TempDir()
		writeModuleFiles(t, okRoot, map[string]string{
			"go.mod":            "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/ok/ok.go": makePackageWithLines("ok", defaultMaxPkgLOC),
		})
		okRep, err := Run(Config{RootDir: okRoot, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run ok: %v", err)
		}
		assertNoRule(t, okRep, "AF-06")

		failRoot := t.TempDir()
		writeModuleFiles(t, failRoot, map[string]string{
			"go.mod":              "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/foo/foo.go": makePackageWithLines("foo", defaultMaxPkgLOC+1),
		})
		failRepOff, err := Run(Config{RootDir: failRoot, CheckMetrics: false})
		if err != nil {
			t.Fatalf("Run failOff: %v", err)
		}
		assertNoRule(t, failRepOff, "AF-06")

		failRep, err := Run(Config{RootDir: failRoot, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run fail: %v", err)
		}
		assertHasRule(t, failRep, "AF-06")
	})

	t.Run("unbaselined internal package exceeding 15 fan-out fails", func(t *testing.T) {
		root := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/testmod\n\ngo 1.25.0\n",
		}
		var imp strings.Builder
		imp.WriteString("package hub\n\nimport (\n")
		for i := 0; i < defaultMaxPkgFanOut+1; i++ {
			dep := fmt.Sprintf("pkg/d%02d", i)
			files[dep+"/d.go"] = fmt.Sprintf("package d%02d\n", i)
			fmt.Fprintf(&imp, "\t_ \"example.com/testmod/%s\"\n", dep)
		}
		imp.WriteString(")\n")
		files["internal/hub/hub.go"] = imp.String()
		writeModuleFiles(t, root, files)

		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})

	t.Run("baselined internal package respects ratchet ceiling and fails on growth", func(t *testing.T) {
		baseline := `{"internal_packages": {"internal/legacy": {"max_loc": 4600}}}`

		okRoot := t.TempDir()
		writeModuleFiles(t, okRoot, map[string]string{
			"go.mod":                             "module example.com/testmod\n\ngo 1.25.0\n",
			"cmd/archlint/ratchet_baseline.json": baseline,
			"internal/legacy/legacy.go":          makePackageWithLines("legacy", 4600),
		})
		okRep, err := Run(Config{RootDir: okRoot, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run at ceiling: %v", err)
		}
		assertNoRule(t, okRep, "AF-06")

		growRoot := t.TempDir()
		writeModuleFiles(t, growRoot, map[string]string{
			"go.mod":                             "module example.com/testmod\n\ngo 1.25.0\n",
			"cmd/archlint/ratchet_baseline.json": baseline,
			"internal/legacy/legacy.go":          makePackageWithLines("legacy", 4601),
		})
		growRep, err := Run(Config{RootDir: growRoot, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run above ceiling: %v", err)
		}
		assertHasRule(t, growRep, "AF-06")
	})
}

func TestAF06_PkgRemainsStrictlyZeroExemption(t *testing.T) {
	if len(af06TransitionalPackages) != 0 ||
		len(af01TransitionalEdges) != 0 ||
		len(af02TransitionalEdges) != 0 ||
		len(af04TransitionalEdges) != 0 {
		t.Fatalf("transitional baselines must remain empty")
	}

	t.Run("pkg exceeding 4500 LOC fails in default and strict modes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":         "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/big/big.go": makePackageWithLines("big", defaultMaxPkgLOC+1),
		})
		for _, strict := range []bool{false, true} {
			rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: strict})
			if err != nil {
				t.Fatalf("Run strict=%v: %v", strict, err)
			}
			assertHasRule(t, rep, "AF-06")
		}
	})

	t.Run("pkg exceeding 15 fan-out fails", func(t *testing.T) {
		root := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/testmod\n\ngo 1.25.0\n",
		}
		var imp strings.Builder
		imp.WriteString("package coupled\n\nimport (\n")
		for i := 0; i < defaultMaxPkgFanOut+1; i++ {
			dep := fmt.Sprintf("pkg/p%02d", i)
			files[dep+"/p.go"] = fmt.Sprintf("package p%02d\n", i)
			fmt.Fprintf(&imp, "\t_ \"example.com/testmod/%s\"\n", dep)
		}
		imp.WriteString(")\n")
		files["pkg/coupled/c.go"] = imp.String()
		writeModuleFiles(t, root, files)

		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})

	t.Run("pkg cannot be exempted via internal_packages ratchet", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                             "module example.com/testmod\n\ngo 1.25.0\n",
			"cmd/archlint/ratchet_baseline.json": `{"internal_packages": {"pkg/big": {"max_loc": 5000}}}`,
			"pkg/big/big.go":                     makePackageWithLines("big", 4600),
		})
		if _, err := Run(Config{RootDir: root, CheckMetrics: true}); err == nil {
			t.Fatal("expected error when pkg/* is placed in internal_packages ratchet")
		}

		// Defense in depth: even if checkAF06Packages is handed a pkg/* key directly, pkg/* ignores it.
		violations := checkAF06Packages(
			[]loadedPkg{{relPath: "pkg/big", loc: 4600, fanOut: 1}},
			Config{CheckMetrics: true, MaxPkgLOC: defaultMaxPkgLOC, MaxPkgFanOut: defaultMaxPkgFanOut},
			map[string]pkgRatchetCeiling{"pkg/big": {MaxLOC: 5000, MaxFanOut: 50}},
		)
		if len(violations) == 0 || violations[0].RuleID != "AF-06" {
			t.Fatalf("expected AF-06 violation for pkg/big regardless of ceiling map, got %+v", violations)
		}
	})
}

func TestAF06_FunctionLengthAndComplexity(t *testing.T) {
	t.Run("function length boundary 150 passes and 151 fails across pkg, internal, cmd", func(t *testing.T) {
		for _, target := range []struct {
			pkg  string
			file string
		}{
			{pkg: "a", file: "pkg/a/a.go"},
			{pkg: "b", file: "internal/b/b.go"},
			{pkg: "main", file: "cmd/c/c.go"},
		} {
			okRoot := t.TempDir()
			writeModuleFiles(t, okRoot, map[string]string{
				"go.mod":    "module example.com/testmod\n\ngo 1.25.0\n",
				target.file: fmt.Sprintf("package %s\n\n%s", target.pkg, makeFuncWithLines("atLimit", defaultMaxFuncLines)),
			})
			okRep, err := Run(Config{RootDir: okRoot, CheckMetrics: true})
			if err != nil {
				t.Fatalf("Run ok (%s): %v", target.file, err)
			}
			assertNoRule(t, okRep, "AF-06")

			failRoot := t.TempDir()
			writeModuleFiles(t, failRoot, map[string]string{
				"go.mod":    "module example.com/testmod\n\ngo 1.25.0\n",
				target.file: fmt.Sprintf("package %s\n\n%s", target.pkg, makeFuncWithLines("tooLong", defaultMaxFuncLines+1)),
			})
			failRepOff, err := Run(Config{RootDir: failRoot, CheckMetrics: false})
			if err != nil {
				t.Fatalf("Run failOff (%s): %v", target.file, err)
			}
			assertNoRule(t, failRepOff, "AF-06")

			failRep, err := Run(Config{RootDir: failRoot, CheckMetrics: true})
			if err != nil {
				t.Fatalf("Run fail (%s): %v", target.file, err)
			}
			assertHasRule(t, failRep, "AF-06")
		}
	})

	t.Run("function cyclomatic boundary 40 passes and 41 fails", func(t *testing.T) {
		okRoot := t.TempDir()
		writeModuleFiles(t, okRoot, map[string]string{
			"go.mod":       "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/cy/ok.go": "package cy\n\n" + makeFuncWithBranches("atLimit", defaultMaxFuncCyclo-1),
		})
		okRep, err := Run(Config{RootDir: okRoot, CheckMetrics: true})
		if err != nil {
			t.Fatalf("Run ok: %v", err)
		}
		assertNoRule(t, okRep, "AF-06")

		failRoot := t.TempDir()
		writeModuleFiles(t, failRoot, map[string]string{
			"go.mod":        "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/cy/bad.go": "package cy\n\n" + makeFuncWithBranches("tooComplex", defaultMaxFuncCyclo),
		})
		failRep, err := Run(Config{RootDir: failRoot, CheckMetrics: true})
		if err != nil {
			t.Fatalf("Run fail: %v", err)
		}
		assertHasRule(t, failRep, "AF-06")
	})

	t.Run("test files and non-core packages are exempt from function gate", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/clean/clean.go":    "package clean\n\nfunc Ok() int { return 1 }\n",
			"pkg/clean/big_test.go": "package clean\n\n" + makeFuncWithLines("giantTestHelper", 220),
			"eval/bench/bench.go":   "package bench\n\n" + makeFuncWithLines("giantBench", 220) + "\n" + makeFuncWithBranches("complexBench", 50),
		})
		rep, err := Run(Config{RootDir: root, CheckMetrics: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-06")
	})
}

func TestAF06_FunctionRatchetCeiling(t *testing.T) {
	baselineObj := ratchetBaseline{
		Functions: []funcRatchetCeiling{
			{
				Package:  "internal/svc",
				File:     "internal/svc/svc.go",
				Name:     "bigFunc",
				MaxLines: 160,
				MaxCyclo: 45,
			},
			{
				Package:  "pkg/svc",
				File:     "pkg/svc/svc.go",
				Name:     "(*Svc).Run",
				MaxLines: 155,
				MaxCyclo: 20,
			},
			{
				Package:  "pkg/svc",
				File:     "pkg/svc/svc.go",
				Name:     "deletedOrShrunkFunc",
				MaxLines: 170,
				MaxCyclo: 50,
			},
		},
	}
	baselineBytes, err := json.MarshalIndent(baselineObj, "", "  ")
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	baselineJSON := string(baselineBytes)

	makeSvcFiles := func(lines int, ifs int, methodIfs int, extra string) map[string]string {
		// makeFuncWithBranches has 3 overhead lines + ifs lines; pad so total lines == lines.
		var big strings.Builder
		big.WriteString("package svc\n\nfunc bigFunc(n int) int {\n\tx := 0\n")
		for i := 0; i < ifs; i++ {
			fmt.Fprintf(&big, "\tif n == %d { x++ }\n", i)
		}
		bodySoFar := 4 + ifs // signature + x:=0 + ifs + return + }
		for i := 0; i < lines-bodySoFar; i++ {
			big.WriteString("\tx++\n")
		}
		big.WriteString("\treturn x\n}\n")
		if extra != "" {
			big.WriteString("\n" + extra)
		}

		var meth strings.Builder
		meth.WriteString("package svc\n\ntype Svc struct{}\n\nfunc (s *Svc) Run(n int) int {\n\tx := 0\n")
		for i := 0; i < methodIfs; i++ {
			fmt.Fprintf(&meth, "\tif n == %d { x++ }\n", i)
		}
		for i := 0; i < 155-4-methodIfs; i++ {
			meth.WriteString("\tx++\n")
		}
		meth.WriteString("\treturn x\n}\n")

		return map[string]string{
			"go.mod":                             "module example.com/testmod\n\ngo 1.25.0\n",
			"cmd/archlint/ratchet_baseline.json": baselineJSON,
			"internal/svc/svc.go":                big.String(),
			"pkg/svc/svc.go":                     meth.String(),
		}
	}

	t.Run("at or below baseline ceiling passes (and tolerates stale deleted entry)", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, makeSvcFiles(160, 44, 19, ""))
		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-06")
	})

	t.Run("growing baselined function by +1 line fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, makeSvcFiles(161, 44, 19, ""))
		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})

	t.Run("growing baselined function by +1 branch fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, makeSvcFiles(160, 45, 19, ""))
		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})

	t.Run("growing baselined method cyclo above its recorded ceiling fails even if under 40", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, makeSvcFiles(160, 44, 20, "")) // 1 + 20 = 21 > 20
		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})

	t.Run("adding a new oversized function alongside a baselined one fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, makeSvcFiles(160, 44, 19, makeFuncWithLines("newGiant", 151)))
		rep, err := Run(Config{RootDir: root, CheckMetrics: true, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})
}

func TestCalcFuncCyclo_ASTConstructs(t *testing.T) {
	src := `package sample

type Set[T comparable, U any] struct{}

func (s *Set[T, U]) Add() {}

func bodyless()

func branches(a, b, c, d bool, xs []int, ch chan int, v any) int {
	if a && b || c && d {
		return 1
	} else if a {
		return 2
	} else {
		for i := 0; i < 3; i++ {
		}
		for range xs {
		}
	}
	switch len(xs) {
	case 0, 1:
	case 2:
	default:
	}
	switch v.(type) {
	case int:
	default:
	}
	select {
	case <-ch:
	default:
	}
	fn := func() {
		if a || b {
		}
	}
	fn()
	return 0
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	gotCyclo := map[string]int{}
	for _, decl := range af.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		gotCyclo[formatFuncName(fn)] = calcFuncCyclo(fn)
	}
	if got := gotCyclo["(*Set[T,U]).Add"]; got != 1 {
		t.Fatalf("expected generic method cyclo 1, got %d (keys=%v)", got, gotCyclo)
	}
	if got := gotCyclo["bodyless"]; got != 1 {
		t.Fatalf("expected bodyless cyclo 1, got %d", got)
	}
	// Base 1 + if(1) + &&(1) + ||(1) + &&(1) + else-if(1) + for(1) + range(1)
	// + switch case(2) + type-switch case(1) + select case(1) + closure if(1) + closure ||(1) = 14
	if got := gotCyclo["branches"]; got != 14 {
		t.Fatalf("expected branches cyclo 14, got %d", got)
	}
}

func TestRatchetBaselineIntegrity(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	diskBytes, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(ratchetBaselineRelDir)))
	if err != nil {
		t.Fatalf("read disk baseline: %v", err)
	}
	if !bytes.Equal(diskBytes, embeddedRatchetBaselineJSON) {
		t.Fatal("embedded ratchet_baseline.json differs from disk copy")
	}

	rb, funcIndex, err := loadRatchetBaseline(repoRoot, liveModulePath)
	if err != nil {
		t.Fatalf("loadRatchetBaseline: %v", err)
	}
	if len(rb.InternalPackages) == 0 {
		t.Fatal("expected non-empty internal_packages ratchet baseline for live repo")
	}
	for pkg, ceiling := range rb.InternalPackages {
		if !matchPattern(pkg, "internal/*") {
			t.Fatalf("unexpected non-internal package in ratchet baseline: %s", pkg)
		}
		if ceiling.MaxLOC <= defaultMaxPkgLOC && ceiling.MaxFanOut <= defaultMaxPkgFanOut {
			t.Fatalf("unnecessary internal package entry %s: %+v", pkg, ceiling)
		}
	}
	if len(rb.Functions) == 0 || len(funcIndex) != len(rb.Functions) {
		t.Fatalf("expected non-empty unique function baseline entries, got %d vs %d", len(rb.Functions), len(funcIndex))
	}
	for i, fn := range rb.Functions {
		if fn.MaxLines <= defaultMaxFuncLines && fn.MaxCyclo <= defaultMaxFuncCyclo {
			t.Fatalf("unnecessary function entry %+v (within clean limits)", fn)
		}
		if i > 0 {
			prev := rb.Functions[i-1]
			if prev.Package > fn.Package ||
				(prev.Package == fn.Package && prev.File > fn.File) ||
				(prev.Package == fn.Package && prev.File == fn.File && prev.Name >= fn.Name) {
				t.Fatalf("ratchet_baseline.json functions not strictly sorted between %+v and %+v", prev, fn)
			}
		}
	}

	t.Run("malformed and duplicate ratchet baselines fail closed", func(t *testing.T) {
		badJSONRoot := t.TempDir()
		writeModuleFiles(t, badJSONRoot, map[string]string{
			"cmd/archlint/ratchet_baseline.json": "{not-json",
		})
		if _, _, err := loadRatchetBaseline(badJSONRoot, "example.com/testmod"); err == nil {
			t.Fatal("expected parse error for malformed ratchet_baseline.json")
		}

		dupRoot := t.TempDir()
		writeModuleFiles(t, dupRoot, map[string]string{
			"cmd/archlint/ratchet_baseline.json": `{"functions":[{"package":"pkg/a","file":"pkg/a/a.go","name":"F","max_lines":151,"max_cyclo":10},{"package":"pkg/a","file":"pkg/a/a.go","name":"F","max_lines":152,"max_cyclo":10}]}`,
		})
		if _, _, err := loadRatchetBaseline(dupRoot, "example.com/testmod"); err == nil {
			t.Fatal("expected error for duplicate function ratchet entry")
		}

		negRoot := t.TempDir()
		writeModuleFiles(t, negRoot, map[string]string{
			"cmd/archlint/ratchet_baseline.json": `{"internal_packages":{"internal/a":{"max_loc":-1}}}`,
		})
		if _, _, err := loadRatchetBaseline(negRoot, "example.com/testmod"); err == nil {
			t.Fatal("expected error for negative max_loc")
		}
	})
}
