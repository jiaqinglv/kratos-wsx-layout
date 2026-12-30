# database — 关系型数据库与 Redis 封装

`internal/pkg/database` 下的公共基础设施与关系型/Redis 封装，供 `internal/data`
及需要独立访问数据库的模块复用。本页覆盖：

| 目录 | 包名 | 定位 |
|---|---|---|
| `dberr` | `dberr` | 跨模块共享的错误 sentinel |
| `dbutil` | `dbutil` | 与方言相关的 SQL 词法、占位符、分页 SQL 构造 |
| `sqlcontract` | `sqlcontract` | 分页/占位符/连接池/超时/Ping 契约 helper |
| `sqlscan` | `sqlscan` | `database/sql` 与最小 `ColumnScanner` 的通用扫描 |
| `ent` | `entdb` | Ent 连接、受管原生 SQL、分页、事务封装 |
| `redis` | `redis` | go-redis v9 连接池与常用/Stream 命令封装 |

时序数据库 `tdengine`、`iotdb`、`influxdb` 见
[`database-timeseries.md`](database-timeseries.md)。模板默认 ORM 选型与分层边界见
[`../database-orm.md`](../database-orm.md)。

## 包地图与依赖方向

- 依赖链：`dberr ◄── dbutil ◄── sqlcontract ◄── ent(entdb)`；`dbutil`/`sqlscan`
  被 TDengine、IoTDB、InfluxDB 复用；`redis` 与各时序包直接复用 `dberr`。
- 公共包只依赖标准库、`google.golang.org/protobuf`（Duration）与 `dberr`，
  不导入任何具体数据库驱动。
- 各封装包把通用 sentinel 直接赋值为 `dberr.ErrXxx`（不是重新 `errors.New`），
  因此 `errors.Is(err, dberr.ErrNilDB)` 与 `errors.Is(err, entdb.ErrNilDB)`、
  `errors.Is(err, redis.ErrNilConfig)` 等结果一致。
- 模块特有错误保留在本地，例如 `dbutil.ErrAmbiguousJSONBOperator`、
  `entdb.ErrNoUnderlyingDB`、`redis.ErrNilRedisClient`、
  `sqlcontract.ErrPageOffsetOverflow`。

## 核心约定

### 1. 公共错误 sentinel（dberr）

`dberr` 用统一前缀 `dbpls: ` 构造 sentinel，模块应直接复用变量而非复制消息：

| Sentinel | 含义 |
|---|---|
| `ErrNilConfig` | 配置为空 |
| `ErrNilDB` | 数据库/客户端为空 |
| `ErrNilContext` | context 为 nil |
| `ErrNilPage` | 分页参数 `PageData` 为空 |
| `ErrInvalidPageSize` / `ErrInvalidPageCurrent` | 分页大小/页码 `<= 0` |
| `ErrEmptySQL` | SQL 规范化后为空 |
| `ErrNilDestination` | 扫描目标为空或不是非 nil 指针 |
| `ErrUnsupportedDBType` | `DataBaseType` 不支持 |
| `ErrInvalidPoolConfig` | 连接池字段为负或秒数溢出 |
| `ErrNilTransactionFunc` | 事务回调为 nil |
| `ErrTransactionUnsupported` | 当前数据库/驱动不支持事务 |
| `ErrPlaceholderMismatch` | 占位符数量与参数数量不匹配 |
| `ErrParamCountMismatch` | `ErrPlaceholderMismatch` 的兼容别名（同一变量） |
| `ErrMixedPlaceholders` | 混用原生编号占位符与 `?` 占位符 |
| `ErrUnsupportedPagination` | SQL 已包含不支持的分页/锁/选项子句 |
| `ErrInvalidTimeout` | 超时为负、非法 Duration 或溢出 |
| `ErrInvalidCount` / `ErrInvalidCountResult` | count 为负 / COUNT 结果非法 |
| `ErrEmptyDSN` / `ErrInvalidDSN` | DSN 为空 / 格式非法 |

`dbutil`、`sqlcontract`、`entdb`、`redis`、`tdengine`、`iotdb` 都重新导出相关
sentinel；`influxdb` 重新导出公共部分并保留自身 HTTP 配置/写入错误。

### 2. SQL 规范化与方言词法（dbutil）

`dbutil` 提供按方言感知的词法扫描，跳过单引号字符串、双引号/反引号标识符、
注释、PostgreSQL `$tag$...$tag$` 字符串、SQL Server/SQLite `[...]` 标识符等。

- `NormalizeSQL(sql)`：等价于 `NormalizeSQLWithDialect(sql, "")`，只识别通用
  语法（历史兼容：不启用 MySQL `#` 注释/反斜杠、PostgreSQL 嵌套块注释与 `E''`
  转义）。
