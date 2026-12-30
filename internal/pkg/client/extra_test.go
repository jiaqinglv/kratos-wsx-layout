package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/registry"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/metadata"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOptionsAndHelpers(t *testing.T) {
	if (Options{}).tracer() == nil {
		t.Fatal("default tracer = nil")
	}
	if (Options{TracerProvider: noop.NewTracerProvider()}).tracer() == nil {
		t.Fatal("custom tracer = nil")
	}
	if (Options{}).logger() == nil {
		t.Fatal("default logger = nil")
	}
	if got := retryBackoffDuration(0, 0); got != 50*time.Millisecond {
		t.Fatalf("retryBackoffDuration(0,0) = %s", got)
	}
	if got := retryBackoffDuration(time.Second, 10); got != 5*time.Second {
		t.Fatalf("retryBackoffDuration clamp = %s", got)
	}
	if got := retryBackoffDuration(time.Second, 100); got != 5*time.Second {
		t.Fatalf("retryBackoffDuration overflow = %s", got)
	}
	if got := retryBackoffDuration(10*time.Second, 0); got != 5*time.Second {
		t.Fatalf("retryBackoffDuration large base = %s", got)
	}
	if got := retryBackoffDuration(time.Millisecond, -1); got != time.Millisecond {
		t.Fatalf("retryBackoffDuration negative attempt = %s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepBackoff(ctx, time.Millisecond, 0) {
		t.Fatal("sleepBackoff(canceled) = true")
	}
	if !sleepBackoff(context.Background(), time.Millisecond, 0) {
		t.Fatal("sleepBackoff(ok) = false")
	}
	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		if !retryableStatus(code) {
			t.Fatalf("retryableStatus(%d) = false", code)
		}
	}
	for _, code := range []int{200, 400, 401, 404} {
		if retryableStatus(code) {
			t.Fatalf("retryableStatus(%d) = true", code)
		}
	}
	codesAndReasons := map[int]struct {
		code   int
		reason string
	}{
		400: {400, "HTTP_BAD_REQUEST"}, 422: {400, "HTTP_BAD_REQUEST"}, 401: {401, "HTTP_UNAUTHORIZED"},
		403: {403, "HTTP_FORBIDDEN"}, 404: {404, "HTTP_NOT_FOUND"}, 409: {409, "HTTP_CONFLICT"},
		429: {429, "HTTP_TOO_MANY_REQUESTS"}, 503: {503, "HTTP_SERVICE_UNAVAILABLE"},
		504: {504, "HTTP_GATEWAY_TIMEOUT"}, 500: {500, "HTTP_INTERNAL_ERROR"}, 502: {500, "HTTP_INTERNAL_ERROR"},
		418: {418, "HTTP_ERROR"},
	}
	for code, want := range codesAndReasons {
		err := mapHTTPStatus(code)
		if err.Code() != want.code || err.Reason() != want.reason {
			t.Fatalf("mapHTTPStatus(%d) = %d/%s, want %d/%s", code, err.Code(), err.Reason(), want.code, want.reason)
		}
	}
	if retryableError(nil) {
		t.Fatal("retryableError(nil) = true")
	}
	if retryableError(context.Canceled) || retryableError(context.DeadlineExceeded) {
		t.Fatal("retryableError(ctx) = true")
	}
	if !retryableError(errs.ServiceUnavailable("X", "y")) || !retryableError(errs.TooManyRequests("X", "y")) {
		t.Fatal("retryableError(503/429) = false")
	}
	if retryableError(errs.NotFound("X", "y")) {
		t.Fatal("retryableError(404) = true")
	}
	if retryableError(errs.New(500, "CIRCUIT_OPEN", "open")) {
		t.Fatal("retryableError(circuit open) = true")
	}
	if retryableError(errors.New("network down")) {
		t.Fatal("retryableError(generic) = true")
	}
	if retryableGRPCError(nil) || retryableGRPCError(context.Canceled) {
		t.Fatal("retryableGRPCError(nil/canceled) = true")
	}
	if !retryableGRPCError(status.Error(codes.Unavailable, "down")) {
		t.Fatal("retryableGRPCError(Unavailable) = false")
	}
	if retryableGRPCError(status.Error(codes.InvalidArgument, "bad")) {
		t.Fatal("retryableGRPCError(InvalidArgument) = true")
	}
	if !retryableGRPCError(errs.ServiceUnavailable("X", "y")) || retryableGRPCError(errs.NotFound("X", "y")) {
		t.Fatal("retryableGRPCError(errs) wrong")
	}
	if !retryableGRPCError(kerrors.New(503, "X", "y")) || retryableGRPCError(kerrors.New(400, "X", "y")) {
		t.Fatal("retryableGRPCError(kratos) wrong")
	}
	if retryableGRPCError(errors.New("plain")) {
		t.Fatal("retryableGRPCError(plain) = true")
	}
	if !retryableGRPCError(&net.OpError{Op: "dial", Err: errors.New("refused")}) {
		t.Fatal("retryableGRPCError(net.Error) = false")
	}
	wrappedNet := fmt.Errorf("wrapped: %w", &net.OpError{Op: "dial", Err: errors.New("refused")})
	if !retryableGRPCError(wrappedNet) {
		t.Fatal("retryableGRPCError(wrapped net.Error) = false")
	}
}

