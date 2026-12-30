package cache

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheInvalidateDuringLoadSkipsStaleWrite(t *testing.T) {
	store := NewMemoryStore()
	c := New[string](store, Options{Namespace: "test", TTL: time.Minute})
	ctx := context.Background()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	result := make(chan struct {
		value string
		err   error
	}, 1)
	go func() {
		value, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return "old", nil
			}
			return "new", nil
		})
		result <- struct {
			value string
			err   error
		}{value: value, err: err}
	}()

	<-started
	invalidateDone := make(chan error, 1)
	go func() { invalidateDone <- c.Invalidate(ctx, "k") }()
	close(release)
	got := <-result
	if got.err != nil || got.value != "old" {
		t.Fatalf("first GetOrLoad() = %q, %v", got.value, got.err)
	}
	if err := <-invalidateDone; err != nil {
		t.Fatalf("Invalidate() error = %v", err)
	}

	// 失效发生在加载期间，旧结果不应写回缓存，下次必须重新加载。
	value, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) {
		calls.Add(1)
		return "new", nil
	})
	if err != nil || value != "new" {
		t.Fatalf("second GetOrLoad() = %q, %v", value, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("loader calls = %d, want 2", calls.Load())
	}
}
