# `internal/pkg/pool`

## 概述与边界

`pool` 对 `github.com/panjf2000/ants/v2` worker 池做了一层轻量封装，提供：

- 带容量上限的准入控制与可被 `context` 取消的阻塞等待；
- 任务 panic 恢复与结构化日志；
- `Submit`（无返回值）、`SubmitContext`（任务接收上下文）、`Run`（阻塞等待
  结果与错误）三种提交方式；
- 运行时调容（`Tune`）与优雅关闭（`Release` / `ReleaseTimeout`）。

边界说明：

- 该包只负责任务并发调度，不感知业务领域模型，也不做任务去重、重试或队列
  持久化。
- 底层 ants 池始终以 `ants.WithNonblocking(true)` 创建，容量判断与阻塞等待
  完全由 `Pool` 自身的 `active` / `waiting` 计数和广播通道实现，避免卡在
  ants 自身不可取消的 `Submit` 阻塞路径上。
- 不提供任务优先级、公平队列或任务返回值通道（`Run` 只返回单个任务的错误）。

## 配置表：`Options`

| 字段 | 类型 | 默认值 / 取值 | 说明 |
|---|---|---|---|
| `Size` | `int` | `0` 表示 `4 * runtime.GOMAXPROCS(0)`；正数为容量上限；`-1` 为不限制；小于 `-1` 返回 `ErrInvalidSize` | 透传给 ants 的池容量。`-1` 时 `Cap()` 返回 `-1`。 |
| `PreAlloc` | `bool` | `false` | 启动时预分配 worker。与 `Size=-1` 同时开启时 ants 会返回错误（测试覆盖）。 |
| `Nonblocking` | `bool` | `false` | 为 `true` 时，池满立即返回 `ants.ErrPoolOverload`，不进入等待。 |
| `MaxBlockingTasks` | `int` | `0` 表示不限制 | 限制同时阻塞等待可用名额的调用方数量；超过时新调用方立即得到 `ants.ErrPoolOverload`。 |
| `Expiry` | `time.Duration` | `0`（不传给 ants） | `> 0` 时调用 `ants.WithExpiryDuration`，控制空闲 worker 回收前的保留时长。 |
| `Logger` | `*slog.Logger` | `slog.Default()` | 接收 ants panic 与 `Run` 任务 panic 日志；日志包含 panic 值与堆栈。 |

`New` 会把 `ants.WithNonblocking(true)` 与 panic handler 固定传入底层池；
`Logger` 为空时回退到 `slog.Default()`。`New` 返回 ants 创建失败的错误（例如
`Size=-1` 与 `PreAlloc=true` 组合）。

## 核心 API

| API | 签名 | 作用 |
|---|---|---|
| `New` | `func New(opts Options) (*Pool, error)` | 创建池并初始化通知通道，内部使用固定行为 `ants.NewPool`。 |
| `Submit` | `func (p *Pool) Submit(task func()) error` | 提交无参数任务；使用 `context.Background()`，因此不受调用方取消影响，但会受 `Nonblocking` / `MaxBlockingTasks` 约束。 |
| `SubmitContext` | `func (p *Pool) SubmitContext(ctx context.Context, task func(context.Context)) error` | 任务接收提交时的 `ctx`；等待期与执行前均响应取消。 |
| `Run` | `func (p *Pool) Run(ctx context.Context, task func(context.Context) error) error` | 在池中执行并阻塞等待结果；返回任务错误、panic 包装错误或 `ctx.Err()`。 |
| `Running` | `func (p *Pool) Running() int` | 透传 ants 当前正在运行的 worker 数。 |
| `Waiting` | `func (p *Pool) Waiting() int` | 返回正在 `acquire` 中等待名额的调用方数量（受内部互斥锁保护）。 |
| `Cap` | `func (p *Pool) Cap() int` | 返回当前容量；无界池返回 `-1`。 |
| `IsClosed` | `func (p *Pool) IsClosed() bool` | 透传 ants 是否已释放。 |
| `Tune` | `func (p *Pool) Tune(size int)` | 运行时调整底层池容量，并广播唤醒等待者重新检查容量。 |
| `Release` | `func (p *Pool) Release()` | 立即关闭池，不等待运行中任务；同时广播通知等待者退出。 |
| `ReleaseTimeout` | `func (p *Pool) ReleaseTimeout(timeout time.Duration) error` | 关闭池并最多等待 `timeout` 让运行中任务结束；返回底层释放错误；同样广播通知等待者。 |

包级错误：

- `ErrNilTask`：`Submit`、`SubmitContext`、`Run` 收到 `nil` 任务。
- `ErrTaskPanicked`：`Run` 中任务 panic，错误形如
  `fmt.Errorf("%w: %v", ErrTaskPanicked, r)`，可用 `errors.Is` 匹配。
