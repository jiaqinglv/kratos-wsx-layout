# tracing 链路追踪包

## 概述与边界

`internal/pkg/tracing` 将 OpenTelemetry Tracing 接入 OTLP gRPC 导出端点。Jaeger v1.35+ 可直接接收 OTLP，因此只需修改配置中的 Endpoint 即可切换后端（Jaeger Collector、OTel Collector 或其他 OTLP gRPC 兼容服务），无需改动应用代码。

包内职责：

- 创建 OTLP gRPC Span Exporter；
- 构建带服务资源属性的 `TracerProvider`，配置基于父级与 TraceID 比例的采样器；
- 设置 OTel 全局 `TracerProvider` 与全局文本传播器（TraceContext + Baggage）；
- 返回 `*sdktrace.TracerProvider` 供调用方在停机时关闭并刷新 Span。

职责边界：不负责服务端/客户端中间件装配（由 `internal/server` 使用 Kratos contrib tracing 中间件并显式注入 Provider），不负责日志 Trace 属性提取（由 `logger` 使用 Kratos `TraceAttrs` extractor），不管理配置与启停开关（由 `cmd/kratos-wsx-layout/providers.go` 根据 `tracing.enabled` 决定是否调用 `New`）。包本身不保存全局关闭函数。

## 配置/选项表

### Options

| 字段 | 类型 | 默认/零值语义 | 说明 |
|------|------|---------------|------|
| `ServiceName` | `string` | 空字符串仍会写入 | 资源属性 `service.name`，恒作为属性加入（即使为空串） |
| `ServiceVersion` | `string` | 空则不添加 | 非空时添加资源属性 `service.version` |
| `Endpoint` | `string` | `DefaultEndpoint`（`localhost:4317`） | OTLP gRPC Collector 地址，仅主机:端口形式，不带 scheme |
| `Insecure` | `bool` | `false`（使用 TLS） | 为 true 时向 exporter 传入 `otlptracegrpc.WithInsecure()`，禁用 TLS |
| `SampleRatio` | `float64` | 非正值按 `1` 处理 | 传递 `TraceIDRatioBased` 的采样比例；`<=0` 归一化为全部采样 |

注意：包内对 `SampleRatio` 只在 `<=0` 时归一化为 1；`>1` 会原样传给 SDK（SDK 会按上限处理，但配置层校验会拒绝）。`Endpoint` 为空时使用 `DefaultEndpoint` 常量。

## 核心 API

```go
const DefaultEndpoint = "localhost:4317"

type Options struct {
    ServiceName    string
    ServiceVersion string
    Endpoint       string
    Insecure       bool
    SampleRatio    float64
}

func New(opts Options) (*sdktrace.TracerProvider, error)
```

### New 的执行流程

1. 归一化 Endpoint（空 → `localhost:4317`）与采样比例（`<=0` → `1`）。
2. 构造 exporter 选项：始终 `otlptracegrpc.WithEndpoint(endpoint)`；`Insecure` 为 true 时追加 `otlptracegrpc.WithInsecure()`。
3. 通过包内变量 `newExporter`（默认 `otlptracegrpc.New`）创建 exporter，调用 context 为 `context.Background()`。该变量是测试替换点，用于注入 exporter 构造错误。若返回错误，`New` 直接返回 `nil, err`，不设置任何全局状态。
4. 构建 `resource.NewSchemaless` 资源，属性为 `service.name` 与（非空时的）`service.version`；不读取环境变量资源，不附加主机/进程属性。
5. 创建 `sdktrace.NewTracerProvider`，选项为：
   - `WithResource(res)`；
   - `WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio)))`；
   - `WithBatcher(exporter)`（使用默认批处理导出参数）。
6. 调用 `otel.SetTracerProvider(tp)` 覆盖全局 TracerProvider。
7. 调用 `otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))` 设置全局传播器。
8. 返回 `tp, nil`。

## 使用示例

```go
tp, err := tracing.New(tracing.Options{
    ServiceName:    "kratos-layout",
    ServiceVersion: "v1.2.3",
    Endpoint:       "127.0.0.1:4317",
    Insecure:       true,
    SampleRatio:    0.1,
})
if err != nil {
    return err
}
defer func() {
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    _ = tp.Shutdown(ctx)
}()
```

启用后，使用全局 API 的组件（如 MQ 的 `otel.Tracer`）会自动使用新 Provider：

```go
tracer := otel.Tracer("my-service")
ctx, span := tracer.Start(ctx, "operation")
defer span.End()
```

## 行为、错误、并发、生命周期与安全语义

