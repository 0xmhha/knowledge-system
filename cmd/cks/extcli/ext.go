// Package extcli implements `cks ext`: running and bridging CKS-EXT-1
// out-of-process knowledge extensions over stdio JSON-RPC 2.0 with strict
// read-only / quarantine-only proposal boundaries.
package extcli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/ext/rpcplugin"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

const (
	maxBundleSymbols      = 256
	maxBundleDocSummaries = 128
	maxBundleCommits      = 50
)

// NewCmd builds the `cks ext` command tree with bridge and run subcommands.
func NewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ext",
		Short: "Run and bridge CKS-EXT-1 out-of-process knowledge extensions",
	}
	cmd.AddCommand(
		newBridgeCmd(),
		newRunCmd(),
	)
	return cmd
}

func newBridgeCmd() *cobra.Command {
	var (
		dbPath       string
		allowPropose bool
	)
	cmd := &cobra.Command{
		Use:   "bridge",
		Short: "Serve a CKS-EXT-1 stdio JSON-RPC 2.0 host bridge over a unified CKS SQLite database",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			db, err := validateDBFile(dbPath)
			if err != nil {
				return err
			}

			var (
				st   *sqlite.Store
				sink ext.ProposalSink
			)
			if allowPropose {
				st, err = sqlite.Open(db)
				if err != nil {
					return fmt.Errorf("open sqlite db: %w", err)
				}
				if merr := st.Migrate(); merr != nil {
					_ = st.Close()
					return fmt.Errorf("migrate sqlite db: %w", merr)
				}
				sink = ext.NewQuarantineProposalSink(st.Governance(), st.Ontology(), sanitizer.Default())
			} else {
				st, err = sqlite.OpenImmutableReadOnly(db)
				if err != nil {
					return fmt.Errorf("open read-only sqlite db: %w", err)
				}
				sink = readOnlyProposalSink{}
			}
			defer func() { _ = st.Close() }()

			backend := rpcplugin.HostBackend{
				Graph:          st.Graph(),
				Vector:         st.Vector(),
				Governance:     st.Governance(),
				Ontology:       st.Ontology(),
				Sink:           sink,
				StatusProvider: buildStatusProvider(st),
			}
			srv := rpcplugin.NewHostServer(backend, rpcplugin.HostOptions{})
			return srv.ServeStdio(c.Context(), c.InOrStdin(), c.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified CKS SQLite database (required)")
	cmd.Flags().BoolVar(&allowPropose, "allow-propose", false, "allow quarantined proposal submission (opens DB read-write)")
	return cmd
}

func newRunCmd() *cobra.Command {
	var (
		dbPath     string
		pluginPath string
		pluginArgs []string
		jsonOut    bool
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Execute an external CKS-EXT-1 extractor plugin and quarantine all returned proposals",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			db, err := validateDBFile(dbPath)
			if err != nil {
				return err
			}
			plugin := strings.TrimSpace(pluginPath)
			if plugin == "" {
				return errors.New("--plugin is required")
			}

			st, err := sqlite.Open(db)
			if err != nil {
				return fmt.Errorf("open sqlite db: %w", err)
			}
			defer func() { _ = st.Close() }()
			if err := st.Migrate(); err != nil {
				return fmt.Errorf("migrate sqlite db: %w", err)
			}

			sink := ext.NewQuarantineProposalSink(st.Governance(), st.Ontology(), sanitizer.Default())
			bundle, err := buildEvidenceBundle(c.Context(), st)
			if err != nil {
				return fmt.Errorf("build evidence bundle: %w", err)
			}

			procPlugin, err := rpcplugin.StartProcessPlugin(c.Context(), rpcplugin.ProcessPluginConfig{
				Binary: plugin,
				Args:   pluginArgs,
				HostBackend: &rpcplugin.HostBackend{
					Graph:          st.Graph(),
					Vector:         st.Vector(),
					Governance:     st.Governance(),
					Ontology:       st.Ontology(),
					Sink:           sink,
					StatusProvider: buildStatusProvider(st),
				},
			})
			if err != nil {
				return err
			}
			defer func() { _ = procPlugin.Close() }()

			receipts, runErr := rpcplugin.RunExtractorWithQuarantine(c.Context(), procPlugin, bundle, sink)
			if runErr != nil && !isOnlyPolicyProposalErrors(runErr) {
				return runErr
			}

			manifest := procPlugin.Manifest()
			summary := summarizeRun(manifest.Name, manifest.Version, bundle.ViewGen, receipts)
			if jsonOut {
				return writeJSON(c, summary)
			}
			out := c.OutOrStdout()
			if _, err := fmt.Fprintf(out,
				"plugin %s@%s view_gen=%d total=%d pending=%d quarantined=%d rejected=%d\n",
				summary.Plugin, summary.Version, summary.ViewGen,
				summary.Total, summary.Pending, summary.Quarantined, summary.Rejected,
			); err != nil {
				return err
			}
			for _, r := range summary.Receipts {
				if _, err := fmt.Fprintf(out, "  %-24s status=%-21s active=%t\n", r.ProposalID, r.Status, r.ActiveInRetrieval); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to unified CKS SQLite database (required)")
	cmd.Flags().StringVar(&pluginPath, "plugin", "", "path to external CKS-EXT-1 plugin binary (required)")
	cmd.Flags().StringSliceVar(&pluginArgs, "arg", nil, "additional argument(s) passed to the plugin binary")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit structured JSON summary of proposal receipts")
	return cmd
}

type runSummary struct {
	Plugin      string                `json:"plugin"`
	Version     string                `json:"version"`
	ViewGen     int64                 `json:"view_gen"`
	Total       int                   `json:"total"`
	Pending     int                   `json:"pending"`
	Quarantined int                   `json:"quarantined"`
	Rejected    int                   `json:"rejected"`
	Receipts    []ext.ProposalReceipt `json:"receipts"`
}

func summarizeRun(name, version string, viewGen int64, receipts []ext.ProposalReceipt) runSummary {
	if receipts == nil {
		receipts = []ext.ProposalReceipt{}
	}
	summary := runSummary{
		Plugin:   name,
		Version:  version,
		ViewGen:  viewGen,
		Total:    len(receipts),
		Receipts: receipts,
	}
	for _, r := range receipts {
		switch r.Status {
		case "pending":
			summary.Pending++
		case "quarantined_untrusted":
			summary.Quarantined++
		case "rejected":
			summary.Rejected++
		}
	}
	return summary
}

type readOnlyProposalSink struct{}

func (readOnlyProposalSink) Submit(_ context.Context, _ string, _ ext.KnowledgeProposal) (ext.ProposalReceipt, error) {
	return ext.ProposalReceipt{
		Status:            "rejected",
		ActiveInRetrieval: false,
		Warnings:          []string{"read_only_bridge"},
	}, fmt.Errorf("%w: bridge is running in read-only mode (pass --allow-propose to enable)", ext.ErrProposalRejected)
}

func buildStatusProvider(st *sqlite.Store) func(context.Context) (rpcplugin.StatusSnapshot, error) {
	return func(ctx context.Context) (rpcplugin.StatusSnapshot, error) {
		var snap rpcplugin.StatusSnapshot
		vg, err := st.ActiveViewGen()
		if err != nil {
			return snap, err
		}
		snap.ViewGen = vg
		if vg > 0 {
			meta, err := st.GetViewGen(vg)
			if err != nil {
				return snap, err
			}
			snap.CommitSHA = meta.CommitSHA
		}

		stats, err := st.Stats(vg)
		if err != nil {
			return snap, err
		}
		snap.Files = stats.FileBlobs
		snap.Symbols = stats.Symbols
		snap.Edges = stats.Edges
		snap.VectorChunks = stats.VectorChunks
		snap.ChunkSymbolLinks = stats.ChunkSymbolLinks
		snap.ChangeRequests = stats.ChangeRequests
		snap.SafetyFindings = stats.SafetyFindings

		embedModel, embedDim, totalChunks, err := st.DetectVectorEmbedConfig()
		if err != nil {
			return snap, err
		}
		snap.EmbedModel = embedModel
		snap.EmbedDim = embedDim
		if snap.VectorChunks == 0 {
			snap.VectorChunks = int(totalChunks)
		}

		db := st.DB()
		snap.PendingDecisions, err = queryCount(ctx, db, `SELECT COUNT(*) FROM pending_decisions WHERE status = 'pending'`)
		if err != nil {
			return snap, err
		}
		snap.ApprovedDecisions, err = queryCount(ctx, db, `SELECT COUNT(*) FROM vector_chunks WHERE source_kind = 'decision' AND author_type = 'human_verified'`)
		if err != nil {
			return snap, err
		}
		snap.SuspectDriftChunks, err = queryCount(ctx, db, `SELECT COUNT(*) FROM vector_chunks WHERE drift_status = 'suspect_drift'`)
		if err != nil {
			return snap, err
		}
		return snap, nil
	}
}

func queryCount(ctx context.Context, db *sql.DB, query string) (int, error) {
	var n int
	if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func buildEvidenceBundle(ctx context.Context, st *sqlite.Store) (ext.EvidenceBundle, error) {
	vg, err := st.ActiveViewGen()
	if err != nil {
		return ext.EvidenceBundle{}, err
	}
	bundle := ext.EvidenceBundle{
		ViewGen: vg,
	}
	if vg > 0 {
		syms, err := st.ListSymbols(vg)
		if err != nil {
			return ext.EvidenceBundle{}, err
		}
		if len(syms) > maxBundleSymbols {
			syms = syms[:maxBundleSymbols]
		}
		bundle.Symbols = make([]model.Symbol, len(syms))
		copy(bundle.Symbols, syms)

		seenDocs := make(map[string]struct{})
		for _, sym := range syms {
			doc := strings.TrimSpace(sym.DocSummary)
			if doc == "" {
				continue
			}
			if _, ok := seenDocs[doc]; ok {
				continue
			}
			seenDocs[doc] = struct{}{}
			bundle.DocSummaries = append(bundle.DocSummaries, doc)
			if len(bundle.DocSummaries) >= maxBundleDocSummaries {
				break
			}
		}
	}

	rows, err := st.DB().QueryContext(ctx,
		`SELECT title, intent_summary FROM change_requests ORDER BY committed_at DESC LIMIT ?`,
		maxBundleCommits,
	)
	if err != nil {
		return ext.EvidenceBundle{}, fmt.Errorf("query change_requests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var title, intent string
		if scanErr := rows.Scan(&title, &intent); scanErr != nil {
			return ext.EvidenceBundle{}, fmt.Errorf("scan change_request: %w", scanErr)
		}
		msg := strings.TrimSpace(title)
		if summary := strings.TrimSpace(intent); summary != "" && summary != msg {
			if msg != "" {
				msg += ": " + summary
			} else {
				msg = summary
			}
		}
		if msg != "" {
			bundle.CommitMessages = append(bundle.CommitMessages, msg)
		}
	}
	if err := rows.Err(); err != nil {
		return ext.EvidenceBundle{}, fmt.Errorf("iterate change_requests: %w", err)
	}
	return bundle, nil
}

func validateDBFile(dbPath string) (string, error) {
	db := strings.TrimSpace(dbPath)
	if db == "" {
		return "", errors.New("--db is required")
	}
	info, err := os.Stat(db)
	if err != nil {
		return "", fmt.Errorf("stat sqlite db %q: %w", db, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("sqlite db %q is a directory", db)
	}
	return db, nil
}

func isOnlyPolicyProposalErrors(err error) bool {
	if err == nil {
		return true
	}
	type multiUnwrapper interface {
		Unwrap() []error
	}
	if mu, ok := err.(multiUnwrapper); ok {
		for _, sub := range mu.Unwrap() {
			if !errors.Is(sub, ext.ErrProposalQuarantined) && !errors.Is(sub, ext.ErrProposalRejected) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, ext.ErrProposalQuarantined) || errors.Is(err, ext.ErrProposalRejected)
}

func writeJSON(c *cobra.Command, v any) error {
	enc := json.NewEncoder(c.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
