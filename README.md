# Kratos 项目模板

用于创建 Kratos 服务的项目模板，包含 HTTP 与 gRPC 传输、Protobuf 优先的
API、Wire 依赖注入、OpenAPI 生成，以及一个小型 CRUD 示例。

可以将本仓库作为新服务的起点。内置的示例资源只用于演示 API 形态、分层、
代码生成和测试流程；创建实际项目时请将其替换为自己的领域模型。

## 文档

- [内部包使用说明](docs/packages.md)：`errs`、`consts`、`logger`、`pool`、
  `configx`、`idgen`、`timeutil`、`random`、`tracing`、`auth`、`security`、
  `i18n`、`redirect`、`client`、`metrics`、`health`、`cache`、`lock`、`mq`、
  `response`、`verify`、`mail`、`storage`、`file`、`database` 和 `job` 的 API
  概览与示例；每个模块
  的完整文档位于 [docs/packages/](docs/packages/)。
- [配置与运行时参考](docs/configuration.md)：全部配置项、环境变量、默认值、
  启动校验、中间件顺序、运行时端点与部署约定。
- [wsx WebSocket 集成](docs/wsx.md)：依赖与版本说明、架构与停机、全部 `ws`
  配置、AUTH 认证流程、示例回调、测试、可运行示例与常见问题。
- [WebSocket API 方案](docs/ws-api.md)：类 HTTP/gRPC 的 API 契约、自动注册、客户端调用与分层说明。
- [wsx 回显示例](example/README.md)：无需数据库的 `echo-server`/`echo-client` 运行说明与预期输出。
- [数据层 ORM 选型](docs/database-orm.md)：Ent/GORM/XORM 的维护性、性能与迁移边界。
- [项目设计审查报告](docs/design-review.md)：架构、传输/API、数据、安全、可靠性、
  可观测性、配置部署、测试、扩展工具与长期维护性的设计问题与改进优先级。
- [缺失能力与依赖清单](docs/gap-analysis.md)：能力补齐状态与 DB 集成注意事项。
- [变更日志](CHANGELOG.md)：版本变更记录。
- [仓库规范](AGENTS.md)：分层约定、代码生成规则和贡献规范。

## 快速开始

```bash
make init    # 安装 wire / buf / mockgen 等生成工具
make all     # 重新生成 API、配置、Wire 与 mock
make test    # 竞态检测 + 覆盖率门禁
go run ./example/echo-server   # 无需数据库的 wsx 回显示例（另开终端运行 echo-client）
```

