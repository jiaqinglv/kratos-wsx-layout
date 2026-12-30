# 测试体系与测试接缝设计审查
审查基线：`HEAD` 为 `965c738`（`docs: 补充存储与文件模块文档及代码注释`），审查日期 2026-12-20；工作树包含后续未提交修复批次，状态与行号按当前工作区核对。
下文路径均相对仓库根目录，行号基于当前工作区；覆盖率统计基于工作区已有的
`coverage.out` / `coverage.filtered.out`。本次仅更新本文档，不修改代码、测试、配置、
生成物或其他文档。
## 1. 现状与设计意图
### 1.1 测试分层与运行入口
模板把测试分成六类，入口由 `Makefile` 和 CI 固定：

| 层级 | 测试位置 | 依赖与替身 | 设计意图 |
|---|---|---|---|
| `biz` 单元 | `internal/biz/*_test.go` | 内存 `fakeTodoRepo`、手工构造 `Todo`/`TodoFilter` | 验证领域校验、过滤树、排序、分页和用例透传；不碰存储 |
| `service` 单元 | `internal/service/*_test.go` | 另一份内存 `fakeTodoRepo`、fake gRPC stream | 验证 DTO ↔ DO、`filtering`/`ordering`/`pagination`、`fieldmask.Update`、更新掩码和错误映射 |
| `data` 单元 | `internal/data/*_test.go` | 内存 SQLite + 真实 Ent，手工 DDL（`internal/data/todo_test.go:19-43`）；`newData` 注入 `openSQL`/`newEntClient` | 在存储边界验证仓库、事务、错误映射和连接/清理失败路径 |
| `server` 单元 | `internal/server/*_test.go` | `httptest`、fake stream、fake transport、`noop.NewTracerProvider`、fake health checker、本地 `LocalStore`+`file.HTTPHandler` | 验证中间件顺序、超时豁免、恢复、信封、流生命周期、健康检查、重定向、安全响应头、OpenAPI 内嵌及文件处理器经 server Filter 挂载 |
| `internal/pkg` 单元 | 各包同目录 `*_test.go` | `miniredis`、fake `database/sql/driver`、`httptest`（含假 S3 TLS 服务端）、本地临时目录、fake HTTP/SMTP/store、可控 HTTP 传输 | 以离线方式验证封装契约、取消、错误分支和并发行为；新增 `file`、`storage/s3`、`client` 超时/重试体上限、`health` 残留探针、`logger`/`metrics` redirect 指标、`i18n` 目录一致性、`redirect` 与 `conf` 测试 |
| 集成 | `test/integration/*_test.go`（`//go:build integration`） | 内存共享缓存 SQLite + 统一 DDL helper + 真实 `data`/`biz`/`service`/`server` + 真实 HTTP/gRPC 监听端口 | 端到端验证 HTTP、gRPC、生成客户端、SSE/WebSocket、幂等、事务回滚、本地化，以及真实仓库/服务的共享契约测试 |
| 容器集成 | `test/integration/containers_test.go`、`test/integration/minio_containers_test.go`（`//go:build integration && containers`） | `testcontainers-go` 启动 `postgres:16-alpine`、`redis:7-alpine`、固定版本 MinIO（无 Docker 跳过） | 验证 PostgreSQL 手工建表、schema 元数据与仓库/事务契约、Redis cache/lock 真实连接，以及真实 S3Store 契约（Bucket/CRUD/List/预签名 GET） |

运行入口的现状：

- `make test`：`go test -race -coverprofile=coverage.out -covermode=atomic ./...`，
  然后用 `grep -v` 过滤路径并计算总语句覆盖率，默认 `COVERAGE_MIN=100`
  （`Makefile:96-103`）。
- `make test-integration`：`go test -race -tags=integration ./test/integration/...`
  （`Makefile:105-108`）。
- `make test-containers`：`go test -v -race -tags='integration containers' ./test/integration/...`
  （`Makefile:110-113`）。
- CI 依次执行生成物漂移、lint、ConfigMap/K8s/Compose 校验、OpenAPI、golangci-lint、
  构建，再运行 `make test`、integration 和 containers 三条命令
  （`.github/workflows/go.yml:45-84`）。
- 当前测试规模为 161 个测试文件、949 个 `func Test*`；测试代码 55,519 行，非测试 Go
  代码 34,588 行。`time.Sleep` 出现 62 次、分布在 31 个文件，`time.After` 出现 125 次，
  `t.Parallel` 仍为 0。新增模块测试规模：`internal/pkg/file` 1,044 行、
  `internal/pkg/storage/s3_test.go` 915 行、`internal/pkg/i18n` 357 行、
  `internal/pkg/redirect` 93 行、`internal/conf` 4 个测试文件共 289 行。
- 现有 `coverage.filtered.out` 报告的过滤后总覆盖率为 100.0%；原始 `coverage.out`
  中仍有 325 条 `cmd/` 记录与 7 条 `internal/data/ent/schema/` 记录被过滤掉。
- 单元测试主要依靠包内白盒测试访问未导出函数/字段（例如 `newData`、`buildTodoFilter`、
  `consumer.seen`、`HTTPHandler.field`）；`test/integration` 通过构建标签隔离，普通
  `go test ./...` 不会运行。
### 1.2 测试接缝清单与注入方式

| 接缝 | 位置 | 注入方式 | 生命周期/风险 |
|---|---|---|---|
| `dataOptions.openSQL` | `internal/data/data.go:50-59` | 包内结构体字段，经未导出 `newData` 传入；测试用 `defaultDataOptions()` 后替换 | 局部状态、无并发污染，是当前较好的 seam 范式 |
| `dataOptions.newEntClient` | `internal/data/data.go:52`、`internal/data/extra_test.go:180-186` | 同上，用 fake 构造失败验证 DB 已关闭 | 局部状态，显式清理 |
| `dnsLookupHost` | `internal/pkg/registry/registry.go:167-169` | 包级函数变量；所有 `DNS` 实例共享 | 全局可变状态；测试保存/恢复；修改影响同进程全部实例，不能并行 |
| `crypto.randomReader`、`generateRSAKey` | `internal/pkg/crypto/crypto.go:73,76` | 包级变量；测试替换为失败 reader/函数 | 全局可变状态；`docs/packages/crypto.md` 明确说明不并发安全 |
| `random.reader` | `internal/pkg/random/random.go:39` | 包级 `io.Reader`；`random_test.go:14` 的 `withFailingReader(t)` + `t.Cleanup` | 有显式 cleanup helper，但仍限制并行 |
| `auth.randRead`、`verify.digitsGenerator` | `internal/pkg/auth/session.go:12`、`internal/pkg/verify/verify.go:16` | 包级函数变量；测试保存后 `defer` 恢复（原 `verify.randInt` 已改为 `digitsGenerator`） | 全局可变状态；各测试自行恢复，无统一 helper |
| `idgen.timeNowMillis`、`newUUIDv7` | `internal/pkg/idgen/snowflake.go:13`、`internal/pkg/idgen/uuid.go:10` | 包级变量；测试直接赋值 | `TestSnowflakeEpochValidation`（`idgen_extra_test.go:18-23`）在断言失败路径上来不及恢复；`timeNowMillis` 与每实例 `nowMillis` 并存 |
| `pool.newAntsPool`、`submitToPool` | `internal/pkg/pool/pool.go:58-62` | 包级函数变量；测试替换 overload/submit 失败 | 全局可变状态；`pool_fix_test.go:150-155` 仍手工恢复，其他测试多用 `defer` |
| `storage` 文件操作接缝 | `internal/pkg/storage/storage.go:63-77` | `absPath`、`createTempFile`、`closeTempFile`、`renameFile`、`statFile`、`lstatFile`、`openFile` 均为包级变量；`seamOverridden`（`storage.go:81-83`）用反射判断是否替换 | 全局可变状态；被替换时回退到直接路径调用，绕过 `os.Root` 的 TOCTOU 保护；`seam_test.go:12-73` 断言后手工恢复而非 `defer` |
| `file.Service.newUUID` | `internal/pkg/file/file.go:90,128`、`file_test.go:380` | 实例字段；测试替换熵源失败 | 局部状态，不污染其他实例，是新增模块中的正面范式 |
| `storage.S3Store.backend` | `internal/pkg/storage/s3.go:60-97`、`s3_test.go:19-92` | 实例持有 `s3Backend` 接口；单测用 `fakeS3Backend`，集成替身用 `fakeS3Handler` + `httptest.NewTLSServer` | 局部状态；fake backend 与 fake HTTP 服务端只能覆盖抽象层/有限 S3 协议行为，未验证真实 MinIO SDK 交互 |
| `health.probeTimeout` | `internal/pkg/health/health.go:15` | 包级时长变量；测试改为 20/25/30ms 或 1s | 全局可变状态；并发健康检查与测试修改可能竞争 |
| `configx.envJSONMarshal`、`envCompoundKeys` | `internal/pkg/configx/env.go:16,75` | 包级变量/闭包；测试替换 JSON marshal | 全局可变状态 |
| `metrics`/`tracing` 工厂变量 | `internal/pkg/metrics/metrics.go:22-26`、`internal/pkg/tracing/tracing.go:17` | 包级函数变量；测试替换构造失败 | 全局可变状态 |
| `lock.newToken`、`mail.generateMIMEBoundary`、`mail.jsonMarshal` | `internal/pkg/lock/lock.go:22`、`internal/pkg/mail/mail.go:253`、`internal/pkg/mail/sms.go:40` | 包级函数/变量；测试保存后恢复 | 全局可变状态；属于为覆盖率分支新增的 seam |
| `SMTPSender.dialContext` | `internal/pkg/mail/mail.go:114-115`、`internal/pkg/mail/smtp_test.go:307,343` | 实例字段；测试注入 fake dialer | 局部状态，隔离性较好 |
| HTTP/gRPC 流与 tracker | `internal/server/http.go:89`、`internal/server/shutdown.go:101-112`、`internal/server/shutdown_extra_test.go:29-36` | 包级默认 tracker 与 `resetDefaultStreamTracker(t)`（`t.Cleanup` 恢复） | 包级状态；流生命周期测试串行执行，`ShutdownStreams()` 为包级全局入口 |
| `sql.Register("sqlite3")` | `test/integration/harness_test.go:31-35` | 集成包 `init()` 注册 | 全局 `database/sql` 注册；当前 `NormalizeDatabaseDriver` 将 `sqlite3` 规范为 `DeviceName: "sqlite"`，该注册对 `data.NewData` 实际不生效，注释容易误导维护者 |

