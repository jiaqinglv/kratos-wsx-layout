# `internal/pkg/idempotency`

## 概述

`internal/pkg/idempotency` 提供进程内幂等键去重能力：

- `Store`：以字符串 key 缓存首次执行结果；同一 key 的并发请求只执行一次
  业务 handler，其余请求等待并复用首次结果。
- `Server(MiddlewareOptions)`：Kratos 服务端中间件，读取 `Idempotency-Key`
  请求头，按配置筛选需保护的请求，派生存储键后通过 `Store.Do` 去重。
- 默认键绑定传输类型、操作名、调用者身份（`user_id`、`tenant_id`）与
  `Idempotency-Key`，不同用户/租户复用同一 Header 值互不影响；默认不绑定
  请求体，需要时可通过 `MiddlewareOptions.Fingerprint` 提供请求体摘要。

`Store` 仅保存在当前进程内存中，多副本互不共享且重启后丢失；跨实例幂等需
替换为基于 Redis/数据库的共享实现。

## 配置

### 代码级参数

`NewStore(ttl time.Duration)`：

- `ttl <= 0` 时归一为 `10 * time.Minute`。
- `ttl` 从一次 `fn` 执行完成（结果写入缓存）时开始计算；过期条目在后续
  `Do` 调用触发的清理中被删除。
- `Store` 内部包含互斥锁、`map[string]*entry` 与时间源 `now`（默认
  `time.Now`，未导出）。

`MiddlewareOptions` 字段与默认值：

| 字段 | 说明 | 默认 / 归一化 |
|---|---|---|
| `Enabled` | 是否启用中间件；`false` 时直接透传 | `false` |
| `Required` | 受保护请求缺少 `Idempotency-Key` 时是否返回 400 | `false` |
| `Store` | 共享的结果存储；`nil` 时中间件自行 `NewStore(10*time.Minute)` | `nil` |
| `Methods` | 需保护的 HTTP 方法名或 gRPC operation 前缀列表 | 空切片 |
| `KeyFunc` | 覆盖默认存储键派生；返回的字符串作为 `Store` 的 key | `nil` |
| `Fingerprint` | 计算请求体摘要并拼接到存储键；返回错误会中止请求 | `nil` |

### 服务配置

对应 `internal/conf/conf.proto` 的 `Idempotency` 消息，`configs/config.yaml`
默认值：

```yaml
idempotency:
  enabled: true
  required: false
  ttl: 600s
  methods: []
```

启动校验 `validateIdempotency`：仅在 `enabled == true` 时检查，`ttl` 非
`nil` 且 `AsDuration() <= 0` 启动失败；`ttl` 未设置时由 `NewStore(0)` 降级
为 10 分钟。`required=true` 时受保护请求缺少 `Idempotency-Key` 返回 400。

## API

### `type Store struct` 与 `func NewStore(ttl time.Duration) *Store`

进程内幂等结果缓存，并发安全；`ttl <= 0` 使用 10 分钟默认值。

### `func (s *Store) Do(ctx context.Context, key string, fn func(context.Context) (any, error)) (reply any, err error)`

在同一个 `key` 上只执行一次 `fn`，重复请求等待并复用首次结果：

1. 循环 `attempt := 0, 1, ...`：加锁、`cleanupLocked(now)` 清理已过期且
   `done` 已关闭的条目。若 `entries[key]` 已存在则解锁并等待：
   - `<-existing.done`：若 `attempt == 0 && ctx.Err() == nil &&
     transientContextError(existing.err)` 则 `continue` 重试一次；否则返回
     `existing.reply, existing.err`。
   - `<-ctx.Done()`：返回 `nil, ctx.Err()`，不等待也不执行 `fn`。
   若不存在则创建 `entry{done: make(chan struct{})}` 写入 map，解锁并成为
   leader 执行 `fn`。
2. leader 安装 defer 处理 panic：删除该 key、设置条目的 `reply=nil`、
   `err` 为 `errs.InternalServer("IDEMPOTENCY_PANIC", "request processing
   panicked")`、关闭 `done` 唤醒等待者，再重新 `panic(p)`。
3. 调用 `reply, err = fn(ctx)` 并写回条目。
4. 若 `err != nil` 且 `errors.Is(err, context.Canceled)`、
   `errors.Is(err, context.DeadlineExceeded)` 或 `ctx.Err() != nil`，
   视为瞬态取消/超时不缓存：仅当 map 中该 key 仍指向当前条目时删除它；
   否则设 `expiresAt = now + ttl`。
5. 关闭 `done` 唤醒等待者，返回 `reply, err`。

注意瞬态删除要求 `err != nil`；若 `fn` 返回 `nil` error，即使调用方 ctx 已
取消，结果仍按普通结果缓存并在 TTL 内复用。

### `func Server(opts MiddlewareOptions) middleware.Middleware`

返回幂等服务端中间件，请求处理顺序：

