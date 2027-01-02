# 仓库规范

这是一个 Kratos 服务模板。本文件定义修改模板时必须遵守的分层约定。

## 常用命令

```bash
make init                          # 安装 wire / buf / mockgen
make all                           # api + config + generate（修改生成物后必跑）
make api                           # 仅重新生成 API 与 OpenAPI
make config                        # 仅重新生成 internal/conf
make generate                      # Wire + go generate + go mod tidy
make mocks                         # 刷新 internal/biz/mocks
make build                         # 构建全部到 bin/
make build-server                  # 仅构建 cmd/kratos-wsx-layout
make lint                          # buf lint + go vet
make lint-openapi                  # 校验内嵌 OpenAPI 契约
make lint-deploy                   # K8s 清单与 ConfigMap 一致性
make test                          # 竞态 + 覆盖率门禁（默认 100%）
make test-integration              # 内存 SQLite 端到端测试
make test-containers               # 需 Docker
go test ./internal/biz -run TestTodoUsecase -count=1   # 单测单个用例
```

本地运行（需先启动 PostgreSQL，或 `docker compose up -d postgres redis`）：

```bash
DATABASE_SOURCE='postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable' \
  go run ./cmd/kratos-wsx-layout -conf ./configs -env dev
```

- dev/prod 默认 HTTP `:8000`、gRPC `:9000`；test 为 `:8001`/`:9001`。
- `.env` 不会被应用自动加载，需 `set -a; . ./.env; set +a` 导出。
- 运行时端点：`/healthz`、`/readyz`、`/metrics`、`/docs`、`/openapi.yaml`、可选的 `/debug/pprof/`。

## 项目结构

Go module 路径为 `kratos-wsx-layout`（不是 `github.com/...`），新增 import 时按此填写。

```
api/<domain>/<version>/   Proto 源文件及生成的桩代码。公共契约。
cmd/<app>/                入口、Wire 注入器和 main.go。
cmd/openapi-envelope/     `make api` 生成统一响应 schema 的工具。
configs/                  共享 config.yaml 及 config.dev/test/prod.yaml 环境覆盖文件。禁止存放密钥。
deploy/k8s/               K8s StatefulSet/Service/Headless Service/ConfigMap 清单。
docs/                     包 API、配置、ORM 选型与设计文档。
scripts/                  check-configmap、check-k8s、check-single-config。
test/integration/         带构建标签的 HTTP/gRPC 与 testcontainers 测试。
internal/conf/            配置 Proto、启动校验；由 `make config` 生成。
internal/server/          HTTP/gRPC 服务装配、wsx WebSocket 生命周期适配（ws.go）、内嵌 OpenAPI 与文档路由。
internal/service/         传输层适配器；每个资源一个文件，wsx Space 适配位于 ws_space.go。
internal/biz/             领域模型、用例、仓库接口、错误和生成的 mock。
internal/data/            仓库实现和存储客户端。
internal/pkg/database/   数据库封装（dberr、dbutil、sqlcontract、sqlscan、ent、
                         redis、tdengine、iotdb、influxdb）。
internal/pkg/             共享辅助包（errs、consts、logger、pool、tracing、configx、
                          idgen、timeutil、random、auth、security、i18n、redirect、client、registry、
                          metrics、health、ratelimit、breaker、idempotency、cache、
                          lock、mq、response、crypto、verify、mail、storage、file）。
internal/job/             通用 Cron 调度器；具体业务定时任务在 cmd 组合根注册（如 jobs.go）。
```

## 分层与依赖规则

三种模型形态贯穿三层。`biz` 拥有 DO，`data` 拥有 PO；`service` 是边界转换的
直通层。

```
   client ──► DTO ──► service ──► DO ──► biz ──► DO ──► data ──► PO ──► storage
                                  ▲                ▲
                                  │ 声明           │ 实现
                                  └─── 仓库接口 ───┘

   DTO  数据传输对象 — Proto 请求 / 响应。
   DO   领域对象     — 纯 biz 模型，不依赖 Proto，不包含存储标签。
   PO   持久化对象   — 存储形态，由 `data` 拥有。
```

