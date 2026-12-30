# `internal/pkg/auth` 认证包

## 概述

`internal/pkg/auth` 提供一套与传输层解耦的认证基础设施，覆盖：

- **Principal**：认证成功后的调用方身份模型，支持 Roles、Scopes、Extra 与深拷贝。
- **Verifier / Chain**：统一 Token 校验接口，以及按顺序尝试 JWT、Session、OAuth2 的组合校验器。
- **JWTManager**：基于 HMAC 的 JWT 签发与校验。
- **SessionManager**：进程内不透明 Session Token 管理。
- **OAuth2Verifier**：基于 RFC 7662 Token Introspection 的访问令牌校验与短期缓存。
- **Password**：基于 bcrypt 的密码哈希与校验。
- **Server / StreamServer**：HTTP/gRPC 一元与流式 RPC 的服务端认证中间件。

包内不直接读取配置，也不持有全局状态；除 `SessionManager` 与 `OAuth2Verifier` 的进程内缓存外均为无状态组件，便于测试与替换。

## 配置

本包本身不定义配置文件，所有参数通过构造函数或选项结构传入。项目在 `internal/conf/conf.proto` 的 `Auth` 消息中定义配置，并映射到本包：

| 配置键 | 字段 | 默认/约束 | 对应代码 |
|--------|------|-----------|----------|
| `auth.enabled` | `bool` | 默认 `false` | 是否装配认证中间件 |
| `auth.issuer` | `string` | 启用时必填 | `JWTOptions.Issuer` |
| `auth.secret` | `string` | 启用时必填，通过 `JWT_SECRET` 注入 | `JWTOptions.Secret` |
| `auth.ttl` | `Duration` | 启用时须为正；Go 侧 `<=0` 回退 1h | `JWTOptions.TTL` |
| `auth.whitelist` | `[]string` | 精确匹配或 `*` 前缀通配 | `MiddlewareOptions.Whitelist` |
| `auth.session_enabled` | `bool` | 默认 `false` | 是否追加 Session 校验器 |
| `auth.session_ttl` | `Duration` | 启用时须为正；Go 侧 `<=0` 回退 24h | `NewSessionManager` |
| `auth.oauth2.enabled` | `bool` | 默认 `false` | 是否追加 OAuth2 校验器 |
| `auth.oauth2.introspection_endpoint` | `string` | 启用时必填 | `OAuth2Options.Endpoint` |
| `auth.oauth2.client_id` | `string` | 可选 | `OAuth2Options.ClientID` |
| `auth.oauth2.client_secret` | `string` | 可选，占位符注入 | `OAuth2Options.ClientSecret` |
| `auth.oauth2.timeout` | `Duration` | Go 侧 `<=0` 回退 2s | `OAuth2Options.Timeout` |

`configs/config.yaml` 中的 `whitelist` 预置了健康检查、指标、文档、pprof 以及 gRPC health/reflection 路径。启动校验在 `internal/conf/validate.go` 的 `validateAuth` 中执行：开启认证时强制检查 issuer/secret 非空、ttl 为正；启用 Session 时检查 `session_ttl`；启用 OAuth2 时检查 introspection endpoint。

`JWTOptions.SigningMethod`、`OAuth2Options.CacheTTL`、`OAuth2Options.Now`、`OAuth2Options.Client` 未暴露到项目配置，仅供调用方或测试直接构造时使用。

## API

### 错误与可用性

```go
var ErrUnavailable = errors.New("auth: verifier unavailable")
func IsUnavailable(err error) bool
```

`ErrUnavailable` 标识校验依赖故障（例如 OAuth2 Introspection 端点超时、返回非 200、响应超限或无法解析）。`IsUnavailable` 内部使用 `errors.Is`，可识别被 `fmt.Errorf("%w")` 或 `errors.Join` 包装的错误。

### Principal

