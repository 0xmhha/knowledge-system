package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

type countingVerifierEmbedder struct {
	name        string
	dim         int
	embedCalls  atomic.Int64
	verifyCalls atomic.Int64
	verifyErr   error
	verifyMu    sync.Mutex
	answer      func(s string) []float32
	queryAnswer func(s string) []float32
}

func (f *countingVerifierEmbedder) Name() string        { return f.name }
func (f *countingVerifierEmbedder) Dimension() int      { return f.dim }
func (f *countingVerifierEmbedder) MaxInputTokens() int { return 8192 }
func (f *countingVerifierEmbedder) Identity() types.EmbeddingIdentity {
	return types.EmbeddingIdentity{Provider: "fake", Model: f.name, Dim: f.dim}
}
func (f *countingVerifierEmbedder) Embed(_ context.Context, batch []string) ([][]float32, error) {
	f.embedCalls.Add(int64(len(batch)))
	out := make([][]float32, len(batch))
	for i, s := range batch {
		out[i] = f.answer(s)
	}
	return out, nil
}
func (f *countingVerifierEmbedder) EmbedQuery(_ context.Context, batch []string) ([][]float32, error) {
	f.embedCalls.Add(int64(len(batch)))
	out := make([][]float32, len(batch))
	for i, s := range batch {
		if f.queryAnswer != nil {
			out[i] = f.queryAnswer(s)
		} else {
			out[i] = f.answer(s)
		}
	}
	return out, nil
}
func (f *countingVerifierEmbedder) VerifyIdentity(context.Context) error {
	f.verifyCalls.Add(1)
	f.verifyMu.Lock()
	defer f.verifyMu.Unlock()
	return f.verifyErr
}

func newCountingEmbedder() *countingVerifierEmbedder {
	return &countingVerifierEmbedder{
		name: "fake-qwen3",
		dim:  4,
		answer: func(s string) []float32 {
			return []float32{float32(len(s)), 1, 0, 0}
		},
		queryAnswer: func(s string) []float32 {
			return []float32{float32(len(s)), 0, 1, 0}
		},
	}
}

func TestCache_VerifyIdentityTTLCachesRepeatedHits(t *testing.T) {
	inner := newCountingEmbedder()
	c := NewWithVerifyTTL(inner, 64, DefaultVerifyTTL)
	if c.verifyTTL != DefaultVerifyTTL {
		t.Fatalf("verifyTTL = %v, want %v", c.verifyTTL, DefaultVerifyTTL)
	}

	ctx := context.Background()
	// Initial miss populates cache and runs VerifyIdentity once.
	if _, err := c.Embed(ctx, []string{"repeated query"}); err != nil {
		t.Fatalf("initial Embed: %v", err)
	}
	// 100 repeated cache hits must NOT trigger additional VerifyIdentity calls.
	for i := 0; i < 100; i++ {
		if _, err := c.Embed(ctx, []string{"repeated query"}); err != nil {
			t.Fatalf("hit %d Embed: %v", i, err)
		}
	}
	if got := inner.verifyCalls.Load(); got != 1 {
		t.Fatalf("VerifyIdentity calls across 100 repeated cache hits = %d, want 1", got)
	}
	if got := inner.embedCalls.Load(); got != 1 {
		t.Fatalf("inner Embed calls = %d, want 1", got)
	}
	hits, miss, size := c.Stats()
	if hits != 100 || miss != 1 || size != 1 {
		t.Fatalf("Stats = (%d, %d, %d), want (100, 1, 1)", hits, miss, size)
	}
}

func TestCache_VerifyIdentityTTLExpiryAndFailureNotCached(t *testing.T) {
	inner := newCountingEmbedder()
	c := New(inner, 16)

	var fakeNow atomic.Int64
	base := time.Unix(1700000000, 0)
	fakeNow.Store(base.UnixNano())
	c.now = func() time.Time { return time.Unix(0, fakeNow.Load()) }
	c.SetVerifyTTL(5 * time.Minute)

	ctx := context.Background()
	if _, err := c.EmbedQuery(ctx, []string{"hello"}); err != nil {
		t.Fatalf("EmbedQuery 1: %v", err)
	}
	if got := inner.verifyCalls.Load(); got != 1 {
		t.Fatalf("verifyCalls = %d, want 1", got)
	}

	// Just before TTL expiry: still cached.
	fakeNow.Store(base.Add(4*time.Minute + 59*time.Second).UnixNano())
	if _, err := c.EmbedQuery(ctx, []string{"hello"}); err != nil {
		t.Fatalf("EmbedQuery 2: %v", err)
	}
	if got := inner.verifyCalls.Load(); got != 1 {
		t.Fatalf("verifyCalls before expiry = %d, want 1", got)
	}

	// At/after TTL expiry with an error: must re-check and NOT cache failure.
	fakeNow.Store(base.Add(5 * time.Minute).UnixNano())
	inner.verifyMu.Lock()
	inner.verifyErr = errors.New("model_changed")
	inner.verifyMu.Unlock()

	if _, err := c.EmbedQuery(ctx, []string{"hello"}); err == nil {
		t.Fatal("expected VerifyIdentity error after TTL expiry")
	}
	if got := inner.verifyCalls.Load(); got != 2 {
		t.Fatalf("verifyCalls after expiry = %d, want 2", got)
	}

	// Failure must not be cached: clearing error and retrying immediately re-verifies.
	inner.verifyMu.Lock()
	inner.verifyErr = nil
	inner.verifyMu.Unlock()
	if _, err := c.EmbedQuery(ctx, []string{"hello"}); err != nil {
		t.Fatalf("EmbedQuery recovery: %v", err)
	}
	if got := inner.verifyCalls.Load(); got != 3 {
		t.Fatalf("verifyCalls after recovery = %d, want 3", got)
	}
}

func TestCache_SetVerifyTTLZeroDisablesCaching(t *testing.T) {
	inner := newCountingEmbedder()
	c := New(inner, 8)
	c.SetVerifyTTL(0)

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := c.VerifyIdentity(ctx); err != nil {
			t.Fatalf("VerifyIdentity %d: %v", i, err)
		}
	}
	if got := inner.verifyCalls.Load(); got != 5 {
		t.Fatalf("verifyCalls with TTL=0 = %d, want 5", got)
	}
}

func TestCache_ConcurrentHitsUnderRace(t *testing.T) {
	inner := newCountingEmbedder()
	c := NewWithVerifyTTL(inner, 16, DefaultVerifyTTL)
	ctx := context.Background()
	if _, err := c.Embed(ctx, []string{"seed"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if _, err := c.Embed(ctx, []string{"seed"}); err != nil {
					t.Errorf("concurrent Embed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if got := inner.verifyCalls.Load(); got != 1 {
		t.Fatalf("verifyCalls under concurrent hits = %d, want 1", got)
	}
}
