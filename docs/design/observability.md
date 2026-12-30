# 日志、追踪、指标与健康检查设计审查

- 审查基线：`965c738`（2026-12-20）；工作树包含后续未提交修复批次，状态与行号按当前工作区核对
- 审查对象：`仓库根`
- 审查范围：`internal/pkg/logger`、`internal/pkg/tracing`、`internal/pkg/metrics`、`internal/pkg/health`、`internal/pkg/consts`、`internal/pkg/security`（Request-ID/ClientIP/metadata）、`internal/pkg/errs`、`internal/pkg/response`、`internal/pkg/i18n`、`internal/pkg/file`、`internal/pkg/redirect`、`internal/pkg/storage`（`LocalStore`/`S3Store`）、`internal/server` 的 HTTP/gRPC 装配与中间件、`internal/job`、`internal/pkg/mq`、`cmd/kratos-wsx-layout` 生命周期、`configs/` 与 `deploy/k8s/` 中的观测配置。
- 审查方法：静态阅读代码、配置、测试与 Wire 装配，核对中间件/过滤器顺序、调用链、错误路径与资源清理顺序；不修改代码或其他文档，不执行压测或漏洞利用。
- 问题状态：**已修复**（给出当前实现与测试证据）、**部分修复**（列出已修复点与仍存在缺口）、**未修复**。历史问题保留原 ID，新发现的问题按 `OBS-15` 起顺延编号。
- 严重度定义：**高** = 在默认/典型部署下会导致观测链路明显失真、可用性风险或敏感信息泄露；**中** = 在特定配置、错误路径、长连接或多副本场景触发，或属于关键能力缺口；**低** = 加固项、可维护性或一致性风险。

## 1. 现状与设计意图

### 1.1 观测数据流与中间件顺序

HTTP 请求的观测入口由“过滤器 + Kratos 服务中间件”两段组成。过滤器由外到内为：

```
HTTP Filters（http.Server.Filter）:
  security.RequestContext → securityHeadersFilter → i18n.HTTPFilter → httpRecoveryFilter
  → stripHTTPHeadersFilter → CORS(可选) → security.RequestID(可选)
  → security.ClientIP → streamLifecycleFilter
      │
      ▼
Kratos unary middleware:
  recovery.Recovery → requestContextMiddleware → i18n.Language
  → unaryTimeoutMiddleware(流式/health/reflection 跳过)
  → tracing.Server → traceIDMiddleware → metrics.ServerMiddleware(启用时)
  → SlowThreshold → RequestIDMiddleware(启用时)
  → MetadataServer(配置时) → rateLimit(豁免 health/reflection)
  → auth.Server(一元启用时) → i18n.Errors
  → validate.Validator(豁免 health/reflection)
  → idempotency.Server(启用时，豁免 health/reflection) → errs.Server
      │
      ▼
生成的 HTTP handler：Bind/BindQuery（在 SetOperation 与 ctx.Middleware 之前）
  → ctx.Middleware(业务)
```

- `i18n.Errors` 位于 `validate`/`idempotency`/`errs.Server` 外层，使错误先经
  `errs.Server` 归一化为未翻译错误、由幂等缓存保存，再按当前请求语言翻译
  Message。`unaryTimeoutMiddleware` 通过 `shouldSkipUnaryTimeout` 跳过流式
  operation 与 gRPC health/reflection；`validate`、`rateLimit`、`idempotency`
  通过 `withoutGovernanceExempt` 跳过 gRPC health/reflection，但认证仍按白名单
  执行。
- HTTP 过滤器顺序中 `httpRecoveryFilter` 位于 `RequestID` Filter 之前，且各
  过滤器向下游传递的是派生请求对象，因此 recovery 持有的 `r.Context()` 在
  panic 时不会包含后续 Filter 或服务中间件写入的 `request_id`/`trace_id`；
  `internal/server/http.go:62-65` 的注释确认了这一点。过滤器无法捕获的绑定错误
  与 404/405 由 `encodeErrorWithLogger` 统一归一化并写边界日志。
- gRPC 一元 RPC 使用同一组 `unaryMiddlewares`；gRPC 流式 RPC 由
  `streamServerInterceptor`（`internal/server/stream.go:27-58`）组装
  `streamMiddlewares`（不含超时与幂等，认证在最终 handler 前由
  `auth.StreamServer` 执行），整条流只经过一次中间件链，并在每条
  `RecvMsg`/`SendMsg` 执行 protovalidate 校验。
- 基础设施端点 `/healthz`、`/readyz`、`/metrics`、`/docs`、`/openapi.yaml`、
  `/debug/pprof/` 通过 `srv.Handle`/`HandleFunc` 直接注册在 Kratos HTTP 路由上
  （`internal/server/http.go:120-135`），只经过上述 HTTP Filters，不经过
  unary 服务中间件（不产生 tracing/metrics/SlowThreshold 日志，也不经过
  service 层认证/限流）；健康端点输出自定义 JSON，不套统一响应信封。
  同样以原生 `net/http` 形式注册的路由（例如可能挂载到 `srv.HandleFunc` 的
  `internal/pkg/file.HTTPHandler`）也受此限制；若直接挂到原生 `net/http`
  mux，则连 HTTP Filters 也不经过（见 OBS-15）。
- 后台组件：`internal/job.Scheduler` 自己创建 Trace/Metrics/Logger；`internal/pkg/mq`
  使用全局 OTel TracerProvider 与全局 TextMapPropagator 注入/提取 trace；`internal/data`
  启动 Ping 与 ent SQL 调试日志使用注入的 `slog.Logger`，但没有 Trace/Metrics。

### 1.2 logger：设计意图与实现

- **统一结构化日志**：`logger.Build` 基于 Kratos `log.NewHandler`（底层 Go `slog`），支持 text/json、级别动态调整（`slog.LevelVar`）、`AddSource`、上下文 Trace 属性提取（`tracing.TraceAttrs`），输出到 stdout 及可选文件/远程 sink。
- **脱敏**：`redact: true` 时通过 `slog.HandlerOptions.ReplaceAttr` 注入 `redactAttr`：按键名（内置 `password/token/secret/authorization/cookie/api_key` 等 + `redact_keys`，支持 snake/camel/kebab 归一化与后缀匹配）整体替换为 `[REDACTED]`，并对字符串/KindAny 值做正则脱敏（`RedactString`）。自定义键目前仅参与属性键名匹配，不参与字符串正则（见 OBS-06）。
- **采样**：`sample_ratio` 在 `(0,1)` 时包装 `sampleHandler`，对**所有低于 warn** 的记录按全局累加器比例保留；warn 及以上不采样。
- **请求访问日志**：`SlowThreshold` 中间件（`internal/pkg/logger/middleware.go:32-91`）对每个请求记录 `component/operation/args/code/reason/latency`，并在值非空时追加 `request_id`/`user_id`；由于 `consts.WithContext` 的请求级 carrier，内层中间件写入的这两个值可被外层慢日志读到。`Redirector` 错误按其实际 3xx 状态码与 `REDIRECT` reason 记录，不记为 ERROR 且不输出 error/目标 URL（`:23-29,50-62,85-86`，见 OBS-17）；其余 `err != nil` 仍记为 ERROR，超过阈值升级 WARN 并带 `slow=true`，成功请求仍输出完整 `args`（见 OBS-05）。
- **边界错误日志**：HTTP 绑定错误、404/405 等绕过服务中间件链的错误由 `internal/server/http.go:272-304` 的 `encodeErrorWithLogger`/`logHTTPBoundaryError` 记录 `code/reason/method/path/request_id/trace_id`，不记录原始错误消息或请求体，按状态码选择 WARN/ERROR；panic 由 `httpRecoveryFilter` 记录 `panic/stack/request_id/trace_id` 并以统一 500 信封返回。该日志不经过 logger 的 `redactAttr` 链（见 OBS-01/OBS-06）。
- **文件轮转**：`FileOptions` 通过 lumberjack 实现大小/备份数/保留天数/压缩； `MaxBackups/MaxAgeDays=0` 时不清理历史（代码注释已提示）。
- **远程投递**：`RemoteOptions` 提供单个 `http.Client`，后台 goroutine 从容量 1024 的 `chan []byte` 逐行 POST（`application/x-ndjson`），队列满静默丢弃；`Close` 在 2s 内尝试排空，超时取消在途请求并记录未发送数量。
- **生命周期**：`New` 为无资源泄漏显式忽略 File/Remote；`Build`/`NewWithCleanup` 返回幂等 cleanup；`main` 先建 logger 并 `SetDefault`，注册 `log.level` Watch 热更新，defer 实际执行顺序为 `cleanup()`（MQ/池/Metrics/Tracing/Data）→ `closeLogger()` → `c.Close()`。

