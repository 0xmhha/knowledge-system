// Package sqlitevec is the default CKV VectorStore implementation —
// SQLite + the sqlite-vec extension's vec0 virtual table.
//
// Why SQLite? Life-cycle and idiom parity with CKG.
// Why CGO? vec0 ships as a C amalgamation; the cgo binding embeds it so
// there is no separate shared library to install on the user's machine.
package sqlitevec

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	sqlitevec "github.com/asg017/sqlite-vec-go-bindings/cgo"
	_ "github.com/mattn/go-sqlite3" // sqlite3 driver

	"github.com/0xmhha/knowledge-system/internal/vector/policy"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

// SchemaVersion is stamped into the manifest table on first init. Bump
// when the SQL schema changes in a way old binaries cannot read.
const SchemaVersion = "1.0"

// ErrIncompleteIndex means a metadata row cannot be scored because its vector
// is absent. Returning fewer hits as a successful search would hide corruption.
var ErrIncompleteIndex = errors.New("sqlitevec: incomplete index")

// ErrSearchIncomplete is returned by the legacy hit-only API when a bounded
// search cannot prove a complete result. Callers must not present its hits as
// a successful top-K answer.
var ErrSearchIncomplete = errors.New("sqlitevec: search incomplete")

// DefaultMaxExactCandidates bounds the fallback scan after filtered vec0
// search. A caller may lower this limit for a tighter query budget.
const DefaultMaxExactCandidates = 16384

// DefaultMaxSearchK bounds vec0 result allocation. Pipeline callers that
// over-fetch must check their multiplier before invoking Search.
const DefaultMaxSearchK = 16384

type SearchStatus string

const (
	SearchComplete   SearchStatus = "complete"
	SearchIncomplete SearchStatus = "incomplete"
	SearchCancelled  SearchStatus = "cancelled"
)

type SearchOptions struct {
	MaxExactCandidates int // zero uses DefaultMaxExactCandidates
}

// SearchResult distinguishes a complete top-K set from bounded or cancelled
// work. CandidateCount is the SQL prefilter superset, not necessarily the
// number accepted by Filter.Matches. EligibleCount is known after an exact
// scan; nil means it was not exhaustively counted. SearchedCount counts rows
// scored or examined by the selected search path.
type SearchResult struct {
	Hits           []types.Hit
	CandidateCount int
	EligibleCount  *int
	SearchedCount  int
	Status         SearchStatus
	Reason         string
}

// distanceMetricCosine is the vec0 distance metric stamped in the manifest for
// new databases.
const distanceMetricCosine = "cosine"

// exactEmbeddingBatchSize bounds the SQLite IN (...) batch size when fetching
// vectors in searchExact.
const exactEmbeddingBatchSize = 500

// Store implements types.VectorStore over SQLite + vec0.
type Store struct {
	db             *sql.DB
	dim            int
	metricMu       sync.Mutex
	distanceMetric string
	metricLoaded   bool
}

var registerOnce = func() {
	// sqlite-vec is registered globally for every future sqlite3 conn
	// in this process. Idempotent under repeated calls.
	sqlitevec.Auto()
}

func init() {
	registerOnce()
}

// Open opens (or creates) the DB at path. dim must match the stored
// dimension if the DB already has data. Pass dim from the Embedder's
// Dimension() — that gives us a single source of truth for what the
// embeddings look like.
//
// After schema init, pending migrations from the embedded migrations FS
// are applied automatically. Set CKV_DISABLE_AUTO_MIGRATE=1 to refuse
// rather than apply (Open then returns ErrMigrationRequired so callers
// can surface the recommended `ckv migrate` hint).
func Open(path string, dim int) (*Store, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("sqlitevec: invalid dim %d", dim)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: abs}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// vec0 + foreign key + WAL improves read concurrency vs the indexer
	// writing in the background. NORMAL synchronous is the WAL-friendly
	// default; FULL would force fsync on every commit.
	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %q: %w", pragma, err)
		}
	}

	s := &Store{db: db, dim: dim}
	if err := s.initSchema(dim); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.runPendingMigrations(path); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// runPendingMigrations applies migrations recorded in the embedded
// migrations FS that have not yet been recorded in schema_migrations.
// In auto mode (default) backups are taken and migrations applied. In
// manual mode (CKV_DISABLE_AUTO_MIGRATE=1) any pending migration causes
// Open to return ErrMigrationRequired so callers can ask the user to
// run `ckv migrate`.
func (s *Store) runPendingMigrations(dbPath string) error {
	autoOff := os.Getenv("CKV_DISABLE_AUTO_MIGRATE") == "1"
	runner := NewMigrationRunner(s.db, dbPath, WithBackup(!autoOff))
	if autoOff {
		status, err := runner.Status(context.Background())
		if err != nil {
			return err
		}
		if len(status.Pending) > 0 {
			return ErrMigrationRequired
		}
		return nil
	}
	return runner.Apply(context.Background())
}

