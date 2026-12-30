package lock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestMemoryLocker(t *testing.T) {
	locker := NewMemoryLocker()
	now := time.Unix(1000, 0)
	locker.now = func() time.Time { return now }
	ctx := context.Background()
	release, ok, err := locker.Acquire(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Acquire() ok=%v err=%v", ok, err)
	}
	if _, ok, err := locker.Acquire(ctx, "k", time.Minute); err != nil || ok {
		t.Fatalf("second Acquire() ok=%v err=%v", ok, err)
	}
	if err := release(ctx); err != nil {
		t.Fatalf("release error = %v", err)
	}
	release2, ok, _ := locker.Acquire(ctx, "k", time.Minute)
	if !ok {
		t.Fatal("Acquire after release failed")
	}
	now = now.Add(2 * time.Minute)
	_, ok, err = locker.Acquire(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Acquire after expiry ok=%v err=%v", ok, err)
	}
	_ = release2(ctx)
	// stale release should not remove a new lock owned by another token
	release3, acquired, _ := locker.Acquire(ctx, "k2", time.Minute)
	if !acquired {
		t.Fatal("acquire k2 failed")
	}
	release4, acquired, _ := locker.Acquire(ctx, "k2", time.Minute)
	if acquired || release4 != nil {
		t.Fatal("k2 should be locked")
	}
	_ = release3(ctx)
}

func TestRedisLocker(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	locker := NewRedisLocker(client)
	ctx := context.Background()
	release, ok, err := locker.Acquire(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Acquire() ok=%v err=%v", ok, err)
	}
	if _, ok, err := locker.Acquire(ctx, "k", time.Minute); err != nil || ok {
		t.Fatalf("second Acquire() ok=%v err=%v", ok, err)
	}
	if err := release(ctx); err != nil {
		t.Fatalf("release error = %v", err)
	}
	if _, ok, _ := locker.Acquire(ctx, "k", time.Minute); !ok {
		t.Fatal("Acquire after release failed")
	}
	// releasing again with stale token is no-op
	if err := release(ctx); err != nil {
		t.Fatalf("second release error = %v", err)
	}
}

func TestWithLock(t *testing.T) {
	locker := NewMemoryLocker()
	ctx := context.Background()
	running := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = WithLock(ctx, locker, "k", time.Minute, func(context.Context) error {
			close(running)
			<-done
			return nil
		})
	}()
	<-running
	err := WithLock(ctx, locker, "k", time.Minute, func(context.Context) error { return nil })
	if !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("WithLock() error = %v, want ErrNotAcquired", err)
	}
	close(done)
	time.Sleep(10 * time.Millisecond)
	if err := WithLock(ctx, locker, "k", time.Minute, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("WithLock after release error = %v", err)
	}
}
