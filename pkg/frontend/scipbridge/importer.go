package scipbridge

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ImportSCIPFile reads a SCIP binary index file from disk and imports it into a
// TierCompilerVerified spi.SemanticUnit scoped to scope.
func ImportSCIPFile(path string, scope spi.BuildScope) (spi.SemanticUnit, error) {
	data, err := safefs.ReadRegularFileBounded(path, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return spi.SemanticUnit{}, fmt.Errorf("scipbridge: read %s: %w", path, err)
	}
	return ImportSCIP(data, scope)
}

// ImportSCIP decodes a SCIP binary protobuf payload and maps its documents,
// symbol definitions, enclosing-scope references/calls/field-accesses, and
// relationships into a canonical spi.SemanticUnit at TierCompilerVerified.
func ImportSCIP(data []byte, scope spi.BuildScope) (spi.SemanticUnit, error) {
	idx, err := DecodeIndex(data)
	if err != nil {
		return spi.SemanticUnit{}, err
	}

	scopedByPath := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, sf := range scope.Files {
		scopedByPath[filepath.ToSlash(sf.Path)] = sf
	}

	extInfo := make(map[string]SymbolInformation, len(idx.ExternalSymbols))
	for _, s := range idx.ExternalSymbols {
		if s.Symbol != "" {
			extInfo[s.Symbol] = s
		}
	}

	// Index all SymbolInformation across all documents as well, so cross-file
	// references know target kind/displayName.
	allSymInfo := make(map[string]SymbolInformation, len(extInfo))
	for k, v := range extInfo {
		allSymInfo[k] = v
	}
	docPathBySCIP := make(map[string]string)
	docLangBySCIP := make(map[string]string)
	for _, doc := range idx.Documents {
		rel := filepath.ToSlash(doc.RelativePath)
		for _, s := range doc.Symbols {
			if s.Symbol != "" {
				allSymInfo[s.Symbol] = s
				docPathBySCIP[s.Symbol] = rel
				docLangBySCIP[s.Symbol] = doc.Language
			}
		}
		for _, occ := range doc.Occurrences {
			if occ.Symbol != "" && (occ.SymbolRoles&RoleDefinition) != 0 {
				if _, exists := docPathBySCIP[occ.Symbol]; !exists {
					docPathBySCIP[occ.Symbol] = rel
					docLangBySCIP[occ.Symbol] = doc.Language
				}
			}
		}
	}

	unit := spi.SemanticUnit{
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	inScopeSyms := make(map[string]model.Symbol)
	outsideSyms := make(map[string]model.Symbol)
	edgeDedup := make(map[string]spi.EdgeSpec)
	pkgSet := make(map[string]bool)

	addEdge := func(e spi.EdgeSpec) {
		if e.SrcSymbolID == "" || e.DstSymbolID == "" || e.SrcSymbolID == e.DstSymbolID {
			return
		}
		if e.Provenance == 0 {
			e.Provenance = spi.TierCompilerVerified
		}
		if e.Count <= 0 {
			e.Count = 1
		}
		key := fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
		if _, dup := edgeDedup[key]; dup {
			return
		}
		edgeDedup[key] = e
	}

	ensureOutside := func(scipSym, fallbackLang string) string {
		targetPath := docPathBySCIP[scipSym]
		targetLang := docLangBySCIP[scipSym]
		if targetLang == "" {
			targetLang = fallbackLang
		}
		canonID, parts := MapSCIPSymbol(scipSym, targetLang, targetPath)
		if _, exists := inScopeSyms[canonID]; exists {
			return canonID
		}
		if _, exists := outsideSyms[canonID]; !exists {
			info := allSymInfo[scipSym]
			name := info.DisplayName
			if name == "" {
				name = identity.SimpleName(parts.SymbolPath)
			}
			kind, langKind := mapSCIPKind(info.Kind, scipSym)
			outsideSyms[canonID] = model.Symbol{
				SymbolID:      canonID,
				Language:      parts.Lang,
				Kind:          kind,
				LangKind:      langKind,
				Name:          name,
				SimpleName:    identity.SimpleName(parts.SymbolPath),
				QualifiedName: parts.ModuleID + ":" + parts.SymbolPath,
				Layer:         model.LayerOutside,
				Signature:     extractSignature(info),
				DocSummary:    strings.Join(info.Documentation, "\n"),
				Provenance:    spi.TierCompilerVerified,
				IsReachable:   true,
			}
		}
		return canonID
	}

	type defSpan struct {
		scipSym   string
		canonID   string
		startLine int
		startCol  int
		endLine   int
		endCol    int
	}

	for _, doc := range idx.Documents {
		relPath := filepath.ToSlash(doc.RelativePath)
		sf, hasScopeFile := scopedByPath[relPath]
		if len(scopedByPath) > 0 && !hasScopeFile {
			// Skip documents outside scope when explicit scope files were supplied.
			continue
		}

		docLang := canonicalLang(doc.Language, sf.Language, relPath)
		if unit.Language == "" && docLang != "" {
			unit.Language = docLang
		}
		layer := sf.Layer
		if layer == "" {
			layer = model.LayerProduction
		}

		docSymInfo := make(map[string]SymbolInformation, len(doc.Symbols))
		for _, s := range doc.Symbols {
			if s.Symbol != "" {
				docSymInfo[s.Symbol] = s
			}
		}

		var defs []defSpan

		// Pass 1: Collect Definitions and build symbols.
		for _, occ := range doc.Occurrences {
			if occ.Symbol == "" || (occ.SymbolRoles&RoleDefinition) == 0 {
				continue
			}
			occLayer := layer
			if !hasScopeFile {
				if (occ.SymbolRoles & RoleTest) != 0 {
					occLayer = model.LayerTest
				} else if (occ.SymbolRoles & RoleGenerated) != 0 {
					occLayer = model.LayerGenerated
				}
			}

			canonID, parts := MapSCIPSymbol(occ.Symbol, docLang, relPath)
			info, ok := docSymInfo[occ.Symbol]
			if !ok {
				info = allSymInfo[occ.Symbol]
			}

			sl, sc, el, ec := spanFromRange(occ.Range)
			if len(occ.EnclosingRange) >= 3 {
				esl, esc, eel, eec := spanFromRange(occ.EnclosingRange)
				if esl > 0 && eel >= el {
					sl, sc, el, ec = esl, esc, eel, eec
				}
			}

			kind, langKind := mapSCIPKind(info.Kind, occ.Symbol)
			name := info.DisplayName
			if name == "" {
				name = identity.SimpleName(parts.SymbolPath)
			}
			qname := parts.ModuleID + ":" + parts.SymbolPath
			if parts.OverloadSig != "" {
				qname += "#" + parts.OverloadSig
			}
			if parts.LocalDisamb != "" {
				qname += "@" + parts.LocalDisamb
			}
			pkgSet[parts.ModuleID] = true

			sym := model.Symbol{
				SymbolID:      canonID,
				Language:      parts.Lang,
				Kind:          kind,
				LangKind:      langKind,
				Name:          name,
				SimpleName:    identity.SimpleName(parts.SymbolPath),
				QualifiedName: qname,
				FilePath:      relPath,
				StartLine:     sl,
				EndLine:       el,
				Layer:         occLayer,
				Signature:     extractSignature(info),
				DocSummary:    strings.Join(info.Documentation, "\n"),
				SearchTokens:  strings.ReplaceAll(parts.SymbolPath, ".", " "),
				Provenance:    spi.TierCompilerVerified,
				IsReachable:   true,
			}

			// If same symbol defined multiple times, widen span.
			if prev, exists := inScopeSyms[canonID]; exists {
				if prev.StartLine > 0 && (sym.StartLine == 0 || prev.StartLine < sym.StartLine) {
					sym.StartLine = prev.StartLine
				}
				if prev.EndLine > sym.EndLine {
					sym.EndLine = prev.EndLine
				}
			}
			inScopeSyms[canonID] = sym
			defs = append(defs, defSpan{
				scipSym:   occ.Symbol,
				canonID:   canonID,
				startLine: sl,
				startCol:  sc,
				endLine:   el,
				endCol:    ec,
			})
		}

		// Also materialize SymbolInformation entries that didn't have an explicit
		// occurrence (e.g. synthetic container or module symbols) and emit Relationships.
		for _, info := range doc.Symbols {
			if info.Symbol == "" {
				continue
			}
			srcID, parts := MapSCIPSymbol(info.Symbol, docLang, relPath)
			if _, exists := inScopeSyms[srcID]; !exists {
				kind, langKind := mapSCIPKind(info.Kind, info.Symbol)
				name := info.DisplayName
				if name == "" {
					name = identity.SimpleName(parts.SymbolPath)
				}
				inScopeSyms[srcID] = model.Symbol{
					SymbolID:      srcID,
					Language:      parts.Lang,
					Kind:          kind,
					LangKind:      langKind,
					Name:          name,
					SimpleName:    identity.SimpleName(parts.SymbolPath),
					QualifiedName: parts.ModuleID + ":" + parts.SymbolPath,
					FilePath:      relPath,
					StartLine:     1,
					EndLine:       1,
					Layer:         layer,
					Signature:     extractSignature(info),
					DocSummary:    strings.Join(info.Documentation, "\n"),
					Provenance:    spi.TierCompilerVerified,
					IsReachable:   true,
				}
			}
			defLine := 0
			for _, d := range defs {
				if d.canonID == srcID {
					defLine = d.startLine
					break
				}
			}
			if info.EnclosingSymbol != "" {
				encID := ensureOutside(info.EnclosingSymbol, docLang)
				addEdge(spi.EdgeSpec{
					SrcSymbolID: encID,
					DstSymbolID: srcID,
					KindID:      model.EdgeContains,
					Line:        defLine,
					Provenance:  spi.TierCompilerVerified,
				})
			}
			for _, rel := range info.Relationships {
				if rel.Symbol == "" {
					continue
				}
				dstID := ensureOutside(rel.Symbol, docLang)
				if rel.IsImplementation {
					addEdge(spi.EdgeSpec{
						SrcSymbolID:  srcID,
						DstSymbolID:  dstID,
						KindID:       model.EdgeImplements,
						Line:         defLine,
						Provenance:   spi.TierCompilerVerified,
						DispatchKind: "scip",
					})
				}
				if rel.IsTypeDefinition {
					addEdge(spi.EdgeSpec{
						SrcSymbolID: srcID,
						DstSymbolID: dstID,
						KindID:      model.EdgeUsesType,
						Line:        defLine,
						Provenance:  spi.TierCompilerVerified,
					})
				}
				if rel.IsReference {
					addEdge(spi.EdgeSpec{
						SrcSymbolID: srcID,
						DstSymbolID: dstID,
						KindID:      model.EdgeReferences,
						Line:        defLine,
						Provenance:  spi.TierCompilerVerified,
					})
				}
				if rel.IsDefinition {
					addEdge(spi.EdgeSpec{
						SrcSymbolID: srcID,
						DstSymbolID: dstID,
						KindID:      model.EdgeDefines,
						Line:        defLine,
						Provenance:  spi.TierCompilerVerified,
					})
				}
			}
		}

		// Pass 2: Attribute reference/read/write/import occurrences to enclosing definitions.
		for _, occ := range doc.Occurrences {
			if occ.Symbol == "" || (occ.SymbolRoles&RoleDefinition) != 0 {
				continue
			}
			sl, sc, _, _ := spanFromRange(occ.Range)
			enclosingID := findEnclosingDef(defs, sl, sc, occ.Symbol)
			if enclosingID == "" {
				continue
			}
			dstID := ensureOutside(occ.Symbol, docLang)
			if dstID == enclosingID {
				continue
			}

			edgeKind := classifyOccurrenceEdge(occ.SymbolRoles, occ.Symbol, allSymInfo[occ.Symbol])
			addEdge(spi.EdgeSpec{
				SrcSymbolID: enclosingID,
				DstSymbolID: dstID,
				KindID:      edgeKind,
				Line:        sl,
				Provenance:  spi.TierCompilerVerified,
			})

			if depFile := docPathBySCIP[occ.Symbol]; depFile != "" && depFile != relPath {
				unit.Dependencies[relPath] = appendUniqueStr(unit.Dependencies[relPath], depFile)
			}
		}
	}

	// Materialize symbols & edges deterministically.
	for _, s := range inScopeSyms {
		unit.Symbols = append(unit.Symbols, s)
	}
	for id, osym := range outsideSyms {
		if _, exists := inScopeSyms[id]; !exists {
			unit.Symbols = append(unit.Symbols, osym)
		}
	}
	sort.Slice(unit.Symbols, func(i, j int) bool {
		return unit.Symbols[i].SymbolID < unit.Symbols[j].SymbolID
	})

	for _, e := range edgeDedup {
		unit.Edges = append(unit.Edges, e)
	}
	sort.Slice(unit.Edges, func(i, j int) bool {
		if unit.Edges[i].SrcSymbolID != unit.Edges[j].SrcSymbolID {
			return unit.Edges[i].SrcSymbolID < unit.Edges[j].SrcSymbolID
		}
		if unit.Edges[i].KindID != unit.Edges[j].KindID {
			return unit.Edges[i].KindID < unit.Edges[j].KindID
		}
		if unit.Edges[i].DstSymbolID != unit.Edges[j].DstSymbolID {
			return unit.Edges[i].DstSymbolID < unit.Edges[j].DstSymbolID
		}
		return unit.Edges[i].Line < unit.Edges[j].Line
	})

	for pkg := range pkgSet {
		unit.Packages = append(unit.Packages, pkg)
	}
	sort.Strings(unit.Packages)
	for k := range unit.Dependencies {
		sort.Strings(unit.Dependencies[k])
	}

	return unit, nil
}

// MapSCIPSymbol translates an official SCIP symbol string (e.g.
// "scip-typescript npm pkg 1.0.0 src/client/`HttpClient`#fetchUser().")
// into a Canonical SymbolID Grammar v2 string and its parsed identity.Parts.
func MapSCIPSymbol(scipSym, docLang, docRelPath string) (string, identity.Parts) {
	if strings.HasPrefix(scipSym, "local ") {
		lang := canonicalLang(docLang, "", docRelPath)
		if lang == "" {
			lang = identity.LangTS
		}
		mod := sanitizeModuleID(docRelPath, lang)
		localID := strings.TrimSpace(strings.TrimPrefix(scipSym, "local "))
		parts := identity.Parts{
			Lang:        lang,
			ModuleID:    mod,
			SymbolPath:  "local_" + sanitizeToken(localID),
			LocalDisamb: fmt.Sprintf("%s:%s", mod, sanitizeToken(localID)),
		}
		return identity.Format(parts), parts
	}

	scheme, _, pkgName, _, descriptors := splitSCIPSymbol(scipSym)
	lang := langFromSCIPScheme(scheme, docLang, docRelPath)

	nsSegs, pathSegs, overload := parseSCIPDescriptors(descriptors)
	moduleID := buildModuleID(lang, pkgName, nsSegs, docRelPath)
	symbolPath := buildSymbolPath(lang, pathSegs, docRelPath)

	parts := identity.Parts{
		Lang:        lang,
		ModuleID:    moduleID,
		SymbolPath:  symbolPath,
		OverloadSig: overload,
	}
	return identity.Format(parts), parts
}

func splitSCIPSymbol(s string) (scheme, manager, pkgName, version, descriptors string) {
	tokens := make([]string, 0, 5)
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			// SCIP escapes literal spaces inside tokens as double spaces ("  ").
			if i+1 < len(s) && s[i+1] == ' ' {
				cur.WriteByte(' ')
				i++
				continue
			}
			tokens = append(tokens, cur.String())
			cur.Reset()
			if len(tokens) == 4 {
				descriptors = s[i+1:]
				break
			}
			continue
		}
		cur.WriteByte(s[i])
	}
	if len(tokens) < 4 {
		tokens = append(tokens, cur.String())
	}
	for len(tokens) < 4 {
		tokens = append(tokens, "")
	}
	return tokens[0], tokens[1], tokens[2], tokens[3], descriptors
}

