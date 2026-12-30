package logger

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-kratos/kratos/v3/transport/http/status"
	"google.golang.org/grpc/codes"
)

// Redacter 定义对象如何安全地输出到日志。
type Redacter interface {
	Redact() string
}

// redirector 与 Kratos HTTP Redirector 接口结构一致；重定向错误同时实现
// error 与 Redirect()，中间件据此按 3xx 记录而不视为错误。
type redirector interface {
	Redirect() (string, int)
}

const redirectReason = "REDIRECT"

// SlowThreshold 返回一个能标记慢请求的日志中间件。
func SlowThreshold(logger *slog.Logger, threshold time.Duration) middleware.Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (reply any, err error) {
			code := int32(status.FromGRPCCode(codes.OK))
			var reason, kind, operation string
			startTime := time.Now()
			if info, ok := transport.FromServerContext(ctx); ok {
				kind = info.Kind().String()
				operation = info.Operation()
			}
			reply, err = handler(ctx, req)
			if se := errors.FromError(err); se != nil {
				code = se.Code
				reason = se.Reason
			}
			redirected := false
			if err != nil {
				var rd redirector
				if stderrors.As(err, &rd) {
					redirected = true
					_, statusCode := rd.Redirect()
					code = int32(statusCode)
					reason = redirectReason
				}
			}
			latency := time.Since(startTime)
			level := slog.LevelInfo
			if err != nil && !redirected {
				level = slog.LevelError
			} else if threshold > 0 && latency >= threshold {
				level = slog.LevelWarn
			}
			attrs := []slog.Attr{
				slog.String("kind", "server"),
				slog.String("component", kind),
				slog.String("operation", operation),
				slog.String("args", redactArgs(req)),
				slog.Int64("code", int64(code)),
				slog.String("reason", reason),
				slog.Float64("latency", latency.Seconds()),
			}
			if threshold > 0 && latency >= threshold {
				attrs = append(attrs, slog.Bool("slow", true))
			}
			if id := consts.RequestIDFromContext(ctx); id != "" {
				attrs = append(attrs, slog.String("request_id", id))
			}
			if id := consts.UserIDFromContext(ctx); id != "" {
				attrs = append(attrs, slog.String("user_id", id))
			}
			if err != nil && !redirected {
				attrs = append(attrs, slog.Any("error", err))
			}
			logger.LogAttrs(ctx, level, "server request", attrs...)
			return reply, err
		}
	}
}

func redactArgs(req any) string {
	var raw string
	if redacter, ok := req.(Redacter); ok {
		raw = redacter.Redact()
	} else if stringer, ok := req.(fmt.Stringer); ok {
		raw = stringer.String()
	} else {
		raw = fmt.Sprintf("%+v", req)
	}
	return RedactString(raw)
}
