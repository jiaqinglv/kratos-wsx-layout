# `internal/pkg/cache`

## 概述

`internal/pkg/cache` 提供一个与存储后端解耦的泛型 cache-aside 封装，核心职责：

- 统一缓存读写流程：先读缓存，未命中再调用 `loader` 并写回。
- TTL 过期与「防穿透」负缓存。
- 按 key 串行化加载（per-key gate），同一 key 不重复并发加载，不同 key 互不阻塞。
- 等待加载时响应 `context` 取消。
- 读失败或写回失败时降级到 loader，并在锁外通过 `OnError` 上报。
- 可插拔存储：内置进程内 `MemoryStore` 与基于 go-redis 的 `RedisStore`。

实现依赖标准库 `context`/`encoding/json`、`internal/pkg/errs`、Kratos 错误包与
go-redis。缓存值通过 JSON 序列化保存，置于 `{negative,value}` 信封结构中。

## 配置

### 存储后端

`Store` 接口：

```go
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}
```

- `NewMemoryStore() *MemoryStore`：进程内实现，适合单实例与测试。
- `NewRedisStore(client redis.UniversalClient) *RedisStore`：复用 `internal/pkg/database/redis` 或任意 go-redis 客户端。

### `Options`

| 字段 | 默认值 | 说明 |
|---|---|---|
| `Namespace` | 空 | 非空时实际存储 key 为 `Namespace + ":" + key` |
| `TTL` | `5 * time.Minute` | 正向缓存有效期；`<=0` 使用默认值 |
| `NegativeTTL` | `30 * time.Second` | 负缓存有效期；`<=0` 使用默认值 |
| `NegativeError` | `errs.NotFound("CACHE_NOT_FOUND", "resource not found")` | 命中负缓存时返回的错误；为 `nil` 时使用默认值 |
| `OnError` | `nil` | 缓存读写失败回调 `func(key string, err error)` |

`New[T](store Store, opts Options) *Cache[T]` 在 `store == nil` 时创建新的
`MemoryStore`。`OnError` 收到的是调用方传入的业务 key（不含 Namespace 前缀），
在 per-key gate 释放**之后**调用，运行在请求路径上，应保持轻量。它可以安全地
重入同一个 `Cache`（例如在回调中调用 `Invalidate`），不会与 gate 死锁。回调没有
`context` 参数；`GetOrLoad` 内置过滤：`errors.Is` 匹配 `context.Canceled` 或
`context.DeadlineExceeded` 的错误不会上报；`errors.Join` 等包装错误只要
`errors.Is` 命中取消/超时错误也同样被过滤，其余错误按原样上报。

## API

```go
type Cache[T any]

func New[T any](store Store, opts Options) *Cache[T]

func (c *Cache[T]) GetOrLoad(
	ctx context.Context,
	key string,
	loader func(context.Context) (T, error),
) (T, error)

func (c *Cache[T]) Invalidate(ctx context.Context, key string) error
```

### `MemoryStore`

- `Get`：使用互斥写锁把「读取—判断过期—删除」原子化，避免并发 `Set` 写入的
  新值被过期清理误删；返回值的切片副本，调用方修改不影响缓存。
- 过期判断：`expiresAt` 非零且不晚于当前时间即视为过期，读取时惰性删除。
- `Set`：深拷贝传入切片；`ttl <= 0` 表示永不过期（`expiresAt` 为零值）。
- `Delete`：删除 key，不存在也返回 `nil`。
- 忽略 `ctx`，永远不返回错误；没有后台清理协程。

### `RedisStore`

- `Get`：`redis.Nil` 映射为未命中 `(nil, false, nil)`，其他错误原样返回。
- `Set`：直接 `SET key value ttl`，`ttl` 由调用方传入（`<=0` 时由 Redis 视为永久）。
- `Delete`：直接 `DEL key`。
- 对 `context` 取消和网络错误不做吞并，错误由上层降级处理。

### 序列化格式

缓存值不是裸 JSON，而是信封：

```json
{"negative":true}
{"value": <序列化后的 T>}
```

