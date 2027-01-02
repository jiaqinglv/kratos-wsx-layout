# 内部包使用说明

`internal/pkg` 和 `internal/job` 包含服务使用的可复用基础设施。每个包都与
Todo 示例独立，可按需在 `cmd`、`server`、`service`、`biz` 或 `data` 中使用。

本文保留各模块的快速概览；每个模块的完整 API、配置、行为保证、错误语义、
示例与限制请查看对应的详细文档：

| 分类 | 模块详细文档 |
|---|---|
| 错误与上下文 | [errs](packages/errs.md) · [response](packages/response.md) · [redirect](packages/redirect.md) · [consts](packages/consts.md) |
| 日志与可观测性 | [logger](packages/logger.md) · [tracing](packages/tracing.md) · [metrics](packages/metrics.md) · [health](packages/health.md) |
| 运行时基础设施 | [configx](packages/configx.md) · [idgen](packages/idgen.md) · [timeutil](packages/timeutil.md) · [pool](packages/pool.md) · [job](packages/job.md) |
| 认证与安全 | [auth](packages/auth.md) · [security](packages/security.md) · [i18n](packages/i18n.md) |
| 客户端与集成 | [client](packages/client.md) · [registry](packages/registry.md) · [response](packages/response.md) |
| 治理与并发 | [ratelimit](packages/ratelimit.md) · [breaker](packages/breaker.md) · [idempotency](packages/idempotency.md) · [cache](packages/cache.md) · [lock](packages/lock.md) · [mq](packages/mq.md) |
| 数据处理与工具 | [crypto](packages/crypto.md) · [verify](packages/verify.md) · [mail](packages/mail.md) · [storage](packages/storage.md) · [file](packages/file.md) · [random](packages/random.md) |
| 数据库封装 | [database（公共包/Ent/Redis）](packages/database.md) · [时序数据库（TDengine/IoTDB/InfluxDB）](packages/database-timeseries.md) |

## `internal/pkg/errs`

基于 Kratos 状态错误封装的统一应用错误。包装后的错误保留 HTTP/gRPC 状态码、
机器可读原因、消息和元数据，因此 Kratos 传输层无需额外转换即可序列化。

### 构造函数

根据希望返回的 HTTP 状态码选择对应构造函数：

| 函数 | HTTP 状态码 |
|---|---:|
| `errs.BadRequest(reason, message)` | 400 |
| `errs.Unauthorized(reason, message)` | 401 |
| `errs.Forbidden(reason, message)` | 403 |
| `errs.NotFound(reason, message)` | 404 |
| `errs.Conflict(reason, message)` | 409 |
| `errs.TooManyRequests(reason, message)` | 429 |
| `errs.InternalServer(reason, message)` | 500 |
| `errs.ServiceUnavailable(reason, message)` | 503 |
| `errs.GatewayTimeout(reason, message)` | 504 |
| `errs.New(code, reason, message)` | 自定义状态码 |
| `errs.Newf(code, reason, format, args...)` | 自定义状态码，格式化消息 |

在 `biz` 中使用 API 错误原因枚举声明领域错误：

```go
var (
	ErrTodoNotFound        = errs.NotFound(v1.ErrorReason_TODO_NOT_FOUND.String(), "todo not found")
	ErrTodoInvalidArgument = errs.BadRequest(v1.ErrorReason_TODO_INVALID_ARGUMENT.String(), "invalid todo argument")
)
```

### 包装原始错误

`Wrap` 和 `Wrapf` 保留已有 Kratos 错误的状态码，并附加原始 cause。原始 cause
仍可通过 `errors.Is`/`errors.As` 和日志查看，但不会暴露在客户端消息中。
非 Kratos 的 cause 默认映射为内部错误。

```go
todo, err := uc.repo.FindByID(ctx, id)
if err != nil {
	return nil, errs.Wrapf(err, "TODO_READ_FAILED", "read todo %s", id)
}
```

可在已有的 `*errs.Error` 上使用 `WithCause` 和 `WithMetadata`。
`WithMetadata` 会将传入的键合并到已有元数据中，因此链式调用不会丢弃之前的值：

```go
err := errs.ServiceUnavailable("DEPENDENCY_UNAVAILABLE", "service temporarily unavailable").
	WithCause(dbErr).
	WithMetadata(map[string]string{"retry_after": "5"})
```

### 归一化中间件

`errs.Normalize(err)` 将任意错误转换为 `*errs.Error`。应用错误、Kratos 错误和
gRPC status 错误保留状态与 Reason；gRPC 状态映射到 `>=500` 时隐藏原始 message
文本，原始 `*Error` 仍保留 gRPC code 以便同进程错误识别。未知错误（例如原始
数据库错误）转换为 `500`，原因为 `INTERNAL_ERROR`，消息为
`internal server error`，并在日志中保留原始 cause。状态码 `<= 0` 的错误统一
归一化为 `500`；`Error` 在 nil 或零值接收者上调用 `Code`/`Reason`/`Message`
也保持安全。

在传输层中间件链中注册 `errs.Server()`，避免意外错误泄露给客户端：

```go
http.Middleware(
	recovery.Recovery(recovery.WithLogger(logger)),
	logging.Server(logger),
	errs.Server(),
	validate.Validator(...),
)
```

### 检查错误

```go
if errors.Is(err, biz.ErrTodoNotFound) {
	// 处理未找到
}

var appErr *errs.Error
if errors.As(err, &appErr) {
	logger.Error("request failed",
		slog.Int("code", appErr.Code()),
		slog.String("reason", appErr.Reason()),
	)
}
```

`Error` 还实现了 `GRPCStatus()`，因此 gRPC 客户端会收到匹配的状态码，以及
携带原因和元数据的 `errdetails.ErrorInfo`。

## `internal/pkg/logger`

根据 `log` 配置段构建共享 `*slog.Logger`。该 Logger 使用 Kratos 日志选项，
并在每条日志上自动附加 Trace 属性（`tracing.TraceAttrs`）和 Kratos 上下文
属性。

### 配置项

