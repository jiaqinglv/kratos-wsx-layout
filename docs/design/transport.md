# 传输层与 API 契约设计审查

- 审查日期：2026-12-20
- 代码基线：`965c738`（`main`）；工作树包含后续未提交修复批次，以下状态与行号按当前工作区核对。
- 审查范围：HTTP/gRPC 服务装配、HTTP filter 与 Kratos 中间件的顺序和作用域（一元/流式/基础设施端点/标准 `net/http` 处理器）、超时与停机、SSE/WebSocket 传输契约、OpenAPI 生成与路由注册、统一错误信封与错误 `data` 载荷、错误 Code/Reason 映射、i18n 与语言协商、重定向错误封装、幂等中间件、健康探针、HTTP 405/406 等内容协商边界。
- 证据口径：只列可在当前工作区或锁定依赖版本中直接核对的问题；`github.com/go-kratos/kratos/v3@v3.0.0`、`google.golang.org/grpc@v1.81.1` 与 `github.com/gorilla/mux@v1.8.1` 的行为按模块缓存源码核对。
- 与既有文档的关系：本文不重复 `AGENTS.md`、`docs/configuration.md` 和 `docs/packages/*.md` 已完整描述的配置字段与常规用法；`docs/packages/response.md`、`docs/packages/redirect.md`、`docs/packages/file.md` 已明确记录的信封/重定向/文件限制只在与系统契约冲突时再提。生成链路脆弱性、进程内幂等/限流副本语义等另见 `docs/design/maintainability.md` 与 `docs/design/resilience.md`。

## 1. 现状与设计意图

### 1.1 服务装配与分层边界

`internal/server` 同时构造 HTTP 与 gRPC 服务，由 `cmd/kratos-wsx-layout/wire_gen.go` 通过 Wire 注入同一个 `*idempotency.Store`、`auth.Verifier`、`health.Checker`、`metrics.Exporter` 和 `trace.TracerProvider`。设计意图是让两种传输共享同一套业务 service、错误归一化、i18n、鉴权、限流、幂等与健康状态，并通过 Kratos `transport.Server` 接入统一的启停流程。`server.ProviderSet` 暴露 `NewGRPCServerWithStore` / `NewHTTPServerWithStore` /
`NewWSServer`；不带 store 的 HTTP/gRPC 变体仅用于测试与兼容调用。

HTTP 侧存在两层横切机制：

1. **HTTP filter 层**（`internal/server/http.go:60-92`，包裹整个 mux router，因此也覆盖基础设施端点、404/405 和路由绑定）：
   `RequestContext → securityHeaders → i18n.HTTPFilter → httpRecovery → stripHTTPHeaders → CORS（按配置）→ RequestID（按配置）→ ClientIP → streamLifecycle`。`securityHeadersFilter` 统一补充 `X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`（不覆盖下游已设置值，`http.go:147-159`）。
2. **Kratos service middleware 层**（`internal/server/middleware.go:89-150`，只包裹生成的业务 handler 调用）：
   `recovery → requestContext → i18n.Language → unaryTimeout（配置 >0 时）→ tracing → traceID → metrics → slowLog → RequestID → metadata → rateLimit（按配置，豁免包装）→ auth（按配置）→ i18n.Errors → validate.Validator（豁免包装）→ idempotency（按配置，豁免包装）→ errs.Server`。

流式请求使用同一 middleware 构造器的变体：gRPC 流走 `streamMiddlewares`（`middleware.go:67-75`，不含 timeout、auth、idempotency；认证在最终 handler 前由 `auth.StreamServer` 执行，`stream.go:36-53`）；HTTP 流则由生成代码调用 `ctx.Middleware`，实际走 HTTP 的一元 middleware 链，超时按 `streamingHTTPOperations` 跳过，但幂等中间件仍在链上。`i18n.HTTPFilter` 与 `security.RequestContext` 在 filter 层已建立语言与共享 context carrier，service middleware 中的同名步骤因此只对 gRPC 或缺少 carrier 的调用生效。

基础设施路由 `/healthz`、`/readyz`、`/metrics`、`/docs`、`/openapi.yaml`、`/debug/pprof/` 注册在 router 上，不进入 service middleware；但它们仍在 filter 链之内（i18n、CORS、RequestID、ClientIP、recovery 均会执行），测试 `internal/server/http_extra_test.go:22-103` 和 `test/integration/features_test.go:13-65` 也把 CORS/Request-ID 头作为 `/healthz` 契约验证。通过 `srv.HandleFunc`/`srv.Handle` 挂载的标准 `net/http` 处理器（例如 `internal/pkg/file.HTTPHandler`）同样只经过 filter 链，不进入 service middleware（见 TR-15）。

gRPC 侧 `/grpc.health.v1.Health/*` 与 reflection（Kratos 默认注册，`internal/server/grpc.go:68-70`）注册在同一 `grpc.Server` 上；`withoutGovernanceExempt` 对 `grpcGovernanceOperations` 中的 health Check/List/Watch 与 reflection v1/v1alpha 跳过限流、校验与幂等，`shouldSkipUnaryTimeout` 使用同一名单跳过业务超时，认证仍由 `auth.whitelist` 配置控制（`configs/config.yaml:100-110`）。

### 1.2 超时与停机设计

为避免 Kratos 默认 1s 服务级超时截断长连接与 `/readyz`，HTTP 与 gRPC 均显式设置 `Timeout(0)`（`internal/server/http.go:94`、`internal/server/grpc.go:58`），再由 `unaryTimeoutMiddleware` 对一元业务请求按 `server.http/grpc.timeout` 施加 deadline。HTTP 流式 operation 从 `v1.TodoService_ServiceDesc.Streams` 动态生成跳过集合（`internal/server/middleware.go:154-160`）；gRPC health 与 reflection 使用手写的 operation 名单（`middleware.go:164-170`）。

停机由 `cmd/kratos-wsx-layout/main.go:48-67` 的 `kratos.BeforeStop` 调用 `serverpkg.ShutdownStreams()`，取消全局 `defaultStreamTracker` 中登记的流上下文并进入 `shuttingDown` 状态；新 HTTP 流由 `streamLifecycleFilter` 返回 503，新 gRPC 流由自定义流拦截器返回 `Unavailable`；HTTP 侧还对 hijacked WebSocket 连接注册 `closeHijacked`（`http.go:182-184,232-240`）。`StopTimeout` 为 15s。注意：`streamLifecycleFilter` 只覆盖升级请求处理器生命周期；wsx `UpgradeHTTP` 在 hijack 后立即返回，已建立的 wsx 连接不在 tracker 中，`ShutdownStreams` 只拒绝新的 `/ws` 请求/升级，已建立连接由 `WSServer.Stop`/`ws.Server.Stop` 在 Kratos 应用停机时与 HTTP server 并发执行 `Stop` 关闭。`streamTracker` 在 `shutdown` 时同时取消 `shutdownCtx`，供 gRPC health 共享探针使用；探针真实完成才写入 250ms 缓存，停机取消的探针不污染缓存（`internal/server/grpc_health.go:144-167`）。注意：Kratos HTTP 流在创建/设置上下文时使用 `context.WithoutCancel`，SSE handler 通过 `stream.Context()` 仍看不到该取消（见 TR-03）；gRPC 流若阻塞在系统调用中，也需依赖 Stop 超时后强制停止（`internal/server/stream.go:23-26`）。

### 1.3 统一响应、错误与语言

HTTP 统一响应由 `response.EncodeResponse` / `response.EncodeError` 编码为 `{code,status,meta,data}`：成功时 `meta` 读取 context carrier 中的 `request_id`/`trace_id`，错误时 `reason`/`message`/`metadata` 放入 `data`（`response.ErrorData`），`meta` 不接收错误字段，并过滤错误 metadata 中的同名/请求级 ID 键。`response.EncodeResponse` 对 `httpbody.HttpBody` 委托默认编码器，对 `Redirector` 先经 `validRedirect` 校验 typed nil、状态码（301/302/303/307/308）与 Location，合法才调用 `http.Redirect`，否则输出 500 统一错误信封（`response.go:54-70,235-260`）；`response.EncodeError` 同样只对合法 `Redirector` 输出 3xx，否则按普通错误编码（`response.go:80-100`）。客户端解码兼容优先读取 `data` 错误对象、`data` 为空时回退旧 `meta.reason/meta.message`（`response.go:330-350`）。

`errs.Error` 保留 Kratos 状态错误，`errs.Server()` 与 HTTP `encodeErrorWithLogger` 负责归一化；`errs.Error.GRPCStatus` 保留 gRPC code 并通过 `ErrorInfo` 携带 Reason/Metadata。`errs.Server()` 仅在 `RedirectSupported(ctx)`（无 transport 的测试兼容或 HTTP）时原样返回有效重定向，否则将重定向转换为 `UnsupportedRedirect()`（HTTP 501 / gRPC `Unimplemented`，Reason `REDIRECT_UNSUPPORTED`，消息不含 Location）（`errs.go:337-375`）；`i18n.TranslateError` 同样按 transport 分流（`i18n.go:170-180`）；`errs.IsRedirect` 拒绝 typed nil、非法状态码与非法 Location（`errs.go:380-402`）。i18n 只替换 Message，不改变 Code/Reason。HTTP 语言由 filter 从 `X-Language`/`Accept-Language` 写入 context 并设置 `Content-Language`/`Vary`（`i18n.go:193-207`），gRPC 由 `i18n.Language` 从 metadata 协商（`i18n.go:211-224`）。`i18n.Errors` 位于幂等缓存外层、`errs.Server` 外层（`middleware.go:130-149`），因此缓存保存归一化后的未翻译错误，回放时按当前请求语言重新翻译。

