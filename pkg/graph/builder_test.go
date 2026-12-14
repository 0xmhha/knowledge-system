package graph_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/trigram"
)

// ---------------------------------------------------------------------------
// Inline Mock GraphStore (strictly implements spi.GraphStore in-memory)
// ---------------------------------------------------------------------------

type mockGraphStore struct {
	mu           sync.RWMutex
	nextGen      int64
	activeGen    int64
	activeGenErr error
	closed       bool
	gens         map[int64]model.ViewGeneration
	configs      map[int]model.BuildConfig
	blobs        map[int64][]model.FileBlob
	deps         map[int64][]model.FileDep
	trigrams     map[int64]map[int]map[[3]byte][]uint32
	trigramCount map[int64]int
	symbols      map[int64][]model.Symbol
	edges        map[int64][]model.Edge
	stmtFacts    map[int64][]model.StmtFact
	unres        map[int64][]model.UnresolvedRef
	reach        map[int64]map[int64]model.ReachEntry
	findings     map[int64][]model.SafetyFinding
	manifest     map[string]string
}

func newMockGraphStore() *mockGraphStore {
	return &mockGraphStore{
		gens:         make(map[int64]model.ViewGeneration),
		configs:      make(map[int]model.BuildConfig),
		blobs:        make(map[int64][]model.FileBlob),
		deps:         make(map[int64][]model.FileDep),
		trigrams:     make(map[int64]map[int]map[[3]byte][]uint32),
		trigramCount: make(map[int64]int),
		symbols:      make(map[int64][]model.Symbol),
		edges:        make(map[int64][]model.Edge),
		stmtFacts:    make(map[int64][]model.StmtFact),
		unres:        make(map[int64][]model.UnresolvedRef),
		reach:        make(map[int64]map[int64]model.ReachEntry),
		findings:     make(map[int64][]model.SafetyFinding),
		manifest:     make(map[string]string),
	}
}

func (m *mockGraphStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *mockGraphStore) BeginViewGen(parentGen int64, commitSHA string, incremental bool) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextGen++
	vg := m.nextGen
	var p *int64
	if parentGen > 0 {
		cp := parentGen
		p = &cp
	}
	m.gens[vg] = model.ViewGeneration{
		ViewGen:       vg,
		ParentGen:     p,
		CommitSHA:     commitSHA,
		State:         "building",
		IsIncremental: incremental,
	}
	return vg, nil
}

func (m *mockGraphStore) PublishViewGen(viewGen int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.gens[viewGen]
	g.State = "active"
	m.gens[viewGen] = g
	m.activeGen = viewGen
	return nil
}

func (m *mockGraphStore) ActiveViewGen() (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.activeGenErr != nil {
		return 0, m.activeGenErr
	}
	return m.activeGen, nil
}

func (m *mockGraphStore) GetViewGen(viewGen int64) (model.ViewGeneration, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.gens[viewGen], nil
}

func (m *mockGraphStore) InsertBuildConfig(cfg model.BuildConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.configs[cfg.ConfigBit] = cfg
	return nil
}

func (m *mockGraphStore) InsertFileBlobs(blobs []model.FileBlob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range blobs {
		m.blobs[b.ViewGen] = append(m.blobs[b.ViewGen], b)
	}
	return nil
}

func (m *mockGraphStore) InsertFileDeps(deps []model.FileDep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range deps {
		m.deps[d.ViewGen] = append(m.deps[d.ViewGen], d)
	}
	return nil
}

func (m *mockGraphStore) InsertFileTrigrams(rows []spi.FileTrigram) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range rows {
		if m.trigrams[r.ViewGen] == nil {
			m.trigrams[r.ViewGen] = make(map[int]map[[3]byte][]uint32)
		}
		if m.trigrams[r.ViewGen][r.Layer] == nil {
			m.trigrams[r.ViewGen][r.Layer] = make(map[[3]byte][]uint32)
		}
		ids, err := trigram.DecodePostings(r.PostingRoaring)
		if err != nil {
			return err
		}
		m.trigrams[r.ViewGen][r.Layer][r.Trigram] = ids
		m.trigramCount[r.ViewGen]++
	}
	return nil
}

func (m *mockGraphStore) InsertSymbols(syms []model.Symbol) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range syms {
		m.symbols[s.ViewGen] = append(m.symbols[s.ViewGen], s)
	}
	return nil
}

func (m *mockGraphStore) InsertEdges(edges []model.Edge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range edges {
		m.edges[e.ViewGen] = append(m.edges[e.ViewGen], e)
	}
	return nil
}

func (m *mockGraphStore) InsertStmtFacts(facts []model.StmtFact) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range facts {
		m.stmtFacts[f.OwnerPK] = append(m.stmtFacts[f.OwnerPK], f)
	}
	return nil
}

func (m *mockGraphStore) InsertUnresolvedRefs(refs []model.UnresolvedRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range refs {
		m.unres[r.ViewGen] = append(m.unres[r.ViewGen], r)
	}
	return nil
}

func (m *mockGraphStore) InsertReachEntries(entries []model.ReachEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		if m.reach[e.ViewGen] == nil {
			m.reach[e.ViewGen] = make(map[int64]model.ReachEntry)
		}
		m.reach[e.ViewGen][e.TargetPK] = e
	}
	return nil
}