### 1.3 生成代码、DDL 与 CI 的现状
- 生成物：`make api`（`Makefile:18-26`）生成 protobuf/HTTP 桩代码和 OpenAPI 包装并同步内嵌
  文档；`make config`（`Makefile:13-16`）生成配置 proto；`make generate`
  （`Makefile:38-43`）运行 Wire、`go generate`（Ent 与 mockgen）和 `go mod tidy`；
  CI 用 `make all` + `git status --porcelain` 做漂移检查（`.github/workflows/go.yml:45-48`）。
  `TestOpenAPISpec` 和 `TestOpenAPIEnvelopeSchemas` 校验内嵌 OpenAPI，集成测试验证生成的
  HTTP/SSE/WebSocket 客户端（`test/integration/http_client_test.go:16-121`）。
- mock：只有 `internal/biz/todo.go:297` 的 `//go:generate`，产出
  `internal/biz/mocks/mock_todo.go`；`internal/biz/mock_repo_test.go` 仅用 mock 验证
  `GetTodo` 一次调用，其余层测试主要使用手写 fake。
- DDL：模板明确不提供 migrations/自动建表（`AGENTS.md`、
  `internal/data/ent/schema/todo.go`）。集成测试已统一到 `test/integration/ddl.go:14-57`
  这一份按方言生成的 DDL 来源（SQLite/PostgreSQL），被
  `test/integration/harness_test.go:66`、`test/integration/ddl_test.go:10-116` 与
  `test/integration/containers_test.go:75` 共用；`TestTodoDDLMatchesEntSchemaSQLite` 校验
  SQLite 实际列/默认值/索引，`assertPostgresTodoSchema`
  （`containers_test.go:90-163`）校验 PostgreSQL 列/长度/非空与索引。
  但 `internal/data/todo_test.go:19-43` 仍保留一份独立的 SQLite DDL 拷贝；Ent schema 与
  `internal/data/ent/migrate/schema.go` 仍是另一份字段/索引描述，没有自动对照断言。
- 容器测试：`TestPostgresManualSchema`（`containers_test.go:60-88`）在手工 schema 校验后
  运行 `runTodoRepoContract` 与 `runTodoTxContract`；`TestRedisCacheAndLock`
  （`containers_test.go:165-198`）验证 Redis cache/lock 基础行为。没有 MySQL 或 MinIO
  容器测试。
- CI：单元测试、集成测试、容器集成均带 `-race`；没有显式 `-timeout` 和 `-count=1`
  （`Makefile:99,108,113`、`.github/workflows/go.yml:78,81,84`）。容器用例在
  `GenericContainer` 失败时 `t.Skipf("skipping container test: docker/testcontainers unavailable: %v", err)`
  （`containers_test.go:34-37`），所有启动/拉取/超时错误都会跳过；cleanup 终止错误已改为
  `t.Errorf`（`containers_test.go:38-44`）。
- 配置/部署校验：新增 `scripts/check-configmap`、`scripts/check-k8s`、
  `scripts/check-single-config` 与对应 `Makefile:69-94` 目标；CI 运行前两者与
  `kubectl kustomize`、`docker compose config`（`.github/workflows/go.yml:55-64`），
  `check-single-config` 未接入 CI。脚本本身没有测试。
- 环境依赖：绝大多数单元测试离线；集成测试使用本机临时端口；容器测试依赖 Docker 与
  外网镜像拉取。测试文件大量使用真实时间/真实 localhost/HTTP 端口，没有 `t.Parallel`。
### 1.4 关键设计行为的覆盖矩阵

| 行为 | 现有覆盖 | 主要缺口 |
|---|---|---|
| HTTP/gRPC CRUD 生命周期 | `test/integration/http_test.go`、`grpc_test.go`、`http_client_test.go` | 不经过 `cmd/kratos-wsx-layout` 装配；`file.HTTPHandler` 未接入 server 集成链 |
| AIP filter/order/pagination | service 单测 + `test/integration/contract_test.go` 的 `TestTodoServiceContractFilterOrderPaginationAndUpdateMask` + SQLite/Postgres 仓库契约 | biz/service 两份 fake 仍各自维护校验/排序逻辑；契约套件未跑在 fake 上，也未跑在 MySQL |
| 更新掩码与零值更新 | service 单测 + HTTP/gRPC 集成 + 服务/仓库契约 | fake 校验与真实仓库校验仍并存，契约不覆盖所有值组合 |
| 软删除与状态映射 | data SQLite 单测、HTTP/gRPC 集成、PostgreSQL 仓库契约 | MySQL/其他方言未验证；SQLite 类型宽松仍可能掩盖约束差异 |
| 幂等键（HTTP/gRPC 共享 Store） | 单测 + HTTP 集成 `features_test.go` | 集成只测 HTTP 单端；未在生产装配下验证双端共享 |
| 统一响应信封与错误本地化 | `i18n` 单测 + server `transport_extra_test.go` + HTTP/gRPC 集成 | 未覆盖启用 auth/rate limit/metrics/tracing 的生产组合；嵌入式目录与 proto reason 无完整性校验；`file`/`redirect` 仅局部测试 |
| SSE/WebSocket 流与停机取消 | `http_client_test.go` + server shutdown 单测 | 集成未走生产 `BeforeStop`/`ShutdownStreams`；流测试的 deadline 统一依赖 `testContext` |
| 健康检查/readiness | health 单测、server `grpc_health_test.go`、features `/readyz` | 集成 `waitReady` 不检查 `/readyz`/gRPC health；Redis 探针只在 provider 中装配 |
| 事务 `WithTx`/Ent 与受管 SQL 绑定 | data SQLite 单测 + HTTP 回滚集成 + SQLite/Postgres `runTodoTxContract` | Postgres 事务契约已覆盖基础提交/回滚，未覆盖受管 SQL 并发/隔离级别 |
| 数据库连接池/驱动/错误映射 | data 单测（fake opener/SQLite） + Postgres 容器契约 | `openSQL` seam 未覆盖真实 MySQL 驱动行为；MySQL 无容器测试 |
| 认证/限流/Metrics/Tracing | 各包单测 + server 中间件构造测试 | 无生产 `wireApp` 组合测试；集成未启用 auth/限流 |
| Scheduler/MQ 生命周期 | job/mq 单元测试 | `cmd/kratos-wsx-layout` 装配、停机清理顺序无测试 |
| 手工 DDL 与 Ent schema 一致性 | 集成统一 DDL + SQLite/Postgres schema 断言 | `internal/data` 仍拷贝 DDL；断言未逐字段比对 Ent schema/默认值；MySQL 未覆盖 |
| 生成代码/文档/配置漂移 | CI `make all` + `git status`、OpenAPI 单测、`check-configmap`/`check-k8s` | 覆盖率门禁排除整个 `cmd/` 与 `ent/schema/`；脚本无单测；文档/i18n 目录无一致性测试 |
| 文件上传下载与 S3 | `internal/pkg/file/*_test.go`、`internal/pkg/storage/s3_test.go`、`internal/server/file_http_test.go`、`test/integration/minio_containers_test.go` | server Filter 挂载与 MinIO 基本契约已补（容器无 Docker 跳过）；仍未接入生产 server/Wire/conf；无签名/分片/预签名 PUT 验证 |
| 重定向错误 | `redirect_test.go` + server `redirect_test.go` + `i18n_test.go` | 仅单测/httptest，未在真实 HTTP 集成链及生成客户端行为中验证 |
| 异常/取消/超时契约 | 大量包内单测、部分集成超时 | 真实 sleep/短超时和全局 seam 使结果受调度影响 |
| 错误分支与防御分支 | 100% 过滤后语句覆盖率 | 覆盖率不能证明契约；测试大量访问私有字段 |

