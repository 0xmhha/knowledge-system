package persist

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// sqliteStore wraps a SQLite database for the CKG graph. It is the concrete
// implementation behind the Store / StoreReader / StoreWriter interfaces
// (see store_interface.go). The struct is unexported because consumers
// should depend on the interfaces — the only way to obtain an instance is
// via Open / OpenReadOnly, both of which return through the interface
// boundary in practice (callers use `:=`).
//
// The receiver methods are split across files by axis:
//   - sqlite.go        (this file) — lifecycle (Open/Close)
//   - sqlite_migrate.go — schema migration + ensure-column helpers
//   - sqlite_writer.go  — Insert*/Delete* + RebuildFTS + writer-side types
//   - sqlite_reader.go  — Get/Query/Find/Neighborhood/Subgraph + HierarchyRow
//   - sqlite_fts.go     — Search/SearchFTS/SearchSubstr + FTS rewriter
//   - sqlite_helpers.go — placeholders/scan*/mapKeys/anys + nodeColumns const
//
// All files are in the same `persist` package so they share the unexported
// sqliteStore receiver.
type sqliteStore struct {
	db    *sql.DB
	stmts stmtCache
}

// stmtCache is a thread-safe pool of prepared *sql.Stmt instances keyed by SQL
// query string. Prepared statements are compiled once per store and closed
// cleanly in sqliteStore.Close().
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

func (c *stmtCache) len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.m)
}

// prepareCached returns a cached prepared statement for query, preparing it
// once on first use. Callers must NOT close the returned *sql.Stmt; it is
// owned by sqliteStore and closed by Close().
func (s *sqliteStore) prepareCached(query string) (*sql.Stmt, error) {
	if st, ok, err := s.stmts.get(query); err != nil {
		return nil, err
	} else if ok {
		return st, nil
	}
	return s.stmts.putOrClose(s.db, query)
}

// Open opens (or creates) a SQLite file at path.
//
// PRAGMAs are passed via DSN so modernc.org/sqlite applies them per-connection.
// This is required because PRAGMA foreign_keys / journal_mode are connection-scoped:
// setting them once via Migrate() would not propagate to other pooled connections,
// leaving FK constraints unenforced and WAL inactive on most queries.
func Open(path string) (*sqliteStore, error) {
	// busy_timeout makes a contended connection wait instead of failing
	// immediately with SQLITE_BUSY (concurrent build writers + readers on WAL).
	// synchronous=NORMAL is the recommended durability level under WAL: safe
	// across app crashes, only a power loss can lose the last commit — an
	// acceptable trade for a rebuildable graph, and a meaningful write speedup.
	//
	// A file: URI keeps the path intact: with a plain "path?query" DSN the
	// driver cuts the path at its first "?".
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite at %s: %w", path, err)
	}
	uri := url.URL{Scheme: "file", Path: abs,
		RawQuery: "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite at %s: %w", path, err)
	}
	return &sqliteStore{db: db}, nil
}

// OpenReadOnly opens a finished graph read-only (used by serve/mcp and the
// cks graph client). The DSN must be a file: URI: the driver passes query
// parameters to SQLite only for URIs, so a plain "path?mode=ro" opened the
// file read-write, accepted writes and created -wal/-shm sidecars beside
// it. immutable=1 keeps readers from creating or locking sidecars; graphs
// are replaced by rename, never rewritten under a reader. FK pragma is
// enforced per-connection; busy_timeout is kept for parity with Open.
func OpenReadOnly(path string) (*sqliteStore, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite ro at %s: %w", path, err)
	}
	uri := url.URL{Scheme: "file", Path: abs,
		RawQuery: "mode=ro&immutable=1&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite ro at %s: %w", path, err)
	}
	return &sqliteStore{db: db}, nil
}

// Close releases cached prepared statements and the underlying database handle.
func (s *sqliteStore) Close() error {
	stmtErr := s.stmts.closeAll()
	dbErr := s.db.Close()
	return errors.Join(stmtErr, dbErr)
}