| 层      | 拥有 | 边界语言 | 禁止             |
|---------|------|----------|------------------|
| service | —    | DTO ↔ DO | PO、存储客户端   |
| biz     | DO   | DO       | DTO、PO、存储客户端 |
| data    | PO   | DO ↔ PO  | DTO              |

- `service` 导入 `api/...`（DTO）和 `biz`（DO），禁止导入 `data`。
- `biz` 仅允许为错误原因枚举导入 `api/...`，禁止导入 `service` 和 `data`。
  在这里声明的仓库接口是依赖倒置的接缝。
- `data` 导入 `biz` 以实现仓库接口，禁止导入 `service` 和 DTO。
- `cmd` 是唯一通过 Wire 装配所有层的地方。

违反上述依赖方向的改动属于分层缺陷；应修正设计，而不是添加违规 import。

### 各层职责

**service（DTO ↔ DO）**

- `convert<Resource>` 将传入的 Proto 解析为 DO。反向转换在返回处内联完成；
  返回类型由 Proto 决定 — 通常是资源本身
  （`return &v1.<Resource>{...}, nil`），有时是列表包装类型
  （`*v1.<Resources>Set`），删除操作则返回 `&emptypb.Empty{}`。内联转换让每个
  Handler 保持自包含。
- 内嵌 `Unimplemented<Resource>ServiceServer`。
- 通过 `filtering` / `ordering` / `pagination` 解析 AIP List 请求；部分更新
  使用 `fieldmask.Update`。
- 查询前归一化 `page_size`：未设置时使用默认值，并限制最大值，避免调用方
  请求无界分页。
- 将 filter、order_by 和 page_token 的解析失败映射为有类型的 `BadRequest`
  错误。否则原始解析错误会被 `errs.Server()` 归一化为 `500`。
- 应用 `fieldmask.Update` 前先根据可变字段集合校验更新掩码；拒绝只读字段和
  未知路径。
- 在调用用例前，于 service 边界校验请求输入。
- 返回 `biz` 错误。不包含业务规则，不访问存储，不处理 PO。
- service 可承载 wsx Space 等 WebSocket 传输适配器运行时状态（见
  `internal/service/ws_space.go`），但仍禁止导入 data、PO 与存储客户端。

**biz（仅 DO）**

- 拥有 DO（`type <Resource> struct` — 不包含 Proto，不包含存储标签）、用例
  和仓库接口（`type <Resource>Repo interface`）。
- 拥有使用 `errs.NotFound` / `errs.BadRequest`（`internal/pkg/errs`）和 API
  错误原因枚举构建的有类型错误。
- 拥有 `ListOption` 辅助函数 — `ListFilter`、`ListOrderBy`、`ListOffset`、
  `ListLimit` 与 `NormalizeListOptions` — 使用存储无关的领域过滤树/排序类型，
  不导入 AIP 或存储原语。默认分页与上限常量放在 biz；部分更新通过
  `TodoPatch` 式补丁类型描述可变字段，由仓库原子执行。

**data（DO ↔ PO）**

- _仓库形态_：实现 `biz.<Resource>Repo`。构造函数返回接口，绝不返回具体类型：
  `func New<Resource>Repo(d *Data) biz.<Resource>Repo`。
- _PO 与转换_：当存储形态与 DO 不一致时定义 PO。PO 类型只存在于 `data` 内。
  使用自由函数 `new<Resource>`（DO → PO，写入）和 `toBiz`（PO → DO，读取）。
  特定驱动的 Builder 类型不得离开 `data`。
- _共享客户端_：`*Data`（定义于 `internal/data/data.go`）持有长期存活的存储
  客户端，通过 `internal/pkg/database/ent`（包名 `entdb`）与
  `internal/pkg/database/redis` 管理连接；驱动由 `internal/data` 统一注册。
  `WithTx(ctx, func(ctx, tx *Data) error)` 提供事务绑定的 `*Data`，仓库接收
  `*Data`，不得自行创建客户端。事务内 `tx.Database()` 绑定同一事务，`tx.DB()`
  返回 `nil` 以防原生 `*sql.DB` 绕过事务；事务内 ent 客户端不复制父客户端
  通过 `Use`/`Intercept` 注册的钩子。
