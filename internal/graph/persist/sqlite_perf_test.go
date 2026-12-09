package persist

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

func seedPerfDB(t *testing.T) (string, *sqliteStore) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "perf.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}

	nodes := []types.Node{
		{ID: "file_go_1_______", Type: types.NodeFile, Name: "a.go", QualifiedName: "file:pkg/a.go", FilePath: "pkg/a.go", StartLine: 1, EndLine: 20, StartByte: 0, EndByte: 100, Language: "go", Confidence: types.ConfExtracted},
		{ID: "func_a1_________", Type: types.NodeFunction, Name: "Alpha", QualifiedName: "pkg.Alpha", FilePath: "pkg/a.go", StartLine: 3, EndLine: 10, StartByte: 10, EndByte: 50, Language: "go", Signature: "func Alpha()", Confidence: types.ConfExtracted},
		{ID: "func_a2_________", Type: types.NodeFunction, Name: "Beta", QualifiedName: "pkg.Beta", FilePath: "pkg/a.go", StartLine: 12, EndLine: 18, StartByte: 55, EndByte: 95, Language: "go", Signature: "func Beta()", Confidence: types.ConfExtracted},
		{ID: "file_ts_1_______", Type: types.NodeFile, Name: "b.ts", QualifiedName: "file:web/b.ts", FilePath: "web/b.ts", StartLine: 1, EndLine: 12, StartByte: 0, EndByte: 80, Language: "ts", Confidence: types.ConfExtracted},
		{ID: "func_ts1________", Type: types.NodeFunction, Name: "render", QualifiedName: "web.render", FilePath: "web/b.ts", StartLine: 2, EndLine: 10, StartByte: 5, EndByte: 75, Language: "ts", Signature: "function render()", Confidence: types.ConfExtracted},
		// Historical hunk in a deleted file must NOT be returned by BatchAllCode (no File node).
		{ID: "hunk_old________", Type: types.NodeHunk, Name: "old.go", QualifiedName: "hunk:old.go:0", FilePath: "deleted/old.go", StartLine: 1, EndLine: 5, StartByte: 0, EndByte: 1, Language: "go", Confidence: types.ConfExtracted},
		// File without blobs to verify empty-map parity with BlobsByFilePath.
		{ID: "file_sol_1______", Type: types.NodeFile, Name: "c.sol", QualifiedName: "file:sol/c.sol", FilePath: "sol/c.sol", StartLine: 1, EndLine: 5, StartByte: 0, EndByte: 20, Language: "sol", Confidence: types.ConfExtracted},
	}
	if err := st.InsertNodes(nodes); err != nil {
		_ = st.Close()
		t.Fatalf("InsertNodes: %v", err)
	}
	blobs := map[string][]byte{
		"file_go_1_______": []byte("package pkg\nfunc Alpha() {}\nfunc Beta() {}\n"),
		"func_a1_________": []byte("func Alpha() { Beta() }"),
		"func_a2_________": []byte("func Beta() {}"),
		"func_ts1________": []byte("export function render() { return 1 }"),
		"hunk_old________": []byte("old hunk"),
	}
	if err := st.InsertBlobs(blobs); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBlobs: %v", err)
	}
	edges := []types.Edge{
		{Src: "func_a1_________", Dst: "func_a2_________", Type: types.EdgeCalls, FilePath: "pkg/a.go", Line: 4, Count: 1, Confidence: types.ConfExtracted},
		{Src: "func_a2_________", Dst: "func_ts1________", Type: types.EdgeInvokes, FilePath: "pkg/a.go", Line: 13, Count: 1, Confidence: types.ConfInferred, DispatchKind: "interface_method"},
	}
	if err := st.InsertEdges(edges); err != nil {
		_ = st.Close()
		t.Fatalf("InsertEdges: %v", err)
	}
	return dbPath, st
}

func TestPRAGMAsAppliedOpenAndReadOnly(t *testing.T) {
	dbPath, rw := seedPerfDB(t)
	check := func(label string, s *sqliteStore) {
		t.Helper()
		var cacheSize int
		if err := s.db.QueryRow("PRAGMA cache_size").Scan(&cacheSize); err != nil {
			t.Fatalf("%s PRAGMA cache_size: %v", label, err)
		}
		if cacheSize != -65536 {
			t.Errorf("%s cache_size = %d, want -65536", label, cacheSize)
		}
		var tempStore int
		if err := s.db.QueryRow("PRAGMA temp_store").Scan(&tempStore); err != nil {
			t.Fatalf("%s PRAGMA temp_store: %v", label, err)
		}
		if tempStore != 2 { // MEMORY
			t.Errorf("%s temp_store = %d, want 2 (MEMORY)", label, tempStore)
		}
		var mmapSize int64
		if err := s.db.QueryRow("PRAGMA mmap_size").Scan(&mmapSize); err != nil {
			t.Fatalf("%s PRAGMA mmap_size: %v", label, err)
		}
		if mmapSize <= 0 {
			t.Errorf("%s mmap_size = %d, want > 0", label, mmapSize)
		}
	}
	check("Open", rw)
	if err := rw.Close(); err != nil {
		t.Fatalf("Close rw: %v", err)
	}

	ro, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()
	check("OpenReadOnly", ro)
}

