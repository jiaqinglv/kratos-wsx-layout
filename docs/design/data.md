# 业务分层与数据层设计审查

- 审查范围：`service` / `biz` / `data` 的边界、DTO/DO/PO 归属与转换、仓库接口与 `ListOption`、过滤/排序/分页契约、`UpdateTodo` 补丁与原子更新、`WithTx` 语义、Ent schema/生成代码、数据库驱动与错误映射、无 migrations 约定、测试/fake/mocks、`internal/pkg/storage`（LocalStore/S3Store）与 `internal/pkg/file` 的接线衔接、`S3` 预留配置与启动校验，以及 `gitea.com/ljq/db` 未来迁移衔接。
- 审查基线：当前仓库 `HEAD`（`965c738`，2026-12-20）；工作树包含后续未提交修复批次，状态与行号按当前工作区核对。上一版基线为 `b136184`，本文在问题清单中标注各问题的当前修复状态并补充新发现。
- 本文只记录设计现状、真实问题与权衡；既有配置字段、中间件顺序和基础设施完整契约已在 `AGENTS.md`、`docs/database-orm.md`、`docs/packages/database.md`、`docs/packages/errs.md`、`docs/packages/storage.md`、`docs/packages/file.md`、`docs/configuration.md` 中说明，本文不重复展开。

## 1. 现状与设计意图

### 1.1 分层边界与依赖方向

当前实现整体遵循 `AGENTS.md` 的分层规则：

- `service` 主要导入 `api/todo/v1`（DTO）、`internal/biz`（DO）和 AIP/validation 工具，不导入 `data`；唯一额外依赖是 `internal/service/ws_space.go` 导入 `wsx` 承载 WebSocket Space 运行时状态（仍禁止 PO 与存储客户端）；`convertTodo` / `convertTodoReply` / `convertTodoStatus` 在 service 内完成 DTO↔DO 转换（`internal/service/todo.go:319-369`）。
- `biz` 仅因 `ErrorReason` 枚举导入 `api/todo/v1`（`internal/biz/todo.go:8,34-45`），拥有 DO、用例、仓库接口、领域错误和过滤/排序类型；不依赖 `service`、`data` 或 Ent。
- `data` 导入 `biz` 实现 `biz.TodoRepo`，使用 `internal/data/ent` 的生成 Ent 客户端和 `internal/data/ent/predicate`；`NewTodoRepo` 返回 `biz.TodoRepo` 接口（`internal/data/todo.go:95-102`）。
- `cmd/kratos-wsx-layout` 通过 Wire 装配 `data.NewData` → `data.NewTodoRepo` → `biz.NewTodoUsecase` → `service.NewTodoService`（`cmd/kratos-wsx-layout/wire_gen.go:27-35`）。`data.ProviderSet` 只暴露 `NewData` 与 `NewTodoRepo`（`internal/data/data.go:30-36`）。
- `internal/pkg/storage` 与 `internal/pkg/file` 已实现对象存储抽象、本地/S3 实现与上传下载封装（`internal/pkg/storage/storage.go:32-45`、`internal/pkg/storage/s3.go:26-60`、`internal/pkg/file/file.go:82-134`、`internal/pkg/file/http.go:41-80`），但当前没有任何 `internal/data`、`biz`、`service`、`cmd` 代码导入它们（已用 `grep` 核对），属于“模块可用、模板未接线”的状态，见 D-16。

设计意图是：service 做传输层解析和 DTO 转换，biz 拥有业务规则与 DO，data 拥有存储形态与查询翻译；换存储实现时不应改动 service/biz。当前没有发现反向 import，主要问题集中在“事务能力”“接口易误用”“契约重复”“存储侧一致性”以及新增对象存储/文件模块尚未建立 data 层接缝。

### 1.2 DO、PO 与转换

- DO 是 `biz.Todo`（`internal/biz/todo.go:59-68`），字段为 `uuid.UUID`、普通值类型和 `TodoStatus`，不含 Ent tag/类型。
- PO 直接复用生成的 `internal/data/ent.Todo`；仓库没有另建手写 PO struct。`newTodo`（DO→`*ent.Todo`，`internal/data/todo.go:99-113`）和 `toBiz`（`*ent.Todo`→DO，`internal/data/todo.go:115-131`）是 data 内的自由函数，符合“data 拥有 PO/转换”的方向；`CreateTodo` 通过 `newTodo` 构造 PO 后由 `applyTodoPO` 将 PO 导出字段整体写入 Ent Create builder（零值 ID/时间保留 schema 默认，`internal/data/todo.go:386-431`），并仍强制 `po.Status = todoStatusActive`，详见 D-13。
- `service.convertTodo` 创建路径只取可变字段，忽略客户端 ID 和时间戳（`internal/service/todo.go:319-331`）；`convertTodoStatus` 显式映射领域状态和 API 枚举，避免数值静默偏移（`internal/service/todo.go:358-369`）。
- `TodoStatus` 在 biz 中定义（`internal/biz/todo.go:47-57`），data 常量改为引用 biz（`internal/data/todo.go:19-23`），但 Ent schema 仍以字面量 `Default(1)` 表示 active（`internal/data/ent/schema/todo.go:34`）。

### 1.3 仓库接口与 ListOption

`biz.TodoRepo` 定义 `FindByID`、`ListTodos(ctx, ...ListOption)`、`CreateTodo`、`UpdateTodo(ctx, id, TodoPatch)`、`DeleteTodo`（`internal/biz/todo.go:299-306`）。`ListOptions` 只含领域过滤树、`[]TodoOrder`、`Offset`、`Limit`（`internal/biz/todo.go:311-317`），由函数式选项 `ListFilter` / `ListOrderBy` / `ListOffset` / `ListLimit` 填充；`NormalizeListOptions` 负责应用选项、填充 default limit 并检查 offset/limit 上下界（`internal/biz/todo.go:347-359`）。

实际调用链中：

- `TodoUsecase.ListTodos` 现在先在用例层调用 `NormalizeListOptions` 完成归一和校验，再把归一后的选项传给仓库（`internal/biz/todo.go:379-391`）；单测断言非法分页不会进入仓库（`internal/biz/todo_test.go:907-929`）。
- `data.todoRepo.ListTodos` 仍再次调用 `biz.NormalizeListOptions`（`internal/data/todo.go:123-127`），属于重复防线，但避免了仓库实现裸奔。
- service 自己调用 `biz.NormalizePageSize` 把 API `page_size` 归一为默认 20 / 最大 1000（`internal/biz/todo.go:286-295`，`internal/service/todo.go:76-82`），并为了探测下一页多取一条传给仓库（`internal/service/todo.go:126-132`）。
- `MaxListLimit = MaxPageSize + 1` 的注释明确写着“service 为判断是否还有下一页会多取一条”（`internal/biz/todo.go:14-22`），即仓库上限常量仍直接编码了 service 的分页实现细节。
- biz/service 的 fake 仓库仍各自调用 `NormalizeListOptions` 并复刻过滤/排序校验（`internal/biz/todo_test.go:44-58`，`internal/service/todo_test.go:50-60`）。

### 1.4 过滤、排序与分页契约

- `TodoFilter` 是存储无关的表达式树：`FilterAnd` / `FilterOr` / `FilterNot` / `FilterCompare`，比较值使用 `Value any`（`internal/biz/todo.go:114-122`）。`TodoFilter.Match` 在 Go 内存中实现同一套语义（`internal/biz/todo.go:129-257`），生产路径不调用它，主要被 biz/service 的测试 fake 和单测使用。
- service 在 `internal/service/filter.go` 使用 `go.einride.tech/aip/filtering` 解析 `filter`，把 AST 转成 `TodoFilter`；声明字段与 `biz.TodoField*` 常量共享（`internal/service/filter.go:18-33`），并在 service 边界校验字段、运算符和值类型（`internal/service/filter.go:142-238`），包括把 `id` 解析并规范化为标准 UUID 字符串（`internal/service/filter.go:203-216`）。
- data 在 `buildTodoFilter` / `buildTodoCompare` 中再次按字段和运算符类型切换，转换为 Ent `predicate.Todo`，非法输入返回 `biz.ErrTodoInvalidArgument`（`internal/data/todo.go:159-320`）。
- 排序由 `biz.IsValidTodoOrderField` 限制为 `id/title/created_at/updated_at`（`internal/biz/todo.go:276-284`），data 的 `buildTodoOrders` 映射为 Ent order；未指定排序时默认 `id`，且始终保证最终排序键包含 `id` 作为 tie-breaker（`internal/data/todo.go:138-143,322-349`）。
- 分页为 offset/limit；service 使用 AIP `pagination.ParsePageToken`/`PageToken.Next`（`internal/service/todo.go:50-83,121-146`）。AIP 的 token checksum 覆盖除 `page_token`/`page_size` 外的请求字段，因此 filter/order 变化会被校验拒绝，但底层仍是 offset 翻页，不提供一致快照；`WatchTodos` 复用同一参数解析，但只返回一页 snapshot，不返回下一页 token（`internal/service/todo.go:186-208`）。
- 集成契约测试现在在 SQLite 与 PostgreSQL 容器上共享 `runTodoRepoContract`，覆盖过滤树、排序、分页、更新与软删除（`test/integration/contract_test.go:40-358`，`test/integration/containers_test.go:60-88`）；但跨驱动校验仍以静态数据集为主，尚未覆盖大小写/排序规则差异与并发写入。

### 1.5 UpdateTodo 补丁与原子更新