func langFromSCIPScheme(scheme, docLang, relPath string) string {
	low := strings.ToLower(scheme)
	switch {
	case strings.Contains(low, "typescript"):
		if canonicalLang(docLang, "", relPath) == identity.LangJS {
			return identity.LangJS
		}
		return identity.LangTS
	case strings.Contains(low, "javascript"):
		return identity.LangJS
	case strings.Contains(low, "python"):
		return identity.LangPython
	case strings.Contains(low, "rust"):
		return identity.LangRust
	case strings.Contains(low, "java"):
		return identity.LangJava
	case strings.Contains(low, "clang"), strings.Contains(low, "cpp"):
		if canonicalLang(docLang, "", relPath) == identity.LangC {
			return identity.LangC
		}
		return identity.LangCPP
	case strings.Contains(low, "go"):
		return identity.LangGo
	default:
		if l := canonicalLang(docLang, "", relPath); l != "" {
			return l
		}
		return identity.LangTS
	}
}

func canonicalLang(docLang, scopeLang, relPath string) string {
	for _, candidate := range []string{docLang, scopeLang} {
		switch strings.ToLower(strings.TrimSpace(candidate)) {
		case "ts", "tsx", "typescript":
			return identity.LangTS
		case "js", "jsx", "javascript", "mjs", "cjs":
			return identity.LangJS
		case "py", "python":
			return identity.LangPython
		case "rs", "rust":
			return identity.LangRust
		case "java":
			return identity.LangJava
		case "c":
			return identity.LangC
		case "cpp", "c++", "cc", "cxx":
			return identity.LangCPP
		case "go", "golang":
			return identity.LangGo
		}
	}
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".ts", ".tsx", ".mts", ".cts":
		return identity.LangTS
	case ".js", ".jsx", ".mjs", ".cjs":
		return identity.LangJS
	case ".py":
		return identity.LangPython
	case ".rs":
		return identity.LangRust
	case ".java":
		return identity.LangJava
	case ".c":
		return identity.LangC
	case ".cc", ".cpp", ".cxx", ".hpp":
		return identity.LangCPP
	case ".go":
		return identity.LangGo
	}
	return ""
}

