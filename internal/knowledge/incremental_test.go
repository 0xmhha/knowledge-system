package knowledge_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

type countingEmbedder struct {
	inner vector.Embedder
	calls atomic.Int64
	texts atomic.Int64
}

func (c *countingEmbedder) ModelName() string { return c.inner.ModelName() }
func (c *countingEmbedder) Dims() int         { return c.inner.Dims() }

func (c *countingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	c.calls.Add(1)
	c.texts.Add(1)
	return c.inner.Embed(ctx, text)
}

func (c *countingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	c.calls.Add(1)
	c.texts.Add(int64(len(texts)))
	return c.inner.EmbedBatch(ctx, texts)
}

func (c *countingEmbedder) reset() {
	c.calls.Store(0)
	c.texts.Store(0)
}

func buildGoScope(root string, relPaths ...string) spi.BuildScope {
	files := make([]spi.ScopedFile, 0, len(relPaths))
	for _, rel := range relPaths {
		dir := filepath.ToSlash(filepath.Dir(rel))
		pkg := "example.com/incdemo"
		if dir != "." && dir != "" {
			pkg = pkg + "/" + dir
		}
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  filepath.Join(root, filepath.FromSlash(rel)),
			Language: "go",
			Package:  pkg,
			Layer:    model.LayerProduction,
		})
	}
	return spi.BuildScope{
		Root:         root,
		BuildSystem:  "go",
		ConfigID:     "default",
		TargetTriple: "linux/amd64",
		Files:        files,
	}
}

