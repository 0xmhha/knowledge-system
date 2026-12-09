package sqlite

import (
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/graph/buildpipe"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
)

func TestStore_DDL_ForeignKeys_And_ViewGenerationAtomicSwap(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v2.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var fk int
	if err := st.DB().QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, err=%v; want 1", fk, err)
	}
	var jm string
	if err := st.DB().QueryRow(`PRAGMA journal_mode`).Scan(&jm); err != nil || strings.ToLower(jm) != "wal" {
		t.Fatalf("PRAGMA journal_mode = %q, err=%v; want wal", jm, err)
	}

	// Verify FK enforcement rejects dangling edge.
	_, err = st.DB().Exec(
		`INSERT INTO edges (view_gen, src_pk, dst_pk, kind_id, line, count, provenance, dispatch_kind, config_mask, is_cross_layer)
		 VALUES (1, 999999, 888888, 1, 10, 1, 5, '', 1, 0)`,
	)
	if err == nil {
		t.Fatalf("expected foreign key violation for dangling edge")
	}

	// Atomic view_generations lifecycle.
	g1, err := st.BeginViewGen(0, "commit-aaa", false)
	if err != nil {
		t.Fatalf("BeginViewGen g1: %v", err)
	}
	if active, err := st.ActiveViewGen(); err != nil || active != 0 {
		t.Fatalf("ActiveViewGen before publish = %d, err=%v; want 0", active, err)
	}
	if err := st.PublishViewGen(g1); err != nil {
		t.Fatalf("PublishViewGen g1: %v", err)
	}
	if active, err := st.ActiveViewGen(); err != nil || active != g1 {
		t.Fatalf("ActiveViewGen after g1 = %d, err=%v; want %d", active, err, g1)
	}

	g2, err := st.BeginViewGen(g1, "commit-bbb", true)
	if err != nil {
		t.Fatalf("BeginViewGen g2: %v", err)
	}
	if active, err := st.ActiveViewGen(); err != nil || active != g1 {
		t.Fatalf("ActiveViewGen while g2 building = %d; want %d", active, g1)
	}
	if err := st.PublishViewGen(g2); err != nil {
		t.Fatalf("PublishViewGen g2: %v", err)
	}
	if active, err := st.ActiveViewGen(); err != nil || active != g2 {
		t.Fatalf("ActiveViewGen after g2 = %d; want %d", active, g2)
	}

	vg1, err := st.GetViewGen(g1)
	if err != nil || vg1.State != "retired" {
		t.Fatalf("GetViewGen(g1) = %+v, err=%v; want state=retired", vg1, err)
	}
	vg2, err := st.GetViewGen(g2)
	if err != nil || vg2.State != "active" || !vg2.IsIncremental || vg2.ParentGen == nil || *vg2.ParentGen != g1 {
		t.Fatalf("GetViewGen(g2) = %+v, err=%v; want active incremental child of g1", vg2, err)
	}
}

func TestBlobs_CompressionAndLineOffsetsRoundTrip(t *testing.T) {
	// Test LF, CRLF, and multi-byte UTF-8 (Korean + emoji).
	cases := []struct {
		name    string
		content string
		wantL1  string
		wantL23 string
	}{
		{
			name:    "lf_unicode",
			content: "package main\n// 주석 한 줄 🚀\nfunc Hello() string { return \"안녕\" }\n",
			wantL1:  "package main",
			wantL23: "// 주석 한 줄 🚀\nfunc Hello() string { return \"안녕\" }",
		},
		{
			name:    "crlf",
			content: "line1\r\nline2\r\nline3\r\n",
			wantL1:  "line1",
			wantL23: "line2\r\nline3",
		},
		{
			name:    "no_trailing_newline",
			content: "first\nsecond\nthird",
			wantL1:  "first",
			wantL23: "second\nthird",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.content)
			comp, err := CompressBlob(raw)
			if err != nil {
				t.Fatalf("CompressBlob: %v", err)
			}
			if string(comp[:4]) != blobMagic {
				t.Fatalf("magic = %q, want %q", string(comp[:4]), blobMagic)
			}
			decomp, err := DecompressBlob(comp)
			if err != nil {
				t.Fatalf("DecompressBlob: %v", err)
			}
			if string(decomp) != tc.content {
				t.Fatalf("round-trip mismatch: got %q, want %q", string(decomp), tc.content)
			}

			encOff := EncodeLineOffsets(raw)
			offsets := DecodeLineOffsets(encOff)
			if got := SliceLines(raw, offsets, 1, 1); got != tc.wantL1 {
				t.Fatalf("SliceLines(1,1) = %q, want %q", got, tc.wantL1)
			}
			if got := SliceLines(raw, offsets, 2, 3); got != tc.wantL23 {
				t.Fatalf("SliceLines(2,3) = %q, want %q", got, tc.wantL23)
			}
		})
	}

	// SliceBytes Unicode boundary check.
	src := []byte("func Foo() { /* 한글 */ }")
	if got := SliceBytes(src, 0, 10); got != "func Foo()" {
		t.Fatalf("SliceBytes = %q, want %q", got, "func Foo()")
	}
}

func TestStore_ExplainQueryPlan_CoveringIndexes(t *testing.T) {
	st := setupSeededStore(t)
	defer func() { _ = st.Close() }()

	if err := st.RebuildBulkIndexes(); err != nil {
		t.Fatalf("RebuildBulkIndexes: %v", err)
	}

	checks := []struct {
		name      string
		wantIndex string
		query     string
		args      []any
	}{
		{
			name:      "reverse_callers_covering",
			wantIndex: "idx_edges_dst_cover",
			query:     `EXPLAIN QUERY PLAN SELECT src_pk, kind_id, line, provenance FROM edges WHERE view_gen = ? AND is_cross_layer = 0 AND dst_pk = ? AND kind_id IN (1, 2)`,
			args:      []any{int64(1), identity.SymPK("go:acme/core:(*Pool).Promote")},
		},
		{
			name:      "forward_callees_covering",
			wantIndex: "idx_edges_src_layer",
			query:     `EXPLAIN QUERY PLAN SELECT dst_pk, kind_id, line, provenance FROM edges WHERE view_gen = ? AND is_cross_layer = 0 AND src_pk = ? AND kind_id IN (1, 2)`,
			args:      []any{int64(1), identity.SymPK("go:acme/core:(*Pool).Reset")},
		},
		{
			name:      "simple_name_layer_covering",
			wantIndex: "idx_sym_simple_layer",
			query:     `EXPLAIN QUERY PLAN SELECT sym_pk, kind, file_id FROM symbols WHERE view_gen = ? AND layer = ? AND simple_name = ? COLLATE NOCASE`,
			args:      []any{int64(1), "production", "Promote"},
		},
		{
			name:      "chunk_symbol_links_reverse_lookup",
			wantIndex: "idx_csl_symbol_role",
			query:     `EXPLAIN QUERY PLAN SELECT chunk_id, role, weight FROM chunk_symbol_links WHERE symbol_id = ? AND role = ? ORDER BY weight DESC`,
			args:      []any{"go:acme/core:(*Pool).Promote", "constrains"},
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.DB().Query(tc.query, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
			}
			defer func() { _ = rows.Close() }()
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				details = append(details, detail)
			}
			joined := strings.Join(details, " | ")
			t.Logf("EXPLAIN QUERY PLAN [%s]: %s", tc.name, joined)
			if !strings.Contains(joined, tc.wantIndex) {
				t.Fatalf("expected index %q in query plan, got: %s", tc.wantIndex, joined)
			}
		})
	}
}

