package setup

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/githistory"
)

func TestSourceIdentityLengthPrefixedGolden(t *testing.T) {
	files := []sourceFile{{OriginID: "repo", Path: "main.go", Kind: "regular", Size: 4, SHA256: "abcd"}}
	if got, want := fileManifestDigest(files), "9eafe104dae0f651f4e29172fea55ae754cce24a25a019cbf2af6028bdc5f35c"; got != want {
		t.Fatalf("file manifest serialization changed: %s, want %s", got, want)
	}
	policy := capturePolicyDigest("committed")
	if want := "ca45be07583b218524a0095fe58bf2a261d1236d7506123bbe0f24cc48645d74"; policy != want {
		t.Fatalf("capture policy serialization changed: %s, want %s", policy, want)
	}
	s := SourceIdentity{ProjectID: "project-one", SourceMode: "committed", SourceCommit: strings.Repeat("a", 40),
		FileManifestDigest: fileManifestDigest(files), CapturePolicyDigest: policy}
	if got, want := sourceSnapshotID(s), "9a6ed3f303e25cc976763af300b2b544907e4bd20a7e2fa6d8c4ccb432c19389"; got != want {
		t.Fatalf("snapshot serialization changed: %s, want %s", got, want)
	}
	if identityHashFields("tuple", "ab", "c") == identityHashFields("tuple", "a", "bc") {
		t.Fatal("length-prefixed tuples collided")
	}
}

func TestKnowledgeInputsChangeDatasetRecipe(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "policy.yaml")
	if err := os.WriteFile(file, []byte("status: proposed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := Options{KnowledgeInputs: []KnowledgeInput{{Role: "knowledge-overlay", Path: root}}}
	first, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("status: verified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("knowledge policy bytes did not change build identity")
	}
}

func identityGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	buf, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, buf)
	}
	return strings.TrimSpace(string(buf))
}