type scipSeg struct {
	name     string
	kind     byte // '/', '#', '.', '!', ':'
	disambig string
}

func parseSCIPDescriptors(desc string) (nsSegs []string, pathSegs []scipSeg, overload string) {
	i := 0
	n := len(desc)
	for i < n {
		// Skip type parameter [T] or parameter (x) descriptors that don't start an ident.
		if desc[i] == '[' {
			end := strings.IndexByte(desc[i:], ']')
			if end >= 0 {
				i += end + 1
				continue
			}
		}
		if desc[i] == '(' {
			end := strings.IndexByte(desc[i:], ')')
			if end >= 0 {
				i += end + 1
				continue
			}
		}

		// Read identifier (backtick-escaped or plain).
		var name string
		if desc[i] == '`' {
			i++
			var nb strings.Builder
			for i < n {
				if desc[i] == '`' {
					if i+1 < n && desc[i+1] == '`' {
						nb.WriteByte('`')
						i += 2
						continue
					}
					i++
					break
				}
				nb.WriteByte(desc[i])
				i++
			}
			name = nb.String()
		} else {
			start := i
			for i < n && !isSCIPSuffix(desc[i]) && desc[i] != '(' && desc[i] != '[' {
				i++
			}
			name = desc[start:i]
		}

		// Read optional method disambiguator "(...)" before '.'
		var disambig string
		if i < n && desc[i] == '(' {
			end := strings.IndexByte(desc[i:], ')')
			if end >= 0 {
				inner := desc[i+1 : i+end]
				if inner != "" {
					disambig = inner
				}
				i += end + 1
			}
		}

		var suffix byte = '.'
		if i < n && isSCIPSuffix(desc[i]) {
			suffix = desc[i]
			i++
		}

		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}

		if suffix == '/' {
			nsSegs = append(nsSegs, name)
			continue
		}
		pathSegs = append(pathSegs, scipSeg{
			name:     name,
			kind:     suffix,
			disambig: disambig,
		})
		if disambig != "" {
			overload = disambig
		}
	}
	return nsSegs, pathSegs, overload
}

