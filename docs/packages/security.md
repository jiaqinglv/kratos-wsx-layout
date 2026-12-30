# `internal/pkg/security` 安全中间件包

## 概述

`internal/pkg/security` 提供与业务无关的 HTTP/gRPC 通用安全组件：

- **CORS**：可配置的跨域资源共享过滤器，含预检处理与安全默认。
- **Request-ID**：HTTP 过滤器与 gRPC/Kratos 中间件，负责生成、校验、透传和回写请求 ID。
- **RequestContext**：初始化请求级可变上下文容器，保证响应编码器等外层组件能读取内层写入的请求值。
- **ClientIP**：客户端 IP 解析过滤器，默认只信任 `RemoteAddr`，可选配置可信代理与 CIDR。
- **Metadata 清理与透传**：`MetadataServer` 按前缀复制允许的 metadata，并从入站 HTTP 头与 gRPC incoming metadata 中真正删除敏感键；同时提供 `StripHTTPHeaders`、`StripGRPCMetadata` 供入口层提前清理。

本包不直接读取配置；项目通过 `security.*` 配置在 HTTP filter 层和 Kratos 中间件链中装配。

## 配置

`internal/conf/conf.proto` 的 `Security` 消息映射到本包：

| 配置键 | 字段 | 默认/约束 | 对应代码 |
|--------|------|-----------|----------|
| `security.cors.enabled` | `bool` | `false` 时过滤器直接放行 | `CORSOptions.Enabled` |
| `security.cors.allowed_origins` | `[]string` | 为空拒绝一切跨域；支持 `"*"` | `CORSOptions.AllowedOrigins` |
| `security.cors.allowed_methods` | `[]string` | 为空默认 `GET, POST, PUT, PATCH, DELETE, OPTIONS` | `CORSOptions.AllowedMethods` |
| `security.cors.allowed_headers` | `[]string` | 为空默认 `Content-Type, Authorization, Idempotency-Key, X-Request-ID` | `CORSOptions.AllowedHeaders` |
| `security.cors.allow_credentials` | `bool` | 与 `"*"` 同时配置在启动校验失败 | `CORSOptions.AllowCredentials` |
| `security.cors.max_age` | `Duration` | 不得为负；正数时按秒输出 | `CORSOptions.MaxAge` |
| `security.request_id.enabled` | `bool` | 控制是否装配 | HTTP filter / middleware |
| `security.request_id.header` | `string` | 为空默认 `X-Request-ID` | `RequestID(header)` |
| `security.metadata.propagated_prefixes` | `[]string` | 配置为空时默认 `x-md-` | `MetadataOptions.PropagatedPrefixes` |
| `security.metadata.strip_headers` | `[]string` | 入站敏感头/ metadata 键 | `MetadataOptions.StripHeaders` |
| `security.trusted_proxies` | `[]string` | 单个 IP 或 CIDR；默认空，仅信任 `RemoteAddr` | `ClientIPOptions.TrustedProxies` |

启动校验位于 `internal/conf/validate.go` 的 `validateSecurity`：

- 调用 `security.ValidateCORSOptions`，启用 CORS 且允许凭据时拒绝 `"*"` 来源。
- 拒绝负的 `cors.max_age`。
- 校验 `trusted_proxies` 每个非空条目必须是合法 IP 或 CIDR；非法条目使启动失败（而包内 `newTrustedProxies` 会静默忽略非法条目，因此启动校验是必要的保护）。

`configs/config.yaml` 默认示例：CORS 启用且 `allowed_origins: ["*"]`、`allow_credentials: false`；Request-ID 启用；metadata 前缀 `x-md-`，剔除 `cookie`、`set-cookie`；可信代理为空。

## API

### CORS

```go
type CORSOptions struct {
    Enabled          bool
    AllowedOrigins   []string
    AllowedMethods   []string
    AllowedHeaders   []string
    AllowCredentials bool
    MaxAge           time.Duration
}

func ValidateCORSOptions(opts CORSOptions) error
func CORS(opts CORSOptions) func(http.Handler) http.Handler
```

`ValidateCORSOptions`：仅当 `Enabled && AllowCredentials` 时检查 `AllowedOrigins`，只要存在去除空白后等于 `"*"` 的条目就返回错误 `"security: wildcard CORS origin cannot be combined with credentials"`；其余情况（包括 CORS 未启用、未允许凭据、显式来源列表）返回 nil。