HTTP 绑定失败、404/405 等绕过 service middleware 的边界错误统一由 `encodeErrorWithLogger` 归一化、脱敏记录边界日志并按请求语言翻译后写入信封（`http.go:275-303`）；`httpRecoveryFilter` 仍直接调用 `response.EncodeError`（`http.go:243-265`，见 TR-08）。

流式接口不套统一 JSON 响应：`WatchTodos` 使用 Kratos SSE ServerStream（事件流），`SyncTodos` 使用 WebSocket ServerStream。`SyncTodos` 在 proto 中声明 `post + body` 以让 OpenAPI 生成器提取帧负载 schema，生成代码实际注册 `GET` 路由，`cmd/openapi-envelope` 再把 OpenAPI 方法改写为 `get` 并写入 `x-websocket` 扩展。`WatchTodos` 发送 `event: message` 的正常帧；出错时 Kratos 在流未开始时返回 `err`（由统一 ErrorEncoder 写信封），已开始后写 `event: error`，内容为 `kerrors.FromError(err)` 的序列化结果而非统一 `ErrorData`；WebSocket 升级后错误以 `\x1eerror:<err.Error()>` 控制帧写入并以 `CloseInternalServerErr` 关闭（Kratos `transport/http/stream.go:280-330`）。

### 1.4 幂等、健康与路由契约

中间件顺序中校验先于幂等、`errs.Server` 位于幂等内侧、`i18n.Errors` 位于幂等外侧（`middleware.go:130-149`）：校验失败不会进入幂等缓存；幂等缓存的是已归一化但未翻译的错误，回放时由外层按当前请求语言重新翻译（测试 `internal/server/transport_extra_test.go:732-799`）。默认幂等键仍包含 transport kind、operation、user_id、tenant_id 与 `Idempotency-Key`，不包含请求体；`Fingerprint` 仅在显式配置时启用（`idempotency.go:131-133,176-183,192-202`）。

健康检查 `health.Checker` 为 HTTP `/healthz`/`/readyz` 提供在途探针合并、调用方有界等待、无等待者时摘除并取消未完成探针以及 panic 恢复（`internal/pkg/health/health.go:74-155`）；`/readyz` 仅返回探针状态、不再返回原始 `Error` 文本（`health.go:183-214`）。gRPC health 适配器另有 singleflight、250ms Watch 缓存与 2s 独立探针上下文，并随 `ShutdownStreams` 取消共享探针（`internal/server/grpc_health.go:19-23,115-167`）；HTTP `/readyz` 无同等缓存且 `/healthz` 不感知停机状态。

路由注册顺序由 proto 方法声明顺序决定：当前 `CreateTodo/ListTodos/WatchTodos/SyncTodos` 均排在 `GetTodo` 的 `{id}` 路由之前（`api/todo/v1/todo_http.pb.go:68-77`），`PUT /v1/todos/update` 与 `DELETE /v1/todos/{id}` 方法不同，当前不存在静态路径被变量路径遮蔽；但顺序约束只存在于 `AGENTS.md` 的文字约定中，没有自动检查。`openapi-envelope` 根据 FileDescriptorSet 的流式标志后处理 OpenAPI（`cmd/openapi-envelope/main.go:191-225,244-452`），未校验 OpenAPI path/method 与实际生成路由是否一致，也未从 protovalidate/field_behavior 提取校验约束。

### 1.5 端点与治理作用域矩阵

| 请求形态 | HTTP filter | Kratos service middleware | 一元超时 | 鉴权/限流/幂等 | 统一信封 | 停机跟踪 |
|---|---|---|---|---|---|---|
| 一元业务 HTTP | 全部 | 完整链 | 有（可配置） | 全部启用 | 是 | 否 |
| HTTP SSE `WatchTodos` | 全部 | 实际走一元链（timeout 跳过） | 跳过 | auth/limit/validate 启用；幂等视 `methods` 可误启用 | 流前错误走信封；流内 `event: error` 为 Kratos Status JSON | 仅 filter 跟踪，handler 的 `stream.Context()` 看不到取消 |
| HTTP WS `SyncTodos` | 全部 | Upgrade 后才进入一元链（timeout 跳过） | 跳过 | 握手阶段未执行 | 升级前错误走信封（Upgrade 失败可能双写）；升级后控制帧/关闭 | 跟踪 + 关闭 hijacked conn；Detached ctx 不感知取消 |
| wsx WebSocket `/ws`（`srv.Handle`） | 全部（含安全头/敏感头清理/CORS） | 无 | 跳过 | 握手阶段不执行；认证在 101 后由 wsx AUTH 帧 + `auth.Verifier` 完成，无限流 | 仅 `ShutdownStreams` 后的 503 走信封；升级/控制帧由 wsx 处理 | 仅升级请求处理器生命周期；已建立连接由 `WSServer.Stop` 关闭 |
| HTTP 基础设施端点 | 全部（含 i18n/CORS/RequestID/recovery） | 无 | 无 | 无 | 否（panic 时被 filter 写成信封） | 否 |
| `file.HTTPHandler`（经 `srv.HandleFunc` 挂载） | 全部 | 无 | 无（服务级 `Timeout(0)`，handler 不设） | 无 | 上传成功/错误走信封，下载为二进制；错误不做 i18n/边界日志 | 否（不在 `streamingHTTPPaths`） |
| gRPC 一元业务 | 无 | 完整链（解码后才进入） | 有 | 全部启用 | 不适用 | 否 |
| gRPC 流式业务 | 无 | 自定义流链（无 timeout/idempotency）+ `auth.StreamServer` | 无 | auth/limit/validate（逐消息）启用，幂等无 | 不适用 | 是（ctx 可取消；阻塞系统调用需 Stop 超时） |
| gRPC health/reflection | 无 | 同一 gRPC 治理链 | Check/List/Watch 与 reflection 跳过 | auth 白名单；限流/校验/幂等豁免 | 不适用 | health Watch 跟踪 |
| HTTP 绑定失败 / gRPC 一元解码失败 | HTTP filter | 未进入 | 无 | 未执行 | HTTP 为 `CODEC` 信封 + 边界日志 + i18n；gRPC 为原始 `Internal` | 无 |

### 1.6 路由与错误身份对应

- HTTP 业务路径由 `api/todo/v1/todo_http.pb.go:68-77` 按 proto 声明顺序注册；静态路径在 `{id}` 之前，当前 `POST /v1/todos/create`、`GET /v1/todos/list`、`GET /v1/todos/watch`、`GET /v1/todos/sync` 均不被 `GET /v1/todos/{id}` 吃掉。风险在于顺序完全依赖方法声明顺序。
- REST 路由与 gRPC 共用 service，业务 Reason 来自 `api/todo/v1/error_reason.proto:10-15` 枚举字符串；中间件 Reason（鉴权、校验、幂等、限流、解包、404/405、停机、panic）以及文件处理器 Reason（`INVALID_MULTIPART`、`FILE_REQUIRED`、`FILE_NOT_FOUND`、`FILE_TOO_LARGE` 等）不在该枚举中。
- `errs.Normalize` 对 gRPC status 使用 `errdetails.ErrorInfo` 的 Reason/Metadata，否则由 gRPC code 生成 `snakeUpper`（如 `DEADLINE_EXCEEDED`、`UNKNOWN`）；HTTP 侧统一由 `encodeErrorWithLogger` 归一化后进入 `response.EncodeError`。`errs.Server` 与 `i18n.TranslateError` 仅对 HTTP（或无 transport 兼容场景）的有效 `Redirector` 原样放行，HTTP 链路由 `encodeErrorWithLogger`/`response.EncodeError` 校验后输出 3xx；gRPC 等非 HTTP transport 会转为稳定 `REDIRECT_UNSUPPORTED`，不再暴露原始重定向文本（见 TR-14）。
- OpenAPI 的 `response.Envelope` / `response.Error` 由 `cmd/openapi-envelope/main.go:433-446,480-580` 注入，一元响应包装在 `allOf` 中；流式响应改写为 SSE/WS 形式。错误 `data` 已改为 `reason/message/metadata`，但运行时错误码/Reason 与流式错误 payload 仍未建模，且只改写文档、不改变运行时编码器。

### 1.7 现有测试覆盖与缺口

已有测试覆盖：服务端中间件构造与 timeout 跳过、共享幂等 Store、HTTP `/readyz`、绑定错误信封、filter recovery、流拦截器与停机拒绝/逐消息校验、错误本地化、gRPC health/reflection 治理豁免与 auth 白名单、幂等校验顺序与跨语言重放、边界错误日志（`internal/server/transport_extra_test.go`）、HTTP 重定向 handler（`internal/server/redirect_test.go:45-82`）、重定向校验与 gRPC 隔离（`internal/pkg/redirect/redirect_test.go:95-181`、`internal/pkg/errs/redirect_test.go:64-133`、`internal/pkg/i18n/i18n_test.go:366-390`）、response 对非法 Redirector 的拒绝（`internal/pkg/response/response_test.go:473-540`）、stop tracker/stream filter 与 hijacked 关闭（`shutdown_extra_test.go:38-285`）、gRPC health 单飞/缓存/超时/停机、404/405 信封、OpenAPI schema 结构、文件 HTTP 处理器（`internal/pkg/file/http_test.go`）、`file.HTTPHandler` 经 Kratos 服务 Filter 挂载测试（`internal/server/file_http_test.go:79-263`，覆盖 Filter、信封、Range/HEAD/404/413 与 CORS 预检）以及集成 HTTP/gRPC 与生成流客户端/本地化（`test/integration/*.go`）、wsx `/ws` 单元与端到端用例（`internal/server/ws_test.go`、`internal/server/ws_edge_test.go`、`test/integration/ws_test.go`，覆盖禁用/自定义路径/Origin、真实客户端 AUTH 接受与拒绝、`ShutdownStreams` 后 503、`WSServer.Stop` 关闭活跃连接与生命周期幂等）。