func TestSyncWorkspaceIncremental_PreservesDecisionsMarksDriftAndLinksGitParents(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeRepoFile(t, repoDir, "go.mod", "module example.com/incdemo\n\ngo 1.25.0\n")
	writeRepoFile(t, repoDir, "pkg/calc/calc.go", `package calc

// Add returns the sum of two integers.
// 주의: 절대 삭제 금지 - core arithmetic invariant.
func Add(a, b int) int {
	return a + b
}

func ObsoleteHelper(x int) int {
	return x * 2
}
`)
	writeRepoFile(t, repoDir, "pkg/util/util.go", `package util

func Identity(v int) int {
	return v
}
`)
	writeRepoFile(t, repoDir, "pkg/extra/extra.go", `package extra

func Constant() int {
	return 42
}
`)
	writeRepoFile(t, repoDir, "docs/adr/ADR-001.md", `# ADR-001: Arithmetic Purity

Linked-Symbols: Add

Add must remain pure and side-effect free.
`)

	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.name", "Tester")
	runGit(t, repoDir, "config", "user.email", "tester@example.com")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: initial calc and ADR-001")

	st := openTestStore(t)
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())

	emb := &countingEmbedder{inner: vector.NewLocalHashEmbedder(64)}
	bridge := vector.NewBridge(st, emb)

	scope1 := buildGoScope(repoDir, "pkg/calc/calc.go", "pkg/util/util.go", "pkg/extra/extra.go")
	orch := merge.NewOrchestrator(st, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if _, err := knowledge.IngestWorkspace(ctx, st, bridge, knowledge.IngestOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	// Find Add and ObsoleteHelper symbol IDs.
	addSyms, err := st.FindSymbolsBySimpleName(coldRep.ViewGen, "Add", "", false, 5)
	if err != nil || len(addSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(Add): %+v err=%v", addSyms, err)
	}
	addSymID := addSyms[0].SymbolID

	obsoleteSyms, err := st.FindSymbolsBySimpleName(coldRep.ViewGen, "ObsoleteHelper", "", false, 5)
	if err != nil || len(obsoleteSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(ObsoleteHelper): %+v err=%v", obsoleteSyms, err)
	}
	obsoleteSymID := obsoleteSyms[0].SymbolID

	// Stage & approve a human_verified decision anchored to Add (whose source_path is pkg/calc/calc.go),
	// plus stage a second decision that stays pending in pending_decisions.
	gov, err := knowledge.NewGovernanceEngine(st, bridge, knowledge.GovernanceOptions{})
	if err != nil {
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	stagedApproved, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:         "Keep Add overflow-safe",
		BodyText:      "Add must remain deterministic without side effects across platforms.",
		SymbolIDs:     []string{addSymID},
		RationaleSlot: "constraint",
		Proposer:      "agent-1",
	})
	if err != nil {
		t.Fatalf("StageDecision(approved): %v", err)
	}
	approvedChunk, err := gov.ApproveDecision(ctx, stagedApproved.DecisionID, "lead-reviewer", "lgtm")
	if err != nil {
		t.Fatalf("ApproveDecision: %v", err)
	}
	if approvedChunk.SourcePath != "pkg/calc/calc.go" || approvedChunk.LinkedCodeHash == "" {
		t.Fatalf("expected approved decision to carry source_path and linked_code_hash, got %+v", approvedChunk)
	}

	stagedPending, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:         "Pending follow-up note",
		BodyText:      "Consider documenting saturation semantics for Identity.",
		SymbolIDs:     []string{addSymID},
		RationaleSlot: "goal",
		Proposer:      "agent-2",
	})
	if err != nil {
		t.Fatalf("StageDecision(pending): %v", err)
	}

	initialCRIDs, err := st.ListChangeRequestIDs()
	if err != nil || len(initialCRIDs) != 1 {
		t.Fatalf("expected 1 initial CR, got %+v (err=%v)", initialCRIDs, err)
	}
	var firstCRID string
	for id := range initialCRIDs {
		firstCRID = id
	}

	// Modify ONLY pkg/calc/calc.go (change Add body, delete ObsoleteHelper),
	// leave pkg/util/util.go, pkg/extra/extra.go, and docs/adr/ADR-001.md untouched, and commit.
	writeRepoFile(t, repoDir, "pkg/calc/calc.go", `package calc

// Add returns the sum of two integers plus an audit offset.
// 주의: 절대 삭제 금지 - core arithmetic invariant.
func Add(a, b int) int {
	sum := a + b
	return sum
}
`)
	runGit(t, repoDir, "add", "pkg/calc/calc.go")
	runGit(t, repoDir, "commit", "-m", "refactor: simplify calc and remove ObsoleteHelper")

	emb.reset()

	incBuild, err := orch.BuildIncremental(ctx, scope1, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if incBuild.Route != "incremental" {
		t.Fatalf("expected incremental route, got %q", incBuild.Route)
	}

	syncRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		ChangedFiles:  incBuild.ChangedFiles,
		DeletedFiles:  incBuild.DeletedFiles,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental: %v", err)
	}

	if syncRep.BootstrappedFull {
		t.Fatalf("expected incremental sync, not full bootstrap")
	}
	if syncRep.CodeChunksUpdated != 1 {
		t.Fatalf("expected 1 updated code chunk (Add only), got %d", syncRep.CodeChunksUpdated)
	}
	if syncRep.DocChunksUnchanged != 1 || syncRep.DocChunksUpdated != 0 {
		t.Fatalf("expected unchanged ADR-001 skipped (unchanged=1, updated=0), got unchanged=%d updated=%d",
			syncRep.DocChunksUnchanged, syncRep.DocChunksUpdated)
	}
	if syncRep.ChangeRequestsAdded != 1 || syncRep.CommitChunksAdded != 1 {
		t.Fatalf("expected exactly 1 new commit CR & chunk, got crs=%d chunks=%d",
			syncRep.ChangeRequestsAdded, syncRep.CommitChunksAdded)
	}

	// Verify only delta chunks were embedded (Add code + Add constraint + commit #2 = 3),
	// NOT util/extra/ADR-001/commit #1.
	if got := emb.texts.Load(); got > 4 {
		t.Fatalf("expected minimal delta embedding count (<=4), got %d", got)
	}

	// Verify human_verified decision SURVIVED (even though source_path == pkg/calc/calc.go)
	// AND was automatically flagged suspect_drift because Add's body changed!
	decRows, err := st.GetVectorChunksByIDs([]string{approvedChunk.ChunkID})
	if err != nil || len(decRows) != 1 {
		t.Fatalf("approved decision chunk missing after incremental sync: %+v err=%v", decRows, err)
	}
	if decRows[0].AuthorType != "human_verified" || decRows[0].DriftStatus != "suspect_drift" {
		t.Fatalf("expected approved decision preserved & suspect_drift, got author=%q drift=%q",
			decRows[0].AuthorType, decRows[0].DriftStatus)
	}

	// Verify unchanged ADR-001 also transitioned to suspect_drift!
	adrRows, err := st.GetVectorChunksByIDs([]string{"adr:docs/adr/ADR-001.md"})
	if err != nil || len(adrRows) != 1 {
		t.Fatalf("ADR-001 chunk missing after incremental sync: %+v err=%v", adrRows, err)
	}
	if adrRows[0].DriftStatus != "suspect_drift" {
		t.Fatalf("expected unchanged ADR-001 marked suspect_drift after Add body changed, got %q", adrRows[0].DriftStatus)
	}

	// Verify pending decision & audit log survived intact.
	pending, err := gov.ListPending("pending", 10)
	if err != nil || len(pending) != 1 || pending[0].DecisionID != stagedPending.DecisionID {
		t.Fatalf("expected pending decision preserved, got %+v err=%v", pending, err)
	}
	auditLog, err := gov.ListAuditLog(stagedApproved.DecisionID, 20)
	if err != nil || len(auditLog) < 2 {
		t.Fatalf("expected immutable audit log preserved (>=2 entries), got %+v err=%v", auditLog, err)
	}

	// Verify deleted symbol ObsoleteHelper has 0 zombie code chunks and 0 dangling links.
	obsoleteChunks, err := st.GetVectorChunksByIDs([]string{"code:" + obsoleteSymID})
	if err != nil || len(obsoleteChunks) != 0 {
		t.Fatalf("expected 0 zombie code chunks for deleted ObsoleteHelper, got %+v err=%v", obsoleteChunks, err)
	}
	if links, err := st.GetLinkedChunksForSymbol(obsoleteSymID, nil, 20); err != nil || len(links) != 0 {
		t.Fatalf("expected 0 dangling links for deleted ObsoleteHelper, got %+v err=%v", links, err)
	}

	// Verify commit #2 linked to commit #1 via cross-batch ParentCRIDs.
	allCRIDs, err := st.ListChangeRequestIDs()
	if err != nil || len(allCRIDs) != 2 {
		t.Fatalf("expected 2 total CRs, got %+v err=%v", allCRIDs, err)
	}
	var secondCRID string
	for id := range allCRIDs {
		if id != firstCRID {
			secondCRID = id
		}
	}
	var parentCount int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM change_request_parents WHERE child_cr_id = ? AND parent_cr_id = ?`,
		secondCRID, firstCRID,
	).Scan(&parentCount); err != nil {
		t.Fatalf("query change_request_parents: %v", err)
	}
	if parentCount != 1 {
		t.Fatalf("expected change_request_parents edge (%q -> %q), got count=%d", secondCRID, firstCRID, parentCount)
	}

	// Clean re-run with 0 changes must make ZERO embedding calls!
	emb.reset()
	cleanRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("clean SyncWorkspaceIncremental: %v", err)
	}
	if emb.calls.Load() != 0 || cleanRep.DocChunksUpdated != 0 || cleanRep.CommitChunksAdded != 0 {
		t.Fatalf("expected 0 embed calls on clean sync, got calls=%d rep=%+v", emb.calls.Load(), cleanRep)
	}

	// Updating ADR-001.md re-embeds ONLY ADR-001 and resets its drift_status to 'fresh'.
	writeRepoFile(t, repoDir, "docs/adr/ADR-001.md", `# ADR-001: Arithmetic Purity (Revised)

