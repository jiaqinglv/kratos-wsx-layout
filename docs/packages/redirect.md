# `internal/pkg/redirect` HTTP 重定向错误封装

## 概述

`internal/pkg/redirect` 为业务代码提供统一的 HTTP 重定向返回方式：构造一个
实现 `error` 与 Kratos HTTP `Redirector` 接口的错误，在 handler/service 中
直接返回即可由统一响应层输出 `Location` 与 3xx 状态码，不包装业务响应信封，
也不参与 i18n 错误消息翻译。适用于接口版本跳转、旧地址迁移等需要代码控制
跳转的场景。

支持的 3xx 状态码：`301`、`302`、`303`、`307`、`308`。

**仅用于 HTTP 传输**：gRPC/共享 RPC 上下文中的重定向错误会被 `errs.Server()`
与 `i18n.TranslateError` 转换为稳定的 `REDIRECT_UNSUPPORTED`（HTTP 501 /
gRPC `Unimplemented`）错误，且不暴露原始 `Location` 文本。

**安全约束**：不得把未校验的用户可控输入直接拼入 `location`。`location` 仅
允许站内相对路径或 `http`/`https` 绝对 URL（外链目标的白名单校验由调用方
负责），空/空白、控制字符（CR/LF 等）、schema-relative 外链（`//host`）及
其它 scheme（如 `javascript:`）会被拒绝。

## 使用示例

在 Kratos HTTP handler 中直接返回（service 层同样适用）：

```go
func (s *TodoService) CreateTodo(ctx context.Context, req *v1.CreateTodoRequest) (*v1.Todo, error) {
    return nil, redirect.PermanentRedirect("/v2/todos")
}
```

动态状态码使用带校验的构造器：

```go
redir, err := redirect.New("/v2/todos", redirectCode)
if err != nil {
    return nil, err // ErrEmptyLocation / ErrInvalidStatus
}
return nil, redir
```

客户端收到：

```http
HTTP/1.1 308 Permanent Redirect
Location: /v2/todos
```

## API

```go
var (
    ErrEmptyLocation = errors.New("redirect: location is required")
    ErrInvalidStatus = errors.New("redirect: status code must be 301, 302, 303, 307 or 308")
)

type Error struct{}

func New(location string, statusCode int) (*Error, error)
func ValidateLocation(location string) error
func ValidStatus(statusCode int) bool

func MovedPermanently(location string) *Error   // 301
func Found(location string) *Error              // 302
func SeeOther(location string) *Error           // 303
func TemporaryRedirect(location string) *Error  // 307
func PermanentRedirect(location string) *Error  // 308

func (e *Error) Error() string
func (e *Error) Redirect() (string, int)
func (e *Error) Location() string
func (e *Error) StatusCode() int
func (e *Error) Valid() error
```

- `New`：去除 `location` 首尾空白；空值返回 `ErrEmptyLocation`，控制字符、
  非法 URL 或不允许的 scheme 返回 `ErrInvalidLocation`，状态码不在允许集合
  返回 `ErrInvalidStatus`。
- `ValidateLocation`：与外链/开放重定向相关的边界校验；相对路径与
  `http`/`https` 外链可通过，仍须由调用方对外链目标做业务白名单校验。
- 便捷构造器：保持原有签名并直接返回对应状态码的 `*Error`，内部同样裁剪
  首尾空白；空/非法 `location` 仍会构造出非 nil 错误，但 `Valid()` 返回对应
  错误，消费侧会拒绝输出重定向并按 500 信封安全处理。
- `Error.Valid()`：校验非 nil、`location` 合法且状态码在允许集合。
- `Error` / `Redirect` / `Location` / `StatusCode` 均支持 nil 接收者安全调用。
- `Error.Redirect()` 方法签名与 `transport/http.Redirector` 一致；消费侧在
  调用 `http.Redirect` 前会校验 typed nil、状态码与 `location`，合法时输出
  3xx，非法时不再调用 `http.Redirect`。

## 与其他组件的配合

- `internal/server` 的一元错误编码与 HTTP 绑定错误路径均会优先识别
  `Redirector`，输出标准重定向响应而不包统一信封。
- `errs.Server()` 与 `i18n.TranslateError` 检测到有效重定向且上下文为 HTTP
  （或无 transport 的兼容测试）时原样返回错误；在 gRPC 等非 HTTP transport
  上下文中会转换为稳定的 `REDIRECT_UNSUPPORTED`（HTTP 501 / gRPC
  `Unimplemented`），隐藏原始 `Location` 文本，不产生 `Unknown` 原始错误。
- `errs.IsRedirect` 不把 typed nil `*Error` 或空/非法 `(location, status)`
  视为有效重定向。
- `response.EncodeError` / `EncodeResponse` 仅对合法重定向输出 3xx；非法
  `Redirector`（空 `Location`、非法状态码、控制字符、typed nil）按普通错误
  输出 500 统一信封，不调用 `http.Redirect`。
- gRPC 方法不应返回重定向错误；共享 RPC 同时暴露 HTTP 与 gRPC 时由中间件
  兜底转换为稳定错误。
- 状态码语义：`301`/`302`/`303` 可能被客户端将非 GET 请求改写为 GET；
  `307`/`308` 保留请求方法与请求体，接口版本迁移推荐使用。
