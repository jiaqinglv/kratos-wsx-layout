# consts — Context 键常量与请求级元数据

`internal/pkg/consts` 统一定义写入 `context.Context` 的请求级键，并提供类型
安全的读写辅助函数以及一个请求作用域内共享的可变容器（carrier），用于在
Kratos/HTTP 中间件之间传递请求 ID、用户身份、租户、链路 ID、客户端 IP 等
信息。

## 概述与边界

- **统一键**：各包禁止再定义私有 context key，避免同一语义因键不同而丢失。
- **不可变 + 可变容器**：普通写入仍遵循 `context.WithValue` 的不可变派生
  语义；`WithContext` 额外挂载一个带锁的共享容器，使**外层中间件**在调用
  `next` 返回后仍能读到**内层中间件**写入的值（例如慢请求日志、响应编码器
  读取鉴权阶段写入的 `user_id`）。
- **数据边界**：本包只存储简单的请求级标量/切片，不承载业务状态，也不做
  校验（例如 Request-ID 格式校验由 `security` 包完成）。
- 不负责日志输出、认证逻辑或响应编码，这些由 `logger`、`auth`、`security`、
  `tracing`、`response` 等包消费本包 API。

## 核心 API

### 键类型与常量

```go
type ContextKey string

const (
    ContextKeyRequestID ContextKey = "request_id"
    ContextKeyUserID    ContextKey = "user_id"
    ContextKeyUserRoles ContextKey = "user_roles"
    ContextKeyTenantID  ContextKey = "tenant_id"
    ContextKeyTraceID   ContextKey = "trace_id"
    ContextKeyClientIP  ContextKey = "client_ip"
)
```

使用自定义 `ContextKey` 类型（底层 string）避免与其它包的 string 键冲突；
键值为导出的可比较常量，可作为普通 `ctx.Value(consts.ContextKeyRequestID)`
读取。

### 容器与读取辅助

```go
func WithContext(ctx context.Context) context.Context

func WithRequestID(ctx context.Context, id string) context.Context
func RequestIDFromContext(ctx context.Context) string

func WithUserID(ctx context.Context, id string) context.Context
func UserIDFromContext(ctx context.Context) string

func WithUserRoles(ctx context.Context, roles []string) context.Context
func UserRolesFromContext(ctx context.Context) []string

func WithTenantID(ctx context.Context, id string) context.Context
func TenantIDFromContext(ctx context.Context) string

func WithTraceID(ctx context.Context, id string) context.Context
func TraceIDFromContext(ctx context.Context) string

func WithClientIP(ctx context.Context, ip string) context.Context
func ClientIPFromContext(ctx context.Context) string
```

内部辅助（未导出）：

```go
type valueCarrier struct {
    mu     sync.RWMutex
    values map[ContextKey]any
}

type carrierKey struct{}
```

`carrierKey` 也使用私有空 struct 类型，避免与业务键冲突。

## 行为语义

### 普通 With/From

- `WithXxx(ctx, value)`：
  - `ctx == nil` 时以 `context.Background()` 替代，不会 panic；
  - 若 context 链中存在 carrier（由 `WithContext` 挂载），先加写锁把值写入
    carrier 共享 map，**再**返回 `context.WithValue(ctx, key, value)` 的新
    context；
  - 否则只返回普通的 `context.WithValue` 派生 context，保持不可变语义：
    兄弟 context 互不可见，原父 context 不被修改。
- `XxxFromContext(ctx)`：
  - `ctx == nil` 返回零值；
  - 优先查 carrier（加读锁），若 carrier 中不存在该键，再回退 `ctx.Value(key)`；
    因此 carrier 内的值对外层 context（仅持有 carrier 的父 context）可见；
  - 类型断言失败返回零值：字符串键读取非 string 值返回 `""`，角色键读取
    非 `[]string` 值返回 `nil`。
