// Package security 提供 CORS、Request-ID 与 metadata 透传/清理等通用安全中间件。
package security

import (
	"context"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/idgen"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	grpcmetadata "google.golang.org/grpc/metadata"
)

// CORSOptions 配置 CORS。
type CORSOptions struct {
	Enabled          bool
	AllowedOrigins   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	AllowCredentials bool
	MaxAge           time.Duration
}

// ValidateCORSOptions 校验 CORS 配置；通配符 Origin 不允许与凭据同时启用。
func ValidateCORSOptions(opts CORSOptions) error {
	if !opts.Enabled || !opts.AllowCredentials {
		return nil
	}
	for _, origin := range opts.AllowedOrigins {
		if strings.TrimSpace(origin) == "*" {
			return errors.New("security: wildcard CORS origin cannot be combined with credentials")
		}
	}
	return nil
}

type methodMatcher struct {
	allowAll bool
	methods  map[string]struct{}
}

func newMethodMatcher(allowed []string) methodMatcher {
	matcher := methodMatcher{methods: make(map[string]struct{}, len(allowed))}
	for _, item := range allowed {
		item = strings.ToUpper(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if item == "*" {
			matcher.allowAll = true
			continue
		}
		matcher.methods[item] = struct{}{}
	}
	return matcher
}

func (m methodMatcher) allows(method string) bool {
	if m.allowAll {
		return true
	}
	_, ok := m.methods[strings.ToUpper(strings.TrimSpace(method))]
	return ok
}

type headerMatcher struct {
	allowAll bool
	exact    map[string]struct{}
	prefixes []string
}

func newHeaderMatcher(allowed []string) headerMatcher {
	matcher := headerMatcher{exact: make(map[string]struct{}, len(allowed))}
	for _, item := range allowed {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if item == "*" {
			matcher.allowAll = true
			continue
		}
		if strings.HasSuffix(item, "-") {
			matcher.prefixes = append(matcher.prefixes, item)
			continue
		}
		matcher.exact[item] = struct{}{}
	}
	return matcher
}

func (h headerMatcher) allows(name string) bool {
	if h.allowAll {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	if _, ok := h.exact[lower]; ok {
		return true
	}
	for _, prefix := range h.prefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// CORS 返回 HTTP CORS 过滤器。
//
// 安全默认：AllowedOrigins 为空时不放行任何跨域请求；AllowedOrigins 中的 "*"
// 与 AllowCredentials 同时配置时按失败关闭处理（忽略通配符），并建议在启动
// 阶段通过 ValidateCORSOptions 报告配置错误。配置切片会在构造时复制。
func CORS(opts CORSOptions) func(http.Handler) http.Handler {
	methods := append([]string(nil), opts.AllowedMethods...)
	if len(methods) == 0 {
		methods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	}
	headers := append([]string(nil), opts.AllowedHeaders...)
	if len(headers) == 0 {
		headers = []string{"Content-Type", "Authorization", "Idempotency-Key", "X-Request-ID"}
	}
	allowedOrigins := make(map[string]struct{}, len(opts.AllowedOrigins))
	allowAllOrigins := false
	for _, origin := range opts.AllowedOrigins {
		normalized := strings.ToLower(strings.TrimSpace(origin))
		if normalized == "" {
			continue
		}
		if normalized == "*" {
			allowAllOrigins = true
			continue
		}
		allowedOrigins[normalized] = struct{}{}
	}
	allowCredentials := opts.AllowCredentials
	if allowCredentials && allowAllOrigins {
		// 通配符与凭据组合不安全：失败关闭，忽略通配符。
		allowAllOrigins = false
	}
	methodsHeader := strings.Join(methods, ", ")
	headersHeader := strings.Join(headers, ", ")
	methodMatcher := newMethodMatcher(methods)
	headerMatcher := newHeaderMatcher(headers)
	maxAge := ""
	if opts.MaxAge > 0 {
		maxAge = strconv.Itoa(int(opts.MaxAge.Seconds()))
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !opts.Enabled {
				next.ServeHTTP(w, r)
				return
			}
			origin := r.Header.Get("Origin")
			allowedOrigin := ""
			if origin != "" {
				if allowAllOrigins {
					allowedOrigin = "*"
				} else if _, ok := allowedOrigins[strings.ToLower(strings.TrimSpace(origin))]; ok {
					allowedOrigin = origin
				}
			}
			if allowedOrigin != "" {
				w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
				if allowedOrigin != "*" {
					w.Header().Add("Vary", "Origin")
				}
				if allowCredentials {
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				if allowedOrigin == "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				requestedMethod := r.Header.Get("Access-Control-Request-Method")
				if !methodMatcher.allows(requestedMethod) {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.Header().Set("Access-Control-Allow-Methods", methodsHeader)
				requestedHeaders := r.Header.Get("Access-Control-Request-Headers")
				if requestedHeaders != "" {
					allowed, ok := filterAllowedHeaders(requestedHeaders, headerMatcher)
					if !ok {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.Header().Set("Access-Control-Allow-Headers", allowed)
				} else {
					w.Header().Set("Access-Control-Allow-Headers", headersHeader)
				}
				if maxAge != "" {
					w.Header().Set("Access-Control-Max-Age", maxAge)
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func methodAllowed(method string, allowed []string) bool {
	return newMethodMatcher(allowed).allows(method)
}

func filterAllowedHeaders(requested string, allowed headerMatcher) (string, bool) {
	var kept []string
	for _, raw := range strings.Split(requested, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !allowed.allows(name) {
			return "", false
		}
		kept = append(kept, name)
	}
	return strings.Join(kept, ", "), true
}

func headerAllowed(name string, allowed []string) bool {
	return newHeaderMatcher(allowed).allows(name)
}

// ClientIPOptions 配置客户端 IP 解析。TrustedProxies 支持单个 IP 或 CIDR；
// 仅当直连地址属于可信代理时才读取 X-Forwarded-For / X-Real-IP。
type ClientIPOptions struct {
	TrustedProxies []string
}

type trustedProxies struct {
	ips  []net.IP
	nets []*net.IPNet
}

func newTrustedProxies(entries []string) trustedProxies {
	var trusted trustedProxies
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			_, network, err := net.ParseCIDR(entry)
			if err != nil {
				continue
			}
			trusted.nets = append(trusted.nets, network)
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			trusted.ips = append(trusted.ips, ip)
		}
	}
	return trusted
}

func (t trustedProxies) contains(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, addr := range t.ips {
		if addr.Equal(ip) {
			return true
		}
	}
	for _, network := range t.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP 返回将客户端 IP 写入 context 的 HTTP 过滤器。默认仅信任 RemoteAddr，
// 忽略客户端可伪造的代理头。
func ClientIP() func(http.Handler) http.Handler {
	return ClientIPWithOptions(ClientIPOptions{})
}

// ClientIPWithOptions 返回可配置可信代理的客户端 IP 过滤器。
func ClientIPWithOptions(opts ClientIPOptions) func(http.Handler) http.Handler {
	trusted := newTrustedProxies(opts.TrustedProxies)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := consts.WithClientIP(r.Context(), clientIP(r, trusted))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func clientIP(r *http.Request, trusted trustedProxies) string {
	remote := remoteIP(r.RemoteAddr)
	remoteAddr := net.ParseIP(remote)
	if remoteAddr == nil || !trusted.contains(remoteAddr) {
		return remote
	}
	if forwarded := r.Header.Values("X-Forwarded-For"); len(forwarded) > 0 {
		parts := make([]string, 0, len(forwarded))
		for _, value := range forwarded {
			parts = append(parts, strings.Split(value, ",")...)
		}
		fallback := ""
		for i := len(parts) - 1; i >= 0; i-- {
			candidate := strings.TrimSpace(parts[i])
			if candidate == "" {
				continue
			}
			ip := net.ParseIP(candidate)
			if ip == nil {
				break
			}
			normalized := ip.String()
			if trusted.contains(ip) {
				fallback = normalized
				continue
			}
			return normalized
		}
		if fallback != "" {
			return fallback
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		if ip := net.ParseIP(real); ip != nil {
			return ip.String()
		}
	}
	return remote
}

func remoteIP(remoteAddr string) string {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	remoteAddr = strings.Trim(remoteAddr, "[]")
	if ip := net.ParseIP(remoteAddr); ip != nil {
		return ip.String()
	}
	return remoteAddr
}

// RequestContext 初始化请求级可变上下文容器，使响应编码器能在 handler
// 返回后读取中间件写入的 request_id、trace_id 等值。
func RequestContext() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(consts.WithContext(r.Context())))
		})
	}
}

// RequestID 返回 HTTP Request-ID 过滤器。传入值必须为 1-64 位
// [A-Za-z0-9_-]，否则重新生成 UUID。
func RequestID(header string) func(http.Handler) http.Handler {
	if header == "" {
		header = "X-Request-ID"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := r.Header.Get(header)
			id := sanitizeRequestID(raw)
			if id != raw {
				r.Header.Set(header, id)
			}
			w.Header().Set(header, id)
			ctx := consts.WithRequestID(r.Context(), id)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func sanitizeRequestID(id string) string {
	if validRequestID(id) {
		return id
	}
	return idgen.NewUUIDString()
}

func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// RequestIDFromContext 读取 HTTP/通用中间件写入的 Request-ID。
func RequestIDFromContext(ctx context.Context) string {
	return consts.RequestIDFromContext(ctx)
}

// RequestIDMiddleware 返回 gRPC 等 Kratos 中间件使用的 Request-ID 中间件。
func RequestIDMiddleware(header string) middleware.Middleware {
	if header == "" {
		header = "X-Request-ID"
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return handler(ctx, req)
			}
			raw := headerValue(tr.RequestHeader(), header)
			id := sanitizeRequestID(raw)
			if id != raw {
				tr.RequestHeader().Set(header, id)
			}
			tr.ReplyHeader().Set(header, id)
			return handler(consts.WithRequestID(ctx, id), req)
		}
	}
}

// MetadataOptions 配置 metadata 透传与清理策略。
type MetadataOptions struct {
	PropagatedPrefixes []string
	StripHeaders       []string
}

// StripHTTPHeaders 从 HTTP 请求头中真正删除指定名称的头（大小写不敏感）。
// 可供 internal/server 的 HTTP filter 在 Kratos 路由前调用。
func StripHTTPHeaders(req *http.Request, names ...string) {
	if req == nil || req.Header == nil {
		return
	}
	for _, name := range names {
		deleteHTTPHeaderKey(req.Header, name)
	}
}

func deleteHTTPHeaderKey(header http.Header, key string) {
	key = strings.TrimSpace(key)
	if header == nil || key == "" {
		return
	}
	for existing := range header {
		if strings.EqualFold(existing, key) {
			delete(header, existing)
		}
	}
}

// StripGRPCMetadata 返回一个入站 gRPC metadata 已删除指定键（大小写不敏感）
// 的 context 副本。可供 internal/server 在 gRPC 拦截器/入口处提前清理；
// MetadataServer 也会自动调用它，避免下游通过 grpc metadata 读取敏感头。
func StripGRPCMetadata(ctx context.Context, names ...string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	md, ok := grpcmetadata.FromIncomingContext(ctx)
	if !ok || md == nil {
		return ctx
	}
	for _, name := range names {
		deleteMetadataKey(md, name)
	}
	return grpcmetadata.NewIncomingContext(ctx, md)
}

func deleteMetadataKey(md grpcmetadata.MD, key string) {
	key = strings.TrimSpace(key)
	if md == nil || key == "" {
		return
	}
	for existing := range md {
		if strings.EqualFold(existing, key) {
			delete(md, existing)
		}
	}
}

// MetadataServer 返回入站 metadata 清理与透传中间件。配置在构造时预计算。
func MetadataServer(opts MetadataOptions) middleware.Middleware {
	prefixes := make([]string, 0, len(opts.PropagatedPrefixes))
	for _, prefix := range opts.PropagatedPrefixes {
		normalized := strings.ToLower(strings.TrimSpace(prefix))
		if normalized != "" {
			prefixes = append(prefixes, normalized)
		}
	}
	if len(opts.PropagatedPrefixes) == 0 {
		prefixes = []string{"x-md-"}
	}
	stripped := make(map[string]struct{}, len(opts.StripHeaders))
	strippedNames := make([]string, 0, len(opts.StripHeaders))
	for _, sensitive := range opts.StripHeaders {
		key := strings.ToLower(strings.TrimSpace(sensitive))
		if key != "" {
			if _, exists := stripped[key]; !exists {
				stripped[key] = struct{}{}
				strippedNames = append(strippedNames, key)
			}
		}
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return handler(ctx, req)
			}
			header := tr.RequestHeader()
			md := metadata.Metadata{}
			if !isNilHeader(header) {
				for _, key := range header.Keys() {
					lower := strings.ToLower(key)
					if _, ok := stripped[lower]; ok {
						deleteHeaderKey(tr, header, key)
						continue
					}
					if matchesPrefix(lower, prefixes) {
						for _, v := range header.Values(key) {
							if v != "" {
								md.Add(key, v)
							}
						}
					}
				}
			}
			if tr.Kind() == transport.KindGRPC && len(strippedNames) > 0 {
				ctx = StripGRPCMetadata(ctx, strippedNames...)
			}
			ctx = metadata.NewServerContext(ctx, md)
			return handler(ctx, req)
		}
	}
}

func deleteHeaderKey(tr transport.Transporter, header transport.Header, key string) {
	if isNilHeader(header) {
		return
	}
	if deleter, ok := header.(interface{ Delete(string) }); ok {
		deleter.Delete(key)
		return
	}
	if deleter, ok := header.(interface{ Del(string) }); ok {
		deleter.Del(key)
		return
	}
	if tr.Kind() == transport.KindHTTP {
		if reqTr, ok := tr.(interface{ Request() *http.Request }); ok {
			if req := reqTr.Request(); req != nil {
				StripHTTPHeaders(req, key)
				if !headerContainsKey(header, key) {
					return
				}
			}
		}
	}
	// Kratos 真实 HTTP/gRPC headerCarrier 都是命名 map 类型，没有删除方法；
	// 通过反射删除底层 map 键，避免退化为 Set(key,"") 留下空值键。
	if deleteMapHeaderKey(header, key) {
		return
	}
	// 未知自定义 carrier 无法真正删除键时尽力清空值，避免敏感值残留。
	header.Set(key, "")
}

func isNilHeader(header transport.Header) bool {
	if header == nil {
		return true
	}
	value := reflect.ValueOf(header)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func deleteMapHeaderKey(header transport.Header, key string) bool {
	value := reflect.ValueOf(header)
	if !value.IsValid() || value.Kind() != reflect.Map || value.Type().Key().Kind() != reflect.String {
		return false
	}
	for _, existing := range value.MapKeys() {
		if strings.EqualFold(existing.String(), strings.TrimSpace(key)) {
			value.SetMapIndex(existing, reflect.Value{})
		}
	}
	return true
}

func headerContainsKey(header transport.Header, key string) bool {
	if header == nil {
		return false
	}
	for _, existing := range header.Keys() {
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}

func matchesPrefix(key string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func headerValue(header transport.Header, key string) string {
	if header == nil {
		return ""
	}
	for _, k := range header.Keys() {
		if strings.EqualFold(k, key) {
			if values := header.Values(k); len(values) > 0 {
				return values[0]
			}
		}
	}
	return ""
}
