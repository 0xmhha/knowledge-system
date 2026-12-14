package facade

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/retrieval/composer"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func extractToolErrorText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("expected non-nil CallToolResult")
	}
	if !res.IsError {
		t.Fatalf("expected IsError=true, got false (content=%+v)", res.Content)
	}
	if len(res.Content) == 0 {
		t.Fatal("expected non-empty error content")
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("expected mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestToolErrorResult_RedactsPathsSQLiteAndSecrets(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	cases := []struct {
		name      string
		tool      string
		err       error
		wantExact string
		forbidden []string
	}{
		{
			name:      "host absolute path in message",
			tool:      ToolLocate,
			err:       errors.New("open /Users/alice/private/repo/graph_v2.db: read failed"),
			wantExact: ToolLocate + ": internal error",
			forbidden: []string{"/Users/alice", "private/repo/graph_v2.db", "read failed"},
		},
		{
			name:      "mnt path masked as generic internal error",
			tool:      ToolLocate,
			err:       errors.New("open /mnt/secret/db.sqlite: permission denied"),
			wantExact: ToolLocate + ": internal error",
			forbidden: []string{"/mnt/secret", "db.sqlite", "permission denied"},
		},
		{
			name:      "data private path masked as generic internal error",
			tool:      ToolContext,
			err:       errors.New("read /data/private/key.pem: access denied"),
			wantExact: ToolContext + ": internal error",
			forbidden: []string{"/data/private", "key.pem", "access denied"},
		},
		{
			name:      "relative secret path masked as generic internal error",
			tool:      ToolFlow,
			err:       errors.New("open ../secret/foo.go: bad file descriptor"),
			wantExact: ToolFlow + ": internal error",
			forbidden: []string{"../secret", "foo.go", "bad file descriptor"},
		},
		{
			name:      "os.PathError hides raw host path",
			tool:      ToolContext,
			err:       &os.PathError{Op: "open", Path: "/Users/alice/private/repo/graph_v2.db", Err: os.ErrNotExist},
			wantExact: ToolContext + ": internal error",
			forbidden: []string{"/Users/alice", "graph_v2.db", "not found"},
		},
		{
			name:      "sqlite internal diagnostics",
			tool:      ToolImpact,
			err:       errors.New("SQLITE_ERROR: table chunks has no column named internal_hash; no such table: secret_meta"),
			wantExact: ToolImpact + ": internal error",
			forbidden: []string{"SQLITE_ERROR", "table chunks", "internal_hash", "secret_meta"},
		},
		{
			name:      "sql driver closed error sanitized",
			tool:      ToolWorkspace,
			err:       fmt.Errorf("workspace stats: %w", sql.ErrConnDone),
			wantExact: ToolWorkspace + ": internal error",
			forbidden: []string{"sql: connection is already closed", "workspace stats"},
		},
		{
			name:      "API secrets and bearer tokens",
			tool:      ToolFlow,
			err:       errors.New("upstream call failed: Authorization: Bearer super.secret.jwt== key=sk-ant-secret1234567890 aws=AKIAIOSFODNN7EXAMPLE gh=ghp_abcdef1234567890abcd"),
			wantExact: ToolFlow + ": internal error",
			forbidden: []string{"super.secret.jwt==", "sk-ant-secret1234567890", "AKIAIOSFODNN7EXAMPLE", "ghp_abcdef1234567890abcd"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			res := toolErrorResult(tc.tool, tc.err)
			msg := extractToolErrorText(t, res)
			if msg != tc.wantExact {
				t.Fatalf("error text = %q, want %q", msg, tc.wantExact)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(msg, f) {
					t.Fatalf("error text leaked %q: %q", f, msg)
				}
			}
			if !strings.Contains(logBuf.String(), "mcp tool internal error") {
				t.Fatalf("expected server-side slog.Error entry, got %q", logBuf.String())
			}
		})
	}
}