Linked-Symbols: Add

Add now computes sum via a local variable and remains side-effect free.
`)
	emb.reset()
	docUpdateRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("doc-update SyncWorkspaceIncremental: %v", err)
	}
	if docUpdateRep.DocChunksUpdated != 1 || emb.texts.Load() != 1 {
		t.Fatalf("expected exactly 1 updated doc chunk embedded, got rep=%+v texts=%d", docUpdateRep, emb.texts.Load())
	}
	adrUpdated, err := st.GetVectorChunksByIDs([]string{"adr:docs/adr/ADR-001.md"})
	if err != nil || len(adrUpdated) != 1 || adrUpdated[0].DriftStatus != "fresh" {
		t.Fatalf("expected updated ADR-001 reset to fresh, got %+v err=%v", adrUpdated, err)
	}

	// Deleting ADR-001.md removes its deterministic chunk cleanly without touching approved decisions.
	if err := os.Remove(filepath.Join(repoDir, "docs", "adr", "ADR-001.md")); err != nil {
		t.Fatalf("remove ADR-001.md: %v", err)
	}
	docDelRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("doc-delete SyncWorkspaceIncremental: %v", err)
	}
	if docDelRep.DocChunksDeleted != 1 {
		t.Fatalf("expected 1 deleted doc chunk, got %d", docDelRep.DocChunksDeleted)
	}
	if gone, err := st.GetVectorChunksByIDs([]string{"adr:docs/adr/ADR-001.md"}); err != nil || len(gone) != 0 {
		t.Fatalf("expected ADR-001 chunk deleted, got %+v err=%v", gone, err)
	}
	if decStill, err := st.GetVectorChunksByIDs([]string{approvedChunk.ChunkID}); err != nil || len(decStill) != 1 {
		t.Fatalf("expected approved decision still intact after doc delete, got %+v err=%v", decStill, err)
	}
}

func TestSyncWorkspaceIncremental_CleanRunZeroDocChurnAndPreservesCodeCommentADR(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeRepoFile(t, repoDir, "go.mod", "module example.com/docchurn\n\ngo 1.25.0\n")
	writeRepoFile(t, repoDir, "pkg/store/store.go", `package store

// ADR-007: WAL checkpoints must never drop active reader snapshots.
func Checkpoint() error {
	return nil
}
`)
	writeRepoFile(t, repoDir, "docs/adr/ADR-007.md", `# ADR-007: WAL Snapshot Isolation

Linked-Symbols: Checkpoint

WAL checkpoints must preserve active reader snapshots.
`)
	writeRepoFile(t, repoDir, "docs/decisions/DEC-001.md", `# DEC-001: Single Writer Queue

Linked-Symbols: Checkpoint

Serialize SQLite writes through a single queue.
`)
	writeRepoFile(t, repoDir, "docs/invariants/INV-001.md", `# INV-001: No Concurrent Truncate

Linked-Symbols: Checkpoint

Never invoke TRUNCATE while an iterator holds a read lock.
`)
	writeRepoFile(t, repoDir, "docs/policy/POL-001.md", `# POL-001: Durability Policy

Linked-Symbols: Checkpoint

