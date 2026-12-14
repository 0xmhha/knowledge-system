package golang

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"

	"github.com/0xmhha/knowledge-system/pkg/analysis/rules"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ErrCodeToolInRepository is the structured error code and slog event emitted
// when the inherited "go" binary resolves inside the untrusted repository.
const ErrCodeToolInRepository = "tool_in_repository"

// ErrToolInRepository indicates that go/packages would invoke a "go" binary
// inside the repository. Errors returned by loadGoPackages match both
// golang.ErrToolInRepository and execguard.ErrToolInRepository.
var ErrToolInRepository = errors.New("frontends/golang: " + ErrCodeToolInRepository)

type toolInRepoError struct {
	cause error
}

func (e toolInRepoError) Error() string {
	return fmt.Sprintf("frontends/golang: %s: %v", ErrCodeToolInRepository, e.cause)
}

func (e toolInRepoError) Unwrap() []error {
	return []error{ErrToolInRepository, e.cause}
}

// Option configures a Go Frontend.
type Option func(*Frontend)

// WithSkipOnUntrustedGo configures EnrichSemantic to log a structured
// slog.Warn("tool_in_repository", ...) and fall back to AST-only ExtractFast
// extraction when the inherited "go" binary resolves inside the repository,
// instead of failing with ErrToolInRepository. Default is false (fail closed).
func WithSkipOnUntrustedGo(skip bool) Option {
	return func(f *Frontend) {
		f.skipOnUntrustedGo = skip
	}
}

// Frontend implements spi.LanguageFrontend for Go using go/parser (Tier A)
// and go/packages + go/types + SSA/VTA + rules.Analyzer (Tier B).
type Frontend struct {
	skipOnUntrustedGo bool
}

// NewFrontend returns a Go LanguageFrontend.
func NewFrontend(opts ...Option) *Frontend {
	f := &Frontend{}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

// Language returns "go".
func (*Frontend) Language() string {
	return "go"
}

// Extensions returns [".go"].
func (*Frontend) Extensions() []string {
	return []string{".go"}
}

// ExtractFast performs sub-5ms AST structural extraction for a single Go file.
func (*Frontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if err := ctx.Err(); err != nil {
		return spi.FastUnit{}, err
	}
	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, file.Path, content, parser.ParseComments)
	if err != nil && astFile == nil {
		return spi.FastUnit{}, fmt.Errorf("frontends/golang: parse %s: %w", file.Path, err)
	}

	pkgMod := file.Package
	if pkgMod == "" && astFile != nil && astFile.Name != nil {
		pkgMod = astFile.Name.Name
	}
	layer := file.Layer
	if layer == "" {
		layer = model.LayerProduction
	}

	unit := spi.FastUnit{
		File:    file,
		Package: pkgMod,
	}
	if astFile == nil {
		return unit, nil
	}

	for _, imp := range astFile.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p != "" {
			unit.Imports = append(unit.Imports, p)
		}
	}

	var (
		initOrd  int
		blankOrd int
		declSyms = make(map[string]struct{})
		pkgAttr  string
	)
	if astFile.Name != nil && astFile.Name.Name != "" && astFile.Name.Name != filepath.Base(pkgMod) {
		pkgAttr = astFile.Name.Name
	}

	addSym := func(sym model.Symbol) {
		if _, dup := declSyms[sym.SymbolID]; dup {
			return
		}
		if pkgAttr != "" {
			sym.AttrsJSON = withPkgAttr(sym.AttrsJSON, pkgAttr)
		}
		declSyms[sym.SymbolID] = struct{}{}
		unit.Symbols = append(unit.Symbols, sym)
	}

	for _, decl := range astFile.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			extractFastGenDecl(fset, d, pkgMod, file.Path, layer, addSym)
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			var symPath string
			var localDisamb string
			var langKind string
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recvStr := formatRecvTypeAST(d.Recv.List[0].Type)
				symPath = goFuncSymbolPath(recvStr, d.Name.Name)
				langKind = "Go Method"
			} else {
				symPath = d.Name.Name
				langKind = "Go Function"
				switch d.Name.Name {
				case "init":
					initOrd++
					localDisamb = fmt.Sprintf("%s:%d", file.Path, initOrd)
				case "_":
					blankOrd++
					localDisamb = fmt.Sprintf("%s:_fn:%d", file.Path, blankOrd)
				}
			}

			symID := identity.Format(identity.Parts{
				Lang:        identity.LangGo,
				ModuleID:    pkgMod,
				SymbolPath:  symPath,
				LocalDisamb: localDisamb,
			})
			qname := pkgMod + ":" + symPath
			if localDisamb != "" {
				qname += "@" + localDisamb
			}
			addSym(model.Symbol{
				SymbolID:      symID,
				Language:      "go",
				Kind:          "callable",
				LangKind:      langKind,
				Name:          d.Name.Name,
				SimpleName:    d.Name.Name,
				QualifiedName: qname,
				FilePath:      file.Path,
				StartLine:     posLine(fset, d.Pos()),
				EndLine:       posLine(fset, d.End()),
				StartByte:     posOffset(fset, d.Pos()),
				EndByte:       posOffset(fset, d.End()),
				Layer:         layer,
				Visibility:    isExportedIdent(d.Name.Name),
				Signature:     formatFuncSignatureAST(d),
				DocSummary:    docSummary(d.Doc),
				SearchTokens:  splitSearchTokens(d.Name.Name, symPath),
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})

			if d.Body != nil {
				extractLocalTypesAST(fset, d.Body, pkgMod, symPath, file.Path, layer, addSym)
				facts, directCalls := extractStmtFactsAST(fset, d.Body, symID, pkgMod, layer)
				unit.StmtFacts = append(unit.StmtFacts, facts...)
				unit.Edges = append(unit.Edges, directCalls...)
			}
		}
	}

	sortSymbolsDeterministic(unit.Symbols)
	return unit, nil
}

func extractFastGenDecl(fset *token.FileSet, d *ast.GenDecl, pkgMod, filePath string, layer model.Layer, addSym func(model.Symbol)) {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name == nil {
				continue
			}
			kind := "type"
			langKind := "Go Type"
			switch s.Type.(type) {
			case *ast.StructType:
				langKind = "Go Struct"
			case *ast.InterfaceType:
				kind = "interface"
				langKind = "Go Interface"
			}
			symID := identity.Format(identity.Parts{
				Lang:       identity.LangGo,
				ModuleID:   pkgMod,
				SymbolPath: s.Name.Name,
			})
			doc := s.Doc
			if doc == nil && len(d.Specs) == 1 {
				doc = d.Doc
			}
			addSym(model.Symbol{
				SymbolID:      symID,
				Language:      "go",
				Kind:          kind,
				LangKind:      langKind,
				Name:          s.Name.Name,
				SimpleName:    s.Name.Name,
				QualifiedName: pkgMod + ":" + s.Name.Name,
				FilePath:      filePath,
				StartLine:     posLine(fset, s.Pos()),
				EndLine:       posLine(fset, s.End()),
				StartByte:     posOffset(fset, s.Pos()),
				EndByte:       posOffset(fset, s.End()),
				Layer:         layer,
				Visibility:    isExportedIdent(s.Name.Name),
				Signature:     "type " + s.Name.Name,
				DocSummary:    docSummary(doc),
				SearchTokens:  splitSearchTokens(s.Name.Name),
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})

			switch body := s.Type.(type) {
			case *ast.StructType:
				if body.Fields != nil {
					for _, field := range body.Fields.List {
						for _, fname := range field.Names {
							if fname.Name == "_" {
								continue
							}
							fPath := s.Name.Name + "." + fname.Name
							fID := identity.Format(identity.Parts{
								Lang:       identity.LangGo,
								ModuleID:   pkgMod,
								SymbolPath: fPath,
							})
							addSym(model.Symbol{
								SymbolID:      fID,
								Language:      "go",
								Kind:          "field",
								LangKind:      "Go Field",
								Name:          fname.Name,
								SimpleName:    fname.Name,
								QualifiedName: pkgMod + ":" + fPath,
								FilePath:      filePath,
								StartLine:     posLine(fset, field.Pos()),
								EndLine:       posLine(fset, field.End()),
								StartByte:     posOffset(fset, field.Pos()),
								EndByte:       posOffset(fset, field.End()),
								Layer:         layer,
								Visibility:    isExportedIdent(fname.Name),
								Signature:     fname.Name + " " + exprStringCompact(field.Type),
								DocSummary:    docSummary(field.Doc),
								SearchTokens:  splitSearchTokens(fname.Name, s.Name.Name),
								Provenance:    spi.TierASTStructural,
								IsReachable:   true,
							})
						}
					}
				}
			case *ast.InterfaceType:
				if body.Methods != nil {
					for _, m := range body.Methods.List {
						for _, mname := range m.Names {
							mPath := s.Name.Name + "." + mname.Name
							mID := identity.Format(identity.Parts{
								Lang:       identity.LangGo,
								ModuleID:   pkgMod,
								SymbolPath: mPath,
							})
							addSym(model.Symbol{
								SymbolID:      mID,
								Language:      "go",
								Kind:          "callable",
								LangKind:      "Go Interface Method",
								Name:          mname.Name,
								SimpleName:    mname.Name,
								QualifiedName: pkgMod + ":" + mPath,
								FilePath:      filePath,
								StartLine:     posLine(fset, m.Pos()),
								EndLine:       posLine(fset, m.End()),
								StartByte:     posOffset(fset, m.Pos()),
								EndByte:       posOffset(fset, m.End()),
								Layer:         layer,
								Visibility:    isExportedIdent(mname.Name),
								Signature:     mname.Name + exprStringCompact(m.Type),
								DocSummary:    docSummary(m.Doc),
								SearchTokens:  splitSearchTokens(mname.Name, s.Name.Name),
								Provenance:    spi.TierASTStructural,
								IsReachable:   true,
							})
						}
					}
				}
			}

		case *ast.ValueSpec:
			kind := "variable"
			langKind := "Go Variable"
			if d.Tok == token.CONST {
				kind = "constant"
				langKind = "Go Constant"
			}
			doc := s.Doc
			if doc == nil && len(d.Specs) == 1 {
				doc = d.Doc
			}
			for _, ident := range s.Names {
				if ident == nil || ident.Name == "_" {
					continue
				}
				symID := identity.Format(identity.Parts{
					Lang:       identity.LangGo,
					ModuleID:   pkgMod,
					SymbolPath: ident.Name,
				})
				addSym(model.Symbol{
					SymbolID:      symID,
					Language:      "go",
					Kind:          kind,
					LangKind:      langKind,
					Name:          ident.Name,
					SimpleName:    ident.Name,
					QualifiedName: pkgMod + ":" + ident.Name,
					FilePath:      filePath,
					StartLine:     posLine(fset, ident.Pos()),
					EndLine:       posLine(fset, s.End()),
					StartByte:     posOffset(fset, ident.Pos()),
					EndByte:       posOffset(fset, s.End()),
					Layer:         layer,
					Visibility:    isExportedIdent(ident.Name),
					Signature:     d.Tok.String() + " " + ident.Name,
					DocSummary:    docSummary(doc),
					SearchTokens:  splitSearchTokens(ident.Name),
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
			}
		}
	}
}

func extractLocalTypesAST(fset *token.FileSet, body *ast.BlockStmt, pkgMod, ownerSymPath, filePath string, layer model.Layer, addSym func(model.Symbol)) {
	ast.Inspect(body, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name == nil {
			return true
		}
		line := posLine(fset, ts.Pos())
		kind := "type"
		langKind := "Go Local Type"
		if _, isIface := ts.Type.(*ast.InterfaceType); isIface {
			kind = "interface"
			langKind = "Go Local Interface"
		}
		symPath := ownerSymPath + "." + ts.Name.Name
		disamb := fmt.Sprintf("%s:%d", filePath, line)
		symID := identity.Format(identity.Parts{
			Lang:        identity.LangGo,
			ModuleID:    pkgMod,
			SymbolPath:  symPath,
			LocalDisamb: disamb,
		})
		addSym(model.Symbol{
			SymbolID:      symID,
			Language:      "go",
			Kind:          kind,
			LangKind:      langKind,
			Name:          ts.Name.Name,
			SimpleName:    ts.Name.Name,
			QualifiedName: pkgMod + ":" + symPath + "@" + disamb,
			FilePath:      filePath,
			StartLine:     line,
			EndLine:       posLine(fset, ts.End()),
			StartByte:     posOffset(fset, ts.Pos()),
			EndByte:       posOffset(fset, ts.End()),
			Layer:         layer,
			Visibility:    "local",
			Signature:     "type " + ts.Name.Name,
			SearchTokens:  splitSearchTokens(ts.Name.Name, ownerSymPath),
			Provenance:    spi.TierASTStructural,
			IsReachable:   true,
		})
		return true
	})
}

