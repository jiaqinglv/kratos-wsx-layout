# `internal/pkg/health` 与 gRPC Health

## 概述与边界

`internal/pkg/health` 提供与传输无关的依赖健康检查：

- `Probe` 描述单个依赖探针，`Checker` 并发聚合多个探针；
- 同一探针的并发检查通过共享 in-flight 调用单飞（singleflight），探针超时后
  不会为每次 `Check` 新建 goroutine；
- 提供 HTTP liveness/readiness 处理器（`/healthz`、`/readyz`）；
- 提供启动阶段轮询等待依赖就绪的 `WaitReady`。

`internal/server/grpc_health.go` 将 `health.Checker` 适配为
`grpc.health.v1.Health` 服务，实现 `Check` / `List` / `Watch`，并增加共享
探针、缓存与停机联动。本包不包含业务逻辑、不负责服务注册，也不持久化结果。

## 核心类型与 API

### `Probe`

```go
type Probe struct {
    Name  string
    Check func(context.Context) error
}
```

- `Name` 为结果 map 中的键，也是 HTTP `/readyz` 响应 `checks` 的键；
- `Check` 返回 `nil` 表示健康，返回非 `nil` 错误表示 `down`，错误文本会写入
  `Result.Error`；
- 修复约定：`Name == ""` 或 `Check == nil` 的探针在 `New` 与 `Add` 中都会被
  静默忽略（测试验证不会注册）。

### `Checker`

| API | 签名 | 行为 |
|---|---|---|
| `New` | `func New(probes ...Probe) *Checker` | 创建检查器并过滤无效探针；`notify` 通道初始化为非 nil。 |
| `Add` | `func (c *Checker) Add(probe Probe)` | 加锁追加有效探针；空名或无 `Check` 忽略。 |
| `Check` | `func (c *Checker) Check(ctx context.Context) (map[string]Result, bool)` | 并发执行全部探针，返回每个探针结果与整体是否就绪。`ctx == nil` 归一化为 `context.Background()`。 |
| `HTTPHandler` | `func (c *Checker) HTTPHandler(live bool) http.HandlerFunc` | 返回 liveness（`live=true`）或 readiness（`live=false`）处理器。 |
| `WaitReady` | `func (c *Checker) WaitReady(ctx context.Context, timeout time.Duration) error` | 轮询直到全部探针就绪、`timeout` 到期（返回 `ErrNotReady`）或 `ctx` 结束（返回 `ctx.Err()`）。`c == nil` 直接返回 `nil`。 |

包级变量与错误：

- `probeTimeout`（包内未导出变量）= `2 * time.Second`：单探针上下文超时与
  `Check` 整体有界等待的默认值；测试中通过临时覆盖该变量验证超时行为。
- `Result`：

  ```go
  type Result struct {
      Status string `json:"status"`          // "ok" | "down"
      Error  string `json:"error,omitempty"` // 仅失败时存在
  }
  ```

- `ErrNotReady = errors.New("health: service is not ready")`：`WaitReady`
  超时返回的哨兵错误。

### 零值与空检查器

- 零值 `Checker` 可用：`Add`/`Check` 会惰性初始化内部通知通道。
- 无任何有效探针时 `Check` 直接返回空 map 与 `ready=true`。
- `var c *Checker = nil` 时 `Check` 未做 nil 接收者保护，但
  `HTTPHandler(false)` 返回 200 与 `{"status":"ok","checks":{}}`，
  `HTTPHandler(true)` 始终返回 200，`WaitReady` 返回 `nil`。

## `Check` 的并发与超时语义

`Check(ctx)` 执行流程：

1. 在 `RLock` 下复制探针切片，避免持有读锁阻塞其他调用；若为空返回
   `map[string]Result{}, true`。
