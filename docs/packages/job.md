# `internal/job`

## 概述与边界

`internal/job` 基于 `github.com/robfig/cron/v3` 实现定时任务调度器，并将
`Scheduler` 实现为 Kratos `transport.Server`（同时满足 `Start(ctx) error` 与
`Stop(ctx) error`），由应用生命周期管理。除基础 cron 调度外，还整合了：

- 任务级超时（含重试与退避的总预算）、失败重试与指数退避；
- 进程内同名任务互斥与可选分布式锁（支持租约自动续租）；
- 手动 `Trigger` 触发，与定时任务共享锁、超时、重试与停机管理；
- OpenTelemetry Trace 与 Metrics；
- 幂等 `Start` / `Stop`、重复 `Stop` 共享停止过程、停机超时取消在途任务并
  解除 `Start` 阻塞。

边界：

- 本包不提供任务持久化、执行记录存储或跨进程队列；定时表达式与任务函数都在
  进程内注册。
- 本包只提供通用调度器；Todo 示例任务注册位于 `cmd/kratos-wsx-layout/jobs.go`，
  不进入 `internal/job`。
- 分布式锁由 `internal/pkg/lock` 提供；调度器只负责在每次尝试执行时调用
  `lock.WithLock`。

## 配置表

### `SchedulerOptions`

| 字段 | 默认值 / 行为 | 说明 |
|---|---|---|
| `Location` | `nil` 时使用 robfig/cron 默认时区（进程 `time.Local`） | 解析 cron 表达式使用的时区；`cmd/kratos-wsx-layout` 通过 `time.LoadLocation` 加载 `cron.location`。 |
| `Seconds` | `false` | 为 `true` 时解析器支持表达式开头的秒字段（六字段）；为 `false` 时仅标准五字段。 |
| `Logger` | `slog.Default()` | 调度器与任务日志；cron 内部 `Info` 映射为 Debug，`Error` 映射到 Error。 |
| `Locker` | `nil` | 非空时每次执行尝试前获取分布式锁；无论是否配置，进程内同名任务互斥始终启用。 |
| `LockTTL` | `0`，最终回退 `30s` | 分布式锁默认租期；任务级 `JobOptions.LockTTL` 优先。 |
| `DefaultTimeout` | `0`（不设超时） | 任务默认总超时；仅当任务 `Timeout <= 0` 时使用；最终 `timeout <= 0` 时不为任务创建超时上下文。 |
| `DefaultRetries` | `0` | 默认首次失败后的重试次数。 |
| `DefaultRetryBackoff` | `0`，最终回退 `100ms` | 重试退避基数。 |
| `TracerProvider` | `noop.NewTracerProvider()` | 用于创建名为 `kratos-layout/job` 的 Tracer。 |
| `MeterProvider` | `noop.NewMeterProvider()` | 用于创建名为 `kratos-layout/job` 的 Meter。 |

### `JobOptions`（`AddJobWithOptions`）

| 字段 | 默认值 / 回退顺序 | 说明 |
|---|---|---|
| `Timeout` | `<=0` → `SchedulerOptions.DefaultTimeout` | 单次触发总时长，覆盖所有尝试与退避等待。 |
| `Retries` | `<=0` → `SchedulerOptions.DefaultRetries` | 首次尝试失败后的重试次数；总尝试次数为 `Retries + 1`。 |
| `RetryBackoff` | `<=0` → `DefaultRetryBackoff` → `100ms` | 首次重试前等待时长，第 n 次重试等待 `backoff << (n-1)`（1x、2x、4x…）。 |
| `LockKey` | 空 → `"job:" + name` | 分布式锁 key。 |
| `LockTTL` | `<=0` → `SchedulerOptions.LockTTL` → `30s` | 每次尝试获取锁时的租期；持有锁执行期间自动续租。 |

### 配置映射（`cmd/kratos-wsx-layout/providers.go`）

`newScheduler` 将 `conf.Cron` 与 `conf.Jobs` 映射为 `SchedulerOptions`：

- `jobs.timeout` → `DefaultTimeout`
- `jobs.max_retries` → `DefaultRetries`
- `jobs.retry_backoff` → `DefaultRetryBackoff`
- `jobs.lock_ttl` → `LockTTL`
- `jobs.leader_lock_enabled` 为真时注入 `lock.Locker`（内存或 Redis，由
  `lock.kind` 选择）
- `cron.location` 非空时 `time.LoadLocation` 后设置 `Location`
- `cron.enabled` 为真时由组合根调用 `registerTodoJobs`，否则不注册任何任务
- `TracerProvider` / `MeterProvider` 来自应用 Telemetry