- `ErrInvalidSize`：`Options.Size < -1`。
- 其余返回底层错误：`ants.ErrPoolOverload`（过载/等待上限/非阻塞）、
  `ants.ErrPoolClosed`（池已释放）、提交过程中的驱动错误以及 `context` 错误。

## 并发、取消与生命周期语义

### `Submit` 与 `SubmitContext`

- `Submit(nil)` / `SubmitContext(ctx, nil)` 直接返回 `ErrNilTask`。
- `Submit` 使用 `context.Background()`；池满且未启用非阻塞时，会一直阻塞直到
  有名额释放或池被释放。
- `SubmitContext` 对 `nil ctx` 归一化为 `context.Background()`。
- 提交前 `ctx` 已取消（`ctx.Err() != nil`）时立即返回该错误，任务不会入队。
- 入队等待名额期间 `ctx` 取消时，等待者从 `acquire` 返回 `ctx.Err()`，任务
  不会执行。
- 已通过准入但尚未开始执行时，若 `ctx` 在任务开始前取消，包装后的任务会检测
  `ctx.Err()`，记录 `task skipped: context done` 警告日志并直接返回；对应
  槽位仍由 `defer releaseSlot()` 归还，不会泄漏。
- 任务本身产生的错误无法通过 `SubmitContext` 返回，只能由任务自行记录。

### `Run`

- `task == nil` 返回 `ErrNilTask`；`ctx == nil` 归一化为 `context.Background()`；
  提交前已取消直接返回 `ctx.Err()`。
- 准入/等待失败（过载、等待上限、池关闭、状态竞争期间上下文取消）直接返回
  对应错误。
- 任务在池中执行，通过容量为 1 的 `results` channel 回传单个错误。调用方在
  `select` 中同时等待 `results` 与 `ctx.Done()`：
  - 若任务先完成，返回任务错误（成功为 `nil`）。
  - 若执行期间 `ctx` 取消，立即返回 `ctx.Err()`；任务 goroutine 仍会运行到
    返回，其错误写入缓冲 channel 后丢弃，不会因无人接收而泄漏。
- 任务开始前 `ctx` 已取消时，包装函数向 `results` 发送 `ctx.Err()` 并跳过
  任务，不执行 `task`。
- `Run` 在执行任务时用 `p.runTask` 包裹：
  - 捕获 panic，记录 `worker pool panic recovered`（`ErrorContext`，含 panic
    值与 `debug.Stack()`），返回包装了 `ErrTaskPanicked` 的错误；
  - 未 panic 时返回 `task(ctx)` 的原始错误，不改写、不丢弃。

### 容量等待与不泄漏保证

`acquire(ctx, nonblocking)` 的核心循环：

1. 加锁，若 `p.pool.IsClosed()` 返回 `ants.ErrPoolClosed`。
2. 读取 `capacity := p.pool.Cap()`；无界池（`capacity < 0`）或
   `p.active < capacity` 时递增 `p.active` 并成功返回。
3. 检查 `ctx.Err()`，再检查 `nonblocking`，再检查
   `MaxBlockingTasks > 0 && waiting >= MaxBlockingTasks`（后两者返回
   `ants.ErrPoolOverload`）。
4. 递增 `p.waiting`，捕获当前 `notify` 通道，解锁后在
   `ctx.Done()` 与 `<-notify` 间 `select`；醒来后递减 `waiting` 并重新循环
   检查容量/取消/关闭状态。

槽位释放与广播：

- 每个成功入队的任务包装为：`defer p.releaseSlot(); task()`。
- `releaseSlot` 在锁内递减 `active`，关闭旧 `notify` 并替换为新通道，从而广播
  唤醒所有等待者重新竞争（新等待者使用新通道，不会错过后续通知）。
- `Tune`、`Release`、`ReleaseTimeout` 也会广播，确保容量变化或关闭能唤醒等待
  者，后者在下一轮循环中看到 `IsClosed` 或取消状态。
- 准入成功后调用底层提交时，由于 ants 池也使用非阻塞模式，存在“外层槽位已
  释放、ants worker 尚未完全归还”导致的瞬态 `ErrPoolOverload`。`submit` 对此
  在 100ms 窗口内反复重试（`runtime.Gosched()`），每次重试前检查 `ctx.Err()`；
  若持续过载、上下文取消或返回非过载错误，则调用 `releaseSlot()` 归还外层
  名额后再返回错误（对应测试验证取消/失败后槽位可继续使用）。
- 队列中任务开始前被取消时，包装任务仍会运行一次以执行 `defer releaseSlot()`
  并直接跳过业务逻辑，因此外层 `active` 计数最终一定归零。

