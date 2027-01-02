# 可靠性与并发设计审查

审查范围：出站客户端重试/熔断/错误归一化、缓存、锁与租约、幂等、
消息队列与消费者、调度任务、worker 池、限流、健康探针、对象存储与文件上传下载，
以及与它们相关的长连接停机和资源生命周期。本文关注设计语义与跨组件组合风险，
不重复 `docs/packages/*.md` 中已完整描述的字段表、调用流程和常规用法；包文档已
记录的限制，只有在构成系统级故障模式时才在此给出影响与改进建议。

审查基线为提交 `965c738`（2026-12-20，上一版基于 `b136184`）；工作树包含后续
未提交修复批次，以下状态、证据与行号均按当前工作区核对。

## 结论摘要

- 模板的单机默认实现整体自洽：客户端有幂等准入与熔断隔离，缓存有按 key
  单飞，锁有 token 校验与受总时限约束的续租，MQ 有重试/死信/内存去重，调度器
  有总超时与分布式锁，停机有长连接取消。本轮已修复 R-01（续租受任务总时限约束
  并超时释放）和 R-04（探针 panic 恢复、超时摘除 inflight、gRPC 健康缓存不被
  取消污染），R-17 的校验顺序也已修复；这些能力适合单实例或作为生产适配器的
  参考。
- 主要风险集中在三类边界：**进程内状态被当作跨副本保证**（幂等、MQ 去重与
  结算、限流、缓存单飞与失效、探针残留 goroutine）；**超时/取消与后台清理语义
  不一致**（超时返回后旧任务 goroutine 仍运行且锁已释放、幂等瞬态错误、HTTP
  readiness、S3/file 流式传输取消）；**故障保护自身的语义缺口**（MQ 无 ACK 接口、
  HTTPHandler 绕过治理链、S3 重试不可回放、健康探针挂起仍可有界残留）；客户端
  自超时误计熔断成功已修复（R-05），重试请求体缓冲已设上限（R-24）。
- 当前不存在端到端的 exactly-once 语义。客户端重试、任务重试和 MQ 消费重试
  都是至少一次倾向；业务副作用需要共享幂等存储、唯一约束或可验证的
  fencing token 才能避免重复执行。
- 新增的 S3Store 提供 SDK 分片上传、可 Seek reader 回卷重试、上下文检查、
  预签名与桶管理，file 包提供流式上传超限中止、文件名/类型/大小校验与
  Range 下载；它们尚未接入启动装配与统一治理链，边界问题见 R-25～R-27。
- 状态型组件的内存上限和可观测性不足：除任务调度器外，重试/熔断/缓存/
  锁/MQ/池/限流的拒绝、丢失、等待和状态变化大多只能从日志或错误文本推断。
- 建议优先处理 R-02、R-03、R-22；R-01、R-04、R-05、R-24 已修复，R-23、R-17 部分修复；
  其余问题按是否跨副本部署、是否启用 MQ/分布式锁/健康探针/文件接口逐项收敛。

## 现状与设计意图

### 出站客户端

- `client.Options` 用 `MaxRetries`、退避和幂等判断控制重试；HTTP 以方法或
  `Idempotency-Key` 判定，gRPC 以 operation 方法名或 metadata 中的幂等键判定，
  并允许通过谓词/白名单覆盖。重试默认只针对幂等调用，避免对写请求盲目重放；
  `retryBackoffDuration` 将退避上限固定为 `5s`，但没有抖动。
- HTTP 与 gRPC 都在单次尝试外使用按 operation/path 隔离的熔断器，熔断打开
  后返回 `CIRCUIT_OPEN` 且不再重试；HTTP 与 gRPC 客户端自超时由 `withClientTimeout`
  记录父上下文并覆盖整次请求/重试循环，触发自身超时后映射为 `504
  UPSTREAM_TIMEOUT`（保留 `context.DeadlineExceeded` cause），调用方取消或父
  deadline 保持原语义。gRPC 流式 RPC 不重试，但 SendMsg/RecvMsg 仍逐次经过按
  operation 隔离的熔断器。
- `breaker.DefaultIsSuccessful` 带状态码的错误优先按状态码判定（业务 4xx 不含
  408/429 视为成功，映射后的 504 计为失败），随后才把 `context.Canceled`/
  `context.DeadlineExceeded` 视为成功；`breaker.Group` 使用 LRU 限制实例数量并
  优先淘汰非 open 实例。客户端自超时已不再被误计入成功。
- 错误归一化目标是把传输、HTTP 状态、gRPC 状态和业务错误收敛到
  `*errs.Error`，并隐藏上游 5xx 内部 message；统一响应 envelope 开启时，
  2xx 中的业务失败也参与重试与熔断。HTTP 传输层原始错误目前仍直接返回。

### 缓存

- `Cache.GetOrLoad` 采用 cache-aside，按 key 的进程内 gate 串行化加载与
  失效，提供负缓存、TTL、读写失败降级 loader 和锁外错误回调。gate 带引用计数
  并在无引用时删除，避免 map 持续增长；`Invalidate` 也需通过同一 gate。
- 多实例之间的并发回源、失效竞态和缓存一致性交由存储与业务承担；`Store`
  接口没有版本号、条件写或删除广播语义。

### 锁与租约

- `Locker` 返回一次性释放函数；`LeaseLocker` 额外返回可 `Renew`/`Release`
  的租约。token 校验避免旧持有者释放新锁；`WithLock` 对可续租实现按
  `ttl/3` 续租，续租与持有生命周期现在都绑定传入 `ctx`：ctx 取消或超时后
  立即停止续租、取消传给 `fn` 的上下文、尽力释放锁并返回 ctx 错误，即使
  `fn` 忽略 ctx 也不会阻塞返回（`fn` 所在 goroutine 可能仍在运行）。
- 仍然没有 fencing token、阻塞获取或“租约最后有效时间”抽象；超时后锁被
  提前释放而旧 goroutine 继续执行的风险见 R-22。

### 幂等

- `idempotency.Store` 在同一进程内合并同 key 的并发请求：leader 执行一次，
  waiter 等待并复用结果；成功结果在 TTL 内缓存，取消/超时错误被移除以便
  重试；panic 会移除条目并唤醒等待者。默认 key 绑定传输、operation、调用者
  身份和 `Idempotency-Key`。
- 中间件顺序已调整为校验先于幂等：`i18n.Errors`、`validate.Validator`、
  `idempotency.Server`、`errs.Server` 依次进入链路，且 `i18n.Errors` 位于幂等
  外层，避免把校验错误或翻译后的错误写入幂等缓存。Store 仍是单实例请求去重
  与结果复用，不是跨副本提交协议；瞬态非 ctx 错误仍会被缓存整个 TTL。

### MQ 与消费者

- `MemoryBroker` 是广播模型：每个订阅者有固定容量队列，发布非阻塞，满队列
  返回 `ErrSubscriberFull`，无订阅者返回 `ErrNoSubscriber`；订阅者慢只影响
  自身，但消息可能被丢弃。`Broker` 只暴露 channel 订阅/退订，`Subscription`
  接口尚未被 Broker 与 Consumer 使用。
- `Consumer` 在内存中做指数退避重试、panic 转错误、死信投递和按主题作用域
  的去重 claim。死信投递失败会按 RetryBackoff 重试 3 次并把原主题写入 header，
  去重键包含当前主题与原主题作用域；设计意图是开发/测试可用，并给生产 Broker
  适配器提供消费者生命周期、重试和死信参考；Broker 接口本身没有 ACK/Nack
  或位点语义，去重/重试/死信状态也只在单进程内。

### 调度任务

- `Scheduler` 把 cron 与手动 `Trigger` 统一包装为：进程内同名互斥、可选
  分布式锁、总超时（覆盖重试与退避）、指数退避重试、Trace/Metrics/日志。