| 字段 | 含义 | 默认值 |
|---|---|---|
| `Level` | `debug`、`info`、`warn`、`error`、`fatal` | `info` |
| `Format` | `text` 或 `json` | `text` |
| `AddSource` | 记录调用方文件和行号 | `false` |
| `Writer` | 输出目标 | `os.Stdout` |
| `Redact` / `RedactKeys` | 敏感字段脱敏与追加字段名 | `false` / 内置常见敏感键 |
| `SampleRatio` | 低于 `warn` 级别日志的采样比例；不在 `(0,1)` 内不采样 | `0` |
| `SlowThreshold` | 慢请求告警阈值（`logger.SlowThreshold` 中间件使用） | `0` |
| `File` | 文件输出与 lumberjack 轮转（`Path`、`MaxSizeMB`、`MaxBackups`、`MaxAgeDays`、`Compress`） | 未启用 |
| `Remote` | HTTP JSON Lines 远程投递（`Endpoint`、`Insecure`、`Headers`、`Timeout`） | 未启用 |

`Build(opts)` 返回 `*slog.Logger`、可动态调整的 `*slog.LevelVar` 与幂等的
资源释放函数，用于关闭文件轮转与远程投递；`NewWithCleanup(opts)` 是不需要
级别变量的便捷形式。`New(opts)` 为了不泄漏资源会忽略 `File`/`Remote` 配置，
需要这两项能力时必须使用 `Build` 或 `NewWithCleanup`。`SampleRatio` 按比例
对低于 `warn` 的日志做采样（例如 `0.3` 约保留三成），派生 Handler 共享同一
并发安全计数状态。

### 创建与使用 Logger

```go
logConf := bc.GetLog()
logOpts := applogger.Options{
	Level:         logConf.GetLevel(),
	Format:        logConf.GetFormat(),
	AddSource:     logConf.GetAddSource(),
	Writer:        os.Stdout,
	Redact:        logConf.GetRedact(),
	RedactKeys:    logConf.GetRedactKeys(),
	SampleRatio:   logConf.GetSampleRatio(),
	SlowThreshold: logConf.GetSlowThreshold().AsDuration(),
}
if f := logConf.GetFile(); f != nil && f.GetPath() != "" {
	logOpts.File = &applogger.FileOptions{Path: f.GetPath(), MaxSizeMB: int(f.GetMaxSizeMb()), MaxBackups: int(f.GetMaxBackups()), MaxAgeDays: int(f.GetMaxAgeDays()), Compress: f.GetCompress()}
}
logger, levelVar, closeLogger := applogger.Build(logOpts)
defer closeLogger()
logger = logger.With(
	slog.String("service.name", Name),
	slog.String("service.version", Version),
	slog.String("service.env", appEnv),
)
log.SetDefault(logger)
```

`Build` 返回可动态调整的 `*slog.LevelVar`：`main.go` 通过 Kratos Watch 监听
`log.level` 并调用 `applogger.SetLevel(levelVar, level)` 实现级别热加载。
`applogger.New` 保留旧签名，先清空 `File`/`Remote` 再调用 `Build`，不会创建需
释放的资源；需要轮转/远程投递时应使用 `Build` 或 `NewWithCleanup`。远程投递
只在 HTTP 2xx 时视为成功，失败计入未发送数量；`Close` 有界取消等待并保持幂等。
队列满时丢弃写入；采样计数在 `WithAttrs` / `WithGroup` 派生的 Handler 间共享；
脱敏按字段名精确/词边界匹配，不会误伤 `token_count` 这类普通字段。

使用结构化属性和上下文感知日志：

```go
logger.Info("server starting", slog.String("addr", addr))
logger.ErrorContext(ctx, "save failed", slog.Any("error", err))

// 为所有下游日志附加请求作用域字段：
ctx = kratoslog.ContextWithAttrs(ctx, slog.String("todo_id", id))
logger.InfoContext(ctx, "todo fetched")
```

HTTP 与 gRPC 一元 RPC 注册 `recovery`（最先）→ `requestContext` → 一元超时 →
`tracing` → `metrics` → `logger.SlowThreshold`（慢请求升级为 `warn` 并带
`slow=true`）→ Request-ID → metadata → 限流 → 鉴权 → 幂等 → `errs.Server()` →
`validate.Validator` 中间件。gRPC 流式 RPC 复用同一治理链（跳过不适用于长连接
的超时与幂等），在握手阶段执行 `auth.StreamServer` 认证，并在每条
`RecvMsg`/`SendMsg` 上执行 `protovalidate` 校验。HTTP filter 层负责初始化
请求上下文并在路由与参数绑定之外提供 panic 恢复与统一错误信封，避免绑定失败
绕过统一错误输出。`logger.RedactString` 也可单独用于业务字符串脱敏。

## `internal/pkg/pool`

基于 `ants` 的有界 goroutine 池，支持 panic 日志、上下文感知提交和优雅关闭。
后台工作应使用该线程池限制并发，而不是无限创建 goroutine。

### 配置项

| 字段 | 含义 | 默认值 |
|---|---|---|
| `Size` | 最大并发 worker 数：正数为容量上限，0 使用默认 `4 * GOMAXPROCS`，`-1` 表示不限制 | 0 时为 `4 * GOMAXPROCS` |
| `PreAlloc` | 启动时预分配 worker；`Size=-1` 时 ants 会返回错误 | `false` |
| `Nonblocking` | 池满时立即返回过载错误，而不是阻塞 | `false` |
| `MaxBlockingTasks` | 限制在 `Submit` 中阻塞的调用方数量 | `0`（不限制） |
| `Expiry` | 空闲 worker 的过期时间 | ants 默认值 |
| `Logger` | 记录恢复的 panic | `slog.Default()` |

### 提交任务

```go
p, cleanup, err := newTaskPool(bc.GetPool(), logger)
if err != nil {
	return err
}
defer cleanup()

// 即发即忘任务。
if err := p.Submit(func() {
	processItem(item)
}); err != nil {
	logger.Warn("submit failed", slog.Any("error", err))
}

// 上下文感知任务：已取消的上下文会被拒绝或跳过。
if err := p.SubmitContext(ctx, func(ctx context.Context) {
	if err := processItemContext(ctx, item); err != nil {
		logger.ErrorContext(ctx, "process failed", slog.Any("error", err))
	}
}); err != nil {
	logger.Warn("submit failed", slog.Any("error", err))
}

// 需要等待结果与错误的场景（例如定时任务）使用阻塞式 Run。
if err := p.Run(ctx, func(ctx context.Context) error {
	return processItemContext(ctx, item)
}); err != nil {
	logger.ErrorContext(ctx, "run failed", slog.Any("error", err))
}
```