func extractStmtFactsAST(fset *token.FileSet, body *ast.BlockStmt, ownerSymID, pkgMod string, layer model.Layer) ([]spi.StmtFactSpec, []spi.EdgeSpec) {
	var facts []spi.StmtFactSpec
	var calls []spi.EdgeSpec
	var parentStack []int
	loopDepth := 0
	lockDepth := 0
	ord := 0

	currentFlags := func() uint32 {
		var fl uint32
		if loopDepth > 0 {
			fl |= model.FactFlagInLoop
		}
		if lockDepth > 0 {
			fl |= model.FactFlagUnderLock
		}
		return fl
	}
	parentOrd := func() int {
		if len(parentStack) == 0 {
			return -1
		}
		return parentStack[len(parentStack)-1]
	}
	pushFact := func(kind model.FactKindID, start, end int, targetID, meta string, flags uint32) int {
		id := ord
		ord++
		facts = append(facts, spi.StmtFactSpec{
			OwnerSymbolID:  ownerSymID,
			StmtOrd:        id,
			ParentOrd:      parentOrd(),
			FactKind:       kind,
			StartLine:      start,
			EndLine:        end,
			TargetSymbolID: targetID,
			Flags:          flags,
			MetaTag:        meta,
		})
		return id
	}

	var walkStmt func(st ast.Stmt)
	walkExpr := func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				pushFact(model.FactClosureArg, posLine(fset, x.Pos()), posLine(fset, x.End()), "", "closure", currentFlags())
				if x.Body != nil {
					walkStmt(x.Body)
				}
				return false
			case *ast.CallExpr:
				line := posLine(fset, x.Pos())
				switch fun := x.Fun.(type) {
				case *ast.Ident:
					target := identity.Format(identity.Parts{
						Lang:       identity.LangGo,
						ModuleID:   pkgMod,
						SymbolPath: fun.Name,
					})
					pushFact(model.FactCallSite, line, posLine(fset, x.End()), target, fun.Name, currentFlags())
					calls = append(calls, spi.EdgeSpec{
						SrcSymbolID:  ownerSymID,
						DstSymbolID:  target,
						KindID:       model.EdgeCalls,
						Line:         line,
						Count:        1,
						Provenance:   spi.TierASTStructural,
						IsCrossLayer: layer != model.LayerProduction && layer != model.LayerGenerated,
					})
				case *ast.SelectorExpr:
					selName := fun.Sel.Name
					switch selName {
					case "Lock", "RLock":
						pushFact(model.FactLockAcq, line, posLine(fset, x.End()), "", selName, currentFlags())
						lockDepth++
					case "Unlock", "RUnlock":
						if lockDepth > 0 {
							lockDepth--
						}
						pushFact(model.FactLockRel, line, posLine(fset, x.End()), "", selName, currentFlags())
					default:
						pushFact(model.FactCallSite, line, posLine(fset, x.End()), "", selName, currentFlags())
					}
				}
			}
			return true
		})
	}

	walkStmt = func(st ast.Stmt) {
		if st == nil {
			return
		}
		switch s := st.(type) {
		case *ast.BlockStmt:
			for _, sub := range s.List {
				walkStmt(sub)
			}
		case *ast.IfStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Cond)
			id := pushFact(model.FactIf, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "if", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			if s.Else != nil {
				walkStmt(s.Else)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.ForStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Cond)
			if s.Post != nil {
				walkStmt(s.Post)
			}
			id := pushFact(model.FactLoop, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "for", currentFlags())
			parentStack = append(parentStack, id)
			loopDepth++
			if s.Body != nil {
				walkStmt(s.Body)
			}
			loopDepth--
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.RangeStmt:
			walkExpr(s.X)
			if s.Tok == token.ASSIGN {
				walkExpr(s.Key)
				walkExpr(s.Value)
			}
			id := pushFact(model.FactLoop, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "range", currentFlags())
			parentStack = append(parentStack, id)
			loopDepth++
			if s.Body != nil {
				walkStmt(s.Body)
			}
			loopDepth--
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.SwitchStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Tag)
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "switch", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.TypeSwitchStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			if s.Assign != nil {
				walkStmt(s.Assign)
			}
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "type_switch", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.SelectStmt:
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "select", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.CaseClause:
			for _, sub := range s.Body {
				walkStmt(sub)
			}
		case *ast.CommClause:
			if s.Comm != nil {
				walkStmt(s.Comm)
			}
			for _, sub := range s.Body {
				walkStmt(sub)
			}
		case *ast.DeferStmt:
			id := pushFact(model.FactDefer, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "defer", currentFlags())
			parentStack = append(parentStack, id)
			if s.Call != nil {
				walkExpr(s.Call)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.GoStmt:
			id := pushFact(model.FactGoSpawn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "go", currentFlags())
			parentStack = append(parentStack, id)
			if s.Call != nil {
				walkExpr(s.Call)
			}
			parentStack = parentStack[:len(parentStack)-1]
		case *ast.SendStmt:
			pushFact(model.FactChanSend, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "chan_send", currentFlags())
			walkExpr(s.Chan)
			walkExpr(s.Value)
		case *ast.AssignStmt:
			for _, lhs := range s.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					pushFact(model.FactFieldWrite, posLine(fset, s.Pos()), posLine(fset, s.End()), "", sel.Sel.Name, currentFlags())
				}
			}
			for _, rhs := range s.Rhs {
				walkExpr(rhs)
			}
		case *ast.IncDecStmt:
			if sel, ok := s.X.(*ast.SelectorExpr); ok {
				pushFact(model.FactFieldWrite, posLine(fset, s.Pos()), posLine(fset, s.End()), "", sel.Sel.Name, currentFlags())
			}
			walkExpr(s.X)
		case *ast.ReturnStmt:
			pushFact(model.FactJumpReturn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "return", currentFlags())
			for _, r := range s.Results {
				walkExpr(r)
			}
		case *ast.BranchStmt:
			pushFact(model.FactJumpReturn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", s.Tok.String(), currentFlags())
		case *ast.ExprStmt:
			if u, ok := s.X.(*ast.UnaryExpr); ok && u.Op == token.ARROW {
				pushFact(model.FactChanRecv, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "chan_recv", currentFlags())
			}
			walkExpr(s.X)
		case *ast.DeclStmt:
			// local type/var decls
		case *ast.LabeledStmt:
			walkStmt(s.Stmt)
		}
	}

	walkStmt(body)
	return facts, calls
}

// Dependencies returns the file -> []dependency files map combining Go
// same-package peer files (package_peer) and imported local package files (import).
func (*Frontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pkgProdFiles := make(map[string][]string)
	pkgAllFiles := make(map[string][]string)
	for _, sf := range scope.Files {
		if sf.Language != "go" {
			continue
		}
		pkgAllFiles[sf.Package] = append(pkgAllFiles[sf.Package], sf.Path)
		if sf.Layer != model.LayerTest {
			pkgProdFiles[sf.Package] = append(pkgProdFiles[sf.Package], sf.Path)
		}
	}

	fset := token.NewFileSet()
	deps := make(map[string][]string, len(scope.Files))
	for _, sf := range scope.Files {
		if sf.Language != "go" {
			continue
		}
		depSet := make(map[string]struct{})
		if sf.Layer == model.LayerTest {
			for _, peer := range pkgAllFiles[sf.Package] {
				if peer != sf.Path {
					depSet[peer] = struct{}{}
				}
			}
			if basePkg, ok := strings.CutSuffix(sf.Package, "_test"); ok {
				for _, pf := range pkgProdFiles[basePkg] {
					if pf != sf.Path {
						depSet[pf] = struct{}{}
					}
				}
			}
		} else {
			for _, peer := range pkgProdFiles[sf.Package] {
				if peer != sf.Path {
					depSet[peer] = struct{}{}
				}
			}
		}

		absPath := sf.AbsPath
		if absPath == "" && scope.Root != "" {
			absPath = filepath.Join(scope.Root, filepath.FromSlash(sf.Path))
		}
		if src, err := readGoScopedContent(scope.Root, sf); err == nil {
			if af, err := parser.ParseFile(fset, absPath, src, parser.ImportsOnly); err == nil && af != nil {
				for _, imp := range af.Imports {
					if imp == nil || imp.Path == nil {
						continue
					}
					impPath, err := strconv.Unquote(imp.Path.Value)
					if err != nil {
						continue
					}
					for _, target := range pkgProdFiles[impPath] {
						if target != sf.Path {
							depSet[target] = struct{}{}
						}
					}
				}
			}
		}

		list := make([]string, 0, len(depSet))
		for d := range depSet {
			list = append(list, d)
		}
		sort.Strings(list)
		deps[sf.Path] = list
	}
	return deps, nil
}

type goEnrichPrep struct {
	scopedByPath map[string]spi.ScopedFile
	hasTests     bool
	dirtySet     map[string]bool
	dirtyPkgs    map[string]bool
	patterns     []string
}

func prepareGoEnrich(scope spi.BuildScope, changedFiles []string) goEnrichPrep {
	scopedByPath := make(map[string]spi.ScopedFile, len(scope.Files))
	hasTests := false
	for _, sf := range scope.Files {
		if sf.Language != "go" {
			continue
		}
		scopedByPath[sf.Path] = sf
		if sf.Layer == model.LayerTest {
			hasTests = true
		}
	}

	dirtySet := make(map[string]bool, len(changedFiles))
	dirtyPkgs := make(map[string]bool)
	for _, cf := range changedFiles {
		norm := filepath.ToSlash(cf)
		dirtySet[norm] = true
		if sf, ok := scopedByPath[norm]; ok && sf.Package != "" {
			pkgPattern := strings.TrimSuffix(sf.Package, "_test")
			dirtyPkgs[pkgPattern] = true
		}
	}

	patterns := []string{"./..."}
	if len(dirtySet) > 0 && len(dirtyPkgs) > 0 {
		patterns = make([]string, 0, len(dirtyPkgs))
		for p := range dirtyPkgs {
			patterns = append(patterns, p)
		}
		sort.Strings(patterns)
	}

	return goEnrichPrep{
		scopedByPath: scopedByPath,
		hasTests:     hasTests,
		dirtySet:     dirtySet,
		dirtyPkgs:    dirtyPkgs,
		patterns:     patterns,
	}
}

func (f *Frontend) enrichASTFallback(ctx context.Context, scope spi.BuildScope, dirtySet map[string]bool) (spi.SemanticUnit, error) {
	unit := spi.SemanticUnit{
		Language: "go",
		ConfigID: scope.ConfigID,
	}
	pkgSet := make(map[string]struct{})
	symMap := make(map[string]model.Symbol)

	for _, sf := range scope.Files {
		if sf.Language != "go" {
			continue
		}
		if len(dirtySet) > 0 && !dirtySet[sf.Path] {
			if sf.Package != "" {
				pkgSet[sf.Package] = struct{}{}
			}
			continue
		}
		content, err := readGoScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		fu, err := f.ExtractFast(ctx, sf, content)
		if err != nil {
			continue
		}
		if fu.Package != "" {
			pkgSet[fu.Package] = struct{}{}
		}
		for _, sym := range fu.Symbols {
			if _, dup := symMap[sym.SymbolID]; !dup {
				symMap[sym.SymbolID] = sym
			}
		}
		unit.Edges = append(unit.Edges, fu.Edges...)
		unit.StmtFacts = append(unit.StmtFacts, fu.StmtFacts...)
		unit.UnresolvedRefs = append(unit.UnresolvedRefs, fu.UnresolvedRefs...)
	}

	unit.Symbols = make([]model.Symbol, 0, len(symMap))
	for _, sym := range symMap {
		unit.Symbols = append(unit.Symbols, sym)
	}
	sortSymbolsDeterministic(unit.Symbols)
	sortEdgesDeterministic(unit.Edges)
	for p := range pkgSet {
		unit.Packages = append(unit.Packages, p)
	}
	sort.Strings(unit.Packages)
	if deps, err := f.Dependencies(ctx, scope); err == nil {
		unit.Dependencies = deps
	}
	return unit, nil
}

