package secrat

import "testing"

func TestSecratSafePaths(t *testing.T) {
	if got := buildFilter("  node-1 "); got != "node-1" {
		t.Fatalf("buildFilter = %q, want node-1", got)
	}

	ks := NewKeyStore("expected-secret")
	if err := ks.Unlock("expected-secret"); err != nil {
		t.Fatalf("Unlock valid: %v", err)
	}

	if cost := CalcEffectiveGasCost(21000, 10); cost != 210000 {
		t.Fatalf("CalcEffectiveGasCost = %d, want 210000", cost)
	}

	pool := NewTxPool()
	pool.SetTip("0x1", 55)
	pool.ReorgReset(false)
	if tip, ok := pool.Tip("0x1"); !ok || tip != 55 {
		t.Fatalf("expected tipCache to retain tip across non-baseFee reorg, got %d (%v)", tip, ok)
	}
}
