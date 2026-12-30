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
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	grpcmetadata "google.golang.org/grpc/metadata"
)

func runRetry(t *testing.T, opts Options, ctx context.Context, fn func(context.Context, any) (any, error)) (int, error) {
	t.Helper()
	calls := 0
	handler := retryUnaryMiddleware(opts)(func(ctx context.Context, req any) (any, error) {
		calls++
		return fn(ctx, req)
	})
	_, err := handler(ctx, nil)
	return calls, err
}

func TestGRPCRetryPolicy(t *testing.T) {
	opts := Options{MaxRetries: 2, RetryBackoff: time.Millisecond}
	svcErr := func(context.Context, any) (any, error) {
		return nil, errs.ServiceUnavailable("UNAVAILABLE", "down")
	}

	// 非幂等写默认不重试。
	createCtx := transport.NewClientContext(context.Background(), &clientTransport{op: "/todo.v1.TodoService/CreateTodo"})
	if calls, err := runRetry(t, opts, createCtx, svcErr); err == nil || calls != 1 {
		t.Fatalf("CreateTodo calls=%d err=%v, want 1", calls, err)
	}
	// 空 operation 且无标记也不重试。
	if calls, err := runRetry(t, opts, context.Background(), svcErr); err == nil || calls != 1 {
		t.Fatalf("empty operation calls=%d err=%v, want 1", calls, err)
	}
	// 只读类 operation 默认重试。
	getCtx := transport.NewClientContext(context.Background(), &clientTransport{op: "/todo.v1.TodoService/GetTodo"})
	if calls, err := runRetry(t, opts, getCtx, svcErr); err == nil || calls != 3 {
		t.Fatalf("GetTodo calls=%d err=%v, want 3", calls, err)
	}
	// 无斜杠方法名与各类只读前缀。
	for _, op := range []string{"GetTodo", "/svc/ListTodos", "/svc/BatchGet", "/svc/Health"} {
		ctx := transport.NewClientContext(context.Background(), &clientTransport{op: op})
		if !shouldRetryGRPC(ctx, opts) {
			t.Fatalf("operation %q should be retryable", op)
		}
	}
	if isIdempotentOperation("/svc/CreateTodo") || isIdempotentOperation("") {
		t.Fatal("write operation marked idempotent")
	}

	// 显式 Idempotency-Key：client metadata、gRPC outgoing metadata、transport header。
	mdCtx := metadata.NewClientContext(createCtx, metadata.Metadata{"idempotency-key": {"k"}})
	if calls, err := runRetry(t, opts, mdCtx, svcErr); err == nil || calls != 3 {
		t.Fatalf("metadata idempotency key calls=%d err=%v, want 3", calls, err)
	}
	outCtx := grpcmetadata.NewOutgoingContext(createCtx, grpcmetadata.Pairs("idempotency-key", "k"))
	if calls, err := runRetry(t, opts, outCtx, svcErr); err == nil || calls != 3 {
		t.Fatalf("outgoing idempotency key calls=%d err=%v, want 3", calls, err)
	}
	headerCtx := transport.NewClientContext(context.Background(), &clientTransport{
		op:     "/todo.v1.TodoService/CreateTodo",
		header: clientHeader{"x-idempotency-key": {"k"}},
	})
	if calls, err := runRetry(t, opts, headerCtx, svcErr); err == nil || calls != 3 {
		t.Fatalf("header idempotency key calls=%d err=%v, want 3", calls, err)
	}
	// 仅空白值不算幂等标记。
	blankCtx := metadata.NewClientContext(createCtx, metadata.Metadata{"idempotency-key": {"   "}})
	if calls, _ := runRetry(t, opts, blankCtx, svcErr); calls != 1 {
		t.Fatalf("blank idempotency key calls=%d, want 1", calls)
	}
	// 没有 transport 上下文时仍可通过 metadata 标记重试。
	plainCtx := metadata.NewClientContext(context.Background(), metadata.Metadata{"x-idempotency-key": {"k"}})
	if calls, _ := runRetry(t, opts, plainCtx, svcErr); calls != 3 {
		t.Fatalf("plain context metadata calls=%d, want 3", calls)
	}

	// 显式重试 operation 列表（完整名、方法后缀，忽略空项）。
	optList := opts
	optList.RetryableOperations = []string{"", "/todo.v1.TodoService/CreateTodo", "CreateOther"}
	if !shouldRetryGRPC(createCtx, optList) {
		t.Fatal("full RetryableOperations match failed")
	}
	otherCtx := transport.NewClientContext(context.Background(), &clientTransport{op: "/svc/CreateOther"})
	if !shouldRetryGRPC(otherCtx, optList) {
		t.Fatal("suffix RetryableOperations match failed")
	}
	if shouldRetryGRPC(createCtx, Options{RetryableOperations: []string{"CreateOther"}}) {
		t.Fatal("unexpected RetryableOperations match")
	}

	// RetryNonIdempotent 允许写操作重试。
	optAll := opts
	optAll.RetryNonIdempotent = true
	if calls, _ := runRetry(t, optAll, createCtx, svcErr); calls != 3 {
		t.Fatalf("RetryNonIdempotent calls=%d, want 3", calls)
	}

	// RetryPredicate 优先于默认策略。
	optPred := opts
	optPred.RetryPredicate = func(operation string) bool { return operation == "/svc/CreateOther" }
	if calls, _ := runRetry(t, optPred, otherCtx, svcErr); calls != 3 {
		t.Fatalf("RetryPredicate(true) calls=%d, want 3", calls)
	}
	optPred.RetryPredicate = func(string) bool { return false }
	if calls, _ := runRetry(t, optPred, getCtx, svcErr); calls != 1 {
		t.Fatalf("RetryPredicate(false) calls=%d, want 1", calls)
	}

	// 熔断错误不重试。
	if retryableGRPCError(errs.ServiceUnavailable("CIRCUIT_OPEN", "open")) {
		t.Fatal("retryableGRPCError(CIRCUIT_OPEN) = true")
	}
}

