package knowledge_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func writeRepoFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
	return abs
}

func openTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("sqlite.Migrate: %v", err)
	}
	return st
}

func newTestScope(root string) spi.BuildScope {
	return spi.BuildScope{
		Root:        root,
		BuildSystem: "go",
		ConfigID:    "default",
		Files: []spi.ScopedFile{
			{
				Path:     "pkg/ledger/ledger.go",
				AbsPath:  filepath.Join(root, "pkg", "ledger", "ledger.go"),
				Language: "go",
				Package:  "example.com/demo/pkg/ledger",
				Layer:    model.LayerProduction,
			},
			{
				Path:     "scripts/reconcile.py",
				AbsPath:  filepath.Join(root, "scripts", "reconcile.py"),
				Language: "py",
				Package:  "scripts",
				Layer:    model.LayerProduction,
			},
		},
	}
}

func newTestRegistry() *spi.Registry {
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())
	reg.RegisterFrontend(pyfe.NewFrontend())
	return reg
}

func TestPipeline_EndToEnd_Git_Multilingual_ADR_And_Drift(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Test Engineer")
	runGit(t, repo, "config", "user.email", "test@example.com")

	writeRepoFile(t, repo, "go.mod", "module example.com/demo\n\ngo 1.22\n")

	initialGo := `package ledger

// ReserveFunds locks balance before transfer.
// 주의: 절대 삭제 금지 - 동시 출금 시 초과 인출을 막기 위한 핵심 불변식.
func ReserveFunds(amount int64) int64 {
	if amount < 0 {
		return 0
	}
	return amount
}

// LegacyHelper is an auxiliary helper that will be deleted later.
func LegacyHelper() int {
	return 1
}
`
	initialPy := `# CONSTRAINT: Never delete audit trail emission before settlement.
def emit_audit(tx_id):
    return str(tx_id)
`
	adr1 := `---
Created-At: 2026-01-10T00:00:00Z
Valid-From: 2026-01-10T00:00:00Z
Linked-Symbols: ReserveFunds
---
# ADR-001: Initial Reservation Policy

ReserveFunds must validate non-negative amounts before debiting.
`
	adr2 := `---
Created-At: 2026-02-15T00:00:00Z
Valid-From: 2026-02-15T00:00:00Z
Supersedes: ADR-001
Linked-Symbols: ReserveFunds
---
# ADR-002: Atomic Reservation with Oversell Guard

Supersedes ADR-001 to enforce strict positive amount checks in ReserveFunds.
`

	writeRepoFile(t, repo, "pkg/ledger/ledger.go", initialGo)
	writeRepoFile(t, repo, "scripts/reconcile.py", initialPy)
	writeRepoFile(t, repo, "docs/adr/ADR-001.md", adr1)
	writeRepoFile(t, repo, "docs/adr/ADR-002.md", adr2)

	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: initialize ledger reservation and audit")

	// Commit 2: regression fix touching ReserveFunds lines.
	fixedGo := `package ledger

// ReserveFunds locks balance before transfer.
// 주의: 절대 삭제 금지 - 동시 출금 시 초과 인출을 막기 위한 핵심 불변식.
func ReserveFunds(amount int64) int64 {
	if amount <= 0 {
		return 0
	}
	return amount
}

// LegacyHelper is an auxiliary helper that will be deleted later.
func LegacyHelper() int {
	return 1
}
`
	writeRepoFile(t, repo, "pkg/ledger/ledger.go", fixedGo)
	runGit(t, repo, "add", "pkg/ledger/ledger.go")
	runGit(t, repo, "commit", "-m", "fix #42: prevent oversell regression in ReserveFunds")

	store := openTestStore(t)
	reg := newTestRegistry()
	orch := merge.NewOrchestrator(store, reg)
	buildRep, err := orch.BuildCold(ctx, newTestScope(repo))
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	bridge := vector.NewBridge(store, nil)
	ingestRep, err := knowledge.IngestWorkspace(ctx, store, bridge, knowledge.IngestOptions{
		Root:          repo,
		ViewGen:       buildRep.ViewGen,
		MaxGitCommits: 50,
	})
	if err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	if ingestRep.CodeChunks == 0 || ingestRep.ConstraintChunks < 2 || ingestRep.DocChunks < 2 || ingestRep.CommitChunks != 2 {
		t.Fatalf("unexpected IngestReport counts: %+v", ingestRep)
	}
	if ingestRep.ChangeRequests != 2 || ingestRep.SymbolChanges == 0 || ingestRep.LinksWritten == 0 {
		t.Fatalf("unexpected history/link counts: %+v", ingestRep)
	}
	if ingestRep.SupersededApplied != 1 {
		t.Fatalf("expected 1 superseded ADR applied, got %d", ingestRep.SupersededApplied)
	}

	stats, err := store.Stats(buildRep.ViewGen)
	if err != nil {
		t.Fatalf("store.Stats: %v", err)
	}
	if stats.VectorChunks == 0 || stats.ChunkSymbolLinks == 0 || stats.ChangeRequests != 2 || stats.SymbolChanges == 0 {
		t.Fatalf("expected populated SQLite v2 tables, got stats=%+v", stats)
	}

	// Verify ReserveFunds symbol has Korean constraint chunk, ADR-002 (not superseded ADR-001), and fixes_regression commit link.
	reserveSyms, err := store.FindSymbolsBySimpleName(buildRep.ViewGen, "ReserveFunds", "", false, 10)
	if err != nil || len(reserveSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(ReserveFunds): syms=%d err=%v", len(reserveSyms), err)
	}
	reserveID := reserveSyms[0].SymbolID

	linked, err := store.GetLinkedChunksForSymbol(reserveID, nil, 50)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol: %v", err)
	}

	var foundKoreanConstraint, foundRegressionCommit, foundADR1, foundADR2 bool
	var adr1ChunkID, adr2ChunkID string
	for _, lc := range linked {
		if lc.Link.Role == "constrains" && lc.Link.Provenance == "deterministic" &&
			strings.Contains(lc.Chunk.BodyText, "주의: 절대 삭제 금지") {
			foundKoreanConstraint = true
			if lc.Chunk.AuthorType != "deterministic" || lc.Chunk.RationaleSlot != "constraint" || lc.Chunk.LinkedCodeHash == "" {
				t.Fatalf("constraint chunk metadata incomplete: %+v", lc.Chunk)
			}
		}
		if lc.Link.Role == "fixes_regression" && lc.Link.Provenance == "git_hunk" && lc.Chunk.SourceKind == "commit" {
			foundRegressionCommit = true
			if lc.Chunk.RationaleSlot != "incident" {
				t.Fatalf("expected regression commit RationaleSlot=incident, got %q", lc.Chunk.RationaleSlot)
			}
		}
		if lc.Chunk.SourceKind == "adr" && lc.Chunk.SourcePath == "docs/adr/ADR-001.md" {
			foundADR1 = true
			adr1ChunkID = lc.Chunk.ChunkID
			if lc.Chunk.DriftStatus != "superseded" || lc.Chunk.ValidUntil == nil {
				t.Fatalf("expected ADR-001 superseded, got status=%q valid_until=%v", lc.Chunk.DriftStatus, lc.Chunk.ValidUntil)
			}
		}
		if lc.Chunk.SourceKind == "adr" && lc.Chunk.SourcePath == "docs/adr/ADR-002.md" {
			foundADR2 = true
			adr2ChunkID = lc.Chunk.ChunkID
		}
	}
	if !foundKoreanConstraint {
		t.Fatalf("expected Korean constraint chunk linked with role='constrains'")
	}
	if !foundRegressionCommit {
		t.Fatalf("expected regression commit linked via git_hunk with role='fixes_regression'")
	}
	if !foundADR1 || !foundADR2 {
		t.Fatalf("expected both ADR-001 (%v) and ADR-002 (%v) linked to ReserveFunds", foundADR1, foundADR2)
	}
	// Verify ADR-001.superseded_by == ADR-002's ChunkID.
	adr1Rows, err := store.GetVectorChunksByIDs([]string{adr1ChunkID})
	if err != nil || len(adr1Rows) != 1 {
		t.Fatalf("GetVectorChunksByIDs(ADR-001): %v", err)
	}
	if adr1Rows[0].SupersededBy != adr2ChunkID || adr1Rows[0].DriftStatus != "superseded" {
		t.Fatalf("ADR-001 superseded_by=%q drift_status=%q, want superseded_by=%q drift_status='superseded'",
			adr1Rows[0].SupersededBy, adr1Rows[0].DriftStatus, adr2ChunkID)
	}

	// Verify active-only bridge lookup excludes superseded ADR-001.
	activeRationales, err := bridge.GetConstraintsForSymbols([]string{reserveID})
	if err != nil {
		t.Fatalf("bridge.GetConstraintsForSymbols: %v", err)
	}
	for _, r := range activeRationales {
		if r.Chunk.ChunkID == adr1ChunkID {
			t.Fatalf("superseded ADR-001 should not appear in active GetConstraintsForSymbols")
		}
	}

	// Modify ReserveFunds body and call SyncDriftAndZombies -> constraint chunk flips to suspect_drift.
	modifiedGo := strings.Replace(fixedGo, "return amount", "return amount * 2", 1)
	driftRep, err := knowledge.SyncDriftAndZombies(store, bridge, buildRep.ViewGen, map[string][]byte{
		"pkg/ledger/ledger.go": []byte(modifiedGo),
	})
	if err != nil {
		t.Fatalf("SyncDriftAndZombies(modify): %v", err)
	}
	if driftRep.ChunksMarkedSuspect == 0 {
		t.Fatalf("expected ChunksMarkedSuspect > 0 after body modification, got %+v", driftRep)
	}

	linkedAfterDrift, err := store.GetLinkedChunksForSymbol(reserveID, []string{"constrains"}, 20)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol after drift: %v", err)
	}
	sawSuspect := false
	for _, lc := range linkedAfterDrift {
		if strings.Contains(lc.Chunk.BodyText, "주의: 절대 삭제 금지") {
			if lc.Chunk.DriftStatus != "suspect_drift" {
				t.Fatalf("expected Korean constraint chunk drift_status='suspect_drift', got %q", lc.Chunk.DriftStatus)
			}
			sawSuspect = true
		}
	}
	if !sawSuspect {
		t.Fatalf("Korean constraint chunk missing after drift check")
	}

	// Delete LegacyHelper symbol from symbols table (simulating next incremental build without LegacyHelper)
	// and verify SyncDriftAndZombies purges its zombie code chunk & dangling links cleanly.
	legacySyms, err := store.FindSymbolsBySimpleName(buildRep.ViewGen, "LegacyHelper", "", false, 10)
	if err != nil || len(legacySyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(LegacyHelper): syms=%d err=%v", len(legacySyms), err)
	}
	legacySymID := legacySyms[0].SymbolID
	legacyChunkID := "code:" + legacySymID

	if _, err := store.DB().Exec(`DELETE FROM symbols WHERE view_gen = ? AND symbol_id = ?`, buildRep.ViewGen, legacySymID); err != nil {
		t.Fatalf("delete LegacyHelper symbol: %v", err)
	}
	purgeRep, err := knowledge.SyncDriftAndZombies(store, bridge, buildRep.ViewGen, nil)
	if err != nil {
		t.Fatalf("SyncDriftAndZombies(purge): %v", err)
	}
	if purgeRep.PurgedLinksAndZombies < 2 {
		t.Fatalf("expected >= 2 purged links+zombie chunks for deleted symbol, got %+v", purgeRep)
	}
	zombies, err := store.GetVectorChunksByIDs([]string{legacyChunkID})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs(zombie): %v", err)
	}
	if len(zombies) != 0 {
		t.Fatalf("expected zombie code chunk %q to be purged, still found %d", legacyChunkID, len(zombies))
	}
}

