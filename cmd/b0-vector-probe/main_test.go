package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/vector/embed/mock"
	"github.com/0xmhha/knowledge-system/internal/vector/manifest"
	"github.com/0xmhha/knowledge-system/internal/vector/store/sqlitevec"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

func frozenFixture(t *testing.T) (string, types.Embedder, types.Filter) {
	t.Helper()
	root := t.TempDir()
	embedding := mock.Default()
	ctx := context.Background()
	store, err := sqlitevec.Open(filepath.Join(root, "vector.db"), embedding.Dimension())
	if err != nil {
		t.Fatal(err)
	}
	q, err := embedding.Embed(ctx, []string{"Alpha route"})
	if err != nil {
		t.Fatal(err)
	}
	var chunks []types.Chunk
	var vectors [][]float32
	for _, entry := range []struct {
		id, path string
		eligible bool
	}{
		{"e1", "src/one.go", true}, {"e2", "src/two.go", true}, {"e3", "src/three.go", true},
		{"d1", "src/distractor/one.go", false}, {"d2", "src/distractor/two.go", false}, {"d3", "src/distractor/three.go", false},
		{"t1", "src/helper_test.go", false},
	} {
		chunk := types.Chunk{ID: entry.id, File: entry.path, StartLine: 3, EndLine: 3, Language: "go", SymbolKind: types.KindFunction, ChunkKind: types.ChunkSymbol, CommitHash: strings.Repeat("1", 40), Text: "synthetic source", ContentSHA256: types.ContentSHA256("synthetic source")}
		vector := append([]float32(nil), q[0]...)
		if entry.eligible {
			for i := range vector {
				vector[i] = -vector[i]
			}
		}
		chunks = append(chunks, chunk)
		vectors = append(vectors, vector)
	}
	if err := store.Upsert(ctx, chunks, vectors); err != nil {
		t.Fatal(err)
	}
	if err := store.SetManifest(ctx, map[string]string{"embedding_checksum": embedding.Identity().Checksum()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	digest, err := fileHash(filepath.Join(root, "vector.db"))
	if err != nil {
		t.Fatal(err)
	}
	metadata := manifest.Manifest{EmbeddingChecksum: embedding.Identity().Checksum(), EmbeddingDim: embedding.Dimension(), DBSHA256: digest}
	raw, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return root, embedding, types.Filter{Language: "go", PathGlob: "src/*.go", SymbolKinds: []types.SymbolKind{types.KindFunction}, ChunkKinds: []types.ChunkKind{types.ChunkSymbol}, ExcludeTests: true}
}

func TestProbeUsesSameStoredVectorsForFilterOracleAndBudget(t *testing.T) {
	root, embedding, filter := frozenFixture(t)
	report, err := probe(context.Background(), root, "Alpha route", filter, 3, 2, embedding)
	if err != nil {
		t.Fatal(err)
	}
	if !report.ExactAgreement || report.Oracle.EligibleCount != 3 || len(report.Filtered.Hits) != 3 {
		t.Fatalf("wrong filter/oracle: %+v", report)
	}
	if report.Budget.Status != sqlitevec.SearchIncomplete || report.Budget.Reason != "candidate_limit" {
		t.Fatalf("budget masqueraded as success: %+v", report.Budget)
	}
	if !report.SparseFixtureQualified {
		t.Fatal("unfiltered nearest distractors did not qualify the sparse fixture")
	}
	for i, id := range []string{"e1", "e2", "e3"} {
		if report.Oracle.Hits[i].ID != id || report.Filtered.Hits[i].Chunk.ID != id {
			t.Fatal("exact tie order differs")
		}
	}
	if report.DatabaseSHA256Before != report.DatabaseSHA256After || !report.IdentityVerifiedAfter {
		t.Fatal("input/model guard missing")
	}
	if report.QualityMetrics != nil {
		t.Fatal("probe invented B0 quality metrics")
	}
}

func TestProbeRejectsUnsealedWalOutsidePublishedHash(t *testing.T) {
	root, embedding, filter := frozenFixture(t)
	if err := os.WriteFile(filepath.Join(root, "vector.db-wal"), []byte("unsealed WAL bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := probe(context.Background(), root, "Alpha route", filter, 3, 2, embedding)
	if err == nil || !strings.Contains(report.Error, "unsealed") {
		t.Fatalf("unhashed WAL accepted: %+v %v", report, err)
	}
}

func TestFilterRefusesUnknownAndTrailingInput(t *testing.T) {
	for _, raw := range []string{`{"langauge":"go"}`, `{"language":"go"} {}`} {
		if _, err := parseFilter([]byte(raw)); err == nil {
			t.Fatalf("invalid filter accepted: %s", raw)
		}
	}
	if filter, err := parseFilter([]byte(`{"language":"go","path":"src/*.go","exclude_tests":true}`)); err != nil || filter.PathGlob != "src/*.go" || !filter.ExcludeTests {
		t.Fatalf("valid filter rejected: %+v %v", filter, err)
	}
}

func TestOracleRejectsMissingEligibleVector(t *testing.T) {
	root, embedding, filter := frozenFixture(t)
	db, err := sql.Open("sqlite3", filepath.Join(root, "vector.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM chunk_vec WHERE chunk_id='e1'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	q, _ := embedding.Embed(context.Background(), []string{"Alpha route"})
	if _, err := exactOracle(context.Background(), filepath.Join(root, "vector.db"), q[0], filter, 3); err == nil {
		t.Fatal("oracle silently omitted missing vector")
	}
	report, err := probe(context.Background(), root, "Alpha route", filter, 3, 2, embedding)
	if err == nil || report.State != "error" || report.Error == "" {
		t.Fatal("damaged published hash was not rejected")
	}
}

func TestProbeRejectsSidecarCoordinateNotRecordedInDatabase(t *testing.T) {
	root, embedding, filter := frozenFixture(t)
	path := filepath.Join(root, "manifest.json")
	raw, _ := os.ReadFile(path)
	var metadata manifest.Manifest
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata.ProjectID = "wrong-project"
	raw, _ = json.Marshal(metadata)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	report, err := probe(context.Background(), root, "Alpha route", filter, 3, 2, embedding)
	if err == nil || report.State != "error" || report.QueryVector != nil {
		t.Fatal("coordinate mismatch reached query embedding")
	}
}

func TestOracleKeepsFullEligibleInventoryOutsideTopK(t *testing.T) {
	root, embedding, filter := frozenFixture(t)
	report, err := probe(context.Background(), root, "Alpha route", filter, 2, 1, embedding)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Oracle.Hits) != 2 || len(report.Oracle.EligibleHits) != 3 || report.Oracle.EligibleCount != 3 {
		t.Fatalf("top K lost full independent inventory: %+v", report.Oracle)
	}
	for i, id := range []string{"e1", "e2", "e3"} {
		if report.Oracle.EligibleHits[i].ID != id {
			t.Fatal("full eligible inventory tie order differs")
		}
	}
	if !report.ExactAgreement || report.Budget.Status != sqlitevec.SearchIncomplete {
		t.Fatal("additional inventory changed search semantics")
	}
}

func TestOracleCosineAlignmentNonCollinear(t *testing.T) {
	root := t.TempDir()
	embedding := mock.Default()
	ctx := context.Background()
	dbPath := filepath.Join(root, "vector.db")
	store, err := sqlitevec.Open(dbPath, embedding.Dimension())
	if err != nil {
		t.Fatal(err)
	}
	vecs, err := embedding.Embed(ctx, []string{"Alpha route", "Beta protocol", "Gamma storage"})
	if err != nil {
		t.Fatal(err)
	}
	chunks := []types.Chunk{
		{ID: "e1", File: "src/one.go", StartLine: 1, EndLine: 5, Language: "go", SymbolKind: types.KindFunction, ChunkKind: types.ChunkSymbol, CommitHash: strings.Repeat("1", 40), Text: "beta", ContentSHA256: types.ContentSHA256("beta")},
		{ID: "e2", File: "src/two.go", StartLine: 1, EndLine: 5, Language: "go", SymbolKind: types.KindFunction, ChunkKind: types.ChunkSymbol, CommitHash: strings.Repeat("1", 40), Text: "gamma", ContentSHA256: types.ContentSHA256("gamma")},
	}
	if err := store.Upsert(ctx, chunks, [][]float32{vecs[1], vecs[2]}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetManifest(ctx, map[string]string{"embedding_checksum": embedding.Identity().Checksum()}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	digest, err := fileHash(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	metadata := manifest.Manifest{EmbeddingChecksum: embedding.Identity().Checksum(), EmbeddingDim: embedding.Dimension(), DBSHA256: digest}
	raw, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	filter := types.Filter{Language: "go", PathGlob: "src/*.go", SymbolKinds: []types.SymbolKind{types.KindFunction}, ChunkKinds: []types.ChunkKind{types.ChunkSymbol}, ExcludeTests: true}
	report, err := probe(ctx, root, "Alpha route", filter, 2, 1, embedding)
	if err != nil {
		t.Fatal(err)
	}
	if !report.ExactAgreement {
		t.Fatalf("expected ExactAgreement=true for non-collinear cosine DB, filtered=%+v oracle=%+v", report.Filtered.Hits, report.Oracle.Hits)
	}
}

func TestOracleLegacyEuclideanPreserved(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		`CREATE TABLE manifest (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`INSERT INTO manifest (key, value) VALUES ('schema_version', '1.0'), ('embedding_dim', '4')`,
		`CREATE TABLE chunks (
			id TEXT PRIMARY KEY, file TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL,
			language TEXT NOT NULL, is_test INTEGER NOT NULL DEFAULT 0, symbol_name TEXT, symbol_kind TEXT,
			chunk_kind TEXT NOT NULL, commit_hash TEXT NOT NULL, content_sha256 TEXT NOT NULL,
			canonical_id TEXT DEFAULT '', recent_prs TEXT DEFAULT '', parent_id TEXT NOT NULL DEFAULT '',
			parent_start_line INTEGER NOT NULL DEFAULT 0, parent_end_line INTEGER NOT NULL DEFAULT 0,
			part_ordinal INTEGER NOT NULL DEFAULT 0, heading_path TEXT NOT NULL DEFAULT '', text TEXT NOT NULL
		)`,
		`CREATE VIRTUAL TABLE chunk_vec USING vec0(chunk_id TEXT PRIMARY KEY, embedding FLOAT[4])`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("exec %q: %v", ddl, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := sqlitevec.Open(dbPath, 4)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	chunks := []types.Chunk{
		{ID: "c1", File: "a.go", StartLine: 1, EndLine: 2, Language: "go", SymbolKind: types.KindFunction, ChunkKind: types.ChunkSymbol, CommitHash: strings.Repeat("1", 40), Text: "c1", ContentSHA256: types.ContentSHA256("c1")},
		{ID: "c2", File: "a.go", StartLine: 3, EndLine: 4, Language: "go", SymbolKind: types.KindFunction, ChunkKind: types.ChunkSymbol, CommitHash: strings.Repeat("1", 40), Text: "c2", ContentSHA256: types.ContentSHA256("c2")},
	}
	// [4,0,0,0] vs query [1,0,0,0]: cosine distance = 0, Euclidean distance = 3.
	if err := s.Upsert(ctx, chunks, [][]float32{{4, 0, 0, 0}, {0, 1, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := exactOracle(ctx, dbPath, []float32{1, 0, 0, 0}, types.Filter{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(res.Hits))
	}
	// Under Euclidean: c2 ([0,1,0,0]) has dist sqrt(2) ~= 1.4142, c1 ([4,0,0,0]) has dist 3.0.
	if res.Hits[0].ID != "c2" || math.Abs(res.Hits[0].Distance-math.Sqrt(2)) > 1e-6 {
		t.Fatalf("legacy Euclidean hit[0] = %+v, want c2 dist sqrt(2)", res.Hits[0])
	}
	if res.Hits[1].ID != "c1" || math.Abs(res.Hits[1].Distance-3.0) > 1e-6 {
		t.Fatalf("legacy Euclidean hit[1] = %+v, want c1 dist 3.0", res.Hits[1])
	}
}