func (m *mockGraphStore) InsertSafetyFindings(findings []model.SafetyFinding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range findings {
		m.findings[f.ViewGen] = append(m.findings[f.ViewGen], f)
	}
	return nil
}

func (m *mockGraphStore) RebuildSymbolFTS(int64) error { return nil }

func (m *mockGraphStore) SetManifest(kv map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range kv {
		m.manifest[k] = v
	}
	return nil
}

func (m *mockGraphStore) SetManifestKey(k, v string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.manifest[k] = v
	return nil
}

func (m *mockGraphStore) GetManifest() (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := make(map[string]string, len(m.manifest))
	for k, v := range m.manifest {
		cp[k] = v
	}
	return cp, nil
}

func (m *mockGraphStore) GetManifestKey(k string) (string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.manifest[k]
	return v, ok, nil
}

func (m *mockGraphStore) GetSymbolByID(viewGen int64, symbolID string) (model.Symbol, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.symbols[viewGen] {
		if s.SymbolID == symbolID {
			return s, true, nil
		}
	}
	return model.Symbol{}, false, nil
}

func (m *mockGraphStore) GetSymbolByPK(symPK int64) (model.Symbol, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, syms := range m.symbols {
		for _, s := range syms {
			if s.SymPK == symPK {
				return s, true, nil
			}
		}
	}
	return model.Symbol{}, false, nil
}