任务中发生的 panic 会被线程池恢复并记录堆栈，worker 仍可继续复用。`Run` 与
`SubmitContext` 的容量等待响应上下文取消，不会因池饱和泄漏等待 goroutine；
也可通过 `Running()`、`Waiting()`、`Cap()`、`IsClosed()` 查看池状态，使用
`Tune(size)` 调整容量，并使用 `ReleaseTimeout`（推荐）或 `Release` 关闭。
线程池在 `cmd/kratos-wsx-layout/providers.go` 中创建，并通过 Wire 清理函数释放。

## `internal/pkg/configx`

根据运行环境选择配置文件，默认支持 `dev`、`test` 和 `prod`，也可通过
`configx.Options{DefaultEnv, SupportedEnvs}` 扩展。

### 配置布局

```text
configs/
  config.yaml             共享默认配置
  config.dev.yaml         开发环境覆盖
  config.test.yaml        测试环境覆盖
  config.prod.yaml        生产环境覆盖
```

当 `-conf` 指向目录时，先加载 `config.yaml`，再在其上合并
`config.<env>.yaml`。当 `-conf` 直接指向文件时，该文件会被视为完整配置直接
使用。

### 加载配置

```go
appEnv, err := configx.NormalizeEnv(flagEnv) // "" -> "dev"；校验名称
if err != nil {
	panic(err)
}
sources, err := configx.Sources(flagconf, appEnv)
if err != nil {
	panic(err)
}
sources = configx.WithEnvPriority(sources, "KRATOS")

c := config.New(
	config.WithSource(sources...),
	config.WithResolver(configx.Resolver),
)
defer c.Close()
if err := c.Load(); err != nil {
	panic(err)
}
var bc conf.Bootstrap
if err := c.Scan(&bc); err != nil {
	panic(err)
}
if err := conf.Validate(&bc); err != nil {
	panic(err)
}
```

环境选择优先级为 `-env`，其次是 `APP_ENV`，最后默认 `dev`：

```bash
go run ./cmd/kratos-wsx-layout -conf ./configs -env test
APP_ENV=prod go run ./cmd/kratos-wsx-layout -conf ./configs
```

`configx.Resolver` 解析 `${KEY:default}` 占位符，优先级为“配置键 → 进程环境
变量 → 默认值”；缺失且没有默认值时会返回错误，不再静默替换为空串。
`$${...}` 转义为字面量 `${...}`，不会继续展开。整段值为单个占位符时，配置键
引用保留原始类型；环境变量覆盖值仅在默认值显式呈现 bool/int/float/引号字符串
时按该类型转换，普通字符串（包括 `00123` 这类数字样式）保持字符串，避免意外
强转。配置键引用会反复解析直到稳定，因此引用链不依赖 map 遍历顺序；自引用、
循环引用或残留未解析占位符会返回错误。转义状态保存在配置 map 内部，热更新
反复解析保持幂等且不在进程级累积。`configx.WithEnvPriority(sources, "KRATOS")`
使 `KRATOS_*` 环境变量在本地文件与远端 source 之后生效并在 Watch 重载时继续
保持最高优先级；`configx.EnvSource` 要求 `KRATOS_` 边界、识别多词字段名
（如 `LOG_ADD_SOURCE`、`SECURITY_TRUSTED_PROXIES`）并支持 JSON 数组/对象值。
`configx.SourcesWithOptions` 支持自定义环境集合与额外配置源（例如远端配置中心
source 追加在本地文件之后加载）。非法环境名称、缺失的基础/覆盖文件以及
`conf.Validate` 校验失败都会快速失败并返回明确错误。`main.go` 通过 Kratos
Watch 监听 `log.level` 实现日志级别热更新。

## `internal/pkg/idgen`

标识符生成器：时间有序的 UUIDv7 值以及分布式雪花 ID。

### UUIDv7

```go
id := idgen.NewUUID()          // uuid.UUID
str := idgen.NewUUIDString()   // string
```

### 雪花 ID

```go
gen, err := idgen.NewSnowflake(idgen.SnowflakeOptions{
	Node:        1,               // 唯一 worker id，范围 [0, 1023]
	EpochMillis: 1700000000000,   // 可选自定义纪元；0 使用库默认值
})
if err != nil {
	return err
}

id, err := gen.NextIDWithError() // 需要区分错误时使用：0 值仅表示失败
id := gen.NextID()              // 失败时返回 0；合法 ID 恒大于 0
text := gen.NextIDString()      // 失败时返回 "0"
```

雪花生成器使用包内并发安全状态机，不再改写全局 Snowflake 纪元；`Node` 必须
在 `[0, 1023]`，自定义纪元必须不晚于当前时间且位宽合法。时钟回拨超过 5 秒或
时间戳越界时 `NextIDWithError` 返回 `ErrClockRollback`/`ErrTimestampOutOfRange`，
`NextID` 返回 0 且合法 ID 永不为 0；短暂回拨/序号耗尽的等待不持有互斥锁，避免
阻塞其他调用。UUID 也提供返回 error 的变体；熵源失败时 `NewUUIDString` 返回
空字符串，锁等敏感路径需通过错误变体拒绝空 token。服务在 `Data` 层持有唯一的
长期生成器，通过 `data.snowflake.node` 和 `data.snowflake.epoch_millis` 初始
化；每个运行实例必须使用不同的 node id。

## `internal/pkg/timeutil`

常用时间处理辅助：`Parse`/`ParseInLocation` 解析 RFC3339 与日期时间格式，
`FormatDate` 等格式化函数，`StartOfDay`/`EndOfDay`、`StartOfWeek`/`EndOfWeek`、
`StartOfMonth`/`EndOfMonth`、`IsSameDay` 自然边界计算，Unix 秒/毫秒互转与
`LoadLocation`/`InLocation` 时区转换。不带时区的解析默认按 UTC（或显式传入的
Location），避免依赖进程本地时区；无时区时间通过 `WithoutZone`/`NewWithoutZone`/
`ParseWithoutZone` 以 UTC Location 作为规范表示（`IsWithoutZone` 可判断）。
完整 API、错误与示例见 [timeutil 详细文档](packages/timeutil.md)。

## `internal/pkg/random`

基于 `crypto/rand` 的安全随机生成：`String`/`StringWithCharset`/`Digits` 生成
指定 rune 长度的随机字符或数字串，`Bytes` 生成指定长度原始字节，
`IntN`/`IntRange` 生成无模偏差的随机整数。所有长度必须为正且不超过
`MaxLength`（1 MiB），随机源失败返回错误而不降级；字符集支持 Unicode 与自定义。
完整 API、错误与示例见 [random 详细文档](packages/random.md)。

## `internal/pkg/tracing`

