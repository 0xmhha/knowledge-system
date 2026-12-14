// Package ontologycli implements `cks ontology`: domain ontology pack
// verification, SQLite loading/merging, inspection, and multilingual query
// resolution.
package ontologycli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/pkg/ontology"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// NewCmd builds the `cks ontology` command tree with load, list, resolve, and
// verify subcommands.
func NewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ontology",
		Short: "Verify, load, list, and resolve domain ontology packs",
	}
	cmd.AddCommand(
		newLoadCmd(),
		newListCmd(),
		newResolveCmd(),
		newVerifyCmd(),
	)
	return cmd
}

func newLoadCmd() *cobra.Command {
	var (
		dbPath    string
		packPath  string
		trustPack bool
		jsonOut   bool
	)
	cmd := &cobra.Command{
		Use:   "load",
		Short: "Validate and merge a YAML domain ontology pack into a CKS SQLite database",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			db := strings.TrimSpace(dbPath)
			packFile := strings.TrimSpace(packPath)
			if db == "" {
				return errors.New("--db is required")
			}
			if packFile == "" {
				return errors.New("--pack is required")
			}

			// Validate offline before opening or creating the database (fail-closed).
			pack, err := ontology.LoadPackFile(packFile)
			if err != nil {
				return err
			}

			st, err := sqlite.Open(db)
			if err != nil {
				return fmt.Errorf("open sqlite db: %w", err)
			}
			defer func() { _ = st.Close() }()
			if err := st.Migrate(); err != nil {
				return fmt.Errorf("migrate sqlite db: %w", err)
			}

			rep, err := ontology.MergePackWithOptions(c.Context(), st.Ontology(), pack, ontology.PackLoadOptions{
				TrustPack: trustPack,
			})
			if err != nil {
				return err
			}

			if jsonOut {
				return writeJSON(c, rep)
			}
			_, err = fmt.Fprintf(c.OutOrStdout(),
				"loaded ontology pack %s@%s (core_seeded=%d, concepts=%d, terms=%d, requirements=%d, evidence=%d, assertions=%d, trust_pack=%t, downgraded_verified=%d, skipped_verified=%d)\n",
				rep.PackID, rep.Version, rep.CoreConceptsSeeded,
				rep.ConceptsUpserted, rep.TermsUpserted, rep.RequirementsUpserted,
				rep.EvidenceUpserted, rep.AssertionsUpserted,
				rep.TrustPack, rep.DowngradedVerified, rep.SkippedVerified,
			)
			if err != nil {
				return err
			}
			for _, w := range rep.Warnings {
				if _, wErr := fmt.Fprintf(c.ErrOrStderr(), "warning: %s\n", w); wErr != nil {
					return wErr
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified CKS SQLite database")
	cmd.Flags().StringVar(&packPath, "pack", "", "path to YAML domain ontology pack")
	cmd.Flags().BoolVar(&trustPack, "trust-pack", false, "allow status: verified entries in the pack to be stored as verified (default false downgrades them to proposed)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON output")
	return cmd
}

func newListCmd() *cobra.Command {
	var (
		dbPath  string
		kind    string
		status  string
		limit   int
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List ontology concepts and assertions stored in a CKS SQLite database",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			st, err := openReadOnlyStore(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			if limit <= 0 {
				limit = 500
			}
			onto := st.Ontology()
			concepts, err := onto.ListConcepts(kind, limit)
			if err != nil {
				return err
			}
			assertions, err := onto.ListAssertions(status, limit)
			if err != nil {
				return err
			}
			if concepts == nil {
				concepts = []spi.OntologyConcept{}
			}
			if assertions == nil {
				assertions = []spi.OntologyAssertion{}
			}

			if jsonOut {
				return writeJSON(c, map[string]any{
					"kind":            kind,
					"status":          status,
					"concept_count":   len(concepts),
					"assertion_count": len(assertions),
					"concepts":        concepts,
					"assertions":      assertions,
				})
			}

			out := c.OutOrStdout()
			if _, err := fmt.Fprintf(out, "CONCEPTS (%d)\n", len(concepts)); err != nil {
				return err
			}
			for _, cp := range concepts {
				if _, err := fmt.Fprintf(out, "  %-24s kind=%-10s status=%-10s pack=%s\n", cp.ConceptID, cp.Kind, cp.Status, cp.PackID); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(out, "ASSERTIONS (%d)\n", len(assertions)); err != nil {
				return err
			}
			for _, as := range assertions {
				target := as.SymbolID
				if target == "" {
					target = as.ObjectID
				}
				if _, err := fmt.Fprintf(out, "  %-24s concept=%-20s pred=%-15s status=%-10s target=%s\n",
					as.AssertionID, as.ConceptID, as.Predicate, as.Status, target); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified CKS SQLite database")
	cmd.Flags().StringVar(&kind, "kind", "", "optional concept kind filter (entity|artifact|process|rule)")
	cmd.Flags().StringVar(&status, "status", "all", "optional assertion status filter (proposed|verified|rejected|all)")
	cmd.Flags().IntVar(&limit, "limit", 500, "maximum concepts and assertions to return")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON output")
	return cmd
}

func newResolveCmd() *cobra.Command {
	var (
		dbPath  string
		query   string
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "resolve",
		Short: "Expand a multilingual domain query to matched concepts and verified anchored symbols",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			q := strings.TrimSpace(query)
			if q == "" {
				return errors.New("--query is required")
			}
			st, err := openReadOnlyStore(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			res := ontology.NewResolver(st.Ontology())
			exp, err := res.Expand(c.Context(), q)
			if err != nil {
				return err
			}

			if jsonOut {
				return writeJSON(c, exp)
			}

			out := c.OutOrStdout()
			if _, err := fmt.Fprintf(out, "QUERY: %s (normalized=%q, concepts=%d, symbols=%d, duration=%v)\n",
				exp.Query, exp.NormalizedQuery, len(exp.Concepts), len(exp.AnchoredSymbolIDs), exp.Duration); err != nil {
				return err
			}
			for _, cp := range exp.Concepts {
				if _, err := fmt.Fprintf(out, "  CONCEPT %s [%s] (%s)\n", cp.ConceptID, cp.Kind, cp.Name); err != nil {
					return err
				}
			}
			for _, mt := range exp.MatchedTerms {
				if _, err := fmt.Fprintf(out, "  TERM    %s:%s -> %s (%s score=%.2f)\n", mt.Lang, mt.Value, mt.ConceptID, mt.MatchKind, mt.Score); err != nil {
					return err
				}
			}
			for _, sym := range exp.AnchoredSymbolIDs {
				if _, err := fmt.Fprintf(out, "  SYMBOL  %s\n", sym); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified CKS SQLite database")
	cmd.Flags().StringVar(&query, "query", "", "multilingual domain query to resolve")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON output")
	return cmd
}

func newVerifyCmd() *cobra.Command {
	var (
		packPath string
		jsonOut  bool
	)
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Validate a YAML domain ontology pack offline against Core 20 immutability and CISO sanitizer gates",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			packFile := strings.TrimSpace(packPath)
			if packFile == "" {
				return errors.New("--pack is required")
			}

			pack, err := ontology.LoadPackFile(packFile)
			if err != nil {
				return err
			}

			termCount := 0
			for _, cp := range pack.Concepts {
				termCount += len(cp.Terms)
			}

			summary := map[string]any{
				"valid":        true,
				"pack_id":      pack.PackID,
				"version":      pack.Version,
				"concepts":     len(pack.Concepts),
				"terms":        termCount,
				"requirements": len(pack.Requirements),
				"evidence":     len(pack.EvidenceSpans),
				"assertions":   len(pack.Assertions),
			}
			if jsonOut {
				return writeJSON(c, summary)
			}
			_, err = fmt.Fprintf(c.OutOrStdout(),
				"verified ontology pack %s@%s (concepts=%d, terms=%d, requirements=%d, evidence=%d, assertions=%d)\n",
				pack.PackID, pack.Version, len(pack.Concepts), termCount,
				len(pack.Requirements), len(pack.EvidenceSpans), len(pack.Assertions),
			)
			return err
		},
	}
	cmd.Flags().StringVar(&packPath, "pack", "", "path to YAML domain ontology pack")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON output")
	return cmd
}

func openReadOnlyStore(dbPath string) (*sqlite.Store, error) {
	db := strings.TrimSpace(dbPath)
	if db == "" {
		return nil, errors.New("--db is required")
	}
	info, err := os.Stat(db)
	if err != nil {
		return nil, fmt.Errorf("stat sqlite db %q: %w", db, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("sqlite db %q is a directory", db)
	}
	st, err := sqlite.OpenImmutableReadOnly(db)
	if err != nil {
		return nil, fmt.Errorf("open read-only sqlite db: %w", err)
	}
	return st, nil
}

func writeJSON(c *cobra.Command, v any) error {
	enc := json.NewEncoder(c.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