`CORS` 在构造时完成配置归一化并克隆切片，后续修改调用方切片不影响过滤器：

- 方法/头列表为空时使用默认值；方法匹配器将条目转大写、去空白、忽略空项，`"*"` 表示允许全部；头匹配器将条目转小写、去空白、忽略空项，`"*"` 允许全部，以 `-` 结尾的条目按前缀匹配（如 `x-md-global-`），其余按完整头名匹配。
- 来源归一化：每个来源去空白并转小写，空项忽略；`"*"` 设置 `allowAllOrigins`。空来源列表因此不放行任何跨域。若同时 `allowCredentials` 与通配符，安全失败关闭：忽略通配符，仅保留显式列出的来源；建议启动期用 `ValidateCORSOptions` 提前报错。
- `MaxAge > 0` 时生成整秒字符串作为 `Access-Control-Max-Age`。

请求处理流程：

1. `Enabled == false`：直接 `next.ServeHTTP`。
2. 读取请求 `Origin`。若通配符启用则允许来源为 `"*"`；否则按小写去空白后在显式来源集合中查找，命中时回显客户端原始 `Origin`（保持大小写）。
3. 命中允许来源时设置 `Access-Control-Allow-Origin`；非 `"*"` 时追加 `Vary: Origin`；允许凭据时设置 `Access-Control-Allow-Credentials: true`。
4. 预检识别：请求方法为 `OPTIONS` 且 `Access-Control-Request-Method` 非空。
   - 来源未命中（`allowedOrigin == ""`）：返回 `403`。
   - 请求方法不在允许集合：返回 `403`。
   - 设置 `Access-Control-Allow-Methods` 为配置的完整方法列表（默认列表或显式列表）。
   - 若请求带 `Access-Control-Request-Headers`：按逗号拆分、去空白、跳过空项，逐项用头匹配器校验；任一项不允许即返回 `403`；全部允许时仅回显这些请求头（逗号加空格连接）。若未带该头，则回显配置的完整 `Access-Control-Allow-Headers`。
   - 配置了正 `MaxAge` 时设置 `Access-Control-Max-Age`。
   - 返回 `204 No Content` 并结束，不调用 `next`。
5. 非预检请求：设置必要的 CORS 响应头后继续 `next.ServeHTTP`。

注意：未命中来源的普通（非预检）请求不会被拒绝，只是不设置 CORS 响应头，由浏览器同源策略拦截响应；预检未命中才返回 403。

### RequestContext 与 Request-ID

```go
func RequestContext() func(http.Handler) http.Handler

func RequestID(header string) func(http.Handler) http.Handler
func RequestIDFromContext(ctx context.Context) string
func RequestIDMiddleware(header string) middleware.Middleware
```

- `RequestContext`：用 `consts.WithContext(r.Context())` 初始化请求级可变容器，使 handler 或内层中间件写入的 `request_id`、`trace_id` 等值在该 context 的后续读取中可见，供外层响应编码器/日志使用。
- `RequestID(header)`：`header` 为空默认 `"X-Request-ID"`。读取请求头值（仅第一个值），经 `sanitizeRequestID` 校验：合法值保留，否则重新生成 UUID（`idgen.NewUUIDString()`）。若值与原始值不同则覆盖请求头（`Set`）；无论是否重新生成都把最终 ID 写入响应头同名键；用 `consts.WithRequestID` 写入 context 后调用 `next`。
- `RequestIDMiddleware(header)`：Kratos 中间件版本，`header` 为空默认 `"X-Request-ID"`。无 transport 上下文时直接透传 `handler`（不生成 ID）；否则以大小写不敏感方式读取请求头第一个值，校验/重新生成后，不同则写回 `tr.RequestHeader().Set`，同时设置 `tr.ReplyHeader().Set`，并携带 `consts.WithRequestID` 调用下游。适用于 gRPC 与 Kratos HTTP 中间件链。
- `RequestIDFromContext`：委托 `consts.RequestIDFromContext`，不存在时返回空串。

格式校验规则：长度 1–64，字符仅允许 `[A-Za-z0-9_-]`；空串、超长、含空格或其他字符都视为非法并重新生成，防止头注入与日志污染。

### ClientIP

```go
type ClientIPOptions struct {
    TrustedProxies []string
}

func ClientIP() func(http.Handler) http.Handler
func ClientIPWithOptions(opts ClientIPOptions) func(http.Handler) http.Handler
```

