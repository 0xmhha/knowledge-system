package logic

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLogicFixtures(t *testing.T) {
	if err := ProcessBlock([]byte("abcd")); err != nil {
		t.Fatalf("ProcessBlock valid: %v", err)
	}

	cache := NewHeaderCache()
	cache.Put("h1", &Header{Height: 1, Extra: "raw"})
	got := FormatHeaderRPC(cache, "h1")
	if got != "rpc:raw" {
		t.Fatalf("FormatHeaderRPC = %q, want rpc:raw", got)
	}

	em := NewEpochManager(2)
	if err := em.CommitEpoch([]string{"v1", "v2"}); err != nil {
		t.Fatalf("CommitEpoch: %v", err)
	}
	em.ApplyOverride([]string{"v3"})

	snapPath := filepath.Join(t.TempDir(), "snap.bin")
	if err := os.WriteFile(snapPath, []byte("SNAPdata"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := ParseSnapshot(snapPath)
	if err != nil {
		t.Fatalf("ParseSnapshot: %v", err)
	}
	if string(body) != "data" {
		t.Fatalf("ParseSnapshot body = %q, want data", string(body))
	}

	pool := NewPool(&SubPool{MinSize: 4})
	pool.Reorg([][]byte{[]byte("1234")})
	if pool.PendingCount() != 1 {
		t.Fatalf("PendingCount() = %d, want 1", pool.PendingCount())
	}
}
