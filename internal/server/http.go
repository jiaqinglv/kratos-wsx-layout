package server

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	stdhttp "net/http"
	"runtime"
	"sync"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/i18n"
	"kratos-wsx-layout/internal/pkg/idempotency"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/pkg/response"
	"kratos-wsx-layout/internal/pkg/security"
	"kratos-wsx-layout/internal/service"
	"github.com/go-kratos/kratos/v3/transport/http"
	kratospprof "github.com/go-kratos/kratos/v3/transport/http/pprof"
	"go.opentelemetry.io/otel/trace"
)

// NewHTTPServer 创建 HTTP 服务；可选传入共享幂等 Store 以保证 HTTP 与 gRPC 一致。
func NewHTTPServer(
	bc *conf.Bootstrap,
	todo *service.TodoService,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	healthChecker *health.Checker,
	verifier auth.Verifier,
	stores ...*idempotency.Store,
) *http.Server {
	var store *idempotency.Store
	if len(stores) > 0 {
		store = stores[0]
	}
	return NewHTTPServerWithStore(bc, todo, logger, tracerProvider, metricsExporter, healthChecker, verifier, store, nil)
}

// NewHTTPServerWithStore 创建 HTTP 服务，并与 gRPC 共享幂等结果 Store；
// 启用 wsx WebSocket 时在同一 HTTP 端口注册升级路由。
func NewHTTPServerWithStore(
	bc *conf.Bootstrap,
	todo *service.TodoService,
	logger *slog.Logger,
	tracerProvider trace.TracerProvider,
	metricsExporter *metrics.Exporter,
	healthChecker *health.Checker,
	verifier auth.Verifier,
	store *idempotency.Store,
	wsServer *WSServer,
) *http.Server {
	c := bc.GetServer()
	sec := bc.GetSecurity()
	wsPath := wsServer.Path()
	filters := []http.FilterFunc{
		// FilterChain 首个为最外层：RequestContext 初始化请求级上下文容器，
		// recovery 位于其内、其余 filter 与 router 之外，可兜底 CORS/RequestID/
		// ClientIP 及路由处理的 panic；panic 时 recovery 持有的请求上下文尚未
		// 包含 RequestID 写入的 request_id，可接受。
		security.RequestContext(),
		securityHeadersFilter(),
		i18n.HTTPFilter(i18n.Default()),
		httpRecoveryFilter(logger),
		stripHTTPHeadersFilter(sec.GetMetadata().GetStripHeaders()),
	}
	if sec.GetCors().GetEnabled() {
		cors := sec.GetCors()
		filters = append(filters, security.CORS(security.CORSOptions{
			Enabled:          true,
			AllowedOrigins:   cors.GetAllowedOrigins(),
			AllowedMethods:   cors.GetAllowedMethods(),
			AllowedHeaders:   cors.GetAllowedHeaders(),
			AllowCredentials: cors.GetAllowCredentials(),
			MaxAge:           cors.GetMaxAge().AsDuration(),
		}))
	}
	if sec.GetRequestId().GetEnabled() {
		filters = append(filters, security.RequestID(sec.GetRequestId().GetHeader()))
	}
	filters = append(filters,
		security.ClientIPWithOptions(security.ClientIPOptions{
			TrustedProxies: sec.GetTrustedProxies(),
		}),
		streamLifecycleFilter(wsPath),
	)
	opts := []http.ServerOption{
		// 显式禁用 Kratos 默认 1s 服务级超时；一元请求超时由中间件按配置施加，
		// 避免 SSE/WebSocket 与 /readyz 等基础设施端点被截断。
		http.Timeout(0),
		http.Middleware(unaryMiddlewares(
			bc, logger, tracerProvider, metricsExporter, verifier, store,
			c.GetHttp().GetTimeout().AsDuration(),
		)...),
		http.Filter(filters...),
		http.ResponseEncoder(response.EncodeResponse),
		http.ErrorEncoder(func(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
			encodeErrorWithLogger(logger, w, r, err)
		}),
		http.NotFoundHandler(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			encodeErrorWithLogger(logger, w, r, errs.NotFound("NOT_FOUND", stdhttp.StatusText(stdhttp.StatusNotFound)))
		})),
		http.MethodNotAllowedHandler(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			encodeErrorWithLogger(logger, w, r, errs.New(stdhttp.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", stdhttp.StatusText(stdhttp.StatusMethodNotAllowed)))
		})),
	}
	if c.GetHttp().GetNetwork() != "" {
		opts = append(opts, http.Network(c.GetHttp().GetNetwork()))
	}
	if c.GetHttp().GetAddr() != "" {
		opts = append(opts, http.Address(c.GetHttp().GetAddr()))
	}
	srv := http.NewServer(opts...)
	v1.RegisterTodoServiceHTTPServer(srv, todo)
	wsServer.register(srv)

	if metricsExporter != nil && bc.GetMetrics().GetEnabled() {
		path := bc.GetMetrics().GetPath()
		if path == "" {
			path = "/metrics"
		}
		srv.Handle(path, metricsExporter.Handler)
	}
	if healthChecker == nil {
		healthChecker = health.New()
	}
	srv.HandleFunc("/healthz", healthChecker.HTTPHandler(true))
	srv.HandleFunc("/readyz", healthChecker.HTTPHandler(false))
	if c.GetPprof() {
		srv.HandlePrefix("/debug/pprof/", kratospprof.NewHandler())
	}
	registerOpenAPI(srv)
	return srv
}

