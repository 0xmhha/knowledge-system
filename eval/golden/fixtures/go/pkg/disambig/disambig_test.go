package disambig_test

import (
	"testing"

	"example.com/cks-golden/pkg/disambig/core"
	"example.com/cks-golden/pkg/disambig/core/vm"
	"example.com/cks-golden/pkg/disambig/crypto/bn256/cloudflare"
	"example.com/cks-golden/pkg/disambig/engine"
	"example.com/cks-golden/pkg/disambig/metrics"
	"example.com/cks-golden/pkg/disambig/tx"
)

func TestDisambigFixtures(t *testing.T) {
	if !vm.RunBn256Pairing([]byte{1, 2, 3}) {
		t.Fatal("expected google PairingCheck to return true")
	}
	if bn256.PairingCheck([][]byte{{1}}) {
		t.Fatal("expected cloudflare PairingCheck to require >1 point")
	}

	gen := core.SetupGenesisBlock(100)
	if _, err := gen.MarshalJSON(); err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}

	fast := engine.NewFastExecutor()
	if err := engine.RunBatch(fast, [][]byte{[]byte("tx1"), []byte("tx2")}); err != nil {
		t.Fatalf("RunBatch: %v", err)
	}
	if fast.Applied != 2 {
		t.Fatalf("Applied = %d, want 2", fast.Applied)
	}

	sig := make([]byte, 64)
	if !tx.ValidateSender([]byte("msg"), sig) {
		t.Fatal("expected ValidateSender true")
	}

	snap := metrics.Snapshot()
	if _, ok := snap["txpool.pending"]; !ok {
		t.Fatal("expected txpool.pending metric registered")
	}
	if _, ok := snap["p2p.peers"]; !ok {
		t.Fatal("expected p2p.peers metric registered")
	}
}
