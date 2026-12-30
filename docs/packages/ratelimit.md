# `internal/pkg/ratelimit`

## 概述

`internal/pkg/ratelimit` 提供服务端令牌桶限流器与 Kratos 服务端限流中间件。
包内只包含两个公开入口：

- `Limiter`：并发安全的进程内令牌桶，实现 Kratos 的
  `middleware/ratelimit.Limiter` 接口（`Allow() (DoneFunc, error)`）。
- `Server(qps, burst)`：返回 `middleware.Middleware`，内部创建并持有一个
  `Limiter`，通过 Kratos 的 `ratelimit.Server` 对每个请求执行 `Allow`。

该限流器是**单进程内存实现**：令牌状态只保存在当前进程实例中。多副本部署时
每个副本独立计数，总放行速率约为副本数乘以配置的 `qps`（叠加各自独立的
`burst`），不提供跨实例的全局精确配额。需要全局限流时应替换为基于 Redis 等
共享存储的限流器。

包注释同时明确了配额语义：`DoneFunc` 是空操作，令牌在 `Allow` 放行时即被
消耗，不会根据请求实际耗时或结果归还；长耗时请求不会“占用后返还”令牌，
失败请求同样消耗额度。

## 配置

### 代码级参数

`New(qps float64, burst int)`：

| 参数 | 含义 | 非法值处理 |
|---|---|---|
| `qps` | 每秒补充的令牌数（速率） | `<= 0` 时归一为 `1` |
| `burst` | 令牌桶容量，也是初始令牌数 | `<= 0` 时归一为 `1` |

`Limiter` 内部状态：

- `rate float64`：每秒补充速率。
- `burst float64`：桶容量上限。
- `tokens float64`：当前可用令牌数，创建时为 `burst`。
- `last time.Time`：上次补充令牌的时间戳。
- `now func() time.Time`：时间源，默认 `time.Now`（未导出，仅包内测试可注入）。

### 服务配置

`internal/conf/conf.proto` 中的 `RateLimit` 消息：

```proto
message RateLimit {
  bool enabled = 1;   // 是否启用限流
  double qps = 2;     // 每秒允许的请求数
  int32 burst = 3;    // 突发容量
}
```

`configs/config.yaml` 默认值：

```yaml
rate_limit:
  enabled: true
  qps: 100
  burst: 200
```

启动校验位于 `internal/conf/validate.go` 的 `validateRateLimit`：仅在
`enabled == true` 时检查，要求 `qps > 0` 且 `burst > 0`，否则启动失败。注意
这是**配置层**的严格校验；直接调用 `ratelimit.New(0, 0)` 不会报错，而是按
`qps=1, burst=1` 降级创建（`extra_test.go` 覆盖了该默认值分支）。

## API

### `type Limiter struct`

进程内令牌桶，所有字段未导出。并发安全，可在多个 HTTP/gRPC 请求间共享同一个
实例。

### `func New(qps float64, burst int) *Limiter`

创建限流器。参数归一化后初始化：

```go
limiter := ratelimit.New(100, 200) // 初始满桶 200 个令牌，每秒补充 100 个
```

### `func (l *Limiter) Allow() (middleware/ratelimit.DoneFunc, error)`

尝试消耗一个令牌。返回的 `DoneFunc` 是空操作 `func(DoneInfo) {}`。

流程（全过程持互斥锁）：

1. 取当前时间 `now := l.now()`。
2. 若 `now.Before(l.last)`，把 `now` 钳制为 `l.last`，抵御系统时钟回拨。
3. 计算 `elapsed := now.Sub(l.last).Seconds()`，并把 `l.last = now`。
4. 若 `elapsed > 0`，按 `elapsed * rate` 补充令牌，并封顶到 `burst`。
5. 若 `tokens < 1`，返回 `nil, kratosratelimit.ErrLimitExceed`。
6. 否则 `tokens--`，返回空操作 `DoneFunc` 与 `nil`。

关键细节：

- 判定阈值是 `tokens < 1`，因此小时间片补充的不足 1 的令牌会累积在浮点数中，
  累积足够后放行一个请求。
- 时钟回拨时不会减少已记录的 `last`，也不会倒退令牌数；回到原时间线时不会
  因回拨而额外补发令牌（`reliability_test.go` 对此有回归测试）。
- 补充下限计算在持锁内完成，保证并发调用不会重复消费或超发。

### `func Server(qps float64, burst int) middleware.Middleware`

返回 Kratos 服务端限流中间件：

```go
mw := kratosratelimit.Server(kratosratelimit.WithLimiter(New(qps, burst)))
```

中间件在请求进入时调用 `Allow`：

- 失败时直接返回 `kratosratelimit.ErrLimitExceed`（Kratos 定义的
  `429 RATELIMIT` 错误），不调用后续 handler。
- 成功时调用 handler，并在返回后调用一次 `done(DoneInfo{Err: err})`；由于
  本包的 `DoneFunc` 为空操作，这一步只用于满足接口语义。

`Server` 每次调用都会创建一个新的 `Limiter`。在服务装配中应创建一次中间件并
复用于所有请求；服务端 `buildServerMiddlewares` 每个中间件链只调用一次
`ratelimit.Server(...)`，因此同一链中的请求共享该限流器。