默认示例配置：`cron.enabled: true`、`cron.location: Asia/Shanghai`、
`jobs.leader_lock_enabled: true`、`jobs.lock_ttl: 55s`、`jobs.timeout: 30s`、
`jobs.max_retries: 2`、`jobs.retry_backoff: 0.1s`。启动校验要求 leader lock
启用时 `lock_ttl > 0`、`timeout > 0`、`max_retries >= 0`。

## 核心 API

| API | 说明 |
|---|---|
| `NewScheduler(opts SchedulerOptions) (*Scheduler, error)` | 构建底层 `robfig/cron.Cron`：安装日志适配器、`Recover` 链、自定义解析器、可选时区；初始化 Trace/Metrics 与内部状态。 |
| `AddJob(name, spec string, job JobFunc) error` | 以默认 `JobOptions{}` 调用 `AddJobWithOptions`。 |
| `AddJobWithOptions(name, spec string, job JobFunc, opts JobOptions) error` | 校验任务非空、名称非空、名称未重复，构造包装函数并注册到 cron；若 `cron.AddJob` 解析/注册失败，会回滚 `jobs` 映射并返回错误。 |
| `Trigger(ctx context.Context, name string) error` | 手动触发已注册任务；执行同一包装逻辑，并在 `triggers` 表中跟踪取消函数，受 `Stop` 超时/取消管理。`ctx == nil` 时归一化为 `context.Background()`。 |
| `Names() []string` | 返回已注册任务名称切片（map 遍历顺序，不保证有序）。 |
| `Start(ctx context.Context) error` | 启动 cron 并阻塞直到 `Stop` 或 `Start` 的 `ctx` 结束；等待在途任务收尾后返回 `nil`。 |
| `Stop(ctx context.Context) error` | 停止调度新任务并等待在途 cron 任务与 Trigger 完成；超时/取消时取消在途任务并返回 `ctx.Err()`。重复调用安全。 |

错误要点：

- 未注册任务名触发返回 `cron: job %q not found`；`AddJob` 对空任务、空名称、
  重复名称、非法表达式返回错误。
- 任务最终失败返回最后一次尝试的错误（可 `errors.Is` 匹配任务原始错误或
  `context.DeadlineExceeded` / `context.Canceled`）。
- 锁后端错误（非 `lock.ErrNotAcquired`、非尝试失败、非当前上下文超时）
  直接返回该错误，且不进入重试。
- `Trigger` 中任务 panic 会被恢复并返回 `cron: job %q panicked: %v` 错误；
  定时任务由 cron 链路的 `Recover` 兜底记录日志。

## cron 解析限制

`NewScheduler` 创建解析器时未加入 `robfigcron.Descriptor`，因此：

- 拒绝 `@every 1s`、`@daily`、`@hourly` 等描述符语法；`AddJob` 会返回解析
  错误（测试覆盖）。
- 标准格式为五字段：`分 时 日 月 周`（`Minute | Hour | Dom | Month | Dow`）。
- 只有显式设置 `SchedulerOptions.Seconds=true` 时才附加
  `robfigcron.Second`，接受六字段（`秒 分 时 日 月 周`）。默认不启用秒字段。
- 解析失败在 `AddJobWithOptions` 中返回，且不会保留已写入 `jobs` 的半成品。

## 执行语义

### 包装流程

每个任务在注册时由 `wrapJob` 生成包装函数（闭包持有每任务独立的
`localMu sync.Mutex`，确保在注册阶段解析并固定超时/重试/退避/锁配置）：

1. 创建内部 Span：名称 `"job.run " + name`，类型 Internal，属性
   `job.name=<name>`，`defer span.End()`。
2. 尝试 `localMu.TryLock()`；若任务已在进程中执行，记录 Debug 日志
   `cron job skipped: already running`，增加 `jobs_runs_total{status="skipped"}`
   并返回 `nil`。该互斥对定时触发和 `Trigger` 共用。
3. 持有本地互斥后，按任务超时创建 `context.WithTimeout(ctx, timeout)`（仅当
   `timeout > 0`），作为整个触发（含全部重试与退避）的 `deadlineCtx`。
