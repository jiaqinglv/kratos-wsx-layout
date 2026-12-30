# `internal/pkg/breaker`

## 概述

`internal/pkg/breaker` 基于 `github.com/sony/gobreaker` 封装依赖调用熔断，提供：

- `Options`：熔断器配置，补充默认阈值、超时、成功判定与实例上限。
- `New(opts)`：创建单个 `*gobreaker.CircuitBreaker`。
- `Execute(ctx, cb, fn)`：统一执行入口，把熔断打开/半开限流错误映射为统一的
  `503 CIRCUIT_OPEN` 应用错误。
- `Group` / `NewGroup(opts)`：按 key（通常是 operation）隔离熔断器，并使用
  有界 LRU 淘汰控制实例数量。
- `Middleware(opts)`：Kratos 客户端中间件，按当前传输 operation 选取熔断器并
  执行调用。
- `DefaultIsSuccessful(err)`：默认成功判定规则，避免客户端取消、超时与业务
  `4xx` 误触发依赖熔断。

本包只维护进程内状态，不包含指标上报、日志输出或重试逻辑，主要服务于出站
HTTP/gRPC 客户端（`internal/pkg/client`）。

## 配置

### `Options`

```go
type Options struct {
    Name             string
    MaxRequests      uint32
    Interval         time.Duration
    Timeout          time.Duration
    FailureThreshold int
    IsSuccessful     func(error) bool
    MaxBreakers      int
}
```

| 字段 | 说明 | 默认值 / 归一化 |
|---|---|---|
| `Name` | 熔断器名称；`Group` 中实际名称为 `Name + ":" + key` | 空字符串 |
| `MaxRequests` | 半开状态允许通过的最大请求数；同时是恢复关闭所需的连续成功数 | `0` 时归一为 `1` |
| `Interval` | 关闭状态下计数器的周期重置窗口 | 原样传给 gobreaker；`<= 0` 时 gobreaker 不清空关闭状态计数 |
| `Timeout` | 熔断打开后的冷却时长，到期后进入半开状态 | `<= 0` 时本包归一为 `30s`（覆盖 gobreaker 默认的 60s） |
| `FailureThreshold` | 连续失败达到该值后打开熔断器 | `<= 0` 时归一为 `5` |
| `IsSuccessful` | 判断一次调用的 error 是否计为成功 | `nil` 时使用 `DefaultIsSuccessful` |
| `MaxBreakers` | `Group` 缓存的熔断器上限 | `<= 0` 时归一为 `1024` |

`newCircuitBreaker` 传给 gobreaker 的关键配置：

- `ReadyToTrip: func(counts) bool { return int(counts.ConsecutiveFailures) >= threshold }`
  。与 gobreaker 默认的“超过 5 次”不同，本包使用“大于等于阈值”，且只看
  `ConsecutiveFailures`（任意成功会重置连续失败计数，是否成功由
  `IsSuccessful` 决定）。
- `Timeout`、`Interval`、`MaxRequests`、`Name` 按上表解析后传入。
- `IsSuccessful` 按上表选择默认或自定义函数。

### 服务客户端配置

`internal/conf/conf.proto` 的 `Client` 消息包含：

| 配置项 | 含义 | 默认值 |
|---|---|---|
| `client.breaker_enabled` | 是否启用出站熔断 | `true` |
| `client.breaker_threshold` | 连续失败阈值 | `5` |
| `client.breaker_timeout` | 熔断打开冷却时间 | `30s` |

启动校验 `validateClient`：当 `breaker_enabled=true` 时要求
`breaker_threshold > 0`。`MaxRequests`、`Interval`、`MaxBreakers` 与自定义
`IsSuccessful` 没有对应的 YAML 配置项，只能通过 `Options` 在代码中设置。
`client.Options` 也没有暴露 `MaxRequests`/`Interval`，通过
`BreakerMaxOperations`（映射到 `MaxBreakers`）控制实例上限。

## API

### `func DefaultIsSuccessful(err error) bool`

默认成功判定，按以下顺序返回：

1. `err == nil` → `true`。
2. `errors.Is(err, context.Canceled)` 或
   `errors.Is(err, context.DeadlineExceeded)` → `true`。被包装或通过
   `errors.Join` 合并的取消/超时同样识别。
3. 通过 `errors.As(err, &se)` 找到 `*kratoserrors.Error` 时，取
   `code := int(se.Code)`，返回
   `code >= 400 && code < 500 && code != 408 && code != 429`。
   由于 `errs.Error` 的 `Unwrap` 链最终暴露 Kratos 错误，`*errs.Error` 同样
   命中该分支。
4. 其余错误返回 `false`。

因此：

- 成功、客户端取消、上下文超时、业务 `4xx`（400、401、403、404、409 等）
  **不计为失败**，不会累积连续失败。