```go
type Principal struct {
    Subject   string
    Roles     []string
    Scopes    []string
    Extra     map[string]any
    ExpiresAt time.Time
    Provider  string
}

func (p *Principal) Clone() *Principal
func (p *Principal) HasRole(role string) bool
func (p *Principal) HasScope(scope string) bool
```

- `Clone`：接收者为 nil 时返回 nil；否则复制结构体，并深拷贝 `Roles`、`Scopes`，以及 `Extra` 中的嵌套 map、slice、array 与 interface。嵌套的具名 map/slice/array 类型保持不变，nil map/slice 保持为 nil，标量值原样复制。
- `HasRole` / `HasScope`：nil 接收者返回 `false`；按字符串完全相等（区分大小写、不做空白裁剪）线性匹配。
- `Extra` 中约定用 `tenant` 字符串键同步到 `tenant_id` 上下文键；其他键由业务自行解释。

### Context 身份 API

```go
func WithPrincipal(ctx context.Context, p *Principal) context.Context
func PrincipalFromContext(ctx context.Context) (*Principal, bool)
```

`WithPrincipal`：

1. `ctx == nil` 时改用 `context.Background()`，避免 panic。
2. 始终写入私有 `principalKey{}`：即使 `p == nil` 也写入 `nil`，因此 `PrincipalFromContext` 会返回 `(nil, true)`。
3. 写入前对 `p` 做 `Clone()`，并同步写入 `consts` 常量键：
   - `user_id` ← `Subject`（缺失时写空串）
   - `tenant_id` ← `Extra["tenant"]` 的字符串值（缺失或类型不符时写空串）
   - `user_roles` ← `Roles`（缺失时写空切片）
4. 这些写入会遮蔽父 context 中已有的同名身份键，实现**残留清理**：在为 nil 主体或切换主体时不会遗留旧用户、旧租户或旧角色；`request_id`、`trace_id` 等其他请求上下文键保持不变。

`PrincipalFromContext` 读取私有键并返回 `Clone()` 的防御性拷贝；不存在键时返回 `(nil, false)`。注意它直接调用 `ctx.Value`，传入 nil `context.Context` 会 panic，调用方应保证 ctx 非 nil。

`consts.WithContext` 初始化的可变请求容器可保证外层日志/响应编码器看到内层写入的身份键；`WithPrincipal` 与普通 context 链均可工作。

### Verifier 与 Chain

```go
type Verifier interface {
    Verify(ctx context.Context, token string) (*Principal, error)
}

type Chain struct {
    Verifiers []Verifier
}

func (c Chain) Verify(ctx context.Context, token string) (*Principal, error)
```

`Chain.Verify` 按顺序调用非 nil 校验器：任一成功立即返回其 Principal；全部失败时使用 `errors.Join` 聚合全部错误，保留每个校验器错误（包括 `ErrUnavailable`），因此 `IsUnavailable` 和 `errors.Is` 仍可命中具体原因。若没有任何校验器，返回 `"auth: no verifier configured"`。context 取消会原样传给各校验器，由校验器决定是否提前返回。

### JWTManager

```go
type JWTOptions struct {
    Secret        []byte
    Issuer        string
    TTL           time.Duration
    Now           func() time.Time
    SigningMethod string // 可选：""/"HS256"（默认）、"HS384"、"HS512"
}

func NewJWTManager(opts JWTOptions) (*JWTManager, error)
func (m *JWTManager) Generate(subject string, roles []string, extra map[string]any) (string, error)
func (m *JWTManager) Verify(_ context.Context, token string) (*Principal, error)
```

- `NewJWTManager`：要求 `Secret` 非空、`Issuer` 非空；`TTL <= 0` 时默认 1 小时；`Now` 为 nil 时用 `time.Now`；`SigningMethod` 仅接受 HS256/HS384/HS512，其他（如 RS256）报错。密钥会复制保存。
- `Generate`：主体为空返回错误；签发自定义 claims `roles`、`extra` 与标准 claims `iss`、`sub`、`iat`、`exp`（`exp = now + TTL`），没有 `jti`/`nbf`。
- `Verify`：空 Token 报错；使用 `jwt.ParseWithClaims`，并强制 `WithValidMethods`（只接受本管理器配置的单一算法，防止算法混淆）、`WithIssuer`、`WithExpirationRequired`、`WithTimeFunc(m.now)`；主体为空（`sub` 缺失或空串）返回错误。成功返回 `Provider: "jwt"`，`Roles` 被复制，`Extra` 来自 claims，`ExpiresAt` 来自 `exp`。JWT 自身不携带 Scopes。

