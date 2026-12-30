# logger 日志包

## 概述与边界

`internal/pkg/logger` 封装 Go 标准库 `log/slog` 与 Kratos v3 日志处理器，为整个服务提供统一的日志入口。它负责：

- 日志级别解析、文本/JSON 编码、调用方源码位置开关；
- 可选敏感字段与敏感字符串脱敏；
- 低级别日志的确定性按比例采样；
- 文件输出与 lumberjack 轮转；
- 通过 HTTP POST JSON Lines 异步投递日志；
- 慢请求判定中间件 `SlowThreshold`；
- 动态日志级别更新（`*slog.LevelVar`）；
- 从日志调用 context 自动附加 OpenTelemetry Trace 属性。

职责边界：包内不包含业务日志语义，不实现日志聚合后端的重试协议，不负责 Kratos 服务的日志中间件编排（由 `internal/server` 装配）。脱敏仅覆盖日志输出路径，不替代业务层对敏感数据的处理。

## 配置/选项表

### Options

| 字段 | 类型 | 默认/零值语义 | 说明 |
|------|------|---------------|------|
| `Level` | `string` | `info` | 最低级别；支持 `debug`、`info`、`warn`、`warning`、`error`、`fatal`，大小写与首尾空白不敏感；未知值回退 `info` |
| `Format` | `string` | `text` | `json`（忽略大小写与空白）输出 JSON，其余一律 text |
| `AddSource` | `bool` | `false` | 是否记录调用方文件与行号 |
| `Writer` | `io.Writer` | `os.Stdout` | 主输出；`Build` 中为 nil 时使用标准输出 |
| `Redact` | `bool` | `false` | 启用 `ReplaceAttr` 脱敏（默认敏感键 + 字符串模式） |
| `RedactKeys` | `[]string` | 空 | 追加到内置键集合的敏感键名，空白项被忽略 |
| `SampleRatio` | `float64` | 不采样 | 仅在开区间 `(0,1)` 时启用采样；`<=0` 或 `>=1` 时完全不包装采样器 |
| `SlowThreshold` | `time.Duration` | `0` | 慢请求阈值，供 `SlowThreshold` 中间件结合配置使用；`<=0` 表示不判定慢 |
| `File` | `*FileOptions` | `nil` | 文件输出与轮转；仅在 `Path` 非空白时启用 |
| `Remote` | `*RemoteOptions` | `nil` | HTTP 远程投递；仅在 `Endpoint` 非空白时启用 |

### FileOptions

| 字段 | 类型 | 实际取值规则 |
|------|------|--------------|
| `Path` | `string` | 日志文件路径；`TrimSpace` 后为空则不创建轮转 writer |
| `MaxSizeMB` | `int` | 单文件最大 MB；`<=0` 归一化为 `100` |
| `MaxBackups` | `int` | 历史备份数量；负数归一化为 `0`，`0` 使 lumberjack 保留全部历史备份 |
| `MaxAgeDays` | `int` | 历史文件保留天数；负数归一化为 `0`，`0` 不按天数清理 |
| `Compress` | `bool` | 是否压缩历史备份 |

### RemoteOptions

| 字段 | 类型 | 实际取值规则 |
|------|------|--------------|
| `Endpoint` | `string` | 投递地址；不含 `"://"` 时，`Insecure` 为 true 补 `http://`，否则补 `https://` |
| `Insecure` | `bool` | 仅影响无协议头地址的协议推断，不修改 TLS 配置 |
| `Headers` | `map[string]string` | 每个请求附加的头，设置时可能覆盖默认 `Content-Type` |
| `Timeout` | `time.Duration` | 单次 HTTP 请求超时；`<=0` 归一化为 `2s` |

## 核心 API

```go
type Options struct { ... }
type FileOptions struct { ... }
type RemoteOptions struct { ... }

func Build(opts Options) (*slog.Logger, *slog.LevelVar, func())
func NewWithCleanup(opts Options) (*slog.Logger, func())
func New(opts Options) *slog.Logger
func SetLevel(levelVar *slog.LevelVar, level string)
func ParseLevel(level string) slog.Level
func SlowThreshold(logger *slog.Logger, threshold time.Duration) middleware.Middleware
func RedactString(s string) string

type Redacter interface { Redact() string }
```