func TestExtractMultilingualDocConstraints_KO_JA_ZH_EN(t *testing.T) {
	src := `package multi

/// Workaround: keep retry jitter to avoid thundering herd.
func RetryWithJitter() {}

/**
 * 制約: この関数は必ずロック保持中に呼び出すこと (禁止).
 */
func LockedUpdate() {}

// 约束: 绝对不能跳过签名验证 (理由: 防止重放攻击).
func VerifySig() {
	// 장애 대응용 코드 - 절대 삭제 금지
	_ = 1
}
`
	syms := []model.Symbol{
		{SymbolID: "go:multi:pkg#RetryWithJitter()", Language: "go", Kind: "callable", SimpleName: "RetryWithJitter", QualifiedName: "multi.RetryWithJitter", FilePath: "multi.go", StartLine: 4, EndLine: 4},
		{SymbolID: "go:multi:pkg#LockedUpdate()", Language: "go", Kind: "callable", SimpleName: "LockedUpdate", QualifiedName: "multi.LockedUpdate", FilePath: "multi.go", StartLine: 9, EndLine: 9},
		{SymbolID: "go:multi:pkg#VerifySig()", Language: "go", Kind: "callable", SimpleName: "VerifySig", QualifiedName: "multi.VerifySig", FilePath: "multi.go", StartLine: 12, EndLine: 15},
	}

	chunks, links := knowledge.ExtractMultilingualDocConstraints("multi.go", []byte(src), syms)
	if len(chunks) != 4 {
		t.Fatalf("expected 4 multilingual constraint chunks (EN, JA, ZH, KO), got %d: %+v", len(chunks), chunks)
	}
	if len(links) != 4 {
		t.Fatalf("expected 4 chunk_symbol_links, got %d", len(links))
	}
	for _, ch := range chunks {
		if ch.AuthorType != "deterministic" || ch.RationaleSlot != "constraint" || ch.LinkedCodeHash == "" {
			t.Fatalf("unexpected chunk metadata: %+v", ch)
		}
		if !strings.Contains(ch.ContextPrefix, "path: multi.go") {
			t.Fatalf("expected ContextPrefix with path, got %q", ch.ContextPrefix)
		}
	}
}

