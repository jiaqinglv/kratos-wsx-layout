# response — 统一 HTTP 响应封装与客户端解码

`internal/pkg/response` 定义 HTTP 接口的统一响应信封（envelope），并提供
配套的 Kratos HTTP 编码器与客户端解码器，使服务端与调用方对成功/错误响应
拥有单一、可校验的格式。

## 概述与边界

- **服务端编码**：`EncodeResponse` / `EncodeError` 将业务返回值与错误包装为
  `{code, status, meta, data}` 结构；适用于一元业务 HTTP 接口。
- **客户端解码**：`DecodeResponse` / `DecodeError` 供 Kratos 生成的 HTTP
  客户端以及 `internal/pkg/client` 使用，校验信封一致性并把错误元数据还原
  为 Kratos 状态错误。
- **不适用范围**：流式 SSE/WebSocket、`google.api.HttpBody` 原始二进制、
  HTTP 重定向、`/healthz`、`/readyz`、`/metrics`、`/docs`、`/openapi.yaml`
  等基础设施端点不经过统一信封。流式响应在解码侧会主动跳过，避免阻塞。
- 本包不处理 gRPC 编码，也不定义业务错误 Reason 枚举（见 `errs` 与 API
  proto）。

## 核心 API 与格式

### Body 结构

```go
type Body struct {
    Code   int            `json:"code"`   // 业务/HTTP 状态码，成功为 200
    Status bool           `json:"status"` // 是否成功
    Meta   map[string]any `json:"meta"`   // 请求级元数据（request_id/trace_id）
    Data   any            `json:"data"`   // 成功为业务数据；失败为 ErrorData
}

type ErrorData struct {
    Reason   string            `json:"reason"`             // 稳定机器码
    Message  string            `json:"message"`            // 可本地化的可读消息
    Metadata map[string]string `json:"metadata,omitempty"` // 可选结构化元数据
}
```

成功响应示例：

```json
{
  "code": 200,
  "status": true,
  "meta": {"request_id": "req-1", "trace_id": "abc"},
  "data": {"id": "1", "title": "demo"}
}
```

错误响应示例（HTTP 状态码与 `code` 一致；错误信息在 data，meta 不包含错误字段）：

```json
{
  "code": 404,
  "status": false,
  "meta": {
    "request_id": "req-1",
    "trace_id": "abc"
  },
  "data": {
    "reason": "TODO_NOT_FOUND",
    "message": "todo not found",
    "metadata": {"retry_after": "30"}
  }
}
```

### 构造函数与编码

```go
func New(data any) *Body
func EncodeResponse(w http.ResponseWriter, r *http.Request, v any) error
func EncodeError(w http.ResponseWriter, r *http.Request, err error)
```

`New` 返回 `Code: 200`、`Status: true`、`Meta: {}`、`Data: data` 的成功体。

#### EncodeResponse

- `v` 为 `*httpbody.HttpBody` 或 `**httpbody.HttpBody` 时，委托
  `httptransport.DefaultResponseEncoder`，原样输出原始内容与 Content-Type，
  不包信封。
- `v` 实现 `httptransport.Redirector` 时，先校验 typed nil、状态码（仅
  301/302/303/307/308）与 `Location`（非空、无控制字符、相对路径或
  http/https）。合法时输出 3xx；非法时不调用 `http.Redirect`，改为输出 500
  统一错误信封。
- 其它值统一包装为 `New(v)`，`Meta` 由 `responseMeta(r)` 生成：
  - 从请求 context 读取 `consts.RequestIDFromContext` / `TraceIDFromContext`，
    非空时分别写入 `meta["request_id"]` / `meta["trace_id"]`；
  - `r == nil` 时返回空 map，不会 panic。
- 序列化 JSON；若 `json.Marshal` 失败（例如 `v` 含 chan/func）返回该错误；
  写入失败也返回错误。
- 设置 `Content-Type: application/json; charset=utf-8`，不显式调用
  `WriteHeader`（默认 200）。

#### EncodeError

