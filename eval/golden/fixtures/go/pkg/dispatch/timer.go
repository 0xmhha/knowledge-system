package dispatch

import (
	"sync/atomic"
	"time"
)

// RoundTimer schedules a consensus round timeout callback via time.AfterFunc.
type RoundTimer struct {
	fired atomic.Bool
}

// Arm schedules onTimeout to fire after d using stdlib time.AfterFunc.
func (t *RoundTimer) Arm(d time.Duration) *time.Timer {
	return time.AfterFunc(d, t.onTimeout)
}

func (t *RoundTimer) onTimeout() {
	t.fired.Store(true)
}

// Fired reports whether the timer callback has executed.
func (t *RoundTimer) Fired() bool {
	return t.fired.Load()
}