func isSCIPSuffix(c byte) bool {
	return c == '/' || c == '#' || c == '.' || c == '!' || c == ':'
}

func buildModuleID(lang, pkgName string, nsSegs []string, docRelPath string) string {
	var cleanedNS []string
	for _, s := range nsSegs {
		s = strings.Trim(s, "`/")
		if s == "" || s == "." {
			continue
		}
		cleanedNS = append(cleanedNS, s)
	}

	switch lang {
	case identity.LangTS, identity.LangJS:
		if docRelPath != "" && len(cleanedNS) == 0 {
			return sanitizeModuleID(docRelPath, lang)
		}
		if len(cleanedNS) > 0 {
			joined := strings.Join(cleanedNS, "/")
			if docRelPath != "" && (strings.HasSuffix(docRelPath, ".ts") || strings.HasSuffix(docRelPath, ".tsx") || strings.HasSuffix(docRelPath, ".js") || strings.HasSuffix(docRelPath, ".jsx")) {
				// Prefer document relative path when nsSegs look like file path segments.
				if strings.Contains(docRelPath, joined) || strings.HasSuffix(joined, ".ts") || strings.HasSuffix(joined, ".js") {
					return sanitizeModuleID(docRelPath, lang)
				}
			}
			return sanitizeModuleID(joined, lang)
		}
		if pkgName != "" && pkgName != "." {
			return sanitizeModuleID(pkgName, lang)
		}
		return "unknown"

	case identity.LangPython:
		if len(cleanedNS) > 0 {
			var modParts []string
			for _, p := range cleanedNS {
				p = strings.TrimSuffix(p, ".py")
				if p == "__init__" || p == "" {
					continue
				}
				modParts = append(modParts, p)
			}
			if len(modParts) > 0 {
				return sanitizeModuleID(strings.Join(modParts, "."), lang)
			}
		}
		if docRelPath != "" {
			mod := strings.TrimSuffix(filepath.ToSlash(docRelPath), ".py")
			mod = strings.TrimSuffix(mod, "/__init__")
			return sanitizeModuleID(strings.ReplaceAll(mod, "/", "."), lang)
		}
		if pkgName != "" && pkgName != "." {
			return sanitizeModuleID(pkgName, lang)
		}
		return "main"

	case identity.LangRust:
		var parts []string
		if pkgName != "" && pkgName != "." {
			parts = append(parts, sanitizeToken(pkgName))
		}
		for _, s := range cleanedNS {
			parts = append(parts, sanitizeToken(s))
		}
		if len(parts) > 0 {
			return strings.Join(parts, "::")
		}
		return "crate"

	case identity.LangJava:
		if len(cleanedNS) > 0 {
			return sanitizeModuleID(strings.Join(cleanedNS, "."), lang)
		}
		if pkgName != "" && pkgName != "." {
			return sanitizeModuleID(strings.ReplaceAll(pkgName, ":", "."), lang)
		}
		return "default"

	case identity.LangC, identity.LangCPP:
		if docRelPath != "" {
			return "tu:" + sanitizeModuleID(docRelPath, lang)
		}
		if len(cleanedNS) > 0 {
			return strings.Join(cleanedNS, "::")
		}
		return "extern"

	default:
		if len(cleanedNS) > 0 {
			return sanitizeModuleID(strings.Join(cleanedNS, "/"), lang)
		}
		if docRelPath != "" {
			return sanitizeModuleID(docRelPath, lang)
		}
		return "root"
	}
}

