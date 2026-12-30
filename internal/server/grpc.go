package server

import (
	"log/slog"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/idempotency"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/service"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"go.opentelemetry.io/otel/trace"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
)

// NewGRPCServer 创建 gRPC 服务；可选传入共享幂等 Store 以保证 HTTP 与 gRPC 一致。
func NewGRPCServer(
	bc *conf.Bootstrap,
	todo *service.TodoService,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	healthChecker *health.Checker,
	verifier auth.Verifier,
	stores ...*idempotency.Store,
) *grpc.Server {
	var store *idempotency.Store
	if len(stores) > 0 {
		store = stores[0]
	}
	return NewGRPCServerWithStore(bc, todo, logger, tracerProvider, metricsExporter, healthChecker, verifier, store)
}

// NewGRPCServerWithStore 创建 gRPC 服务，并与 HTTP 共享幂等结果 Store。
func NewGRPCServerWithStore(
	bc *conf.Bootstrap,
	todo *service.TodoService,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	healthChecker *health.Checker,
	verifier auth.Verifier,
	store *idempotency.Store,
) *grpc.Server {
	c := bc.GetServer()
	var timeout time.Duration
	if t := c.GetGrpc().GetTimeout(); t != nil {
		timeout = t.AsDuration()
	}
	opts := []grpc.ServerOption{
		grpc.Middleware(unaryMiddlewares(bc, logger, tracerProvider, metricsExporter, verifier, store, timeout)...),
		grpc.StreamInterceptor(streamServerInterceptor(bc, logger, tracerProvider, metricsExporter, verifier)),
		// 关闭 Kratos 传输层全局一元超时（默认 1s），改由 unaryMiddlewares 按操作
		// 施加，从而让 gRPC health 操作跳过业务超时并使用 health.Checker 的探针超时。
		grpc.Timeout(0),
		// 使用自定义健康检查，把 health.Checker 的依赖探针结果反馈给 gRPC health。
		grpc.CustomHealth(),
	}
	if c.GetGrpc().GetNetwork() != "" {
		opts = append(opts, grpc.Network(c.GetGrpc().GetNetwork()))
	}
	if c.GetGrpc().GetAddr() != "" {
		opts = append(opts, grpc.Address(c.GetGrpc().GetAddr()))
	}
	srv := grpc.NewServer(opts...)
	v1.RegisterTodoServiceServer(srv, todo)
	healthv1.RegisterHealthServer(srv.Server, newGRPCHealthServer(healthChecker))
	return srv
}
