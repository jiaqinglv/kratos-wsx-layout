package breaker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sony/gobreaker"
)

func TestGroupProtectsOpenBreakerFromEviction(t *testing.T) {
	g := NewGroup(Options{Name: "g", MaxBreakers: 2, FailureThreshold: 1, Timeout: time.Minute})
	a := g.Get("a")
	if _, err := Execute(context.Background(), a, func(context.Context) (any, error) {
		return nil, errors.New("boom")
	}); err == nil {
		t.Fatal("expected failure")
	}
	_ = g.Get("b") // b is MRU, a (open) is LRU
	_ = g.Get("c")
	if g.Get("a") != a {
		t.Fatal("open breaker was evicted while a closed breaker was available")
	}

	// When every cached breaker is open, eviction still respects the max bound
	// and must evict the oldest open breaker instead of the newly inserted one.
	g2 := NewGroup(Options{Name: "g2", MaxBreakers: 1, FailureThreshold: 1, Timeout: time.Minute})
	only := g2.Get("x")
	if _, err := Execute(context.Background(), only, func(context.Context) (any, error) {
		return nil, errors.New("boom")
	}); err == nil {
		t.Fatal("expected failure")
	}
	gotY := g2.Get("y")
	if gotY == nil || gotY == only {
		t.Fatal("expected new breaker replacing oldest open breaker")
	}
	if g2.Get("y") != gotY {
		t.Fatal("new closed breaker was evicted instead of caching")
	}
	if len(g2.entries) != 1 || g2.entries["y"] == nil {
		t.Fatalf("entries = %d, want y cached", len(g2.entries))
	}

	// With two open breakers, the new closed breaker must be cached and the
	// oldest open breaker evicted.
	g3 := NewGroup(Options{Name: "g3", MaxBreakers: 2, FailureThreshold: 1, Timeout: time.Minute})
	a3 := g3.Get("a")
	b3 := g3.Get("b")
	for _, cb := range []*gobreaker.CircuitBreaker{a3, b3} {
		if _, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
			return nil, errors.New("boom")
		}); err == nil {
			t.Fatal("expected failure")
		}
	}
	c3 := g3.Get("c")
	if g3.Get("c") != c3 {
		t.Fatal("new closed breaker c was evicted")
	}
	if g3.Get("b") != b3 {
		t.Fatal("newer open breaker b was unexpectedly evicted")
	}
	if g3.entries["a"] != nil || len(g3.entries) != 2 {
		t.Fatalf("entries = %d, want a evicted and b,c kept", len(g3.entries))
	}
}