2. 使用 `parent := context.WithoutCancel(ctx)`：单个探针的 goroutine 不随最初
   调用方 ctx 取消，避免一个请求取消污染共享结果；每个探针内部再创建
   `probeCtx, cancel := context.WithTimeout(parent, timeout)`，超时为
   `probeTimeout`（默认 2s）。
3. 加锁遍历每个 `probeEntry`：
   - 若 `entry.inflight != nil`，复用已有 `probeCall`；
   - 否则新建 `probeCall`、挂到 `entry.inflight`，并启动一个 goroutine 执行
     `runProbe`。
4. 解锁后启动整体计时器 `time.NewTimer(timeout)`，调用 `waitCalls` 等待：
   - 循环在锁内检查所有 `calls[i].completed` 是否完成；
   - 捕获当前 `c.notify`，在 `<-notify`、`<-ctx.Done()`、`<-timer.C` 间
     `select`；
   - 完成时 `runProbe` 在锁内写入 `call.result`、置 `completed=true`、清空
     `entry.inflight`、广播通知（关闭旧 `notify` 并创建新通道）。
5. 等待返回后在 `RLock` 下生成快照：
   - 默认结果为 `{Status:"down", Error:"probe timed out"}`；
   - 仅当 `calls[i].completed` 时使用实际 `result`；
   - 任意探针 `Status != "ok"` 则整体 `ready=false`；
   - 返回 `map[string]Result` 与 `ready`。

关键行为：

- **整体等待有界**：即使探针忽略 `probeCtx`，`Check` 最迟在
  `probeTimeout`（或更早的调用方 `ctx` 取消）后返回，将未完成探针记为
  `down` 且 `Error="probe timed out"`。
- **共享 in-flight 克制 goroutine 增长**：探针超时后对应 goroutine 可能仍阻塞
  （若实现忽略 ctx），但 `entry.inflight` 会把后续并发/后续 `Check` 合并到
  同一次调用，不会每个请求再起新 goroutine；直到该探针真正返回并清空
  `inflight` 后，下一次 `Check` 才发起新调用（测试
  `TestCheckerSharesInFlightProbe` 验证多次 Check 只调用一次探针，释放后重新
  计次）。
- **调用方 ctx 取消快速返回**：`waitCalls` 监听 `ctx.Done()`，调用方取消时立即
  返回未完成探针 `down`/`ready=false`；不会取消共享探针 goroutine。
- **探针自身 ctx 超时**：如果探针响应 `probeCtx.Done()` 并返回 `ctx.Err()`，
  `runProbe` 会将其记为 `down`，`Error` 为错误文本（例如
  `context deadline exceeded`）。
- **多探针并发**：所有探针 goroutine 同时启动，测试验证两个阻塞探针可并发
  进入并同时收到信号。

## HTTP 处理器

`HTTPHandler(live bool)` 返回 `http.HandlerFunc`，所有响应都设置
`Content-Type: application/json`：

### liveness：`live = true`

不执行探针、不读取 `Checker`，始终返回 HTTP 200 与 `{"status":"ok"}`。

### readiness：`live = false`

- `c == nil`：返回 HTTP 200 与 `{"status":"ok","checks":{}}`。
- 正常检查：以请求 `r.Context()` 调用 `c.Check`；
  - 全部就绪：HTTP 200，响应
    `{"status":"ok","checks":{"<probe>":{"status":"ok"}, ...}}`；
  - 任一未就绪/超时：HTTP 503，响应
    `{"status":"unavailable","checks":{"<probe>":{"status":"down","error":"..."}, ...}}`。
- JSON 编码结果忽略 `Encode` 错误（头已写出）。

在项目 HTTP 服务中（`internal/server/http.go`）：

- 路由 `/healthz` → `healthChecker.HTTPHandler(true)`，
  `/readyz` → `healthChecker.HTTPHandler(false)`；