- _查询_：在仓库内部将领域 `ListOptions.Filter` 和 `ListOptions.OrderBy` 转换为
  存储驱动对应的查询语言；service 只负责把 AIP filter/order 转译为领域类型。
- _错误_：将驱动错误映射为 `biz` 有类型错误，使上层调用方无需根据驱动分支；
  `database/dberr` 是底层存储 sentinel，不应替代 `internal/pkg/errs`。

**server**

- 构建 HTTP/gRPC 服务、应用中间件、注册服务。不做转换，不包含业务逻辑。
- wsx Space 成员运行时状态由 `service.WSSpace` 持有，`internal/server/ws.go`
  只负责服务生命周期与帧处理，并委托 `Register`/`Join`/`WrapBinary`；不得在
  server 中保存成员逻辑或直接依赖 `biz`/`data`。
- gRPC 一元 RPC 使用 `grpc.Middleware`；流式 RPC 必须显式装配
  `auth.StreamServer` 与统一流拦截器，复用 recovery/tracing/metrics/慢日志/
  RequestID/metadata/限流/errs 归一化，并在每条 `RecvMsg`/`SendMsg` 执行
  `protovalidate` 校验；HTTP 服务通过 `http.Timeout(0)` 关闭服务级超时，
  `server.http.timeout` 仅由中间件作用于一元 RPC，避免截断 SSE/WebSocket 与
  `/readyz`。
- 静态路径路由（例如 `/v1/todos/watch`、`/v1/todos/sync`）必须在变量路径
  （例如 `/v1/todos/{id}`）之前注册；`protoc-gen-go-http` 按服务方法声明顺序
  生成路由，必要时调整 proto 方法顺序，避免静态流式路由被变量路由遮蔽。
- 中间件顺序固定为：recovery（最先）→ requestContext → i18n.Language →
  一元超时 → tracing → metrics → 慢请求日志 → Request-ID → metadata 清理/透传
  → 限流 → 鉴权 → 幂等 → i18n.Errors → errs 归一化 → protovalidate 校验。HTTP filter 层负责请求上下文初始化、
  敏感请求头删除、长连接跟踪与路由绑定之外的 panic 恢复/统一错误信封
  （404/405 同样走统一信封）；幂等 Store 在 providers 中单例共享给 HTTP 与
  gRPC。服务停机使用 `StopTimeout`（15s）并在 `BeforeStop` 调用
  `server.ShutdownStreams()` 取消活跃流；gRPC health 跳过一元业务超时并使用
  独立 2s 探针超时与 singleflight/缓存。
- HTTP 路由同时暴露 `/healthz`、`/readyz`、`/metrics`、`/docs`、
  `/openapi.yaml` 和可选的 `/debug/pprof/`；这些路由位于 Kratos 服务中间件
  之外，不经过鉴权与限流。
- 字段级校验通过 `buf.validate` 规则与 `protovalidate` 实现；新增字段规则需
  同时更新 proto 注释并执行 `make api`。流式 RPC 的每条消息同样需要执行
  `protovalidate` 校验，不能仅依赖一次性请求中间件。

### 新增资源检查清单

1. **DTO**：在 `api/<domain>/<version>/` 中定义 `Create<Resource>` /
   `Get<Resource>` / `List<Resources>` / `Update<Resource>` /
   `Delete<Resource>`，然后执行 `make api`。
2. **DO + 仓库接口**：在 `biz` 中声明两者，并基于该接口实现用例。
3. **仓库实现**：在 `data` 中实现并返回 `biz.<Resource>Repo`；当存储形态与 DO
   不一致时，添加 PO 及对应转换函数。
4. **装配**：在 `data.ProviderSet` 注册仓库构造函数，在 `biz.ProviderSet`
   注册用例，在 `service.ProviderSet` 注册服务；在 `internal/server` 注册
   HTTP/gRPC 服务。
5. **重新生成**：执行 `make all` 刷新 Wire 和 `go.mod`。

### 测试接缝

测试与被测代码放在一起（`*_test.go`）。各层应隔离测试：service 测试伪造
用例，biz 测试伪造仓库，data 测试在存储边界执行真实仓库实现。