- DO 侧用 `TodoPatch{Title *string, Content *string, Completed *bool}` 表示“nil 不改，非 nil 覆盖”，包含空判断 `IsEmpty`（`internal/biz/todo.go:70-80`）。
- service 的 `buildTodoPatch` 校验 `update_mask`：空 mask、只读/未知路径、`*` 与其他路径混用均返回 `ErrTodoInvalidArgument`；`*` 单独出现时构造三个字段的补丁（`internal/service/todo.go:276-308`）。
- biz 用例校验 id 非空、patch 非空、title 非空（`internal/biz/todo.go:401-409`）；data 再次校验 id/patch 后使用 `UpdateOneID(id).Where(status=active)`，只 `Set*` 补丁中非 nil 的字段，通过单次 `UPDATE` 原子执行并返回更新后的 DO（`internal/data/todo.go:381-405`）。软删除由 `DeleteTodo` 把 `status` 改为 deleted，所有读取路径过滤 active（`internal/data/todo.go:407-421`，`internal/data/todo.go:104-128`）。`updated_at` 由 Ent `UpdateDefault(time.Now)` 维护（`internal/data/ent/schema/mixin.go:38-43`，生成代码 `internal/data/ent/todo_update.go:136,324-325`）。
- 契约测试验证了零值字段按 mask 生效、未包含字段保留（`test/integration/contract_test.go:544-590`），但仍未引入并发版本或条件更新。

### 1.6 WithTx 语义

`Data.WithTx(ctx, fn)` 定义在 data 层（`internal/data/data.go:301-385`）：

- 入口校验 `d`/`d.db` 已初始化，并对 `ctx == nil` 与 `fn == nil` 返回包装 `dberr.ErrNilContext` / `dberr.ErrNilTransactionFunc` 的错误（`internal/data/data.go:313-322`）；对应单测确认未开启事务（`internal/data/extra_test.go:353-374`）。
- 优先在 `d.database.Driver().Tx(ctx)` 开启事务；回调拿到一个派生 `*Data`：其 `db` 是绑定到事务的生成 Ent 客户端（`txEntDriver`），`database` 是 `WithDialectTx` 返回的受管 SQL 客户端；`sqlDB` 置为 nil，因此事务内 `DB()` 返回 nil，防止 `*sql.DB` 绕过事务（`internal/data/data.go:327-343,387-393`）；仅构造了 Ent 客户端而无 wrapper 时走 `d.db.Tx(ctx)` 回退分支，此时 `database` 为 nil（`internal/data/data.go:344-359`）。`Redis`/`Snowflake` 与父 `Data` 共享。
- 提交/回滚语义已修正：回调返回错误时回滚并保留原错误链，回滚错误非 `sql.ErrTxDone` 时通过 `errors.Join` 合并；`commit` 失败会设置错误并触发 defer 回滚（该路径已有测试断言 `commits=1, rollbacks=1`），`commit` 成功设置 `committed = true` 避免重复回滚；panic 时回滚并原样重抛（`internal/data/data.go:361-384`，`internal/data/extra_test.go:382-415,436-449`）。
- 嵌套事务被 `txEntDriver.Tx/BeginTx` 拒绝，返回 `entdb.ErrTransactionUnsupported`（`internal/data/data.go:268-276`）。
- 已知限制被明确记录：事务绑定 Ent 客户端不继承父客户端的 hooks/interceptors（`internal/data/data.go:282-299`）；`*sql.DB` 不绑定事务；仅手工构造只含 Ent 的 `Data` 时 `Database()` 为 nil；panic 分支的 rollback 错误仍被 `_ =` 丢弃（`internal/data/data.go:362-368`）。
- 没有对外暴露事务选项（isolation/read-only）；`entdb` 自身提供 `TransactionContextOptions`（`internal/pkg/database/ent/db.go:777-807`），但 `Data.WithTx` 只调用 `driver.Tx(ctx)` 或 `d.db.Tx(ctx)`（`internal/data/data.go:327-350`）。

### 1.7 Ent schema 与生成代码

- schema 位于 `internal/data/ent/schema/todo.go` 和 `mixin.go`：`IDMixin` 用应用生成的 UUIDv7 默认值，`TimeMixin` 用应用侧 `time.Now` 生成 `created_at`（immutable）与 `updated_at`（UpdateDefault）；Todo 有 `title`/`content` MaxLen、`completed`、`status` 默认 1，索引只有 `status` 与 `updated_at`（`internal/data/ent/schema/todo.go:25-43`，`internal/data/ent/schema/mixin.go:14-51`）。
- 生成入口为 `internal/data/ent/generate.go` 的 `ent generate ./schema`；生成代码（含 `migrate` 包）已提交但项目不调用自动迁移。
- 生成代码没有运行时执行 `MaxLen` 校验；长度约束主要由 proto `buf.validate` 在传输边界执行（`api/todo/v1/todo.proto:111-113`，`internal/server/middleware.go:247-256`，流式 `internal/service/todo.go:220-222`），SQLite 手工 DDL 也不强制长度限制。

### 1.8 数据库驱动、错误 sentinel 与 biz errs

- 配置驱动规范化集中在 `conf.NormalizeDatabaseDriver`，支持 `postgres/postgresql`、`mysql`、`sqlite/sqlite3`，输出 `{Type, DeviceName, Dialect}`（`internal/conf/database.go:19-34`）；启动校验调用同一函数（`internal/conf/validate.go:292-303`）。
- 驱动注册集中在 `internal/data/data.go` 的 blank import（`pq`、`go-sql-driver/mysql`、`modernc.org/sqlite`，`internal/data/data.go:21-28`）；`NewData` 复用同一个 `*sql.DB`：`sql.Open` → `ApplyPoolConfig` → `entsql.OpenDB(driver.Dialect, sqlDB)` → `entdb.NewEntClientWithDriver`，再让生成 Ent 客户端使用 `wrapper.DataBase`（`internal/data/data.go:96-143`），避免双连接池/双 Ping。
- `internal/pkg/database` 是迁入后的通用封装：`dberr` 定义共享 sentinel（`internal/pkg/database/dberr/errors.go:17-39`），`dbutil`/`sqlcontract`/`sqlscan` 提供 SQL/分页/扫描 helper，`entdb` 负责受管 SQL、分页、事务和占位符策略，并重导出公共 sentinel（`internal/pkg/database/ent/db.go:38-77`）。这些包不依赖 `internal/data` 或 `biz`。
- 错误映射已分流部分语义：biz 现有 `ErrTodoNotFound` / `ErrTodoInvalidArgument` / `ErrTodoConflict`（409，reason `TODO_CONFLICT`）/ `ErrTodoUnavailable`（503，reason `TODO_UNAVAILABLE`）/ `ErrTodoInternal`（`internal/biz/todo.go:34-46`），其中 Conflict/Unavailable 已使用 proto 枚举值；data 的 `mapRepoError` 对 `context.Canceled`/`DeadlineExceeded` 原样返回，`ent.IsNotFound` → `ErrTodoNotFound`，`ent.IsConstraintError` → `ErrTodoConflict.WithCause`，连接类错误（`sql.ErrConnDone`/`driver.ErrBadConn`、超时/临时 `net.Error`、`dberr` 基础设施 sentinel 列表）→ `ErrTodoUnavailable.WithCause`，其余（含 `dberr` 参数校验类 sentinel）统一 `biz.ErrTodoInternal.WithCause(err)`（`internal/data/todo.go:32-74`）。单测覆盖 nil/context（含包装）、NotFound、重复主键、连接/网络/`dberr` sentinel 及包装错误（`internal/data/extra_test.go:26-139`）以及 biz 错误码与 cause 链（`internal/biz/todo_test.go:932-948`）。`TODO_CONFLICT`/`TODO_UNAVAILABLE` 已加入 `api/todo/v1/error_reason.proto:15-16` 与 en/zh-CN JSON 目录（`internal/pkg/i18n/locales/en.json:5-6`、`zh-CN.json:5-6`）；仍未区分序列化/死锁冲突、更多驱动错误与真实 PostgreSQL 错误测试，见 D-03。
- `internal/pkg/errs` 在服务端中间件兜底把未知错误归一为 500（`internal/pkg/errs/errs.go`，`internal/server/middleware.go` 的中间件顺序见 `AGENTS.md`）。

### 1.9 无 migrations 约定

模板不提供 migrations 工具、迁移文件或自动建表（`docs/database-orm.md:54-65`，`internal/data/ent/schema/todo.go:9-13`）。仓库和集成测试通过手工 SQL 建表：

- 集成测试 DDL 已统一到 `test/integration/ddl.go:12-65` 的 `todoDDLStatements` / `applyTodoDDL` / `createTodoSchema`，按 `sqlite/sqlite3` 与 `postgres` 方言生成表与索引；SQLite harness 调用它（`test/integration/harness_test.go:66`），PostgreSQL 容器测试也调用它（`test/integration/containers_test.go:75-77`）。
- `test/integration/ddl_test.go:10-116` 验证 SQLite 建表后的列类型/非空/默认值/索引；PostgreSQL 在 `assertPostgresTodoSchema` 中校验列、长度与索引（`test/integration/containers_test.go:90-163`）。但 `ddl_test` 对照的是硬编码期望表而非 Ent schema 元数据。
- `internal/data/todo_test.go:19-43` 仍保留一份独立的 `todoSchemaSQL` / `createTodoSchema`，用于包内仓库单测，尚未与 `test/integration/ddl.go` 合并。

手工 DDL 与 Ent schema 仍平行维护，目前没有自动校验 Ent schema 与 DDL 一致；`internal/data/ent/migrate` 是生成产物，未被调用。

### 1.10 测试、fake 与 mocks