### OTLP gRPC 导出与 TLS/Insecure

- Exporter 使用 `otlptracegrpc` 的默认拨号行为，通过 gRPC 向 `Endpoint` 导出。默认 `Insecure=false` 即启用 TLS，不加载自定义 CA 或证书，依赖系统默认 TLS 配置；仅为 `WithEndpoint` 指定的目标启用默认 TLS。
- `Insecure=true` 时通过 `WithInsecure()` 使用明文 gRPC，适用于本地 Collector。生产配置默认 `insecure: false`；K8s 集群内 Jaeger 示例通过 `deploy/k8s/configmap.yaml` 显式覆盖为 true。
- 不在地址中拼写 `http://`/`https://`；Endpoint 是 gRPC 目标，通常为 `host:port`。
- 导出失败不会在 `New` 阶段返回，而是由 SDK Batcher 在后台处理；`Shutdown` 时刷新并可能返回错误。

### Sampler 语义

- 采用 `ParentBased(TraceIDRatioBased(ratio))`：存在上游父 Span 时沿用父级采样决定（父级已采样则子 Span 采样，父级未采样则不采样）；根 Span 按 TraceID 哈希落入比例区间决定是否采样。
- `ratio <= 0` 被视为 1（全采样），这一点与配置 proto 注释“非正值表示全部采样”一致；`internal/conf/validate.go` 限制 `sample_ratio` 必须在 `[0,1]`，否则启动校验失败。
- 采样决定在 Span 创建时做出；被丢弃的 Span 仍可传播 trace ID 上下文，但不会进入导出批处理。

### 全局 Propagator 与 context 传播

- `New` 覆写 OTel 全局文本传播器为 TraceContext（W3C `traceparent`/`tracestate`）与 Baggage 的组合。
- HTTP/gRPC 中间件通过注入的 `trace.TracerProvider` 创建 Span；作业等后台组件通过 context 传递 SpanContext。
- 日志：`internal/pkg/logger` 在 Kratos handler 中注册 `tracing.TraceAttrs` extractor，从日志调用 context 中读取 `trace_id`、`span_id` 并作为日志属性输出，无需手工传参。
- MQ 传播：`internal/pkg/mq` 的内存 Broker 在 `Publish` 时启动生产者 Span，并通过 `otel.GetTextMapPropagator().Inject(ctx, messageCarrier(msg.Headers))` 将 traceparent 等写入消息头；消费者 `handle` 先用同一全局传播器从消息头 `Extract`，再启动 `SpanKindConsumer` 的 `mq.process <topic>` Span，使生产与消费链路连续。若未调用 `tracing.New` 或传播器被替换，则使用当时全局传播器的行为。
- Job 传播：`internal/job` 的 `Scheduler` 显式接收 `TracerProvider`，使用 `tp.Tracer("kratos-layout/job")` 创建 `SpanKindInternal` 的 `job.run <name>` Span，并从触发调用的父 context 继承 Span；未提供 Provider 时回退 noop。Job 的 context 会传给任务函数，任务内日志自动带 trace 属性。

### 资源关闭与生命周期

- `New` 成功返回后，关闭责任完全在调用方：必须调用 `tp.Shutdown(ctx)`（推荐带超时）以停止 Batcher、刷新缓冲 Span 并关闭 exporter 连接。包内不注册清理函数，也不提供幂等包装。
- 调用方应在服务退出路径中执行关闭；`cmd/kratos-wsx-layout/providers.go` 的 `newTracerProvider` 生成 cleanup，在 `context.WithTimeout(context.Background(), 5*time.Second)` 内调用 `tp.Shutdown`，失败时用共享 logger 记录 `"tracer provider shutdown incomplete"` 警告但不阻断停机。
- `New` 一旦成功即修改进程级全局 TracerProvider 与 Propagator；多次调用会覆盖前一次全局设置，但各 Provider 相互独立，旧 Provider 不会自动关闭。
- 未启用 tracing 时（`tracing.enabled=false`），`newTracerProvider` 返回 `noop.NewTracerProvider()` 与空 cleanup，不调用 `tracing.New`，不会创建 exporter goroutine 或改全局传播器；此时服务端中间件仍可安装，但 Span 为 noop。
- 并发：`TracerProvider`、Batcher、全局 OTel 注册表本身线程安全；应用层并发使用 `otel.Tracer`/注入的 Tracer 无需额外加锁。`New` 不应在运行期频繁调用；测试中包内变量 `newExporter` 替换不是并发安全的，仅限串行测试使用。

### 安全语义

