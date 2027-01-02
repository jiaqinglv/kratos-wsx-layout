# 项目架构设计审查

> 审查对象：`仓库根`（当前工作树，基于 `965c738`；工作树包含后续未提交修复批次，状态与行号按当前工作区核对）。
> 审查日期：2026-12-20。
> 范围：项目结构、分层依赖方向、包边界与职责、`cmd/kratos-wsx-layout` Wire 装配、`internal/pkg` 规模与拆分、`internal/data` 与业务层关系、新增 `redirect`/`storage(S3)/file` 模块的位置与依赖方向、预留 S3 配置、生成物边界，以及新增资源/新传输/新存储的可扩展性。本文只记录设计问题与取舍，不重复 `docs/configuration.md`、`docs/packages.md`、`docs/database-orm.md` 与 `docs/gap-analysis.md` 已有事实清单。
> 状态口径：以基线 `965c738` + 当前未提交修复工作树为准；`已修复`/`部分修复`/`未修复` 均指对应问题的设计缺陷是否仍在，历史 ID 不删除。

## 1. 现状与设计意图

主链路为 Protobuf DTO → `internal/server`（HTTP/gRPC、中间件、文档、流治理）→ `internal/service`（DTO↔DO、AIP 解析、请求边界校验）→ `internal/biz`（DO、用例、仓库接口、领域过滤/分页）→ `internal/data`（仓库实现、Ent/Redis/Snowflake、事务）→ PostgreSQL/MySQL/SQLite + Redis。`internal/job` 调度器与 `internal/pkg/mq.Consumer` 都实现 `transport.Server`，由 `cmd/kratos-wsx-layout/main.go` 的 `kratos.App` 托管。新增的 `internal/pkg/redirect`、`internal/pkg/storage`（`LocalStore` + `S3Store`）与 `internal/pkg/file`（`Service` + `HTTPHandler`）尚未进入主链路装配；其中 `redirect` 通过 `Redirector` 结构化接口与 `errs`/`i18n`/`response` 协作，`file`/`storage` 及预留 `S3` 配置的装配与分层问题见 ARCH-12、ARCH-13。

### 1.1 做得好的部分

- 主要依赖方向得到遵守：`service` 以 DTO↔DO 适配为主，只导入 `api`/`biz`（`internal/service/ws_space.go` 额外导入 `wsx` 承载 WebSocket 传输运行时状态，不导入 `data`/PO/存储客户端），`biz` 除错误原因枚举外不导入 API/DTO 与 `data`，`data` 实现 `biz` 仓库接口并返回接口类型（`internal/data/todo.go:100-102`）；未发现 `service -> data`、`biz -> data` 等违规 import。新增模块的包内依赖也保持单向：`file` → `storage`/`idgen`/`errs`/`response`，`storage` → 标准库/MinIO SDK，`redirect` 仅依赖标准库；`errs`/`i18n`/`response` 通过 `Redirector` 方法集识别重定向而不反向导入 `redirect`（`internal/pkg/errs/errs.go:344-358`、`internal/pkg/i18n/i18n.go:170-176`）。
- DO/PO 分离有落点：`biz.Todo` 不依赖 Proto/存储标签，`data` 用 `newTodo`/`toBiz` 做边界转换（`internal/data/todo.go:63-93`）。
- AIP 过滤/排序在 service 转成存储无关领域树，Ent predicate 只在 data 出现（`internal/service/filter.go:35-41`、`internal/data/todo.go:165-349`），方向符合 AGENTS.md。
- 错误 envelope、i18n、鉴权、幂等、限流、超时、protovalidate 已形成统一治理链；HTTP `encodeErrorWithLogger`/`encodeError` 对绑定、404/405 等绕过服务中间件链的错误统一走信封（`internal/server/http.go:101-109,267-289`），`errs.Server()` 与 `i18n.TranslateError` 仅在 HTTP（或无 transport 兼容场景）保留有效重定向，gRPC 等非 HTTP transport 统一映射为 `REDIRECT_UNSUPPORTED`（`internal/pkg/errs/errs.go:337-375`、`internal/pkg/i18n/i18n.go:170-180`、`internal/pkg/redirect/redirect.go:55-136`）。实现顺序见 `internal/server/middleware.go:89-150`（与文档顺序的差异见 ARCH-11）。
- API、配置、OpenAPI、mock 的生成/手写边界基本清晰：`make api` 生成 pb 与 OpenAPI 并复制到内嵌目录，`make generate` 刷新 Wire、`go generate` 与依赖（`Makefile:18-50`）。
- 集成契约测试补强：SQLite 与容器测试共用的仓库/事务契约与服务过滤、排序、分页、更新掩码契约（`test/integration/contract_test.go:28-398,415-651`）为跨层语义同步和 ARCH-03/ARCH-04 的后续演进提供了基线。

### 1.2 规模快照

| 范围 | 非测试 Go 行数 | 说明 |
|---|---:|---|
| `internal/pkg`（含 `database`） | 20,083 | 38 个包（新增 `file`、`redirect`，`storage` 新增 S3 实现）；61 个非测试文件，另有 44,701 行测试（122 个文件） |
| `internal/pkg/database` | 8,375 | 9 个子包；另有 24,924 行离线测试 |
| `internal/data` | 5,292 | 手写 `data.go`+`todo.go` 约 823 行，其余为生成 Ent |
| `internal/server` | 1,390 | HTTP/gRPC/中间件/流治理/健康/文档/wsx |
| `internal/service` | 797 | `todo.go` 369 行 + `filter.go` 315 行 + `ws_space.go` 107 行 |
| `internal/biz` | 553 | `todo.go` 425 行 |
| `cmd/kratos-wsx-layout` | 591 | `main.go`、`providers.go`、`jobs.go`、`wire*.go` |

统计口径：`find ... -name '*.go' ! -name '*_test.go'`（未排除生成文件）；包数为 `go list ./internal/pkg/...`。新增模块中 `internal/pkg/file` 685 行、`internal/pkg/storage` 1,125 行（其中 `s3.go` 480 行）、`internal/pkg/redirect` 115 行。依赖面：`go.mod` 43 项直接、106 项间接依赖（较旧快照新增 `github.com/minio/minio-go/v7` 直接依赖，`golang.org/x/text` 由间接转为直接），`go.sum` 473 行，`go list -m all` 485 个模块；`docs/packages/` 32 篇 8,737 行（`docs/packages.md` 848 行）。数字本身不是问题，但反映模板需要收敛的维护面。

## 2. 设计问题清单

