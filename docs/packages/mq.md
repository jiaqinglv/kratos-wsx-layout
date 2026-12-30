# `internal/pkg/mq`

## 概述

`internal/pkg/mq` 提供与具体消息队列产品解耦的消息抽象与内置实现：

- 统一消息模型 `Message`，支持深拷贝 `Clone`。
- 可替换的 `Publisher` / `Broker` 接口，以及抽象的 `Subscription` 句柄接口。
- 进程内实现 `MemoryBroker`：按主题广播、每个订阅者有界队列、非阻塞背压、关闭与
  退订、trace 传播。
- `Consumer` 实现 Kratos `transport.Server`，封装订阅、并发消费、指数退避重试、
  死信投递与重试告警、按主题作用域的幂等去重、leader 等待接管、panic 恢复、
  优雅停止与 OTel trace 透传；默认作为额外 `transport.Server` 接入 `cmd/kratos-wsx-layout`。

该包用于开发、测试和作为生产 Broker 适配器的参考实现；本身不提供持久化、ACK、
消费位点或跨进程投递。

## 配置

### 配置 Proto 与 YAML（`conf.MQ`）

`internal/conf/conf.proto` 中的 `MQ` 消息：

| 字段 | 默认值（`configs/config.yaml`） | 说明 |
|---|---:|---|
| `enabled` | `false` | 是否启用示例内存 Broker 消费者 |
| `kind` | `memory` | 当前仅支持 `memory` |
| `concurrency` | `4` | 每个主题的消费并发数 |
| `max_retries` | `3` | 消费失败最大重试次数（不含首次执行） |
| `retry_backoff` | `0.2s` | 重试退避基数（Protobuf Duration 用秒后缀） |
| `dead_letter_topic` | `dead-letter` | 超过重试后投递的死信主题 |

启动校验 `validateMQ`：`enabled=false` 时跳过；启用时 `kind` 必须为空或
`memory`，`concurrency > 0`，`max_retries >= 0`。

### `ConsumerOptions` 与默认值

| 字段 | 类型 | 默认值 | 说明 |
|---|---|---|---|
| `Concurrency` | `int` | `1`（`<= 0` 时） | 每个订阅主题启动的消费 goroutine 数 |
| `MaxRetries` | `int` | `0`（`< 0` 时） | 首次执行之外的最大重试次数 |
| `RetryBackoff` | `time.Duration` | `100ms`（`<= 0` 时） | 重试退避基数 |
| `DeadLetterTopic` | `string` | 空（不投递死信） | 失败消息投递的目标主题 |
| `DedupeTTL` | `time.Duration` | `5m`（`<= 0` 时） | 成功去重记录的保留时长 |
| `Logger` | `*slog.Logger` | `slog.Default()` | 消费者日志 |

`NewConsumer(nil, opts)` 会自动创建新的 `MemoryBroker`；消费者内部同时把该
`broker` 作为 `Publisher` 用于死信投递，未暴露单独注入 `Publisher` 的选项。

### `MemoryBroker` 常量

- 每个订阅者的 channel 缓冲容量固定为 `subscriberBuffer = 256`；固定使用
  `log/slog` 与 OTel 全局 `TracerProvider`、`TextMapPropagator`。

## API

### 消息与接口

```go
type Message struct {
	ID        string
	Topic     string
	Key       string
	Payload   []byte
	Headers   map[string]string
	Timestamp time.Time
}

func (m Message) Clone() Message

type Handler func(ctx context.Context, msg Message) error

type Publisher interface {
	Publish(ctx context.Context, msg Message) error
}

type Broker interface {
	Publisher
	Subscribe(topic string) (<-chan Message, error)
	Unsubscribe(topic string, ch <-chan Message)
}

type Subscription interface {
	Messages() <-chan Message
	Close() error
}
```

