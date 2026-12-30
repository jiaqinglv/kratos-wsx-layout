package idempotency

import (
	"context"
	"errors"
	"net/http"

	"kratos-wsx-layout/internal/pkg/consts"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/transport"
)

type grpcOnlyTransport struct{}

func (grpcOnlyTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (grpcOnlyTransport) Endpoint() string                { return "grpc://x" }
func (grpcOnlyTransport) Operation() string               { return "/svc/M" }
func (grpcOnlyTransport) RequestHeader() transport.Header { return header{} }
func (grpcOnlyTransport) ReplyHeader() transport.Header   { return header{} }

type nilHeaderTransport struct {
	testTransport
}

func (t *nilHeaderTransport) RequestHeader() transport.Header { return nil }

func TestIdempotencyExtraBranches(t *testing.T) {
	if NewStore(0).ttl != 10*time.Minute {
		t.Fatal("NewStore(0) default ttl not applied")
	}
	// gRPC without method and no configured methods is protected
	calls := 0
	mw := Server(MiddlewareOptions{Enabled: true})
	handler := mw(func(context.Context, any) (any, error) { calls++; return "ok", nil })
	tr := &testTransport{header: header{}, method: "", op: "/svc/M", kind: transport.KindGRPC}
	if _, err := handler(transport.NewServerContext(context.Background(), tr), nil); err != nil {
		t.Fatalf("gRPC call error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	// gRPC-only transporter without HTTP Request method
	calls = 0
	if reply, err := handler(transport.NewServerContext(context.Background(), grpcOnlyTransport{}), nil); err != nil || reply != "ok" {
		t.Fatalf("grpc-only call = %v, %v", reply, err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	// nil request header returns empty idempotency key
	nilTr := &nilHeaderTransport{testTransport: testTransport{method: http.MethodPost, op: "/op", kind: transport.KindHTTP}}
	required := Server(MiddlewareOptions{Enabled: true, Required: true})
	if _, err := required(func(context.Context, any) (any, error) { return "ok", nil })(
		transport.NewServerContext(context.Background(), nilTr), nil); err == nil {
		t.Fatal("required with nil header error = nil")
	}
}

func TestMiddlewareIdentityIsolation(t *testing.T) {
	store := NewStore(time.Minute)
	calls := 0
	mw := Server(MiddlewareOptions{Enabled: true, Store: store})
	handler := mw(func(context.Context, any) (any, error) {
		calls++
		return calls, nil
	})
	tr := &testTransport{header: header{"Idempotency-Key": {"same"}}, method: http.MethodPost, op: "/op", kind: transport.KindHTTP}

	cases := []context.Context{
		context.Background(),
		consts.WithUserID(context.Background(), "user-1"),
		consts.WithUserID(context.Background(), "user-2"),
		consts.WithTenantID(consts.WithUserID(context.Background(), "user-1"), "tenant-1"),
		consts.WithTenantID(consts.WithUserID(context.Background(), "user-1"), "tenant-2"),
	}
	for i, base := range cases {
		ctx := transport.NewServerContext(base, tr)
		first, err := handler(ctx, nil)
		if err != nil {
			t.Fatalf("case %d first error = %v", i, err)
		}
		second, err := handler(ctx, nil)
		if err != nil {
			t.Fatalf("case %d second error = %v", i, err)
		}
		if first != second {
			t.Fatalf("case %d reply = %v, %v", i, first, second)
		}
	}
	if calls != len(cases) {
		t.Fatalf("calls = %d, want %d (each identity isolated)", calls, len(cases))
	}
}

func TestMiddlewareKeyFuncAndFingerprint(t *testing.T) {
	calls := 0
	mw := Server(MiddlewareOptions{
		Enabled: true,
		Store:   NewStore(time.Minute),
		KeyFunc: func(context.Context, transport.Transporter, string) string { return "fixed" },
		Fingerprint: func(_ context.Context, req any) (string, error) {
			return req.(string), nil
		},
	})
	handler := mw(func(context.Context, any) (any, error) {
		calls++
		return calls, nil
	})
	tr := &testTransport{header: header{"Idempotency-Key": {"same"}}, method: http.MethodPost, op: "/op", kind: transport.KindHTTP}
	ctx := transport.NewServerContext(context.Background(), tr)
	if _, err := handler(ctx, "body-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := handler(ctx, "body-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := handler(ctx, "body-b"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (different fingerprints)", calls)
	}

	// empty fingerprint does not add suffix
	emptyCalls := 0
	emptyMW := Server(MiddlewareOptions{
		Enabled:     true,
		Store:       NewStore(time.Minute),
		Fingerprint: func(context.Context, any) (string, error) { return "", nil },
	})
	emptyHandler := emptyMW(func(context.Context, any) (any, error) { emptyCalls++; return "ok", nil })
	for i := 0; i < 2; i++ {
		if _, err := emptyHandler(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if emptyCalls != 1 {
		t.Fatalf("empty fingerprint calls = %d, want 1", emptyCalls)
	}

	// fingerprint error aborts before handler
	errBoom := errors.New("fingerprint failed")
	errMW := Server(MiddlewareOptions{
		Enabled:     true,
		Store:       NewStore(time.Minute),
		Fingerprint: func(context.Context, any) (string, error) { return "", errBoom },
	})
	called := false
	if _, err := errMW(func(context.Context, any) (any, error) { called = true; return nil, nil })(ctx, nil); !errors.Is(err, errBoom) || called {
		t.Fatalf("fingerprint error = %v, called = %v", err, called)
	}
}
