// Package auth 提供 JWT、Session Token、密码哈希以及服务端认证中间件。
package auth

import (
	"context"
	"errors"
	nethttp "net/http"
	"path"
	"reflect"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"google.golang.org/grpc"
)

// ErrUnavailable 标识校验依赖（例如 OAuth2 Introspection 端点）故障，
// 调用方可通过 errors.Is 或 IsUnavailable 将其与非法 Token 区分。
var ErrUnavailable = errors.New("auth: verifier unavailable")

// IsUnavailable 报告错误是否由校验依赖故障导致。
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrUnavailable)
}

// Principal 是认证成功后的调用方身份。
// 写入与读取 context 时都会进行防御性拷贝，调用方可按不可变约定使用。
type Principal struct {
	Subject   string
	Roles     []string
	Scopes    []string
	Extra     map[string]any
	ExpiresAt time.Time
	Provider  string
}

// Clone 返回 Principal 的深拷贝（Roles、Scopes 与 Extra 中的嵌套 map/slice 均复制）。
func (p *Principal) Clone() *Principal {
	if p == nil {
		return nil
	}
	cloned := *p
	cloned.Roles = append([]string(nil), p.Roles...)
	cloned.Scopes = append([]string(nil), p.Scopes...)
	if p.Extra != nil {
		cloned.Extra = make(map[string]any, len(p.Extra))
		for key, value := range p.Extra {
			cloned.Extra[key] = cloneExtraValue(value)
		}
	}
	return &cloned
}

// cloneExtraValue 递归复制 Extra 中的 map、slice 与 array，避免嵌套可变值共享。
func cloneExtraValue(value any) any {
	if value == nil {
		return nil
	}
	return cloneReflectValue(reflect.ValueOf(value)).Interface()
}

func cloneReflectValue(value reflect.Value) reflect.Value {
	if !value.IsValid() {
		return value
	}
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return value
		}
		out := reflect.New(value.Type()).Elem()
		out.Set(cloneReflectValue(value.Elem()))
		return out
	case reflect.Map:
		if value.IsNil() {
			return value
		}
		out := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), cloneReflectValue(iter.Value()))
		}
		return out
	case reflect.Slice:
		if value.IsNil() {
			return value
		}
		out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := 0; i < value.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(value.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(value.Type()).Elem()
		for i := 0; i < value.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(value.Index(i)))
		}
		return out
	default:
		return value
	}
}

// HasRole 判断调用方是否拥有指定角色。
func (p *Principal) HasRole(role string) bool {
	if p == nil {
		return false
	}
	for _, r := range p.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// HasScope 判断调用方是否拥有指定 OAuth2 scope。
func (p *Principal) HasScope(scope string) bool {
	if p == nil {
		return false
	}
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

type principalKey struct{}

// WithPrincipal 将认证身份写入 context，并同步写入 user_id/user_roles/tenant_id
// 常量键。写入前会深拷贝 Principal；nil principal 或身份字段缺失时会清空父
// context 中遗留的身份键，同时保留 request_id 等其他请求上下文。
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cloned := p.Clone()
	ctx = context.WithValue(ctx, principalKey{}, cloned)
	subject := ""
	tenant := ""
	var roles []string
	if cloned != nil {
		subject = cloned.Subject
		roles = cloned.Roles
		if value, ok := cloned.Extra["tenant"].(string); ok {
			tenant = value
		}
	}
	ctx = consts.WithUserID(ctx, subject)
	ctx = consts.WithTenantID(ctx, tenant)
	return consts.WithUserRoles(ctx, roles)
}

// PrincipalFromContext 从 context 读取认证身份，返回防御性拷贝。
func PrincipalFromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(*Principal)
	if !ok {
		return nil, false
	}
	return p.Clone(), true
}

// Verifier 校验不透明或结构化 Token。
type Verifier interface {
	Verify(ctx context.Context, token string) (*Principal, error)
}

// TokenShape 描述令牌的外部形态分类。
type TokenShape int

const (
	// TokenShapeOpaque 表示非 JWT 形态的令牌（可交给 OAuth2 Introspection）。
	TokenShapeOpaque TokenShape = iota
	// TokenShapeJWT 表示 JWT 紧凑序列化形态的令牌。
	TokenShapeJWT
)

// DefaultTokenShape 判定令牌是否为 JWT 形状：恰好由两个 '.' 分隔为三个非空
// base64url（无 padding）段。形如 a.b.c 的 opaque token 会被判为 JWT，可通过
// Chain.TokenShape 覆盖判定规则。
func DefaultTokenShape(token string) TokenShape {
	first := strings.IndexByte(token, '.')
	if first <= 0 {
		return TokenShapeOpaque
	}
	rest := token[first+1:]
	second := strings.IndexByte(rest, '.')
	if second <= 0 {
		return TokenShapeOpaque
	}
	header := token[:first]
	payload := rest[:second]
	signature := rest[second+1:]
	if signature == "" || strings.IndexByte(signature, '.') >= 0 {
		return TokenShapeOpaque
	}
	if !isBase64URL(header) || !isBase64URL(payload) || !isBase64URL(signature) {
		return TokenShapeOpaque
	}
	return TokenShapeJWT
}

func isBase64URL(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return value != ""
}

// ShapeAwareVerifier 可选接口，Verifier 可声明其接受的令牌形态。
// Chain 在调用前按形态路由，避免把 JWT 形状的令牌发给外部校验器。
type ShapeAwareVerifier interface {
	Verifier
	SupportsTokenShape(shape TokenShape) bool
}

