# database-timeseries — TDengine、IoTDB 与 InfluxDB 封装

`internal/pkg/database` 下三个独立时序数据库封装：

| 目录 | 包名 | 驱动/协议 | 定位 |
|---|---|---|---|
| `tdengine` | `tdengine` | `taosWS`（默认）/`taosRestful`/`taosSql` | SQL 风格时序库，客户端侧字面量绑定 |
| `iotdb` | `iotdb` | `apache/iotdb-client-go/v2/database` | SQL 风格时序库，支持 `$N`/`@name` 参数 |
| `influxdb` | `influxdb` | `influxdb-client-go/v2`（HTTP/Flux） | InfluxDB 2.x 查询与行协议写入 |

三者均复用 `dberr` 公共 sentinel、`dbutil` SQL 词法/占位符/分页 helper、
`sqlcontract` 分页/连接池/超时契约与 `sqlscan` 结果扫描（InfluxDB 使用自有的
Flux 结果映射）。关系型数据库与 Redis 见 [`database.md`](database.md)。

## 共享约定与包地图

```
dberr ◄── dbutil ◄── sqlcontract ◄── tdengine / iotdb
  ▲               └─ sqlscan ◄───── tdengine / iotdb
  └── influxdb（HTTP 客户端，同样复用 dbutil.ValidDestination、sqlcontract.DurationFromPB）
```

- 公共错误 sentinel（`ErrNilConfig`、`ErrNilDB`、`ErrNilContext`、`ErrEmptySQL`、
  `ErrNilDestination`、`ErrInvalidPageSize`、`ErrInvalidPageCurrent`、
  `ErrInvalidPoolConfig`、`ErrTransactionUnsupported`、`ErrPlaceholderMismatch`
  等）直接复用 `dberr` 变量，跨包 `errors.Is` 一致。
- 三个客户端都保留公开的底层句柄（`TDengineClient.DataBase`、
  `IoTDBClient.DataBase`、`InfluxDBClient.Client`/`QueryAPI`/`WriteAPI`），
  但直接操作会绕过封装的校验、绑定、超时与生命周期管理。
- 三者均为独立时序能力，不接入模板默认的关系型 `internal/data` 装配；可在
  `data` 层仓库内按需创建与管理，保持分层边界。

## TDengine

### 类型、配置与驱动依赖

- `DataType`：`DB_TDengine = "tdengine"`；`DataBaseType` 为空默认 tdengine，
  非 tdengine 返回 `ErrUnsupportedDBType`。
- 包内空白导入 `driver-go/v3/taosWS` 与 `taosRestful`；`DeviceName` 为空默认
  `taosWS`。`taosSql` 也被识别为内置驱动（用于 DSN 校验与 Ping 探针），但不
  由本包自动注册。
- `ConnectConfig`：`DataBaseType`、`DeviceName`、`DSN`、`MaxIdleConns`、
  `MaxOpenConns`、`MaxLifetimeS`、`ConnMaxIdleTimeS`、`ConnectTimeoutS`
  （连接/Ping 超时秒，0 默认 5s）、`QueryTimeoutS`（查询超时秒；0 不额外
  派生查询 context 超时，但在 taosWS DSN 中会回退为 `ConnectTimeoutS`
  注入 read/writeTimeout）、`SkipPing`（跳过构造期 Ping）。
- `TDengineClient{DataBase *sql.DB, ...}`，`PageData` 同关系型
  （`Count/PageCount/PageSize/PageCurrent`）。

### DSN 校验与 taosWS 超时注入

- `validateDSN`：DSN 为空返回 `ErrEmptyDSN`；仅对内置驱动
  `taosWS/taosRestful/taosSql` 按 `[user[:password]@][net[(addr)]]/dbname[?params]`
  校验，失败返回包装 `ErrInvalidDSN` 的错误；自定义驱动只校验非空。
- 前缀校验：`addr` 需 `host:port` 且 host 非空时端口须为数字；`taosSql` 额外
  允许 `cfg(/path)` 形式且路径非空；无 `=` 的无值参数（如 `?readTimeout`）按
  驱动行为忽略。
