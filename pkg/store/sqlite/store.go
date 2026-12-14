// Package sqlite implements the pure-Go normalized SQLite v2.0 hybrid graph,
// vector, history, governance, and safety storage engine.
package sqlite

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite/internal/decisionlog"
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

	// Ledger supplies the spi.GovernanceStore methods (pending decisions and
	// the hash-chained audit log) over the same database handle.
	*decisionlog.Ledger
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

type openMode int

const (
	openReadWrite openMode = iota
	openReadOnly
	openImmutableReadOnly
)

// Open opens or creates a SQLite v2.0 database at path with WAL, foreign keys,
// 256MB mmap, 64MB page cache, in-memory temp store, and 5s busy timeout.
func Open(path string) (*Store, error) {
	return openWithMode(path, openReadWrite, "sqlite v2")
}

// OpenReadOnly opens an existing SQLite v2.0 database in concurrent-safe
// read-only mode (mode=ro&_pragma=query_only(1), without immutable=1). Safe for
// long-lived servers (cks mcp, cks.Open(ReadOnly: true)) while concurrent
// writers update the database.
func OpenReadOnly(path string) (*Store, error) {
	return openWithMode(path, openReadOnly, "sqlite v2 ro")
}

// OpenImmutableReadOnly opens an existing SQLite v2.0 database using
// mode=ro&immutable=1 when no non-empty -wal sidecar is present (preventing
// -wal/-shm creation on checkpointed snapshots), falling back to mode=ro when a
// non-empty -wal exists.
//
// ONLY for short-lived, sidecar-free CLI/bridge probes (e.g. `cks ext bridge`
// read-only mode, `cks ontology list/resolve`). Never use in long-lived servers
// or alongside concurrent writers because immutable=1 disables change detection.
func OpenImmutableReadOnly(path string) (*Store, error) {
	return openWithMode(path, openImmutableReadOnly, "sqlite v2 ro-immutable")
}

func openWithMode(path string, mode openMode, label string) (*Store, error) {
	if mode == openReadWrite {
		if err := ensurePrivateDBFile(path); err != nil {
			return nil, fmt.Errorf("open %s at %s: %w", label, path, err)
		}
	}
	dsn, err := buildDSN(path, mode)
	if err != nil {
		return nil, fmt.Errorf("open %s at %s: %w", label, path, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s at %s: %w", label, path, err)
	}
	if mode == openReadWrite {
		// SQLite allows one writer at a time; bounding open connections on writable
		// stores eliminates intra-process SQLITE_BUSY contention under -race while
		// preserving WAL concurrent readers via OpenReadOnly.
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping %s at %s: %w", label, path, err)
	}
	if mode == openReadWrite && !isMemorySQLitePath(path) {
		if abs, absErr := filepath.Abs(path); absErr == nil {
			tightenDBFilePerms(abs)
		}
	}
	return &Store{db: db, Ledger: decisionlog.New(db, upsertPromotedChunkTx)}, nil
}

func isMemorySQLitePath(path string) bool {
	trimmed := strings.TrimSpace(path)
	return trimmed == "" || trimmed == ":memory:" || strings.HasPrefix(trimmed, "file::memory:")
}

func ensurePrivateDBFile(path string) error {
	if isMemorySQLitePath(path) {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	closeErr := f.Close()
	tightenDBFilePerms(abs)
	return closeErr
}

func tightenDBFilePerms(abs string) {
	for _, p := range []string{abs, abs + "-wal", abs + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
}

func buildDSN(path string, mode openMode) (string, error) {
	const (
		rwPragmas          = "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)"
		roPragmas          = "mode=ro&_pragma=query_only(1)&_pragma=foreign_keys(1)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)"
		roPragmasImmutable = "mode=ro&immutable=1&_pragma=query_only(1)&_pragma=foreign_keys(1)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)"
	)

	rawQuery := rwPragmas
	switch mode {
	case openReadOnly:
		rawQuery = roPragmas
	case openImmutableReadOnly:
		rawQuery = roPragmasImmutable
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == ":memory:" {
		return ":memory:?" + rawQuery, nil
	}
	if strings.HasPrefix(trimmed, "file::memory:") {
		if strings.Contains(trimmed, "?") {
			return trimmed + "&" + rawQuery, nil
		}
		return trimmed + "?" + rawQuery, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if mode == openImmutableReadOnly {
		if info, statErr := os.Stat(abs + "-wal"); statErr == nil && info.Size() > 0 {
			rawQuery = roPragmas
		}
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

// Migrate applies all versioned schema migrations atomically and idempotently,
// upgrading existing v2.0/v2.5 graph_v2.db files with bi-temporal
// vector_chunks columns, vector_chunks_fts, quarantine constraints, governance
// tables, and hash-chained audit columns without losing data.
func (s *Store) Migrate() error {
	return s.migrateWithHook(nil)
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
