package server

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/idempotency"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestNewServers(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{
			Network: "tcp",
			Addr:    "127.0.0.1:0",
			Timeout: durationpb.New(time.Second),
		},
		Grpc: &conf.Server_GRPC{
			Network: "tcp",
			Addr:    "127.0.0.1:0",
			Timeout: durationpb.New(time.Second),
		},
	}
	svc := service.NewTodoService(nil)
	bc := &conf.Bootstrap{Server: cfg}

	if srv := NewHTTPServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil); srv == nil {
		t.Fatal("NewHTTPServer() = nil")
	}
	if srv := NewGRPCServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil); srv == nil {
		t.Fatal("NewGRPCServer() = nil")
	}
	store := idempotency.NewStore(time.Minute)
	if srv := NewHTTPServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil, store); srv == nil {
		t.Fatal("NewHTTPServer(store) = nil")
	}
	if srv := NewGRPCServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil, store); srv == nil {
		t.Fatal("NewGRPCServer(store) = nil")
	}
}

func TestNewServersMinimalConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{},
		Grpc: &conf.Server_GRPC{},
	}
	svc := service.NewTodoService(nil)
	bc := &conf.Bootstrap{Server: cfg}

	if srv := NewHTTPServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil); srv == nil {
		t.Fatal("NewHTTPServer() = nil")
	}
	if srv := NewGRPCServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil); srv == nil {
		t.Fatal("NewGRPCServer() = nil")
	}
}
