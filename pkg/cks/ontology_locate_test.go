package cks_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

const (
	ledgerSymbolID   = "go:example.com/ordersvc:PersistLedger"
	handleSymbolID   = "go:example.com/ordersvc:HandleOrder"
	ledgerConceptID  = "idempotent-order-ledger"
	ledgerQueryKO    = "주문 원장 멱등성 보호 구현 위치"
	ledgerQueryEN    = "idempotent order ledger guard"
	ledgerQueryMixed = "order 주문 원장 멱등성 보호"
	proposedOnlyKO   = "미검증 주문 분배"
)

// ledgerPackYAML anchors PersistLedger through a verified IMPLEMENTED_BY
// assertion with Korean and English terms. The proposed assertions (a decoy on
// HandleOrder for the same concept and a proposed-only concept) must never boost.
const ledgerPackYAML = `
pack_id: order-ledger-domain
version: "1.0.0"
concepts:
  - id: idempotent-order-ledger
    name: Idempotent Order Ledger
    kind: rule
    status: verified
    terms:
      - lang: ko
        value: 주문 원장 멱등성 보호
        preferred: true
      - lang: en
        value: idempotent order ledger guard
        preferred: true
      - lang: en
        value: PersistLedger
  - id: unreviewed-order-dispatch
    name: Unreviewed Order Dispatch
    kind: process
    status: proposed
    terms:
      - lang: ko
        value: 미검증 주문 분배
        preferred: true
evidence_spans:
  - id: ev-ledger
    kind: code
    path: order.go
    start_line: 27
    end_line: 32
assertions:
  - id: as-ledger-impl
    concept_id: idempotent-order-ledger
    symbol_id: go:example.com/ordersvc:PersistLedger
    predicate: IMPLEMENTED_BY
    confidence: 0.99
    evidence: PersistLedger writes one ledger entry per order id
    evidence_id: ev-ledger
    status: verified
  - id: as-ledger-decoy
    concept_id: idempotent-order-ledger
    symbol_id: go:example.com/ordersvc:HandleOrder
    predicate: IMPLEMENTED_BY
    confidence: 0.95
    status: proposed
  - id: as-dispatch-proposed
    concept_id: unreviewed-order-dispatch
    symbol_id: go:example.com/ordersvc:ProcessOrder
    predicate: IMPLEMENTED_BY
    confidence: 0.9
    status: proposed
`

func writeLedgerPack(t testing.TB) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "order-ledger.yaml")
	if err := os.WriteFile(path, []byte(ledgerPackYAML), 0o600); err != nil {
		t.Fatalf("write pack: %v", err)
	}
	return path
}

// buildSampleWorkspace builds the sample Go project and docs in hybrid mode so
// every mode can be opened over the same stores afterwards.
func buildSampleWorkspace(t testing.TB, bk testBackend) {
	t.Helper()
	ctx := context.Background()
	eng, err := cks.Open(ctx, bk.config(cks.ModeHybrid))
	if err != nil {
		t.Fatalf("Open hybrid: %v", err)
	}
	defer func() { _ = eng.Close() }()
	if _, err := eng.Build(ctx, cks.BuildOptions{SrcRoot: writeSampleGoProject(t), DocsRoot: writeSampleDocsDir(t)}); err != nil {
		t.Fatalf("Build hybrid: %v", err)
	}
	if err := ontology.SeedCoreConcepts(eng.OntologyStore()); err != nil {
		t.Fatalf("SeedCoreConcepts: %v", err)
	}
}

