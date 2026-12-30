package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type cancelOnGetStore struct {
	cancel context.CancelFunc
	err    error
	calls  atomic.Int32
}

func (s *cancelOnGetStore) Get(ctx context.Context, _ string) ([]byte, bool, error) {
	s.calls.Add(1)
	s.cancel()
	return nil, false, s.err
}
func (s *cancelOnGetStore) Set(context.Context, string, []byte, time.Duration) error { return nil }
func (s *cancelOnGetStore) Delete(context.Context, string) error                     { return nil }

func TestCacheCanceledAfterGateOrDuringLoad(t *testing.T) {
	// Canceled after gate acquisition and before loading: loader must not run.
	gotCalls := 0
	ctx, cancel := context.WithCancel(context.Background())
	custom := &cancelAfterNChecks{Context: ctx, limit: 2, cancel: cancel}
	if _, err := New[string](NewMemoryStore(), Options{TTL: time.Minute}).GetOrLoad(custom, "k", func(context.Context) (string, error) {
		gotCalls++
		return "v", nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetOrLoad(post-gate cancel) error = %v", err)
	}
	if gotCalls != 0 {
		t.Fatalf("loader calls = %d, want 0", gotCalls)
	}

	// Canceled inside store.Get: loader skipped and context error not reported to OnError.
	ctx2, cancel2 := context.WithCancel(context.Background())
	store := &cancelOnGetStore{cancel: cancel2, err: context.Canceled}
	var reported []error
	c := New[string](store, Options{
		TTL: time.Minute,
		OnError: func(_ string, err error) {
			reported = append(reported, err)
		},
	})
	if _, err := c.GetOrLoad(ctx2, "k", func(context.Context) (string, error) {
		t.Fatal("loader called after cancellation in store.Get")
		return "", nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetOrLoad(canceled in get) error = %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("OnError reported context cancellation: %v", reported)
	}
}

type cancelAfterNChecks struct {
	context.Context
	limit  int32
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (c *cancelAfterNChecks) Err() error {
	if c.calls.Add(1) > c.limit {
		c.cancel()
		return context.Canceled
	}
	return nil
}