// Chain 依次尝试多个 Verifier，直到有一个校验成功。
type Chain struct {
	Verifiers []Verifier
	// TokenShape 可选，覆盖默认 JWT 形态判定；nil 时使用 DefaultTokenShape。
	// 被判定为 TokenShapeJWT 的令牌只会交给支持该形态的 Verifier（默认跳过
	// OAuth2Verifier），避免无效 JWT 外发到 Introspection 端点。
	TokenShape func(token string) TokenShape
}

// Verify 实现 Verifier。所有适用的 Verifier 都失败时返回聚合错误，
// 保留每个校验器的错误（包括 ErrUnavailable 基础设施故障）以便调用方识别。
// 不适用的 Verifier 不会被调用，也不计入 failures。
func (c Chain) Verify(ctx context.Context, token string) (*Principal, error) {
	shapeOf := c.TokenShape
	if shapeOf == nil {
		shapeOf = DefaultTokenShape
	}
	shape := shapeOf(token)
	var failures []error
	for _, v := range c.Verifiers {
		if v == nil {
			continue
		}
		if aware, ok := v.(ShapeAwareVerifier); ok && !aware.SupportsTokenShape(shape) {
			continue
		}
		p, err := v.Verify(ctx, token)
		if err == nil {
			return p, nil
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return nil, errors.New("auth: no verifier configured")
	}
	return nil, errors.Join(failures...)
}

// MiddlewareOptions 配置认证中间件。
type MiddlewareOptions struct {
	Enabled   bool
	Whitelist []string
	Verifier  Verifier
}

// Server 返回服务端认证中间件，校验 Authorization: Bearer <token>。
// 启用认证但缺少 transport 上下文时按失败关闭处理。
func Server(opts MiddlewareOptions) middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if !opts.Enabled {
				return handler(ctx, req)
			}
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return nil, errs.Unauthorized("UNAUTHORIZED", "missing transport context")
			}
			if isWhitelisted(tr, opts.Whitelist) {
				return handler(ctx, req)
			}
			token := bearerToken(tr.RequestHeader())
			if token == "" {
				return nil, errs.Unauthorized("UNAUTHORIZED", "missing bearer token")
			}
			if opts.Verifier == nil {
				return nil, errs.Unauthorized("UNAUTHORIZED", "auth verifier is not configured")
			}
			principal, err := opts.Verifier.Verify(ctx, token)
			if err != nil {
				if IsUnavailable(err) {
					return nil, errs.ServiceUnavailable(
						"AUTH_VERIFIER_UNAVAILABLE",
						"authentication service temporarily unavailable",
					).WithCause(err)
				}
				// 普通非法 Token 不附加 cause，避免向未认证客户端泄露验签/IdP 细节。
				return nil, errs.Unauthorized("UNAUTHORIZED", "invalid or expired token")
			}
			if principal == nil {
				return nil, errs.Unauthorized("UNAUTHORIZED", "invalid authentication principal")
			}
			return handler(WithPrincipal(ctx, principal), req)
		}
	}
}

type contextServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *contextServerStream) Context() context.Context { return s.ctx }

// StreamServer 在 gRPC 流握手阶段执行认证，并把认证身份写入流上下文。
// Kratos 的 grpc.Middleware 只作用于一元 RPC，流式 RPC 必须显式装配本拦截器。
func StreamServer(opts MiddlewareOptions) grpc.StreamServerInterceptor {
	mw := Server(opts)
	return func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		h := func(ctx context.Context, _ any) (any, error) {
			return nil, handler(srv, &contextServerStream{ServerStream: stream, ctx: ctx})
		}
		_, err := mw(h)(stream.Context(), nil)
		return err
	}
}

func bearerToken(header transport.Header) string {
	if header == nil {
		return ""
	}
	value := ""
	for _, key := range header.Keys() {
		if equalFold(key, "Authorization") {
			values := header.Values(key)
			if len(values) > 0 {
				value = values[0]
				break
			}
		}
	}
	const prefix = "Bearer "
	if len(value) > len(prefix) && equalFold(value[:len(prefix)], prefix) {
		return value[len(prefix):]
	}
	return ""
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// isWhitelisted 优先使用规范的 Operation 与 PathTemplate 匹配白名单。
// 仅当二者均不可用时才回退到已规范化的请求 URL.Path。
func isWhitelisted(tr transport.Transporter, whitelist []string) bool {
	operation := tr.Operation()
	if matchWhitelist(operation, whitelist) {
		return true
	}
	pathTemplate := ""
	if ht, ok := tr.(interface{ PathTemplate() string }); ok {
		pathTemplate = ht.PathTemplate()
		if matchWhitelist(pathTemplate, whitelist) {
			return true
		}
	}
	if operation != "" || pathTemplate != "" {
		return false
	}
	if ht, ok := tr.(interface{ Request() *nethttp.Request }); ok {
		if req := ht.Request(); isCanonicalPath(req) {
			return matchWhitelist(req.URL.Path, whitelist)
		}
	}
	return false
}

func isCanonicalPath(req *nethttp.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	p := req.URL.Path
	return req.URL.RawPath == "" &&
		strings.HasPrefix(p, "/") &&
		!strings.Contains(p, "\\") &&
		path.Clean(p) == p
}

func matchWhitelist(path string, whitelist []string) bool {
	if path == "" {
		return false
	}
	for _, pattern := range whitelist {
		if pattern == "*" || pattern == path {
			return true
		}
		if pattern == "" {
			continue
		}
		if pattern[len(pattern)-1] == '*' {
			prefix := pattern[:len(pattern)-1]
			if strings.HasSuffix(prefix, "/") {
				if strings.HasPrefix(path, prefix) {
					return true
				}
			} else if path == prefix || strings.HasPrefix(path, prefix+"/") {
				return true
			}
		}
	}
	return false
}