- `err == nil` 时直接返回，不写出任何响应。
- 若 `err` 或包装链中的错误实现 `httptransport.Redirector`
  （`errors.As`），仅在校验 typed nil、状态码（301/302/303/307/308）与
  `Location` 合法后调用 `http.Redirect`，不包信封。业务可直接返回
  `internal/pkg/redirect` 构造的 301/302/303/307/308 重定向错误。
- 空/空白/含控制字符/非法 scheme 的 `Location`、非法状态码或 typed nil
  `Redirector` 不输出重定向，改为标准 500 错误信封（不保留原始目标文本）。
- 通过 `kerrors.FromError(err)` 提取 Kratos 状态：
  - `code <= 0` 归一为 `500`；写入响应头 `WriteHeader(code)`；
  - `meta` 仅由 `responseMeta(r)` 填充 request_id/trace_id；
  - 错误信息写入 `Data: ErrorData`：`reason` 与 `message` 来自 Kratos 错误，
    `message` 可由 `internal/pkg/i18n` 在响应前按请求语言替换；
  - 遍历 `se.Metadata` 合并到 `ErrorData.Metadata`：
    - 跳过 `reason`、`message`、`request_id`、`trace_id`，这些是固定字段；
    - 其它键写入 `metadata`，无 metadata 时省略该字段；
  - 响应体为 `Code: code`、`Status: false`、`Meta: request meta`、
    `Data: ErrorData`，设置 JSON Content-Type 并写出。JSON 序列化/写入错误
    被忽略（错误编码路径不再二次暴露）。

### 常量与客户端解码

```go
const MaxResponseBodySize = 4 << 20 // 4 MiB

func DecodeResponse(ctx context.Context, res *http.Response, out any) error
func DecodeError(ctx context.Context, res *http.Response) error
```

#### 信封判定辅助规则

- `isSuccessStatus`：HTTP 200–299。
- `isNoContentStatus`：`204 No Content`（`StatusNoContent`）与 `205 Reset
  Content`（`StatusResetContent`）。
- 媒体类型解析：优先 `mime.ParseMediaType`，失败时按 `;` 截断并转小写。
- 流式类型：`text/event-stream`、`application/x-ndjson`、`application/ndjson`、
  `application/stream+json`、`application/grpc`、`application/grpc+*` 以及
  任意 `multipart/*`。
- 非 JSON 类型：媒体类型非空且不包含 `json`（如 `text/plain`、
  `application/octet-stream`）。
- `skipsEnvelope` = 流式类型 或 非 JSON 类型；空 Content-Type 不跳过。

#### DecodeResponse

1. `res == nil` → 返回 `errors.New("response: empty body")`。
2. 2xx 且 204/205 → 关闭响应体并返回 `nil`（不读取、不修改 `out`）。
3. 2xx 且 `Body == nil` 或 `http.NoBody` → 返回 `nil`。
4. `out` 为 `*httpbody.HttpBody` 或 `**httpbody.HttpBody` → 委托
   `httptransport.DefaultResponseDecoder` 读取原始体。
5. `skipsEnvelope(res)`：
   - 2xx：直接返回 `nil`，**不读取也不关闭响应体**，保留给流式客户端；
   - 非 2xx：关闭响应体（不读取），返回
     `kerrors.Newf(normalizeErrorCode(StatusCode), UnknownReason, "")`；
     状态码 `<= 0` 归一为 500。
6. `readEnvelope` 读取最多 `MaxResponseBodySize` 字节（使用
   `LimitReader(size+1)` 检测超限），读取后关闭响应体：
   - 读取错误 → 原样返回；
   - 空体/仅空白（`errEmptyBody`）：2xx 返回 `nil`，非 2xx 返回对应状态码的
     `UnknownReason` 错误；
   - 超过上限 → 返回 `response: body too large` 错误；
   - JSON 解析失败或 `code` 缺失、`status` 缺失、`code <= 0` → 返回解析错误
     （视为非法信封）。
7. 校验一致性：若非 2xx，或 `!*env.Status`，或 `*env.Code != res.StatusCode`
   → 返回 `envelopeError(res, env)`。
