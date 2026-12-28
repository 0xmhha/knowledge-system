package postgres_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/adapters/postgres"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
)

func TestValidateDSN(t *testing.T) {
	valid := []string{
		"postgres://user:pass@localhost:5432/cks_test?sslmode=disable",
		"postgresql://localhost/cks?sslmode=require",
		"host=127.0.0.1 port=5432 user=cks dbname=cks_db sslmode=disable",
	}
	for _, dsn := range valid {
		if err := postgres.ValidateDSN(dsn); err != nil {
			t.Fatalf("ValidateDSN(%q) unexpectedly failed: %v", dsn, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"mysql://user:pass@localhost:3306/db",
		"sqlite:///tmp/test.db",
		"postgres:///missing_host",
		"postgres://localhost/",
		"postgres://localhost/db\ninjected",
		"host=localhost", // missing dbname
		"dbname=only",    // missing host
		"malformed_token",
	}
	for _, dsn := range invalid {
		if err := postgres.ValidateDSN(dsn); !errors.Is(err, postgres.ErrInvalidDSN) {
			t.Fatalf("ValidateDSN(%q) = %v, want ErrInvalidDSN", dsn, err)
		}
	}
}

func TestOpen_InvalidDSN(t *testing.T) {
	if _, err := postgres.Open(context.Background(), "sqlite:///tmp/bad.db"); !errors.Is(err, postgres.ErrInvalidDSN) {
		t.Fatalf("Open(invalid DSN) = %v, want ErrInvalidDSN", err)
	}
}

func TestEmbeddedSchemaSQL(t *testing.T) {
	ddl := postgres.EmbeddedSchema()
	if strings.TrimSpace(ddl) == "" {
		t.Fatal("EmbeddedSchema() is empty")
	}
	required := []string{
		"CREATE EXTENSION IF NOT EXISTS vector;",
		"CREATE TABLE IF NOT EXISTS view_generations",
		"CREATE TABLE IF NOT EXISTS file_blobs",
		"CREATE TABLE IF NOT EXISTS symbols",
		"CREATE TABLE IF NOT EXISTS edges",
		"CREATE TABLE IF NOT EXISTS vector_chunks",
		"vec_pg           vector",
		"CREATE TABLE IF NOT EXISTS chunk_symbol_links",
		"CREATE TABLE IF NOT EXISTS pending_decisions",
		"CREATE TABLE IF NOT EXISTS decision_audit_log",
		"trg_decision_audit_no_mutate",
		"CREATE TABLE IF NOT EXISTS ontology_concepts",
		"CREATE TABLE IF NOT EXISTS ontology_terms",
		"CREATE TABLE IF NOT EXISTS ontology_assertions",
	}
	for _, needle := range required {
		if !strings.Contains(ddl, needle) {
			t.Fatalf("embedded schema.sql missing %q", needle)
		}
	}
}

func TestPortInterfacesCompileAndZeroClose(t *testing.T) {
	var s *postgres.Store
	var _ spi.GraphStore = s
	var _ spi.VectorStore = s
	var _ spi.GovernanceStore = s
	var _ spi.OntologyStore = s
	var _ interface {
		GetAssertion(string) (spi.OntologyAssertion, bool, error)
	} = s
	if err := s.Close(); err != nil {
		t.Fatalf("nil Store.Close() = %v", err)
	}
}

func TestStore_ContractSuite_Postgres_TS04(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("CKS_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("CKS_TEST_POSTGRES_DSN not set; skipping live PostgreSQL contract suite")
	}

	newPGStore := func(t *testing.T) storetest.StoreBundle {
		t.Helper()
		ctx := context.Background()
		st, err := postgres.Open(ctx, dsn)
		if err != nil {
			t.Fatalf("postgres.Open: %v", err)
		}
		if err := st.Migrate(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("postgres.Migrate: %v", err)
		}
		if err := st.VerifyForeignKeys(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("postgres.VerifyForeignKeys: %v", err)
		}
		return storetest.StoreBundle{
			Graph:      st.Graph(),
			Vector:     st.Vector(),
			Governance: st.Governance(),
			Ontology:   st.Ontology(),
			Close:      st.Close,
		}
	}

	storetest.RunContractSuite(t, newPGStore)
	storetest.RunBuildPortContract(t, newPGStore)
	t.Run("ConcurrentAuditChain", func(t *testing.T) {
		storetest.RunConcurrentAuditChainContract(t, newPGStore)
	})
}