// EnrichSemantic runs go/packages + go/types + SSA/VTA (or CHA fallback) +
// rules.Analyzer to produce compiler-verified SemanticUnit data.
func (f *Frontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if err := ctx.Err(); err != nil {
		return spi.SemanticUnit{}, err
	}
	if scope.Root == "" {
		return spi.SemanticUnit{}, fmt.Errorf("frontends/golang: BuildScope.Root is empty")
	}

	prep := prepareGoEnrich(scope, changedFiles)
	scopedByPath := prep.scopedByPath
	dirtySet := prep.dirtySet
	dirtyPkgs := prep.dirtyPkgs

	pkgs, err := loadGoPackages(ctx, scope, prep.patterns, prep.hasTests)
	if err != nil {
		if f.skipOnUntrustedGo && errors.Is(err, execguard.ErrToolInRepository) {
			slog.Warn(ErrCodeToolInRepository, "frontend", "golang", "root", scope.Root, "error", err)
			return f.enrichASTFallback(ctx, scope, dirtySet)
		}
		return spi.SemanticUnit{}, err
	}

	// Partition loaded packages cleanly so test variants do not duplicate production files.
	var (
		prodPkgs   []*packages.Package
		loadedPkgs []*packages.Package
		pkgNames   = make(map[string]struct{})
	)
	for _, p := range pkgs {
		if p == nil || p.Fset == nil || p.TypesInfo == nil {
			continue
		}
		if p.ForTest != "" && strings.HasSuffix(p.PkgPath, ".test") {
			continue // synthetic testmain package
		}
		loadedPkgs = append(loadedPkgs, p)
		if p.ForTest == "" {
			prodPkgs = append(prodPkgs, p)
		}
		pkgNames[p.PkgPath] = struct{}{}
	}

	unit := spi.SemanticUnit{
		Language: "go",
		ConfigID: scope.ConfigID,
	}
	for pk := range pkgNames {
		unit.Packages = append(unit.Packages, pk)
	}
	sort.Strings(unit.Packages)

	var inScopePkgPaths map[string]bool
	if len(dirtySet) > 0 && len(dirtyPkgs) > 0 {
		inScopePkgPaths = buildInScopePkgPaths(scope, loadedPkgs)
		for _, p := range loadedPkgs {
			if p != nil && p.PkgPath != "" {
				delete(inScopePkgPaths, p.PkgPath)
			}
		}
	}
	symMap := make(map[string]model.Symbol)
	extSyms := make(map[string]model.Symbol)
	inScopeSymIDs := make(map[string]model.Layer)
	fileLayerBySym := make(map[string]model.Layer)
	symFileByID := make(map[string]string)
	anonFieldSymByObj := make(map[*types.Var]string)

	ensureExternal := func(symID, name, kind, langKind, pkgPath string) {
		if _, exists := inScopeSymIDs[symID]; exists {
			return
		}
		if _, exists := extSyms[symID]; exists {
			return
		}
		extSyms[symID] = model.Symbol{
			SymbolID:      symID,
			Language:      "go",
			Kind:          "external",
			LangKind:      langKind,
			SubKind:       kind,
			Name:          name,
			SimpleName:    identity.SimpleName(symID),
			QualifiedName: pkgPath + ":" + name,
			Layer:         model.LayerOutside,
			Visibility:    isExportedIdent(name),
			SearchTokens:  splitSearchTokens(name, pkgPath),
			Provenance:    spi.TierCompilerVerified,
			IsReachable:   true,
		}
	}

	// Track per-file decls and resolved bodies.
	type bodyItem struct {
		pkg        *packages.Package
		file       *ast.File
		relPath    string
		layer      model.Layer
		decl       *ast.FuncDecl
		ownerSymID string
		emitBody   bool
	}
	var bodies []bodyItem
	type semanticUseTask struct {
		pkg                   *packages.Package
		node                  ast.Node
		ownerSymID            string
		includeCallsAndFields bool
	}
	var declUseTasks []semanticUseTask
	type interfaceCandidate struct {
		ifaceID string
		iface   *types.Interface
		pkgPath string
		layer   model.Layer
	}
	var ifaces []interfaceCandidate
	type namedTypeCandidate struct {
		symID   string
		typ     types.Type
		fset    *token.FileSet
		fileRel string
		layer   model.Layer
	}
	var namedTypes []namedTypeCandidate

	type funcRegTarget struct {
		symID   string
		name    string
		pkgPath string
	}
	type pendingRegEdge struct {
		srcSymID string
		srcFile  string
		line     int
		target   funcRegTarget
	}
	varRegs := make(map[string][]funcRegTarget)
	varRegSeen := make(map[string]map[string]bool)
	var pendingRegEdges []pendingRegEdge

	addFuncReg := func(varKey string, fn *types.Func, srcSymID, srcFile string, line int) {
		if varKey == "" || fn == nil {
			return
		}
		fn = fn.Origin()
		calleeID := formatTypeFuncSymbolID(fn)
		if calleeID == "" {
			return
		}
		pkgPath := "builtin"
		if fn.Pkg() != nil && fn.Pkg().Path() != "" {
			pkgPath = fn.Pkg().Path()
		}
		tgt := funcRegTarget{symID: calleeID, name: fn.Name(), pkgPath: pkgPath}
		if varRegSeen[varKey] == nil {
			varRegSeen[varKey] = make(map[string]bool)
		}
		if !varRegSeen[varKey][calleeID] {
			varRegSeen[varKey][calleeID] = true
			varRegs[varKey] = append(varRegs[varKey], tgt)
		}
		if srcSymID != "" {
			pendingRegEdges = append(pendingRegEdges, pendingRegEdge{
				srcSymID: srcSymID,
				srcFile:  srcFile,
				line:     line,
				target:   tgt,
			})
		}
	}

	// Pass 1: Collect declarations for all in-scope files in loaded packages.
	for _, p := range loadedPkgs {
		isInternalTestVariant := p.ForTest != "" && !strings.HasSuffix(p.PkgPath, "_test")
		pkgMod := p.PkgPath
		pkgAttr := ""
		if p.Name != "" && p.Name != filepath.Base(pkgMod) {
			pkgAttr = p.Name
		}
		setInScopeSym := func(sym model.Symbol) {
			if pkgAttr != "" {
				sym.AttrsJSON = withPkgAttr(sym.AttrsJSON, pkgAttr)
			}
			symMap[sym.SymbolID] = sym
		}

		for _, file := range p.Syntax {
			if file == nil {
				continue
			}
			fname := p.Fset.Position(file.Pos()).Filename
			relPath := normalizeRelPath(scope.Root, fname)
			sf, ok := scopedByPath[relPath]
			if !ok {
				continue
			}
			if isInternalTestVariant && sf.Layer != model.LayerTest {
				continue
			}
			emit := len(dirtySet) == 0 || dirtySet[relPath]
			layer := sf.Layer
			if layer == "" {
				layer = model.LayerProduction
			}

			var initOrd, blankOrd, blankVarOrd int
			pkgLevelStructTypes := make(map[*ast.StructType]bool)
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if s.Name == nil {
								continue
							}
							kind := "type"
							langKind := "Go Type"
							var ifaceObj *types.Interface
							switch st := s.Type.(type) {
							case *ast.StructType:
								langKind = "Go Struct"
								pkgLevelStructTypes[st] = true
							case *ast.InterfaceType:
								kind = "interface"
								langKind = "Go Interface"
								if def := p.TypesInfo.Defs[s.Name]; def != nil {
									if iface, ok := def.Type().Underlying().(*types.Interface); ok {
										ifaceObj = iface
									}
								}
								_ = st
							}
							symID := identity.Format(identity.Parts{
								Lang:       identity.LangGo,
								ModuleID:   pkgMod,
								SymbolPath: s.Name.Name,
							})
							inScopeSymIDs[symID] = layer
							fileLayerBySym[symID] = layer
							symFileByID[symID] = relPath

							if def := p.TypesInfo.Defs[s.Name]; def != nil {
								if ifaceObj != nil {
									ifaces = append(ifaces, interfaceCandidate{
										ifaceID: symID,
										iface:   ifaceObj,
										pkgPath: pkgMod,
										layer:   layer,
									})
								} else if kind == "type" {
									namedTypes = append(namedTypes, namedTypeCandidate{
										symID:   symID,
										typ:     def.Type(),
										fset:    p.Fset,
										fileRel: relPath,
										layer:   layer,
									})
								}
							}

							if emit {
								doc := s.Doc
								if doc == nil && len(d.Specs) == 1 {
									doc = d.Doc
								}
								setInScopeSym(model.Symbol{
									SymbolID:      symID,
									Language:      "go",
									Kind:          kind,
									LangKind:      langKind,
									Name:          s.Name.Name,
									SimpleName:    s.Name.Name,
									QualifiedName: pkgMod + ":" + s.Name.Name,
									FilePath:      relPath,
									StartLine:     posLine(p.Fset, s.Pos()),
									EndLine:       posLine(p.Fset, s.End()),
									StartByte:     posOffset(p.Fset, s.Pos()),
									EndByte:       posOffset(p.Fset, s.End()),
									Layer:         layer,
									Visibility:    isExportedIdent(s.Name.Name),
									Signature:     "type " + s.Name.Name,
									DocSummary:    docSummary(doc),
									SearchTokens:  splitSearchTokens(s.Name.Name),
									Provenance:    spi.TierCompilerVerified,
									IsReachable:   true,
								})
								if s.TypeParams != nil {
									declUseTasks = append(declUseTasks, semanticUseTask{
										pkg:        p,
										node:       s.TypeParams,
										ownerSymID: symID,
									})
								}
								if s.Type != nil {
									declUseTasks = append(declUseTasks, semanticUseTask{
										pkg:        p,
										node:       s.Type,
										ownerSymID: symID,
									})
								}
							}

							// Fields and interface methods.
							switch body := s.Type.(type) {
							case *ast.StructType:
								if body.Fields != nil {
									for _, field := range body.Fields.List {
										for _, fname := range field.Names {
											if fname.Name == "_" {
												continue
											}
											fPath := s.Name.Name + "." + fname.Name
											fID := identity.Format(identity.Parts{
												Lang:       identity.LangGo,
												ModuleID:   pkgMod,
												SymbolPath: fPath,
											})
											inScopeSymIDs[fID] = layer
											fileLayerBySym[fID] = layer
											symFileByID[fID] = relPath
											if emit {
												sig := fname.Name + " " + exprStringCompact(field.Type)
												if def := p.TypesInfo.Defs[fname]; def != nil {
													sig = fname.Name + " " + types.TypeString(def.Type(), types.RelativeTo(p.Types))
												}
												setInScopeSym(model.Symbol{
													SymbolID:      fID,
													Language:      "go",
													Kind:          "field",
													LangKind:      "Go Field",
													Name:          fname.Name,
													SimpleName:    fname.Name,
													QualifiedName: pkgMod + ":" + fPath,
													FilePath:      relPath,
													StartLine:     posLine(p.Fset, field.Pos()),
													EndLine:       posLine(p.Fset, field.End()),
													StartByte:     posOffset(p.Fset, field.Pos()),
													EndByte:       posOffset(p.Fset, field.End()),
													Layer:         layer,
													Visibility:    isExportedIdent(fname.Name),
													Signature:     sig,
													DocSummary:    docSummary(field.Doc),
													SearchTokens:  splitSearchTokens(fname.Name, s.Name.Name),
													Provenance:    spi.TierCompilerVerified,
													IsReachable:   true,
												})
											}
										}
									}
								}
							case *ast.InterfaceType:
								if body.Methods != nil {
									for _, m := range body.Methods.List {
										for _, mname := range m.Names {
											mPath := s.Name.Name + "." + mname.Name
											mID := identity.Format(identity.Parts{
												Lang:       identity.LangGo,
												ModuleID:   pkgMod,
												SymbolPath: mPath,
											})
											inScopeSymIDs[mID] = layer
											fileLayerBySym[mID] = layer
											symFileByID[mID] = relPath
											if emit {
												sig := mname.Name + exprStringCompact(m.Type)
												if def := p.TypesInfo.Defs[mname]; def != nil {
													sig = mname.Name + strings.TrimPrefix(types.TypeString(def.Type(), types.RelativeTo(p.Types)), "func")
												}
												setInScopeSym(model.Symbol{
													SymbolID:      mID,
													Language:      "go",
													Kind:          "callable",
													LangKind:      "Go Interface Method",
													Name:          mname.Name,
													SimpleName:    mname.Name,
													QualifiedName: pkgMod + ":" + mPath,
													FilePath:      relPath,
													StartLine:     posLine(p.Fset, m.Pos()),
													EndLine:       posLine(p.Fset, m.End()),
													StartByte:     posOffset(p.Fset, m.Pos()),
													EndByte:       posOffset(p.Fset, m.End()),
													Layer:         layer,
													Visibility:    isExportedIdent(mname.Name),
													Signature:     sig,
													DocSummary:    docSummary(m.Doc),
													SearchTokens:  splitSearchTokens(mname.Name, s.Name.Name),
													Provenance:    spi.TierCompilerVerified,
													IsReachable:   true,
												})
											}
										}
									}
								}
							}

						case *ast.ValueSpec:
							kind := "variable"
							langKind := "Go Variable"
							if d.Tok == token.CONST {
								kind = "constant"
								langKind = "Go Constant"
							}
							doc := s.Doc
							if doc == nil && len(d.Specs) == 1 {
								doc = d.Doc
							}
							for idx, ident := range s.Names {
								if ident == nil {
									continue
								}
								if ident.Name == "_" {
									if d.Tok != token.VAR {
										continue
									}
									blankVarOrd++
									localDisamb := fmt.Sprintf("%s:_var:%d", relPath, blankVarOrd)
									symID := identity.Format(identity.Parts{
										Lang:        identity.LangGo,
										ModuleID:    pkgMod,
										SymbolPath:  "_",
										LocalDisamb: localDisamb,
									})
									inScopeSymIDs[symID] = layer
									fileLayerBySym[symID] = layer
									symFileByID[symID] = relPath
									if emit {
										sig := "var _"
										if s.Type != nil {
											sig += " " + exprStringCompact(s.Type)
										}
										setInScopeSym(model.Symbol{
											SymbolID:      symID,
											Language:      "go",
											Kind:          "variable",
											LangKind:      "Go Blank Variable",
											Name:          "_",
											SimpleName:    "_",
											QualifiedName: pkgMod + ":_@" + localDisamb,
											FilePath:      relPath,
											StartLine:     posLine(p.Fset, ident.Pos()),
											EndLine:       posLine(p.Fset, s.End()),
											StartByte:     posOffset(p.Fset, ident.Pos()),
											EndByte:       posOffset(p.Fset, s.End()),
											Layer:         layer,
											Visibility:    "unexported",
											Signature:     sig,
											DocSummary:    docSummary(doc),
											Provenance:    spi.TierCompilerVerified,
											IsReachable:   true,
										})
										if s.Type != nil {
											declUseTasks = append(declUseTasks, semanticUseTask{
												pkg:                   p,
												node:                  s.Type,
												ownerSymID:            symID,
												includeCallsAndFields: true,
											})
										}
										var valExpr ast.Expr
										if idx < len(s.Values) {
											valExpr = s.Values[idx]
										} else if len(s.Values) == 1 {
											valExpr = s.Values[0]
										}
										if valExpr != nil {
											declUseTasks = append(declUseTasks, semanticUseTask{
												pkg:                   p,
												node:                  valExpr,
												ownerSymID:            symID,
												includeCallsAndFields: true,
											})
										}
									}
									continue
								}
								symID := identity.Format(identity.Parts{
									Lang:       identity.LangGo,
									ModuleID:   pkgMod,
									SymbolPath: ident.Name,
								})
								inScopeSymIDs[symID] = layer
								fileLayerBySym[symID] = layer
								symFileByID[symID] = relPath
								if d.Tok == token.VAR && idx < len(s.Values) && s.Values[idx] != nil {
									if vr, ok := p.TypesInfo.Defs[ident].(*types.Var); ok && vr != nil {
										varKey := formatTypeVarSymbolID(vr, "")
										collectCompositeFuncRegs(p, s.Values[idx], varKey, symID, relPath, addFuncReg)
									}
								}
								if emit {
									sig := d.Tok.String() + " " + ident.Name
									if def := p.TypesInfo.Defs[ident]; def != nil && def.Type() != nil {
										sig += " " + types.TypeString(def.Type(), types.RelativeTo(p.Types))
									}
									setInScopeSym(model.Symbol{
										SymbolID:      symID,
										Language:      "go",
										Kind:          kind,
										LangKind:      langKind,
										Name:          ident.Name,
										SimpleName:    ident.Name,
										QualifiedName: pkgMod + ":" + ident.Name,
										FilePath:      relPath,
										StartLine:     posLine(p.Fset, ident.Pos()),
										EndLine:       posLine(p.Fset, s.End()),
										StartByte:     posOffset(p.Fset, ident.Pos()),
										EndByte:       posOffset(p.Fset, s.End()),
										Layer:         layer,
										Visibility:    isExportedIdent(ident.Name),
										Signature:     sig,
										DocSummary:    docSummary(doc),
										SearchTokens:  splitSearchTokens(ident.Name),
										Provenance:    spi.TierCompilerVerified,
										IsReachable:   true,
									})
									if s.Type != nil {
										declUseTasks = append(declUseTasks, semanticUseTask{
											pkg:                   p,
											node:                  s.Type,
											ownerSymID:            symID,
											includeCallsAndFields: true,
										})
									}
									var valExpr ast.Expr
									if idx < len(s.Values) {
										valExpr = s.Values[idx]
									} else if len(s.Values) == 1 {
										valExpr = s.Values[0]
									}
									if valExpr != nil {
										declUseTasks = append(declUseTasks, semanticUseTask{
											pkg:                   p,
											node:                  valExpr,
											ownerSymID:            symID,
											includeCallsAndFields: true,
										})
									}
								}
							}
						}
					}

				case *ast.FuncDecl:
					if d.Name == nil {
						continue
					}
					var symPath, localDisamb, langKind string
					if d.Recv != nil && len(d.Recv.List) > 0 {
						recvStr := formatRecvTypeAST(d.Recv.List[0].Type)
						symPath = goFuncSymbolPath(recvStr, d.Name.Name)
						langKind = "Go Method"
					} else {
						symPath = d.Name.Name
						langKind = "Go Function"
						switch d.Name.Name {
						case "init":
							initOrd++
							localDisamb = fmt.Sprintf("%s:%d", relPath, initOrd)
						case "_":
							blankOrd++
							localDisamb = fmt.Sprintf("%s:_fn:%d", relPath, blankOrd)
						}
					}
					symID := identity.Format(identity.Parts{
						Lang:        identity.LangGo,
						ModuleID:    pkgMod,
						SymbolPath:  symPath,
						LocalDisamb: localDisamb,
					})
					inScopeSymIDs[symID] = layer
					fileLayerBySym[symID] = layer
					symFileByID[symID] = relPath

					if emit {
						qname := pkgMod + ":" + symPath
						if localDisamb != "" {
							qname += "@" + localDisamb
						}
						sig := formatFuncSignatureAST(d)
						if def := p.TypesInfo.Defs[d.Name]; def != nil {
							sig = types.TypeString(def.Type(), types.RelativeTo(p.Types))
						}
						setInScopeSym(model.Symbol{
							SymbolID:      symID,
							Language:      "go",
							Kind:          "callable",
							LangKind:      langKind,
							Name:          d.Name.Name,
							SimpleName:    d.Name.Name,
							QualifiedName: qname,
							FilePath:      relPath,
							StartLine:     posLine(p.Fset, d.Pos()),
							EndLine:       posLine(p.Fset, d.End()),
							StartByte:     posOffset(p.Fset, d.Pos()),
							EndByte:       posOffset(p.Fset, d.End()),
							Layer:         layer,
							Visibility:    isExportedIdent(d.Name.Name),
							Signature:     sig,
							DocSummary:    docSummary(d.Doc),
							SearchTokens:  splitSearchTokens(d.Name.Name, symPath),
							Provenance:    spi.TierCompilerVerified,
							IsReachable:   true,
						})
						if d.Recv != nil {
							declUseTasks = append(declUseTasks, semanticUseTask{
								pkg:        p,
								node:       d.Recv,
								ownerSymID: symID,
							})
						}
						if d.Type != nil {
							declUseTasks = append(declUseTasks, semanticUseTask{
								pkg:        p,
								node:       d.Type,
								ownerSymID: symID,
							})
						}
						if d.Body != nil {
							extractLocalTypesAST(p.Fset, d.Body, pkgMod, symPath, relPath, layer, func(sym model.Symbol) {
								sym.Provenance = spi.TierCompilerVerified
								inScopeSymIDs[sym.SymbolID] = layer
								fileLayerBySym[sym.SymbolID] = layer
								symFileByID[sym.SymbolID] = relPath
								setInScopeSym(sym)
							})
						}
					}
					if d.Body != nil {
						bodies = append(bodies, bodyItem{
							pkg:        p,
							file:       file,
							relPath:    relPath,
							layer:      layer,
							decl:       d,
							ownerSymID: symID,
							emitBody:   emit,
						})
					}
				}
			}

			// Index fields of anonymous (and non-package-level) structs so selector
			// reads/writes and composite literals resolve to deterministic symbols.
			ast.Inspect(file, func(n ast.Node) bool {
				st, ok := n.(*ast.StructType)
				if !ok || st.Fields == nil || pkgLevelStructTypes[st] {
					return true
				}
				for _, field := range st.Fields.List {
					if field == nil {
						continue
					}
					for _, fIdent := range field.Names {
						if fIdent == nil || fIdent.Name == "_" {
							continue
						}
						def, ok := p.TypesInfo.Defs[fIdent].(*types.Var)
						if !ok || def == nil || !def.IsField() {
							continue
						}
						line := posLine(p.Fset, fIdent.Pos())
						disamb := fmt.Sprintf("%s:%d", relPath, line)
						fID := identity.Format(identity.Parts{
							Lang:        identity.LangGo,
							ModuleID:    pkgMod,
							SymbolPath:  fIdent.Name,
							LocalDisamb: disamb,
						})
						inScopeSymIDs[fID] = layer
						fileLayerBySym[fID] = layer
						symFileByID[fID] = relPath
						anonFieldSymByObj[originVar(def)] = fID
						if emit {
							sig := fIdent.Name + " " + types.TypeString(def.Type(), types.RelativeTo(p.Types))
							setInScopeSym(model.Symbol{
								SymbolID:      fID,
								Language:      "go",
								Kind:          "field",
								LangKind:      "Go Anonymous Struct Field",
								Name:          fIdent.Name,
								SimpleName:    fIdent.Name,
								QualifiedName: pkgMod + ":" + fIdent.Name + "@" + disamb,
								FilePath:      relPath,
								StartLine:     line,
								EndLine:       posLine(p.Fset, field.End()),
								StartByte:     posOffset(p.Fset, fIdent.Pos()),
								EndByte:       posOffset(p.Fset, field.End()),
								Layer:         layer,
								Visibility:    isExportedIdent(fIdent.Name),
								Signature:     sig,
								DocSummary:    docSummary(field.Doc),
								SearchTokens:  splitSearchTokens(fIdent.Name),
								Provenance:    spi.TierCompilerVerified,
								IsReachable:   true,
							})
						}
					}
				}
				return true
			})
		}
	}

	edgeSeen := make(map[string]int)
	addEdge := func(e spi.EdgeSpec) {
		if e.SrcSymbolID == "" || e.DstSymbolID == "" {
			return
		}
		if e.SrcSymbolID == e.DstSymbolID {
			srcSym, ok := symMap[e.SrcSymbolID]
			if !ok || e.Line <= 0 || e.Line == srcSym.StartLine {
				return
			}
			switch e.KindID {
			case model.EdgeCalls, model.EdgeSpawns, model.EdgeInvokes, model.EdgeReferences, model.EdgeUsesType:
			default:
				return
			}
		}
		if e.Count <= 0 {
			e.Count = 1
		}
		srcLayer, okS := fileLayerBySym[e.SrcSymbolID]
		if !okS {
			srcLayer = model.LayerOutside
		}
		dstLayer, okD := fileLayerBySym[e.DstSymbolID]
		if !okD {
			dstLayer = model.LayerOutside
		}
		e.IsCrossLayer = (srcLayer != model.LayerProduction && srcLayer != model.LayerGenerated) ||
			(dstLayer != model.LayerProduction && dstLayer != model.LayerGenerated)
		key := fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
		if idx, exists := edgeSeen[key]; exists {
			if e.Provenance > unit.Edges[idx].Provenance {
				unit.Edges[idx].Provenance = e.Provenance
			}
			return
		}
		edgeSeen[key] = len(unit.Edges)
		unit.Edges = append(unit.Edges, e)
	}

	// Pass 2: Implements edges between concrete types and interfaces in scope,
	// and Extends edges for embedded struct/interface fields.
	for _, nt := range namedTypes {
		if nt.typ == nil {
			continue
		}
		if st, ok := nt.typ.Underlying().(*types.Struct); ok {
			for i := 0; i < st.NumFields(); i++ {
				f := st.Field(i)
				if !f.Embedded() {
					continue
				}
				ft := types.Unalias(f.Type())
				if ptr, isPtr := ft.(*types.Pointer); isPtr {
					ft = types.Unalias(ptr.Elem())
				}
				embNamed, ok := ft.(*types.Named)
				if !ok || embNamed.Obj() == nil {
					continue
				}
				embNamed = embNamed.Origin()
				obj := embNamed.Obj()
				pkgPath := "builtin"
				if obj.Pkg() != nil && obj.Pkg().Path() != "" {
					pkgPath = obj.Pkg().Path()
				}
				embID := identity.Format(identity.Parts{
					Lang:       identity.LangGo,
					ModuleID:   pkgPath,
					SymbolPath: obj.Name(),
				})
				if len(dirtySet) == 0 || dirtySet[nt.fileRel] || (symFileByID[embID] != "" && dirtySet[symFileByID[embID]]) {
					extKind := "type"
					extLangKind := "Go External Type"
					switch embNamed.Underlying().(type) {
					case *types.Struct:
						extLangKind = "Go External Struct"
					case *types.Interface:
						extKind = "interface"
						extLangKind = "Go External Interface"
					}
					ensureExternal(embID, obj.Name(), extKind, extLangKind, pkgPath)
					addEdge(spi.EdgeSpec{
						SrcSymbolID:  nt.symID,
						DstSymbolID:  embID,
						KindID:       model.EdgeExtends,
						Line:         posLine(nt.fset, f.Pos()),
						Provenance:   spi.TierCompilerVerified,
						DispatchKind: "embed",
					})
				}
			}
		}
		ptrTyp := types.NewPointer(nt.typ)
		for _, ic := range ifaces {
			if ic.iface == nil || ic.iface.NumMethods() == 0 {
				continue
			}
			if types.Implements(nt.typ, ic.iface) || types.Implements(ptrTyp, ic.iface) {
				if len(dirtySet) == 0 || dirtySet[nt.fileRel] {
					addEdge(spi.EdgeSpec{
						SrcSymbolID: nt.symID,
						DstSymbolID: ic.ifaceID,
						KindID:      model.EdgeImplements,
						Provenance:  spi.TierCompilerVerified,
					})
				}
			}
		}
	}

	// Pass 3: Function body analysis (calls, invokes, field reads/writes, concurrency,
	// function-value registries, field-channel aliasing, StmtFacts, unresolved).
	type funcValueCallSite struct {
		callerSymID string
		callerFile  string
		varKey      string
		line        int
	}
	type chanOpSite struct {
		symID   string
		fileRel string
		line    int
	}
	var funcValCalls []funcValueCallSite
	chanSends := make(map[string][]chanOpSite)
	chanRecvs := make(map[string][]chanOpSite)

	invokedIfaces := make(map[string]bool)
	for _, b := range bodies {
		res := analyzeBodySemantic(b.pkg, b.decl.Body, b.ownerSymID, b.layer, b.emitBody, anonFieldSymByObj, ensureExternal)
		if b.emitBody {
			unit.StmtFacts = append(unit.StmtFacts, res.facts...)
			for _, e := range res.edges {
				addEdge(e)
			}
			collectSemanticUseEdges(b.pkg, b.decl.Body, b.ownerSymID, inScopeSymIDs, inScopePkgPaths, anonFieldSymByObj, false, ensureExternal, addEdge)
			unit.UnresolvedRefs = append(unit.UnresolvedRefs, res.unres...)
			for id := range res.invoked {
				invokedIfaces[id] = true
			}
		}
		for _, reg := range res.funcRegs {
			addFuncReg(reg.varKey, reg.fn, b.ownerSymID, b.relPath, reg.line)
		}
		for _, fc := range res.funcValCalls {
			funcValCalls = append(funcValCalls, funcValueCallSite{
				callerSymID: b.ownerSymID,
				callerFile:  b.relPath,
				varKey:      fc.varKey,
				line:        fc.line,
			})
		}
		for _, cs := range res.chanFieldSends {
			chanSends[cs.chID] = append(chanSends[cs.chID], chanOpSite{
				symID:   b.ownerSymID,
				fileRel: b.relPath,
				line:    cs.line,
			})
		}
		for _, cr := range res.chanFieldRecvs {
			chanRecvs[cr.chID] = append(chanRecvs[cr.chID], chanOpSite{
				symID:   b.ownerSymID,
				fileRel: b.relPath,
				line:    cr.line,
			})
		}
	}
	for _, task := range declUseTasks {
		collectSemanticUseEdges(task.pkg, task.node, task.ownerSymID, inScopeSymIDs, inScopePkgPaths, anonFieldSymByObj, task.includeCallsAndFields, ensureExternal, addEdge)
	}

	// Emit EdgeRegisters (func_value) from variable/initializer symbols to registered callees.
	for _, pr := range pendingRegEdges {
		dstFile := symFileByID[pr.target.symID]
		if len(dirtySet) == 0 || dirtySet[pr.srcFile] || (dstFile != "" && dirtySet[dstFile]) {
			ensureExternal(pr.target.symID, pr.target.name, "callable", "Go External Callable", pr.target.pkgPath)
			addEdge(spi.EdgeSpec{
				SrcSymbolID:  pr.srcSymID,
				DstSymbolID:  pr.target.symID,
				KindID:       model.EdgeRegisters,
				Line:         pr.line,
				Provenance:   spi.TierStaticFlow,
				DispatchKind: "func_value",
			})
		}
	}

	// Emit EdgeDispatchesTo (func_value) from m[k](...) callers to registered target functions.
	for _, fc := range funcValCalls {
		for _, tgt := range varRegs[fc.varKey] {
			dstFile := symFileByID[tgt.symID]
			if len(dirtySet) == 0 || dirtySet[fc.callerFile] || (dstFile != "" && dirtySet[dstFile]) {
				ensureExternal(tgt.symID, tgt.name, "callable", "Go External Callable", tgt.pkgPath)
				addEdge(spi.EdgeSpec{
					SrcSymbolID:  fc.callerSymID,
					DstSymbolID:  tgt.symID,
					KindID:       model.EdgeDispatchesTo,
					Line:         fc.line,
					Provenance:   spi.TierStaticFlow,
					DispatchKind: "func_value",
				})
			}
		}
	}

	// Emit EdgeTriggers (chan_field) from senders on a channel field C to receivers on C.
	for chID, sends := range chanSends {
		recvs := chanRecvs[chID]
		if len(recvs) == 0 {
			continue
		}
		for _, s := range sends {
			for _, r := range recvs {
				if s.symID == r.symID {
					continue
				}
				if len(dirtySet) == 0 || dirtySet[s.fileRel] || dirtySet[r.fileRel] {
					addEdge(spi.EdgeSpec{
						SrcSymbolID:  s.symID,
						DstSymbolID:  r.symID,
						KindID:       model.EdgeTriggers,
						Line:         s.line,
						Provenance:   spi.TierStaticFlow,
						DispatchKind: "chan_field",
					})
				}
			}
		}
	}

	// Pass 4: SSA + VTA dynamic dispatch (or CHA fallback when no entrypoint or VTA unavailable).
	vtaResolved := make(map[string]map[string]bool) // ifaceMethodID -> concreteMethodID
	hasEntry := len(scope.EntryPoints) > 0
	if hasEntry && len(prodPkgs) > 0 {
		vtaEdges, resolvedMap := runVTA(prodPkgs, inScopeSymIDs, symFileByID, dirtySet, ensureExternal)
		for ifaceID, targets := range resolvedMap {
			if vtaResolved[ifaceID] == nil {
				vtaResolved[ifaceID] = make(map[string]bool)
			}
			for t := range targets {
				vtaResolved[ifaceID][t] = true
			}
		}
		for _, e := range vtaEdges {
			addEdge(e)
		}
	}

	// CHA fallback:
	// - When no entry points exist, emit TierTypeHierarchy candidates for all implementations.
	// - When entry points exist, only emit TierTypeHierarchy for invoked interfaces that have no VTA targets
	//   (or unreached candidates, keeping VTA distinct via dispatch_kind="vta" vs "type_hierarchy").
	if !hasEntry {
		for _, ic := range ifaces {
			if ic.iface == nil || ic.iface.NumMethods() == 0 {
				continue
			}
			for _, nt := range namedTypes {
				if nt.typ == nil {
					continue
				}
				var recvType types.Type
				if types.Implements(nt.typ, ic.iface) {
					recvType = nt.typ
				} else if types.Implements(types.NewPointer(nt.typ), ic.iface) {
					recvType = types.NewPointer(nt.typ)
				}
				if recvType == nil {
					continue
				}
				for i := 0; i < ic.iface.NumMethods(); i++ {
					im := ic.iface.Method(i)
					ifaceMethodID := identity.Format(identity.Parts{
						Lang:       identity.LangGo,
						ModuleID:   ic.pkgPath,
						SymbolPath: strings.TrimPrefix(ic.ifaceID, "go:"+ic.pkgPath+":") + "." + im.Name(),
					})
					selObj, _, _ := types.LookupFieldOrMethod(recvType, true, im.Pkg(), im.Name())
					if fn, ok := selObj.(*types.Func); ok {
						concID := formatTypeFuncSymbolID(fn)
						if len(dirtySet) == 0 || dirtySet[nt.fileRel] {
							addEdge(spi.EdgeSpec{
								SrcSymbolID:  ifaceMethodID,
								DstSymbolID:  concID,
								KindID:       model.EdgeDispatchesTo,
								Provenance:   spi.TierTypeHierarchy,
								DispatchKind: "type_hierarchy",
							})
						}
					}
				}
			}
		}
	} else {
		// Record CHA fallback candidates only for invoked interfaces that received 0 VTA targets.
		for _, ic := range ifaces {
			if ic.iface == nil || ic.iface.NumMethods() == 0 {
				continue
			}
			for i := 0; i < ic.iface.NumMethods(); i++ {
				im := ic.iface.Method(i)
				ifaceMethodID := identity.Format(identity.Parts{
					Lang:       identity.LangGo,
					ModuleID:   ic.pkgPath,
					SymbolPath: strings.TrimPrefix(ic.ifaceID, "go:"+ic.pkgPath+":") + "." + im.Name(),
				})
				if !invokedIfaces[ifaceMethodID] || len(vtaResolved[ifaceMethodID]) > 0 {
					continue
				}
				for _, nt := range namedTypes {
					if nt.typ == nil {
						continue
					}
					var recvType types.Type
					if types.Implements(nt.typ, ic.iface) {
						recvType = nt.typ
					} else if types.Implements(types.NewPointer(nt.typ), ic.iface) {
						recvType = types.NewPointer(nt.typ)
					}
					if recvType == nil {
						continue
					}
					selObj, _, _ := types.LookupFieldOrMethod(recvType, true, im.Pkg(), im.Name())
					if fn, ok := selObj.(*types.Func); ok {
						concID := formatTypeFuncSymbolID(fn)
						if len(dirtySet) == 0 || dirtySet[nt.fileRel] {
							addEdge(spi.EdgeSpec{
								SrcSymbolID:  ifaceMethodID,
								DstSymbolID:  concID,
								KindID:       model.EdgeDispatchesTo,
								Provenance:   spi.TierTypeHierarchy,
								DispatchKind: "type_hierarchy",
							})
						}
					}
				}
			}
		}
	}

	// Pass 5: Static safety, liveness, logic, and security rules via rules.Analyzer.
	if len(prodPkgs) > 0 {
		analyzer := &rules.Analyzer{IncludeTests: false, IncludeGenerated: false}
		rawFindings := analyzer.AnalyzeGoPackages(prodPkgs)
		qnameToSymID := make(map[string]string, len(symMap))
		for id, sym := range symMap {
			if sym.Kind == "callable" {
				qnameToSymID[sym.QualifiedName] = id
			}
		}
		for _, f := range rawFindings {
			relF := normalizeRelPath(scope.Root, f.FilePath)
			if len(dirtySet) > 0 && !dirtySet[relF] {
				continue
			}
			symID := qnameToSymID[f.SymbolQName]
			if symID == "" {
				// Best-effort match by SymbolQName with canonical format.
				symID = "go:" + f.SymbolQName
			}
			unit.Findings = append(unit.Findings, spi.DiagnosticFinding{
				SymbolID:    symID,
				SymbolQName: f.SymbolQName,
				Category:    f.Category,
				RuleID:      f.RuleID,
				Severity:    f.Severity,
				FilePath:    relF,
				FileLine:    f.FileLine,
				Evidence:    f.Evidence,
				Witness:     append([]string(nil), f.Witness...),
				Provenance:  spi.ProvenanceTier(f.Provenance),
			})
		}
	}

	for id, sym := range extSyms {
		if _, exists := symMap[id]; !exists {
			symMap[id] = sym
		}
	}
	unit.Symbols = make([]model.Symbol, 0, len(symMap))
	for _, sym := range symMap {
		unit.Symbols = append(unit.Symbols, sym)
	}
	sortSymbolsDeterministic(unit.Symbols)
	sortEdgesDeterministic(unit.Edges)
	sortFindingsDeterministic(unit.Findings)
	return unit, nil
}

