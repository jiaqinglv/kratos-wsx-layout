package idempotency

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStoreDoesNotCacheContextCanceled(t *testing.T) {
	store := NewStore(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	if _, err := store.Do(ctx, "k", func(ctx context.Context) (any, error) {
		calls++
		return nil, ctx.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Do(canceled) error = %v", err)
	}

	reply, err := store.Do(context.Background(), "k", func(context.Context) (any, error) {
		calls++
		return "ok", nil
	})
	if err != nil || reply != "ok" {
		t.Fatalf("Do(retry) = %v, %v", reply, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestStoreWaiterRetriesAfterTransientLeaderError(t *testing.T) {
	store := NewStore(time.Minute)
	started := make(chan struct{})
	release := make(chan struct{})
	leaderDone := make(chan error, 1)
	go func() {
		_, err := store.Do(context.Background(), "k", func(context.Context) (any, error) {
			close(started)
			<-release
			return nil, context.DeadlineExceeded
		})
		leaderDone <- err
	}()
	<-started
	waiterDone := make(chan struct {
		value any
		err   error
	}, 1)
	go func() {
		value, err := store.Do(context.Background(), "k", func(context.Context) (any, error) {
			return "retried", nil
		})
		waiterDone <- struct {
			value any
			err   error
		}{value: value, err: err}
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	if err := <-leaderDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("leader error = %v", err)
	}
	got := <-waiterDone
	if got.err != nil || got.value != "retried" {
		t.Fatalf("waiter = %v, %v", got.value, got.err)
	}
}
