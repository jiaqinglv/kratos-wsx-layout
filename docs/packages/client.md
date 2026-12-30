# `internal/pkg/client`

## 概述

`internal/pkg/client` 提供出站 HTTP 与 gRPC 客户端封装，集中实现：

- 单次调用超时与 context 取消；
- 幂等感知的重试与指数退避；
- 基于 `internal/pkg/breaker`（gobreaker）的按操作隔离熔断；
- trace 与 metadata 透传；
- 统一 `slog` 请求日志；
- HTTP 统一响应 envelope（`ResponseEnvelope`）的业务错误识别、重试与熔断；
- 将网络、gRPC、Kratos 与业务错误统一映射为 `*errs.Error`。

主要源文件：`client.go`（共用 `Options`、重试策略、退避、状态码映射与错误分类）、
`http.go`（`HTTPClient`、`NewHTTP`、`Do`、`DoJSON` 与 envelope 处理）、
`grpc.go`（`GRPCOptions`、`NewGRPC`、一元重试中间件、幂等 operation 判断与
错误归一化中间件）。该包不依赖 `data`、`service` 或业务模型。

## 配置

### `Options`

| 字段 | 默认值 / 行为 |
|---|---|
| `Timeout` | `0` 不加客户端超时，仅受调用方 `ctx` 约束；HTTP 对整个重试循环只设置一次总超时 |
| `MaxRetries` | `0` 不重试，总尝试次数 `MaxRetries + 1` |
| `RetryBackoff` | `<=0` 回退为 `50ms`；上限固定 `5s` |
| `BreakerEnabled` | `false` |
| `BreakerThreshold` | `<=0` 由 breaker 回退为连续失败 `5` 次 |
| `BreakerTimeout` | `<=0` 由 breaker 回退为 `30s` |
| `UserAgent` | 空串不设置；HTTP 仅在请求头 `User-Agent` 为空时写入 |
| `TracerProvider` | `nil` 使用 `noop.NewTracerProvider()` |
| `Logger` | `nil` 使用 `slog.Default()` |
| `BaseTransport` | `nil` 使用 `http.DefaultTransport`；外层始终包 `otelhttp.NewTransport` |
| `ResponseEnvelope` | `false`；为 `true` 时按统一响应 envelope 解码并映射错误 |
| `RetryNonIdempotent` | `false`；为 `true` 时所有请求都允许重试 |
| `RetryableOperations` | 空；显式声明允许重试的 operation |
| `RetryPredicate` | `nil`；非空时接管重试判断 |
| `BreakerMaxOperations` | `<=0` 由 breaker 默认上限 `1024` 控制 |

退避规则 `retryBackoffDuration(base, attempt)`：`base <= 0` 取 `50ms`；
`base >= 5s` 固定 `5s`；`attempt < 0` 按 `0`；等待 `base * 2^attempt` 且
结果上限 `5s`。`sleepBackoff` 使用 `time.Timer` 并监听 `ctx.Done()`，取消时
返回 `false`。

`configs/config.yaml` 的 `client` 段默认：`timeout: 2s`、`max_retries: 2`、
`retry_backoff: 0.1s`、`breaker_enabled: true`、`breaker_threshold: 5`、
`breaker_timeout: 30s`、`user_agent: kratos-layout`。`internal/conf/validate.go`
校验 `timeout`/`max_retries` 非负，启用熔断时 `breaker_threshold` 为正。

### `GRPCOptions`

内嵌 `Options`，增加：

| 字段 | 含义 | 默认 / 校验 |
|---|---|---|
| `Endpoint` | gRPC 目标地址，必填 | 空串返回 `errs.BadRequest("GRPC_ENDPOINT_REQUIRED", ...)` |
| `Discovery` | Kratos `registry.Discovery` | `nil` 不启用 |
| `TLSConfig` | `*tls.Config` | `nil` 不额外配置 |

`NewGRPC` 固定启用 `kratosgrpc.WithHealthCheck(true)`；`Timeout > 0` 传
`WithTimeout`；`UserAgent != ""` 追加 `grpc.WithUserAgent`；`Discovery != nil`
传 `WithDiscovery`；`TLSConfig != nil` 传 `WithTLSConfig`。

## API

### `NewHTTP(opts Options) *HTTPClient`