- `Insecure=true` 明文传输 trace 数据，仅应用于可信内网或本地开发；生产应保持 `false` 或使用带 TLS 的 Collector。
- Baggage 可能携带业务透传字段，跨进程传播时应由调用方确保不写入敏感信息。
- 包不记录 Span 内容，不包含认证头注入能力；如需 Collector 鉴权，当前 API 未暴露 gRPC 元数据/拦截器选项。

## 项目集成

- `cmd/kratos-wsx-layout/providers.go`：`newTracerProvider(c *conf.Tracing, logger *slog.Logger) (trace.TracerProvider, func(), error)`。禁用时返回 noop Provider；启用时以 `Name`、`Version`（构建 ldflags 注入）和配置的 `Endpoint`、`Insecure`、`SampleRatio` 调用 `tracing.New`，并包装 5 秒超时的 Shutdown cleanup。
- `internal/server/middleware.go`：中间件链在超时中间件之后安装 `tracing.Server(tracing.WithTracerProvider(tracerProvider))`，随后是 `traceIDMiddleware()` 将上下文中 trace 信息写入 consts；HTTP、gRPC 一元、gRPC/HTTP 流式服务和 `internal/server/stream.go` 均复用同一 `tracerProvider`。
- `internal/job/scheduler.go`：通过 `job.SchedulerOptions.TracerProvider` 接收 Provider；Wire 在 `cmd/kratos-wsx-layout/wire.go` 中装配（`newTracerProvider`）。运行 Span 包含 `job.name` 属性，并配合指标（若注入 MeterProvider）记录任务执行。
- `internal/pkg/mq`：生产者/消费者 Span 通过全局 `otel` API 创建，使用 `tracing.New` 设置的全局 TracerProvider 与 Propagator；测试中会自行设置 propagator 验证 traceparent 注入与提取。
- 配置：`internal/conf/conf.proto` 的 `Tracing` 消息字段 `enabled`、`endpoint`、`insecure`、`sample_ratio`；`configs/config.yaml` 默认禁用、`endpoint: ${TRACING_ENDPOINT:127.0.0.1:4317}`、`insecure: true`、`sample_ratio: 1.0`；`configs/config.prod.yaml` 启用、`insecure: false`、`sample_ratio: 0.1`。启动校验见 `internal/conf/validate.go` 的 `validateTracing`。
- HTTP/TCP 基础设施端点（`/metrics`、`/healthz` 等）位于 Kratos 中间件之外，不受 tracing 中间件影响。

## 测试方式

`internal/pkg/tracing/tracing_test.go` 覆盖三类场景：

1. `TestNewDefaults`：仅提供服务名，验证默认 Endpoint 与默认采样比例下构造成功，并以 2 秒超时上下文调用 `Shutdown` 确认可正常关闭；
2. `TestNewWithOptions`：传入服务版本、自定义 Endpoint、`Insecure=true`、`SampleRatio=0.5`，验证构造与关闭成功（不连接 Collector，依赖惰性连接）；
3. `TestNewExporterError`：临时替换包内 `newExporter` 返回错误，验证 `New` 返回非 nil 错误。

测试关键点：exporter 构造使用 `context.Background()` 且 gRPC 连接为惰性，因此无需启动真实 Collector；`Shutdown` 用 2 秒超时避免潜在阻塞。若需要验证传播器行为，可在测试中调用 `New` 后检查 `otel.GetTextMapPropagator()` 对 `traceparent` 的 Inject/Extract。

## 注意事项与限制

- 调用方必须 `Shutdown` 返回的 Provider，否则批处理 Span 可能丢失、连接未释放；包不提供幂等关闭封装。
- `New` 会修改全局 TracerProvider 与 Propagator，测试或多实例场景需注意相互覆盖。
- `ServiceName` 为空时仍会创建空的 `service.name` 资源属性；生产应始终传入服务名。
- 采样比例在包内对 `<=0` 归一化为 1；超出 `[0,1]` 的非法值由启动配置校验拦截，直接调用包 API 需自行保证范围。
- Endpoint 不带 scheme；误填 `http://host:port` 会被当作 gRPC 目标字符串，可能导致连接失败。
- 当前不支持自定义 BatchSpanProcessor 参数、TLS 证书、gRPC 调用凭据、环境变量资源检测或 Headers 附加；如需这些能力需扩展 Options 或替换 Provider 装配。
- `Insecure=true` 会以明文发送追踪数据，生产默认配置要求 TLS。
- 未启用 tracing 时返回 noop Provider，日志仍可输出空的或既有 context 的 trace/span 属性；不会产生导出流量。