func buildSymbolPath(lang string, segs []scipSeg, docRelPath string) string {
	if len(segs) == 0 {
		if docRelPath != "" {
			base := filepath.Base(docRelPath)
			return sanitizeToken(strings.TrimSuffix(base, filepath.Ext(base)))
		}
		return "module"
	}
	names := make([]string, 0, len(segs))
	for _, s := range segs {
		names = append(names, sanitizeToken(s.name))
	}
	if lang == identity.LangCPP && len(names) > 1 {
		return strings.Join(names, "::")
	}
	return strings.Join(names, ".")
}

func sanitizeModuleID(s, lang string) string {
	s = strings.TrimSpace(filepath.ToSlash(s))
	if lang != identity.LangC && lang != identity.LangCPP {
		s = strings.ReplaceAll(s, ":", "_")
	}
	s = strings.ReplaceAll(s, " ", "_")
	if s == "" {
		return "root"
	}
	return s
}

func sanitizeToken(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, ":", "_")
	s = strings.ReplaceAll(s, "@", "_")
	s = strings.ReplaceAll(s, "#", "_")
	if s == "" {
		return "anon"
	}
	return s
}

func spanFromRange(r []int32) (startLine, startCol, endLine, endCol int) {
	switch len(r) {
	case 3:
		return int(r[0]) + 1, int(r[1]), int(r[0]) + 1, int(r[2])
	case 4:
		return int(r[0]) + 1, int(r[1]), int(r[2]) + 1, int(r[3])
	default:
		return 0, 0, 0, 0
	}
}