All published view generations require fsync durability.
`)

	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.name", "Tester")
	runGit(t, repoDir, "config", "user.email", "tester@example.com")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: initial store with code ADR and markdown decision/invariant/policy")

	st := openTestStore(t)
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())

	emb := &countingEmbedder{inner: vector.NewLocalHashEmbedder(64)}
	bridge := vector.NewBridge(st, emb)

	scope := buildGoScope(repoDir, "pkg/store/store.go")
	orch := merge.NewOrchestrator(st, reg)
	coldRep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if _, err := knowledge.IngestWorkspace(ctx, st, bridge, knowledge.IngestOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	// Verify code-comment ADR-007 chunk AND all 4 markdown chunks exist after cold ingest.
	wantChunks := []string{
		"adr:#007",
		"adr:docs/adr/ADR-007.md",
		"decision:docs/decisions/DEC-001.md",
		"invariant:docs/invariants/INV-001.md",
		"policy:docs/policy/POL-001.md",
	}
	gotInitial, err := st.GetVectorChunksByIDs(wantChunks)
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs(initial): %v", err)
	}
	if len(gotInitial) != len(wantChunks) {
		t.Fatalf("expected %d initial chunks (%v), got %d: %+v", len(wantChunks), wantChunks, len(gotInitial), gotInitial)
	}

	// Clean incremental sync with 0 changes must do ZERO embedding calls, ZERO doc updates,
	// ZERO doc deletions, ZERO link writes, and preserve the Go code-comment adr:#007 chunk.
	emb.reset()
	cleanRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(clean): %v", err)
	}
	if emb.calls.Load() != 0 || emb.texts.Load() != 0 {
		t.Fatalf("expected 0 embed calls on clean sync, got calls=%d texts=%d rep=%+v",
			emb.calls.Load(), emb.texts.Load(), cleanRep)
	}
	if cleanRep.DocChunksUpdated != 0 || cleanRep.DocChunksDeleted != 0 || cleanRep.LinksWritten != 0 {
		t.Fatalf("expected zero doc churn & zero links written on clean sync, got rep=%+v", cleanRep)
	}
	if cleanRep.DocChunksUnchanged != 4 {
		t.Fatalf("expected all 4 markdown docs recognized as unchanged, got %d (rep=%+v)",
			cleanRep.DocChunksUnchanged, cleanRep)
	}

	// Verify Go code-comment ADR-007 chunk was NOT falsely deleted during clean incremental sync!
	gotAfter, err := st.GetVectorChunksByIDs(wantChunks)
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs(after): %v", err)
	}
	if len(gotAfter) != len(wantChunks) {
		t.Fatalf("expected all %d chunks preserved after clean sync, got %d: %+v", len(wantChunks), len(gotAfter), gotAfter)
	}
}

func TestSyncWorkspaceIncremental_GitHeadCacheSkipsCleanAndInvalidatesOnNewCommit(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeRepoFile(t, repoDir, "go.mod", "module example.com/gitcache\n\ngo 1.25.0\n")
	writeRepoFile(t, repoDir, "pkg/calc/calc.go", `package calc

func Sum(a, b int) int {
	return a + b
}
`)

	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.name", "Tester")
	runGit(t, repoDir, "config", "user.email", "tester@example.com")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: initial calc")

	// Add a commit that touches 0 indexed symbols (unindexed .txt file).
	writeRepoFile(t, repoDir, "notes.txt", "release checklist\n")
	runGit(t, repoDir, "add", "notes.txt")
	runGit(t, repoDir, "commit", "-m", "chore: add unindexed notes")

	st := openTestStore(t)
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())

	emb := &countingEmbedder{inner: vector.NewLocalHashEmbedder(64)}
	bridge := vector.NewBridge(st, emb)

	scope := buildGoScope(repoDir, "pkg/calc/calc.go")
	orch := merge.NewOrchestrator(st, reg)
	coldRep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	// Pass 1: IngestWorkspace must record git_last_head_sha and git_last_max_commits.
	if _, err := knowledge.IngestWorkspace(ctx, st, bridge, knowledge.IngestOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	head1, okHead, err := st.GetManifestKey("git_last_head_sha")
	if err != nil || !okHead || head1 == "" {
		t.Fatalf("expected git_last_head_sha recorded after Pass 1, got (%q, %v, %v)", head1, okHead, err)
	}
	max1, okMax, err := st.GetManifestKey("git_last_max_commits")
	if err != nil || !okMax || max1 != "20" {
		t.Fatalf("expected git_last_max_commits=20 after Pass 1, got (%q, %v, %v)", max1, okMax, err)
	}

	// Pass 2: Clean SyncWorkspaceIncremental must O(1)-short-circuit with 0 git/link work.
	emb.reset()
	cleanRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(clean): %v", err)
	}
	if cleanRep.CommitChunksAdded != 0 || cleanRep.ChangeRequestsAdded != 0 ||
		cleanRep.SymbolChangesAdded != 0 || cleanRep.LinksWritten != 0 {
		t.Fatalf("expected zero git/link activity on clean sync, got %+v", cleanRep)
	}
	if emb.calls.Load() != 0 {
		t.Fatalf("expected 0 embed calls on clean sync, got %d", emb.calls.Load())
	}

	// Pass 3: Add a new commit modifying pkg/calc/calc.go -> invalidates cache & ingests commit #3.
	writeRepoFile(t, repoDir, "pkg/calc/calc.go", `package calc