### Build / NewWithCleanup / New 差异与清理语义

- `Build` 是完整构造入口：依次解析 Writer、文件轮转、远程 writer，创建 `slog.LevelVar` 并设置初始级别，通过 `kratoslog.NewHandler` 组装处理器，可选再包一层采样处理器。返回：
  1. `*slog.Logger`：基于处理器创建；
  2. `*slog.LevelVar`：可供热更新级别；
  3. `func()`：清理函数。
- 清理函数内部使用 `sync.Once`，可安全重复调用且幂等。首次调用时按顺序执行已注册的关闭函数（轮转 writer 的 `Close`、远程 writer 的 `Close`），关闭错误被忽略（`_ = closeFn()`）。返回的 `LevelVar` 在清理后仍可读写。
- `NewWithCleanup` 等价于 `Build` 并丢弃 `LevelVar`，返回 logger 与清理函数。
- `New` 为避免调用方泄漏无释放路径的资源，先强制清空 `opts.File` 和 `opts.Remote`，再调用 `Build` 并丢弃清理函数。它仍会使用 `Writer`、脱敏、采样等选项，但绝不会创建文件或发起远程投递。
- Writer 组合规则：
  - `File` 有效且 `opts.Writer == nil`：writer 直接是轮转 writer（不再同时写 stdout）；
  - `File` 有效且 `opts.Writer != nil`：`io.MultiWriter(opts.Writer, rotating)`；
  - `Remote` 有效：无论前面是什么，都包成 `io.MultiWriter(writer, remote)`，输出同时写到主/文件 writer 与远程队列。

### LevelVar 与级别热更新

`ParseLevel` 将字符串映射为 `slog.Level`：`debug`、`warn`/`warning`、`error`、`fatal`（映射到 `kratoslog.LevelFatal`，即 `LevelError+4`），其他回退 `LevelInfo`。`SetLevel` 对 nil `levelVar` 是空操作，否则设置解析后的级别。`slog.LevelVar` 并发安全，可在运行期由配置监听器调用。

### 采样算法

`Build` 仅在 `SampleRatio > 0 && SampleRatio < 1` 时用 `newSampleHandler` 包装底层 handler；采样器构造函数自身也会将区间外比例归一化为 `1`。

- `Enabled` 直接透传底层 handler，因此级别过滤先于采样。
- 仅处理 `record.Level < slog.LevelWarn` 的记录（debug/info）；warn 及以上不采样，全部放行。
- 使用共享的浮点累加器：每次接收一条低级别记录，`acc += ratio`；当 `acc >= 1-1e-12` 时重置为 `max(0, acc-1)` 并保留该条，否则丢弃。这是确定性、均匀分布的累加采样而非随机采样；例如比例 0.3、连续 10 条 info 恰好保留 3 条。
- 容差 `1e-12` 用于避免浮点误差导致长期漏采；保留后减去 1 保持整数配对。
- `WithAttrs` 与 `WithGroup` 派生新 handler 时共享同一个 `*sampleState`，所有派生 logger 共用计数；状态由互斥锁保护，并发下命中的总条数仍等于 `total*ratio` 的整数部分（在足够多条后）。
- 采样在共享状态上按调用顺序串行判定，极端并发下不影响正确性，但状态锁是单一热点。

### 脱敏

#### 精确/后缀键匹配

内置敏感键为：`password`、`passwd`、`token`、`secret`、`authorization`、`cookie`、`api_key`、`apikey`（均为小写）。`RedactKeys` 追加时先去首尾空白、转小写并跳过空串。

匹配规则（`redactAttr` 生成的 `ReplaceAttr`）：

1. 将属性键归一化：去空白、小写、`-` 与 `.` 替换为 `_`；
2. 生成 snake_case 形式：在大写字母前插入下划线（如 `accessToken` → `access_token`），再归一化；
3. 若归一化键等于敏感键，或以 `_<敏感键>` 结尾，则命中；snake 形式若与原归一化形式不同也做同样的等值/后缀判断；
4. 命中后无论值类型，都替换为字符串 `[REDACTED]`。

因此 `access_token`、`accessToken`、`x-api-key` 会脱敏，而 `token_count` 不会被误判为 token 键。

#### RedactString 与属性值扫描

`RedactString` 是导出的字符串级脱敏函数，使用两个忽略大小写的正则：