func TestToolErrorResult_PreservesStructuredGovernanceSemantics(t *testing.T) {
	govErrors := []struct {
		name     string
		err      error
		required string
	}{
		{
			name:     "ErrPoisoningDetected",
			err:      fmt.Errorf("%w: matched rule prompt_injection:ignore_previous", knowledge.ErrPoisoningDetected),
			required: knowledge.ErrPoisoningDetected.Error(),
		},
		{
			name:     "ErrInvalidSymbolAnchor",
			err:      fmt.Errorf("%w: %q not found in active view_gen 1", knowledge.ErrInvalidSymbolAnchor, "go:pkg:Missing"),
			required: knowledge.ErrInvalidSymbolAnchor.Error(),
		},
		{
			name:     "ErrRateLimitExceeded",
			err:      fmt.Errorf("%w: proposer %q already has 20 pending decisions", knowledge.ErrRateLimitExceeded, "agent"),
			required: knowledge.ErrRateLimitExceeded.Error(),
		},
		{
			name:     "ErrSoakTimeNotMet",
			err:      fmt.Errorf("%w: 30s remaining", knowledge.ErrSoakTimeNotMet),
			required: knowledge.ErrSoakTimeNotMet.Error(),
		},
		{
			name:     "ErrInvalidInput",
			err:      fmt.Errorf("%w: title is required", governance.ErrInvalidInput),
			required: governance.ErrInvalidInput.Error(),
		},
		{
			name:     "ErrDuplicateDecision",
			err:      governance.ErrDuplicateDecision,
			required: governance.ErrDuplicateDecision.Error(),
		},
		{
			name:     "ErrInvalidSupersedesTarget",
			err:      fmt.Errorf("%w: unknown target", governance.ErrInvalidSupersedesTarget),
			required: governance.ErrInvalidSupersedesTarget.Error(),
		},
		{
			name:     "spi.ErrDecisionNotFound",
			err:      spi.ErrDecisionNotFound,
			required: spi.ErrDecisionNotFound.Error(),
		},
		{
			name:     "spi.ErrInvalidTransition",
			err:      spi.ErrInvalidTransition,
			required: spi.ErrInvalidTransition.Error(),
		},
		{
			name:     "ext.ErrVerifiedOntologyProtected",
			err:      ext.ErrVerifiedOntologyProtected,
			required: ext.ErrVerifiedOntologyProtected.Error(),
		},
	}

	for _, tc := range govErrors {
		t.Run(tc.name, func(t *testing.T) {
			res := toolErrorResult(GovToolRecordDecision, tc.err)
			msg := extractToolErrorText(t, res)
			if !strings.Contains(msg, tc.required) {
				t.Fatalf("governance error semantics lost: got %q, want substring %q", msg, tc.required)
			}
		})
	}
}

func TestMCPFacade_EndToEndErrorRedaction(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(64))
	eng, err := composer.NewEngine(st, br, composer.Options{DefaultBudgetTokens: 2048})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEngine: %v", err)
	}
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-security-test", "2.0.0")
	Register(srv, eng, Options{})
	RegisterGovernanceTools(srv, gov)

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		tool := srv.GetTool(name)
		if tool == nil {
			t.Fatalf("tool %q not registered", name)
		}
		req := mcp.CallToolRequest{}
		req.Params.Name = name
		req.Params.Arguments = args
		res, callErr := tool.Handler(context.Background(), req)
		if callErr != nil {
			t.Fatalf("tool %q returned protocol err: %v", name, callErr)
		}
		return res
	}

	// 1. Regex compile error embedding host path and API secret must be redacted.
	resRegex := call(ToolLocate, map[string]any{
		"query": "/Users/alice/private/repo/graph_v2.db sk-ant-secret1234567890 [unclosed",
		"kind":  "regex",
	})
	regexMsg := extractToolErrorText(t, resRegex)
	for _, leak := range []string{"/Users/alice", "graph_v2.db", "sk-ant-secret1234567890"} {
		if strings.Contains(regexMsg, leak) {
			t.Fatalf("code_locate error leaked %q: %q", leak, regexMsg)
		}
	}
	if !strings.Contains(regexMsg, "[REDACTED_PATH]") || !strings.Contains(regexMsg, "[REDACTED_TOKEN]") {
		t.Fatalf("expected redacted placeholders in code_locate error, got %q", regexMsg)
	}

	// 2. SQLite internal table error from governance tool must be redacted.
	if _, err := st.DB().Exec(`DROP TABLE view_generations`); err != nil {
		_ = st.Close()
		t.Fatalf("DROP TABLE view_generations: %v", err)
	}
	resGovDB := call(GovToolRecordDecision, map[string]any{
		"title":      "Valid decision",
		"body_text":  "Valid body text",
		"symbol_ids": []string{"go:pkg:Sym"},
	})
	govDBMsg := extractToolErrorText(t, resGovDB)
	if strings.Contains(govDBMsg, "no such table") || strings.Contains(govDBMsg, "view_generations") {
		t.Fatalf("governance DB error leaked SQLite internals: %q", govDBMsg)
	}

	// 3. Closed DB error on code_workspace must not leak raw SQL driver message.
	_ = st.Close()
	resClosed := call(ToolWorkspace, map[string]any{})
	closedMsg := extractToolErrorText(t, resClosed)
	if strings.Contains(closedMsg, "sql: database is closed") {
		t.Fatalf("code_workspace leaked raw SQL driver error: %q", closedMsg)
	}
}