func TestHTTPHelpersAndEdgeCases(t *testing.T) {
	client := NewHTTP(Options{})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1", nil)
	if _, err := client.Do(nil, req); err == nil {
		t.Fatal("Do(nil ctx unreachable) error = nil")
	}
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1", nil)
	setRequestBody(req2, []byte("abc"))
	body, err := req2.GetBody()
	if err != nil {
		t.Fatalf("GetBody() error = %v", err)
	}
	data, _ := io.ReadAll(body)
	_ = body.Close()
	if string(data) != "abc" {
		t.Fatalf("GetBody() = %q", data)
	}
	drainAndClose(nil)
	header := http.Header{}
	ctx := metadata.NewServerContext(context.Background(), metadata.Metadata{
		"x-md-global-user": {"u1"},
		"x-other":          {"drop"},
	})
	propagateHTTPMetadata(ctx, header)
	if header.Get("x-md-global-user") != "u1" || header.Get("x-other") != "" {
		t.Fatalf("header = %v", header)
	}

	// DoJSON propagates HTTP errors
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	if err := client.DoJSON(context.Background(), http.MethodGet, server.URL, nil, nil); err == nil {
		t.Fatal("DoJSON(500) error = nil")
	}

	// canceled context while sleeping between status retries
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer statusServer.Close()
	retryClient := NewHTTP(Options{MaxRetries: 2, RetryBackoff: time.Second, Logger: discardLogger()})
	ctxTimeout, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := retryClient.Do(ctxTimeout, httptest.NewRequest(http.MethodGet, statusServer.URL, nil)); err == nil {
		t.Fatal("Do(408 timeout) error = nil")
	}

	// retryable 408 then success covers continue branch
	var calls int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls == 0 {
			calls++
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer flaky.Close()
	if resp, err := retryClient.Do(context.Background(), httptest.NewRequest(http.MethodGet, flaky.URL, nil)); err != nil {
		t.Fatalf("Do(408 retry) error = %v", err)
	} else {
		_ = resp.Body.Close()
	}

	// canceled context while sleeping between error retries
	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errServer.Close()
	ctxTimeout2, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	if _, err := retryClient.Do(ctxTimeout2, httptest.NewRequest(http.MethodGet, errServer.URL, nil)); err == nil {
		t.Fatal("Do(500 timeout) error = nil")
	}

	// negative MaxRetries means loop never runs
	negClient := NewHTTP(Options{MaxRetries: -1})
	if _, err := negClient.Do(context.Background(), httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1", nil)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Do(negative retries) error = %v", err)
	}

	// non-idempotent body read error path
	bodyErrClient := NewHTTP(Options{MaxRetries: 1})
	brokenReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:1", errReader{})
	if _, err := bodyErrClient.Do(context.Background(), brokenReq); err == nil {
		t.Fatal("Do(body read error) error = nil")
	}
}