- `Clone` 深拷贝 `Payload` 与 `Headers`（结果中的 `Headers` 总是非 nil map）。
- `Subscription` 仅定义抽象句柄接口；内置 `MemoryBroker.Subscribe` 返回原始
  `<-chan Message`，包内没有默认实现，供外部适配器选用。

### `MemoryBroker`

```go
func NewMemoryBroker() *MemoryBroker
func (b *MemoryBroker) Publish(ctx context.Context, msg Message) error
func (b *MemoryBroker) Subscribe(topic string) (<-chan Message, error)
func (b *MemoryBroker) Unsubscribe(topic string, ch <-chan Message)
func (b *MemoryBroker) Close() error
```

### `Consumer`（`transport.Server`）

```go
func NewConsumer(broker Broker, opts ConsumerOptions) *Consumer
func (c *Consumer) Subscribe(topic string, handler Handler) error
func (c *Consumer) Start(ctx context.Context) error
func (c *Consumer) Stop(ctx context.Context) error
```

`Subscribe` 必须在 `Start` 之前调用；`handler == nil` 返回错误。`Start` 阻塞直到
传入 `ctx` 取消或 `Stop` 被调用，返回 `nil`。`Stop` 在 `Start` 前调用是安全的，
返回 `nil`。

## 示例

### 发布与直接订阅

```go
broker := mq.NewMemoryBroker()
defer broker.Close()

ch, err := broker.Subscribe("todo.events")
if err != nil {
	return err
}

if err := broker.Publish(ctx, mq.Message{
	Topic:   "todo.events",
	Key:     todoID, // 可选，用于消费端幂等去重
	Payload: payload,
	Headers: map[string]string{"source": "todo"},
}); err != nil {
	// 可能为 ErrNoSubscriber、ErrSubscriberFull 或 broker 已关闭
	return err
}

select {
case msg := <-ch:
	// msg.ID 与 msg.Timestamp 已自动补全，msg.Headers 含 trace 传播头
case <-ctx.Done():
}

broker.Unsubscribe("todo.events", ch)
```

### 使用 Consumer

```go
broker := mq.NewMemoryBroker()
consumer := mq.NewConsumer(broker, mq.ConsumerOptions{
	Concurrency:     4,
	MaxRetries:      3,
	RetryBackoff:    200 * time.Millisecond,
	DeadLetterTopic: "dead-letter",
	Logger:          logger,
})

err := consumer.Subscribe("todo.events", func(ctx context.Context, msg mq.Message) error {
	logger.InfoContext(ctx, "consume todo event",
		slog.String("id", msg.ID),
		slog.String("key", msg.Key),
	)
	return handleTodoEvent(ctx, msg.Payload)
})
if err != nil {
	return err
}

// 作为 Kratos transport.Server 启动：Start(ctx) / Stop(ctx)
```

### 死信消费

```go
_ = consumer.Subscribe("dead-letter", func(ctx context.Context, msg mq.Message) error {
	original := msg.Headers["x-mq-original-topic"]
	reason := msg.Headers["x-mq-error"]
	return storeDeadLetter(ctx, original, reason, msg.Payload)
})
```

## 行为、并发与错误语义

### `Message` 处理与 trace

- `MemoryBroker.Publish` 开始时 `Clone` 消息；若 `ID` 为空则生成
  `时间戳(纳秒格式)-递增序号` 的唯一 ID（`newMessageID`），若 `Timestamp` 为零则
  设为当前时间。调用方传入的 `Message` 值不会被原地修改。
- 发布时创建 Producer span `mq.publish <topic>`，属性包含 `messaging.system=memory`、
  目标主题与消息 ID；`otel.GetTextMapPropagator().Inject` 将传播头写入
  `msg.Headers`（例如 `traceparent`）。
- 每个订阅者收到的是再次 `Clone` 的副本，互不共享可变数据。
- `Consumer.handle` 从 `msg.Headers` 用全局 propagator `Extract` 出父上下文，创建
  Consumer span `mq.process <topic>`；消息缺少 `Headers` 时先初始化为空 map。
  Handler 的上下文同时继承自 `Start` 的上下文与提取出的 trace 上下文。