func TestStore_FullReadWriteAndLegacyAdapterParity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "full.db")
	st := setupSeededStoreAt(t, dbPath)

	// Verify bulk index drop + rebuild works cleanly.
	if err := st.DropBulkIndexes(); err != nil {
		t.Fatalf("DropBulkIndexes: %v", err)
	}
	if err := st.RebuildBulkIndexes(); err != nil {
		t.Fatalf("RebuildBulkIndexes: %v", err)
	}

	vg, err := st.ActiveViewGen()
	if err != nil || vg != 1 {
		t.Fatalf("ActiveViewGen = %d, err=%v", vg, err)
	}

	promoteID := "go:acme/core:(*Pool).Promote"
	promotePK := identity.SymPK(promoteID)
	resetID := "go:acme/core:(*Pool).Reset"
	resetPK := identity.SymPK(resetID)

	// Reader checks.
	sym, ok, err := st.GetSymbolByID(vg, promoteID)
	if err != nil || !ok || sym.SymPK != promotePK {
		t.Fatalf("GetSymbolByID = (%+v, %v, %v)", sym, ok, err)
	}
	bySimple, err := st.FindSymbolsBySimpleName(vg, "promote", model.LayerProduction, true, 10)
	if err != nil || len(bySimple) != 1 || bySimple[0].SymPK != promotePK {
		t.Fatalf("FindSymbolsBySimpleName = %+v, err=%v", bySimple, err)
	}
	byQName, err := st.FindSymbolsByQName(vg, "core.(*Pool).Promote", 10)
	if err != nil || len(byQName) != 1 {
		t.Fatalf("FindSymbolsByQName = %+v, err=%v", byQName, err)
	}

	ftsHits, err := st.SearchSymbolFTS(vg, "Promote", model.LayerProduction, 10)
	if err != nil || len(ftsHits) != 1 || ftsHits[0].Symbol.SymPK != promotePK {
		t.Fatalf("SearchSymbolFTS = %+v, err=%v", ftsHits, err)
	}

	callers, err := st.GetCallers(vg, promotePK, false, 10)
	if err != nil || len(callers) != 1 || callers[0].Symbol.SymPK != resetPK {
		t.Fatalf("GetCallers = %+v, err=%v", callers, err)
	}
	callees, err := st.GetCallees(vg, resetPK, false, 10)
	if err != nil || len(callees) != 1 || callees[0].Symbol.SymPK != promotePK {
		t.Fatalf("GetCallees = %+v, err=%v", callees, err)
	}

	facts, err := st.GetStmtFacts(promotePK)
	if err != nil || len(facts) != 2 || facts[0].FactKind != model.FactLockAcq {
		t.Fatalf("GetStmtFacts = %+v, err=%v", facts, err)
	}
	refs, err := st.GetUnresolvedRefs(vg, promotePK)
	if err != nil || len(refs) != 1 || refs[0].Reason != "dynamic" {
		t.Fatalf("GetUnresolvedRefs = %+v, err=%v", refs, err)
	}
	reach, ok, err := st.GetReach(vg, promotePK)
	if err != nil || !ok || len(reach.D1PKs) != 1 || reach.D1PKs[0] != resetPK {
		t.Fatalf("GetReach = (%+v, %v, %v)", reach, ok, err)
	}

	// 3NF history with anti-leakage cutoff.
	changesAll, err := st.GetSymbolChanges(promoteID, 0, 10)
	if err != nil || len(changesAll) != 2 {
		t.Fatalf("GetSymbolChanges(all) = %d, err=%v", len(changesAll), err)
	}
	changesBefore, err := st.GetSymbolChanges(promoteID, 1700000500, 10)
	if err != nil || len(changesBefore) != 1 || changesBefore[0].Request.CRID != "pr:acme/core#74" {
		t.Fatalf("GetSymbolChanges(cutoff) = %+v, err=%v", changesBefore, err)
	}

	// Bidirectional N:M vector links + safety findings.
	chunks, err := st.GetLinkedChunksForSymbol(promoteID, []string{"constrains"}, 10)
	if err != nil || len(chunks) != 1 || !chunks[0].Chunk.Verified {
		t.Fatalf("GetLinkedChunksForSymbol = %+v, err=%v", chunks, err)
	}
	findings, err := st.GetSafetyFindings(vg, promotePK)
	if err != nil || len(findings) != 1 || findings[0].RuleID != "LOCK_ORDER_INVERSION" {
		t.Fatalf("GetSafetyFindings = %+v, err=%v", findings, err)
	}

	// File deps + reverse file deps.
	poolFileID := identity.FileID(vg, "core/txpool/pool.go")
	testFileID := identity.FileID(vg, "core/txpool/pool_test.go")
	revDeps, err := st.GetReverseFileDeps(vg, poolFileID)
	if err != nil || len(revDeps) != 1 || revDeps[0].SrcFileID != testFileID {
		t.Fatalf("GetReverseFileDeps = %+v, err=%v", revDeps, err)
	}
	lines, err := st.GetFileLines(vg, poolFileID, 3, 5)
	if err != nil || !strings.Contains(lines, "func (p *Pool) Promote()") {
		t.Fatalf("GetFileLines = %q, err=%v", lines, err)
	}

	stats, err := st.Stats(vg)
	if err != nil || stats.Symbols != 3 || stats.StmtFacts != 2 || stats.FileBlobs != 2 {
		t.Fatalf("Stats = %+v, err=%v", stats, err)
	}

	// Close writable store and verify OpenReadOnly + Strangler AsLegacyReader parity.
	if err := st.Close(); err != nil {
		t.Fatalf("Close writable: %v", err)
	}

	ro, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	legacy := ro.AsLegacyReader()
	var _ persist.StoreReader = legacy

	foundSyms, err := legacy.FindSymbol("Promote", false, persist.FindSymbolOptions{})
	if err != nil || len(foundSyms) != 1 {
		t.Fatalf("legacy.FindSymbol = %+v, err=%v", foundSyms, err)
	}
	gotNode, err := legacy.GetNode(foundSyms[0].ID)
	if err != nil || gotNode.CanonicalID != promoteID {
		t.Fatalf("legacy.GetNode = %+v, err=%v", gotNode, err)
	}
	edgesTo, err := legacy.GetEdgesTo(gotNode.ID, "calls")
	if err != nil || len(edgesTo) != 2 {
		t.Fatalf("legacy.GetEdgesTo = %+v, err=%v; want 2 (prod + test callers)", edgesTo, err)
	}
	resetNode, ok, err := legacy.FindByCanonicalID(resetID)
	if err != nil || !ok {
		t.Fatalf("legacy.FindByCanonicalID = (%+v, %v, %v)", resetNode, ok, err)
	}
	legacyPromoteNode, ok, err := legacy.FindByCanonicalID("acme/core.(*Pool).Promote")
	if err != nil || !ok || legacyPromoteNode.ID != gotNode.ID {
		t.Fatalf("legacy.FindByCanonicalID(legacy receiver method) = (%+v, %v, %v), want ID=%s", legacyPromoteNode, ok, err, gotNode.ID)
	}
	edgesFrom, err := legacy.GetEdgesFrom(resetNode.ID, "calls")
	if err != nil || len(edgesFrom) != 1 || edgesFrom[0].Dst != gotNode.ID {
		t.Fatalf("legacy.GetEdgesFrom = %+v, err=%v", edgesFrom, err)
	}
	legacyFTS, err := legacy.SearchFTS("Promote*", 10, persist.SearchFTSOptions{})
	if err != nil || len(legacyFTS) != 2 || legacyFTS[0].Node.ID != gotNode.ID {
		t.Fatalf("legacy.SearchFTS = %+v, err=%v", legacyFTS, err)
	}
	blobBytes, err := legacy.GetBlob(gotNode.ID)
	if err != nil || !strings.Contains(string(blobBytes), "func (p *Pool) Promote()") {
		t.Fatalf("legacy.GetBlob = %q, err=%v", string(blobBytes), err)
	}
	prs, err := legacy.GetNodePRs(gotNode.ID, time.Unix(1700000500, 0))
	if err != nil || len(prs) != 1 || prs[0].Number != 74 {
		t.Fatalf("legacy.GetNodePRs = %+v, err=%v", prs, err)
	}
}