- `NormalizeSQLWithDialect(sql, dialect)`：去除首尾空白、末尾注释（`--`，
  MySQL 方言还识别 `#`，`/* */` 在 PostgreSQL/SQL Server 中支持嵌套）以及
  末尾一个或多个分号；保留 SQL 中间注释。
- `ValidDestination(dest)`：判断是否为非 nil 指针，供扫描前校验。

方言判断基于前缀/名称：`postgres*`、`mysql*`、`sqlserver/mssql/mssqlserver`、
`sqlite*`、`clickhouse*`、`tdengine`、`iotdb`。

### 3. 占位符计数、校验与改写

- `CountPlaceholders(query, dialect)`：统计字符串/标识符/注释之外的占位符
  逻辑数量。`?` 按出现次数计数；PostgreSQL `$N` 与 SQL Server `@pN` 按最大
  编号计数（重复引用同编号只计一次）；两者混用时为两者之和。TDengine/IoTDB
  词法下 `\?` 不计入；PostgreSQL 的 `?|`、`?&` 以及后跟字符串字面量或操作数
  上下文的裸 `?` 视为 JSONB 操作符，不计入占位符。
- `ValidatePlaceholders(sql, dialect, argc)`：
  - 同时出现 `?` 与原生编号占位符返回同时包装
    `ErrMixedPlaceholders` 与 `ErrPlaceholderMismatch` 的错误；
  - 数量不等于 `argc` 返回包装 `ErrPlaceholderMismatch` 的错误。
- `RewritePlaceholders(query, style)` 与
  `RewritePlaceholdersWithMode(query, style, mode)`：
  - 仅 `style == "postgres"`（改写为 `$1/$2...`）与 `style == "sqlserver"`
    （改写为 `@p1/@p2...`）生效，其余原样返回；
  - 若原 SQL 已有原生编号占位符，新编号从已有最大编号之后续接；
  - `?` 后紧跟标识符字符时自动补一个空格，避免拼接成标识符；
  - `PlaceholderModeDefault` 保护 JSONB 操作符；`PlaceholderModeStrict`
    在 PostgreSQL 中检测到 JSONB 歧义时返回包装
    `ErrAmbiguousJSONBOperator` 的错误，并返回原始 query。

### 4. 顶层子句检测与分页 SQL 构造（dbutil）

- `HasTopLevelKeyword(sql, keyword, dialect)`：检测跳过字符串/标识符/注释/括号
  后的顶层关键字，支持多词（如 `ORDER BY`、`PARTITION BY`）。
- `StripTopLevelOrderBy` / `HasTopLevelOrderBy`：剥离/判断顶层 `ORDER BY` 及其
  后的内容。
- `HasPaginationClause(sql, dialect) (clause, bool)`：按语法上下文检测顶层
  `LIMIT/OFFSET/FETCH/TOP/SLIMIT/SOFFSET` 及锁/选项子句 `FOR UPDATE`、
  `FOR SHARE`、`FOR NO KEY UPDATE`、`FOR KEY SHARE`、`LOCK IN SHARE MODE`、
  `OPTION`，排除列名/别名/投影位置中的普通标识符（如 `SELECT limit, id AS top`）。
- `BuildCountQuery(sql, dialect)`：剥离顶层 `ORDER BY` 后包装为
  `SELECT COUNT(*) FROM (<sql>\n) x`；SQL Server 会把前导 `WITH ...` CTE 拆出，
  保持 CTE 在派生表外。
- `BuildPageQuery(sql, dialect, startNo, pageSize) (sql, args)`：
  - `sqlserver/mssql/mssqlserver`：追加
    `OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`（参数 `startNo, pageSize`）；原 SQL
    无顶层 `ORDER BY` 时先补 `ORDER BY (SELECT NULL)`；
  - `postgres/postgresql/mysql/sqlite/sqlite3/clickhouse/tdengine/iotdb`
    及未知方言：追加 `LIMIT ? OFFSET ?`（参数 `pageSize, startNo`）。

### 5. 分页、连接池、超时与 Ping 契约（sqlcontract）

- `ValidatePage(pageSize, pageCurrent)`：`pageSize <= 0` 返回
  `dberr.ErrInvalidPageSize`，`pageCurrent <= 0` 返回
  `dberr.ErrInvalidPageCurrent`。
- `ComputePage(count, pageSize, pageCurrent) (pageCount, startNo, err)`：
  安全计算总页数（避免 `count+pageSize-1` 溢出）；`count < 0` 返回包装
  `ErrInvalidCount` 的错误；偏移乘法溢出返回 `ErrPageOffsetOverflow`。
- `CheckUnsupportedPageClauses(sql, dialect, extraClauses...)`：命中顶层分页/
  锁子句或 `extraClauses`（如 `UNION`、`PARTITION BY`）时返回包装
  `ErrUnsupportedPagination` 的错误，文本包含命中子句名。
