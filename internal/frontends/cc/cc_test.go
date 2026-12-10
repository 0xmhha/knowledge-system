package cc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	ccfe "github.com/0xmhha/knowledge-system/internal/frontends/cc"
	"github.com/0xmhha/knowledge-system/internal/frontends/lspbridge"
	ccscope "github.com/0xmhha/knowledge-system/internal/scope/cc"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func TestPreparse_OffsetAndLineInvariant(t *testing.T) {
	src := []byte(`#include "common.h"
#ifdef USE_FAST
int compute(int x) {
    return x * 2;
}
#elif defined(USE_FALLBACK) && (LEVEL >= 2)
int compute(int x) {
    return x + 1;
}
#else
int compute(int x) {
    return x;
}
#endif

int after_ifdef(int y) {
    return y + 10;
}
`)

	resFast := ccfe.Preparse(src, map[string]string{"USE_FAST": "1"})
	if len(resFast.Output) != len(src) {
		t.Fatalf("len(Output) = %d, want %d", len(resFast.Output), len(src))
	}
	if bytes.Count(resFast.Output, []byte("\n")) != bytes.Count(src, []byte("\n")) {
		t.Fatal("newline count drifted in Preparse")
	}
	for i := range src {
		if (src[i] == '\n') != (resFast.Output[i] == '\n') {
			t.Fatalf("newline byte offset drifted at %d", i)
		}
	}
	outFast := string(resFast.Output)
	if !strings.Contains(outFast, "return x * 2;") {
		t.Fatalf("USE_FAST active branch missing from output:\n%s", outFast)
	}
	if strings.Contains(outFast, "return x + 1;") || strings.Contains(outFast, "return x;") {
		t.Fatalf("inactive branches must be blanked with spaces:\n%s", outFast)
	}

	// Verify exact byte offset & line number of after_ifdef remain 100% identical.
	wantOff := bytes.Index(src, []byte("int after_ifdef"))
	gotOff := bytes.Index(resFast.Output, []byte("int after_ifdef"))
	if wantOff <= 0 || gotOff != wantOff {
		t.Fatalf("after_ifdef byte offset drifted: got %d, want %d", gotOff, wantOff)
	}

	// Test #elif expression branch.
	resElif := ccfe.Preparse(src, map[string]string{"USE_FALLBACK": "1", "LEVEL": "3"})
	if len(resElif.Output) != len(src) {
		t.Fatalf("len(resElif.Output) = %d, want %d", len(resElif.Output), len(src))
	}
	outElif := string(resElif.Output)
	if !strings.Contains(outElif, "return x + 1;") || strings.Contains(outElif, "return x * 2;") {
		t.Fatalf("unexpected #elif evaluation:\n%s", outElif)
	}
}

