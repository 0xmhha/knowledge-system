package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type mockAuditDB struct {
	lockMu       sync.Mutex
	entries      []spi.GovernanceAuditEntry
	execLog      []string
	failLockErr  error
	failOnInsert bool
}

type mockAuditTx struct {
	db      *mockAuditDB
	locked  bool
	pending []spi.GovernanceAuditEntry
}

type mockRow struct {
	scanFn func(dest ...any) error
}

func (r mockRow) Scan(dest ...any) error { return r.scanFn(dest...) }

func (t *mockAuditTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *mockAuditTx) Commit(context.Context) error {
	if t.locked {
		t.db.entries = append(t.db.entries, t.pending...)
		t.pending = nil
		t.locked = false
		t.db.lockMu.Unlock()
	}
	return nil
}
func (t *mockAuditTx) Rollback(context.Context) error {
	if t.locked {
		t.pending = nil
		t.locked = false
		t.db.lockMu.Unlock()
	}
	return nil
}
func (t *mockAuditTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (t *mockAuditTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (t *mockAuditTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (t *mockAuditTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *mockAuditTx) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (t *mockAuditTx) Conn() *pgx.Conn                                         { return nil }

func (t *mockAuditTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "pg_advisory_xact_lock") {
		if t.db.failLockErr != nil {
			return pgconn.CommandTag{}, t.db.failLockErr
		}
		t.db.lockMu.Lock()
		t.locked = true
		t.db.execLog = append(t.db.execLog, "LOCK:"+sql)
		return pgconn.NewCommandTag("SELECT 1"), nil
	}
	if strings.Contains(sql, "INSERT INTO decision_audit_log") {
		if t.db.failOnInsert {
			return pgconn.CommandTag{}, errors.New("insert error")
		}
		t.db.execLog = append(t.db.execLog, "INSERT")
		entry := spi.GovernanceAuditEntry{
			AuditID:       int64(len(t.db.entries) + len(t.pending) + 1),
			DecisionID:    args[0].(string),
			Action:        args[1].(string),
			Actor:         args[2].(string),
			Reason:        args[3].(string),
			ContentSHA256: args[4].(string),
			CreatedAt:     args[5].(int64),
			PrevHash:      args[6].(string),
			EntryHash:     args[7].(string),
			PayloadSHA256: args[8].(string),
		}
		t.pending = append(t.pending, entry)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	return pgconn.CommandTag{}, nil
}

func (t *mockAuditTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "SELECT entry_hash FROM decision_audit_log") {
		return mockRow{scanFn: func(dest ...any) error {
			if !t.locked {
				return errors.New("queried entry_hash without holding advisory lock")
			}
			t.db.execLog = append(t.db.execLog, "SELECT_HEAD")
			if len(t.db.entries) == 0 && len(t.pending) == 0 {
				return pgx.ErrNoRows
			}
			var last string
			if len(t.pending) > 0 {
				last = t.pending[len(t.pending)-1].EntryHash
			} else {
				last = t.db.entries[len(t.db.entries)-1].EntryHash
			}
			*(dest[0].(*string)) = last
			return nil
		}}
	}
	return mockRow{scanFn: func(...any) error { return pgx.ErrNoRows }}
}

func TestInsertHashedAuditLogTx_AcquiresAdvisoryLockAndSerializes_RRB17(t *testing.T) {
	db := &mockAuditDB{}
	ctx := context.Background()

	// 1. Single insert verifies exact SQL order: LOCK -> SELECT_HEAD -> INSERT.
	tx := &mockAuditTx{db: db}
	if err := insertHashedAuditLogTx(ctx, tx, "dec-1", "staged", "actor-1", "reason-1", "sha-1", 1700000000); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("insertHashedAuditLogTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if len(db.execLog) != 3 ||
		!strings.Contains(db.execLog[0], "pg_advisory_xact_lock(hashtext('cks_decision_audit_log'))") ||
		db.execLog[1] != "SELECT_HEAD" ||
		db.execLog[2] != "INSERT" {
		t.Fatalf("unexpected execution order: %+v", db.execLog)
	}

	// 2. Concurrent writers serialize via advisory lock with zero chain forks.
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			wtx := &mockAuditTx{db: db}
			if err := insertHashedAuditLogTx(ctx, wtx, "dec-conc", "staged", "worker", "concurrent", "sha-conc", int64(1700000100+idx)); err != nil {
				_ = wtx.Rollback(ctx)
				errs <- err
				return
			}
			if err := wtx.Commit(ctx); err != nil {
				errs <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent insertHashedAuditLogTx failed: %v", err)
	}

	// 3. Also test HMAC-v2 chaining and verification.
	hmacKey := []byte("pg-test-hmac-key")
	htx := &mockAuditTx{db: db}
	if err := insertHashedAuditLogTxWithKey(ctx, htx, hmacKey, "dec-hmac", "approved", "lead", "verified", "sha-hmac", 1700000200); err != nil {
		_ = htx.Rollback(ctx)
		t.Fatalf("insertHashedAuditLogTxWithKey: %v", err)
	}
	if err := htx.Commit(ctx); err != nil {
		t.Fatalf("Commit hmac: %v", err)
	}

	res, err := spi.VerifyAuditEntries(db.entries, hmacKey)
	if err != nil || !res.Valid || res.Entries != workers+2 {
		t.Fatalf("VerifyAuditEntries = (%+v, %v), want valid entries=%d", res, err, workers+2)
	}

	// 4. Lock acquisition failure aborts before reading or inserting.
	failDB := &mockAuditDB{failLockErr: errors.New("lock failed")}
	ftx := &mockAuditTx{db: failDB}
	err = insertHashedAuditLogTx(ctx, ftx, "dec-fail", "staged", "actor", "reason", "sha", 1700000300)
	if err == nil || !strings.Contains(err.Error(), "advisory lock") {
		t.Fatalf("expected advisory lock error, got %v", err)
	}
	if len(failDB.execLog) != 0 {
		t.Fatalf("expected no SQL queries after lock failure, got %+v", failDB.execLog)
	}
}
