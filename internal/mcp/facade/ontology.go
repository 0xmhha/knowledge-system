package facade

import (
	"context"
	"fmt"
	"strings"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/wire"
)

// Opt-in read-only ontology MCP tool names.
// These tools are registered ONLY when RegisterOntologyTools is explicitly
// invoked (never included in the 7-tool compact read-only facade BuildTools).
const (
	ToolOntologyLookup     = "ontology_lookup"
	ToolOntologyAssertions = "ontology_assertions"
)

const defaultOntologyAssertionsLimit = 10000

// OntologyToolNames returns the 2 opt-in read-only ontology tool names
// registered by RegisterOntologyTools.
func OntologyToolNames() []string {
	return []string{
		ToolOntologyLookup,
		ToolOntologyAssertions,
	}
}

// OntologyLookupResponse is the structured JSON payload returned by ontology_lookup.
type OntologyLookupResponse struct {
	Query              string                  `json:"query"`
	NormalizedQuery    string                  `json:"normalized_query"`
	KindFilter         string                  `json:"kind_filter,omitempty"`
	MatchedTerms       []ontology.MatchedTerm  `json:"matched_terms"`
	Concepts           []spi.OntologyConcept   `json:"concepts"`
	AnchoredSymbolIDs  []string                `json:"anchored_symbol_ids"`
	VerifiedAssertions []spi.OntologyAssertion `json:"verified_assertions"`
}

// OntologyAssertionsResponse is the structured JSON payload returned by ontology_assertions.
type OntologyAssertionsResponse struct {
	SymbolID        string                  `json:"symbol_id,omitempty"`
	ConceptID       string                  `json:"concept_id,omitempty"`
	IncludeProposed bool                    `json:"include_proposed"`
	Count           int                     `json:"count"`
	Assertions      []spi.OntologyAssertion `json:"assertions"`
}

// RegisterOntologyTools attaches the 2 opt-in read-only ontology tools
// (ontology_lookup, ontology_assertions) to srv backed by store.
func RegisterOntologyTools(srv *server.MCPServer, store spi.OntologyStore, opts Options) {
	if srv == nil || store == nil {
		return
	}
	for _, st := range BuildOntologyTools(store, opts) {
		srv.AddTool(st.Tool, st.Handler)
	}
}

