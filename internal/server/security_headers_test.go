package server

import (
	"io"
	"log/slog"
	stdhttp "net/http"
	"net/http/httptest"
	"testing"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestSecurityHeadersFilter(t *testing.T) {
	handler := securityHeadersFilter()(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusNoContent)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}

	// 已存在的响应头不应被覆盖。
	rec = httptest.NewRecorder()
	rec.Header().Set("X-Content-Type-Options", "custom-sniff")
	rec.Header().Set("Referrer-Policy", "strict-origin")
	handler.ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if got := rec.Header().Get("X-Content-Type-Options"); got != "custom-sniff" {
		t.Fatalf("existing X-Content-Type-Options = %q, want preserved", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "strict-origin" {
		t.Fatalf("existing Referrer-Policy = %q, want preserved", got)
	}
}

func TestSecurityHeadersOnEndpointsAndErrors(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := &conf.Bootstrap{Server: &conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}}}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)

	for _, path := range []string{"/healthz", "/not-found"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, path, nil))
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("%s Referrer-Policy = %q, want no-referrer", path, got)
		}
	}
}