- `ClientIP()` 等价于 `ClientIPWithOptions(ClientIPOptions{})`，默认不相信任何转发头，只使用 `RemoteAddr`。
- `ClientIPWithOptions` 在构造时解析 `TrustedProxies`：含 `/` 的条目按 CIDR 解析，其余按单个 IP 解析；空项与非法项被忽略（项目层启动校验已拒绝非法项）。每个请求将解析结果通过 `consts.WithClientIP` 写入 context，再以新 context 调用下游。

解析算法 `clientIP`：

1. 从 `RemoteAddr` 提取主机：去空白；若 `net.SplitHostPort` 成功取 host；去除方括号；若可解析为 IP 则规范化为 `ip.String()`，否则保留原始字符串（例如主机名）。
2. 直连地址不是合法 IP 或不在可信代理集合：直接返回该直连地址，完全忽略 `X-Forwarded-For` / `X-Real-IP`。
3. 直连地址可信时，读取所有 `X-Forwarded-For` 头（`Header.Values`），逐个按逗号拆分成序列；**从右向左**遍历：
   - 跳过空项；
   - 无法解析为 IP 的项立即 `break`（保守停止，不再向左信任）；
   - 若该 IP 仍属于可信代理，记录为 `fallback` 并继续向左；
   - 遇到第一个不可信 IP 立即返回其规范化字符串。
   - 遍历结束若 `fallback` 非空（全部都是可信 IP），返回最后记录的最左侧可信 IP。
4. `X-Forwarded-For` 缺失、为空或因格式错误未返回候选时，尝试 `X-Real-IP`：去空白且可解析为 IP 则返回规范化值，否则继续回退。
5. 最终回退到直连远程地址。

右向左解析可避免客户端伪造最左侧 `X-Forwarded-For` 欺骗，且合并多个同名头时按到达顺序整体处理。

### Metadata 透传与清理

```go
type MetadataOptions struct {
    PropagatedPrefixes []string
    StripHeaders       []string
}

func MetadataServer(opts MetadataOptions) middleware.Middleware
func StripHTTPHeaders(req *http.Request, names ...string)
func StripGRPCMetadata(ctx context.Context, names ...string) context.Context
```

`MetadataServer` 构造时预计算：

- `PropagatedPrefixes`：转小写、去空白、忽略空项；若**原始配置切片长度为 0** 则默认使用 `["x-md-"]`。若传入非空切片但条目全部为空白，则结果为空前缀集合，不传播任何 metadata。
- `StripHeaders`：转小写、去空白、忽略空项并去重，保存为集合与名称列表。

请求处理：

1. 无 transport 上下文时直接调用下游，不做任何事。
2. 获取 `tr.RequestHeader()`，先判断 nil/typed-nil（`isNilHeader` 同时处理接口 nil、typed nil 指针/map/slice 等，防止对 nil header 调用方法 panic）。
3. 遍历请求头所有键（转小写判断）：
   - 命中 `StripHeaders`：调用 `deleteHeaderKey` 真正从 carrier 与请求对象删除该键，**不再传播**（显式剔除优先于前缀透传，即使键同时匹配传播前缀）。
   - 否则若匹配任一传播前缀：把该键的所有非空值复制到新的 Kratos `metadata.Metadata`（保留原键名）。
4. 若传输类型为 gRPC 且存在需剔除的名称，则调用 `StripGRPCMetadata(ctx, strippedNames...)`，从 gRPC incoming metadata 的 context 副本中删除敏感键，避免下游绕过 Kratos metadata 直接读 gRPC metadata。
5. 用 `metadata.NewServerContext(ctx, md)` 写入过滤后的 metadata（即使为空也创建）并调用下游。

`deleteHeaderKey` 删除策略（按优先级）：

1. carrier 实现 `Delete(string)` → 调用之。
2. carrier 实现 `Del(string)` → 调用之。
3. HTTP 传输且能取到 `*http.Request`：先调用 `StripHTTPHeaders` 删除请求头；若 carrier 中已不存在该键则结束（真实 Kratos HTTP carrier 往往共享底层请求头 map）。
4. carrier 为字符串键的 map（包括命名 map 类型）：通过反射对大小写不敏感匹配的底层键执行真正删除，避免 Kratos 真实 http/gRPC carrier 没有删除方法时退化为写入空值。
5. 未知自定义 carrier：尽力调用 `header.Set(key, "")` 清空值，但无法保证删除键本身。

