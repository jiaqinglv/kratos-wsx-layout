# `internal/pkg/file` 文件上传下载封装

## 概述

`internal/pkg/file` 在 `internal/pkg/storage.ObjectStore` 之上封装文件上传与
下载能力，分为两层：

- **存储层 `Service`**：流式上传、大小/类型/扩展名限制、文件名清理与 key 策略、
  流式下载/元数据/删除/存在性/预签名 URL。
- **HTTP 层 `HTTPHandler`**：multipart 单文件上传与流式/Range 下载处理器，
  使用统一响应信封与错误归一化。

`Service` 与 `LocalStore`、`S3Store` 等任意 `ObjectStore` 实现配合使用；
`HTTPHandler` 可直接作为 `http.HandlerFunc` 注册到 Kratos HTTP 服务或标准
`net/http` mux。

## 存储层 Service

```go
type Options struct {
    MaxSize             int64    // 最大字节数，0 不限制，负数非法
    AllowedContentTypes []string // image/png、image/*、*/*；空不限制
    AllowedExtensions   []string // png、.png；大小写不敏感；空不限制
    KeyPrefix           string   // 自动生成 key 的前缀，如 uploads
    KeyFunc             KeyFunc  // 可选自定义 key 生成策略
}

type UploadInput struct {
    Filename    string    // 原始文件名（自动清理路径与控制字符）
    ContentType string    // 为空按扩展名推断，未知为 application/octet-stream
    Reader      io.Reader // 文件内容流，必填
    Key         string    // 可选显式 key；为空自动生成
    Size        int64     // >=0 已知大小时提前超限判断；<0 未知
}

type Info struct {
    storage.ObjectInfo // Key / Size / ContentType / ModTime
    Filename           string
}

func NewService(store storage.ObjectStore, opts Options) (*Service, error)
func (s *Service) Upload(ctx context.Context, in UploadInput) (Info, error)
func (s *Service) Download(ctx context.Context, key string) (io.ReadCloser, Info, error)
func (s *Service) Stat(ctx context.Context, key string) (Info, error)
func (s *Service) Delete(ctx context.Context, key string) error
func (s *Service) Exists(ctx context.Context, key string) (bool, error)
func (s *Service) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
func (s *Service) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error)

// Presigner 是 ObjectStore 可选实现的预签名能力接口（如 storage.S3Store）。
type Presigner interface {
    PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
    PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error)
}
```

### 配置校验

- `store` 为 nil 返回错误；`MaxSize < 0` 返回错误。
- `KeyPrefix` 去除首尾空白与 `/` 后通过 `storage.ValidateKey` 校验，非法时返回
  包装 `storage.ErrInvalidKey` 的错误。
- `AllowedContentTypes` 归一化小写：`*`/`*/*` 统一为允许全部；`type/*` 前缀
  通配；其余由 `mime.ParseMediaType` 解析并拒绝含 `*` 的非法项。