### Panic 恢复

- `Submit` / `SubmitContext` 提交的任务未在包装层 recover，panic 由 ants 的
  panic handler 捕获：记录 `worker pool panic recovered` 错误日志（含堆栈）；
  任务包装的 `defer releaseSlot()` 仍会执行，槽位不会泄漏。
- `Run` 在 `runTask` 中额外 recover，除日志外还把 panic 转为返回错误
  `ErrTaskPanicked`（供调用方感知）。
- 如果任务在 `releaseSlot` 之后或包装之外出现 panic（例如自定义提交接缝），
  以 ants 层处理为准。

## 示例

```go
p, err := pool.New(pool.Options{
    Size:             100,
    PreAlloc:         false,
    Nonblocking:      false,
    MaxBlockingTasks: 0,
    Expiry:           time.Minute,
    Logger:           logger,
})
if err != nil {
    return err
}
defer p.ReleaseTimeout(5 * time.Second)

// 异步提交，等待期间可被取消
if err := p.SubmitContext(ctx, func(ctx context.Context) {
    // 使用 ctx
}); err != nil {
    // 可能是 ErrNilTask、ants.ErrPoolOverload、ants.ErrPoolClosed 或 ctx.Err()
}

// 同步执行并拿回错误（含 panic -> ErrTaskPanicked）
err = p.Run(ctx, func(ctx context.Context) error {
    return doWork(ctx)
})
if errors.Is(err, pool.ErrTaskPanicked) {
    // 任务 panic 已恢复并记录日志
}

// 运行期观测与调容
_ = p.Running()
_ = p.Waiting()
_ = p.Cap()
p.Tune(200)
```

## 项目集成

### `cmd/kratos-wsx-layout/providers.go` 中的创建与清理

`newTaskPool(c *conf.Pool, logger *slog.Logger)` 从配置构造池：

- `Size`、`PreAlloc`、`Nonblocking`、`MaxBlockingTasks` 分别映射
  `conf.Pool` 同名配置；`Logger` 注入服务共享日志器。
- `Expiry` 未从当前 `conf.Pool` 映射（保持默认 0）。
- Wire 注入的清理函数调用 `p.ReleaseTimeout(5 * time.Second)`；若返回错误
  （例如超时后仍有任务未结束），记录 `task pool shutdown incomplete` 警告。

对应 `configs/config.yaml` 默认示例：`pool.size: 100`、`pre_alloc: false`、
`nonblocking: false`、`max_blocking_tasks: 0`。启动校验
（`internal/conf/validate.go`）会拒绝 `size < -1` 以及 `size=-1` 与
`pre_alloc=true` 的组合。

### `cmd/kratos-wsx-layout/jobs.go` 中的任务池用法

`registerTodoJobs` 注册每分钟执行的 `todo-snapshot` 任务；任务体内通过
`p.Run(ctx, func(ctx context.Context) error { ... })` 把实际快照工作放入有界
线程池阻塞执行：

- `p.Run` 会继承调度器传入的 `ctx`（受任务超时、重试总预算与停机取消影响），
  因此池内等待/执行也会响应调度器的取消。
- 任务内调用 `uc.ListTodos(ctx, biz.ListLimit(100))`；失败时记录
  `todo snapshot failed` 错误日志并返回错误，交由调度器重试与指标统计。
- 成功时记录 `todo snapshot` 信息日志并返回 `nil`。
- `registerTodoJobs` 本身只做注册，不校验 `p` / `uc` 是否为 `nil`；运行时
  若任务被触发而依赖为空会发生空指针访问，调用方需保证注入完整。

## 限制与注意事项

- 阻塞模式下等待名额的调用方会占用一个 goroutine，需要用
  `MaxBlockingTasks` 或 `Nonblocking` 防雪崩。
- `SubmitContext` 不返回任务错误；需要错误语义时必须使用 `Run`。
- `Run` 在 `ctx` 取消后立即返回，但已在执行且忽略 `ctx` 的任务不会因此停止；
  槽位会在它真正返回后才释放，`ReleaseTimeout` 也可能因它而超时。
- `Expiry` 目前未接入 `conf.Pool`；需要空闲回收时只能在 Go 代码中直接调用
  `pool.New` 配置。
- `Release` / `ReleaseTimeout` 之后再次提交会在 `acquire` 中返回
  `ants.ErrPoolClosed`（测试验证 `Submit`/`Run` 均失败）。
- 内部依赖 `Cap()` 反映当前容量；`Tune` 调整缩小容量时已有 `active` 可能暂时
  大于新容量，需等待任务自然完成释放后才会重新接受新任务。
