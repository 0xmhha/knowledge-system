package linkers

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

// SolidityABILinker links Solidity contracts, functions, and events to Go
// abigen bindings/callers and TypeScript ethers/viem contract clients via
// EdgeBindsTo and EdgeCalls.
type SolidityABILinker struct{}

// NewSolidityABILinker returns a Solidity ABI CrossLangLinker.
func NewSolidityABILinker() *SolidityABILinker {
	return &SolidityABILinker{}
}

// Name returns "solidity_abi".
func (*SolidityABILinker) Name() string {
	return "solidity_abi"
}

type solContractTarget struct {
	sym  model.Symbol
	name string
}

type solFuncTarget struct {
	sym      model.Symbol
	contract string
	funcName string
}

type solEventTarget struct {
	sym       model.Symbol
	contract  string
	eventName string
}

// Link resolves Go abigen / Pack / Call callers and TypeScript ethers / viem
// contract clients against Solidity contract and function declarations.
func (*SolidityABILinker) Link(ctx context.Context, units []spi.SemanticUnit) ([]model.Edge, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var contracts []solContractTarget
	contractByLower := make(map[string][]solContractTarget)
	funcsByLower := make(map[string][]solFuncTarget)
	eventsByLower := make(map[string][]solEventTarget)
	symByID := make(map[string]model.Symbol)

	for _, u := range units {
		for _, s := range u.Symbols {
			symByID[s.SymbolID] = s
			if s.Language != identity.LangSol {
				continue
			}
			switch {
			case s.LangKind == "SolContract" || s.LangKind == "SolInterface" || s.LangKind == "SolLibrary" ||
				((s.Kind == "type" || s.Kind == "interface") && s.LangKind != "SolEvent" && s.LangKind != "SolError" && !strings.Contains(s.QualifiedName, ".")):
				ct := solContractTarget{sym: s, name: s.SimpleName}
				contracts = append(contracts, ct)
				contractByLower[strings.ToLower(s.SimpleName)] = append(contractByLower[strings.ToLower(s.SimpleName)], ct)
			case s.Kind == "callable" || s.LangKind == "SolFunction":
				cname, fname := splitSolMemberPath(s)
				if fname != "" {
					ft := solFuncTarget{sym: s, contract: cname, funcName: fname}
					funcsByLower[strings.ToLower(fname)] = append(funcsByLower[strings.ToLower(fname)], ft)
				}
			case s.LangKind == "SolEvent" || s.SubKind == "event":
				cname, ename := splitSolMemberPath(s)
				if ename != "" {
					et := solEventTarget{sym: s, contract: cname, eventName: ename}
					eventsByLower[strings.ToLower(ename)] = append(eventsByLower[strings.ToLower(ename)], et)
				}
			}
		}
	}

	if len(contracts) == 0 && len(funcsByLower) == 0 {
		return nil, nil
	}

	edgeMap := make(map[string]model.Edge)
	addEdge := func(srcID, dstID string, kind model.EdgeKindID, line int, prov model.ProvenanceTier, dispatch string) {
		if srcID == "" || dstID == "" || srcID == dstID {
			return
		}
		if prov == 0 {
			prov = model.TierASTStructural
		}
		srcPK := identity.SymPK(srcID)
		dstPK := identity.SymPK(dstID)
		key := fmt.Sprintf("%d|%d|%d|%d|%s", srcPK, kind, dstPK, line, dispatch)
		if _, exists := edgeMap[key]; exists {
			return
		}
		edgeMap[key] = model.Edge{
			SrcPK:        srcPK,
			DstPK:        dstPK,
			KindID:       kind,
			Line:         line,
			Count:        1,
			Provenance:   prov,
			DispatchKind: dispatch,
		}
	}

	for _, u := range units {
		for _, s := range u.Symbols {
			if s.Layer == model.LayerOutside {
				continue
			}

			switch s.Language {
			case identity.LangGo:
				// Go abigen contract structs (*Transactor, *Caller, *Session, *Filterer, or <Contract>).
				if s.Kind == "type" {
					if base := stripAbigenSuffix(s.SimpleName); base != "" {
						if cands := contractByLower[strings.ToLower(base)]; len(cands) > 0 {
							addEdge(s.SymbolID, cands[0].sym.SymbolID, model.EdgeBindsTo, s.StartLine, s.Provenance, "abigen_abi")
							addEdge(cands[0].sym.SymbolID, s.SymbolID, model.EdgeBindsTo, cands[0].sym.StartLine, s.Provenance, "abigen_abi")
						}
					}
				}
				// Go abigen methods ((*VaultTransactor).Deposit -> sol:...:Vault.deposit#(...))
				if s.Kind == "callable" {
					recv := extractGoReceiverOrContainer(s)
					baseContract := stripAbigenSuffix(recv)
					if baseContract != "" {
						fnLower := strings.ToLower(s.SimpleName)
						if cands := funcsByLower[fnLower]; len(cands) > 0 {
							target := pickBestSolFunc(cands, baseContract)
							addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeBindsTo, s.StartLine, s.Provenance, "sol_abi")
							addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeCalls, s.StartLine, s.Provenance, "sol_abi")
						}
						// Watch<Event> / Filter<Event> -> SolEvent
						for _, evPrefix := range []string{"watch", "filter", "parse"} {
							if strings.HasPrefix(fnLower, evPrefix) && len(fnLower) > len(evPrefix) {
								evName := strings.TrimPrefix(fnLower, evPrefix)
								if evCands := eventsByLower[evName]; len(evCands) > 0 {
									target := pickBestSolEvent(evCands, baseContract)
									addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeBindsTo, s.StartLine, s.Provenance, "sol_abi")
								}
							}
						}
					}
				}

			case identity.LangTS, identity.LangJS:
				// TS client/typechain class (VaultClient, Vault, Vault__factory, VaultContract) <-> Sol Contract.
				if s.Kind == "type" || s.LangKind == "Class" {
					if base := stripTSContractSuffix(s.SimpleName); base != "" {
						if cands := contractByLower[strings.ToLower(base)]; len(cands) > 0 {
							addEdge(cands[0].sym.SymbolID, s.SymbolID, model.EdgeBindsTo, cands[0].sym.StartLine, s.Provenance, "sol_abi")
							addEdge(s.SymbolID, cands[0].sym.SymbolID, model.EdgeBindsTo, s.StartLine, s.Provenance, "sol_abi")
						}
					}
				}
				// TS client method (VaultClient.deposit -> sol:...:Vault.deposit#(...))
				if s.Kind == "callable" {
					container := extractMemberContainer(s)
					baseContract := stripTSContractSuffix(container)
					if baseContract != "" {
						if cands := funcsByLower[strings.ToLower(s.SimpleName)]; len(cands) > 0 {
							if _, hasContract := contractByLower[strings.ToLower(baseContract)]; hasContract {
								target := pickBestSolFunc(cands, baseContract)
								addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeBindsTo, s.StartLine, s.Provenance, "sol_abi")
								addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeCalls, s.StartLine, s.Provenance, "sol_abi")
							}
						}
					}
				}
			}
		}

		// Link explicit Go ABI Pack/Call or TS ethers/viem contract call UnresolvedRefs & StmtFacts.
		for _, ref := range u.UnresolvedRefs {
			srcSym, ok := symByID[ref.SrcSymbolID]
			if !ok {
				continue
			}
			if srcSym.Language != identity.LangGo && srcSym.Language != identity.LangTS && srcSym.Language != identity.LangJS {
				continue
			}
			if targetFunc := extractABICallTarget(ref.WrittenTarget, funcsByLower); targetFunc != nil {
				addEdge(srcSym.SymbolID, targetFunc.sym.SymbolID, model.EdgeCalls, ref.Line, srcSym.Provenance, "sol_abi")
				addEdge(srcSym.SymbolID, targetFunc.sym.SymbolID, model.EdgeBindsTo, ref.Line, srcSym.Provenance, "sol_abi")
			}
		}
		for _, fact := range u.StmtFacts {
			if fact.FactKind != model.FactCallSite || fact.MetaTag == "" {
				continue
			}
			srcSym, ok := symByID[fact.OwnerSymbolID]
			if !ok {
				continue
			}
			if srcSym.Language != identity.LangGo && srcSym.Language != identity.LangTS && srcSym.Language != identity.LangJS {
				continue
			}
			if targetFunc := extractABICallTarget(fact.MetaTag, funcsByLower); targetFunc != nil {
				addEdge(srcSym.SymbolID, targetFunc.sym.SymbolID, model.EdgeCalls, fact.StartLine, srcSym.Provenance, "sol_abi")
				addEdge(srcSym.SymbolID, targetFunc.sym.SymbolID, model.EdgeBindsTo, fact.StartLine, srcSym.Provenance, "sol_abi")
			}
		}
	}

	return sortModelEdges(edgeMap), nil
}