8. 成功时：`out == nil`、`len(env.Data) == 0` 或 `data` 为 `null` → 返回
   `nil`（不修改 `out`）；否则 `json.Unmarshal(env.Data, out)`，解码失败返回
   原始 JSON 错误。

#### DecodeError

1. `res == nil` → 返回 `errors.New("response: empty response")`。
2. 2xx → `decodeSuccessError(res)`（Kratos 客户端会先调用错误解码器再调用
   响应解码器，因此需要检查 2xx 响应是否其实是失败信封）：
   - `Body == nil` 或 `http.NoBody` → `nil`；
   - 204/205 → 关闭响应体，`nil`；
   - 流式或非 JSON 媒体类型 → 不读取也不关闭，直接 `nil`，保证流式/二进制
     响应体原样可读；
   - `ContentLength > MaxResponseBodySize` → 关闭响应体，返回以该状态码为
     code、附 cause `response: body too large` 的错误；
   - 读取全部内容（同样 limit+1 检测超限）并**重新包装 `res.Body`** 供后续
     `DecodeResponse` 读取；读取失败返回带 cause 的状态错误；
   - 超限返回 body too large 错误；
   - 空体/全空白 → `nil`；
   - 非合法信封 JSON → 视为普通成功响应（如流式），返回 `nil`；
   - 信封 `status=true` 且 `code == StatusCode` → `nil`；
   - 否则返回 `envelopeError(res, env)`。
3. 非 2xx：
   - `skipsEnvelope` → 关闭响应体，返回状态码错误；
   - 读取信封失败（含空体、读取错误、非法 JSON）→ 返回
     `kerrors.Newf(res.StatusCode, UnknownReason, "").WithCause(err)`；
   - 成功解析 → `envelopeError(res, env)`（无论信封内容如何都视为错误）。

#### envelopeError 映射规则

- 错误 code 初始为 `res.StatusCode`，若 `<= 0` 则取 500；
- 若请求本身是 2xx（例如 HTTP 200 包裹业务错误）且信封 `code > 0`，则使用
  信封 `code` 作为最终错误码（例如 HTTP 200 + `code=500` → 500；HTTP 200 +
  `status=false, code=200` → 200）；
- `reason` / `message` 优先读取 `data` 错误对象（`ErrorData`）；`reason` 为空
  时回退为 `kerrors.UnknownReason`；
- `data.metadata` 中值为 string 的键作为 metadata 附加；为兼容旧服务端，
  `data` 为空/null 时回退读取 `meta.reason`/`meta.message` 及 meta 中字符串
  metadata（`request_id`/`trace_id` 不进入错误 metadata）；
- 返回 `*kerrors.Error`（`kerrors.New(code, reason, message)` +
  `WithMetadata`），调用方可直接通过 `kerrors.Code/Reason/FromError` 读取。

## 使用示例

### 服务端装配（Kratos HTTP）

```go
srv := http.NewServer(
    http.ResponseEncoder(response.EncodeResponse),
    http.ErrorEncoder(encodeError),
    http.NotFoundHandler(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
        encodeError(w, r, errs.NotFound("NOT_FOUND", stdhttp.StatusText(404)))
    })),
)

func encodeError(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
    if err == nil {
        return
    }
    var rd http.Redirector
    if errors.As(err, &rd) {
        response.EncodeError(w, r, err)
        return
    }
    response.EncodeError(w, r, errs.Normalize(err))
}
```

### Kratos 生成客户端的解码器配置

```go
khttpClient, err := khttp.NewClient(ctx,
    khttp.WithEndpoint(endpoint),
    khttp.WithResponseDecoder(response.DecodeResponse),
    khttp.WithErrorDecoder(response.DecodeError),
)
if err != nil {
    return err
}
todoClient := v1.NewTodoServiceHTTPClient(khttpClient)
```

生成代码本身不硬编码 `response`，需在构造客户端 transport 时显式注入这两个
解码器；直接使用生成客户端而不配置解码器时，客户端无法识别信封，会按原生
Kratos JSON 结构解包。

### internal/pkg/client 的集成

