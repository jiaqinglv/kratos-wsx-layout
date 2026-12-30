# metrics 指标包

## 概述与边界

`internal/pkg/metrics` 接入 OpenTelemetry Metrics，并通过 Prometheus 文本格式在 HTTP 端点暴露指标。它提供：

- 创建独立的 Prometheus Registry、OTel Prometheus Exporter、`MeterProvider` 与 `http.Handler`；
- `ServerMiddleware`，基于 Kratos contrib 服务端指标中间件统计请求计数与耗时直方图；
- 禁用状态下返回 noop MeterProvider、404 Handler 与透传中间件；
- 指标名称的 namespace 前缀处理；
- 关闭 Provider 的清理函数。

职责边界：不定义业务指标，不在本包中挂载 HTTP 路由（由 `internal/server/http.go` 根据 `metrics.enabled` 与 `metrics.path` 注册），不负责日志/追踪导出，不把 `MeterProvider` 设置到 OTel 全局（通过依赖注入传递 Provider）。本包也不创建 gRPC metrics 服务端。

## 配置/选项表

### Options

| 字段 | 类型 | 默认/零值语义 | 说明 |
|------|------|---------------|------|
| `Enabled` | `bool` | `false` | 为 false 时 `New` 返回 noop Provider、`http.NotFoundHandler()` 与空清理函数，不注册任何 collector |
| `Namespace` | `string` | 空 | `Options` 中保留但 `New` 目前**未使用**；指标前缀实际由 `ServerMiddleware(namespace)` 参数决定 |
| `ServiceName` | `string` | 空串仍写入 | 资源属性 `service.name`，恒加入 |
| `ServiceVersion` | `string` | 空则不添加 | 非空时加入资源属性 `service.version` |

### metricName 规则

`metricName(namespace, name)`：

1. `strings.TrimSpace(namespace)`；
2. 空则返回原始指标名；
3. 否则返回 `namespace + "_" + name`。

## 核心 API

```go
type Options struct {
    Enabled        bool
    Namespace      string
    ServiceName    string
    ServiceVersion string
}

type Exporter struct {
    Provider metric.MeterProvider
    Handler  http.Handler
    // 未导出字段 enabled bool
}

func New(opts Options) (*Exporter, func(), error)
func (e *Exporter) ServerMiddleware(namespace string) middleware.Middleware
```

### New

**禁用路径（`Enabled == false`）**：

- 返回 `&Exporter{Provider: noop.NewMeterProvider(), Handler: http.NotFoundHandler()}`、空函数 `func(){}`、`nil`；
- 不创建 Prometheus Registry、不注册 exporter、不启动任何后台组件；
- `enabled` 保持零值 false，因此 `ServerMiddleware` 返回透传中间件，访问 `Handler` 得到 404。

**启用路径（`Enabled == true`）**：

1. 使用 `otelprom.NewRegistry()` 创建**独立** Prometheus Registry，不使用 `prometheus.DefaultRegisterer`/`DefaultGatherer`，避免与进程内其他组件冲突；
2. 调用包内变量 `newPrometheusExporter`（默认 `prometheus.New`，来自 `go.opentelemetry.io/otel/exporters/prometheus`）并传入 `prometheus.WithRegisterer(registry)`；创建失败返回 `nil, nil, err`；
3. 构建无 schema URL 的资源，属性为 `service.name` 与非空时的 `service.version`；
4. 创建 `sdkmetric.NewMeterProvider`，安装该 exporter 作为 Reader 与上述资源；
5. 构造 cleanup：在 `context.WithTimeout(context.Background(), 5*time.Second)` 内调用 `provider.Shutdown(ctx)`，忽略返回错误；每次调用 cleanup 都会再次执行 Shutdown（没有 `sync.Once` 幂等包装），应只调用一次；
6. 返回 `*Exporter{Provider: provider, Handler: promhttp.HandlerFor(registry, promhttp.HandlerOpts{}), enabled: true}`、cleanup、`nil`。