- 参数白名单按驱动区分：
  - `taosWS`：`interpolateParams`(bool)、`token`、`enableCompression`(bool)、
    `readTimeout`/`writeTimeout`(duration)；
  - `taosRestful`：`interpolateParams`、`disableCompression`、`readBufferSize`、
    `token`、`skipVerify`；
  - `taosSql`：`interpolateParams`、`loc`、`cgoThread`、
    `cgoAsyncHandlerPoolSize`。
  属于其他内置驱动的参数会被明确拒绝，未知参数仅做 URL 转义校验后透传；
  `token` 不解码。
- `injectTaosWSDSNTimeouts`：taosWS 驱动忽略 context，本包在构造时向 DSN 注入
  `readTimeout` 与 `writeTimeout`（Go duration 字符串，如 `"5s"`）：
  优先使用 `QueryTimeoutS`，为 0 时回退 `ConnectTimeoutS`（默认 5s）；DSN 已
  显式配置的对应参数保留用户值不覆盖；无 `=` 的参数项不视为已配置。

### BindParams 参数绑定（防注入）

`BindParams(query, args...) (string, error)` 将字符串、标识符、注释之外的 `?`
按位置内联为 TDengine 字面量，返回值应直接以**无参 SQL** 发送给驱动，避免
taosWS/taosSql `interpolateParams=true` 拼接字符串/`[]byte` 引发注入。
占位符识别规则与 `dbutil.CountPlaceholders(q, "tdengine")` 完全一致：
单引号支持反斜杠与双写转义；双引号/反引号仅双写转义；`--`/`/* */` 注释；
`\?` 为转义字面量。

- 绑定前校验 SQL 长度不超过 1 MiB（`ErrSQLTooLong`，与 taosSql 驱动限制一致），
  绑定后再次校验；占位符数与参数数不一致返回 `ErrParamCountMismatch`
  （即 `dberr.ErrPlaceholderMismatch`）。
- 支持类型：`nil`、指针解引用（nil 指针 -> `NULL`）、`driver.Valuer`
  （`Value()` 出错同时包装 `ErrUnsupportedParamType` 与原错误）、
  `time.Time`（`RFC3339Nano` 单引号字符串）、有/无符号整数（`uint64 >
  math.MaxInt64` 拒绝）、浮点（拒绝 `NaN/Inf`）、`bool`（`true/false`）、
  字符串、`[]byte`（nil -> `NULL`，非 nil 按字符串转义）、命名的标量/字节切片、
  `json.Number`（按字符串处理）。拒绝 `uintptr` 及其他类型（含 map/struct）。
- 字符串字面量转义反斜杠、单引号、`\n`、`\r`、`\t`、`\0`。
- 注：`taosRestful` 允许 `interpolateParams=false` 但带参查询返回
  `driver.ErrSkip` 且无服务端 Prepare；本封装始终先 `BindParams` 再发无参 SQL，
  不受此限制影响。

### 客户端 API、分页与生命周期

- 构造：
  - `NewTDengineDb(conf) (*sql.DB, error)`：校验配置/池/超时/驱动/DSN，应用池
    配置（先于 Ping），默认执行 `PingWithProbe`，失败关闭连接并返回
    `ping database: ...`。
  - `NewTDengineClient(conf)`：创建并拥有底层 `*sql.DB`，`Close` 关闭连接。
  - `NewTDengineClientWithDB(db, opts...)`：默认不拥有外部连接（`Close` 为
    空操作）；`NewTDengineClientWithDBOwned` 或 `WithOwnsDB(true)` 接管所有权。
    `ClientOption` 还有 `WithDriverName`、`WithQueryTimeout`、
    `WithConnectTimeout`。
- `DB()` 返回底层 `*sql.DB`（nil 客户端返回 nil）。
- `PingWithProbe(ctx, db, driverName, timeout)`：同一带超时 ctx 先 `PingContext`，
  对内置驱动再执行 `SELECT SERVER_VERSION()` 轻量查询探针（`taosRestful` 的 Ping
  是空操作）；`timeout <= 0` 使用 5s。`TDengineClient.PingContext` 使用
  `connectTimeout`（默认 5s）。
- `QuerySql` / `QuerySqlContext(data, sqlStr, values...)`：校验 db/ctx/dest，
  规范化（空 -> `ErrEmptySQL`），`BindParams` 后无参查询，`sqlscan.ScanRows`
  扫描（默认忽略未知列）；配置了 `QueryTimeoutS` 时派生查询超时。
- `ExecSql` / `ExecSqlContext` / `ExecSqlResult` / `ExecSqlResultContext`：
  同样规范化 + 绑定 + 超时；规范化 SQL 为 `tdengine` 方言。