type bodyFuncReg struct {
	varKey string
	fn     *types.Func
	line   int
}

type bodyFuncValCall struct {
	varKey string
	line   int
}

type bodyChanOp struct {
	chID string
	line int
}

type bodyAnalysisResult struct {
	facts          []spi.StmtFactSpec
	edges          []spi.EdgeSpec
	unres          []spi.UnresolvedRefSpec
	invoked        map[string]bool
	funcRegs       []bodyFuncReg
	funcValCalls   []bodyFuncValCall
	chanFieldSends []bodyChanOp
	chanFieldRecvs []bodyChanOp
}

func analyzeBodySemantic(
	pkg *packages.Package,
	body *ast.BlockStmt,
	ownerSymID string,
	layer model.Layer,
	emitBody bool,
	anonFieldSymByObj map[*types.Var]string,
	ensureExternal func(symID, name, kind, langKind, pkgPath string),
) bodyAnalysisResult {
	res := bodyAnalysisResult{
		invoked: make(map[string]bool),
	}
	ensureExt := func(symID, name, kind, langKind, pkgPath string) {
		if emitBody && ensureExternal != nil {
			ensureExternal(symID, name, kind, langKind, pkgPath)
		}
	}

	fset := pkg.Fset
	var parentStack []int
	loopDepth := 0
	lockDepth := 0
	ord := 0

	currentFlags := func() uint32 {
		var fl uint32
		if loopDepth > 0 {
			fl |= model.FactFlagInLoop
		}
		if lockDepth > 0 {
			fl |= model.FactFlagUnderLock
		}
		return fl
	}
	parentOrd := func() int {
		if len(parentStack) == 0 {
			return -1
		}
		return parentStack[len(parentStack)-1]
	}
	pushFact := func(kind model.FactKindID, start, end int, targetID, meta string, flags uint32) int {
		if !emitBody {
			return -1
		}
		id := ord
		ord++
		res.facts = append(res.facts, spi.StmtFactSpec{
			OwnerSymbolID:  ownerSymID,
			StmtOrd:        id,
			ParentOrd:      parentOrd(),
			FactKind:       kind,
			StartLine:      start,
			EndLine:        end,
			TargetSymbolID: targetID,
			Flags:          flags,
			MetaTag:        meta,
		})
		return id
	}

	resolveSelectorField := func(sel *ast.SelectorExpr) (fieldID string, fieldName string) {
		return resolveSelectorFieldID(pkg, sel, anonFieldSymByObj, ensureExt)
	}

	type chanTarget struct {
		symID   string
		isField bool
	}
	localChanAlias := make(map[*types.Var]chanTarget)
	localFuncAlias := make(map[*types.Var]string)

	resolveChanOrVarTarget := func(expr ast.Expr) (string, bool) {
		if expr == nil || pkg.TypesInfo == nil {
			return "", false
		}
		switch x := unwrapParensExpr(expr).(type) {
		case *ast.SelectorExpr:
			fid, _ := resolveSelectorField(x)
			if fid != "" {
				return fid, true
			}
			if v, ok := pkg.TypesInfo.Uses[x.Sel].(*types.Var); ok && v.Pkg() != nil && !v.IsField() && isPackageLevelVar(v) {
				vid := formatTypeVarSymbolID(v, "")
				ensureExt(vid, v.Name(), "variable", "Go External Variable", v.Pkg().Path())
				return vid, false
			}
		case *ast.Ident:
			if v, ok := pkg.TypesInfo.Uses[x].(*types.Var); ok {
				if alias, ok := localChanAlias[v]; ok {
					return alias.symID, alias.isField
				}
				if v.Pkg() != nil && isPackageLevelVar(v) {
					vid := formatTypeVarSymbolID(v, "")
					ensureExt(vid, v.Name(), "variable", "Go External Variable", v.Pkg().Path())
					return vid, false
				}
			}
		}
		return "", false
	}

	// Track LHS expressions of assignments/incdec to distinguish writes from reads.
	writePos, _ := collectWriteAndCalleePositions(body)

	recordFuncReg := func(varKey string, fn *types.Func, _ string, _ string, line int) {
		if varKey == "" || fn == nil {
			return
		}
		res.funcRegs = append(res.funcRegs, bodyFuncReg{
			varKey: varKey,
			fn:     fn,
			line:   line,
		})
	}

	recordVarAssignment := func(lhs, rhs ast.Expr) {
		if lhs == nil || rhs == nil || pkg.TypesInfo == nil {
			return
		}
		uLhs := unwrapParensExpr(lhs)
		uRhs := unwrapParensExpr(rhs)

		// 1. Track local channel alias: ch := b.events
		if id, ok := uLhs.(*ast.Ident); ok {
			var v *types.Var
			if def, ok := pkg.TypesInfo.Defs[id].(*types.Var); ok {
				v = def
			} else if use, ok := pkg.TypesInfo.Uses[id].(*types.Var); ok {
				v = use
			}
			if v != nil {
				if chID, isField := resolveChanOrVarTarget(uRhs); chID != "" {
					localChanAlias[v] = chanTarget{symID: chID, isField: isField}
				}
				if idxRhs, ok := uRhs.(*ast.IndexExpr); ok {
					if srcKey := resolveVarKey(pkg, idxRhs.X, ownerSymID); srcKey != "" {
						localFuncAlias[v] = srcKey
					}
				}
			}
		}

		// 2. Map/slice index assignment: m[k] = handlerFn (or composite literal).
		if idxLhs, ok := uLhs.(*ast.IndexExpr); ok {
			if varKey := resolveVarKey(pkg, idxLhs.X, ownerSymID); varKey != "" {
				collectCompositeFuncRegs(pkg, uRhs, varKey, ownerSymID, "", recordFuncReg)
			}
			return
		}

		// 3. Direct composite literal assignment: m = map[K]func(){...} or r.handlers = ...
		if _, isComp := uRhs.(*ast.CompositeLit); isComp {
			if varKey := resolveVarKey(pkg, uLhs, ownerSymID); varKey != "" {
				collectCompositeFuncRegs(pkg, uRhs, varKey, ownerSymID, "", recordFuncReg)
			}
		}
	}

	recordCall := func(call *ast.CallExpr, inGoStmt bool) {
		line := posLine(fset, call.Pos())
		endLine := posLine(fset, call.End())

		// Handle builtin close(ch).
		if id, ok := call.Fun.(*ast.Ident); ok {
			if _, isBuiltin := pkg.TypesInfo.Uses[id].(*types.Builtin); isBuiltin {
				if id.Name == "close" && len(call.Args) == 1 {
					if chID, _ := resolveChanOrVarTarget(call.Args[0]); chID != "" {
						res.edges = append(res.edges, spi.EdgeSpec{
							SrcSymbolID: ownerSymID,
							DstSymbolID: chID,
							KindID:      model.EdgeCloses,
							Line:        line,
							Provenance:  spi.TierCompilerVerified,
						})
					}
				}
				pushFact(model.FactCallSite, line, endLine, "", id.Name, currentFlags())
				return
			}
		}

		fn, isIface := resolveCalledFuncInfo(pkg, call)
		if fn != nil {
			targetID := formatTypeFuncSymbolID(fn)
			pkgPath := "builtin"
			if fn.Pkg() != nil {
				pkgPath = fn.Pkg().Path()
			}
			ensureExt(targetID, fn.Name(), "callable", "Go External Callable", pkgPath)

			edgeKind := model.EdgeCalls
			if isIface {
				edgeKind = model.EdgeInvokes
				res.invoked[targetID] = true
			}
			res.edges = append(res.edges, spi.EdgeSpec{
				SrcSymbolID: ownerSymID,
				DstSymbolID: targetID,
				KindID:      edgeKind,
				Line:        line,
				Provenance:  spi.TierCompilerVerified,
			})
			if inGoStmt {
				res.edges = append(res.edges, spi.EdgeSpec{
					SrcSymbolID: ownerSymID,
					DstSymbolID: targetID,
					KindID:      model.EdgeSpawns,
					Line:        line,
					Provenance:  spi.TierCompilerVerified,
				})
			}

			// Lock acquire / release detection.
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && isSyncMutexMethod(fn) {
				lockTarget, _ := resolveChanOrVarTarget(sel.X)
				switch fn.Name() {
				case "Lock", "RLock":
					pushFact(model.FactLockAcq, line, endLine, lockTarget, fn.Name(), currentFlags())
					lockDepth++
					if lockTarget != "" {
						res.edges = append(res.edges, spi.EdgeSpec{
							SrcSymbolID: ownerSymID,
							DstSymbolID: lockTarget,
							KindID:      model.EdgeAcquiresLock,
							Line:        line,
							Provenance:  spi.TierCompilerVerified,
						})
					}
					return
				case "Unlock", "RUnlock":
					if lockDepth > 0 {
						lockDepth--
					}
					pushFact(model.FactLockRel, line, endLine, lockTarget, fn.Name(), currentFlags())
					if lockTarget != "" {
						res.edges = append(res.edges, spi.EdgeSpec{
							SrcSymbolID: ownerSymID,
							DstSymbolID: lockTarget,
							KindID:      model.EdgeReleasesLock,
							Line:        line,
							Provenance:  spi.TierCompilerVerified,
						})
					}
					return
				}
			}

			meta := fn.Name()
			if inGoStmt {
				meta = "call+go"
			}
			pushFact(model.FactCallSite, line, endLine, targetID, meta, currentFlags())
			return
		}

		// Function-value index call m[k](...), struct field call s.fn(...), or aliased local h := m[k]; h(...).
		switch fun := unwrapParensExpr(call.Fun).(type) {
		case *ast.IndexExpr:
			if varKey := resolveVarKey(pkg, fun.X, ownerSymID); varKey != "" {
				res.funcValCalls = append(res.funcValCalls, bodyFuncValCall{
					varKey: varKey,
					line:   line,
				})
			}
		case *ast.SelectorExpr:
			if varKey := resolveVarKey(pkg, fun, ownerSymID); varKey != "" {
				res.funcValCalls = append(res.funcValCalls, bodyFuncValCall{
					varKey: varKey,
					line:   line,
				})
			}
		case *ast.Ident:
			if v, ok := pkg.TypesInfo.Uses[fun].(*types.Var); ok {
				if srcKey := localFuncAlias[v]; srcKey != "" {
					res.funcValCalls = append(res.funcValCalls, bodyFuncValCall{
						varKey: srcKey,
						line:   line,
					})
				}
			}
		}

		// Dynamic call through function value, closure, or unresolved expr.
		written := exprStringCompact(call.Fun)
		if written != "" && emitBody {
			res.unres = append(res.unres, spi.UnresolvedRefSpec{
				SrcSymbolID:   ownerSymID,
				Line:          line,
				WrittenTarget: written,
				Reason:        "dynamic",
			})
		}
		pushFact(model.FactCallSite, line, endLine, "", written, currentFlags())
	}

	var walkExpr func(e ast.Expr)
	var walkStmt func(st ast.Stmt)

	walkExpr = func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				pushFact(model.FactClosureArg, posLine(fset, x.Pos()), posLine(fset, x.End()), "", "closure", currentFlags())
				if x.Body != nil {
					walkStmt(x.Body)
				}
				return false
			case *ast.CompositeLit:
				collectCompositeFuncRegs(pkg, x, "", ownerSymID, "", recordFuncReg)
			case *ast.CallExpr:
				recordCall(x, false)
			case *ast.SelectorExpr:
				if fid, _ := resolveSelectorField(x); fid != "" {
					kind := model.EdgeReadsField
					if writePos[x.Sel.Pos()] {
						kind = model.EdgeWritesField
					}
					res.edges = append(res.edges, spi.EdgeSpec{
						SrcSymbolID: ownerSymID,
						DstSymbolID: fid,
						KindID:      kind,
						Line:        posLine(fset, x.Sel.Pos()),
						Provenance:  spi.TierCompilerVerified,
					})
				}
			case *ast.UnaryExpr:
				if x.Op == token.ARROW {
					chID, isField := resolveChanOrVarTarget(x.X)
					line := posLine(fset, x.Pos())
					pushFact(model.FactChanRecv, line, posLine(fset, x.End()), chID, "chan_recv", currentFlags())
					if chID != "" {
						res.edges = append(res.edges, spi.EdgeSpec{
							SrcSymbolID: ownerSymID,
							DstSymbolID: chID,
							KindID:      model.EdgeRecvsFrom,
							Line:        line,
							Provenance:  spi.TierCompilerVerified,
						})
						if isField {
							res.chanFieldRecvs = append(res.chanFieldRecvs, bodyChanOp{chID: chID, line: line})
						}
					}
				}
			}
			return true
		})
	}

	walkStmt = func(st ast.Stmt) {
		if st == nil {
			return
		}
		switch s := st.(type) {
		case *ast.BlockStmt:
			for _, sub := range s.List {
				walkStmt(sub)
			}
		case *ast.IfStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Cond)
			id := pushFact(model.FactIf, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "if", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			if s.Else != nil {
				walkStmt(s.Else)
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.ForStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Cond)
			if s.Post != nil {
				walkStmt(s.Post)
			}
			id := pushFact(model.FactLoop, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "for", currentFlags())
			parentStack = append(parentStack, id)
			loopDepth++
			if s.Body != nil {
				walkStmt(s.Body)
			}
			loopDepth--
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.RangeStmt:
			if pkg.TypesInfo != nil {
				if t := pkg.TypesInfo.TypeOf(s.X); t != nil {
					if _, isChan := t.Underlying().(*types.Chan); isChan {
						if chID, isField := resolveChanOrVarTarget(s.X); chID != "" {
							line := posLine(fset, s.Pos())
							res.edges = append(res.edges, spi.EdgeSpec{
								SrcSymbolID: ownerSymID,
								DstSymbolID: chID,
								KindID:      model.EdgeRecvsFrom,
								Line:        line,
								Provenance:  spi.TierCompilerVerified,
							})
							if isField {
								res.chanFieldRecvs = append(res.chanFieldRecvs, bodyChanOp{chID: chID, line: line})
							}
						}
					}
				}
			}
			walkExpr(s.X)
			if s.Tok == token.ASSIGN {
				walkExpr(s.Key)
				walkExpr(s.Value)
			}
			id := pushFact(model.FactLoop, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "range", currentFlags())
			parentStack = append(parentStack, id)
			loopDepth++
			if s.Body != nil {
				walkStmt(s.Body)
			}
			loopDepth--
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.SwitchStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			walkExpr(s.Tag)
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "switch", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.TypeSwitchStmt:
			if s.Init != nil {
				walkStmt(s.Init)
			}
			if s.Assign != nil {
				walkStmt(s.Assign)
			}
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "type_switch", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.SelectStmt:
			id := pushFact(model.FactSwitchSelect, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "select", currentFlags())
			parentStack = append(parentStack, id)
			if s.Body != nil {
				walkStmt(s.Body)
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.CaseClause:
			for _, expr := range s.List {
				walkExpr(expr)
			}
			for _, sub := range s.Body {
				walkStmt(sub)
			}
		case *ast.CommClause:
			if s.Comm != nil {
				walkStmt(s.Comm)
			}
			for _, sub := range s.Body {
				walkStmt(sub)
			}
		case *ast.DeferStmt:
			id := pushFact(model.FactDefer, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "defer", currentFlags())
			parentStack = append(parentStack, id)
			if s.Call != nil {
				walkExpr(s.Call)
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.GoStmt:
			id := pushFact(model.FactGoSpawn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "go", currentFlags())
			parentStack = append(parentStack, id)
			if s.Call != nil {
				recordCall(s.Call, true)
				for _, arg := range s.Call.Args {
					walkExpr(arg)
				}
				if fl, ok := s.Call.Fun.(*ast.FuncLit); ok && fl.Body != nil {
					walkStmt(fl.Body)
				} else {
					walkExpr(s.Call.Fun)
				}
			}
			if len(parentStack) > 0 {
				parentStack = parentStack[:len(parentStack)-1]
			}
		case *ast.SendStmt:
			chID, isField := resolveChanOrVarTarget(s.Chan)
			line := posLine(fset, s.Pos())
			pushFact(model.FactChanSend, line, posLine(fset, s.End()), chID, "chan_send", currentFlags())
			if chID != "" {
				res.edges = append(res.edges, spi.EdgeSpec{
					SrcSymbolID: ownerSymID,
					DstSymbolID: chID,
					KindID:      model.EdgeSendsTo,
					Line:        line,
					Provenance:  spi.TierCompilerVerified,
				})
				if isField {
					res.chanFieldSends = append(res.chanFieldSends, bodyChanOp{chID: chID, line: line})
				}
			}
			walkExpr(s.Chan)
			walkExpr(s.Value)
		case *ast.AssignStmt:
			for idx, lhs := range s.Lhs {
				if sel, ok := unwrapParensExpr(lhs).(*ast.SelectorExpr); ok {
					fid, fname := resolveSelectorField(sel)
					pushFact(model.FactFieldWrite, posLine(fset, s.Pos()), posLine(fset, s.End()), fid, fname, currentFlags())
				}
				if idx < len(s.Rhs) {
					recordVarAssignment(lhs, s.Rhs[idx])
				} else if len(s.Rhs) == 1 {
					recordVarAssignment(lhs, s.Rhs[0])
				}
				walkExpr(lhs)
			}
			for _, rhs := range s.Rhs {
				walkExpr(rhs)
			}
		case *ast.IncDecStmt:
			if sel, ok := unwrapParensExpr(s.X).(*ast.SelectorExpr); ok {
				fid, fname := resolveSelectorField(sel)
				pushFact(model.FactFieldWrite, posLine(fset, s.Pos()), posLine(fset, s.End()), fid, fname, currentFlags())
			}
			walkExpr(s.X)
		case *ast.DeclStmt:
			if gd, ok := s.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for idx, name := range vs.Names {
						if idx < len(vs.Values) && vs.Values[idx] != nil {
							recordVarAssignment(name, vs.Values[idx])
						}
					}
					for _, val := range vs.Values {
						walkExpr(val)
					}
				}
			}
		case *ast.ReturnStmt:
			pushFact(model.FactJumpReturn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", "return", currentFlags())
			for _, r := range s.Results {
				walkExpr(r)
			}
		case *ast.BranchStmt:
			pushFact(model.FactJumpReturn, posLine(fset, s.Pos()), posLine(fset, s.End()), "", s.Tok.String(), currentFlags())
		case *ast.ExprStmt:
			walkExpr(s.X)
		case *ast.LabeledStmt:
			walkStmt(s.Stmt)
		}
	}

	walkStmt(body)
	_ = layer
	return res
}

