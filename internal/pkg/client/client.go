// Package client 提供出站 HTTP 与 gRPC 客户端封装：超时、重试、熔断、
// trace/metadata 透传、统一日志与错误映射。
package client

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	nethttp "net/http"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/breaker"
	"kratos-wsx-layout/internal/pkg/errs"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Options 是出站客户端共用配置。
type Options struct {
	Timeout          time.Duration
	MaxRetries       int
	RetryBackoff     time.Duration
	BreakerEnabled   bool
	BreakerThreshold int
	BreakerTimeout   time.Duration
	UserAgent        string
	TracerProvider   trace.TracerProvider
	Logger           *slog.Logger
	BaseTransport    nethttp.RoundTripper
	// ResponseEnvelope 为 true 时，DoJSON 按统一 HTTP 响应 envelope 解码，
	// 并将错误响应中的 reason/message/metadata 映射为 *errs.Error。
	ResponseEnvelope bool
	// RetryNonIdempotent 允许对非幂等调用重试，默认 false：仅 GET/只读类
	// operation 或携带 Idempotency-Key 的调用会重试。
	RetryNonIdempotent bool
	// RetryableOperations 显式声明允许重试的 operation（完整 operation 或方法名）。
	RetryableOperations []string
	// RetryPredicate 自定义重试判断；非 nil 时优先于默认幂等判断。
	RetryPredicate func(operation string) bool
	// BreakerMaxOperations 限制每个客户端按 operation 缓存的熔断器数量。
	BreakerMaxOperations int
	// MaxRetryBodyBytes 是 HTTP 可重试请求体的最大缓冲字节数。<=0 使用默认
	// 1MiB；超过上限的请求不缓冲并禁用本次重试。
	MaxRetryBodyBytes int64
}

const (
	upstreamTimeoutReason  = "UPSTREAM_TIMEOUT"
	upstreamTimeoutMessage = "upstream request timed out"
)

type clientTimeoutContextKey struct{}

type clientTimeoutInfo struct {
	parent context.Context
}

// withClientTimeout 在客户端自身 Timeout 外记录父上下文，使后续可以区分
// 客户端自超时与调用方取消/调用方 deadline。
func withClientTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	ctx = context.WithValue(ctx, clientTimeoutContextKey{}, &clientTimeoutInfo{parent: ctx})
	return context.WithTimeout(ctx, timeout)
}

// mapClientTimeoutError 将客户端自身 Timeout 触发的 DeadlineExceeded 映射为
// 稳定且不泄露内部细节的 504 错误，使熔断器按失败计数；调用方取消或父
// context 自身超时保持原语义。
func mapClientTimeoutError(ctx context.Context, err error) error {
	if err == nil || ctx == nil {
		return err
	}
	info, ok := ctx.Value(clientTimeoutContextKey{}).(*clientTimeoutInfo)
	if !ok || info == nil || info.parent == nil || info.parent.Err() != nil {
		return err
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !isDeadlineError(err) {
		return err
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) && appErr.Reason() == upstreamTimeoutReason {
		return err
	}
	return errs.GatewayTimeout(upstreamTimeoutReason, upstreamTimeoutMessage).WithCause(err)
}

func isDeadlineError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if se, ok := status.FromError(err); ok && se.Code() == codes.DeadlineExceeded {
		return true
	}
	return false
}

func (o Options) tracer() trace.TracerProvider {
	if o.TracerProvider == nil {
		return noop.NewTracerProvider()
	}
	return o.TracerProvider
}

func (o Options) breakerOptions(name string) breaker.Options {
	return breaker.Options{
		Name:             name,
		Timeout:          o.BreakerTimeout,
		FailureThreshold: o.BreakerThreshold,
		MaxBreakers:      o.BreakerMaxOperations,
		IsSuccessful:     clientIsSuccessful,
	}
}

// clientIsSuccessful 在默认熔断成功判定之外，将流式 RPC 正常结束的 io.EOF
// 视为成功，避免 RecvMsg 返回 EOF 时误计失败。context 错误由默认判定处理。
func clientIsSuccessful(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	return breaker.DefaultIsSuccessful(err)
}

