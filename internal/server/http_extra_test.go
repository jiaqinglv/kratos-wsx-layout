package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestHTTPEndpoints(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	exporter, cleanup, err := metrics.New(metrics.Options{Enabled: true, Namespace: "test"})
	if err != nil {
		t.Fatalf("metrics.New() error = %v", err)
	}
	defer cleanup()
	checker := health.New(health.Probe{Name: "dep", Check: func(context.Context) error { return nil }})
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http:  &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(time.Second)},
			Grpc:  &conf.Server_GRPC{Addr: "127.0.0.1:0"},
			Pprof: true,
		},
		Metrics: &conf.Metrics{Enabled: true, Path: "/metrics", Namespace: "test"},
		Security: &conf.Security{
			Cors: &conf.Security_Cors{
				Enabled:        true,
				AllowedOrigins: []string{"https://app.example"},
			},
			RequestId: &conf.Security_RequestId{Enabled: true, Header: "X-Request-ID"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), exporter, checker, nil)

	cases := []struct {
		name       string
		path       string
		status     int
		contains   string
		origin     string
		wantHeader string
	}{
		{name: "healthz", path: "/healthz", status: http.StatusOK, contains: `"status":"ok"`},
		{name: "readyz", path: "/readyz", status: http.StatusOK, contains: `"dep"`},
		{name: "metrics", path: "/metrics", status: http.StatusOK},
		{name: "docs", path: "/docs", status: http.StatusOK, contains: "SwaggerUIBundle"},
		{name: "docs slash", path: "/docs/", status: http.StatusMovedPermanently},
		{name: "openapi", path: "/openapi.yaml", status: http.StatusOK, contains: "openapi:"},
		{name: "pprof", path: "/debug/pprof/", status: http.StatusOK},
		{name: "cors", path: "/healthz", status: http.StatusOK, origin: "https://app.example", wantHeader: "Access-Control-Allow-Origin"},
		{name: "request id", path: "/healthz", status: http.StatusOK, wantHeader: "X-Request-ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.contains != "" && !strings.Contains(rec.Body.String(), tc.contains) {
				t.Fatalf("body missing %q: %s", tc.contains, rec.Body.String())
			}
			if tc.wantHeader != "" && rec.Header().Get(tc.wantHeader) == "" {
				t.Fatalf("missing header %s", tc.wantHeader)
			}
		})
	}

	// preflight CORS
	preflight := httptest.NewRequest(http.MethodOptions, "/v1/todos/list", nil)
	preflight.Header.Set("Origin", "https://app.example")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, preflight)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", rec.Code)
	}

	// readiness failure
	failing := NewHTTPServer(&conf.Bootstrap{Server: bc.Server}, service.NewTodoService(nil), logger, noop.NewTracerProvider(),
		nil, health.New(health.Probe{Name: "dep", Check: func(context.Context) error { return errors.New("down") }}), nil)
	rec = httptest.NewRecorder()
	failing.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failing readyz status = %d", rec.Code)
	}
}

func TestValidateRequest(t *testing.T) {
	if err := validateRequest("not-proto"); err != nil {
		t.Fatalf("validateRequest(non-proto) error = %v", err)
	}
}
