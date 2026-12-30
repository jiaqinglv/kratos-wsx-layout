// Package tracing 将 OpenTelemetry Tracing 接入 OTLP gRPC 端点。Jaeger
// （v1.35+）可直接接收 OTLP，因此只需在配置中将 Endpoint 指向 Jaeger
// Collector；切换其他 OTLP 后端也无需修改应用代码。
package tracing

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var newExporter = otlptracegrpc.New

// DefaultEndpoint 是 Jaeger 及其他 OTLP 兼容 Collector 的标准 OTLP gRPC 端口。
const DefaultEndpoint = "localhost:4317"

// Options 配置 TracerProvider。
type Options struct {
	// ServiceName 标识 Tracing 后端中的服务名称。
	ServiceName string
	// ServiceVersion 标识当前运行的服务版本。
	ServiceVersion string
	// Endpoint 是 OTLP gRPC Collector 地址，默认 DefaultEndpoint。
	Endpoint string
	// Insecure 控制是否禁用到 Collector 的 TLS。
	Insecure bool
	// SampleRatio 是 [0, 1] 区间的链路采样比例。非正值默认为 1
	// （全部采样）。
	SampleRatio float64
}

// New 构建通过 OTLP gRPC 导出 Span 的 OpenTelemetry TracerProvider。
func New(opts Options) (*sdktrace.TracerProvider, error) {
	endpoint := opts.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	ratio := opts.SampleRatio
	if ratio <= 0 {
		ratio = 1
	}
	exporterOpts := []otlptracegrpc.Option{
		otlptracegrpc.WithEndpoint(endpoint),
	}
	if opts.Insecure {
		exporterOpts = append(exporterOpts, otlptracegrpc.WithInsecure())
	}
	exporter, err := newExporter(context.Background(), exporterOpts...)
	if err != nil {
		return nil, err
	}

	attrs := []attribute.KeyValue{
		attribute.String("service.name", opts.ServiceName),
	}
	if opts.ServiceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", opts.ServiceVersion))
	}
	res := resource.NewSchemaless(attrs...)

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithBatcher(exporter),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp, nil
}
