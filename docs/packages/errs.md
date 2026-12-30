# errs — 统一错误封装与归一化

`internal/pkg/errs` 在 Kratos 状态错误之上提供一层统一封装，解决三个问题：

1. 业务层用一致的方式构造带 HTTP 状态码、机器可读 `Reason` 和客户端可见
   `Message` 的错误；
2. 为错误附加 `cause`（用于日志与 `errors.Is`）和结构化 `Metadata`，同时不
   改变客户端可见状态；
3. 在中间件/编码边界把任意错误（普通 Go 错误、Kratos 错误、gRPC status、
   `context.Canceled`/`context.DeadlineExceeded`）归一化为统一类型，并隐藏
   内部细节。

## 概述与边界

- 本包只负责错误构造、包装、归一化与传输层映射，不包含业务规则。
- 核心嵌入 `*kratoserrors.Error`，因此 HTTP 与 gRPC 传输层的编码器无需额外
  转换即可识别其状态码、Reason 与 Metadata。
- 业务层（`biz`）应通过本包暴露有类型的领域错误；`data` 层把驱动错误映射为
  可被 `biz` 识别的错误；原始未知错误交由 `errs.Server()` 中间件统一兜底。
- 包内还保存了来自 gRPC status 归一化的原始 `codes.Code`（`grpcCode`），
  避免经 HTTP 状态码反向映射后丢失精确 gRPC 语义。

### 依赖的分层约定

```
data / service / client ──► errs.Error ──► Kratos / gRPC / HTTP 编码器
biz  ──► errs.NotFound / BadRequest / ...（Reason 来自 API 枚举）
server 中间件 ──► errs.Server()（兜底 Normalize）
```

`errs` 不导入 `data`、`service` 或具体领域包；可在任意层安全使用。

## 核心 API

### 类型与常量

```go
type Error struct {
    err      *kratoserrors.Error
    grpcCode codes.Code
}

const (
    UnknownReason             = "INTERNAL_ERROR"
    UnknownMessage            = "internal server error"
    RedirectUnsupportedReason = "REDIRECT_UNSUPPORTED"
)
```

`Error` 是指针类型。所有方法都做了 nil/零值安全处理：

| 方法 | nil 或零值行为 |
|------|----------------|
| `Code() int` | 返回 500（`kratoserrors.UnknownCode`）；内部 `_code <= 0` 同样归为 500 |
| `Reason() string` | 返回 `"INTERNAL_ERROR"` |
| `Message() string` | 返回 `"internal server error"` |
| `Error() string` | 返回 `"<nil>"` |
| `Unwrap() error` | 返回 `nil` |
| `Is(target error) bool` | 仅在 `target == nil` 时返回 true |
| `WithCause` / `WithMetadata` | 返回 `nil`（nil 接收者）；零值接收者会生成 500 错误副本 |
| `GRPCStatus()` | 返回 `codes.Internal` 状态 |

### 构造函数

```go
func New(code int, reason, message string) *Error
func Newf(code int, reason, format string, args ...any) *Error
func BadRequest(reason, message string) *Error
func Unauthorized(reason, message string) *Error
func Forbidden(reason, message string) *Error
func NotFound(reason, message string) *Error
func Conflict(reason, message string) *Error
func TooManyRequests(reason, message string) *Error
func InternalServer(reason, message string) *Error
func ServiceUnavailable(reason, message string) *Error
func GatewayTimeout(reason, message string) *Error
```

- `New` 对 `code <= 0` 归一为 500；`Newf` 使用 `fmt.Sprintf` 格式化消息。
- 便捷构造函数分别映射到 HTTP 400/401/403/404/409/429/500/503/504，底层直接
  调用 Kratos 对应构造函数，保留 `kratoserrors.IsNotFound` /
  `kratoserrors.Code` / `kratoserrors.Reason` 等兼容性。
- 这些构造函数返回的错误**不带 cause**，客户端消息即为传入的 message。

### 包装：Wrap / Wrapf / WithCause / WithMetadata / WithMessage