- `NormalizeSQL(sql, dialect, extraClauses...)`：仅按方言规范化并校验非空
  （空返回 `ErrEmptySQL`），**不再检查分页/锁子句**，因此普通
  `QuerySql/ExecSql` 可合法使用 `LIMIT/TOP/FOR UPDATE`；`extraClauses` 参数仅为
  兼容旧签名保留。
- `NormalizePageSQL(sql, dialect, extraClauses...)`：规范化 + 空检查 + 拒绝
  顶层分页/锁/选项子句及 `extraClauses`。
- `ValidatePlaceholders(sql, dialect, args...)` / `ValidateSQLArgs`：占位符数量
  或混用错误统一包装 `ErrPlaceholderMismatch`，并保留底层
  `ErrMixedPlaceholders` 错误链；JSONB 歧义仅在严格模式改写时暴露。
- `BuildCountQueryArgs`：规范化 + 拒绝不支持子句，生成 COUNT SQL 与参数。
  COUNT SQL 占位符多于参数时报错；少于参数时只有原 SQL 顶层存在被剥离的
  `ORDER BY` 才允许，并截取前 `placeholders` 个参数作为 `countArgs`。错误由
  `WrapCountError` 包装。
- `BuildPageQueryParts`：校验分页参数与 SQL，生成数据 SQL、追加分页参数并校验
  `占位符数 == len(args)+len(pageArgs)`；失败由 `WrapDataError` 包装。
- `BuildCountAndPageQueries`：一次构造 count/data SQL、参数与 `startNo`；
  调用方执行 COUNT 后再调用 `ComputePage`。`BuildCountAndPage` 则要求在调用前
  已拿到 `count`。
- `PoolConfig`：`MaxIdleConns`、`MaxOpenConns`、`MaxLifetimeS`、
  `ConnMaxIdleTimeS`（时间字段单位秒）。
  - `ValidatePoolConfig`：任一字段为负或秒数转 Duration 溢出返回
    `dberr.ErrInvalidPoolConfig`；
  - `PoolConfigFrom(maxIdle, maxOpen, maxLifetime, connMaxIdle)` 便捷构造；
  - `ApplyPoolConfig(db, cfg)`：校验后应用，**0 保留 `database/sql` 默认值**
    （仅字段 `> 0` 才调用 `Set*`）；`db == nil` 返回 `ErrNilDB`。
- `DurationFromPB`：nil/0 返回 `0, nil`；非法 protobuf Duration 或纳秒溢出
  返回 `ErrInvalidTimeout`；合法负值在 int64 范围内原样返回。
- `ResolveTimeouts(connectS, queryS)` / `SecondsToDuration(seconds, sentinel)`：
  0 返回 0；负数或溢出返回 `ErrInvalidTimeout`（或传入 sentinel）。
- `PingWithTimeout(ctx, db, timeout)` / `Ping(db, timeout)`：
  `ctx == nil` -> `ErrNilContext`，`db == nil` -> `ErrNilDB`；
  `timeout <= 0` 固定使用 `DefaultPingTimeout`（5s），避免无超时阻塞；
  `Ping` 使用 `context.Background()`。
- `WrapCountError` / `WrapDataError`：分别添加 `dbpls: count query: `、
  `dbpls: data query: ` 前缀并用 `%w` 保留错误链。

### 6. 结果扫描（sqlscan）

- `ColumnScanner` 最小接口：`Columns() ([]string, error)`、`Next() bool`、
  `Scan(dest ...any) error`、`Err() error`；`*sql.Rows` 直接满足，不包含 `Close`
  （调用方负责关闭）。`ScanRows` / `ScanRowsWithOptions` 是 `*sql.Rows` 入口，
  `ScanColumnScanner` 接受任意适配器。
- 支持目标：结构体切片、单结构体（或指针）、基础类型/`time.Time`/`[]byte`/
  `sql.RawBytes`/`sql.Scanner` 及其指针链、`map[string]any` 及其切片、标量切片。
- 空结果语义：行集合切片重置为非 nil 空切片；map 重置为非 nil 空 map；单值与
  单值切片重置为零值（`[]byte`/`RawBytes` 为 nil）。`ResetDestination` 可显式
  执行该重置；若 `scanner.Err()` 为 `sql.ErrNoRows` 会重置目标并**原样返回**
  `sql.ErrNoRows`。
- 单结构体 / map / 单值目标只取第一行；切片目标遍历全部行并替换目标。
- 结构体字段映射：按 `sql` tag > `json` tag > 字段名，忽略大小写；精确 `"-"`
  视为排除（`"-,omitempty"` 按列名 `-` 处理）；匿名嵌入结构体按深度展开，
  浅层字段遮蔽深层同名字段，**同深度歧义字段始终报错**
  （`sqlscan: ambiguous field`），不受严格模式开关影响。
