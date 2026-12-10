// Package postgres provides an optional PostgreSQL + pgvector storage adapter
// implementing the CKS v2 hexagonal SPI ports (spi.GraphStore, spi.VectorStore,
// spi.GovernanceStore, spi.OntologyStore) in an isolated Go submodule.
package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var embeddedSchemaSQL string

// Compile-time SPI port contract assertions.
var (
	_ spi.GraphStore      = (*Store)(nil)
	_ spi.VectorStore     = (*Store)(nil)
	_ spi.GovernanceStore = (*Store)(nil)
	_ spi.OntologyStore   = (*Store)(nil)
)

// ErrInvalidDSN is returned when a PostgreSQL connection string fails validation.
var ErrInvalidDSN = errors.New("postgres: invalid DSN")

// Store implements spi.GraphStore, spi.VectorStore, spi.GovernanceStore, and
// spi.OntologyStore backed by PostgreSQL 16+ with pgvector.
type Store struct {
	pool *pgxpool.Pool
	ctx  context.Context
}

// ValidateDSN verifies that dsn is a well-formed PostgreSQL connection URI or
// libpq key-value string without control characters.
func ValidateDSN(dsn string) error {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return fmt.Errorf("%w: empty connection string", ErrInvalidDSN)
	}
	for _, r := range trimmed {
		if r == 0 || r == '\n' || r == '\r' {
			return fmt.Errorf("%w: forbidden control character", ErrInvalidDSN)
		}
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return fmt.Errorf("%w: parse URI: %v", ErrInvalidDSN, err)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "postgres" && scheme != "postgresql" {
			return fmt.Errorf("%w: unsupported scheme %q (want postgres or postgresql)", ErrInvalidDSN, u.Scheme)
		}
		if strings.TrimSpace(u.Host) == "" && strings.TrimSpace(u.Query().Get("host")) == "" {
			return fmt.Errorf("%w: host is required", ErrInvalidDSN)
		}
		if strings.TrimSpace(strings.TrimPrefix(u.Path, "/")) == "" {
			return fmt.Errorf("%w: database name is required", ErrInvalidDSN)
		}
	} else {
		hasHost := false
		hasDB := false
		for _, tok := range strings.Fields(trimmed) {
			k, v, ok := strings.Cut(tok, "=")
			if !ok || strings.TrimSpace(v) == "" {
				return fmt.Errorf("%w: malformed key=value token %q", ErrInvalidDSN, tok)
			}
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "host", "hostaddr":
				hasHost = true
			case "dbname", "database":
				hasDB = true
			}
		}
		if !hasHost || !hasDB {
			return fmt.Errorf("%w: key-value DSN requires host and dbname", ErrInvalidDSN)
		}
	}
	if _, err := pgxpool.ParseConfig(trimmed); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidDSN, err)
	}
	return nil
}

// EmbeddedSchema returns the embedded PostgreSQL + pgvector DDL script.
func EmbeddedSchema() string {
	return embeddedSchemaSQL
}

// Open validates dsn, creates a pgxpool connection pool, and verifies connectivity.
func Open(ctx context.Context, dsn string) (*Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateDSN(dsn); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return nil, fmt.Errorf("postgres.Open: parse config: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres.Open: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres.Open: ping: %w", err)
	}
	return &Store{pool: pool, ctx: context.Background()}, nil
}

// Migrate applies the embedded PostgreSQL + pgvector schema idempotently inside
// a transaction and verifies foreign key integrity.
func (s *Store) Migrate(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres.Migrate: nil store")
	}
	if ctx == nil {
		ctx = s.ctx
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres.Migrate: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, embeddedSchemaSQL); err != nil {
		return fmt.Errorf("postgres.Migrate: apply schema: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres.Migrate: commit: %w", err)
	}
	return s.VerifyForeignKeys(ctx)
}

// VerifyForeignKeys verifies that all PostgreSQL foreign key constraints in the
// public schema are validated (convalidated=true) and reports any constraint violations.
func (s *Store) VerifyForeignKeys(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres.VerifyForeignKeys: nil store")
	}
	if ctx == nil {
		ctx = s.ctx
	}
	rows, err := s.pool.Query(ctx, `
		SELECT c.conname, conrelid::regclass::text
		FROM pg_constraint c
		JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE c.contype = 'f' AND n.nspname = current_schema() AND NOT c.convalidated`)
	if err != nil {
		return fmt.Errorf("postgres.VerifyForeignKeys: query pg_constraint: %w", err)
	}
	defer rows.Close()

	var invalid []string
	for rows.Next() {
		var name, table string
		if scanErr := rows.Scan(&name, &table); scanErr != nil {
			return fmt.Errorf("postgres.VerifyForeignKeys: scan: %w", scanErr)
		}
		invalid = append(invalid, fmt.Sprintf("%s(%s)", table, name))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("postgres.VerifyForeignKeys: iterate: %w", err)
	}
	if len(invalid) > 0 {
		return fmt.Errorf("postgres: unvalidated foreign key constraints: %s", strings.Join(invalid, ", "))
	}
	return nil
}

// Pool returns the underlying pgxpool.Pool.
func (s *Store) Pool() *pgxpool.Pool {
	if s == nil {
		return nil
	}
	return s.pool
}

// Graph returns a narrow spi.GraphStore view whose Close() is a safe no-op.
func (s *Store) Graph() spi.GraphStore { return &graphPort{Store: s} }

// Vector returns a narrow spi.VectorStore view whose Close() is a safe no-op.
func (s *Store) Vector() spi.VectorStore { return &vectorPort{Store: s} }

// Governance returns a narrow spi.GovernanceStore view whose Close() is a safe no-op.
func (s *Store) Governance() spi.GovernanceStore { return &governancePort{Store: s} }

// Ontology returns a narrow spi.OntologyStore view whose Close() is a safe no-op.
func (s *Store) Ontology() spi.OntologyStore { return &ontologyPort{Store: s} }

type graphPort struct{ *Store }

func (p *graphPort) Close() error { return nil }

type vectorPort struct{ *Store }

func (p *vectorPort) Close() error { return nil }

type governancePort struct{ *Store }

func (p *governancePort) Close() error { return nil }

type ontologyPort struct{ *Store }

func (p *ontologyPort) Close() error { return nil }

// Close closes the underlying PostgreSQL connection pool.
func (s *Store) Close() error {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
	return nil
}