func TestIngestGitHistory_NonGitDirIsGracefulNoop(t *testing.T) {
	nonGit := t.TempDir()
	res, err := knowledge.IngestGitHistory(context.Background(), nonGit, nil, 50)
	if err != nil {
		t.Fatalf("expected nil error on non-git directory, got %v", err)
	}
	if len(res.ChangeRequests) != 0 || len(res.Chunks) != 0 || len(res.Links) != 0 {
		t.Fatalf("expected empty result on non-git directory, got %+v", res)
	}
}

func TestIngestMarkdownKnowledge_ClassificationsAndMetadata(t *testing.T) {
	root := t.TempDir()
	writeRepoFile(t, root, "docs/incidents/INC-007.md", `Created-At: 2026-03-01T10:00:00Z
Valid-Until: 2026-04-01T10:00:00Z
Linked-Symbols: ProcessOrder
# Outage 007

Race condition in ProcessOrder caused duplicate charge.
`)
	writeRepoFile(t, root, "docs/policy/POL-001.md", `# Idempotency Policy

All handlers invoking ProcessOrder must enforce idempotency keys.
`)
	writeRepoFile(t, root, "vendor/ignored.md", `# Ignored Vendor Doc
ProcessOrder should not be linked from vendor.
`)

	syms := []model.Symbol{
		{SymbolID: "go:app:ord#ProcessOrder()", SimpleName: "ProcessOrder", QualifiedName: "ord.ProcessOrder", Kind: "callable"},
	}

	chunks, links, _ := knowledge.IngestMarkdownKnowledge(root, syms)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 markdown chunks (vendor skipped), got %d", len(chunks))
	}

	byKind := make(map[string]model.VectorChunk)
	for _, ch := range chunks {
		byKind[ch.SourceKind] = ch
	}
	inc, ok := byKind["incident"]
	if !ok {
		t.Fatalf("expected incident chunk, got %+v", chunks)
	}
	if inc.ValidFrom == 0 || inc.ValidUntil == nil {
		t.Fatalf("expected ValidFrom and ValidUntil parsed on incident chunk: %+v", inc)
	}
	if !strings.Contains(inc.ContextPrefix, "kind: incident") || !strings.Contains(inc.ContextPrefix, "ProcessOrder") {
		t.Fatalf("unexpected incident ContextPrefix: %q", inc.ContextPrefix)
	}

	pol, ok := byKind["policy"]
	if !ok {
		t.Fatalf("expected policy chunk, got %+v", chunks)
	}
	if pol.RationaleSlot != "constraint" {
		t.Fatalf("expected policy RationaleSlot='constraint', got %q", pol.RationaleSlot)
	}

	roleByChunk := make(map[string]string)
	for _, l := range links {
		roleByChunk[l.ChunkID] = l.Role
	}
	if roleByChunk[pol.ChunkID] != "constrains" {
		t.Fatalf("expected policy link role='constrains', got %q", roleByChunk[pol.ChunkID])
	}
	if roleByChunk[inc.ChunkID] != "motivates" {
		t.Fatalf("expected incident link role='motivates', got %q", roleByChunk[inc.ChunkID])
	}
}