- `ScanOptions{StrictColumns, DecodeJSON}`：
  - 默认忽略未知列；`StrictColumns=true` 时结构体目标遇到未知列返回
    `sqlscan: unknown column`；
  - `DecodeJSON=true` 时无法直接扫描的字段（map、切片、嵌套结构体等）将列值按
    JSON 解码到字段；NULL 保持零值，解码失败返回
    `sqlscan: decode json column "<col>": ...`。
- `sql.RawBytes` 在扫描后复制为独立切片，避免 `rows.Next/Close` 后失效；指针
  与结构体字段中的 RawBytes 同样处理。
- 错误语义：`Columns()`/`Err()` 原样返回；行 `Scan` 错误统一包装为
  `sqlscan: scan row: %w` 并保留 `errors.Is`；单值扫描先写临时值，失败不部分
  修改目标；不支持的 dest 类型在读取前校验。

## Ent 封装（`ent/db.go`，包名 `entdb`）

### 类型与配置

`DataType` 常量：`DB_Pg="postgres"`、`DB_Mysql="mysql"`、
`DB_ClientHouse`/`DB_ClickHouse="clickhouse"`、`DB_SqlLite`/`DB_SQLite="sqlite"`、
`DB_SqlServer="sqlserver"`。

`ConnectConfig` 字段：

| 字段 | 说明 |
|---|---|
| `DataBaseType` | 数据库类型，必须为上述之一 |
| `DeviceName` | `database/sql` 驱动名；为空按类型默认：postgres/mysql/sqlite/clickhouse/mssql |
| `DSN` | 连接串；为空或仅空白返回 `ErrEmptyDSN` |
| `MaxIdleConns` / `MaxOpenConns` | 连接池大小，0 保留默认 |
| `MaxLifetimeS` / `ConnMaxIdleTimeS` | 秒，0 不设置 |
| `ConnectTimeoutS` | 构造期 Ping 超时秒，0 默认 5s |
| `QueryTimeoutS` | 查询/执行/分页/事务派生超时秒，0 不限制 |
| `StrictPlaceholders` | PostgreSQL 严格 JSONB `?` 模式 |

`PageData{Count, PageCount, PageSize, PageCurrent}` 用于分页，仅在数据扫描成功后
原子写回 `Count/PageCount`。

### 构造与占位符策略

- `NewEntDriver(conf)`：校验池配置与超时、解析方言、检查 DSN 非空，
  `sql.Open` -> 应用池配置 -> 带超时 Ping（失败关闭 `*sql.DB`）-> 返回
  `entsql.OpenDB(entName, sqlDB)`。返回的 driver 拥有底层连接。
- `NewEntClient(conf)`：在驱动基础上推导占位符策略并返回拥有该驱动的
  `*EntClient`；`Close` 会关闭连接。
- `NewEntClientWithDriver(conf, drv)`：注入已有 Ent 驱动，**不接管生命周期**
  （`Close` 不会关闭外部驱动），DSN 可为空，仍校验配置类型与超时。
- 占位符策略解析：`PlaceholderStyle` 为空时按底层 `DataBase.Dialect()` 推导；
  PostgreSQL 改写为 `$1..`；SQL Server 使用 `mssql` 默认驱动时保持为空（驱动
  自行预处理 `?`），使用原生 `sqlserver` 驱动时改写为 `@p1..`；MySQL/SQLite/
  ClickHouse 保持原样。手工修改 `PlaceholderStyle` 后以显式值为准；替换
  `DataBase` 导致方言变化时，未被显式修改的自动值会重新解析。非法值返回
  `ErrUnsupportedPlaceholderStyle`。`PlaceholderStyleFromDriver(args...)` 可查询
  默认策略。

### 客户端字段与方法

`EntClient` 公开 `DataBase dialect.Driver`（可直接传给生成的 ent 客户端：
`ent.Driver(client.DataBase)`）、`PlaceholderStyle`、`StrictPlaceholders`。

- `QuerySql(data, sqlStr, values...)` / `QuerySqlContext(ctx, ...)`：
  校验 ctx/db/dest，按方言规范化（空返回 `ErrEmptySQL`），校验占位符数量，
  改写占位符后执行查询；使用 `ScanOptions{StrictColumns:true, DecodeJSON:true}`
  扫描（Ent 语义），列名会先 `TrimSpace` 并去掉 `"("` 后的类型后缀。
  `sql.ErrNoRows` 时重置目标并返回重置结果（nil）。
- `ExecSql` / `ExecSqlContext`：规范化、参数校验、占位符改写后执行；
  `ExecSqlResult` / `ExecSqlResultContext` 额外返回 `sql.Result`。