可核对缺口：没有启用 `auth.enabled` / 低限流时的畸形请求或 WebSocket 握手测试；没有长驻 SSE 的停机取消测试；没有流式错误 payload/控制帧契约测试（也未验证内部 cause 是否泄露）；没有 `file.HTTPHandler` 挂载后的鉴权/限流/超时/i18n 翻译与并发测试；没有 405 `Allow`、406/415 内容协商测试；没有 `idempotency.required=true` 下真实 gRPC health 端到端测试；没有 OpenAPI 与运行时路由表/校验约束双向校验；没有开启 io 的请求语言交叉的幂等重放集成测试。

## 2. 问题清单

### 汇总

| ID | 状态 | 严重度 | 主题 | 主要后果 |
|---|---|---|---|---|
| TR-01 | 部分修复 | 高 | HTTP 绑定与 gRPC 解码发生在治理中间件之前 | 未认证/未限流/无追踪指标、错误形态不一致 |
| TR-02 | 未修复 | 高 | WebSocket 在鉴权/限流前已完成 Upgrade | 认证/限流失败返回 101 + 控制帧而非 HTTP 错误 |
| TR-03 | 未修复 | 高 | HTTP 流式上下文被 Kratos `WithoutCancel` 剥离 | `ShutdownStreams` 取消不到 SSE handler，停机等满 15s |
| TR-04 | 部分修复 | 中 | SSE/WebSocket 错误与 OpenAPI/文档契约不一致 | 流前/流内/WS 错误三种格式，WS 控制帧可能带内部 cause |
| TR-05 | 未修复 | 中 | HTTP 流与 gRPC 流 middleware 集合不同且靠硬编码 | 幂等可误包流、新流遗漏停机跟踪、流式管理不对称 |
| TR-06 | 部分修复 | 中 | 幂等缓存在 i18n 翻译与校验之后 | 缓存错误跨语言串味、校验错误被缓存、跨传输不共享 |
| TR-07 | 未修复 | 中 | Reason 分散、i18n 目录缺项且与框架 reason 不一致 | 稳定 Reason/本地化契约不可靠，panic reason 随位置变化 |
| TR-08 | 部分修复 | 中 | HTTP filter recovery 与 middleware recovery 语义分叉 | 同类 panic 输出不同 Reason/语言，infra 端点也被包信封 |
| TR-09 | 已修复 | 中 | gRPC health/reflection 只有超时豁免 | `idempotency.required` 或低限流会破坏健康/反射 |
| TR-10 | 部分修复 | 中 | OpenAPI 与运行时/校验契约漂移 | proto 声明 POST 实际 GET，OpenAPI 缺约束与流式错误模型 |
| TR-11 | 未修复 | 低 | CORS 预检/拒绝绕过 Request-ID 与统一信封 | 预检无请求 ID，403 无 JSON 契约 |
| TR-12 | 部分修复 | 低 | `/readyz` 暴露原始探针错误，HTTP/gRPC 探针语义不同 | 未认证依赖信息暴露，探针行为不一致 |
| TR-13 | 未修复 | 低 | gRPC 流式回复头（X-Request-ID）写入晚于首个 SendMsg | 长连接流客户端拿不到请求元数据头 |
| TR-14 | 已修复（新增，保留回归） | 中 | Redirector 在 gRPC/共享 RPC 上被放行且未拦截 | 已按 transport 分流为 `REDIRECT_UNSUPPORTED` 并拒绝非法 tuple/typed nil |
| TR-15 | 未修复（新增） | 中 | `file.HTTPHandler` 绕过一元治理链与 i18n/观测/大小超时约束 | 未认证上传下载、无超时/限流/幂等、错误不本地化、请求体可无界 |
| TR-16 | 未修复（新增） | 低 | HTTP 405/406/415 边界缺失 | 405 无 `Allow`，Accept/Content-Type 不协商，状态与 OpenAPI 漂移 |

### TR-01 请求绑定/解码位于治理中间件之前（高）

- 当前状态：**部分修复**。
- 证据：
  - 已改进：HTTP filter 链增加 `i18n.HTTPFilter`（`internal/server/http.go:61-70`），`encodeErrorWithLogger` 对绑定、404/405 等边界错误做归一化、脱敏日志（仅 code/reason/method/path/request_id/trace_id）并按请求语言翻译（`http.go:275-303`；测试 `internal/server/transport_extra_test.go:231-255,545-574,800-850`）。`response.EncodeError` 的错误字段也已迁入 `data`。
  - 未修复：HTTP 生成 handler 仍先执行 `ctx.Bind` / `BindQuery` / `BindVars`，再 `http.SetOperation` 与 `ctx.Middleware`（`api/todo/v1/todo_http.pb.go:102-121,124-141,143-158,160-174,176-196,198-218,220-240`）。绑定失败时路由直接调用 `r.srv.ene(res, req, err)`（Kratos `transport/http/router.go:46-51`），不会进入 `auth`、`rate_limit`、`idempotency`、`tracing`、`metrics`、慢日志；`http.SetOperation` 也未执行，因此该请求没有业务 operation 指标/追踪标签。
  - gRPC 生成的一元 handler 仍先 `dec(in)`，再调用 interceptor（`api/todo/v1/todo_grpc.pb.go:262-277,280-295,316-367`）；grpc-go 在 `server.go:1404` 以 `codes.Internal` + 原始解包错误文本返回解码失败，同样绕过所有 Kratos unary 中间件和 `errs.Normalize`。流式 gRPC 因自定义流拦截器先于 `RecvMsg` 安装，不受此路径影响。
  - 现有测试（`test/integration/features_test.go:67-130`、`internal/server/transport_extra_test.go:231-255`）只验证绑定错误会被编码为 `400 CODEC` 信封与本地化/日志，没有覆盖鉴权/限流是否执行。
- 影响：未认证请求仍可通过畸形 JSON/query 触达解析逻辑并绕过限流与审计；畸形请求在 HTTP 上返回 `400 CODEC` 信封（有边界日志但现在仍无 trace/access log/metrics），在 gRPC 上返回带解包细节的 `Internal`（且不经过 i18n/errs 归一化），同一“请求体不可解析”在两个传输上状态码与信息含量均不同，也违反“鉴权/限流先于业务处理”的边界期望。
- 建议：将认证、限流、metrics/tracing 至少提前到 HTTP filter 层或路由级 filter（在 `Bind` 之前）；gRPC 若受生成 handler 顺序限制无法在解码前认证，应使用自定义 codec/服务端统计或网关兜底，把解包错误映射为 `INVALID_ARGUMENT` 并禁止暴露原始解包文本，同时在文档与测试中明确该边界。

### TR-02 WebSocket 在鉴权/限流中间件之前完成 Upgrade（高）

- 当前状态：**未修复**。
- 证据：`_TodoService_SyncTodos0_HTTP_Handler` 仍先调用 `http.NewWebSocketServerStream(ctx)`（`api/todo/v1/todo_http.pb.go:160-165`），该函数内部立即执行 `upgrader.Upgrade`（Kratos `transport/http/stream.go:106-125`），之后才设置 operation 并调用 `ctx.Middleware`（`todo_http.pb.go:166-171`）。因此 `auth.Server`、`ratelimit`、`idempotency` 等一元中间件都在 101 之后才运行；`stream.Close(err)` 对已升级连接写入 `\x1eerror:` 控制帧与关闭帧并返回 `nil`（Kratos `transport/http/stream.go:291-305`）。i18n 中间件顺序调整与治理豁免均未改变 Upgrade 时序。
- 影响：启用 `auth.enabled` 后未认证 WebSocket 客户端收到 `101 Switching Protocols` 再被关闭，而不是 HTTP 401 JSON 信封；限流无法拒绝握手；若 `idempotency.methods` 包含 GET 或 operation 前缀，幂等中间件会包住整个流。非 WebSocket 请求触发 `Upgrader.Upgrade` 失败时，gorilla 已先写出 400 文本，生成 handler 又返回错误交给统一 ErrorEncoder，存在双重写响应/状态与 envelope 混合的风险。OpenAPI 中 `/v1/todos/sync` 的 `default` 错误响应也因此只覆盖升级前失败。
- 建议：把认证、限流、幂等判定放到 `NewWebSocketServerStream` 之前的 HTTP filter/路由级 preflight；或在模板侧生成自定义 WS handler，先完成治理再升级。明确“升级前失败返回 HTTP 错误信封、升级后失败返回何种关闭码/控制帧”的契约，并为启用认证/限流的握手失败补集成测试。
- 同类边界（wsx 模板路由）：模板新增的 wsx `/ws` 路由经 `srv.Handle` 注册（`internal/server/http.go:115-118`、`internal/server/ws.go:116-121`），完全不经过一元 service middleware；认证在 101 后由 wsx AUTH 帧回调执行，握手阶段同样缺少限流/来源保护，需在前置网关或 wsx 回调中补充（详见 `docs/wsx.md` 与 `docs/design/security.md` SEC-20）。

### TR-03 HTTP 流式上下文被 `WithoutCancel` 剥离，停机取消不可达（高）