主模板服务依赖 PostgreSQL，启动方式见[本地运行](#本地运行)；完整命令见
[开发命令](#开发命令)；回显示例见[示例](#示例)。

## 创建新项目

1. 复制本模板仓库，或基于该模板生成仓库。
2. 修改 Go module 路径：

```bash
go mod edit -module github.com/your-org/your-service
```

3. 替换引用本模板模块的 import 路径。
4. 重命名命令、服务元数据和示例 API 包，使其符合新服务。
5. 将示例 CRUD 资源替换为自己的资源。
6. 重新生成代码并验证项目：

```bash
make all
go test ./...
```

## 包含内容

- Kratos HTTP 与 gRPC 服务配置。
- Protobuf API 定义及生成的 Go 代码。
- OpenAPI 文档生成。
- 基于 Wire 的依赖注入。
- `service`、`biz`、`data` 分层包。
- 基于 Ent 的示例资源仓库，以及内存 SQLite 测试环境。
- 数据库封装（`internal/pkg/database`）：Ent、Redis 与 TDengine/IoTDB/InfluxDB
  连接、分页、事务、SQL 契约与扫描工具，以及公共错误 sentinel。
- `biz`、`service`、`data`、`server`、`job` 和 `internal/pkg` 的单元测试，
  以及带构建标签的 HTTP/gRPC 集成测试。
- 服务端流和双向流示例。
- wsx WebSocket 服务接入：Kratos HTTP 路由升级（`/ws`）、AUTH 校验、二进制/文本回显示例、生命周期与停机接入。
- 可运行的 wsx 回显示例（`example/echo-server`、`example/echo-client`），无需数据库即可本地联调。
- 统一错误封装（`internal/pkg/errs`），以及全局错误归一化中间件。
- 结构化日志封装（`internal/pkg/logger`），支持级别/格式配置和请求日志。
- 有界 goroutine 池封装（`internal/pkg/pool`），基于 `ants`。
- 环境配置档案（`internal/pkg/configx`），共享默认配置与
  `dev`/`test`/`prod` 覆盖文件。
- UUIDv7 与雪花 ID 辅助包（`internal/pkg/idgen`），雪花生成器由 data 层持有；
  `internal/pkg/timeutil` 提供常用时间解析、格式化、自然边界与时区转换；
  `internal/pkg/random` 提供指定长度的安全随机字符/数字/字节与整数生成。
- Cron 调度器（`internal/job/scheduler.go`），基于 `robfig/cron/v3`；
  通用调度器不依赖业务层，示例任务在 `cmd/kratos-wsx-layout/jobs.go` 注册。
- OpenTelemetry Tracing，通过 OTLP gRPC 导出（可直接对接 Jaeger，也可替换
  为其他后端）。
- OpenTelemetry Metrics，通过 Prometheus `/metrics` 暴露。
- 健康检查 `/healthz`、`/readyz`（探测 DB/Redis），gRPC health/reflection，
  以及可配置的 `/debug/pprof/`。
- 出站 HTTP/gRPC 客户端封装：超时、重试、gobreaker 熔断、trace/metadata
  透传、统一日志与错误映射；服务发现支持 direct、static 与 DNS（K8s）。
- 鉴权与安全：JWT、不透明 Session、OAuth2 Token Introspection、bcrypt 密码
  哈希；CORS、Request-ID、metadata 透传/清理中间件；白名单。
- 字段级参数校验：protovalidate 规则通过 HTTP/gRPC 校验中间件生效。
- 限流、熔断与幂等：令牌桶限流中间件、客户端熔断中间件、基于
  `Idempotency-Key` 的幂等中间件。
- 数据库变更约定：模板不提供 migrations 工具或自动建表，数据库 schema 与数据
  由人工执行 SQL 维护。
- 缓存与分布式锁：cache-aside（TTL、负缓存防穿透、按 key 串行化加载）与内存/Redis
  实现。
- 消息队列封装：内存 Broker、消费者 `transport.Server`、重试、死信、幂等去重
  与 trace 透传。
- 定时任务增强：分布式锁、单任务超时/重试、Trace/Metrics、手动触发。
- 日志完善：敏感字段脱敏、采样、慢请求告警、文件轮转与 HTTP 远程投递。
- 外部集成封装：AES-GCM/HMAC 与 RSA、验证码、SMTP/HTTP 短信、对象存储
  （本地 `LocalStore` 与 S3 `S3Store`），以及基于 `ObjectStore` 的文件上传
  下载封装（`internal/pkg/file`，含 multipart 上传与流式/Range 下载处理器）。
- 文档与契约：Swagger UI（`/docs`）、`/openapi.yaml`、OpenAPI 契约校验与
  `buf lint`。
- 部署编排：docker-compose（PostgreSQL/Redis/Jaeger，Jaeger UI 端口 16686、
  OTLP 4317）、非 root 镜像与健康检查、
  K8s StatefulSet/Service/Headless Service/ConfigMap（liveness/readiness 探针）。
- 测试工具链：mockgen 生成 mock、SQLite 集成测试、PostgreSQL/Redis testcontainers
  测试、竞态检测、覆盖率门禁、CI 生成物漂移检查。

## 基础设施辅助包

完整用法、配置项和生命周期说明见 [docs/packages.md](docs/packages.md)。
快速索引：

- `internal/pkg/errs`：提供 `BadRequest`、`NotFound` 等构造函数，以及
  `Wrap`、`Normalize`；Kratos 传输层会原样序列化包装后的错误。未知错误由
  `errs.Server()` 中间件归一化为内部错误，避免原始错误细节泄露给客户端。
- `internal/pkg/configx`：根据 `-conf` 选择共享 `config.yaml` 及匹配的环境
  覆盖文件（`dev`、`test` 或 `prod`）；也支持直接指定单个配置文件、自定义
  环境集合与额外配置源。配置占位符 `${KEY:default}` 按“配置键 → 环境变量 →
  默认值”解析；敏感值只通过环境变量或 Secret 注入，禁止写入 `configs/`。
- `internal/pkg/logger`：从 `log` 配置段构建共享 `*slog.Logger`，支持动态调整
  级别、敏感字段脱敏、采样、慢请求日志、文件轮转和 HTTP 远程投递。
- `internal/pkg/client`：出站 HTTP/gRPC 客户端封装，统一超时、幂等重试、熔断、
  trace/metadata 透传、日志与错误映射；设置 `ResponseEnvelope: true` 后
  `DoJSON` 可按服务端统一响应 envelope 解码并保留错误 reason/metadata。
- `internal/pkg/registry`：direct/static/DNS（K8s Headless Service）服务发现。
- `internal/pkg/auth`：JWT、Session、OAuth2 Introspection 与 bcrypt 密码哈希；
  `internal/pkg/security`：CORS、Request-ID、metadata 透传与清理。
- `internal/pkg/metrics` 与 `internal/pkg/health`：Prometheus 指标、依赖探针、
  `/healthz` 与 `/readyz`。
- `internal/pkg/consts`：context 通用键常量与辅助函数（`request_id`、`user_id`、
  `user_roles`、`tenant_id`、`trace_id`、`client_ip`）；`security`/`auth` 与
  Tracing 中间件会自动写入对应键，慢请求日志也会附带 `request_id`/`user_id`。
- `internal/pkg/response`：HTTP 统一响应封装，成功响应为
  `{code:200, status:true, meta:{}, data:{}}`；错误响应为
  `{code, status:false, meta:{request_id/trace_id}, data:{reason,message,metadata}}`，
  并提供配套的 `DecodeResponse`/`DecodeError` 客户端解码器。
- `internal/pkg/i18n`：支持服务端 `Accept-Language`/`X-Language`（HTTP 与
  gRPC metadata）语言协商、reason→message 目录翻译与错误 Message 本地化，
  默认内嵌 `en`/`zh-CN`，Code/Reason 永不翻译。
- `internal/pkg/ratelimit`、`breaker`、`idempotency`：令牌桶限流、gobreaker
  熔断和幂等键去重。
- 数据库 schema/数据：不提供迁移工具或自动建表，变更由人工执行 SQL 完成；
  `internal/data` 基于 `internal/pkg/database/ent` 与 `internal/pkg/database/redis`
  管理连接、Redis 生命周期、健康探测、事务（`WithTx(ctx, func(ctx, tx *Data) error)`）
  与错误映射；`Data.Database()` 可执行受管原生 SQL/分页查询。
- `internal/pkg/database`：从独立数据库库迁入的 `dberr`、`dbutil`、`sqlcontract`、
  `sqlscan`、`ent`、`redis`、`tdengine`、`iotdb`、`influxdb` 封装；驱动由调用方
  注册（模板在 `internal/data` 注册 mysql/lib/pq/modernc sqlite），Redis 统一使用
  `github.com/redis/go-redis/v9`。
- `internal/pkg/cache` 与 `internal/pkg/lock`：TTL/负缓存/按 key 串行化加载的
  cache-aside，以及内存/Redis 分布式锁。
- `internal/pkg/mq`：统一消息模型、可替换 Broker、消费者 `transport.Server`、
  重试/死信/幂等去重/trace 透传；当前内置内存 Broker，生产可替换适配器。
- `internal/pkg/redirect`：代码控制 HTTP 重定向错误封装（301/302/303/307/308），
  实现 `error` 与 Kratos HTTP `Redirector`，handler 直接返回即可。
- `internal/pkg/crypto`、`verify`、`mail`、`storage`：AES-GCM/HMAC 与 RSA、
  验证码、邮件/短信和对象存储封装；`storage.LocalStore`/`S3Store` 实现统一
  `ObjectStore`，支持 S3 分片上传、预签名 URL、列举与存储桶确保。
- `internal/pkg/file`：在 `ObjectStore` 之上封装文件上传下载——`Service` 提供
  流式上传、大小/类型/扩展名限制、key 策略与预签名；`HTTPHandler` 提供
  multipart 单文件上传与流式/Range 下载处理器，错误映射为统一响应信封。
- `internal/pkg/pool`：通过 `Submit` 或 `SubmitContext` 提交后台任务；线程池
  大小、阻塞行为和 panic 日志由 `pool` 配置段控制。
- `internal/pkg/tracing`：根据 `tracing` 配置段创建 OpenTelemetry Provider，
  通过 OTLP gRPC 导出 Span。将 `tracing.endpoint` 指向 Jaeger Collector
  （默认端口 4317）或其他 OTLP 后端即可切换，无需修改代码。
- `internal/pkg/idgen`：UUIDv7 辅助函数（`NewUUID`、`NewUUIDString` 等）和
  并发安全的自有雪花生成器（`NewSnowflake`）。生成器实例由
  data 层（`Data`）持有，并通过 `data.snowflake.node` /
  `data.snowflake.epoch_millis` 初始化。
- `internal/job`：Cron 调度器实现了 `transport.Server`；通过
  `AddJob(name, spec, func(ctx) error)` 或 `AddJobWithOptions` 注册任务，支持
  分布式锁、超时、重试、Trace/Metrics 和 `Trigger` 手动触发。调度表达式必须
  使用标准 Cron（例如 `* * * * *`，启用秒字段时使用六字段表达式）。`@every`、
  `@daily` 等描述符语法会被拒绝。Kratos 应用会随服务一起启动和停止调度器。
  消息队列消费者作为额外的 `transport.Server` 与调度器一起运行。示例任务
  在组合根 `cmd/kratos-wsx-layout/jobs.go` 中通过 `registerTodoJobs` 注册。

## 项目结构

```text
api/                  Protobuf API 及生成的绑定代码
cmd/kratos-wsx-layout/ 应用入口、Wire 注入器、provider 与 main.go
cmd/openapi-envelope/ `make api` 生成统一响应 schema 的工具
configs/              共享 config.yaml 及 config.dev/test/prod.yaml 覆盖文件
deploy/k8s/           K8s StatefulSet/Service/Headless Service/ConfigMap 与 kustomization
docs/                 包使用文档与设计文档（含 wsx WebSocket 集成文档）
example/              可运行的 wsx 回显示例（echo-server、echo-client）
internal/server/      HTTP 与 gRPC 服务构建、wsx WebSocket 装配、文档与内嵌 OpenAPI
internal/service/     面向传输层的服务方法，以及 wsx Space 运行时适配（ws_space.go）
internal/biz/         用例、实体、错误、仓库接口与生成的 mock
internal/data/        仓库实现与存储客户端
internal/pkg/database/ 数据库封装（dberr、dbutil、sqlcontract、sqlscan、ent、redis、
                      tdengine、iotdb、influxdb）
internal/pkg/         共享辅助包（errs、consts、configx、logger、pool、tracing、
                      idgen、timeutil、random、auth、security、i18n、client、registry、
                      metrics、health、ratelimit、breaker、idempotency、cache、
                      lock、mq、response、crypto、verify、mail、storage、file）
internal/job/         通用 Cron 调度器（示例任务在 cmd 组合根注册）
test/integration/     带构建标签的 HTTP/gRPC 与 testcontainers 测试
docker-compose.yaml   本地 PostgreSQL/Redis/Jaeger 编排
openapi.yaml          生成的 OpenAPI 文档
```

## API 模板实践

示例 CRUD API 演示了 Kratos 项目的常见约定：

- 面向资源的方法：create、get、list、update、delete。
- 使用 `google.api.http` 声明 HTTP 注解。
- 使用 `google.api.field_behavior` 标注必填字段。
- List 请求支持 `page_size`、`page_token`、`filter` 和 `order_by`。
- 使用 `go.einride.tech/aip/pagination` 实现分页。
- 使用 `google.protobuf.FieldMask` 和 `fieldmask.Update` 实现部分更新。
- 单向流和双向流 RPC 定义。
- List 请求的 `page_size` 默认 20、上限 1000；非法 `filter`、`order_by` 或
  `page_token` 返回 `TODO_INVALID_ARGUMENT`。
- 更新掩码只接受 `title`、`content`、`completed` 或单个 `*`；只读字段和未知
  路径会返回 `TODO_INVALID_ARGUMENT`。
- Proto 字段使用 `buf.validate` 标注字段级规则（例如 `title` 最大 200、
  `content` 最大 4000、ID 为 UUID），由服务端 `validate.Validator` 结合
  `protovalidate` 统一校验。

示例仓库使用 Ent；service 将 AIP 过滤/排序解析为 `biz` 定义的存储无关
`TodoFilter`/`TodoOrder` 契约，`internal/data` 再转换为 Ent predicate/order，
不再直接依赖 `aip-go/ents`。软删除通过 `status` 列实现；分页使用 offset 并以
`id` 作为稳定排序的兜底键，默认分页与上限（20/1000）由 `biz` 统一定义。
生产环境使用 PostgreSQL；测试使用内存 SQLite，保持测试自包含。
模板不提供 migrations 工具或自动建表；数据库结构与数据变更由人工执行 SQL 维护，
测试中同样手工建表。ORM 选型与替换边界见
[数据层 ORM 选型](docs/database-orm.md)。

## 开发命令

安装生成工具：

```bash
make init
```

重新生成 API 绑定和 OpenAPI：

```bash
make api
```

重新生成配置 Protobuf：

```bash
make config
```

执行全部生成步骤、Wire 和模块清理：

```bash
make all
```

构建：

```bash
make build          # 构建全部到 bin/
make build-server   # 仅构建 cmd/kratos-wsx-layout
```

测试（竞态检测 + 覆盖率门禁，覆盖率过滤排除生成代码、`api/`、`cmd/`、
`example/` 与 mock，默认要求 = 100%）：

```bash
make test
go test ./...
```

集成测试（内存 SQLite，真实 HTTP/gRPC 与 wsx 端到端）：

```bash
make test-integration
go test -tags=integration ./test/integration/...
```

PostgreSQL/Redis testcontainers 集成测试（需要 Docker）：

```bash
make test-containers
```

静态检查与契约校验：

```bash
make lint          # buf lint + go vet
make lint-openapi  # 校验内嵌 OpenAPI 契约
make lint-deploy   # 校验部署清单与 ConfigMap 一致性
make check-configmap                    # 校验 ConfigMap 与 configs/ 生产配置一致
make check-k8s                          # 校验 K8s 清单结构
make check-single-config FILE=configs/config.yaml  # 校验单文件 -conf 配置
make mocks         # go generate ./internal/biz/...（mockgen）
```

## 本地运行

默认配置不再内置数据库 DSN，需通过 `DATABASE_SOURCE` 注入；先启动 PostgreSQL
（例如 `docker compose up -d postgres redis`）再运行：

```bash
DATABASE_SOURCE='postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable' \
  go run ./cmd/kratos-wsx-layout -conf ./configs -env dev
```

仓库根目录的 `.env` 是空的模板占位文件，用于汇总本地开发环境变量；应用本身
不会自动读取 `.env`（Go 进程只读取已导出的环境变量）。使用时按 `KEY=VALUE`
填写并导出，再启动服务：

```bash
# .env 示例（禁止提交真实凭据）
DATABASE_SOURCE=postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable
REDIS_ENABLED=true
REDIS_ADDR=127.0.0.1:6379
JWT_SECRET=local-dev-secret

# 在当前 shell 中导出 .env 后运行
set -a
. ./.env
set +a
go run ./cmd/kratos-wsx-layout -conf ./configs -env dev
```

也可以让 Docker Compose 读取同一文件（例如 `docker compose --env-file .env up`）。
`.env` 仅用于本地模板；生产凭据必须通过 Secret/密钥管理服务注入，不要提交
真实密钥。

环境选择使用 `-env`，未设置时回退到 `APP_ENV`（默认 `dev`）。支持的环境为
`dev`、`test` 和 `prod`：

```text
configs/config.yaml        共享默认配置
configs/config.dev.yaml    调试日志、本地 PostgreSQL、pprof、Cron + Tracing
configs/config.test.yaml   端口 8001/9001、关闭 Cron、关闭 Tracing
configs/config.prod.yaml   JSON 日志、通过环境变量配置 Tracing、开启 Cron 与鉴权
```

`-conf` 也可以直接指向单个 YAML 文件，此时不会加载覆盖文件。环境专属值会
覆盖共享默认值：

```bash
DATABASE_SOURCE='postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable' \
  go run ./cmd/kratos-wsx-layout -conf ./configs -env test
DATABASE_SOURCE='postgres://user:password@db:5432/test?sslmode=disable' \
  JWT_SECRET='change-me' APP_ENV=prod go run ./cmd/kratos-wsx-layout -conf ./configs
```

默认本地端口配置在 `configs/config.yaml`：

- dev/prod：HTTP `0.0.0.0:8000`，gRPC `0.0.0.0:9000`
- test：HTTP `0.0.0.0:8001`，gRPC `0.0.0.0:9001`

运行时端点：

- `GET /healthz`：liveness 探针，始终返回 200。
- `GET /readyz`：readiness 探针，探测数据库与已启用的 Redis。
- `GET /metrics`：Prometheus 指标（`metrics.enabled`）。
- `GET /docs`、`GET /openapi.yaml`：Swagger UI 与内嵌 OpenAPI 契约。
- `GET /debug/pprof/`：`server.pprof=true` 时启用。
- `GET /ws`：wsx WebSocket 升级入口（`ws.enabled=true`，路径由 `ws.path` 配置）；
  仅经过 HTTP filter 链，认证在升级后由 wsx AUTH 帧完成。

配置占位符使用 `${KEY:default}`，按“配置键 → 进程环境变量 → 默认值”解析。
生产环境的 JWT/OAuth2/数据库凭据等敏感值应通过环境变量或 Secret 注入；当
`auth.enabled=true` 且缺少 `JWT_SECRET` 时启动校验会失败。服务发现通过
`registry.kind` 选择 `direct`、`static`（`registry.nodes`）或 `dns`
（`registry.dns_name`，适用于 K8s Headless Service）；客户端通过
`internal/pkg/client` 统一接入超时、重试、熔断和 trace/metadata 透传。

## 示例

`example/` 提供两个无需数据库的最小 wsx 回显示例（说明见
[example/README.md](example/README.md)）：

```bash
# 终端 1：Kratos HTTP 回显服务，默认 127.0.0.1:18080，路径 /ws
go run ./example/echo-server

# 终端 2：发送 AUTH、二进制消息与 echo 文本事件并等待回显
go run ./example/echo-client
```

预期输出：

```text
binary echo: type=100 payload="{\"hello\":\"wsx\"}"
event echo:  event=echo payload=hello-text
```

`echo-client` 也兼容主模板服务，dev 环境默认 HTTP `:8000`、路径 `/ws`：

```bash
go run ./example/echo-client -url ws://127.0.0.1:8000/ws -token demo-token
```

## WebSocket（wsx）

模板通过 `github.com/jiaqinglv/wsx` 提供 WebSocket 服务能力：

- 依赖在 `go.mod` 中以伪版本固定到 wsx v2.3.0 之后的 main 提交（`971255f`，
  含 v2.3.0 与 gin 依赖 CVE 修复；wsx 模块路径未带 `/v2`，Go 模块校验不接受
  直接引用 v2 tag；wsx 发布合规版本后可改为正式版本）。
- `internal/server/ws.go` 将 `ws.Server` 适配为 Kratos `transport.Server`
  （经 `wsx/adapters/kratos` 的 `MountedServer`/`StartHandlerOnly` 运行，不绑定
  内部监听端口），并通过 `srv.Handle` 将升级入口注册到 Kratos HTTP 的 `ws.path`
  （默认 `/ws`）。该路由只经过 HTTP filter 链，不经过 Kratos 一元 service
  middleware（Bearer 鉴权、限流、幂等、超时、追踪/慢日志与统一响应信封）。
  对外监听由 Kratos HTTP 承担；仓库内未配置 TLS，生产 TLS 需在 Ingress/网关
  终止。`ws.addr` 仅用于满足 wsx 配置校验（默认 `127.0.0.1:0`，主机须为
  `localhost`/回环 IP；handler-only 模式不会绑定监听）。
- 认证复用 `auth.Verifier`：客户端发送 wsx AUTH 帧中的 token，按现有 JWT/Session/
  OAuth2 校验器验证，成功后用 `Principal.Subject` 设置 wsx 客户端名；连接存活
  期间不会重新校验令牌过期/撤销。本地 `dev`/`test` 默认 `ws.default_accept_auth:
  true` 方便联调，生产默认拒绝并要求 token；`auth.enabled=true` 时必须为 `false`
  （启动校验拒绝该组合，`NewWSServer` 在 auth 启用时也会忽略该值）。
- 示例回调 `echoWSBinary` / `echoWSText` 位于 `internal/server/ws.go`，二进制
  处理器通过 `SetOnBinaryMessage` 注册（wsx v2.3.0 起替代公开字段
  `OnBinaryMessage`），实际项目可替换为业务 handler（空间广播、消息路由等）。
- 内置 wsx Space 示例：`internal/service/ws_space.go` 的 `WSSpace`（`NewLobbyWSSpace`
  创建 `lobby`，`WSSpaceAuth` 默认要求已认证）；认证成功后自动加入，二进制消息头
  120 广播给空间内其他成员。Space 属 WebSocket 运行时状态，由 service 层持有并由
  Wire 注入 `WSServer`，不会进入 biz/data。详见
  [WebSocket API 方案](docs/ws-api.md) 与
  [wsx WebSocket 集成](docs/wsx.md#space-示例lobby)。
- 停机时 `ShutdownStreams` 使新的 `/ws` 请求/升级返回 503；已建立的 wsx 连接
  由 `WSServer.Stop`/`ws.Server.Stop` 关闭（`streamLifecycleFilter` 只覆盖升级
  请求处理器生命周期）。

完整架构、配置、认证流程、示例与常见问题见
[wsx WebSocket 集成](docs/wsx.md)；配置项另见
[`docs/configuration.md`](docs/configuration.md) 的 `ws` 小节。单元测试见
`internal/server/ws_test.go`、`internal/server/ws_edge_test.go`、
`internal/server/ws_transport_test.go`、`internal/server/ws_space_test.go` 与
`internal/service/ws_space_test.go`，端到端测试见 `test/integration/ws_test.go`。

## 本地编排与部署

启动 PostgreSQL、Redis、Jaeger 和应用：

```bash
docker compose up --build
```

K8s 清单位于 `deploy/k8s/`（`kustomization.yaml`、StatefulSet、Service、
Headless Service、ConfigMap），已配置非 root、只读根文件系统、
liveness/readiness 探针；StatefulSet Pod ordinal 通过 Downward API 注入
唯一 `SNOWFLAKE_NODE`；数据库 DSN 与 JWT 密钥通过
`kratos-layout-secrets` Secret 注入。

## Docker

```bash
docker build -t <your-image-name> .
docker run --rm -p 8000:8000 -p 9000:9000 \
  -e APP_ENV=prod \
  -e DATABASE_SOURCE='postgres://user:password@host:5432/test?sslmode=disable' \
  -e JWT_SECRET='change-me' \
  -v </path/to/your/configs>:/data/conf \
  <your-image-name>
```