- `SelectByPage` / `SelectByPageContext(sqlStr, pd, page, where...)`：
  校验目标与分页参数，使用 `BuildCountAndPageQueries` 生成 count/data 查询；
  count 与 data 各自从调用方 ctx 派生独立 `QueryTimeoutS` 超时；错误分别包装为
  `WrapCountError`/`WrapDataError`；COUNT 结果需为单行非负值（否则
  `ErrInvalidCountResult`/`ErrInvalidCount`）；仅在数据扫描成功后才写回
  `page.Count/PageCount`。
- `ExecTrans` / `ExecTransContext`：在事务中执行单条 SQL，失败自动回滚。
- `Transaction(fn)` / `TransactionContext(ctx, fn)` /
  `TransactionContextOptions(ctx, opts, fn)`：回调签名
  `func(tx dialect.Tx) error`；返回错误或 panic 时自动回滚（panic 原样重抛），
  Commit 失败后不再 Rollback；带 `opts` 时要求驱动实现 `BeginTx`，否则返回
  `ErrTransactionUnsupported`；ClickHouse 方言直接拒绝事务。回调包装为
  `entTx`，在其中执行 SQL 会自动规范化/校验/改写占位符，但调用
  `tx.Commit()/tx.Rollback()` 始终返回 `ErrTransactionManaged`。
- `WithDialectTx(tx dialect.Tx) *EntClient`（方法）与包级
  `WithDialectTx(tx, style)`：基于已有事务返回轻量客户端，可复用
  `QuerySql/ExecSql/SelectByPage`。方法版本继承父客户端实际方言、解析后的占位符
  策略、严格模式与查询超时；tx 适配器拒绝嵌套 `Tx`（返回
  `ErrTransactionUnsupported`），`Close` 为空操作。包级旧版本根据 style 推断
  方言，空 style 视为 SQLite。
- `Driver()` 返回底层 Ent 驱动；`DB() (*sql.DB, error)` 尝试解包
  `*entsql.Driver` 的 `ExecQuerier`（支持 `DebugDriver` 包装，最多 8 层），否则
  回退到创建时记录且仍是当前驱动的 `ownedDB`；不可得返回 `ErrNoUnderlyingDB`，
  client/DataBase 为空返回 `ErrNilDB`。
- `Close() error`：仅关闭 `NewEntClient`/`NewEntDriver` 自身拥有的驱动；
  `NewEntClientWithDriver` 创建的外部驱动 `Close` 返回 nil；nil 客户端返回
  `ErrNilDB`；`sync.Once` 保证幂等且可并发，固定关闭创建时拥有的驱动，不受
  事后替换/置空 `DataBase` 影响，后续调用返回首次结果。

### Ent 错误导出

`entdb` 重新导出 dberr 公共 sentinel，并定义：
`ErrNoUnderlyingDB`、`ErrUnsupportedPlaceholderStyle`、`ErrTransactionManaged`、
`ErrNilRows`、`ErrNilTransaction`，以及别名 `ErrPageOffsetOverflow`、
`ErrAmbiguousJSONBOperator`。

## Redis 封装（`redis/redis.go`）

### 配置与构造

`RedisPoolConfig`：`Addr`、`UserName`、`PassWord`、`Db`、`PoolSize`、
`MinIdleConns`、`ReadTimeout`、`WriteTimeout`、`DialTimeout`、
`ConnMaxIdleTime`、`ConnMaxLifetime`（超时字段为 `*durationpb.Duration`）。

- 构造时深拷贝配置及全部 Duration，调用方后续修改原始配置不影响池；
  `RedisPool.Config`、`Clients` 为兼容保留，构造后应视为只读（池方法在锁内读取
  快照）。
- `NewRedisPoolWithError(config)`（推荐）：`nil` 返回 `ErrNilConfig`；`Addr`
  去空白后为空返回 `ErrEmptyAddr`；`PoolSize`/`Db`/`MinIdleConns` 为负分别返回
  `ErrInvalidPoolSize`/`ErrInvalidDB`/`ErrInvalidMinIdleConns`，并同时包装
  `ErrInvalidPoolConfig`；超时非法/溢出返回 `ErrInvalidTimeout`。
  `ReadTimeout`/`WriteTimeout`/`ConnMaxIdleTime`/`ConnMaxLifetime` 的负数
  （含 `-1`、`-1ns`）归一化为 `-1`，按 go-redis 语义禁用该超时/回收；
  `DialTimeout` 不接受负值。
- Duration `nil` 或 `0` 使用 go-redis 默认值（如 ReadTimeout 3s、
  WriteTimeout 跟随 ReadTimeout、DialTimeout 5s、ConnMaxIdleTime 30m）。