func TestCFrontend_StaticLinkageRulesAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeCCFile(t, filepath.Join(root, "include/sha256.h"), `#pragma once
int hash_compress(int x);
`)
	// GT-C-01: Two files define static void mix_round(...) + #ifdef USE_AVX2 selects active body.
	writeCCFile(t, filepath.Join(root, "crypto/sha256_avx2.c"), `#include "sha256.h"

static int mix_round(int v) {
    return v ^ 0x5a;
}

#ifdef USE_AVX2
int hash_compress(int x) {
    return mix_round(x);
}
#else
int hash_compress(int x) {
    return x;
}
#endif
`)
	writeCCFile(t, filepath.Join(root, "crypto/sha256_ref.c"), `static int mix_round(int v) {
    return v + 1;
}

int hash_compress_ref(int x) {
    return mix_round(x);
}
`)
	// GT-C-02 & GT-C-03 + clean negative cases + function-pointer table.
	writeCCFile(t, filepath.Join(root, "net/frame.c"), `#include <stdlib.h>
#include <string.h>
#include <pthread.h>

struct FrameCtx {
    pthread_mutex_t mu;
    int status;
};

struct Ops {
    int (*handle)(int);
};

static int default_handler(int x) { return x; }

int register_ops(void) {
    struct Ops ops;
    ops.handle = default_handler;
    return ops.handle(1);
}

// GT-C-02 positive: early return leaks buf and leaves ctx->mu locked.
int parse_frame(struct FrameCtx *ctx, int bad) {
    char *buf = malloc(128);
    pthread_mutex_lock(&ctx->mu);
    if (bad) {
        return -1; // BUG: GOTO_CLEANUP_RESOURCE_LEAK
    }
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return 0;
cleanup:
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return -1;
}

// Clean goto cleanup function -> 0 FP!
int parse_frame_clean(struct FrameCtx *ctx, int bad) {
    char *buf = malloc(128);
    pthread_mutex_lock(&ctx->mu);
    if (bad) {
        goto cleanup;
    }
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return 0;
cleanup:
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return -1;
}

struct Packet {
    const unsigned char *data;
    unsigned short len;
};

// GT-C-03 positive: unbounded memcpy + UAF + strcpy.
int decode_tlv(struct Packet *pkt) {
    unsigned char local_buf[256];
    memcpy(local_buf, pkt->data, pkt->len); // BUG: BUFFER_OVERFLOW_OR_UAF
    return (int)local_buf[0];
}

int use_after_free_demo(void) {
    char *p = malloc(32);
    free(p);
    return (int)p[0]; // BUG: BUFFER_OVERFLOW_OR_UAF (UAF)
}

// Clean bounded memcpy & safe free -> 0 FP!
int decode_tlv_clean(struct Packet *pkt) {
    unsigned char local_buf[256];
    if (pkt->len > sizeof(local_buf)) {
        return -1;
    }
    memcpy(local_buf, pkt->data, pkt->len);
    char *p = malloc(32);
    free(p);
    p = NULL;
    if (p != NULL) {
        return (int)p[0];
    }
    return (int)local_buf[0];
}
`)

	entries := []map[string]any{
		{
			"directory": root,
			"file":      "crypto/sha256_avx2.c",
			"arguments": []string{"clang", "-DUSE_AVX2", "-Iinclude", "-c", "crypto/sha256_avx2.c"},
		},
		{
			"directory": root,
			"file":      "crypto/sha256_ref.c",
			"arguments": []string{"clang", "-Iinclude", "-c", "crypto/sha256_ref.c"},
		},
		{
			"directory": root,
			"file":      "net/frame.c",
			"arguments": []string{"clang", "-Iinclude", "-c", "net/frame.c"},
		},
	}
	dbBytes, _ := json.Marshal(entries)
	writeCCFile(t, filepath.Join(root, "compile_commands.json"), string(dbBytes))

	ext := ccscope.NewExtractor()
	fe := ccfe.NewCFrontend(ccfe.WithEnableLSP(false))
	defer func() { _ = fe.Close() }()
	ver := ccfe.NewCVerifier(ccfe.WithEnableLSP(false))

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	incStore, err := sqlite.Open(filepath.Join(t.TempDir(), "c_inc.db"))
	if err != nil {
		t.Fatalf("open inc store: %v", err)
	}
	defer func() { _ = incStore.Close() }()
	if err := incStore.Migrate(); err != nil {
		t.Fatalf("migrate inc store: %v", err)
	}

	orch := merge.NewOrchestrator(incStore, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(semUnit.Symbols))
	for _, s := range semUnit.Symbols {
		symByID[s.SymbolID] = s
	}

	// GT-C-01: static mix_round isolated per TU & active #ifdef USE_AVX2 line span exact!
	avxMix, ok1 := symByID["c:tu:crypto/sha256_avx2.c:mix_round"]
	refMix, ok2 := symByID["c:tu:crypto/sha256_ref.c:mix_round"]
	hc, ok3 := symByID["c:extern:hash_compress"]
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("missing C linkage symbols: avxMix=%v refMix=%v hc=%v", ok1, ok2, ok3)
	}
	if avxMix.SymbolID == refMix.SymbolID {
		t.Fatal("static functions in separate TUs collided")
	}
	// Active #ifdef USE_AVX2 branch starts at line 8 (`int hash_compress(int x)`), NOT line 12 (#else).
	if hc.StartLine != 8 || hc.EndLine != 10 {
		t.Fatalf("hash_compress span = %d..%d, want 8..10", hc.StartLine, hc.EndLine)
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				return true
			}
		}
		return false
	}
	if !hasEdge("c:extern:hash_compress", model.EdgeCalls, "c:tu:crypto/sha256_avx2.c:mix_round") {
		t.Fatalf("missing call edge hash_compress -> sha256_avx2.c:mix_round")
	}
	if hasEdge("c:extern:hash_compress", model.EdgeCalls, "c:tu:crypto/sha256_ref.c:mix_round") {
		t.Fatalf("hash_compress erroneously called sha256_ref.c:mix_round")
	}
	if !hasEdge("c:extern:register_ops", model.EdgeRegisters, "c:tu:net/frame.c:default_handler") {
		t.Fatalf("missing function-pointer EdgeRegisters edge")
	}
	if !hasEdge("c:extern:parse_frame", model.EdgeAcquiresLock, "c:tu:net/frame.c:FrameCtx.mu") {
		t.Fatalf("missing EdgeAcquiresLock parse_frame -> FrameCtx.mu")
	}
	if !hasEdge("c:extern:decode_tlv", model.EdgeCalls, "c:extern:memcpy") {
		t.Fatalf("missing outside call edge decode_tlv -> memcpy")
	}

	// Verify deterministic rules & 0 FP on clean functions.
	var leakCount, bufCount int
	for _, f := range semUnit.Findings {
		if f.SymbolID == "c:extern:parse_frame_clean" || f.SymbolID == "c:extern:decode_tlv_clean" {
			t.Fatalf("false positive on clean C function %s: %+v", f.SymbolID, f)
		}
		switch f.RuleID {
		case ccfe.RuleGotoCleanupResourceLeak:
			leakCount++
		case ccfe.RuleBufferOverflowOrUAF:
			bufCount++
		}
	}
	if leakCount != 1 {
		t.Fatalf("GOTO_CLEANUP_RESOURCE_LEAK count = %d, want 1; findings=%+v", leakCount, semUnit.Findings)
	}
	if bufCount != 2 {
		t.Fatalf("BUFFER_OVERFLOW_OR_UAF count = %d, want 2 (memcpy + UAF); findings=%+v", bufCount, semUnit.Findings)
	}

	// Verify incremental rebuild on include/sha256.h invalidates sha256_avx2.c and CompareCold.TotalDiff == 0.
	writeCCFile(t, filepath.Join(root, "include/sha256.h"), `#pragma once
int hash_compress(int x);
int hash_compress_v2(int x);
`)
	scope2, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract after header edit: %v", err)
	}
	incRep, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if incRep.Route != "incremental" {
		t.Fatalf("Route = %q, want incremental", incRep.Route)
	}

	freshStore, err := sqlite.Open(filepath.Join(t.TempDir(), "c_fresh.db"))
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	if err := freshStore.Migrate(); err != nil {
		t.Fatalf("migrate fresh store: %v", err)
	}
	freshOrch := merge.NewOrchestrator(freshStore, reg)
	freshRep, err := freshOrch.BuildCold(ctx, scope2)
	if err != nil {
		t.Fatalf("fresh BuildCold: %v", err)
	}

	diff, err := verify.CompareCold(incStore, incRep.ViewGen, freshStore, freshRep.ViewGen)
	if err != nil {
		t.Fatalf("CompareCold: %v", err)
	}
	t.Logf("C CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("C CompareCold TotalDiff = %d, want 0: %+v", diff.TotalDiff, diff)
	}
}