func Sum(a, b int) int {
	return a + b + 1
}
`)
	runGit(t, repoDir, "add", "pkg/calc/calc.go")
	runGit(t, repoDir, "commit", "-m", "feat: adjust Sum offset")

	incBuild, err := orch.BuildIncremental(ctx, scope, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}

	emb.reset()
	nextRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		ChangedFiles:  incBuild.ChangedFiles,
		DeletedFiles:  incBuild.DeletedFiles,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(new commit): %v", err)
	}
	if nextRep.CommitChunksAdded != 1 || nextRep.ChangeRequestsAdded != 1 || nextRep.SymbolChangesAdded < 1 {
		t.Fatalf("expected 1 new commit CR/chunk and >=1 symbol_change ingested, got %+v", nextRep)
	}
	head2, okHead2, err := st.GetManifestKey("git_last_head_sha")
	if err != nil || !okHead2 || head2 == "" || head2 == head1 {
		t.Fatalf("expected git_last_head_sha updated from %q, got (%q, %v, %v)", head1, head2, okHead2, err)
	}

	// Pass 4: Subsequent clean sync with new HEAD must again report zero activity.
	emb.reset()
	cleanAfterRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(clean after commit): %v", err)
	}
	if cleanAfterRep.CommitChunksAdded != 0 || cleanAfterRep.ChangeRequestsAdded != 0 ||
		cleanAfterRep.SymbolChangesAdded != 0 || cleanAfterRep.LinksWritten != 0 || emb.calls.Load() != 0 {
		t.Fatalf("expected zero activity after new HEAD cached, got %+v embedCalls=%d", cleanAfterRep, emb.calls.Load())
	}
}

func TestTS15_CleanNoOpAndStopwordCascadePrevention(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeRepoFile(t, repoDir, "go.mod", "module example.com/incdemo\n\ngo 1.25.0\n")
	writeRepoFile(t, repoDir, "pkg/order/service.go", `package order

type OrderService struct{}

func (s *OrderService) Process(orderID string) error {
	if orderID == "" {
		return nil
	}
	return nil
}
`)
	writeRepoFile(t, repoDir, "pkg/ledger/ledger.go", `package ledger

func SettleBatch(batchID string) int {
	return len(batchID)
}
`)
	writeRepoFile(t, repoDir, "pkg/cache/cache.go", `package cache

func WarmBucket(bucketKey string) bool {
	return bucketKey != ""
}
`)

	// Create 20 Markdown docs whose prose naturally uses common English/programming words.
	for i := 1; i <= 20; i++ {
		rel := fmt.Sprintf("docs/notes/note-%02d.md", i)
		body := fmt.Sprintf(`# Design Note %02d

The name, body, and lines of each request payload carry the type, data, error,
status, and config fields for the default handler. Check index, state, count,
items, result, input, output, value, meta, buf, foo, and bar before write or close.
`, i)
		writeRepoFile(t, repoDir, rel, body)
	}
	// Plus 1 ADR explicitly referencing `OrderService.Process`.
	writeRepoFile(t, repoDir, "docs/adr/ADR-015.md", "# ADR-015: Order Processing\n\nAll incoming orders must flow through `OrderService.Process` before settlement.\n")

	runGit(t, repoDir, "init")
	runGit(t, repoDir, "config", "user.name", "Tester")
	runGit(t, repoDir, "config", "user.email", "tester@example.com")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: initial workspace for TS-15")

	st := openTestStore(t)
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())

	emb := &countingEmbedder{inner: vector.NewLocalHashEmbedder(64)}
	bridge := vector.NewBridge(st, emb)

	scope := buildGoScope(repoDir, "pkg/order/service.go", "pkg/ledger/ledger.go", "pkg/cache/cache.go")
	orch := merge.NewOrchestrator(st, reg)
	coldRep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if _, err := knowledge.IngestWorkspace(ctx, st, bridge, knowledge.IngestOptions{
		Root:          repoDir,
		ViewGen:       coldRep.ViewGen,
		MaxGitCommits: 20,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	// Verify ADR-015 is linked to (*OrderService).Process.
	procSyms, err := st.FindSymbolsBySimpleName(coldRep.ViewGen, "Process", "", false, 10)
	if err != nil || len(procSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(Process): %+v err=%v", procSyms, err)
	}
	var orderProcSymID string
	for _, s := range procSyms {
		if strings.Contains(s.QualifiedName, "OrderService") {
			orderProcSymID = s.SymbolID
			break
		}
	}
	if orderProcSymID == "" {
		t.Fatalf("expected (*OrderService).Process symbol, got %+v", procSyms)
	}
	initialLinks, err := st.GetLinkedChunksForSymbol(orderProcSymID, []string{"motivates"}, 20)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol(Process): %v", err)
	}
	foundADRLink := false
	for _, lc := range initialLinks {
		if lc.Chunk.ChunkID == "adr:docs/adr/ADR-015.md" {
			foundADRLink = true
		}
	}
	if !foundADRLink {
		t.Fatalf("expected adr:docs/adr/ADR-015.md linked to %q, got %+v", orderProcSymID, initialLinks)
	}

	// (1) Two clean no-op SyncWorkspaceIncremental passes must emit 0 doc churn and 0 embed calls.
	for pass := 1; pass <= 2; pass++ {
		emb.reset()
		rep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
			Root:          repoDir,
			ViewGen:       coldRep.ViewGen,
			MaxGitCommits: 20,
		})
		if err != nil {
			t.Fatalf("clean SyncWorkspaceIncremental pass %d: %v", pass, err)
		}
		if rep.DocChunksUpdated != 0 || rep.DocChunksDeleted != 0 || rep.LinksWritten != 0 || emb.calls.Load() != 0 {
			t.Fatalf("pass %d expected zero churn and 0 embed calls, got rep=%+v embedCalls=%d",
				pass, rep, emb.calls.Load())
		}
	}

	// (2) Add structs/local structs with noisy field names (name, lines, body, data, status, error, meta, buf, foo, bar)
	// to all 3 Go files -> rebuild graph -> SyncWorkspaceIncremental -> assert DocChunksUpdated == 0!
	writeRepoFile(t, repoDir, "pkg/order/service.go", `package order

