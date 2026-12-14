package facade_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/mcp/facade"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

func buildOntologyFacadeServer(t *testing.T) (*server.MCPServer, spi.OntologyStore) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "ontology_facade.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	pack, err := ontology.ParsePackYAML([]byte(`
pack_id: facade-domain
version: "1.0.0"
concepts:
  - id: reorg-tip-protection
    name: Reorg Tip Cache Protection
    kind: rule
    definition: Guards tipCache during shallow chain reorgs.
    status: verified
    terms:
      - lang: ko
        value: 재조직 팁캐시 보호
        preferred: true
      - lang: en
        value: reorg tipCache guard
        preferred: true
  - id: txpool-state
    name: TxPool State
    kind: entity
    definition: Holds pending transaction pool state.
    status: verified
    terms:
      - lang: ko
        value: 팁캐시 상태
        preferred: true
assertions:
  - id: as-reorg-verified
    concept_id: reorg-tip-protection
    symbol_id: go:example.com/txpool:(*TxPool).ReorgReset
    predicate: IMPLEMENTED_BY
    confidence: 0.99
    provenance: human_verified
    evidence: Verified shallow reorg guard.
    evidence_id: ev-01
    status: verified
  - id: as-reorg-proposed
    concept_id: reorg-tip-protection
    symbol_id: go:example.com/txpool:(*TxPool).ProposedDecoy
    predicate: IMPLEMENTED_BY
    confidence: 0.91
    provenance: llm_proposed
    evidence: Unverified decoy assertion.
    status: proposed
  - id: as-reorg-rejected
    concept_id: reorg-tip-protection
    symbol_id: go:example.com/txpool:(*TxPool).RejectedDecoy
    predicate: IMPLEMENTED_BY
    confidence: 0.50
    provenance: human_reviewed
    evidence: Rejected assertion.
    status: rejected