- biz 单测内建了完整的内存 `fakeTodoRepo`，真实执行 `NormalizeListOptions`、`TodoFilter.Match`、排序和分页，并记录调用次数（`internal/biz/todo_test.go:16-75`）；仓库接口 mock 由 mockgen 生成到 `internal/biz/mocks/mock_todo.go`，另有 `mock_repo_test.go` 冒烟。
- service 单测又维护了一份独立的 `fakeTodoRepo`，以及 `validateServiceTodoFilter` / `compareTodoOrder` 等过滤、排序验证实现（`internal/service/todo_test.go:30-75,137,221`，`internal/service/filter_test.go`）。data 层测试使用真实 Ent 客户端加内存 SQLite（`internal/data/todo_test.go:45-59`），并用 fake driver 测试 `WithTx` 错误/commit/rollback 路径（`internal/data/extra_test.go:346-450`、`internal/data/tx_main_test.go`、`internal/data/data_extra_test.go`）。
- 集成测试新增真实分层契约：`runTodoRepoContract` 覆盖 CRUD、过滤树、排序、分页、更新 mask 零值、软删除与断裂排序（`test/integration/contract_test.go:40-358`），`runTodoTxContract` 覆盖事务提交/回滚与 `tx.DB() == nil`（`:361-398`），service 级契约覆盖 AIP filter/order/page_token/hasMore 与更新掩码（`:415-639`）。SQLite 与 PostgreSQL 容器共用 repo/tx 契约（`test/integration/containers_test.go:60-88`）；`integration containers` 标签下的 Redis 测试验证 cache/lock（`:165-198`），但 PostgreSQL 尚未跑 service 级 AIP 契约与并发分页/冲突场景。

### 1.11 从 `gitea.com/ljq/db` 迁移的衔接

- `internal/pkg/database` 已迁入 `dberr`、`dbutil`、`sqlcontract`、`sqlscan`、`ent`、`redis`、`tdengine`、`iotdb`、`influxdb`；`gorm` 未迁入且模板禁止与 Ent 双写同一批表（`docs/database-orm.md`）。
- 旧库的硬阻塞已在迁入时处理：不再由封装内部 blank import 具体驱动（由 `internal/data` 统一注册）、PostgreSQL 默认驱动名改为 `postgres`、Redis 使用 `github.com/redis/go-redis/v9`、包名按目录拆分。迁移评估与阶段说明见 `gitea.com/ljq/db/docs/migration-kratos-layout.md`。
- 但本地 `internal/pkg/database/ent/db.go` 相对旧库 `ent/db.go` 已有一批本地硬化改动（例如 `deriveAutoPlaceholderStyle`、`Close` 幂等、`NewEntClientWithDriver` 语义调整；可用 `diff -u gitea.com/ljq/db/ent/db.go internal/pkg/database/ent/db.go` 核对），本地副本已成为事实上的 fork，没有自动同步机制。

### 1.12 设计意图对照小结

| 维度 | 期望 | 当前实现 | 结论 |
|---|---|---|---|
| 依赖方向 | service→biz→data 单向 | 无反向 import；storage/file 未接线 | 核心符合，新增存储模块待接缝（D-16） |
| 模型归属 | DO 在 biz、PO 在 data | PO 为生成的 `internal/data/ent.Todo`，转换在 data | 基本符合，需防止 `Data.Ent()` 泄漏 |
| DTO 转换 | service 边界完成 | `convertTodo`/`convertTodoReply` 内联 | 符合 |
| 过滤/排序 | service 解析、biz 表达、data 翻译 | 三处各自保留校验/语义；已补 SQLite/PostgreSQL 仓库契约 | 仍契约重复，见 D-05 |
| 分页 | service 归一、repo 查询 | 用例先归一，但 repo/fake 仍重复归一，repo 上限仍依赖 service 的 +1 | 部分修复，见 D-04/D-06 |
| 部分更新 | patch + 原子单次更新 | 单条 `UPDATE`，无并发版本 | 原子性符合，冲突语义缺失，见 D-07 |
| 事务 | data 内绑定 tx | `*Data` 回调；nil 校验与 commit 回滚已修，biz 仍无端口 | 部分修复，见 D-01/D-02 |
| 错误 | data 映射为 biz 错误 | 已区分 NotFound/冲突/不可用（含 dberr/网络）/内部错误并纳入 proto 枚举与 JSON 目录；序列化/死锁等仍缺 | 部分修复，见 D-03 |
| Schema/DDL | 单一事实来源 | 集成 DDL 已统一，`data` 单测仍有副本，未对照 Ent schema | 部分修复，见 D-08 |
| 迁移 | 旧库选择性迁入 | 已完成基础设施迁入，本地 fork | 需固化同步政策，见 D-15 |
| 对象存储/文件 | data 层接缝、装配与生命周期清晰 | `storage`/`file` 模块可用但未接线，S3 配置仅预留 | 衔接缺失，见 D-16/D-17 |

### 1.13 对象存储与文件模块现状（预留，未接线）

- `internal/pkg/storage` 定义 `ObjectStore` 接口（Put/Get/Delete/Exists）与公共错误 sentinel `ErrNotFound`/`ErrInvalidKey`/`ErrKeyConflict`/`ErrCommitted`（`internal/pkg/storage/storage.go:20-59`），提供 `LocalStore`（`:91-104`）和基于 MinIO SDK 的 `S3Store`（`internal/pkg/storage/s3.go:26-60,93-132`）。`S3Store` 额外提供 `Stat`、`List`、`PresignGet/Put`、`BucketExists`/`EnsureBucket`（`s3.go:243,317,345-353`），底层 `S3Options` 包含 `Credentials *credentials.Credentials` 与 `Transport` 等运行时字段（`s3.go:26-57`）。
- `internal/pkg/file` 在 `ObjectStore` 上封装 `Service`（大小/类型/扩展名限制、文件名清理、key 策略、预签名）与标准 `net/http` 风格的 `HTTPHandler`（`internal/pkg/file/file.go:42-134,258-322`，`internal/pkg/file/http.go:41-80,120-181`）；`HTTPHandler` 自行把存储/文件错误映射为统一错误信封（`internal/pkg/file/http.go:212-242`），且按 `docs/packages/file.md:151-159` 说明不会自动进入针对生成 RPC 的鉴权/限流/幂等/超时/i18n 中间件。
- `internal/conf/conf.proto` 已在 `Bootstrap` 顶层定义 `S3 s3 = 18` 消息（`internal/conf/conf.proto:43-44,324-350`），但 `conf.Validate` 没有校验该段（`internal/conf/validate.go:13-61`），`configs/config*.yaml` 未提供默认段，`data.NewData` 只接收 `*conf.Data`（`internal/data/data.go:79-84`）而无法看到 `Bootstrap.S3`；`storage`/`file` 也没有进入 `Data`、`data.ProviderSet`、Wire 或 HTTP/gRPC 路由。`docs/configuration.md:206-213` 与 `docs/packages/storage.md:125-127` 已将此记录为预留。

## 2. 问题清单

严重度：高 = 影响分层/事务正确性或未来扩展必须优先处理；中 = 契约易误用、一致性或可替换性有现实风险；低 = 维护性/文档性改进。

修复状态说明：`已修复` 表示当前代码与测试已覆盖；`部分修复` 表示主要症状已缓解但仍有明显缺口；`未修复` 表示相对上一版无实质变化。历史 ID 保持不变，新问题从 D-16 开始编号。

### D-01 高 — 事务能力只存在于 data 层，biz 用例无法编排跨仓库事务（未修复）

- 类型：接口泄漏 / 职责错位 / 事务能力限制
- 证据：`internal/data/data.go:301-343` 的 `WithTx` 回调签名仍直接暴露具体 `*Data`；`internal/data/todo.go:95-102` 仓库在构造时绑定单个 `*Data`；`internal/biz/todo.go:361-391` 的 `TodoUsecase` 只持有 `TodoRepo`，接口（`299-306`）没有事务入口；`cmd/kratos-wsx-layout/wire_gen.go:27-35` 在装配时只创建一次 `todoRepo`；`test/integration/contract_test.go:361-398` 与 `test/integration/http_test.go:151-169` 仍只能在仓库/测试中绕过 biz/service 直接调用 `env.data.WithTx` + `data.NewTodoRepo(tx)`。
- 影响：当前 Todo 用例是单仓库单方法操作，所以问题未暴露；一旦出现“更新 Todo + 写审计/事件/第二个聚合”的用例，biz 无法在不导入 `data` 的前提下保证原子性，典型退路是把部分业务逻辑下沉到 data 或测试/调用方直接操作 `*Data`，破坏分层。仓库方法与会话/事务的绑定是隐含约定，新的仓库实现忘记在 tx 中重新构造就可能静默逃逸事务。
- 建议：在 biz 定义窄的事务/工作单元端口（例如 `TxManager`/`RepoFactory` 或 `WithTx(ctx, func(ctx, repos) error)`），由 data 实现并把事务绑定隐藏在内部；仓库从 tx 上下文/工厂获取，而不是由调用方记忆 `NewTodoRepo(tx)`。在端口落地前，至少在 `AGENTS.md`/仓库注释中明确“仅支持 data 层显式拼接事务，biz 不支持跨仓库事务”，并禁止在 biz 引入 `*Data`。

### D-02 中 — `WithTx` 事务契约不完整：nil 参数与 commit 回滚已修，仍缺选项、嵌套/超时与 hooks 语义（部分修复）