func TestMigrateFromV1_EndToEndSizeReductionAndParity(t *testing.T) {
	fixtureDir := filepath.Clean(filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go"))
	if _, err := os.Stat(filepath.Join(fixtureDir, "go.mod")); err != nil {
		t.Fatalf("fixture dir missing: %v", err)
	}

	tmpDir := t.TempDir()
	v1OutDir := filepath.Join(tmpDir, "v1")
	v1Path := filepath.Join(v1OutDir, "graph.db")
	v2Path := filepath.Join(tmpDir, "graph_v2.db")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manifest, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:   fixtureDir,
		OutDir:    v1OutDir,
		Languages: []string{"go"},
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("buildpipe.Run(fixture): %v", err)
	}
	t.Logf("v1 build manifest stats: %v", manifest.Stats)

	stats, err := ImportFromLegacyDB(v1Path, v2Path)
	if err != nil {
		t.Fatalf("ImportFromLegacyDB: %v", err)
	}

	reductionPct := 100.0 * (1.0 - float64(stats.V2Bytes)/float64(stats.V1Bytes))
	nodeReductionPct := 100.0 * (1.0 - float64(stats.V2Symbols)/float64(stats.V1Nodes))
	t.Logf("MIGRATION BENCHMARK (38-file Go fixture):")
	t.Logf("  v1 graph.db bytes     : %d", stats.V1Bytes)
	t.Logf("  v2 graph_v2.db bytes  : %d (%.2f%% reduction)", stats.V2Bytes, reductionPct)
	t.Logf("  v1 nodes              : %d", stats.V1Nodes)
	t.Logf("  v2 symbols (decl-only): %d (%.2f%% reduction), stmt_facts: %d", stats.V2Symbols, nodeReductionPct, stats.V2StmtFacts)
	t.Logf("  v1 blobs              : %d -> v2 file_blobs: %d", stats.V1Blobs, stats.V2FileBlobs)
	t.Logf("  v1 edges              : %d -> v2 edges: %d, trigrams: %d", stats.V1Edges, stats.V2Edges, stats.TrigramRows)

	if reductionPct < 60.0 {
		t.Fatalf("DB size reduction %.2f%% is below required 60%% threshold (v1=%d, v2=%d)", reductionPct, stats.V1Bytes, stats.V2Bytes)
	}
	if stats.V2Symbols >= stats.V1Nodes {
		t.Fatalf("expected declaration-only v2 symbols (%d) < v1 nodes (%d)", stats.V2Symbols, stats.V1Nodes)
	}
	if stats.V2StmtFacts == 0 {
		t.Fatalf("expected non-zero stmt_facts extracted from v1 statement nodes")
	}
	if stats.V2FileBlobs == 0 || stats.V2FileBlobs >= stats.V1Blobs {
		t.Fatalf("expected deduplicated file_blobs (%d) < v1 blobs (%d)", stats.V2FileBlobs, stats.V1Blobs)
	}
	if stats.TrigramRows == 0 {
		t.Fatalf("expected non-zero file_trigrams rows")
	}

	// Open migrated v2 DB read-only and verify Strangler reader parity against v1.
	v2Store, err := OpenReadOnly(v2Path)
	if err != nil {
		t.Fatalf("OpenReadOnly(v2): %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	v1Store, err := persist.OpenReadOnly(v1Path)
	if err != nil {
		t.Fatalf("persist.OpenReadOnly(v1): %v", err)
	}
	defer func() { _ = v1Store.Close() }()

	legacy := v2Store.AsLegacyReader()

	v1Found, err := v1Store.FindSymbol("InsertChain", false, persist.FindSymbolOptions{})
	if err != nil {
		t.Fatalf("v1 FindSymbol: %v", err)
	}
	v2Found, err := legacy.FindSymbol("InsertChain", false, persist.FindSymbolOptions{})
	if err != nil {
		t.Fatalf("v2 FindSymbol: %v", err)
	}
	if len(v1Found) == 0 || len(v2Found) == 0 {
		t.Fatalf("FindSymbol(\"InsertChain\") empty: v1=%d, v2=%d", len(v1Found), len(v2Found))
	}

	// Verify GetBlob parity for matched symbol.
	v1Blob, err := v1Store.GetBlob(v1Found[0].ID)
	if err != nil {
		t.Fatalf("v1 GetBlob: %v", err)
	}
	v2Blob, err := legacy.GetBlob(v2Found[0].ID)
	if err != nil {
		t.Fatalf("v2 GetBlob: %v", err)
	}
	if string(v2Blob) != string(v1Blob) {
		t.Fatalf("GetBlob mismatch:\nv2=%q\nv1=%q", string(v2Blob), string(v1Blob))
	}

	// Verify SearchFTS returns declaration hits without statement noise.
	ftsHits, err := legacy.SearchFTS("Validate*", 20, persist.SearchFTSOptions{})
	if err != nil || len(ftsHits) == 0 {
		t.Fatalf("legacy.SearchFTS(\"Validate*\") = %d, err=%v", len(ftsHits), err)
	}
	for _, h := range ftsHits {
		if h.Node.Type.IsStatement() {
			t.Fatalf("SearchFTS returned statement node %+v", h.Node)
		}
	}

	// Verify edges parity on a function with outgoing calls.
	if _, err := legacy.GetEdgesFrom(v2Found[0].ID); err != nil {
		t.Fatalf("legacy.GetEdgesFrom: %v", err)
	}
	if _, err := legacy.GetEdgesTo(v2Found[0].ID); err != nil {
		t.Fatalf("legacy.GetEdgesTo: %v", err)
	}
}

func TestMigrateFromV1_GeneratedLayerParity(t *testing.T) {
	tmpDir := t.TempDir()
	srcRoot := filepath.Join(tmpDir, "repo")
	pkgDir := filepath.Join(srcRoot, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "go.mod"), []byte("module example.com/v1gen\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod.go"), []byte(`package pkg

func CallGen() int {
	return GenEncode(7)
}
`), 0o644); err != nil {
		t.Fatalf("write prod.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "gen_msg.go"), []byte(`package pkg

func GenEncode(v int) int {
	return v * 2
}
`), 0o644); err != nil {
		t.Fatalf("write gen_msg.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "prod_test.go"), []byte(`package pkg

import "testing"

func TestCallGen(t *testing.T) {
	_ = CallGen()
}
`), 0o644); err != nil {
		t.Fatalf("write prod_test.go: %v", err)
	}

	v1OutDir := filepath.Join(tmpDir, "v1")
	v1Path := filepath.Join(v1OutDir, "graph.db")
	v2Path := filepath.Join(tmpDir, "graph_v2.db")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:   srcRoot,
		OutDir:    v1OutDir,
		Languages: []string{"go"},
		Logger:    logger,
	}); err != nil {
		t.Fatalf("buildpipe.Run: %v", err)
	}
	if _, err := ImportFromLegacyDB(v1Path, v2Path); err != nil {
		t.Fatalf("ImportFromLegacyDB: %v", err)
	}

	v2Store, err := OpenReadOnly(v2Path)
	if err != nil {
		t.Fatalf("OpenReadOnly(v2): %v", err)
	}
	defer func() { _ = v2Store.Close() }()

	vg, err := v2Store.ActiveViewGen()
	if err != nil {
		t.Fatalf("ActiveViewGen: %v", err)
	}

	callSyms, err := v2Store.FindSymbolsBySimpleName(vg, "CallGen", "", false, 10)
	if err != nil || len(callSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(CallGen): len=%d err=%v", len(callSyms), err)
	}
	genSyms, err := v2Store.FindSymbolsBySimpleName(vg, "GenEncode", "", false, 10)
	if err != nil || len(genSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(GenEncode): len=%d err=%v", len(genSyms), err)
	}
	if genSyms[0].Layer != model.LayerGenerated {
		t.Fatalf("GenEncode.Layer = %q, want generated", genSyms[0].Layer)
	}
	if callSyms[0].Layer != model.LayerProduction {
		t.Fatalf("CallGen.Layer = %q, want production", callSyms[0].Layer)
	}

	// Non-cross-layer query must include CallGen -> GenEncode edge.
	genIn, err := v2Store.GetEdgesByDst(vg, genSyms[0].SymPK, []model.EdgeKindID{model.EdgeCalls}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(GenEncode): %v", err)
	}
	foundProdToGen := false
	for _, e := range genIn {
		if e.SrcPK == callSyms[0].SymPK && !e.IsCrossLayer {
			foundProdToGen = true
		}
	}
	if !foundProdToGen {
		t.Fatalf("expected non-cross-layer CallGen -> GenEncode edge in migrated v2 DB, got %+v", genIn)
	}

	// Test -> Production edge must remain IsCrossLayer=true.
	callInNonCross, err := v2Store.GetEdgesByDst(vg, callSyms[0].SymPK, []model.EdgeKindID{model.EdgeCalls, model.EdgeTests}, false)
	if err != nil {
		t.Fatalf("GetEdgesByDst(CallGen, non-cross): %v", err)
	}
	if len(callInNonCross) != 0 {
		t.Fatalf("expected TestCallGen -> CallGen to be cross-layer (excluded when includeCrossLayer=false), got %+v", callInNonCross)
	}
}

func setupSeededStore(t *testing.T) *Store {
	t.Helper()
	return setupSeededStoreAt(t, filepath.Join(t.TempDir(), "seeded.db"))
}

func setupSeededStoreAt(t *testing.T, dbPath string) *Store {
	t.Helper()
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}

	if err := st.InsertBuildConfig(model.BuildConfig{
		ConfigBit:   0,
		ConfigID:    "linux-amd64",
		BuildSystem: "go",
		ScopeDigest: "abc123",
	}); err != nil {
		t.Fatalf("InsertBuildConfig: %v", err)
	}

	poolSrc := []byte("package txpool\n\ntype Pool struct{}\nfunc (p *Pool) Promote() {\n\t// lock\n}\nfunc (p *Pool) Reset() {\n\tp.Promote()\n}\n")
	testSrc := []byte("package txpool\n\nimport \"testing\"\nfunc TestPoolPromote(t *testing.T) {}\n")

	poolFileID := identity.FileID(vg, "core/txpool/pool.go")
	testFileID := identity.FileID(vg, "core/txpool/pool_test.go")

	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: poolFileID, ViewGen: vg, FilePath: "core/txpool/pool.go", Language: "go", Layer: model.LayerProduction, Content: poolSrc},
		{FileID: testFileID, ViewGen: vg, FilePath: "core/txpool/pool_test.go", Language: "go", Layer: model.LayerTest, Content: testSrc},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	if err := st.InsertFileDeps([]model.FileDep{
		{ViewGen: vg, SrcFileID: testFileID, DepFileID: poolFileID, DepKind: "package_peer"},
	}); err != nil {
		t.Fatalf("InsertFileDeps: %v", err)
	}

	promoteID := "go:acme/core:(*Pool).Promote"
	resetID := "go:acme/core:(*Pool).Reset"
	testSymID := "go:acme/core:TestPoolPromote"
	promotePK := identity.SymPK(promoteID)
	resetPK := identity.SymPK(resetID)
	testPK := identity.SymPK(testSymID)

	promoteStart := strings.Index(string(poolSrc), "func (p *Pool) Promote()")
	promoteEnd := promoteStart + len("func (p *Pool) Promote() {\n\t// lock\n}")
	resetStart := strings.Index(string(poolSrc), "func (p *Pool) Reset()")
	resetEnd := resetStart + len("func (p *Pool) Reset() {\n\tp.Promote()\n}")

	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK:         promotePK,
			ViewGen:       vg,
			SymbolID:      promoteID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Method",
			Name:          "Promote",
			SimpleName:    "Promote",
			QualifiedName: "core.(*Pool).Promote",
			FileID:        poolFileID,
			StartLine:     4,
			EndLine:       6,
			StartByte:     promoteStart,
			EndByte:       promoteEnd,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			Authority:     0.91,
			IsReachable:   true,
		},
		{
			SymPK:         resetPK,
			ViewGen:       vg,
			SymbolID:      resetID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Method",
			Name:          "Reset",
			SimpleName:    "Reset",
			QualifiedName: "core.(*Pool).Reset",
			FileID:        poolFileID,
			StartLine:     7,
			EndLine:       9,
			StartByte:     resetStart,
			EndByte:       resetEnd,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			Authority:     0.45,
			IsReachable:   true,
		},
		{
			SymPK:         testPK,
			ViewGen:       vg,
			SymbolID:      testSymID,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Function",
			Name:          "TestPoolPromote",
			SimpleName:    "TestPoolPromote",
			QualifiedName: "core.TestPoolPromote",
			FileID:        testFileID,
			StartLine:     4,
			EndLine:       4,
			Layer:         model.LayerTest,
			Provenance:    model.TierCompilerVerified,
			IsReachable:   true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	if err := st.InsertEdges([]model.Edge{
		{ViewGen: vg, SrcPK: resetPK, DstPK: promotePK, KindID: model.EdgeCalls, Line: 8, Count: 1, Provenance: model.TierCompilerVerified},
		{ViewGen: vg, SrcPK: testPK, DstPK: promotePK, KindID: model.EdgeCalls, Line: 4, Count: 1, Provenance: model.TierCompilerVerified, IsCrossLayer: true},
	}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}

	if err := st.InsertStmtFacts([]model.StmtFact{
		{OwnerPK: promotePK, StmtOrd: 0, ParentOrd: -1, FactKind: model.FactLockAcq, StartLine: 5, EndLine: 5, MetaTag: "lock"},
		{OwnerPK: promotePK, StmtOrd: 1, ParentOrd: -1, FactKind: model.FactJumpReturn, StartLine: 6, EndLine: 6, MetaTag: "return"},
	}); err != nil {
		t.Fatalf("InsertStmtFacts: %v", err)
	}

	if err := st.InsertUnresolvedRefs([]model.UnresolvedRef{
		{ViewGen: vg, SrcPK: promotePK, Line: 5, WrittenTarget: "hook()", Reason: "dynamic"},
	}); err != nil {
		t.Fatalf("InsertUnresolvedRefs: %v", err)
	}

	if err := st.InsertReachEntries([]model.ReachEntry{
		{ViewGen: vg, TargetPK: promotePK, D1PKs: []int64{resetPK}, D3Count: 1},
	}); err != nil {
		t.Fatalf("InsertReachEntries: %v", err)
	}

	pr74, pr77 := 74, 77
	if err := st.InsertChangeRequests([]model.ChangeRequest{
		{CRID: "pr:acme/core#74", Repo: "acme/core", PRNumber: &pr74, Title: "Keep tip cache", IntentSummary: "Retain tip cache on reset", IntentSource: "pr", CommittedAt: 1700000100},
		{CRID: "pr:acme/core#77", Repo: "acme/core", PRNumber: &pr77, Title: "Later change", IntentSummary: "Post-cutoff PR", IntentSource: "pr", CommittedAt: 1700001000, ParentCRIDs: []string{"pr:acme/core#74"}},
	}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}

	if err := st.InsertSymbolChanges([]model.SymbolChange{
		{SymbolID: promoteID, CRID: "pr:acme/core#74", ChangeKind: "modified", LinesDelta: 4},
		{SymbolID: promoteID, CRID: "pr:acme/core#77", ChangeKind: "modified", LinesDelta: 2},
	}); err != nil {
		t.Fatalf("InsertSymbolChanges: %v", err)
	}

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "domain:#132", SourceKind: "invariant", Language: "go", Title: "Tip Cache Invariant", BodyText: "Do not delete tip cache on reset", Verified: true, EmbedModel: "minilm", Dims: 2, VecF32: []float32{0.5, 0.5}},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	if err := st.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "domain:#132", SymbolID: promoteID, Role: "constrains", Weight: 1.0, Provenance: "human_verified"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	if err := st.InsertSafetyFindings([]model.SafetyFinding{
		{ViewGen: vg, SymPK: promotePK, Category: "liveness", RuleID: "LOCK_ORDER_INVERSION", Severity: "high", FileLine: 5, EvidenceJSON: fmt.Sprintf(`{"sym":%q}`, promoteID), Provenance: model.TierStaticFlow},
	}); err != nil {
		t.Fatalf("InsertSafetyFindings: %v", err)
	}

	if err := st.SetManifest(map[string]string{"schema_version": "2.0", "engine": "graph", "ckg_version": "2.0.0"}); err != nil {
		t.Fatalf("SetManifest: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}
	return st
}

func TestStore_IdempotentMigration_V20ToV25(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_v20.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed a legacy v2.0 vector_chunks + chunk_symbol_links schema without v2.5 columns/tables.
	legacyDDL := `
CREATE TABLE vector_chunks (
  chunk_id    TEXT PRIMARY KEY,
  source_kind TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy')),
  language    TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL DEFAULT '',
  body_text   TEXT NOT NULL,
  verified    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL DEFAULT 0,
  embed_model TEXT NOT NULL,
  dims        INTEGER NOT NULL,
  vec_f32     BLOB NOT NULL
) WITHOUT ROWID;
CREATE TABLE chunk_symbol_links (
  chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
  symbol_id  TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests')),
  weight     REAL NOT NULL DEFAULT 1.0,
  provenance TEXT NOT NULL DEFAULT 'deterministic',
  PRIMARY KEY (chunk_id, symbol_id, role)
) WITHOUT ROWID;`
	if _, err := st.DB().Exec(legacyDDL); err != nil {
		t.Fatalf("seed legacy v2.0 DDL: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO vector_chunks (chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32)
		 VALUES ('legacy:1', 'invariant', 'go', 'LegacyTipCacheInvariant', 'Keep tip cache intact', 1, 1700000000, 'minilm', 2, ?)`,
		packFloat32s([]float32{0.6, 0.8}),
	); err != nil {
		t.Fatalf("insert legacy vector_chunk: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role, weight, provenance)
		 VALUES ('legacy:1', 'go:acme/core:(*Pool).Promote', 'constrains', 1.0, 'human_verified')`,
	); err != nil {
		t.Fatalf("insert legacy chunk_symbol_link: %v", err)
	}

	// Run Migrate twice to verify idempotency.
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate (1st): %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate (2nd): %v", err)
	}

	// Verify all v2.5 columns exist via PRAGMA table_info.
	rows, err := st.DB().Query(`PRAGMA table_info(vector_chunks)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = true
	}
	_ = rows.Close()
	for _, wantCol := range []string{
		"context_prefix", "search_tokens", "source_path", "commit_sha", "pr_number",
		"valid_from", "valid_until", "superseded_by", "recorded_at", "author_type",
		"rationale_slot", "linked_code_hash", "drift_status", "vec_int8", "vec_scale",
	} {
		if !cols[wantCol] {
			t.Fatalf("missing migrated column %q in vector_chunks", wantCol)
		}
	}

	// Verify pre-existing chunk & link survived upgrade without FK cascade loss.
	links, err := st.GetLinkedChunksForSymbol("go:acme/core:(*Pool).Promote", nil, 10)
	if err != nil || len(links) != 1 || links[0].Chunk.ChunkID != "legacy:1" {
		t.Fatalf("expected legacy link to survive migration, got %+v, err=%v", links, err)
	}
	if links[0].Chunk.AuthorType != "deterministic" || links[0].Chunk.DriftStatus != "fresh" {
		t.Fatalf("expected default author_type/drift_status on migrated row, got %+v", links[0].Chunk)
	}

	// Verify legacy chunk was backfilled into vector_chunks_fts.
	hits, err := st.SearchVectorChunksFTS("LegacyTipCacheInvariant", VectorChunkSearchFilter{})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "legacy:1" {
		t.Fatalf("expected backfilled FTS hit for legacy:1, got %+v, err=%v", hits, err)
	}

	// Verify new source_kind ('incident', 'decision') and new roles work post-migration.
	if err := st.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "inc:1", SourceKind: "incident", Title: "Outage root cause", BodyText: "Nil map panic", EmbedModel: "minilm", VecF32: []float32{0.1, 0.9}},
		{ChunkID: "dec:1", SourceKind: "decision", Title: "Guard nil map", BodyText: "Always initialize map", EmbedModel: "minilm", VecF32: []float32{0.2, 0.8}},
	}); err != nil {
		t.Fatalf("InsertVectorChunks new source_kind: %v", err)
	}
	if err := st.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "inc:1", SymbolID: "go:acme/core:(*Pool).Promote", Role: "fixes_regression"},
		{ChunkID: "dec:1", SymbolID: "go:acme/core:(*Pool).Promote", Role: "supersedes"},
		{ChunkID: "dec:1", SymbolID: "go:acme/core:(*Pool).Reset", Role: "warns_against"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks new roles: %v", err)
	}

	// Verify governance tables exist and accept inserts.
	if _, err := st.DB().Exec(
		`INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at) VALUES ('pd-1', 'Use WAL', 'WAL avoids lock contention', 'pending', 1700000000)`,
	); err != nil {
		t.Fatalf("insert pending_decisions: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at) VALUES ('pd-1', 'proposed', 'agent', 'bench', 1700000001)`,
	); err != nil {
		t.Fatalf("insert decision_audit_log: %v", err)
	}
}