创建 OpenTelemetry `TracerProvider`，通过 OTLP gRPC 导出 Span。Jaeger
（v1.35+）可直接接收 OTLP，因此切换到其他 OTLP 后端只需修改配置。

### 配置项

| 字段 | 含义 | 默认值 |
|---|---|---|
| `ServiceName` | `service.name` 资源属性 | 实际使用时应提供 |
| `ServiceVersion` | 可选 `service.version` 资源属性 | 省略 |
| `Endpoint` | OTLP gRPC Collector 地址 | `localhost:4317` |
| `Insecure` | 禁用到 Collector 的 TLS | `false` |
| `SampleRatio` | `(0, 1]` 区间的采样比例 | 非正值时为 `1` |

### 装配

```go
if !c.GetEnabled() {
	return noop.NewTracerProvider(), func() {}, nil
}

tp, err := tracing.New(tracing.Options{
	ServiceName:    Name,
	ServiceVersion: Version,
	Endpoint:       c.GetEndpoint(),
	Insecure:       c.GetInsecure(),
	SampleRatio:    c.GetSampleRatio(),
})
if err != nil {
	return nil, nil, err
}
cleanup := func() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.Shutdown(ctx); err != nil {
		logger.Warn("tracer provider shutdown incomplete", slog.Any("error", err))
	}
}
return tp, cleanup, nil
```

Provider 在 `cmd/kratos-wsx-layout/providers.go` 中创建，传递给 HTTP/gRPC 服务以安装
Tracing 中间件，并由 Wire 清理函数关闭。关闭 Tracing 时使用
`noop.NewTracerProvider()`，服务和中间件保持不变。`tracing.New` 同时设置
全局 TracerProvider 与 TraceContext/Baggage propagator，供 MQ、定时任务等
使用 `otel.Tracer`/`otel.GetTextMapPropagator` 的组件自动关联链路。相关配置
键为 `tracing.enabled`、`tracing.endpoint`、`tracing.insecure` 和
`tracing.sample_ratio`。

## `internal/job`

基于 `robfig/cron/v3` 的 Cron 调度。`Scheduler` 实现 `transport.Server`，因此
Kratos 应用会随 HTTP 和 gRPC 传输一起启动和停止它。任务就是普通的
`JobFunc` 值：

```go
s, err := job.NewScheduler(job.SchedulerOptions{
	Location:            loc, // 可选；默认使用 time.Local
	Seconds:             true, // 启用首个秒字段
	Logger:              logger,
	Locker:              locker, // 可选分布式锁，避免多实例重复执行
	LockTTL:             time.Minute,
	DefaultTimeout:      30 * time.Second,
	DefaultRetries:      2,
	DefaultRetryBackoff: 100 * time.Millisecond,
	TracerProvider:      tracerProvider,
	MeterProvider:       meterProvider,
})
if err != nil {
	return err
}
if err := s.AddJobWithOptions("example-job", "* * * * * *", func(ctx context.Context) error {
	// 执行任务，或提交到 internal/pkg/pool。
	return nil
}, job.JobOptions{Timeout: 10 * time.Second, Retries: 3, LockKey: "job:example"}); err != nil {
	return err
}
err = s.Trigger(ctx, "example-job") // 手动触发，复用锁、超时与重试逻辑
```

调度必须使用 Cron 表达式。解析器会拒绝 `@every 1m`、`@daily` 等描述符语法；
未启用 `Seconds` 时使用标准五字段，启用 `Seconds` 时使用六字段。`AddJob` 对
nil 任务、空名称、重复名称、非法表达式或被拒绝的描述符返回错误；
`AddJobWithOptions` 支持单任务超时、重试与锁配置；`Names` 返回已注册任务名。

无论是否配置 `Locker`，同进程内同名任务默认互斥，重叠触发会跳过本轮；
`Trigger` 与定时调度共享互斥。配置 `Locker` 时每次尝试通过可续租租约获取锁，
退避等待期间不持有锁，任务运行超过锁 TTL 会自动续租。每次执行带
`job.run <name>` Span 和 `jobs_runs_total`/`jobs_duration_seconds` 指标；
`Timeout` 约束包含重试与退避在内的总执行时间。任务失败按退避重试并记录错误，
但不会停止调度器；panic 会由 Cron 链恢复。`Start`/`Stop` 幂等，停机时等待
正在运行的任务，超过停机超时后取消在途任务与手动 `Trigger` 的上下文并解除
`Start` 等待。需要后台并发执行时提交到有界的 `internal/pkg/pool`，但任务本身
应使用阻塞式 `pool.Run` 并返回错误，以便调度器执行重试、超时与锁管理。

`internal/job` 只包含通用调度器，不导入 `internal/biz` 等业务或存储层包；
模板的 Todo 快照示例任务（`todo-snapshot`）在组合根
`cmd/kratos-wsx-layout/jobs.go` 中通过 `registerTodoJobs` 注册，详细说明见
[job 详细文档](packages/job.md)。

消息队列消费者使用 `internal/pkg/mq`，在 `cmd/kratos-wsx-layout` 作为额外的
`transport.Server` 与 Cron 调度器一起启动和停止，共享 Kratos 应用生命周期。

## `internal/pkg/consts`

统一的 context 键常量与读写辅助函数，避免各包定义私有键导致数据丢失：

```go
ctx = consts.WithContext(ctx) // 服务端中间件链会为每个请求自动初始化
ctx = consts.WithRequestID(ctx, id)
ctx = consts.WithUserID(ctx, userID)
ctx = consts.WithTenantID(ctx, tenantID)
requestID := consts.RequestIDFromContext(ctx)
```

内置键包括 `ContextKeyRequestID`、`ContextKeyUserID`、`ContextKeyUserRoles`、
`ContextKeyTenantID`、`ContextKeyTraceID` 与 `ContextKeyClientIP`。
`security.RequestID`/`RequestIDMiddleware` 写入 `request_id`；
`security.ClientIP` 过滤器写入 `client_ip`；`auth.WithPrincipal` 写入
`user_id`、`user_roles`，并在 `Extra["tenant"]` 存在时写入 `tenant_id`；
服务端 Tracing 后的中间件从 Span 提取并写入 `trace_id`；慢请求日志自动附带
`request_id` 与 `user_id`。`consts.WithContext` 会初始化带锁的请求级可变容器，
使位于外层的慢请求日志可以在调用返回后读取内层中间件写入的最新值；容器读写
会加锁并返回切片拷贝，预置的请求级值在创建容器时补全。未初始化容器时仍按
普通不可变 context 值读写。