1. `Enabled == false` 直接调用 handler；取不到服务端 Transporter 直接透传。
2. `shouldProtect(tr, opts.Methods)` 为 false 直接透传。
3. 从请求头读取 `Idempotency-Key`（大小写不敏感遍历 `header.Keys()`，取首个
   匹配键的首个值；`RequestHeader()==nil` 返回空串）：为空且 `Required`
   返回 `errs.BadRequest("IDEMPOTENCY_KEY_REQUIRED", "missing Idempotency-Key header")`；
   为空且非 `Required` 直接透传。
4. `deriveKey` 派生存储键；`Fingerprint` 出错原样返回且不调用 handler。
5. 调用 `store.Do(ctx, storeKey, func(ctx) { return handler(ctx, req) })`。

### 保护范围判断 `shouldProtect`

- 取 `operation := tr.Operation()`。
- 尝试把 Transporter 断言为 `interface{ Request() *http.Request }`，若
  `Request()` 非 nil 则取 `req.Method` 作为 HTTP method；gRPC-only
  Transporter 或 `Request()==nil` 时 method 为空。
- `len(Methods) == 0`：
  - HTTP method 非空：除 `GET`、`HEAD`、`OPTIONS` 外均保护。
  - HTTP method 为空（gRPC 或无法取得方法）：全部保护。
- `len(Methods) > 0`：任一配置项满足
  `strings.EqualFold(item, method)` 或
  `strings.HasPrefix(operation, item)` 即保护；否则透传。
  注意 `Methods` 项为空字符串时 `HasPrefix(operation, "")` 恒为 true，会保护
  所有请求。

### 默认存储键构造

`KeyFunc` 为 nil 时使用 `defaultKey`：

```text
kind=<len>:<kind>|op=<len>:<operation>|user=<len>:<user_id>|tenant=<len>:<tenant_id>|key=<len>:<Idempotency-Key>
```

逐段含义：

- `kind`：`tr.Kind().String()`，例如 `http`、`grpc`。
- `op`：`tr.Operation()`，HTTP 为路由/操作名，gRPC 为完整方法名。
- `user`：`consts.UserIDFromContext(ctx)`，未设置时为空串。
- `tenant`：`consts.TenantIDFromContext(ctx)`，未设置时为空串。
- `key`：客户端提供的 `Idempotency-Key` 原始值。

每段值都经过 `lengthPrefixed(value) = strconv.Itoa(len(value)) + ":" + value`
（`len` 为字符串字节长度），再以 `|` 分隔，避免值中本身包含 `|op=`、`:` 等
分隔符时产生歧义碰撞。

若配置了 `KeyFunc`，先得到 `storeKey = KeyFunc(ctx, tr, key)`（此时不经长度
前缀包装）；若再配置 `Fingerprint` 且其返回非空摘要，则追加：

```go
storeKey = lengthPrefixed(storeKey) + "|fp=" + strconv.Itoa(len(fingerprint)) + ":" + fingerprint
```

空指纹不追加后缀。`Fingerprint` 返回错误会使中间件直接返回该错误。该设计
同样通过长度前缀避免旧格式拼接下“自定义 key 恰好等于带指纹后缀”的碰撞
（`fix_test.go` 覆盖）。

## 示例

### 共享 Store + 中间件

```go
store := idempotency.NewStore(10 * time.Minute)
mw := idempotency.Server(idempotency.MiddlewareOptions{
    Enabled:  true,
    Required: true, // 写请求必须带 Idempotency-Key
    Store:    store,
    Methods:  []string{"POST", "/todo.v1.TodoService/CreateTodo"},
})
handler := mw(nextHandler)
```

相同 `Idempotency-Key` 但请求体不同需分别执行时，提供 `Fingerprint`：

```go
mw := idempotency.Server(idempotency.MiddlewareOptions{
    Enabled: true,
    Store:   store,
    Fingerprint: func(_ context.Context, req any) (string, error) {
        payload, err := proto.Marshal(req.(proto.Message))
        if err != nil {
            return "", err
        }
        sum := sha256.Sum256(payload)
        return hex.EncodeToString(sum[:]), nil
    },
})
```

`Fingerprint` 对任意请求类型需要可靠的序列化实现，因此默认关闭。自定义键：

```go
KeyFunc: func(ctx context.Context, tr transport.Transporter, key string) string {
    return tr.Operation() + ":" + key
},
```

## 行为 / 错误 / 并发

### 并发与等待

- 同一存储键的并发请求中仅一个 leader 执行 `fn`，其余阻塞在
  `existing.done`；`fn` 执行期间不持有 `Store.mu`，不同 key 可并行执行。
- 等待者响应自身 ctx 取消/超时，返回 `ctx.Err()`，不影响 leader；leader
  因瞬态取消/超时返回且条目被移除时，已到达等待者在 `attempt == 0`、自身
  ctx 未取消且错误为 context 取消/超时时自动重试一次，成为新 leader
  （`TestStoreWaiterRetriesAfterTransientLeaderError` 覆盖）。
- 成功或返回非瞬态错误后关闭 `done`，所有等待者拿到同一 `reply`、`err`
  （接口值共享，不深拷贝）。

### 缓存与 TTL

- 成功结果与非瞬态错误结果（包括业务 4xx/5xx）都会缓存，TTL 从执行完成时
  起算，期间直接重放相同结果/错误；瞬态上下文错误不缓存并删除条目。
