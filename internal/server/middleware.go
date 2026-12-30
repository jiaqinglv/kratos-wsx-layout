package server

import (
	"context"
	"log/slog"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/i18n"
	"kratos-wsx-layout/internal/pkg/idempotency"
	applogger "kratos-wsx-layout/internal/pkg/logger"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/pkg/ratelimit"
	"kratos-wsx-layout/internal/pkg/security"
	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/middleware/validate"
	"github.com/go-kratos/kratos/v3/transport"
	"go.einride.tech/aip/fieldbehavior"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	"buf.build/go/protovalidate"
)

// middlewareChainOptions 控制不同传输层与调用形态下的中间件装配。
type middlewareChainOptions struct {
	timeout            time.Duration
	includeAuth        bool
	includeIdempotency bool
}

func serverMiddlewares(
	bc *conf.Bootstrap,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	verifier auth.Verifier,
) []middleware.Middleware {
	return buildServerMiddlewares(bc, logger, tracerProvider, metricsExporter, verifier, nil, middlewareChainOptions{
		includeAuth:        true,
		includeIdempotency: true,
	})
}

func unaryMiddlewares(
	bc *conf.Bootstrap,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	verifier auth.Verifier,
	store *idempotency.Store,
	timeout time.Duration,
) []middleware.Middleware {
	return buildServerMiddlewares(bc, logger, tracerProvider, metricsExporter, verifier, store, middlewareChainOptions{
		timeout:            timeout,
		includeAuth:        true,
		includeIdempotency: true,
	})
}

func streamMiddlewares(
	bc *conf.Bootstrap,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
) []middleware.Middleware {
	// 流式认证由 auth.StreamServer 在最终 handler 处执行；幂等与超时不适用于长连接流。
	return buildServerMiddlewares(bc, logger, tracerProvider, metricsExporter, nil, nil, middlewareChainOptions{})
}

func buildServerMiddlewares(
	bc *conf.Bootstrap,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	verifier auth.Verifier,
	store *idempotency.Store,
	opts middlewareChainOptions,
) []middleware.Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	chain := []middleware.Middleware{
		recovery.Recovery(recovery.WithLogger(logger)),
		requestContextMiddleware(),
		i18n.Language(i18n.Default()),
	}
	if opts.timeout > 0 {
		chain = append(chain, unaryTimeoutMiddleware(opts.timeout))
	}
	chain = append(chain,
		tracing.Server(tracing.WithTracerProvider(tracerProvider)),
		traceIDMiddleware(),
	)
	if metricsExporter != nil {
		chain = append(chain, metricsExporter.ServerMiddleware(bc.GetMetrics().GetNamespace()))
	}
	chain = append(chain,
		applogger.SlowThreshold(logger, bc.GetLog().GetSlowThreshold().AsDuration()),
	)
	sec := bc.GetSecurity()
	if reqID := sec.GetRequestId(); reqID.GetEnabled() {
		chain = append(chain, security.RequestIDMiddleware(reqID.GetHeader()))
	}
	md := sec.GetMetadata()
	if len(md.GetPropagatedPrefixes()) > 0 || len(md.GetStripHeaders()) > 0 {
		chain = append(chain, security.MetadataServer(security.MetadataOptions{
			PropagatedPrefixes: md.GetPropagatedPrefixes(),
			StripHeaders:       md.GetStripHeaders(),
		}))
	}
	if rl := bc.GetRateLimit(); rl.GetEnabled() {
		chain = append(chain, withoutGovernanceExempt(ratelimit.Server(rl.GetQps(), int(rl.GetBurst()))))
	}
	if opts.includeAuth {
		if a := bc.GetAuth(); a.GetEnabled() {
			chain = append(chain, auth.Server(auth.MiddlewareOptions{
				Enabled:   true,
				Whitelist: a.GetWhitelist(),
				Verifier:  verifier,
			}))
		}
	}
	// i18n.Errors 位于幂等中间件外层：幂等缓存保存的是 errs.Server 归一化后的
	// 未翻译错误，回放时按当前请求语言重新翻译，避免首次请求语言固化。
	chain = append(chain,
		i18n.Errors(i18n.Default()),
		withoutGovernanceExempt(validate.Validator(validateRequest)),
	)
	if opts.includeIdempotency {
		if idem := bc.GetIdempotency(); idem.GetEnabled() {
			if store == nil {
				store = idempotency.NewStore(idem.GetTtl().AsDuration())
			}
			chain = append(chain, withoutGovernanceExempt(idempotency.Server(idempotency.MiddlewareOptions{
				Enabled:  true,
				Required: idem.GetRequired(),
				Store:    store,
				Methods:  idem.GetMethods(),
			})))
		}
	}
	chain = append(chain, errs.Server())
	return chain
}