## 2. 问题清单

| ID | 严重度 | 状态 | 主题 |
|---|---|---|---|
| TEST-01 | 高 | 部分修复 | 覆盖率门禁排除范围过宽，手写启动/装配与 schema 代码不受约束 |
| TEST-02 | 高 | 未修复 | 集成测试手工装配，未覆盖生产 `cmd/kratos-wsx-layout` providers/Wire/main 与完整配置 |
| TEST-03 | 高 | 部分修复 | 真实仓库、biz fake、service fake 三套过滤/排序/校验逻辑分裂，contract test 未覆盖 fake 与全部实现 |
| TEST-04 | 高 | 部分修复 | 手工 DDL 仍有两份来源，PostgreSQL 契约已补但默认生产数据库路径与 MySQL 覆盖仍不足 |
| TEST-05 | 中 | 未修复 | 包级全局测试 seam 使测试只能串行，清理路径脆弱，失败会泄漏状态 |
| TEST-06 | 中 | 未修复 | 真实 sleep/短超时与调度竞态使测试慢且可能 flaky，部分断言偏弱 |
| TEST-07 | 中 | 部分修复 | 集成测试 deadline 已统一，但 ready 检查与 `Start` 早错仍未覆盖 |
| TEST-08 | 中 | 部分修复 | testcontainers 仍对全部错误静默跳过，CI 仍重复执行整套集成测试 |
| TEST-09 | 中 | 未修复 | 100% 覆盖率驱动下白盒分支测试膨胀，绑定私有实现并抬高维护成本 |
| TEST-10 | 高 | 部分修复（新增） | `file.HTTPHandler` 已补 server 挂载测试，但仍未接入生产路由/鉴权限流超时 i18n 与真实监听端口 |
| TEST-11 | 高 | 部分修复（新增） | S3 已补真实 MinIO 容器契约测试（无 Docker 跳过），仍缺配置校验与启动装配 |
| TEST-12 | 中 | 未修复（新增） | 容器测试覆盖仍有限（仅 Postgres 仓库契约与 Redis 基础 cache/lock），条件跳过掩盖环境故障 |
| TEST-13 | 中 | 部分修复（新增） | i18n 目录/枚举一致性已覆盖；配置/部署脚本与生成物本地校验测试仍缺 |

### TEST-01 [高] 覆盖率门禁排除范围过宽，手写启动/装配与 schema 代码不受约束
**状态**：部分修复。过滤规则已从宽泛的路径片段收敛为带模块前缀的路径规则，并保留 `*.pb.go` 排除，但仍按目录排除了整个 `cmd/` 与 `internal/data/ent/`（含手写 `ent/schema/`），核心盲区仍在。

**证据**

- `Makefile:100` 的过滤正则为
  `^github\.com/go-kratos/kratos-layout/(api/|cmd/|internal/data/ent/|.*mocks/)|\.pb\.go:`。
  它仍排除了整个 `cmd/`、整个 `internal/data/ent/`（含手写的
  `internal/data/ent/schema/`）和整个 `api/`。
- 当前 `coverage.out` 中仍有 325 条 `cmd/` 记录、7 条 `internal/data/ent/schema/` 记录，
  全部在过滤后消失；`cmd/openapi-envelope/main_test.go` 有 401 行测试且由 `make test`
  实际执行，但其覆盖率同样被门禁排除。
- `cmd/kratos-wsx-layout/providers.go` 有 233 行手写 provider 代码，`cmd/kratos-wsx-layout/wire.go` 有 49 行
  装配定义，`cmd/kratos-wsx-layout/main.go` 有 156 行入口/配置加载代码，`cmd/kratos-wsx-layout` 下没有任何测试
  文件；`internal/data/ent/schema/` 的 schema 代码同样不在门禁内。

**影响**

`newAuthVerifier`、`newHealthChecker`（含 Redis 探针）、`newScheduler`、`newMQServer`、
`newTaskPool`、`newLocker`、清理函数顺序以及 `wireApp` 的依赖装配都可以回归而 `make test`
仍显示 100%。模板用户会把这个 100% 当作“全仓已覆盖”，但关键启动/装配路径是门禁盲区；
把整目录按前缀排除也会掩盖日后放入 `cmd/` 或 `ent/schema/` 的业务逻辑。

**建议**

把排除规则收窄到确定的生成文件和生成目录（例如 `*.pb.go`、生成的 Ent 文件但保留
`schema/`、`internal/biz/mocks/`、`wire_gen.go`），保留 `cmd/kratos-wsx-layout/providers.go`、
`main.go`、`cmd/openapi-envelope` 与 `internal/data/ent/schema/` 的覆盖率要求；为
`cmd/kratos-wsx-layout` 增加 provider/wire smoke 测试，或把 provider 逻辑迁到可单测的包；明确
“100% 仅指过滤后的单元测试语句覆盖率”，不要把它当作端到端质量结论。
### TEST-02 [高] 集成测试手工装配，未覆盖生产 `cmd/kratos-wsx-layout` providers/Wire/main 与完整配置
**状态**：未修复。集成 harness 仍直接手工构造分层对象，`cmd/kratos-wsx-layout` 仍无测试包。

**证据**

- `test/integration/harness_test.go:72-104` 直接执行 `data.NewData`、
  `biz.NewTodoUsecase(data.NewTodoRepo(d))`、`service.NewTodoService(usecase)`、
  `server.NewHTTPServer/NewGRPCServer`，并未调用 `wireApp` 或 `cmd/kratos-wsx-layout/providers.go`。
- 传入的 `conf.Bootstrap` 只有 `Server`、`Security`、`Idempotency` 三段
  （`harness_test.go:91-101`），认证、限流、Metrics、Tracing、Redis、Scheduler、MQ、
  S3/file 均未启用；测试传入 `noop.NewTracerProvider()`、`nil` exporter、`nil` verifier，
  健康检查只注册了 database 探针（`harness_test.go:102-104`）。
- `cmd/kratos-wsx-layout` 没有测试包；`cmd/kratos-wsx-layout/wire_gen.go` 的装配/清理顺序、`main.go`
  （`cmd/kratos-wsx-layout/main.go:43-155`）的配置加载/校验/日志级别热更新链路没有集成测试覆盖。
  `TestConfigsLoadAndValidate`（`internal/conf/configs_test.go:13-47`）只验证配置
  scan/validate，不验证配置到运行中 server 的装配。

**影响**

集成测试确实覆盖了 `data`、`biz`、`service`、`server` 的方法调用，但没有验证“模板用户
真正会运行的进程”。生产中的共享幂等 Store、HTTP/gRPC 同一 Store、认证白名单、健康探针
（DB+Redis）、Scheduler 与 MQ 作为 `transport.Server` 的启动/停机、Wire 清理顺序、
BeforeStop 调用 `server.ShutdownStreams()`、环境变量配置加载等只有在生产装配中才存在的
缺陷无法被现有集成测试发现。

**建议**

