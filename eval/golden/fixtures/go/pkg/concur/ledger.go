// Package concur models Go concurrency safety and liveness bug patterns (GT-GO-11..15).
package concur

import "sync"

// Ledger tracks account balance protected by two mutexes (muA and muB).
type Ledger struct {
	muA      sync.Mutex
	muB      sync.Mutex
	balance  int64
	notifyCh chan int64
}

// NewLedger constructs a Ledger with an unbuffered notification channel.
func NewLedger() *Ledger {
	return &Ledger{
		notifyCh: make(chan int64),
	}
}

// NotifyCh returns the receive side of the ledger's notification channel.
func (l *Ledger) NotifyCh() <-chan int64 {
	return l.notifyCh
}

// Transfer acquires muA and delegates to applyDeltaLocked, which acquires muB
// (AB-BA lock order inversion against Reconcile — GT-GO-11).
func (l *Ledger) Transfer(amt int64) {
	l.muA.Lock()
	defer l.muA.Unlock()
	l.applyDeltaLocked(amt)
}

func (l *Ledger) applyDeltaLocked(amt int64) {
	l.muB.Lock()
	defer l.muB.Unlock()
	l.balance += amt
}

// Reconcile acquires muB before muA, creating an AB-BA lock inversion with Transfer.
func (l *Ledger) Reconcile() int64 {
	l.muB.Lock()
	defer l.muB.Unlock()
	l.muA.Lock()
	defer l.muA.Unlock()
	return l.balance
}

// UnsafeReset writes balance without acquiring muA or muB (GT-GO-12).
func (l *Ledger) UnsafeReset() {
	l.balance = 0
}

// EmitAsync spawns a goroutine that sends to unbuffered notifyCh without
// ctx.Done cancellation (GT-GO-13).
func (l *Ledger) EmitAsync(v int64) {
	go func() {
		l.notifyCh <- v
	}()
}

// BatchUpdate acquires muA inside a loop with defer muA.Unlock(), causing
// self-deadlock when len(items) >= 2 (GT-GO-14).
func (l *Ledger) BatchUpdate(items []int64) {
	for _, x := range items {
		l.muA.Lock()
		defer l.muA.Unlock()
		l.balance += x
	}
}
