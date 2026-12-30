package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/i18n"
	"kratos-wsx-layout/internal/pkg/idempotency"
	"kratos-wsx-layout/internal/pkg/response"
	"kratos-wsx-layout/internal/service"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type testHeader map[string][]string

func (h testHeader) Get(key string) string {
	if values := h.Values(key); len(values) > 0 {
		return values[0]
	}
	return ""
}

func (h testHeader) Set(key, value string) { h[key] = []string{value} }

func (h testHeader) Add(key, value string) { h[key] = append(h[key], value) }

func (h testHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for key := range h {
		keys = append(keys, key)
	}
	return keys
}

func (h testHeader) Values(key string) []string {
	for k, values := range h {
		if strings.EqualFold(k, key) {
			return values
		}
	}
	return nil
}

type testTransporter struct {
	kind        transport.Kind
	operation   string
	reqHeader   testHeader
	replyHeader testHeader
	req         *stdhttp.Request
	path        string
}

func (t *testTransporter) Kind() transport.Kind            { return t.kind }
func (t *testTransporter) Endpoint() string                { return "" }
func (t *testTransporter) Operation() string               { return t.operation }
func (t *testTransporter) RequestHeader() transport.Header { return t.reqHeader }
func (t *testTransporter) ReplyHeader() transport.Header   { return t.replyHeader }
func (t *testTransporter) Request() *stdhttp.Request       { return t.req }
func (t *testTransporter) PathTemplate() string            { return t.path }

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestUnaryTimeoutMiddleware(t *testing.T) {
	hasDeadline := func(ctx context.Context, _ any) (any, error) {
		_, ok := ctx.Deadline()
		return ok, nil
	}
	// timeout <= 0 不设置 deadline
	reply, err := unaryTimeoutMiddleware(0)(hasDeadline)(context.Background(), nil)
	if err != nil || reply != false {
		t.Fatalf("timeout 0 reply=%v err=%v", reply, err)
	}
	// 普通一元请求设置 deadline
	mw := unaryTimeoutMiddleware(time.Second)
	reply, err = mw(hasDeadline)(context.Background(), nil)
	if err != nil || reply != true {
		t.Fatalf("unary reply=%v err=%v", reply, err)
	}
	// HTTP 流式 operation 跳过超时
	streamCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:      transport.KindHTTP,
		operation: v1.OperationTodoServiceWatchTodos,
	})
	reply, err = mw(hasDeadline)(streamCtx, nil)
	if err != nil || reply != false {
		t.Fatalf("http stream reply=%v err=%v", reply, err)
	}
	// HTTP 一元 operation 正常设置 deadline
	unaryCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:      transport.KindHTTP,
		operation: v1.OperationTodoServiceCreateTodo,
	})
	reply, err = mw(hasDeadline)(unaryCtx, nil)
	if err != nil || reply != true {
		t.Fatalf("http unary reply=%v err=%v", reply, err)
	}
	// 非 HTTP transport 不属于 HTTP 流式跳过范围
	grpcCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:      transport.KindGRPC,
		operation: v1.OperationTodoServiceWatchTodos,
	})
	reply, err = mw(hasDeadline)(grpcCtx, nil)
	if err != nil || reply != true {
		t.Fatalf("grpc reply=%v err=%v", reply, err)
	}
	// gRPC health 操作跳过一元超时，使用 health.Checker 自身探针超时
	for _, op := range []string{
		"/grpc.health.v1.Health/Check",
		"/grpc.health.v1.Health/List",
		"/grpc.health.v1.Health/Watch",
	} {
		healthCtx := transport.NewServerContext(context.Background(), &testTransporter{
			kind:      transport.KindGRPC,
			operation: op,
		})
		reply, err = mw(hasDeadline)(healthCtx, nil)
		if err != nil || reply != false {
			t.Fatalf("grpc health %s reply=%v err=%v", op, reply, err)
		}
	}
	// 未知 transport kind 仍设置 deadline
	unknownCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:      transport.Kind("custom"),
		operation: v1.OperationTodoServiceCreateTodo,
	})
	reply, err = mw(hasDeadline)(unknownCtx, nil)
	if err != nil || reply != true {
		t.Fatalf("unknown transport reply=%v err=%v", reply, err)
	}
}

