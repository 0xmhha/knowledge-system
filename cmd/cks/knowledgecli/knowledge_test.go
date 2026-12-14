package knowledgecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/governance"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestCoreOnlyKnowledgeInitLockAndDrift(t *testing.T) {
	root := t.TempDir()
	args := []string{"--project-root", root}
	if _, err := execute(t, append(args, "init", "--project-id", "fixture")...); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, ".cks", "knowledge", "manifest.yaml")
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, append(args, "init", "--project-id", "fixture")...); err == nil {
		t.Fatal("init overwrote user manifest")
	}
	after, err := os.ReadFile(manifest)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("init changed existing manifest")
	}
	if out, err := execute(t, append(args, "validate")...); err != nil || !strings.Contains(out, `"status":"unlocked"`) {
		t.Fatalf("unlocked validate: %s, %v", out, err)
	}
	if _, err := execute(t, append(args, "lock")...); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, append(args, "validate")...); err != nil || !strings.Contains(out, `"status":"locked"`) {
		t.Fatalf("locked validate: %s, %v", out, err)
	}
	if out, err := execute(t, append(args, "review")...); err != nil || !strings.Contains(out, `"items":[]`) {
		t.Fatalf("core-only review queue: %s, %v", out, err)
	}
	packDir := filepath.Join(root, "vendor", "sample-pack")
	if err := os.MkdirAll(packDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pack := `pack_schema_version: 1
pack_id: engineering.decisions
version: 1.0.0
owner: project
scope: fixture
requires: []
concepts: [{id: business-policy, kind: rule, definition: A project rule.}]
relation_types: []
constraints: []
competency_questions: ["Which rule applies?"]
`
	if err := os.WriteFile(filepath.Join(packDir, "pack.yaml"), []byte(pack), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, append(args, "digest", "--source", "vendor/sample-pack")...); err != nil || !strings.Contains(out, `"pack_id":"engineering.decisions"`) || !strings.Contains(out, `"sha256":`) {
		t.Fatalf("registered pack digest: %s, %v", out, err)
	}
	policy := filepath.Join(root, ".cks", "knowledge", "domain", "fixture.yaml")
	if err := os.WriteFile(policy, []byte("status: proposed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, append(args, "validate")...); err == nil || !strings.Contains(err.Error(), "pack_lock_mismatch") {
		t.Fatalf("stale lock accepted: %v", err)
	}
}

func TestManifestRejectsExplicitZeroReviewApprovals(t *testing.T) {
	root := t.TempDir()
	if _, err := execute(t, "--project-root", root, "init", "--project-id", "fixture"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".cks", "knowledge", "manifest.yaml")
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(buf, []byte("min_approvals: 1"), []byte("min_approvals: 0"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "--project-root", root, "validate"); err == nil || !strings.Contains(err.Error(), "min_approvals") {
		t.Fatalf("explicit zero approval policy accepted: %v", err)
	}
}

func TestConcurrentReviewRecordsPublishWholeBytesWithoutOverwrite(t *testing.T) {
	dir := t.TempDir()
	checked, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	const count = 24
	var wg sync.WaitGroup
	errors := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := []byte(strings.Repeat(string(rune('a'+i)), 8192))
			name := fmt.Sprintf("record-%02d.yaml", i)
			if err := writeReviewRecord(dir, checked, name, body); err != nil {
				errors <- err
				return
			}
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || !bytes.Equal(got, body) {
				errors <- fmt.Errorf("record %s was partial or replaced: %v", name, err)
			}
		}(i)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != count {
		t.Fatalf("temporary review file leaked: %d, %v", len(entries), err)
	}
	if err := writeReviewRecord(dir, checked, "record-00.yaml", []byte("replacement")); err == nil {
		t.Fatal("immutable review was overwritten")
	}
}

func executeGov(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewGovernanceCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func setupTempGovernanceDB(t *testing.T) (string, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "graph_v2.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	if err := st.Migrate(); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "cli-gov-test", false)
	if err != nil {
		_ = st.Close()
		t.Fatalf("BeginViewGen: %v", err)
	}
	src := "package demo\n\nfunc CheckLimit() bool { return true }\n"
	fID := identity.FileID(vg, "pkg/demo/limit.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{FileID: fID, ViewGen: vg, FilePath: "pkg/demo/limit.go", Language: "go", Layer: model.LayerProduction, Content: []byte(src)},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	symID := "go:example.com/demo:CheckLimit"
	if err := st.InsertSymbols([]model.Symbol{
		{
			SymPK: identity.SymPK(symID), ViewGen: vg, SymbolID: symID,
			Language: "go", Kind: "callable", LangKind: "Function",
			Name: "CheckLimit", SimpleName: "CheckLimit", QualifiedName: "demo.CheckLimit",
			FileID: fID, StartLine: 3, EndLine: 3, Layer: model.LayerProduction,
			Provenance: model.TierCompilerVerified,
		},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		_ = st.Close()
		t.Fatalf("PublishViewGen: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	return dbPath, symID
}

func TestKnowledgeCLI_GovernanceWorkflow(t *testing.T) {
	ctx := context.Background()
	dbPath, symID := setupTempGovernanceDB(t)

	// Stage two decisions via GovernanceEngine.
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	d1, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:     "Keep CheckLimit monotonic",
		BodyText:  "CheckLimit must remain monotonic across config reloads.",
		SymbolIDs: []string{symID},
		Proposer:  "agent-cli",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision 1: %v", err)
	}
	d2, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:     "Bad suggestion",
		BodyText:  "Drop CheckLimit check.",
		SymbolIDs: []string{symID},
		Proposer:  "agent-cli",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision 2: %v", err)
	}
	_ = st.Close()

	// 1. `cks knowledge pending --db ...`
	pendOut, err := executeGov(t, "pending", "--db", dbPath)
	if err != nil {
		t.Fatalf("pending: %v\n%s", err, pendOut)
	}
	var pendPayload struct {
		Count int                     `json:"count"`
		Items []model.PendingDecision `json:"items"`
	}
	if err := json.Unmarshal([]byte(pendOut), &pendPayload); err != nil {
		t.Fatalf("unmarshal pending: %v\n%s", err, pendOut)
	}
	if pendPayload.Count != 2 {
		t.Fatalf("expected 2 pending decisions, got %d", pendPayload.Count)
	}

	// 2. `cks knowledge approve` requires --approver.
	if _, err := executeGov(t, "approve", d1.DecisionID, "--db", dbPath); err == nil {
		t.Fatalf("expected error when --approver is missing")
	}

	// Approve d1.
	appOut, err := executeGov(t, "approve", d1.DecisionID, "--db", dbPath, "--approver", "lead-eng", "--note", "lgtm")
	if err != nil {
		t.Fatalf("approve: %v\n%s", err, appOut)
	}
	if !strings.Contains(appOut, `"status":"approved"`) || !strings.Contains(appOut, `"decision:`+d1.DecisionID+`"`) {
		t.Fatalf("unexpected approve output: %s", appOut)
	}

	// Reject d2.
	rejOut, err := executeGov(t, "reject", d2.DecisionID, "--db", dbPath, "--reviewer", "lead-eng", "--reason", "unsafe")
	if err != nil {
		t.Fatalf("reject: %v\n%s", err, rejOut)
	}
	if !strings.Contains(rejOut, `"status":"rejected"`) {
		t.Fatalf("unexpected reject output: %s", rejOut)
	}

	// Revoke d1.
	revOut, err := executeGov(t, "revoke", d1.DecisionID, "--db", dbPath, "--actor", "sec-eng", "--reason", "obsolete")
	if err != nil {
		t.Fatalf("revoke: %v\n%s", err, revOut)
	}
	if !strings.Contains(revOut, `"status":"revoked"`) {
		t.Fatalf("unexpected revoke output: %s", revOut)
	}

	// Audit log for d1 shows staged, approved, revoked.
	auditOut, err := executeGov(t, "audit", "--db", dbPath, "--decision-id", d1.DecisionID)
	if err != nil {
		t.Fatalf("audit: %v\n%s", err, auditOut)
	}
	var auditPayload struct {
		Count   int                        `json:"count"`
		Entries []model.DecisionAuditEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(auditOut), &auditPayload); err != nil {
		t.Fatalf("unmarshal audit: %v\n%s", err, auditOut)
	}
	if auditPayload.Count != 3 {
		t.Fatalf("expected 3 audit entries for %s, got %d: %s", d1.DecisionID, auditPayload.Count, auditOut)
	}

	// Confirm revoked vector chunk is gone.
	checkSt, err := sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = checkSt.Close() }()
	chunks, err := checkSt.GetVectorChunksByIDs([]string{"decision:" + d1.DecisionID})
	if err != nil {
		t.Fatalf("GetVectorChunksByIDs: %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("expected revoked decision chunk removed, found %d", len(chunks))
	}
}

func TestKnowledgeCLI_ReadOnlyDBPendingAndAudit(t *testing.T) {
	ctx := context.Background()
	dbPath, symID := setupTempGovernanceDB(t)

	// Stage and approve one decision so both pending_decisions and decision_audit_log are populated.
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	staged, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:     "Read-only snapshot inspection",
		BodyText:  "Pending and audit subcommands must open SQLite read-only without Migrate.",
		SymbolIDs: []string{symID},
		Proposer:  "agent-ro",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision: %v", err)
	}
	if _, err := gov.ApproveDecision(ctx, staged.DecisionID, "lead-ro", "verified"); err != nil {
		_ = st.Close()
		t.Fatalf("ApproveDecision: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Lock the SQLite file to read-only (0444); restore writable mode on cleanup.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatalf("Chmod 0444: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbPath, 0o600) })

	// Use execute() (backed by unified NewCmd()) to verify both NewCmd() wiring and read-only open.
	pendOut, err := execute(t, "pending", "--db", dbPath, "--status", "all")
	if err != nil {
		t.Fatalf("pending on 0444 db: %v\n%s", err, pendOut)
	}
	var pendPayload struct {
		Count int                     `json:"count"`
		Items []model.PendingDecision `json:"items"`
	}
	if err := json.Unmarshal([]byte(pendOut), &pendPayload); err != nil {
		t.Fatalf("unmarshal pending: %v\n%s", err, pendOut)
	}
	if pendPayload.Count != 1 || pendPayload.Items[0].DecisionID != staged.DecisionID {
		t.Fatalf("unexpected pending payload on 0444 db: %+v", pendPayload)
	}

	auditOut, err := execute(t, "audit", "--db", dbPath, "--decision-id", staged.DecisionID)
	if err != nil {
		t.Fatalf("audit on 0444 db: %v\n%s", err, auditOut)
	}
	var auditPayload struct {
		Count   int                        `json:"count"`
		Entries []model.DecisionAuditEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(auditOut), &auditPayload); err != nil {
		t.Fatalf("unmarshal audit: %v\n%s", err, auditOut)
	}
	if auditPayload.Count != 2 {
		t.Fatalf("expected 2 audit entries (staged+approved), got %d: %s", auditPayload.Count, auditOut)
	}
}

func TestKnowledgeCLI_AuditVerifyAndHMAC_RRB17(t *testing.T) {
	ctx := context.Background()
	dbPath, symID := setupTempGovernanceDB(t)

	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	staged, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:     "Audit chain verification target",
		BodyText:  "Keep audit chain linear and verifiable.",
		SymbolIDs: []string{symID},
		Proposer:  "agent-audit",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision: %v", err)
	}
	if _, err := gov.ApproveDecision(ctx, staged.DecisionID, "lead-eng", "verified"); err != nil {
		_ = st.Close()
		t.Fatalf("ApproveDecision: %v", err)
	}
	_ = st.Close()

	// 1. Clean v1 SHA-256 DB passes --verify (JSON and text).
	verifyOut, err := execute(t, "audit", "--db", dbPath, "--verify")
	if err != nil {
		t.Fatalf("audit --verify clean failed: %v\n%s", err, verifyOut)
	}
	var verifyPayload struct {
		Valid    bool   `json:"valid"`
		Entries  int    `json:"entries"`
		HeadHash string `json:"head_hash"`
	}
	if err := json.Unmarshal([]byte(verifyOut), &verifyPayload); err != nil {
		t.Fatalf("unmarshal audit --verify: %v\n%s", err, verifyOut)
	}
	if !verifyPayload.Valid || verifyPayload.Entries != 2 || verifyPayload.HeadHash == "" {
		t.Fatalf("unexpected audit --verify payload: %+v", verifyPayload)
	}

	textOut, err := execute(t, "audit", "--db", dbPath, "--verify", "--format", "text")
	if err != nil || !strings.Contains(textOut, "valid=true entries=2 head_hash="+verifyPayload.HeadHash) {
		t.Fatalf("audit --verify --format text = (%q, %v)", textOut, err)
	}

	// 2. Append an hmac-v2 entry and verify with --hmac-key-env.
	hmacKey := "cli-test-hmac-secret"
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	tx, err := st2.DB().Begin()
	if err != nil {
		_ = st2.Close()
		t.Fatalf("Begin: %v", err)
	}
	if err := sqlite.AppendAuditLogTxWithKey(tx, []byte(hmacKey), staged.DecisionID, "audited", "sec-auditor", "attestation", staged.ContentSHA256, 1700001000); err != nil {
		_ = tx.Rollback()
		_ = st2.Close()
		t.Fatalf("AppendAuditLogTxWithKey: %v", err)
	}
	if err := tx.Commit(); err != nil {
		_ = st2.Close()
		t.Fatalf("Commit: %v", err)
	}
	_ = st2.Close()

	// Missing --hmac-key-env fails on hmac-v2 entry.
	if out, err := execute(t, "audit", "--db", dbPath, "--verify"); err == nil || !strings.Contains(out, `"valid":false`) {
		t.Fatalf("expected non-zero and valid=false without HMAC key, got err=%v out=%s", err, out)
	}
	t.Setenv("CKS_AUDIT_HMAC_KEY", "wrong-key")
	if out, err := execute(t, "audit", "--db", dbPath, "--verify", "--hmac-key-env", "CKS_AUDIT_HMAC_KEY"); err == nil || !strings.Contains(out, `"valid":false`) {
		t.Fatalf("expected non-zero and valid=false with wrong HMAC key, got err=%v out=%s", err, out)
	}
	t.Setenv("CKS_AUDIT_HMAC_KEY", hmacKey)
	hmacOut, err := execute(t, "audit", "--db", dbPath, "--verify", "--hmac-key-env", "CKS_AUDIT_HMAC_KEY")
	if err != nil || !strings.Contains(hmacOut, `"valid":true`) || !strings.Contains(hmacOut, `"entries":3`) || !strings.Contains(hmacOut, spi.AuditHMACPrefix) {
		t.Fatalf("expected valid hmac-v2 verification, got err=%v out=%s", err, hmacOut)
	}

	// 3. Offline tamper detection exits non-zero with valid=false.
	stTamper, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open for tamper: %v", err)
	}
	if _, err := stTamper.DB().Exec(`DROP TRIGGER IF EXISTS trg_decision_audit_no_update`); err != nil {
		_ = stTamper.Close()
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := stTamper.DB().Exec(`UPDATE decision_audit_log SET actor = 'forged-actor' WHERE audit_id = 1`); err != nil {
		_ = stTamper.Close()
		t.Fatalf("tamper audit row: %v", err)
	}
	_ = stTamper.Close()

	tamperOut, err := execute(t, "audit", "--db", dbPath, "--verify", "--hmac-key-env", "CKS_AUDIT_HMAC_KEY")
	if err == nil || !strings.Contains(tamperOut, `"valid":false`) {
		t.Fatalf("expected tamper failure and valid=false, got err=%v out=%s", err, tamperOut)
	}
}

func TestKnowledgeCLI_ApproverValidationAndMinSoak_RRB29(t *testing.T) {
	ctx := context.Background()
	dbPath, symID := setupTempGovernanceDB(t)

	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	br := vector.NewBridge(st, vector.NewLocalHashEmbedder(256))
	gov, err := knowledge.NewGovernanceEngine(st, br, knowledge.GovernanceOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewGovernanceEngine: %v", err)
	}
	staged, err := gov.StageDecision(ctx, knowledge.StageDecisionRequest{
		Title:     "CLI validation & soak decision",
		BodyText:  "Approver validation and soak enforcement test.",
		SymbolIDs: []string{symID},
		Proposer:  "agent-cli-sec",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("StageDecision: %v", err)
	}
	_ = st.Close()

	badApprovers := []string{
		"   ",
		"lead\nadmin",
		"lead\u202eadmin",
		strings.Repeat("x", governance.MaxActorIdentityLen+1),
		"anti_poisoning_gate",
		"ext:plugin@123456",
		"mcp-session-abc",
		"session-abc",
	}
	for _, bad := range badApprovers {
		if _, err := executeGov(t, "approve", staged.DecisionID, "--db", dbPath, "--approver", bad); err == nil {
			t.Fatalf("expected approve to reject bad approver %q", bad)
		}
		if _, err := executeGov(t, "reject", staged.DecisionID, "--db", dbPath, "--reviewer", bad); err == nil {
			t.Fatalf("expected reject to reject bad reviewer %q", bad)
		}
	}

	// Enforce CKS_GOVERNANCE_MIN_SOAK_SECONDS via env var.
	t.Setenv(governance.MinSoakSecondsEnvVar, "3600")
	if _, err := executeGov(t, "approve", staged.DecisionID, "--db", dbPath, "--approver", "lead-eng"); err == nil || !strings.Contains(err.Error(), "soak") {
		t.Fatalf("expected soak time error with CKS_GOVERNANCE_MIN_SOAK_SECONDS=3600, got %v", err)
	}

	// Invalid env value fails closed.
	t.Setenv(governance.MinSoakSecondsEnvVar, "invalid")
	if _, err := executeGov(t, "approve", staged.DecisionID, "--db", dbPath, "--approver", "lead-eng"); err == nil {
		t.Fatal("expected error for invalid CKS_GOVERNANCE_MIN_SOAK_SECONDS")
	}

	// Default 0 allows immediate CLI approval with valid human approver.
	t.Setenv(governance.MinSoakSecondsEnvVar, "0")
	out, err := executeGov(t, "approve", staged.DecisionID, "--db", dbPath, "--approver", "lead-eng", "--note", "ok")
	if err != nil || !strings.Contains(out, `"status":"approved"`) {
		t.Fatalf("expected clean approval with MinSoakSeconds=0, got err=%v out=%s", err, out)
	}
}