- 类型：事务能力限制 / 数据一致性风险
- 已修复证据：`internal/data/data.go:313-322` 已校验 `d`/`d.db`、`ctx == nil`、`fn == nil` 并分别包装 `dberr.ErrNilContext`/`ErrNilTransactionFunc`；`test/integration/contract_test.go:361-398` 验证提交、回滚与 `tx.DB() == nil`；`internal/data/extra_test.go:382-415` 验证 commit 失败会回滚、回滚错误与 commit 错误合并、`sql.ErrTxDone` 被忽略，`:353-374` 验证 nil 参数不开启事务。
- 未修复证据：`internal/data/data.go:327-359` 仍直接调用 `driver.Tx(ctx)` / `d.db.Tx(ctx)`，没有 `sql.TxOptions`、隔离级别、只读或保存点参数；对比 `internal/pkg/database/ent/db.go:777-807` 已提供 `TransactionContextOptions`。panic 分支 rollback 错误仍被 `_ =` 丢弃（`internal/data/data.go:362-368`）。`newTxEntClient` 明确不复制父 Ent 客户端 hooks/interceptors（`internal/data/data.go:282-299`）。`txData` 与父 `Data` 共享 `redisPool`/`redis`/`snowflake`（`internal/data/data.go:334-343,350-359`），Redis 写入不随 SQL 回滚。嵌套事务仍直接拒绝（`internal/data/data.go:268-276`）。
- 影响：未来需要 `RepeatableRead`/只读事务、嵌套调用或 after-commit 动作时能力不足；事务内 Ent 操作与事务外行为可能不一致（若后续用 Ent hook 实现审计、租户过滤或软删除逻辑，事务内会静默绕过）；在回调中写 Redis 后 SQL 回滚会造成缓存/存储不一致；panic 时丢失回滚失败诊断。
- 建议：明确 `WithTx` 的契约并补充 `WithTxOptions(ctx, opts, fn)`（透传 `sql.TxOptions`，不支持嵌套时返回明确错误）；panic 时记录或合并 rollback 错误但保持重抛。禁止用 Ent hooks 承载正确性逻辑，或提供仓库级显式 hook 管线供 tx/非 tx 共用。对 Redis/对象存储等非事务副作用提供 after-commit 回调，或明确文档化“事务只覆盖 SQL，且共享资源不随事务回滚”。

### D-03 中 — 错误映射已补 NotFound/冲突/不可用与枚举，仍缺序列化/死锁等分类（部分修复）

- 类型：错误映射 / 可观测性与重试
- 已修复证据：`internal/data/todo.go:32-74` 将 `ent.IsNotFound` 映射为 `biz.ErrTodoNotFound`，`ent.IsConstraintError` 映射为 `biz.ErrTodoConflict.WithCause`（409），`sql.ErrConnDone`/`driver.ErrBadConn`、超时/临时 `net.Error` 以及 `unavailableDatabaseErrors` 中的 `dberr` 基础设施 sentinel（`ErrNilConfig`/`ErrNilDB`/`ErrUnsupportedDBType`/`ErrInvalidPoolConfig`/`ErrEmptyDSN`/`ErrInvalidDSN`）映射为 `biz.ErrTodoUnavailable.WithCause`（503），`dberr` 参数校验类 sentinel（如 `ErrNilContext`/`ErrInvalidTimeout`/`ErrPlaceholderMismatch`/`ErrEmptySQL`）仍归入 `ErrTodoInternal.WithCause`；`context.Canceled`/`DeadlineExceeded`（含包装）原样返回。biz 错误定义位于 `internal/biz/todo.go:39-46` 并使用枚举值。`TODO_CONFLICT`/`TODO_UNAVAILABLE` 已加入 `api/todo/v1/error_reason.proto:15-16` 与 en/zh-CN JSON 目录（`internal/pkg/i18n/locales/en.json:5-6`、`zh-CN.json:5-6`）。单测覆盖 nil/context、NotFound、重复主键、连接/网络/`dberr` sentinel、包装错误与参数类 sentinel 归 Internal（`internal/data/extra_test.go:26-139`）以及 biz 错误码/cause 链（`internal/biz/todo_test.go:932-948`）。
- 仍存在：序列化失败/死锁冲突、驱动超时等仍未与普通内部错误区分，也没有对 PostgreSQL 真实唯一约束/连接断开/序列化失败路径的契约测试；DROP TABLE 等场景仍断言内部错误；`mapRepoError` 未对 `dberr` 其他错误做更细粒度分类。
- 影响：连接类/`dberr` 基础设施错误与 NotFound/Conflict 已能稳定映射为 404/409/503，客户端枚举与 i18n 契约可见新增 reason；序列化/死锁/驱动超时仍可能表现为 500 `TODO_INTERNAL_ERROR`，上层无法决定重试策略。
- 建议：继续在 data 内补充序列化/死锁等驱动的可重试分类（映射为可重试冲突或独立 reason），并增加 PostgreSQL 真实唯一约束/断连/序列化失败测试；保持 `context` 保留、其余归 Internal 的边界，不要把驱动判断泄漏到 biz。

### D-04 中 — `ListOption`/分页校验责任部分收口，仓库上限仍编码 service 的多取一条实现（部分修复）

- 类型：契约易误用 / 职责错位
- 已修复证据：`TodoUsecase.ListTodos` 已在调用仓库前统一调用 `NormalizeListOptions` 并校验分页上限（`internal/biz/todo.go:379-391`）；biz 单测验证默认 limit 透传且非法 offset/limit 不会到达仓库（`internal/biz/todo_test.go:907-929`）。
- 未修复证据：`data.todoRepo.ListTodos` 仍再次调用 `biz.NormalizeListOptions`（`internal/data/todo.go:123-127`），biz/service fake 也仍各自调用并复刻校验（`internal/biz/todo_test.go:44-58`，`internal/service/todo_test.go:50-60`）。`MaxListLimit = MaxPageSize + 1` 注释仍直接绑定 service 的下一页探测（`internal/biz/todo.go:14-22`），service 仍传入 `pageSize+1`（`internal/service/todo.go:126-132`），而 `NormalizePageSize` 负责把 API 上限夹到 1000（`internal/biz/todo.go:286-295`）。`ListOption` 可重复设置且 nil option 静默忽略，调用方容易误以为多次 `ListOrderBy` 会累加（实际后一次覆盖前一次，`internal/biz/todo.go:326-331`）。
- 影响：新的仓库/fake 若忘记归一或沿用约定，仍可能出现默认 limit 不生效、上限不一致或下一页探测失败；service 的“多取一条”策略仍泄漏为仓库全局上限，未来其他调用方需要更大 limit、或分页改为 keyset 时必须改 biz 常量并影响所有实现。
- 建议：由 biz 用例完成归一与校验后，仓库接口接收已验证的 `ListOptions`/`ListQuery` 值对象（或修改 `ListTodos` 签名），移除 data/fake 的重复归一；把 API 的 default/max page size 归位到 service/传输层，仓库只定义自己的合理最大 limit 或接受显式 limit 参数。若保留现有接口，应在接口注释和新增资源检查清单中写明“用例在访问仓库前归一，仓库仍须防御性归一”，并把 `MaxListLimit` 的 service 关联改为独立常量/参数，避免耦合。

### D-05 中 — 过滤表达式弱类型且语义实现多套，跨驱动契约仅部分补齐（部分修复）

- 类型：契约易误用 / 可替换性 / 一致性
- 已修复证据：新增真实仓库契约测试，在 SQLite 与 PostgreSQL 容器上共用同一组过滤树、排序与分页用例（`test/integration/contract_test.go:97-279`，`test/integration/containers_test.go:60-88`），service 级 AIP filter/order/page_token 契约在 SQLite 真实分层上验证（`test/integration/contract_test.go:415-557`）。
- 未修复证据：`TodoFilter.Value any`（`internal/biz/todo.go:114-122`）没有类型约束；service 在 `internal/service/filter.go:142-238` 做字段、运算符、值类型、UUID/时间解析；data 在 `internal/data/todo.go:159-320` 再按字段/运算符做一遍类型断言和校验；biz 的 `TodoFilter.Match`（`internal/biz/todo.go:129-257`）又实现一套内存语义，并被 biz/service 的 fake 使用（`internal/biz/todo_test.go:63`，`internal/service/todo_test.go:65`）。`Match` 用 Go 字符串字节序和 `time.Equal` 比较（`internal/biz/todo.go:221-257`），而 data 交给数据库：`title/content` 比较依赖数据库 collation，时间比较依赖列类型/时区/精度；`Match` 与 fake 之外的 PostgreSQL 服务级契约、大小写/排序规则差异尚未覆盖。service 的 `filtering.FunctionHas` 也被映射为 `OpEqual`（`internal/service/filter.go:92-102,184-190`），语义需明确。
- 影响：同一过滤条件在内存 fake、SQLite、PostgreSQL/MySQL 上仍可能得到不同结果（大小写、重音、排序规则、时间精度/时区）；新增字段或运算符要同时改 service 声明、service 转换、biz.Match、data 转换和两套测试 fake，遗漏任何一处都会造成测试通过但真实查询错误。`Value any` 也让非法值只能在运行时发现，且错误责任落在 data 而非领域层。
- 建议：把过滤契约收紧为带类型或可校验的领域表达式（例如按字段类型构造的比较节点，或 `Validate(TodoFilter) error` 放在 biz 并由用例调用）；service 只负责 AIP AST→领域树，data 只负责领域树→存储查询，去掉或仅在测试 helper 中保留 `Match`。定义并测试跨驱动语义（至少明确大小写/排序规则、时间精度和时区、`has` 语义）；保留现有契约测试并扩展到 PostgreSQL 服务级 AIP 用例与排序规则边界。

### D-06 中 — offset 分页在并发变更下不稳定，且 `next_page_token` 只适合列表快照（未修复）

