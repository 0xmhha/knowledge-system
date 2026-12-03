package golang

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
)

func fixtureGoRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if err != nil {
		t.Fatalf("abs fixture root: %v", err)
	}
	return p
}

func TestFrontend_ExtractFast_SpeedAndDisambiguation(t *testing.T) {
	ctx := context.Background()
	root := fixtureGoRoot(t)
	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("Extract scope: %v", err)
	}

	fe := NewFrontend()
	if fe.Language() != "go" {
		t.Fatalf("Language() = %q, want go", fe.Language())
	}

	start := time.Now()
	totalSyms := 0
	totalFacts := 0
	var initIDs []string
	var localTypeFound bool

	for _, sf := range scope.Files {
		src, err := os.ReadFile(sf.AbsPath)
		if err != nil {
			t.Fatalf("read %s: %v", sf.AbsPath, err)
		}
		fu, err := fe.ExtractFast(ctx, sf, src)
		if err != nil {
			t.Fatalf("ExtractFast(%s): %v", sf.Path, err)
		}
		totalSyms += len(fu.Symbols)
		totalFacts += len(fu.StmtFacts)
		for _, sym := range fu.Symbols {
			if sym.Name == "init" {
				initIDs = append(initIDs, sym.SymbolID)
			}
			if sym.SymbolID == "go:example.com/cks-golden/pkg/disambig/core:(*Genesis).MarshalJSON.Genesis@pkg/disambig/core/gen_genesis.go:20" {
				localTypeFound = true
			}
		}
	}
	elapsed := time.Since(start)
	perFile := elapsed / time.Duration(len(scope.Files))
	t.Logf("ExtractFast %d files in %v (%v/file): %d symbols, %d stmt_facts", len(scope.Files), elapsed, perFile, totalSyms, totalFacts)

	if perFile > 10*time.Millisecond {
		t.Fatalf("ExtractFast average %v/file exceeded 10ms budget", perFile)
	}
	if len(initIDs) != 2 || initIDs[0] == initIDs[1] {
		t.Fatalf("expected 2 distinct disambiguated init() IDs, got %v", initIDs)
	}
	if !localTypeFound {
		t.Fatalf("expected local shadow type Genesis inside MarshalJSON")
	}
	if totalFacts == 0 {
		t.Fatalf("expected non-zero StmtFacts from ExtractFast")
	}
}