`BaseTransport` 为空时使用 `http.DefaultTransport`，并用
`otelhttp.NewTransport(base, otelhttp.WithTracerProvider(opts.tracer()))`
包装；创建名为 `http-client` 的 `breaker.Group`，成功判定为
`clientIsSuccessful`。返回的 `*HTTPClient` 并发安全，`Options` 应视为只读。

### `HTTPClient.Do(ctx, req) (*http.Response, error)`

成功响应状态码 `< 400`，调用方必须自行关闭 `resp.Body`。流程：

1. `ctx == nil` 时替换为 `context.Background()`；
2. `Timeout > 0` 时创建一个覆盖整个重试循环的 `context.WithTimeout`；
3. `req.Clone(ctx)`，不直接修改原请求；`UserAgent` 非空且请求未设置时写入；
4. metadata 透传：客户端 context metadata 全部 `Add` 到请求头；服务端 context
   metadata 仅透传键名前缀 `x-md-global-` 的值；
5. 仅当 `MaxRetries > 0` 且 `shouldRetryHTTP` 为真时允许重试；若允许重试且
   请求带 body，则 `io.ReadAll` 缓冲 body 并关闭原 body，失败返回
   `errs.BadRequest("HTTP_REQUEST_BODY", ...)`（带 cause），随后
   `setRequestBody` 设置 `Body`、`ContentLength`、`GetBody`；
6. 最多循环 `MaxRetries + 1` 次，每次克隆请求并按需重建 body；
7. 执行成功但状态码 `>= 400` 时：`ResponseEnvelope` 开启走
   `decodeEnvelopeError`，否则 `drainAndClose` 后 `mapHTTPStatus`；若状态码
   可重试且仍有次数则退避重试；
8. 执行错误若可重试且仍有次数则退避重试；`sleepBackoff` 被取消时返回
   `ctx.Err()`；成功返回响应，body 由调用方关闭。

注意：`MaxRetries < 0` 时 `maxAttempts <= 0`，循环不执行，最终返回
`context.DeadlineExceeded` 且不会发请求；配置校验要求非负。

### `HTTPClient.DoJSON(ctx, method, url, in, out) error`

- `in != nil` 时先 `json.Marshal`，失败返回
  `errs.BadRequest("HTTP_ENCODE_REQUEST", ...)`；请求构造失败返回
  `errs.BadRequest("HTTP_BUILD_REQUEST", ...)`；
- `in != nil` 设置 `Content-Type: application/json`，始终设置
  `Accept: application/json`；
- 调用 `Do`，错误原样返回；`defer resp.Body.Close()` 保证成功响应体关闭；
- `ResponseEnvelope` 开启时调用 `decodeEnvelopeResponse`（复用
  `response.DecodeResponse` 并做错误映射）；
- 否则 `out == nil` 时读取丢弃 body；`out != nil` 时 `json.Decoder` 解码，
  失败返回 `errs.InternalServer("HTTP_DECODE_RESPONSE", ...).WithCause(err)`。

### `NewGRPC(ctx, opts GRPCOptions) (*grpc.ClientConn, error)`

中间件按“最外层在前”装配：

- 一元链：`metadata.Client`（`WithPropagatedPrefix("x-md-")`）→ OpenTelemetry
  tracing 客户端中间件（`opts.tracer()`）→ `logging.Client(logger)` →
  `retryUnaryMiddleware(opts.Options)` → 可选 `breaker.Middleware`
  （名称前缀 `grpc-client`）→ `normalizeErrorMiddleware()`。
- 流式链：metadata 透传 → tracing → logging → 可选 `breaker.Middleware`
  （名称前缀 `grpc-client-stream`）→ `normalizeErrorMiddleware()`；
  没有重试中间件。

一元链中 retry 位于 breaker 外层，每次重试尝试单独经过熔断器，重试失败会分别
计入连续失败；熔断打开后返回 `CIRCUIT_OPEN` 且不再重试。

## 行为 / 错误 / 并发 / 安全

### 重试准入与幂等判断

HTTP 与 gRPC 统一使用 `shouldRetryOperation(opts, operation, method, idempotent)`，
优先级从高到低：