- 类型：分页契约 / 数据一致性
- 证据：service 解析 AIP offset token 并传 `Offset`/`Limit`（`internal/service/todo.go:50-83,126-146`），data 使用 `Offset(options.Offset).Limit(options.Limit)`（`internal/data/todo.go:144-148`）。排序用 `id` 作最终 tie-breaker 能保证单次查询全序（`internal/data/todo.go:138-143,322-349`），但 offset 翻页在两次请求之间有插入/删除/软删除时会重复或跳过记录；`WatchTodos` 同样只按 offset 取一页 snapshot（`internal/service/todo.go:186-208`），不提供变更游标。AIP token checksum 只绑定请求中除页码大小/token 外的字段，不提供数据版本快照。
- 影响：客户端（尤其 `SyncTodos` 双向同步场景）连续翻页可能漏项或重复；软删除改变结果集时偏移会漂移。当前契约测试覆盖静态数据集、tie-break 与“恰好满页无多余 token”（`test/integration/contract_test.go:246-255,326-357,530-542`），无法发现并发分页问题。
- 建议：在契约文档中明确 offset 分页的弱一致语义；如果同步/导出需要稳定遍历，引入基于排序键的 keyset/cursor（如 `(order_field, id)`），或把快照版本/游标编码进 token。至少为并发插入/删除场景补充可重复的边界测试（可在固定顺序/事务隔离下验证），并保留 id tie-breaker 作为全序基础。

### D-07 中 — `UpdateTodo` 无并发版本/条件更新，竞争下为 last-write-wins（未修复）

- 类型：数据一致性 / 并发契约
- 证据：`TodoPatch` 只有可变字段指针（`internal/biz/todo.go:70-80`），data 的更新为 `UpdateOneID(id).Where(status=active)` 后按 patch `Set*`（`internal/data/todo.go:381-405`）；schema 没有 `version`/revision 字段（`internal/data/ent/schema/todo.go:25-36`），service 也没有 `If-Match`/expected version 概念（`internal/service/todo.go:153-172`）。`SyncTodos` 的 update 由客户端发送 mask，服务端直接覆盖（`internal/service/todo.go:231-248`）。契约测试验证了字段掩码与零值覆盖（`test/integration/contract_test.go:544-590`），但未涉及并发更新。
- 影响：两个客户端同时修改同一 Todo 时，后到达的字段更新覆盖先到的更新且无提示；双向同步场景难以发现冲突或丢弃远端变化。单次 `UPDATE` 对“非重叠字段原子合并”是成立且正确的，但不提供跨字段的业务条件（例如“仅当 completed=false 时更新”）。
- 建议：明确当前是 last-write-wins 并写入 API/用例契约；若 SyncTodos 或多人协作需要冲突检测，增加 `version`/`updated_at` 条件更新（CAS）或 API precondition，并在 biz 定义冲突错误与重试语义（复用或扩展 D-03 的 Conflict reason）；注意不要把 `updated_at` 仅靠客户端时间作为可靠前置条件。

### D-08 中 — 集成 DDL 已统一，但与 Ent schema/单测 DDL 仍非单一事实源（部分修复）

- 类型：数据一致性 / 可维护性 / 性能
- 已修复证据：`test/integration/ddl.go:12-65` 成为集成测试 SQLite/PostgreSQL 共用的 DDL 来源，harness 调用 `createTodoSchema`（`test/integration/harness_test.go:66`），PostgreSQL 容器调用 `applyTodoDDL`（`test/integration/containers_test.go:75-77`）；`test/integration/ddl_test.go:10-116` 与 `assertPostgresTodoSchema`（`test/integration/containers_test.go:90-163`）校验建表结果。
- 未修复证据：`internal/data/todo_test.go:19-43` 仍维护独立的 `todoSchemaSQL` / `createTodoSchema`；`ddl_test.go` 校验的是硬编码期望表（列类型/默认值/索引名），并不读取 `internal/data/ent/schema/todo.go` / `mixin.go`，Ent schema 变更仍可能漏改 DDL 或只改一处；schema 定义 `MaxLen`、默认值与 `status` 字面量默认 1，索引只有 `status` 与 `updated_at`（`internal/data/ent/schema/todo.go:25-43`，`internal/data/ent/schema/mixin.go:38-51`），列表固定过滤 `status=active` 并支持按 `title/content/created_at/updated_at` 过滤和按 `id/title/created_at/updated_at` 排序（`internal/data/todo.go:128-148,322-349`），但没有 `(status, id)`、`(status, created_at)` 等复合/字段索引。Ent `MaxLen` 未生成运行时校验，长度仅由 proto 中间件保证；直接调用 data/用例或通过 `Data.Database()` 执行的受管 SQL 不会自动维护 `updated_at`/默认值/长度。
- 影响：线上大表 List 查询容易退化为扫描/临时排序；schema 改动（字段、默认值、索引、约束）若漏改 DDL，仍会产生“测试 SQLite 通过、生产表结构不同”的漂移；绕过传输层的内部写入可写入超长字符串或缺失时间戳；手工 SQL 更新 Todo 也不会触发 Ent 的 `UpdateDefault`。
- 建议：在无 migrations 的约束下建立单一 schema 检查点：把真实 DDL 作为受审查的 SQL 文件或共享 test helper 维护（合并 `internal/data/todo_test.go` 的副本），并用 contract 测试/CI 校验它与 Ent schema 的表/列/索引一致；为常用查询补复合索引（至少 `(status, id)`、按时间/标题排序的索引策略）；在 biz 校验长度等业务不变量，或通过 data 唯一写入口统一维护时间戳；明确禁止/规范受管 SQL 越过 Ent 默认值，补充 raw SQL 写入的时间戳约定测试。

### D-09 中 — `Data` 暴露底层客户端与多类存储句柄，仓库边界可被绕过且替换成本上升（未修复）

- 类型：接口泄漏 / 可替换性
- 证据：`Data` 导出 `DB()`、`Database()`、`Redis()`、`Ent()`、`Snowflake()`（`internal/data/data.go:387-402`），其中 `Ent()` 返回生成的 `*ent.Client`，`Database()` 返回 `*entdb.EntClient`；`Data` 同时持有关系库、Redis、雪花生成器和 logger（`internal/data/data.go:38-48`）。生产代码目前只通过 `d.Redis()` 在 `cmd/kratos-wsx-layout/providers.go:134-163` 使用 Redis，但在测试和集成 harness 中直接调用 `d.DB()`/`d.Ent()`/`d.Database()`（例如 `test/integration/ddl_test.go:13`、`test/integration/containers_test.go:75,92`、`internal/data/extra_test.go:123-127`）；`NewTodoRepo` 内部直接使用 `r.data.db`（`internal/data/todo.go:104-157`）。
- 影响：任何持有 `*data.Data` 的代码（包括未来的 cmd/job/service 依赖传递）都能绕过仓库接口直接写 Ent 或原生 SQL，令 DO/PO 转换、错误映射、事务绑定和审计规则失效；替换 ORM 或为不同资源采用不同存储时，`Data` 的公开面越大，迁移越困难。`WithTx` 回调需要这些访问器来构造仓库，也使“把 `*Data` 保持为 data 内部实现”难以做到。
- 建议：收窄 `Data` 的公开访问面：`Ent()`/`Database()` 只保留给 data 包内仓库（或返回仅暴露查询/事务所需方法的最小接口），Redis 健康探测和 locker 依赖可通过专用端口提供；`WithTx` 在 D-01 的 biz 端口方案中无需向回调暴露 `*Data`。若短期必须导出，请在代码注释与 lint/审查规则中禁止 `internal/service`、`internal/biz`、`internal/job` 使用 `Ent()`/`DB()`/`Database()`，并让集成测试通过受控测试接口建表。

### D-10 中 — 超时/连接生命周期配置与 `entdb` 能力没有完整接通（未修复）

- 类型：可替换性 / 运行可靠性
- 证据：`NewData` 显式写死 `ConnectTimeoutS: 0`、`QueryTimeoutS: 0`（`internal/data/data.go:101-112`）；启动探测用固定 2s 且失败只记 Warn（`internal/data/data.go:177-187`）；生成的 Ent 客户端直接使用 `wrapper.DataBase`（`internal/data/data.go:126-143`），而 `entdb` 的 `withQueryTimeout` 只作用于受管 `QuerySql`/`ExecSql`/`SelectByPage`/`TransactionContext` 路径（`internal/pkg/database/ent/db.go:588-653,797-810`），不会自动作用于生成 Ent 查询；非 Context 的 `Data.Database().QuerySql/ExecSql/SelectByPage` 使用 `context.Background()`（`internal/pkg/database/ent/db.go:653-655,685-687,731-733,751-753`）。`WithTx` 也从 `driver.Tx(ctx)`/`d.db.Tx(ctx)` 直接开始事务（`internal/data/data.go:327-350`），不经过 `entdb` 的超时包装。
- 影响：HTTP/gRPC 一元请求由中间件超时保护，但后台定时任务（`cmd/kratos-wsx-layout/jobs.go` 的 `todo-snapshot` 任务使用 `uc.ListTodos`）、流式接口或直接调用受管 SQL 的代码可能没有查询级 deadline 时无限等待；配置中的连接池有配置，但查询超时/事务超时没有配置入口；`entdb` 文档与 `ConnectConfig` 的查询超时能力在 `internal/data` 默认装配下形同未启用。
- 建议：在 `conf.Data_Database` 中评估增加查询/连接超时配置（遵守 proto Duration 秒后缀约定），并明确超时作用域：Ent 查询通过调用方 ctx/中间件控制，受管 SQL/事务由 wrapper 派生；对无 ctx 的便捷 API 在 data 内至少加默认超时或禁止在请求路径使用。若暂不增加配置，应在 `docs/configuration.md` 与 `internal/data/README.md` 明确“查询超时由调用方 ctx 决定，`internal/data` 显式关闭 wrapper 超时”。

### D-11 中 — 已新增真实分层契约测试，但测试 fake 仍复制生产语义、跨驱动覆盖不完整（部分修复）

