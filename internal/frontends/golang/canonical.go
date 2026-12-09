// Package golang implements the native Go LanguageFrontend (Tier A AST +
// Tier B go/packages + go/types + SSA/VTA + rules.Analyzer) and independent
// Go LanguageVerifier for CKS v2.
package golang

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
)

func goFuncSymbolPath(recvStr, funcName string) string {
	if recvStr != "" {
		return recvStr + "." + funcName
	}
	return funcName
}

func formatRecvTypeAST(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.StarExpr:
		inner := formatBaseIdentAST(v.X)
		if inner != "" {
			return "(*" + inner + ")"
		}
	default:
		return formatBaseIdentAST(v)
	}
	return ""
}

func formatBaseIdentAST(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.IndexExpr:
		return formatBaseIdentAST(v.X)
	case *ast.IndexListExpr:
		return formatBaseIdentAST(v.X)
	case *ast.ParenExpr:
		return formatBaseIdentAST(v.X)
	}
	return ""
}

func formatRecvTypeTypes(t types.Type) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		inner := formatNamedTypeName(ptr.Elem())
		if inner != "" {
			return "(*" + inner + ")"
		}
		return ""
	}
	return formatNamedTypeName(t)
}

func formatNamedTypeName(t types.Type) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if named, ok := t.(*types.Named); ok && named.Obj() != nil {
		return named.Obj().Name()
	}
	if iface, ok := t.(*types.Interface); ok {
		_ = iface
		return ""
	}
	return ""
}

func formatTypeFuncSymbolID(fn *types.Func) string {
	if fn == nil {
		return ""
	}
	fn = fn.Origin()
	pkgPath := "builtin"
	if fn.Pkg() != nil && fn.Pkg().Path() != "" {
		pkgPath = fn.Pkg().Path()
	}
	symPath := fn.Name()
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		recvStr := formatRecvTypeTypes(sig.Recv().Type())
		if recvStr == "" && fn.Pkg() == nil && fn.Name() == "Error" {
			recvStr = "error"
		}
		if recvStr != "" {
			symPath = recvStr + "." + fn.Name()
		}
	}
	return identity.Format(identity.Parts{
		Lang:       identity.LangGo,
		ModuleID:   pkgPath,
		SymbolPath: symPath,
	})
}

func formatTypeVarSymbolID(v *types.Var, ownerTypeName string) string {
	if v == nil {
		return ""
	}
	pkgPath := "builtin"
	if v.Pkg() != nil && v.Pkg().Path() != "" {
		pkgPath = v.Pkg().Path()
	}
	symPath := v.Name()
	if v.IsField() && ownerTypeName != "" {
		symPath = ownerTypeName + "." + v.Name()
	}
	return identity.Format(identity.Parts{
		Lang:       identity.LangGo,
		ModuleID:   pkgPath,
		SymbolPath: symPath,
	})
}

func isInterfaceMethodFunc(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	rt := types.Unalias(sig.Recv().Type())
	if ptr, ok := rt.(*types.Pointer); ok {
		rt = types.Unalias(ptr.Elem())
	}
	_, isIface := rt.Underlying().(*types.Interface)
	return isIface
}

func isExportedIdent(name string) string {
	if ast.IsExported(name) {
		return "exported"
	}
	return "unexported"
}

func posLine(fset *token.FileSet, pos token.Pos) int {
	if fset == nil || !pos.IsValid() {
		return 0
	}
	return fset.Position(pos).Line
}

func posOffset(fset *token.FileSet, pos token.Pos) int {
	if fset == nil || !pos.IsValid() {
		return 0
	}
	return fset.Position(pos).Offset
}

func docSummary(cg *ast.CommentGroup) string {
	if cg == nil {
		return ""
	}
	text := strings.TrimSpace(cg.Text())
	if text == "" {
		return ""
	}
	// First paragraph / first sentence capped at 240 chars.
	if idx := strings.Index(text, "\n\n"); idx >= 0 {
		text = text[:idx]
	}
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > 240 {
		text = text[:237] + "..."
	}
	return text
}