func splitSolMemberPath(s model.Symbol) (contract, member string) {
	sp := s.QualifiedName
	if parts, err := identity.Parse(s.SymbolID); err == nil {
		sp = parts.SymbolPath
	}
	if hash := strings.IndexByte(sp, '#'); hash >= 0 {
		sp = sp[:hash]
	}
	if dot := strings.LastIndexByte(sp, '.'); dot > 0 {
		return sp[:dot], sp[dot+1:]
	}
	return "", sp
}

func stripAbigenSuffix(name string) string {
	for _, suf := range []string{"TransactorSession", "CallerSession", "Transactor", "Caller", "Session", "Filterer", "Raw", "Contract"} {
		if strings.HasSuffix(name, suf) && len(name) > len(suf) {
			return strings.TrimSuffix(name, suf)
		}
	}
	return name
}

func stripTSContractSuffix(name string) string {
	for _, suf := range []string{"__factory", "Client", "Contract", "Binding", "Wrapper", "Adapter"} {
		if strings.HasSuffix(name, suf) && len(name) > len(suf) {
			return strings.TrimSuffix(name, suf)
		}
	}
	return name
}

func pickBestSolFunc(cands []solFuncTarget, contractHint string) solFuncTarget {
	if len(cands) == 1 {
		return cands[0]
	}
	lowHint := strings.ToLower(contractHint)
	for _, c := range cands {
		if strings.ToLower(c.contract) == lowHint {
			return c
		}
	}
	return cands[0]
}