func TestUnaryMiddlewaresShareIdempotencyStore(t *testing.T) {
	logger := newTestLogger()
	store := idempotency.NewStore(time.Minute)
	bc := &conf.Bootstrap{
		Idempotency: &conf.Idempotency{Enabled: true, Ttl: durationpb.New(time.Minute)},
	}
	calls := 0
	handler := func(context.Context, any) (any, error) {
		calls++
		return "ok", nil
	}
	h1 := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, store, 0)...)(handler)
	h2 := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, store, 0)...)(handler)
	tr := &testTransporter{
		kind:        transport.KindHTTP,
		operation:   v1.OperationTodoServiceCreateTodo,
		reqHeader:   testHeader{"Idempotency-Key": {"shared-key"}},
		replyHeader: testHeader{},
		req:         httptest.NewRequest(stdhttp.MethodPost, "/v1/todos/create", nil),
	}
	ctx := transport.NewServerContext(context.Background(), tr)
	if reply, err := h1(ctx, nil); err != nil || reply != "ok" {
		t.Fatalf("first call reply=%v err=%v", reply, err)
	}
	if reply, err := h2(ctx, nil); err != nil || reply != "ok" {
		t.Fatalf("second call reply=%v err=%v", reply, err)
	}
	if calls != 1 {
		t.Fatalf("handler called %d times, want 1 (store shared)", calls)
	}
}