### `MemoryBroker`

- **订阅**：`Subscribe(topic)` 在 Broker 未关闭时创建容量 256 的 channel 并登记。
  已关闭 Broker 返回普通错误（`mq: broker is closed`）。
- **发布**：先复制当前主题订阅者快照再投递。使用非阻塞 `trySend`；每个订阅者
  独立队列，慢消费者不会阻塞发布方、其他订阅者或退订。
  - 无订阅者 → 包装返回 `ErrNoSubscriber`（`errors.Is` 可识别）。
  - 某个订阅者队列满 → 跳过该订阅者并收集包装 `ErrSubscriberFull`；其余订阅者
    仍会收到消息。即使其他订阅者成功，只要存在满队列，也会返回由 `errors.Join`
    合并的 `ErrSubscriberFull` 错误。
  - 订阅者在快照后已退订/关闭 → 静默跳过；若最终没有任何投递且没有满队列错误
    （包括所有订阅者都已关闭）→ 返回 `ErrNoSubscriber`。
  - Broker 已关闭 → 返回普通错误 `mq: broker is closed`。
- **退订**：`Unsubscribe(topic, ch)` 按 channel 身份查找订阅者，从主题 map 移除，
  然后关闭 channel；不匹配的 channel、未知主题均为空操作。关闭使用独立锁，
  不会被满队列或慢消费者阻塞。
- **关闭**：`Close()` 幂等，标记关闭并关闭所有订阅者 channel；关闭后
  `Subscribe` 和 `Publish` 返回错误，已有 channel 可读到关闭。
- **并发安全**：订阅者集合由 Broker 读写锁保护；单个订阅者状态由独立锁保护，
  `trySend` 与 `close` 之间不会向已关闭 channel 发送而 panic。已投递到 channel
  缓冲但未被读取的消息在退订/关闭时仍留在缓冲中，直到读取方排空并观察到关闭。

### `Consumer` 生命周期

- `NewConsumer` 应用默认值；`Subscribe` 调用 `broker.Subscribe` 获取 channel 并
  追加到内部列表，必须发生在 `Start` 前（`Start` 启动时复制订阅列表）。
- `Start(ctx)`：
  1. `ctx == nil` 使用 `context.Background()`。
  2. 创建内部可取消上下文 `startCtx`、停止信号 `stopCh`、`sync.Once` 与 `done`。
  3. 为每个订阅按 `Concurrency` 启动消费 goroutine，共享 `WaitGroup`。
  4. 阻塞等待 `ctx.Done()` 或 `stopCh`。
  5. `wg.Wait()` 等待所有在途 handler 结束；期间优雅 `Stop` 不取消在途上下文。
  6. 取消 `startCtx`，对所有订阅调用 `broker.Unsubscribe` 关闭订阅，关闭 `done`，
     返回 `nil`。
- `Stop(ctx)`：
  - 在 `Start` 前调用（无 `cancel`）直接返回 `nil`。
  - 通过 `stopOnce` 关闭 `stopCh`（幂等）；`ctx == nil` 转为 `Background`。
  - 等待 `done`：正常完成返回 `nil`；若等待的 `ctx` 先结束（超时/取消），调用
    内部 `cancel()` 取消处理中上下文并返回 `ctx.Err()`。
  - 消息通道在 `Start` 收尾时才真正退订；但 worker 在每轮循环先以非阻塞方式检查
    `ctx.Done()` 与 `stopCh`，停机时不会继续排空 channel 中已缓冲的消息，只等待
    已开始在途的 handler 完成。
- `consume` 循环先非阻塞检查停止信号，再在第二个 `select` 中监听 `ctx.Done()`、
  `stopCh` 与消息 channel；channel 关闭时 worker 返回。

### 重试与死信