| ID | 严重度 | 状态 | 问题 | 核心证据 |
|---|---|---|---|---|
| ARCH-01 | 高 | 未修复 | 传输层与流式治理硬编码 Todo，新增资源/流式接口需跨处修改 | `internal/server/http.go:31-58,118,139-144`、`grpc.go:20-47,69`、`middleware.go:153-160` |
| ARCH-02 | 高 | 未修复 | `cmd/kratos-wsx-layout` 组合根耦合 Todo 与内存 MQ，扩展需改全局 provider | `cmd/kratos-wsx-layout/providers.go:134-232`、`cmd/kratos-wsx-layout/jobs.go:17` |
| ARCH-03 | 中 | 未修复 | 事务接缝止于 `*data.Data`，biz 无法编排跨仓库事务 | `internal/data/data.go:301-385`、`internal/biz/todo.go:299-306` |
| ARCH-04 | 中 | 未修复 | 过滤/排序契约与 Todo 绑定，语义在 biz/service/data 三处重复 | `internal/biz/todo.go:82-359`、`internal/service/filter.go:20-315`、`internal/data/todo.go:165-349` |
| ARCH-05 | 中 | 未修复 | service/server 依赖具体用例/服务类型，测试与替换接缝跨层泄漏 | `internal/service/todo.go:23-32`、`internal/server/http.go:31-58`、`grpc.go:20-47` |
| ARCH-06 | 中 | 未修复 | `internal/pkg` 体量大，多个包未装配、配置被校验却无运行时实现 | 包统计、`internal/conf/validate.go:203-261`、`cmd/kratos-wsx-layout/wire.go:22-48` |
| ARCH-07 | 中 | 未修复 | `Data` 暴露多种存储原语，双事务适配、双 Redis 抽象与驱动能力漂移 | `internal/data/data.go:38-48,144-164,253-299,387-402` |
| ARCH-08 | 中 | 未修复 | 流式治理有进程级全局停机状态；流校验职责分散且传输间不一致 | `internal/server/shutdown.go:101-112`、`http.go:139-144`、`stream.go:70-101` |
| ARCH-09 | 低 | 部分修复 | PO 写入转换已单点化、错误映射已补枚举/`dberr`/网络分类；序列化/死锁与真实 PG 错误仍缺 | `internal/data/todo.go:32-74,99-131,386-431`、`api/todo/v1/error_reason.proto:10-16` |
| ARCH-10 | 低 | 未修复 | Ent 生成物与手写 schema 同树，生成物清单与“无迁移”约定边界不清 | `internal/data/ent/generate.go:5`、`internal/data/ent/migrate/`、`AGENTS.md:255-260` |
| ARCH-11 | 低 | 部分修复 | AGENTS/文档细则与实现漂移（fieldmask、biz 整包导入 API、中间件顺序；job 独立性已修复） | `AGENTS.md:85-87,102-110,161-164,191-192`、`internal/service/todo.go:276-308` |
| ARCH-12 | 中 | 未修复 | 新增对象存储/文件模块未接入装配，预留 S3 配置未被校验，`file.HTTPHandler` 位于 pkg 且绕过业务中间件 | `internal/conf/conf.proto:43-44,324-350`、`internal/conf/validate.go:13-62`、`internal/pkg/file/http.go:15-17,95-181,213-241`、`go.mod:20` |
| ARCH-13 | 低 | 已修复 | 新增 `redirect` 仅 HTTP 有效且 gRPC/非法 tuple 已隔离，慢日志/指标按 3xx/REDIRECT 记录 | `internal/pkg/redirect/redirect.go:55-136`、`internal/pkg/errs/errs.go:337-402`、`internal/pkg/logger/middleware.go:23-86`、`internal/pkg/metrics/metrics.go:104-161` |

### ARCH-01 传输层与流式治理硬编码 Todo 资源（高，未修复）

**证据**：

- HTTP 构造器直接接收 `*service.TodoService` 并固定注册 Todo（`internal/server/http.go:31-58,118`）。
- gRPC 构造器同样固定类型与注册（`internal/server/grpc.go:20-47,69`）。
- 停机追踪的流式 HTTP 路径是手写字面量，注释要求“与 proto HTTP 规则同步”（`internal/server/http.go:139-144`）。
- 跳过一元超时的流操作来自 `v1.TodoService_ServiceDesc`（`internal/server/middleware.go:153-160`），虽然由描述符派生，仍绑定单个 Todo 服务。
- `ProviderSet` 固定为两个 Todo 构造器（`internal/server/server.go:7-8`）。
- 流式路由优先级还依赖 proto 方法声明顺序与 HTTP 注解变通（`api/todo/v1/todo.proto:42,59,68`）。

**影响**：

- 新增第二个资源或流式接口时，必须修改 HTTP/gRPC 构造器签名、`ProviderSet`、两处 `streaming*` 映射或再增映射、注册函数与中间件中的描述符遍历。
- 遗漏会导致新流不被停机取消或仍受一元超时截断。生成路由与手写路径表无编译期约束，静态/变量路径遮蔽只能靠 proto 方法顺序和注释约束。新传输也需改 `server` 内部，而非通过资源模块注册。

**建议**：

- 改为资源模块贡献注册函数/描述符切片（如 `[]func(*http.Server)`、`[]func(*grpc.Server)` 或注册器），`server` 只构建通用服务。
- 从 proto FileDescriptorSet/生成代码派生流式路由集合（复用 `cmd/openapi-envelope` 的 descriptor 解析思路），删除手写路径表。
- 在生成器/构建期校验静态路径先于变量路径的冲突，而非只靠注释。

### ARCH-02 `cmd/kratos-wsx-layout` 组合根混入领域与存储实现选择（高，未修复）

**证据**：

- 健康探针在组合根写死数据库/Redis 两个探针（`cmd/kratos-wsx-layout/providers.go:134-146`）。
- 调度器 provider 直接依赖 `*biz.TodoUsecase` 并调用 Todo 专属注册函数（`cmd/kratos-wsx-layout/providers.go:169-208`，尤其 `:172,203`）。
- 调度器 provider 在组合根注册 Todo 专属任务（`cmd/kratos-wsx-layout/jobs.go:17` 的 `registerTodoJobs` 接收 `*biz.TodoUsecase`）；`internal/job` 本身已不含业务依赖（原 Todo 任务已移出该包，层级违规已修复）。
- MQ provider 总是创建内存 Broker 并订阅硬编码 `todo.events`，不按 `conf.MQ.Kind` 选择适配器（`cmd/kratos-wsx-layout/providers.go:208-232`，`:209,218`），而 `internal/conf/validate.go:263-277` 只允许 `memory`。
- 顶层 `wire.Build` 把四层 ProviderSet 与十余个全局 provider 混列（`cmd/kratos-wsx-layout/wire.go:22-48`）。
- 锁 `kind` 校验在 `conf.Validate` 与 `newLocker` 各实现一次（`internal/conf/validate.go:233-261` 与 `cmd/kratos-wsx-layout/providers.go:153-165`）。

**影响**：