### 1.3 tracing：设计意图与实现

- `tracing.New` 构建 OTLP gRPC exporter（默认 `localhost:4317`，通过 `Insecure` 二选一启用 TLS 或明文），设置全局 TracerProvider 与全局 `TraceContext + Baggage` propagator；采样器为 `ParentBased(TraceIDRatioBased(SampleRatio))`，`SampleRatio<=0` 按 1 处理；resource 仅包含 `service.name` / `service.version`；使用默认 `sdktrace.WithBatcher(exporter)`，未配置队列/导出超时调节。
- 服务端链路：HTTP/gRPC 一元与流式中间件使用 Kratos `tracing.Server`（传入指定 TracerProvider，但未传 `WithPropagator`，沿用 Kratos 默认的 `Metadata + Baggage + TraceContext` propagator）；`traceIDMiddleware` 把 SpanContext 的 trace_id 写入 `consts` 请求容器和响应 meta。绑定、404/405、panic 与基础设施端点/原生 handler 不经过该链路（见 OBS-01/OBS-15）。
- 后台链路：Job 使用注入的 TracerProvider 创建 `job.run <name>` Internal span； MQ 使用全局 `otel.Tracer` 创建 producer/consumer span，并通过消息 `Headers` 中的 `traceparent` 透传；HTTP/gRPC 出站客户端分别通过 otelhttp 与 Kratos tracing client 透传。
- 生命周期：`newTracerProvider` 的 cleanup 在 5s 超时内调用 `tp.Shutdown`，失败记录 warn；在 `wire_gen` 中晚于 `data.NewData` 创建、早于 logger 关闭时清理。

### 1.4 metrics：设计意图与实现

- `metrics.New` 启用时创建独立 Prometheus registry + OTel 手动读出的 Prom exporter， MeterProvider resource 仅含 `service.name`/`service.version`；关闭时返回 noop MeterProvider 与 404 handler，`cleanup` 在 5s 超时内 Shutdown。
- `ServerMiddleware` 仅为 HTTP/gRPC 服务端注册 `kratos_server_requests_code_total{kind,operation,code,reason}` 与 `kratos_server_requests_seconds{kind,operation}`（由 `metrics.namespace` 加前缀）， namespace 通过 `metricName` 拼接；operation 来自生成代码中的稳定 RPC 常量 （如 `/todo.v1.TodoService/CreateTodo`）。自定义 `serverMiddleware` 与 `SlowThreshold` 一致：普通错误通过 Kratos `errors.FromError` 取 code/reason，`Redirector` 错误另行识别并按实际 3xx 状态码与 `REDIRECT` reason 记录（`internal/pkg/metrics/metrics.go:104-161`，见 OBS-17）。
- `/metrics` 由 `http.Server.Handle` 暴露（默认 `/metrics`），位于服务中间件之外； Prometheus 采用拉模式，多副本由外部抓取配置分别采集。
- Job 侧自行创建 `jobs_runs_total{job,status}` 与 `jobs_duration_seconds{job}`； MQ、DB/Redis 连接池、出站 client、运行时/Go 进程、`internal/pkg/file` 与 `internal/pkg/storage`（含 S3）没有内置指标。

### 1.5 health：设计意图与实现

- `health.Checker` 保存多个命名 Probe；`Check` 并发启动/复用每个 Probe 的单个 in-flight 调用（singleflight），探针使用 `context.WithoutCancel(ctx)` 派生的 2s 超时上下文（`internal/pkg/health/health.go:14-15,95`），整体等待也有界（同 2s 常量）；探针 panic 会被 recover 并记为 `down`（`:160-168`）。每次 `Check` 维护 `waiters` 计数，等待结束后若最后一个等待者离开且调用未完成，则摘除 `entry.inflight` 并调用 cancel（`:109-129`），后续检查可重新探测；旧调用完成时仅在仍是当前 inflight 时清理，避免覆盖新调用（`:170-178`）。`Result` 同时包含 `Status` 与原始 `Error` 文本。
- HTTP：`/healthz` 固定返回 200 `{"status":"ok"}`；`/readyz` 调用 `Checker.Check(r.Context())`，全部 ok 返回 200，否则 503 并返回全部探针的 `status`，响应体已剥离 `Error` 文本（`health.go:181-212`，测试 `second_round_test.go:213-237`）。`/readyz` 仍不感知停机状态、不带请求间缓存。
- gRPC：自定义 `grpcHealthServer` 替代默认 health 实现；`Check/List` 实时执行 `runCheck`（singleflight 共享在途调用），`Watch` 每 100ms 轮询、复用 250ms 缓存并在状态变化时推送；缓存是单值 `ServingStatus`（仅支持空 service，未知 service 返回 NotFound/SERVICE_UNKNOWN，因此当前不存在按 service 分键的冲突）。`executeCheck` 以 `streamTracker.shutdownContext()` 派生的 2s 超时上下文执行探针，并通过 `completed = probeCtx.Err() != context.Canceled` 只在探针真实完成（含自身超时）时写缓存（`internal/server/grpc_health.go:112-167`）；等待者各自的 ctx 取消只返回 NOT_SERVING、不污染缓存（测试 `grpc_health_test.go:281-331`）。
- 超时/端点：HTTP 服务级 timeout 显式设为 0，gRPC 显式 `Timeout(0)` 并由一元超时中间件跳过 `/grpc.health.v1.Health/*` 与流式 operation；K8s readiness 设置 `timeoutSeconds: 5`、`periodSeconds: 5`，liveness 访问 `/healthz`。
- 生命周期：`BeforeStop` 先调用 `server.ShutdownStreams()` 取消活跃流、拒绝新流，并取消 gRPC health 共享探针上下文；HTTP 健康处理器不感知停机状态。

### 1.6 Request-ID、trace_id 与统一错误/响应契约

- `consts.WithContext` 创建请求级可变 `valueCarrier`，使外层中间件/响应编码器能读取内层写入的 `request_id/user_id/trace_id/...`（含 `language`，角色切片会复制）；HTTP 由 Filter 初始化， gRPC 由 `requestContextMiddleware` 初始化。
- HTTP `RequestID` Filter 校验/生成 1-64 位 `[A-Za-z0-9_-]` ID，写入请求头、响应头与上下文；gRPC `RequestIDMiddleware` 做同样工作并写 reply header；未启用时不生成。
- 成功响应为 `{code:200,status:true,meta:{request_id?,trace_id?},data:...}`；错误响应为 `{code,status:false,meta:{request_id?,trace_id?},data:{reason,message,metadata?}}`（`internal/pkg/response/response.go:70-116`）。`meta` 固定从 `consts` 读取请求级 ID，错误对象 `reason/message/metadata` 位于 `data`；`metadata` 中保留键 `reason/message/request_id/trace_id` 会被丢弃（`:92-104`），避免覆盖错误身份或请求级 ID。`errs.Server` 将未知错误归一化为 `INTERNAL_ERROR` 并隐藏内部消息，`i18n.Errors`/`TranslateError` 仅按请求语言替换 Message，Code/Reason/Metadata 保持不变；`redirect` 错误不归一化、不翻译，直接输出 3xx 与 `Location`（不套响应信封）。
- 边界错误（绑定错误、404/405）由 `encodeErrorWithLogger` 归一化、按语言翻译并写脱敏结构化日志；`httpRecoveryFilter` 捕获过滤器/路由/原生 handler panic，记录 panic/stack 并以 `errs.InternalServer(UnknownReason, UnknownMessage)` 统一 500 信封返回，但不经过 i18n 翻译。panic 日志的 `request_id/trace_id` 字段因 Filter 顺序通常为空；404/405/绑定路径的 trace_id 因未经过 tracing 中间件也为空。
- `SlowThreshold` 在 `errs.Server` 外层，请求日志显式追加 `request_id/user_id`，并通过 `tracing.TraceAttrs` 自动带 `trace_id/span_id`；业务代码需用带 Context 的日志方法才会带上 span 上下文。`redirect` 错误已在慢日志/指标中按实际 3xx 状态码与 `REDIRECT` reason 记录，日志不包含 error 字段/目标 URL（OBS-17 已修复）。gRPC 统一 envelope 不适用，错误只带 gRPC status/ErrorInfo，reply metadata 仅由 `RequestIDMiddleware` 写入 request_id，没有 trace_id 约定。