错误处理：Prometheus exporter 构造错误会被包装返回；`MeterProvider`/Handler 创建在 SDK 中不返回错误。`promhttp.HandlerFor` 使用默认 `HandlerOpts`，无自定义超时、错误处理或 gzip 配置。

### Exporter 结构

- `Provider metric.MeterProvider`：对外暴露的 OTel MeterProvider 接口，可用于业务指标或传给 Job Scheduler 等组件；禁用时为 `noop.NewMeterProvider()`。字段导出，调用方需自行判断 nil（如 `cmd/kratos-wsx-layout/providers.go` 的 `newMeterProvider` 在 exporter 或 Provider 为 nil 时回退 noop）。
- `Handler http.Handler`：Prometheus 抓取端点处理器；启用时由 `promhttp.HandlerFor(registry, promhttp.HandlerOpts{})` 返回，暴露该独立 registry 的全部指标；禁用时为 404 Handler。
- `enabled`：未导出，标识启用状态，供 `ServerMiddleware` 判断。

## 服务端中间件 ServerMiddleware

```go
func (e *Exporter) ServerMiddleware(namespace string) middleware.Middleware
```

行为：

1. `e == nil || !e.enabled`：返回恒等中间件 `func(handler middleware.Handler) middleware.Handler { return handler }`，不创建任何仪表，不拦截请求；
2. 从 `e.Provider.Meter("kratos-layout/server")` 获取 Meter；
3. 创建请求计数器：`newRequestsCounter(meter, metricName(namespace, kratosmetrics.DefaultServerRequestsCounterName))`。Kratos 默认计数名称为 `server_requests_code_total`；若 `namespace` 非空，实际完整名称为 `<namespace>_server_requests_code_total`（OTel Prometheus exporter 按 Prometheus 语义规范化后暴露，通常 `_total` 计数会保持为计数器后缀）；
4. 若计数器创建出错（例如为测试替换的构造函数返回错误），返回恒等中间件；
5. 创建耗时直方图：`newSecondsHistogram(meter, metricName(namespace, kratosmetrics.DefaultServerSecondsHistogramName))`。Kratos 默认直方图名称为 `server_requests_seconds`，带前缀时为 `<namespace>_server_requests_seconds`；构造出错同样返回恒等中间件；
6. 返回 `kratosmetrics.Server(WithRequests(requests), WithSeconds(seconds))`。

指标语义：

- 由 Kratos contrib 的 `kratosmetrics.Server` 中间件记录，通常按传输类型/操作/状态码等标签统计请求次数与耗时秒数（直方图 bucket 与标签由 Kratos contrib 定义）；本包仅负责指标命名空间与 Provider 装配。
- 每次调用 `ServerMiddleware` 都会在相同 Meter 下重新创建同名仪器；OTel SDK 对相同名称/类型的仪器通常返回复用或兼容仪器，但重复注册仍应避免（中间件链只装配一次）。
- 指标名前缀仅来自传入的 `namespace` 参数，而不是 `Options.Namespace`；`cmd/kratos-wsx-layout/providers.go` 在构造时把配置 `Namespace` 传入 `options`（实际未被 `New` 使用），而 `internal/server/middleware.go` 调用 `metricsExporter.ServerMiddleware(bc.GetMetrics().GetNamespace())`，因此生产装配下前缀仍生效。自定义调用方必须显式向 `ServerMiddleware` 传前缀。
- 中间件处于服务端链中 recovery、requestContext、超时、tracing 之后，SlowThreshold 等之前；禁用时作为恒等中间件不产生额外开销。

## 使用示例

```go
exporter, cleanup, err := metrics.New(metrics.Options{
    Enabled:        true,
    Namespace:      "kratos",
    ServiceName:    "kratos-layout",
    ServiceVersion: "v1.0.0",
})
if err != nil {
    return err
}
defer cleanup()

// 装配 Kratos 服务中间件
mw := exporter.ServerMiddleware("kratos")

// 挂载 Prometheus 抓取端点（建议在 Kratos 业务中间件之外）
mux.Handle("/metrics", exporter.Handler)

// 将 Provider 传给需要 OTel 指标的组件
var mp metric.MeterProvider = exporter.Provider
```