### SessionManager

```go
func NewSessionManager(ttl time.Duration) *SessionManager
func (m *SessionManager) Create(subject string, roles []string) (string, error)
func (m *SessionManager) Verify(_ context.Context, token string) (*Principal, error)
func (m *SessionManager) Revoke(token string)
func (m *SessionManager) Len() int
```

- 构造：`ttl <= 0` 默认 24 小时；清理周期取 `min(ttl, 1 分钟)`。
- Token：32 字节密码学随机数（`crypto/rand`），使用 `base64.RawURLEncoding` 编码（43 个字符）；随机源失败时 `Create` 返回错误。主体为空返回错误。
- 存储：`map[token]sessionEntry`，保存 `Principal{Subject, Roles, ExpiresAt, Provider: "session"}`。`Create` 与 `Len` 在到达 `nextCleanup` 时惰性扫描并删除过期条目，避免每次创建都全表扫描；`Create` 不重置已有 Token 的过期时间。
- `Verify`：空 Token、未找到、已过期分别返回错误；已过期条目在校验时立即删除。成功后返回 `Principal.Clone()`，调用方修改不影响存储。
- `Revoke`：删除指定 Token，幂等且无返回值。
- `Len`：先清理过期条目，再返回当前未过期 Session 数量。
- 并发：所有读写由内部互斥锁保护，可并发调用。

### OAuth2Verifier

```go
type OAuth2Options struct {
    Endpoint     string
    ClientID     string
    ClientSecret string
    Timeout      time.Duration
    Client       *http.Client
    CacheTTL     time.Duration
    Now          func() time.Time
}

func NewOAuth2Verifier(opts OAuth2Options) (*OAuth2Verifier, error)
func (v *OAuth2Verifier) Verify(ctx context.Context, token string) (*Principal, error)
```

- 构造：`Endpoint` 去除空白后不能为空；`Timeout <= 0` 默认 2 秒；`CacheTTL <= 0` 默认 30 秒；`Now` 为 nil 使用 `time.Now`。
- HTTP 客户端：未注入时创建带超时的客户端；注入时先浅拷贝（不修改调用方客户端），仅当注入客户端自身的 `client.Timeout <= 0` 时填充配置超时；无论是否注入，均覆盖 `CheckRedirect` 返回 `http.ErrUseLastResponse`，**禁止跟随重定向**，防止 BasicAuth 凭据与 Token 被重放到其他主机。
- 请求：`POST` 表单 `token=<token>&token_type_hint=access_token`，`Content-Type: application/x-www-form-urlencoded`；`ClientID` 或 `ClientSecret` 任一非空时设置 BasicAuth；遵循传入 ctx 的取消与超时。
- 响应处理：状态码非 200 视为不可用；响应体最多读取 `1 MiB + 1` 字节，超过 `1 MiB` 视为不可用；读取失败、JSON 解析失败、创建请求或发送请求失败均包装 `ErrUnavailable`。
- 语义判定：
  - `active == false` → 普通错误（非法 Token）。
  - `exp > 0` 且不晚于当前时间 → 普通错误（已过期）。
  - 主体按 `sub` → `username` → `client_id` 依次回退，全部为空 → 普通错误。
  - `scope` 通过 `strings.Fields` 拆分到 `Scopes`；`roles` 复制到 `Roles`；`client_id` 写入 `Extra["client_id"]`；`Provider` 为 `"oauth2"`；`ExpiresAt` 在 `exp` 存在时设置。