## 2. 问题清单

| ID | 严重度 | 状态 | 主题 |
|----|--------|------|------|
| OBS-01 | 高 | 部分修复 | panic/绑定/404/405 绕过观测链且错误契约分裂 |
| OBS-02 | 高 | 已修复 | 探针超时后 inflight 永久粘滞，健康状态无法自愈 |
| OBS-03 | 中 | 部分修复 | 健康探针无缓存/限流、原始错误外泄与探针放大 |
| OBS-04 | 中 | 部分修复 | HTTP 与 gRPC 健康在停机/缓存/超时语义不一致 |
| OBS-05 | 中 | 部分修复 | 请求日志默认记录完整 args 且业务错误按 ERROR 放大 |
| OBS-06 | 中 | 未修复 | 自定义脱敏键/嵌套任意值/远程明文隐私边界不足 |
| OBS-07 | 中 | 未修复 | 远程日志逐行投递、失败与队列满静默丢弃、sink 耦合 |
| OBS-08 | 中 | 未修复 | 全局累计采样破坏 trace/日志关联与低频可见性 |
| OBS-09 | 中 | 未修复 | Tracing 采样 0 变全采样、资源标识/导出/传播配置缺口 |
| OBS-10 | 中 | 部分修复 | Trace 关联断点：非 Context 日志、空属性、流式与 MQ/Job |
| OBS-11 | 中 | 未修复 | 指标覆盖、命名、分桶与长连接指标失真 |
| OBS-12 | 中 | 部分修复 | Request-ID/trace_id 在错误与响应路径覆盖不一致 |
| OBS-13 | 中 | 未修复 | 多副本观测缺少实例/环境标识与一致的关联维度 |
| OBS-14 | 低 | 未修复 | 生命周期/启动期观测顺序与配置选项契约问题 |
| OBS-15 | 中 | 未修复 | `file.HTTPHandler` 原生 handler 绕过 Kratos 观测/安全中间件 |
| OBS-16 | 中 | 未修复 | S3/文件存储操作缺少日志、指标与 trace 观测 |
| OBS-17 | 中 | 已修复 | redirect 生命周期日志缺失且请求指标/慢日志误判为 500/ERROR |

### OBS-01 [高] panic、参数绑定、404/405 绕过观测链，且 panic 处理存在双路径

**状态**：部分修复

- **已修复部分与当前证据**：
  - `internal/server/http.go:104-109` 的 `NotFoundHandler`/`MethodNotAllowedHandler` 与 `:101-103` 的 `ErrorEncoder` 统一走 `encodeErrorWithLogger`；`:267-304` 对非 redirect 错误执行 `errs.Normalize`、按请求语言翻译后写统一信封，并记录 `code/reason/method/path/request_id/trace_id` 的结构化边界日志（不记录原始错误消息/请求体）。测试 `internal/server/transport_extra_test.go:800-841` 验证边界日志字段与不泄露敏感消息，`internal/server/shutdown_extra_test.go:648-685` 验证 404/405 统一信封。
  - `internal/server/http.go:242-265` 的 `httpRecoveryFilter` 已不再输出完整请求对象，改为记录 `panic/stack/request_id/trace_id`，并返回 `errs.InternalServer(errs.UnknownReason, errs.UnknownMessage)`（reason 与 `errs.UnknownReason` 一致）。测试 `internal/server/transport_extra_test.go:258-285,504-540` 覆盖统一 500 信封、CORS 与 Request-ID 响应头。
  - `internal/server/transport_extra_test.go:231-255` 覆盖绑定错误统一信封。
- **仍存在**：
  - `internal/server/middleware.go:89-100` 的 `recovery.Recovery` 仍位于一元中间件链最外层，`tracing.Server`/metrics/`SlowThreshold` 在其内；panic 从内层向上展开时，内层中间件的正常返回路径不执行，panic 请求仍不计入服务端指标、无慢请求日志，trace span 不会标记错误。
  - `api/todo/v1/todo_http.pb.go:105-112` 等生成 handler 仍在 `http.SetOperation` 与 `ctx.Middleware` 之前执行 `ctx.Bind`/`BindQuery`；绑定错误、404/405 仍不经过 tracing/metrics/`SlowThreshold`，只在错误编码器补了边界日志。
  - `httpRecoveryFilter` 位于 RequestID Filter 之前（`internal/server/http.go:61-68`），且 Filter 向下游传递派生请求，recovery 持有的 `r.Context()` 不含后续 Filter/中间件写入的 ID：panic 日志的 `request_id`/`trace_id` 通常为空，panic 响应 meta 也缺 ID；panic 分支直接 `response.EncodeError`（`http.go:259`）未经过 i18n 翻译，与边界错误路径（`:288`）不一致。
- **影响**：panic 请求不计入任何服务端指标、没有慢日志、span 状态错误；panic 日志/响应缺少请求关联 ID 且 panic 响应未本地化；绑定错误/404/405 构成的 4xx 流量在指标与 trace 中仍不可见，难以区分客户端错误与路由/解析故障。
- **建议**：将可观测中间件放在 recover 之外（或增加内层 recover 把 panic 转为统一 `errs.InternalServer(UnknownReason, UnknownMessage)` 并返回错误，让外层 tracing/metrics/SlowThreshold 正常记录），同时保留最外层 filter recover 作为兜底；把 recovery 移到 RequestID Filter 内层或从响应/请求头回填 ID，使 panic 日志与响应 meta 带真实关联 ID；panic 响应同样经过 `i18n.TranslateError`；为 bind/404/405 在路由边界补统一指标/span 钩子或把 Bind 移入中间件链，确保指标口径一致。

### OBS-02 [高] 探针超时后 in-flight 永久粘滞，健康状态无法自愈

**状态**：已修复

- **当前证据**：
  - `internal/pkg/health/health.go:88-103` 为每个 Probe 维护 `probeCall` 与 `waiters`，并发 `Check` 复用同一 in-flight 调用；`:109-129` 在所有等待结束后递减 `waiters`，若 `waiters == 0 && !call.completed` 则清空 `entry.inflight` 并调用 `call.cancel()`，后续 `Check` 可启动新探针。
  - `internal/pkg/health/health.go:157-179` 在探针真正返回后写入结果、设置 `completed`，且仅在 `entry.inflight == call` 时清理，避免已摘除的旧调用覆盖新调用；`runProbe` 内 recover 探针 panic 并记为 down（`:160-168`）。
  - 测试 `internal/pkg/health/second_round_test.go:85-138` 验证挂起探针超时后下一次 `Check` 重新探测并恢复 ready，且释放旧探针不会污染新状态；`:140-159` 验证 panic 恢复；`:161-211` 验证并发调用中单个等待者取消不会取消共享探针。
- **残余风险**：摘除 in-flight 只解除状态粘滞并调用 cancel，若 Probe 实现完全忽略 ctx，被弃置的 goroutine 仍会运行到返回；持续高频 `/readyz` 或 gRPC health 探测仍可能在依赖挂起期间累积被弃置的探针 goroutine 与外部并发（见 OBS-03 的探针放大/隔离建议）。

### OBS-03 [中] 健康探针无缓存/限流且暴露原始依赖错误，存在探针放大与信息泄露

**状态**：部分修复

