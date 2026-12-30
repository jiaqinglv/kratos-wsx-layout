package ratelimit

import (
	"context"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	kratosratelimit "github.com/go-kratos/kratos/v3/middleware/ratelimit"
)

func TestLimiterTokenBucket(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := New(10, 2)
	limiter.now = func() time.Time { return now }
	limiter.last = now

	for i := 0; i < 2; i++ {
		done, err := limiter.Allow()
		if err != nil {
			t.Fatalf("Allow() #%d error = %v", i, err)
		}
		done(kratosratelimit.DoneInfo{})
	}
	if _, err := limiter.Allow(); err == nil {
		t.Fatal("Allow() over burst error = nil")
	}
	now = now.Add(150 * time.Millisecond)
	if _, err := limiter.Allow(); err != nil {
		t.Fatalf("Allow() after refill error = %v", err)
	}
}

func TestServerMiddleware(t *testing.T) {
	mw := Server(100, 1)
	handler := mw(func(ctx context.Context, req any) (any, error) { return "ok", nil })
	if _, err := handler(context.Background(), nil); err != nil {
		t.Fatalf("first request error = %v", err)
	}
	if _, err := handler(context.Background(), nil); err == nil || !kerrors.IsTooManyRequests(err) {
		t.Fatalf("second request error = %v, want too many requests", err)
	}
}
