package metrics

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/go-kratos/kratos/v3/transport"
)

type testTransport struct{}

func (testTransport) Kind() transport.Kind            { return transport.KindHTTP }
func (testTransport) Endpoint() string                { return "http://x" }
func (testTransport) Operation() string               { return "/svc/Method" }
func (testTransport) RequestHeader() transport.Header { return nil }
func (testTransport) ReplyHeader() transport.Header   { return nil }

func TestDisabledExporter(t *testing.T) {
	exporter, cleanup, err := New(Options{Enabled: false})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer cleanup()
	handler := exporter.ServerMiddleware("test")
	reply, err := handler(func(ctx context.Context, req any) (any, error) { return "ok", nil })(context.Background(), nil)
	if err != nil || reply != "ok" {
		t.Fatalf("middleware = %v, %v", reply, err)
	}
	rec := httptest.NewRecorder()
	exporter.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 404 {
		t.Fatalf("disabled handler status = %d", rec.Code)
	}
}

func TestEnabledExporter(t *testing.T) {
	exporter, cleanup, err := New(Options{
		Enabled:        true,
		Namespace:      "kratos",
		ServiceName:    "svc",
		ServiceVersion: "v1",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer cleanup()
	mw := exporter.ServerMiddleware("kratos")
	ctx := transport.NewServerContext(context.Background(), testTransport{})
	if _, err := mw(func(ctx context.Context, req any) (any, error) { return "ok", nil })(ctx, nil); err != nil {
		t.Fatalf("middleware error = %v", err)
	}
	rec := httptest.NewRecorder()
	exporter.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("metrics handler status = %d", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("metrics response empty")
	}
	var nilExporter *Exporter
	if nilExporter.ServerMiddleware("") == nil {
		t.Fatal("nil exporter middleware = nil")
	}
}