## `internal/pkg/auth`

JWT、Session 与 OAuth2 校验、bcrypt 密码哈希和认证中间件。

```go
manager, err := auth.NewJWTManager(auth.JWTOptions{
	Secret: []byte(os.Getenv("JWT_SECRET")),
	Issuer: "kratos-layout",
	TTL:    time.Hour,
})
token, err := manager.Generate("user-1", []string{"admin"}, nil)
principal, err := manager.Verify(ctx, token)
```

`auth.Server(auth.MiddlewareOptions{Enabled: true, Whitelist: paths, Verifier: chain})`
从 `Authorization: Bearer <token>` 提取令牌；白名单优先匹配规范 Operation 与
PathTemplate，`*` 前缀按路径段边界匹配。无 transport 上下文时默认拒绝，避免
绕过认证。gRPC 流式 RPC 使用 `auth.StreamServer` 在握手阶段执行同一认证逻辑，
避免 `grpc.Middleware` 只作用于一元 RPC 导致流式接口绕过认证。
`auth.Chain` 可组合 `JWTManager`、`SessionManager`（进程内不透明 Token）与
`OAuth2Verifier`（RFC 7662 Introspection）。OAuth2 校验禁用重定向、限制响应体
大小并按 token/过期时间短期缓存；`scope` 独立存放在 `Principal.Scopes`，使用
`HasScope` 判断，不再混入 `Roles`。认证成功后的身份通过
`auth.WithPrincipal`/`auth.PrincipalFromContext` 以防御性拷贝传递，可直接使用
`Principal.Clone`。JWT 与 OAuth2 校验会拒绝空主体；OAuth2 在缺少
`sub`/`username` 时使用 `client_id` 作为主体。密码使用
`auth.HashPassword`/`auth.VerifyPassword`（bcrypt），`HashPasswordWithCost`
可指定 cost。基础设施不可用（`auth.IsUnavailable`，例如 OAuth2 Introspection
超时）映射为 503 ServiceUnavailable 并保留 cause；普通非法 Token 返回 401 且
不向响应泄露验签/IdP 错误细节。`WithPrincipal` 会深拷贝 `Extra` 并清空父
context 中可能残留的身份键。

## `internal/pkg/security`

- `security.CORS`：HTTP 过滤器，处理预检请求并设置允许来源/方法/头；
  `AllowedOrigins` 为空时默认拒绝所有跨域请求，启用时 `*` 与
  `AllowCredentials` 同时配置会失败关闭（忽略通配符），并可通过
  `security.ValidateCORSOptions` 在启动阶段报告配置错误（禁用 CORS 时不校验）；
  配置切片在构造时复制。
- `security.RequestID`/`RequestIDMiddleware`：HTTP 与 gRPC 的 Request-ID 生成、
  透传与响应头回写；客户端传入值需满足 `[A-Za-z0-9_-]{1,64}`，非法时重新生成。
- `security.ClientIP`：将客户端 IP 写入 context 的 `client_ip`。默认仅信任
  `RemoteAddr`；配置 `security.trusted_proxies` 后由 server 使用
  `security.ClientIPWithOptions(security.ClientIPOptions{TrustedProxies: ...})`，
  合并多条 `X-Forwarded-For` 头字段并按可信代理链从右向左校验。
- `security.MetadataServer`：按前缀透传 metadata，并真正删除配置的敏感头/
  metadata 键（HTTP/gRPC 真实 carrier 通过删除底层键实现，避免空值残留）；
  匹配规则在构造时预计算，同时提供 `StripHTTPHeaders`/`StripGRPCMetadata` 供
  HTTP filter 与入口复用。

配置位于 `security.cors`、`security.request_id`、`security.metadata` 与
`security.trusted_proxies`。

## `internal/pkg/i18n`

服务端多语言与错误 Message 本地化：`Default()` 内嵌 `en`/`zh-CN` reason→message
目录，`HTTPFilter` 从 `X-Language`/`Accept-Language`、`Language` 从 gRPC
`x-language`/`accept-language` 解析并写入 context，`Errors` 在 `errs.Server()`
外层按 Code/Reason 不变、Message 本地化的方式处理错误。`X-Language` 便于 BFF/
网关显式指定语言；缺少翻译时回退默认语言与原始 Message。完整 API、目录结构、
中间件顺序与 BFF 方案见 [i18n 详细文档](packages/i18n.md)。

## `internal/pkg/client` 与 `internal/pkg/registry`

出站 HTTP/gRPC 客户端统一封装超时、幂等重试、gobreaker 熔断、trace/metadata
透传、请求日志与错误映射。

```go
httpClient := client.NewHTTP(client.Options{
	Timeout: 2 * time.Second, MaxRetries: 2,
	BreakerEnabled: true, BreakerThreshold: 5,
})
err := httpClient.DoJSON(ctx, http.MethodGet, "https://example/api", nil, &out)

// 访问采用统一响应 envelope 的服务时启用 ResponseEnvelope
envClient := client.NewHTTP(client.Options{ResponseEnvelope: true})
err = envClient.DoJSON(ctx, http.MethodGet, "https://todo/api/v1/todos/list", nil, &set)

conn, err := client.NewGRPC(ctx, client.GRPCOptions{
	Options:   opts,
	Endpoint:  "discovery:///todo",
	Discovery: discovery,
})
```

`ResponseEnvelope=true` 时，成功响应按 `{code,status,meta,data}` 解码并校验
HTTP 状态与 envelope 的 `status`/`code` 一致性；HTTP 200 但 envelope 内为
业务错误（如 429/503）同样映射为错误并参与重试/熔断。HTTP 错误会解析 envelope
中的 `reason`/`message`/metadata 并映射为 `*errs.Error`；`DoJSON` 在所有成功/
失败路径关闭响应体，envelope 解码错误规范为 `*errs.Error`。重试只针对瞬态网络/
可重试状态错误与显式允许的调用，证书/URL 等确定性错误不重试。

gRPC 客户端一元默认只对幂等操作（或携带 `Idempotency-Key`、或由
`Options.RetryPredicate` 允许）的调用重试；熔断器按 operation 隔离并位于重试
内层，使每次尝试都计入熔断，流式 RPC 同样受熔断保护（正常 `io.EOF` 与
context 错误不归一为 500，也不计为失败）。gRPC 5xx 归一化保留 503/504 语义
并隐藏内部 message；HTTP 客户端按 `method+origin+path` 有界隔离熔断器，避免
单个下游故障影响全部目标。