```go
httpClient := client.NewHTTP(client.Options{
    ResponseEnvelope: true,
})
err := httpClient.DoJSON(ctx, http.MethodGet, url, nil, &out)
```

- `DoJSON` 在 `ResponseEnvelope=true` 时调用
  `response.DecodeResponse`，并把返回的 Kratos 错误映射为 `*errs.Error`；
- `Do` 遇到 HTTP `>=400` 时若启用 envelope，则调用 `response.DecodeError`
  解析 data 中的 `reason`/`message`/metadata；即使 HTTP 2xx，也会通过
  `inspectEnvelopeResponse` 预先识别 `status=false` 或 code 不一致的业务
  错误，使重试与熔断按业务错误生效，同时恢复响应体供后续解码；
- 流式/非 JSON 响应与 `DecodeResponse` 使用相同的跳过规则；
- 响应体超过 `MaxResponseBodySize` 时映射为
  `errs.InternalServer("HTTP_DECODE_RESPONSE", ...)`。

## 行为保证、错误、并发与安全

- **请求元数据优先**：`request_id`/`trace_id` 仅来自请求上下文并写入 `meta`；
  错误携带的 `request_id`/`trace_id` 不会进入错误 data，避免伪造/覆盖。
- **错误数据位置**：错误 `reason`/`message`/`metadata` 只写入 `data`
  的 `ErrorData`，`meta` 不包含业务错误信息。
- **错误不泄漏**：`status=true` 与 `code` 必须与 HTTP 状态一致；服务端
  panic/404/405 等错误走 `EncodeError` 统一输出，内部文本由 `errs.Normalize`
  先行处理；`message` 可由 `i18n` 中间件本地化。
- **流式安全**：SSE、multipart、gRPC 帧、NDJSON、纯文本、二进制响应在解码
  时完全不读取 body；2xx 成功流不关闭 body，非 2xx 流只关闭不读取。
- **body 恢复**：`DecodeError` 在 2xx JSON 响应上读取后会重建 `res.Body`，
  使后续 `DecodeResponse` 或调用方仍能读取完整内容；`DecodeResponse` 读取
  信封后会关闭 body。
- **有界读取**：任何信封读取都限制在 `MaxResponseBodySize`（4 MiB），防止
  恶意/异常大响应耗尽内存或阻塞。
- **并发**：本包无可变全局状态；编码器/解码器可在并发请求中安全复用。
  注意 `DecodeResponse`/`DecodeError` 会消费 `res.Body`，同一 `*http.Response`
  不应跨 goroutine 并发解码。

## 注意事项与限制

1. `EncodeResponse` 写成功响应时未显式 `WriteHeader`；如需自定义 201/202
   等成功状态码，应由业务层返回相应包装或调整编码器，不能仅依赖 `data`。
2. 仅 2xx 且 code 与 HTTP 状态一致的信封被视为成功；服务端若返回 HTTP 200
   但 `code=201`，客户端会判定为错误码 201。
3. `http.StatusResetContent`（205）被当作无内容处理，即使携带 body 也会被
   关闭而不解析。
4. 媒体类型缺失（空 Content-Type）时仍尝试按 JSON 信封解析；若内容不是 JSON
   且为 2xx，`DecodeResponse` 返回解析错误，而 `DecodeError` 视为成功不报错。
5. `DecodeResponse` 对非 2xx 的 `skipsEnvelope` 响应不解析错误体，仅返回 HTTP
   状态码错误；若上游在错误响应中返回纯文本原因，将丢失具体信息。
6. `ErrorData.Metadata` 只接受字符串值；需要在 metadata 传递数字/布尔/嵌套
   对象时，请使用字符串编码或扩展协议。
7. 客户端请求取消仍由 `ctx` 与底层 `RoundTripper` 处理（`DecodeResponse` 的
   `ctx` 参数目前仅用于接口签名/委托 httpbody 解码），读取阶段不会主动检查
   context。
8. 统一响应信封仅用于一元 JSON 接口；流式接口与文件下载（httpbody）必须绕过
   信封，开放 OpenAPI schema 中对应标注为 SSE/WebSocket。