`StripHTTPHeaders(req, names...)`：req 或 `req.Header` 为 nil 直接返回；对每个名称去空白，忽略空名称，遍历 Header map 删除与名称大小写不敏感相等的所有底层键。

`StripGRPCMetadata(ctx, names...)`：ctx 为 nil 替换为 `context.Background()`；无 incoming metadata 时返回原 ctx；否则获取 incoming MD，对每个名称去空白后大小写不敏感删除匹配键，并返回带有清理后 metadata 的 context 副本（不改变未清理 key，也不影响调用方原 metadata map）。

## 示例

### HTTP 服务装配

```go
filters := []http.FilterFunc{
    security.RequestContext(),
    security.CORS(security.CORSOptions{
        Enabled:          true,
        AllowedOrigins:   []string{"https://app.example"},
        AllowCredentials: true,
        MaxAge:           time.Minute,
    }),
    security.RequestID("X-Request-ID"),
    security.ClientIPWithOptions(security.ClientIPOptions{
        TrustedProxies: []string{"10.0.0.0/8", "192.0.2.10"},
    }),
}
```

### gRPC 与通用中间件装配

```go
chain := []middleware.Middleware{
    security.RequestIDMiddleware("X-Request-ID"),
    security.MetadataServer(security.MetadataOptions{
        PropagatedPrefixes: []string{"x-md-"},
        StripHeaders:       []string{"cookie", "set-cookie", "authorization"},
    }),
}
```

### 直接清理与读取

```go
security.StripHTTPHeaders(req, "Cookie", "X-Internal-Token")
ctx = security.StripGRPCMetadata(ctx, "cookie", "authorization")

id := security.RequestIDFromContext(ctx)
ip := consts.ClientIPFromContext(ctx)
```

## 行为、错误、并发与安全

- **CORS 安全默认**：`AllowedOrigins` 为空不放行任何跨域；`"*"` 与凭据组合在过滤器内失败关闭（忽略通配符且不回显任意来源），同时 `ValidateCORSOptions` 在启动阶段报错；显式来源匹配大小写不敏感，但响应回显客户端原始 `Origin`。预检失败统一返回 403，成功返回 204，不进入业务 handler。
- **错误处理**：本包过滤器/中间件自身不返回业务错误；HTTP 过滤器通过直接写状态码（403/204）或透传处理；Request-ID 与 Metadata 中间件无 transport 时安静透传，不阻塞请求。
- **Request-ID 安全**：外部传入的 ID 只允许 1–64 位安全字符，非法值被替换为新 UUID，避免 CRLF/头注入与过长日志字段；请求头与响应头写入同一最终 ID，context 与日志可关联。
- **ClientIP 安全**：默认不信任任何客户端可伪造的 `X-Forwarded-For` / `X-Real-IP`；只有直连地址命中可信代理（IP 或 CIDR）时才读取代理头；多 `X-Forwarded-For` 头合并后从右向左跳过可信代理，遇到首个不可信 IP 立即采用，防止伪造左侧条目；遇到格式错误的条目保守停止并回退到 `X-Real-IP` 或直连地址。
- **Metadata 安全**：清理发生在复制传播之前，敏感键即使匹配传播前缀也不会进入 Kratos metadata；对 Kratos 真实 HTTP/gRPC carrier 通过反射删除底层 map 键，避免 `Set(key, "")` 留下空值键被下游读取；gRPC 额外清理 incoming metadata context；nil/typed-nil header 安全处理，不 panic。
- **并发**：所有过滤器/中间件在构造时完成配置归一化且不修改入参切片，运行期不写入共享状态；每个请求独立操作自己的 header/carrier/context，可安全并发使用。`MetadataServer` 的配置集合只读，`trustedProxies` 只读。
- **请求上下文**：`RequestContext` 让外层组件能观察到内层写入的可变请求上下文值；`RequestID`/`ClientIP` 分别写入 `consts` 的 `request_id`、`client_ip` 常量键，禁止各包自定义私有 context 键。
- **与预检和鉴权关系**：预检请求在 CORS 过滤器内直接 204 返回，不会进入路由和鉴权中间件；CORS 不是认证机制，配置 `"*"` 仅控制浏览器跨域读取，业务接口仍需鉴权。项目中限流位于认证之前，未认证流量同样消耗限流配额。

## 集成

