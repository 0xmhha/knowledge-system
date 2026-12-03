package golang

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"iter"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

// Verifier implements spi.LanguageVerifier independently over go/packages +
// go/types to audit declaration completeness and static call resolution recall.
type Verifier struct{}

// NewVerifier returns a Go LanguageVerifier.
func NewVerifier() *Verifier {
	return &Verifier{}
}

// Language returns "go".
func (*Verifier) Language() string {
	return "go"
}

// ComputeTruth independently loads the packages in scope with go/packages and
// yields TruthFacts for every in-scope declaration and static/interface call.
func (*Verifier) ComputeTruth(ctx context.Context, scope spi.BuildScope) (iter.Seq[spi.TruthFact], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

	pkgs, err := loadGoPackages(ctx, scope, []string{"./..."}, hasTests)
	if err != nil {
		return nil, err
	}

	var facts []spi.TruthFact
	seenDecl := make(map[string]bool)
	seenCall := make(map[string]bool)

	addDecl := func(f spi.TruthFact) {
		if seenDecl[f.SymbolID] {
			return
		}
		seenDecl[f.SymbolID] = true
		facts = append(facts, f)
	}
	addCall := func(f spi.TruthFact) {
		key := fmt.Sprintf("%s|%d|%s|%d", f.SymbolID, f.EdgeKind, f.TargetID, f.Line)
		if seenCall[key] {
			return
		}
		seenCall[key] = true
		facts = append(facts, f)
	}

	for _, p := range pkgs {
		if p == nil || p.Fset == nil || p.TypesInfo == nil {
			continue
		}
		if p.ForTest != "" && strings.HasSuffix(p.PkgPath, ".test") {
			continue
		}
		isInternalTestVariant := p.ForTest != "" && !strings.HasSuffix(p.PkgPath, "_test")
		pkgMod := p.PkgPath

		for _, file := range p.Syntax {
			if file == nil {
				continue
			}
			relPath := normalizeRelPath(scope.Root, p.Fset.Position(file.Pos()).Filename)
			sf, inScope := scopedByPath[relPath]
			if !inScope {
				continue
			}
			if isInternalTestVariant && sf.Layer != model.LayerTest {
				continue
			}
			layer := sf.Layer
			if layer == "" {
				layer = model.LayerProduction
			}

			var initOrd, blankOrd int
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if s.Name == nil {
								continue
							}
							dk := "type"
							if _, isIface := s.Type.(*ast.InterfaceType); isIface {
								dk = "interface"
							}
							symID := identity.Format(identity.Parts{
								Lang:       identity.LangGo,
								ModuleID:   pkgMod,
								SymbolPath: s.Name.Name,
							})
							addDecl(spi.TruthFact{
								Kind:     spi.TruthFactDecl,
								SymbolID: symID,
								DeclKind: dk,
								FilePath: relPath,
								Line:     posLine(p.Fset, s.Pos()),
								EndLine:  posLine(p.Fset, s.End()),
								Layer:    layer,
							})
							switch body := s.Type.(type) {
							case *ast.StructType:
								if body.Fields != nil {
									for _, field := range body.Fields.List {
										for _, fname := range field.Names {
											if fname.Name == "_" {
												continue
											}
											addDecl(spi.TruthFact{
												Kind: spi.TruthFactDecl,
												SymbolID: identity.Format(identity.Parts{
													Lang:       identity.LangGo,
													ModuleID:   pkgMod,
													SymbolPath: s.Name.Name + "." + fname.Name,
												}),
												DeclKind: "field",
												FilePath: relPath,
												Line:     posLine(p.Fset, field.Pos()),
												EndLine:  posLine(p.Fset, field.End()),
												Layer:    layer,
											})
										}
									}
								}
							case *ast.InterfaceType:
								if body.Methods != nil {
									for _, m := range body.Methods.List {
										for _, mname := range m.Names {
											addDecl(spi.TruthFact{
												Kind: spi.TruthFactDecl,
												SymbolID: identity.Format(identity.Parts{
													Lang:       identity.LangGo,
													ModuleID:   pkgMod,
													SymbolPath: s.Name.Name + "." + mname.Name,
												}),
												DeclKind: "callable",
												FilePath: relPath,
												Line:     posLine(p.Fset, m.Pos()),
												EndLine:  posLine(p.Fset, m.End()),
												Layer:    layer,
											})
										}
									}
								}
							}
						case *ast.ValueSpec:
							dk := "variable"
							if d.Tok == token.CONST {
								dk = "constant"
							}
							for _, ident := range s.Names {
								if ident == nil || ident.Name == "_" {
									continue
								}
								addDecl(spi.TruthFact{
									Kind: spi.TruthFactDecl,
									SymbolID: identity.Format(identity.Parts{
										Lang:       identity.LangGo,
										ModuleID:   pkgMod,
										SymbolPath: ident.Name,
									}),
									DeclKind: dk,
									FilePath: relPath,
									Line:     posLine(p.Fset, ident.Pos()),
									EndLine:  posLine(p.Fset, s.End()),
									Layer:    layer,
								})
							}
						}
					}

				case *ast.FuncDecl:
					if d.Name == nil {
						continue
					}
					var symPath, localDisamb string
					if d.Recv != nil && len(d.Recv.List) > 0 {
						symPath = goFuncSymbolPath(formatRecvTypeAST(d.Recv.List[0].Type), d.Name.Name)
					} else {
						symPath = d.Name.Name
						if d.Name.Name == "init" {
							initOrd++
							localDisamb = fmt.Sprintf("%s:%d", relPath, initOrd)
						} else if d.Name.Name == "_" {
							blankOrd++
							localDisamb = fmt.Sprintf("%s:_fn:%d", relPath, blankOrd)
						}
					}
					ownerID := identity.Format(identity.Parts{
						Lang:        identity.LangGo,
						ModuleID:    pkgMod,
						SymbolPath:  symPath,
						LocalDisamb: localDisamb,
					})
					addDecl(spi.TruthFact{
						Kind:     spi.TruthFactDecl,
						SymbolID: ownerID,
						DeclKind: "callable",
						FilePath: relPath,
						Line:     posLine(p.Fset, d.Pos()),
						EndLine:  posLine(p.Fset, d.End()),
						Layer:    layer,
					})

					if d.Body == nil {
						continue
					}
					// Local types inside function body.
					extractLocalTypesAST(p.Fset, d.Body, pkgMod, symPath, relPath, layer, func(sym model.Symbol) {
						addDecl(spi.TruthFact{
							Kind:     spi.TruthFactDecl,
							SymbolID: sym.SymbolID,
							DeclKind: sym.Kind,
							FilePath: relPath,
							Line:     sym.StartLine,
							EndLine:  sym.EndLine,
							Layer:    layer,
						})
					})

					// Independent static/interface call resolution over AST + TypesInfo.
					ast.Inspect(d.Body, func(n ast.Node) bool {
						call, ok := n.(*ast.CallExpr)
						if !ok {
							return true
						}
						if id, ok := call.Fun.(*ast.Ident); ok {
							if _, isBuiltin := p.TypesInfo.Uses[id].(*types.Builtin); isBuiltin {
								return true
							}
						}
						fn, isIface := resolveCalledFuncInfo(p, call)
						if fn == nil {
							return true
						}
						targetID := formatTypeFuncSymbolID(fn)
						kind := spi.TruthFactStaticCall
						edgeKind := model.EdgeCalls
						if isIface {
							kind = spi.TruthFactInterfaceCall
							edgeKind = model.EdgeInvokes
						}
						addCall(spi.TruthFact{
							Kind:     kind,
							SymbolID: ownerID,
							TargetID: targetID,
							FilePath: relPath,
							Line:     posLine(p.Fset, call.Pos()),
							Layer:    layer,
							EdgeKind: edgeKind,
						})
						return true
					})
				}
			}
		}
	}

	sort.Slice(facts, func(i, j int) bool {
		if facts[i].Kind != facts[j].Kind {
			return facts[i].Kind < facts[j].Kind
		}
		if facts[i].SymbolID != facts[j].SymbolID {
			return facts[i].SymbolID < facts[j].SymbolID
		}
		if facts[i].TargetID != facts[j].TargetID {
			return facts[i].TargetID < facts[j].TargetID
		}
		return facts[i].Line < facts[j].Line
	})

	return func(yield func(spi.TruthFact) bool) {
		for _, f := range facts {
			if !yield(f) {
				return
			}
		}
	}, nil
}