func resolveFuncRef(pkg *packages.Package, e ast.Expr) *types.Func {
	if pkg == nil || pkg.TypesInfo == nil || e == nil {
		return nil
	}
	switch v := unwrapParensExpr(e).(type) {
	case *ast.Ident:
		if fn, ok := pkg.TypesInfo.Uses[v].(*types.Func); ok && fn != nil {
			return fn.Origin()
		}
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[v]; sel != nil {
			if fn, ok := sel.Obj().(*types.Func); ok && fn != nil {
				return fn.Origin()
			}
		}
		if fn, ok := pkg.TypesInfo.Uses[v.Sel].(*types.Func); ok && fn != nil {
			return fn.Origin()
		}
	case *ast.IndexExpr:
		fn, _ := resolveGenericCallee(pkg, v.X)
		return fn
	case *ast.IndexListExpr:
		fn, _ := resolveGenericCallee(pkg, v.X)
		return fn
	}
	return nil
}

func resolveVarKey(pkg *packages.Package, expr ast.Expr, ownerSymID string) string {
	if pkg == nil || pkg.TypesInfo == nil || expr == nil {
		return ""
	}
	switch v := unwrapParensExpr(expr).(type) {
	case *ast.Ident:
		var vr *types.Var
		if obj, ok := pkg.TypesInfo.Uses[v].(*types.Var); ok {
			vr = obj
		} else if obj, ok := pkg.TypesInfo.Defs[v].(*types.Var); ok {
			vr = obj
		}
		if vr == nil {
			return ""
		}
		if isPackageLevelVar(vr) {
			return formatTypeVarSymbolID(vr, "")
		}
		if ownerSymID != "" {
			return fmt.Sprintf("local:%s:%p", ownerSymID, vr)
		}
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[v]; sel != nil {
			if vr, ok := sel.Obj().(*types.Var); ok && vr != nil && vr.IsField() {
				return formatTypeVarSymbolID(vr, findFieldOwnerTypeName(sel.Recv(), vr))
			}
		}
		if vr, ok := pkg.TypesInfo.Uses[v.Sel].(*types.Var); ok && vr != nil {
			if vr.IsField() {
				return formatTypeVarSymbolID(vr, findFieldOwnerTypeName(pkg.TypesInfo.TypeOf(v.X), vr))
			}
			if isPackageLevelVar(vr) {
				return formatTypeVarSymbolID(vr, "")
			}
		}
	}
	return ""
}

