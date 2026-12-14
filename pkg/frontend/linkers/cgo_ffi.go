package linkers

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// CGoOption configures CGoFFILinker.
type CGoOption func(*CGoFFILinker)

// WithCGoWorkspaceRoot sets an optional workspace root used when reading Go
// files directly via go/parser for import "C" call sites.
func WithCGoWorkspaceRoot(root string) CGoOption {
	return func(l *CGoFFILinker) {
		l.root = root
	}
}

// CGoFFILinker links Go `import "C"` call sites (`C.<funcName>(...)` or
// cgo-lowered `_Cfunc_<funcName>` references) to C `c:extern:<funcName>`
// declarations via EdgeLinksTo and EdgeCalls with dispatch_kind="cgo_ffi".
type CGoFFILinker struct {
	root string
}

// NewCGoFFILinker returns a CGo FFI CrossLangLinker.
func NewCGoFFILinker(opts ...CGoOption) *CGoFFILinker {
	l := &CGoFFILinker{}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// Name returns "cgo_ffi".
func (*CGoFFILinker) Name() string {
	return "cgo_ffi"
}

// CGoCallSite represents a parsed `C.<Name>(...)` invocation in a Go source file.
type CGoCallSite struct {
	CFuncName string
	Line      int
}

// ExtractCGoCallsFromSource parses a Go file with go/parser and returns all
// `C.<ident>(...)` invocations if the file imports `"C"`.
func ExtractCGoCallsFromSource(src []byte) ([]CGoCallSite, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil, err
	}
	hasImportC := false
	for _, imp := range file.Imports {
		if imp.Path != nil && imp.Path.Value == `"C"` {
			hasImportC = true
			break
		}
	}
	if !hasImportC {
		return nil, nil
	}

	var calls []CGoCallSite
	ast.Inspect(file, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := ce.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Name != "C" || sel.Sel == nil {
			return true
		}
		if isCScalarTypeCast(sel.Sel.Name) {
			return true
		}
		calls = append(calls, CGoCallSite{
			CFuncName: sel.Sel.Name,
			Line:      fset.Position(ce.Pos()).Line,
		})
		return true
	})
	return calls, nil
}

func isCScalarTypeCast(name string) bool {
	switch name {
	case "int", "uint", "char", "schar", "uchar", "short", "ushort",
		"long", "ulong", "longlong", "ulonglong", "float", "double",
		"complexfloat", "complexdouble", "size_t", "ssize_t",
		"int8_t", "uint8_t", "int16_t", "uint16_t",
		"int32_t", "uint32_t", "int64_t", "uint64_t", "void":
		return true
	}
	return false
}

