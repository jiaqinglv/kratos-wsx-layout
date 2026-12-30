package tracing

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
)

func shutdown(t *testing.T, tp interface{ Shutdown(context.Context) error }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestNewDefaults(t *testing.T) {
	tp, err := New(Options{ServiceName: "todo"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	shutdown(t, tp)
}

func TestNewWithOptions(t *testing.T) {
	tp, err := New(Options{
		ServiceName:    "todo",
		ServiceVersion: "v1.2.3",
		Endpoint:       "127.0.0.1:4317",
		Insecure:       true,
		SampleRatio:    0.5,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	shutdown(t, tp)
}

func TestNewExporterError(t *testing.T) {
	orig := newExporter
	newExporter = func(context.Context, ...otlptracegrpc.Option) (*otlptrace.Exporter, error) {
		return nil, errors.New("exporter failed")
	}
	defer func() { newExporter = orig }()
	if _, err := New(Options{Endpoint: "127.0.0.1:4317", Insecure: true}); err == nil {
		t.Fatal("New(exporter error) error = nil")
	}
}