集成测试位于 `test/integration/`，通过 `integration` 构建标签启用，使用内存
SQLite 数据库对真实分层执行 HTTP/gRPC 端到端测试。运行方式：

```bash
go test -tags=integration ./test/integration/...
```

依赖 Docker 的 PostgreSQL/Redis testcontainers 测试使用 `integration containers`
双构建标签，通过 `make test-containers` 运行；本地无 Docker 时会自动跳过。
仓库接口 mock 通过 `//go:generate go tool mockgen` 生成到
`internal/biz/mocks/`，执行 `make mocks` 或 `go generate ./...` 刷新。
`make test` 运行竞态检测与覆盖率门禁（排除生成代码后默认要求 100%）。

## WebSocket（wsx）

模板通过 `github.com/jiaqinglv/wsx` 提供独立于 Kratos 生成流式 RPC 的 WebSocket
服务能力：

- 依赖在 `go.mod` 中使用伪版本固定到 wsx v2.3.0 之后的 main 提交（wsx 模块路径
  未带 `/v2`，Go 模块校验不接受直接引用 v2 tag）；wsx 发布合规版本后可替换为
  正式版本。
- `internal/server/ws.go` 的 `NewWSServer` 将 `ws.Server` 适配为 Kratos
  `transport.Server`，通过 `wsx/adapters/kratos` 的 `MountedServer`/
  `StartHandlerOnly` 运行（不绑定内部监听端口），二进制处理器用
  `SetOnBinaryMessage` 注册（v2.3.0 起公开字段 `OnBinaryMessage` 已移除）；
  `NewHTTPServerWithStore` 通过 `wsx/adapters/kratos` 经 `srv.Handle` 将升级入口
  注册到 `ws.path`（默认 `/ws`），因此只经过 HTTP filter 链，不经过 Kratos 一元
  service middleware（鉴权/限流/幂等/超时/慢日志/统一响应信封）。对外监听由
  Kratos HTTP 承担；仓库内未配置 TLS，生产 TLS 需在 Ingress/网关终止。`ws.addr`
  仅用于满足 wsx 配置校验（必须为 `localhost` 或回环 IP，默认 `127.0.0.1:0`），
  handler-only 模式不会绑定监听端口。
- 认证复用 `auth.Verifier` 校验 wsx AUTH 帧内的 token，成功后用
  `Principal.Subject` 设置客户端名（`ReName`）；`ws.default_accept_auth` 仅用于
  本地开发（dev/test 为 true、生产保持 false），`auth.enabled=true` 时必须为
  false：启动校验会拒绝该组合，且 `NewWSServer` 在 auth 启用时忽略该值；连接
  存活期间不会重新校验令牌过期/撤销。
- `echoWSBinary` / `echoWSText` 是示例业务回调，实际项目按需替换；`ws.path` 被
  `streamLifecycleFilter` 纳入停机拒绝：`ShutdownStreams` 后新的 `/ws` 请求/升级
  返回 503，但过滤器只覆盖升级请求处理器生命周期，已建立的 wsx 连接只由
  `WSServer.Stop`/`ws.Server.Stop` 关闭。
- 内置 wsx Space 示例位于 `internal/service/ws_space.go`：`WSSpaceAuth.Auth`
  定义准入策略（默认 `AuthenticatedWSSpaceAuth` 要求已认证），
  `NewWSSpace(name, auth)` 创建空间，`NewLobbyWSSpace` 使用
  `WSSpaceLobbyName`（`lobby`）供 `service.ProviderSet` 注入，对外提供
  `Register`/`Join`/`Broadcast`/`WrapBinary`/`Name`/`MemberCount`；认证成功后
  自动调用 `Join` 加入，二进制消息类型 `WSSpaceBroadcastMessageType`（120）
  经 `WrapBinary` 分发并由 `Broadcast` 转发给空间内其他成员。Space 是绑定
  `*ws.Server`/`*ws.Client` 的 WebSocket 运行时状态，由 service 层适配器持有
  （`internal/server/ws.go` 通过 `NewWSServerWithStore` 接收 `*service.WSSpace`，
  只委托注册、加入与消息分发，不保存成员逻辑），禁止进入 biz/data，分层与接入
  细节见 `docs/ws-api.md`。