- 缓存：仅缓存成功结果。缓存有效期取 `min(now + CacheTTL, token exp)`（Token 无 exp 时取 CacheTTL）。读取时过期条目立即删除；写入时若到达 `nextCleanup`，顺带清理过期条目并把 `nextCleanup` 设为 `now + CacheTTL`。缓存存的是 Principal 深拷贝，返回时再次 `Clone`，隔离调用方修改。缓存访问由互斥锁保护；没有 singleflight，同一 Token 的并发冷启动可能多次访问 IdP。

### Password

```go
func HashPassword(password string) (string, error)
func HashPasswordWithCost(password string, cost int) (string, error)
func VerifyPassword(hash, password string) bool
```

`HashPassword` 使用 `bcrypt.DefaultCost`；`HashPasswordWithCost` 透传 cost 给 `bcrypt.GenerateFromPassword`，空密码返回错误，cost 越界或密码超过 bcrypt 72 字节限制时返回 bcrypt 错误。`VerifyPassword` 对空 hash 或空密码直接返回 `false`，其余使用 `bcrypt.CompareHashAndPassword` 常数时间比较。

### 中间件

```go
type MiddlewareOptions struct {
    Enabled   bool
    Whitelist []string
    Verifier  Verifier
}

func Server(opts MiddlewareOptions) middleware.Middleware
func StreamServer(opts MiddlewareOptions) grpc.StreamServerInterceptor
```

`Server` 执行流程：

1. `Enabled == false`：直接放行。
2. 从 `transport.FromServerContext(ctx)` 获取传输信息；缺失时返回 `errs.Unauthorized("UNAUTHORIZED", "missing transport context")`，以失败关闭处理。
3. 白名单匹配通过则直接放行（不要求 Token、不写 Principal）。
4. 从请求头读取 `Authorization`，名称大小写不敏感，取该键的第一个值；必须是以 `Bearer `（大小写不敏感）开头且后面至少有一个字符，否则返回 401 `"missing bearer token"`。
5. `Verifier == nil`：返回 401 `"auth verifier is not configured"`。
6. 调用 `Verifier.Verify`：
   - 错误满足 `IsUnavailable`：返回 `errs.ServiceUnavailable("AUTH_VERIFIER_UNAVAILABLE", "authentication service temporarily unavailable").WithCause(err)`，即 HTTP 503，保留 cause 供内部日志/错误链识别，但对外 message 不包含底层细节。
   - 其他错误：返回 `errs.Unauthorized("UNAUTHORIZED", "invalid or expired token")`，**不附加 cause**，避免向未认证客户端泄露验签细节或 IdP 信息。
7. 校验器返回 `(nil, nil)`：返回 401 `"invalid authentication principal"`。
8. 成功：执行 `handler(WithPrincipal(ctx, principal), req)`。

白名单匹配规则：

- 优先匹配传输层的 `Operation()`（如 gRPC 方法名或 HTTP operation）。
- 其次匹配可选的 `PathTemplate()`（如 `/v1/todos/{id}`）。
- 只要 `Operation` 或 `PathTemplate` 任一非空，即使都未命中也不回退到原始 URL，防止用原始路径绕过路由模板。
- 仅当两者均为空时，才回退到 `Request().URL.Path`，并要求路径是规范形式：非空、`RawPath` 为空、以 `/` 开头、不含反斜杠、`path.Clean(p) == p`（拒绝 `../`、编码路径等）。
- 模式语义：`"*"` 匹配任意非空路径；精确字符串相等；以 `*` 结尾的前缀模式中，若前缀以 `/` 结尾（如 `/public/*`）则按 `strings.HasPrefix` 匹配（匹配 `/public/` 及其子路径，不匹配 `/public`）；否则（如 `/public*`）匹配等于前缀或其子路径（`/public`、`/public/x`），但不匹配 `/publicx`。

