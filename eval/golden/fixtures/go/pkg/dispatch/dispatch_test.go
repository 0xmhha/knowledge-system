package dispatch

import (
	"testing"
	"time"
)

func TestDispatchFixtures(t *testing.T) {
	if err := ProcessBlock(LiveBFT{}, 1); err != nil {
		t.Fatalf("ProcessBlock: %v", err)
	}
	if err := DispatchFork("boho", []byte{1}); err != nil {
		t.Fatalf("DispatchFork: %v", err)
	}
	hq := NewHeaderQueue(4)
	hq.Append(&Header{Number: 1, Hash: "0x1"})
	hc := NewHashCache(4)
	hc.Record(TxHash{1, 2, 3})

	rt := &RoundTimer{}
	timer := rt.Arm(2 * time.Millisecond)
	defer timer.Stop()

	db := &DB{}
	api := NewAdminAPI(NewBlockChain(NewStateProcessor(db)))
	if err := api.ImportBlock("0xabc"); err != nil {
		t.Fatalf("ImportBlock: %v", err)
	}
	if db.LastRoot != "0xabc" {
		t.Fatalf("LastRoot = %q, want 0xabc", db.LastRoot)
	}
}

// TestCommitState is intentional test-only noise for GT-GO-10.
func TestCommitState(t *testing.T) {
	db := &DB{}
	if err := db.CommitState("0xtest"); err != nil {
		t.Fatalf("CommitState: %v", err)
	}
}