- 本地互斥采用“跳过”而非排队；分布式锁在每一次尝试前获取，退避期间释放；
  停机时先按进程内生命周期停止调度，再等待在途任务，超时后取消运行上下文。
  任务总超时/停机超时同时约束 `WithLock` 续租，并让 `WithLock` 或无锁路径的
  `runAttemptBounded` 在有界等待后返回，但旧任务 goroutine 仍可能继续运行。

### Pool、限流、健康与停机

- `pool` 在 ants 之上自行做可取消的准入控制，提交前计数容量，底层始终非阻塞
  提交；提供 `SubmitContext`、`Run`、超时释放和 panic 恢复。
- 限流是进程内令牌桶（单机语义），实现 Kratos `Limiter`，非阻塞消耗、不归还
  令牌，并防止时钟回拨补充令牌；中间件在鉴权与幂等之前执行。gRPC health 与
  reflection 已从限流/幂等/校验/超时治理中豁免，但 HTTP/gRPC 各链仍各自创建
  限流器。
- `health.Checker` 并发探测依赖，单飞合并同探针并发检查，整体等待有界；探针
  panic 会被恢复为 down，超时/取消后没有等待者的未完成调用会被摘除并取消，
  后续检查可重新探测。gRPC health 使用独立的有界共享探针上下文与 singleflight，
  Watch 复用 250ms 缓存，停机取消产生的 NOT_SERVING 不会写入缓存；HTTP
  `/healthz` 固定 200，`/readyz` 按依赖结果返回 200/503 且脱敏错误文本。
- 停机通过全局 `streamTracker` 标记 `shuttingDown`、拒绝新流、取消所有已跟踪
  流上下文和 gRPC health 共享上下文；HTTP 对硬编码流路径跟踪，停机后新流返回
  503，WebSocket hijack 后关闭底层连接，gRPC 流拦截器拒绝新流；其余阻塞依赖
  StopTimeout（15s）强制清理。HTTP `/readyz` 尚未感知 draining 状态。

### 对象存储与文件传输

- `storage.S3Store` 基于 MinIO Go SDK 封装 S3 协议，支持静态/IAM 凭证、
  path-style、SDK 自动分片上传（`PartSize`/`Concurrency`/`MaxRetries`）、
  `Put` 对可 Seek reader 计算剩余大小并包装 `contextReadSeeker` 以支持重试
  回卷、非 Seek 流以未知大小上传、Get/Stat/Delete/Exists/List、预签名 URL、
  桶检查/创建以及 `ErrNotFound` 映射；`s3` 配置目前仅定义，未接入启动校验与
  装配。
- `file.Service` 在 `ObjectStore` 之上提供文件名清理、Content-Type/扩展名/
  MaxSize 校验、key 策略、流式上传（`limitReader` 超限返回 `ErrFileTooLarge`，
  依赖存储实现不提交半成品）、下载/元数据（底层可选 `Stat` 接口优先，否则
  `Get`+`Close`）/删除/存在性与预签名。`file.HTTPHandler` 提供 multipart 单文件
  流式上传与 GET/HEAD 下载：底层读取流实现 `io.ReadSeeker` 时委托
  `http.ServeContent` 支持 Range/条件请求，否则完整流式输出（非 Seek 流收到
  Range 返回 416 `RANGE_NOT_SUPPORTED`），错误走统一响应信封。HTTPHandler 直接
  作为标准 handler 注册，只经过 Kratos HTTP Filter 链，不进入一元业务中间件
  （鉴权/限流/幂等/超时/i18n 错误翻译），也不在 `streamTracker` 跟踪范围内。

## 问题清单

| ID | 严重度 | 状态 | 问题 | 主要位置 |
|---|---|---|---|---|
| R-01 | 高 | 已修复 | 锁续租突破任务超时，挂起任务可永久占锁 | `lock` + `job` |
| R-02 | 高 | 未修复 | MQ 无 ACK/结算边界，无法保证至少一次交付 | `mq` |
| R-03 | 高 | 未修复 | 幂等存储仅进程内且取消时删除结果，跨副本重试可重复写 | `idempotency` + `client` |
| R-04 | 高 | 已修复 | 健康探针 panic 未恢复，挂死探针永久占位 | `health` |
| R-05 | 高 | 已修复 | 客户端自超时被熔断计为成功，慢依赖不触发熔断 | `breaker` + `client` |
| R-06 | 中 | 未修复 | HTTP 传输错误未归一为 `errs.Error` | `client/http` |
| R-07 | 中 | 未修复 | HTTP 熔断按含资源 ID 的路径隔离，宽故障不聚合 | `client/http` + `breaker` |
| R-08 | 中 | 未修复 | MQ 去重键用业务 Key 独占身份，同实体多事件被误丢 | `mq/consumer` |
| R-09 | 中 | 未修复 | MQ 重复等待占用 worker，造成队头阻塞与停机延迟 | `mq/consumer` |
| R-10 | 中 | 未修复 | 退避无上限/无抖动，左移可溢出为即时重试 | `mq` + `job` |
| R-11 | 中 | 未修复 | 限流器按中间件链分别创建，配额按传输叠加 | `server` + `ratelimit` |
| R-12 | 中 | 未修复 | 停机期间 HTTP readiness 仍可能为 200，与 gRPC 不一致 | `server` + `health` |
| R-13 | 中 | 未修复 | HTTP 流路径硬编码，全局 tracker 不可重置 | `server/http` + `shutdown` |
| R-14 | 中 | 未修复 | 调度器并发 Stop 超时与 Start 可能取消错误生命周期 | `job` |
| R-15 | 中 | 未修复 | 分布式锁只覆盖单次尝试，退避期间可被其他副本接管 | `job` + `lock` |
| R-16 | 中 | 未修复 | Pool 瞬态过载忙等自旋，释放槽位全量广播 | `pool` |
| R-17 | 中 | 部分修复 | 幂等缓存瞬态 5xx 且位于校验前，错误可锁定整个 TTL | `idempotency` + `server` |
| R-18 | 中 | 未修复 | 进程内状态无容量上限，清理依赖锁内全表扫描 | `cache` + `idempotency` + `mq` |
| R-19 | 中 | 未修复 | 弹性控制面缺少统一指标与尝试维度日志 | 多个包 |
| R-20 | 低 | 未修复 | 缓存读路径全局互斥与同 key gate 串行化热点 | `cache` |
| R-21 | 低 | 未修复 | MQ Consumer 停止后不可直接重启 | `mq/consumer` |
| R-22 | 高 | 未修复 | 超时/停机后任务 goroutine 仍在运行且锁已提前释放，缺 fencing | `lock` + `job` |
| R-23 | 中 | 部分修复 | 健康探针超时摘除 inflight 后残留 goroutine 无上限（已限制单探针并发 2） | `health` + `server/grpc_health` |
| R-24 | 中 | 已修复 | HTTP 重试前无上限缓冲请求体，大请求放大内存 | `client/http` |
| R-25 | 中 | 未修复 | file.HTTPHandler 绕过治理链，缺超时/限流/鉴权与请求体上限 | `file/http` + `server` |
| R-26 | 中 | 未修复 | S3Store 重试/取消存在不可回放与错误映射边界 | `storage/s3` |
| R-27 | 中 | 未修复 | 文件上传超限清理与流式下载错误/停机跟踪不足 | `file` + `storage` + `server` |
| R-28 | 中 | 未修复 | 缓存单飞与失效仅进程内，跨副本可回写过时值 | `cache` |
| R-29 | 中 | 未修复 | MQ 去重/重试/死信状态仅进程内，跨副本无共享结算 | `mq/consumer` |

### R-01 高：锁续租突破任务超时，挂起任务可永久占锁