- 当前状态：**未修复**。
- 证据：`streamLifecycleFilter` 将 `trackStream` 派生出的可取消 ctx 交给 router（`internal/server/http.go:169-188`）。但 Kratos 生成的 `WatchTodos`/`SyncTodos` 创建 SSE/WS stream 时会调用 `detachStreamContext(ctx)`（`context.WithoutCancel`），`stream.SetContext(ctx)` 也再次剥离 deadline/cancel（Kratos `transport/http/stream.go:93-104,127-146`）；生成代码在中间件内再次 `stream.SetContext(ctx)`（`api/todo/v1/todo_http.pb.go:152,168`）。业务 handler 使用 `stream.Context()`（`internal/service/todo.go:193,226,241,258`）拿到的正是不带 `Done/Err` 的上下文。HTTP filter 对被取消的 ctx 只对 hijacked 连接执行 `closeHijacked`（`http.go:182-184,232-240`），SSE 响应未被 hijack。
  - 新测试 `TestStreamLifecycleFilter`（`shutdown_extra_test.go:108-251`）验证的是 filter 包裹的裸 handler ctx 取消与 hijacked 连接关闭，未经过生成的 Kratos SSE stream，因此未覆盖该剥离路径。
- 影响：`BeforeStop` 调用 `ShutdownStreams` 时，SSE handler（以及 WebSocket handler 在两次 Recv 之间的数据库调用）看不到取消信号；SSE 长流只能等 Kratos HTTP `Shutdown` 超时 15s 后强制 `Close`，与 `cmd/kratos-wsx-layout/main.go:57`、`docs/configuration.md:184`“主动取消活跃的 SSE/WebSocket/gRPC 流”的承诺不完全相符（WebSocket 连接可被 `closeHijacked` 中断阻塞读，但 detached ctx 仍不会通知业务逻辑）。gRPC 流因自定义拦截器保持原始 ctx 并逐次检查取消，HTTP/gRPC 停机语义因此分裂。
- 建议：不要依赖 `stream.Context()` 作为取消源；在模板可控的流式包装层或 filter 中向请求注入可由停机取消的 response writer/连接关闭逻辑（SSE 需要能主动关闭连接或让写操作返回错误），或改为模板自有流式 handler 保留可取消 ctx。至少修正文档承诺，并增加长驻 SSE 在停机时被及时取消的集成测试。

### TR-04 SSE/WebSocket 错误契约与 OpenAPI/文档不一致（中）

- 当前状态：**部分修复**。
- 证据：
  - 已改进：OpenAPI 已把错误 schema 改为 `data` 载荷（`openapi.yaml:410-447`、`cmd/openapi-envelope/main.go:433-446,508-580`），并为 SSE 声明 `text/event-stream` 与“流内错误以 SSE error 事件发送”、为 WebSocket 声明 `101` 与 `x-websocket` 帧 schema（`openapi.yaml:130-143,221-232`；`cmd/openapi-envelope/main.go:311-405`；测试 `internal/server/openapi_test.go:25-146`）。
  - 未修复：SSE 已开始发送后出错时仍执行 `sendSSE("error", kerrors.FromError(err))`（Kratos `transport/http/stream.go:280-290`），输出的是 Kratos `Status` 顶层 JSON（`code/reason/message/metadata`），既不是统一 `ErrorData` 也没有 `meta.request_id`，OpenAPI 未给 `event: error` 定义 schema。正常事件名是 `message`。
  - WebSocket 已升级后的错误仍由 Kratos 写入 `\x1eerror:<err.Error()>` 文本控制帧并以 `CloseInternalServerErr` 关闭（`transport/http/stream.go:32-35,291-302`）。`*errs.Error.Error()` 复用 Kratos `Error.Error()`，会包含 `cause = %v`（Kratos `errors/errors.go:29-31`），而 `errs.Normalize`/`i18n.WithMessage` 会保留 cause（`internal/pkg/errs/errs.go:222-240,329-342`），因此业务错误（例如包装了数据库错误的 `TODO_INTERNAL_ERROR`）在 WebSocket 控制帧中可能把内部 cause 文本暴露给客户端，格式也仍是原始错误字符串。OpenAPI 只描述 `application/protojson` 帧负载与 `101`（`openapi.yaml:130-143`），未描述控制帧、关闭码和错误负载。
  - `docs/configuration.md:347-352` 仍以“流式接口不经过该封装”概述流式接口，而 pre-start 错误（Watch 参数错误、鉴权/限流失败）实际返回 JSON 信封；OpenAPI 每个流式操作的 `default` 又声称返回统一 `response.Error`，与已升级后的错误路径不一致。
- 影响：客户端/BFF 必须针对“流前 JSON 信封、SSE `event: error` Kratos Status JSON、WS 文本控制帧 + close”三套格式分别解析；生成客户端与手写客户端行为不同，错误 Reason/Message/Metadata 在流内也失去统一字段约束；WebSocket 控制帧还可能导致内部错误 cause 泄露。
- 建议：固化流式错误契约：升级/首个事件前使用现有 JSON 信封并列出可出现的状态码；流内错误定义结构化 `ErrorData`（reason/message/metadata，必要时附带 request_id），在 OpenAPI 中为 `event: error` 和 `x-websocket` 增加错误 schema、控制帧/关闭码说明；控制帧只序列化已归一化/已本地化的安全字段，禁止输出 `err.Error()` 的 cause；同步修正文档表述并增加契约测试。

### TR-05 HTTP 流与 gRPC 流 middleware 集合不一致，且流路径/操作靠多份硬编码（中）

- 当前状态：**未修复**。
- 证据：
  - HTTP 生成代码对 `watch`/`sync` 仍调用 `ctx.Middleware`（`api/todo/v1/todo_http.pb.go:143-175`），因此走 `unaryMiddlewares`：超时按 `streamingHTTPOperations` 动态跳过，但 `idempotency` 仍启用（`middleware.go:130-149`）；当 `idempotency.methods` 配置为 `"GET"` 或匹配流 operation 前缀时，`shouldProtect` 会保护流请求（`internal/server/middleware.go:136-147`、`internal/pkg/idempotency/idempotency.go:204-223`），`Store.Do` 会等待/缓存整个流的返回值。
  - gRPC 流使用 `streamMiddlewares`，显式传入 empty options，不含 timeout 与 idempotency（`middleware.go:67-75`、`stream.go:27-57`）；`docs/packages/idempotency.md:276-278` 却概括为“流式 RPC 与 WebSocket/SSE 不适用”，与 HTTP 流的实际链路不符。
  - `streamingHTTPPaths` 仍是独立于 proto 的手写 map `{"/v1/todos/watch","/v1/todos/sync"}`（`http.go:141-144`），用于停机 tracking/503；`streamingHTTPOperations` 则从 `ServiceDesc.Streams` 推导（`middleware.go:154-160`）。新增或改名流式 RPC 时前者容易漏改；filter 直接比较 `r.URL.Path`，`/v1/todos/watch/` 在 mux `StrictSlash` 重定向前不会命中跟踪。
  - gRPC 流在停机后拒绝新流时直接返回 `status.Error(codes.Unavailable, "server is shutting down")`（`stream.go:45-50`），没有 Reason/ErrorInfo/本地化；HTTP 新流返回统一信封 `SHUTTING_DOWN`（`http.go:178-181`）。
- 影响：同一份配置在 HTTP 流上可能错误触发幂等，gRPC 流不触发；新增流式方法可能缺少停机保护或 503 语义；跨传输的流式治理、超时、停机错误契约不可预测。
- 建议：抽取显式的流式 middleware 集合（明确排除 idempotency，超时按流跳过），不要复用一元链再打补丁；流路径与 operation 从单一生成元数据/路由注册表派生（或在路由注册时包裹生命周期 filter）；统一停机拒绝错误的 Reason/状态契约，并补充 `methods=["GET"]`、新流注册与尾斜杠路径的测试。

### TR-06 幂等缓存在翻译与校验之后导致语言串味和错误固化（中）

- 当前状态：**部分修复**。
- 证据：
  - 已修复：中间件顺序已调整为 `i18n.Errors → validate.Validator → idempotency → errs.Server`（`internal/server/middleware.go:130-149`）。校验失败在进入幂等之前返回，不会写入缓存；`i18n.Errors` 位于幂等外层，`Store.Do` 缓存的是 `errs.Server` 归一化后的未翻译错误，回放时按当前请求语言重新翻译；`Store.Do` 仍会对 context 取消/超时结果删除缓存（`internal/pkg/idempotency/idempotency.go:55-104`）。测试 `TestIdempotencyValidationAndLocalization`（`internal/server/transport_extra_test.go:732-799`）覆盖了校验失败不缓存、同一键修正请求可执行以及中文/英文错误回放分别本地化。
  - 未修复：默认键仍包含 `kind=`（`idempotency.go:192-202`），`providers.go:148-151` 为 HTTP/gRPC 共享同一个 Store 实例，但同一逻辑写请求从 HTTP 重试到 gRPC 不会命中同一键；默认键仍不包含请求体，`Fingerprint` 需显式配置（`idempotency.go:131-133,176-183`），同 key 不同 payload 仍会静默重放首个成功结果。
- 影响：i18n 与校验错误固化问题已消除；但共享 Store 的跨传输一致性预期与实际仍不符，请求体不同但 key 相同的客户端错误仍不会得到冲突提示。
- 建议：保持当前中间件顺序并补充集成回归；明确跨传输键命名空间策略（若共享则去掉 kind，或改名为“按传输隔离”并修正注释/文档）；如需默认防重放错配，考虑对写接口自动生成请求指纹，对 key 复用但指纹不同返回 409/422。

### TR-07 Reason 字典分散、i18n 目录与框架 Reason 漂移（中）

