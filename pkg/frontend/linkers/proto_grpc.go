// Package linkers implements Cross-Language SPI Linkers (spi.CrossLangLinker)
// for Proto/gRPC (Go <-> TS/Java), Solidity ABI (Go abigen & TS ethers/viem <-> Sol),
// and CGo FFI (Go import "C" <-> C extern declarations), plus lightweight
// Proto and Solidity SPI LanguageFrontends for BuildOrchestrator integration.
package linkers

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ProtoGRPCLinker links Protobuf service RPC declarations with Go gRPC server
// implementations (EdgeServes + EdgeLinksTo) and TypeScript/Java gRPC clients
// (EdgeRequests + EdgeLinksTo).
type ProtoGRPCLinker struct{}

// NewProtoGRPCLinker returns a Proto/gRPC CrossLangLinker.
func NewProtoGRPCLinker() *ProtoGRPCLinker {
	return &ProtoGRPCLinker{}
}

// Name returns "proto_grpc".
func (*ProtoGRPCLinker) Name() string {
	return "proto_grpc"
}

type protoRPCTarget struct {
	sym     model.Symbol
	service string
	rpcName string
}

// Link matches Proto service RPC symbols against Go *Server implementations
// and TS/JS/Java gRPC client invocations across units.
func (*ProtoGRPCLinker) Link(ctx context.Context, units []spi.SemanticUnit) ([]model.Edge, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var rpcs []protoRPCTarget
	rpcByNameLower := make(map[string][]protoRPCTarget)
	symByID := make(map[string]model.Symbol)

	for _, u := range units {
		for _, s := range u.Symbols {
			symByID[s.SymbolID] = s
			if s.Language != identity.LangProto {
				continue
			}
			if s.Kind == "callable" || s.LangKind == "ProtoRPC" {
				svc, rpc := splitProtoRPCPath(s)
				if rpc == "" {
					continue
				}
				t := protoRPCTarget{sym: s, service: svc, rpcName: rpc}
				rpcs = append(rpcs, t)
				rpcByNameLower[strings.ToLower(rpc)] = append(rpcByNameLower[strings.ToLower(rpc)], t)
			}
		}
	}
	if len(rpcs) == 0 {
		return nil, nil
	}

	edgeMap := make(map[string]model.Edge)
	addEdge := func(srcID, dstID string, kind model.EdgeKindID, line int, prov model.ProvenanceTier) {
		if srcID == "" || dstID == "" || srcID == dstID {
			return
		}
		if prov == 0 {
			prov = model.TierASTStructural
		}
		srcPK := identity.SymPK(srcID)
		dstPK := identity.SymPK(dstID)
		key := fmt.Sprintf("%d|%d|%d|%d|proto_grpc", srcPK, kind, dstPK, line)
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
			DispatchKind: "proto_grpc",
		}
	}

	for _, u := range units {
		// 1. Go gRPC server implementations (*Server methods matching RPC name).
		for _, s := range u.Symbols {
			if s.Language != identity.LangGo || s.Kind != "callable" || s.Layer == model.LayerOutside {
				continue
			}
			recvType := extractGoReceiverOrContainer(s)
			if !isGoGRPCServerType(recvType) {
				continue
			}
			cands := rpcByNameLower[strings.ToLower(s.SimpleName)]
			if len(cands) == 0 {
				continue
			}
			target := pickBestProtoRPC(cands, recvType, s.FilePath)
			addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeServes, s.StartLine, s.Provenance)
			addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeLinksTo, s.StartLine, s.Provenance)
		}

		// 2. TypeScript / JavaScript / Java gRPC client methods & invocations.
		for _, s := range u.Symbols {
			if s.Kind != "callable" || s.Layer == model.LayerOutside {
				continue
			}
			if s.Language != identity.LangTS && s.Language != identity.LangJS && s.Language != identity.LangJava {
				continue
			}
			container := extractMemberContainer(s)
			if !looksLikeGRPCClientContainer(container, s.FilePath) {
				continue
			}
			cands := rpcByNameLower[strings.ToLower(s.SimpleName)]
			if len(cands) == 0 {
				continue
			}
			target := pickBestProtoRPC(cands, container, s.FilePath)
			addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeRequests, s.StartLine, s.Provenance)
			addEdge(s.SymbolID, target.sym.SymbolID, model.EdgeLinksTo, s.StartLine, s.Provenance)
		}

		// 3. Also resolve explicit client.<rpcName>(...) call expressions via UnresolvedRefs
		//    or call Edges to outside client stubs when method name differs from wrapper.
		for _, ref := range u.UnresolvedRefs {
			srcSym, ok := symByID[ref.SrcSymbolID]
			if !ok {
				continue
			}
			if srcSym.Language != identity.LangTS && srcSym.Language != identity.LangJS && srcSym.Language != identity.LangJava {
				continue
			}
			member := trailingMemberIdent(ref.WrittenTarget)
			if member == "" {
				continue
			}
			cands := rpcByNameLower[strings.ToLower(member)]
			if len(cands) == 0 {
				continue
			}
			if !looksLikeClientTargetExpr(ref.WrittenTarget) && !looksLikeGRPCClientContainer(extractMemberContainer(srcSym), srcSym.FilePath) {
				continue
			}
			target := pickBestProtoRPC(cands, ref.WrittenTarget, srcSym.FilePath)
			addEdge(srcSym.SymbolID, target.sym.SymbolID, model.EdgeRequests, ref.Line, srcSym.Provenance)
			addEdge(srcSym.SymbolID, target.sym.SymbolID, model.EdgeLinksTo, ref.Line, srcSym.Provenance)
		}
		for _, e := range u.Edges {
			if e.KindID != model.EdgeCalls && e.KindID != model.EdgeInvokes {
				continue
			}
			srcSym, okS := symByID[e.SrcSymbolID]
			dstSym, okD := symByID[e.DstSymbolID]
			if !okS || !okD {
				continue
			}
			if srcSym.Language != identity.LangTS && srcSym.Language != identity.LangJS && srcSym.Language != identity.LangJava {
				continue
			}
			if dstSym.Layer != model.LayerOutside && !looksLikeGRPCClientContainer(extractMemberContainer(dstSym), dstSym.FilePath) {
				continue
			}
			cands := rpcByNameLower[strings.ToLower(dstSym.SimpleName)]
			if len(cands) == 0 {
				continue
			}
			target := pickBestProtoRPC(cands, extractMemberContainer(dstSym), srcSym.FilePath)
			addEdge(srcSym.SymbolID, target.sym.SymbolID, model.EdgeRequests, e.Line, e.Provenance)
			addEdge(srcSym.SymbolID, target.sym.SymbolID, model.EdgeLinksTo, e.Line, e.Provenance)
		}
	}

	return sortModelEdges(edgeMap), nil
}

