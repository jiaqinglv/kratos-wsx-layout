// Package metrics 接入 OpenTelemetry Metrics 并通过 Prometheus 端点暴露。
package metrics

import (
	"context"
	stderrors "errors"
	"net/http"
	"strings"
	"time"

	kratosmetrics "github.com/go-kratos/kratos/contrib/otel/v3/metrics"
	"github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-kratos/kratos/v3/transport/http/status"
	otelprom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc/codes"
)

var (
	newPrometheusExporter = prometheus.New
	newRequestsCounter    = kratosmetrics.DefaultRequestsCounter
	newSecondsHistogram   = kratosmetrics.DefaultSecondsHistogram
)

// Options 配置指标导出。
type Options struct {
	Enabled        bool
	Namespace      string
	ServiceName    string
	ServiceVersion string
}

// Exporter 持有 MeterProvider 与 Prometheus HTTP Handler。
type Exporter struct {
	Provider metric.MeterProvider
	Handler  http.Handler
	enabled  bool
}

// New 创建 Prometheus 指标导出器。
func New(opts Options) (*Exporter, func(), error) {
	if !opts.Enabled {
		return &Exporter{
			Provider: noop.NewMeterProvider(),
			Handler:  http.NotFoundHandler(),
		}, func() {}, nil
	}
	registry := otelprom.NewRegistry()
	exporter, err := newPrometheusExporter(prometheus.WithRegisterer(registry))
	if err != nil {
		return nil, nil, err
	}
	attrs := []attribute.KeyValue{attribute.String("service.name", opts.ServiceName)}
	if opts.ServiceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", opts.ServiceVersion))
	}
	provider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(exporter),
		sdkmetric.WithResource(resource.NewSchemaless(attrs...)),
	)
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = provider.Shutdown(ctx)
	}
	return &Exporter{
		Provider: provider,
		Handler:  promhttp.HandlerFor(registry, promhttp.HandlerOpts{}),
		enabled:  true,
	}, cleanup, nil
}

// ServerMiddleware 返回服务端指标中间件。
func (e *Exporter) ServerMiddleware(namespace string) middleware.Middleware {
	if e == nil || !e.enabled {
		return func(handler middleware.Handler) middleware.Handler { return handler }
	}
	meter := e.Provider.Meter("kratos-layout/server")
	requests, err := newRequestsCounter(meter, metricName(namespace, kratosmetrics.DefaultServerRequestsCounterName))
	if err != nil {
		return func(handler middleware.Handler) middleware.Handler { return handler }
	}
	seconds, err := newSecondsHistogram(meter, metricName(namespace, kratosmetrics.DefaultServerSecondsHistogramName))
	if err != nil {
		return func(handler middleware.Handler) middleware.Handler { return handler }
	}
	return serverMiddleware(requests, seconds)
}

const (
	metricLabelKind      = "kind"
	metricLabelOperation = "operation"
	metricLabelCode      = "code"
	metricLabelReason    = "reason"

	redirectReason = "REDIRECT"
)

// redirector 与 Kratos HTTP Redirector 接口结构一致；重定向错误需按实际 3xx
// 与稳定 reason 记录，而不是被 errors.FromError 归一化为 500/UNKNOWN。
type redirector interface {
	Redirect() (string, int)
}

// serverMiddleware 与 contrib kratosmetrics.Server 行为一致，仅额外识别
// Redirector 错误并按实际状态码与 REDIRECT reason 记录指标。
func serverMiddleware(requests metric.Int64Counter, seconds metric.Float64Histogram) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			code := int(status.FromGRPCCode(codes.OK))
			var reason, kind, operation string
			startTime := time.Now()
			if info, ok := transport.FromServerContext(ctx); ok {
				kind = info.Kind().String()
				operation = info.Operation()
			}
			reply, err := handler(ctx, req)
			if se := errors.FromError(err); se != nil {
				code = int(se.Code)
				reason = se.Reason
			}
			if err != nil {
				var rd redirector
				if stderrors.As(err, &rd) {
					_, statusCode := rd.Redirect()
					code = statusCode
					reason = redirectReason
				}
			}
			requests.Add(
				ctx, 1,
				metric.WithAttributes(
					attribute.String(metricLabelKind, kind),
					attribute.String(metricLabelOperation, operation),
					attribute.Int(metricLabelCode, code),
					attribute.String(metricLabelReason, reason),
				),
			)
			seconds.Record(
				ctx, time.Since(startTime).Seconds(),
				metric.WithAttributes(
					attribute.String(metricLabelKind, kind),
					attribute.String(metricLabelOperation, operation),
				),
			)
			return reply, err
		}
	}
}

func metricName(namespace, name string) string {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return name
	}
	return namespace + "_" + name
}