- `AllowedExtensions` 归一化小写并补前导 `.`；拒绝 `.`、包含 `/`、`\`、空白或
  控制字符的条目。

### 上传行为

- 入口检查 `ctx`、`Reader` 非空、显式 `Key`（存在时）通过 `storage.ValidateKey`。
- 文件名清理：替换 `\` 为 `/`，取最后一段，拒绝空名、`.`、`..`、`/`、控制字符
  与长度超过 255 字节的文件名，并去除尾随 `.`/空格。未提供 `Filename` 时若提供
  `Key`，使用 key 最后一段作为显示名；两者都未提供返回 `ErrInvalidFilename`。
- Content-Type：显式值经 `mime.ParseMediaType` 解析并转小写；为空时按扩展名
  推断，仍未知则使用 `application/octet-stream`。
- 校验 Content-Type 规则与扩展名规则，不满足分别返回
  `ErrUnsupportedContentType`、`ErrUnsupportedExtension`。
- key：显式 `Key` 直接使用；否则由 `KeyFunc` 生成，或默认使用
  `idgen.NewUUIDStringWithError() + 小写扩展名`，并拼接 `KeyPrefix/`；最终结果
  必须通过 `storage.ValidateKey`。
- 大小限制：已知 `Size > MaxSize` 立即返回 `ErrFileTooLarge`；读取时使用
  `limitReader`，超过 MaxSize 的额外字节会返回 `ErrFileTooLarge` 而不会提交
  对象，恰好等于上限允许。无大小限制时不包装读取器。
- 返回的 `Info` 包含存储返回的 `ObjectInfo` 与清理后的 `Filename`；`ModTime`
  取决于底层存储。

### 下载与其它方法

- `Download`：校验 `ctx` 与 key 后调用 `ObjectStore.Get`，返回读取流与
  `Info{Filename: path.Base(key)}`；调用方负责关闭读取流。
- `Stat`：校验 `ctx` 与 key 后，若底层存储实现可选 `Stat(ctx, key)
  (storage.ObjectInfo, error)`（如 `S3Store`）则直接调用并返回
  `Info{Filename: path.Base(key)}`；否则回退为调用 `Download` 后立即关闭读取流，
  关闭失败返回包装错误。
- `Delete` / `Exists`：校验 `ctx` 与 key 后委托底层存储。
- `PresignGet` / `PresignPut`：仅当底层存储实现导出的可选接口 `Presigner`
  （如 `S3Store`）时可用，否则返回 `ErrPresignUnsupported`。调用前统一校验
  `ctx`、key 与有效期（顺序在能力检查之前，避免能力错误掩盖非法输入）；
  有效期必须在 `[storage.MinPresignExpiry, storage.MaxPresignExpiry]`（1s–7 天）
  内，否则返回 `ErrInvalidExpiry`。`PresignPut` 生成的 URL 允许持有者直接向
  对象存储写入，不经过 `Service.Upload` 的 `MaxSize`/类型/扩展名/覆盖策略校验，
  调用方应使用受控 key 并自行约束有效期与使用范围。

## HTTP 层 HTTPHandler

```go
type HTTPOptions struct {
    FileField     string // multipart 文件字段名，默认 "file"
    KeyQueryParam string // 下载 key 查询参数名，默认 "key"
    KeyPathPrefix string // 可选下载路径前缀，如 "/files/"，优先于查询参数
    Inline        bool   // Content-Disposition 使用 inline（默认 attachment）
}