func TestExplainQueryPlanUsesCoveringIndexes(t *testing.T) {
	_, st := seedPerfDB(t)
	defer func() { _ = st.Close() }()

	explain := func(query string, args ...any) string {
		rows, err := st.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN %s: %v", query, err)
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
		return strings.Join(details, " | ")
	}

	calleePlan := explain(
		`SELECT id, src, dst, type, line, count, dispatch_kind FROM edges WHERE src = ? AND type = ?`,
		"func_a1_________", "calls",
	)
	t.Logf("callee EXPLAIN QUERY PLAN: %s", calleePlan)
	if !strings.Contains(calleePlan, "USING COVERING INDEX idx_edges_src_type_line") {
		t.Errorf("callee query plan = %q, want USING COVERING INDEX idx_edges_src_type_line", calleePlan)
	}

	callerPlan := explain(
		`SELECT id, src, dst, type, line, count, dispatch_kind FROM edges WHERE dst = ? AND type = ?`,
		"func_a2_________", "calls",
	)
	t.Logf("caller EXPLAIN QUERY PLAN: %s", callerPlan)
	if !strings.Contains(callerPlan, "USING COVERING INDEX idx_edges_dst_type_line") {
		t.Errorf("caller query plan = %q, want USING COVERING INDEX idx_edges_dst_type_line", callerPlan)
	}

	// Verify idempotent re-Migrate upgrades existing DBs without error.
	if err := st.Migrate(); err != nil {
		t.Fatalf("re-Migrate: %v", err)
	}
}

func TestPrepareCachedReuseAndClose(t *testing.T) {
	_, st := seedPerfDB(t)

	const q = `SELECT source FROM blobs WHERE node_id = ?`
	s1, err := st.prepareCached(q)
	if err != nil {
		t.Fatalf("prepareCached 1: %v", err)
	}
	s2, err := st.prepareCached(q)
	if err != nil {
		t.Fatalf("prepareCached 2: %v", err)
	}
	if s1 != s2 {
		t.Errorf("prepareCached did not reuse statement pointer: %p vs %p", s1, s2)
	}
	if got := st.stmts.len(); got != 1 {
		t.Errorf("stmt cache len = %d, want 1", got)
	}

	// Concurrent reads via cached helpers.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := st.getBlobCached("func_a1_________")
			if err != nil || !bytes.Contains(b, []byte("Alpha")) {
				t.Errorf("getBlobCached = %q, err=%v", b, err)
			}
			nd, err := st.getNodeCached("func_a2_________")
			if err != nil || nd.QualifiedName != "pkg.Beta" {
				t.Errorf("getNodeCached = %+v, err=%v", nd, err)
			}
		}()
	}
	wg.Wait()

	if got := st.stmts.len(); got != 2 {
		t.Errorf("stmt cache len after helpers = %d, want 2", got)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := st.stmts.len(); got != 0 {
		t.Errorf("stmt cache len after Close = %d, want 0", got)
	}
	if _, err := st.prepareCached(q); err != sql.ErrConnDone {
		t.Errorf("prepareCached after Close err = %v, want sql.ErrConnDone", err)
	}
}

func TestBatchAllCodeParity(t *testing.T) {
	_, st := seedPerfDB(t)
	defer func() { _ = st.Close() }()

	langs := []string{"go", "sol", "ts", "js"}
	gotNodes, gotBlobs, err := st.BatchAllCode(langs)
	if err != nil {
		t.Fatalf("BatchAllCode: %v", err)
	}

	wantNodes := make(map[string][]types.Node)
	wantBlobs := make(map[string]map[string][]byte)
	seen := make(map[string]bool)
	for _, lang := range langs {
		files, err := st.DistinctFilePaths(lang)
		if err != nil {
			t.Fatalf("DistinctFilePaths(%s): %v", lang, err)
		}
		for _, f := range files {
			if seen[f] {
				continue
			}
			seen[f] = true
			ns, err := st.NodesByFilePath(f)
			if err != nil {
				t.Fatalf("NodesByFilePath(%s): %v", f, err)
			}
			bs, err := st.BlobsByFilePath(f)
			if err != nil {
				t.Fatalf("BlobsByFilePath(%s): %v", f, err)
			}
			wantNodes[f] = ns
			wantBlobs[f] = bs
		}
	}

	if !reflect.DeepEqual(gotNodes, wantNodes) {
		t.Errorf("BatchAllCode nodes mismatch:\ngot:  %+v\nwant: %+v", gotNodes, wantNodes)
	}
	if !reflect.DeepEqual(gotBlobs, wantBlobs) {
		t.Errorf("BatchAllCode blobs mismatch:\ngot:  %+v\nwant: %+v", gotBlobs, wantBlobs)
	}
	if _, hasDeleted := gotNodes["deleted/old.go"]; hasDeleted {
		t.Errorf("BatchAllCode unexpectedly included hunk-only file deleted/old.go")
	}
}