- 当前状态：**未修复**。
- 证据：
  - Reason 字符串分布在多处：`api/todo/v1/error_reason.proto:10-16` 已覆盖 Todo（含新增 `TODO_CONFLICT`/`TODO_UNAVAILABLE`）；鉴权在 `internal/pkg/auth/auth.go:281-305` 写死 `UNAUTHORIZED`、`AUTH_VERIFIER_UNAVAILABLE`；幂等在 `internal/pkg/idempotency/idempotency.go:82,154` 写死 `IDEMPOTENCY_PANIC`、`IDEMPOTENCY_KEY_REQUIRED`；HTTP 兜底在 `internal/server/http.go:104-109,179` 写死 `NOT_FOUND`、`METHOD_NOT_ALLOWED`、`SHUTTING_DOWN`；文件处理器在 `internal/pkg/file/http.go` 写死 `INVALID_MULTIPART`、`FILE_REQUIRED`、`FILE_KEY_REQUIRED`、`FILE_*`、`RANGE_NOT_SUPPORTED` 等；`errs.UnknownReason` 为 `INTERNAL_ERROR`（`errs.go:20`），重定向新增 `REDIRECT_UNSUPPORTED`。框架还产生 `CODEC`（绑定，Kratos `transport/http/codec.go:74-92`）、`VALIDATOR`（校验，Kratos `middleware/validate/validate.go`）、`RATELIMIT`（Kratos `middleware/ratelimit/ratelimit.go:12`）、`UNKNOWN`（Kratos recovery，`middleware/recovery/recovery.go:17`）。
  - 内嵌目录漂移：`internal/pkg/i18n/locales/en.json` 与 `zh-CN.json` 已补 `VALIDATOR`、`TODO_CONFLICT`、`TODO_UNAVAILABLE`，并有 `internal/pkg/i18n/catalog_test.go:9-39` 校验 en/zh key 集合与 `ErrorReason` 枚举一致；但两种语言仍缺 `RATELIMIT`、`CODEC`、`UNKNOWN`、`IDEMPOTENCY_KEY_REQUIRED`、`IDEMPOTENCY_PANIC`、`DEADLINE_EXCEEDED`、`REDIRECT_UNSUPPORTED` 及 TR-15 的 `FILE_*`/`INVALID_MULTIPART`/`RANGE_NOT_SUPPORTED` 等；目录里是 `TOO_MANY_REQUESTS`，而实际限流 Reason 是 `RATELIMIT`。`errs.Normalize` 会把超时映射为 `DEADLINE_EXCEEDED` 且隐藏消息为 `internal server error`，中文请求也会回退英文。
  - panic 位置仍导致 Reason 不同：filter recovery 用 `errs.InternalServer(errs.UnknownReason, errs.UnknownMessage)`（`http.go:259`，Reason `INTERNAL_ERROR`），中间件 recovery 用 Kratos `ErrUnknownRequest`（Reason `UNKNOWN`）；目录有 `INTERNAL_ERROR` 但没有 `UNKNOWN`。
- 影响：客户端无法从 OpenAPI/error_reason 枚举中获得完整稳定 Reason 集合；同一错误类别在不同传输/阶段出现不同 Reason；本地化对限流、校验、解包、超时、文件错误、部分 panic 仍失效，`message` 回退为英文原始文本。
- 建议：建立跨包共享的 Reason 常量/注册表并让 API proto 枚举与中间件/文件处理器引用同一来源；为框架错误建立集中映射层（ratelimit→`TOO_MANY_REQUESTS` 或统一常量、binding→`CODEC`、validate→`VALIDATOR`、recovery→`INTERNAL_ERROR`）；对 en/zh 目录做键集合一致性测试，确保每个可达 Reason 都有翻译或明确回退策略。

### TR-08 HTTP filter recovery 与 middleware recovery 语义分叉（中）

- 当前状态：**部分修复**。
- 证据：`httpRecoveryFilter` 捕获 panic 后记录 `panic`/`stack` 与 `request_id`/`trace_id`（`internal/server/http.go:249-258`），但仍直接调用 `response.EncodeError(w, r, errs.InternalServer(errs.UnknownReason, errs.UnknownMessage))`（`http.go:259`），没有经过 `errs.Normalize` 与 `i18n.TranslateError`，中文请求的 panic 消息不会本地化。handler 内 panic 由 Kratos `recovery.Recovery` 捕获并返回 `ErrUnknownRequest`（reason `UNKNOWN`，message `unknown request error`），随后走 `encodeErrorWithLogger` 归一化与翻译（`middleware.go:89-90`、`http.go:262-289`；Kratos `middleware/recovery/recovery.go:17`）。此外 `httpRecoveryFilter` 包裹 router，基础设施路由（`/healthz`、`/docs` 等）发生 panic 时也会被写成 JSON 信封。`http.go:62-65` 注释仍称 recovery 拿不到 RequestID 写入的 `request_id`，但 `consts.WithContext` 的共享 carrier（`internal/pkg/consts/consts.go:58-120`）使该值实际可见，`TestHTTPRecoveryCoversSecurityFiltersAndRouter`（`transport_extra_test.go:504-544`）也验证了 CORS 与 `X-Request-ID` 头。
- 影响：同类 panic 在 handler 与 filter/router/infra 路径上得到不同 Reason（`UNKNOWN` vs `INTERNAL_ERROR`）、不同本地化结果和不同响应格式约定；排查时无法按单一 500 契约处理。另外 `response.EncodeError` 不负责归一化，直接调用方一旦传入原始错误会通过 `kerrors.FromError` 把 `err.Error()` 写入 message。
- 建议：统一 recovery 实现（例如自定义 Kratos recovery handler 返回 `errs.InternalServer(UnknownReason, UnknownMessage)`，filter recovery 复用 `encodeErrorWithLogger`/翻译），保证经过一致归一化与翻译；明确 infra 路由 panic 的输出格式并更新注释与测试。

### TR-09 gRPC health/reflection 与业务共用限流/鉴权/幂等，仅超时被豁免（中）

- 当前状态：**已修复**。
- 当前证据：`buildServerMiddlewares` 对限流、校验、幂等中间件统一包上 `withoutGovernanceExempt`（`internal/server/middleware.go:119,134,141`）；`grpcGovernanceOperations` 列出 `/grpc.health.v1.Health/{Check,List,Watch}` 与 reflection v1/v1alpha 的 `ServerReflectionInfo`（`middleware.go:164-170`），`isGovernanceExemptOperation`/`withoutGovernanceExempt` 在命中时直接透传（`middleware.go:172-195`）。`shouldSkipUnaryTimeout` 复用同一名单跳过业务超时（`middleware.go:212-225`）。认证仍沿用配置白名单 `configs/config.yaml:100-110`（`auth.Server`/`auth.StreamServer` 经 `isWhitelisted` 匹配）。Kratos 默认注册 reflection（`grpc.go:68` 未禁用），自定义 health 在 `grpc.go:70` 注册，Watch 流也走 `trackStream`/`grpcGovernanceOperations`。
- 验证：`TestUnaryGovernanceExemptOperations`（`transport_extra_test.go:577-660`）在低限流 + `idempotency.required=true` 下验证 5 个 health/reflection 一元操作仍透传、无 deadline、不要求幂等键且跳过校验，业务操作仍受限流/幂等/校验；`TestUnaryAuthWhitelistForGovernanceOperations`（`661-700`）验证白名单认证；`TestStreamGovernanceExemptReflection`（`701-731`）验证流式 reflection 豁免限流。
- 建议：保持这些回归测试；新增 health/reflection 服务或变更路径时同步名单（可考虑后续与 reflection/health 元数据联动，减少手工维护）。

### TR-10 OpenAPI 与运行时/校验契约漂移（中）

- 当前状态：**部分修复**。
- 证据：
  - 已改进：错误响应 schema 已从 `meta` 迁至 `data`（`openapi.yaml:410-447`、`cmd/openapi-envelope/main.go:433-446,508-580`）；流式操作已在 OpenAPI 中区分 SSE `text/event-stream` 与 WebSocket `101` + `x-websocket`（`openapi.yaml:130-143,221-232`），`openapi_test.go:25-146` 校验了 envelope/流式结构。
  - 未修复：`api/todo/v1/todo.proto:59-64` 仍将 `SyncTodos` 的 HTTP rule 写成 `post`，生成代码实际注册 `GET /v1/todos/sync`（`api/todo/v1/todo_http.pb.go:73`），`cmd/openapi-envelope/main.go:270-276` 再把 OpenAPI 的 method 从 post 改写为 get；proto 注释说明了原因，但读取 proto annotation 的标准 grpc-gateway/Kratos HTTP 客户端或网关转码仍会按 POST 调用而失败。
  - OpenAPI schema 仍未携带 protovalidate/field_behavior 约束：`openapi.yaml:323-352` 中 `Todo.title` 没有 `maxLength: 200`、`content` 没有 `maxLength: 4000`、`status` 仅标 `format: enum` 而没有枚举值；路径 `id`（`openapi.yaml:242-247,275-280`）没有 `uuid` 约束。运行时这些约束由 `validateRequest`/protovalidate 拒绝（`middleware.go:247-256`）。
  - 错误响应仍统一使用 `default`（`openapi.yaml:39-44,106-111,132-137,227-232`、`cmd/openapi-envelope/main.go:433-442`），未按状态码或 Reason 建模，也没有覆盖流式错误 payload；流式操作虽不被 envelope 包裹，仍声称 `default` 为 `response.Error`，与 TR-04 的实际错误格式冲突。