func findEnclosingDef[T interface {
	~struct {
		scipSym   string
		canonID   string
		startLine int
		startCol  int
		endLine   int
		endCol    int
	}
}](defs []T, line, col int, selfSym string) string {
	bestID := ""
	bestSpan := int(^uint(0) >> 1)
	for _, d := range defs {
		ds := struct {
			scipSym   string
			canonID   string
			startLine int
			startCol  int
			endLine   int
			endCol    int
		}(d)
		if ds.scipSym == selfSym {
			continue
		}
		if ds.startLine <= 0 || ds.endLine <= 0 {
			continue
		}
		if line < ds.startLine || line > ds.endLine {
			continue
		}
		if line == ds.startLine && col < ds.startCol {
			continue
		}
		if line == ds.endLine && ds.endCol > 0 && col > ds.endCol {
			continue
		}
		span := (ds.endLine-ds.startLine)*10000 + (ds.endCol - ds.startCol)
		if span < bestSpan {
			bestSpan = span
			bestID = ds.canonID
		}
	}
	return bestID
}

func classifyOccurrenceEdge(roles int32, scipSym string, info SymbolInformation) model.EdgeKindID {
	if (roles & RoleImport) != 0 {
		return model.EdgeImports
	}
	if (roles & RoleWriteAccess) != 0 {
		return model.EdgeWritesField
	}
	if (roles & RoleReadAccess) != 0 {
		if info.Kind == SymbolKindField || info.Kind == SymbolKindProperty {
			return model.EdgeReadsField
		}
		if isCallableInfo(scipSym, info) {
			return model.EdgeCalls
		}
		if info.Kind == SymbolKindVariable {
			return model.EdgeReadsField
		}
		return model.EdgeReferences
	}
	if isCallableInfo(scipSym, info) {
		return model.EdgeCalls
	}
	if info.Kind == SymbolKindField || info.Kind == SymbolKindProperty {
		return model.EdgeReadsField
	}
	return model.EdgeReferences
}