func NewHTTPHandler(service *Service, opts HTTPOptions) (*HTTPHandler, error)
func (h *HTTPHandler) Upload(w http.ResponseWriter, r *http.Request)
func (h *HTTPHandler) Download(w http.ResponseWriter, r *http.Request)
```

`KeyPathPrefix` 会被规范化为以 `/` 开头和结尾，去掉首尾 `/` 后必须通过
`storage.ValidateKey`；非法前缀或 nil service 在构造时失败。

### 上传处理器

- 仅接受 `POST`，其他方法返回 405（`Allow: POST`）。
- 要求 `multipart/form-data` 且带 boundary；解析失败或请求体损坏返回 400
  `INVALID_MULTIPART`。
- 逐 part 流式读取，跳过非目标字段与非文件字段；取第一个 `FileField` 且带
  `filename` 的部分直接交给 `Service.Upload`（未知大小 `Size: -1`，Content-Type
  取 part 头），不落临时文件。
- 未找到文件字段返回 400 `FILE_REQUIRED`。
- 成功返回统一响应信封，`data` 为
  `{key, filename, size, content_type, mod_time}`。

### 下载处理器

- 仅接受 `GET`/`HEAD`，其他方法返回 405（`Allow: GET, HEAD`）。
- key 提取顺序：若配置 `KeyPathPrefix` 且 URL 路径命中，取前缀后的剩余路径；
  否则读取 `KeyQueryParam`；均为空返回 400 `FILE_KEY_REQUIRED`。
- 设置 `Content-Type`（空时 `application/octet-stream`）、
  `Content-Disposition`（含 ASCII 回退与 RFC 5987 `filename*`，转义引号、反斜杠、
  控制字符与非 ASCII 字符）与 `X-Content-Type-Options: nosniff`。
- 读取流实现 `io.ReadSeeker` 时（如 `LocalStore` 的 `*os.File`、`S3Store` 的
  对象流）委托 `http.ServeContent`，自动支持 `Range`、`HEAD` 与条件请求；
  否则按已知 `Size` 设置 `Content-Length` 并完整流式输出。非 Seek 流收到非空
  `Range` 请求时返回 416 错误信封（`RANGE_NOT_SUPPORTED`），不静默降级为 200
  全量响应；无 `Range` 的 `GET`/`HEAD` 行为保持不变。

### HTTP 错误映射

`normalizeHTTPError` 将业务错误映射为统一错误信封（`data.reason/message`）：

| 错误 | HTTP 状态 | Reason |
|---|---:|---|
| `storage.ErrNotFound` | 404 | `FILE_NOT_FOUND` |
| `file.ErrFileTooLarge` | 413 | `FILE_TOO_LARGE` |
| `file.ErrUnsupportedContentType` | 415 | `UNSUPPORTED_MEDIA_TYPE` |
| `file.ErrUnsupportedExtension` | 415 | `UNSUPPORTED_FILE_EXTENSION` |
| `file.ErrInvalidFilename` | 400 | `INVALID_FILENAME` |
| `storage.ErrInvalidKey` | 400 | `INVALID_FILE_KEY` |
| `file.ErrNilReader` | 400 | `INVALID_FILE_REQUEST` |
| `file.ErrPresignUnsupported` | 501 | `PRESIGN_UNSUPPORTED` |
| `file.ErrRangeNotSupported` | 416 | `RANGE_NOT_SUPPORTED` |
| 其它错误 | 500 | `errs.Normalize` 默认 `INTERNAL_ERROR` |

## 集成说明与注意事项

- `HTTPHandler.Upload`/`Download` 是标准 `net/http` handler，可通过 Kratos
  `srv.HandleFunc`/`srv.Handle` 或任意 mux 注册；它们只经过 Kratos HTTP Filter
  链（recovery、CORS、Request-ID 等），**不会自动进入**针对生成 RPC 方法的一元
  业务中间件（鉴权、限流、幂等、超时与 i18n 错误翻译）。生产接入时请在 Filter/
  网关层或在注册前自行包装所需策略，并按需补充认证授权。
- 上传响应与下载错误使用 `internal/pkg/response` 统一信封；二进制下载成功响应
  直接输出文件流与 `Content-Disposition`，不包信封。
- 错误消息为稳定的英文错误文本；如需按请求语言本地化，可在业务层包装
  `normalizeHTTPError` 的结果或在网关/Filter 统一处理 `data.reason`。
- `Content-Type` 白名单仅基于客户端声明/扩展名，不读取文件内容做魔数校验；
  安全敏感场景应在业务侧追加内容扫描。

### HTTP 调用示例

```bash
# multipart 上传（默认字段名 file）
curl -F "file=@avatar.png;type=image/png" http://127.0.0.1:8000/upload

# 下载（路径前缀或 ?key= 均可）
curl -o avatar.png http://127.0.0.1:8000/files/<key>
curl -H "Range: bytes=0-99" -o part http://127.0.0.1:8000/files/<key>

# 仅获取元数据/响应头
curl -I http://127.0.0.1:8000/files/<key>
```

## 示例

```go
store, err := storage.NewLocalStore("/var/lib/uploads") // 或 storage.NewS3Store(...)
if err != nil {
    return err
}
service, err := file.NewService(store, file.Options{
    MaxSize:             20 << 20,
    AllowedContentTypes: []string{"image/*", "application/pdf"},
    AllowedExtensions:   []string{"png", "jpg", "pdf"},
    KeyPrefix:           "uploads",
})
if err != nil {
    return err
}
handler, err := file.NewHTTPHandler(service, file.HTTPOptions{
    KeyPathPrefix: "/files/",
})
if err != nil {
    return err
}
// 注册到 Kratos HTTP 或标准 mux：
// srv.HandleFunc("/upload", handler.Upload)
// srv.HandleFunc("/files/", handler.Download)
```

## 限制

- HTTP 上传仅处理单个文件字段，不解析额外业务表单字段；需要显式 key 或多文件
  上传请直接使用 `Service.Upload` 遍历 part。
- `Service.Upload` 不检查 `Size` 与实际读取长度的一致性，始终按 `MaxSize`
  流式限制。
- 下载 Range 依赖底层读取流支持 `io.ReadSeeker`；非 Seek 流不支持 Range 请求，
  收到 `Range` 时返回 416 `RANGE_NOT_SUPPORTED`，无 `Range` 时输出完整响应。
- 不提供图片压缩/缩略图、病毒扫描、断点续传、多部分表单签名等能力。