func splitProtoRPCPath(s model.Symbol) (service, rpc string) {
	if parts, err := identity.Parse(s.SymbolID); err == nil {
		if dot := strings.LastIndexByte(parts.SymbolPath, '.'); dot > 0 {
			return parts.SymbolPath[:dot], parts.SymbolPath[dot+1:]
		}
		return "", parts.SymbolPath
	}
	if dot := strings.LastIndexByte(s.QualifiedName, '.'); dot > 0 {
		return s.QualifiedName[:dot], s.QualifiedName[dot+1:]
	}
	return "", s.SimpleName
}

func extractGoReceiverOrContainer(s model.Symbol) string {
	if parts, err := identity.Parse(s.SymbolID); err == nil {
		sp := parts.SymbolPath
		if strings.HasPrefix(sp, "(*") {
			if end := strings.IndexByte(sp, ')'); end > 2 {
				return sp[2:end]
			}
		}
		if dot := strings.IndexByte(sp, '.'); dot > 0 {
			return sp[:dot]
		}
	}
	return ""
}

func isGoGRPCServerType(recv string) bool {
	if recv == "" {
		return false
	}
	low := strings.ToLower(recv)
	return strings.HasSuffix(low, "server") || strings.Contains(low, "grpc")
}

func extractMemberContainer(s model.Symbol) string {
	if parts, err := identity.Parse(s.SymbolID); err == nil {
		if dot := strings.LastIndexByte(parts.SymbolPath, '.'); dot > 0 {
			return parts.SymbolPath[:dot]
		}
	}
	if dot := strings.LastIndexByte(s.QualifiedName, '.'); dot > 0 {
		return s.QualifiedName[:dot]
	}
	return ""
}

func looksLikeGRPCClientContainer(container, filePath string) bool {
	lowC := strings.ToLower(container)
	lowF := strings.ToLower(filePath)
	for _, kw := range []string{"client", "stub", "grpc", "rpc", "api"} {
		if strings.Contains(lowC, kw) {
			return true
		}
	}
	return strings.Contains(lowF, "grpc") || strings.Contains(lowF, "client")
}