func TestStore_VectorChunks_Quantization_And_MultilingualFTS(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	pr42 := 42
	chunks := []model.VectorChunk{
		{
			ChunkID:        "ko:1",
			SourceKind:     "invariant",
			Language:       "ko",
			Title:          "TxPool에서 검증하는 상태 불변식",
			ContextPrefix:  "core/txpool/pool.go",
			BodyText:       "Promote 호출 전에 nonce 순서를 검증해야 합니다",
			Verified:       true,
			CreatedAt:      1700000100,
			EmbedModel:     "test-embed",
			SourcePath:     "core/txpool/pool.go",
			CommitSHA:      "abc111",
			PRNumber:       &pr42,
			RationaleSlot:  "constraint",
			LinkedCodeHash: "hash-v1",
			VecF32:         []float32{0.0, 1.27, -0.635, 0.3175},
		},
		{
			ChunkID:    "ja:1",
			SourceKind: "decision",
			Language:   "ja",
			Title:      "policyEvaluatorのロール制限",
			BodyText:   "管理者ロールの権限検証を必須とする",
			Verified:   false,
			CreatedAt:  1700000200,
			EmbedModel: "test-embed",
			SourcePath: "auth/policy.go",
			VecF32:     []float32{0.5, -0.5, 0.25, -0.25},
		},
		{
			ChunkID:    "zh:1",
			SourceKind: "doc",
			Language:   "zh",
			Title:      "缓存校验 CacheValidator 逻辑",
			BodyText:   "提交前必须执行缓存一致性校验",
			Verified:   true,
			CreatedAt:  1700000300,
			EmbedModel: "test-embed",
			SourcePath: "cache/validator.go",
			VecF32:     []float32{-1.0, 0.2, 0.4, 0.8},
		},
	}
	if err := st.InsertVectorChunks(chunks); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	// Verify defaults, quantization, and hydration via GetVectorChunksByIDs.
	got, err := st.GetVectorChunksByIDs([]string{"zh:1", "ko:1", "missing:999"})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs: %v", err)
	}
	if len(got) != 2 || got[0].ChunkID != "zh:1" || got[1].ChunkID != "ko:1" {
		t.Fatalf("GetVectorChunksByIDs order/len mismatch: %+v", got)
	}
	ko := got[1]
	if ko.AuthorType != "deterministic" || ko.DriftStatus != "fresh" {
		t.Fatalf("unexpected defaults: author=%q drift=%q", ko.AuthorType, ko.DriftStatus)
	}
	if ko.ValidFrom != 1700000100 || ko.RecordedAt != 1700000100 {
		t.Fatalf("unexpected timestamps: valid_from=%d recorded_at=%d", ko.ValidFrom, ko.RecordedAt)
	}
	if ko.PRNumber == nil || *ko.PRNumber != 42 {
		t.Fatalf("PRNumber = %v, want 42", ko.PRNumber)
	}
	if len(ko.VecInt8) != 4 || ko.VecScale <= 0 {
		t.Fatalf("expected quantized VecInt8(len=4) and positive VecScale, got len=%d scale=%v", len(ko.VecInt8), ko.VecScale)
	}
	for i, orig := range chunks[0].VecF32 {
		dequant := float32(ko.VecInt8[i]) * ko.VecScale
		if diff := math.Abs(float64(orig - dequant)); diff > float64(ko.VecScale)+1e-5 {
			t.Fatalf("quantization error too large at %d: orig=%v dequant=%v scale=%v", i, orig, dequant, ko.VecScale)
		}
	}

	// Verify ListVectorChunkSlabs returns compact INT8 slabs.
	slabs, err := st.ListVectorChunkSlabs()
	if err != nil || len(slabs) != 3 {
		t.Fatalf("ListVectorChunkSlabs = len %d, err=%v; want 3", len(slabs), err)
	}
	if slabs[1].ChunkID != "ko:1" || len(slabs[1].VecInt8) != 4 || slabs[1].Dims != 4 {
		t.Fatalf("unexpected ko:1 slab: %+v", slabs[1])
	}

	// Multilingual & code-switching FTS queries.
	cases := []struct {
		name   string
		query  string
		filter VectorChunkSearchFilter
		wantID string
	}{
		{"korean_stem", "검증", VectorChunkSearchFilter{}, "ko:1"},
		{"korean_code_switch", "TxPool에서 검증", VectorChunkSearchFilter{}, "ko:1"},
		{"japanese_katakana", "ロール", VectorChunkSearchFilter{}, "ja:1"},
		{"japanese_code_switch", "policyEvaluator 権限", VectorChunkSearchFilter{}, "ja:1"},
		{"chinese_bigram", "缓存", VectorChunkSearchFilter{}, "zh:1"},
		{"chinese_code_switch", "CacheValidator 校验", VectorChunkSearchFilter{}, "zh:1"},
		{"filter_verified_only", "ロール", VectorChunkSearchFilter{VerifiedOnly: true}, ""},
		{"filter_source_kind", "검증", VectorChunkSearchFilter{SourceKinds: []string{"invariant"}}, "ko:1"},
		{"filter_source_kind_miss", "검증", VectorChunkSearchFilter{SourceKinds: []string{"doc"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits, err := st.SearchVectorChunksFTS(tc.query, tc.filter)
			if err != nil {
				t.Fatalf("SearchVectorChunksFTS(%q): %v", tc.query, err)
			}
			if tc.wantID == "" {
				if len(hits) != 0 {
					t.Fatalf("expected 0 hits for %q, got %+v", tc.query, hits)
				}
				return
			}
			if len(hits) == 0 || hits[0].ChunkID != tc.wantID {
				t.Fatalf("expected top hit %q for %q, got %+v", tc.wantID, tc.query, hits)
			}
			if hits[0].Score <= 0 {
				t.Fatalf("expected positive BM25 score, got %v", hits[0].Score)
			}
		})
	}
}