- 类型：可替换性 / 测试设计
- 已修复证据：`test/integration/contract_test.go:28-398` 在真实 Ent 仓库上覆盖 CRUD、过滤树、排序、分页、更新 mask、软删除、tie-break 与事务边界，且 SQLite 与 PostgreSQL 容器共享 `runTodoRepoContract`/`runTodoTxContract`（`test/integration/containers_test.go:60-88`）；service 级真实分层契约覆盖 AIP filter/order/page_token/hasMore/update_mask（`test/integration/contract_test.go:415-639`）。
- 未修复证据：biz 的 `fakeTodoRepo`（`internal/biz/todo_test.go:16-75`）和 service 的 `fakeTodoRepo`（`internal/service/todo_test.go:30-75`）仍各自实现过滤校验、`Match`、排序、分页、状态转换和时间戳更新，`validateServiceTodoFilter`/`compareTodoOrder` 仍在 service 测试中维护（`internal/service/todo_test.go:137,221`）；data 测试的 `newTestRepo` 仍用 `&Data{db: client}`（`internal/data/todo_test.go:45-59`），未覆盖 `NewData` 创建的 wrapper/配置/驱动装配下的仓库查询；PostgreSQL 容器测试未跑 service 级 AIP 契约，也未覆盖真实约束冲突、连接断开、排序规则差异或并发写入。
- 影响：fake 与真实 data 实现可能因字符串比较、NULL/排序规则、时间精度、错误分类或事务行为差异而同时“测试通过”；两套过滤/排序逻辑的维护成本高，新字段容易漏改某一处。SQLite 之外的行为（尤其 PostgreSQL `$N` 占位符、`TIMESTAMPTZ`、collation、唯一约束错误类型）虽已覆盖部分仓库路径，但服务级与错误/并发路径仍缺验证。
- 建议：把内存仓库实现抽成可复用的测试 helper（或基于真实 data 仓库 + SQLite 作为主要契约测试），让 fake 只 stub 返回值，不再复制业务算法；为同一组过滤/排序/分页/服务级用例跑 SQLite 与 PostgreSQL（复用现有 `integration containers` 标签）并断言一致的 DO 结果；补充 PostgreSQL 错误映射（约束冲突、连接不可用、序列化失败）与 `NewData` 装配后的仓库测试。

### D-12 低/中 — `UpdateTodo` 的字段掩码处理与业务校验存在重复/偏差（未修复）

- 类型：契约易误用 / 维护性
- 证据：service 手写 `buildTodoPatch` 处理 `update_mask`（`internal/service/todo.go:276-308`），没有使用标注文档/`AGENTS.md` 与 `README.md` 提到的 `fieldmask.Update`；当前只接受精确路径 `title/content/completed` 与单独 `*`，未处理重复路径的显式语义。biz 只校验空 id、空 patch 与空 title（`internal/biz/todo.go:401-409`），没有校验 proto 中的 `max_len=200/4000`（`api/todo/v1/todo.proto:111-113`），长度校验依赖 transport 中间件的 `protovalidate`（`internal/server/middleware.go:247-256`、`internal/service/todo.go:220-222`），直接调用 biz 用例或 job 时不会执行。契约测试覆盖了空 mask/只读/未知/通配符/空白标题（`test/integration/contract_test.go:592-632`），但未改变实现策略。
- 影响：若未来接入嵌套字段、字段掩码工具或非传输层调用方，掩码语义和字段长度可能在不同入口不一致；“service 校验 + data 再校验 + biz 部分校验”的边界让只读/未知路径的拒绝原因集中在 service，而业务不变量没有在 biz 收口。
- 建议：决定并记录掩码策略：要么采用项目约定的 `fieldmask.Update`（并补针对零值字段、只读字段、通配符的测试），要么在 design 中明确当前手写实现的原因和契约；把领域不变量（title/content 非空白/最大长度等）放到 biz 校验，proto 校验继续作为传输层快速拒绝；确保同步流 `SyncTodos` 等非一元入口复用的路径也覆盖相同不变量。

### D-13 低/中 — `CreateTodo` 的 DO→PO 转换已统一，ID/时间所有权语义仍模糊（部分修复）

- 类型：职责错位 / 契约易误用
- 已修复证据：`newTodo`（`internal/data/todo.go:99-113`）作为写入路径唯一 DO→PO 转换，`CreateTodo` 先调用 `newTodo` 再通过 `applyTodoPO` 用反射按 Ent `json` 列标签把 PO 导出字段整体写入 `ent.TodoCreate` Mutation，新增字段不再需要逐项 `Set*`；ID 单独 `SetID`，零值 `CreatedAt`/`UpdatedAt` 保留未设置以沿用 schema 默认（`internal/data/todo.go:386-431`）。`CreateTodo` 仍将 `po.Status` 强制为 active（`internal/data/todo.go:420-431`）。
- 残留证据：ID/时间所有权契约仍不明确——service 创建时忽略客户端 ID/时间（`internal/service/todo.go:319-331`），repo 却允许调用方显式指定非零 ID/CreatedAt/UpdatedAt，契约测试明确断言传入的 ID/CreatedAt 被保留且 status 被强制为 active（`test/integration/contract_test.go:49-63`）。若调用方提供重复 ID，已按 D-03 映射为 `ErrTodoConflict`/409，而非 500。`UpdateTodo`/`DeleteTodo` 仍直接操作 Ent builder，不经 `newTodo`/`applyTodoPO`。
- 影响：PO 字段写入与 `newTodo` 已单点化，新增字段不易遗漏；但 ID 和时间戳由调用方还是存储层分配没有单一契约，显式 ID 的合法用途（导入/幂等重放）与冲突处理仍未文档化。
- 建议：明确所有权：正常 `CreateTodo` 由 data/schema 生成 UUIDv7 与时间戳，调用方传入的非零值默认忽略或返回 BadRequest；如需可控 ID/时间导入，单独提供明确的仓库方法/选项并定义冲突→409 的映射；同步文档与契约测试，并评估 `UpdateTodo` 是否复用统一 PO 字段应用逻辑。

### D-14 低 — 状态/字段常量与驱动能力表存在多点维护，状态常量已部分收口（部分修复）

- 类型：可维护性 / 迁移衔接
- 已修复证据：data 层状态常量已改为引用 biz（`internal/data/todo.go:19-23`），不再独立硬编码 `1`/`2`。
- 未修复证据：`status` 默认值仍在 schema 以字面量 `1` 表示（`internal/data/ent/schema/todo.go:34`）；字段名常量在 biz 定义、service 声明、data 映射、proto 定义、DDL 列名中同步维护。驱动能力方面 `conf.NormalizeDatabaseDriver` 只接受 postgres/mysql/sqlite（`internal/conf/database.go:21-34`），而 `entdb.entDialect` 还支持 clickhouse/sqlserver（`internal/pkg/database/ent/db.go:136-168`），且 `internal/data` 只注册前三种关系驱动（`internal/data/data.go:21-28`）。
- 影响：状态值或字段名变更时漏改 schema/DDL/fake 会产生静默不一致；读者看到 `entdb` 支持更多方言，可能误以为模板配置也支持，进而在启动校验处才失败。当前对 Todo 规模影响有限，但作为模板会给新资源复制带来漂移风险。
- 建议：把状态常量做成单一可生成/可共享的常量来源（schema 不能 import biz 时至少在 schema 包定义并让 data 使用同一值，或生成常量），在新增资源检查清单中列出“schema/DDL/proto/常量/测试 DDL”同步点；在 `docs/configuration.md` 或 `conf/database.go` 注释明确模板仅支持 postgres/mysql/sqlite，`entdb` 的其余方言属于底层通用能力，启用需同时扩展配置、驱动注册和集成测试。

### D-15 低 — `gitea.com/ljq/db` 迁移后的 fork 与同步边界未显式固化（未修复）

- 类型：可替换性 / 迁移衔接
- 证据：本地 `internal/pkg/database/ent/db.go` 与旧库 `gitea.com/ljq/db/ent/db.go` 已有本地行为增强（`diff -u` 可见 `NewEntClientWithDriver` 占位符推导、`Close` 幂等、驱动名 `postgres` 等差异）；旧库仍包含 `gorm` 封装（`gitea.com/ljq/db/gorm/db.go`）和旧 Redis 模块路径文档，而模板明确不迁 GORM；`docs/packages/database.md` 末节记录了迁移集成，但没有写“本地副本作为事实来源、旧库后续提交如何处置”的政策。
- 影响：后续若从旧库直接复制文件或根据旧库文档升级，可能覆盖本地硬化修复、重新引入驱动 blank import/SQLite 重复注册风险或带入 GORM 双 ORM；新成员也可能在 `gitea.com/ljq/db` 中修改后误以为会自动同步到 layout。时间序列封装目前未接入 `internal/data`，未来接入时的驱动/生命周期/超时边界也需要明确。
- 建议：在 `docs/packages/database.md`（或本设计的维护约定）中固化迁移政策：`internal/pkg/database` 是本地事实来源，旧库只作历史参考；上游修复需人工挑选并补本地测试；驱动注册只允许在 `internal/data`；GORM 永不迁入；时序库作为独立 data 仓库依赖，不进入关系型 `Data` 的默认事务/清理流程。可增加一个 CI 检查禁止 `internal/pkg/database` blank import 驱动包或禁止引入 `gorm.io`，防止回归。

### D-16 中 — `internal/pkg/storage`（LocalStore/S3Store）与 `internal/pkg/file` 尚未接入 data 层、业务端口与启动装配（新）