- **已修复部分与当前证据**：`/readyz` 响应不再返回探针原始错误文本，`HTTPHandler` 构造响应时只复制 `Status` 字段（`internal/pkg/health/health.go:206-210`），测试 `internal/pkg/health/second_round_test.go:213-237` 验证响应不含 `error` 字段或 secret。`Checker.Check` 内部的 `Result.Error` 仍保留原始错误，但不再由 HTTP 处理器序列化。
- **仍存在**：
  - `internal/pkg/health/health.go:71-130` 的 `Check` 每次调用都会触发探针（singleflight 只合并并发中的调用，不缓存已完成结果）；`internal/server/http.go:130-131` 直接注册 `/healthz`、`/readyz`，位于服务中间件之外，不做鉴权/限流；`configs/config.yaml` 的免鉴权白名单对中间件链外端点不生效但端点仍公开。
  - `internal/server/grpc_health.go:48-61,97-110` 的 Check/List 不走缓存，仅 `Watch` 在 `cachedServingStatus` 复用 250ms 缓存；`Watch` 每个连接每 100ms 轮询（`:14-19,63-94`）。gRPC 缓存是单值 `ServingStatus`（`:33-36`），当前仅支持空 service（未知 service 返回 NotFound/SERVICE_UNKNOWN，`:49-51,66-72`），尚未形成跨 HTTP/gRPC 的共享快照，也没有可配置 TTL/键维度。
  - `/readyz` 与 gRPC health 仍共享 `health.Checker` 但没有统一缓存：HTTP 串行请求可逐次触发真实 DB/Redis Ping；同一个 Probe 被多个 transport 并发调用时由 Checker singleflight 合并，但已完成结果不复用。被摘除且忽略 ctx 的 Probe 仍可能被反复重启并累积 goroutine。
  - `/metrics` 同样无鉴权暴露内部 operation/reason 维度；健康端点仍公开。
- **影响**：未认证调用方可高频请求 `/readyz`，在请求间错开时每次触发真实 DB/Redis Ping，放大依赖连接池压力并可能拖慢业务；只要存在 Watch 连接，多个连接共享同一缓存并约每 250ms 刷新一次（约 4 次探针/秒），多副本线性放大，且每个 Watch 连接仍有独立的 100ms ticker；忽略 ctx 的探针在持续探测下可能累积 goroutine；`/metrics` 暴露内部 operation/reason 维度。
- **建议**：在 Checker 或适配层增加可配置 TTL 的共享健康快照，HTTP `/readyz` 与 gRPC Check/List/Watch 共用（默认健壮性/摘流延迟可调），并保留显式“强制刷新”语义；对忽略 ctx 的 Probe 提供有界隔离（独立 worker/并发上限）或明确 Probe 契约并监控弃置探针数量；对健康与指标端点做网络隔离/专用端口/内部认证或限流；Watch 由单个共享 poller 驱动并广播状态，避免每连接独立 ticker。

### OBS-04 [中] HTTP 与 gRPC 健康在停机、缓存与超时语义不一致

**状态**：部分修复

- **已修复部分与当前证据**：gRPC health 共享探针使用 `defaultStreamTracker.shutdownContext()` 派生的独立超时上下文，不继承首个调用者 ctx；`executeCheck` 用 `completed := probeCtx.Err() != context.Canceled` 标记真实完成，只在完成时写缓存（`internal/server/grpc_health.go:144-167`），等待者的 ctx 取消由 `waitHealthCall` 单独返回 NOT_SERVING（`:135-142`）。测试 `internal/server/grpc_health_test.go:281-331` 验证取消首个等待者既不阻塞也不污染缓存，探针真实完成后缓存为 SERVING。
- **仍存在**：
  - `internal/pkg/health/health.go:181-212` 的 HTTP `/readyz` 不检查停机状态，始终按 Probe 结果返回；`internal/server/grpc_health.go:160-166` 的 gRPC `executeCheck` 在 `ShutdownStreams` 取消共享上下文后返回 NOT_SERVING 且不缓存，`internal/server/shutdown.go:107-112` 只取消长连接流与共享探针上下文，未提供 HTTP readiness 可读的 draining 状态。
  - `internal/pkg/health/health.go:14-15` 的 `probeTimeout` 与 `internal/server/grpc_health.go:21-23` 的 `grpcHealthProbeTimeout` 仍是两个独立 2s 常量/变量；gRPC health 在 `internal/server/middleware.go:162-170,212-226` 跳过一元业务超时，HTTP `/readyz` 依赖 `http.Timeout(0)`（`internal/server/http.go:91-94`）不被截断。
  - HTTP 无结果缓存，gRPC 仅 Watch 使用 250ms 缓存（Check/List 实时）；两条路径的停机、缓存与超时行为仍不统一（缓存键目前只有空 service 单值，未来扩展 service 维度时需避免互相污染）。
- **影响**：优雅停机时 gRPC health 已转为 NOT_SERVING，而 HTTP readiness 仍返回 200，滚动发布/摘流期间流量可能继续进入正在关闭的 Pod；两个超时常量各自演化会导致 HTTP/gRPC 探测截止时间漂移；依赖“服务级 timeout=0”这一隐性前提，后续调整超时容易回归。
- **建议**：让 `Checker`/HTTP handler 可感知 draining/shutdown 状态并与 `ShutdownStreams` 联动；把 probe timeout 做成单一配置项（例如 `health.probe_timeout`）并由 gRPC/HTTP 共用；提供带 service 键维度的统一健康视图与缓存供 HTTP `/readyz` 与 gRPC health 使用，补充停机期间 HTTP/gRPC 行为一致性测试。

### OBS-05 [中] 请求日志默认记录完整 args 且所有业务错误按 ERROR 输出

**状态**：部分修复

- **已修复部分与当前证据**：`internal/pkg/logger/middleware.go:60-65` 在 `request_id`/`user_id` 非空时写入请求日志，`logger_extra_test.go:246-260` 验证直接写入与经 `consts.WithContext` carrier 由内层中间件写入的 ID 都能出现在外层慢日志；边界错误日志（`http.go:291-304`）只记录白名单字段，避免原始错误消息进入日志。
- **仍存在**：
  - `internal/pkg/logger/middleware.go:48-59,75-85`：成功请求仍以 INFO 记录 `args`（`redactArgs(req)` 对任意请求做 `fmt.Sprintf("%+v", req)`/String/`Redact()` 后仅走默认 `RedactString` 正则）；任意 `err != nil` 一律 `LevelError`（包括认证 401、限流 429、参数校验 400、redirect 3xx），`:66-68` 还以 `slog.Any("error", err)` 输出错误。
  - `internal/pkg/logger/sample.go:35-49` 只对 `<Warn` 采样，因此所有 4xx/3xx 错误日志都不被采样；成功请求的完整 proto/JSON 参数（业务标题或未来 PII 字段）会进入 stdout/文件/远程日志；`SlowThreshold` 只把 `args` 当字符串正则脱敏，无法按 proto 字段语义控制敏感字段。
- **影响**：每个成功请求的完整参数进入日志产生 PII 留存与日志体积膨胀；认证/限流攻击流量与重定向流量会产生大量未采样的 ERROR 日志，造成日志放大与误导告警；`args` 的脱敏强度弱于结构化属性。
- **建议**：默认不输出完整请求体（或仅 debug 且显式开启），改为记录安全的请求元数据（operation、长度、脱敏 ID 列表、或通过请求类型实现 `Redacter` 的允许字段白名单）；按状态码/错误类别区分级别（5xx ERROR、4xx WARN/INFO、redirect 单独 outcome、慢请求 WARN），对 401/429 做聚合/采样或限速日志；将 PII 字段清单纳入统一 Redacter 并增加测试。

### OBS-06 [中] 自定义脱敏键、嵌套任意值、消息与远程传输的隐私边界不足

**状态**：未修复

- **证据**：
  - `internal/pkg/logger/redact.go:52-91`：`redact_keys` 只在属性**键名**匹配时生效；`RedactString` 的正则（`:11-31`）只包含内置关键字，不包含用户追加的 `RedactKeys`；`SlowThreshold` 的 `redactArgs`（`middleware.go:75-85`）没有传入 `RedactKeys`。嵌套结构通过 `slog.Any` 输出时被 `fmt.Sprint` 成字符串，只能依赖内置正则，自定义键（如 `national_id`、`email`）不会脱敏；正则还会把 `token=abc&foo=bar` 之类整段吞掉，存在过度脱敏/字段丢失。
  - `internal/pkg/logger/logger.go:105-107` 仅在 `Redact=true` 时安装 `ReplaceAttr`；而 `SlowThreshold` 无论 `Redact` 是否开启都调用 `RedactString`（`middleware.go:84`），`httpRecoveryFilter`/`logHTTPBoundaryError` 直接使用注入 logger 也未统一走该 Redactor，开关语义不一致；`Redact=false` 时其他属性仍可能原样输出。
  - 远程日志默认 `insecure: true`（`configs/config.yaml:37-43`），`configs/config.prod.yaml` 未覆盖 `log.remote.insecure`；`remote.go:38-46` 对无 scheme 的 endpoint 按 `Insecure` 选择 `http://`，`validateLog`（`internal/conf/validate.go:65-76`）只检查 endpoint 非空，不阻止生产启用明文。