`Value` 为 `json.RawMessage`。反序列化失败（非法 JSON、类型不匹配）被视为缓存
未命中，随后调用 loader；损坏的旧条目不会被主动删除，只是不会被采用。

## 示例

```go
store := cache.NewRedisStore(rdb)
todoCache := cache.New[*biz.Todo](store, cache.Options{
	Namespace:   "todo",
	TTL:         2 * time.Minute,
	NegativeTTL: 15 * time.Second,
	OnError: func(key string, err error) {
		logger.Warn("cache error", slog.String("key", key), slog.Any("error", err))
	},
})

todo, err := todoCache.GetOrLoad(ctx, id, func(ctx context.Context) (*biz.Todo, error) {
	return uc.repo.FindByID(ctx, id) // 返回 biz.ErrTodoNotFound 时自动写负缓存
})
if err != nil {
	return nil, err
}

// 更新或删除业务数据后失效缓存
if err := todoCache.Invalidate(ctx, id); err != nil {
	return err
}
```

自定义 loader 应尽量返回稳定的领域错误；仅 Kratos `NotFound` 或匹配
`NegativeError` 的错误会进入负缓存：

```go
if bizErr := uc.UpdateTodo(ctx, todo); bizErr != nil {
	return bizErr
}
_ = todoCache.Invalidate(ctx, todo.ID)
```

## 行为、并发与错误语义

### `GetOrLoad` 执行流程

1. `ctx == nil` 时替换为 `context.Background()`。
2. 获取该 key 的 per-key gate；等待期间若 `ctx` 取消/超时，直接返回 `ctx.Err()`，
   且不占用 gate 引用。
3. 再次检查 `ctx.Err()`。
4. 第一次读缓存：
   - 命中正向值 → 直接返回，不调用 loader。
   - 命中负缓存 → 返回零值与 `Options.NegativeError`（不是负缓存写入时的原始
     loader 错误）。
   - 读错误 → 记录错误，跳过二次检查，降级到 loader。
   - 普通未命中 → 执行第二次读（double-check），减少同进程内的重复加载；二次
     读命中/负缓存/错误的路由与第一次相同。
5. 再次检查 `ctx.Err()`，避免在二次读期间被取消仍执行 loader。
6. 调用 `loader(ctx)`：
   - 返回错误时，若 `kerrors.IsNotFound(err)` 或 `errors.Is(err, NegativeError)`，
     写入负缓存条目（TTL 为 `NegativeTTL`）；写负缓存失败会加入 `OnError` 待上报
     列表。无论写负缓存成功与否，都返回 loader 的原始错误。
   - 其他错误不写缓存，直接返回。
7. `json.Marshal(value)` 失败时返回该错误（不写缓存）。
8. 写回正向缓存（TTL 为 `TTL`）；写回失败仅记录到待上报列表，**仍然返回成功加载
   的值**。
9. `defer` 中先释放 gate，再逐个调用 `OnError` 上报收集到的读写错误。这保证了
   回调在锁外执行，可安全重入 `Cache`；取消/超时类错误被过滤。

### per-key gate 串行化

- `Cache` 内部维护 `map[string]*keyGate`（键为含 Namespace 的完整 key）。每个
  `keyGate` 是一个容量为 1 的 `token` channel 加引用计数 `refs`。
- `acquireGate` 在互斥锁内查找或创建 gate 并递增 `refs`，随后通过向 `token`
  发送获取所有权，或等待 `ctx.Done()`。
- 在发送前已取消、发送后立即取消、以及等待期间取消三种路径都会释放 token（若
  已获得）并递减引用计数；`refs <= 0` 时从 map 中删除 gate，避免 map 无限增长。
- 同一 key 的 `GetOrLoad` 与 `Invalidate` 共用同一 gate，因此：
  - 同一 key 的 loader 串行执行；现成的缓存命中也会短暂经过 gate。
  - 其他 key 使用不同 gate，互不阻塞。
  - `Invalidate` 会等待该 key 的在途加载结束，再删除缓存；因此加载期间发生的
    失效不会让旧的加载结果在删除后重新残留，下一次读取必然重新加载。