func TestHTTPReadyzNotTruncatedByServerTimeout(t *testing.T) {
	logger := newTestLogger()
	checker := health.New(health.Probe{
		Name: "slow",
		Check: func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			// health.Checker 自身包装 2s 探针超时；若存在服务级 1s/短超时会显著缩短剩余时间。
			if !ok || time.Until(deadline) < 1500*time.Millisecond {
				return errors.New("readiness probe context truncated by server timeout")
			}
			select {
			case <-time.After(30 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(10 * time.Millisecond)},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, checker, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/readyz", nil))
	if rec.Code != stdhttp.StatusOK {
		t.Fatalf("readyz status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func errorEnvelopeData(t *testing.T, body response.Body) map[string]any {
	t.Helper()
	data, ok := body.Data.(map[string]any)
	if !ok {
		t.Fatalf("error data = %T", body.Data)
	}
	return data
}

func TestHTTPBindErrorNormalizedEnvelope(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)
	req := httptest.NewRequest(stdhttp.MethodPost, "/v1/todos/create", strings.NewReader("{"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != stdhttp.StatusBadRequest {
		t.Fatalf("bind error status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body response.Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	data := errorEnvelopeData(t, body)
	if body.Code != stdhttp.StatusBadRequest || body.Status ||
		data["reason"] != "CODEC" || data["message"] == "" {
		t.Fatalf("bind error envelope = %+v", body)
	}
}

func TestHTTPRecoveryFilter(t *testing.T) {
	rec := httptest.NewRecorder()
	httpRecoveryFilter(nil)(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) {
		panic("boom")
	})).ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if rec.Code != stdhttp.StatusInternalServerError {
		t.Fatalf("panic status = %d", rec.Code)
	}
	var body response.Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode panic envelope: %v", err)
	}
	data := errorEnvelopeData(t, body)
	if body.Code != stdhttp.StatusInternalServerError || body.Status || data["reason"] != errs.UnknownReason {
		t.Fatalf("panic envelope = %+v", body)
	}
	rec = httptest.NewRecorder()
	httpRecoveryFilter(newTestLogger())(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusNoContent)
	})).ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if rec.Code != stdhttp.StatusNoContent {
		t.Fatalf("normal status = %d", rec.Code)
	}
}

type testRedirectError struct{}

func (testRedirectError) Error() string           { return "redirect" }
func (testRedirectError) Redirect() (string, int) { return "/target", stdhttp.StatusFound }

func TestEncodeError(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodGet, "/", nil)
	encodeError(rec, req, testRedirectError{})
	if rec.Code != stdhttp.StatusFound || rec.Header().Get("Location") != "/target" {
		t.Fatalf("redirect = %d, %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	encodeError(rec, req, errors.New("raw failure"))
	if rec.Code != stdhttp.StatusInternalServerError {
		t.Fatalf("raw error status = %d", rec.Code)
	}
	var body response.Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode raw error: %v", err)
	}
	data := errorEnvelopeData(t, body)
	if data["reason"] != errs.UnknownReason || data["message"] != "Internal server error" {
		t.Fatalf("raw error envelope = %+v", body)
	}
	rec = httptest.NewRecorder()
	encodeError(rec, req, nil)
	if rec.Body.Len() != 0 {
		t.Fatal("nil error wrote body")
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx     context.Context
	recvErr error
	sendErr error
	sent    []any
}

func (f *fakeServerStream) Context() context.Context { return f.ctx }
func (f *fakeServerStream) RecvMsg(any) error        { return f.recvErr }
func (f *fakeServerStream) SendMsg(m any) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, m)
	return nil
}

type testVerifier struct {
	token     string
	principal *auth.Principal
}

func (v testVerifier) Verify(_ context.Context, token string) (*auth.Principal, error) {
	if token == v.token {
		return v.principal, nil
	}
	return nil, errors.New("invalid token")
}

func TestStreamServerInterceptor(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Server: &conf.Server{Grpc: &conf.Server_GRPC{}},
	}
	interceptor := streamServerInterceptor(bc, logger, noop.NewTracerProvider(), nil, nil)
	info := &grpc.StreamServerInfo{FullMethod: "/todo.v1.TodoService/SyncTodos"}

	// 校验逐消息执行：非法请求返回 VALIDATOR BadRequest，合法请求透传
	stream := &fakeServerStream{ctx: context.Background()}
	err := interceptor(nil, stream, info, func(_ any, ss grpc.ServerStream) error {
		if ss.Context() == nil {
			t.Fatal("stream context is nil")
		}
		err := ss.RecvMsg(&v1.GetTodoRequest{Id: "bad"})
		if err == nil {
			t.Fatal("RecvMsg(invalid) error = nil")
		}
		var appErr *errs.Error
		if !errors.As(err, &appErr) || appErr.Code() != stdhttp.StatusBadRequest || appErr.Reason() != "VALIDATOR" {
			t.Fatalf("RecvMsg(invalid) error = %v", err)
		}
		if err := ss.RecvMsg(&v1.GetTodoRequest{Id: uuid.NewString()}); err != nil {
			t.Fatalf("RecvMsg(valid) error = %v", err)
		}
		if err := ss.SendMsg(&v1.GetTodoRequest{Id: "bad"}); err == nil {
			t.Fatal("SendMsg(invalid) error = nil")
		}
		if err := ss.SendMsg(&v1.TodoEvent{Action: "snapshot"}); err != nil {
			t.Fatalf("SendMsg(valid) error = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("interceptor() error = %v", err)
	}

	// 错误归一化
	err = interceptor(nil, &fakeServerStream{ctx: context.Background()}, info,
		func(any, grpc.ServerStream) error { return errors.New("boom") })
	if kratoserrors.FromError(err).Reason != errs.UnknownReason {
		t.Fatalf("normalized error = %v", err)
	}

	// panic 恢复
	err = interceptor(nil, &fakeServerStream{ctx: context.Background()}, info,
		func(any, grpc.ServerStream) error { panic("stream panic") })
	if kratoserrors.FromError(err).Code != stdhttp.StatusInternalServerError {
		t.Fatalf("panic error = %v", err)
	}

	// 认证仍沿用 auth.StreamServer 握手语义
	authBC := &conf.Bootstrap{
		Server: &conf.Server{Grpc: &conf.Server_GRPC{}},
		Auth:   &conf.Auth{Enabled: true},
	}
	authInterceptor := streamServerInterceptor(authBC, logger, noop.NewTracerProvider(), nil,
		testVerifier{token: "tok", principal: &auth.Principal{Subject: "alice", Roles: []string{"admin"}}})
	authCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:        transport.KindGRPC,
		operation:   info.FullMethod,
		reqHeader:   testHeader{"Authorization": {"Bearer tok"}},
		replyHeader: testHeader{},
	})
	if err := authInterceptor(nil, &fakeServerStream{ctx: authCtx}, info, func(_ any, ss grpc.ServerStream) error {
		principal, ok := auth.PrincipalFromContext(ss.Context())
		if !ok || principal.Subject != "alice" {
			t.Fatalf("principal = %+v, ok=%v", principal, ok)
		}
		if got := consts.UserIDFromContext(ss.Context()); got != "alice" {
			t.Fatalf("user_id = %q", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("auth interceptor() error = %v", err)
	}
	unauthCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:        transport.KindGRPC,
		operation:   info.FullMethod,
		reqHeader:   testHeader{},
		replyHeader: testHeader{},
	})
	err = authInterceptor(nil, &fakeServerStream{ctx: unauthCtx}, info,
		func(any, grpc.ServerStream) error { return nil })
	if kratoserrors.FromError(err).Code != stdhttp.StatusUnauthorized {
		t.Fatalf("unauthorized error = %v", err)
	}
}

func TestStreamServerInterceptorRejectsShuttingDown(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{Server: &conf.Server{Grpc: &conf.Server_GRPC{}}}
	interceptor := streamServerInterceptor(bc, logger, noop.NewTracerProvider(), nil, nil)
	info := &grpc.StreamServerInfo{FullMethod: "/todo.v1.TodoService/SyncTodos"}

	resetDefaultStreamTracker(t)
	ShutdownStreams()
	called := false
	err := interceptor(nil, &fakeServerStream{ctx: context.Background()}, info,
		func(any, grpc.ServerStream) error {
			called = true
			return nil
		})
	if called {
		t.Fatal("handler called after shutdown")
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("shutdown stream code = %v, want Unavailable", status.Code(err))
	}

	// 父上下文已取消时返回 Canceled
	resetDefaultStreamTracker(t)
	parentCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err = interceptor(nil, &fakeServerStream{ctx: parentCtx}, info,
		func(any, grpc.ServerStream) error { return nil })
	if status.Code(err) != codes.Canceled {
		t.Fatalf("canceled parent stream code = %v, want Canceled", status.Code(err))
	}
}

func TestValidatingServerStreamErrors(t *testing.T) {
	recvErr := errors.New("recv failed")
	sendErr := errors.New("send failed")
	stream := &validatingServerStream{
		ServerStream: &fakeServerStream{ctx: context.Background(), recvErr: recvErr, sendErr: sendErr},
		ctx:          context.Background(),
	}
	if stream.Context() == nil {
		t.Fatal("Context() = nil")
	}
	if err := stream.RecvMsg(&v1.TodoEvent{}); !errors.Is(err, recvErr) {
		t.Fatalf("RecvMsg error = %v", err)
	}
	if err := stream.SendMsg(&v1.TodoEvent{}); !errors.Is(err, sendErr) {
		t.Fatalf("SendMsg error = %v", err)
	}
	if err := validateStreamMessage("not-proto"); err != nil {
		t.Fatalf("validateStreamMessage(non-proto) error = %v", err)
	}
	if err := validateStreamMessage(proto.Message(&v1.WatchTodosRequest{})); err != nil {
		t.Fatalf("validateStreamMessage(WatchTodosRequest) error = %v", err)
	}

	// 派生 ctx 取消后 RecvMsg/SendMsg 立即返回 Canceled
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := &validatingServerStream{
		ServerStream: &fakeServerStream{ctx: context.Background()},
		ctx:          canceledCtx,
	}
	if err := canceled.RecvMsg(&v1.TodoEvent{}); status.Code(err) != codes.Canceled {
		t.Fatalf("RecvMsg(canceled) code = %v", status.Code(err))
	}
	if err := canceled.SendMsg(&v1.TodoEvent{}); status.Code(err) != codes.Canceled {
		t.Fatalf("SendMsg(canceled) code = %v", status.Code(err))
	}
}

func TestHTTPRecoveryCoversSecurityFiltersAndRouter(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Security: &conf.Security{
			Cors: &conf.Security_Cors{
				Enabled:        true,
				AllowedOrigins: []string{"https://app.example"},
			},
			RequestId: &conf.Security_RequestId{Enabled: true, Header: "X-Request-ID"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)
	srv.HandleFunc("/panic", func(stdhttp.ResponseWriter, *stdhttp.Request) { panic("boom") })
	req := httptest.NewRequest(stdhttp.MethodGet, "/panic", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("X-Request-ID", "req-123")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != stdhttp.StatusInternalServerError {
		t.Fatalf("panic status = %d", rec.Code)
	}
	var body response.Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode panic envelope: %v", err)
	}
	data := errorEnvelopeData(t, body)
	if body.Code != stdhttp.StatusInternalServerError || data["reason"] != errs.UnknownReason {
		t.Fatalf("panic envelope = %+v", body)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") == "" {
		t.Fatal("CORS header missing on recovered panic")
	}
	if rec.Header().Get("X-Request-ID") != "req-123" {
		t.Fatalf("request id header = %q", rec.Header().Get("X-Request-ID"))
	}
}

func TestHTTPErrorLocalization(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)
	req := httptest.NewRequest(stdhttp.MethodGet, "/missing", nil)
	req.Header.Set(i18n.HeaderLanguage, "zh-CN")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != stdhttp.StatusNotFound {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Language"); got != "zh-CN" {
		t.Fatalf("Content-Language = %q", got)
	}
	var body response.Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	data := errorEnvelopeData(t, body)
	if data["reason"] != "NOT_FOUND" || data["message"] != "资源不存在" {
		t.Fatalf("localized data = %v", data)
	}
	if body.Meta["reason"] != nil || body.Meta["message"] != nil {
		t.Fatalf("error info leaked into meta: %v", body.Meta)
	}
}

func TestUnaryGovernanceExemptOperations(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		RateLimit: &conf.RateLimit{Enabled: true, Qps: 0.001, Burst: 3},
		Idempotency: &conf.Idempotency{
			Enabled:  true,
			Required: true,
			Ttl:      durationpb.New(time.Minute),
		},
	}
	calls := 0
	sawDeadline := false
	handler := func(ctx context.Context, _ any) (any, error) {
		calls++
		_, sawDeadline = ctx.Deadline()
		return "ok", nil
	}
	h := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, nil, time.Second)...)(handler)
	businessCtx := func(key string) context.Context {
		tr := &testTransporter{
			kind:        transport.KindGRPC,
			operation:   v1.OperationTodoServiceCreateTodo,
			reqHeader:   testHeader{},
			replyHeader: testHeader{},
		}
		if key != "" {
			tr.reqHeader.Set("Idempotency-Key", key)
		}
		return transport.NewServerContext(context.Background(), tr)
	}

	valid := &v1.GetTodoRequest{Id: uuid.NewString()}
	if reply, err := h(businessCtx("k1"), valid); err != nil || reply != "ok" || !sawDeadline {
		t.Fatalf("business call #1 reply=%v err=%v deadline=%v", reply, err, sawDeadline)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	// 业务请求仍受幂等 required 约束。
	if _, err := h(businessCtx(""), valid); kratoserrors.FromError(err).Reason != "IDEMPOTENCY_KEY_REQUIRED" {
		t.Fatalf("business missing idempotency key error = %v", err)
	}
	// 业务请求仍受校验约束，且校验先于幂等。
	invalid := &v1.GetTodoRequest{Id: "bad-id"}
	if _, err := h(businessCtx(""), invalid); kratoserrors.FromError(err).Reason != "VALIDATOR" {
		t.Fatalf("business invalid request error = %v", err)
	}
	// 令牌耗尽后业务请求仍被限流。
	if _, err := h(businessCtx("k2"), valid); kratoserrors.FromError(err).Reason != "RATELIMIT" {
		t.Fatalf("business rate limited error = %v", err)
	}

	governanceOps := []string{
		"/grpc.health.v1.Health/Check",
		"/grpc.health.v1.Health/List",
		"/grpc.health.v1.Health/Watch",
		"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
		"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo",
	}
	for _, op := range governanceOps {
		t.Run(op, func(t *testing.T) {
			before := calls
			tr := &testTransporter{
				kind:        transport.KindGRPC,
				operation:   op,
				reqHeader:   testHeader{},
				replyHeader: testHeader{},
			}
			ctx := transport.NewServerContext(context.Background(), tr)
			// 无 Idempotency-Key、非法请求、限流已耗尽，仍应直接透传且不设置超时。
			reply, err := h(ctx, invalid)
			if err != nil || reply != "ok" {
				t.Fatalf("exempt op %s reply=%v err=%v", op, reply, err)
			}
			if calls != before+1 {
				t.Fatalf("exempt op %s handler calls = %d, want %d", op, calls, before+1)
			}
			if sawDeadline {
				t.Fatalf("exempt op %s should skip unary timeout", op)
			}
		})
	}
}

