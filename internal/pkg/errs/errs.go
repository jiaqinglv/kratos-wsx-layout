// Package errs 在 Kratos 状态错误之上提供统一的错误封装。
package errs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"kratos-wsx-layout/internal/pkg/redirect"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	httpstatus "github.com/go-kratos/kratos/v3/transport/http/status"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// UnknownReason 用于应用自身未创建的错误。
	UnknownReason = "INTERNAL_ERROR"
	// UnknownMessage 是意外错误返回给客户端的消息。
	UnknownMessage = "internal server error"
	// RedirectUnsupportedReason 是重定向错误出现在非 HTTP 传输层时返回的稳定 Reason。
	RedirectUnsupportedReason = "REDIRECT_UNSUPPORTED"
)

// Error 包装 Kratos 状态错误并可选附加 cause。核心保留 Kratos 状态错误，
// 因此 HTTP 和 gRPC 传输层无需额外转换即可编码。
type Error struct {
	err      *kratoserrors.Error
	grpcCode codes.Code
}

// New 使用给定的 HTTP 状态码、原因和消息返回应用错误。code <= 0 归一为 500。
func New(code int, reason, message string) *Error {
	return &Error{err: kratoserrors.New(normalizeCode(code), reason, message)}
}

func normalizeCode(code int) int {
	if code <= 0 {
		return kratoserrors.UnknownCode
	}
	return code
}

// Newf 返回带格式化消息的应用错误。
func Newf(code int, reason, format string, args ...any) *Error {
	return New(code, reason, fmt.Sprintf(format, args...))
}

// BadRequest 返回映射到 HTTP 400 的错误。
func BadRequest(reason, message string) *Error {
	return &Error{err: kratoserrors.BadRequest(reason, message)}
}

// Unauthorized 返回映射到 HTTP 401 的错误。
func Unauthorized(reason, message string) *Error {
	return &Error{err: kratoserrors.Unauthorized(reason, message)}
}

// Forbidden 返回映射到 HTTP 403 的错误。
func Forbidden(reason, message string) *Error {
	return &Error{err: kratoserrors.Forbidden(reason, message)}
}

// NotFound 返回映射到 HTTP 404 的错误。
func NotFound(reason, message string) *Error {
	return &Error{err: kratoserrors.NotFound(reason, message)}
}

// Conflict 返回映射到 HTTP 409 的错误。
func Conflict(reason, message string) *Error {
	return &Error{err: kratoserrors.Conflict(reason, message)}
}

// TooManyRequests 返回映射到 HTTP 429 的错误。
func TooManyRequests(reason, message string) *Error {
	return &Error{err: kratoserrors.TooManyRequests(reason, message)}
}

// InternalServer 返回映射到 HTTP 500 的错误。
func InternalServer(reason, message string) *Error {
	return &Error{err: kratoserrors.InternalServer(reason, message)}
}

// ServiceUnavailable 返回映射到 HTTP 503 的错误。
func ServiceUnavailable(reason, message string) *Error {
	return &Error{err: kratoserrors.ServiceUnavailable(reason, message)}
}

// GatewayTimeout 返回映射到 HTTP 504 的错误。
func GatewayTimeout(reason, message string) *Error {
	return &Error{err: kratoserrors.GatewayTimeout(reason, message)}
}

// Wrap 使用给定的原因和消息创建新错误并附加 cause。若 cause 是已有 Kratos
// 状态错误则保留其状态码，否则上报为内部错误。cause 可通过 Unwrap 用于日志
// 和调试，但不会在消息中暴露给客户端。
func Wrap(cause error, reason, message string) *Error {
	if cause == nil {
		return nil
	}
	code := kratoserrors.UnknownCode
	var se *kratoserrors.Error
	if errors.As(cause, &se) && se.Code > 0 {
		code = int(se.Code)
	}
	return New(code, reason, message).WithCause(cause)
}

// Wrapf 是支持格式化消息的 Wrap。
func Wrapf(cause error, reason, format string, args ...any) *Error {
	return Wrap(cause, reason, fmt.Sprintf(format, args...))
}

