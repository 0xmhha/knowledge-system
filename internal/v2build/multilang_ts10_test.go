package v2build_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
	"github.com/0xmhha/knowledge-system/pkg/frontend/toolchain"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// TestHelperTS12MockLSPProcess acts as a lightweight real subprocess mock LSP
// server (spawning a sleeping grandchild in the same PGID) for TS-12 pool tests.
func TestHelperTS12MockLSPProcess(t *testing.T) {
	var isHelper, isGrandchild bool
	var pidDir string
	for _, arg := range os.Args {
		switch {
		case arg == "--ts12-lsp-helper":
			isHelper = true
		case arg == "--ts12-grandchild-sleep":
			isGrandchild = true
		case strings.HasPrefix(arg, "--ts12-pid-dir="):
			pidDir = strings.TrimPrefix(arg, "--ts12-pid-dir=")
		case arg == "--version" && isHelper:
			fmt.Println("ts12-mock-lsp 0.0.0")
			os.Exit(0)
		}
	}
	if isGrandchild {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	if !isHelper {
		return
	}

	writePID := func(name string, pid int) {
		if pidDir == "" || pid <= 0 {
			return
		}
		tmp := filepath.Join(pidDir, name+".tmp")
		dst := filepath.Join(pidDir, name)
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)+"\n"), 0o644); err == nil {
			_ = os.Rename(tmp, dst)
		}
	}

	leaderPID := os.Getpid()
	writePID(fmt.Sprintf("leader-%d.txt", leaderPID), leaderPID)

	if selfExe, err := os.Executable(); err == nil {
		grand := exec.Command(selfExe, "-test.run=^TestHelperTS12MockLSPProcess$", "--", "--ts12-grandchild-sleep")
		if err := grand.Start(); err == nil && grand.Process != nil {
			writePID(fmt.Sprintf("grandchild-%d-%d.txt", leaderPID, grand.Process.Pid), grand.Process.Pid)
		}
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := lspbridge.ReadFrame(br)
		if err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}

		var reply any
		switch msg.Method {
		case "initialize":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"capabilities": map[string]any{
						"documentSymbolProvider": true,
					},
					"serverInfo": map[string]any{
						"name":    "ts12-mock-lsp",
						"version": "1.0.0",
					},
				},
			}
		case "textDocument/documentSymbol":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  []any{},
			}
		case "shutdown":
			raw, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  nil,
			})
			_, _ = os.Stdout.Write(lspbridge.EncodeFrame(raw))
			// Exit immediately (<750ms) so TS-12 exercises unconditional PGID kill of the grandchild.
			os.Exit(0)
		case "exit":
			os.Exit(0)
		}

		if reply != nil {
			raw, _ := json.Marshal(reply)
			if _, err := os.Stdout.Write(lspbridge.EncodeFrame(raw)); err != nil {
				os.Exit(0)
			}
		}
	}
}