// streamingHTTPPaths 记录长连接 HTTP 流式路由路径（需与 proto HTTP 规则同步），
// 供停机时取消对应请求上下文。
var streamingHTTPPaths = map[string]struct{}{
	"/v1/todos/watch": {},
	"/v1/todos/sync":  {},
}

// securityHeadersFilter 为所有 HTTP 响应补充基础安全头，已由下游设置的值不覆盖。
func securityHeadersFilter() http.FilterFunc {
	return func(next stdhttp.Handler) stdhttp.Handler {
		return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			h := w.Header()
			if h.Get("X-Content-Type-Options") == "" {
				h.Set("X-Content-Type-Options", "nosniff")
			}
			if h.Get("Referrer-Policy") == "" {
				h.Set("Referrer-Policy", "no-referrer")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// stripHTTPHeadersFilter 在路由前删除配置的敏感请求头。
func stripHTTPHeadersFilter(names []string) http.FilterFunc {
	cleaned := make([]string, 0, len(names))
	for _, name := range names {
		if name != "" {
			cleaned = append(cleaned, name)
		}
	}
	if len(cleaned) == 0 {
		return func(next stdhttp.Handler) stdhttp.Handler { return next }
	}
	return func(next stdhttp.Handler) stdhttp.Handler {
		return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			security.StripHTTPHeaders(r, cleaned...)
			next.ServeHTTP(w, r)
		})
	}
}

// streamLifecycleFilter 为长连接 HTTP 流注册停机取消上下文；停机后新流立即
// 以 503 拒绝。对 hijacked 连接（WebSocket）在派生 ctx 取消时主动关闭底层
// 连接以尽量中断阻塞中的 RecvMsg；SSE 等未 hijack 的响应在 StopTimeout 后
// 由 Kratos HTTP Stop 强制清理。
func streamLifecycleFilter(extraPaths ...string) http.FilterFunc {
	return func(next stdhttp.Handler) stdhttp.Handler {
		return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			if !isStreamingHTTPPath(r.URL.Path, extraPaths) {
				next.ServeHTTP(w, r)
				return
			}
			ctx, release := trackStream(r.Context())
			defer release()
			if ctx.Err() != nil {
				encodeError(w, r, errs.ServiceUnavailable("SHUTTING_DOWN", "server is shutting down"))
				return
			}
			sw := newStreamResponseWriter(w)
			stop := context.AfterFunc(ctx, sw.closeHijacked)
			defer stop()
			next.ServeHTTP(sw, r.WithContext(ctx))
		})
	}
}

