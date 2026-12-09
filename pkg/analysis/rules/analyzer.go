// Package rules implements 11 deterministic static analysis rules over Go
// AST, go/types, and intraprocedural CFGs for safety, liveness, logic,
// resource, and security diagnostics.
package rules

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Provenance levels matching CKS v2 ProvenanceTier semantics.
const (
	ProvenanceHeuristic = 1
	ProvenanceAST       = 2
	ProvenanceStatic    = 4
	ProvenanceCompiler  = 5
)

// Finding represents a single deterministic static analysis diagnostic.
type Finding struct {
	RuleID      string
	Category    string
	Severity    string
	SymbolQName string
	FilePath    string
	FileLine    int
	Evidence    string
	Witness     []string
	Provenance  int
}

// Analyzer runs all 11 deterministic static rules on type-checked Go packages.
type Analyzer struct {
	IncludeTests     bool
	IncludeGenerated bool
}

// AnalyzePackageDir loads Go packages from dir using golang.org/x/tools/go/packages
// with full syntax and type information and analyzes them with all 11 rules.
func (a *Analyzer) AnalyzePackageDir(dir string) ([]Finding, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("abs path %q: %w", dir, err)
	}
	cfg := &packages.Config{
		Mode: packages.NeedSyntax |
			packages.NeedTypes |
			packages.NeedTypesInfo |
			packages.NeedFiles |
			packages.NeedName,
		Dir:   absDir,
		Tests: a.IncludeTests,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("packages.Load(%s): %w", absDir, err)
	}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return nil, fmt.Errorf("package %s load errors: %v", p.PkgPath, p.Errors[0])
		}
	}
	return a.AnalyzeGoPackages(pkgs), nil
}

// AnalyzeGoPackages runs all 11 deterministic static analysis rules across pkgs.
func (a *Analyzer) AnalyzeGoPackages(pkgs []*packages.Package) []Finding {
	funcs := a.collectFunctions(pkgs)
	if len(funcs) == 0 {
		return nil
	}

	var findings []Finding
	findings = append(findings, a.checkConcurrencyRules(funcs)...)
	findings = append(findings, a.checkLogicAndResourceRules(funcs)...)
	findings = append(findings, a.checkSecurityRules(funcs)...)

	sortFindings(findings)
	return findings
}

type funcInfo struct {
	pkg      *packages.Package
	file     *ast.File
	filePath string
	decl     *ast.FuncDecl
	qname    string
	obj      *types.Func
}

func (a *Analyzer) collectFunctions(pkgs []*packages.Package) []funcInfo {
	var out []funcInfo
	for _, pkg := range pkgs {
		if pkg == nil || pkg.Fset == nil || pkg.TypesInfo == nil {
			continue
		}
		for _, file := range pkg.Syntax {
			if file == nil {
				continue
			}
			fname := pkg.Fset.Position(file.Pos()).Filename
			if !a.IncludeTests && strings.HasSuffix(fname, "_test.go") {
				continue
			}
			if !a.IncludeGenerated && ast.IsGenerated(file) {
				continue
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || fn.Name == nil {
					continue
				}
				var obj *types.Func
				if def := pkg.TypesInfo.Defs[fn.Name]; def != nil {
					obj, _ = def.(*types.Func)
				}
				out = append(out, funcInfo{
					pkg:      pkg,
					file:     file,
					filePath: fname,
					decl:     fn,
					qname:    funcQName(pkg, fn),
					obj:      obj,
				})
			}
		}
	}
	return out
}

func funcQName(pkg *packages.Package, fn *ast.FuncDecl) string {
	pkgPrefix := ""
	if pkg != nil {
		if pkg.PkgPath != "" {
			pkgPrefix = pkg.PkgPath
		} else {
			pkgPrefix = pkg.Name
		}
	}
	name := fn.Name.Name
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recvStr := formatRecvType(fn.Recv.List[0].Type)
		if recvStr != "" {
			if pkgPrefix != "" {
				return pkgPrefix + ":" + recvStr + "." + name
			}
			return recvStr + "." + name
		}
	}
	if pkgPrefix != "" {
		return pkgPrefix + ":" + name
	}
	return name
}

func formatRecvType(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.StarExpr:
		inner := formatRecvTypeName(v.X)
		if inner != "" {
			return "(*" + inner + ")"
		}
	default:
		return formatRecvTypeName(v)
	}
	return ""
}

func formatRecvTypeName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.IndexExpr:
		return formatRecvTypeName(v.X)
	case *ast.IndexListExpr:
		return formatRecvTypeName(v.X)
	}
	return ""
}

func posLine(fset *token.FileSet, pos token.Pos) int {
	if fset == nil || !pos.IsValid() {
		return 0
	}
	return fset.Position(pos).Line
}

func sortFindings(fs []Finding) {
	sort.Slice(fs, func(i, j int) bool {
		if fs[i].FilePath != fs[j].FilePath {
			return fs[i].FilePath < fs[j].FilePath
		}
		if fs[i].FileLine != fs[j].FileLine {
			return fs[i].FileLine < fs[j].FileLine
		}
		if fs[i].RuleID != fs[j].RuleID {
			return fs[i].RuleID < fs[j].RuleID
		}
		return fs[i].SymbolQName < fs[j].SymbolQName
	})
}

// resolveCalledFunc returns the *types.Func for a static function or method call.
func resolveCalledFunc(pkg *packages.Package, call *ast.CallExpr) *types.Func {
	if pkg == nil || pkg.TypesInfo == nil || call == nil {
		return nil
	}
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		if obj, ok := pkg.TypesInfo.Uses[fun].(*types.Func); ok {
			return obj
		}
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[fun]; sel != nil {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if obj, ok := pkg.TypesInfo.Uses[fun.Sel].(*types.Func); ok {
			return obj
		}
	}
	return nil
}

// typeImplementsInterface checks if t (or *t if addressable/needed) implements iface.
func typeImplementsError(t types.Type) bool {
	if t == nil {
		return false
	}
	errObj := types.Universe.Lookup("error")
	if errObj == nil {
		return false
	}
	iface, ok := errObj.Type().Underlying().(*types.Interface)
	if !ok {
		return false
	}
	return types.Implements(t, iface)
}

func isConstructorName(name string) bool {
	return name == "init" ||
		strings.HasPrefix(name, "New") ||
		strings.HasPrefix(name, "new") ||
		strings.HasPrefix(name, "Init")
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func shortTypeName(t types.Type) string {
	if t == nil {
		return ""
	}
	for {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
			continue
		}
		break
	}
	if named, ok := t.(*types.Named); ok {
		return named.Obj().Name()
	}
	return t.String()
}
