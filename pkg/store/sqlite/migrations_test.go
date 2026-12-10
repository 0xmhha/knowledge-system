package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrations_FreshAndIdempotent_TS16(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fresh_migrations.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion before Migrate: %v", err)
	}
	if ver != 0 {
		t.Fatalf("SchemaVersion before Migrate = %d, want 0", ver)
	}

	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate (1st): %v", err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate (2nd): %v", err)
	}

	ver, err = st.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion after Migrate: %v", err)
	}
	if ver != 3 {
		t.Fatalf("SchemaVersion after Migrate = %d, want 3", ver)
	}

	if err := st.VerifyForeignKeys(); err != nil {
		t.Fatalf("VerifyForeignKeys: %v", err)
	}

	rows, err := st.DB().Query(`SELECT version, name, applied_at, checksum FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	defer func() { _ = rows.Close() }()

	type migRow struct {
		version   int
		name      string
		appliedAt int64
		checksum  string
	}
	var got []migRow
	for rows.Next() {
		var r migRow
		if err := rows.Scan(&r.version, &r.name, &r.appliedAt, &r.checksum); err != nil {
			t.Fatalf("scan schema_migrations: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate schema_migrations: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("schema_migrations row count = %d, want 3", len(got))
	}
	if got[0].version != 1 || got[0].name != "v2_5_baseline" || got[0].checksum == "" || got[0].appliedAt <= 0 {
		t.Fatalf("unexpected migration 1 row: %+v", got[0])
	}
	if got[1].version != 2 || got[1].name != "v2_6_audit_hash_chain_and_quarantine" || got[1].checksum == "" || got[1].appliedAt <= 0 {
		t.Fatalf("unexpected migration 2 row: %+v", got[1])
	}
	if got[2].version != 3 || got[2].name != "v2_7_ontology_tables" || got[2].checksum == "" || got[2].appliedAt <= 0 {
		t.Fatalf("unexpected migration 3 row: %+v", got[2])
	}

	for _, tbl := range []string{"ontology_concepts", "ontology_terms", "ontology_requirements", "ontology_evidence_spans", "ontology_assertions"} {
		ok, err := st.tableExists(tbl)
		if err != nil || !ok {
			t.Fatalf("expected ontology table %s to exist (ok=%v, err=%v)", tbl, ok, err)
		}
	}
	if _, err := st.DB().Exec(`INSERT INTO ontology_terms (term_id, concept_id, value, norm_value) VALUES ('t:orphan', 'c:missing', 'Orphan', 'orphan')`); err == nil {
		t.Fatalf("expected foreign key failure inserting ontology_terms with missing concept_id")
	}
	if err := st.VerifyForeignKeys(); err != nil {
		t.Fatalf("VerifyForeignKeys after ontology check: %v", err)
	}

	// Verify drift_status CHECK constraint allows new quarantine/orphan states and rejects invalid ones.
	vec := packFloat32s([]float32{0.5, 0.5})
	for _, status := range []string{"fresh", "suspect_drift", "orphaned_drift", "superseded", "quarantined_untrusted"} {
		if _, err := st.DB().Exec(
			`INSERT INTO vector_chunks (chunk_id, source_kind, body_text, embed_model, dims, vec_f32, drift_status)
			 VALUES (?, 'adr', 'body', 'm', 2, ?, ?)`,
			"chk:"+status, vec, status,
		); err != nil {
			t.Fatalf("insert drift_status %q failed: %v", status, err)
		}
	}
	if _, err := st.DB().Exec(
		`INSERT INTO vector_chunks (chunk_id, source_kind, body_text, embed_model, dims, vec_f32, drift_status)
		 VALUES ('chk:invalid', 'adr', 'body', 'm', 2, ?, 'bogus_status')`,
		vec,
	); err == nil {
		t.Fatalf("expected CHECK constraint failure for invalid drift_status, got nil")
	}

	// Verify decision_audit_log has hash chain columns and append-only triggers remain active.
	if _, err := st.DB().Exec(
		`INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at)
		 VALUES ('pd-m1', 'Title', 'Body', 'pending', 1700000000)`,
	); err != nil {
		t.Fatalf("insert pending_decisions: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at, prev_hash, entry_hash, payload_sha256)
		 VALUES ('pd-m1', 'staged', 'agent', 'ok', 1700000001, 'genesis', 'abc', 'def')`,
	); err != nil {
		t.Fatalf("insert decision_audit_log with hash chain columns: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE decision_audit_log SET reason = 'tamper' WHERE decision_id = 'pd-m1'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected UPDATE to fail with append-only trigger, got %v", err)
	}
	if _, err := st.DB().Exec(`DELETE FROM decision_audit_log WHERE decision_id = 'pd-m1'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected DELETE to fail with append-only trigger, got %v", err)
	}
}

func TestMigrations_LegacyV20Upgrade_And_AuditTriggers_TS16(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_v20_upgrade.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	legacyDDL := `
CREATE TABLE vector_chunks (
  chunk_id    TEXT PRIMARY KEY,
  source_kind TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy')),
  language    TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL DEFAULT '',
  body_text   TEXT NOT NULL,
  verified    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL DEFAULT 0,
  embed_model TEXT NOT NULL,
  dims        INTEGER NOT NULL,
  vec_f32     BLOB NOT NULL
) WITHOUT ROWID;
CREATE TABLE chunk_symbol_links (
  chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
  symbol_id  TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests')),
  weight     REAL NOT NULL DEFAULT 1.0,
  provenance TEXT NOT NULL DEFAULT 'deterministic',
  PRIMARY KEY (chunk_id, symbol_id, role)
) WITHOUT ROWID;
CREATE TABLE pending_decisions (
  decision_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  body_text TEXT NOT NULL,
  rationale_slot TEXT NOT NULL DEFAULT '',
  symbol_ids_json TEXT NOT NULL DEFAULT '[]',
  supersedes_chunk_id TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL DEFAULT '',
  proposer TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending',
  conflict_warnings_json TEXT NOT NULL DEFAULT '[]',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0,
  reviewed_at INTEGER,
  reviewer TEXT NOT NULL DEFAULT '',
  review_note TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE decision_audit_log (
  audit_id INTEGER PRIMARY KEY AUTOINCREMENT,
  decision_id TEXT NOT NULL REFERENCES pending_decisions(decision_id) ON DELETE CASCADE,
  action TEXT NOT NULL,
  actor TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0
);
CREATE TRIGGER trg_decision_audit_no_update
BEFORE UPDATE ON decision_audit_log
BEGIN
  SELECT RAISE(ABORT, 'decision_audit_log is append-only: UPDATE forbidden');
END;
CREATE TRIGGER trg_decision_audit_no_delete
BEFORE DELETE ON decision_audit_log
BEGIN
  SELECT RAISE(ABORT, 'decision_audit_log is append-only: DELETE forbidden');
END;`
	if _, err := st.DB().Exec(legacyDDL); err != nil {
		t.Fatalf("seed legacy DDL: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO vector_chunks (chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32)
		 VALUES ('legacy:vc1', 'adr', 'markdown', 'LegacyADR', 'Preserve invariants', 1, 1700000000, 'm', 2, ?)`,
		packFloat32s([]float32{0.6, 0.8}),
	); err != nil {
		t.Fatalf("seed legacy vector_chunks: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role, weight, provenance)
		 VALUES ('legacy:vc1', 'go:pkg:Fn', 'constrains', 1.0, 'human_verified')`,
	); err != nil {
		t.Fatalf("seed legacy chunk_symbol_links: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at)
		 VALUES ('pd-legacy', 'Legacy', 'Legacy decision', 'pending', 1700000000)`,
	); err != nil {
		t.Fatalf("seed legacy pending_decisions: %v", err)
	}
	if _, err := st.DB().Exec(
		`INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at)
		 VALUES ('pd-legacy', 'staged', 'agent', 'legacy row', 1700000001)`,
	); err != nil {
		t.Fatalf("seed legacy decision_audit_log: %v", err)
	}

	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	ver, err := st.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if ver != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", ver)
	}
	if err := st.VerifyForeignKeys(); err != nil {
		t.Fatalf("VerifyForeignKeys: %v", err)
	}

	// Legacy vector_chunks and chunk_symbol_links survived.
	links, err := st.GetLinkedChunksForSymbol("go:pkg:Fn", nil, 10)
	if err != nil || len(links) != 1 || links[0].Chunk.ChunkID != "legacy:vc1" {
		t.Fatalf("legacy chunk/link lost after migration: %+v err=%v", links, err)
	}

	// Legacy audit row survived with default empty hashes and triggers still enforce append-only.
	var prevHash, entryHash, payloadSHA string
	if err := st.DB().QueryRow(
		`SELECT prev_hash, entry_hash, payload_sha256 FROM decision_audit_log WHERE decision_id = 'pd-legacy'`,
	).Scan(&prevHash, &entryHash, &payloadSHA); err != nil {
		t.Fatalf("query upgraded decision_audit_log row: %v", err)
	}
	if prevHash != "" || entryHash != "" || payloadSHA != "" {
		t.Fatalf("expected empty default hashes on legacy row, got prev=%q entry=%q payload=%q", prevHash, entryHash, payloadSHA)
	}
	if _, err := st.DB().Exec(`UPDATE decision_audit_log SET reason = 'rewritten' WHERE decision_id = 'pd-legacy'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected UPDATE to fail on upgraded DB, got %v", err)
	}

	// New quarantined_untrusted and orphaned_drift statuses are accepted.
	if _, err := st.DB().Exec(
		`INSERT INTO vector_chunks (chunk_id, source_kind, body_text, embed_model, dims, vec_f32, drift_status)
		 VALUES ('new:quar', 'doc', 'quarantined', 'm', 2, ?, 'quarantined_untrusted')`,
		packFloat32s([]float32{1, 0}),
	); err != nil {
		t.Fatalf("insert quarantined_untrusted chunk after upgrade: %v", err)
	}
}

func TestMigrations_FaultInjectionAtomicRollback_TS16(t *testing.T) {
	// Case 1: Fault during v1 on fresh DB leaves SchemaVersion=0 and no schema_migrations table.
	t.Run("rollback_v1_fresh_db", func(t *testing.T) {
		st, err := Open(filepath.Join(t.TempDir(), "rollback_v1.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		injected := errors.New("injected v1 failure")
		err = st.migrateWithHook(func(version int) error {
			if version == 1 {
				return injected
			}
			return nil
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected injected error, got %v", err)
		}
		ver, err := st.SchemaVersion()
		if err != nil {
			t.Fatalf("SchemaVersion: %v", err)
		}
		if ver != 0 {
			t.Fatalf("SchemaVersion after v1 rollback = %d, want 0", ver)
		}
		vcExists, err := st.tableExists("vector_chunks")
		if err != nil {
			t.Fatalf("tableExists(vector_chunks): %v", err)
		}
		if vcExists {
			t.Fatalf("expected vector_chunks to be rolled back on v1 failure")
		}
	})

	// Case 2: Fault during v2 after v1 committed leaves v1 intact, existing data intact,
	// no partial v2 columns, and recovery Migrate() completes v2 cleanly.
	t.Run("rollback_v2_preserves_v1_and_data", func(t *testing.T) {
		st, err := Open(filepath.Join(t.TempDir(), "rollback_v2.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Run only v1 by aborting v2 first, or seed after v1.
		injected := errors.New("injected v2 failure")
		err = st.migrateWithHook(func(version int) error {
			if version == 2 {
				return injected
			}
			return nil
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected injected v2 error, got %v", err)
		}

		ver, err := st.SchemaVersion()
		if err != nil {
			t.Fatalf("SchemaVersion after v2 rollback: %v", err)
		}
		if ver != 1 {
			t.Fatalf("SchemaVersion after v2 rollback = %d, want 1", ver)
		}

		// Seed v1 rows and attempt v2 again with another fault injection.
		if _, err := st.DB().Exec(
			`INSERT INTO vector_chunks (chunk_id, source_kind, body_text, embed_model, dims, vec_f32)
			 VALUES ('vc:v1', 'adr', 'v1 body', 'm', 2, ?)`,
			packFloat32s([]float32{0.1, 0.9}),
		); err != nil {
			t.Fatalf("insert v1 vector_chunk: %v", err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role) VALUES ('vc:v1', 'go:app:Fn', 'constrains')`,
		); err != nil {
			t.Fatalf("insert v1 chunk_symbol_link: %v", err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at)
			 VALUES ('pd:v1', 'T', 'B', 'pending', 1700000000)`,
		); err != nil {
			t.Fatalf("insert v1 pending_decisions: %v", err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO decision_audit_log (decision_id, action, actor, reason, created_at)
			 VALUES ('pd:v1', 'staged', 'agent', 'v1 audit', 1700000001)`,
		); err != nil {
			t.Fatalf("insert v1 decision_audit_log: %v", err)
		}

		err = st.migrateWithHook(func(version int) error {
			if version == 2 {
				return injected
			}
			return nil
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected second injected v2 error, got %v", err)
		}

		// Verify prev_hash was rolled back and does NOT exist on decision_audit_log yet.
		if _, err := st.DB().Exec(`SELECT prev_hash FROM decision_audit_log LIMIT 1`); err == nil {
			t.Fatalf("expected prev_hash column to be rolled back on v2 failure")
		}
		if ver, err := st.SchemaVersion(); err != nil || ver != 1 {
			t.Fatalf("SchemaVersion = %d (err=%v), want 1", ver, err)
		}
		if err := st.VerifyForeignKeys(); err != nil {
			t.Fatalf("VerifyForeignKeys after v2 rollback: %v", err)
		}

		// Now run normal Migrate() without hook and confirm clean upgrade to v3.
		if err := st.Migrate(); err != nil {
			t.Fatalf("recovery Migrate: %v", err)
		}
		if ver, err := st.SchemaVersion(); err != nil || ver != 3 {
			t.Fatalf("SchemaVersion after recovery = %d (err=%v), want 3", ver, err)
		}
		if err := st.VerifyForeignKeys(); err != nil {
			t.Fatalf("VerifyForeignKeys after recovery: %v", err)
		}

		var prevHash string
		if err := st.DB().QueryRow(`SELECT prev_hash FROM decision_audit_log WHERE decision_id = 'pd:v1'`).Scan(&prevHash); err != nil {
			t.Fatalf("query prev_hash after recovery: %v", err)
		}
		links, err := st.GetLinkedChunksForSymbol("go:app:Fn", nil, 10)
		if err != nil || len(links) != 1 || links[0].Chunk.ChunkID != "vc:v1" {
			t.Fatalf("expected vc:v1 link preserved after recovery, got %+v err=%v", links, err)
		}
	})

	// Case 3: Fault during v3 after v1+v2 committed leaves v2 intact, no ontology tables,
	// and recovery Migrate() completes v3 cleanly with zero FK violations.
	t.Run("rollback_v3_preserves_v2_and_data", func(t *testing.T) {
		st, err := Open(filepath.Join(t.TempDir(), "rollback_v3.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		injected := errors.New("injected v3 failure")
		err = st.migrateWithHook(func(version int) error {
			if version == 3 {
				return injected
			}
			return nil
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected injected v3 error, got %v", err)
		}
		if ver, err := st.SchemaVersion(); err != nil || ver != 2 {
			t.Fatalf("SchemaVersion after v3 rollback = %d (err=%v), want 2", ver, err)
		}
		for _, tbl := range []string{"ontology_concepts", "ontology_terms", "ontology_requirements", "ontology_evidence_spans", "ontology_assertions"} {
			if exists, err := st.tableExists(tbl); err != nil || exists {
				t.Fatalf("expected %s rolled back on v3 failure (exists=%v, err=%v)", tbl, exists, err)
			}
		}
		if err := st.VerifyForeignKeys(); err != nil {
			t.Fatalf("VerifyForeignKeys after v3 rollback: %v", err)
		}

		if err := st.Migrate(); err != nil {
			t.Fatalf("recovery Migrate v3: %v", err)
		}
		if ver, err := st.SchemaVersion(); err != nil || ver != 3 {
			t.Fatalf("SchemaVersion after v3 recovery = %d (err=%v), want 3", ver, err)
		}
		if err := st.VerifyForeignKeys(); err != nil {
			t.Fatalf("VerifyForeignKeys after v3 recovery: %v", err)
		}
		for _, tbl := range []string{"ontology_concepts", "ontology_terms", "ontology_requirements", "ontology_evidence_spans", "ontology_assertions"} {
			if exists, err := st.tableExists(tbl); err != nil || !exists {
				t.Fatalf("expected %s after v3 recovery (exists=%v, err=%v)", tbl, exists, err)
			}
		}
	})
}

func TestMigrations_AutoVerifyForeignKeysAndRollback_S07_TS16(t *testing.T) {
	t.Run("rollback_on_fk_violation_during_migration", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fk_violation_migration.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		legacyDDL := `
CREATE TABLE vector_chunks (
  chunk_id    TEXT PRIMARY KEY,
  source_kind TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy')),
  language    TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL DEFAULT '',
  body_text   TEXT NOT NULL,
  verified    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL DEFAULT 0,
  embed_model TEXT NOT NULL,
  dims        INTEGER NOT NULL,
  vec_f32     BLOB NOT NULL
) WITHOUT ROWID;
CREATE TABLE chunk_symbol_links (
  chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
  symbol_id  TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests')),
  weight     REAL NOT NULL DEFAULT 1.0,
  provenance TEXT NOT NULL DEFAULT 'deterministic',
  PRIMARY KEY (chunk_id, symbol_id, role)
) WITHOUT ROWID;`
		if _, err := st.DB().Exec(legacyDDL); err != nil {
			t.Fatalf("seed legacy DDL: %v", err)
		}

		// Inject an orphaned child row with FK enforcement disabled in test setup, then re-enable FKs.
		if _, err := st.DB().Exec(`PRAGMA foreign_keys = OFF`); err != nil {
			t.Fatalf("disable FKs for test seed: %v", err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role) VALUES ('missing:chunk', 'go:app:Fn', 'constrains')`,
		); err != nil {
			t.Fatalf("seed orphan link: %v", err)
		}
		if _, err := st.DB().Exec(`PRAGMA foreign_keys = ON`); err != nil {
			t.Fatalf("re-enable FKs after test seed: %v", err)
		}

		err = st.Migrate()
		if err == nil || !strings.Contains(err.Error(), "foreign key violations") {
			t.Fatalf("expected Migrate to fail with foreign key violations, got %v", err)
		}

		// Transaction must have rolled back: SchemaVersion remains 0 and PRAGMA foreign_keys remains 1.
		ver, err := st.SchemaVersion()
		if err != nil {
			t.Fatalf("SchemaVersion after rollback: %v", err)
		}
		if ver != 0 {
			t.Fatalf("SchemaVersion after FK rollback = %d, want 0", ver)
		}
		var fkEnabled int
		if err := st.DB().QueryRow(`PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil {
			t.Fatalf("read PRAGMA foreign_keys: %v", err)
		}
		if fkEnabled != 1 {
			t.Fatalf("PRAGMA foreign_keys = %d, want 1", fkEnabled)
		}
		if exists, err := st.tableExists("ontology_concepts"); err != nil || exists {
			t.Fatalf("expected v3 ontology_concepts not created after v1 FK rollback (exists=%v, err=%v)", exists, err)
		}
	})

	t.Run("detects_fk_violation_when_no_pending_migrations", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fk_violation_noop.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		if err := st.Migrate(); err != nil {
			t.Fatalf("initial Migrate: %v", err)
		}

		if _, err := st.DB().Exec(`PRAGMA foreign_keys = OFF`); err != nil {
			t.Fatalf("disable FKs for test seed: %v", err)
		}
		if _, err := st.DB().Exec(
			`INSERT INTO ontology_terms (term_id, concept_id, value, norm_value) VALUES ('t:orphan', 'c:missing', 'Orphan', 'orphan')`,
		); err != nil {
			t.Fatalf("seed orphan ontology_term: %v", err)
		}
		if _, err := st.DB().Exec(`PRAGMA foreign_keys = ON`); err != nil {
			t.Fatalf("re-enable FKs: %v", err)
		}

		err = st.Migrate()
		if err == nil || !strings.Contains(err.Error(), "foreign key violations") {
			t.Fatalf("expected no-op Migrate to surface FK violation via VerifyForeignKeys, got %v", err)
		}
	})
}