- 该 gate 是**进程内**的：跨实例/跨进程仍可能有多个 loader 并发执行，只依赖共享
  `Store` 的最终写入。

### 负缓存与错误分类

- 负缓存只针对「资源不存在」语义：`kerrors.IsNotFound` 识别 Kratos 404 错误，
  或 loader 返回的错误链匹配 `Options.NegativeError`。
- 负缓存命中时统一返回 `NegativeError`，不执行 loader；原始错误仅保留在写入方
  当次返回值中。
- 普通业务错误、基础设施错误不会缓存，后续请求会再次调用 loader。
- 缓存条目损坏（JSON 无法解析或字段类型不匹配）按未命中处理并回源，不会向调用方
  暴露反序列化错误。
- 若缓存值无法被 `json.Marshal`（如 `func`、`chan`），`GetOrLoad` 返回序列化
  错误，即使 loader 本身成功。

### 读失败降级与上报

- `store.Get` 失败时不会让请求失败：记录错误后直接执行 loader；若 `Set` 成功，
  数据仍能加载并尝试写回。
- `store.Set` 失败不影响返回值，已加载结果照常返回。
- 两者都会在 gate 释放后触发 `OnError`（若配置）；`OnError` 为 `nil` 时错误被
  静默忽略。
- `context.Canceled` / `context.DeadlineExceeded` 不会进入 `OnError`。

### 与 singleflight 的差异

`GetOrLoad` 的 gate 串行化不是结果共享型的 singleflight：

- 等待者获得 gate 后会重新读 `Store`，而不是直接复用 leader 的内存返回值。
- leader 成功写回时，等待者从缓存命中返回。
- leader 写入负缓存时，等待者得到 `NegativeError`。
- leader 的 loader 返回非 NotFound 错误且未写缓存时，每个等待者会依次重新调用
  loader（串行重试），不是共享同一次失败。
- 读/写失败导致未写回时，等待者同样会再次调用 loader。
- 若需要「同一时刻只执行一次 loader 并共享其返回值或错误」，应使用
  `golang.org/x/sync/singleflight`，或在 gate 内额外维护一次调用的结果缓存；
  若需要跨实例去重，则需要分布式锁、缓存互斥或可接受的多实例并发回源。

## 集成

- `Cache` 是独立基础设施包，模板内没有默认装配到业务服务；在 `data` 或需要缓存
  的 `biz` 用例中按需创建并持有长期实例（`MemoryStore` 应复用同一实例以共享
  内容）。
- `RedisStore` 可直接接收 `internal/data` 持有的 go-redis 客户端；若复用
  `internal/pkg/database/redis` 的连接池，应在 `Data` 层管理生命周期。
- `OnError` 适合接入 `internal/pkg/logger` 或指标；回调应轻量、避免阻塞。
- `Invalidate` 应在数据写入/删除成功后调用；需要命名空间隔离时统一设置
  `Options.Namespace`。模板不提供按前缀批量清理接口。

## 限制

- 仅支持 JSON 可序列化的值；不支持自定义编码、压缩、加密或二进制大对象。
- 没有 TTL 抖动、后台主动过期、容量上限或淘汰策略。`MemoryStore` 只在读取时
  清理过期条目，长期不再访问的过期 key 会留在 map 中。
- `MemoryStore` 不跨进程共享；`RedisStore` 不提供 Redlock 或一致性保证。
- 单 key 串行化是进程内行为，不能防止多实例并发回源；也没有 singleflight 的
  错误共享。
- `Invalidate` 只删除单个 key，不支持批量失效、模式删除或命名空间清空。
- 负缓存只识别 NotFound 语义，且 `GetOrLoad` 返回的是 `NegativeError` 而非原始
  loader 错误。
- `OnError` 无 `context` 参数；回调 panic 不会被包内恢复，会沿调用栈传播（gate
  仍会在 defer 中释放）。
- loader 的 panic 不会被恢复；defer 会释放 gate，但 panic 会继续向上传播。
- 缓存读写错误只会降级与上报，不会触发熔断或自动重试；Redis 长时间不可用时
  每个请求都可能回源。
