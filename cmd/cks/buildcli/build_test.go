package buildcli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/buildcli"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/cks"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

func createFixtureRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeTestFile(t, root, "go.mod", "module example.com/buildclitest\n\ngo 1.25.0\n")
	writeTestFile(t, root, "main.go", `package main

import "example.com/buildclitest/svc"

func main() {
	_ = svc.ProcessOrder("100")
}
`)
	writeTestFile(t, root, "svc/order.go", `package svc

// ProcessOrder processes an incoming order deterministically.
// Invariant: must validate order id before formatting.
func ProcessOrder(id string) string {
	return FormatOrder(id)
}

func FormatOrder(id string) string {
	return "order:" + id
}
`)
	writeTestFile(t, root, "svc/only_plan9.go", `//go:build plan9

package svc

func Plan9DeadFunc() string {
	return "plan9"
}
`)
	writeTestFile(t, root, "archive/dead.go", `package archive

func ArchiveDeadFunc() {}
`)
	writeTestFile(t, root, "docs/adr/ADR-001.md", `# ADR-001: Order Invariant

Linked-Symbols: ProcessOrder

ProcessOrder must remain deterministic and call FormatOrder.
`)
	return root
}

func runBuildCLI(t *testing.T, cmd *cobra.Command, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestBuildCLI_DefaultHybridMode_PopulatesGraphAndVector_And_TS09Exclusion(t *testing.T) {
	repoDir := createFixtureRepo(t)
	dbPath := filepath.Join(t.TempDir(), "hybrid.db")

	stdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--src", repoDir,
		"--db", dbPath,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build default hybrid failed: %v", err)
	}

	var res v2build.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("decode build JSON result: %v\n%s", err, stdout)
	}
	if res.BuildReport.Route != "cold" || res.ResolvedEmbedder != "hash" || res.ResolvedDim != 64 {
		t.Fatalf("unexpected hybrid build result: %+v", res)
	}
	if res.FullIngest == nil || res.FullIngest.CodeChunks == 0 || res.FullIngest.DocChunks == 0 {
		t.Fatalf("expected populated FullIngest code & doc chunks, got %+v", res.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, err := st.ActiveViewGen()
	if err != nil || gen <= 0 {
		t.Fatalf("ActiveViewGen() = (%d, %v), want > 0", gen, err)
	}
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.Edges == 0 || stats.VectorChunks == 0 || stats.ChunkSymbolLinks == 0 {
		t.Fatalf("expected populated graph and vector stats, got %+v", stats)
	}

	blobs, err := st.ListFileBlobs(gen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	blobPaths := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		blobPaths[b.FilePath] = true
	}
	for _, want := range []string{"main.go", "svc/order.go"} {
		if !blobPaths[want] {
			t.Errorf("expected active file %s in file_blobs, got %v", want, blobPaths)
		}
	}
	for _, excluded := range []string{"svc/only_plan9.go", "archive/dead.go"} {
		if blobPaths[excluded] {
			t.Errorf("TS-09 violation: dead/inactive file %s leaked into file_blobs", excluded)
		}
	}
}

func TestBuildCLI_CKGMode_OfflineZeroEmbedderCalls(t *testing.T) {
	repoDir := createFixtureRepo(t)
	dbPath := filepath.Join(t.TempDir(), "ckg.db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request in ckg offline mode: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	// Test both unreachable URL and mock server to guarantee zero network/embedder calls.
	for _, ollamaURL := range []string{"http://127.0.0.1:1", srv.URL} {
		stdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
			"--mode", "ckg",
			"--src", repoDir,
			"--db", dbPath,
			"--ollama-url", ollamaURL,
			"--json",
		)
		if err != nil {
			t.Fatalf("cks build --mode=ckg (%s) failed: %v", ollamaURL, err)
		}

		var res v2build.Result
		if err := json.Unmarshal([]byte(stdout), &res); err != nil {
			t.Fatalf("decode ckg build JSON: %v", err)
		}
		if res.FullIngest != nil || res.IncrementalSync != nil || res.ResolvedEmbedder != "" {
			t.Fatalf("expected zero knowledge/embedder activity in ckg mode, got %+v", res)
		}
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, _ := st.ActiveViewGen()
	stats, err := st.Stats(gen)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Symbols == 0 || stats.Edges == 0 {
		t.Fatalf("expected populated graph symbols & edges in ckg mode, got %+v", stats)
	}
	if stats.VectorChunks != 0 {
		t.Fatalf("expected 0 vector_chunks in ckg mode, got %d", stats.VectorChunks)
	}
}

func TestBuildCLI_CKVMode_FromGraph_InPlaceAndCopy(t *testing.T) {
	repoDir := createFixtureRepo(t)
	graphDB := filepath.Join(t.TempDir(), "graph_only.db")

	// 1. Seed a Graph-only DB using --mode=ckg.
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckg",
		"--src", repoDir,
		"--db", graphDB,
	); err != nil {
		t.Fatalf("seed ckg db: %v", err)
	}

	// Capture initial symbol count before projection.
	preStore, err := v2sqlite.OpenReadOnly(graphDB)
	if err != nil {
		t.Fatalf("OpenReadOnly pre: %v", err)
	}
	preGen, _ := preStore.ActiveViewGen()
	preStats, err := preStore.Stats(preGen)
	_ = preStore.Close()
	if err != nil || preStats.Symbols == 0 || preStats.VectorChunks != 0 {
		t.Fatalf("unexpected pre-projection stats: %+v err=%v", preStats, err)
	}

	// 2. Project to a separate target DB path first so graphDB remains pure for in-place test.
	projectedCopyDB := filepath.Join(t.TempDir(), "projected.db")
	copyStdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckv",
		"--from-graph", graphDB,
		"--db", projectedCopyDB,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build --mode=ckv --from-graph --db copy failed: %v", err)
	}
	var copyRes v2build.Result
	if err := json.Unmarshal([]byte(copyStdout), &copyRes); err != nil {
		t.Fatalf("decode copy projection result: %v", err)
	}
	if copyRes.BuildReport.Route != "from_graph" || copyRes.FullIngest == nil || copyRes.FullIngest.CodeChunks == 0 {
		t.Fatalf("unexpected copy projection result: %+v", copyRes)
	}

	// 3. Project in-place onto --from-graph without --db or --src.
	inPlaceStdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckv",
		"--from-graph", graphDB,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build --mode=ckv --from-graph in-place failed: %v", err)
	}
	var inPlaceRes v2build.Result
	if err := json.Unmarshal([]byte(inPlaceStdout), &inPlaceRes); err != nil {
		t.Fatalf("decode in-place projection result: %v", err)
	}
	if inPlaceRes.BuildReport.Route != "from_graph" || inPlaceRes.DBPath != graphDB {
		t.Fatalf("unexpected in-place projection result: %+v", inPlaceRes)
	}

	postStore, err := v2sqlite.OpenReadOnly(graphDB)
	if err != nil {
		t.Fatalf("OpenReadOnly post: %v", err)
	}
	defer func() { _ = postStore.Close() }()

	postGen, _ := postStore.ActiveViewGen()
	postStats, err := postStore.Stats(postGen)
	if err != nil {
		t.Fatalf("Stats post: %v", err)
	}
	if postStats.Symbols != preStats.Symbols {
		t.Fatalf("expected symbols preserved (%d), got %d", preStats.Symbols, postStats.Symbols)
	}
	if postStats.VectorChunks == 0 || postStats.ChunkSymbolLinks == 0 {
		t.Fatalf("expected projected vector_chunks and links, got %+v", postStats)
	}
}