`StreamServer` 将同一个 `Server` 包装为 `grpc.StreamServerInterceptor`：在流握手阶段、调用最终流处理器之前执行认证，并通过包装 `grpc.ServerStream` 把携带 Principal 的 context 传给业务流处理器。Kratos 的 `grpc.Middleware` 只覆盖一元 RPC，流式 RPC 必须显式装配 `StreamServer`。拦截器的错误语义与一元 `Server` 完全一致。

## 示例

### 签发与校验 JWT

```go
manager, err := auth.NewJWTManager(auth.JWTOptions{
    Secret: []byte("replace-with-secret"),
    Issuer: "kratos-layout",
    TTL:    time.Hour,
})
if err != nil {
    return err
}
token, err := manager.Generate("user-1", []string{"admin"}, map[string]any{"tenant": "t1"})
if err != nil {
    return err
}
principal, err := manager.Verify(ctx, token)
```

### 组合校验器并挂载中间件

```go
chain := auth.Chain{Verifiers: []auth.Verifier{
    jwtManager,
    auth.NewSessionManager(24 * time.Hour),
    oauth2Verifier,
}}

mw := auth.Server(auth.MiddlewareOptions{
    Enabled:   true,
    Whitelist: []string{"/healthz", "/public/*"},
    Verifier:  chain,
})

interceptor := auth.StreamServer(auth.MiddlewareOptions{
    Enabled:   true,
    Whitelist: []string{"/grpc.health.v1.Health/*"},
    Verifier:  chain,
})
```

### 读取身份与使用密码哈希

```go
p, ok := auth.PrincipalFromContext(ctx)
if ok && p != nil && p.HasRole("admin") {
    // 授权通过
}
hash, err := auth.HashPassword("s3cret")
if err != nil {
    return err
}
ok = auth.VerifyPassword(hash, "s3cret")
```

## 行为、错误、并发与安全

- **错误分层**：`Chain` 只在全部失败时聚合错误。中间件将不可用错误映射为 503，并通过 `WithCause` 保留内部原因；将普通校验失败统一映射为 401 且不保留 cause。调用方可用 `auth.IsUnavailable(err)` 区分基础设施故障与非法 Token，但不应把内部 cause 直接返回给客户端。
- **防御性拷贝**：`WithPrincipal`、`PrincipalFromContext`、`SessionManager.Verify`、`OAuth2Verifier` 缓存读写均进行深拷贝，防止调用方通过共享切片或嵌套 map 污染后续请求。JWT `Verify` 返回的新 Principal 中的 `Extra`/`Roles` 来自本次解析的新对象，不会跨请求共享。
- **Context 残留清理**：再次调用 `WithPrincipal` 时总是写入全部身份键，nil 主体会清空父 context 中遗留的 `user_id`/`tenant_id`/`user_roles`；不会清除 `request_id`、`trace_id` 等键。`PrincipalFromContext` 返回 `(nil, true)` 表示“已显式写入 nil 主体”，与“从未写入”的 `(nil, false)` 可区分。
- **并发**：`SessionManager` 所有操作受同一互斥锁保护；`OAuth2Verifier` 缓存受独立互斥锁保护，网络请求在锁外执行。`JWTManager` 与 `Chain` 无可变共享状态，可并发使用。
- **安全设计**：
  - JWT 严格限定算法集合与 Issuer，并要求必须存在 `exp`，阻止 `alg=none`、算法混淆和无过期 Token。
  - OAuth2 禁止重定向、限制响应体为 1 MiB、设置默认 2 秒超时、克隆注入的客户端而不修改调用方对象。
  - Session Token 使用 32 字节随机数、`RawURLEncoding`，不携带可推导信息。
  - 认证中间件在缺少 transport context 时失败关闭；白名单只使用规范化 Operation/PathTemplate 或规范化的 URL 路径，避免编码/穿越绕过。
  - 401 响应不泄露校验器错误；503 的响应消息也不包含 cause。
  - 密码哈希使用 bcrypt 自带盐与自适应成本；生产应按硬件能力选择 cost（默认 `bcrypt.DefaultCost`）。