- `SelectByPage` / `SelectByPageContext`：经 `NormalizePageSQL` 额外拒绝
  `UNION`、`PARTITION BY`（及顶层 LIMIT/OFFSET/锁等），用
  `BuildCountAndPageQueries` 构造；COUNT 结果必须为**恰好单行非负整数**，零行/
  多行/负值包装 `ErrInvalidCountResult`（负值与多行同时保留 `ErrInvalidCount`
  链）。count 与 data 各自派生独立超时；所有参数在发查询前统一 `BindParams`
  （绑定失败不消耗 count 查询）；仅数据扫描成功后写回 `page.Count/PageCount`；
  错误分别包装 `WrapCountError`/`WrapDataError`。
- `SelectByPageWithCount`（`where` 同时校验 count 与 data 占位符数）、
  `SelectByPageWithCountArgs`（countArgs/dataArgs 独立，分页参数自动追加）及
  对应 `Context` 版本。
- 事务：`ExecTrans*` 仍校验 db/ctx/SQL/参数绑定，然后返回
  `ErrTransactionUnsupported`；`Transaction*` 校验 db/ctx/回调后同样返回不支持。
- `Close()`：nil 客户端/连接返回 `ErrNilDB`；非拥有连接返回 nil；拥有连接依赖
  `database/sql` 幂等关闭。
- 错误导出：重新导出 dberr 公共项与 `ErrPageOffsetOverflow`；绑定特有
  `ErrUnsupportedParamType`、`ErrSQLTooLong`。
- 限制：`taosWS`/`taosSql` 对 `context` 取消/超时只能尽力而为（在途读写/Close
  可能无法立即中断），超时主要依赖 DSN 注入的 read/writeTimeout 兜底；WebSocket
  握手/认证阶段仍受驱动固定超时影响；fake 驱动测试无法验证真实取消行为。

## IoTDB

### 类型、配置与 DSN

- `DataType`：`DB_IoTDB = "iotdb"`；空值默认 iotdb，其他返回
  `ErrUnsupportedDBType`。
- 驱动依赖 `github.com/apache/iotdb-client-go/v2/database`，默认 `DeviceName`
  为 `"iotdb"`；自定义 `DeviceName` 跳过驱动专属 DSN 校验（仍拒绝空 DSN）。
- `ConnectConfig` 字段同 TDengine（除无 `SkipPing`），`ConnectTimeoutS=0` 默认
  5s，`QueryTimeoutS=0` 不限制查询（Ping 仍用 connect timeout）。
  注意 `database/sql` 连接池与驱动内部 SessionPool 构成双层池，`MaxOpenConns=0`
  不限制连接数，生产应显式设置上限；池字段 0 保留 `database/sql` 默认值。
- `IoTDBClient{DataBase *sql.DB, ...}` 与 `PageData`。
- `NewIoTDBDb`：校验池/超时/类型/空 DSN；默认驱动时 `validateIoTDBDSN`：
  - 用 `url.Parse` 校验 scheme 为 `iotdb`（忽略大小写）、host 非空；
  - host 支持逗号分隔多地址，逐地址 `host:port` 且 host 非空、端口 1..65535
    （多地址用于连接阶段顺序重试，已建立连接不做运行时故障转移）；
  - 仅允许查询参数 `fetch_size`、`time_zone`、`connect_retry_max`、`username`、
    `password`，未知参数/非法转义拒绝；
  - 调用驱动 `ParseDSN`，并校验 `fetch_size > 0`、`connect_retry_max >= 0`、
    `time_zone` 可被 `time.LoadLocation` 加载；失败统一包装 `ErrInvalidDSN`。
  随后 `sql.Open` -> 应用池配置 -> 带超时 Ping（驱动 panic 已 recover），失败
  清理连接并返回 `ping iotdb: ...`。
- `NewIoTDBClient(conf)` 创建客户端并拥有连接；`DB()`、`Close()`（nil/空连接
  返回 `ErrNilDB`，`database/sql` 重复关闭安全，Close 驱动 panic 转 error）。

### 占位符规则与参数归一化

IoTDB 入口按 v2 驱动词法扫描占位符，规则比 `dbutil` 更贴近驱动：