func openEngine(t testing.TB, cfg cks.Config) *cks.Engine {
	t.Helper()
	eng, err := cks.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open %s: %v", cfg.Mode, err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

// enginePair opens an engine with default (auto) ontology expansion and an
// otherwise identical one with expansion disabled.
func enginePair(t *testing.T, bk testBackend, mode cks.EngineMode) (auto, off *cks.Engine) {
	t.Helper()
	offCfg := bk.config(mode)
	offCfg.OntologyExpansion = cks.OntologyExpansionOff
	return openEngine(t, bk.config(mode)), openEngine(t, offCfg)
}

type locateCase struct {
	mode    cks.EngineMode
	locMode cks.LocateMode
	query   string
}

func (c locateCase) name() string {
	return string(c.mode) + "/" + string(c.locMode) + "/" + c.query
}

func allLocateCases(queries ...string) []locateCase {
	var cases []locateCase
	add := func(mode cks.EngineMode, locModes ...cks.LocateMode) {
		for _, lm := range locModes {
			for _, q := range queries {
				cases = append(cases, locateCase{mode: mode, locMode: lm, query: q})
			}
		}
	}
	add(cks.ModeHybrid, cks.LocateAuto, cks.LocateExact, cks.LocateFTS, cks.LocateSemantic, cks.LocateRegex)
	add(cks.ModeGraphOnly, cks.LocateAuto, cks.LocateExact, cks.LocateFTS, cks.LocateRegex)
	add(cks.ModeVectorOnly, cks.LocateAuto, cks.LocateFTS, cks.LocateSemantic)
	return cases
}

func hasOntologySection(t *testing.T, ckx1 string) (wire.Section, bool) {
	t.Helper()
	doc, err := wire.Decode(ckx1)
	if err != nil {
		t.Fatalf("wire.Decode: %v\n%s", err, ckx1)
	}
	for _, sec := range doc.Sections {
		if sec.Name == ontology.AnchorSectionName {
			return sec, true
		}
	}
	return wire.Section{}, false
}

func firstCoreID(t *testing.T, ckx1 string) string {
	t.Helper()
	doc, err := wire.Decode(ckx1)
	if err != nil {
		t.Fatalf("wire.Decode: %v\n%s", err, ckx1)
	}
	for _, sec := range doc.Sections {
		if sec.Name == "core" && len(sec.Rows) > 0 {
			return sec.Rows[0][0]
		}
	}
	return ""
}

func TestLocateOntology_EmptyStoreMatchesDisabled(t *testing.T) {
	runWithBackends(t, func(t *testing.T, bk testBackend) {
		ctx := context.Background()
		buildSampleWorkspace(t, bk)

		pairs := make(map[cks.EngineMode][2]*cks.Engine)
		for _, mode := range []cks.EngineMode{cks.ModeHybrid, cks.ModeGraphOnly, cks.ModeVectorOnly} {
			auto, off := enginePair(t, bk, mode)
			pairs[mode] = [2]*cks.Engine{auto, off}
		}

		for _, tc := range allLocateCases("ValidateOrder", "order ledger persistence", ledgerQueryKO, `PersistLedger\(`) {
			t.Run(tc.name(), func(t *testing.T) {
				req := cks.LocateRequest{Query: tc.query, Mode: tc.locMode}
				got, gotErr := pairs[tc.mode][0].Locate(ctx, req)
				want, wantErr := pairs[tc.mode][1].Locate(ctx, req)
				if (gotErr == nil) != (wantErr == nil) {
					t.Fatalf("error mismatch: auto=%v off=%v", gotErr, wantErr)
				}
				if gotErr != nil {
					return
				}
				if got.OntologyHits != nil {
					t.Fatalf("empty ontology produced hits: %+v", got.OntologyHits)
				}
				if got.CKX1 != want.CKX1 {
					t.Fatalf("CKX1 differs from expansion-off engine:\ngot:\n%s\nwant:\n%s", got.CKX1, want.CKX1)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("LocateResult differs from expansion-off engine:\ngot:  %+v\nwant: %+v", got, want)
				}
			})
		}
	})
}

type countingOntologyStore struct {
	spi.OntologyStore
	calls atomic.Int64
}

func (c *countingOntologyStore) ListAllTerms() ([]spi.OntologyTerm, error) {
	c.calls.Add(1)
	return c.OntologyStore.ListAllTerms()
}

func (c *countingOntologyStore) ListAssertions(status string, limit int) ([]spi.OntologyAssertion, error) {
	c.calls.Add(1)
	return c.OntologyStore.ListAssertions(status, limit)
}

func (c *countingOntologyStore) ListConcepts(kind string, limit int) ([]spi.OntologyConcept, error) {
	c.calls.Add(1)
	return c.OntologyStore.ListConcepts(kind, limit)
}

func (c *countingOntologyStore) FindTerms(q string) ([]spi.OntologyTerm, error) {
	c.calls.Add(1)
	return c.OntologyStore.FindTerms(q)
}

func (c *countingOntologyStore) GetEvidenceSpan(id string) (spi.OntologyEvidenceSpan, bool, error) {
	c.calls.Add(1)
	return c.OntologyStore.GetEvidenceSpan(id)
}

// memoryWorkspace builds the sample project into a memory store and returns a
// config factory over it whose ontology store counts every read.
func memoryWorkspace(t testing.TB) (func(cks.EngineMode) cks.Config, *countingOntologyStore) {
	t.Helper()
	mem := memory.New()
	counter := &countingOntologyStore{OntologyStore: mem.Ontology()}
	config := func(mode cks.EngineMode) cks.Config {
		cfg := cks.Config{Mode: mode, GraphStore: mem.Graph(), GovernanceStore: mem.Governance(), OntologyStore: counter}
		if mode != cks.ModeGraphOnly {
			cfg.VectorStore = mem.Vector()
		}
		return cfg
	}
	buildSampleWorkspace(t, testBackend{name: "memory", config: config})
	return config, counter
}

func TestLocateOntology_EmptyStoreFastPathMakesNoStoreCalls(t *testing.T) {
	ctx := context.Background()
	config, counter := memoryWorkspace(t)
	eng := openEngine(t, config(cks.ModeHybrid))

	before := counter.calls.Load()
	if _, err := eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryKO}); err != nil {
		t.Fatalf("first Locate: %v", err)
	}
	// Core 20 concepts have no terms, so the probe is a single ListAllTerms.
	if got := counter.calls.Load() - before; got != 1 {
		t.Fatalf("first Locate made %d ontology store calls, want 1 probe", got)
	}
	afterProbe := counter.calls.Load()
	for i := range 50 {
		for _, lm := range []cks.LocateMode{cks.LocateAuto, cks.LocateFTS, cks.LocateSemantic} {
			res, err := eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryMixed, Mode: lm})
			if err != nil {
				t.Fatalf("Locate %d/%s: %v", i, lm, err)
			}
			if len(res.OntologyHits) != 0 {
				t.Fatalf("Locate %d/%s produced ontology hits on an empty store", i, lm)
			}
		}
	}
	if got := counter.calls.Load(); got != afterProbe {
		t.Fatalf("fast path made %d ontology store calls after the probe, want 0", got-afterProbe)
	}
}

