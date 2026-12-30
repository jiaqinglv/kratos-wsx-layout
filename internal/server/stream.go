package server

import (
	"context"
	"log/slog"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/metrics"
	"github.com/go-kratos/kratos/v3/middleware"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// streamServerInterceptor 为 gRPC 流式 RPC 装配与一元 RPC 对齐的中间件链：
// recovery、tracing、metrics、慢日志、Request-ID、metadata、限流与错误归一化
// 均覆盖流的整个生命周期；认证沿用 auth.StreamServer 握手语义；每条消息在
// RecvMsg/SendMsg 处执行 protovalidate 校验。
//
// 停机期间（ShutdownStreams 之后）新流立即以 Unavailable 拒绝；已活跃流通过
// 派生 ctx 取消，RecvMsg/SendMsg 会在下一次调用前返回 Canceled。若底层
// gRPC RecvMsg 正阻塞在系统调用中，无法仅靠 context 取消中断，需依赖 Kratos
// Stop 在 StopTimeout 后强制停止服务器。
func streamServerInterceptor(
	bc *conf.Bootstrap,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	verifier auth.Verifier,
) grpc.StreamServerInterceptor {
	chain := streamMiddlewares(bc, logger, tracerProvider, metricsExporter)
	authConf := bc.GetAuth()
	authInterceptor := auth.StreamServer(auth.MiddlewareOptions{
		Enabled:   authConf.GetEnabled(),
		Whitelist: authConf.GetWhitelist(),
		Verifier:  verifier,
	})
	handler := middleware.Chain(chain...)
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		streamCtx, release := trackStream(stream.Context())
		defer release()
		if streamCtx.Err() != nil {
			if parentErr := stream.Context().Err(); parentErr != nil {
				return status.FromContextError(parentErr).Err()
			}
			return status.Error(codes.Unavailable, "server is shutting down")
		}
		h := middleware.Handler(func(ctx context.Context, _ any) (any, error) {
			validated := &validatingServerStream{ServerStream: stream, ctx: ctx}
			return nil, authInterceptor(srv, validated, info, next)
		})
		_, err := handler(h)(streamCtx, nil)
		return err
	}
}

// validatingServerStream 在流上下文中传递中间件写入的值，并逐条校验消息。
type validatingServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *validatingServerStream) Context() context.Context {
	return s.ctx
}

func (s *validatingServerStream) RecvMsg(m any) error {
	if err := streamContextErr(s.ctx); err != nil {
		return err
	}
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	return validateStreamMessage(m)
}

func (s *validatingServerStream) SendMsg(m any) error {
	if err := streamContextErr(s.ctx); err != nil {
		return err
	}
	if err := validateStreamMessage(m); err != nil {
		return err
	}
	return s.ServerStream.SendMsg(m)
}

func streamContextErr(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return status.Error(codes.Canceled, "stream has ended")
}

func validateStreamMessage(m any) error {
	if err := validateRequest(m); err != nil {
		return errs.BadRequest("VALIDATOR", err.Error()).WithCause(err)
	}
	return nil
}