type OrderService struct {
	name   string
	status string
	config string
}

type orderPayload struct {
	body  []byte
	lines []string
	data  string
	error string
	meta  string
}

func (s *OrderService) Process(orderID string) error {
	type localFrame struct {
		buf string
		foo int
		bar int
	}
	_ = localFrame{}
	if orderID == "" {
		return nil
	}
	return nil
}
`)
	writeRepoFile(t, repoDir, "pkg/ledger/ledger.go", `package ledger

type ledgerRecord struct {
	name   string
	body   string
	lines  int
	data   []byte
	status string
	error  string
}

func SettleBatch(batchID string) int {
	r := ledgerRecord{name: batchID}
	return len(r.name)
}
`)
	writeRepoFile(t, repoDir, "pkg/cache/cache.go", `package cache

type cacheEntry struct {
	name   string
	body   []byte
	lines  []string
	data   string
	status string
	error  string
	meta   string
	buf    []byte
}

func WarmBucket(bucketKey string) bool {
	e := cacheEntry{name: bucketKey}
	return e.name != ""
}
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "refactor: add struct fields with common names")

	incBuild, err := orch.BuildIncremental(ctx, scope, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	emb.reset()
	cascadeRep, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:          repoDir,
		ViewGen:       incBuild.ViewGen,
		ChangedFiles:  incBuild.ChangedFiles,
		DeletedFiles:  incBuild.DeletedFiles,
		MaxGitCommits: 20,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(noisy fields): %v", err)
	}
	if cascadeRep.DocChunksUpdated != 0 {
		t.Fatalf("TS-15 expected 0 unrelated doc re-embeds after adding common-named fields, got DocChunksUpdated=%d (rep=%+v)",
			cascadeRep.DocChunksUpdated, cascadeRep)
	}
	if cascadeRep.DocChunksUnchanged != 21 {
		t.Fatalf("expected all 21 markdown docs unchanged, got %d", cascadeRep.DocChunksUnchanged)
	}

	// Verify ADR-015 stayed linked to (*OrderService).Process.
	linksAfter, err := st.GetLinkedChunksForSymbol(orderProcSymID, []string{"motivates"}, 20)
	if err != nil {
		t.Fatalf("GetLinkedChunksForSymbol(after): %v", err)
	}
	foundAfter := false
	for _, lc := range linksAfter {
		if lc.Chunk.ChunkID == "adr:docs/adr/ADR-015.md" {
			foundAfter = true
		}
	}
	if !foundAfter {
		t.Fatalf("expected adr:docs/adr/ADR-015.md to remain linked to %q after field additions, got %+v", orderProcSymID, linksAfter)
	}
	t.Logf("TS-15 verified: DocChunksUpdated=%d (0/21 re-embedded), ADR-015 link preserved", cascadeRep.DocChunksUpdated)
}