`internal/pkg/registry` 提供 direct、static 与 DNS（K8s Headless Service）发现：

```go
discovery, err := registry.New(registry.Options{
	Kind: "dns", DNSName: "todo.default.svc.cluster.local", DNSPort: 9000,
	RefreshInterval: 30 * time.Second, Insecure: true,
})
```

DNS 发现会校验名称与端口、将 `interval<=0` 归一为默认 `5s`，解析结果排序去重
并以 `host:port` 生成稳定实例 ID，避免解析顺序变化引发无意义的更新；`Stop`
会取消在途解析并等待后台协程退出。

## `internal/pkg/metrics` 与 `internal/pkg/health`

`metrics.New(metrics.Options{Enabled: true, Namespace: "kratos"})` 返回
`(*Exporter, func(), error)`，创建 OpenTelemetry MeterProvider + Prometheus
Exporter；通过 `Exporter.Handler` 暴露 `/metrics`，`Exporter.ServerMiddleware`
注册服务端指标中间件。`health.New` 组合多个探针：

```go
checker := health.New(health.Probe{Name: "database", Check: d.PingDatabase})
checker.Add(health.Probe{Name: "redis", Check: d.PingRedis})
http.Handle("/readyz", checker.HTTPHandler(false))
```

HTTP `/healthz` 始终返回 200，`/readyz` 并发执行依赖探针，失败返回 503；
探针默认 2s 超时且同探针并发请求共享 in-flight 检查，避免阻塞或 goroutine
累积。HTTP 与 gRPC 服务共用同一个 `health.Checker`；gRPC health 通过自定义
Health 服务实时执行探针（singleflight 合并并发、Watch 复用 250ms 缓存），
依赖故障时返回 `NOT_SERVING`；gRPC health 跳过一元业务超时。`server.pprof=true`
时还会挂载 `/debug/pprof/`。HTTP 服务关闭了 Kratos 服务级超时，
`server.http.timeout` 由中间件仅施加于一元 RPC；SSE/WebSocket 流与基础设施
端点不受该超时限制。wsx 的 `/ws` 路由经 `srv.Handle` 注册，只经过 HTTP filter
链而不经过一元中间件；wsx 以 handler-only 模式运行（`StartHandlerOnly`，不绑定
内部监听），其升级请求受 `streamLifecycleFilter` 保护（`ShutdownStreams` 后返回
503），已建立的 wsx 连接由 `WSServer.Stop`（`ws.Server.Stop`）关闭。
`main.go` 配置 15s 停机超时并在 `BeforeStop` 调用 `server.ShutdownStreams()`
取消活跃流上下文并拒绝新增长连接。

## `internal/pkg/ratelimit`、`breaker`、`idempotency`

- `ratelimit.New(qps, burst)` 是令牌桶 `Limiter`（单进程配额）；`ratelimit.Server(qps, burst)`
  包装 Kratos 限流中间件。
- `breaker.New(Options{...})` 封装 gobreaker；`IsSuccessful` 不把取消、超时与
  业务 4xx（408/429 除外）计为依赖失败；`breaker.Middleware` 按 operation
  隔离客户端熔断器，并通过有界 LRU `Group` 限制实例数量（淘汰时跳过新插入的
  closed 实例）。
- `idempotency.NewStore(ttl)` + `idempotency.Server(MiddlewareOptions{...})`
  读取 `Idempotency-Key`，对重复写请求返回首次结果；默认存储键包含传输类型、
  操作名与调用者 `user_id`/`tenant_id`，避免跨身份复用结果，可通过 `KeyFunc`
  覆盖，也可通过 `Fingerprint` 将请求体摘要绑定到键（格式分段带长度前缀，避免
  拼接碰撞）。`Required` 为 true 时缺失键返回 400。首次执行发生 panic 时会唤醒
  等待请求并移除该 key，不缓存 panic 结果。HTTP 与 gRPC 服务共享同一个 Store
  单例；进程内 Store 不跨副本共享，多副本需替换为共享存储实现。

## `internal/pkg/cache` 与 `internal/pkg/lock`

`cache.Cache[T]` 实现 cache-aside：TTL、NotFound 负缓存防穿透，并按 key
串行化加载与失效，避免失效期间返回旧值或脏写回；等待同 key 加载会响应上下文
取消，缓存读失败会降级到 loader，`OnError` 在锁外回调且不把取消/超时误报为
存储错误。Store 支持 `MemoryStore` 与 `RedisStore`；`MemoryStore` 用互斥锁
保证读取、过期判断与删除的原子性，避免并发 `Set` 的新值被过期清理误删：

```go
c := cache.New[Todo](cache.NewRedisStore(redisClient), cache.Options{
	Namespace: "todo", TTL: 5 * time.Minute, NegativeTTL: 30 * time.Second,
})
todo, err := c.GetOrLoad(ctx, id, func(ctx context.Context) (*Todo, error) { ... })
err = c.Invalidate(ctx, id)
```

`lock.MemoryLocker` 与 `lock.RedisLocker` 实现 `Locker`；同时提供可续租的
`Lease`/`LeaseLocker`，Redis 续租与释放均校验 token。token 生成失败时返回
`lock.ErrTokenGeneration`，避免空 token 导致旧租约误释放新锁。`lock.WithLock`
在锁被占用时返回 `lock.ErrNotAcquired`，执行期间自动续租（续租失败会取消传给
`fn` 的上下文），并在无任务错误时返回续租或释放错误；租约丢失返回
`lock.ErrLockLost`。

## `internal/pkg/database`

数据库与 Redis/时序库基础设施封装，由独立库 `gitea.com/ljq/db` 迁移并改造为
本模板内部包（`gorm` 未迁入，模板仍以 Ent 为唯一 ORM）：

- `database/dberr`：跨模块公共错误 sentinel（`ErrNilConfig`、`ErrNilDB`、
  `ErrNilContext`、`ErrNilPage`、`ErrInvalidPageSize`、`ErrEmptySQL`、
  `ErrPlaceholderMismatch`、`ErrUnsupportedDBType`、`ErrInvalidTimeout` 等），
  各模块重导出同一变量，`errors.Is` 身份一致。
- `database/dbutil`、`database/sqlcontract`、`database/sqlscan`：方言感知 SQL
  规范化/占位符改写与校验/顶层分页子句检测、分页 SQL 构造、连接池与超时
  换算/Ping、`*sql.Rows` 通用扫描与 JSON 解码。
