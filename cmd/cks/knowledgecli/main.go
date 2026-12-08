package knowledgecli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

// NewGovernanceCmd returns the `cks knowledge` command tree with both v1 pack
// commands and v2 SQLite governance commands attached.
func NewGovernanceCmd() *cobra.Command {
	return NewCmd()
}

// AddGovernanceCommands attaches v2 approval-gated governance subcommands
// (pending, approve, reject, revoke, audit) onto cmd (idempotent).
func AddGovernanceCommands(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	for _, existing := range cmd.Commands() {
		if existing.Name() == "pending" {
			return
		}
	}
	cmd.AddCommand(
		newPendingCmd(),
		newApproveCmd(),
		newRejectCmd(),
		newRevokeCmd(),
		newAuditCmd(),
	)
}

func newPendingCmd() *cobra.Command {
	var (
		dbPath string
		status string
		limit  int
	)
	cmd := &cobra.Command{
		Use:   "pending",
		Short: "List pending (or reviewed) v2 knowledge decisions in graph_v2.db",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			gov, cleanup, err := openReadOnlyGovernanceEngine(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()

			items, err := gov.ListPending(status, limit)
			if err != nil {
				return err
			}
			if items == nil {
				items = []model.PendingDecision{}
			}
			return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{
				"status": statusOrDefault(status),
				"count":  len(items),
				"items":  items,
			})
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to graph_v2.db")
	cmd.Flags().StringVar(&status, "status", "pending", "decision status filter (pending|approved|rejected|revoked|all)")
	cmd.Flags().IntVar(&limit, "limit", 100, "maximum decisions to return")
	return cmd
}

func newApproveCmd() *cobra.Command {
	var (
		dbPath     string
		approver   string
		note       string
		embedKind  string
		embedModel string
		embedDim   int
		ollamaURL  string
	)
	cmd := &cobra.Command{
		Use:   "approve <decision_id>",
		Short: "Approve a pending v2 decision and promote it to an active human_verified VectorChunk",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(approver) == "" {
				return errors.New("--approver is required")
			}
			gov, cleanup, err := openGovernanceEngine(dbPath, embedKind, embedModel, embedDim, ollamaURL)
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()

			chunk, err := gov.ApproveDecision(c.Context(), args[0], approver, note)
			if err != nil {
				return err
			}
			return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{
				"status":      "approved",
				"decision_id": strings.TrimSpace(args[0]),
				"chunk_id":    chunk.ChunkID,
				"author_type": chunk.AuthorType,
				"verified":    chunk.Verified,
				"approver":    strings.TrimSpace(approver),
			})
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to graph_v2.db")
	cmd.Flags().StringVar(&approver, "approver", "", "human reviewer/approver identity (required)")
	cmd.Flags().StringVar(&note, "note", "", "optional approval note")
	cmd.Flags().StringVar(&embedKind, "embedder", "hash", "embedder backend (hash|ollama)")
	cmd.Flags().StringVar(&embedModel, "embed-model", vector.DefaultOllamaModel, "Ollama embedding model name when --embedder=ollama (default: qwen3-embedding:0.6b; recommended high-precision: qwen3-embedding:4b with --embed-dim 512)")
	cmd.Flags().IntVar(&embedDim, "embed-dim", 0, "embedding dimension (0 = native Ollama dim or backend default; recommended high-precision: 512 with qwen3-embedding:4b)")
	cmd.Flags().StringVar(&ollamaURL, "ollama-url", vector.DefaultOllamaEndpoint, "Ollama API base URL when --embedder=ollama")
	return cmd
}

func newRejectCmd() *cobra.Command {
	var (
		dbPath   string
		reviewer string
		reason   string
	)
	cmd := &cobra.Command{
		Use:   "reject <decision_id>",
		Short: "Reject a pending v2 decision",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(reviewer) == "" {
				return errors.New("--reviewer is required")
			}
			gov, cleanup, err := openGovernanceEngine(dbPath, "hash", "", 0, "")
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()

			if err := gov.RejectDecision(args[0], reviewer, reason); err != nil {
				return err
			}
			return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{
				"status":      "rejected",
				"decision_id": strings.TrimSpace(args[0]),
				"reviewer":    strings.TrimSpace(reviewer),
				"reason":      strings.TrimSpace(reason),
			})
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to graph_v2.db")
	cmd.Flags().StringVar(&reviewer, "reviewer", "", "human reviewer identity (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "rejection reason")
	return cmd
}

func newRevokeCmd() *cobra.Command {
	var (
		dbPath string
		actor  string
		reason string
	)
	cmd := &cobra.Command{
		Use:   "revoke <decision_id>",
		Short: "Revoke an approved v2 decision and remove its active VectorChunk",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(actor) == "" {
				return errors.New("--actor is required")
			}
			gov, cleanup, err := openGovernanceEngine(dbPath, "hash", "", 0, "")
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()

			if err := gov.RevokeDecision(args[0], actor, reason); err != nil {
				return err
			}
			return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{
				"status":      "revoked",
				"decision_id": strings.TrimSpace(args[0]),
				"chunk_id":    "decision:" + strings.TrimSpace(args[0]),
				"actor":       strings.TrimSpace(actor),
				"reason":      strings.TrimSpace(reason),
			})
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to graph_v2.db")
	cmd.Flags().StringVar(&actor, "actor", "", "actor revoking the decision (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "revocation reason")
	return cmd
}

func newAuditCmd() *cobra.Command {
	var (
		dbPath     string
		decisionID string
		limit      int
	)
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "List decision governance audit log entries from graph_v2.db",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			gov, cleanup, err := openReadOnlyGovernanceEngine(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = cleanup() }()

			entries, err := gov.ListAuditLog(decisionID, limit)
			if err != nil {
				return err
			}
			if entries == nil {
				entries = []model.DecisionAuditEntry{}
			}
			return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{
				"decision_id": strings.TrimSpace(decisionID),
				"count":       len(entries),
				"entries":     entries,
			})
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "path to graph_v2.db")
	cmd.Flags().StringVar(&decisionID, "decision-id", "", "optional decision_id filter")
	cmd.Flags().IntVar(&limit, "limit", 100, "maximum audit entries to return")
	return cmd
}

func validateDBPath(dbPath string) (string, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return "", errors.New("--db is required")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return "", fmt.Errorf("stat v2 db %q: %w", dbPath, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("--db %q is a directory, expected graph_v2.db file", dbPath)
	}
	return dbPath, nil
}

func openReadOnlyGovernanceEngine(dbPath string) (*knowledge.GovernanceEngine, func() error, error) {
	var err error
	dbPath, err = validateDBPath(dbPath)
	if err != nil {
		return nil, nil, err
	}

	store, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open graph_v2.db read-only: %w", err)
	}
	bridge := vector.NewBridge(store, nil)
	gov, err := knowledge.NewGovernanceEngine(store, bridge, knowledge.GovernanceOptions{})
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return gov, store.Close, nil
}