func TestLocateOntology_DomainPackAnchorsHit1(t *testing.T) {
	type expect int
	const (
		expectSymbols expect = iota
		expectVectors
	)
	cases := []struct {
		name        string
		mode        cks.EngineMode
		locMode     cks.LocateMode
		query       string
		list        expect
		wantTerm    string
		baselineHit bool // whether the expansion-off engine already has Hit@1
	}{
		{name: "hybrid auto korean", mode: cks.ModeHybrid, locMode: cks.LocateAuto, query: ledgerQueryKO, list: expectSymbols, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "hybrid fts mixed", mode: cks.ModeHybrid, locMode: cks.LocateFTS, query: ledgerQueryMixed, list: expectSymbols, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "hybrid exact miss korean", mode: cks.ModeHybrid, locMode: cks.LocateExact, query: ledgerQueryKO, list: expectSymbols, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "hybrid semantic korean", mode: cks.ModeHybrid, locMode: cks.LocateSemantic, query: ledgerQueryKO, list: expectVectors, wantTerm: "ko:주문 원장 멱등성 보호", baselineHit: true},
		{name: "hybrid semantic mixed", mode: cks.ModeHybrid, locMode: cks.LocateSemantic, query: ledgerQueryMixed, list: expectVectors, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "graph auto english", mode: cks.ModeGraphOnly, locMode: cks.LocateAuto, query: ledgerQueryEN, list: expectSymbols, wantTerm: "en:idempotent order ledger guard", baselineHit: true},
		{name: "graph auto mixed", mode: cks.ModeGraphOnly, locMode: cks.LocateAuto, query: ledgerQueryMixed, list: expectSymbols, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "graph fts korean", mode: cks.ModeGraphOnly, locMode: cks.LocateFTS, query: ledgerQueryKO, list: expectSymbols, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "graph fts identifier term", mode: cks.ModeGraphOnly, locMode: cks.LocateFTS, query: "PersistLedger", list: expectSymbols, wantTerm: "en:PersistLedger", baselineHit: true},
		{name: "vector auto korean", mode: cks.ModeVectorOnly, locMode: cks.LocateAuto, query: ledgerQueryKO, list: expectVectors, wantTerm: "ko:주문 원장 멱등성 보호", baselineHit: true},
		{name: "vector auto mixed", mode: cks.ModeVectorOnly, locMode: cks.LocateAuto, query: ledgerQueryMixed, list: expectVectors, wantTerm: "ko:주문 원장 멱등성 보호"},
		{name: "vector fts mixed", mode: cks.ModeVectorOnly, locMode: cks.LocateFTS, query: ledgerQueryMixed, list: expectVectors, wantTerm: "ko:주문 원장 멱등성 보호"},
	}

	runWithBackends(t, func(t *testing.T, bk testBackend) {
		ctx := context.Background()
		buildSampleWorkspace(t, bk)
		loader := openEngine(t, bk.config(cks.ModeHybrid))
		if _, err := loader.LoadOntologyPackWithOptions(ctx, writeLedgerPack(t), ontology.PackLoadOptions{TrustPack: true}); err != nil {
			t.Fatalf("LoadOntologyPackWithOptions: %v", err)
		}

		pairs := make(map[cks.EngineMode][2]*cks.Engine)
		for _, mode := range []cks.EngineMode{cks.ModeHybrid, cks.ModeGraphOnly, cks.ModeVectorOnly} {
			auto, off := enginePair(t, bk, mode)
			pairs[mode] = [2]*cks.Engine{auto, off}
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := cks.LocateRequest{Query: tc.query, Mode: tc.locMode}
				res, err := pairs[tc.mode][0].Locate(ctx, req)
				if err != nil {
					t.Fatalf("Locate: %v", err)
				}
				base, err := pairs[tc.mode][1].Locate(ctx, req)
				if err != nil {
					t.Fatalf("Locate (expansion off): %v", err)
				}

				wantFirst := ledgerSymbolID
				top, baseTop := "", ""
				switch tc.list {
				case expectSymbols:
					if len(res.Symbols) > 0 {
						top = res.Symbols[0].SymbolID
					}
					if len(base.Symbols) > 0 {
						baseTop = base.Symbols[0].SymbolID
					}
				case expectVectors:
					wantFirst = "code:" + ledgerSymbolID
					if len(res.VectorHits) > 0 {
						top = res.VectorHits[0].Chunk.ChunkID
					}
					if len(base.VectorHits) > 0 {
						baseTop = base.VectorHits[0].Chunk.ChunkID
					}
				}
				if top != wantFirst {
					t.Fatalf("Hit@1 = %q, want %q (symbols=%d vectors=%d)", top, wantFirst, len(res.Symbols), len(res.VectorHits))
				}
				if got := firstCoreID(t, res.CKX1); got != wantFirst {
					t.Fatalf("CKX1 first core row = %q, want %q\n%s", got, wantFirst, res.CKX1)
				}
				if (baseTop == wantFirst) != tc.baselineHit {
					t.Fatalf("expansion-off Hit@1 = %q, baselineHit=%v", baseTop, tc.baselineHit)
				}

				if len(res.OntologyHits) == 0 {
					t.Fatal("expected OntologyHits")
				}
				h := res.OntologyHits[0]
				if h.ConceptID != ledgerConceptID || h.Relation != ontology.PredicateImplementedBy ||
					h.Target != ledgerSymbolID || h.Term != tc.wantTerm || !strings.Contains(h.Evidence, "order.go:27-32") {
					t.Fatalf("unexpected OntologyHits[0]: %+v", h)
				}
				for _, hit := range res.OntologyHits {
					if hit.Target == handleSymbolID {
						t.Fatalf("proposed assertion leaked into OntologyHits: %+v", hit)
					}
				}
				sec, ok := hasOntologySection(t, res.CKX1)
				if !ok {
					t.Fatalf("missing ontology section in CKX1:\n%s", res.CKX1)
				}
				if len(sec.Rows) != len(res.OntologyHits) || sec.Rows[0][0] != ledgerConceptID || sec.Rows[0][3] != ledgerSymbolID {
					t.Fatalf("unexpected ontology section rows: %v", sec.Rows)
				}
				if _, ok := hasOntologySection(t, base.CKX1); ok || base.OntologyHits != nil {
					t.Fatal("expansion-off engine emitted ontology output")
				}
			})
		}

		gated := []struct {
			name string
			mode cks.EngineMode
			req  cks.LocateRequest
		}{
			{name: "regex never expands", mode: cks.ModeHybrid, req: cks.LocateRequest{Query: `PersistLedger\(`, Mode: cks.LocateRegex}},
			{name: "exact match suppresses expansion", mode: cks.ModeHybrid, req: cks.LocateRequest{Query: "PersistLedger", Mode: cks.LocateExact}},
			{name: "auto exact match suppresses expansion", mode: cks.ModeGraphOnly, req: cks.LocateRequest{Query: "PersistLedger"}},
			{name: "proposed-only concept", mode: cks.ModeHybrid, req: cks.LocateRequest{Query: proposedOnlyKO}},
			{name: "proposed-only concept vector", mode: cks.ModeVectorOnly, req: cks.LocateRequest{Query: proposedOnlyKO}},
		}
		for _, tc := range gated {
			t.Run(tc.name, func(t *testing.T) {
				got, err := pairs[tc.mode][0].Locate(ctx, tc.req)
				if err != nil {
					t.Fatalf("Locate: %v", err)
				}
				want, err := pairs[tc.mode][1].Locate(ctx, tc.req)
				if err != nil {
					t.Fatalf("Locate (expansion off): %v", err)
				}
				if got.OntologyHits != nil {
					t.Fatalf("unexpected OntologyHits: %+v", got.OntologyHits)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("result differs from expansion-off engine:\ngot:\n%s\nwant:\n%s", got.CKX1, want.CKX1)
				}
			})
		}
	})
}