- 严重度：高
- 状态：已修复
- 当前证据：`internal/pkg/lock/lock.go:257-291` 的 `startRenewal` 以传入
  `ctx` 为父上下文，续租循环和单次续租调用都受其取消/超时约束；
  `internal/pkg/lock/lock.go:310-405` 的 `WithLock` 将 `fn` 放入独立 goroutine，
  在 `ctx.Done()` 时立即返回 ctx 错误，并在 `defer` 中停止续租、取消 `fnCtx`
  并调用 `release(context.WithoutCancel(ctx))` 尽力释放锁。
  `internal/job/scheduler.go:333-338` 创建任务总超时 `deadlineCtx`，
  `scheduler.go:358-377` 将其传给 `WithLock` 并把总超时错误映射为任务失败；
  `scheduler.go:386-388` 的无锁超时路径也由 `runAttemptBounded`
  （`scheduler.go:126-150`）有界等待。测试
  `internal/pkg/lock/lease_test.go:315`（context 结束停止续租并释放）、
  `internal/job/scheduler_r01_test.go:50,97,220`（挂起任务超时/停机释放锁与
  停止续租）覆盖该行为。
- 遗留：超时返回只保证不再续租并释放锁，不终止忽略 ctx 的 `fn` goroutine；
  没有 fencing token 时，旧任务仍可能继续提交副作用，见 R-22。

### R-02 高：MQ 接口没有 ACK/结算边界

- 严重度：高
- 状态：未修复
- 当前证据：`internal/pkg/mq/mq.go:39-44` 的 `Broker` 仍只提供 `Publish`、
  `Subscribe` 返回 channel 和 `Unsubscribe`，没有 Ack/Nack/Settlement；
  `internal/pkg/mq/mq.go:46-50` 定义了 `Subscription` 接口但未被 Broker 或
  Consumer 使用；`internal/pkg/mq/consumer.go:211-265` 在 channel 收到消息后
  执行重试和死信，失败最终只记录日志。`consumer.go:277-316` 的 `deadLetter`
  会把发布失败按 `RetryBackoff` 重试 3 次，`consumer.go:258-264` 仍只在最终
  失败时打一条 `mq dead letter lost` 错误日志；`memory.go:25-27` 的
  `ErrNoSubscriber` 能让发布方识别无订阅者（`memory.go:118-134`），但内存
  投递仍是“收到即消费”的至多一次语义。
- 影响：任何“收到即确认”的真实 Broker 适配器都会在 handler 失败、进程崩溃
  或重启时永久丢消息；反之若适配器推迟确认，`Consumer` 无法表达 handler
  成功/失败时机。内存 Broker 的“重试”只发生在当前进程，死信重试 3 次虽降低
  了丢失概率，但最终失败仍只剩日志，因此当前组合不构成可靠的至少一次消费。
- 建议：把订阅抽象提升为带 settlement/visibility 的 `Subscription`
  （`Receive`/`Ack`/`Nack`/`Extend`），由 Consumer 在 handler 成功、最终失败
  或进入死信后显式结算；至少实现“返回前不 ACK”的适配器契约，并把死信投递
  失败纳入可重试的持久化队列或本地补偿表。

### R-03 高：进程内幂等与跨副本重试组合会重复执行

- 严重度：高
- 状态：未修复
- 当前证据：`internal/pkg/idempotency/idempotency.go:1-7` 声明 Store 仅进程内；
  `idempotency.go:90-100` 在错误且 ctx 取消/超时时删除条目，其余错误仍缓存；
  `cmd/kratos-wsx-layout/providers.go:148-151` 仅创建进程内 Store；
  `internal/pkg/client/client.go:77-96` 与 `internal/pkg/client/http.go:301-307`
  仍允许带 `Idempotency-Key` 的 POST 重试。`idempotency.go:76-86` 的 panic
  清理与 `idempotency.go:62-66` 的等待者重试只改善单进程内恢复，不改变跨副本
  语义。
- 影响：客户端重试可能落到另一副本，该副本没有幂等记录而再次执行写操作；
  leader 在完成副作用后因请求超时/取消返回错误时，条目被删除，后续同 key
  请求也会再次执行。幂等中间件因此只能降低单实例并发重复，不能作为重试与
  跨副本部署下的恰好一次保证。
- 建议：生产写接口使用共享幂等存储（数据库唯一键/Redis/事务表），记录
  `in_progress`/`completed` 状态与请求指纹，并以业务唯一约束兜底；区分
  “可安全重试的失败”和“结果未知/可能已提交”，不要把可能已提交的超时结果
  直接删除。共享存储落地前，客户端不应默认对跨副本写请求重试。

### R-04 高：健康探针 panic 与挂死会拖垮或永久降级就绪状态

- 严重度：高
- 状态：已修复
- 当前证据：`internal/pkg/health/health.go:157-179` 的 `runProbe` 用
  `recover` 将探针 panic 转为 `down` 结果；`health.go:92-103` 让同探针并发
  检查共享在途调用，`health.go:109-129` 在调用方等待结束且 `waiters == 0`
  仍未完成时清空 `entry.inflight` 并取消探针（`health.go:120-123`），后续
  `/readyz`、gRPC Check/Watch 可重新探测；`health.go:166-169` 的探针结果
  只在恢复后写回。gRPC 侧 `internal/server/grpc_health.go:144-167` 使用独立
  的 `shutdownContext()` 有界探针上下文与 `completed` 标记，仅缓存真实完成
  结果，避免调用者取消/停机取消污染缓存；`grpc_health.go:115-142` 等待者
  各自 select 自己的 ctx。测试
  `internal/pkg/health/second_round_test.go:85,140` 与
  `internal/server/grpc_health_test.go:281` 覆盖挂起复查、panic 恢复与取消
  等待者不污染缓存。
- 遗留：被摘除的超时探针 goroutine 无法被 Go 强制终止，忽略 ctx 的探针残留现由
  每探针 `maxProbeInflight=2` 限制（见 R-23），仍可能持续占用少量 goroutine。

### R-05 高：客户端自超时被熔断判定为成功

- 严重度：高
- 状态：已修复。
- 已修复内容：`withClientTimeout` 在客户端自身 `Timeout` 外记录父上下文，
  `mapClientTimeoutError` 仅在父上下文未结束且自身 `ctx.Err()` 为
  `DeadlineExceeded` 时把错误映射为 `errs.GatewayTimeout("UPSTREAM_TIMEOUT", ...)`
  并保留原始 cause（`internal/pkg/client/client.go:54-102`）；调用方取消或父
  deadline 保持原错误语义。HTTP 客户端在 `Do`、重试休眠与 `execute` 返回路径
  使用该映射（`internal/pkg/client/http.go:51-54,105,121,266-273`）；gRPC 客户端
  关闭 Kratos 内置超时、改用 `timeoutMiddleware`/`normalizeErrorMiddleware` 统一
  映射（`internal/pkg/client/grpc.go:42,72-95,200`）。`breaker.DefaultIsSuccessful`
  先按 `*kerrors.Error` 状态码判定（504 计失败、4xx 业务错误不计失败/408/429
  除外），再处理 `context.Canceled`/`DeadlineExceeded`，使自超时计入熔断而调用方
  取消仍不计失败（`internal/pkg/breaker/breaker.go:37-55`）。
- 验证：`TestHTTPClientTimeoutCountsBreakerFailure` 验证连续自超时后熔断打开且
  `errors.Is(err, context.DeadlineExceeded)` 仍成立；
  `TestHTTPClientCallerCancellationNotBreakerFailure` 与 gRPC 超时/取消用例验证
  调用方取消不计失败（`internal/pkg/client/resilience_r05_r24_test.go:158-365`）。
- 影响：下游变慢导致客户端自超时会稳定返回 `504 UPSTREAM_TIMEOUT` 并累计熔断
  失败，调用方主动取消与依赖慢故障已区分。
- 建议：保持回归测试；HTTP 传输层其余原始错误仍未归一化（见 R-06），不要与
  自超时熔断计数混淆。