- 单引号字符串支持 `\\`/`\'` 反斜杠转义和双写单引号；`--` 行注释（`\n`/`\r`
  结束）与 `/* */` 块注释；双引号/反引号**不是**驱动词法引号状态，其中的
  `?`/`$N`/`@name` 仍计为占位符；`\?` 在普通状态视为转义字面量。
- 支持三类占位符：位置 `?`（按出现次数计数，`\?` 不计）；编号 `$N`（按最大
  编号计数，可乱序/复用，前导零如 `$01` 视为非法）；命名 `@name`（标识符字符
  `[A-Za-z0-9_]`，按唯一名称集合匹配）。
- 校验规则：
  - 单一 SQL 混用任意两种形式返回同时包装 `ErrMixedPlaceholders` 与
    `ErrPlaceholderMismatch` 的错误；
  - 参数混用命名与匿名（或命名参数绑定位置/编号 SQL）返回混合错误；
  - 封装要求占位符所需参数与传入参数**恰好相等**（多余参数也报错）；纯
    `$N`/`$0` 零参数也报错，避免漏到服务端；
  - 命名参数支持 `sql.NamedArg`、`database/sql/driver.NamedValue` 以及 IoTDB
    驱动的 `NamedValue`/`NamedDateValue`，空名按匿名处理。
- `normalizeIoTDBParam` 在发送前清洗参数，避免驱动 `fmt.Sprint` 无引号拼接：
  named 类型递归归一化；nil 指针/typed nil -> `NULL`；`[]byte`/命名 `[]byte`
  复制并在 nil 时转 nil；整数按 Kind 转 `int64`，无符号转 `uint64`，浮点转
  `float64` 并拒绝 `NaN/Inf`；`time.Time`/`bool`/`string` 保留；实现
  `driver.Valuer` 的调用 `Value()`（出错包装 `ErrUnsupportedParamType`）；
  反射兜底标量/字符串/字节切片；拒绝 map/struct/复杂类型及不支持类型。
- `QuerySqlWithOptions` / `QuerySqlWithOptionsContext` 支持
  `sqlscan.ScanOptions`（严格列、`DecodeJSON`），默认 `QuerySql` 忽略未知列。

### 查询、COUNT 语义、分页与 panic 防护

- `QuerySql*`：校验 db/ctx/dest，`NormalizeSQL`（空 -> `ErrEmptySQL`）后
  `normalizeIoTDBArgs` 校验/归一化（占位符不匹配/混用使用共享 sentinel），
  派生查询超时后执行并 `sqlscan` 扫描。
- `ExecSql` / `ExecSqlContext`：同样规范化与参数归一化，带超时执行；驱动 panic
  通过 `defer recover` 转为 error。
- COUNT 两条路径：
  1. `SelectByPage` / `SelectByPageContext` 使用**流式计数** `countByStream`：
     先对原 SQL 剥离顶层 `ORDER BY`，再按剩余 SQL 重新筛选/截取参数（位置
     占位符取前 N 个，`$N` 取前 maxN 个，`@name` 仅保留被引用命名参数，无占位
     符返回 nil），执行原查询逐行计数。服务端仍需执行并传输所有匹配行，成本
     与行数成正比；大数据量应优先用 `SelectByPageWithCount`。
  2. `SelectByPageWithCount` / `SelectByPageWithCountArgs` 执行调用方提供的
     `countSQL`：`countByQuery` 用 `int64` 扫描第一行，要求恰好单行、非负且不
     超过 `int` 上限，否则返回 `ErrInvalidCountResult`（负值同时保留
     `ErrInvalidCount` 链）。`WithCount` 要求 `where` 在 count 与 data 两处占位
     符数都严格匹配；`WithCountArgs` 可传独立 `countArgs`/`dataArgs`。
- 数据查询禁止原生编号/命名占位符与追加的 `LIMIT ? OFFSET ?` 分页参数混用
  （返回混合错误）；countSQL 不追加分页参数，允许原生/命名占位符，仅需参数
  归一化。
- `SelectByPage*` 校验 `NormalizePageSQL` 拒绝顶层分页/锁/选项子句；数据阶段
  错误包装 `WrapDataError`，count 阶段错误包装 `WrapCountError`；count 与 data
  各自从调用方 ctx 派生独立查询超时；仅在数据扫描成功后原子写回
  `page.Count/PageCount`。
- 事务：`ExecTrans` 仍校验 db/SQL/参数后返回 `ErrTransactionUnsupported`；
  `Transaction(fn)` 校验 db、回调非空后返回不支持。