func pickBestSolEvent(cands []solEventTarget, contractHint string) solEventTarget {
	if len(cands) == 1 {
		return cands[0]
	}
	lowHint := strings.ToLower(contractHint)
	for _, c := range cands {
		if strings.ToLower(c.contract) == lowHint {
			return c
		}
	}
	return cands[0]
}

func extractABICallTarget(expr string, funcsByLower map[string][]solFuncTarget) *solFuncTarget {
	// Check member call `<obj>.<method>` where <obj> looks like a contract/abi binding.
	low := strings.ToLower(expr)
	if strings.Contains(low, "contract.") || strings.Contains(low, "vault.") || strings.Contains(low, "abi.") || strings.Contains(low, "bound.") {
		member := trailingMemberIdent(expr)
		if cands := funcsByLower[strings.ToLower(member)]; len(cands) > 0 {
			c := cands[0]
			return &c
		}
	}
	// Check explicit ABI Pack/Call/writeContract string literal patterns in expression.
	for fnLower, cands := range funcsByLower {
		if strings.Contains(low, `"`+fnLower+`"`) || strings.Contains(low, `'`+fnLower+`'`) {
			c := cands[0]
			return &c
		}
	}
	return nil
}

// --- Lightweight Solidity LanguageFrontend ---

// SolidityFrontend implements spi.LanguageFrontend for .sol smart contracts.
type SolidityFrontend struct{}

// NewSolidityFrontend returns a Solidity LanguageFrontend.
func NewSolidityFrontend() *SolidityFrontend {
	return &SolidityFrontend{}
}

// Language returns "sol".
func (*SolidityFrontend) Language() string {
	return identity.LangSol
}

// Extensions returns [".sol"].
func (*SolidityFrontend) Extensions() []string {
	return []string{".sol"}
}

// ExtractFast parses a single .sol file into a FastUnit.
func (*SolidityFrontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx != nil && ctx.Err() != nil {
		return spi.FastUnit{}, ctx.Err()
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/linkers: empty sol file path")
	}
	return ParseSolidity(file, content), nil
}