func TestRetryWithBreakerPerAttempt(t *testing.T) {
	ctx := transport.NewClientContext(context.Background(), &clientTransport{op: "/svc/GetItem"})
	opts := Options{MaxRetries: 5, RetryBackoff: time.Millisecond}
	calls := 0
	chain := middleware.Chain(
		retryUnaryMiddleware(opts),
		breaker.Middleware(breaker.Options{Name: "test", FailureThreshold: 2, Timeout: time.Minute}),
	)
	handler := chain(func(context.Context, any) (any, error) {
		calls++
		return nil, errs.ServiceUnavailable("UNAVAILABLE", "down")
	})
	_, err := handler(ctx, nil)
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Reason() != "CIRCUIT_OPEN" {
		t.Fatalf("error = %v, want CIRCUIT_OPEN", err)
	}
	if calls != 2 {
		t.Fatalf("handler calls = %d, want 2 (retries counted as breaker failures)", calls)
	}
}

func TestHTTPBreakerIsolation(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			aCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/b":
			bCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	c := NewHTTP(Options{
		BreakerEnabled:   true,
		BreakerThreshold: 1,
		BreakerTimeout:   time.Minute,
		Logger:           discardLogger(),
	})
	_, _ = c.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/a", nil))
	_, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/a", nil))
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Reason() != "CIRCUIT_OPEN" {
		t.Fatalf("second /a error = %v, want CIRCUIT_OPEN", err)
	}
	if aCalls.Load() != 1 {
		t.Fatalf("/a calls = %d, want 1", aCalls.Load())
	}
	// 同一 host 的其他路径不受影响。
	resp, err := c.Do(context.Background(), httptest.NewRequest(http.MethodGet, server.URL+"/b", nil))
	if err != nil {
		t.Fatalf("/b error = %v", err)
	}
	_ = resp.Body.Close()
	// 其他 host 的相同路径也不受影响。
	resp, err = c.Do(context.Background(), httptest.NewRequest(http.MethodGet, other.URL+"/a", nil))
	if err != nil {
		t.Fatalf("other host /a error = %v", err)
	}
	_ = resp.Body.Close()
	if bCalls.Load() != 2 {
		t.Fatalf("isolated calls = %d, want 2", bCalls.Load())
	}
}