- 替换 Todo 时不仅要改 `service/biz/data`，还必须改组合根 `providers.go`/`jobs.go`（`internal/job` 已恢复为通用调度器，不再随业务替换修改）。
- 多资源各自需要定时任务时 `newScheduler` 参数膨胀。MQ 的 `Broker` 抽象没有成为装配接缝：无共享 Broker provider，发布端无法从 Wire 注入，切换真实 Broker 必须改 `newMQServer` 并引入新依赖。
- 配置只支持 memory 易造成能力误判。健康探针、基础设施构造集中在组合根，使其成为最常冲突的“上帝文件”。

**建议**：

- 按资源/基础设施拆分 ProviderSet，并以切片注入注册项：`[]job.Registration`、`[]mq.Subscription`、`[]health.Probe`，Wire 合并，组合根不出现 `*biz.TodoUsecase` 或 `"todo.events"` 字面量。
- 由基础设施模块提供 `mq.Broker` provider（按 `mq.kind` 选择实现），消费者与发布者共享实例。
- `internal/job` 只留通用调度器，示例任务移到 `cmd/kratos-wsx-layout` 或独立资源模块（已落地：通用调度器位于 `internal/job/scheduler.go`，Todo 示例任务位于 `cmd/kratos-wsx-layout/jobs.go`；进一步按资源拆分注册项）。
- 健康探针由 `Data`/基础设施接口列表暴露。
- 配置合法性只在一个权威位置校验。

### ARCH-03 事务接缝止于 `*data.Data`，biz 无法组合跨仓库事务（中，未修复）

**证据**：

- `WithTx` 是 `*data.Data` 的方法，回调内传入事务绑定 `*Data`，注释通过 `NewTodoRepo(txData)` 让仓库使用同一事务（`internal/data/data.go:301-385`，尤其 `:303`）。
- 本次仅补充了 `ctx`/`fn` 为 nil 的参数校验（`internal/data/data.go:317-322`，测试见 `internal/data/extra_test.go:346-377`），事务接缝位置未变。
- `biz.TodoRepo` 只有 CRUD 方法，无事务入口，`TodoUsecase` 只持有 `TodoRepo`（`internal/biz/todo.go:299-306,361-418`）。
- AGENTS.md 禁止 `biz` 导入 `data` 或存储客户端（`AGENTS.md:85-87`）。

**影响**：

- 示例只有一个仓库掩盖了问题。
- 一旦用例需同时写 Todo 与事件/审计表（或 outbox），用例层无法开启事务并把同一事务传给两个仓库：在 `biz` 调用 `*data.Data` 违反分层，把编排下沉到 `data` 会混入业务规则，各仓库独立提交则失去原子性。事务目前主要供 `data` 内部测试或集成测试直接调用（如 `test/integration/contract_test.go:360-398`、`test/integration/http_test.go:151-163`、`internal/data/data_extra_test.go`），没有成为业务层可用的架构接缝。

**建议**：

- 在 `biz` 定义显式事务契约（如 `type TxManager interface { WithinTx(ctx context.Context, fn func(context.Context) error) error }` 或仓库接口提供 `WithinTx`），由 `data` 实现并绑定事务到 context 或事务内仓库工厂。
- `data.Data.WithTx` 保留为内部实现。
- 增加“两个仓库同事务回滚”测试。
- 明确事务内副作用（MQ 发布）与事务提交后回调的区别。

### ARCH-04 列表过滤/排序契约与 Todo 绑定，语义三处重复（中，未修复）

**证据**：

- `internal/biz/todo.go:82-359` 在 Todo 文件中定义了通用形态的过滤 AST（`FilterKind`/`FilterOp`/`TodoFilter`）、`Match`、字段校验、排序、分页选项与 `NormalizeListOptions`，约 280 行均为 Todo 命名。
- `internal/service/filter.go:20-315` 315 行全部是 Todo 的 AIP 声明/AST 转换/类型解析，`internal/service/todo.go:50-95` 再次实现列表参数解析与排序校验。
- `internal/data/todo.go:165-349` 转换 Ent predicate/order 并重复实现字段类型与运算符约束（ID/Completed 仅 EQ/NEQ 在 `internal/service/filter.go:151-156` 与 `internal/data/todo.go:236-279` 各写一次）。
- `biz.TodoFilter.Match` 仍只被测试/测试替身使用（`internal/service/todo_test.go:65`、`internal/biz/todo_test.go`），生产查询走 data 的独立转换实现；集成契约测试已覆盖多组过滤/排序/分页用例（`test/integration/contract_test.go:40-358,415-651`），降低漂移风险但未消除重复实现。

**影响**：

- 新增字段需同时改 biz 常量/校验/Match、service 声明/转换/值解析、data 比较器/排序映射。
- 新增资源基本复制 300 行级样板。`Match`（测试/内存语义）与 `buildTodoFilter`（SQL 语义）是两套独立实现，新增操作符或修改 NULL/大小写/时间比较规则时易出现“假仓库通过、真实数据库行为不同”的漂移。存储无关抽象的收益目前只覆盖“service 不依赖 Ent”，代价由每个资源重复支付。

**建议**：

- 抽取与资源无关的领域查询小包（过滤 AST、操作符、字段描述符、排序/分页类型），资源只声明字段 schema。
- service 的 AIP 转换和 data 的 predicate 编译基于字段描述符复用。
- 保留按资源声明仓库方法，不引入通用 Repository，只复用查询元数据与转换工具。
- 把 `Match` 定位为共享语义解释器或明确仅测试用途，并复用现有 biz/service/data 契约测试集作为每次扩展的回归基线。

### ARCH-05 service/server 依赖具体实现，测试与替换接缝泄漏（中，未修复）

**证据**：

- `TodoService` 持有并接收具体 `*biz.TodoUsecase`（`internal/service/todo.go:23-32`）。
- HTTP/gRPC 构造器参数是具体 `*service.TodoService`（`internal/server/http.go:31-58`、`internal/server/grpc.go:20-47`）。
- AGENTS.md 要求“service 测试伪造用例，biz 测试伪造仓库”（`AGENTS.md:191-192`），但 service 测试在仓库层伪造并构造真实 `biz.NewTodoUsecase`（`internal/service/todo_test.go:23-24`、`internal/service/extra_test.go:53`）。
- server 测试直接构造 `service.NewTodoService(nil)`（`internal/server/server_test.go:30,54` 等）。
- 为兼容 Wire 共享幂等 Store，同一逻辑有 `NewX`（可变参数 stores）与 `NewXWithStore` 两套入口，ProviderSet 只用后者（`internal/server/http.go:31-58`、`grpc.go:20-47`、`server.go:8`）。

**影响**：

- 层间测试无法完全隔离，service 测试拉入 biz 实现、server 测试拉入真实 service 类型。
- 替换用例实现或以桩替换服务需要借助 nil/真实对象。每新增资源都要改 HTTP/gRPC 构造器参数与 ProviderSet，service 接口变化会穿透 server 构造器。可变参数 `stores` 是 Wire 可选依赖折中，产生重复构造器与测试/生产路径不一致隐患。