// shouldRetryOperation 统一 HTTP 与 gRPC 的重试策略判断。
func shouldRetryOperation(opts Options, operation, method string, idempotent bool) bool {
	if opts.RetryPredicate != nil {
		return opts.RetryPredicate(operation)
	}
	if opts.RetryNonIdempotent {
		return true
	}
	for _, allowed := range opts.RetryableOperations {
		if allowed == "" {
			continue
		}
		if allowed == operation || strings.HasSuffix(operation, "/"+allowed) {
			return true
		}
		if method != "" && (strings.EqualFold(allowed, method) || allowed == method+" "+operation) {
			return true
		}
	}
	return idempotent
}

func (o Options) logger() *slog.Logger {
	if o.Logger == nil {
		return slog.Default()
	}
	return o.Logger
}

func retryBackoffDuration(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 50 * time.Millisecond
	}
	const maxBackoff = 5 * time.Second
	if base >= maxBackoff {
		return maxBackoff
	}
	if attempt < 0 {
		attempt = 0
	}
	delay := base
	for i := 0; i < attempt; i++ {
		if delay > maxBackoff/2 {
			return maxBackoff
		}
		delay *= 2
	}
	return delay
}

func sleepBackoff(ctx context.Context, base time.Duration, attempt int) bool {
	timer := time.NewTimer(retryBackoffDuration(base, attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func retryableStatus(code int) bool {
	switch code {
	case nethttp.StatusRequestTimeout, nethttp.StatusTooManyRequests,
		nethttp.StatusInternalServerError, nethttp.StatusBadGateway,
		nethttp.StatusServiceUnavailable, nethttp.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func mapHTTPStatus(code int) *errs.Error {
	switch code {
	case nethttp.StatusBadRequest, nethttp.StatusUnprocessableEntity:
		return errs.BadRequest("HTTP_BAD_REQUEST", nethttp.StatusText(code))
	case nethttp.StatusUnauthorized:
		return errs.Unauthorized("HTTP_UNAUTHORIZED", nethttp.StatusText(code))
	case nethttp.StatusForbidden:
		return errs.Forbidden("HTTP_FORBIDDEN", nethttp.StatusText(code))
	case nethttp.StatusNotFound:
		return errs.NotFound("HTTP_NOT_FOUND", nethttp.StatusText(code))
	case nethttp.StatusConflict:
		return errs.Conflict("HTTP_CONFLICT", nethttp.StatusText(code))
	case nethttp.StatusTooManyRequests:
		return errs.TooManyRequests("HTTP_TOO_MANY_REQUESTS", nethttp.StatusText(code))
	case nethttp.StatusServiceUnavailable:
		return errs.ServiceUnavailable("HTTP_SERVICE_UNAVAILABLE", nethttp.StatusText(code))
	case nethttp.StatusGatewayTimeout:
		return errs.GatewayTimeout("HTTP_GATEWAY_TIMEOUT", nethttp.StatusText(code))
	default:
		if code >= 500 {
			return errs.InternalServer("HTTP_INTERNAL_ERROR", nethttp.StatusText(code))
		}
		return errs.New(code, "HTTP_ERROR", nethttp.StatusText(code))
	}
}

func retryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) {
		if isCircuitOpenReason(appErr.Reason()) {
			return false
		}
		return retryableStatus(appErr.Code())
	}
	var kErr *kerrors.Error
	if errors.As(err, &kErr) {
		if isCircuitOpenReason(kErr.Reason) {
			return false
		}
		return retryableStatus(int(kErr.Code))
	}
	// 仅网络层瞬态/超时错误可重试；URL/证书/解析等确定性错误不重试。
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	return false
}

func isCircuitOpenReason(reason string) bool {
	return reason == "CIRCUIT_OPEN" || strings.EqualFold(reason, "HTTP_CIRCUIT_OPEN")
}

func retryableGRPCError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) && isCircuitOpenReason(appErr.Reason()) {
		return false
	}
	if se, ok := status.FromError(err); ok {
		switch se.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.Internal:
			return true
		default:
			return false
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return false
}
