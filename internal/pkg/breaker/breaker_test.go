package breaker

import (
	"context"
	"errors"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/transport"
)

func TestExecuteOpensCircuit(t *testing.T) {
	cb := New(Options{Name: "test", FailureThreshold: 2, Timeout: time.Minute})
	failing := func(context.Context) (any, error) { return nil, errors.New("boom") }
	if _, err := Execute(context.Background(), cb, failing); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := Execute(context.Background(), cb, failing); err == nil {
		t.Fatal("expected failure")
	}
	_, err := Execute(context.Background(), cb, func(context.Context) (any, error) { return "ok", nil })
	if err == nil {
		t.Fatal("expected circuit open error")
	}
	if appErr, ok := err.(*errs.Error); !ok || appErr.Reason() != "CIRCUIT_OPEN" {
		t.Fatalf("error = %v, want CIRCUIT_OPEN", err)
	}
}

type clientTransport struct{ op string }

func (c clientTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (c clientTransport) Endpoint() string                { return "grpc://x" }
func (c clientTransport) Operation() string               { return c.op }
func (c clientTransport) RequestHeader() transport.Header { return nil }
func (c clientTransport) ReplyHeader() transport.Header   { return nil }

func TestMiddleware(t *testing.T) {
	mw := Middleware(Options{Name: "client", FailureThreshold: 1})
	ctx := transport.NewClientContext(context.Background(), clientTransport{op: "/svc/Method"})
	calls := 0
	handler := mw(func(ctx context.Context, req any) (any, error) {
		calls++
		return nil, errors.New("fail")
	})
	if _, err := handler(ctx, nil); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := handler(ctx, nil); err == nil {
		t.Fatal("expected open circuit error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}
