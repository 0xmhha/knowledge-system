package setup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeAlignedVersion writes a legacy v1 version dir (aligned graph+vector
// manifests: commit abc, digest d1, schema 1.23). The v1 engine is removed,
// but versions it built stay on disk for promotion and rollback.
func writeAlignedVersion(t *testing.T, verDir string) {
	t.Helper()
	writeManifest(t, filepath.Join(verDir, "graph"),
		map[string]any{"src_commit": "abc", "graph_digest": "d1", "schema_version": "1.23"})
	writeManifest(t, filepath.Join(verDir, "vector"), map[string]any{
		"src_commit": "abc", "chunk_count": 10, "symbol_count": 8, "canonical_count": 8,
		"sources": map[string]any{"ckg": map[string]any{"graph_digest": "d1", "src_commit": "abc"}},
	})
}

func TestPromoteAndRollback(t *testing.T) {
	ds := t.TempDir()
	for _, v := range []string{"v1", "v2"} {
		if err := os.MkdirAll(filepath.Join(ds, v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prev, err := Promote(ds, "v1")
	if err != nil || prev != "" {
		t.Fatalf("promote v1: prev=%q err=%v", prev, err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Errorf("current -> %q, want v1", got)
	}
	prev, err = Promote(ds, "v2")
	if err != nil || prev != "v1" {
		t.Fatalf("promote v2: prev=%q (want v1) err=%v", prev, err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v2" {
		t.Errorf("current -> %q, want v2", got)
	}
	if err := Rollback(ds, "v1"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Errorf("after rollback current -> %q, want v1", got)
	}
	if _, err := Promote(ds, "missing"); err == nil {
		t.Error("promote of a missing version should fail")
	}
}

func TestPromotionLockRejectsConcurrentSwapAndLinkedLock(t *testing.T) {
	ds := t.TempDir()
	if err := os.Mkdir(filepath.Join(ds, "v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := withPromotionLock(ds, func() (string, error) {
			close(entered)
			<-release
			return "", nil
		})
		done <- err
	}()
	<-entered
	if _, err := Promote(ds, "v1"); err == nil || !strings.Contains(err.Error(), "another promotion") {
		t.Fatalf("concurrent promotion was accepted: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := Promote(ds, "v1"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(ds, ".promotion.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ds, "current"), filepath.Join(ds, ".promotion.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := Promote(ds, "v1"); err == nil {
		t.Fatal("promotion followed a linked lock file")
	}
}

func TestReindexLock(t *testing.T) {
	ds := t.TempDir()
	l, err := acquireReindexLock(ds)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := acquireReindexLock(ds); err == nil {
		t.Error("second acquire should fail while held")
	}
	l.release()
	if l2, err := acquireReindexLock(ds); err != nil {
		t.Errorf("acquire after release: %v", err)
	} else {
		l2.release()
	}
}

func TestReindexLock_StealsStaleLock(t *testing.T) {
	ds := t.TempDir()
	// A lock left behind by a dead owner: an unreachable PID and an ancient
	// acquire time. A crash-abandoned lock must not wedge future reindexes.
	if err := os.WriteFile(filepath.Join(ds, ".reindex.lock"), []byte("2147483000\n1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := acquireReindexLock(ds)
	if err != nil {
		t.Fatalf("a dead-owner lock should be reclaimed, got %v", err)
	}
	l.release()
}

// gateRunner runs a plan's in-process verification steps and treats every
// subprocess step as a no-op success.
type gateRunner struct{}

func (gateRunner) Run(_ context.Context, s Step, emit func(Event)) error {
	if s.Verify != nil {
		return s.Verify(emit)
	}
	return nil
}

// writeGatedV2Version writes a v2 candidate (graph_v2.db plus a stamped
// v2-manifest.json) the way the plan's build and verify-v2 steps leave it.
// extraSQL runs against the database before the manifest is stamped.
func writeGatedV2Version(t *testing.T, vdir, commit string, chunks int, extraSQL string) {
	t.Helper()
	dbPath := filepath.Join(vdir, V2DBFilename)
	writeTestV2DB(t, dbPath, commit, map[string][]byte{"main.go": []byte("package fixture\n")}, 3, 2, chunks, 2, "local-hash-256", 256)
	if extraSQL != "" {
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(extraSQL); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// SkipVector stamps an empty candidate too, so the chunk gate is the one
	// that rejects it.
	o := Options{Src: "/src", Out: vdir, Embedder: "hash", SkipVector: chunks == 0}
	if _, err := VerifyAndWriteV2Manifest(context.Background(), o, nil); err != nil {
		t.Fatal(err)
	}
	if chunks == 0 {
		var m V2Manifest
		if err := readJSON(filepath.Join(vdir, V2ManifestFilename), &m); err != nil {
			t.Fatal(err)
		}
		m.WithKnowledge = true
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, V2ManifestFilename), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGate(t *testing.T) {
	const danglingRef = `CREATE TABLE parent (id INTEGER PRIMARY KEY);
CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES parent(id));
INSERT INTO child (id, parent_id) VALUES (1, 99);`
	for _, tc := range []struct {
		name    string
		chunks  int
		sql     string
		wantErr string
	}{
		{name: "verified candidate passes", chunks: 4},
		{name: "empty knowledge index", chunks: 0, wantErr: "vector chunks"},
		{name: "dangling reference", chunks: 4, sql: danglingRef, wantErr: "dangling references: child->parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataset := t.TempDir()
			writeGatedV2Version(t, filepath.Join(dataset, "v1"), "abc", tc.chunks, tc.sql)
			var passed bool
			err := Gate(context.Background(), dataset, "v1", GateOptions{Src: "/src"}, func(e Event) {
				passed = passed || strings.Contains(e.Message, "v2 gate passed")
			})
			if tc.wantErr == "" {
				if err != nil || !passed {
					t.Fatalf("gate = %v (passed event %v); want pass", err, passed)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("gate = %v; want error containing %q", err, tc.wantErr)
			}
		})
	}

	// A manifest whose view_gen disagrees with the database is rejected.
	dataset := t.TempDir()
	vdir := filepath.Join(dataset, "v1")
	writeGatedV2Version(t, vdir, "abc", 4, "")
	var m V2Manifest
	if err := readJSON(filepath.Join(vdir, V2ManifestFilename), &m); err != nil {
		t.Fatal(err)
	}
	m.ViewGen++
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, V2ManifestFilename), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Gate(context.Background(), dataset, "v1", GateOptions{}, nil); err == nil || !strings.Contains(err.Error(), "view_gen") {
		t.Fatalf("view_gen mismatch passed the gate: %v", err)
	}

	// A legacy v1 version dir cannot be gated: its checks ran ckg commands
	// that no longer exist.
	legacy := t.TempDir()
	writeAlignedVersion(t, filepath.Join(legacy, "v1"))
	if err := Gate(context.Background(), legacy, "v1", GateOptions{}, nil); err == nil || !strings.Contains(err.Error(), "no v2 dataset") {
		t.Fatalf("legacy v1 candidate gated: %v", err)
	}
}

func TestGateCommittedSourceCannotMoveBeforePromotion(t *testing.T) {
	repo := t.TempDir()
	gateGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gateGit(t, repo, "add", ".")
	gateGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	commit := gateGit(t, repo, "rev-parse", "HEAD")
	dataset := t.TempDir()
	writeGatedV2Version(t, filepath.Join(dataset, "v1"), commit, 4, "")
	opts := GateOptions{Src: repo, ExpectedSourceCommit: commit}
	if err := Gate(context.Background(), dataset, "v1", opts, nil); err != nil {
		t.Fatalf("clean committed candidate rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.go"), []byte("package fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Gate(context.Background(), dataset, "v1", opts, nil); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatalf("candidate from mutated source passed: %v", err)
	}
	if err := os.Remove(filepath.Join(repo, "new.go")); err != nil {
		t.Fatal(err)
	}
	opts.ExpectedSourceCommit = strings.Repeat("a", 40)
	if err := Gate(context.Background(), dataset, "v1", opts, nil); err == nil || !strings.Contains(err.Error(), "pre-build commit") {
		t.Fatalf("candidate with different pre-build commit passed: %v", err)
	}
}

func argAfter(cmd []string, flag string) string {
	for i, a := range cmd {
		if a == flag && i+1 < len(cmd) {
			return cmd[i+1]
		}
	}
	return ""
}

func TestReindex(t *testing.T) {
	ds := t.TempDir()
	// No engine set: the default is v2.
	o := Options{Src: "/src", Out: ds, Embedder: "hash"}
	gopt := GateOptions{}

	// happy path: build v1 → gate → promote.
	if err := Reindex(context.Background(), o, "v1", gopt, v2BuildRunner{t: t, commitSHA: "abc"}, nil); err != nil {
		t.Fatalf("reindex v1: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Fatalf("current -> %q, want v1", got)
	}

	// gate failure: current must stay on v1, and v2 kept for diagnosis.
	err := Reindex(context.Background(), o, "v2", gopt, v2BuildRunner{t: t, commitSHA: "abc", zeroChunks: true}, nil)
	if err == nil {
		t.Fatal("reindex with empty vector index should fail the gate")
	}
	if got, _ := os.Readlink(filepath.Join(ds, "current")); got != "v1" {
		t.Errorf("after gate failure current -> %q, want v1 (unchanged)", got)
	}
	if _, statErr := os.Stat(filepath.Join(ds, "v2")); statErr != nil {
		t.Errorf("failed version v2 should be kept for diagnosis: %v", statErr)
	}
	// lock released after each run
	if l, err := acquireReindexLock(ds); err != nil {
		t.Errorf("lock not released after reindex: %v", err)
	} else {
		l.release()
	}

	// The removed v1 engine fails before any version directory is created.
	o.Engine = "v1"
	if err := Reindex(context.Background(), o, "v3", gopt, v2BuildRunner{t: t, commitSHA: "abc"}, nil); !errors.Is(err, ErrEngineRemoved) {
		t.Fatalf("reindex with engine v1 = %v; want ErrEngineRemoved", err)
	}
	if _, statErr := os.Stat(filepath.Join(ds, "v3")); !os.IsNotExist(statErr) {
		t.Fatalf("engine v1 reindex created a version dir: %v", statErr)
	}
}
