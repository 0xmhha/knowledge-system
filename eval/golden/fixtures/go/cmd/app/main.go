// Command app wires all reachable production entry points for the Track A Go
// golden fixtures so SSA/VTA reaches LiveBFT while leaving UnusedMockEngine
// unreachable.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"example.com/cks-golden/pkg/concur"
	"example.com/cks-golden/pkg/disambig/core"
	"example.com/cks-golden/pkg/disambig/core/vm"
	"example.com/cks-golden/pkg/disambig/engine"
	"example.com/cks-golden/pkg/disambig/metrics"
	"example.com/cks-golden/pkg/disambig/tx"
	"example.com/cks-golden/pkg/dispatch"
	"example.com/cks-golden/pkg/logic"
	"example.com/cks-golden/pkg/secrat"
)

func main() {
	// pkg/disambig
	_ = vm.RunBn256Pairing([]byte{1})
	gen := core.SetupGenesisBlock(1)
	_, _ = gen.MarshalJSON()
	fast := engine.NewFastExecutor()
	_ = engine.RunBatch(fast, [][]byte{[]byte("tx")})
	_ = tx.ValidateSender([]byte("msg"), make([]byte, 64))
	_ = metrics.Snapshot()

	// pkg/dispatch: wire LiveBFT ONLY (never UnusedMockEngine).
	_ = dispatch.ProcessBlock(dispatch.LiveBFT{}, 1)
	_ = dispatch.DispatchFork("boho", []byte{1})
	hq := dispatch.NewHeaderQueue(4)
	hq.Append(&dispatch.Header{Number: 1, Hash: "0x1"})
	hc := dispatch.NewHashCache(4)
	hc.Record(dispatch.TxHash{1})
	rt := &dispatch.RoundTimer{}
	timer := rt.Arm(time.Millisecond)
	timer.Stop()
	api := dispatch.NewAdminAPI(dispatch.NewBlockChain(dispatch.NewStateProcessor(&dispatch.DB{})))
	_ = api.ImportBlock("0xroot")

	// pkg/concur
	ledger := concur.NewLedger()
	ledger.Transfer(10)
	_ = ledger.Reconcile()
	ledger.BatchUpdate([]int64{1})
	go func() { <-ledger.NotifyCh() }()
	ledger.EmitAsync(5)
	ledger.UnsafeReset()

	bus := concur.NewBus()
	prod := concur.NewEventProducer(bus)
	worker := concur.NewWorker(bus)
	ctx, cancel := context.WithCancel(context.Background())
	go worker.Loop(ctx)
	prod.Publish(concur.Event{Kind: "init", Seq: 1})
	cancel()

	// pkg/logic
	_ = logic.ProcessBlock([]byte("abcd"))
	cache := logic.NewHeaderCache()
	cache.Put("h1", &logic.Header{Height: 1, Extra: "raw"})
	_ = logic.FormatHeaderRPC(cache, "h1")
	em := logic.NewEpochManager(1)
	_ = em.CommitEpoch([]string{"v1"})
	em.ApplyOverride([]string{"v2"})
	_, _ = logic.ParseSnapshot("/nonexistent")
	pool := logic.NewPool(&logic.SubPool{MinSize: 1})
	pool.Reorg([][]byte{[]byte("tx")})

	// pkg/secrat
	_ = (&secrat.GovEngine{MinDeposit: 1}).ValidateProposal("p1")
	_ = secrat.CalcEffectiveGasCost(21000, 1)
	ks := secrat.NewKeyStore("ok")
	_ = ks.Unlock("ok")
	txp := secrat.NewTxPool()
	txp.ReorgReset(false)
	var db *sql.DB
	var req *http.Request
	if db != nil && req != nil {
		_, _ = secrat.HandleAuditSearch(db, req)
	}

	fmt.Println("cks-golden app initialized")
}