- `sensitiveValuePattern`：匹配 `password`、`passwd`、`token`、`secret`、`authorization`、`cookie`、`set-cookie`、`api_key`/`api-key`/`apikey` 后跟 `=` 或 `:` 的值；支持引号值、`Bearer ...`、`Basic ...` 以及以分号分隔的多值（如 Cookie）。键边界使用单词边界，避免 `token_count` 被匹配。
- `quotedSensitivePattern`：匹配 JSON 形式的带引号键（如 `"accessToken":"..."`），保留引号键与冒号，将值替换为 `[REDACTED]`。

在 `ReplaceAttr` 中：

- 键命中敏感键：直接整体替换；
- 字符串属性值：调用 `RedactString`，若发生变化则替换为脱敏后的字符串；
- `KindAny` 属性：先 `fmt.Sprint` 转字符串，若脱敏后有变化则改为字符串属性（会改变原类型，但保留安全输出）；
- 其他类型属性不扫描。

`SlowThreshold` 的请求参数脱敏独立于 `Options.Redact`，始终执行 `RedactString`。

## 使用示例

```go
log, levelVar, cleanup := logger.Build(logger.Options{
    Level:         "info",
    Format:        "json",
    Writer:        os.Stdout,
    Redact:        true,
    RedactKeys:    []string{"x-custom-secret"},
    SampleRatio:   0.1,
    File:          &logger.FileOptions{Path: "/var/log/app.log", MaxSizeMB: 100, MaxBackups: 5, MaxAgeDays: 14, Compress: true},
    Remote:        &logger.RemoteOptions{Endpoint: "logs.example.com/ingest", Insecure: false, Headers: map[string]string{"X-Token": "t"}, Timeout: 2 * time.Second},
})
defer cleanup()

// 运行期调整级别
logger.SetLevel(levelVar, "debug")

// 中间件
mw := logger.SlowThreshold(log, 500*time.Millisecond)

// 字符串脱敏
safe := logger.RedactString(`{"access_token":"abc","name":"x"}`)
```

仅需一个不涉及文件/远程资源的 logger 时：

```go
log := logger.New(logger.Options{Level: "debug", Writer: io.Discard})
log, closeFn := logger.NewWithCleanup(logger.Options{
    Writer: os.Stdout,
    File:   &logger.FileOptions{Path: "app.log"},
})
defer closeFn()
```

## 行为、错误、并发、生命周期与安全语义

### slog / Kratos 集成与 context 属性

- 使用 `kratoslog.NewHandler`，传入 `WithLevel(levelVar)`、`WithFormat`、`WithAddSource`、`WithWriter`、`WithExtractor(tracing.TraceAttrs)`。每次带 context 的日志调用都会从 OTel SpanContext 提取 `trace_id` 与 `span_id` 并附加；无有效 span 时值为空字符串。
- `Redact` 启用时通过 `WithReplaceAttr` 安装脱敏器。
- 返回标准 `*slog.Logger`，可直接传给 Kratos `kratos.Logger(log)`、`log.SetDefault`、各中间件（recovery 等）及业务代码。
- 与 `internal/pkg/consts` 的 context 值配合：`SlowThreshold` 读取请求级 `request_id` 与 `user_id`，即使在 `consts.WithContext` 容器内由内层中间件写入，也能被外层慢日志读取。

### SlowThreshold 中间件

签名 `func(logger *slog.Logger, threshold time.Duration) middleware.Middleware`：

- login nil 时回退 `slog.Default()`。
- 记录开始时间；若 `transport.FromServerContext(ctx)` 存在，提取 transport `kind`（字符串形式）与 `operation`；不存在时两者为空串。
- 调用下游 `handler(ctx, req)`，保留 `reply` 与 `err` 原样返回。
- 初始 `code` 为 `status.FromGRPCCode(codes.OK)` 的 HTTP 状态码（200）；若 `errors.FromError(err)` 返回非 nil，则取 `se.Code` 与 `se.Reason`。
- 输出级别：有错误 → `ERROR`；否则若 `threshold > 0 && latency >= threshold` → `WARN`；否则 `INFO`。
- 固定属性：`kind="server"`、`component=<transport kind>`、`operation`、`args`、`code`、`reason`、`latency`（秒，float64）。超阈值时追加 `slow=true`；`request_id`/`user_id` 非空时追加；有错误时追加 `error`（`slog.Any`）。
- `args` 取值优先级：实现 `Redacter` 接口则用 `Redact()`；否则实现 `fmt.Stringer` 则用 `String()`；否则 `fmt.Sprintf("%+v", req)`；最终总是经过 `RedactString`，因此未开启 `Options.Redact` 时请求参数中的明显敏感片段也会被遮蔽。
- 通过 `logger.LogAttrs(ctx, ...)` 输出，保留 context 中的 trace 属性和结构化字段；消息固定为 `"server request"`。