1. `RetryPredicate != nil`：直接返回 `RetryPredicate(operation)`，忽略其余规则；
2. `RetryNonIdempotent == true`：全部允许重试；
3. `RetryableOperations`：跳过空项；命中任一即允许：
   - `allowed == operation`；
   - `operation` 以 `"/" + allowed` 结尾（按 `/` 边界匹配方法名后缀）；
   - 非空 `method` 与 `allowed` 忽略大小写相等（如 `"POST"`）；
   - `allowed == method + " " + operation`（如 `"POST /retry"`）；
4. 默认使用调用自身的 `idempotent`。

HTTP：方法为 `GET`、`HEAD`、`OPTIONS`、`TRACE`、`PUT`、`DELETE` 之一，或
请求头 `Idempotency-Key` 非空即为幂等；`operation` 为 `req.URL.Path`（不含
host/query）。

gRPC：`operation` 取自 `transport.FromClientContext(ctx).Operation()`，为空时
不幂等。方法名取最后一个 `/` 之后部分，按 CamelCase 拆词，首词小写命中
`get/list/query/find/search/count/exists/read/watch/batchget/head/health/check`
之一，或首词 `batch` 且第二词 `get`（如 `BatchGet`、`BatchGetTodos`）时幂等；
因此 `Checkout` 不会被 `check` 误判。幂等键来源包括客户端 metadata、gRPC
outgoing metadata、transport 请求头中的 `idempotency-key` 或
`x-idempotency-key`，去空白后非空才算有效。gRPC 调用 `shouldRetryOperation` 时
`method` 为空，因此 `RetryableOperations` 只支持完整 operation 或 `/` 后缀。

### 可重试错误

HTTP `retryableError`：

- `nil`、`context.Canceled`、`context.DeadlineExceeded` 不重试；
- `*errs.Error` / `*kerrors.Error`：reason 为 `CIRCUIT_OPEN` 或
  `HTTP_CIRCUIT_OPEN`（忽略大小写）不重试；否则按 code 判断是否属于
  `408/429/500/502/503/504`；
- `*net.OpError` 重试；其他 `net.Error` 仅 `Timeout()` 或 `Temporary()` 为真
  时重试；URL 解析错误、证书错误等确定性错误不重试。

gRPC `retryableGRPCError`：

- `nil`、context 取消/超时不重试；`*errs.Error` 为 `CIRCUIT_OPEN` 不重试；
- `status.FromError` 可识别时，`Unavailable`、`DeadlineExceeded`、
  `ResourceExhausted`、`Aborted`、`Internal` 可重试，其他状态码不重试；
- `net.Error` 可重试；其他错误不重试。

### 统一响应 envelope（`ResponseEnvelope`）

- HTTP 非 2xx 时 `decodeEnvelopeError` 调用 `response.DecodeError`，从
  `data.reason/message/metadata` 构造 `*errs.Error`；解码器返回 `nil` 时回退
  `mapHTTPStatus(resp.StatusCode)`；
- HTTP 2xx 时 `execute` 内调用 `inspectEnvelopeResponse`，读取上限
  `response.MaxResponseBodySize`（4 MiB）并恢复可读 body，再调用
  `DecodeError` 识别“200 但 envelope 失败”的业务错误，使此类错误参与重试与
  熔断计数；读错误或超限返回
  `errs.InternalServer("HTTP_DECODE_RESPONSE", ...).WithCause(...)`；
- 流式或非 JSON 响应跳过 envelope 检查：`text/event-stream`、
  `application/x-ndjson`、`application/ndjson`、`application/stream+json`、
  `application/grpc`、`application/grpc+*`、`multipart/*` 及 media type 不含
  `json` 的响应；空 Content-Type 仍按 envelope 处理；
- `DoJSON` 通过 `decodeEnvelopeResponse` 调用 `response.DecodeResponse`，
  错误经 `normalizeEnvelopeError` 处理：`*errs.Error` 原样返回；
  `*kerrors.Error` 转为同 code/reason/message 且保留 metadata 的
  `*errs.Error`；其余错误包装为
  `errs.InternalServer("HTTP_DECODE_RESPONSE", ...).WithCause(err)`。

### breaker 集成