**建议**：

- 在消费侧声明窄接口（service 声明依赖的用例接口，server 按资源注册函数/接口接收服务实现）。
- 资源多时用注册器切片避免改构造器。
- 统一保留一个构造器并通过 ProviderSet/显式参数处理测试依赖，删除可变参数兼容壳。
- 按 AGENTS.md 测试接缝，service 测试使用用例桩，server 测试只验证路由/中间件/协议转换。

### ARCH-06 `internal/pkg` 体量大但装配/配置脱节（中，未修复）

**证据**：

- `internal/pkg` 共 38 个包、20,083 行非测试代码与 44,701 行测试（61 个非测试文件/122 个测试文件），`database` 占 8,375 行非测试代码与 24,924 行测试。
- 按 `go list -deps ./cmd/kratos-wsx-layout` 核对，以下 15 个包不在默认服务依赖图中：`breaker`、`cache`、`client`、`crypto`、`database/influxdb`、`database/iotdb`、`database/tdengine`、`file`、`mail`、`random`、`redirect`、`registry`、`storage`、`timeutil`、`verify`。其中 `redirect` 仅在 `internal/server/redirect_test.go` 被测试引用，`file`/`storage` 仅有包内互相引用与测试。
- 配置 proto 声明并校验 `client`/`registry`/`cache`（`internal/conf/conf.proto:238-275`、`internal/conf/validate.go:203-261`），但除 `validate.go` 外没有 `GetCache`/`GetClient`/`GetRegistry` 的运行时消费者，`cmd/kratos-wsx-layout/wire.go:22-48` 也无对应 provider；预留 `s3` 配置甚至尚未进入校验（见 ARCH-12）。
- MQ 注释称可替换 Broker，但校验仅允许 `memory`（`internal/conf/validate.go:263-277`）且装配直接 `mq.NewMemoryBroker()`（`cmd/kratos-wsx-layout/providers.go:209`）。
- README 宣称 `registry.kind` 选择服务发现、`client` 统一接入（`README.md:349-351`），实际运行时未构造/使用。
- `go.mod:5-48` 直接依赖 IoTDB、InfluxDB、TDengine、MinIO Go SDK、testcontainers 等（43 项直接/106 项间接，`go.sum` 473 行；`go list -m all` 485 个模块），文档合计 9,585 行（`docs/packages.md` 848 行 + `docs/packages/` 32 篇 8,737 行）对应 38 个包。

**影响**：

- 模板使用者会认为开启 `cache.kind`、`client`、`registry` 配置即生效，实际配置被启动校验接受却被静默忽略；新增 `redirect`/`file`/`storage` 也容易被误认为默认可用。
- 文档与运行事实不一致。派生项目默认继承全部依赖，迁移/启动/CI 与文档同步成本被可选能力放大；未装配的 `minio-go` 依赖已进入默认直接依赖。
- 真正核心（errs/consts/logger/configx/idgen/lock 等）与按需工具/驱动没有清晰分层。

**建议**：

- 区分“默认装配核心”与“按需模块/cookbook”：要么为 cache/client/registry/MQ/S3/file 提供真实 provider 并接入 Wire，要么从默认 `configs/` 与启动校验中移除未实现开关并在文档标注“未装配示例”。
- 时序库与不常用驱动、未装配的 S3 SDK 移入按需目录/独立模块/构建标签，避免默认 `go.mod` 携带所有依赖。
- 收敛文档为索引 + 每包详细文档，减少同步面。

### ARCH-07 `Data` 存储抽象泄漏、双事务适配与双 Redis 抽象（中，未修复）

**证据**：

- `Data` 同时持有生成 Ent 客户端、`*sql.DB`、`entdb.EntClient`、RedisPool、原始 `*goredis.Client` 与 Snowflake，并公开 `DB()`、`Database()`、`Ent()`、`Redis()`、`Snowflake()`（`internal/data/data.go:38-48,387-402`）。
- `Data` 自己实现 `txEntDriver`/`newTxEntClient`（`internal/data/data.go:253-299`），`internal/pkg/database/ent` 又有 `entTx`/`dialectTxDriver`/`WithDialectTx`（`internal/pkg/database/ent/db.go:859-1006`），后者在 `entTx.prepare` 中处理占位符改写（`:864`），前者直接转发 `Exec/Query`（`internal/data/data.go:260-266`）；`WithTx` 的受管 SQL 走 `WithDialectTx`（`:337`），生成 ent 客户端仍走本地 `txEntDriver`。
- `data.go:282-285` 说明事务客户端无法继承 hooks/interceptors。
- Redis 先创建 `redisdb.RedisPool`（`internal/data/data.go:144-164`）却只暴露原始 `*goredis.Client`（`:396`），`cmd/kratos-wsx-layout/providers.go:153-165` 用原始客户端构造锁，`internal/pkg/database/redis` 的命令封装（如 `internal/pkg/database/redis/redis.go:337-811`）未被应用使用，而 `cache`/`lock` 面向 `redis.UniversalClient`。
- `conf.NormalizeDatabaseDriver` 只接受 postgres/mysql/sqlite（`internal/conf/database.go:21-34`），而 `entdb.DataType` 声明 clickhouse/sqlserver（`internal/pkg/database/ent/db.go:27-35`），TDengine/IoTDB/InfluxDB 无配置与 Wire 接缝。

**影响**：

- 任何导入 `internal/data` 的代码都可通过 `Data.Ent()`/`DB()` 拿到生成客户端或原生 SQL，绕过仓库接口与 DO 转换。
- 替换 ORM 需改 `Data` 公开面、事务适配与所有调用点。两套事务适配易漂移（占位符/超时修复不会自动作用于 `WithTx` 中的 ent 客户端）。
- hooks 丢失只是文档约束。Redis 双 API 让新仓库不知用 `RedisPool` 还是原始客户端，替换客户端/注入 fake 更困难。
- 配置允许的数据库能力与 `entdb` 支持范围、时序库接缝不一致。

**建议**：

- 收窄 `Data` 公开面，只保留仓库构造依赖、健康探针与事务入口。
- 将 `Ent()`、`DB()`、`Database()`、`Redis()`、`Snowflake()` 改为包内或按能力拆窄接口，原生 SQL 封装留在 `data` 内部。
- 只保留一套事务适配（复用 `entdb.WithDialectTx` 或统一下沉到 `database/ent`），用 SQLite/PostgreSQL 测试锁定占位符与 hooks 行为。
- Redis 二选一（返回 `*goredis.Client` 并精简 `RedisPool` 命令面，或以 `RedisPool` 为唯一契约让 cache/lock 共用）。
- 由单一映射表驱动“配置驱动→方言/驱动→是否有测试/装配”，未支持后端明确报错。