- 固定设置 `PoolFIFO=true`、`ContextTimeoutEnabled=true`。
- `NewRedisPool(config)`（旧接口）：配置非法时不返回 error 也不 panic，而是返回
  `Clients == nil` 的池，方法调用返回 `ErrNilRedisClient`，具体错误可通过
  `InitErr()` 查询。
- `Client() *goredis.Client`：返回底层客户端快照（nil/未初始化/已关闭返回
  nil）；直接操作会绕过池生命周期与参数校验。`Options()` 返回配置副本。
- 所有命令方法接收 `*context.Context`（历史签名）：在池为 nil、已关闭、客户端
  为空、ctx 为 nil 时分别返回 `ErrNilRedisClient`、`goredis.ErrClosed`、
  `ErrNilRedisClient`、`ErrNilContext`；关闭状态优先于客户端为空。

### 命令与参数校验

支持 `Ping`、`Get`、`Set`（expiration<0 -> `ErrInvalidExpiration`，0 不过期）、
`Del`、`Exists`（空 key 列表或含空串 -> `ErrEmptyKey`）、`Expire`
（expiration<=0 -> `ErrInvalidExpiration`）、`TTL`、`HGet`、`HSet`、`HDel`、
`HKeys`、`XAdd`、`XReadGroup`、`XPendingGroup`、`XPendingConsumer`、`XAck`、
`XDel`。

- `HSet` 支持平铺 field/value、`[]string`、`[]interface{}`、`map[string]interface{}`、
  `map[string]string`；展开为空 -> `ErrEmptyValues`，奇数长度/field 非字符串 ->
  `ErrInvalidValues`，空 field -> `ErrEmptyField`。`HKeys` 兼容旧三参调用，
  超过一个兼容参数返回 `ErrInvalidArgs`。
- `XAdd`：stream/id/values 校验 `ErrEmptyStream`/`ErrEmptyID`/`ErrNilValues`/
  `ErrEmptyValues`/`ErrInvalidValues`/`ErrEmptyField`；发送前复制 `*[]string`
  快照，字段名为偶数下标，自动生成 ID 传 `"*"`。
- `XReadGroup`：`streams` 按 key/id 成对传入，方法会重排为“所有 key 在前、
  所有 id 在后”以符合 Redis 协议；`count < 0` -> 本地 `ErrInvalidCount`（有意
  不与 `dberr.ErrInvalidCount` 共享变量身份）。
  `block` 单位为秒：`-1` 非阻塞（不发送 BLOCK）；`>=0` 转毫秒传入 BLOCK，
  其中 `0` 表示永久阻塞；`< -1` 或秒数溢出返回 `ErrInvalidBlock`。
  `goredis.Nil` 结果转换为空切片 `[]goredis.XStream{}` 并返回 nil 错误。
- `XPendingGroup`：nil stream/group 返回 `ErrNilStream`/`ErrNilGroup`，空串返回
  `ErrEmptyStream`/`ErrEmptyGroup`；`goredis.Nil` 返回
  `&goredis.XPending{Consumers: map[string]int64{}}`。
- `XPendingConsumer`：校验 `data != nil`、stream/group 非空、`Start/End` 非空
  （`ErrEmptyRange`）、`Count >= 0`、`Idle >= 0`；`goredis.Nil` 返回空切片。
- `XAck`/`XDel`：ids 为空 -> `ErrEmptyIDs`，含空串 -> `ErrInvalidIDs`。

### 阻塞读与生命周期限制

- go-redis v9 在 `ContextTimeoutEnabled=true` 时只把 ctx 的 deadline 映射为
  socket 读超时；对已开始的阻塞读（例如 `XReadGroup`），仅 `WithCancel` 取消但
  无 deadline 不会中断底层 socket 读取，需要 ctx deadline、关闭连接池（`Close`）
  或等待服务端在 BLOCK 时间内返回。`block=0` 且 ctx 无 deadline 可能永久阻塞。
- `Close()`：幂等且可并发；首次调用同步关闭底层客户端，并发调用等待并返回同一
  结果（首次错误被缓存，后续返回相同错误；`goredis.ErrClosed` 视为成功）。关闭
  后池永久不可复用，命令返回 `goredis.ErrClosed`（包括失败构造的空池），
  `Client()/Options()` 返回 nil；nil 池 `Close` 返回 nil。关闭不会主动取消在途
  命令，在途命令可能正常完成或返回连接关闭/`goredis.ErrClosed`。
- 弃用常量 `REDIS_FIND_NULL_ERROR = "redis: nil"`；新代码请使用
  `errors.Is(err, goredis.Nil)`。
