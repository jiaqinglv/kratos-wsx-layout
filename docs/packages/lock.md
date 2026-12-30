# `internal/pkg/lock`

## 概述

`internal/pkg/lock` 提供与实现解耦的分布式锁抽象，以及内存/Redis 两种实现：

- `Locker`：最小获取接口，返回一次性释放函数。
- `LeaseLocker`：可选扩展接口，返回带 token 的可续租租约 `Lease`。
- `MemoryLocker`：进程内锁，适合单实例与测试。
- `RedisLocker`：基于 Redis `SET NX` 与 Lua 脚本的锁，支持 token 校验的释放与续租。
- `WithLock`：便捷执行器，自动获取/释放锁；对 `LeaseLocker` 自动续租，续租失败
  时取消回调上下文。

所有 token 均通过 `internal/pkg/idgen` 的 UUIDv7 生成；生成失败或得到空 token 时
拒绝获取锁并返回 `ErrTokenGeneration`，避免多个租约共享空 token 导致旧租约误删
新锁。

## 配置

### 默认值

- 默认 TTL：`30 * time.Second`。`Acquire`、`AcquireLease` 与 `WithLock` 对
  `ttl <= 0` 统一归一化为 30s。
- Redis 锁 key 前缀固定为 `"lock:"`，实际 key 为 `lock:<key>`，当前没有配置项
  可修改前缀。
- 续租间隔为 `ttl / 3`；若计算结果 `<= 0`（例如纳秒级 TTL），间隔退化为
  `time.Nanosecond`，避免定时器异常。
- 配置位于 `lock.kind`（`memory`/`redis`）与 `lock.ttl`（默认 `30s`），
  `cmd/kratos-wsx-layout` 通过 `conf.Lock` 与 `newLocker` 选择实现并注入
  `SchedulerOptions`/`JobOptions`；锁 key 前缀等细节由实现固定。

### 错误值

| 错误 | 含义 |
|---|---|
| `ErrNotAcquired` | `WithLock` 尝试获取锁但锁已被占用（`Acquire`/`AcquireLease` 返回 `ok=false, err=nil`） |
| `ErrLockLost` | `Lease.Renew` 时租约已过期或被其他 token 替换 |
| `ErrTokenGeneration` | 无法生成非空唯一 token，拒绝获取锁；底层错误通过 `%w` 包装保留 |

`Release` 在租约已丢失时是幂等的安全操作：不删除他人持有的锁，并返回 `nil`；
Redis 网络/执行错误仍会返回。

## API

```go
type ReleaseFunc func(context.Context) error

type Lease interface {
	Renew(ctx context.Context) error
	Release(ctx context.Context) error
}

type Locker interface {
	Acquire(ctx context.Context, key string, ttl time.Duration) (ReleaseFunc, bool, error)
}

type LeaseLocker interface {
	Locker
	AcquireLease(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error)
}

func WithLock(
	ctx context.Context,
	locker Locker,
	key string,
	ttl time.Duration,
	fn func(context.Context) error,
) error

func NewMemoryLocker() *MemoryLocker
func NewRedisLocker(client redis.UniversalClient) *RedisLocker
```

`Acquire` 的返回值约定：`ok=true` 表示获取成功并返回非空 `ReleaseFunc`；
`ok=false, err=nil` 表示锁被占用；`err != nil` 表示获取过程出错（含 context
取消、token 生成失败、存储错误）。

## 示例

### 直接使用 `Acquire`

```go
locker := lock.NewRedisLocker(rdb)

release, ok, err := locker.Acquire(ctx, "order:"+id, 15*time.Second)
if err != nil {
	return err
}
if !ok {
	return errs.Conflict("ORDER_BUSY", "order is being processed")
}
defer func() {
	// 使用独立的短超时上下文释放，避免请求 ctx 已取消导致锁残留
	releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = release(releaseCtx)
}()
```

### 使用 `WithLock`（自动续租）

```go
err := lock.WithLock(ctx, locker, "report:"+day, 30*time.Second, func(ctx context.Context) error {
	return generateReport(ctx) // 持有超过 30s 时后台会按 ttl/3 自动续租
})
if errors.Is(err, lock.ErrNotAcquired) {
	// 其他实例正在执行
	return nil
}
if err != nil {
	return err
}
```

### 自定义 `LeaseLocker`