- 每条消息先在去重表中 claim；成功后进入执行循环 `attempt = 0..MaxRetries`：
  - `attempt > 0` 时等待 `RetryBackoff << (attempt - 1)`（指数退避）；退避期间
    上下文取消立即返回。
  - 每次调用 `invokeHandler`；handler 返回错误则继续下一次尝试，成功则标记完成、
    释放去重 claim（成功）并返回。
  - handler 内 panic 被 `invokeHandler` 恢复并转换为错误
    `mq: handler panicked: <value>`，按普通失败进入重试/死信流程。
- 所有尝试失败后：
  - 记录 span 错误与 `Error` 日志（`topic`、`id`、`error`）。
  - 若配置了 `DeadLetterTopic`，构造死信消息：克隆原消息，`Topic` 改为死信主题，
    `ID` 清空（发布时由 Broker 重新生成），保留 `Key`/`Payload`/原 `Headers`，
    并写入 `x-mq-original-topic` 与原错误 `x-mq-error`。
  - 死信发布最多尝试 `deadLetterAttempts = 3` 次，失败重试按
    `RetryBackoff << (attempt - 1)` 退避；期间 `ctx` 取消返回
    `errors.Join(lastErr, ctx.Err())`。
  - 每次发布失败记录 `Warn` 日志；最终仍失败时 `handle` 记录 `mq dead letter lost`
    错误日志，不静默吞掉。死信目标无订阅者时同样表现为 `ErrNoSubscriber` 并重试
    三次后记录丢失。
- 未配置 `DeadLetterTopic` 时死信流程直接返回 `nil`，失败消息被丢弃（仅日志与
  span 记录）。

### 去重与 leader 接管

消费者维护进程内去重表 `seen`（`map[key]*dedupeEntry`），带自增 `claimID` token：

- **去重 key**（`dedupeKey`）：
  - 基础值优先取 `msg.Key`（业务键），为空则退回 `msg.ID`；两者都为空时不去重，
    直接视为首次 claim。
  - 拼入主题作用域，使用长度前缀编码避免分隔符歧义：
    `len(scope):scope:len(base):base`。
  - 对死信消息，若存在 `x-mq-original-topic`，作用域由「当前死信主题 + 原主题」
    组成，从而不同原主题的同 Key 死信在 DLQ 主题中互不吞并，同一原主题重复
    死信仍会被去重。
- **claim**：
  - 在互斥锁内先惰性清理「已 resolved 且已过 `DedupeTTL`」的条目。
  - key 已存在且 `resolved=true` → 返回 `claimed=false`，消息被跳过（打 Debug 日志）。
  - key 已存在且仍在处理中 → 取出 `done` channel，解锁后等待 `done` 关闭或 ctx
    取消。ctx 取消时返回 `(0, false, ctx.Err())`，`handle` 记录 Debug 日志并直接
    返回，不阻塞停机。`done` 关闭后重新进入循环重新评估。
  - 不存在 → 分配新 `claimID`，插入未 resolved 条目并返回 `claimed=true`。
- **finish**：
  - 失败路径（`success=false`，包括 handler 最终失败/死信后、重试退避被取消、
    panic 穿透等）：删除 claim 并关闭 `done`，唤醒等待者；等待者中会有一个重新
    claim 成为新 leader 并重试/死信，避免重复消息已从 channel 消费后被丢弃。
  - 成功路径（`success=true`）：标记 `resolved=true`，`expires = now + DedupeTTL`，
    关闭 `done`；在 TTL 内重复消息被跳过。
  - 只有 `entry.id == claimID` 且尚未 resolved 时才生效，旧的过期 claim 不能覆盖
    或删除新 claim 的状态。
  - `handle` 通过 `completed` 标志和 defer 保证未成功完成时一定以失败 finish；
    成功时在 return 前成功 finish。
- 去重状态是**单个 `Consumer` 实例进程内**的，不同消费者实例、不同进程之间不
  共享；重启后去重记录丢失。