- 模块错误还包括 `ErrNilStreams`、`ErrNilStream`、`ErrNilGroup`、`ErrNilData`、
  `ErrEmptyKey`、`ErrEmptyField`、`ErrEmptyStream`、`ErrEmptyGroup`、
  `ErrEmptyConsumer`、`ErrNilValues`、`ErrEmptyValues`、`ErrInvalidValues`、
  `ErrEmptyRange`、`ErrInvalidStreams`、`ErrInvalidExpiration`、`ErrEmptyIDs`、
  `ErrInvalidIDs`、`ErrInvalidIdle`、`ErrInvalidArgs` 等；`ErrInvalidPoolConfig`、
  `ErrInvalidTimeout`、`ErrNilConfig`、`ErrNilContext` 复用 dberr。

## 与 `internal/data` 的集成

`internal/data/data.go` 是模板唯一通过 Wire 装配数据库层的地方：

- 驱动注册：`internal/data` 空白导入 `github.com/lib/pq`（driver 名 `postgres`）、
  `github.com/go-sql-driver/mysql`、`modernc.org/sqlite`；驱动别名由
  `conf.NormalizeDatabaseDriver` 规范为
  `{Type, DeviceName, Dialect}`（`postgresql -> postgres`、`sqlite3 -> sqlite`
  等）。
- `NewData` 使用 `sql.Open(driver.DeviceName, DSN)` 创建唯一 `*sql.DB`，
  `sqlcontract.ApplyPoolConfig` 应用池参数（配置 Duration 转为整秒，正的小于
  1s 时长向上取为 1s），再通过 `entdb.NewEntClientWithDriver(cfg,
  entsql.OpenDB(driver.Dialect, sqlDB))` 复用同一连接，避免双连接池与双 Ping；
  生成的 `ent.Client` 直接使用 `wrapper.DataBase`。
- `Data.DB()` 返回底层 `*sql.DB`；`Data.Database()` 返回共享 `*entdb.EntClient`，
  用于受管 `QuerySql/ExecSql/SelectByPage`，不会额外开连接。
- Redis：`data.redis.enabled` 为真时通过 `NewRedisPoolWithError` 创建池（当前
  显式注入 `DialTimeout=5s`），`Data.Redis()` 返回 `redisPool.Client()`；
  清理函数调用 `redisPool.Close()` 后关闭 wrapper 与 `sqlDB`
  （`errors.Join` 合并错误）。
- 启动探测：使用 2s ctx 对 `sqlDB` 与 `redisClient` 执行 Ping，失败仅记录告警，
  由 readiness 探针决定流量接入。
- `Data.WithTx(ctx, fn)`：优先在 `wrapper.Driver().Tx(ctx)` 上开启事务，回调内的
  `*Data` 同时绑定生成的 Ent 客户端（`txEntDriver`）与
  `tx.WithDialectTx(dialectTx)` 返回的受管 SQL 客户端；Redis 与 Snowflake 共享。
  回调返回错误或 panic 自动回滚（panic 重抛）；提交失败也会尝试回滚，回滚时
  `sql.ErrTxDone` 被忽略。事务内：
  - `Database()` 绑定当前事务，受管 SQL 不逃逸事务；
  - `DB()` 返回 `nil`，因为 `*sql.DB` 无法绑定单个事务（需用 `Database()`）；
  - 事务内 Ent 驱动禁止嵌套事务，`Tx`/`BeginTx`/`WithTx` 返回
    `entdb.ErrTransactionUnsupported`；事务绑定客户端不继承父 Ent 客户端的
    hooks/interceptors（生成的 ent 客户端字段未导出）。
- 仅构造 Ent 客户端、未配置 `database` 的手工 `Data`，事务内同样不暴露
  `Database()`，避免绕过事务。

## 示例

```go
// 由 internal/data 装配（简化示意）
driver, _ := conf.NormalizeDatabaseDriver("postgres")
sqlDB, _ := sql.Open(driver.DeviceName, dsn)
_ = sqlcontract.ApplyPoolConfig(sqlDB, sqlcontract.PoolConfig{
    MaxOpenConns: 20, MaxIdleConns: 10, MaxLifetimeS: 300, ConnMaxIdleTimeS: 60,
})
wrapper, _ := entdb.NewEntClientWithDriver(&entdb.ConnectConfig{
    DataBaseType: driver.Type,
    DeviceName:   driver.DeviceName,
    DSN:          dsn,
    QueryTimeoutS: 5,
}, entsql.OpenDB(driver.Dialect, sqlDB))
defer sqlDB.Close()

type TodoRow struct {
    ID    int64  `sql:"id"`
    Title string `sql:"title"`
    Meta  []string `sql:"meta"` // 配合 DecodeJSON（Ent 路径已启用）
}

var rows []TodoRow
err := wrapper.QuerySql(&rows, "SELECT id, title, meta FROM todos WHERE status = ?;", 1)
```