```go
func Wrap(cause error, reason, message string) *Error
func Wrapf(cause error, reason, format string, args ...any) *Error
func (e *Error) WithCause(cause error) *Error
func (e *Error) WithMetadata(md map[string]string) *Error
func (e *Error) WithMessage(message string) *Error
```

- `Wrap(cause, ...)`：
  - `cause == nil` 时返回 `nil`；
  - 若 `cause` 通过 `errors.As` 匹配到 Kratos 错误且 `Code > 0`，沿用其状态码，
    **但 Reason 与 Message 使用传入的新值**；
  - 否则按 500（内部错误）处理；
  - `cause` 仅作为 `WithCause` 附加，不出现在客户端可见消息中。
- `Wrapf` 是格式化消息版本的 `Wrap`。
- `WithCause` 返回副本，保留状态码、Reason、Message、Metadata 与 `grpcCode`，
  仅附加 cause，便于日志和 `errors.Is`。
- `WithMetadata` 返回副本，合并已有元数据与传入键值（传入值覆盖同名旧键），
  不会修改原错误；同样保留 `grpcCode`。
- `WithMessage` 返回副本，替换客户端可见 Message，保留 Code、Reason、
  Metadata、cause 与 `grpcCode`；供 `internal/pkg/i18n` 在边界层按语言替换
  消息而不改变错误身份。
- `Error.Is` 委托给底层 Kratos 错误：相同 `code` 和 `reason` 的错误互判相等
  （消息不参与匹配），且可匹配底层 cause 链中的错误。

### Normalize

```go
func Normalize(err error) *Error
```

职责是将任意错误转为 `*Error`。处理优先级如下：

1. `err == nil` → 返回 `nil`。
2. `errors.As` 命中 `*errs.Error`：
   - nil 指针或内部 `err` 为 nil 的零值错误 → 归一为
     `InternalServer(UnknownReason, UnknownMessage)` 并附加原错误为 cause；
   - 否则保留原 Kratos 错误（必要时归一其 code），并**保留 `grpcCode`**。
3. 命中 `*kratoserrors.Error`：
   - 保留其状态码、Reason、Message；`Code <= 0` 时归一为 500，同时复制
     metadata 并保留原错误为 cause；
   - nil Kratos 错误转为 500 内部错误。
4. gRPC status 错误（`status.FromError(err)` 成功且非 nil）→ 见下节映射。
5. `errors.Is(err, context.Canceled)` → 按 gRPC `Canceled` 归一
   （HTTP 499，Reason `CANCELED`，消息保留原文本）。
6. `errors.Is(err, context.DeadlineExceeded)` → 按 gRPC `DeadlineExceeded`
   归一（HTTP 504，Reason `DEADLINE_EXCEEDED`，>= 500 隐藏消息为
   `UnknownMessage`）。
7. 其它未知错误 → 500 + `UnknownReason`/`UnknownMessage`，原始错误作为 cause
   保留，确保 `errors.Is` 可追踪。

#### gRPC status 映射

- 使用 `httpstatus.FromGRPCCode` 把 gRPC code 映射为 HTTP 状态码；
- 映射结果 `< 400`（例如 `codes.OK`）时强制改为 500，并将 `grpcCode` 先置为
  `codes.OK`（随后因 `grpcCode == codes.OK` 不再写回覆盖），最终按 500 内部
  错误编码；
- 遍历 `st.Details()`，提取第一个非空 `*errdetails.ErrorInfo`：
  - `Reason` 非空则使用该值，否则按 gRPC code 名称转大写下划线
    （如 `InvalidArgument` → `INVALID_ARGUMENT`）；`codes.OK` 回退为
    `UnknownReason`；
  - `Metadata` 非空则通过 `WithMetadata` 附加；
  - 找到带 Reason 的 ErrorInfo 后提前结束遍历；
- **当映射后的 HTTP 状态码 >= 500 时，客户端消息统一替换为
  `UnknownMessage`**，避免泄露内部文本（如数据库、Redis 细节），Reason 与
  metadata 仍保留；`< 500` 时保留 `st.Message()`；