增加一个轻量的 `cmd/kratos-wsx-layout` 启动/装配 smoke 测试：用临时 SQLite 配置构造
`conf.Bootstrap`，调用 `wireApp` 或抽出的 `newAppDependencies`，验证两端服务、共享
Store、provider 错误分支与 cleanup 顺序；同时为 `newAuthVerifier`、`newHealthChecker`、
`newScheduler`、`newMQServer`、`newTaskPool`、`newLocker` 增加针对配置组合的单元测试。
保留现有黑盒 harness，但让它至少在一种“接近生产配置”的组合下运行（启用 auth/rate limit/
metrics/idempotency 的共享短路），并断言配置加载失败时的错误路径。
### TEST-03 [高] 真实仓库、biz fake、service fake 三套过滤/排序/校验逻辑分裂，contract test 未覆盖 fake 与全部实现
**状态**：部分修复。新增了真实 SQLite/PostgreSQL 仓库契约与真实分层服务契约测试，但 biz/service 两份 fake 及其校验/排序实现仍然保留，未纳入同一契约套件。

**证据**

- 新增 `test/integration/contract_test.go`：
  - `TestTodoRepoContractSQLite`（`:28-31`）与 `TestTodoTxContractSQLite`（`:33-36`）
    调用 `runTodoRepoContract`（`:40-358`）与 `runTodoTxContract`（`:361-398`），覆盖 CRUD、
    过滤树（AND/OR/NOT、全部字段、空节点）、排序与 tie-break、分页、更新补丁、非法
    option 与软删除错误映射；
  - `TestTodoServiceContractFilterOrderPaginationAndUpdateMask`（`:415-639`）直接在真实
    `data/biz/service` 分层上验证 AIP filter/order/page_token/hasMore 与更新掩码；
  - `test/integration/containers_test.go:86-87` 将同一套仓库/事务契约跑在 PostgreSQL
    容器上。
- 但领域过滤/排序仍存在独立实现：
  1. 真实仓库 `internal/data/todo.go` 的 `buildTodoFilter`/`buildTodoOrders`；
  2. `internal/biz/todo_test.go:145` 的 `validateTestTodoFilter` 与 `:228` 的
     `compareTodoOrder`；
  3. `internal/service/todo_test.go:137` 的 `validateServiceTodoFilter` 与 `:221` 的
     `compareTodoOrder`。
- 名为 `TestFakeTodoRepoMatchesRepositoryContract` 的测试
  （`internal/biz/todo_test.go:639-715`）仍只调用 `newFakeTodoRepo()`，没有构造真实
  `data` 仓库，也没有跨实现比较；`internal/data` 中没有任何测试引用 fake。
- 集成测试的契约套件尚未在 biz/service fake 上复用同一套用例，fake 仍可能在真实仓库
  行为变化后继续通过自身测试。

**漂移风险表**

| 维度 | 真实仓库行为 | fake 行为 | 风险 |
|---|---|---|---|
| 字符串比较 | 取决于数据库 collation/ORDER BY | Go `strings.Compare` 字节序 | Postgres/MySQL 结果可能不同 |
| 时间比较 | 数据库 timestamp/时区/精度 | Go `time.Time` 比较 | 边界/时区可能漂移 |
| 非法过滤/排序 | `buildTodoFilter`/`buildTodoOrders` 校验并返回 BadRequest | 两套 fake 各自手写校验 | 修改真实校验时 fake 可能不跟随 |
| 软删除/错误映射 | 仓库隐藏 deleted、映射 not found | fake 自己实现隐藏与错误 | 行为差异被单层测试掩盖 |

**影响**

真实 SQL 语义与 fake 的 Go 内存语义仍可能分别漂移；修改 `data` 的错误映射、软删除过滤或
`id` 兜底排序时，`service`/`biz` 测试仍使用自己的 fake 而不会失败。两份约 200 行的 fake
及各自校验器继续增加维护成本，新增契约测试虽缓解了真实仓库与分层服务的风险，但尚未
消除跨实现分裂。

**建议**

将 `runTodoRepoContract` 提取为可复用契约套件（不依赖 SQLite 初始化），除真实仓库外
也在 biz/service fake、未来 MySQL/其他存储实现上运行同一组用例；删除 fake 中重复的校验
实现，改为复用领域层的校验/匹配 helper，或把测试 fake 收到共享的 `internal/testutil`
（仅测试包使用）；生成 mock 只用于调用次数/参数断言，不承担语义契约。
### TEST-04 [高] 手工 DDL 仍有两份来源，PostgreSQL 契约已补但默认生产数据库路径与 MySQL 覆盖仍不足
**状态**：部分修复。集成测试的 SQLite/PostgreSQL DDL 已统一到 `test/integration/ddl.go`，
PostgreSQL 容器测试开始执行真实仓库/事务契约并检查 schema 元数据；但 `internal/data`
仍保留独立 DDL 拷贝，MySQL 无容器测试，schema 一致性仍是人工常量断言。

**证据**

- 集成 DDL 统一：`test/integration/ddl.go:14-57` 定义 `todoTitleMaxLen`/`todoContentMaxLen`
  与按方言生成 `todoDDLStatements`，被 `harness_test.go:66`（SQLite）、`ddl_test.go:10-116`
  （SQLite 元数据校验）和 `containers_test.go:75`（PostgreSQL）共用。
- `internal/data/todo_test.go:19-43` 仍保留独立的 `todoSchemaSQL` 与 `createTodoSchema`；
  `internal/data/data_extra_test.go` 与 `extra_test.go` 多处调用该本地 helper，与
  `test/integration/ddl.go` 没有共享来源。
- `TestPostgresManualSchema`（`containers_test.go:60-88`）已运行
  `runTodoRepoContract`（`:86`）与 `runTodoTxContract`（`:87`），
  `assertPostgresTodoSchema`（`:90-163`）检查列存在、`title`/`content` 最大长度、全部
  `NOT NULL` 与两个索引名；但它查询了 `data_type` 却未断言列类型/默认值，也未与 Ent
  schema 或 `internal/data/ent/migrate/schema.go` 自动比对。
- `ddl_test.go` 只校验 SQLite 实际列类型/默认值/索引是否等于硬编码期望，不验证
  PostgreSQL 相同断言，也不验证 Ent schema 与两份测试 DDL 同步。
- `configs/config.yaml` 默认驱动为 `postgres`，但 MySQL 除驱动别名/占位符单元测试外
  没有容器测试；SQLite 的 `VARCHAR(200)` 不强制长度，因而 SQLite 集成无法发现
  MySQL/PostgreSQL 的超长/类型约束错误。

**DDL 漂移点对照**

| 漂移点 | 当前维护方式 | 后果 |
|---|---|---|
| 表结构/字段默认值 | `test/integration/ddl.go` + `internal/data/todo_test.go` + Ent schema/migrate | 新增字段仍需要改多处，单测与集成测试可能使用不同 schema |
| 索引 | `todo_status`/`todo_updated_at` 在集成 DDL、data 单测 DDL、Ent schema 重复 | 漏索引或新增索引时测试可能不跟随 |
| 类型与约束 | SQLite 宽松类型 vs Postgres 严格类型 | 只在 Postgres/MySQL 暴露的错误被 SQLite 掩盖；MySQL 未覆盖 |
| 方言 SQL/占位符 | 单测 fake driver + SQLite + Postgres 契约 | 默认生产 Postgres 仓库契约已覆盖基础路径，MySQL 与复杂方言 SQL 仍未覆盖 |

**影响**

PostgreSQL 基础仓库/事务行为现已验证，但 schema 漂移仍可能出现在 `internal/data`
单测建表与集成 DDL 之间；`assertPostgresTodoSchema` 未断言类型和默认值，索引/默认值
调整可能漏检；MySQL 仍没有任何真实连接或仓库契约测试。

**建议**

保持“无 migrations/自动建表”的模板约定，但把测试 DDL 收敛为按方言维护的单一测试数据
源（或从 `internal/data/ent/migrate` 的 Table 定义生成测试 DDL），并让 `internal/data`
单测复用同一 helper；在测试中自动比较实际表列/索引/默认值与 Ent schema 一致；补齐
PostgreSQL 的 `data_type`/默认值断言，并把 TEST-03 的 `TodoRepo` 契约套件同时跑在
MySQL testcontainer 上；在 SQLite/Postgres 测试中显式插入边界长度、时间、软删除数据，
覆盖方言差异。
### TEST-05 [中] 包级全局测试 seam 使测试只能串行，清理路径脆弱，失败会泄漏状态
**状态**：未修复。既有包级 seam 与手工恢复方式基本保持原样；新增 `file`/`storage.S3Store`
采用了实例局部 seam（正面改进），但未统一治理旧 seam，也未引入 `withSeam` 类 helper。

**证据**