func looksLikeClientTargetExpr(expr string) bool {
	low := strings.ToLower(expr)
	return strings.Contains(low, "client.") ||
		strings.Contains(low, "stub.") ||
		strings.Contains(low, "grpc") ||
		strings.Contains(low, "rpc.") ||
		strings.Contains(low, "service.")
}

func trailingMemberIdent(expr string) string {
	expr = strings.TrimSpace(expr)
	if paren := strings.IndexByte(expr, '('); paren >= 0 {
		expr = strings.TrimSpace(expr[:paren])
	}
	if idx := strings.LastIndexByte(expr, '.'); idx >= 0 {
		return strings.TrimSpace(expr[idx+1:])
	}
	return expr
}

func pickBestProtoRPC(cands []protoRPCTarget, hint, callerPath string) protoRPCTarget {
	if len(cands) == 1 {
		return cands[0]
	}
	best := cands[0]
	bestScore := -1
	lowHint := strings.ToLower(hint)
	for _, c := range cands {
		score := 0
		svcStem := strings.TrimSuffix(strings.ToLower(c.service), "service")
		if svcStem != "" && strings.Contains(lowHint, svcStem) {
			score += 5
		}
		if strings.Contains(strings.ToLower(c.sym.FilePath), strings.ToLower(filepath.Base(filepath.Dir(callerPath)))) {
			score++
		}
		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	return best
}

// --- Lightweight Protobuf LanguageFrontend ---

// ProtoFrontend implements spi.LanguageFrontend for .proto schema files.
type ProtoFrontend struct{}

// NewProtoFrontend returns a Protobuf LanguageFrontend.
func NewProtoFrontend() *ProtoFrontend {
	return &ProtoFrontend{}
}

// Language returns "proto".
func (*ProtoFrontend) Language() string {
	return identity.LangProto
}

// Extensions returns [".proto"].
func (*ProtoFrontend) Extensions() []string {
	return []string{".proto"}
}

// ExtractFast parses a single .proto file into a FastUnit.
func (*ProtoFrontend) ExtractFast(ctx context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	if ctx != nil && ctx.Err() != nil {
		return spi.FastUnit{}, ctx.Err()
	}
	if file.Path == "" {
		return spi.FastUnit{}, fmt.Errorf("frontends/linkers: empty proto file path")
	}
	return ParseProto(file, content), nil
}

// EnrichSemantic parses all .proto files in scope into a SemanticUnit.
func (*ProtoFrontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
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
		Language:     identity.LangProto,
		ConfigID:     scope.ConfigID,
		Dependencies: make(map[string][]string),
	}

	type parsedProto struct {
		rel string
		res protoParseResult
	}
	parsed := make([]parsedProto, 0, len(scope.Files))
	globalMsgByName := make(map[string]string)
	msgFileByID := make(map[string]string)
	pkgSet := make(map[string]bool)

	for _, sf := range scope.Files {
		rel := filepath.ToSlash(sf.Path)
		raw, err := readLinkerScopedContent(scope.Root, sf)
		if err != nil {
			return spi.SemanticUnit{}, fmt.Errorf("frontends/linkers: read %s: %w", sf.Path, err)
		}
		pr := parseProtoDetailed(sf, raw)
		if pr.unit.Package != "" {
			pkgSet[pr.unit.Package] = true
		}
		for name, id := range pr.msgSymByName {
			if _, exists := globalMsgByName[name]; !exists {
				globalMsgByName[name] = id
			}
			if pr.unit.Package != "" {
				globalMsgByName[pr.unit.Package+"."+name] = id
			}
			msgFileByID[id] = rel
		}
		parsed = append(parsed, parsedProto{rel: rel, res: pr})
	}

	edgeSeen := make(map[string]bool)
	addUnitEdge := func(e spi.EdgeSpec) {
		key := fmt.Sprintf("%s|%d|%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID, e.Line, e.DispatchKind)
		if edgeSeen[key] {
			return
		}
		edgeSeen[key] = true
		unit.Edges = append(unit.Edges, e)
	}

	for _, pp := range parsed {
		isDirty := len(changedSet) == 0 || changedSet[pp.rel]
		if isDirty {
			unit.Symbols = append(unit.Symbols, pp.res.unit.Symbols...)
			for _, e := range pp.res.unit.Edges {
				addUnitEdge(e)
			}
		}
		for _, pending := range pp.res.pendingRPCs {
			for _, typName := range []string{pending.reqType, pending.respType} {
				targetID := resolveProtoMessageID(typName, pp.res.unit.Package, pp.res.msgSymByName)
				if targetID == "" {
					targetID = resolveProtoMessageID(typName, pp.res.unit.Package, globalMsgByName)
				}
				if targetID == "" {
					continue
				}
				dstFile := msgFileByID[targetID]
				if len(changedSet) > 0 && !isDirty && !changedSet[dstFile] {
					continue
				}
				addUnitEdge(spi.EdgeSpec{
					SrcSymbolID:  pending.rpcID,
					DstSymbolID:  targetID,
					KindID:       model.EdgeUsesType,
					Line:         pending.line,
					Provenance:   spi.TierASTStructural,
					DispatchKind: "proto_rpc_param",
				})
			}
		}
	}
	for p := range pkgSet {
		unit.Packages = append(unit.Packages, p)
	}
	sort.Strings(unit.Packages)
	if dm, err := (&ProtoFrontend{}).Dependencies(ctx, scope); err == nil {
		unit.Dependencies = dm
	}
	return unit, nil
}

// Dependencies returns .proto -> imported .proto dependencies in scope.
func (*ProtoFrontend) Dependencies(ctx context.Context, scope spi.BuildScope) (map[string][]string, error) {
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
		fu := ParseProto(sf, raw)
		var out []string
		for _, imp := range fu.Imports {
			norm := filepath.ToSlash(filepath.Clean(imp))
			if inScope[norm] && norm != rel {
				out = append(out, norm)
			}
		}
		sort.Strings(out)
		deps[rel] = out
	}
	return deps, nil
}

