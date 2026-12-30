package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/breaker"
	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/middleware"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHTTPRetryBodyLimit(t *testing.T) {
	if got := (&HTTPClient{opts: Options{}}).maxRetryBodyBytes(); got != defaultMaxRetryBodyBytes {
		t.Fatalf("default max retry body = %d", got)
	}
	if got := (&HTTPClient{opts: Options{MaxRetryBodyBytes: -1}}).maxRetryBodyBytes(); got != defaultMaxRetryBodyBytes {
		t.Fatalf("negative max retry body = %d", got)
	}
	if got := (&HTTPClient{opts: Options{MaxRetryBodyBytes: 7}}).maxRetryBodyBytes(); got != 7 {
		t.Fatalf("custom max retry body = %d", got)
	}

	const payload = "1234567890"
	t.Run("known length over limit skips buffering and retry", func(t *testing.T) {
		var calls atomic.Int32
		var gotBody string
		body := &trackingBody{reader: strings.NewReader(payload)}
		c := NewHTTP(Options{
			MaxRetries:        2,
			RetryBackoff:      time.Millisecond,
			MaxRetryBodyBytes: 4,
			Logger:            discardLogger(),
			BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				data, _ := io.ReadAll(req.Body)
				gotBody = string(data)
				_ = req.Body.Close()
				return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
		})
		req := httptest.NewRequest(http.MethodPut, "http://example.test/known", nil)
		req.Body = body
		req.ContentLength = int64(len(payload))
		_, err := c.Do(context.Background(), req)
		if err == nil {
			t.Fatal("Do() error = nil")
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if gotBody != payload {
			t.Fatalf("body = %q, want %q", gotBody, payload)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("close count = %d, want 1", body.closed.Load())
		}
	})

	t.Run("unknown length over limit replays full body once", func(t *testing.T) {
		var calls atomic.Int32
		var gotBody string
		body := &trackingBody{reader: strings.NewReader(payload)}
		c := NewHTTP(Options{
			MaxRetries:        2,
			RetryBackoff:      time.Millisecond,
			MaxRetryBodyBytes: 4,
			Logger:            discardLogger(),
			BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				data, _ := io.ReadAll(req.Body)
				gotBody = string(data)
				_ = req.Body.Close()
				return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
		})
		req := httptest.NewRequest(http.MethodPut, "http://example.test/unknown", nil)
		req.Body = body
		req.ContentLength = 0
		_, err := c.Do(context.Background(), req)
		if err == nil {
			t.Fatal("Do() error = nil")
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if gotBody != payload {
			t.Fatalf("body = %q, want %q", gotBody, payload)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("close count = %d, want 1", body.closed.Load())
		}
	})

	t.Run("unknown length under limit retries with body", func(t *testing.T) {
		var calls atomic.Int32
		var bodies []string
		body := &trackingBody{reader: strings.NewReader("abc")}
		c := NewHTTP(Options{
			MaxRetries:        2,
			RetryBackoff:      time.Millisecond,
			MaxRetryBodyBytes: 10,
			Logger:            discardLogger(),
			BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				n := calls.Add(1)
				data, _ := io.ReadAll(req.Body)
				bodies = append(bodies, string(data))
				_ = req.Body.Close()
				if n == 1 {
					return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}),
		})
		req := httptest.NewRequest(http.MethodPut, "http://example.test/retry", nil)
		req.Body = body
		req.ContentLength = 0
		resp, err := c.Do(context.Background(), req)
		if err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		_ = resp.Body.Close()
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
		if len(bodies) != 2 || bodies[0] != "abc" || bodies[1] != "abc" {
			t.Fatalf("bodies = %q", bodies)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("close count = %d, want 1", body.closed.Load())
		}
	})

	t.Run("body read error closes body", func(t *testing.T) {
		body := &trackingBody{reader: failingReader{}}
		c := NewHTTP(Options{MaxRetries: 1, Logger: discardLogger()})
		req := httptest.NewRequest(http.MethodPut, "http://example.test/read", nil)
		req.Body = body
		_, err := c.Do(context.Background(), req)
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Reason() != "HTTP_REQUEST_BODY" {
			t.Fatalf("Do() error = %v", err)
		}
		if body.closed.Load() != 1 {
			t.Fatalf("close count = %d, want 1", body.closed.Load())
		}
	})
}