- `healthChecker == nil` 时创建 `health.New()`（空探针，始终就绪）；
- HTTP 传输层显式设置 `http.Timeout(0)` 关闭 Kratos 默认 1s 服务级超时，
  避免 `/readyz` 探针或流式接口被截断；这些基础设施路由注册在 Kratos 服务
  中间件之外，不经过鉴权与限流；
- K8s 探针配置 `timeoutSeconds: 5`，高于 `Checker` 默认 2s 探针超时，避免被
  K8s 默认 1s 截断（见 `docs/configuration.md` 与部署清单）。

## `WaitReady`

```go
func (c *Checker) WaitReady(ctx context.Context, timeout time.Duration) error
```

- `c == nil` 直接返回 `nil`。
- 计算 `deadline := time.Now().Add(timeout)`，循环：
  1. 调用 `c.Check(ctx)`；就绪立即返回 `nil`；
  2. 若 `time.Now().After(deadline)` 返回 `ErrNotReady`；
  3. 在 `ctx.Done()` 与 `time.After(100 * time.Millisecond)` 间等待后重试。
- 语义细节：
  - 检查间隔固定 100ms；
  - `ctx` 已取消时，本轮 `Check` 会快速返回未就绪，随后若未超时则 `select`
    命中 `ctx.Done()` 返回 `ctx.Err()`（测试覆盖取消返回
    `context.Canceled`）；
  - 失败探针配合较短 `timeout` 时返回 `ErrNotReady`（测试验证两者都会报错，
    具体错误取决于是否是 ctx 先行结束）；
  - `timeout <= 0` 时若首次 `Check` 不就绪，`deadline` 已过期，会直接返回
    `ErrNotReady` 而不再等待；
  - 单次 `Check` 受 `ctx` 和 `probeTimeout` 双重约束，整体等待时间可能因探针
    超时略超过传入 `timeout`（直到本轮 Check 返回，但受 `ctx` 取消限制）。

## gRPC Health 适配（`internal/server/grpc_health.go`）

`newGRPCHealthServer(checker *health.Checker)` 构造 `grpcHealthServer`，嵌入
`healthv1.UnimplementedHealthServer`，内部状态：

- `checker`；
- `probeTimeout`：默认 `grpcHealthProbeTimeout = 2 * time.Second`；
- `mu`、缓存 `cache` + `cachedAt`、共享调用 `inflight *healthCheckCall`。

常量：

| 常量 | 值 | 作用 |
|---|---|---|
| `grpcHealthWatchInterval` | `100ms` | `Watch` 轮询并推送状态的间隔。 |
| `grpcHealthCacheTTL` | `250ms` | `Watch` 复用最近一次真实探针结果的缓存时长。 |
| `grpcHealthProbeTimeout` | `2s` | 共享探针独立上下文的有界超时，与 `health.Checker` 默认值对齐。 |

### status 运行流程

`servingStatus` → `runCheck(ctx)`；`cachedServingStatus` 先查缓存，未命中再
`runCheck(ctx)`。

`runCheck`：

1. `checker == nil`：直接返回 `SERVING`（不探测、不缓存）。
2. 调用方 `ctx.Err() != nil`：直接返回 `NOT_SERVING`，不启动探针（测试验证
   取消的上下文不调用探针）。
3. 加锁：若已有 `inflight` 调用，等待它（singleflight 合并并发 `Check`/`List`
   及未命中缓存的 `Watch`）；否则新建 `healthCheckCall{done: chan}` 作为
   `inflight`，释放锁后 `go s.executeCheck(call)`。
4. 等待通过 `waitHealthCall(ctx, call)`：在 `call.done` 与当前等待者自己的
   `ctx.Done()` 间 `select`；后者先触发时返回 `NOT_SERVING`，不会阻塞该调用方，
   也不影响共享执行。

`executeCheck`：

1. 以 `context.WithTimeout(defaultStreamTracker.shutdownContext(), s.probeTimeout)`
   创建探针上下文：独立于首个调用者 ctx，但随 `ShutdownStreams()` 取消。