- `WithUserRoles` 写入前复制切片 `append([]string(nil), roles...)`；
  `UserRolesFromContext` 读取后再次复制返回。调用方/响应方修改切片不会污染
  context 内存储或其它读者。

### WithContext 容器语义

```go
func WithContext(ctx context.Context) context.Context
```

`WithContext` 的行为：

1. `ctx == nil` 按 `context.Background()` 处理。
2. 若当前 context 链中**已有** carrier，直接原样返回 `ctx`（幂等，不创建
   第二层容器）。
3. 否则创建 `valueCarrier{values: make(map[ContextKey]any, 6)}`，遍历已知键
   `contextKeys`（上面 6 个常量）：
   - 从父 context 取值（`ctx.Value(key)`），为 nil 的键跳过；
   - 若值为 `[]string`（角色），复制一份再存入，避免父 context 外部的切片
     修改影响 carrier；
   - 存入 carrier.values。
4. 返回 `context.WithValue(ctx, carrierKey{}, carrier)`。

关键设计：**共享容器 + context 不可变派生**。

- 在 carrier 作用域内调用 `WithRequestID(ctx, ...)` 虽然返回了新 context，
  但值同时写入共享的 `carrier.values`；因此持有同一 carrier 的外层 context
  也能读到该值。
- 这解决了典型中间件嵌套问题：慢请求日志中间件位于外层，在 `next` 返回后
  才记录日志；鉴权中间件在内层写入 `user_id`，若只用普通
  `context.WithValue`，外层持有的旧 context 看不到内层新值；carrier 使外层
  能读到。
- 响应编码器在 handler 返回后（错误可能在内层产生或由中间件写入）通过
  `r.Context()` 读取 `request_id`/`trace_id` 时同样受益。

## 使用示例

### 请求入口初始化与写入

```go
func requestContextMiddleware() middleware.Middleware {
    return func(handler middleware.Handler) middleware.Handler {
        return func(ctx context.Context, req any) (any, error) {
            // 必须最先调用，外层中间件才能读取内层写入
            ctx = consts.WithContext(ctx)
            return handler(ctx, req)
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
```

### 外层读取内层写入

```go
func slowLogMiddleware(logger *slog.Logger) middleware.Middleware {
    return func(next middleware.Handler) middleware.Handler {
        return func(ctx context.Context, req any) (any, error) {
            ctx = consts.WithContext(ctx) // 建立共享 carrier
            start := time.Now()
            reply, err := next(ctx, req) // 内层可能写入 user_id / request_id
            // 即使 next 返回新 context，写入已经进入共享 carrier
            logger.Info("slow request",
                slog.String("request_id", consts.RequestIDFromContext(ctx)),
                slog.String("user_id", consts.UserIDFromContext(ctx)),
                slog.Duration("cost", time.Since(start)),
            )
            return reply, err
        }
    }
}
```

### 认证身份写入

```go
ctx = context.WithValue(ctx, principalKey{}, cloned)
ctx = consts.WithUserID(ctx, subject)
ctx = consts.WithTenantID(ctx, tenant)
return consts.WithUserRoles(ctx, roles)
```

`auth.WithPrincipal` 在写入前深拷贝 `Principal`；当 `principal` 为 nil 或
身份字段缺失时会写入空字符串/空切片，以清除父 context 中遗留的身份键，
同时保留 `request_id` 等其它上下文。注意空字符串仍会写入 carrier（覆盖
旧值），而 `UserRolesFromContext` 对空切片返回 nil 或空切片。

### 不存在时的安全读取

```go
if roles := consts.UserRolesFromContext(ctx); len(roles) > 0 {
    // ...
}
if id := consts.RequestIDFromContext(ctx); id != "" {
    meta["request_id"] = id
}
```

## 各写入方与项目集成