- 类型：分层接缝缺失 / 生命周期与错误边界 / 扩展衔接
- 证据：`Data` 结构和 `ProviderSet` 只包含关系库、Redis、雪花与 Todo 仓库（`internal/data/data.go:30-48`），没有 `storage.ObjectStore` 或文件元数据仓库；`cmd/kratos-wsx-layout/providers.go` 与 `cmd/kratos-wsx-layout/wire_gen.go:27-35` 只装配现有 `Data`/Todo 链路，没有 `storage`/`file` 的 provider、清理函数、健康探针或路由注册；`grep` 确认 `internal/{data,biz,service}` 与 `cmd` 无任何 `internal/pkg/storage`/`internal/pkg/file` 引用。`file.Service` 依赖 `storage.ObjectStore`（`internal/pkg/file/file.go:99-134`），`HTTPHandler` 是标准 `net/http` handler 并自行映射错误（`internal/pkg/file/http.go:41-80,212-242`），按 `docs/packages/file.md:151-159` 不会自动经过生成 RPC 的鉴权/限流/幂等/超时/i18n 中间件；对象存储也未纳入 `WithTx`（`internal/data/data.go:301-307` 明确只覆盖 SQL，Redis/Snowflake 已共享但不回滚）。
- 影响：模板已提供并文档化了对象存储/文件能力，但应用无法通过依赖注入获得；后续接入者容易在 `service`/`biz` 直接构造 `S3Store`/`file.Service` 或直接注册 `HTTPHandler`，绕过 data 层的 DO/PO 转换、错误映射、统一响应/鉴权/幂等策略与生命周期管理；对象写入与数据库记录之间缺少一致的失败补偿/孤儿清理设计，误把对象上传放进 SQL 事务会得到错误保证；也没有本地对象存储（开发/测试）与 S3 的配置选择与健康探测约定。
- 建议：明确对象存储的 data 层接缝：由 `data`（或独立 `internal/data` 存储 provider）暴露窄端口（如 `ObjectStore`/文件元数据仓库），在 `data.ProviderSet`/`cmd/kratos-wsx-layout/providers.go` 统一创建 `LocalStore` 或 `S3Store`、`file.Service`、必要的清理函数和健康探针；业务侧通过 `biz` 端口 + `service` DTO 使用文件能力，或在显式声明并补齐 Filter 链鉴权/限流/幂等/超时/i18n 的前提下挂载 `HTTPHandler`。把 `storage`/`file` sentinel 映射为领域 `errs` 与 `error_reason.proto` 的稳定 reason，明确文件元数据表/对象 key 所有权（租户/前缀/幂等）、对象与关系库的一致性策略（先写对象后提交 DB，失败补偿或异步清理，不纳入 SQL 事务），并为 LocalStore 与容器/fake S3 补集成测试。

### D-17 低/中 — `S3` 预留配置未进入启动校验/默认配置/Data provider，且注释与字段映射存在边界风险（新）

- 类型：配置契约 / 启动校验 / 数据装配
- 证据：`internal/conf/conf.proto:43-44,324-350` 在 `Bootstrap` 顶层定义 `S3` 消息，注释称“当前模板尚未装配到服务，默认关闭”“启用时会校验 endpoint、bucket 与凭据配置”；但 `conf.Validate`（`internal/conf/validate.go:13-61`）没有任何 `validateS3` 分支，`configs/config*.yaml` 无默认段，`docs/configuration.md:206-213` 明确说明未加入校验与装配。`data.NewData` 只接收 `*conf.Data`（`internal/data/data.go:79-84`），看不到顶层 `Bootstrap.S3`，因此后续接线需要改变 provider 签名或新增 provider；`storage.S3Options` 还包含 `Credentials *credentials.Credentials`、`Transport` 等无法直接从 proto 字段表达的运行时项（`internal/pkg/storage/s3.go:26-57`）。字段映射有边界风险：proto `part_size` 为 `int64`、`concurrency`/`max_retries` 为 `int32`（`conf.proto:344-349`），而 `S3Options.PartSize/Concurrency` 为无符号类型；`NewS3Store` 只校验 `MaxRetries < 0`（`internal/pkg/storage/s3.go:93-108`），未校验负的 `PartSize`/`Concurrency`，直接强转会回绕；凭据要求 `Credentials` 非空或 `AccessKey`/`SecretKey` 成对（`s3.go:134-149`）。
- 影响：运维在配置中启用 `s3` 当前不会生效也不会在启动校验报错，注释与实际行为不一致；接线时若只做字段直转，负分片大小/并发数可能回绕成巨大无符号值，缺省或半配置凭据只能延迟到构造/运行时暴露；把 S3 放在 `Bootstrap` 顶层会让 `data.NewData` 无法复用 `conf.Data` 的既有校验/生命周期约定，且缺少 `LocalStore` 的开发配置选项与健康探针策略。
- 建议：二选一并保持一致：若继续预留，应把 proto 注释改为“尚未启用，不参与校验与装配”，并在 `docs/configuration.md` 明确启用前置条件；若正式接入，则在 `conf.Validate` 增加 `validateS3`（仅 `enabled` 时校验 endpoint 非空、bucket 合法、凭据成对或显式凭证链、`part_size/concurrency/max_retries` 非负、带 scheme 的 endpoint 与 `secure` 一致），增加 `S3` 到 `S3Options` 的显式转换函数与单测（拒绝负值后再转 `uint`，敏感项使用环境变量占位符且配置不落真实凭据），并决定配置归属（移入 `Data` 或由 `Bootstrap` 构造独立 provider）；同时提供 `configs/` 注释示例/默认关闭段、按需的 `EnsureBucket`/健康探测与 D-16 的清理/接线。

### 2.1 优先级与推进建议

| 顺序 | 问题 | 建议动作 | 是否影响当前 Todo 示例 |
|---|---|---|---|
| 1 | D-01/D-02 | 先固化事务边界政策；需要跨仓库用例时引入 biz 事务端口，并补 `WithTxOptions`/非事务副作用契约 | 当前单仓库 CRUD 暂不阻塞，扩展前必须处理 |
| 2 | D-03 | 已补 `dberr`/连接/网络映射与 `error_reason.proto` 枚举；继续补序列化/死锁分类与真实 PostgreSQL 错误测试 | 影响客户端状态码、重试与 API 契约 |
| 3 | D-04/D-05 | 移除 data/fake 重复归一、收紧过滤类型并统一语义测试 | 影响新资源模板与替换仓库 |
| 4 | D-06/D-07 | 明确 offset/last-write-wins 契约；同步场景增加游标/版本方案 | 当前静态/契约测试通过，但同步/并发有风险 |
| 5 | D-08/D-09/D-10 | 合并剩余 DDL、建立 schema/DDL contract 检查、收窄 Data 访问面、补充超时策略 | 影响长期演进与运行可靠性 |
| 6 | D-16/D-17 | 先确定 storage/file 的 data 层接缝与 S3 配置校验/映射，再接入 provider 与生命周期 | 当前 Todo 不依赖对象存储，但模板能力需可安全扩展 |
| 7 | D-11..D-15 | 减少 fake 复制、统一校验/常量、固化旧库迁移政策 | 维护性与测试可信度 |

## 3. 方案权衡

### 3.1 事务边界：biz 端口 vs 继续 data 内拼接

- 方案 A（最小改动）：保留 `Data.WithTx(ctx, fn(*Data))`，将跨仓库事务限于 data 内部实现的组合方法，biz 只调用单仓库方法。优点是零抽象、现有测试和 Wire 不变；缺点是多仓库用例无法留在 biz，长期可能把业务规则吸到 data。
- 方案 B（推荐）：在 biz 定义事务/仓库工厂端口，由 data 提供实现，回调中按端口取得同一事务约束下的仓库；`*Data`、Ent 客户端和 `WithTx` 细节不越过 data。优点是把“原子性”作为领域能力，测试可注入 fake 事务；缺点是要设计端口形态、调整 Wire 和现有 `TestHTTPWithTxRollback`/`TestTodoTxContractSQLite` 的测试入口，需避免引入过重的“通用 UnitOfWork”框架。建议先在确有跨仓库需求时落地，当前不要为了让 Todo 示例复杂化而引入大框架，但把 D-01 记为模板扩展前的门槛。
- 方案 C：允许 biz 接收 `*data.Data` 或把 Ent 传递给 biz。直接违反分层，不采用。

### 3.2 ListOption/过滤契约：保留函数式选项还是提升为已验证查询对象

- 保留 `...ListOption` 并在 data 归一：兼容现有调用，但 D-04 的易误用和重复验证会长期存在；当前用例层先行归一已减少非法参数进入仓库，但 data/fake 的重复归一仍需清理。
- 改为 `ListTodos(ctx, ListOptions)`（biz 用例归一/校验后传入）：接口更显式，仓库实现不必记得默认值，fake 也不需要复制归一；代价是要改调用点和 mocks（属于本设计之外的代码变更）。建议作为后续演进方向，当前至少明确 `NormalizeListOptions` 是仓库前置条件并补契约测试。
- 过滤表达式：保留领域树 + 每存储 translator 是正确的方向（避免 AIP/Ent 泄漏），但应把 `Value any` 收紧或提供 `Validate`，并减少 `Match`/service/data/fake 的多套语义。不要直接把 AIP AST 传进 data，否则 service/biz 的存储无关性会倒退。

### 3.3 分页：offset 与 keyset 的取舍

- offset + AIP token 与现有 proto 契约兼容，实现简单，适合小结果集和 UI 列表；缺点是并发写入下的重复/跳过和深分页成本，D-06 无法靠加索引根治。
- keyset/cursor 以最后一条排序键（如 `(title, id)` 或 `(created_at, id)`）为游标，在并发下稳定且可利用索引；代价是 token 格式和 API 语义变化，无法从任意 offset 跳转，需要为每种排序建立索引。建议短期在文档中明示 offset 的弱一致性并补并发测试；需要同步/全量遍历时再引入版本化游标或独立导出接口。

### 3.4 Update 并发：last-write-wins 与版本控制

- 当前单条 SQL 原子更新对单字段/非重叠字段已足够；引入 `version` 或 `updated_at` CAS 会增加 schema、proto 与错误语义变更，但能解决 D-07。若 Todo 模板要演示 SyncTodos，它更适合作为未来落点；不要在未定义冲突重试语义前草率把 `updated_at` 当版本号。手工 SQL/受管 SQL 更新路径也需要遵守同一版本递增规则，否则 CAS 失效。