func TestTS10_EightLanguageLinkerFidelityMatrix(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	// 1. Go
	writeTestFile(t, root, "go.mod", "module example.com/ts10matrix\n\ngo 1.25\n")
	writeTestFile(t, root, "pkg/billing/calc.go", `package billing

func ApplyDiscount(amount int) int {
	if amount <= 10 {
		return amount
	}
	return amount - 5
}

func CalculateFee(amount int) int {
	return ApplyDiscount(amount) + 1
}
`)

	// 2. Python (C3 MRO & inheritance)
	writeTestFile(t, root, "services/py/mro.py", `class BaseProcessor:
    def validate(self, item):
        return bool(item)


class AuditMixin(BaseProcessor):
    def record(self, item):
        return self.validate(item)


class BillingProcessor(AuditMixin, BaseProcessor):
    def process(self, item):
        return self.record(item)
`)

	// 3. JavaScript (.js CommonJS require/module.exports + .mjs ESM)
	writeTestFile(t, root, "web/legacy/cjs_math.js", `function addFee(a, b) {
  return a + b;
}

module.exports = { addFee };
`)
	writeTestFile(t, root, "web/legacy/cjs_app.js", `const { addFee } = require("./cjs_math");

function computeBill(x) {
  return addFee(x, 10);
}

module.exports = computeBill;
`)
	writeTestFile(t, root, "web/legacy/esm_fmt.mjs", `export function formatCurrency(n) {
  return "$" + n;
}
`)
	writeTestFile(t, root, "web/legacy/esm_main.mjs", `import { formatCurrency } from "./esm_fmt.mjs";

export function renderInvoice(n) {
  return formatCurrency(n);
}
`)

	// 4. TypeScript (.ts/.tsx barrel re-export + interface impl)
	writeTestFile(t, root, "web/ts/types.ts", `export interface Settlement {
  settle(id: string): boolean;
}
`)
	writeTestFile(t, root, "web/ts/impl.ts", `import { Settlement } from "./types";

export class LedgerSettlement implements Settlement {
  settle(id: string): boolean {
    return id !== "";
  }
}
`)
	writeTestFile(t, root, "web/ts/index.ts", `export { LedgerSettlement } from "./impl";
`)
	writeTestFile(t, root, "web/ts/app.tsx", `import { LedgerSettlement } from "./index";

export function runSettlement(id: string): boolean {
  const s = new LedgerSettlement();
  return s.settle(id);
}
`)

	// 5. Java (overloads + interface impl)
	writeTestFile(t, root, "jvm/src/PayGateway.java", `package com.acme;

public interface PayGateway {
    boolean charge(String id);
}
`)
	writeTestFile(t, root, "jvm/src/CardGateway.java", `package com.acme;

public class CardGateway implements PayGateway {
    public boolean verify(String id) {
        return id != null;
    }

    public boolean verify(int code) {
        return code > 0;
    }

    @Override
    public boolean charge(String id) {
        return verify(id);
    }
}
`)

	// 6. C (static TU isolation + header/impl cross-file call)
	writeTestFile(t, root, "native/c/hash.h", `int fast_digest(int v);
`)
	writeTestFile(t, root, "native/c/hash.c", `#include "hash.h"

static int helper_mix(int v) {
    return v ^ 0x55;
}

int fast_digest(int v) {
    return helper_mix(v);
}
`)
	writeTestFile(t, root, "native/c/sign.c", `#include "hash.h"

static int helper_mix(int v) {
    return v + 7;
}

int sign_payload(int v) {
    return helper_mix(fast_digest(v));
}
`)

	// 7. C++ (class/virtual method dispatch)
	writeTestFile(t, root, "native/cpp/engine.hpp", `namespace core {

class Verifier {
public:
    virtual int check(int x);
};

class FastVerifier : public Verifier {
public:
    int check(int x) override;
    int run(int x);
};

}
`)
	writeTestFile(t, root, "native/cpp/engine.cpp", `#include "engine.hpp"

namespace core {

int Verifier::check(int x) {
    return x;
}

int FastVerifier::check(int x) {
    return x + 1;
}

int FastVerifier::run(int x) {
    return check(x);
}

}
`)

	// 8. Rust (trait impl + mod calls)
	writeTestFile(t, root, "Cargo.toml", "[package]\nname = \"ts10_core\"\nversion = \"0.1.0\"\n")
	writeTestFile(t, root, "src/traits.rs", `pub trait Hasher {
    fn hash_val(&self, v: i32) -> i32;
}
`)
	writeTestFile(t, root, "src/lib.rs", `mod traits;
use traits::Hasher;

pub struct ShaHasher;

pub fn mix_bits(v: i32) -> i32 {
    v + 1
}

impl Hasher for ShaHasher {
    fn hash_val(&self, v: i32) -> i32 {
        mix_bits(v)
    }
}
`)

	dbPath := filepath.Join(t.TempDir(), "ts10_matrix.db")
	res, err := v2build.Run(ctx, v2build.Options{
		SrcRoot: root,
		DBPath:  dbPath,
		Mode:    v2build.ModeGraph,
	})
	if err != nil {
		t.Fatalf("v2build.Run(ts10): %v", err)
	}
	if res.BuildReport.SymbolsWritten == 0 || res.BuildReport.EdgesWritten == 0 {
		t.Fatalf("unexpected empty build report: %+v", res.BuildReport)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, err := st.ActiveViewGen()
	if err != nil || gen <= 0 {
		t.Fatalf("ActiveViewGen = (%d, %v), want > 0", gen, err)
	}

	// 1. Verify ALL 8 distinct Language values exist in SQLite and js != ts.
	langCounts := make(map[string]int)
	rows, err := st.DB().Query(`
		SELECT s.symbol_id, s.language, COALESCE(fb.file_path, ''), s.layer
		FROM symbols s
		LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?
	`, gen)
	if err != nil {
		t.Fatalf("query symbols: %v", err)
	}
	for rows.Next() {
		var symID, lang, filePath, layer string
		if err := rows.Scan(&symID, &lang, &filePath, &layer); err != nil {
			_ = rows.Close()
			t.Fatalf("scan symbol: %v", err)
		}
		langCounts[lang]++
		if filePath != "" {
			ext := strings.ToLower(filepath.Ext(filePath))
			switch ext {
			case ".js", ".mjs", ".cjs", ".jsx":
				if lang != identity.LangJS {
					t.Errorf("JS file %s symbol %s tagged as %q, want %q", filePath, symID, lang, identity.LangJS)
				}
				if !strings.HasPrefix(symID, "js:") {
					t.Errorf("JS file %s symbol %s missing js: prefix", filePath, symID)
				}
			case ".ts", ".tsx", ".mts", ".cts":
				if lang != identity.LangTS {
					t.Errorf("TS file %s symbol %s tagged as %q, want %q", filePath, symID, lang, identity.LangTS)
				}
				if !strings.HasPrefix(symID, "ts:") {
					t.Errorf("TS file %s symbol %s missing ts: prefix", filePath, symID)
				}
			}
		}
	}
	_ = rows.Close()

	expectedLangs := []string{"go", "py", "js", "ts", "java", "c", "cpp", "rs"}
	for _, l := range expectedLangs {
		if langCounts[l] == 0 {
			t.Fatalf("missing symbols for language %q in SQLite; counts=%v", l, langCounts)
		}
	}

	// Verify C static TU isolation: two distinct symbols for helper_mix under c:tu:...
	var staticMixIDs []string
	staticRows, err := st.DB().Query(`SELECT symbol_id FROM symbols WHERE view_gen = ? AND language = 'c' AND simple_name = 'helper_mix'`, gen)
	if err != nil {
		t.Fatalf("query c static symbols: %v", err)
	}
	for staticRows.Next() {
		var id string
		if err := staticRows.Scan(&id); err != nil {
			_ = staticRows.Close()
			t.Fatalf("scan c static: %v", err)
		}
		staticMixIDs = append(staticMixIDs, id)
	}
	_ = staticRows.Close()
	if len(staticMixIDs) != 2 {
		t.Fatalf("expected 2 TU-isolated static helper_mix symbols in C, got %d: %v", len(staticMixIDs), staticMixIDs)
	}

	// 2. Inspect ALL edges in SQLite, verify honest ProvenanceTier (> 0), and evaluate per-language Recall/Precision.
	type dbEdge struct {
		srcID string
		srcLg string
		kind  model.EdgeKindID
		dstID string
		dstLg string
		prov  model.ProvenanceTier
	}
	edgeRows, err := st.DB().Query(`
		SELECT s1.symbol_id, s1.language, e.kind_id, s2.symbol_id, s2.language, e.provenance
		FROM edges e
		JOIN symbols s1 ON s1.view_gen = e.view_gen AND s1.sym_pk = e.src_pk
		JOIN symbols s2 ON s2.view_gen = e.view_gen AND s2.sym_pk = e.dst_pk
		WHERE e.view_gen = ?
	`, gen)
	if err != nil {
		t.Fatalf("query edges: %v", err)
	}
	var allEdges []dbEdge
	for edgeRows.Next() {
		var e dbEdge
		var k, p int
		if err := edgeRows.Scan(&e.srcID, &e.srcLg, &k, &e.dstID, &e.dstLg, &p); err != nil {
			_ = edgeRows.Close()
			t.Fatalf("scan edge: %v", err)
		}
		e.kind = model.EdgeKindID(k)
		e.prov = model.ProvenanceTier(p)
		if e.prov <= 0 {
			t.Errorf("dishonest zero provenance on edge %s -[%s]-> %s", e.srcID, e.kind.String(), e.dstID)
		}
		allEdges = append(allEdges, e)
	}
	_ = edgeRows.Close()

	type expectedEdge struct {
		lang string
		kind model.EdgeKindID
		src  string
		dst  string
	}
	truthMatrix := []expectedEdge{
		// Go
		{lang: "go", kind: model.EdgeCalls, src: "go:example.com/ts10matrix/pkg/billing:CalculateFee", dst: "go:example.com/ts10matrix/pkg/billing:ApplyDiscount"},
		// Python (C3 MRO inheritance + calls)
		{lang: "py", kind: model.EdgeExtends, src: "py:services.py.mro:AuditMixin", dst: "py:services.py.mro:BaseProcessor"},
		{lang: "py", kind: model.EdgeExtends, src: "py:services.py.mro:BillingProcessor", dst: "py:services.py.mro:AuditMixin"},
		{lang: "py", kind: model.EdgeExtends, src: "py:services.py.mro:BillingProcessor", dst: "py:services.py.mro:BaseProcessor"},
		{lang: "py", kind: model.EdgeCalls, src: "py:services.py.mro:AuditMixin.record", dst: "py:services.py.mro:BaseProcessor.validate"},
		{lang: "py", kind: model.EdgeCalls, src: "py:services.py.mro:BillingProcessor.process", dst: "py:services.py.mro:AuditMixin.record"},
		// JavaScript (CommonJS require/module.exports + ESM)
		{lang: "js", kind: model.EdgeCalls, src: "js:web/legacy/cjs_app.js:computeBill", dst: "js:web/legacy/cjs_math.js:addFee"},
		{lang: "js", kind: model.EdgeCalls, src: "js:web/legacy/esm_main.mjs:renderInvoice", dst: "js:web/legacy/esm_fmt.mjs:formatCurrency"},
		// TypeScript (barrel re-export + interface impl + call)
		{lang: "ts", kind: model.EdgeImplements, src: "ts:web/ts/impl.ts:LedgerSettlement", dst: "ts:web/ts/types.ts:Settlement"},
		{lang: "ts", kind: model.EdgeExports, src: "ts:web/ts/index.ts:<module>", dst: "ts:web/ts/impl.ts:LedgerSettlement"},
		{lang: "ts", kind: model.EdgeCalls, src: "ts:web/ts/app.tsx:runSettlement", dst: "ts:web/ts/impl.ts:LedgerSettlement.settle"},
		// Java (overloads + interface impl)
		{lang: "java", kind: model.EdgeImplements, src: "java:com.acme:CardGateway", dst: "java:com.acme:PayGateway"},
		{lang: "java", kind: model.EdgeCalls, src: "java:com.acme.CardGateway:charge#(java.lang.String)", dst: "java:com.acme.CardGateway:verify#(java.lang.String)"},
		// C (static TU isolation + cross-file call)
		{lang: "c", kind: model.EdgeCalls, src: "c:extern:fast_digest", dst: "c:tu:native/c/hash.c:helper_mix"},
		{lang: "c", kind: model.EdgeCalls, src: "c:extern:sign_payload", dst: "c:tu:native/c/sign.c:helper_mix"},
		{lang: "c", kind: model.EdgeCalls, src: "c:extern:sign_payload", dst: "c:extern:fast_digest"},
		// C++ (inheritance + method dispatch)
		{lang: "cpp", kind: model.EdgeExtends, src: "cpp:core::FastVerifier", dst: "cpp:core::Verifier"},
		{lang: "cpp", kind: model.EdgeCalls, src: "cpp:core::FastVerifier::run#(int)", dst: "cpp:core::FastVerifier::check#(int)"},
		// Rust (trait impl + mod call)
		{lang: "rs", kind: model.EdgeImplements, src: "rs:ts10_core:ShaHasher", dst: "rs:ts10_core::traits:Hasher"},
		{lang: "rs", kind: model.EdgeImplements, src: "rs:ts10_core:<ShaHasher as Hasher>::hash_val", dst: "rs:ts10_core::traits:Hasher::hash_val"},
		{lang: "rs", kind: model.EdgeCalls, src: "rs:ts10_core:<ShaHasher as Hasher>::hash_val", dst: "rs:ts10_core:mix_bits"},
	}

	edgeMatched := func(exp expectedEdge) bool {
		for _, got := range allEdges {
			if got.kind == exp.kind && got.srcID == exp.src && got.dstID == exp.dst {
				return true
			}
		}
		return false
	}

	perLangExpected := make(map[string]int)
	perLangMatched := make(map[string]int)
	for _, exp := range truthMatrix {
		perLangExpected[exp.lang]++
		if edgeMatched(exp) {
			perLangMatched[exp.lang]++
		} else {
			t.Errorf("missing expected %s edge: %s -[%s]-> %s", exp.lang, exp.src, exp.kind.String(), exp.dst)
			for _, g := range allEdges {
				if g.srcLg == exp.lang || g.dstLg == exp.lang {
					t.Logf("  actual %s edge: %s -[%s]-> %s", exp.lang, g.srcID, g.kind.String(), g.dstID)
				}
			}
		}
	}

	// Precision check on core call/heritage edges: ensure no hallucinated self-loops or wrong overload targets.
	perLangCallTP := make(map[string]int)
	perLangCallFP := make(map[string]int)
	for _, got := range allEdges {
		if got.kind != model.EdgeCalls && got.kind != model.EdgeImplements && got.kind != model.EdgeExtends {
			continue
		}
		if got.srcID == got.dstID {
			perLangCallFP[got.srcLg]++
			continue
		}
		// Ensure Java overload verify(int) was NOT spuriously called by charge(String).
		if got.srcID == "java:com.acme.CardGateway:charge#(java.lang.String)" && got.dstID == "java:com.acme.CardGateway:verify#(int)" {
			perLangCallFP["java"]++
			continue
		}
		perLangCallTP[got.srcLg]++
	}

	totalExp, totalMatch := 0, 0
	for _, lang := range expectedLangs {
		expN := perLangExpected[lang]
		matN := perLangMatched[lang]
		totalExp += expN
		totalMatch += matN
		recall := 1.0
		if expN > 0 {
			recall = float64(matN) / float64(expN)
		}
		tp := perLangCallTP[lang]
		fp := perLangCallFP[lang]
		prec := 1.0
		if tp+fp > 0 {
			prec = float64(tp) / float64(tp+fp)
		}
		t.Logf("TS-10 %-4s: recall=%.4f (%d/%d) precision=%.4f (tp=%d fp=%d) symbols=%d",
			lang, recall, matN, expN, prec, tp, fp, langCounts[lang])
		if recall < 0.90 {
			t.Errorf("TS-10 %s recall=%.4f < 0.90", lang, recall)
		}
		if prec < 0.95 {
			t.Errorf("TS-10 %s precision=%.4f < 0.95", lang, prec)
		}
	}
	overallRecall := float64(totalMatch) / float64(totalExp)
	t.Logf("TS-10 OVERALL: recall=%.4f (%d/%d) languages=%d", overallRecall, totalMatch, totalExp, len(expectedLangs))
	if overallRecall < 0.90 {
		t.Fatalf("TS-10 overall recall=%.4f < 0.90", overallRecall)
	}
}

func TestTS11_CrossLanguageFlowAndImpact(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeTestFile(t, root, "go.mod", "module example.com/ts11xl\n\ngo 1.25\n")

	// 1. Proto <-> Go <-> TS gRPC
	writeTestFile(t, root, "api/orders.proto", `syntax = "proto3";
package orders;

message PlaceOrderRequest {
  string item = 1;
}

message PlaceOrderResponse {
  string order_id = 1;
}

service OrderService {
  rpc PlaceOrder(PlaceOrderRequest) returns (PlaceOrderResponse);
}
`)
	writeTestFile(t, root, "server/order_server.go", `package server

type OrderServer struct{}

func (s *OrderServer) PlaceOrder(item string) string {
	return "ord:" + item
}
`)
	writeTestFile(t, root, "web/src/orderClient.ts", `export class OrderApiClient {
  async placeOrder(item: string): Promise<string> {
    return item;
  }
}

export async function checkout(client: OrderApiClient, item: string): Promise<string> {
  return client.placeOrder(item);
}

export async function handlePageAction(client: OrderApiClient, item: string): Promise<string> {
  return checkout(client, item);
}
`)

	// 2. CGo <-> C FFI
	writeTestFile(t, root, "crypto/seal.h", `int c_seal_block(int val);
`)
	writeTestFile(t, root, "crypto/seal.c", `#include "seal.h"

int c_seal_block(int val) {
    return val + 1;
}
`)
	writeTestFile(t, root, "crypto/seal_go.go", `package crypto

/*
#include "seal.h"
*/
import "C"

func SealBlock(v int) int {
	return int(C.c_seal_block(C.int(v)))
}
`)

	// 3. Solidity ABI <-> Go/TS
	writeTestFile(t, root, "contracts/Treasury.sol", `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract Treasury {
    function deposit(uint256 amount) external {}
}
`)
	writeTestFile(t, root, "govbind/treasury_abigen.go", `package govbind

type TreasuryTransactor struct{}

func (t *TreasuryTransactor) Deposit(amount uint64) error {
	return nil
}
`)
	writeTestFile(t, root, "web/src/treasury.ts", `export class TreasuryClient {
  async deposit(amount: bigint): Promise<void> {
    return;
  }
}
`)

	dbPath := filepath.Join(t.TempDir(), "ts11_crosslang.db")
	if _, err := v2build.Run(ctx, v2build.Options{
		SrcRoot: root,
		DBPath:  dbPath,
		Mode:    v2build.ModeGraph,
	}); err != nil {
		t.Fatalf("v2build.Run(ts11): %v", err)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	eng, err := composer.NewEngine(st, nil, composer.Options{})
	if err != nil {
		t.Fatalf("composer.NewEngine: %v", err)
	}

	// Verify TraceFlow across TS -> Proto gRPC and Go -> Proto gRPC.
	grpcFlow, err := eng.TraceFlow(ctx, composer.FlowRequest{
		From:      "OrderApiClient.placeOrder",
		Direction: "forward",
		Depth:     2,
	})
	if err != nil {
		t.Fatalf("TraceFlow(OrderApiClient.placeOrder): %v", err)
	}
	if grpcFlow.Abstained || !hasFlowEdgeTo(grpcFlow.Edges, "OrderService.PlaceOrder") {
		t.Fatalf("expected cross-language TS->Proto edge to OrderService.PlaceOrder, abstained=%v edges=%+v", grpcFlow.Abstained, grpcFlow.Edges)
	}

	// Verify TraceFlow across Go -> CGo -> C FFI.
	cgoFlow, err := eng.TraceFlow(ctx, composer.FlowRequest{
		From:      "SealBlock",
		Direction: "forward",
		Depth:     2,
	})
	if err != nil {
		t.Fatalf("TraceFlow(SealBlock): %v", err)
	}
	if cgoFlow.Abstained || !hasFlowEdgeTo(cgoFlow.Edges, "c_seal_block") {
		t.Fatalf("expected cross-language Go->C CGo edge to c_seal_block, abstained=%v edges=%+v", cgoFlow.Abstained, cgoFlow.Edges)
	}

	// Verify TraceFlow across Go -> Solidity ABI.
	solFlow, err := eng.TraceFlow(ctx, composer.FlowRequest{
		From:      "TreasuryTransactor.Deposit",
		Direction: "forward",
		Depth:     2,
	})
	if err != nil {
		t.Fatalf("TraceFlow(TreasuryTransactor.Deposit): %v", err)
	}
	if solFlow.Abstained || !hasFlowEdgeTo(solFlow.Edges, "Treasury.deposit") {
		t.Fatalf("expected cross-language Go->Solidity edge to Treasury.deposit, abstained=%v edges=%+v", solFlow.Abstained, solFlow.Edges)
	}

	// Verify 2-hop ComputeImpact on Proto RPC surfaces BOTH Go server and TS client (+ 2-hop checkout caller!).
	rpcImpact, err := eng.ComputeImpact(ctx, composer.ImpactRequest{
		Target: "OrderService.PlaceOrder",
		Depth:  2,
	})
	if err != nil {
		t.Fatalf("ComputeImpact(OrderService.PlaceOrder): %v", err)
	}
	if rpcImpact.Abstained {
		t.Fatalf("ComputeImpact(OrderService.PlaceOrder) abstained unexpectedly")
	}
	if !hasImpactCaller(rpcImpact.D1Callers, "go", "PlaceOrder") {
		t.Errorf("expected Go PlaceOrder in D1Callers of OrderService.PlaceOrder; got=%+v", rpcImpact.D1Callers)
	}
	if !hasImpactCaller(rpcImpact.D1Callers, "ts", "placeOrder") {
		t.Errorf("expected TS placeOrder in D1Callers of OrderService.PlaceOrder; got=%+v", rpcImpact.D1Callers)
	}
	if !hasImpactCaller(rpcImpact.D2Callers, "ts", "handlePageAction") {
		t.Errorf("expected TS handlePageAction in D2Callers of OrderService.PlaceOrder; got=%+v (d1=%+v)", rpcImpact.D2Callers, rpcImpact.D1Callers)
	}

	// Verify ComputeImpact on Solidity contract method surfaces Go & TS callers.
	solImpact, err := eng.ComputeImpact(ctx, composer.ImpactRequest{
		Target: "Treasury.deposit",
		Depth:  2,
	})
	if err != nil {
		t.Fatalf("ComputeImpact(Treasury.deposit): %v", err)
	}
	if solImpact.Abstained {
		t.Fatalf("ComputeImpact(Treasury.deposit) abstained unexpectedly")
	}
	if !hasImpactCaller(solImpact.D1Callers, "go", "Deposit") || !hasImpactCaller(solImpact.D1Callers, "ts", "deposit") {
		t.Errorf("expected both Go Deposit and TS deposit in D1Callers of Treasury.deposit; got=%+v", solImpact.D1Callers)
	}

	// Verify ComputeImpact on C FFI target surfaces Go SealBlock caller.
	cImpact, err := eng.ComputeImpact(ctx, composer.ImpactRequest{
		Target: "c_seal_block",
		Depth:  2,
	})
	if err != nil {
		t.Fatalf("ComputeImpact(c_seal_block): %v", err)
	}
	if cImpact.Abstained || !hasImpactCaller(cImpact.D1Callers, "go", "SealBlock") {
		t.Errorf("expected Go SealBlock in D1Callers of c_seal_block; abstained=%v d1=%+v", cImpact.Abstained, cImpact.D1Callers)
	}
}

func hasFlowEdgeTo(edges []composer.EdgeSummary, targetSubstr string) bool {
	for _, e := range edges {
		if strings.Contains(e.DstQName, targetSubstr) || strings.Contains(e.SrcQName, targetSubstr) {
			return true
		}
	}
	return false
}

func hasImpactCaller(syms []model.Symbol, lang, nameSubstr string) bool {
	for _, s := range syms {
		if s.Language == lang && (s.SimpleName == nameSubstr || strings.Contains(s.QualifiedName, nameSubstr)) {
			return true
		}
	}
	return false
}

func TestTS12_SharedToolchainPoolBoundingAndZeroOrphans(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	pidDir := t.TempDir()
	binDir := t.TempDir()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if resolved, err := filepath.EvalSymlinks(pidDir); err == nil {
		pidDir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		binDir = resolved
	}

	filesByLang := map[string]spi.ScopedFile{
		"ts":   {Path: "src/app.ts", Language: "ts", Layer: model.LayerProduction},
		"js":   {Path: "src/app.js", Language: "js", Layer: model.LayerProduction},
		"py":   {Path: "src/app.py", Language: "py", Layer: model.LayerProduction},
		"rs":   {Path: "src/lib.rs", Language: "rs", Layer: model.LayerProduction},
		"c":    {Path: "src/main.c", Language: "c", Layer: model.LayerProduction},
		"cpp":  {Path: "src/main.cpp", Language: "cpp", Layer: model.LayerProduction},
		"java": {Path: "src/App.java", Language: "java", Layer: model.LayerProduction},
	}
	contents := map[string]string{
		"src/app.ts":   "export function tsFn(): number { return 1; }\n",
		"src/app.js":   "export function jsFn() { return 1; }\n",
		"src/app.py":   "def py_fn():\n    return 1\n",
		"src/lib.rs":   "pub fn rs_fn() -> i32 { 1 }\n",
		"src/main.c":   "int c_fn(void) { return 1; }\n",
		"src/main.cpp": "int cpp_fn() { return 1; }\n",
		"src/App.java": "public class App { public int javaFn() { return 1; } }\n",
	}
	for rel, body := range contents {
		writeTestFile(t, root, rel, body)
	}
	for lang, sf := range filesByLang {
		sf.AbsPath = filepath.Join(root, filepath.FromSlash(sf.Path))
		filesByLang[lang] = sf
	}

	var specs map[string]lspbridge.ServerSpec
	if runtime.GOOS != "windows" {
		for _, serverName := range []string{"tsgo", "pyright-langserver", "rust-analyzer", "clangd", "jdtls"} {
			script := fmt.Sprintf("#!/bin/sh\nexec %s -test.run=^TestHelperTS12MockLSPProcess$ -- --ts12-lsp-helper --ts12-pid-dir=%s \"$@\"\n",
				shellQuote(exe), shellQuote(pidDir))
			if err := os.WriteFile(filepath.Join(binDir, serverName), []byte(script), 0o755); err != nil {
				t.Fatalf("write staged server %s: %v", serverName, err)
			}
		}
		sep := string(os.PathListSeparator)
		t.Setenv("PATH", binDir+sep+"/usr/bin"+sep+"/bin")
	} else {
		stagedExe := filepath.Join(binDir, "ts12-mock-lsp.exe")
		rawExe, err := os.ReadFile(exe)
		if err != nil {
			t.Fatalf("read executable %s: %v", exe, err)
		}
		if err := os.WriteFile(stagedExe, rawExe, 0o755); err != nil {
			t.Fatalf("stage executable %s: %v", stagedExe, err)
		}
		specs = make(map[string]lspbridge.ServerSpec, len(filesByLang))
		for lang := range filesByLang {
			specs[lang] = lspbridge.ServerSpec{
				Language: lang,
				Candidates: []lspbridge.BinaryCommand{{
					Binary: stagedExe,
					Args:   []string{"-test.run=^TestHelperTS12MockLSPProcess$", "--", "--ts12-lsp-helper", "--ts12-pid-dir=" + pidDir},
				}},
			}
		}
	}

	// Exercise the real production hardened Router (ModeOn -> startHardenedSession)
	// with no custom ClientFactory override.
	pool := toolchain.NewPool(toolchain.Options{
		MaxSessions: 3,
		IdleTTL:     5 * time.Minute,
		Specs:       specs,
	})
	defer func() { _ = pool.Close() }()
	if pool.Router().Mode() != lspbridge.ModeOn {
		t.Fatalf("pool.Router().Mode() = %v, want ModeOn", pool.Router().Mode())
	}

	reg, err := v2build.NewRegistry(root, v2build.RegistryOptions{LSP: lspbridge.ModeOn, Pool: pool})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	langs := []string{"ts", "js", "py", "rs", "c", "cpp", "java"}
	sort.Strings(langs)

	var startWG sync.WaitGroup
	ready := make(chan struct{})
	var doneWG sync.WaitGroup

	for _, lang := range langs {
		startWG.Add(1)
		doneWG.Add(1)
		go func(l string) {
			defer doneWG.Done()
			startWG.Done()
			<-ready

			fe, ok := reg.Frontend(l)
			if !ok {
				t.Errorf("missing frontend for %q", l)
				return
			}
			subScope := spi.BuildScope{
				Root:        root,
				BuildSystem: "auto",
				ConfigID:    "default",
				Files:       []spi.ScopedFile{filesByLang[l]},
			}
			if _, err := fe.EnrichSemantic(ctx, subScope, nil); err != nil {
				t.Errorf("EnrichSemantic(%s): %v", l, err)
			}
		}(lang)
	}

	startWG.Wait()
	close(ready)
	doneWG.Wait()

	peak := pool.PeakSessions()
	if peak < 1 || peak > 3 {
		t.Fatalf("TS-12 PeakSessions() = %d, want in [1, 3]", peak)
	}

	if err := reg.Close(); err != nil {
		t.Fatalf("reg.Close(): %v", err)
	}
	if active := pool.ActiveSessions(); active != 0 {
		t.Fatalf("TS-12 ActiveSessions() after reg.Close() = %d, want 0", active)
	}

	entries, err := os.ReadDir(pidDir)
	if err != nil {
		t.Fatalf("ReadDir(pidDir): %v", err)
	}
	var leaderCount, grandchildCount int
	for _, ent := range entries {
		switch {
		case strings.HasPrefix(ent.Name(), "leader-") && strings.HasSuffix(ent.Name(), ".txt"):
			leaderCount++
		case strings.HasPrefix(ent.Name(), "grandchild-") && strings.HasSuffix(ent.Name(), ".txt"):
			grandchildCount++
		}
	}
	if leaderCount < 6 {
		t.Fatalf("expected >= 6 spawned hardened LSP leader processes across languages, got %d", leaderCount)
	}
	if grandchildCount < 6 {
		t.Fatalf("expected >= 6 spawned grandchild processes across languages, got %d", grandchildCount)
	}

	liveOrphans := 0
	if runtime.GOOS != "windows" {
		for _, ent := range entries {
			if !strings.HasSuffix(ent.Name(), ".txt") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(pidDir, ent.Name()))
			if err != nil {
				t.Fatalf("read pid file %s: %v", ent.Name(), err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid pid in %s: %q", ent.Name(), string(data))
			}
			deadline := time.Now().Add(3 * time.Second)
			alive := true
			for time.Now().Before(deadline) {
				if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
					alive = false
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if alive {
				liveOrphans++
				_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
			}
		}
	}
	t.Logf("TS-12: leaders=%d grandchildren=%d peak_sessions=%d active_after_close=%d live_orphans=%d",
		leaderCount, grandchildCount, peak, pool.ActiveSessions(), liveOrphans)
	if liveOrphans != 0 {
		t.Fatalf("TS-12 leaked %d child/grandchild LSP processes after reg.Close()", liveOrphans)
	}
}