func TestLocateOntology_CacheInvalidation(t *testing.T) {
	ctx := context.Background()
	config, counter := memoryWorkspace(t)
	eng := openEngine(t, config(cks.ModeHybrid))

	// Empty store: the probe caches "no domain data" and later queries skip the store.
	res, err := eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryKO})
	if err != nil {
		t.Fatalf("Locate before pack: %v", err)
	}
	if len(res.OntologyHits) != 0 {
		t.Fatalf("hits before pack: %+v", res.OntologyHits)
	}
	cached := counter.calls.Load()
	if _, err := eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryKO}); err != nil {
		t.Fatalf("Locate cached: %v", err)
	}
	if counter.calls.Load() != cached {
		t.Fatal("cached empty state still queried the ontology store")
	}

	// LoadOntologyPack (untrusted default) downgrades verified claims so it does not anchor yet.
	if rep, err := eng.LoadOntologyPack(writeLedgerPack(t)); err != nil || rep.DowngradedVerified == 0 {
		t.Fatalf("LoadOntologyPack(untrusted): rep=%+v err=%v", rep, err)
	}
	res, err = eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryKO})
	if err != nil {
		t.Fatalf("Locate after untrusted pack: %v", err)
	}
	if len(res.OntologyHits) != 0 {
		t.Fatalf("untrusted LoadOntologyPack surfaced verified hits: %+v", res.OntologyHits)
	}

	// LoadOntologyPackWithOptions(TrustPack: true) invalidates the cache, so the next Locate expands.
	if _, err := eng.LoadOntologyPackWithOptions(ctx, writeLedgerPack(t), ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("LoadOntologyPackWithOptions: %v", err)
	}
	res, err = eng.Locate(ctx, cks.LocateRequest{Query: ledgerQueryKO})
	if err != nil {
		t.Fatalf("Locate after pack: %v", err)
	}
	if len(res.OntologyHits) == 0 || len(res.Symbols) == 0 || res.Symbols[0].SymbolID != ledgerSymbolID {
		t.Fatalf("after LoadOntologyPack want Hit@1 %q with hits, got symbols=%v hits=%+v", ledgerSymbolID, res.Symbols, res.OntologyHits)
	}

	// A write that bypasses the Engine stays invisible until RefreshOntology.
	extra := &ontology.Pack{
		PackID: "order-handle-domain", Version: "1.0.0",
		Concepts: []ontology.Concept{{
			ID: "order-intake", Name: "Order Intake", Kind: "process", Status: ontology.StatusVerified,
			Terms: []ontology.Term{{Lang: "ko", Value: "주문 접수 진입점", Preferred: true}},
		}},
		Assertions: []ontology.Assertion{{
			ID: "as-intake-impl", ConceptID: "order-intake", SymbolID: handleSymbolID,
			Predicate: ontology.PredicateImplementedBy, Confidence: 1, Status: ontology.StatusVerified,
		}},
	}
	if _, err := ontology.MergePackWithOptions(ctx, eng.OntologyStore(), extra, ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("MergePackWithOptions: %v", err)
	}
	const intakeQuery = "주문 접수 진입점"
	res, err = eng.Locate(ctx, cks.LocateRequest{Query: intakeQuery})
	if err != nil {
		t.Fatalf("Locate before refresh: %v", err)
	}
	if len(res.OntologyHits) != 0 {
		t.Fatalf("external write visible before RefreshOntology: %+v", res.OntologyHits)
	}
	if err := eng.RefreshOntology(ctx); err != nil {
		t.Fatalf("RefreshOntology: %v", err)
	}
	res, err = eng.Locate(ctx, cks.LocateRequest{Query: intakeQuery})
	if err != nil {
		t.Fatalf("Locate after refresh: %v", err)
	}
	if len(res.OntologyHits) == 0 || len(res.Symbols) == 0 || res.Symbols[0].SymbolID != handleSymbolID {
		t.Fatalf("after RefreshOntology want Hit@1 %q, got symbols=%v hits=%+v", handleSymbolID, res.Symbols, res.OntologyHits)
	}
}