func TestHTTPClientTimeoutCountsBreakerFailure(t *testing.T) {
	var calls atomic.Int32
	c := NewHTTP(Options{
		Timeout:          5 * time.Millisecond,
		BreakerEnabled:   true,
		BreakerThreshold: 2,
		BreakerTimeout:   time.Minute,
		Logger:           discardLogger(),
		BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}),
	})
	for i := 0; i < 2; i++ {
		_, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, "http://example.test/slow", nil))
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() != upstreamTimeoutReason {
			t.Fatalf("timeout %d error = %v", i, err)
		}
		if appErr.Message() != upstreamTimeoutMessage {
			t.Fatalf("timeout message = %q", appErr.Message())
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout %d lost deadline cause: %v", i, err)
		}
	}
	_, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, "http://example.test/slow", nil))
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Reason() != "CIRCUIT_OPEN" {
		t.Fatalf("third error = %v, want CIRCUIT_OPEN", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestHTTPClientCallerCancellationNotBreakerFailure(t *testing.T) {
	t.Run("caller cancel", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		c := NewHTTP(Options{
			Timeout:          time.Second,
			BreakerEnabled:   true,
			BreakerThreshold: 1,
			BreakerTimeout:   time.Minute,
			Logger:           discardLogger(),
			BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
		})
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := c.Do(ctx, httptest.NewRequest(http.MethodGet, "http://example.test/cancel", nil))
			errCh <- err
		}()
		<-started
		cancel()
		err := <-errCh
		var appErr *errs.Error
		if errors.As(err, &appErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled error = %v", err)
		}
		resp, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, "http://example.test/cancel", nil))
		if err != nil {
			t.Fatalf("follow-up error = %v", err)
		}
		_ = resp.Body.Close()
	})

	t.Run("caller deadline", func(t *testing.T) {
		var calls atomic.Int32
		c := NewHTTP(Options{
			Timeout:          time.Second,
			BreakerEnabled:   true,
			BreakerThreshold: 1,
			BreakerTimeout:   time.Minute,
			Logger:           discardLogger(),
			BaseTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		_, err := c.Do(ctx, httptest.NewRequest(http.MethodGet, "http://example.test/deadline", nil))
		var appErr *errs.Error
		if errors.As(err, &appErr) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("parent deadline error = %v", err)
		}
		resp, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, "http://example.test/deadline", nil))
		if err != nil {
			t.Fatalf("follow-up error = %v", err)
		}
		_ = resp.Body.Close()
	})
}