- 全局 seam 仍分布在：`internal/pkg/registry/registry.go:167`（`dnsLookupHost`）、
  `internal/pkg/crypto/crypto.go:73,76`（`randomReader`、`generateRSAKey`）、
  `internal/pkg/random/random.go:39`（`reader`）、`internal/pkg/auth/session.go:12`
  （`randRead`）、`internal/pkg/verify/verify.go:16`（`digitsGenerator`）、
  `internal/pkg/idgen/snowflake.go:13` 与 `uuid.go:10`（`timeNowMillis`、`newUUIDv7`）、
  `internal/pkg/health/health.go:15`（`probeTimeout`）、
  `internal/pkg/storage/storage.go:63-77`（7 个文件操作函数变量）、
  `internal/pkg/configx/env.go:16,75`、`internal/pkg/pool/pool.go:58-62`、
  `internal/pkg/metrics/metrics.go:22-26`、`internal/pkg/tracing/tracing.go:17`；
  此外新增 `internal/pkg/lock/lock.go:22`（`newToken`）、
  `internal/pkg/mail/mail.go:253`（`generateMIMEBoundary`）与
  `internal/pkg/mail/sms.go:40`（`jsonMarshal`）。
- `internal/pkg/storage/seam_test.go:12-73` 仍在每个断言后手工恢复 seam，恢复代码不在
  `defer`/`t.Cleanup` 中；一旦 `t.Fatal` 触发，`absPath`、`closeTempFile`、`renameFile`、
  `statFile`、`openFile` 会保持被替换状态，污染同包后续测试。
- `internal/pkg/idgen/idgen_extra_test.go:18-23` 手工恢复 `timeNowMillis`，若第 20-22 行
  失败则恢复不到第 23 行；`internal/pkg/pool/pool_fix_test.go:150-155` 也手工恢复
  `submitToPool`（同包 `second_round_test.go:20-21` 则使用 `defer`）。`registry` 多个测试
  保存/恢复 `dnsLookupHost`（例如 `policy_test.go:43-47`、`:197-201`）。
- 现有测试中 `t.Parallel()` 数量仍为 0；`docs/packages/registry.md` 与
  `docs/packages/crypto.md` 已明确承认全局 seam 只适合串行测试。
- `storage` 的 `seamOverridden`（`storage.go:81-83`）在 seam 被替换时改走直接文件路径，
  绕开 `os.Root` 的 TOCTOU 安全路径。
- 正面变化：`file.Service.newUUID`（`file.go:90`）与 `s3Backend`（`s3.go:60-97`）为实例
  字段/接口注入，不污染同进程其他实例。

**影响**

模板用户新增并行测试或把测试放到同一进程的其他 goroutine 时会产生数据竞争/互相覆盖，
`-race` 会暴露真实问题；一次断言失败会让后续测试使用被替换的全局函数，造成级联失败或
假通过，定位成本高。`storage` 的 seam 还会让测试覆盖的代码路径与生产路径不同。当前
0 个并行测试也使 949 个测试只能串行执行，无法利用并行缩短 CI。

**建议**

默认采用实例/构造参数注入，而不是改包级变量：`dataOptions.openSQL`
（`internal/data/data.go:50-59`）、`file.Service.newUUID` 与 `s3Backend` 是正面范式；
把 `DNS` 的 lookup 函数变成实例字段（或在 `DNS` 上提供 test-only constructor），把
`randomReader`/`randRead`/`digitsGenerator`/时钟改为 `Options` 字段或每实例工厂；
`health` 增加 `CheckerOptions.ProbeTimeout`。对确实需要替换的系统调用（`storage`、
`lock.newToken`、`mail`）统一提供 `withSeam(t, ...)` helper，使用 `t.Cleanup` 恢复并加
串行保护/文档，禁止测试内手写“赋值—断言—恢复”；如必须保留包级 seam，建议用测试构建
标签隔离，避免污染生产可写全局状态。
### TEST-06 [中] 真实 sleep/短超时与调度竞态使测试慢且可能 flaky，部分断言偏弱
**状态**：未修复。测试规模增长后 `time.Sleep` 次数上升到 62 次（31 个文件），
`time.After` 125 次，`t.Parallel` 仍为 0，典型短超时/真实 sleep 用例仍在。

**证据**

- 全仓测试有 62 处 `time.Sleep`（31 个文件）、125 处 `time.After`、0 处 `t.Parallel`。
- `internal/pkg/lock/lease_test.go:198-220` 仍使用 30ms 锁 TTL 和 120ms 真实 sleep；生产
  `startRenewal` 的间隔是 `ttl/3`（`internal/pkg/lock/lock.go:262` 附近，约 10ms）。在
  `-race` 或高负载机器上，续租 goroutine 若延迟超过 30ms，锁会过期，测试直接失败。
  `lease_test.go:370` 也以 30ms sleep 检查续租是否停止。
- `internal/pkg/database/influxdb/public_test.go:550-616` 在 HTTP handler 中真实
  `time.Sleep(120ms/150ms)`（`:562`、`:597`），用 40ms 配置超时与 2s 调用超时断言流式/
  响应头超时；依赖真实墙钟和调度间隔。`internal/pkg/database/influxdb/db_test.go:181`
  等 fake reader 也用 `time.Sleep` 模拟慢读。
- `internal/pkg/mq/mq_test.go:101-125` 用 20ms/30ms sleep 等待 consumer 启动/去重；
  `internal/job/second_round_test.go:71-76,131-141` 用 30ms/20ms sleep 后
  `select default` 断言 Stop 尚未返回——若 goroutine 尚未被调度，断言会假通过；
  `internal/pkg/health/second_round_test.go:80`、`internal/pkg/mail/smtp_test.go:372`、
  `internal/pkg/cache/cache_test.go:89` 等也以 sleep 作为同步手段。
- 新增集成 harness 的 `waitReady` 仍以 `time.Sleep(10ms)` 轮询
  （`test/integration/harness_test.go:180`）。

**影响**

测试结果受 CPU 负载、`-race` 插桩和 CI 调度影响，偶发失败难以复现；弱断言（先 sleep
再检查“尚未发生”）不能在慢机捕获回归，却会在快机无意义地拖延测试。整套测试的墙钟时间
也被这些 sleep 放大。

**建议**

用 channel/barrier/回调钩子/可注入时钟替换同步 sleep（`MemoryLocker`、
`idempotency.Store`、`cache.MemoryStore` 已有 `now` 字段，可推广到 `health`/`lock` 测试
或通过构造器注入）；HTTP handler 用可关闭/可释放的 channel 控制响应阶段而不是
`Sleep(120ms)`；对确实需要真实计时器的少量测试使用明显宽松的上界并放到
`testing.Short()` 之外。少用“先 sleep 再 default select”的负向断言，改为等待某个明确
完成事件后再断言没有提前返回。
### TEST-07 [中] 集成测试 deadline 已统一，但 ready 检查与 `Start` 早错仍未覆盖
**状态**：部分修复。gRPC 本地化与流式生成客户端已改用带 deadline 的 `testContext(t)`，
但 `waitReady` 仍只探测 HTTP 列表接口，`Start` 早错仍延后到 cleanup 才读取，且存在无
deadline 的 `WithTx` 调用。

**证据**

- `test/integration/harness_test.go:157-163` 新增 `testContext(t)`，返回带
  `testTimeout`（5s）并在 cleanup 取消的 context。
- `test/integration/grpc_test.go:180` 的 `TestGRPCLocalizedErrorMessage` 已改为
  `grpcmetadata.NewOutgoingContext(testContext(t), ...)`；
  `TestGRPCWatchAndSyncStreams`（`:195`）使用 `testContext(t)`；
  `test/integration/http_client_test.go:57` 的流式客户端测试也使用 `testContext(t)`。
  但 `newTodoClient` 仍配置 `grpc.WithDefaultCallOptions(grpc.WaitForReady(true))`
  （`grpc_test.go:25`），未来新增用例若未显式传入带 deadline 的 context 仍可能长时间挂起。
- `test/integration/http_test.go:153` 的 `TestHTTPWithTxRollback` 仍使用
  `context.Background()`，没有测试级 deadline。
- `test/integration/harness_test.go:165-182` 的 `waitReady` 只轮询 GET
  `/v1/todos/list`，不检查 `/readyz`、gRPC health 或 `Start()` goroutine 的早期错误；
  `Start` 的错误只在 cleanup 时读取（`harness_test.go:120-145`）。`features_test.go:16-35`
  虽单独检查 `/readyz`，但不在 harness 就绪门禁中；集成测试仍未检查 gRPC health。
- 流式集成客户端测试依赖 `testContext(t)` 的 deadline，但没有额外断言流关闭/远端取消后
  的资源回收时机。

