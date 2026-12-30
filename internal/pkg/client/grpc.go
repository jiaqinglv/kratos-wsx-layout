package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"strings"
	"unicode"

	"kratos-wsx-layout/internal/pkg/breaker"
	"kratos-wsx-layout/internal/pkg/errs"
	kratottracing "github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	mdmw "github.com/go-kratos/kratos/v3/middleware/metadata"
	kratosregistry "github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport"
	kratosgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	thingrpc "google.golang.org/grpc"
	grpcmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// GRPCOptions 配置 gRPC 客户端。
type GRPCOptions struct {
	Options
	Endpoint  string
	Discovery kratosregistry.Discovery
	TLSConfig *tls.Config
}

// NewGRPC 创建带治理中间件的 gRPC 客户端连接。
func NewGRPC(ctx context.Context, opts GRPCOptions) (*thingrpc.ClientConn, error) {
	if opts.Endpoint == "" {
		return nil, errs.BadRequest("GRPC_ENDPOINT_REQUIRED", "grpc endpoint is required")
	}
	logger := opts.logger()
	unary := []middleware.Middleware{
		timeoutMiddleware(opts.Options),
		mdmw.Client(mdmw.WithPropagatedPrefix("x-md-")),
		kratottracing.Client(kratottracing.WithTracerProvider(opts.tracer())),
		logging.Client(logger),
	}
	// retry 位于 breaker 外层：每次尝试单独经过熔断器，重试失败会计入熔断，
	// 熔断打开后立即返回 CIRCUIT_OPEN 且不再重试。
	unary = append(unary, retryUnaryMiddleware(opts.Options))
	if opts.BreakerEnabled {
		unary = append(unary, breaker.Middleware(opts.breakerOptions("grpc-client")))
	}
	unary = append(unary, normalizeErrorMiddleware())

	stream := []middleware.Middleware{
		mdmw.Client(mdmw.WithPropagatedPrefix("x-md-")),
		kratottracing.Client(kratottracing.WithTracerProvider(opts.tracer())),
		logging.Client(logger),
	}
	// 流式 RPC 的 SendMsg/RecvMsg 每次调用同样经过按 operation 隔离的熔断器，
	// 熔断打开时直接拒绝，不做重试。
	if opts.BreakerEnabled {
		stream = append(stream, breaker.Middleware(opts.breakerOptions("grpc-client-stream")))
	}
	stream = append(stream, normalizeErrorMiddleware())

	clientOpts := []kratosgrpc.ClientOption{
		kratosgrpc.WithEndpoint(opts.Endpoint),
		kratosgrpc.WithMiddleware(unary...),
		kratosgrpc.WithStreamMiddleware(stream...),
		kratosgrpc.WithHealthCheck(true),
		// 关闭 Kratos 内置默认/超时包装，由 timeoutMiddleware 记录父上下文
		// 并区分客户端自超时与调用方取消。
		kratosgrpc.WithTimeout(0),
	}
	if opts.Discovery != nil {
		clientOpts = append(clientOpts, kratosgrpc.WithDiscovery(opts.Discovery))
	}
	if opts.TLSConfig != nil {
		clientOpts = append(clientOpts, kratosgrpc.WithTLSConfig(opts.TLSConfig))
	}
	if opts.UserAgent != "" {
		clientOpts = append(clientOpts, kratosgrpc.WithOptions(thingrpc.WithUserAgent(opts.UserAgent)))
	}
	return kratosgrpc.NewClient(ctx, clientOpts...)
}

func timeoutMiddleware(opts Options) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			ctx, cancel := withClientTimeout(ctx, opts.Timeout)
			defer cancel()
			reply, err := handler(ctx, req)
			return reply, mapClientTimeoutError(ctx, err)
		}
	}
}

func retryUnaryMiddleware(opts Options) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if opts.MaxRetries <= 0 || !shouldRetryGRPC(ctx, opts) {
				return handler(ctx, req)
			}
			for attempt := 0; ; attempt++ {
				reply, err := handler(ctx, req)
				if err == nil {
					return reply, nil
				}
				if attempt >= opts.MaxRetries || !retryableGRPCError(err) {
					return reply, err
				}
				if !sleepBackoff(ctx, opts.RetryBackoff, attempt) {
					return nil, mapClientTimeoutError(ctx, ctx.Err())
				}
			}
		}
	}
}