- `408 Request Timeout` 与 `429 Too Many Requests` **计为失败**，仍可触发
  熔断（测试 `TestDefaultIsSuccessful`、`TestBreakerIgnoresCanceledTimeoutAndBusinessErrors`
  覆盖）。
- `5xx`、普通 `errors.New`、未映射为 Kratos 错误的原始错误均计为失败。
- 自定义 `IsSuccessful` 会完全替换默认规则；自定义函数对 `nil` 也需自行返回
  `true`，否则成功调用会被当成失败。

### `func New(opts Options) *gobreaker.CircuitBreaker`

返回按 `Options` 构造的 gobreaker 实例。调用方负责持有并复用该实例；直接
调用 `cb.Execute` 不会得到下面 `Execute` 的错误映射，建议配合本包
`Execute` 使用。

### `func Execute(ctx context.Context, cb *gobreaker.CircuitBreaker, fn func(context.Context) (any, error)) (any, error)`

通过熔断器执行一次调用：

```go
reply, err := cb.Execute(func() (any, error) { return fn(ctx) })
```

- gobreaker 放行时执行 `fn(ctx)`，并按 `IsSuccessful(fn 返回的 error)` 记账；
  `reply` 与原始 `err` 原样返回。
- 当 gobreaker 返回 `gobreaker.ErrOpenState`（处于打开状态）或
  `gobreaker.ErrTooManyRequests`（半开状态并发请求数超过 `MaxRequests`）时，
  返回：

  ```go
  errs.ServiceUnavailable("CIRCUIT_OPEN", "dependency circuit breaker is open").WithCause(err)
  ```

  即 HTTP 503、reason `CIRCUIT_OPEN` 的 `*errs.Error`，`reply` 为 `nil`。
- gobreaker 在 `fn` 发生 panic 时会先把该次调用记为失败再重新 panic；本包
  `Execute` 不捕获 panic，由外层中间件（如 recovery）决定如何处理。

### `type Group struct` 与 `func NewGroup(opts Options) *Group`

按 key 隔离的熔断器缓存组。`MaxBreakers <= 0` 时默认 `1024`。

- `func (g *Group) Get(key string) *gobreaker.CircuitBreaker`
  - 互斥锁保护；命中缓存时把对应元素移到链表头部（MRU）并返回同一实例。
  - 未命中时复制 `opts`，把 `Name` 设为 `opts.Name + ":" + key`，创建新
    熔断器并插入链表头部与 map。
  - 当数量超过上限时循环淘汰：从最久未使用端（链表尾部）开始向新元素方向
    扫描，**优先选择第一个非 `StateOpen` 的实例**淘汰；若扫描到的现有实例
    全部为 open，则淘汰最旧的 open 实例（尾部）；扫描范围排除刚刚插入的
    新实例，保证新 key 不会被立即淘汰、新实例一定进入缓存。
  - 每个被淘汰实例从 map 与链表移除，其熔断计数与状态随之丢弃。

### `func Middleware(opts Options) middleware.Middleware`

返回 Kratos 客户端中间件：

1. 调用时创建一次 `NewGroup(opts)`，同一次中间件实例的所有请求共享该组。
2. 每个请求通过 `transport.FromClientContext(ctx)` 读取客户端 Transporter；
   取到则使用 `tr.Operation()` 作为 key，取不到时 operation 为空字符串
   （所有无传输上下文的调用共享同一个 `""` 熔断器）。
3. `group.Get(operation)` 取得熔断器，再通过 `Execute` 包裹
   `handler(ctx, req)`。

操作名相同即共享熔断状态，不同 operation 互不影响。

## 示例

### 单熔断器

```go
cb := breaker.New(breaker.Options{
    Name:             "inventory-service",
    FailureThreshold: 5,
    Timeout:          30 * time.Second,
})

reply, err := breaker.Execute(ctx, cb, func(ctx context.Context) (any, error) {
    return inventoryClient.Get(ctx, req)
})
if err != nil {
    var appErr *errs.Error
    if errors.As(err, &appErr) && appErr.Reason() == "CIRCUIT_OPEN" {
        // 熔断打开，快速失败
    }
    return nil, err
}
```

### 客户端中间件

```go
mw := breaker.Middleware(breaker.Options{
    Name:             "grpc-client",
    FailureThreshold: 5,
    Timeout:          30 * time.Second,
    MaxBreakers:      512,
    IsSuccessful:     breaker.DefaultIsSuccessful,
})
handler := mw(nextHandler)
```

## 行为 / 错误 / 并发

### 状态机行为

- 关闭状态：连续失败由 `IsSuccessful` 判定，达到 `FailureThreshold` 后
  `ReadyToTrip` 返回 true，进入打开状态。