func splitSearchTokens(parts ...string) string {
	seen := make(map[string]struct{})
	var out []string
	addTok := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len(s) < 2 {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, p := range parts {
		for _, word := range strings.FieldsFunc(p, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			addTok(word)
			// Split camelCase segments.
			start := 0
			runes := []rune(word)
			for i := 1; i < len(runes); i++ {
				prevLower := unicode.IsLower(runes[i-1])
				curUpper := unicode.IsUpper(runes[i])
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if (prevLower && curUpper) || (curUpper && nextLower && unicode.IsUpper(runes[i-1])) {
					addTok(string(runes[start:i]))
					start = i
				}
			}
			if start > 0 && start < len(runes) {
				addTok(string(runes[start:]))
			}
		}
	}
	return strings.Join(out, " ")
}

func normalizeRelPath(root, filePath string) string {
	if filePath == "" {
		return ""
	}
	cleanFile := filePath
	if resolved, err := filepath.EvalSymlinks(filePath); err == nil {
		cleanFile = resolved
	}
	cleanRoot := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		cleanRoot = resolved
	}
	rel, err := filepath.Rel(cleanRoot, cleanFile)
	if err != nil {
		return filepath.ToSlash(filePath)
	}
	return filepath.ToSlash(rel)
}

func formatFuncSignatureAST(decl *ast.FuncDecl) string {
	if decl == nil || decl.Type == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("func ")
	if decl.Recv != nil && len(decl.Recv.List) > 0 {
		b.WriteByte('(')
		b.WriteString(formatFieldListCompact(decl.Recv))
		b.WriteString(") ")
	}
	b.WriteString(decl.Name.Name)
	b.WriteByte('(')
	b.WriteString(formatFieldListCompact(decl.Type.Params))
	b.WriteByte(')')
	if decl.Type.Results != nil && len(decl.Type.Results.List) > 0 {
		res := formatFieldListCompact(decl.Type.Results)
		if len(decl.Type.Results.List) > 1 || (len(decl.Type.Results.List) == 1 && len(decl.Type.Results.List[0].Names) > 0) {
			b.WriteString(" (")
			b.WriteString(res)
			b.WriteByte(')')
		} else {
			b.WriteByte(' ')
			b.WriteString(res)
		}
	}
	return b.String()
}

func formatFieldListCompact(fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fl.List))
	for _, f := range fl.List {
		tStr := exprStringCompact(f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, tStr)
			continue
		}
		names := make([]string, len(f.Names))
		for i, n := range f.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+tStr)
	}
	return strings.Join(parts, ", ")
}

func exprStringCompact(e ast.Expr) string {
	switch v := e.(type) {
	case nil:
		return ""
	case *ast.Ident:
		return v.Name
	case *ast.StarExpr:
		return "*" + exprStringCompact(v.X)
	case *ast.SelectorExpr:
		return exprStringCompact(v.X) + "." + v.Sel.Name
	case *ast.ArrayType:
		if v.Len == nil {
			return "[]" + exprStringCompact(v.Elt)
		}
		return "[...]" + exprStringCompact(v.Elt)
	case *ast.MapType:
		return "map[" + exprStringCompact(v.Key) + "]" + exprStringCompact(v.Value)
	case *ast.ChanType:
		switch v.Dir {
		case ast.SEND:
			return "chan<- " + exprStringCompact(v.Value)
		case ast.RECV:
			return "<-chan " + exprStringCompact(v.Value)
		default:
			return "chan " + exprStringCompact(v.Value)
		}
	case *ast.Ellipsis:
		return "..." + exprStringCompact(v.Elt)
	case *ast.FuncType:
		return "func(" + formatFieldListCompact(v.Params) + ")"
	case *ast.InterfaceType:
		return "interface{}"
	case *ast.StructType:
		return "struct{}"
	case *ast.IndexExpr:
		return exprStringCompact(v.X) + "[" + exprStringCompact(v.Index) + "]"
	case *ast.IndexListExpr:
		args := make([]string, len(v.Indices))
		for i, ix := range v.Indices {
			args[i] = exprStringCompact(ix)
		}
		return exprStringCompact(v.X) + "[" + strings.Join(args, ", ") + "]"
	default:
		return "any"
	}
}

func sortSymbolsDeterministic(syms []model.Symbol) {
	sort.Slice(syms, func(i, j int) bool {
		if syms[i].SymbolID != syms[j].SymbolID {
			return syms[i].SymbolID < syms[j].SymbolID
		}
		return syms[i].FilePath < syms[j].FilePath
	})
}