func TestIngestGitHistoryWithExistingParents_CrossBatchPreservesParentEdges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}

	ctx := context.Background()
	repo := t.TempDir()
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Test Engineer")
	runGit(t, repo, "config", "user.email", "test@example.com")

	writeRepoFile(t, repo, "pkg/demo/demo.go", "package demo\n\nfunc Run() int { return 1 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: commit 1")

	writeRepoFile(t, repo, "pkg/demo/demo.go", "package demo\n\nfunc Run() int { return 2 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: commit 2")

	syms := []model.Symbol{
		{SymbolID: "go:demo:Run", Language: "go", Kind: "callable", SimpleName: "Run", QualifiedName: "demo.Run", FilePath: "pkg/demo/demo.go", StartLine: 3, EndLine: 3},
	}

	store := openTestStore(t)
	batch1, err := knowledge.IngestGitHistory(ctx, repo, syms, 10)
	if err != nil {
		t.Fatalf("IngestGitHistory(batch1): %v", err)
	}
	if len(batch1.ChangeRequests) != 2 {
		t.Fatalf("expected 2 change requests in batch1, got %d", len(batch1.ChangeRequests))
	}
	if err := store.InsertChangeRequests(batch1.ChangeRequests); err != nil {
		t.Fatalf("InsertChangeRequests(batch1): %v", err)
	}

	// Commit 2 is HEAD of batch1 (newest first in git log).
	commit2CRID := batch1.ChangeRequests[0].CRID
	existingCRIDs := make(map[string]struct{}, len(batch1.ChangeRequests))
	for _, cr := range batch1.ChangeRequests {
		existingCRIDs[cr.CRID] = struct{}{}
	}

	// Add a 3rd commit and ingest only maxCommits=1 incrementally.
	writeRepoFile(t, repo, "pkg/demo/demo.go", "package demo\n\nfunc Run() int { return 3 }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat: commit 3")

	// Baseline without existingCRIDs drops parent edge when maxCommits=1.
	noParents, err := knowledge.IngestGitHistory(ctx, repo, syms, 1)
	if err != nil {
		t.Fatalf("IngestGitHistory(noParents): %v", err)
	}
	if len(noParents.ChangeRequests) != 1 || len(noParents.ChangeRequests[0].ParentCRIDs) != 0 {
		t.Fatalf("expected baseline maxCommits=1 without existingCRIDs to have 0 parents, got %+v", noParents.ChangeRequests)
	}

	// With existingCRIDs, commit 3 preserves its parent edge to commit 2.
	batch2, err := knowledge.IngestGitHistoryWithExistingParents(ctx, repo, syms, 1, existingCRIDs)
	if err != nil {
		t.Fatalf("IngestGitHistoryWithExistingParents: %v", err)
	}
	if len(batch2.ChangeRequests) != 1 {
		t.Fatalf("expected 1 change request in batch2, got %d", len(batch2.ChangeRequests))
	}
	if len(batch2.ChangeRequests[0].ParentCRIDs) != 1 || batch2.ChangeRequests[0].ParentCRIDs[0] != commit2CRID {
		t.Fatalf("expected parent %q, got %+v", commit2CRID, batch2.ChangeRequests[0].ParentCRIDs)
	}
	if err := store.InsertChangeRequests(batch2.ChangeRequests); err != nil {
		t.Fatalf("InsertChangeRequests(batch2): %v", err)
	}

	var parentCount int
	if err := store.DB().QueryRow(
		`SELECT COUNT(*) FROM change_request_parents WHERE child_cr_id = ? AND parent_cr_id = ?`,
		batch2.ChangeRequests[0].CRID, commit2CRID,
	).Scan(&parentCount); err != nil {
		t.Fatalf("query change_request_parents: %v", err)
	}
	if parentCount != 1 {
		t.Fatalf("expected 1 persisted cross-batch parent edge, got %d", parentCount)
	}
}

