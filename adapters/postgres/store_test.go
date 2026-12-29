package postgres_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/adapters/postgres"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
	"github.com/0xmhha/knowledge-system/pkg/vector"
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

func TestGraphAndVectorEngines_Postgres_E2E(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("CKS_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("CKS_TEST_POSTGRES_DSN not set; skipping live PostgreSQL engine E2E")
	}

	ctx := context.Background()
	st, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("postgres.Migrate: %v", err)
	}

	vg, err := st.BeginViewGen(0, "pg-e2e-sha", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	src := "package pgdemo\n\nfunc DispatchJob(id string) error {\n\treturn executeJob(id)\n}\n\nfunc executeJob(id string) error {\n\treturn nil\n}\n"
	fid := identity.FileID(vg, "pgdemo/service.go")
	if err := st.InsertFileBlobs([]model.FileBlob{{
		FileID: fid, ViewGen: vg, FilePath: "pgdemo/service.go", Language: "go",
		Layer: model.LayerProduction, SHA256: "sha-pg-service", ByteLen: len(src), LineCount: 9,
		Content: []byte(src),
	}}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	dispatchID := "go:example.com/pgdemo:DispatchJob"
	execID := "go:example.com/pgdemo:executeJob"
	dispatchPK := identity.SymPK(dispatchID)
	execPK := identity.SymPK(execID)
	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK: dispatchPK, ViewGen: vg, SymbolID: dispatchID, Language: "go",
			Kind: "function", LangKind: "func", Name: "DispatchJob", SimpleName: "DispatchJob",
			QualifiedName: "pgdemo.DispatchJob", FileID: fid, FilePath: "pgdemo/service.go",
			StartLine: 3, EndLine: 5, Layer: model.LayerProduction, ConfigMask: 1,
			Signature: "func DispatchJob(id string) error", SearchTokens: "dispatch job execute",
			Provenance: model.TierCompilerVerified, IsReachable: true,
		},
		{
			SymPK: execPK, ViewGen: vg, SymbolID: execID, Language: "go",
			Kind: "function", LangKind: "func", Name: "executeJob", SimpleName: "executeJob",
			QualifiedName: "pgdemo.executeJob", FileID: fid, FilePath: "pgdemo/service.go",
			StartLine: 7, EndLine: 9, Layer: model.LayerProduction, ConfigMask: 1,
			Signature: "func executeJob(id string) error", SearchTokens: "execute job",
			Provenance: model.TierCompilerVerified, IsReachable: true,
		},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.InsertEdges([]model.Edge{{
		ViewGen: vg, SrcPK: dispatchPK, DstPK: execPK, KindID: model.EdgeCalls,
		Line: 4, Count: 1, Provenance: model.TierCompilerVerified, ConfigMask: 1,
	}}); err != nil {
		t.Fatalf("InsertEdges: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	gq := graph.NewQuerier(st.Graph())
	exact, err := gq.LocateExact(ctx, "DispatchJob", 5)
	if err != nil || len(exact) == 0 || exact[0].SymbolID != dispatchID {
		t.Fatalf("postgres LocateExact = (%+v, %v), want %s", exact, err, dispatchID)
	}
	flow, err := gq.Flow(ctx, dispatchID, execID, 3)
	if err != nil || !flow.Found || len(flow.Symbols) != 2 {
		t.Fatalf("postgres Flow = (%+v, %v), want 2-node path", flow, err)
	}

	vb, err := vector.NewBuilder(
		vector.WithVectorStore(st.Vector()),
		vector.WithGraphReader(st.Graph()),
		vector.WithEmbedder(vector.NewLocalHashEmbedder(128)),
		vector.WithChunker(vector.NewDefaultGraphChunker()),
	)
	if err != nil {
		t.Fatalf("vector.NewBuilder: %v", err)
	}
	vRep, err := vb.ProjectFromGraph(ctx, vg)
	if err != nil || vRep.ChunksWritten < 2 {
		t.Fatalf("postgres ProjectFromGraph = (%+v, %v), want >=2 chunks", vRep, err)
	}
	hits, err := vb.SearchHybrid(ctx, "DispatchJob", vector.SearchOptions{TopK: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("postgres SearchHybrid = (%d hits, %v), want >=1 hit", len(hits), err)
	}
}
