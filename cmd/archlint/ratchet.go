package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

const (
	liveModulePath        = "github.com/0xmhha/knowledge-system"
	ratchetBaselineRelDir = "cmd/archlint/ratchet_baseline.json"
)

//go:embed ratchet_baseline.json
var embeddedRatchetBaselineJSON []byte

type pkgRatchetCeiling struct {
	MaxLOC    int `json:"max_loc"`
	MaxFanOut int `json:"max_fan_out,omitempty"`
}

type funcRatchetCeiling struct {
	Package  string `json:"package"`
	File     string `json:"file"`
	Name     string `json:"name"`
	MaxLines int    `json:"max_lines"`
	MaxCyclo int    `json:"max_cyclo"`
}

type ratchetBaseline struct {
	InternalPackages map[string]pkgRatchetCeiling `json:"internal_packages,omitempty"`
	Functions        []funcRatchetCeiling         `json:"functions,omitempty"`
}

// loadRatchetBaseline loads AF-06 ratchet ceilings for internal/* packages and
// grandfathered oversized functions. Synthetic test repositories without a local
// cmd/archlint/ratchet_baseline.json file receive an empty baseline so they
// enforce the clean thresholds directly.
func loadRatchetBaseline(rootDir, modPath string) (ratchetBaseline, map[string]funcRatchetCeiling, error) {
	baselinePath := filepath.Join(rootDir, filepath.FromSlash(ratchetBaselineRelDir))
	data, err := os.ReadFile(baselinePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return ratchetBaseline{}, nil, fmt.Errorf("read ratchet baseline %s: %w", baselinePath, err)
		}
		if modPath != liveModulePath {
			return ratchetBaseline{}, map[string]funcRatchetCeiling{}, nil
		}
		data = embeddedRatchetBaselineJSON
	}

	var rb ratchetBaseline
	if err := json.Unmarshal(data, &rb); err != nil {
		return ratchetBaseline{}, nil, fmt.Errorf("parse ratchet baseline: %w", err)
	}
	if rb.InternalPackages == nil {
		rb.InternalPackages = map[string]pkgRatchetCeiling{}
	}
	for pkg, ceiling := range rb.InternalPackages {
		if !matchPattern(pkg, "internal/*") {
			return ratchetBaseline{}, nil, fmt.Errorf("invalid internal_packages ratchet key %q: must be under internal/*", pkg)
		}
		if ceiling.MaxLOC < 0 || ceiling.MaxFanOut < 0 {
			return ratchetBaseline{}, nil, fmt.Errorf("invalid negative ratchet ceiling for %q: %+v", pkg, ceiling)
		}
	}

	funcIndex := make(map[string]funcRatchetCeiling, len(rb.Functions))
	dupCounts := make(map[string]int)
	for _, fn := range rb.Functions {
		if fn.Package == "" || fn.File == "" || fn.Name == "" {
			return ratchetBaseline{}, nil, fmt.Errorf("invalid function ratchet entry %+v: package, file, and name are required", fn)
		}
		if fn.MaxLines < 0 || fn.MaxCyclo < 0 {
			return ratchetBaseline{}, nil, fmt.Errorf("invalid negative function ratchet entry %+v", fn)
		}
		key := funcBaselineKey(filepath.ToSlash(fn.File), fn.Name, dupCounts)
		if _, exists := funcIndex[key]; exists {
			return ratchetBaseline{}, nil, fmt.Errorf("duplicate function ratchet entry for %s", key)
		}
		funcIndex[key] = fn
	}
	return rb, funcIndex, nil
}

func funcBaselineKey(relFile, fnName string, counts map[string]int) string {
	base := relFile + "::" + fnName
	if fnName == "init" || fnName == "_" {
		counts[base]++
		return fmt.Sprintf("%s#%d", base, counts[base])
	}
	return base
}

func formatFuncName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + formatReceiverExpr(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func formatReceiverExpr(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + formatReceiverExpr(t.X)
	case *ast.IndexExpr:
		return formatReceiverExpr(t.X) + "[" + formatReceiverExpr(t.Index) + "]"
	case *ast.IndexListExpr:
		args := make([]string, 0, len(t.Indices))
		for _, idx := range t.Indices {
			args = append(args, formatReceiverExpr(idx))
		}
		return formatReceiverExpr(t.X) + "[" + strings.Join(args, ",") + "]"
	case *ast.ParenExpr:
		return "(" + formatReceiverExpr(t.X) + ")"
	case *ast.SelectorExpr:
		return formatReceiverExpr(t.X) + "." + t.Sel.Name
	default:
		return fmt.Sprintf("%T", e)
	}
}

// calcFuncCyclo computes McCabe cyclomatic complexity over a Go function AST:
// 1 + count(IfStmt, ForStmt, RangeStmt, CaseClause(non-default), CommClause(non-default), &&, ||).
func calcFuncCyclo(fn *ast.FuncDecl) int {
	complexity := 1
	if fn == nil || fn.Body == nil {
		return complexity
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			complexity++
		case *ast.CaseClause:
			if node.List != nil {
				complexity++
			}
		case *ast.CommClause:
			if node.Comm != nil {
				complexity++
			}
		case *ast.BinaryExpr:
			if node.Op == token.LAND || node.Op == token.LOR {
				complexity++
			}
		}
		return true
	})
	return complexity
}
