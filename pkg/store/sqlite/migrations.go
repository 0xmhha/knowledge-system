package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const createSchemaMigrationsSQL = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  applied_at INTEGER NOT NULL,
  checksum TEXT NOT NULL
);`

type schemaMigration struct {
	version  int
	name     string
	checksum string
	apply    func(tx *sql.Tx) error
}

var vectorChunkV25Columns = []struct {
	name string
	ddl  string
}{
	{"context_prefix", "TEXT NOT NULL DEFAULT ''"},
	{"search_tokens", "TEXT NOT NULL DEFAULT ''"},
	{"source_path", "TEXT NOT NULL DEFAULT ''"},
	{"commit_sha", "TEXT NOT NULL DEFAULT ''"},
	{"pr_number", "INTEGER"},
	{"valid_from", "INTEGER NOT NULL DEFAULT 0"},
	{"valid_until", "INTEGER"},
	{"superseded_by", "TEXT"},
	{"recorded_at", "INTEGER NOT NULL DEFAULT 0"},
	{"author_type", "TEXT NOT NULL DEFAULT 'deterministic'"},
	{"rationale_slot", "TEXT NOT NULL DEFAULT ''"},
	{"linked_code_hash", "TEXT NOT NULL DEFAULT ''"},
	{"drift_status", "TEXT NOT NULL DEFAULT 'fresh'"},
	{"vec_int8", "BLOB"},
	{"vec_scale", "REAL NOT NULL DEFAULT 0.0"},
}

var auditLogV26Columns = []struct {
	name string
	ddl  string
}{
	{"prev_hash", "TEXT NOT NULL DEFAULT ''"},
	{"entry_hash", "TEXT NOT NULL DEFAULT ''"},
	{"payload_sha256", "TEXT NOT NULL DEFAULT ''"},
}

const schemaV3OntologySQL = `
CREATE TABLE IF NOT EXISTS ontology_concepts (
  concept_id   TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  kind         TEXT NOT NULL,
  description  TEXT NOT NULL DEFAULT '',
  parent_id    TEXT NOT NULL DEFAULT '',
  pack_id      TEXT NOT NULL DEFAULT '',
  pack_version TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT 'proposed',
  reviewed_by  TEXT NOT NULL DEFAULT '',
  attrs_json   TEXT NOT NULL DEFAULT '{}',
  created_at   INTEGER NOT NULL DEFAULT 0,
  updated_at   INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ontology_terms (
  term_id    TEXT PRIMARY KEY,
  concept_id TEXT NOT NULL REFERENCES ontology_concepts(concept_id) ON DELETE CASCADE,
  lang       TEXT NOT NULL DEFAULT 'en',
  value      TEXT NOT NULL,
  norm_value TEXT NOT NULL,
  preferred  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_ont_terms_norm ON ontology_terms(norm_value);
CREATE INDEX IF NOT EXISTS idx_ont_terms_concept ON ontology_terms(concept_id);
CREATE TABLE IF NOT EXISTS ontology_requirements (
  requirement_id   TEXT PRIMARY KEY,
  pack_id          TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL,
  statement        TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL DEFAULT 'proposed',
  concept_ids_json TEXT NOT NULL DEFAULT '[]',
  criteria_json    TEXT NOT NULL DEFAULT '[]',
  reviewed_by      TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ontology_evidence_spans (
  evidence_id    TEXT PRIMARY KEY,
  kind           TEXT NOT NULL DEFAULT 'code',
  path           TEXT NOT NULL DEFAULT '',
  start_line     INTEGER NOT NULL DEFAULT 0,
  end_line       INTEGER NOT NULL DEFAULT 0,
  content_sha256 TEXT NOT NULL DEFAULT '',
  symbol_id      TEXT NOT NULL DEFAULT '',
  chunk_id       TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ontology_assertions (
  assertion_id TEXT PRIMARY KEY,
  concept_id   TEXT NOT NULL REFERENCES ontology_concepts(concept_id) ON DELETE CASCADE,
  symbol_id    TEXT NOT NULL DEFAULT '',
  object_id    TEXT NOT NULL DEFAULT '',
  predicate    TEXT NOT NULL,
  confidence   REAL NOT NULL DEFAULT 1.0,
  provenance   TEXT NOT NULL DEFAULT '',
  evidence     TEXT NOT NULL DEFAULT '',
  evidence_id  TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT 'proposed',
  drift_status TEXT NOT NULL DEFAULT 'fresh',
  reviewed_by  TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_ont_assert_symbol ON ontology_assertions(symbol_id);
CREATE INDEX IF NOT EXISTS idx_ont_assert_concept ON ontology_assertions(concept_id);
CREATE INDEX IF NOT EXISTS idx_ont_assert_status ON ontology_assertions(status);`

func schemaMigrations() []schemaMigration {
	return []schemaMigration{
		{
			version:  1,
			name:     "v2_5_baseline",
			checksum: migrationChecksum("v2_5_baseline\n" + schemaV2SQL),
			apply:    applyMigrationV1Baseline,
		},
		{
			version:  2,
			name:     "v2_6_audit_hash_chain_and_quarantine",
			checksum: migrationChecksum("v2_6_audit_hash_chain_and_quarantine|decision_audit_log:prev_hash,entry_hash,payload_sha256|vector_chunks:drift_status"),
			apply:    applyMigrationV2AuditAndQuarantine,
		},
		{
			version:  3,
			name:     "v2_7_ontology_tables",
			checksum: migrationChecksum("v2_7_ontology_tables\n" + schemaV3OntologySQL),
			apply:    applyMigrationV3Ontology,
		},
	}
}

func migrationChecksum(spec string) string {
	sum := sha256.Sum256([]byte(spec))
	return hex.EncodeToString(sum[:])
}

// SchemaVersion returns the highest applied migration version recorded in
// schema_migrations, or 0 if no migrations have been applied yet.
func (s *Store) SchemaVersion() (int, error) {
	exists, err := s.tableExists("schema_migrations")
	if err != nil {
		return 0, fmt.Errorf("check schema_migrations existence: %w", err)
	}
	if !exists {
		return 0, nil
	}
	var version int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, fmt.Errorf("query schema_migrations version: %w", err)
	}
	return version, nil
}

// VerifyForeignKeys runs SQLite's PRAGMA foreign_key_check and returns an error
// if any foreign key constraint violation exists in the database.
func (s *Store) VerifyForeignKeys() error {
	rows, err := s.db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanForeignKeyCheck(rows)
}

func verifyForeignKeysTx(tx *sql.Tx) error {
	rows, err := tx.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanForeignKeyCheck(rows)
}

func scanForeignKeyCheck(rows *sql.Rows) error {
	var violations []string
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("scan foreign_key_check: %w", err)
		}
		rowDesc := "NULL"
		if rowid.Valid {
			rowDesc = fmt.Sprintf("%d", rowid.Int64)
		}
		violations = append(violations, fmt.Sprintf("%s(rowid=%s)->%s[fkid=%d]", table, rowDesc, parent, fkid))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate foreign_key_check: %w", err)
	}
	if len(violations) > 0 {
		return fmt.Errorf("sqlite foreign key violations (%d): %s", len(violations), strings.Join(violations, "; "))
	}
	return nil
}

func (s *Store) migrateWithHook(beforeCommit func(version int) error) error {
	applied, err := s.loadAppliedMigrations()
	if err != nil {
		return err
	}

	migs := schemaMigrations()
	pending := false
	for _, m := range migs {
		if !applied[m.version] {
			pending = true
			break
		}
	}
	if !pending {
		return s.VerifyForeignKeys()
	}

	for _, m := range migs {
		if applied[m.version] {
			continue
		}
		if err := s.runSingleMigration(m, beforeCommit); err != nil {
			return err
		}
		applied[m.version] = true
	}
	return s.VerifyForeignKeys()
}

func (s *Store) loadAppliedMigrations() (map[int]bool, error) {
	applied := make(map[int]bool)
	exists, err := s.tableExists("schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("check schema_migrations existence: %w", err)
	}
	if !exists {
		return applied, nil
	}

	rows, err := s.db.Query(`SELECT version FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan applied migration version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate applied migrations: %w", err)
	}
	return applied, nil
}

func (s *Store) runSingleMigration(m schemaMigration, beforeCommit func(version int) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration v%d (%s): %w", m.version, m.name, err)
	}
	defer func() { _ = tx.Rollback() }()

	// Defer FK enforcement within this transaction so table-rebuild migrations
	// can recreate parent tables atomically before verifyForeignKeysTx and Commit.
	if _, err := tx.Exec(`PRAGMA defer_foreign_keys = ON`); err != nil {
		return fmt.Errorf("defer foreign_keys in v%d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.Exec(createSchemaMigrationsSQL); err != nil {
		return fmt.Errorf("ensure schema_migrations in v%d (%s): %w", m.version, m.name, err)
	}
	if err := m.apply(tx); err != nil {
		return fmt.Errorf("apply migration v%d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.Exec(
		`INSERT INTO schema_migrations (version, name, applied_at, checksum) VALUES (?, ?, ?, ?)`,
		m.version, m.name, time.Now().UTC().Unix(), m.checksum,
	); err != nil {
		return fmt.Errorf("record migration v%d (%s): %w", m.version, m.name, err)
	}
	if beforeCommit != nil {
		if err := beforeCommit(m.version); err != nil {
			return fmt.Errorf("migration v%d (%s) aborted before commit: %w", m.version, m.name, err)
		}
	}
	if err := verifyForeignKeysTx(tx); err != nil {
		return fmt.Errorf("verify foreign keys in v%d (%s): %w", m.version, m.name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration v%d (%s): %w", m.version, m.name, err)
	}
	return nil
}

func applyMigrationV1Baseline(tx *sql.Tx) error {
	vcExisted, err := tableExistsTx(tx, "vector_chunks")
	if err != nil {
		return fmt.Errorf("check vector_chunks existence: %w", err)
	}
	if vcExisted {
		if err := ensureColumnsTx(tx, "vector_chunks", vectorChunkV25Columns); err != nil {
			return err
		}
		if err := upgradeVectorCheckConstraintsTx(tx); err != nil {
			return err
		}
	}

	ftsExisted, err := tableExistsTx(tx, "vector_chunks_fts")
	if err != nil {
		return fmt.Errorf("check vector_chunks_fts existence: %w", err)
	}

	if _, err := tx.Exec(schemaV2SQL); err != nil {
		return fmt.Errorf("apply schema v2: %w", err)
	}

	if !ftsExisted {
		if _, err := tx.Exec(`INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens)
			SELECT chunk_id, source_kind, title, context_prefix, search_tokens
			FROM vector_chunks
			WHERE chunk_id NOT IN (SELECT chunk_id FROM vector_chunks_fts)`); err != nil {
			return fmt.Errorf("backfill vector_chunks_fts: %w", err)
		}
	}
	return nil
}

func applyMigrationV2AuditAndQuarantine(tx *sql.Tx) error {
	auditExists, err := tableExistsTx(tx, "decision_audit_log")
	if err != nil {
		return fmt.Errorf("check decision_audit_log existence: %w", err)
	}
	if auditExists {
		if err := ensureColumnsTx(tx, "decision_audit_log", auditLogV26Columns); err != nil {
			return err
		}
	}
	return upgradeVectorCheckConstraintsTx(tx)
}

func applyMigrationV3Ontology(tx *sql.Tx) error {
	if _, err := tx.Exec(schemaV3OntologySQL); err != nil {
		return fmt.Errorf("apply ontology tables v3: %w", err)
	}
	return nil
}

func tableExistsTx(tx *sql.Tx, name string) (bool, error) {
	var found string
	err := tx.QueryRow(`SELECT name FROM sqlite_master WHERE type IN ('table', 'view') AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found != "", nil
}

func tableSQLTx(tx *sql.Tx, name string) (string, bool, error) {
	var ddl sql.NullString
	err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return ddl.String, true, nil
}

func ensureColumnsTx(tx *sql.Tx, table string, cols []struct {
	name string
	ddl  string
}) error {
	rows, err := tx.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table_info(%s): %w", table, err)
		}
		existing[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate table_info(%s): %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close table_info(%s): %w", table, err)
	}

	for _, col := range cols {
		if _, ok := existing[col.name]; ok {
			continue
		}
		stmt := fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, col.name, col.ddl)
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("alter %s add column %s: %w", table, col.name, err)
		}
	}
	return nil
}

func upgradeVectorCheckConstraintsTx(tx *sql.Tx) error {
	vcSQL, vcOK, err := tableSQLTx(tx, "vector_chunks")
	if err != nil {
		return fmt.Errorf("read vector_chunks DDL: %w", err)
	}
	cslSQL, cslOK, err := tableSQLTx(tx, "chunk_symbol_links")
	if err != nil {
		return fmt.Errorf("read chunk_symbol_links DDL: %w", err)
	}

	needVC := vcOK && (!strings.Contains(vcSQL, "'incident'") ||
		!strings.Contains(vcSQL, "'orphaned_drift'") ||
		!strings.Contains(vcSQL, "'quarantined_untrusted'"))
	needCSL := cslOK && !strings.Contains(cslSQL, "'fixes_regression'")
	if !needVC && !needCSL {
		return nil
	}

	if needVC && cslOK {
		stmts := []string{
			`CREATE TABLE _mig_csl_backup (
				chunk_id   TEXT NOT NULL,
				symbol_id  TEXT NOT NULL,
				role       TEXT NOT NULL,
				weight     REAL NOT NULL,
				provenance TEXT NOT NULL
			)`,
			`INSERT INTO _mig_csl_backup (chunk_id, symbol_id, role, weight, provenance)
				SELECT chunk_id, symbol_id, role, weight, provenance FROM chunk_symbol_links`,
			`DROP TABLE chunk_symbol_links`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("snapshot chunk_symbol_links before vector_chunks rebuild: %w", err)
			}
		}
	}

	if needVC {
		const vcCols = `chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32,
			context_prefix, search_tokens, source_path, commit_sha, pr_number, valid_from, valid_until, superseded_by,
			recorded_at, author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale`
		stmts := []string{
			`CREATE TABLE vector_chunks_migrated_new (
				chunk_id         TEXT PRIMARY KEY,
				source_kind      TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy', 'incident', 'decision')),
				language         TEXT NOT NULL DEFAULT '',
				title            TEXT NOT NULL DEFAULT '',
				body_text        TEXT NOT NULL,
				verified         INTEGER NOT NULL DEFAULT 0,
				created_at       INTEGER NOT NULL DEFAULT 0,
				embed_model      TEXT NOT NULL,
				dims             INTEGER NOT NULL,
				vec_f32          BLOB NOT NULL,
				context_prefix   TEXT NOT NULL DEFAULT '',
				search_tokens    TEXT NOT NULL DEFAULT '',
				source_path      TEXT NOT NULL DEFAULT '',
				commit_sha       TEXT NOT NULL DEFAULT '',
				pr_number        INTEGER,
				valid_from       INTEGER NOT NULL DEFAULT 0,
				valid_until      INTEGER,
				superseded_by    TEXT,
				recorded_at      INTEGER NOT NULL DEFAULT 0,
				author_type      TEXT NOT NULL DEFAULT 'deterministic',
				rationale_slot   TEXT NOT NULL DEFAULT '',
				linked_code_hash TEXT NOT NULL DEFAULT '',
				drift_status     TEXT NOT NULL DEFAULT 'fresh' CHECK (drift_status IN ('fresh', 'suspect_drift', 'orphaned_drift', 'superseded', 'quarantined_untrusted')),
				vec_int8         BLOB,
				vec_scale        REAL NOT NULL DEFAULT 0.0
			) WITHOUT ROWID`,
			`INSERT INTO vector_chunks_migrated_new (` + vcCols + `) SELECT ` + vcCols + ` FROM vector_chunks`,
			`DROP TABLE vector_chunks`,
			`ALTER TABLE vector_chunks_migrated_new RENAME TO vector_chunks`,
			`CREATE INDEX IF NOT EXISTS idx_vc_active_kind ON vector_chunks(source_kind, valid_until, superseded_by, valid_from)`,
			`CREATE INDEX IF NOT EXISTS idx_vc_path_commit ON vector_chunks(source_path, commit_sha)`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("upgrade vector_chunks check constraint: %w", err)
			}
		}
	}

	if needVC && cslOK {
		recreateDDL := cslSQL
		if needCSL {
			recreateDDL = `CREATE TABLE chunk_symbol_links (
				chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
				symbol_id  TEXT NOT NULL,
				role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests', 'fixes_regression', 'supersedes', 'warns_against')),
				weight     REAL NOT NULL DEFAULT 1.0,
				provenance TEXT NOT NULL DEFAULT 'deterministic',
				PRIMARY KEY (chunk_id, symbol_id, role)
			) WITHOUT ROWID`
		}
		stmts := []string{
			recreateDDL,
			`INSERT INTO chunk_symbol_links (chunk_id, symbol_id, role, weight, provenance)
				SELECT chunk_id, symbol_id, role, weight, provenance FROM _mig_csl_backup`,
			`DROP TABLE _mig_csl_backup`,
			`CREATE INDEX IF NOT EXISTS idx_csl_symbol_role ON chunk_symbol_links(symbol_id, role, weight DESC, chunk_id)`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("restore chunk_symbol_links after vector_chunks rebuild: %w", err)
			}
		}
	} else if needCSL {
		stmts := []string{
			`CREATE TABLE chunk_symbol_links_migrated_new (
				chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
				symbol_id  TEXT NOT NULL,
				role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests', 'fixes_regression', 'supersedes', 'warns_against')),
				weight     REAL NOT NULL DEFAULT 1.0,
				provenance TEXT NOT NULL DEFAULT 'deterministic',
				PRIMARY KEY (chunk_id, symbol_id, role)
			) WITHOUT ROWID`,
			`INSERT INTO chunk_symbol_links_migrated_new (chunk_id, symbol_id, role, weight, provenance)
				SELECT chunk_id, symbol_id, role, weight, provenance FROM chunk_symbol_links`,
			`DROP TABLE chunk_symbol_links`,
			`ALTER TABLE chunk_symbol_links_migrated_new RENAME TO chunk_symbol_links`,
			`CREATE INDEX IF NOT EXISTS idx_csl_symbol_role ON chunk_symbol_links(symbol_id, role, weight DESC, chunk_id)`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("upgrade chunk_symbol_links check constraint: %w", err)
			}
		}
	}

	return nil
}