```go
type myLeaseLocker struct{}

func (myLeaseLocker) Acquire(ctx context.Context, key string, ttl time.Duration) (lock.ReleaseFunc, bool, error) {
	lease, ok, err := myLeaseLocker{}.AcquireLease(ctx, key, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	return lease.Release, true, nil
}

func (myLeaseLocker) AcquireLease(ctx context.Context, key string, ttl time.Duration) (lock.Lease, bool, error) {
	// 实现获取、token 校验续租与释放
	panic("implement me")
}
```

`WithLock` 会通过类型断言判断 `locker` 是否实现 `LeaseLocker`；实现该接口即
自动获得续租能力，未实现则只使用一次性的 `Acquire`/`ReleaseFunc`。

## 行为、并发与错误语义

### `MemoryLocker`

- 使用互斥锁保护 `map[string]memoryLock`；`now` 可在测试中替换以控制时间。
- `AcquireLease`：
  1. `ctx != nil` 时先检查 `ctx.Err()`，已取消则返回错误且不修改状态。
  2. 归一化 TTL 并生成 token；token 生成失败直接返回错误。
  3. 在锁内**惰性清理所有已过期条目**（`!expiresAt.After(now)`），再检查目标 key
     是否存在；存在则返回 `(nil, false, nil)`。
  4. 写入 `{token, expiresAt: now+ttl}`，返回 `memoryLease`。
- `Acquire` 复用 `AcquireLease`，成功时返回 `lease.Release`。
- `Lease.Renew`：
  - `ctx != nil` 时检查取消；获取锁后验证 key 存在、token 匹配且未过期。
  - 不存在或 token 不匹配 → `ErrLockLost`。
  - 已过期 → 删除条目并返回 `ErrLockLost`。
  - 否则把过期时间刷新为 `now + 租约创建时的 ttl`。
- `Lease.Release`：仅当 key 仍存在且 token 匹配时删除；重复释放或租约已被替换时
  为空操作并返回 `nil`。忽略传入 `ctx`。
- 适用于单进程内互斥与测试；不同进程之间不共享状态。

### `RedisLocker`

- `AcquireLease`：
  1. `ctx == nil` 时转为 `context.Background()`。
  2. 归一化 TTL，生成 token。
  3. 执行 `SET lock:<key> <token> NX PX/EX <ttl>`（go-redis `SetNX`）。
  4. 返回 `ok=false, err=nil` 表示 key 已存在；Redis 错误原样返回。
- 释放脚本（Lua 原子执行）：

  ```lua
  if redis.call("get", KEYS[1]) == ARGV[1] then
      return redis.call("del", KEYS[1])
  end
  return 0
  ```

  只有当前 value 等于租约 token 时才删除，避免旧持有者释放新锁。key 不存在或
  token 不匹配时脚本返回 0，`Release` 返回 `nil`；脚本执行或网络错误会返回错误。

- 续租脚本（Lua 原子执行）：

  ```lua
  if redis.call("get", KEYS[1]) == ARGV[1] then
      return redis.call("pexpire", KEYS[1], ARGV[2])
  end
  return 0
  ```

  token 不匹配或 key 过期时返回 0，Go 层映射为 `ErrLockLost`。续租使用毫秒精度，
  `ttl.Milliseconds() < 1` 时钳制为 1ms，避免 `PEXPIRE 0` 立即删除 key。
- 单实例 Redis 锁，未实现 Redlock，也不依赖 Redis 之外的时钟。

### `WithLock`

执行步骤：

1. `ctx == nil` 转为 `context.Background()`；归一化 TTL。
2. 若 `locker` 实现 `LeaseLocker`，调用 `AcquireLease`；否则调用 `Acquire`。
   - 获取出错 → 直接返回该错误。
   - `ok=false` → 返回 `ErrNotAcquired`。
3. 创建 `fnCtx, cancelFn := context.WithCancel(ctx)` 传给 `fn`。
4. 对可续租租约启动后台续租 goroutine：
   - 续租基础上下文是 `context.WithoutCancel(ctx)`，因此调用方 `ctx` 取消本身
     不会直接终止续租循环；循环由 `WithLock` 退出时的 `stop()` 取消。
   - 每隔 `ttl/3` 调用一次 `lease.Renew`，单次续租使用 `WithTimeout(续租ctx, ttl)`。
   - 续租失败（且不是停止续租导致的 `context.Canceled`）时记录错误，调用
     `onFailure`（即 `cancelFn`）取消传给 `fn` 的上下文，并退出续租循环。
   - `stop()` 取消续租上下文并等待 goroutine 结束，包括等待在途的续租调用因
     上下文取消而返回。