func TestCommittedSourceIdentitySeparatesProjectsAndBytes(t *testing.T) {
	root := t.TempDir()
	identityGit(t, root, "init", "-q")
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityGit(t, root, "add", ".")
	identityGit(t, root, "-c", "commit.gpgsign=false", "-c", "user.email=t@example.org", "-c", "user.name=Test", "commit", "-qm", "first")
	head := identityGit(t, root, "rev-parse", "HEAD")
	first, err := CommittedSourceIdentity(root, "p-first", head)
	if err != nil {
		t.Fatal(err)
	}
	again, err := CommittedSourceIdentity(root, "p-first", head)
	if err != nil || again != first {
		t.Fatalf("source identity not deterministic: %+v, %v", again, err)
	}
	other, err := CommittedSourceIdentity(root, "p-other", head)
	if err != nil || other.SnapshotID == first.SnapshotID {
		t.Fatalf("different project reused snapshot: %+v, %v", other, err)
	}
	if err := os.WriteFile(file, []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := CommittedSourceIdentity(root, "p-first", head)
	if err != nil || changed.SnapshotID == first.SnapshotID {
		t.Fatalf("same HEAD with changed bytes reused snapshot: %+v, %v", changed, err)
	}
	if err := os.WriteFile(file, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	identityGit(t, root, "add", "link.go")
	if _, err := CommittedSourceIdentity(root, "p-first", head); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("tracked symlink followed: %v", err)
	}
}

func TestPinnedIdentityIncludesRecoveryHistoryWithSameHEADAndFiles(t *testing.T) {
	root := t.TempDir()
	identityGit(t, root, "init", "-q")
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte("package sample\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityGit(t, root, "add", ".")
	identityGit(t, root, "-c", "commit.gpgsign=false", "-c", "user.email=t@example.org", "-c", "user.name=Test", "commit", "-qm", "base")
	base := identityGit(t, root, "rev-parse", "HEAD")
	before, err := CommittedSourceIdentity(root, "p", base)
	if err != nil || before.GitRecoveryDigest == "" {
		t.Fatalf("initial recovery identity: %+v %v", before, err)
	}
	// A complete candidate may be promoted while the source input matches.
	dataset := t.TempDir()
	version := filepath.Join(dataset, "v1")
	initialCapture, err := CaptureSource(CaptureOptions{Root: root, Out: version,
		ProjectID: "p", SourceMode: "committed", SourceCommit: base})
	if err != nil || initialCapture.Identity != before {
		t.Fatalf("initial retained source differs from pre-build identity: %v", err)
	}
	buildInputs := "inputs"
	prebuild := writePinnedV2Candidate(t, version, before, buildInputs,
		map[string][]byte{"main.go": []byte("package sample\n")})
	gate := GateOptions{Src: root, ExpectedSourceCommit: base,
		ExpectedSourceSnapshot: before, ExpectedInputDigest: buildInputs,
		ExpectedDatasetID: prebuild.DatasetID}
	if err := Gate(context.Background(), dataset, "v1", gate, nil); err != nil {
		t.Fatalf("unchanged recovery input failed gate: %v", err)
	}
	if err := os.WriteFile(file, []byte("package sample\nvar Lost = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityGit(t, root, "add", ".")
	identityGit(t, root, "-c", "commit.gpgsign=false", "-c", "user.email=t@example.org", "-c", "user.name=Test", "commit", "-qm", "abandoned")
	abandoned := identityGit(t, root, "rev-parse", "HEAD")
	identityGit(t, root, "reset", "--hard", base)
	after, err := CommittedSourceIdentity(root, "p", base)
	if err != nil {
		t.Fatal(err)
	}
	if after.SourceCommit != before.SourceCommit || after.FileManifestDigest != before.FileManifestDigest ||
		after.GitRecoveryDigest == before.GitRecoveryDigest || after.SnapshotID == before.SnapshotID {
		t.Fatalf("same files and HEAD reused recovery identity: before=%+v after=%+v", before, after)
	}
	if err := Gate(context.Background(), dataset, "v1", gate, nil); err == nil ||
		!strings.Contains(err.Error(), "source snapshot changed") {
		t.Fatalf("changed recovery input passed promotion gate: %v", err)
	}
	ids, err := githistory.RecoveryCommitIDs(root, 0)
	if err != nil || len(ids) != 1 || ids[0] != abandoned {
		t.Fatalf("graph recovery selection: %v %v", ids, err)
	}
	input := strings.Repeat("i", 64)
	oldDataset, err := NewDatasetIdentity(before, json.RawMessage(`{"model":"fixture"}`), input)
	if err != nil {
		t.Fatal(err)
	}
	newDataset, err := NewDatasetIdentity(after, json.RawMessage(`{"model":"fixture"}`), input)
	if err != nil || newDataset.DatasetID == oldDataset.DatasetID {
		t.Fatalf("changed recovery history reused dataset ID: %v", err)
	}
	archiveRoot := filepath.Join(t.TempDir(), "candidate")
	captured, err := CaptureSource(CaptureOptions{Root: root, Out: archiveRoot,
		ProjectID: "p", SourceMode: "committed", SourceCommit: base})
	if err != nil || captured.Identity != after {
		t.Fatalf("capture differs from pre-build identity: %+v %v", captured.Identity, err)
	}
	build := filepath.Join(t.TempDir(), "build")
	cleanup, err := captured.MaterializeBuildTree(build)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	stagedIDs, err := githistory.RecoveryCommitIDs(build, 0)
	if err != nil || !slices.Equal(stagedIDs, ids) {
		t.Fatalf("staged CKG recovery input differs from pinned source: %v, want %v: %v", stagedIDs, ids, err)
	}
	clone := filepath.Join(t.TempDir(), "clean")
	identityGit(t, root, "clone", "-q", "--no-local", root, clone)
	clean, err := CommittedSourceIdentity(clone, "p", base)
	if err != nil || clean.FileManifestDigest != after.FileManifestDigest || clean.GitRecoveryDigest != before.GitRecoveryDigest {
		t.Fatalf("independent clone did not exclude recovery history: %+v %v", clean, err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRetainedSource(archiveRoot, after); err != nil {
		t.Fatalf("retained source failed after original Git repository was removed: %v", err)
	}
	replay := filepath.Join(t.TempDir(), "replay")
	replayCleanup, err := captured.MaterializeBuildTree(replay)
	if err != nil {
		t.Fatalf("history archive could not replay without source Git objects: %v", err)
	}
	defer func() { _ = replayCleanup() }()
	replayedIDs, err := githistory.RecoveryCommitIDs(replay, 0)
	if err != nil || !slices.Equal(replayedIDs, ids) || identityGit(t, replay, "rev-parse", "HEAD") != base {
		t.Fatalf("replayed Git history differs from capture: %v, want %v: %v", replayedIDs, ids, err)
	}
	if _, err := os.Stat(filepath.Join(replay, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("replayed repository shares Git objects: %v", err)
	}
}

func TestSnapshotSourceIdentitySeparatesWorkingTreeAndNonGit(t *testing.T) {
	root := t.TempDir()
	identityGit(t, root, "init", "-q")
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte("package before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityGit(t, root, "add", ".")
	identityGit(t, root, "-c", "commit.gpgsign=false", "-c", "user.email=t@example.org", "-c", "user.name=Test", "commit", "-qm", "base")
	head := identityGit(t, root, "rev-parse", "HEAD")
	committed, err := CommittedSourceIdentity(root, "p", head)
	if err != nil {
		t.Fatal(err)
	}
	working, err := SnapshotSourceIdentity(root, "p", "working-tree", head)
	if err != nil || working.SnapshotID == committed.SnapshotID {
		t.Fatalf("mode reused snapshot: %+v %v", working, err)
	}
	if err := os.WriteFile(file, []byte("package after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	modified, err := SnapshotSourceIdentity(root, "p", "working-tree", head)
	if err != nil || modified.SnapshotID == working.SnapshotID {
		t.Fatalf("edit reused snapshot: %+v %v", modified, err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.md"), []byte("# New\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := SnapshotSourceIdentity(root, "p", "working-tree", head)
	if err != nil || added.SnapshotID == modified.SnapshotID {
		t.Fatalf("new file reused snapshot: %+v %v", added, err)
	}
	captured, err := CaptureSource(CaptureOptions{Root: root, Out: filepath.Join(t.TempDir(), "candidate"), ProjectID: "p", SourceMode: "working-tree", SourceCommit: head})
	if err != nil || captured.Identity != added {
		t.Fatalf("capture differs from prebuild identity: %+v %v", captured.Identity, err)
	}
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "main.go"), []byte("package plain\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nonGit, err := SnapshotSourceIdentity(plain, "p", "snapshot-only", "")
	if err != nil || nonGit.SourceCommit != "" {
		t.Fatalf("non-Git source identity: %+v %v", nonGit, err)
	}
	captured, err = CaptureSource(CaptureOptions{Root: plain, Out: filepath.Join(t.TempDir(), "non-git"), ProjectID: "p", SourceMode: "snapshot-only"})
	if err != nil || captured.Identity != nonGit {
		t.Fatalf("non-Git capture differs: %+v %v", captured.Identity, err)
	}
}

func TestDatasetIdentitySeparatesModelAndPolicy(t *testing.T) {
	source := SourceIdentity{ProjectID: "p", SnapshotID: strings.Repeat("a", 64)}
	first, err := NewDatasetIdentity(source, json.RawMessage(`{"model":"m","digest":"one"}`), "policy-one")
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewDatasetIdentity(source, json.RawMessage(`{"digest":"one","model":"m"}`), "policy-one")
	if err != nil || again.DatasetID != first.DatasetID {
		t.Fatalf("JSON key order affected dataset identity: %+v, %v", again, err)
	}
	changedModel, err := NewDatasetIdentity(source, json.RawMessage(`{"model":"m","digest":"two"}`), "policy-one")
	if err != nil || changedModel.DatasetID == first.DatasetID {
		t.Fatalf("model change reused dataset identity: %+v, %v", changedModel, err)
	}
	changedPolicy, err := NewDatasetIdentity(source, json.RawMessage(`{"model":"m","digest":"one"}`), "policy-two")
	if err != nil || changedPolicy.DatasetID == first.DatasetID {
		t.Fatalf("policy change reused dataset identity: %+v, %v", changedPolicy, err)
	}
}

func TestVerifyAlignmentRejectsPartialAndCrossProjectIdentity(t *testing.T) {
	base := t.TempDir()
	graph, vector := filepath.Join(base, "graph"), filepath.Join(base, "vector")
	write := func(graphProject, vectorProject string) {
		writeManifest(t, graph, map[string]any{
			"src_commit": "abc", "graph_digest": "d1", "schema_version": "1.23",
			"project_id": graphProject, "snapshot_id": "s1", "dataset_id": "d1",
			"file_manifest_digest": "files", "capture_policy_digest": "policy", "source_mode": "committed",
		})
		writeManifest(t, vector, map[string]any{
			"src_commit": "abc", "project_id": vectorProject, "snapshot_id": "s1", "dataset_id": "d1",
			"file_manifest_digest": "files", "capture_policy_digest": "policy", "source_mode": "committed",
			"sources": map[string]any{"ckg": map[string]any{"graph_digest": "d1", "src_commit": "abc"}},
		})
	}
	write("first", "first")
	if err := VerifyAlignment(graph, vector, nil); err != nil {
		t.Fatalf("aligned IDs rejected: %v", err)
	}
	write("first", "second")
	if err := VerifyAlignment(graph, vector, nil); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("cross-project IDs accepted: %v", err)
	}
	write("first", "")
	if err := VerifyAlignment(graph, vector, nil); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("partially pinned indexes accepted: %v", err)
	}
}

func TestCandidateIdentityRequiresBothEnginePins(t *testing.T) {
	version := t.TempDir()
	source := SourceIdentity{ProjectID: "p-one", SourceMode: "committed", SourceCommit: "abc",
		FileManifestDigest: strings.Repeat("a", 64), CapturePolicyDigest: capturePolicyDigest("committed")}
	source.SnapshotID = sourceSnapshotID(source)
	space := json.RawMessage(`{"model":"mock","dim":8,"checksum":"provider=mock;model=mock;dim=8"}`)
	prebuild, err := NewDatasetIdentity(source, space, "inputs")
	if err != nil {
		t.Fatal(err)
	}
	pins := map[string]any{"project_id": source.ProjectID, "snapshot_id": source.SnapshotID,
		"dataset_id": prebuild.DatasetID, "source_mode": source.SourceMode,
		"file_manifest_digest": source.FileManifestDigest, "capture_policy_digest": source.CapturePolicyDigest}
	graph := map[string]any{
		"src_commit": "abc", "graph_digest": "g", "schema_version": "1.23",
	}
	vectorManifest := map[string]any{
		"src_commit": "abc", "embedding_model": "mock", "embedding_dim": 8,
		"embedding_checksum": "provider=mock;model=mock;dim=8",
	}
	for key, value := range pins {
		graph[key], vectorManifest[key] = value, value
	}
	writeManifest(t, filepath.Join(version, "graph"), graph)
	writeManifest(t, filepath.Join(version, "vector"), vectorManifest)
	identity, err := PublishCandidateIdentity(version, source, "inputs")
	if err != nil || identity.DatasetID == "" {
		t.Fatalf("publish identity: %+v, %v", identity, err)
	}
	if err := VerifyCandidateIdentity(version, source, "inputs"); err != nil {
		t.Fatalf("candidate verification: %v", err)
	}
	delete(graph, "dataset_id")
	writeManifest(t, filepath.Join(version, "graph"), graph)
	if _, err := PublishCandidateIdentity(version, source, "inputs"); err == nil || !strings.Contains(err.Error(), "native dataset_id missing") {
		t.Fatalf("missing builder-owned pin accepted: %v", err)
	}
	graph["dataset_id"] = identity.DatasetID
	writeManifest(t, filepath.Join(version, "graph"), graph)
	if err := VerifyCandidateIdentity(version, source, "other-inputs"); err == nil {
		t.Fatal("changed inputs accepted")
	}
	var vector map[string]any
	if err := readJSON(filepath.Join(version, "vector", "manifest.json"), &vector); err != nil {
		t.Fatal(err)
	}
	vector["dataset_id"] = "another"
	writeManifest(t, filepath.Join(version, "vector"), vector)
	if err := VerifyCandidateIdentity(version, source, "inputs"); err == nil {
		t.Fatal("mismatched engine dataset accepted")
	}
	vector["dataset_id"] = identity.DatasetID
	vector["embedding_checksum"] = "different-space"
	writeManifest(t, filepath.Join(version, "vector"), vector)
	if err := VerifyCandidateIdentity(version, source, "inputs"); err == nil {
		t.Fatal("changed embedding identity accepted")
	}
}

func TestConfiguredInputDigestDetectsPolicyAndPackChanges(t *testing.T) {
	root := t.TempDir()
	policy := filepath.Join(root, "policy.yaml")
	pack := filepath.Join(root, "pack")
	if err := os.Mkdir(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policy, []byte("rules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := Options{PolicyFile: policy, DomainKnowledge: pack}
	first, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pack, "fact.yaml"), []byte("id: one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := ConfiguredInputDigest(o)
	if err != nil || first == second {
		t.Fatalf("added pack file did not change input digest: %q %q %v", first, second, err)
	}
	if err := os.Symlink(policy, filepath.Join(pack, "linked.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfiguredInputDigest(o); err == nil {
		t.Fatal("symlink in knowledge pack was followed")
	}
}

func TestConfiguredInputDigestPinsBuilderBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ckg")
	if err := os.WriteFile(path, []byte("builder-one"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := Options{GraphBin: path}
	first, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("builder-two"), 0o755); err != nil {
		t.Fatal(err)
	}
	second, err := ConfiguredInputDigest(o)
	if err != nil || first == second {
		t.Fatalf("changed engine executable reused dataset recipe digest: %q %q %v", first, second, err)
	}
}

func TestPromoteRejectsCrossProjectAndTamperedRollback(t *testing.T) {
	dataset := t.TempDir()
	build := func(version, project string) {
		root := filepath.Join(dataset, version)
		source := SourceIdentity{ProjectID: project, SourceMode: "committed", SourceCommit: "abc",
			FileManifestDigest: strings.Repeat("a", 64), CapturePolicyDigest: capturePolicyDigest("committed")}
		source.SnapshotID = sourceSnapshotID(source)
		identity, err := NewDatasetIdentity(source, json.RawMessage(`{"model":"mock","dim":8,"checksum":"mock-space"}`), "inputs")
		if err != nil {
			t.Fatal(err)
		}
		graph := map[string]any{
			"src_commit": "abc", "graph_digest": "g", "schema_version": "1.23",
		}
		vector := map[string]any{
			"src_commit": "abc", "embedding_model": "mock", "embedding_dim": 8,
			"embedding_checksum": "mock-space", "sources": map[string]any{
				"ckg": map[string]any{"src_commit": "abc", "graph_digest": "g"},
			},
		}
		for _, manifest := range []map[string]any{graph, vector} {
			addNativePins(manifest, source, identity.DatasetID)
		}
		writeManifest(t, filepath.Join(root, "graph"), graph)
		writeManifest(t, filepath.Join(root, "vector"), vector)
		if _, err := PublishCandidateIdentity(root, source, "inputs"); err != nil {
			t.Fatal(err)
		}
	}
	build("v1", "first")
	build("v2", "second")
	if _, err := Promote(dataset, "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := Promote(dataset, "v2"); err == nil || !strings.Contains(err.Error(), "project IDs") {
		t.Fatalf("cross-project promotion accepted: %v", err)
	}
	if current, _ := os.Readlink(filepath.Join(dataset, "current")); current != "v1" {
		t.Fatalf("failed promotion moved current to %q", current)
	}
	if _, err := Promote(dataset, "../outside"); err == nil {
		t.Fatal("path traversal accepted by promote")
	}
	if err := os.Remove(filepath.Join(dataset, "v1", "dataset-identity.json")); err != nil {
		t.Fatal(err)
	}
	if err := Rollback(dataset, "v1"); err == nil {
		t.Fatal("rollback accepted a missing pinned identity")
	}
}

func TestGateRejectsEmbeddingSpaceChangedAfterPrebuildIdentity(t *testing.T) {
	src := t.TempDir()
	content := []byte("package sample\n")
	if err := os.WriteFile(filepath.Join(src, "main.go"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	dataset := t.TempDir()
	version := filepath.Join(dataset, "v1")
	captured, err := CaptureSource(CaptureOptions{Root: src, Out: version, ProjectID: "p", SourceMode: "snapshot-only"})
	if err != nil {
		t.Fatal(err)
	}
	source := captured.Identity
	// The build ran with a 256-dimension hash space; the pre-build identity
	// pinned a 128-dimension one.
	built := writePinnedV2Candidate(t, version, source, "inputs", map[string][]byte{"main.go": content})
	before, err := ResolveV2EmbeddingIdentity(context.Background(), Options{Embedder: "hash", EmbedDim: 128})
	if err != nil {
		t.Fatal(err)
	}
	prebuild, err := NewDatasetIdentity(source, before, "inputs")
	if err != nil || prebuild.DatasetID == built.DatasetID {
		t.Fatalf("embedding space did not change the dataset ID: %v", err)
	}
	err = Gate(context.Background(), dataset, "v1", GateOptions{Src: src, ExpectedSourceSnapshot: source,
		ExpectedInputDigest: "inputs", ExpectedDatasetID: prebuild.DatasetID}, nil)
	if err == nil || !strings.Contains(err.Error(), "pre-build identity") {
		t.Fatalf("changed embedding space passed candidate gate: %v", err)
	}
	if err := Gate(context.Background(), dataset, "v1", GateOptions{Src: src, ExpectedSourceSnapshot: source,
		ExpectedInputDigest: "inputs", ExpectedDatasetID: built.DatasetID}, nil); err != nil {
		t.Fatalf("unchanged embedding space failed the candidate gate: %v", err)
	}
}

// writePinnedV2Candidate builds a pinned v2 candidate in version the way the
// plan leaves it: graph_v2.db holding files at the source commit, the stamped
// v2 manifest, and the published dataset identity. It returns the identity
// the build pinned before it ran.
func writePinnedV2Candidate(t *testing.T, version string, source SourceIdentity, inputDigest string, files map[string][]byte) DatasetIdentity {
	t.Helper()
	writeTestV2DB(t, filepath.Join(version, V2DBFilename), source.SourceCommit, files, 3, 2, 4, 2, "local-hash-256", 256)
	o := Options{Src: "/src", Out: version, Embedder: "hash", ProjectID: source.ProjectID,
		SnapshotID: source.SnapshotID, FileManifestDigest: source.FileManifestDigest,
		CapturePolicyDigest: source.CapturePolicyDigest, SourceMode: source.SourceMode}
	embedding, err := ResolveV2EmbeddingIdentity(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	prebuild, err := NewDatasetIdentity(source, embedding, inputDigest)
	if err != nil {
		t.Fatal(err)
	}
	o.DatasetID = prebuild.DatasetID
	if _, err := VerifyAndWriteV2Manifest(context.Background(), o, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := PublishCandidateIdentity(version, source, inputDigest); err != nil {
		t.Fatal(err)
	}
	return prebuild
}

func addNativePins(manifest map[string]any, source SourceIdentity, datasetID string) {
	manifest["project_id"] = source.ProjectID
	manifest["snapshot_id"] = source.SnapshotID
	manifest["dataset_id"] = datasetID
	manifest["source_mode"] = source.SourceMode
	manifest["file_manifest_digest"] = source.FileManifestDigest
	manifest["capture_policy_digest"] = source.CapturePolicyDigest
}

func TestBuildSourceScopeChangesDatasetRecipe(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "build-sources.json")
	o := Options{VectorBuildSources: file}
	if err := os.WriteFile(file, []byte(`{"schema_version":1,"paths":["build/a.go"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"schema_version":1,"paths":["build/b.go"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("scope change reused dataset recipe")
	}
	o.VectorBuildSources = ""
	original, err := ConfiguredInputDigest(o)
	if err != nil {
		t.Fatal(err)
	}
	if original == first || original == second {
		t.Fatal("source exception did not change default recipe")
	}
}

// TestConfiguredInputDigestCoversBuildOptions: other build options give
// another scope, so they must give another input digest; the binaries named
// only for the check do not change it.
func TestConfiguredInputDigestCoversBuildOptions(t *testing.T) {
	digest := func(b BuildOptions) string {
		t.Helper()
		d, err := ConfiguredInputDigest(Options{BuildOptions: b})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	none := digest(BuildOptions{})
	tagged := digest(BuildOptions{Tags: []string{"ckzg"}, TagsSet: true})
	cleared := digest(BuildOptions{TagsSet: true})
	if none == tagged || tagged == cleared || none == cleared {
		t.Errorf("digests do not follow the options: %s %s %s", none, tagged, cleared)
	}
	if digest(BuildOptions{Tags: []string{"ckzg"}, TagsSet: true, Binaries: []string{"/b/gstable"}}) != tagged {
		t.Error("a checked binary changed the digest")
	}
}