func collectCompositeFuncRegs(
	pkg *packages.Package,
	expr ast.Expr,
	varKey string,
	srcSymID string,
	srcFile string,
	add func(varKey string, fn *types.Func, srcSymID, srcFile string, line int),
) {
	if pkg == nil || pkg.TypesInfo == nil || expr == nil || add == nil {
		return
	}
	u := unwrapParensExpr(expr)
	if fn := resolveFuncRef(pkg, u); fn != nil {
		if varKey != "" {
			add(varKey, fn, srcSymID, srcFile, posLine(pkg.Fset, u.Pos()))
		}
		return
	}
	cl, ok := u.(*ast.CompositeLit)
	if !ok {
		return
	}
	clType := pkg.TypesInfo.TypeOf(cl)
	for _, elt := range cl.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			fieldKey := ""
			if clType != nil {
				if keyIdent, ok := unwrapParensExpr(kv.Key).(*ast.Ident); ok {
					if fv, ok := pkg.TypesInfo.Uses[keyIdent].(*types.Var); ok && fv != nil && fv.IsField() {
						fieldKey = formatTypeVarSymbolID(fv, findFieldOwnerTypeName(clType, fv))
					}
				}
			}
			if fieldKey != "" {
				collectCompositeFuncRegs(pkg, kv.Value, fieldKey, srcSymID, srcFile, add)
			}
			if varKey != "" && fieldKey != varKey {
				collectCompositeFuncRegs(pkg, kv.Value, varKey, srcSymID, srcFile, add)
			}
			continue
		}
		if varKey != "" {
			collectCompositeFuncRegs(pkg, elt, varKey, srcSymID, srcFile, add)
		}
	}
}