// isStreamingHTTPPath 报告路径是否为需要跟踪的长连接路由（内置流式 RPC 或 wsx 路径）。
func isStreamingHTTPPath(path string, extraPaths []string) bool {
	if _, ok := streamingHTTPPaths[path]; ok {
		return true
	}
	for _, p := range extraPaths {
		if p != "" && p == path {
			return true
		}
	}
	return false
}

// streamResponseWriter 透传底层 ResponseWriter 的可选能力（Flusher/Unwrap），
// 并记录 WebSocket 升级后 hijacked 的底层连接，供停机时主动关闭。
type streamResponseWriter struct {
	stdhttp.ResponseWriter
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

func newStreamResponseWriter(w stdhttp.ResponseWriter) *streamResponseWriter {
	return &streamResponseWriter{ResponseWriter: w}
}

func (w *streamResponseWriter) Unwrap() stdhttp.ResponseWriter {
	return w.ResponseWriter
}

func (w *streamResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(stdhttp.Flusher); ok {
		flusher.Flush()
	}
}

func (w *streamResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(stdhttp.Hijacker)
	if !ok {
		return nil, nil, errors.New("http: response writer does not support hijacking")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.mu.Lock()
	w.conn = conn
	closed := w.closed
	w.mu.Unlock()
	if closed {
		_ = conn.Close()
	}
	return conn, rw, nil
}

func (w *streamResponseWriter) closeHijacked() {
	w.mu.Lock()
	w.closed = true
	conn := w.conn
	w.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// httpRecoveryFilter 在路由与参数绑定之外兜底捕获 panic，并以统一信封编码错误。
func httpRecoveryFilter(logger *slog.Logger) http.FilterFunc {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next stdhttp.Handler) stdhttp.Handler {
		return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					buf := make([]byte, 64<<10)
					n := runtime.Stack(buf, false)
					logger.ErrorContext(r.Context(), "http panic recovered",
						slog.Any("panic", rec),
						slog.String("stack", string(buf[:n])),
						slog.String("request_id", consts.RequestIDFromContext(r.Context())),
						slog.String("trace_id", consts.TraceIDFromContext(r.Context())),
					)
					response.EncodeError(w, r, errs.InternalServer(errs.UnknownReason, errs.UnknownMessage))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// encodeError 统一归一化绑定等阶段产生的原始错误，同时保留重定向错误语义。
func encodeError(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
	encodeErrorWithLogger(nil, w, r, err)
}

// encodeErrorWithLogger 在统一错误信封之外记录脱敏的边界错误日志（仅
// code/reason/方法/路径/关联 ID，不记录原始错误消息或请求内容），覆盖绑定、
// 404/405 等绕过服务中间件链的错误。
func encodeErrorWithLogger(logger *slog.Logger, w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
	if err == nil {
		return
	}
	var rd http.Redirector
	if errors.As(err, &rd) {
		response.EncodeError(w, r, err)
		return
	}
	normalized := errs.Normalize(err)
	if logger != nil {
		logHTTPBoundaryError(logger, r, normalized)
	}
	response.EncodeError(w, r, i18n.Default().TranslateError(r.Context(), normalized))
}

func logHTTPBoundaryError(logger *slog.Logger, r *stdhttp.Request, appErr *errs.Error) {
	level := slog.LevelWarn
	if appErr.Code() >= 500 {
		level = slog.LevelError
	}
	logger.Log(r.Context(), level, "http boundary error",
		slog.Int("code", appErr.Code()),
		slog.String("reason", appErr.Reason()),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("request_id", consts.RequestIDFromContext(r.Context())),
		slog.String("trace_id", consts.TraceIDFromContext(r.Context())),
	)
}