**影响**

服务端启动失败、gRPC 端口未监听或流式 handler 回归时，带 `WaitForReady(true)` 且无
deadline 的新调用会一直等待，直至 `go test` 默认包超时（10 分钟）或进程被 CI 终止；
`waitReady` 只确认 HTTP 路由可响应，不能保证 gRPC/健康探针/Redis 状态；`WithTx` 测试
在数据库挂起时也没有测试级超时。

**建议**

在测试辅助函数中强制每个 gRPC/HTTP 流调用都从 `context.WithTimeout` 派生（包括
`TestHTTPWithTxRollback` 与未来新增用例），可在 `newTodoClient` 包装默认 call option 或
提供 `testContext` 强制规范；`waitReady` 增加 `/readyz` 与 gRPC health（或至少等待
`grpc.DialContext` 成功）检查，并在服务 `Start` 返回早错时通过 channel 立即失败而不是
等到 cleanup；流式测试在 `t.Cleanup` 中确保客户端流关闭且带超时。
### TEST-08 [中] testcontainers 仍对全部错误静默跳过，CI 仍重复执行整套集成测试
**状态**：部分修复。容器 cleanup 终止错误已改为 `t.Errorf`，容器启动有 2 分钟上下文与
跳过原因前缀；但跳过条件仍覆盖所有启动/拉取故障，CI 重复执行普通集成测试，
`-timeout`/`-count=1` 与镜像固定仍未处理。

**证据**

- `test/integration/containers_test.go:34-37` 对所有 `testcontainers.GenericContainer`
  错误直接 `t.Skipf("skipping container test: docker/testcontainers unavailable: %v", err)`，
  包括 Docker 可用但镜像拉取失败、容器启动失败等 CI 环境故障；`:38-44` 的 cleanup 已将
  `container.Terminate(cleanupCtx)` 错误改为 `t.Errorf`（原问题部分修复）。
- CI 在 `make test` 后先跑 `-tags=integration`（`.github/workflows/go.yml:80-81`），再跑
  `-tags='integration containers'`（`:83-84`）；由于双标签也满足 `integration`，第二步会
  重复编译并运行全部非容器集成测试（当前 18 个集成测试中 16 个被重复执行），而不是只跑
  容器用例。`Makefile:110-113` 的 `test-containers` 同样如此。
- 三条命令（`Makefile:99,108,113`、`.github/workflows/go.yml:78,81,84`）都没有显式
  `-timeout` 或 `-count=1`，`postgres:16-alpine`/`redis:7-alpine`
  （`containers_test.go:61,166`）也使用可变 tag。
- 没有类似 `REQUIRE_CONTAINERS=1` 的必跑开关。

**影响**

Docker/网络故障时 CI 仍显示绿色，PostgreSQL/Redis 覆盖静默消失；重复执行增加 CI 时长和
偶发失败面；默认 10 分钟包超时会把挂起表现成整包失败，难以区分。

**建议**

增加显式的必跑开关（例如 `REQUIRE_CONTAINERS=1` 在 CI 中启用），只有本地未显式要求时
才允许 `t.Skip`，并且只对检测到 Docker 不可用的明确错误跳过；拆分容器测试包/改用
`-run` 或仅 `containers` 标签避免重复跑普通集成测试；在 Makefile/CI 加 `-timeout`、
`-count=1`，并固定镜像 digest 或明确记录版本升级流程。
### TEST-09 [中] 100% 覆盖率驱动下白盒分支测试膨胀，绑定私有实现并抬高维护成本
**状态**：未修复。新增模块继续以大量白盒断言与内部字段断言补齐 100% 分支；契约测试仅
改善 Todo 核心，未改变整体测试风格与规模趋势。

**证据**

- 测试代码 55,519 行约为非测试 Go 代码 34,588 行的 1.60 倍；测试文件/函数命名大量出现
  `Extra`、`Fix`、`SecondRound`、`Gaps`、`Followup`、`Coverage`、`Branches`、`Public`、
  `Hardening`、`Reliability`（按名称统计约 51 个）；例如
  `internal/pkg/database/influxdb/db_test.go:3019` 的
  `TestInfluxDBRetryAndCancellationCoverage`。
- 新增模块同样大量访问私有字段：`internal/pkg/file/http_test.go:121-134` 断言
  `h.field`/`h.query`/`h.prefix`/`h.inline`，`file_test.go:115-123` 断言 `svc.prefix`、
  `svc.allowedTypes`；`internal/pkg/storage/s3_test.go:120-122` 断言
  `store.backend.(*minioBackend)`；`internal/pkg/i18n/i18n_test.go:40,46` 断言
  `bundle.fallback`/`bundle.catalogs`；既有测试仍直接读写 `internal/pkg/health/extra_test.go:14-15`
  的 `c.probes`、`internal/pkg/mq/reliability_test.go:350-374` 的 `consumer.seen`、
  `internal/pkg/lock/extra_test.go:89-90` 的 `mem.locks`、`internal/pkg/cache/cache_test.go:19`
  的 `store.now`。
- `internal/pkg/storage/seam_test.go` 依赖 7 个包级文件 seam 制造错误，而非从公开行为
  观察失败。

**影响**

测试容易绑定内部结构而非公开行为，任何内部重构（拆分字段、调整 map/锁实现）都可能造成
大面积改测；新模板用户面对大量按历史补丁命名的测试，难以判断哪些是契约、哪些是一次性
覆盖分支。为了维持 100% 门禁，新增分支往往倾向加一个 `t.Fatal` 断言而非补充行为场景，
长期提高维护成本并阻碍清理旧 API。

**建议**

把测试评审重点放在公开行为/错误契约/并发语义，私有字段断言只保留在确实无法从外部观察
的并发/状态不变量上；把重复的边界用例改成表驱动并合并“extra/fix/second_round”文件；
为核心资源（TodoRepo、TodoService、server 装配、file/storage 契约）建立契约/E2E 测试后，
允许非关键工具包采用分层覆盖率目标或对不可达防御分支做显式说明，而不是机械追求全仓
100%。
### TEST-10 [高][新增] `file.HTTPHandler` 仅补 server Filter 挂载测试，仍未接入生产路由与治理链
**状态**：部分修复（新增）。新增 `internal/server/file_http_test.go` 将文件处理器挂载到真实
Kratos HTTP 服务并验证 Filter/信封/Range/HEAD/大小限制，但仍未进入生产路由、鉴权/限流/
超时/i18n 翻译链与真实监听端口集成测试，也未与 S3Store 组合验证。

**已修复证据**

- `internal/server/file_http_test.go:79-263` 的 `TestFileHTTPHandlerThroughServer` 通过
  `srv.HandleFunc` 挂载 `file.HTTPHandler`，使用本地 `LocalStore` 与真实
  `NewHTTPServer`：验证 CORS 与 Request-ID Filter、multipart 上传统一信封及
  `meta.request_id`、GET 下载内容/Content-Type/Content-Disposition/nosniff、
  Range 206 与 `Content-Range`、HEAD 无 body 与 `Content-Length`、404
  `FILE_NOT_FOUND` 信封、未注册路由 `NOT_FOUND` 信封、超过 `MaxSize` 返回 413
  `FILE_TOO_LARGE`、CORS 预检 204。
- `internal/pkg/file/file_test.go:562-676` 新增 `TestPresign` 与 `TestStatStatter`，
  覆盖 `Presigner` 输入校验顺序、可选 `Stat` 接口优先与错误/取消路径；
  `internal/pkg/file/http_test.go:400-445` 补充非 Seek 流 Range 返回 416
  `RANGE_NOT_SUPPORTED` 的 GET/HEAD 测试。

**仍存在**

- 非测试代码中只有 `internal/pkg/file/http.go:50` 定义 `NewHTTPHandler`，没有生产调用方：
  `internal/server/http.go` 未注册文件路由，`cmd/kratos-wsx-layout/wire.go`/`providers.go` 未提供
  `file.Service` 或 `HTTPHandler`，`conf` 没有 file 配置段。
- `file.HTTPHandler` 仍只经过 Kratos HTTP Filter 链，不进入一元业务中间件（鉴权、限流、
  幂等、超时与 i18n 错误翻译）；新增 server 测试未启用 `auth.enabled`/限流/超时，也未
  断言中文请求下错误消息本地化；`test/integration/*` 仍没有文件接口引用。
- 测试仍使用 `httptest.NewRecorder` 与 `srv.ServeHTTP`，没有真实网络监听端口、并发上传/
  慢客户端/取消测试，也没有用真实或假 S3 服务端跑完整 `file.Service`+`HTTPHandler`
  上传/下载/Range/预签名链路。