- 配置定义见 `internal/conf/conf.proto` 的 `WS` 与 `configs/config*.yaml`，字段说明
  见 `docs/configuration.md`；完整架构、认证流程、示例与常见问题见 `docs/wsx.md`；
  单元测试 `internal/server/ws_test.go`、`internal/server/ws_edge_test.go`、
  `internal/service/ws_space_test.go` 与 `internal/server/ws_space_test.go` 覆盖
  回显、AUTH（含真实客户端拒绝/接受）、自定义路径、Origin、停机 503、Stop 关闭
  连接与生命周期幂等，以及 Space 的创建/准入/加入/广播与二进制分发，端到端
  集成测试见 `test/integration/ws_test.go`
  （`make test-integration`）；connect 客户端示例可参考 `ws_test.go`，可运行示例
  位于 `example/echo-server` 与 `example/echo-client`。

## 生成与生成文件

通过 `make api`、`make config` 或 `make all` 重新生成；禁止手工修改
`*.pb.go`、`*_grpc.pb.go`、`*_http.pb.go`、`wire_gen.go`、
`internal/server/docs/openapi.yaml` 或 `internal/biz/mocks/` 下的生成文件。
`make api` 会同步复制根目录 `openapi.yaml` 到内嵌文档目录；`make generate`
会运行 Wire、`go generate`（含 mockgen）并执行 `go mod tidy`。CI 会执行
`make all` 并检查生成物无漂移。

`buf.yaml` 的 lint 配置保留了 AIP 风格资源响应（例如直接返回 `Todo`）以及
`internal/conf` 的 `kratos.api` 包路径，仅对项目内既有的约定关闭了对应规则；
`buf lint`、`go vet`、`make lint-openapi` 与 golangci-lint 均在 CI 中运行。

详细文档索引：`docs/packages.md`（各内部包 API 与示例）、
`docs/configuration.md`（配置项与运行时）、`docs/wsx.md`（wsx WebSocket 集成）、
`docs/database-orm.md`（ORM 选型）、`docs/design-review.md`（设计审查）和
`docs/gap-analysis.md`（缺失能力清单）。

## 命名与错误原因

- 资源：`<Resource>`（例如 `Todo`）；集合 RPC：`List<Resources>`。
- 类型：仓库 `<Resource>Repo`、用例 `<Resource>Usecase`、服务
  `<Resource>Service`。PO 类型位于 `internal/data/` 内；选择符合存储驱动的
  名称，并使用 `new<Resource>(do)` / `toBiz(po)` 自由函数转换。
- 错误原因：在 `api/<domain>/<version>/error_reason.proto` 中声明，在 `biz` 中
  使用 `internal/pkg/errs`（`NotFound`、`BadRequest`、`Wrap` 等）暴露为
  `Err<Resource><Cause>`。意外的原始错误应进行包装，而不是直接返回驱动错误；
  `errs.Server()` 中间件会将剩余未知错误归一化为内部服务错误。

## 共享基础设施

- `internal/pkg/logger` 从 `log` 配置段构建共享 `*slog.Logger`（`Build` 返回
  动态级别 `LevelVar` 与幂等清理函数，`NewWithCleanup` 为无需级别变量的便捷
  形式；`New` 会忽略 `log.file`/`log.remote` 以避免泄漏）；支持敏感字段脱敏、
  按比例采样、慢请求日志、轮转与 HTTP 远程投递。访问日志使用
  `logger.SlowThreshold` 中间件。
- `internal/pkg/configx` 解析 `-conf` + `-env`/`APP_ENV`（默认支持 `dev`、
  `test`、`prod`，可通过 `Options` 扩展）：目录会先加载共享 `config.yaml`，
  再加载 `config.<env>.yaml`；文件路径则视为完整配置。`configx.Resolver`
  解析 `${KEY:default}` 占位符（配置键 → 环境变量 → 默认值），缺失且无默认值
  或循环/残留占位符会报错，`$${...}` 转义为字面量且转义状态随配置 map 保存以
  支持热更新。`configx.WithEnvPriority` / `EnvSource` 使 `KRATOS_*` 变量保持
  最高优先级，要求前缀下划线边界并支持多词字段与 JSON 数组/对象。
  `internal/conf/validate.go` 在启动阶段校验关键配置。`main.go` 监听
  `log.level` 实现日志级别热更新。