- `Ping()` / `PingContext(ctx)`：使用 `ConnectTimeoutS`（默认 5s），不受
  `QueryTimeoutS` 影响；驱动 panic 转为 error。
- Panic 防护：查询、流式计数、count 查询、执行、Ping、Close 均 recover 上游
  驱动内部 panic 并转为 error；若 ctx 已取消/超时，panic 错误通过 `%w` 同时
  保留 `ctx.Err()`；panic 路径会尽量用 `rows.Err()` 补全错误链。注意上游驱动在
  部分错误路径可能直接 panic，recover 只防进程崩溃，不能保证连接状态/结果一致。
- 限制：IoTDB v2 驱动在 Open、Fetch、Close 阶段可能无法及时响应 context；
  context 超时主要在 `database/sql` 排队及驱动支持的阶段生效。

## InfluxDB

### 配置与构造校验

`InfluxDBConfig`：

| 字段 | 说明与校验 |
|---|---|
| `URL` | 去空白后为空 `ErrEmptyURL`；解析失败或非 http/https、无 host 为 `ErrInvalidURL` |
| `Token` | 非空，否则 `ErrEmptyToken`（1.8 兼容可用 `username:password`） |
| `Org` / `Bucket` | 非空，否则 `ErrEmptyOrg` / `ErrEmptyBucket` |
| `Timeout` | 默认 20s；负数/非法 Duration/溢出 `ErrInvalidTimeout`；`0` 显式关闭超时 |
| `IdleConnTimeout` | 默认 90s；`DialTimeout` 默认 5s |
| `MaxIdleConns` / `MaxIdleConnsPerHost` | 负数 `ErrInvalidPoolConfig`；0 默认 100/100，回写实际生效值 |
| `InsecureSkipVerify` | TLS 跳过证书校验（由调用方显式承担风险） |
| `ApplicationName` | 为空使用包路径默认值 |
| `UseGZip` | 传给上游 Options |
| `WriteOptions` | 见下；构造时深拷贝配置、Duration 与默认 tag map |

- `NewInfluxDBClient(conf)` 构造过程不访问网络。HTTP 配置：
  `Transport.ResponseHeaderTimeout=Timeout`；`DialContext` 使用 `DialTimeout`、
  KeepAlive 30s；`IdleConnTimeout`；`TLSHandshakeTimeout=10s`；
  `ExpectContinueTimeout=1s`；`ForceAttemptHTTP2=true`；`ProxyFromEnvironment`；
  `http.Client.Timeout` 不设总时长（避免切断长流式查询），单次操作超时通过
  ctx 派生。Timeout=0 时 ResponseHeaderTimeout=0 且不派生默认 ctx 超时。
- `WriteOptions`：
  - `Precision` 支持 `ns`（默认/空）、`us`、`ms`、`s`，非法 `ErrInvalidPrecision`；
  - `DefaultTags` 附加到每个写入点（点自身同名 tag 优先），空 key 返回
    `ErrEmptyTagKey`；
  - `MaxRetries`、`RetryInterval`（毫秒）、`RetryBufferLimit` 不得为负，否则
    `ErrInvalidWriteOptions`；`RetryBufferLimit` 仅传给上游异步写配置，阻塞写
    不使用（0 保留上游默认）。
  - 重试策略：仅对 429/5xx 与 `net.Error` 的 Timeout/Temporary 等可重试错误
    生效；`context.Canceled`/`DeadlineExceeded` 不重试；忽略服务端
    `Retry-After`，按 `RetryInterval` 固定间隔重试；等待期间 ctx 完成则返回
    `ctx.Err()`；0 表示立即重试（仍检查 ctx）。
- 公开字段 `Config`、`Client`、`QueryAPI`、`WriteAPI` 构造后不应修改，可并发
  读取。构造创建的客户端每次查询通过 `Client.QueryAPI(org)` 新建独立 QueryAPI
  避免并发初始化竞态；手动构造/测试注入 `QueryAPI`（`useClientQueryAPI=false`）
  时使用注入实例。

### 查询与结果映射

- `Query(&ctx, data, flux, params...)` 为兼容旧签名；推荐
  `QueryWithContext(ctx, ...)`。`QuerySql`/`QuerySqlContext` 已弃用（实际执行
  Flux 而非 SQL）。