## 示例

### 直接使用 Limiter

```go
limiter := ratelimit.New(10, 2)

if _, err := limiter.Allow(); err != nil {
    // kratosratelimit.ErrLimitExceed
    return
}
// 处理请求
```

### 作为 Kratos 中间件

```go
chain := middleware.Chain(
    ratelimit.Server(100, 200),
    // 后续中间件与业务 handler
)
handler := chain(func(ctx context.Context, req any) (any, error) {
    return doWork(ctx, req)
})
```

### 从业务配置创建

```go
if rl := bc.GetRateLimit(); rl.GetEnabled() {
    chain = append(chain, ratelimit.Server(rl.GetQps(), int(rl.GetBurst())))
}
```

## 行为 / 错误 / 并发

### 错误

- 限流拒绝错误为 `github.com/go-kratos/kratos/v3/middleware/ratelimit.ErrLimitExceed`：
  Kratos 错误码 `429`，reason `RATELIMIT`，message
  `service unavailable due to rate limit exceeded`。
- 测试使用 `kerrors.IsTooManyRequests(err)` 断言该错误属于 429。
- 在完整服务链中，该错误会继续经过 `errs.Server()` 归一化；由于它本身是
  带非零状态码的 Kratos 错误，`errs.Normalize` 会保留其状态码与 reason，
  最终以统一 HTTP 错误信封返回（gRPC 侧按 Kratos 映射为对应状态码）。

### 并发

- `Allow` 全程持有 `sync.Mutex`，多个 HTTP/gRPC 请求并发调用时不会超发。
- 锁内只做时间计算与浮点运算，开销小；没有后台 goroutine、定时器或清理
  协程。
- 所有状态在进程内，重启后重建为满桶。

### 令牌计算示例

初始 `qps=10, burst=2`：

1. 前两次 `Allow` 立即成功（消耗初始 2 个令牌）。
2. 第三次立即调用失败（令牌不足 1）。
3. 等待 150ms 后补充 `0.15 * 10 = 1.5` 个令牌，封顶为 2，下一次调用成功。

## 集成

### 服务端装配

`internal/server/middleware.go` 的 `buildServerMiddlewares` 在配置
`rate_limit.enabled=true` 时追加：

```go
if rl := bc.GetRateLimit(); rl.GetEnabled() {
    chain = append(chain, ratelimit.Server(rl.GetQps(), int(rl.GetBurst())))
}
```

该中间件位于 metadata 策略之后、鉴权与幂等之前，处于 recovery、请求上下文、
一元超时、tracing、metrics、慢日志、Request-ID 等中间件之后。因此被限流的
请求仍会经过前置的观测与请求上下文中间件，但不会进入鉴权、幂等和业务
handler。

HTTP 与 gRPC 一元 RPC 都使用 `unaryMiddlewares`，流式 RPC 的
`streamMiddlewares` 也会按配置纳入限流中间件；限流作用于流的建立/生命周期
入口，而不是对每条流消息单独计数。`/healthz`、`/readyz`、`/metrics`、
`/docs` 等基础设施端点位于 Kratos 服务中间件之外，不受限流影响。

### 配置位置

- Proto：`internal/conf/conf.proto` 的 `RateLimit`。
- 默认值：`configs/config.yaml` 的 `rate_limit` 段，以及
  `configs/config.dev.yaml` / `config.test.yaml` / `config.prod.yaml` 的覆盖。
- 校验：`internal/conf/validate.go` 的 `validateRateLimit`。
- 说明：`docs/configuration.md` 的 `rate_limit` 与 `idempotency` 小节。

## 限制

1. **单进程语义**：多副本部署各副本独立计数，无法形成全局精确配额；副本
   扩缩容会直接改变集群总限流能力。
2. **全局限流入口共享**：一个中间件链只有一个 `Limiter`，限流粒度是整条链
   的总请求量，不支持按路由、用户、租户或 IP 分桶；如需按维度限流，应直接
   使用 `Limiter` 自行构建多实例或接入 Redis。
3. **不支持阻塞等待**：`Allow` 是非阻塞判断，令牌不足立即返回 429，不排队
   也不等待令牌补充。
4. **不放回令牌**：`DoneFunc` 为空操作，请求耗时、失败或取消都不会归还
   令牌；令牌在放行时消耗。
5. **参数静默降级**：`New` 对 `qps <= 0` 或 `burst <= 0` 直接归一为 1，
   不返回错误；启动校验只在配置启用的路径上拦截非法值，直接调用方需注意
   传入正确的正数。
6. **时钟行为**：依赖 `time.Now` 的单调性之外的墙钟时间；代码已防止时钟
   回拨导致多补令牌，但仍受时间源精度影响，极短窗口内的补充按浮点累积。
7. **无观测指标**：本包不直接暴露拒绝次数、当前令牌数等指标，需在中间件外层
   或服务层按错误 reason 统计。
8. **无优雅关闭问题**：没有后台资源需要释放，但也意味着不支持余额持久化或
   重启后延续配额。