func TestTS13_IngestWorkspaceGraphEnrichedCodeChunks(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	writeRepoFile(t, repo, "go.mod", "module example.com/ts13pipe\n\ngo 1.25.0\n")
	writeRepoFile(t, repo, "pkg/txpool/pool.go", `package txpool

// HandleFork coordinates chain reorganization recovery.
func HandleFork(h uint64) {
	ReorgReset(h)
}

// ReorgReset prevents tipCache eviction during chain reorganization.
func ReorgReset(h uint64) {
	preserveTipCache(h)
}

func preserveTipCache(h uint64) {
	_ = h
}
`)

	store := openTestStore(t)
	reg := newTestRegistry()
	orch := merge.NewOrchestrator(store, reg)
	scope := spi.BuildScope{
		Root:        repo,
		BuildSystem: "go",
		ConfigID:    "default",
		Files: []spi.ScopedFile{
			{
				Path:     "pkg/txpool/pool.go",
				AbsPath:  filepath.Join(repo, "pkg", "txpool", "pool.go"),
				Language: "go",
				Package:  "example.com/ts13pipe/pkg/txpool",
				Layer:    model.LayerProduction,
			},
		},
	}
	buildRep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	bridge := vector.NewBridge(store, nil)
	if _, err := knowledge.IngestWorkspace(ctx, store, bridge, knowledge.IngestOptions{
		Root:    repo,
		ViewGen: buildRep.ViewGen,
		SkipGit: true,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	syms, err := store.FindSymbolsBySimpleName(buildRep.ViewGen, "ReorgReset", "", false, 5)
	if err != nil || len(syms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(ReorgReset): %+v err=%v", syms, err)
	}
	chunks, err := store.GetVectorChunksByIDs([]string{"code:" + syms[0].SymbolID})
	if err != nil || len(chunks) != 1 {
		t.Fatalf("GetVectorChunksByIDs(ReorgReset): %+v err=%v", chunks, err)
	}
	ch := chunks[0]
	for _, wantSub := range []string{
		"pkg/txpool/pool.go",
		"go",
		"callable",
		"callers:",
		"HandleFork",
		"callees:",
		"preserveTipCache",
		"doc_summary:",
		"tipCache",
	} {
		if !strings.Contains(ch.ContextPrefix, wantSub) {
			t.Fatalf("expected graph-enriched ContextPrefix to contain %q, got %q", wantSub, ch.ContextPrefix)
		}
	}
	if ch.SearchTokens == "" {
		t.Fatalf("expected non-empty SearchTokens on graph-enriched code chunk")
	}
}
