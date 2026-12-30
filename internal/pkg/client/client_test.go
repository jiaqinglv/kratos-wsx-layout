package client

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/transport"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestHTTPClientSuccessAndJSON(t *testing.T) {
	var gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("x-md-global-user")
		if r.Header.Get("User-Agent") != "test-agent" {
			t.Errorf("user agent = %q", r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"ok"}`))
	}))
	defer server.Close()

	client := NewHTTP(Options{Timeout: time.Second, UserAgent: "test-agent", Logger: discardLogger()})
	ctx := metadata.NewClientContext(context.Background(), metadata.Metadata{"x-md-global-user": {"u1"}})
	var out struct {
		Name string `json:"name"`
	}
	if err := client.DoJSON(ctx, http.MethodGet, server.URL, nil, &out); err != nil {
		t.Fatalf("DoJSON() error = %v", err)
	}
	if out.Name != "ok" {
		t.Fatalf("out.Name = %q", out.Name)
	}
	if gotHeader != "u1" {
		t.Fatalf("metadata header = %q", gotHeader)
	}
	// nil out and request body
	if err := client.DoJSON(ctx, http.MethodPost, server.URL, map[string]string{"a": "b"}, nil); err != nil {
		t.Fatalf("DoJSON(nil out) error = %v", err)
	}
	// invalid request URL
	if err := client.DoJSON(ctx, http.MethodGet, "://bad", nil, nil); err == nil {
		t.Fatal("DoJSON(bad url) error = nil")
	}
	// decode error
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not-json"))
	}))
	defer badServer.Close()
	if err := client.DoJSON(ctx, http.MethodGet, badServer.URL, nil, &out); err == nil {
		t.Fatal("DoJSON(decode) error = nil")
	}
	// encode error
	if err := client.DoJSON(ctx, http.MethodPost, server.URL, func() {}, nil); err == nil {
		t.Fatal("DoJSON(encode) error = nil")
	}
}

func TestHTTPClientRetryAndErrors(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.URL.Path == "/retry" && n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/notfound" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/too-many" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == "/service" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewHTTP(Options{
		Timeout:      time.Second,
		MaxRetries:   2,
		RetryBackoff: time.Millisecond,
		Logger:       discardLogger(),
	})
	resp, err := client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/retry", nil))
	if err != nil {
		t.Fatalf("Do(retry) error = %v", err)
	}
	_ = resp.Body.Close()
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}

	_, err = client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/notfound", nil))
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Code() != http.StatusNotFound {
		t.Fatalf("not found error = %v", err)
	}
	_, err = client.Do(context.Background(), httptest.NewRequest(http.MethodPost, server.URL+"/bad", strings.NewReader("x")))
	if !errors.As(err, &appErr) || appErr.Code() != http.StatusBadRequest {
		t.Fatalf("bad request error = %v", err)
	}
	_, err = client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/too-many", nil))
	if !errors.As(err, &appErr) || appErr.Code() != http.StatusTooManyRequests {
		t.Fatalf("429 error = %v", err)
	}
	_, err = client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/service", nil))
	if !errors.As(err, &appErr) || appErr.Code() != http.StatusServiceUnavailable {
		t.Fatalf("503 error = %v", err)
	}

	// non-idempotent POST without Idempotency-Key is not retried
	attempts.Store(0)
	_, _ = client.Do(context.Background(), httptest.NewRequest(http.MethodPost, server.URL+"/retry", strings.NewReader("body")))
	if attempts.Load() != 1 {
		t.Fatalf("non-idempotent attempts = %d, want 1", attempts.Load())
	}
	// POST with Idempotency-Key is retried
	attempts.Store(0)
	req := httptest.NewRequest(http.MethodPost, server.URL+"/retry", strings.NewReader("body"))
	req.Header.Set("Idempotency-Key", "k")
	if resp, err := client.Do(context.Background(), req); err != nil {
		t.Fatalf("Do(idempotent post) error = %v", err)
	} else {
		_ = resp.Body.Close()
	}
	if attempts.Load() != 3 {
		t.Fatalf("idempotent post attempts = %d, want 3", attempts.Load())
	}
}

func TestHTTPClientBreaker(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	client := NewHTTP(Options{
		Timeout:          time.Second,
		BreakerEnabled:   true,
		BreakerThreshold: 1,
		BreakerTimeout:   time.Minute,
		Logger:           discardLogger(),
	})
	_, _ = client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL, nil))
	_, err := client.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL, nil))
	if err == nil {
		t.Fatal("expected breaker open error")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	// canceled context during timeout
	client2 := NewHTTP(Options{Timeout: 10 * time.Millisecond, Logger: discardLogger()})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
	}))
	defer slow.Close()
	if _, err := client2.Do(context.Background(), httptest.NewRequest(http.MethodGet, slow.URL, nil)); err == nil {
		t.Fatal("expected timeout error")
	}
	// request body read error
	client3 := NewHTTP(Options{MaxRetries: 1, Logger: discardLogger()})
	req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:1", errReader{})
	if _, err := client3.Do(context.Background(), req); err == nil {
		t.Fatal("expected body read error")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

type clientHeader map[string][]string

func (h clientHeader) Get(k string) string {
	if v := h[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h clientHeader) Set(k, v string) { h[k] = []string{v} }
func (h clientHeader) Add(k, v string) { h[k] = append(h[k], v) }
func (h clientHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}
func (h clientHeader) Values(k string) []string { return h[k] }

type clientTransport struct {
	op     string
	header clientHeader
}

func (c *clientTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (c *clientTransport) Endpoint() string                { return "grpc://x" }
func (c *clientTransport) Operation() string               { return c.op }
func (c *clientTransport) RequestHeader() transport.Header { return c.header }
func (c *clientTransport) ReplyHeader() transport.Header   { return clientHeader{} }

func TestGRPCOptions(t *testing.T) {
	ctx := context.Background()
	if _, err := NewGRPC(ctx, GRPCOptions{}); err == nil {
		t.Fatal("NewGRPC(empty endpoint) error = nil")
	}
	conn, err := NewGRPC(ctx, GRPCOptions{
		Options: Options{
			Timeout:        time.Second,
			MaxRetries:     1,
			RetryBackoff:   time.Millisecond,
			BreakerEnabled: true,
			Logger:         discardLogger(),
		},
		Endpoint:  "127.0.0.1:1",
		Discovery: nil,
	})
	if err != nil {
		t.Fatalf("NewGRPC() error = %v", err)
	}
	_ = conn.Close()
}

func TestRetryUnaryMiddleware(t *testing.T) {
	ctx := transport.NewClientContext(context.Background(), &clientTransport{op: "/svc/GetItem"})
	mw := retryUnaryMiddleware(Options{MaxRetries: 2, RetryBackoff: time.Millisecond})
	calls := 0
	handler := mw(func(ctx context.Context, req any) (any, error) {
		calls++
		if calls < 3 {
			return nil, errs.ServiceUnavailable("UNAVAILABLE", "x")
		}
		return "ok", nil
	})
	reply, err := handler(ctx, nil)
	if err != nil || reply != "ok" || calls != 3 {
		t.Fatalf("reply=%v err=%v calls=%d", reply, err, calls)
	}
	// non-retryable error stops immediately
	calls = 0
	bad := mw(func(ctx context.Context, req any) (any, error) { calls++; return nil, errs.BadRequest("BAD", "x") })
	if _, err := bad(ctx, nil); err == nil || calls != 1 {
		t.Fatalf("non-retryable calls=%d err=%v", calls, err)
	}
	// normalize wraps unknown error
	nmut := normalizeErrorMiddleware()
	if _, err := nmut(func(ctx context.Context, req any) (any, error) { return nil, errors.New("raw") })(ctx, nil); err == nil {
		t.Fatal("normalize error = nil")
	}
	if _, err := nmut(func(ctx context.Context, req any) (any, error) { return "ok", nil })(ctx, nil); err != nil {
		t.Fatalf("normalize ok error = %v", err)
	}
	if normalizeClientError(nil) != nil {
		t.Fatal("normalizeClientError(nil) != nil")
	}
	if normalizeClientError(errs.NotFound("X", "y")) == nil {
		t.Fatal("normalizeClientError(appErr) = nil")
	}
}

func TestHTTPClientEnvelope(t *testing.T) {
	var retryCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"code":200,"status":true,"meta":{},"data":{"name":"env"}}`))
		case "/err":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"status":false,"meta":{},"data":{"reason":"TODO_NOT_FOUND","message":"missing","metadata":{"retry_after":"30"}}}`))
		case "/err-no-meta":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":400,"status":false,"meta":{},"data":{"reason":"BAD","message":"bad"}}`))
		case "/retry":
			retryCalls++
			if retryCalls == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":503,"status":false,"meta":{},"data":{"reason":"UNAVAILABLE","message":"down"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":200,"status":true,"meta":{},"data":{"name":"retried"}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client := NewHTTP(Options{ResponseEnvelope: true, MaxRetries: 1, RetryBackoff: time.Millisecond, Logger: discardLogger()})
	ctx := context.Background()
	var out struct {
		Name string `json:"name"`
	}
	if err := client.DoJSON(ctx, http.MethodGet, server.URL+"/ok", nil, &out); err != nil {
		t.Fatalf("DoJSON(ok) error = %v", err)
	}
	if out.Name != "env" {
		t.Fatalf("out.Name = %q", out.Name)
	}
	if err := client.DoJSON(ctx, http.MethodGet, server.URL+"/err", nil, &out); err == nil {
		t.Fatal("DoJSON(err) error = nil")
	} else {
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != http.StatusNotFound || appErr.Reason() != "TODO_NOT_FOUND" || appErr.Message() != "missing" {
			t.Fatalf("envelope error = %v", err)
		}
		if got := kerrors.FromError(err).Metadata["retry_after"]; got != "30" {
			t.Fatalf("envelope metadata retry_after = %q", got)
		}
	}
	if err := client.DoJSON(ctx, http.MethodGet, server.URL+"/err-no-meta", nil, &out); err == nil {
		t.Fatal("DoJSON(err-no-meta) error = nil")
	} else {
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Reason() != "BAD" {
			t.Fatalf("envelope error no meta = %v", err)
		}
	}
	out.Name = ""
	if err := client.DoJSON(ctx, http.MethodGet, server.URL+"/retry", nil, &out); err != nil {
		t.Fatalf("DoJSON(retry) error = %v", err)
	}
	if out.Name != "retried" || retryCalls != 2 {
		t.Fatalf("out.Name=%q retryCalls=%d", out.Name, retryCalls)
	}
	// nil out and fallback branch of decodeEnvelopeError
	if err := client.DoJSON(ctx, http.MethodGet, server.URL+"/ok", nil, nil); err != nil {
		t.Fatalf("DoJSON(nil out envelope) error = %v", err)
	}
	if err := decodeEnvelopeError(ctx, &http.Response{StatusCode: http.StatusOK}); err == nil {
		t.Fatal("decodeEnvelopeError(200) error = nil")
	}
}