- `internal/pkg/pool` 封装 `ants`；通过 `Submit` 或 `SubmitContext` 提交后台
  工作，容量等待响应 ctx 取消；需要等待结果与错误的场景使用阻塞式
  `Run(ctx, func(ctx) error)`。线程池在 `cmd/kratos-wsx-layout/providers.go` 中创建，并
  通过 Wire 清理函数释放。
- `internal/pkg/idgen` 封装 UUIDv7（`NewUUID`、`NewUUIDString` 及返回 error
  的变体；熵失败返回空串）和并发安全的自有雪花（`NewSnowflake`、
  `NextIDWithError`/`NextID`）生成，合法雪花 ID 恒大于 0，`NextID` 失败返回 0；
  校验 node 与 epoch、回拨超过 5s 报错且等待不持锁、不改写全局纪元。`Data`
  层持有长期存活的雪花生成器，并从 `data.snowflake` 配置初始化。
  `internal/pkg/timeutil` 提供时间解析/格式化/自然边界/Unix 转换/时区辅助，
  无时区格式默认按 UTC 或显式 Location 解析。`internal/pkg/random` 基于
  `crypto/rand` 提供指定长度的安全随机字符/数字/字节与整数区间生成，长度上限
  1 MiB，随机源失败返回错误而不降级。
- `internal/pkg/tracing` 配置 OpenTelemetry TracerProvider，通过 OTLP gRPC
  导出 Span，并设置全局 TraceContext/Baggage propagator。Jaeger 可直接接收
  OTLP；其他 OTLP 后端只需修改配置中的 `tracing.endpoint`。
- `internal/pkg/metrics` 使用 OTel Metrics + Prometheus exporter，暴露
  `/metrics` 并注册服务端指标中间件；`internal/pkg/health` 提供依赖探针、
  `/healthz`、`/readyz`、就绪等待与驱动 gRPC Health 的自定义健康服务
  （依赖故障返回 `NOT_SERVING`）。
- `internal/pkg/consts` 提供写入 context 的常量键（`request_id`、`user_id`、
  `user_roles`、`tenant_id`、`trace_id`、`client_ip`）及读写辅助函数；
  `WithContext` 初始化请求级可变容器，使外层日志中间件可读取内层写入的值；
  `security.RequestID*`/`ClientIP`、`auth.WithPrincipal` 与服务端 trace
  中间件写入对应键，慢请求日志附带 `request_id`/`user_id`。各包禁止各自
  定义私有 context 键。
- `internal/pkg/i18n` 提供 `en`/`zh-CN` 内嵌目录、`Accept-Language`/`X-Language`
  与 gRPC metadata 语言协商，并在 `errs.Server()` 外层只翻译错误 Message；
  Code/Reason 永不翻译，错误信息位于响应 `data` 而非 `meta`。
- `internal/pkg/auth` 提供 JWT、Session、OAuth2 Introspection（禁重定向、
  限制响应体并短期缓存）、bcrypt 与认证/流式中间件；基础设施不可用映射 503，
  `Principal` 区分 `Roles`/`Scopes` 并深拷贝传递。`internal/pkg/security`
  提供 CORS（空来源默认拒绝、启用时禁止 `*`+凭据并在启动校验）、Request-ID
  （校验客户端值）、metadata 真实删除与 ClientIP（默认仅 `RemoteAddr`，合并
  多条转发头，可信代理来自 `security.trusted_proxies`）。`internal/pkg/redirect`
  提供代码控制重定向的错误封装（`MovedPermanently`/`Found`/`SeeOther`/
  `TemporaryRedirect`/`PermanentRedirect` 与带校验的 `New`），实现 error 与
  Kratos HTTP Redirector；handler/service 直接返回即可输出 301/302/303/307/308，
  `errs.Server()` 与 `i18n.TranslateError` 会保留重定向错误不被归一化或翻译。