func TestBuildCLI_CKVMode_StandaloneDocsOnly(t *testing.T) {
	docsDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "docs_only.db")

	writeTestFile(t, docsDir, "adr/ADR-002.md", `# ADR-002: Consensus Safety

Quorum signatures must be verified deterministically before commit.
`)
	writeTestFile(t, docsDir, "policy/security.md", `# Security Policy

Never bypass execguard isolation for external git invocations.
`)
	writeTestFile(t, docsDir, "archive/old-adr.md", `# Old ADR

Deprecated note that must be excluded.
`)

	stdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckv",
		"--src", docsDir,
		"--db", dbPath,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build --mode=ckv standalone docs failed: %v", err)
	}

	var res v2build.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("decode standalone docs JSON: %v", err)
	}
	if res.BuildReport.Route != "standalone_docs" {
		t.Fatalf("Route = %q, want standalone_docs", res.BuildReport.Route)
	}
	if res.FullIngest == nil || res.FullIngest.DocChunks != 2 {
		t.Fatalf("expected 2 standalone DocChunks, got %+v", res.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	if gen, err := st.ActiveViewGen(); err != nil || gen != 0 {
		t.Fatalf("ActiveViewGen = (%d, %v), want 0 for standalone docs DB", gen, err)
	}
	var symCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM symbols`).Scan(&symCount); err != nil {
		t.Fatalf("count symbols: %v", err)
	}
	if symCount != 0 {
		t.Fatalf("expected 0 symbols in standalone docs DB, got %d", symCount)
	}
	hits, err := st.SearchVectorChunksFTS("consensus", spi.VectorChunkSearchFilter{Limit: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchVectorChunksFTS(consensus) = (%d, %v), want > 0", len(hits), err)
	}
}

func TestBuildCLI_DefaultModeInheritanceAndValidation(t *testing.T) {
	repoDir := createFixtureRepo(t)
	dbPath := filepath.Join(t.TempDir(), "inherited.db")

	// Root command with persistent --mode=ckg inherited by build subcommand.
	root := &cobra.Command{Use: "cks"}
	root.PersistentFlags().String("mode", "cks", "engine mode")
	root.AddCommand(buildcli.NewCmd())

	stdout, _, err := runBuildCLI(t, root, "--mode", "ckg", "build", "--src", repoDir, "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("root --mode=ckg build failed: %v", err)
	}
	var res v2build.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res.FullIngest != nil || res.ResolvedEmbedder != "" {
		t.Fatalf("expected inherited ckg mode with zero embedder calls, got %+v", res)
	}

	// NewCmdWithDefaultMode(cks.ModeGraphOnly) defaults to ckg without passing --mode.
	dbWrapper := filepath.Join(t.TempDir(), "wrapper.db")
	stdout2, _, err := runBuildCLI(t, buildcli.NewCmdWithDefaultMode(cks.ModeGraphOnly),
		"--src", repoDir, "--db", dbWrapper, "--json",
	)
	if err != nil {
		t.Fatalf("NewCmdWithDefaultMode(ckg) failed: %v", err)
	}
	var res2 v2build.Result
	if err := json.Unmarshal([]byte(stdout2), &res2); err != nil {
		t.Fatalf("decode wrapper result: %v", err)
	}
	if res2.FullIngest != nil || res2.ResolvedEmbedder != "" {
		t.Fatalf("expected default ckg mode with zero embedder calls, got %+v", res2)
	}

	// Validation error checks.
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(), "--mode", "bogus", "--src", repoDir, "--db", dbPath); err == nil || !strings.Contains(err.Error(), "unsupported engine mode") {
		t.Fatalf("expected unsupported engine mode error, got %v", err)
	}
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(), "--db", dbPath); err == nil || !strings.Contains(err.Error(), "--src is required") {
		t.Fatalf("expected missing --src error, got %v", err)
	}
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(), "--mode", "cks", "--src", repoDir, "--from-graph", dbPath, "--db", dbPath); err == nil || !strings.Contains(err.Error(), "--from-graph is only supported with --mode=ckv") {
		t.Fatalf("expected --from-graph mode error, got %v", err)
	}
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(), "--src", repoDir, "--db", dbPath, "--force", "--incremental"); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected --force + --incremental error, got %v", err)
	}
}

func TestBuildCLI_ScopeFileAndRepeatableExtraDocs(t *testing.T) {
	repoDir := t.TempDir()
	writeTestFile(t, repoDir, "go.mod", "module example.com/buildcliscope\n\ngo 1.25.0\n")
	writeTestFile(t, repoDir, "main.go", `package main

func MainCLI() {}
`)
	writeTestFile(t, repoDir, "kept/kept.go", `package kept

func KeptCLIFunc() {}
`)
	writeTestFile(t, repoDir, "dropped/drop.go", `package dropped

func DroppedCLIFunc() {}
`)

	scopePath := filepath.Join(t.TempDir(), "build-scope.json")
	if err := os.WriteFile(scopePath, []byte(`{"include":["go.mod","main.go","kept/kept.go"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	extraRoot := t.TempDir()
	extraDir := filepath.Join(extraRoot, "corpus")
	writeTestFile(t, extraDir, "adr/ADR-500.md", `# ADR-500: CLI Extra Dir

cli-extra-dir-token documents KeptCLIFunc.
`)
	extraFile := filepath.Join(extraRoot, "note.md")
	writeTestFile(t, filepath.Dir(extraFile), filepath.Base(extraFile), `# CLI Extra File

cli-extra-file-token adds unverified guidance.
`)

	dbPath := filepath.Join(t.TempDir(), "cli-scoped.db")
	stdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "cks",
		"--src", repoDir,
		"--db", dbPath,
		"--scope-file", scopePath,
		"--extra-docs", extraDir,
		"--extra-docs", extraFile,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build --scope-file --extra-docs failed: %v", err)
	}
	var res v2build.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if res.FullIngest == nil || res.FullIngest.DocChunks < 2 {
		t.Fatalf("expected >= 2 DocChunks from repeatable --extra-docs, got %+v", res.FullIngest)
	}

	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = st.Close() }()

	gen, _ := st.ActiveViewGen()
	blobs, err := st.ListFileBlobs(gen)
	if err != nil {
		t.Fatalf("ListFileBlobs: %v", err)
	}
	blobMap := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		blobMap[b.FilePath] = true
	}
	if !blobMap["kept/kept.go"] {
		t.Errorf("expected kept/kept.go in file_blobs, got %v", blobMap)
	}
	if blobMap["dropped/drop.go"] {
		t.Errorf("dropped/drop.go leaked into file_blobs despite --scope-file")
	}

	for _, tok := range []string{"cli-extra-dir-token", "cli-extra-file-token"} {
		hits, err := st.SearchVectorChunksFTS(tok, spi.VectorChunkSearchFilter{Limit: 5})
		if err != nil || len(hits) == 0 {
			t.Fatalf("SearchVectorChunksFTS(%s) = (%d, %v), want >= 1", tok, len(hits), err)
		}
		chunks, err := st.GetVectorChunksByIDs([]string{hits[0].ChunkID})
		if err != nil || len(chunks) != 1 {
			t.Fatalf("GetVectorChunksByIDs(%s): (%d, %v)", tok, len(chunks), err)
		}
		if chunks[0].Verified {
			t.Errorf("extra doc %s unexpectedly Verified=true", tok)
		}
	}
}