4. 循环尝试 `attempts = retries + 1` 次：
   - 第 `attempt > 0` 次前等待 `backoff << (attempt - 1)`；等待使用
     `time.NewTimer`，同时 `select` `deadlineCtx.Done()`，超时则停止计时并跳转
     失败收尾；每次尝试前还检查 `deadlineCtx.Err()`，若已取消/超时直接收尾。
   - 配置了 `Locker` 时，调用
     `lock.WithLock(deadlineCtx, locker, lockKey, lockTTL, fn)` 执行任务：
     - 任务错误被包装为 `fmt.Errorf("%w: %w", errAttemptFailed, jobErr)`，
       以便与锁错误区分；
     - `lock.ErrNotAcquired`：说明其他实例/进程已持锁，记录 Debug 日志
       `cron job skipped: lock not acquired`，增加 `status="skipped"` 指标并
       返回 `nil`（不重试、不算失败）；
     - `errors.Is(lockErr, errAttemptFailed)` 时还原为原始任务错误参与重试；
     - 若 `deadlineCtx.Err()` 非空且 `lockErr` 匹配该上下文错误，视为总超时/
       取消，跳转失败收尾；
     - 其他锁错误：记录 span 错误与 Error 状态、`status="lock_error"` 指标、
       Error 日志，并立即返回该锁错误。
   - 未配置 `Locker` 时直接执行 `job(deadlineCtx)`。
   - 成功：记录耗时直方图 `jobs_duration_seconds`，增加
     `status="success"` 计数，Debug 日志 `cron job finished`（含 latency），
     返回 `nil`。
   - 失败：保存 `lastErr`，记录 Warn 日志 `cron job attempt failed`（含
     attempt 序号与错误），继续下一次尝试。
5. 失败收尾（`done`）：记录 span 错误与 Error 状态，记录耗时直方图，增加
   `status="error"`，Error 日志 `cron job failed`，返回 `lastErr`。

### 进程内互斥

- 每任务独立 `sync.Mutex` 以 `TryLock` 非阻塞获取；重叠执行（cron 与 cron、
  cron 与 Trigger、Trigger 与 Trigger）会被跳过而非排队等待，返回 `nil`。
- 本地互斥覆盖整个包装函数，包括重试退避阶段；即使未配置 `Locker`，重叠也会
  被跳过。
- 成功获取后通过 `defer localMu.Unlock()` 释放，正常返回与 panic 展开都会
  释放。

### 分布式锁与续租

- 仅在配置 `SchedulerOptions.Locker` 时启用；每次尝试单独调用一次
  `lock.WithLock`，因此**退避等待期间不持有分布式锁**（测试验证其他调用方可在
  退避期间获取同一 key）。
- `lock.WithLock` 对实现 `lock.LeaseLocker` 的锁（如 `MemoryLocker`、
  `RedisLocker`）使用 `AcquireLease`，并在持有期间按 `ttl/3` 周期自动续租；
  续租失败会取消传给任务的上下文并停止续租，释放锁时用不随父 ctx 取消的
  `context.WithoutCancel` 避免取消状态下无法释放。
- 未实现 `LeaseLocker` 的普通 `Locker` 只做一次性获取与释放，无自动续租。
- 任务返回错误时 `WithLock` 优先返回任务错误；任务 panic 时 `WithLock` 的
  `defer` 仍会释放锁并停止续租（测试验证 panic 后锁可再次获取）。
- `LockKey` 默认 `job:<name>`；多实例同名任务使用同一 key 时，未抢到锁的实例
  跳过本次触发，不报错。

### 超时、重试与退避

- `Timeout` 是**总预算**：在创建 `deadlineCtx` 时一次性设定，覆盖所有尝试与
  退避等待，不会因重试重置（测试验证 `Timeout=40ms, Retries=2` 时只执行一次
  即因 `DeadlineExceeded` 结束）。
- 后续尝试使用剩余预算：第一次尝试耗掉的时间会从后续重试的可用时间中扣除。
- 退避为指数增长：`RetryBackoff`、`2*RetryBackoff`、`4*RetryBackoff`…；退避
  等待中 `deadlineCtx` 到期会立即结束并返回超时/取消错误。
- 超时或父上下文取消时，任务的 `ctx` 会同步取消；仅在任务响应上下文时能及时
  被终止。
- 重试只发生在任务返回错误（或带锁场景下的任务错误）时；`lock.ErrNotAcquired`
  跳过与锁后端错误不重试。

### `Trigger` 手动触发与在途跟踪

- `Trigger` 从 `jobs` 读取包装函数（找不到返回 not found 错误），`nil ctx`
  转为 `context.Background()`，基于调用方 `ctx` 派生可取消的 `triggerCtx`。
- 每次 Trigger 分配自增 id，并将 `cancel` 存入 `triggers map[uint64]context.CancelFunc`；
  `defer` 中调用 `cancel()`、从 map 删除并广播 `notify`，同时 recover 任务
  panic 转为错误返回。
