package rust_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	rsfe "github.com/0xmhha/knowledge-system/internal/frontends/rust"
	rsscope "github.com/0xmhha/knowledge-system/internal/scope/rust"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func createRustFixtureRepo(t *testing.T, root string) {
	t.Helper()
	writeRsFile(t, filepath.Join(root, "Cargo.toml"), `[package]
name = "my-crate"
version = "0.1.0"
edition = "2021"

[dependencies]
tokio = { version = "1", features = ["full"] }
`)
	writeRsFile(t, filepath.Join(root, "src/lib.rs"), `pub mod net;
pub mod worker;
pub mod mem;
`)
	writeRsFile(t, filepath.Join(root, "src/net/mod.rs"), `pub mod codec;
`)
	writeRsFile(t, filepath.Join(root, "src/net/codec.rs"), `pub trait Decoder {
    fn decode(&self, buf: &[u8]) -> usize;
}

pub struct FrameCodec {
    pub max_len: usize,
}

impl FrameCodec {
    pub fn validate(&self, len: usize) -> bool {
        len <= self.max_len
    }
}

impl Decoder for FrameCodec {
    fn decode(&self, buf: &[u8]) -> usize {
        if self.validate(buf.len()) {
            buf.len()
        } else {
            0
        }
    }
}

pub fn process_frame(n: usize) -> usize {
    n + 1
}

macro_rules! dispatch_handler {
    ($fn_call:expr) => {
        $fn_call
    };
}

pub fn run_pipeline(codec: &FrameCodec, raw: &[u8]) -> usize {
    let items = vec![process_frame(raw.len())];
    dispatch_handler!({
        let n = codec.decode(raw);
        n + items[0]
    })
}
`)

	writeRsFile(t, filepath.Join(root, "src/worker.rs"), `use std::sync::{Mutex, RwLock};

pub struct SharedState {
    pub mu: Mutex<i64>,
    pub rw: RwLock<i64>,
}

impl SharedState {
    pub async fn refresh(&self) -> i64 {
        let v = {
            let g = self.rw.read().unwrap();
            *g
        };
        self.commit_async(v).await
    }

    pub async fn commit_async(&self, v: i64) -> i64 {
        let mut g = self.rw.write().unwrap();
        *g = v + 1;
        *g
    }
}

pub async fn bad_hold_across_await(state: &SharedState) -> i64 {
    let guard = state.mu.lock().unwrap();
    let v = *guard;
    async_io_step(v).await
}

pub async fn clean_scoped_drop(state: &SharedState) -> i64 {
    let v = {
        let guard = state.mu.lock().unwrap();
        *guard
    };
    async_io_step(v).await
}

pub async fn clean_explicit_drop(state: &SharedState) -> i64 {
    let guard = state.mu.lock().unwrap();
    let v = *guard;
    drop(guard);
    async_io_step(v).await
}

pub async fn clean_tokio_mutex(mu: &tokio::sync::Mutex<i64>) -> i64 {
    let guard = mu.lock().await;
    let v = *guard;
    async_io_step(v).await
}

pub async fn async_io_step(v: i64) -> i64 {
    v + 1
}
`)

	writeRsFile(t, filepath.Join(root, "src/mem.rs"), `pub unsafe fn bad_raw_deref(ptr: *const u8) -> u8 {
    unsafe { *ptr }
}

pub fn bad_unchecked_bounds(buf: &[u8], idx: usize) -> u8 {
    unsafe { *buf.get_unchecked(idx) }
}

pub fn bad_ptr_add(ptr: *const u8, offset: usize) -> u8 {
    unsafe { *ptr.add(offset) }
}

pub fn clean_null_guarded_deref(ptr: *const u8) -> u8 {
    if !ptr.is_null() {
        unsafe { *ptr }
    } else {
        0
    }
}

pub fn clean_bounds_guarded_slice(buf: &[u8], idx: usize) -> u8 {
    if idx < buf.len() {
        unsafe { *buf.get_unchecked(idx) }
    } else {
        0
    }
}
`)
}