```go
var page entdb.PageData
page.PageSize, page.PageCurrent = 20, 1
err := wrapper.SelectByPageContext(ctx,
    "SELECT id, title FROM todos WHERE status = ? ORDER BY id DESC",
    &rows, &page, 1)
// 仅在成功后 page.Count / page.PageCount 被写回

err = wrapper.TransactionContext(ctx, func(tx dialect.Tx) error {
    if err := tx.Exec(ctx, "UPDATE todos SET status = ? WHERE id = ?", []any{2, 1}, nil); err != nil {
        return err
    }
    txClient := wrapper.WithDialectTx(tx)
    return txClient.ExecSqlContext(ctx, "INSERT INTO audit(todo_id, action) VALUES (?, ?)", 1, "done")
})
```

```go
// 低层分页 helper：先 COUNT 再 DATA，最后写回分页状态
countSQL, countArgs, dataSQL, dataArgs, startNo, err :=
    sqlcontract.BuildCountAndPageQueries(q, "mysql", 10, 2, status)
if err != nil { return err }
var count int
if err := sqlDB.QueryRow(countSQL, countArgs...).Scan(&count); err != nil { return err }
pageCount, _, err := sqlcontract.ComputePage(count, 10, 2)
if err != nil { return err }
_ = startNo // 使用 dataSQL/dataArgs 查询后，将 pageCount/startNo 写回 PageData
```

```go
pool, err := redisdb.NewRedisPoolWithError(&redisdb.RedisPoolConfig{
    Addr: "127.0.0.1:6379",
    ReadTimeout: durationpb.New(2 * time.Second),
})
if err != nil { return err }
defer pool.Close()
ctx := context.Background()
if err := pool.Set(&ctx, "k", "v", time.Minute); err != nil { /* ... */ }
```

## 错误、并发、生命周期与安全

- 错误判断优先用 `errors.Is` 匹配 dberr/sqlcontract/entdb/redis 的共享 sentinel；
  COUNT/DATA 阶段错误已被包装但仍保留错误链；driver 原始错误不做全局归一化
  （由上层 `internal/pkg/errs` 中间件兜底）。
- 并发：`EntClient` 的占位符解析与 `Close` 有锁和 `sync.Once`；`RedisPool` 用
  RWMutex 读取关闭状态与客户端快照、`closeOnce` 关闭。两者可共享，但导出配置
  字段构造后不应并发修改。
- 生命周期：`NewEntClient` 拥有连接；`NewEntClientWithDriver` 不拥有外部驱动，
  调用方需自行关闭底层 `*sql.DB`（`internal/data` 显式关闭 `sqlDB`）；
  `NewEntDriver` 返回的驱动负责其内部连接；`RedisPool.Close` 为一次性语义，
  关闭后不可复用，重连需新建池。
- 安全：SQL 一律使用 `?` 参数并经过占位符校验/改写；PostgreSQL 严格模式可拒绝
  歧义 JSONB `?`；扫描标签与 `sql.Scanner` 仅接受受支持类型；RawBytes 自动复制；
  Redis 对 key/field/stream/id 做严格空值校验；`configs/` 不得提交真实凭据。
- 限制：驱动对 `context` 取消支持程度不同；`sql.DB` 无法绑定单事务（用
  `Database().ExecSqlContext/QuerySqlContext`）；Ent 事务内 hooks/interceptors
  不继承；SQL Server 需区分 `mssql` 与原生驱动；`dbutil` 对方言词法的识别不覆盖
  复杂扩展语法，严格模式下建议显式避免 `?` 歧义。

## 测试与验证

- 各包同目录维护离线单元测试：`dberr` 校验 sentinel 消息与别名身份；`dbutil`
  覆盖 SQL 规范化、方言词法、占位符计数/改写（含 JSONB、SQL Server）、分页
  子句与分页 SQL；`sqlcontract` 覆盖分页计算溢出、构建器参数截取/校验、池
  配置、超时转换、`DurationFromPB`、Ping；`sqlscan` 覆盖字段/嵌入/歧义、严格
  列、JSON 解码、RawBytes 复制、空结果与错误链；`ent` 覆盖方言与占位符策略、
  fake 驱动查询/分页/事务/回滚、原子写回、`WithDialectTx`、`Close` 幂等与 DB
  解包；`redis` 覆盖配置校验/归一化、命令参数、阻塞读 ctx 语义、并发 Close；
  `internal/data` 覆盖内存 SQLite 下 `WithTx` 事务绑定与资源清理。
- 运行：`go test -race ./internal/pkg/database/... ./internal/data/...`；集成测试
  `go test -tags=integration ./test/integration/...` 使用内存 SQLite 端到端验证
  真实分层；PostgreSQL/Redis testcontainers 通过 `make test-containers`
  （`integration containers` 双标签）运行，本地无 Docker 自动跳过。真实数据库
  行为（驱动占位符、事务隔离、连接回收）应以容器或实际服务验证，fake 驱动仅
  覆盖封装层契约。