func TestUnaryAuthWhitelistForGovernanceOperations(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Auth: &conf.Auth{
			Enabled: true,
			Whitelist: []string{
				"/grpc.health.v1.Health/*",
				"/grpc.reflection.v1.ServerReflection/*",
				"/grpc.reflection.v1alpha.ServerReflection/*",
			},
		},
	}
	h := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, nil, 0)...)(
		func(context.Context, any) (any, error) { return "ok", nil },
	)
	for _, op := range []string{
		"/grpc.health.v1.Health/Check",
		"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
	} {
		ctx := transport.NewServerContext(context.Background(), &testTransporter{
			kind:        transport.KindGRPC,
			operation:   op,
			reqHeader:   testHeader{},
			replyHeader: testHeader{},
		})
		if reply, err := h(ctx, nil); err != nil || reply != "ok" {
			t.Fatalf("whitelisted %s reply=%v err=%v", op, reply, err)
		}
	}
	ctx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:        transport.KindGRPC,
		operation:   v1.OperationTodoServiceCreateTodo,
		reqHeader:   testHeader{},
		replyHeader: testHeader{},
	})
	if _, err := h(ctx, nil); kratoserrors.FromError(err).Reason != "UNAUTHORIZED" {
		t.Fatalf("business operation auth error = %v", err)
	}
}

