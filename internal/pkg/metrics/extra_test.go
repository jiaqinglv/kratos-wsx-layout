package metrics

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/redirect"
	"github.com/go-kratos/kratos/v3/transport"

	otexprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
)

func TestMetricName(t *testing.T) {
	if got := metricName("", "name"); got != "name" {
		t.Fatalf("metricName(empty ns) = %q", got)
	}
	if got := metricName("ns", "name"); got != "ns_name" {
		t.Fatalf("metricName(ns) = %q", got)
	}
}

func TestMetricsErrorBranches(t *testing.T) {
	origExporter := newPrometheusExporter
	newPrometheusExporter = func(...otexprom.Option) (*otexprom.Exporter, error) {
		return nil, errors.New("exporter failed")
	}
	if _, _, err := New(Options{Enabled: true}); err == nil {
		t.Fatal("New(exporter error) error = nil")
	}
	newPrometheusExporter = origExporter

	exporter, cleanup, err := New(Options{Enabled: true, Namespace: "ns"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	origReq := newRequestsCounter
	newRequestsCounter = func(metric.Meter, string) (metric.Int64Counter, error) {
		return nil, errors.New("counter failed")
	}
	mw := exporter.ServerMiddleware("ns")
	if _, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(context.Background(), nil); err != nil {
		t.Fatalf("middleware(counter error) = %v", err)
	}
	newRequestsCounter = origReq
	origSec := newSecondsHistogram
	newSecondsHistogram = func(metric.Meter, string) (metric.Float64Histogram, error) {
		return nil, errors.New("histogram failed")
	}
	mw = exporter.ServerMiddleware("ns")
	if _, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(context.Background(), nil); err != nil {
		t.Fatalf("middleware(histogram error) = %v", err)
	}
	newSecondsHistogram = origSec
}

func TestServerMiddlewareMetricLabels(t *testing.T) {
	cases := []struct {
		name       string
		handlerErr error
		wantCode   string
		wantReason string
	}{
		{name: "nil", handlerErr: nil, wantCode: "200", wantReason: ""},
		{name: "errs", handlerErr: errs.BadRequest("BAD_REQUEST", "bad"), wantCode: "400", wantReason: "BAD_REQUEST"},
		{name: "redirect", handlerErr: redirect.Found("https://example.com/next"), wantCode: "302", wantReason: "REDIRECT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exporter, cleanup, err := New(Options{Enabled: true, Namespace: "kratos", ServiceName: "svc"})
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			mw := exporter.ServerMiddleware("kratos")
			ctx := transport.NewServerContext(context.Background(), testTransport{})
			_, gotErr := mw(func(context.Context, any) (any, error) {
				return "ok", tc.handlerErr
			})(ctx, nil)
			if gotErr != tc.handlerErr {
				t.Fatalf("middleware error = %v, want %v", gotErr, tc.handlerErr)
			}
			rec := httptest.NewRecorder()
			exporter.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
			if rec.Code != 200 {
				t.Fatalf("metrics status = %d", rec.Code)
			}
			body := rec.Body.String()
			for _, want := range []string{
				`code="` + tc.wantCode + `"`,
				`reason="` + tc.wantReason + `"`,
				`kind="http"`,
				`operation="/svc/Method"`,
				"kratos_server_requests_code_total",
				"kratos_server_requests_seconds_bucket",
			} {
				if !strings.Contains(body, want) {
					t.Fatalf("metrics output missing %s: %s", want, body)
				}
			}
		})
	}
}