func TestTS14_FullIncrementalCRUDLifecycle(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeRepoFile(t, repoDir, "go.mod", "module example.com/incdemo\n\ngo 1.25.0\n")
	writeRepoFile(t, repoDir, "pkg/a/a.go", `package a

func FuncA(v int) int {
	return v + 1
}
`)
	writeRepoFile(t, repoDir, "pkg/b/b.go", `package b

func FuncB(v int) int {
	return v * 2
}
`)
	writeRepoFile(t, repoDir, "docs/adr/ADR-001.md", `# ADR-001: FuncA Contract

Linked-Symbols: FuncA

FuncA must increment deterministically.
`)
	writeRepoFile(t, repoDir, "docs/old.md", `# Old Guide

Legacy documentation scheduled for removal.
`)

	st := openTestStore(t)
	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())

	emb := &countingEmbedder{inner: vector.NewLocalHashEmbedder(64)}
	bridge := vector.NewBridge(st, emb)

	scope1 := buildGoScope(repoDir, "pkg/a/a.go", "pkg/b/b.go")
	orch := merge.NewOrchestrator(st, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if _, err := knowledge.IngestWorkspace(ctx, st, bridge, knowledge.IngestOptions{
		Root:    repoDir,
		ViewGen: coldRep.ViewGen,
		SkipGit: true,
	}); err != nil {
		t.Fatalf("IngestWorkspace: %v", err)
	}

	funcASyms, err := st.FindSymbolsBySimpleName(coldRep.ViewGen, "FuncA", "", false, 5)
	if err != nil || len(funcASyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(FuncA): %+v err=%v", funcASyms, err)
	}
	funcASymID := funcASyms[0].SymbolID

	funcBSyms, err := st.FindSymbolsBySimpleName(coldRep.ViewGen, "FuncB", "", false, 5)
	if err != nil || len(funcBSyms) == 0 {
		t.Fatalf("FindSymbolsBySimpleName(FuncB): %+v err=%v", funcBSyms, err)
	}
	funcBSymID := funcBSyms[0].SymbolID

	gov, err := knowledge.NewGovernanceEngine(st, bridge, knowledge.GovernanceOptions{})
	if err != nil {
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	stageA, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:         "Keep FuncA deterministic",
		BodyText:      "FuncA increments input by one without global state.",
		SymbolIDs:     []string{funcASymID},
		RationaleSlot: "constraint",
		Proposer:      "agent-a",
	})
	if err != nil {
		t.Fatalf("StageDecision(A): %v", err)
	}
	chunkA, err := gov.ApproveDecision(ctx, stageA.DecisionID, "reviewer", "approved A")
	if err != nil {
		t.Fatalf("ApproveDecision(A): %v", err)
	}

	stageB, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:         "Keep FuncB doubling pure",
		BodyText:      "FuncB doubles input deterministically.",
		SymbolIDs:     []string{funcBSymID},
		RationaleSlot: "constraint",
		Proposer:      "agent-b",
	})
	if err != nil {
		t.Fatalf("StageDecision(B): %v", err)
	}
	chunkB, err := gov.ApproveDecision(ctx, stageB.DecisionID, "reviewer", "approved B")
	if err != nil {
		t.Fatalf("ApproveDecision(B): %v", err)
	}

	// Step 1 (Add): Add pkg/c/c.go with FuncC -> only FuncC embedded (0 re-embeds for FuncA/FuncB/docs).
	writeRepoFile(t, repoDir, "pkg/c/c.go", `package c

func FuncC(v int) int {
	return v + 10
}
`)
	scope2 := buildGoScope(repoDir, "pkg/a/a.go", "pkg/b/b.go", "pkg/c/c.go")
	inc1, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(Step 1 Add): %v", err)
	}
	emb.reset()
	rep1, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:         repoDir,
		ViewGen:      inc1.ViewGen,
		ChangedFiles: inc1.ChangedFiles,
		DeletedFiles: inc1.DeletedFiles,
		SkipGit:      true,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(Step 1 Add): %v", err)
	}
	if rep1.CodeChunksUpdated != 1 || rep1.DocChunksUpdated != 0 || emb.texts.Load() != 1 {
		t.Fatalf("Step 1 Add expected exactly 1 code embed (FuncC), got rep=%+v embedTexts=%d", rep1, emb.texts.Load())
	}

	// Step 2 (Update): Modify FuncA body -> only FuncA re-embedded, linked decision A -> suspect_drift (NOT deleted).
	writeRepoFile(t, repoDir, "pkg/a/a.go", `package a

func FuncA(v int) int {
	return v + 2
}
`)
	inc2, err := orch.BuildIncremental(ctx, scope2, inc1.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(Step 2 Update): %v", err)
	}
	emb.reset()
	rep2, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:         repoDir,
		ViewGen:      inc2.ViewGen,
		ChangedFiles: inc2.ChangedFiles,
		DeletedFiles: inc2.DeletedFiles,
		SkipGit:      true,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(Step 2 Update): %v", err)
	}
	if rep2.CodeChunksUpdated != 1 || emb.texts.Load() != 1 {
		t.Fatalf("Step 2 Update expected 1 re-embed (FuncA), got rep=%+v embedTexts=%d", rep2, emb.texts.Load())
	}
	decARows, err := st.GetVectorChunksByIDs([]string{chunkA.ChunkID})
	if err != nil || len(decARows) != 1 || decARows[0].DriftStatus != "suspect_drift" || decARows[0].AuthorType != "human_verified" {
		t.Fatalf("Step 2 Update expected decision A suspect_drift & preserved, got %+v err=%v", decARows, err)
	}

	// Step 3 (Delete): Delete pkg/b/b.go -> FuncB code chunk deleted, 0 dangling links / FTS5 zombies,
	// linked decision B transitions to orphaned_drift (NOT deleted!), audit log records "orphaned_drift",
	// and VerifyAuditChain() passes!
	if err := os.Remove(filepath.Join(repoDir, "pkg", "b", "b.go")); err != nil {
		t.Fatalf("remove pkg/b/b.go: %v", err)
	}
	scope3 := buildGoScope(repoDir, "pkg/a/a.go", "pkg/c/c.go")
	inc3, err := orch.BuildIncremental(ctx, scope3, inc2.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental(Step 3 Delete): %v", err)
	}
	emb.reset()
	rep3, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:         repoDir,
		ViewGen:      inc3.ViewGen,
		ChangedFiles: inc3.ChangedFiles,
		DeletedFiles: inc3.DeletedFiles,
		SkipGit:      true,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(Step 3 Delete): %v", err)
	}
	if rep3.CodeChunksDeleted == 0 || rep3.DriftReport.ChunksMarkedOrphaned == 0 {
		t.Fatalf("Step 3 Delete expected code chunk deleted and decision marked orphaned, got rep=%+v", rep3)
	}
	if funcBRows, err := st.GetVectorChunksByIDs([]string{"code:" + funcBSymID}); err != nil || len(funcBRows) != 0 {
		t.Fatalf("Step 3 Delete expected FuncB code chunk deleted, got %+v err=%v", funcBRows, err)
	}
	if linksB, err := st.GetLinkedChunksForSymbol(funcBSymID, nil, 10); err != nil || len(linksB) != 0 {
		t.Fatalf("Step 3 Delete expected 0 dangling links for FuncB, got %+v err=%v", linksB, err)
	}
	var ftsZombieCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM vector_chunks_fts WHERE chunk_id = ?`, "code:"+funcBSymID).Scan(&ftsZombieCount); err != nil {
		t.Fatalf("query vector_chunks_fts for FuncB: %v", err)
	}
	if ftsZombieCount != 0 {
		t.Fatalf("Step 3 Delete expected 0 FTS5 zombie rows for FuncB, got %d", ftsZombieCount)
	}
	ftsB, err := st.SearchVectorChunksFTS("FuncB", sqlite.VectorChunkSearchFilter{SourceKinds: []string{"code"}, Limit: 10})
	if err != nil {
		t.Fatalf("SearchVectorChunksFTS(FuncB): %v", err)
	}
	for _, hit := range ftsB {
		if hit.ChunkID == "code:"+funcBSymID {
			t.Fatalf("Step 3 Delete expected FuncB excluded from FTS5 search results, got %+v", ftsB)
		}
	}
	decBRows, err := st.GetVectorChunksByIDs([]string{chunkB.ChunkID})
	if err != nil || len(decBRows) != 1 || decBRows[0].DriftStatus != "orphaned_drift" || decBRows[0].AuthorType != "human_verified" {
		t.Fatalf("Step 3 Delete expected decision B preserved with orphaned_drift, got %+v err=%v", decBRows, err)
	}
	auditB, err := gov.ListAuditLog(stageB.DecisionID, 20)
	if err != nil {
		t.Fatalf("ListAuditLog(B): %v", err)
	}
	foundOrphanAudit := false
	for _, entry := range auditB {
		if entry.Action == "orphaned_drift" && entry.Actor == "system:drift_detector" {
			foundOrphanAudit = true
		}
	}
	if !foundOrphanAudit {
		t.Fatalf("Step 3 Delete expected orphaned_drift audit entry for decision B, got %+v", auditB)
	}
	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("Step 3 Delete VerifyAuditChain failed: %v", err)
	}

	// Step 4 (Doc Add/Update/Delete): Add docs/new.md, edit docs/adr/ADR-001.md, delete docs/old.md with NO Go changes.
	writeRepoFile(t, repoDir, "docs/new.md", "# New Architecture Note\n\nDocuments FuncC integration.\n")
	writeRepoFile(t, repoDir, "docs/adr/ADR-001.md", `# ADR-001: FuncA Contract (Updated)