func runVTA(
	pkgs []*packages.Package,
	inScopeSymIDs map[string]model.Layer,
	symFileByID map[string]string,
	dirtySet map[string]bool,
	ensureExternal func(symID, name, kind, langKind, pkgPath string),
) ([]spi.EdgeSpec, map[string]map[string]bool) {
	resolved := make(map[string]map[string]bool)
	if len(pkgs) == 0 {
		return nil, resolved
	}
	prog, built := buildSSAProgram(pkgs)
	if prog == nil || len(built) == 0 {
		return nil, resolved
	}
	funcs := collectSSAFuncs(prog, built)
	if len(funcs) == 0 {
		return nil, resolved
	}
	cg := vta.CallGraph(funcs, nil)

	ssaFuncToSymID := func(fn *ssa.Function) string {
		if fn == nil {
			return ""
		}
		for fn.Parent() != nil {
			fn = fn.Parent()
		}
		if orig := fn.Origin(); orig != nil {
			fn = orig
		}
		obj, ok := fn.Object().(*types.Func)
		if !ok || obj == nil {
			return ""
		}
		return formatTypeFuncSymbolID(obj)
	}

	var out []spi.EdgeSpec
	_ = callgraph.GraphVisitEdges(cg, func(e *callgraph.Edge) error {
		if e.Site == nil || e.Callee == nil || e.Callee.Func == nil || e.Caller == nil || e.Caller.Func == nil {
			return nil
		}
		common := e.Site.Common()
		if common.StaticCallee() != nil {
			return nil
		}
		if common.IsInvoke() {
			if m, ok := e.Callee.Func.Object().(*types.Func); ok && isInterfaceMethodFunc(m) {
				return nil
			}
			srcID := formatTypeFuncSymbolID(common.Method)
			dstID := ssaFuncToSymID(e.Callee.Func)
			if srcID == "" || dstID == "" {
				return nil
			}
			if _, ok := inScopeSymIDs[srcID]; !ok {
				pkgPath := ""
				if common.Method.Pkg() != nil {
					pkgPath = common.Method.Pkg().Path()
				}
				ensureExternal(srcID, common.Method.Name(), "callable", "Go External Interface Method", pkgPath)
			}
			if _, ok := inScopeSymIDs[dstID]; !ok {
				return nil
			}
			if resolved[srcID] == nil {
				resolved[srcID] = make(map[string]bool)
			}
			resolved[srcID][dstID] = true

			if len(dirtySet) > 0 && !dirtySet[symFileByID[srcID]] && !dirtySet[symFileByID[dstID]] {
				return nil
			}
			out = append(out, spi.EdgeSpec{
				SrcSymbolID:  srcID,
				DstSymbolID:  dstID,
				KindID:       model.EdgeDispatchesTo,
				Provenance:   spi.TierStaticFlow,
				DispatchKind: "vta",
			})
			return nil
		}

		// Func value or closure dispatch.
		srcID := ssaFuncToSymID(e.Caller.Func)
		dstID := ssaFuncToSymID(e.Callee.Func)
		if srcID == "" || dstID == "" || srcID == dstID {
			return nil
		}
		if _, ok := inScopeSymIDs[srcID]; !ok {
			return nil
		}
		if _, ok := inScopeSymIDs[dstID]; !ok {
			return nil
		}
		if len(dirtySet) > 0 && !dirtySet[symFileByID[srcID]] {
			return nil
		}
		line := 0
		if pos := e.Site.Pos(); pos.IsValid() {
			line = prog.Fset.Position(pos).Line
		}
		out = append(out, spi.EdgeSpec{
			SrcSymbolID:  srcID,
			DstSymbolID:  dstID,
			KindID:       model.EdgeDispatchesTo,
			Line:         line,
			Provenance:   spi.TierStaticFlow,
			DispatchKind: "vta",
		})
		return nil
	})

	return out, resolved
}

func buildSSAProgram(pkgs []*packages.Package) (*ssa.Program, []*ssa.Package) {
	unbuildable := make(map[*packages.Package]bool)
	for {
		var fset *token.FileSet
		if len(pkgs) > 0 {
			fset = pkgs[0].Fset
		}
		prog := ssa.NewProgram(fset, ssa.InstantiateGenerics)
		initial := make(map[*packages.Package]bool, len(pkgs))
		for _, p := range pkgs {
			initial[p] = true
		}
		type pkgPair struct {
			loaded *packages.Package
			ssaPkg *ssa.Package
		}
		var bodies []pkgPair
		packages.Visit(pkgs, nil, func(p *packages.Package) {
			if p.Types == nil {
				return
			}
			if initial[p] && len(p.Errors) == 0 && p.TypesInfo != nil && len(p.Syntax) > 0 && !unbuildable[p] {
				bodies = append(bodies, pkgPair{p, prog.CreatePackage(p.Types, p.Syntax, p.TypesInfo, true)})
				return
			}
			prog.CreatePackage(p.Types, nil, nil, true)
		})
		var failed *packages.Package
		for _, b := range bodies {
			if !safeBuildSSAPkg(b.ssaPkg) {
				failed = b.loaded
				break
			}
		}
		if failed != nil {
			unbuildable[failed] = true
			continue
		}
		out := make([]*ssa.Package, len(bodies))
		for i, b := range bodies {
			out[i] = b.ssaPkg
		}
		return prog, out
	}
}

func safeBuildSSAPkg(p *ssa.Package) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	p.Build()
	return true
}

func collectSSAFuncs(prog *ssa.Program, built []*ssa.Package) map[*ssa.Function]bool {
	funcs := ssautil.AllFunctions(prog)
	var addFn func(f *ssa.Function)
	addFn = func(f *ssa.Function) {
		if f == nil {
			return
		}
		funcs[f] = true
		for _, a := range f.AnonFuncs {
			if !funcs[a] {
				addFn(a)
			}
		}
	}
	for f := range funcs {
		for _, a := range f.AnonFuncs {
			addFn(a)
		}
	}
	for _, p := range built {
		for _, m := range p.Members {
			switch x := m.(type) {
			case *ssa.Function:
				addFn(x)
			case *ssa.Type:
				named, ok := x.Type().(*types.Named)
				if !ok || named.TypeParams().Len() > 0 {
					continue
				}
				for _, t := range []types.Type{named, types.NewPointer(named)} {
					ms := prog.MethodSets.MethodSet(t)
					for i := 0; i < ms.Len(); i++ {
						addFn(prog.MethodValue(ms.At(i)))
					}
				}
			}
		}
	}
	return funcs
}

func resolveCalledFuncInfo(pkg *packages.Package, call *ast.CallExpr) (fn *types.Func, isInterface bool) {
	if pkg == nil || pkg.TypesInfo == nil || call == nil {
		return nil, false
	}
	switch fun := unwrapParensExpr(call.Fun).(type) {
	case *ast.Ident:
		if obj, ok := pkg.TypesInfo.Uses[fun].(*types.Func); ok {
			return obj.Origin(), isInterfaceMethodFunc(obj.Origin())
		}
	case *ast.IndexExpr:
		return resolveGenericCallee(pkg, fun.X)
	case *ast.IndexListExpr:
		return resolveGenericCallee(pkg, fun.X)
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[fun]; sel != nil {
			if f, ok := sel.Obj().(*types.Func); ok {
				orig := f.Origin()
				return orig, isInterfaceMethodFunc(orig)
			}
		}
		if obj, ok := pkg.TypesInfo.Uses[fun.Sel].(*types.Func); ok {
			orig := obj.Origin()
			return orig, isInterfaceMethodFunc(orig)
		}
	}
	return nil, false
}

func resolveGenericCallee(pkg *packages.Package, target ast.Expr) (*types.Func, bool) {
	switch t := unwrapParensExpr(target).(type) {
	case *ast.Ident:
		if obj, ok := pkg.TypesInfo.Uses[t].(*types.Func); ok {
			orig := obj.Origin()
			return orig, isInterfaceMethodFunc(orig)
		}
	case *ast.SelectorExpr:
		if sel := pkg.TypesInfo.Selections[t]; sel != nil {
			if f, ok := sel.Obj().(*types.Func); ok {
				orig := f.Origin()
				return orig, isInterfaceMethodFunc(orig)
			}
		}
		if obj, ok := pkg.TypesInfo.Uses[t.Sel].(*types.Func); ok {
			orig := obj.Origin()
			return orig, isInterfaceMethodFunc(orig)
		}
	}
	return nil, false
}

func originVar(v *types.Var) *types.Var {
	if v == nil {
		return nil
	}
	return v.Origin()
}

// WithPkgAttr merges the Go package name attribute into attrsJSON when pkgName
// is non-empty.
func WithPkgAttr(attrsJSON, pkgName string) string {
	return withPkgAttr(attrsJSON, pkgName)
}