### R-06 中：HTTP 传输错误未归一为 `errs.Error`

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/client/http.go:83-92` 在重试耗尽后直接返回
  `execute` 的原始错误；`http.go:242-295` 只对 HTTP 状态码和 envelope 做
  `errs` 映射，RoundTrip 的 DNS/连接/TLS/context 错误原样返回。
  `internal/pkg/client/client.go:174-205` 的 `retryableError` 只做可重试分类，
  不负责归一化。对比 `internal/pkg/client/grpc.go:193-231` 对未知错误和 gRPC
  状态统一映射。
- 影响：HTTP 出站网络失败进入服务端 `errs.Server()` 后通常被归一为 500，
  丢失 503/504 与 `CLIENT_UNAVAILABLE`/`CLIENT_TIMEOUT` 语义；调用方无法按
  统一错误 reason 判断是否降级，监控也难以区分依赖不可达与自身内部错误。
  这与包文档“统一映射为 `*errs.Error`”的目标不一致。
- 建议：在 `HTTPClient.Do` 返回前统一归一化传输层错误：区分调用方取消、
  deadline、网络不可达和响应解析/证书错误，分别映射为稳定 reason 并保留
  cause；在重试/熔断内部仍使用原始错误做可重试判断，避免映射后改变策略。

### R-07 中：HTTP 熔断按具体路径隔离，宽故障不聚合

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/client/http.go:297-299` 的 breaker key 为
  `Method + " " + Scheme://Host + Path`；`internal/pkg/breaker/breaker.go:129-158`
  按 key 创建并 LRU 淘汰熔断器，已改为优先淘汰非 open 实例并避免淘汰刚插入项。
- 影响：REST 资源路径包含 ID 时（如 `/v1/todos/{id}`），同一依赖的每个资源
  ID 都有独立熔断器；依赖整体故障时，低流量路径各自达不到阈值，保护失效，
  且高基数路径造成熔断器频繁创建/淘汰。相反，单个热点资源失败只会熔断该
  path，无法隔离同 host 的共同依赖故障。
- 建议：默认按 `scheme+host`（必要时加 method 或路由模板）聚合熔断，保留
  可选的细化维度；对 5xx/超时等依赖级失败共享计数，对业务 4xx 不计失败。
  为淘汰和状态切换增加计数指标，便于发现高基数问题。

### R-08 中：MQ 去重键用业务 Key 独占身份

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/mq/consumer.go:323-341` 优先取 `msg.Key`，为空才用
  `msg.ID`；作用域已包含当前主题与死信原主题 header
  （`consumer.go:331-340`）；`consumer.go:351-379` 对已 resolved 的同 key 消息
  直接跳过；`consumer.go:396-414` 将成功结果在 `DedupeTTL` 内保留。
- 影响：Kafka 等场景通常把 `Key` 设为实体 ID（用于分区顺序），若同一实体
  在 `DedupeTTL` 内产生创建/更新/删除等多个事件，它们会共享去重键，后续事件
  被当作重复静默丢弃。主题与死信原主题隔离只避免跨主题/跨原主题碰撞，不能
  解决同主题同实体多事件丢失。调用方很难从“消息已成功处理”的日志中发现
  数据缺失。
- 建议：把消息身份与分区键分离：去重键默认包含 `Message.ID`，或要求业务
  显式提供 `DedupeKey`/事件类型/版本；若坚持用 `Key` 表示业务幂等键，须在
  类型和文档中明确“同 Key 在 TTL 内只能有一条消息”，并让生产者使用唯一
  业务事件键。

### R-09 中：MQ 重复消息等待阻塞消费 worker

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/mq/consumer.go:351-379` 的 `claimForTopic` 在同一 key
  正在处理时同步等待 `done`；调用发生在 `consumer.go:169-194` 的 worker 循环
  内，worker 在等待结束前不能读取下一条消息；`consumer.go:396-414` 的
  `finishForTopic` 在失败时删除 claim 并关闭 `done`，唤醒等待者重新接管。
- 影响：大量同 key 重复消息会占满 `Concurrency` 个 worker，使其他无关消息
  饥饿；停机时这些等待者要等 leader 完成或因 ctx 取消才退出，增加 Stop
  延迟。若 leader 长耗时，重复流量可把消费吞吐降为零。
- 建议：在 worker 之前做去重路由，或对等待者设置短等待上限后立即跳过/延迟
  重投，而不是占用固定 worker；将 claim 状态与消费 worker 解耦，按 key 串行
  但按 key 独立调度，避免单 key 阻塞全局并发。

