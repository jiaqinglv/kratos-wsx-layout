package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/service"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestServerMiddlewaresAllOptions(t *testing.T) {
	bc := &conf.Bootstrap{
		Security: &conf.Security{
			Metadata: &conf.Security_MetadataPolicy{
				PropagatedPrefixes: []string{"x-md-"},
				StripHeaders:       []string{"cookie"},
			},
		},
		RateLimit: &conf.RateLimit{Enabled: true, Qps: 100, Burst: 100},
		Auth:      &conf.Auth{Enabled: true, Whitelist: []string{"*"}, Issuer: "i", Secret: "s"},
		Idempotency: &conf.Idempotency{
			Enabled: true,
			Ttl:     durationpb.New(time.Minute),
		},
	}
	chain := serverMiddlewares(bc, nil, noop.NewTracerProvider(), nil, nil)
	if len(chain) == 0 {
		t.Fatal("serverMiddlewares() returned empty chain")
	}

	if err := validateRequest("not-proto"); err != nil {
		t.Fatalf("validateRequest(non-proto) = %v", err)
	}
	if err := validateRequest(&v1.GetTodoRequest{}); err == nil {
		t.Fatal("validateRequest(missing required id) error = nil")
	}
	if err := validateRequest(&v1.GetTodoRequest{Id: "bad-id"}); err == nil {
		t.Fatal("validateRequest(invalid uuid) error = nil")
	}
	if err := validateRequest(&v1.GetTodoRequest{Id: uuid.NewString()}); err != nil {
		t.Fatalf("validateRequest(valid) = %v", err)
	}
	_ = v1.TodoStatus_TODO_STATUS_UNSPECIFIED
}

func TestHTTPDefaultMetricsPath(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	exporter, cleanup, err := metrics.New(metrics.Options{Enabled: true, Namespace: "test"})
	if err != nil {
		t.Fatalf("metrics.New() error = %v", err)
	}
	defer cleanup()
	bc := &conf.Bootstrap{
		Server:  &conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}, Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}},
		Metrics: &conf.Metrics{Enabled: true},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), exporter, nil, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", rec.Code)
	}
}

func TestTraceIDMiddleware(t *testing.T) {
	mw := traceIDMiddleware()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	_, err := mw(func(ctx context.Context, _ any) (any, error) {
		if got := consts.TraceIDFromContext(ctx); got != sc.TraceID().String() {
			t.Fatalf("trace_id = %q, want %q", got, sc.TraceID().String())
		}
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatalf("traceIDMiddleware(valid) error = %v", err)
	}
	_, err = mw(func(ctx context.Context, _ any) (any, error) {
		if got := consts.TraceIDFromContext(ctx); got != "" {
			t.Fatalf("trace_id without span = %q", got)
		}
		return "ok", nil
	})(context.Background(), nil)
	if err != nil {
		t.Fatalf("traceIDMiddleware(no span) error = %v", err)
	}
}

func TestRequestContextMiddleware(t *testing.T) {
	var outer context.Context
	mw := requestContextMiddleware()
	_, err := mw(func(ctx context.Context, _ any) (any, error) {
		outer = ctx
		_ = consts.WithRequestID(ctx, "req-1")
		_ = consts.WithUserID(ctx, "user-1")
		return "ok", nil
	})(context.Background(), nil)
	if err != nil {
		t.Fatalf("requestContextMiddleware() error = %v", err)
	}
	if consts.RequestIDFromContext(outer) != "req-1" || consts.UserIDFromContext(outer) != "user-1" {
		t.Fatalf("outer context missing values: request_id=%q user_id=%q",
			consts.RequestIDFromContext(outer), consts.UserIDFromContext(outer))
	}
}