- 过期清理无后台定时器：每次 `Do` 开始时在锁内遍历全部条目，删除 `done`
  已关闭且 `!expiresAt.After(now)` 的条目；执行中的条目不清理。长期无人
  访问的过期条目会继续占用内存。
- 锁内不做业务调用，但清理遍历是 O(当前条目数)，高基数高频调用时可能成为
  锁竞争点。

### panic 处理

- leader panic 时 defer 删除该 key，把条目错误设为
  `errs.InternalServer("IDEMPOTENCY_PANIC", "request processing panicked")`
  （HTTP 500 / gRPC 对应状态），关闭 `done` 唤醒等待者后重新抛出 panic。
- 等待者收到上述错误而不永久阻塞；key 已移除，后续请求可重新执行 `fn`，
  不缓存 panic 结果（`TestStorePanicReleasesWaiters` 覆盖）。panic 继续向上
  传播，由外层 recovery 中间件捕获。

### 错误汇总

| 场景 | 返回 |
|---|---|
| 受保护请求缺少 `Idempotency-Key` 且 `Required=true` | `*errs.Error` 400，reason `IDEMPOTENCY_KEY_REQUIRED` |
| `Fingerprint` 返回错误 | 原样返回该错误，handler 不执行 |
| 等待中自身 ctx 取消/超时 | `ctx.Err()` |
| leader 瞬态取消/超时 | 原样返回该错误；条目不缓存，等待者可能重试一次 |
| leader panic | 等待者收到 500 `IDEMPOTENCY_PANIC`；原 panic 继续传播 |
| 命中未过期缓存 | 返回首次的 `reply` 与 `err` |

## 集成

### 共享 Store 单例

`cmd/kratos-wsx-layout/providers.go` 的 `newIdempotencyStore` 用配置 TTL 调用
`NewStore`。Wire 只构造一次 `*idempotency.Store`，同时传给
`server.NewGRPCServerWithStore` 与 `server.NewHTTPServerWithStore`，使
HTTP 与 gRPC 共享同一缓存（`TestUnaryMiddlewaresShareIdempotencyStore`
覆盖）。未传 store 时各中间件链自行创建 `NewStore(ttl)`，缓存互不共享。

### 中间件链中的位置

`internal/server/middleware.go` 的 `buildServerMiddlewares` 在
`idempotency.enabled=true` 时追加 `idempotency.Server(...)`，传入
`Enabled: true`、`Required`、共享 `Store` 与 `Methods`。它位于限流、鉴权
之后，`errs.Server()` 与 protovalidate 校验之前：认证写入的
`user_id`/`tenant_id` 能参与默认键构造，去重后的错误仍经过统一错误归一化
与信封编码。流式 RPC 的 `streamMiddlewares` 不包含幂等中间件，仅一元
HTTP/gRPC RPC 受保护。

### 与响应重放

缓存的是 handler 返回的 `reply`（通常是 Proto 响应）与原始 `err`，不是序列
化后的 HTTP 字节；重复请求直接返回首次 `reply`，编码器照常执行。集成测试
`test/integration/features_test.go` 用相同 `Idempotency-Key` 连续创建
Todo，验证两次请求得到相同 `id`。

## 限制

1. **进程内存储**：不跨副本、不持久化；多副本/重启后相同 `Idempotency-Key`
   可能被重复执行，跨实例幂等需替换为 Redis/数据库等共享实现。
2. **无容量上限与后台清理**：`entries` 无最大条数限制；清理只在后续 `Do`
   调用时全表扫描触发，长期无访问的过期条目不会自动释放。
3. **TTL 从完成时计算**：长耗时请求完成前不计算 TTL；handler 永不返回时条目
   一直驻留并让等待者阻塞（仅受各自 ctx 约束），本包不为 leader 加超时。
4. **等待者重试有限**：仅 `attempt == 0` 时对 leader 瞬态错误自动重试一次。
5. **默认键不含请求体**：相同 key、操作、身份但不同请求体会命中同一结果，
   需要时提供 `Fingerprint`；默认键读取 `consts` 的 `user_id`/`tenant_id`，
   若认证未写入，不同用户可能共享空身份键。
6. **`Methods` 匹配简单**：gRPC 前缀可能误匹配其他方法；空字符串项保护所有
   请求；未配置时 HTTP 仅跳过 `GET`/`HEAD`/`OPTIONS`。
7. **不校验 key 格式**：只取首个匹配头的首个值，不 trim、不限长度/字符集。
8. **缓存引用与副作用**：`reply` 直接复用不深拷贝，修改返回对象可能影响
   重放；非幂等副作用只在 leader 执行一次，但 leader 在副作用后返回瞬态
   超时时结果不缓存，后续请求会再次执行。
9. **不支持流式请求**：中间件只装配在一元 RPC 链中，流式 RPC 与
   WebSocket/SSE 不适用；`Store.Do` 缓存单次调用结果，不适合流式响应。
   leader panic 会重新抛出，等待者仍被唤醒并收到 `IDEMPOTENCY_PANIC`。