- **缓存边界**：OAuth2 缓存只缓存活跃且成功的 Token，缓存时长不超过 Token 自身 `exp`；被撤销的 Token 在缓存过期前（最多 `CacheTTL`，默认 30 秒）仍可能被接受，这是短期缓存的固有取舍。

## 集成

- `cmd/kratos-wsx-layout/providers.go` 的 `newAuthVerifier` 根据 `conf.Auth` 构建校验器：认证关闭时返回空 `auth.Chain{}`；开启时按 **JWT → Session（可选）→ OAuth2（可选）** 的顺序追加到 `auth.Chain`。因此同一 Token 会先尝试 JWT，再 Session，最后 OAuth2；若 OAuth2 不可用而 JWT/Session 已匹配成功，不会触发不可用错误。
- `internal/server/middleware.go` 的 `unaryMiddlewares` 在限流之后、幂等之前装配 `auth.Server`，传入配置的 `whitelist` 与 `verifier`；HTTP 一元/流式路由与 gRPC 一元 RPC 共用该中间件链。健康检查、文档、metrics 等端点若需要免鉴权，依赖白名单配置（项目默认白名单已包含）。
- `internal/server/stream.go` 的 `streamServerInterceptor` 在流式 RPC 的最终处理器处显式调用 `auth.StreamServer`，在此之前执行 recovery、tracing、metrics、慢日志、Request-ID、metadata 与限流等流中间件；每条消息的 `protovalidate` 校验在包装后的流上完成。该装配同时覆盖 gRPC 流式 RPC；HTTP 流式接口沿用 HTTP 服务的一元中间件链（超时中间件对已知流式 operation 跳过）。
- `internal/pkg/consts` 提供 `WithUserID`/`WithTenantID`/`WithUserRoles` 等常量键读写函数，供日志、响应与下游中间件读取身份。
- `internal/pkg/errs` 的 `Unauthorized`、`ServiceUnavailable` 与 `WithCause` 是中间件错误映射的载体，统一由服务端 `errs.Server()` 归一化并编码响应。

## 限制

- **JWT**：仅支持 HMAC（HS256/HS384/HS512），不支持 RS/ES、JWKS、密钥轮换、`aud` 校验、撤销列表或刷新 Token；`Generate` 不设置 `jti`；`Verify` 不检查 `nbf`（除库默认语义外无额外配置）。
- **Session**：仅进程内存存储，多实例部署不共享，重启即丢失；没有后台定时清理 goroutine，只有 `Create`/`Len`/`Verify` 惰性回收；没有滑动续期、会话固定防护或最大会话数限制。
- **OAuth2**：缓存无容量上限，Token 数量极大且频繁变化时依赖周期性惰性清理淘汰过期条目；缓存命中不实时反映 IdP 撤销；没有并发请求合并（singleflight），缓存未命中时并发请求可能重复访问 Introspection 端点；仅支持表单 POST + BasicAuth，不支持 mTLS 或自定义认证方式。
- **Session Token**：`Create` 返回的 Token 仅以原始字符串作为 map key，内存中不额外哈希；进程内存转储可能暴露 Token。
- **中间件**：只接受 `Authorization: Bearer <token>`，不支持 Cookie 或查询参数传递；空白裁剪不做，`Bearer` 后紧跟的 Token 原样传递；白名单 `*` 前缀匹配是纯字符串前缀/段边界语义，不支持正则或中间通配符；`StreamServer` 只在握手阶段认证一次，不会在长连接中逐消息重新校验 Token 过期或撤销。
- **Context**：`PrincipalFromContext` 对 nil context 不安全；`WithPrincipal` 的 `tenant` 只识别 `Extra["tenant"]` 的字符串类型，其他类型不会写入 `tenant_id`。
- **配置装配**：项目 Provider 未暴露 JWT 签名算法、OAuth2 CacheTTL、自定义 HTTP Client 等高级选项；这些只能在直接调用本包 API 时配置。
