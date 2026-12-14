package setup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestV2DB creates a minimal SQLite database matching schema_v2.sql's
// tables read by VerifyAndWriteV2Manifest, VerifyV2EngineInputs, and gateV2.
func writeTestV2DB(t *testing.T, dbPath, commitSHA string, files map[string][]byte, symbols, edges, chunks, links int, embedModel string, embedDim int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	ddl := `
PRAGMA journal_mode=WAL;
CREATE TABLE view_generations (
	view_gen INTEGER PRIMARY KEY,
	state TEXT NOT NULL,
	commit_sha TEXT NOT NULL DEFAULT ''
);
CREATE TABLE file_blobs (
	file_id INTEGER PRIMARY KEY,
	view_gen INTEGER NOT NULL,
	file_path TEXT NOT NULL,
	layer TEXT NOT NULL DEFAULT 'production',
	sha256 TEXT NOT NULL DEFAULT ''
);
CREATE TABLE symbols (
	sym_pk INTEGER PRIMARY KEY,
	view_gen INTEGER NOT NULL
);
CREATE TABLE edges (
	edge_id INTEGER PRIMARY KEY,
	view_gen INTEGER NOT NULL
);
CREATE TABLE vector_chunks (
	chunk_id TEXT PRIMARY KEY,
	embed_model TEXT NOT NULL DEFAULT '',
	dims INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE chunk_symbol_links (
	link_id INTEGER PRIMARY KEY
);
CREATE TABLE change_requests (
	cr_id TEXT PRIMARY KEY
);
CREATE TABLE safety_findings (
	finding_id INTEGER PRIMARY KEY,
	view_gen INTEGER NOT NULL
);`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("create v2 test tables: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO view_generations (view_gen, state, commit_sha) VALUES (1, 'active', ?)`, commitSHA); err != nil {
		t.Fatalf("insert view_gen: %v", err)
	}
	fileID := 1
	for rel, content := range files {
		sum := sha256.Sum256(content)
		if _, err := db.Exec(`INSERT INTO file_blobs (file_id, view_gen, file_path, layer, sha256) VALUES (?, 1, ?, 'production', ?)`,
			fileID, rel, hex.EncodeToString(sum[:])); err != nil {
			t.Fatalf("insert file_blob %s: %v", rel, err)
		}
		fileID++
	}
	for i := 1; i <= symbols; i++ {
		if _, err := db.Exec(`INSERT INTO symbols (sym_pk, view_gen) VALUES (?, 1)`, i); err != nil {
			t.Fatalf("insert symbol: %v", err)
		}
	}
	for i := 1; i <= edges; i++ {
		if _, err := db.Exec(`INSERT INTO edges (edge_id, view_gen) VALUES (?, 1)`, i); err != nil {
			t.Fatalf("insert edge: %v", err)
		}
	}
	for i := 1; i <= chunks; i++ {
		if _, err := db.Exec(`INSERT INTO vector_chunks (chunk_id, embed_model, dims) VALUES (?, ?, ?)`,
			"chunk-"+string(rune('a'+i)), embedModel, embedDim); err != nil {
			t.Fatalf("insert vector_chunk: %v", err)
		}
	}
	for i := 1; i <= links; i++ {
		if _, err := db.Exec(`INSERT INTO chunk_symbol_links (link_id) VALUES (?)`, i); err != nil {
			t.Fatalf("insert link: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO change_requests (cr_id) VALUES ('cr-1')`); err != nil {
		t.Fatalf("insert change_request: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO safety_findings (finding_id, view_gen) VALUES (1, 1)`); err != nil {
		t.Fatalf("insert safety_finding: %v", err)
	}
}

func TestV2ConfigAndNormalization(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr error
	}{
		{in: "", want: EngineV2},
		{in: "V2", want: EngineV2},
		{in: " v2 ", want: EngineV2},
		{in: "v1", wantErr: ErrEngineRemoved},
		{in: "V1", wantErr: ErrEngineRemoved},
	} {
		got, err := NormalizeEngine(tc.in)
		if !errors.Is(err, tc.wantErr) || got != tc.want {
			t.Fatalf("NormalizeEngine(%q) = %q, %v; want %q, %v", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
	if _, err := NormalizeEngine("v3"); err == nil || errors.Is(err, ErrEngineRemoved) || !strings.Contains(err.Error(), "invalid engine") {
		t.Fatalf("invalid engine v3 = %v; want invalid engine", err)
	}
	if !(Options{}).IsV2() || (Options{Engine: "v1"}).IsV2() {
		t.Fatal("IsV2 must hold for the default engine and fail for the removed one")
	}
	if got, err := NormalizeV2Embedder("mock"); err != nil || got != "hash" {
		t.Fatalf("mock embedder = %q, %v; want hash", got, err)
	}
	if got, err := NormalizeV2Embedder(""); err != nil || got != "ollama" {
		t.Fatalf("empty embedder = %q, %v; want ollama", got, err)
	}
	if _, err := NormalizeV2Embedder("openai"); err == nil {
		t.Fatal("expected unsupported v2 embedder openai to fail")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "setup.yaml")
	yamlBody := `engine: v2
project_id: p-demo
source_mode: git
src: ./repo
out: ./dataset
embedder: ollama
model_name: qwen3-embedding:4b
embed_dim: 512
ollama_url: http://127.0.0.1:11434
max_git_commits: 150
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := LoadConfigStrict(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfigStrict v2: %v", err)
	}
	if !opts.IsV2() || opts.MaxGitCommits != 150 || opts.EmbedDim != 512 || opts.ModelName != "qwen3-embedding:4b" {
		t.Fatalf("unexpected v2 loaded options: %+v", opts)
	}

	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("engine: v99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badPath); err == nil {
		t.Fatal("expected bad engine in config to fail")
	}
	// A config without an engine key builds v2; an explicit v1 fails at load.
	defaultPath := filepath.Join(dir, "default.yaml")
	if err := os.WriteFile(defaultPath, []byte("src: ./repo\nout: ./dataset\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if opts, err := LoadConfig(defaultPath); err != nil || opts.Engine != EngineV2 {
		t.Fatalf("config without engine = %q, %v; want v2", opts.Engine, err)
	}
	v1Path := filepath.Join(dir, "v1.yaml")
	if err := os.WriteFile(v1Path, []byte("engine: v1\nsrc: ./repo\nout: ./dataset\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(v1Path); !errors.Is(err, ErrEngineRemoved) {
		t.Fatalf("engine v1 in config = %v; want ErrEngineRemoved", err)
	}
	for _, want := range []string{"fresh --out", "v1 dataset digests are retired", "cks setup"} {
		if !strings.Contains(ErrEngineRemoved.Error(), want) {
			t.Fatalf("ErrEngineRemoved %q missing rebuild guidance %q", ErrEngineRemoved.Error(), want)
		}
	}
	badCommits := filepath.Join(dir, "bad-commits.yaml")
	if err := os.WriteFile(badCommits, []byte("engine: v2\nmax_git_commits: -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCommits); err == nil {
		t.Fatal("expected negative max_git_commits to fail")
	}

	// Relative config path + relative src in LoadConfigStrict resolves to absolute, leaving empty src empty.
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "rel.yaml"), []byte("engine: v2\nsrc: ../repo\nout: ../out\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "empty.yaml"), []byte("engine: v2\nout: ../out\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relOpts, err := LoadConfigStrict(filepath.Join("sub", "rel.yaml"))
	if err != nil {
		t.Fatalf("LoadConfigStrict rel: %v", err)
	}
	if !filepath.IsAbs(relOpts.Src) || relOpts.Src != filepath.Join(cwd, "repo") {
		t.Fatalf("LoadConfigStrict rel Src = %q, want %q", relOpts.Src, filepath.Join(cwd, "repo"))
	}
	emptyOpts, err := LoadConfigStrict(filepath.Join("sub", "empty.yaml"))
	if err != nil {
		t.Fatalf("LoadConfigStrict empty: %v", err)
	}
	if emptyOpts.Src != "" {
		t.Fatalf("LoadConfigStrict empty Src = %q, want empty", emptyOpts.Src)
	}
}

func TestBuildPlanV2(t *testing.T) {
	// 1. Offline hash/mock mode: no vector-preflight, cks build --mode=cks --src ... --out ... --embedder=hash.
	o := Options{
		Engine:   "v2",
		Src:      "/src/app",
		Out:      "/out/v1",
		CksBin:   "/bin/cks",
		Embedder: "mock",
	}
	plan, err := BuildPlan(o)
	if err != nil {
		t.Fatalf("BuildPlan v2 mock: %v", err)
	}
	steps := plan.Steps
	if len(steps) != 2 || steps[0].ID != "v2-build" || steps[1].ID != "verify-v2" {
		t.Fatalf("unexpected v2 hash plan steps: %+v", steps)
	}
	cmdStr := strings.Join(steps[0].Cmd, " ")
	for _, want := range []string{"/bin/cks build", "--mode=cks", "--embedder=hash", "--src /src/app", "--out /out/v1"} {
		if !strings.Contains(cmdStr, want) {
			t.Errorf("v2-build cmd %q missing %q", cmdStr, want)
		}
	}

	// 2. Ollama high-precision MRL mode: includes vector-preflight + --embed-model + --embed-dim + --ollama-url.
	oOllama := Options{
		Engine:        "v2",
		Src:           "/src/app",
		Out:           "/out/v2",
		CksBin:        "/bin/cks",
		Embedder:      "ollama",
		ModelName:     "qwen3-embedding:4b",
		EmbedDim:      512,
		OllamaURL:     "http://127.0.0.1:11434",
		MaxGitCommits: 100,
	}
	plan, err = BuildPlan(oOllama)
	if err != nil {
		t.Fatalf("BuildPlan v2 ollama: %v", err)
	}
	steps = plan.Steps
	if len(steps) != 3 || steps[0].ID != "vector-preflight" || steps[1].ID != "v2-build" || steps[2].ID != "verify-v2" {
		t.Fatalf("unexpected v2 ollama plan steps: %+v", steps)
	}
	cmdStr = strings.Join(steps[1].Cmd, " ")
	for _, want := range []string{
		"--mode=cks", "--embedder=ollama",
		"--embed-model=qwen3-embedding:4b", "--embed-dim=512",
		"--ollama-url=http://127.0.0.1:11434", "--max-git-commits=100",
	} {
		if !strings.Contains(cmdStr, want) {
			t.Errorf("v2-build ollama cmd %q missing %q", cmdStr, want)
		}
	}

	// 3. SkipVector: uses --mode=ckg and omits vector-preflight and --embedder.
	oNoVec := Options{
		Engine:     "v2",
		Src:        "/src/app",
		Out:        "/out/v3",
		CksBin:     "/bin/cks",
		SkipVector: true,
	}
	plan, err = BuildPlan(oNoVec)
	if err != nil {
		t.Fatalf("BuildPlan v2 skip-vector: %v", err)
	}
	steps = plan.Steps
	if len(steps) != 2 || steps[0].ID != "v2-build" ||
		!strings.Contains(strings.Join(steps[0].Cmd, " "), "--mode=ckg") ||
		strings.Contains(strings.Join(steps[0].Cmd, " "), "--embedder") {
		t.Fatalf("skip-vector plan should use --mode=ckg without --embedder: %+v", steps)
	}

	// 4. FilelistConfig adds build-scope (cks filelist) first.
	oScope := Options{
		Engine:         "v2",
		Src:            "/src/app",
		Out:            "/out/v4",
		CksBin:         "/bin/cks",
		Embedder:       "hash",
		FilelistConfig: "/cfg/filelist.yaml",
	}
	plan, err = BuildPlan(oScope)
	if err != nil {
		t.Fatalf("BuildPlan v2 filelist: %v", err)
	}
	steps = plan.Steps
	if len(steps) != 3 || steps[0].ID != "build-scope" || steps[1].ID != "v2-build" || steps[2].ID != "verify-v2" {
		t.Fatalf("filelist plan steps mismatch: %+v", steps)
	}
	if !strings.Contains(strings.Join(steps[0].Cmd, " "), "/bin/cks filelist --src /src/app --config /cfg/filelist.yaml") {
		t.Fatalf("build-scope cmd mismatch: %v", steps[0].Cmd)
	}
}

func TestResolveV2EmbeddingIdentity(t *testing.T) {
	raw, err := ResolveV2EmbeddingIdentity(context.Background(), Options{Engine: "v2", Embedder: "mock"})
	if err != nil {
		t.Fatalf("ResolveV2EmbeddingIdentity hash: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["provider"] != "hash" || got["model"] != "local-hash-256" || int(got["dim"].(float64)) != DefaultV2HashDim {
		t.Fatalf("unexpected hash identity: %v", got)
	}

	digest06 := strings.Repeat("a", 64)
	digest4b := strings.Repeat("b", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"models":[` +
			`{"name":"qwen3-embedding:0.6b","digest":"` + digest06 + `"},` +
			`{"name":"qwen3-embedding:4b","digest":"` + digest4b + `"}` +
			`]}`))
	}))
	defer srv.Close()

	// Default model qwen3-embedding:0.6b.
	raw, err = ResolveV2EmbeddingIdentity(context.Background(), Options{
		Engine:    "v2",
		Embedder:  "ollama",
		OllamaURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("ResolveV2EmbeddingIdentity default ollama: %v", err)
	}
	got = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["provider"] != "ollama" || got["model"] != DefaultV2OllamaModel || got["model_digest"] != digest06 {
		t.Fatalf("unexpected ollama default identity: %v", got)
	}

	// High-precision MRL 512d.
	raw, err = ResolveV2EmbeddingIdentity(context.Background(), Options{
		Engine:    "v2",
		Embedder:  "ollama",
		ModelName: "qwen3-embedding:4b",
		EmbedDim:  512,
		OllamaURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("ResolveV2EmbeddingIdentity 4b MRL: %v", err)
	}
	got = nil
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "qwen3-embedding:4b" || got["model_digest"] != digest4b || int(got["dim"].(float64)) != 512 {
		t.Fatalf("unexpected ollama 4b MRL identity: %v", got)
	}

	// Missing model rejected.
	if _, err := ResolveV2EmbeddingIdentity(context.Background(), Options{
		Engine:    "v2",
		Embedder:  "ollama",
		ModelName: "nonexistent:1b",
		OllamaURL: srv.URL,
	}); err == nil {
		t.Fatal("expected missing Ollama model to fail")
	}
}

func TestVerifyAndWriteV2ManifestIdentityAndInputReconcile(t *testing.T) {
	// Create a real captured snapshot so VerifyRetainedSourceContext also passes!
	srcDir := t.TempDir()
	mainGo := []byte("package demo\nfunc Hello() int { return 7 }\n")
	if err := os.MkdirAll(filepath.Join(srcDir, "pkg", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "pkg", "demo", "main.go"), mainGo, 0o644); err != nil {
		t.Fatal(err)
	}

	verDir := t.TempDir()
	captured, err := CaptureSource(CaptureOptions{
		Root:       srcDir,
		Out:        verDir,
		ProjectID:  "p-v2",
		SourceMode: "snapshot-only",
	})
	if err != nil {
		t.Fatalf("CaptureSource: %v", err)
	}

	dbPath := filepath.Join(verDir, V2DBFilename)
	writeTestV2DB(t, dbPath, "", map[string][]byte{
		"pkg/demo/main.go": mainGo,
	}, 4, 6, 3, 2, "local-hash-v1", 256)

	opts := Options{
		Engine:              "v2",
		ProjectID:           captured.Identity.ProjectID,
		SnapshotID:          captured.Identity.SnapshotID,
		FileManifestDigest:  captured.Identity.FileManifestDigest,
		CapturePolicyDigest: captured.Identity.CapturePolicyDigest,
		SourceMode:          captured.Identity.SourceMode,
		Src:                 srcDir,
		Out:                 verDir,
		Embedder:            "hash",
	}
	embID, err := ResolveV2EmbeddingIdentity(context.Background(), opts)
	if err != nil {
		t.Fatalf("ResolveV2EmbeddingIdentity: %v", err)
	}
	inputDigest := strings.Repeat("c", 64)
	dsIdentity, err := NewDatasetIdentity(captured.Identity, embID, inputDigest)
	if err != nil {
		t.Fatalf("NewDatasetIdentity: %v", err)
	}
	opts.DatasetID = dsIdentity.DatasetID

	m, err := VerifyAndWriteV2Manifest(context.Background(), opts, nil)
	if err != nil {
		t.Fatalf("VerifyAndWriteV2Manifest: %v", err)
	}
	if m.Engine != "v2" || m.ViewGen != 1 || m.Files != 1 || m.Symbols != 4 || m.Edges != 6 ||
		m.VectorChunks != 3 || m.ChunkSymbolLinks != 2 || m.ChangeRequests != 1 || m.SafetyFindings != 1 ||
		m.EmbedModel != "local-hash-v1" || m.EmbedDim != 256 || m.DBSHA256 == "" {
		t.Fatalf("unexpected V2Manifest: %+v", m)
	}
	if !IsV2VersionDir(verDir) {
		t.Fatal("IsV2VersionDir should return true")
	}

	// Reconcile file_blobs against CapturedSource.
	if err := VerifyEngineInputs(verDir, captured); err != nil {
		t.Fatalf("VerifyEngineInputs v2 matching: %v", err)
	}
	// Tamper captured expected digest to verify mismatch detection.
	badCaptured := captured
	badCaptured.Files = append([]CapturedFile(nil), captured.Files...)
	badCaptured.Files[0].SHA256 = strings.Repeat("0", 64)
	if err := VerifyEngineInputs(verDir, badCaptured); err == nil || !strings.Contains(err.Error(), "differs from retained source") {
		t.Fatalf("expected content mismatch error, got %v", err)
	}

	// Publish candidate identity, run flushCandidateContext (second WAL checkpoint!), and verify identity survives.
	if _, err := PublishCandidateIdentity(verDir, captured.Identity, inputDigest); err != nil {
		t.Fatalf("PublishCandidateIdentity v2: %v", err)
	}
	if err := flushCandidateContext(context.Background(), verDir); err != nil {
		t.Fatalf("flushCandidateContext v2: %v", err)
	}
	if err := verifyCandidateIdentityContext(context.Background(), verDir, captured.Identity, inputDigest); err != nil {
		t.Fatalf("verifyCandidateIdentityContext after flushCandidateContext failed: %v", err)
	}
	gotID, err := verifyVersionIdentityContext(context.Background(), verDir)
	if err != nil {
		t.Fatalf("verifyVersionIdentityContext failed: %v", err)
	}
	if gotID.Source.ProjectID != "p-v2" || gotID.DatasetID != dsIdentity.DatasetID {
		t.Fatalf("verifyVersionIdentityContext mismatch: got %+v, want dataset_id=%s", gotID, dsIdentity.DatasetID)
	}

	// Tampering with graph_v2.db after stamping must be caught by db_sha256 check.
	if err := os.WriteFile(dbPath, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyCandidateIdentityContext(context.Background(), verDir, captured.Identity, inputDigest); err == nil || !strings.Contains(err.Error(), "differs from pinned bytes") {
		t.Fatalf("expected db_sha256 mismatch error, got %v", err)
	}
}

type v2BuildRunner struct {
	t          *testing.T
	commitSHA  string
	zeroChunks bool
}

func (r v2BuildRunner) Run(_ context.Context, s Step, emit func(Event)) error {
	if s.Verify != nil {
		return s.Verify(emit)
	}
	if s.ID == "v2-build" {
		out := argAfter(s.Cmd, "--out")
		chunks := 4
		if r.zeroChunks {
			chunks = 0
		}
		writeTestV2DB(r.t, filepath.Join(out, V2DBFilename), r.commitSHA, map[string][]byte{
			"main.go": []byte("package main\nfunc main() {}\n"),
		}, 3, 2, chunks, 2, "local-hash-v1", 256)
	}
	return nil
}

func TestV2ReindexGatePromoteRollback(t *testing.T) {
	ds := t.TempDir()
	o := Options{
		Engine:   "v2",
		Src:      "/src/app",
		Out:      ds,
		GraphBin: "ckg",
		Embedder: "hash",
	}
	gopt := GateOptions{}

	// 1. Happy path v1 build -> gateV2 -> promote.
	if err := Reindex(context.Background(), o, "v1", gopt, v2BuildRunner{t: t, commitSHA: "1111aaaa"}, nil); err != nil {
		t.Fatalf("v2 reindex v1: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Fatalf("current -> %q, want v1", got)
	}
	if _, err := os.Stat(filepath.Join(ds, "v1", V2ManifestFilename)); err != nil {
		t.Fatalf("v2-manifest.json missing after v1 reindex: %v", err)
	}

	// 2. Gate failure (0 vector_chunks when WithKnowledge=true) keeps current on v1.
	if err := Reindex(context.Background(), o, "v2-bad", gopt, v2BuildRunner{t: t, commitSHA: "2222bbbb", zeroChunks: true}, nil); err == nil {
		t.Fatal("expected v2 reindex with 0 vector chunks to fail gate")
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Fatalf("after failed gate current -> %q, want v1", got)
	}

	// 3. Second good build v2 promotes current -> v2, and Rollback restores v1.
	if err := Reindex(context.Background(), o, "v2", gopt, v2BuildRunner{t: t, commitSHA: "3333cccc"}, nil); err != nil {
		t.Fatalf("v2 reindex v2: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v2" {
		t.Fatalf("current -> %q, want v2", got)
	}
	if err := Rollback(ds, "v1"); err != nil {
		t.Fatalf("rollback v1: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Fatalf("after rollback current -> %q, want v1", got)
	}
}