func TestOpen_OntologyExpansionConfig(t *testing.T) {
	cases := []struct {
		raw     cks.OntologyExpansion
		wantErr bool
	}{
		{raw: cks.OntologyExpansionAuto},
		{raw: "auto"},
		{raw: " AUTO "},
		{raw: cks.OntologyExpansionOff},
		{raw: "OFF"},
		{raw: "on", wantErr: true},
		{raw: "disabled", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(string(tc.raw), func(t *testing.T) {
			mem := memory.New()
			eng, err := cks.Open(context.Background(), cks.Config{
				Mode: cks.ModeGraphOnly, GraphStore: mem.Graph(), OntologyStore: mem.Ontology(),
				OntologyExpansion: tc.raw,
			})
			if tc.wantErr {
				if err == nil {
					_ = eng.Close()
					t.Fatalf("Open(OntologyExpansion=%q): expected error", tc.raw)
				}
				if !strings.Contains(err.Error(), "auto") || !strings.Contains(err.Error(), "off") {
					t.Fatalf("error %q does not list supported values", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Open(OntologyExpansion=%q): %v", tc.raw, err)
			}
			_ = eng.Close()
		})
	}
}

// TestLocateOntology_WarmOverheadSLA checks TS-28C: warm ontology expansion
// adds at most ontologyWarmOverheadSLA to the median Locate latency.
func TestLocateOntology_WarmOverheadSLA(t *testing.T) {
	runWithBackends(t, func(t *testing.T, bk testBackend) {
		ctx := context.Background()
		buildSampleWorkspace(t, bk)
		loader := openEngine(t, bk.config(cks.ModeHybrid))
		if _, err := loader.LoadOntologyPackWithOptions(ctx, writeLedgerPack(t), ontology.PackLoadOptions{TrustPack: true}); err != nil {
			t.Fatalf("LoadOntologyPackWithOptions: %v", err)
		}
		auto, off := enginePair(t, bk, cks.ModeHybrid)

		req := cks.LocateRequest{Query: ledgerQueryKO}
		for _, eng := range []*cks.Engine{auto, off} {
			if _, err := eng.Locate(ctx, req); err != nil { // warm caches
				t.Fatalf("warm Locate: %v", err)
			}
		}
		const runs = 31
		autoDur := make([]time.Duration, 0, runs)
		offDur := make([]time.Duration, 0, runs)
		for range runs {
			start := time.Now()
			res, err := auto.Locate(ctx, req)
			autoDur = append(autoDur, time.Since(start))
			if err != nil || len(res.OntologyHits) == 0 {
				t.Fatalf("auto Locate: hits=%d err=%v", len(res.OntologyHits), err)
			}
			start = time.Now()
			if _, err := off.Locate(ctx, req); err != nil {
				t.Fatalf("off Locate: %v", err)
			}
			offDur = append(offDur, time.Since(start))
		}
		slices.Sort(autoDur)
		slices.Sort(offDur)
		overhead := autoDur[runs/2] - offDur[runs/2]
		t.Logf("%s: Locate p50 with ontology=%v without=%v overhead=%v", bk.name, autoDur[runs/2], offDur[runs/2], overhead)
		if overhead > ontologyWarmOverheadSLA {
			t.Fatalf("TS-28C: warm ontology overhead p50 %v exceeds %v", overhead, ontologyWarmOverheadSLA)
		}
	})
}

func benchmarkLocate(b *testing.B, eng *cks.Engine, req cks.LocateRequest) {
	b.Helper()
	ctx := context.Background()
	if _, err := eng.Locate(ctx, req); err != nil {
		b.Fatalf("warm Locate: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := eng.Locate(ctx, req); err != nil {
			b.Fatalf("Locate: %v", err)
		}
	}
}

func benchmarkEngines(b *testing.B, withPack bool) (auto, off *cks.Engine) {
	b.Helper()
	config, _ := memoryWorkspace(b)
	if withPack {
		loader := openEngine(b, config(cks.ModeHybrid))
		if _, err := loader.LoadOntologyPackWithOptions(context.Background(), writeLedgerPack(b), ontology.PackLoadOptions{TrustPack: true}); err != nil {
			b.Fatalf("LoadOntologyPackWithOptions: %v", err)
		}
	}
	offCfg := config(cks.ModeHybrid)
	offCfg.OntologyExpansion = cks.OntologyExpansionOff
	return openEngine(b, config(cks.ModeHybrid)), openEngine(b, offCfg)
}

// BenchmarkLocate_EmptyOntology compares Locate with expansion on and off over
// a store holding only the Core 20 concepts; the difference is the fast-path cost.
func BenchmarkLocate_EmptyOntology(b *testing.B) {
	auto, off := benchmarkEngines(b, false)
	req := cks.LocateRequest{Query: ledgerQueryMixed, Mode: cks.LocateFTS}
	b.Run("expansion=auto", func(b *testing.B) { benchmarkLocate(b, auto, req) })
	b.Run("expansion=off", func(b *testing.B) { benchmarkLocate(b, off, req) })
}

// BenchmarkLocate_OntologyWarm measures Locate with a loaded domain pack and a
// warm resolver against the same query with expansion off.
func BenchmarkLocate_OntologyWarm(b *testing.B) {
	auto, off := benchmarkEngines(b, true)
	req := cks.LocateRequest{Query: ledgerQueryMixed, Mode: cks.LocateFTS}
	b.Run("expansion=auto", func(b *testing.B) { benchmarkLocate(b, auto, req) })
	b.Run("expansion=off", func(b *testing.B) { benchmarkLocate(b, off, req) })
}