### ARCH-08 流式治理的全局状态、路径双表与校验职责分散（中，未修复）

**证据**：

- 停机流追踪器是包级全局单例（`internal/server/shutdown.go:101-112`），被 HTTP filter（`http.go:169-188`）、gRPC stream interceptor（`stream.go:42-56`）、gRPC health Watch（`grpc_health.go:63-65`）共用，应用停机在 `cmd/kratos-wsx-layout/main.go:56-59` 调用全局函数。
- 流式元数据有两套维护方式：HTTP 停机手写路径表（`internal/server/http.go:139-144`）与超时跳过从 Todo 服务描述符构造的 operation 表（`internal/server/middleware.go:153-160`）。
- 校验职责分裂：gRPC 拦截器 `validatingServerStream` 在 `RecvMsg`/`SendMsg` 校验并返回 `errs.BadRequest("VALIDATOR", ...)`（`internal/server/stream.go:70-101`），`service.SyncTodos` 又手动 `protovalidate.Validate(req)` 并返回 `ErrTodoInvalidArgument`（`internal/service/todo.go:220-221`），HTTP WebSocket 生成处理器直接调用 `srv.SyncTodos`、中间件只包裹一次 handler（`api/todo/v1/todo_http.pb.go:160-174`），没有等价逐帧 wrapper，因此 HTTP 侧只有 service 入站校验且出站不校验，与 gRPC 不一致。
- `internal/pkg/health.Checker` 已有按探针 singleflight/合并（`internal/pkg/health/health.go:38-48,74-193`），`internal/server/grpc_health.go:28-37,112-167` 仍实现一套 inflight/cache。已加固共享探针使用独立超时上下文、仅真实完成写缓存（`:144-166`），但两套实现与停机全局上下文依赖仍在。

**影响**：

- 包级全局 tracker 使同进程多个 `App`/测试服务器共享停机状态，一个实例 `ShutdownStreams` 会取消其他实例活跃流，妨碍并行测试与嵌入式复用。
- 新传输若不接入全局 tracker 就不会被优雅停机。校验位置在传输拦截与 service 手写间摇摆，导致同错误在不同传输/gRPC vs HTTP 下 reason 不同、出站校验不一致。
- 新增流式资源易漏路径。grpc health 与 `health.Checker` 两套缓存/单飞可能产生不同状态与额外维护成本。

**建议**：

- stream tracker 改为服务器/应用实例拥有的对象，构造 HTTP/gRPC server 时注入并把 `Shutdown` 暴露给 `newApp` 的 `BeforeStop`，移除包级单例。
- 从 proto/生成描述符统一派生流式路由与操作元数据供停机、超时跳过、OpenAPI 共用。
- 明确校验边界：由 HTTP（含 SSE/WebSocket 逐帧）与 gRPC transport 统一包装逐消息校验并统一错误 reason，移除 service 内重复 protovalidate（service 只保留领域校验，非传输入口提供显式校验入口）。
- gRPC health 直接适配 `health.Checker` 结果或抽取共享单飞/缓存组件。

### ARCH-09 PO 写入转换已单点化，仓库错误映射已补枚举与 dberr/网络分类（低，部分修复）

**状态与修复进展**：`mapRepoError` 已区分 NotFound/约束冲突/连接或基础设施不可用/内部错误——`ent.IsNotFound` → `biz.ErrTodoNotFound`，`ent.IsConstraintError` → `biz.ErrTodoConflict`，`sql.ErrConnDone`/`driver.ErrBadConn`、超时/临时 `net.Error` 与 `dberr` 基础设施 sentinel → `biz.ErrTodoUnavailable`，参数/编程类 `dberr` sentinel 仍归 `ErrTodoInternal`，均保留 cause（`internal/data/todo.go:32-74`）；`TODO_CONFLICT`/`TODO_UNAVAILABLE` 已加入 proto 枚举与 JSON 目录，biz 使用枚举值（`api/todo/v1/error_reason.proto:15-16`、`internal/biz/todo.go:39-46`）。`CreateTodo` 改为 `newTodo` + `applyTodoPO` 整体写入 PO 字段（`internal/data/todo.go:386-431`）。测试见 `internal/data/extra_test.go:26-139`、`internal/biz/todo_test.go:927-948`。

**仍存在**：`mapRepoError` 仍未区分序列化失败/死锁/驱动超时等重试场景，也没有真实 PostgreSQL 约束/断连/序列化错误契约测试；`UpdateTodo`/`DeleteTodo` 仍直接操作 Ent builder 不经统一 PO 应用逻辑；`dberr` 校验类 sentinel 归 Internal 是合理边界但仍缺更多驱动错误分类示例。

**证据**：

- `applyTodoPO` 通过反射按 Ent `json` 列标签整体写入 `Create` Mutation，ID 单独 `SetID`，零值时间保留 schema 默认（`internal/data/todo.go:386-431`）；`UpdateTodo`/`DeleteTodo` 仍直接操作 Ent builder（`internal/data/todo.go:436-464`）。
- `unavailableDatabaseErrors` 仅列 `ErrNilConfig`/`ErrNilDB`/`ErrUnsupportedDBType`/`ErrInvalidPoolConfig`/`ErrEmptyDSN`/`ErrInvalidDSN`（`internal/data/todo.go:32-39`），`isUnavailableError` 检查两类 `database/sql` sentinel、超时/临时 `net.Error` 与上述列表（`:60-74`）。
- `error_reason.proto` 已含 `TODO_CONFLICT`/`TODO_UNAVAILABLE` 枚举，`i18n/locales/en.json:5-6` 与 `zh-CN.json:5-6` 已补翻译；目录一致性测试 `internal/pkg/i18n/catalog_test.go:9-39` 覆盖枚举键。

**影响**：

- PO 写入字段来源已统一到 `newTodo`/`applyTodoPO`，新增字段不易漏写；错误原因枚举与 i18n 契约对齐。
- 序列化/死锁/部分驱动错误仍表现为 500 `TODO_INTERNAL_ERROR`，上层无法稳定决定重试；`UpdateTodo`/`DeleteTodo` 与写入转换逻辑仍不完全对称。

**建议**：

- 继续在 data 层补序列化/死锁等可重试分类并增加真实 PostgreSQL 错误测试，将其集中在 data 的具体仓库层而非塞进 `internal/pkg/errs`。
- 明确 Ent 生成实体即 PO 的规范，评估 `UpdateTodo`/`DeleteTodo` 复用统一字段应用逻辑。

### ARCH-10 Ent 生成物/手写 schema 边界与“无迁移”约定不清（低，未修复）

**证据**：