| 写入方 | 位置 | 写入键 | 说明 |
|--------|------|--------|------|
| 请求容器初始化 | `internal/server/middleware.go`（`requestContextMiddleware`） | 挂载 carrier | 服务端一元/流式中间件链最前部之一，在任何 `With*` 之前 |
| 链路 ID | `internal/server/middleware.go`（`traceIDMiddleware`） | `trace_id` | 从有效 OTel SpanContext 提取 |
| HTTP 请求上下文 | `internal/pkg/security/security.go`（`RequestContext`） | 挂载 carrier | HTTP filter 层，使响应编码器可读取内层值 |
| 请求 ID | `internal/pkg/security/security.go`（`RequestID` 及 gRPC 中间件） | `request_id` | 校验/生成 1-64 位 `[A-Za-z0-9_-]`，非法时生成 UUID；同步写入响应头 |
| 客户端 IP | `internal/pkg/security/security.go`（`ClientIPWithOptions`） | `client_ip` | 默认仅用 `RemoteAddr`，可信代理场景按配置解析 |
| 认证身份 | `internal/pkg/auth/auth.go`（`WithPrincipal`） | `user_id`、`tenant_id`、`user_roles` | 生成 `Principal` 副本；缺失字段清空旧值 |
| 慢请求日志 | `internal/pkg/logger/middleware.go` | 读取 `request_id`、`user_id` | 在外层读取 carrier 中的内层写入 |
| 响应元数据 | `internal/pkg/response/response.go` | 读取 `request_id`、`trace_id` | 编码成功/错误信封时写入 `meta` |
| 幂等键 | `internal/pkg/idempotency/idempotency.go` | 读取 `user_id`、`tenant_id` | 默认键绑定调用者身份 |

## 注意事项与限制

1. **调用顺序**：`WithContext` 必须在请求入口、任何 `With*` 写入之前调用。
   若先在父 context 上用普通 `WithRequestID` 写入、之后才 `WithContext`，值
   会被复制进 carrier 作为初始值；但若在 `WithContext` 之前写入后又期望
   外层读取内层后续写入，则必须保证 `WithContext` 位于外层中间件中。
2. **共享可见性**：carrier 在同一请求作用域内共享，任意派生 context 的写入
   对所有共享该 carrier 的 context 可见。需要完全隔离的并发分支（例如后台
   异步任务各自需要独立请求元数据）不要复用同一个带 carrier 的父 context；
   应先创建新的独立 context（并重新写入所需值）再并发执行。
3. **并发安全边界**：carrier 内部 map 由 `sync.RWMutex` 保护，并发读写不会
   触发 Go map 竞争；`UserRoles` 切片在写入、读取与 carrier 播种时均复制，
   调用方修改返回切片不会破坏共享值。但单个 key 的“读-改-写”序列不是原子
   事务，并发写同一键时后写者覆盖先写者，业务层不应依赖跨 goroutine 的
   写顺序。`WithContext` 对已有 carrier 幂等返回，重复调用不会嵌套或重置。
4. **nil 安全**：所有 `With*` 接受 nil context 并回退到
   `context.Background()`；所有 `From*` 对 nil context 返回零值；nil 角色
   切片写入后读取仍为 nil/空切片（由调用方用 `len` 判断）。
5. **类型安全**：`From*` 使用类型断言，键被错误类型覆盖时静默返回零值，
   不会 panic；需要排查时可直接 `ctx.Value(consts.ContextKeyXxx)` 查看原始值。
6. **清空语义**：`WithUserID(ctx, "")` 会写入空字符串并覆盖父值（在 carrier
   中同样覆盖），便于登出或匿名请求清除遗留身份；读取方应把空值视为“未设置”。
7. **私有键禁止**：不得在其它包定义语义相同的私有 context key，否则
   `logger`、`response` 等读取方无法看到；新增键应在本包导出常量并加入
   `contextKeys` 列表（以确保 `WithContext` 播种时会被复制）。
8. **不携带认证对象本身**：`auth.Principal` 仍以 auth 包私有键存储，本包只
   同步基础身份字段用于通用日志/幂等/响应；需要完整 Principal（如 Scopes）
   时调用 `auth.PrincipalFromContext`。