var (
	protoPkgRe     = regexp.MustCompile(`^\s*package\s+([A-Za-z0-9_.]+)\s*;`)
	protoImportRe  = regexp.MustCompile(`^\s*import\s+(?:public\s+|weak\s+)?"([^"]+)"\s*;`)
	protoServiceRe = regexp.MustCompile(`^\s*service\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	protoRPCRe     = regexp.MustCompile(`^\s*rpc\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*(?:stream\s+)?([A-Za-z0-9_.]+)\s*\)\s*returns\s*\(\s*(?:stream\s+)?([A-Za-z0-9_.]+)\s*\)`)
	protoMessageRe = regexp.MustCompile(`^\s*message\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	protoEnumRe    = regexp.MustCompile(`^\s*enum\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{`)
	protoFieldRe   = regexp.MustCompile(`^\s*(?:repeated\s+|optional\s+|required\s+)?([A-Za-z0-9_.<>]+)\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*\d+`)
)

type pendingProtoRPC struct {
	rpcID    string
	reqType  string
	respType string
	line     int
}

type protoParseResult struct {
	unit         spi.FastUnit
	msgSymByName map[string]string
	pendingRPCs  []pendingProtoRPC
}

func resolveProtoMessageID(typName, pkgName string, msgSymByName map[string]string) string {
	t := strings.TrimSpace(strings.TrimPrefix(typName, "."))
	if t == "" {
		return ""
	}
	if id, ok := msgSymByName[t]; ok {
		return id
	}
	if pkgName != "" {
		if short, ok := strings.CutPrefix(t, pkgName+"."); ok {
			if id, ok := msgSymByName[short]; ok {
				return id
			}
		}
	}
	if dot := strings.LastIndexByte(t, '.'); dot >= 0 {
		if id, ok := msgSymByName[t[dot+1:]]; ok {
			return id
		}
	}
	return ""
}

// ParseProto parses Protobuf services, RPCs, messages, enums, and fields into a FastUnit.
func ParseProto(sf spi.ScopedFile, content []byte) spi.FastUnit {
	return parseProtoDetailed(sf, content).unit
}