- **HTTP 服务**（`internal/server/http.go`）：HTTP filter 顺序为 `security.RequestContext()` → recovery → `stripHTTPHeadersFilter`（调用 `security.StripHTTPHeaders` 在路由前删除配置的敏感头）→ `security.CORS`（仅 `security.cors.enabled`）→ `security.RequestID`（仅 `security.request_id.enabled`）→ `security.ClientIPWithOptions`（传入 `security.trusted_proxies`）→ 流生命周期过滤器。filter 位于 Kratos 路由与中间件之外，因此 CORS/RequestID/ClientIP/敏感头清理同样作用于 `/healthz`、`/readyz`、`/metrics`、文档等基础设施端点。
- **gRPC 一元与通用中间件链**（`internal/server/middleware.go`）：`security.RequestIDMiddleware` 在 `security.request_id.enabled` 时装配；当 `metadata.propagated_prefixes` 或 `metadata.strip_headers` 任一非空时装配 `security.MetadataServer`；二者位于慢日志之后、限流/认证之前。HTTP 一元/流式路由与 gRPC 一元 RPC 共用 `unaryMiddlewares`；gRPC 流式中间件链复用同一构建函数（不含认证、幂等与超时，认证由流拦截器单独处理），因此 Request-ID 与 metadata 策略同样覆盖 gRPC 流。
- **配置校验**（`internal/conf/validate.go`）：`validateSecurity` 调用 `security.ValidateCORSOptions` 并校验 `max_age` 与 `trusted_proxies` 格式。
- **配置来源**（`configs/config.yaml` 与 `configs/config.dev/test/prod.yaml`）：配置键位于 `security.cors`、`security.request_id`、`security.metadata`、`security.trusted_proxies`；禁止在配置中提交真实凭据，可按环境覆盖。
- **与 consts/logger/response 协作**：Request-ID 与 ClientIP 写入 `internal/pkg/consts`；慢日志读取 `request_id`；响应编码器可在外层读取 `RequestContext` 容器中的值。

## 限制

- **CORS**：仅支持精确 Origin 列表或全量 `"*"`，不支持通配子域、正则、动态 Origin 或基于请求的匹配；没有为被拒预检或普通响应输出专门的诊断信息；`Vary` 仅在有显式来源命中时追加 `Origin`，不包含 `Access-Control-Request-Method` / `Access-Control-Request-Headers`；预检判断基于 `OPTIONS` 方法且存在 `Access-Control-Request-Method` 头，普通 `OPTIONS` 请求会透传；不允许的来源的普通请求仍会进入业务 handler，只是不带 CORS 响应头；请求头前缀匹配只识别以 `-` 结尾的条目，不支持任意通配符位置。
- **Request-ID**：只读取请求头的第一个值，多个同名头不会合并；重新生成依赖 `idgen.NewUUIDString()` 的返回；`RequestIDMiddleware` 在缺少 transport context 时不会生成或写入 ID；响应头在 handler 执行前设置，若 handler 覆盖该头则由业务负责。
- **ClientIP**：`X-Forwarded-For` 解析遇到格式错误条目即停止向左扫描，不会跳过坏条目继续寻找左侧 IP；`X-Real-IP` 仅在无可信转发结果时使用；无法解析的 `RemoteAddr` 原样保留而非报错（可能是主机名）；可信代理仅在启动配置校验时验证，直接调用 `ClientIPWithOptions` 时非法项被静默忽略。
- **Metadata**：前缀匹配是简单大小写不敏感前缀，无法表达排除规则（需要排除时应加入 `strip_headers`，其优先级更高）；非 map 且无 `Delete`/`Del` 的自定义 `transport.Header` 只能将值置空，无法删除键；传播只复制非空值；`StripGRPCMetadata` 仅处理 incoming metadata，不修改 outgoing metadata；HTTP 侧 `StripHeaders` 在 Kratos 中间件阶段通过 `transport.Header` 删除，若底层请求头 map 与 carrier 不共享且无 `Request()` 接口，只能依赖 map 反射删除。
- **配置**：`ValidateCORSOptions` 本身不校验方法/头格式和 `MaxAge`，这些由项目层 `validateSecurity` 和其他部分补足；`security.metadata` 未配置任何内容时既不会自动启用中间件，也不会自动剔除头。
- **传输范围**：本包只涵盖 HTTP/gRPC 入站通用安全策略，不提供 TLS 终止、CSRF Token、CSP、HSTS 等响应安全头、IP 黑白名单或分布式限流；这些需要由网关、反向代理或额外中间件承担。