### R-10 中：退避无上限/无抖动且可溢出

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/mq/consumer.go:232-241` 使用
  `RetryBackoff << (attempt - 1)` 创建 timer，
  `consumer.go:291-301` 的死信重试同样左移；`internal/job/scheduler.go:342-352`
  使用同样的左移计算；没有最大值、抖动或溢出保护。对比
  `internal/pkg/client/client.go:105-124` 将退避上限固定为 5s（但无抖动）。
- 影响：配置较大重试次数时，移位结果溢出为负 duration，`time.NewTimer`
  立即触发，形成紧凑重试/CPU 风暴；所有实例在同一时刻失败时无抖动重试，
  会造成下游同步尖峰。任务虽有总超时兜底，但 MQ 消费没有总预算。
- 建议：统一实现带最大上限、指数计算防溢出和 jitter 的退避函数；MQ 侧为
  单条消息处理设置总预算或最大退避，超过后直接进入死信/延迟队列；在指标
  中记录 retry 次数和退避时长。

### R-11 中：限流器按中间件链分别创建导致配额叠加

- 严重度：中
- 状态：未修复
- 当前证据：`internal/server/middleware.go:41-75` 中 HTTP 一元、gRPC 一元和
  gRPC 流分别调用 `buildServerMiddlewares`；`middleware.go:118-120` 每次调用
  都执行 `ratelimit.Server(...)`，而 `internal/pkg/ratelimit/ratelimit.go:69-72`
  每次构造新的 `Limiter`（`ratelimit.go:28-43`）。HTTP 在
  `internal/server/http.go:95-98` 使用一元链，gRPC 在
  `internal/server/grpc.go:53-58` 分别安装一元与流链。
  `middleware.go:183-195` 已将 gRPC health/reflection 豁免于限流等治理中间件，
  但不改变各链独立配额。
- 影响：配置 `rate_limit.qps=100` 时，HTTP、gRPC 一元、gRPC 流各自拥有独立
  100 qps 桶，集群入口总配额随传输/服务端链数量放大；仅通过 HTTP 限流无法
  约束 gRPC，容易被切换协议绕过。流式连接只消耗建连时令牌，消息量不受控。
- 建议：在 Wire 中构造共享的命名限流器并注入各链，或明确配置为每链配额并
  在文档/指标中暴露；为流式定义按连接建立或按消息的限流策略；为限流拒绝、
  当前桶状态和不同链标签增加指标。

### R-12 中：停机期间 HTTP readiness 仍可能返回 200

- 严重度：中
- 状态：未修复
- 当前证据：`cmd/kratos-wsx-layout/main.go:56-60` 在 `BeforeStop` 调用
  `ShutdownStreams()`；`internal/server/shutdown.go:68-79` 只设置内部
  `shuttingDown` 并取消流/共享上下文，没有向 HTTP readiness 暴露状态；
  `internal/server/http.go:130-131` 的 `/readyz` 直接调用
  `healthChecker.HTTPHandler(false)`；`internal/pkg/health/health.go:183-212`
  仅按依赖探针结果返回 200/503。gRPC health 因探针上下文派生自
  `shutdownContext()` 且 `runCheck` 在 ctx 取消时返回 `NOT_SERVING`
  （`internal/server/grpc_health.go:119-121,160-166`）。
- 影响：Kubernetes/LB 在实例进入优雅停机窗口时仍可能看到 HTTP `/readyz`
  200 并继续导流，新请求随后被关闭或拒绝，造成 5xx 和排空不干净；HTTP 与
  gRPC 探针行为不一致，排障时难以判断实例是否正在 drain。
- 建议：在 global tracker 增加可查询的 draining 状态（或由 health.Checker
  注入 `shuttingDown` 探针），停机开始即让 HTTP `/readyz` 返回 503、
  gRPC health 返回 NOT_SERVING；保持 `/healthz` 存活语义不因 drain 失败。

### R-13 中：HTTP 流路径硬编码且全局 tracker 不可重置

- 严重度：中
- 状态：未修复
- 当前证据：`internal/server/http.go:139-144` 手动维护
  `streamingHTTPPaths`（当前仅 `/v1/todos/watch`、`/v1/todos/sync`），与
  `internal/server/middleware.go:153-160` 从生成的服务描述动态收集流操作不同；
  `internal/server/shutdown.go:101-112` 使用包级全局 `defaultStreamTracker`，
  `shuttingDown` 一旦置位无复位 API。`http.go:169-188` 的
  `streamLifecycleFilter` 仍只匹配该硬编码 map。缓解部分是：停机后新流会被
  `track` 返回已取消 ctx（`shutdown.go:33-42`），HTTP 返回 503
  （`http.go:178-180`），hijacked 连接通过 `AfterFunc` 关闭
  （`http.go:182-184,232-240`），gRPC 流拦截器也拒绝新流
  （`internal/server/stream.go:42-50`）。
- 影响：新增 HTTP 流式 RPC 若忘记更新硬编码 map，停机时不会被 `trackStream`
  跟踪，长连接只能等 StopTimeout 强制断开（SSE/WS 尤其明显）；同进程内
  多应用/多服务器或集成测试共用全局 tracker 时，一次停机影响其他实例。
- 建议：从生成的服务描述或统一路由注册表派生 HTTP 流路径，移除手工 map；
  将 tracker 绑定到 Server 实例并支持生命周期重置/依赖注入，只在明确的应用
  停止钩子触发实例级 shutdown。

### R-14 中：调度器 Stop 超时与 Start 并发时可能取消新生命周期

- 严重度：中
- 状态：未修复
- 当前证据：`internal/job/scheduler.go:458-502` 的 `Stop` 在超时/取消路径先
  `markStopped(life)`（`scheduler.go:504-508` 将 `active` 置 false），再调用
  `cancelRunning()`（`scheduler.go:468-471,483-488,492-496`）；
  `scheduler.go:427-435` 的 `Start` 看到 `!life.active` 会立即创建并安装新
  `lifecycle`；`scheduler.go:560-573` 的 `cancelRunning` 从共享 `s.life`
  读取并取消，而不是取消传入的 `life`，还会对新生命周期调用 `force()`。
- 影响：Stop 超时后、下一次 Start 或重启并发发生时，旧 Stop 的
  `cancelRunning` 可能取消刚创建的新 `lifecycle`、清空新触发的 force 信号，
  导致新实例被莫名取消或停机等待行为异常；这是低概率但难复现的生命周期
  竞态。
- 建议：让 `cancelRunning(life)` 只操作指定生命周期及其 trigger 集合，或在
  `s.mu` 下原子地完成“标记停止 + 捕获/取消旧生命周期”；Start/Stop 对同一
  Scheduler 的并发语义用状态机或显式 version 约束并补充 -race 测试。

### R-15 中：任务分布式锁只覆盖单次尝试

- 严重度：中
- 状态：未修复
- 当前证据：`internal/job/scheduler.go:342-366` 在每次 attempt 循环内调用
  `lock.WithLock`（`scheduler.go:358-366`），失败后在锁外退避
  （`scheduler.go:343-352`）并再次尝试；`JobOptions` 注释
  （`scheduler.go:31-32`）明确“退避期间不持有分布式锁”；进程内 `localMu`
  （`scheduler.go:325-330`）也只保护本进程。
- 影响：某次尝试已完成部分副作用后返回错误并释放锁，退避期间其他副本可
  接管同一任务执行；随后本副本再次抢锁重试，可能出现跨副本交替执行和重复
  副作用。`leader_lock_enabled` 容易被误解为“整个逻辑任务最多运行一次”，
  实际最多保证“同一时刻一个 attempt”。这与任务重试的至少一次语义叠加会
  放大重复写风险。
- 建议：明确任务契约为至少一次，要求任务实现幂等并使用业务唯一键/分片锁；
  若需要跨重试的互斥，考虑让锁覆盖整个触发（含退避）并配合 R-01 的总时限；
  或者为每次触发生成 run ID，由任务记录执行状态并拒绝重复完成。

### R-16 中：Pool 瞬态过载忙等自旋并全量广播

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/pool/pool.go:164-194` 在 ants 返回
  `ErrPoolOverload` 时以 `runtime.Gosched()` 循环重试最长 100ms
  （`pool.go:172-193`，期间检查 ctx 取消）；`pool.go:238-248` 每次释放槽位
  关闭 notify 通道并广播给所有等待者；`pool.go:196-236` 的等待者
  `select <-notify` 后会竞争重新检查容量。
- 影响：高并发饱和时，多个已获准提交的 goroutine 会同时忙等/自旋，占用
  CPU 并拉长延迟；每次任务完成唤醒全部等待者造成惊群和锁竞争，吞吐下降
  时形成恶性循环。`Submit` 的无超时阻塞等待还会长期占用调用方 goroutine。
- 建议：用显式 FIFO/条件变量或信号量在池内排队，仅在 ants 确认容量拉锯
  明显时短暂退避（带 jitter），避免 `Gosched` 热循环；释放时只唤醒一个或
  按批次唤醒等待者；对队列长度、拒绝数和等待时长暴露指标。

### R-17 中：幂等缓存瞬态 5xx 且先于字段校验

- 严重度：中
- 状态：部分修复
- 当前证据：校验顺序已修复：`internal/server/middleware.go:130-149` 按
  `i18n.Errors` → `validate.Validator` → `idempotency.Server` → `errs.Server`
  装配，其中 `i18n.Errors` 位于幂等外层，校验失败不再写入幂等槽位，回放
  错误按当前请求语言重新翻译。仍存在的问题是
  `internal/pkg/idempotency/idempotency.go:87-100` 除 ctx 取消/超时外，
  任何 `err != nil` 都写入条目并保留到 TTL 过期；`MiddlewareOptions.Fingerprint`
  仍可选默认关闭（`idempotency.go:169-185`）。
-   影响：下游瞬时 503/500 会让同 key 请求在默认 TTL（10 分钟）内一直得到
  相同错误，即使原故障已恢复；默认未启用 `Fingerprint` 时，同 key 但不同
  请求体仍共享同一结果，业务错误也可能被旧结果覆盖。
  客户端重试因此在错误窗口内无效，且幂等表被错误结果占用。
- 建议：区分提交成功、业务确定性 4xx 与瞬态 5xx/依赖错误，默认只缓存成功
  或稳定业务结果（可配置错误缓存策略）；启用请求体摘要绑定 key；继续保留
  校验先于幂等的顺序。