- 无论是否隐藏消息，原始 gRPC 错误都作为 cause 保留；
- 当原始 gRPC code 不是 `OK` 时记录到 `grpcCode`，后续经 `Normalize`、
  `WithCause`、`WithMetadata` 都不会丢失。

### Server 中间件

```go
func Server() middleware.Middleware
```

Kratos 一元中间件适配器。对 `next(ctx, req)` 的返回值：

- `err == nil`：原样返回 `reply, nil`；
- `err != nil` 且为有效重定向（实现 `Redirector`，见 `internal/pkg/redirect`）：
  - 上下文无 transport（单元测试兼容）或 transport Kind 为 HTTP 时原样返回，
    保留 `Location` 与 3xx 状态码；
  - 存在非 HTTP transport（如 gRPC）时返回稳定的
    `UnsupportedRedirect()`：HTTP 501、Reason `REDIRECT_UNSUPPORTED`，gRPC
    映射为 `Unimplemented`，消息不包含原始 `Location`；
- 其它错误返回 `reply, Normalize(err)`。

`RedirectSupported(ctx)` 报告当前上下文是否允许 HTTP 重定向；
`UnsupportedRedirect()` 构造上述稳定错误。它保证业务 handler 或下层依赖抛出
的原始错误不会直接到达编码器，而是统一为可安全对外暴露的 `*Error`。
`IsRedirect(err)` 仅在错误链中存在有效 `Redirector` 时返回 true：typed nil、
空/非法 Location 与非法状态码均返回 false，交由 `Normalize` 按普通错误处理。
在服务端中间件链中位于鉴权、幂等之后，protovalidate 之前（见
`internal/server/middleware.go`）。

### 传输层映射：GRPCStatus 与 HTTP

```go
func (e *Error) GRPCStatus() *status.Status
```

- 默认委托底层 Kratos 错误的 `GRPCStatus()`，即按 HTTP 码反向映射为 gRPC
  code，并附带包含 Reason/Metadata 的 `errdetails.ErrorInfo`；
- 若错误来自 gRPC status 归一化（`grpcCode != codes.OK`），则使用原始
  `grpcCode` 构造 status，并重新附带 `ErrorInfo{Reason, Metadata}`，从而
  保留精确语义（例如 `AlreadyExists` 仍编码为 `AlreadyExists`，而不是经
  `409 -> Aborted` 或 `FailedPrecondition` 的近似映射）。

HTTP 侧无专用编码函数，依赖 `Error` 实现 `error` 且 `Unwrap` 暴露底层
Kratos 错误：Kratos `http.ErrorEncoder` 通过 `kerrors.FromError(err)`
读取 `Code`（即 HTTP 状态码）、`Reason`、`Message`、`Metadata`。本项目的
`response.EncodeError` 将 `reason`/`message`/metadata 写入错误响应的 `data`
（`ErrorData`），`meta` 只保留 request_id/trace_id。

注意：`errors.As` 可以拿到 `*errs.Error`；`kratoserrors.Code(err)`、
`kratoserrors.Reason(err)`、`kratoserrors.FromError(err)` 均可正常使用。

## 使用示例

### 在 biz 层声明领域错误

```go
package biz

import (
    v1 "kratos-wsx-layout/api/todo/v1"
    "kratos-wsx-layout/internal/pkg/errs"
)

var (
    ErrTodoNotFound = errs.NotFound(
        v1.ErrorReason_TODO_NOT_FOUND.String(), "todo not found")
    ErrTodoInvalidArgument = errs.BadRequest(
        v1.ErrorReason_TODO_INVALID_ARGUMENT.String(), "invalid todo argument")
    ErrTodoInternal = errs.InternalServer(
        v1.ErrorReason_TODO_INTERNAL_ERROR.String(), "todo storage operation failed")
)
```

### 包装底层失败并保留原因

```go
func (r *todoRepo) FindByID(ctx context.Context, id uuid.UUID) (*Todo, error) {
    row, err := r.db.Todo.Get(ctx, id)
    if err != nil {
        if ent.IsNotFound(err) {
            return nil, biz.ErrTodoNotFound
        }
        return nil, errs.Wrap(err, biz.ErrTodoInvalidArgument.Reason(), "list todo failed")
    }
    return toBiz(row), nil
}
```