- 影响：契约消费者按 proto 注解或 OpenAPI 生成代码时得到与实际端口不一致的方法和校验预期；服务端保留字段/长度限制对客户端不可见，只能靠运行时 400；OpenAPI 无法用于生成可靠的错误分支或流式错误处理代码。
- 建议：为双向流约定显式的 proto/生成器 option 或文档化的模板规则，避免 proto 写 POST、运行时 GET；从 protovalidate/field_behavior 注解生成 OpenAPI 约束并补齐 enum 值；在 CI 增加运行时路由表与 OpenAPI path/method 的一致性检查，并为流式错误和非 200 状态补 schema/响应说明（生成器启发式脆弱性不在此重复，见 maintainability 审查）。

### TR-11 CORS 预检/拒绝绕过 Request-ID 与统一信封（低）

- 当前状态：**未修复**。
- 证据：filter 顺序中 CORS（`http.go:71-81`）仍位于 RequestID（`82-84`）与 ClientIP（`85-88`）之前；CORS 预检直接在过滤器中 `WriteHeader(403)` 或 `WriteHeader(204)` 返回空 body（`internal/pkg/security/security.go:181-207`），既不生成 `X-Request-ID`/`ClientIP`，也不经过统一错误信封；`i18n.HTTPFilter` 在 CORS 之外会先写入 `Content-Language`/`Vary`，403 响应携带语言头却仍是空 body。filter 链包裹 router，因此基础设施端点也会被 CORS/RequestID/i18n/recovery 处理（测试 `internal/server/http_extra_test.go:22-103` 与 `test/integration/features_test.go:13-65` 验证 `/healthz` 上有 CORS 与 X-Request-ID）。
- 影响：跨域预检/拒绝请求在日志与链路追踪中缺少请求 ID，客户端无法按统一 JSON 错误结构解析 403；文档“基础设施端点不经过 Kratos 服务中间件”容易被误读为完全绕过 filter，实际仍受 filter 影响（尤其 recovery 会把 infra panic 包成信封）。
- 建议：把 RequestID/ClientIP 调整到 CORS 之前或由 CORS 拒绝分支补齐统一响应与请求 ID；在文档中明确“service middleware 之外仍经过 HTTP filter 层”，并决定基础设施端点是否统一输出信封。

### TR-12 `/readyz` 暴露原始探针错误，HTTP 与 gRPC 健康语义不一致（低）

- 当前状态：**部分修复**。
- 证据：`health.Checker` 内部仍把探针错误写入 `Result.Error` 并供内部/日志使用（`internal/pkg/health/health.go:157-169`），但 `HTTPHandler(false)` 构造对外 `checks` 时只复制 `Status`，不再返回 `Error` 文本（`health.go:183-214`），未认证访问者不再能看到 DB/Redis 原始错误。gRPC health 仍只映射 `Serving/NotServing`，且 `Check/List` 用 singleflight、`Watch` 复用 250ms 缓存与独立 2s 探针上下文（`internal/server/grpc_health.go:19-27,101-167`）；HTTP `/readyz` 使用 `Checker` 的在途合并与有界等待（`health.go:74-155`）但没有同等缓存，`/healthz` 仍恒 200、不感知 `shuttingDown`。
- 影响：敏感依赖错误泄露已消除；HTTP 与 gRPC 探针在延迟、缓存、停机返回语义上仍不一致，K8s/Gateway 混用不同探针协议时行为不同；停机过程中 `/readyz` 仍可能返回 200。
- 建议：保留对外隐藏错误文本的测试；明确并文档化 HTTP 与 gRPC 探针的缓存/超时/停机语义，必要时在 `shuttingDown` 期间让 readiness 返回 503，并让 HTTP/gRPC 探针缓存策略对齐。

### TR-13 gRPC 流式回复头（X-Request-ID 等）写入晚于首个 SendMsg（低）

- 当前状态：**未修复**。
- 证据：`security.RequestIDMiddleware` 把 ID 写入 `tr.ReplyHeader()`（`internal/pkg/security/security.go:417-436`）；Kratos 的 gRPC 流拦截器在 `handler` 返回后才调用 `grpc.SetHeader(ctx, replyHeader)`（Kratos `transport/grpc/interceptor.go:97-100`），而长连接的 `SendMsg` 已在 handler 执行期间发送了初始 metadata；`grpc.SetHeader` 的返回值被忽略。自定义 `streamServerInterceptor`（`internal/server/stream.go:42-57`）未在进入服务前发送 header。HTTP filter 中的 RequestID 在进入流之前已写响应头，因此 HTTP SSE 头存在而 gRPC 流不可靠。
- 影响：gRPC 流式调用方通常看不到 `X-Request-ID` 响应头，日志/追踪关联只能依赖 request metadata 或应用层字段；依赖响应头做审计的网关在流式路径上失效。
- 建议：在自定义流拦截器进入服务前通过 `stream.SetHeader`/`grpc.SendHeader` 发送请求元数据头，或调整 Kratos 拦截器注入顺序；增加带 header 校验的 gRPC 流集成测试。

### TR-14 Redirector 与 errs/i18n 协作及 gRPC 误用风险（中，新增）

- 当前状态：**已修复（新增，TR-14，保留回归）**。
- 已修复内容：
  - `errs.RedirectSupported(ctx)` 按 transport kind 判断：无 transport（测试兼容）或 HTTP 保留重定向；gRPC 等非 HTTP transport 由 `errs.Server()` 与 `i18n.TranslateError` 转换为 `errs.UnsupportedRedirect()`（HTTP 501、gRPC `Unimplemented`，Reason `REDIRECT_UNSUPPORTED`，消息固定且不包含原始 Location）（`internal/pkg/errs/errs.go:337-375`、`internal/pkg/i18n/i18n.go:170-180`）。
  - `redirect.ValidateLocation` 拒绝空/控制字符/非法 URL/scheme-relative 与非法 scheme，`redirect.Error.Valid()` 校验非 nil、Location 与状态码（`internal/pkg/redirect/redirect.go:55-77,124-136`）；`errs.IsRedirect` 排除 typed nil、非法 Location 与非法状态码（`errs.go:380-402`）；`response.validRedirect` 在 `EncodeResponse`/`EncodeError` 中同样校验，非法 Redirector 输出 500 信封而非调用 `http.Redirect`（`internal/pkg/response/response.go:235-260`）。
  - 测试：`TestServerRedirectTransport` 验证 HTTP 保留与 gRPC 501/`Unimplemented` 且不泄露路径（`internal/pkg/errs/redirect_test.go:93-133`），`TestTranslateErrorRedirectTransport` 验证 i18n gRPC 转换（`internal/pkg/i18n/i18n_test.go:366-390`），`TestIsRedirectRejectsTypedNilAndInvalidTuple` 与 `TestRedirectValidation` 覆盖 typed nil/非法 tuple/非法响应（`errs/redirect_test.go:64-91`、`response/response_test.go:473-540`）。
- 残留与边界：便捷构造器保持原签名仍不返回 error，构造阶段不校验空/非法 Location，需依赖 `Valid()` 与消费侧拒绝（归入 `U-18` 部分修复）；`IsRedirect` 仍按结构化 `Redirect()` 方法识别有效 tuple，HTTP 业务应继续避免把未校验用户输入拼入 Location（`U-18` 文档责任）。
- 影响：共享 RPC 误用重定向错误已统一为稳定 Reason/状态码且不泄露 Location，HTTP 3xx 行为保持不变；非法自定义 Redirector 与 typed nil 不再触发 panic 或非法响应。
- 建议：保持回归测试；后续若需要更强约束，可将便捷构造器改为返回 error 或提供 `Must...` 变体（需权衡 API 兼容）。

### TR-15 `file.HTTPHandler` 绕过一元治理链与 i18n/观测/大小超时约束（中，新增）

- 当前状态：**未修复（新增，TR-15）**。
- 证据：
  - `internal/pkg/file.HTTPHandler` 的 `Upload`/`Download` 是标准 `net/http` handler（`internal/pkg/file/http.go:95-181`），当前未在 `internal/server` 或 `cmd/kratos-wsx-layout` 中装配，`docs/packages/file.md:149-159` 说明通过 `srv.HandleFunc`/`srv.Handle` 注册时只经过 Kratos HTTP Filter 链，**不会自动进入**鉴权、限流、幂等、超时与 i18n 翻译。挂载到 Kratos HTTP 服务后实际只经过 `RequestContext → i18n.HTTPFilter → httpRecovery → stripHeaders → CORS → RequestID → ClientIP → streamLifecycle`，但 `streamLifecycle` 仅匹配 `streamingHTTPPaths`（`http.go:141-144,172-175`），文件路径无停机跟踪；没有 service middleware 的 auth/rateLimit/validate/idempotency/tracing/metrics/slowLog/errs.Server/一元超时。
  - 错误路径直接 `response.EncodeError(w, r, normalizeHTTPError(err))`（`http.go:213-242`），没有调用 `i18n.TranslateError`，也没有注入边界错误日志（对比 `encodeErrorWithLogger`）；`i18n.HTTPFilter` 仍会写 `Content-Language`/`Vary`（`i18n.go:193-207`），导致中文请求响应带 `Content-Language: zh-CN` 但 message 仍是固定英文。错误 Reason（`FILE_NOT_FOUND`、`FILE_TOO_LARGE`、`UNSUPPORTED_MEDIA_TYPE`、`UNSUPPORTED_FILE_EXTENSION`、`INVALID_FILENAME`、`INVALID_FILE_KEY`、`INVALID_FILE_REQUEST`、`PRESIGN_UNSUPPORTED`、`INVALID_MULTIPART`、`FILE_REQUIRED`、`FILE_KEY_REQUIRED`）既不在一元 `error_reason.proto` 也不在 en/zh 目录中。
  - 上传没有 `http.MaxBytesReader` 或整体 multipart 限额；`Service` 的 `MaxSize` 只包裹目标文件 part 的 `limitReader`（`internal/pkg/file/file.go:313-316`），非目标 part 通过 `part.Close()` 被排空（`http.go:106-119`），仍无界读取；HTTP 服务级 `Timeout(0)`（`http.go:94`）且 handler 不设置 deadline，慢速 multipart 上传或慢下载会长期占用连接。上传/下载只调用 `r.Context()`（`http.go:120,157`），未受一元 timeout 保护；上传成功响应才走 `response.EncodeResponse`（`http.go:131-137`）。
  - 现有测试只直接调用 `HTTPUpload`/`HTTPDownload`（`internal/pkg/file/http_test.go:138-396`），没有挂载到 Kratos 服务后的鉴权/限流/超时/超限/i18n 测试。