Linked-Symbols: FuncA

FuncA now increments input by two deterministically.
`)
	if err := os.Remove(filepath.Join(repoDir, "docs", "old.md")); err != nil {
		t.Fatalf("remove docs/old.md: %v", err)
	}

	emb.reset()
	rep4, err := knowledge.SyncWorkspaceIncremental(ctx, st, bridge, knowledge.IncrementalSyncOptions{
		Root:    repoDir,
		ViewGen: inc3.ViewGen,
		SkipGit: true,
	})
	if err != nil {
		t.Fatalf("SyncWorkspaceIncremental(Step 4 Docs): %v", err)
	}
	if rep4.CodeChunksUpdated != 0 || rep4.DocChunksUpdated != 2 || rep4.DocChunksDeleted != 1 || emb.texts.Load() != 2 {
		t.Fatalf("Step 4 Docs expected CodeChunksUpdated=0 DocChunksUpdated=2 DocChunksDeleted=1 embedTexts=2, got rep=%+v embedTexts=%d",
			rep4, emb.texts.Load())
	}
	if oldRows, err := st.GetVectorChunksByIDs([]string{"doc:docs/old.md"}); err != nil || len(oldRows) != 0 {
		t.Fatalf("Step 4 Docs expected docs/old.md deleted, got %+v err=%v", oldRows, err)
	}
	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("Step 4 Docs VerifyAuditChain failed: %v", err)
	}
	t.Logf("TS-14 CRUD verified: Add=%d Update=%d DeleteCode=%d Orphaned=%d DocUpd=%d DocDel=%d",
		rep1.CodeChunksUpdated, rep2.CodeChunksUpdated, rep3.CodeChunksDeleted, rep3.DriftReport.ChunksMarkedOrphaned, rep4.DocChunksUpdated, rep4.DocChunksDeleted)
}