- 打开状态：所有调用在 gobreaker 入口直接被拒绝（不执行 `fn`），返回
  `gobreaker.ErrOpenState`，由 `Execute` 映射为 `CIRCUIT_OPEN`。
- 冷却 `Timeout` 后进入半开状态：允许最多 `MaxRequests` 个并发探针；探针
  返回成功（由 `IsSuccessful` 判定）累计达到 `MaxRequests` 时恢复关闭，任一
  探针失败立即重新打开。
- `Interval <= 0`（默认）时关闭状态的计数器不会按时间周期清零；连续失败
  计数只被成功调用重置。

### 错误链

`CIRCUIT_OPEN` 错误通过 `errs.Error.WithCause` 把 gobreaker 原始错误挂在
cause 上：

- `err` 是 `*errs.Error`，`Code() == 503`，`Reason() == "CIRCUIT_OPEN"`，
  `Message() == "dependency circuit breaker is open"`。
- 由于 `errs.Error.Unwrap` 返回 Kratos 错误、Kratos 错误再 `Unwrap` 出
  cause，`errors.Is(err, gobreaker.ErrOpenState)` 或
  `errors.Is(err, gobreaker.ErrTooManyRequests)` 仍可用于区分具体原因。
- 业务调用自身返回的错误不做包装，调用方看到的仍是 `fn` 返回的原始错误；
  成功时 `reply` 原样返回。

### 并发

- `gobreaker.CircuitBreaker` 自身并发安全。
- `Group.Get` 用 `sync.Mutex` 保护 `entries` 与 `order` 链表；同一 key 并发
  首次访问时，先获取锁的 goroutine 创建实例，其余命中缓存，不会为同一 key
  创建多个熔断器。
- 自定义 `IsSuccessful` 可能在并发调用中被同时执行，需保证自身无共享可变
  状态或自行加锁。
- `fn` 被调用时持有调用方 goroutine，不额外启动后台任务。

## 集成

### 出站客户端

`internal/pkg/client` 将 `client.Options` 转为 `breaker.Options`：

```go
func (o Options) breakerOptions(name string) breaker.Options {
    return breaker.Options{
        Name:             name,
        Timeout:          o.BreakerTimeout,
        FailureThreshold: o.BreakerThreshold,
        MaxBreakers:      o.BreakerMaxOperations,
        IsSuccessful:     clientIsSuccessful,
    }
}
```

- `clientIsSuccessful` 在 `breaker.DefaultIsSuccessful` 基础上把 `io.EOF`
  也视为成功，避免流式 RPC 正常结束被记为失败。
- HTTP 客户端（`NewHTTP`）创建 `breaker.NewGroup(...)`，key 为
  `req.Method + " " + scheme://host/path`，在 `execute` 中通过
  `breaker.Execute` 包裹 `RoundTrip`；429 与 5xx 响应被映射为错误后计入
  熔断。
- gRPC 客户端一元链中 `retry` 位于 `breaker` 外层，每次重试单独经过熔断器，
  重试失败会累积熔断计数；熔断打开后立即返回 `CIRCUIT_OPEN` 且不再重试。
  流式 RPC 同样注册 `breaker.Middleware`（名称为 `grpc-client-stream`）。
- 服务端不使用本包做的熔断；它只用于出站依赖保护。

### 配置默认值

`configs/config.yaml` 的 `client` 段默认 `breaker_enabled: true`、
`breaker_threshold: 5`、`breaker_timeout: 30s`。

## 限制

1. **进程内状态**：每个服务实例独立维护熔断状态，多副本不共享；实例重启后
   所有熔断器恢复关闭并清空计数。
2. **LRU 淘汰会丢失状态**：超过 `MaxBreakers` 后淘汰旧 key；被淘汰的打开
   熔断器再次访问时重新创建为关闭状态，高基数 key 下可能削弱熔断效果。
   淘汰优先跳过 open 实例，但全部为 open 时仍会淘汰最旧 open 实例。
3. **无传输上下文共享 key `""`**：`Middleware` 在 context 缺少客户端
   Transporter 时所有请求退化为同一熔断器，可能互相影响。
4. **默认规则基于错误类型与状态码**：仅识别 context 取消/超时以及
   `*kratoserrors.Error` 的 4xx；普通 error 或未映射的原始 gRPC 状态计为
   失败。408/429 被有意视为依赖失败，若上游限流不代表依赖故障需自定义
   `IsSuccessful`。
5. **不包含重试与指标**：重试与熔断的嵌套顺序由调用方决定；本包不暴露
   熔断状态或打开次数，也不输出日志。
6. **panic 语义**：`fn` panic 计为失败但继续向上 panic，依赖外层 recovery
   兜底。
7. **`Name` 不要求唯一**：`Group` 实际名称为 `Name + ":" + key`，不同
   `Group` 可能同名，不影响功能但影响按名称观测。