### 文件轮转

- 使用 `gopkg.in/natefinch/lumberjack.v2`，`newRotatingWriter` 仅做参数归一化，返回 `*lumberjack.Logger`。
- 轮转在写入时按大小触发；备份压缩/清理由 lumberjack 完成，`Close` 关闭当前文件。
- `MaxBackups` 或 `MaxAgeDays` 为 `0` 时 lumberjack 保留全部历史备份，生产环境应显式设置上限以防磁盘无限增长。
- 文件轮转路径不额外启动 goroutine；启用 `Remote` 时由 `newRemoteWriter` 启动单个后台发送 goroutine。lumberjack 内部加锁保护写入，`Close` 通过清理函数触发。

### 远程 HTTP JSON Lines 投递

- 地址与超时归一化见选项表；`newRemoteWriter` 启动单个后台 goroutine `run` 顺序消费队列。
- 队列：`chan []byte` 容量 1024，存放去掉首尾空白的单行副本。
- `Write(p)`：
  - 空白行直接忽略并返回 `len(p), nil`；
  - 持读锁检查 `closed`，已关闭时静默丢弃并返回 `len(p), nil`；
  - `pending` 原子计数加一，非阻塞尝试入队；队列满时立即丢弃并回退 `pending`，绝不阻塞业务日志调用；
  - 总是返回 `len(p), nil`，不向日志调用方暴露投递错误。
- 发送：每次从队列取一行，追加 `\n`，以 `POST` 发送，`Content-Type: application/x-ndjson`，再逐个设置 `Headers`（可覆盖 Content-Type）。使用绑定内部可取消 context 的请求；响应体先 `io.Copy(io.Discard, resp.Body)` 再 `Close`。仅 `2xx`（200-299）视为成功；非 2xx 视为失败。响应体关闭错误在 2xx 时作为发送结果返回。
- 失败与统计语义：
  - 当前实现**没有重试或退避**，每条日志只尝试一次；
  - 非 2xx 或传输错误（非关闭取消导致）使该行记为未发送：`finishLine(false)` 将 `pending` 减一、`unsent` 加一，随后继续处理下一行；
  - 发送成功 `finishLine(true)` 仅减少 `pending`；
  - 因关闭超时触发取消后，`run` 观察到 `ctx.Err() != nil`，调用 `countUnsent` 将剩余 `pending`（含在途与排队行）一次性转入 `unsent` 并退出；
  - 统计更新由 `statsMu` 与 `finalized` 标志保护，一旦 `finalizeUnsent` 冻结统计，后续迟到的 `finishLine`/`countUnsent` 变为空操作，避免重复计数。
- `Close` 生命周期：
  - 使用 `sync.Once`，幂等，重复调用立即返回 `nil`；
  - 持写锁设置 `closed` 并关闭队列 channel；
  - 等待后台 goroutine 排空，最长 `remoteCloseTimeout`（默认 `2s`）；
  - 超时后 `cancel()` 在途请求，并最多再等待 `remoteCancelWait`（默认 `500ms`）让 goroutine 退出；这两个变量为包内可测试覆盖的时长；
  - 随后无条件 `cancel()`、`client.CloseIdleConnections()`、`finalizeUnsent()`（标记 finalized 并将所有剩余 `pending` 计入 `unsent`）；
  - 若未完成排空或 `unsent > 0`，通过全局 `slog.Warn` 输出 `"logger: remote writer closed with unsent log lines"`，附带 `unsent` 与 `drained`；
  - 始终返回 `nil`。