如果底层 `err` 是 Kratos 404，`Wrap` 会保留 404；若是普通驱动错误，则为
500，且原始文本不会进入 `Message`。

### 附加元数据与 cause

```go
err := errs.ServiceUnavailable("UNAVAILABLE", "service unavailable").
    WithCause(driverErr).
    WithMetadata(map[string]string{"retry_after": "30"})
```

### 捕获并检查归一化结果

```go
err := errs.Server()(handler)(ctx, req)
if err != nil {
    appErr := errs.Normalize(err)
    // appErr.Code() / Reason() / Message() 可安全记录或返回客户端
    // errors.Is(appErr, originalErr) 仍可命中原始错误
}
```

> 已归一化的错误再次 `Normalize` 是幂等的（保留 code、Reason、Message、
> metadata、cause 与 `grpcCode`）。

### `errors.Is` 匹配边界

Kratos `*Error.Is` 的比较键是 **Code + Reason**，不是错误文本或对象地址：

| 场景 | `errors.Is` 结果 | 说明 |
|---|---|---|
| 同 Code、同 Reason，不同实例/不同 Message | `true` | 例如两个都构造为 `404 + TODO_NOT_FOUND` 的错误互相匹配 |
| 同 Code、不同 Reason | `false` | Reason 是业务身份的一部分 |
| 不同 Code、同 Reason | `false` | Code 与 Reason 必须同时相等 |
| Message 或 Metadata 不同 | `true` | 两者不参与身份匹配 |
| `*errs.Error`  vs `*kratoserrors.Error`，Code+Reason 相同 | `true` | `errs.Error.Is` 委托底层 Kratos 错误 |
| `WithCause` 包装后的底层 cause | `true` | `Unwrap` 链会继续匹配 cause |
| `errors.Join(errA, errB)` 作为 cause | `true`（对 errA/errB） | Join 的多 cause 链同样可遍历 |
| gRPC status 经 `ErrorInfo.Reason` 归一化后与业务哨兵 Code+Reason 相同 | `true` | 原始 status 仍可通过 cause 匹配 |
| `Normalize(context.Canceled)` 与 `context.Canceled` | `true` | 归一化保留 cause；对外 Code 为 499 |
| `errors.Is(nil, nil)` | `true` | 标准库语义 |
| `errors.Is(nonNil, nil)` / `errors.Is((*Error)(nil), nil)` | `false` | 非空错误不匹配 nil target |

```go
var ErrTodoNotFound = errs.NotFound("TODO_NOT_FOUND", "todo not found")

created := errs.NotFound("TODO_NOT_FOUND", "different message")
if !errors.Is(created, ErrTodoNotFound) {
    // Reason 相同、Code 相同，仍然应匹配
}

if errors.Is(created, errs.NotFound("TODO_OTHER", "todo not found")) {
    // Reason 不同，不应命中
}
```

使用约束：

- **Reason 必须唯一**：不同业务错误不要复用相同的 Code+Reason，否则
  `errors.Is` 会把它们视为同一类错误；建议通过 `error_reason.proto` 保证枚举
  值唯一。
- **不要依赖 Message 匹配**：Message 是可展示文本，可能本地化或调整；业务
  分支应使用 `errors.Is(err, sentinel)` 或 `kratoserrors.IsNotFound/IsBadRequest`。
- **cause 是诊断信息**：`errors.Is(err, driverErr)` 可定位底层失败，但对外仍
  按外层 `errs.Error` 的 Code/Reason 返回；不要因为 cause 命中就改变 HTTP 状态。
- **跨协议匹配**：gRPC status 归一化会从 `ErrorInfo.Reason` 生成 Reason；只有
  Code+Reason 同时一致才会与业务哨兵匹配。经由 `Wrap` 重新包装会改变 Reason，
  此时应匹配新的外层哨兵，cause 仍可单独匹配。