- **影响**：运营人员以为配置了 `redact_keys` 就覆盖了业务敏感字段，但字符串/嵌套值/请求 args 仍可能泄露；关闭脱敏时出现部分脱敏、部分不脱敏的不可预期行为；生产启用远程日志若只设置 `LOG_REMOTE_ENDPOINT` 会默认明文发送含请求参数的日志；日志 handler 与边界/panic 日志的脱敏来源不统一。
- **建议**：把脱敏实现改为结构化递归处理（键名匹配 + 值类型/大小限制），让 `RedactKeys` 同时作用于字符串正则候选并使用词边界；统一由同一个 Redactor 驱动 handler ReplaceAttr 与 `SlowThreshold`/边界/panic 日志的 args 脱敏，保持 `Redact=false` 语义一致；生产配置/启动校验强制 `log.remote.insecure=false`（或要求显式允许明文），并支持自定义 CA/双向 TLS。

### OBS-07 [中] 远程日志逐行 HTTP 投递、失败与队列满静默丢弃、sink 耦合

**状态**：未修复

- **证据**：
  - `internal/pkg/logger/logger.go:80-94` 用 `io.MultiWriter` 串联
    stdout/文件/远程：任一前置 writer 返回错误（如 stdout EPIPE、轮转写盘失败）会
    短路后续 sink，导致文件/远程都收不到该行。
  - `internal/pkg/logger/remote.go:65-85`：`Write` 向容量 1024 的 channel 非阻塞
    投递，`default` 分支静默丢弃并返回成功（`return len(p), nil`），无计数/告警；
    `:87-111` 单 goroutine 串行发送，`:145-165` 每行一次独立 POST（无批量/压缩/
    限流），失败仅 `finishLine(false)` 增加 `unsent`，无重试/退避；`:167-203`
    `Close` 只在关闭时输出一条汇总 warn，且 2s 排空超时后剩余行丢弃。
- **影响**：远程日志实际为“best-effort、无重试、无批量”，单行 POST + 2s 超时
  使吞吐上限低、故障时队列迅速耗尽并静默丢弃，无法满足审计/排障对日志完整性
  的预期；日志输出故障（文件满/管道关闭）会级联影响其它 sink；没有可观测的
  丢弃率、失败率指标或告警。
- **建议**：明确投递语义（at-most-once/at-least-once）并写入配置文档；优先
  改为本地批量 JSONL + 重试/退避/有界磁盘缓冲，或直接依赖 stdout + 采集 agent；
  将多个 sink 解耦（独立 goroutine/错误隔离，某 sink 失败不影响其他 sink）；在
  队列满、HTTP 非 2xx、排空超时时输出限频 warn 并暴露自监控计数；避免单行请求。

### OBS-08 [中] 全局累计采样破坏 trace/日志关联与低频场景可见性

**状态**：未修复

- **证据**：`internal/pkg/logger/sample.go:10-49` 使用一个共享 `sampleState`
  累加器，对**所有来源、所有低于 warn 级别**的记录统一按序采样；`:52-60` 派生
  handler 继续共享同一状态；`logger.go:108-111` 在 handler 最外层包装。
- **影响**：采样与请求/链路无关：同一条 trace 内某些日志被保留、某些被丢弃，
  trace 中被采样展示的请求仍可能完全没有日志；不同组件（server access、job、
  MQ、启动/生命周期 info）互相消耗采样额度；低流量下 `sample_ratio=0.1` 需累计
  到第 10 条才保留一条，前 9 条（可能正是关键切换/重启信息）被丢弃；高并发时
  全局互斥锁还会成为日志路径争用点。
- **建议**：按日志类别/来源分别采样或采用 trace 决策一致的采样（例如记录
  span 的 sampled 标志、关键审计/生命周期日志不采样），将访问日志采样与业务
  日志分离；评估在日志采集器侧做 tail sampling 替代进程内全局累计采样；保留
  `sample_ratio=0` 关闭采样的清晰语义。

### OBS-09 [中] Tracing 采样 0 变全采样、资源/导出/传播配置存在缺口

**状态**：未修复

- **证据**：
  - `internal/pkg/tracing/tracing.go:32-34,43-46`：`SampleRatio <= 0` 统一改为 1； `internal/conf/validate.go:104-111` 允许 `[0,1]`，配置注释也写明“非正值按 1”， 但 `sample_ratio: 0` 的直觉语义是 0% 采样，实际却变成全采样；无法在保持 tracing enabled 时禁用采样。
  - `tracing.go:47-53` exporter 只设置 endpoint/insecure，没有导出超时、headers、 压缩、重试/队列大小；`:58-70` resource 仅 `service.name/service.version`， 缺少 `deployment.environment`、`service.instance.id`、`k8s.pod.name` 等； `sdktrace.WithBatcher(exporter)` 使用默认队列（满时 SDK 丢弃 span，应用侧无计数/日志）。
  - `internal/server/providers.go:58-79` 仅给 `tp.Shutdown` 5s 超时，而 OTLP batch exporter 默认导出超时更长，Collector 不可达/慢响应时在途 batch 可能丢失；错误只 warn 一次。
  - `internal/pkg/tracing/tracing.go:71-72` 将全局 propagator 设为 `TraceContext + Baggage`，但 `internal/server/middleware.go:98` 调用 Kratos `tracing.Server` 未传 `WithPropagator`，其默认 propagator 还包含 Kratos `Metadata`（提取/写入 `x-md-service-name` 到 peer.service）；两侧传播字段不一致，且入站 Baggage/`x-md-service-name` 无大小/内容过滤。
- **影响**：`sample_ratio: 0` 造成意外的全量采集成本；多副本 trace 无法区分 Pod/环境；Collector 故障期间 span 被静默丢弃且关闭时可能未刷新完；客户端可通过 `traceparent` sampled 位影响父采样决策、通过 Baggage 传递任意上下文并被继续传播；`peer.service` 可被入站 header 伪造。
- **建议**：明确采样语义（0=0%/禁止采样并与 enabled 区分，或在配置校验拒绝 0 并要求 disable 开关）；为 resource 增加环境/实例/K8s 属性并统一 logs/metrics； 配置 exporter timeout/重试/队列上限并在应用侧记录导出失败/丢弃指标；关闭超时与 exporter 超时对齐；服务端显式使用项目定义 propagator，限制 Baggage 大小/键白名单，并校验或移除对 `x-md-service-name` 的信任。

### OBS-10 [中] Trace 关联断点：非 Context 日志、空属性、流式长 span 与 MQ/Job

**状态**：部分修复

- **已修复部分与当前证据**：`SlowThreshold` 请求日志已写入 `request_id/user_id`（`internal/pkg/logger/middleware.go:60-65`，测试 `logger_extra_test.go:246-260`）；HTTP 边界错误/panic 日志带 `request_id/trace_id` 字段（`internal/server/http.go:253-258,291-303`，测试 `transport_extra_test.go:800-841`）；Job 跳过/锁失败/尝试失败日志已使用 `DebugContext`/`ErrorContext`/`WarnContext`（`internal/job/scheduler.go:326,368,383,401-405`）。
- **仍存在**：
  - `internal/pkg/logger/logger.go:103` 无条件附加 Kratos `tracing.TraceAttrs`； 该函数在无 span 时仍输出 `trace_id=""` 与 `span_id=""`，所有启动/清理/无 链路日志都带空关联字段。
  - `internal/pkg/mq/consumer.go:201-209` 从消息头提取 trace 并创建 consumer span， 但 `:213-262,306` 的失败/DLQ/丢弃日志都用 `c.logger.Debug/Error`（不带 ctx）， 因此这些日志没有 trace_id/span_id；`:252-253` 只 `span.RecordError` 未 `span.SetStatus(codes.Error, ...)`；MQ 没有任何 metrics，且 `internal/server/providers.go:208-230` 的 ConsumerOptions 未接收 TracerProvider/MeterProvider，依赖全局 provider。`providers.go:219-225` 的消费回调日志本身也未带 ctx。
  - `internal/job/scheduler.go:185-186` 创建 `jobs_runs_total` / `jobs_duration_seconds` 未应用 `metrics.namespace`，`:362,391,409` duration 仅在 success/最终 error 记录，skipped/lock_error 无耗时样本；`:401-405` 尝试失败仅 WarnContext，不记录到 span（只有最终错误 RecordError）；`:440,480` 启动/停止日志与 `:576-595` cron adapter 日志不使用 Context。
  - 流式 RPC：HTTP 生成 handler 的 `ctx.Middleware` 包住整个 SSE/WebSocket 流， gRPC `streamServerInterceptor`（`internal/server/stream.go:27-58`）也把整条流 作为一次中间件调用；因此 tracing span 与 `server_requests_seconds` 观测值 等于长连接存活时间，流期间每条消息没有子 span/指标；`SlowThreshold` 在流 关闭时才输出一条“server request”。
