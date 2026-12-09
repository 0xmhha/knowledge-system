// Package sqlite implements the normalized SQLite v2.0 hybrid graph,
// vector, history, and safety storage engine for CKS v2.
package sqlite

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	_ "modernc.org/sqlite"
)

//go:embed schema_v2.sql
var schemaV2SQL string

// ErrViewGenNotFound is returned when PublishViewGen or GetViewGen targets a
// non-existent view_gen.
var ErrViewGenNotFound = errors.New("sqlite: view_generation not found")

// Store wraps a SQLite v2.0 database connection pool and prepared statement cache.
type Store struct {
	db        *sql.DB
	stmts     stmtCache
	closeOnce sync.Once
	closeErr  error
}

type stmtCache struct {
	mu     sync.RWMutex
	m      map[string]*sql.Stmt
	closed bool
}

func (c *stmtCache) get(query string) (*sql.Stmt, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, false, sql.ErrConnDone
	}
	st, ok := c.m[query]
	return st, ok, nil
}

func (c *stmtCache) putOrClose(db *sql.DB, query string) (*sql.Stmt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, sql.ErrConnDone
	}
	if st, ok := c.m[query]; ok {
		return st, nil
	}
	st, err := db.Prepare(query)
	if err != nil {
		return nil, err
	}
	if c.m == nil {
		c.m = make(map[string]*sql.Stmt)
	}
	c.m[query] = st
	return st, nil
}

func (c *stmtCache) closeAll() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	stmts := c.m
	c.m = nil
	c.mu.Unlock()

	var errs []error
	for _, st := range stmts {
		if err := st.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Store) prepareCached(query string) (*sql.Stmt, error) {
	if st, ok, err := s.stmts.get(query); err != nil {
		return nil, err
	} else if ok {
		return st, nil
	}
	return s.stmts.putOrClose(s.db, query)
}