func openGovernanceEngine(dbPath, embedKind, embedModel string, embedDim int, ollamaURL string) (*knowledge.GovernanceEngine, func() error, error) {
	var err error
	dbPath, err = validateDBPath(dbPath)
	if err != nil {
		return nil, nil, err
	}

	store, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open graph_v2.db: %w", err)
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("migrate graph_v2.db: %w", err)
	}

	emb, embClose, err := buildKnowledgeEmbedder(embedKind, embedModel, embedDim, ollamaURL)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}

	cleanup := func() error {
		var errs []error
		if embClose != nil {
			if cerr := embClose(); cerr != nil {
				errs = append(errs, cerr)
			}
		}
		if cerr := store.Close(); cerr != nil {
			errs = append(errs, cerr)
		}
		return errors.Join(errs...)
	}

	bridge := vector.NewBridge(store, emb)
	gov, err := knowledge.NewGovernanceEngine(store, bridge, knowledge.GovernanceOptions{})
	if err != nil {
		_ = cleanup()
		return nil, nil, err
	}
	return gov, cleanup, nil
}

func buildKnowledgeEmbedder(embedKind, embedModel string, embedDim int, ollamaURL string) (vector.Embedder, func() error, error) {
	kind := strings.ToLower(strings.TrimSpace(embedKind))
	if kind == "" {
		kind = "hash"
	}
	switch kind {
	case "hash", "local-hash":
		dims := embedDim
		if dims <= 0 {
			dims = vector.DefaultDims
		}
		return vector.NewLocalHashEmbedder(dims), nil, nil
	case "ollama":
		modelName := strings.TrimSpace(embedModel)
		if modelName == "" {
			modelName = vector.DefaultOllamaModel
		}
		endpoint := strings.TrimSpace(ollamaURL)
		if endpoint == "" {
			endpoint = vector.DefaultOllamaEndpoint
		}
		adapter, err := vector.NewOllamaEmbedderAdapter(vector.OllamaOptions{
			Endpoint:  endpoint,
			ModelName: modelName,
			TargetDim: embedDim,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("init ollama embedder (%s): %w", modelName, err)
		}
		return adapter, adapter.Close, nil
	default:
		return nil, nil, fmt.Errorf("invalid --embedder %q (supported: hash, ollama)", embedKind)
	}
}

func statusOrDefault(status string) string {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" {
		return "pending"
	}
	return s
}