- **影响**：MQ 消费失败、死信丢失等最关键日志缺失 trace 关联，trace 上错误状态 不完整；Job 指标命名与 namespace 配置脱节且跳过/锁失败无法从 duration 观察； 长连接会长期占用未结束 span、污染延迟直方图并延迟导出；空 trace_id 属性增加 日志索引噪音；Job 尝试失败与 cron 调度日志仍出现关联断点。
- **建议**：业务/库内日志统一使用 `*Context` 方法；MQ `RecordError` 同时 `SetStatus` 并补齐消费/重试/死信指标，显式注入 Tracer/Meter provider；Job 记录每次尝试事件/错误状态，统一指标命名并传 namespace；流式观测拆分连接生命周期指标（如 `stream_active`、`stream_duration`、TTFB/消息数），避免混入 一元请求延迟直方图；`TraceAttrs` 仅在 span 有效时输出。

### OBS-11 [中] 指标覆盖、命名、分桶与长连接失真

**状态**：未修复

- **证据**：
  - `internal/pkg/metrics/metrics.go:76-94` 仅注册 Kratos contrib 的 server requests counter/histogram；`internal/pkg/client`、`internal/data`、 `internal/pkg/mq`、`internal/pkg/database`、`internal/pkg/file`、`internal/pkg/storage` 均无指标注册（grep 无 metrics 调用）；没有 Go runtime/进程、GC、goroutine、连接池（`sql.DBStats`）、Redis、 出站 client 重试/熔断、MQ 消费/DLQ、文件/S3 操作、请求 in-flight 指标。
  - 命名：server 指标带 `metrics.namespace` 前缀（`metrics.go:96-102`），Job 指标在 `scheduler.go:185-186` 使用裸名 `jobs_runs_total`/ `jobs_duration_seconds`；server 指标名为 contrib 的 `server_requests_code_total` / `server_requests_seconds`。
  - 分桶：Kratos contrib `DefaultSecondsHistogram` 显式边界最大 1s （`0.005...1`），而 HTTP/gRPC 业务超时为 1s/2s、Job 超时 30s、流式连接可持续 数小时；`jobs_duration_seconds` 未设显式 bucket；流式调用也被计入 `server_requests_seconds`（见 OBS-10），长连接全部落入 `+Inf` 桶并拉高均值。
  - 标签基数：`kind/operation/code/reason` 当前 operation 来自生成常量、reason 来自有限错误集合，基数可控；但没有任何文档/校验约束未来新增 reason、动态 operation（如中间件 fallback `URL.Path`）或 redirect/文件操作的标签不引入高基数；redirect 已按实际 3xx 与 `REDIRECT` 记录（OBS-17 已修复），但文件/S3 等操作仍无指标（OBS-15/16）。
- **影响**：线上只能看到入口数量与延迟，无法定位出站依赖慢、DB 连接池耗尽、 Redis/MQ/文件/S3 异常、重试/熔断状态或 Go 运行时压力；命名不统一导致无法按 namespace 统一查询；>1s 延迟全部落入 `+Inf` 使 P99/超时分析失真；流式长连接污染请求延迟分布；文件与对象存储容量/错误无法告警。
- **建议**：定义统一指标命名与标签规范（namespace/semconv 二选一），补齐 runtime、 HTTP/gRPC client（按 operation/status/retry/breaker）、DB pool、Redis、MQ （consume/retry/DLQ）、文件/S3（operation/status/bytes/duration）、redirect 及 Job 完成状态指标；为每类直方图设置与超时匹配的显式 bucket；将流式连接从一元延迟指标中隔离；在文档与测试中明确标签白名单和基数上限，避免把原始 URL/用户输入/对象 key 放入 label（对象 key 使用模板化维度或仅计数）。

### OBS-12 [中] Request-ID/trace_id 在错误与响应路径覆盖不一致

**状态**：部分修复

- **已修复部分与当前证据**：
  - `internal/pkg/consts/consts.go:48-77,100-120` 的请求级 carrier 支持 `request_id/user_id/user_roles/tenant_id/trace_id/client_ip/language`，内层写入可被外层慢日志与响应编码器读取；绑定/404/405 的边界日志现包含 `request_id/trace_id` 字段（`internal/server/http.go:291-303`，测试 `transport_extra_test.go:800-841`）；panic 日志同样附带这两个字段（`http.go:253-258`）。
  - `internal/pkg/response/response.go:88-111` 将 `reason/message/metadata` 放入 `data`，并从 `metadata` 剔除保留键 `reason/message/request_id/trace_id`（测试 `response_test.go:265-307`）；`meta` 仍由 `responseMeta` 从 `consts` 读取 request_id/trace_id（`:325-337`）。
- **仍存在**：
  - trace_id 仅由 `internal/server/middleware.go:236-245` 的 `traceIDMiddleware` 在有效 SpanContext 时写入；禁用 tracing 时为空。404/405 和绑定错误在 `ctx.Middleware` 之前发生（OBS-01），不经过 tracing/traceID 中间件，因此边界日志的 trace_id 字段与响应 meta 的 trace_id 为空；panic 的 `httpRecoveryFilter` 位于 RequestID Filter 之外，panic 日志/响应 meta 的 request_id 与 trace_id 通常都为空（`http.go:61-68,249-259`）。
  - `internal/server/http.go:104-109` 的 404/405 响应可带 RequestID Filter 写入的 request_id，但错误响应 meta 缺 trace_id；gRPC 侧 `RequestIDMiddleware`（`middleware.go:107-110`）只写 reply header，不写 trace_id，统一响应契约仅覆盖 HTTP envelope，gRPC 错误没有 request_id/trace_id 的 metadata 约定。
  - `internal/pkg/redirect` 输出的 3xx 不走错误 envelope；RequestID Filter 仍写响应头，`SlowThreshold` 已按 3xx/`REDIRECT` 记录 request_id/trace_id 且不输出目标 URL（OBS-17 已修复），但仍无 `meta.request_id/trace_id` 响应体约定。
- **影响**：客户端/SRE 依据响应 meta 排障时，404/405、参数错误、panic、关闭流 503 等路径缺少 trace_id，gRPC 客户端只能靠日志 grep request_id；日志中 panic/部分 MQ 日志也缺 request_id/trace_id，跨日志-追踪-响应三方关联断裂。
- **建议**：明确 request_id/trace_id 的生成、校验与传播契约：边界统一生成 request_id，并在启用 tracing 时保证所有响应（含错误/404/405/bind/panic/redirect）附带 trace_id；把 recovery 移到 RequestID Filter 内层或从 request/response header 回填；gRPC 通过统一 metadata/error details 返回 request_id/trace_id；在日志 handler 中同时从 `consts` 与 span 提取非空关联字段；为所有错误路径增加断言响应 meta/header 的一致性的集成测试。

### OBS-13 [中] 多副本观测缺少实例/环境标识与统一关联维度

**状态**：未修复