func TestGRPCClientTimeoutCountsBreakerFailure(t *testing.T) {
	opts := Options{
		Timeout:          5 * time.Millisecond,
		BreakerThreshold: 2,
		BreakerTimeout:   time.Minute,
	}
	chain := middleware.Chain(
		timeoutMiddleware(opts),
		breaker.Middleware(opts.breakerOptions("grpc-timeout-test")),
		normalizeErrorMiddleware(),
	)
	handler := chain(func(ctx context.Context, req any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	for i := 0; i < 2; i++ {
		_, err := handler(context.Background(), nil)
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() != upstreamTimeoutReason {
			t.Fatalf("grpc timeout %d error = %v", i, err)
		}
	}
	_, err := handler(context.Background(), nil)
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Reason() != "CIRCUIT_OPEN" {
		t.Fatalf("grpc third error = %v, want CIRCUIT_OPEN", err)
	}
}

func TestGRPCClientTimeoutMappingBranches(t *testing.T) {
	t.Run("status deadline maps to stable error", func(t *testing.T) {
		opts := Options{Timeout: 5 * time.Millisecond}
		handler := timeoutMiddleware(opts)(func(ctx context.Context, req any) (any, error) {
			<-ctx.Done()
			return nil, status.Error(codes.DeadlineExceeded, "upstream secret")
		})
		_, err := handler(context.Background(), nil)
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() != upstreamTimeoutReason {
			t.Fatalf("status deadline error = %v", err)
		}
		if strings.Contains(appErr.Message(), "secret") {
			t.Fatalf("timeout message leaked details: %q", appErr.Message())
		}
	})

	t.Run("caller cancel keeps semantics", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		opts := Options{
			Timeout:          time.Second,
			BreakerThreshold: 1,
			BreakerTimeout:   time.Minute,
		}
		chain := middleware.Chain(
			timeoutMiddleware(opts),
			breaker.Middleware(opts.breakerOptions("grpc-cancel-test")),
			normalizeErrorMiddleware(),
		)
		handler := chain(func(ctx context.Context, req any) (any, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return "ok", nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := handler(ctx, nil)
			errCh <- err
		}()
		<-started
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled error = %v", err)
		}
		reply, err := handler(context.Background(), nil)
		if err != nil || reply != "ok" {
			t.Fatalf("follow-up reply=%v err=%v", reply, err)
		}
	})

	t.Run("retry backoff timeout maps error", func(t *testing.T) {
		opts := Options{Timeout: 5 * time.Millisecond}
		chain := middleware.Chain(
			timeoutMiddleware(opts),
			retryUnaryMiddleware(Options{MaxRetries: 2, RetryBackoff: time.Second, RetryNonIdempotent: true}),
		)
		handler := chain(func(context.Context, any) (any, error) {
			return nil, errs.ServiceUnavailable("UNAVAILABLE", "down")
		})
		_, err := handler(context.Background(), nil)
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() != upstreamTimeoutReason {
			t.Fatalf("retry timeout error = %v", err)
		}
	})
}

func TestMapClientTimeoutErrorBranches(t *testing.T) {
	if err := mapClientTimeoutError(context.Background(), nil); err != nil {
		t.Fatalf("nil error = %v", err)
	}
	plain := errors.New("plain")
	if err := mapClientTimeoutError(nil, plain); err != plain {
		t.Fatalf("nil ctx error = %v", err)
	}
	if err := mapClientTimeoutError(context.Background(), plain); err != plain {
		t.Fatalf("no timeout info error = %v", err)
	}
	if !isDeadlineError(context.DeadlineExceeded) || !isDeadlineError(status.Error(codes.DeadlineExceeded, "x")) || isDeadlineError(plain) {
		t.Fatal("isDeadlineError classification wrong")
	}

	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := withClientTimeout(parent, time.Second)
	cancelParent()
	if err := mapClientTimeoutError(ctx, context.DeadlineExceeded); errors.As(err, new(*errs.Error)) {
		t.Fatalf("parent canceled error was mapped: %v", err)
	}
	cancel()

	fresh, cancelFresh := withClientTimeout(context.Background(), time.Hour)
	if err := mapClientTimeoutError(fresh, context.DeadlineExceeded); errors.As(err, new(*errs.Error)) {
		t.Fatalf("active context error was mapped: %v", err)
	}
	cancelFresh()

	expired, cancelExpired := withClientTimeout(context.Background(), time.Millisecond)
	defer cancelExpired()
	<-expired.Done()
	if err := mapClientTimeoutError(expired, plain); err != plain {
		t.Fatalf("non-deadline error = %v", err)
	}
	mapped := mapClientTimeoutError(expired, context.DeadlineExceeded)
	var appErr *errs.Error
	if !errors.As(mapped, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() != upstreamTimeoutReason {
		t.Fatalf("mapped timeout error = %v", mapped)
	}
	if again := mapClientTimeoutError(expired, mapped); again != mapped {
		t.Fatalf("mapped timeout not idempotent: %v", again)
	}
}