- 边界用例由 `internal/pkg/errs/match_test.go` 覆盖，新增错误类型时请同步补充
  匹配测试。

## 行为保证、并发与安全

- **不可变语义**：`WithCause`、`WithMetadata`、`Normalize` 返回新对象；共享
  同一个错误值并发调用是安全的（只读底层 Kratos 错误，写时创建新 map）。
- **不泄漏内部信息**：未知错误统一为 `UnknownMessage`；gRPC status 映射到
  `>= 500` 时消息被替换为 `UnknownMessage`；客户端 `Message` 不包含 cause，
  cause 仅可通过 `Unwrap` / `errors.Is` 在服务端逻辑中观测。注意 Kratos v3
  的 `Error()` 字符串会包含 metadata 与 cause，若将错误对象直接输出到对外
  日志需注意脱敏，不要直接返回给客户端。
- **gRPC code 保真**：经归一化得到的 `Error` 在再次归一化、`WithCause`、
  `WithMetadata` 后仍保留原始 `grpcCode`，确保跨协议回传语义一致。
- **nil 安全**：`Normalize(nil) == nil`；`Wrap(nil, ...)` 返回 nil；对 nil/零值
  `*Error` 调用任意方法不会 panic。
- **`code <= 0` 归一**：所有入口（`New`、`Normalize`、`Code()`）均把
  `code <= 0` 视为 500，避免非法状态码流向编码器。

## 与项目集成

- `internal/server/middleware.go` 在中间件链末尾（鉴权、幂等之后，
  protovalidate 之前）装配 `errs.Server()`。
- `internal/server/http.go` 的 `encodeError` 对绑定/路由阶段产生的错误调用
  `errs.Normalize(err)` 后交给 `response.EncodeError`；404/405 与 panic 兜底
  也使用本包构造函数。
- `internal/biz` 错误 Reason 使用 `api/<domain>/<version>/error_reason.proto`
  中的枚举值字符串（如 `TODO_NOT_FOUND`）；新增原因需先在 proto 枚举中声明
  并执行 `make api`。
- `internal/pkg/client` 在出站调用中把 HTTP 状态与 envelope 错误映射为
  `*errs.Error`（如 `errs.InternalServer("HTTP_DECODE_RESPONSE", ...)`），
  gRPC 出站错误也通过本包转换后返回调用方。
- `internal/pkg/breaker`、`internal/server/stream.go` 等基础设施也复用本包
  构造函数（如 `CIRCUIT_OPEN`、`VALIDATOR`）。

## 注意事项与限制

1. `New`/`Newf` 不校验 `reason` 是否来自 API 枚举；新增业务原因应统一在
   `error_reason.proto` 声明，避免客户端无法识别。
2. `Wrap` 只从 cause 继承 HTTP 状态码，不继承 cause 的 Reason/Message/
   Metadata；如需保留底层 metadata，请显式调用 `WithMetadata`。
3. `Normalize` 的 gRPC status 分支只使用 `ErrorInfo` 详情，忽略 `BadRequest`、
   `DebugInfo` 等其他详情类型；多个 `ErrorInfo` 时只取第一个带 Reason 的
   （metadata 只取该 `ErrorInfo`；若 Reason 为空但后续有 metadata 的
   `ErrorInfo`，遍历中会用后面非空 metadata 覆盖——实现会在首个非空 Reason
   处跳出）。
4. `context.Canceled` / `context.DeadlineExceeded` 通过 `errors.Is` 识别，
   因此包装过的错误也能归一；取消对应 499，超时对应 504，客户端消息按
   `>= 500` 规则处理（取消保留文本，超时隐藏）。
5. `GRPCStatus()` 在自定义 `grpcCode` 时只附加 `ErrorInfo` 详情，不包含
   原始 status 中的其他详情；如需完整详情请在归一化前保存原始 status。
6. `Error.Is` 依赖底层 Kratos 错误的比较语义（code+reason），不会比较
   message，也不会匹配非 Kratos 的 target；但通过 cause 链仍可用
   `errors.Is(err, originalCause)` 匹配原始错误。
