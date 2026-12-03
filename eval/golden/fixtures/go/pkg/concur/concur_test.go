package concur

import (
	"context"
	"testing"
)

func TestLedgerSafePaths(t *testing.T) {
	l := NewLedger()
	l.Transfer(42)
	if got := l.Reconcile(); got != 42 {
		t.Fatalf("Reconcile() = %d, want 42", got)
	}

	// Single-item BatchUpdate does not trigger the iteration-2 self-deadlock.
	l.BatchUpdate([]int64{8})
	if got := l.Reconcile(); got != 50 {
		t.Fatalf("after BatchUpdate Reconcile() = %d, want 50", got)
	}

	// Drain notifyCh so EmitAsync goroutine completes cleanly without leaking.
	l.EmitAsync(99)
	if v := <-l.NotifyCh(); v != 99 {
		t.Fatalf("NotifyCh() = %d, want 99", v)
	}

	l.UnsafeReset()
	if got := l.Reconcile(); got != 0 {
		t.Fatalf("after UnsafeReset Reconcile() = %d, want 0", got)
	}
}

func TestBusSafePath(t *testing.T) {
	bus := NewBus()
	prod := NewEventProducer(bus)
	worker := NewWorker(bus)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Loop(ctx)
	}()

	prod.Publish(Event{Kind: "block.committed", Seq: 1})
	cancel()
	<-done

	if worker.Handled() != 1 {
		t.Fatalf("Handled() = %d, want 1", worker.Handled())
	}
}