func TestGovernanceSessionRateLimit_SpoofedProposers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "session-rate-limit-test", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	fID := identity.FileID(vg, "pkg/app/app.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fID, ViewGen: vg, FilePath: "pkg/app/app.go", Language: "go", Layer: model.LayerProduction, Content: []byte("package app\nfunc Handle() {}\n")},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	symID := "go:example.com/app:Handle"
	if err := st.InsertSymbols([]model.Symbol{
		{SymPK: identity.SymPK(symID), ViewGen: vg, SymbolID: symID, Language: "go", Kind: "callable", LangKind: "Function", Name: "Handle", SimpleName: "Handle", QualifiedName: "app.Handle", FileID: fID, StartLine: 2, EndLine: 2, Layer: model.LayerProduction, Provenance: model.TierCompilerVerified},
	}); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(64))
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		t.Fatalf("NewGovernanceEngine: %v", err)
	}

	srv := server.NewMCPServer("cks-session-rate-limit-test", "2.0.0")
	RegisterGovernanceTools(srv, gov)
	tool := srv.GetTool(GovToolRecordDecision)
	if tool == nil {
		t.Fatalf("tool %q not registered", GovToolRecordDecision)
	}

	for i := 0; i < 25; i++ {
		req := mcp.CallToolRequest{}
		req.Params.Name = GovToolRecordDecision
		req.Params.Arguments = map[string]any{
			"title":          fmt.Sprintf("Decision %d", i),
			"body_text":      fmt.Sprintf("Unique rationale body for entry %d", i),
			"rationale_slot": "constraint",
			"symbol_ids":     []string{symID},
			"proposer":       fmt.Sprintf("spoofed-proposer-%d", i),
		}
		res, callErr := tool.Handler(context.Background(), req)
		if callErr != nil {
			t.Fatalf("call %d returned protocol error: %v", i, callErr)
		}
		if i < defaultMaxSessionPending {
			if res.IsError {
				t.Fatalf("call %d unexpectedly failed before session cap: %+v", i, res.Content)
			}
		} else {
			msg := extractToolErrorText(t, res)
			if !strings.Contains(msg, "governance: session pending decision rate limit exceeded") {
				t.Fatalf("call %d error = %q, want substring %q", i, msg, "governance: session pending decision rate limit exceeded")
			}
		}
	}

	// S-06: Verify stored actor/proposer in pending_decisions and decision_audit_log
	// is bound to the server-assigned mcp-session-* principal, never the spoofed proposer.
	pending, err := gov.ListPending("pending", 50)
	if err != nil {
		t.Fatalf("ListPending: %v", err)
	}
	if len(pending) != defaultMaxSessionPending {
		t.Fatalf("expected %d pending decisions, got %d", defaultMaxSessionPending, len(pending))
	}
	var boundPrincipal string
	for _, pd := range pending {
		if !strings.HasPrefix(pd.Proposer, "mcp-session-") {
			t.Fatalf("pending_decisions.proposer was not server-bound: got %q", pd.Proposer)
		}
		if strings.HasPrefix(pd.Proposer, "spoofed-proposer-") {
			t.Fatalf("caller-spoofed proposer leaked into authoritative proposer field: %q", pd.Proposer)
		}
		if boundPrincipal == "" {
			boundPrincipal = pd.Proposer
		} else if pd.Proposer != boundPrincipal {
			t.Fatalf("all session decisions must share same bound principal: got %q vs %q", pd.Proposer, boundPrincipal)
		}
		if !strings.Contains(pd.BodyText, "[proposer_label: spoofed-proposer-") {
			t.Fatalf("expected non-authoritative proposer_label metadata in body_text, got %q", pd.BodyText)
		}
	}
	audit, err := gov.ListAuditLog("", 50)
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	for _, entry := range audit {
		if entry.Actor != boundPrincipal {
			t.Fatalf("audit actor was spoofed: got %q, want %q", entry.Actor, boundPrincipal)
		}
	}
	if err := gov.VerifyAuditChain(); err != nil {
		t.Fatalf("VerifyAuditChain: %v", err)
	}
}