func TestFrontend_EnrichSemantic_GoldenVTAAndDisambig(t *testing.T) {
	ctx := context.Background()
	root := fixtureGoRoot(t)
	ext := goscope.NewExtractor()
	fe := NewFrontend()

	scope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("Extract scope: %v", err)
	}

	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symByID[s.SymbolID] = s
	}

	// 1. bn256 google vs cloudflare zero collision.
	googleID := "go:example.com/cks-golden/pkg/disambig/crypto/bn256/google:PairingCheck"
	cfID := "go:example.com/cks-golden/pkg/disambig/crypto/bn256/cloudflare:PairingCheck"
	if _, ok := symByID[googleID]; !ok {
		t.Fatalf("missing google bn256 symbol %s", googleID)
	}
	if _, ok := symByID[cfID]; !ok {
		t.Fatalf("missing cloudflare bn256 symbol %s", cfID)
	}

	// 2. Multi-init disambiguation.
	initMetrics := "go:example.com/cks-golden/pkg/disambig/metrics:init@pkg/disambig/metrics/init_metrics.go:1"
	initRegistry := "go:example.com/cks-golden/pkg/disambig/metrics:init@pkg/disambig/metrics/init_registry.go:1"
	if _, ok := symByID[initMetrics]; !ok {
		t.Fatalf("missing disambiguated init symbol %s", initMetrics)
	}
	if _, ok := symByID[initRegistry]; !ok {
		t.Fatalf("missing disambiguated init symbol %s", initRegistry)
	}

	// 3. VTA dispatch: LiveBFT is VTA-resolved (TierStaticFlow), UnusedMockEngine is NOT VTA-resolved.
	ifaceVerify := "go:example.com/cks-golden/pkg/dispatch:Engine.VerifyHeader"
	liveVerify := "go:example.com/cks-golden/pkg/dispatch:LiveBFT.VerifyHeader"
	mockVerify := "go:example.com/cks-golden/pkg/dispatch:UnusedMockEngine.VerifyHeader"

	var liveVTA, mockVTA bool
	var hasInvoke, hasImplements, hasLock, hasFieldWrite bool
	for _, e := range unit.Edges {
		if e.KindID == model.EdgeDispatchesTo && e.DispatchKind == "vta" {
			if e.SrcSymbolID == ifaceVerify && e.DstSymbolID == liveVerify && e.Provenance == spi.TierStaticFlow {
				liveVTA = true
			}
			if e.SrcSymbolID == ifaceVerify && e.DstSymbolID == mockVerify {
				mockVTA = true
			}
		}
		if e.KindID == model.EdgeInvokes && e.DstSymbolID == ifaceVerify {
			hasInvoke = true
		}
		if e.KindID == model.EdgeImplements {
			hasImplements = true
		}
		if e.KindID == model.EdgeAcquiresLock {
			hasLock = true
		}
		if e.KindID == model.EdgeWritesField {
			hasFieldWrite = true
		}
	}
	if !liveVTA {
		t.Fatalf("expected VTA dispatch edge %s -> %s (TierStaticFlow)", ifaceVerify, liveVerify)
	}
	if mockVTA {
		t.Fatalf("UnusedMockEngine.VerifyHeader must NOT have VTA dispatch edge")
	}
	if !hasInvoke || !hasImplements || !hasLock || !hasFieldWrite {
		t.Fatalf("missing expected semantic edges: invoke=%v impl=%v lock=%v write=%v", hasInvoke, hasImplements, hasLock, hasFieldWrite)
	}
	if len(unit.Findings) == 0 {
		t.Fatalf("expected rules.Analyzer to emit safety/liveness/logic/security findings on Go golden fixture")
	}

	// 4. CGO_ENABLED=0 excludes verify_cgo.go and includes verify_nocgo.go.
	nocgoScope, err := ext.Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "0"},
	})
	if err != nil {
		t.Fatalf("Extract(cgo=0): %v", err)
	}
	nocgoUnit, err := fe.EnrichSemantic(ctx, nocgoScope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic(cgo=0): %v", err)
	}
	for _, s := range nocgoUnit.Symbols {
		if s.FilePath == "pkg/disambig/sig/verify_cgo.go" {
			t.Fatalf("CGO_ENABLED=0 unit unexpectedly contains verify_cgo.go symbol %s", s.SymbolID)
		}
	}
	foundNoCGO := false
	for _, s := range nocgoUnit.Symbols {
		if s.FilePath == "pkg/disambig/sig/verify_nocgo.go" {
			foundNoCGO = true
			break
		}
	}
	if !foundNoCGO {
		t.Fatalf("CGO_ENABLED=0 unit missing verify_nocgo.go symbols")
	}
}

func TestFrontend_DependenciesAndVerifierRecall(t *testing.T) {
	ctx := context.Background()
	root := fixtureGoRoot(t)
	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	fe := NewFrontend()
	deps, err := fe.Dependencies(ctx, scope)
	if err != nil {
		t.Fatalf("Dependencies: %v", err)
	}
	mainDeps := deps["cmd/app/main.go"]
	hasLedgerDep := false
	for _, d := range mainDeps {
		if d == "pkg/concur/ledger.go" {
			hasLedgerDep = true
			break
		}
	}
	if !hasLedgerDep {
		t.Fatalf("expected cmd/app/main.go deps to include pkg/concur/ledger.go, got %v", mainDeps)
	}

	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	ver := NewVerifier()
	seq, err := ver.ComputeTruth(ctx, scope)
	if err != nil {
		t.Fatalf("ComputeTruth: %v", err)
	}

	symSet := make(map[string]bool, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symSet[s.SymbolID] = true
	}
	edgeSet := make(map[string]bool, len(unit.Edges))
	callAtLine := make(map[string]map[string]bool)
	for _, e := range unit.Edges {
		edgeSet[fmt.Sprintf("%s|%d|%s", e.SrcSymbolID, e.KindID, e.DstSymbolID)] = true
		if e.KindID == model.EdgeCalls || e.KindID == model.EdgeInvokes {
			lk := fmt.Sprintf("%s|%d", e.SrcSymbolID, e.Line)
			if callAtLine[lk] == nil {
				callAtLine[lk] = make(map[string]bool)
			}
			callAtLine[lk][e.DstSymbolID] = true
		}
	}

	var declTruth, declMatched, callTruth, callMatched, misresolved int
	var missingDecls []string
	for fact := range seq {
		switch fact.Kind {
		case spi.TruthFactDecl:
			declTruth++
			if symSet[fact.SymbolID] {
				declMatched++
			} else {
				missingDecls = append(missingDecls, fact.SymbolID)
			}
		case spi.TruthFactStaticCall, spi.TruthFactInterfaceCall:
			callTruth++
			key := fmt.Sprintf("%s|%d|%s", fact.SymbolID, fact.EdgeKind, fact.TargetID)
			if edgeSet[key] {
				callMatched++
			}
			lk := fmt.Sprintf("%s|%d", fact.SymbolID, fact.Line)
			if targets := callAtLine[lk]; len(targets) > 0 && !targets[fact.TargetID] {
				misresolved++
			}
		}
	}

	recall := 1.0
	if callTruth > 0 {
		recall = float64(callMatched) / float64(callTruth)
	}
	t.Logf("Verifier: decl=%d/%d call=%d/%d recall=%.4f misresolved=%d", declMatched, declTruth, callMatched, callTruth, recall, misresolved)

	if len(missingDecls) > 0 {
		t.Fatalf("missing declarations vs truth (%d): %v", len(missingDecls), missingDecls)
	}
	if recall < 0.999 {
		t.Fatalf("call recall %.4f < 0.999", recall)
	}
	if misresolved != 0 {
		t.Fatalf("misresolved = %d, want 0", misresolved)
	}
}