2. 调用 `s.checker.Check(probeCtx)`，`ready` 为真则 `SERVING`，否则
   `NOT_SERVING`。
3. 仅在 `probeCtx.Err() != context.Canceled` 时写入缓存（`cache` 与
   `cachedAt=time.Now()`）；即探针自身超时/执行完成（含失败）会缓存，而停机
   `ShutdownStreams()` 导致的 `Canceled` 不会污染缓存（测试
   `shutdown cancels inflight probe without caching` 验证）。
4. 加锁写 `call.status`、清空 `inflight`、关闭 `call.done`。

### RPC 行为

| RPC | 行为 |
|---|---|
| `Check(ctx, req)` | `req.Service != ""` 返回 gRPC `codes.NotFound`（`"unknown service"`）；否则返回 `{Status: servingStatus(ctx)}`，实时走 singleflight（不使用 250ms 缓存）。 |
| `List(ctx, _)` | 返回仅包含空服务名 `""` 的 `Statuses` map，状态来自 `servingStatus(ctx)`（同样 singleflight，不读缓存）。 |
| `Watch(req, stream)` | 通过 `trackStream(stream.Context())` 注册停机可取消上下文，`defer release()`。非空 `service`：立即发送 `SERVICE_UNKNOWN`，若发送失败返回错误，否则转为一个仅等待 ctx 结束的阻塞路径，最终返回 `codes.Canceled`（`"stream has ended"`，测试覆盖发送失败与取消）。空服务：立即使用 `cachedServingStatus(ctx)` 查询并在首次或状态变化时 `stream.Send`；之后每 100ms tick 轮询，状态不变不重复发送。`ctx` 结束（调用方取消或 `ShutdownStreams()`）或发送失败时返回对应错误（取消返回 `Canceled`）。 |

### 缓存与 singleflight 总结

- `Check` / `List`：不做 TTL 缓存，但并发调用会通过 `inflight` 合并到同一次
  `Checker.Check`，因此共享探针同时得到单飞保护（测试验证两个并发 Check 只
  执行一次探针）。
- `Watch`：`cachedServingStatus` 在 `cachedAt` 非零且距今 `< 250ms` 时直接返回
  缓存状态；否则调用 `runCheck` 并在真实完成后刷新缓存。这样每个 Watch 连接
  即使每 100ms 轮询，也不会高频重复执行全部依赖探针；缓存同时缓存
  `SERVING` 与 `NOT_SERVING`（依赖故障返回 `NOT_SERVING` 并写缓存）。
- 首个调用者取消不影响共享探针：`executeCheck` 使用独立的
  `shutdownContext()+probeTimeout`，其他等待者仍可拿到真实结果；取消的首个
  等待者自己得到 `NOT_SERVING` 且此时不会写入缓存，因为探针尚未完成（测试
  `TestGRPCHealthProbeIndependentOfCallerCancel` 验证）。若探针真实完成后结果
  仍会写缓存并返回给其余等待者。
- 取消的 Watch 在等待探针期间返回、且不会发送状态：`cachedServingStatus`
  返回后循环先检查 `ctx.Err()`，非空则直接返回 `Canceled`（测试
  `TestGRPCHealthWatchCanceledDuringProbe` 覆盖）。
- `grpcHealthServer` 对 nil checker 视为 `SERVING`；HTTP 侧 nil Checker 也
  视为 ready，两者一致。

## 项目集成

### 组装（`cmd/kratos-wsx-layout/providers.go`）

`newHealthChecker(d *data.Data)` 注册必选探针 `database`（`d.PingDatabase`），
仅当 `d.Redis() != nil` 时追加 `redis` 探针（`d.PingRedis`）；Wire 将同一个
`*health.Checker` 注入 HTTP 与 gRPC 服务，使两个协议健康状态一致。

### HTTP 服务（`internal/server/http.go`）