func TestStreamGovernanceExemptReflection(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		RateLimit: &conf.RateLimit{Enabled: true, Qps: 0.001, Burst: 1},
	}
	h := middleware.Chain(streamMiddlewares(bc, logger, noop.NewTracerProvider(), nil)...)(
		func(context.Context, any) (any, error) { return "ok", nil },
	)
	businessCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:        transport.KindGRPC,
		operation:   v1.OperationTodoServiceSyncTodos,
		reqHeader:   testHeader{},
		replyHeader: testHeader{},
	})
	if _, err := h(businessCtx, nil); err != nil {
		t.Fatalf("first business stream error = %v", err)
	}
	if _, err := h(businessCtx, nil); kratoserrors.FromError(err).Reason != "RATELIMIT" {
		t.Fatalf("second business stream error = %v", err)
	}
	reflectionCtx := transport.NewServerContext(context.Background(), &testTransporter{
		kind:        transport.KindGRPC,
		operation:   "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
		reqHeader:   testHeader{},
		replyHeader: testHeader{},
	})
	if reply, err := h(reflectionCtx, nil); err != nil || reply != "ok" {
		t.Fatalf("reflection stream reply=%v err=%v", reply, err)
	}
}

func TestIdempotencyValidationAndLocalization(t *testing.T) {
	logger := newTestLogger()
	bc := &conf.Bootstrap{
		Idempotency: &conf.Idempotency{
			Enabled: true,
			Ttl:     durationpb.New(time.Minute),
		},
	}
	newCtx := func(key, lang string) context.Context {
		tr := &testTransporter{
			kind:        transport.KindGRPC,
			operation:   v1.OperationTodoServiceCreateTodo,
			reqHeader:   testHeader{"Idempotency-Key": {key}},
			replyHeader: testHeader{},
		}
		if lang != "" {
			tr.reqHeader.Set(i18n.HeaderLanguage, lang)
		}
		return transport.NewServerContext(context.Background(), tr)
	}

	// 校验失败不进入幂等缓存：修正请求复用同一键应成功执行。
	calls := 0
	store := idempotency.NewStore(time.Minute)
	h := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, store, 0)...)(
		func(context.Context, any) (any, error) {
			calls++
			return "ok", nil
		},
	)
	if _, err := h(newCtx("validate-key", "zh-CN"), &v1.GetTodoRequest{Id: "bad-id"}); kratoserrors.FromError(err).Reason != "VALIDATOR" {
		t.Fatalf("invalid first request error = %v", err)
	}
	if calls != 0 {
		t.Fatalf("handler called %d times for invalid request", calls)
	}
	if reply, err := h(newCtx("validate-key", "en"), &v1.GetTodoRequest{Id: uuid.NewString()}); err != nil || reply != "ok" {
		t.Fatalf("valid retry reply=%v err=%v", reply, err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	// 缓存归一化后的未翻译错误，回放时按当前请求语言重新翻译。
	errorCalls := 0
	errorStore := idempotency.NewStore(time.Minute)
	hErr := middleware.Chain(unaryMiddlewares(bc, logger, noop.NewTracerProvider(), nil, nil, errorStore, 0)...)(
		func(context.Context, any) (any, error) {
			errorCalls++
			return nil, errors.New("sensitive-db-host")
		},
	)
	valid := &v1.GetTodoRequest{Id: uuid.NewString()}
	_, err := hErr(newCtx("error-key", "zh-CN"), valid)
	appErr := kratoserrors.FromError(err)
	if appErr.Reason != errs.UnknownReason || appErr.Message != "服务器内部错误" {
		t.Fatalf("zh replay error = %+v", appErr)
	}
	_, err = hErr(newCtx("error-key", "en"), valid)
	appErr = kratoserrors.FromError(err)
	if appErr.Reason != errs.UnknownReason || appErr.Message != "Internal server error" {
		t.Fatalf("en replay error = %+v", appErr)
	}
	if errorCalls != 1 {
		t.Fatalf("error handler calls = %d, want 1", errorCalls)
	}
}

func TestHTTPBoundaryErrorLogging(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	ctx := consts.WithRequestID(context.Background(), "req-1")
	ctx = consts.WithTraceID(ctx, "trace-1")
	req := httptest.NewRequest(stdhttp.MethodPost, "/v1/todos/create", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	encodeErrorWithLogger(logger, rec, req, errs.BadRequest("BAD_TOKEN", "sensitive payload"))
	if rec.Code != stdhttp.StatusBadRequest {
		t.Fatalf("4xx status = %d", rec.Code)
	}
	line := buf.String()
	for _, want := range []string{
		`"code":400`, `"reason":"BAD_TOKEN"`, `"method":"POST"`,
		`"path":"/v1/todos/create"`, `"request_id":"req-1"`, `"trace_id":"trace-1"`,
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("boundary log missing %s: %s", want, line)
		}
	}
	if strings.Contains(line, "sensitive payload") {
		t.Fatalf("boundary log leaked raw message: %s", line)
	}

	buf.Reset()
	rec = httptest.NewRecorder()
	encodeErrorWithLogger(logger, rec, req, errors.New("dial tcp secret-host"))
	if rec.Code != stdhttp.StatusInternalServerError {
		t.Fatalf("5xx status = %d", rec.Code)
	}
	line = buf.String()
	if !strings.Contains(line, `"level":"ERROR"`) {
		t.Fatalf("5xx log level missing: %s", line)
	}
	if strings.Contains(line, "secret-host") {
		t.Fatalf("boundary log leaked raw error: %s", line)
	}
}
