package cache

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/redis/go-redis/v9"
)

type scriptedStore struct {
	gets []struct {
		val []byte
		ok  bool
		err error
	}
	sets int
}

func (s *scriptedStore) Get(_ context.Context, _ string) ([]byte, bool, error) {
	if len(s.gets) == 0 {
		return nil, false, nil
	}
	next := s.gets[0]
	s.gets = s.gets[1:]
	return next.val, next.ok, next.err
}
func (s *scriptedStore) Set(context.Context, string, []byte, time.Duration) error {
	s.sets++
	return nil
}
func (s *scriptedStore) Delete(context.Context, string) error { return nil }

func TestCacheExtraBranches(t *testing.T) {
	ctx := context.Background()
	// defaults with nil store
	c := New[string](nil, Options{})
	if c.store == nil || c.opts.TTL != 5*time.Minute || c.opts.NegativeTTL != 30*time.Second || c.opts.NegativeError == nil {
		t.Fatalf("defaults = %+v", c.opts)
	}
	if c.fullKey("k") != "k" {
		t.Fatalf("fullKey(no namespace) = %q", c.fullKey("k"))
	}
	// RedisStore error path
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close()
	store := NewRedisStore(client)
	if _, _, err := store.Get(ctx, "k"); err == nil {
		t.Fatal("RedisStore.Get(closed) error = nil")
	}
	_ = client.Close()

	// double-check second get returns value
	ss := &scriptedStore{gets: []struct {
		val []byte
		ok  bool
		err error
	}{
		{nil, false, nil},
		{[]byte(`{"value":"cached"}`), true, nil},
	}}
	c2 := New[string](ss, Options{TTL: time.Minute})
	got, err := c2.GetOrLoad(ctx, "k", func(context.Context) (string, error) { t.Fatal("loader called"); return "", nil })
	if err != nil || got != "cached" {
		t.Fatalf("GetOrLoad(double-check hit) = %q, %v", got, err)
	}
	// double-check second get returns error
	ss2 := &scriptedStore{gets: []struct {
		val []byte
		ok  bool
		err error
	}{
		{nil, false, nil},
		{nil, false, errors.New("store down")},
	}}
	c3 := New[string](ss2, Options{TTL: time.Minute})
	if got, err := c3.GetOrLoad(ctx, "k", func(context.Context) (string, error) { return "v", nil }); err != nil || got != "v" {
		t.Fatalf("GetOrLoad(second get error) = %q, %v; want loader fallback", got, err)
	}
	// json.Marshal error for unsupported value type
	c4 := New[func()](nil, Options{TTL: time.Minute})
	if _, err := c4.GetOrLoad(ctx, "fn", func(context.Context) (func(), error) {
		return func() {}, nil
	}); err == nil {
		t.Fatal("GetOrLoad(unmarshalable) error = nil")
	}
	// setRaw marshal error with invalid RawMessage
	if err := c2.setRaw(ctx, "bad", envelope{Value: json.RawMessage("{bad")}, time.Second); err == nil {
		t.Fatal("setRaw(invalid raw message) error = nil")
	}
}

type failingSetStore struct {
	setErr error
}

func (s *failingSetStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, nil
}
func (s *failingSetStore) Set(context.Context, string, []byte, time.Duration) error {
	return s.setErr
}
func (s *failingSetStore) Delete(context.Context, string) error { return nil }

func TestCacheWriteBackErrorObservable(t *testing.T) {
	ctx := context.Background()
	setErr := errors.New("write failed")
	var gotKey string
	var gotErr error
	c := New[string](&failingSetStore{setErr: setErr}, Options{
		TTL:         time.Minute,
		NegativeTTL: time.Minute,
		OnError: func(key string, err error) {
			gotKey = key
			gotErr = err
		},
	})
	got, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) { return "v", nil })
	if err != nil || got != "v" {
		t.Fatalf("GetOrLoad() = %q, %v", got, err)
	}
	if gotKey != "k" || !errors.Is(gotErr, setErr) {
		t.Fatalf("OnError = %q, %v", gotKey, gotErr)
	}
	gotKey, gotErr = "", nil
	notFound := kerrors.NotFound("X", "missing")
	if _, err := c.GetOrLoad(ctx, "neg", func(context.Context) (string, error) { return "", notFound }); !errors.Is(err, notFound) {
		t.Fatalf("negative GetOrLoad() error = %v", err)
	}
	if gotKey != "neg" || !errors.Is(gotErr, setErr) {
		t.Fatalf("negative OnError = %q, %v", gotKey, gotErr)
	}
	// nil OnError is still safe when write-back fails
	c2 := New[string](&failingSetStore{setErr: setErr}, Options{TTL: time.Minute})
	if got, err := c2.GetOrLoad(ctx, "k", func(context.Context) (string, error) { return "v", nil }); err != nil || got != "v" {
		t.Fatalf("GetOrLoad(nil OnError) = %q, %v", got, err)
	}
}