- Ent 由 `//go:generate` 触发（`internal/data/ent/generate.go:5`），`make generate` 执行 `go generate ./...`（`Makefile:38-43`），但注释只写“生成 Wire、mock 与整理依赖”，未点名 Ent。
- AGENTS.md 生成文件保护清单只列 `*.pb.go`、`*_grpc.pb.go`、`*_http.pb.go`、`wire_gen.go`、内嵌 openapi、mocks（`AGENTS.md:255-260`），未列 `internal/data/ent/` 生成代码，而 `Makefile:100` 覆盖率门禁又把 `internal/data/ent/` 当生成代码排除。
- 手写 schema 位于生成树内（`internal/data/ent/schema/todo.go`、`mixin.go`）。
- 模板约定不提供迁移工具/自动建表（`docs/gap-analysis.md`、`internal/conf/conf.proto:360-363` 保留 `auto_migrate` 为 reserved），但生成目录仍跟踪 `internal/data/ent/migrate/migrate.go`、`schema.go`（生成头 `// Code generated by ent, DO NOT EDIT.`），生成客户端还 import 该包（`internal/data/ent/client.go:15`）。

**影响**：

- 贡献者可能不知道 Ent 输出属于禁止手改/必须重新生成集合，修改生成文件或遗漏 `make generate` 风险增加。
- schema 与生成输出混放使“哪些可手写”不直观。
- 保留的 migrate 包与“无迁移工具”约定形成认知冲突，增加生成面与文档解释成本。

**建议**：

- 在 AGENTS.md/Makefile 明确列出 `internal/data/ent/**`（除 `schema/`、`generate.go` 等手写入口）为生成物，增加显式 `make ent` 或把 Ent 生成写入 `make generate` 注释/文档。
- 手写 schema 移出生成目录（如 `internal/data/schema`）或清晰标注归属。
- 决定是否保留 Ent 默认 `migrate` 生成输出，若保留需说明“仅标准生成代码、不提供迁移工作流”，否则通过生成选项过滤并同步测试。

### ARCH-11 AGENTS/文档细则与实现漂移（低，部分修复）

**证据**：

- AGENTS.md 规定 service 部分更新使用 `fieldmask.Update`（`AGENTS.md:102-110`），实际是手写 `buildTodoPatch`（`internal/service/todo.go:276-308`，校验更严格但未调用库）。
- AGENTS.md 测试接缝要求 service 测试伪造用例（`AGENTS.md:191-192`），实际 service 测试在 biz 仓库层伪造并以真实 `biz.NewTodoUsecase` 构造 service（`internal/service/todo_test.go:23-24`、`extra_test.go:53`）。
- AGENTS.md 允许 `biz` 仅为错误原因枚举导入 `api/...`（`AGENTS.md:85-87`），实际 `internal/biz/todo.go:8` 导入整个生成包 `api/todo/v1` 并引用枚举（`:36-44`），Go 包级导入使 DTO 变化也进入 biz 编译依赖。
- 中间件顺序文档与代码漂移：AGENTS.md 与 `docs/configuration.md:289-295` 写为 `幂等 → i18n.Errors → errs 归一化 → protovalidate 校验`，代码实际为 `i18n.Errors → protovalidate 校验 → 幂等 → errs 归一化`（`internal/server/middleware.go:130-150`）。

**影响**：

- 规范与实现不一致时无法以 AGENTS.md 作为可靠审查清单；中间件顺序描述错误会让新增中间件挂错层级（例如决定幂等是否缓存校验错误/语言翻译结果）。
- （已修复）原 `internal/job` 的 Todo 示例任务已迁移到组合根 `cmd/kratos-wsx-layout/jobs.go`（`registerTodoJobs`），`internal/job` 不再导入 `internal/biz`，`docs/packages.md` 与 `docs/packages/job.md` 的“通用调度器与 Todo 示例独立”表述已与实现一致。
- 整包导入 API 使错误原因与 DTO 生成包耦合，拆分 API 包或替换传输契约时 biz 被动跟随变更。

**建议**：

- 对齐 fieldmask 规则（真正采用 `fieldmask.Update` 并保留可变字段校验，或把 AGENTS.md 表述改为“可手写等价补丁构建并校验只读/未知路径”）。
- 把 Todo 示例任务移出通用 `internal/job` 或修正文档（已完成：任务迁至 `cmd/kratos-wsx-layout/jobs.go`，相关测试移至 `jobs_test.go`，文档已同步）。
- 若需 biz 与 API 生成包解耦，将错误原因放到轻量独立生成包/仅含常量输出，否则在规则中明确整包导入取舍。
- 以当前 `middleware.go` 为准同步 AGENTS.md 与 `docs/configuration.md` 的中间件顺序，并补顺序断言测试。

### ARCH-12 对象存储/文件模块未接入装配，预留 S3 配置未校验，`file.HTTPHandler` 位于 pkg 并绕过业务中间件（中，未修复，新增）

**证据**：

- `conf.Bootstrap` 已声明预留 `S3` 字段（`internal/conf/conf.proto:43-44`）与完整 `S3` 消息（`:324-350`），注释称“启用时会校验 endpoint、bucket 与凭据配置”，但 `conf.Validate` 没有 `validateS3` 调用（`internal/conf/validate.go:13-62`），`configs/config*.yaml` 也未提供默认值；`cmd/kratos-wsx-layout/wire.go:22-48` 与 `providers.go` 无 S3/file provider，`go list -deps ./cmd/kratos-wsx-layout` 不包含 `storage`/`file`/`redirect`。
- `internal/pkg/storage` 新增基于 MinIO Go SDK 的 `S3Store`（`internal/pkg/storage/s3.go:26-178` 等，支持静态/IAM 凭证、path-style、分片上传、预签名、Bucket 确保），但仅为包内能力；`go.mod:20` 已引入 `github.com/minio/minio-go/v7 v7.4.1` 直接依赖及多条 MinIO 间接依赖，默认服务二进制不装配却需承担依赖/升级/审计面。
- `internal/pkg/file/file.go:82-443` 的 `Service` 依赖 `storage`/`idgen`，职责较纯；但 `internal/pkg/file/http.go:15-17` 直接导入 `errs`/`response`/`storage`，`HTTPHandler.Upload`/`Download`（`:95-181`）自行处理 multipart/下载并直接调用 `response.EncodeResponse`/`response.EncodeError`（`:131,213-214`），错误映射 `normalizeHTTPError` 输出固定英文 Reason（`:219-241`）。
- `docs/packages/file.md:151-159` 已承认 `HTTPHandler` 只经过 Kratos HTTP Filter，不进入一元业务中间件（鉴权/限流/幂等/超时/i18n 错误翻译），需调用方自行在 Filter/网关包装；这属于“传输层适配器放在 `internal/pkg` 并依赖应用响应契约”的位置问题，而非单文档遗漏。

**影响**：