func TestBuildCLI_PrivateDBDirectoryAndFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	repoDir := createFixtureRepo(t)
	graphDir := filepath.Join(t.TempDir(), "graph-private")
	graphDB := filepath.Join(graphDir, "graph_v2.db")

	if _, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckg",
		"--src", repoDir,
		"--db", graphDB,
	); err != nil {
		t.Fatalf("seed ckg db: %v", err)
	}

	for _, check := range []struct {
		path     string
		wantPerm os.FileMode
	}{
		{graphDir, 0o700},
		{graphDB, 0o600},
	} {
		info, err := os.Stat(check.path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", check.path, err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 || perm != check.wantPerm {
			t.Errorf("%s mode = %04o, want %04o", check.path, perm, check.wantPerm)
		}
	}

	copyDir := filepath.Join(t.TempDir(), "copy-private")
	copyDB := filepath.Join(copyDir, "projected.db")
	if _, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckv",
		"--from-graph", graphDB,
		"--db", copyDB,
		"--embedder", "hash",
		"--embed-dim", "64",
	); err != nil {
		t.Fatalf("ckv --from-graph copy: %v", err)
	}

	for _, check := range []struct {
		path     string
		wantPerm os.FileMode
	}{
		{copyDir, 0o700},
		{copyDB, 0o600},
	} {
		info, err := os.Stat(check.path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", check.path, err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 || perm != check.wantPerm {
			t.Errorf("%s mode = %04o, want %04o", check.path, perm, check.wantPerm)
		}
	}
}

