package lock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type errorLocker struct{}

func (errorLocker) Acquire(context.Context, string, time.Duration) (ReleaseFunc, bool, error) {
	return nil, false, errors.New("lock error")
}

func TestLockExtraBranches(t *testing.T) {
	ctx := context.Background()
	// default ttl memory
	mem := NewMemoryLocker()
	release, ok, err := mem.Acquire(ctx, "k", 0)
	if err != nil || !ok {
		t.Fatalf("Memory Acquire(default ttl) ok=%v err=%v", ok, err)
	}
	_ = release(ctx)

	// redis default ttl, error path, stale release
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	rl := NewRedisLocker(client)
	release, ok, err = rl.Acquire(ctx, "k", 0)
	if err != nil || !ok {
		t.Fatalf("Redis Acquire(default ttl) ok=%v err=%v", ok, err)
	}
	_ = release(ctx)
	// release when key missing
	if err := release(ctx); err != nil {
		t.Fatalf("stale release error = %v", err)
	}
	mr.Close()
	if _, _, err := rl.Acquire(ctx, "k", time.Second); err == nil {
		t.Fatal("Redis Acquire(closed) error = nil")
	}
	_ = client.Close()
	// WithLock acquire error
	if err := WithLock(ctx, errorLocker{}, "k", time.Second, func(context.Context) error { return nil }); err == nil {
		t.Fatal("WithLock(error locker) error = nil")
	}
	// MemoryLocker honors canceled context
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err := mem.Acquire(canceled, "k", time.Second); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("Memory Acquire(canceled) ok=%v err=%v", ok, err)
	}
	if _, ok, err := mem.Acquire(nil, "k2", time.Second); err != nil || !ok { //nolint:staticcheck
		t.Fatalf("Memory Acquire(nil ctx) ok=%v err=%v", ok, err)
	}
}

func TestLockTokenGenerationFailure(t *testing.T) {
	ctx := context.Background()
	orig := newToken
	defer func() { newToken = orig }()

	genErr := errors.New("entropy failed")
	newToken = func() (string, error) { return "", genErr }

	mem := NewMemoryLocker()
	for _, acquire := range []struct {
		name string
		call func() (bool, error)
	}{
		{"MemoryLocker.AcquireLease", func() (bool, error) {
			_, ok, err := mem.AcquireLease(ctx, "k", time.Second)
			return ok, err
		}},
		{"MemoryLocker.Acquire", func() (bool, error) {
			_, ok, err := mem.Acquire(ctx, "k", time.Second)
			return ok, err
		}},
	} {
		ok, err := acquire.call()
		if ok || !errors.Is(err, ErrTokenGeneration) || !errors.Is(err, genErr) {
			t.Fatalf("%s = ok %v, err %v; want ErrTokenGeneration wrapping entropy error", acquire.name, ok, err)
		}
	}
	if len(mem.locks) != 0 {
		t.Fatalf("memory locks partially mutated on token failure: %v", mem.locks)
	}

	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	rl := NewRedisLocker(client)
	if _, ok, err := rl.AcquireLease(ctx, "k", time.Second); ok || !errors.Is(err, ErrTokenGeneration) {
		t.Fatalf("RedisLocker.AcquireLease = ok %v, err %v", ok, err)
	}
	if _, ok, err := rl.Acquire(ctx, "k", time.Second); ok || !errors.Is(err, ErrTokenGeneration) {
		t.Fatalf("RedisLocker.Acquire = ok %v, err %v", ok, err)
	}
	if mr.Exists("lock:k") {
		t.Fatal("Redis lock key created despite token generation failure")
	}

	// 返回空 token 但无错误时也必须拒绝。
	newToken = func() (string, error) { return "", nil }
	if _, ok, err := mem.AcquireLease(ctx, "k", time.Second); ok || !errors.Is(err, ErrTokenGeneration) {
		t.Fatalf("MemoryLocker.AcquireLease(empty token) = ok %v, err %v", ok, err)
	}
	if _, ok, err := rl.AcquireLease(ctx, "k", time.Second); ok || !errors.Is(err, ErrTokenGeneration) {
		t.Fatalf("RedisLocker.AcquireLease(empty token) = ok %v, err %v", ok, err)
	}
}
