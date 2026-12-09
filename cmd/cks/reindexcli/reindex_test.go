package reindexcli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/cmd/cks/reindexcli"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/cks"
)

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

func runReindexCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := reindexcli.NewCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), err
}

func TestReindexCLI_EndToEndIncrementalPreservesDecisionsAndAutoDetectsEmbedder(t *testing.T) {
	repoDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")

	writeFile(t, repoDir, "go.mod", "module example.com/reindexe2e\n\ngo 1.25.0\n")
	writeFile(t, repoDir, "pkg/calc/calc.go", `package calc

// Add returns a + b.
// 주의: 절대 삭제 금지 - core arithmetic invariant.
func Add(a, b int) int {
	return a + b
}

func Obsolete(x int) int {
	return x + 1
}
`)
	writeFile(t, repoDir, "pkg/keep/keep.go", `package keep

func Stable() int {
	return 7
}
`)
	writeFile(t, repoDir, "pkg/more/more.go", `package more

func Constant() int {
	return 9
}
`)
	writeFile(t, repoDir, "docs/adr/ADR-001.md", `# ADR-001: Calc Invariant

Linked-Symbols: Add

Add must stay deterministic.
`)

	runGitCmd(t, repoDir, "init")
	runGitCmd(t, repoDir, "config", "user.name", "Tester")
	runGitCmd(t, repoDir, "config", "user.email", "tester@example.com")
	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "feat: initial calc")

	// 1. Initial build via `cks reindex --v2` using hash embedder dim=64.
	out1, err := runReindexCLI(t,
		"--v2", "--src", repoDir, "--db", dbPath,
		"--embedder", "hash", "--embed-dim", "64", "--json",
	)
	if err != nil {
		t.Fatalf("initial cks reindex: %v", err)
	}
	var res1 v2build.Result
	if err := json.Unmarshal([]byte(out1), &res1); err != nil {
		t.Fatalf("decode initial result: %v\n%s", err, out1)
	}
	if res1.BuildReport.Route != "cold" || res1.FullIngest == nil || res1.ResolvedDim != 64 {
		t.Fatalf("unexpected initial result: %+v", res1)
	}

	// 2. Stage & approve a human_verified decision anchored to Add, plus stage a pending decision.
	st, err := v2sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open graph_v2.db: %v", err)
	}
	gen1, _ := st.ActiveViewGen()
	addSyms, err := st.FindSymbolsBySimpleName(gen1, "Add", "", false, 5)
	if err != nil || len(addSyms) == 0 {
		_ = st.Close()
		t.Fatalf("FindSymbolsBySimpleName(Add): %+v err=%v", addSyms, err)
	}
	addSymID := addSyms[0].SymbolID
	obsoleteSyms, err := st.FindSymbolsBySimpleName(gen1, "Obsolete", "", false, 5)
	if err != nil || len(obsoleteSyms) == 0 {
		_ = st.Close()
		t.Fatalf("FindSymbolsBySimpleName(Obsolete): %+v err=%v", obsoleteSyms, err)
	}
	obsoleteSymID := obsoleteSyms[0].SymbolID

	bridge := vector.NewBridge(st, vector.NewLocalHashEmbedder(64))
	gov, err := knowledge.NewGovernanceEngine(st, bridge, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	staged1, err := gov.StageDecision(context.Background(), knowledge.StageDecisionRequest{
		Title:         "Add overflow guard rationale",
		BodyText:      "Add is called on the consensus hot path and must remain deterministic.",
		SymbolIDs:     []string{addSymID},
		RationaleSlot: "constraint",
		Proposer:      "agent-1",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision(1): %v", err)
	}
	approved, err := gov.ApproveDecision(context.Background(), staged1.DecisionID, "reviewer-a", "approved")
	if err != nil {
		_ = st.Close()
		t.Fatalf("ApproveDecision: %v", err)
	}
	stagedPending, err := gov.StageDecision(context.Background(), knowledge.StageDecisionRequest{
		Title:         "Pending follow-up decision",
		BodyText:      "Review Stable constant bounds in next release.",
		SymbolIDs:     []string{addSymID},
		RationaleSlot: "goal",
		Proposer:      "agent-2",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision(pending): %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close db before incremental reindex: %v", err)
	}

	// 3. Edit 1 Go file (modify Add, delete Obsolete), commit, and run `cks reindex --v2`
	// WITHOUT passing --embedder or --embed-dim to verify automatic detection of hash/64!
	writeFile(t, repoDir, "pkg/calc/calc.go", `package calc

// Add returns a + b using an explicit accumulator.
// 주의: 절대 삭제 금지 - core arithmetic invariant.
func Add(a, b int) int {
	total := a + b
	return total
}
`)
	runGitCmd(t, repoDir, "add", "pkg/calc/calc.go")
	runGitCmd(t, repoDir, "commit", "-m", "refactor: update Add and remove Obsolete")

	out2, err := runReindexCLI(t, "--v2", "--src", repoDir, "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("incremental cks reindex: %v", err)
	}
	var res2 v2build.Result
	if err := json.Unmarshal([]byte(out2), &res2); err != nil {
		t.Fatalf("decode incremental result: %v\n%s", err, out2)
	}
	if res2.BuildReport.Route != "incremental" {
		t.Fatalf("expected incremental route, got %q", res2.BuildReport.Route)
	}
	if res2.ResolvedEmbedder != "hash" || res2.ResolvedDim != 64 {
		t.Fatalf("expected auto-detected embedder=hash dim=64, got embedder=%q dim=%d", res2.ResolvedEmbedder, res2.ResolvedDim)
	}
	if res2.IncrementalSync == nil {
		t.Fatalf("expected IncrementalSync report, got nil")
	}
	if res2.IncrementalSync.CodeChunksUpdated != 1 || res2.IncrementalSync.DocChunksUnchanged != 1 || res2.IncrementalSync.ChangeRequestsAdded != 1 {
		t.Fatalf("unexpected incremental sync counts: %+v", res2.IncrementalSync)
	}
	if res2.IncrementalSync.DriftReport.ChunksMarkedSuspect < 2 {
		t.Fatalf("expected >=2 chunks marked suspect_drift (ADR-001 + approved decision), got %+v", res2.IncrementalSync.DriftReport)
	}

	// Verify DB integrity after incremental reindex.
	checkStore, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly after reindex: %v", err)
	}
	defer func() { _ = checkStore.Close() }()

	decRows, err := checkStore.GetVectorChunksByIDs([]string{approved.ChunkID})
	if err != nil || len(decRows) != 1 || decRows[0].DriftStatus != "suspect_drift" {
		t.Fatalf("expected approved decision preserved & suspect_drift, got %+v err=%v", decRows, err)
	}
	if obsoleteChunks, err := checkStore.GetVectorChunksByIDs([]string{"code:" + obsoleteSymID}); err != nil || len(obsoleteChunks) != 0 {
		t.Fatalf("expected 0 zombie code chunks for Obsolete, got %+v err=%v", obsoleteChunks, err)
	}
	var pendingCount int
	if err := checkStore.DB().QueryRow(`SELECT COUNT(*) FROM pending_decisions WHERE decision_id = ? AND status = 'pending'`, stagedPending.DecisionID).Scan(&pendingCount); err != nil || pendingCount != 1 {
		t.Fatalf("expected pending decision preserved, count=%d err=%v", pendingCount, err)
	}

	// 4. Re-running with zero changes must take the clean route with zero updates.
	out3, err := runReindexCLI(t, "--v2", "--src", repoDir, "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("clean cks reindex: %v", err)
	}
	var res3 v2build.Result
	if err := json.Unmarshal([]byte(out3), &res3); err != nil {
		t.Fatalf("decode clean result: %v", err)
	}
	if res3.BuildReport.Route != "clean" || res3.IncrementalSync == nil || res3.IncrementalSync.CodeChunksUpdated != 0 || res3.IncrementalSync.CommitChunksAdded != 0 {
		t.Fatalf("expected clean no-op reindex, got %+v", res3)
	}
}

func TestReindexCLI_ValidationErrors(t *testing.T) {
	if _, err := runReindexCLI(t, "--v2=false", "--src", t.TempDir(), "--out", t.TempDir()); err == nil || !strings.Contains(err.Error(), "cks setup --version") {
		t.Fatalf("expected v1 guidance error for --v2=false, got %v", err)
	}
	if _, err := runReindexCLI(t, "--v2", "--src", t.TempDir()); err == nil || !strings.Contains(err.Error(), "--db or --out") {
		t.Fatalf("expected missing --db/--out error, got %v", err)
	}
	if _, err := runReindexCLI(t, "--v2", "--mode", "invalid", "--src", t.TempDir(), "--db", filepath.Join(t.TempDir(), "x.db")); err == nil || !strings.Contains(err.Error(), "unsupported engine mode") {
		t.Fatalf("expected unsupported engine mode error, got %v", err)
	}
}

func TestReindexCLI_ModeCKG_OfflineZeroVectorChunks_And_ModeCKSHybrid(t *testing.T) {
	repoDir := t.TempDir()
	writeFile(t, repoDir, "go.mod", "module example.com/reindexmode\n\ngo 1.25.0\n")
	writeFile(t, repoDir, "pkg/math/add.go", `package math

// Add adds two integers.
func Add(a, b int) int {
	return a + b
}
`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP call in ckg offline mode: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	ckgDB := filepath.Join(t.TempDir(), "ckg.db")
	outCKG, err := runReindexCLI(t,
		"--v2", "--mode", "ckg",
		"--with-knowledge=true",
		"--src", repoDir,
		"--db", ckgDB,
		"--ollama-url", srv.URL,
		"--json",
	)
	if err != nil {
		t.Fatalf("cks reindex --mode=ckg failed: %v", err)
	}
	var resCKG v2build.Result
	if err := json.Unmarshal([]byte(outCKG), &resCKG); err != nil {
		t.Fatalf("decode ckg result: %v\n%s", err, outCKG)
	}
	if resCKG.FullIngest != nil || resCKG.IncrementalSync != nil || resCKG.ResolvedEmbedder != "" {
		t.Fatalf("expected zero knowledge/embedder activity in ckg mode, got %+v", resCKG)
	}

	ckgStore, err := v2sqlite.OpenReadOnly(ckgDB)
	if err != nil {
		t.Fatalf("OpenReadOnly(ckg): %v", err)
	}
	genCKG, _ := ckgStore.ActiveViewGen()
	statsCKG, err := ckgStore.Stats(genCKG)
	_ = ckgStore.Close()
	if err != nil {
		t.Fatalf("Stats(ckg): %v", err)
	}
	if statsCKG.Symbols == 0 || statsCKG.VectorChunks != 0 {
		t.Fatalf("expected populated symbols and 0 vector_chunks in ckg mode, got %+v", statsCKG)
	}

	// Default/explicit cks mode populates both graph and vector chunks.
	cksDB := filepath.Join(t.TempDir(), "cks.db")
	outCKS, err := runReindexCLI(t,
		"--v2", "--mode", "cks",
		"--src", repoDir,
		"--db", cksDB,
		"--embedder", "hash",
		"--embed-dim", "64",
		"--json",
	)
	if err != nil {
		t.Fatalf("cks reindex --mode=cks failed: %v", err)
	}
	var resCKS v2build.Result
	if err := json.Unmarshal([]byte(outCKS), &resCKS); err != nil {
		t.Fatalf("decode cks result: %v\n%s", err, outCKS)
	}
	if resCKS.FullIngest == nil || resCKS.FullIngest.CodeChunks == 0 {
		t.Fatalf("expected hybrid FullIngest code chunks in cks mode, got %+v", resCKS.FullIngest)
	}

	// Parent persistent --mode=ckg inheritance and NewCmdWithDefaultMode(cks.ModeGraphOnly).
	root := &cobra.Command{Use: "cks"}
	root.PersistentFlags().String("mode", "cks", "engine mode")
	root.AddCommand(reindexcli.NewCmd())

	inheritedDB := filepath.Join(t.TempDir(), "inherited.db")
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"--mode", "ckg", "reindex", "--v2", "--src", repoDir, "--db", inheritedDB, "--ollama-url", "http://127.0.0.1:1", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("root --mode=ckg reindex failed: %v", err)
	}
	var resInherited v2build.Result
	if err := json.Unmarshal(stdout.Bytes(), &resInherited); err != nil {
		t.Fatalf("decode inherited result: %v", err)
	}
	if resInherited.FullIngest != nil || resInherited.ResolvedEmbedder != "" {
		t.Fatalf("expected inherited ckg mode with zero embedder activity, got %+v", resInherited)
	}

	wrapperDB := filepath.Join(t.TempDir(), "wrapper.db")
	wrapperCmd := reindexcli.NewCmdWithDefaultMode(cks.ModeGraphOnly)
	var wOut, wErr bytes.Buffer
	wrapperCmd.SetOut(&wOut)
	wrapperCmd.SetErr(&wErr)
	wrapperCmd.SetArgs([]string{"--v2", "--src", repoDir, "--db", wrapperDB, "--ollama-url", "http://127.0.0.1:1", "--json"})
	if err := wrapperCmd.Execute(); err != nil {
		t.Fatalf("NewCmdWithDefaultMode(ckg) reindex failed: %v", err)
	}
	var resWrapper v2build.Result
	if err := json.Unmarshal(wOut.Bytes(), &resWrapper); err != nil {
		t.Fatalf("decode wrapper result: %v", err)
	}
	if resWrapper.FullIngest != nil || resWrapper.ResolvedEmbedder != "" {
		t.Fatalf("expected default ckg mode with zero embedder activity, got %+v", resWrapper)
	}
}