func TestStore_VectorChunks_BiTemporal_And_Supersede(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID:    "adr:v1",
			SourceKind: "adr",
			Title:      "Consensus Timeout Policy",
			BodyText:   "Timeout is 5s for block validation",
			CreatedAt:  1000,
			ValidFrom:  1000,
			EmbedModel: "m",
			VecF32:     []float32{1, 0},
		},
		{
			ChunkID:    "adr:v2",
			SourceKind: "adr",
			Title:      "Consensus Timeout Policy",
			BodyText:   "Timeout is 2s for block validation",
			CreatedAt:  2000,
			ValidFrom:  2000,
			EmbedModel: "m",
			VecF32:     []float32{0.9, 0.1},
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := st.SupersedeVectorChunk("adr:v1", "adr:v2", 2000); err != nil {
		t.Fatalf("SupersedeVectorChunk: %v", err)
	}

	// Anti-leakage at t=1500: adr:v1 was active, adr:v2 did not exist yet!
	at1500, err := st.SearchVectorChunksFTS("Consensus Timeout", VectorChunkSearchFilter{AsOfUnix: 1500})
	if err != nil {
		t.Fatalf("Search AsOfUnix=1500: %v", err)
	}
	if len(at1500) != 1 || at1500[0].ChunkID != "adr:v1" {
		t.Fatalf("AsOfUnix=1500 = %+v; want [adr:v1]", at1500)
	}

	// At t=2000: valid_until=2000 excludes adr:v1, valid_from=2000 includes adr:v2.
	at2000, err := st.SearchVectorChunksFTS("Consensus Timeout", VectorChunkSearchFilter{AsOfUnix: 2000})
	if err != nil {
		t.Fatalf("Search AsOfUnix=2000: %v", err)
	}
	if len(at2000) != 1 || at2000[0].ChunkID != "adr:v2" {
		t.Fatalf("AsOfUnix=2000 = %+v; want [adr:v2]", at2000)
	}

	// Latest (AsOfUnix=0, IncludeSuperseded=false): only adr:v2.
	latest, err := st.SearchVectorChunksFTS("Consensus Timeout", VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("Search latest: %v", err)
	}
	if len(latest) != 1 || latest[0].ChunkID != "adr:v2" {
		t.Fatalf("latest = %+v; want [adr:v2]", latest)
	}

	// IncludeSuperseded=true returns both.
	all, err := st.SearchVectorChunksFTS("Consensus Timeout", VectorChunkSearchFilter{IncludeSuperseded: true})
	if err != nil {
		t.Fatalf("Search IncludeSuperseded: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("IncludeSuperseded = %+v; want 2 hits", all)
	}
}

func TestStore_VectorChunks_DriftDetection(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	symID := "go:acme/core:(*Pool).Promote"
	supUntil := int64(500)
	if err := st.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "code:1", SourceKind: "code", Title: "Promote", BodyText: "func Promote()", LinkedCodeHash: "hash-old", EmbedModel: "m", VecF32: []float32{1, 0}},
		{ChunkID: "inv:fresh", SourceKind: "invariant", Title: "Inv1", BodyText: "Must hold", LinkedCodeHash: "hash-old", EmbedModel: "m", VecF32: []float32{1, 0}},
		{ChunkID: "inv:nohash", SourceKind: "invariant", Title: "Inv2", BodyText: "General rule", LinkedCodeHash: "", EmbedModel: "m", VecF32: []float32{1, 0}},
		{ChunkID: "dec:sup", SourceKind: "decision", Title: "OldDec", BodyText: "Superseded", LinkedCodeHash: "hash-old", ValidUntil: &supUntil, SupersededBy: "dec:new", DriftStatus: "superseded", EmbedModel: "m", VecF32: []float32{1, 0}},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := st.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "code:1", SymbolID: symID, Role: "defines"},
		{ChunkID: "inv:fresh", SymbolID: symID, Role: "constrains"},
		{ChunkID: "inv:nohash", SymbolID: symID, Role: "constrains"},
		{ChunkID: "dec:sup", SymbolID: symID, Role: "motivates"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	// Same hash marks nothing.
	n, err := st.MarkDriftSuspectBySymbol(symID, "hash-old")
	if err != nil || n != 0 {
		t.Fatalf("MarkDriftSuspectBySymbol(same hash) = (%d, %v); want (0, nil)", n, err)
	}

	// New hash marks ONLY inv:fresh (not code:1, not inv:nohash, not dec:sup).
	n, err = st.MarkDriftSuspectBySymbol(symID, "hash-new")
	if err != nil || n != 1 {
		t.Fatalf("MarkDriftSuspectBySymbol(new hash) = (%d, %v); want (1, nil)", n, err)
	}

	chunks, err := st.GetVectorChunksByIDs([]string{"code:1", "inv:fresh", "inv:nohash", "dec:sup"})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs: %v", err)
	}
	statusByID := make(map[string]string, len(chunks))
	for _, ch := range chunks {
		statusByID[ch.ChunkID] = ch.DriftStatus
	}
	if statusByID["inv:fresh"] != "suspect_drift" {
		t.Fatalf("inv:fresh drift_status = %q; want suspect_drift", statusByID["inv:fresh"])
	}
	if statusByID["code:1"] != "fresh" || statusByID["inv:nohash"] != "fresh" || statusByID["dec:sup"] != "superseded" {
		t.Fatalf("unexpected drift statuses: %+v", statusByID)
	}
}