- `database/ent`（包名 `entdb`）：`NewEntClient` / `NewEntClientWithDriver`、
  `ConnectConfig`、`EntClient`（`QuerySql*`、`ExecSql*`、`SelectByPage*`、
  `Transaction*`、`WithDialectTx`、`DB`/`Close`）。不内置任何驱动 blank import，
  由调用方注册驱动；ConnectConfig/DSN 为空会被拒绝；PostgreSQL 默认设备名为
  `postgres`（兼容 `pgx` 显式配置）；显式传入驱动时按实际 `drv.Dialect()` 推导
  占位符策略，`Close` 幂等且固定关闭构造时拥有的驱动。事务内可通过
  `(ec *EntClient) WithDialectTx(tx)` 复用父客户端的方言、严格占位符与查询超时。
- `database/redis`（包名 `redis`）：`RedisPool` 连接池与常用命令封装，统一依赖
  `github.com/redis/go-redis/v9`，与 `internal/pkg/cache`/`lock` 共享客户端类型。
  阻塞读命令（`XREADGROUP BLOCK` 等）需通过 ctx deadline 或 `Close` 解除阻塞，
  纯 context cancel 受 go-redis 限制可能无法立即中断底层读。
- `database/tdengine`、`database/iotdb`、`database/influxdb`：TDengine/IoTDB/
  InfluxDB 连接、查询、分页、写入与探针封装，均包含离线测试与 fake 驱动。
  InfluxDB 查询会正确关闭 gzip 下层响应体，瞬态网络错误可重试；IoTDB 的
  COUNT 零行返回 `ErrInvalidCountResult`，流式计数复用规范化参数。IoTDB 驱动
  建连/Fetch/Close 对 context 取消响应有限，需配合配置超时使用。

`internal/data` 通过 `conf.NormalizeDatabaseDriver` 规范化驱动名，使用
`entdb.NewEntClientWithDriver` 复用同一个 `*sql.DB`（避免双连接池/双 Ping），
使用 `redis.NewRedisPoolWithError` 管理 Redis 生命周期，并保留
`Data.Database()` 供 data 层执行受管原生 SQL/分页查询。`WithTx` 向回调传入
事务绑定的 `*Data`，事务内可通过 `NewTodoRepo(tx)` 将仓库操作纳入同一事务，
受管 SQL 通过 `tx.Database()` 也在同一事务中；事务内 `DB()` 返回 `nil` 以避免
原生 `*sql.DB` 静默绕过事务。`WithTx` 仅在提交成功后标记完成，提交失败会尝试
回滚；事务内创建的 ent 客户端不复制父客户端通过 `Use`/`Intercept` 注册的钩子
（如需钩子请在仓库层显式处理）。

## 数据库变更约定

模板不提供 migrations 工具或自动建表（已移除 `cmd/migrate`、迁移文件与
`auto_migrate` 配置）。数据库 schema 与数据必须由人工执行 SQL 修改；
`cmd/kratos-wsx-layout` 启动时只连接数据库并做健康探测。测试使用手工 DDL 建表。

模板默认使用 Ent；`biz.ListOptions` 使用存储无关的 `TodoFilter`/`TodoOrder`，
service 负责把 AIP 过滤/排序转译为领域树（含 id UUID 校验与规范化），data
再转换为 Ent predicate/order；默认分页与上限（`DefaultPageSize=20`、
`MaxPageSize=1000`、内部多取一条上限 `MaxListLimit=1001`）统一在 biz 定义；
为什么选 Ent、何时考虑 GORM/XORM，以及替换时如何避免双 ORM 写同一批表，见
[数据层 ORM 选型](database-orm.md)。

## `internal/pkg/mq`

统一消息模型与 Broker 抽象，内置内存 Broker 作为参考实现：

```go
broker := mq.NewMemoryBroker()
consumer := mq.NewConsumer(broker, mq.ConsumerOptions{
	Concurrency: 4, MaxRetries: 3, RetryBackoff: 200 * time.Millisecond,
	DeadLetterTopic: "todo.dead",
})
_ = consumer.Subscribe("todo.events", func(ctx context.Context, msg mq.Message) error { ... })
go consumer.Start(ctx) // 实现 transport.Server
```

消费者按 `ID`/`Key` 做进程内幂等去重，失败按退避重试，超过次数后投递死信；
handler panic 会被恢复为错误并走重试/死信流程，不会终止消费协程；去重 claim
带 token，长任务与并发消费者不会互相覆盖 claim；同一 key 的并发重复消息会
等待在途 leader 的结果，leader 成功则跳过，leader 最终失败/死信并释放 claim
后由等待者重新接管重试，避免消息被静默丢弃；`Stop` 优先响应停止信号，不再
接收缓冲区中的额外消息，但不取消在途 handler，等待其完成，超时才取消处理
上下文；`Stop` 会退订所有主题；死信发布失败会重试并告警/返回，不再静默丢弃；
死信去重键包含原主题，避免不同源主题的同 Key 消息被误判重复；发布与处理阶段
注入/提取 W3C `traceparent`。`MemoryBroker` 为每个订阅者使用有界队列，
`Publish` 不再同步阻塞在慢消费者上：队列满时返回 `mq.ErrSubscriberFull`
错误且其余订阅者仍可收到消息，主题没有任何订阅者时返回 `mq.ErrNoSubscriber`；
退订与关闭不会被阻塞。生产可替换为 NATS、MQTT 或 Kafka 适配器，保持相同
`Broker`/`Handler` 契约。

## `internal/pkg/response`

HTTP 统一响应封装：

```json
{"code":200,"status":true,"meta":{},"data":{}}
```

存在请求上下文时会自动填充 `meta.request_id` 和 `meta.trace_id`（无值时省略）：


`response.New(data)` 生成成功响应体；`response.EncodeResponse` 与
`response.EncodeError` 可直接传给 Kratos 的 `http.ResponseEncoder` /
`http.ErrorEncoder`。
`httpbody.HttpBody`（含双指针）与重定向响应会委托给 Kratos 默认编码器。
错误响应的 `code` 与 HTTP 状态码一致（`code<=0` 归一为 500），错误
`reason`/`message`/`metadata` 写入 `data` 的 `ErrorData`，`meta` 仅保留
request_id/trace_id 等请求级元数据。
配套的 `DecodeResponse`/`DecodeError` 会校验 envelope 的 `status`/`code` 与
HTTP 状态一致，并将响应体读取限制在 `MaxResponseBodySize` 以内；客户端 2xx
但 `status=false` 的响应同样返回错误，204/205/空体 2xx 视为成功，明显非 JSON
或流式响应（如 `text/event-stream`）不会被统一响应解码器读取。
统一响应仅应用于一元 HTTP 接口；SSE/WebSocket 流式接口（包括经 `srv.Handle`
注册、认证在 101 后由 wsx AUTH 帧完成的 `/ws` 路由）与基础设施端点不受影响。
`WatchTodos` 的 SSE 流返回 action 为 `snapshot` 的一页快照后结束；
`SyncTodos` 以 GET WebSocket 握手交换帧，OpenAPI 中帧负载 schema 记录在
`x-websocket` 扩展。