- 每次操作经 `beginOp` 注册可取消在途操作：`Close` 后返回 `ErrClientClosed`；
  `withTimeout` 仅在 ctx 尚无 deadline 且配置 Timeout>0 时派生超时，显式
  deadline 不被截断。
- 校验：`ctx`/client 为空返回 `ErrNilContext`/`ErrNilDB`；Flux 空白
  `ErrEmptySQL`；`data` 必须非 nil 指针（`ErrNilDestination`）；`params` 只能
  0 个或 1 个，1 个时须为 map（key 为 string 且非 nil）或 struct；参数值规则
  对齐上游：至多解引用一层指针、支持基础类型/`string`/`time.Time`、拒绝
  接口/map 中的指针与多级指针、typed nil 容器、非法类型、`NaN/Inf`，否则
  `ErrInvalidQueryParams`。
- 映射目标：`map[string]any`、基础类型、结构体（或指针）只映射**首行**（后续
  行仍消费但忽略）；切片（或指向切片）追加全部行；空结果时 map 置为非 nil
  空 map、切片为非 nil 空切片、单值为零值。
  - 结构体字段优先级：`influx` tag > `json` tag > `sql` tag > 字段名，忽略大
    小写；支持前导 `_` 列名回退匹配；匿名嵌入按深度展开，同深度歧义报错；
    精确 `"-"` 排除（`"-,omitempty"` 按名 `-` 处理）。
  - 基础值读取 `_value`；支持 `sql.Scanner`；`time.Time` 接受 `time.Time` 或
    `RFC3339Nano` 字符串；`[]byte` 复制；数值转换做溢出与正负校验
    （`int`/`uint` 位宽、`float32` 溢出、`NaN/Inf`）。
- gzip 响应 body 关闭：`trackedTransport` 在 context 中携带 `queryBodyTracker`，
  包装原始 `resp.Body`；上游 `gzip.Reader.Close` 不关闭底层 body，正常 EOF、
  解析错误、取消与映射错误路径均通过 tracker 关闭仍未关闭的原始 body；错误
  路径用 `closeQueryResultBody` 直接关闭当前 `result.Closer`（不调用会排空
  剩余数据的 `result.Close()`，避免慢/无限流阻塞），汇总关闭错误用
  `errors.Join` 保留全部错误。

### 写入、Ping 与关闭

- `Write`/`WriteWithContext(measurement, tags, fields, ts)`：校验 measurement
  非空、tag key 非空（空 tag key 返回 `ErrEmptyTagKey`）；fields 按 Kind
  规范化：`time.Time` 保留、有符号整数转 `int64`、无符号转 `uint64`
  （拒绝 `uintptr`）、浮点转 `float64`（拒绝 `NaN/Inf`）、`bool`/`string`
  保留、`[]byte`/命名 `[]byte` 转 string；fields 为空或 field key 为空返回
  `ErrEmptyFields`，typed nil/不支持类型值返回 `ErrInvalidFieldValue`/
  `ErrInvalidFieldType`。构造 point 后带超时与重试写入。
- `WritePoint`/`WritePointWithContext(point)`：校验 point 非 nil、measurement
  非空、fields 非空、field/tag 非 nil 且 key 非空，field 值仅接受 `bool`、
  `int`、`int64`、`uint64`、`string`、非 nil `[]byte`、有限 `float32/64`。
- `WritePoints*`：points 为空 `ErrEmptyPoints`，逐点校验后批量写入。
- `WriteRecord*`：忽略空白行，全部为空返回 `ErrEmptyRecord`。
- `Ping` / `PingWithContext` 返回 `(bool, error)`，仅检查服务连通性，不校验
  Token/Org/Bucket 权限或读写能力。
- `Close()`：nil 返回 `ErrNilDB`；`closeOnce` 幂等；进入关闭后拒绝新操作，取消
  所有在途操作并等待其退出，再关闭空闲 HTTP 连接与上游客户端；`Client` 为 nil
  时仍尝试释放 `httpClient` 并返回 `ErrNilDB`；关闭后业务方法返回
  `ErrClientClosed`。