func TestGRPCOptionsBranches(t *testing.T) {
	discovery := registry.NewStatic([]string{"127.0.0.1:1"}, true, "v1")
	conn, err := NewGRPC(context.Background(), GRPCOptions{
		Options: Options{
			Timeout:        time.Second,
			MaxRetries:     0,
			BreakerEnabled: true,
			UserAgent:      "ua",
			Logger:         discardLogger(),
		},
		Endpoint:  "discovery:///svc",
		Discovery: discovery,
		TLSConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
	})
	if err != nil {
		t.Fatalf("NewGRPC(discovery/tls/ua) error = %v", err)
	}
	_ = conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewGRPC(ctx, GRPCOptions{Endpoint: "127.0.0.1:1"}); err == nil {
		t.Fatal("NewGRPC(canceled ctx) error = nil")
	}
	// retry middleware with retries disabled
	mw := retryUnaryMiddleware(Options{MaxRetries: 0})
	reply, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(context.Background(), nil)
	if err != nil || reply != "ok" {
		t.Fatalf("retryUnary(disabled) = %v, %v", reply, err)
	}
	// canceled during backoff
	cancelCtx, cancel2 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel2()
	mw2 := retryUnaryMiddleware(Options{MaxRetries: 2, RetryBackoff: time.Second, RetryNonIdempotent: true})
	if _, err := mw2(func(context.Context, any) (any, error) {
		return nil, errs.ServiceUnavailable("X", "down")
	})(cancelCtx, nil); err == nil {
		t.Fatal("retryUnary(canceled backoff) error = nil")
	}
	// normalize unknown error
	if err := normalizeClientError(kerrors.New(503, "X", "y")); err == nil || err.Error() == "" {
		t.Fatalf("normalizeClientError(kratos 503) = %v", err)
	}
	metaErr := normalizeClientError(kerrors.New(503, "X", "y").WithMetadata(map[string]string{"retry_after": "5"}))
	if got := kerrors.FromError(metaErr).Metadata["retry_after"]; got != "5" {
		t.Fatalf("normalizeClientError metadata retry_after = %q", got)
	}
	generic500 := normalizeClientError(kerrors.InternalServer(kerrors.UnknownReason, "upstream secret"))
	if appErr, ok := generic500.(*errs.Error); !ok || appErr.Reason() != "CLIENT_ERROR" {
		t.Fatalf("normalizeClientError(generic 500) = %v, want CLIENT_ERROR", generic500)
	}
	if err := normalizeClientError(errors.New("plain")); err == nil || err.Error() == "" {
		t.Fatalf("normalizeClientError(plain) = %v", err)
	}
	internalErr := normalizeClientError(kerrors.InternalServer("INTERNAL_REASON", "boom"))
	var appErr *errs.Error
	if !errors.As(internalErr, &appErr) || appErr.Code() != http.StatusInternalServerError || appErr.Reason() != "INTERNAL_REASON" {
		t.Fatalf("normalizeClientError(internal) = %v", internalErr)
	}
	if appErr.Message() == "boom" {
		t.Fatalf("normalizeClientError(internal) leaked message: %v", appErr.Message())
	}
	// gRPC Unavailable/DeadlineExceeded 保留 503/504 状态码与原因，并隐藏内部 message。
	unavailable := normalizeClientError(status.Error(codes.Unavailable, "upstream secret"))
	if !errors.As(unavailable, &appErr) || appErr.Code() != http.StatusServiceUnavailable || appErr.Reason() == "" {
		t.Fatalf("normalizeClientError(Unavailable) = %v", unavailable)
	}
	if appErr.Message() != "outbound dependency call failed" {
		t.Fatalf("Unavailable message = %q", appErr.Message())
	}
	deadline := normalizeClientError(status.Error(codes.DeadlineExceeded, "upstream secret"))
	if !errors.As(deadline, &appErr) || appErr.Code() != http.StatusGatewayTimeout || appErr.Reason() == "" {
		t.Fatalf("normalizeClientError(DeadlineExceeded) = %v", deadline)
	}
	if appErr.Message() != "outbound dependency call failed" {
		t.Fatalf("DeadlineExceeded message = %q", appErr.Message())
	}
	// 带自定义 reason 的 5xx 保留 reason 但仍隐藏 message。
	custom503 := normalizeClientError(kerrors.New(503, "CUSTOM_DOWN", "upstream secret"))
	if !errors.As(custom503, &appErr) || appErr.Code() != http.StatusServiceUnavailable || appErr.Reason() != "CUSTOM_DOWN" || appErr.Message() == "upstream secret" {
		t.Fatalf("normalizeClientError(custom 503) = %v", custom503)
	}
	// 其他 5xx 保留状态码并使用 CLIENT_ERROR。
	badGateway := normalizeClientError(kerrors.New(502, kerrors.UnknownReason, "upstream secret"))
	if !errors.As(badGateway, &appErr) || appErr.Code() != http.StatusBadGateway || appErr.Reason() != "CLIENT_ERROR" {
		t.Fatalf("normalizeClientError(502) = %v", badGateway)
	}
}