**影响**

模板用户若直接把 `HTTPHandler` 挂到服务上，文件上传下载接口不会自动受鉴权/限流/幂等/
超时/i18n 保护；现有测试已能发现 Filter、信封、Range/HEAD 与大小限制回归，但生产装配、
治理链与 S3-backed 组合仍缺少端到端验证。

**建议**

在 `internal/server` 或 `cmd/kratos-wsx-layout` 增加文件路由装配（或明确提供需显式包装的中间件
helper），并在 `test/integration` 增加基于真实监听端口的文件上传/下载/Range/HEAD/错误
信封/i18n/鉴权拒绝测试；至少用本地 `LocalStore` 与 `httptest` 假 S3 服务端各跑一条完整
的 `file.Service` + `HTTPHandler` 链路；补文件请求体总量上限、超时取消与并发上传测试，
并把“不经过一元中间件”的限制在配置/文档与测试中断言。
### TEST-11 [高][新增] S3 测试已补 MinIO 容器基本契约，仍缺配置校验、启动装配与分片/预签名 PUT 覆盖
**状态**：部分修复（新增）。新增 `test/integration/minio_containers_test.go` 在
`integration && containers` 标签下启动真实 MinIO 并验证 `S3Store` 基本契约；配置段仍未
接入启动校验、Wire/服务装配，共享 Local/S3 契约套件与分片/预签名 PUT 仍未覆盖。

**已修复证据**

- `test/integration/minio_containers_test.go:17-59` 的 `startMinioContainer` 启动固定版本
  `minio/minio:RELEASE.2024-12-18T13-15-44Z`，Docker/testcontainers 不可用时 `t.Skipf`；
  `TestMinioS3StoreContract`（`:62-214`）使用真实 `storage.NewS3Store` 验证
  `BucketExists` 前后与 `EnsureBucket` 幂等、Put/Get/Stat/Exists/List/Delete、
  `PresignGet` 生成 URL 的实际 HTTP GET 访问、删除后 `ErrNotFound` 与重复 Delete 幂等。
- `internal/pkg/storage/s3_test.go` 新增 `TestMapS3Error`（`:710-781`）、
  `TestS3ListedContentType`（`:783-792`）与假 S3 服务端的 `NoSuchBucket`/List 错误用例
  （`:804-1146`），覆盖对象不存在保留 cause 与桶错误不误判。

**仍存在**

- 认证/限流相关路径与配置校验：`internal/conf/conf.proto:324-355` 的 `S3` 消息仍无
  `validateS3` 分支，`configs/config*.yaml` 与 `cmd/kratos-wsx-layout/providers.go`/`wire.go` 仍无
  S3 配置/provider；`S3Options` 的 `Credentials`/`PathStyle`/`PartSize`/`Concurrency`/
  `Transport` 与配置字段映射无测试，`docs/configuration.md:208-212` 仍说明未装配。
- MinIO 容器测试仅覆盖基本 CRUD、List 与预签名 GET，未覆盖超过 `PartSize` 的分片上传/
  分片 abort、预签名 PUT 实际访问、错误凭证/不存在桶错误映射；无 Docker 时静默跳过，
  CI 未断言容器用例确实执行。
- `S3Store` 与 `LocalStore` 的公共契约测试仍未抽成可复用套件共享运行；假 S3 handler 仍
  不校验 SigV4/分片/多页列举。

**影响**

真实 MinIO 下基本协议路径（含预签名 GET 与错误映射）已有可选容器回归；但分片、预签名
PUT、错误凭证/桶错误、跨实现契约一致性，以及 `S3.enabled=true` 的配置校验与启动装配
仍缺测试保障。

**建议**

把容器测试中的 MinIO 场景扩展到分片上传、预签名 PUT、错误凭证/不存在桶，并在 CI 区分
“Docker 不可用跳过”与测试失败；抽取 `ObjectStore` 共享契约套件对 Local/MinIO/fake 运行；
在 `conf.Validate` 实现并测试 S3 字段校验（与 proto 注释一致），补充配置到 `S3Options`
的映射/provider 或明确保持未装配的文档约束。
### TEST-12 [中][新增] 容器测试覆盖仍有限（仅 Postgres 仓库契约与 Redis 基础 cache/lock），条件跳过掩盖环境故障
**状态**：未修复（新增，与 TEST-04/TEST-08/TEST-11 互补：这里关注容器测试矩阵本身）。
`containers_test.go` 目前只有两个容器测试用例，覆盖面远小于模板支持的存储/传输组合。

**证据**

- `test/integration/containers_test.go` 仅包含 `TestPostgresManualSchema`
  （`:60-88`）与 `TestRedisCacheAndLock`（`:165-198`）；PostgreSQL 侧执行
  `runTodoRepoContract`/`runTodoTxContract`，但没有运行
  `TestTodoServiceContractFilterOrderPaginationAndUpdateMask` 或任何 HTTP/gRPC server
  端到端测试；Redis 侧只验证一次 cache `GetOrLoad` 命中与一次 lock 获取/释放，不覆盖
  TTL 过期、续租、并发竞争或 `newLocker("redis")` + 健康探针。
- `configs/config.yaml` 默认驱动为 `postgres`，`conf.NormalizeDatabaseDriver` 支持
  `mysql`（`internal/conf/database_test.go:8-40`），但容器矩阵没有 MySQL；S3 也没有
  扩展 MinIO 容器场景：分片上传/abort、预签名 PUT、错误凭证/桶错误（见 TEST-11）。
- `assertPostgresTodoSchema`（`:90-163`）查询了 `data_type` 但未断言，默认值也未校验；
  schema 对比仍依赖人工常量 `todoTitleMaxLen`/`todoContentMaxLen`。
- 容器启动失败一律 `t.Skipf`（`:34-37`），因此容器矩阵的实际执行与否无法从 CI 结果
  可靠判断；`TestRedisCacheAndLock`/`TestPostgresManualSchema` 本身也没有失败注入
  （如 Redis 不可用、权限错误、连接中断）场景。

**影响**

PostgreSQL 已覆盖仓库基础契约，但服务层 AIP 转换、HTTP/gRPC 生命周期在 Postgres 上仍
未验证；MySQL/MinIO 与 Redis 续租/健康探针的真实行为没有容器级保障，生产默认配置和
多驱动支持存在盲区；条件跳过会让环境故障看起来像“测试通过”。

**建议**

把共享契约（仓库、事务、服务层）按驱动参数化并在 PostgreSQL/MySQL 容器上运行；
在 PostgreSQL 容器上增加一条 HTTP/gRPC 端到端 smoke（可复用 harness 并注入容器 DSN）；
为 Redis 容器增加租约续租/过期/竞争与 health 探针测试；扩展 MinIO 容器场景（见 TEST-11）；
对容器缺失检测区分“Docker 不可用”与“启动/拉取失败”，CI 使用必跑开关并在跳过时输出
明确告警。
### TEST-13 [中][新增] i18n 目录/枚举一致性已覆盖，配置/部署脚本与生成物本地校验测试仍缺
**状态**：部分修复（新增）。新增 `internal/pkg/i18n/catalog_test.go` 覆盖 en/zh 目录一致性与
`ErrorReason` 枚举翻译，但部署脚本、配置加载/校验与生成物漂移仍缺少本地自动化测试。

**已修复证据**

- `internal/pkg/i18n/catalog_test.go:9-39` 的 `TestEmbeddedCatalogsConsistent` 加载真实
  内嵌 `localeFS`，断言 en/zh 目录 key 双向一致，并遍历 `v1.ErrorReason_name`（跳过
  `TODO_UNSPECIFIED`）断言每个枚举名在 en 与 zh-CN 都有非空翻译；`TODO_CONFLICT`/
  `TODO_UNAVAILABLE` 已加入 proto 枚举与两份目录（`api/todo/v1/error_reason.proto:15-16`、
  `internal/pkg/i18n/locales/en.json:5-6`、`zh-CN.json:5-6`）。
- `internal/conf/validate_extra_test.go:113-230` 补充 OAuth2 timeout/凭据成对与
  security token/header 校验用例；`internal/server/security_headers_test.go:15-60`
  覆盖安全响应头；`internal/pkg/storage/s3_test.go` 与 `internal/server/file_http_test.go`
  分别补充 S3 与文件 HTTP 测试（见 TEST-10/11）。

**仍存在**

