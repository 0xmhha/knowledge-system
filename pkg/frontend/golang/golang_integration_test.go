package golang

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	goscope "github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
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

func TestFrontend_SemanticReferencesTypeUsesAndInstantiations(t *testing.T) {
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

	writeGoTestFile("go.mod", "module example.com/semcomplete\n\ngo 1.24\n")

	writeGoTestFile("pkg/shared/shared.go", `package shared

const (
	BaseLimit   = 8
	DoubleLimit = BaseLimit * 2
)

var SharedCounter int

type Constraint interface {
	~int | ~string
}

type Tag struct {
	Label string
}

type Box[T any] struct {
	Value T
}
`)

	writeGoTestFile("pkg/use/use.go", `package use

import "example.com/semcomplete/pkg/shared"

const (
	MaxItems  = shared.BaseLimit + 4
	ModeAlpha = 1
	ModeBeta  = 2
)

type FixedBuf [MaxItems]byte

type ItemID string

type ItemAlias = ItemID

type BaseInfo struct {
	Code int
}

type ExtraInfo struct {
	Note string
}

type Item struct {
	BaseInfo
	*ExtraInfo
	ID      ItemID
	Tags    [MaxItems]shared.Tag
	Payload shared.Box[ItemID]
}

type Reader interface {
	Read(id ItemID) error
}

type Service interface {
	Reader
	Fetch(buf FixedBuf) (Item, error)
}

type Handler[T shared.Constraint] func(v T) ItemID

var GlobalVar = 10

var DefaultItem = &Item{
	ID:      ItemID("default"),
	Payload: shared.Box[ItemID]{Value: ItemID("box")},
}

var (
	InitConfig  = BuildItem(MaxItems)
	InitField   = DefaultItem.ID
	ActionTable = map[int]func() int{
		ModeAlpha: HelperFunc,
	}
	InitA, InitB = pairValues()
)

func BuildItem(limit int) Item {
	return Item{}
}

func pairValues() (int, string) {
	return GlobalVar, ""
}

func HelperFunc() int {
	return ModeBeta
}

func GenIdentity[T any](v T) T {
	return v
}

type Worker struct {
	name string
}

func (w Worker) ValueRun() string {
	return w.name
}

func (w *Worker) PtrRun() string {
	return w.name
}

func (w *Worker) GenericMethod(buf [MaxItems]byte) ItemAlias {
	return ItemAlias("")
}

func RunAll(arg ItemID, raw any, ch chan Item, w *Worker) (Item, error) {
	var localItem Item
	ptr := new(shared.Tag)
	slice := make([]shared.Tag, 0, MaxItems)
	_ = ptr
	_ = slice
	_ = ch
	_ = len(slice)

	GlobalVar = GlobalVar + 1
	GlobalVar++
	shared.SharedCounter++
	_ = shared.SharedCounter

	switch arg {
	case ItemID("a"):
		localItem = Item{ID: arg}
	default:
		if v, ok := raw.(ExtraInfo); ok {
			_ = v
		}
	}

	switch x := raw.(type) {
	case *Item:
		_ = x
	}

	switch GlobalVar {
	case ModeAlpha:
		localItem.ID = GenIdentity[ItemID](arg)
	case ModeBeta:
		_ = HelperFunc()
		_ = w.PtrRun()
		_ = w.ValueRun()
	}

	box := shared.Box[ItemID]{Value: arg}
	_ = box

	fnVal := HelperFunc
	genVal := GenIdentity[ItemID]
	valMeth := w.ValueRun
	ptrMeth := w.PtrRun
	exprMeth := (*Worker).PtrRun
	valExprMeth := Worker.ValueRun
	_, _, _, _, _, _ = fnVal, genVal, valMeth, ptrMeth, exprMeth, valExprMeth

	select {
	case <-ch:
	default:
	}

	_ = true
	_ = false
	var err error
	_ = err

	return localItem, nil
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

	symIDs := make(map[string]bool, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symIDs[s.SymbolID] = true
	}

	// Verify every emitted edge references known symbols in unit.Symbols and zero edges target Go builtins.
	builtinNames := map[string]bool{
		"int": true, "string": true, "error": true, "nil": true, "len": true,
		"true": true, "false": true, "iota": true, "any": true, "comparable": true,
	}
	for _, e := range unit.Edges {
		if !symIDs[e.SrcSymbolID] {
			t.Fatalf("edge source %q missing from unit.Symbols: %+v", e.SrcSymbolID, e)
		}
		if !symIDs[e.DstSymbolID] {
			t.Fatalf("edge target %q missing from unit.Symbols: %+v", e.DstSymbolID, e)
		}
		if strings.HasPrefix(e.DstSymbolID, "go:builtin:") {
			t.Fatalf("unexpected edge to Go builtin: %+v", e)
		}
		if idx := strings.LastIndexByte(e.DstSymbolID, ':'); idx >= 0 && builtinNames[e.DstSymbolID[idx+1:]] {
			t.Fatalf("unexpected edge to Go builtin name %q: %+v", e.DstSymbolID[idx+1:], e)
		}
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst, dispatch string) (spi.EdgeSpec, bool) {
		for _, e := range unit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if dispatch == "" || e.DispatchKind == dispatch {
					return e, true
				}
			}
		}
		return spi.EdgeSpec{}, false
	}

	sh := "go:example.com/semcomplete/pkg/shared:"
	us := "go:example.com/semcomplete/pkg/use:"

	// (a) Const references: another const, array size in type/func, body, switch case, var initializer.
	for _, tc := range []struct {
		src, dst string
	}{
		{sh + "DoubleLimit", sh + "BaseLimit"},
		{us + "MaxItems", sh + "BaseLimit"},
		{us + "FixedBuf", us + "MaxItems"},
		{us + "Item", us + "MaxItems"},
		{us + "(*Worker).GenericMethod", us + "MaxItems"},
		{us + "HelperFunc", us + "ModeBeta"},
		{us + "InitConfig", us + "MaxItems"},
		{us + "ActionTable", us + "ModeAlpha"},
		{us + "RunAll", us + "MaxItems"},
		{us + "RunAll", us + "ModeAlpha"},
		{us + "RunAll", us + "ModeBeta"},
	} {
		if _, ok := hasEdge(tc.src, model.EdgeReferences, tc.dst, ""); !ok {
			t.Fatalf("missing const EdgeReferences %s -> %s", tc.src, tc.dst)
		}
	}

	// (b) Package-level var read/write + package-level var initializers.
	runAll := us + "RunAll"
	if e, ok := hasEdge(runAll, model.EdgeReferences, us+"GlobalVar", "write"); !ok || e.Line == 0 {
		t.Fatalf("missing write EdgeReferences RunAll -> GlobalVar")
	}
	if e, ok := hasEdge(runAll, model.EdgeReferences, us+"GlobalVar", "read"); !ok || e.Line == 0 {
		t.Fatalf("missing read EdgeReferences RunAll -> GlobalVar")
	}
	if e, ok := hasEdge(runAll, model.EdgeReferences, sh+"SharedCounter", "write"); !ok || e.Line == 0 {
		t.Fatalf("missing write EdgeReferences RunAll -> SharedCounter")
	}
	if e, ok := hasEdge(runAll, model.EdgeReferences, sh+"SharedCounter", "read"); !ok || e.Line == 0 {
		t.Fatalf("missing read EdgeReferences RunAll -> SharedCounter")
	}
	if _, ok := hasEdge(us+"InitConfig", model.EdgeCalls, us+"BuildItem", ""); !ok {
		t.Fatalf("missing EdgeCalls InitConfig -> BuildItem")
	}
	if _, ok := hasEdge(us+"InitField", model.EdgeReferences, us+"DefaultItem", "read"); !ok {
		t.Fatalf("missing read EdgeReferences InitField -> DefaultItem")
	}
	if _, ok := hasEdge(us+"InitField", model.EdgeReadsField, us+"Item.ID", ""); !ok {
		t.Fatalf("missing EdgeReadsField InitField -> Item.ID")
	}
	if _, ok := hasEdge(us+"ActionTable", model.EdgeReferences, us+"HelperFunc", "func_value"); !ok {
		t.Fatalf("missing func_value EdgeReferences ActionTable -> HelperFunc")
	}
	if _, ok := hasEdge(us+"InitA", model.EdgeCalls, us+"pairValues", ""); !ok {
		t.Fatalf("missing EdgeCalls InitA -> pairValues")
	}
	if _, ok := hasEdge(us+"InitB", model.EdgeCalls, us+"pairValues", ""); !ok {
		t.Fatalf("missing EdgeCalls InitB -> pairValues")
	}
	if e, ok := hasEdge(us+"DefaultItem", model.EdgeInstantiates, us+"Item", ""); !ok || e.Line == 0 {
		t.Fatalf("missing non-zero-line EdgeInstantiates DefaultItem -> Item: %+v", e)
	}
	if e, ok := hasEdge(us+"DefaultItem", model.EdgeWritesField, us+"Item.ID", "lit"); !ok || e.Line == 0 {
		t.Fatalf("missing lit EdgeWritesField DefaultItem -> Item.ID")
	}
	if e, ok := hasEdge(us+"DefaultItem", model.EdgeWritesField, us+"Item.Payload", "lit"); !ok || e.Line == 0 {
		t.Fatalf("missing lit EdgeWritesField DefaultItem -> Item.Payload")
	}
	if e, ok := hasEdge(us+"DefaultItem", model.EdgeInstantiates, sh+"Box", ""); !ok || e.Line == 0 {
		t.Fatalf("missing EdgeInstantiates DefaultItem -> shared.Box")
	}
	if e, ok := hasEdge(us+"DefaultItem", model.EdgeWritesField, sh+"Box.Value", "lit"); !ok || e.Line == 0 {
		t.Fatalf("missing lit EdgeWritesField DefaultItem -> shared.Box.Value")
	}

	// (c) EdgeUsesType across type decls, func signatures, bodies, and EdgeInstantiates in bodies.
	for _, tc := range []struct {
		src, dst string
	}{
		{us + "ItemAlias", us + "ItemID"},
		{us + "Item", us + "BaseInfo"},
		{us + "Item", us + "ExtraInfo"},
		{us + "Item", us + "ItemID"},
		{us + "Item", sh + "Tag"},
		{us + "Item", sh + "Box"},
		{us + "Reader", us + "ItemID"},
		{us + "Service", us + "Reader"},
		{us + "Service", us + "FixedBuf"},
		{us + "Service", us + "Item"},
		{us + "Handler", sh + "Constraint"},
		{us + "Handler", us + "ItemID"},
		{us + "(*Worker).GenericMethod", us + "Worker"},
		{us + "(*Worker).GenericMethod", us + "ItemAlias"},
		{runAll, us + "ItemID"},
		{runAll, us + "Item"},
		{runAll, us + "Worker"},
		{runAll, sh + "Tag"},
		{runAll, us + "ExtraInfo"},
	} {
		if e, ok := hasEdge(tc.src, model.EdgeUsesType, tc.dst, ""); !ok || e.Line == 0 {
			t.Fatalf("missing EdgeUsesType %s -> %s", tc.src, tc.dst)
		}
	}
	if e, ok := hasEdge(runAll, model.EdgeInstantiates, us+"Item", ""); !ok || e.Line == 0 {
		t.Fatalf("missing non-zero-line EdgeInstantiates RunAll -> Item")
	}
	if e, ok := hasEdge(runAll, model.EdgeWritesField, us+"Item.ID", "lit"); !ok || e.Line == 0 {
		t.Fatalf("missing lit EdgeWritesField RunAll -> Item.ID")
	}
	if e, ok := hasEdge(runAll, model.EdgeInstantiates, sh+"Box", ""); !ok || e.Line == 0 {
		t.Fatalf("missing non-zero-line EdgeInstantiates RunAll -> shared.Box")
	}
	if e, ok := hasEdge(runAll, model.EdgeWritesField, sh+"Box.Value", "lit"); !ok || e.Line == 0 {
		t.Fatalf("missing lit EdgeWritesField RunAll -> shared.Box.Value")
	}

	// (d) Func values / method values emit EdgeReferences(func_value) WITHOUT duplicating direct EdgeCalls.
	for _, dst := range []string{
		us + "HelperFunc",
		us + "GenIdentity",
		us + "Worker.ValueRun",
		us + "(*Worker).PtrRun",
	} {
		if _, ok := hasEdge(runAll, model.EdgeCalls, dst, ""); !ok {
			t.Fatalf("missing direct EdgeCalls RunAll -> %s", dst)
		}
		if _, ok := hasEdge(runAll, model.EdgeReferences, dst, "func_value"); !ok {
			t.Fatalf("missing func_value EdgeReferences RunAll -> %s", dst)
		}
	}

	// Ensure direct call lines do NOT also emit func_value EdgeReferences on the same line.
	callLines := make(map[string]map[int]bool)
	for _, e := range unit.Edges {
		if e.SrcSymbolID == runAll && e.KindID == model.EdgeCalls {
			if callLines[e.DstSymbolID] == nil {
				callLines[e.DstSymbolID] = make(map[int]bool)
			}
			callLines[e.DstSymbolID][e.Line] = true
		}
	}
	for _, e := range unit.Edges {
		if e.SrcSymbolID == runAll && e.KindID == model.EdgeReferences && e.DispatchKind == "func_value" {
			if callLines[e.DstSymbolID][e.Line] {
				t.Fatalf("duplicate func_value EdgeReferences on direct call line %d for %s", e.Line, e.DstSymbolID)
			}
		}
	}
}

// TestWithPkgAttr_Unexported exercises the unexported helper directly;
// TestWithPkgAttr covers the exported WithPkgAttr wrapper.
func TestWithPkgAttr_Unexported(t *testing.T) {
	if got := withPkgAttr("", ""); got != "" {
		t.Fatalf("empty pkgName gave %q, want empty", got)
	}
	if got := withPkgAttr("", "main"); got != `{"pkg":"main"}` {
		t.Fatalf("withPkgAttr(\"\", \"main\") = %q, want {\"pkg\":\"main\"}", got)
	}
	merged := withPkgAttr(`{"role":"entry"}`, "wbftengine")
	var m map[string]any
	if err := json.Unmarshal([]byte(merged), &m); err != nil {
		t.Fatalf("unmarshal merged %q: %v", merged, err)
	}
	if m["role"] != "entry" || m["pkg"] != "wbftengine" {
		t.Fatalf("merged attrs = %v, want role=entry and pkg=wbftengine", m)
	}
}

func TestFrontend_P2B_PkgAttrAnonStructsBlankVarsSelfCallsAndChanSelect(t *testing.T) {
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

	writeGoTestFile("go.mod", "module example.com/p2b\n\ngo 1.24\n")
	writeGoTestFile("pkg/foo/foo.go", `package foo

type Iface interface {
	Ping() int
}

type Impl struct {
	Val int
}

func (i *Impl) Ping() int {
	return i.Val
}

type Helper struct {
	Code int
}

func newHelper() *Helper {
	return &Helper{Code: 1}
}

var _ Iface = (*Impl)(nil)
var _ Iface = &Impl{}
var _ = (*Helper)(nil)
var _ = newHelper()
`)
	writeGoTestFile("cmd/app/main.go", `package main

import "fmt"

func main() {
	fmt.Println("hi")
}
`)
	writeGoTestFile("consensus/wbft/engine/engine.go", `package wbftengine

var GlobalCfg = struct {
	Timeout int
}{
	Timeout: 5,
}

type Outer struct {
	Nested struct {
		Count int
	}
}

func RunBody(param struct {
	Input string
}) (ret struct {
	Output string
}) {
	var args struct {
		Index int
	}
	args.Index = 42
	_ = args.Index
	_ = GlobalCfg.Timeout
	var o Outer
	o.Nested.Count = 7
	_ = o.Nested.Count
	type localHelper struct {
		Tag string
	}
	h := localHelper{Tag: "ok"}
	_ = h.Tag
	ret.Output = param.Input
	return ret
}

func Recurse(n int) int {
	if n <= 0 {
		return 0
	}
	return Recurse(n - 1)
}

type Trie struct{}

func (t *Trie) getNode(depth int) int {
	if depth <= 0 {
		return 0
	}
	return t.getNode(depth - 1)
}

type subInner struct {
	headers chan int
}

type Sub struct {
	f *subInner
}

func Watch(sub *Sub) int {
loop:
	select {
	case <-sub.f.headers:
		return 1
	default:
		return 0
	}
	_ = func() {
		goto loop
	}
}
`)

	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	fe := NewFrontend()

	// Verify ExtractFast also sets AttrsJSON consistently for mismatched package names.
	for _, sf := range scope.Files {
		src, err := os.ReadFile(sf.AbsPath)
		if err != nil {
			t.Fatalf("read %s: %v", sf.AbsPath, err)
		}
		fu, err := fe.ExtractFast(ctx, sf, src)
		if err != nil {
			t.Fatalf("ExtractFast(%s): %v", sf.Path, err)
		}
		for _, sym := range fu.Symbols {
			switch sf.Path {
			case "cmd/app/main.go":
				if sym.AttrsJSON != `{"pkg":"main"}` {
					t.Fatalf("ExtractFast cmd/app symbol %s AttrsJSON = %q, want {\"pkg\":\"main\"}", sym.SymbolID, sym.AttrsJSON)
				}
			case "consensus/wbft/engine/engine.go":
				if sym.AttrsJSON != `{"pkg":"wbftengine"}` {
					t.Fatalf("ExtractFast engine symbol %s AttrsJSON = %q, want {\"pkg\":\"wbftengine\"}", sym.SymbolID, sym.AttrsJSON)
				}
			case "pkg/foo/foo.go":
				if sym.AttrsJSON != "" {
					t.Fatalf("ExtractFast pkg/foo symbol %s AttrsJSON = %q, want empty", sym.SymbolID, sym.AttrsJSON)
				}
			}
		}
	}

	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symByID[s.SymbolID] = s
	}

	// (a) Declared package name AttrsJSON on in-scope symbols only.
	if s := symByID["go:example.com/p2b/cmd/app:main"]; s.AttrsJSON != `{"pkg":"main"}` {
		t.Fatalf("cmd/app main AttrsJSON = %q, want {\"pkg\":\"main\"}", s.AttrsJSON)
	}
	if s := symByID["go:example.com/p2b/consensus/wbft/engine:RunBody"]; s.AttrsJSON != `{"pkg":"wbftengine"}` {
		t.Fatalf("engine RunBody AttrsJSON = %q, want {\"pkg\":\"wbftengine\"}", s.AttrsJSON)
	}
	if s := symByID["go:example.com/p2b/pkg/foo:Impl"]; s.AttrsJSON != "" {
		t.Fatalf("pkg/foo Impl AttrsJSON = %q, want empty", s.AttrsJSON)
	}
	for _, s := range unit.Symbols {
		if s.Layer == model.LayerOutside && s.AttrsJSON != "" {
			t.Fatalf("external symbol %s unexpectedly has AttrsJSON=%q", s.SymbolID, s.AttrsJSON)
		}
	}

	hasEdgeAt := func(src string, kind model.EdgeKindID, dst string, line int, dispatch string) bool {
		for _, e := range unit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if (line == 0 || e.Line == line) && (dispatch == "" || e.DispatchKind == dispatch) {
					return true
				}
			}
		}
		return false
	}

	// (b) Anonymous struct fields indexed as Kind="field" with selector & literal edges.
	engMod := "go:example.com/p2b/consensus/wbft/engine:"
	engFile := "consensus/wbft/engine/engine.go"
	runBody := engMod + "RunBody"
	globalCfg := engMod + "GlobalCfg"

	anonSpecs := []struct {
		name string
		line int
	}{
		{"Timeout", 4},
		{"Count", 11},
		{"Input", 16},
		{"Output", 18},
		{"Index", 21},
		{"Tag", 30},
	}
	for _, af := range anonSpecs {
		id := fmt.Sprintf("%s%s@%s:%d", engMod, af.name, engFile, af.line)
		sym, ok := symByID[id]
		if !ok {
			t.Fatalf("missing anonymous struct field symbol %s", id)
		}
		if sym.Kind != "field" || sym.LangKind != "Go Anonymous Struct Field" {
			t.Fatalf("anon field %s has kind=%q langKind=%q", id, sym.Kind, sym.LangKind)
		}
		if sym.AttrsJSON != `{"pkg":"wbftengine"}` {
			t.Fatalf("anon field %s AttrsJSON=%q, want {\"pkg\":\"wbftengine\"}", id, sym.AttrsJSON)
		}
	}

	timeoutID := fmt.Sprintf("%sTimeout@%s:4", engMod, engFile)
	countID := fmt.Sprintf("%sCount@%s:11", engMod, engFile)
	inputID := fmt.Sprintf("%sInput@%s:16", engMod, engFile)
	outputID := fmt.Sprintf("%sOutput@%s:18", engMod, engFile)
	indexID := fmt.Sprintf("%sIndex@%s:21", engMod, engFile)
	tagID := fmt.Sprintf("%sTag@%s:30", engMod, engFile)

	if !hasEdgeAt(globalCfg, model.EdgeWritesField, timeoutID, 6, "lit") {
		t.Fatalf("missing lit EdgeWritesField GlobalCfg -> Timeout at line 6")
	}
	if !hasEdgeAt(runBody, model.EdgeReadsField, timeoutID, 25, "") {
		t.Fatalf("missing EdgeReadsField RunBody -> Timeout at line 25")
	}
	if !hasEdgeAt(runBody, model.EdgeWritesField, indexID, 23, "") {
		t.Fatalf("missing EdgeWritesField RunBody -> Index at line 23")
	}
	if !hasEdgeAt(runBody, model.EdgeReadsField, indexID, 24, "") {
		t.Fatalf("missing EdgeReadsField RunBody -> Index at line 24")
	}
	if !hasEdgeAt(runBody, model.EdgeWritesField, countID, 27, "") {
		t.Fatalf("missing EdgeWritesField RunBody -> Count at line 27")
	}
	if !hasEdgeAt(runBody, model.EdgeReadsField, countID, 28, "") {
		t.Fatalf("missing EdgeReadsField RunBody -> Count at line 28")
	}
	if !hasEdgeAt(runBody, model.EdgeWritesField, tagID, 32, "lit") {
		t.Fatalf("missing lit EdgeWritesField RunBody -> Tag at line 32")
	}
	if !hasEdgeAt(runBody, model.EdgeReadsField, tagID, 33, "") {
		t.Fatalf("missing EdgeReadsField RunBody -> Tag at line 33")
	}
	if !hasEdgeAt(runBody, model.EdgeWritesField, outputID, 34, "") {
		t.Fatalf("missing EdgeWritesField RunBody -> Output at line 34")
	}
	if !hasEdgeAt(runBody, model.EdgeReadsField, inputID, 34, "") {
		t.Fatalf("missing EdgeReadsField RunBody -> Input at line 34")
	}

	// (c) Blank package-level var _ declarations emitting EdgeUsesType / EdgeInstantiates / EdgeCalls.
	fooMod := "go:example.com/p2b/pkg/foo:"
	blank1 := fooMod + "_@pkg/foo/foo.go:_var:1"
	blank2 := fooMod + "_@pkg/foo/foo.go:_var:2"
	blank3 := fooMod + "_@pkg/foo/foo.go:_var:3"
	blank4 := fooMod + "_@pkg/foo/foo.go:_var:4"
	for _, id := range []string{blank1, blank2, blank3, blank4} {
		sym, ok := symByID[id]
		if !ok {
			t.Fatalf("missing blank var symbol %s", id)
		}
		if sym.Kind != "variable" || sym.LangKind != "Go Blank Variable" || sym.Name != "_" {
			t.Fatalf("unexpected blank var symbol metadata: %+v", sym)
		}
	}
	if !hasEdgeAt(blank1, model.EdgeUsesType, fooMod+"Iface", 23, "") {
		t.Fatalf("missing EdgeUsesType blank1 -> Iface at line 23")
	}
	if !hasEdgeAt(blank1, model.EdgeUsesType, fooMod+"Impl", 23, "") {
		t.Fatalf("missing EdgeUsesType blank1 -> Impl at line 23")
	}
	if !hasEdgeAt(blank2, model.EdgeUsesType, fooMod+"Iface", 24, "") {
		t.Fatalf("missing EdgeUsesType blank2 -> Iface at line 24")
	}
	if !hasEdgeAt(blank2, model.EdgeInstantiates, fooMod+"Impl", 24, "") {
		t.Fatalf("missing EdgeInstantiates blank2 -> Impl at line 24")
	}
	if !hasEdgeAt(blank3, model.EdgeUsesType, fooMod+"Helper", 25, "") {
		t.Fatalf("missing EdgeUsesType blank3 -> Helper at line 25")
	}
	if !hasEdgeAt(blank4, model.EdgeCalls, fooMod+"newHelper", 26, "") {
		t.Fatalf("missing EdgeCalls blank4 -> newHelper at line 26")
	}

	// (d) Self-recursive function and method calls emit EdgeCalls with exact call-site line.
	recurseSym := engMod + "Recurse"
	if !hasEdgeAt(recurseSym, model.EdgeCalls, recurseSym, 42, "") {
		t.Fatalf("missing self-recursive EdgeCalls Recurse -> Recurse at line 42")
	}
	getNodeSym := engMod + "(*Trie).getNode"
	if !hasEdgeAt(getNodeSym, model.EdgeCalls, getNodeSym, 51, "") {
		t.Fatalf("missing self-recursive EdgeCalls (*Trie).getNode -> (*Trie).getNode at line 51")
	}

	// (e) Selector chain inside select { case <-sub.f.headers: } emits EdgeReadsField + EdgeRecvsFrom.
	watchSym := engMod + "Watch"
	if !hasEdgeAt(watchSym, model.EdgeReadsField, engMod+"Sub.f", 65, "") {
		t.Fatalf("missing EdgeReadsField Watch -> Sub.f at line 65")
	}
	if !hasEdgeAt(watchSym, model.EdgeReadsField, engMod+"subInner.headers", 65, "") {
		t.Fatalf("missing EdgeReadsField Watch -> subInner.headers at line 65")
	}
	if !hasEdgeAt(watchSym, model.EdgeRecvsFrom, engMod+"subInner.headers", 65, "") {
		t.Fatalf("missing EdgeRecvsFrom Watch -> subInner.headers at line 65")
	}
}

func TestFrontend_EnrichSemantic_IncrementalCrossPkgAndSelfTypeAndGeneratedLayer(t *testing.T) {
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

	writeFile("go.mod", "module example.com/incparity\n\ngo 1.24\n")
	writeFile("pkg/clean/clean.go", `package clean

const DefaultLimit = 42

var GlobalHandler = Helper

type Node struct {
	Value int
	Next  *Node
}

func Helper() int {
	return DefaultLimit
}
`)
	writeFile("pkg/gen/gen_types.go", `// Code generated by testgen; DO NOT EDIT.

package gen

type GeneratedItem struct {
	ID int
}
`)
	writeFile("cmd/app/main.go", `package main

import (
	"example.com/incparity/pkg/clean"
	"example.com/incparity/pkg/gen"
)

func run() int {
	type localBox struct {
		X int
	}
	_ = localBox{X: 1}
	n := clean.Node{Value: clean.DefaultLimit}
	fn := clean.Helper
	_ = clean.GlobalHandler
	g := gen.GeneratedItem{ID: n.Value}
	return fn() + g.ID
}

func main() {
	_ = run()
}
`)

	scope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract scope: %v", err)
	}
	fe := NewFrontend()

	coldUnit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic cold: %v", err)
	}
	incUnit, err := fe.EnrichSemantic(ctx, scope, []string{"cmd/app/main.go"})
	if err != nil {
		t.Fatalf("EnrichSemantic incremental: %v", err)
	}

	hasEdge := func(edges []spi.EdgeSpec, src string, kind model.EdgeKindID, dst string, dispatch string) (spi.EdgeSpec, bool) {
		for _, e := range edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst && e.DispatchKind == dispatch {
				return e, true
			}
		}
		return spi.EdgeSpec{}, false
	}

	cleanMod := "go:example.com/incparity/pkg/clean:"
	genMod := "go:example.com/incparity/pkg/gen:"
	appMod := "go:example.com/incparity/cmd/app:"
	runSym := appMod + "run"

	// 1. Incremental build emits cross-package edges to unloaded clean packages.
	checks := []struct {
		kind     model.EdgeKindID
		dst      string
		dispatch string
		desc     string
	}{
		{model.EdgeInstantiates, cleanMod + "Node", "", "instantiates clean.Node"},
		{model.EdgeUsesType, cleanMod + "Node", "", "uses_type clean.Node"},
		{model.EdgeWritesField, cleanMod + "Node.Value", "lit", "writes_field|lit clean.Node.Value"},
		{model.EdgeReferences, cleanMod + "DefaultLimit", "", "references clean.DefaultLimit"},
		{model.EdgeReferences, cleanMod + "Helper", "func_value", "references|func_value clean.Helper"},
		{model.EdgeReferences, cleanMod + "GlobalHandler", "read", "references|read clean.GlobalHandler"},
		{model.EdgeInstantiates, genMod + "GeneratedItem", "", "instantiates gen.GeneratedItem"},
	}
	for _, c := range checks {
		if _, ok := hasEdge(incUnit.Edges, runSym, c.kind, c.dst, c.dispatch); !ok {
			t.Fatalf("incremental missing %s", c.desc)
		}
		if _, ok := hasEdge(coldUnit.Edges, runSym, c.kind, c.dst, c.dispatch); !ok {
			t.Fatalf("cold missing %s", c.desc)
		}
	}

	// Local unindexed struct field must NOT produce a spurious writes_field edge in either cold or incremental.
	if _, ok := hasEdge(incUnit.Edges, runSym, model.EdgeWritesField, appMod+"localBox.X", "lit"); ok {
		t.Fatalf("incremental emitted spurious writes_field edge to localBox.X")
	}
	if _, ok := hasEdge(coldUnit.Edges, runSym, model.EdgeWritesField, appMod+"localBox.X", "lit"); ok {
		t.Fatalf("cold emitted spurious writes_field edge to localBox.X")
	}

	// 2. Self-referential EdgeUsesType (type Node struct { Next *Node }).
	nodeSym := cleanMod + "Node"
	if _, ok := hasEdge(coldUnit.Edges, nodeSym, model.EdgeUsesType, nodeSym, ""); !ok {
		t.Fatalf("missing self-referential EdgeUsesType Node -> Node")
	}

	// 3. LayerGenerated <-> LayerProduction has IsCrossLayer=false in ExtractFast and EnrichSemantic.
	var genSrc []byte
	var genSF spi.ScopedFile
	for _, sf := range scope.Files {
		if sf.Path == "pkg/gen/gen_types.go" {
			genSF = sf
			genSrc, err = os.ReadFile(sf.AbsPath)
			if err != nil {
				t.Fatalf("read gen_types.go: %v", err)
			}
			break
		}
	}
	if genSF.Layer != model.LayerGenerated {
		t.Fatalf("gen_types.go layer = %q, want %q", genSF.Layer, model.LayerGenerated)
	}
	fastUnit, err := fe.ExtractFast(ctx, spi.ScopedFile{
		Path:     "pkg/gen/gen_helper.go",
		Language: "go",
		Package:  "example.com/incparity/pkg/gen",
		Layer:    model.LayerGenerated,
	}, []byte("package gen\nfunc f() { helper() }\nfunc helper() {}\n"))
	if err != nil {
		t.Fatalf("ExtractFast generated: %v", err)
	}
	if len(fastUnit.Edges) == 0 {
		t.Fatalf("expected fastUnit edge for generated file")
	}
	for _, e := range fastUnit.Edges {
		if e.IsCrossLayer {
			t.Fatalf("ExtractFast generated edge has IsCrossLayer=true: %+v", e)
		}
	}
	_ = genSrc

	edgeGen, ok := hasEdge(coldUnit.Edges, runSym, model.EdgeInstantiates, genMod+"GeneratedItem", "")
	if !ok {
		t.Fatalf("missing edge to GeneratedItem")
	}
	if edgeGen.IsCrossLayer {
		t.Fatalf("production -> generated edge has IsCrossLayer=true: %+v", edgeGen)
	}
}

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
	fe := NewFrontend()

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