// initSchema creates tables and the vec0 virtual table on first run.
// If the DB already exists, validates the on-disk dim against the
// caller's request — a mismatch means the user changed embedding
// models and must rebuild from scratch.
func (s *Store) initSchema(dim int) error {
	// manifest holds embedding_dim and other identity keys mirrored
	// from manifest.json. JSON file is authoritative for inspection;
	// the table is the authoritative gate inside DB-level transactions.
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS manifest (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create manifest: %w", err)
	}

	// Already-built DB: validate dim before touching vec0.
	storedDim, err := s.getStoredDim()
	if err != nil {
		return err
	}
	if storedDim != 0 && storedDim != dim {
		return fmt.Errorf("sqlitevec: embedding dim mismatch: db=%d, caller=%d (rebuild required)", storedDim, dim)
	}
	storedMetric, err := s.getStoredDistanceMetric()
	if err != nil {
		return err
	}

	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS chunks (
		id              TEXT PRIMARY KEY,
		file            TEXT NOT NULL,
		start_line      INTEGER NOT NULL,
		end_line        INTEGER NOT NULL,
		language        TEXT NOT NULL,
		is_test         INTEGER NOT NULL DEFAULT 0,
		symbol_name     TEXT,
		symbol_kind     TEXT,
		chunk_kind      TEXT NOT NULL,
		commit_hash     TEXT NOT NULL,
		content_sha256  TEXT NOT NULL,
		canonical_id    TEXT,
		parent_id       TEXT NOT NULL DEFAULT '',
		parent_start_line INTEGER NOT NULL DEFAULT 0,
		parent_end_line INTEGER NOT NULL DEFAULT 0,
		part_ordinal    INTEGER NOT NULL DEFAULT 0,
		heading_path    TEXT NOT NULL DEFAULT '',
		text            TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create chunks: %w", err)
	}

	// Migration: older indexes may lack the is_test column. SQLite
	// doesn't support ADD COLUMN IF NOT EXISTS, so we probe and ALTER
	// only on miss. Failure to migrate is fatal — silently running
	// without is_test would return wrong is_test=false for every chunk.
	if err := s.ensureColumn("chunks", "is_test", `ALTER TABLE chunks ADD COLUMN is_test INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("migrate chunks.is_test: %w", err)
	}
	if err := s.ensureColumn("chunks", "recent_prs", `ALTER TABLE chunks ADD COLUMN recent_prs TEXT DEFAULT ''`); err != nil {
		return fmt.Errorf("migrate chunks.recent_prs: %w", err)
	}
	// canonical_id (ADR-0001): copied from the aligned ckg node so cks can
	// FindByCanonicalID against ckg. Additive — pre-existing indexes get it
	// empty via ALTER and re-populate on the next --ckg-aligned build.
	if err := s.ensureColumn("chunks", "canonical_id", `ALTER TABLE chunks ADD COLUMN canonical_id TEXT DEFAULT ''`); err != nil {
		return fmt.Errorf("migrate chunks.canonical_id: %w", err)
	}
	for _, col := range []struct{ name, ddl string }{
		{"parent_id", `ALTER TABLE chunks ADD COLUMN parent_id TEXT NOT NULL DEFAULT ''`},
		{"parent_start_line", `ALTER TABLE chunks ADD COLUMN parent_start_line INTEGER NOT NULL DEFAULT 0`},
		{"parent_end_line", `ALTER TABLE chunks ADD COLUMN parent_end_line INTEGER NOT NULL DEFAULT 0`},
		{"part_ordinal", `ALTER TABLE chunks ADD COLUMN part_ordinal INTEGER NOT NULL DEFAULT 0`},
		{"heading_path", `ALTER TABLE chunks ADD COLUMN heading_path TEXT NOT NULL DEFAULT ''`},
	} {
		if err := s.ensureColumn("chunks", col.name, col.ddl); err != nil {
			return fmt.Errorf("migrate chunks.%s: %w", col.name, err)
		}
	}

	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS idx_chunks_file         ON chunks(file)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_lang         ON chunks(language)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_symbol       ON chunks(symbol_name)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_is_test      ON chunks(is_test)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_kind         ON chunks(chunk_kind)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_symbol_kind  ON chunks(symbol_kind)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_canonical_id ON chunks(canonical_id)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_commit_hash  ON chunks(commit_hash)`,
	} {
		if _, err := s.db.Exec(idx); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	// vec0 requires the dimension baked into DDL. We interpolate it
	// directly (it's our own int, not user input) — using ? would be
	// rejected by the virtual table parser.
	createVec := fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS chunk_vec USING vec0(
		chunk_id TEXT PRIMARY KEY,
		embedding FLOAT[%d] distance_metric=cosine
	)`, dim)
	if _, err := s.db.Exec(createVec); err != nil {
		return fmt.Errorf("create chunk_vec: %w", err)
	}

	// Stamp dim + schema version + distance metric on first init.
	if storedDim == 0 {
		if err := s.setManifestKVs(context.Background(), map[string]string{
			"schema_version":  SchemaVersion,
			"embedding_dim":   fmt.Sprintf("%d", dim),
			"distance_metric": distanceMetricCosine,
		}); err != nil {
			return err
		}
		storedMetric = distanceMetricCosine
	}
	s.metricMu.Lock()
	s.distanceMetric = storedMetric
	s.metricLoaded = true
	s.metricMu.Unlock()
	return nil
}

// ensureColumn runs alterDDL only if the column is missing. Idempotent:
// safe to call on every Open() so older databases get migrated in
// place without a separate "ckv migrate" step.
func (s *Store) ensureColumn(table, column, alterDDL string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan table_info: %w", err)
		}
		if name == column {
			return nil // column already present
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read table_info(%s): %w", table, err)
	}
	if _, err := s.db.Exec(alterDDL); err != nil {
		return fmt.Errorf("alter %s: %w", table, err)
	}
	return nil
}

func (s *Store) getStoredDim() (int, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM manifest WHERE key = 'embedding_dim'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read embedding_dim: %w", err)
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return 0, fmt.Errorf("parse embedding_dim %q: %w", v, err)
	}
	return n, nil
}

func (s *Store) getStoredDistanceMetric() (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM manifest WHERE key = 'distance_metric'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read distance_metric: %w", err)
	}
	return strings.TrimSpace(v), nil
}

func (s *Store) isCosine() bool {
	s.metricMu.Lock()
	defer s.metricMu.Unlock()
	if !s.metricLoaded && s.db != nil {
		if metric, err := s.getStoredDistanceMetric(); err == nil {
			s.distanceMetric = metric
		}
		s.metricLoaded = true
	}
	return s.distanceMetric == distanceMetricCosine
}

// setManifestKVs upserts the given key/value pairs in a single transaction, so
// a crash mid-write never leaves the in-DB manifest half-updated (some keys
// advanced, others stale). All-or-nothing (reindex-migration-design §4.4).
func (s *Store) setManifestKVs(ctx context.Context, kv map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO manifest (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for k, v := range kv {
		if _, err := stmt.ExecContext(ctx, k, v); err != nil {
			return fmt.Errorf("write manifest[%s]: %w", k, err)
		}
	}
	return tx.Commit()
}

// SetManifest persists arbitrary identity keys (embedding_model, etc) in one
// transaction. Called by the indexer after a successful build so the DB carries
// its own copy of the manifest in addition to the JSON sidecar.
func (s *Store) SetManifest(ctx context.Context, kv map[string]string) error {
	return s.setManifestKVs(ctx, kv)
}

// Upsert inserts or replaces chunks + their embeddings. Vectors and
// chunks are paired positionally; len mismatch is a programmer error.
func (s *Store) Upsert(ctx context.Context, chunks []types.Chunk, embeddings [][]float32) error {
	if len(chunks) != len(embeddings) {
		return fmt.Errorf("sqlitevec: chunks(%d) and embeddings(%d) length mismatch", len(chunks), len(embeddings))
	}
	if len(chunks) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	insChunk, err := tx.PrepareContext(ctx, `INSERT INTO chunks (
		id, file, start_line, end_line, language, is_test,
		symbol_name, symbol_kind, chunk_kind,
		commit_hash, content_sha256, canonical_id, recent_prs,
		category, guidance, invariants, convention_stats, text,
		flow_meta, enforced_at, provenance,
		parent_id, parent_start_line, parent_end_line, part_ordinal, heading_path
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		file = excluded.file,
		start_line = excluded.start_line,
		end_line = excluded.end_line,
		language = excluded.language,
		is_test = excluded.is_test,
		symbol_name = excluded.symbol_name,
		symbol_kind = excluded.symbol_kind,
		chunk_kind = excluded.chunk_kind,
		commit_hash = excluded.commit_hash,
		content_sha256 = excluded.content_sha256,
		canonical_id = excluded.canonical_id,
		recent_prs = excluded.recent_prs,
		category = excluded.category,
		guidance = excluded.guidance,
		invariants = excluded.invariants,
		convention_stats = excluded.convention_stats,
		text = excluded.text,
		flow_meta = excluded.flow_meta,
		enforced_at = excluded.enforced_at,
		provenance = excluded.provenance,
		parent_id = excluded.parent_id,
		parent_start_line = excluded.parent_start_line,
		parent_end_line = excluded.parent_end_line,
		part_ordinal = excluded.part_ordinal,
		heading_path = excluded.heading_path`)
	if err != nil {
		return fmt.Errorf("prepare chunk insert: %w", err)
	}
	defer func() { _ = insChunk.Close() }()

	// vec0 does not support ON CONFLICT, so we DELETE+INSERT per chunk.
	delVec, err := tx.PrepareContext(ctx, `DELETE FROM chunk_vec WHERE chunk_id = ?`)
	if err != nil {
		return fmt.Errorf("prepare vec delete: %w", err)
	}
	defer func() { _ = delVec.Close() }()
	insVec, err := tx.PrepareContext(ctx, `INSERT INTO chunk_vec (chunk_id, embedding) VALUES (?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare vec insert: %w", err)
	}
	defer func() { _ = insVec.Close() }()

	for i, c := range chunks {
		if got := len(embeddings[i]); got != s.dim {
			return fmt.Errorf("sqlitevec: chunk %s embedding dim %d != store dim %d", c.ID, got, s.dim)
		}
		prJSON := marshalPRRefs(c.RecentPRs)
		guideJSON, err := policy.GuidanceJSON(c.Guidance)
		if err != nil {
			return fmt.Errorf("marshal guidance for %s: %w", c.ID, err)
		}
		invJSON := marshalInvariantRefs(c.Invariants)
		convJSON := marshalConventionStats(c.ConventionStats)
		flowJSON := marshalFlowMeta(c)
		enforcedJSON := marshalEnforcePoints(c.EnforcedAt)
		headingJSON, err := json.Marshal(c.HeadingPath)
		if err != nil {
			return fmt.Errorf("marshal heading path for %s: %w", c.ID, err)
		}
		if _, err := insChunk.ExecContext(ctx,
			c.ID, c.File, c.StartLine, c.EndLine, c.Language, boolToInt(c.IsTest),
			c.SymbolName, string(c.SymbolKind), string(c.ChunkKind),
			c.CommitHash, c.ContentSHA256, c.CanonicalID, prJSON,
			c.Category, guideJSON, invJSON, convJSON, c.Text,
			flowJSON, enforcedJSON, c.Provenance,
			c.ParentID, c.ParentStartLine, c.ParentEndLine, c.PartOrdinal, string(headingJSON),
		); err != nil {
			return fmt.Errorf("insert chunk %s: %w", c.ID, err)
		}
		if _, err := delVec.ExecContext(ctx, c.ID); err != nil {
			return fmt.Errorf("delete vec %s: %w", c.ID, err)
		}
		blob, err := sqlitevec.SerializeFloat32(embeddings[i])
		if err != nil {
			return fmt.Errorf("serialize vec %s: %w", c.ID, err)
		}
		if _, err := insVec.ExecContext(ctx, c.ID, blob); err != nil {
			return fmt.Errorf("insert vec %s: %w", c.ID, err)
		}
	}
	return tx.Commit()
}

// DeleteByFile removes every chunk + vector belonging to the given path.
// Used by the incremental indexer and the rename safety path.
func (s *Store) DeleteByFile(ctx context.Context, path string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE file = ?`, path)
	if err != nil {
		return fmt.Errorf("select chunks by file: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	// A failed iteration must not delete a partial set: the remaining
	// chunk_vec rows would be orphaned.
	iterErr := rows.Err()
	_ = rows.Close()
	if iterErr != nil {
		return iterErr
	}

	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE chunk_id = ?`, id); err != nil {
			return fmt.Errorf("delete vec %s: %w", id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE file = ?`, path); err != nil {
		return fmt.Errorf("delete chunks by file: %w", err)
	}
	return tx.Commit()
}

// DeleteFlowChunks removes every flow-corpus chunk (flow_step / flow_spine and
// curated invariants) plus their vectors. Used by reindex to replace the flow
// layer wholesale when the corpus content hash changes, so records removed from
// the corpus don't leave orphan chunks. Returns the number of chunks deleted.
func (s *Store) DeleteFlowChunks(ctx context.Context) (int, error) {
	const cond = `chunk_kind IN ('flow_step','flow_spine') OR (chunk_kind = 'invariant' AND provenance = 'curated')`
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE `+cond)
	if err != nil {
		return 0, fmt.Errorf("select flow chunks: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	// A failed iteration must not delete a partial set: the remaining
	// chunk_vec rows would be orphaned.
	iterErr := rows.Err()
	_ = rows.Close()
	if iterErr != nil {
		return 0, iterErr
	}

	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE chunk_id = ?`, id); err != nil {
			return 0, fmt.Errorf("delete flow vec %s: %w", id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE `+cond); err != nil {
		return 0, fmt.Errorf("delete flow chunks: %w", err)
	}
	return len(ids), tx.Commit()
}

// docsLayerCond selects the curated docs layer: markdown sections indexed from
// an out-of-tree `--docs` root (chunk_kind='doc' AND category='domain'). It
// deliberately excludes in-tree markdown (category=”) — handled by the code
// diff path — and flow chunks (a different chunk_kind).
const docsLayerCond = `chunk_kind = 'doc' AND category = 'domain'`

// DeleteDocsChunks removes every curated docs-corpus chunk plus its vectors.
// Used by reindex to replace the docs layer wholesale when the docs tree
// content hash changes, so edits/removals under the --docs roots don't leave
// orphan chunks. Returns the number of chunks deleted.
func (s *Store) DeleteDocsChunks(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM chunks WHERE `+docsLayerCond)
	if err != nil {
		return 0, fmt.Errorf("select docs chunks: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	// A failed iteration must not delete a partial set: the remaining
	// chunk_vec rows would be orphaned.
	iterErr := rows.Err()
	_ = rows.Close()
	if iterErr != nil {
		return 0, iterErr
	}

	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE chunk_id = ?`, id); err != nil {
			return 0, fmt.Errorf("delete docs vec %s: %w", id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE `+docsLayerCond); err != nil {
		return 0, fmt.Errorf("delete docs chunks: %w", err)
	}
	return len(ids), tx.Commit()
}

// DocsChunks returns every curated docs-corpus chunk (chunk_kind='doc' AND
// category='domain'), ordered by file then start line.
func (s *Store) DocsChunks(ctx context.Context) ([]types.Chunk, error) {
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c
		WHERE c.chunk_kind = 'doc' AND c.category = 'domain' ORDER BY c.file, c.start_line`
	rows, err := s.db.QueryContext(ctx, stmt)
	if err != nil {
		return nil, fmt.Errorf("docs_chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []types.Chunk
	for rows.Next() {
		c, scanErr := scanChunk(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Search is the legacy hit-only API. It fails closed if SearchDetailed cannot
// prove a complete result, so existing CKV callers never see partial hits as
// a successful response.
func (s *Store) Search(ctx context.Context, query []float32, k int, filter types.Filter) ([]types.Hit, error) {
	result, err := s.SearchDetailed(ctx, query, k, filter, SearchOptions{})
	if err != nil {
		return nil, err
	}
	switch result.Status {
	case SearchComplete:
		return result.Hits, nil
	case SearchCancelled:
		return nil, context.Canceled
	default:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: reason=%s candidates=%d searched=%d",
			ErrSearchIncomplete, result.Reason, result.CandidateCount, result.SearchedCount)
	}
}

// SearchDetailed uses exact scan for small filtered sets and bounded vec0
// search for larger sets. A short ANN result is completed by exact scan only
// when the SQL candidate superset fits MaxExactCandidates.
func (s *Store) SearchDetailed(ctx context.Context, query []float32, k int, filter types.Filter, opts SearchOptions) (SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return interruptedSearch(err), nil
	}
	if got := len(query); got != s.dim {
		return SearchResult{}, fmt.Errorf("sqlitevec: query dim %d != store dim %d", got, s.dim)
	}
	if k <= 0 {
		return SearchResult{Status: SearchComplete}, nil
	}
	if k > DefaultMaxSearchK {
		return SearchResult{Status: SearchIncomplete, Reason: "requested_k_exceeds_limit"}, nil
	}
	maxExact := opts.MaxExactCandidates
	if maxExact <= 0 {
		maxExact = DefaultMaxExactCandidates
	}
	result := SearchResult{Status: SearchComplete}
	if !filter.IsZero() {
		count, err := s.candidateCount(ctx, filter)
		if err != nil {
			if ctx.Err() != nil {
				return interruptedSearch(ctx.Err()), nil
			}
			return SearchResult{}, err
		}
		result.CandidateCount = count
		if count <= 2048 {
			if count > maxExact {
				result.Status, result.Reason = SearchIncomplete, "candidate_limit"
				return result, nil
			}
			var eligible int
			hits, err := s.searchExact(ctx, query, k, filter, &eligible)
			if err != nil {
				if ctx.Err() != nil {
					return interruptedSearch(ctx.Err()), nil
				}
				return SearchResult{}, err
			}
			result.Hits, result.EligibleCount, result.SearchedCount = hits, &eligible, eligible
			return result, nil
		}
	}
	fetch := k
	if !filter.IsZero() {
		if k > int(^uint(0)>>1)/3 {
			result.Status, result.Reason = SearchIncomplete, "requested_k_exceeds_limit"
			return result, nil
		}
		fetch = k * 3
	}
	blob, err := sqlitevec.SerializeFloat32(query)
	if err != nil {
		return SearchResult{}, fmt.Errorf("serialize query: %w", err)
	}

	// vec0 KNN: WHERE embedding MATCH ? AND k = N. The result includes
	// a `distance` column. Join to chunks for metadata.
	stmt := `SELECT
			c.id, c.file, c.start_line, c.end_line, c.language, c.is_test,
			c.symbol_name, c.symbol_kind, c.chunk_kind,
			c.commit_hash, c.content_sha256, c.canonical_id, c.recent_prs,
			c.category, c.guidance, c.invariants, c.convention_stats, c.text,
			c.flow_meta, c.enforced_at, c.provenance,
			c.parent_id, c.parent_start_line, c.parent_end_line, c.part_ordinal, c.heading_path,
			v.distance
		FROM chunk_vec v
		JOIN chunks c ON c.id = v.chunk_id
		WHERE v.embedding MATCH ? AND k = ?
		ORDER BY v.distance`
	rows, err := s.db.QueryContext(ctx, stmt, blob, fetch)
	if err != nil {
		if ctx.Err() != nil {
			return interruptedSearch(ctx.Err()), nil
		}
		return SearchResult{}, fmt.Errorf("vec0 search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]types.Hit, 0, k)
	rank := 0
	for rows.Next() {
		result.SearchedCount++
		var (
			c                                   types.Chunk
			isTest                              int
			symKind                             sql.NullString
			chKind                              string
			canonID                             sql.NullString
			prJSON                              sql.NullString
			catCol                              sql.NullString
			guideJSON                           sql.NullString
			invJSON                             sql.NullString
			convJSON                            sql.NullString
			flowJSON                            sql.NullString
			enfJSON                             sql.NullString
			provCol                             sql.NullString
			parentID                            string
			parentStart, parentEnd, partOrdinal int
			headingJSON                         string
			distance                            float64
		)
		if err := rows.Scan(
			&c.ID, &c.File, &c.StartLine, &c.EndLine, &c.Language, &isTest,
			&c.SymbolName, &symKind, &chKind,
			&c.CommitHash, &c.ContentSHA256, &canonID, &prJSON,
			&catCol, &guideJSON, &invJSON, &convJSON, &c.Text,
			&flowJSON, &enfJSON, &provCol,
			&parentID, &parentStart, &parentEnd, &partOrdinal, &headingJSON,
			&distance,
		); err != nil {
			return SearchResult{}, fmt.Errorf("scan hit: %w", err)
		}
		c.IsTest = isTest != 0
		c.SymbolKind = types.SymbolKind(strings.TrimSpace(symKind.String))
		c.ChunkKind = types.ChunkKind(chKind)
		c.CanonicalID = canonID.String
		c.RecentPRs = unmarshalPRRefs(prJSON.String)
		c.Category = catCol.String
		guide, err := policy.GuidanceFromJSON(guideJSON.String)
		if err != nil {
			return SearchResult{}, fmt.Errorf("scan guidance for %s: %w", c.ID, err)
		}
		c.Guidance = guide
		c.Invariants = unmarshalInvariantRefs(invJSON.String)
		c.ConventionStats = unmarshalConventionStats(convJSON.String)
		applyFlowMeta(&c, flowJSON.String)
		c.EnforcedAt = unmarshalEnforcePoints(enfJSON.String)
		c.Provenance = provCol.String
		c.ParentID, c.ParentStartLine, c.ParentEndLine, c.PartOrdinal = parentID, parentStart, parentEnd, partOrdinal
		if headingJSON != "" {
			if err := json.Unmarshal([]byte(headingJSON), &c.HeadingPath); err != nil {
				return SearchResult{}, fmt.Errorf("scan heading path for %s: %w", c.ID, err)
			}
		}

		if !filter.Matches(c) {
			continue
		}
		rank++
		out = append(out, types.Hit{
			Chunk: c,
			Score: types.HitScore{
				Normalized:     s.normalizeScore(distance),
				VectorDistance: distance,
				VectorRank:     rank,
			},
		})
		if len(out) >= k {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		interrupted := interruptedSearch(err)
		result.Hits, result.Status, result.Reason = out, interrupted.Status, interrupted.Reason
		return result, nil
	}
	if err := rows.Err(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			interrupted := interruptedSearch(err)
			result.Hits, result.Status, result.Reason = out, interrupted.Status, interrupted.Reason
			return result, nil
		}
		return SearchResult{}, err
	}
	if !filter.IsZero() && len(out) < k {
		if err := rows.Close(); err != nil {
			return SearchResult{}, err
		}
		if result.CandidateCount > maxExact {
			result.Hits, result.Status, result.Reason = out, SearchIncomplete, "candidate_limit"
			return result, nil
		}
		var eligible int
		hits, err := s.searchExact(ctx, query, k, filter, &eligible)
		if err != nil {
			if ctx.Err() != nil {
				return interruptedSearch(ctx.Err()), nil
			}
			return SearchResult{}, err
		}
		result.Hits, result.EligibleCount, result.SearchedCount = hits, &eligible, eligible
		return result, nil
	}
	result.Hits = out
	if filter.IsZero() && len(out) < k {
		count, err := s.candidateCount(ctx, filter)
		if err != nil {
			if ctx.Err() != nil {
				return interruptedSearch(ctx.Err()), nil
			}
			return SearchResult{}, err
		}
		result.CandidateCount, result.EligibleCount = count, &count
		if count > len(out) {
			result.Status, result.Reason = SearchIncomplete, "index_underfilled"
		}
	}
	return result, nil
}

func interruptedSearch(err error) SearchResult {
	if errors.Is(err, context.DeadlineExceeded) {
		return SearchResult{Status: SearchIncomplete, Reason: "deadline_exceeded"}
	}
	return SearchResult{Status: SearchCancelled, Reason: "context_cancelled"}
}

// candidateWhere pushes exact metadata predicates and a safe literal prefix
// of PathGlob into the metadata scan. The full glob and the test-support path
// rule are still checked by Matches; the prefix is only a superset filter.
func candidateWhere(filter types.Filter) (string, []any) {
	clauses := []string{"1=1"}
	var args []any
	if filter.Language != "" {
		clauses = append(clauses, "c.language = ?")
		args = append(args, filter.Language)
	}
	if filter.CommitHash != "" {
		clauses = append(clauses, "c.commit_hash = ?")
		args = append(args, filter.CommitHash)
	}
	if prefix := literalGlobPrefix(filter.PathGlob); prefix != "" {
		clauses = append(clauses, "c.file GLOB ?")
		args = append(args, prefix+"*")
	}
	if filter.ExcludeTests {
		clauses = append(clauses, "c.is_test = 0")
	}
	if len(filter.ChunkKinds) > 0 {
		ph := make([]string, len(filter.ChunkKinds))
		for i, kind := range filter.ChunkKinds {
			ph[i] = "?"
			args = append(args, string(kind))
		}
		clauses = append(clauses, "c.chunk_kind IN ("+strings.Join(ph, ",")+")")
	}
	if len(filter.SymbolKinds) > 0 {
		ph := make([]string, len(filter.SymbolKinds))
		for i, kind := range filter.SymbolKinds {
			ph[i] = "?"
			args = append(args, string(kind))
		}
		clauses = append(clauses, "COALESCE(c.symbol_kind, '') IN ("+strings.Join(ph, ",")+")")
	}
	return strings.Join(clauses, " AND "), args
}

// literalGlobPrefix stops before any filepath.Match metacharacter or escape.
// It never narrows away a valid match; the full matcher remains authoritative.
func literalGlobPrefix(pattern string) string {
	for i, r := range pattern {
		if r == '*' || r == '?' || r == '[' || r == '\\' {
			return pattern[:i]
		}
	}
	return pattern
}

func (s *Store) candidateCount(ctx context.Context, filter types.Filter) (int, error) {
	where, args := candidateWhere(filter)
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks c WHERE "+where, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count filtered candidates: %w", err)
	}
	return count, nil
}

// searchExact scores every eligible vector using the store's distance metric
// (cosine for new DBs, Euclidean for legacy DBs without distance_metric="cosine"
// in manifest) and retains the nearest k. The SQL predicate narrows the scan
// before the full filter is applied, including PathGlob and test-support path
// rules.
func (s *Store) searchExact(ctx context.Context, query []float32, k int, filter types.Filter, eligible *int) ([]types.Hit, error) {
	where, args := candidateWhere(filter)
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c WHERE ` + where
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("filtered scan: %w", err)
	}
	var chunks []types.Chunk
	for rows.Next() {
		c, err := scanChunk(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !filter.Matches(c) {
			continue
		}
		chunks = append(chunks, c)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	*eligible = len(chunks)

	useCosine := s.isCosine()
	scored := make([]types.Hit, 0, len(chunks))
	for start := 0; start < len(chunks); start += exactEmbeddingBatchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + exactEmbeddingBatchSize
		if end > len(chunks) {
			end = len(chunks)
		}
		batch := chunks[start:end]

		ph := make([]string, len(batch))
		idArgs := make([]any, len(batch))
		for i, c := range batch {
			ph[i] = "?"
			idArgs[i] = c.ID
		}
		vecQuery := `SELECT chunk_id, embedding FROM chunk_vec WHERE chunk_id IN (` + strings.Join(ph, ",") + `)`
		vecRows, err := s.db.QueryContext(ctx, vecQuery, idArgs...)
		if err != nil {
			return nil, fmt.Errorf("filtered scan embeddings: %w", err)
		}
		vecs := make(map[string][]float32, len(batch))
		for vecRows.Next() {
			var (
				id   string
				blob []byte
			)
			if err := vecRows.Scan(&id, &blob); err != nil {
				_ = vecRows.Close()
				return nil, fmt.Errorf("filtered scan embedding %s: %w", id, err)
			}
			vec, err := deserializeFloat32(blob)
			if err != nil {
				_ = vecRows.Close()
				return nil, fmt.Errorf("filtered scan embedding %s: %w", id, err)
			}
			vecs[id] = vec
		}
		vecErr := vecRows.Err()
		_ = vecRows.Close()
		if vecErr != nil {
			return nil, fmt.Errorf("filtered scan embeddings: %w", vecErr)
		}

		for _, c := range batch {
			vec, ok := vecs[c.ID]
			if !ok {
				return nil, fmt.Errorf("%w: missing embedding for chunk %s", ErrIncompleteIndex, c.ID)
			}
			if len(vec) != len(query) {
				return nil, fmt.Errorf("filtered scan: embedding dim %d != query dim %d for %s", len(vec), len(query), c.ID)
			}
			var dist float64
			if useCosine {
				dist = cosineDistance(query, vec)
			} else {
				dist = euclidean(query, vec)
			}
			scored = append(scored, types.Hit{
				Chunk: c,
				Score: types.HitScore{VectorDistance: dist},
			})
		}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Score.VectorDistance != scored[j].Score.VectorDistance {
			return scored[i].Score.VectorDistance < scored[j].Score.VectorDistance
		}
		return scored[i].Chunk.ID < scored[j].Chunk.ID
	})
	if len(scored) > k {
		scored = scored[:k]
	}
	for i := range scored {
		scored[i].Score.VectorRank = i + 1
		scored[i].Score.Normalized = s.normalizeScore(scored[i].Score.VectorDistance)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return scored, nil
}

// deserializeFloat32 decodes the little-endian float32 blob format vec0
// stores (the inverse of sqlitevec.SerializeFloat32).
func deserializeFloat32(blob []byte) ([]float32, error) {
	if len(blob)%4 != 0 {
		return nil, fmt.Errorf("embedding blob length %d not a multiple of 4", len(blob))
	}
	out := make([]float32, len(blob)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return out, nil
}

// cosineDistance returns 1 - cosine_similarity(a, b) in [0, 2], matching
// sqlite-vec's distance_metric=cosine.
func cosineDistance(a, b []float32) float64 {
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 1.0
	}
	cos := dot / denom
	if cos > 1 {
		cos = 1
	} else if cos < -1 {
		cos = -1
	}
	return 1.0 - cos
}

// euclidean is vec0's legacy default KNN metric.
func euclidean(a, b []float32) float64 {
	var sum float64
	for i := range a {
		d := float64(a[i]) - float64(b[i])
		sum += d * d
	}
	return math.Sqrt(sum)
}

// chunkSelectCols lists every metadata column on chunks. Centralized so
// new columns added in migrations only need one SELECT update.
const chunkSelectCols = `c.id, c.file, c.start_line, c.end_line, c.language, c.is_test,
	c.symbol_name, c.symbol_kind, c.chunk_kind,
	c.commit_hash, c.content_sha256, c.canonical_id, c.recent_prs,
	c.category, c.guidance, c.invariants, c.convention_stats, c.text,
	c.flow_meta, c.enforced_at, c.provenance,
	c.parent_id, c.parent_start_line, c.parent_end_line, c.part_ordinal, c.heading_path`

// scanChunk reads one chunks row using the chunkSelectCols column
// order. Used by Search (with an extra distance column) and by the
// metadata-only lookups below.
func scanChunk(rs interface {
	Scan(dest ...any) error
}) (types.Chunk, error) {
	var (
		c                                   types.Chunk
		isTest                              int
		symKind                             sql.NullString
		chKind                              string
		canonID                             sql.NullString
		prJSON                              sql.NullString
		catCol                              sql.NullString
		guideJSON                           sql.NullString
		invJSON                             sql.NullString
		convJSON                            sql.NullString
		flowJSON                            sql.NullString
		enfJSON                             sql.NullString
		provCol                             sql.NullString
		parentID                            string
		parentStart, parentEnd, partOrdinal int
		headingJSON                         string
	)
	if err := rs.Scan(
		&c.ID, &c.File, &c.StartLine, &c.EndLine, &c.Language, &isTest,
		&c.SymbolName, &symKind, &chKind,
		&c.CommitHash, &c.ContentSHA256, &canonID, &prJSON,
		&catCol, &guideJSON, &invJSON, &convJSON, &c.Text,
		&flowJSON, &enfJSON, &provCol,
		&parentID, &parentStart, &parentEnd, &partOrdinal, &headingJSON,
	); err != nil {
		return types.Chunk{}, err
	}
	c.IsTest = isTest != 0
	c.SymbolKind = types.SymbolKind(strings.TrimSpace(symKind.String))
	c.ChunkKind = types.ChunkKind(chKind)
	c.CanonicalID = canonID.String
	c.RecentPRs = unmarshalPRRefs(prJSON.String)
	c.Category = catCol.String
	guide, gerr := policy.GuidanceFromJSON(guideJSON.String)
	if gerr != nil {
		return types.Chunk{}, fmt.Errorf("scan guidance for %s: %w", c.ID, gerr)
	}
	c.Guidance = guide
	c.Invariants = unmarshalInvariantRefs(invJSON.String)
	c.ConventionStats = unmarshalConventionStats(convJSON.String)
	applyFlowMeta(&c, flowJSON.String)
	c.EnforcedAt = unmarshalEnforcePoints(enfJSON.String)
	c.Provenance = provCol.String
	c.ParentID, c.ParentStartLine, c.ParentEndLine, c.PartOrdinal = parentID, parentStart, parentEnd, partOrdinal
	if headingJSON != "" {
		if err := json.Unmarshal([]byte(headingJSON), &c.HeadingPath); err != nil {
			return types.Chunk{}, fmt.Errorf("scan heading path for %s: %w", c.ID, err)
		}
	}
	return c, nil
}

// LookupByIDs returns the chunks with the given IDs in arbitrary order.
// IDs that do not exist are silently skipped. The input slice is
// processed in groups of 900 to respect SQLite's parameter limit (999).
func (s *Store) LookupByIDs(ctx context.Context, ids []string) ([]types.Chunk, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	const groupSize = 900

	out := make([]types.Chunk, 0, len(ids))
	for start := 0; start < len(ids); start += groupSize {
		end := start + groupSize
		if end > len(ids) {
			end = len(ids)
		}
		group := ids[start:end]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(group)), ",")
		args := make([]any, len(group))
		for i, id := range group {
			args[i] = id
		}
		stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c WHERE c.id IN (` + placeholders + `)`
		rows, err := s.db.QueryContext(ctx, stmt, args...)
		if err != nil {
			return nil, fmt.Errorf("lookup_by_ids: %w", err)
		}
		for rows.Next() {
			c, scanErr := scanChunk(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			out = append(out, c)
		}
		iterErr := rows.Err()
		_ = rows.Close()
		if iterErr != nil {
			return nil, fmt.Errorf("lookup_by_ids: %w", iterErr)
		}
	}
	return out, nil
}

// FindInvariants returns ChunkInvariant rows matching the file or
// category filter. Both filters are optional; passing both ANDs them.
// Empty file + empty category returns every invariant in the index.
//
// The returned chunks are the invariant rows themselves
// (ChunkKind == ChunkInvariant). To navigate back to a source chunk,
// callers walk the source chunk's Invariants field — invariants
// register their refs by ChunkID on the source side.
func (s *Store) FindInvariants(ctx context.Context, file, category string) ([]types.Chunk, error) {
	cond := `c.chunk_kind = 'invariant'`
	args := []any{}
	if file != "" {
		cond += ` AND c.file = ?`
		args = append(args, file)
	}
	if category != "" {
		cond += ` AND c.category = ?`
		args = append(args, category)
	}
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c WHERE ` + cond + ` ORDER BY c.file, c.start_line`
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("find_invariants: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []types.Chunk
	for rows.Next() {
		c, scanErr := scanChunk(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FlowChunks returns the curated flow-corpus chunks: flow_step + flow_spine.
// The corpus is small (hundreds of chunks), so callers build an in-memory flow
// model from the result. Ordered by file/line for stable iteration.
func (s *Store) FlowChunks(ctx context.Context) ([]types.Chunk, error) {
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c
		WHERE c.chunk_kind IN ('flow_step','flow_spine') ORDER BY c.file, c.start_line`
	rows, err := s.db.QueryContext(ctx, stmt)
	if err != nil {
		return nil, fmt.Errorf("flow_chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []types.Chunk
	for rows.Next() {
		c, scanErr := scanChunk(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CuratedInvariant returns the curated invariant chunk whose symbol_name equals
// id (the corpus invariant id, e.g. "INV-CONSENSUS-01"), or nil if not found.
func (s *Store) CuratedInvariant(ctx context.Context, id string) (*types.Chunk, error) {
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c
		WHERE c.chunk_kind = 'invariant' AND c.provenance = 'curated' AND c.symbol_name = ? LIMIT 1`
	rows, err := s.db.QueryContext(ctx, stmt, id)
	if err != nil {
		return nil, fmt.Errorf("curated_invariant: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	c, scanErr := scanChunk(rows)
	if scanErr != nil {
		return nil, scanErr
	}
	return &c, rows.Err()
}

// FindConventions returns ChunkConvention rows for the given package
// prefix. Empty prefix returns every convention chunk in the index.
// The prefix is matched against the chunk's File field using SQLite's
// LIKE ('prefix%') so subdirectories are included.
func (s *Store) FindConventions(ctx context.Context, packagePrefix string) ([]types.Chunk, error) {
	cond := `c.chunk_kind = 'convention'`
	args := []any{}
	if packagePrefix != "" {
		cond += ` AND c.file LIKE ?`
		args = append(args, packagePrefix+"%")
	}
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c WHERE ` + cond + ` ORDER BY c.file`
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("find_conventions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []types.Chunk
	for rows.Next() {
		c, scanErr := scanChunk(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AllFiles returns every distinct file path indexed in the store. Used
// by the keyword index builder to enumerate the corpus without holding
// the whole result set in memory at once.
func (s *Store) AllFiles(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT file FROM chunks ORDER BY file`)
	if err != nil {
		return nil, fmt.Errorf("all_files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CitedFiles returns one chunk per distinct (file, chunk_kind, provenance)
// whose line range a citation check would read. Only File, ChunkKind and
// Provenance are set; the startup dataset check uses them to find files the
// retained source inventory cannot serve.
func (s *Store) CitedFiles(ctx context.Context) ([]types.Chunk, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file, COALESCE(chunk_kind, ''), COALESCE(provenance, '') FROM chunks
		WHERE start_line >= 1 AND end_line >= start_line GROUP BY file, chunk_kind, provenance ORDER BY file`)
	if err != nil {
		return nil, fmt.Errorf("cited_files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []types.Chunk
	for rows.Next() {
		var c types.Chunk
		var kind string
		if err := rows.Scan(&c.File, &kind, &c.Provenance); err != nil {
			return nil, err
		}
		c.ChunkKind = types.ChunkKind(kind)
		out = append(out, c)
	}
	return out, rows.Err()
}

// LookupByFileOrdered returns every chunk in file ordered by start_line.
// Used by expand_in_file to fetch the neighbour set for a given hit.
func (s *Store) LookupByFileOrdered(ctx context.Context, file string) ([]types.Chunk, error) {
	stmt := `SELECT ` + chunkSelectCols + ` FROM chunks c WHERE c.file = ? ORDER BY c.start_line`
	rows, err := s.db.QueryContext(ctx, stmt, file)
	if err != nil {
		return nil, fmt.Errorf("lookup_by_file: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []types.Chunk
	for rows.Next() {
		c, scanErr := scanChunk(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// boolToInt converts a Go bool to SQLite's 0/1 integer convention.
// SQLite has no native BOOLEAN type — integer columns + 0/1 values are
// the universal pattern.
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) normalizeScore(distance float64) float64 {
	if s.isCosine() {
		return normalizeCosine(distance)
	}
	return normalize(distance)
}

// normalizeCosine maps cosine distance [0,2] to cosine similarity 1 - distance,
// clamped to [0,1] so orthogonal vectors score 0 and identical vectors score 1.
func normalizeCosine(distance float64) float64 {
	sim := 1 - distance
	if sim < 0 {
		return 0
	}
	if sim > 1 {
		return 1
	}
	return sim
}

// normalize maps legacy distance [0,2] to a similarity score [0,1]
// where higher is better. Kept for backwards compatibility with legacy DBs
// lacking distance_metric="cosine" in manifest.
func normalize(distance float64) float64 {
	s := 1 - distance/2
	if s < 0 {
		return 0
	}
	if s > 1 {
		return 1
	}
	return s
}

// Stats returns aggregate index counts + manifest identity. The
// manifest fields come from the in-DB manifest table written by
// SetManifest at build time.
func (s *Store) Stats(ctx context.Context) (types.Stats, error) {
	var st types.Stats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&st.ChunkCount); err != nil {
		return st, fmt.Errorf("count chunks: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM manifest`)
	if err != nil {
		return st, fmt.Errorf("read manifest table: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return st, err
		}
		switch k {
		case "embedding_model":
			st.EmbeddingModel = v
		case "embedding_dim":
			// A malformed value leaves EmbeddingDim at 0, which callers treat as unknown.
			_, _ = fmt.Sscanf(v, "%d", &st.EmbeddingDim)
		case "indexed_head":
			st.IndexedHead = v
		case "built_at":
			st.BuiltAt = v
		case "schema_version":
			st.SchemaVersion = v
		}
	}
	return st, rows.Err()
}

// Validation is the post-reindex integrity report (reindex-migration-design
// §5.1): authoritative counts + orphan detection + canonical coverage.
type Validation struct {
	Chunks          int // SELECT COUNT(*) FROM chunks — the authoritative count
	Vectors         int // SELECT COUNT(*) FROM chunk_vec
	OrphanChunks    int // chunks with no matching vector
	OrphanVectors   int // vectors with no matching chunk
	SymbolChunks    int // chunks with a symbol_name and a real span (alignable)
	CanonicalChunks int // SymbolChunks carrying a non-empty canonical_id
}

// OK reports the hard integrity invariant: every chunk has a vector and every
// vector has a chunk (no orphans on either side).
func (v Validation) OK() bool { return v.OrphanChunks == 0 && v.OrphanVectors == 0 }

// CanonicalRate is the fraction of alignable (symbol) chunks that carry a
// canonical_id join key. 1.0 when there are no symbol chunks.
func (v Validation) CanonicalRate() float64 {
	if v.SymbolChunks == 0 {
		return 1
	}
	return float64(v.CanonicalChunks) / float64(v.SymbolChunks)
}

// Validate computes the integrity report from small aggregate queries — cheap
// enough to run at the end of every reindex.
func (s *Store) Validate(ctx context.Context) (Validation, error) {
	var v Validation
	for _, probe := range []struct {
		dst *int
		sql string
	}{
		{&v.Chunks, `SELECT COUNT(*) FROM chunks`},
		{&v.Vectors, `SELECT COUNT(*) FROM chunk_vec`},
		{&v.OrphanChunks, `SELECT COUNT(*) FROM chunks WHERE id NOT IN (SELECT chunk_id FROM chunk_vec)`},
		{&v.OrphanVectors, `SELECT COUNT(*) FROM chunk_vec WHERE chunk_id NOT IN (SELECT id FROM chunks)`},
		// Canonical coverage is measured over CODE-symbol chunks only
		// (symbol / function_split). PR, doc, invariant, convention, and flow
		// chunks carry no ckg node by design, so counting them would drag the
		// rate down after a PR/docs ingest.
		{&v.SymbolChunks, `SELECT COUNT(*) FROM chunks WHERE chunk_kind IN ('symbol','function_split') AND start_line > 0`},
		{&v.CanonicalChunks, `SELECT COUNT(*) FROM chunks WHERE canonical_id != '' AND chunk_kind IN ('symbol','function_split') AND start_line > 0`},
	} {
		if err := s.db.QueryRowContext(ctx, probe.sql).Scan(probe.dst); err != nil {
			return v, fmt.Errorf("validate %q: %w", probe.sql, err)
		}
	}
	return v, nil
}

// Checkpoint merges the write-ahead log into the main database file and
// truncates the WAL (PRAGMA wal_checkpoint(TRUNCATE)). After it returns,
// vector.db is self-contained — safe to hash or copy without the -wal/-shm
// sidecars. Call it once, after the last write, before Close.
func (s *Store) Checkpoint() error {
	if s.db == nil {
		return nil
	}
	var busy, log, checkpointed int
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &checkpointed); err != nil {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	if busy != 0 || log > checkpointed {
		return fmt.Errorf("wal_checkpoint: busy or incomplete (%d, %d, %d)", busy, log, checkpointed)
	}
	return nil
}

// Close releases the underlying *sql.DB handle. Idempotent.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// Dim reports the embedding dimension this store was opened with.
func (s *Store) Dim() int { return s.dim }

// UpdateRecentPRs merges new PR entries into the recent_prs JSON column for
// source chunks whose file matches entries in filePRs, deduplicating by PR
// number so repeat runs append/refresh rather than skipping non-empty rows.
// Returns the total number of rows updated.
func (s *Store) UpdateRecentPRs(ctx context.Context, filePRs map[string][]types.PRRef) (int, error) {
	if len(filePRs) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	selStmt, err := tx.PrepareContext(ctx, `SELECT id, COALESCE(recent_prs, '') FROM chunks WHERE file = ?`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = selStmt.Close() }()

	updStmt, err := tx.PrepareContext(ctx, `UPDATE chunks SET recent_prs = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = updStmt.Close() }()

	type rowState struct {
		id          string
		existingRaw string
	}

	tagged := 0
	for file, newRefs := range filePRs {
		if len(newRefs) == 0 {
			continue
		}
		rows, err := selStmt.QueryContext(ctx, file)
		if err != nil {
			return 0, fmt.Errorf("select recent_prs for %s: %w", file, err)
		}
		var chunkRows []rowState
		for rows.Next() {
			var rs rowState
			if err := rows.Scan(&rs.id, &rs.existingRaw); err != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("scan recent_prs for %s: %w", file, err)
			}
			chunkRows = append(chunkRows, rs)
		}
		iterErr := rows.Err()
		_ = rows.Close()
		if iterErr != nil {
			return 0, fmt.Errorf("iterate recent_prs for %s: %w", file, iterErr)
		}

		for _, rs := range chunkRows {
			merged := mergePRRefs(unmarshalPRRefs(rs.existingRaw), newRefs)
			mergedJSON := marshalPRRefs(merged)
			if mergedJSON == rs.existingRaw {
				continue
			}
			res, err := updStmt.ExecContext(ctx, mergedJSON, rs.id)
			if err != nil {
				return 0, fmt.Errorf("update recent_prs for %s: %w", rs.id, err)
			}
			n, _ := res.RowsAffected()
			tagged += int(n)
		}
	}
	return tagged, tx.Commit()
}

func mergePRRefs(existing, incoming []types.PRRef) []types.PRRef {
	indexByNum := make(map[int]int, len(existing)+len(incoming))
	merged := make([]types.PRRef, 0, len(existing)+len(incoming))
	for _, r := range existing {
		if _, ok := indexByNum[r.Number]; ok {
			continue
		}
		indexByNum[r.Number] = len(merged)
		merged = append(merged, r)
	}
	for _, r := range incoming {
		if idx, ok := indexByNum[r.Number]; ok {
			merged[idx] = r
			continue
		}
		indexByNum[r.Number] = len(merged)
		merged = append(merged, r)
	}
	return merged
}

// LookupPRsByFile returns the merged PRRef lists for all chunks matching
// the given file path. Deduplicates by PR number.
func (s *Store) LookupPRsByFile(ctx context.Context, file string) ([]types.PRRef, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT recent_prs FROM chunks WHERE file = ? AND recent_prs != '' AND recent_prs IS NOT NULL`, file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	seen := map[int]bool{}
	var out []types.PRRef
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		refs := unmarshalPRRefs(raw)
		for _, r := range refs {
			if !seen[r.Number] {
				seen[r.Number] = true
				out = append(out, r)
			}
		}
	}
	return out, rows.Err()
}

// RealignCanonical updates the canonical_id column for the given chunk ids
// (id → new canonical_id). Used by reindex when the aligned CKG graph is
// regenerated under the same source commit: only the join key changes, so the
// vectors and every other column are left untouched. Returns the number of
// rows updated.
func (s *Store) RealignCanonical(ctx context.Context, updates map[string]string) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE chunks SET canonical_id = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stmt.Close() }()

	n := 0
	for id, canon := range updates {
		res, err := stmt.ExecContext(ctx, canon, id)
		if err != nil {
			return 0, fmt.Errorf("realign canonical %s: %w", id, err)
		}
		c, _ := res.RowsAffected()
		n += int(c)
	}
	return n, tx.Commit()
}

func marshalPRRefs(refs []types.PRRef) string {
	if len(refs) == 0 {
		return ""
	}
	b, _ := json.Marshal(refs)
	return string(b)
}

func unmarshalPRRefs(s string) []types.PRRef {
	if s == "" {
		return nil
	}
	var refs []types.PRRef
	_ = json.Unmarshal([]byte(s), &refs)
	return refs
}

func marshalInvariantRefs(refs []types.InvariantRef) string {
	if len(refs) == 0 {
		return ""
	}
	b, _ := json.Marshal(refs)
	return string(b)
}

func unmarshalInvariantRefs(s string) []types.InvariantRef {
	if s == "" {
		return nil
	}
	var refs []types.InvariantRef
	_ = json.Unmarshal([]byte(s), &refs)
	return refs
}

func marshalConventionStats(stats map[string]any) string {
	if len(stats) == 0 {
		return ""
	}
	b, _ := json.Marshal(stats)
	return string(b)
}

func unmarshalConventionStats(s string) map[string]any {
	if s == "" {
		return nil
	}
	var stats map[string]any
	_ = json.Unmarshal([]byte(s), &stats)
	return stats
}

// marshalFlowMeta serializes the flow_meta column: FlowStepMeta for a
// flow_step chunk, FlowSpineMeta for a flow_spine chunk, "" otherwise. The
// two are mutually exclusive per chunk, so one column holds either.
func marshalFlowMeta(c types.Chunk) string {
	switch {
	case c.FlowStep != nil:
		b, _ := json.Marshal(c.FlowStep)
		return string(b)
	case c.FlowSpine != nil:
		b, _ := json.Marshal(c.FlowSpine)
		return string(b)
	default:
		return ""
	}
}

// applyFlowMeta deserializes the flow_meta column back onto the chunk,
// choosing the target struct by chunk_kind.
func applyFlowMeta(c *types.Chunk, s string) {
	if s == "" {
		return
	}
	switch c.ChunkKind {
	case types.ChunkFlowStep:
		var m types.FlowStepMeta
		if json.Unmarshal([]byte(s), &m) == nil {
			c.FlowStep = &m
		}
	case types.ChunkFlowSpine:
		var m types.FlowSpineMeta
		if json.Unmarshal([]byte(s), &m) == nil {
			c.FlowSpine = &m
		}
	}
}

func marshalEnforcePoints(pts []types.EnforcePoint) string {
	if len(pts) == 0 {
		return ""
	}
	b, _ := json.Marshal(pts)
	return string(b)
}

func unmarshalEnforcePoints(s string) []types.EnforcePoint {
	if s == "" {
		return nil
	}
	var pts []types.EnforcePoint
	_ = json.Unmarshal([]byte(s), &pts)
	return pts
}