// BuildOntologyTools constructs the 2 opt-in read-only ontology ServerTool definitions.
func BuildOntologyTools(store spi.OntologyStore, opts Options) []server.ServerTool {
	mode := opts.Mode.Normalized()
	defFormat := strings.ToLower(strings.TrimSpace(opts.DefaultFormat))
	if defFormat == "" {
		defFormat = "ckx1"
	}

	var resolver *ontology.Resolver
	if store != nil {
		resolver = ontology.NewResolver(store)
	}

	roOpts := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	}

	lookupTool := mcp.NewTool(ToolOntologyLookup, append([]mcp.ToolOption{
		mcp.WithDescription("Expand a multilingual domain query to matching ontology concepts, terms, and verified anchored symbol IDs."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Domain query or multilingual term")),
		mcp.WithString("kind", mcp.Description("Optional concept kind filter: entity|artifact|process|rule")),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	assertionsTool := mcp.NewTool(ToolOntologyAssertions, append([]mcp.ToolOption{
		mcp.WithDescription("List evidence-backed ontology assertions for a symbol_id or concept_id (verified only by default)."),
		mcp.WithString("symbol_id", mcp.Description("Canonical code symbol ID")),
		mcp.WithString("concept_id", mcp.Description("Ontology concept ID")),
		mcp.WithBoolean("include_proposed", mcp.Description("Include unverified proposed assertions (default false)")),
		mcp.WithString("format", mcp.Description("ckx1|json")),
	}, roOpts...)...)

	return []server.ServerTool{
		{
			Tool: lookupTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if resolver == nil {
					return mcp.NewToolResultError(ToolOntologyLookup + ": ontology store is not initialized"), nil
				}
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolOntologyLookup, err), nil
				}
				q, errRes := validateTextArg(ToolOntologyLookup, "query", req.GetString("query", ""), true, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				kindRaw, errRes := validateTextArg(ToolOntologyLookup, "kind", req.GetString("kind", ""), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolOntologyLookup, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				kind := strings.ToLower(kindRaw)

				exp, err := resolver.Expand(ctx, q)
				if err != nil {
					return toolErrorResult(ToolOntologyLookup, err), nil
				}

				resp := filterLookupResponse(exp, kind)
				ckx1 := encodeOntologyLookupCKX1(mode.String(), resp)
				return formatResult(format, ckx1, resp), nil
			},
		},
		{
			Tool: assertionsTool,
			Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if store == nil {
					return mcp.NewToolResultError(ToolOntologyAssertions + ": ontology store is not initialized"), nil
				}
				ctx, cancel := withToolContext(ctx)
				defer cancel()
				if err := ctx.Err(); err != nil {
					return toolErrorResult(ToolOntologyAssertions, err), nil
				}
				symbolID, errRes := validateTextArg(ToolOntologyAssertions, "symbol_id", req.GetString("symbol_id", ""), false, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				conceptID, errRes := validateTextArg(ToolOntologyAssertions, "concept_id", req.GetString("concept_id", ""), false, maxQueryBytes)
				if errRes != nil {
					return errRes, nil
				}
				format, errRes := validateTextArg(ToolOntologyAssertions, "format", req.GetString("format", defFormat), false, maxShortArgBytes)
				if errRes != nil {
					return errRes, nil
				}
				if symbolID == "" && conceptID == "" {
					return mcp.NewToolResultError(ToolOntologyAssertions + ": symbol_id or concept_id is required"), nil
				}
				includeProposed := req.GetBool("include_proposed", false)

				var (
					raw []spi.OntologyAssertion
					err error
				)
				if symbolID != "" {
					raw, err = store.ListAssertionsForSymbol(symbolID)
				} else {
					raw, err = store.ListAssertions("", defaultOntologyAssertionsLimit)
				}
				if err != nil {
					return toolErrorResult(ToolOntologyAssertions, err), nil
				}

				filtered := filterAssertions(raw, conceptID, includeProposed)
				resp := OntologyAssertionsResponse{
					SymbolID:        symbolID,
					ConceptID:       conceptID,
					IncludeProposed: includeProposed,
					Count:           len(filtered),
					Assertions:      filtered,
				}
				ckx1 := encodeOntologyAssertionsCKX1(mode.String(), resp)
				return formatResult(format, ckx1, resp), nil
			},
		},
	}
}

func filterLookupResponse(exp ontology.Expansion, kind string) OntologyLookupResponse {
	concepts := exp.Concepts
	matchedTerms := exp.MatchedTerms
	verifiedAssertions := exp.VerifiedAssertions
	anchoredSymbols := exp.AnchoredSymbolIDs

	if kind != "" && kind != "all" && kind != "*" {
		allowedConcepts := make(map[string]struct{})
		filteredConcepts := make([]spi.OntologyConcept, 0, len(concepts))
		for _, c := range concepts {
			if strings.EqualFold(strings.TrimSpace(c.Kind), kind) {
				filteredConcepts = append(filteredConcepts, c)
				allowedConcepts[c.ConceptID] = struct{}{}
			}
		}
		concepts = filteredConcepts

		filteredTerms := make([]ontology.MatchedTerm, 0, len(matchedTerms))
		for _, mt := range matchedTerms {
			if _, ok := allowedConcepts[mt.ConceptID]; ok {
				filteredTerms = append(filteredTerms, mt)
			}
		}
		matchedTerms = filteredTerms

		filteredAssertions := make([]spi.OntologyAssertion, 0, len(verifiedAssertions))
		seenSym := make(map[string]struct{})
		filteredSymbols := make([]string, 0, len(anchoredSymbols))
		for _, a := range verifiedAssertions {
			if _, ok := allowedConcepts[a.ConceptID]; !ok {
				continue
			}
			filteredAssertions = append(filteredAssertions, a)
			sym := strings.TrimSpace(a.SymbolID)
			if sym == "" {
				sym = strings.TrimSpace(a.ObjectID)
			}
			if sym != "" {
				if _, dup := seenSym[sym]; !dup {
					seenSym[sym] = struct{}{}
					filteredSymbols = append(filteredSymbols, sym)
				}
			}
		}
		verifiedAssertions = filteredAssertions
		anchoredSymbols = filteredSymbols
	}

	if matchedTerms == nil {
		matchedTerms = []ontology.MatchedTerm{}
	}
	if concepts == nil {
		concepts = []spi.OntologyConcept{}
	}
	if anchoredSymbols == nil {
		anchoredSymbols = []string{}
	}
	if verifiedAssertions == nil {
		verifiedAssertions = []spi.OntologyAssertion{}
	}

	return OntologyLookupResponse{
		Query:              exp.Query,
		NormalizedQuery:    exp.NormalizedQuery,
		KindFilter:         kind,
		MatchedTerms:       matchedTerms,
		Concepts:           concepts,
		AnchoredSymbolIDs:  anchoredSymbols,
		VerifiedAssertions: verifiedAssertions,
	}
}

func filterAssertions(raw []spi.OntologyAssertion, conceptID string, includeProposed bool) []spi.OntologyAssertion {
	out := make([]spi.OntologyAssertion, 0, len(raw))
	for _, a := range raw {
		if conceptID != "" && a.ConceptID != conceptID {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(a.Status))
		if !includeProposed {
			if st != string(ontology.StatusVerified) {
				continue
			}
		} else if st != string(ontology.StatusVerified) && st != string(ontology.StatusProposed) && st != "pending" {
			continue
		}
		out = append(out, a)
	}
	return out
}

func encodeOntologyLookupCKX1(mode string, resp OntologyLookupResponse) string {
	doc := wire.Document{
		Header: wire.Header{
			Tool: ToolOntologyLookup,
			Mode: mode,
		},
	}

	if len(resp.Concepts) > 0 {
		termsByConcept := make(map[string][]string)
		for _, mt := range resp.MatchedTerms {
			termsByConcept[mt.ConceptID] = append(termsByConcept[mt.ConceptID], fmt.Sprintf("%s:%s", mt.Lang, mt.Value))
		}
		rows := make([][]string, 0, len(resp.Concepts))
		for _, c := range resp.Concepts {
			rows = append(rows, []string{
				c.ConceptID,
				c.Kind,
				c.Status,
				c.Name,
				strings.Join(termsByConcept[c.ConceptID], ", "),
			})
		}
		doc.Sections = append(doc.Sections, wire.Section{
			Name:   "concepts",
			Fields: []string{"concept_id", "kind", "status", "name", "matched_terms"},
			Rows:   rows,
		})
	}

	if len(resp.VerifiedAssertions) > 0 {
		rows := make([][]string, 0, len(resp.VerifiedAssertions))
		for _, a := range resp.VerifiedAssertions {
			target := a.SymbolID
			if target == "" {
				target = a.ObjectID
			}
			rows = append(rows, []string{
				a.AssertionID,
				a.ConceptID,
				a.Predicate,
				target,
				fmt.Sprintf("%.2f", a.Confidence),
				a.Evidence,
			})
		}
		doc.Sections = append(doc.Sections, wire.Section{
			Name:   "anchored_assertions",
			Fields: []string{"assertion_id", "concept_id", "predicate", "symbol_id", "confidence", "evidence"},
			Rows:   rows,
		})
	}

	if len(resp.Concepts) == 0 && len(resp.VerifiedAssertions) == 0 {
		doc.Unknowns = []string{"no verified ontology matches for query"}
	}
	return wire.Encode(doc)
}

func encodeOntologyAssertionsCKX1(mode string, resp OntologyAssertionsResponse) string {
	doc := wire.Document{
		Header: wire.Header{
			Tool: ToolOntologyAssertions,
			Mode: mode,
		},
	}

	if len(resp.Assertions) > 0 {
		rows := make([][]string, 0, len(resp.Assertions))
		for _, a := range resp.Assertions {
			target := a.SymbolID
			if target == "" {
				target = a.ObjectID
			}
			rows = append(rows, []string{
				a.AssertionID,
				a.ConceptID,
				a.Predicate,
				target,
				a.Status,
				fmt.Sprintf("%.2f", a.Confidence),
				a.EvidenceID,
				a.Evidence,
			})
		}
		doc.Sections = append(doc.Sections, wire.Section{
			Name:   "assertions",
			Fields: []string{"assertion_id", "concept_id", "predicate", "symbol_id", "status", "confidence", "evidence_id", "evidence"},
			Rows:   rows,
		})
	} else {
		doc.Unknowns = []string{"no matching ontology assertions"}
	}
	return wire.Encode(doc)
}