func TestFrontend_EmbedRegistryNestedFieldsAndChanTriggers(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeGoTestFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	writeGoTestFile("go.mod", "module example.com/edgecomplete\n\ngo 1.24\n")
	writeGoTestFile("pkg/edges/embed.go", `package edges

type BaseEngine struct {
	id string
}

type PtrMetrics struct {
	count int
}

type Runner interface {
	Run()
}

type DerivedEngine struct {
	BaseEngine
	*PtrMetrics
	Runner
}
`)
	writeGoTestFile("pkg/edges/registry.go", `package edges

type Handler func(int) int

type Hooks struct {
	OnStart Handler
}

var (
	staticHandlers = map[string]Handler{
		"alpha": handleAlpha,
	}
	pipelineSteps = []Handler{stepOne}
	defaultHooks  = Hooks{OnStart: handleStart}
)

type Router struct {
	routes map[string]Handler
}

func init() {
	staticHandlers["beta"] = handleBeta
}

func (r *Router) RegisterRoutes() {
	r.routes["gamma"] = handleGamma
}

func Dispatch(r *Router, key string, x int) int {
	a := staticHandlers[key](x)
	b := pipelineSteps[0](a)
	c := r.routes[key](b)
	h := staticHandlers[key]
	d := h(c)
	return defaultHooks.OnStart(d)
}

func handleAlpha(x int) int { return x + 1 }
func handleBeta(x int) int  { return x + 2 }
func handleGamma(x int) int { return x + 3 }
func stepOne(x int) int     { return x * 2 }
func handleStart(x int) int { return x }
`)
	writeGoTestFile("pkg/edges/fields_chan.go", `package edges

type InnerState struct {
	validators []string
}

type Manager struct {
	state *InnerState
}

type Header struct {
	Extra []byte
}

func UpdateFields(m *Manager, h *Header, vals []string, extra []byte) {
	m.state.validators = vals
	h.Extra = extra
}

type Bus struct {
	notifyCh chan string
	events   chan int
}

func EmitNotify(b *Bus, msg string, code int) {
	b.notifyCh <- msg
	b.events <- code
}

func ConsumeEvents(b *Bus) int {
	ch := b.events
	select {
	case ev := <-ch:
		return ev
	default:
		return <-b.notifyChLenFallback(b)
	}
}

func (b *Bus) notifyChLenFallback(bus *Bus) chan int {
	return bus.events
}

func DirectRecv(b *Bus) (string, int) {
	s := <-b.notifyCh
	select {
	case v := <-b.events:
		return s, v
	default:
		return s, 0
	}
}
`)

	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	fe := NewFrontend()
	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string, prov spi.ProvenanceTier, dispatch string) bool {
		for _, e := range unit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if (prov == 0 || e.Provenance == prov) && (dispatch == "" || e.DispatchKind == dispatch) {
					return true
				}
			}
		}
		return false
	}

	mod := "go:example.com/edgecomplete/pkg/edges:"

	// 1. Struct embedding EdgeExtends (value, pointer, and interface).
	if !hasEdge(mod+"DerivedEngine", model.EdgeExtends, mod+"BaseEngine", spi.TierCompilerVerified, "embed") {
		t.Fatalf("missing EdgeExtends DerivedEngine -> BaseEngine")
	}
	if !hasEdge(mod+"DerivedEngine", model.EdgeExtends, mod+"PtrMetrics", spi.TierCompilerVerified, "embed") {
		t.Fatalf("missing EdgeExtends DerivedEngine -> PtrMetrics")
	}
	if !hasEdge(mod+"DerivedEngine", model.EdgeExtends, mod+"Runner", spi.TierCompilerVerified, "embed") {
		t.Fatalf("missing EdgeExtends DerivedEngine -> Runner")
	}

	// 2. Registry EdgeRegisters + EdgeDispatchesTo(func_value).
	initSym := mod + "init@pkg/edges/registry.go:1"
	if !hasEdge(mod+"staticHandlers", model.EdgeRegisters, mod+"handleAlpha", spi.TierStaticFlow, "func_value") {
		t.Fatalf("missing EdgeRegisters staticHandlers -> handleAlpha")
	}
	if !hasEdge(mod+"pipelineSteps", model.EdgeRegisters, mod+"stepOne", spi.TierStaticFlow, "func_value") {
		t.Fatalf("missing EdgeRegisters pipelineSteps -> stepOne")
	}
	if !hasEdge(mod+"defaultHooks", model.EdgeRegisters, mod+"handleStart", spi.TierStaticFlow, "func_value") {
		t.Fatalf("missing EdgeRegisters defaultHooks -> handleStart")
	}
	if !hasEdge(initSym, model.EdgeRegisters, mod+"handleBeta", spi.TierStaticFlow, "func_value") {
		t.Fatalf("missing EdgeRegisters init -> handleBeta")
	}
	if !hasEdge(mod+"(*Router).RegisterRoutes", model.EdgeRegisters, mod+"handleGamma", spi.TierStaticFlow, "func_value") {
		t.Fatalf("missing EdgeRegisters RegisterRoutes -> handleGamma")
	}

	dispatchSym := mod + "Dispatch"
	for _, callee := range []string{"handleAlpha", "handleBeta", "handleGamma", "stepOne", "handleStart"} {
		if !hasEdge(dispatchSym, model.EdgeDispatchesTo, mod+callee, spi.TierStaticFlow, "func_value") {
			t.Fatalf("missing EdgeDispatchesTo(func_value) Dispatch -> %s", callee)
		}
	}

	// 3. Nested selector field writes + intermediate field reads.
	updateSym := mod + "UpdateFields"
	if !hasEdge(updateSym, model.EdgeWritesField, mod+"InnerState.validators", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeWritesField UpdateFields -> InnerState.validators")
	}
	if !hasEdge(updateSym, model.EdgeReadsField, mod+"Manager.state", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeReadsField UpdateFields -> Manager.state")
	}
	if !hasEdge(updateSym, model.EdgeWritesField, mod+"Header.Extra", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeWritesField UpdateFields -> Header.Extra")
	}

	// 4. Channel field sends/receives, aliasing, and EdgeTriggers(chan_field).
	emitSym := mod + "EmitNotify"
	consumeSym := mod + "ConsumeEvents"
	directSym := mod + "DirectRecv"
	if !hasEdge(emitSym, model.EdgeSendsTo, mod+"Bus.notifyCh", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeSendsTo EmitNotify -> Bus.notifyCh")
	}
	if !hasEdge(emitSym, model.EdgeSendsTo, mod+"Bus.events", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeSendsTo EmitNotify -> Bus.events")
	}
	if !hasEdge(consumeSym, model.EdgeRecvsFrom, mod+"Bus.events", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeRecvsFrom ConsumeEvents -> Bus.events (aliased)")
	}
	if !hasEdge(directSym, model.EdgeRecvsFrom, mod+"Bus.notifyCh", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeRecvsFrom DirectRecv -> Bus.notifyCh")
	}
	if !hasEdge(directSym, model.EdgeRecvsFrom, mod+"Bus.events", spi.TierCompilerVerified, "") {
		t.Fatalf("missing EdgeRecvsFrom DirectRecv -> Bus.events (select)")
	}
	if !hasEdge(emitSym, model.EdgeTriggers, consumeSym, spi.TierStaticFlow, "chan_field") {
		t.Fatalf("missing EdgeTriggers(chan_field) EmitNotify -> ConsumeEvents")
	}
	if !hasEdge(emitSym, model.EdgeTriggers, directSym, spi.TierStaticFlow, "chan_field") {
		t.Fatalf("missing EdgeTriggers(chan_field) EmitNotify -> DirectRecv")
	}
}
