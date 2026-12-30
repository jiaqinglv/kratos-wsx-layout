package breaker

import (
	"context"
	"errors"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	kerrors "github.com/go-kratos/kratos/v3/errors"
)

func TestDefaultIsSuccessful(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, true},
		{"canceled", context.Canceled, true},
		{"deadline", context.DeadlineExceeded, true},
		{"wrapped canceled", errors.Join(errors.New("wrap"), context.Canceled), true},
		{"biz 400", errs.BadRequest("BAD", "bad"), true},
		{"kratos 404", kerrors.New(404, "NOT_FOUND", "missing"), true},
		{"request timeout", errs.New(408, "TIMEOUT", "timeout"), false},
		{"too many requests", errs.TooManyRequests("LIMIT", "limit"), false},
		{"server error", errs.InternalServer("ERR", "boom"), false},
		{"plain", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultIsSuccessful(tc.err); got != tc.want {
				t.Fatalf("DefaultIsSuccessful(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestBreakerIgnoresCanceledTimeoutAndBusinessErrors(t *testing.T) {
	cb := New(Options{Name: "ignore", FailureThreshold: 2, Timeout: time.Minute})
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := Execute(ctx, cb, func(ctx context.Context) (any, error) {
			return nil, ctx.Err()
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled call err = %v", err)
		}
		if _, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
			return nil, context.DeadlineExceeded
		}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline call err = %v", err)
		}
		if _, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
			return nil, errs.NotFound("NOT_FOUND", "missing")
		}); err == nil {
			t.Fatal("business error = nil")
		}
	}
	reply, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
		return "ok", nil
	})
	if err != nil || reply != "ok" {
		t.Fatalf("breaker tripped by non-dependency errors: reply=%v err=%v", reply, err)
	}

	// 408/429 仍视为依赖失败，可触发熔断。
	cb2 := New(Options{Name: "throttle", FailureThreshold: 1, Timeout: time.Minute})
	_, _ = Execute(context.Background(), cb2, func(context.Context) (any, error) {
		return nil, errs.New(408, "TIMEOUT", "timeout")
	})
	if _, err := Execute(context.Background(), cb2, func(context.Context) (any, error) {
		return "ok", nil
	}); err == nil {
		t.Fatal("expected open circuit after 408")
	}
}

func TestCustomIsSuccessful(t *testing.T) {
	sentinel := errors.New("ignored")
	cb := New(Options{
		Name:             "custom",
		FailureThreshold: 1,
		Timeout:          time.Minute,
		IsSuccessful: func(err error) bool {
			return err == nil || errors.Is(err, sentinel)
		},
	})
	_, _ = Execute(context.Background(), cb, func(context.Context) (any, error) {
		return nil, sentinel
	})
	if _, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
		return "ok", nil
	}); err != nil {
		t.Fatalf("custom success opened circuit: %v", err)
	}
	_, _ = Execute(context.Background(), cb, func(context.Context) (any, error) {
		return nil, errors.New("real")
	})
	if _, err := Execute(context.Background(), cb, func(context.Context) (any, error) {
		return "ok", nil
	}); err == nil {
		t.Fatal("expected open circuit after custom failure")
	}
}

func TestGroupLimitsAndEvicts(t *testing.T) {
	g := NewGroup(Options{Name: "g", MaxBreakers: 2, FailureThreshold: 1})
	a1 := g.Get("a")
	b1 := g.Get("b")
	if g.Get("a") != a1 {
		t.Fatal("Get(a) did not reuse cached breaker")
	}
	c1 := g.Get("c")
	if c1 == nil {
		t.Fatal("Get(c) = nil")
	}
	if g.Get("a") != a1 {
		t.Fatal("recently used breaker a was evicted")
	}
	if g.Get("b") == b1 {
		t.Fatal("least recently used breaker b was not evicted")
	}

	// default MaxBreakers branch
	def := NewGroup(Options{Name: "default"})
	if def.max != defaultMaxBreakers {
		t.Fatalf("default max = %d, want %d", def.max, defaultMaxBreakers)
	}
}

func TestMiddlewareWithoutTransportContext(t *testing.T) {
	mw := Middleware(Options{Name: "client", FailureThreshold: 2})
	calls := 0
	handler := mw(func(ctx context.Context, req any) (any, error) {
		calls++
		return "ok", nil
	})
	reply, err := handler(context.Background(), nil)
	if err != nil || reply != "ok" || calls != 1 {
		t.Fatalf("reply=%v err=%v calls=%d", reply, err, calls)
	}
}