### 3.5 错误映射与 dberr/errs 的层次

- 不应让 biz 依赖 `dberr` 或数据库驱动：保留 `dberr` 作为 `internal/pkg/database` 内部/基础设施 sentinel，在 data 仓库边界转换为 biz 领域错误；`errs` 继续做传输层最终归一和脱敏。当前 `mapRepoError` 已建立 NotFound/冲突/不可用（含 `dberr` 基础设施与网络超时/临时错误）分支并完成 `error_reason.proto` 枚举（D-03），后续应继续把序列化/死锁分类集中在 data 的具体仓库层（或领域专用 mapper），而不是塞进 `internal/pkg/errs`，并补真实 PostgreSQL 错误测试。这样可以保持 `errors.Is` 的跨包 sentinel 能力用于 data 内部日志/测试，同时让客户端看到稳定的 Reason/状态码；新增 `storage`/`file` 的错误也应在各自的接入边界做同样的领域映射，而不是直接透出存储 sentinel 或任意字符串。

### 3.6 无 migrations：手工 DDL 与 schema 一致性

- 引入 Flyway/Atlas/Ent migrate 会改变模板的明确约定（非本设计建议在无需求时扩大范围）。可行折中是：保留人工执行 DDL，但把 DDL 固化为受控 SQL fixture/schema 检查和 CI contract test，确保 Ent schema、`test/integration/ddl.go` 与 `internal/data/todo_test.go` 的副本一致；同时审查复合索引。若未来模板允许迁移工具，应作为独立 ADR 重新评估，不与本次问题修复混在一起。

### 3.7 迁移衔接：本地 fork 与旧库

- 继续维护 `gitea.com/ljq/db` 与 layout 双副本会产生持续分叉成本。建议以 layout 的 `internal/pkg/database` 为唯一来源；旧库只保留参考文档或归档；若必须双向同步，应建立明确 owner、版本标记和逐包差异测试。GORM 与旧 Redis beta 路径不应回流；驱动注册集中在 `internal/data` 的规则应通过检查防止回退。

### 3.8 对象存储接入：独立 data 端口 vs `Data` 内置

- 方案 A（独立存储 provider，推荐用于文件域）：在 `internal/data` 包内新增对象存储/文件仓库实现和窄接口，由 `cmd/kratos-wsx-layout/providers.go` 根据 `S3`/`LocalStore` 配置创建 `storage.ObjectStore`、`file.Service` 及清理函数，再交给 `biz` 端口与 `service` 适配器；`Data` 继续只负责关系库/Redis/Snowflake，避免把非 SQL 存储混入 `Data` 和 `WithTx` 语义。文件元数据若需落关系库，则经由另一个 `data` 仓库使用 `Data` 的 SQL 事务；对象与行的一致性靠显式顺序与补偿/孤儿清理，而不是跨存储事务。
- 方案 B（把 `ObjectStore` 放进 `Data`）：便于现有 provider 复用，但会让 `WithTx` 回调中的 `*Data` 暴露更多非事务资源，加剧 D-09 的公开面问题，且 `S3` 配置位于 `Bootstrap` 顶层时需要额外拆分。仅适合作为纯粹的连接持有者，不应把对象写入纳入 SQL 事务。
- 文件 HTTP 入口：直接挂载 `file.HTTPHandler` 最省事，但会绕过生成 RPC 中间件，必须在 Filter/网关层显式补齐鉴权、限流、幂等、超时、i18n/统一错误与请求 ID；若文件是正式业务资源，优先在 proto 定义文件服务、由 `service` 调用 `biz` 端口返回统一 DTO，再按需保留 `HTTPHandler` 作为静态/大流量下载的受控旁路。

## 4. 非目标

- 不在本文任务中修改任何业务代码、测试、生成代码、配置或其他文档；不执行 `git commit`。
- 不引入 GORM/XORM，不讨论 ORM 性能排名（见 `docs/database-orm.md`）。
- 不引入 migrations 工具、自动建表或 Atlas；不把 `internal/data/ent/migrate` 变成运行时路径。
- 不在本次接入 `internal/pkg/storage`/`internal/pkg/file` 或 `S3` 配置，只记录其与 `data`/启动校验的衔接设计（D-16/D-17）。
- 不重构 HTTP/gRPC 中间件、统一响应信封、认证/限流/幂等、jobs 调度或时间序列数据库封装；不实现新的数据库驱动。
- 不重新设计 AIP proto 契约；不要求当前 Todo 示例立即实现跨仓库事务、keyset 分页或乐观锁——这些是面向后续资源的演进建议，需要单独变更与测试。
- 不重复列举 `AGENTS.md` 中已有的基础设施字段/中间件顺序/安全约束（本文只指出与数据分层设计相关的交叉点）。

## 5. 相关文件

核心代码：
- `internal/biz/todo.go`、`internal/biz/biz.go`、`internal/biz/mocks/mock_todo.go`
- `internal/data/data.go`、`internal/data/todo.go`
- `internal/data/ent/schema/todo.go`、`internal/data/ent/schema/mixin.go`、`internal/data/ent/generate.go`
- `internal/service/todo.go`、`internal/service/filter.go`、`internal/service/service.go`
- `internal/conf/database.go`、`internal/conf/validate.go`、`internal/conf/conf.proto`
- `cmd/kratos-wsx-layout/providers.go`、`cmd/kratos-wsx-layout/jobs.go`、`cmd/kratos-wsx-layout/wire.go`、`cmd/kratos-wsx-layout/wire_gen.go`

基础设施：
- `internal/pkg/errs/errs.go`
- `internal/pkg/database/dberr/errors.go`
- `internal/pkg/database/dbutil/sql.go`
- `internal/pkg/database/sqlcontract/contract.go`
- `internal/pkg/database/sqlscan/scan.go`
- `internal/pkg/database/ent/db.go`、`internal/pkg/database/ent/scan.go`
- `internal/pkg/database/redis/redis.go`、`internal/pkg/database/{tdengine,iotdb,influxdb}/`
- `internal/pkg/storage/storage.go`、`internal/pkg/storage/s3.go`
- `internal/pkg/file/file.go`、`internal/pkg/file/http.go`

测试与文档：
- `internal/biz/todo_test.go`、`internal/biz/mock_repo_test.go`
- `internal/service/todo_test.go`、`internal/service/filter_test.go`、`internal/service/extra_test.go`
- `internal/data/todo_test.go`、`internal/data/todo_filter_test.go`、`internal/data/repo_extra_test.go`、`internal/data/data_extra_test.go`、`internal/data/extra_test.go`、`internal/data/tx_main_test.go`
- `test/integration/harness_test.go`、`test/integration/ddl.go`、`test/integration/ddl_test.go`、`test/integration/contract_test.go`、`test/integration/http_test.go`、`test/integration/grpc_test.go`、`test/integration/containers_test.go`
- `AGENTS.md`、`docs/database-orm.md`、`docs/packages/database.md`、`docs/packages/database-timeseries.md`、`docs/packages/errs.md`、`docs/packages/storage.md`、`docs/packages/file.md`、`docs/configuration.md`

旧库对照（仅参考，不修改）：
- `gitea.com/ljq/db/docs/migration-kratos-layout.md`
- `gitea.com/ljq/db/ent/db.go`、`gitea.com/ljq/db/gorm/db.go`、`gitea.com/ljq/db/redis/redis.go`

## 6. 复核与验证建议

- 结构检查（只读）：`grep -R "internal/data" -n internal/biz internal/service` 确认无反向依赖；`grep -R "internal/biz" -n internal/pkg/database` 确认基础设施不依赖领域；`grep -R "internal/pkg/storage\|internal/pkg/file" -n internal cmd` 核对对象存储/文件当前未接线及后续接入点。
- 行为契约：为 `mapRepoError` 补充 `dberr` sentinel、连接拒绝/断开、序列化冲突、PostgreSQL 唯一约束与事务内 `context.Canceled` 的测试，并确认 `error_reason.proto` 枚举与 `errs` reason 一致；为 `ListTodos` 增加同一过滤树在 SQLite/PostgreSQL 的对拍及大小写/时间精度边界测试；为 `UpdateTodo` 增加并发/条件更新测试或明确文档化 last-write-wins。
- Schema/DDL 对拍：对比 `internal/data/ent/schema/todo.go` 与 `test/integration/ddl.go`、`internal/data/todo_test.go` 的表、列、默认值、索引；让 `ddl_test` 从 schema 或共享元数据生成期望而非硬编码；核对新增索引在 PostgreSQL `EXPLAIN` 下是否被使用（容器环境可用 `make test-containers` 扩展）。
- 事务边界：保留并扩展 `TestWithTxBindsEntAndManagedSQL` 与 `TestTodoTxContractSQLite`（Ent 与受管 SQL 共享事务、回滚、提交、嵌套拒绝），若引入 biz 事务端口，再补一个跨仓库回滚测试；同时验证 Redis/对象存储等非事务副作用不被误认为随 SQL 回滚，并补 panic 时 rollback 失败的错误链断言。
- 存储/文件接线：在接入 D-16/D-17 前，为 `S3` -> `S3Options` 映射（含负值、缺凭据、scheme/secure）、`conf.Validate` 启用分支、`file.Service`/`HTTPHandler` 的错误映射与中间件链、LocalStore/S3 集成测试建立验收用例；确认对象存储不进入 `WithTx` 的 SQL 事务边界。
- 迁移防回归：检查 `internal/pkg/database` 不含具体驱动 blank import、不含 `gorm.io`、不引用旧 Redis 模块路径；如保留旧库对照文档，注明版本/差异检查方式。