func isCallableInfo(scipSym string, info SymbolInformation) bool {
	switch info.Kind {
	case SymbolKindFunction, SymbolKindMethod, SymbolKindConstructor, SymbolKindMacro:
		return true
	}
	return strings.HasSuffix(scipSym, ").") || strings.Contains(scipSym, "().")
}

func mapSCIPKind(kind int32, scipSym string) (modelKind, langKind string) {
	switch kind {
	case SymbolKindClass:
		return "type", "Class"
	case SymbolKindStruct:
		return "type", "Struct"
	case SymbolKindInterface:
		return "interface", "Interface"
	case SymbolKindTrait:
		return "interface", "Trait"
	case SymbolKindEnum:
		return "type", "Enum"
	case SymbolKindEnumMember:
		return "constant", "EnumMember"
	case SymbolKindMethod:
		return "callable", "Method"
	case SymbolKindConstructor:
		return "callable", "Constructor"
	case SymbolKindFunction:
		return "callable", "Function"
	case SymbolKindMacro:
		return "callable", "Macro"
	case SymbolKindField, SymbolKindProperty:
		return "field", "Field"
	case SymbolKindConstant:
		return "constant", "Constant"
	case SymbolKindVariable:
		return "variable", "Variable"
	case SymbolKindModule, SymbolKindNamespace, SymbolKindPackage:
		return "module", "Module"
	case SymbolKindType, SymbolKindTypeAlias:
		return "type", "TypeAlias"
	}
	if strings.HasSuffix(scipSym, ").") || strings.Contains(scipSym, "().") {
		return "callable", "Callable"
	}
	if strings.HasSuffix(scipSym, "#") {
		return "type", "Type"
	}
	if strings.HasSuffix(scipSym, "/") {
		return "module", "Module"
	}
	return "variable", "Symbol"
}

func extractSignature(info SymbolInformation) string {
	if info.SignatureDocumentation != nil && info.SignatureDocumentation.Text != "" {
		return strings.TrimSpace(info.SignatureDocumentation.Text)
	}
	if len(info.Documentation) > 0 {
		first := strings.TrimSpace(info.Documentation[0])
		first = strings.TrimPrefix(first, "```ts\n")
		first = strings.TrimPrefix(first, "```python\n")
		first = strings.TrimPrefix(first, "```rust\n")
		first = strings.TrimPrefix(first, "```java\n")
		first = strings.TrimSuffix(first, "\n```")
		return strings.TrimSpace(first)
	}
	return ""
}

func appendUniqueStr(slice []string, val string) []string {
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	return append(slice, val)
}
