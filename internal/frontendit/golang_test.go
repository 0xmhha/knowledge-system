package frontendit_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	gofe "github.com/0xmhha/knowledge-system/pkg/frontend/golang"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	goscope "github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func TestFrontend_EnrichSemantic_AnonStructFieldQualifiedNameNoCollision(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	const relPath = "pkg/sample/sample.go"
	const sampleSrc = `package custompkg

var Foo = 1

func UseAnon() int {
	s := struct {
		Foo int
	}{Foo: Foo}
	s.Foo = 2
	return s.Foo + Foo
}
`
	writeFile("go.mod", "module example.com/anonqname\n\ngo 1.24\n")
	writeFile(relPath, sampleSrc)

	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract scope: %v", err)
	}
	fe := gofe.NewFrontend()

	coldUnit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic cold: %v", err)
	}
	incUnit, err := fe.EnrichSemantic(ctx, scope, []string{relPath})
	if err != nil {
		t.Fatalf("EnrichSemantic incremental: %v", err)
	}

	const pkgMod = "example.com/anonqname/pkg/sample"
	const anonLine = 7
	pkgFooID := "go:" + pkgMod + ":Foo"
	pkgFooQName := pkgMod + ":Foo"
	anonFooID := fmt.Sprintf("go:%s:Foo@%s:%d", pkgMod, relPath, anonLine)
	anonFooQName := fmt.Sprintf("%s:Foo@%s:%d", pkgMod, relPath, anonLine)
	useAnonID := "go:" + pkgMod + ":UseAnon"

	for name, unit := range map[string]spi.SemanticUnit{"cold": coldUnit, "incremental": incUnit} {
		symByID := make(map[string]model.Symbol, len(unit.Symbols))
		for _, sym := range unit.Symbols {
			symByID[sym.SymbolID] = sym
		}

		pkgSym, ok := symByID[pkgFooID]
		if !ok {
			t.Fatalf("%s: missing package-level symbol %s", name, pkgFooID)
		}
		if pkgSym.QualifiedName != pkgFooQName {
			t.Fatalf("%s: pkgSym.QualifiedName = %q, want %q", name, pkgSym.QualifiedName, pkgFooQName)
		}

		anonSym, ok := symByID[anonFooID]
		if !ok {
			t.Fatalf("%s: missing anonymous struct field symbol %s", name, anonFooID)
		}
		if anonSym.Kind != "field" || anonSym.LangKind != "Go Anonymous Struct Field" {
			t.Fatalf("%s: unexpected anonSym kind=%q langKind=%q", name, anonSym.Kind, anonSym.LangKind)
		}
		if anonSym.QualifiedName != anonFooQName {
			t.Fatalf("%s: anonSym.QualifiedName = %q, want %q", name, anonSym.QualifiedName, anonFooQName)
		}
		if anonSym.QualifiedName == pkgSym.QualifiedName {
			t.Fatalf("%s: QualifiedName collision %q", name, anonSym.QualifiedName)
		}
		if anonSym.SimpleName != "Foo" {
			t.Fatalf("%s: anonSym.SimpleName = %q, want Foo", name, anonSym.SimpleName)
		}
		if anonSym.FilePath != relPath || anonSym.StartLine != anonLine {
			t.Fatalf("%s: anonSym location = %s:%d, want %s:%d", name, anonSym.FilePath, anonSym.StartLine, relPath, anonLine)
		}
		if anonSym.AttrsJSON != `{"pkg":"custompkg"}` {
			t.Fatalf("%s: anonSym.AttrsJSON = %q, want {\"pkg\":\"custompkg\"}", name, anonSym.AttrsJSON)
		}

		hasEdge := func(kind model.EdgeKindID, dst string, line int, dispatch string) bool {
			for _, e := range unit.Edges {
				if e.SrcSymbolID == useAnonID && e.KindID == kind && e.DstSymbolID == dst && e.Line == line && e.DispatchKind == dispatch {
					return true
				}
			}
			return false
		}
		if !hasEdge(model.EdgeWritesField, anonFooID, 8, "lit") {
			t.Fatalf("%s: missing lit EdgeWritesField UseAnon -> %s at line 8", name, anonFooID)
		}
		if !hasEdge(model.EdgeWritesField, anonFooID, 9, "") {
			t.Fatalf("%s: missing selector EdgeWritesField UseAnon -> %s at line 9", name, anonFooID)
		}
		if !hasEdge(model.EdgeReadsField, anonFooID, 10, "") {
			t.Fatalf("%s: missing EdgeReadsField UseAnon -> %s at line 10", name, anonFooID)
		}
		if !hasEdge(model.EdgeReferences, pkgFooID, 8, "read") {
			t.Fatalf("%s: missing EdgeReferences UseAnon -> %s at line 8", name, pkgFooID)
		}
		if !hasEdge(model.EdgeReferences, pkgFooID, 10, "read") {
			t.Fatalf("%s: missing EdgeReferences UseAnon -> %s at line 10", name, pkgFooID)
		}
	}

	// Verify end-to-end composer lookup & impact resolution has zero QualifiedName collision
	// and resolves <pkg>.Foo@<file>:<line> via bySimpleLow + qualifierMatches + filterBySiteLine.
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "anonqname", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	if err := st.InsertBuildConfig(model.BuildConfig{
		ConfigBit: 0, ConfigID: "default", BuildSystem: "go", ScopeDigest: "v1",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	fileIDByPath := make(map[string]int64, len(scope.Files))
	blobs := make([]model.FileBlob, 0, len(scope.Files))
	for _, sf := range scope.Files {
		fid := identity.FileID(vg, sf.Path)
		fileIDByPath[sf.Path] = fid
		raw, err := os.ReadFile(sf.AbsPath)
		if err != nil {
			t.Fatalf("read %s: %v", sf.AbsPath, err)
		}
		blobs = append(blobs, model.FileBlob{
			FileID: fid, ViewGen: vg, FilePath: sf.Path, Language: "go", Layer: sf.Layer, Content: raw,
		})
	}
	if err := st.InsertFileBlobs(blobs); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}

	syms := make([]model.Symbol, 0, len(coldUnit.Symbols))
	for _, s := range coldUnit.Symbols {
		s.SymPK = identity.SymPK(s.SymbolID)
		s.ViewGen = vg
		s.FileID = fileIDByPath[s.FilePath]
		syms = append(syms, s)
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	edges := make([]model.Edge, 0, len(coldUnit.Edges))
	for _, e := range coldUnit.Edges {
		edges = append(edges, model.Edge{
			ViewGen: vg, SrcPK: identity.SymPK(e.SrcSymbolID), DstPK: identity.SymPK(e.DstSymbolID),
			KindID: e.KindID, Line: e.Line, Provenance: e.Provenance, DispatchKind: e.DispatchKind,
		})
	}
	if err := st.InsertEdges(edges); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	eng, err := composer.NewEngine(st, nil, composer.Options{})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	pkgImpact, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: pkgFooQName, Depth: 1})
	if err != nil {
		t.Fatalf("ComputeImpact(%s): %v", pkgFooQName, err)
	}
	if pkgImpact.Abstained || pkgImpact.Card.Header.Mode == "ambiguous" {
		t.Fatalf("pkgFooQName impact abstained/ambiguous: abstained=%v mode=%q", pkgImpact.Abstained, pkgImpact.Card.Header.Mode)
	}
	if pkgImpact.TargetSymbol.SymbolID != pkgFooID {
		t.Fatalf("pkgFooQName resolved to %q, want %q", pkgImpact.TargetSymbol.SymbolID, pkgFooID)
	}

	siteTarget := fmt.Sprintf("custompkg.Foo@%s:%d", relPath, anonLine)
	anonImpact, err := eng.ComputeImpact(ctx, composer.ImpactRequest{Target: siteTarget, Depth: 1})
	if err != nil {
		t.Fatalf("ComputeImpact(%s): %v", siteTarget, err)
	}
	if anonImpact.Abstained || anonImpact.Card.Header.Mode == "ambiguous" {
		t.Fatalf("siteTarget impact abstained/ambiguous: abstained=%v mode=%q", anonImpact.Abstained, anonImpact.Card.Header.Mode)
	}
	if anonImpact.TargetSymbol.SymbolID != anonFooID {
		t.Fatalf("siteTarget resolved to %q, want %q", anonImpact.TargetSymbol.SymbolID, anonFooID)
	}

	locRes, err := eng.Locate(ctx, composer.LocateRequest{Query: "Foo", Kind: "exact"})
	if err != nil {
		t.Fatalf("Locate(Foo): %v", err)
	}
	gotQNames := make(map[string]string, len(locRes.Matches))
	for _, m := range locRes.Matches {
		gotQNames[m.Symbol.SymbolID] = m.Symbol.QualifiedName
	}
	if gotQNames[pkgFooID] != pkgFooQName || gotQNames[anonFooID] != anonFooQName {
		t.Fatalf("Locate(Foo) matches = %+v, want distinct qnames for %s and %s", gotQNames, pkgFooID, anonFooID)
	}
}