HTTP：`httpBreakerKey` 为 `Method + " " + Scheme://Host + Path`（不包含
query），因此同一 host 的不同路径、或其他 host 的同路径互不影响。熔断器由
`breaker.Group` 以 LRU 有界缓存，默认上限 1024；淘汰时优先淘汰最久未使用的
非 open 实例，且不淘汰刚插入项。`breaker.Execute` 熔断打开或半开请求过多时
返回 `errs.ServiceUnavailable("CIRCUIT_OPEN", "dependency circuit breaker is
open")`。成功判定 `clientIsSuccessful` 在 `breaker.DefaultIsSuccessful` 上
额外将 `io.EOF` 视为成功；默认规则将 `nil`、`context.Canceled`、
`context.DeadlineExceeded` 及业务 4xx（不含 408/429）视为成功。`execute` 包含
传输、日志、状态映射与 2xx envelope 检查，因此状态码错误与业务错误均按该规则
计数。熔断错误不会被 `retryableError` 重试。

gRPC：使用 `breaker.Middleware` 按 operation 隔离，每个中间件内部持有独立
`breaker.Group`。一元链 retry 在 breaker 外层；流式链不重试，`io.EOF`、
context 取消等不计失败，避免流正常结束触发熔断。熔断打开同样产生
`CIRCUIT_OPEN`，并被 `retryableGRPCError` 识别为不可重试。

### 统一错误契约

HTTP `mapHTTPStatus(code)`：

| 上游状态 | `*errs.Error` code | reason |
|---|---|---|
| 400、422 | 400 | `HTTP_BAD_REQUEST` |
| 401 | 401 | `HTTP_UNAUTHORIZED` |
| 403 | 403 | `HTTP_FORBIDDEN` |
| 404 | 404 | `HTTP_NOT_FOUND` |
| 409 | 409 | `HTTP_CONFLICT` |
| 429 | 429 | `HTTP_TOO_MANY_REQUESTS` |
| 503 | 503 | `HTTP_SERVICE_UNAVAILABLE` |
| 504 | 504 | `HTTP_GATEWAY_TIMEOUT` |
| 其他 `>= 500` | 500 | `HTTP_INTERNAL_ERROR` |
| 其他 `< 500` | 原状态码 | `HTTP_ERROR` |

消息为 `http.StatusText(code)`。注意上游 `502` 映射为 code `500`，但
`retryableStatus` 仍用原始 `502` 判断可重试。

gRPC `normalizeClientError`：

- `nil` 返回 `nil`；
- `errors.Is(err, io.EOF)`、`context.Canceled`、`context.DeadlineExceeded`
  原样返回，保留流结束与取消语义，不归一为 500；
- 命中 `*errs.Error` 直接返回该应用错误；
- 可转换为 gRPC/Kratos 状态时保留 `code`、`reason`、`message`、`metadata`
  并附加 cause；`code >= 500` 时将 message 替换为
  `"outbound dependency call failed"`；若 reason 为空（`kerrors.UnknownReason`
  实际为空字符串 `""`），则 `503 -> CLIENT_UNAVAILABLE`、
  `504 -> CLIENT_TIMEOUT`，其余 5xx 使用 `CLIENT_ERROR`；自定义 reason 保留
  但 message 仍隐藏；
- 未知原始错误返回
  `errs.InternalServer("CLIENT_ERROR", "outbound dependency call failed").WithCause(err)`。

因此上层只需识别 `*errs.Error`：`Code()` 对应 HTTP 语义状态码，5xx 上游内部
消息不泄露，同时保留 `Unavailable`/`DeadlineExceeded` 对应的 `503`/`504`
状态码区分。

### 日志、追踪与并发

- HTTP 通过 `otelhttp` transport 生成 span；日志事件 `"http client request"` 记录
  method、`URL.Path`（不含 query）、status 与秒级 latency；错误为 error 级别，
  `>=500` 为 warn，其余 info。
- gRPC 使用 Kratos `logging.Client(logger)` 与 otel tracing 客户端中间件。
- `HTTPClient` 并发安全；每次请求克隆 `http.Request`；仅在允许重试且带 body 时
  缓冲并重放。服务端 context 仅透传 `x-md-global-*`，客户端 metadata 全部转发，
  调用方应避免放入不应出站的敏感值。

## 示例