禁用配置下仍可安全执行同样逻辑：

```go
exporter, cleanup, _ := metrics.New(metrics.Options{Enabled: false})
defer cleanup()
mw := exporter.ServerMiddleware("") // 透传，不采集
// exporter.Handler 对任何请求返回 404
```

## 行为、错误、并发、生命周期与安全语义

### 关闭与清理

- 启用时 cleanup 在 5 秒超时内调用 `provider.Shutdown`，让 SDK 停止收集并释放资源；错误被忽略。
- cleanup 没有 `sync.Once`：重复调用会重复执行 `Shutdown`（SDK 对已关闭 Provider 通常安全），但仍应只调用一次；清理后 `Exporter` 字段没有被置空。
- 禁用时 cleanup 为空操作。
- 启用时 exporter 和 MeterProvider 的 Reader 会保持 registry 引用；`New` 自身不启动独立 goroutine（由 SDK 内部在需要时管理），不创建 HTTP Server。
- 清理顺序由调用方保证：先停止 HTTP Server（不再抓取），再执行 metrics cleanup；配置变更不属于热更新范围。

### 并发

- Prometheus Registry、`promhttp.Handler`、OTel MeterProvider、计数器与直方图均设计为并发安全，可被并发 handler 与抓取请求同时使用。
- `ServerMiddleware` 构造阶段无共享可变状态，但返回的中间件被并发请求调用；仪器由 SDK 同步管理。
- 包内可替换变量 `newPrometheusExporter`、`newRequestsCounter`、`newSecondsHistogram` 仅用于串行测试注入错误，不是并发安全的运行时配置点。

### 错误语义

- `New` 仅在 Prometheus exporter 创建失败时返回错误（此时返回 `nil, nil, err`）；禁用路径永远成功。
- `ServerMiddleware` 中的仪表创建错误被吞掉并退化为恒等中间件，不返回错误，业务请求不受影响，但该中间件不会产生指标。
- `/metrics` Handler 默认由 promhttp 处理抓取错误与内容协商；禁用时统一返回 404，不暴露空 registry。

### 安全语义

- 使用独立 Registry，默认只暴露本进程通过该 Provider 注册的指标，不会意外暴露全局 Go/process collector（除非另行注册）。
- `/metrics` 端点由 `internal/server/http.go` 直接挂在 Kratos 服务上，位于服务中间件之外，通常**不经过鉴权与限流**；生产环境需通过网络策略、Ingress 或独立管理端口限制访问。配置中的鉴权白名单也列出 `/metrics`。
- 指标标签可能包含请求路径或状态等低基数信息，由 Kratos 中间件决定；避免在业务自定义指标中使用高基数标签以免内存膨胀。
- `promhttp.HandlerOpts{}` 未启用错误处理定制；抓取响应不应包含秘密，但指标名称与标签语义由使用方控制。
- 配置不含凭据；`ServiceName`/`ServiceVersion` 会作为资源标签出现在目标聚合系统中。

## 项目集成

- `cmd/kratos-wsx-layout/providers.go`：
  - `newMetricsExporter(c *conf.Metrics, logger *slog.Logger) (*metrics.Exporter, func(), error)` 调用 `metrics.New`，传入 `Enabled`、`Namespace`、`ServiceName: Name`、`ServiceVersion: Version`；`logger` 当前未使用；
  - `newMeterProvider(e *metrics.Exporter) metric.MeterProvider` 在 exporter 或 Provider 为 nil 时返回 `metricnoop.NewMeterProvider()`，否则返回 `e.Provider`；
  - Wire 将 Provider 注入 `job.Scheduler`（`MeterProvider` 选项），用于任务运行指标；服务端直接接收 `*metrics.Exporter`。