// EnrichSemantic parses all .sol files in scope into a SemanticUnit.
func (*SolidityFrontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	if ctx != nil && ctx.Err() != nil {
		return spi.SemanticUnit{}, ctx.Err()
	}
	var changedSet map[string]bool
	if len(changedFiles) > 0 {
		changedSet = make(map[string]bool, len(changedFiles))
		for _, cf := range changedFiles {
			changedSet[filepath.ToSlash(cf)] = true
		}
	}
	unit := spi.SemanticUnit{
		Language:     identity.LangSol,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}
	for _, sf := range scope.Files {
		rel := filepath.ToSlash(sf.Path)
		if len(changedSet) > 0 && !changedSet[rel] {
			continue
		}
		raw, err := readLinkerScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/linkers: read %s: %w", sf.Path, err)
		}
		fu := ParseSolidity(sf, raw)
		unit.Symbols = append(unit.Symbols, fu.Symbols...)
		unit.Edges = append(unit.Edges, fu.Edges...)
	}
	if dm, err := (&SolidityFrontend{}).Dependencies(ctx, scope); err == nil {
		unit.Dependencies = dm
	}
	return unit, nil
}

// Dependencies returns .sol -> imported .sol dependencies in scope.
func (*SolidityFrontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	inScope := make(map[string]bool, len(scope.Files))
	for _, sf := range scope.Files {
		inScope[filepath.ToSlash(sf.Path)] = true
	}
	deps := make(map[string][]string, len(scope.Files))
	for _, sf := range scope.Files {
		rel := filepath.ToSlash(sf.Path)
		raw, err := readLinkerScopedContent(scope.Root, sf)
		if err != nil {
			continue
		}
		fu := ParseSolidity(sf, raw)
		dir := filepath.ToSlash(filepath.Dir(rel))
		var out []string
		for _, imp := range fu.Imports {
			cand := filepath.ToSlash(filepath.Clean(filepath.Join(dir, imp)))
			if inScope[cand] && cand != rel {
				out = append(out, cand)
			} else {
				clean := filepath.ToSlash(filepath.Clean(imp))
				if inScope[clean] && clean != rel {
					out = append(out, clean)
				}
			}
		}
		sort.Strings(out)
		deps[rel] = out
	}
	return deps, nil
}