// Normalize 将任意错误转换为 *Error。应用错误、Kratos 错误和 gRPC status 错误
// 保留状态与 Reason；未知错误转为内部错误，原始错误仅作为 cause 附加。
// gRPC status 映射到 >=500 时隐藏原始 message 文本，避免向客户端泄露内部细节。
func Normalize(err error) *Error {
	if err == nil {
		return nil
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		if appErr == nil || appErr.err == nil {
			return InternalServer(UnknownReason, UnknownMessage).WithCause(err)
		}
		return &Error{err: normalizeKratosError(appErr.err), grpcCode: appErr.grpcCode}
	}
	var kratosErr *kratoserrors.Error
	if errors.As(err, &kratosErr) {
		return &Error{err: normalizeKratosError(kratosErr)}
	}
	if st, ok := status.FromError(err); ok && st != nil {
		return normalizeGRPCStatusError(err, st)
	}
	if errors.Is(err, context.Canceled) {
		return normalizeGRPCStatusError(err, status.New(codes.Canceled, err.Error()))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return normalizeGRPCStatusError(err, status.New(codes.DeadlineExceeded, err.Error()))
	}
	return InternalServer(UnknownReason, UnknownMessage).WithCause(err)
}

func normalizeGRPCStatusError(original error, st *status.Status) *Error {
	grpcCode := st.Code()
	code := httpstatus.FromGRPCCode(grpcCode)
	if code < 400 {
		code = kratoserrors.UnknownCode
		grpcCode = codes.OK
	}
	reason := ""
	var metadata map[string]string
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok {
			continue
		}
		if info.GetReason() != "" {
			reason = info.GetReason()
		}
		if len(info.GetMetadata()) > 0 {
			metadata = info.GetMetadata()
		}
		if reason != "" {
			break
		}
	}
	if reason == "" {
		if grpcCode == codes.OK {
			reason = UnknownReason
		} else {
			reason = snakeUpper(grpcCode.String())
		}
	}
	message := st.Message()
	if code >= 500 {
		message = UnknownMessage
	}
	normalized := New(code, reason, message)
	if len(metadata) > 0 {
		normalized = normalized.WithMetadata(metadata)
	}
	normalized = normalized.WithCause(original)
	if grpcCode != codes.OK {
		normalized.grpcCode = grpcCode
	}
	return normalized
}

func snakeUpper(name string) string {
	var builder strings.Builder
	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			builder.WriteByte('_')
		}
		if r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

func normalizeKratosError(err *kratoserrors.Error) *kratoserrors.Error {
	if err == nil {
		return kratoserrors.New(kratoserrors.UnknownCode, UnknownReason, UnknownMessage)
	}
	if err.Code > 0 {
		return err
	}
	fixed := kratoserrors.New(kratoserrors.UnknownCode, err.Reason, err.Message)
	if len(err.Metadata) > 0 {
		md := make(map[string]string, len(err.Metadata))
		for k, v := range err.Metadata {
			md[k] = v
		}
		fixed = fixed.WithMetadata(md)
	}
	return fixed.WithCause(err)
}

// WithCause 返回附加了 cause 的 e 副本。适用于在不改变客户端可见状态的前提
// 下，为日志和 errors.Is 保留原始失败信息。
func (e *Error) WithCause(cause error) *Error {
	if e == nil {
		return nil
	}
	return &Error{err: e.kratos().WithCause(cause), grpcCode: e.grpcCode}
}

// WithMessage 返回替换客户端可见 Message 的副本；Code、Reason、Metadata、
// cause 与原始 grpcCode 保持不变，供 i18n 等边界层本地化错误消息。
func (e *Error) WithMessage(message string) *Error {
	if e == nil || e.err == nil {
		return e
	}
	clone := kratoserrors.Clone(e.err)
	clone.Message = message
	return &Error{err: clone, grpcCode: e.grpcCode}
}

// WithMetadata 返回合并了附加键值元数据的 e 副本，已有元数据会被保留。
func (e *Error) WithMetadata(md map[string]string) *Error {
	if e == nil {
		return nil
	}
	base := e.kratos()
	merged := make(map[string]string, len(base.Metadata)+len(md))
	for k, v := range base.Metadata {
		merged[k] = v
	}
	for k, v := range md {
		merged[k] = v
	}
	return &Error{err: base.WithMetadata(merged), grpcCode: e.grpcCode}
}

func (e *Error) kratos() *kratoserrors.Error {
	if e == nil || e.err == nil {
		return kratoserrors.New(kratoserrors.UnknownCode, UnknownReason, UnknownMessage)
	}
	return normalizeKratosError(e.err)
}