- 影响：按文档示例直接 `srv.HandleFunc` 挂载时，上传/下载接口可能未认证、无限流、无幂等、无超时且无 operation 指标/追踪/慢日志；大体积 multipart 或慢客户端可占满连接；错误 Reason 不在契约枚举且消息不本地化，与业务一元接口的统一错误/i18n 契约不一致。
- 建议：提供显式的、可参与服务治理的 HTTP handler 接入方式（例如在 filter/路由包装层统一执行 auth/rateLimit/timeout/body cap 与 i18n，或提供 Kratos wrapper 在注册时声明 operation）；至少为 `HTTPHandler` 增加 `http.MaxBytesReader`/multipart 总量限制与可配置读写超时、在 `writeHTTPError` 中执行 i18n 翻译与脱敏边界日志、将文件 Reason 纳入共享 Reason 注册表/目录/OpenAPI，并补充挂载到 Kratos 服务后的集成测试。

### TR-16 HTTP 405/406/415 内容协商与状态边界缺失（低，新增）

- 当前状态：**未修复（新增，TR-16）**。
- 证据：
  - 405：`MethodNotAllowedHandler` 只调用 `encodeErrorWithLogger` 写信封（`internal/server/http.go:107-109`），没有设置 `Allow` 响应头；gorilla/mux 的默认 `methodNotAllowed` 也只 `WriteHeader(405)`（`gorilla/mux@v1.8.1/mux.go:599-602`），模板测试 `shutdown_extra_test.go:648-693` 只断言状态码、Reason 与 Request-ID。非 CORS 预检的 `OPTIONS` 请求会落入 405 且无 `Allow`；`file.HTTPHandler` 反而手动设置 `Allow`（`internal/pkg/file/http.go:97,148`），两处语义不一致。
  - 406/415：`response.EncodeResponse` 始终输出 `application/json; charset=utf-8`，忽略请求 `Accept`（`internal/pkg/response/response.go:52-68`）；`EncodeError` 同样固定 JSON（`response.go:73-116`）；Kratos `DefaultRequestDecoder` 对未注册的请求 `Content-Type` 返回 `BadRequest("CODEC", ...)` 即 400 而非 415（Kratos `transport/http/codec.go:67-96`）；流式 codec 在 `Accept` 不支持时回退默认 `protojson`（Kratos `transport/http/stream.go:858-876`），不返回 406。代码库中没有 406/415 路径（`grep` 仅文件处理器自定义的 415 错误映射），OpenAPI 也只声明 `application/json` 与统一 `default`，未描述 406/415 或 405 `Allow`。
- 影响：HTTP 语义不完整，客户端/网关无法通过 `Allow` 发现可用方法；不支持 `Accept` 时静默返回 JSON，可能在代理缓存/客户端解码处产生意外；不支持 `Content-Type` 统一返回 400 `CODEC` 而非 415，与常见 HTTP 契约和 OpenAPI 文档不一致；文件接口与 RPC 接口的错误边界不统一。
- 建议：为 405 补齐 `Allow`（可由路由/方法元数据生成）并补测试；明确 JSON-only 策略或实现内容协商：不支持 `Accept` 返回 406、不支持请求 `Content-Type` 返回 415 并映射稳定 Reason；在 OpenAPI 中补充 405/406/415 响应或明确说明；统一文件处理器与 RPC 路由的 405 行为。

## 2.1 建议的目标契约（供决策参考）

以下不是要求立即按此重构，而是把上面问题收敛成可评审、可测试的目标契约；具体字段名可调整，但边界应明确。

### 2.1.1 治理边界

| 能力 | 建议位置 | 说明 |
|---|---|---|
| RequestContext / RequestID / ClientIP / stripHeaders | HTTP filter，最外层 | 覆盖绑定失败、404/405、基础设施端点与长连接；CORS 预检也要有请求 ID |
| 语言协商 + 错误翻译边界 | HTTP filter / 统一错误出口；gRPC 中间件最外层错误边界 | 翻译必须发生在幂等缓存之外，按每次请求语言执行；标准 `net/http` 处理器（如文件上传下载）也必须经过同一翻译出口 |
| 认证 / 限流 | HTTP filter 或路由级 pre-filter；gRPC operation 级入口 | 必须覆盖畸形 body/query、WS Upgrade 前以及标准 `net/http` 处理器；health/reflection 显式豁免或独立端口 |
| tracing / metrics / slow log | 路由进入后、业务处理前，尽量覆盖绑定/解码 | 至少保证畸形请求有 operation 级指标与 trace（或单独的 decode_error 指标）；文件处理器需要显式 operation 接入 |
| 一元 timeout | 仅业务一元 operation，显式 skip 流式与 health | 名单由生成元数据派生，避免手写 map；文件上传/下载需独立请求超时与大小上限 |
| 幂等 | 校验通过之后、业务 handler 之前；`i18n` 翻译之外 | 默认要求请求指纹；流式 operation 永不进入幂等 |
| redirect | 仅在 HTTP 错误出口识别并输出 3xx；gRPC/共享 RPC 显式拒绝或映射 | `errs.Server`/i18n 不应在 gRPC 上无条件放行 Redirector；全部构造器校验 location/status |
| recovery | 单一实现，最外层捕获后走统一 `errs.Normalize` + 翻译 | 避免 filter/middleware/infra 三种 panic 输出 |
| 停机跟踪 | 路由注册时绑定 operation 元数据；流上下文保持可取消 | HTTP SSE 需要连接/writer 级可中断机制，不依赖被 detach 的 `stream.Context()` |
| 内容协商与 405/406/415 | HTTP 统一错误/响应层 | 405 设置 `Allow`；按策略拒绝不支持的 `Accept`/`Content-Type` 并写入稳定 Reason |

### 2.1.2 Reason 与 i18n 目录基线

| 类别 | 建议 canonical Reason | HTTP / gRPC 映射 | 目录要求 |
|---|---|---|---|
| 业务未找到 | `TODO_NOT_FOUND` | 404 / `NOT_FOUND` | en + zh-CN |
| 业务非法 | `TODO_INVALID_ARGUMENT` | 400 / `INVALID_ARGUMENT` | en + zh-CN |
| 字段校验 | `VALIDATOR`（或映射到业务枚举） | 400 / `INVALID_ARGUMENT` | en + zh-CN，禁止只在一侧存在 |
| body/query 解包 | `CODEC` | 400 / `INVALID_ARGUMENT` | en + zh-CN |
| 限流 | `RATELIMIT` 或 `TOO_MANY_REQUESTS` 二选一 | 429 / `RESOURCE_EXHAUSTED` | en + zh-CN，框架与目录必须一致 |
| 幂等缺键 | `IDEMPOTENCY_KEY_REQUIRED` | 400 / `INVALID_ARGUMENT` | en + zh-CN |
| 一元超时 | `DEADLINE_EXCEEDED` | 504 / `DEADLINE_EXCEEDED` | en + zh-CN，不因隐藏消息回退英文 |
| 停机拒绝 | `SHUTTING_DOWN` | 503 / `UNAVAILABLE` | en + zh-CN，HTTP 与 gRPC 同 Reason |
| 文件处理 | `FILE_NOT_FOUND`、`FILE_TOO_LARGE`、`UNSUPPORTED_MEDIA_TYPE` 等 | 404/413/415/400 / 对应 gRPC code | en + zh-CN，并纳入共享注册表/OpenAPI |
| 未预期 panic | `INTERNAL_ERROR`（统一） | 500 / `INTERNAL` | en + zh-CN，不暴露内部文本与 cause |

建议用一份代码注册表（或生成文件）作为唯一来源，并在测试中分别校验：所有可达 Reason 均存在于目录、en/zh 键集合一致、OpenAPI 错误 schema/文档中可查询到业务 Reason 枚举。

### 2.1.3 流式错误契约建议

```text
握手/流开始前失败（HTTP 401/403/429/503 或升级失败）：
  HTTP status + Content-Type: application/json
  {code,status:false,meta:{request_id},data:{reason,message,metadata}}

SSE 已开始（HTTP 200, text/event-stream）：
  event: message
  data: <protojson TodoEvent>
  event: error
  data: {"reason":"...","message":"...","metadata":{...}}

WebSocket 握手后失败（HTTP 101 已升级）：
  结构化 error 控制帧（含 reason/message/metadata，或明确复用 ErrorData）+
  关闭码映射（校验失败 1008，限流/停机 1013/1001，内部错误 1011）
```