var (
	solImportRe   = regexp.MustCompile(`^\s*import\s+[^"']*["']([^"']+)["']`)
	solContractRe = regexp.MustCompile(`^\s*(?:abstract\s+)?(contract|interface|library)\s+([A-Za-z_][A-Za-z0-9_]*)(?:\s+is\s+([^{]+))?\s*\{`)
	solFuncRe     = regexp.MustCompile(`^\s*function\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)`)
	solEventRe    = regexp.MustCompile(`^\s*event\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)`)
	solErrorRe    = regexp.MustCompile(`^\s*error\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)`)
	solRevertRe   = regexp.MustCompile(`\brevert\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	solEmitRe     = regexp.MustCompile(`\bemit\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
)

// ParseSolidity parses Solidity contracts, interfaces, libraries, functions,
// events, custom errors, revert edges, and emit edges into a FastUnit.
func ParseSolidity(sf spi.ScopedFile, content []byte) spi.FastUnit {
	rel := filepath.ToSlash(sf.Path)
	layer := sf.Layer
	if layer == "" {
		layer = model.LayerProduction
	}

	fu := spi.FastUnit{
		File:    sf,
		Package: rel,
	}
	lines := strings.Split(string(content), "\n")
	var (
		curContractName string
		curContractID   string
		contractDepth   int
		curFuncID       string
		funcDepth       int
		braceDepth      int
		inBlockComment  bool
	)

	errorByName := make(map[string]string)
	eventByName := make(map[string]string)

	for idx, rawLine := range lines {
		lineNo := idx + 1
		line := stripProtoLineComment(rawLine, &inBlockComment)
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}

		if m := solImportRe.FindStringSubmatch(trim); len(m) == 2 {
			fu.Imports = append(fu.Imports, m[1])
		}

		if m := solContractRe.FindStringSubmatch(trim); len(m) >= 3 {
			kw, cname := m[1], m[2]
			kind := "type"
			langKind := "SolContract"
			if kw == "interface" {
				kind = "interface"
				langKind = "SolInterface"
			} else if kw == "library" {
				langKind = "SolLibrary"
			}
			cid := identity.Format(identity.Parts{Lang: identity.LangSol, ModuleID: rel, SymbolPath: cname})
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      cid,
				Language:      identity.LangSol,
				Kind:          kind,
				LangKind:      langKind,
				Name:          cname,
				SimpleName:    cname,
				QualifiedName: cname,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			curContractName = cname
			curContractID = cid
			contractDepth = braceDepth + strings.Count(trim, "{") - strings.Count(trim, "}")
			braceDepth = contractDepth
			continue
		}

		if m := solErrorRe.FindStringSubmatch(trim); len(m) == 3 {
			ename := m[1]
			symPath := ename
			if curContractName != "" {
				symPath = curContractName + "." + ename
			}
			eid := identity.Format(identity.Parts{Lang: identity.LangSol, ModuleID: rel, SymbolPath: symPath})
			errorByName[ename] = eid
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      eid,
				Language:      identity.LangSol,
				Kind:          "type",
				LangKind:      "SolError",
				SubKind:       "error",
				Name:          ename,
				SimpleName:    ename,
				QualifiedName: symPath,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
		}

		if m := solEventRe.FindStringSubmatch(trim); len(m) == 3 {
			evName := m[1]
			symPath := evName
			if curContractName != "" {
				symPath = curContractName + "." + evName
			}
			evID := identity.Format(identity.Parts{Lang: identity.LangSol, ModuleID: rel, SymbolPath: symPath})
			eventByName[evName] = evID
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      evID,
				Language:      identity.LangSol,
				Kind:          "type",
				LangKind:      "SolEvent",
				SubKind:       "event",
				Name:          evName,
				SimpleName:    evName,
				QualifiedName: symPath,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
		}

		if m := solFuncRe.FindStringSubmatch(trim); len(m) == 3 {
			fname := m[1]
			canonParams := canonicalizeSolParams(m[2])
			symPath := fname
			if curContractName != "" {
				symPath = curContractName + "." + fname
			}
			fid := identity.Format(identity.Parts{
				Lang:        identity.LangSol,
				ModuleID:    rel,
				SymbolPath:  symPath,
				OverloadSig: canonParams,
			})
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      fid,
				Language:      identity.LangSol,
				Kind:          "callable",
				LangKind:      "SolFunction",
				Name:          fname,
				SimpleName:    fname,
				QualifiedName: symPath + "#" + canonParams,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			if curContractID != "" {
				fu.Edges = append(fu.Edges, spi.EdgeSpec{
					SrcSymbolID: curContractID,
					DstSymbolID: fid,
					KindID:      model.EdgeContains,
					Line:        lineNo,
					Provenance:  spi.TierASTStructural,
				})
			}
			if strings.Contains(trim, "{") {
				curFuncID = fid
				funcDepth = braceDepth + strings.Count(trim, "{") - strings.Count(trim, "}")
			}
		}

		if curFuncID != "" {
			for _, rm := range solRevertRe.FindAllStringSubmatch(trim, -1) {
				if errID, ok := errorByName[rm[1]]; ok {
					fu.Edges = append(fu.Edges, spi.EdgeSpec{
						SrcSymbolID: curFuncID,
						DstSymbolID: errID,
						KindID:      model.EdgeRevertsWith,
						Line:        lineNo,
						Provenance:  spi.TierASTStructural,
					})
				}
			}
			for _, em := range solEmitRe.FindAllStringSubmatch(trim, -1) {
				if evID, ok := eventByName[em[1]]; ok {
					fu.Edges = append(fu.Edges, spi.EdgeSpec{
						SrcSymbolID: curFuncID,
						DstSymbolID: evID,
						KindID:      model.EdgeEmitsEvent,
						Line:        lineNo,
						Provenance:  spi.TierASTStructural,
					})
				}
			}
		}

		braceDepth += strings.Count(trim, "{") - strings.Count(trim, "}")
		if curFuncID != "" && braceDepth < funcDepth {
			updateSolSymEndLine(fu.Symbols, curFuncID, lineNo)
			curFuncID = ""
		}
		if curContractID != "" && braceDepth < contractDepth {
			updateSolSymEndLine(fu.Symbols, curContractID, lineNo)
			curContractID = ""
			curContractName = ""
		}
	}
	return fu
}

func canonicalizeSolParams(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "()"
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		toks := strings.Fields(strings.TrimSpace(p))
		if len(toks) == 0 {
			continue
		}
		out = append(out, toks[0])
	}
	return "(" + strings.Join(out, ",") + ")"
}

func updateSolSymEndLine(syms []model.Symbol, id string, endLine int) {
	for i := range syms {
		if syms[i].SymbolID == id {
			syms[i].EndLine = endLine
			return
		}
	}
}