使用生成的 Kratos HTTP 客户端时，需配置配套解码器：

```go
kclient, err := khttp.NewClient(ctx,
	khttp.WithEndpoint(endpoint),
	khttp.WithResponseDecoder(response.DecodeResponse),
	khttp.WithErrorDecoder(response.DecodeError),
)
todoClient := v1.NewTodoServiceHTTPClient(kclient)
```

## `internal/pkg/crypto`、`verify`、`mail`、`storage`

- `crypto.EncryptWithAAD/DecryptWithAAD`：AES-256-GCM（base64url），加密密钥
  必须为 32 字节，支持附加认证数据；`Decrypt*` 为兼容历史密文会对非 32 字节
  的非空密钥回退到旧 SHA-256 派生方式，新加密仍应使用 32 字节密钥；
  `crypto.SignE`/`VerifySignatureE`（以及兼容的 `Sign`/`VerifySignature`）：
  HMAC-SHA256，拒绝空密钥。`crypto.GenerateRSAKeyPair`/`RSAEncrypt`/`RSADecrypt`
  提供 RSA-OAEP（SHA-256）非对称加密与 PEM 解析（PKCS#8/PKCS#1/PKIX，最低
  2048 位）；`crypto.MD5`/`MD5Reader` 提供 MD5 小写十六进制摘要（仅限非安全
  完整性校验场景）。完整说明见 [crypto 详细文档](packages/crypto.md)。
- `verify.New(Options{Length, TTL, MaxAttempts, Cooldown, MaxLength, MaxSubjects})`
  管理验证码：`Issue` 受独立重发冷却限制（成功校验或锁定后仍生效），随机码在
  锁外生成并按周期清理过期数据，容量按未过期的唯一 subject 统计，限制 subject
  数量与验证码长度（默认上限 10000 与 64）；`Verify` 使用常量时间比较，限制尝试
  次数并成功后失效；内部存储通过 `Store` 接口解耦。
- `mail.SMTPSender` 发送文本/HTML/多部分邮件，支持 ctx 取消、超时与显式
  `SMTPOptions`（TLS 模式、dial/TLS 配置），MIME 使用 `multipart.Writer` 生成
  不冲突的 boundary；收件人包含 `To`/`Cc`/`Bcc`（`Bcc` 不出现在 MIME 头中），
  并拒绝或清理包含 CR/LF 的头部字段以防注入；`mail.RenderHTML` 渲染模板；
  `mail.HTTPSMSSender` 通过通用 HTTP 网关发送短信，校验 endpoint 为 http/https、
  禁止重定向以防正文/鉴权头外泄，复制并校验 headers 防止注入与竞态，限制响应体
  读取大小并禁止覆盖 `Content-Type`。
- `storage.LocalStore` 实现 `ObjectStore`（Put/Get/Delete/Exists），使用临时
  文件原子写入对象与 `.meta` 元数据，拒绝路径穿越、符号链接逃逸和空 key，
  导出 `storage.ValidateKey` 与 `storage.ErrNotFound`（兼容 `os.ErrNotExist`）、
  `storage.ErrInvalidKey`、`storage.ErrKeyConflict` 与 `storage.ErrCommitted`；
  当目标路径可能属于旧布局的其他 key（例如含 `%`/`.meta` 的冲突键）时保守
  拒绝覆盖，需要显式迁移旧对象；对象提交点之后元数据写入失败返回带已提交
  语义的错误。包含 `content_type` 元数据文件，覆盖写入时若 contentType 为空
  会清理旧元数据；`%` 与 `.meta` 后缀会路径转义以避免元数据冲突，普通 key 的
  磁盘布局保持不变；升级前已存在的 `%`/`.meta` 旧对象在 Get/Exists/Delete 时
  会回退到未转义的旧路径，若同名 `*.meta` 前缀对象存在，旧裸 `.meta` 路径视为
  该对象的元数据而不启用 fallback（需手工迁移旧 `*.meta` 对象）。
- `storage.S3Store` 基于 MinIO Go SDK 实现同一 `ObjectStore`，支持静态或自定义
  凭证链、path-style、分片上传与并发配置、预签名 GET/PUT、递归 `List`、
  `Stat`、`BucketExists`/`EnsureBucket`，并将缺失对象映射为 `ErrNotFound`。
  完整 S3 配置与错误说明见 [storage 详细文档](packages/storage.md#s3-实现s3store)。

## `internal/pkg/redirect`

代码控制的 HTTP 重定向错误封装：`MovedPermanently`(301)、`Found`(302)、
`SeeOther`(303)、`TemporaryRedirect`(307)、`PermanentRedirect`(308) 与带校验的
`New`；`*redirect.Error` 同时实现 `error` 与 Kratos HTTP `Redirector`，在
handler/service 中直接返回即可输出 `Location` 与状态码，不包统一响应信封。
`errs.Server()` 与 `i18n` 翻译会保留重定向错误。完整说明见
[redirect 详细文档](packages/redirect.md)。

## `internal/pkg/file`

在 `storage.ObjectStore` 之上的文件上传下载封装：

- `Service`：`Upload` 流式上传并执行大小/Content-Type/扩展名限制、文件名清理、
  key 前缀/自定义 `KeyFunc` 或 UUIDv7 默认 key 生成，超限立即中止且不提交对象；
  另提供 `Download`、`Stat`、`Delete`、`Exists`、`PresignGet`/`PresignPut`。
- `HTTPHandler`：`Upload` 流式解析 multipart 单文件并返回统一响应信封；
  `Download` 支持 `GET`/`HEAD`、`Content-Disposition`、以及底层流支持
  `io.ReadSeeker` 时的 `Range`/条件请求；错误映射为带稳定 Reason 的 HTTP 状态码。
完整 API、配置、错误映射与示例见 [file 详细文档](packages/file.md)。
