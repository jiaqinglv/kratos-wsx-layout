package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type failingGetStore struct {
	getErr error
	sets   atomic.Int32
}

func (s *failingGetStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, s.getErr
}
func (s *failingGetStore) Set(context.Context, string, []byte, time.Duration) error {
	s.sets.Add(1)
	return nil
}
func (s *failingGetStore) Delete(context.Context, string) error { return nil }

type cancelAfterCheckCtx struct {
	context.Context
	calls atomic.Int32
}

func (c *cancelAfterCheckCtx) Err() error {
	if c.calls.Add(1) <= 1 {
		return nil
	}
	return context.Canceled
}

func TestCacheGetReadFailureFallsBackToLoader(t *testing.T) {
	store := &failingGetStore{getErr: errors.New("store read failed")}
	var reported []error
	c := New[string](store, Options{
		TTL: time.Minute,
		OnError: func(_ string, err error) {
			reported = append(reported, err)
		},
	})
	value, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		return "fresh", nil
	})
	if err != nil || value != "fresh" {
		t.Fatalf("GetOrLoad(read error) = %q, %v; want loader fallback", value, err)
	}
	if store.sets.Load() != 1 {
		t.Fatalf("sets = %d, want 1", store.sets.Load())
	}
	if len(reported) != 1 || !errors.Is(reported[0], store.getErr) {
		t.Fatalf("reported = %v, want read error", reported)
	}
}

func TestCacheGateImmediateCancelAndSecondNegative(t *testing.T) {
	c := New[string](NewMemoryStore(), Options{TTL: time.Minute, NegativeTTL: time.Minute})
	// nil context is accepted.
	if v, err := c.GetOrLoad(nil, "nilctx", func(context.Context) (string, error) { return "v", nil }); err != nil || v != "v" {
		t.Fatalf("GetOrLoad(nil ctx) = %q, %v", v, err)
	}
	if err := c.Invalidate(nil, "nilctx"); err != nil { //nolint:staticcheck
		t.Fatalf("Invalidate(nil ctx) error = %v", err)
	}
	// Already canceled context short-circuits before loader.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.GetOrLoad(canceled, "k", func(context.Context) (string, error) {
		t.Fatal("loader called with canceled ctx")
		return "", nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetOrLoad(canceled) error = %v", err)
	}
	if err := c.Invalidate(canceled, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Invalidate(canceled) error = %v", err)
	}
	// Context canceled after gate acquire pre-check releases the gate.
	custom := &cancelAfterCheckCtx{Context: context.Background()}
	if _, err := c.GetOrLoad(custom, "post", func(context.Context) (string, error) {
		t.Fatal("loader called after post-acquire cancel")
		return "", nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetOrLoad(post-acquire cancel) error = %v", err)
	}
	// Second check hits negative cache entry.
	store := NewMemoryStore()
	_ = store.Set(context.Background(), "neg2", []byte(`{"negative":true}`), time.Minute)
	ss := &scriptedStore{gets: []struct {
		val []byte
		ok  bool
		err error
	}{
		{nil, false, nil},
		{[]byte(`{"negative":true}`), true, nil},
	}}
	c2 := New[string](ss, Options{TTL: time.Minute})
	if _, err := c2.GetOrLoad(context.Background(), "neg2", func(context.Context) (string, error) {
		t.Fatal("loader called on negative double-check")
		return "", nil
	}); !errors.Is(err, c2.opts.NegativeError) {
		t.Fatalf("GetOrLoad(second negative) error = %v", err)
	}
}

func TestCacheGateContextCancellationWhileWaiting(t *testing.T) {
	c := New[string](NewMemoryStore(), Options{TTL: time.Minute})
	started := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
			close(started)
			<-release
			return "value", nil
		})
		firstDone <- err
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) {
		t.Fatal("second loader called")
		return "", nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetOrLoad(waiting canceled) error = %v", err)
	}
	if err := c.Invalidate(ctx, "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Invalidate(waiting canceled) error = %v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first GetOrLoad() error = %v", err)
	}
	if err := c.Invalidate(context.Background(), "k"); err != nil {
		t.Fatalf("Invalidate(after load) error = %v", err)
	}
}

func TestCacheOnErrorReentrantWithoutDeadlock(t *testing.T) {
	setErr := errors.New("write failed")
	done := make(chan struct{})
	var cache *Cache[string]
	var reentered atomic.Bool
	cache = New[string](&failingSetStore{setErr: setErr}, Options{
		TTL: time.Minute,
		OnError: func(key string, err error) {
			if errors.Is(err, setErr) && !reentered.Swap(true) {
				// Re-entering the same key must not deadlock on the gate.
				if invErr := cache.Invalidate(context.Background(), key); invErr != nil {
					t.Errorf("reentrant Invalidate() error = %v", invErr)
				}
				close(done)
			}
		},
	})
	got, err := cache.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		return "v", nil
	})
	if err != nil || got != "v" {
		t.Fatalf("GetOrLoad() = %q, %v", got, err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("OnError reentrant callback deadlocked")
	}
}