`NewHTTPServer` / `NewHTTPServerWithStore` 接收 `healthChecker`（nil 时创建
`health.New()`），注册 `/healthz`、`/readyz`；路由位于 Kratos 中间件外，
`http.Timeout(0)` 关闭服务级超时，业务一元超时由中间件单独施加，不截断
`/readyz`。

### gRPC 服务（`internal/server/grpc.go`、`middleware.go`）

- `NewGRPCServer` / `NewGRPCServerWithStore` 使用 `grpc.CustomHealth()` 关闭
  Kratos 默认健康服务实现，并显式
  `healthv1.RegisterHealthServer(srv.Server, newGRPCHealthServer(healthChecker))`；
- `grpc.Timeout(0)` 关闭传输层默认 1s 全局一元超时；
- `unaryTimeoutMiddleware` 对操作白名单
  `/grpc.health.v1.Health/Check`、`/List`、`/Watch` 跳过业务一元超时，使探针
  使用 `Checker` 自身 2s 超时，不被短业务超时截断（测试
  `TestGRPCServerHealthNotTruncatedByUnaryTimeout` 用 20ms 业务超时验证）；
- 流式 `Watch` 也列入跳过清单并使用统一流拦截器；依赖故障时 Check/List/Watch
  返回 `NOT_SERVING`。

### 停机联动（`internal/server/shutdown.go`、`main.go`）

- `main.go` 的 `kratos.BeforeStop` 调用 `serverpkg.ShutdownStreams()`，后者
  进入停机状态、取消所有已跟踪流（HTTP SSE/WebSocket 与 gRPC Watch）并取消
  `shutdownContext()`；
- `grpcHealthServer` 的共享探针上下文派生自 `shutdownContext()`，停机时在途
  探针被取消、等待者得到 `NOT_SERVING` 且该结果不写入缓存；
- Watch 的 `trackStream` 上下文随之取消并返回 `codes.Canceled`，停机后新
  Watch 也因已取消上下文立即退出。

## 示例

```go
checker := health.New(
    health.Probe{Name: "database", Check: dbPing},
    health.Probe{Name: "redis", Check: redisPing},
)
// 启动前等待依赖就绪（可选）
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
_ = checker.WaitReady(ctx, 10*time.Second)
// HTTP 路由
mux.HandleFunc("/healthz", checker.HTTPHandler(true))
mux.HandleFunc("/readyz", checker.HTTPHandler(false))
// 进程内直接查探针
results, ready := checker.Check(ctx)
_ = results["database"].Status // "ok" / "down"
_ = ready
```

## 限制与注意事项

- `probeTimeout` 是未导出变量，不能为单个探针配置不同超时；全部探针共享默认
  2s 探针超时与整体等待默认值。
- 探针 goroutine 内无 panic 恢复，`Probe.Check` 自身 panic 会导致进程崩溃。
- 探针若忽略 `probeCtx` 永久阻塞，其 goroutine 会滞留；共享 in-flight 只避免
  重复创建 goroutine，无法强制回收。
- `Check` 超时把未完成探针统一记为 `down`、`Error="probe timed out"`，调用方
  无法区分探针自身错误文本与该占位错误，但两者都会使 `ready=false`。
- HTTP `/readyz` 将探针错误文本写入 JSON `error` 字段，需注意是否泄露敏感
  连接信息。
- `WaitReady` 固定 100ms 轮询且忽略 nil 检查器；`timeout <= 0` 时不等待。
- gRPC `Check`/`List` 不读 250ms 缓存，仅 singleflight；`Watch` 才使用缓存，
  同一瞬间两者可能观察到不同状态更新时间。
- gRPC health 仅支持空服务名；非空 service 的 Check/List 返回 `NotFound`，
  Watch 发送 `SERVICE_UNKNOWN` 后保持流并等待取消。
- 每次探针完成都会广播唤醒全部等待者重查状态，适合模板规模，不面向海量探针
  场景。