func TestStore_VectorChunks_DeleteByPath_And_PurgeZeroZombies(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	vg, err := st.BeginViewGen(0, "c1", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	liveSym := "go:acme/pkg:LiveFunc"
	deadSym := "go:acme/pkg:DeletedFunc"
	if err := st.InsertSymbols([]model.Symbol{
		{
			ViewGen:       vg,
			SymbolID:      liveSym,
			Language:      "go",
			Kind:          "callable",
			LangKind:      "Function",
			Name:          "LiveFunc",
			SimpleName:    "LiveFunc",
			QualifiedName: "pkg.LiveFunc",
			Layer:         model.LayerProduction,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{ChunkID: "path:a1", SourceKind: "code", SourcePath: "pkg/a.go", Title: "AlphaNeedle", BodyText: "alpha body", EmbedModel: "m", VecF32: []float32{1, 0}},
		{ChunkID: "path:b1", SourceKind: "code", SourcePath: "pkg/b.go", Title: "BetaHammer", BodyText: "beta body", EmbedModel: "m", VecF32: []float32{0, 1}},
		{ChunkID: "code:zombie", SourceKind: "code", SourcePath: "pkg/c.go", Title: "ZombieWidget", BodyText: "deleted func body", EmbedModel: "m", VecF32: []float32{0.5, 0.5}},
		{ChunkID: "rat:keep", SourceKind: "invariant", SourcePath: "docs/adr.md", Title: "RationaleAnchor", BodyText: "keep rationale even if symbol deleted", EmbedModel: "m", VecF32: []float32{0.3, 0.7}},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}
	if err := st.InsertChunkSymbolLinks([]model.ChunkSymbolLink{
		{ChunkID: "path:a1", SymbolID: liveSym, Role: "defines"},
		{ChunkID: "path:b1", SymbolID: liveSym, Role: "defines"},
		{ChunkID: "code:zombie", SymbolID: deadSym, Role: "defines"},
		{ChunkID: "rat:keep", SymbolID: deadSym, Role: "constrains"},
	}); err != nil {
		t.Fatalf("InsertChunkSymbolLinks: %v", err)
	}

	// Empty path guard must not delete anything.
	if n, err := st.DeleteVectorChunksByPath(""); err != nil || n != 0 {
		t.Fatalf("DeleteVectorChunksByPath(\"\") = (%d, %v); want (0, nil)", n, err)
	}

	// DeleteVectorChunksByPath removes path:a1 from chunks, FTS, and links.
	deleted, err := st.DeleteVectorChunksByPath("pkg/a.go")
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteVectorChunksByPath(pkg/a.go) = (%d, %v); want (1, nil)", deleted, err)
	}
	if hits, err := st.SearchVectorChunksFTS("AlphaNeedle", VectorChunkSearchFilter{}); err != nil || len(hits) != 0 {
		t.Fatalf("expected AlphaNeedle removed from FTS, got %+v, err=%v", hits, err)
	}

	// PurgeDanglingChunkSymbolLinks removes links to deadSym and deletes zombie code chunk (but keeps rationale chunk).
	purged, err := st.PurgeDanglingChunkSymbolLinks(vg)
	if err != nil {
		t.Fatalf("PurgeDanglingChunkSymbolLinks: %v", err)
	}
	if purged != 3 {
		// 2 dangling links (code:zombie, rat:keep) + 1 zombie code chunk (code:zombie) = 3
		t.Fatalf("PurgeDanglingChunkSymbolLinks = %d; want 3", purged)
	}
	if hits, err := st.SearchVectorChunksFTS("ZombieWidget", VectorChunkSearchFilter{}); err != nil || len(hits) != 0 {
		t.Fatalf("expected ZombieWidget purged from FTS, got %+v, err=%v", hits, err)
	}
	remaining, err := st.GetVectorChunksByIDs([]string{"path:a1", "path:b1", "code:zombie", "rat:keep"})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs: %v", err)
	}
	if len(remaining) != 2 || remaining[0].ChunkID != "path:b1" || remaining[1].ChunkID != "rat:keep" {
		t.Fatalf("unexpected remaining chunks after purge: %+v", remaining)
	}

	// DeleteVectorChunk removes path:b1 cleanly.
	if err := st.DeleteVectorChunk("path:b1"); err != nil {
		t.Fatalf("DeleteVectorChunk: %v", err)
	}
	if hits, err := st.SearchVectorChunksFTS("BetaHammer", VectorChunkSearchFilter{}); err != nil || len(hits) != 0 {
		t.Fatalf("expected BetaHammer removed from FTS, got %+v, err=%v", hits, err)
	}
}

func openMigratedTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}
	return st
}