- `internal/pkg/client` 提供出站 HTTP/gRPC 客户端封装：超时、幂等重试（gRPC
  默认仅幂等调用或带 `Idempotency-Key` 的调用；流式 EOF/取消不计失败）、
  按 method+origin+path 或 operation 隔离的 gobreaker 熔断、trace/metadata
  透传、统一日志与错误映射；`Options.ResponseEnvelope` 启用统一响应解码、
  业务码重试/熔断与错误映射，`DoJSON` 始终关闭响应体；
  `internal/pkg/registry` 提供 direct/static/DNS 服务发现（DNS 结果排序去重、
  稳定实例 ID 与可控关闭）。
- `internal/pkg/ratelimit`（令牌桶）、`breaker`（gobreaker 封装，取消/超时/
  业务 4xx 不计失败，有界 LRU 按 operation 隔离）和 `idempotency`
  （`Idempotency-Key` 结果去重，默认键绑定调用者身份，支持 `KeyFunc`/
  `Fingerprint`，HTTP/gRPC 共享 Store）供服务端/客户端中间件使用。
- `internal/pkg/cache` 提供 TTL、负缓存与按 key 串行化加载的 cache-aside 及内存/
  Redis Store（支持写回失败回调观测；等待响应 ctx，读失败降级 loader，错误回调
  在锁外且过滤取消错误）；`internal/pkg/lock` 提供内存/Redis 分布式锁与可续租
  租约（续租/释放校验 token，token 生成失败返回错误），供任务调度使用。
- 数据库变更约定：模板不提供 migrations 工具、迁移文件或自动建表，
  `data.database.auto_migrate` 已移除；数据库 schema 与数据必须由人工执行 SQL
  修改，测试也通过手工 DDL 建表。模板数据层默认使用 Ent；ORM 选型与禁止双 ORM
  写同一批表的边界见 `docs/database-orm.md`。
- `internal/pkg/database` 提供迁入的数据库基础设施：`dberr`/`dbutil`/
  `sqlcontract`/`sqlscan`、`ent`（包名 `entdb`，驱动由调用方注册，默认
  postgres 设备名为 `postgres`）、`redis`（go-redis/v9）、`tdengine`、`iotdb`
  与 `influxdb`。GORM 封装未迁入，模板保持 Ent 单一 ORM；驱动别名规范化由
  `conf.NormalizeDatabaseDriver` 与 data 共享。
- `internal/pkg/mq` 提供消息模型、Broker 抽象、内存 Broker（每个订阅者有界队列，
  队列满返回 `ErrSubscriberFull`，无订阅者返回 `ErrNoSubscriber`）与消费者
  `transport.Server`（重试、死信重试告警、幂等去重按主题隔离且死信保留原主题、
  退订、trace 透传）；消费者装配在 `cmd/kratos-wsx-layout/providers.go` 作为额外
  `transport.Server`。
- `internal/pkg/response` 提供 HTTP 统一响应封装：成功为
  `{code:200, status:true, meta:{}, data:...}`，错误为 `{code, status:false,
  meta:{request_id/trace_id}, data:{reason, message, metadata}}`；错误信息
  不进入 meta。通过 Kratos `ResponseEncoder` / `ErrorEncoder` 应用于一元业务
  HTTP 接口，流式 SSE/WebSocket 与基础设施端点不经过该封装。生成的 Kratos
  HTTP 客户端需使用 `response.DecodeResponse` / `response.DecodeError` 作为
  响应与错误解码器。`internal/pkg/i18n` 在错误边界按请求语言翻译 Message，
  保持 Code/Reason 不变。
  `make api` 会通过 `cmd/openapi-envelope` 与 FileDescriptorSet 自动识别流式
  RPC，为一元接口补充统一响应 schema，并将流式接口标注为 SSE/WebSocket。