func TestEnvelopeStatusOnHTTP2xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/fail":
			_, _ = w.Write([]byte(`{"code":409,"status":false,"meta":{"request_id":"r1"},"data":{"reason":"CONFLICT_BIZ","message":"already exists","metadata":{"retry_after":"1"}}}`))
		case "/fail-no-meta":
			_, _ = w.Write([]byte(`{"code":0,"status":false}`))
		case "/fail-only-reason":
			_, _ = w.Write([]byte(`{"code":200,"status":false,"meta":{},"data":{"reason":"ONLY_REASON","message":""}}`))
		case "/bad-json":
			_, _ = w.Write([]byte(`not-json`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"status":true,"data":null}`))
		}
	}))
	defer server.Close()
	c := NewHTTP(Options{ResponseEnvelope: true, Logger: discardLogger()})
	ctx := context.Background()

	var out struct {
		Name string `json:"name"`
	}
	err := c.DoJSON(ctx, http.MethodGet, server.URL+"/fail", nil, &out)
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Code() != http.StatusConflict || appErr.Reason() != "CONFLICT_BIZ" || appErr.Message() != "already exists" {
		t.Fatalf("err=%v type=%T code=%d reason=%q msg=%q", err, err, appErr.Code(), appErr.Reason(), appErr.Message())
	}
	if got := kerrors.FromError(err).Metadata["retry_after"]; got != "1" {
		t.Fatalf("metadata retry_after = %q", got)
	}

	if err := c.DoJSON(ctx, http.MethodGet, server.URL+"/fail-no-meta", nil, &out); err == nil {
		t.Fatal("invalid envelope error = nil")
	}
	err = c.DoJSON(ctx, http.MethodGet, server.URL+"/fail-only-reason", nil, &out)
	if !errors.As(err, &appErr) || appErr.Reason() != "ONLY_REASON" {
		t.Fatalf("reason-only envelope error = %v", err)
	}
	if err := c.DoJSON(ctx, http.MethodGet, server.URL+"/bad-json", nil, &out); err == nil {
		t.Fatal("malformed envelope error = nil")
	}
}

type failingReadCloser struct{}

func (failingReadCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (failingReadCloser) Close() error             { return nil }

func TestDecodeEnvelopeResponseReadError(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusOK, Body: failingReadCloser{}}
	if err := decodeEnvelopeResponse(context.Background(), resp, nil); err == nil {
		t.Fatal("read error = nil")
	}
}

func TestNormalizeEnvelopeError(t *testing.T) {
	appErr := errs.NotFound("APP", "app")
	if got := normalizeEnvelopeError(appErr); got != appErr {
		t.Fatalf("app error = %v, want original", got)
	}
	kerr := kerrors.New(503, "UPSTREAM", "down").WithMetadata(map[string]string{"retry_after": "5"})
	got := normalizeEnvelopeError(kerr)
	var mapped *errs.Error
	if !errors.As(got, &mapped) || mapped.Code() != 503 || mapped.Reason() != "UPSTREAM" || mapped.Message() != "down" {
		t.Fatalf("kratos error = %v", got)
	}
	if kerrors.FromError(got).Metadata["retry_after"] != "5" {
		t.Fatalf("metadata = %v", kerrors.FromError(got).Metadata)
	}
	if got := normalizeEnvelopeError(kerrors.New(500, "NO_META", "x")); kerrors.FromError(got).Metadata != nil {
		t.Fatalf("no metadata = %v", kerrors.FromError(got).Metadata)
	}
	if got := normalizeEnvelopeError(nil); got != nil {
		t.Fatalf("nil error = %v", got)
	}
	plain := errors.New("plain")
	gotPlain := normalizeEnvelopeError(plain)
	var normalized *errs.Error
	if !errors.As(gotPlain, &normalized) || normalized.Code() != http.StatusInternalServerError || normalized.Reason() != "HTTP_DECODE_RESPONSE" {
		t.Fatalf("plain error = %v, want normalized *errs.Error", gotPlain)
	}
	if !errors.Is(gotPlain, plain) {
		t.Fatalf("normalized error lost cause: %v", gotPlain)
	}
}

func TestHTTPRetryPolicyUsesUnifiedOptions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	run := func(method, path string, opts Options) int {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		opts.Logger = discardLogger()
		c := NewHTTP(opts)
		_, _ = c.Do(context.Background(), httptest.NewRequest(method, srv.URL+path, strings.NewReader("body")))
		return int(calls.Load())
	}
	base := Options{MaxRetries: 2, RetryBackoff: time.Millisecond}
	// POST 默认不重试。
	if calls := run(http.MethodPost, "/retry", base); calls != 1 {
		t.Fatalf("POST default calls = %d, want 1", calls)
	}
	// RetryPredicate 按 HTTP path operation 放行。
	pred := base
	pred.RetryPredicate = func(op string) bool { return op == "/retry" }
	if calls := run(http.MethodPost, "/retry", pred); calls != 3 {
		t.Fatalf("POST predicate calls = %d, want 3", calls)
	}
	predFalse := base
	predFalse.RetryPredicate = func(string) bool { return false }
	if calls := run(http.MethodGet, "/retry", predFalse); calls != 1 {
		t.Fatalf("GET predicate(false) calls = %d, want 1", calls)
	}
	// RetryNonIdempotent 放行写操作。
	nonIdem := base
	nonIdem.RetryNonIdempotent = true
	if calls := run(http.MethodPost, "/retry", nonIdem); calls != 3 {
		t.Fatalf("POST RetryNonIdempotent calls = %d, want 3", calls)
	}
	// RetryableOperations 支持路径 operation、方法名与 "METHOD path"。
	for _, allowed := range []string{"/retry", "POST", "POST /retry"} {
		ops := base
		ops.RetryableOperations = []string{allowed}
		if calls := run(http.MethodPost, "/retry", ops); calls != 3 {
			t.Fatalf("POST RetryableOperations(%q) calls = %d, want 3", allowed, calls)
		}
	}
	ops := base
	ops.RetryableOperations = []string{"/other"}
	if calls := run(http.MethodPost, "/retry", ops); calls != 1 {
		t.Fatalf("POST RetryableOperations(other) calls = %d, want 1", calls)
	}
	// 空 operation/target 分支。
	req := httptest.NewRequest(http.MethodPost, server.URL, nil)
	req.URL = nil
	if shouldRetryHTTP(Options{RetryNonIdempotent: true}, req) != true {
		t.Fatal("shouldRetryHTTP(nil URL) = false")
	}
	// 真实服务器请求断言 URL 非 nil 时行为一致。
	if shouldRetryHTTP(base, httptest.NewRequest(http.MethodGet, server.URL+"/retry", nil)) != true {
		t.Fatal("shouldRetryHTTP(GET) = false")
	}
	if shouldRetryHTTP(base, httptest.NewRequest(http.MethodPost, server.URL+"/retry", nil)) != false {
		t.Fatal("shouldRetryHTTP(POST) = true")
	}
}

func TestIdempotentRequestAndOperationMatching(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete} {
		if !idempotentRequest(httptest.NewRequest(method, "http://example.com", nil)) {
			t.Fatalf("idempotentRequest(%s) = false", method)
		}
	}
	if idempotentRequest(httptest.NewRequest(http.MethodPost, "http://example.com", nil)) {
		t.Fatal("idempotentRequest(POST) = true")
	}
	postKey := httptest.NewRequest(http.MethodPost, "http://example.com", nil)
	postKey.Header.Set("Idempotency-Key", "k")
	if !idempotentRequest(postKey) {
		t.Fatal("idempotentRequest(POST+key) = false")
	}
	for _, op := range []string{"/svc/GetTodo", "/svc/ListTodos", "/svc/QueryTodo", "/svc/FindTodo", "/svc/SearchTodo", "/svc/CountTodo", "/svc/ExistsTodo", "/svc/ReadTodo", "/svc/WatchTodo", "/svc/BatchGet", "/svc/BatchGetTodos", "/svc/HeadTodo", "/svc/HealthCheck", "/svc/CheckHealth"} {
		if !isIdempotentOperation(op) {
			t.Fatalf("isIdempotentOperation(%q) = false", op)
		}
	}
	for _, op := range []string{"/svc/Checkout", "/svc/checkout", "/svc/BatchCreate", "/svc/CreateTodo", ""} {
		if isIdempotentOperation(op) {
			t.Fatalf("isIdempotentOperation(%q) = true", op)
		}
	}
	if got := splitCamelWords(""); got != nil {
		t.Fatalf("splitCamelWords(empty) = %v", got)
	}
}

func TestStreamEOFNotNormalizedOrCountedAsBreakerFailure(t *testing.T) {
	if err := normalizeClientError(io.EOF); !errors.Is(err, io.EOF) {
		t.Fatalf("normalizeClientError(EOF) = %v", err)
	}
	wrappedEOF := errors.Join(errors.New("stream end"), io.EOF)
	if err := normalizeClientError(wrappedEOF); !errors.Is(err, io.EOF) {
		t.Fatalf("normalizeClientError(wrapped EOF) = %v", err)
	}
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		if err := normalizeClientError(ctxErr); !errors.Is(err, ctxErr) {
			t.Fatalf("normalizeClientError(%v) = %v", ctxErr, err)
		}
	}
	opts := Options{BreakerEnabled: true, BreakerThreshold: 1, BreakerTimeout: time.Minute}
	bo := opts.breakerOptions("stream-test")
	if bo.IsSuccessful == nil || !bo.IsSuccessful(io.EOF) || !bo.IsSuccessful(context.Canceled) || !bo.IsSuccessful(errs.NotFound("X", "y")) {
		t.Fatal("breaker IsSuccessful misclassified non-failures")
	}
	if bo.IsSuccessful(errs.InternalServer("X", "boom")) {
		t.Fatal("breaker IsSuccessful(500) = true")
	}
	ctx := transport.NewClientContext(context.Background(), &clientTransport{op: "/svc/Watch"})
	mw := breaker.Middleware(bo)
	chain := middleware.Chain(mw, normalizeErrorMiddleware())
	handler := chain(func(context.Context, any) (any, error) { return nil, io.EOF })
	for i := 0; i < 3; i++ {
		if _, err := handler(ctx, nil); !errors.Is(err, io.EOF) {
			t.Fatalf("stream recv %d err = %v, want EOF", i, err)
		}
	}
	// 熔断器未打开。
	okHandler := chain(func(context.Context, any) (any, error) { return "ok", nil })
	if reply, err := okHandler(ctx, nil); err != nil || reply != "ok" {
		t.Fatalf("stream after EOF reply=%v err=%v", reply, err)
	}
}