// Code 返回错误携带的 HTTP 状态码。nil、零值或 code <= 0 时归一为 500。
func (e *Error) Code() int {
	if e == nil || e.err == nil || e.err.Code <= 0 {
		return kratoserrors.UnknownCode
	}
	return int(e.err.Code)
}

// Reason 返回错误携带的机器可读原因。
func (e *Error) Reason() string {
	if e == nil || e.err == nil {
		return UnknownReason
	}
	return e.err.Reason
}

// Message 返回错误携带的客户端可见消息。
func (e *Error) Message() string {
	if e == nil || e.err == nil {
		return UnknownMessage
	}
	return e.err.Message
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	if e == nil || e.err == nil {
		return "<nil>"
	}
	return e.err.Error()
}

// Unwrap 暴露底层 Kratos 状态错误，使传输层编码器和 errors.Is/As 正常工作。
func (e *Error) Unwrap() error {
	if e == nil || e.err == nil {
		return nil
	}
	return e.err
}

// Is 报告 target 是否匹配底层 Kratos 状态错误。
func (e *Error) Is(target error) bool {
	if e == nil || e.err == nil {
		return target == nil
	}
	return errors.Is(e.err, target)
}

// GRPCStatus 让 gRPC 使用与原生 Kratos 错误相同的状态码和原因详情编码错误。
// 若错误由 gRPC status 归一化而来，则保留原始 gRPC code，避免经 HTTP 状态码
// 反向映射后丢失精确语义（例如 AlreadyExists -> Aborted）。
func (e *Error) GRPCStatus() *status.Status {
	if e == nil || e.grpcCode == codes.OK {
		return e.kratos().GRPCStatus()
	}
	base := e.kratos()
	st, _ := status.New(e.grpcCode, base.Message).WithDetails(&errdetails.ErrorInfo{
		Reason:   base.Reason,
		Metadata: base.Metadata,
	})
	return st
}

// Server 返回错误归一化中间件，确保原始驱动错误和依赖错误不会泄露给客户端。
// 重定向语义仅在 HTTP 传输（或无 transport 的兼容场景）保留；gRPC 等非 HTTP
// 传输会将重定向错误转换为稳定的 REDIRECT_UNSUPPORTED 错误，隐藏目标地址。
func Server() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			reply, err := next(ctx, req)
			if err != nil {
				if IsRedirect(err) {
					if RedirectSupported(ctx) {
						return reply, err
					}
					return reply, UnsupportedRedirect()
				}
				return reply, Normalize(err)
			}
			return reply, nil
		}
	}
}

// RedirectSupported 报告 ctx 是否允许 HTTP 重定向语义。不存在 transport 的
// 上下文（例如单元测试）保持兼容并视为允许；存在 transport 且 Kind 非 HTTP
// （如 gRPC）时返回 false。
func RedirectSupported(ctx context.Context) bool {
	tr, ok := transport.FromServerContext(ctx)
	if !ok || tr == nil {
		return true
	}
	return tr.Kind() == transport.KindHTTP
}

// UnsupportedRedirect 返回非 HTTP 传输层误用重定向错误时的稳定错误。
// HTTP 501 会映射为 gRPC Unimplemented，消息不包含原始 Location。
func UnsupportedRedirect() *Error {
	return New(http.StatusNotImplemented, RedirectUnsupportedReason, "redirect is not supported for this transport")
}

// redirector 与 transport/http.Redirector 的方法集一致，避免 errs 依赖传输层。
type redirector interface {
	Redirect() (string, int)
}

// IsRedirect 报告 err 或其包装链是否携带有效的 HTTP 重定向语义。typed nil、
// 非受支持状态码以及非法 Location（空值、控制字符、非法 scheme 等）均不视为
// 重定向，交由 Normalize 按普通错误安全处理。
func IsRedirect(err error) bool {
	if err == nil {
		return false
	}
	var rd redirector
	if !errors.As(err, &rd) || isNilRedirector(rd) {
		return false
	}
	location, code := rd.Redirect()
	return redirect.ValidStatus(code) && redirect.ValidateLocation(location) == nil
}

func isNilRedirector(rd redirector) bool {
	value := reflect.ValueOf(rd)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}