### R-18 中：进程内状态无容量上限，清理在锁内扫描

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/cache/cache.go:44-58` 的 `MemoryStore` 仅在读取
  对应 key 时删除过期项；`cache.go:61-70` 大 value 拷贝在全局写锁内完成；
  `internal/pkg/idempotency/idempotency.go:34-40,56-58,110-120` 的 entries
  无最大条数，每次 `Do` 在锁内全表清理；
  `internal/pkg/mq/consumer.go:48-51,356-359,382-388` 的 seen 同样无上限且
  每次 claim 在锁内全表清理。
- 影响：长期运行且 key/实体基数高时，过期数据长期驻留导致内存持续增长；
  幂等/MQ 清理复杂度随历史 key 数线性上升，在高频路径持锁扫描形成尾延迟
  尖刺。攻击者或异常流量可用大量唯一 key 放大内存与锁竞争，造成拒绝服务。
- 建议：引入最大条目数/LRU 或底层 TTL 存储淘汰、后台分片清理或时间轮；
  明确单条 key/value 大小上限；避免在全局锁内复制大对象；为条目数、清理
  耗时和淘汰数增加指标与告警。

### R-19 中：弹性控制面缺少统一指标与尝试维度日志

- 严重度：中
- 状态：未修复
- 当前证据：`internal/job/scheduler.go:184-186` 定义了 jobs runs/duration
  指标（`scheduler.go:327,369,382,393,411` 记录状态），但客户端重试循环
  （`internal/pkg/client/http.go:242-266`）日志不含 attempt、retry 或熔断
  状态；`internal/pkg/cache/cache.go:123-126` 仅提供 OnError 回调；
  `internal/pkg/mq/consumer.go:258-264,306-312` 死信丢失/发布失败只有日志；
  `pool`、`ratelimit`、`lock` 自身无 OTel 指标导出；新增
  `storage`/`file` 也无重试、分片中止、截断或超限指标。
- 影响：线上难以量化重试放大倍数、熔断打开/半开次数、缓存降级率、锁续租
  失败、MQ 重试/死信/重复跳过、池饱和、限流拒绝与文件传输失败；故障通常
  只能通过最终 5xx 和人工检索日志发现，难以做容量规划和告警。
- 建议：为关键状态转换定义统一指标：`client_retry_total{operation,attempt}`、
  `breaker_state{key,state}`、`cache_errors_total`、`lock_renew_failures_total`、
  `mq_consume_retry_total`/`dead_letter_total`/`duplicate_skip_total`、
  `pool_waiting`/`overload_total`、`ratelimit_rejected_total`、
  `storage_operations_total{op,outcome}` 与 `file_transfer_bytes`；请求日志
  统一带 attempt、outcome、circuit state，并对高基数 key 做受控标签。

### R-20 低：缓存读路径存在全局互斥与同 key 串行化

- 严重度：低
- 状态：未修复
- 当前证据：`internal/pkg/cache/cache.go:44-58` 的 `MemoryStore.Get` 使用
  写锁 `Lock`（为原子清理过期项）；`cache.go:61-70` 的 `Set` 在持锁期间复制
  value；`cache.go:175-238` 在 `GetOrLoad` 入口先获取 per-key gate
  （`cache.go:180-190`），再读取缓存，命中读也不能绕过 gate。gate 引用计数
  清理（`cache.go:262-302`）避免了 map 泄漏，但不改变串行化热点。
- 影响：MemoryStore 的所有 key 共享一把锁，大 value 或高频缓存命中时其他
  key 被阻塞；同一 key 的热点在 gate 上串行，即使只是命中读取也不能并发
  读取，单 key 高并发延迟放大。
- 建议：MemoryStore 改为按 key 分片锁或读写锁 + 安全过期策略，读路径避免
  全局写锁；只在 miss 回源时使用 per-key 单飞，命中读不进入 gate；value
  深拷贝移到锁外或采用只读引用计数/不可变字节。

### R-21 低：MQ Consumer 停止后不可直接重启

- 严重度：低
- 状态：未修复
- 当前证据：`internal/pkg/mq/consumer.go:104-139` 的 `Start` 结束时对订阅
  调用 `broker.Unsubscribe` 关闭 channel，但保留 `c.subs` 中的旧 channel
  （`consumer.go:118` 复制旧列表）；再次 `Start` 会复制同一批已关闭 channel，
  worker 在 `consumer.go:187-191` 读到 closed channel 后全部退出，之后只
  等待新的 stop/ctx 信号。
- 影响：若 kratos.Server 或测试在同一 Consumer 上执行 Stop/再 Start，消费者
  表面启动成功但不再消费任何消息，且无错误提示；对嵌入式运行或热重启场景
  是静默失效。
- 建议：启动时重新向 Broker 订阅并更新 channel，或让 `Start` 消费局部
  订阅句柄且结束后清空/标记不可重启；明确返回 `ErrAlreadyStopped` 或在
  `Stop` 后拒绝 `Start`，并用测试锁定生命周期契约。

### R-22 高：超时/停机后任务 goroutine 仍在运行且锁已提前释放，缺 fencing

- 严重度：高
- 状态：未修复
- 当前证据：`internal/pkg/lock/lock.go:317-406` 的 `WithLock` 在独立 goroutine
  中执行 `fn`（`lock.go:378-389`），`select` 收到 `ctx.Done()` 时直接返回
  ctx 错误（`lock.go:390-400`），随后 `defer` 取消 `fnCtx` 并调用 `release`
  （`lock.go:362-377`），注释也承认 `fn` 的 goroutine 可能仍在运行
  （`lock.go:310-314`）。`internal/job/scheduler.go:325-330` 的 `localMu` 在
  `wrapJob` 返回时释放，而 `scheduler.go:126-150` 的 `runAttemptBounded`
  同样在 ctx 结束时返回并让 `fn` goroutine 继续运行；
  `scheduler.go:358-366` 将 `deadlineCtx` 传给 `WithLock`。
- 影响：任务超时或停机超时后，调度器已返回并释放进程内互斥与分布式锁，但
  忽略 ctx 的旧任务仍可能在写数据库、调用下游或提交副作用；下一次 cron
  触发/Trigger 可在同进程与旧 goroutine 重叠执行，其他副本也可立即抢到
  分布式锁，形成双写。恢复后的旧任务若继续提交，还会覆盖新执行结果；当前
  没有 fencing token 或资源版本条件写来拒绝对旧租约的写入。
- 建议：引入 fencing token/单调租约 epoch，在存储层用条件写（版本/epoch
  校验）拒绝过期持有者的提交；任务在提交前校验租约仍有效或在每个 attempt
  携带 run ID；跟踪并限制被放弃的超时 goroutine（指标与告警），要求任务
  实现响应 ctx；若必须保证互斥，应等 fn 退出或让锁自然过期而不是在旧任务
  仍运行时主动释放。

### R-23 中：健康探针超时摘除 inflight 后残留 goroutine 无上限

- 严重度：中
- 状态：部分修复。
- 已修复内容：`Checker` 为每个 `probeEntry` 增加 `running` 计数与
  `maxProbeInflight=2` 常量（`internal/pkg/health/health.go:17-19,34-38`）；
  启动新探针前若 `entry.running >= maxProbeInflight` 则不再新建 goroutine，
  直接返回 `down`/`probe still running` 结果（`health.go:97-112`）；探针完成
  时递减 `running`（`health.go:183-189`）。测试
  `TestCheckerBoundsResidualProbes` 验证达到上限后不再调用探针，释放后恢复
  （`internal/pkg/health/second_round_test.go:288-335`）。
- 仍存在：每个忽略 ctx 的探针仍可残留最多 2 个 goroutine，连续/长期挂死不会
  被强制终止或退避冷却；没有残留调用数、超时次数或最后成功时间指标；
  `probe.Check(ctx)` 仍同步执行且依赖实现遵守 ctx（`health.go:157-176`）。
- 影响：高频健康检查导致的 goroutine 无限增长已收敛为上界 2，但长期挂死仍
  占用每个探针最多 2 个 goroutine，且无退避/可观测手段。
- 建议：增加连续超时后的冷却退避与残留/超时指标；为探针实现提供可中断的
  客户端超时或子进程/隔离执行；保持 `maxProbeInflight` 回归测试。

### R-24 中：HTTP 重试前无上限缓冲请求体，大请求放大内存

- 严重度：中
- 状态：已修复。
- 已修复内容：`Options.MaxRetryBodyBytes` 增加可重试请求体缓冲上限，`<=0`
  使用默认 `1MiB`（`internal/pkg/client/client.go:48-50`、
  `internal/pkg/client/http.go:23,316-321`）；`ContentLength` 已知超限时不缓冲
  并禁用本次重试，未知长度通过 `io.LimitReader(..., limit+1)` 探测，超限时用
  `combinedReadCloser` 把已读前缀与原 body 重新组合、保留原 Close 并禁用重试
  （`http.go:62-94,323-327`）。读取失败会关闭原 body 并返回 `HTTP_REQUEST_BODY`。
- 验证：`TestHTTPRetryBodyLimit` 覆盖默认/自定义/负值上限、已知长度超限只发送
  一次且 body 完整关闭、未知长度超限重组重放一次、未超限可重试、读取失败关闭
  body（`internal/pkg/client/resilience_r05_r24_test.go:21-156`）。
- 影响：可重试的大请求不再被完整复制到内存，内存放大被默认 1MiB 上限约束。
- 建议：保持回归测试；后续可在指标中记录缓冲字节数与跳过重试次数。

### R-25 中：file.HTTPHandler 绕过治理链，缺超时/限流/鉴权与请求体上限

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/file/http.go:95-141` 的 `Upload` 直接循环
  `multipart.Reader.NextPart` 并流式交给 `Service.Upload`，未使用
  `http.MaxBytesReader` 或总请求体/part 数量上限；`http.go:143-181` 的
  `Download` 直接调用 `ServeContent` 或 `io.Copy`，没有请求超时。
  `internal/server/http.go:91-99` 设置 `http.Timeout(0)` 显式关闭服务级超时，
  一元超时只由 `internal/server/middleware.go:197-226` 的业务中间件施加；
  `file.HTTPHandler` 作为 `HandleFunc` 注册时只经过 HTTP Filter 链
  （`server/http.go:61-90`），不会进入生成 RPC 的鉴权、限流、幂等、校验与
  超时中间件；`server/http.go:139-144` 的 `streamingHTTPPaths` 只包含两个
  Todo 流路径，文件路由不在停机跟踪内。