```go
httpClient := client.NewHTTP(client.Options{
	Timeout:          2 * time.Second,
	MaxRetries:       2,
	RetryBackoff:     100 * time.Millisecond,
	BreakerEnabled:   true,
	BreakerThreshold: 5,
	BreakerTimeout:   30 * time.Second,
	ResponseEnvelope: true,
	UserAgent:        "kratos-layout",
	Logger:           logger,
})
var out struct {
	Name string `json:"name"`
}
err := httpClient.DoJSON(ctx, http.MethodGet, "http://todo:8000/v1/todos/1", nil, &out)
```

带幂等键的写请求：

```go
req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
if err != nil {
	return err
}
req.Header.Set("Content-Type", "application/json")
req.Header.Set("Idempotency-Key", idempotencyKey)
resp, err := httpClient.Do(ctx, req)
if err == nil {
	defer resp.Body.Close()
}
```

自定义重试与熔断上限可通过 `RetryPredicate`（按 HTTP path 或 gRPC operation
放行）、`RetryableOperations: []string{"POST /v1/todos", "ListTodos"}`、
`RetryNonIdempotent` 与 `BreakerMaxOperations: 256` 组合配置。

gRPC 客户端结合服务发现：

```go
disc, _ := registry.New(registry.Options{
	Kind: "dns", DNSName: "kratos-layout-headless.default.svc.cluster.local",
	DNSPort: 9000, RefreshInterval: 10 * time.Second, Insecure: true, Version: "v1",
})
conn, err := client.NewGRPC(ctx, client.GRPCOptions{
	Options: client.Options{
		Timeout: 2 * time.Second, MaxRetries: 2, RetryBackoff: 100 * time.Millisecond,
		BreakerEnabled: true, BreakerThreshold: 5, BreakerTimeout: 30 * time.Second,
		Logger: logger,
	},
	Endpoint: "discovery:///kratos-layout", Discovery: disc,
})
if err != nil {
	return err
}
defer conn.Close()
```

一元 RPC 需要客户端 context 带 transport operation（Kratos 生成客户端会自动
设置）才能按方法名判断幂等；手工调用时应设置 `transport.NewClientContext` 或
传 `Idempotency-Key` metadata。

## 集成
- HTTP 与 `internal/pkg/response` 共用 envelope 定义；开启
  `ResponseEnvelope` 时服务端也应启用统一响应封装。
- 重试、熔断与错误分类复用 `internal/pkg/errs`、`internal/pkg/breaker`；业务
  层通过 `errors.As` 读取 `*errs.Error` 的 `Code/Reason/Message`。
- `GRPCOptions.Discovery` 接受任意 Kratos `registry.Discovery`，可直接传入
  `internal/pkg/registry` 的 `Static`/`DNS`；`Endpoint` 使用
  `discovery:///<service-name>`，`direct` 模式直接使用 `host:port`。
- `registry.Insecure` 决定发现端点的 `grpc://`/`grpcs://` 协议前缀；需要 TLS
  时同时配置 `GRPCOptions.TLSConfig`。
- 模板未在 `cmd` 中强制创建全局客户端，业务按需在 Wire Provider 中构造注入。

## 限制
- HTTP 超时是整个 `Do`（含重试与退避）的总超时，无单次尝试独立超时；退避
  无抖动且不解析 `Retry-After`，上限固定 `5s`。
- 可重试请求若带 body 会完整读入内存再重放，大 body 有内存压力风险。
- `DoJSON` 在 `ResponseEnvelope=false` 时不限制响应体大小；仅 envelope 检查
  路径应用 4 MiB 上限。
- 非 envelope 模式将上游 `502` 归一为 `500`；需要精确保留时使用 envelope 或
  自行调用 `Do`。
- 默认将 `PUT`/`DELETE` 视为幂等，若语义不符应使用 `RetryPredicate` 限制；
  `RetryNonIdempotent=true` 需调用方保证服务端幂等。
- gRPC 流式 RPC 不自动重试，仅参与按 operation 熔断统计；流中 `io.EOF`、
  取消与超时不计熔断失败。
- `RetryableOperations` 对 gRPC 只支持完整 operation 或 `/` 后缀；方法名形式
  （`"POST"`、`"POST /path"`）仅 HTTP 生效；`Do` 直接调用方必须关闭返回的
  `resp.Body`（仅 `DoJSON` 自动关闭），且仅 `Do` 对 `nil` ctx 有保护。
