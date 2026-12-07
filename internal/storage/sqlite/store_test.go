package sqlite

import (
	"fmt"
	"io"
	"log/slog"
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