func TestBuildCLI_PartialIndexing_SurfacesSkipsInJSONAndStderr(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX 0o000 permission gates are not enforced on Windows or for root")
	}

	repo := t.TempDir()
	writeTestFile(t, repo, "go.mod", "module example.com/cliskip\n\ngo 1.25.0\n")
	writeTestFile(t, repo, "main.go", "package main\n\nfunc CLIOk() {}\nfunc main() { CLIOk() }\n")

	secretGo := filepath.Join(repo, "secret.go")
	writeTestFile(t, repo, "secret.go", "package main\n\nfunc SecretSkipped() {}\n")
	if err := os.Chmod(secretGo, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secretGo, 0o644) })

	restrictedDir := filepath.Join(repo, "restricted")
	writeTestFile(t, repo, "restricted/hidden.go", "package restricted\n\nfunc RestrictedSkipped() {}\n")
	if err := os.Chmod(restrictedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(restrictedDir, 0o755) })

	// 1. JSON output surfaces skipped_files, unreadable_files, and warnings.
	dbJSON := filepath.Join(t.TempDir(), "json.db")
	stdout, _, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckg",
		"--src", repo,
		"--db", dbJSON,
		"--json",
	)
	if err != nil {
		t.Fatalf("cks build --json partial failed: %v", err)
	}
	for _, key := range []string{`"skipped_files"`, `"unreadable_files"`, `"warnings"`} {
		if !strings.Contains(stdout, key) {
			t.Fatalf("expected JSON output to contain %s:\n%s", key, stdout)
		}
	}
	var res v2build.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if res.SkippedFiles < 2 || res.UnreadableFiles < 2 || len(res.Warnings) < 2 {
		t.Fatalf("unexpected skip counts: skipped=%d unreadable=%d warnings=%v", res.SkippedFiles, res.UnreadableFiles, res.Warnings)
	}

	// 2. Text stderr summary explicitly surfaces skipped_files, unreadable_files, and warnings.
	dbText := filepath.Join(t.TempDir(), "text.db")
	_, stderr, err := runBuildCLI(t, buildcli.NewCmd(),
		"--mode", "ckg",
		"--src", repo,
		"--db", dbText,
	)
	if err != nil {
		t.Fatalf("cks build text partial failed: %v", err)
	}
	for _, want := range []string{"skipped_files=", "unreadable_files=", "secret.go", "restricted"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected stderr to contain %q, got:\n%s", want, stderr)
		}
	}
}