对应 OpenAPI：流式操作的 `default` 仅描述握手前错误；`text/event-stream` 除正常 payload 外声明 `error` 事件 schema；`x-websocket` 扩展补充控制帧/关闭码，不再把升级后的错误描述成 HTTP JSON 响应。控制帧与错误事件只能输出已归一化、已本地化的安全字段，不得序列化 `err.Error()` 中的 cause。文档中“流式接口不经过统一封装”应改为“流式 payload 不套 envelope；开始前的错误仍走统一错误信封”。

### 2.1.4 健康与停机契约基线

| 检查路径 | 失败语义 | 治理豁免 | 停机行为 | 返回细节 |
|---|---|---|---|---|
| HTTP `/healthz` | 进程存活即 200 | auth/rate/idempotency | 停机过程中可继续 200 或由负载均衡摘流 | 固定 `{"status":"ok"}` |
| HTTP `/readyz` | 依赖任一 down 返回 503 | 同上 | 建议 `shuttingDown` 时返回 503 | 对外只暴露状态，不暴露原始错误；详情写日志 |
| gRPC Health Check/List | NOT_SERVING | 显式跳过 auth（白名单）/rate/idempotency/validation，仅保留 Checker 2s 探针超时 | 停机时共享探针上下文取消，不缓存被取消结果 | 仅 enum 状态 |
| gRPC Health Watch | 同上 | 同上 | 跟踪并在停机时返回 Canceled | 同上，按状态变化推送 |

## 2.2 修复优先级与验收

| 优先级 | 问题 | 最小验收证据 |
|---|---|---|
| P0 | TR-01、TR-02、TR-03 | 认证开启时畸形 HTTP body 返回 401 且计入限流；未认证 WS 握手返回 401 而非 101；长驻 SSE 在 `ShutdownStreams` 后 1s 内退出 |
| P1 | TR-04、TR-05、TR-06（剩余项）、TR-07、TR-15；TR-09、TR-14 已修复保留回归 | 流式错误 schema 契约测试且 WS 不泄露 cause；`methods=["GET"]` 不保护流；幂等回放中文/英文错误分别本地化且不缓存校验错误；目录键集合一致；共享 RPC 误用重定向错误在 gRPC 返回稳定 Reason（已补回归）；文件处理器挂载后具备鉴权/限流/超时/大小上限与 i18n；`required=true` 下 gRPC health 仍 SERVING |
| P2 | TR-08、TR-10、TR-11、TR-12、TR-13、TR-16 | 同类 panic 输出统一 Reason/本地化；OpenAPI 与运行时路由表一致且含校验约束；CORS 403 有 request ID；`/readyz` 不泄漏原始错误且探针语义一致；gRPC 流响应头含 X-Request-ID；405 带 `Allow` 且 406/415 内容协商一致 |

## 3. 权衡

- **统一 JSON 信封 vs 流式/文件/重定向传输**：信封固定 JSON、错误 HTTP 状态与 `code` 一致，换来客户端单一解析路径；代价是 `google.api.HttpBody`、重定向需要显式绕过（`internal/pkg/response/response.go:52-58,77-82`），成功状态码扩展受限于 `EncodeResponse` 固定 `200`（`response.New`；`docs/packages/response.md` 已列为限制），流式接口无法套同一信封，必须额外定义流式错误契约（TR-04），标准 `net/http` 文件处理器也必须显式接入信封/翻译/观测链（TR-15）。
- **HTTP filter 与 Kratos middleware 分层**：filter 能覆盖路由绑定、404/405、基础设施端点、标准 `net/http` 处理器和 panic，适合放请求上下文、CORS、RequestID、语言、长连接生命周期；middleware 能拿到统一 transport/operation 与返回值，适合业务治理。当前把鉴权/限流/幂等放在 middleware 换取操作名/鉴权身份可见，却留下绑定、Upgrade 前与文件处理器的绕过（TR-01/TR-02/TR-15），属于边界取舍而非单点 bug。
- **关闭 Kratos 服务级超时改用中间件超时**：保护了 SSE/WebSocket/`/readyz`，但需要维护 operation 跳过名单（`streamingHTTPOperations` / `grpcGovernanceOperations`），名单与协议/生成代码分离，新增接口需要同步（TR-05）；HTTP service `Timeout(0)` 也使不经过一元中间件的文件上传下载缺少默认 deadline（TR-15）；且超时只影响下游 ctx，不强制中断忽略 ctx 的 handler。
- **gRPC 流式与一元共享治理链**：自定义 `streamServerInterceptor` 保留了逐条 RecvMsg/SendMsg 校验、认证握手与停机取消，使 gRPC 流能获得近一致的恢复/追踪/归一化；代价是 HTTP 流走另一套生成代码路径和 middleware 集合，两个传输的流语义无法自动保持一致（TR-03/TR-05）。
- **错误归一化与重定向边界**：`errs.Server()` 与 `encodeErrorWithLogger` 集中屏蔽内部错误与本地化，但 `response.EncodeError` 本身仍不负责归一化；`errs.Server`/i18n 现已按 transport 区分重定向：HTTP 保留有效 Redirector，gRPC 等非 HTTP 转换为 `REDIRECT_UNSUPPORTED` 且消费侧校验 typed nil/Location/状态码（TR-14 已修复），但便捷构造器仍不返回 error（U-18）。filter recovery 仍绕过翻译（TR-08）；文件处理器直接调用 `EncodeError` 也绕过 i18n（TR-15）。保留 Kratos 状态错误作为底层表示便于 HTTP/gRPC 双端编码，但要求 Reason 字典与目录同步维护（TR-07）。
- **全局停机 tracker**：`defaultStreamTracker` 为进程级单例，使 `ShutdownStreams` 无需在 server 之间传递状态，并统一取消 gRPC health 共享探针；代价是同一进程多实例、测试并行或重启场景需要理解这一全局语义，且 HTTP 流由于上下文剥离无法真正使用该取消（TR-03）。
- **幂等单例共享 Store 与传输键命名空间**：共享 Store 避免 HTTP/gRPC 各自持有缓存，且新顺序已把翻译/校验移出缓存；但默认键含 `kind`，实际隔离了跨传输重放，请求体指纹仍需显式启用，这是“同一 Store”与“按传输幂等”之间的未决取舍（TR-06）。内存 Store、无请求体指纹、TTL 从完成时起算等限制已在 `docs/packages/idempotency.md` 记录，本文不重复其实现细节。
- **OpenAPI 后处理与 proto 单源**：用 proto 作为单源生成 HTTP 绑定、客户端桩与 OpenAPI 是模板目标；但 Kratos 对双向流的 GET 映射和 protoc-gen-openapi 的 schema 能力不足，引入后处理改写 method/补 envelope，同时运行时仍无内容协商（TR-16）。生成器能力缺口未通过显式 proto option 或契约测试兜底时，就会出现 TR-10、TR-04 的文档与运行时漂移。

## 4. 非目标

- 本文不修改任何代码、生成物、其他文档或 CI 配置，也不执行 git commit。
- 不审查 `biz`/`data` 业务语义、数据库 schema/ORM、鉴权算法与密钥管理、出站客户端重试/熔断、MQ/调度器、日志输出链路、部署清单本身的运维细节，以及 `internal/pkg/file.Service`/对象存储的内容策略；这些分别由其他设计审查与包文档覆盖（`file.HTTPHandler` 仅作为传输接入边界审查）。
- 不评估 OpenAPI 后处理器自身的版本/启发式维护性（见 `docs/design/maintainability.md`），只关注它对传输与 API 契约造成的可观察结果。
- 不提出替换 Kratos 传输层或引入外部网关的迁移方案；不把“使用 Kratos 原生超时/流式实现”与模板自研方案做性能基准对比。
- 不将进程内限流/幂等/健康单飞的跨副本限制作为本文独立问题（见 `docs/design/resilience.md`）；仅在其改变传输/API 语义时指出。

## 5. 相关文件

- `internal/server/http.go`
- `internal/server/grpc.go`
- `internal/server/middleware.go`
- `internal/server/stream.go`
- `internal/server/shutdown.go`
- `internal/server/grpc_health.go`
- `internal/server/openapi.go`
- `internal/pkg/response/response.go`
- `internal/pkg/errs/errs.go`
- `internal/pkg/i18n/i18n.go`
- `internal/pkg/i18n/locales/en.json`
- `internal/pkg/i18n/locales/zh-CN.json`
- `internal/pkg/redirect/redirect.go`
- `internal/pkg/file/http.go`
- `internal/pkg/file/file.go`
- `internal/pkg/idempotency/idempotency.go`
- `internal/pkg/security/security.go`
- `internal/pkg/auth/auth.go`
- `internal/pkg/health/health.go`
- `internal/service/todo.go`
- `api/todo/v1/todo.proto`
- `api/todo/v1/todo_http.pb.go`
- `api/todo/v1/todo_grpc.pb.go`
- `api/todo/v1/error_reason.proto`
- `cmd/kratos-wsx-layout/main.go`
- `cmd/kratos-wsx-layout/providers.go`
- `cmd/openapi-envelope/main.go`
- `openapi.yaml`
- `configs/config.yaml`
- `internal/server/redirect_test.go`
- `internal/server/transport_extra_test.go`
- `internal/server/shutdown_extra_test.go`
- `internal/server/grpc_health_test.go`
- `internal/pkg/file/http_test.go`
- `test/integration/features_test.go`
- `test/integration/grpc_test.go`
- `test/integration/http_test.go`
- `test/integration/http_client_test.go`
- `docs/configuration.md`
- `docs/packages/response.md`
- `docs/packages/i18n.md`
- `docs/packages/redirect.md`
- `docs/packages/file.md`
- `docs/packages/idempotency.md`