func TestCPPFrontend_OverloadsTemplatesVirtualRulesAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeCCFile(t, filepath.Join(root, "net/metrics.hpp"), `#pragma once
namespace net { struct Metrics { int count; void inc(); }; }
`)
	writeCCFile(t, filepath.Join(root, "net/metrics.cpp"), `#include "metrics.hpp"
namespace net { void Metrics::inc() { count++; } }
`)
	writeCCFile(t, filepath.Join(root, "net/router.hpp"), `#pragma once
#include <string>
#include <string_view>

namespace net {
struct Request { int code; };
struct Response { int status; };

template <typename T>
class Codec {
public:
    T decode(const Request& req) { return T{}; }
};

class Router {
public:
    virtual void dispatch(const Request& req, Response& resp);
    void dispatch(int code);
};

class TlsRouter : public Router {
public:
    void dispatch(const Request& req, Response& resp) override;
};
}
`)
	writeCCFile(t, filepath.Join(root, "net/router.cpp"), `#include "router.hpp"
#include <mutex>
#include <utility>

namespace net {
void Router::dispatch(const Request& req, Response& resp) {
    resp.status = req.code;
}
void Router::dispatch(int code) {}

void TlsRouter::dispatch(const Request& req, Response& resp) {
    Router::dispatch(req, resp);
}

void route_request(Router& r, const Request& req, Response& resp) {
    r.dispatch(req, resp);
}

// GT-CPP-03 positive: dangling string_view
std::string_view get_normalized_host(std::string_view input) {
    std::string local = std::string(input);
    return local; // BUG: CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE
}

// Use-after-move positive
int use_after_move(std::string payload) {
    std::string moved = std::move(payload);
    return (int)payload.size(); // BUG: CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE
}

// Clean string_view & move -> 0 FP!
std::string_view get_host_clean(std::string_view input) {
    return input.substr(1);
}
int move_clean(std::string payload) {
    std::string moved = std::move(payload);
    payload = "reset";
    return (int)payload.size() + (int)moved.size();
}
}

namespace ledger {
class Account {
public:
    std::mutex mu_;
    int64_t balance_;

    // GT-CPP-02 positive: symmetric AB-BA deadlock without std::scoped_lock
    static void transfer(Account& from, Account& to, int64_t amt) {
        std::lock_guard<std::mutex> g1(from.mu_);
        std::lock_guard<std::mutex> g2(to.mu_);
        from.balance_ -= amt;
        to.balance_ += amt;
    }

    // Unnamed temporary RAII lock positive
    void bad_temp_lock() {
        std::lock_guard<std::mutex>(mu_);
        balance_ += 1;
    }

    // Clean scoped_lock -> 0 FP!
    static void transfer_clean(Account& from, Account& to, int64_t amt) {
        std::scoped_lock lock(from.mu_, to.mu_);
        from.balance_ -= amt;
        to.balance_ += amt;
    }
};
}
`)

	ext := ccscope.NewExtractor()
	fe := ccfe.NewCPPFrontend(ccfe.WithEnableLSP(false))
	defer func() { _ = fe.Close() }()
	ver := ccfe.NewCPPVerifier(ccfe.WithEnableLSP(false))

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	store, err := sqlite.Open(filepath.Join(t.TempDir(), "cpp.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	orch := merge.NewOrchestrator(store, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if coldRep.SymbolsWritten == 0 || coldRep.EdgesWritten == 0 {
		t.Fatalf("empty C++ cold build: %+v", coldRep)
	}

	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	symByID := make(map[string]model.Symbol, len(semUnit.Symbols))
	for _, s := range semUnit.Symbols {
		symByID[s.SymbolID] = s
	}

	// GT-CPP-01: canonical overload signatures + virtual override.
	wantIDs := []string{
		"cpp:net::Router::dispatch#(const Request&,Response&)",
		"cpp:net::Router::dispatch#(int)",
		"cpp:net::TlsRouter::dispatch#(const Request&,Response&)",
		"cpp:net::Codec",
		"cpp:ledger::Account::transfer#(Account&,Account&,int64_t)",
		"cpp:net::get_normalized_host#(std::string_view)",
	}
	for _, id := range wantIDs {
		if _, ok := symByID[id]; !ok {
			t.Fatalf("missing C++ symbol %q; got keys=%v", id, keysOfMap(symByID))
		}
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				return true
			}
		}
		return false
	}
	if !hasEdge("cpp:net::TlsRouter", model.EdgeExtends, "cpp:net::Router") {
		t.Fatal("missing EdgeExtends TlsRouter -> Router")
	}
	if !hasEdge("cpp:net::TlsRouter::dispatch#(const Request&,Response&)", model.EdgeOverrides, "cpp:net::Router::dispatch#(const Request&,Response&)") {
		t.Fatal("missing EdgeOverrides TlsRouter::dispatch -> Router::dispatch")
	}
	if !hasEdge("cpp:net::route_request#(Router&,const Request&,Response&)", model.EdgeCalls, "cpp:net::Router::dispatch#(const Request&,Response&)") {
		t.Fatal("missing overloaded call resolution route_request -> Router::dispatch#(const Request&,Response&)")
	}
	if hasEdge("cpp:net::route_request#(Router&,const Request&,Response&)", model.EdgeCalls, "cpp:net::Router::dispatch#(int)") {
		t.Fatal("route_request erroneously linked to dispatch#(int)")
	}

	// Verify C++ rules + 0 FP on clean methods.
	var lockFindings, lifetimeFindings int
	for _, f := range semUnit.Findings {
		if strings.Contains(f.SymbolID, "clean") {
			t.Fatalf("false positive on clean C++ function %s: %+v", f.SymbolID, f)
		}
		switch f.RuleID {
		case ccfe.RuleCPPRaiiLockScopeOrABBA:
			lockFindings++
		case ccfe.RuleCPPDanglingViewOrUseAfterMove:
			lifetimeFindings++
		}
	}
	if lockFindings != 2 {
		t.Fatalf("CPP_RAII_LOCK_SCOPE_OR_ABBA count = %d, want 2 (transfer AB-BA + unnamed lock_guard); findings=%+v", lockFindings, semUnit.Findings)
	}
	if lifetimeFindings != 2 {
		t.Fatalf("CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE count = %d, want 2 (dangling string_view + use-after-move); findings=%+v", lifetimeFindings, semUnit.Findings)
	}

	// Verify OnDemandAnalyzer.
	cfgRes, err := fe.BuildCFG([]byte("if (x) { return 1; } return 0;\n"), 10)
	if err != nil || cfgRes == nil {
		t.Fatalf("BuildCFG: %v", err)
	}
	du, err := fe.ReachingDefs(cfgRes)
	if err != nil || du == nil {
		t.Fatalf("ReachingDefs: %v", err)
	}
	ondemand, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "net/snip.cpp", StartLine: 10}, []byte(`
std::string_view leak_sv() {
    std::string tmp = "abc";
    return tmp;
}
`), nil)
	if err != nil || len(ondemand) != 1 {
		t.Fatalf("AnalyzeSafetyLiveness got %d findings (%v), want 1", len(ondemand), err)
	}

	// Verify LanguageVerifier passes cleanly.
	verRep, err := verify.VerifyGeneration(ctx, store, coldRep.ViewGen, scope1, ver)
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	if len(verRep.MissingDecls) != 0 || len(verRep.MissingCalls) != 0 || verRep.Misresolved != 0 {
		t.Fatalf("unexpected C++ VerifyGeneration discrepancies: %+v", verRep)
	}

	// Incremental edit to net/router.hpp -> invalidates net/router.cpp -> CompareCold.TotalDiff == 0.
	hppPath := filepath.Join(root, "net/router.hpp")
	origHPP, err := os.ReadFile(hppPath)
	if err != nil {
		t.Fatalf("read router.hpp: %v", err)
	}
	writeCCFile(t, hppPath, string(origHPP)+"\nnamespace net { inline int health_check() { return 1; } }\n")
	scope2, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract after C++ header edit: %v", err)
	}
	incRep, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("C++ BuildIncremental: %v", err)
	}
	if incRep.Route != "incremental" {
		t.Fatalf("C++ Route = %q, want incremental", incRep.Route)
	}
	freshStore, err := sqlite.Open(filepath.Join(t.TempDir(), "cpp_fresh.db"))
	if err != nil {
		t.Fatalf("open fresh C++ store: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	if err := freshStore.Migrate(); err != nil {
		t.Fatalf("migrate fresh C++ store: %v", err)
	}
	freshOrch := merge.NewOrchestrator(freshStore, reg)
	freshRep, err := freshOrch.BuildCold(ctx, scope2)
	if err != nil {
		t.Fatalf("fresh C++ BuildCold: %v", err)
	}
	diff, err := verify.CompareCold(store, incRep.ViewGen, freshStore, freshRep.ViewGen)
	if err != nil {
		t.Fatalf("C++ CompareCold: %v", err)
	}
	t.Logf("C++ CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("C++ CompareCold TotalDiff = %d, want 0: %+v", diff.TotalDiff, diff)
	}
}