// Link joins Go CGo callers to matching C external symbols across units.
func (l *CGoFFILinker) Link(ctx context.Context, units []spi.SemanticUnit) ([]model.Edge, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	cExternByName := make(map[string]model.Symbol)
	cFallbackByName := make(map[string]model.Symbol)
	symByID := make(map[string]model.Symbol)

	for _, u := range units {
		for _, s := range u.Symbols {
			symByID[s.SymbolID] = s
			if s.Language != identity.LangC && s.Language != identity.LangCPP {
				continue
			}
			if s.Kind != "callable" {
				continue
			}
			if strings.HasPrefix(s.SymbolID, "c:extern:") {
				cExternByName[s.SimpleName] = s
			} else if _, exists := cFallbackByName[s.SimpleName]; !exists {
				cFallbackByName[s.SimpleName] = s
			}
		}
	}
	if len(cExternByName) == 0 && len(cFallbackByName) == 0 {
		return nil, nil
	}

	resolveCTarget := func(cFuncName string) (model.Symbol, bool) {
		if s, ok := cExternByName[cFuncName]; ok {
			return s, true
		}
		if s, ok := cFallbackByName[cFuncName]; ok {
			return s, true
		}
		return model.Symbol{}, false
	}

	edgeMap := make(map[string]model.Edge)
	addCGoEdge := func(srcID, dstID string, line int) {
		if srcID == "" || dstID == "" || srcID == dstID {
			return
		}
		srcPK := identity.SymPK(srcID)
		dstPK := identity.SymPK(dstID)
		for _, kind := range []model.EdgeKindID{model.EdgeLinksTo, model.EdgeCalls} {
			key := fmt.Sprintf("%d|%d|%d|%d|cgo_ffi", srcPK, kind, dstPK, line)
			if _, exists := edgeMap[key]; exists {
				continue
			}
			edgeMap[key] = model.Edge{
				SrcPK:        srcPK,
				DstPK:        dstPK,
				KindID:       kind,
				Line:         line,
				Count:        1,
				Provenance:   model.TierCompilerVerified,
				DispatchKind: "cgo_ffi",
			}
		}
	}

	goFilesChecked := make(map[string][]CGoCallSite)
	goCallablesByFile := make(map[string][]model.Symbol)

	for _, u := range units {
		for _, s := range u.Symbols {
			if s.Language == identity.LangGo && s.Kind == "callable" && s.Layer != model.LayerOutside && s.FilePath != "" {
				goCallablesByFile[s.FilePath] = append(goCallablesByFile[s.FilePath], s)
			}
		}

		// 1. UnresolvedRefs containing `C.<funcName>`.
		for _, ref := range u.UnresolvedRefs {
			if name := extractCGoTargetName(ref.WrittenTarget); name != "" {
				if cSym, ok := resolveCTarget(name); ok {
					addCGoEdge(ref.SrcSymbolID, cSym.SymbolID, ref.Line)
				}
			}
		}

		// 2. StmtFacts CallSite with MetaTag `C.<funcName>`.
		for _, fact := range u.StmtFacts {
			if fact.FactKind != model.FactCallSite {
				continue
			}
			if name := extractCGoTargetName(fact.MetaTag); name != "" {
				if cSym, ok := resolveCTarget(name); ok {
					addCGoEdge(fact.OwnerSymbolID, cSym.SymbolID, fact.StartLine)
				}
			}
		}

		// 3. Edges produced by go/packages pointing to `_Cfunc_<name>` or `:C.<name>`.
		for _, e := range u.Edges {
			if cName := extractCGoFromSymbolID(e.DstSymbolID); cName != "" {
				if cSym, ok := resolveCTarget(cName); ok {
					addCGoEdge(e.SrcSymbolID, cSym.SymbolID, e.Line)
				}
			}
		}
	}

	// 4. Direct Go AST scan for readable Go files containing `import "C"`.
	for relPath, funcs := range goCallablesByFile {
		calls, ok := goFilesChecked[relPath]
		if !ok {
			src := l.readGoFile(relPath)
			if len(src) > 0 {
				if parsedCalls, err := ExtractCGoCallsFromSource(src); err == nil {
					calls = parsedCalls
				}
			}
			goFilesChecked[relPath] = calls
		}
		for _, call := range calls {
			cSym, ok := resolveCTarget(call.CFuncName)
			if !ok {
				continue
			}
			for _, fn := range funcs {
				if call.Line >= fn.StartLine && call.Line <= fn.EndLine {
					addCGoEdge(fn.SymbolID, cSym.SymbolID, call.Line)
					break
				}
			}
		}
	}

	return sortModelEdges(edgeMap), nil
}

func (l *CGoFFILinker) readGoFile(relPath string) []byte {
	if strings.TrimSpace(l.root) != "" {
		if b, err := safefs.ReadRegularFileUnderRoot(l.root, relPath, safefs.DefaultMaxSourceFileBytes); err == nil {
			return b
		}
		return nil
	}
	if b, err := safefs.ReadRegularFileBounded(relPath, safefs.DefaultMaxSourceFileBytes); err == nil {
		return b
	}
	return nil
}

func extractCGoTargetName(expr string) string {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, "C.") {
		name := strings.TrimPrefix(expr, "C.")
		if idx := strings.IndexAny(name, "(. "); idx > 0 {
			name = name[:idx]
		}
		return strings.TrimSpace(name)
	}
	return ""
}

func extractCGoFromSymbolID(symID string) string {
	if idx := strings.Index(symID, ":_Cfunc_"); idx >= 0 {
		return symID[idx+len(":_Cfunc_"):]
	}
	if idx := strings.Index(symID, ":C."); idx >= 0 {
		return symID[idx+len(":C."):]
	}
	return ""
}