func shouldRetryGRPC(ctx context.Context, opts Options) bool {
	operation := ""
	if tr, ok := transport.FromClientContext(ctx); ok {
		operation = tr.Operation()
	}
	idempotent := isIdempotentOperation(operation) || hasIdempotencyKey(ctx)
	return shouldRetryOperation(opts, operation, "", idempotent)
}

var idempotentMethodWords = map[string]struct{}{
	"get": {}, "list": {}, "query": {}, "find": {}, "search": {}, "count": {},
	"exists": {}, "read": {}, "watch": {}, "batchget": {}, "head": {},
	"health": {}, "check": {},
}

func isIdempotentOperation(operation string) bool {
	method := operation
	if i := strings.LastIndex(method, "/"); i >= 0 {
		method = method[i+1:]
	}
	if method == "" {
		return false
	}
	words := splitCamelWords(method)
	first := strings.ToLower(words[0])
	if _, ok := idempotentMethodWords[first]; ok {
		return true
	}
	// BatchGet 等组合方法名：仅当完整词为 batch + get 时视为只读。
	return first == "batch" && len(words) > 1 && strings.ToLower(words[1]) == "get"
}

func splitCamelWords(method string) []string {
	runes := []rune(method)
	if len(runes) == 0 {
		return nil
	}
	words := make([]string, 0, 2)
	start := 0
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && !unicode.IsUpper(runes[i-1]) {
			words = append(words, string(runes[start:i]))
			start = i
		}
	}
	words = append(words, string(runes[start:]))
	return words
}

func hasIdempotencyKey(ctx context.Context) bool {
	if md, ok := metadata.FromClientContext(ctx); ok {
		if hasKey(md.Get("idempotency-key")) || hasKey(md.Get("x-idempotency-key")) {
			return true
		}
	}
	if md, ok := grpcmetadata.FromOutgoingContext(ctx); ok {
		if hasKey(strings.Join(md.Get("idempotency-key"), ",")) || hasKey(strings.Join(md.Get("x-idempotency-key"), ",")) {
			return true
		}
	}
	if tr, ok := transport.FromClientContext(ctx); ok && tr.RequestHeader() != nil {
		if hasKey(tr.RequestHeader().Get("idempotency-key")) || hasKey(tr.RequestHeader().Get("x-idempotency-key")) {
			return true
		}
	}
	return false
}

func hasKey(value string) bool {
	return strings.TrimSpace(value) != ""
}

func normalizeErrorMiddleware() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			reply, err := handler(ctx, req)
			if err == nil {
				return reply, nil
			}
			return reply, normalizeClientError(mapClientTimeoutError(ctx, err))
		}
	}
}

func normalizeClientError(err error) error {
	if err == nil {
		return nil
	}
	// 流式 RPC 正常结束返回 io.EOF，调用方取消/超时也需保留，不能归一为 500。
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) {
		return appErr
	}
	se := kerrors.FromError(err)
	if _, ok := status.FromError(err); ok && se != nil {
		code := int(se.Code)
		reason := se.Reason
		message := se.Message
		if code >= 500 {
			// 5xx 对外隐藏上游内部 message，同时保留可区分的状态码与原因。
			message = "outbound dependency call failed"
			if reason == "" || reason == kerrors.UnknownReason {
				switch code {
				case 503:
					reason = "CLIENT_UNAVAILABLE"
				case 504:
					reason = "CLIENT_TIMEOUT"
				default:
					reason = "CLIENT_ERROR"
				}
			}
		}
		normalized := errs.New(code, reason, message).WithCause(err)
		if len(se.Metadata) > 0 {
			normalized = normalized.WithMetadata(se.Metadata)
		}
		return normalized
	}
	return errs.InternalServer("CLIENT_ERROR", "outbound dependency call failed").WithCause(err)
}