func TestCFrontend_LiveClangdLSPEnrichmentAndGracefulFallback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeCCFile(t, filepath.Join(root, "math.h"), `int add_vals(int a, int b);
`)
	writeCCFile(t, filepath.Join(root, "math.c"), `#include "math.h"
int add_vals(int a, int b) {
    return a + b;
}
`)
	writeCCFile(t, filepath.Join(root, "main.c"), `#include "math.h"
int run_calc(void) {
    return add_vals(2, 3);
}
`)
	entries := []map[string]any{
		{"directory": root, "file": "math.c", "arguments": []string{"clang", "-c", "math.c"}},
		{"directory": root, "file": "main.c", "arguments": []string{"clang", "-c", "main.c"}},
	}
	dbBytes, _ := json.Marshal(entries)
	writeCCFile(t, filepath.Join(root, "compile_commands.json"), string(dbBytes))

	ext := ccscope.NewExtractor()
	scope, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	// 1. Live clangd test (when clangd binary exists in PATH).
	if clangdPath, err := exec.LookPath("clangd"); err == nil {
		t.Logf("Testing live clangd at %s", clangdPath)
		fe := ccfe.NewCFrontend(ccfe.WithEnableLSP(true))
		defer func() { _ = fe.Close() }()

		unit, err := fe.EnrichSemantic(ctx, scope, nil)
		if err != nil {
			t.Fatalf("EnrichSemantic with live clangd: %v", err)
		}
		var verifiedSym, verifiedEdge bool
		for _, s := range unit.Symbols {
			if s.SymbolID == "c:extern:run_calc" && s.Provenance == spi.TierCompilerVerified {
				verifiedSym = true
			}
		}
		for _, e := range unit.Edges {
			if e.SrcSymbolID == "c:extern:run_calc" && e.DstSymbolID == "c:extern:add_vals" &&
				e.KindID == model.EdgeCalls && e.Provenance == spi.TierCompilerVerified {
				verifiedEdge = true
			}
		}
		t.Logf("Live clangd results: verifiedSym=%v verifiedEdge=%v", verifiedSym, verifiedEdge)
		if !verifiedSym || !verifiedEdge {
			t.Fatalf("expected TierCompilerVerified symbol and edge from live clangd; syms=%+v edges=%+v", unit.Symbols, unit.Edges)
		}
	} else {
		t.Logf("clangd not found on PATH (%v); skipping live clangd assertion", err)
	}

	// 2. Graceful degradation when clangd binary is absent -> falls back to Tier-A cleanly.
	missingRouter := lspbridge.NewRouter(lspbridge.RouterOptions{
		Specs: map[string]lspbridge.ServerSpec{
			"c": {
				Language:   "c",
				Candidates: []lspbridge.BinaryCommand{{Binary: "nonexistent-clangd-binary-xyz"}},
			},
		},
	})
	defer func() { _ = missingRouter.Close() }()
	feFallback := ccfe.NewCFrontend(ccfe.WithEnableLSP(true), ccfe.WithLSPRouter(missingRouter))
	unitFallback, err := feFallback.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("graceful degradation failed: %v", err)
	}
	foundCall := false
	for _, e := range unitFallback.Edges {
		if e.SrcSymbolID == "c:extern:run_calc" && e.DstSymbolID == "c:extern:add_vals" && e.KindID == model.EdgeCalls {
			foundCall = true
		}
	}
	if !foundCall {
		t.Fatal("graceful degradation missing Tier-A call edge run_calc -> add_vals")
	}
}

func writeCCFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func keysOfMap(m map[string]model.Symbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