func (m *mockGraphStore) FindSymbolsBySimpleName(viewGen int64, simpleName string, layer model.Layer, ignoreCase bool, limit int) ([]model.Symbol, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.Symbol
	for _, s := range m.symbols[viewGen] {
		if layer != "" && s.Layer != layer {
			continue
		}
		match := s.SimpleName == simpleName
		if ignoreCase {
			match = strings.EqualFold(s.SimpleName, simpleName)
		}
		if match {
			out = append(out, s)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *mockGraphStore) FindSymbolsByQName(viewGen int64, qname string, limit int) ([]model.Symbol, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.Symbol
	for _, s := range m.symbols[viewGen] {
		if s.QualifiedName == qname {
			out = append(out, s)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *mockGraphStore) SearchSymbolFTS(viewGen int64, query string, layer model.Layer, limit int) ([]spi.SymbolSearchHit, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []spi.SymbolSearchHit
	ql := strings.ToLower(query)
	for _, s := range m.symbols[viewGen] {
		if layer != "" && s.Layer != layer {
			continue
		}
		if strings.Contains(strings.ToLower(s.QualifiedName+" "+s.Name), ql) {
			out = append(out, spi.SymbolSearchHit{Symbol: s, Score: 1.0, RawScore: 1.0})
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetEdgesBySrc(viewGen int64, srcPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.Edge
	for _, e := range m.edges[viewGen] {
		if e.SrcPK != srcPK {
			continue
		}
		if !includeCrossLayer && e.IsCrossLayer {
			continue
		}
		if len(kinds) > 0 && !slices.Contains(kinds, e.KindID) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *mockGraphStore) GetEdgesByDst(viewGen int64, dstPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.Edge
	for _, e := range m.edges[viewGen] {
		if e.DstPK != dstPK {
			continue
		}
		if !includeCrossLayer && e.IsCrossLayer {
			continue
		}
		if len(kinds) > 0 && !slices.Contains(kinds, e.KindID) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *mockGraphStore) GetCallers(viewGen int64, dstPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	edges, err := m.GetEdgesByDst(viewGen, dstPK, nil, includeCrossLayer)
	if err != nil {
		return nil, err
	}
	var out []spi.SymbolEdge
	for _, e := range edges {
		if s, ok, _ := m.GetSymbolByPK(e.SrcPK); ok {
			out = append(out, spi.SymbolEdge{Symbol: s, Edge: e})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetCallees(viewGen int64, srcPK int64, includeCrossLayer bool, limit int) ([]spi.SymbolEdge, error) {
	edges, err := m.GetEdgesBySrc(viewGen, srcPK, nil, includeCrossLayer)
	if err != nil {
		return nil, err
	}
	var out []spi.SymbolEdge
	for _, e := range edges {
		if s, ok, _ := m.GetSymbolByPK(e.DstPK); ok {
			out = append(out, spi.SymbolEdge{Symbol: s, Edge: e})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetStmtFacts(ownerPK int64) ([]model.StmtFact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]model.StmtFact(nil), m.stmtFacts[ownerPK]...), nil
}

func (m *mockGraphStore) GetUnresolvedRefs(viewGen int64, srcPK int64) ([]model.UnresolvedRef, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.UnresolvedRef
	for _, r := range m.unres[viewGen] {
		if r.SrcPK == srcPK {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetReach(viewGen int64, targetPK int64) (model.ReachEntry, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.reach[viewGen][targetPK]
	return e, ok, nil
}

func (m *mockGraphStore) GetFileBlob(viewGen int64, fileID int64) (model.FileBlob, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, fb := range m.blobs[viewGen] {
		if fb.FileID == fileID {
			return fb, true, nil
		}
	}
	return model.FileBlob{}, false, nil
}

func (m *mockGraphStore) GetFileBlobByPath(viewGen int64, filePath string) (model.FileBlob, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, fb := range m.blobs[viewGen] {
		if fb.FilePath == filePath {
			return fb, true, nil
		}
	}
	return model.FileBlob{}, false, nil
}

func (m *mockGraphStore) GetFileLines(viewGen int64, fileID int64, startLine, endLine int) (string, error) {
	fb, ok, err := m.GetFileBlob(viewGen, fileID)
	if err != nil || !ok {
		return "", err
	}
	lines := strings.Split(string(fb.Content), "\n")
	if startLine < 1 {
		startLine = 1
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > endLine {
		return "", nil
	}
	return strings.Join(lines[startLine-1:endLine], "\n"), nil
}

func (m *mockGraphStore) GetTrigramPostings(viewGen int64, layer int, tri [3]byte) ([]uint32, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.trigrams[viewGen] == nil || m.trigrams[viewGen][layer] == nil {
		return nil, nil
	}
	return append([]uint32(nil), m.trigrams[viewGen][layer][tri]...), nil
}

func (m *mockGraphStore) GetFileDeps(viewGen int64, srcFileID int64) ([]model.FileDep, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.FileDep
	for _, d := range m.deps[viewGen] {
		if d.SrcFileID == srcFileID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetReverseFileDeps(viewGen int64, depFileID int64) ([]model.FileDep, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.FileDep
	for _, d := range m.deps[viewGen] {
		if d.DepFileID == depFileID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *mockGraphStore) GetSymbolChanges(string, int64, int) ([]spi.SymbolChangeWithCR, error) {
	return nil, nil
}

func (m *mockGraphStore) GetSafetyFindings(viewGen int64, symPK int64) ([]model.SafetyFinding, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.SafetyFinding
	for _, f := range m.findings[viewGen] {
		if f.SymPK == symPK {
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *mockGraphStore) ListChangeRequestIDs() (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

func (m *mockGraphStore) Stats(viewGen int64) (spi.StoreStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return spi.StoreStats{
		ViewGen:      viewGen,
		FileBlobs:    len(m.blobs[viewGen]),
		FileDeps:     len(m.deps[viewGen]),
		FileTrigrams: m.trigramCount[viewGen],
		Symbols:      len(m.symbols[viewGen]),
		Edges:        len(m.edges[viewGen]),
		ReachEntries: len(m.reach[viewGen]),
	}, nil
}

func (m *mockGraphStore) ListSymbols(viewGen int64) ([]model.Symbol, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]model.Symbol(nil), m.symbols[viewGen]...), nil
}

func (m *mockGraphStore) ListEdges(viewGen int64) ([]model.Edge, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]model.Edge(nil), m.edges[viewGen]...), nil
}

func (m *mockGraphStore) ListFileBlobs(viewGen int64) ([]model.FileBlob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]model.FileBlob(nil), m.blobs[viewGen]...), nil
}

// ---------------------------------------------------------------------------
// Mock LanguageFrontend, ScopeExtractor, CrossLangLinker, ScopePolicy
// ---------------------------------------------------------------------------

type mockFrontend struct {
	lang         string
	exts         []string
	deps         map[string][]string
	extractCalls []string
	closed       bool
}

func (f *mockFrontend) Language() string     { return f.lang }
func (f *mockFrontend) Extensions() []string { return f.exts }
func (f *mockFrontend) Close() error {
	f.closed = true
	return nil
}

func (f *mockFrontend) ExtractFast(_ context.Context, file spi.ScopedFile, content []byte) (spi.FastUnit, error) {
	f.extractCalls = append(f.extractCalls, file.Path)
	var syms []model.Symbol
	lines := strings.Split(string(content), "\n")
	for idx, line := range lines {
		trim := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trim, "func "):
			name := strings.Fields(strings.TrimPrefix(trim, "func "))[0]
			name = strings.Split(name, "(")[0]
			syms = append(syms, model.Symbol{
				SymbolID:      "go:app:" + name,
				Language:      "go",
				Kind:          "callable",
				Name:          name,
				SimpleName:    name,
				QualifiedName: "app." + name,
				FilePath:      file.Path,
				StartLine:     idx + 1,
				EndLine:       idx + 1,
				Layer:         file.Layer,
				Signature:     trim,
				Provenance:    model.TierASTStructural,
			})
		case strings.HasPrefix(trim, "rpc "):
			name := strings.Fields(strings.TrimPrefix(trim, "rpc "))[0]
			name = strings.Split(name, "(")[0]
			syms = append(syms, model.Symbol{
				SymbolID:      "proto:api:" + name,
				Language:      "proto",
				Kind:          "callable",
				Name:          name,
				SimpleName:    name,
				QualifiedName: "api." + name,
				FilePath:      file.Path,
				StartLine:     idx + 1,
				EndLine:       idx + 1,
				Layer:         file.Layer,
				Signature:     trim,
				Provenance:    model.TierASTStructural,
			})
		}
	}
	return spi.FastUnit{File: file, Symbols: syms}, nil
}

func (f *mockFrontend) EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error) {
	unit := spi.SemanticUnit{Language: f.lang}
	changedSet := make(map[string]bool)
	for _, p := range changedFiles {
		changedSet[p] = true
	}
	for _, sf := range scope.Files {
		if len(changedSet) > 0 && !changedSet[sf.Path] {
			continue
		}
		abs := sf.AbsPath
		if abs == "" {
			abs = filepath.Join(scope.Root, filepath.FromSlash(sf.Path))
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return unit, err
		}
		fu, err := f.ExtractFast(ctx, sf, raw)
		if err != nil {
			return unit, err
		}
		for i := range fu.Symbols {
			fu.Symbols[i].Provenance = model.TierCompilerVerified
		}
		unit.Symbols = append(unit.Symbols, fu.Symbols...)

		// Add Go call edges based on comment marker `// calls: <SymbolID>`
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			if strings.Contains(line, "// calls:") && len(fu.Symbols) > 0 {
				target := strings.TrimSpace(strings.SplitN(line, "// calls:", 2)[1])
				// Attach to preceding symbol in file.
				owner := fu.Symbols[len(fu.Symbols)-1]
				for _, s := range fu.Symbols {
					if s.StartLine <= idx+1 {
						owner = s
					}
				}
				unit.Edges = append(unit.Edges, spi.EdgeSpec{
					SrcSymbolID: owner.SymbolID,
					DstSymbolID: target,
					KindID:      model.EdgeCalls,
					Line:        idx + 1,
					Count:       1,
					Provenance:  model.TierCompilerVerified,
				})
			}
		}
	}
	return unit, nil
}

func (f *mockFrontend) Dependencies(_ context.Context, _ spi.BuildScope) (map[string][]string, error) {
	out := make(map[string][]string, len(f.deps))
	for k, v := range f.deps {
		out[k] = append([]string(nil), v...)
	}
	return out, nil
}

type mockScopeExtractor struct {
	buildSystem string
	markerFile  string
	detected    bool
}

func (e *mockScopeExtractor) BuildSystem() string { return e.buildSystem }
func (e *mockScopeExtractor) Detect(root string) bool {
	_, err := os.Stat(filepath.Join(root, e.markerFile))
	if err == nil {
		e.detected = true
		return true
	}
	return false
}

func (e *mockScopeExtractor) Extract(_ context.Context, root string, _ spi.ScopeOptions) (spi.BuildScope, error) {
	var files []spi.ScopedFile
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		raw, _ := os.ReadFile(p)
		sum := sha256.Sum256(raw)
		lang := ""
		switch filepath.Ext(rel) {
		case ".go":
			lang = "go"
		case ".proto":
			lang = "proto"
		default:
			return nil
		}
		layer := model.LayerProduction
		if strings.HasSuffix(rel, "_test.go") {
			layer = model.LayerTest
		}
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  p,
			Language: lang,
			Layer:    layer,
			SHA256:   hex.EncodeToString(sum[:]),
		})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return spi.BuildScope{
		Root:        root,
		BuildSystem: e.buildSystem,
		ConfigID:    "default",
		Files:       files,
	}, err
}

type mockCrossLangLinker struct{}

func (l *mockCrossLangLinker) Name() string { return "mock-proto-go" }
func (l *mockCrossLangLinker) Link(_ context.Context, units []spi.SemanticUnit) ([]model.Edge, error) {
	var rpcs []model.Symbol
	var goSyms []model.Symbol
	for _, u := range units {
		for _, s := range u.Symbols {
			switch s.Language {
			case "proto":
				rpcs = append(rpcs, s)
			case "go":
				goSyms = append(goSyms, s)
			}
		}
	}
	var out []model.Edge
	for _, rpc := range rpcs {
		for _, gs := range goSyms {
			if gs.SimpleName == rpc.SimpleName {
				out = append(out, model.Edge{
					SrcPK:        identity.SymPK(gs.SymbolID),
					DstPK:        identity.SymPK(rpc.SymbolID),
					KindID:       model.EdgeServes,
					Line:         gs.StartLine,
					Count:        1,
					Provenance:   model.TierStaticFlow,
					DispatchKind: "proto_grpc",
				})
			}
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestBuilder_ValidationAndLifecycle(t *testing.T) {
	if _, err := graph.NewBuilder(); err == nil {
		t.Fatal("expected NewBuilder without WithStore to fail")
	}

	store := newMockGraphStore()
	fe := &mockFrontend{lang: "go", exts: []string{".go"}}
	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithFrontend(fe),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Builder.Close: %v", err)
	}
	if !fe.closed {
		t.Fatal("expected Builder.Close to close registered frontend")
	}
	if store.closed {
		t.Fatal("Builder.Close must NOT close user-owned GraphStore")
	}
}

func TestBuilder_ColdBuildPoliciesCrossLangAndQueries(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.mod"), "module example.com/app\n")
	mustWriteFile(t, filepath.Join(root, "api", "service.proto"), "rpc Submit()\n")
	mustWriteFile(t, filepath.Join(root, "handler.go"), "func Submit() {\n\t// calls: go:app:Persist\n}\n")
	mustWriteFile(t, filepath.Join(root, "repo.go"), "func Persist() {}\n")
	mustWriteFile(t, filepath.Join(root, "ignored", "skip.go"), "func ShouldBeExcluded() {}\n")
	mustWriteFile(t, filepath.Join(root, "outside_only.go"), "func OutsideHelper() {}\n")

	store := newMockGraphStore()
	goFE := &mockFrontend{
		lang: "go",
		exts: []string{".go"},
		deps: map[string][]string{"handler.go": {"repo.go"}},
	}
	protoFE := &mockFrontend{lang: "proto", exts: []string{".proto"}}
	ext := &mockScopeExtractor{buildSystem: "gomod-mock", markerFile: "go.mod"}

	// Custom chained policy marking outside_only.go as LayerOutside so LinkedOnlyPolicy drops it.
	markOutsidePolicy := spi.ScopePolicyFunc(func(scope spi.BuildScope) spi.BuildScope {
		for i := range scope.Files {
			if scope.Files[i].Path == "outside_only.go" {
				scope.Files[i].Layer = model.LayerOutside
			}
		}
		return scope
	})

	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithScopeExtractor(ext),
		graph.WithFrontend(goFE),
		graph.WithFrontend(protoFE),
		graph.WithCrossLangLinker(&mockCrossLangLinker{}),
		graph.WithScopePolicy(spi.ExcludePatternsPolicy("ignored/**")),
		graph.WithScopePolicy(markOutsidePolicy),
		graph.WithScopePolicy(spi.LinkedOnlyPolicy),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	rep, delta, err := b.BuildCold(ctx, root)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if !ext.detected {
		t.Fatal("expected ScopeExtractor.Detect to be invoked")
	}
	if rep.ViewGen != 1 || rep.Incremental || rep.FilesTotal != 3 || rep.FilesRebuilt != 3 {
		t.Fatalf("unexpected BuildReport: %+v", rep)
	}
	if rep.CrossLangEdges != 1 {
		t.Fatalf("CrossLangEdges = %d, want 1", rep.CrossLangEdges)
	}
	if !delta.IsCold || len(delta.AddedFiles) != 3 {
		t.Fatalf("unexpected cold GraphDelta: %+v", delta)
	}

	q := graph.NewQuerier(store)

	// Verify excluded files are not present.
	if syms, err := q.LocateExact(ctx, "ShouldBeExcluded", 10); err != nil || len(syms) != 0 {
		t.Fatalf("expected ShouldBeExcluded to be filtered by ExcludePatternsPolicy, got %+v, err=%v", syms, err)
	}
	if syms, err := q.LocateExact(ctx, "OutsideHelper", 10); err != nil || len(syms) != 0 {
		t.Fatalf("expected OutsideHelper to be filtered by chained LinkedOnlyPolicy, got %+v, err=%v", syms, err)
	}

	// LocateExact by SimpleName, QualifiedName, and SymbolID.
	persists, err := q.LocateExact(ctx, "Persist", 10)
	if err != nil || len(persists) != 1 || persists[0].SymbolID != "go:app:Persist" {
		t.Fatalf("LocateExact(Persist) = %+v, err=%v", persists, err)
	}
	byID, err := q.LocateExact(ctx, "go:app:Submit", 10)
	if err != nil || len(byID) != 1 {
		t.Fatalf("LocateExact(SymbolID) = %+v, err=%v", byID, err)
	}

	// LocateRegex via trigram prefilter + regex match.
	regexHits, err := q.LocateRegex(ctx, `func\s+Persist`, 10)
	if err != nil || len(regexHits) != 1 || regexHits[0].FilePath != "repo.go" || regexHits[0].Line != 1 {
		t.Fatalf("LocateRegex = %+v, err=%v", regexHits, err)
	}

	// EdgesFrom / EdgesTo.
	outEdges, err := q.EdgesFrom(ctx, "go:app:Submit", model.EdgeServes)
	if err != nil || len(outEdges) != 1 || outEdges[0].Provenance != model.TierStaticFlow {
		t.Fatalf("EdgesFrom(EdgeServes) = %+v, err=%v", outEdges, err)
	}
	inEdges, err := q.EdgesTo(ctx, "go:app:Persist", model.EdgeCalls)
	if err != nil || len(inEdges) != 1 {
		t.Fatalf("EdgesTo(EdgeCalls) = %+v, err=%v", inEdges, err)
	}

	// Impact on proto:api:Submit should surface cross-language caller go:app:Submit.
	impact, err := q.Impact(ctx, "proto:api:Submit", 3)
	if err != nil {
		t.Fatalf("Impact: %v", err)
	}
	if len(impact.CrossLangCallers) != 1 || impact.CrossLangCallers[0].Symbol.SymbolID != "go:app:Submit" {
		t.Fatalf("expected cross-lang caller go:app:Submit, got %+v", impact.CrossLangCallers)
	}

	// Flow from go:app:Submit -> go:app:Persist.
	flow, err := q.Flow(ctx, "go:app:Submit", "go:app:Persist", 4)
	if err != nil {
		t.Fatalf("Flow: %v", err)
	}
	if !flow.Found || flow.Depth != 1 || len(flow.Symbols) != 2 || len(flow.Edges) != 1 {
		t.Fatalf("unexpected FlowResult: %+v", flow)
	}
	if flow.Edges[0].Provenance != model.TierCompilerVerified {
		t.Fatalf("expected Edge Provenance TierCompilerVerified, got %v", flow.Edges[0].Provenance)
	}

	// Missing symbol returns ErrSymbolNotFound.
	if _, err := q.EdgesFrom(ctx, "go:app:DoesNotExist"); !errors.Is(err, graph.ErrSymbolNotFound) {
		t.Fatalf("expected ErrSymbolNotFound, got %v", err)
	}
}

func TestBuilder_SyncIncrementalAndChurnFallback(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "a.go"), "func Alpha() {}\n")
	mustWriteFile(t, filepath.Join(root, "b.go"), "func Beta() {\n\t// calls: go:app:Alpha\n}\n")
	mustWriteFile(t, filepath.Join(root, "c.go"), "func Gamma() {}\n")
	mustWriteFile(t, filepath.Join(root, "d.go"), "func Delta() {}\n")

	store := newMockGraphStore()
	goFE := &mockFrontend{
		lang: "go",
		exts: []string{".go"},
		deps: map[string][]string{"b.go": {"a.go"}},
	}

	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithFrontend(goFE),
		graph.WithChurnThreshold(0.40),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	rep1, _, err := b.BuildCold(ctx, root)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	// 1. Clean incremental sync -> reuses ViewGen 1.
	repClean, deltaClean, err := b.SyncIncremental(ctx, root)
	if err != nil {
		t.Fatalf("SyncIncremental(clean): %v", err)
	}
	if repClean.ViewGen != rep1.ViewGen || repClean.FilesRebuilt != 0 || len(deltaClean.ModifiedFiles) != 0 {
		t.Fatalf("expected clean no-op reuse of gen %d, got rep=%+v delta=%+v", rep1.ViewGen, repClean, deltaClean)
	}

	// 2. Modify a.go (1/4 = 25% <= 40%): reverse dep b.go is in dirty closure; c.go & d.go carried forward.
	goFE.extractCalls = nil
	mustWriteFile(t, filepath.Join(root, "a.go"), "func Alpha(x int) {}\nfunc AlphaNew() {}\n")

	repInc, deltaInc, err := b.SyncIncremental(ctx, root)
	if err != nil {
		t.Fatalf("SyncIncremental(mod): %v", err)
	}
	if !repInc.Incremental || repInc.ViewGen != 2 || repInc.ParentGen != 1 {
		t.Fatalf("expected incremental gen 2 from parent 1, got %+v", repInc)
	}
	if repInc.FilesRebuilt != 2 {
		t.Fatalf("expected FilesRebuilt=2 (a.go + dependent b.go), got %d (extractCalls=%v)", repInc.FilesRebuilt, goFE.extractCalls)
	}
	if !slices.Equal(deltaInc.ModifiedFiles, []string{"a.go"}) {
		t.Fatalf("ModifiedFiles = %v, want [a.go]", deltaInc.ModifiedFiles)
	}
	if len(deltaInc.AddedSymbols) != 1 || deltaInc.AddedSymbols[0].SymbolID != "go:app:AlphaNew" {
		t.Fatalf("AddedSymbols = %+v, want [go:app:AlphaNew]", deltaInc.AddedSymbols)
	}
	if len(deltaInc.UpdatedSymbols) == 0 {
		t.Fatalf("expected UpdatedSymbols to include modified go:app:Alpha")
	}

	// 3. Modify 3/4 files (75% > 40%): triggers cold fallback.
	mustWriteFile(t, filepath.Join(root, "b.go"), "func BetaV2() {}\n")
	mustWriteFile(t, filepath.Join(root, "c.go"), "func GammaV2() {}\n")
	mustWriteFile(t, filepath.Join(root, "d.go"), "func DeltaV2() {}\n")

	repCold, deltaCold, err := b.SyncIncremental(ctx, root)
	if err != nil {
		t.Fatalf("SyncIncremental(churn fallback): %v", err)
	}
	if repCold.Incremental || !deltaCold.IsCold || repCold.ViewGen != 3 || repCold.ParentGen != 2 {
		t.Fatalf("expected cold fallback gen 3, got rep=%+v delta=%+v", repCold, deltaCold)
	}
	wantDeleted := []string{"go:app:Beta", "go:app:Delta", "go:app:Gamma"}
	if !slices.Equal(deltaCold.DeletedSymbolIDs, wantDeleted) {
		t.Fatalf("DeletedSymbolIDs = %v, want %v", deltaCold.DeletedSymbolIDs, wantDeleted)
	}
	for _, retained := range []string{"go:app:Alpha", "go:app:AlphaNew"} {
		if slices.Contains(deltaCold.DeletedSymbolIDs, retained) {
			t.Fatalf("retained symbol %s must not appear in DeletedSymbolIDs: %v", retained, deltaCold.DeletedSymbolIDs)
		}
	}
}

func TestBuilder_SyncIncremental_PreservesCrossLangEdgesSingleSideDirty(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "api", "service.proto"), "rpc Submit()\nrpc Ping()\n")
	mustWriteFile(t, filepath.Join(root, "handler.go"), "func Submit() {\n\t// calls: go:app:Persist\n}\n")
	mustWriteFile(t, filepath.Join(root, "other.go"), "func Ping() {}\n")
	mustWriteFile(t, filepath.Join(root, "repo.go"), "func Persist() {}\n")

	store := newMockGraphStore()
	goFE := &mockFrontend{
		lang: "go",
		exts: []string{".go"},
		deps: map[string][]string{"handler.go": {"repo.go"}},
	}
	protoFE := &mockFrontend{lang: "proto", exts: []string{".proto"}}

	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithFrontend(goFE),
		graph.WithFrontend(protoFE),
		graph.WithCrossLangLinker(&mockCrossLangLinker{}),
		graph.WithChurnThreshold(0.40),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	rep1, _, err := b.BuildCold(ctx, root)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if rep1.ViewGen != 1 || rep1.CrossLangEdges != 2 {
		t.Fatalf("unexpected cold report: %+v", rep1)
	}

	// Modify ONLY the Go handler file; proto and other.go remain clean (1/4 = 25% <= 40%).
	mustWriteFile(t, filepath.Join(root, "handler.go"), "func Submit() {\n\t// updated\n\t// calls: go:app:Persist\n}\n")

	repInc, deltaInc, err := b.SyncIncremental(ctx, root)
	if err != nil {
		t.Fatalf("SyncIncremental: %v", err)
	}
	if !repInc.Incremental || repInc.ViewGen != 2 || repInc.ParentGen != 1 {
		t.Fatalf("expected incremental gen 2 from parent 1, got %+v", repInc)
	}
	if !slices.Equal(deltaInc.ModifiedFiles, []string{"handler.go"}) {
		t.Fatalf("ModifiedFiles = %v, want [handler.go]", deltaInc.ModifiedFiles)
	}
	if repInc.CrossLangEdges != 2 {
		t.Fatalf("CrossLangEdges = %d, want 2", repInc.CrossLangEdges)
	}

	q := graph.NewQuerier(store)

	// Dirty-to-clean cross-language edge must be preserved without duplicates.
	submitEdges, err := q.EdgesFrom(ctx, "go:app:Submit", model.EdgeServes)
	if err != nil {
		t.Fatalf("EdgesFrom(go:app:Submit): %v", err)
	}
	if len(submitEdges) != 1 || submitEdges[0].Provenance != model.TierStaticFlow {
		t.Fatalf("EdgesFrom(go:app:Submit) = %+v, want 1 edge with TierStaticFlow", submitEdges)
	}

	// Clean-to-clean cross-language edge must remain deduplicated.
	pingEdges, err := q.EdgesFrom(ctx, "go:app:Ping", model.EdgeServes)
	if err != nil {
		t.Fatalf("EdgesFrom(go:app:Ping): %v", err)
	}
	if len(pingEdges) != 1 || pingEdges[0].Provenance != model.TierStaticFlow {
		t.Fatalf("EdgesFrom(go:app:Ping) = %+v, want 1 edge with TierStaticFlow", pingEdges)
	}

	// Flow and Impact must resolve across the preserved cross-language edge.
	flow, err := q.Flow(ctx, "go:app:Submit", "proto:api:Submit", 3)
	if err != nil {
		t.Fatalf("Flow: %v", err)
	}
	if !flow.Found || len(flow.Edges) != 1 || flow.Edges[0].Provenance != model.TierStaticFlow {
		t.Fatalf("unexpected FlowResult: %+v", flow)
	}

	impact, err := q.Impact(ctx, "proto:api:Submit", 3)
	if err != nil {
		t.Fatalf("Impact: %v", err)
	}
	if len(impact.CrossLangCallers) != 1 || impact.CrossLangCallers[0].Symbol.SymbolID != "go:app:Submit" {
		t.Fatalf("CrossLangCallers = %+v, want [go:app:Submit]", impact.CrossLangCallers)
	}
}

func TestBuilder_SyncIncremental_ActiveViewGenError(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "a.go"), "func Alpha() {}\n")

	wantErr := errors.New("sqlite disk I/O error")
	store := newMockGraphStore()
	store.activeGenErr = wantErr

	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithFrontend(&mockFrontend{lang: "go", exts: []string{".go"}}),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	_, _, err = b.SyncIncremental(context.Background(), root)
	if !errors.Is(err, wantErr) {
		t.Fatalf("SyncIncremental err = %v, want errors.Is(_, %v)", err, wantErr)
	}
	if store.nextGen != 0 {
		t.Fatalf("expected no cold build fallback on ActiveViewGen error, nextGen = %d", store.nextGen)
	}
}

func mustWriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuilder_SkipsSymlinksAndOversizedFilesWithWarnings(t *testing.T) {
	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.go")
	mustWriteFile(t, secretPath, "package secret\nfunc SecretLeak() { /* secret_token_do_not_leak */ }\n")

	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "ok.go"), "func SafeFunc() {}\n")
	// 16 MiB + 64 bytes file exceeding safefs.DefaultMaxSourceFileBytes.
	giantLine := []byte("// oversized generated line padding\n")
	giantBuf := bytes.Repeat(giantLine, int((safefs.DefaultMaxSourceFileBytes+64)/int64(len(giantLine)))+1)
	if err := os.WriteFile(filepath.Join(root, "giant.go"), giantBuf, 0o644); err != nil {
		t.Fatalf("write giant.go: %v", err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink(secretPath, filepath.Join(root, "leak.go")); err != nil {
			t.Fatalf("symlink leak.go: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "escape_dir")); err != nil {
			t.Fatalf("symlink escape_dir: %v", err)
		}
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	store := newMockGraphStore()
	goFE := &mockFrontend{lang: "go", exts: []string{".go"}}
	b, err := graph.NewBuilder(graph.WithStore(store), graph.WithFrontend(goFE))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	// 1. Default walkBuildScope + DefaultMaxSourceFileBytes skips giant.go with warning and never walks symlinks.
	rep, delta, err := b.BuildCold(context.Background(), root)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if rep.FilesTotal != 1 || len(delta.AddedFiles) != 1 || delta.AddedFiles[0] != "ok.go" {
		t.Fatalf("expected only ok.go indexed, got rep=%+v delta=%+v", rep, delta)
	}
	if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "giant.go") {
		t.Fatalf("expected warning for giant.go in rep.Warnings, got %v", rep.Warnings)
	}
	if !strings.Contains(logBuf.String(), "giant.go") {
		t.Fatalf("expected slog warning for giant.go, got %q", logBuf.String())
	}

	blobs, err := store.ListFileBlobs(rep.ViewGen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	if len(blobs) != 1 || blobs[0].FilePath != "ok.go" {
		t.Fatalf("unexpected file_blobs: %+v", blobs)
	}
	for _, fb := range blobs {
		if strings.Contains(string(fb.Content), "secret_token_do_not_leak") {
			t.Fatalf("secret leaked into file_blobs: %s", fb.FilePath)
		}
	}

	// 2. Crafted scopeOverride with symlink + traversal + oversized file must all be refused with warnings.
	if runtime.GOOS != "windows" {
		craftedScope := spi.BuildScope{
			Root: root,
			Files: []spi.ScopedFile{
				{Path: "ok.go", AbsPath: filepath.Join(root, "ok.go"), Language: "go"},
				{Path: "leak.go", AbsPath: filepath.Join(root, "leak.go"), Language: "go"},
				{Path: "escape_dir/secret.go", AbsPath: filepath.Join(root, "escape_dir", "secret.go"), Language: "go"},
				{Path: "../secret.go", AbsPath: secretPath, Language: "go"},
				{Path: "giant.go", AbsPath: filepath.Join(root, "giant.go"), Language: "go"},
			},
		}
		rep2, _, err := b.BuildCold(context.Background(), root, craftedScope)
		if err != nil {
			t.Fatalf("BuildCold(craftedScope): %v", err)
		}
		if rep2.FilesTotal != 1 || len(rep2.Warnings) != 4 {
			t.Fatalf("expected 1 safe file and 4 warnings, got FilesTotal=%d warnings=%v", rep2.FilesTotal, rep2.Warnings)
		}
		blobs2, err := store.ListFileBlobs(rep2.ViewGen)
		if err != nil {
			t.Fatalf("ListFileBlobs(2): %v", err)
		}
		if len(blobs2) != 1 || blobs2[0].FilePath != "ok.go" {
			t.Fatalf("unexpected file_blobs(2): %+v", blobs2)
		}
	}
}

func TestBuilder_SyncIncremental_SkipsNewlyOversizedAndSymlinkedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.go")
	mustWriteFile(t, secretPath, "func SecretLeak() { /* secret_token_do_not_leak */ }\n")

	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "a.go"), "func Alpha() {}\n")
	mustWriteFile(t, filepath.Join(root, "b.go"), "func Beta() {}\n")
	mustWriteFile(t, filepath.Join(root, "c.go"), "func Gamma() {}\n")
	mustWriteFile(t, filepath.Join(root, "d.go"), "func Delta() {}\n")

	store := newMockGraphStore()
	goFE := &mockFrontend{lang: "go", exts: []string{".go"}}
	b, err := graph.NewBuilder(
		graph.WithStore(store),
		graph.WithFrontend(goFE),
		graph.WithMaxSourceFileBytes(128),
		graph.WithChurnThreshold(0.80),
	)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	defer func() { _ = b.Close() }()

	if _, _, err := b.BuildCold(context.Background(), root); err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	// Grow b.go beyond 128-byte cap and add a crafted symlink in scopeOverride.
	mustWriteFile(t, filepath.Join(root, "b.go"), strings.Repeat("// pad\n", 40))
	if err := os.Symlink(secretPath, filepath.Join(root, "leak.go")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	rep, _, err := b.SyncIncremental(context.Background(), root)
	if err != nil {
		t.Fatalf("SyncIncremental: %v", err)
	}
	if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "b.go") {
		t.Fatalf("expected warning for oversized b.go, got %v", rep.Warnings)
	}
	blobs, err := store.ListFileBlobs(rep.ViewGen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	for _, fb := range blobs {
		if fb.FilePath == "b.go" || fb.FilePath == "leak.go" || strings.Contains(string(fb.Content), "secret_token_do_not_leak") {
			t.Fatalf("forbidden blob %s present after incremental sync", fb.FilePath)
		}
	}
	_ = io.Discard
}