- `internal/pkg/crypto`、`verify`、`mail`、`storage` 提供加解密/签名（AES-256
  加密要求 32 字节密钥、支持 AAD、解密兼容旧派生，HMAC 拒绝空密钥，RSA-OAEP
  要求至少 2048 位并支持 PKCS#8/PKCS#1/PKIX PEM，MD5 仅限非安全摘要）、验证码
  （周期清理、未过期唯一 subject 数量/长度上限）、邮件/短信（SMTP 支持
  ctx/超时/TLS，SMS 限制 scheme/禁止重定向/响应体）与对象存储封装
  （`LocalStore` 对象与 `.meta` 原子写入、拒绝符号链接逃逸与旧布局冲突覆盖；
  `S3Store` 基于 MinIO Go SDK 实现同一 `ObjectStore` 接口，支持静态/IAM 凭证、
  path-style、分片上传、预签名 URL、递归列举与桶确保，缺失对象映射
  `ErrNotFound`）。`internal/pkg/file` 在 `ObjectStore` 之上封装文件上传下载：
  `Service` 提供流式上传、大小/类型/扩展名限制、文件名清理与 key 策略、下载/
  元数据/删除/存在性/预签名 URL；`HTTPHandler` 提供 multipart 单文件上传与
  流式/Range 下载处理器，并按统一响应信封返回结果与错误。
- `internal/job` 将 `robfig/cron/v3` 封装为 `transport.Server`；任务支持进程内
  互斥、可续租分布式锁、总时限超时、重试、Trace/Metrics 与 `Trigger` 手动
  触发；停机超时后取消在途任务与 Trigger 并解除 `Start` 等待。解析器会拒绝
  `@every`、`@daily` 等描述符语法；需要六字段表达式时显式启用秒字段。该包只
  提供通用调度器，不依赖 `internal/biz`；模板的 Todo 快照任务示例在组合根
  `cmd/kratos-wsx-layout/jobs.go` 的 `registerTodoJobs` 注册（由
  `providers.go` 的 `newScheduler` 调用），对应测试位于
  `cmd/kratos-wsx-layout/jobs_test.go`。
- `internal/data` 的 `Data` 持有 `*sql.DB`、生成的 ent 客户端、
  `database/ent` 封装、可选 Redis 连接池与雪花生成器，并提供连接池配置、
  启动探测、`Ping`/`PingDatabase`/`PingRedis`、`Database()` 受管 SQL 访问、
  `WithTx(ctx, func(ctx, tx *Data) error)` 和驱动错误到 biz 错误的映射；
  不负责建表或数据迁移。事务内 `DB()` 返回 nil、`Database()` 绑定当前事务；
  事务内 ent 客户端不继承父客户端 `Use`/`Intercept` 钩子。
- 相关配置位于 `internal/conf/conf.proto`（`Bootstrap` 下的 `log`、`pool`、
  `cron`、`jobs`、`tracing`、`metrics`、`auth`、`security`、`rate_limit`、
  `idempotency`、`client`、`registry`、`cache`、`lock`、`mq`、`server`、
  `data`、`s3`；其中 `s3` 当前仅保留配置定义，暂未接入启动配置与校验）和 `configs/config*.yaml`。Protobuf Duration 在 YAML 中必须使用
  秒后缀格式（例如 `3600s`、`0.5s`），不能写成 `1h` 或 `500ms`。完整字段
  说明、默认值、环境变量和中间件顺序见 `docs/configuration.md`。

## 提交与安全

- 使用 Conventional Commits：`feat:`、`fix:`、`refactor:`、`chore(deps):`、
  `docs:`、`test:`。重新生成的文件应与源文件放在同一次提交中。
- 禁止在 `configs/` 下的任何文件中提交真实凭据；使用环境变量占位符，例如
  `${DATABASE_SOURCE}`。占位符由 `configx.Resolver` 按“配置键 → 环境变量 →
  默认值”解析；生产敏感配置通过环境变量或 K8s Secret 注入。
- 生产配置启用 `auth.enabled` 时必须提供 `JWT_SECRET`；OAuth2 启用时必须提供
  introspection endpoint；启动前的 `conf.Validate` 会拒绝缺失或非法配置。
- 依赖镜像与编排约定：Dockerfile 使用非 root 用户并包含 `/healthz` 健康检查；
  `docker-compose.yaml` 提供本地 PostgreSQL/Redis/Jaeger；K8s 清单位于
  `deploy/k8s/`。