- 模板使用者填入 `s3:` 配置并期望生效时既不会启动报错也不会获得 S3 能力，注释承诺的“启用时会校验”与实现不符，放大 ARCH-06 的“配置与装配脱节”。
- 默认 `go.mod`/构建/测试承担未装配 S3 SDK 体积与供应链面；按需删除 `internal/pkg/file` 或 `storage/s3.go` 需同步清理直接依赖。
- 若直接按 `docs/packages/file.md` 注册 `file.HTTPHandler`，上传/下载端点会绕过鉴权、限流、幂等、业务超时与错误本地化，且与业务统一响应/错误翻译形成两套边界（`pkg` 基础设施反过来依赖 `response` 信封），其他传输（gRPC/自定义资源）无法复用文件能力。

**建议**：

- 明确二选一：若默认提供对象存储/文件能力，则补齐 `conf.Validate` 的 S3 校验（与 `storage.NewS3Store` 参数一致）、`configs` 默认值、Wire provider、健康/清理与 HTTP 注册接缝（经 `internal/server` 资源注册，复用统一中间件与 i18n）；若暂不装配，则把 `file`/`S3Store` 标注为按需模块并移出默认直接依赖（构建标签/示例目录），同时避免注释造成“已可启用”的误判。
- 将 HTTP/传输适配从 `internal/pkg/file` 移到 `internal/server` 或 service 边界（保留 `Service` 的存储/文件能力），由传输层负责错误编码、鉴权、限流、幂等、i18n 与 `Upload/Download` 路由包装，`internal/pkg` 不反向依赖应用响应信封。
- 增加“配置开启→校验失败/成功→提供者可被 Wire 注入”的测试，防止预留配置继续沉默失效。

### ARCH-13 `redirect` 仅 HTTP 有效，gRPC/非法 tuple 已隔离且 3xx 已纳入观测（低，已修复，新增）

**状态**：已修复（基线 `965c738` + 当前工作树修复批次）。

**已修复证据**：

- `errs.RedirectSupported(ctx)` 仅在 HTTP 或无 transport 兼容场景保留重定向；`errs.Server()` 与 `i18n.TranslateError` 将 gRPC 等非 HTTP transport 的重定向错误转换为 `errs.UnsupportedRedirect()`（HTTP 501 / gRPC `Unimplemented`，Reason `REDIRECT_UNSUPPORTED`，消息不包含 Location）（`internal/pkg/errs/errs.go:337-375`、`internal/pkg/i18n/i18n.go:170-180`）。
- `errs.IsRedirect`、`response.EncodeResponse`/`EncodeError` 校验 typed nil、Location（`ValidateLocation`）与状态码（301/302/303/307/308），非法 Redirector 输出 500 统一信封而非调用 `http.Redirect`（`internal/pkg/errs/errs.go:380-402`、`internal/pkg/response/response.go:54-100,235-260`、`internal/pkg/redirect/redirect.go:55-136`）。
- `SlowThreshold` 与 `metrics.ServerMiddleware` 显式识别 Redirector，按实际 3xx 状态码与 `REDIRECT` reason 记录且日志不输出 error/目标 URL（`internal/pkg/logger/middleware.go:23-86`、`internal/pkg/metrics/metrics.go:104-161`）。
- 测试覆盖 HTTP 保留/gRPC 排除 Location、typed nil/非法 tuple、响应编码拒绝与日志/指标标签（`internal/pkg/errs/redirect_test.go:64-133`、`internal/pkg/i18n/i18n_test.go:366-390`、`internal/pkg/response/response_test.go:473-540`、`internal/pkg/logger/logger_extra_test.go:264-322`、`internal/pkg/metrics/extra_test.go:62-109`）。

**残留**：便捷构造器仍不返回 error，构造阶段不校验空/非法 Location，依赖 `Valid()` 与消费侧校验（`utilities.md` U-18 部分修复）；HTTP `logHTTPBoundaryError` 仍跳过重定向，但请求级 SlowThreshold 已记录 3xx/REDIRECT。

**影响**：共享 RPC 误用重定向已得到稳定 Reason/状态码且不泄露 Location；非法 tuple/typed nil 不再触发 panic 或非法响应；3xx 跳转不再被误记为 500/ERROR。

**建议**：保持跨传输与观测回归测试；后续可考虑严格构造器 `Must...` 或返回 error 的新 API。

## 3. 方案权衡

### 3.1 组合根：单一 `providers.go` vs 按模块拆分 ProviderSet

- 保持现状：上手最快、Wire 依赖图集中可读；但每加资源/基础设施都改同一文件，替换 Todo 成本随模块数线性上升。
- 按模块拆分并用切片聚合注册项（推荐渐进采用）：每个资源/基础设施自带 ProviderSet 与少量注册函数，`cmd/kratos-wsx-layout/wire.go` 只列模块；Wire 支持通过 provider 构造 `[]T` 合并，改动局限模块内。代价是文件增多、需约定聚合函数命名；相比通用注册框架或反射，显式切片更贴近 Go/Wire。
- 不建议为“插件化”引入运行时注册表：模板应保持编译期依赖可见与可测试。

### 3.2 列表过滤/排序：通用查询框架 vs 每资源显式实现

- 每资源显式实现（现状）：类型直观、可针对存储优化；代价是 300 行级样板与三处语义同步。
- 完全通用 Repository/查询框架：消除样板，但易隐藏 SQL 行为、失去资源特化优化，也与 AGENTS.md“仓库接口按资源声明”的简洁目标冲突。
- 折中（推荐）：只抽取字段描述符 + 过滤 AST/操作符 + 排序/分页类型 + AIP/Ent 编译辅助，仓库接口仍按资源显式声明；资源只提供字段元数据与少量特化钩子，保留类型安全与存储控制点。

### 3.3 事务接缝：`*Data.WithTx` vs biz 级显式事务

- 事务绑定到 `context` 让仓库自动感知：调用方透明，但易在事务范围外混入非事务操作，隐式行为难调试。
- 在 biz 暴露 `TxManager`/`WithinTx(ctx, fn)` 并在回调中通过事务内仓库工厂或上下文执行：显式表达原子边界，符合依赖倒置（biz 定义接口、data 实现）。代价是签名略重，需有禁止嵌套/事务外误用约束。
- 让每个仓库方法带事务参数：污染接口，不适合模板。
- 推荐显式回调式 `WithinTx`，保留 `data` 内部 `WithTx` 为实现细节，明确 `Transactor` 注入关系，避免业务层拿到 `*data.Data`。

### 3.4 `Data` 访问面：窄接口 vs 保留 `DB()/Ent()/Redis()`

- 保留宽访问器：复杂报表/原生 SQL 方便，但把 PO/ORM 客户端暴露给所有 `data` 调用方，削弱仓库边界，替换存储改动面扩大。
- 完全隐藏原生 SQL：边界最干净，但复杂报表/批处理可能被迫绕过框架或复制客户端。
- 折中（推荐）：对 `service/biz/cmd` 隐藏原始客户端，仅在 `internal/data` 内提供受控 SQL runner；确需跨包能力时以领域化窄接口暴露（只暴露该模块需要的 Query/Exec/健康检查），不返回 `*sql.DB`/`*ent.Client`；同时删除重复事务适配与影子 Redis 封装。