- 错误导出：公共 sentinel 复用 dberr；模块本地错误包括 `ErrEmptyURL`、
  `ErrInvalidURL`、`ErrEmptyToken`、`ErrEmptyOrg`、`ErrEmptyBucket`、
  `ErrInvalidQueryParams`、`ErrNilPoint`、`ErrEmptyPoints`、`ErrEmptyMeasurement`、
  `ErrEmptyFields`、`ErrInvalidFieldValue`、`ErrInvalidFieldType`（同时匹配
  `ErrInvalidFieldValue`）、`ErrEmptyTagKey`、`ErrEmptyRecord`、`ErrClientClosed`、
  `ErrInvalidPrecision`、`ErrInvalidWriteOptions`、`ErrNilField`、`ErrNilTag`。

## 与 `internal/data` 的集成

- 模板默认 `internal/data` 只装配关系型数据库（Ent/`sql.DB`）与 Redis；三个
  时序封装未接入默认 `conf.Data` 与 Wire ProviderSet，按需在 `data` 层仓库或
  任务中独立使用，避免把时序连接塞入关系型事务或同一批表写入。
- 使用时应遵循分层：在 `data` 层创建长生命周期客户端（如 `NewTDengineClient`、
  `NewIoTDBClient`、`NewInfluxDBClient`），持有到应用退出并在清理函数中
  `Close()`；`biz` 声明仓库接口，仓库把结果扫描为 PO 再转 DO，错误映射为 biz
  有类型错误，不把驱动错误直接暴露到 `service`。
- 三者构造均不依赖 `configs/` 默认配置段，可用环境变量占位符提供 DSN/Token
  等敏感项；生产 Token/密码不要写入仓库配置文件。

## 示例

```go
// TDengine：默认 taosWS，构造时注入 read/writeTimeout 并执行 Ping 探针
tc, err := tdengine.NewTDengineClient(&tdengine.ConnectConfig{
    DSN:             "root:taosdata@ws(127.0.0.1:6041)/power?token=xxx",
    MaxOpenConns:    10,
    ConnectTimeoutS: 5,
    QueryTimeoutS:   3,
})
if err != nil { return err }
defer tc.Close()

var page tdengine.PageData
page.PageSize, page.PageCurrent = 100, 1
err = tc.SelectByPageContext(ctx,
    "SELECT ts, current FROM meters WHERE location = ? AND ts >= ? ORDER BY ts DESC",
    &rows, &page, "beijing", time.Now().Add(-time.Hour))
// 参数已由 BindParams 安全内联；仅数据查询成功后写回 page.Count/PageCount
```

```go
// IoTDB：默认驱动 "iotdb"，占位符与参数按驱动规则校验/归一化
ic, err := iotdb.NewIoTDBClient(&iotdb.ConnectConfig{
    DSN:             "iotdb://127.0.0.1:6667/root?fetch_size=1000&time_zone=Asia/Shanghai",
    MaxOpenConns:    8,
    ConnectTimeoutS: 5,
    QueryTimeoutS:   10,
})
if err != nil { return err }
defer ic.Close()

var rows []Reading
err = ic.QuerySqlContext(ctx, &rows,
    "SELECT time, value FROM root.sg.device WHERE status = ? AND region = ?",
    1, "east") // 也可用统一命名参数：WHERE region = @region + sql.Named("region", "east")
```

```go
// InfluxDB 2.x：Flux 查询 + 阻塞写入
db, err := influxdb.NewInfluxDBClient(&influxdb.InfluxDBConfig{
    URL: "https://influx.example.com", Token: os.Getenv("INFLUX_TOKEN"),
    Org: "demo", Bucket: "metrics", UseGZip: true,
    Timeout: durationpb.New(15 * time.Second),
    WriteOptions: &influxdb.WriteOptions{
        Precision: "ms", MaxRetries: 3, RetryInterval: 200,
        DefaultTags: map[string]string{"service": "api"},
    },
})
if err != nil { return err }
defer db.Close()

err = db.WriteWithContext(ctx, "cpu", map[string]string{"host": "h1"},
    map[string]any{"usage": 0.5}, time.Now())
err = db.QueryWithContext(ctx, &rows, `
  from(bucket: "metrics")
    |> range(start: -1h)
    |> filter(fn: (r) => r._measurement == "cpu")`, nil)
```

## 错误、并发、生命周期与安全

- 统一使用 `errors.Is` 判断共享 sentinel；count/data 错误由
  `sqlcontract.WrapCountError/WrapDataError` 包装，仍保留 `ErrInvalidCountResult`、
  `ErrPlaceholderMismatch` 等链；InfluxDB 关闭错误可能通过 `errors.Join` 同时
  携带解析/ctx/关闭错误。