func TestDecisionAuditLog_AppendOnlyTriggers_And_IdempotentMigrate(t *testing.T) {
	// 1. Fresh DB via Migrate() enforces append-only triggers.
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if _, err := st.DB().Exec(
		`INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at)
		 VALUES ('pd-audit-1', 'Audit Test', 'Body', 'pending', 1700000000)`,
	); err != nil {
		t.Fatalf("insert pending_decisions: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at)
		 VALUES ('pd-audit-1', 'proposed', 'agent', 'initial', 1700000001)`,
	); err != nil {
		t.Fatalf("insert decision_audit_log: %v", err)
	}

	_, err := st.DB().Exec(`UPDATE decision_audit_log SET action = 'tampered' WHERE decision_id = 'pd-audit-1'`)
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected UPDATE to fail with 'append-only', got err=%v", err)
	}

	_, err = st.DB().Exec(`DELETE FROM decision_audit_log WHERE decision_id = 'pd-audit-1'`)
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected DELETE to fail with 'append-only', got err=%v", err)
	}

	// 2. Existing DB that pre-dates triggers gets them idempotently on Migrate().
	legacyDBPath := filepath.Join(t.TempDir(), "legacy_audit.db")
	legacySt, err := Open(legacyDBPath)
	if err != nil {
		t.Fatalf("Open legacy: %v", err)
	}
	defer func() { _ = legacySt.Close() }()

	if _, err := legacySt.DB().Exec(`
CREATE TABLE pending_decisions (
  decision_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  body_text TEXT NOT NULL,
  rationale_slot TEXT NOT NULL DEFAULT '',
  symbol_ids_json TEXT NOT NULL DEFAULT '[]',
  supersedes_chunk_id TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL DEFAULT '',
  proposer TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending',
  conflict_warnings_json TEXT NOT NULL DEFAULT '[]',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0,
  reviewed_at INTEGER,
  reviewer TEXT NOT NULL DEFAULT '',
  review_note TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE decision_audit_log (
  audit_id INTEGER PRIMARY KEY AUTOINCREMENT,
  decision_id TEXT NOT NULL REFERENCES pending_decisions(decision_id) ON DELETE CASCADE,
  action TEXT NOT NULL,
  actor TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at)
VALUES ('pd-old', 'Legacy', 'Old body', 'pending', 1700000000);
INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at)
VALUES ('pd-old', 'proposed', 'agent', 'old', 1700000001);
`); err != nil {
		t.Fatalf("seed legacy audit tables: %v", err)
	}

	if err := legacySt.Migrate(); err != nil {
		t.Fatalf("Migrate (1st) on legacy DB: %v", err)
	}
	if err := legacySt.Migrate(); err != nil {
		t.Fatalf("Migrate (2nd) idempotent on legacy DB: %v", err)
	}

	if _, err := legacySt.DB().Exec(`UPDATE decision_audit_log SET reason = 'rewritten' WHERE decision_id = 'pd-old'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected migrated legacy DB UPDATE to fail with 'append-only', got err=%v", err)
	}
	if _, err := legacySt.DB().Exec(`DELETE FROM decision_audit_log WHERE decision_id = 'pd-old'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected migrated legacy DB DELETE to fail with 'append-only', got err=%v", err)
	}
}

func TestVectorChunks_SearchTokensAlwaysMergeBodyText(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID:      "chunk:merged-tokens",
			SourceKind:   "decision",
			Title:        "Quorum Check",
			BodyText:     "Validate cryptographic finality signature before committing block",
			SearchTokens: "alias_tag",
			EmbedModel:   "m",
			VecF32:       []float32{1, 0},
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	aliasHits, err := st.SearchVectorChunksFTS("alias_tag", VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(alias_tag): %v", err)
	}
	if len(aliasHits) != 1 || aliasHits[0].ChunkID != "chunk:merged-tokens" {
		t.Fatalf("expected hit for custom SearchTokens 'alias_tag', got %+v", aliasHits)
	}

	bodyHits, err := st.SearchVectorChunksFTS("cryptographic finality", VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(cryptographic finality): %v", err)
	}
	if len(bodyHits) != 1 || bodyHits[0].ChunkID != "chunk:merged-tokens" {
		t.Fatalf("expected hit for BodyText words 'cryptographic finality', got %+v", bodyHits)
	}
}

func TestVectorChunks_BulkFTSSync_NoDuplicates_And_Fast(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	const totalChunks = 2000
	batch := make([]model.VectorChunk, totalChunks)
	for i := 0; i < totalChunks; i++ {
		body := fmt.Sprintf("pipeline step %d", i)
		if i == 0 {
			body = "obsoletealphaonly executes deterministic pipeline step"
		}
		batch[i] = model.VectorChunk{
			ChunkID:    fmt.Sprintf("bulk:%04d", i),
			SourceKind: "code",
			Title:      fmt.Sprintf("symbol%04d", i),
			BodyText:   body,
			EmbedModel: "m",
			VecF32:     []float32{1, 0},
		}
	}

	startCold := time.Now()
	if err := st.InsertVectorChunks(batch); err != nil {
		t.Fatalf("InsertVectorChunks(2000 cold): %v", err)
	}
	coldElapsed := time.Since(startCold)
	t.Logf("InsertVectorChunks 2000 cold elapsed: %v", coldElapsed)
	if coldElapsed > 10*time.Second {
		t.Fatalf("cold bulk insert of 2000 chunks took %v (> 10s)", coldElapsed)
	}

	assertExactFTSCount := func(want int) {
		t.Helper()
		var ftsCount, vcCount int
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM vector_chunks_fts`).Scan(&ftsCount); err != nil {
			t.Fatalf("count vector_chunks_fts: %v", err)
		}
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM vector_chunks`).Scan(&vcCount); err != nil {
			t.Fatalf("count vector_chunks: %v", err)
		}
		if vcCount != want || ftsCount != want {
			t.Fatalf("row count mismatch: vector_chunks=%d vector_chunks_fts=%d, want=%d", vcCount, ftsCount, want)
		}
	}
	assertExactFTSCount(totalChunks)

	// Incremental update of 10 existing chunks must delete old FTS rows only for those 10 and avoid duplicates.
	updates := make([]model.VectorChunk, 10)
	for i := 0; i < 10; i++ {
		body := fmt.Sprintf("updated step %d", i)
		if i == 0 {
			body = "refactoredbetaonly replaces previous logic"
		}
		updates[i] = model.VectorChunk{
			ChunkID:    fmt.Sprintf("bulk:%04d", i),
			SourceKind: "code",
			Title:      fmt.Sprintf("updated%04d", i),
			BodyText:   body,
			EmbedModel: "m",
			VecF32:     []float32{0, 1},
		}
	}
	startUpd := time.Now()
	if err := st.InsertVectorChunks(updates); err != nil {
		t.Fatalf("InsertVectorChunks(10 updates): %v", err)
	}
	updElapsed := time.Since(startUpd)
	t.Logf("InsertVectorChunks 10 updates over 2000 rows elapsed: %v", updElapsed)
	if updElapsed > 5*time.Second {
		t.Fatalf("incremental update of 10 chunks took %v (> 5s)", updElapsed)
	}
	assertExactFTSCount(totalChunks)

	// Old token for updated chunk 0 should no longer match; new token should match.
	oldHits, err := st.SearchVectorChunksFTS("obsoletealphaonly", VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(old): %v", err)
	}
	if len(oldHits) != 0 {
		t.Fatalf("expected 0 hits for replaced body token, got %+v", oldHits)
	}
	newHits, err := st.SearchVectorChunksFTS("refactoredbetaonly", VectorChunkSearchFilter{})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(new): %v", err)
	}
	if len(newHits) != 1 || newHits[0].ChunkID != "bulk:0000" {
		t.Fatalf("expected [bulk:0000] for updated body token, got %+v", newHits)
	}

	// Incremental update of >100 existing chunks exercises single-pass FTS rebuild path.
	bulkUpdates := make([]model.VectorChunk, 120)
	for i := 0; i < 120; i++ {
		body := fmt.Sprintf("mass updated step %d", i+100)
		if i == 50 {
			body = "massrebuilduniquealpha verified"
		}
		bulkUpdates[i] = model.VectorChunk{
			ChunkID:    fmt.Sprintf("bulk:%04d", i+100),
			SourceKind: "code",
			Title:      fmt.Sprintf("massupdated%04d", i+100),
			BodyText:   body,
			EmbedModel: "m",
			VecF32:     []float32{0.5, 0.5},
		}
	}
	if err := st.InsertVectorChunks(bulkUpdates); err != nil {
		t.Fatalf("InsertVectorChunks(120 updates): %v", err)
	}
	assertExactFTSCount(totalChunks)

	massHits, err := st.SearchVectorChunksFTS("massrebuilduniquealpha", VectorChunkSearchFilter{})
	if err != nil || len(massHits) != 1 || massHits[0].ChunkID != "bulk:0150" {
		t.Fatalf("expected [bulk:0150] after bulk FTS rebuild path, got %+v, err=%v", massHits, err)
	}

	// Explicit RebuildVectorChunksFTS preserves exact row count.
	if err := st.RebuildVectorChunksFTS(); err != nil {
		t.Fatalf("RebuildVectorChunksFTS: %v", err)
	}
	assertExactFTSCount(totalChunks)
}

func TestStore_IncrementalHelpers_PreserveHumanDecisions(t *testing.T) {
	st := openMigratedTestStore(t)
	defer func() { _ = st.Close() }()

	if err := st.InsertChangeRequests([]model.ChangeRequest{
		{CRID: "commit:11111111", Title: "first", IntentSource: "commit_msg", CommittedAt: 1700000001},
		{CRID: "commit:22222222", Title: "second", IntentSource: "commit_msg", CommittedAt: 1700000002, ParentCRIDs: []string{"commit:11111111"}},
	}); err != nil {
		t.Fatalf("InsertChangeRequests: %v", err)
	}
	crIDs, err := st.ListChangeRequestIDs()
	if err != nil {
		t.Fatalf("ListChangeRequestIDs: %v", err)
	}
	if len(crIDs) != 2 {
		t.Fatalf("expected 2 CR IDs, got %d: %+v", len(crIDs), crIDs)
	}

	if err := st.InsertVectorChunks([]model.VectorChunk{
		{
			ChunkID:    "code:sym-a",
			SourceKind: "code",
			SourcePath: "pkg/calc/calc.go",
			Title:      "Add",
			BodyText:   "func Add(a, b int) int { return a + b }",
			AuthorType: "deterministic",
			EmbedModel: "qwen3-embedding:4b",
			Dims:       4,
			VecF32:     []float32{1, 0, 0, 0},
		},
		{
			ChunkID:    "invariant:pkg/calc/calc.go:1",
			SourceKind: "invariant",
			SourcePath: "pkg/calc/calc.go",
			Title:      "Add invariant",
			BodyText:   "never delete Add",
			AuthorType: "deterministic",
			EmbedModel: "qwen3-embedding:4b",
			Dims:       4,
			VecF32:     []float32{0, 1, 0, 0},
		},
		{
			ChunkID:    "decision:dec-keep",
			SourceKind: "decision",
			SourcePath: "pkg/calc/calc.go",
			Title:      "Human approved decision",
			BodyText:   "Keep arithmetic pure for determinism",
			AuthorType: "human_verified",
			Verified:   true,
			EmbedModel: "qwen3-embedding:4b",
			Dims:       4,
			VecF32:     []float32{0, 0, 1, 0},
		},
	}); err != nil {
		t.Fatalf("InsertVectorChunks: %v", err)
	}

	modelName, dims, total, err := st.DetectVectorEmbedConfig()
	if err != nil {
		t.Fatalf("DetectVectorEmbedConfig: %v", err)
	}
	if modelName != "qwen3-embedding:4b" || dims != 4 || total != 3 {
		t.Fatalf("DetectVectorEmbedConfig = (%q, %d, %d), want (qwen3-embedding:4b, 4, 3)", modelName, dims, total)
	}

	deleted, err := st.DeleteDeterministicVectorChunksByPathAndKinds("pkg/calc/calc.go", []string{"code", "invariant", "constraint"})
	if err != nil {
		t.Fatalf("DeleteDeterministicVectorChunksByPathAndKinds: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}

	rem, err := st.GetVectorChunksByIDs([]string{"code:sym-a", "invariant:pkg/calc/calc.go:1", "decision:dec-keep"})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs: %v", err)
	}
	if len(rem) != 1 || rem[0].ChunkID != "decision:dec-keep" {
		t.Fatalf("expected only human_verified decision:dec-keep to survive, got %+v", rem)
	}
}