- `Trigger` 可在 `Start` 之前调用，不需要 cron 已启动；其执行同样使用任务的
  本地互斥、锁、超时与重试。
- 在途 Trigger 会被 `Stop` 等待；`Stop` 超时/取消时 `cancelRunning()` 会取消
  所有 `triggers`，且删除 Trigger 时会广播唤醒等待中的 `Stop`/`Start`。
- `Trigger` 返回任务包装函数的错误：跳过重叠或未抢到锁时返回 `nil`；最终失败
  返回最后错误；超时/取消返回相应上下文错误或任务错误中最后一次记录者。

### `Start` / `Stop` 幂等与停机取消语义

内部以 `lifecycle` 结构保存一次 Start/Stop 生命周期的：

- `ctx`/`cancel`：`newLifecycle(ctx)` 基于传入 `ctx` 派生的任务运行上下文
  `s.ctx`；
- `stopCh`（`closeStop sync.Once` 通知 `Start` 唤醒）；
- `stopOnce` + `cronStopCtx`：保证重复 `Stop` 共享同一次 `cron.Stop()`；
- `forceStop`（`forceOnce`）：强制解除 `Start` 等待；
- `active` 标记生命周期是否处于活动状态。

`Start(ctx)`：

- `ctx == nil` 归一化为 `context.Background()`。
- 在互斥锁下判断 `first := !life.active`；若是首个启动者，创建新
  `lifecycle(ctx)`，置 `active=true`，更新 `s.ctx` 与 `s.life`；后续并发的
  `Start` 复用同一 lifecycle，不会重复启动 cron（幂等，测试验证两个并发
  `Start` 都被同一次 `Stop` 解除）。
- 仅首个启动者调用 `s.cron.Start()` 并记录 `cron scheduler started` 日志
  （含 entries 数量）。
- 阻塞等待 `ctx.Done()` 或 `life.stopCh`：
  - `ctx` 结束：调用 `stopCronFor(life)` 停止新调度；父 ctx 的取消会通过派生的
    `life.ctx` 传播到由 cron 启动的在途任务上下文。若错误为
    `context.DeadlineExceeded`，额外调用 `cancelRunning()`（取消运行上下文与
    在途 Trigger）；普通 `context.Canceled` 不会自动取消使用自身 ctx 的
    `Trigger`，会等待其完成。
  - `Stop` 信号：进入等待收尾。
- 调用 `waitStopped(life)`：等待 `cron.Stop()` 返回的 `stopCtx` 完成且
  `len(triggers)==0`；若收到 `life.forceStop`（由 `cancelRunning` 触发）则提前
  返回，避免忽略 ctx 的在途任务永久阻塞 `Start`（测试覆盖 hung trigger）。
- `markStopped(life)` 将 `life.active=false`，`defer life.cancel()` 结束本次
  运行上下文；`Start` 最终返回 `nil`（即使设置过 context deadline）。

`Stop(ctx)`：

- `ctx == nil` 归一化为 `context.Background()`。
- 读取当前 `life`，通过 `stopCronFor(life)` 获取/触发一次 `cron.Stop()`，
  并 `life.signalStop()` 关闭 `stopCh` 唤醒 `Start`。
- 循环检查：
  - 若 `ctx.Err() != nil`：`markStopped`、`cancelRunning()`、返回 `ctx.Err()`。
  - 当 cron 停止完成且没有在途 Trigger 时：`markStopped`，记录
    `cron scheduler stopped`，返回 `nil`。
  - 否则通过 `notify` 通道、`ctx.Done()` 与 `stopCtx.Done()`（cron 停止完成）
    等待状态变化；Trigger 完成或新增时 `broadcastLocked` 会关闭旧通道并换新
    通道唤醒循环。
- 重复调用安全：`stopOnce` 保证 `cron.Stop()` 只执行一次，各次调用共享同一
  `stopCtx`；测试覆盖并发两次 `Stop` 均成功返回。
- 未 `Start` 时调用 `Stop` 也可返回 `nil`；若传入已取消的 ctx 则立即返回
  `ctx.Err()`（测试覆盖）。
- `cancelRunning()`：加锁收集所有 Trigger 的 cancel，然后调用
  `life.cancel()`（取消 cron 任务的共享上下文）、`life.force()`（解除
  `Start` 等待）并逐个取消 Trigger。对不响应 ctx 的 Trigger，`Trigger` 函数
  本身会运行到返回，但 `Start` 已被强制解除；后续 `Stop` 仍会等待 Trigger
  清理完成或再次超时。