- 关闭后延迟日志：`Write` 检查 `closed` 后返回成功但不入队；若后台 goroutine 在取消后仍有在途响应完成，`finishLine` 因 `finalized` 不会改动统计。
- 并发与限制：`mu` 读写锁保护关闭与写入竞争；`pending`/`unsent` 原子计数；单 goroutine 串行发送意味着高吞吐时队列容易满而丢日志；无本地磁盘缓冲、无批量合并、无重试、无背压、无 TLS 自定义配置（使用默认 `http.Client` 传输）；`Headers` 可能通过配置携带凭据，需由 `configx` 环境变量注入且不要提交真实值；脱敏由 handler 在进入 writer 前完成，本地与远程输出共享同一份脱敏结果。

## 项目集成

- `cmd/kratos-wsx-layout/main.go`：根据 `conf.Bootstrap.Log` 组装 `logger.Options`，`Writer` 固定 `os.Stdout`；仅当 `file.Path != ""` 构造 `FileOptions`，仅当 `remote.Enabled && remote.Endpoint != ""` 构造 `RemoteOptions`；调用 `logger.Build` 并 `defer closeLogger()`。随后 `With` 注入 `service.id`、`service.name`、`service.version`、`service.env`，调用 Kratos `log.SetDefault(loggerInstance)`。通过 `c.Watch("log.level", ...)` 在配置变更时调用 `logger.SetLevel(levelVar, level)` 并记录 `"log level reloaded"`。
- `internal/server/middleware.go`：在中间件链中位于 metrics 之后、Request-ID 之前安装 `applogger.SlowThreshold(logger, bc.GetLog().GetSlowThreshold().AsDuration())`；此时 Request-ID 尚未由 `security.RequestIDMiddleware` 写入，但请求级 ID 可能由内层 context carrier 写入并可在日志时读取。`recovery.Recovery` 使用同一 logger。
- 日志默认配置见 `configs/config.yaml` 的 `log` 段（默认 text、`redact: true`、`sample_ratio: 0`、`slow_threshold: 0.5s`、文件路径为空、远程默认关闭），生产覆盖 `configs/config.prod.yaml` 改为 JSON。
- `internal/pkg/pool`、`internal/job`、`internal/pkg/mq`、`internal/server/http.go` panic 恢复等均接收并复用共享 `*slog.Logger`。

## 注意事项与限制

- `New` 会静默忽略 `File` 与 `Remote`，需要持久化或远程日志时必须使用 `Build` 或 `NewWithCleanup` 并负责调用清理函数；`defer closeLogger()` 应覆盖进程退出路径。
- 清理过程中各关闭错误被忽略，`Close` 不可重开 writer；`sync.Once` 保证只清理一次。
- `fatal` 仅映射为高于 error 的日志级别，不会导致进程退出；退出行为需由调用方决定。
- 采样是确定性累加而非概率独立采样，比例在工作负载有序/突发时可能产生固定模式；但每条 warn 及以上始终保留。
- `Redact` 默认关闭；正则脱敏只覆盖已知键名与常见 `key=value`/JSON 形式，无法识别任意自由文本中的秘密；`KindAny` 脱敏后类型退化为字符串。
- `MaxBackups`/`MaxAgeDays` 的 `0` 语义是无限制保留，需在配置中设置正数。
- 远程投递队列满即丢弃且无重试，`Close` 等待有界（`2s + 500ms` 默认）；高负载下可能丢失日志，只能通过关闭警告中的 `unsent` 计数感知。
- `RemoteOptions.Headers` 会原样写入请求头，切勿在配置文件中提交真实凭据。
- 远程 endpoint 无协议时由 `Insecure` 决定 `http`/`https`；`Headers` 的自定义可能覆盖 `Content-Type: application/x-ndjson`，服务端需支持相应格式。
- 每个 `Build` 创建一个独立的 `LevelVar` 与采样状态；多个 logger 实例不共享配置，派生 logger（`With`/`WithGroup`）才共享采样计数。
- 测试覆盖：`logger_test.go` 覆盖级别/格式/默认值；`logger_extra_test.go` 覆盖脱敏、采样、动态级别、文件+远程 sink、慢中间件与 context 属性；`extra2_test.go` 覆盖远程默认值、队列满丢弃、非 2xx/传输失败/成功统计、关闭超时与有界取消等待、重复关闭；`reliability_test.go` 覆盖采样比例精度、派生 handler 共享状态、并发采样、`New` 不泄漏资源、清理幂等。