### 3.5 `internal/pkg`：全家桶 vs 核心 + 可选模块

- 全家桶（现状）：新项目“开箱有”，但依赖、测试与文档体量大，易出现“有配置无装配”的假象，`go.mod` 体积对每个派生项目都是成本。
- 只留核心：模板更轻，但用户需自行寻找/复制常用基础设施，削弱模板价值。
- 分层（推荐）：明确“默认装配核心”（errs/consts/logger/configx/idgen/security/auth/health/metrics/response 等）与“按需模块”（cache/client/registry/MQ 适配器/时序库/邮件/对象存储与文件等）。按需模块要么接入可选 ProviderSet 与真实配置，要么以独立目录/模块/构建标签隔离依赖；删除未实现配置开关或启动时明确拒绝；文档按索引 + 每包详细文档分层维护。

### 3.6 流校验位置：传输层 vs service 边界

- 只在 transport 中间件校验（现状一部分）：一元接口一致且不污染 service，但流式需每种传输自行实现逐帧包装（HTTP WebSocket/SSE 与 gRPC 易不一致），service 被 job/MQ 调用时没有 DTO 校验。
- 只在 service 校验：各传输天然一致，但每个 Handler 重复调用且易遗漏；一元中间件的 protovalidate/field_behavior 规则失效，错误归一化分散。
- 推荐：transport 负责 DTO 形状/字段规则校验，但为 HTTP 与 gRPC 提供同一套逐帧 stream wrapper（复用 `validateRequest` 与错误映射），service 只保留领域规则；明确所有 service 入口接受已校验 DTO，并为非传输入口提供带校验构造。关键是单一实现、单一错误 reason，并移除 `SyncTodos` 重复 protovalidate。

### 3.7 流式元数据：手写路径表 vs 从 proto 派生

- 手写常量简单直接，但 `streamingHTTPPaths` 与 `streamingHTTPOperations` 两处已证明同步成本，新增资源易漏停机/超时语义。
- 从 proto descriptor/生成代码在构建期生成统一 `StreamRegistry`（路径、超时策略、传输类别、OpenAPI 标注来源），`cmd/openapi-envelope/main.go:1-3,44-48` 已解析 descriptor，可复用同一来源。代价是生成器多一步校验与生成常量，但把手写同步变成生成期检查，收益明显。

### 3.8 对象存储/文件与重定向模块落位：`internal/pkg` 复用件 vs 传输/资源边界

- 全部放在 `internal/pkg`（现状）：`storage` 接口与 `LocalStore`/`S3Store`、`file.Service` 便于复用且包内测试充分；但 `file.HTTPHandler` 把传输适配、响应信封和固定错误映射带入 pkg，绕过统一中间件，并让未装配模块占据默认直接依赖（`minio-go`）。
- 下沉传输适配但保留基础设施（推荐渐进）：`storage` 保持纯存储能力包；文件业务能力按需上移到 service/biz 或独立可选模块；HTTP/gRPC 处理器放入 `internal/server`/service 边界并复用统一中间件、错误与 i18n。若暂不提供默认装配，则把 S3/file 依赖移入可选目录/构建标签并明确标注，而不是“配置已定义但无校验无 provider”。
- `redirect` 保持仅 HTTP 语义的错误封装位置合理，但应在 HTTP/gRPC 边界显式分流并补充观测，不把“保留重定向”扩散成跨传输通用行为。

## 4. 非目标与边界

- 本文聚焦架构设计：分层边界、模块职责、依赖方向、装配与可扩展性；不评审具体业务正确性、安全性细节、性能基准或覆盖率数值。
- 不重复文档事实：配置项/默认值/环境变量见 `docs/configuration.md`；各包 API 与行为见 `docs/packages.md` 与 `docs/packages/`；ORM 选型比较见 `docs/database-orm.md`；能力补齐清单与状态见 `docs/gap-analysis.md`；分层规则原文见 `AGENTS.md`。本文只对照这些约定指出差异与设计取舍。
- 不提议引入迁移工具、第二套 ORM、微服务拆分、运行时插件系统或通用反射式 DI 框架；不修改示例资源行为契约与 API 兼容性。
- 本次任务只更新本文件（`docs/design/architecture.md`），不修改代码、其他文档、`docs/design-review.md`、README、CHANGELOG，也不执行 `git commit`；文中建议按影响与成本权衡，未要求一次性全部实施。
- 结论基于基线 `965c738` 及包含后续未提交修复批次的工作树；若后续修改 `server`、`providers.go`、`internal/pkg` 或 `internal/data`，应重新核对行号与引用事实。

## 5. 相关文件

- 规范与既有文档：`AGENTS.md`（分层与依赖规则、生成物/测试接缝约定）；`docs/configuration.md`（配置项、启动校验、中间件顺序、预留 S3 说明）；`docs/database-orm.md`（Ent 选型与替换边界）；`docs/gap-analysis.md`（能力补齐清单与依赖状态）；`docs/packages.md`、`docs/packages/`（各包 API，含 `packages/file.md`、`packages/redirect.md`、`packages/storage.md`）；`README.md`（第 349-351 行 client/registry 运行时描述与实际装配不一致）。
- 分层与传输：`cmd/kratos-wsx-layout/wire.go`、`wire_gen.go`、`providers.go`、`jobs.go`、`main.go`；`internal/server/http.go`、`grpc.go`、`middleware.go`、`stream.go`、`shutdown.go`、`grpc_health.go`、`openapi.go`；`internal/service/todo.go`、`filter.go`、`service.go`；`internal/biz/todo.go`、`biz.go`；`internal/data/data.go`、`todo.go`、`ent/schema/todo.go`、`ent/schema/mixin.go`、`ent/generate.go`、`ent/migrate/`；`internal/job/scheduler.go`。
- 基础设施与配置：`internal/conf/conf.proto`、`validate.go`、`database.go`；`internal/pkg/database/ent/db.go`、`redis/redis.go`、`dberr/errors.go`；`internal/pkg/health/health.go`；`internal/pkg/i18n/i18n.go`、`response/`、`auth/`、`redirect/redirect.go`；`internal/pkg/storage/storage.go`、`s3.go`；`internal/pkg/file/file.go`、`http.go`；`internal/pkg/cache/`、`client/`、`registry/`、`mq/` 等未装配按需模块。
- 生成与测试：`Makefile`、`buf.gen.yaml`、`buf.gen.config.yaml`、`cmd/openapi-envelope/main.go`；`api/todo/v1/todo.proto`、`todo_http.pb.go`；`internal/service/todo_test.go`、`extra_test.go`、`internal/server/server_test.go`、`redirect_test.go`；`test/integration/contract_test.go`、`harness_test.go`、`http_test.go`。