- 影响：匿名、未限流、无请求超时的上传/下载接口可被慢速连接、高频请求或
  大体积 multipart（尤其是非目标字段/前置 part）长期占用连接与 CPU；下载
  可耗尽出口带宽；上传/下载不受超时与幂等策略保护。长传输不会被
  `ShutdownStreams` 取消，实例停机时最多等待 `StopTimeout`（`cmd/kratos-wsx-layout/main.go:26-27`
  的 15s）后被强制断开。
- 建议：为文件处理器显式包装鉴权、限流、审计与读写超时，或提供基于 Kratos
  中间件的注册适配；上传使用 `MaxBytesReader` 或按 `MaxSize` 加 multipart
  开销限制总请求体，并限制 part 数量/头部大小；下载设置写超时，上传设置读
  超时；将文件路由纳入实例级停机跟踪或显式 drain；补充上传字节、拒绝、
  超时和活跃连接指标。

### R-26 中：S3Store 重试/取消存在不可回放与错误映射边界

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/storage/s3.go:156-181` 的 `Put` 仅当 reader 实现
  `io.ReadSeeker` 时包装为保留 Seek 的 `contextReadSeeker`（`s3.go:183-201`），
  从而支持 SDK 重试回卷；`s3.go:168-175` 对只实现 `io.Seeker` 的 reader 会
  计算大小但不包装 ReadSeeker，非 Seek reader 以未知大小（-1）流式上传，
  SDK 重试时无法倒带（`s3.go:203-226` 探测失败也回退 -1）。`s3.go:52-53`
  与 `s3.go:106-108` 规定 `MaxRetries=0` 使用 SDK 默认值、负值报错，调用方
  无法显式关闭 SDK 重试，也没有总重试预算。`s3.go:228-241` 的 `Get` 返回
  未包装的底层读取流，`minioBackend.getObject`（`s3.go:413-424`）在
  `GetObject(ctx)` 后调用无 ctx 参数的 `obj.Stat()`；`List`
  （`s3.go:294-314`）直接返回底层错误，未经过 `mapS3Error`
  （`s3.go:370-390`）。`s3.go:401-411` 的 `minioBackend.putObject` 依赖 SDK
  在失败时清理分片，无显式 `AbortMultipartUpload` 或失败观测。
- 影响：非 Seek 流或仅实现 Seeker 的上传在分片失败/网络抖动时无法重放，
  重试只会失败或读到已消费的流；`Put` 失败/ctx 取消后的未完成分片清理完全
  依赖 SDK，缺少显式 abort 与生命周期策略时可能残留分片和计费。未知/过大的
  重试预算可能拉长调用耗时且无法由 `MaxRetries` 关闭；`Get` 返回流后续读取
  与 `Stat` 的取消传播依赖 SDK 实现，调用方取消不一定及时中断阻塞读取；
  `List` 等错误形态与 `LocalStore`/`ObjectStore` 契约不一致。
- 建议：明确可重试前提（仅可 Seek reader 或先把不可 Seek 流落到临时文件/
  有界缓冲），并对未知大小流设置上限；提供显式禁用 SDK 重试的语义并叠加
  调用级总超时/重试预算；为 Get 返回流逐次检查 ctx 或使用带上下文的包装，
  `Stat` 使用传入 ctx；统一 `List`/预签名/桶操作错误映射，并显式调用
  AbortMultipartUpload/配置桶生命周期与失败指标。

### R-27 中：文件上传超限清理与流式下载错误/停机跟踪不足

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/file/file.go:313-321` 将 `limitReader` 交给
  `store.Put`，`file.go:337-364` 在超过 `MaxSize` 时返回 `ErrFileTooLarge`，
  依赖 `ObjectStore` “失败不提交半成品”契约（`internal/pkg/storage/storage.go:36-45`）。
  `LocalStore.Put` 会在拷贝/关闭失败时删除临时文件
  （`storage.go:466-479`），但 `S3Store` 只依赖 SDK `PutObject` 返回错误
  （`s3.go:401-411`），没有显式分片 abort。`internal/pkg/file/http.go:120-129`
  在 `Service.Upload` 失败后关闭当前 part 并立即写错误响应，未 drain 剩余
  请求体；`http.go:143-181` 的非 Seek 下载在 `http.go:180` 用
  `_, _ = io.Copy(w, rc)` 忽略写入/读取错误，未区分客户端断连与后端读取
  失败，也没有日志或指标；`defer` 仅在 `http.go:162` 保证关闭读取流，
  文件路由不在 `streamTracker`（`server/http.go:139-144,169-188`）内。
- 影响：`S3Store` 上传超限或客户端取消时是否中止未完成分片、错误是否能被
  `errors.Is(err, ErrFileTooLarge)` 识别并映射为 413 依赖 SDK 包装方式，
  失败时可能返回 500 或残留分片。下载过程中客户端断连或存储流读错被吞掉，
  只表现为截断响应且无任何告警；超限提前返回后客户端可能继续发送请求体，
  影响连接复用；长下载/大上传无法被 `ShutdownStreams` 取消，停机依赖 15s
  强制超时。
- 建议：在 `ObjectStore` 层明确取消、abort 与错误包装契约（S3 显式
  `AbortMultipartUpload`，保留 `%w` 以便 `errors.Is` 识别 `ErrFileTooLarge`）；
  HTTP 下载检查并记录 `io.Copy`/写错误（区分断连与存储错误），设置读写
  超时并响应请求取消；上传限制总请求体并对失败请求 drain/关闭策略；将文件
  传输纳入停机跟踪或显式生命周期管理，补充超限、abort、截断与耗时指标。

