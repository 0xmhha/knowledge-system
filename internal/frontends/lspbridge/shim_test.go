package lspbridge

import "testing"

func TestShimReexports(t *testing.T) {
	r := NewRouter(RouterOptions{})
	defer func() { _ = r.Close() }()
	if DefaultMaxSessions <= 0 {
		t.Fatalf("DefaultMaxSessions = %d, want > 0", DefaultMaxSessions)
	}
	if r.ActiveSessions() != 0 || r.PeakSessions() != 0 {
		t.Fatalf("expected 0 active/peak sessions on fresh router")
	}
	if _, ok := DefaultServerSpecs()["ts"]; !ok {
		t.Fatal("expected ts spec in DefaultServerSpecs()")
	}
}