- 并发：TDengine/IoTDB 客户端基于 `*sql.DB` 并发安全，`queryTimeout` 等构造后
  只读；InfluxDB 使用 `stateMu` 跟踪在途操作、`opWG` 等待退出、`closeOnce`
  保证幂等，查询按次获取独立 QueryAPI；`Close` 返回后不再有访问底层客户端的
  操作。
- 生命周期：TDengine 的 `NewTDengineClientWithDB` 默认不拥有连接，需显式
  `WithOwnsDB(true)` 或使用 Owned 构造；IoTDB `NewIoTDBDb` 返回的 `*sql.DB`
  由调用方关闭；InfluxDB 必须 `Close` 释放连接并拒绝后续操作；三者均不可在
  Close 后复用。
- 安全：TDengine 始终客户端绑定字面量并以无参 SQL 发送，规避驱动字符串拼接
  注入；严格校验 `data` 目标、参数类型与 SQL 长度；IoTDB 拒绝复杂类型参数并
  序列化命名参数，避免驱动 `fmt.Sprint` 无引号拼接；InfluxDB 校验 URL scheme、
  参数类型与字段值，`InsecureSkipVerify` 仅由显式配置开启，Token 通过环境变量
  或 Secret 注入。
- 已知驱动限制：TDengine `taosWS/taosSql` 与 IoTDB v2 驱动对 ctx 取消支持有限
  （Open/Query/Fetch/Close 可能延迟或忽略）；IoTDB 上游错误路径可能 panic（已
  recover 并转 error）；InfluxDB 依赖 HTTP 响应头超时与 ctx deadline，不设
  `http.Client.Timeout` 总时长，长流式查询需调用方自行控制 ctx。

## 限制与测试

- 离线单元测试使用 fake `database/sql/driver` 与可替换 seam 验证封装契约，不
  依赖外部服务：
  - TDengine：`BindParams` 词法与类型/错误/长度边界、与 `dbutil` 占位符一致性、
    DSN 校验与 taosWS 超时注入/保留、`PingWithProbe`、分页子句拒绝与 count 错误
    链、参数绑定失败不消耗 count、超时/取消与并发 Close、客户端所有权选项；
  - IoTDB：DSN 校验（scheme/多地址/端口/未知参数/`fetch_size`/时区）、占位符
    扫描与 `$N`/`@name` 校验及混合错误、参数归一化与命名参数、`countByStream`
    ORDER BY 剥离后参数筛选、自定义 count 单行/非负/溢出、分页错误与原子写回、
    panic recover 与错误链、超时默认值与并发 Close；
  - InfluxDB：配置校验与深拷贝、TLS/超时/写选项、Flux 查询映射（首行/切片/
    结构体 tag/溢出/空结果）、参数校验、gzip body 关闭与错误合并、阻塞写重试
    分类、Ping、Close 等待在途操作、响应体延迟/慢流与关闭错误路径。
- 运行：`go test -race ./internal/pkg/database/tdengine/... ./internal/pkg/database/iotdb/... ./internal/pkg/database/influxdb/...`。
- 真实集成验证建议：fake 驱动无法验证真实驱动的取消、超时、占位符与网络错误。
  针对真实服务补充受标签控制的集成测试：
  1. TDengine 分别验证 `taosWS`/`taosRestful`/`taosSql`（若可用）的 DSN 参数、
     `SELECT SERVER_VERSION()` 探针、`BindParams` 后无参查询、分页 COUNT/DATA、
     超时与 Close 行为，确认 taosRestful `interpolateParams=false` 不受影响；
  2. IoTDB 验证多地址连接重试、SessionPool 与 `MaxOpenConns` 双层池上限、
     `$N`/`@name` 绑定、`SelectByPage` 流式计数与 `SelectByPageWithCountArgs`
     性能差异、超时下的 Open/Fetch 行为与驱动异常恢复；
  3. InfluxDB 2.x 验证 Token/Org/Bucket 权限、Flux 查询映射与空结果、`WriteOptions`
     精度/默认 tag/重试（可模拟 429/5xx）、`UseGZip` 响应 body 关闭、Ping 与
     并发 Close 无泄漏。
  测试应使用独立 database/namespace/measurement 并在结束时清理，避免污染共享
  环境；敏感凭据通过环境变量注入。