5. 执行 `fn(fnCtx)`。
6. `defer` 清理阶段：
   - 先 `cancelFn()`。
   - 可续租时 `stop()` 续租 goroutine，并读取续租失败错误：
     - 若 `fn` 返回错误为 `nil`，或错误为 `context.Canceled`（`errors.Is`），
       用续租错误覆盖返回值。
     - 若 `fn` 返回其他错误，保留 `fn` 的错误。
   - 最后调用 `release(context.WithoutCancel(ctx))`；仅在当前 `err == nil` 时
     采用释放错误。

错误返回优先级从高到低：

1. 获取锁时的错误（`AcquireLease`/`Acquire` 返回的错误或 `ErrNotAcquired`）。
2. `fn` 返回的非 `context.Canceled` 错误。
3. 续租失败错误（当 `fn` 成功，或因续租失败取消导致返回 `context.Canceled`）。
4. 释放错误（仅当前面都无错误时暴露）。
5. 全部成功返回 `nil`。

注意：

- 续租失败取消 `fnCtx` 后，`fn` 应观察 `ctx.Done()` 尽快返回；如果 `fn` 忽略
  取消并长时间不返回，`WithLock` 会被 `fn` 阻塞，无法强制中断。
- 释放使用 `context.WithoutCancel(ctx)`，不会因请求上下文已取消而跳过；但如果
  `fn` 永久阻塞，释放永远不会执行，锁只能等待 TTL 过期。
- `Locker` 未实现 `LeaseLocker` 时不续租，持有时间超过 TTL 后锁会自动过期，
  其他实例可能进入临界区。

## 集成

### 与 `internal/job` 调度器集成

- `job.SchedulerOptions.Locker` 接受任意 `lock.Locker`；为 `nil` 时不使用分布式锁。
- 单个任务的 `JobOptions.LockKey` 默认 `"job:" + 任务名`，`LockTTL` 逐级回退到
  `SchedulerOptions.LockTTL`，仍 `<= 0` 时使用 30s 默认值。
- 调度器始终用进程内 `sync.Mutex.TryLock` 防止同名任务（定时与 `Trigger`）重叠；
  分布式锁在此基础上避免多实例重复执行。
- 每次尝试执行任务都通过 `lock.WithLock(deadlineCtx, ...)` 获取锁：
  - `errors.Is(lockErr, lock.ErrNotAcquired)`：记录 `skipped` 指标并直接返回
    `nil`，不视为失败也不重试。
  - 任务内部错误被包装为内部标记错误，调度器可识别并进入重试循环；退避等待
    期间不持有分布式锁。
  - 其他锁错误（例如存储故障或续租失败）记录 `lock_error` 指标并返回该错误。
  - 任务总超时通过 `deadlineCtx` 传入 `WithLock`，取消时 `fn` 上下文随之取消。
- `MemoryLocker` 可用于单实例/测试；需要跨实例互斥时在装配处注入 `RedisLocker`
  （复用 `internal/data` 或 `internal/pkg/database/redis` 的客户端）。

## 限制

- 没有阻塞等待/自旋获取接口：`Acquire`/`WithLock` 立即返回是否获取成功，调用方
  需自行决定跳过、重试或排队。
- 续租基于时间间隔 `ttl/3`；进程停顿、GC、网络分区超过 TTL 时锁会过期，另一
  持有者可能进入临界区，本包不提供 fencing token 来保护外部存储写入。
- `RedisLocker` 是单 Redis 实例方案（非 Redlock），前缀固定为 `lock:`，无命名
  空间配置；Redis 故障时获取/续租/释放返回原始错误。
- `MemoryLocker` 仅进程内有效，且过期清理是获取时的全表惰性扫描，大量长时间不
  获取新锁的过期条目会暂时保留。
- `WithLock` 不自动重试获取锁，也不在 `fn` 返回后验证租约是否仍然有效；续租失败
  依赖 `fn` 响应上下文取消来尽快退出。
- 续租失败时无法区分「租约丢失」与其他租约错误，统一按失败处理并取消 `fnCtx`。
- 释放失败会被 `fn` 错误或续租错误掩盖，调用方若需可观测性，应在外层记录或让
  `fn` 自行管理释放。