func parseProtoDetailed(sf spi.ScopedFile, content []byte) protoParseResult {
	rel := filepath.ToSlash(sf.Path)
	layer := sf.Layer
	if layer == "" {
		layer = model.LayerProduction
	}

	fu := spi.FastUnit{File: sf}
	lines := strings.Split(string(content), "\n")
	type scopeItem struct {
		kind string // "service" | "message" | "enum" | "other"
		name string
		id   string
	}
	var stack []scopeItem
	msgSymByName := make(map[string]string)
	var pendingRPCs []pendingProtoRPC

	inBlockComment := false
	for idx, rawLine := range lines {
		lineNo := idx + 1
		line := stripProtoLineComment(rawLine, &inBlockComment)
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}

		if m := protoPkgRe.FindStringSubmatch(trim); len(m) == 2 {
			fu.Package = m[1]
		} else if m := protoImportRe.FindStringSubmatch(trim); len(m) == 2 {
			fu.Imports = append(fu.Imports, m[1])
		} else if m := protoServiceRe.FindStringSubmatch(trim); len(m) == 2 {
			svcName := m[1]
			id := identity.Format(identity.Parts{Lang: identity.LangProto, ModuleID: rel, SymbolPath: svcName})
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      id,
				Language:      identity.LangProto,
				Kind:          "service",
				LangKind:      "ProtoService",
				Name:          svcName,
				SimpleName:    svcName,
				QualifiedName: svcName,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			stack = append(stack, scopeItem{kind: "service", name: svcName, id: id})
			if strings.Contains(trim, "}") {
				stack = stack[:len(stack)-1]
			}
			continue
		} else if m := protoMessageRe.FindStringSubmatch(trim); len(m) == 2 {
			msgName := m[1]
			fullName := msgName
			var parentMsgID string
			if len(stack) > 0 && stack[len(stack)-1].kind == "message" {
				fullName = stack[len(stack)-1].name + "." + msgName
				parentMsgID = stack[len(stack)-1].id
			}
			id := identity.Format(identity.Parts{Lang: identity.LangProto, ModuleID: rel, SymbolPath: fullName})
			msgSymByName[msgName] = id
			msgSymByName[fullName] = id
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      id,
				Language:      identity.LangProto,
				Kind:          "type",
				LangKind:      "ProtoMessage",
				Name:          msgName,
				SimpleName:    msgName,
				QualifiedName: fullName,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Signature:     trim,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			if parentMsgID != "" {
				fu.Edges = append(fu.Edges, spi.EdgeSpec{
					SrcSymbolID:  parentMsgID,
					DstSymbolID:  id,
					KindID:       model.EdgeContains,
					Line:         lineNo,
					Provenance:   spi.TierASTStructural,
					DispatchKind: "proto_message",
				})
			}
			stack = append(stack, scopeItem{kind: "message", name: fullName, id: id})
			if strings.Contains(trim, "}") {
				stack = stack[:len(stack)-1]
			}
			continue
		} else if m := protoEnumRe.FindStringSubmatch(trim); len(m) == 2 {
			enumName := m[1]
			id := identity.Format(identity.Parts{Lang: identity.LangProto, ModuleID: rel, SymbolPath: enumName})
			fu.Symbols = append(fu.Symbols, model.Symbol{
				SymbolID:      id,
				Language:      identity.LangProto,
				Kind:          "type",
				LangKind:      "ProtoEnum",
				Name:          enumName,
				SimpleName:    enumName,
				QualifiedName: enumName,
				FilePath:      rel,
				StartLine:     lineNo,
				EndLine:       lineNo,
				Layer:         layer,
				Provenance:    spi.TierASTStructural,
				IsReachable:   true,
			})
			stack = append(stack, scopeItem{kind: "enum", name: enumName, id: id})
			if strings.Contains(trim, "}") {
				stack = stack[:len(stack)-1]
			}
			continue
		} else if len(stack) > 0 && stack[len(stack)-1].kind == "service" {
			if m := protoRPCRe.FindStringSubmatch(trim); len(m) == 4 {
				svc := stack[len(stack)-1]
				rpcName, reqType, respType := m[1], m[2], m[3]
				symPath := svc.name + "." + rpcName
				id := identity.Format(identity.Parts{Lang: identity.LangProto, ModuleID: rel, SymbolPath: symPath})
				fu.Symbols = append(fu.Symbols, model.Symbol{
					SymbolID:      id,
					Language:      identity.LangProto,
					Kind:          "callable",
					LangKind:      "ProtoRPC",
					Name:          rpcName,
					SimpleName:    rpcName,
					QualifiedName: symPath,
					FilePath:      rel,
					StartLine:     lineNo,
					EndLine:       lineNo,
					Layer:         layer,
					Signature:     trim,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
				fu.Edges = append(fu.Edges, spi.EdgeSpec{
					SrcSymbolID: svc.id,
					DstSymbolID: id,
					KindID:      model.EdgeContains,
					Line:        lineNo,
					Provenance:  spi.TierASTStructural,
				})
				pendingRPCs = append(pendingRPCs, pendingProtoRPC{
					rpcID:    id,
					reqType:  reqType,
					respType: respType,
					line:     lineNo,
				})
			}
		} else if len(stack) > 0 && stack[len(stack)-1].kind == "message" {
			if m := protoFieldRe.FindStringSubmatch(trim); len(m) == 3 {
				msg := stack[len(stack)-1]
				fieldName := m[2]
				symPath := msg.name + "." + fieldName
				id := identity.Format(identity.Parts{Lang: identity.LangProto, ModuleID: rel, SymbolPath: symPath})
				fu.Symbols = append(fu.Symbols, model.Symbol{
					SymbolID:      id,
					Language:      identity.LangProto,
					Kind:          "field",
					LangKind:      "ProtoField",
					Name:          fieldName,
					SimpleName:    fieldName,
					QualifiedName: symPath,
					FilePath:      rel,
					StartLine:     lineNo,
					EndLine:       lineNo,
					Layer:         layer,
					Signature:     trim,
					Provenance:    spi.TierASTStructural,
					IsReachable:   true,
				})
				fu.Edges = append(fu.Edges, spi.EdgeSpec{
					SrcSymbolID:  msg.id,
					DstSymbolID:  id,
					KindID:       model.EdgeContains,
					Line:         lineNo,
					Provenance:   spi.TierASTStructural,
					DispatchKind: "proto_field",
				})
			}
		}

		// Update stack on braces.
		opens := strings.Count(trim, "{")
		closes := strings.Count(trim, "}")
		for k := 0; k < opens; k++ {
			stack = append(stack, scopeItem{kind: "other"})
		}
		for k := 0; k < closes && len(stack) > 0; k++ {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top.id != "" {
				for i := range fu.Symbols {
					if fu.Symbols[i].SymbolID == top.id {
						fu.Symbols[i].EndLine = lineNo
						break
					}
				}
			}
		}
	}

	// Resolve RPC request/response message edges after all messages in file are collected.
	for _, pending := range pendingRPCs {
		for _, typName := range []string{pending.reqType, pending.respType} {
			if targetID := resolveProtoMessageID(typName, fu.Package, msgSymByName); targetID != "" {
				fu.Edges = append(fu.Edges, spi.EdgeSpec{
					SrcSymbolID:  pending.rpcID,
					DstSymbolID:  targetID,
					KindID:       model.EdgeUsesType,
					Line:         pending.line,
					Provenance:   spi.TierASTStructural,
					DispatchKind: "proto_rpc_param",
				})
			}
		}
	}

	return protoParseResult{
		unit:         fu,
		msgSymByName: msgSymByName,
		pendingRPCs:  pendingRPCs,
	}
}

func stripProtoLineComment(line string, inBlock *bool) string {
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		if *inBlock {
			if line[i] == '*' && i+1 < len(line) && line[i+1] == '/' {
				*inBlock = false
				i++
			}
			continue
		}
		if line[i] == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				*inBlock = true
				i++
				continue
			}
		}
		b.WriteByte(line[i])
	}
	return b.String()
}

func readLinkerScopedContent(root string, sf spi.ScopedFile) ([]byte, error) {
	target := sf.AbsPath
	if target == "" {
		target = filepath.FromSlash(sf.Path)
	}
	if strings.TrimSpace(root) != "" {
		return safefs.ReadRegularFileUnderRoot(root, target, safefs.DefaultMaxSourceFileBytes)
	}
	return safefs.ReadRegularFileBounded(target, safefs.DefaultMaxSourceFileBytes)
}

func sortModelEdges(edgeMap map[string]model.Edge) []model.Edge {
	out := make([]model.Edge, 0, len(edgeMap))
	for _, e := range edgeMap {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrcPK != out[j].SrcPK {
			return out[i].SrcPK < out[j].SrcPK
		}
		if out[i].KindID != out[j].KindID {
			return out[i].KindID < out[j].KindID
		}
		if out[i].DstPK != out[j].DstPK {
			return out[i].DstPK < out[j].DstPK
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].DispatchKind < out[j].DispatchKind
	})
	return out
}