## 集成

### `cmd/kratos-wsx-layout` 装配

- `cmd/kratos-wsx-layout/providers.go` 的 `newMQServer(c *conf.MQ, logger)`：
  - 固定创建 `mq.NewMemoryBroker()`。
  - 用配置项 `Concurrency`、`MaxRetries`、`RetryBackoff`、`DeadLetterTopic` 和
    `logger` 创建 `mq.NewConsumer`（`DedupeTTL` 使用默认 5m）。
  - `enabled=true` 时订阅示例主题 `todo.events` 并记录日志；订阅失败会关闭 broker
    并返回错误。
  - 返回 cleanup 函数关闭 broker，由 Wire 生命周期管理。
- `cmd/kratos-wsx-layout/main.go` 的 `newApp` 将 `*mq.Consumer` 与其他 `transport.Server`
  （HTTP、gRPC、job 调度器）一起传给 `kratos.Server(...)`。Kratos 启动时调用
  `Start`，停机时在 `StopTimeout` 内调用 `Stop`，优雅停止并等待在途消费结束，
  超时则取消处理上下文。
- `mq.enabled` 默认 `false`，未启用时消费者仍被创建但无订阅，可安全随应用启动
  与停止。

### 生产适配器替换边界

替换为真实消息队列时，实现 `Broker`（以及需要时的 `Publisher`/`Subscription`）
并替换 `newMQServer` 中的 Broker 构造即可，`Consumer` 无需感知具体中间件。适配时
应保持以下契约：

- `Subscribe` 返回按主题投递的 channel，退订/关闭时关闭该 channel；`Consumer`
  依赖 channel 关闭或 `ctx`/`Stop` 信号结束 worker。
- `Publish` 必须支持向任意主题（包括死信主题）发布，因为消费者复用构造时传入的
  `broker` 作为死信发布器。
- 生产 Broker 应自行负责持久化、ACK/位点、重新投递与顺序语义；需要将确认时机
  绑定到 handler 成功/失败时，需要扩展本包接口或实现新的 `transport.Server`，
  当前 `Consumer` 没有 ack/nack 回调。
- 若生产实现希望使用 `Subscription` 抽象，可由适配器在其上包装 `Broker`；内置
  `MemoryBroker` 未使用该接口。
- 生产环境的幂等去重仍应由业务唯一键或外部幂等存储保证；本包 `Key`/`ID` 去重
  仅覆盖单实例内存范围。

## 限制

- `MemoryBroker` 纯进程内、无持久化、无 ACK、无重放、无顺序保证（`Concurrency > 1`
  时同一主题消息可并发处理），重启即丢失消息。
- 缓冲固定 256 且无阻塞背压；慢消费者会收到 `ErrSubscriberFull` 而被丢弃消息，
  需要调用方自行重试或降级。发布错误可能是多个订阅者错误的 `errors.Join`。
- 死信投递仅尝试 3 次（常量不可配置）；DLQ 主题无订阅者时消息最终丢失并只能从
  日志感知；死信发布复用消费者上下文，若上下文已取消则重试直接返回。
- 重试退避没有最大上限，`RetryBackoff << (attempt-1)` 在极大重试次数下可能溢出。
- 去重只在单 `Consumer` 内存中生效，且仅在 claim 时惰性清理过期记录；并发重复
  消息的等待者会占用消费 worker 直到 leader 完成或 ctx 取消。
- 没有可见性超时、锁续期、死信重放、延迟队列、优先级或消息大小限制；handler
  panic 仅转为错误并依赖重试/死信。`Subscribe` 只能在 `Start` 前调用。
- Broker 关闭错误是普通文本错误，没有 sentinel；只有 `ErrNoSubscriber` 与
  `ErrSubscriberFull` 可用 `errors.Is` 识别。
- trace 使用全局 OTel provider/propagator，`messaging.system` 固定为 `memory`。