func withPkgAttr(attrsJSON, pkgName string) string {
	if pkgName == "" {
		return attrsJSON
	}
	trimmed := strings.TrimSpace(attrsJSON)
	if trimmed == "" {
		b, err := json.Marshal(struct {
			Pkg string `json:"pkg"`
		}{Pkg: pkgName})
		if err != nil {
			return attrsJSON
		}
		return string(b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil || m == nil {
		b, err := json.Marshal(struct {
			Pkg string `json:"pkg"`
		}{Pkg: pkgName})
		if err != nil {
			return attrsJSON
		}
		return string(b)
	}
	m["pkg"] = pkgName
	b, err := json.Marshal(m)
	if err != nil {
		return attrsJSON
	}
	return string(b)
}

func originObj(obj types.Object) types.Object {
	switch o := obj.(type) {
	case *types.Func:
		if o != nil {
			return o.Origin()
		}
	case *types.Var:
		if o != nil {
			return o.Origin()
		}
	}
	return obj
}

func readGoScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func readGoModModulePath(root string) string {
	if root == "" {
		return ""
	}
	raw, err := safefs.ReadRegularFileUnderRoot(root, "go.mod", safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`")
		}
	}
	return ""
}

func buildInScopePkgPaths(scope spi.BuildScope, loadedPkgs []*packages.Package) map[string]bool {
	out := make(map[string]bool)
	for _, p := range loadedPkgs {
		if p != nil && p.PkgPath != "" {
			out[p.PkgPath] = true
		}
	}
	modPath := readGoModModulePath(scope.Root)
	for _, sf := range scope.Files {
		if sf.Language != "go" && !strings.HasSuffix(sf.Path, ".go") {
			continue
		}
		if sf.Package != "" {
			out[sf.Package] = true
			if trimmed := strings.TrimSuffix(sf.Package, "_test"); trimmed != "" && trimmed != sf.Package {
				out[trimmed] = true
			}
		}
		if modPath != "" && sf.Path != "" {
			dir := filepath.ToSlash(filepath.Dir(sf.Path))
			if dir == "." || dir == "" {
				out[modPath] = true
			} else {
				dir = strings.TrimPrefix(dir, "./")
				out[modPath+"/"+dir] = true
			}
		}
	}
	return out
}

func resolveInScopeTarget(obj types.Object, inScopeSymIDs map[string]model.Layer, inScopePkgPaths map[string]bool) (string, model.EdgeKindID, bool) {
	if obj == nil || obj.Pkg() == nil || obj.Name() == "" || obj.Name() == "_" {
		return "", 0, false
	}
	obj = originObj(obj)
	pkgPath := obj.Pkg().Path()
	if pkgPath == "" {
		return "", 0, false
	}
	isInScope := func(symID string) bool {
		if _, inScope := inScopeSymIDs[symID]; inScope {
			return true
		}
		return inScopePkgPaths[pkgPath]
	}
	switch o := obj.(type) {
	case *types.Const:
		if o.Parent() != o.Pkg().Scope() {
			return "", 0, false
		}
		symID := identity.Format(identity.Parts{
			Lang:       identity.LangGo,
			ModuleID:   pkgPath,
			SymbolPath: o.Name(),
		})
		if isInScope(symID) {
			return symID, model.EdgeReferences, true
		}
	case *types.Var:
		if o.IsField() || !isPackageLevelVar(o) {
			return "", 0, false
		}
		symID := formatTypeVarSymbolID(o, "")
		if isInScope(symID) {
			return symID, model.EdgeReferences, true
		}
	case *types.TypeName:
		if o.Parent() != o.Pkg().Scope() {
			return "", 0, false
		}
		symID := identity.Format(identity.Parts{
			Lang:       identity.LangGo,
			ModuleID:   pkgPath,
			SymbolPath: o.Name(),
		})
		if isInScope(symID) {
			return symID, model.EdgeUsesType, true
		}
	case *types.Func:
		symID := formatTypeFuncSymbolID(o)
		if isInScope(symID) {
			return symID, model.EdgeReferences, true
		}
	}
	return "", 0, false
}

func resolveNamedTypeSymID(t types.Type, inScopeSymIDs map[string]model.Layer, inScopePkgPaths map[string]bool) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil {
		return ""
	}
	named = named.Origin()
	obj := named.Obj()
	if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
		return ""
	}
	pkgPath := obj.Pkg().Path()
	symID := identity.Format(identity.Parts{
		Lang:       identity.LangGo,
		ModuleID:   pkgPath,
		SymbolPath: obj.Name(),
	})
	if _, ok := inScopeSymIDs[symID]; !ok && (pkgPath == "" || !inScopePkgPaths[pkgPath]) {
		return ""
	}
	return symID
}

func calleeIdentPos(fun ast.Expr) token.Pos {
	u := unwrapParensExpr(fun)
	if idx, ok := u.(*ast.IndexExpr); ok {
		u = unwrapParensExpr(idx.X)
	} else if idxList, ok := u.(*ast.IndexListExpr); ok {
		u = unwrapParensExpr(idxList.X)
	}
	switch v := u.(type) {
	case *ast.Ident:
		return v.Pos()
	case *ast.SelectorExpr:
		if v.Sel != nil {
			return v.Sel.Pos()
		}
	}
	return token.NoPos
}

func collectWriteAndCalleePositions(node ast.Node) (writePos, callCalleePos map[token.Pos]bool) {
	writePos = make(map[token.Pos]bool)
	callCalleePos = make(map[token.Pos]bool)
	if node == nil {
		return writePos, callCalleePos
	}
	markWriteLHS := func(lhs ast.Expr) {
		switch u := unwrapParensExpr(lhs).(type) {
		case *ast.Ident:
			writePos[u.Pos()] = true
		case *ast.SelectorExpr:
			if u.Sel != nil {
				writePos[u.Sel.Pos()] = true
			}
		}
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				markWriteLHS(lhs)
			}
		case *ast.IncDecStmt:
			markWriteLHS(x.X)
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN {
				markWriteLHS(x.Key)
				markWriteLHS(x.Value)
			}
		case *ast.CallExpr:
			if pos := calleeIdentPos(x.Fun); pos.IsValid() {
				callCalleePos[pos] = true
			}
		}
		return true
	})
	return writePos, callCalleePos
}

func resolveSelectorFieldID(
	pkg *packages.Package,
	sel *ast.SelectorExpr,
	anonFieldSymByObj map[*types.Var]string,
	ensureExternal func(symID, name, kind, langKind, pkgPath string),
) (string, string) {
	if sel == nil || pkg == nil || pkg.TypesInfo == nil {
		return "", ""
	}
	s := pkg.TypesInfo.Selections[sel]
	if s == nil {
		return "", ""
	}
	v, ok := s.Obj().(*types.Var)
	if !ok || !v.IsField() {
		return "", ""
	}
	vOrig := originVar(v)
	if fID := anonFieldSymByObj[vOrig]; fID != "" {
		return fID, vOrig.Name()
	}
	ownerType := findFieldOwnerTypeName(s.Recv(), vOrig)
	fID := formatTypeVarSymbolID(vOrig, ownerType)
	if ensureExternal != nil {
		pkgPath := "builtin"
		if vOrig.Pkg() != nil {
			pkgPath = vOrig.Pkg().Path()
		}
		ensureExternal(fID, vOrig.Name(), "field", "Go External Field", pkgPath)
	}
	return fID, vOrig.Name()
}

// collectSemanticUseEdges emits compiler-verified reference, type-use,
// instantiation, keyed-field write, and function-value edges across AST
// subtrees (function bodies, signatures, var/const initializers, and type specs).
func collectSemanticUseEdges(
	pkg *packages.Package,
	node ast.Node,
	ownerSymID string,
	inScopeSymIDs map[string]model.Layer,
	inScopePkgPaths map[string]bool,
	anonFieldSymByObj map[*types.Var]string,
	includeCallsAndFields bool,
	ensureExternal func(symID, name, kind, langKind, pkgPath string),
	addEdge func(spi.EdgeSpec),
) {
	if pkg == nil || pkg.TypesInfo == nil || node == nil || ownerSymID == "" {
		return
	}
	fset := pkg.Fset
	writePos, callCalleePos := collectWriteAndCalleePositions(node)

	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			clType := pkg.TypesInfo.TypeOf(x)
			if x.Type != nil && clType != nil {
				if typeID := resolveNamedTypeSymID(clType, inScopeSymIDs, inScopePkgPaths); typeID != "" {
					addEdge(spi.EdgeSpec{
						SrcSymbolID: ownerSymID,
						DstSymbolID: typeID,
						KindID:      model.EdgeInstantiates,
						Line:        posLine(fset, x.Type.Pos()),
						Provenance:  spi.TierCompilerVerified,
					})
				}
			}
			if clType != nil {
				for _, elt := range x.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					keyIdent, ok := unwrapParensExpr(kv.Key).(*ast.Ident)
					if !ok {
						continue
					}
					if fv, ok := pkg.TypesInfo.Uses[keyIdent].(*types.Var); ok && fv != nil && fv.IsField() {
						fvOrig := originVar(fv)
						fieldID := anonFieldSymByObj[fvOrig]
						if fieldID == "" {
							ownerType := findFieldOwnerTypeName(clType, fvOrig)
							if ownerType == "" {
								continue
							}
							fieldID = formatTypeVarSymbolID(fvOrig, ownerType)
						}
						_, inScope := inScopeSymIDs[fieldID]
						if !inScope && fvOrig.Pkg() != nil && fvOrig.Pkg().Path() != "" {
							inScope = inScopePkgPaths[fvOrig.Pkg().Path()]
						}
						if inScope {
							addEdge(spi.EdgeSpec{
								SrcSymbolID:  ownerSymID,
								DstSymbolID:  fieldID,
								KindID:       model.EdgeWritesField,
								Line:         posLine(fset, keyIdent.Pos()),
								Provenance:   spi.TierCompilerVerified,
								DispatchKind: "lit",
							})
						}
					}
				}
			}

		case *ast.CallExpr:
			if includeCallsAndFields {
				if fn, isIface := resolveCalledFuncInfo(pkg, x); fn != nil {
					targetID := formatTypeFuncSymbolID(fn)
					if _, inScope := inScopeSymIDs[targetID]; !inScope && ensureExternal != nil {
						pkgPath := "builtin"
						if fn.Pkg() != nil {
							pkgPath = fn.Pkg().Path()
						}
						ensureExternal(targetID, fn.Name(), "callable", "Go External Callable", pkgPath)
					}
					edgeKind := model.EdgeCalls
					if isIface {
						edgeKind = model.EdgeInvokes
					}
					addEdge(spi.EdgeSpec{
						SrcSymbolID: ownerSymID,
						DstSymbolID: targetID,
						KindID:      edgeKind,
						Line:        posLine(fset, x.Pos()),
						Provenance:  spi.TierCompilerVerified,
					})
				}
			}

		case *ast.SelectorExpr:
			if includeCallsAndFields {
				if fid, _ := resolveSelectorFieldID(pkg, x, anonFieldSymByObj, ensureExternal); fid != "" {
					kind := model.EdgeReadsField
					if x.Sel != nil && writePos[x.Sel.Pos()] {
						kind = model.EdgeWritesField
					}
					addEdge(spi.EdgeSpec{
						SrcSymbolID: ownerSymID,
						DstSymbolID: fid,
						KindID:      kind,
						Line:        posLine(fset, x.Sel.Pos()),
						Provenance:  spi.TierCompilerVerified,
					})
				}
			}

		case *ast.Ident:
			obj := pkg.TypesInfo.Uses[x]
			if obj == nil {
				// Embedded struct fields (e.g. `type Derived struct { Base }`) are
				// recorded in Defs as embedded *types.Var rather than in Uses.
				if dv, ok := pkg.TypesInfo.Defs[x].(*types.Var); ok && dv != nil && dv.IsField() && dv.Embedded() {
					if typeID := resolveNamedTypeSymID(dv.Type(), inScopeSymIDs, inScopePkgPaths); typeID != "" {
						addEdge(spi.EdgeSpec{
							SrcSymbolID: ownerSymID,
							DstSymbolID: typeID,
							KindID:      model.EdgeUsesType,
							Line:        posLine(fset, x.Pos()),
							Provenance:  spi.TierCompilerVerified,
						})
					}
				}
				return true
			}
			dstID, kind, ok := resolveInScopeTarget(obj, inScopeSymIDs, inScopePkgPaths)
			if !ok {
				return true
			}
			var dispatch string
			switch originObj(obj).(type) {
			case *types.Func:
				if callCalleePos[x.Pos()] {
					return true
				}
				dispatch = "func_value"
			case *types.Var:
				if writePos[x.Pos()] {
					dispatch = "write"
				} else {
					dispatch = "read"
				}
			}
			addEdge(spi.EdgeSpec{
				SrcSymbolID:  ownerSymID,
				DstSymbolID:  dstID,
				KindID:       kind,
				Line:         posLine(fset, x.Pos()),
				Provenance:   spi.TierCompilerVerified,
				DispatchKind: dispatch,
			})
		}
		return true
	})
}

func findFieldOwnerTypeName(recv types.Type, field *types.Var) string {
	if recv == nil || field == nil {
		return ""
	}
	field = field.Origin()
	t := types.Unalias(recv)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	var st *types.Struct
	var ownerName string
	switch u := t.(type) {
	case *types.Named:
		u = u.Origin()
		if u.Obj() == nil {
			return ""
		}
		ownerName = u.Obj().Name()
		st, _ = u.Underlying().(*types.Struct)
	case *types.Struct:
		st = u
	default:
		return ""
	}
	if st != nil {
		for i := 0; i < st.NumFields(); i++ {
			if st.Field(i).Origin() == field {
				return ownerName
			}
		}
		// Check embedded structs recursively.
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			if f.Embedded() {
				if owner := findFieldOwnerTypeName(f.Type(), field); owner != "" {
					return owner
				}
			}
		}
		return ""
	}
	return ownerName
}

func isSyncMutexMethod(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "sync" {
		return false
	}
	switch fn.Name() {
	case "Lock", "Unlock", "RLock", "RUnlock":
		return true
	default:
		return false
	}
}

func isPackageLevelVar(v *types.Var) bool {
	if v == nil || v.Pkg() == nil {
		return false
	}
	return v.Parent() == v.Pkg().Scope()
}

func unwrapParensExpr(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func loadGoPackages(ctx context.Context, scope spi.BuildScope, patterns []string, tests bool) ([]*packages.Package, error) {
	// go/packages starts "go" by bare name through os/exec, which resolves
	// it against this process's PATH; refuse when that is a go binary inside
	// the repository, and keep the tools go starts itself, such as the cgo
	// compiler, on a PATH without repository entries.
	guard := execguard.NewRepoGuard(scope.Root, execguard.UntrustedRoots(ctx)...)
	if err := guard.CheckInherited(goCommand); err != nil {
		return nil, toolInRepoError{cause: err}
	}
	env := buildEnvSliceForRepo(scope.Root, &guard, scope.Env)
	var buildFlags []string
	if len(scope.BuildTags) > 0 {
		buildFlags = append(buildFlags, "-tags="+strings.Join(scope.BuildTags, ","))
	}
	if !hasBuildVCSFlag(buildFlags) {
		buildFlags = append(buildFlags, "-buildvcs=false")
	}
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes |
			packages.NeedSyntax |
			packages.NeedTypesInfo |
			packages.NeedModule,
		Context:    ctx,
		Dir:        scope.Root,
		Env:        env,
		BuildFlags: buildFlags,
		Tests:      tests,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("frontends/golang: packages.Load(%s): %w", scope.Root, err)
	}
	return pkgs, nil
}

// goCommand is the program go/packages runs.
const goCommand = "go"

// sanitizeEnvPath returns env with its PATH entry passed through
// guard.SanitizePath.
func sanitizeEnvPath(env []string, guard execguard.RepoGuard) []string {
	out := make([]string, len(env))
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + guard.SanitizePath(v)
		}
		out[i] = kv
	}
	return out
}

func hasBuildVCSFlag(flags []string) bool {
	for _, f := range flags {
		if f == "-buildvcs" || f == "--buildvcs" ||
			strings.HasPrefix(f, "-buildvcs=") || strings.HasPrefix(f, "--buildvcs=") {
			return true
		}
	}
	return false
}

func buildEnvSliceForRepo(repoRoot string, guard *execguard.RepoGuard, overrides map[string]string) []string {
	return execguard.BuildGoEnv(execguard.GoEnvOptions{
		RepoDir:                repoRoot,
		Guard:                  guard,
		Extra:                  overrides,
		AllowNetworkProxy:      overrides["GOPROXY"] != "",
		AllowToolchainDownload: overrides["GOTOOLCHAIN"] != "",
	})
}

func buildEnvSlice(overrides map[string]string) []string {
	return buildEnvSliceForRepo("", nil, overrides)
}

func sortEdgesDeterministic(edges []spi.EdgeSpec) {
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].SrcSymbolID != edges[j].SrcSymbolID {
			return edges[i].SrcSymbolID < edges[j].SrcSymbolID
		}
		if edges[i].KindID != edges[j].KindID {
			return edges[i].KindID < edges[j].KindID
		}
		if edges[i].DstSymbolID != edges[j].DstSymbolID {
			return edges[i].DstSymbolID < edges[j].DstSymbolID
		}
		if edges[i].Line != edges[j].Line {
			return edges[i].Line < edges[j].Line
		}
		return edges[i].DispatchKind < edges[j].DispatchKind
	})
}

func sortFindingsDeterministic(fs []spi.DiagnosticFinding) {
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
		return fs[i].SymbolID < fs[j].SymbolID
	})
}