// Open opens or creates a SQLite v2.0 database at path with WAL, foreign keys,
// 256MB mmap, 64MB page cache, in-memory temp store, and 5s busy timeout.
func Open(path string) (*Store, error) {
	dsn, err := buildDSN(path, false)
	if err != nil {
		return nil, fmt.Errorf("open sqlite v2 at %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite v2 at %s: %w", path, err)
	}
	// SQLite allows one writer at a time; bounding open connections on writable
	// stores eliminates intra-process SQLITE_BUSY contention under -race while
	// preserving WAL concurrent readers via OpenReadOnly.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite v2 at %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// OpenReadOnly opens an existing SQLite v2.0 database in immutable read-only
// mode with foreign keys, 256MB mmap, and 64MB page cache.
func OpenReadOnly(path string) (*Store, error) {
	dsn, err := buildDSN(path, true)
	if err != nil {
		return nil, fmt.Errorf("open sqlite v2 ro at %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite v2 ro at %s: %w", path, err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite v2 ro at %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func buildDSN(path string, readOnly bool) (string, error) {
	const rwPragmas = "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)"
	const roPragmas = "mode=ro&immutable=1&_pragma=foreign_keys(1)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)"

	rawQuery := rwPragmas
	if readOnly {
		rawQuery = roPragmas
	}
	if path == ":memory:" {
		return ":memory:?" + rawQuery, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	uri := url.URL{
		Scheme:   "file",
		Path:     abs,
		RawQuery: rawQuery,
	}
	return uri.String(), nil
}

// Close releases cached prepared statements and closes the database handle.
// Safe to call multiple times.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		stmtErr := s.stmts.closeAll()
		dbErr := s.db.Close()
		s.closeErr = errors.Join(stmtErr, dbErr)
	})
	return s.closeErr
}

// DB exposes the underlying *sql.DB for diagnostics (e.g. EXPLAIN QUERY PLAN).
func (s *Store) DB() *sql.DB {
	return s.db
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

// Migrate applies the full SQLite v2.0/v2.5 DDL idempotently, upgrading
// existing v2.0 graph_v2.db files with bi-temporal vector_chunks columns,
// vector_chunks_fts, and governance tables without losing data.
func (s *Store) Migrate() error {
	vcExisted, err := s.tableExists("vector_chunks")
	if err != nil {
		return fmt.Errorf("check vector_chunks existence: %w", err)
	}
	if vcExisted {
		if err := s.ensureVectorChunksV25Columns(); err != nil {
			return err
		}
		if err := s.upgradeVectorCheckConstraints(); err != nil {
			return err
		}
	}

	ftsExisted, err := s.tableExists("vector_chunks_fts")
	if err != nil {
		return fmt.Errorf("check vector_chunks_fts existence: %w", err)
	}

	if _, err := s.db.Exec(schemaV2SQL); err != nil {
		return fmt.Errorf("apply schema v2: %w", err)
	}

	if !ftsExisted {
		if _, err := s.db.Exec(`INSERT INTO vector_chunks_fts (chunk_id, source_kind, title, context_prefix, search_tokens)
			SELECT chunk_id, source_kind, title, context_prefix, search_tokens
			FROM vector_chunks
			WHERE chunk_id NOT IN (SELECT chunk_id FROM vector_chunks_fts)`); err != nil {
			return fmt.Errorf("backfill vector_chunks_fts: %w", err)
		}
	}
	return nil
}

func (s *Store) tableExists(name string) (bool, error) {
	var found string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type IN ('table', 'view') AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found != "", nil
}

func (s *Store) tableSQL(name string) (string, bool, error) {
	var ddl sql.NullString
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return ddl.String, true, nil
}

func (s *Store) ensureVectorChunksV25Columns() error {
	rows, err := s.db.Query(`PRAGMA table_info(vector_chunks)`)
	if err != nil {
		return fmt.Errorf("pragma table_info(vector_chunks): %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table_info(vector_chunks): %w", err)
		}
		existing[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate table_info(vector_chunks): %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close table_info(vector_chunks): %w", err)
	}

	for _, col := range vectorChunkV25Columns {
		if _, ok := existing[col.name]; ok {
			continue
		}
		stmt := fmt.Sprintf(`ALTER TABLE vector_chunks ADD COLUMN %s %s`, col.name, col.ddl)
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("alter vector_chunks add column %s: %w", col.name, err)
		}
	}
	return nil
}

func (s *Store) upgradeVectorCheckConstraints() error {
	vcSQL, vcOK, err := s.tableSQL("vector_chunks")
	if err != nil {
		return fmt.Errorf("read vector_chunks DDL: %w", err)
	}
	cslSQL, cslOK, err := s.tableSQL("chunk_symbol_links")
	if err != nil {
		return fmt.Errorf("read chunk_symbol_links DDL: %w", err)
	}

	needVC := vcOK && !strings.Contains(vcSQL, "'incident'")
	needCSL := cslOK && !strings.Contains(cslSQL, "'fixes_regression'")
	if !needVC && !needCSL {
		return nil
	}

	// Disable foreign_keys outside the transaction so dropping/recreating
	// vector_chunks does not trigger ON DELETE CASCADE on chunk_symbol_links.
	if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign_keys for schema upgrade: %w", err)
	}
	defer func() {
		_, _ = s.db.Exec(`PRAGMA foreign_keys = ON`)
	}()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin check constraint upgrade: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if needVC {
		const vcCols = `chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32,
			context_prefix, search_tokens, source_path, commit_sha, pr_number, valid_from, valid_until, superseded_by,
			recorded_at, author_type, rationale_slot, linked_code_hash, drift_status, vec_int8, vec_scale`
		stmts := []string{
			`CREATE TABLE vector_chunks_v25_new (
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
				drift_status     TEXT NOT NULL DEFAULT 'fresh',
				vec_int8         BLOB,
				vec_scale        REAL NOT NULL DEFAULT 0.0
			) WITHOUT ROWID`,
			`INSERT INTO vector_chunks_v25_new (` + vcCols + `) SELECT ` + vcCols + ` FROM vector_chunks`,
			`DROP TABLE vector_chunks`,
			`ALTER TABLE vector_chunks_v25_new RENAME TO vector_chunks`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("upgrade vector_chunks check constraint: %w", err)
			}
		}
	}

	if needCSL {
		stmts := []string{
			`CREATE TABLE chunk_symbol_links_v25_new (
				chunk_id   TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
				symbol_id  TEXT NOT NULL,
				role       TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests', 'fixes_regression', 'supersedes', 'warns_against')),
				weight     REAL NOT NULL DEFAULT 1.0,
				provenance TEXT NOT NULL DEFAULT 'deterministic',
				PRIMARY KEY (chunk_id, symbol_id, role)
			) WITHOUT ROWID`,
			`INSERT INTO chunk_symbol_links_v25_new (chunk_id, symbol_id, role, weight, provenance)
				SELECT chunk_id, symbol_id, role, weight, provenance FROM chunk_symbol_links`,
			`DROP TABLE chunk_symbol_links`,
			`ALTER TABLE chunk_symbol_links_v25_new RENAME TO chunk_symbol_links`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("upgrade chunk_symbol_links check constraint: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit check constraint upgrade: %w", err)
	}
	return nil
}

// Vacuum checkpoints the WAL and compacts the SQLite file in place.
func (s *Store) Vacuum() error {
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	return nil
}

func (s *Store) compactWithPageSize(pageSize int) error {
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if _, err := s.db.Exec(`PRAGMA journal_mode = DELETE`); err != nil {
		return fmt.Errorf("set journal_mode delete: %w", err)
	}
	if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA page_size = %d`, pageSize)); err != nil {
		return fmt.Errorf("set page_size %d: %w", pageSize, err)
	}
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	if _, err := s.db.Exec(`PRAGMA journal_mode = WAL`); err != nil {
		return fmt.Errorf("restore journal_mode wal: %w", err)
	}
	return nil
}

// ActiveViewGen returns the currently published ('active') view_gen, or 0 if
// no generation has been published yet.
func (s *Store) ActiveViewGen() (int64, error) {
	st, err := s.prepareCached(`SELECT view_gen FROM view_generations WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1`)
	if err != nil {
		return 0, fmt.Errorf("prepare active view_gen: %w", err)
	}
	var gen int64
	err = st.QueryRow().Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("query active view_gen: %w", err)
	}
	return gen, nil
}

// BeginViewGen creates a new view_generations row in the 'building' state and
// returns its assigned view_gen ID. Pass parentGen <= 0 for a cold build.
func (s *Store) BeginViewGen(parentGen int64, commitSHA string, incremental bool) (int64, error) {
	var parent any
	if parentGen > 0 {
		parent = parentGen
	}
	inc := 0
	if incremental {
		inc = 1
	}
	res, err := s.db.Exec(
		`INSERT INTO view_generations (parent_gen, commit_sha, state, is_incremental, created_at) VALUES (?, ?, 'building', ?, ?)`,
		parent, commitSHA, inc, time.Now().UTC().Unix(),
	)
	if err != nil {
		return 0, fmt.Errorf("begin view_gen: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("last insert id for view_gen: %w", err)
	}
	return id, nil
}

// PublishViewGen atomically retires any previously active generation and marks
// viewGen as 'active'.
func (s *Store) PublishViewGen(viewGen int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("publish view_gen begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRow(`SELECT 1 FROM view_generations WHERE view_gen = ?`, viewGen).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %d", ErrViewGenNotFound, viewGen)
	}
	if err != nil {
		return fmt.Errorf("check view_gen %d: %w", viewGen, err)
	}

	if _, err := tx.Exec(`UPDATE view_generations SET state = 'retired' WHERE state = 'active' AND view_gen <> ?`, viewGen); err != nil {
		return fmt.Errorf("retire previous view_gen: %w", err)
	}
	if _, err := tx.Exec(`UPDATE view_generations SET state = 'active' WHERE view_gen = ?`, viewGen); err != nil {
		return fmt.Errorf("activate view_gen %d: %w", viewGen, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("publish view_gen commit: %w", err)
	}
	return nil
}

// GetViewGen returns metadata for a single view_generation.
func (s *Store) GetViewGen(viewGen int64) (model.ViewGeneration, error) {
	var vg model.ViewGeneration
	var parent sql.NullInt64
	var inc int
	err := s.db.QueryRow(
		`SELECT view_gen, parent_gen, commit_sha, state, is_incremental, created_at FROM view_generations WHERE view_gen = ?`,
		viewGen,
	).Scan(&vg.ViewGen, &parent, &vg.CommitSHA, &vg.State, &inc, &vg.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return vg, fmt.Errorf("%w: %d", ErrViewGenNotFound, viewGen)
	}
	if err != nil {
		return vg, fmt.Errorf("get view_gen %d: %w", viewGen, err)
	}
	if parent.Valid {
		p := parent.Int64
		vg.ParentGen = &p
	}
	vg.IsIncremental = inc != 0
	return vg, nil
}