- **证据**：`cmd/kratos-wsx-layout/main.go:40,130-135` 日志通过 `service.id`（os.Hostname）、 `service.name`、`service.version`、`service.env` 标识实例；而 `internal/pkg/tracing/tracing.go:58-64` 与 `internal/pkg/metrics/metrics.go:56-63` 的 resource 只有 `service.name`/`service.version`，没有 `service.instance.id`、 环境或 K8s Pod 属性；`deploy/k8s/statefulset.yaml:9` 以 `replicas: 2` 部署， Pod 身份由 `metadata.labels['apps.kubernetes.io/pod-index']` 提供但只注入 `SNOWFLAKE_NODE`（`:75-80`），未进入观测 resource。配置默认 `prod` tracing `sample_ratio: 0.1`（`configs/config.prod.yaml:10-15`），且无 tail sampling/ exemplar 配置；MQ 只透传 traceparent，不传播 request_id。
- **影响**：多副本时告警/慢查询只能看到相同 `service.name` 的 trace/metrics， 无法区分具体 Pod/实例；日志里的 hostname 与 trace/metrics 无法直接 join； 采样后的 trace 与未采样请求日志难以按副本对齐；跨副本周期任务（Redis 锁） 的跳过/竞争只有单机日志，缺少统一维度聚合。
- **建议**：为 Tracer/Meter resource 增加 `service.instance.id`/环境/namespace/ Pod 等属性，并在所有日志中复用同一实例 ID；评估在指标中提供 trace exemplar 或以 request_id 作为受控关联；在部署文档中明确多副本 Prometheus 抓取与日志 聚合配置；对定时任务补充 leader/lock 指标以便跨副本观察。

### OBS-14 [低] 生命周期/启动期观测顺序与配置选项契约问题

**状态**：未修复

- **证据**：
  - `cmd/kratos-wsx-layout/wire_gen.go:28-98` 先构造 `data.NewData`（含启动 DB/Redis Ping 与 可选 ent SQL 日志，见 `internal/data/data.go:135-137,180-186`），之后才创建 TracerProvider 与 Metrics exporter；启动探测失败只有 slog Warn，没有 Trace/Metrics 记录。
  - `internal/pkg/logger/logger.go:33-34` 定义 `Options.SlowThreshold` 但 `Build`（`:75-121`）从未读取；`cmd/kratos-wsx-layout/main.go:101-110` 又把它传给 Options，而 `internal/server/middleware.go:105` 实际直接从 `bc.GetLog()` 读取，形成无效配置入口。
  - `cmd/kratos-wsx-layout/main.go:86,128-150` 的 defer 顺序为 `cleanup()` → `closeLogger()` → `c.Close()`；`c.Watch("log.level", ...)`（`:137-144`）在 logger 关闭后、配置源关闭前仍可能触发回调并写日志到已关闭的 sink（remote 会静默忽略，文件 writer 可能返回错误）；配置加载/校验失败（`:73-97`）在 logger 构建前以 panic 输出，不是结构化日志。
  - 观测资源清理顺序：`wire_gen.go:93-99` 的 cleanup 先关闭 MQ 与协程池（cleanup5/cleanup4），再关 Metrics、Tracing、Data（cleanup3/cleanup2/cleanup），最后由 `defer closeLogger()` 关闭 logger；日志 drain 在 Metrics/Tracing 关闭之后进行，若 remote 慢关闭会额外占用停机时间（2.5s 上限）。
- **影响**：启动阶段依赖故障无法进入既有 trace/指标看板；无效 `SlowThreshold` 选项容易误导调用方；极端情况下配置回调与关闭竞态会产生无意义错误； 启动失败缺乏与运行期一致的日志结构。
- **建议**：在数据层初始化前建立最小 logger 与 tracing/metrics（或将启动 Ping 拆到依赖就绪后执行），为启动/停机阶段增加结构化生命周期日志与耗时指标； 删除或真正使用 `Options.SlowThreshold` 并更新文档；在停止流程中先停止配置 Watch 再关闭 logger，统一清理顺序并记录关闭各阶段耗时/失败。

### OBS-15 [中] `internal/pkg/file.HTTPHandler` 原生 handler 绕过 Kratos 观测/安全中间件

**状态**：未修复

- **证据**：
  - `internal/pkg/file/http.go:40-47` 的 `HTTPHandler` 只持有 service 与选项，不接收 logger/tracer/meter；`Upload`（`:95-141`）与 `Download`（`:146-181`）是原生 `net/http` handler，成功路径只调用 `response.EncodeResponse`（`:131-137`）或直接 `http.ServeContent`/`io.Copy`（`:168-180`），没有请求耗时、字节数、状态码、trace span 或访问日志。
  - `internal/pkg/file/http.go:212-242` 的 `writeHTTPError` 只调用 `response.EncodeError(w, r, normalizeHTTPError(err))`：不写边界错误日志、不调用 `i18n.TranslateError`，错误消息不会按请求语言本地化，也没有 `request_id/trace_id` 关联日志；方法不允许（`:96-99,147-150`）与参数/存储错误同样静默返回。
  - `HTTPHandler` 不是 Kratos 生成的 routed handler。若通过 `srv.Handle`/`HandleFunc` 挂载（与 `internal/server/http.go:120-135` 的基础设施端点相同方式），只经过 `http.go:61-90` 的 HTTP Filters，不经过 `middleware.go:89-151` 的 `tracing.Server`、`metrics.ServerMiddleware`、`SlowThreshold`、`RequestIDMiddleware`、`auth.Server`、`rateLimit` 等服务中间件，因此不计入 `kratos_server_requests_*`、无 trace span、无慢/访问日志、也不受服务层鉴权/限流约束；若直接挂到原生 `net/http` mux，则连 RequestContext/RequestID/i18n/CORS/recovery Filter 都不经过，`response` meta 的 request_id 为空，panic 也没有统一信封。
  - 测试 `internal/pkg/file/http_test.go` 只验证统一信封、方法/大小/类型/key 行为，未断言日志/指标/请求 ID/语言或中间件覆盖。
- **影响**：文件上传/下载等高流量、长耗时接口在监控、慢日志、trace 中不可见，无法按 operation 聚合错误或排查超大文件/慢下载；错误响应缺少脱敏边界日志与本地化，审计与关联断链；挂到 Kratos 路由时会意外绕过鉴权/限流等服务中间件，挂到原生 mux 时连 CORS/请求 ID 等边界能力也缺失。
- **建议**：提供显式接入方式：要么由 Kratos 路由层包装为带 `operation` 的路由并显式经过统一观测/安全中间件，要么在 `HTTPHandler` 构造时注入 logger/Redactor/metrics/tracer 并自行记录安全元数据（operation、code/reason、耗时、字节数、客户端 IP；不记录原始文件名/key/内容）；`writeHTTPError` 走与 `encodeErrorWithLogger` 同构的归一化+翻译+脱敏边界日志；为上传/下载暴露 request/bytes/error 指标与 span，并在测试中覆盖请求 ID、i18n 与错误日志契约。

### OBS-16 [中] S3Store/文件存储操作缺少日志、指标与 trace 观测

**状态**：未修复

- **证据**：
  - `internal/pkg/storage/s3.go:56-63` 的 `S3Store` 只有 `bucket` 与 `backend`，没有 logger/meter/tracer；`Put`（`:173-221`）、`Get`（`:259-272`）、`Stat`（`:274-293`）、`Delete`（`:295-315`）、`Exists`（`:317-323`）、`List`（`:325-349`）、`PresignGet/PresignPut`（`:352-376`）、`BucketExists/EnsureBucket`（`:380-402`）均无操作耗时、结果/错误计数、字节数或重试观测；`mapS3Error`（`:408-427`）只做错误映射，未记录错误日志。
  - `minioBackend`（`s3.go:392-479`）直接使用 `minio.Client` 调用，未在 `S3Options.Transport`（`:50-51`）或 backend 上接入 otelhttp/span；分片上传、ListObjects 流式遍历、对象不存在、取消/超时等场景没有 trace/metrics；`internal/pkg/storage` 与 `internal/pkg/file` 非测试代码均无 `slog`/`metrics`/`trace` 引用。
  - `internal/pkg/storage/storage.go:85-104,438-645` 的 `LocalStore` 与 `internal/pkg/file/file.go:82-91,258-443` 的 `file.Service` 同样没有日志、指标与 span；上传限制触发 `ErrFileTooLarge`、`ErrCommitted`（仅通过返回错误表达对象已提交）、局部失败等只能由调用方猜测，跨层无关联 ID。
  - 现有测试（如 `internal/pkg/storage/s3_test.go`、`internal/pkg/file/file_test.go`）覆盖功能与错误映射，不覆盖日志脱敏、指标或 trace。