// streamingHTTPOperations 记录需要跳过一元超时的 HTTP 流式 RPC operation。
var streamingHTTPOperations = func() map[string]struct{} {
	ops := make(map[string]struct{})
	for _, stream := range v1.TodoService_ServiceDesc.Streams {
		ops["/"+v1.TodoService_ServiceDesc.ServiceName+"/"+stream.StreamName] = struct{}{}
	}
	return ops
}()

// grpcGovernanceOperations 记录需要豁免业务治理中间件（超时、限流、幂等、
// 校验）的 gRPC health 与 reflection operation。认证仍沿用配置白名单。
var grpcGovernanceOperations = map[string]struct{}{
	"/grpc.health.v1.Health/Check":                                   {},
	"/grpc.health.v1.Health/List":                                    {},
	"/grpc.health.v1.Health/Watch":                                   {},
	"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo":      {},
	"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo": {},
}

// isGovernanceExemptOperation 判断当前 gRPC 请求是否属于 health/reflection
// 基础设施 operation。
func isGovernanceExemptOperation(ctx context.Context) bool {
	tr, ok := transport.FromServerContext(ctx)
	if !ok || tr.Kind() != transport.KindGRPC {
		return false
	}
	_, ok = grpcGovernanceOperations[tr.Operation()]
	return ok
}

// withoutGovernanceExempt 包装业务治理中间件，使显式豁免的 gRPC health/
// reflection operation 直接透传到下一层。
func withoutGovernanceExempt(mw middleware.Middleware) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		next := mw(handler)
		return func(ctx context.Context, req any) (any, error) {
			if isGovernanceExemptOperation(ctx) {
				return handler(ctx, req)
			}
			return next(ctx, req)
		}
	}
}

// unaryTimeoutMiddleware 仅为一元业务请求设置超时，流式请求、HTTP 基础设施
// 端点与 gRPC health/reflection 不受影响。
func unaryTimeoutMiddleware(timeout time.Duration) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if timeout <= 0 || shouldSkipUnaryTimeout(ctx) {
				return handler(ctx, req)
			}
			timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return handler(timeoutCtx, req)
		}
	}
}

func shouldSkipUnaryTimeout(ctx context.Context) bool {
	tr, ok := transport.FromServerContext(ctx)
	if !ok {
		return false
	}
	if tr.Kind() == transport.KindHTTP {
		_, ok = streamingHTTPOperations[tr.Operation()]
		return ok
	}
	if tr.Kind() != transport.KindGRPC {
		return false
	}
	_, ok = grpcGovernanceOperations[tr.Operation()]
	return ok
}

func requestContextMiddleware() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			return handler(consts.WithContext(ctx), req)
		}
	}
}

func traceIDMiddleware() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if sc := trace.SpanFromContext(ctx).SpanContext(); sc.IsValid() {
				ctx = consts.WithTraceID(ctx, sc.TraceID().String())
			}
			return handler(ctx, req)
		}
	}
}

func validateRequest(req any) error {
	msg, ok := req.(proto.Message)
	if !ok {
		return nil
	}
	if err := fieldbehavior.ValidateRequiredFields(msg); err != nil {
		return err
	}
	return protovalidate.Validate(msg)
}

var _ = v1.TodoStatus_TODO_STATUS_UNSPECIFIED