`))
	if err != nil {
		t.Fatalf("ParsePackYAML: %v", err)
	}
	if _, err := ontology.MergePackWithOptions(context.Background(), st.Ontology(), pack, ontology.PackLoadOptions{TrustPack: true}); err != nil {
		t.Fatalf("MergePackWithOptions: %v", err)
	}

	srv := server.NewMCPServer("cks-ontology-facade-test", "2.0.0")
	facade.RegisterOntologyTools(srv, st.Ontology(), facade.Options{})
	return srv, st.Ontology()
}

func TestOntologyTools_OptInRegistrationAndAnnotations(t *testing.T) {
	srv, onto := buildOntologyFacadeServer(t)

	if got := len(facade.ToolNames()); got != 7 {
		t.Fatalf("facade.ToolNames() len = %d, want 7 (must remain unchanged)", got)
	}
	if got := facade.OntologyToolNames(); len(got) != 2 {
		t.Fatalf("OntologyToolNames() len = %d, want 2", len(got))
	}
	if got := len(srv.ListTools()); got != 2 {
		t.Fatalf("registered tools = %d, want 2 opt-in ontology tools", got)
	}

	for _, st := range facade.BuildOntologyTools(onto, facade.Options{}) {
		if st.Tool.Annotations.ReadOnlyHint == nil || !*st.Tool.Annotations.ReadOnlyHint {
			t.Fatalf("expected %s ReadOnlyHint=true", st.Tool.Name)
		}
		if st.Tool.Annotations.DestructiveHint == nil || *st.Tool.Annotations.DestructiveHint {
			t.Fatalf("expected %s DestructiveHint=false", st.Tool.Name)
		}
		if st.Tool.Annotations.IdempotentHint == nil || !*st.Tool.Annotations.IdempotentHint {
			t.Fatalf("expected %s IdempotentHint=true", st.Tool.Name)
		}
	}
}

func TestOntologyLookupTool_CKX1AndJSONAndKindFilter(t *testing.T) {
	srv, _ := buildOntologyFacadeServer(t)

	// Missing query returns tool error.
	missingRes := callFacadeTool(t, srv, facade.ToolOntologyLookup, map[string]any{})
	if !missingRes.IsError {
		t.Fatal("expected error for missing query")
	}

	// Default CKX1 output with Korean query.
	ckxRes := callFacadeTool(t, srv, facade.ToolOntologyLookup, map[string]any{
		"query": "재조직 팁캐시 보호 로직",
	})
	if ckxRes.IsError {
		t.Fatalf("ontology_lookup CKX1 error: %+v", ckxRes.Content)
	}
	rawCKX := ckxRes.Content[0].(mcp.TextContent).Text
	doc, err := wire.Decode(rawCKX)
	if err != nil {
		t.Fatalf("wire.Decode(ontology_lookup): %v\nraw:\n%s", err, rawCKX)
	}
	if doc.Header.Tool != facade.ToolOntologyLookup {
		t.Fatalf("CKX1 header tool = %q, want %q", doc.Header.Tool, facade.ToolOntologyLookup)
	}
	if !strings.Contains(rawCKX, "go:example.com/txpool:(*TxPool).ReorgReset") {
		t.Fatalf("CKX1 missing verified anchored symbol:\n%s", rawCKX)
	}
	if strings.Contains(rawCKX, "ProposedDecoy") || strings.Contains(rawCKX, "RejectedDecoy") {
		t.Fatalf("CKX1 leaked unverified/rejected assertion:\n%s", rawCKX)
	}

	// JSON output with kind filter.
	jsonRes := callFacadeTool(t, srv, facade.ToolOntologyLookup, map[string]any{
		"query":  "재조직 팁캐시",
		"kind":   "rule",
		"format": "json",
	})
	if jsonRes.IsError {
		t.Fatalf("ontology_lookup JSON error: %+v", jsonRes.Content)
	}
	var payload facade.OntologyLookupResponse
	if err := json.Unmarshal([]byte(jsonRes.Content[0].(mcp.TextContent).Text), &payload); err != nil {
		t.Fatalf("unmarshal lookup JSON: %v", err)
	}
	if len(payload.Concepts) != 1 || payload.Concepts[0].ConceptID != "reorg-tip-protection" {
		t.Fatalf("unexpected filtered concepts: %+v", payload.Concepts)
	}
	if len(payload.AnchoredSymbolIDs) != 1 || payload.AnchoredSymbolIDs[0] != "go:example.com/txpool:(*TxPool).ReorgReset" {
		t.Fatalf("unexpected anchored symbols: %+v", payload.AnchoredSymbolIDs)
	}
}

func TestOntologyAssertionsTool_QuarantineAndFilters(t *testing.T) {
	srv, _ := buildOntologyFacadeServer(t)

	// Missing both symbol_id and concept_id returns tool error.
	missingRes := callFacadeTool(t, srv, facade.ToolOntologyAssertions, map[string]any{})
	if !missingRes.IsError {
		t.Fatal("expected error when both symbol_id and concept_id are omitted")
	}

	// By concept_id with default include_proposed=false: only verified returned.
	verifiedOnlyRes := callFacadeTool(t, srv, facade.ToolOntologyAssertions, map[string]any{
		"concept_id": "reorg-tip-protection",
		"format":     "json",
	})
	if verifiedOnlyRes.IsError {
		t.Fatalf("ontology_assertions error: %+v", verifiedOnlyRes.Content)
	}
	var verifiedPayload facade.OntologyAssertionsResponse
	if err := json.Unmarshal([]byte(verifiedOnlyRes.Content[0].(mcp.TextContent).Text), &verifiedPayload); err != nil {
		t.Fatalf("unmarshal assertions JSON: %v", err)
	}
	if verifiedPayload.Count != 1 || verifiedPayload.Assertions[0].AssertionID != "as-reorg-verified" {
		t.Fatalf("expected only 1 verified assertion, got %+v", verifiedPayload)
	}

	// With include_proposed=true: verified + proposed returned, rejected still excluded.
	withProposedRes := callFacadeTool(t, srv, facade.ToolOntologyAssertions, map[string]any{
		"concept_id":       "reorg-tip-protection",
		"include_proposed": true,
		"format":           "json",
	})
	if withProposedRes.IsError {
		t.Fatalf("ontology_assertions include_proposed error: %+v", withProposedRes.Content)
	}
	var propPayload facade.OntologyAssertionsResponse
	if err := json.Unmarshal([]byte(withProposedRes.Content[0].(mcp.TextContent).Text), &propPayload); err != nil {
		t.Fatalf("unmarshal assertions include_proposed JSON: %v", err)
	}
	if propPayload.Count != 2 {
		t.Fatalf("expected 2 assertions (verified+proposed), got %+v", propPayload)
	}
	for _, a := range propPayload.Assertions {
		if a.Status == "rejected" {
			t.Fatalf("rejected assertion leaked when include_proposed=true: %+v", a)
		}
	}

	// By symbol_id in CKX1 format.
	symCKX := callFacadeTool(t, srv, facade.ToolOntologyAssertions, map[string]any{
		"symbol_id": "go:example.com/txpool:(*TxPool).ReorgReset",
	})
	if symCKX.IsError {
		t.Fatalf("ontology_assertions CKX1 error: %+v", symCKX.Content)
	}
	raw := symCKX.Content[0].(mcp.TextContent).Text
	doc, err := wire.Decode(raw)
	if err != nil {
		t.Fatalf("wire.Decode(ontology_assertions): %v\nraw:\n%s", err, raw)
	}
	if doc.Header.Tool != facade.ToolOntologyAssertions || !slices.Contains(doc.Sections[0].Fields, "assertion_id") {
		t.Fatalf("unexpected CKX1 document: %+v", doc)
	}
}

type failingOntologyStore struct {
	spi.OntologyStore
	err error
}

func (f failingOntologyStore) ListConcepts(string, int) ([]spi.OntologyConcept, error) {
	return nil, f.err
}

func (f failingOntologyStore) ListAssertionsForSymbol(string) ([]spi.OntologyAssertion, error) {
	return nil, f.err
}

func TestOntologyTools_ErrorRedaction(t *testing.T) {
	errStore := failingOntologyStore{
		err: errors.New("open /Users/secret-admin/private/graph_v2.db: SQLITE_CORRUPT Bearer tok_abc123"),
	}
	srv := server.NewMCPServer("cks-ontology-redact-test", "2.0.0")
	facade.RegisterOntologyTools(srv, errStore, facade.Options{})

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{tool: facade.ToolOntologyLookup, args: map[string]any{"query": "tipCache"}},
		{tool: facade.ToolOntologyAssertions, args: map[string]any{"symbol_id": "go:x:Y"}},
	} {
		res := callFacadeTool(t, srv, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("%s: expected IsError", tc.tool)
		}
		msg := res.Content[0].(mcp.TextContent).Text
		if strings.Contains(msg, "/Users/secret-admin") || strings.Contains(msg, "SQLITE_CORRUPT") || strings.Contains(msg, "tok_abc123") {
			t.Fatalf("%s leaked unredacted path/sqlite/token in error: %q", tc.tool, msg)
		}
	}
}