- **影响**：对象存储/文件服务是典型外部依赖，线上无法观察 S3/MinIO 延迟、错误率、重试、分片/大对象吞吐与容量，也无法区分本地磁盘错误与远端对象不存在；`ErrCommitted` 等部分提交状态缺少醒目标记日志；排障时无法将文件 HTTP 请求与底层 Put/Get/List 调用串联（请求关联断链与 OBS-15 叠加）。若直接打印 key、bucket 或预签名 URL 还可能泄露敏感路径/签名。
- **建议**：为 `storage` 注入可选 logger/MeterProvider/TracerProvider（或提供装饰器包装 `ObjectStore`/`s3Backend`），按 operation（put/get/stat/delete/exists/list/presign/ensure_bucket）记录 duration/bytes/status/reason/retry 指标与错误日志，trace 通过 `S3Options.Transport` 包装 `http.RoundTripper` 或 backend 方法创建 span；日志只记录脱敏后的 key 摘要/长度、bucket 名可按配置脱敏，禁止记录凭证、请求头与预签名 URL 全文；对 `ErrCommitted`、局部写失败、限流/超时等关键错误记录 warn/error 并保持 `errs`/`response` 映射一致。

### OBS-17 [中] redirect 生命周期日志缺失且请求指标/慢日志误判为 500/ERROR

**状态**：已修复

- **已修复内容**：
  - `SlowThreshold` 增加 `redirector` 接口识别（`internal/pkg/logger/middleware.go:23-29`）：错误链含 Redirector 时以 `Redirect()` 返回的实际状态码作为 `code`、`reason` 固定为 `REDIRECT`，日志级别保持 INFO（慢请求仍升 WARN），且不记录 `error` 字段/目标 URL（`:50-62,85-86`）。
  - `metrics.ServerMiddleware` 改为自定义 `serverMiddleware`（`internal/pkg/metrics/metrics.go:104-161`），在与 contrib 相同标签语义下额外识别 Redirector，按实际 3xx 状态与 `REDIRECT` reason 记录 `kratos_server_requests_code_total` 与延迟直方图，不再落入 500/`UNKNOWN`。
  - 测试：`TestSlowThresholdRedirect` 验证 INFO/WARN 级别、`code=302`/`reason=REDIRECT`、不包含目标 URL/query/`error=` 文本（`internal/pkg/logger/logger_extra_test.go:264-322`）；`TestServerMiddlewareMetricLabels` 验证普通错误与 redirect 的 code/reason 标签（`internal/pkg/metrics/extra_test.go:62-109`）。
  - 有效 Redirector 仍由 `errs.IsRedirect`/`response` 校验（非法 tuple/typed nil 不再作为 redirect 记录，见 `TR-14`/`U-19`）。
- **影响**：301/302/303/307/308 正常跳转不再被误计为 500 错误/ERROR 日志，慢日志与请求指标可按 `code=3xx,reason=REDIRECT` 观测且不泄露目标 URL；`encodeErrorWithLogger` 仍跳过重定向边界日志，但请求级 SlowThreshold 日志已提供基础生命周期记录。
- **建议**：保持回归测试；后续如需更细的跳转来源/目标 host 统计，可在脱敏前提下增加专用 redirect 指标/日志，但不得记录完整 Location/query。

## 3. 权衡

- **进程内日志 vs 采集代理**：保留 stdout/文件/远程三路复用方便本地与独立部署， 但自研远程 sink 需要承担批量、重试、背压、磁盘缓冲与安全传输；模板可以选择 “stdout + 外部采集 agent”作为生产默认，把远程投递降级为可选适配器或明确 best-effort 语义，减少重复建设。
- **采样位置与关联性**：进程内低开销 head sampling 能削减日志/成本，但无法感知 错误与 trace 全貌；tail sampling/集中采样更准确但依赖后端。模板级建议是保留 head sampling 仅用于高频低级别日志（或访问日志），关键错误/审计/生命周期 不采样，并在 trace 侧保持 ParentBased 一致性。
- **健康检查严格性与探针成本**：liveness 只检查进程、readiness 检查依赖是正确 分层；当前 HTTP `/readyz` 无请求间缓存、gRPC 仅 Watch 有 250ms 缓存， 对依赖做共享缓存/轮询可以降低 DB 压力但会让摘流延迟最多一个 TTL。 需要在“快速摘流”与“探针放大”之间给出可配置 TTL/超时，并保证停机状态实时 反映到两种 transport 的 readiness。
- **单飞与探针超时**：`Checker` 已通过 waiters 摘除超时未完成的 inflight 并取消，避免永久粘滞；忽略 ctx 的 Probe 仍会在被弃置后继续运行，现通过每探针 `maxProbeInflight=2` 限制残留并发（见 `resilience.md` R-23），仍需要 Probe 契约（必须尊重 ctx）、退避与残留指标。
- **指标完整性与基数控制**：补充 client/DB/MQ/文件/S3/runtime 指标会显著提升可观测性， 但必须约束 label（operation 使用静态常量、不把 URL/用户输入/对象 key/reason 任意值放进 label）；流式与一元请求应使用不同指标而非强行共用同一延迟直方图；redirect 已按实际 3xx/`REDIRECT` 记录，可据此建立独立告警口径。
- **统一响应契约与多传输**：HTTP 统一 envelope 把 request_id/trace_id 放在 meta、错误对象放入 data 是清晰契约，但 gRPC、流式接口、基础设施端点、原生 `file.HTTPHandler` 与 redirect 3xx 不在 envelope 内；需要显式 定义各传输的关联字段位置（metadata/header/JSON）并测试一致，而不是依赖 中间件偶然覆盖。
- **本地限流/幂等与多副本观测**：限流、幂等、Session 均为单进程语义，多副本 下观测指标会显示每实例局部行为；在引入共享存储前，至少应通过实例维度与文档 说明避免误判全局状态。

## 4. 非目标

- 不评审业务日志的具体内容规范、审计留存周期、日志脱敏合规政策或日志平台选型。
- 不设计/部署具体 Trace/Metrics 后端（Jaeger、Prometheus、Grafana、告警规则、
  SLO 看板），也不进行容量规划或压测。
- 不修改任何代码、配置、生成物、其他设计文档、README 或 CHANGELOG。
- 不覆盖认证/安全设计（见 `docs/design/security.md`）、工具包/维护性设计（见
  `docs/design/utilities.md`、`docs/design/maintainability.md`）中的其他问题。
- 不验证动态采样、OpenTelemetry SDK 内部实现之外的第三方后端行为；证据以仓库
  代码与当前依赖模块源码为准。

## 5. 相关文件

- 日志：`internal/pkg/logger/logger.go`、`middleware.go`、`redact.go`、
  `sample.go`、`rotate.go`、`remote.go`、`internal/pkg/logger/*_test.go`
- 追踪：`internal/pkg/tracing/tracing.go`、`internal/server/middleware.go`、
  `internal/server/stream.go`、`internal/job/scheduler.go`、`internal/pkg/mq/*.go`、
  `internal/server/http.go`（边界错误/panic 日志）
- 指标：`internal/pkg/metrics/metrics.go`、`internal/server/middleware.go`、
  `internal/server/http.go`、`internal/server/grpc.go`、`internal/job/scheduler.go`
- 健康：`internal/pkg/health/health.go`、`internal/server/grpc_health.go`、
  `internal/server/shutdown.go`、`internal/server/http.go`、`internal/data/data.go`、
  `deploy/k8s/statefulset.yaml`、`internal/pkg/health/*_test.go`、
  `internal/server/grpc_health_test.go`
- 关联/契约：`internal/pkg/consts/consts.go`、`internal/pkg/security/security.go`、
  `internal/pkg/errs/errs.go`、`internal/pkg/response/response.go`、
  `internal/pkg/i18n/i18n.go`
- 文件/重定向/存储：`internal/pkg/file/file.go`、`internal/pkg/file/http.go`、
  `internal/pkg/file/http_test.go`、`internal/pkg/redirect/redirect.go`、
  `internal/pkg/redirect/redirect_test.go`、`internal/server/redirect_test.go`、
  `internal/pkg/storage/storage.go`、`internal/pkg/storage/s3.go`、
  `internal/pkg/storage/s3_test.go`
- 装配与配置：`cmd/kratos-wsx-layout/main.go`、`cmd/kratos-wsx-layout/providers.go`、
  `cmd/kratos-wsx-layout/wire_gen.go`、`internal/conf/validate.go`、`configs/config.yaml`、
  `configs/config.dev.yaml`、`configs/config.prod.yaml`、`deploy/k8s/configmap.yaml`
