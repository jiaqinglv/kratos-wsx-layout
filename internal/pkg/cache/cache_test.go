package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/redis/go-redis/v9"
)

func TestMemoryStore(t *testing.T) {
	store := NewMemoryStore()
	now := time.Unix(1000, 0)
	store.now = func() time.Time { return now }
	ctx := context.Background()
	if _, ok, err := store.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("Get(missing) = ok:%v err:%v", ok, err)
	}
	if err := store.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	val, ok, err := store.Get(ctx, "k")
	if err != nil || !ok || string(val) != "v" {
		t.Fatalf("Get() = %q, %v, %v", val, ok, err)
	}
	val[0] = 'x'
	val2, _, _ := store.Get(ctx, "k")
	if string(val2) != "v" {
		t.Fatal("Get() did not copy value")
	}
	now = now.Add(2 * time.Minute)
	if _, ok, _ := store.Get(ctx, "k"); ok {
		t.Fatal("expired entry still present")
	}
	_ = store.Set(ctx, "k2", []byte("v2"), 0)
	if _, ok, _ := store.Get(ctx, "k2"); !ok {
		t.Fatal("zero ttl entry missing")
	}
	if err := store.Delete(ctx, "k2"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, ok, _ := store.Get(ctx, "k2"); ok {
		t.Fatal("deleted entry still present")
	}
}

func TestRedisStore(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := NewRedisStore(client)
	ctx := context.Background()
	if _, ok, err := store.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("Get(missing) = %v, %v", ok, err)
	}
	if err := store.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	val, ok, err := store.Get(ctx, "k")
	if err != nil || !ok || string(val) != "v" {
		t.Fatalf("Get() = %q, %v, %v", val, ok, err)
	}
	if err := store.Delete(ctx, "k"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, ok, _ := store.Get(ctx, "k"); ok {
		t.Fatal("deleted entry present")
	}
}

func TestCacheGetOrLoadSingleflight(t *testing.T) {
	c := New[string](NewMemoryStore(), Options{Namespace: "test", TTL: time.Minute})
	var calls atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			v, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
				calls.Add(1)
				time.Sleep(10 * time.Millisecond)
				return "value", nil
			})
			if err != nil {
				t.Errorf("GetOrLoad() error = %v", err)
			}
			results[i] = v
		}(i)
	}
	close(start)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}
	for _, v := range results {
		if v != "value" {
			t.Fatalf("result = %q", v)
		}
	}
	// second call comes from cache
	v, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		t.Fatal("loader called on cache hit")
		return "", nil
	})
	if err != nil || v != "value" {
		t.Fatalf("cached = %q, %v", v, err)
	}
	if err := c.Invalidate(context.Background(), "k"); err != nil {
		t.Fatalf("Invalidate() error = %v", err)
	}
}

func TestCacheNegativeAndErrors(t *testing.T) {
	c := New[string](NewMemoryStore(), Options{TTL: time.Minute, NegativeTTL: time.Minute})
	notFound := kerrors.NotFound("X", "missing")
	calls := 0
	_, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		calls++
		return "", notFound
	})
	if err == nil {
		t.Fatal("expected not found")
	}
	_, err = c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		calls++
		return "v", nil
	})
	if err == nil || calls != 1 {
		t.Fatalf("negative cache err=%v calls=%d", err, calls)
	}
	// other error not cached
	boom := errors.New("boom")
	_, err = c.GetOrLoad(context.Background(), "other", func(context.Context) (string, error) { return "", boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	v, err := c.GetOrLoad(context.Background(), "other", func(context.Context) (string, error) { return "ok", nil })
	if err != nil || v != "ok" {
		t.Fatalf("GetOrLoad after non-cached error = %q, %v", v, err)
	}
	// corrupt cache payload is ignored
	store := NewMemoryStore()
	_ = store.Set(context.Background(), "bad", []byte("not-json"), time.Minute)
	c2 := New[string](store, Options{TTL: time.Minute})
	v, err = c2.GetOrLoad(context.Background(), "bad", func(context.Context) (string, error) { return "fresh", nil })
	if err != nil || v != "fresh" {
		t.Fatalf("corrupt cache = %q, %v", v, err)
	}
	// store error path
	if err := store.Set(context.Background(), "badjson", []byte(`{"value":123}`), time.Minute); err != nil {
		t.Fatalf("Set error = %v", err)
	}
	if _, err := c2.GetOrLoad(context.Background(), "badjson", func(context.Context) (string, error) { return "fresh", nil }); err != nil {
		t.Fatalf("invalid value cache error = %v", err)
	}
}