func TestRustFrontend_TraitMacroRulesVerifierAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	createRustFixtureRepo(t, root)

	ext := rsscope.NewExtractor()
	fe := rsfe.NewFrontend()
	defer func() { _ = fe.Close() }()
	ver := rsfe.NewVerifier()
	defer func() { _ = ver.Close() }()

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	incStore, err := sqlite.Open(filepath.Join(t.TempDir(), "rs_inc.db"))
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
	if coldRep.SymbolsWritten == 0 || coldRep.EdgesWritten == 0 {
		t.Fatalf("unexpected empty Rust cold build: %+v", coldRep)
	}

	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(semUnit.Symbols))
	for _, s := range semUnit.Symbols {
		symByID[s.SymbolID] = s
	}

	// 1. Canonical trait impl symbol ID: rs:my_crate::net::codec:<FrameCodec as Decoder>::decode
	traitImplSymID := "rs:my_crate::net::codec:<FrameCodec as Decoder>::decode"
	if s, ok := symByID[traitImplSymID]; !ok || s.StartLine <= 0 || s.EndLine < s.StartLine {
		t.Fatalf("missing or invalid trait impl symbol %s: %+v", traitImplSymID, s)
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string, dispatch string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if dispatch == "" || e.DispatchKind == dispatch {
					return true
				}
			}
		}
		return false
	}

	// EdgeImplements: FrameCodec -> Decoder, and <FrameCodec as Decoder>::decode -> Decoder::decode
	if !hasEdge("rs:my_crate::net::codec:FrameCodec", model.EdgeImplements, "rs:my_crate::net::codec:Decoder", "") {
		t.Fatalf("missing EdgeImplements FrameCodec -> Decoder")
	}
	if !hasEdge(traitImplSymID, model.EdgeImplements, "rs:my_crate::net::codec:Decoder::decode", "") {
		t.Fatalf("missing EdgeImplements method -> trait method")
	}

	// 2. Macro invocation token scanner: run_pipeline -> process_frame (inside vec![...]) and codec.decode (inside dispatch_handler!(...))
	runPipelineID := "rs:my_crate::net::codec:run_pipeline"
	if !hasEdge(runPipelineID, model.EdgeCalls, "rs:my_crate::net::codec:process_frame", "macro_call") {
		t.Fatalf("missing macro-internal EdgeCalls run_pipeline -> process_frame; edges=%+v", semUnit.Edges)
	}
	if !hasEdge(runPipelineID, model.EdgeCalls, traitImplSymID, "macro_call") {
		t.Fatalf("missing macro-internal EdgeCalls run_pipeline -> <FrameCodec as Decoder>::decode")
	}

	// 2b. Rust Concurrency Graph Edges (EdgeAcquiresLock & EdgeAwaits) in SemanticUnit AND persisted SQLite DB.
	badHoldID := "rs:my_crate::worker:bad_hold_across_await"
	refreshID := "rs:my_crate::worker:SharedState::refresh"
	commitID := "rs:my_crate::worker:SharedState::commit_async"
	asyncStepID := "rs:my_crate::worker:async_io_step"
	muFieldID := "rs:my_crate::worker:SharedState::mu"
	rwFieldID := "rs:my_crate::worker:SharedState::rw"
	cleanTokioID := "rs:my_crate::worker:clean_tokio_mutex"
	cleanTokioLockID := "rs:my_crate::worker:clean_tokio_mutex::mu"

	if !hasEdge(badHoldID, model.EdgeAcquiresLock, muFieldID, "rust_lock") {
		t.Fatalf("missing EdgeAcquiresLock bad_hold_across_await -> SharedState::mu")
	}
	if !hasEdge(refreshID, model.EdgeAcquiresLock, rwFieldID, "rust_lock") {
		t.Fatalf("missing EdgeAcquiresLock SharedState::refresh -> SharedState::rw (.read())")
	}
	if !hasEdge(commitID, model.EdgeAcquiresLock, rwFieldID, "rust_lock") {
		t.Fatalf("missing EdgeAcquiresLock SharedState::commit_async -> SharedState::rw (.write())")
	}
	if !hasEdge(cleanTokioID, model.EdgeAcquiresLock, cleanTokioLockID, "rust_lock") {
		t.Fatalf("missing synthetic EdgeAcquiresLock clean_tokio_mutex -> mu")
	}
	if !hasEdge(badHoldID, model.EdgeAwaits, asyncStepID, "rust_await") {
		t.Fatalf("missing EdgeAwaits bad_hold_across_await -> async_io_step")
	}
	if !hasEdge(badHoldID, model.EdgeCalls, asyncStepID, "") {
		t.Fatalf("missing EdgeCalls bad_hold_across_await -> async_io_step alongside EdgeAwaits")
	}
	if !hasEdge(refreshID, model.EdgeAwaits, commitID, "rust_await") {
		t.Fatalf("missing EdgeAwaits SharedState::refresh -> SharedState::commit_async")
	}
	if !hasEdge(refreshID, model.EdgeCalls, commitID, "") {
		t.Fatalf("missing EdgeCalls SharedState::refresh -> SharedState::commit_async alongside EdgeAwaits")
	}

	// Verify persisted SQLite DB edges for EdgeAcquiresLock & EdgeAwaits.
	assertDBEdge := func(src string, kind model.EdgeKindID, dst string, dispatch string) {
		t.Helper()
		var cnt int
		err := incStore.DB().QueryRow(`
			SELECT COUNT(*)
			FROM edges e
			JOIN symbols s1 ON s1.sym_pk = e.src_pk
			JOIN symbols s2 ON s2.sym_pk = e.dst_pk
			WHERE e.view_gen = ? AND s1.symbol_id = ? AND e.kind_id = ? AND s2.symbol_id = ? AND e.dispatch_kind = ?
		`, coldRep.ViewGen, src, int(kind), dst, dispatch).Scan(&cnt)
		if err != nil || cnt == 0 {
			t.Fatalf("missing persisted DB edge (%s -[%s/%s]-> %s) err=%v cnt=%d", src, kind.String(), dispatch, dst, err, cnt)
		}
	}
	assertDBEdge(badHoldID, model.EdgeAcquiresLock, muFieldID, "rust_lock")
	assertDBEdge(refreshID, model.EdgeAcquiresLock, rwFieldID, "rust_lock")
	assertDBEdge(commitID, model.EdgeAcquiresLock, rwFieldID, "rust_lock")
	assertDBEdge(cleanTokioID, model.EdgeAcquiresLock, cleanTokioLockID, "rust_lock")
	assertDBEdge(badHoldID, model.EdgeAwaits, asyncStepID, "rust_await")
	assertDBEdge(refreshID, model.EdgeAwaits, commitID, "rust_await")

	// 3. Deterministic rules + 0 FP on clean code!
	var mutexFindings, unsafeFindings int
	for _, f := range semUnit.Findings {
		switch f.SymbolQName {
		case "my_crate::worker::clean_scoped_drop",
			"my_crate::worker::clean_explicit_drop",
			"my_crate::worker::clean_tokio_mutex",
			"my_crate::mem::clean_null_guarded_deref",
			"my_crate::mem::clean_bounds_guarded_slice":
			t.Fatalf("false positive finding on clean function %s: %+v", f.SymbolQName, f)
		}
		switch f.RuleID {
		case rsfe.RuleMutexGuardHeldAcrossAwait:
			mutexFindings++
			if f.SymbolQName != "my_crate::worker::bad_hold_across_await" {
				t.Fatalf("unexpected MUTEX_GUARD_HELD_ACROSS_AWAIT on %+v", f)
			}
		case rsfe.RuleUnsafeRawPtrOrBounds:
			unsafeFindings++
		}
	}
	if mutexFindings != 1 {
		t.Fatalf("MUTEX_GUARD_HELD_ACROSS_AWAIT count = %d, want 1; findings=%+v", mutexFindings, semUnit.Findings)
	}
	if unsafeFindings < 3 {
		t.Fatalf("UNSAFE_RAW_POINTER_OR_UNCHECKED_BOUNDS count = %d, want >= 3; findings=%+v", unsafeFindings, semUnit.Findings)
	}

	// Also verify pure tokio::sync::Mutex file produces 0 FP even without explicit path qualifier at lock site.
	tokioOnlySrc := []byte(`use tokio::sync::Mutex;
pub async fn safe_tokio(mu: &Mutex<i64>) -> i64 {
    let g = mu.lock().await;
    helper(*g).await
}
pub async fn helper(v: i64) -> i64 { v }
`)
	tokioFindings, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "src/tokio_only.rs", StartLine: 1}, tokioOnlySrc, nil)
	if err != nil {
		t.Fatalf("AnalyzeSafetyLiveness tokio: %v", err)
	}
	if len(tokioFindings) != 0 {
		t.Fatalf("expected 0 FP on tokio::sync::Mutex file, got %+v", tokioFindings)
	}

	// 4. Verifier passes with 0 discrepancies.
	verRep, err := verify.VerifyGeneration(ctx, incStore, coldRep.ViewGen, scope1, ver)
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	if len(verRep.MissingDecls) != 0 || len(verRep.MissingCalls) != 0 || verRep.Misresolved != 0 {
		t.Fatalf("unexpected verify discrepancies: %+v", verRep)
	}

	// 5. Incremental edit to src/net/codec.rs -> CompareCold.TotalDiff == 0!
	codecPath := filepath.Join(root, "src/net/codec.rs")
	origCodec, err := os.ReadFile(codecPath)
	if err != nil {
		t.Fatalf("read codec.rs: %v", err)
	}
	writeRsFile(t, codecPath, string(origCodec)+"\npub fn ping() -> &'static str {\n    \"pong\"\n}\n")

	scope2, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract after edit: %v", err)
	}
	incRep, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if incRep.Route != "incremental" {
		t.Fatalf("expected Route=incremental, got %q", incRep.Route)
	}

	freshStore, err := sqlite.Open(filepath.Join(t.TempDir(), "rs_fresh.db"))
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
	t.Logf("Rust CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("CompareCold diff != 0: %+v", diff)
	}

	// 6. OnDemandAnalyzer check.
	snippet := []byte(`pub async fn bad_snippet(mu: &std::sync::Mutex<i64>) -> i64 {
    let g = mu.lock().unwrap();
    step(*g).await
}
`)
	c, err := fe.BuildCFG(snippet, 10)
	if err != nil {
		t.Fatalf("BuildCFG: %v", err)
	}
	du, err := fe.ReachingDefs(c)
	if err != nil || du == nil {
		t.Fatalf("ReachingDefs: %v", err)
	}
	onDemFindings, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "src/snippet.rs", StartLine: 10}, snippet, nil)
	if err != nil {
		t.Fatalf("AnalyzeSafetyLiveness: %v", err)
	}
	if len(onDemFindings) != 1 || onDemFindings[0].RuleID != rsfe.RuleMutexGuardHeldAcrossAwait {
		t.Fatalf("expected 1 OnDemandAnalyzer finding, got %+v", onDemFindings)
	}
	if onDemFindings[0].FileLine != 12 {
		t.Fatalf("expected shifted FileLine=12, got %d", onDemFindings[0].FileLine)
	}
}

func writeRsFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