- `internal/conf/configs_test.go:13-47` 仍只加载/校验 `dev`/`test`/`prod` 三份配置并断言
  dev pprof/prod auth；没有覆盖 `check-configmap`/`check-k8s`/`check-single-config`
  脚本逻辑或反例，三个 Python 脚本本身没有测试；`make check-configmap`/`make check-k8s`
  只在 CI 运行（`.github/workflows/go.yml:55-64`），`make check-single-config`
  （`Makefile:90-94`）仍未接入 CI。
- 生成物漂移仍只在 CI 通过 `make all` + `git status --porcelain`
  （`.github/workflows/go.yml:45-48`）检查，`make test` 本地不会发现 `.pb.go`/
  `wire_gen.go`/OpenAPI 拷贝漂移；`make lint-openapi`（`Makefile:64-67`）仍只运行
  `TestOpenAPISpec`，未显式包含 `TestOpenAPIEnvelopeSchemas`。
- S3 配置校验分支与配置到 `S3Options` 映射测试仍缺（见 TEST-11）；i18n 目录测试只检查
  en/zh 互有与 ErrorReason 枚举，未覆盖中间件/文件处理器动态 Reason（如 `CODEC`、
  `RATELIMIT`、`FILE_*`）的显式清单。

**影响**

新增 ErrorReason 枚举或修改 en/zh 目录时本地 `make test` 已能发现缺翻译/键不一致；配置/
部署脚本与生成物漂移仍需到 CI 才暴露，脚本自身回归与本地漂移仍不可见。

**建议**

为 `scripts/check-*.py` 增加最小单元/集成测试（正例与漂移反例），把 `check-single-config`
纳入 CI 或文档明确的本地入口；在 `make test` 或本地 `make check` 中加入 OpenAPI 双测试与
生成物漂移提示；扩展 `catalog_test.go` 覆盖动态 Reason 清单（或显式白名单）；为
`conf.Validate` 的 S3 分支补测试（见 TEST-11）。
## 3. 权衡
- **100% 语句覆盖率 vs 行为质量**：高覆盖率确实迫使作者处理错误分支和 nil/边界路径，
  但语句覆盖不能证明跨层契约、真实数据库方言、启动装配或真实 S3 协议正确。
  TEST-01/TEST-03/TEST-04/TEST-10/TEST-11 表明应在保留门禁的同时收窄排除规则、增加契约
  与集成测试，而不是继续用更细的白盒分支补数字。新增的 server 文件挂载测试、MinIO 容器
  契约测试与 i18n 目录测试已验证该方向，但生产装配与脚本/配置一致性仍需继续补齐。
- **SQLite 快速自包含 vs 方言保真**：SQLite 内存库让 `make test`/`make test-integration`
  无外部依赖且可 `-race`，集成契约已能在 SQLite 上验证真实仓库语义；但它不验证
  PostgreSQL/MySQL 默认生产配置、字符串排序和长度约束。容器测试是必要补充，前提是 CI
  不能静默跳过且覆盖服务/驱动关键路径。
- **fake 存储/服务端的可控性 vs 协议真实性**：`file` 与 `S3Store` 的 fake store/backend
  让错误分支和不变量可在毫秒级稳定覆盖，`httptest` 假 S3 服务端也验证了 SDK 基本线协议；
  但签名、分片、预签名实际访问、重试与真实中间件链只能靠真实 MinIO/集成服务补齐。两层
  测试应并存，而不是用 fake 代替集成结论。
- **全局 seam 的低成本 vs 生命周期/并发风险**：包级函数变量让包内测试无需改构造函数即可
  注入失败，代码侵入小；代价是测试只能串行、清理易漏、替换后可能走不同生产路径。
  `openSQL`、`file.Service.newUUID` 与 `s3Backend` 的局部注入证明多数场景可以用更低成本
  获得隔离，建议把它作为模板默认风格。
- **无 migrations 的模板约定 vs 测试 DDL 漂移**：AGENTS 明确要求人工执行 SQL、不引入
  migrations/auto_migrate，这个非目标应保留；测试层已把集成 DDL 收敛为一份按方言来源，
  下一步仍需让 `internal/data` 单测复用并自动校验 Ent schema，否则人工维护成本会随资源
  数量增长。
- **集成测试由真实网络端口驱动 vs 速度/隔离**：每个测试启动真实 HTTP/gRPC server 能捕获
  路由顺序、统一信封、SSE/WebSocket、共享 Store 等跨层问题，价值高；代价是端口/调度/
  超时管理复杂。当前 `testContext` 与每测试独立环境方向正确，下一步应补 ready 检查、
  `Start` 早错检测与生产装配 smoke。
- **新增能力的快速交付 vs 生产装配闭环**：`i18n`、`redirect`、`file`、`S3` 均已有较完整
  的包内单测与文档，`file` 已补 server Filter 挂载测试、`S3` 已补 MinIO 容器基本契约测试；
  但 `file` 仍未接入生产路由/鉴权限流超时 i18n 链、`S3` 仍未接入配置校验/Wire；模板新增
  模块时应同时补齐至少一条从配置到服务的装配/集成路径。
- **生成代码排除 vs 运行时契约**：生成 protobuf/Ent/mock 代码不纳入覆盖率是合理的；CI 的
  `make all` + `git status` 漂移检查、OpenAPI 校验和生成客户端集成测试已经覆盖了大部分
  生成物风险。需要防范的是过滤规则过宽误排手写代码，以及配置/文档/i18n 目录等非 Go
  产物的漂移。
## 4. 非目标
- 本文仅更新 `docs/design/testing.md`，不修改任何代码、测试、配置、生成物、README、
  CHANGELOG、AGENTS 或其他文档；所有问题仅作为设计审查结论提出。
- 不引入 migrations 工具、迁移文件或 `auto_migrate`，不改变“数据库 schema 由人工 SQL
  维护”的模板约定。
- 不要求本地默认运行 Docker/PostgreSQL/Redis/MinIO，也不把真实 TDengine/IoTDB/InfluxDB
  服务纳入默认 `make test`；这些包的离线 fake 驱动测试边界保持现状。
- 不对业务接口语义（例如 Todo 领域规则本身、文件上传策略）做重新设计；如涉及
  `WatchTodos`/`SyncTodos` 的具体业务语义，仅在与测试超时/契约有关时讨论。
- 不把所有 949 个测试逐条重写；建议聚焦覆盖率过滤规则、真实契约/E2E、生产装配、
  全局 seam 生命周期、超时与容器 CI 执行。
## 5. 相关文件
- 入口与 CI：`Makefile`、`.github/workflows/go.yml`、`test/integration/doc.go`、
  `scripts/check-configmap`、`scripts/check-k8s`、`scripts/check-single-config`
- 集成与契约：`test/integration/{harness_test.go,ddl.go,ddl_test.go,contract_test.go,http_test.go,grpc_test.go,http_client_test.go,features_test.go,containers_test.go}`
- 分层与 fake：`internal/data/{data.go,todo.go,todo_test.go,extra_test.go,data_extra_test.go,repo_extra_test.go}`、
  `internal/biz/{todo.go,todo_test.go,mock_repo_test.go}`、`internal/service/{todo.go,todo_test.go}`
- DDL 来源：`internal/data/ent/schema/{todo.go,mixin.go}`、`internal/data/ent/migrate/schema.go`、
  `configs/config.yaml`、`configs/config.prod.yaml`
- 全局 seam：`internal/pkg/{registry,crypto,random,auth,verify,idgen,pool,health,storage,configx,tracing,metrics,lock,file,mail}` 对应实现与测试、
  `docs/packages/{registry,crypto,storage,file}.md`
- 新增能力：`internal/pkg/{i18n,redirect,file}/*`、`internal/pkg/storage/{s3.go,s3_test.go}`、
  `internal/conf/{conf.proto,validate.go,configs_test.go,validate_test.go,validate_extra_test.go,database_test.go}`、
  `docs/packages/{i18n,redirect,storage,file}.md`、`docs/configuration.md`
- 启动与服务器：`cmd/kratos-wsx-layout/{main.go,providers.go,wire.go,wire_gen.go}`、
  `internal/server/{http.go,grpc.go,middleware.go,redirect_test.go,transport_extra_test.go,shutdown_extra_test.go,grpc_health_test.go}`
- 其他证据：`cmd/openapi-envelope/main_test.go`、
  `internal/pkg/{database/influxdb/public_test.go,lock/lease_test.go,mq/mq_test.go,mq/reliability_test.go,mail/smtp_test.go}`、
  `internal/job/second_round_test.go`、`internal/pkg/health/second_round_test.go`