- `internal/server/http.go`：仅当 `metricsExporter != nil && bc.GetMetrics().GetEnabled()` 时挂载端点，路径取 `bc.GetMetrics().GetPath()`，为空默认 `/metrics`；调用 `srv.Handle(path, metricsExporter.Handler)`。该注册不经过 Kratos 中间件，与 `/healthz`、`/readyz`、`/docs`、`/openapi.yaml`、可选 `/debug/pprof/` 同属基础设施端点。
- `internal/server/middleware.go`：`buildServerMiddlewares` 在 tracing 之后追加 `metricsExporter.ServerMiddleware(bc.GetMetrics().GetNamespace())`；HTTP 一元/流式、gRPC 一元/流式均走该链（流式 RPC 使用流中间件包装）。
- `internal/server/grpc.go`、`internal/server/stream.go`、`internal/pkg/metrics` 测试均通过 `New(Options{Enabled:true, Namespace:"test"})` 构造真实 Exporter 进行集成测试。
- 配置：`internal/conf/conf.proto` 的 `Metrics{enabled, path, namespace}`；`configs/config.yaml` 默认 `enabled: true`、`path: /metrics`、`namespace: kratos`；`configs/config.prod.yaml` 启用。启动校验 `validateMetrics` 仅检查启用且 `path` 非空时必须以 `/` 开头。
- `internal/job/scheduler.go`：使用注入的 `MeterProvider`，通过 `meter` 创建任务运行计数/耗时指标，带 `job`、`status` 等属性；未启用 metrics 时为 noop Provider，调用开销可忽略。

## 测试方式

`internal/pkg/metrics/metrics_test.go` 与 `extra_test.go` 覆盖：

1. `TestDisabledExporter`：禁用时 `New` 无错误；`ServerMiddleware` 透传调用返回原响应；`Handler` 返回 404；
2. `TestEnabledExporter`：启用时构造成功，调用 `ServerMiddleware("kratos")` 执行一次 HTTP 传输上下文请求后，抓取 `/metrics` 返回 200 且响应体非空；同时验证 nil `*Exporter` 调用 `ServerMiddleware` 返回非 nil 中间件；
3. `TestMetricName`：空 namespace 返回原名，非空返回 `ns_name`；
4. `TestMetricsErrorBranches`：临时替换 `newPrometheusExporter` 验证 `New` 返回错误；替换 `newRequestsCounter`/`newSecondsHistogram` 返回错误，验证 `ServerMiddleware` 退化为透传且请求成功。

测试无需启动真实 HTTP Server：使用 `httptest.NewRecorder` 与 `transport.NewServerContext` 构造服务端上下文即可验证中间件与抓取 Handler。

## 注意事项与限制

- `Options.Namespace` 在 `New` 中未被使用；指标前缀由 `ServerMiddleware(namespace)` 参数决定。当前 `cmd/kratos-wsx-layout` 两处都传入了配置 namespace，所以表现一致，但直接复用本包时需注意避免误以为 `Options.Namespace` 生效。
- 禁用状态下 `Exporter.Handler` 非 nil 但返回 404；调用方若仍挂载该 Handler，将得到 404 而非移除路由。`internal/server/http.go` 额外用 `config.enabled` 判断，禁用时不注册路由。
- `ServerMiddleware` 对仪器构造错误静默降级，可能造成运行时无指标且无日志/错误提示；生产排障时可结合 `/metrics` 输出确认。
- `cleanup` 不幂等且忽略 Shutdown 错误；调用方应只执行一次并关注关闭超时（5 秒）是否足够。
- 指标通过 HTTP Prometheus 端点暴露，不提供 gRPC 指标接口或 OTLP Push 导出；不使用 OTel 全局 MeterProvider，组件需要显式接收 `Exporter.Provider`（例如通过 Wire）。
- `/metrics` 不经过鉴权与限流，需在部署层限制访问。
- namespace 为空时指标名不带前缀，可能与同进程其他库指标冲突；独立 Registry 降低了冲突范围，但名称仍需唯一。
- 配置 `path` 必须以 `/` 开头，否则启动校验失败；空路径在 HTTP 装配时回退 `/metrics`。
- 业务自定义指标应通过 `Exporter.Provider.Meter(...)` 创建，并复用同一个 MeterProvider 以出现在同一 `/metrics` 输出中。