- 再次 `Start` 会在 `active=false` 后创建新的 lifecycle 与运行上下文，支持
  停机后重启（测试覆盖 Restart）。

## Trace 与 Metrics

- Tracer/Meter 名称均为 `kratos-layout/job`。
- Span：每次包装执行（含被跳过的重叠/锁跳过）创建 `"job.run <name>"` 内部
  Span，带 `job.name` 属性；最终失败与锁错误调用 `RecordError` 并设置
  `codes.Error`；成功/跳过的 Span 正常结束。
- Counter：`jobs_runs_total`（单位 `{run}`），属性 `job` 与 `status`：
  - `success`：任务成功；
  - `error`：重试耗尽、总超时/取消结束；
  - `skipped`：本地互斥重叠或分布式锁未获取；
  - `lock_error`：锁后端/续租等非跳过类错误。
- Histogram：`jobs_duration_seconds`（单位 `s`），属性 `job`；在成功与最终失败
  收尾时记录从获取本地互斥后开始计算的耗时（跳过与锁错误提前返回路径不记录）。
- 日志：尝试失败为 Warn（含 attempt），最终失败与锁失败为 Error，成功与跳过
  为 Debug；`slogAdapter` 将 cron 自身 Info 降为 Debug、Error 转结构化 Error
  日志。
- 注意：定时任务函数 panic 由 cron 链路的 `Recover` 捕获并记录日志，包装函数
  中不会继续走到 success/error 指标收尾；但 `defer` 仍会释放本地互斥、
  `WithLock` 释放锁、Span 结束。

## 示例：Todo 快照任务（cmd 组合根）

`cmd/kratos-wsx-layout/jobs.go` 中：

```go
const todoSnapshotSpec = "* * * * *"

func registerTodoJobs(s *job.Scheduler, uc *biz.TodoUsecase, p *pool.Pool, logger *slog.Logger) error {
    return s.AddJob("todo-snapshot", todoSnapshotSpec, func(ctx context.Context) error {
        // 通过有界线程池阻塞执行，任务错误会返回给调度器用于重试与指标。
        return p.Run(ctx, func(ctx context.Context) error {
            todos, err := uc.ListTodos(ctx, biz.ListLimit(100))
            if err != nil {
                logger.ErrorContext(ctx, "todo snapshot failed", slog.Any("error", err))
                return err
            }
            logger.InfoContext(ctx, "todo snapshot", slog.Int("active", len(todos)))
            return nil
        })
    })
}
```

使用注意事项：

- 注册名为 `todo-snapshot`，表达式 `* * * * *`（每分钟一次，需五字段解析，
  不依赖 `Seconds`）。
- 通过 `*pool.Pool` 的 `Run` 阻塞执行，使并发受池容量限制；池内等待/执行会
  响应调度器传入的 `ctx`（超时、总预算与停机取消）。
- 快照任务返回错误会触发调度器重试、最终错误日志与 metrics 统计；`todo`
  列表查询错误不会被吞掉。
- 该函数只注册不启动；`cmd/kratos-wsx-layout/providers.go` 仅在 `cron.enabled=true` 时
  调用，并由 Wire 清理 `pool` 的 `ReleaseTimeout(5s)` 与 Kratos 应用管理
  `Scheduler` 的 `Start`/`Stop`。
- `registerTodoJobs` 只做注册，不校验 `p` / `uc` / `logger` 是否为 `nil`，调用方
  需保证注入完整。

## 限制与注意事项

- 任务只能通过 `AddJob*` 追加，无移除/暂停/更新 API，重复名称报错；时区为
  调度器级全局配置，不支持单任务独立时区。
- 本地互斥是“跳过”而非排队；重叠触发静默返回 `nil`，需通过 Debug 日志与
  `skipped` 指标观测。
- `DefaultTimeout <= 0` 且任务 `Timeout <= 0` 时不设超时；任务可能无限运行，
  只能依赖停机或外部取消。
- 重试依赖任务返回错误；忽略 `ctx` 的任务在超时/停机时不会被强行终止，
  可能延迟 `Stop` 完成（超时后 `Stop` 返回错误，但后台函数仍会运行到返回）。
- 锁错误会直接返回而不重试；若分布式锁后端短暂故障，本次触发即失败。
- 定时任务 panic 只记录 cron Recover 日志，不进入常规 error 指标与失败重试
  路径；手动 `Trigger` 会将 panic 转为错误返回。
- `Names()` 顺序不固定，展示或断言时不要依赖顺序。