### R-28 中：缓存单飞与失效仅进程内，跨副本可回写过时值

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/cache/cache.go:18-22` 的 `Store` 仅提供
  `Get`/`Set`/`Delete`；`cache.go:175-238` 的 `GetOrLoad` 依赖进程内 gate
  串行化并直接回源写回，多副本之间没有共享单飞；`cache.go:249-260` 的
  `Invalidate` 只删除当前 Store 中对应 key 并等待本地 gate，接口没有版本号、
  条件写、删除广播或 CAS；`MemoryStore`（`cache.go:44-58`）本身也是进程内。
- 影响：多副本部署下 `Invalidate` 只删除一个副本，其他副本在 TTL 内继续
  返回旧值；并发失效/回源交错时，旧 loader 结果可能在失效后被写回，跨副本
  没有版本条件写兜底，导致缓存与数据库长期不一致；热点 key 失效时各副本
  各自回源，放大数据库压力。
- 建议：在 Store 接口补充版本/CAS 或删除广播（例如带修订号的 key、Redis
  版本校验），`Invalidate` 配合版本条件写回；共享单飞（分布式锁/Redis 占位）
  或明确把多副本一致性作为业务前置条件并限制 TTL；为命中、回源、失效、
  陈旧写回增加指标。

### R-29 中：MQ 去重/重试/死信状态仅进程内，跨副本无共享结算

- 严重度：中
- 状态：未修复
- 当前证据：`internal/pkg/mq/consumer.go:48-51` 将 `seen` 与 `claimSeq` 定义
  为 Consumer 实例内存字段；`consumer.go:351-379` 的 `claimForTopic` 只检查
  本地 map，`consumer.go:396-414` 的 `finishForTopic` 只在本地保留
  `DedupeTTL`；`consumer.go:104-139` 每个 Consumer 独立向 Broker 订阅并
  启动 worker；`internal/pkg/mq/memory.go:107-135` 的 `Publish` 向主题下
  每个订阅者广播消息，没有消费组/位点/共享结算抽象；
  `consumer.go:323-341` 的去重键虽然是主题作用域，但状态不跨进程共享。
- 影响：多副本各自订阅同一主题时同一条消息可被多个副本同时处理；本地
  `DedupeTTL` 到期或进程重启后，重复消息会重新执行；与 R-02 的无 ACK
  问题叠加，跨副本部署无法实现至少一次消费加去重，死信和重试状态不可
  恢复，等待者只在单进程内协同。
- 建议：生产 Broker 适配器提供消费组、位点与 ACK/结算，把去重键及执行
  结果放入共享存储（Redis/数据库唯一键，带 TTL 与状态机）；消费者重启时
  按位点恢复，与 R-02 的 `Subscription` 结算契约一起设计；在文档与配置中
  明确内存 Broker/去重只适用于单实例。

## 权衡

- **非阻塞快速失败 vs 不丢工作**：`MemoryBroker.Publish`、限流和任务重叠
  都选择快速返回/丢弃/跳过，以保护发布方、入口和调度器不被慢依赖拖垮；
  代价是需要业务显式重试、队列或补偿。可靠性要求高的路径不能只依赖这些
  非阻塞默认值。
- **进程内单飞/幂等 vs 共享一致性**：per-key gate、幂等 Store 和 MQ 去重表
  实现简单、无外部依赖，适合单实例和测试；一旦多副本部署，它们只能减少
  本地重复，无法提供全局互斥或提交幂等，缓存失效/回源也会出现跨副本陈旧
  写回（R-28/R-29）。模板应把“需要跨实例时必须替换存储/适配器”作为架构
  前置条件，而不是运行期调优项。
- **自动续租 vs 超时边界**：续租让长任务不因固定 TTL 中断；R-01 修复后
  续租受任务总时限约束，不会再无限占锁，但超时返回仍不终止旧 goroutine，
  R-22 的 fencing token 与条件写仍是防止旧任务提交的关键，不能把“释放锁”
  等同于“任务已停止”。
- **重试计入熔断 vs 放大失败**：每次重试都经过熔断器可以更快保护故障依赖，
  但一次调用可能贡献多次失败计数，阈值语义变成“尝试失败数”而非“请求
  失败数”；需要按业务定义阈值并在指标中区分请求与尝试。客户端自超时现已
  映射为 504 并计入失败（R-05），调用方取消/父 deadline 仍不计失败，错误可重试
  判定与熔断状态保持分层。
- **长连接立即取消 vs 优雅完成**：`ShutdownStreams` 优先保证在 StopTimeout
  内停机，主动取消流会让客户端看到取消/断连；若业务要求流内消息完整交付，
  需要显式的 drain/续传协议，而不能只依赖进程停机钩子。文件上传下载未纳入
  跟踪时只能等 StopTimeout 强制断开（R-25/R-27）。
- **健康探针单飞缓存 vs 新鲜度与隔离**：单飞和 250ms 缓存减少探针风暴；
  R-04 已让 panic/超时不再永久占位且不污染缓存，R-23 已通过每探针
  `maxProbeInflight=2` 限制残留 goroutine 增长，但仍需退避、指标与可中断探针
  来彻底消除挂死占用。
- **内存状态简单 vs 资源有界**：当前 map 清理依赖访问触发，单实例小流量
  足够；高基数或突发流量下需要容量上限、分片清理和拒绝策略，否则可靠性
  组件本身会成为内存/延迟故障源。
- **S3 流式/分片上传 vs 可回放与取消**：S3Store 让大对象直接复用 SDK
  分片上传与重试，代价是只有可 Seek reader 能回放，非 Seek 流失败重试
  受限，分片清理与取消依赖 SDK（R-26/R-27）。需要可重试上传时应优先
  提供 Seekable/临时文件或预签名流程。
- **net/http 文件处理器 vs 统一治理链**：`file.HTTPHandler` 作为标准
  handler 注册很灵活，但不经过业务中间件链，超时/限流/鉴权/幂等与停机
  跟踪需由接入方显式补齐（R-25）。

## 非目标

- 不修改任何实现代码、生成文件、配置、README、CHANGELOG 或其它文档。
- 不评审具体业务用例的正确性、数据库 schema/迁移策略和 SQL 性能。
- 不覆盖安全审计（认证、授权、加密、密钥管理）与合规要求；仅在错误文本
  可能泄露依赖细节或文件入口缺少治理时提示风险。
- 不设计具体的生产 Broker、分布式锁、共享幂等存储或 S3 桶策略/生命周期
  实现，只给出接口边界与语义要求。
- 不进行基准测试、容量测算或 SLO 设定；严重度为基于代码语义的工程判断，
  上线前应结合压测与故障注入校准。
- 不把已有包文档中的 API 行为逐项复述；实现变更后应以代码与包文档为准。

## 相关文件

- 客户端与熔断：`internal/pkg/client/client.go`、`internal/pkg/client/http.go`、
  `internal/pkg/client/grpc.go`、`internal/pkg/breaker/breaker.go`、
  `internal/pkg/response/response.go`
- 缓存：`internal/pkg/cache/cache.go`
- 锁与租约：`internal/pkg/lock/lock.go`
- 幂等：`internal/pkg/idempotency/idempotency.go`、
  `cmd/kratos-wsx-layout/providers.go`、`internal/server/middleware.go`
- 消息队列：`internal/pkg/mq/mq.go`、`internal/pkg/mq/memory.go`、
  `internal/pkg/mq/consumer.go`
- 调度器：`internal/job/scheduler.go`、`cmd/kratos-wsx-layout/jobs.go`、
  `configs/config.yaml`
- Worker 池：`internal/pkg/pool/pool.go`
- 限流：`internal/pkg/ratelimit/ratelimit.go`
- 健康检查与停机：`internal/pkg/health/health.go`、
  `internal/server/shutdown.go`、`internal/server/http.go`、
  `internal/server/grpc.go`、`internal/server/grpc_health.go`、
  `internal/server/stream.go`、`cmd/kratos-wsx-layout/main.go`
- 对象存储与文件：`internal/pkg/storage/storage.go`、
  `internal/pkg/storage/s3.go`、`internal/pkg/file/file.go`、
  `internal/pkg/file/http.go`
- 相关文档：`docs/packages/client.md`、`docs/packages/cache.md`、
  `docs/packages/lock.md`、`docs/packages/idempotency.md`、
  `docs/packages/mq.md`、`docs/packages/job.md`、`docs/packages/pool.md`、
  `docs/packages/ratelimit.md`、`docs/packages/health.md`、
  `docs/packages/storage.md`、`docs/packages/file.md`、
  `docs/configuration.md`、`AGENTS.md`
